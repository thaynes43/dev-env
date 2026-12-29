// Command agentd is the supervisor inside each session pod, a child of tini
// (DESIGN-001 3.6). It renders config at boot, clones the repo, starts or
// resumes the agent in tmux, sends heartbeats, and answers
// `agentd ctl status|rescue|prepare-restart|deliver|login` for the operator.
//
// Built so far: the daemon (`run`), the rescue pod's `hold`, the agent runner
// in the tmux pane (`run-agent`), `render`, `ctl status`, `ctl rescue` and
// `ctl prepare-restart`, `ctl deliver`, `ctl log`, `ctl login` and managed child decisions.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/version"
)

const binaryName = "agentd"

// Exit codes: 1 is a failure, 2 a usage error.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const usage = `Usage: agentd <command>

Commands:
  run                      The supervisor tini starts: render the config, clone
                           the repo, start the agent in tmux session "agent",
                           then heartbeat until SIGTERM.
  hold                     The rescue pod's command (D-55): hold the session
                           volume for the operator's rescue and start nothing
                           (no config, clone, agent or heartbeat), until SIGTERM.
  home-verify              Verify the original HOME binding before main boot.
  shelf [--history-archive] [--coordination-archive]
                           The shelf pod's command (D-67): check that the shared
                           volume is mounted, then wait until SIGTERM. The
                           operator lists and prunes rescues here by exec. With
                           --history-archive it also refuses to start without
                           the history archive at ~/.history-archive (DESIGN-025).
                           With --coordination-archive it also refuses to start
                           without the coordination archive at ~/.coordination-archive
                           (DESIGN-024).
  render                   Render the GitOps config into $HOME (boot step 1).
  project-sync --enabled   Run one explicitly configured, model-free GitOps Job
                           to prepare declared shared references/project roots.
  project-refresh          Bootstrap/fetch the trusted catalog in this private
                           pod using its enabled startup settings; print report.
  task-claim-create [--timeout D]
                           Claim own explicit task from bounded JSON stdin;
                           optional 1s..10s deadline; owner/provenance come
                           from authenticated Session.
  task-claim-list --project P [--limit N] [--continue CURSOR]
                           Read one bounded ownership metadata page as JSON.
  task-claim-get --project P --claim NAME [--uid UID]
                           Read one claim with an optional original UID fence.
  ask-decision             Save one bounded question from JSON stdin for the
                           configured direct parent. Print its durable record.
                           The parent must present it through its question tool.
  codex-owned-allowance --enabled  Run a separately authorized local allowance diagnostic.
  codex-host --enabled --catalog-file FILE --instructions-file FILE <operation>
                           Supervise a retained Codex computer, separate from a
                           managed task. Operations: run, status, pair, stop.
                           Status never starts or replaces the native daemon.
                           Pair requires an explicit private terminal and shows
                           the computer code there; it does not log into Codex.
                           Stop also requires --declared-shutdown and a matching
                           --termination-grace-seconds N from pod configuration,
                            and refuses a busy or uncertain host.
  ctl status               Print the session's status as JSON.
  ctl explicit-claude-rc-continuation
                           Start one explicit Claude remote-control continuation
                           from a bounded JSON request on stdin. Refuses while
                           the original task owner is live.
  ctl codex-pair           Print a phone pairing code from a Codex --interactive
                           session's daemon (stdout only; never logged or stored).
  ctl rescue [--stop-agent] [--strict-home]
                           Commit every worktree's uncommitted work to a local
                           rescue/ branch, write a bundle of every ref origin
                           lacks to the shared volume (rescue/<session>/<stamp>/,
                           D-48), and print the report as JSON; exit 1 when a
                           worktree could not be rescued or a bundle could not
                           be written (D-43). --stop-agent stops the agent CLI
                           first, as the operator does before a suspend.
                           --strict-home (a task clean-up, DESIGN-061) first
                           refuses, changing nothing, when HOME, a directory
                           directly under ~/work, or one directly under ~/repos
                           or HOME and not hidden, holds .git (or is a bare
                           repository) and is neither a ~/repos clone nor a
                           worktree of one: "stray repository PATH" in the
                           report's strictHome.
  ctl rescue-verify [--id <session>/<stamp>] [--confined] [--timeout D]
                           In the shelf (DESIGN-061): print the shared volume's
                           free and total bytes as JSON; with --id, also
                           re-hash every bundle of that rescue against its
                           manifest and print the manifest's SHA-256. Exit 1
                           with a document is a refusal: bundle_missing or
                           bundle_mismatch. It ends by itself after D
                           (default 50s, 1s to 30m).
  ctl drop-log             In a hold pod (DESIGN-061): remove this session's
                           own log copy, logs/<session>.log, from the shared
                           volume, and nothing else; print what it did as JSON.
  ctl deliver --from S     Deliver the message on stdin to the agent (D-65): a
                           bracketed paste into the Claude TUI, or codex queue.
                           Exit 3 when the agent takes no message (a headless
                           task, or no agent running).
  ctl login url|code|status
                           A remote session's pod-owned Claude login: url starts
                           the sign-in and prints its link (refused while the
                           agent's CLI runs), code reads the code from stdin,
                           status says where it stands.
  ctl log [--tail N]       Print the last N lines (default 200) of the session's
                           log, or of its copy on the shared volume.
  ctl decision-read --expected-session-uid UID --expected-pod-uid UID
                           Read the current private child question only when
                           both expected identities match this running pod.
  ctl decision-answer --expected-session-uid UID --expected-pod-uid UID
                           Record one bounded answer from JSON stdin for the
                           exact question and identities. An uncertain native
                           delivery is retained and must not be replayed.
  ctl rescues [--session S]
                           List the rescues on the shared volume as JSON,
                           newest first (D-67).
  ctl hold-rescue ID       A restore's check (D-67): find the rescue <session>/
                           <stamp> under the shelf lock and set its directory's
                           time to now, so no prune takes it before the new
                           session keeps it; print {"found":...} as JSON.
  ctl prune                Remove rescues and session logs older than the
                           request's retention whose session is not in its keep
                           list; the request is JSON on stdin, the report JSON
                           on stdout (D-67).
  ctl history-export plan|stream --session S --claude-config-dir D --codex-home D
                           [--rescue SESSION/STAMP] [--plan-sha256 H]
                           In a session or hold pod (DESIGN-025 6.3): plan prints
                           the private history it would export, hashed, and
                           every name it excluded; stream writes exactly those
                           files as a tar stream. Reads HOME only.
  ctl history-archive put|verify|get|list|manifest|read
                           In the shelf (DESIGN-025 7): store an export behind
                           its content manifest, re-hash an entry, print its
                           manifest or one page of it, list a project's
                           entries, or read one page of an archived file.
  ctl coord-archive put [--mark]|mark|lookup|get|get-item|list
                           Put a coordination object (with --mark, append absent),
                           mark present/reset, look up revisions and grace,
                           select a verified archived UID/revision, or list a bounded verified page.
  ctl prepare-restart [--dry-run]
                           Print what the next boot resumes (the conversation in
                           ~/.agentd/launch.json) as JSON. --dry-run also prints
                           the live tmux attach count and does not stop the agent.
                           Without it, the command then stops the agent CLI as
                           the pod's SIGTERM would (D-58).
  run-agent --launch FILE  Run the agent CLI; agentd starts this in tmux.
  claude-wake-hook         Handle the launch-scoped Claude login wake callback.
  claude-hold-hook         Wait for the current Claude login hold to end.
  ctl grant-install        Install a kube grant; token on stdin, pod UID required.
  ctl grant-remove         Remove a kube grant; pod UID required.
  ctl grant-list           List this pod's grants and their expiry.
  ctl grant-use            Select a grant context or default.
  ctl credential-install  Install a private typed credential from JSON stdin.
  ctl credential-remove   Remove a credential fenced by grant and pod UIDs.
  ctl credential-list     List public credential metadata, with -o json.
  ctl credential-available Check for a live credential without printing material.
  ctl credential-use      Run a command with a live credential in its environment.
  ctl credential-expire   Remove expired credential files from the grants volume.
  claude-login [--login-dir D]
                           The keeper's Claude login helper (the keeper pod's
                           claude-login container): run through an interactive
                           pods/exec, print the sign-in link, read the one-time
                           code on stdin, and have the keeper adopt the login.
  claude-login-status [--login-dir D]
                           Print the keeper's fixed login status as JSON.
  claude-login-abandon     Signal the running claude-login helper to cancel its ceremony
                           (the operator's cancel; no helper running is a success).
  claude-login-idle        Do nothing until shutdown (that container's entrypoint).
  version                  Print the version, commit, Go version and platform.
  help                     Print this help.

agentd reads the session from AGENTD_SESSION (JSON) or the file named by
AGENTD_SESSION_FILE (D-40).
`

// Daemon timings (DESIGN-001 3.6). stopGrace must fit inside the pod's
// termination grace period, which the operator sets longer.
const (
	heartbeatInterval = 60 * time.Second
	resultPoll        = 5 * time.Second
	stopGrace         = 30 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr, os.Getenv, agentd.ExecRunner{})
	stop()
	os.Exit(code)
}

// run is main without the process, so tests can call it.
func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string, r agentd.Runner) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return exitUsage
	}
	log := slog.New(slog.NewTextHandler(stderr, nil)).With("component", binaryName)
	switch args[0] {
	case "version", "--version":
		if len(args) == 2 && args[0] == "version" && args[1] == "--format=json" {
			if err := protocol.EncodeCodexStopVersion(stdout, version.Get().Version); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: version JSON: %v\n", binaryName, err)
				return exitFailure
			}
			return exitOK
		}
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "%s: version takes no arguments, got %q\n", binaryName, args[1:])
			return exitUsage
		}
		_, _ = fmt.Fprintln(stdout, version.Get().String(binaryName))
		return exitOK
	case "help", "-h", "--help":
		_, _ = fmt.Fprint(stdout, usage)
		return exitOK
	case "render":
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "%s: render takes no arguments, got %q\n", binaryName, args[1:])
			return exitUsage
		}
		return render(ctx, log, getenv, r)
	case "run":
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "%s: run takes no arguments, got %q\n", binaryName, args[1:])
			return exitUsage
		}
		return daemon(ctx, log, getenv, r)
	case "shelf":
		historyArchive, coordinationArchive, ok := shelfFlags(args[1:])
		if !ok {
			_, _ = fmt.Fprintf(stderr, "%s: usage: shelf [--history-archive] [--coordination-archive], got %q\n", binaryName, args[1:])
			return exitUsage
		}
		return shelf(ctx, log, getenv, historyArchive, coordinationArchive)
	case "home-verify":
		if len(args) != 1 {
			return exitUsage
		}
		if err := agentd.VerifyOriginalHome(ctx); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return exitFailure
		}
		return exitOK
	case "hold":
		if len(args) > 1 {
			_, _ = fmt.Fprintf(stderr, "%s: hold takes no arguments, got %q\n", binaryName, args[1:])
			return exitUsage
		}
		return hold(ctx, log, getenv)
	case "claude-wake-hook":
		return agentd.RunClaudeWake(ctx, args[1:], stdin, stderr)
	case "claude-hold-hook":
		agentd.RunClaudeHold(ctx, args[1:])
		return exitOK
	case "run-agent":
		if len(args) != 3 || args[1] != "--launch" {
			_, _ = fmt.Fprintf(stderr, "%s: usage: run-agent --launch FILE\n", binaryName)
			return exitUsage
		}
		sigs := make(chan os.Signal, 1)
		signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
		defer signal.Stop(sigs)
		return agentd.RunAgent(args[2], stdout, sigs, stopGrace)
	case "codex-owned-allowance":
		return codexOwnedAllowance(ctx, args[1:], stdout, stderr, getenv)
	case "owned-allowance-helper":
		return codexOwnedAllowanceHelper(stderr)
	case "owned-codex-host":
		return ownedCodexHost(ctx, args[1:], stderr, getenv)
	case "owned-codex-host-probe":
		return ownedRootProbe(ctx, args[1:], stdout)
	case "owned-native-control":
		return ownedNativeControl(ctx, args[1:], stdin, stdout, getenv)
	case "owned-codex-host-helper":
		return ownedCodexHostHelper(stderr)
	case "codex-host":
		return codexHost(ctx, args[1:], stdout, stderr, getenv, r)
	case "project-sync":
		return projectSync(ctx, args[1:], stdout, stderr, getenv, r)
	case "project-refresh":
		return projectRefresh(ctx, args[1:], stdout, stderr, getenv, r)
	case "claude-login":
		return claudeLogin(ctx, args[1:], stdin, stdout)
	case "claude-login-status":
		return claudeLoginStatus(ctx, args[1:], stdout)
	case "claude-login-abandon":
		return claudeLoginAbandon(ctx, args[1:], stdout)
	case "claude-login-idle":
		return claudeLoginIdle(ctx, args[1:], stderr)
	case "ctl":
		return ctl(ctx, args[1:], stdin, stdout, stderr, getenv, r)
	case "ask-decision":
		return askDecision(ctx, args[1:], stdin, stdout, stderr, getenv)
	case "task-claim-create", "task-claim-list", "task-claim-get":
		return taskClaimCommand(ctx, args[0], args[1:], stdin, stdout, stderr, getenv)
	case "inbox-publish", "inbox-list", "inbox-read", "inbox-ack":
		return inboxCommand(ctx, args[0], args[1:], stdin, stdout, stderr, getenv)
	default:
		_, _ = fmt.Fprintf(stderr, "%s: unknown command %q\n\n%s", binaryName, args[0], usage)
		return exitUsage
	}
}

func render(ctx context.Context, log *slog.Logger, getenv func(string) string, r agentd.Runner) int {
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		log.Error("settings", "err", err)
		return exitFailure
	}
	sess, err := agentd.LoadSession(getenv)
	if err != nil {
		log.Error("session", "err", err)
		return exitFailure
	}
	steps := agentd.Render(ctx, r, s, sess)
	agentd.LogSteps(log, steps)
	for _, st := range steps {
		if st.State == agentd.StepFail {
			return exitFailure
		}
	}
	return exitOK
}

// hold is the rescue pod's command (D-55). The operator gives a session whose
// volume needs a rescue but has no pod a pod that runs this, then runs `agentd
// ctl rescue` in it by exec, as in any session pod. hold starts nothing and
// writes nothing: no config, no clone, no agent and no heartbeat. A task never
// runs twice (D-42), and an empty volume stays empty, which is how the rescue
// proves it holds no work.
func hold(ctx context.Context, log *slog.Logger, getenv func(string) string) int {
	name := ""
	if sess, err := agentd.LoadSession(getenv); err == nil {
		name = sess.Name
	} else {
		log.Warn("hold without a session; the rescue's report will name none", "err", err)
	}
	log.Info("holding the session volume for the operator's rescue; no agent starts in this pod", "session", name)
	<-ctx.Done()
	log.Info("hold ends", "session", name)
	return exitOK
}

// shelfFlags accepts only explicit archive startup flags.
func shelfFlags(args []string) (historyArchive, coordinationArchive, ok bool) {
	for _, arg := range args {
		switch arg {
		case "--history-archive":
			if historyArchive {
				return false, false, false
			}
			historyArchive = true
		case "--coordination-archive":
			if coordinationArchive {
				return false, false, false
			}
			coordinationArchive = true
		default:
			return false, false, false
		}
	}
	return historyArchive, coordinationArchive, true
}

// shelf is the shelf pod's command (D-67). It refuses to run without the
// shared volume, so a shelf that cannot see the rescues never looks healthy.
func shelf(ctx context.Context, log *slog.Logger, getenv func(string) string, historyArchive, coordinationArchive bool) int {
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		log.Error("settings", "err", err)
		return exitFailure
	}
	list, err := agentd.ListRescues(s, "")
	if err != nil {
		log.Error("the shelf needs the shared volume", "err", err)
		return exitFailure
	}
	if historyArchive {
		// With --history-archive the shelf never looks healthy without the
		// archive volume (DESIGN-025 7).
		if err := historyShelfCheck(s); err != nil {
			log.Error("the shelf needs the history archive volume", "err", err)
			return exitFailure
		}
		log.Info("history archive mounted", "root", agentd.NewHistoryArchive(s).Root)
	}
	if coordinationArchive {
		// With --coordination-archive the shelf never looks healthy without the
		// archive volume (DESIGN-024 4).
		if err := coordArchiveShelfCheck(s); err != nil {
			log.Error("the shelf needs the coordination archive volume", "err", err)
			return exitFailure
		}
		log.Info("coordination archive mounted", "root", newCoordArchive(s).Root)
	}
	log.Info("shelf ready; the operator lists and prunes rescues here by exec", "shared", s.SharedDir, "rescues", len(list.Rescues))
	<-ctx.Done()
	log.Info("shelf ends")
	return exitOK
}

// shelfCtl is `ctl rescues [--session S]`, `ctl hold-rescue <id>` and `ctl
// prune` (D-67).
func shelfCtl(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("ctl "+args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	session := fs.String("session", "", "")
	confined := fs.Bool("confined", false, "")
	wantArgs := 0
	if args[0] == "hold-rescue" || args[0] == "reserve-confined-rescue-dir" {
		wantArgs = 1
	}
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != wantArgs || (args[0] != "rescues" && *session != "") || (*confined && args[0] != "hold-rescue" && (args[0] != "rescues" || *session == "")) {
		_, _ = fmt.Fprintf(stderr, "%s: usage: ctl rescues [--session S] [--confined] | ctl hold-rescue [--confined] <session>/<stamp> | ctl reserve-confined-rescue-dir <session> | ctl prune (the request on stdin)\n", binaryName)
		return exitUsage
	}
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	var out any
	switch args[0] {
	case "hold-rescue":
		hold := func(s agentd.Settings, id string) (protocol.HoldResult, error) {
			return agentd.HoldRescue(s, id, time.Now())
		}
		if *confined {
			hold = agentd.HoldConfinedRescue
		}
		res, err := hold(s, fs.Arg(0))
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: hold-rescue: %v\n", binaryName, err)
			return exitFailure
		}
		out = res
	case "reserve-confined-rescue-dir":
		res, err := agentd.ReserveRescueDirectory(s, fs.Arg(0))
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: reserve-confined-rescue-dir: %v\n", binaryName, err)
			return exitFailure
		}
		out = res
	case "rescues":
		listRescues := agentd.ListRescues
		if *confined {
			listRescues = agentd.ListConfinedRescues
		}
		list, err := listRescues(s, *session)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: rescues: %v\n", binaryName, err)
			return exitFailure
		}
		out = list
	default:
		var req protocol.PruneRequest
		data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
		if err == nil {
			err = json.Unmarshal(data, &req)
		}
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: prune: read the request: %v\n", binaryName, err)
			return exitUsage
		}
		rep, err := agentd.Prune(s, req, time.Now())
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: prune: %v\n", binaryName, err)
			return exitFailure
		}
		out = rep
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return exitFailure
	}
	return exitOK
}

