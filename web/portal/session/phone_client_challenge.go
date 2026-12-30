package session

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

const phoneClientChallengeHeader = 8 + len(Handle{})

var errPhoneClientProofRepeated = fmt.Errorf("client proof already recorded: %w", portal.ErrDenied)

type phoneClientChallenge struct {
	id     Handle
	expiry time.Time
}

type phoneOpeningUse struct {
	phone  Handle
	expiry time.Time
}

type phoneOpeningUses struct {
	mu     sync.Mutex
	proofs map[Handle]phoneOpeningUse
}

// Reserve verified openings before recording use in PostgreSQL. Keep known
// uses through expiry even if PostgreSQL loses the use row.
func (u *phoneOpeningUses) remember(now time.Time, proof phoneClientChallenge, phone Handle) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !now.Before(proof.expiry) {
		return portal.ErrDenied
	}
	count := 0
	for id, use := range u.proofs {
		if !now.Before(use.expiry) {
			delete(u.proofs, id)
		} else if use.phone == phone {
			count++
		}
	}
	if _, used := u.proofs[proof.id]; used {
		return errPhoneClientProofRepeated
	}
	if count >= phoneChallengeCap || len(u.proofs) >= phoneEnrollmentCap*phoneChallengeCap {
		return portal.ErrUnavailable
	}
	if u.proofs == nil {
		u.proofs = make(map[Handle]phoneOpeningUse)
	}
	u.proofs[proof.id] = phoneOpeningUse{phone: phone, expiry: proof.expiry}
	return nil
}

func (h *phoneHTTP) recordOpeningUse(ctx context.Context, proof phoneClientChallenge, phone Handle) error {
	if err := h.openingUses.remember(h.now(), proof, phone); err != nil {
		return err
	}
	err := h.gate.store.recordClientUse(ctx, "open-use", proof, phone)
	if err != nil && !errors.Is(err, errPhoneClientProofRepeated) {
		// No session can result from the failed write. Preserve the old
		// retry behavior when storage has not reported a prior use.
		h.openingUses.mu.Lock()
		delete(h.openingUses.proofs, proof.id)
		h.openingUses.mu.Unlock()
	}
	return err
}

func (s phoneStore) sealClientChallenge(kind string, browser Handle, expiry time.Time, payload any) (string, error) {
	_, id, err := randomHandle()
	if err != nil {
		return "", err
	}
	sealed, err := s.db.encrypt(s.row("approval_client/"+kind, id, browser, expiry, false), payload)
	if err != nil {
		return "", err
	}
	header := binary.BigEndian.AppendUint64(nil, uint64(expiry.UnixMicro()))
	header = append(header, id[:]...)
	return base64.RawURLEncoding.EncodeToString(append(header, sealed...)), nil
}

func (s phoneStore) openClientChallenge(kind string, browser Handle, text string, out any) (phoneClientChallenge, error) {
	// The expiry and handle travel with the ciphertext and are authenticated
	// as associated data, along with the purpose, browser, person and generation.
	if len(text) > 4096 {
		return phoneClientChallenge{}, portal.ErrDenied
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil || len(data) <= phoneClientChallengeHeader {
		return phoneClientChallenge{}, portal.ErrDenied
	}
	proof := phoneClientChallenge{
		id:     Handle(data[8:phoneClientChallengeHeader]),
		expiry: time.UnixMicro(int64(binary.BigEndian.Uint64(data[:8]))).UTC(),
	}
	if !s.db.now().Before(proof.expiry) ||
		s.db.decrypt(s.row("approval_client/"+kind, proof.id, browser, proof.expiry, false), data[phoneClientChallengeHeader:], out) != nil {
		return phoneClientChallenge{}, portal.ErrDenied
	}
	return proof, nil
}

func (s phoneStore) checkUnusedOpen(ctx context.Context, tx pgx.Tx, proof phoneClientChallenge) error {
	var used bool
	if tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM portal.approval_challenges
		WHERE handle=$1 AND generation=$2)`, proof.id[:], s.db.generation).Scan(&used) != nil {
		return portal.ErrUnavailable
	}
	if used || !s.db.now().Before(proof.expiry) {
		return portal.ErrDenied
	}
	return nil
}

// The unique handle makes one proof win across replicas. Call this only after
// the credential is verified. Opening capacity is scoped to the proven phone.
func (s phoneStore) recordClientUse(ctx context.Context, kind string, proof phoneClientChallenge, phone Handle) error {
	sealed, err := s.db.encrypt(s.row("approval_use/"+kind, proof.id, phone, proof.expiry, false), struct{}{})
	if err != nil {
		return err
	}
	var repeated bool
	err = s.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		err := s.insertChallenge(ctx, tx, kind, proof.id, phone, proof.expiry, sealed)
		repeated = errors.Is(err, errPhoneClientProofRepeated)
		return err
	})
	if repeated {
		return errPhoneClientProofRepeated
	}
	return err
}
