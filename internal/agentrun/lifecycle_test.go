package agentrun

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// suspend posts to each session's suspend route and says what happens; a
// session already suspended is a 200 (D-60).
func TestSuspend(t *testing.T) {
	h := newHarness(t)
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == apiv1.SessionSuspendPath("a"):
			writeTestJSON(w, http.StatusAccepted, testSession("a", "Running"))
		case r.Method == http.MethodPost && r.URL.Path == apiv1.SessionSuspendPath("b"):
			writeTestJSON(w, http.StatusOK, testSession("b", "Suspended"))
		default:
			apiError(w, http.StatusNotFound, apiv1.CodeNotFound, "no such session")
		}
	}
	h.mustRun(ExitOK, "suspend", "a", "b")
	contains(t, "stdout", h.stdout.String(), "suspending a: the operator rescues its work", "agent-run resume a", "b is already suspended")
	h.mustRun(ExitNotFound, "suspend", "a", "nope")
	contains(t, "stderr", h.stderr.String(), "nope:")
	h.mustRun(ExitUsage, "suspend")
}

// resume posts, then waits through Suspended for the new pod, and says how to
// attach.
func TestResume(t *testing.T) {
	h := newHarness(t)
	var gets atomic.Int32
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == apiv1.SessionResumePath(name):
			writeTestJSON(w, http.StatusAccepted, testSession(name, "Suspended"))
		case r.Method == http.MethodGet && r.URL.Path == apiv1.SessionPath(name):
			switch gets.Add(1) {
			case 1:
				writeTestJSON(w, http.StatusOK, testSession(name, "Suspended"))
			case 2:
				writeTestJSON(w, http.StatusOK, pendingOn(testSession(name, ""), "ContainerCreating", "ContainerCreating"))
			default:
				writeTestJSON(w, http.StatusOK, runningOn(testSession(name, ""), "talosw03"))
			}
		default:
			apiError(w, http.StatusNotFound, apiv1.CodeNotFound, "no such session")
		}
	}
	h.mustRun(ExitOK, "resume", name)
	contains(t, "stdout", h.stdout.String(), "resuming "+name, "Running on talosw03.", "agent-run attach "+name)
	if n := gets.Load(); n != 3 {
		t.Errorf("%d polls, want 3", n)
	}
	h.mustRun(ExitUsage, "resume")
	h.mustRun(ExitUsage, "resume", "a", "b")
}

func TestCodexStopResumeAndShow(t *testing.T) {
	for _, code := range []int{http.StatusAccepted, http.StatusOK} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			h := newHarness(t)
			const pending = "Resume needs recovery. We cannot confirm the old computer stopped."
			s := runningOn(testSession(name, "Running"), "stale-node")
			s.Conditions = append(s.Conditions, apiv1.Condition{Type: apiv1.ConditionCodexStopWaiting, Status: "True", Message: "fixture-operation"})
			s.Pending = pending
			h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
				if r.Method == http.MethodPost {
					writeTestJSON(w, code, s)
					return
				}
				read := s
				read.Phase = "Suspended"
				writeTestJSON(w, http.StatusOK, read)
			}
			h.mustRun(ExitOK, "resume", name, "--wait", "1s")
			out := h.stdout.String()
			if strings.Count(out, pending) != 1 || strings.Contains(out, "not suspended") ||
				strings.Contains(out, "new pod") || strings.Contains(out, "Running") || strings.Contains(out, "attach") {
				t.Fatalf("misleading resume text: %s", out)
			}
			h.mustRun(ExitOK, "show", name)
			contains(t, "show", h.stdout.String(), "Suspended", "pending:", pending)
			h.mustRun(ExitOK, "show", name, "--json")
			contains(t, "show JSON", h.stdout.String(), `"type": "CodexStopWaiting"`, pending)
			h.mustRun(ExitOK, "show", name, "--json", "--once")
			contains(t, "strict show JSON", h.stdout.String(), `"type": "CodexStopWaiting"`, pending)

			h.mustRun(ExitOK, "resume", name, "--wait", "0", "-o", "json")
			contains(t, "resume JSON", h.stdout.String(), `"type": "CodexStopWaiting"`, pending)
		})
	}
	t.Run("reaping during stop", func(t *testing.T) {
		h := newHarness(t)
		const pending = "Resume is waiting. Work is being saved."
		waiting := pendingOn(testSession(name, ""), "CodexStopPending", pending)
		waiting.Conditions = append(waiting.Conditions, apiv1.Condition{
			Type: apiv1.ConditionCodexStopWaiting, Status: "True", Message: "fixture-operation",
		})
		var gets atomic.Int32
		h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
			if r.Method == http.MethodPost {
				writeTestJSON(w, http.StatusAccepted, waiting)
				return
			}
			gets.Add(1)
			reaping := waiting
			reaping.Reaping = true
			writeTestJSON(w, http.StatusOK, reaping)
		}
		h.mustRun(ExitOK, "resume", name, "--wait", "30s")
		out := h.stdout.String()
		contains(t, "resume", out, pending, "It is being reaped.")
		if strings.Contains(out, "Attach to it") || gets.Load() != 1 {
			t.Fatalf("reap should end the wait without attach: polls=%d, output=%q", gets.Load(), out)
		}
	})
	t.Run("reaping after stop with replacement unready", func(t *testing.T) {
		h := newHarness(t)
		const operation = "fixture-operation"
		const pending = "Resume is waiting. Work is being saved."
		waiting := pendingOn(testSession(name, ""), "CodexStopPending", pending)
		waiting.Conditions = append(waiting.Conditions, apiv1.Condition{
			Type: apiv1.ConditionCodexStopWaiting, Status: "True", Message: operation,
		})
		reaping := pendingOn(waiting, "AdmissionBlocked", "The replacement computer is waiting for admission.")
		reaping.Phase, reaping.Reaping = "Running", true
		reaping.Conditions = append(reaping.Conditions, apiv1.Condition{
			Type: apiv1.ConditionCodexStopWaiting, Status: "False", Reason: "Complete", Message: operation,
		})
		var gets atomic.Int32
		h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
			if r.Method == http.MethodPost {
				writeTestJSON(w, http.StatusAccepted, waiting)
				return
			}
			gets.Add(1)
			writeTestJSON(w, http.StatusOK, reaping)
		}
		h.mustRun(ExitOK, "resume", name, "--wait", "30s")
		out := h.stdout.String()
		contains(t, "resume", out, pending, "It is being reaped.")
		if strings.Contains(out, "Attach to it") || strings.Contains(out, "waiting for admission") || gets.Load() != 1 {
			t.Fatalf("reap should end the wait without attach or readiness text: polls=%d, output=%q", gets.Load(), out)
		}
	})
}

