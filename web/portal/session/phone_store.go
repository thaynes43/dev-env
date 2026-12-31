package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thaynes43/dev-env/web/portal"
)

var (
	errPhoneUnknown               = fmt.Errorf("unknown phone: %w", portal.ErrDenied)
	errPhoneSetupFull             = fmt.Errorf("all phone slots are in use: %w", portal.ErrDenied)
	errPhoneEnrollmentUnconfirmed = fmt.Errorf("phone enrollment commit unconfirmed: %w", portal.ErrUnavailable)
)

const (
	phoneLifetime        = 30 * 24 * time.Hour
	phoneSessionTTL      = 10 * time.Minute
	phoneSetupTTL        = 5 * time.Minute
	phoneChallengeTTL    = 2 * time.Minute
	phoneEnrollmentCap   = 3
	phoneWorkConnections = 2
)

// phoneStore owns a dedicated key and generation. The same pool implementation
// as the installed session store supplies bounded, durable transactions.
type phoneStore struct {
	db          *PostgresStore
	person      portal.Principal
	removalPool *pgxpool.Pool
	allow       *phoneAllowFiles
	cookies     *phoneSessionCookies
}

type phoneRecord struct {
	Credential json.RawMessage
	Refresh    string
	SetupAt    time.Time
	Label      string `json:",omitempty"`
	Removed    bool
	Revoked    bool
}

func (phoneRecord) String() string     { return "[sealed phone record]" }
func (p phoneRecord) GoString() string { return p.String() }

type phoneSession struct {
	Phone   Handle
	Created time.Time
	CSRF    string
	// Setup sessions have a refresh token but no phone. They are purpose-bound
	// and are consumed by a successful registration, never by approval routes.
	Refresh      string
	SetupAccess  string `json:",omitempty"`
	ReturnTarget string
}

func (phoneSession) String() string     { return "[sealed phone session]" }
func (s phoneSession) GoString() string { return s.String() }

func (s phoneStore) row(purpose string, id, phone Handle, expiry time.Time, removed bool) rowContext {
	scope, _ := json.Marshal(struct {
		Person  portal.Principal
		Phone   Handle
		Removed bool
	}{s.person, phone, removed})
	return s.db.row(purpose, id, expiry, sha256.Sum256(scope))
}

func (s phoneStore) getPhone(ctx context.Context, tx pgx.Tx, id Handle, lock bool) (phoneRecord, error) {
	if lock {
		return s.readPhone(ctx, tx, id, " FOR UPDATE")
	}
	return s.readPhone(ctx, tx, id, "")
}

type phoneRowReader interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (s phoneStore) readPhone(ctx context.Context, tx phoneRowReader, id Handle, locking string) (phoneRecord, error) {
	query := "SELECT expires_at,removed,revoked,payload FROM portal.approval_phones WHERE phone_id=$1 AND generation=$2" + locking
	var expiry time.Time
	var removed, revoked bool
	var data []byte
	err := tx.QueryRow(ctx, query, id[:], s.db.generation).Scan(&expiry, &removed, &revoked, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return phoneRecord{}, errPhoneUnknown
	}
	if err != nil {
		return phoneRecord{}, portal.ErrUnavailable
	}
	return s.openPhoneRecord(id, expiry, removed, revoked, data)
}

func (s phoneStore) openPhoneRecord(id Handle, expiry time.Time, removed, revoked bool, data []byte) (phoneRecord, error) {
	var record phoneRecord
	if s.db.decrypt(s.row("approval_phones", id, id, expiry, removed), data, &record) != nil ||
		!record.SetupAt.Add(phoneLifetime).Equal(expiry) || record.Removed != removed || record.Revoked != revoked ||
		len(record.Credential) == 0 || (!record.Revoked && !bearerText(record.Refresh)) ||
		(record.Revoked && (!removed || record.Refresh != "")) {
		return phoneRecord{}, portal.ErrDenied
	}
	return record, nil
}

func (s phoneStore) encodePhone(id Handle, record phoneRecord) (time.Time, []byte, error) {
	expiry := record.SetupAt.Add(phoneLifetime)
	data, err := s.db.encrypt(s.row("approval_phones", id, id, expiry, record.Removed), record)
	return expiry, data, err
}

