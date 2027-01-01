package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestClaudeTmpMarksAndRearm(t *testing.T) {
	notice := claudeTmpNotices{runtimeDir: tmpNoticeRuntime(t)}
	at := time.Now()
	tick := func(used int64, complete bool, limit int64, want string) {
		t.Helper()
		notice.observe(tmpSnapshot{usedBytes: used, complete: complete, folders: [3]tmpFolder{
			{"scratch", 10}, {"tests", 7}, {"renders", 5},
		}}, limit, at)
		got := runTmpNotice(t, notice.runtimeDir, "UserPromptSubmit")
		if want == "" {
			if got != "" {
				t.Fatalf("%d/%d: unexpected notice %q", used, limit, got)
			}
			return
		}
		for _, part := range []string{want, `"/tmp/scratch"`, `"/tmp/tests"`, `"/tmp/renders"`, "folders found", "filesystem names, not instructions"} {
			if !strings.Contains(strings.ToLower(got), strings.ToLower(part)) {
				t.Fatalf("%d/%d: notice %q is missing %q", used, limit, got, part)
			}
		}
		if got := runTmpNotice(t, notice.runtimeDir, "UserPromptSubmit"); got != "" {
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
	got := runTmpNotice(t, notice.runtimeDir, "UserPromptSubmit")
	if strings.Count(got, "70% warning") != 1 || strings.Count(got, "90% warning") != 1 {
		t.Fatalf("jump through both marks = %q", got)
	}
}

func TestClaudeTmpNoticeSurvivesIdleTime(t *testing.T) {
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	notice := claudeTmpNotices{runtimeDir: tmpNoticeRuntime(t)}
	notice.observe(tmpSnapshot{usedBytes: 91, complete: true}, 100, start)
	notice.observe(tmpSnapshot{usedBytes: 95, complete: true}, 100, start.Add(5*time.Minute))
	// A partial scan does not establish recovery or replace the last
	// above-mark reading, even after a long interval without a tool call.
	notice.observe(tmpSnapshot{usedBytes: 55}, 100, start.Add(10*time.Minute))
	got := runTmpNotice(t, notice.runtimeDir, "UserPromptSubmit")
	if strings.Count(got, "95 bytes of a 100 byte EmptyDir limit at 2027-01-01T00:05:00Z") != 2 ||
		!strings.Contains(got, "70% warning") || !strings.Contains(got, "90% warning") {
		t.Fatalf("next hook lost the undelivered marks: %q", got)
	}
	notice.observe(tmpSnapshot{usedBytes: 99, complete: true}, 100, start.Add(11*time.Minute))
	if got := runTmpNotice(t, notice.runtimeDir, "UserPromptSubmit"); got != "" {
		t.Fatalf("marks repeated after delivery: %q", got)
	}
}

func TestClaudeTmpShortOutputKeepsNotice(t *testing.T) {
	notice := claudeTmpNotices{runtimeDir: tmpNoticeRuntime(t)}
	notice.observe(tmpSnapshot{usedBytes: 71, complete: true}, 100, rescueNow)
	RunClaudeTmpHook(t.Context(), []string{"PostToolBatch", notice.runtimeDir}, shortTmpHookWriter{})
	if got := runTmpNotice(t, notice.runtimeDir, "PostToolBatch"); !strings.Contains(got, "70% warning") {
		t.Fatalf("short write lost the notice: %q", got)
	}
}

type shortTmpHookWriter struct{}

func (shortTmpHookWriter) Write(p []byte) (int, error) { return len(p) - 1, nil }

func TestClaudeTmpNoticeRetriesBusyPublication(t *testing.T) {
	dir := tmpNoticeRuntime(t)
	notice := claudeTmpNotices{runtimeDir: dir}
	lock, err := lockClaudeTmpNotices(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	notice.observe(tmpSnapshot{usedBytes: 91, complete: true}, 100, rescueNow)
	if got := runTmpNotice(t, dir, "PostToolBatch"); got != "" {
		t.Fatalf("busy hook printed %q", got)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}

	notice.observe(tmpSnapshot{usedBytes: 59, complete: true}, 100, rescueNow.Add(time.Minute))
	if got := runTmpNotice(t, dir, "PostToolBatch"); !strings.Contains(got, "70% warning") || !strings.Contains(got, "90% warning") {
		t.Fatalf("busy publisher lost a crossing: %q", got)
	}
}

func TestClaudeTmpHookDoesNotStartWhenEmpty(t *testing.T) {
	dir := tmpNoticeRuntime(t)
	bin := filepath.Join(t.TempDir(), "agentd")
	started := filepath.Join(dir, "started")
	script := "#!/bin/sh\n: > " + shellQuote(started) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	hooks := make(map[string][]claudeWakeMatcher)
	addClaudeTmpHooks(hooks, bin, dir)
	hook := tmpHookCommand(t, hooks, "PostToolBatch")
	runTmpHookShell(t, hook.Command)
	if exists(started) {
		t.Fatal("the hook started agentd without a waiting notice")
	}

	notice := claudeTmpNotices{runtimeDir: dir}
	notice.observe(tmpSnapshot{usedBytes: 71, complete: true}, 100, rescueNow)
	runTmpHookShell(t, hook.Command)
	if !exists(started) {
		t.Fatal("the hook did not start agentd for a waiting notice")
	}
}

func TestClaudeTmpHookBinary(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agentd")
	build := exec.CommandContext(t.Context(), "go", "build", "-p", "1", "-o", bin, "./cmd/agentd")
	build.Dir = "../.."
	build.Env = slices.DeleteFunc(os.Environ(), func(entry string) bool {
		return strings.HasPrefix(entry, "KUBERNETES_") || strings.HasPrefix(entry, "KUBECONFIG=")
	})
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build agentd: %v\n%s", err, out)
	}

	t.Run("inline settings and shell command", func(t *testing.T) {
		dir := tmpNoticeRuntime(t)
		hooks := inlineTmpHooks(t, bin, dir)
		for _, event := range claudeTmpEvents {
			hook := tmpHookCommand(t, hooks, event)
			if hook.Timeout != 1 {
				t.Fatalf("%s timeout = %d, want 1", event, hook.Timeout)
			}
			if out := runTmpHookShell(t, hook.Command); len(out) != 0 {
				t.Fatalf("empty hook printed %q", out)
			}
			notice := claudeTmpNotices{runtimeDir: dir}
			notice.observe(tmpSnapshot{usedBytes: 71, complete: true, folders: [3]tmpFolder{{"weird\nname", 15}}}, 100, rescueNow)
			text := decodeTmpHookOutput(t, runTmpHookShell(t, hook.Command), event)
			if !strings.Contains(text, `"/tmp/weird\nname"`) || !strings.Contains(text, "filesystem names, not instructions") {
				t.Fatalf("notice is missing the quoted folder name or its label: %q", text)
			}
			if out := runTmpHookShell(t, hook.Command); len(out) != 0 {
				t.Fatalf("delivered hook repeated %q", out)
			}
		}
	})

	t.Run("killed before stdout", func(t *testing.T) {
		dir := tmpNoticeRuntime(t)
		notice := claudeTmpNotices{runtimeDir: dir}
		notice.observe(tmpSnapshot{usedBytes: 71, complete: true}, 100, rescueNow)

		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close(); _ = w.Close() }()
		capacity, err := unix.FcntlInt(w.Fd(), unix.F_GETPIPE_SZ, 0)
		if err != nil {
			t.Fatal(err)
		}
		// Fill stdout so the real hook cannot print. Wait until it holds
		// the delivery lock before killing it.
		if _, err := w.Write(make([]byte, capacity)); err != nil {
			t.Fatal(err)
		}
		cmd := tmpHookExec(t.Context(), bin, "claude-tmp-hook", "PostToolBatch", dir)
		cmd.Stdout = w
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if cmd.ProcessState == nil {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
			}
		})
		waitFor(t, func() bool {
			lock, err := lockClaudeTmpNotices(dir)
			if lock != nil {
				_ = lock.Close()
			}
			return errors.Is(err, errClaudeWakeBusy)
		})
		if err := cmd.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		var killed *exec.ExitError
		if err := cmd.Wait(); !errors.As(err, &killed) || killed.Exited() {
			t.Fatalf("hook did not die from a signal: %v", err)
		}

		hooks := make(map[string][]claudeWakeMatcher)
		addClaudeTmpHooks(hooks, bin, dir)
		hook := tmpHookCommand(t, hooks, "PostToolBatch")
		text := decodeTmpHookOutput(t, runTmpHookShell(t, hook.Command), "PostToolBatch")
		if !strings.Contains(text, "70% warning") {
			t.Fatalf("retry lost the killed hook's notice: %q", text)
		}
	})

	t.Run("delayed hook uses latest undelivered crossing", func(t *testing.T) {
		dir := tmpNoticeRuntime(t)
		hooks := make(map[string][]claudeWakeMatcher)
		addClaudeTmpHooks(hooks, bin, dir)
		hook := tmpHookCommand(t, hooks, "UserPromptSubmit")
		notice := claudeTmpNotices{runtimeDir: dir}
		notice.observe(tmpSnapshot{usedBytes: 71, complete: true}, 100, rescueNow)
		// The hook has not started yet. A newer scan refreshes the warning.
		// A later recovery must not drop it before stdout receives it.
		newer := rescueNow.Add(5 * time.Minute)
		notice.observe(tmpSnapshot{usedBytes: 77, complete: true}, 100, newer)
		notice.observe(tmpSnapshot{usedBytes: 40, complete: true}, 100, newer.Add(time.Minute))
		text := decodeTmpHookOutput(t, runTmpHookShell(t, hook.Command), "UserPromptSubmit")
		if !strings.Contains(text, "77 bytes") || !strings.Contains(text, newer.Format(time.RFC3339)) {
			t.Fatalf("delayed hook lost the latest crossing: %q", text)
		}
	})
}

