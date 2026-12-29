package controller

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/util/exec"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func (f *codexStopFixture) ordinaryArchiveHold() {
	f.t.Helper()
	f.suspend()
	f.finishPodInEnvtest()
	f.reconcile()
	s := session(f.t, f.s.Name)
	s.Status.SuspendedAt = &metav1.Time{Time: f.now.Add(-8 * 24 * time.Hour)}
	if err := k8s.Status().Update(f.t.Context(), s); err != nil {
		f.t.Fatal(err)
	}
	f.reconcile()
	hold := waitPod(f.t, f.s.Name)
	if !isHoldPod(hold) || hold.Annotations[codexStopHoldAnnotation] != "" {
		f.t.Fatalf("archive did not create an ordinary hold: %v", hold.Annotations)
	}
	f.markStopPodRunning(hold)
}

func (f *codexStopFixture) markStopPodRunning(pod *corev1.Pod) {
	f.t.Helper()
	imageID := f.pod.Status.ContainerStatuses[0].ImageID
	f.pod = markRunning(f.t, pod, f.node.Name)
	f.setImageID(imageID)
}

func (f *codexStopFixture) failedGitReport(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
	f.t.Helper()
	report := f.goodReport(request)
	report.OK, report.CleanAndPushed = false, false
	report.Repos[0].Error = "test Git rescue failed after stop"
	return report, exec.CodeExitError{Err: errors.New("Git rescue failed"), Code: 1}
}

func (f *codexStopFixture) enterRecoveryHold() *v1alpha1.AgentSession {
	f.t.Helper()
	f.refuseStop()
	f.endStopPod()
	f.readyNode()
	f.stopNodeLease(nil)
	f.reconcile() // Record the verified source exit.
	f.reconcile() // Remove the ended source.
	f.noPod()
	f.resume()
	f.reconcile() // Enter RecoveryHold without a pod.
	s := session(f.t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if op == nil || op.Phase != v1alpha1.CodexRemoteStopRecoveryHold || op.Terminated == nil ||
		op.RecoveryHoldUID != "" || op.RecoveryHoldRescueAttempted == nil || *op.RecoveryHoldRescueAttempted {
		f.t.Fatalf("expected an empty unadmitted recovery slot: %+v", op)
	}
	return s
}

func (f *codexStopFixture) bindUnadmittedRecoveryHold() *v1alpha1.CodexRemoteStopStatus {
	f.t.Helper()
	f.enterRecoveryHold()
	f.reconcile()
	f.markStopPodRunning(waitPod(f.t, f.s.Name))
	f.reconcile()
	op := session(f.t, f.s.Name).Status.CodexRemoteStop
	if op.RecoveryHoldUID != string(f.pod.UID) || op.RecoveryHoldNodeName != f.node.Name ||
		op.RecoveryHoldNodeUID != string(f.node.UID) || op.RecoveryHoldRescueAttempted == nil || *op.RecoveryHoldRescueAttempted {
		f.t.Fatalf("expected a bound unadmitted recovery hold: %+v", op)
	}
	return op
}

func TestCodexStopJ18AdmittedRecoveryHoldLossRequiresRecovery(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.bindUnadmittedRecoveryHold()
	f.reply = f.failedGitReport
	f.reconcile()
	before := session(t, f.s.Name).Status.CodexRemoteStop
	if !codexStopHoldAdmitted(before) || before.Receipt != nil || len(f.bound) != 2 {
		t.Fatalf("expected admission and an unsuccessful rescue: %+v, requests=%v", before, f.bound)
	}
	f.finishPodInEnvtest()
	f.reconcile()
	s := session(t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopRecoveryRequired || op.OperationID != before.OperationID ||
		op.RecoveryHoldUID != before.RecoveryHoldUID || op.RecoveryHoldNodeName != before.RecoveryHoldNodeName ||
		op.RecoveryHoldNodeUID != before.RecoveryHoldNodeUID || !codexStopHoldAdmitted(op) || op.Receipt != nil {
		t.Fatalf("admitted loss should retain the hold binding and require recovery: %+v", op)
	}
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopRecoveryRequired, codexStopTargetMissing)
	f.now = f.now.Add(2 * rescueRetry)
	f.reconcile()
	f.noPod()
	if f.writes("create *v1.Pod ") != 2 || len(f.bound) != 2 || waitClaim(t, f.s.Name).UID != f.home.UID {
		t.Fatal("admitted hold loss allowed replacement, another rescue, or HOME substitution")
	}
}

func TestCodexStopJ20UnadmittedRecoveryHoldLossClearsSlot(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	before := f.bindUnadmittedRecoveryHold()
	f.finishPodInEnvtest()
	f.reconcile()
	f.noPod()
	s := session(t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopRecoveryHold || op.OperationID != before.OperationID ||
		op.RecoveryHoldUID != "" || op.RecoveryHoldNodeName != "" || op.RecoveryHoldNodeUID != "" ||
		op.RecoveryHoldRescueAttempted == nil || *op.RecoveryHoldRescueAttempted ||
		!apiequality.Semantic.DeepEqual(op.Terminated, before.Terminated) || f.writes("create *v1.Pod ") != 2 {
		t.Fatalf("unadmitted loss should clear the slot before creating a new hold: %+v", op)
	}
	f.reconcile()
	hold := waitPod(t, f.s.Name)
	s = session(t, f.s.Name)
	if hold.UID == f.pod.UID || !isHoldPod(hold) || hold.Annotations[codexStopHoldAnnotation] != before.OperationID ||
		hold.Annotations[codexStopHomeUIDAnnotation] != before.HomeClaimUID ||
		!apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop, op) || f.writes("create *v1.Pod ") != 3 || len(f.bound) != 1 {
		t.Fatalf("expected another unadmitted hold for the same operation: op=%+v pod=%s annotations=%v", s.Status.CodexRemoteStop, hold.UID, hold.Annotations)
	}
}

func TestCodexStopUnknownHoldAdmissionIsNotFalse(t *testing.T) {
	op := &v1alpha1.CodexRemoteStopStatus{}
	if codexStopHoldUnadmitted(op) || codexStopHoldAdmitted(op) {
		t.Fatal("an absent admission bit is unknown")
	}
	op.RecoveryHoldRescueAttempted = new(false)
	if !codexStopHoldUnadmitted(op) || codexStopHoldAdmitted(op) {
		t.Fatal("explicit false is the only non-admission decision")
	}
	*op.RecoveryHoldRescueAttempted = true
	if codexStopHoldUnadmitted(op) || !codexStopHoldAdmitted(op) {
		t.Fatal("true records possible writer dispatch")
	}
}

func TestCodexStopRecoveryHoldAdmissionSurvivesLostCreateAndRestart(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	s := f.enterRecoveryHold()
	f.writer.podCreateResponseErr = errLostCodexStopAck
	f.reconcile()
	hold := waitPod(t, f.s.Name)
	f.writer.podCreateResponseErr = nil
	f.markStopPodRunning(hold)
	f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
		if p, ok := obj.(*corev1.Pod); ok {
			p.Annotations[codexStopHoldAnnotation] = "different-operation"
		}
	}}
	f.reconcile()
	s = session(t, s.Name)
	if s.Status.CodexRemoteStop.RecoveryHoldUID != "" || len(f.commands) != 2 {
		t.Fatalf("operation adopted a different hold: %+v", s.Status)
	}
	f.reader = k8s
	f.reconcile()
	f.writer.updateStatus = func(next *v1alpha1.AgentSession, write func() error) error {
		if codexStopHoldAdmitted(next.Status.CodexRemoteStop) {
			if err := write(); err != nil {
				return err
			}
			return errLostCodexStopAck
		}
		return write()
	}
	if _, err := f.reconcileError(); !errors.Is(err, errLostCodexStopAck) {
		t.Fatalf("wanted the lost admission write response, got %v", err)
	}
	s = session(t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if !codexStopHoldAdmitted(op) || op.RecoveryHoldUID != string(hold.UID) ||
		op.RecoveryHoldNodeUID != string(f.node.UID) || !codexStopHoldCapabilityMatches(s) ||
		len(f.bound) != 1 || f.writes("create *v1.Pod ") != 2 {
		t.Fatalf("admission and capability did not persist without exec: %+v", s.Status)
	}
	f.writer.updateStatus = nil
	if result := f.reconcile(); result.RequeueAfter != rescueRetry || len(f.bound) != 1 {
		t.Fatalf("restart dispatched before the first attempt's deadline: %v, %v", result, f.bound)
	}
	f.now = f.now.Add(rescueRetry)
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return f.goodReport(request), nil
	}
	f.reconcile()
	if s := session(t, f.s.Name); !codexStopCompletedRescue(s) || len(f.bound) != 2 || f.bound[1].PodUID != string(hold.UID) {
		t.Fatalf("restart failed to rescue the existing bound hold: %+v", s.Status)
	}
}