// confinedPruneCtl receives one phase of the operator's confined prune.
func confinedPruneCtl(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) != 0 {
		_, _ = fmt.Fprintln(stderr, "usage: agentd ctl prune-confined-rescues (request on stdin)")
		return exitUsage
	}
	var req protocol.ConfinedPruneRequest
	data, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err == nil {
		err = json.Unmarshal(data, &req)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: prune-confined-rescues: %v\n", binaryName, err)
		return exitUsage
	}
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	rep, err := agentd.PruneConfined(ctx, s, req, time.Now())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: prune-confined-rescues: %v\n", binaryName, err)
		return exitFailure
	}
	if err := json.NewEncoder(stdout).Encode(rep); err != nil {
		return exitFailure
	}
	return exitOK
}

// strictHomeFlags accepts `ctl rescue`'s flags when --strict-home is one of
// them: --strict-home and at most --stop-agent besides, each once, in any
// order. The forms without --strict-home keep their own exact cases.
func strictHomeFlags(args []string, stopAgent *bool) bool {
	strict, stop := false, false
	for _, a := range args {
		switch {
		case a == "--strict-home" && !strict:
			strict = true
		case a == "--stop-agent" && !stop:
			stop = true
		default:
			return false
		}
	}
	if strict {
		*stopAgent = stop
	}
	return strict
}

