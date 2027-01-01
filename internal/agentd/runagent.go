package agentd

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// drainWait is how long run-agent reads the CLI's output after it exits.
var drainWait = 5 * time.Second

// beforeTaskInstructionPublish is nil in production. Tests receive the launch
// value that registration will publish.
var beforeTaskInstructionPublish func(Launch)

// maxStreamLine is the longest stream-json line run-agent parses.
var maxStreamLine = 16 << 20

// runAgentNow is run-agent's clock for its start fence; tests replace it.
var runAgentNow = time.Now

// beforeProviderSpawn is nil in production. Tests pause there, between the
// launch record and the provider spawn, to prove the start fence (N2).
var beforeProviderSpawn func(Launch)

// beforeTaskStart is nil in production. Tests pause after the final fence,
// immediately before the task start and its PID publication.
var beforeTaskStart func()

// beforeTaskPIDRecord is nil in production. Tests hold an owned task before
// its identity is published, including a leader that has already exited.
var beforeTaskPIDRecord func(int)

// beforeTaskResultWrite is nil in production. Tests hold end-of-task work
// after Wait to prove a stop leaves the launcher able to retain its result.
var beforeTaskResultWrite func()

// startRefused is ~/.agentd/start-refused.json: run-agent refused to spawn the
// provider of the launch it names: its deadline passed, or the pre-flight's
// start lock or group cleanup was unconfirmed (DESIGN-064 5.9 and 6.9).
// The status reports the launch failed once no owned group remains, so the
// operator closes the session agent-failed; no task result or TUI exit is
// written, since no provider ran.
type startRefused struct {
	Reason         string    `json:"reason"`
	At             time.Time `json:"at"`
	ConversationID string    `json:"conversationId"`
	BootID         string    `json:"bootId"`
}

// spawnFence is run-agent's start fence, called immediately before each
// provider spawn: a launch that carries a start deadline (only a summoned
// session's first launch does) spawns nothing at or past it, and records why.
// A launch without one, every ordinary launch and every older record, spawns
// as before. It returns why it refused, or "".
func spawnFence(l Launch, stateDir string) string {
	if beforeProviderSpawn != nil {
		beforeProviderSpawn(l)
	}
	return checkSpawnFence(l, stateDir)
}

func checkSpawnFence(l Launch, stateDir string) string {
	if why := preflightStopRefusal(l, stateDir); why != "" {
		return why
	}
	if l.StartDeadline == "" {
		return ""
	}
	now := runAgentNow()
	why := startDeadlineRefusal(l.StartDeadline, false, now)
	if why == "" {
		return ""
	}
	writeStartRefused(l, stateDir, why, now)
	return why
}

// writeStartRefused records the start fence's refusal of l's provider spawn:
// spawnFence's, or the model pre-flight's deadline, lock or group refusal
// (DESIGN-064 6.9). These are never typed model failures.
func writeStartRefused(l Launch, stateDir, why string, now time.Time) {
	_ = writeJSONFile(filepath.Join(stateDir, startRefusedFile), startRefused{Reason: why, At: now.UTC(), ConversationID: l.ConversationID, BootID: l.BootID})
}

// taskResult is ~/.agentd/task-result.json, written when the agent exits.
type taskResult struct {
	protocol.TaskResult
	StartedAt        time.Time                  `json:"startedAt"`
	ConversationID   string                     `json:"conversationId"`
	BootID           string                     `json:"bootId"`
	Usage            *protocol.Usage            `json:"usage,omitempty"`
	UsageObservation *protocol.UsageObservation `json:"usageObservation,omitempty"`
	TaskOutcome      *protocol.TaskOutcome      `json:"taskOutcome,omitempty"`
}

// agentPid is ~/.agentd/agent.pid: the agent CLI's pid and its start time, so
// a pid reused after a container restart is never mistaken for the agent.
type agentPid struct {
	Pid   int    `json:"pid"`
	Start string `json:"start"`
}

