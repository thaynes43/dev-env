package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

func (h *phoneHTTP) openAsks(w http.ResponseWriter, r *http.Request) error {
	id, cursor, ok := asksQuery(r.URL, r.Method)
	if !ok || id != "" {
		return portal.ErrDenied
	}
	key, err := h.gate.store.cookies.requestHandle(r, phoneAuthCookie)
	if err != nil {
		return err
	}
	var page apiv1.AskList
	var readErr error
	var csrf string
	err = h.gate.decide(r.Context(), key, nil, true, func(ctx context.Context, _ pgx.Tx, decision phoneDecision) error {
		csrf = decision.session.CSRF
		page, readErr = h.asks.open(ctx, cursor)
		return nil
	})
	if err != nil {
		return phoneAskFailure(w, err)
	}
	if readErr != nil {
		return phoneAskFailure(w, readErr)
	}
	var asks []apiv1.Ask
	for _, ask := range page.Asks {
		if phoneAskType(ask) && ask.EffectiveState(h.now()) == apiv1.AskStateOpen {
			asks = append(asks, ask)
		}
	}
	phoneJSON(w, http.StatusOK, struct {
		Page apiv1.AskList `json:"page"`
		CSRF string        `json:"csrf"`
	}{apiv1.AskList{Asks: asks, NextCursor: page.NextCursor, Complete: page.Complete}, csrf})
	return nil
}

func phoneAskType(ask apiv1.Ask) bool {
	return ask.Type == apiv1.AskTypeApproval || ask.Type == apiv1.AskTypeGrant
}

type phoneAskView struct {
	Ask    apiv1.Ask      `json:"ask"`
	Digest string         `json:"digest"`
	State  apiv1.AskState `json:"state"`
	CSRF   string         `json:"csrf"`
}

func (h *phoneHTTP) readAsk(w http.ResponseWriter, r *http.Request, id string) error {
	_, _, view, err := h.getAsk(r, id, nil)
	if err != nil {
		return phoneAskFailure(w, err)
	}
	phoneJSON(w, http.StatusOK, view)
	return nil
}

var errPhoneAskUnknown = errors.New("unknown phone approval request")

const phoneApprovePendingMessage = "Deny can't be sent now. Open the request again to see the result."

func (h *phoneHTTP) getAsk(r *http.Request, id string, csrf *string) (Handle, phoneDecision, phoneAskView, error) {
	key, err := h.gate.store.cookies.requestHandle(r, phoneAuthCookie)
	if err != nil {
		return key, phoneDecision{}, phoneAskView{}, err
	}
	var decision phoneDecision
	var view phoneAskView
	var readErr error
	err = h.gate.decide(r.Context(), key, csrf, r.Method == http.MethodGet, func(ctx context.Context, _ pgx.Tx, checked phoneDecision) error {
		decision = checked
		view, readErr = h.loadAskView(ctx, id, checked.session.CSRF)
		return nil
	})
	if err != nil {
		return key, phoneDecision{}, phoneAskView{}, err
	}
	return key, decision, view, readErr
}

func (h *phoneHTTP) loadAskView(ctx context.Context, id, csrf string) (phoneAskView, error) {
	ask, err := h.asks.readAsk(ctx, id)
	if err != nil {
		return phoneAskView{}, err
	}
	if ask.ID != id || !phoneAskType(ask) {
		return phoneAskView{}, errPhoneAskUnknown
	}
	digest, err := askViewDigest(ask)
	return phoneAskView{ask, digest, ask.EffectiveState(h.now()), csrf}, err
}

func (h *phoneHTTP) approveChallenge(w http.ResponseWriter, r *http.Request, id string) error {
	fields, err := phoneInput(w, r, []string{"digest"})
	if err != nil {
		return err
	}
	digest, _ := jsonString(fields["digest"])
	key, current, view, err := h.getAsk(r, id, phoneCSRF(r))
	if err != nil {
		return phoneAskFailure(w, err)
	}
	if view.Digest != digest {
		return portal.ErrDenied
	}
	if view.State != apiv1.AskStateOpen {
		return phoneAskFailure(w, apiv1.ErrAskNotOpen)
	}
	user, err := storedPhoneUser(current.session.Phone, current.credential)
	if err != nil {
		return err
	}
	options, state, err := h.passkeys.webauthn.BeginLogin(user, webauthn.WithUserVerification(protocol.VerificationRequired),
		webauthn.WithLoginOrigin(h.origin), webauthn.WithLoginRelyingPartyID(h.passkeys.webauthn.Config.RPID))
	if err != nil {
		return portal.ErrUnavailable
	}
	binding := phoneBinding{key, current.session.Phone, id, digest, "approve"}
	return h.saveCeremony(w, r, "approve", binding, options, state)
}