// rescueVerifyTimeout is rescue-verify's own deadline without --timeout:
// below the operator's one-minute shelf exec, so agentd ends first.
const rescueVerifyTimeout = 50 * time.Second

// maxRescueVerifyTimeout bounds --timeout.
const maxRescueVerifyTimeout = 30 * time.Minute

// rescueVerifyCtl is `ctl rescue-verify [--id <session>/<stamp>] [--confined] [--timeout D]`
// in the shelf (DESIGN-061 section 3). It prints one JSON document. Exit 0:
// ok. Exit 1 with the document on stdout: a refusal (bundle_missing,
// bundle_mismatch). Exit 1 with nothing on stdout: a failure, said on stderr,
// such as the deadline (default 50s, 1s to 30m). Exit 2: usage.
func rescueVerifyCtl(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("ctl rescue-verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	id := fs.String("id", "", "")
	confined := fs.Bool("confined", false, "")
	timeout := fs.Duration("timeout", rescueVerifyTimeout, "")
	err := fs.Parse(args)
	idSet := false
	fs.Visit(func(f *flag.Flag) { idSet = idSet || f.Name == "id" })
	if err != nil || fs.NArg() != 0 || (idSet && *id == "") || *timeout < time.Second || *timeout > maxRescueVerifyTimeout {
		_, _ = fmt.Fprintf(stderr, "%s: usage: ctl rescue-verify [--id <session>/<stamp>] [--timeout D, 1s to 30m]\n", binaryName)
		return exitUsage
	}
	if *id != "" {
		if _, _, err := protocol.ParseRescueID(*id); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: rescue-verify: %v\n", binaryName, err)
			return exitUsage
		}
	}
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	verify := agentd.VerifyRescue
	if *confined {
		verify = agentd.VerifyConfinedRescue
	}
	res, err := verify(ctx, s, *id)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: rescue-verify: %v\n", binaryName, err)
		return exitFailure
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(res); err != nil {
		return exitFailure
	}
	if !res.OK {
		return exitFailure
	}
	return exitOK
}

