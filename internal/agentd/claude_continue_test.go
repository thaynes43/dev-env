package agentd

import (
	"context"
	_ "embed"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/sessiontitle"
)

// Story110 T09 increment 2: one continue after a revoked-token turn once a new
// generation lands. The transcript lines are synthetic: the real CLI's error
// text is confirmed at the checkpoint.

const continueConv = "11111111-aaaa-4bbb-8ccc-222222222222"

// The exact automatic continue after a bracketed paste into Claude Code
// 2.1.354, using PR 1356's fenced fixture and agentd's default 200-column
// pane. Cursor: x=71 y=47 width=200 height=50.
//
//go:embed testdata/claude-continue-typed.2.1.354.ansi
var pastedContinueScreen string

func entry(kind string, at time.Time, extra, content string) string {
	return fmt.Sprintf(`{"type":%q,"uuid":%q,"timestamp":%q,"isSidechain":false%s,"message":{"role":%q,"content":%s}}`,
		kind, "entry-"+strconv.FormatInt(at.UnixNano(), 10), at.Format(time.RFC3339Nano), extra, kind, content)
}

func healthyTurn(at time.Time) string {
	return entry("assistant", at, "", `[{"type":"text","text":"done, tests pass"}]`)
}

func revokedTurn(at time.Time) string {
	return entry("assistant", at, `,"isApiErrorMessage":true`,
		`[{"type":"text","text":"API Error: 401 {\"type\":\"error\",\"error\":{\"type\":\"authentication_error\",\"message\":\"OAuth token has been revoked\"}}"}]`)
}

func userTurn(at time.Time) string { return entry("user", at, "", `"please keep going"`) }

type continueRig struct {
	t       *testing.T
	s       Settings
	live    string
	r       *fakeRunner
	logs    *strings.Builder
	session protocol.Session
	d       *Daemon
	sent    []string
	lines   []string
	loaded  string
	typed   string
	enters  int
	paneID  string
	screen  string
	cursor  string
}

// newContinueRig is a pod whose TUI runs (boot record, launch, live process).
func newContinueRig(t *testing.T, mode string, projected, running bool) *continueRig {
	t.Helper()
	live := filepath.Join(t.TempDir(), "claude-live", "access.json")
	s := projHome(t, live)
	if !projected {
		s.ClaudeLiveFile = ""
	}
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(s.statePath(bootFile), bootRecord{BootID: historyBootID}); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(s.statePath(launchFile), Launch{
		BootID: historyBootID, TUI: true, ConversationID: continueConv, Session: remoteSession().Name,
		Dir: "/work/repo", CreatedAt: loginNow, Unset: unsetForRemote,
	}); err != nil {
		t.Fatal(err)
	}
	old := deliverSettle
	deliverSettle = 0
	t.Cleanup(func() { deliverSettle = old })
	rg := &continueRig{t: t, s: s, live: live, logs: &strings.Builder{}, paneID: "%7"}
	rg.r = &fakeRunner{handle: rg.run}
	prevProcIDs := readProcIDs
	readProcIDs = func(pid int) (procIDs, error) {
		return procIDs{ppid: 123, pgrp: pid, tpgid: pid}, nil
	}
	t.Cleanup(func() { readProcIDs = prevProcIDs })
	rg.session = remoteSession()
	rg.session.Mode = mode
	if mode == protocol.ModeTask {
		rg.session.Prompt = "synthetic"
	}
	if running {
		rg.startAgent()
	}
	rg.restart()
	return rg
}

func (rg *continueRig) run(c Cmd) (Result, error) {
	switch c.Args[0] {
	case "list-panes":
		return Result{Stdout: fmt.Appendf(nil, "0 0 %s 0 0 0 123 claude\n", rg.paneID)}, nil
	case "capture-pane":
		if rg.screen != "" {
			return Result{Stdout: []byte(rg.screen)}, nil
		}
		if rg.typed != "" {
			return Result{Stdout: []byte(pastedContinueScreen)}, nil
		}
		return Result{Stdout: []byte(sessiontitle.IdleEmptyScreen)}, nil
	case "display-message":
		if rg.cursor != "" {
			return Result{Stdout: []byte(rg.cursor)}, nil
		}
		if rg.typed != "" {
			return Result{Stdout: []byte("71 47 200 50")}, nil
		}
		return Result{Stdout: []byte("2 46 110 49")}, nil
	case "load-buffer":
		b, err := io.ReadAll(c.Stdin)
		rg.loaded = string(b)
		return Result{}, err
	case "paste-buffer":
		if c.Args[len(c.Args)-1] != rg.paneID {
			rg.t.Error("paste did not target the inspected pane")
		}
		rg.typed = rg.loaded
		rg.sent = append(rg.sent, rg.loaded)
	case "send-keys":
		if len(c.Args) != 4 || c.Args[2] != rg.paneID || c.Args[3] != "Enter" {
			rg.t.Error("Enter did not target the inspected pane")
		}
		rg.enters++
		rg.typed = ""
	}
	return Result{}, nil
}

