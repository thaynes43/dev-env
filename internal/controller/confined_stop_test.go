package controller

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/templates"
)

type confinedStopRescuer func(context.Context, *corev1.Pod) (protocol.RescueReport, error)

func (f confinedStopRescuer) Rescue(ctx context.Context, pod *corev1.Pod) (protocol.RescueReport, error) {
	return f(ctx, pod)
}

func TestConfinedDeadlineStopsExecutorIndependentlyOfHeartbeat(t *testing.T) {
	for _, scenario := range []struct {
		name, reason string
		ended, stuck bool
	}{
		{name: "no heartbeat"},
		{name: "claims ended", ended: true},
		{name: "rescue exec failed", reason: "ConfinedRescueUnavailable"},
		{name: "rescue never answers", reason: "ConfinedRescueTimedOut", stuck: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			s := taskSession()
			bindConfinedPodFixture(s, "00000000-0000-4000-8000-000000000011")
			s.UID, s.Generation = "confined-task", 1
			s.Spec.Profile, s.Spec.Parent = "duet", v1alpha1.DuetServiceAccount
			s.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC))
			s.Finalizers = []string{Finalizer}
			if scenario.ended {
				s.Status.Agent = &v1alpha1.AgentStatus{Status: protocol.AgentExited}
			}
			owner := *metav1.NewControllerRef(s, v1alpha1.GroupVersion.WithKind("AgentSession"))
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: s.Name, Namespace: s.Namespace, UID: "fixture-pod", OwnerReferences: []metav1.OwnerReference{owner}},
				Spec:       corev1.PodSpec{NodeName: "fixture-node", ServiceAccountName: ServiceAccountName},
				Status:     corev1.PodStatus{Phase: corev1.PodRunning},
			}
			volume := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: HomeClaimName(s.Name), Namespace: s.Namespace, UID: "fixture-home",
				OwnerReferences: []metav1.OwnerReference{owner}, Finalizers: []string{Finalizer}}}
			c := privateHistoryClient(s, pod, volume)
			hung, started := make(chan struct{}), make(chan struct{})
			defer close(hung)
			var calls atomic.Int32
			stopAt := s.ConfinedDeadline().Add(confinedDeadlineGrace)
			now := stopAt.Add(-time.Second)
			r := &Reconciler{Client: c, APIReader: c, Templates: templatesKey, PrivateHistoryRetention: true,
				Now: func() time.Time { return now },
				Rescuer: confinedStopRescuer(func(context.Context, *corev1.Pod) (protocol.RescueReport, error) {
					calls.Add(1)
					if scenario.stuck {
						close(started)
						<-hung // A hung transport never sends a reply.
					}
					if scenario.reason != "" {
						return protocol.RescueReport{}, errors.New("fixture rescue exec failed")
					}
					return cleanRescue(s.Name, "20261229-1700"), nil
				}),
			}
			if scenario.stuck {
				r.confinedRescueWait = 20 * time.Millisecond
			}
			key := client.ObjectKeyFromObject(s)
			reconcile := func() ctrl.Result {
				t.Helper()
				result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key})
				if err != nil {
					t.Fatal(err)
				}
				return result
			}
			if got := reconcile().RequeueAfter; got != time.Second {
				t.Fatalf("deadline without a later heartbeat: requeue=%s", got)
			}
			if calls.Load() != 0 {
				t.Fatal("rescue started before the deadline grace ended")
			}
			now = stopAt
			reconcile()
			reconcile()
			reconcile()
			if scenario.stuck {
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("the timed-out rescue never entered the fixture transport")
				}
			}
			var stopped v1alpha1.AgentSession
			if err := c.Get(t.Context(), key, &stopped); err != nil {
				t.Fatal(err)
			}
			rec := stopped.Status.Rescue
			if stopped.Spec.OperatingMode != v1alpha1.OperatingModeSuspended || stopped.Status.Phase != v1alpha1.PhaseSuspended ||
				stopped.Annotations[v1alpha1.AnnotationSuspendedBy] != "confined-deadline" || stopped.Status.PrivateHistory != nil ||
				rec == nil || rec.PodUID != string(pod.UID) || calls.Load() != 1 {
				t.Fatalf("confined stop: mode=%q phase=%q rescue=%+v calls=%d", stopped.Spec.OperatingMode, stopped.Status.Phase, rec, calls.Load())
			}
			if scenario.reason != "" {
				failed := meta.FindStatusCondition(stopped.Status.Conditions, ConditionRescueFailed)
				if rec.Result != v1alpha1.RescueFailed || failed == nil || failed.Status != metav1.ConditionTrue || failed.Reason != scenario.reason {
					t.Fatalf("rescue failure was lost: %+v %+v", rec, failed)
				}
			} else if rec.Result != v1alpha1.RescueCleanAndPushed {
				t.Fatalf("completed rescue: %+v", rec)
			}
			if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
				t.Fatalf("executor still exists: %v", err)
			}
			var kept corev1.PersistentVolumeClaim
			if err := c.Get(t.Context(), client.ObjectKeyFromObject(volume), &kept); err != nil || kept.UID != volume.UID || !kept.DeletionTimestamp.IsZero() {
				t.Fatalf("HOME was replaced or lost: %v", err)
			}
		})
	}
}

func TestConfinedPodUsesOnlyRemainingDurationAfterResume(t *testing.T) {
	s := taskSession()
	bindConfinedPodFixture(s, "00000000-0000-4000-8000-000000000012")
	s.UID, s.Generation = "confined-task", 2
	s.Spec.Profile, s.Spec.Parent = "duet", v1alpha1.DuetServiceAccount
	s.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 29, 17, 0, 0, 0, time.UTC))
	s.Finalizers = []string{Finalizer}
	now := s.ConfinedDeadline().Add(-12 * time.Minute)
	s.Annotations[v1alpha1.AnnotationResumedAt] = now.Format(time.RFC3339)
	doc := strings.Replace(exampleDoc, "profiles:\n", "profiles:\n  duet:\n    kubernetesAccess: none\n", 1)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: templatesKey.Name, Namespace: templatesKey.Namespace}, Data: map[string]string{templates.Key: doc}}
	c := privateHistoryClient(s, cm)
	r := &Reconciler{Client: c, APIReader: c, Templates: templatesKey, Now: func() time.Time { return now }, PrivateHistoryRetention: true}
	key := client.ObjectKeyFromObject(s)
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var pod corev1.Pod
	if err := c.Get(t.Context(), key, &pod); err != nil {
		t.Fatal(err)
	}
	env := envOf(pod.Spec.Containers[0], protocol.SessionEnv)
	session, err := protocol.ParseSession([]byte(env.Value))
	if err != nil || session.TimeoutDuration() != 12*time.Minute {
		t.Fatalf("replacement executor timeout=%s, error=%v", session.TimeoutDuration(), err)
	}
	if got := pod.Spec.ActiveDeadlineSeconds; got == nil || *got != int64((12*time.Minute+confinedDeadlineGrace+confinedRescueLimit)/time.Second) {
		t.Fatalf("the admitted pod lacks its kubelet deadline: %v", got)
	}
}
