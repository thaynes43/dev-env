package controller

import (
	"context"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

const (
	codexStopHoldAnnotation   = v1alpha1.LabelPrefix + "codex-stop-recovery-hold"
	codexStopHoldCreateFailed = "CodexStopRecoveryHoldCreateFailed"
	codexStopHoldEnded        = "CodexStopRecoveryHoldEnded"
)

var codexStopHoldCommand = []string{codexStopTini, "--", codexStopAgentd}

func codexStopHoldAdmitted(op *v1alpha1.CodexRemoteStopStatus) bool {
	return op.RecoveryHoldRescueAttempted != nil && *op.RecoveryHoldRescueAttempted
}

func (v *codexStopView) isRecoveryHold() bool {
	s, pod, op := v.s, v.pod, v.s.Status.CodexRemoteStop
	return codexStopSourceBound(s) && pod != nil && isHoldPod(pod) &&
		pod.UID != "" && string(pod.UID) != op.PodUID && pod.Annotations[codexStopHoldAnnotation] == op.OperationID &&
		codexStopHomeMatches(s, v.home, op.HomeClaimName, op.HomeClaimUID) && codexStopUsesHome(s, pod, v.home) &&
		v.originalHome() && CodexStopPodNamed(s, pod) && codexStopProtectedExec(pod) &&
		len(pod.Spec.Containers) == 1 && len(pod.Spec.InitContainers) == 0 && len(pod.Spec.EphemeralContainers) == 0 &&
		pod.Spec.Containers[0].Image == op.RecoveryImageDigest && slices.Equal(pod.Spec.Containers[0].Command, codexStopHoldCommand) &&
		slices.Equal(pod.Spec.Containers[0].Args, HoldArgs)
}

func (v *codexStopView) matchesRecoveryHold() bool {
	op := v.s.Status.CodexRemoteStop
	return v.isRecoveryHold() && string(v.pod.UID) == op.RecoveryHoldUID && op.RecoveryHoldNodeUID != "" &&
		op.RecoveryHoldNodeName != "" && v.pod.Spec.NodeName == op.RecoveryHoldNodeName
}

func codexStopHoldCapabilityMatches(s *v1alpha1.AgentSession) bool {
	op, c := s.Status.CodexRemoteStop, s.Status.CodexRemoteStopCapability
	return codexStopSourceBound(s) && c.PodUID == op.RecoveryHoldUID && c.NodeName == op.RecoveryHoldNodeName &&
		c.NodeUID == op.RecoveryHoldNodeUID && c.ImageDigest == op.RecoveryImageDigest
}

func (v *codexStopView) matchesRecoveryHoldCapability() bool {
	return codexStopHoldCapabilityMatches(v.s) && v.matchesCapability(v.s.Status.CodexRemoteStopCapability)
}

func (r *Reconciler) reconcileCodexStopRecoveryHold(ctx context.Context, v *codexStopView, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	s, op := v.s, v.s.Status.CodexRemoteStop
	admitted := codexStopHoldAdmitted(op)
	if !codexStopTerminationMatches(op) || op.RecoveryAck != nil || op.RecoveryHoldAck != nil ||
		op.RecoveryHoldTerminated != nil || op.RecoveryHoldRescueAttempted == nil ||
		!admitted && !codexStopSourceCapabilityMatches(s) || admitted && !codexStopHoldCapabilityMatches(s) ||
		!codexStopHomeMatches(s, v.home, op.HomeClaimName, op.HomeClaimUID) {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, v.pod)
	}
	if admitted && (v.pod == nil || string(v.pod.UID) != op.RecoveryHoldUID) {
		return r.requireCodexStopRecovery(ctx, v)
	}
	if v.pod == nil {
		if op.RecoveryHoldUID != "" {
			// The only supported command admitted to this hold was the read-only
			// startup and probe. Retain the source proof and clear the absent slot.
			next := s.DeepCopy()
			next.Status.CodexRemoteStop.RecoveryHoldUID = ""
			next.Status.CodexRemoteStop.RecoveryHoldNodeName = ""
			next.Status.CodexRemoteStop.RecoveryHoldNodeUID = ""
			observeCodexStopPod(next, nil)
			setCodexStopBlocked(next, codexStopRecoveryHolding, codexStopHoldWait)
			return r.saveCodexStopLifecycle(ctx, v, next)
		}
		return r.createCodexStopRecoveryHold(ctx, v)
	}
	pod := v.pod
	if !v.isRecoveryHold() || op.RecoveryHoldUID != "" && string(pod.UID) != op.RecoveryHoldUID {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, pod)
	}
	if podEnded(pod) {
		return r.blockCodexStop(ctx, s, codexStopHoldEnded,
			"The recovery hold pod ended before recovery completed. HOME is retained.", codexStopRetry, pod)
	}
	if !pod.DeletionTimestamp.IsZero() || pod.Spec.NodeName == "" || podNeverStarted(pod) || rescuer == nil {
		return r.blockCodexStop(ctx, s, codexStopRecoveryHolding, codexStopHoldWait, codexStopRetry, pod)
	}
	if op.RecoveryHoldUID == "" {
		nodeUID := r.codexStopNodeUID(ctx, pod.Spec.NodeName, "")
		if nodeUID == "" || codexStopHoldAdmitted(op) {
			return r.blockCodexStop(ctx, s, codexStopRecoveryHolding, codexStopHoldWait, codexStopRetry, pod)
		}
		next := s.DeepCopy()
		next.Status.CodexRemoteStop.RecoveryHoldUID = string(pod.UID)
		next.Status.CodexRemoteStop.RecoveryHoldNodeName = pod.Spec.NodeName
		next.Status.CodexRemoteStop.RecoveryHoldNodeUID = nodeUID
		observeCodexStopPod(next, pod)
		setCodexStopBlocked(next, codexStopRecoveryHolding, codexStopHoldWait)
		return r.saveCodexStopLifecycle(ctx, v, next)
	}
	if !v.matchesRecoveryHold() || r.codexStopNodeUID(ctx, op.RecoveryHoldNodeName, "") != op.RecoveryHoldNodeUID {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, pod)
	}
	if wait := r.codexStopBackoff.remaining(v.backoffKey(), r.clock()); wait > 0 {
		return ctrl.Result{RequeueAfter: wait}, true, nil
	}
	return r.attemptCodexStopRecoveryHold(ctx, v, rescuer)
}

