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
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func (f *codexStopFixture) commitStop() *v1alpha1.CodexRemoteStopStatus {
	f.t.Helper()
	f.suspend()
	f.reconcile()
	return f.committed(session(f.t, f.s.Name).Generation)
}

func (f *codexStopFixture) terminating() *v1alpha1.AgentSession {
	f.t.Helper()
	pod := waitPod(f.t, f.s.Name)
	home := waitClaim(f.t, f.s.Name)
	s := session(f.t, f.s.Name)
	if pod.UID != f.pod.UID || pod.DeletionTimestamp.IsZero() || home.UID != f.home.UID ||
		!home.DeletionTimestamp.IsZero() || s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRemovalCommitted {
		f.t.Fatalf("the original pod must be terminating and its HOME retained: pod=%s/%v home=%s/%v operation=%+v",
			pod.UID, pod.DeletionTimestamp, home.UID, home.DeletionTimestamp, s.Status.CodexRemoteStop)
	}
	return s
}

func (f *codexStopFixture) finishPodInEnvtest() {
	f.t.Helper()
	// No kubelet runs in envtest. Simulate its completion of the deletion or
	// externally driven disappearance, outside the recorded controller client.
	if err := k8s.Delete(f.t.Context(), f.pod, client.GracePeriodSeconds(0), client.Preconditions{UID: &f.pod.UID}); client.IgnoreNotFound(err) != nil {
		f.t.Fatal(err)
	}
	f.noPod()
}

func (f *codexStopFixture) noPod() {
	f.t.Helper()
	var pod corev1.Pod
	if err := k8s.Get(f.t.Context(), client.ObjectKeyFromObject(f.pod), &pod); !apierrors.IsNotFound(err) {
		f.t.Fatalf("expected uncached pod absence, got pod UID %q and error %v", pod.UID, err)
	}
}

func (f *codexStopFixture) writes(verb string) int {
	f.t.Helper()
	n := 0
	for _, entry := range f.writer.writesTo() {
		if strings.HasPrefix(entry, verb) {
			n++
		}
	}
	return n
}

func TestCodexStopRestartAfterRemovalCommitFinishesExactPod(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	decision := f.commitStop()
	f.resume()
	f.writer.deletePod = func(pod *corev1.Pod, opts *client.DeleteOptions) {
		live := waitPod(t, f.s.Name)
		if pod.UID != f.pod.UID || opts.Preconditions == nil || opts.Preconditions.UID == nil ||
			*opts.Preconditions.UID != live.UID || opts.Preconditions.ResourceVersion == nil ||
			*opts.Preconditions.ResourceVersion != live.ResourceVersion || opts.GracePeriodSeconds != nil {
			t.Fatalf("delete did not target the fresh original pod with ordinary grace: pod=%s options=%+v", pod.UID, opts)
		}
	}
	f.reconcile()
	got := f.terminating()
	if got.Generation <= decision.Rescue.Generation || got.Status.Rescue.Generation != decision.Rescue.Generation ||
		got.Status.CodexRemoteStop.OperationID != decision.OperationID || len(f.bound) != 1 ||
		!f.writer.before("record rescue of "+string(f.pod.UID), "delete *v1.Pod "+f.s.Name) {
		t.Fatalf("same committed decision must finish across resume: status=%+v, writes=%v", got.Status, f.writer.orderLog())
	}
}

func TestCodexStopRestartWhilePodTerminatesKeepsHomeAndWaits(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.commitStop()
	f.reconcile()
	f.terminating()
	f.resume()
	f.reconcile()
	f.reconcile()
	got := f.terminating()
	if f.writes("delete *v1.Pod ") != 1 || f.writes("create *v1.Pod ") != 1 ||
		got.Status.Phase != v1alpha1.PhasePending || condition(&got.Status, ConditionPodReady).Status != metav1.ConditionFalse {
		t.Fatalf("termination was mistaken for absence: status=%+v writes=%v", got.Status, f.writer.writesTo())
	}
}