func (rg *continueRig) setCLIStatus(status string) {
	p := liveCLI(rg.s)
	writeJSON(rg.t, filepath.Join(rg.s.ClaudeConfigDir, "sessions", strconv.Itoa(p.Pid)+".json"),
		map[string]any{"procStart": p.Start, "status": status, "updatedAt": loginNow.UnixMilli(), "name": "", "nameSource": ""})
}

func (rg *continueRig) failurePath() string {
	turn := classifyTranscript([]byte(strings.Join(rg.lines, "\n")))
	return rg.s.statePath(continueFailurePrefix + continueConv + "." + turn.ID + ".json")
}

func (rg *continueRig) assertFailureOutcome(want string) {
	rg.t.Helper()
	var state continueFailure
	if err := readJSONFile(rg.failurePath(), &state); err != nil || state.Outcome != want {
		rg.t.Fatalf("failure receipt = %+v, %v, want %q", state, err, want)
	}
}

func (rg *continueRig) startAgent() {
	cli := exec.Command("sleep", "30")
	cli.Env = []string{}
	if err := cli.Start(); err != nil {
		rg.t.Fatal(err)
	}
	rg.t.Cleanup(func() { _ = cli.Process.Kill(); _ = cli.Wait() })
	if err := writeJSONFile(rg.s.statePath(pidFile), agentPid{Pid: cli.Process.Pid, Start: procStartTime(cli.Process.Pid)}); err != nil {
		rg.t.Fatal(err)
	}
	rg.setCLIStatus("idle")
}

// restart is a fresh agentd process on the same volume.
func (rg *continueRig) restart() {
	rg.d = &Daemon{S: rg.s, R: rg.r, Log: slog.New(slog.NewTextHandler(rg.logs, nil)), Session: rg.session, Self: "/agentd",
		Now: func() time.Time { return loginNow.Add(time.Hour) }}
}

// transcript replaces the session's transcript with lines.
func (rg *continueRig) transcript(lines ...string) {
	rg.lines = lines
	rg.write()
}

func (rg *continueRig) appendTurn(lines ...string) {
	rg.lines = append(rg.lines, lines...)
	rg.write()
}

func (rg *continueRig) write() {
	p := filepath.Join(rg.s.ClaudeConfigDir, "projects", "-work-repo", continueConv+".jsonl")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		rg.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(strings.Join(rg.lines, "\n")+"\n"), 0o600); err != nil {
		rg.t.Fatal(err)
	}
}

// generation publishes generation g and runs one poll's worth of work.
func (rg *continueRig) generation(g uint64) {
	publish(rg.t, rg.live, projAccess(g, 9*time.Hour))
	rg.poll()
}

func (rg *continueRig) poll() {
	rg.d.syncClaudeAccess()
	rg.d.continueAfterRenewal(context.Background())
}

func (rg *continueRig) continues() int {
	n := 0
	for _, m := range rg.sent {
		if strings.Contains(m, continueText) {
			n++
		}
	}
	return n
}

func (rg *continueRig) assertNoToken() {
	rg.t.Helper()
	all := rg.logs.String() + strings.Join(rg.r.lines(), "\n") + strings.Join(rg.sent, "\n")
	for _, secret := range []string{projToken(1), projToken(2), projToken(3), projMCP, canaryRefresh} {
		if strings.Contains(all, secret) {
			rg.t.Errorf("a token reached the logs, a command line or the delivered text")
		}
	}
}

// A revoked last turn followed by a new generation sends exactly one continue;
// repeated polls and an agentd restart do not send another.
func TestClaudeContinueSendsOnceAfterRevokedTurnAndNewGeneration(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	if rg.continues() != 0 {
		t.Fatal("sent on a healthy first generation")
	}
	// The token is revoked mid-session: the turn ends in the 401, nothing new yet.
	rg.appendTurn(userTurn(loginNow.Add(2*time.Hour)), revokedTurn(loginNow.Add(2*time.Hour+time.Minute)))
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.poll()
	if rg.continues() != 0 {
		t.Fatal("sent before a new generation was merged")
	}
	rg.generation(2)
	if rg.continues() != 1 {
		t.Fatalf("continues after the new generation: %d", rg.continues())
	}
	if !strings.Contains(rg.sent[len(rg.sent)-1], "[Message from agentd/claude-login") {
		t.Errorf("not sent through Deliver: %q", rg.sent)
	}
	for i := 0; i < 5; i++ {
		rg.poll()
	}
	rg.restart()
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.poll()
	rg.generation(2)
	if rg.continues() != 1 {
		t.Errorf("repeated polls or a restart sent again: %d", rg.continues())
	}
	rg.assertFailureOutcome("sent")
	if rg.enters != 1 {
		t.Fatalf("Enter count = %d, want 1", rg.enters)
	}
	// A further revoked turn is handled by the NEXT generation, once.
	rg.appendTurn(userTurn(loginNow.Add(4*time.Hour)), revokedTurn(loginNow.Add(4*time.Hour+time.Minute)))
	rg.d.Now = func() time.Time { return loginNow.Add(5 * time.Hour) }
	rg.poll()
	if rg.continues() != 1 {
		t.Error("sent twice for one generation")
	}
	rg.generation(3)
	rg.poll()
	if rg.continues() != 2 {
		t.Errorf("generation 3 continues: %d", rg.continues())
	}
	rg.assertNoToken()
}

