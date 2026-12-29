package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/version"
)

var versionLine = regexp.MustCompile(`^agentd \S+ \(commit \S+, go\S+, [a-z0-9]+/[a-z0-9]+\)\n$`)

// noRunner refuses every command, so a test can never start claude or tmux.
type noRunner struct{}

func (noRunner) Run(context.Context, agentd.Cmd) (agentd.Result, error) {
	return agentd.Result{}, &agentd.CmdError{Name: "refused", ExitCode: 127}
}
func (noRunner) LookPath(string) (string, error) { return "", os.ErrNotExist }

func runArgs(args []string, env map[string]string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(""), &stdout, &stderr, func(k string) string { return env[k] }, noRunner{})
	return code, stdout.String(), stderr.String()
}

func TestVersion(t *testing.T) {
	code, out, _ := runArgs([]string{"version"}, nil)
	if code != exitOK || !versionLine.MatchString(out) {
		t.Errorf("version: code %d, out %q", code, out)
	}
	if code, _, _ := runArgs([]string{"version", "x"}, nil); code != exitUsage {
		t.Errorf("version x: code %d", code)
	}
}

func TestWorkspaceStopCommandsRefusePrivateAndUnboundedInput(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"task","model":"claude-opus-5-5","prompt":"p"}`}
	if code, _, errOut := runArgs([]string{"ctl", "stop-workspace"}, env); code != exitFailure || !strings.Contains(errOut, "shared executor") {
		t.Fatalf("private stop: code=%d,err=%q", code, errOut)
	}
	var out, stderr bytes.Buffer
	code := run(context.Background(), []string{"ctl", "rescue", "--stop-agent", "--workspace-stop-proof-stdin"}, strings.NewReader(strings.Repeat("x", (16<<10)+1)), &out, &stderr, func(k string) string { return env[k] }, noRunner{})
	if code != exitFailure || !strings.Contains(stderr.String(), "16 KiB") {
		t.Fatalf("proof input: code=%d,err=%q", code, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(home, ".agentd", "workspace-stop-request.json")); !os.IsNotExist(err) {
		t.Fatal("private stop mutated the workspace")
	}
}

func TestUsage(t *testing.T) {
	if code, _, errOut := runArgs(nil, nil); code != exitUsage || !strings.Contains(errOut, "Usage: agentd") {
		t.Errorf("no args: %d %q", code, errOut)
	}
	if code, _, errOut := runArgs([]string{"fly"}, nil); code != exitUsage || !strings.Contains(errOut, `unknown command "fly"`) {
		t.Errorf("unknown: %d %q", code, errOut)
	}
	if code, out, _ := runArgs([]string{"help"}, nil); code != exitOK || !strings.Contains(out, "render") || !strings.Contains(out, "home-verify") {
		t.Errorf("help: %d %q", code, out)
	}
}

func TestRender(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{
		"HOME":              home,
		"AGENTD_CONFIG_DIR": filepath.Join(home, "cfg"),
		"AGENTD_SESSION":    `{"name":"r-1","repo":"r","agent":"claude","mode":"task","model":"claude-opus-5-5","prompt":"p"}`,
	}
	code, _, errOut := runArgs([]string{"render"}, env)
	if code != exitOK {
		t.Fatalf("render: code %d\n%s", code, errOut)
	}
	if !strings.Contains(errOut, "step=claude-state state=ok") {
		t.Errorf("log lacks the claude-state step:\n%s", errOut)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); err != nil {
		t.Errorf("state file not seeded: %v", err)
	}
}

func TestRenderNeedsSession(t *testing.T) {
	code, _, errOut := runArgs([]string{"render"}, map[string]string{"HOME": t.TempDir()})
	if code != exitFailure || !strings.Contains(errOut, "AGENTD_SESSION is not set") {
		t.Errorf("code %d\n%s", code, errOut)
	}
	code, _, errOut = runArgs([]string{"render"}, map[string]string{"HOME": t.TempDir(), "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"task","model":"opus","prompt":"p"}`})
	if code != exitFailure || !strings.Contains(errOut, "aliases are refused") {
		t.Errorf("alias: code %d\n%s", code, errOut)
	}
}

