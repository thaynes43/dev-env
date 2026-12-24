package agentrun

import (
	"net/http"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestCreateResourceFlagsSurviveRetry(t *testing.T) {
	h := newHarness(t)
	attempts := 0
	want := v1alpha1.SessionResources{CPU: "6", Memory: "16Gi", Tmp: "32Gi", Home: "40Gi"}
	h.api.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
		req := decodeCreate(t, body)
		if r.Method != http.MethodPost || r.URL.Path != apiv1.SessionsPath ||
			req.Resources == nil || *req.Resources != want || req.IdempotencyKey != "agent-run-testkey" {
			t.Errorf("unexpected create %s %s: %+v", r.Method, r.URL.Path, req)
		}
		attempts++
		if attempts == 1 {
			apiError(w, http.StatusServiceUnavailable, apiv1.CodeUnavailable, "operator busy")
			return
		}
		writeTestJSON(w, http.StatusCreated, runningOn(testSession(name, ""), "fixture-node"))
	}
	h.mustRun(ExitOK, "fixture", "-p", "task", "--wait", "0",
		"--cpu", "6", "--memory", "16Gi", "--tmp", "32Gi", "--home", "40Gi")
	if attempts != 2 {
		t.Fatalf("sent %d attempts", attempts)
	}
}

func TestResourceChoicesDoNotFallbackOnOldOperator(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, body []byte) {
		if req := decodeCreate(t, body); req.Resources == nil || req.Resources.Memory != "16Gi" {
			t.Error("resource choice was dropped")
		}
		apiError(w, http.StatusBadRequest, apiv1.CodeBadRequest, `the body is not a valid request: json: unknown field "resources"`)
	}
	h.mustRun(ExitFailed, "fixture", "-p", "task", "--memory", "16Gi")
	if len(h.api.requests()) != 1 || !strings.Contains(h.stderr.String(), olderOperatorResources) {
		t.Fatalf("unexpected fallback or refusal: %s", h.stderr.String())
	}
}

func TestResourceChoicesRefusedOnExistingExecutor(t *testing.T) {
	for _, args := range [][]string{
		{"attach", "fixture", "--cpu", "6"},
		{"thread", "start", "--agent", "codex", "--host", "fixture", "--tmp", "32Gi"},
		{"preflight", "--agent", "codex", "--host", "fixture", "--home", "40Gi"},
	} {
		h := newHarness(t)
		h.mustRun(ExitUsage, args...)
		if len(h.api.requests()) != 0 || len(h.ran) != 0 {
			t.Fatalf("existing-executor path acted on %v", args)
		}
	}
}

func TestPreflightPrintsResolvedResourceRequests(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case apiv1.LaunchPreflightPath:
			q := r.URL.Query()
			if q.Get("memory") != "16Gi" || q.Get("size") != "S" {
				t.Errorf("wrong resource selectors: %v", q)
			}
			ready := apiv1.PreflightFact{State: apiv1.PreflightReady, Reason: "fixture"}
			writeTestJSON(w, http.StatusOK, apiv1.LaunchPreflight{
				Version: apiv1.LaunchPreflightVersion, TemplateRevision: "fixture", AgentImage: "fixture-image",
				Profile: ready, Project: ready, Model: ready, ResourceCheck: &ready,
				RequestedResources: &apiv1.RequestedResources{
					Preset: "S", CPURequest: "100m", CPULimit: "2", MemoryRequest: "4Gi", MemoryLimit: "16Gi", TmpLimit: "8Gi", HomeRequest: "20Gi",
				},
			})
		case apiv1.FleetPath:
			writeTestJSON(w, http.StatusOK, apiv1.Fleet{Revision: "fixture"})
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}
	h.mustRun(exitPreflightUnknown, "preflight", "--repo", "fixture", "--size", "s", "--memory", "16Gi")
	contains(t, "preflight", h.stdout.String(), "Preset S, CPU request 100m, limit 2, memory request 4Gi, limit 16Gi, /tmp 8Gi, HOME 20Gi")
}
