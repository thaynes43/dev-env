package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

const (
	phoneReadBurst    = 4
	phoneReadInterval = 500 * time.Millisecond
)

var (
	errPhoneReadLimited   = errors.New("phone session read limit")
	phoneOpeningAdmission = sha256.Sum256([]byte("dev-env-portal/shared-phone-opening-admission/v1"))
	phoneReadDebtPrefix   = []byte("approval/v1/read-admission/")
)

// Opening and full sign-in have separate burst-four, one-per-second buckets
// shared across replicas.
func (s phoneStore) admitOpening(ctx context.Context) error {
	return s.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock(219,55)"); err != nil {
			return portal.ErrUnavailable
		}
		allowed, err := s.admitPhoneDebt(ctx, tx, phoneOpeningAdmission, "opening-admission", nil, time.Second, 4)
		if err == nil && !allowed {
			return portal.ErrUnavailable
		}
		return err
	})
}

// Admission follows validation of the sealed session. List and detail
// requests use the same bucket, including across replicas.
func (s phoneStore) admitPhoneRead(ctx context.Context, tx pgx.Tx, session Handle) (bool, error) {
	key := sha256.Sum256(append([]byte("dev-env-portal/shared-phone-read-admission/v1/"), session[:]...))
	if _, err := tx.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended(encode($1::bytea,'hex'),21907))", key[:]); err != nil {
		return false, portal.ErrUnavailable
	}
	return s.admitPhoneDebt(ctx, tx, key, "read-admission", phoneReadDebtPrefix, phoneReadInterval, phoneReadBurst)
}

func (s phoneStore) admitPhoneDebt(ctx context.Context, tx pgx.Tx, key Handle, purpose string, prefix []byte, interval time.Duration, burst int) (bool, error) {
	var now, expiry time.Time
	if tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now) != nil {
		return false, portal.ErrUnavailable
	}
	if s.db.admissionNow != nil {
		now = s.db.admissionNow(now)
	}
	var generation string
	var data []byte
	err := tx.QueryRow(ctx, "SELECT generation,expires_at,payload FROM portal.approval_challenges WHERE handle=$1",
		key[:]).Scan(&generation, &expiry, &data)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, portal.ErrUnavailable
	}
	fullAt := now
	if expiry.After(now) {
		var debt loginAdmissionPayload
		sealed, tagged := bytes.CutPrefix(data, prefix)
		if !tagged || generation != s.db.generation ||
			s.db.decrypt(s.row(purpose, key, Handle{}, expiry, false), sealed, &debt) != nil || !debt.FullAt.Equal(expiry) {
			return false, portal.ErrUnavailable
		}
		fullAt = expiry
	}
	next := fullAt.Add(interval).UTC().Truncate(time.Microsecond)
	if next.After(now.Add(time.Duration(burst) * interval)) {
		return false, nil
	}
	if _, err := tx.Exec(ctx, "DELETE FROM portal.approval_challenges WHERE handle=$1", key[:]); err != nil {
		return false, portal.ErrUnavailable
	}
	data, err = s.db.encrypt(s.row(purpose, key, Handle{}, next, false), loginAdmissionPayload{FullAt: next})
	if err != nil {
		return false, err
	}
	data = append(bytes.Clone(prefix), data...)
	_, err = tx.Exec(ctx, "INSERT INTO portal.approval_challenges (handle,generation,expires_at,payload) VALUES ($1,$2,$3,$4)",
		key[:], s.db.generation, next, data)
	return err == nil, insertError(err)
}

func (s phoneStore) prunePhoneReadDebt(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, phoneRemovalDBWait)
	defer cancel()
	_, _ = s.db.pool.Exec(ctx, `DELETE FROM portal.approval_challenges WHERE handle IN
		(SELECT handle FROM portal.approval_challenges WHERE expires_at<=clock_timestamp()
		  AND substring(payload for length($1::bytea))=$1 LIMIT 256)
		AND expires_at<=clock_timestamp()`, phoneReadDebtPrefix)
}