func TestCodexStopRecoveryHoldAdmissionRequiresFreshIdentities(t *testing.T) {
	for _, kind := range []string{"pod operation", "node", "HOME", "node after write"} {
		t.Run(kind, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.bindUnadmittedRecoveryHold()
			freshReads := false
			if kind == "node after write" {
				f.writer.updateStatus = func(next *v1alpha1.AgentSession, write func() error) error {
					err := write()
					if err == nil && codexStopHoldAdmitted(next.Status.CodexRemoteStop) {
						freshReads = true
					}
					return err
				}
			} else {
				f.onProbe = func() { freshReads = true }
			}
			f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
				if !freshReads {
					return
				}
				switch current := obj.(type) {
				case *corev1.Pod:
					if kind == "pod operation" {
						current.Annotations[codexStopHoldAnnotation] = "a different operation"
					}
				case *corev1.Node:
					if kind == "node" || kind == "node after write" {
						current.UID = "a-replacement-node"
					}
				case *corev1.PersistentVolumeClaim:
					if kind == "HOME" {
						current.UID = "a-replacement-home"
					}
				}
			}}
			run := f.runWith(f.reconciler())
			result := run()
			op := session(t, f.s.Name).Status.CodexRemoteStop
			if !freshReads || codexStopHoldAdmitted(op) != (kind == "node after write") ||
				len(f.bound) != 1 || f.writes("delete *v1.Pod ") != 1 || op.Receipt != nil {
				t.Fatalf("changed %s did not fence admission or dispatch: %+v, requests=%v", kind, op, f.bound)
			}
			if kind == "node" {
				if result.RequeueAfter != codexStopBackoffInitial || run().RequeueAfter != codexStopBackoffInitial || len(f.commands) != 3 {
					t.Fatalf("lost node after probe retried before backoff: wait=%s, commands=%v", result.RequeueAfter, f.commands)
				}
			}
		})
	}
}

