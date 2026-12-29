package apiserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/uuid"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const (
	duetWriteTimeout  = 30 * time.Second
	duetSettleTimeout = 10 * time.Second
)

// createDuetSession owns admission for the direct Duet route while createMu
// is held. A ledger conflict starts the checks again with fresh live reads.
func (s *Server) createDuetSession(ctx context.Context, w http.ResponseWriter, c *caller, sess *v1alpha1.AgentSession, req apiv1.CreateSessionRequest) (int, any, error) {
	attempt := string(uuid.NewUUID())
	key, hash := "", requestHash(req)
	if req.IdempotencyKey != "" {
		digest := sha256.Sum256([]byte(c.parent + "\x00" + req.IdempotencyKey))
		key = hex.EncodeToString(digest[:])
		hash = sess.Annotations[v1alpha1.AnnotationRequestHash]
	}
	for range duetLedgerRetries {
		cm, entry, err := s.readDuetLedger(ctx)
		if err != nil {
			return 0, nil, err
		}
		policy, err := s.currentCallerPolicy(ctx, c)
		if err != nil {
			return 0, nil, err
		}
		sessions, err := s.listDuetAdmissionSessions(ctx)
		if err != nil {
			return 0, nil, err
		}
		now := s.now().UTC()
		entry.observe(sessions, now)
		if key != "" {
			if replay, err := duetCreateRetry(entry, sessions, req.IdempotencyKey, key, hash); replay != nil || err != nil {
				if replay != nil && replay.Annotations[duetCreateAttempt] != "" {
					s.settleDuetCharge(ctx, replay.Annotations[duetCreateAttempt], duetCreated)
				}
				return createRetryResponse(w, replay, err)
			}
		}
		if err := s.admitCreateDirect(ctx, c, sess); err != nil {
			return 0, nil, err
		}
		if err := s.admitCreateResources(ctx, sess); err != nil {
			return 0, nil, err
		}
		if err := s.admitDuetStart(ctx, policy.Spec, string(sess.Spec.Agent), now); err != nil {
			return 0, nil, err
		}

		if len(entry.Charges) >= int(*policy.Spec.MaxStartsPerDay) {
			return 0, nil, tooManyRequests("Claude Duet start ledger is full: CallerPolicy permits at most %d starts in 24 hours", *policy.Spec.MaxStartsPerDay)
		}
		if err := entry.checkCapacity(sessions, "", policy.Spec.MaxConcurrent); err != nil {
			return 0, nil, err
		}
		name, err := duetSessionName(sess.Spec.Repo, now, entry, sessions)
		if err != nil {
			return 0, nil, err
		}
		sess.Name = name
		if err := refuseReservedSessionName(name); err != nil {
			return 0, nil, err
		}
		if sess.Annotations == nil {
			sess.Annotations = map[string]string{}
		}
		sess.Annotations[duetCreateAttempt] = attempt
		if err := checkAgentd(sess); err != nil {
			return 0, nil, err
		}
		ch := duetCharge{ID: attempt, At: entry.Clock, Key: key, Hash: hash, Name: name, Attempt: attempt, State: duetPending}
		entry.Charges = append(entry.Charges, ch)
		if err := s.writeDuetLedger(ctx, cm, entry); err != nil {
			if apierrors.IsConflict(err) {
				continue
			}
			return 0, nil, err
		}

		if err := s.writeDuetSession(ctx, sess, c, ch); err != nil {
			return 0, nil, err
		}
		s.Log.Info("session created", "session", sess.Name, "caller", c.String(), "repo", sess.Spec.Repo,
			"agent", sess.Spec.Agent, "mode", sess.Spec.Mode, "model", sess.Spec.Model, "depth", c.depth)
		w.Header().Set("Location", apiv1.SessionPath(sess.Name))
		return http.StatusCreated, view(sess, false), nil
	}
	return 0, nil, duetLedgerUnavailable("is busy")
}

