package controller

import (
	"context"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/podexec"
)

const (
	codexStopHoldAnnotation   = v1alpha1.LabelPrefix + "codex-stop-recovery-hold"
	codexStopHoldCreateFailed = "CodexStopRecoveryHoldCreateFailed"
	codexStopHoldEnded        = "CodexStopRecoveryHoldEnded"
	codexStopHoldImagePull    = "CodexStopRecoveryImagePullFailed"
	codexStopHoldProbeFailed  = "CodexStopRecoveryHoldProbeFailed"
	codexStopHoldImageRepair  = "CodexStopRecoveryHoldImageRepair"
	codexStopHoldPullWait     = "Recovery is waiting: its saved recovery image cannot be downloaded."
	codexStopHoldProbeWait    = "Recovery is waiting for the hold pod's protected capability and saved image digest."
	codexStopHoldRepairBase   = "Resume is waiting for image repair. The recovery computer reported a different image than the one saved for this stop. Your saved files and history are kept."
	codexStopHoldRepairWait   = codexStopHoldRepairBase + " This build cannot repair it yet."
)

var codexStopHoldCommand = []string{codexStopTini, "--", podexec.AgentdPath}

func codexStopHoldAdmitted(op *v1alpha1.CodexRemoteStopStatus) bool {
	return op.RecoveryHoldRescueAttempted != nil && *op.RecoveryHoldRescueAttempted
}

func codexStopHoldUnadmitted(op *v1alpha1.CodexRemoteStopStatus) bool {
	return op.RecoveryHoldRescueAttempted != nil && !*op.RecoveryHoldRescueAttempted
}

func codexStopHoldPullBlocked(pod *corev1.Pod) bool {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == ContainerName && status.State.Waiting != nil {
			switch status.State.Waiting.Reason {
			case "ErrImagePull", "ImagePullBackOff", "ErrImageNeverPull":
				return true
			}
		}
	}
	return false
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
	c := s.Status.CodexRemoteStopCapability
	if !codexStopSourceExitRecorded(op) || op.RecoveryHoldAck != nil ||
		c.ImageDigest != op.RecoveryImageDigest || c.PodUID == op.PodUID && !codexStopSourceCapabilityMatches(s) ||
		admitted && !codexStopHoldCapabilityMatches(s) ||
		!codexStopHomeMatches(s, v.home, op.HomeClaimName, op.HomeClaimUID) {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, v.pod)
	}
	if !codexStopTerminationMatches(op) && !r.codexStopAckAuthorized(op.RecoveryAck) {
		return r.blockCodexStop(ctx, s, codexStopAckRefused, r.codexStopAckRefusal(v, op.RecoveryAck), codexStopRetry, v.pod)
	}
	if v.pod == nil {
		if !codexStopHoldUnadmitted(op) && !codexStopHoldTerminationMatches(op) {
			return r.requireCodexStopRecovery(ctx, v)
		}
		if op.RecoveryHoldRemovalPending {
			return r.blockCodexStop(ctx, s, codexStopHoldImageRepair, codexStopHoldRepairWait, codexStopRetry, nil)
		}
		if op.RecoveryHoldUID != "" {
			return r.enterCodexStopRecoveryHold(ctx, v, nil)
		}
		return r.createCodexStopRecoveryHold(ctx, v)
	}
	pod := v.pod
	if !v.isRecoveryHold() || op.RecoveryHoldUID != "" && string(pod.UID) != op.RecoveryHoldUID {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, pod)
	}
	if op.RecoveryHoldRemovalPending {
		if codexStopHoldUnadmitted(op) {
			return r.removeCodexStopUnadmittedHold(ctx, v)
		}
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, pod)
	}
	if !pod.DeletionTimestamp.IsZero() {
		return r.blockCodexStop(ctx, s, codexStopRecoveryHolding, codexStopHoldWait, codexStopRetry, pod)
	}
	if wait := r.codexStopBackoff.remaining(v.backoffKey(), r.clock()); wait > 0 {
		_, _, block := codexStopStatus(s, &s.Status)
		return r.blockCodexStop(ctx, s, block.Reason, block.Message, ctrl.Result{RequeueAfter: wait}, pod)
	}
	if op.RecoveryHoldUID == "" || pod.Spec.NodeName != "" && op.RecoveryHoldNodeUID == "" && codexStopHoldUnadmitted(op) {
		nodeUID := r.codexStopNodeUID(ctx, pod.Spec.NodeName, "")
		if !codexStopHoldUnadmitted(op) {
			return r.blockCodexStop(ctx, s, codexStopRecoveryHolding, codexStopHoldWait, codexStopRetry, pod)
		}
		if op.RecoveryHoldUID != "" && nodeUID == "" {
			return r.backOffCodexStopHold(ctx, v, codexStopRecoveryHolding, codexStopHoldWait)
		}
		next := s.DeepCopy()
		next.Status.CodexRemoteStop.RecoveryHoldUID = string(pod.UID)
		if nodeUID != "" {
			next.Status.CodexRemoteStop.RecoveryHoldNodeName = pod.Spec.NodeName
			next.Status.CodexRemoteStop.RecoveryHoldNodeUID = nodeUID
		}
		observeCodexStopPod(next, pod)
		setCodexStopBlocked(next, codexStopRecoveryHolding, codexStopHoldWait)
		return r.saveCodexStopHoldProgress(ctx, v, next)
	}
	if podEnded(pod) || op.RecoveryHoldTerminated != nil {
		return r.reconcileCodexStopEndedHold(ctx, v)
	}
	if !admitted && !codexStopHoldUnadmitted(op) {
		return r.blockCodexStop(ctx, s, codexStopRecoveryRequired, codexStopTargetMissing, codexStopRetry, pod)
	}
	if codexStopHoldUnadmitted(op) && codexStopHoldPullBlocked(pod) {
		// Retain the exact pod for kubelet's normal pull retry. In particular,
		// pod phase and image-pull status cannot authorize a Delete or establish
		// that no container has ever run.
		return r.blockCodexStop(ctx, s, codexStopHoldImagePull, codexStopHoldPullWait, codexStopRetry, pod)
	}
	if pod.Spec.NodeName == "" || podNeverStarted(pod) || rescuer == nil {
		return r.blockCodexStop(ctx, s, codexStopRecoveryHolding, codexStopHoldWait, codexStopRetry, pod)
	}
	if !v.matchesRecoveryHold() {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, pod)
	}
	if r.codexStopNodeUID(ctx, op.RecoveryHoldNodeName, "") != op.RecoveryHoldNodeUID {
		if codexStopHoldUnadmitted(op) {
			return r.backOffCodexStopHold(ctx, v, codexStopConflictReason, codexStopConflictMessage)
		}
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, pod)
	}
	return r.attemptCodexStopRecoveryHold(ctx, v, rescuer)
}

