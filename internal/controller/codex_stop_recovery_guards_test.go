package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestCodexStopPrunedRecordBacksOffUntilPersisted(t *testing.T) {
	for _, stage := range []string{"capability", "operation"} {
		t.Run(stage, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			var prunedWrites int
			f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
				capability, operation := s.Status.CodexRemoteStopCapability, s.Status.CodexRemoteStop
				switch {
				case stage == "capability" && capability != nil:
					s.Status.CodexRemoteStopCapability = nil
				case stage == "operation" && operation != nil:
					s.Status.CodexRemoteStop = nil
				default:
					return write()
				}
				prunedWrites++
				err := write()
				// A real response is decoded into the object sent to the API.
				// An absent JSON member leaves its old value there. Only the
				// fresh API read sees what actually persisted.
				s.Status.CodexRemoteStopCapability, s.Status.CodexRemoteStop = capability, operation
				return err
			}
			run := f.runWith(f.reconciler())
			start := f.now
			for attempt := 1; f.now.Sub(start) < 30*time.Minute && attempt <= 12; attempt++ {
				wait := run().RequeueAfter
				want := min((5*time.Second)<<(attempt-1), 5*time.Minute)
				probes := 1
				if stage == "capability" {
					probes = attempt
				}
				if wait != want || prunedWrites != attempt || len(f.commands) != probes || len(f.bound) != 0 {
					t.Fatalf("unconfirmed %s attempt %d: wait=%s want=%s writes=%d argv=%q", stage, attempt, wait, want, prunedWrites, f.commands)
				}
				s := f.retained()
				blocked := condition(&s.Status, ConditionRemovalBlocked)
				if blocked == nil || blocked.Reason != codexStopRecordUnpersisted || !strings.Contains(blocked.Message, "CRD copy") ||
					s.Status.CodexRemoteStop != nil || s.Status.Rescue != nil ||
					(s.Status.CodexRemoteStopCapability == nil) != (stage == "capability") {
					t.Fatalf("pruned %s readback gave no accurate diagnostic: %+v", stage, s.Status)
				}
				f.now = f.now.Add(time.Second)
				if result := run(); result.RequeueAfter != want-time.Second || prunedWrites != attempt || len(f.commands) != probes {
					t.Fatalf("watch event bypassed backoff: result=%+v writes=%d argv=%q", result, prunedWrites, f.commands)
				}
				f.now = f.now.Add(want - time.Second)
			}
			if f.now.Sub(start) < 30*time.Minute {
				t.Fatal("too many attempts in the observation window")
			}
			f.writer.updateStatus = nil
			run()
			f.committed(session(t, f.s.Name).Generation)
			if len(f.bound) != 1 {
				t.Fatalf("repair should allow one bound stop, got %q", f.commands)
			}
		})
	}
}

func TestCodexStopUnconfirmedCommitKeepsDiagnosticDuringDurableWait(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
		if s.Status.Rescue != nil {
			return nil // The response claims commit; storage retains StopPending.
		}
		return write()
	}
	run := f.runWith(f.reconciler())
	if result := run(); result.RequeueAfter != codexStopBackoffInitial {
		t.Fatalf("unconfirmed commit did not back off: %+v", result)
	}
	f.now = f.now.Add(codexStopBackoffInitial)
	if result := run(); result.RequeueAfter != rescueRetry-codexStopBackoffInitial || len(f.bound) != 1 {
		t.Fatalf("write backoff bypassed the stored attempt deadline: %+v, argv=%q", result, f.commands)
	}
	s := f.retained()
	if c := condition(&s.Status, ConditionRemovalBlocked); c == nil || c.Reason != codexStopRecordUnpersisted {
		t.Fatalf("the durable retry wait overwrote the unconfirmed commit diagnostic: %+v", c)
	}
	f.writer.updateStatus = nil
	f.now = f.now.Add(rescueRetry - codexStopBackoffInitial)
	run()
	f.committed(s.Generation)
}

func TestCodexStopStaleSessionCacheCannotDeleteEndedOriginal(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	stale := session(t, f.s.Name)
	f.reply = func(*protocol.CodexStopBinding) (protocol.RescueReport, error) {
		return protocol.RescueReport{}, errors.New("agent container stopped before dispatch completed")
	}
	f.reconcile()
	op := f.pending()
	f.pod.Status.Phase = corev1.PodFailed
	if err := k8s.Status().Update(t.Context(), f.pod); err != nil {
		t.Fatal(err)
	}
	f.writer.getSession = func(cached *v1alpha1.AgentSession) { *cached = *stale.DeepCopy() }
	result := f.reconcile()
	for _, entry := range f.writer.orderLog() {
		if strings.HasPrefix(entry, "delete ") {
			t.Fatalf("the stale Session cache bypassed the pending stop: %s", entry)
		}
	}
	if result.RequeueAfter != time.Second || len(f.bound) != 1 || f.pending().OperationID != op.OperationID {
		t.Fatalf("the stale Session cache bypassed the pending stop: result=%+v argv=%q", result, f.commands)
	}
}