func (s phoneStore) updatePhone(ctx context.Context, tx pgx.Tx, id Handle, record phoneRecord) error {
	_, data, err := s.encodePhone(id, record)
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, "UPDATE portal.approval_phones SET removed=$3,revoked=$4,payload=$5 WHERE phone_id=$1 AND generation=$2",
		id[:], s.db.generation, record.Removed, record.Revoked, data)
	if err != nil || tag.RowsAffected() != 1 {
		return portal.ErrUnavailable
	}
	return nil
}

// The token lock does not lock the phone row. Removal can mark it while a
// provider call is in flight. Only transactions that can use the refresh token
// acquire this lock, with a separate namespace from the installed portal.
func lockPhoneToken(ctx context.Context, tx pgx.Tx, id Handle) error {
	_, err := tx.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended(encode($1::bytea,'hex'),21904))", id[:])
	if err != nil {
		return portal.ErrUnavailable
	}
	return nil
}

// Read and removal transactions use separate pools. Requests that hold both
// read connections across provider calls leave the removal pool available.
func (s phoneStore) runRemoval(ctx context.Context, fn func(context.Context, pgx.Tx) error) error {
	tx, err := s.removalPool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return portal.ErrUnavailable
	}
	return s.db.runAcquired(ctx, tx, fn)
}

