package agentd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

var fixtureClaudeDue = loginNow.Add(5*time.Hour + 20*time.Minute)

type claudeHoldRig struct {
	t     *testing.T
	s     Settings
	h     *claudeHoldMonitor
	logs  strings.Builder
	log   *slog.Logger
	now   time.Time
	ticks time.Duration
}

func newClaudeHoldRig(t *testing.T) *claudeHoldRig {
	t.Helper()
	s := projHome(t, filepath.Join(t.TempDir(), "projection.json"))
	s.RuntimeDir = t.TempDir()
	if err := os.MkdirAll(s.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	r := &claudeHoldRig{t: t, s: s, now: loginNow, ticks: time.Hour}
	r.log = slog.New(slog.NewTextHandler(&r.logs, nil))
	r.start("first")
	r.h.initialize(s)
	r.save(s.statePath(launchFile), Launch{BootID: "first", TUI: true})
	r.bind("launch-one")
	return r
}

func (r *claudeHoldRig) save(path string, val any) {
	r.t.Helper()
	if err := writeJSONFile(path, val); err != nil {
		r.t.Fatal(err)
	}
}

func (r *claudeHoldRig) start(boot string) {
	r.h = &claudeHoldMonitor{elapsed: func() (time.Duration, error) { return r.ticks, nil }}
	r.h.start(r.s, boot)
}

func (r *claudeHoldRig) bind(id string) {
	r.t.Helper()
	pid := agentPid{Pid: os.Getpid(), Start: procStartTime(os.Getpid())}
	r.save(r.s.statePath(claudeWakeLaunchFile), claudeWakeLaunch{
		Version: 1, ID: id, Dir: r.s.Home, ConfigDir: r.s.ClaudeConfigDir,
		FileLogin: true, HoldBoot: r.h.boot, CLI: pid, Runner: pid,
	})
}

func (r *claudeHoldRig) at(wall time.Time) {
	r.ticks += wall.Sub(r.now)
	r.now = wall
}

func (r *claudeHoldRig) update(generation, writtenThrough uint64, expiry time.Time) {
	r.updateWithWriter(generation, writtenThrough, expiry, saveClaudeHoldClaim)
}

func (r *claudeHoldRig) updateWithWriter(generation, writtenThrough uint64, expiry time.Time, writer claudeHoldClaimWriter) {
	input := &claudeHoldUpdate{
		generation: generation, writtenThrough: writtenThrough, expiresAt: expiry,
		now: r.now, elapsed: r.ticks, clockOK: true,
	}
	r.h.latest.Store(input)
	r.h.reconcile(r.s, r.log, input, writer)
}

func (r *claudeHoldRig) holdGeneration(want uint64) claudeLoginHold {
	r.t.Helper()
	h := readClaudeHold(r.s.RuntimeDir)
	if h.Generation != want || (want == 0 && exists(claudeHoldPath(r.s.RuntimeDir))) {
		r.t.Fatalf("hold generation = %d, want %d", h.Generation, want)
	}
	return h
}

func (r *claudeHoldRig) claimGeneration(want uint64) {
	r.t.Helper()
	var claim claudeHoldClaim
	if err := readClaudeWakeJSON(r.s.StateDir, claudeHoldClaimFile, &claim); err != nil {
		r.t.Fatal(err)
	}
	if claim.Version != 1 || claim.Generation == nil || *claim.Generation != want {
		r.t.Fatalf("wanted a durable claim on generation %d", want)
	}
}

func (r *claudeHoldRig) armFirst() claudeLoginHold {
	r.t.Helper()
	r.at(fixtureClaudeDue.Add(-15 * time.Second))
	r.update(1, 1, loginNow.Add(8*time.Hour))
	return r.holdGeneration(1)
}

func TestClaudeHoldFirstLaunchSavesEmptyClaimBeforeLaunch(t *testing.T) {
	s := projHome(t, filepath.Join(t.TempDir(), "projection.json"))
	s.RuntimeDir = filepath.Join(t.TempDir(), "runtime")
	publish(t, s.ClaudeLiveFile, projAccess(1, 8*time.Hour))
	sess := remoteSession()
	ws := protocol.Workspace{Clone: s.ClonePath(sess.Repo), Worktree: s.WorktreePath(sess.Name), Branch: "agent/fixture"}
	fake := &fakeRunner{handle: func(c Cmd) (Result, error) {
		if c.Args[0] == "has-session" {
			return Result{}, &CmdError{Name: c.Name, ExitCode: 1}
		}
		return Result{}, nil
	}}
	d := &Daemon{S: s, R: fake, Session: sess, Self: "/agentd", Log: slog.New(slog.DiscardHandler),
		Now: func() time.Time { return loginNow }}
	d.claudeHold.start(s, "first")
	if err := os.Mkdir(s.RuntimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	d.claudeHold.checkRuntime(s, d.Log)
	r := &claudeHoldRig{t: t, s: s, h: &d.claudeHold}
	run := func() {
		t.Helper()
		if step, why := d.startAgent(context.Background(), ws, Step{State: StepOK}, "first"); step.State != StepOK || why != "" {
			t.Fatalf("launch failed: %v %q", step.State, why)
		}
		waitClaudeHoldWorker(t, r.h)
	}
	// The durable helper only runs on the first launch path. A later wake
	// launch seen by the scheduler must never initialize an empty claim.
	run()
	r.claimGeneration(0)
	if err := os.Remove(s.statePath(claudeHoldClaimFile)); err != nil {
		t.Fatal(err)
	}
	run()
	r.claimGeneration(1)
}

func TestClaudeHoldUnavailableRuntimeReportsOnceAtBoot(t *testing.T) {
	for _, dir := range []string{"", filepath.Join(t.TempDir(), "missing-after-render")} {
		t.Run(fmt.Sprintf("configured=%t", dir != ""), func(t *testing.T) {
			s := Settings{RuntimeDir: dir}
			var logs strings.Builder
			d := &Daemon{S: s, Log: slog.New(slog.NewTextHandler(&logs, nil))}
			d.claudeHold.start(s, "first")
			d.claudeHold.checkRuntime(s, d.Log)
			for i := 0; i < 2; i++ {
				d.pollClaudeHold(claudeProjectionApplication{Generation: 1, ExpiresAt: loginNow.Add(8 * time.Hour)})
			}
			if d.claudeHold.latest.Load() != nil || strings.Count(logs.String(), "runtime directory unavailable") != 1 {
				t.Fatal("the unavailable runtime did not leave the hold off with one boot diagnostic")
			}
		})
	}
}

func TestClaudeHoldPredictionWithDifferentLoginLives(t *testing.T) {
	for _, life := range []time.Duration{6 * time.Hour, 8 * time.Hour, 9 * time.Hour} {
		t.Run(life.String(), func(t *testing.T) {
			r := newClaudeHoldRig(t)
			expiry := loginNow.Add(life)
			due := expiry.Add(-160 * time.Minute)
			actual := loginNow.Add(life * 2 / 3)
			if life == 9*time.Hour {
				// The actual refresh is 20 minutes earlier than predicted.
				r.at(actual)
				r.update(1, 1, expiry)
				r.holdGeneration(0)
			}
			r.at(due.Add(-15*time.Second - time.Nanosecond))
			r.update(1, 1, expiry)
			r.holdGeneration(0)
			r.at(due.Add(-15 * time.Second))
			r.update(1, 1, expiry)
			hold := r.holdGeneration(1)
			r.claimGeneration(1)
			if hold.End-r.ticks != 195*time.Second {
				t.Errorf("hold window = %s, want 195s", hold.End-r.ticks)
			}
			r.at(due.Add(180 * time.Second))
			r.update(1, 1, expiry)
			r.holdGeneration(0)
			if life == 6*time.Hour {
				// The predicted hold expired 37 minutes before refresh.
				r.at(actual)
				r.update(1, 1, expiry)
				r.holdGeneration(0)
			}
			if strings.Count(r.logs.String(), "reached limit") != 1 {
				t.Fatal("a missed refresh was not reported once at the limit")
			}
		})
	}
}

func TestClaudeHoldRefreshTiming(t *testing.T) {
	for _, test := range []struct {
		name    string
		arrival time.Duration
		outcome string
	}{
		{"before window", -16 * time.Second, "superseded before hold"},
		{"inside window", 80 * time.Second, "released after credentials write"},
		{"keeper retry", 160 * time.Second, "released after credentials write"},
		{"after window", 181 * time.Second, "reached limit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := newClaudeHoldRig(t)
			r.at(fixtureClaudeDue.Add(-16 * time.Second))
			r.update(1, 1, loginNow.Add(8*time.Hour))
			if test.arrival >= -15*time.Second {
				r.armFirst()
			}
			arrival := fixtureClaudeDue.Add(test.arrival)
			if test.arrival > 180*time.Second {
				r.at(fixtureClaudeDue.Add(180 * time.Second))
				r.update(1, 1, loginNow.Add(8*time.Hour))
				r.holdGeneration(0)
			}
			r.at(arrival)
			expiration := arrival.Add(8 * time.Hour)
			r.update(2, 2, expiration)
			r.holdGeneration(0)
			if strings.Count(r.logs.String(), test.outcome) != 1 {
				t.Fatalf("refresh did not finish with %q", test.outcome)
			}
			r.at(arrival.Add(5*time.Hour + 20*time.Minute + time.Second))
			r.update(2, 2, expiration)
			r.holdGeneration(2)
			r.update(3, 3, expiration.Add(5*time.Hour))
			r.holdGeneration(0)
			if !strings.Contains(r.logs.String(), "armedLate=true") {
				t.Error("a hold armed after its lead time did not report that fact")
			}
		})
	}
}

func TestClaudeHoldStartsAfterWindowAndWithUnknownGeneration(t *testing.T) {
	r := newClaudeHoldRig(t)
	d := &Daemon{S: r.s, Log: r.log}
	d.claudeHold.start(r.s, "first")
	d.pollClaudeHold(claudeProjectionApplication{})
	if d.claudeHold.latest.Load() != nil {
		t.Fatal("an unknown generation went to the scheduler")
	}
	r.at(fixtureClaudeDue.Add(181 * time.Second))
	r.update(1, 1, loginNow.Add(8*time.Hour))
	r.holdGeneration(0)
	r.claimGeneration(0)
	if !strings.Contains(r.logs.String(), "window passed") {
		t.Fatal("the elapsed window was not reported")
	}
}

func TestClaudeHoldLostClaimIsRecoveredWithoutAuthority(t *testing.T) {
	for _, phase := range []string{"first launch", "agentd restart", "new pod"} {
		for _, loss := range []string{"missing", "corrupt", "unreadable"} {
			t.Run(phase+"/"+loss, func(t *testing.T) {
				r := newClaudeHoldRig(t)
				if phase != "first launch" {
					r.armFirst()
					if phase == "new pod" {
						r.s.RuntimeDir = t.TempDir()
					}
					r.start("resumed")
					r.bind("launch-two")
				}
				path := r.s.statePath(claudeHoldClaimFile)
				switch loss {
				case "missing":
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				case "corrupt":
					if err := os.WriteFile(path, []byte(`{"version":1}`), 0o600); err != nil {
						t.Fatal(err)
					}
				case "unreadable":
					if err := os.Chmod(path, 0o000); err != nil {
						t.Fatal(err)
					}
				}
				// The persisted first launch is still marked as first.
				r.update(1, 1, loginNow.Add(8*time.Hour))
				r.holdGeneration(0)
				r.claimGeneration(1)
				r.at(fixtureClaudeDue)
				r.update(1, 1, loginNow.Add(8*time.Hour))
				r.holdGeneration(0)
				r.at(fixtureClaudeDue.Add(5*time.Hour + 20*time.Minute))
				r.update(2, 2, fixtureClaudeDue.Add(8*time.Hour))
				r.holdGeneration(2)
			})
		}
	}
}

func TestClaudeHoldRequiresDurableClaimAndSurvivesCrashBeforePublication(t *testing.T) {
	r := newClaudeHoldRig(t)
	r.at(fixtureClaudeDue)
	r.updateWithWriter(1, 1, loginNow.Add(8*time.Hour), func(Settings, uint64, bool) error {
		return errors.New("fixture disk write failed")
	})
	r.holdGeneration(0)
	r.claimGeneration(0)
	if !strings.Contains(r.logs.String(), "claim could not be saved") {
		t.Fatal("the failed durable write was not reported")
	}
	// A crash at the next boundary leaves a durable claim but no hold file.
	if err := saveClaudeHoldClaim(r.s, 1, false); err != nil {
		t.Fatal(err)
	}
	r.start("restarted")
	r.bind("launch-two")
	r.update(1, 1, loginNow.Add(8*time.Hour))
	r.holdGeneration(0)
	r.claimGeneration(1)
	r.start("restarted-again")
	r.bind("launch-three")
	r.update(1, 1, loginNow.Add(8*time.Hour))
	if strings.Count(r.logs.String(), "claim already used before agentd restart") != 1 {
		t.Fatal("the daemon did not report the interrupted claim once")
	}
}

func TestClaudeHoldUnconfirmedFirstClaimDoesNotGrant(t *testing.T) {
	r := newClaudeHoldRig(t)
	r.at(fixtureClaudeDue)
	input := &claudeHoldUpdate{generation: 1, writtenThrough: 1, expiresAt: loginNow.Add(8 * time.Hour),
		now: r.now, elapsed: r.ticks, clockOK: true}
	r.h.latest.Store(input)
	// The credentials write can have queued the work before first launch
	// tried to establish the empty claim and failed its directory sync.
	r.h.uncertainEmpty.Store(true)
	r.h.reconcile(r.s, r.log, input, saveClaudeHoldClaim)
	r.holdGeneration(0)
	r.claimGeneration(1)
}

func TestClaudeHoldFailedCredentialsWriteDoesNotClose(t *testing.T) {
	r := newClaudeHoldRig(t)
	me := &Daemon{S: r.s, Log: r.log, Session: remoteSession(), Now: func() time.Time { return r.now }}
	me.claudeHold.start(r.s, r.h.boot)
	me.claudeHold.elapsed = r.h.elapsed
	poll := func(writer func(string, []byte) error) error {
		t.Helper()
		err := me.applyClaudeAccessWithWriter(writer)
		waitClaudeHoldWorker(t, &me.claudeHold)
		return err
	}
	r.at(fixtureClaudeDue.Add(-15 * time.Second))
	publish(t, r.s.ClaudeLiveFile, projAccess(1, 8*time.Hour))
	if err := poll(writeClaudePrivateAtomic); err != nil {
		t.Fatal(err)
	}
	first := r.holdGeneration(1)
	r.at(fixtureClaudeDue.Add(time.Minute))
	publish(t, r.s.ClaudeLiveFile, projAccess(2, 13*time.Hour))
	if err := poll(func(string, []byte) error { return errors.New("fixture credentials write failed") }); !errors.Is(err, ErrClaudeAccess) {
		t.Fatalf("unexpected projection outcome: %v", err)
	}
	var receipt claudeReceipt
	if err := readClaudeWakeJSON(r.s.StateDir, "claude-access-generation.json", &receipt); err != nil || receipt.Generation != 2 {
		t.Fatal("the fixture did not advance the receipt before the failed write")
	}
	if r.holdGeneration(1) != first {
		t.Fatal("the failed write moved the hold")
	}
	// Neither a busy hold lock nor a lost history record can hide a real write.
	lock, err := lockClaudeState(r.s.StateDir, claudeHoldLockFile, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	history := r.s.statePath(claudeAuthHistoryFile)
	if err := os.Remove(history); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(history, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := poll(writeClaudePrivateAtomic); err != nil {
		t.Fatal(err)
	}
	r.holdGeneration(0)
	assertConverged(t, r.s, 2, 13*time.Hour)
	if !strings.Contains(r.logs.String(), "released after credentials write") {
		t.Fatal("the successful credentials write did not end the hold")
	}
}

func waitClaudeHoldWorker(t *testing.T, h *claudeHoldMonitor) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for h.busy.Load() {
		select {
		case <-deadline.C:
			t.Fatal("hold worker did not settle")
		case <-tick.C:
		}
	}
}

func TestClaudeHoldWaitSurvivesAgentdCrashAndWallClockSteps(t *testing.T) {
	for _, wallStep := range []time.Duration{-time.Hour, time.Hour} {
		t.Run(wallStep.String(), func(t *testing.T) {
			r := newClaudeHoldRig(t)
			hold := r.armFirst()
			start := r.ticks
			wait := newClaudeHoldWait(hold, hold.Launch, hold.Boot, start)
			publish(t, r.s.ClaudeLiveFile, projAccess(2, 13*time.Hour))
			if err := SyncClaudeAccess(r.s, r.now); err != nil {
				t.Fatal(err)
			}
			// agentd crashed after writing generation 2 and before unlinking.
			r.now = r.now.Add(wallStep)
			if next := wait.delay(r.holdGeneration(1), start+time.Second); next != 250*time.Millisecond {
				t.Fatalf("wall-clock step changed the poll: %s", next)
			}
			if next := wait.delay(r.holdGeneration(1), hold.End-time.Millisecond); next != time.Millisecond {
				t.Fatalf("last wait exceeded the elapsed deadline: %s", next)
			}
			if next := wait.delay(r.holdGeneration(1), hold.End); next != 0 {
				t.Fatal("a dead daemon held past the deadline")
			}
			r.start("restarted")
			r.holdGeneration(0)
			r.claimGeneration(1)
		})
	}
}

func TestClaudeHoldResumeInNewPodCannotRepeatClaim(t *testing.T) {
	r := newClaudeHoldRig(t)
	hold := r.armFirst()
	previousRuntime := r.s.RuntimeDir
	r.s.RuntimeDir = t.TempDir()
	r.start("new-boot")
	r.bind("launch-two")
	r.update(1, 1, loginNow.Add(8*time.Hour))
	r.holdGeneration(0)
	r.claimGeneration(1)
	previous := readClaudeHold(previousRuntime)
	wait := newClaudeHoldWait(previous, "launch-two", hold.Boot, r.ticks)
	if wait.delay(previous, r.ticks) != 0 {
		t.Fatal("a new launch waited on the old runtime's hold")
	}
}

func TestClaudeHoldWaitDoesNotFollowReplacementOrForeignFile(t *testing.T) {
	r := newClaudeHoldRig(t)
	first := r.armFirst()
	wait := newClaudeHoldWait(first, first.Launch, first.Boot, r.ticks)
	if wait.delay(first, r.ticks) != claudeHoldPoll {
		t.Fatal("the fixture did not enter its first hold")
	}
	for _, test := range []struct {
		name  string
		alter func(*claudeLoginHold)
	}{
		{"replacement", func(h *claudeLoginHold) { h.Generation++; h.End += time.Minute }},
		{"foreign launch", func(h *claudeLoginHold) { h.Launch = "foreign" }},
		{"foreign boot", func(h *claudeLoginHold) { h.Boot = "foreign" }},
		{"stale", func(h *claudeLoginHold) { h.End = r.ticks }},
		{"missing generation", func(h *claudeLoginHold) { h.Generation = 0 }},
	} {
		t.Run(test.name, func(t *testing.T) {
			other := first
			test.alter(&other)
			r.save(claudeHoldPath(r.s.RuntimeDir), other)
			current := readClaudeHold(r.s.RuntimeDir)
			if wait.delay(current, r.ticks+claudeHoldPoll) != 0 {
				t.Fatal("an existing waiter followed a changed file")
			}
			if test.name != "replacement" {
				newWait := newClaudeHoldWait(current, first.Launch, first.Boot, r.ticks)
				if newWait.delay(current, r.ticks) != 0 {
					t.Fatal("a new waiter accepted stale, malformed or foreign state")
				}
			}
		})
	}
	path := claudeHoldPath(r.s.RuntimeDir)
	if err := os.WriteFile(path, []byte(`{"version":1`), 0o600); err != nil {
		t.Fatal(err)
	}
	if wait.delay(readClaudeHold(r.s.RuntimeDir), r.ticks+claudeHoldPoll) != 0 {
		t.Fatal("a partial hold file kept the waiter")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if wait.delay(readClaudeHold(r.s.RuntimeDir), r.ticks+claudeHoldPoll) != 0 {
		t.Fatal("a removed hold file kept the waiter")
	}
	first.End = r.ticks + 10*time.Minute
	bounded := newClaudeHoldWait(first, first.Launch, first.Boot, r.ticks)
	if bounded.delay(first, r.ticks+200*time.Second) != 0 {
		t.Fatal("the helper exceeded its own limit")
	}
}

func TestClaudeHoldDisabledHooksReportOnce(t *testing.T) {
	r := newClaudeHoldRig(t)
	r.save(filepath.Join(r.s.ClaudeConfigDir, "settings.json"), map[string]bool{"disableAllHooks": true})
	r.at(fixtureClaudeDue)
	for i := 0; i < 2; i++ {
		r.update(1, 1, loginNow.Add(8*time.Hour))
		r.holdGeneration(0)
	}
	r.claimGeneration(0)
	if strings.Count(r.logs.String(), "hooks disabled") != 1 {
		t.Fatal("disabled hooks were not reported once")
	}
}

func TestClaudeHoldSettingsExcludedForTaskAndCodex(t *testing.T) {
	s, _, ws := launchFixture(t)
	base := Launch{Provider: protocol.AgentClaude, BootID: "first", Dir: ws.Worktree,
		ConversationID: wakeConversation, ClaudeWakeConfigDir: s.ClaudeConfigDir, Unset: unsetForRemote}
	for _, test := range []struct {
		name   string
		launch Launch
	}{
		{"task", base},
		{"Codex", Launch{Provider: protocol.AgentCodex, TUI: true}},
		{"explicit task continuation", Launch{Provider: base.Provider, TUI: true, BootID: base.BootID,
			Dir: base.Dir, ConversationID: base.ConversationID, ClaudeWakeConfigDir: base.ClaudeWakeConfigDir,
			Unset: base.Unset, ExplicitClaudeRC: &ExplicitClaudeRCLaunch{}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			runtimeDir := t.TempDir()
			l, _, err := prepareClaudeWakeLaunch(test.launch, t.TempDir(), runtimeDir, "/fixture/agentd", loginNow)
			if l.HoldBoot != "" || (test.name == "explicit task continuation" && err != nil) {
				t.Fatalf("excluded launch got a hold binding or failed to launch: %v", err)
			}
		})
	}
}

func TestClaudeHoldShellFailsOpenAndSkipsMissingFile(t *testing.T) {
	for _, mode := range []string{"missing file", "missing helper", "panic", "killed"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			binary := filepath.Join(root, "agentd's fixture")
			marker := filepath.Join(root, "called")
			if mode != "missing helper" {
				script := fmt.Sprintf("#!/bin/sh\n: > %s\nexec %s -test.run=^TestClaudeWakeChildProcess$ -- \"$@\"\n",
					shellQuote(marker), shellQuote(self))
				if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			if mode != "missing file" {
				if err := os.WriteFile(claudeHoldPath(root), []byte("fixture"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			command := claudeHoldCommand(root, binary, wakeConversation)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command.Command)
			cmd.Env = []string{"DEV_ENV_WAKE_TEST_MODE=" + mode}
			if out, err := cmd.CombinedOutput(); err != nil || len(out) > 0 {
				t.Fatalf("the hook did not exit quietly with status 0: %v", err)
			}
			if exists(marker) != (mode == "panic" || mode == "killed") {
				t.Fatal("the helper did not take its expected path")
			}
		})
	}
}
