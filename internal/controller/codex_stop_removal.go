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
	codexStopDeleteFailed     = "CodexStopPodDeleteFailed"
)

var errCodexStopActive = errors.New("the active Codex stop must finish before ordinary lifecycle work")

// A mutable status field cannot make an eligible Session's latch disappear.
func codexStopScope(s *v1alpha1.AgentSession) bool {
	return codexworkbench.IsHost(s) && s.Spec.Workspace == nil
}

func codexStopPending(s *v1alpha1.AgentSession) bool {
	op := s.Status.CodexRemoteStop
	// The CRD requires a prior removal decision and bound evidence for Complete.
	// Recheck the decision before releasing the latch.
	return codexStopScope(s) && op != nil &&
		(op.Phase != v1alpha1.CodexRemoteStopComplete || !codexStopDecisionRecorded(s))
}

func codexStopRecordsChanged(s, live *v1alpha1.AgentSession) bool {
	return codexStopScope(live) &&
		(!apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop, live.Status.CodexRemoteStop) ||
			!apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStopCapability, live.Status.CodexRemoteStopCapability))
}

// Keep the HOME binding even during the interval between pod loss and a new
// qualification. The capability by itself did not admit a bound stop.
func codexStopRecordedHome(s *v1alpha1.AgentSession) (name, uid string, recorded bool) {
	if !codexStopScope(s) {
		return "", "", false
	}
	if op := s.Status.CodexRemoteStop; op != nil {
		return op.HomeClaimName, op.HomeClaimUID, true
	}
	if c := s.Status.CodexRemoteStopCapability; c != nil {
		return c.HomeClaimName, c.HomeClaimUID, true
	}
	return "", "", false
}

func codexStopCapabilityBound(s *v1alpha1.AgentSession) bool {
	c := s.Status.CodexRemoteStopCapability
	return c != nil && c.Version == protocol.CodexStopRecoveryProtocol && c.SessionUID == string(s.UID) &&
		c.PodUID != "" && c.HomeClaimName == HomeClaimName(s.Name) && c.HomeClaimUID != "" &&
		c.NodeName != "" && c.NodeUID != "" && !c.VerifiedAt.IsZero() && c.ImageID != "" &&
		c.ImageDigest != "" && codexStopPullableImage(c.ImageDigest, c.ImageDigest) == c.ImageDigest
}

