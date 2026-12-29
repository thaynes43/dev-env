package agentrun

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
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
	contains(t, "show sizing", h.stdout.String(), "Memory limit", "requested 8Gi, configured 24Gi, actual 24Gi",
		"Differs from request", "23.0 GiB of 24.0 GiB (95%) (near limit)", "The /tmp cap shares node disk.")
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

func TestFleetResourceSizingUnavailableKeepsRunningFleet(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeTestJSON(w, http.StatusOK, apiv1.Fleet{
			Sessions: []apiv1.FleetSession{{Name: name, Phase: "Running", ResourceSizing: &apiv1.ResourceSizing{Unavailable: true}}},
		})
	}
	h.mustRun(ExitOK, "fleet")
	out := h.stdout.String()
	contains(t, "unavailable sizing", out, name, "Running", "Resource sizing: Unknown")
	if strings.Contains(out, "sessions without a bound pod") || strings.Contains(out, "MEMORY IN USE") || len(h.api.requests()) != 1 {
		t.Fatalf("fleet used the compact table for unreadable Pods: %s", out)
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

func TestShowResourceResizeAdviceUsesTheSessionName(t *testing.T) {
	h := newHarness(t)
	s := showOnceSession()
	s.Mode = protocol.ModeRemote
	s.ResourceSizing = &apiv1.ResourceSizing{
		Actual: &apiv1.ActualResources{
			Memory: &apiv1.MemoryReading{NearLimit: true},
			Home: &apiv1.HomeReading{
				Bytes:  &apiv1.HomeFigure{Total: 100, Available: 9, Pressure: apiv1.HomePressureLow},
				Inodes: &apiv1.HomeFigure{Total: 100, Available: 1, Pressure: apiv1.HomePressureCritical},
			},
		},
		ResizeAdvice: &apiv1.ResourceResizeAdvice{
			Memory:    &apiv1.ResourceGrowthAdvice{Target: "20Gi"},
			HomeBytes: &apiv1.ResourceGrowthAdvice{Reason: "HOME growth is disabled."},
		},
	}
	serveSession(h, s)
	h.mustRun(ExitOK, "show", s.Name)
	contains(t, "resource hint", h.stdout.String(), "agent-run suspend "+s.Name, "confirm suspension",
		"agent-run resize "+s.Name+" --memory 20Gi", "agent-run resume "+s.Name, "HOME growth is disabled.",
		`df -h "$HOME"`, `df -i "$HOME"`)
	if strings.Count(h.stdout.String(), "agent-run resize ") != 1 || strings.Contains(h.stdout.String(), "--home") {
		t.Fatal("show printed an irrelevant resize")
	}
	s.ResourceSizing.Actual.Memory = nil
	s.ResourceSizing.ResizeAdvice.HomeBytes = &apiv1.ResourceGrowthAdvice{Target: "32Gi"}
	serveSession(h, s)
	h.mustRun(ExitOK, "show", s.Name)
	contains(t, "HOME hint", h.stdout.String(), "agent-run resize "+s.Name+" --home 32Gi", "Wait for any pending HOME claim write")
	if strings.Count(h.stdout.String(), "agent-run resize ") != 1 || strings.Contains(h.stdout.String(), "--memory") {
		t.Fatal("show printed an irrelevant resize")
	}
}

func TestTaskAndFixedContractResourceAdvice(t *testing.T) {
	for _, tc := range []struct {
		name, mode, want string
		hint             apiv1.ResourceGrowthAdvice
	}{
		{"task", protocol.ModeTask, "Start a new task with --memory 20Gi.", apiv1.ResourceGrowthAdvice{Target: "20Gi"}},
		{"fixed contract", protocol.ModeRemote, "This session has a fixed launch or preservation contract and cannot be resized.",
			apiv1.ResourceGrowthAdvice{Reason: "This session has a fixed launch or preservation contract and cannot be resized."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			s := showOnceSession()
			s.Mode = tc.mode
			s.ResourceSizing = &apiv1.ResourceSizing{
				Actual:       &apiv1.ActualResources{Memory: &apiv1.MemoryReading{NearLimit: true, WorkingSetBytes: 7 << 30, LimitBytes: 8 << 30}},
				ResizeAdvice: &apiv1.ResourceResizeAdvice{Memory: &tc.hint},
			}
			serveSession(h, s)
			h.mustRun(ExitOK, "show", s.Name)
			out := h.stdout.String()
			contains(t, "resource hint", out, tc.want)
			if tc.mode == protocol.ModeTask {
				contains(t, "fixed current task limit", out, "The memory limit is fixed for this task run.")
			} else {
				contains(t, "fixed contract inspection", out, "agent-run show "+s.Name+" --resources -o json")
			}
			for _, verb := range []string{"suspend", "resize", "resume"} {
				if strings.Contains(out, "agent-run "+verb+" ") {
					t.Fatalf("inapplicable %s command: %s", verb, out)
				}
			}
		})
	}
}

func TestFleetResourceSizingHasOneLinePerBoundPod(t *testing.T) {
	h := newHarness(t)
	const bound, missing = 104, 3
	sizing := &apiv1.ResourceSizing{
		Requested:  &apiv1.RequestedResources{MemoryLimit: "8Gi"},
		Configured: &apiv1.ConfiguredResources{Compute: apiv1.ComputeResources{MemoryLimit: "24Gi", CPULimit: "4"}},
		Actual: &apiv1.ActualResources{Compute: &apiv1.ComputeResources{MemoryLimit: "24Gi", CPULimit: "4"},
			Memory: &apiv1.MemoryReading{WorkingSetBytes: 23 << 30, LimitBytes: 24 << 30, NearLimit: true},
			Home:   &apiv1.HomeReading{Bytes: &apiv1.HomeFigure{Total: 20 << 30, Available: 1 << 30, Pressure: apiv1.HomePressureLow}}},
	}
	fleet := apiv1.Fleet{Revision: "fixture", Sessions: make([]apiv1.FleetSession, bound+missing)}
	for i := range bound {
		fleet.Sessions[i] = apiv1.FleetSession{Name: fmt.Sprintf("bound-%03d", i), Phase: "Running", ResourceSizing: sizing}
	}
	fleet.Sessions[0].Phase = "Pending"
	fleet.Sessions[0].Pending = "Unschedulable\nInsufficient memory"
	fleet.Sessions[0].ResourceSizing = &apiv1.ResourceSizing{Configured: sizing.Configured, Requested: sizing.Requested}
	fleet.Sessions[1].ResourceSizing = &apiv1.ResourceSizing{Configured: sizing.Configured, Requested: sizing.Requested, Actual: &apiv1.ActualResources{
		Compute: &apiv1.ComputeResources{MemoryLimit: "12Gi"}, Memory: &apiv1.MemoryReading{WorkingSetBytes: 6 << 30, LimitBytes: 8 << 30},
	}}
	for i := range missing {
		fleet.Sessions[bound+i] = apiv1.FleetSession{Name: fmt.Sprintf("unbound-%03d", i), ResourceSizing: &apiv1.ResourceSizing{}}
	}
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeTestJSON(w, http.StatusOK, fleet)
	}
	h.mustRun(ExitOK, "fleet")
	out := h.stdout.String()
	if lines := strings.Count(strings.TrimSpace(out), "\n") + 1; lines != bound+5 ||
		strings.Count(out, "bound-") != bound || strings.Contains(out, "unbound-") {
		t.Fatalf("fleet printed %d lines for %d bound pods", lines, bound)
	}
	contains(t, "compact fleet", out, "Unschedulable Insufficient memory", "23.0 GiB (95%)", "24Gi (requested 8Gi)",
		"1.0 GiB (5%)", "6.0 GiB (75%)", "8Gi (configured 24Gi)", "memory near limit", "HOME bytes low",
		"3 sessions without a bound pod. Details in agent-run show NAME.")
}
