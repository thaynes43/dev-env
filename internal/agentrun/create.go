package agentrun

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/sessiontitle"
)

// Waiting for a new session's pod (D-50): agent-run polls the session until its
// pod is Ready, the session fails, or the scheduler has said twice in a row that
// it cannot place the pod, and then prints that reason at once (plan 01's
// acceptance). A brief Unschedulable, such as a volume still binding, does not
// last two polls.
const (
	defaultWait  = 30 * time.Second
	pollInterval = 2 * time.Second
)

var projectName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// conditionPodReady is the reconciler's condition for the session's pod, and
// unschedulable the scheduler's reason when it cannot place one.
const (
	conditionPodReady = "PodReady"
	unschedulable     = "Unschedulable"
)

func (a *app) create(ctx context.Context, args []string) error {
	return a.createSession(ctx, args, false)
}

// createSession is the create path of agent-run <repo> -p and of rescue
// restore (D-67). A restore is a create with the rescue's id as its one
// positional argument and Restore set on the request; every other flag, check
// and printed line is create's own.
func (a *app) createSession(ctx context.Context, args []string, restoring bool) error {
	cmdName := "run"
	if restoring {
		cmdName = "rescue"
	}
	cmd := newCommand(cmdName, outputName, outputJSON)
	fs := cmd.fs
	choiceFlags := resourceChoiceFlags(fs)
	var (
		prompt, promptFile, repo, project, agent, model, effort, base, size, profile, timeout, key, titleFlag string
		idleAfter, archiveAfter, dryRun                                                                       string
		maxTurns                                                                                              int
		wait                                                                                                  time.Duration
		interactive, local, safe, once, coordinatorInstructions                                               bool
		instructionPublisher, freshHost, allowNoWorkers                                                       bool
	)
	fs.Func("dry-run", "", func(value string) error {
		if value != "server" {
			return fmt.Errorf("--dry-run requires explicit value server")
		}
		dryRun = value
		return nil
	})
	fs.StringVar(&prompt, "p", "", "")
	fs.StringVar(&prompt, "prompt", "", "")
	fs.StringVar(&promptFile, "prompt-file", "", "")
	fs.StringVar(&repo, "repo", "", "")
	fs.StringVar(&project, "project", "", "")
	fs.StringVar(&agent, "agent", protocol.AgentClaude, "")
	fs.StringVar(&model, "model", "", "")
	fs.StringVar(&titleFlag, "title", "", "")
	fs.StringVar(&effort, "effort", "", "")
	fs.StringVar(&base, "base", "", "")
	fs.StringVar(&size, "size", "", "")
	fs.StringVar(&profile, "profile", "", "")
	fs.StringVar(&timeout, "timeout", "", "")
	fs.IntVar(&maxTurns, "max-turns", 0, "")
	fs.StringVar(&key, "idempotency-key", "", "")
	fs.StringVar(&idleAfter, "idle-suspend-after", "", "")
	fs.StringVar(&archiveAfter, "archive-after", "", "")
	fs.DurationVar(&wait, "wait", defaultWait, "")
	fs.BoolVar(&interactive, "interactive", false, "")
	fs.BoolVar(&freshHost, "fresh-host", false, "")
	fs.BoolVar(&local, "local", false, "")
	fs.BoolVar(&allowNoWorkers, allowNoWorkersFlag, false, "")
	fs.BoolVar(&safe, "safe", false, "")
	fs.BoolVar(&once, "once", false, "")
	fs.BoolVar(&coordinatorInstructions, "coordinator-instructions", false, "")
	fs.BoolVar(&instructionPublisher, "coordinator-instruction-publisher", false, "")
	pos, err := cmd.parse(a, args)
	if err != nil {
		return err
	}
	choices := resourceChoices(choiceFlags)
	if freshHost && (agent != protocol.AgentCodex || !interactive || restoring || local) {
		return usageError("--fresh-host requires a new --agent codex --interactive host")
	}
	if agent == protocol.AgentCursor && (local || interactive) {
		return usageError("%s", protocol.CursorModeRefusal)
	}
	projectGiven, dryRunGiven := false, false
	fs.Visit(func(f *flag.Flag) {
		projectGiven = projectGiven || f.Name == "project"
		dryRunGiven = dryRunGiven || f.Name == "dry-run"
	})
	if dryRunGiven && (dryRun != "server" || project == "" || restoring || local || interactive) {
		return usageError("--dry-run=server requires a new declared-project task")
	}
	if dryRunGiven && choices != nil {
		return usageError("a sealed pilot dry-run uses its fixed resource preset")
	}
	if once && (project == "" || key == "" || restoring || local || interactive || dryRunGiven || wait != 0 || cmd.c.output != outputJSON) {
		return usageError("--once requires a new --project task, explicit --idempotency-key, --wait=0 and -o json; no dry-run or restore")
	}
	if projectGiven && !projectName.MatchString(project) {
		return usageError("--project must be a declared project name: 1 to 63 lowercase letters, digits or '-', starting and ending with a letter or digit")
	}
	if coordinatorInstructions && (restoring || local || interactive || project == "") {
		return usageError("--coordinator-instructions applies only to a new --project task; it cannot combine with rescue restore, --local or --interactive")
	}
	if instructionPublisher && (coordinatorInstructions || restoring || local || interactive || dryRunGiven || project == "") {
		return usageError("--coordinator-instruction-publisher requires a new --project task without receiver enrollment, restore, --local or --interactive")
	}
	if project != "" && (restoring || interactive || (local && agent != protocol.AgentClaude)) {
		return usageError("--project selects a new task or a fresh claude --local session; it cannot combine with rescue restore, --interactive, or non-claude --local")
	}

	var rescueID, rescueSession string
	switch {
	case restoring:
		if len(pos) != 1 {
			return usageError("rescue restore takes one rescue id, <session>/<stamp>; agent-run rescue list shows them")
		}
		var perr error
		if rescueSession, _, perr = protocol.ParseRescueID(pos[0]); perr != nil {
			return usageError("rescue restore: %v; agent-run rescue list shows the ids", perr)
		}
		rescueID = pos[0]
	case len(pos) > 1:
		return usageError("one repository, got %q; quote the task: -p \"<task>\"", pos)
	case len(pos) == 1 && isCommand(pos[0]):
		return usageError("%q is a command: put it first, as in agent-run %s", pos[0], pos[0])
	case len(pos) == 1 && repo != "" && repo != pos[0]:
		return usageError("two repositories: --repo %s and %s", repo, pos[0])
	case len(pos) == 1:
		repo = pos[0]
	}
	if safe {
		return usageError("--safe is gone in v2: a session pod runs its agent without approval prompts, and the platform is the boundary (D-23)")
	}
	if (interactive || local) && (prompt != "" || promptFile != "") {
		return usageError("-p runs a task headless, so it cannot combine with --interactive or --local; pick one")
	}
	if interactive && local {
		return usageError("--interactive and --local both start a TUI; pick one (--interactive adds Remote Control)")
	}
	if allowNoWorkers && !local && !interactive {
		return usageError("--%s applies only to --local or --interactive", allowNoWorkersFlag)
	}
	if interactive && agent != protocol.AgentClaude && agent != protocol.AgentCodex {
		return usageError("--interactive (Remote Control) runs claude or codex sessions, not %q", agent)
	}
	if (interactive || local) && (timeout != "" || maxTurns != 0) {
		return usageError("--timeout and --max-turns limit a task; a --local or --interactive session has none")
	}
	mode := protocol.ModeTask
	switch {
	case local:
		mode = protocol.ModeLocal
	case interactive:
		mode = protocol.ModeRemote
	}
	if promptFile != "" {
		if prompt != "" {
			return usageError("give the task with -p or --prompt-file, not both")
		}
		if prompt, err = a.readPrompt(promptFile); err != nil {
			return err
		}
	}
	if strings.TrimSpace(prompt) == "" && !local && !interactive {
		return usageError("say what to run: -p \"<task>\" or --prompt-file <path>, or --local or --interactive for a TUI; agent-run help run lists the flags")
	}
	if len(prompt) > protocol.MaxPromptBytes {
		return usageError("the task is %d bytes, more than %d: a session's environment carries it (D-40)", len(prompt), protocol.MaxPromptBytes)
	}
	if repo == "" && project == "" && !restoring {
		return usageError("say which repository: --repo <name>, for example --repo haynes-ops")
	}
	if strings.Contains(repo, "/") {
		return usageError("--repo is a repository name under the GitHub owner, such as haynes-ops, not %q", repo)
	}

	switch agent {
	case protocol.AgentClaude:
		from := "--model"
		if model == "" {
			model, from = a.env.Getenv(envDefaultModel), envDefaultModel
			if model == "" {
				model, from = DefaultClaudeModel, ""
			}
		}
		if from != "" {
			if err := checkClaudeModel(model, from); err != nil {
				return err
			}
		}
		if effort, err = claudeEffort(model, effort); err != nil {
			return err
		}
	case protocol.AgentCursor:
		// DESIGN-058: a shape check only, no allowlist; the Cursor CLI refuses
		// an id it does not know. Grok and other vendors are Cursor model ids.
		if model == "" {
			return usageError("--agent cursor needs --model: a Cursor model id, such as one the Cursor CLI's --list-models prints")
		}
		if err := protocol.ValidateCursorModel(model); err != nil {
			return usageError("--model: %v", err)
		}
		if effort != "" {
			return usageError("--effort: %s", protocol.CursorEffortRefusal)
		}
		if maxTurns != 0 {
			return usageError("--max-turns: the Cursor CLI has no max-turns flag; use --timeout")
		}
		if project == "" && !restoring {
			return usageError("--agent cursor needs --project <name>: a cursor task runs in a declared project's private worktree")
		}
	case protocol.AgentCodex, protocol.AgentOpencode:
		// The API says which plan serves these; agent-run does not restate it.
		if model == "" {
			return usageError("--agent %s needs --model: its model id or LLM pool model", agent)
		}
	default:
		return usageError("--agent is claude, codex, cursor or opencode, not %q", agent)
	}
	if size != "" {
		size = strings.ToUpper(size)
		if !slices.Contains([]string{"S", "M", "L"}, size) {
			return usageError("--size is S, M or L, not %q", size)
		}
	}
	var limits *apiv1.Limits
	if timeout != "" || maxTurns != 0 {
		limits = &apiv1.Limits{Timeout: timeout, MaxTurns: int32(maxTurns)}
		if timeout != "" {
			if d, err := time.ParseDuration(timeout); err != nil || d <= 0 {
				return usageError("--timeout %q is not a positive duration such as 40m or 2h", timeout)
			}
		}
		if maxTurns < 0 || maxTurns > 1<<30 {
			return usageError("--max-turns is a positive number of turns, not %d", maxTurns)
		}
	}
	if wait < 0 {
		return usageError("--wait is a duration of 0 or more, not %s", wait)
	}
	var lifecycle *apiv1.Lifecycle
	if idleAfter != "" || archiveAfter != "" {
		lifecycle = &apiv1.Lifecycle{IdleSuspendAfter: idleAfter, ArchiveAfter: archiveAfter}
		for flag, v := range map[string]string{"--idle-suspend-after": idleAfter, "--archive-after": archiveAfter} {
			if v == "" {
				continue
			}
			if d, err := time.ParseDuration(v); err != nil || d <= 0 {
				return usageError("%s %q is not a positive duration such as 72h", flag, v)
			}
		}
	}
	// givenKey is a key the caller chose. A 200 for agent-run's own key is
	// its own retry finding the session its first attempt created: that is
	// still a create, and says so.
	givenKey := key != ""
	if !givenKey {
		key = a.env.NewKey()
	}

	title, reason := normalizeTitle(titleFlag)
	if reason != "" {
		return usageError("--title: %s", sessiontitle.Explain(reason))
	}

	c, err := a.connect(ctx, cmd.c.conn)
	if err != nil {
		return err
	}
	var hints []string
	if restoring {
		var rr apiv1.RescueRepo
		if rr, err = a.resolveRestore(ctx, c, rescueID, rescueSession, repo); err != nil {
			return err
		}
		repo = rr.Repo
		hints = restoreHints(rescueID, rescueSession, rr, base != "")
	}
	req := apiv1.CreateSessionRequest{
		FreshHost:                       freshHost,
		Restore:                         rescueID,
		Repo:                            repo,
		Project:                         project,
		Base:                            base,
		Agent:                           agent,
		Mode:                            mode,
		Model:                           model,
		Title:                           title,
		Effort:                          effort,
		Prompt:                          prompt,
		Size:                            size,
		Resources:                       choices,
		Profile:                         profile,
		Limits:                          limits,
		Lifecycle:                       lifecycle,
		IdempotencyKey:                  key,
		CoordinatorInstructions:         coordinatorInstructions,
		CoordinatorInstructionPublisher: instructionPublisher,
	}
	if dryRunGiven {
		hc := *c.http
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		one := *c
		one.http = &hc
		one.rejectOversizeResponse = true
		var raw json.RawMessage
		status, err := a.callWith(ctx, &one, http.MethodPost, apiv1.PilotPreflightPath, nil, req, &raw, false)
		if err != nil {
			if next := titleRefusal(err, req.Title); !errors.Is(next, err) {
				return next
			}
			return codexProjectHint(resourceCreateRefusal(err, choices), req)
		}
		var result apiv1.PilotPreflight
		d := json.NewDecoder(strings.NewReader(string(raw)))
		d.DisallowUnknownFields()
		var present map[string]json.RawMessage
		_ = json.Unmarshal(raw, &present)
		if status != http.StatusOK || !strictWireJSON(raw, reflect.TypeFor[apiv1.PilotPreflight]()) || string(present["persisted"]) != "false" || d.Decode(&result) != nil || d.Decode(new(any)) != io.EOF || result.DryRun != "All" || result.Persisted || result.Session.Name == "" {
			return fail(ExitFailed, "unconfirmed server dry-run; no create fallback")
		}
		if cmd.c.output == outputJSON {
			return a.printJSON(result)
		}
		a.outf("server dry-run accepted %s; no Session or actor was created\n", result.Session.Name)
		return nil
	}
	if once {
		hc := *c.http
		hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		one := *c
		one.http, one.rejectOversizeResponse = &hc, true
		var raw json.RawMessage
		status, err := a.callWith(ctx, &one, http.MethodPost, apiv1.SessionsPath, nil, req, &raw, false)
		if err != nil {
			if next := titleRefusal(err, req.Title); !errors.Is(next, err) {
				return next
			}
			return codexProjectHint(resourceCreateRefusal(err, choices), req)
		}
		if (status != http.StatusOK && status != http.StatusCreated) || !strictWireJSON(raw, reflect.TypeFor[apiv1.Session]()) {
			return unconfirmed(http.MethodPost, apiv1.SessionsPath, "invalid one-shot Session receipt")
		}
		return a.printJSON(raw)
	}
	// A resource-bearing request must reach the create route. Its host
	// admission can refuse reuse, and a same-key retry can return its original.
	if interactive && agent == protocol.AgentCodex && !restoring && choices == nil {
		cont, err := a.codexBeforeCreate(ctx, c, repo, profile, freshHost)
		if err != nil {
			return err
		}
		if !cont {
			return nil
		}
	}
	var level int
	if local || interactive {
		var warning string
		level, warning, err = a.leadPreflight(ctx, c)
		if err != nil {
			return err
		}
		if warning != "" && !allowNoWorkers {
			return usageError("%s", warning)
		}
	}
	var sess apiv1.Session
	status, err := a.call(ctx, c, http.MethodPost, apiv1.SessionsPath, nil, req, &sess)
	if err != nil {
		if next := titleRefusal(err, req.Title); !errors.Is(next, err) {
			return next
		}
		return codexProjectHint(resourceCreateRefusal(err, choices), req)
	}
	if cmd.c.output == outputText {
		if status == http.StatusOK && givenKey {
			a.outf("%s already exists: idempotency key %s created it, so agent-run did not start another\n", sess.Name, key)
		} else {
			a.outf("created %s\n", sess.Name)
		}
		a.outf("  %s %s, %s, size %s, repo %s\n", sess.Agent, sess.Model, effortText(sess.Effort), firstOf(sess.Size, "M"), sess.Repo)
	}
	if local || interactive {
		if cmd.c.output == outputText {
			a.outf("  level %d\n", level)
		} else {
			a.errf("Session level %d.", level)
		}
	}

	final, waitErr := a.waitForPod(ctx, c, sess, wait, false)
	switch cmd.c.output {
	case outputName:
		a.outf("%s\n", sess.Name)
	case outputJSON:
		if err := a.printJSON(final); err != nil {
			return err
		}
	default:
		if waitErr == nil {
			a.outf("  %s\n", startLine(final, wait))
		}
		switch {
		case interactive && agent == protocol.AgentCodex:
			// Codex remote is a phone-pairing daemon, not a TUI: there is
			// nothing to attach to and no login to run (the keeper owns it).
			a.outf("It runs Codex's phone daemon, not a TUI. Once agent-run show %s says running, pair a phone with: agent-run pair %s\n", sess.Name, sess.Name)
			a.outf("Then start each thread in the ChatGPT app (Remote, then the paired computer). Threads from codex exec or codex queue never show on the phone.\n")
		case interactive:
			shown := sess.Name
			if composed := sessiontitle.Compose(sess.Model, sess.Title); composed != "" {
				shown = composed
			}
			a.outf("It shows in the Claude app as %s once agent-run show %s says remote control: registered (about two minutes).\n", shown, sess.Name)
			a.outf("If it says login-required instead, agent-run login %s status says which login it uses: renew the keeper's shared login (Tom signs in; a workbench session runs agent-run keeper-login claude url), or, for a pod with its own login, agent-run login %s url\n", sess.Name, sess.Name)
			a.outf("Attach to its TUI with: agent-run attach %s (detach with ctrl-b d)\n", sess.Name)
		case local:
			a.outf("Attach to its TUI with: agent-run attach %s (detach with ctrl-b d)\n", sess.Name)
		default:
			a.outf("Follow it with: agent-run show %s\n", sess.Name)
		}
	}
	if cmd.c.output == outputText {
		for _, h := range hints {
			a.outf("%s\n", h)
		}
	}
	if waitErr != nil {
		a.errf("could not follow %s after it was created: %v", sess.Name, waitErr)
		return nil
	}
	if final.Phase == "Failed" {
		return fail(ExitFailed, "%s failed: %s", final.Name, firstOf(podReadyMessage(final), "see agent-run show "+final.Name))
	}
	return nil
}

