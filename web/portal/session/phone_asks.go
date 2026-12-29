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
	key, err := requestHandle(r, phoneAuthCookie)
	if err != nil {
		return err
	}
	var page apiv1.AskList
	var readErr error
	var csrf string
	err = h.gate.decide(r.Context(), key, nil, func(ctx context.Context, _ pgx.Tx, decision phoneDecision) error {
		csrf = decision.session.CSRF
		page, readErr = h.asks.open(ctx)
		return nil
	})
	if err != nil {
		return err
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
	}{apiv1.AskList{Asks: asks, Complete: page.Complete}, csrf})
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

func (h *phoneHTTP) getAsk(r *http.Request, id string, csrf *string) (Handle, phoneDecision, phoneAskView, error) {
	key, err := requestHandle(r, phoneAuthCookie)
	if err != nil {
		return key, phoneDecision{}, phoneAskView{}, err
	}
	var decision phoneDecision
	var view phoneAskView
	var readErr error
	err = h.gate.decide(r.Context(), key, csrf, func(ctx context.Context, _ pgx.Tx, checked phoneDecision) error {
		decision = checked
		view.Ask, readErr = h.asks.readAsk(ctx, id)
		return nil
	})
	if err != nil {
		return key, phoneDecision{}, phoneAskView{}, err
	}
	if readErr != nil {
		return key, phoneDecision{}, phoneAskView{}, readErr
	}
	if view.Ask.ID != id || !phoneAskType(view.Ask) {
		return key, phoneDecision{}, phoneAskView{}, errPhoneAskUnknown
	}
	view.Digest, err = askViewDigest(view.Ask)
	view.State = view.Ask.EffectiveState(h.now())
	view.CSRF = decision.session.CSRF
	return key, decision, view, err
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
	if !h.answers.Allow() {
		w.WriteHeader(http.StatusTooManyRequests)
		return nil
	}
	csrf := phoneCSRF(r)
	key, current, view, err := h.getAsk(r, id, csrf)
	if err != nil {
		return phoneAskFailure(w, err)
	}
	if digest != view.Digest {
		return portal.ErrDenied
	}

	var updated json.RawMessage
	var proofExpiry time.Time
	if approved {
		ceremony, err := h.takeCeremony(r, "approve", fields["challenge"], current.session.Phone)
		want := phoneBinding{key, current.session.Phone, id, digest, decision}
		if err != nil || ceremony.Binding != want {
			return portal.ErrDenied
		}
		user, err := storedPhoneUser(current.session.Phone, current.credential)
		if err != nil {
			return err
		}
		assertion, err := h.passkeys.assertion(fields["credential"])
		if err != nil {
			return err
		}
		updated, err = h.passkeys.verify(user, ceremony.Session, assertion, false)
		if err != nil {
			return err
		}
		proofExpiry = ceremony.Session.Expires
	}

	// The four checks run again after verifying the signature. The decision
	// and request digest come from this request alone.
	var outcome error
	var saved *apiv1.Ask
	var checked phoneRecord
	var attempt phoneAnswerIntent
	request := apiv1.AskAnswerRequest{Approved: &approved, Actor: apiv1.AskActor{
		Issuer: h.gate.store.person.Issuer, Subject: h.gate.store.person.Subject,
	}}
	err = h.gate.decide(r.Context(), key, csrf, func(ctx context.Context, tx pgx.Tx, fresh phoneDecision) error {
		if fresh.session != current.session || (approved && (!h.now().Before(proofExpiry) ||
			!bytes.Equal(current.credential, fresh.credential))) {
			return portal.ErrDenied
		}
		if view.Ask.Type == apiv1.AskTypeGrant {
			if !apiv1.ValidAskUsername(fresh.username) {
				return portal.ErrDenied
			}
			request.Actor.Username = fresh.username
		}
		if view.State == apiv1.AskStateAnswered && sameAskAnswer(view.Ask.Answer, request) {
			saved = &view.Ask
			return nil
		}
		if outcome = request.ValidateForAt(view.Ask, h.now()); outcome != nil {
			return nil
		}
		var err error
		checked, err = h.gate.store.getPhone(ctx, tx, fresh.session.Phone, true)
		if err != nil {
			return err
		}
		if approved && !bytes.Equal(fresh.credential, updated) {
			checked.Credential = updated
			if err := h.gate.store.updatePhone(ctx, tx, fresh.session.Phone, checked); err != nil {
				return err
			}
		}
		attempt, outcome = h.gate.store.reserveAnswer(ctx, tx, view.Ask, digest, request)
		if outcome != nil && !errors.Is(outcome, errPhoneAnswerUnconfirmed) {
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
	if outcome != nil {
		return phoneAskFailure(w, outcome)
	}
	if saved != nil {
		phoneJSON(w, http.StatusOK, saved)
		return nil
	}
	var sent bool
	// Recheck local state once more after committing the intent. Keep the
	// phone lock until the bounded operator request returns.
	err = h.gate.withActivePhone(r.Context(), current.session.Phone, checked, func(ctx context.Context, tx pgx.Tx, _ phoneRecord) error {
		session, err := h.gate.store.session(ctx, tx, key, false, false)
		if err != nil || session != current.session || (approved && !h.now().Before(proofExpiry)) {
			return portal.ErrDenied
		}
		intentKey := phoneAnswerKey(id)
		stored, found, err := h.gate.store.answerIntent(ctx, tx, intentKey)
		if err != nil || !found || stored != attempt || !h.now().Before(attempt.Attempt.Add(phoneAnswerRetryDelay)) {
			return portal.ErrDenied
		}
		if outcome = request.ValidateForAt(view.Ask, h.now()); outcome != nil {
			return nil
		}
		sent = true
		saved, outcome = h.asks.answer(ctx, id, request)
		if outcome == nil || errors.Is(outcome, apiv1.ErrAskNotOpen) || errors.Is(outcome, apiv1.ErrAskExpired) {
			return h.gate.store.clearAnswerIntent(ctx, tx, intentKey)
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

func phoneUnconfirmed(w http.ResponseWriter) error {
	phoneJSON(w, http.StatusServiceUnavailable, map[string]string{"state": "unconfirmed"})
	return nil
}
