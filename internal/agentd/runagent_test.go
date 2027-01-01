package agentd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// streamLines is what `claude -p --output-format stream-json --verbose` prints
// for a short task.
const streamLines = `{"type":"system","subtype":"init","session_id":"conv-1","model":"claude-opus-5-5","tools":["Bash"]}
{"type":"assistant","message":{"content":[{"type":"text","text":"Looking at the README."},{"type":"tool_use","name":"Bash","input":{"command":"git   status\n--short"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","content":"ok"}]}}
not json at all
{"type":"result","subtype":"success","is_error":false,"num_turns":3,"result":"Done.","session_id":"conv-1","total_cost_usd":0.0123,"usage":{"input_tokens":100,"output_tokens":20,"cache_read_input_tokens":5000,"cache_creation_input_tokens":300}}
`

// fakeCLI writes a shell script that stands in for the claude CLI's real
// start. A summoned task's model pre-flight turns (OP791) are answered in
// process: fakeCLI installs a stand-in for preflightTurn that accepts every
// model, so no turn is a process on a real timer and no test depends on how
// fast one starts (ruling 3 of story 791 fix round 1). A test that needs
// other answers installs its own after this (installStandIn). The test's
// environment loses every KUBERNETES_* variable and points KUBECONFIG at a
// missing file, so the stand-in cannot reach a cluster (item 782 comment
// 7521).
func fakeCLI(t *testing.T, dir, body string) string {
	t.Helper()
	scrubClusterEnv(t)
	restore := preflightTurn
	t.Cleanup(func() { preflightTurn = restore })
	preflightTurn = func(Launch, string, time.Duration, <-chan os.Signal) preflightOutcome {
		return preflightOutcome{Answered: true, Gone: true}
	}
	p := filepath.Join(dir, "fake-claude")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeLaunch(t *testing.T, s Settings, l Launch) string {
	t.Helper()
	path := s.statePath(launchFile)
	if err := writeJSONFile(path, l); err != nil {
		t.Fatal(err)
	}
	return path
}

// syncBuffer is a pane the test can read while run-agent writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func TestRunAgentTask(t *testing.T) {
	s := testSettings(t, t.TempDir())
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "lines.jsonl"), streamLines)

	// The fake CLI checks its environment and stdin, then prints the stream.
	cli := fakeCLI(t, dir, `
[ -f "`+filepath.Join(s.StateDir, initialUsageDir, "intent.json")+`" ] || exit 5
read -r prompt
[ "$prompt" = "fix the docs" ] || { echo "bad prompt: $prompt" >&2; exit 9; }
[ -z "$ANTHROPIC_API_KEY" ] || { echo "metered key leaked" >&2; exit 8; }
[ -z "$GH_TOKEN" ] || { echo "a stale GH_TOKEN reached the CLI" >&2; exit 7; }
[ "$CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX" = "dev-env" ] || exit 6
echo "a warning on stderr" >&2
cat "`+filepath.Join(dir, "lines.jsonl")+`"
exit 0`)
	t.Setenv("ANTHROPIC_API_KEY", "metered")
	t.Setenv("GH_TOKEN", "stale")
	l := Launch{
		Session: "s-1", Argv: []string{cli, "-p"}, Prompt: "fix the docs\n", Dir: dir,
		Env: []string{"CLAUDE_REMOTE_CONTROL_SESSION_NAME_PREFIX=dev-env"}, Unset: unsetForAgent,
		LogPath: filepath.Join(s.WorkDir(), "s-1.log"), EventsPath: s.statePath(eventsFile), ConversationID: "conv-1", BootID: "b1",
	}
	if err := os.MkdirAll(s.WorkDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := bindInitialUsage(&l, protocol.Session{SessionUID: "original-session", Agent: protocol.AgentClaude, Mode: protocol.ModeTask, Model: "claude-opus-5-5"}, "original-pod"); err != nil {
		t.Fatal(err)
	}
	pane := &syncBuffer{}
	code := RunAgent(writeLaunch(t, s, l), pane, make(chan os.Signal), time.Second)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, pane.String())
	}

	out := pane.String()
	for _, want := range []string{
		"[agentd] task s-1 started",
		"[agentd] claude session conv-1, CLI-reported model claude-opus-5-5; actual model Unknown",
		"Looking at the README.",
		"-> Bash: git status --short",
		"not json at all",
		"a warning on stderr",
		"[agentd] result success after 3 turns, initial invocation cost 0.0123 USD (CLI equivalent estimate)",
		"TASK-EXIT:0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("pane lacks %q:\n%s", want, out)
		}
	}
	if log, _ := os.ReadFile(l.LogPath); string(log) != out {
		t.Errorf("the log differs from the pane:\n%s", log)
	}
	if ev, _ := os.ReadFile(l.EventsPath); strings.Count(string(ev), "\n") != 5 || strings.Contains(string(ev), "a warning on stderr") || !strings.Contains(string(ev), `"total_cost_usd":0.0123`) {
		t.Errorf("events file:\n%s", ev)
	}
	var res taskResult
	if err := readJSONFile(s.statePath(resultFile), &res); err != nil {
		t.Fatal(err)
	}
	want := protocol.Usage{CostUSD: 0.0123, InputTokens: 100, OutputTokens: 20, CacheReadInputTokens: 5000, CacheCreationInputTokens: 300}
	if res.ExitCode != 0 || res.Subtype != "success" || res.NumTurns != 3 || res.Usage == nil || *res.Usage != want || res.ConversationID != "conv-1" {
		t.Errorf("result = %+v usage %+v", res, res.Usage)
	}
	if res.UsageObservation == nil || res.UsageObservation.Validate() != nil || res.UsageObservation.Source != *l.UsageSource || res.UsageObservation.Cost.Amount != "0.0123" || res.UsageObservation.ActualModelState != "Unknown" {
		t.Fatal("original source/observed estimate lost", res.UsageObservation)
	}
	before, _ := os.ReadFile(s.statePath(resultFile))
	if code := RunAgent(s.statePath(launchFile), &syncBuffer{}, make(chan os.Signal), time.Second); code != 1 {
		t.Fatal("initial task executed twice", code)
	}
	after, _ := os.ReadFile(s.statePath(resultFile))
	if !bytes.Equal(before, after) {
		t.Fatal("original initial result replaced")
	}
	if fileExists(s.statePath(pidFile)) {
		t.Error("pid file left after exit")
	}
}