// Binding, confirmed termination and a committed removal decision advance
// this hold. A reason change alone does not restart its retry schedule.
func (r *Reconciler) saveCodexStopHoldProgress(ctx context.Context, before *codexStopView, next *v1alpha1.AgentSession) (ctrl.Result, bool, error) {
	live, err := r.writeCodexStopLifecycleAcknowledged(ctx, before, next)
	if live != nil && err == nil {
		r.codexStopBackoff.clear(before.backoffKey())
	}
	return r.codexStopLifecycleWriteResult(ctx, before, live, err)
}

func (r *Reconciler) backOffCodexStopHold(ctx context.Context, v *codexStopView, reason, message string) (ctrl.Result, bool, error) {
	wait := r.codexStopBackoff.fail(v.backoffKey(), reason, r.clock(), codexStopBackoffInitial)
	return r.blockCodexStop(ctx, v.s, reason, message, ctrl.Result{RequeueAfter: wait}, v.pod)
}

func (r *Reconciler) removeCodexStopUnadmittedHold(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	s := v.s
	if !v.matchesRecoveryHold() {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry, v.pod)
	}
	if v.pod.DeletionTimestamp.IsZero() {
		if err := deletePod(ctx, r.Client, s, v.pod, v); err != nil {
			if apierrors.IsConflict(err) {
				return codexStopReread, true, nil
			}
			return r.blockCodexStop(ctx, s, codexStopDeleteFailed,
				truncate("Could not remove the unadmitted recovery hold. HOME is retained. "+err.Error()), codexStopRetry, v.pod)
		}
	}
	return r.blockCodexStop(ctx, s, codexStopHoldImageRepair, codexStopHoldRepairWait, codexStopRetry, v.pod)
}

