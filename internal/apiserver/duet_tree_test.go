package apiserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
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
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
)

func TestDuetWorkerDeadlineAndResumeUseCreationTime(t *testing.T) {
	f, root, token := confinedFixture(t)
	deadline := f.session(root.Name).ConfinedDeadline()
	f.now = deadline.Add(-10 * time.Minute)
	worker := createConfinedWorker(t, f, token)
	child := f.session(worker.Name)
	if child.Spec.Limits.Timeout.Duration != 10*time.Minute || !child.ConfinedDeadline().Equal(deadline) {
		t.Fatalf("worker timeout=%v, deadline=%s, want 10m and coordinator deadline %s", child.Spec.Limits.Timeout.Duration, child.ConfinedDeadline(), deadline)
	}
	f.now = f.now.Add(time.Second)
	e := wantError(t, f.do(http.MethodPost, apiv1.SessionsPath, token, duetWorkerRequest()), 429, apiv1.CodeLimitExceeded)
	if e.Reason != apiv1.ReasonStartNotCharged {
		t.Fatalf("worker start too close to the deadline: %+v", e)
	}
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.WorkerCharges) != 1 {
		t.Fatalf("worker start too close to the deadline took a charge: %+v", ledger)
	}
	for _, name := range []string{root.Name, worker.Name} {
		wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokHuman, nil), 202)
	}
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(worker.Name), tokHuman, nil), 403)
	f.now = deadline.Add(-time.Minute)
	for _, name := range []string{root.Name, worker.Name} {
		wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(name), tokHuman, nil), 202)
		if got := f.session(name).ConfinedDeadline(); !got.Equal(deadline) {
			t.Fatalf("resume of %s moved the deadline to %s", name, got)
		}
		wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(name), tokHuman, nil), 202)
		if name == root.Name {
			wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(name), tokHuman, nil), 202)
		}
	}
	f.now = deadline
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(worker.Name), tokHuman, nil), 403)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokHuman, nil), 202)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(root.Name), tokHuman, nil), 403)
}

func TestConfinedPolicyRemovalStillAllowsSuspendingTheTree(t *testing.T) {
	f, root, token := confinedFixture(t)
	child := createConfinedWorker(t, f, token)
	if err := f.c.Delete(t.Context(), duetPolicy()); err != nil {
		t.Fatal(err)
	}
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionsPath, tokDuet, duetRequest()), 403)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionsPath, token, duetWorkerRequest()), 403)
	// Even an otherwise idempotent request to set Running requires the policy.
	for _, name := range []string{root.Name, child.Name} {
		wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(name), tokHuman, nil), 403)
	}
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokDuet, nil), 202)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokDuet, nil), 200)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(child.Name), token, nil), 202)
	for _, name := range []string{root.Name, child.Name} {
		wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(name), tokHuman, nil), 403)
	}
	claimSession(t, f, "foreign", humanSA)
	wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath("foreign"), tokDuet, nil), 403)
	wantStatus(t, f.do(http.MethodGet, apiv1.SessionPath(root.Name), tokDuet, nil), 403)
}

func TestAuthorizeConfinedPublishChecksPolicyAndLiveChain(t *testing.T) {
	for _, state := range []string{"live", "policy gone", "root stopped", "worker stopped", "root UID changed", "worker UID changed", "old worker run", "time up"} {
		t.Run(state, func(t *testing.T) {
			f, root, token := confinedFixture(t)
			child := createConfinedWorker(t, f, token)
			workerToken := bindDuetSessionPod(t, f, child.Name)
			resolve := func(token string) *caller {
				t.Helper()
				c, err := f.srv.resolveCaller(t.Context(), f.auth[token])
				if err != nil {
					t.Fatal(err)
				}
				return c
			}
			rootCaller, workerCaller := resolve(token), resolve(workerToken)
			rootOK, workerOK := false, false
			switch state {
			case "live":
				rootOK, workerOK = true, true
			case "policy gone":
				if err := f.c.Delete(t.Context(), duetPolicy()); err != nil {
					t.Fatal(err)
				}
			case "root stopped":
				wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokDuet, nil), 202)
			case "worker stopped":
				rootOK = true
				wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(child.Name), token, nil), 202)
			case "root UID changed":
				rootSession := f.session(root.Name)
				rootSession.UID = "replacement-coordinator"
				f.mustUpdate(rootSession)
			case "worker UID changed":
				rootOK = true
				worker := f.session(child.Name)
				worker.UID = "replacement-worker"
				f.mustUpdate(worker)
			case "old worker run":
				rootOK = true
				wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokDuet, nil), 202)
				wantStatus(t, f.do(http.MethodPost, apiv1.SessionResumePath(root.Name), tokHuman, nil), 202)
			case "time up":
				f.now = f.session(root.Name).ConfinedDeadline()
			}
			for _, check := range []struct {
				c       *caller
				allowed bool
			}{{rootCaller, rootOK}, {workerCaller, workerOK}, {resolve(tokHuman), false}} {
				if err := f.srv.AuthorizeConfinedPublish(t.Context(), check.c); (err == nil) != check.allowed {
					t.Errorf("publish by %s: %v, want allowed=%v", check.c.String(), err, check.allowed)
				}
			}
		})
	}
}