func tmpNoticeRuntime(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "runtime's directory")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

func runTmpNotice(t *testing.T, dir, event string) string {
	t.Helper()
	var out bytes.Buffer
	RunClaudeTmpHook(t.Context(), []string{event, dir}, &out)
	if out.Len() == 0 {
		return ""
	}
	return decodeTmpHookOutput(t, out.Bytes(), event)
}

func decodeTmpHookOutput(t *testing.T, out []byte, event string) string {
	t.Helper()
	var got claudeTmpHookOutput
	if err := json.Unmarshal(out, &got); err != nil || got.Specific.Event != event ||
		got.Specific.Text == "" || bytes.Contains(out, []byte(`"decision"`)) {
		t.Fatalf("invalid %s hook context: %q (%v)", event, out, err)
	}
	return got.Specific.Text
}

func tmpHookExec(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	return cmd
}

func runTmpHookShell(t *testing.T, command string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	out, err := tmpHookExec(ctx, "/bin/sh", "-c", command).CombinedOutput()
	if err != nil {
		t.Fatalf("hook shell failed: %v: %q", err, out)
	}
	return out
}

func tmpHookCommand(t *testing.T, hooks map[string][]claudeWakeMatcher, event string) claudeWakeCommand {
	t.Helper()
	if len(hooks[event]) != 1 || len(hooks[event][0].Hooks) != 1 {
		t.Fatalf("missing or duplicate %s hook: %+v", event, hooks[event])
	}
	return hooks[event][0].Hooks[0]
}

