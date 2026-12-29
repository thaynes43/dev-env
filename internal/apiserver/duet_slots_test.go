package apiserver

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
)

func TestDuetSlotsCountOrphanExecutorsButNotRescueHolds(t *testing.T) {
	for _, class := range []string{"coordinator", "worker"} {
		t.Run(class, func(t *testing.T) {
			policy := duetPolicy()
			if class == "coordinator" {
				policy.Spec.MaxConcurrent = 1
			}
			f := liveDuetWorkerFixture(t, policy)
			rootReq := duetRequest()
			rootReq.Limits.MaxWorkers = ptr.To(int32(1))
			root := createDuet(t, f, rootReq)
			other := workerReplica(f)
			target, token, request := root, tokDuet, rootReq
			if class == "worker" {
				_, token = bindLiveDuetTestPod(t, f, root.Name)
				target, request = createConfinedWorker(t, other, token), duetWorkerRequest()
			}
			const fixtureFinalizer = "fixture.example.invalid/keep"
			executor, executorToken := bindLiveDuetTestPod(t, f, target.Name, func(pod *corev1.Pod) {
				pod.Annotations = map[string]string{v1alpha1.AnnotationDuetCoordinatorUID: root.UID}
				pod.Spec.NodeName = "fixture"
				pod.Finalizers = []string{fixtureFinalizer}
			})
			executor.Status.Phase = corev1.PodRunning
			executor.Status.ContainerStatuses = []corev1.ContainerStatus{
				{Name: controller.ContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			}
			if err := f.c.Status().Update(t.Context(), executor); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				var kept corev1.Pod
				if err := f.c.Get(context.Background(), client.ObjectKeyFromObject(executor), &kept); err == nil {
					kept.Finalizers = nil
					if err := f.c.Update(context.Background(), &kept); err != nil && !apierrors.IsNotFound(err) {
						t.Error(err)
					}
				}
			})

			// A claim made by the pod in a real heartbeat cannot set the label
			// on its Pod, report terminal containers, or release a slot.
			beat := fmt.Sprintf(`{"session":%q,"agent":{"state":"exited"},"labels":{%q:"true"}}`, target.Name, v1alpha1.LabelHold)
			wantStatus(t, f.do(http.MethodPost, protocol.HeartbeatPath(target.Name), executorToken, beat), 200)
			if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(executor), executor); err != nil {
				t.Fatal(err)
			}
			if executor.Labels[v1alpha1.LabelHold] != "" {
				t.Fatal("the heartbeat changed the pod role")
			}
			wantStatus(t, other.do(http.MethodPost, apiv1.SessionsPath, token, request), 429)

			// Even an administrative label alone cannot turn the configured
			// executor into a rescue-only Pod.
			executor.Labels = map[string]string{v1alpha1.LabelHold: "true"}
			f.mustUpdate(executor)
			wantStatus(t, other.do(http.MethodPost, apiv1.SessionsPath, token, request), 429)

			// Simulate the grace period and disappearing Session using only
			// the disposable API server. The owner UID and cohort survive.
			if err := f.c.Delete(t.Context(), executor, client.GracePeriodSeconds(120)); err != nil {
				t.Fatal(err)
			}
			record := storedDuetSession(t, f, target.Name)
			if err := f.c.Delete(t.Context(), record); err != nil {
				t.Fatal(err)
			}
			if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(record), &v1alpha1.AgentSession{}); !apierrors.IsNotFound(err) {
				t.Fatalf("test did not remove the Session: %v", err)
			}
			if err := f.c.Get(t.Context(), client.ObjectKeyFromObject(executor), executor); err != nil || executor.DeletionTimestamp.IsZero() {
				t.Fatalf("test did not leave the Pod in its grace period: %v", err)
			}
			wantStatus(t, f.do(http.MethodPost, apiv1.SessionsPath, token, request), 429)
			wantStatus(t, other.do(http.MethodPost, apiv1.SessionsPath, token, request), 429)
			if class == "worker" {
				sibling := createDuet(t, other, rootReq)
				_, siblingToken := bindLiveDuetTestPod(t, f, sibling.Name)
				createConfinedWorker(t, f, siblingToken)
			}
			executor.Status.Phase = corev1.PodFailed
			executor.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}
			if err := f.c.Status().Update(t.Context(), executor); err != nil {
				t.Fatal(err)
			}
			next := other.do(http.MethodPost, apiv1.SessionsPath, token, request)
			wantStatus(t, next, 201)

			held := decode[apiv1.Session](t, next)
			wantStatus(t, f.do(http.MethodPost, apiv1.SessionSuspendPath(held.Name), token, nil), 202)
			hold, _ := bindLiveDuetTestPod(t, f, held.Name, func(pod *corev1.Pod) {
				pod.Labels = map[string]string{v1alpha1.LabelHold: "true"}
				pod.Spec.Containers[0].Args = controller.HoldArgs
				pod.Spec.Containers[0].Env = []corev1.EnvVar{{Name: protocol.ConfinedEnv, Value: "true"}}
			})
			hold.Status.Phase = corev1.PodRunning
			hold.Status.StartTime = ptr.To(metav1.Now())
			if err := f.c.Status().Update(t.Context(), hold); err != nil {
				t.Fatal(err)
			}
			wantStatus(t, other.do(http.MethodPost, apiv1.SessionsPath, token, request), 201)
		})
	}
}
