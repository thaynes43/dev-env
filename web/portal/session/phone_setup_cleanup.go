package session

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

func (s phoneStore) setupSessionRecord(ctx context.Context, tx pgx.Tx, id Handle, consume bool) (phoneSession, error) {
	prefix := phoneChallengePrefix("setup-session")
	now := s.db.now()
	query := `SELECT expires_at,payload FROM portal.approval_challenges
		WHERE handle=$1 AND generation=$2 AND expires_at>$3 AND substring(payload for length($4::bytea))=$4`
	if consume {
		query = `DELETE FROM portal.approval_challenges
			WHERE handle=$1 AND generation=$2 AND expires_at>$3 AND substring(payload for length($4::bytea))=$4
			RETURNING expires_at,payload`
	}
	var expiry time.Time
	var data []byte
	err := tx.QueryRow(ctx, query, id[:], s.db.generation, now, prefix).Scan(&expiry, &data)
	if err == nil {
		return s.openPhoneSession(id, expiry, data[len(prefix):], true, now)
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return phoneSession{}, portal.ErrUnavailable
	}
	// Previously issued setup cookies may have their sealed row in sessions.
	query = "SELECT expires_at,payload FROM portal.sessions WHERE handle=$1 AND generation=$2 AND expires_at>$3"
	if consume {
		query = "DELETE FROM portal.sessions WHERE handle=$1 AND generation=$2 AND expires_at>$3 RETURNING expires_at,payload"
	}
	err = tx.QueryRow(ctx, query, id[:], s.db.generation, now).Scan(&expiry, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return phoneSession{}, portal.ErrDenied
	}
	if err != nil {
		return phoneSession{}, portal.ErrUnavailable
	}
	return s.openPhoneSession(id, expiry, data, true, now)
}

func (s phoneStore) takeExpiredSetupGrants(ctx context.Context) ([]phoneSession, error) {
	var sessions []phoneSession
	prefix := phoneChallengePrefix("setup-session")
	err := s.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `DELETE FROM portal.approval_challenges WHERE handle IN
			(SELECT handle FROM portal.approval_challenges WHERE generation=$1 AND expires_at<=$2
			  AND substring(payload for length($3::bytea))=$3 ORDER BY expires_at LIMIT 4)
			RETURNING handle,expires_at,payload`, s.db.generation, s.db.now(), prefix)
		if err != nil {
			return portal.ErrUnavailable
		}
		defer rows.Close()
		for rows.Next() {
			var id []byte
			var expiry time.Time
			var data []byte
			if rows.Scan(&id, &expiry, &data) != nil || len(id) != len(Handle{}) {
				return portal.ErrUnavailable
			}
			sealed, ok := bytes.CutPrefix(data, prefix)
			if !ok {
				continue
			}
			// Verify the exact sealed lifetime with a clock inside the setup
			// window. SQL alone cannot select a grant for revocation.
			if setup, err := s.openPhoneSession(Handle(id), expiry, sealed, true, expiry.Add(-time.Microsecond)); err == nil {
				sessions = append(sessions, setup)
			}
		}
		return rows.Err()
	})
	return sessions, err
}

func (g phoneGate) discardSetupGrant(ctx context.Context, refresh string, setupKey Handle) {
	if refresh == "" {
		return
	}
	_ = g.runPhoneWork(context.WithoutCancel(ctx), func(ctx context.Context, tx pgx.Tx) error {
		if setupKey != (Handle{}) {
			// A failed commit response can still have saved the replacement.
			if err := lockPhoneToken(ctx, tx, setupKey); err != nil {
				return err
			}
			session, err := g.store.session(ctx, tx, setupKey, true, false)
			if err != nil && !errors.Is(err, portal.ErrDenied) {
				return err
			}
			if session.Refresh == refresh {
				return nil
			}
		}
		// A setup row can be restored after enrollment. Check the sealed
		// phone records and exclude concurrent enrollment until revoke ends.
		if err := lockPhoneEnrollment(ctx, tx); err != nil {
			return err
		}
		used, err := g.store.enrolledGrant(ctx, tx, refresh)
		if err != nil || used {
			return err
		}
		return g.identity.revoke(ctx, refresh)
	})
}

func (s phoneStore) enrolledGrant(ctx context.Context, tx pgx.Tx, refresh string) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT phone_id,expires_at,removed,revoked,payload FROM portal.approval_phones
		WHERE generation=$1`, s.db.generation)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, data []byte
		var expiry time.Time
		var removed, revoked bool
		if err := rows.Scan(&id, &expiry, &removed, &revoked, &data); err != nil {
			return false, err
		}
		if len(id) != len(Handle{}) {
			return false, portal.ErrUnavailable
		}
		record, err := s.openPhoneRecord(Handle(id), expiry, removed, revoked, data)
		if err != nil || record.Refresh == refresh {
			// When a record cannot be opened we cannot rule out a match.
			return true, nil
		}
	}
	return false, rows.Err()
}

func (g phoneGate) expireSetups(ctx context.Context) {
	setups, err := g.store.takeExpiredSetupGrants(ctx)
	if err != nil {
		return
	}
	for _, setup := range setups {
		g.discardSetupGrant(ctx, setup.Refresh, Handle{})
	}
}

func (g phoneGate) cleanupSetups(ctx context.Context) {
	ticker := time.NewTicker(phoneRemovalInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		g.expireSetups(ctx)
		g.store.prunePhoneReadDebt(ctx)
		g.store.allow.prune(ctx, g.store.db.now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
