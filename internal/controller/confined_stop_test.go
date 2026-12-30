package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
		{name: "rescue exec failed", reason: confinedHoldEnded},
		{name: "rescue never answers", reason: confinedHoldEnded, stuck: true},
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
			doc := strings.Replace(exampleDoc, "profiles:\n", "profiles:\n  duet:\n    kubernetesAccess: none\n", 1)
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: templatesKey.Name, Namespace: templatesKey.Namespace}, Data: map[string]string{templates.Key: doc}}
			c := privateHistoryClient(s, pod, volume, cm)
			hung, started := make(chan struct{}), make(chan struct{})
			defer close(hung)
			var calls atomic.Int32
			stopAt := s.ConfinedDeadline().Add(confinedDeadlineGrace)
			now := stopAt.Add(-time.Second)
			r := &Reconciler{Client: c, APIReader: c, Templates: templatesKey, PrivateHistoryRetention: true,
				Now: func() time.Time { return now },
				Rescuer: confinedStopRescuer(func(_ context.Context, target *corev1.Pod) (protocol.RescueReport, error) {
					calls.Add(1)
					if !isHoldPod(target) || target.UID == pod.UID {
						t.Error("rescue ran in the confined executor")
					}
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
			if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) || calls.Load() != 0 {
				t.Fatalf("executor and rescue overlapped: pod read=%v, calls=%d", err, calls.Load())
			}
			reconcile()
			var hold corev1.Pod
			if err := c.Get(t.Context(), key, &hold); err != nil || !isHoldPod(&hold) {
				t.Fatalf("no hold pod for the first confined rescue: %v", err)
			}
			hold.UID, hold.Spec.NodeName = "fixture-hold", "fixture-node"
			if err := c.Update(t.Context(), &hold); err != nil {
				t.Fatal(err)
			}
			hold.Status.Phase = corev1.PodRunning
			if err := c.Status().Update(t.Context(), &hold); err != nil {
				t.Fatal(err)
			}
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
				rec == nil || rec.PodUID != string(hold.UID) || calls.Load() != 1 {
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

func TestConfinedPendingHoldPollsThenConsumesOneTransientAttempt(t *testing.T) {
	root, _ := confinedTreeFixture(t)
	root.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	tmpl := exampleTemplates(t)
	profile := tmpl.Profiles["dev"]
	profile.KubernetesAccess, profile.Mounts = templates.KubernetesAccessNone, nil
	tmpl.Profiles["duet"] = profile
	hold, err := buildHoldPod(root, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	hold.UID = "pending-hold"
	hold.CreationTimestamp = metav1.NewTime(root.CreationTimestamp.Add(time.Minute))
	hold.Status.Phase = corev1.PodPending
	c := privateHistoryClient(root, hold)
	now := hold.CreationTimestamp.Add(confinedHoldDeadline - time.Second)
	r := &Reconciler{Client: c, APIReader: c, Now: func() time.Time { return now },
		Rescuer: confinedStopRescuer(func(context.Context, *corev1.Pod) (protocol.RescueReport, error) {
			t.Error("tried to rescue in a Pending hold pod")
			return protocol.RescueReport{}, errors.New("fixture Pending pod")
		})}
	key := client.ObjectKeyFromObject(root)
	var current v1alpha1.AgentSession
	if err := c.Get(t.Context(), key, &current); err != nil {
		t.Fatal(err)
	}
	obs := observation{now: now, templates: tmpl, pod: owned[*corev1.Pod]{obj: hold}}
	res, _, err := r.removePod(t.Context(), &current, &obs)
	if err != nil || res.RequeueAfter < 5*time.Second || res.RequeueAfter > 10*time.Second || current.Status.Rescue != nil {
		t.Fatalf("Pending hold should poll before its deadline: %+v, %+v, %v", res, current.Status.Rescue, err)
	}
	if err := c.Get(t.Context(), key, &corev1.Pod{}); err != nil {
		t.Fatalf("Pending pod was removed too early: %v", err)
	}
	now = now.Add(time.Second)
	if _, _, err := r.removePod(t.Context(), &current, &obs); err != nil {
		t.Fatal(err)
	}
	rec := current.Status.Rescue
	condition := meta.FindStatusCondition(current.Status.Conditions, ConditionRescueFailed)
	if rec == nil || rec.TransientFailures != 1 || rec.Result != v1alpha1.RescueFailed || rec.PodUID != string(hold.UID) ||
		condition == nil || condition.Reason != confinedHoldEnded {
		t.Fatalf("the expired hold did not record one transient failure: %+v, %+v", rec, condition)
	}
	if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("expired Pending hold still exists: %v", err)
	}
	if volumeRemovalAllowed(&current, false, true) == nil {
		t.Fatal("the failed rescue allowed HOME removal")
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

func confinedTreeFixture(t *testing.T) (*v1alpha1.AgentSession, *v1alpha1.AgentSession) {
	t.Helper()
	root, worker := taskSession(), taskSession()
	bindConfinedPodFixture(root, "00000000-0000-4000-8000-000000000081")
	bindConfinedPodFixture(worker, "00000000-0000-4000-8000-000000000082")
	root.UID, worker.UID = "fixture-root", "fixture-worker"
	root.Spec.Parent, worker.Spec.Parent = v1alpha1.DuetServiceAccount, root.Name
	root.Spec.Profile, worker.Spec.Profile = "duet", "duet"
	root.Spec.OperatingMode, worker.Spec.OperatingMode = v1alpha1.OperatingModeRunning, v1alpha1.OperatingModeRunning
	root.Annotations[v1alpha1.AnnotationDuetRun] = "current-run"
	worker.Annotations[v1alpha1.AnnotationDuetRun] = "prior-run"
	worker.Annotations[v1alpha1.AnnotationCapacityParentUID] = string(root.UID)
	root.CreationTimestamp = metav1.NewTime(time.Date(2026, 12, 29, 20, 0, 0, 0, time.UTC))
	worker.CreationTimestamp = root.CreationTimestamp
	return root, worker
}

func TestConfinedWorkerReconcileStopsAStaleCoordinatorRun(t *testing.T) {
	root, worker := confinedTreeFixture(t)
	c := privateHistoryClient(root, worker)
	r := &Reconciler{Client: c, APIReader: c, Templates: templatesKey, Now: func() time.Time {
		return root.CreationTimestamp.Add(time.Minute)
	}}
	key := client.ObjectKeyFromObject(worker)
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
		t.Fatal(err)
	}
	var current v1alpha1.AgentSession
	if err := c.Get(t.Context(), key, &current); err != nil {
		t.Fatal(err)
	}
	if current.Spec.OperatingMode != v1alpha1.OperatingModeSuspended ||
		current.Annotations[v1alpha1.AnnotationSuspendedBy] != "confined-coordinator-stop" {
		t.Fatalf("worker's reconcile did not honor the coordinator's new run: %+v", current.Spec)
	}
}

func TestConfinedCoordinatorStopPatchesWorkerDespiteInterleavedHeartbeat(t *testing.T) {
	root, worker := confinedTreeFixture(t)
	root.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	keys := client.ObjectKeyFromObject(worker)
	c := privateHistoryClient(root, worker)
	interleaved := &confinedHeartbeatPatchClient{Client: c}
	r := &Reconciler{Client: interleaved, APIReader: c, Now: func() time.Time {
		return root.CreationTimestamp.Add(time.Minute)
	}}
	condition := r.confinedWorkerStopStatus(t.Context(), root)
	var current v1alpha1.AgentSession
	if err := c.Get(t.Context(), keys, &current); err != nil {
		t.Fatal(err)
	}
	if condition == nil || condition.Reason == "WorkerStopRetry" || interleaved.writes != 1 ||
		current.Spec.OperatingMode != v1alpha1.OperatingModeSuspended || current.Status.Agent == nil {
		t.Fatalf("coordinator did not suspend the worker across a heartbeat: %+v, %+v", condition, current)
	}

	stale := current.DeepCopy()
	current.Annotations[v1alpha1.AnnotationDuetRun] = "new-run"
	current.Spec.OperatingMode = v1alpha1.OperatingModeRunning
	if err := c.Update(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
	if _, err := PatchConfinedSuspend(t.Context(), c, stale, "stale-stop"); err == nil {
		t.Fatal("a stale stop crossed into a later run")
	}
}

type confinedHeartbeatPatchClient struct {
	client.Client
	writes int
}

func (c *confinedHeartbeatPatchClient) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	var fresh v1alpha1.AgentSession
	if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &fresh); err != nil {
		return err
	}
	c.writes++
	fresh.Status.Agent = &v1alpha1.AgentStatus{Status: protocol.AgentBusy}
	if err := c.Status().Update(ctx, &fresh); err != nil {
		return err
	}
	return c.Client.Patch(ctx, obj, patch, opts...)
}

func TestConfinedFailedHoldIsRemovedAndManualRetryWorks(t *testing.T) {
	root, _ := confinedTreeFixture(t)
	root.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	root.Finalizers = []string{Finalizer}
	now := root.CreationTimestamp.Add(time.Minute)
	tmpl := exampleTemplates(t)
	profile := tmpl.Profiles["dev"]
	profile.KubernetesAccess, profile.Mounts = templates.KubernetesAccessNone, nil
	tmpl.Profiles["duet"] = profile
	hold, err := buildHoldPod(root, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	hold.UID, hold.Spec.NodeName, hold.Status.Phase = "fixture-hold", "fixture-node", corev1.PodRunning
	pvc, err := buildHomeClaim(root, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	pvc.UID = "fixture-home"
	c := privateHistoryClient(root, hold, pvc)
	r := &Reconciler{Client: c, APIReader: c, Now: func() time.Time { return now },
		Rescuer: confinedStopRescuer(func(context.Context, *corev1.Pod) (protocol.RescueReport, error) {
			return protocol.RescueReport{Session: root.Name, Stamp: "20261229-1700", Repos: []protocol.RepoRescue{{Error: "fixture Git refused work"}}}, nil
		}),
	}
	var current v1alpha1.AgentSession
	key := client.ObjectKeyFromObject(root)
	if err := c.Get(t.Context(), key, &current); err != nil {
		t.Fatal(err)
	}
	obs := observation{now: now, templates: tmpl, pod: owned[*corev1.Pod]{obj: hold}}
	if _, _, err := r.removePod(t.Context(), &current, &obs); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("failed hold pod still exists: %v", err)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatalf("failed hold lost HOME: %v", err)
	}
	if current.Status.Rescue == nil || current.Status.Rescue.Result != v1alpha1.RescueFailed {
		t.Fatalf("failed hold did not record its verdict: %+v", current.Status.Rescue)
	}
	if _, ok := confinedRescueRetryAllowed(&current, now.Add(time.Hour), time.Minute); ok {
		t.Fatal("a permanent failure got an automatic retry")
	}
	now = current.Status.Rescue.At.Add(time.Minute)
	current.Annotations[confinedRescueRetryAnnotation] = now.Format(time.RFC3339)
	if err := c.Update(t.Context(), &current); err != nil {
		t.Fatal(err)
	}
	obs.pod, obs.claim, obs.now = owned[*corev1.Pod]{missing: true}, owned[*corev1.PersistentVolumeClaim]{obj: pvc}, now
	if _, err := r.retryTransientRescue(t.Context(), &current, &obs); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), key, &corev1.Pod{}); err != nil {
		t.Fatalf("manual rescue request did not start a new hold: %v", err)
	}
}

func TestConfinedHoldRescueContinuesAfterReconcilerRestart(t *testing.T) {
	root, _ := confinedTreeFixture(t)
	root.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	root.Finalizers = []string{Finalizer}
	now := root.CreationTimestamp.Add(time.Minute)
	tmpl := exampleTemplates(t)
	profile := tmpl.Profiles["dev"]
	profile.KubernetesAccess, profile.Mounts = templates.KubernetesAccessNone, nil
	tmpl.Profiles["duet"] = profile
	hold, err := buildHoldPod(root, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	hold.UID, hold.Spec.NodeName, hold.Status.Phase = "original-hold", "fixture-node", corev1.PodRunning
	pvc, err := buildHomeClaim(root, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	pvc.UID = "fixture-home"
	c := privateHistoryClient(root, hold, pvc)
	key := client.ObjectKeyFromObject(root)
	current := func() *v1alpha1.AgentSession {
		t.Helper()
		var session v1alpha1.AgentSession
		if err := c.Get(t.Context(), key, &session); err != nil {
			t.Fatal(err)
		}
		return &session
	}
	nowClock := func() time.Time { return now }
	started := make(chan struct{})
	firstCtx, stopFirst := context.WithCancel(t.Context())
	defer stopFirst()
	first := &Reconciler{Client: c, APIReader: c, Now: nowClock,
		Rescuer: confinedStopRescuer(func(ctx context.Context, _ *corev1.Pod) (protocol.RescueReport, error) {
			close(started)
			<-ctx.Done()
			return protocol.RescueReport{}, ctx.Err()
		}),
	}
	firstSession := current()
	firstDone := make(chan struct{})
	go func() {
		defer close(firstDone)
		obs := observation{now: now, templates: tmpl, pod: owned[*corev1.Pod]{obj: hold}}
		_, _, _ = first.removePod(firstCtx, firstSession, &obs)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first reconciler did not start the hold rescue")
	}
	restarted := &Reconciler{Client: c, APIReader: c, Now: nowClock,
		Rescuer: confinedStopRescuer(func(_ context.Context, pod *corev1.Pod) (protocol.RescueReport, error) {
			if pod.UID == hold.UID {
				return protocol.RescueReport{}, errors.New("another rescue is running in this pod")
			}
			rep := cleanRescue(root.Name, "20261229-1700-2")
			rep.Agent = nil // The hold pod has no agent to stop.
			return rep, nil
		}),
	}
	obs := observation{now: now, templates: tmpl, pod: owned[*corev1.Pod]{obj: hold}}
	if _, _, err := restarted.removePod(t.Context(), current(), &obs); err != nil {
		t.Fatal(err)
	}
	stopFirst()
	<-firstDone
	if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("unfinished hold was not removed: %v", err)
	}
	failed := current()
	rec := failed.Status.Rescue
	if rec == nil || rec.Result != v1alpha1.RescueFailed || rec.TransientFailures != 1 || rec.NextRetryAt == nil ||
		rescueReason(&failed.Status) != confinedHoldEnded {
		t.Fatalf("unfinished hold did not consume one retry: %+v", rec)
	}
	now = rec.NextRetryAt.Time
	obs.pod, obs.claim, obs.now = owned[*corev1.Pod]{missing: true}, owned[*corev1.PersistentVolumeClaim]{obj: pvc}, now
	if _, err := restarted.retryTransientRescue(t.Context(), failed, &obs); err != nil {
		t.Fatal(err)
	}
	var replacement corev1.Pod
	if err := c.Get(t.Context(), key, &replacement); err != nil || !isHoldPod(&replacement) {
		t.Fatalf("retry did not start a replacement hold: %v", err)
	}
	replacement.UID, replacement.Spec.NodeName = "replacement-hold", "fixture-node"
	if err := c.Update(t.Context(), &replacement); err != nil {
		t.Fatal(err)
	}
	replacement.Status.Phase = corev1.PodRunning
	if err := c.Status().Update(t.Context(), &replacement); err != nil {
		t.Fatal(err)
	}
	obs.pod = owned[*corev1.Pod]{obj: &replacement}
	if _, _, err := restarted.removePod(t.Context(), current(), &obs); err != nil {
		t.Fatal(err)
	}
	if rec := current().Status.Rescue; rec == nil || rec.Result != v1alpha1.RescueCleanAndPushed || rec.PodUID != string(replacement.UID) {
		t.Fatalf("replacement hold did not record its rescue: %+v", rec)
	}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(pvc), &corev1.PersistentVolumeClaim{}); err != nil {
		t.Fatalf("rescue retry lost HOME: %v", err)
	}
}

func TestConfinedSecondStopRescuesAfterResume(t *testing.T) {
	root, _ := confinedTreeFixture(t)
	root.Finalizers = []string{Finalizer}
	doc := strings.Replace(exampleDoc, "profiles:\n", "profiles:\n  duet:\n    kubernetesAccess: none\n", 1)
	templatesCM := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: templatesKey.Name, Namespace: templatesKey.Namespace},
		Data: map[string]string{templates.Key: doc}}
	c := privateHistoryClient(root, templatesCM)
	now := root.CreationTimestamp.Add(time.Minute)
	key := client.ObjectKeyFromObject(root)
	rescueCalls := 0
	r := &Reconciler{Client: c, APIReader: c, Templates: templatesKey, Now: func() time.Time { return now },
		Rescuer: confinedStopRescuer(func(_ context.Context, pod *corev1.Pod) (protocol.RescueReport, error) {
			if !isHoldPod(pod) {
				t.Error("confined rescue ran in an executor")
			}
			rescueCalls++
			return cleanRescue(root.Name, fmt.Sprintf("20261229-2001-%d", rescueCalls)), nil
		}),
	}
	reconcile := func() {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
			t.Fatal(err)
		}
	}
	current := func() *v1alpha1.AgentSession {
		t.Helper()
		var s v1alpha1.AgentSession
		if err := c.Get(t.Context(), key, &s); err != nil {
			t.Fatal(err)
		}
		return &s
	}
	mode := func(want v1alpha1.OperatingMode) {
		t.Helper()
		s := current()
		s.Spec.OperatingMode = want
		s.Generation++
		if err := c.Update(t.Context(), s); err != nil {
			t.Fatal(err)
		}
	}
	runPod := func(uid types.UID, hold bool) {
		t.Helper()
		var pod corev1.Pod
		if err := c.Get(t.Context(), key, &pod); err != nil || isHoldPod(&pod) != hold {
			t.Fatalf("expected pod %s with hold=%t: %v", uid, hold, err)
		}
		pod.UID, pod.Spec.NodeName = uid, "fixture-node"
		if err := c.Update(t.Context(), &pod); err != nil {
			t.Fatal(err)
		}
		pod.Status.Phase = corev1.PodRunning
		if err := c.Status().Update(t.Context(), &pod); err != nil {
			t.Fatal(err)
		}
	}
	reconcile()
	for i := 1; i <= 2; i++ {
		runPod(types.UID(fmt.Sprintf("executor-%d", i)), false)
		mode(v1alpha1.OperatingModeSuspended)
		reconcile() // Remove the executor before creating a hold.
		if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
			t.Fatalf("executor still exists after stop %d: %v", i, err)
		}
		reconcile()
		holdUID := types.UID(fmt.Sprintf("hold-%d", i))
		runPod(holdUID, true)
		reconcile()
		rec := current().Status.Rescue
		if rec == nil || rec.Superseded || rec.PodUID != string(holdUID) || rec.Result != v1alpha1.RescueCleanAndPushed {
			t.Fatalf("stop %d did not record a fresh rescue: %+v", i, rec)
		}
		if i == 1 {
			mode(v1alpha1.OperatingModeRunning)
			reconcile()
			if !current().Status.Rescue.Superseded {
				t.Fatal("resume did not supersede the first rescue")
			}
			reconcile()
		}
	}
	if rescueCalls != 2 {
		t.Fatalf("expected one rescue per stop, got %d", rescueCalls)
	}
}

