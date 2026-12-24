package apiserver

import (
	"context"
	"net/http"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
)

func TestExactResizeRejectsWholeRequest(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		status    int
		edit      func(*testing.T, *fixture)
	}{
		{name: "mixed size", raw: `{"size":"M","resources":{"cpu":"3"}}`, status: http.StatusBadRequest},
		{name: "mixed HOME", raw: `{"home":"40Gi","resources":{"cpu":"3"}}`, status: http.StatusBadRequest},
		{name: "embedded HOME", raw: `{"resources":{"cpu":"3","home":"40Gi"}}`, status: http.StatusBadRequest},
		{name: "null", raw: `{"resources":null}`, status: http.StatusBadRequest},
		{name: "null field", raw: `{"resources":{"cpu":null}}`, status: http.StatusBadRequest},
		{name: "duplicate", raw: `{"resources":{"cpu":"3","cpu":"4"}}`, status: http.StatusBadRequest},
		{name: "unknown", raw: `{"resources":{"cpu":"3","other":"4"}}`, status: http.StatusBadRequest},
		{name: "empty", raw: `{"resources":{}}`, status: http.StatusUnprocessableEntity},
		{name: "one decrease", raw: `{"resources":{"cpu":"3","memory":"3Gi"}}`, status: http.StatusConflict},
		{name: "one above ceiling", raw: `{"resources":{"cpu":"3","memory":"17Gi"}}`, status: http.StatusConflict},
		{name: "hard cap", raw: `{"resources":{"cpu":"8100m","memory":"5Gi"}}`, status: http.StatusUnprocessableEntity},
		{name: "no ceiling", raw: `{"resources":{"cpu":"3","tmp":"10Gi"}}`, status: http.StatusConflict},
		{name: "running intent", status: http.StatusConflict, edit: func(t *testing.T, f *fixture) {
			s := f.session("resize-target")
			s.Spec.OperatingMode = v1alpha1.OperatingModeRunning
			if err := f.c.Update(t.Context(), s); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "suspending", status: http.StatusConflict, edit: func(t *testing.T, f *fixture) {
			s := f.session("resize-target")
			s.Status.Phase = v1alpha1.PhaseRunning
			if err := f.c.Status().Update(t.Context(), s); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "archived", status: http.StatusConflict, edit: func(t *testing.T, f *fixture) {
			s := f.session("resize-target")
			at := metav1.NewTime(f.now)
			s.Status.ArchivedAt = &at
			if err := f.c.Status().Update(t.Context(), s); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "wrong claim", status: http.StatusConflict, edit: func(t *testing.T, f *fixture) {
			var claim corev1.PersistentVolumeClaim
			if err := f.c.Get(t.Context(), client.ObjectKey{Namespace: sessionNS, Name: controller.HomeClaimName("resize-target")}, &claim); err != nil {
				t.Fatal(err)
			}
			claim.OwnerReferences[0].UID = "other"
			if err := f.c.Update(t.Context(), &claim); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "missing claim", status: http.StatusConflict, edit: func(t *testing.T, f *fixture) {
			claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: sessionNS, Name: controller.HomeClaimName("resize-target")}}
			if err := f.c.Delete(t.Context(), claim); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{CPU: "8", Memory: "16Gi"}
			path := resizeFixture(t, f, humanSA)
			if tc.edit != nil {
				tc.edit(t, f)
			}
			base := f.session("resize-target")
			raw := tc.raw
			if raw == "" {
				raw = `{"resources":{"cpu":"3"}}`
			}
			w := f.do(http.MethodPost, path, tokHuman, raw)
			if w.Code != tc.status {
				t.Fatalf("got %d, want %d: %s", w.Code, tc.status, w.Body)
			}
			if after := f.session(base.Name); after.Spec.ResourceResize != nil || after.ResourceVersion != base.ResourceVersion {
				t.Fatalf("refused request changed the Session: %+v", after.Spec.ResourceResize)
			}
		})
	}
}

func TestExactResizeCAS(t *testing.T) {
	for _, resumeWins := range []bool{false, true} {
		var f *fixture
		inject := true
		f = newFixtureWith(t, interceptor.Funcs{Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if s, ok := obj.(*v1alpha1.AgentSession); ok && s.Spec.ResourceResize != nil && inject {
				inject = false
				path, body, want := apiv1.SessionResizePath(s.Name), any(apiv1.ResizeSessionRequest{
					Resources: &apiv1.ComputeResourceChoices{Memory: "12Gi"},
				}), http.StatusOK
				if resumeWins {
					path, body, want = apiv1.SessionResumePath(s.Name), nil, http.StatusAccepted
				}
				if w := f.do(http.MethodPost, path, tokHuman, body); w.Code != want {
					t.Fatalf("competing write: %d %s", w.Code, w.Body)
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		}})
		f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{CPU: "8", Memory: "16Gi"}
		path := resizeFixture(t, f, humanSA)
		req := apiv1.ResizeSessionRequest{Resources: &apiv1.ComputeResourceChoices{CPU: "3"}}
		wantError(t, f.do(http.MethodPost, path, tokHuman, req), http.StatusConflict, apiv1.CodeConflict)
		got := f.session("resize-target")
		if resumeWins {
			if got.Spec.ResourceResize != nil || got.Spec.OperatingMode != v1alpha1.OperatingModeRunning {
				t.Fatalf("resize overtook resume: %+v", got.Spec)
			}
		} else {
			if got.Spec.ResourceResize == nil || got.Spec.ResourceResize.Overrides != (v1alpha1.SessionComputeResources{Memory: "12Gi"}) {
				t.Fatalf("resize overtook the competing winner: %+v", got.Spec.ResourceResize)
			}
		}
	}
}

func TestExactResizeRejectsReusedParentName(t *testing.T) {
	f := newFixture(t)
	f.tmpl.ResourceCeilings = &v1alpha1.SessionResources{CPU: "8"}
	parent := f.sessionPod("parent", "dev", 0)
	path := resizeFixture(t, f, "parent")
	s := f.session("parent")
	s.CreationTimestamp = metav1.NewTime(f.now.Add(time.Minute))
	if err := f.c.Update(t.Context(), s); err != nil {
		t.Fatal(err)
	}
	for _, req := range []apiv1.ResizeSessionRequest{
		{Size: "M"}, {Home: "40Gi"}, {Resources: &apiv1.ComputeResourceChoices{CPU: "3"}},
	} {
		wantError(t, f.do(http.MethodPost, path, parent, req), http.StatusForbidden, apiv1.CodeForbidden)
	}
}