// dropLogCtl is `ctl drop-log` in a hold pod (DESIGN-061 section 3): it removes
// the session's own logs/<session>.log from the shared volume and prints one
// JSON document. Exit 0: removed, or there was none. Exit 1: a failure, said
// on stderr, nothing removed. Exit 2: usage.
func dropLogCtl(args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) != 0 {
		_, _ = fmt.Fprintf(stderr, "%s: usage: ctl drop-log (the session from AGENTD_SESSION)\n", binaryName)
		return exitUsage
	}
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	sess, err := agentd.LoadSession(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: drop-log needs the session: %v\n", binaryName, err)
		return exitFailure
	}
	res, err := agentd.DropLog(s, sess.Name)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: drop-log: %v\n", binaryName, err)
		return exitFailure
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(res); err != nil {
		return exitFailure
	}
	return exitOK
}

// exitNotAddressable is ctl deliver's exit code for a session that takes no
// message now (agentd.ErrNotAddressable); the API answers it with a 409.
const exitNotAddressable = 3

// exitNoLog is ctl log's exit code for a session with no log yet; the API
// answers it with a 404.
const exitNoLog = 4

// ctlMessageOrLog is `ctl deliver --from <caller>` (the message on stdin) and
// `ctl log [--tail N]` (D-65).
func ctlMessageOrLog(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string, r agentd.Runner) int {
	fs := flag.NewFlagSet("ctl "+args[0], flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	from := fs.String("from", "", "")
	tail := fs.Int("tail", 200, "")
	expectedPod := fs.String("expected-pod-uid", "", "")
	expectedSession := fs.String("expected-session-uid", "", "")
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 || (args[0] == "log" && (*from != "" || *tail < 1 || *tail > 5000)) || (args[0] == "deliver" && *from == "") {
		_, _ = fmt.Fprintf(stderr, "%s: usage: ctl deliver --from <sender> (the message on stdin) | ctl log [--tail N, 1 to 5000]\n", binaryName)
		return exitUsage
	}
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	sess, err := agentd.LoadSession(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	if *expectedPod != "" || *expectedSession != "" {
		if *expectedPod == "" || *expectedSession == "" || s.PodUID != *expectedPod || sess.SessionUID != *expectedSession {
			_, _ = fmt.Fprintln(stderr, "agentd: target identity does not match")
			return exitFailure
		}
	}
	if args[0] == "log" {
		if err := agentd.TailLog(s, sess.Name, *tail, stdout); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
			if errors.Is(err, agentd.ErrNoLog) {
				return exitNoLog
			}
			return exitFailure
		}
		return exitOK
	}
	text, err := io.ReadAll(io.LimitReader(stdin, agentd.MaxMessageBytes+1))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: read the message: %v\n", binaryName, err)
		return exitFailure
	}
	if err := agentd.Deliver(ctx, r, s, sess, *from, string(text)); err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: deliver: %v\n", binaryName, err)
		if errors.Is(err, agentd.ErrNotAddressable) {
			return exitNotAddressable
		}
		return exitFailure
	}
	return exitOK
}