func (r *Reconciler) createCodexStopRecoveryHold(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	s, op := v.s, v.s.Status.CodexRemoteStop
	t, err := r.loadTemplates(ctx)
	if err != nil {
		return r.blockCodexStop(ctx, s, codexStopRecoveryHolding,
			"Recovery is waiting for readable hold pod templates. HOME is retained.", codexStopRetry, nil)
	}
	hold, err := buildHoldPod(s, t)
	if err != nil {
		return r.blockCodexStop(ctx, s, codexStopHoldCreateFailed,
			truncate("Could not build the Codex recovery hold. HOME is retained. "+err.Error()), codexStopRetry, nil)
	}
	if err := markCodexRemoteStopPod(hold, s); err != nil {
		return r.blockCodexStop(ctx, s, codexStopHoldCreateFailed,
			truncate("Could not prepare the Codex recovery hold for protected exec. HOME is retained. "+err.Error()), codexStopRetry, nil)
	}
	c := codexStopAgentContainer(hold)
	c.Image = op.RecoveryImageDigest
	c.Command = slices.Clone(codexStopHoldCommand)
	annotateCodexStopHome(hold, op.HomeClaimUID)
	hold.Annotations[codexStopHoldAnnotation] = op.OperationID
	if err := r.create(ctx, "Codex recovery hold", hold); err != nil {
		return r.blockCodexStop(ctx, s, codexStopHoldCreateFailed,
			truncate("Could not create the Codex recovery hold. HOME is retained. "+err.Error()), codexStopRetry, nil)
	}
	return r.blockCodexStop(ctx, s, codexStopRecoveryHolding, codexStopHoldWait, codexStopRetry, nil)
}

func (r *Reconciler) attemptCodexStopRecoveryHold(ctx context.Context, v *codexStopView, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	s, op := v.s, v.s.Status.CodexRemoteStop
	next := s.DeepCopy()
	if codexStopHoldAdmitted(op) {
		if !v.matchesRecoveryHoldCapability() {
			return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, v.pod)
		}
		wait := op.LastAttemptAt.Add(rescueRetry).Sub(r.clock())
		if at, failed := nextRescueRetry(s, r.holdRetry()); failed && s.Status.Rescue.PodUID == op.RecoveryHoldUID {
			wait = max(wait, at.Sub(r.clock()))
		}
		if wait > 0 {
			return r.blockCodexStop(ctx, s, codexStopRecoveryHolding, codexStopHoldWait, ctrl.Result{RequeueAfter: wait}, v.pod)
		}
	} else {
		probe, err := rescuer.ProbeCodexStopRecovery(ctx, r.APIReader, s, v.pod)
		if err != nil || codexStopPullableImage(probe.PodImage, probe.ImageID) != op.RecoveryImageDigest {
			return r.blockCodexStop(ctx, s, codexStopRecoveryHolding,
				"Recovery is waiting for the hold pod's protected capability and saved image digest.", codexStopRetry, v.pod)
		}
		current, err := r.readCodexStopView(ctx, s, v.pod)
		if err != nil {
			return r.reportCodexStopReadError(ctx, s, err)
		}
		if current == nil || current.s.ResourceVersion != s.ResourceVersion || !current.matchesRecoveryHold() ||
			codexStopObservedImage(current.pod) != codexStopObservedImage(v.pod) {
			return codexStopReread, true, nil
		}
		next.Status.CodexRemoteStopCapability = current.capability(probe, op.RecoveryImageDigest, op.RecoveryHoldNodeUID)
		attempted := true
		next.Status.CodexRemoteStop.RecoveryHoldRescueAttempted = &attempted
	}
	next.Status.CodexRemoteStop.LastAttemptAt = metav1.NewTime(r.clock().Truncate(time.Second))
	observeCodexStopPod(next, v.pod)
	setCodexStopBlocked(next, codexStopRecoveryHolding, codexStopHoldWait)
	confirmed, err := r.writeCodexStopAcknowledged(ctx, v, next)
	if err != nil || confirmed == nil {
		return r.retryCodexStopAcknowledgement(ctx, v, confirmed, err)
	}
	if !confirmed.matchesAttemptTarget() || podEnded(confirmed.pod) {
		return codexStopRetry, true, nil
	}
	return r.runCodexStop(ctx, confirmed, rescuer)
}