// codexProjectRefusal is the part of the API's 422 for a Codex task that has no
// accepted project snapshot (internal/apiserver/validate.go).
const codexProjectRefusal = "managed codex tasks require the enabled feature and an accepted project snapshot"

// codexProjectHint adds one line to that refusal when the caller gave --repo
// and no --project: a managed Codex task is a project task, so the usual fix
// is to name the repository as the project. The server stays the authority;
// this only reads its answer and never changes the request or the exit code.
func codexProjectHint(err error, req apiv1.CreateSessionRequest) error {
	var ee *exitError
	if !errors.As(err, &ee) || req.Agent != protocol.AgentCodex || req.Project != "" || req.Repo == "" ||
		!strings.Contains(ee.msg, codexProjectRefusal) {
		return err
	}
	return &exitError{code: ee.code, msg: ee.msg + "\nhint: a Codex task runs against a project; try --project " + req.Repo}
}

// isCommand reports whether word is one of agent-run's commands.
func isCommand(word string) bool {
	return slices.Contains(commands, word)
}

func (a *app) readPrompt(path string) (string, error) {
	var (
		b   []byte
		err error
	)
	if path == "-" {
		b, err = io.ReadAll(io.LimitReader(a.env.Stdin, protocol.MaxPromptBytes+1))
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return "", usageError("--prompt-file: %v", err)
	}
	return string(b), nil
}

