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
	revoke(context.Context, string) error
	revokeAndProve(context.Context, string) (phoneTokens, error)
}

type phoneGate struct {
	store    phoneStore
	identity phoneIdentity
	removals *phoneRemovals
	work     chan struct{}
}

// Bound transactions that hold a connection across a provider or operator
// call. The main pool has one more slot for short queries such as session proof.
func (g phoneGate) runPhoneWork(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, g.store.db.timeout)
	defer cancel()
	select {
	case g.work <- struct{}{}:
		defer func() { <-g.work }()
	case <-ctx.Done():
		return portal.ErrUnavailable
	}
	return g.store.db.run(ctx, fn)
}

type phoneDecision struct {
	session    phoneSession
	credential json.RawMessage
	username   string
	grantEnd   time.Time
}

// decide checks the request's session, sealed phone, fresh refresh and live
// UserInfo in that order. The action runs only on an allow, under the phone row
// lock. A removal that unlinks the allow file before the final check wins.
// An action past that check may be in flight.
func (g phoneGate) decide(ctx context.Context, key Handle, csrf *string, limitRead bool, action func(context.Context, pgx.Tx, phoneDecision) error) error {
	var session phoneSession
	var limited bool
	if err := g.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		session, err = g.store.session(ctx, tx, key, false, false)
		if err != nil {
			return err
		}
		if csrf != nil && subtle.ConstantTimeCompare([]byte(*csrf), []byte(session.CSRF)) != 1 {
			return portal.ErrDenied
		}
		if limitRead {
			var allowed bool
			allowed, err = g.store.admitPhoneRead(ctx, tx, key)
			limited = !allowed
		}
		return err
	}); err != nil {
		return err
	}
	if limited {
		return errPhoneReadLimited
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
		err = action(ctx, tx, phoneDecision{fresh, record.Credential, username, record.SetupAt.Add(phoneLifetime)})
		if err == nil && limitRead {
			// A slow operator read can finish after removal. Check again
			// before releasing its result while we still hold the row lock.
			err = g.checkPhoneAllowed(ctx, session.Phone)
		}
		return err
	})
}

func (g phoneGate) withActivePhone(ctx context.Context, id Handle, checked phoneRecord, action func(context.Context, pgx.Tx, phoneRecord) error) error {
	return g.runPhoneWork(ctx, func(ctx context.Context, tx pgx.Tx) error {
		record, err := g.store.getPhone(ctx, tx, id, true)
		if err != nil {
			return err
		}
		if !record.active(g.store.db.now()) || g.removals.contains(id) || record.SetupAt != checked.SetupAt ||
			!bytes.Equal(record.Credential, checked.Credential) {
			return portal.ErrDenied
		}
		if err := g.checkPhoneAllowed(ctx, id); err != nil {
			return err
		}
		return action(ctx, tx, record)
	})
}

func (g phoneGate) liveGrant(ctx context.Context, id Handle) (phoneRecord, string, error) {
	var phone phoneRecord
	var username string
	var decision error
	var replacement string
	if ctx.Err() != nil {
		return phone, "", portal.ErrUnavailable
	}
	// The transaction still has its own deadline. A disconnected browser
	// cannot interrupt persistence of a replacement after Authentik rotated it.
	err := g.runPhoneWork(context.WithoutCancel(ctx), func(ctx context.Context, tx pgx.Tx) error {
		// A committed tombstone takes effect even while another replica
		// still holds the provider lock.
		before, err := g.store.getPhone(ctx, tx, id, false)
		if err != nil {
			return err
		}
		if !before.active(g.store.db.now()) || g.removals.contains(id) {
			return portal.ErrDenied
		}
		if err := g.checkPhoneAllowed(ctx, id); err != nil {
			return err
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
		if err := g.checkPhoneAllowed(ctx, id); err != nil {
			return err
		}
		tokens, err := g.identity.refresh(ctx, phone.Refresh)
		if tokens.refresh != phone.Refresh {
			replacement = tokens.refresh
		}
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
		if replacement != "" {
			fileUnavailable, err := g.persistRotation(ctx, tx, id, phone, replacement)
			if fileUnavailable {
				decision = portal.ErrUnavailable
			}
			return err
		}
		return nil
	})
	if err != nil {
		// A rotation can succeed at Authentik even if its database write
		// stalls, loses its commit, or finds a deleted/replaced row. Keep
		// that grant for revocation so it cannot outlive the record.
		if replacement != "" {
			g.removals.remember(id, replacement)
			_ = g.store.allow.remove(context.WithoutCancel(ctx), id)
		}
		return phoneRecord{}, "", err
	}
	if ctx.Err() != nil {
		return phoneRecord{}, "", portal.ErrUnavailable
	}
	return phone, username, decision
}

func (g phoneGate) persistRotation(ctx context.Context, tx pgx.Tx, id Handle, before phoneRecord, refresh string) (fileUnavailable bool, err error) {
	end := before.SetupAt.Add(phoneLifetime)
	if !g.store.db.now().Before(end) {
		g.removals.remember(id, refresh)
		return false, nil
	}
	fileBefore := g.store.allow.check(ctx, id)
	latest, rowErr := g.store.getPhone(ctx, tx, id, true)
	// Removal can unlink the file while we wait for the row lock.
	fileAfter := g.store.allow.check(ctx, id)
	if !g.store.db.now().Before(end) {
		g.removals.remember(id, refresh)
		return false, nil
	}
	deniedBefore := errors.Is(fileBefore, portal.ErrDenied)
	deniedAfter := errors.Is(fileAfter, portal.ErrDenied)
	// A storage outage refuses this request after the new token commits.
	// Only a definite refusal, pending removal or sealed mark ends access.
	fileUnavailable = (fileBefore != nil && !deniedBefore) || (fileAfter != nil && !deniedAfter)
	removed := deniedBefore || deniedAfter || g.removals.contains(id) || latest.Removed
	if removed {
		// Carry the new token in the tombstone so another replica can
		// revoke it. A failed unlink or write leaves it in memory.
		g.removals.remember(id, refresh)
		if !fileUnavailable {
			if err := g.store.allow.remove(ctx, id); err != nil {
				return false, err
			}
		}
	}
	if rowErr != nil {
		return false, rowErr
	}
	if latest.SetupAt != before.SetupAt || latest.Refresh != before.Refresh || latest.Revoked {
		return false, portal.ErrDenied
	}
	latest.Refresh, latest.Removed = refresh, removed
	return fileUnavailable, g.store.updatePhone(ctx, tx, id, latest)
}

// Check local removal after the filesystem wait as well. A removal request
// can start while the check is in flight and fail to reach the shared mount.
func (g phoneGate) checkPhoneAllowed(ctx context.Context, id Handle) error {
	if err := g.store.allow.check(ctx, id); err != nil {
		return err
	}
	if g.removals.contains(id) {
		return portal.ErrDenied
	}
	return nil
}
