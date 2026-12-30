package session

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

const phoneChallengeCap = 256

func phoneChallengePrefix(kind string) []byte { return []byte("approval/v1/" + kind + "/") }

func phoneChallengeLock(kind string) (int32, bool) {
	switch kind {
	case "login-use":
		return 50, true
	case "open-use":
		return 51, true
	case "register":
		return 52, true
	case "approve":
		return 53, true
	case "setup-session":
		return 54, true
	default:
		return 0, false
	}
}

// Only the winning transaction may open the one-time payload. The opaque
// handle plus purpose, person and phone are authenticated by AEAD. Rows from
// before the capacity prefix was introduced can still be consumed.
func (s phoneStore) takeChallenge(ctx context.Context, kind string, id, phone Handle, out any) error {
	var expiry time.Time
	var data []byte
	err := s.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := tx.QueryRow(ctx, "DELETE FROM portal.approval_challenges WHERE handle=$1 AND generation=$2 RETURNING expires_at,payload",
			id[:], s.db.generation).Scan(&expiry, &data)
		if errors.Is(err, pgx.ErrNoRows) {
			return portal.ErrDenied
		}
		if err != nil {
			return portal.ErrUnavailable
		}
		return nil
	})
	if err != nil {
		return err
	}
	prefix := phoneChallengePrefix(kind)
	var session Handle
	body, tagged := bytes.CutPrefix(data, prefix)
	if tagged {
		data = body
		if kind == "approve" {
			scopeSize := len(Handle{}) + 8
			if len(data) < scopeSize {
				return portal.ErrDenied
			}
			copy(session[:], data)
			data = data[scopeSize:]
		}
	}
	if !s.db.now().Before(expiry) || s.db.decrypt(s.row("approval_challenges/"+kind, id, phone, expiry, false), data, out) != nil {
		return portal.ErrDenied
	}
	if tagged && kind == "approve" {
		ceremony, ok := out.(*phoneCeremony)
		if !ok || ceremony.Binding.Session != session {
			return portal.ErrDenied
		}
	}
	return nil
}

func (s phoneStore) putChallenge(ctx context.Context, kind string, id, phone Handle, payload any, expiry time.Time) error {
	expiry = expiry.UTC().Truncate(time.Microsecond)
	sealed, err := s.db.encrypt(s.row("approval_challenges/"+kind, id, phone, expiry, false), payload)
	if err != nil {
		return err
	}
	var session Handle
	if kind == "approve" {
		ceremony, ok := payload.(phoneCeremony)
		if !ok || ceremony.Binding.Session == (Handle{}) {
			return portal.ErrUnavailable
		}
		session = ceremony.Binding.Session
	}
	return s.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return s.insertChallenge(ctx, tx, kind, id, session, expiry, sealed)
	})
}

func (s phoneStore) insertChallenge(ctx context.Context, tx pgx.Tx, kind string, id, session Handle, expiry time.Time, sealed []byte) error {
	key, ok := phoneChallengeLock(kind)
	if !ok {
		return portal.ErrUnavailable
	}
	if _, err := tx.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock(219,$1)", key); err != nil {
		return portal.ErrUnavailable
	}
	now, prefix := s.db.now(), phoneChallengePrefix(kind)
	clientUse := kind == "login-use" || kind == "open-use"
	if clientUse && !now.Before(expiry) {
		return portal.ErrDenied
	}
	// The prefix is used for capacity only. It carries no authority, and
	// the reader still verifies the sealed purpose and ceremony binding.
	// Expired setup grants must be owned by the revocation worker.
	if kind != "setup-session" {
		if _, err := tx.Exec(ctx, `DELETE FROM portal.approval_challenges WHERE handle IN
			(SELECT handle FROM portal.approval_challenges WHERE generation=$1 AND expires_at<=$2
			 AND substring(payload for length($3::bytea))=$3 LIMIT 32)`,
			s.db.generation, now, prefix); err != nil {
			return portal.ErrUnavailable
		}
	}
	scoped := prefix
	if kind == "open-use" {
		scoped = append(bytes.Clone(prefix), session[:]...)
		prefix = scoped
	}
	if kind == "approve" {
		scoped = append(bytes.Clone(prefix), session[:]...)
		// Keep only the newest previous challenge for this session. The
		// transaction ID in its prefix orders even simultaneous starts.
		if _, err := tx.Exec(ctx, `DELETE FROM portal.approval_challenges WHERE handle IN
			(SELECT handle FROM portal.approval_challenges WHERE generation=$1 AND expires_at>$2
			 AND substring(payload for length($3::bytea))=$3 ORDER BY payload DESC OFFSET 1)`,
			s.db.generation, now, scoped); err != nil {
			return portal.ErrUnavailable
		}
		var order int64
		if tx.QueryRow(ctx, "SELECT pg_catalog.pg_current_xact_id()::text::bigint").Scan(&order) != nil {
			return portal.ErrUnavailable
		}
		scoped = binary.BigEndian.AppendUint64(scoped, uint64(order))
	}
	var count int
	if tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM portal.approval_challenges WHERE generation=$1
		AND substring(payload for length($2::bytea))=$2 AND (NOT $3::boolean OR expires_at>$4)
		LIMIT 256) AS bounded`, s.db.generation, prefix, clientUse, now).Scan(&count) != nil ||
		count >= phoneChallengeCap {
		return portal.ErrUnavailable
	}
	data := append(scoped, sealed...)
	_, err := tx.Exec(ctx, "INSERT INTO portal.approval_challenges (handle,generation,expires_at,payload) VALUES ($1,$2,$3,$4)",
		id[:], s.db.generation, expiry, data)
	err = insertError(err)
	if clientUse && errors.Is(err, portal.ErrDenied) {
		return errPhoneClientProofRepeated
	}
	return err
}
