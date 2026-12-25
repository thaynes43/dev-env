package agentd

import (
	"context"
	"errors"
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
	if err := newClaudeWakeClaims(wakeConversation).save(rg.s.StateDir); err != nil {
		rg.t.Fatal(err)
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
	d := rg.d
	rg.t.Cleanup(func() { waitClaudeSubagentWorker(rg.t, d) })
}

func waitClaudeSubagentWorker(t *testing.T, d *Daemon) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for d.claudeSubagents.busy.Load() {
		if time.Now().After(deadline) {
			t.Fatal("subagent record worker did not finish")
		}
		time.Sleep(time.Millisecond)
	}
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

func (rg *wakeRig) at(at time.Time) { rg.d.Now = func() time.Time { return at } }

func (rg *wakeRig) afterFailure() (time.Time, time.Time) {
	rg.at(loginNow.Add(time.Hour))
	rg.generation(1)
	request := loginNow.Add(2 * time.Hour)
	failed := request.Add(time.Second)
	rg.transcript(userTurn(request), revokedTurn(failed))
	rg.at(failed)
	return request, failed
}

func (rg *wakeRig) claims() claudeWakeClaims {
	rg.t.Helper()
	claims, err := readClaudeWakeClaims(rg.s.StateDir, wakeConversation)
	if err != nil {
		rg.t.Fatal(err)
	}
	return claims
}

func TestClaudeWakeDec24Timeline(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	refresh := loginNow.Add(2 * time.Hour)
	rg.generation(1)
	rg.transcript(userTurn(refresh.Add(-6*time.Second)), acceptedTurn(refresh.Add(-5100*time.Millisecond)))
	failed := refresh.Add(3500 * time.Millisecond)
	rg.appendTurn(userTurn(failed.Add(-time.Second)), revokedTurn(failed))
	rg.at(refresh.Add(13 * time.Second))
	rg.poll()
	if rg.wakes != 0 || rg.claims().Generation != 0 {
		t.Fatal("the failure woke on the rejected login")
	}
	rg.at(refresh.Add(100 * time.Second))
	rg.generation(2)
	if rg.wakes != 1 || rg.claims().Generation != 2 {
		t.Fatalf("expected one claim after the pod write, got %d", rg.wakes)
	}
	if len(rg.r.lines()) != 0 {
		t.Fatal("the daemon issued a command while recovering the turn")
	}
	rg.assertNoToken()
}

func TestClaudeWakeDelayed401AndNewTurn(t *testing.T) {
	for _, newer := range []bool{false, true} {
		name := "delayed failure"
		if newer {
			name = "user moved on"
		}
		t.Run(name, func(t *testing.T) {
			rg := newWakeRig(t, protocol.ModeRemote, true, true)
			rg.generation(1)
			written := loginNow.Add(2 * time.Hour)
			rg.transcript(userTurn(written.Add(-time.Second)))
			rg.at(written)
			rg.generation(2)
			failed := written.Add(time.Second)
			rg.appendTurn(revokedTurn(failed))
			if newer {
				watch := rg.callback("StopFailure")
				watch.failure = claudeWakeLastTurn(rg.launch)
				rg.appendTurn(userTurn(failed.Add(time.Second)))
				if step := watch.check(failed.Add(2 * time.Second)); step != wakeStop {
					t.Fatalf("watch continued past a newer user turn: %d", step)
				}
			}
			rg.at(failed.Add(2 * time.Second))
			rg.poll()
			if got := rg.wakes; (!newer && got != 1) || (newer && got != 0) {
				t.Errorf("wakes = %d", got)
			}
		})
	}
}

func TestClaudeWakeWaitsForTranscriptFlush(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	request, failed := rg.afterFailure()
	watch := rg.callback("StopFailure")
	rg.transcript(userTurn(request))
	if step := watch.check(failed); step != wakeWait {
		t.Fatalf("callback before transcript flush returned %d", step)
	}
	rg.appendTurn(revokedTurn(failed))
	if step := watch.check(failed.Add(claudeWakeTranscriptPoll)); step != wakeWait || watch.failure.ID == "" {
		t.Fatalf("flushed failure was not bound: step %d", step)
	}
}

func TestClaudeWakeFailedCredentialWrite(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	watch := rg.callback("StopFailure")
	if want := watch.check(failed); want != wakeWait {
		t.Fatalf("old-login callback = %d", want)
	}
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.at(failed.Add(time.Minute))
	if err := rg.d.applyClaudeAccessWithWriter(func(string, []byte) error { return os.ErrPermission }); !errors.Is(err, ErrClaudeAccess) {
		t.Fatalf("expected credentials write failure, got %v", err)
	}
	if step := watch.check(rg.d.now()); step != wakeWait || rg.claims().Generation != 0 {
		t.Fatal("the receipt for a failed write authorized a claim")
	}
	rg.d.observeClaudeWake()
	if state := rg.d.claudeLoginHeartbeat(); state == nil || state.Wake == nil || state.Wake.State != protocol.ClaudeWakeHeld {
		t.Fatal("a failed credentials write did not report the wake as held")
	}
	rg.at(failed.Add(2 * time.Minute))
	rg.d.syncClaudeAccess()
	applied := readClaudeAppliedHistory(rg.s, 2)
	if !applied.CredentialWrittenAt.Equal(rg.d.now()) {
		t.Fatalf("write time = %v, want %v", applied.CredentialWrittenAt, rg.d.now())
	}
	if step := watch.check(rg.d.now()); step != wakeClaimed {
		t.Fatal("the retry of the credentials write did not authorize the old failure")
	}
}

func TestClaudeWakeLostWriteTimeRecordsOnlyTheRejection(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	rg.generation(1)
	if err := os.Remove(rg.s.statePath(claudeAuthHistoryFile)); err != nil {
		t.Fatal(err)
	}
	confirmed := loginNow.Add(2 * time.Hour)
	rg.at(confirmed)
	rg.poll()
	request := confirmed.Add(time.Second)
	failed := request.Add(time.Second)
	rg.transcript(userTurn(request), revokedTurn(failed))
	rg.at(failed.Add(time.Second))
	rg.poll()
	apply := readClaudeAppliedHistory(rg.s, 1)
	if !apply.CredentialWrittenAt.IsZero() || !apply.ConfirmedAt.Equal(confirmed) {
		t.Fatalf("fixture should know only confirmation time: %+v", apply)
	}
	var marker claudeRejection
	if err := readJSONFile(rg.s.statePath(rejectionFile), &marker); err != nil ||
		marker.Generation != 1 || !marker.ObservedAt.Equal(failed) {
		t.Fatalf("rejection evidence = %+v, %v", marker, err)
	}
	if rg.wakes != 0 || !strings.Contains(rg.logs.String(), wakeOwner.message()) {
		t.Fatal("a lost write timestamp should hold for the owner")
	}
}

func TestClaudeWakeUnknownRequestStart(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	rg.generation(1)
	rg.at(loginNow.Add(2 * time.Hour))
	rg.generation(2)
	rg.at(rg.d.now().Add(time.Minute))
	rg.transcript(revokedTurn(rg.d.now()))
	rg.poll()
	if rg.wakes != 0 || !strings.Contains(rg.logs.String(), wakeOwner.message()) {
		t.Fatal("an unknown request start after the write should hold for the owner")
	}
}

func TestClaudeWakeOldFailureSpendsOnlyOneOfTwoRefreshes(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	rg.at(failed.Add(time.Minute))
	rg.generation(2)
	rg.at(failed.Add(2 * time.Minute))
	rg.generation(3)
	replayed := rg.callback("StopFailure")
	if rg.wakes != 1 || replayed.check(rg.d.now()) != wakeStop || rg.claims().Generation != 2 {
		t.Fatal("the same failure received another wake")
	}
}

func TestClaudeWakeTwoFailuresAndADeadNewLogin(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, firstFailure := rg.afterFailure()
	rg.at(firstFailure.Add(time.Minute))
	rg.generation(2)
	secondRequest := rg.d.now().Add(time.Second)
	secondFailure := secondRequest.Add(time.Second)
	rg.appendTurn(userTurn(secondRequest), revokedTurn(secondFailure))
	rg.at(secondFailure)
	rg.poll()
	if rg.wakes != 1 {
		t.Fatal("the rejected replacement bought a second wake")
	}
	rg.at(secondFailure.Add(time.Minute))
	rg.generation(3)
	if rg.wakes != 2 || rg.claims().Generation != 3 {
		t.Fatal("the newest failure did not get one wake on the next login")
	}
}

func TestClaudeWakeAChildRefusedTheCurrentGeneration(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	written := failed.Add(time.Minute)
	rg.at(written)
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.d.syncClaudeAccess()
	dir := filepath.Join(filepath.Dir(rg.launch.transcriptPath()), wakeConversation, "subagents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	child := userTurn(written.Add(time.Second)) + "\n" + history401(written.Add(2*time.Second), false) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "agent-fixture.jsonl"), []byte(child), 0o600); err != nil {
		t.Fatal(err)
	}
	watch := rg.callback("StopFailure")
	if step := watch.check(written.Add(3 * time.Second)); step != wakeWait {
		t.Fatalf("current child rejection gave step %d", step)
	}
	if rg.claims().Generation != 0 {
		t.Fatal("a child rejection was ignored")
	}
}

func TestClaudeWakeRacingHooksOnResume(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	rg.at(failed.Add(time.Minute))
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.d.syncClaudeAccess()
	rg.launch.ID, rg.launch.Resume, rg.launch.StartedAt = "fixture-resumed", true, rg.d.now()
	rg.saveLaunch()
	steps := make(chan claudeWakeStep, 2)
	for range 2 {
		watch := rg.callback("SessionStart")
		go func() { steps <- watch.check(rg.d.now()) }()
	}
	count := 0
	for range 2 {
		if <-steps == wakeClaimed {
			count++
		}
	}
	if count != 1 || rg.claims().Generation != 2 {
		t.Fatalf("racing resume hooks made %d claims", count)
	}
}

func TestClaudeWakeOldHookStopsWhenCLIExitsOrLaunchChanges(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		name := "dead CLI"
		if replaced {
			name = "replaced launch"
		}
		t.Run(name, func(t *testing.T) {
			rg := newWakeRig(t, protocol.ModeRemote, true, true)
			_, failed := rg.afterFailure()
			watch := rg.callback("StopFailure")
			if watch.check(failed) != wakeWait {
				t.Fatal("first callback did not wait")
			}
			if replaced {
				rg.launch.ID = "other-launch"
			} else {
				rg.launch.CLI.Start = "other-process-start"
			}
			rg.saveLaunch()
			if watch.check(failed.Add(time.Second)) != wakeStop {
				t.Fatal("stale callback remained active")
			}
		})
	}
}

