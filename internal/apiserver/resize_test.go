package apiserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/templates"
)

func TestResizeCallerAuthority(t *testing.T) {
	for _, tc := range []struct {
		name, token, parent string
		req                 apiv1.ResizeSessionRequest
		want                int
	}{
		{"human", tokHuman, "unrelated", apiv1.ResizeSessionRequest{Size: "L"}, http.StatusOK},
		{"trusted client", tokClient, "unrelated", apiv1.ResizeSessionRequest{Size: "L"}, http.StatusOK},
		{"workbench", "tok-session-workbench", "unrelated", apiv1.ResizeSessionRequest{Size: "L"}, http.StatusOK},
		{"ordinary direct child", "tok-session-parent", "parent", apiv1.ResizeSessionRequest{Size: "L"}, http.StatusOK},
		{"ordinary foreign", "tok-session-parent", "unrelated", apiv1.ResizeSessionRequest{Size: "M"}, http.StatusForbidden},
		{"coordinator direct child", tokCoordinator, coordinatorSA, apiv1.ResizeSessionRequest{Size: "M"}, http.StatusOK},
		{"coordinator foreign", tokCoordinator, "unrelated", apiv1.ResizeSessionRequest{Size: "M"}, http.StatusForbidden},
		{"coordinator large", tokCoordinator, coordinatorSA, apiv1.ResizeSessionRequest{Size: "L"}, http.StatusForbidden},
		{"coordinator HOME", tokCoordinator, coordinatorSA, apiv1.ResizeSessionRequest{Home: "40Gi"}, http.StatusForbidden},
		{"coordinator exact", tokCoordinator, coordinatorSA, apiv1.ResizeSessionRequest{Resources: &apiv1.ComputeResourceChoices{CPU: "3"}}, http.StatusForbidden},
		{"unknown identity", tokStranger, "unrelated", apiv1.ResizeSessionRequest{Size: "M"}, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := coordinatorFixture(t)
			f.sessionPod("parent", "dev", 0)
			parent := f.session("parent")
			parent.CreationTimestamp = metav1.NewTime(f.now.Add(-time.Minute))
			if err := f.c.Update(t.Context(), parent); err != nil {
				t.Fatal(err)
			}
			workbenchToken := f.sessionPod("workbench", "workbench", 0)
			f.srv.Policy.WorkbenchServiceAccount = templates.WorkbenchServiceAccount
			id := f.auth[workbenchToken]
			id.ServiceAccount = templates.WorkbenchServiceAccount
			f.auth[workbenchToken] = id
			ctx := context.Background()
			var pod corev1.Pod
			if err := f.c.Get(ctx, client.ObjectKey{Namespace: sessionNS, Name: id.PodName}, &pod); err != nil {
				t.Fatal(err)
			}
			pod.Spec.ServiceAccountName = id.ServiceAccount
			if err := f.c.Update(ctx, &pod); err != nil {
				t.Fatal(err)
			}
			f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{Home: "40Gi"}
			path := resizeFixture(t, f, tc.parent)
			if tc.want == http.StatusOK {
				target := f.session("resize-target")
				executor := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: target.Name, Namespace: target.Namespace, UID: "target-pod",
						OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(target, v1alpha1.GroupVersion.WithKind("AgentSession"))}},
					Spec: corev1.PodSpec{ServiceAccountName: controller.ServiceAccountName},
				}
				if err := f.c.Create(ctx, executor); err != nil {
					t.Fatal(err)
				}
				e := wantError(t, f.do(http.MethodPost, path, tc.token, tc.req), http.StatusConflict, apiv1.CodeConflict)
				if e.Message != controller.SuspendBeforeResizing {
					t.Fatalf("resize with a live executor: %q", e.Message)
				}
				if err := f.c.Delete(ctx, executor); err != nil {
					t.Fatal(err)
				}
			}
			w := f.do(http.MethodPost, path, tc.token, tc.req)
			if tc.want == http.StatusForbidden {
				e := wantError(t, w, tc.want, apiv1.CodeForbidden)
				if tc.token == tokCoordinator && e.Message != "coordinator access is limited to its direct task children" {
					t.Fatalf("expected the create-route denial, got %q", e.Message)
				}
				if saved := f.session("resize-target"); saved.Spec.SizeResize != nil || saved.Spec.HomeResize != nil {
					t.Fatalf("forbidden caller wrote a resize record: %+v", saved.Spec)
				}
			} else if w.Code != tc.want {
				t.Fatalf("resize status %d, want %d: %s", w.Code, tc.want, w.Body)
			}
		})
	}
}