func TestCtl(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"task","model":"claude-opus-5-5","prompt":"p"}`}
	code, out, errOut := runArgs([]string{"ctl", "status"}, env)
	if code != exitOK || !strings.Contains(out, `"session": "r-1"`) || !strings.Contains(out, `"state": "pending"`) {
		t.Errorf("ctl status: %d %s %s", code, out, errOut)
	}
	// The one-shot status carries the same HOME headroom as the heartbeat, and
	// never the HOME path itself.
	if !strings.Contains(out, `"homeHeadroom": {`) || !strings.Contains(out, `"bytes": {`) || !strings.Contains(out, `"inodes": {`) || strings.Contains(out, home) {
		t.Errorf("ctl status lacks a path-free homeHeadroom: %s", out)
	}
	if code, _, _ := runArgs([]string{"ctl", "status"}, map[string]string{"HOME": home}); code != exitFailure {
		t.Errorf("ctl status without a session: %d", code)
	}
	if code, _, errOut := runArgs([]string{"ctl", "deliver"}, env); code != exitUsage || !strings.Contains(errOut, "--from") {
		t.Errorf("ctl deliver without --from: %d %q", code, errOut)
	}
	if code, _, errOut := runArgs([]string{"ctl", "log", "--tail", "0"}, env); code != exitUsage {
		t.Errorf("ctl log --tail 0: %d %q", code, errOut)
	}
	if code, _, errOut := runArgs([]string{"ctl", "log"}, env); code != exitNoLog || !strings.Contains(errOut, "no log yet") {
		t.Errorf("ctl log with no log: %d %q", code, errOut)
	}
	// Nothing launched yet: the next boot starts fresh, and no agent ran.
	if code, out, errOut := runArgs([]string{"ctl", "prepare-restart"}, env); code != exitOK || !strings.Contains(out, `"resumable": false`) || !strings.Contains(out, `"wasRunning": false`) {
		t.Errorf("ctl prepare-restart: %d %s %s", code, out, errOut)
	}
	if code, out, errOut := runArgs([]string{"ctl", "prepare-restart", "--dry-run"}, env); code != exitOK || !strings.Contains(out, `"resumable": false`) || !strings.Contains(out, `"attached": 0`) || strings.Contains(out, `"wasRunning"`) {
		t.Errorf("ctl prepare-restart --dry-run: %d %s %s", code, out, errOut)
	}
	if code, _, _ := runArgs([]string{"ctl"}, env); code != exitUsage {
		t.Errorf("ctl: %d", code)
	}
	if code, _, _ := runArgs([]string{"ctl", "fly"}, env); code != exitUsage {
		t.Errorf("ctl fly: %d", code)
	}
}

func TestCtlTargetUIDFencePrecedesLogAndDelivery(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "DEV_ENV_POD_UID": "pod-current", "AGENTD_SESSION": `{"sessionUID":"session-current","name":"r-1","repo":"r","agent":"claude","mode":"task","model":"claude-opus-5-5","prompt":"p"}`}
	for _, target := range []struct{ pod, session string }{{"pod-old", "session-current"}, {"pod-current", "session-old"}, {"pod-current", ""}, {"", "session-current"}} {
		for _, action := range []string{"log", "deliver"} {
			args := []string{"ctl", action, "--expected-pod-uid", target.pod, "--expected-session-uid", target.session}
			if action == "deliver" {
				args = append(args, "--from", "coordinator/host")
			}
			var out, stderr bytes.Buffer
			code := run(context.Background(), args, refuseRead{}, &out, &stderr, func(k string) string { return env[k] }, noRunner{})
			if code != exitFailure || out.Len() != 0 || !strings.Contains(stderr.String(), "target identity does not match") {
				t.Fatal("target UID fence did not precede log or message access")
			}
		}
	}
	code, _, errOut := runArgs([]string{"ctl", "log", "--expected-pod-uid", "pod-current", "--expected-session-uid", "session-current"}, env)
	if code != exitNoLog || strings.Contains(errOut, "identity") {
		t.Fatal("current exact UID could not reach normal log handling")
	}
	env["AGENTD_SESSION"] = `{"name":"r-1","repo":"r","agent":"claude","mode":"task","model":"claude-opus-5-5","prompt":"p"}`
	if code, _, _ := runArgs([]string{"ctl", "log"}, env); code != exitNoLog {
		t.Fatal("legacy human log call gained a required UID argument")
	}
}

func TestRunNeedsASession(t *testing.T) {
	if code, _, errOut := runArgs([]string{"run"}, map[string]string{"HOME": t.TempDir()}); code != exitFailure || !strings.Contains(errOut, "AGENTD_SESSION is not set") {
		t.Errorf("run: %d %s", code, errOut)
	}
	if code, _, _ := runArgs([]string{"run", "x"}, nil); code != exitUsage {
		t.Errorf("run x: %d", code)
	}
	if code, _, _ := runArgs([]string{"run-agent"}, nil); code != exitUsage {
		t.Errorf("run-agent: %d", code)
	}
	if code, out, _ := runArgs([]string{"run-agent", "--launch", filepath.Join(t.TempDir(), "none.json")}, nil); code != exitFailure || !strings.Contains(out, "run-agent") {
		t.Errorf("run-agent missing launch: %d %q", code, out)
	}
}

func TestCtlRescueWithNoRepos(t *testing.T) {
	home := t.TempDir()
	code, out, errOut := runArgs([]string{"ctl", "rescue"}, map[string]string{"HOME": home})
	if code != exitOK || !strings.Contains(out, `"ok": true`) || !strings.Contains(out, `"cleanAndPushed": true`) || !strings.Contains(out, `"volumeEmpty": true`) || strings.Contains(out, `"agent"`) {
		t.Errorf("ctl rescue: %d %s %s", code, out, errOut)
	}
	// --stop-agent reports what it stopped: here, nothing.
	code, out, errOut = runArgs([]string{"ctl", "rescue", "--stop-agent"}, map[string]string{"HOME": home})
	if code != exitOK || !strings.Contains(out, `"wasRunning": false`) || !strings.Contains(out, `"running": false`) {
		t.Errorf("ctl rescue --stop-agent: %d %s %s", code, out, errOut)
	}
	for _, args := range [][]string{{"ctl"}, {"ctl", "rescue", "--force"}, {"ctl", "status", "--stop-agent"}, {"ctl", "rescue", "--stop-agent", "x"}} {
		if code, _, _ := runArgs(args, map[string]string{"HOME": home}); code != exitUsage {
			t.Errorf("%q: exit %d, want usage", args, code)
		}
	}
}

// hold starts nothing and writes nothing, and ends with its context (D-55).
func TestHold(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"task","model":"claude-opus-5-5","prompt":"p"}`}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	var stdout, stderr bytes.Buffer
	go func() {
		done <- run(ctx, []string{"hold"}, strings.NewReader(""), &stdout, &stderr, func(k string) string { return env[k] }, noRunner{})
	}()
	cancel()
	if code := <-done; code != exitOK {
		t.Errorf("hold: exit %d\n%s", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "session=r-1") || !strings.Contains(stderr.String(), "no agent starts") {
		t.Errorf("hold's log:\n%s", stderr.String())
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) > 0 {
		t.Errorf("hold wrote to the volume: %v %v", entries, err)
	}
	if code, _, _ := runArgs([]string{"hold", "x"}, env); code != exitUsage {
		t.Errorf("hold x: %d", code)
	}
}

// ctl login is for remote sessions only and takes url, code or status; the
// code is read from stdin and never echoed (Story110 T03).
func TestCtlLogin(t *testing.T) {
	home := t.TempDir()
	task := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"task","model":"claude-opus-5-5","prompt":"p"}`}
	remote := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"remote","model":"claude-haiku-4-5"}`}
	for _, args := range [][]string{{"ctl", "login"}, {"ctl", "login", "token"}, {"ctl", "login", "url", "extra"}} {
		if code, _, errOut := runArgs(args, remote); code != exitUsage || !strings.Contains(errOut, "usage: ctl login") {
			t.Errorf("%v: %d %q", args, code, errOut)
		}
	}
	if code, out, _ := runArgs([]string{"ctl", "login", "status"}, task); code != exitOK || out != "not a remote session\n" {
		t.Errorf("status on a task session: %d %q", code, out)
	}
	if code, _, errOut := runArgs([]string{"ctl", "login", "url"}, task); code != exitFailure || !strings.Contains(errOut, "remote sessions") {
		t.Errorf("url on a task session: %d %q", code, errOut)
	}
	if code, _, errOut := runArgs([]string{"ctl", "login", "code"}, task); code != exitFailure || strings.Contains(errOut, "canary") {
		t.Errorf("code on a task session: %d %q", code, errOut)
	}
}