func TestClaudeWakeOldHookStopsAtANewerFailure(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	old := rg.callback("StopFailure")
	if old.check(failed) != wakeWait {
		t.Fatal("first callback did not wait")
	}
	rg.appendTurn(userTurn(failed.Add(time.Second)), revokedTurn(failed.Add(2*time.Second)))
	if old.check(failed.Add(claudeWakeTranscriptPoll)) != wakeStop {
		t.Fatal("the older callback followed a newer failure")
	}
}

func TestClaudeWakeCompactionAndFork(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	request, failed := rg.afterFailure()
	rg.at(failed.Add(time.Minute))
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.d.syncClaudeAccess()
	rg.transcript(userTurn(request), revokedTurn(failed),
		`{"type":"system","subtype":"compact_boundary","timestamp":"`+failed.Add(time.Second).Format(time.RFC3339Nano)+`"}`)
	if turn := claudeWakeLastTurn(rg.launch); turn.Revoked {
		t.Fatal("a compaction carried a pre-compaction failure forward")
	}
	fork := rg.callback("StopFailure")
	fork.callback.Conversation = "forked-conversation"
	if fork.check(rg.d.now()) != wakeStop {
		t.Fatal("a fork callback did not stop")
	}
}

func TestClaudeWakeClaimSurvivesCrashAndMissingLedgerHolds(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	rg.at(failed.Add(time.Minute))
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.d.syncClaudeAccess()
	watch := rg.callback("StopFailure")
	if watch.check(rg.d.now()) != wakeClaimed {
		t.Fatal("expected a claim before the simulated crash")
	}
	// No turn followed the claim. A restarted daemon reports it once.
	rg.restart()
	rg.at(failed.Add(3 * time.Minute))
	rg.d.observeClaudeWake()
	rg.d.observeClaudeWake()
	if strings.Count(rg.logs.String(), wakeUncertain.message()) != 1 {
		t.Fatal("the uncertain claim should be reported exactly once")
	}
	rg.launch.ID, rg.launch.Resume = "resumed-after-crash", true
	rg.saveLaunch()
	replayed := rg.callback("SessionStart")
	if replayed.check(rg.d.now()) != wakeStop {
		t.Fatal("a resumed hook repeated the uncertain claim")
	}
	if err := os.Remove(rg.s.statePath(claudeWakeClaimsName(wakeConversation))); err != nil {
		t.Fatal(err)
	}
	missingLedger := rg.callback("SessionStart")
	if missingLedger.check(rg.d.now()) == wakeClaimed {
		t.Fatal("a missing ledger authorized a replacement claim")
	}
	l := Launch{Resume: true, ConversationID: wakeConversation}
	if err := initializeClaudeWakeClaims(rg.s.StateDir, l); err == nil {
		t.Fatal("a resume initialized a missing ledger after hook deployment")
	}
}

