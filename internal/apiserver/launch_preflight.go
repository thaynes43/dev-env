package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
	"github.com/thaynes43/dev-env/internal/templates"
	"github.com/thaynes43/dev-env/internal/version"
)

func preflightFact(state, format string, args ...any) apiv1.PreflightFact {
	return apiv1.PreflightFact{State: state, Reason: fmt.Sprintf(format, args...)}
}

func (s *Server) launchPreflight(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	// Portal-launch callers are derived only inside the portal launch route.
	if c.kind != kindHuman && c.kind != kindClient && c.kind != kindSession {
		return 0, nil, forbidden("launch preflight requires a session, human or trusted client caller")
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return 0, nil, badRequest("launch preflight selectors are invalid")
	}
	for key, values := range q {
		if !slices.Contains([]string{"agent", "model", "effort", "project", "repo", "profile", "mode", "host", "coordinator", "size", "cpu", "memory", "tmp", "home"}, key) ||
			len(values) != 1 || len(values[0]) > 256 {
			return 0, nil, badRequest("launch preflight selectors are invalid")
		}
	}
	agent, mode := q.Get("agent"), q.Get("mode")
	if !slices.Contains([]string{"task", "local", "remote", "thread"}, mode) ||
		(q.Get("coordinator") != "" && (q.Get("coordinator") != "true" || mode != "thread")) ||
		(q.Get("host") != "" && (mode != "thread" || !projectcatalog.ValidName(q.Get("host")))) {
		return 0, nil, badRequest("launch preflight mode or host selectors are invalid")
	}
	if profile := q.Get("profile"); profile != "" && !projectcatalog.ValidName(profile) {
		return 0, nil, badRequest("the launch preflight profile selector must be a profile name")
	}

	build := version.Get()
	result := apiv1.LaunchPreflight{
		Version: apiv1.LaunchPreflightVersion, OperatorVersion: build.Version, OperatorCommit: build.Commit,
		Model:   preflightModel(agent, q.Get("model"), q.Get("effort")),
		Project: s.preflightProject(ctx, c, agent, mode, q.Get("project"), q.Get("repo")),
		Host:    preflightFact(apiv1.PreflightNotApplicable, "This launch uses a new session and needs no existing host."),
	}
	if c.session != nil {
		result.CallerSession = c.session.Name
	}
	tmpl, _ := s.codexHostTemplates(ctx)
	if tmpl != nil {
		result.TemplateRevision, result.AgentImage = tmpl.Revision(), tmpl.Image
	}
	if choices, err := preflightResourceChoices(q); err != nil {
		return 0, nil, err
	} else if choices != nil || q.Has("size") {
		if mode == "thread" {
			return 0, nil, badRequest("resource choices and size apply only to a new session")
		}
		if choices != nil {
			if err := s.authorizeResourceChoices(c); err != nil {
				return 0, nil, err
			}
		}
		result.ResourceCheck, result.RequestedResources = s.preflightResources(ctx, q, tmpl, choices)
	}

	if mode == "thread" {
		if q.Get("coordinator") == "true" {
			if err := protocol.CoordinatorModelEffort(q.Get("model"), q.Get("effort")); err != nil {
				result.Model = preflightFact(apiv1.PreflightNotReady, "%s", err)
			}
		}
		s.preflightThreadHost(ctx, c, q, &result)
	} else {
		result.Profile = s.preflightProfile(ctx, c, tmpl, agent, mode, q.Get("profile"))
		if c.kind == kindSession && result.Profile.State != apiv1.PreflightNotReady {
			count, err := s.runningChildren(ctx, c.parent, v1alpha1.AgentKind(agent))
			switch {
			case err != nil:
				result.Profile = preflightFact(apiv1.PreflightUnknown, "The operator could not count this session's unfinished children.")
			case count >= maxRunningChildrenPerAgent:
				result.Profile = preflightFact(apiv1.PreflightNotReady,
					"This session already has %d unfinished children for the requested agent (limit %d) and one must finish first.",
					count, maxRunningChildrenPerAgent)
			}
		}
	}
	return http.StatusOK, result, nil
}

func preflightResourceChoices(q url.Values) (*v1alpha1.SessionResources, error) {
	r := v1alpha1.SessionResources{CPU: q.Get("cpu"), Memory: q.Get("memory"), Tmp: q.Get("tmp"), Home: q.Get("home")}
	for _, key := range []string{"cpu", "memory", "tmp", "home"} {
		if q.Has(key) && q.Get(key) == "" {
			return nil, invalid(fieldError(key, "use a nonempty resource quantity"))
		}
	}
	if r == (v1alpha1.SessionResources{}) {
		return nil, nil
	}
	return &r, nil
}