func TestRunAgentClaudeModelFallback(t *testing.T) {
	const requested = "claude-opus-5-6"
	const fallback = "claude-opus-5-5"
	const assistantNotice = "[agentd] assistant model claude-opus-5-5 (requested claude-opus-5-6)\n"
	for _, tc := range []struct {
		name, event, answered, want string
		legacy                      bool
	}{
		{
			name:     "access fallback with display names",
			event:    `{"type":"system","subtype":"informational","level":"warning","content":"Switched to Opus 5.5 because Opus 5.6 is not available"}`,
			answered: fallback,
			want:     "[agentd] model fallback Opus 5.6 -> Opus 5.5 (model unavailable)\n" + assistantNotice,
		},
		{
			name:     "access fallback with full IDs",
			event:    `{"type":"system","subtype":"informational","level":"notice","content":"Switched to claude-opus-5-5 because claude-opus-5-6 is not available.\nSynthetic provider detail"}`,
			answered: fallback,
			want:     "[agentd] model fallback claude-opus-5-6 -> claude-opus-5-5 (model unavailable)\n" + assistantNotice,
		},
		{
			name:     "refusal fallback",
			event:    `{"type":"system","subtype":"model_refusal_fallback","trigger":"refusal","direction":"retry","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5","request_id":null,"content":"synthetic explanation"}`,
			answered: fallback,
			want:     "[agentd] model fallback claude-opus-5-6 -> claude-opus-5-5 (model refusal)\n" + assistantNotice,
		},
		{
			name:     "structured access fallback",
			event:    `{"type":"system","subtype":"model_fallback","trigger":"model_not_found","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5"}`,
			answered: fallback,
			want:     "[agentd] model fallback claude-opus-5-6 -> claude-opus-5-5 (model not found)\n" + assistantNotice,
		},
		{
			name:     "unknown structured access fallback trigger",
			event:    `{"type":"system","subtype":"model_fallback","trigger":"future_trigger","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5"}`,
			answered: fallback,
			want:     "[agentd] model fallback (unrecognized or malformed event)\n" + assistantNotice,
		},
		{
			name:     "different assistant model without switch event on legacy launch",
			answered: fallback,
			want:     assistantNotice,
			legacy:   true,
		},
		{
			name:     "no switch",
			event:    `{"type":"system","subtype":"informational","level":"info","content":"Synthetic unrelated notice"}`,
			answered: requested,
		},
		{
			name:     "invalid notice",
			event:    `{"type":"system","subtype":"informational","level":"notice","content":"Switched to claude-opus-5-5 because claude-opus-5-6\nsynthetic text is not available"}`,
			answered: requested,
			want:     "[agentd] model fallback (unrecognized or malformed event)\n",
		},
		{
			name:     "invalid refusal model",
			event:    `{"type":"system","subtype":"model_refusal_fallback","trigger":"refusal","direction":"retry","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5\u001b[0m"}`,
			answered: requested,
			want:     "[agentd] model fallback (unrecognized or malformed event)\n",
		},
		{
			name:     "unrelated switch notice",
			event:    `{"type":"system","subtype":"informational","content":"Switched to another theme"}`,
			answered: requested,
		},
		{
			name:     "refusal without fallback",
			event:    `{"type":"system","subtype":"model_refusal_no_fallback","original_model":"claude-opus-5-6"}`,
			answered: requested,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testSettings(t, t.TempDir())
			dir := t.TempDir()
			// init may already report the fallback. The original request
			// still determines whether the assistant needs a model label.
			lines := fmt.Sprintf(`{"type":"system","subtype":"init","session_id":"conv-1","model":%q}`+"\n", tc.answered)
			if tc.event != "" {
				lines += tc.event + "\n"
			}
			lines += fmt.Sprintf(`{"type":"assistant","message":{"model":%q,"content":[{"type":"text","text":"Synthetic answer"}]}}`+"\n", tc.answered)
			lines += fmt.Sprintf(`{"type":"result","subtype":"success","num_turns":1,"total_cost_usd":0.1,"modelUsage":{%q:{"inputTokens":3}}}`+"\n", tc.answered)
			writeFile(t, filepath.Join(dir, "lines.jsonl"), lines)
			cli := fakeCLI(t, dir, `cat lines.jsonl`)
			l := Launch{
				Session: "s-1", Argv: []string{cli, "--model", requested, "-p"}, Dir: dir,
				LogPath: filepath.Join(dir, "task.log"), EventsPath: s.statePath(eventsFile),
				ConversationID: "conv-1", BootID: "b1",
			}
			if !tc.legacy {
				if err := bindInitialUsage(&l, protocol.Session{SessionUID: "original-session", Agent: protocol.AgentClaude, Mode: protocol.ModeTask, Model: requested}, "original-pod"); err != nil {
					t.Fatal(err)
				}
			}
			pane := &syncBuffer{}
			if code := RunAgent(writeLaunch(t, s, l), pane, make(chan os.Signal), time.Second); code != 0 {
				t.Fatalf("task exit %d: %s", code, pane.String())
			}
			log, err := os.ReadFile(l.LogPath)
			if err != nil || string(log) != pane.String() {
				t.Fatal("readable task log differs from pane", err)
			}
			var notices strings.Builder
			for _, line := range strings.Split(string(log), "\n") {
				if strings.HasPrefix(line, "[agentd] model fallback ") || strings.HasPrefix(line, "[agentd] assistant model ") {
					notices.WriteString(line + "\n")
				}
			}
			if notices.String() != tc.want || !strings.Contains(string(log), tc.want+"Synthetic answer\n") || strings.Contains(string(log), "Synthetic provider detail") {
				t.Fatalf("unexpected model notices or missing answer: %s", log)
			}
			if raw, err := os.ReadFile(l.EventsPath); err != nil || string(raw) != lines {
				t.Fatal("raw events changed", err)
			}
			if !tc.legacy {
				var result taskResult
				if err := readJSONFile(s.statePath(resultFile), &result); err != nil {
					t.Fatal(err)
				}
				u := result.UsageObservation
				if u == nil || u.Source.RequestedModel != requested || len(u.ServedModels) != 1 ||
					u.ServedModels[0].Model != tc.answered || u.ActualModelState != protocol.UsageProviderReported {
					t.Fatal("provider accounting changed", u)
				}
			}
		})
	}
}

