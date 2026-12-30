package apiserver

import (
	"context"
	"net/http"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func (s *Server) patchDuetResume(ctx context.Context, c *caller, orig, next *v1alpha1.AgentSession) error {
	hold := duetResume{Name: orig.Name, UID: orig.UID, RV: orig.ResourceVersion}
	for range duetLedgerRetries {
		cm, entry, err := s.readDuetLedger(ctx)
		if err != nil {
			return err
		}
		policy, err := s.currentCallerPolicy(ctx, c)
		if err != nil {
			return err
		}
		sessions, err := s.listDuetAdmissionSessions(ctx)
		if err != nil {
			return err
		}
		current := sessions.sessions[hold.Name]
		if current == nil || current.UID != hold.UID || current.ResourceVersion != hold.RV {
			return apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("agentsessions").GroupResource(), hold.Name,
				newError(http.StatusConflict, apiv1.CodeConflict, "Claude Duet session changed during resume admission"))
		}

		if err := s.checkDuetStartSpend(ctx, policy.Spec, string(current.Spec.Agent), current.Spec.Model, s.now()); err != nil {
			return err
		}
		entry.observe(sessions, s.now().UTC())
		hold.At = entry.Clock
		if slices.ContainsFunc(entry.Resumes, func(pending duetResume) bool { return pending.Name == hold.Name }) {
			return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet resume for %s is unconfirmed; its capacity reservation is retained", hold.Name)
		}
		if err := entry.checkCapacity(sessions, hold.UID, policy.Spec.MaxConcurrent); err != nil {
			return err
		}
		entry.Resumes = append(entry.Resumes, hold)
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

		if err = s.checkConfinedResume(writeCtx, orig); err == nil {
			_, err = s.currentCallerPolicy(writeCtx, c)
		}
		if err == nil {
			err = s.Client.Patch(writeCtx, next, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
		}
		cancel()
		if err == nil || apierrors.IsConflict(err) || definiteSessionWriteRefusal(err) {
			settleCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), duetSettleTimeout)
			defer cancel()
			s.finishDuetAdmission(settleCtx, func(entry *duetLedger) bool {
				idx := slices.IndexFunc(entry.Resumes, func(saved duetResume) bool {
					// Match the optimistic patch and this reservation's instant.
					// Equal compares the instant across serialization.
					return saved.Name == hold.Name && saved.UID == hold.UID && saved.RV == hold.RV && saved.At.Equal(hold.At)
				})
				if idx == -1 {
					return false
				}
				entry.Resumes = slices.Delete(entry.Resumes, idx, idx+1)
				return true
			})
		}
		return err
	}
	return duetLedgerUnavailable("is busy")
}