func TestCodexStopLegacyFenceRechecksGeneration(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	stale := session(t, f.s.Name)
	f.endOriginalPod()
	f.resume()
	f.writer.getSession = func(cached *v1alpha1.AgentSession) { *cached = *stale.DeepCopy() }
	result := f.reconcile()
	if result.RequeueAfter != time.Second || len(f.commands) != 0 || f.retained().Generation <= stale.Generation {
		t.Fatalf("unconfirmed desired generation allowed legacy ended-pod deletion: result=%+v writes=%v", result, f.writer.writesTo())
	}
}

func TestCodexStopLegacyFenceRetainsDifferentPodDuringStaleActiveStop(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	stale := session(t, f.s.Name)
	f.refuseStop()
	original := f.pod
	f.finishPodInEnvtest()
	replacement := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: original.Name, Namespace: original.Namespace,
			OwnerReferences: original.OwnerReferences, Annotations: original.Annotations},
		Spec: original.Spec,
	}
	envOf(replacement.Spec.Containers[0], protocol.CodexRemoteStopEnv).Value = ""
	replacement.Spec.NodeName = ""
	if err := k8s.Create(t.Context(), replacement); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(t.Context(), replacement) })
	f.writer.getSession = func(cached *v1alpha1.AgentSession) { *cached = *stale.DeepCopy() }
	result := f.reconcile()
	if result.RequeueAfter != time.Second || f.writes("delete *v1.Pod ") != 0 ||
		waitPod(t, f.s.Name).UID != replacement.UID {
		t.Fatalf("the legacy shortcut deleted a different same-name pod while the Session cache lagged: %v", f.writer.writesTo())
	}
}

func TestCodexStopQualificationBackoffDoesNotSilenceResuspend(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	image := f.pod.Status.ContainerStatuses[0].ImageID
	f.setImageID("sha256:" + strings.Repeat("f", 64))
	f.suspend()
	run := f.runWith(f.reconciler())
	if got := run().RequeueAfter; got != rescueRetry {
		t.Fatalf("unresolved image did not set the original backoff: %s", got)
	}
	f.resume()
	run()
	f.setImageID(image)
	f.suspend()
	run()
	s := f.retained()
	if s.Status.CodexRemoteStop == nil || s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRemovalCommitted || len(f.bound) != 1 {
		t.Fatalf("backoff from the prior generation silenced the new suspend: status=%+v cmds=%q", s.Status, f.commands)
	}
}

func TestCodexStopCommitClearsQualificationBackoff(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	s := session(t, f.s.Name)
	r := f.reconciler()
	key := codexStopBackoffKey{pod: f.pod.UID, generation: s.Generation}
	r.codexStopBackoff.fail(key, codexStopRecordUnpersisted, f.now, codexStopBackoffInitial)
	f.now = f.now.Add(codexStopBackoffInitial)
	f.runWith(r)()
	f.committed(s.Generation)
	if _, exists := r.codexStopBackoff.byKey[key]; exists {
		t.Fatal("acknowledged removal kept the old qualification backoff")
	}
}

func TestCodexStopReadFailureRefreshesActiveResumePhase(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.refuseStop()
	if s := session(t, f.s.Name); s.Status.Phase != v1alpha1.PhaseSuspended {
		t.Fatalf("suspend phase = %s", s.Status.Phase)
	}
	f.resume()
	f.reader = codexStopTestReader{Reader: k8s, fail: func(obj client.Object) error {
		if _, ok := obj.(*corev1.Pod); ok {
			return errors.New("pod read temporarily unavailable")
		}
		return nil
	}}
	f.reconcile()
	s := f.retained()
	blocked, ready := condition(&s.Status, ConditionRemovalBlocked), condition(&s.Status, ConditionPodReady)
	if s.Status.Phase != v1alpha1.PhasePending || blocked == nil || blocked.Reason != codexStopReadUnavailable ||
		ready == nil || ready.Status != metav1.ConditionFalse || ready.ObservedGeneration != s.Generation || len(f.bound) != 1 {
		t.Fatalf("active resume reported stale observed status: %+v", s.Status)
	}
}