// tuiExit is ~/.agentd/tui-exit.json: how the latest TUI run ended (D-58).
type tuiExit struct {
	ExitCode       int       `json:"exitCode"`
	StartedAt      time.Time `json:"startedAt"`
	FinishedAt     time.Time `json:"finishedAt"`
	ConversationID string    `json:"conversationId"`
	BootID         string    `json:"bootId"`
}

// RunAgent is `agentd run-agent --launch <file>`, the process in the tmux
// pane (D-42). It runs the agent CLI with the prompt on stdin, writes a
// readable log to the pane and the task log, keeps the raw stream-json, stops
// the task at its timeout, forwards a SIGTERM, SIGINT or SIGHUP it receives to
// the CLI, and writes the result file when the CLI exits. It returns the
// CLI's exit code. A TUI launch (D-58) runs the CLI on the pane's terminal
// instead (runTUI).
func RunAgent(launchPath string, pane io.Writer, signals <-chan os.Signal, stopGrace time.Duration) int {
	var l Launch
	if err := readJSONFile(launchPath, &l); err != nil {
		_, _ = fmt.Fprintf(pane, "agentd run-agent: %v\n", err)
		return 1
	}
	if len(l.Argv) == 0 {
		_, _ = fmt.Fprintln(pane, "agentd run-agent: the launch has no command")
		return 1
	}
	if l.Provider == protocol.AgentCodex {
		if err := verifyManagedCodexCLI(l); err != nil {
			_, _ = fmt.Fprintln(pane, err)
			return 1
		}
	}
	stateDir := filepath.Dir(launchPath)
	if err := claimPreflight(l, stateDir); err != nil {
		_, _ = fmt.Fprintln(pane, "agentd: the summoned first launch is already claimed or its claim is unconfirmed")
		return 1
	}
	var res streamResult
	// Use the original launch model, even when preflight changes the spawned
	// argv or the CLI reports a different model in its init event.
	res.requestedModel, _ = argvFlagValue(l.Argv, claudeValueFlags[claudeFlagModel])
	if l.UsageSource != nil {
		res.requestedModel = l.UsageSource.RequestedModel
	}
	protocolRefused := false
	nativeLease, err := beginNativeInvocation(l, stateDir)
	if err != nil {
		_, _ = fmt.Fprintln(pane, "agentd run-agent: native invocation admission refused")
		return 1
	}
	if nativeLease != nil {
		defer nativeLease.unlock()
	}
	capture, err := beginManagedCapture(l, stateDir)
	if err != nil {
		_, _ = fmt.Fprintln(pane, "agentd: managed output invocation is unconfirmed")
		return 1
	}
	defer func() {
		if err := capture.finish(l, res.Seen && !res.IsError && !protocolRefused); errors.Is(err, ErrContextLimit) {
			_, _ = fmt.Fprintln(pane, "agentd: managed output publication refused:", err)
		} else if err != nil {
			_, _ = fmt.Fprintln(pane, "agentd: managed output retention or publication is unconfirmed")
		}
	}()
	if l.TUI {
		return runTUI(l, stateDir, os.Stdin, pane, signals, stopGrace, nativeLease)
	}
	if err := beginInitialUsage(l, stateDir); err != nil {
		_, _ = fmt.Fprintln(pane, "agentd: original initial usage intent is unconfirmed")
		return 1
	}

	logf, err := os.OpenFile(l.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		_, _ = fmt.Fprintf(pane, "agentd run-agent: task log: %v\n", err)
		return 1
	}
	defer func() { _ = logf.Close() }()
	events, err := os.OpenFile(l.EventsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		_, _ = fmt.Fprintf(pane, "agentd run-agent: events file: %v\n", err)
		return 1
	}
	defer func() { _ = events.Close() }()
	out := &lockedWriter{w: io.MultiWriter(pane, logf)}
	if l.Provider == protocol.AgentCursor {
		// DESIGN-058: the Cursor CLI updates itself by default. A launcher that
		// no longer reports the pin fails the task with that reason, recorded
		// like a start failure, and is never run.
		if err := verifyCursorCLI(l); err != nil {
			started := time.Now().UTC()
			_, _ = fmt.Fprintf(out, "[agentd] task %s: %v\n", l.Session, err)
			writeResult(stateDir, l, started, 1, false, streamResult{Subtype: "cli_version_mismatch", IsError: true}, false)
			_, _ = fmt.Fprintf(out, "TASK-EXIT:%d\n", 1)
			return 1
		}
	}

	// A summoned task's model pre-flight (DESIGN-064 6.9, OP791): only its
	// first launch carries Preflight. It runs inside the start fence, and
	// when no model answered nothing starts. The launch value l is not
	// changed: only the spawned argv names the model that answered.
	argv, fallbackCause := l.Argv, ""
	if l.Preflight != nil {
		note := func(format string, a ...any) {
			_, _ = fmt.Fprintf(out, "[agentd] task %s: "+format+"\n", append([]any{l.Session}, a...)...)
		}
		model, cause, ok := runPreflight(l, stateDir, note, signals)
		if !ok {
			return 1
		}
		argv, fallbackCause = withModel(l.Argv, preflightModelArg(l.Argv, l.Preflight.Model), model), cause
	}

	// Only native stdout enters the event parser. Stderr remains diagnostic,
	// with bounded draining even when a child inherits the descriptor.
	pr, pw, err := os.Pipe()
	if err != nil {
		_, _ = fmt.Fprintf(out, "agentd run-agent: %v\n", err)
		return 1
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = l.Dir
	cmd.Env = agentEnv(os.Environ(), l)
	cmd.Stdin = strings.NewReader(l.Prompt)
	cmd.Stdout, cmd.Stderr = pw, out
	cmd.WaitDelay = drainWait
	// Its own process group, so a timeout can stop the CLI's children too.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	started := time.Now().UTC()
	_, _ = fmt.Fprintf(out, "[agentd] task %s started %s, conversation %s\n", l.Session, started.Format(time.RFC3339), l.ConversationID)
	if l.UsageSource != nil {
		_, _ = fmt.Fprintf(out, "[agentd] requested model %s; actual model Unknown\n", l.UsageSource.RequestedModel)
	}
	if err := nativeLease.beforeSpawn(l, started); err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_, _ = fmt.Fprintln(out, "agentd: shared writer proof changed before spawn")
		return 1
	}
	if beforeProviderSpawn != nil {
		beforeProviderSpawn(l)
	}
	unlockSpawn, err := preflightSpawnLock(l, stateDir)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		_, _ = fmt.Fprintln(out, "agentd: the summoned start lock is unconfirmed")
		return 1
	}
	clearPending := func() {
		if err := recordPreflightTaskPending(l, stateDir, false); err != nil {
			_, _ = fmt.Fprintln(out, "agentd: the pre-flight's task-start intent could not be settled")
		}
	}
	recordStarted := func() bool {
		if l.Preflight != nil {
			if err := recordPreflightStarted(l, stateDir, argv[preflightModelArg(l.Argv, l.Preflight.Model)], fallbackCause); err != nil {
				_, _ = fmt.Fprintln(out, "agentd: the pre-flight's started record could not be written; retaining the task PID until settlement")
				return false
			}
		}
		return true
	}
	if err := recordPreflightTaskPending(l, stateDir, true); err != nil {
		unlockSpawn()
		_ = pr.Close()
		_ = pw.Close()
		_, _ = fmt.Fprintln(out, "agentd: the summoned task start intent is unconfirmed")
		return 1
	}
	if why := checkSpawnFence(l, stateDir); why != "" {
		clearPending() // no task was started.
		unlockSpawn()
		_ = pr.Close()
		_ = pw.Close()
		_, _ = fmt.Fprintf(out, "[agentd] task %s: %s; the provider was not started (DESIGN-064 5.9)\n", l.Session, why)
		return 1
	}
	if beforeTaskStart != nil {
		beforeTaskStart()
	}
	if err := cmd.Start(); err != nil {
		clearPending() // Start created no child.
		unlockSpawn()
		_ = pr.Close()
		_ = pw.Close()
		_, _ = fmt.Fprintf(out, "agentd run-agent: start %s: %v\n", l.Argv[0], err)
		writeResult(stateDir, l, started, 127, false, streamResult{}, false)
		_, _ = fmt.Fprintf(out, "TASK-EXIT:%d\n", 127)
		return 127
	}
	if beforeTaskPIDRecord != nil {
		beforeTaskPIDRecord(cmd.Process.Pid)
	}
	_ = pw.Close()
	pid := cmd.Process.Pid
	var pidErr error
	if l.Preflight != nil {
		pidErr = publishPreflightTaskPID(stateDir, pid)
	} else {
		pidErr = writeJSONFile(filepath.Join(stateDir, pidFile), agentPid{Pid: pid, Start: procStartTime(pid)})
	}
	if pidErr != nil && l.Preflight != nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
		gone := waitNativeGroupAbsent(pid, stopKillWait)
		if gone {
			clearPending()
		}
		_ = pr.Close()
		unlockSpawn()
		_, _ = fmt.Fprintf(out, "agentd: task PID publication failed; task group absence confirmed: %t\n", gone)
		return 1
	}
	recordStarted() // a failed write is retried after Wait, before removing agent.pid.
	unlockSpawn()
	if err := nativeLease.recordStarted(l, pid); err != nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
		_ = nativeLease.afterWait(l, cmd.ProcessState, pid, time.Now())
		_ = pr.Close()
		_ = os.Remove(filepath.Join(stateDir, pidFile))
		_, _ = fmt.Fprintln(out, "[agentd] native startup receipt is unconfirmed")
		return 1
	}

	// registrationLaunch is taken before the stdout reader can publish a native
	// Codex thread into l. persistCodexThread writes ConversationID and
	// NativeThreadConfirmed on that same value. Passing l into registration
	// would copy those fields while they are being written. The snapshot is
	// the registration view. Thread persistence, served-model lookup, the end
	// post, and the task result read l only after that reader has finished.
	registrationLaunch := l
	stopMemoryGuard := startAgentMemoryGuard(registrationLaunch, stateDir, cmd.Process, pidErr == nil, pane)
	defer stopMemoryGuard()
	taskTimeout := l.Timeout
	codex := codexStream{capture: capture}
	cursor := cursorStream{}
	parseFailed := make(chan error, 1)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		sc := bufio.NewScanner(pr)
		if l.Provider == protocol.AgentCodex {
			sc.Split(codexJSONLine)
		}
		sc.Buffer(make([]byte, 0, min(64<<10, maxStreamLine)), maxStreamLine)
		for sc.Scan() {
			line := sc.Bytes()
			_, _ = events.Write(append(append([]byte(nil), line...), '\n'))
			switch l.Provider {
			case protocol.AgentCodex:
				if err := codex.line(line, launchPath, &l, out, &res); err != nil {
					codex.failed = true
					protocolRefused = true
					parseFailed <- err
					_, _ = io.Copy(io.Discard, pr)
					return
				}
			case protocol.AgentCursor:
				cursor.line(line, out, &res)
			default:
				// Claude, including legacy launches that record no provider.
				renderStreamLine(line, out, &res)
				capture.claude(line)
			}
		}
		if err := sc.Err(); err != nil {
			if capture != nil {
				capture.unknown = true
			}
			if l.Provider == protocol.AgentCodex {
				codex.failed = true
				protocolRefused = true
				parseFailed <- errors.New("native Codex output is truncated or exceeds the line bound")
				_, _ = io.Copy(io.Discard, pr)
				return
			}
			// A line too long to parse: keep the rest of the output in the
			// events file, unparsed, so the CLI never blocks on a full pipe.
			_, _ = fmt.Fprintf(out, "[agentd] output no longer parsed: %v\n", err)
			_, _ = io.Copy(events, pr)
		}
	}()
	waitDone := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		stopMemoryGuard()
		waitDone <- err
	}()

	var mu sync.Mutex
	timedOut := false
	var killTimer *time.Timer
	stop := func(why string) {
		stopMemoryGuard()
		mu.Lock()
		defer mu.Unlock()
		if killTimer != nil {
			return
		}
		_, _ = fmt.Fprintf(out, "[agentd] %s: SIGTERM to the agent (pid %d)\n", why, pid)
		_ = syscall.Kill(pid, syscall.SIGTERM)
		killTimer = time.AfterFunc(stopGrace, func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
	}
	exited := make(chan struct{})
	var timeout <-chan time.Time
	if taskTimeout > 0 {
		t := time.NewTimer(taskTimeout)
		defer t.Stop()
		timeout = t.C
	}
	go func() {
		for {
			select {
			case <-exited:
				return
			case s := <-signals:
				stop("received " + s.String())
			case <-timeout:
				mu.Lock()
				timedOut = true
				mu.Unlock()
				stop("limits.timeout " + taskTimeout.String() + " reached")
				timeout = nil
			}
		}
	}()

	// Registration is the live Running record's authenticated attempt. It is
	// not consumption. An absent API origin leaves the local lifecycle alone.
	// toPublish is the pre-reader snapshot. persistCodexThread may already
	// have changed l; this value does not alias those fields.
	toPublish := registrationLaunch
	if beforeTaskInstructionPublish != nil {
		beforeTaskInstructionPublish(toPublish)
	}
	instructionErr := publishTaskInstruction(nativeLease, toPublish, false, nil, pid)
	if instructionErr != nil {
		stop("native instruction attempt is unconfirmed")
	}

	var werr error
	var perr error
	select {
	case werr = <-waitDone:
	case perr = <-parseFailed:
		why := "native Codex protocol refused"
		if perr != nil {
			why += ": " + perr.Error()
		}
		stop(why)
		werr = <-waitDone
	}
	close(exited)
	mu.Lock()
	if killTimer != nil {
		killTimer.Stop()
	}
	mu.Unlock()
	// Drain what the CLI wrote; a leftover child holding the pipe is killed.
	select {
	case <-readDone:
	case <-time.After(drainWait):
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		select {
		case <-readDone:
		case <-time.After(drainWait):
			_ = pr.Close()
			<-readDone
		}
	}
	_ = pr.Close()
	if perr == nil {
		select {
		case perr = <-parseFailed:
		default:
		}
	}
	code := exitCode(cmd, werr)
	if l.Provider == protocol.AgentCodex && (protocolRefused || perr != nil || !codex.thread || !codex.terminal) {
		res.Seen, res.IsError, res.Subtype = true, true, "native_protocol_refused"
		if code == 0 {
			code = 1
		}
		cause := "parser_refused"
		if perr != nil {
			if codex.terminal {
				if errors.Is(perr, errSecondCodexTerminal) || errors.Is(perr, errInvalidCodexCompletion) {
					cause = "second_terminal"
				}
			}
		} else if !codex.thread {
			cause = "missing_thread"
		} else if !codex.terminal {
			cause = "missing_terminal"
		}
		_, _ = fmt.Fprintf(out, "[agentd] native Codex protocol cause: %s\n", cause)
	}
	if l.Provider == protocol.AgentCodex && codex.failed && code == 0 {
		code = 1
	}
	// DESIGN-058: Cursor may end its stream early without a result event when
	// it fails. A stream with no result is a failed task, whatever the exit.
	if l.Provider == protocol.AgentCursor && !cursor.result {
		res.IsError, res.Subtype = true, "missing_result"
		if code == 0 {
			code = 1
		}
		_, _ = fmt.Fprintln(out, "[agentd] the Cursor stream ended without a result event, so the task failed")
	}
	// The exec stream names no served model; the thread's rollout does.
	if l.Provider == protocol.AgentCodex && res.Seen && !protocolRefused && codex.thread && codex.terminal {
		if applyCodexRolloutModels(&res.Observation, l) {
			_, _ = fmt.Fprintf(out, "[agentd] %s\n", servedModelsText(res.Observation.ServedModels))
		}
	}
	mu.Lock()
	to := timedOut
	mu.Unlock()
	if capture != nil && (code != 0 || to) {
		capture.unknown = true
	}
	if err := nativeLease.afterWait(l, cmd.ProcessState, pid, time.Now()); err != nil {
		_, _ = fmt.Fprintln(out, "[agentd] native continuation receipt is unconfirmed")
		if code == 0 {
			code = 1
		}
	} else if err := publishTaskInstruction(nativeLease, l, true, cmd.ProcessState, pid); err != nil {
		if errors.Is(err, errInstructionEndUnconfirmed) {
			noteInstructionEndUnconfirmed(l)
			_, _ = fmt.Fprintln(out, "[agentd] native instruction attempt end is unconfirmed")
		} else {
			_, _ = fmt.Fprintln(out, "[agentd] native instruction exit evidence is unconfirmed")
			if code == 0 {
				code = 1
			}
		}
	}
	if instructionErr != nil && code == 0 {
		code = 1
	}
	if beforeTaskResultWrite != nil {
		beforeTaskResultWrite()
	}
	settled := recordStarted()
	writeResult(stateDir, l, started, code, to, res, true)
	if settled {
		_ = os.Remove(filepath.Join(stateDir, pidFile))
	}
	_, _ = fmt.Fprintf(out, "TASK-EXIT:%d\n", code)
	return code
}