func TestDuetSuspendRacesWithWorkerWriteAcrossReplicas(t *testing.T) {
	for _, resume := range []bool{false, true} {
		label := "stopped"
		if resume {
			label = "stopped and immediately resumed"
		}
		t.Run(label, func(t *testing.T) {
			f := liveDuetWorkerFixture(t, duetPolicy())
			root := createDuet(t, f, duetRequest())
			_, token := bindLiveDuetTestPod(t, f, root.Name)
			other := workerReplica(f)
			writing, release := make(chan struct{}), make(chan struct{})
			f.srv.Client = interceptor.NewClient(f.c, interceptor.Funcs{
				Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if session, ok := obj.(*v1alpha1.AgentSession); ok && session.Spec.Parent == root.Name {
						close(writing)
						select {
						case <-release:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
					return c.Create(ctx, obj, opts...)
				},
			})
			pending := make(chan *httptest.ResponseRecorder, 1)
			go func() { pending <- f.do(http.MethodPost, apiv1.SessionsPath, token, duetWorkerRequest()) }()
			select {
			case <-writing:
			case r := <-pending:
				t.Fatalf("create did not reach the write: %d %s", r.Code, r.Body.String())
			case <-time.After(5 * time.Second):
				t.Fatal("worker write did not start")
			}
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()
			wantStatus(t, other.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokDuet, nil), 202)
			if got := storedDuetSession(t, f, root.Name).Spec.OperatingMode; got != v1alpha1.OperatingModeSuspended {
				t.Fatalf("root mode %q before a second create", got)
			}
			wantStatus(t, other.do(http.MethodPost, apiv1.SessionsPath, token, duetWorkerRequest()), 403)
			if resume {
				wantStatus(t, other.do(http.MethodPost, apiv1.SessionResumePath(root.Name), tokHuman, nil), 202)
			}
			close(release)
			r := <-pending
			wantStatus(t, r, 201)
			late := storedDuetSession(t, f, decode[apiv1.Session](t, r).Name)
			reconciler := &controller.Reconciler{Client: f.c, APIReader: f.c, Now: f.srv.Now}
			key := client.ObjectKeyFromObject(late)
			if _, err := reconciler.Reconcile(t.Context(), ctrl.Request{NamespacedName: key}); err != nil {
				t.Fatal(err)
			}
			if got := storedDuetSession(t, f, late.Name).Spec.OperatingMode; got != v1alpha1.OperatingModeSuspended {
				t.Fatalf("late worker mode %q", got)
			}
			if err := f.c.Get(t.Context(), key, &corev1.Pod{}); !apierrors.IsNotFound(err) {
				t.Fatalf("late worker was given a pod: %v", err)
			}
			_, entry := currentDuetLedger(t, f)
			if len(entry.WorkerCharges) != 1 || len(entry.Workers) != 0 {
				t.Fatalf("race changed daily charge or left a hold: %+v", entry)
			}
		})
	}
}

type duetRouteRescuer func(context.Context, *corev1.Pod) (protocol.RescueReport, error)

func (f duetRouteRescuer) Rescue(ctx context.Context, pod *corev1.Pod) (protocol.RescueReport, error) {
	return f(ctx, pod)
}