func TestCodexStopShowJSONWithoutRecordsKeepsMainKeys(t *testing.T) {
	h := newHarness(t)
	s := testSession(name, "Running")
	h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		writeTestJSON(w, http.StatusOK, s)
	}
	for _, flags := range [][]string{{"--json"}, {"--json", "--once"}} {
		h.mustRun(ExitOK, append([]string{"show", name}, flags...)...)
		var v map[string]json.RawMessage
		if err := json.Unmarshal(h.stdout.Bytes(), &v); err != nil {
			t.Fatal(err)
		}
		got := slices.Sorted(maps.Keys(v))
		want := []string{"agent", "createdAt", "effort", "mode", "model", "name", "parent", "phase", "repo", "size"}
		if len(flags) == 1 {
			want = append(want, "taskClaims")
		}
		if !slices.Equal(got, want) {
			t.Fatalf("show %v keys %v, want %v", flags, got, want)
		}
	}
}

func TestCodexStopResumeIgnoresCacheBeforeOperation(t *testing.T) {
	for _, state := range []string{"stale", "replacement ready", "replacement blocked", "completed before post"} {
		h := newHarness(t)
		const operation = "operation-under-recovery"
		stale := runningOn(testSession(name, ""), "original-node")
		stale.UID = "same-session"
		stale.Conditions = append(stale.Conditions, apiv1.Condition{
			Type: apiv1.ConditionCodexStopWaiting, Status: "False", Message: "prior-operation",
		})
		waiting := pendingOn(stale, "CodexStopPending", "Resume is waiting. Work is being saved.")
		waiting.Conditions = append(waiting.Conditions, apiv1.Condition{
			Type: apiv1.ConditionCodexStopWaiting, Status: "True", Message: operation,
		})
		fresh := runningOn(stale, "replacement-node")
		fresh.Conditions = append(fresh.Conditions, apiv1.Condition{
			Type: apiv1.ConditionCodexStopWaiting, Status: "False", Message: operation,
		})
		if state == "replacement blocked" {
			fresh.Conditions[0].Status = "False"
			fresh.Conditions[0].Message = "The replacement computer is waiting for admission."
		}
		if state == "completed before post" {
			waiting = fresh
			waiting.Phase, waiting.Pending = "Pending", "The replacement computer is starting."
		}
		var gets atomic.Int32
		h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
			if r.Method == http.MethodPost {
				writeTestJSON(w, http.StatusOK, waiting)
				return
			}
			if gets.Add(1) > 1 && state != "stale" {
				writeTestJSON(w, http.StatusOK, fresh)
			} else {
				writeTestJSON(w, http.StatusOK, stale)
			}
		}
		h.mustRun(ExitOK, "resume", name, "--wait", "3s")
		out := h.stdout.String()
		if strings.Contains(out, "original-node") || strings.Contains(out, "Attach to it") != (state == "replacement ready" || state == "completed before post") {
			t.Fatalf("stale observation ended resume wait: %s", out)
		}
	}
}

func TestCodexStopResumeWaitsForReplacementReadiness(t *testing.T) {
	h := newHarness(t)
	const operation = "fixture-operation"
	waiting := pendingOn(testSession(name, ""), "CodexStopPending", "Resume is waiting. Work is being saved.")
	waiting.Conditions = append(waiting.Conditions, apiv1.Condition{
		Type: apiv1.ConditionCodexStopWaiting, Status: "True", Message: operation,
	})
	unready := pendingOn(waiting, "AdmissionBlocked", "The replacement computer is waiting for admission.")
	unready.Phase = "Running"
	unready.Conditions = append(unready.Conditions, apiv1.Condition{
		Type: apiv1.ConditionCodexStopWaiting, Status: "False", Reason: "Complete", Message: operation,
	})
	ready := runningOn(unready, "replacement-node")
	ready.Conditions = append(ready.Conditions, unready.Conditions[1])
	var gets atomic.Int32
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method == http.MethodPost {
			writeTestJSON(w, http.StatusAccepted, waiting)
			return
		}
		if gets.Add(1) == 1 {
			writeTestJSON(w, http.StatusOK, unready)
			return
		}
		writeTestJSON(w, http.StatusOK, ready)
	}
	h.mustRun(ExitOK, "resume", name, "--wait", "30s")
	contains(t, "resume", h.stdout.String(), "Running on replacement-node.", "agent-run attach "+name)
	if gets.Load() != 2 {
		t.Fatalf("expected a poll for each PodReady state, got %d", gets.Load())
	}
}