func TestCodexStopAdmittedRecoveryHoldRequiresReadableNode(t *testing.T) {
	for _, stage := range []string{"after attempt write", "after rescue exec"} {
		t.Run(stage, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.bindUnadmittedRecoveryHold()
			f.reconcile() // Admit rescue and keep the hold after a failed exec.
			before := session(t, f.s.Name).Status.CodexRemoteStop
			if !codexStopHoldAdmitted(before) || len(f.bound) != 2 {
				t.Fatalf("test did not start with an admitted hold: %+v", before)
			}
			f.now = f.now.Add(rescueRetry)
			nodeUnavailable := false
			f.reader = codexStopTestReader{Reader: k8s, fail: func(obj client.Object) error {
				if _, isNode := obj.(*corev1.Node); isNode && nodeUnavailable {
					return errors.New("node read unavailable")
				}
				return nil
			}}
			f.writer.updateStatus = func(next *v1alpha1.AgentSession, write func() error) error {
				err := write()
				if err == nil && stage == "after attempt write" &&
					next.Status.CodexRemoteStop.LastAttemptAt.After(before.LastAttemptAt.Time) {
					nodeUnavailable = true
				}
				return err
			}
			f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
				if stage == "after rescue exec" {
					nodeUnavailable = true
				}
				return f.goodReport(request), nil
			}
			f.reconcile()
			s := session(t, f.s.Name)
			wantExecs := 2
			if stage == "after rescue exec" {
				wantExecs = 3
			}
			if op := s.Status.CodexRemoteStop; !nodeUnavailable || len(f.bound) != wantExecs ||
				op.Phase != v1alpha1.CodexRemoteStopRecoveryHold || op.Receipt != nil ||
				s.Status.Rescue != nil || f.writes("delete *v1.Pod ") != 1 {
				t.Fatalf("unreadable node at %s let rescue advance: %+v, execs=%d", stage, s.Status, len(f.bound))
			}
		})
	}
}

func TestCodexStopRecoveryHoldRefusesUnexpectedHoldAck(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ackActor = codexStopTestActor
	f.bindUnadmittedRecoveryHold()
	// The CRD can store this shape independently of the proposed policy.
	ack := f.storeAck(true, nil)
	f.reconcile()
	s := session(t, f.s.Name)
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopConflictReason, codexStopConflictMessage)
	if op := s.Status.CodexRemoteStop; !apiequality.Semantic.DeepEqual(op.RecoveryHoldAck, ack) ||
		!codexStopHoldUnadmitted(op) || len(f.commands) != 2 || f.writes("delete *v1.Pod ") != 1 {
		t.Fatalf("unexpected hold ACK changed the hold decision or allowed exec: %+v, %v", s.Status, f.commands)
	}
}

func TestCodexStopRecoveryHoldCreateRechecksHome(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.enterRecoveryHold()
	claimReads := 0
	f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
		if claim, ok := obj.(*corev1.PersistentVolumeClaim); ok {
			claimReads++
			if claimReads == 2 {
				claim.UID = "a-replacement-home"
			}
		}
	}}
	f.reconcile()
	f.noPod()
	s := session(t, f.s.Name)
	if claimReads != 2 || f.writes("create *v1.Pod ") != 1 || s.Status.CodexRemoteStop.RecoveryHoldUID != "" {
		t.Fatalf("late HOME mismatch allowed a hold to be created: %+v", s.Status)
	}
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopConflictReason, codexStopConflictMessage)
}

func TestCodexStopRecoveryHoldRemovalAndAdmissionShareOneDecision(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.bindUnadmittedRecoveryHold()
	competed := false
	f.writer.updateStatus = func(next *v1alpha1.AgentSession, write func() error) error {
		if codexStopHoldAdmitted(next.Status.CodexRemoteStop) && !competed {
			competed = true
			live := session(t, f.s.Name)
			live.Status.CodexRemoteStop.RecoveryHoldRemovalPending = true
			if err := k8s.Status().Update(t.Context(), live); err != nil {
				t.Fatal(err)
			}
		}
		return write()
	}
	f.reconcile()
	s := session(t, f.s.Name)
	if !competed || !codexStopHoldUnadmitted(s.Status.CodexRemoteStop) || !s.Status.CodexRemoteStop.RecoveryHoldRemovalPending ||
		f.writes("delete *v1.Pod ") != 1 || len(f.bound) != 1 {
		t.Fatalf("stale admission overwrote or bypassed ordinary removal: %+v", s.Status)
	}
	f.writer.updateStatus = nil
	f.reconcile()
	if f.writes("delete *v1.Pod ") != 2 || len(f.bound) != 1 {
		t.Fatalf("the acknowledged removal decision did not win: %v, %v", f.writer.writesTo(), f.bound)
	}
}

