package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestCodexStopObserveProjectsIntentAndReadiness(t *testing.T) {
	cases := []struct {
		name            string
		mode            v1alpha1.OperatingMode
		deleting, hold  bool
		op              v1alpha1.CodexRemoteStopPhase
		phase           v1alpha1.SessionPhase
		message, reason string
	}{
		{"running", v1alpha1.OperatingModeRunning, false, false, v1alpha1.CodexRemoteStopPending, v1alpha1.PhasePending, "Resume is waiting.", codexStopPendingReason},
		{"suspended", v1alpha1.OperatingModeSuspended, false, false, v1alpha1.CodexRemoteStopPending, v1alpha1.PhaseSuspended, "Resume is waiting.", codexStopPendingReason},
		{"suspended hold", v1alpha1.OperatingModeSuspended, false, true, v1alpha1.CodexRemoteStopRecoveryHold, v1alpha1.PhaseSuspended, "Resume is waiting.", codexStopRecoveryHolding},
		{"running hold", v1alpha1.OperatingModeRunning, false, true, v1alpha1.CodexRemoteStopRecoveryHold, v1alpha1.PhasePending, "Resume is waiting.", codexStopRecoveryHolding},
		{"reaping", v1alpha1.OperatingModeSuspended, true, false, v1alpha1.CodexRemoteStopRecoveryRequired, v1alpha1.PhasePending, "Resume needs recovery.", codexStopRecoveryRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &v1alpha1.AgentSession{
				Spec:   v1alpha1.AgentSessionSpec{Agent: v1alpha1.AgentCodex, Mode: v1alpha1.ModeRemote, OperatingMode: tc.mode},
				Status: v1alpha1.AgentSessionStatus{CodexRemoteStop: &v1alpha1.CodexRemoteStopStatus{Phase: tc.op}},
			}
			if tc.deleting {
				now := metav1.Now()
				s.DeletionTimestamp = &now
			}
			p := &corev1.Pod{Status: corev1.PodStatus{
				Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			}}
			if tc.hold {
				p.Labels = map[string]string{v1alpha1.LabelHold: "true"}
			}
			st := s.Status.DeepCopy()
			observe(s, observation{templatesErr: errors.New("fixture has no templates"), pod: owned[*corev1.Pod]{obj: p}, claim: owned[*corev1.PersistentVolumeClaim]{missing: true}}, st)
			ready, block := condition(st, ConditionPodReady), condition(st, ConditionRemovalBlocked)
			if st.Phase != tc.phase || !strings.HasPrefix(st.PendingReason, tc.message) ||
				ready == nil || ready.Status != metav1.ConditionFalse || (ready.Reason == "HoldPod") != tc.hold ||
				block == nil || block.Status != metav1.ConditionTrue || block.Reason != tc.reason {
				t.Fatalf("observed status: phase=%s pending=%q ready=%+v block=%+v", st.Phase, st.PendingReason, ready, block)
			}
		})
	}
}

