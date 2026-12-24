package agentd

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const wakeConversation = "11111111-aaaa-4bbb-8ccc-222222222222"

type wakeRig struct {
	t       *testing.T
	s       Settings
	live    string
	r       *fakeRunner
	logs    *strings.Builder
	session protocol.Session
	d       *Daemon
	launch  claudeWakeLaunch
	lines   []string
	wakes   int
	watch   claudeWakeWatch
	lastID  string
	stopped bool
}

func newWakeRig(t *testing.T, mode string, projected, running bool) *wakeRig {
	t.Helper()
	live := filepath.Join(t.TempDir(), "claude-live", "access.json")
	settings := projHome(t, live)
	if !projected {
		settings.ClaudeLiveFile = ""
	}
	if err := os.MkdirAll(settings.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(settings.statePath(bootFile), bootRecord{BootID: "b1"}); err != nil {
		t.Fatal(err)
	}
	launch := Launch{BootID: "b1", TUI: mode != protocol.ModeTask, ConversationID: wakeConversation, Dir: "/work/repo"}
	if err := writeJSONFile(settings.statePath(launchFile), launch); err != nil {
		t.Fatal(err)
	}
	rig := &wakeRig{t: t, s: settings, live: live, logs: &strings.Builder{}, r: &fakeRunner{}}
	rig.session = remoteSession()
	rig.session.Mode = mode
	rig.restart()
	if running {
		rig.startAgent()
	}
	return rig
}

func (rg *wakeRig) startAgent() {
	rg.t.Helper()
	process := agentPid{Pid: os.Getpid(), Start: procStartTime(os.Getpid())}
	if err := writeJSONFile(rg.s.statePath(pidFile), process); err != nil {
		rg.t.Fatal(err)
	}
	rg.launch = claudeWakeLaunch{
		Version: 1, ID: "fixture-launch", Conversation: wakeConversation,
		ConfigDir: rg.s.ClaudeConfigDir, Dir: "/work/repo", StartedAt: loginNow,
		Runner: process, CLI: process, FileLogin: rg.session.Mode == protocol.ModeRemote,
	}
	rg.saveLaunch()
}

func (rg *wakeRig) saveLaunch() {
	rg.t.Helper()
	if err := writeJSONFile(rg.s.statePath(claudeWakeLaunchFile), rg.launch); err != nil {
		rg.t.Fatal(err)
	}
}

func (rg *wakeRig) restart() {
	rg.d = &Daemon{S: rg.s, R: rg.r, Log: slog.New(slog.NewTextHandler(rg.logs, nil)), Session: rg.session,
		Self: "/agentd", Now: func() time.Time { return loginNow.Add(time.Hour) }}
}

func (rg *wakeRig) transcript(lines ...string) {
	rg.lines = lines
	rg.write()
}

func (rg *wakeRig) appendTurn(lines ...string) {
	rg.lines = append(rg.lines, lines...)
	rg.write()
}

func (rg *wakeRig) write() {
	rg.t.Helper()
	path := filepath.Join(rg.s.ClaudeConfigDir, "projects", "-work-repo", wakeConversation+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		rg.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(rg.lines, "\n")+"\n"), 0o600); err != nil {
		rg.t.Fatal(err)
	}
}

func (rg *wakeRig) generation(g uint64) {
	publish(rg.t, rg.live, projAccess(g, 9*time.Hour))
	rg.poll()
}

func (rg *wakeRig) poll() { rg.pollProduction() }

func (rg *wakeRig) pollProduction() {
	rg.d.pollClaude(context.Background())
	rg.pollHook()
}

func (rg *wakeRig) callback(event string) claudeWakeWatch {
	source, failure := "", authErrorCode
	if event == "SessionStart" {
		source, failure = "resume", ""
	}
	return claudeWakeWatch{dir: rg.s.StateDir, id: rg.launch.ID, callback: claudeWakeCallback{
		Event: event, Error: failure, Source: source,
		Conversation: rg.launch.Conversation, Transcript: rg.launch.transcriptPath(),
	}}
}

// The fixture models Claude's callback on a newly written failure. The hook
// makes the actual claim decision, without a tmux command or a provider call.
func (rg *wakeRig) pollHook() {
	if rg.launch.ID == "" {
		return
	}
	turn := claudeWakeLastTurn(rg.launch)
	if turn.Revoked && turn.ID != rg.lastID {
		rg.watch = rg.callback("StopFailure")
		rg.lastID, rg.stopped = turn.ID, false
	}
	if rg.lastID == "" || rg.stopped {
		return
	}
	switch rg.watch.check(rg.d.now()) {
	case wakeClaimed:
		rg.wakes++
		rg.stopped = true
	case wakeStop:
		rg.stopped = true
	}
}

func (rg *wakeRig) wakeCount() int { return rg.wakes }

func (rg *wakeRig) assertNoToken() {
	rg.t.Helper()
	all := rg.logs.String() + strings.Join(rg.r.lines(), "\n") + claudeWakeNotice
	for _, secret := range []string{projToken(1), projToken(2), projToken(3), projMCP, canaryRefresh} {
		if strings.Contains(all, secret) {
			rg.t.Error("credential material appeared in hook output, a log or a command")
		}
	}
}
