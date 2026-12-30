package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

func (h *phoneHTTP) saveCeremony(w http.ResponseWriter, r *http.Request, kind string, binding phoneBinding, options any, state *webauthn.SessionData) error {
	_, id, err := randomHandle()
	if err != nil {
		return err
	}
	state.Expires = h.now().Add(phoneChallengeTTL)
	if err := h.gate.store.putChallenge(r.Context(), kind, id, binding.Phone, phoneCeremony{binding, *state}, state.Expires); err != nil {
		return err
	}
	sendPhoneCeremony(w, phoneHandleText(id), options)
	return nil
}

func sendPhoneCeremony(w http.ResponseWriter, challenge string, options any) {
	phoneJSON(w, http.StatusOK, struct {
		Challenge string `json:"challenge"`
		Options   any    `json:"options"`
	}{challenge, options})
}

func (h *phoneHTTP) takeCeremony(r *http.Request, kind string, raw json.RawMessage, phone Handle) (phoneCeremony, error) {
	id, ok := phoneHandle(raw)
	if !ok {
		return phoneCeremony{}, portal.ErrDenied
	}
	var saved phoneCeremony
	err := h.gate.store.takeChallenge(r.Context(), kind, id, phone, &saved)
	return saved, err
}

func (h *phoneHTTP) beginSetup(w http.ResponseWriter, r *http.Request) error {
	key, _, err := h.setupSession(r, true)
	if err != nil {
		return err
	}
	var exclusions []protocol.CredentialDescriptor
	full := false
	err = h.gate.store.db.run(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		phones, err := h.gate.store.livePhones(ctx, tx)
		if err != nil {
			return err
		}
		full = len(phones) >= phoneEnrollmentCap
		for _, phone := range phones {
			user, err := storedPhoneUser(phone.id, phone.record.Credential)
			if err != nil {
				return portal.ErrUnavailable
			}
			exclusions = append(exclusions, user.credentials[0].Descriptor())
		}
		return nil
	})
	if err != nil {
		return err
	}
	if full {
		return phoneRefusal(w, phoneSetupFull)
	}
	_, phone, err := randomHandle()
	if err != nil {
		return err
	}
	name := "Approvals, set up " + portal.PhoneApprovalSetupDate(h.now())
	options, state, err := h.passkeys.webauthn.BeginRegistration(phoneUser{id: phone, setupName: name},
		webauthn.WithExclusions(exclusions),
		webauthn.WithRegistrationOrigin(h.origin), webauthn.WithRegistrationRelyingPartyID(h.passkeys.webauthn.Config.RPID))
	if err != nil {
		return portal.ErrUnavailable
	}
	// The browser receives the phone ID as publicKey.user.id. It is needed to
	// open the sealed challenge at finish and is also the discoverable handle.
	return h.saveCeremony(w, r, "register", phoneBinding{Session: key, Phone: phone}, options, state)
}