// ctlPortalConversation accepts only the current immutable target fence and
// finite query controls. It exposes no provider path or thread selection.
func ctlPortalConversation(args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("ctl portal-conversation", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	sessionUID := fs.String("expected-session-uid", "", "")
	podUID := fs.String("expected-pod-uid", "", "")
	limit := fs.Int("limit", 60, "")
	before := fs.String("before", "", "")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *sessionUID == "" || *podUID == "" || *limit < 1 || *limit > 60 || len(*before) > 256 {
		_, _ = fmt.Fprintln(stderr, "agentd: invalid conversation request")
		return exitUsage
	}
	settings, err := agentd.LoadSettings(getenv)
	if err != nil {
		return exitFailure
	}
	session, err := agentd.LoadSession(getenv)
	if err != nil {
		return exitFailure
	}
	if settings.PodUID != *podUID || session.SessionUID != *sessionUID {
		_, _ = fmt.Fprintln(stderr, "agentd: target identity does not match")
		return exitFailure
	}
	result := agentd.PortalConversation(settings, session, *sessionUID, *podUID, *limit, *before, time.Now())
	if !result.Valid() || json.NewEncoder(stdout).Encode(result) != nil {
		return exitFailure
	}
	return exitOK
}

// loginCtl is `ctl login url|code|status` (Story110 T03): the coordinator's
// way to drive a remote session's pod-owned Claude login. url prints the
// sign-in link to stdout only; code reads the code from stdin. Neither value is
// logged, written to a file or put in an error.
func loginCtl(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string, r agentd.Runner) int {
	if len(args) != 1 || (args[0] != "url" && args[0] != "code" && args[0] != "status") {
		_, _ = fmt.Fprintf(stderr, "%s: usage: ctl login url | code (the code on stdin) | status\n", binaryName)
		return exitUsage
	}
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	sess, err := agentd.LoadSession(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	switch args[0] {
	case "url":
		u, err := agentd.LoginURL(ctx, r, s, sess, time.Now)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: login url: %v\n", binaryName, err)
			return exitFailure
		}
		_, _ = fmt.Fprintln(stdout, u)
	case "code":
		if err := agentd.LoginCode(ctx, r, s, sess, stdin); err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: login code: %v\n", binaryName, err)
			return exitFailure
		}
		_, _ = fmt.Fprintln(stdout, "code sent; login status says when the login exists")
	default:
		_, _ = fmt.Fprintln(stdout, agentd.LoginStatus(ctx, r, s, sess, time.Now()))
	}
	return exitOK
}

