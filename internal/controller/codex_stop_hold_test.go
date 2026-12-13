package controller

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
			want := [][]string{{"agentd", "ctl", "rescue", "--stop-agent"}}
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
			if !slices.EqualFunc(f.commands, want, slices.Equal[[]string, []string]) {
				t.Fatalf("hold execs = %q, want %q", f.commands, want)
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
