package agentrun

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestShowClaudeLoginStateTextAndStrictRead(t *testing.T) {
	h := newHarness(t)
	s := testSession("claude-fixture", "Running")
	s.Agent = protocol.AgentClaude
	s.AgentStatus = &apiv1.AgentStatus{State: protocol.AgentBusy, LastHeartbeat: &testNow}
	stamp := func(age time.Duration) protocol.ClaudeAuthTimestamp {
		return protocol.ClaudeAuthTimestamp(testNow.Add(-age).Format(time.RFC3339Nano))
	}
	state := &protocol.ClaudeLoginState{
		Subagents: &protocol.ClaudeLoginSubagents{
			ObservedAt: stamp(8 * time.Minute), Stopped: 1, Answered: 2, UnknownState: 1,
			BeforeStart: 1, Interrupted: 2, NoID: 1, RejectedRequests: 6,
		},
		Rejection: &protocol.ClaudeLoginRejection{ObservedAt: stamp(time.Second), Since: stamp(42 * time.Second)},
		Wake:      &protocol.ClaudeLoginWake{ObservedAt: stamp(2 * time.Minute), State: protocol.ClaudeWakeUncertain},
		LastHold:  &protocol.ClaudeLoginHold{ObservedAt: stamp(15 * time.Minute), Outcome: "reached-limit"},
	}
	h.api.handle = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		view := s
		if r.URL.Query().Get(apiv1.ClaudeLoginStateQuery) == apiv1.ClaudeLoginStateV1 {
			view.ClaudeLoginState = state
		}
		writeTestJSON(w, http.StatusOK, view)
	}

	h.mustRun(ExitOK, "show", s.Name)
	out := h.stdout.String()
	contains(t, "login state", out, "login changing over", "rejection standing for 42s (observed 1s ago)",
		"1 stopped, 2 answered, 1 unknown (observed 8m ago, stale)", "1 before-start, 2 interrupted, 1 no-id, 0 unknown",
		"incomplete (observed 8m ago, stale)", "6 (observed 8m ago, stale)", "uncertain (observed 2m ago)",
		"reached limit (observed 15m ago, stale)")
	if strings.Contains(out, "login-required") || strings.Contains(out, "login required") {
		t.Fatal("a routine gap was shown as requiring a login")
	}
	h.mustRun(ExitOK, "show", s.Name, "--json", "--once")
	if strings.Contains(h.stdout.String(), "claudeLoginState") {
		t.Fatal("strict show requested the text view")
	}

	state.Rejection = &protocol.ClaudeLoginRejection{ObservedAt: stamp(8 * time.Minute), Since: stamp(9 * time.Minute)}
	h.mustRun(ExitOK, "show", s.Name)
	out = h.stdout.String()
	contains(t, "old rejection", out, "rejection had stood for 1m (observed 8m ago, stale)")
	if strings.Contains(out, "login changing over") {
		t.Fatal("an old rejection was shown as a current login change")
	}
}

func TestShowClaudeProjectedLoginChangingOver(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    string
		forbid  string
	}{
		{"refreshing: waiting for the keeper's next generation", "login changing over", "login-required"},
		{"login-required: waiting for a projection", "login-required", "login changing over"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			h := newHarness(t)
			s := testSession("claude-fixture", "Pending")
			s.Agent = protocol.AgentClaude
			s.RemoteControl = &apiv1.RemoteControl{State: protocol.RemoteLoginRequired}
			s.AgentStatus = &apiv1.AgentStatus{State: protocol.AgentLoginRequired, Message: tc.message, LastHeartbeat: &testNow}
			h.api.handle = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
				writeTestJSON(w, http.StatusOK, s)
			}
			h.mustRun(ExitOK, "show", s.Name)
			out := h.stdout.String()
			if !strings.Contains(out, tc.want) || strings.Contains(out, tc.forbid) {
				t.Fatalf("unexpected login text:\n%s", out)
			}
		})
	}
}
