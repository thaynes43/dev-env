package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/podexec"
)

const codexStopTestActor = "codex-stop-envtest-acknowledger"

func testCodexStopAck(op *v1alpha1.CodexRemoteStopStatus, podUID, nodeUID string, at time.Time) *v1alpha1.CodexRemoteStopAck {
	return &v1alpha1.CodexRemoteStopAck{
		OperationID: op.OperationID, SessionUID: op.SessionUID, HomeClaimUID: op.HomeClaimUID,
		PodUID: podUID, NodeUID: nodeUID, WriterExit: true,
		At: metav1.NewTime(at), Actor: codexStopTestActor, EvidenceRef: "private-test-incident",
	}
}

func (f *codexStopFixture) storeAck(hold bool, edit func(*v1alpha1.CodexRemoteStopAck)) *v1alpha1.CodexRemoteStopAck {
	f.t.Helper()
	s := session(f.t, f.s.Name)
	op := s.Status.CodexRemoteStop
	ack := testCodexStopAck(op, op.PodUID, op.NodeUID, f.now)
	if hold {
		ack.PodUID, ack.NodeUID = op.RecoveryHoldUID, op.RecoveryHoldNodeUID
		op.RecoveryHoldAck = ack
	} else {
		op.RecoveryAck = ack
	}
	if edit != nil {
		edit(ack)
	}
	if err := k8s.Status().Update(f.t.Context(), s); err != nil {
		f.t.Fatal(err)
	}
	return ack
}

func (f *codexStopFixture) requireRecoveryWithSourcePresent() {
	f.t.Helper()
	s := session(f.t, f.s.Name)
	s.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	if err := k8s.Status().Update(f.t.Context(), s); err != nil {
		f.t.Fatal(err)
	}
}

func TestCodexStopManualRecoveryRestartClearsOnlyAfterHoldRescue(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ackActor = codexStopTestActor
	original := f.refuseStop()
	f.finishPodInEnvtest()
	f.resume()
	f.reconcile()
	ack := f.storeAck(false, nil)
	rec := events.NewFakeRecorder(8)
	r := f.reconciler()
	r.Recorder = rec
	f.runWith(r)()
	f.noPod()
	next := session(t, f.s.Name)
	if op := next.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRecoveryHold ||
		op.OperationID != original.OperationID || op.Receipt != nil || !codexStopHoldUnadmitted(op) {
		t.Fatalf("acknowledgement did not open exactly one empty recovery slot: %+v", op)
	}
	audit := condition(&next.Status, codexStopAckCondition)
	if audit == nil || !strings.Contains(audit.Message, ack.Actor) || !strings.Contains(audit.Message, ack.PodUID) ||
		strings.Contains(audit.Message, ack.EvidenceRef) {
		t.Fatalf("unexpected acknowledgement condition: %+v", audit)
	}
	select {
	case event := <-rec.Events:
		if !strings.Contains(event, codexStopAckCondition) || !strings.Contains(event, ack.Actor) ||
			strings.Contains(event, ack.EvidenceRef) {
			t.Fatalf("unexpected acknowledgement event %q", event)
		}
	default:
		t.Fatal("acknowledgement has no audit event")
	}
	f.writer.podCreateResponseErr = errLostCodexStopAck
	f.reconcile()
	hold := waitPod(t, f.s.Name)
	if !isHoldPod(hold) || hold.Annotations[codexStopHoldAnnotation] != original.OperationID ||
		hold.Annotations[codexStopHomeUIDAnnotation] != original.HomeClaimUID {
		t.Fatalf("lost Create reply did not leave the exact recovery hold: %+v", hold.Annotations)
	}
	f.writer.podCreateResponseErr = nil
	f.markStopPodRunning(hold)
	f.reconcile()
	f.reply = f.failedGitReport
	f.reconcile()
	s := session(t, f.s.Name)
	if op := s.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRecoveryHold ||
		op.RecoveryHoldUID != string(hold.UID) || op.Receipt != nil || !codexStopHoldAdmitted(op) ||
		f.writes("create *v1.Pod ") != 2 || f.writes("delete *v1.Pod ") != 0 || waitClaim(t, f.s.Name).UID != f.home.UID {
		t.Fatalf("failed recovery rescue advanced the lifecycle: %+v, writes=%v", op, f.writer.writesTo())
	}
	f.now = f.now.Add(max(rescueRetry, f.reconciler().holdRetry()))
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return f.goodReport(request), nil
	}
	f.reconcile()
	s = session(t, f.s.Name)
	if op := s.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRemovalCommitted ||
		op.Receipt.PodUID != string(hold.UID) || !codexStopCompletedRescue(s) || f.writes("delete *v1.Pod ") != 0 {
		t.Fatalf("successful hold rescue did not commit before removal: %+v", s.Status)
	}
	f.reconcile()
	f.finishPodInEnvtest()
	f.reconcile()
	s = session(t, f.s.Name)
	if op := s.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopComplete ||
		!apiequality.Semantic.DeepEqual(op.RecoveryAck, ack) || condition(&s.Status, codexStopAckCondition) == nil ||
		condition(&s.Status, ConditionRemovalBlocked) != nil || f.writes("create *v1.Pod ") != 2 {
		t.Fatalf("Complete lost acknowledgement or started another pod: %+v", s.Status)
	}
	f.reconcile()
	f.reconcile() // Observe the superseded rescue before constructing service.
	if p := waitPod(t, f.s.Name); isHoldPod(p) || p.UID == hold.UID || waitClaim(t, f.s.Name).UID != f.home.UID {
		t.Fatalf("resume did not create a fresh executor on the original HOME: %s", p.UID)
	}
	// Slice D1: a later pod's uncertain exit has no relation to the
	// acknowledgement that this completed operation keeps for audit.
	f.markStopPodRunning(waitPod(t, f.s.Name))
	f.suspend()
	f.writer.updateStatus = func(next *v1alpha1.AgentSession, write func() error) error {
		if err := write(); err != nil {
			return err
		}
		if c := next.Status.CodexRemoteStopCapability; c != nil && c.PodUID == string(f.pod.UID) {
			return errLostCodexStopAck
		}
		return nil
	}
	if _, err := f.reconcileError(); !errors.Is(err, errLostCodexStopAck) {
		t.Fatalf("replacement capability write was not reached: %v", err)
	}
	f.writer.updateStatus = nil
	f.endStopPod()
	f.reconcile()
	block := condition(&session(t, f.s.Name).Status, ConditionRemovalBlocked)
	if block == nil || block.Reason != codexStopExitUnverified || !strings.Contains(block.Message, "verify that every original container stopped") ||
		strings.Contains(block.Message, "acknowledgement") {
		t.Fatalf("replacement exit described the completed acknowledgement: %+v", block)
	}

}