// runTUI runs the agent CLI interactively on the pane's terminal (D-58): its
// stdin, stdout and stderr are the pane's, and its process group becomes the
// terminal's foreground group, so it reads the keyboard of whoever attaches.
// Like a task, it records the CLI's pid for the pod's SIGTERM and the rescue's
// stop, and forwards the signals run-agent gets; when the CLI exits it records
// the exit in tui-exit.json. Nothing is parsed or logged from a TUI, whose
// screen is not a log.
func runTUI(l Launch, stateDir string, tty *os.File, pane io.Writer, signals <-chan os.Signal, stopGrace time.Duration, nativeLease *nativeInvocationLease) int {
	note := func(format string, a ...any) {
		line := "[agentd] " + fmt.Sprintf(format, a...) + "\n"
		_, _ = io.WriteString(pane, line)
		if f, err := os.OpenFile(l.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, _ = io.WriteString(f, time.Now().UTC().Format(time.RFC3339)+" "+line)
			_ = f.Close()
		}
	}
	argv := l.Argv
	var wake claudeWakeLaunch
	if l.ClaudeWakeConfigDir != "" {
		self, err := os.Executable()
		if err == nil {
			var settingsPath string
			wake, settingsPath, err = prepareClaudeWakeLaunch(l, stateDir, os.Getenv("XDG_RUNTIME_DIR"), self, time.Now())
			if err == nil {
				defer func() { _ = os.Remove(settingsPath) }()
				argv = append([]string{l.Argv[0], "--settings", settingsPath}, l.Argv[1:]...)
			}
		}
		if err != nil {
			note("Claude wake settings could not be written")
		}
	}
	if wake.ID == "" && (l.Provider == "" || l.Provider == protocol.AgentClaude) {
		// A pod-owned login may launch a Claude TUI without the wake hooks.
		self, _ := os.Executable()
		hooks := make(map[string][]claudeWakeMatcher)
		addClaudeTmpHooks(hooks, self, l.ClaudeTmpRuntimeDir)
		if len(hooks) != 0 {
			settings, err := json.Marshal(struct {
				Hooks map[string][]claudeWakeMatcher `json:"hooks"`
			}{Hooks: hooks})
			if err == nil {
				argv = append([]string{l.Argv[0], "--settings", string(settings)}, l.Argv[1:]...)
			}
		}
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = l.Dir
	cmd.Env = agentEnv(os.Environ(), l)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = tty, pane, pane
	// Its own process group, so a stop reaches the CLI's children too, made
	// the terminal's foreground group when there is a terminal: a background
	// group that reads the terminal is stopped (SIGTTIN).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if isTerminal(tty) {
		cmd.SysProcAttr.Foreground = true
		cmd.SysProcAttr.Ctty = 0
	}
	started := time.Now().UTC()
	what := "started"
	if l.Resume {
		what = "resumed"
	}
	note("%s: conversation %s %s in the TUI", l.Session, l.ConversationID, what)
	record := func(code int) {
		_ = writeJSONFile(filepath.Join(stateDir, tuiExitFile), tuiExit{
			ExitCode: code, StartedAt: started, FinishedAt: time.Now().UTC(), ConversationID: l.ConversationID, BootID: l.BootID,
		})
		_ = os.Remove(filepath.Join(stateDir, pidFile))
	}
	if err := nativeLease.beforeSpawn(l, started); err != nil {
		note("shared writer proof changed before spawn")
		record(1)
		return 1
	}
	if why := spawnFence(l, stateDir); why != "" {
		// No TUI exit is recorded: no provider ran, and the status reports
		// the refusal (start-refused.json) as a failed launch.
		note("%s: %s; the provider was not started (DESIGN-064 5.9)", l.Session, why)
		return 1
	}
	if err := cmd.Start(); err != nil {
		note("start %s: %v", l.Argv[0], err)
		record(127)
		return 127
	}
	pid := cmd.Process.Pid
	identity := agentPid{Pid: pid, Start: procStartTime(pid)}
	pidErr := writeJSONFile(filepath.Join(stateDir, pidFile), identity)
	if wake.ID != "" {
		wake.CLI = identity
		if err := saveClaudeWakeLaunch(stateDir, wake, nil, nil); err != nil {
			note("Claude wake launch could not be confirmed")
		}
	}
	if err := nativeLease.recordStarted(l, pid); err != nil {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
		_ = nativeLease.afterWait(l, cmd.ProcessState, pid, time.Now())
		record(1)
		note("native startup receipt is unconfirmed")
		return 1
	}
	stopMemoryGuard := startAgentMemoryGuard(l, stateDir, cmd.Process, pidErr == nil, pane)
	defer stopMemoryGuard()
	if err := publishTaskInstruction(nativeLease, l, false, nil, pid); err != nil {
		stopMemoryGuard()
		_ = syscall.Kill(-pid, syscall.SIGKILL)
		_ = cmd.Wait()
		if nativeLease.afterWait(l, cmd.ProcessState, pid, time.Now()) == nil {
			if endErr := publishTaskInstruction(nativeLease, l, true, cmd.ProcessState, pid); errors.Is(endErr, errInstructionEndUnconfirmed) {
				noteInstructionEndUnconfirmed(l)
			}
		}
		record(1)
		note("native instruction attempt is unconfirmed")
		return 1
	}

	waitDone := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		stopMemoryGuard()
		waitDone <- err
	}()
	exited := make(chan struct{})
	var mu sync.Mutex
	var killTimer *time.Timer
	go func() {
		for {
			select {
			case <-exited:
				return
			case sig := <-signals:
				stopMemoryGuard()
				mu.Lock()
				if killTimer == nil {
					note("received %s: SIGTERM to the agent (pid %d)", sig, pid)
					_ = syscall.Kill(pid, syscall.SIGTERM)
					killTimer = time.AfterFunc(stopGrace, func() { _ = syscall.Kill(-pid, syscall.SIGKILL) })
				}
				mu.Unlock()
			}
		}
	}()
	werr := <-waitDone
	close(exited)
	mu.Lock()
	if killTimer != nil {
		killTimer.Stop()
	}
	mu.Unlock()
	code := exitCode(cmd, werr)
	if err := nativeLease.afterWait(l, cmd.ProcessState, pid, time.Now()); err != nil {
		note("native continuation receipt is unconfirmed")
		if code == 0 {
			code = 1
		}
	} else if err := publishTaskInstruction(nativeLease, l, true, cmd.ProcessState, pid); err != nil {
		if errors.Is(err, errInstructionEndUnconfirmed) {
			noteInstructionEndUnconfirmed(l)
			note("native instruction attempt end is unconfirmed")
		} else {
			note("native instruction exit evidence is unconfirmed")
			if code == 0 {
				code = 1
			}
		}
	}
	record(code)
	note("%s: the TUI exited (%d)", l.Session, code)
	return code
}

