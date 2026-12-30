package agentrun

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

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
	contains(t, "unavailable sizing", out, name, "Running", "HEARTBEAT")
	if !strings.HasSuffix(out, "\n\nResource sizing: Unknown\n") ||
		strings.Contains(out, "MEMORY IN USE") || len(h.api.requests()) != 1 {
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
	contains(t, "resource hint", h.stdout.String(),
		"Suspending ends everything running in this session, including every thread on a Codex host.\nSuspend the session",
		"agent-run suspend "+s.Name, "confirm suspension",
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

// Every agent-run command in the resource advice runs as printed: the real flag
// parser takes it and it reaches the API. "-o text", for one, is refused.
func TestResourceAdviceCommandsRun(t *testing.T) {
	printed := regexp.MustCompile(`agent-run [^\n]*`)
	for _, tc := range []struct {
		name   string
		memory *apiv1.MemoryReading
		advice *apiv1.ResourceResizeAdvice
		want   []string
	}{
		{"memory", &apiv1.MemoryReading{NearLimit: true}, &apiv1.ResourceResizeAdvice{Memory: &apiv1.ResourceGrowthAdvice{Target: "20Gi"}},
			[]string{"suspend NAME", "show NAME", "resize NAME --memory 20Gi", "resume NAME"}},
		{"home", nil, &apiv1.ResourceResizeAdvice{HomeBytes: &apiv1.ResourceGrowthAdvice{Target: "32Gi"}},
			[]string{"suspend NAME", "show NAME", "resize NAME --home 32Gi", "resume NAME"}},
		{"no target", &apiv1.MemoryReading{NearLimit: true}, nil, []string{"show NAME --resources -o json"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			s := showOnceSession()
			s.Mode = protocol.ModeRemote
			s.ResourceSizing = &apiv1.ResourceSizing{
				Actual: &apiv1.ActualResources{Memory: tc.memory, Home: &apiv1.HomeReading{
					Bytes: &apiv1.HomeFigure{Total: 100, Available: 9, Pressure: apiv1.HomePressureLow},
				}},
				ResizeAdvice: tc.advice,
			}
			h.api.handle = func(w http.ResponseWriter, r *http.Request, raw []byte) {
				if r.URL.Path != apiv1.SessionResizePath(s.Name) {
					writeTestJSON(w, http.StatusOK, s)
					return
				}
				var req apiv1.ResizeSessionRequest
				if err := json.Unmarshal(raw, &req); err != nil {
					t.Error(err)
				}
				result := apiv1.ResizeSessionResult{Name: s.Name, SessionUID: "uid", Resources: req.Resources}
				if req.Home != "" {
					result.Home = &apiv1.HomeResize{Storage: req.Home, State: "Pending"}
				}
				writeTestJSON(w, http.StatusOK, result)
			}
			h.mustRun(ExitOK, "show", s.Name)
			var got []string
			for _, line := range printed.FindAllString(h.stdout.String(), -1) {
				got = append(got, strings.TrimSuffix(strings.TrimPrefix(line, "agent-run "), "."))
			}
			for i, want := range tc.want {
				tc.want[i] = strings.ReplaceAll(want, "NAME", s.Name)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("printed commands %q, want %q", got, tc.want)
			}
			for _, command := range got {
				before := len(h.api.requests())
				h.mustRun(ExitOK, strings.Fields(command)...)
				if len(h.api.requests()) == before {
					t.Errorf("agent-run %s sent no request", command)
				}
			}
		})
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

func TestFleetResourceSizingKeepsMainTable(t *testing.T) {
	h := newHarness(t)
	beat := testNow.Add(-42 * time.Second)
	fleet := apiv1.Fleet{
		Revision: "fixture", Phases: map[string]int{"Pending": 1, "Running": 1},
		Nodes: []apiv1.FleetNode{{Name: "node-a", Sessions: 1}},
		Sessions: []apiv1.FleetSession{
			{Name: "waiting", Phase: "Pending", CreatedAt: testNow.Add(-2 * time.Minute), Pending: "waiting for a pod"},
			{Name: "worker", Phase: "Running", AgentState: "busy", Node: "node-a", LastHeartbeat: &beat,
				CreatedAt: testNow.Add(-time.Hour), Reaping: true,
				ResourceSizing: &apiv1.ResourceSizing{Configured: &apiv1.ConfiguredResources{}}},
		},
	}
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeTestJSON(w, http.StatusOK, fleet)
	}
	// Text produced from this fixture by main's fleet command (d10baac9).
	const mainText = `revision: fixture
phases:   Pending 1, Running 1
nodes:    node-a 1

NAME     PHASE    AGENT  NODE    HEARTBEAT  AGE  NOTE
waiting  Pending  -      -       -          2m   waiting for a pod
worker   Running  busy   node-a  42s ago    1h   reaping
`
	h.mustRun(ExitOK, "fleet")
	first, second := splitFleetResourceTable(t, h.stdout.String())
	if first != mainText {
		t.Fatalf("fleet changed main's text:\n%q\nwant:\n%q", first, mainText)
	}
	if strings.Contains(second, "waiting") || strings.Contains(second, "reaping") {
		t.Fatalf("resource table repeats lifecycle details:\n%s", second)
	}
	h.mustRun(ExitOK, "fleet", "--resources")
	legacy := h.stdout.String()
	h.mustRun(ExitOK, "fleet", "--resources", "--resource-sizing")
	first, both := splitFleetResourceTable(t, h.stdout.String())
	if first != legacy || both != second {
		t.Fatalf("combining flags changed either table:\n%s", h.stdout.String())
	}
}

func splitFleetResourceTable(t *testing.T, out string) (string, string) {
	t.Helper()
	i := strings.LastIndex(out, "\n\nNAME")
	if i < 0 || !strings.Contains(out[i:], "MEMORY IN USE") {
		t.Fatalf("fleet did not print both tables:\n%s", out)
	}
	return out[:i+1], out[i+2:]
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
	pending := *sizing.Configured
	pending.Pending = "Unschedulable"
	fleet.Sessions[0].ResourceSizing = &apiv1.ResourceSizing{Configured: &pending, Requested: sizing.Requested}
	fleet.Sessions[1].ResourceSizing = &apiv1.ResourceSizing{Configured: sizing.Configured, Requested: sizing.Requested, Actual: &apiv1.ActualResources{
		Compute: &apiv1.ComputeResources{MemoryLimit: "12Gi"}, Memory: &apiv1.MemoryReading{WorkingSetBytes: 6 << 30, LimitBytes: 8 << 30},
	}}
	fleet.Sessions[2].Phase, fleet.Sessions[2].Pending = "Pending", "Insufficient memory"
	fleet.Sessions[2].ResourceSizing = &apiv1.ResourceSizing{Configured: &pending, Requested: sizing.Requested}
	for i := range missing {
		fleet.Sessions[bound+i] = apiv1.FleetSession{Name: fmt.Sprintf("unbound-%03d", i), ResourceSizing: &apiv1.ResourceSizing{}}
	}
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeTestJSON(w, http.StatusOK, fleet)
	}
	h.mustRun(ExitOK, "fleet")
	out := h.stdout.String()
	first, second := splitFleetResourceTable(t, out)
	if lines := strings.Count(out, "\n"); lines != 2*bound+missing+6 {
		t.Fatalf("fleet printed %d lines for %d bound pods", lines, bound)
	}
	if strings.Count(first, "unbound-") != missing || strings.Count(second, "\n") != bound+1 ||
		strings.Contains(second, "unbound-") || strings.Count(second, "Unschedulable") != 1 {
		t.Fatalf("wrong resource rows or scheduler notes:\n%s", second)
	}
	contains(t, "main fleet", first, "Insufficient memory")
	contains(t, "compact fleet", second, "23.0 GiB (95%)", "24Gi (requested 8Gi)",
		"1.0 GiB (5%)", "6.0 GiB (75%)", "8Gi (configured 24Gi)", "memory near limit", "HOME bytes low")
}