func TestCodexStopUnpullableRecoveryDigestKeepsRescuePending(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	before := f.bindUnadmittedRecoveryHold()
	holdUID := f.pod.UID
	f.pod.Status.Phase = corev1.PodPending
	f.pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: ContainerName, Image: before.RecoveryImageDigest,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
	}}
	f.updatePodStatus()
	f.reconcile()
	f.now = f.now.Add(2 * rescueRetry)
	f.reconcile()
	s := session(t, f.s.Name)
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopHoldImagePull, codexStopHoldPullWait)
	if op := s.Status.CodexRemoteStop; !apiequality.Semantic.DeepEqual(op, before) || !codexStopHoldUnadmitted(op) ||
		f.writes("create *v1.Pod ") != 2 || f.writes("delete *v1.Pod ") != 1 || len(f.commands) != 2 ||
		waitPod(t, s.Name).UID != holdUID || waitClaim(t, s.Name).UID != f.home.UID {
		t.Fatalf("pull failure released or replaced recovery: %+v, writes=%v", s.Status, f.writer.writesTo())
	}
	// A kubelet observation that the same saved digest is running is the
	// availability signal. The hold still needs a protected probe and rescue.
	f.pod.Status.Phase = corev1.PodRunning
	f.pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	f.setImageID(before.RecoveryImageDigest)
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return f.goodReport(request), nil
	}
	f.reconcile()
	if s := session(t, f.s.Name); !codexStopCompletedRescue(s) || len(f.bound) != 2 || f.bound[1].PodUID != string(holdUID) {
		t.Fatalf("restored saved image bypassed or failed its own rescue: %+v", s.Status)
	}
}

func TestCodexStopRecoveryHoldProbeFailureNeverAdmitsRescue(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	before := f.bindUnadmittedRecoveryHold()
	f.qualified = "old, unsupported version output"
	run := f.runWith(f.reconciler())
	if result := run(); result.RequeueAfter != codexStopBackoffInitial {
		t.Fatalf("first probe failure requeued after %s", result.RequeueAfter)
	}
	s := session(t, f.s.Name)
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopHoldProbeFailed, codexStopHoldProbeWait)
	if !apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop, before) || len(f.bound) != 1 || len(f.commands) != 3 {
		t.Fatalf("failed capability probe advanced recovery or fell back: %+v, %v", s.Status, f.commands)
	}
	f.qualified = codexStopCapableAnswer
	f.now = f.now.Add(codexStopBackoffInitial)
	prefix, digest, _ := strings.Cut(before.RecoveryImageDigest, "@sha256:")
	other := strings.Repeat("b", 64)
	if digest == other {
		other = strings.Repeat("c", 64)
	}
	f.setImageID(prefix + "@sha256:" + other)
	run()
	s = session(t, f.s.Name)
	if !s.Status.CodexRemoteStop.RecoveryHoldRemovalPending || !codexStopHoldUnadmitted(s.Status.CodexRemoteStop) ||
		f.writes("delete *v1.Pod ") != 1 || len(f.bound) != 1 {
		t.Fatalf("image conflict failed to commit removal before Delete: %+v, writes=%v", s.Status, f.writer.writesTo())
	}
	deleteCalled := false
	f.writer.deletePod = func(p *corev1.Pod, opts *client.DeleteOptions) {
		deleteCalled = true
		op := session(t, f.s.Name).Status.CodexRemoteStop
		if !codexStopHoldUnadmitted(op) || string(p.UID) != op.RecoveryHoldUID || p.Status.Phase != corev1.PodRunning ||
			opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != p.UID ||
			opts.Preconditions.ResourceVersion == nil || *opts.Preconditions.ResourceVersion != p.ResourceVersion || opts.GracePeriodSeconds != nil {
			t.Fatalf("unadmitted hold removal lacked exact UID/RV, false admission or ordinary grace: %v, %+v", opts, op)
		}
	}
	// An unrelated writer can refresh conditions during an unresolved Delete
	// without clearing the protected removal decision.
	s.Status.Conditions = nil
	if err := k8s.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
		if claim, ok := obj.(*corev1.PersistentVolumeClaim); ok {
			claim.UID = "another-home-claim"
		}
	}}
	f.reconcile()
	if deleteCalled {
		t.Fatal("a changed HOME claim allowed ordinary hold removal")
	}
	f.reader = k8s
	f.reconcile()
	f.finishPodInEnvtest()
	if !deleteCalled {
		t.Fatal("the controller did not remove the exact non-admitted running hold")
	}
	f.now = f.now.Add(2 * rescueRetry)
	f.reconcile()
	f.noPod()
	s = session(t, f.s.Name)
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopHoldImageRepair, codexStopHoldRepairWait)
	before.RecoveryHoldRemovalPending = true
	if op := s.Status.CodexRemoteStop; !apiequality.Semantic.DeepEqual(op, before) || len(f.bound) != 1 ||
		f.writes("create *v1.Pod ") != 2 || waitClaim(t, f.s.Name).UID != f.home.UID {
		t.Fatalf("ordinary disposal completed or substituted the stopped HOME or image: %+v", s.Status)
	}
}

