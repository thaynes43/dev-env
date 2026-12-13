package controller

import (
	"context"
	"errors"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
)

const (
	codexStopRecoveryRequired = "CodexStopRecoveryRequired"
	codexStopTargetMissing    = "The recorded pod or its completed rescue could not be confirmed. Recovery is required before another pod can start."
	codexStopRemovalWaiting   = "Stop and rescue are recorded. Waiting for the recorded pod to finish removal."
)

var errCodexStopActive = errors.New("the active Codex stop must finish before ordinary lifecycle work")

// A mutable status field cannot make an eligible Session's latch disappear.
func codexStopScope(s *v1alpha1.AgentSession) bool {
	return codexworkbench.IsHost(s) && s.Spec.Workspace == nil
}

func codexStopPending(s *v1alpha1.AgentSession) bool {
	op := s.Status.CodexRemoteStop
	return codexStopScope(s) && op != nil &&
		(op.Phase != v1alpha1.CodexRemoteStopComplete || !codexStopDecisionRecorded(s))
}

func codexStopRecordsChanged(s, live *v1alpha1.AgentSession) bool {
	return codexStopScope(live) &&
		(!apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop, live.Status.CodexRemoteStop) ||
			!apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStopCapability, live.Status.CodexRemoteStopCapability))
}

func codexStopSourceBound(s *v1alpha1.AgentSession) bool {
	op := s.Status.CodexRemoteStop
	c := s.Status.CodexRemoteStopCapability
	return op != nil && c != nil && op.Version == protocol.CodexStopRecoveryProtocol &&
		c.Version == protocol.CodexStopRecoveryProtocol && c.SessionUID == string(s.UID) &&
		c.HomeClaimName == HomeClaimName(s.Name) && c.HomeClaimUID != "" &&
		codexStopRequest(op).Valid() && op.SessionUID == c.SessionUID &&
		op.HomeClaimName == c.HomeClaimName && op.HomeClaimUID == c.HomeClaimUID &&
		op.NodeName != "" && op.NodeUID != "" && op.RecoveryImageDigest != "" &&
		codexStopPullableImage(op.RecoveryImageDigest, op.RecoveryImageDigest) == op.RecoveryImageDigest &&
		(op.PodRole == v1alpha1.CodexRemoteStopExecutor || op.PodRole == v1alpha1.CodexRemoteStopHold) &&
		!op.StartedAt.IsZero() && !op.LastAttemptAt.Before(&op.StartedAt)
}

func codexStopSourceCapabilityMatches(s *v1alpha1.AgentSession) bool {
	op, c := s.Status.CodexRemoteStop, s.Status.CodexRemoteStopCapability
	return codexStopSourceBound(s) && op.PodUID == c.PodUID && op.NodeName == c.NodeName &&
		op.NodeUID == c.NodeUID && op.RecoveryImageDigest == c.ImageDigest
}

func codexStopDecisionRecorded(s *v1alpha1.AgentSession) bool {
	if !codexStopSourceBound(s) {
		return false
	}
	op := s.Status.CodexRemoteStop
	receipt, ref := op.Receipt, op.Rescue
	if receipt == nil || receipt.Version != protocol.CodexStopRecoveryProtocol ||
		receipt.OperationID != op.OperationID || receipt.SessionUID != op.SessionUID ||
		ref == nil || ref.PodUID != receipt.PodUID || ref.Stamp == "" || len(ref.Stamp) > 128 ||
		ref.Generation < 1 || ref.Generation > s.Generation || op.RemovalCommittedAt.IsZero() ||
		op.RemovalCommittedAt.Before(&op.LastAttemptAt) {
		return false
	}
	if receipt.PodUID != op.PodUID || op.Terminated != nil || op.RecoveryAck != nil || op.RecoveryHoldUID != "" {
		// Recovery holds admitted from verified source exit use a separate lane.
		return false
	}
	switch v1alpha1.RescueResult(ref.Result) {
	case v1alpha1.RescueCleanAndPushed, v1alpha1.RescueVerified, v1alpha1.RescueFailed:
		return true
	default:
		return false
	}
}