// A restart between the send and the receipt's final write still sends once:
// the receipt is written before the send.
func TestClaudeContinueDoesNotRepeatAnUncertainSend(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	if err := writeJSONFile(rg.s.statePath(continueReceiptFile), continueReceipt{Generation: 1, Outcome: "sending", EvaluatedAt: loginNow.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	rg.generation(1)
	now := loginNow.Add(2 * time.Hour)
	rg.d.Now = func() time.Time { return now }
	rg.generation(2)
	rg.resumeAgent()
	rg.d.Now = func() time.Time { return now.Add(time.Minute) }
	rg.generation(3)
	if rg.continues() != 0 {
		t.Error("repeated a send whose legacy receipt says it may have happened")
	}
}

func TestClaudeContinueNotSentWhenLastTurnHealthy(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)), userTurn(loginNow.Add(2*time.Minute)), healthyTurn(loginNow.Add(3*time.Minute)))
	rg.generation(1)
	rg.generation(2)
	if rg.continues() != 0 {
		t.Errorf("sent on a healthy last turn: %d", rg.continues())
	}
}

func TestClaudeContinueNotSentWhenAUserTurnIsNewer(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)), userTurn(loginNow.Add(2*time.Minute)))
	rg.generation(1)
	if rg.continues() != 0 {
		t.Errorf("sent over a newer user turn: %d", rg.continues())
	}
	// Sidechain and housekeeping entries after the error are not turns.
	rg2 := newContinueRig(t, protocol.ModeRemote, true, true)
	rg2.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)),
		`{"type":"summary","summary":"x"}`, `{"type":"assistant","isSidechain":true,"message":{"content":"sub"}}`)
	rg2.generation(1)
	if rg2.continues() != 1 {
		t.Errorf("housekeeping entries hid the error: %d", rg2.continues())
	}
}

// A merge that is held back (an older generation, or a pod-owned login) never
// triggers a continue; a later accepted generation does.
func TestClaudeContinueNotSentWhenTheMergeIsHeldBack(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	rg.generation(2)
	rg.appendTurn(userTurn(loginNow.Add(2*time.Hour)), revokedTurn(loginNow.Add(2*time.Hour+time.Minute)))
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.generation(1) // older than the applied generation: refused
	rg.poll()
	if rg.continues() != 0 {
		t.Fatalf("sent while the merge was held back: %d", rg.continues())
	}
	rg.generation(3)
	if rg.continues() != 1 {
		t.Errorf("not sent once a newer generation merged: %d", rg.continues())
	}
}

func TestClaudeContinueNotSentForAPodOwnedLoginOrATask(t *testing.T) {
	// Pod-owned mode: no projection, generation receipts or continues at all.
	owned := newContinueRig(t, protocol.ModeRemote, false, true)
	owned.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	publish(t, owned.live, projAccess(1, 9*time.Hour))
	owned.poll()
	if owned.continues() != 0 {
		t.Error("sent in pod-owned mode")
	}
	if _, err := os.Stat(owned.s.statePath(continueReceiptFile)); err == nil {
		t.Error("pod-owned mode wrote a continue receipt")
	}
	task := newContinueRig(t, protocol.ModeTask, true, true)
	task.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	task.generation(1)
	if task.continues() != 0 {
		t.Error("sent in task mode")
	}
}

// With the agent not running nothing is sent and no receipt is written, so the
// continue still happens once the agent is up.
func TestClaudeContinueWaitsForTheAgent(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, false)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	rg.poll()
	if rg.continues() != 0 {
		t.Fatal("sent with no agent")
	}
	if _, err := os.Stat(rg.s.statePath(continueReceiptFile)); err == nil {
		t.Fatal("a receipt was written with no agent")
	}
	rg.startAgent()
	rg.poll()
	rg.poll()
	if rg.continues() != 1 {
		t.Errorf("continues after the agent started: %d", rg.continues())
	}
}

