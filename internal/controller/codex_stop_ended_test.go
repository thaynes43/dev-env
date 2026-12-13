package controller

import (
	"errors"
	"strings"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
)

func (f *codexStopFixture) refuseStop() *v1alpha1.CodexRemoteStopStatus {
	f.t.Helper()
	f.suspend()
	f.reply = func(*protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return protocol.RescueReport{}, errors.New("stop did not complete")
	}
	f.reconcile()
	return f.pending()
}

func (f *codexStopFixture) endStopPod() {
	f.t.Helper()
	ended := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode: 0, Reason: "Completed", FinishedAt: metav1.NewTime(f.now),
	}}
	f.pod.Status.Phase = corev1.PodFailed
	f.pod.Status.ContainerStatuses[0].State = ended
	f.pod.Status.ContainerStatuses[0].Ready = false
	for _, c := range f.pod.Spec.InitContainers {
		f.pod.Status.InitContainerStatuses = append(f.pod.Status.InitContainerStatuses, corev1.ContainerStatus{
			Name: c.Name, Image: c.Image, State: ended,
		})
	}
	f.updatePodStatus()
}

func (f *codexStopFixture) updatePodStatus() {
	f.t.Helper()
	if err := k8s.Status().Update(f.t.Context(), f.pod); err != nil {
		f.t.Fatal(err)
	}
}

func (f *codexStopFixture) readyNode() {
	f.t.Helper()
	f.node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}}
	if err := k8s.Status().Update(f.t.Context(), f.node); err != nil {
		f.t.Fatal(err)
	}
}

func (f *codexStopFixture) stopNodeLease(edit func(*coordinationv1.Lease)) *coordinationv1.Lease {
	f.t.Helper()
	const ns = "kube-node-lease"
	if err := k8s.Create(f.t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil && !apierrors.IsAlreadyExists(err) {
		f.t.Fatal(err)
	}
	lease := &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: f.node.Name}}
	err := k8s.Get(f.t.Context(), client.ObjectKeyFromObject(lease), lease)
	lease.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Node", Name: f.node.Name, UID: f.node.UID}}
	lease.Spec = coordinationv1.LeaseSpec{HolderIdentity: ptr.To(f.node.Name), RenewTime: ptr.To(metav1.NewMicroTime(f.now))}
	if edit != nil {
		edit(lease)
	}
	if apierrors.IsNotFound(err) {
		err = k8s.Create(f.t.Context(), lease)
		f.t.Cleanup(func() { _ = k8s.Delete(f.t.Context(), lease) })
	} else if err == nil {
		err = k8s.Update(f.t.Context(), lease)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return lease
}

func (f *codexStopFixture) expectsUnverifiedExit(message string) {
	f.t.Helper()
	s := f.retained()
	op := s.Status.CodexRemoteStop
	block := condition(&s.Status, ConditionRemovalBlocked)
	if op.Phase != v1alpha1.CodexRemoteStopPending || op.Terminated != nil || op.Receipt != nil ||
		block == nil || block.Reason != codexStopExitUnverified || !strings.Contains(block.Message, message) ||
		f.writes("create *v1.Pod ") != 1 || len(f.bound) != 1 {
		f.t.Fatalf("unverified exit progressed or gave the wrong diagnostic: status=%+v, writes=%v", s.Status, f.writer.writesTo())
	}
}

func TestCodexStopNodeGoneNeverBecomesExitProof(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.refuseStop()
	if err := k8s.Delete(t.Context(), f.node); err != nil {
		t.Fatal(err)
	}
	f.resume()
	f.now = f.now.Add(72 * time.Hour)
	f.reconcile()
	s := f.retained()
	if c := condition(&s.Status, ConditionRemovalBlocked); c == nil || c.Reason != codexStopReadUnavailable || len(f.bound) != 1 {
		t.Fatalf("lost node was used to dispatch another stop: %+v", s.Status)
	}
	f.endStopPod()
	f.reconcile()
	f.expectsUnverifiedExit("executor node")
	s = session(t, f.s.Name)
	if s.Status.Phase != v1alpha1.PhasePending || condition(&s.Status, ConditionPodReady).Status != metav1.ConditionFalse {
		t.Fatalf("node loss exposed Ready or Running: %+v", s.Status)
	}
}

