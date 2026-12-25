package agentd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestClaudeWakeProjectionIgnoresStuckHook(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	watch := rg.callback("StopFailure")
	if watch.check(failed) != wakeWait {
		t.Fatal("the hook did not start waiting")
	}

	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	lock := exec.CommandContext(ctx, self, "-test.run=^TestClaudeWakeChildProcess$")
	lock.Env = []string{"DEV_ENV_WAKE_TEST_MODE=lock", "DEV_ENV_WAKE_TEST_STATE=" + rg.s.StateDir}
	unlock, err := lock.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := lock.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := lock.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = unlock.Close()
		if err := lock.Wait(); err != nil {
			t.Errorf("lock process failed: %v", err)
		}
	}()
	if ready, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || ready != "locked\n" {
		t.Fatalf("the child did not acquire the wake lock: %v", err)
	}

	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.at(failed.Add(5 * time.Second))
	rg.d.syncClaudeAccess()
	if _, raw := readCreds(t, rg.s); !strings.Contains(raw, projToken(2)) {
		t.Error("the new credentials were not written on the first poll")
	}
	if readClaudeAppliedHistory(rg.s, 2).CredentialWrittenAt.IsZero() || rg.d.claudeSyncErr != nil {
		t.Error("the poll did not record a successful credentials write")
	}
	rg.at(failed.Add(10 * time.Second))
	rg.d.syncClaudeAccess()
	if got := strings.Count(rg.logs.String(), "Claude wake is held because the login verdict could not be published"); got != 1 {
		t.Errorf("wake publication held reports = %d, want 1", got)
	}
	if step := watch.check(rg.d.now()); step == wakeClaimed || rg.claims().Generation != 0 {
		t.Fatal("the hook claimed without a published verdict")
	}
}

func TestClaudeWakeRefusesSupersededVerdict(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.at(failed.Add(time.Minute))
	rg.d.syncClaudeAccess()
	// The projection advances its own receipt before it writes the next credentials.
	if err := writeJSONFile(rg.s.statePath("claude-access-generation.json"), claudeReceipt{Generation: 3}); err != nil {
		t.Fatal(err)
	}
	watch := rg.callback("StopFailure")
	if step := watch.check(rg.d.now()); step != wakeWait || rg.claims().Generation != 0 {
		t.Fatalf("the hook claimed a superseded login verdict: %d", step)
	}
}

func TestClaudeWakeGeneratedCommandExitStatus(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"panic", "missing", "killed", "unknown", "claimed"} {
		t.Run(mode, func(t *testing.T) {
			rg := newWakeRig(t, protocol.ModeRemote, true, true)
			binary := filepath.Join(t.TempDir(), "agentd's fixture")
			if mode != "missing" {
				script := "#!/bin/sh\nexec " + shellQuote(self) + " -test.run=^TestClaudeWakeChildProcess$ -- \"$@\"\n"
				if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			now := time.Now().UTC()
			l := Launch{TUI: true, ConversationID: wakeConversation, Dir: rg.launch.Dir,
				ClaudeWakeConfigDir: rg.s.ClaudeConfigDir, Unset: unsetForRemote}
			launch, path, err := prepareClaudeWakeLaunch(l, rg.s.StateDir, "", binary, now.Add(-time.Minute))
			if err != nil {
				t.Fatal(err)
			}
			rg.launch = launch
			rg.launch.CLI = launch.Runner
			rg.saveLaunch()
			rg.transcript(userTurn(now.Add(-50*time.Second)), revokedTurn(now.Add(-40*time.Second)))
			written := now.Add(-30 * time.Second)
			if err := writeJSONFile(rg.s.statePath("claude-access-generation.json"), claudeReceipt{Generation: 2}); err != nil {
				t.Fatal(err)
			}
			verdict := claudeWakeLogin{Version: 1, Generation: 2, Ready: true, WrittenAt: written, ConfirmedAt: written}
			if err := writeJSONFile(rg.s.statePath(claudeWakeLoginFile), verdict); err != nil {
				t.Fatal(err)
			}
			var settings struct {
				Hooks map[string][]claudeWakeMatcher
			}
			raw, err := os.ReadFile(path)
			if err != nil || json.Unmarshal(raw, &settings) != nil {
				t.Fatalf("could not read generated hook command: %v", err)
			}
			command := settings.Hooks["StopFailure"][0].Hooks[0].Command
			payload, err := json.Marshal(rg.callback("StopFailure").callback)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
			cmd.Env = []string{"DEV_ENV_WAKE_TEST_MODE=" + mode}
			cmd.Stdin = bytes.NewReader(payload)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Run(); ctx.Err() != nil || cmd.ProcessState == nil {
				t.Fatalf("generated command did not finish: %v", err)
			}
			code := cmd.ProcessState.ExitCode()
			if mode == "claimed" {
				if code != 2 || rg.claims().Generation != 2 || strings.TrimSpace(stderr.String()) != claudeWakeNotice {
					t.Fatalf("a durable claim did not produce exit 2 and the notice (exit %d)", code)
				}
			} else if code == 2 || rg.claims().Generation != 0 || strings.Contains(stderr.String(), claudeWakeNotice) {
				t.Fatalf("the %s helper produced a wake (exit %d)", mode, code)
			}
		})
	}
}