func TestResizeHomeMaximum(t *testing.T) {
	for _, tc := range []struct{ name, maximum, refusal string }{
		{"unset", "", "HOME growth is not enabled."},
		{"equal", "40Gi", ""},
		{"above", "39Gi", "The requested HOME size exceeds the configured maximum."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			if tc.maximum != "" {
				f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{Home: tc.maximum}
			}
			path := resizeFixture(t, f, humanSA)
			w := f.do(http.MethodPost, path, tokHuman, apiv1.ResizeSessionRequest{Home: "40Gi"})
			s := f.session("resize-target")
			if tc.refusal != "" {
				e := wantError(t, w, http.StatusConflict, apiv1.CodeConflict)
				if e.Message != tc.refusal || s.Spec.HomeResize != nil {
					t.Fatalf("refusal=%q, record=%+v", e.Message, s.Spec.HomeResize)
				}
			} else if w.Code != http.StatusAccepted || !s.HomeResizePending() {
				t.Fatalf("equal to maximum: status=%d, body=%s, record=%+v", w.Code, w.Body, s.Spec.HomeResize)
			}
		})
	}
}

func TestShowRequestedResourcesUnknownReason(t *testing.T) {
	for _, tc := range []struct {
		name, cpu, want string
		templates       bool
	}{
		{"unreadable templates", "3", "The resource templates could not be read.", false},
		{"invalid record", "bogus", "The recorded resources or preset could not be resolved.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			resizeFixture(t, f, "")
			s := f.session("resize-target")
			s.Spec.Resources = &v1alpha1.SessionResources{CPU: tc.cpu}
			if err := f.c.Update(t.Context(), s); err != nil {
				t.Fatal(err)
			}
			f.tmplOK = tc.templates
			w := f.do(http.MethodGet, apiv1.SessionPath(s.Name)+"?resize=v1", tokHuman, nil)
			got := decode[apiv1.Session](t, w)
			if w.Code != http.StatusOK || got.RequestedResources != nil || got.RequestedResourcesUnknown != tc.want {
				t.Fatalf("requested resources status %d, values %+v, reason %q", w.Code, got.RequestedResources, got.RequestedResourcesUnknown)
			}
		})
	}
}

func resizeFixture(t *testing.T, f *fixture, parent string) string {
	t.Helper()
	s := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{Name: "resize-target", Namespace: sessionNS, UID: "resize-session", CreationTimestamp: metav1.NewTime(f.now)},
		Spec: v1alpha1.AgentSessionSpec{
			Agent: v1alpha1.AgentClaude, Mode: v1alpha1.ModeTask, Size: v1alpha1.SizeS,
			OperatingMode: v1alpha1.OperatingModeSuspended, Parent: parent,
		},
		Status: v1alpha1.AgentSessionStatus{Phase: v1alpha1.PhaseSuspended},
	}
	home := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: controller.HomeClaimName(s.Name), Namespace: s.Namespace, UID: "resize-home",
			OwnerReferences: []metav1.OwnerReference{*metav1.NewControllerRef(s, v1alpha1.GroupVersion.WithKind("AgentSession"))}},
		Spec: corev1.PersistentVolumeClaimSpec{VolumeName: "resize-pv", StorageClassName: ptr.To("expandable"),
			Resources: corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("20Gi")}}},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimBound},
	}
	for _, obj := range []client.Object{s, home} {
		if err := f.c.Create(context.Background(), obj); err != nil {
			t.Fatal(err)
		}
	}
	return apiv1.SessionResizePath(s.Name)
}