func TestCodexStopPodDeleteFailuresStayBlocked(t *testing.T) {
	for _, tc := range []struct {
		name, prefix string
		phase        v1alpha1.SessionPhase
	}{
		{"committed", "Could not remove the recorded pod after rescue", v1alpha1.PhasePending},
		{"ended", "Could not remove the confirmed ended pod", v1alpha1.PhaseSuspended},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			if tc.name == "committed" {
				f.commitStop()
				f.resume()
			} else {
				f.refuseStop()
				f.endStopPod()
				f.readyNode()
				f.stopNodeLease(nil)
				f.reconcile() // Save the strict evidence before trying Delete.
			}
			before := session(t, f.s.Name)
			const detail = "admission refused pod deletion"
			f.writer.podDeleteErr = apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, f.s.Name,
				errors.New(detail+": "+strings.Repeat("x", maxMessage)))
			for attempt := 1; attempt <= 2; attempt++ {
				if result := f.reconcile(); result != codexStopRetry {
					t.Fatalf("blocked delete retry = %+v, want %+v", result, codexStopRetry)
				}
				s := session(t, f.s.Name)
				expectCodexStopBlocked(t, s, tc.phase, codexStopDeleteFailed, tc.prefix)
				if msg := condition(&s.Status, ConditionRemovalBlocked).Message; !strings.Contains(msg, detail) || len(msg) != maxMessage || !strings.HasSuffix(msg, "...") {
					t.Fatalf("unexpected delete detail %q", msg)
				}
				pod, home := waitPod(t, f.s.Name), waitClaim(t, f.s.Name)
				if codexStopRecordsChanged(before, s) || !apiequality.Semantic.DeepEqual(before.Status.Rescue, s.Status.Rescue) ||
					pod.UID != f.pod.UID || !pod.DeletionTimestamp.IsZero() || home.UID != f.home.UID || !home.DeletionTimestamp.IsZero() ||
					f.writes("delete *v1.Pod ") != attempt || f.writes("create *v1.Pod ") != 1 || len(f.bound) != 1 {
					t.Fatalf("failed Delete advanced recovery: status=%+v writes=%v", s.Status, f.writer.writesTo())
				}
			}
			if tc.name == "committed" {
				f.finishPodInEnvtest()
				f.reconcile()
				s := session(t, f.s.Name)
				if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete ||
					condition(&s.Status, ConditionRemovalBlocked) != nil || s.Status.PendingReason != "" {
					t.Fatalf("Complete retained the failed Delete diagnostic: %+v", s.Status)
				}
			}
		})
	}
}

func TestCodexStopCompleteClearsRecoveryDiagnostics(t *testing.T) {
	for _, reason := range []string{
		codexStopHoldCreateFailed, codexStopDeleteFailed, codexStopHoldEnded,
		codexStopHoldProbeFailed, codexStopHoldImagePull, codexStopHoldImageRepair, codexStopAckRefused,
	} {
		t.Run(reason, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.commitStop()
			f.finishPodInEnvtest()
			s := session(t, f.s.Name)
			setCodexStopBlocked(s, reason, "Waiting for the recorded recovery.")
			if err := k8s.Status().Update(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			f.reconcile()
			s = session(t, f.s.Name)
			if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete ||
				condition(&s.Status, ConditionRemovalBlocked) != nil || s.Status.PendingReason != "" {
				t.Fatalf("Complete retained %s: %+v", reason, s.Status)
			}
		})
	}
}

func TestCodexStopCommittedRemovalRejectsChangedLiveTarget(t *testing.T) {
	for _, change := range []string{"ownership", "original HOME", "HOME mount", "role", "naming", "agent container", "image", "node UID"} {
		t.Run(change, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			decision := f.commitStop()
			f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
				switch o := obj.(type) {
				case *corev1.Pod:
					switch change {
					case "ownership":
						o.OwnerReferences = nil
					case "HOME mount":
						o.Spec.Containers[0].VolumeMounts = nil
					case "role":
						o.Labels[v1alpha1.LabelHold] = "true"
					case "naming":
						envOf(o.Spec.Containers[0], protocol.CodexRemoteStopEnv).Value = "other-session"
					case "agent container":
						o.Spec.Containers[0].Name = "other-container"
					case "image":
						o.Status.ContainerStatuses[0].ImageID = "sha256:" + strings.Repeat("e", 64)
					}
				case *corev1.PersistentVolumeClaim:
					if change == "original HOME" {
						o.UID = "other-home"
					}
				case *corev1.Node:
					if change == "node UID" {
						o.UID = "other-node"
					}
				}
			}}
			f.resume()
			f.reconcile()
			s := f.retained()
			if s.Status.CodexRemoteStop.OperationID != decision.OperationID ||
				s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRemovalCommitted ||
				condition(&s.Status, ConditionRemovalBlocked).Reason != codexStopConflictReason {
				t.Fatalf("changed target was not retained: %+v", s.Status)
			}
		})
	}
}

