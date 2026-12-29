package apiserver

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestResourceSizingCallerKinds(t *testing.T) {
	legacy := legacyResizeExamples(t)
	for _, tc := range []struct {
		kind  callerKind
		token string
		show  int
		fleet int
	}{
		{kindHuman, tokHuman, http.StatusOK, http.StatusOK},
		{kindClient, tokClient, http.StatusOK, http.StatusOK},
		{kindSession, "tok-session-resource-fixture", http.StatusOK, http.StatusOK},
		{kindPolicy, tokMeatball, http.StatusOK, http.StatusForbidden},
		{kindSummon, tokStranger, http.StatusOK, http.StatusForbidden},
		{kindCoordinator, tokCoordinator, http.StatusOK, http.StatusForbidden},
		{kindPortalReader, "tok-portal", http.StatusForbidden, http.StatusForbidden},
		// Neither the derived portal launcher nor a future kind authenticates
		// through today's mux. See the handler checks below as well.
		{kindPortalLaunch, "portal-launch", http.StatusForbidden, http.StatusForbidden},
		{"future-caller", "future-caller", http.StatusForbidden, http.StatusForbidden},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			policy, summon := meatballPolicy(), summonTestPolicy()
			var f *fixture
			switch tc.kind {
			case kindCoordinator:
				f = coordinatorFixture(t)
			case kindPortalReader:
				f = launchFixture(t)
			default:
				f = newFixture(t)
			}
			f.auth[tokMeatball] = saIdentity(policy.Spec.ServiceAccount)
			f.auth["portal-launch"] = saIdentity("fixtures/portal-launch")
			f.auth["future-caller"] = saIdentity("fixtures/future-caller")
			example := "recorded"
			if tc.kind == kindSummon {
				// Summoned sessions do not admit custom resource overrides.
				example = "bare"
			}
			s, pod, claim := legacyResizeObjects(f, example)
			id := saIdentity(sessionNS + "/" + pod.Spec.ServiceAccountName)
			id.PodName, id.PodUID = pod.Name, string(pod.UID)
			f.auth["tok-session-resource-fixture"] = id
			switch tc.kind {
			case kindClient:
				s.Spec.Parent = clientSA
			case kindPolicy:
				s.Spec.Parent = policy.Spec.ServiceAccount
			case kindSummon:
				s.Spec.Parent, s.Spec.Caller = summon.Spec.Summon.ServiceAccount, summon.Name
			case kindCoordinator:
				s.Spec.Parent = coordinatorSA
			}
			for _, obj := range []client.Object{s, pod, claim, policy, summon} {
				if err := f.c.Create(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			}
			if tc.kind != kindPortalLaunch && tc.kind != "future-caller" {
				c, err := f.srv.resolveCaller(t.Context(), f.auth[tc.token])
				if err != nil || c.kind != tc.kind {
					t.Fatalf("fixture does not resolve as %s: %v", tc.kind, err)
				}
			}

			path := apiv1.SessionPath(s.Name)
			plain := f.do(http.MethodGet, path, tc.token, nil)
			show := f.do(http.MethodGet, path+"?resize=v1", tc.token, nil)
			if tc.show == http.StatusForbidden {
				wantError(t, show, tc.show, apiv1.CodeForbidden)
				equalReadJSON(t, plain, show)
			} else {
				want := decode[map[string]any](t, plain)
				maps.Copy(want, legacy[example])
				got := decode[map[string]any](t, show)
				if tc.fleet == http.StatusOK {
					if detail := decode[apiv1.Session](t, show).ResourceSizing; detail == nil || detail.Actual == nil {
						t.Fatalf("expected actual resources in show: %s", show.Body)
					}
					delete(got, "resourceSizing")
				}
				if show.Code != tc.show || !reflect.DeepEqual(got, want) {
					t.Fatalf("show status %d, body %v, expected %v", show.Code, got, want)
				}
			}

			plain = f.do(http.MethodGet, apiv1.FleetPath, tc.token, nil)
			fleet := f.do(http.MethodGet, apiv1.FleetPath+"?resize=v1", tc.token, nil)
			if tc.fleet == http.StatusForbidden {
				wantError(t, fleet, tc.fleet, apiv1.CodeForbidden)
				equalReadJSON(t, plain, fleet)
				// A future route admission must still enforce the field gate.
				checkFleetWithoutSizing(t, f, tc.kind)
				return
			}
			type fleetJSON struct {
				Sessions []map[string]any `json:"sessions"`
			}
			got := decode[fleetJSON](t, fleet)
			if fleet.Code != tc.fleet || len(got.Sessions) != 1 {
				t.Fatalf("fleet status %d, body %s", fleet.Code, fleet.Body)
			}
			if detail := decode[apiv1.Fleet](t, fleet).Sessions[0].ResourceSizing; detail == nil || detail.Actual == nil {
				t.Fatalf("expected actual resources in fleet: %s", fleet.Body)
			}
			delete(got.Sessions[0], "resourceSizing")
			wantJSON, gotJSON := decode[map[string]any](t, plain), decode[map[string]any](t, fleet)
			delete(wantJSON, "sessions")
			delete(gotJSON, "sessions")
			if !reflect.DeepEqual(gotJSON, wantJSON) || !reflect.DeepEqual(got, decode[fleetJSON](t, plain)) {
				t.Fatalf("fleet changed other values: %s, legacy %s", fleet.Body, plain.Body)
			}
		})
	}
}