func codexStopCompletedRescue(s *v1alpha1.AgentSession) bool {
	op := s.Status.CodexRemoteStop
	rec := s.Status.Rescue
	return codexStopDecisionRecorded(s) && rec != nil && !rec.Superseded &&
		rec.PodUID == op.Rescue.PodUID && rec.Generation == op.Rescue.Generation &&
		rec.Stamp == op.Rescue.Stamp && string(rec.Result) == op.Rescue.Result &&
		rec.At != nil && rec.At.Equal(op.RemovalCommittedAt)
}

func codexStopHomeMatches(s *v1alpha1.AgentSession, home *corev1.PersistentVolumeClaim, name, uid string) bool {
	return home != nil && uid != "" && name == HomeClaimName(s.Name) && home.Name == name &&
		home.Namespace == s.Namespace && string(home.UID) == uid && home.DeletionTimestamp.IsZero() &&
		controlledBySessionObject(home, s)
}

func (v *codexStopView) matchesSourcePod() bool {
	op, c := v.s.Status.CodexRemoteStop, v.s.Status.CodexRemoteStopCapability
	return codexStopSourceCapabilityMatches(v.s) && v.matchesCapability(c) && codexStopUsesHome(v.s, v.pod, v.home) &&
		(op.PodRole == v1alpha1.CodexRemoteStopHold) == isHoldPod(v.pod) &&
		CodexStopPodNamed(v.s, v.pod) && codexStopProtectedExec(v.pod)
}

// readCodexStopLifecycle reads the actual object at the pod name, including
// a foreign object or one already terminating. Only a direct NotFound proves
// absence of the name.
func (r *Reconciler) readCodexStopLifecycle(ctx context.Context, s *v1alpha1.AgentSession) (*codexStopView, error) {
	if r.APIReader == nil {
		return nil, errCodexStopRead
	}
	var live v1alpha1.AgentSession
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &live); err != nil {
		return nil, codexStopReadError("Session", err)
	}
	if live.UID != s.UID || live.Generation != s.Generation {
		return nil, nil
	}
	v := &codexStopView{s: &live}
	var pod corev1.Pod
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &pod); err == nil {
		v.pod = &pod
	} else if !apierrors.IsNotFound(err) {
		return nil, codexStopReadError("pod", err)
	}
	var home corev1.PersistentVolumeClaim
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: HomeClaimName(s.Name)}, &home); err == nil {
		v.home = &home
	} else if !apierrors.IsNotFound(err) {
		return nil, codexStopReadError("HOME claim", err)
	}
	return v, nil
}