func daemon(ctx context.Context, log *slog.Logger, getenv func(string) string, r agentd.Runner) int {
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		log.Error("settings", "err", err)
		return exitFailure
	}
	sess, err := agentd.LoadSession(getenv)
	if err != nil {
		// Nothing useful can run without the session; the pod fails and the
		// operator reports it.
		log.Error("session", "err", err)
		return exitFailure
	}
	self, err := os.Executable()
	if err != nil {
		log.Error("own path", "err", err)
		return exitFailure
	}
	d := &agentd.Daemon{S: s, R: r, Log: log, Session: sess, Self: self, Interval: heartbeatInterval, Poll: resultPoll, StopGrace: stopGrace}
	d.ProjectCatalog, err = privateProjectCatalogSource(s, getenv)
	if err != nil {
		log.Error("private project bootstrap configuration", "err", err)
		return exitFailure
	}
	if hb, err := agentd.NewHeartbeatClient(s, sess.Name); err != nil {
		log.Warn("heartbeats are off", "why", err)
	} else {
		titles := &agentd.TitleApplier{}
		d.Send = func(ctx context.Context, st protocol.Status) error {
			ans, err := hb.Exchange(ctx, st)
			if err != nil {
				return err
			}
			titles.Apply(ctx, d.R, d.S, d.Session, d.Log, ans)
			return nil
		}
	}
	if err := d.Run(ctx); err != nil {
		log.Error("agentd", "err", err)
		return exitFailure
	}
	return exitOK
}

