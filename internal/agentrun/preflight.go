package agentrun

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/version"
)

const (
	exitPreflightUnknown = 8
	preflightNote        = "Provider availability is not checked here."
)

type launchPreflightInput struct {
	agent, model, effort, project, repo, profile, mode, host, name string
	size                                                           string
	resources                                                      *v1alpha1.SessionResources
	coordinator, allowNoWorkers                                    bool
}

type launchPreflightCheck struct {
	ID string `json:"id"`
	apiv1.PreflightFact
}

type launchPreflightReport struct {
	Version            string                    `json:"version"`
	Checks             []launchPreflightCheck    `json:"checks"`
	Note               string                    `json:"note"`
	RequestedResources *apiv1.RequestedResources `json:"requestedResources,omitempty"`
}

func (r launchPreflightReport) exitCode() int {
	code := ExitOK
	for _, check := range r.Checks {
		switch check.State {
		case apiv1.PreflightNotReady:
			return ExitFailed
		case apiv1.PreflightReady, apiv1.PreflightInfo, apiv1.PreflightNotApplicable:
		default:
			code = exitPreflightUnknown
		}
	}
	return code
}

func (a *app) preflight(ctx context.Context, args []string) error {
	cmd := newCommand("preflight", outputJSON)
	choiceFlags := resourceChoiceFlags(cmd.fs)
	var in launchPreflightInput
	var interactive, local bool
	for name, target := range map[string]*string{
		"model": &in.model, "effort": &in.effort, "project": &in.project, "repo": &in.repo,
		"profile": &in.profile, "host": &in.host, "name": &in.name, "size": &in.size,
	} {
		cmd.fs.StringVar(target, name, "", "")
	}
	cmd.fs.StringVar(&in.agent, "agent", protocol.AgentClaude, "")
	cmd.fs.BoolVar(&in.coordinator, "coordinator", false, "")
	cmd.fs.BoolVar(&in.coordinator, "reserved-host", false, "")
	cmd.fs.BoolVar(&interactive, "interactive", false, "")
	cmd.fs.BoolVar(&local, "local", false, "")
	cmd.fs.BoolVar(&in.allowNoWorkers, allowNoWorkersFlag, false, "")
	pos, err := cmd.parse(a, args)
	if err != nil {
		return err
	}
	if len(pos) > 1 || len(pos) == 1 && in.repo != "" && pos[0] != in.repo {
		return usageError("preflight takes one repository name")
	}
	if len(pos) == 1 {
		in.repo = pos[0]
	}
	if !slices.Contains([]string{protocol.AgentCodex, protocol.AgentClaude, protocol.AgentCursor, protocol.AgentOpencode}, in.agent) {
		return usageError("preflight --agent must be codex, claude, cursor or opencode")
	}
	if in.profile != "" && !projectName.MatchString(in.profile) {
		return usageError("preflight --profile must be a profile name")
	}
	thread := in.coordinator || in.host != "" || in.name != ""
	in.resources = resourceChoices(choiceFlags)
	in.size = strings.ToUpper(in.size)
	if in.size != "" && !slices.Contains([]string{"S", "M", "L"}, in.size) {
		return usageError("--size is S, M or L")
	}
	if thread && (in.resources != nil || in.size != "") {
		return usageError("resource choices and --size require a new session")
	}
	if local && interactive || thread && (local || interactive) {
		return usageError("choose one of --local, --interactive or a thread on an existing host")
	}
	in.mode = protocol.ModeTask
	switch {
	case thread:
		in.mode = "thread"
	case interactive:
		in.mode = protocol.ModeRemote
	case local:
		in.mode = protocol.ModeLocal
	}
	if in.agent == protocol.AgentClaude && in.model == "" {
		in.model = firstOf(a.env.Getenv(envDefaultModel), DefaultClaudeModel)
	}

	cmd.c.conn.existingTokenOnly = true
	observed, err := a.readLaunchPreflight(ctx, cmd.c.conn, in)
	if err != nil {
		return err
	}
	report := buildLaunchPreflight(in, observed, productionPreflightSource())
	if cmd.c.output == outputJSON {
		if err := a.printJSON(report); err != nil {
			return err
		}
	} else {
		for _, check := range report.Checks {
			if _, err := fmt.Fprintf(a.env.Stdout, "%s: %s — %s\n", check.ID, check.State, check.Reason); err != nil {
				return err
			}
		}
		if r := report.RequestedResources; r != nil {
			if _, err := fmt.Fprintf(a.env.Stdout, "Preset %s, CPU request %s, limit %s, memory request %s, limit %s, /tmp %s, HOME %s\n",
				r.Preset, r.CPURequest, r.CPULimit, r.MemoryRequest, r.MemoryLimit, r.TmpLimit, r.HomeRequest); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintln(a.env.Stdout, report.Note); err != nil {
			return err
		}
	}
	return &exitError{code: report.exitCode()}
}

type launchPreflightReads struct {
	operator apiv1.LaunchPreflight
	fleet    apiv1.Fleet
	caller   apiv1.Session
	host     apiv1.Session
	// Phone visibility needs its own observation. No production read supplies it today.
	phoneVisibility apiv1.PreflightFact
}

// Preflight reads are serial. Keep the token used for the last request so a
// diagnostic can redact it even if the projected token has since rotated.
type preflightToken struct {
	tokenSource
	last string
}

func (t *preflightToken) Token(ctx context.Context) (string, error) {
	token, err := t.tokenSource.Token(ctx)
	t.last = token
	return token, err
}

func preflightReadError(err error, token string) error {
	var e *exitError
	if !errors.As(err, &e) {
		return nil
	}
	code := e.code
	switch code {
	case ExitAuth, ExitUsage, ExitRetry:
	case ExitFailed:
		code = ExitRetry
	default:
		return nil
	}
	// The shared 401 diagnostic includes a second line about the token source.
	message := e.msg
	if token != "" {
		message = strings.ReplaceAll(message, token, "[redacted]")
	}
	if end := strings.IndexAny(message, "\r\n"); end >= 0 {
		message = message[:end]
	}
	return fail(code, "%s", strings.TrimSpace(message))
}

func (a *app) readLaunchPreflight(ctx context.Context, opts connOpts, in launchPreflightInput) (launchPreflightReads, error) {
	var observed launchPreflightReads
	c, err := a.connect(ctx, opts)
	if err != nil {
		return observed, preflightReadError(err, "")
	}
	token := &preflightToken{tokenSource: c.token}
	c.token = token
	// An older server can still answer the fleet and dispatch GETs when the
	// preflight route is absent. Connection and read failures stop the report.
	q := url.Values{"agent": {in.agent}, "model": {in.model}, "effort": {in.effort},
		"project": {in.project}, "repo": {in.repo}, "profile": {in.profile}, "mode": {in.mode}}
	if in.host != "" && projectName.MatchString(in.host) {
		q.Set("host", in.host)
	}
	if in.coordinator {
		q.Set("coordinator", "true")
	}
	if in.size != "" {
		q.Set("size", in.size)
	}
	setResourceQuery(q, in.resources)
	status, err := a.call(ctx, c, http.MethodGet, apiv1.LaunchPreflightPath, q, nil, &observed.operator)
	if status == http.StatusBadRequest {
		if in.resources != nil || in.size != "" {
			return observed, usageError("the operator rejected the preflight resource selectors")
		}
		return observed, usageError("the operator rejected the launch preflight selectors")
	}
	if fatal := preflightReadError(err, token.last); fatal != nil {
		return observed, fatal
	}
	if err != nil || observed.operator.Version != apiv1.LaunchPreflightVersion {
		observed.operator = apiv1.LaunchPreflight{}
	}
	_, err = a.call(ctx, c, http.MethodGet, apiv1.FleetPath, nil, nil, &observed.fleet)
	if fatal := preflightReadError(err, token.last); fatal != nil {
		return observed, fatal
	}
	if err != nil {
		observed.fleet = apiv1.Fleet{}
	}
	if in.mode == "thread" {
		if projectName.MatchString(in.host) {
			host, err := a.readSessionDispatch(ctx, c, in.host)
			if fatal := preflightReadError(err, token.last); fatal != nil {
				return observed, fatal
			}
			// Legacy operators can still report the selected session's
			// status. With a new operator, bind it to the host it checked.
			if host.UID != "" && (observed.operator.Version == "" || host.UID == observed.operator.HostUID) {
				observed.host = host
			}
		}
	} else {
		name := observed.operator.CallerSession
		if name == "" && c.sessionPod {
			name = a.env.Getenv("HOSTNAME")
		}
		if projectName.MatchString(name) {
			observed.caller, err = a.readSessionDispatch(ctx, c, name)
			if fatal := preflightReadError(err, token.last); fatal != nil {
				return observed, fatal
			}
		}
	}
	return observed, nil
}

type launchPreflightSource struct {
	client              version.Info
	validateCodex       func(string, string) error
	validateCoordinator func(string, string) error
	agent, helper       protocol.CodexCatalog
	installedCatalog    func(string) protocol.CodexCatalog
}

func productionPreflightSource() launchPreflightSource {
	return launchPreflightSource{
		client: version.Get(), validateCodex: protocol.ValidateCodexEffort,
		validateCoordinator: protocol.CoordinatorModelEffort,
		agent:               protocol.CodexAgentCatalog(), helper: protocol.CodexLoginHelperCatalog(),
		installedCatalog: protocol.CodexCatalogForAgentDigest,
	}
}

func buildLaunchPreflight(in launchPreflightInput, live launchPreflightReads, source launchPreflightSource) launchPreflightReport {
	report := launchPreflightReport{Version: apiv1.LaunchPreflightVersion, Note: preflightNote}
	add := func(id string, fact apiv1.PreflightFact) {
		report.Checks = append(report.Checks, launchPreflightCheck{ID: id, PreflightFact: fact})
	}
	clientState := apiv1.PreflightReady
	if source.client.Commit == "" || source.client.Commit == "unknown" {
		clientState = apiv1.PreflightUnknown
	}
	add("client", launchFact(clientState, "agent-run %s reports commit %s.", source.client.Version, source.client.Commit))
	add("launch", preflightLaunchPath(in, source.validateCoordinator))
	add("model.permitted", preflightPermission(in, live.operator.Model, source.validateCodex))
	if in.agent == protocol.AgentCodex {
		add("model.qualified.agent", preflightAgentCatalog(in.model, source.agent))
		add("model.qualified.loginHelper", preflightLoginHelper(in.model, source.helper))
	}
	add("fleet", preflightFleet(live.fleet))
	if in.mode == "thread" {
		add("image.newSession", launchFact(apiv1.PreflightNotApplicable, "A thread uses its existing host's image."))
	} else {
		add("image.newSession", preflightNewSessionImage(live))
	}
	add("model.installed", preflightInstalled(in, live, source.installedCatalog))
	add("profile", knownPreflightFact(live.operator.Profile, "The operator's launch profile read is unavailable."))
	if in.resources != nil || in.size != "" {
		check := live.operator.ResourceCheck
		if check == nil || check.State == apiv1.PreflightReady && live.operator.RequestedResources == nil {
			add("resources", launchFact(apiv1.PreflightUnknown, "The operator did not resolve the requested resources."))
		} else {
			add("resources", knownPreflightFact(*check, "The operator's resource verdict is unavailable."))
			if check.State == apiv1.PreflightReady {
				report.RequestedResources = live.operator.RequestedResources
			}
		}
	}
	add("dispatch", preflightDispatch(in, live))
	add("project", knownPreflightFact(live.operator.Project, "The operator's accepted project catalog read is unavailable."))
	if in.mode == "thread" {
		add("host", knownPreflightFact(live.operator.Host, "The operator's launch host read is unavailable."))
	} else {
		add("host", launchFact(apiv1.PreflightNotApplicable, "A new session requires no existing host."))
	}
	pairing, phone := preflightPhone(in, live.host)
	if in.mode == "thread" {
		phone = knownPreflightFact(live.phoneVisibility, phone.Reason)
	}
	add("pairing", pairing)
	add("phone", phone)
	return report
}

func launchFact(state, format string, args ...any) apiv1.PreflightFact {
	return apiv1.PreflightFact{State: state, Reason: fmt.Sprintf(format, args...)}
}

func knownPreflightFact(fact apiv1.PreflightFact, missing string) apiv1.PreflightFact {
	if fact.Reason != "" && !strings.ContainsAny(fact.Reason, "\r\n") && slices.Contains([]string{apiv1.PreflightReady, apiv1.PreflightNotReady, apiv1.PreflightUnknown}, fact.State) {
		return fact
	}
	return launchFact(apiv1.PreflightUnknown, "%s", missing)
}

func preflightLaunchPath(in launchPreflightInput, validateCoordinator func(string, string) error) apiv1.PreflightFact {
	if in.coordinator {
		if err := validateCoordinator(in.model, in.effort); err != nil {
			return launchFact(apiv1.PreflightNotReady, "%s", err)
		}
		if in.allowNoWorkers || in.agent != protocol.AgentCodex || !projectName.MatchString(in.host) ||
			!apiv1.ValidThreadName(in.name) || in.project != "" {
			return launchFact(apiv1.PreflightNotReady, "A privileged coordinator thread requires Codex, an explicit reserved workbench host, a valid thread name and no project or --allow-no-workers.")
		}
		return launchFact(apiv1.PreflightReady, "The coordinator check accepts the requested model and effort, host selector and thread name.")
	}
	switch {
	case in.allowNoWorkers && (in.mode == protocol.ModeTask || in.mode == "thread"):
		return launchFact(apiv1.PreflightNotReady, "The --allow-no-workers selector requires an interactive new session.")
	case in.mode == "thread" && (in.agent != protocol.AgentCodex || in.project != "" || in.effort == "" ||
		!projectName.MatchString(in.host) || in.name != "" && !apiv1.ValidThreadName(in.name)):
		return launchFact(apiv1.PreflightNotReady, "An existing-host thread requires Codex, an explicit host and effort, a valid thread name if supplied, and no project.")
	case in.mode == protocol.ModeRemote && in.project != "":
		return launchFact(apiv1.PreflightNotReady, "The --interactive launch path does not take a project selector.")
	case in.agent == protocol.AgentCodex && in.mode == protocol.ModeLocal:
		return launchFact(apiv1.PreflightNotReady, "Codex sessions cannot launch with --local.")
	case in.agent == protocol.AgentCursor && (in.mode != protocol.ModeTask || in.effort != ""):
		return launchFact(apiv1.PreflightNotReady, "Cursor requires task mode and encodes effort in its model ID.")
	case in.agent == protocol.AgentOpencode:
		return launchFact(apiv1.PreflightNotReady, "OpenCode session launches are unavailable.")
	default:
		return launchFact(apiv1.PreflightReady, "The selectors fit the requested launch path.")
	}
}

func preflightPermission(in launchPreflightInput, operator apiv1.PreflightFact, validateCodex func(string, string) error) apiv1.PreflightFact {
	var err error
	switch in.agent {
	case protocol.AgentCodex:
		err = validateCodex(in.model, in.effort)
	case protocol.AgentClaude:
		err = checkClaudeModel(in.model, "--model")
		if err == nil {
			_, err = claudeEffort(in.model, in.effort)
		}
	case protocol.AgentCursor:
		err = protocol.ValidateCursorModel(in.model)
	}
	if err != nil {
		return launchFact(apiv1.PreflightNotReady, "This client refuses exact model %q or its requested effort %q.", in.model, in.effort)
	}
	switch operator.State {
	case apiv1.PreflightReady:
		return launchFact(apiv1.PreflightReady, "This client and the running operator accept exact model %q with the requested effort.", in.model)
	case apiv1.PreflightNotReady:
		refusal := launchFact(apiv1.PreflightNotReady, "The running operator refuses exact model %q or its requested effort %q.", in.model, in.effort)
		if in.coordinator && operator.Reason != "" && !strings.ContainsAny(operator.Reason, "\r\n") {
			refusal.Reason = operator.Reason
		}
		return refusal
	default:
		return launchFact(apiv1.PreflightUnknown, "This client accepts exact model %q, but the running operator's model validator read is unavailable.", in.model)
	}
}

func preflightAgentCatalog(model string, catalog protocol.CodexCatalog) apiv1.PreflightFact {
	switch {
	case catalog.Version == "" || len(catalog.Models) == 0:
		return launchFact(apiv1.PreflightUnknown, "The source-pinned agent image catalog is unavailable.")
	case !slices.Contains(catalog.Models, model):
		return launchFact(apiv1.PreflightNotReady, "The source-pinned agent image catalog %s used for inference lacks %q.", catalog.Version, model)
	default:
		return launchFact(apiv1.PreflightReady, "The source-pinned agent image catalog %s used for inference includes %q.", catalog.Version, model)
	}
}

func preflightLoginHelper(model string, catalog protocol.CodexCatalog) apiv1.PreflightFact {
	const signIn = "the helper handles sign-in only and the agent serves the model, so launch readiness is independent of the helper catalog."
	switch {
	case catalog.Version == "" || len(catalog.Models) == 0:
		return launchFact(apiv1.PreflightInfo, "The source-pinned login helper catalog is unavailable, but %s", signIn)
	case !slices.Contains(catalog.Models, model):
		return launchFact(apiv1.PreflightInfo, "The source-pinned login helper catalog %s lacks %q, but %s", catalog.Version, model, signIn)
	default:
		return launchFact(apiv1.PreflightInfo, "The source-pinned login helper catalog %s includes %q, and %s", catalog.Version, model, signIn)
	}
}

func preflightFleet(fleet apiv1.Fleet) apiv1.PreflightFact {
	if fleet.Revision == "" || fleet.RevisionError != "" {
		return launchFact(apiv1.PreflightUnknown, "The fleet read did not report a current template revision.")
	}
	return launchFact(apiv1.PreflightReady, "The fleet reports template revision %q.", fleet.Revision)
}

func preflightNewSessionImage(live launchPreflightReads) apiv1.PreflightFact {
	op := live.operator
	if op.AgentImage == "" || op.TemplateRevision == "" {
		return launchFact(apiv1.PreflightUnknown, "The operator's new-session agent image read is unavailable.")
	}
	if live.fleet.RevisionError != "" || live.fleet.Revision != op.TemplateRevision {
		return launchFact(apiv1.PreflightUnknown, "The operator reports new sessions use %q but the fleet read does not confirm that template revision.", op.AgentImage)
	}
	return launchFact(apiv1.PreflightReady, "The current templates select agent image %q for a new session.", op.AgentImage)
}

var preflightAgentImage = regexp.MustCompile(`^ghcr\.io/thaynes43/dev-env(:[a-zA-Z0-9_.-]+)?@(sha256:[a-f0-9]{64})$`)

func preflightInstalled(in launchPreflightInput, live launchPreflightReads, catalogForDigest func(string) protocol.CodexCatalog) apiv1.PreflightFact {
	if in.agent != protocol.AgentCodex {
		return launchFact(apiv1.PreflightNotApplicable, "The installed Codex model catalog applies only to Codex launches.")
	}
	op := live.operator
	if op.OperatorVersion == "" || op.OperatorCommit == "" || op.OperatorCommit == "unknown" {
		return launchFact(apiv1.PreflightUnknown, "The running operator did not report its build identity.")
	}
	image := op.AgentImage
	operator := fmt.Sprintf("operator %s (commit %s)", op.OperatorVersion, op.OperatorCommit)
	if in.mode == "thread" {
		image = op.HostImage
		if image == "" {
			return launchFact(apiv1.PreflightUnknown, "The %s reports new sessions use %q but has no installed image read for the selected host.", operator, op.AgentImage)
		}
	} else if fact := preflightNewSessionImage(live); fact.State != apiv1.PreflightReady {
		return fact
	}
	if match := preflightAgentImage.FindStringSubmatch(image); match != nil {
		catalog := catalogForDigest(match[2])
		if catalog.Version != "" && len(catalog.Models) > 0 {
			if !slices.Contains(catalog.Models, in.model) {
				return launchFact(apiv1.PreflightNotReady, "The %s reports image %q, whose Codex catalog %s lacks %q.", operator, image, catalog.Version, in.model)
			}
			return launchFact(apiv1.PreflightReady, "The %s reports image %q, whose Codex catalog %s includes %q.", operator, image, catalog.Version, in.model)
		}
	}
	return launchFact(apiv1.PreflightUnknown, "The %s reports image %q but this client has no Codex catalog evidence for that image.", operator, image)
}

func preflightDispatch(in launchPreflightInput, live launchPreflightReads) apiv1.PreflightFact {
	if in.mode == "thread" {
		if live.host.Dispatch == nil {
			return launchFact(apiv1.PreflightUnknown, "The selected host's session dispatch read is unavailable.")
		}
		dispatch := live.host.Dispatch
		return launchFact(apiv1.PreflightReady, "The thread stays at the host's level %d and the host %s start sessions.", dispatch.Level, preflightCan(dispatch.MayStartSessions))
	}
	if live.caller.Dispatch != nil && live.caller.Name != "" {
		dispatch := live.caller.Dispatch
		if !dispatch.MayStartSessions || live.caller.Caller != "" {
			return launchFact(apiv1.PreflightNotReady, "The caller at level %d cannot start the proposed level %d session.", dispatch.Level, dispatch.Level+1)
		}
		level := dispatch.Level + 1
		if level >= apiv1.MaxSessionDepth && in.mode != protocol.ModeTask && !in.allowNoWorkers {
			return launchFact(apiv1.PreflightNotReady, "The new session would run at level %d and cannot start sessions without a raise, so the launch requires --allow-no-workers.", level)
		}
		return launchFact(apiv1.PreflightReady, "The new session would run at level %d and %s start sessions by depth.", level, preflightCan(level < apiv1.MaxSessionDepth))
	}
	if live.operator.Version != "" && live.operator.CallerSession == "" && live.caller.Name == "" {
		return launchFact(apiv1.PreflightReady, "A session started directly by this caller would run at level 0 and can start sessions by depth.")
	}
	return launchFact(apiv1.PreflightUnknown, "The caller's session dispatch read did not report its level and ability to start sessions.")
}

func preflightCan(ok bool) string {
	if ok {
		return "can"
	}
	return "cannot"
}

func preflightPhone(in launchPreflightInput, host apiv1.Session) (apiv1.PreflightFact, apiv1.PreflightFact) {
	switch in.mode {
	case protocol.ModeTask, protocol.ModeLocal:
		return launchFact(apiv1.PreflightNotApplicable, "This launch needs no phone pairing."),
			launchFact(apiv1.PreflightNotApplicable, "This launch does not require phone visibility.")
	case protocol.ModeRemote:
		if in.agent == protocol.AgentClaude {
			return launchFact(apiv1.PreflightNotApplicable, "Claude Remote Control does not use Codex host pairing."),
				launchFact(apiv1.PreflightUnknown, "There is no phone visibility read for a session that has yet to start.")
		}
		return launchFact(apiv1.PreflightUnknown, "The daemon and pairing status can be read only once the host is running."),
			launchFact(apiv1.PreflightUnknown, "There is no phone visibility read for a host that has yet to start.")
	}
	pairing := launchFact(apiv1.PreflightUnknown, "The selected host's Remote Control pairing status read is unavailable.")
	phone := launchFact(apiv1.PreflightUnknown, "The operator has no read for what the phone can see.")
	if host.Phase == "Running" && host.Agent == protocol.AgentCodex && host.Mode == protocol.ModeRemote && host.RemoteControl != nil {
		switch host.RemoteControl.State {
		case protocol.CodexRemoteUnpaired:
			pairing = launchFact(apiv1.PreflightNotReady, "The host's daemon is connected and has never issued a pairing code.")
		case protocol.CodexRemoteCodeIssued:
			pairing = launchFact(apiv1.PreflightReady, "The host's daemon is connected and reports that a pairing code was issued.")
		case protocol.RemoteLoginRequired, protocol.RemoteOffline, protocol.CodexRemoteErrored, protocol.RemoteStarting:
			pairing = launchFact(apiv1.PreflightNotReady, "The host reports Remote Control state %q.", host.RemoteControl.State)
		}
	}
	return pairing, phone
}