// ctl codex-pair takes no arguments and is for a Codex --interactive session
// only. A refusal prints nothing on stdout (Story110 T17).
func TestCtlCodexPair(t *testing.T) {
	home := t.TempDir()
	claudeRemote := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"remote","model":"claude-haiku-4-5"}`}
	codexTask := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"codex","mode":"remote","model":"gpt-6-luna"}`}
	if code, out, errOut := runArgs([]string{"ctl", "codex-pair", "extra"}, codexTask); code != exitUsage || out != "" || !strings.Contains(errOut, "usage: ctl codex-pair") {
		t.Errorf("extra argument: %d %q %q", code, out, errOut)
	}
	if code, out, errOut := runArgs([]string{"ctl", "codex-pair"}, claudeRemote); code != exitFailure || out != "" || !strings.Contains(errOut, "codex --interactive") {
		t.Errorf("a claude session: %d %q %q", code, out, errOut)
	}
	// A codex remote session with no keeper login has no code to give.
	if code, out, errOut := runArgs([]string{"ctl", "codex-pair"}, codexTask); code != exitFailure || out != "" || !strings.Contains(errOut, "codex-pair") {
		t.Errorf("no login: %d %q %q", code, out, errOut)
	}
}

func TestPortalConversationCtlIdentityAndUnavailable(t *testing.T) {
	env := map[string]string{"HOME": t.TempDir(), "DEV_ENV_POD_UID": "fixture-pod", "AGENTD_SESSION": `{"sessionUID":"fixture-session","name":"fixture-agent","repo":"dev-env","agent":"claude","mode":"local","model":"claude-opus-5-5"}`}
	code, out, _ := runArgs([]string{"ctl", "portal-conversation", "--expected-session-uid", "wrong", "--expected-pod-uid", "fixture-pod"}, env)
	if code != exitFailure || out != "" {
		t.Fatal("wrong session returned content")
	}
	code, out, _ = runArgs([]string{"ctl", "portal-conversation", "--expected-session-uid", "fixture-session", "--expected-pod-uid", "wrong"}, env)
	if code != exitFailure || out != "" {
		t.Fatal("wrong pod returned content")
	}
	code, out, _ = runArgs([]string{"ctl", "portal-conversation", "--expected-session-uid", "fixture-session", "--expected-pod-uid", "fixture-pod"}, env)
	if code != exitOK || !strings.Contains(out, `"state":"unavailable"`) {
		t.Fatal("unregistered session did not return typed unavailable")
	}
}