func (r *Reconciler) reconcileCodexStopEndedHold(ctx context.Context, v *codexStopView) (ctrl.Result, bool, error) {
	s, op := v.s, v.s.Status.CodexRemoteStop
	proof, err := r.codexStopEndedEvidence(ctx, v)
	if err != nil {
		message := truncate("The recovery hold pod ended before recovery completed. HOME is retained. " + err.Error())
		if codexStopHoldUnadmitted(op) {
			return r.backOffCodexStopHold(ctx, v, codexStopHoldEnded, message)
		}
		return r.blockCodexStop(ctx, s, codexStopHoldEnded, message, codexStopRetry, v.pod)
	}
	if op.RecoveryHoldTerminated == nil {
		next := s.DeepCopy()
		next.Status.CodexRemoteStop.RecoveryHoldTerminated = proof
		observeCodexStopPod(next, v.pod)
		setCodexStopBlocked(next, codexStopHoldEnded, "The ended recovery hold is confirmed stopped. HOME still needs rescue.")
		return r.saveCodexStopHoldProgress(ctx, v, next)
	}
	v.ended = proof
	if err := deletePod(ctx, r.Client, s, v.pod, v); err != nil {
		if apierrors.IsConflict(err) {
			return codexStopReread, true, nil
		}
		return r.blockCodexStop(ctx, s, codexStopDeleteFailed,
			truncate("Could not remove the confirmed ended recovery hold. HOME still needs rescue. "+err.Error()), codexStopRetry, v.pod)
	}
	return r.blockCodexStop(ctx, s, codexStopHoldEnded,
		"Waiting for the confirmed ended recovery hold to disappear. HOME still needs rescue.", codexStopRetry, v.pod)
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
	live, err := r.readCodexStopLifecycle(ctx, s)
	if err != nil {
		return r.reportCodexStopReadError(ctx, s, err)
	}
	if live == nil || live.s.ResourceVersion != s.ResourceVersion || live.pod != nil {
		return codexStopReread, true, nil
	}
	if !codexStopHomeMatches(live.s, live.home, op.HomeClaimName, op.HomeClaimUID) ||
		(live.s.ResizeHomeUID() != "" && !MatchesSessionHome(live.s, live.home)) {
		return r.blockCodexStop(ctx, live.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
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
		image := codexStopPullableImage(probe.PodImage, probe.ImageID)
		if image == "" {
			// A complete reference in the saved repository can prove a
			// different manifest. A bare hash only maps when it equals the pin.
			repo, _, _ := strings.Cut(op.RecoveryImageDigest, "@")
			image = codexStopPullableImage(repo, probe.ImageID)
		}
		if err != nil || image == "" {
			return r.backOffCodexStopHold(ctx, v, codexStopHoldProbeFailed, codexStopHoldProbeWait)
		}
		current, err := r.readCodexStopView(ctx, s, v.pod)
		if err != nil {
			return r.reportCodexStopReadError(ctx, s, err)
		}
		if current == nil || current.s.ResourceVersion != s.ResourceVersion || !current.matchesRecoveryHold() ||
			codexStopObservedImage(current.pod) != codexStopObservedImage(v.pod) || podEnded(current.pod) {
			return codexStopReread, true, nil
		}
		if r.codexStopNodeUID(ctx, op.RecoveryHoldNodeName, "") != op.RecoveryHoldNodeUID {
			return r.backOffCodexStopHold(ctx, current, codexStopConflictReason, codexStopConflictMessage)
		}
		if image != op.RecoveryImageDigest {
			// Commit a removal decision from the same Session resourceVersion
			// used for false-to-true admission. Only one can win the write.
			next.Status.CodexRemoteStop.RecoveryHoldRemovalPending = true
			observeCodexStopPod(next, current.pod)
			setCodexStopBlocked(next, codexStopHoldImageRepair, codexStopHoldRepairWait)
			return r.saveCodexStopHoldProgress(ctx, current, next)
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
	r.codexStopBackoff.clear(v.backoffKey())
	if !confirmed.matchesAttemptTarget() || podEnded(confirmed.pod) {
		return codexStopRetry, true, nil
	}
	return r.runCodexStop(ctx, confirmed, rescuer)
}