// An error that predates the previous evaluation was already handled.
func TestClaudeContinueIgnoresAnErrorOlderThanThePreviousEvaluation(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	if err := writeJSONFile(rg.s.statePath(continueReceiptFile), continueReceipt{Generation: 1, Outcome: "skipped", EvaluatedAt: loginNow.Add(30 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	rg.generation(1)
	rg.generation(2)
	if rg.continues() != 0 {
		t.Errorf("sent for a stale error: %d", rg.continues())
	}
}

func TestClassifyTranscriptShapes(t *testing.T) {
	cases := map[string]struct {
		in   string
		want bool
	}{
		"revoked":           {revokedTurn(loginNow), true},
		"expired text only": {entry("assistant", loginNow, "", `[{"type":"text","text":"API Error: 401 OAuth token has expired"}]`), true},
		"discussion":        {entry("assistant", loginNow, "", `[{"type":"text","text":"the oauth token has expired in the docs"}]`), false},
		"healthy":           {healthyTurn(loginNow), false},
		"user quoting":      {entry("user", loginNow, "", `"API Error: OAuth token has been revoked"`), false},
		"garbage":           {"not json", false},
	}
	for name, c := range cases {
		if got := classifyTranscript([]byte(c.in + "\n")).Revoked; got != c.want {
			t.Errorf("%s: revoked=%v want %v", name, got, c.want)
		}
	}
}

// The real CLI 401 entry (NB-03, 2.37.0) and the neighbours that must not match.
func TestClassifyTranscriptRealCLIAuthFailure(t *testing.T) {
	const apiErr = `,"isApiErrorMessage":true`
	text := func(s string) string { return `[{"type":"text","text":` + fmt.Sprintf("%q", s) + `}]` }
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{"real entry: status, code and text", entry("assistant", loginNow, apiErr+`,"apiErrorStatus":401,"error":"authentication_failed"`, text("Not logged in · Please run /login")), true},
		{"status 401 only", entry("assistant", loginNow, apiErr+`,"apiErrorStatus":401`, text("something unrecognised")), true},
		{"error code only", entry("assistant", loginNow, apiErr+`,"error":"authentication_failed"`, text("something unrecognised")), true},
		{"please run /login, mixed case", entry("assistant", loginNow, apiErr, text("Not logged in · PLEASE RUN /LOGIN")), true},
		{"oauth token has been revoked", entry("assistant", loginNow, apiErr, text("OAuth token has been revoked")), true},
		{"api error prefix without the flag", entry("assistant", loginNow, `,"apiErrorStatus":401`, text("API Error: 401 unauthorized")), true},
		{"error as an object does not hide the entry", entry("assistant", loginNow, apiErr+`,"apiErrorStatus":"401","error":{"type":"x"}`, text("Not logged in · Please run /login")), true},
		{"429 rate limit", entry("assistant", loginNow, apiErr+`,"apiErrorStatus":429,"error":"rate_limit"`, text("API Error: 429 rate limited")), false},
		{"500 server error", entry("assistant", loginNow, apiErr+`,"apiErrorStatus":500,"error":"unknown"`, text("API Error: 500 internal server error")), false},
		{"overloaded_error", entry("assistant", loginNow, apiErr+`,"apiErrorStatus":529`, text(`API Error: 529 {"error":{"type":"overloaded_error"}}`)), false},
		{"prose about login, not an error", entry("assistant", loginNow, "", text("You may need to please run /login if the token is gone")), false},
		{"prose with status field but no api error", entry("assistant", loginNow, `,"apiErrorStatus":401,"error":"authentication_failed"`, text("the docs say a 401 means please run /login")), false},
		{"user quoting the real text", entry("user", loginNow, apiErr+`,"apiErrorStatus":401`, `"Not logged in · Please run /login"`), false},
	}
	for _, c := range cases {
		if got := classifyTranscript([]byte(c.in + "\n")).Revoked; got != c.want {
			t.Errorf("%s: revoked=%v want %v", c.name, got, c.want)
		}
	}
}

// A generation applied while the agent was down is not acted on if the
// projection has since become unusable (the merge is held back).
func TestClaudeContinueNotSentWhileTheProjectionIsRefused(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, false)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	writeRaw(t, rg.live, []byte(`{"generation":2,"refreshToken":"canary-not-a-real-token"}`))
	rg.startAgent()
	rg.poll()
	if rg.continues() != 0 {
		t.Fatalf("sent while the projection was refused: %d", rg.continues())
	}
	rg.generation(2)
	if rg.continues() != 1 {
		t.Errorf("not sent once a valid newer generation merged: %d", rg.continues())
	}
}

// A request in flight on the old token is a user turn when the new generation
// lands: nothing is decided then, and its 401 is handled on a later poll.
func TestClaudeContinueWaitsOutAnInFlightRequest(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)), userTurn(loginNow.Add(2*time.Hour)))
	rg.d.Now = func() time.Time { return loginNow.Add(2*time.Hour + 30*time.Second) }
	rg.generation(1)
	rg.poll()
	if rg.continues() != 0 {
		t.Fatal("sent over an in-flight request")
	}
	if _, err := os.Stat(rg.s.statePath(continueReceiptFile)); err == nil {
		t.Fatal("a receipt was written while a user turn was last")
	}
	rg.appendTurn(revokedTurn(loginNow.Add(2*time.Hour + time.Minute)))
	rg.d.Now = func() time.Time { return loginNow.Add(2*time.Hour + time.Minute) }
	rg.poll()
	rg.poll()
	if rg.continues() != 1 {
		t.Errorf("continues after the 401 landed: %d", rg.continues())
	}
}