func equalReadJSON(t *testing.T, want, got *httptest.ResponseRecorder) {
	t.Helper()
	if got.Code != want.Code || !reflect.DeepEqual(decode[map[string]any](t, got), decode[map[string]any](t, want)) {
		t.Fatalf("got %d %s, want %d %s", got.Code, got.Body, want.Code, want.Body)
	}
}

func checkFleetWithoutSizing(t *testing.T, f *fixture, kind callerKind) {
	t.Helper()
	read := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, apiv1.FleetPath+query, nil)
		status, body, err := f.srv.fleet(r.Context(), w, r, &caller{kind: kind})
		if err != nil || status != http.StatusOK {
			t.Fatalf("fleet handler status %d, error %v", status, err)
		}
		writeJSON(w, status, body)
		return w
	}
	equalReadJSON(t, read(""), read("?resize=v1"))
}

func TestRestrictedShowMatchesLegacyResize(t *testing.T) {
	for name, legacy := range legacyResizeExamples(t) {
		t.Run(name, func(t *testing.T) {
			policy := meatballPolicy()
			f := meatballFixture(t, policy)
			s, pod, claim := legacyResizeObjects(f, name)
			s.Spec.Parent = policy.Spec.ServiceAccount
			if name == "no-templates" {
				f.tmplOK = false
			}
			objects := []client.Object{s, pod}
			if name != "no-claim" {
				objects = append(objects, claim)
			}
			for _, obj := range objects {
				if err := f.c.Create(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			}
			path := apiv1.SessionPath(s.Name)
			plain := f.do(http.MethodGet, path, tokMeatball, nil)
			want := decode[map[string]any](t, plain)
			maps.Copy(want, legacy)
			got := f.do(http.MethodGet, path+"?resize=v1", tokMeatball, nil)
			if got.Code != http.StatusOK || !reflect.DeepEqual(decode[map[string]any](t, got), want) {
				t.Fatalf("legacy resize fields changed: got %d %s, want %v", got.Code, got.Body, want)
			}
		})
	}
}

func legacyResizeObjects(f *fixture, name string) (*v1alpha1.AgentSession, *corev1.Pod, *corev1.PersistentVolumeClaim) {
	s, pod, claim := sizingObjects(f.now)
	pod.Labels = map[string]string{v1alpha1.LabelProfile: "dev", v1alpha1.LabelSize: "S"}
	switch name {
	case "bare":
		pod.Labels[v1alpha1.LabelSize] = string(s.Spec.Size)
	case "size-only":
		s.Spec.SizeResize = &v1alpha1.SessionSizeResize{Previous: s.Spec.Size, Size: v1alpha1.SizeL, HomeUID: string(claim.UID)}
	default:
		s.Spec.Resources = &v1alpha1.SessionResources{CPU: "3", Memory: "10Gi"}
		s.Spec.HomeResize = &v1alpha1.SessionHomeResize{ClaimUID: string(claim.UID), Storage: "25Gi", State: v1alpha1.HomeResizePending}
		if name == "unowned-pod" {
			pod.OwnerReferences = nil
		}
	}
	return s, pod, claim
}

// Generated by running e0dfaa21's attachResizeDetails against legacyResizeObjects.
func legacyResizeExamples(t *testing.T) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/resize-restricted-e0dfaa21.json")
	if err != nil {
		t.Fatal(err)
	}
	var v map[string]map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	if len(v) != 6 {
		t.Fatalf("expected six resize examples, got %d", len(v))
	}
	return v
}

func TestResourceSizingUnclassifiedShow(t *testing.T) {
	for _, kind := range []callerKind{kindPortalLaunch, "future-caller"} {
		t.Run(string(kind), func(t *testing.T) {
			f := newFixture(t)
			s, pod, claim := legacyResizeObjects(f, "bare")
			for _, obj := range []client.Object{s, pod, claim} {
				if err := f.c.Create(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			}
			read := func(query string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				r := httptest.NewRequest(http.MethodGet, apiv1.SessionPath(s.Name)+query, nil)
				r.SetPathValue("name", s.Name)
				status, body, err := f.srv.getSession(context.Background(), w, r, &caller{kind: kind})
				if err != nil || status != http.StatusOK {
					t.Fatalf("show handler status %d, error %v", status, err)
				}
				writeJSON(w, status, body)
				return w
			}
			equalReadJSON(t, read(""), read("?resize=v1"))
		})
	}
}