func TestConfinedAutomaticHoldRetriesStopAfterTwoSpacedAttempts(t *testing.T) {
	root, _ := confinedTreeFixture(t)
	now := root.CreationTimestamp.Time
	const interval = 15 * time.Minute
	for i, wait := range []time.Duration{interval, 2 * interval, 0} {
		at := metav1.NewTime(now)
		record := &v1alpha1.RescueStatus{At: &at, Result: v1alpha1.RescueFailed}
		scheduleTransientRetry(root, record, "FetchFailed", interval)
		root.Status.Rescue = record
		next, retry := transientRetryAt(root, interval)
		if wait == 0 {
			if retry || record.NextRetryAt != nil {
				t.Fatalf("third failure scheduled another retry: %+v", record)
			}
			return
		}
		if !retry || !next.Equal(now.Add(wait)) || record.TransientFailures != int32(i+1) {
			t.Fatalf("wrong retry %d: %+v", i, record)
		}
		if remaining, allowed := confinedRescueRetryAllowed(root, next.Add(-time.Second), interval); allowed || remaining != time.Second {
			t.Fatal("automatic hold retry started too early")
		}
		now = next
	}
}

func TestConfinedHoldRescueClockStartsAfterImagePull(t *testing.T) {
	root, _ := confinedTreeFixture(t)
	root.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	tmpl := exampleTemplates(t)
	profile := tmpl.Profiles["dev"]
	profile.KubernetesAccess, profile.Mounts = templates.KubernetesAccessNone, nil
	tmpl.Profiles["duet"] = profile
	hold, err := buildHoldPod(root, tmpl)
	if err != nil {
		t.Fatal(err)
	}
	hold.UID, hold.Spec.NodeName = "fixture-hold", "fixture-node"
	now := root.CreationTimestamp.Add(8 * time.Minute)
	hold.Status.StartTime = &root.CreationTimestamp
	hold.Status.Phase = corev1.PodRunning
	c := privateHistoryClient(root, hold)
	calls := 0
	r := &Reconciler{Client: c, APIReader: c, Now: func() time.Time { return now },
		Rescuer: confinedStopRescuer(func(ctx context.Context, pod *corev1.Pod) (protocol.RescueReport, error) {
			calls++
			limit := pod.Spec.ActiveDeadlineSeconds
			deadline, timed := ctx.Deadline()
			if limit == nil || *limit != 15*60 || !timed || time.Until(deadline) < time.Minute {
				t.Errorf("the rescue did not get its own deadline: pod=%v, context=%v", limit, deadline)
			}
			return protocol.RescueReport{}, errors.New("fixture rescue did not finish")
		}),
	}
	var current v1alpha1.AgentSession
	key := client.ObjectKeyFromObject(root)
	if err := c.Get(t.Context(), key, &current); err != nil {
		t.Fatal(err)
	}
	obs := observation{now: now, templates: tmpl, pod: owned[*corev1.Pod]{obj: hold}}
	if _, _, err := r.removePod(t.Context(), &current, &obs); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("rescue calls after the image pull: %d", calls)
	}
	if err := c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("hold pod remained after rescue failure: %v", err)
	}
}

