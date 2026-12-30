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

func (g phoneGate) discardSetupGrant(ctx context.Context, refresh string) {
	if refresh == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneProviderTimeout)
	defer cancel()
	_ = g.identity.revoke(ctx, refresh)
}

func (g phoneGate) expireSetups(ctx context.Context) {
	setups, err := g.store.takeExpiredSetupGrants(ctx)
	if err != nil {
		return
	}
	for _, setup := range setups {
		g.discardSetupGrant(ctx, setup.Refresh)
	}
}

func (g phoneGate) cleanupSetups(ctx context.Context) {
	ticker := time.NewTicker(phoneRemovalInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		g.expireSetups(ctx)
		g.store.prunePhoneReadDebt(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
