package controller

import (
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/thaynes43/dev-env/api/v1alpha1"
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