func TestCodexStopRestartBeforeCompleteAcknowledgementStartsNothing(t *testing.T) {
	for _, kind := range []string{"conflict", "pruned", "lost response"} {
		t.Run(kind, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.commitStop()
			f.reconcile()
			f.finishPodInEnvtest()
			f.resume()
			f.writer.updateStatus = func(s *v1alpha1.AgentSession, write func() error) error {
				if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete {
					return write()
				}
				switch kind {
				case "conflict":
					return apierrors.NewConflict(schema.GroupResource{Group: v1alpha1.GroupVersion.Group, Resource: "agentsessions"}, s.Name, errors.New("new resource version"))
				case "lost response":
					if err := write(); err != nil {
						return err
					}
					return errLostCodexStopAck
				default:
					// Model a successful response with the old status in storage.
					return nil
				}
			}
			_, err := f.reconcileError()
			if (kind == "lost response" && !errors.Is(err, errLostCodexStopAck)) || (kind != "lost response" && err != nil) {
				t.Fatalf("unexpected completion result %v", err)
			}
			f.noPod()
			got := session(t, f.s.Name)
			if kind == "pruned" {
				if c := condition(&got.Status, ConditionRemovalBlocked); c == nil || c.Reason != codexStopRecordUnpersisted {
					t.Fatalf("uncached read did not detect unconfirmed Complete: %+v", c)
				}
			}
			f.writer.updateStatus = nil
			if kind != "lost response" {
				if got.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRemovalCommitted {
					t.Fatalf("unacknowledged write advanced to %s", got.Status.CodexRemoteStop.Phase)
				}
				f.reconcile()
				f.noPod()
			}
			f.reconcile()
			f.reconcile()
			if pod := waitPod(t, f.s.Name); pod.UID == f.pod.UID || f.writes("create *v1.Pod ") != 2 {
				t.Fatalf("did not make exactly one replacement after Complete: %v", f.writer.writesTo())
			}
		})
	}
}

func TestCodexStopRestartAfterCompleteUsesOriginalHomeOnly(t *testing.T) {
	for _, action := range []string{"keep", "missing", "replacement"} {
		t.Run(action, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			f.commitStop()
			f.reconcile()
			f.finishPodInEnvtest()
			f.reconcile()
			f.noPod()
			got := session(t, f.s.Name)
			if got.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete || got.Status.SuspendedAt == nil {
				t.Fatalf("complete suspended session lost its normal retention clock: %+v", got.Status)
			}
			// Simulate a lost/replaced claim in the uncached read. A matching
			// cached claim must confer no permission to create.
			f.reader = codexStopTestReader{Reader: k8s, fail: func(obj client.Object) error {
				if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && action == "missing" {
					return apierrors.NewNotFound(schema.GroupResource{Resource: "persistentvolumeclaims"}, f.home.Name)
				}
				return nil
			}, get: func(obj client.Object) {
				if claim, ok := obj.(*corev1.PersistentVolumeClaim); ok && action == "replacement" {
					claim.UID = "replacement-home"
				}
			}}
			f.resume()
			f.reconcile()
			f.reconcile()
			if action == "keep" {
				if pod := waitPod(t, f.s.Name); pod.UID == f.pod.UID || pod.Annotations[codexStopHomeUIDAnnotation] != string(f.home.UID) {
					t.Fatalf("replacement must bind the original HOME: %+v", pod.Annotations)
				}
			} else {
				f.noPod()
				if f.writes("create *v1.PersistentVolumeClaim ") != 1 || f.writes("create *v1.Pod ") != 1 {
					t.Fatalf("changed original HOME permitted creation: %v", f.writer.writesTo())
				}
			}
		})
	}
}

