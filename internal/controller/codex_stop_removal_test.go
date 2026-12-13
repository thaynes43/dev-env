package controller

import (
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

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
	f.reconcile()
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

func TestCodexStopPodGoneWithoutProofRequiresRecovery(t *testing.T) {
	for _, tc := range []string{"uncommitted", "different UID", "different rescue"} {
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
			if tc == "different UID" {
				replacement := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: f.s.Name, Namespace: f.s.Namespace}, Spec: f.pod.Spec}
				if err := k8s.Create(t.Context(), replacement); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = k8s.Delete(t.Context(), replacement, client.GracePeriodSeconds(0)) })
			}
			if tc == "different rescue" {
				s := session(t, f.s.Name)
				s.Status.Rescue.Stamp = "an unrelated rescue"
				if err := k8s.Status().Update(t.Context(), s); err != nil {
					t.Fatal(err)
				}
			}
			f.resume()
			writes := f.writer.writesTo()
			f.reconcile()
			f.reconcile()
			s := session(t, f.s.Name)
			got := s.Status.CodexRemoteStop
			blocked := condition(&s.Status, ConditionRemovalBlocked)
			if got.Phase != v1alpha1.CodexRemoteStopRecoveryRequired || got.OperationID != op.OperationID ||
				got.Receipt != nil || got.Rescue != nil || blocked == nil || blocked.Reason != codexStopRecoveryRequired ||
				!slices.Equal(writes, f.writer.writesTo()) || waitClaim(t, f.s.Name).UID != f.home.UID || len(f.bound) != 1 {
				t.Fatalf("unsafe absence must hold exact operation and HOME: status=%+v writes=%v", s.Status, f.writer.writesTo())
			}
		})
	}
}