func TestPortalConversationCtlBoundSyntheticClaude(t *testing.T) {
	home := t.TempDir()
	id := "12345678-1234-1234-1234-123456789abc"
	worktree := filepath.Join(home, "work", "fixture-agent")
	state := filepath.Join(home, ".agentd")
	if os.MkdirAll(state, 0700) != nil {
		t.Fatal("state fixture")
	}
	launch := agentd.Launch{Session: "fixture-agent", SessionUID: "fixture-session", PodUID: "fixture-pod", Provider: protocol.AgentClaude, Dir: worktree, ConversationID: id, BootID: "fixture-boot", TUI: true, CreatedAt: time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)}
	raw, err := json.Marshal(launch)
	if err != nil {
		t.Fatal("launch fixture")
	}
	if os.WriteFile(filepath.Join(state, "launch.json"), raw, 0600) != nil || os.WriteFile(filepath.Join(state, "boot.json"), []byte(`{"bootId":"fixture-boot"}`), 0600) != nil {
		t.Fatal("state write")
	}
	key := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '-'
	}, worktree)
	dir := filepath.Join(home, ".claude", "projects", key)
	if os.MkdirAll(dir, 0700) != nil {
		t.Fatal("synthetic project")
	}
	transcript := fmt.Sprintf(`{"type":"user","version":"2.1.296","sessionId":%q,"cwd":%q,"uuid":"u1","timestamp":"2026-10-27T11:00:00Z","message":{"role":"user","content":"synthetic visible"}}`+"\n", id, worktree)
	for i := 0; i < 11; i++ {
		transcript += fmt.Sprintf(`{"type":"user","version":"2.1.296","sessionId":%q,"cwd":%q,"uuid":%q,"timestamp":"2026-10-27T11:00:00Z","message":{"role":"user","content":%q}}`+"\n", id, worktree, fmt.Sprintf("u%d", i+2), strings.Repeat("&", 4096))
	}
	if os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(transcript), 0600) != nil {
		t.Fatal("synthetic transcript")
	}
	env := map[string]string{"HOME": home, "DEV_ENV_POD_UID": "fixture-pod", "AGENTD_SESSION": `{"sessionUID":"fixture-session","name":"fixture-agent","repo":"dev-env","agent":"claude","mode":"local","model":"claude-opus-5-5"}`}
	code, out, _ := runArgs([]string{"ctl", "portal-conversation", "--expected-session-uid", "fixture-session", "--expected-pod-uid", "fixture-pod"}, env)
	var result protocol.PortalConversation
	if code != exitOK || json.Unmarshal([]byte(out), &result) != nil || result.State != "partial" || len(result.Turns) != 12 || result.Turns[0].Text != "synthetic visible" || len(out) <= 256<<10 || result.Turns[11].Text != strings.Repeat("&", 4096) {
		t.Fatal("bound CLI did not project its synthetic conversation")
	}
}