func TestRenderStructuredModelFallback(t *testing.T) {
	for _, tc := range []struct{ trigger, reason string }{
		{"model_not_found", "model not found"},
		{"permission_denied", "model access denied"},
		{"overloaded", "model overloaded"},
		{"server_error", "server error"},
		{"last_resort", "primary model error"},
		{"model_blocked", "model blocked"},
	} {
		t.Run(tc.trigger, func(t *testing.T) {
			line := fmt.Sprintf(`{"type":"system","subtype":"model_fallback","trigger":%q,"original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5"}`, tc.trigger)
			var out bytes.Buffer
			renderStreamLine([]byte(line), &out, &streamResult{})
			want := "[agentd] model fallback claude-opus-5-6 -> claude-opus-5-5 (" + tc.reason + ")\n"
			if out.String() != want {
				t.Fatalf("rendered %q, want %q", out.String(), want)
			}
		})
	}
	for _, tc := range []struct{ name, fields string }{
		{"unknown trigger", `"trigger":"future_trigger","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5"`},
		{"missing trigger", `"original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5"`},
		{"missing model", `"trigger":"model_not_found","original_model":"claude-opus-5-6"`},
		{"invalid original model", `"trigger":"model_not_found","original_model":"claude-opus-5-6\ninvalid","fallback_model":"claude-opus-5-5"`},
		{"invalid fallback model", `"trigger":"model_not_found","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5\u001b[0m"`},
		{"same model", `"trigger":"model_not_found","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-6"`},
		{"wrong field type", `"trigger":{},"original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5"`},
		{"wrong common field type", `"trigger":"model_not_found","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5","model":[]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := `{"type":"system","subtype":"model_fallback",` + tc.fields + `}`
			var out bytes.Buffer
			renderStreamLine([]byte(line), &out, &streamResult{})
			if want := "[agentd] model fallback (unrecognized or malformed event)\n"; out.String() != want {
				t.Fatalf("rendered %q, want %q", out.String(), want)
			}
		})
	}
}

func TestRenderMalformedFallbackNotices(t *testing.T) {
	for _, tc := range []struct{ name, subtype, fields string }{
		{"unknown refusal trigger", "model_refusal_fallback", `"trigger":"future_trigger","direction":"retry","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5"`},
		{"unknown refusal direction", "model_refusal_fallback", `"trigger":"refusal","direction":"future_direction","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5"`},
		{"missing original model", "model_refusal_fallback", `"trigger":"refusal","direction":"retry","fallback_model":"claude-opus-5-5"`},
		{"missing fallback model", "model_refusal_fallback", `"trigger":"refusal","direction":"retry","original_model":"claude-opus-5-6"`},
		{"ill-typed original model", "model_refusal_fallback", `"trigger":"refusal","direction":"retry","original_model":[],"fallback_model":"claude-opus-5-5"`},
		{"ill-typed fallback model", "model_refusal_fallback", `"trigger":"refusal","direction":"retry","original_model":"claude-opus-5-6","fallback_model":{}`},
		{"invalid original model", "model_refusal_fallback", `"trigger":"refusal","direction":"retry","original_model":"claude-opus-5-6\ninvalid","fallback_model":"claude-opus-5-5"`},
		{"invalid fallback model", "model_refusal_fallback", `"trigger":"refusal","direction":"retry","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5\u001b[0m"`},
		{"same model", "model_refusal_fallback", `"trigger":"refusal","direction":"retry","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-6"`},
		{"ill-typed common refusal field", "model_refusal_fallback", `"trigger":"refusal","direction":"retry","original_model":"claude-opus-5-6","fallback_model":"claude-opus-5-5","model":[]`},
		{"invalid switch banner model", "informational", `"content":"Switched to claude-opus-5-5 because claude-opus-5-6\ninvalid is not available"`},
		{"ill-typed switch banner field", "informational", `"content":"Switched to Opus 5.5 because Opus 5.6 is not available","fallback_model":[]`},
		{"ill-typed common switch banner field", "informational", `"model":[],"content":"Switched to Opus 5.5 because Opus 5.6 is not available"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := `{"type":"system","subtype":"` + tc.subtype + `",` + tc.fields + `}`
			var out bytes.Buffer
			renderStreamLine([]byte(line), &out, &streamResult{})
			if want := "[agentd] model fallback (unrecognized or malformed event)\n"; out.String() != want {
				t.Fatalf("rendered %q, want %q", out.String(), want)
			}
		})
	}
}

