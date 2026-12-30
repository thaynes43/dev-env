package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

const (
	phoneReadBurst    = 4
	phoneReadInterval = 500 * time.Millisecond

	phoneAnswerBurst    = 8
	phoneAnswerInterval = time.Second
	phoneAnswerSessions = 1024
)

var (
	errPhoneReadLimited = errors.New("phone session read limit")
	phoneReadDebtPrefix = []byte("approval/v1/read-admission/")
)

// Track only the time it would take each validated session's bucket to refill.
// A fully refilled bucket can be forgotten without changing its behaviour.
type phoneAnswerAdmission struct {
	mu     sync.Mutex
	fullAt map[Handle]time.Time
}

func (a *phoneAnswerAdmission) allow(session Handle, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	fullAt, exists := a.fullAt[session]
	if !exists && len(a.fullAt) == phoneAnswerSessions {
		for key, deadline := range a.fullAt {
			if !deadline.After(now) {
				delete(a.fullAt, key)
			}
		}
		if len(a.fullAt) == phoneAnswerSessions {
			return false
		}
	}
	if fullAt.Before(now) {
		fullAt = now
	}
	next := fullAt.Add(phoneAnswerInterval)
	if next.After(now.Add(phoneAnswerBurst * phoneAnswerInterval)) {
		return false
	}
	if a.fullAt == nil {
		a.fullAt = make(map[Handle]time.Time)
	}
	a.fullAt[session] = next
	return true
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