func TestCodexStopUnmappableRecoveryHoldImageBacksOff(t *testing.T) {
	for _, kind := range []string{"bare config hash", "different repository"} {
		t.Run(kind, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			before := f.bindUnadmittedRecoveryHold()
			_, digest, _ := strings.Cut(before.RecoveryImageDigest, "@")
			imageID := "sha256:" + strings.Repeat("b", 64)
			if kind == "different repository" {
				imageID = "registry.example/other/agent@" + digest
			}
			f.setImageID(imageID)
			run := f.runWith(f.reconciler())
			for i, delay := range []time.Duration{5, 10, 20, 40, 80, 160, 300, 300} {
				want := delay * time.Second
				if got := run().RequeueAfter; got != want {
					t.Fatalf("attempt %d requeued after %s, want %s", i, got, want)
				}
				if got := run().RequeueAfter; got != want || len(f.commands) != 3+i {
					t.Fatalf("watch event retried qualification before deadline: wait=%s commands=%v", got, f.commands)
				}
				f.now = f.now.Add(want)
			}
			s := session(t, f.s.Name)
			expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopHoldProbeFailed, codexStopHoldProbeWait)
			if !apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop, before) || len(f.bound) != 1 ||
				f.writes("delete *v1.Pod ") != 1 || waitPod(t, f.s.Name).UID != f.pod.UID {
				t.Fatalf("unmappable image admitted rescue or removed hold: %+v", s.Status)
			}
			f.setImageID(before.RecoveryImageDigest)
			run()
			if got := session(t, f.s.Name).Status.CodexRemoteStop; !codexStopHoldAdmitted(got) || len(f.bound) != 2 {
				t.Fatalf("valid digest after backoff did not admit the same hold: %+v", got)
			}
		})
	}
}

func TestCodexStopUnadmittedRecoveryHoldBacksOffOnNodeLoss(t *testing.T) {
	for _, state := range []string{"before node binding", "bound", "ended"} {
		t.Run(state, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			if state == "before node binding" {
				f.enterRecoveryHold()
				f.reconcile()
				hold := waitPod(t, f.s.Name)
				f.reconcile() // Bind the unscheduled pod UID.
				f.markStopPodRunning(hold)
			} else {
				f.bindUnadmittedRecoveryHold()
			}
			if state == "ended" {
				f.endStopPod()
			}
			before := session(t, f.s.Name).Status.CodexRemoteStop
			nodeReads := 0
			f.reader = codexStopTestReader{Reader: k8s, fail: func(obj client.Object) error {
				if _, isNode := obj.(*corev1.Node); isNode {
					nodeReads++
					return apierrors.NewNotFound(schema.GroupResource{Resource: "nodes"}, f.node.Name)
				}
				return nil
			}}
			run := f.runWith(f.reconciler())
			for i, want := range []time.Duration{5 * time.Second, 10 * time.Second} {
				if got := run().RequeueAfter; got != want {
					t.Fatalf("unavailable node requeued after %s, want %s", got, want)
				}
				if got := run().RequeueAfter; got != want || nodeReads != i+1 {
					t.Fatalf("node was read before the deadline: wait=%s reads=%d", got, nodeReads)
				}
				f.now = f.now.Add(want)
			}
			if s := session(t, f.s.Name); !apiequality.Semantic.DeepEqual(s.Status.CodexRemoteStop, before) ||
				len(f.commands) != 2 || f.writes("delete *v1.Pod ") != 1 {
				t.Fatalf("node loss changed the hold decision: %+v, commands=%v", s.Status, f.commands)
			}
		})
	}
}

func TestCodexStopRecoveryHoldCreationFailuresStayBlocked(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, detail string
		createAttempts       int
	}{
		{"build", "Could not build", `profile "removed-profile" is not in the templates`, 0},
		{"mark", "Could not prepare", "session document exceeds the bounded transport", 0},
		{"create", "Could not create", "quota refused the hold", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			before := f.enterRecoveryHold()
			switch tc.name {
			case "build":
				f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
					if s, ok := obj.(*v1alpha1.AgentSession); ok {
						s.Spec.Profile = "removed-profile"
					}
				}}
			case "mark":
				// The base document fits exactly. Marking adds the protected
				// recovery field and pushes it over the transport boundary.
				candidate := before.DeepCopy()
				candidate.Spec.Base = "x"
				doc, err := sessionDocument(candidate, false)
				if err != nil {
					t.Fatal(err)
				}
				base := strings.Repeat("x", 1+protocol.MaxSessionBytes-len(doc))
				f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
					if s, ok := obj.(*v1alpha1.AgentSession); ok {
						s.Spec.Base = base
					}
				}}
			case "create":
				f.writer.podCreateErr = apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, f.s.Name,
					errors.New(tc.detail+": "+strings.Repeat("x", maxMessage)))
			}
			if result := f.reconcile(); result != codexStopRetry {
				t.Fatalf("blocked create retry = %+v, want %+v", result, codexStopRetry)
			}
			f.noPod()
			s := session(t, f.s.Name)
			expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopHoldCreateFailed, tc.prefix)
			if msg := condition(&s.Status, ConditionRemovalBlocked).Message; !strings.Contains(msg, tc.detail) ||
				tc.name == "create" && (len(msg) != maxMessage || !strings.HasSuffix(msg, "...")) {
				t.Fatalf("unexpected create detail %q", msg)
			}
			if codexStopRecordsChanged(before, s) || f.writes("create *v1.Pod ") != 1+tc.createAttempts ||
				f.writes("delete *v1.Pod ") != 1 || len(f.bound) != 1 || waitClaim(t, f.s.Name).UID != f.home.UID {
				t.Fatalf("failed hold creation changed the recovery state: %+v, writes=%v", s.Status, f.writer.writesTo())
			}
		})
	}
}

