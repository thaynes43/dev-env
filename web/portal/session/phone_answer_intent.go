package session

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

var errPhoneAnswerUnconfirmed = errors.New("phone answer awaiting confirmation")
var errPhoneApprovePending = errors.New("earlier approval awaiting confirmation")

const phoneAnswerRetryDelay = 10 * time.Second

type phoneAnswerIntent struct {
	Digest  [32]byte
	Attempt time.Time
	Settled bool
}

func (s phoneStore) answerIntent(ctx context.Context, tx pgx.Tx, id Handle) (phoneAnswerIntent, bool, error) {
	var intent phoneAnswerIntent
	var expiry time.Time
	var data []byte
	err := tx.QueryRow(ctx, "SELECT expires_at,payload FROM portal.sessions WHERE handle=$1 AND generation=$2 AND version=1",
		id[:], s.db.generation).Scan(&expiry, &data)
	if errors.Is(err, pgx.ErrNoRows) {
		return intent, false, nil
	}
	if err != nil || s.db.decrypt(s.row("sessions/approval-intent", id, Handle{}, expiry, false), data, &intent) != nil {
		return intent, false, portal.ErrUnavailable
	}
	return intent, true, nil
}

func phoneAnswerKey(id string) Handle { return sha256.Sum256([]byte("approval-answer/" + id)) }

func lockPhoneAnswer(ctx context.Context, tx pgx.Tx, askID string) error {
	if _, err := tx.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock(pg_catalog.hashtextextended($1,21906))", askID); err != nil {
		return portal.ErrUnavailable
	}
	return nil
}

func phoneAnswerDigest(digest string, request apiv1.AskAnswerRequest) ([32]byte, error) {
	data, err := json.Marshal(struct {
		Digest  string
		Request apiv1.AskAnswerRequest
	}{digest, request})
	if err != nil {
		return [32]byte{}, portal.ErrUnavailable
	}
	return sha256.Sum256(data), nil
}

// Keep the exact decision durable before sending it. If a response is lost,
// a different decision fails even from another phone. An identical retry
// first reads the operator's current record and waits out the bounded send.
func (s phoneStore) reserveAnswer(ctx context.Context, tx pgx.Tx, ask apiv1.Ask, digest string, request apiv1.AskAnswerRequest) (phoneAnswerIntent, error) {
	binding, err := phoneAnswerDigest(digest, request)
	if err != nil {
		return phoneAnswerIntent{}, err
	}
	id := phoneAnswerKey(ask.ID)
	if err := lockPhoneAnswer(ctx, tx, ask.ID); err != nil {
		return phoneAnswerIntent{}, err
	}
	now := s.db.now().UTC().Truncate(time.Microsecond)
	wanted := phoneAnswerIntent{Digest: binding, Attempt: now}
	current, found, err := s.answerIntent(ctx, tx, id)
	if err != nil {
		return phoneAnswerIntent{}, err
	}
	if found {
		if current.Digest != wanted.Digest {
			if !current.Settled && request.Approved != nil && !*request.Approved {
				approve := true
				request.Approved = &approve
				earlier, err := phoneAnswerDigest(digest, request)
				if err != nil {
					return phoneAnswerIntent{}, err
				}
				if current.Digest == earlier {
					return phoneAnswerIntent{}, errPhoneApprovePending
				}
			}
			return phoneAnswerIntent{}, portal.ErrDenied
		}
		if current.Settled || now.Before(current.Attempt.Add(phoneAnswerRetryDelay)) {
			return phoneAnswerIntent{}, errPhoneAnswerUnconfirmed
		}
		if err = s.clearAnswerIntent(ctx, tx, id); err != nil {
			return phoneAnswerIntent{}, err
		}
	} else if err = admitPortalInsert(ctx, tx, "sessions"); err != nil {
		return phoneAnswerIntent{}, err
	}
	expiry := ask.ExpiresAt.UTC().Truncate(time.Microsecond)
	if ask.Type == apiv1.AskTypeGrant {
		// The operator's grant Ask has no clock expiry. A confirmed answer or
		// terminal reply clears this row, an unknown outcome stays reserved.
		expiry = time.Date(9999, time.December, 31, 0, 0, 0, 0, time.UTC)
	}
	return wanted, s.putAnswerIntent(ctx, tx, id, expiry, wanted)
}

func (s phoneStore) putAnswerIntent(ctx context.Context, tx pgx.Tx, id Handle, expiry time.Time, intent phoneAnswerIntent) error {
	sealed, err := s.db.encrypt(s.row("sessions/approval-intent", id, Handle{}, expiry, false), intent)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO portal.sessions (handle,generation,version,expires_at,payload) VALUES ($1,$2,1,$3,$4)",
		id[:], s.db.generation, expiry, sealed)
	return insertError(err)
}

func (s phoneStore) settleAnswer(ctx context.Context, tx pgx.Tx, id Handle, intent phoneAnswerIntent) error {
	if err := s.clearAnswerIntent(ctx, tx, id); err != nil {
		return err
	}
	intent.Settled = true
	// Protect reads that started before the answer was recorded. Once this
	// window passes, a new authorized read sees the operator's terminal state.
	expiry := s.db.now().UTC().Truncate(time.Microsecond).Add(phoneSessionTTL)
	return s.putAnswerIntent(ctx, tx, id, expiry, intent)
}

func (s phoneStore) clearAnswerIntent(ctx context.Context, tx pgx.Tx, id Handle) error {
	if _, err := tx.Exec(ctx, "DELETE FROM portal.sessions WHERE handle=$1 AND generation=$2", id[:], s.db.generation); err != nil {
		return portal.ErrUnavailable
	}
	return nil
}