func TestCodexStopStrayRecordsRespectImmutableScope(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.commitStop()
	recorded := session(t, f.s.Name)
	other := newSession(t, nil) // Immutable Claude task.
	other.Status.CodexRemoteStop, other.Status.CodexRemoteStopCapability =
		recorded.Status.CodexRemoteStop.DeepCopy(), recorded.Status.CodexRemoteStopCapability.DeepCopy()
	stray := other.Status.CodexRemoteStop
	stray.Phase = v1alpha1.CodexRemoteStopPending
	stray.Receipt, stray.Rescue, stray.RemovalCommittedAt = nil, nil, nil
	if err := k8s.Status().Update(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	r := f.reconciler()
	if _, handled, err := r.reconcileCodexStop(t.Context(), other, nil); !handled || err != nil {
		t.Fatalf("ineligible stray records were not cleared: handled=%t err=%v", handled, err)
	}
	clean := session(t, other.Name)
	if clean.Status.CodexRemoteStop != nil || clean.Status.CodexRemoteStopCapability != nil {
		t.Fatal("immutable ineligibility did not permit clearing stray records")
	}
	// Even a contradictory private-history status must not assign the
	// otherwise eligible Codex Session to the stray-record cleanup path.
	recorded.Status.PrivateHistory = &v1alpha1.PrivateHistoryStatus{
		Version: 1, SessionUID: string(recorded.UID), HomeClaim: f.home.Name, BindingGeneration: recorded.Generation,
		Admission: "Unknown", Provider: string(recorded.Spec.Agent), StopState: "Unknown",
	}
	if err := k8s.Status().Update(t.Context(), recorded); err != nil {
		t.Fatal(err)
	}
	f.finishPodInEnvtest()
	f.resume()
	f.reconcile()
	f.noPod()
	latched := session(t, f.s.Name)
	if latched.Status.CodexRemoteStop == nil || latched.Status.CodexRemoteStop.OperationID != recorded.Status.CodexRemoteStop.OperationID ||
		latched.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRemovalCommitted ||
		latched.Status.CodexRemoteStopCapability == nil || latched.Status.PrivateHistory == nil ||
		condition(&latched.Status, ConditionRemovalBlocked).Reason != codexStopConflictReason || len(f.bound) != 1 ||
		waitClaim(t, f.s.Name).UID != f.home.UID {
		t.Fatalf("private-history contradiction bypassed the active latch: %+v", latched.Status)
	}
}

func TestCodexStopTransientReadBeforeAnyRecord(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	f.reader = codexStopTestReader{Reader: k8s, fail: func(obj client.Object) error {
		if _, ok := obj.(*corev1.PersistentVolumeClaim); ok {
			return errors.New("test HOME read timed out")
		}
		return nil
	}}
	f.reconcile()
	s := f.retained()
	blocked := condition(&s.Status, ConditionRemovalBlocked)
	if blocked == nil || blocked.Reason != codexStopReadUnavailable || strings.Contains(blocked.Message, "recorded") ||
		s.Status.CodexRemoteStopCapability != nil || s.Status.CodexRemoteStop != nil || len(f.commands) != 0 {
		t.Fatalf("a failed read before qualification admitted a stop or suggested there was a record: status=%+v argv=%q", s.Status, f.commands)
	}
}

func TestCodexStopCapabilityUIDsMustMatch(t *testing.T) {
	for _, who := range []string{"Session", "pod"} {
		t.Run(who, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			f.loseCapabilityResponse()
			capability := f.retained().Status.CodexRemoteStopCapability.DeepCopy()
			v, err := f.reconciler().readCodexStopView(t.Context(), session(t, f.s.Name), f.pod)
			if err != nil || v == nil || !v.matchesCapability(capability) {
				t.Fatalf("fixture did not establish a matching binding: %v", err)
			}
			if who == "Session" {
				capability.SessionUID = "other-session"
			} else {
				capability.PodUID = "other-pod"
			}
			if v.matchesCapability(capability) {
				t.Fatalf("capability with a different %s UID matched", who)
			}
		})
	}
}