func TestCodexStopRecoveryHoldLossNeedsFreshEvidence(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ackActor = codexStopTestActor
	f.refuseStop()
	f.finishPodInEnvtest()
	f.resume()
	f.reconcile()
	source := f.storeAck(false, nil)
	f.reconcile()
	f.reconcile()
	f.markStopPodRunning(waitPod(t, f.s.Name))
	f.reconcile()
	f.reply = f.failedGitReport
	f.reconcile()
	lost := session(t, f.s.Name).Status.CodexRemoteStop
	f.finishPodInEnvtest()
	f.reconcile()
	f.reconcile()
	f.noPod()
	stuck := session(t, f.s.Name)
	if op := stuck.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRecoveryRequired ||
		op.RecoveryHoldUID != lost.RecoveryHoldUID || op.RecoveryHoldAck != nil || !codexStopHoldAdmitted(op) {
		t.Fatalf("source acknowledgement was reused for the lost hold: %+v", op)
	}
	f.storeAck(true, nil)
	f.reconcile()
	s := session(t, f.s.Name)
	if op := s.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRecoveryHold ||
		op.RecoveryHoldUID != "" || op.RecoveryHoldAck != nil || !codexStopHoldUnadmitted(op) ||
		!apiequality.Semantic.DeepEqual(op.RecoveryAck, source) ||
		!strings.Contains(condition(&s.Status, codexStopAckCondition).Message, lost.RecoveryHoldUID) {
		t.Fatalf("fresh hold acknowledgement was not consumed exactly once: %+v", s.Status)
	}
	f.reconcile()
	replacement := waitPod(t, f.s.Name)
	if string(replacement.UID) == lost.RecoveryHoldUID {
		t.Fatal("recovery reused the lost hold UID")
	}
	f.markStopPodRunning(replacement)
	f.reconcile()
	f.reconcile()
	f.finishPodInEnvtest()
	f.reconcile()
	f.reconcile()
	f.noPod()
	if op := session(t, f.s.Name).Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRecoveryRequired ||
		op.RecoveryHoldUID != string(replacement.UID) || op.RecoveryHoldAck != nil || len(f.bound) != 3 {
		t.Fatalf("replacement loss failed to demand its own evidence: %+v, rescues=%v", op, f.bound)
	}
}