func TestClaudeWakeDaemonRestartWithLiveCLIAndDeadline(t *testing.T) {
	for _, expired := range []bool{false, true} {
		name := "before deadline"
		if expired {
			name = "deadline survived resume"
		}
		t.Run(name, func(t *testing.T) {
			rg := newWakeRig(t, protocol.ModeRemote, true, true)
			_, failed := rg.afterFailure()
			watch := rg.callback("StopFailure")
			if watch.check(failed) != wakeWait {
				t.Fatal("first callback did not wait")
			}
			rg.restart()
			rg.at(failed.Add(time.Minute))
			publish(t, rg.live, projAccess(2, 9*time.Hour))
			rg.d.syncClaudeAccess()
			if !expired {
				if watch.check(rg.d.now()) != wakeClaimed {
					t.Fatal("daemon restart took over the existing CLI's waiting callback")
				}
				return
			}
			rg.launch.ID, rg.launch.Resume = "fixture-after-deadline", true
			rg.saveLaunch()
			watch = rg.callback("SessionStart")
			rg.at(failed.Add(claudeWakeLimit))
			if watch.check(rg.d.now()) != wakeStop || rg.claims().Generation != 0 {
				t.Fatal("resume reset the failure's 24-hour limit")
			}
			rg.d.observeClaudeWake()
			if !strings.Contains(rg.logs.String(), wakeExpired.message()) {
				t.Fatal("the expired failure was not reported as held")
			}
		})
	}
}