func TestPortalConversationCtlCodexChannelPrivacy(t *testing.T) {
	home := t.TempDir()
	id := "12345678-1234-1234-1234-123456789abc"
	worktree := filepath.Join(home, "work", "fixture-agent")
	state := filepath.Join(home, ".agentd")
	now := time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC)
	launch := agentd.Launch{Session: "fixture-agent", SessionUID: "fixture-session", PodUID: "fixture-pod", Provider: protocol.AgentCodex, Dir: worktree, ConversationID: id, BootID: "fixture-boot", TUI: true, NativeThreadConfirmed: true, CreatedAt: now, Env: []string{"CODEX_HOME=" + filepath.Join(home, ".codex")}}
	raw, err := json.Marshal(launch)
	if err != nil || os.MkdirAll(state, 0700) != nil || os.WriteFile(filepath.Join(state, "launch.json"), raw, 0600) != nil || os.WriteFile(filepath.Join(state, "boot.json"), []byte(`{"bootId":"fixture-boot"}`), 0600) != nil {
		t.Fatal("state fixture")
	}
	dir := filepath.Join(home, ".codex", "sessions", "2026", "10", "27")
	if os.MkdirAll(dir, 0700) != nil {
		t.Fatal("directory fixture")
	}
	data := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cli_version":"0.160.1","cwd":%q}}`+"\n", id, worktree)
	for i, channel := range []string{"final", "analysis", "unknown", ""} {
		field := ""
		if channel != "" {
			field = fmt.Sprintf(`,"channel":%q`, channel)
		}
		data += fmt.Sprintf(`{"type":"response_item","timestamp":"2026-10-27T11:00:00Z","payload":{"type":"message","id":%q,"role":"assistant"%s,"content":[{"type":"output_text","text":%q}]}}`+"\n", fmt.Sprintf("i%d", i), field, []string{"visible", "PRIVATE-ANALYSIS", "PRIVATE-UNKNOWN", "PRIVATE-MISSING"}[i])
	}
	if os.WriteFile(filepath.Join(dir, "rollout-2026-10-27T12-00-00-"+id+".jsonl"), []byte(data), 0600) != nil {
		t.Fatal("fixture transcript")
	}
	env := map[string]string{"HOME": home, "DEV_ENV_POD_UID": "fixture-pod", "AGENTD_SESSION": `{"sessionUID":"fixture-session","name":"fixture-agent","repo":"dev-env","agent":"codex","mode":"local","model":"gpt-6-astra"}`}
	code, out, _ := runArgs([]string{"ctl", "portal-conversation", "--expected-session-uid", "fixture-session", "--expected-pod-uid", "fixture-pod"}, env)
	var got protocol.PortalConversation
	if code != exitOK || json.Unmarshal([]byte(out), &got) != nil || len(got.Turns) != 1 || got.Turns[0].Text != "visible" || strings.Contains(out, "PRIVATE-") {
		t.Fatal("channel privacy failed")
	}
}