func (s *Server) preflightResources(ctx context.Context, q url.Values, t *templates.Templates, choices *v1alpha1.SessionResources) (*apiv1.PreflightFact, *apiv1.RequestedResources) {
	fact := preflightFact(apiv1.PreflightUnknown, "The resource templates could not be read.")
	if t == nil {
		return &fact, nil
	}
	if choices != nil && q.Get("project") != "" && s.PrivatePilot != nil {
		fact = preflightFact(apiv1.PreflightNotReady, "Sealed pilot creates use their fixed resource preset.")
		return &fact, nil
	}
	candidate := &v1alpha1.AgentSession{Spec: v1alpha1.AgentSessionSpec{Size: v1alpha1.SizeClass(q.Get("size")), Resources: choices}}
	resolved, err := t.AdmitResourceChoices(candidate)
	if err != nil {
		fact = preflightFact(apiv1.PreflightNotReady, "%s", err)
		return &fact, nil
	}
	if choices != nil {
		// Probe the installed schema with an inert, strict dry run. A locally
		// valid choice can still be refused by an older installed CRD.
		parsed, err := v1alpha1.ParseSessionResources(choices, false)
		if err != nil {
			fact = preflightFact(apiv1.PreflightNotReady, "%s", err)
			return &fact, nil
		}
		candidate.Namespace, candidate.GenerateName = s.Policy.SessionNamespace, "resource-preflight-"
		candidate.Spec.Resources = parsed.Canonical()
		candidate.Spec.Repo = "resource-preflight"
		candidate.Spec.Agent = v1alpha1.AgentKind(q.Get("agent"))
		candidate.Spec.Model = q.Get("model")
		candidate.Spec.Mode = v1alpha1.SessionMode(q.Get("mode"))
		if candidate.Spec.Mode == v1alpha1.ModeTask {
			candidate.Spec.Prompt = "resource preflight"
		}
		if err := s.Client.Create(ctx, candidate, client.DryRunAll, client.FieldValidation(metav1.FieldValidationStrict)); err != nil {
			fact = preflightFact(apiv1.PreflightUnknown, "The installed Session schema could not be checked.")
			if staleResourcesCRD(err) {
				fact = preflightFact(apiv1.PreflightNotReady, "%s", apiv1.ResourceSchemaUnsupportedMessage)
			}
			return &fact, nil
		}
	}
	fact = preflightFact(apiv1.PreflightReady, "The resource request fits the template bounds.")
	return &fact, requestedResources(resolved)
}

func preflightModel(agent, model, effort string) apiv1.PreflightFact {
	var permitted bool
	switch agent {
	case protocol.AgentCodex:
		permitted = protocol.ValidateCodexEffort(model, effort) == nil
	case protocol.AgentClaude:
		if err := claudeLaunchModelError(model); err != nil {
			return preflightFact(apiv1.PreflightNotReady, "%s", err)
		}
		permitted = effort == "" || apiv1.ClaudeEffortAccepted(model, effort)
	case protocol.AgentCursor:
		permitted = protocol.ValidateCursorModel(model) == nil && effort == ""
	default:
		return preflightFact(apiv1.PreflightUnknown, "The operator has no model verdict for this agent.")
	}
	if !permitted {
		return preflightFact(apiv1.PreflightNotReady, "The running operator refuses this model or effort.")
	}
	return preflightFact(apiv1.PreflightReady, "The running operator accepts this model and effort.")
}

