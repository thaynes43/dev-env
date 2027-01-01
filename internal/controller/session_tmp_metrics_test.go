package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/thaynes43/dev-env/api/v1alpha1"
)

func TestSessionTmpMetricsExpireAndFollowCurrentPod(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{v1alpha1.AddToScheme, corev1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	for _, tc := range []struct {
		name string
		edit func(*v1alpha1.AgentSession, *corev1.Pod)
		want bool
	}{
		{"fresh partial", func(*v1alpha1.AgentSession, *corev1.Pod) {}, true},
		{"expired", func(s *v1alpha1.AgentSession, _ *corev1.Pod) {
			s.Status.Agent.SessionTmp.ObservedAt = metav1.NewMicroTime(now.Add(-4 * time.Minute))
		}, false},
		{"wrong pod UID", func(_ *v1alpha1.AgentSession, p *corev1.Pod) { p.UID = "replacement" }, false},
		{"hold", func(_ *v1alpha1.AgentSession, p *corev1.Pod) {
			p.Labels = map[string]string{v1alpha1.LabelHold: "true"}
		}, false},
		{"no pod", func(_ *v1alpha1.AgentSession, p *corev1.Pod) { p.Name = "other" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sessionWith("tmp", v1alpha1.PhaseRunning)
			s.UID = "tmp-session"
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: s.Name, UID: "tmp-pod",
					OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, v1alpha1.GroupVersion.WithKind("AgentSession"))}},
				Status: corev1.PodStatus{Phase: corev1.PodRunning},
			}
			s.Status.Agent = &v1alpha1.AgentStatus{
				PodUID: string(pod.UID), SessionTmp: &v1alpha1.SessionTmpStatus{
					UsedBytes: 97, LimitBytes: 100, ObservedAt: metav1.NewMicroTime(now),
				},
			}
			tc.edit(s, pod)
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(s, pod).Build()
			collector := &SessionCollector{Reader: c, Namespace: s.Namespace, Now: func() time.Time { return now }}
			lines := func() []string {
				return slices.DeleteFunc(gather(t, collector), func(line string) bool {
					return !strings.HasPrefix(line, "dev_env_session_tmp_")
				})
			}
			var want []string
			if tc.want {
				want = []string{fmt.Sprintf("%s{session=tmp} 100", MetricSessionTmpLimitBytes), fmt.Sprintf("%s{session=tmp} 97", MetricSessionTmpUsedBytes)}
			}
			if got := lines(); !slices.Equal(got, want) {
				t.Fatalf("tmp series = %v, want %v", got, want)
			}
			if err := c.Delete(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			if got := lines(); len(got) != 0 {
				t.Fatalf("series remain after session deletion: %v", got)
			}
		})
	}
}