func (r *Reconciler) reconcileCodexStopOperation(ctx context.Context, s *v1alpha1.AgentSession, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	v, err := r.readCodexStopLifecycle(ctx, s)
	if err != nil {
		return r.reportCodexStopReadError(ctx, s, err)
	}
	if v == nil {
		return codexStopReread, true, nil
	}
	current := v.s
	op := current.Status.CodexRemoteStop
	if privateHistoryProtected(current) || !codexStopSourceBound(current) {
		return r.blockCodexStop(ctx, current, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	switch op.Phase {
	case v1alpha1.CodexRemoteStopComplete:
		if !codexStopDecisionRecorded(current) {
			return r.blockCodexStop(ctx, current, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
		}
		if v.pod != nil && (string(v.pod.UID) == op.Receipt.PodUID || string(v.pod.UID) == op.PodUID) {
			return r.blockCodexStop(ctx, current, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
		}
		if codexStopRecordsChanged(s, current) {
			return codexStopReread, true, nil
		}
		return ctrl.Result{}, false, nil
	case v1alpha1.CodexRemoteStopRemovalCommitted:
		return r.finishCodexStopRemoval(ctx, v)
	case v1alpha1.CodexRemoteStopPending:
		if v.pod == nil || string(v.pod.UID) != op.PodUID {
			return r.requireCodexStopRecovery(ctx, v)
		}
		return r.advanceCodexStop(ctx, current, v.pod, rescuer)
	case v1alpha1.CodexRemoteStopRecoveryRequired:
		return r.blockCodexStop(ctx, current, codexStopRecoveryRequired, codexStopTargetMissing, codexStopRetry)
	default:
		return r.blockCodexStop(ctx, current, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
}

func (r *Reconciler) finishCodexStopRemoval(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	s, pod := v.s, v.pod
	op := s.Status.CodexRemoteStop
	if !codexStopCompletedRescue(s) || !codexStopSourceCapabilityMatches(s) ||
		pod != nil && string(pod.UID) != op.Receipt.PodUID {
		return r.requireCodexStopRecovery(ctx, v)
	}
	if !codexStopHomeMatches(s, v.home, op.HomeClaimName, op.HomeClaimUID) {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if pod == nil {
		return r.completeCodexStop(ctx, v)
	}
	if !v.matchesSourcePod() || r.codexStopNodeUID(ctx, op.NodeName, op.NodeUID) != op.NodeUID {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if pod.DeletionTimestamp.IsZero() {
		if err := deletePod(ctx, r.Client, s, pod, v); err != nil {
			if apierrors.IsConflict(err) {
				return codexStopReread, true, nil
			}
			return ctrl.Result{}, true, err
		}
	}
	return r.blockCodexStop(ctx, s, codexStopPendingReason, codexStopRemovalWaiting, codexStopRetry)
}

func (r *Reconciler) requireCodexStopRecovery(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	next := v.s.DeepCopy()
	op := next.Status.CodexRemoteStop
	op.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	op.Receipt, op.Rescue, op.RemovalCommittedAt = nil, nil, nil
	setCodexStopBlocked(next, codexStopRecoveryRequired, codexStopTargetMissing)
	result, err := r.writeStatus(ctx, next, codexStopRetry)
	return result, true, err
}

func (r *Reconciler) completeCodexStop(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	next := v.s.DeepCopy()
	next.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopComplete
	if condition := meta.FindStatusCondition(next.Status.Conditions, ConditionRemovalBlocked); condition != nil &&
		condition.Reason == codexStopPendingReason {
		meta.RemoveStatusCondition(&next.Status.Conditions, ConditionRemovalBlocked)
	}
	next.Status.PodName, next.Status.NodeName, next.Status.Revision, next.Status.PendingReason = "", "", "", ""
	if next.Spec.OperatingMode == v1alpha1.OperatingModeSuspended && next.DeletionTimestamp.IsZero() && next.Status.SuspendedAt == nil {
		at := metav1.NewTime(r.clock())
		next.Status.SuspendedAt = &at
	}
	expected := next.Status.CodexRemoteStop.DeepCopy()
	if err := r.Client.Status().Update(ctx, next); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return codexStopReread, true, nil
		}
		return ctrl.Result{}, true, err
	}
	live, err := r.readCodexStopLifecycle(ctx, v.s)
	if err != nil {
		return r.reportCodexStopReadError(ctx, next, err)
	}
	if live == nil {
		return codexStopReread, true, nil
	}
	if !apiequality.Semantic.DeepEqual(expected, next.Status.CodexRemoteStop) ||
		!apiequality.Semantic.DeepEqual(expected, live.s.Status.CodexRemoteStop) ||
		codexStopRecordsChanged(next, live.s) || !codexStopCompletedRescue(live.s) {
		return r.reportCodexStopCondition(ctx, live.s, codexStopRecordUnpersisted,
			"The completed Codex stop could not be confirmed. Check the AgentSession CRD copy.", codexStopRetry)
	}
	if live.pod != nil || !codexStopHomeMatches(live.s, live.home, expected.HomeClaimName, expected.HomeClaimUID) {
		return r.blockCodexStop(ctx, live.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	// The next reconcile must independently observe Complete before creating.
	return codexStopReread, true, nil
}