type phoneApprovalProof struct {
	session    phoneSession
	previous   json.RawMessage
	credential json.RawMessage
	expires    time.Time
}

func (h *phoneHTTP) answerSession(r *http.Request, key Handle, approved bool, proof *phoneApprovalProof) error {
	return h.gate.store.db.run(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		var err error
		proof.session, err = h.gate.store.session(ctx, tx, key, false, false)
		if err != nil || !phoneCSRFMatches(r, proof.session.CSRF) {
			return portal.ErrDenied
		}
		if !approved {
			return nil
		}
		// Look up the sealed public key locally. The assertion must succeed
		// before we need Ask data or provider access.
		record, err := h.gate.store.getPhone(ctx, tx, proof.session.Phone, false)
		if err != nil || !record.active(h.now()) {
			return portal.ErrDenied
		}
		proof.previous = record.Credential
		return nil
	})
}

func (h *phoneHTTP) verifyApproval(r *http.Request, key Handle, id, digest string, fields map[string]json.RawMessage, proof *phoneApprovalProof) error {
	ceremony, err := h.takeCeremony(r, "approve", fields["challenge"], proof.session.Phone)
	want := phoneBinding{key, proof.session.Phone, id, digest, "approve"}
	if err != nil || ceremony.Binding != want {
		return portal.ErrDenied
	}
	user, err := storedPhoneUser(proof.session.Phone, proof.previous)
	if err != nil {
		return err
	}
	assertion, err := h.passkeys.assertion(fields["credential"])
	if err != nil {
		return err
	}
	proof.credential, err = h.passkeys.verify(user, ceremony.Session, assertion, false)
	proof.expires = ceremony.Session.Expires
	return err
}

