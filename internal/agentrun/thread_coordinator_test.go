package agentrun

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func coordinatorThreadArgs(h *harness, model, effort string) []string {
	return []string{"thread", "start", "--agent", "codex", "--coordinator", "--host", threadHostName, "--model", model, "--effort", effort, "--name", "coordinator-unique-1", "--handoff", h.write("handoff.txt", threadHandoff)}
}
func TestCoordinatorLaunchUsesAuthorizedAPINoFallback(t *testing.T) {
	for _, answer := range []string{"confirmed", "forbidden", "lost-ack", "missing-host"} {
		t.Run(answer, func(t *testing.T) {
			status := http.StatusOK
			raw := hostResult(t, apiv1.ThreadResponded, "")
			exit := ExitOK
			switch answer {
			case "forbidden":
				status = 403
				raw = []byte(`{"error":{"code":"forbidden","message":"coordinator gate refused"}}`)
				exit = ExitFailed
			case "lost-ack":
				status = 503
				raw = []byte(`{"error":{"code":"unavailable","message":"uncertain"}}`)
				exit = apiv1.ThreadLaunchExit(apiv1.ThreadUnconfirmed)
			case "missing-host":
				status = 404
				raw = []byte(`{"error":{"code":"not_found","message":"host missing"}}`)
				exit = ExitFailed
			}
			h, c := threadAPIHarness(t, serveThread(status, raw))
			h.vars[envWorkbench] = "1"
			h.mustRun(exit, coordinatorThreadArgs(h, "gpt-6.3-astra", "high")...)
			if c.calls != 0 || len(h.api.requests()) != 1 {
				t.Fatalf("fallback: execs=%d requests=%v", c.calls, h.api.requests())
			}
			var req apiv1.ThreadStartRequest
			if json.Unmarshal(h.api.requests()[0].body, &req) != nil || !req.Coordinator || req.Name != "coordinator-unique-1" || req.Model != "gpt-6.3-astra" || req.Effort != "high" {
				t.Fatalf("purpose lost: %+v", req)
			}
		})
	}
}
func TestCoordinatorLaunchRequiresExplicitHostAndModel(t *testing.T) {
	for _, drop := range []string{"--host", "--name", "--model", "--effort"} {
		t.Run(drop, func(t *testing.T) {
			h, c := threadAPIHarness(t, serveThread(200, nil))
			args := coordinatorThreadArgs(h, "gpt-6.3-astra", "high")
			var filtered []string
			for i := 0; i < len(args); i++ {
				if args[i] == drop {
					i++
					continue
				}
				filtered = append(filtered, args[i])
			}
			h.mustRun(ExitUsage, filtered...)
			if c.calls != 0 || len(h.api.requests()) != 0 {
				t.Fatal("invalid coordinator launch reached selection or exec")
			}
		})
	}
}

func TestCoordinatorLaunchModelEffortPolicy(t *testing.T) {
	for _, tc := range []struct {
		model, effort string
		allowed       bool
	}{
		{"gpt-6.1-sol", "medium", true},
		{"gpt-6.3-astra", "high", true},
		{"gpt-6.3-astra", "low", false},
		{"gpt-6.3-astra", "medium", false},
		{"gpt-6.3-astra", "xhigh", false},
		{"gpt-6.3-astra", "max", false},
		{"gpt-6.3-astra", "", false},
		{"gpt-6.3-astra", "ultra", false},
		{"gpt-6.3-astra", "persistent", false},
		{"gpt-6.3-astra", "HIGH", false},
		{"gpt-6.3-astra", "unknown", false},
		{"gpt-6.1-sol", "high", false},
		{"gpt-6.2-sol", "medium", false},
		{"gpt-6.2-sol", "high", false},
		{"gpt-6.2-astra", "medium", false},
		{"gpt-6-astra", "medium", false},
		{"gpt-6-astra", "high", false},
		{"astra", "high", false},
		{"gpt-6.3", "high", false},
		{"", "high", false},
	} {
		t.Run(tc.model+"/"+tc.effort, func(t *testing.T) {
			h, c := threadAPIHarness(t, serveThread(http.StatusOK, hostResult(t, apiv1.ThreadResponded, "")))
			args := coordinatorThreadArgs(h, tc.model, tc.effort)
			if !tc.allowed {
				h.mustRun(ExitUsage, args...)
				if result := threadResult(t, h); result.Error == nil || result.Error.Code != "invalid_input" {
					t.Fatalf("expected invalid_input: %+v", result)
				}
				if c.calls != 0 || len(h.api.requests()) != 0 {
					t.Fatal("refused coordinator pair reached the API or host")
				}
				return
			}
			h.mustRun(ExitOK, args...)
			if c.calls != 0 || len(h.api.requests()) != 1 {
				t.Fatalf("want one API request and no direct exec, got %d and %d", len(h.api.requests()), c.calls)
			}
			var req apiv1.ThreadStartRequest
			if err := json.Unmarshal(h.api.requests()[0].body, &req); err != nil || req.Model != tc.model || req.Effort != tc.effort || !req.Coordinator {
				t.Fatalf("coordinator pair changed: %+v (%v)", req, err)
			}
		})
	}
}