func TestCodexStopProjectPendingMessages(t *testing.T) {
	const (
		waiting      = "Resume is waiting. This computer started stopping and cannot restart in the same running instance. We are finishing its stop and saving its work. Your saved files and history are kept."
		recovery     = "Resume needs recovery. We cannot confirm the old computer stopped. Your saved files and history are kept. This build cannot accept a manual confirmation yet."
		holdLost     = "Resume needs recovery. We cannot confirm the recovery computer stopped. Your saved files and history are kept. This build cannot accept a manual confirmation yet."
		imageWait    = "Resume is waiting for image repair. The recovery computer reported a different image than the one saved for this stop. Your saved files and history are kept. This build cannot repair it yet."
		oldRecovery  = "Resume needs recovery. We cannot confirm the old computer stopped. Your saved files and history are kept. This build cannot accept that confirmation yet."
		oldImageWait = "Resume is waiting for image repair. The recovery computer reported a different image than the one saved for this stop. Your saved files and history are kept."
		exitDetail   = "Container termination could not be verified."
		ackDetail    = "No incident identity is configured to accept the recovery acknowledgement. HOME is retained."
	)
	now := metav1.NewTime(time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC))
	proof := func(podUID string) *v1alpha1.CodexRemoteStopTermination {
		return &v1alpha1.CodexRemoteStopTermination{
			Version: protocol.CodexStopRecoveryProtocol, PodUID: podUID, NodeUID: "node",
			PodResourceVersion: "1", NodeResourceVersion: "2", LeaseResourceVersion: "3",
			LeaseRenewedAt: now, ObservedAt: now, NodeReady: true, AllContainersTerminated: true,
		}
	}
	verified := v1alpha1.CodexRemoteStopStatus{
		Phase: v1alpha1.CodexRemoteStopRecoveryRequired, PodUID: "source", NodeUID: "node", Terminated: proof("source"),
	}
	lostHold := verified
	lostHold.RecoveryHoldUID, lostHold.RecoveryHoldNodeUID, lostHold.RecoveryHoldRescueAttempted = "hold", "node", new(true)
	endedHold := lostHold
	endedHold.RecoveryHoldTerminated = proof("hold")
	unadmittedHold := lostHold
	unadmittedHold.RecoveryHoldRescueAttempted = new(false)
	repair := unadmittedHold
	repair.Phase, repair.RecoveryHoldRemovalPending = v1alpha1.CodexRemoteStopRecoveryHold, true
	for _, tc := range []struct {
		name                 string
		op                   v1alpha1.CodexRemoteStopStatus
		reason, detail, want string
	}{
		{"unverified exit during stop", v1alpha1.CodexRemoteStopStatus{Phase: v1alpha1.CodexRemoteStopPending}, codexStopExitUnverified, exitDetail, recovery + " " + exitDetail},
		{"missing source evidence", v1alpha1.CodexRemoteStopStatus{Phase: v1alpha1.CodexRemoteStopRecoveryRequired}, "", "", recovery},
		{"verified source termination", verified, "", "", waiting},
		{"acknowledgement refused", verified, codexStopAckRefused, ackDetail, recovery + " " + ackDetail},
		{"lost admitted hold", lostHold, "", "", holdLost},
		{"lost admitted hold acknowledgement refused", lostHold, codexStopAckRefused, ackDetail, holdLost + " " + ackDetail},
		{"lost admitted hold with prior wording", lostHold, codexStopRecoveryRequired, oldRecovery, holdLost},
		{"verified hold termination", endedHold, "", "", waiting},
		{"lost unadmitted hold", unadmittedHold, "", "", waiting},
		{"image repair", repair, codexStopHoldImageRepair, imageWait, imageWait},
		{"image repair without prior condition", repair, "", "", imageWait},
		{"image repair with prior wording", repair, codexStopHoldImageRepair, oldImageWait, imageWait},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &v1alpha1.AgentSession{
				Spec:   v1alpha1.AgentSessionSpec{Agent: v1alpha1.AgentCodex, Mode: v1alpha1.ModeRemote, OperatingMode: v1alpha1.OperatingModeRunning},
				Status: v1alpha1.AgentSessionStatus{CodexRemoteStop: &tc.op},
			}
			if tc.reason != "" {
				s.Status.Conditions = []metav1.Condition{{Type: ConditionRemovalBlocked, Status: metav1.ConditionTrue, Reason: tc.reason, Message: tc.detail}}
			}
			st := s.Status.DeepCopy()
			if !ProjectCodexStopStatus(s, st) || st.PendingReason != tc.want {
				t.Fatalf("projected pending = %q, want %q", st.PendingReason, tc.want)
			}
		})
	}
}

func TestCodexStopCompleteClearsOnlyStopBlock(t *testing.T) {
	for _, reason := range []string{codexStopPendingReason, codexStopAckRefused, codexStopImageUnresolved, "RescueFailed", "AdmissionBlocked", "ArchiveBlocked"} {
		t.Run(reason, func(t *testing.T) {
			s := &v1alpha1.AgentSession{Status: v1alpha1.AgentSessionStatus{Conditions: []metav1.Condition{
				{Type: ConditionRemovalBlocked, Status: metav1.ConditionTrue, Reason: reason},
				{Type: ConditionRescueFailed, Status: metav1.ConditionTrue, Reason: "RescueFailed"},
				{Type: codexStopAckCondition, Status: metav1.ConditionTrue, Reason: codexStopAckCondition},
			}}}
			clearCodexStopBlock(s)
			cleared := reason == codexStopPendingReason || reason == codexStopAckRefused || reason == codexStopImageUnresolved
			if (condition(&s.Status, ConditionRemovalBlocked) == nil) != cleared ||
				condition(&s.Status, ConditionRescueFailed) == nil || condition(&s.Status, codexStopAckCondition) == nil {
				t.Fatalf("unexpected conditions: %+v", s.Status.Conditions)
			}
		})
	}
}