func TestCodexStopRejectsUnusableAcknowledgements(t *testing.T) {
	for _, tc := range []struct {
		name    string
		edit    func(*v1alpha1.CodexRemoteStopAck)
		refusal string
	}{
		{"wrong actor", func(a *v1alpha1.CodexRemoteStopAck) { a.Actor = "different-user" }, codexStopAckActorMismatch},
		{"stale", func(a *v1alpha1.CodexRemoteStopAck) { a.At = metav1.NewTime(a.At.Add(-time.Second)) }, ""},
		{"present source", nil, codexStopAckPodPresent},
		{"different pod at source name", nil, codexStopAckNameOccupied},
		{"missing HOME", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.ackActor = codexStopTestActor
			f.refuseStop()
			if tc.name != "present source" {
				f.finishPodInEnvtest()
			}
			f.resume()
			f.reconcile()
			if tc.name == "present source" {
				f.requireRecoveryWithSourcePresent()
			}
			f.storeAck(false, tc.edit)
			if tc.name == "different pod at source name" {
				foreign := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: f.s.Name, Namespace: f.s.Namespace}, Spec: f.pod.Spec}
				if err := k8s.Create(t.Context(), foreign); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = k8s.Delete(t.Context(), foreign, client.GracePeriodSeconds(0)) })
			}
			if tc.name == "missing HOME" {
				if err := k8s.Delete(t.Context(), f.home); err != nil {
					t.Fatal(err)
				}
			}
			f.reconcile()
			s := session(t, f.s.Name)
			if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRecoveryRequired ||
				condition(&s.Status, codexStopAckCondition) != nil || f.writes("create *v1.Pod ") != 1 ||
				f.writes("delete *v1.Pod ") != 0 || len(f.bound) != 1 {
				t.Fatalf("unusable ACK advanced recovery: %+v", s.Status)
			}
			if tc.name == "present source" && waitPod(t, f.s.Name).UID != f.pod.UID {
				t.Fatal("acknowledgement changed the still-present pod")
			}
			if tc.refusal != "" {
				expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopAckRefused, tc.refusal)
			}
		})
	}
}

func TestCodexStopRefusesBoundHoldAckForUnadmittedHold(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ackActor = codexStopTestActor
	f.bindUnadmittedRecoveryHold()
	s := session(t, f.s.Name)
	s.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopRecoveryRequired
	if err := k8s.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	ack := f.storeAck(true, nil)
	f.finishPodInEnvtest()
	f.reconcile()
	f.noPod()
	s = session(t, f.s.Name)
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopAckRefused, codexStopAckBindingWait)
	if op := s.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRecoveryRequired ||
		!apiequality.Semantic.DeepEqual(op.RecoveryHoldAck, ack) || condition(&s.Status, codexStopAckCondition) != nil {
		t.Fatalf("hold ACK overrode non-admission: %+v", s.Status)
	}
}

func TestCodexStopAcknowledgementMayClaimFutureTime(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ackActor = codexStopTestActor
	f.refuseStop()
	f.finishPodInEnvtest()
	f.resume()
	f.reconcile()
	ack := f.storeAck(false, func(ack *v1alpha1.CodexRemoteStopAck) {
		ack.At = metav1.NewTime(f.now.AddDate(10, 0, 0))
	})
	f.reconcile()
	f.noPod()
	s := session(t, f.s.Name)
	if op := s.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRecoveryHold ||
		!apiequality.Semantic.DeepEqual(op.RecoveryAck, ack) || condition(&s.Status, codexStopAckCondition) == nil {
		t.Fatalf("bound acknowledgement was not consumed before its claimed time: %+v", s.Status)
	}
}

func TestCodexStopRecoveryHoldRechecksSourceAckActor(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ackActor = codexStopTestActor
	f.refuseStop()
	f.finishPodInEnvtest()
	f.resume()
	f.reconcile()
	f.storeAck(false, nil)
	f.reconcile()
	f.ackActor = "different-user"
	f.reconcile()
	f.noPod()
	s := session(t, f.s.Name)
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopAckRefused, codexStopAckActorMismatch)
	f.ackActor = ""
	f.reconcile()
	f.noPod()
	expectCodexStopBlocked(t, session(t, f.s.Name), v1alpha1.PhasePending, codexStopAckRefused, codexStopAckActorUnset)
	if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRecoveryHold ||
		f.writes("create *v1.Pod ") != 1 || len(f.bound) != 1 {
		t.Fatalf("changed ACK actor did not fence hold creation: %+v", s.Status)
	}
}