func TestCodexStopCapabilityOnlyEndedPodEntersVerifiedRecovery(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.loseCapabilityResponse()
	f.endStopPod()
	f.reconcile()
	if s := f.retained(); s.Status.CodexRemoteStop != nil || len(f.bound) != 0 {
		t.Fatalf("qualification-only state invented exit evidence: %+v", s.Status)
	}
	f.readyNode()
	f.stopNodeLease(nil)
	f.reconcile()
	s := f.retained()
	if op := s.Status.CodexRemoteStop; op == nil || op.Phase != v1alpha1.CodexRemoteStopPending || op.PodUID != string(f.pod.UID) {
		t.Fatalf("verified ended qualified pod did not enter recovery: %+v", s.Status)
	}
	f.reconcile()
	s = f.retained()
	if op := s.Status.CodexRemoteStop; op.Phase != v1alpha1.CodexRemoteStopRecoveryRequired || op.Terminated == nil ||
		op.Receipt != nil || len(f.commands) != 1 {
		t.Fatalf("recording the ended pod's proof dispatched exec or recorded success: %+v commands=%q", op, f.commands)
	}
	f.reconcile()
	f.noPod()
}

func TestCodexStopNodeAndPodGoneNeedChosenActorAcknowledgement(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	before := f.refuseStop()
	if err := k8s.Delete(t.Context(), f.node); err != nil {
		t.Fatal(err)
	}
	f.finishPodInEnvtest()
	f.resume()
	f.now = f.now.Add(8 * 24 * time.Hour)
	f.reconcile()
	s := session(t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopRecoveryRequired || op.OperationID != before.OperationID ||
		op.Terminated != nil || op.Receipt != nil || s.Status.PodName != "" || s.Status.NodeName != "" ||
		condition(&s.Status, ConditionOutdated) != nil ||
		condition(&s.Status, ConditionRemovalBlocked).Reason != codexStopRecoveryRequired {
		t.Fatalf("node/pod loss did not retain the unresolved operation: %+v", s.Status)
	}
	// Envtest has no ACK admission actor. Even a structurally valid record
	// supplied through storage must leave this source-only slice blocked.
	op.RecoveryAck = &v1alpha1.CodexRemoteStopAck{
		OperationID: op.OperationID, SessionUID: op.SessionUID, PodUID: op.PodUID,
		HomeClaimUID: op.HomeClaimUID, NodeUID: op.NodeUID, Actor: "unverified-envtest-caller",
		EvidenceRef: "envtest-only", At: metav1.NewTime(f.now), WriterExit: true,
	}
	if err := k8s.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.noPod()
	s = session(t, f.s.Name)
	if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRecoveryRequired || waitClaim(t, f.s.Name).UID != f.home.UID ||
		f.writes("create *v1.Pod ") != 1 || len(f.bound) != 1 {
		t.Fatalf("unverified loss or an ACK started a writer: status=%+v", s.Status)
	}
}

func TestCodexStopEndedOriginalUsesVerifiedTerminationThenHold(t *testing.T) {
	t.Run("no acknowledgement", func(t *testing.T) { testCodexStopEndedOriginalUsesVerifiedTerminationThenHold(t, false) })
	t.Run("unconsumed acknowledgement", func(t *testing.T) { testCodexStopEndedOriginalUsesVerifiedTerminationThenHold(t, true) })
}

func testCodexStopEndedOriginalUsesVerifiedTerminationThenHold(t *testing.T, withAck bool) {
	f := newCodexStopFixture(t, true, nil)
	original := f.refuseStop()
	f.endStopPod()
	var ack *v1alpha1.CodexRemoteStopAck
	if withAck {
		f.ackActor = codexStopTestActor
		f.requireRecoveryWithSourcePresent()
		ack = f.storeAck(false, nil)
		f.reconcile()
		s := f.retained()
		block := condition(&s.Status, ConditionRemovalBlocked)
		if s.Status.CodexRemoteStop.Terminated != nil || block == nil || block.Reason != codexStopAckRefused ||
			!strings.Contains(block.Message, codexStopAckPodPresent) || !strings.Contains(block.Message, "unready") {
			t.Fatalf("early acknowledgement bypassed strict evidence or hid the refusal: %+v", s.Status)
		}
	}
	f.readyNode()
	f.stopNodeLease(nil)
	f.reconcile()
	s := f.retained()
	evidence := s.Status.CodexRemoteStop.Terminated
	if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRecoveryRequired ||
		evidence == nil || evidence.PodUID != original.PodUID || evidence.NodeUID != original.NodeUID || s.Status.Rescue != nil {
		t.Fatalf("strict exit evidence must precede deletion without inventing a rescue: %+v", s.Status)
	}
	f.writer.deletePod = func(pod *corev1.Pod, opts *client.DeleteOptions) {
		s := session(t, f.s.Name)
		if got := s.Status.CodexRemoteStop.Terminated; got == nil || got.PodUID != string(pod.UID) ||
			opts.GracePeriodSeconds != nil || opts.Preconditions == nil ||
			ptr.Deref(opts.Preconditions.UID, "") != pod.UID || ptr.Deref(opts.Preconditions.ResourceVersion, "") != pod.ResourceVersion {
			t.Fatalf("ended source delete lacked durable proof/ordinary exact-target options: %+v", opts)
		}
	}
	f.reconcile()
	f.writer.deletePod = nil
	f.noPod()
	f.resume()
	// Recovery must derive the name decision and pullable image from the
	// original operation, including after the operator flag is removed.
	f.names = codexworkbench.RemoteStopHosts{}
	f.reconcile()
	f.noPod()
	f.reconcile()
	hold := waitPod(t, f.s.Name)
	s = session(t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopRecoveryHold || op.RecoveryHoldRescueAttempted == nil ||
		*op.RecoveryHoldRescueAttempted || !isHoldPod(hold) || !CodexStopPodNamed(s, hold) ||
		hold.Annotations[codexStopHoldAnnotation] != original.OperationID ||
		hold.Annotations[codexStopHomeUIDAnnotation] != string(f.home.UID) ||
		hold.Spec.Containers[0].Image != original.RecoveryImageDigest || len(f.bound) != 1 {
		t.Fatalf("recovery created a writer before same-HOME hold admission: op=%+v hold=%+v", op, hold.ObjectMeta)
	}
	f.markStopPodRunning(hold)
	f.reconcile()
	op = session(t, f.s.Name).Status.CodexRemoteStop
	if op.RecoveryHoldUID != string(hold.UID) || op.RecoveryHoldNodeUID != string(f.node.UID) ||
		codexStopHoldAdmitted(op) || len(f.bound) != 1 {
		t.Fatalf("hold identity must be persisted separately before admission: %+v", op)
	}
	f.probeErr = errors.New("hold could not report its protected version")
	f.reconcile()
	op = session(t, f.s.Name).Status.CodexRemoteStop
	if codexStopHoldAdmitted(op) || len(f.bound) != 1 || f.writes("delete *v1.Pod ") != 1 {
		t.Fatalf("hold received rescue or was deleted after an unconfirmed capability probe: %+v", op)
	}
	f.probeErr = nil
	f.reply = f.failedGitReport
	f.reconcile()
	s = session(t, f.s.Name)
	op = s.Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopRecoveryHold || op.Receipt != nil || s.Status.Rescue.Result != v1alpha1.RescueFailed ||
		waitPod(t, f.s.Name).UID != hold.UID || f.writes("delete *v1.Pod ") != 1 {
		t.Fatalf("the recovery hold's failed Git rescue permitted removal on resume: %+v", s.Status)
	}
	f.now = f.now.Add(max(rescueRetry, f.reconciler().holdRetry()))
	f.reply = nil
	f.reconcile()
	op = session(t, f.s.Name).Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopRemovalCommitted || op.Receipt.PodUID != string(hold.UID) || op.PodUID != original.PodUID ||
		op.Terminated == nil || len(f.bound) != 3 || f.writes("delete *v1.Pod ") != 1 {
		t.Fatalf("recovery lacked an atomic successful hold rescue: %+v", op)
	}
	f.reconcile()
	f.terminating()
	f.finishPodInEnvtest()
	f.reconcile()
	f.noPod()
	s = session(t, f.s.Name)
	if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete || s.Status.CodexRemoteStop.HomeClaimUID != string(f.home.UID) {
		t.Fatalf("successful hold rescue and removal did not complete: %+v", s.Status)
	}
	if !apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop.RecoveryAck, ack) || condition(&s.Status, codexStopAckCondition) != nil {
		t.Fatalf("strict evidence path consumed or discarded the acknowledgement: %+v", s.Status)
	}
	f.reconcile()
	f.reconcile()
	if p := waitPod(t, f.s.Name); isHoldPod(p) || p.Annotations[codexStopHomeUIDAnnotation] != string(f.home.UID) ||
		f.writes("create *v1.Pod ") != 3 || f.writes("create *v1.PersistentVolumeClaim ") != 1 {
		t.Fatalf("wrong recovery handoff to fresh service: writes=%v", f.writer.writesTo())
	}
}

func TestCodexStopEndedOriginalWithoutReadyTerminationEvidenceWaits(t *testing.T) {
	for _, kind := range []string{"unready", "unreadable", "unknown", "replacement node"} {
		t.Run(kind, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.refuseStop()
			f.endStopPod()
			want := "unready"
			if kind != "unready" {
				f.readyNode()
			}
			f.stopNodeLease(nil)
			switch kind {
			case "unreadable":
				f.reader = codexStopTestReader{Reader: k8s, fail: func(obj client.Object) error {
					if _, ok := obj.(*coordinationv1.Lease); ok {
						return errors.New("lease read unavailable")
					}
					return nil
				}}
				want = "lease read unavailable"
			case "unknown":
				f.pod.Status.ContainerStatuses[0].State.Terminated.Reason = containerStatusUnknown
				f.updatePodStatus()
				want = "unknown container termination"
			case "replacement node":
				f.stopNodeLease(func(l *coordinationv1.Lease) { l.OwnerReferences[0].UID = "other-node" })
				f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
					if node, ok := obj.(*corev1.Node); ok {
						node.UID = "other-node"
					}
				}}
				want = "node UID differs"
			}
			f.reconcile()
			f.expectsUnverifiedExit(want)
		})
	}
}

