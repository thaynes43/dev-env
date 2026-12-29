package agentrun

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestShowResourceSizingOptIn(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		s := showOnceSession()
		if r.URL.Query().Get(apiv1.SessionResizeQuery) == apiv1.SessionResizeV1 {
			s.ResourceSizing = &apiv1.ResourceSizing{
				Requested:  &apiv1.RequestedResources{Preset: "M", MemoryLimit: "8Gi"},
				Configured: &apiv1.ConfiguredResources{Compute: apiv1.ComputeResources{MemoryLimit: "24Gi"}, TmpLimit: "16Gi", Differences: []string{"memory limit"}},
				Actual: &apiv1.ActualResources{Compute: &apiv1.ComputeResources{MemoryLimit: "24Gi"},
					Memory: &apiv1.MemoryReading{WorkingSetBytes: 23 << 30, LimitBytes: 24 << 30, NearLimit: true}},
			}
		}
		writeTestJSON(w, http.StatusOK, s)
	}
	name := showOnceSession().Name
	h.mustRun(ExitUsage, "show", name, "--resources", "--json", "--once")
	if len(h.api.requests()) != 0 || len(h.ran) != 0 {
		t.Fatal("show --resources --once connected")
	}
	h.mustRun(ExitOK, "show", name)
	contains(t, "show sizing", h.stdout.String(), "Requested memory", "8Gi", "Configured memory", "24Gi",
		"Configured differs from request", "near limit", "The /tmp cap shares node disk.")
	h.mustRun(ExitOK, "show", name, "--resources", "-o", "json")
	var s apiv1.Session
	if err := json.Unmarshal(h.stdout.Bytes(), &s); err != nil || s.ResourceSizing == nil || s.ResourceSizing.Actual.Memory == nil {
		t.Fatalf("explicit resource sizing is missing: %s", h.stdout.String())
	}
}

func TestFleetResourceSizingOldOperator(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if len(r.URL.Query()) != 0 {
			apiError(w, http.StatusBadRequest, apiv1.CodeBadRequest, "GET /v1/fleet takes no query parameters")
			return
		}
		writeTestJSON(w, http.StatusOK, apiv1.Fleet{Sessions: []apiv1.FleetSession{{Name: name, Phase: "Running", CreatedAt: testNow}}})
	}
	h.mustRun(ExitOK, "fleet")
	contains(t, "old operator text", h.stdout.String(), name, "Resource sizing: Unknown")
	h.mustRun(ExitOK, "fleet", "--resource-sizing", "-o", "json")
	var result apiv1.Fleet
	if err := json.Unmarshal(h.stdout.Bytes(), &result); err != nil || len(result.Sessions) != 1 ||
		result.Sessions[0].ResourceSizing == nil || !result.Sessions[0].ResourceSizing.Unavailable {
		t.Fatalf("old operator didn't show unavailable: %s", h.stdout.String())
	}
	q := h.api.requests()
	if len(q) != 4 || url.Values(q[0].query).Get(apiv1.SessionResizeQuery) != "v1" || len(q[1].query) != 0 ||
		url.Values(q[2].query).Get(apiv1.SessionResizeQuery) != "v1" || len(q[3].query) != 0 {
		t.Fatalf("unexpected fallback queries: %+v", q)
	}
}

func TestShowResourceSizingOldOperator(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeTestJSON(w, http.StatusOK, showOnceSession())
	}
	h.mustRun(ExitOK, "show", showOnceSession().Name, "--resources", "-o", "json")
	var s apiv1.Session
	if err := json.Unmarshal(h.stdout.Bytes(), &s); err != nil || s.ResourceSizing == nil || !s.ResourceSizing.Unavailable {
		t.Fatalf("old show didn't show unavailable: %s", h.stdout.String())
	}
}
