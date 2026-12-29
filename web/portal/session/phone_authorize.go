package session

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

type phoneIdentity interface {
	refresh(context.Context, string) (phoneTokens, error)
	userInfo(context.Context, string) (string, error)
	revokeAndProve(context.Context, string) (phoneTokens, error)
}

type phoneGate struct {
	store    phoneStore
	identity phoneIdentity
}

type phoneDecision struct {
	session    phoneSession
	credential json.RawMessage
	username   string
}

// decide checks the request's session, sealed phone, fresh refresh and live
// UserInfo in that order. The action runs only on an allow, under the phone row
// lock. A removal that commits before this lock wins. An action that already
// holds it has passed the dispatch boundary and may be in flight.
func (g phoneGate) decide(ctx context.Context, key Handle, csrf *string, action func(context.Context, pgx.Tx, phoneDecision) error) error {
	var session phoneSession
	if err := g.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		session, err = g.store.session(ctx, tx, key, false, false)
		return err
	}); err != nil {
		return err
	}
	if csrf != nil && subtle.ConstantTimeCompare([]byte(*csrf), []byte(session.CSRF)) != 1 {
		return portal.ErrDenied
	}

	phone, username, err := g.liveGrant(ctx, session.Phone)
	if err != nil {
		return err
	}
	return g.withActivePhone(ctx, session.Phone, phone, func(ctx context.Context, tx pgx.Tx, record phoneRecord) error {
		// Recheck session expiry after both provider calls and lock waits.
		fresh, err := g.store.session(ctx, tx, key, false, false)
		if err != nil {
			return err
		}
		if fresh != session || ctx.Err() != nil {
			return portal.ErrDenied
		}
		return action(ctx, tx, phoneDecision{fresh, record.Credential, username})
	})
}

func (g phoneGate) withActivePhone(ctx context.Context, id Handle, checked phoneRecord, action func(context.Context, pgx.Tx, phoneRecord) error) error {
	return g.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		record, err := g.store.getPhone(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !record.active(g.store.db.now()) || record.SetupAt != checked.SetupAt ||
			!bytes.Equal(record.Credential, checked.Credential) {
			return portal.ErrDenied
		}
		return action(ctx, tx, record)
	})
}

func (g phoneGate) liveGrant(ctx context.Context, id Handle) (phoneRecord, string, error) {
	var phone phoneRecord
	var username string
	var decision error
	if ctx.Err() != nil {
		return phone, "", portal.ErrUnavailable
	}
	// The transaction still has its own deadline. A disconnected browser
	// cannot interrupt persistence of a replacement after Authentik rotated it.
	err := g.store.db.run(context.WithoutCancel(ctx), func(ctx context.Context, tx pgx.Tx) error {
		if err := lockPhoneToken(ctx, tx, id); err != nil {
			return err
		}
		var err error
		phone, err = g.store.getPhone(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if !phone.active(g.store.db.now()) {
			return portal.ErrDenied
		}
		tokens, err := g.identity.refresh(ctx, phone.Refresh)
		if errors.Is(err, errPhoneInvalidGrant) {
			return portal.ErrDenied
		}
		if err != nil || tokens.access == "" {
			return portal.ErrUnavailable
		}
		// Commit any rotation even when UserInfo denies access. Keep the token
		// so removal can revoke it and later requests can check live membership.
		if tokens.expires.After(g.store.db.now()) && g.store.db.now().Before(phone.SetupAt.Add(phoneLifetime)) {
			username, decision = g.identity.userInfo(ctx, tokens.access)
		} else {
			decision = portal.ErrDenied
		}
		if tokens.refresh != "" && tokens.refresh != phone.Refresh {
			return g.persistRotation(ctx, tx, id, phone, tokens.refresh)
		}
		return nil
	})
	if err != nil {
		return phoneRecord{}, "", err
	}
	if ctx.Err() != nil {
		return phoneRecord{}, "", portal.ErrUnavailable
	}
	return phone, username, decision
}

func (g phoneGate) persistRotation(ctx context.Context, tx pgx.Tx, id Handle, before phoneRecord, refresh string) error {
	latest, err := g.store.getPhone(ctx, tx, id, true)
	if err != nil {
		return err
	}
	if latest.SetupAt != before.SetupAt || latest.Refresh != before.Refresh || latest.Revoked {
		return portal.ErrDenied
	}
	if g.store.db.now().Before(latest.SetupAt.Add(phoneLifetime)) {
		// A concurrent tombstone is never cleared by rotation.
		latest.Refresh = refresh
		return g.store.updatePhone(ctx, tx, id, latest)
	}
	return nil
}

func (g phoneGate) remove(ctx context.Context, id Handle) (bool, error) {
	// Commit the local mark before taking the token lock or calling Authentik.
	// This leaves a retryable tombstone even when the provider is unavailable.
	if err := g.store.markPhoneRemoved(ctx, id); err != nil {
		return false, err
	}
	var proof error
	err := g.store.db.run(context.WithoutCancel(ctx), func(ctx context.Context, tx pgx.Tx) error {
		if err := lockPhoneToken(ctx, tx, id); err != nil {
			return err
		}
		record, err := g.store.getPhone(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if !record.Removed {
			return portal.ErrDenied
		}
		if record.Revoked {
			return nil
		}
		var tokens phoneTokens
		tokens, proof = g.identity.revokeAndProve(ctx, record.Refresh)
		if proof != nil {
			if tokens.refresh != "" && tokens.refresh != record.Refresh {
				return g.persistRotation(ctx, tx, id, record, tokens.refresh)
			}
			return nil
		}
		latest, err := g.store.getPhone(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !latest.Removed || latest.Refresh != record.Refresh || latest.SetupAt != record.SetupAt {
			return portal.ErrDenied
		}
		latest.Revoked, latest.Refresh = true, ""
		return g.store.updatePhone(ctx, tx, id, latest)
	})
	if err != nil {
		return true, err
	}
	return true, proof
}