func (h *phoneHTTP) finishSetup(w http.ResponseWriter, r *http.Request) error {
	key, setup, err := h.setupSession(r, true)
	if err != nil {
		return err
	}
	fields, err := phoneInput(w, r, []string{"challenge", "phone", "credential"}, "label")
	if err != nil {
		return err
	}
	var label string
	if raw, supplied := fields["label"]; supplied {
		var ok bool
		label, ok = jsonString(raw)
		if !ok {
			return portal.ErrDenied
		}
		label = cleanPhoneLabel(label)
	}
	id, ok := phoneHandle(fields["phone"])
	if !ok {
		return portal.ErrDenied
	}
	ceremony, err := h.takeCeremony(r, "register", fields["challenge"], id)
	if err != nil || ceremony.Binding != (phoneBinding{Session: key, Phone: id}) {
		return portal.ErrDenied
	}
	credential, err := h.passkeys.register(id, ceremony.Session, fields["credential"])
	if err != nil {
		return err
	}
	text, sessionKey, auth, err := h.preparePhoneSession(phoneAuthCookie, id)
	if err != nil {
		return err
	}
	if setup.SetupAccess == "" {
		setup, err = h.gate.upgradeSetupSession(r.Context(), key, setup)
		if err != nil {
			return err
		}
	}
	// The access token from the full sign-in rechecks current account and
	// group without rotating the setup grant on a failed attempt.
	if _, err := h.gate.identity.userInfo(r.Context(), setup.SetupAccess); err != nil {
		return err
	}
	var refusal phoneRefusalState
	var noticeStatus int
	err = h.gate.enroll(context.WithoutCancel(r.Context()), id, func(ctx context.Context, tx pgx.Tx) error {
		// Consumption and enrollment commit together. The registration
		// challenge was already consumed independently.
		session, err := h.gate.store.session(ctx, tx, key, true, true)
		if err != nil {
			return err
		}
		if session != setup || !h.now().Before(ceremony.Session.Expires) {
			return portal.ErrDenied
		}
		record := phoneRecord{Credential: credential, Refresh: setup.Refresh, SetupAt: h.now(), Label: label}
		if err := h.gate.store.addPhone(ctx, tx, id, record); err != nil {
			if errors.Is(err, errPhoneSetupFull) {
				refusal = phoneSetupFull
			}
			return err
		}
		// The enrollment lock is still held. A second setup may have
		// registered this credential since options were sent to the browser.
		duplicate, err := h.gate.store.hasOtherPhoneCredential(ctx, tx, id, credential)
		if err != nil {
			return err
		}
		if duplicate {
			refusal = phoneAlreadySetUp
			return portal.ErrDenied
		}
		auth.Created = record.SetupAt
		if err := h.gate.store.putSession(ctx, tx, sessionKey, auth, false); err != nil {
			return err
		}
		// The row and session are staged. A refused notice rolls both back
		// before the allow marker can be created.
		noticeStatus = h.asks.phoneAdded(ctx, h.now())
		if noticeStatus != http.StatusOK {
			return portal.ErrUnavailable
		}
		return nil
	})
	if errors.Is(err, errPhoneEnrollmentUnconfirmed) {
		// Resolve removal through this phone's sealed row. A rollback
		// leaves the setup grant available for a fresh registration.
		h.gate.removals.request(id, h.now(), false)
		h.gate.markPhoneRemoved(context.WithoutCancel(r.Context()), id)
	}
	if errors.Is(err, portal.ErrDenied) && refusal != "" {
		return phoneRefusal(w, refusal)
	}
	if noticeStatus == http.StatusTooManyRequests {
		phoneJSON(w, http.StatusTooManyRequests, map[string]string{"state": "setup-notice-limit"})
		return nil
	}
	if noticeStatus != 0 && noticeStatus != http.StatusOK {
		phoneJSON(w, http.StatusServiceUnavailable, map[string]string{"state": "setup-notice-unavailable"})
		return nil
	}
	if err != nil {
		return err
	}
	cookie(w, phoneSetupCookie, "", time.Unix(1, 0), -1)
	cookie(w, phoneSetupReceipt, phoneReturnPath(setup.ReturnTarget), h.now().Add(time.Minute), 60)
	h.sendPhoneSession(w, text, auth, setup.ReturnTarget)
	return nil
}

func cleanPhoneLabel(label string) string {
	const maxLength = 40
	// Device and browser names are short plain labels. Strip controls,
	// direction changes and punctuation outside the label format.
	label = strings.Map(func(ch rune) rune {
		switch {
		case ch >= 'A' && ch <= 'Z', ch >= 'a' && ch <= 'z', ch >= '0' && ch <= '9',
			ch == ',', ch == '-', ch == ' ':
			return ch
		default:
			return -1
		}
	}, label)
	label = strings.Join(strings.Fields(label), " ")
	return strings.Trim(label[:min(len(label), maxLength)], " ,-")
}