func TestCodexStopAckBindsEveryIdentity(t *testing.T) {
	op := &v1alpha1.CodexRemoteStopStatus{
		OperationID: "operation", SessionUID: "session", HomeClaimUID: "home", PodUID: "pod", NodeUID: "node",
		StartedAt: metav1.NewTime(time.Unix(100, 0)),
	}
	ack := testCodexStopAck(op, op.PodUID, op.NodeUID, op.StartedAt.Time)
	if !codexStopAckBound(op, ack, op.PodUID, op.NodeUID, op.StartedAt) {
		t.Fatal("matching ACK was rejected")
	}
	for key, edit := range map[string]func(*v1alpha1.CodexRemoteStopAck){
		"operation": func(a *v1alpha1.CodexRemoteStopAck) { a.OperationID = "stale" },
		"Session":   func(a *v1alpha1.CodexRemoteStopAck) { a.SessionUID = "other" },
		"HOME":      func(a *v1alpha1.CodexRemoteStopAck) { a.HomeClaimUID = "other" },
		"pod":       func(a *v1alpha1.CodexRemoteStopAck) { a.PodUID = "other" },
		"node":      func(a *v1alpha1.CodexRemoteStopAck) { a.NodeUID = "other" },
		"assertion": func(a *v1alpha1.CodexRemoteStopAck) { a.WriterExit = false },
		"reference": func(a *v1alpha1.CodexRemoteStopAck) { a.EvidenceRef = "" },
	} {
		t.Run(key, func(t *testing.T) {
			bad := ack.DeepCopy()
			edit(bad)
			if codexStopAckBound(op, bad, op.PodUID, op.NodeUID, op.StartedAt) {
				t.Fatal("accepted a contradictory ACK")
			}
		})
	}
}

func TestCodexStopRecoveryHoldCapabilitySurvivesFlagRemoval(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	s := f.enterRecoveryHold()
	f.names = codexworkbench.RemoteStopHosts{}
	op := s.Status.CodexRemoteStop
	f.reconcile()
	hold := waitPod(t, s.Name)
	if hold.Spec.Containers[0].Image != op.RecoveryImageDigest || !CodexStopPodNamed(s, hold) ||
		hold.Annotations[codexStopHoldAnnotation] != op.OperationID {
		t.Fatalf("hold lost its construction identity after flag removal: %+v", hold)
	}
	f.markStopPodRunning(hold)
	f.reconcile()
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return f.goodReport(request), nil
	}
	f.reconcile()
	commands := f.commands[len(f.commands)-2:]
	if len(f.bound) != 2 || f.bound[1].PodUID != string(hold.UID) ||
		strings.Join(commands[0], " ") != podexec.AgentdPath+" version --format=json" ||
		session(t, s.Name).Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRemovalCommitted {
		t.Fatalf("recovery did not independently qualify and rescue the saved image: %v, %v", commands, f.bound)
	}
}

func TestCodexStopEndedRecoveryHoldRequiresReplacementRescue(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.bindUnadmittedRecoveryHold()
	f.reply = f.failedGitReport
	f.reconcile()
	lostUID := f.pod.UID
	f.endStopPod()
	f.reconcile()
	s := session(t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if !codexStopHoldTerminationMatches(op) || op.Receipt != nil || op.Phase != v1alpha1.CodexRemoteStopRecoveryHold ||
		f.writes("delete *v1.Pod ") != 1 {
		t.Fatalf("ended hold was not recorded before Delete: %+v", op)
	}
	f.now = f.now.Add(41 * time.Second)
	f.reconcile()
	if f.writes("delete *v1.Pod ") != 1 || waitPod(t, f.s.Name).UID != lostUID {
		t.Fatal("ended-hold Delete reused stale Lease evidence")
	}
	f.stopNodeLease(nil)
	f.writer.deletePod = func(p *corev1.Pod, o *client.DeleteOptions) {
		if p.UID != lostUID || o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != p.UID ||
			o.Preconditions.ResourceVersion == nil || *o.Preconditions.ResourceVersion != p.ResourceVersion || o.GracePeriodSeconds != nil {
			t.Fatalf("ended-hold Delete lacked UID/RV or normal grace: %+v", o)
		}
	}
	f.reconcile()
	f.writer.deletePod = nil
	f.finishPodInEnvtest()
	f.reconcile()
	f.reconcile()
	replacement := waitPod(t, f.s.Name)
	if replacement.UID == lostUID || !isHoldPod(replacement) || !codexStopHoldUnadmitted(session(t, f.s.Name).Status.CodexRemoteStop) ||
		len(f.bound) != 2 {
		t.Fatal("ended hold removal skipped replacement or completed rescue")
	}
	f.markStopPodRunning(replacement)
	f.reconcile()
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return f.goodReport(request), nil
	}
	f.reconcile()
	if s := session(t, f.s.Name); !codexStopCompletedRescue(s) || s.Status.CodexRemoteStop.Receipt.PodUID != string(replacement.UID) ||
		s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRemovalCommitted {
		t.Fatalf("replacement hold did not earn its own removal decision: %+v", s.Status)
	}
}
