package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const (
	codexStopExitUnverified  = "CodexStopExitUnverified"
	codexStopRecoveryHolding = "CodexStopRecoveryHold"
	codexStopHoldWait        = "Recovery is waiting for a capable hold pod to save work on the original HOME."
)

func codexStopTerminationMatches(op *v1alpha1.CodexRemoteStopStatus) bool {
	evidence := op.Terminated
	return evidence != nil && evidence.Version == protocol.CodexStopRecoveryProtocol &&
		evidence.PodUID == op.PodUID && evidence.NodeUID == op.NodeUID &&
		evidence.PodResourceVersion != "" && evidence.NodeResourceVersion != "" && evidence.LeaseResourceVersion != "" &&
		!evidence.ObservedAt.IsZero() && !evidence.LeaseRenewedAt.IsZero() &&
		!evidence.LeaseRenewedAt.After(evidence.ObservedAt.Time) &&
		evidence.ObservedAt.Sub(evidence.LeaseRenewedAt.Time) <= 40*time.Second &&
		evidence.NodeReady && evidence.AllContainersTerminated
}

func (r *Reconciler) codexStopEndedEvidence(ctx context.Context, v *codexStopView) (*v1alpha1.CodexRemoteStopTermination, error) {
	op := v.s.Status.CodexRemoteStop
	if !v.matchesSourcePod() || !podEnded(v.pod) {
		return nil, errors.New("the original terminal pod and HOME binding could not be confirmed")
	}
	node, lease, now, err := executorNodeLive(ctx, r.APIReader, op.NodeName, r.clock)
	if err != nil {
		return nil, err
	}
	if string(node.UID) != op.NodeUID {
		return nil, errors.New("the node UID differs from the recorded node")
	}
	if err := allContainersTerminated(v.pod); err != nil {
		return nil, err
	}
	// Refuse the kubelet's explicit unknown marker even if a finish time
	// accompanies it. The shared verifier's historical rules stay separate.
	for _, statuses := range [][]corev1.ContainerStatus{v.pod.Status.ContainerStatuses, v.pod.Status.InitContainerStatuses, v.pod.Status.EphemeralContainerStatuses} {
		for _, status := range statuses {
			if status.State.Terminated.Reason == containerStatusUnknown {
				return nil, errors.New("the kubelet reported an unknown container termination")
			}
		}
	}
	return &v1alpha1.CodexRemoteStopTermination{
		Version: protocol.CodexStopRecoveryProtocol, PodUID: op.PodUID, NodeUID: op.NodeUID,
		PodResourceVersion: v.pod.ResourceVersion, NodeResourceVersion: node.ResourceVersion, LeaseResourceVersion: lease.ResourceVersion,
		LeaseRenewedAt: metav1.NewTime(lease.Spec.RenewTime.UTC().Truncate(time.Second)), ObservedAt: metav1.NewTime(now.Truncate(time.Second)),
		NodeReady: true, AllContainersTerminated: true,
	}, nil
}

// A capability may have been stored immediately before the pod ended. Start
// the verified-exit path without dispatching into its terminated container.
func (r *Reconciler) recordCodexStopEndedIntent(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	next := v.s.DeepCopy()
	now := metav1.NewTime(r.clock().Truncate(time.Second))
	next.Status.CodexRemoteStop = newCodexStopOperation(next.Status.CodexRemoteStopCapability, codexStopPodRole(v.pod), now)
	candidate := *v
	candidate.s = next
	if _, err := r.codexStopEndedEvidence(ctx, &candidate); err != nil {
		return r.waitForCodexStopExit(ctx, v, err)
	}
	observeCodexStopPod(next, v.pod)
	setCodexStopBlocked(next, codexStopPendingReason, "The ended pod's HOME is waiting for recovery rescue.")
	return r.saveCodexStopLifecycle(ctx, v, next)
}

func (r *Reconciler) reconcileCodexStopEndedSource(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	op := v.s.Status.CodexRemoteStop
	if op.Terminated != nil {
		return r.removeCodexStopEndedPod(ctx, v)
	}
	proof, err := r.codexStopEndedEvidence(ctx, v)
	if err != nil {
		return r.waitForCodexStopExit(ctx, v, err)
	}
	next := v.s.DeepCopy()
	next.Status.CodexRemoteStop.Terminated = proof
	next.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	observeCodexStopPod(next, v.pod)
	setCodexStopBlocked(next, codexStopRecoveryRequired, "The original pod's containers are confirmed stopped. HOME still needs rescue.")
	return r.saveCodexStopLifecycle(ctx, v, next)
}

