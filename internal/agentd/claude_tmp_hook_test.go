package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestClaudeTmpMarksAndRearm(t *testing.T) {
	var notice claudeTmpNotices
	at := time.Now()
	tick := func(used int64, complete bool, limit int64, want string) {
		t.Helper()
		notice.observe(tmpSnapshot{usedBytes: used, complete: complete, folders: [3]tmpFolder{
			{"scratch", 10}, {"tests", 7}, {"renders", 5},
		}}, limit, at)
		got := notice.take()
		if want == "" {
			if got != "" {
				t.Fatalf("%d/%d: unexpected notice %q", used, limit, got)
			}
			return
		}
		for _, part := range []string{want, "/tmp/scratch", "/tmp/tests", "/tmp/renders", "move scratch files", "delete files you own"} {
			if !strings.Contains(strings.ToLower(got), strings.ToLower(part)) {
				t.Fatalf("%d/%d: notice %q is missing %q", used, limit, got, part)
			}
		}
		if got := notice.take(); got != "" {
			t.Fatalf("notice was delivered twice: %q", got)
		}
	}
	tick(99, true, 0, "")
	tick(69, true, 100, "")
	tick(70, true, 100, "70% warning mark. Allocated 70 bytes of a 100 byte")
	tick(75, true, 100, "")
	tick(90, false, 100, "90% warning mark. Allocated at least 90 bytes of a 100 byte")
	tick(99, true, 100, "")
	tick(50, false, 100, "")
	tick(95, true, 100, "")
	tick(60, true, 100, "")
	tick(92, true, 100, "")
	tick(59, true, 100, "")
	tick(91, true, 100, "70% warning")
	notice.observe(tmpSnapshot{usedBytes: 59, complete: true}, 100, at)
	notice.observe(tmpSnapshot{usedBytes: 91, complete: true}, 100, at)
	got := notice.take()
	if strings.Count(got, "70% warning") != 1 || strings.Count(got, "90% warning") != 1 {
		t.Fatalf("jump through both marks = %q", got)
	}
}

func TestClaudeTmpNoticeSurvivesIdleTime(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	var notice claudeTmpNotices
	notice.observe(tmpSnapshot{usedBytes: 91, complete: true}, 100, start)
	notice.observe(tmpSnapshot{usedBytes: 95, complete: true}, 100, start.Add(5*time.Minute))
	// A partial scan does not establish recovery or replace the last
	// above-mark reading, even after a long interval without a tool call.
	notice.observe(tmpSnapshot{usedBytes: 55}, 100, start.Add(10*time.Minute))
	got := notice.take()
	if strings.Count(got, "95 bytes of a 100 byte EmptyDir limit at 2027-01-01T00:05:00Z") != 2 ||
		!strings.Contains(got, "70% warning") || !strings.Contains(got, "90% warning") {
		t.Fatalf("next hook lost the undelivered marks: %q", got)
	}
	notice.observe(tmpSnapshot{usedBytes: 99, complete: true}, 100, start.Add(11*time.Minute))
	if got := notice.take(); got != "" {
		t.Fatalf("marks repeated after delivery: %q", got)
	}
}

func TestClaudeTmpHookReturnsOnlyAdditionalContext(t *testing.T) {
	pod := t.TempDir() // Hash input only. The socket has no filesystem path.
	t.Setenv(protocol.PodUIDEnv, pod)
	t.Setenv(protocol.TmpLimitEnv, "100")
	env := func(key string) string { return os.Getenv(key) }

	hooks := make(map[string][]claudeWakeMatcher)
	addClaudeTmpHooks(hooks, "/fixture/agentd")
	for _, event := range claudeTmpEvents {
		if len(hooks[event]) != 1 || len(hooks[event][0].Hooks) != 1 {
			t.Fatalf("missing %s hook", event)
		}
		h := hooks[event][0].Hooks[0]
		if h.Timeout != 1 || !strings.Contains(h.Command, "claude-tmp-hook") || !strings.HasSuffix(h.Command, "exit 0") {
			t.Fatalf("hook is not bounded and fail-open: %+v", h)
		}
	}

	var notice claudeTmpNotices
	now := time.Now()
	notice.observe(tmpSnapshot{usedBytes: 71, complete: true, folders: [3]tmpFolder{{"weird\nname", 15}}}, 100, now)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if !notice.listen(ctx, pod) {
		t.Fatal("notice endpoint did not start")
	}
	var out bytes.Buffer
	RunClaudeTmpHook(t.Context(), []string{"PostToolBatch"}, &out, env)
	var got claudeTmpHookOutput
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.Specific.Event != "PostToolBatch" ||
		!strings.Contains(got.Specific.Text, `"/tmp/weird\nname"`) || strings.Contains(out.String(), "decision") {
		t.Fatalf("invalid hook output: %s (%v)", out.Bytes(), err)
	}
	out.Reset()
	RunClaudeTmpHook(t.Context(), []string{"UserPromptSubmit"}, &out, env)
	if out.Len() != 0 {
		t.Fatalf("hook repeated the notice: %s", out.String())
	}
	t.Setenv(protocol.TmpLimitEnv, "")
	hooks = make(map[string][]claudeWakeMatcher)
	addClaudeTmpHooks(hooks, "/fixture/agentd")
	if len(hooks) != 0 {
		t.Fatal("unknown limit got hooks")
	}
}

func TestClaudeTmpHookSilentWhenUnavailableOrSlow(t *testing.T) {
	pod := t.TempDir()
	env := func(string) string { return pod }
	var out bytes.Buffer
	RunClaudeTmpHook(t.Context(), []string{"PostToolBatch"}, &out, env)
	if out.Len() != 0 {
		t.Fatalf("unavailable hook printed %q", out.String())
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: claudeTmpSocket(pod), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	started := time.Now()
	RunClaudeTmpHook(t.Context(), []string{"PostToolBatch"}, &out, env)
	if out.Len() != 0 || time.Since(started) >= time.Second {
		t.Fatalf("slow hook failed to return silently within its budget: %q", out.String())
	}
}

func TestClaudeTmpHooksCoexistWithRemoteLoginHold(t *testing.T) {
	s, session, workspace := launchFixture(t)
	s.ClaudeLiveFile = s.ClaudeConfigDir + "/synthetic-projection.json"
	session.Mode = protocol.ModeRemote
	launch, err := BuildLaunch(s, session, workspace, "test-boot", rescueNow)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(protocol.TmpLimitEnv, "100")
	t.Setenv(protocol.PodUIDEnv, "fixture-pod")
	_, path, err := prepareClaudeWakeLaunch(launch, s.StateDir, t.TempDir(), "/fixture/agentd", rescueNow)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Hooks map[string][]claudeWakeMatcher
	}
	if err := readJSONFile(path, &saved); err != nil {
		t.Fatal(err)
	}
	for _, event := range claudeTmpEvents {
		hooks := saved.Hooks[event]
		if len(hooks) != 2 || !strings.Contains(hooks[0].Hooks[0].Command, "claude-hold-hook") ||
			!strings.Contains(hooks[1].Hooks[0].Command, "claude-tmp-hook") {
			t.Fatalf("%s remote hooks = %+v", event, hooks)
		}
	}
}