// ctl thread-status (DESIGN-057 section 11) answers every refusal with one
// decodable thread-launch.v1 line and that outcome's exit code; only a usage
// error prints nothing on stdout. It takes no handoff, model, name or wait.
func TestCtlThreadStatus(t *testing.T) {
	home := t.TempDir()
	const thread = "0199a000-0000-7000-8000-000000000002"
	claudeRemote := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"remote","model":"claude-haiku-4-5"}`}
	codexHost := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"codex","mode":"remote","model":"gpt-6-luna"}`}
	for name, args := range map[string][]string{
		"extra argument": {"ctl", "thread-status", "--thread", thread, "extra"},
		"launch flag":    {"ctl", "thread-status", "--thread", thread, "--model", "gpt-6-luna"},
		"handoff flag":   {"ctl", "thread-status", "--thread", thread, "--handoff", "x"},
		"wait flag":      {"ctl", "thread-status", "--thread", thread, "--wait", "1m"},
	} {
		if code, out, errOut := runArgs(args, codexHost); code != exitUsage || out != "" || !strings.Contains(errOut, "usage: ctl thread-status") {
			t.Errorf("%s: %d %q %q", name, code, out, errOut)
		}
	}
	for name, tc := range map[string]struct {
		env    map[string]string
		thread string
		code   string
	}{
		"claude host":   {claudeRemote, thread, "not_codex_host"},
		"no thread":     {codexHost, "", "invalid_input"},
		"bad thread id": {codexHost, "t-1", "invalid_input"},
	} {
		code, out, _ := runArgs([]string{"ctl", "thread-status", "--thread", tc.thread}, tc.env)
		r, err := apiv1.DecodeThreadLaunch([]byte(out))
		if err != nil || code != exitFailure || r.Outcome != apiv1.ThreadFailed || r.Error.Code != tc.code || r.ThreadID != "" {
			t.Errorf("%s: %d %v %q", name, code, err, out)
		}
	}
}