// isTerminal reports whether f is a terminal.
func isTerminal(f *os.File) bool {
	var t syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&t)))
	return errno == 0
}

// exitCode is the CLI's exit code, or 128+signal when a signal ended it.
func exitCode(cmd *exec.Cmd, err error) int {
	if cmd.ProcessState == nil {
		return 1
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return 1
	}
	return cmd.ProcessState.ExitCode()
}

func writeResult(stateDir string, l Launch, started time.Time, code int, timedOut bool, res streamResult, waited bool) {
	tr := taskResult{
		TaskResult: protocol.TaskResult{
			ExitCode:   code,
			FinishedAt: time.Now().UTC(),
			TimedOut:   timedOut,
			Subtype:    res.Subtype,
			IsError:    res.IsError,
			NumTurns:   res.NumTurns,
		},
		StartedAt:      started,
		ConversationID: l.ConversationID,
		BootID:         l.BootID,
	}
	if waited && confirmedInitialUsage(l, stateDir) {
		source := *l.UsageSource
		tr.ExitSource = &source
	}
	// Cursor reports no usage (DESIGN-058): its task result carries none, so
	// no zero can read as a measured count or cost.
	if res.Seen && l.Provider != protocol.AgentCursor {
		u := res.Usage
		tr.Usage = &u
	}
	if waited {
		tr.TaskOutcome = readTaskOutcome(stateDir, l)
	}
	tr.UsageObservation = retainInitialUsage(l, stateDir, res, tr.FinishedAt, code != 0 || timedOut)
	if l.UsageSource != nil {
		data, err := json.Marshal(tr)
		if err == nil {
			_ = projectSyncExclusiveFile(filepath.Join(stateDir, resultFile), data)
		}
	} else {
		_ = writeJSONFile(filepath.Join(stateDir, resultFile), tr)
	}
}

// agentEnv is the pane's environment minus Launch.Unset, plus Launch.Env.
func agentEnv(base []string, l Launch) []string {
	out := make([]string, 0, len(base)+len(l.Env))
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if slices.Contains(l.Unset, k) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, l.Env...)
}

// procStartTime is field 22 of /proc/<pid>/stat, the process's start time in
// clock ticks since boot; "" when the process is gone.
func procStartTime(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	// The command name (field 2) is in parentheses and may hold spaces.
	i := strings.LastIndexByte(string(data), ')')
	if i < 0 {
		return ""
	}
	fields := strings.Fields(string(data)[i+1:])
	// fields[0] is field 3 (state); field 22 is fields[19].
	if len(fields) < 20 || fields[0] == "Z" {
		return ""
	}
	return fields[19]
}

// pidAlive reports whether the recorded agent process is still the same live
// process.
func pidAlive(p agentPid) bool {
	return p.Pid > 0 && p.Start != "" && procStartTime(p.Pid) == p.Start
}

// lockedWriter serialises writes from the stdout renderer and the stderr copy.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}