// waitForPod polls the session until its pod is Ready, it fails, the scheduler
// cannot place it, or wait is over. It returns the last view it read; an error
// means it could not read one after the create.
// waitForPod polls the session until its pod's start is over (settled). For a
// resume, the session is still Suspended until the operator starts its new
// pod, so Suspended does not count as settled then.
func (a *app) waitForPod(ctx context.Context, c *conn, sess apiv1.Session, wait time.Duration, resuming bool) (apiv1.Session, error) {
	if wait <= 0 || settled(sess, resuming) {
		return sess, nil
	}
	// The deadline is on env's clock, so tests can run it on a fake one.
	deadline := a.env.Now().Add(wait)
	seenUnschedulable := false
	stopOperation, _ := sess.CodexStop()
	for {
		if err := a.env.Sleep(ctx, pollInterval); err != nil {
			return sess, nil
		}
		var cur apiv1.Session
		if _, err := a.call(ctx, c, http.MethodGet, apiv1.SessionPath(sess.Name), nil, nil, &cur); err != nil {
			if ctx.Err() != nil {
				return sess, nil
			}
			return sess, err
		}
		operation, _ := cur.CodexStop()
		if stopOperation != "" && (cur.UID != sess.UID || operation != stopOperation) {
			// A cached GET can predate the operation in the resume response.
			// Only an observation of that operation can finish this wait.
			if !a.env.Now().Before(deadline) {
				return sess, nil
			}
			continue
		}
		if operation != "" {
			stopOperation = operation
		}
		sess = cur
		if settled(sess, resuming) {
			return sess, nil
		}
		if podReadyReason(sess) == unschedulable {
			if seenUnschedulable {
				return sess, nil
			}
			seenUnschedulable = true
		} else {
			seenUnschedulable = false
		}
		if !a.env.Now().Before(deadline) {
			return sess, nil
		}
	}
}