// Older setup sessions only carry a refresh token. Save any replacement
// before UserInfo or enrollment can fail, preserving the original deadline.
func (g phoneGate) upgradeSetupSession(ctx context.Context, key Handle, old phoneSession) (phoneSession, error) {
	upgraded := old
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), g.store.db.timeout)
	defer cancel()
	save := func(ctx context.Context, tx pgx.Tx) error {
		if err := lockPhoneToken(ctx, tx, key); err != nil {
			return err
		}
		session, err := g.store.session(ctx, tx, key, true, true)
		if err != nil {
			return err
		}
		if session != old && session != upgraded {
			return portal.ErrDenied
		}
		if upgraded.SetupAccess != "" {
			return g.store.putSession(ctx, tx, key, upgraded, true)
		}
		tokens, err := g.identity.refresh(ctx, session.Refresh)
		if tokens.refresh != "" {
			upgraded.Refresh = tokens.refresh
		}
		if err != nil || !tokens.expires.After(g.store.db.now()) || !session.valid(g.store.db.now(), phoneSetupTTL) {
			return portal.ErrDenied
		}
		upgraded.SetupAccess = tokens.access
		return g.store.putSession(ctx, tx, key, upgraded, true)
	}
	err := g.runPhoneWork(wait, save)
	if err != nil && upgraded.Refresh != old.Refresh && upgraded.SetupAccess != "" {
		// Retry only the sealed write. Authentik has already rotated the grant.
		err = g.runPhoneWork(wait, save)
	}
	if err != nil && upgraded.Refresh != old.Refresh {
		g.discardSetupGrant(ctx, upgraded.Refresh, key)
	}
	return upgraded, err
}

func (h *phoneHTTP) beginOpen(w http.ResponseWriter, r *http.Request) error {
	browser, err := phoneBootstrapKey(r)
	if err != nil {
		return phoneRefusal(w, phoneTryAgain)
	}
	options, state, err := h.passkeys.webauthn.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired),
		webauthn.WithLoginOrigin(h.origin), webauthn.WithLoginRelyingPartyID(h.passkeys.webauthn.Config.RPID))
	if err != nil {
		return portal.ErrUnavailable
	}
	state.Expires = h.now().Add(phoneChallengeTTL)
	sealed, err := h.gate.store.sealClientChallenge("open", browser, state.Expires, state)
	if err != nil {
		return err
	}
	sendPhoneCeremony(w, sealed, options)
	return nil
}

type phoneRefusalState string

const (
	phoneTryAgain     phoneRefusalState = "try-again"
	phoneRefused      phoneRefusalState = "phone-refused"
	phoneSetupFull    phoneRefusalState = "phone-limit"
	phoneAlreadySetUp phoneRefusalState = "already-set-up"
)

func phoneRefusal(w http.ResponseWriter, state phoneRefusalState) error {
	phoneJSON(w, http.StatusForbidden, struct {
		State phoneRefusalState `json:"state"`
	}{state})
	return nil
}

func (h *phoneHTTP) finishOpen(w http.ResponseWriter, r *http.Request) error {
	err := h.openPhone(w, r)
	switch {
	case errors.Is(err, errPhoneRefused):
		return phoneRefusal(w, phoneRefused)
	case errors.Is(err, portal.ErrDenied):
		return phoneRefusal(w, phoneTryAgain)
	default:
		return err
	}
}

var errPhoneRefused = errors.New("phone grant refused")