func TestDuetTreeStopRetriesPartialFailureAndRetainsEveryVolume(t *testing.T) {
	f, root, token := confinedFixture(t)
	first, second := createConfinedWorker(t, f, token), createConfinedWorker(t, f, token)
	bindDuetSessionPod(t, f, first.Name)
	bindDuetSessionPod(t, f, second.Name)
	volumes, rescued := map[string]*corev1.PersistentVolumeClaim{}, map[string]int{}
	for _, name := range []string{root.Name, first.Name, second.Name} {
		sess := f.session(name)
		pod := &corev1.Pod{}
		if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(sess), pod); err != nil {
			t.Fatal(err)
		}
		pod.Spec.NodeName = "fixture"
		f.mustUpdate(pod)
		f.runPod(name)
		owner := *metav1.NewControllerRef(sess, v1alpha1.GroupVersion.WithKind("AgentSession"))
		claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{
			Name: controller.HomeClaimName(name), Namespace: sess.Namespace, OwnerReferences: []metav1.OwnerReference{owner},
			UID: sess.UID + "-home", Finalizers: []string{controller.Finalizer},
		}}
		if err := f.c.Create(t.Context(), claim); err != nil {
			t.Fatal(err)
		}
		volumes[name] = claim
	}
	stop := workerReplica(f)
	wantStatus(t, stop.do(http.MethodPost, apiv1.SessionSuspendPath(root.Name), tokHuman, nil), 202)
	templateDoc, err := os.ReadFile("../templates/testdata/templates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	templateKey := client.ObjectKey{Namespace: callerPolicyNamespace, Name: templates.DefaultName}
	if err := f.c.Create(t.Context(), &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: templateKey.Namespace, Name: templateKey.Name},
		Data:       map[string]string{templates.Key: strings.Replace(string(templateDoc), "profiles:\n", "profiles:\n  duet:\n    kubernetesAccess: none\n", 1)},
	}); err != nil {
		t.Fatal(err)
	}
	r := &controller.Reconciler{APIReader: f.c, Now: f.srv.Now, Templates: templateKey, Rescuer: duetRouteRescuer(
		func(_ context.Context, pod *corev1.Pod) (protocol.RescueReport, error) {
			rescued[pod.Name]++
			return protocol.RescueReport{Session: pod.Name, Stamp: "20261229-1830", OK: true, CleanAndPushed: true,
				Agent: &protocol.AgentStop{}, Repos: []protocol.RepoRescue{{Path: path.Join("/home/dev/repos", f.session(pod.Name).Spec.Repo), Fetched: true}}}, nil
		},
	)}
	var failed atomic.Bool
	r.Client = interceptor.NewClient(f.c, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if session, ok := obj.(*v1alpha1.AgentSession); ok && session.Name == first.Name &&
				session.Spec.OperatingMode == v1alpha1.OperatingModeSuspended && !failed.Swap(true) {
				return errors.New("fixture worker patch temporarily failed")
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})
	reconcile := func(name string) {
		t.Helper()
		if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: sessionNS, Name: name}}); err != nil {
			t.Fatal(err)
		}
	}
	reconcile(root.Name)
	condition := meta.FindStatusCondition(f.session(root.Name).Status.Conditions, controller.ConditionConfinedWorkersStopped)
	if !failed.Load() || condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "WorkerStopRetry" ||
		f.session(first.Name).Spec.OperatingMode == v1alpha1.OperatingModeSuspended || f.session(second.Name).Spec.OperatingMode != v1alpha1.OperatingModeSuspended {
		t.Fatalf("partial failure was hidden or blocked another worker: %+v", condition)
	}
	reconcile(root.Name)
	reconcile(first.Name)
	reconcile(second.Name)
	for _, name := range []string{root.Name, first.Name, second.Name} {
		reconcile(name)
		var hold corev1.Pod
		if err := f.c.Get(t.Context(), client.ObjectKey{Namespace: sessionNS, Name: name}, &hold); err != nil ||
			hold.Labels[v1alpha1.LabelHold] != "true" || rescued[name] != 0 {
			t.Fatalf("stop of %s did not wait for the hold pod: %v, rescues=%d", name, err, rescued[name])
		}
		hold.UID, hold.Spec.NodeName = types.UID("hold-"+name), "fixture"
		f.mustUpdate(&hold)
		f.runPod(name)
		reconcile(name)
	}
	reconcile(root.Name)
	condition = meta.FindStatusCondition(f.session(root.Name).Status.Conditions, controller.ConditionConfinedWorkersStopped)
	if condition == nil || condition.Status != metav1.ConditionTrue || f.session(root.Name).Status.Phase != v1alpha1.PhaseSuspended {
		t.Fatalf("tree stop did not converge: %+v", condition)
	}
	for name, claim := range volumes {
		var kept corev1.PersistentVolumeClaim
		if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(claim), &kept); err != nil || kept.UID != claim.UID || !kept.DeletionTimestamp.IsZero() {
			t.Fatalf("HOME for %s was changed or lost: %v", name, err)
		}
		if err := f.c.Get(t.Context(), client.ObjectKey{Namespace: sessionNS, Name: name}, &corev1.Pod{}); !apierrors.IsNotFound(err) || rescued[name] != 1 {
			t.Fatalf("stop of %s: pod read %v, rescues %d", name, err, rescued[name])
		}
	}
	wantStatus(t, stop.do(http.MethodPost, apiv1.SessionResumePath(root.Name), tokHuman, nil), 202)
	for _, worker := range []string{first.Name, second.Name} {
		if f.session(worker).Spec.OperatingMode != v1alpha1.OperatingModeSuspended {
			t.Fatalf("resuming the root resumed worker %s", worker)
		}
	}
}
