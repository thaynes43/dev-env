package controller

import (
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

const codexStopRecoveryMessage = "Resume needs recovery. We cannot confirm the old computer stopped. Your saved files and history are kept. Tom must arrange confirmation that its processes are gone and its work is saved before a new computer starts."

func isCodexStopBlock(reason string) bool {
	switch reason {
	case codexStopPendingReason, codexStopConflictReason, codexStopImageUnresolved, codexStopRecordUnpersisted,
		codexStopReadUnavailable, codexStopRecoveryRequired, codexStopExitUnverified, codexStopRecoveryHolding,
		codexStopHoldCreateFailed, codexStopDeleteFailed, codexStopHoldEnded,
		codexStopHoldProbeFailed, codexStopHoldImagePull, codexStopHoldImageRepair, codexStopAckRefused:
		return true
	}
	return false
}

func codexStopStatus(s *v1alpha1.AgentSession, st *v1alpha1.AgentSessionStatus) (v1alpha1.SessionPhase, string, metav1.Condition) {
	phase := v1alpha1.PhasePending
	if s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended && s.DeletionTimestamp.IsZero() {
		phase = v1alpha1.PhaseSuspended
	}
	reason, plain := codexStopPendingReason, codexStopPendingMessage
	switch s.Status.CodexRemoteStop.Phase {
	case v1alpha1.CodexRemoteStopRecoveryRequired, v1alpha1.CodexRemoteStopComplete:
		reason = codexStopRecoveryRequired
		if !codexStopSourceExitRecorded(s.Status.CodexRemoteStop) {
			plain = codexStopRecoveryMessage
		}
	case v1alpha1.CodexRemoteStopRecoveryHold:
		reason = codexStopRecoveryHolding
	}
	block := metav1.Condition{Type: ConditionRemovalBlocked, Status: metav1.ConditionTrue,
		Reason: reason, Message: plain, ObservedGeneration: s.Generation}
	if previous := meta.FindStatusCondition(st.Conditions, ConditionRemovalBlocked); previous != nil &&
		previous.Status == metav1.ConditionTrue && isCodexStopBlock(previous.Reason) {
		block = *previous
		if previous.Reason == codexStopExitUnverified || previous.Reason == codexStopAckRefused {
			plain = codexStopRecoveryMessage
		}
		if previous.Message != "" && previous.Message != codexStopPendingMessage && previous.Message != codexStopRecoveryMessage {
			plain = truncate(plain + " " + previous.Message)
		}
	}
	return phase, plain, block
}

// ProjectCodexStopStatus gives the live mode and the durable operation priority
// over a prior readiness observation. The API uses it immediately after a mode
// patch, while the reconciler has yet to observe the new generation.
func ProjectCodexStopStatus(s *v1alpha1.AgentSession, st *v1alpha1.AgentSessionStatus) bool {
	if !codexStopPending(s) {
		return false
	}
	phase, pending, block := codexStopStatus(s, st)
	st.Phase, st.PendingReason = phase, pending
	if phase != v1alpha1.PhaseSuspended {
		st.SuspendedAt = nil
	}
	ready := metav1.Condition{Type: ConditionPodReady, Status: metav1.ConditionFalse,
		Reason: block.Reason, Message: pending, ObservedGeneration: s.Generation}
	if detail := meta.FindStatusCondition(st.Conditions, ConditionPodReady); detail != nil && detail.Reason == "HoldPod" {
		ready.Reason, ready.Message = detail.Reason, detail.Message
	}
	meta.SetStatusCondition(&st.Conditions, ready)
	meta.SetStatusCondition(&st.Conditions, block)
	return true
}

func codexStopHoldDetail(s *v1alpha1.AgentSession, pod *corev1.Pod) metav1.Condition {
	state := "it is starting"
	if pod.Status.Phase == corev1.PodRunning {
		state = "it runs on " + pod.Spec.NodeName
	}
	return metav1.Condition{Type: ConditionPodReady, Status: metav1.ConditionFalse, Reason: "HoldPod",
		Message: "the hold pod holds the volume for a rescue and runs no agent (D-55); " + state, ObservedGeneration: s.Generation}
}

func clearCodexStopHoldDetail(st *v1alpha1.AgentSessionStatus) {
	if c := meta.FindStatusCondition(st.Conditions, ConditionPodReady); c != nil && c.Reason == "HoldPod" {
		meta.RemoveStatusCondition(&st.Conditions, ConditionPodReady)
	}
}