func (h *phoneHTTP) answerAsk(w http.ResponseWriter, r *http.Request, id string) error {
	fields, err := phoneInput(w, r, []string{"decision", "digest"}, "challenge", "credential")
	if err != nil {
		return err
	}
	decision, _ := jsonString(fields["decision"])
	digest, _ := jsonString(fields["digest"])
	approved := decision == "approve"
	switch {
	case approved && (fields["challenge"] == nil || fields["credential"] == nil):
		return portal.ErrDenied
	case decision == "deny" && (fields["challenge"] != nil || fields["credential"] != nil):
		return portal.ErrDenied
	case !approved && decision != "deny":
		return portal.ErrDenied
	}
	key, err := h.gate.store.cookies.requestHandle(r, phoneAuthCookie)
	if err != nil {
		return err
	}
	var proof phoneApprovalProof
	if err := h.answerSession(r, key, approved, &proof); err != nil {
		return err
	}
	if !h.answers.allow(key, h.now()) {
		w.WriteHeader(http.StatusTooManyRequests)
		return nil
	}
	if approved {
		if err := h.verifyApproval(r, key, id, digest, fields, &proof); err != nil {
			return err
		}
	}

	var outcome error
	var saved *apiv1.Ask
	var view phoneAskView
	var readDecision phoneDecision
	var attempt phoneAnswerIntent
	request := apiv1.AskAnswerRequest{Approved: &approved, Actor: apiv1.AskActor{
		Issuer: h.gate.store.person.Issuer, Subject: h.gate.store.person.Subject,
	}}
	csrf := phoneCSRF(r)
	err = h.gate.decide(r.Context(), key, csrf, false, func(ctx context.Context, tx pgx.Tx, current phoneDecision) error {
		if approved && (current.session != proof.session || !h.now().Before(proof.expires) ||
			!bytes.Equal(current.credential, proof.previous)) {
			return portal.ErrDenied
		}
		// Verify the display binding against the current operator record after
		// checking the assertion. The operator also enforces the final state.
		view, outcome = h.loadAskView(ctx, id, current.session.CSRF)
		if err := h.gate.checkPhoneAllowed(ctx, current.session.Phone); err != nil {
			return err
		}
		if outcome != nil {
			return nil
		}
		if view.Digest != digest {
			return portal.ErrDenied
		}
		if view.Ask.Type == apiv1.AskTypeGrant {
			if !apiv1.ValidAskUsername(current.username) {
				return portal.ErrDenied
			}
			request.Actor.Username = current.username
		}
		if view.State == apiv1.AskStateAnswered && sameAskAnswer(view.Ask.Answer, request) {
			saved = &view.Ask
			return h.settlePhoneReceipt(ctx, tx, id)
		}
		if outcome = request.ValidateForAt(view.Ask, h.now()); outcome != nil {
			return nil
		}
		readDecision = current
		attempt, outcome = h.gate.store.reserveAnswer(ctx, tx, view.Ask, digest, request)
		if outcome != nil && !errors.Is(outcome, errPhoneAnswerUnconfirmed) && !errors.Is(outcome, errPhoneApprovePending) {
			return outcome
		}
		return nil
	})
	if err != nil {
		return err
	}
	if errors.Is(outcome, errPhoneAnswerUnconfirmed) {
		return phoneUnconfirmed(w)
	}
	if errors.Is(outcome, errPhoneApprovePending) {
		phoneJSON(w, http.StatusForbidden, map[string]string{"state": "approve-pending", "message": phoneApprovePendingMessage})
		return nil
	}
	if outcome != nil {
		return phoneAskFailure(w, outcome)
	}
	if saved != nil {
		phoneJSON(w, http.StatusOK, saved)
		return nil
	}

	var sent bool
	// The intent is durable. Run all four checks again before the outbound
	// request and keep the phone lock until the bounded request returns.
	err = h.gate.decide(r.Context(), key, csrf, false, func(ctx context.Context, tx pgx.Tx, current phoneDecision) error {
		if current.session != readDecision.session ||
			(view.Ask.Type == apiv1.AskTypeGrant && request.Actor.Username != current.username) ||
			(approved && (!h.now().Before(proof.expires) || !bytes.Equal(current.credential, proof.previous))) {
			return portal.ErrDenied
		}
		if err := lockPhoneAnswer(ctx, tx, id); err != nil {
			return err
		}
		intentKey := phoneAnswerKey(id)
		stored, found, err := h.gate.store.answerIntent(ctx, tx, intentKey)
		if err != nil || !found || stored != attempt || !h.now().Before(attempt.Attempt.Add(phoneAnswerRetryDelay)) {
			return portal.ErrDenied
		}
		if approved && !bytes.Equal(current.credential, proof.credential) {
			record, err := h.gate.store.getPhone(ctx, tx, current.session.Phone, true)
			if err != nil {
				return err
			}
			record.Credential = proof.credential
			if err := h.gate.store.updatePhone(ctx, tx, current.session.Phone, record); err != nil {
				return err
			}
		}
		if outcome = request.ValidateForAt(view.Ask, h.now()); outcome != nil {
			return nil
		}
		if !current.session.valid(h.now(), phoneSessionTTL) || !h.now().Before(current.grantEnd) ||
			(approved && !h.now().Before(proof.expires)) || ctx.Err() != nil {
			return portal.ErrDenied
		}
		if err := h.gate.checkPhoneAllowed(ctx, current.session.Phone); err != nil {
			return err
		}
		sent = true
		saved, outcome = h.asks.answer(ctx, id, request)
		if outcome == nil || errors.Is(outcome, apiv1.ErrAskNotOpen) || errors.Is(outcome, apiv1.ErrAskExpired) {
			return h.gate.store.settleAnswer(ctx, tx, intentKey, stored)
		}
		return nil
	})
	if sent && (err != nil || errors.Is(outcome, portal.ErrUnavailable)) {
		return phoneUnconfirmed(w)
	}
	if err != nil {
		return err
	}
	if outcome != nil {
		return phoneAskFailure(w, outcome)
	}
	phoneJSON(w, http.StatusOK, saved)
	return nil
}

func (h *phoneHTTP) settlePhoneReceipt(ctx context.Context, tx pgx.Tx, id string) error {
	if err := lockPhoneAnswer(ctx, tx, id); err != nil {
		return err
	}
	key := phoneAnswerKey(id)
	intent, found, err := h.gate.store.answerIntent(ctx, tx, key)
	if err != nil || !found || intent.Settled {
		return err
	}
	return h.gate.store.settleAnswer(ctx, tx, key, intent)
}

func phoneUnconfirmed(w http.ResponseWriter) error {
	phoneJSON(w, http.StatusServiceUnavailable, map[string]string{"state": "unconfirmed"})
	return nil
}