// The projected replacement can arrive before the native client records its
// next turn and resulting 401. A healthy last entry at merge time must not
// permanently consume the replacement generation's recovery opportunity.
func TestClaudeContinueHandlesAuthErrorAfterHealthyMergeEvaluation(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.generation(2)
	if rg.continues() != 0 {
		t.Fatal("sent before an authentication failure")
	}
	// Healthy polling and a daemon restart must retain the original eligibility
	// time, rather than moving it past the delayed error's timestamp.
	rg.d.Now = func() time.Time { return loginNow.Add(3*time.Hour + 10*time.Second) }
	rg.poll()
	rg.restart()
	rg.d.Now = func() time.Time { return loginNow.Add(3*time.Hour + 15*time.Second) }
	rg.poll()
	rg.appendTurn(userTurn(loginNow.Add(3*time.Hour - time.Second)))
	rg.poll()
	if rg.continues() != 0 {
		t.Fatal("sent over an in-flight user request")
	}
	rg.appendTurn(revokedTurn(loginNow.Add(3*time.Hour + 2*time.Second)))
	rg.poll()
	if rg.continues() != 1 {
		t.Fatalf("continues after a delayed old-token 401: %d, want 1", rg.continues())
	}
	rg.poll()
	rg.restart()
	rg.poll()
	if rg.continues() != 1 {
		t.Fatal("repeated recovery after a confirmed send")
	}
	rg.assertNoToken()
}

func TestClaudeContinueHoldsWhenRequestStartHasLeftTheTail(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), acceptedTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	now := loginNow.Add(2 * time.Hour)
	rg.d.Now = func() time.Time { return now }
	rg.generation(2)
	waiting := rg.continueOutcome()
	now = now.Add(time.Minute)
	rg.appendTurn(`{"type":"summary","text":"`+strings.Repeat("x", transcriptTailBytes)+`"}`, revokedTurn(now))
	rg.pollProduction()
	rg.pollProduction()
	if got := strings.Count(rg.logs.String(), continueUnknown); got != 1 {
		t.Errorf("unknown request start reported %d times, want one", got)
	}
	if got := rg.continues(); got != 0 {
		t.Errorf("continues with an undated request on generation 2 = %d, want 0", got)
	}
	if got := rg.continueOutcome(); got != waiting {
		t.Errorf("continue receipt changed while holding the 401: %+v -> %+v", waiting, got)
	}
	var rejection claudeRejection
	if err := readJSONFile(rg.s.statePath(rejectionFile), &rejection); err != nil || rejection.Generation != 2 {
		t.Errorf("rejection for generation 2: %+v, %v", rejection, err)
	}
	now = now.Add(time.Minute)
	rg.generation(3)
	rg.poll()
	if got := rg.continues(); got != 1 {
		t.Errorf("continues after generation 3 = %d, want 1", got)
	}
}