func TestRenderAssistantModelParentScope(t *testing.T) {
	const requested = "claude-opus-5-6"
	const answered = "claude-sonnet-5-5"
	const notice = "[agentd] assistant model " + answered + " (requested " + requested + ")\n"
	for _, tc := range []struct{ name, parent, want string }{
		{"main thread", `,"parent_tool_use_id":null`, notice},
		{"legacy main thread", "", notice},
		{"subagent", `,"parent_tool_use_id":"toolu_fixture"`, ""},
		{"malformed parent", `,"parent_tool_use_id":{}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := fmt.Sprintf(`{"type":"assistant","message":{"model":%q,"content":[{"type":"text","text":"Synthetic answer"}]}%s}`, answered, tc.parent)
			var out bytes.Buffer
			renderStreamLine([]byte(line), &out, &streamResult{requestedModel: requested})
			if want := tc.want + "Synthetic answer\n"; out.String() != want {
				t.Fatalf("rendered %q, want %q", out.String(), want)
			}
		})
	}
}

func TestRunAgentTimeout(t *testing.T) {
	s := testSettings(t, t.TempDir())
	dir := t.TempDir()
	// Ignores SIGTERM, so only the group SIGKILL after the grace ends it.
	cli := fakeCLI(t, dir, `trap '' TERM; echo started; sleep 30 & wait; sleep 30`)
	l := Launch{Session: "s-2", Argv: []string{cli}, Dir: dir, LogPath: filepath.Join(dir, "s-2.log"), EventsPath: filepath.Join(dir, "ev"), Timeout: 200 * time.Millisecond}
	start := time.Now()
	code := RunAgent(writeLaunch(t, s, l), &syncBuffer{}, make(chan os.Signal), 300*time.Millisecond)
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("took %v", took)
	}
	if code != 128+int(syscall.SIGKILL) {
		t.Errorf("exit %d, want %d", code, 128+int(syscall.SIGKILL))
	}
	var res taskResult
	if err := readJSONFile(s.statePath(resultFile), &res); err != nil || !res.TimedOut {
		t.Errorf("result %+v, %v", res, err)
	}
}

func TestRunAgentForwardsSignal(t *testing.T) {
	s := testSettings(t, t.TempDir())
	dir := t.TempDir()
	cli := fakeCLI(t, dir, `trap 'kill $!; echo got-term; exit 0' TERM; sleep 30 >/dev/null 2>&1 & echo ready; wait`)
	l := Launch{Session: "s-3", Argv: []string{cli}, Dir: dir, LogPath: filepath.Join(dir, "s-3.log"), EventsPath: filepath.Join(dir, "ev")}
	sigs := make(chan os.Signal, 1)
	pane := &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- RunAgent(writeLaunch(t, s, l), pane, sigs, 5*time.Second) }()
	waitFor(t, func() bool { return strings.Contains(pane.String(), "ready") })

	// The pid file names the live CLI, with its start time.
	var p agentPid
	if err := readJSONFile(s.statePath(pidFile), &p); err != nil || !pidAlive(p) {
		t.Fatalf("pid file %+v, %v", p, err)
	}
	sigs <- syscall.SIGHUP
	select {
	case code := <-done:
		if code != 0 || !strings.Contains(pane.String(), "got-term") || !strings.Contains(pane.String(), "received hangup") {
			t.Errorf("exit %d\n%s", code, pane.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run-agent did not stop")
	}
	if pidAlive(p) {
		t.Error("the CLI is still alive")
	}
}

func TestRunAgentSurvivesAnOverlongLine(t *testing.T) {
	old := maxStreamLine
	maxStreamLine = 1 << 10
	t.Cleanup(func() { maxStreamLine = old })
	s := testSettings(t, t.TempDir())
	dir := t.TempDir()
	// A 4 KiB line, then 256 KiB more: more than a pipe holds, so a reader
	// that stopped would leave the CLI blocked.
	cli := fakeCLI(t, dir, `head -c 4096 /dev/zero | tr '\0' x; echo; i=0; while [ $i -lt 64 ]; do head -c 4096 /dev/zero | tr '\0' y; echo; i=$((i+1)); done; exit 3`)
	l := Launch{Session: "s-5", Argv: []string{cli}, Dir: dir, LogPath: filepath.Join(dir, "s-5.log"), EventsPath: filepath.Join(dir, "ev")}
	pane := &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- RunAgent(writeLaunch(t, s, l), pane, nil, time.Second) }()
	select {
	case code := <-done:
		if code != 3 || !strings.Contains(pane.String(), "output no longer parsed") {
			t.Errorf("exit %d\n%.300s", code, pane.String())
		}
	case <-time.After(20 * time.Second):
		t.Fatal("run-agent hung on an overlong line")
	}
	if fi, err := os.Stat(l.EventsPath); err != nil || fi.Size() < 64*4096 {
		t.Errorf("events file kept %v bytes (%v)", fi, err)
	}
	if !fileExists(s.statePath(resultFile)) {
		t.Error("no result file")
	}
}

func TestRunAgentBadLaunch(t *testing.T) {
	s := testSettings(t, t.TempDir())
	pane := &syncBuffer{}
	if code := RunAgent(filepath.Join(t.TempDir(), "missing.json"), pane, nil, time.Second); code != 1 {
		t.Errorf("missing launch: exit %d", code)
	}
	l := Launch{Session: "s-4", Argv: []string{filepath.Join(t.TempDir(), "no-such-cli")}, Dir: t.TempDir(), LogPath: filepath.Join(t.TempDir(), "l"), EventsPath: filepath.Join(t.TempDir(), "e")}
	if code := RunAgent(writeLaunch(t, s, l), pane, nil, time.Second); code != 127 {
		t.Errorf("missing CLI: exit %d\n%s", code, pane.String())
	}
	var res taskResult
	if err := readJSONFile(s.statePath(resultFile), &res); err != nil || res.ExitCode != 127 {
		t.Errorf("result %+v %v", res, err)
	}
}

func TestRenderStreamLine(t *testing.T) {
	var b bytes.Buffer
	var res streamResult
	long := strings.Repeat("x", 300)
	in, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{
		map[string]any{"type": "tool_use", "name": "Read", "input": map[string]any{"file_path": "/a/b"}},
		map[string]any{"type": "tool_use", "name": "Bash", "input": map[string]any{"command": long}},
		map[string]any{"type": "tool_use", "name": "TodoWrite", "input": map[string]any{"todos": []any{}}},
		map[string]any{"type": "text", "text": "  "},
	}}})
	renderStreamLine(in, &b, &res)
	renderStreamLine([]byte(`{"type":"assistant","message":{"content":"a string"}}`), &b, &res)
	renderStreamLine([]byte(`{"type":"stream_event","event":{}}`), &b, &res)
	renderStreamLine(nil, &b, &res)
	want := "-> Read: /a/b\n-> Bash: " + strings.Repeat("x", 160) + "…\n-> TodoWrite\n"
	if b.String() != want {
		t.Errorf("got %q\nwant %q", b.String(), want)
	}
	if res.Seen {
		t.Error("a result was recorded")
	}
}

func TestProcStartTime(t *testing.T) {
	me := os.Getpid()
	st := procStartTime(me)
	if st == "" || !pidAlive(agentPid{Pid: me, Start: st}) {
		t.Fatalf("own start time %q", st)
	}
	if pidAlive(agentPid{Pid: me, Start: "1"}) {
		t.Error("a different start time counted as the same process")
	}
	if pidAlive(agentPid{}) || procStartTime(1<<30) != "" {
		t.Error("a missing pid counted as alive")
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A TUI launch (D-58) runs the CLI with the pane as its terminal: no prompt on
// stdin and no parsing. run-agent records its pid while it runs, forwards a
// signal, and records the exit in tui-exit.json, not task-result.json.
func TestRunAgentTUI(t *testing.T) {
	t.Setenv(protocol.PodUIDEnv, "12345678-abcd-4321-bcde-0123456789ab")
	t.Setenv(protocol.TmpLimitEnv, "8589934592")
	s := testSettings(t, t.TempDir())
	dir := t.TempDir()
	if err := os.MkdirAll(s.WorkDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ran")
	cli := fakeCLI(t, dir, `
[ -z "$ANTHROPIC_API_KEY" ] || exit 8
echo "$@" > "`+marker+`"
echo "the TUI draws here"
exit 3`)
	t.Setenv("ANTHROPIC_API_KEY", "metered")
	l := Launch{
		Session: "s-1", Argv: []string{cli, "--resume", "conv-1"}, Dir: dir,
		Unset:   append(append([]string{}, unsetForAgent...), protocol.PodUIDEnv, protocol.TmpLimitEnv),
		LogPath: filepath.Join(s.WorkDir(), "s-1.log"), EventsPath: s.statePath(eventsFile), ConversationID: "conv-1", BootID: "b2",
		CreatedAt: time.Now().UTC(), TUI: true, Resume: true,
	}
	path := s.statePath(resumeFile)
	if err := writeJSONFile(path, l); err != nil {
		t.Fatal(err)
	}
	pane := &syncBuffer{}
	if code := RunAgent(path, pane, make(chan os.Signal), time.Second); code != 3 {
		t.Fatalf("exit %d; pane:\n%s", code, pane.String())
	}
	if got, _ := os.ReadFile(marker); strings.TrimSpace(string(got)) != "--resume conv-1" {
		t.Errorf("the CLI ran with %q", got)
	}
	if !strings.Contains(pane.String(), "the TUI draws here") || !strings.Contains(pane.String(), "conversation conv-1 resumed in the TUI") {
		t.Errorf("pane:\n%s", pane.String())
	}
	var exit tuiExit
	if err := readJSONFile(s.statePath(tuiExitFile), &exit); err != nil || exit.ExitCode != 3 || exit.BootID != "b2" || exit.ConversationID != "conv-1" {
		t.Errorf("tui exit %+v %v", exit, err)
	}
	for _, f := range []string{resultFile, pidFile, eventsFile} {
		if exists(s.statePath(f)) {
			t.Errorf("%s exists after a TUI run", f)
		}
	}
	if log, _ := os.ReadFile(l.LogPath); !strings.Contains(string(log), "the TUI exited (3)") || strings.Contains(string(log), "draws") {
		t.Errorf("log:\n%s", log)
	}

	// A signal reaches the CLI; the pid is recorded while it runs.
	l.Argv = []string{fakeCLI(t, dir, "exec sleep 30")}
	if err := writeJSONFile(path, l); err != nil {
		t.Fatal(err)
	}
	sigs := make(chan os.Signal, 1)
	done := make(chan int, 1)
	go func() { done <- RunAgent(path, &syncBuffer{}, sigs, 5*time.Second) }()
	waitFor(t, func() bool {
		var p agentPid
		return readJSONFile(s.statePath(pidFile), &p) == nil && pidAlive(p)
	})
	sigs <- syscall.SIGTERM
	if code := <-done; code != 128+int(syscall.SIGTERM) {
		t.Errorf("exit %d after SIGTERM", code)
	}
}

// The status of a TUI run: busy while its process runs, exited once it
// recorded its exit, interrupted when it is gone without one (D-58).
func TestTUIState(t *testing.T) {
	s := testSettings(t, t.TempDir())
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	l := Launch{BootID: "b2", CreatedAt: now.Add(-time.Hour), TUI: true}
	if st := tuiState(s, l, now); st.State != protocol.AgentInterrupted {
		t.Errorf("no pid and no exit: %+v", st)
	}
	if st := tuiState(s, Launch{BootID: "b2", CreatedAt: now, TUI: true}, now); st.State != protocol.AgentBusy {
		t.Errorf("just launched: %+v", st)
	}
	if err := writeJSONFile(s.statePath(tuiExitFile), tuiExit{ExitCode: 1, BootID: "b2", StartedAt: now.Add(-time.Minute), FinishedAt: now}); err != nil {
		t.Fatal(err)
	}
	if st := tuiState(s, l, now); st.State != protocol.AgentExited || !strings.Contains(st.Error, "code 1") {
		t.Errorf("exited: %+v", st)
	}
	if st := tuiState(s, Launch{BootID: "b3", CreatedAt: now.Add(-time.Hour), TUI: true}, now); st.State != protocol.AgentInterrupted {
		t.Errorf("an earlier boot's exit counted: %+v", st)
	}
}