func TestCodexStopInitialLaneRequiresLivePodNeedingRescue(t *testing.T) {
	for _, why := range []string{"terminating pod", "already rescued"} {
		t.Run(why, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			s, pod := session(t, f.s.Name), f.pod.DeepCopy()
			if why == "terminating pod" {
				pod.DeletionTimestamp = &metav1.Time{Time: f.now}
			} else {
				s.Status.Rescue = &v1alpha1.RescueStatus{
					PodUID: string(pod.UID), Generation: s.Generation, Result: v1alpha1.RescueCleanAndPushed,
				}
			}
			_, handled, err := f.reconciler().reconcileCodexStop(t.Context(), s, pod)
			if err != nil || handled || len(f.commands) != 0 {
				t.Fatalf("irrelevant target entered the B1 lane: handled=%t err=%v argv=%q", handled, err, f.commands)
			}
		})
	}
}

func TestCodexStopReportRequiresUnchangedAcknowledgedRecords(t *testing.T) {
	for _, changed := range []string{"operation", "capability"} {
		t.Run(changed, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			var afterExec bool
			f.reply = func(request *protocol.CodexStopBinding) (protocol.RescueReport, error) {
				afterExec = true
				return f.goodReport(request), nil
			}
			f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
				if s, ok := obj.(*v1alpha1.AgentSession); ok && afterExec {
					if changed == "operation" {
						s.Status.CodexRemoteStop.LastAttemptAt.Time = f.now.Add(time.Second)
					} else {
						s.Status.CodexRemoteStopCapability.AgentVersion = "later-version"
					}
				}
			}}
			f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
				if s.Status.Rescue != nil {
					t.Fatalf("report reached a commit after the %s changed", changed)
				}
				return write()
			}
			if res := f.reconcile(); res.RequeueAfter != time.Second || len(f.bound) != 1 {
				t.Fatalf("changed %s should discard the bound report: result=%+v argv=%q", changed, res, f.commands)
			}
			f.pending()
		})
	}
}

// Use the controller's rescuer interface directly so the exec parser's own
// empty-stamp check cannot mask a missing report guard in the reconcile lane.
type codexStopUnstampedRescuer struct {
	*ExecRescuer
	fixture *codexStopFixture
}

func (r codexStopUnstampedRescuer) RescueCodexStop(_ context.Context, _ *v1alpha1.AgentSession, _ *corev1.Pod, binding protocol.CodexStopBinding) (protocol.RescueReport, error) {
	report := r.fixture.goodReport(&binding)
	report.Stamp = ""
	return report, nil
}

func TestCodexStopControllerRejectsEmptyStampBeforeCommit(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.suspend()
	r := f.reconciler()
	r.Rescuer = codexStopUnstampedRescuer{ExecRescuer: r.Rescuer.(*ExecRescuer), fixture: f}
	f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
		if s.Status.Rescue != nil {
			t.Fatal("an unstamped report reached a status write")
		}
		return write()
	}
	f.runWith(r)()
	f.pending()
	if c := condition(&f.retained().Status, ConditionRemovalBlocked); !strings.Contains(c.Message, "invalid stamp") {
		t.Fatalf("unexpected pending condition: %+v", c)
	}
}

func TestCodexStopTransientReadRetainsRunningReadinessAndBlocksStop(t *testing.T) {
	for _, failed := range []reflect.Type{
		reflect.TypeFor[*v1alpha1.AgentSession](), reflect.TypeFor[*corev1.Pod](), reflect.TypeFor[*corev1.PersistentVolumeClaim](),
	} {
		t.Run(failed.Elem().Name(), func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.suspend()
			f.loseCapabilityResponse()
			f.resume()
			f.reconcile()
			f.reader = codexStopTestReader{Reader: k8s, fail: func(obj client.Object) error {
				if reflect.TypeOf(obj) == failed {
					return errors.New("test read timed out")
				}
				return nil
			}}
			f.reconcile()
			s := f.retained()
			blocked, ready := condition(&s.Status, ConditionRemovalBlocked), condition(&s.Status, ConditionPodReady)
			if s.Status.Phase != v1alpha1.PhaseRunning || ready == nil || ready.Status != metav1.ConditionTrue ||
				blocked == nil || blocked.Reason != codexStopReadUnavailable || strings.Contains(blocked.Message, "recorded") {
				t.Fatalf("transient read changed service readiness or misreported binding: %+v", s.Status)
			}
			f.suspend()
			f.reconcile()
			if s := f.retained(); len(f.commands) != 1 || s.Status.CodexRemoteStop != nil || s.Status.Rescue != nil {
				t.Fatalf("an unreadable target admitted a stop: %+v %q", s.Status, f.commands)
			}
			f.reader = k8s
			f.reconcile()
			f.committed(session(t, f.s.Name).Generation)
		})
	}
}
