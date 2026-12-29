// Package agentrun is agent-run v2, the dev-env CLI (DESIGN-001 3.5, D-06,
// D-50): a client of the operator's /v1 API. Plan 01 builds `-p` (create a task
// session), `list`, `show`, `reap` and `fleet`; plan 02 adds `--local`,
// `attach` and `detach` (D-58), `suspend` and `resume` (D-60), and `log` and
// `msg` (D-65), and `rescue list` and `rescue restore` (D-67); DESIGN-025 adds
// `history list|show|read`. The other verbs of 3.5 arrive with the plans
// that build their routes.
//
// It imports the standard library, the API's wire types (internal/apiserver/apiv1),
// agentd's protocol constants, and the standard-library helpers
// internal/maintenancecontract, internal/version, and internal/tokenfile.
// It does not import the Kubernetes libraries, so the binary stays static and
// small. `make build` checks that.
package agentrun

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/coordinatorwait"
	"github.com/thaynes43/dev-env/internal/providerallowance"
	"github.com/thaynes43/dev-env/internal/usagecollector"
	"github.com/thaynes43/dev-env/internal/version"
)

// BinaryName is the command's name in messages.
const BinaryName = "agent-run"

// Exit codes (D-50). Agents branch on them, so each one means one thing.
const (
	// ExitOK: done.
	ExitOK = 0
	// ExitFailed: the API refused the request (400, 409, 422, 500 and the
	// like), answered something unexpected, or a created session failed.
	ExitFailed = 1
	// ExitUsage: a bad command, flag or argument. Nothing was sent.
	ExitUsage = 2
	// ExitAuth: agent-run found no way to reach or authenticate to the API,
	// or the API answered 401 or 403. Retrying the same call will not help.
	ExitAuth = 3
	// ExitNotFound: no such session (404).
	ExitNotFound = 4
	// ExitRetry: try again later. A limit was reached (429), or the API was
	// unavailable (503) or unreachable after agent-run's own retries. A one-shot
	// request exits ExitRetry only when nothing was sent: no token, no
	// port-forward, or a connection that was never made.
	ExitRetry = 5
	// ExitUnconfirmed: a one-shot request (msg, canary create or a --once read)
	// was sent and got no confirmed answer: the answer was lost, a 5xx, or an
	// unreadable receipt. agent-run sent it once and did not repeat it. A
	// message or create may have taken effect, so it must not be repeated
	// before its result is observed.
	ExitUnconfirmed = 6
	// ExitPending: accepted and pending, timed out with a handle, or owner action required.
	// It authorizes a status read, never a repeated handoff. ExitRetry means nothing was sent.
	ExitPending = 7
)

// Env is what the CLI reads from and writes to outside its arguments. Tests
// replace every part of it.
type Env struct {
	// WaitClock is the coordinator wait clock; nil uses the real clock.
	WaitClock coordinatorwait.Clock
	// CollectCodex is one bounded official read-only account/quota RPC exchange.
	CollectCodex   func(context.Context, string, func() time.Time) (providerallowance.CodexAccountCapture, error)
	Stdout, Stderr io.Writer
	// Stdin is read by --prompt-file -.
	Stdin io.Reader
	// Getenv reads an environment variable.
	Getenv func(string) string
	// Now is the clock.
	Now func() time.Time
	// Sleep waits for d or until ctx ends.
	Sleep func(ctx context.Context, d time.Duration) error
	// NewKey returns a fresh idempotency key for a create.
	NewKey func() string
	// SessionTokenFile is where a session pod's projected token for the
	// audience dev-env-operator is mounted, unless AGENTD_API_TOKEN_FILE says
	// otherwise.
	SessionTokenFile string
	// ServiceAccountDir holds a pod's own ServiceAccount token, namespace and
	// the cluster's CA, as the kubelet mounts them.
	ServiceAccountDir string
	// LookPath finds a program on PATH (kubectl for laptop access and exec).
	LookPath func(string) (string, error)
	// Run runs a program on the process's own terminal, with stdin as its
	// input, and returns its exit code; an error means it could not start.
	Run func(ctx context.Context, argv []string, stdin io.Reader) (int, error)
	// Output captures a bounded command response without exposing stderr.
	Output func(ctx context.Context, argv []string) ([]byte, error)
	// ExecOutput runs a program and returns its exit code and captured
	// streams. A non-nil error means it did not start.
	ExecOutput func(ctx context.Context, argv []string) (int, string, string, error)
	// RunCapture runs a program with stdin, passes its stderr through and
	// returns its exit code and bounded stdout. A non-nil error means it did
	// not start or its output exceeded the cap.
	RunCapture func(ctx context.Context, argv []string, stdin io.Reader, stderr io.Writer) (int, []byte, error)
	// PortForward starts a loopback forward and waits for its readiness. Stop
	// terminates and reaps it; the process also ends when ctx is canceled.
	PortForward func(ctx context.Context, argv []string) (address string, stop func(), err error)
}

