package controller

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

const (
	codexStopAckCondition     = "CodexStopRecoveryAcknowledged"
	codexStopAckRefused       = "CodexStopAcknowledgementRefused"
	codexStopAckActorUnset    = "No incident identity is configured to accept the recovery acknowledgement. HOME is retained."
	codexStopAckHoldPresent   = "The acknowledged recovery hold pod is still present. HOME is retained."
	codexStopAckActorMismatch = "The recovery acknowledgement actor does not match the configured incident identity. HOME is retained."
	codexStopAckPodPresent    = "The acknowledged source pod is still present. HOME is retained."
	codexStopAckNameOccupied  = "The recovery acknowledgement is waiting because the pod name is still occupied. HOME is retained."
	codexStopAckBindingWait   = "The current recovery binding does not permit use of the acknowledgement. HOME is retained."
	codexStopAckWait          = "Recovery is waiting for verified writer exit. HOME is retained. A human acknowledgement requires the approved incident identity and admission policy."
)

func codexStopAckBound(op *v1alpha1.CodexRemoteStopStatus, ack *v1alpha1.CodexRemoteStopAck, podUID, nodeUID string, since metav1.Time) bool {
	return ack != nil && podUID != "" && nodeUID != "" &&
		ack.OperationID == op.OperationID && ack.SessionUID == op.SessionUID && ack.HomeClaimUID == op.HomeClaimUID &&
		ack.PodUID == podUID && ack.NodeUID == nodeUID && ack.WriterExit &&
		ack.Actor != "" && len(ack.Actor) <= 253 && ack.EvidenceRef != "" && len(ack.EvidenceRef) <= 512 &&
		!ack.At.IsZero() && !ack.At.Before(&since)
}

func codexStopSourceExitRecorded(op *v1alpha1.CodexRemoteStopStatus) bool {
	return codexStopTerminationMatches(op) || codexStopAckBound(op, op.RecoveryAck, op.PodUID, op.NodeUID, op.StartedAt)
}

func (r *Reconciler) codexStopAckAuthorized(ack *v1alpha1.CodexRemoteStopAck) bool {
	return r.codexStopAckActor != "" && ack != nil && ack.Actor == r.codexStopAckActor
}

func (r *Reconciler) codexStopAckRefusal(v *codexStopView, ack *v1alpha1.CodexRemoteStopAck) string {
	switch {
	case r.codexStopAckActor == "":
		return codexStopAckActorUnset
	case !r.codexStopAckAuthorized(ack):
		return codexStopAckActorMismatch
	case v.pod == nil:
		return codexStopAckBindingWait
	case ack.PodUID == string(v.pod.UID):
		if ack.PodUID == v.s.Status.CodexRemoteStop.PodUID {
			return codexStopAckPodPresent
		}
		return codexStopAckHoldPresent
	default:
		return codexStopAckNameOccupied
	}
}

// Source evidence remains in the operation. The durable transition consumes
// it once and the condition records the last acknowledgement accepted here.
// The private incident reference stays out of the public-facing diagnostics.
func (r *Reconciler) enterCodexStopRecoveryHold(ctx context.Context, v *codexStopView, ack *v1alpha1.CodexRemoteStopAck) (ctrl.Result, bool, error) {
	next := v.s.DeepCopy()
	op := next.Status.CodexRemoteStop
	op.Phase = v1alpha1.CodexRemoteStopRecoveryHold
	op.RecoveryHoldRescueAttempted = new(false)
	op.RecoveryHoldRemovalPending = false
	op.RecoveryHoldUID, op.RecoveryHoldNodeName, op.RecoveryHoldNodeUID = "", "", ""
	op.RecoveryHoldAck, op.RecoveryHoldTerminated = nil, nil
	observeCodexStopPod(next, nil)
	setCodexStopBlocked(next, codexStopRecoveryHolding, codexStopHoldWait)
	note := ""
	if ack != nil {
		note = truncate(fmt.Sprintf("Writer exit for pod %s in operation %s acknowledged by %s. HOME still needs rescue.", ack.PodUID, ack.OperationID, ack.Actor))
		meta.SetStatusCondition(&next.Status.Conditions, metav1.Condition{
			Type: codexStopAckCondition, Status: metav1.ConditionTrue, Reason: codexStopAckCondition,
			Message: note, ObservedGeneration: next.Generation,
		})
	}
	live, err := r.writeCodexStopLifecycleAcknowledged(ctx, v, next)
	if err == nil && live != nil {
		old := v.s.Status.CodexRemoteStop
		if old.RecoveryHoldUID != "" {
			r.codexStopBackoff.clear(codexStopBackoffKey{pod: types.UID(old.RecoveryHoldUID), holdOperation: old.OperationID})
		}
		if ack != nil {
			r.event(live.s, corev1.EventTypeNormal, "RecoverCodexStop", codexStopAckCondition, note)
		}
	}
	return r.codexStopLifecycleWriteResult(ctx, v, live, err)
}