func TestCodexStopEndedRecoveryHoldReportsBlocked(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.bindUnadmittedRecoveryHold()
	before := session(t, f.s.Name)
	f.endStopPod()
	f.now = f.now.Add(41 * time.Second)
	f.reconcile()
	s := session(t, f.s.Name)
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopHoldEnded, "The recovery hold pod ended")
	pod := waitPod(t, f.s.Name)
	if codexStopRecordsChanged(before, s) || pod.UID != f.pod.UID || !pod.DeletionTimestamp.IsZero() ||
		f.writes("create *v1.Pod ") != 2 || f.writes("delete *v1.Pod ") != 1 || len(f.commands) != 2 {
		t.Fatalf("an ended hold advanced recovery: status=%+v writes=%v commands=%q", s.Status, f.writer.writesTo(), f.commands)
	}
}

func TestCodexStopUntouchedOrdinaryHoldResumeKeepsD55(t *testing.T) {
	for _, qualified := range []bool{false, true} {
		name := "untouched"
		if qualified {
			name = "qualified without stop intent"
		}
		t.Run(name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.ordinaryArchiveHold()
			if qualified {
				f.loseCapabilityResponse()
			}
			s := session(t, f.s.Name)
			s.Status.Rescue = &v1alpha1.RescueStatus{
				PodUID: string(f.pod.UID), Generation: s.Generation, Result: v1alpha1.RescueFailed,
				Stamp: "prior-generic-rescue", At: &metav1.Time{Time: f.now}, Message: "previous generic rescue failed",
			}
			if err := k8s.Status().Update(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			calls := len(f.commands)
			f.resume()
			f.reconcile()
			if p := waitPod(t, f.s.Name); p.DeletionTimestamp.IsZero() || p.UID != f.pod.UID {
				t.Fatal("D-55 did not remove the ordinary hold")
			}
			if len(f.commands) != calls || session(t, f.s.Name).Status.CodexRemoteStop != nil {
				t.Fatal("resume manufactured a stop for the ordinary hold")
			}
		})
	}
}

func TestCodexStopOrdinaryHoldResumeDoesNotRequireSuccessfulGitRescue(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ordinaryArchiveHold()
	f.reply = f.failedGitReport
	f.reconcile()
	s := f.retained()
	pending := s.Status.CodexRemoteStop
	if pending.Phase != v1alpha1.CodexRemoteStopPending || pending.PodRole != v1alpha1.CodexRemoteStopHold ||
		pending.Receipt != nil || pending.Rescue != nil || s.Status.Rescue.Result != v1alpha1.RescueFailed {
		t.Fatalf("an ordinary hold needs successful Git rescue while suspended: status=%+v", s.Status)
	}
	f.resume()
	f.reconcile()
	f.retained()
	f.now = f.now.Add(rescueRetry)
	f.reconcile()
	committed := f.committed(session(t, f.s.Name).Generation)
	if committed.Rescue.Result != string(v1alpha1.RescueFailed) || committed.OperationID != pending.OperationID {
		t.Fatalf("resume failed to record the completed hold stop and failed Git rescue: %+v", committed)
	}
	f.reconcile()
	f.terminating()
	f.finishPodInEnvtest()
	f.reconcile()
	f.noPod()
	s = session(t, f.s.Name)
	if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete ||
		condition(&s.Status, ConditionRescueFailed).Status != metav1.ConditionTrue ||
		waitClaim(t, f.s.Name).UID != f.home.UID {
		t.Fatalf("Complete must keep HOME and the failed rescue: status=%+v", s.Status)
	}
}

func TestCodexStopNamedOrdinaryHoldArchivesEmptyHome(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.ordinaryArchiveHold()
	suspendedAt := session(t, f.s.Name).Status.SuspendedAt
	imageID := f.pod.Status.ContainerStatuses[0].ImageID
	f.setImageID("sha256:" + strings.Repeat("e", 64))
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		if request == nil {
			return protocol.RescueReport{}, errors.New("the capable hold refuses an unbound rescue")
		}
		report := f.goodReport(request)
		report.Agent.WasRunning = false
		report.Repos, report.VolumeEmpty = nil, true
		return report, nil
	}
	f.reconcile()
	s := f.retained()
	blocked := condition(&s.Status, ConditionRemovalBlocked)
	if blocked == nil || blocked.Reason != codexStopImageUnresolved || s.Status.CodexRemoteStop != nil ||
		s.Status.Phase != v1alpha1.PhasePending || suspendedAt == nil || !s.Status.SuspendedAt.Equal(suspendedAt) {
		t.Fatalf("a qualification refusal must keep the ordinary hold's archive clock: %+v", s.Status)
	}
	f.setImageID(imageID)
	f.now = f.now.Add(rescueRetry)
	f.reconcile()
	op := f.committed(session(t, f.s.Name).Generation)
	if op.PodRole != v1alpha1.CodexRemoteStopHold || op.Rescue.Result != string(v1alpha1.RescueCleanAndPushed) {
		t.Fatalf("capable empty hold must rescue before archive: %+v", op)
	}
	f.reconcile()
	f.terminating()
	f.finishPodInEnvtest()
	f.reconcile()
	f.reconcile()
	f.reconcile() // Finish the PVC finalizer patch after deletion changes its resource version.
	finishClaimDelete(t, f.s.Name)
	f.reconcile()
	s = session(t, f.s.Name)
	if s.Status.ArchivedAt == nil || s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete ||
		!apierrors.IsNotFound(k8s.Get(t.Context(), client.ObjectKeyFromObject(f.home), &corev1.PersistentVolumeClaim{})) ||
		len(f.bound) != 1 {
		t.Fatalf("ordinary bound empty rescue did not let archive finish: status=%+v writes=%v", s.Status, f.writer.writesTo())
	}
}

