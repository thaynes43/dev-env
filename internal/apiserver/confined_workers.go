package apiserver

import (
	"context"
	"net/http"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/summonledger"
)

// Worker reservations share the ledger's compare-and-set with coordinator
// admissions. They reserve a worker slot on one exact root and carry no daily
// coordinator charge. Create and resume use the same worker cap.
type duetWorkerHold struct {
	Attempt   string    `json:"attempt"`
	ParentUID types.UID `json:"parentUID"`
	Name      string    `json:"name"`
	At        time.Time `json:"at"`
	Key       string    `json:"key,omitempty"`
	ResumeUID types.UID `json:"resumeUID,omitempty"`
	ResumeRV  string    `json:"resumeResourceVersion,omitempty"`
}

func (hold duetWorkerHold) valid(clock time.Time) bool {
	return summonledger.DispatchIDPattern.MatchString(hold.Attempt) && hold.ParentUID != "" &&
		len(validation.IsDNS1123Label(hold.Name)) == 0 && !hold.At.IsZero() && !hold.At.After(clock) &&
		(hold.ResumeUID == "") == (hold.ResumeRV == "") &&
		(hold.Key == "" || (hold.ResumeUID == "" && len(validation.IsValidLabelValue(hold.Key)) == 0))
}

func (hold duetWorkerHold) observed(sessions duetSessions, now time.Time) bool {
	sess := sessions.sessions[hold.Name]
	if sess != nil && hold.ResumeUID != "" {
		return sess.UID != hold.ResumeUID || sess.ResourceVersion != hold.ResumeRV || now.Sub(hold.At) >= duetSlotTimeout
	}
	if sess != nil && hold.ResumeUID == "" && sess.Spec.Confined &&
		sess.Annotations[callerParentUID] == string(hold.ParentUID) && sess.Annotations[duetCreateAttempt] == hold.Attempt {
		return true
	}
	return now.Sub(hold.At) >= duetSlotTimeout
}

func (e duetLedger) checkWorkerCapacity(parent *v1alpha1.AgentSession, held duetWorkerHold, sessions duetSessions, policy *v1alpha1.CallerPolicy) error {
	if parent.Spec.Limits == nil || parent.Spec.Limits.MaxWorkers == nil || *parent.Spec.Limits.MaxWorkers < 1 ||
		*parent.Spec.Limits.MaxWorkers > frontDoorCallers[duetAccount].maxWorkers {
		return forbidden("the Claude Duet coordinator has no valid worker cap")
	}
	cap := min(*parent.Spec.Limits.MaxWorkers, policy.Spec.MaxWorkers)
	used := 0
	for _, hold := range e.Workers {
		if hold.ParentUID != parent.UID {
			continue
		}
		if (held.ResumeUID != "" && held.ResumeUID == hold.ResumeUID) || (held.Key != "" && held.Key == hold.Key) {
			return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "a matching Claude Duet worker operation is unconfirmed")
		}
		used++
	}
	for _, sess := range sessions.sessions {
		if confinedChild(parent, sess) && sess.UID != held.ResumeUID && sessions.unfinished(sess) {
			used++
		}
	}
	if used >= int(cap) {
		return tooManyRequests("the Claude Duet coordinator has reached its %d unfinished worker limit", cap)
	}
	return nil
}