func TestClaudeWakeChildProcess(t *testing.T) {
	switch mode := os.Getenv("DEV_ENV_WAKE_TEST_MODE"); mode {
	case "lock":
		lock, err := lockClaudeWakeState(os.Getenv("DEV_ENV_WAKE_TEST_STATE"), false)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = lock.Close() }()
		fmt.Println("locked")
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
	case "panic":
		panic("synthetic Claude wake helper panic")
	case "killed":
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	case "unknown", "claimed":
		// The generated shell command invokes the helper with the real hook arguments.
		args := os.Args[3:]
		if len(args) == 0 || args[0] != "claude-wake-hook" {
			t.Fatal("wrong hook subcommand")
		}
		args = args[1:]
		if mode == "unknown" {
			args = append(args, "--unexpected")
		}
		os.Exit(RunClaudeWake(context.Background(), args, os.Stdin, os.Stderr))
	}
}

func TestClaudeWakeOrphanCannotClaim(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	now := time.Now().UTC()
	rg.launch.StartedAt = now.Add(-time.Minute)
	rg.saveLaunch()
	lock, err := lockClaudeWakeState(rg.s.StateDir, true)
	if err != nil {
		t.Fatal(err)
	}
	_ = lock.Close()
	rg.transcript(userTurn(now.Add(-20*time.Second)), revokedTurn(now.Add(-10*time.Second)))
	saveLogin := func(generation uint64, at time.Time) {
		t.Helper()
		if err := writeJSONFile(rg.s.statePath("claude-access-generation.json"), claudeReceipt{Generation: generation}); err != nil {
			t.Fatal(err)
		}
		if err := writeJSONFile(rg.s.statePath(claudeWakeLoginFile), claudeWakeLogin{
			Version: 1, Generation: generation, Ready: true, WrittenAt: at, ConfirmedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
	saveLogin(1, now.Add(-30*time.Second))
	payload, err := json.Marshal(rg.callback("StopFailure").callback)
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := shellQuote(self) + " -test.run=^TestClaudeWakeChildProcess$ -- claude-wake-hook --state-dir " +
		shellQuote(rg.s.StateDir) + " --launch " + shellQuote(rg.launch.ID) + " --parent \"$$\"; exit 0"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", command)
	cmd.Env = []string{"DEV_ENV_WAKE_TEST_MODE=claimed"}
	cmd.Stdin = bytes.NewReader(payload)
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close(); _ = writer.Close() }()
	cmd.Stdout = writer
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	_ = writer.Close()
	failure := claudeWakeLastTurn(rg.launch).ID
	for !pidAlive(rg.claims().Failures[failure].Watcher) {
		select {
		case <-ctx.Done():
			t.Fatal("hook did not register before losing its shell")
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	saveLogin(2, time.Now().UTC())
	if err := reader.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, reader); err != nil {
		t.Fatalf("the orphaned hook did not exit: %v", err)
	}
	if rg.claims().Generation != 0 {
		t.Fatal("the orphaned hook spent a wake claim")
	}
}

func TestClaudeWakeRechecksAfterClaimWhileTranscriptIsPartial(t *testing.T) {
	for _, superseded := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer turn=%t", superseded), func(t *testing.T) {
			rg := newWakeRig(t, protocol.ModeRemote, true, true)
			_, failed := rg.afterFailure()
			now := failed.Add(time.Minute)
			rg.at(now)
			publish(t, rg.live, projAccess(2, 9*time.Hour))
			rg.d.syncClaudeAccess()
			watch := rg.callback("StopFailure")
			watch.failure = claudeWakeLastTurn(rg.launch)
			login, err := readClaudeWakeLogin(rg.s.StateDir)
			if err != nil || watch.claim(rg.launch, login, now, true) != wakeClaimed {
				t.Fatalf("could not durably claim the fixture wake: %v", err)
			}
			watch.delivery = &claudeWakeDelivery{rg.launch, login, now.Add(claudeWakeDeliveryWait)}
			f, err := os.OpenFile(rg.launch.transcriptPath(), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = f.Close() }()
			line := `{"type":"custom-title"}`
			want := wakeClaimed
			if superseded {
				line, want = userTurn(now), wakeStop
			}
			cut := len(line) / 2
			if _, err := f.WriteString(line[:cut]); err != nil {
				t.Fatal(err)
			}
			if got := watch.check(now); got != wakeWait {
				t.Fatalf("partial line ended the claimed wake: %d", got)
			}
			if _, err := f.WriteString(line[cut:] + "\n"); err != nil {
				t.Fatal(err)
			}
			if got := watch.check(now.Add(time.Second)); got != want {
				t.Fatalf("after the line completed: got %d, want %d", got, want)
			}
		})
	}
}