func TestConfinedHoldThatEndsBeforeRescueConsumesOneTransientAttempt(t *testing.T) {
	root, _ := confinedTreeFixture(t)
	root.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	tmpl := exampleTemplates(t)
	profile := tmpl.Profiles["dev"]
	profile.KubernetesAccess, profile.Mounts = templates.KubernetesAccessNone, nil
	tmpl.Profiles["duet"] = profile
	now := root.CreationTimestamp.Add(15 * time.Minute)
	c := privateHistoryClient(root)
	r := &Reconciler{Client: c, APIReader: c, Now: func() time.Time { return now }}
	key := client.ObjectKeyFromObject(root)
	var current v1alpha1.AgentSession
	if err := c.Get(t.Context(), key, &current); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		hold, err := buildHoldPod(root, tmpl)
		if err != nil {
			t.Fatal(err)
		}
		hold.UID = types.UID(fmt.Sprintf("hold-%d", i))
		hold.Status.Phase = corev1.PodFailed
		if err := c.Create(t.Context(), hold); err != nil {
			t.Fatal(err)
		}
		obs := observation{now: now, templates: tmpl, pod: owned[*corev1.Pod]{obj: hold}}
		if _, _, err := r.removePod(t.Context(), &current, &obs); err != nil {
			t.Fatal(err)
		}
		rec := current.Status.Rescue
		if rec == nil || rec.TransientFailures != int32(i) || rec.Result != v1alpha1.RescueFailed {
			t.Fatalf("attempt %d was not recorded as a transient failure: %+v", i, rec)
		}
		if wait, allowed := confinedRescueRetryAllowed(&current, now, r.holdRetry()); allowed || (wait > 0) != (i < 3) {
			t.Fatalf("retry after attempt %d: wait=%v allowed=%v", i, wait, allowed)
		}
		now = now.Add(30 * time.Minute)
	}
}