func TestClaudeContinueNeedsADated401(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(acceptedTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	now := loginNow.Add(2 * time.Hour)
	rg.d.Now = func() time.Time { return now }
	rg.generation(2)
	waiting := rg.continueOutcome()
	failed := now.Add(time.Minute)
	now = failed
	rg.appendTurn(userTurn(failed.Add(-time.Second)),
		`{"type":"assistant","isApiErrorMessage":true,"apiErrorStatus":401}`)
	rg.poll()
	now = now.Add(time.Minute)
	rg.generation(3)
	rg.poll()
	if rg.continues() != 0 || rg.continueOutcome() != waiting {
		t.Fatal("an undated 401 used a recovery opportunity")
	}
	rg.appendTurn(revokedTurn(failed))
	rg.poll()
	if got := rg.continues(); got != 1 {
		t.Errorf("continues after a dated 401 = %d, want 1", got)
	}
}

// A failure's timestamp may precede observation of the replacement generation
// even though its transcript entry becomes visible only afterward.
func TestClaudeContinueHandlesDelayedPersistedAuthError(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	rg.generation(1) // baseline evaluation at one hour
	rg.d.Now = func() time.Time { return loginNow.Add(3 * time.Hour) }
	rg.generation(2) // the old healthy tail is still all that is visible
	rg.restart()
	rg.d.Now = func() time.Time { return loginNow.Add(4 * time.Hour) }
	// The error happened after the prior generation's evaluation, but its
	// persisted transcript entry arrives after the new generation was observed.
	rg.appendTurn(userTurn(loginNow.Add(2*time.Hour)), revokedTurn(loginNow.Add(2*time.Hour+time.Second)))
	rg.poll()
	if rg.continues() != 1 {
		t.Fatalf("continues after a delayed persisted 401: %d, want 1", rg.continues())
	}
	rg.poll()
	if rg.continues() != 1 {
		t.Fatal("repeated recovery after a confirmed send")
	}
	rg.assertNoToken()
}

// A failure before anything reaches the pane is retried; one after the paste
// started is not.
func TestClaudeContinueRetriesOnlyFailuresBeforeThePaste(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	failLoad := true
	base := rg.r.handle
	rg.r.handle = func(c Cmd) (Result, error) {
		if c.Args[0] == "load-buffer" && failLoad {
			return Result{}, &CmdError{Name: "tmux", ExitCode: 1}
		}
		return base(c)
	}
	rg.generation(1)
	if rg.continues() != 0 {
		t.Fatal("sent although tmux load-buffer failed")
	}
	if _, err := os.Stat(rg.s.statePath(continueReceiptFile)); err == nil {
		t.Fatal("a receipt remained after a failure before the paste")
	}
	failLoad = false
	rg.poll()
	rg.poll()
	if rg.continues() != 1 {
		t.Errorf("continues after the retry: %d", rg.continues())
	}

	late := newContinueRig(t, protocol.ModeRemote, true, true)
	late.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	lbase := late.r.handle
	failEnter := true
	late.r.handle = func(c Cmd) (Result, error) {
		if c.Args[0] == "send-keys" && failEnter {
			return Result{}, &CmdError{Name: "tmux", ExitCode: 1}
		}
		return lbase(c)
	}
	late.generation(1)
	failEnter = false
	late.poll()
	late.poll()
	if late.continues() != 1 {
		t.Errorf("a failure after the paste was retried: %d sends", late.continues())
	}
	late.assertFailureOutcome("uncertain")
}

// The Claude Code 2.1.354 Write permission dialog from PR 1356's fenced
// loopback provider. The CLI was idle in the gate fixture so the screen alone
// must hold the send. Cursor: x=1 y=26 width=110 height=32.
//
//go:embed testdata/claude-continue-permission.2.1.354.ansi
var continuePermissionScreen string

func TestClaudeContinueWaitsForAnIdleEmptyPrompt(t *testing.T) {
	for _, tc := range []struct {
		name, status, screen, cursor string
	}{
		{"busy with a visually empty box", "busy", sessiontitle.IdleEmptyScreen, "2 46 110 49"},
		{"question", "idle", sessiontitle.QuestionOpenScreen, "2 46 110 49"},
		{"pinned permission dialog", "idle", continuePermissionScreen, "1 26 110 32"},
		{"unsent text", "idle", sessiontitle.TypedRenameScreen, "12 46 110 49"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rg := newContinueRig(t, protocol.ModeRemote, true, true)
			rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
			rg.setCLIStatus(tc.status)
			rg.screen, rg.cursor = tc.screen, tc.cursor
			rg.generation(1)
			rg.poll()
			if rg.loaded != "" || rg.continues() != 0 || rg.enters != 0 {
				t.Fatal("continue touched the blocked prompt")
			}
			if got := strings.Count(rg.logs.String(), continuePromptHeld); got != 1 {
				t.Fatalf("held diagnostics = %d, want one", got)
			}
			rg.screen, rg.cursor = "", ""
			rg.setCLIStatus("idle")
			rg.poll()
			if rg.continues() != 1 || rg.enters != 1 {
				t.Fatal("continue did not submit when the prompt became empty and idle")
			}
		})
	}
}

func TestClaudeContinueUsesTheCredentialsWriteAfterAFailedMerge(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	now := loginNow.Add(2 * time.Hour)
	rg.d.Now = func() time.Time { return now }
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.d.claudeSyncErr = syncClaudeAccess(rg.s, now, rg.d.now, func(string, []byte) error {
		return os.ErrPermission
	})
	if rg.d.claudeSyncErr == nil {
		t.Fatal("credential write did not fail")
	}
	receiptAt := now
	request := now.Add(time.Second)
	failed := now.Add(2 * time.Second)
	rg.appendTurn(userTurn(request), revokedTurn(failed))
	now = failed
	rg.d.continueAfterRenewal(context.Background())
	if rg.continues() != 0 {
		t.Fatal("sent after the receipt advanced but the write failed")
	}
	receipt := rg.s.statePath("claude-access-generation.json")
	if err := os.Chtimes(receipt, receiptAt, receiptAt); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	rg.pollProduction()
	if rg.enters != 1 {
		t.Fatal("refusal between receipt and credential write was not recovered")
	}
	rg.assertFailureOutcome("sent")
}

func TestClaudeContinueWaitsWhenTheWriteTimeWasLost(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	failed := loginNow.Add(2 * time.Hour)
	now := failed.Add(time.Minute)
	rg.d.Now = func() time.Time { return now }
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.d.syncClaudeAccess()
	if err := os.Remove(rg.s.statePath(claudeAuthHistoryFile)); err != nil {
		t.Fatal(err)
	}
	rg.appendTurn(userTurn(failed.Add(-time.Second)), revokedTurn(failed))
	rg.pollProduction()
	rg.restart()
	rg.d.Now = func() time.Time { return now }
	rg.pollProduction()
	if rg.continues() != 0 || strings.Count(rg.logs.String(), continueUnknown) != 1 {
		t.Fatal("lost write time did not hold and report once")
	}
	now = now.Add(time.Minute)
	rg.generation(3)
	if rg.enters != 1 {
		t.Fatal("the failure was not eligible after a known write")
	}
}