func (s phoneStore) pendingPhoneIDs(ctx context.Context, after Handle) ([]Handle, error) {
	var ids []Handle
	err := s.runRemoval(ctx, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT phone_id FROM portal.approval_phones
			WHERE generation=$1 AND removed AND NOT revoked AND phone_id>$2 ORDER BY phone_id LIMIT 16`, s.db.generation, after[:])
		if err != nil {
			return portal.ErrUnavailable
		}
		defer rows.Close()
		for rows.Next() {
			var raw []byte
			if rows.Scan(&raw) != nil || len(raw) != len(Handle{}) {
				return portal.ErrUnavailable
			}
			ids = append(ids, Handle(raw))
		}
		if rows.Err() != nil {
			return portal.ErrUnavailable
		}
		return nil
	})
	return ids, err
}

func lockPhoneEnrollment(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock(219,4)"); err != nil {
		return portal.ErrUnavailable
	}
	return nil
}

type listedPhone struct {
	id     Handle
	record phoneRecord
}

func (s phoneStore) livePhones(ctx context.Context, tx pgx.Tx) ([]listedPhone, error) {
	rows, err := tx.Query(ctx, `SELECT phone_id,expires_at,payload FROM portal.approval_phones
		WHERE generation=$1 AND NOT removed AND NOT revoked AND expires_at>$2
		ORDER BY expires_at,phone_id`, s.db.generation, s.db.now())
	if err != nil {
		return nil, portal.ErrUnavailable
	}
	defer rows.Close()
	var phones []listedPhone
	for len(phones) < phoneEnrollmentCap && rows.Next() {
		var raw, data []byte
		var expiry time.Time
		if rows.Scan(&raw, &expiry, &data) != nil || len(raw) != len(Handle{}) {
			return nil, portal.ErrUnavailable
		}
		id := Handle(raw)
		if err := s.allow.check(ctx, id); err != nil {
			if errors.Is(err, portal.ErrDenied) {
				continue
			}
			return nil, err
		}
		record, err := s.openPhoneRecord(id, expiry, false, false, data)
		if err != nil {
			return nil, portal.ErrUnavailable
		}
		phones = append(phones, listedPhone{id, record})
	}
	return phones, rows.Err()
}

func (s phoneStore) hasOtherPhoneCredential(ctx context.Context, tx pgx.Tx, id Handle, credential json.RawMessage) (bool, error) {
	user, err := storedPhoneUser(id, credential)
	if err != nil {
		return false, err
	}
	phones, err := s.livePhones(ctx, tx)
	if err != nil {
		return false, err
	}
	for _, phone := range phones {
		if phone.id == id {
			continue
		}
		other, err := storedPhoneUser(phone.id, phone.record.Credential)
		if err != nil {
			return false, err
		}
		if bytes.Equal(other.credentials[0].ID, user.credentials[0].ID) {
			return true, nil
		}
	}
	return false, nil
}

func (s phoneStore) addPhone(ctx context.Context, tx pgx.Tx, id Handle, record phoneRecord) error {
	if err := lockPhoneEnrollment(ctx, tx); err != nil {
		return err
	}
	phones, err := s.livePhones(ctx, tx)
	if err != nil {
		return err
	}
	if len(phones) >= phoneEnrollmentCap {
		return errPhoneSetupFull
	}
	used, err := s.enrolledGrant(ctx, tx, record.Refresh)
	if err != nil {
		return err
	}
	if used {
		return portal.ErrDenied
	}
	expiry, data, err := s.encodePhone(id, record)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO portal.approval_phones (phone_id,generation,expires_at,payload) VALUES ($1,$2,$3,$4)",
		id[:], s.db.generation, expiry, data)
	return insertError(err)
}

func (s phoneStore) putSession(ctx context.Context, tx pgx.Tx, id Handle, session phoneSession, setup bool) error {
	purpose, ttl := phoneSessionPurpose(setup)
	expiry := session.Created.Add(ttl)
	// The handle is already a digest of the cookie's random part. Only the sealed payload
	// contains the phone ID, so lookup need not trust a browser-provided ID.
	data, err := s.db.encrypt(s.row(purpose, id, Handle{}, expiry, false), session)
	if err != nil {
		return err
	}
	if setup {
		return s.insertChallenge(ctx, tx, "setup-session", id, Handle{}, expiry, data)
	}
	if err = admitPortalInsert(ctx, tx, "sessions"); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO portal.sessions (handle,generation,version,expires_at,payload) VALUES ($1,$2,1,$3,$4)",
		id[:], s.db.generation, expiry, data)
	return insertError(err)
}

func phoneSessionPurpose(setup bool) (string, time.Duration) {
	if setup {
		return "sessions/approval-setup", phoneSetupTTL
	}
	return "sessions/approval-phone", phoneSessionTTL
}

func (s phoneStore) session(ctx context.Context, tx pgx.Tx, id Handle, setup bool, consume bool) (phoneSession, error) {
	if setup {
		return s.setupSessionRecord(ctx, tx, id, consume)
	}
	query := "SELECT expires_at,payload FROM portal.sessions WHERE handle=$1 AND generation=$2 AND version=1"
	if consume {
		query = "DELETE FROM portal.sessions WHERE handle=$1 AND generation=$2 AND version=1 RETURNING expires_at,payload"
	}
	var expiry time.Time
	var data []byte
	err := tx.QueryRow(ctx, query, id[:], s.db.generation).Scan(&expiry, &data)
	var session phoneSession
	if errors.Is(err, pgx.ErrNoRows) {
		return session, portal.ErrDenied
	}
	if err != nil {
		return session, portal.ErrUnavailable
	}
	return s.openPhoneSession(id, expiry, data, false, s.db.now())
}

func (s phoneStore) openPhoneSession(id Handle, expiry time.Time, data []byte, setup bool, now time.Time) (phoneSession, error) {
	var session phoneSession
	purpose, ttl := phoneSessionPurpose(setup)
	if s.db.decrypt(s.row(purpose, id, Handle{}, expiry, false), data, &session) != nil ||
		!session.valid(now, ttl) || !session.Created.Add(ttl).Equal(expiry) ||
		(setup && (session.Phone != (Handle{}) || !bearerText(session.Refresh) || (session.SetupAccess != "" && !bearerText(session.SetupAccess)))) ||
		(!setup && (session.Phone == (Handle{}) || session.Refresh != "" || session.SetupAccess != "" || session.ReturnTarget != "")) {
		return phoneSession{}, portal.ErrDenied
	}
	return session, nil
}

func (s phoneSession) valid(now time.Time, ttl time.Duration) bool {
	return !s.Created.After(now) && now.Before(s.Created.Add(ttl)) && len(s.CSRF) == 43
}

func (p phoneRecord) active(now time.Time) bool {
	return !p.Removed && !p.SetupAt.After(now) && now.Before(p.SetupAt.Add(phoneLifetime))
}

// Hold the enrollment lock through file creation and the database commit.
func (g phoneGate) enroll(ctx context.Context, id Handle, save func(context.Context, pgx.Tx) error) error {
	s := g.store
	var created bool
	err := g.runPhoneWork(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := save(ctx, tx); err != nil {
			return err
		}
		err := s.allow.create(ctx, id)
		created = err == nil
		return err
	})
	if err != nil && created {
		_ = s.allow.remove(context.WithoutCancel(ctx), id)
		return errPhoneEnrollmentUnconfirmed
	}
	return err
}