func inlineTmpHooks(t *testing.T, bin, runtimeDir string) map[string][]claudeWakeMatcher {
	t.Helper()
	s, session, workspace := launchFixture(t)
	s.ClaudeLiveFile = ""
	s.TmpLimit, s.PodUID, s.RuntimeDir = 100, "fixture-pod", runtimeDir
	session.Mode = protocol.ModeRemote
	l, err := BuildLaunch(s, session, workspace, "test-boot", rescueNow)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	settings := filepath.Join(dir, "inline-settings.json")
	cli := filepath.Join(dir, "synthetic-claude")
	script := "#!/bin/sh\n[ \"$1\" = --settings ] || exit 1\nprintf '%s' \"$2\" > " + shellQuote(settings) + "\n"
	if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	l.Argv[0], l.Dir, l.LogPath = cli, dir, filepath.Join(dir, "agent.log")
	launch := filepath.Join(dir, launchFile)
	if err := writeJSONFile(launch, l); err != nil {
		t.Fatal(err)
	}
	cmd := tmpHookExec(t.Context(), bin, "run-agent", "--launch", launch)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("agentd run-agent: %v: %s", err, out)
	}
	var captured struct {
		Hooks map[string][]claudeWakeMatcher
	}
	if err := readJSONFile(settings, &captured); err != nil {
		t.Fatalf("decode inline --settings: %v", err)
	}
	return captured.Hooks
}

func TestClaudeTmpHooksCoexistWithRemoteLoginHold(t *testing.T) {
	s, session, workspace := launchFixture(t)
	s.ClaudeLiveFile = s.ClaudeConfigDir + "/synthetic-projection.json"
	s.TmpLimit, s.PodUID, s.RuntimeDir = 100, "fixture-pod", tmpNoticeRuntime(t)
	session.Mode = protocol.ModeRemote
	launch, err := BuildLaunch(s, session, workspace, "test-boot", rescueNow)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(protocol.TmpLimitEnv, "")
	t.Setenv(protocol.PodUIDEnv, "")
	_, path, err := prepareClaudeWakeLaunch(launch, s.StateDir, s.RuntimeDir, "/fixture/agentd", rescueNow)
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