func TestCodexStopPodGoneWithCompletedRescueCompletes(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	committed := f.commitStop()
	f.finishPodInEnvtest()
	f.resume()
	f.writer.updateStatus = func(next *v1alpha1.AgentSession, write func() error) error {
		if next.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete || next.Status.Rescue.Superseded {
			t.Fatalf("ordinary lifecycle ran during the Complete write reconcile: %+v", next.Status)
		}
		return write()
	}
	f.reconcile()
	f.writer.updateStatus = nil
	f.noPod()
	s := session(t, f.s.Name)
	got := s.Status.CodexRemoteStop
	if got.Phase != v1alpha1.CodexRemoteStopComplete || got.OperationID != committed.OperationID ||
		*got.Receipt != *committed.Receipt || *got.Rescue != *committed.Rescue ||
		f.writes("delete *v1.Pod ") != 0 {
		t.Fatalf("absence should complete the existing decision: operation=%+v, writes=%v", got, f.writer.writesTo())
	}
	f.reconcile()
	f.reconcile()
	if pod := waitPod(t, f.s.Name); pod.UID == f.pod.UID || pod.Annotations[codexStopHomeUIDAnnotation] != string(f.home.UID) ||
		f.writes("create *v1.Pod ") != 2 || f.writes("create *v1.PersistentVolumeClaim ") != 1 {
		t.Fatalf("resume after Complete did not create exactly one replacement on HOME: %v", f.writer.writesTo())
	}
}

func TestCodexStopCompleteRetainsUnexpectedOriginalPod(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.commitStop()
	// Model an inconsistent persisted Complete with the original UID
	// still present. Normal Complete only runs after confirming absence.
	s := session(t, f.s.Name)
	s.Status.CodexRemoteStop.Phase = v1alpha1.CodexRemoteStopComplete
	if err := k8s.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	f.resume()
	f.reconcile()
	s = f.retained()
	if c := condition(&s.Status, ConditionRemovalBlocked); c == nil || c.Reason != codexStopConflictReason ||
		s.Status.Rescue.Superseded || len(f.bound) != 1 {
		t.Fatalf("Complete allowed a committed original to return to service: %+v", s.Status)
	}
}

func TestCodexStopCompletionRefusesOtherHome(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	op := f.commitStop()
	f.finishPodInEnvtest()
	f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
		if claim, ok := obj.(*corev1.PersistentVolumeClaim); ok {
			claim.UID = "same-name-other-home"
		}
	}}
	f.reconcile()
	f.noPod()
	s := session(t, f.s.Name)
	if s.Status.CodexRemoteStop.OperationID != op.OperationID ||
		s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopRemovalCommitted {
		t.Fatalf("absence allowed completion on a different HOME: %+v", s.Status.CodexRemoteStop)
	}
}

func TestCodexStopPodGoneWithoutProofRequiresRecovery(t *testing.T) {
	for _, tc := range []string{"uncommitted", "different rescue", "different receipt"} {
		t.Run(tc, func(t *testing.T) {
			f := newCodexStopFixture(t, true, nil)
			var op *v1alpha1.CodexRemoteStopStatus
			if tc == "uncommitted" {
				f.reply = func(*protocol.CodexStopBinding) (protocol.RescueReport, error) {
					return protocol.RescueReport{}, errors.New("stop did not finish")
				}
				f.suspend()
				f.reconcile()
				op = f.pending()
			} else {
				op = f.commitStop()
			}
			f.finishPodInEnvtest()
			if tc == "different rescue" {
				s := session(t, f.s.Name)
				s.Status.Rescue.Stamp = "an unrelated rescue"
				if err := k8s.Status().Update(t.Context(), s); err != nil {
					t.Fatal(err)
				}
			}
			if tc == "different receipt" {
				f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
					if s, ok := obj.(*v1alpha1.AgentSession); ok && s.Status.CodexRemoteStop.Receipt != nil {
						s.Status.CodexRemoteStop.Receipt.OperationID = "a7db657a-1655-474c-807e-f010db9e814e"
					}
				}}
			}
			f.resume()
			writes := f.writer.writesTo()
			f.reconcile()
			f.reconcile()
			s := session(t, f.s.Name)
			got := s.Status.CodexRemoteStop
			blocked := condition(&s.Status, ConditionRemovalBlocked)
			if tc == "different receipt" {
				if !apiequality.Semantic.DeepEqual(op, got) || blocked == nil || blocked.Reason != codexStopConflictReason ||
					!slices.Equal(writes, f.writer.writesTo()) {
					t.Fatalf("an invalid receipt read must block without replacing the committed record: %+v", s.Status)
				}
				return
			}
			if got.Phase != v1alpha1.CodexRemoteStopRecoveryRequired || got.OperationID != op.OperationID ||
				got.Receipt != nil || got.Rescue != nil || blocked == nil || blocked.Reason != codexStopRecoveryRequired ||
				!slices.Equal(writes, f.writer.writesTo()) || waitClaim(t, f.s.Name).UID != f.home.UID || len(f.bound) != 1 {
				t.Fatalf("unsafe absence must hold exact operation and HOME: status=%+v writes=%v", s.Status, f.writer.writesTo())
			}
		})
	}
}