func TestClaudeContinueHoldsForRecordedRejectionOfTheAppliedGeneration(t *testing.T) {
	for _, chain := range []string{"main", "native subagent", "embedded sidechain"} {
		t.Run(chain, func(t *testing.T) {
			rg := newContinueRig(t, protocol.ModeRemote, true, true)
			rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
			rg.generation(1)
			boundary := loginNow.Add(3 * time.Hour)
			now := boundary
			rg.d.Now = func() time.Time { return now }
			rg.generation(2)
			now = boundary.Add(time.Minute)
			refused := now.Add(-time.Second)
			child := filepath.Join(rg.s.ClaudeConfigDir, "projects", "-work-repo", continueConv, "subagents", "agent-fixture.jsonl")
			switch chain {
			case "main":
				rg.appendTurn(userTurn(refused.Add(-time.Second)), history401(refused, false))
			case "native subagent":
				writeRaw(t, child, []byte(userTurn(refused.Add(-time.Second))+"\n"+history401(refused, true)+"\n"))
			default:
				rg.appendTurn(history401(refused, true))
			}
			rg.pollProduction()
			if hist := readClaudeAppliedHistory(rg.s, 2); hist.RejectionCount != 1 {
				t.Fatalf("generation 2 rejection count = %d, want one", hist.RejectionCount)
			}
			if chain == "native subagent" {
				if err := os.Remove(child); err != nil {
					t.Fatal(err)
				}
			}
			// The old request's late failure appears after the other rejection
			// has left the tail. A write to generation 3 releases the hold.
			rg.transcript(userTurn(boundary.Add(-time.Second)), revokedTurn(boundary.Add(time.Second)))
			rg.pollProduction()
			if rg.continues() != 0 {
				t.Fatal("sent with a recorded rejection of the applied login")
			}
			now = now.Add(time.Minute)
			rg.generation(3)
			if rg.enters != 1 {
				t.Fatal("send did not resume on the next generation")
			}
		})
	}
}

func (rg *continueRig) resumeAgent() {
	rg.t.Helper()
	l, ok := currentLaunch(rg.s)
	if !ok {
		rg.t.Fatal("missing launch")
	}
	l.BootID = "aaaaaaaaaaaa"
	l.CreatedAt = rg.d.now()
	l.Resume = true
	writeJSON(rg.t, rg.s.statePath(bootFile), bootRecord{BootID: l.BootID})
	writeJSON(rg.t, rg.s.statePath(resumeFile), l)
	rg.typed = ""
	rg.startAgent()
	rg.restart()
}

func TestClaudeContinueDoesNotRepeatAfterPasteCrashAndResume(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	run := rg.r.handle
	const crash = "fixture crash after paste"
	rg.r.handle = func(c Cmd) (Result, error) {
		got, err := run(c)
		if c.Args[0] == "paste-buffer" {
			panic(crash)
		}
		return got, err
	}
	func() {
		defer func() {
			if got := recover(); got != crash {
				t.Fatalf("paste crash = %v", got)
			}
		}()
		rg.generation(1)
	}()
	rg.assertFailureOutcome("sending")
	rg.r.handle = run
	rg.resumeAgent()
	rg.generation(2)
	rg.generation(3)
	rg.poll()
	if rg.continues() != 1 || rg.enters != 0 || strings.Count(rg.logs.String(), continueUncertain) != 1 {
		t.Fatal("resume repeated the paste or failed to report it once")
	}
	rg.assertFailureOutcome("uncertain")
}

func TestClaudeContinueSuppressesEnterIfTheCheckedStateChanges(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*continueRig)
	}{
		{"pane", func(rg *continueRig) { rg.paneID = "%8" }},
		{"CLI status", func(rg *continueRig) { rg.setCLIStatus("busy") }},
		{"prompt", func(rg *continueRig) {
			rg.screen, rg.cursor = continuePermissionScreen, "1 26 110 32"
		}},
		{"text", func(rg *continueRig) {
			rg.screen = strings.Replace(pastedContinueScreen, "blocker;", "changed;", 1)
		}},
		{"new user turn", func(rg *continueRig) {
			rg.appendTurn(userTurn(loginNow.Add(10 * time.Minute)))
		}},
		{"launch", func(rg *continueRig) {
			l, _ := currentLaunch(rg.s)
			l.CreatedAt = l.CreatedAt.Add(time.Second)
			writeJSON(rg.t, rg.s.statePath(launchFile), l)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rg := newContinueRig(t, protocol.ModeRemote, true, true)
			rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
			run := rg.r.handle
			rg.r.handle = func(c Cmd) (Result, error) {
				got, err := run(c)
				if c.Args[0] == "paste-buffer" {
					tc.mutate(rg)
				}
				return got, err
			}
			rg.generation(1)
			rg.r.handle = run
			rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
			rg.poll()
			if rg.continues() != 1 || rg.enters != 0 || strings.Count(rg.logs.String(), continueUncertain) != 1 {
				t.Fatal("changed state did not hold Enter and report an uncertain send")
			}
			rg.assertFailureOutcome("uncertain")
		})
	}
}