func (s *Server) createConfinedChild(ctx context.Context, w http.ResponseWriter, c *caller, sess *v1alpha1.AgentSession, req apiv1.CreateSessionRequest) (int, any, error) {
	attempt := string(uuid.NewUUID())
	for range duetLedgerRetries {
		cm, entry, err := s.readDuetLedger(ctx)
		if err != nil {
			return 0, nil, err
		}
		p, err := s.confinedPolicy(ctx, c.session)
		if err != nil {
			return 0, nil, err
		}
		sessions, err := s.listDuetAdmissionSessions(ctx)
		if err != nil {
			return 0, nil, err
		}
		now := s.now().UTC()
		entry.observe(sessions, now)
		if req.IdempotencyKey != "" {
			for _, child := range sessions.sessions {
				if confinedChild(c.session, child) && sessions.unfinished(child) && child.Labels[v1alpha1.LabelIdempotencyKey] == req.IdempotencyKey {
					if child.Annotations[v1alpha1.AnnotationRequestHash] != sess.Annotations[v1alpha1.AnnotationRequestHash] {
						return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "idempotency key is bound to a different Claude Duet worker start")
					}
					return createRetryResponse(w, child, nil)
				}
			}
		}
		if !slices.Contains(p.Spec.Models, sess.Spec.Model) || sess.Spec.Limits == nil || sess.Spec.Limits.Timeout == nil {
			return 0, nil, forbidden("Claude Duet CallerPolicy changed during worker admission")
		}
		timeout, _ := time.ParseDuration(p.Spec.MaxTimeout)
		if sess.Spec.Limits.Timeout.Duration > timeout {
			return 0, nil, forbidden("Claude Duet CallerPolicy changed during worker admission")
		}
		if err := s.admitDuetStart(ctx, p.Spec, string(sess.Spec.Agent), now); err != nil {
			return 0, nil, err
		}
		hold := duetWorkerHold{Attempt: attempt, ParentUID: c.session.UID, Key: req.IdempotencyKey, At: entry.Clock}
		if err := entry.checkWorkerCapacity(c.session, hold, sessions, p); err != nil {
			return 0, nil, err
		}
		if err := s.admitCreateDirect(ctx, c, sess); err != nil {
			return 0, nil, err
		}
		name := protocol.ConfinedSessionName(attempt)
		if sessions.sessions[name] != nil {
			return 0, nil, newError(http.StatusConflict, apiv1.CodeConflict, "Claude Duet session name is already in use")
		}
		sess.Name, hold.Name = name, name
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
		entry.Workers = append(entry.Workers, hold)
		// Start the executor write deadline before persisting its reservation.
		// A delayed ledger acknowledgement cannot give the write a fresh window.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), duetWriteTimeout)
		if err := s.writeDuetLedger(ctx, cm, entry); err != nil {
			cancel()
			if apierrors.IsConflict(err) {
				continue
			}
			return 0, nil, err
		}
		if err := s.reserveConfinedRescueDirectory(writeCtx, sess.Name); err != nil {
			cancel()
			s.settleDuetWorker(ctx, attempt)
			return 0, nil, err
		}
		if current, err := s.confinedPolicy(writeCtx, c.session); err != nil || current.UID != p.UID || current.ResourceVersion != p.ResourceVersion {
			cancel()
			s.settleDuetWorker(ctx, attempt)
			if err != nil {
				return 0, nil, err
			}
			return 0, nil, forbidden("Claude Duet CallerPolicy changed during worker admission")
		}
		err = s.createWithCallerCap(writeCtx, sess, c)
		cancel()
		if err == nil || definiteSessionWriteRefusal(err) {
			s.settleDuetWorker(ctx, attempt)
		}
		if err != nil {
			return 0, nil, fromKubeError(err, "create Claude Duet worker")
		}
		w.Header().Set("Location", apiv1.SessionPath(sess.Name))
		return http.StatusCreated, view(sess, false), nil
	}
	return 0, nil, duetLedgerUnavailable("is busy")
}

func (s *Server) patchDuetWorkerResume(ctx context.Context, parent, orig, next *v1alpha1.AgentSession) error {
	attempt := string(uuid.NewUUID())
	for range duetLedgerRetries {
		cm, entry, err := s.readDuetLedger(ctx)
		if err != nil {
			return err
		}
		p, err := s.confinedPolicy(ctx, parent)
		if err != nil {
			return err
		}
		sessions, err := s.listDuetAdmissionSessions(ctx)
		if err != nil {
			return err
		}
		current := sessions.sessions[orig.Name]
		if current == nil || !confinedChild(parent, current) {
			return confinedDenied()
		}
		if current.UID != orig.UID || current.ResourceVersion != orig.ResourceVersion {
			return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("agentsessions").GroupResource(), orig.Name,
				newError(http.StatusConflict, apiv1.CodeConflict, "Claude Duet worker changed during resume admission"))
		}
		entry.observe(sessions, s.now().UTC())
		hold := duetWorkerHold{
			Attempt: attempt, ParentUID: parent.UID, Name: orig.Name, At: entry.Clock,
			ResumeUID: orig.UID, ResumeRV: orig.ResourceVersion,
		}
		if err := entry.checkWorkerCapacity(parent, hold, sessions, p); err != nil {
			return err
		}
		entry.Workers = append(entry.Workers, hold)
		// Start the executor write deadline before persisting its reservation.
		// A delayed ledger acknowledgement cannot give the write a fresh window.
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), duetWriteTimeout)
		if err := s.writeDuetLedger(ctx, cm, entry); err != nil {
			cancel()
			if apierrors.IsConflict(err) {
				continue
			}
			return err
		}
		err = s.Client.Patch(writeCtx, next, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
		cancel()
		if err == nil || apierrors.IsConflict(err) || definiteSessionWriteRefusal(err) {
			s.settleDuetWorker(ctx, attempt)
		}
		return err
	}
	return duetLedgerUnavailable("is busy")
}

func (s *Server) settleDuetWorker(ctx context.Context, attempt string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), duetSettleTimeout)
	defer cancel()
	s.finishDuetAdmission(ctx, func(entry *duetLedger) bool {
		idx := slices.IndexFunc(entry.Workers, func(hold duetWorkerHold) bool { return hold.Attempt == attempt })
		if idx == -1 {
			return false
		}
		entry.Workers = slices.Delete(entry.Workers, idx, idx+1)
		return true
	})
}