func TestCodexStopLegacyOrdinaryHoldsStillArchive(t *testing.T) {
	for _, named := range []bool{false, true} {
		name := "unnamed"
		if named {
			name = "older image"
		}
		t.Run(name, func(t *testing.T) {
			f := newCodexStopFixture(t, named, nil)
			f.probeErr = exec.CodeExitError{Err: errors.New("old agentd does not recognize the version option"), Code: 2}
			f.ordinaryArchiveHold()
			f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
				if request != nil {
					t.Fatal("legacy hold received a bound request")
				}
				report := f.goodReport(nil)
				report.Agent.WasRunning = false
				report.Repos, report.VolumeEmpty = nil, true
				return report, nil
			}
			f.reconcile()
			want := [][]string{{"/usr/local/bin/agentd", "ctl", "rescue", "--stop-agent"}}
			annotation, annotated := f.pod.Annotations[codexStopHomeUIDAnnotation]
			if named {
				want = [][]string{
					{"/usr/local/bin/agentd", "version", "--format=json"},
					{"/usr/local/bin/agentd", "ctl", "rescue", "--stop-agent"},
				}
				if !annotated || annotation != string(f.home.UID) {
					t.Fatalf("named hold HOME annotation = %q, want %q", annotation, f.home.UID)
				}
			} else if annotated {
				t.Fatalf("unnamed hold unexpectedly carries HOME annotation %q", annotation)
			}
			f.legacySuspended(want[len(want)-1], len(want))
			f.finishPodInEnvtest()
			f.reconcile()
			f.reconcile()
			finishClaimDelete(t, f.s.Name)
			f.reconcile()
			s := session(t, f.s.Name)
			if err := archived(&s.Status); err != nil || s.Status.CodexRemoteStopCapability != nil || s.Status.CodexRemoteStop != nil {
				t.Fatalf("legacy hold archive changed: %v status=%+v", err, s.Status)
			}
			if !slices.EqualFunc(f.commands, want, slices.Equal[[]string, string]) {
				t.Fatalf("hold execs = %q, want %q", f.commands, want)
			}
		})
	}
}

func TestCodexStopSecondLifecycleCannotReusePriorReceipt(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	previous := f.commitStop()
	f.reconcile()
	f.finishPodInEnvtest()
	f.resume()
	f.reconcile()
	f.reconcile()
	f.reconcile()
	f.markStopPodRunning(waitPod(t, f.s.Name))
	f.suspend()
	f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return f.goodReport(&protocol.CodexStopBinding{
			OperationID: previous.OperationID, SessionUID: previous.SessionUID, PodUID: previous.PodUID,
		}), nil
	}
	f.reconcile()
	s := session(t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopPending || op.OperationID == previous.OperationID ||
		op.PodUID == previous.PodUID || op.PodUID != string(f.pod.UID) || op.HomeClaimUID != previous.HomeClaimUID ||
		op.Receipt != nil || op.Rescue != nil || f.writes("delete *v1.Pod ") != 1 {
		t.Fatalf("a new operation inherited a prior stop's evidence: %+v writes=%v", op, f.writer.writesTo())
	}
	f.now = f.now.Add(rescueRetry)
	f.reply = nil
	f.reconcile()
	op = session(t, f.s.Name).Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopRemovalCommitted || op.Receipt.PodUID != string(f.pod.UID) ||
		op.OperationID == previous.OperationID || len(f.bound) != 3 {
		t.Fatalf("the exact replacement stop could not complete: %+v, requests=%v", op, f.bound)
	}
}

func TestCodexStopCapabilityOnlyPodLossKeepsHomeAndCanResume(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.loseCapabilityResponse()
	recorded := f.retained().Status.CodexRemoteStopCapability
	f.finishPodInEnvtest()
	f.resume()
	f.reconcile()
	replacement := waitPod(t, f.s.Name)
	s := session(t, f.s.Name)
	if replacement.UID == f.pod.UID || replacement.Annotations[codexStopHomeUIDAnnotation] != recorded.HomeClaimUID ||
		s.Status.CodexRemoteStop != nil || *s.Status.CodexRemoteStopCapability != *recorded || len(f.bound) != 0 {
		t.Fatalf("a qualification-only pod loss changed bindings or blocked resume: status=%+v", s.Status)
	}
	f.markStopPodRunning(replacement)
	f.suspend()
	f.reconcile()
	s = session(t, f.s.Name)
	op := s.Status.CodexRemoteStop
	if op.Phase != v1alpha1.CodexRemoteStopRemovalCommitted || op.PodUID != string(replacement.UID) ||
		s.Status.CodexRemoteStopCapability.PodUID != string(replacement.UID) || len(f.bound) != 1 {
		t.Fatalf("the new pod must qualify and stop under its own UID: %+v", s.Status)
	}
}