func codexStopSourceBound(s *v1alpha1.AgentSession) bool {
	op := s.Status.CodexRemoteStop
	c := s.Status.CodexRemoteStopCapability
	return op != nil && codexStopCapabilityBound(s) && op.Version == protocol.CodexStopRecoveryProtocol &&
		(protocol.CodexStopBinding{OperationID: op.OperationID, SessionUID: op.SessionUID, PodUID: op.PodUID}).Valid() &&
		op.SessionUID == c.SessionUID &&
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
	if !codexStopSourceBound(s) || s.Status.CodexRemoteStop.RecoveryHoldRemovalPending {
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
	if op.RecoveryHoldUID != "" {
		// The CRD requires admission for recovery removal. The hold reconcile
		// also excludes terminated or acknowledged holds before committing rescue.
		return codexStopSourceExitRecorded(op) && op.RecoveryHoldAck == nil &&
			op.RecoveryHoldTerminated == nil && codexStopHoldAdmitted(op) &&
			receipt.PodUID != op.PodUID && receipt.PodUID == op.RecoveryHoldUID &&
			op.RecoveryHoldNodeName != "" && op.RecoveryHoldNodeUID != "" &&
			(ref.Result == string(v1alpha1.RescueCleanAndPushed) || ref.Result == string(v1alpha1.RescueVerified))
	}
	if receipt.PodUID != op.PodUID || op.Terminated != nil || op.RecoveryAck != nil ||
		op.RecoveryHoldRescueAttempted != nil || op.RecoveryHoldAck != nil || op.RecoveryHoldTerminated != nil {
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
	return codexStopSourceCapabilityMatches(v.s) && CodexStopPodNamed(v.s, v.pod) && codexStopProtectedExec(v.pod) &&
		op.PodRole == codexStopPodRole(v.pod) && codexStopUsesHome(v.s, v.pod, v.home) && v.matchesCapability(c)
}

func (v *codexStopView) matchesRemovalPod() bool {
	if v.s.Status.CodexRemoteStop.RecoveryHoldUID != "" {
		return v.matchesRecoveryHold() && v.matchesRecoveryHoldCapability()
	}
	return v.matchesSourcePod()
}

func (v *codexStopView) removalProved() bool {
	s, op := v.s, v.s.Status.CodexRemoteStop
	switch op.Phase {
	case v1alpha1.CodexRemoteStopRemovalCommitted:
		return codexStopCompletedRescue(s) && v.matchesRemovalPod()
	case v1alpha1.CodexRemoteStopRecoveryHold:
		if codexStopHoldUnadmitted(op) && op.RecoveryHoldRemovalPending {
			return v.matchesRecoveryHold()
		}
		return v.ended != nil && codexStopHoldTerminationMatches(op) && v.matchesRecoveryHold() &&
			v.ended.PodUID == op.RecoveryHoldUID && v.ended.NodeUID == op.RecoveryHoldNodeUID && v.ended.PodResourceVersion == v.pod.ResourceVersion
	case v1alpha1.CodexRemoteStopRecoveryRequired:
		return v.ended != nil && op.RecoveryHoldUID == "" &&
			codexStopTerminationMatches(op) && v.matchesSourcePod() &&
			v.ended.PodUID == op.PodUID && v.ended.NodeUID == op.NodeUID && v.ended.PodResourceVersion == v.pod.ResourceVersion
	default:
		return false
	}
}

func (r *Reconciler) reconcileCodexStopCapability(ctx context.Context, s *v1alpha1.AgentSession, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	v, err := r.readCodexStopLifecycle(ctx, s)
	if err != nil {
		return r.reportCodexStopReadError(ctx, s, err)
	}
	if v == nil {
		return codexStopReread, true, nil
	}
	if !codexStopCapabilityBound(v.s) || privateHistoryProtected(v.s) {
		return r.reportCodexStopCondition(ctx, v.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if codexStopRecordsChanged(s, v.s) {
		return codexStopReread, true, nil
	}
	return r.reconcileCodexStopSuccessor(ctx, v, rescuer)
}

// This path runs only with a capability and no active operation. A still
// present qualified pod retains its construction decision. A different pod
// must have been constructed on the original HOME before it can qualify.
func (r *Reconciler) reconcileCodexStopSuccessor(ctx context.Context, v *codexStopView, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	s, pod := v.s, v.pod
	if pod == nil || s.Status.ArchivedAt != nil {
		return ctrl.Result{}, false, nil
	}
	name, uid, _ := codexStopRecordedHome(s)
	if !controlledBySession(pod, s) || !codexStopHomeMatches(s, v.home, name, uid) ||
		!codexStopUsesHome(s, pod, v.home) || !v.originalHome() {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	c := s.Status.CodexRemoteStopCapability
	if c.PodUID == string(pod.UID) {
		if !v.matchesCapability(c) || !CodexStopPodNamed(s, pod) || !codexStopProtectedExec(pod) {
			return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
		}
		if podEnded(pod) && wantsPodGone(s) && pod.DeletionTimestamp.IsZero() {
			return r.recordCodexStopEndedIntent(ctx, v)
		}
		if pod.DeletionTimestamp.IsZero() && wantsPodGone(s) && needsRescue(s, pod, r.clock(), r.holdRetry()) {
			return r.advanceCodexStop(ctx, s, pod, rescuer)
		}
		// Only an ordinary hold with no stop intent can take D-55's resume
		// shortcut. An already terminating pod waits for its own final event.
		if wantsPodGone(s) && pod.DeletionTimestamp.IsZero() {
			return r.blockCodexStop(ctx, s, codexStopPendingReason, codexStopPendingMessage, codexStopRetry)
		}
		return ctrl.Result{}, false, nil
	}
	if rescuer != nil && codexStopShouldQualify(s, pod, r.clock(), r.holdRetry()) {
		return r.advanceCodexStop(ctx, s, pod, rescuer)
	}
	return ctrl.Result{}, false, nil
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
		return r.reportCodexStopCondition(ctx, current, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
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
		return r.reconcileCodexStopSuccessor(ctx, v, rescuer)
	case v1alpha1.CodexRemoteStopRemovalCommitted:
		return r.finishCodexStopRemoval(ctx, v)
	case v1alpha1.CodexRemoteStopPending:
		if v.pod == nil || string(v.pod.UID) != op.PodUID {
			return r.requireCodexStopRecovery(ctx, v)
		}
		if podEnded(v.pod) {
			return r.reconcileCodexStopEndedSource(ctx, v)
		}
		return r.advanceCodexStop(ctx, current, v.pod, rescuer)
	case v1alpha1.CodexRemoteStopRecoveryRequired:
		return r.reconcileCodexStopRecoveryRequired(ctx, v)
	case v1alpha1.CodexRemoteStopRecoveryHold:
		return r.reconcileCodexStopRecoveryHold(ctx, v, rescuer)
	default:
		return r.blockCodexStop(ctx, current, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
}

func (r *Reconciler) finishCodexStopRemoval(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	s, pod := v.s, v.pod
	op := s.Status.CodexRemoteStop
	c := s.Status.CodexRemoteStopCapability
	capabilityMatches := codexStopSourceCapabilityMatches(s)
	if op.RecoveryHoldUID != "" {
		capabilityMatches = codexStopHoldCapabilityMatches(s)
	}
	if !codexStopDecisionRecorded(s) || !capabilityMatches {
		return r.reportCodexStopCondition(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if !codexStopHomeMatches(s, v.home, op.HomeClaimName, op.HomeClaimUID) {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if pod != nil && string(pod.UID) != op.Receipt.PodUID {
		return r.blockCodexStop(ctx, s, codexStopConflictReason,
			"A different pod holds the name of the recorded pod. HOME is retained while recovery waits.", codexStopRetry)
	}
	if !codexStopCompletedRescue(s) {
		return r.requireCodexStopRecovery(ctx, v)
	}
	if pod == nil {
		return r.completeCodexStop(ctx, v)
	}
	if !v.matchesRemovalPod() || r.codexStopNodeUID(ctx, c.NodeName, c.NodeUID) != c.NodeUID {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if pod.DeletionTimestamp.IsZero() {
		if err := deletePod(ctx, r.Client, s, pod, v); err != nil {
			if apierrors.IsConflict(err) {
				return codexStopReread, true, nil
			}
			return r.blockCodexStop(ctx, s, codexStopDeleteFailed,
				truncate("Could not remove the recorded pod after rescue. HOME is retained. "+err.Error()), codexStopRetry, pod)
		}
	}
	return r.blockCodexStop(ctx, s, codexStopPendingReason, codexStopRemovalWaiting, codexStopRetry, pod)
}

func (r *Reconciler) requireCodexStopRecovery(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	next := v.s.DeepCopy()
	op := next.Status.CodexRemoteStop
	op.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	op.Receipt, op.Rescue, op.RemovalCommittedAt = nil, nil, nil
	observeCodexStopPod(next, nil)
	setCodexStopBlocked(next, codexStopRecoveryRequired, codexStopTargetMissing)
	result, err := r.writeStatus(ctx, next, codexStopRetry)
	return result, true, err
}

func (r *Reconciler) completeCodexStop(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	next := v.s.DeepCopy()
	next.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopComplete
	clearCodexStopBlock(next)
	observeCodexStopPod(next, nil)
	next.Status.PendingReason = ""
	phase, ready := podPhase(next, observation{
		pod: owned[*corev1.Pod]{missing: true}, claim: owned[*corev1.PersistentVolumeClaim]{obj: v.home},
	})
	next.Status.Phase = phase
	ready.Type, ready.ObservedGeneration = ConditionPodReady, next.Generation
	meta.SetStatusCondition(&next.Status.Conditions, ready)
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