func TestCodexStopEndedEvidenceRequiresFreshBoundNodeLease(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.refuseStop()
	f.endStopPod()
	f.readyNode()
	f.reconcile()
	f.expectsUnverifiedExit("executor node lease")
	for _, edit := range []func(*coordinationv1.Lease){
		func(l *coordinationv1.Lease) {
			l.Spec.RenewTime = ptr.To(metav1.NewMicroTime(f.now.Add(-41 * time.Second)))
		},
		func(l *coordinationv1.Lease) { l.Spec.RenewTime = ptr.To(metav1.NewMicroTime(f.now.Add(time.Second))) },
		func(l *coordinationv1.Lease) { l.Spec.HolderIdentity = ptr.To("foreign-holder") },
		func(l *coordinationv1.Lease) { l.OwnerReferences[0].UID = "foreign-node-uid" },
	} {
		f.stopNodeLease(edit)
		f.reconcile()
		f.expectsUnverifiedExit("executor node lease")
	}
	f.stopNodeLease(nil)
	f.reconcile()
	s := f.retained()
	if s.Status.CodexRemoteStop.Terminated == nil {
		t.Fatal("valid Lease did not let the controller record termination")
	}
	f.now = f.now.Add(41 * time.Second)
	f.reconcile()
	f.retained()
	if c := condition(&session(t, f.s.Name).Status, ConditionRemovalBlocked); c == nil || c.Reason != codexStopExitUnverified {
		t.Fatalf("did not recheck Lease liveness at deletion: %+v", c)
	}
	f.stopNodeLease(nil)
	f.reconcile()
	f.noPod()
}