func (s *Server) preflightProject(ctx context.Context, c *caller, agent, mode, project, repo string) apiv1.PreflightFact {
	if project == "" {
		switch {
		case mode == "task" && (agent == protocol.AgentCodex || agent == protocol.AgentCursor):
			return preflightFact(apiv1.PreflightNotReady, "This agent requires an accepted project for task mode.")
		case repo == "" && mode != "thread":
			return preflightFact(apiv1.PreflightNotReady, "A new session requires a repository or project.")
		case repo == "":
			return preflightFact(apiv1.PreflightReady, "The thread uses the existing host's repository.")
		case !apiv1.ValidRepoName(repo):
			return preflightFact(apiv1.PreflightNotReady, "The repository selector must be a repository name.")
		default:
			return preflightFact(apiv1.PreflightUnknown, "There is no accepted catalog lookup for a repository without a project.")
		}
	}
	if !projectcatalog.ValidName(project) {
		return preflightFact(apiv1.PreflightNotReady, "The project selector must be a declared project name.")
	}
	if c.kind == kindSession && !s.isWorkbenchSession(c) {
		if c.session == nil {
			return preflightFact(apiv1.PreflightUnknown, "The operator could not bind the caller to an accepted project.")
		}
		snapshot, err := claimSnapshot(c.session)
		if err != nil || snapshot.Project() != project {
			return preflightFact(apiv1.PreflightUnknown, "The caller can check only its own accepted project catalog entry.")
		}
	}
	if s.Projects == nil {
		return preflightFact(apiv1.PreflightNotReady, "The operator has no accepted project catalog configured.")
	}
	catalog, err := s.Projects.catalog(ctx, s.Live)
	if err != nil {
		return preflightFact(apiv1.PreflightUnknown, "The operator could not read the accepted project catalog.")
	}
	candidates, err := catalog.ProjectSnapshot(project)
	if err != nil {
		return preflightFact(apiv1.PreflightNotReady, "Project %q is absent from the accepted catalog.", project)
	}
	names := make([]string, 0, len(candidates.Repositories()))
	for _, candidate := range candidates.Repositories() {
		if owner, _, _ := strings.Cut(candidate.GitHub, "/"); owner == s.Projects.CloneOwner {
			names = append(names, candidate.Name)
		}
	}
	if repo == "" && len(candidates.Repositories()) > 1 && len(names) > 0 {
		return preflightFact(apiv1.PreflightNotReady, "Project %q requires --repo to select one of %s.", project, strings.Join(names, ", "))
	}
	snapshot, err := catalog.Snapshot(project, repo)
	if err != nil || !slices.Contains(names, snapshot.Selected().Name) {
		return preflightFact(apiv1.PreflightNotReady, "The requested repository is ineligible for project %q.", project)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil || len(raw) > projectcatalog.MaxSnapshotBytes {
		return preflightFact(apiv1.PreflightNotReady, "The accepted project snapshot exceeds the launch limit.")
	}
	if !s.PrivateProjectTasks || agent == protocol.AgentCodex && !s.ManagedCodexTasks {
		return preflightFact(apiv1.PreflightNotReady, "Project %q and repository %q are in the catalog, but the operator has this project task route disabled.", project, snapshot.Selected().Name)
	}
	return preflightFact(apiv1.PreflightReady, "Project %q and repository %q are eligible in the accepted catalog.", project, snapshot.Selected().Name)
}

func (s *Server) preflightProfile(ctx context.Context, c *caller, tmpl *templates.Templates, agent, mode, requested string) apiv1.PreflightFact {
	if s.callerHasTaskBudget(c) {
		if agent == protocol.AgentCursor {
			return preflightFact(apiv1.PreflightNotReady, "A budget-bound caller cannot dispatch a Cursor task.")
		}
		return preflightFact(apiv1.PreflightNotReady, "A budget-bound session cannot launch child sessions.")
	}
	if tmpl == nil {
		if agent == protocol.AgentCursor {
			return preflightFact(apiv1.PreflightUnknown, "The operator could not read the deployed profiles or evaluate the Cursor enablement gate.")
		}
		return preflightFact(apiv1.PreflightUnknown, "The operator could not read the deployed profiles.")
	}
	profile := requested
	if agent == protocol.AgentCodex && mode == "remote" && c.kind == kindSession {
		if !s.isWorkbenchSession(c) {
			return preflightFact(apiv1.PreflightNotReady, "Only Tom, a trusted client or the workbench may launch a Codex remote host.")
		}
		if requested != "" {
			return preflightFact(apiv1.PreflightNotReady, "A workbench session can launch a Codex remote host only with the profile selector omitted.")
		}
	} else if c.kind == kindSession && !s.isWorkbenchSession(c) {
		switch {
		case c.profile == "":
			return preflightFact(apiv1.PreflightUnknown, "The operator could not resolve the calling session's profile.")
		case s.Policy.NamedCoordinatorIdentities && templates.IsCoordinatorServiceAccount(tmpl.Profiles[c.profile].ServiceAccount):
			if requested != "" {
				return preflightFact(apiv1.PreflightNotReady, "A child of a named coordinator session requires the profile selector to be omitted.")
			}
		case requested != "" && requested != c.profile:
			return preflightFact(apiv1.PreflightNotReady, "The caller cannot launch a child with requested profile %q.", requested)
		default:
			profile = c.profile
		}
	}
	name, spec, err := tmpl.Profile(profile)
	if err != nil {
		return preflightFact(apiv1.PreflightNotReady, "Requested profile %q is absent from the deployed templates.", profile)
	}
	if agent == protocol.AgentCodex && mode == "remote" {
		candidate := &v1alpha1.AgentSession{
			ObjectMeta: metav1.ObjectMeta{Namespace: s.Policy.SessionNamespace},
			Spec:       v1alpha1.AgentSessionSpec{Agent: v1alpha1.AgentCodex, Mode: v1alpha1.ModeRemote, Profile: profile},
		}
		if err := s.admitCodexHost(ctx, candidate, codexworkbench.Resolve(tmpl, profile), true); err != nil {
			return preflightGateError(err, "Codex remote host policy")
		}
	}
	if s.Policy.NamedCoordinatorIdentities && templates.IsCoordinatorServiceAccount(spec.ServiceAccount) &&
		(agent != protocol.AgentClaude || !s.mayLaunchNamedCoordinator(c)) {
		return preflightFact(apiv1.PreflightNotReady, "The caller or requested agent cannot launch with the named coordinator profile %q.", name)
	}
	if agent == protocol.AgentCursor {
		if err := s.cursorEnabled(ctx); err != nil {
			return preflightGateError(err, "Cursor enablement")
		}
	}
	return preflightFact(apiv1.PreflightReady, "The new session would use profile %q.", name)
}

func preflightGateError(err error, gate string) apiv1.PreflightFact {
	var refusal *apiError
	if errors.As(err, &refusal) && refusal.status < http.StatusInternalServerError {
		return preflightFact(apiv1.PreflightNotReady, "%s.", strings.TrimSuffix(refusal.body.Message, "."))
	}
	return preflightFact(apiv1.PreflightUnknown, "The operator could not evaluate the %s gate.", gate)
}

func (s *Server) preflightThreadHost(ctx context.Context, c *caller, q url.Values, result *apiv1.LaunchPreflight) {
	result.Profile = preflightFact(apiv1.PreflightUnknown, "The thread inherits the profile of its selected host.")
	coordinator := q.Get("coordinator") == "true"
	name := q.Get("host")
	if coordinator && (s.CodexWorkbenchHosts.Name == "" || name != s.CodexWorkbenchHosts.Name) {
		result.Host = preflightFact(apiv1.PreflightNotReady, "This launch requires the exact workbench host reserved by the operator.")
		return
	}
	if name == "" {
		result.Host = preflightFact(apiv1.PreflightUnknown, "There is no explicit host to check.")
		return
	}
	result.Host = preflightFact(apiv1.PreflightUnknown, "The operator could not read the selected host and its running pod.")
	if s.Live == nil {
		return
	}
	var host v1alpha1.AgentSession
	if err := s.Live.Get(ctx, types.NamespacedName{Namespace: s.Policy.SessionNamespace, Name: name}, &host); err != nil {
		if apierrors.IsNotFound(err) {
			result.Host = preflightFact(apiv1.PreflightNotReady, "The selected Codex host %q is absent.", name)
		}
		return
	}
	if host.Spec.Agent != v1alpha1.AgentCodex || host.Spec.Mode != v1alpha1.ModeRemote ||
		host.Status.Phase != v1alpha1.PhaseRunning || host.Spec.OperatingMode == v1alpha1.OperatingModeSuspended || !host.DeletionTimestamp.IsZero() {
		result.Host = preflightFact(apiv1.PreflightNotReady, "The selected session %q is not a running Codex remote host.", name)
		return
	}
	pod, err := s.runningPod(ctx, &host)
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status == http.StatusConflict {
			result.Host = preflightFact(apiv1.PreflightNotReady, "The selected host %q has no running, ready agent pod.", name)
		}
		return
	}
	if err := s.admitThreadHost(ctx, c, &host, pod, coordinator); err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.status == http.StatusServiceUnavailable {
			return
		}
		result.Host = preflightFact(apiv1.PreflightNotReady, "The selected host or caller fails the operator's host policy.")
		return
	}
	if !coordinator && s.threadProfileFence(ctx, c, &host, pod) != nil {
		result.Host = preflightFact(apiv1.PreflightNotReady, "The caller cannot start a thread on the selected host's profile.")
		return
	}
	result.HostUID = string(host.UID)
	switch {
	case s.Exec == nil:
		result.Host = preflightFact(apiv1.PreflightNotReady, "The operator's thread Exec gate requires pod exec support.")
	case host.Annotations[TaskBudgetUIDAnnotation] != "":
		// checkSessionTaskBudget can update the ledger for a bound host.
		result.Host = preflightFact(apiv1.PreflightUnknown, "The thread task budget gate (checkSessionTaskBudget) can update the ledger and was skipped.")
	default:
		result.Host = preflightFact(apiv1.PreflightReady, "The selected Codex host %q passes the operator's host checks.", name)
	}
	profile := firstOf(pod.Labels[v1alpha1.LabelProfile], host.Spec.Profile)
	switch {
	case profile == "":
		// Retained hosts with no resolved pod label cannot use today's default.
	case q.Get("profile") != "" && q.Get("profile") != profile:
		result.Profile = preflightFact(apiv1.PreflightNotReady, "The selected host does not run on requested profile %q.", q.Get("profile"))
	default:
		result.Profile = preflightFact(apiv1.PreflightReady, "The thread would inherit the selected host's profile %q.", profile)
	}
	for _, container := range pod.Spec.Containers {
		if container.Name == controller.ContainerName {
			result.HostImage = container.Image
			break
		}
	}
}
