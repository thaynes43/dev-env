package session

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"time"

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
	removals *phoneRemovals
}

type phoneDecision struct {
	session    phoneSession
	credential json.RawMessage
	username   string
	grantEnd   time.Time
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
		return action(ctx, tx, phoneDecision{fresh, record.Credential, username, record.SetupAt.Add(phoneLifetime)})
	})
}

func (g phoneGate) withActivePhone(ctx context.Context, id Handle, checked phoneRecord, action func(context.Context, pgx.Tx, phoneRecord) error) error {
	return g.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		record, err := g.store.getPhone(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !record.active(g.store.db.now()) || g.removals.contains(id) || record.SetupAt != checked.SetupAt ||
			!bytes.Equal(record.Credential, checked.Credential) {
			return portal.ErrDenied
		}
		if err := checkPhoneRemovalFence(ctx, tx, id); err != nil {
			return err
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
		// A committed tombstone takes effect even while another replica
		// still holds the provider lock.
		before, err := g.store.getPhone(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if !before.active(g.store.db.now()) || g.removals.contains(id) {
			return portal.ErrDenied
		}
		if err := lockPhoneToken(ctx, tx, id); err != nil {
			return err
		}
		phone, err = g.store.getPhone(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if !phone.active(g.store.db.now()) || g.removals.contains(id) {
			return portal.ErrDenied
		}
		if err := checkPhoneRemovalFence(ctx, tx, id); err != nil {
			return err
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
	end := before.SetupAt.Add(phoneLifetime)
	if !g.store.db.now().Before(end) {
		return nil
	}
	fencedBefore, err := phoneRemovalFenced(ctx, tx, id)
	if err != nil {
		return err
	}
	latest, rowErr := g.store.getPhone(ctx, tx, id, true)
	// A remover can pin the fence while we wait for the row lock. Check
	// again under the lock before treating a restored ciphertext as active.
	// Even if the row was deleted, a live fence still protects the grant.
	fencedAfter, err := phoneRemovalFenced(ctx, tx, id)
	if err != nil {
		return err
	}
	if !g.store.db.now().Before(end) {
		return nil
	}
	fenced := fencedBefore || fencedAfter
	if fenced || latest.Removed {
		// A pre-mark refresh may have rotated the token even when a
		// database rollback erased the mark during the provider call.
		if err := g.rememberRemoval(ctx, id, refresh, end); err != nil {
			return err
		}
	}
	if rowErr != nil {
		return rowErr
	}
	if latest.SetupAt != before.SetupAt || latest.Refresh != before.Refresh || latest.Revoked {
		return portal.ErrDenied
	}
	latest.Refresh = refresh
	latest.Removed = latest.Removed || fenced
	return g.store.updatePhone(ctx, tx, id, latest)
}

func checkPhoneRemovalFence(ctx context.Context, tx pgx.Tx, id Handle) error {
	fenced, err := phoneRemovalFenced(ctx, tx, id)
	if err != nil {
		return err
	}
	if fenced {
		return portal.ErrDenied
	}
	return nil
}