func TestCodexStopEndedEphemeralGapRequiresIncidentEvidence(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.refuseStop()
	f.endStopPod()
	f.readyNode()
	f.stopNodeLease(nil)
	f.pod.Spec.EphemeralContainers = []corev1.EphemeralContainer{{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "diagnostic", Image: f.pod.Spec.Containers[0].Image},
	}}
	if err := k8s.SubResource("ephemeralcontainers").Update(t.Context(), f.pod); err != nil {
		t.Fatal(err)
	}
	f.reconcile()
	f.expectsUnverifiedExit("missing or extra admitted container status")
}

func TestCodexStopEvictedInitRerunRequiresIncidentEvidence(t *testing.T) {
	f := newCodexStopFixture(t, true, funcPodWithInit)
	f.refuseStop()
	f.endStopPod()
	f.readyNode()
	f.stopNodeLease(nil)
	c := &f.pod.Status.ContainerStatuses[0]
	c.LastTerminationState = c.State
	c.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}}
	f.updatePodStatus()
	f.reconcile()
	f.expectsUnverifiedExit("nonterminated current container")
}

func funcPodWithInit(pod *corev1.Pod) {
	pod.Spec.InitContainers = []corev1.Container{{Name: "setup", Image: pod.Spec.Containers[0].Image}}
}

func TestCodexStopCompleteAckDoesNotDescribeNextPodsUnverifiedExit(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ackActor = codexStopTestActor
	f.refuseStop()
	f.finishPodInEnvtest()
	f.resume()
	f.reconcile()
	f.storeAck(false, nil)
	f.reconcile() // Consume source acknowledgement.
	f.reconcile() // Create recovery hold.
	f.markStopPodRunning(waitPod(t, f.s.Name))
	f.reconcile() // Bind hold.
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return f.goodReport(request), nil
	}
	f.reconcile() // Rescue.
	f.reconcile() // Remove hold.
	f.finishPodInEnvtest()
	f.reconcile() // Complete.
	complete := session(t, f.s.Name).Status.CodexRemoteStop
	if complete.Phase != v1alpha1.CodexRemoteStopComplete || complete.RecoveryAck == nil {
		t.Fatal("fixture did not retain its consumed acknowledgement")
	}
	f.reconcile() // Start the next executor.
	f.markStopPodRunning(waitPod(t, f.s.Name))
	f.suspend()
	// Bind the replacement with a fresh capability, but end it before the
	// stop intent is recorded. NodeReady remains unavailable.
	f.loseCapabilityResponse()
	_, _ = f.reconcileError()
	f.writer.updateStatus = nil
	f.endStopPod()
	f.reconcile()
	block := condition(&session(t, f.s.Name).Status, ConditionRemovalBlocked)
	if block == nil || block.Reason != codexStopExitUnverified || !strings.Contains(block.Message, "verify that every original container stopped") ||
		strings.Contains(block.Message, "acknowledgement") {
		t.Fatalf("replacement exit described the completed acknowledgement: %+v", block)
	}
}