func TestCodexStopCommittedRemovalWaitsForForeignSameNamePod(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	op := f.commitStop()
	f.finishPodInEnvtest()
	foreign := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: f.s.Name, Namespace: f.s.Namespace}, Spec: f.pod.Spec}
	if err := k8s.Create(t.Context(), foreign); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k8s.Delete(t.Context(), foreign, client.GracePeriodSeconds(0)) })
	f.resume()
	writes := f.writer.writesTo()
	f.reconcile()
	s := session(t, f.s.Name)
	expectCodexStopBlocked(t, s, v1alpha1.PhasePending, codexStopConflictReason,
		"A different pod holds the name of the recorded pod. HOME is retained while recovery waits.")
	if !apiequality.Semantic.DeepEqual(op, s.Status.CodexRemoteStop) || !slices.Equal(writes, f.writer.writesTo()) || len(f.bound) != 1 {
		t.Fatalf("foreign pod changed the committed decision: %+v", s.Status)
	}
	if err := k8s.Delete(t.Context(), foreign, client.GracePeriodSeconds(0)); err != nil {
		t.Fatal(err)
	}
	f.noPod()
	f.reconcile()
	if s := session(t, f.s.Name); s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete ||
		condition(&s.Status, ConditionRemovalBlocked) != nil {
		t.Fatalf("committed removal failed to complete after the name cleared: %+v", s.Status)
	}
}

func TestCodexStopUnadmittedHoldNeedsRemovalDecision(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.bindUnadmittedRecoveryHold()
	v, err := f.reconciler().readCodexStopLifecycle(t.Context(), session(t, f.s.Name))
	if err != nil {
		t.Fatal(err)
	}
	if v == nil || !v.matchesRecoveryHold() || v.pod.Status.Phase != corev1.PodRunning || !v.pod.DeletionTimestamp.IsZero() ||
		!codexStopHoldUnadmitted(v.s.Status.CodexRemoteStop) || v.s.Status.CodexRemoteStop.RecoveryHoldRemovalPending ||
		v.s.Status.CodexRemoteStop.RecoveryHoldTerminated != nil || v.ended != nil {
		t.Fatal("fixture must be a live, exact unadmitted hold without deletion or termination evidence")
	}
	if err := podRemovalAllowed(v.s, v.pod, v); !errors.Is(err, errCodexStopActive) {
		t.Errorf("podRemovalAllowed = %v, want %v", err, errCodexStopActive)
	}
	f.writer.podDeleteErr = errors.New("unexpected pod Delete")
	before := f.writes("delete *v1.Pod ")
	if err := deletePod(t.Context(), f.writer, v.s, v.pod, v); !errors.Is(err, errCodexStopActive) {
		t.Errorf("deletePod = %v, want %v", err, errCodexStopActive)
	}
	if after := f.writes("delete *v1.Pod "); after != before {
		t.Errorf("deletePod sent %d Delete requests", after-before)
	}
}