func TestClaudeWakeWaitsThroughPartialTranscriptLine(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	watch := rg.callback("StopFailure")
	if watch.check(failed) != wakeWait {
		t.Fatal("the hook did not start waiting")
	}
	f, err := os.OpenFile(rg.launch.transcriptPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString(`{"type":"custom-title","custo`); err != nil {
		t.Fatal(err)
	}
	if step := watch.check(failed.Add(5 * time.Second)); step != wakeWait {
		t.Fatalf("partial transcript line ended the wait: %d", step)
	}
	if _, err := f.WriteString(`mTitle":"fixture"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.at(failed.Add(10 * time.Second))
	rg.d.syncClaudeAccess()
	if step := watch.check(rg.d.now()); step != wakeClaimed {
		t.Fatalf("the hook did not claim after the line completed: %d", step)
	}
}

func TestClaudeWakeKeepsRequestTimeOutsideBoundedTail(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	request, failed := rg.afterFailure()
	rg.bindProjectedWakeLaunch()
	// The structured 401 arrived after generation 2 was written, but its
	// request began on generation 1.
	rg.transcript(userTurn(request), entry("assistant", failed,
		`,"uuid":"delayed-fixture-failure","isApiErrorMessage":true,"apiErrorStatus":401`, `"API Error: 401"`))
	watch := rg.callback("StopFailure")
	if watch.check(failed) != wakeWait {
		t.Fatal("the hook did not start waiting")
	}
	rg.moveRequestOutsideTail()
	turn := claudeWakeLastTurn(rg.launch)
	if !turn.Revoked || turn.ID != watch.failure.ID || !turn.RequestAt.IsZero() {
		t.Fatal("the fixture must push only the request outside the bounded tail")
	}
	if step := watch.check(failed.Add(5 * time.Second)); step != wakeWait || !watch.failure.RequestAt.Equal(request) {
		t.Fatalf("the hook lost the first request time: %d", step)
	}
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.at(request.Add(500 * time.Millisecond))
	rg.d.syncClaudeAccess()
	rg.at(failed.Add(10 * time.Second))
	rg.d.pollClaude(context.Background())
	rg.at(failed.Add(15 * time.Second))
	rg.d.pollClaude(context.Background())
	if marker := lookupRejection(rg.s, rg.d.now()); marker.kind != rejectionNone ||
		readClaudeAppliedHistory(rg.s, 1).RejectionCount != 1 || readClaudeAppliedHistory(rg.s, 2).RejectionCount != 0 {
		t.Error("the daemon did not attribute the delayed failure to the original generation")
	}
	if step := watch.check(rg.d.now()); step != wakeClaimed {
		t.Fatalf("the hook did not claim with the retained request time: %d", step)
	}
}

func (rg *wakeRig) moveRequestOutsideTail() {
	const prefix = `{"type":"file-history-snapshot","pad":"`
	const suffix = `"}`
	// Leave room for the failure and both line breaks, with the cut in the request.
	padding := transcriptTailBytes - len(rg.lines[1]) - len(prefix) - len(suffix) - 3
	rg.appendTurn(prefix + strings.Repeat("x", padding) + suffix)
}

func (rg *wakeRig) bindProjectedWakeLaunch() {
	rg.t.Helper()
	const boot = "001122aabbcc"
	if err := writeJSONFile(rg.s.statePath(bootFile), bootRecord{BootID: boot}); err != nil {
		rg.t.Fatal(err)
	}
	l := Launch{BootID: boot, CreatedAt: rg.launch.StartedAt, TUI: true, ConversationID: wakeConversation, Dir: rg.launch.Dir,
		ClaudeWakeConfigDir: rg.s.ClaudeConfigDir, Unset: unsetForRemote}
	if err := writeJSONFile(rg.s.statePath(launchFile), l); err != nil {
		rg.t.Fatal(err)
	}
}

func TestClaudeWakeKeepsRequestTimeWhenFirstRegistrationIsBusy(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	request, failed := rg.afterFailure()
	rg.bindProjectedWakeLaunch()
	rg.transcript(userTurn(request), entry("assistant", failed,
		`,"uuid":"delayed-busy-failure","isApiErrorMessage":true,"apiErrorStatus":401`, `"API Error: 401"`))
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.at(request.Add(500 * time.Millisecond))
	rg.d.syncClaudeAccess()

	lock, err := lockClaudeWakeState(rg.s.StateDir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	watch := rg.callback("StopFailure")
	if step := watch.check(failed); step != wakeWait || !watch.failure.RequestAt.Equal(request) || len(rg.claims().Failures) != 0 {
		t.Fatal("the fixture must observe the request while first registration is blocked")
	}
	rg.moveRequestOutsideTail()
	rg.at(failed.Add(5 * time.Second))
	rg.d.pollClaude(context.Background())
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	rg.at(failed.Add(10 * time.Second))
	rg.d.pollClaude(context.Background())
	if marker := lookupRejection(rg.s, rg.d.now()); marker.kind != rejectionNone ||
		readClaudeAppliedHistory(rg.s, 2).RejectionCount != 0 {
		t.Error("the daemon charged a clipped, unattributed rejection to generation 2")
	}
	if step := watch.check(rg.d.now()); step != wakeClaimed {
		t.Fatalf("the first registration did not recover with its retained request timestamp: %d", step)
	}
	rg.at(failed.Add(15 * time.Second))
	rg.d.pollClaude(context.Background())
	if readClaudeAppliedHistory(rg.s, 1).RejectionCount != 1 || readClaudeAppliedHistory(rg.s, 2).RejectionCount != 0 {
		t.Fatal("the daemon did not use the request timestamp after it became available")
	}
}

func TestClaudeWakeWaitsThroughUnreadableState(t *testing.T) {
	for _, name := range []string{claudeWakeLoginFile, claudeWakeLaunchFile, claudeWakeClaimsName(wakeConversation)} {
		t.Run(name, func(t *testing.T) {
			rg := newWakeRig(t, protocol.ModeRemote, true, true)
			_, failed := rg.afterFailure()
			watch := rg.callback("StopFailure")
			if watch.check(failed) != wakeWait {
				t.Fatal("the hook did not start waiting")
			}
			path, moved := rg.s.statePath(name), rg.s.statePath(name+".aside")
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			if step := watch.check(failed.Add(5 * time.Second)); step != wakeWait {
				t.Errorf("missing state ended the wait: %d", step)
			}
			if err := os.Rename(moved, path); err != nil {
				t.Fatal(err)
			}
			publish(t, rg.live, projAccess(2, 9*time.Hour))
			rg.at(failed.Add(10 * time.Second))
			rg.d.syncClaudeAccess()
			if step := watch.check(rg.d.now()); step != wakeClaimed {
				t.Fatalf("the hook did not claim after the state came back: %d", step)
			}
		})
	}
}

func TestClaudeWakeNewConversationGetsItsOwnLedger(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	newConversation := "99999999-9999-4999-8999-999999999999"
	if err := initializeClaudeWakeClaims(rg.s.StateDir, Launch{ConversationID: newConversation}); err != nil {
		t.Fatalf("could not initialize a new conversation on the same volume: %v", err)
	}
	if _, err := readClaudeWakeClaims(rg.s.StateDir, newConversation); err != nil {
		t.Fatal(err)
	}
	if _, err := readClaudeWakeClaims(rg.s.StateDir, wakeConversation); err != nil {
		t.Fatal("the earlier conversation's ledger was lost")
	}
}

func TestClaudeWakeLaunchRemovesAbandonedSettings(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	stale := rg.s.statePath(claudeWakeSettingsName("fixture-older-launch"))
	user := rg.s.statePath("settings.json")
	for _, path := range []string{stale, user} {
		if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := Launch{TUI: true, ConversationID: wakeConversation, Dir: rg.launch.Dir,
		ClaudeWakeConfigDir: rg.s.ClaudeConfigDir, Unset: unsetForRemote}
	_, current, err := prepareClaudeWakeLaunch(l, rg.s.StateDir, "", "/synthetic/agentd", rg.d.now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("abandoned launch settings remain: %v", err)
	}
	for _, path := range []string{current, user} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("a current or user settings file was removed: %v", err)
		}
	}
}

func TestClaudeWakeTranscriptPollingIsBounded(t *testing.T) {
	for _, newerLogin := range []bool{false, true} {
		t.Run(fmt.Sprintf("new generation=%v", newerLogin), func(t *testing.T) {
			rg := newWakeRig(t, protocol.ModeRemote, true, true)
			_, failed := rg.afterFailure()
			watch := rg.callback("StopFailure")
			if watch.check(failed) != wakeWait {
				t.Fatal("the hook did not start waiting")
			}
			rg.appendTurn(userTurn(failed.Add(time.Second)))
			rg.at(failed.Add(2 * time.Second))
			if newerLogin {
				publish(t, rg.live, projAccess(2, 9*time.Hour))
				rg.d.syncClaudeAccess()
				if step := watch.check(rg.d.now()); step != wakeStop {
					t.Fatal("a new generation did not force a transcript check before a claim")
				}
				return
			}
			if step := watch.check(rg.d.now()); step != wakeWait {
				t.Fatal("the hook scanned the transcript before the five-second interval")
			}
			if step := watch.check(failed.Add(5 * time.Second)); step != wakeStop {
				t.Fatal("the scheduled transcript check missed the newer turn")
			}
		})
	}
}

func TestClaudeWakeReportsHeldWhenLedgerIsFull(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	claims := newClaudeWakeClaims(wakeConversation)
	for i := 1; i <= claudeWakeMaxFailures; i++ {
		at := failed.Add(-time.Duration(i) * time.Second)
		claims.Failures[fmt.Sprintf("failure-%d", at.UnixNano())] = claudeWakeFailure{
			At: at, Generation: uint64(i), ClaimedAt: at,
		}
	}
	claims.Generation = claudeWakeMaxFailures
	if err := claims.save(rg.s.StateDir); err != nil {
		t.Fatal(err)
	}
	rg.at(failed.Add(claudeWakeHookDelay))
	rg.d.observeClaudeWake()
	rg.d.observeClaudeWake()
	if strings.Contains(rg.logs.String(), wakeHookAbsent.message()) {
		t.Error("a full ledger was reported as an absent hook")
	}
	if got := strings.Count(rg.logs.String(), wakeLedgerFull.message()); got != 1 {
		t.Errorf("held reports with a full ledger = %d, want 1", got)
	}
	stored := rg.claims()
	if len(stored.Failures) != claudeWakeMaxFailures || stored.Generation != claims.Generation {
		t.Fatal("an unclaimed failure displaced a recorded claim")
	}
	watch := rg.callback("StopFailure")
	if watch.check(rg.d.now()) != wakeWait {
		t.Fatal("the new failure did not register and wait for a login")
	}
	stored = rg.claims()
	older := failed.Add(-time.Second)
	if len(stored.Failures) != 1 || stored.Generation != claims.Generation || !stored.RetiredThrough.Equal(older) {
		t.Fatal("compaction lost the claimed generation or the retired failure boundary")
	}
	rg.transcript(userTurn(older.Add(-time.Second)), revokedTurn(older))
	publish(t, rg.live, projAccess(claims.Generation+1, 9*time.Hour))
	rg.at(failed.Add(time.Minute))
	rg.d.syncClaudeAccess()
	replayed := rg.callback("StopFailure")
	if replayed.check(rg.d.now()) != wakeStop || rg.claims().Generation != claims.Generation {
		t.Fatal("a retired failure spent a claim with a later login")
	}
}

func TestClaudeWakePrunedFailureStaysRetiredAfterClockStep(t *testing.T) {
	rg := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := rg.afterFailure()
	turn := claudeWakeLastTurn(rg.launch)
	claims := rg.claims()
	claims.Generation = 1
	claims.Failures[turn.ID] = claudeWakeFailure{At: failed, Generation: 1, ClaimedAt: failed}
	claims.prune("later-failure", failed.Add(claudeWakeLimit))
	if err := claims.save(rg.s.StateDir); err != nil {
		t.Fatal(err)
	}
	publish(t, rg.live, projAccess(2, 9*time.Hour))
	rg.at(failed.Add(time.Minute))
	rg.d.syncClaudeAccess()
	watch := rg.callback("StopFailure")
	if watch.check(rg.d.now()) != wakeStop || rg.claims().Generation != 1 {
		t.Fatal("an expired, pruned failure reclaimed a wake after the clock moved back")
	}
}