func TestCodexStopUnannotatedSuccessorCannotReady(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.loseCapabilityResponse()
	before := session(t, f.s.Name)
	f.finishPodInEnvtest()
	f.resume()
	f.writer.createPod = func(pod *corev1.Pod) { delete(pod.Annotations, codexStopHomeUIDAnnotation) }
	f.reconcile()
	successor := waitPod(t, f.s.Name)
	if successor.UID == f.pod.UID || !controlledBySession(successor, before) ||
		!codexStopUsesHome(before, successor, f.home) || !CodexStopPodNamed(before, successor) {
		t.Fatal("expected an owned named successor mounting the original claim")
	}
	f.markStopPodRunning(successor)
	// Desired Running bypasses requalification, so the successor guard itself
	// must block a pod that is Ready but lacks the original HOME UID binding.
	f.reconcile()
	s := f.retained()
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopConflictReason, codexStopConflictMessage)
	if codexStopRecordsChanged(before, s) || len(f.commands) != 1 || f.writes("create *v1.Pod ") != 2 {
		t.Fatalf("unannotated successor changed the stop binding or ran exec: status=%+v commands=%q", s.Status, f.commands)
	}
}

func TestCodexStopRecoveryHoldBackoffAcrossFailureReasons(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	before := f.bindUnadmittedRecoveryHold()
	nodeChanged := false
	f.qualified = "unsupported version output"
	f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
		if node, ok := obj.(*corev1.Node); ok && nodeChanged {
			node.UID = "different-node"
		}
	}}
	r := f.reconciler()
	run := f.runWith(r)
	for i, want := range []time.Duration{5, 10, 20, 40, 80, 160, 300, 300} {
		want *= time.Second
		nodeChanged = i%2 == 0
		reason := codexStopHoldProbeFailed
		if nodeChanged {
			reason = codexStopConflictReason
		}
		result := run()
		got := session(t, f.s.Name)
		expectCodexStopBlocked(t, got, v1alpha1.PhasePending, reason, "")
		if result.RequeueAfter != want || !apiequality.Semantic.DeepEqual(before, got.Status.CodexRemoteStop) {
			t.Fatalf("failure %d: wait %s want %s; operation %+v", i, result.RequeueAfter, want, got.Status.CodexRemoteStop)
		}
		if i >= 2 {
			f.suspend()
			expect := run()
			st := session(t, f.s.Name)
			expectCodexStopBlocked(t, st, v1alpha1.PhaseSuspended, reason, "")
			f.resume()
			resumed := run()
			st = session(t, f.s.Name)
			expectCodexStopBlocked(t, st, v1alpha1.PhasePending, reason, "")
			if expect.RequeueAfter != want || resumed.RequeueAfter != want || !apiequality.Semantic.DeepEqual(before, st.Status.CodexRemoteStop) {
				t.Fatal("mode change reset recovery backoff or changed the hold")
			}
		}
		f.now = f.now.Add(want)
	}
	nodeChanged = false
	f.qualified = codexStopCapableAnswer
	run()
	got := session(t, f.s.Name)
	view := codexStopView{s: got, pod: f.pod}
	if !codexStopHoldAdmitted(got.Status.CodexRemoteStop) || r.codexStopBackoff.remaining(view.backoffKey(), f.now.Add(-time.Second)) > 0 {
		t.Fatal("confirmed writer admission did not clear the old hold backoff")
	}
}

func TestCodexStopBackoffPrunesAbandonedHold(t *testing.T) {
	var backoffs codexStopBackoffs
	now := time.Unix(1, 0)
	abandoned := codexStopBackoffKey{pod: "abandoned-pod", holdOperation: "abandoned-stop"}
	active := codexStopBackoffKey{pod: "active-pod", holdOperation: "active-stop"}
	backoffs.fail(abandoned, codexStopHoldProbeFailed, now, codexStopBackoffInitial)

	now = now.Add(codexStopBackoffMax + codexStopBackoffInitial)
	backoffs.fail(active, codexStopHoldProbeFailed, now, codexStopBackoffInitial)
	if _, ok := backoffs.byKey[abandoned]; !ok {
		t.Fatal("hold backoff was pruned at the expiry boundary")
	}
	now = now.Add(time.Second)
	backoffs.fail(codexStopBackoffKey{pod: "next-pod", generation: 1}, codexStopImageUnresolved, now, codexStopBackoffInitial)
	if _, ok := backoffs.byKey[abandoned]; ok {
		t.Fatal("overdue hold backoff was retained")
	}
	if got := backoffs.remaining(active, now); got != codexStopBackoffInitial-time.Second {
		t.Fatalf("active hold backoff changed: %s", got)
	}
}