// ctl thread-start (DESIGN-057) answers every refusal with one decodable
// thread-launch.v1 line and that outcome's exit code; only a usage error
// prints nothing on stdout.
func TestCtlThreadStart(t *testing.T) {
	home := t.TempDir()
	claudeRemote := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"claude","mode":"remote","model":"claude-haiku-4-5"}`}
	codexHost := map[string]string{"HOME": home, "AGENTD_SESSION": `{"name":"r-1","repo":"r","agent":"codex","mode":"remote","model":"gpt-6-luna"}`}
	flags := []string{"ctl", "thread-start", "--model", "gpt-6-luna", "--effort", "high", "--name", "t-1"}
	if code, out, errOut := runArgs(append(flags, "extra"), codexHost); code != exitUsage || out != "" || !strings.Contains(errOut, "usage: ctl thread-start") {
		t.Errorf("extra argument: %d %q %q", code, out, errOut)
	}
	for name, tc := range map[string]struct {
		env  map[string]string
		code string
	}{
		"claude host":   {claudeRemote, "not_codex_host"},
		"empty handoff": {codexHost, "invalid_input"},
	} {
		code, out, _ := runArgs(flags, tc.env)
		r, err := apiv1.DecodeThreadLaunch([]byte(out))
		if err != nil || code != exitFailure || r.Outcome != apiv1.ThreadFailed || r.Error.Code != tc.code {
			t.Errorf("%s: %d %v %q", name, code, err, out)
		}
	}
}

func TestCtlThreadTitle(t *testing.T) {
	const id = "0199a000-0000-7000-8000-000000000002"
	env := map[string]string{"HOME": t.TempDir(), "AGENTD_SESSION": `{"sessionUID":"fixture-session","name":"r-1","repo":"r","agent":"codex","mode":"remote","model":"gpt-6-luna"}`}
	for _, tc := range []struct {
		id, title, uid, refusal string
	}{
		{id, "line\nbreak", "fixture-session", "invalid_input"},
		{"partial-id", "Task", "fixture-session", "invalid_input"},
		{id, "Task", "wrong-session", "thread_target_changed"},
	} {
		code, out, errOut := runArgs([]string{"ctl", "thread-title", "--host", "r-1", "--thread", tc.id, "--title", tc.title,
			"--expected-session-uid", tc.uid}, env)
		var r apiv1.ThreadTitleResult
		if json.Unmarshal([]byte(out), &r) != nil || code != exitFailure || errOut != "" ||
			r.Code != tc.refusal || r.Host != "r-1" || r.ThreadID != tc.id || r.Title != "" {
			t.Errorf("refusal %q: %d %q %q", tc.refusal, code, out, errOut)
		}
	}
}

func TestCodexStopVersionJSONIsOptIn(t *testing.T) {
	runVersion := func(args ...string) (int, string, string) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, strings.NewReader(""), &stdout, &stderr, func(string) string {
			t.Fatal("version read settings")
			return ""
		}, noRunner{})
		return code, stdout.String(), stderr.String()
	}

	plain := version.Get().String("agentd") + "\n"
	for _, args := range [][]string{{"version"}, {"--version"}} {
		code, out, stderr := runVersion(args...)
		if code != exitOK || out != plain || stderr != "" {
			t.Fatalf("plain version changed: code=%d out=%q stderr=%q", code, out, stderr)
		}
	}
	code, out, stderr := runVersion("version", "--format=json")
	got, err := protocol.ParseCodexStopVersion([]byte(out))
	if code != exitOK || stderr != "" || err != nil || got.Version != version.Get().Version || got.CodexStopRecovery != 1 {
		t.Fatalf("version JSON: code=%d answer=%q stderr=%q err=%v", code, out, stderr, err)
	}
	code, out, _ = runArgs([]string{"version", "--format=json", "rescue"}, nil)
	if code != exitUsage || out != "" {
		t.Fatalf("version JSON accepted extra argument: code=%d answer=%q", code, out)
	}
}

func TestClaudeWakeUsageIsNonWaking(t *testing.T) {
	for _, args := range [][]string{
		{"claude-wake-hook"},
		{"claude-wake-hook", "--help"},
		{"claude-wake-hook", "--state-dir", t.TempDir(), "--unexpected", "fixture"},
	} {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), args, strings.NewReader("{}"), &stdout, &stderr, os.Getenv, nil)
		if code == exitUsage || code == exitOK || stdout.Len() != 0 || stderr.Len() != 0 {
			t.Errorf("malformed hook command returned %d or emitted hook text", code)
		}
	}
}