func (r *Reconciler) removeCodexStopEndedPod(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	proof, err := r.codexStopEndedEvidence(ctx, v)
	if err != nil {
		return r.waitForCodexStopExit(ctx, v, err)
	}
	v.ended = proof
	if v.pod.DeletionTimestamp.IsZero() {
		if err := deletePod(ctx, r.Client, v.s, v.pod, v); err != nil {
			if apierrors.IsConflict(err) {
				return codexStopReread, true, nil
			}
			return r.blockCodexStop(ctx, v.s, codexStopDeleteFailed,
				truncate("Could not remove the confirmed ended pod. HOME still needs rescue. "+err.Error()), codexStopRetry, v.pod)
		}
	}
	return r.blockCodexStop(ctx, v.s, codexStopRecoveryRequired,
		"Waiting for the confirmed ended pod to disappear. HOME still needs rescue.", codexStopRetry, v.pod)
}

func (r *Reconciler) waitForCodexStopExit(ctx context.Context, v *codexStopView, err error) (ctrl.Result, bool, error) {
	// The details come from the bound kubelet evidence verifier. The status
	// stays bounded when the read itself returns an API error.
	msg := truncate(fmt.Sprintf("Waiting to verify that every original container stopped. HOME is retained. %v", err))
	return r.blockCodexStop(ctx, v.s, codexStopExitUnverified, msg, codexStopRetry, v.pod)
}

func (r *Reconciler) reconcileCodexStopRecoveryRequired(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	s, op := v.s, v.s.Status.CodexRemoteStop
	if op.RecoveryAck == nil && op.RecoveryHoldUID == "" && op.RecoveryHoldRescueAttempted == nil && codexStopSourceCapabilityMatches(s) {
		switch {
		case v.pod != nil && string(v.pod.UID) == op.PodUID && podEnded(v.pod):
			return r.reconcileCodexStopEndedSource(ctx, v)
		case v.pod == nil && codexStopTerminationMatches(op) && codexStopHomeMatches(s, v.home, op.HomeClaimName, op.HomeClaimUID):
			next := s.DeepCopy()
			next.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopRecoveryHold
			attempted := false
			next.Status.CodexRemoteStop.RecoveryHoldRescueAttempted = &attempted
			observeCodexStopPod(next, nil)
			setCodexStopBlocked(next, codexStopRecoveryHolding, codexStopHoldWait)
			return r.saveCodexStopLifecycle(ctx, v, next)
		}
	}
	return r.blockCodexStop(ctx, s, codexStopRecoveryRequired, codexStopTargetMissing, codexStopRetry, v.pod)
}

func (r *Reconciler) writeCodexStopLifecycleAcknowledged(ctx context.Context, before *codexStopView, next *v1alpha1.AgentSession) (*codexStopView, error) {
	expected := next.DeepCopy()
	if err := r.Client.Status().Update(ctx, next); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	live, err := r.readCodexStopLifecycle(ctx, before.s)
	if err != nil || live == nil {
		return nil, err
	}
	if codexStopRecordsChanged(expected, next) || codexStopRecordsChanged(expected, live.s) ||
		!apiequality.Semantic.DeepEqual(expected.Status.Rescue, next.Status.Rescue) ||
		!apiequality.Semantic.DeepEqual(expected.Status.Rescue, live.s.Status.Rescue) {
		return live, errCodexStopUnpersisted
	}
	return live, nil
}

func (r *Reconciler) saveCodexStopLifecycle(ctx context.Context, before *codexStopView, next *v1alpha1.AgentSession) (ctrl.Result, bool, error) {
	live, err := r.writeCodexStopLifecycleAcknowledged(ctx, before, next)
	switch {
	case errors.Is(err, errCodexStopUnpersisted):
		return r.reportCodexStopCondition(ctx, live.s, codexStopRecordUnpersisted,
			"The Codex stop recovery record could not be confirmed after the write. Check the AgentSession CRD copy.", codexStopRetry)
	case errors.Is(err, errCodexStopRead):
		return r.reportCodexStopReadError(ctx, before.s, err)
	default:
		return codexStopReread, true, err
	}
}

func clearCodexStopBlock(s *v1alpha1.AgentSession) {
	c := meta.FindStatusCondition(s.Status.Conditions, ConditionRemovalBlocked)
	if c == nil {
		return
	}
	switch c.Reason {
	case codexStopPendingReason, codexStopConflictReason, codexStopRecordUnpersisted, codexStopReadUnavailable,
		codexStopRecoveryRequired, codexStopExitUnverified, codexStopRecoveryHolding,
		codexStopHoldCreateFailed, codexStopDeleteFailed, codexStopHoldEnded:
		meta.RemoveStatusCondition(&s.Status.Conditions, ConditionRemovalBlocked)
	}
}