// settled is a session whose start is over, one way or the other.
func settled(s apiv1.Session, resuming bool) bool {
	operation, waiting := s.CodexStop()
	if s.Reaping && (waiting || operation != "") {
		return true
	}
	if waiting || codexStopReplacementUnready(s) {
		return false
	}
	switch s.Phase {
	case "Running", "Idle", "Failed", "Archived":
		return true
	case "Suspended":
		return !resuming
	}
	return s.Reaping
}

func codexStopReplacementUnready(s apiv1.Session) bool {
	operation, waiting := s.CodexStop()
	if operation == "" || waiting || (s.Phase != "Running" && s.Phase != "Idle") {
		return false
	}
	ready := podReady(s)
	return ready == nil || ready.Status != "True"
}

func podReady(s apiv1.Session) *apiv1.Condition {
	for i := range s.Conditions {
		if s.Conditions[i].Type == conditionPodReady {
			return &s.Conditions[i]
		}
	}
	return nil
}

func podReadyReason(s apiv1.Session) string {
	if c := podReady(s); c != nil {
		return c.Reason
	}
	return ""
}

func podReadyMessage(s apiv1.Session) string {
	if c := podReady(s); c != nil {
		return c.Message
	}
	return ""
}

// startLine says how the start went, in one line.
func startLine(s apiv1.Session, wait time.Duration) string {
	switch {
	case s.Reaping:
		return "It is being reaped."
	case s.Phase == "Running" || s.Phase == "Idle":
		return fmt.Sprintf("%s on %s.", s.Phase, firstOf(s.Node, "a node"))
	case s.Phase == "Failed":
		return "Failed: " + firstOf(podReadyMessage(s), "see agent-run show "+s.Name) + "."
	case s.Phase == "Suspended" || s.Phase == "Archived":
		return s.Phase + "."
	case podReadyReason(s) == unschedulable:
		return "Pending: the scheduler cannot place it yet: " + firstOf(s.Pending, "no reason given") + ". It starts when room frees up."
	case wait <= 0:
		return "Pending: not waiting for it to start (--wait 0)."
	}
	return "Still starting: " + firstOf(s.Pending, "no pod yet") + "."
}

func (a *app) outf(format string, args ...any) {
	_, _ = fmt.Fprintf(a.env.Stdout, format, args...)
}