func TestClaudeContinueRequiresAFileFedLaunch(t *testing.T) {
	for _, mode := range []string{protocol.ModeLocal, protocol.ModeRemote} {
		t.Run(mode, func(t *testing.T) {
			rg := newContinueRig(t, mode, true, true)
			l, _ := currentLaunch(rg.s)
			l.Unset = unsetForAgent
			writeJSON(t, rg.s.statePath(launchFile), l)
			rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
			rg.generation(1)
			if rg.loaded != "" || rg.enters != 0 {
				t.Fatal("continue was attempted on a static launch")
			}
		})
	}
}

func TestClaudeContinueKeepsCompletedFailureReservedAcrossRefreshes(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), revokedTurn(loginNow.Add(time.Minute)))
	now := loginNow.Add(time.Hour)
	rg.d.Now = func() time.Time { return now }
	rg.generation(1)
	rg.assertFailureOutcome("sent")
	rg.resumeAgent()
	rg.d.Now = func() time.Time { return now }
	now = now.Add(time.Minute)
	rg.generation(2)
	now = now.Add(time.Minute)
	rg.generation(3)
	if rg.continues() != 1 || rg.enters != 1 {
		t.Fatal("a completed failure was sent again after two refreshes and a resume")
	}
	// A different entry at the same timestamp is a different failure.
	newFailure := strings.Replace(revokedTurn(loginNow.Add(time.Minute)), "entry-", "different-", 1)
	rg.transcript(userTurn(loginNow), newFailure)
	rg.poll()
	if rg.continues() != 2 || rg.enters != 2 {
		t.Fatal("the distinct transcript entry could not reserve its own attempt")
	}
}

func TestClaudeContinueHonorsALegacyWaitingReceiptAfterAnUncertainSend(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	at := loginNow.Add(time.Hour)
	failed := at.Add(5 * time.Minute)
	rg.transcript(userTurn(at.Add(-time.Second)), revokedTurn(failed))
	writeJSON(t, rg.s.statePath(continueReceiptFile), continueReceipt{
		Generation: 1, Outcome: "waiting", EvaluatedAt: at,
	})
	// The old daemon carried the cutoff into "waiting" after a send. Its
	// response timestamp could be far ahead of its evaluation clock.
	rg.d.Now = func() time.Time { return failed.Add(time.Minute) }
	rg.generation(2)
	if rg.continues() != 0 {
		t.Fatal("legacy waiting receipt allowed a possibly repeated send")
	}
	// A request started after the old evaluation is eligible for recovery.
	rg.transcript(userTurn(failed.Add(-time.Second)), revokedTurn(failed))
	rg.poll()
	if rg.enters != 1 {
		t.Fatal("legacy receipt held a request made after its cutoff")
	}
}

func TestClaudeContinueVetoesAChildRejectionFromBeforeResume(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	rg.transcript(userTurn(loginNow), healthyTurn(loginNow.Add(time.Minute)))
	rg.generation(1)
	boundary := loginNow.Add(2 * time.Hour)
	now := boundary
	rg.d.Now = func() time.Time { return now }
	rg.generation(2)
	failed := boundary.Add(2 * time.Second)
	child := filepath.Join(rg.s.ClaudeConfigDir, "projects", "-work-repo", continueConv, "subagents", "agent-fixture.jsonl")
	writeRaw(t, child, []byte(userTurn(failed.Add(-time.Second))+"\n"+history401(failed, true)+"\n"))
	rg.appendTurn(userTurn(boundary.Add(-time.Second)), revokedTurn(boundary.Add(time.Second)))
	now = failed.Add(time.Minute)
	// The previous daemon stopped before persisting either observation.
	rg.resumeAgent()
	rg.d.Now = func() time.Time { return now }
	rg.pollProduction()
	if rg.continues() != 0 || strings.Count(rg.logs.String(), continueHeld) != 1 {
		t.Fatal("a prior launch's retained rejection did not hold recovery")
	}
	now = now.Add(time.Minute)
	rg.generation(3)
	if rg.enters != 1 {
		t.Fatal("the prior launch's rejection held a replacement generation")
	}
}

func TestClaudeContinueRechecksEquivalentOffsetTimestamps(t *testing.T) {
	rg := newContinueRig(t, protocol.ModeRemote, true, true)
	offset := time.FixedZone("fixture", 2*60*60+30*60)
	start := loginNow.In(offset)
	rg.transcript(userTurn(start), revokedTurn(start.Add(time.Minute)))
	rg.generation(1)
	if rg.enters != 1 {
		t.Fatal("reparsing the same timestamp changed its failure identity")
	}
}