func (h *phoneHTTP) openPhone(w http.ResponseWriter, r *http.Request) error {
	browser, err := phoneBootstrapKey(r)
	if err != nil {
		return err
	}
	fields, err := phoneInput(w, r, []string{"challenge", "credential"})
	if err != nil {
		return err
	}
	sealed, ok := jsonString(fields["challenge"])
	if !ok {
		return portal.ErrDenied
	}
	var ceremony webauthn.SessionData
	proof, err := h.gate.store.openClientChallenge("open", browser, sealed, &ceremony)
	if err != nil {
		return portal.ErrDenied
	}
	parsed, err := h.passkeys.assertion(fields["credential"])
	if err != nil || len(parsed.Response.UserHandle) != len(Handle{}) ||
		parsed.Response.CollectedClientData.Challenge != ceremony.Challenge {
		return portal.ErrDenied
	}
	id := Handle(parsed.Response.UserHandle)
	var saved phoneRecord
	var user phoneUser
	var unknown bool
	err = h.gate.store.db.run(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		var err error
		saved, err = h.gate.store.getPhone(ctx, tx, id, false)
		if err != nil && !errors.Is(err, errPhoneUnknown) {
			return err
		}
		if err == nil {
			user, err = storedPhoneUser(id, saved.Credential)
			if err != nil {
				return err
			}
			if bytes.Equal(user.credentials[0].ID, parsed.RawID) {
				return nil
			}
		}
		// A handle alone cannot identify an enrolled credential. Check for
		// a spent proof before returning the same result for unknown pairs.
		if err := h.gate.store.checkUnusedOpen(ctx, tx, proof); err != nil {
			return err
		}
		unknown = true
		return portal.ErrDenied
	})
	if errors.Is(err, portal.ErrDenied) && unknown {
		return errPhoneRefused
	}
	if err != nil {
		return err
	}
	credential, err := h.passkeys.verify(user, ceremony, parsed, true)
	if err != nil {
		return err
	}
	if err := h.recordOpeningUse(r.Context(), proof, id); err != nil {
		return err
	}
	if !saved.active(h.now()) {
		return errPhoneRefused
	}
	checked, _, err := h.gate.liveGrant(r.Context(), id)
	if errors.Is(err, portal.ErrDenied) && !checked.active(h.now()) {
		return errPhoneRefused
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(saved.Credential, checked.Credential) {
		return portal.ErrDenied
	}
	text, key, auth, err := h.preparePhoneSession(phoneAuthCookie, id)
	if err != nil {
		return err
	}
	err = h.gate.withActivePhone(r.Context(), id, checked, func(ctx context.Context, tx pgx.Tx, record phoneRecord) error {
		if !h.now().Before(proof.expiry) {
			return portal.ErrDenied
		}
		record.Credential = credential
		if err := h.gate.store.updatePhone(ctx, tx, id, record); err != nil {
			return err
		}
		auth.Created = h.now()
		if err := h.gate.store.putSession(ctx, tx, key, auth, false); err != nil {
			return err
		}
		return h.gate.checkPhoneAllowed(ctx, id)
	})
	if err != nil {
		return err
	}
	h.sendPhoneSession(w, text, auth, "")
	return nil
}

func (h *phoneHTTP) preparePhoneSession(name string, id Handle) (string, Handle, phoneSession, error) {
	text, key, err := h.gate.store.cookies.newHandle(name)
	if err != nil {
		return "", Handle{}, phoneSession{}, err
	}
	csrf, _, err := randomHandle()
	return text, key, phoneSession{Phone: id, CSRF: csrf}, err
}

func (h *phoneHTTP) sendPhoneSession(w http.ResponseWriter, text string, auth phoneSession, target string) {
	cookie(w, phoneAuthCookie, text, auth.Created.Add(phoneSessionTTL), int(phoneSessionTTL/time.Second))
	phoneJSON(w, http.StatusOK, map[string]string{"csrf": auth.CSRF, "phone": phoneHandleText(auth.Phone), "return": target})
}

func (h *phoneHTTP) removePhone(w http.ResponseWriter, r *http.Request) error {
	// A current approval session may remove its own phone even during a
	// provider outage. A freshly signed-in owner can remove another phone.
	fields, err := phoneInput(w, r, nil, "phone")
	if err != nil {
		return err
	}
	var id Handle
	raw := fields["phone"]
	setup := raw != nil
	cookieName := phoneAuthCookie
	if setup {
		var ok bool
		id, ok = phoneHandle(raw)
		if !ok {
			return portal.ErrDenied
		}
		cookieName = phoneSetupCookie
	}
	key, err := h.gate.store.cookies.requestHandle(r, cookieName)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(r.Context(), phoneRemovalDBWait)
	err = h.gate.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		session, err := h.gate.store.session(ctx, tx, key, setup, false)
		if err != nil {
			return err
		}
		if !phoneCSRFMatches(r, session.CSRF) {
			return portal.ErrDenied
		}
		if !setup {
			id = session.Phone
		}
		return nil
	})
	cancel()
	if err != nil {
		return err
	}

	opened, err := h.gate.remove(r.Context(), id, !setup)
	if !opened {
		phoneJSON(w, http.StatusServiceUnavailable, map[string]string{"state": "removal-unproven"})
	} else if err != nil {
		phoneJSON(w, http.StatusServiceUnavailable, map[string]string{"state": "removal-pending"})
	} else {
		phoneJSON(w, http.StatusOK, map[string]string{"state": "removed"})
	}
	return nil
}