func duetCreateRetry(entry duetLedger, sessions duetSessions, label, key, hash string) (*v1alpha1.AgentSession, error) {
	conflict := func() error {
		return newError(http.StatusConflict, apiv1.CodeConflict, "idempotency key is bound to a different Claude Duet start")
	}
	var found *v1alpha1.AgentSession
	for _, sess := range sessions {
		if sess.Spec.Parent != duetAccount || sess.Labels[v1alpha1.LabelIdempotencyKey] != label || !duetUnfinished(sess) {
			continue
		}
		if found == nil || sess.CreationTimestamp.After(found.CreationTimestamp.Time) ||
			(sess.CreationTimestamp.Equal(&found.CreationTimestamp) && sess.Name > found.Name) {
			found = sess
		}
	}
	if found != nil {
		if found.Annotations[v1alpha1.AnnotationRequestHash] != hash {
			return nil, conflict()
		}
		return found, nil
	}
	for _, ch := range entry.Charges {
		if ch.pendingKey(key) {
			if ch.Hash != hash {
				return nil, conflict()
			}
			return nil, duetCreateUnconfirmed(ch.Name)
		}
	}
	return nil, nil
}

func duetSessionName(repo string, now time.Time, entry duetLedger, sessions duetSessions) (string, error) {
	free := func(name string) bool {
		return sessions[name] == nil && !slices.ContainsFunc(entry.Charges, func(ch duetCharge) bool {
			return ch.Name == name
		}) && !slices.ContainsFunc(entry.Workers, func(hold duetWorkerHold) bool { return hold.Name == name })
	}
	base := generatedName(repo, now)
	if free(base) {
		return base, nil
	}
	for i := 2; i <= nameAttempts; i++ {
		if name := fmt.Sprintf("%s-%d", base, i); free(name) {
			return name, nil
		}
	}
	return "", newError(http.StatusConflict, apiv1.CodeConflict, "no free Claude Duet session name after %s-%d; try again", base, nameAttempts)
}

func (s *Server) writeDuetSession(ctx context.Context, sess *v1alpha1.AgentSession, c *caller, ch duetCharge) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), duetWriteTimeout)
	err := s.createWithCallerCap(writeCtx, sess, c)
	cancel()
	switch {
	case err == nil:
		s.settleDuetCharge(ctx, ch.Attempt, duetCreated)
		return nil
	case definiteSessionWriteRefusal(err):
		s.settleDuetCharge(ctx, ch.Attempt, duetFailed)
		if apierrors.IsAlreadyExists(err) {
			return newError(http.StatusConflict, apiv1.CodeConflict, "Claude Duet session name %s became occupied; retry with the same idempotency key", ch.Name)
		}
		return fromKubeError(err, "create Claude Duet session")
	default:
		s.settleDuetCharge(ctx, ch.Attempt, duetUnknown)
		s.Log.Error(err, "Claude Duet session create unconfirmed", "session", ch.Name)
		return duetCreateUnconfirmed(ch.Name)
	}
}

func duetCreateUnconfirmed(name string) *apiError {
	return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet start for %s is unconfirmed; its charge and capacity reservation are retained", name)
}

// Settling records the write outcome without changing the daily charge.
func (s *Server) settleDuetCharge(ctx context.Context, attempt, state string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), duetSettleTimeout)
	defer cancel()
	s.finishDuetAdmission(ctx, func(entry *duetLedger) bool {
		idx := slices.IndexFunc(entry.Charges, func(current duetCharge) bool {
			return current.Attempt == attempt && current.holdsSlot() && current.State != state
		})
		if idx == -1 {
			return false
		}
		entry.Charges[idx].State = state
		return true
	})
}

func (s *Server) finishDuetAdmission(ctx context.Context, settle func(*duetLedger) bool) {
	var err error
	for range duetLedgerRetries {
		cm, entry, readErr := s.readDuetLedger(ctx)
		if readErr != nil {
			err = readErr
			break
		}
		if !settle(&entry) {
			return
		}
		err = s.writeDuetLedger(ctx, cm, entry)
		if err == nil {
			return
		}
		if !apierrors.IsConflict(err) {
			break
		}
	}
	s.Log.Error(err, "could not settle Claude Duet ledger admission")
}