func TestClaudeWakeReportsMissingOrDeadHook(t *testing.T) {
	for _, started := range []bool{false, true} {
		name := "disabled"
		if started {
			name = "callback stopped"
		}
		t.Run(name, func(t *testing.T) {
			rg := newWakeRig(t, protocol.ModeRemote, true, true)
			_, failed := rg.afterFailure()
			if started {
				watch := rg.callback("StopFailure")
				if watch.check(failed) != wakeWait {
					t.Fatal("first callback did not wait")
				}
				claims := rg.claims()
				failure := claims.Failures[watch.failure.ID]
				failure.Watcher.Start = "reused-pid"
				claims.Failures[watch.failure.ID] = failure
				if err := claims.save(rg.s.StateDir); err != nil {
					t.Fatal(err)
				}
			}
			rg.at(failed.Add(claudeWakeHookDelay))
			rg.d.observeClaudeWake()
			rg.d.observeClaudeWake()
			if rg.claims().Generation != 0 || strings.Count(rg.logs.String(), wakeHookAbsent.message()) != 1 {
				t.Fatal("the unclaimed failure should have one held report")
			}
		})
	}
}

func TestClaudeWakeLegacyReceiptFencesOnlyEarlierRequests(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	sent := failed.Add(time.Second)
	receiptPath := rg.s.statePath(legacyClaudeContinueFile)
	if err := writeJSONFile(receiptPath, map[string]any{"generation": 1, "outcome": "sending", "evaluatedAt": sent}); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(receiptPath)
	if err != nil {
		t.Fatal(err)
	}
	rg.at(failed.Add(time.Minute))
	rg.generation(2)
	if rg.wakes != 0 {
		t.Fatal("the legacy receipt may cover this failure")
	}
	next := sent.Add(2 * time.Minute)
	rg.transcript(userTurn(next), revokedTurn(next.Add(time.Second)))
	rg.at(next.Add(time.Minute))
	rg.generation(3)
	if rg.wakes != 1 {
		t.Fatal("the legacy cutoff covered a demonstrably later request")
	}
	after, err := os.ReadFile(receiptPath)
	if err != nil || string(original) != string(after) {
		t.Fatal("the hook changed a legacy receipt")
	}
}

func TestClaudeWakeLegacyReceiptRefusesLinksAndOversizeFiles(t *testing.T) {
	stateDir := t.TempDir()
	target := filepath.Join(stateDir, "unrelated")
	if err := os.WriteFile(target, []byte(`{"generation":1,"outcome":"sent","evaluatedAt":"2026-12-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(stateDir, legacyClaudeContinueFile)
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, err := readLegacyClaudeContinue(stateDir, 2); err == nil {
		t.Fatal("a symlink was accepted as an old receipt")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Repeat(" ", 4<<10+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readLegacyClaudeContinue(stateDir, 2); err == nil {
		t.Fatal("an oversized file was accepted as an old receipt")
	}
}

func TestClaudeWakeReportsUnclaimedFailureWithoutWakeLaunch(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	l := Launch{BootID: "b1", TUI: true, Provider: protocol.AgentClaude,
		ConversationID: wakeConversation, Dir: rg.launch.Dir, CreatedAt: loginNow,
		ClaudeWakeConfigDir: rg.s.ClaudeConfigDir, Unset: unsetForRemote}
	if err := writeJSONFile(rg.s.statePath(launchFile), l); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{claudeWakeLaunchFile, claudeWakeClaimsName(wakeConversation)} {
		if err := os.Remove(rg.s.statePath(name)); err != nil {
			t.Fatal(err)
		}
	}
	rg.at(failed.Add(claudeWakeHookDelay))
	rg.d.observeClaudeWake()
	rg.d.observeClaudeWake()
	if strings.Count(rg.logs.String(), wakeHookAbsent.message()) != 1 {
		t.Fatal("the live TUI should get one held report even without wake launch state")
	}
}