func explicitClaudeRCCtl(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string, r agentd.Runner) int {
	if len(args) != 0 {
		_, _ = fmt.Fprintf(stderr, "%s: usage: ctl explicit-claude-rc-continuation\n", binaryName)
		return exitUsage
	}
	var req agentd.ExplicitClaudeRCRequest
	dec := json.NewDecoder(io.LimitReader(stdin, 8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || dec.Decode(&struct{}{}) != io.EOF {
		_, _ = fmt.Fprintf(stderr, "%s: explicit continuation request is invalid\n", binaryName)
		return exitFailure
	}
	s, err := agentd.LoadSettings(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	sess, err := agentd.LoadSession(getenv)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	self, err := os.Executable()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "agentd: current executable is unavailable")
		return exitFailure
	}
	rec, err := agentd.StartExplicitClaudeRC(ctx, r, s, sess, req, time.Now(), self)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
		return exitFailure
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(rec); err != nil {
		return exitFailure
	}
	return exitOK
}

func ctl(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string, r agentd.Runner) int {
	if len(args) > 0 {
		switch args[0] {
		case "stop-workspace":
			if len(args) != 1 {
				return exitUsage
			}
			s, err := agentd.LoadSettings(getenv)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
				return exitFailure
			}
			sess, err := agentd.LoadSession(getenv)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
				return exitFailure
			}
			if err := agentd.RequestWorkspaceStop(ctx, s, sess, time.Now()); err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
				return exitFailure
			}
			return exitOK
		case "grant-install", "grant-remove", "grant-use", "grant-list":
			return grantCtl(args, stdin, stdout, stderr, getenv)
		case "credential-install", "credential-remove", "credential-list", "credential-available", "credential-use", "credential-expire":
			return credentialCtl(ctx, args, stdin, stdout, stderr, getenv, r)
		case "login":
			return loginCtl(ctx, args[1:], stdin, stdout, stderr, getenv, r)
		case "codex-thread":
			return codexRCCtl(ctx, args[1:], stdin, stdout, stderr, getenv)
		case "codex-pair":
			return codexPairCtl(ctx, args[1:], stdout, stderr, getenv)
		case "thread-start":
			return threadStartCtl(ctx, args[1:], stdin, stdout, stderr, getenv)
		case "thread-status":
			return threadStatusCtl(ctx, args[1:], stdout, stderr, getenv)
		case "thread-title":
			return threadTitleCtl(ctx, args[1:], stdout, stderr, getenv)
		case "deliver", "log":
			return ctlMessageOrLog(ctx, args, stdin, stdout, stderr, getenv, r)
		case "portal-conversation":
			return ctlPortalConversation(args[1:], stdout, stderr, getenv)
		case "decision-read", "decision-answer":
			return decisionCtl(ctx, args, stdin, stdout, stderr, getenv)
		case "context-publish", "context-read", "context-list":
			return contextCtl(ctx, args, stdin, stdout, stderr, getenv)
		case "rescues", "prune", "hold-rescue", "reserve-confined-rescue-dir":
			return shelfCtl(args, stdin, stdout, stderr, getenv)
		case "prune-confined-rescues":
			return confinedPruneCtl(ctx, args[1:], stdin, stdout, stderr, getenv)
		case "rescue-verify":
			return rescueVerifyCtl(ctx, args[1:], stdout, stderr, getenv)
		case "drop-log":
			return dropLogCtl(args[1:], stdout, stderr, getenv)
		case "history-export", "history-archive":
			return historyCtl(args, stdin, stdout, stderr, getenv)
		case "coord-archive":
			return coordArchiveCtl(args[1:], stdin, stdout, stderr, getenv)
		case "explicit-claude-rc-continuation":
			return explicitClaudeRCCtl(ctx, args[1:], stdin, stdout, stderr, getenv, r)
		}
	}
	stopAgent := false
	var codexStop *protocol.CodexStopBinding
	proofStdin := false
	strictHome := false
	dryRun := false
	switch {
	case len(args) == 1:
	case len(args) == 2 && args[0] == "rescue" && args[1] == "--stop-agent":
		stopAgent = true
	case len(args) == 8 && args[0] == "rescue" && args[1] == "--stop-agent" &&
		args[2] == "--codex-stop-operation" && args[4] == "--expected-session-uid" && args[6] == "--expected-pod-uid":
		stopAgent = true
		codexStop = &protocol.CodexStopBinding{OperationID: args[3], SessionUID: args[5], PodUID: args[7]}
	case len(args) == 3 && args[0] == "rescue" && args[1] == "--stop-agent" && args[2] == "--workspace-stop-proof-stdin":
		stopAgent, proofStdin = true, true
	case len(args) > 1 && args[0] == "rescue" && strictHomeFlags(args[1:], &stopAgent):
		strictHome = true
	case len(args) == 2 && args[0] == "prepare-restart" && args[1] == "--dry-run":
		dryRun = true
	default:
		_, _ = fmt.Fprintf(stderr, "%s: usage: ctl status | explicit-claude-rc-continuation | rescue [--stop-agent] [--strict-home] | rescues [--session S] | rescue-verify [--id S/STAMP] | drop-log | prune | prepare-restart [--dry-run] | grant-install | grant-remove | grant-list | grant-use\n", binaryName)
		return exitUsage
	}
	switch args[0] {
	case "status":
		s, err := agentd.LoadSettings(getenv)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
			return exitFailure
		}
		sess, err := agentd.LoadSession(getenv)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
			return exitFailure
		}
		st := agentd.CollectStatus(ctx, r, s, sess, time.Now())
		st.HomeHeadroom = agentd.SampleHomeHeadroom(s.Home, time.Now())
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(st); err != nil {
			return exitFailure
		}
		return exitOK
	case "rescue":
		s, err := agentd.LoadSettings(getenv)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
			return exitFailure
		}
		// The session name only labels the report; rescue works without one.
		name := ""
		if sess, err := agentd.LoadSession(getenv); err == nil {
			name = sess.Name
		}
		opt := agentd.RescueOptions{StopAgent: stopAgent, StopGrace: stopGrace, StrictHome: strictHome, CodexStop: codexStop}
		if proofStdin {
			proof, err := protocol.ReadWorkspaceStopProof(stdin)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "%s: workspace stop proof: %v\n", binaryName, err)
				return exitFailure
			}
			opt.WorkspaceStopProof = proof
		}
		rep, err := agentd.Rescue(ctx, r, s, name, time.Now(), opt)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: rescue: %v\n", binaryName, err)
			return exitFailure
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(rep); err != nil {
			return exitFailure
		}
		if !rep.OK {
			// The report says which worktree was refused or which bundle
			// failed; the operator marks the session rescueFailed (D-10).
			return exitFailure
		}
		return exitOK
	case "prepare-restart":
		s, err := agentd.LoadSettings(getenv)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "%s: %v\n", binaryName, err)
			return exitFailure
		}
		name := ""
		if sess, err := agentd.LoadSession(getenv); err == nil {
			name = sess.Name
		}
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		var rep protocol.RestartReport
		if dryRun {
			rep = agentd.ReadRestart(ctx, r, s, name)
		} else {
			rep = agentd.PrepareRestart(s, name, stopGrace)
		}
		if err := enc.Encode(rep); err != nil {
			return exitFailure
		}
		return exitOK
	default:
		_, _ = fmt.Fprintf(stderr, "%s: unknown ctl command %q\n", binaryName, args[0])
		return exitUsage
	}
}