// DefaultEnv is the process's own environment.
func DefaultEnv() Env {
	return Env{
		CollectCodex:      usagecollector.CollectCodex,
		Stdout:            os.Stdout,
		Stderr:            os.Stderr,
		Stdin:             os.Stdin,
		Getenv:            os.Getenv,
		Now:               time.Now,
		Sleep:             sleep,
		NewKey:            newKey,
		SessionTokenFile:  DefaultSessionTokenFile,
		ServiceAccountDir: DefaultServiceAccountDir,
		LookPath:          exec.LookPath,
		Run:               runProcess,
		Output:            commandOutput,
		ExecOutput:        execOutput,
		RunCapture:        runCapture,
		PortForward:       startPortForward,
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// newKey is "agent-run-" and 16 random hex digits: a label value, as the API
// requires of an idempotency key.
func newKey() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return BinaryName + "-" + hex.EncodeToString(b[:])
}

// exitError ends a command with a message and an exit code.
type exitError struct {
	code int
	msg  string
}

func (e *exitError) Error() string { return e.msg }

func fail(code int, format string, args ...any) error {
	return &exitError{code: code, msg: fmt.Sprintf(format, args...)}
}

func usageError(format string, args ...any) error {
	return fail(ExitUsage, format, args...)
}

// app is one run of the CLI.
type app struct {
	env      Env
	kube     *kubectlClient
	cleanups []func()
}

func (a *app) close() {
	for i := len(a.cleanups) - 1; i >= 0; i-- {
		a.cleanups[i]()
	}
	a.cleanups = nil
}

// Run runs the CLI on args, the arguments after the program name, and returns
// the exit code.
func Run(ctx context.Context, args []string, env Env) int {
	a := &app{env: env}
	defer a.close()
	err := a.dispatch(ctx, args)
	if err == nil {
		return ExitOK
	}
	var ee *exitError
	if !errors.As(err, &ee) {
		ee = &exitError{code: ExitFailed, msg: err.Error()}
	}
	if ee.msg != "" {
		a.errf("%s", ee.msg)
	}
	return ee.code
}

// errf writes one message to stderr, prefixed with the command's name.
func (a *app) errf(format string, args ...any) {
	_, _ = fmt.Fprintf(a.env.Stderr, BinaryName+": "+format+"\n", args...)
}

func (a *app) dispatch(ctx context.Context, args []string) error {
	if len(args) == 0 {
		_, _ = io.WriteString(a.env.Stderr, usageText)
		return &exitError{code: ExitUsage}
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "version", "--version":
		if len(rest) > 0 {
			return usageError("version takes no arguments, got %q", rest)
		}
		_, _ = fmt.Fprintln(a.env.Stdout, version.Get().String(BinaryName))
		return nil
	case "help", "-h", "--help":
		return a.help(rest)
	case "rc":
		return a.rc(ctx, rest)
	case "thread":
		return a.thread(ctx, rest)
	case "coordinator":
		return a.coordinator(ctx, rest)
	case "run":
		return a.create(ctx, rest)
	case "preflight":
		return a.preflight(ctx, rest)
	case "list":
		return a.list(ctx, rest)
	case "inbox":
		return a.inbox(ctx, rest)
	case "parent":
		return a.parent(ctx, rest)
	case "publish":
		return a.publish(ctx, rest)
	case "instruction":
		return a.instruction(ctx, rest)
	case "directory":
		return a.directory(ctx, rest)
	case "canary":
		return a.canary(ctx, rest)
	case "report":
		return a.report(ctx, rest)
	case "show":
		return a.show(ctx, rest)
	case "usage":
		return a.usage(ctx, rest)
	case "usage-source":
		return a.usageSource(ctx, rest)
	case "usage-export":
		return a.usageExport(ctx, rest)
	case "reap":
		return a.reap(ctx, rest)
	case "fleet":
		return a.fleet(ctx, rest)
	case "suspend":
		return a.suspend(ctx, rest)
	case "title":
		return a.title(ctx, rest)
	case "raise":
		return a.raise(ctx, rest)
	case "resume":
		return a.resume(ctx, rest)
	case "resize":
		return a.resize(ctx, rest)
	case "log":
		return a.log(ctx, rest)
	case "msg":
		return a.msg(ctx, rest)
	case "rescue":
		return a.rescue(ctx, rest)
	case "history":
		return a.history(ctx, rest)
	case "grant":
		return a.grant(ctx, rest)
	case "budget":
		return a.budget(ctx, rest)
	case "mcp":
		return a.mcp(ctx, rest)
	case "pages-mcp":
		return a.pagesMCP(ctx, rest)
	case "breakglass":
		return a.breakglass(ctx, rest)
	case "declare-activity":
		return a.declareActivity(ctx, rest)
	case "attach":
		return a.attach(ctx, rest)
	case "detach":
		return a.detach(ctx, rest)
	case "login":
		return a.login(ctx, rest)
	case "pair":
		return a.pair(ctx, rest)
	case "auth":
		return a.auth(ctx, rest)
	case "keeper-login":
		return a.keeperLogin(ctx, rest)
	case "maintenance":
		return a.maintenance(ctx, rest)
	case "pages":
		return a.pages(ctx, rest)
	case "remind":
		return a.remind(ctx, rest)
	case "schedule":
		return a.schedule(ctx, rest)
	case "codex-host":
		return a.codexHost(ctx, rest)
	}
	if msg, ok := notYet[cmd]; ok {
		return usageError("%s", msg)
	}
	// v1's form: flags first, or the repository as the first word. A word one
	// or two letters from a command is a typo, as v1 says too; a repository
	// with such a name is given with --repo.
	if !strings.HasPrefix(cmd, "-") {
		if near := nearestCommand(cmd); near != "" {
			return usageError("unknown command %q; did you mean %q? For a repository named %s, use --repo %s", cmd, near, cmd, cmd)
		}
	}
	return a.create(ctx, args)
}

// commands are the words agent-run takes first, built or not yet.
var commands = []string{"run", "preflight", "rc", "thread", "codex-host", "coordinator", "list", "inbox", "publish", "instruction", "directory", "canary", "show", "title", "raise", "usage", "usage-source", "usage-export", "log", "msg", "reap", "suspend", "resume", "rescue", "history", "grant", "budget", "mcp", "pages-mcp", "breakglass", "declare-activity", "maintenance", "pages", "remind", "schedule", "fleet", "version", "help", "attach", "detach", "login", "pair", "auth", "keeper-login", "prune", "sweep", "codex-remote"}

// nearestCommand is the command within two edits of word, or "". The
// distance must also be shorter than the command, so a short repository name
// is not taken for a typo of a two-letter command ("a" is not "rc").
func nearestCommand(word string) string {
	best, bestD := "", 3
	for _, c := range commands {
		if d := editDistance(word, c); d < bestD && d < len(c) {
			best, bestD = c, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance between a and b.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	cur := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev, cur = cur, prev
	}
	return prev[len(b)]
}

// notYet answers v1's verbs that v2 has not built yet, or dropped.
var notYet = map[string]string{
	"prune":        "prune is gone in v2: the operator reaps sessions itself (DESIGN-001 4.3), and agent-run reap <name> reaps one now",
	"sweep":        "sweep is gone in v2: the operator reaps sessions itself (DESIGN-001 4.3), and agent-run reap <name> reaps one now",
	"codex-remote": "codex-remote is v1's pod-level daemon, which v1's agent-run in the dev-env pod still runs; in v2 start agent-run --agent codex --interactive --model <id> and pair a phone with agent-run pair <name>",
}

func (a *app) help(args []string) error {
	if len(args) == 0 {
		_, _ = io.WriteString(a.env.Stdout, usageText)
		return nil
	}
	if len(args) == 2 && args[0] == "coordinator" {
		args = []string{strings.Join(args, " ")}
	}
	if len(args) > 1 {
		return usageError("help takes one command, got %q", args)
	}
	text, ok := commandHelp[args[0]]
	if !ok {
		return usageError("no command %q; agent-run help lists the commands", args[0])
	}
	_, _ = io.WriteString(a.env.Stdout, text)
	return nil
}