func TestCodexStopActiveRecoveryFencesEveryOrdinaryBoundary(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	stale := session(t, f.s.Name)
	f.refuseStop()
	// Give generic archive valid evidence of an old rescue. The active remote
	// stop still owns this lifecycle and cannot use that old rescue.
	s := session(t, f.s.Name)
	s.Status.Rescue = &v1alpha1.RescueStatus{
		PodUID: string(f.pod.UID), Stamp: "previous-rescue", Generation: s.Generation, Result: v1alpha1.RescueCleanAndPushed,
	}
	if err := k8s.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	r := f.reconciler()
	if err := podRemovalAllowed(s, f.pod); !errors.Is(err, errCodexStopActive) {
		t.Fatalf("ordinary pod guard accepted an active stop: %v", err)
	}
	f.finishPodInEnvtest()
	f.reconcile()
	s = session(t, f.s.Name)
	before := f.writer.orderLog()
	tmpl, err := r.loadTemplates(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	obs := observation{pod: owned[*corev1.Pod]{missing: true}, claim: owned[*corev1.PersistentVolumeClaim]{obj: f.home}, templates: tmpl, now: f.now}
	r.APIReader = codexStopTestReader{Reader: f.reader, fail: func(client.Object) error {
		t.Fatal("ensure performed I/O before refusing a known active operation")
		return nil
	}}
	if err := r.ensure(t.Context(), s, tmpl, &obs); err != nil || !errors.Is(obs.removalBlocked, errCodexStopActive) {
		t.Fatalf("direct ensure bypassed active recovery: err=%v blocked=%v", err, obs.removalBlocked)
	}
	r.APIReader = f.reader
	if _, err := r.originalHome(t.Context(), stale); !errors.Is(err, errCodexStopActive) {
		t.Fatalf("stale construction snapshot bypassed the live recovery record: %v", err)
	}
	obs.removalBlocked = errNeedsRescue
	if err := r.startHoldPod(t.Context(), s, &obs); err != nil || !errors.Is(obs.removalBlocked, errCodexStopActive) {
		t.Fatalf("ordinary hold creation bypassed active recovery: err=%v blocked=%v", err, obs.removalBlocked)
	}
	if _, _, err := r.archive(t.Context(), stale, &obs, true); err != nil || !errors.Is(obs.removalBlocked, errCodexStopActive) {
		t.Fatalf("archive bypassed the uncached active record: err=%v blocked=%v", err, obs.removalBlocked)
	}
	if recorded, err := r.recordArchive(t.Context(), s, f.now); err != nil || recorded {
		t.Fatalf("archive record bypassed active recovery: recorded=%v err=%v", recorded, err)
	}
	if err := volumeRemovalAllowed(s, false, true); !errors.Is(err, errCodexStopActive) {
		t.Fatalf("HOME guard bypassed active recovery: %v", err)
	}
	if released, err := r.releaseIfEmpty(t.Context(), s); released || !errors.Is(err, errCodexStopActive) {
		t.Fatalf("empty release bypassed active recovery: released=%v err=%v", released, err)
	}
	if err := releaseSession(t.Context(), f.writer, s); !errors.Is(err, errCodexStopActive) {
		t.Fatalf("finalizer guard bypassed active recovery: %v", err)
	}
	if !slices.Equal(before, f.writer.orderLog()) || !controllerutil.ContainsFinalizer(session(t, s.Name), Finalizer) {
		t.Fatalf("ordinary path mutated an active Session or its HOME: %v", f.writer.orderLog())
	}
	f.noPod()
}

func TestCodexStopCompleteArchiveRefusesSameNameOtherHome(t *testing.T) {
	f := newCodexStopFixture(t, true, nil)
	f.commitStop()
	f.reconcile()
	f.finishPodInEnvtest()
	f.reconcile()
	s := session(t, f.s.Name)
	if s.Status.CodexRemoteStop.Phase != v1alpha1.CodexRemoteStopComplete {
		t.Fatal("fixture did not complete the stop")
	}
	s.Status.SuspendedAt = &metav1.Time{Time: f.now.Add(-8 * 24 * time.Hour)}
	if err := k8s.Status().Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	f.reader = codexStopTestReader{Reader: k8s, get: func(obj client.Object) {
		if claim, ok := obj.(*corev1.PersistentVolumeClaim); ok {
			claim.UID = "other-home-uid"
		}
	}}
	f.reconcile()
	if f.writes("delete *v1.PersistentVolumeClaim ") != 0 || session(t, f.s.Name).Status.ArchivedAt != nil ||
		waitClaim(t, f.s.Name).UID != f.home.UID {
		t.Fatalf("archive used a replacement HOME: %v", f.writer.writesTo())
	}
}
