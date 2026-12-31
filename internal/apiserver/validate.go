package apiserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	metavalidation "k8s.io/apimachinery/pkg/api/validation"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/projectcanary"
	"github.com/thaynes43/dev-env/internal/sessiontitle"
	"github.com/thaynes43/dev-env/internal/templates"
)

// Body limits. A create carries a prompt of at most 64 KiB
// (protocol.MaxPromptBytes) in JSON, where escaping can double it; a heartbeat is
// a few KiB.
const (
	maxCreateBody    = 256 << 10
	maxHeartbeatBody = 1 << 20
)

// decodeJSON reads a JSON body of at most limit bytes into v. strict refuses
// unknown fields: a create's request is the API's to define. A heartbeat is
// decoded leniently, because a newer agentd may report more than this operator
// reads (D-40).
func decodeJSON(w http.ResponseWriter, r *http.Request, limit int64, v any, strict bool) error {
	ct := r.Header.Get("Content-Type")
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
		return newError(http.StatusUnsupportedMediaType, apiv1.CodeUnsupportedMediaType, "the body must be application/json, not %q", ct)
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(v); err != nil {
		return bodyError(err, limit)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err != nil {
			return bodyError(err, limit)
		}
		return badRequest("the body holds more than one JSON value")
	}
	return nil
}

func bodyError(err error, limit int64) error {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		return newError(http.StatusRequestEntityTooLarge, apiv1.CodeTooLarge, "the body is over %d bytes", limit)
	}
	if errors.Is(err, io.EOF) {
		return badRequest("the body is empty")
	}
	// encoding/json's messages name the field and the type, never the value.
	return badRequest("the body is not a valid request: %v", err)
}

// newSession builds the AgentSession a create asks for, or refuses it. It checks
// the launch contract: what the built plans serve, full Claude model IDs,
// effort levels per model, the caller's rights and the profile. The schema's
// own rules (D-39) are left to the API server, which refuses a bad object at create with the schema's
// messages, and agentd's rules are checked by agentd's own code (D-40). So the
// API restates neither.
func (s *Server) newSession(ctx context.Context, req apiv1.CreateSessionRequest, c *caller) (*v1alpha1.AgentSession, error) {
	if c.kind == kindPolicy {
		var err error
		req, err = s.preparePolicySession(ctx, req, c)
		if err != nil {
			return nil, err
		}
	} else if req.Limits != nil && req.Limits.MaxWorkers != nil {
		if c.kind != kindHuman && c.kind != kindClient {
			return nil, forbidden("limits.maxWorkers is set only by a CallerPolicy, human or trusted client caller")
		}
		if *req.Limits.MaxWorkers < 1 || *req.Limits.MaxWorkers > 4 {
			return nil, invalid(fieldError("limits.maxWorkers", "the worker cap must be from 1 to 4"))
		}
		// The coordinator CLI sends no effort key. Apply the same known
		// presets without changing trusted callers' explicit settings or
		// any existing create that does not ask for a worker cap.
		if req.Agent == "claude" && req.Model == "claude-opus-5-6" && req.Effort == "" {
			// The new Opus selection uses the same effort for trusted callers.
			// Its admission to CallerPolicy is a separate decision.
			req.Effort = "xhigh"
		} else if agent, effort, ok := callerModelPreset(req.Model); ok && req.Agent == agent && req.Effort == "" {
			req.Effort = effort
		}
	}
	if req.FreshHost {
		if c.kind != kindHuman && c.kind != kindClient {
			return nil, forbidden("freshHost requires Tom or a trusted client; sessions cannot request it")
		}
		if req.Agent != "codex" || req.Mode != "remote" || req.Restore != "" {
			return nil, invalid(fieldError("freshHost", "freshHost requires a new Codex remote host without restore"))
		}
		if s.CodexHosts == nil {
			return nil, newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "freshHost requires enabled Codex host selection")
		}
	}
	if req.CanaryID != "" {
		return nil, invalid(fieldError("canaryID", "canaries use the fixed ID-only create route"))
	}
	if req.Name != "" || req.Lane != "" {
		return nil, forbidden("name and lane are for summoning callers, by their CallerPolicy (DESIGN-001 3.7), which arrive in plan 10")
	}

	var hostProfile *codexworkbench.Resolution
	if req.Agent == string(v1alpha1.AgentCodex) && req.Mode == string(v1alpha1.ModeRemote) {
		// Story110 T30 stays first, even if the requested profile is unreadable.
		if s.isWorkbenchSession(c) && req.Profile != "" {
			return nil, forbidden("a codex host started by a workbench session runs on the default profile; omit the profile")
		}
		candidate := &v1alpha1.AgentSession{ObjectMeta: metav1.ObjectMeta{Namespace: s.Policy.SessionNamespace}, Spec: v1alpha1.AgentSessionSpec{Agent: v1alpha1.AgentCodex, Mode: v1alpha1.ModeRemote, Profile: req.Profile}}
		hostProfile = s.codexHostProfile(ctx, candidate.Spec.Profile)
		if err := s.admitCodexHost(ctx, candidate, hostProfile, true); err != nil {
			return nil, err
		}
	}

	if c.kind == kindCoordinator {
		if req.Resources != nil || req.Profile != "dev" || (req.Size != "S" && req.Size != "M") || req.Mode != "task" || req.Restore != "" || req.Base != "" || req.Project == "" || (req.Agent != "claude" && req.Agent != "codex" && req.Agent != "cursor") {
			return nil, coordinatorDenied()
		}
		if s.Templates == nil {
			return nil, coordinatorDenied()
		}
		t, err := s.Templates(ctx)
		if err != nil {
			return nil, coordinatorDenied()
		}
		if _, _, err := t.Profile("dev"); err != nil {
			return nil, coordinatorDenied()
		}
	}
	var snapshot []byte
	if req.Project != "" {
		if s.Projects == nil {
			return nil, invalid(fieldError("project", "accepted project catalog is not configured"))
		}
		// Catalog authority supplies source identity and rules independently of
		// storage. New project tasks keep private repositories and worktrees;
		// an enabled shared template is never an implicit session opt-in.
		raw, selected, err := s.Projects.snapshot(ctx, s.Live, req.Project, req.Repo)
		if err != nil {
			return nil, invalid(fieldError("project", "accepted project/repository is unavailable or invalid"))
		}
		if req.Base != "" && req.Base != selected.DefaultBranch {
			return nil, forbidden("project tasks use the accepted repository default")
		}
		req.Repo, req.Base, snapshot = selected.Name, selected.DefaultBranch, raw
	}
	var fields []apiv1.FieldError
	add := func(field, format string, args ...any) { fields = append(fields, fieldError(field, format, args...)) }
	var cursorRefusal error

	// What the built plans serve: Claude task sessions (plan 01) and local
	// sessions (plan 02, D-58). Each later plan lifts its own line.
	switch v1alpha1.AgentKind(req.Agent) {
	case v1alpha1.AgentClaude:
		if req.Model != "" {
			if err := claudeLaunchModelError(req.Model); err != nil {
				add("model", "%v", err)
			}
		}
	case v1alpha1.AgentCodex:
		switch {
		case req.Mode == "remote":
			if c.kind != kindHuman && c.kind != kindClient && !s.isWorkbenchSession(c) {
				return nil, forbidden("a codex remote session runs on the keeper's login and is started by Tom or his workbench, not by a session")
			}

			// Story110 T17: Codex remote runs the phone-pairing daemon on the
			// session's HOME and the keeper's access-only login. It starts no
			// task, so it needs neither the managed-task feature nor a project
			// snapshot; a project is still a task-only route.
			// It runs on the keeper's Codex login, so only Tom and his trusted
			// clients (the workbench, the v1 pod) start one, never an agent's
			// session token. The coordinator class is refused above. A session
			// whose pod runs as the workbench ServiceAccount is the workbench, but the
			// host it starts runs on the default profile (the profile rule below).

			if req.Project != "" {
				add("project", "a codex remote session is not a project task")
			}
			if err := protocol.ValidateCodexModel(req.Model); err != nil {
				add("model", "%v", err)
			}
		case !s.ManagedCodexTasks || req.Mode != "task" || len(snapshot) == 0:
			add("agent", "managed codex tasks require the enabled feature and an accepted project snapshot")
		default:
			if err := protocol.ValidateCodexModel(req.Model); err != nil {
				add("model", "%v", err)
			}
		}
	case v1alpha1.AgentCursor:
		// DESIGN-058: a headless Cursor task in a private project worktree.
		// The model is checked for shape only; the CLI refuses an unknown id.
		if req.Mode != "task" {
			add("mode", "%s", protocol.CursorModeRefusal)
		}
		if len(snapshot) == 0 {
			add("project", "a cursor task needs an accepted project snapshot: --project <name>")
		}
		if err := protocol.ValidateCursorModel(req.Model); err != nil {
			add("model", "%v", err)
		}
		if req.Effort != "" {
			add("effort", "%s", protocol.CursorEffortRefusal)
		}
		if l := req.Limits; l != nil && l.MaxTurns != 0 {
			add("limits.maxTurns", "the Cursor CLI has no max-turns flag; use limits.timeout")
		}
		if s.callerHasTaskBudget(c) {
			add("agent", "a budget-bound caller cannot dispatch a cursor task: budgeted dispatch binds retained common inputs, which Cursor does not take")
		}
		// Checked after the field errors: a malformed request is invalid,
		// and only a well-formed one learns that cursor is not enabled.
		cursorRefusal = s.cursorEnabled(ctx)
	case v1alpha1.AgentOpencode:
		add("agent", "opencode sessions arrive in plan 09; plan 01 runs claude")
	case "":
		add("agent", "required: claude")
	default:
		add("agent", "%q is not claude, codex, cursor or opencode", req.Agent)
	}
	switch v1alpha1.SessionMode(req.Mode) {
	case v1alpha1.ModeTask, v1alpha1.ModeLocal:
		// Local sessions run the TUI from plan 02 (D-58).
	case v1alpha1.ModeRemote:
		// Story110 T03: Claude remote runs on the pod's own login. Story110
		// T17: Codex remote runs the pairing daemon on the keeper's login.
		if k := v1alpha1.AgentKind(req.Agent); k != v1alpha1.AgentClaude && k != v1alpha1.AgentCodex {
			add("mode", "remote sessions run claude or codex only")
		}
	case "":
		add("mode", "required: task, local or remote")
	default:
		add("mode", "%q is not task, local or remote", req.Mode)
	}
	if len(req.Tools) > 0 {
		add("tools", "tool pools arrive in plan 08")
	}
	if req.Model == "" {
		add("model", "required: a full model id such as claude-opus-5-5")
	}
	if req.Effort != "" && v1alpha1.AgentKind(req.Agent) == v1alpha1.AgentClaude && req.Model != "" && !apiv1.ClaudeEffortAccepted(req.Model, req.Effort) {
		if levels := apiv1.ClaudeEffortLevels(req.Model); levels == nil {
			add("effort", "model %s has no effort control; leave effort empty", req.Model)
		} else {
			add("effort", "model %s takes %s (or ultracode where it takes xhigh), not %q", req.Model, strings.Join(levels, ", "), req.Effort)
		}
	}
	if req.Agent == "codex" && req.Effort != "" {
		if err := protocol.ValidateCodexEffort(req.Model, req.Effort); err != nil {
			add("effort", "%v", err)
		}
	}
	if len(req.Prompt) > protocol.MaxPromptBytes {
		add("prompt", "%d bytes, more than %d: a session's environment carries it (D-40)", len(req.Prompt), protocol.MaxPromptBytes)
	}
	if req.Restore != "" {
		if _, _, err := protocol.ParseRescueID(req.Restore); err != nil {
			add("restore", "%v", err)
		}
	}
	if protocol.IsRescueSnapshot(req.Base) {
		add("base", "%q is a rescued snapshot of uncommitted work, which can hold secrets, and the session's branch may be pushed: a session never branches from one (D-67)", req.Base)
	}
	if req.IdempotencyKey != "" {
		for _, msg := range validation.IsValidLabelValue(req.IdempotencyKey) {
			add("idempotencyKey", "%s", msg)
		}
	}

	spec := v1alpha1.AgentSessionSpec{
		Repo:    req.Repo,
		Base:    req.Base,
		Agent:   v1alpha1.AgentKind(req.Agent),
		Mode:    v1alpha1.SessionMode(req.Mode),
		Model:   req.Model,
		Effort:  req.Effort,
		Prompt:  req.Prompt,
		Size:    v1alpha1.SizeClass(req.Size),
		Profile: req.Profile,
		Parent:  c.parent,
		Restore: req.Restore,
	}
	// Empty is absent and is not stored. A bad value is refused unchanged:
	// the API does not trim or rewrite it.
	if req.Title != "" {
		if reason := sessiontitle.Validate(req.Title); reason != "" {
			fields = append(fields, apiv1.FieldError{Field: "title", Reason: reason, Message: sessiontitle.Explain(reason)})
		} else {
			spec.Title = req.Title
		}
	}
	if l := req.Limits; l != nil {
		if req.Agent == "codex" && l.MaxTurns != 0 {
			add("limits.maxTurns", "native Codex exec has no exact max-turns contract; use limits.timeout")
		}
		spec.Limits = &v1alpha1.SessionLimits{MaxTurns: l.MaxTurns, MaxWorkers: l.MaxWorkers}
		if l.Timeout != "" {
			d, err := time.ParseDuration(l.Timeout)
			if err != nil {
				add("limits.timeout", "%q is not a Go duration such as 40m", l.Timeout)
			} else {
				spec.Limits.Timeout = &metav1.Duration{Duration: d}
			}
		}
	}
	if l := req.Lifecycle; l != nil {
		spec.Lifecycle = &v1alpha1.Lifecycle{}
		for field, v := range map[string]struct {
			text string
			dst  **metav1.Duration
		}{
			"lifecycle.idleSuspendAfter": {l.IdleSuspendAfter, &spec.Lifecycle.IdleSuspendAfter},
			"lifecycle.archiveAfter":     {l.ArchiveAfter, &spec.Lifecycle.ArchiveAfter},
		} {
			if v.text == "" {
				continue
			}
			d, err := time.ParseDuration(v.text)
			if err != nil || d <= 0 {
				add(field, "%q is not a positive Go duration such as 72h", v.text)
				continue
			}
			*v.dst = &metav1.Duration{Duration: d}
		}
	}

	// A session's child runs on its parent's profile: a session cannot widen
	// what it may read or reach by starting another (D-46).
	// The exception is a Codex host a workbench session starts (Story110 T30):
	// it runs on the default profile, never the workbench's, so the phone-driven
	// Codex agent gets no pods/exec and cannot start more hosts.
	// A named coordinator identity (DESIGN-042 6.4, S4) is never inherited: a
	// child of a session on such a profile runs on the default profile, which
	// cannot name one. Only the workbench among sessions launches one, by naming
	// its profile.
	// Any other child of a workbench session (OP502, 2026-11-09) runs on the
	// profile it names, workbench included, or on the default profile when it
	// names none, as a trusted client's create does. The workbench is the
	// superuser class, so its workers run guarded unless it asks otherwise.
	// The checks below still apply: the profile must be in the templates, and
	// a named coordinator identity keeps its own launch rule.
	switch {
	case s.isWorkbenchSession(c) && v1alpha1.AgentKind(req.Agent) == v1alpha1.AgentCodex && req.Mode == "remote":
		// T30 and the resolved default account were checked above.
	case c.kind == kindSession && c.profile != "" && s.profileIdentity(ctx, c.profile) != "":
		if spec.Profile != "" {
			return nil, forbidden("a child of a session on profile %s, which runs as a named coordinator identity, runs on the default profile; omit the profile", c.profile)
		}
	case s.isWorkbenchSession(c):
	case c.kind == kindSession && c.profile != "":
		switch spec.Profile {
		case "":
			spec.Profile = c.profile
		case c.profile:
		default:
			return nil, forbidden("a session's child runs on its parent's profile %s, not %s", c.profile, spec.Profile)
		}
	}
	if hostProfile == nil && spec.Profile != "" && s.Templates != nil {
		if t, err := s.Templates(ctx); err == nil {
			if _, _, err := t.Profile(spec.Profile); err != nil {
				add("profile", "%v", err)
			}
		}
	}
	if len(fields) > 0 {
		return nil, invalid(fields...)
	}
	if cursorRefusal != nil {
		return nil, cursorRefusal
	}
	identity := ""
	if hostProfile != nil {
		_, p := hostProfile.Profile()
		if s.Policy.NamedCoordinatorIdentities && templates.IsCoordinatorServiceAccount(p.ServiceAccount) {
			identity = p.ServiceAccount
		}
	} else {
		identity = s.profileIdentity(ctx, spec.Profile)
	}
	if identity != "" {
		if !s.mayLaunchNamedCoordinator(c) {
			return nil, forbidden("profile %s runs as a named coordinator identity; only Tom, a client or a top-level workbench session launches it (DESIGN-042 6.4)", spec.Profile)
		}
		if spec.Agent != v1alpha1.AgentClaude {
			return nil, forbidden("profile %s runs as a named coordinator identity, which serves the Claude lead; a %s session may not run on it (DESIGN-042 6.4)", spec.Profile, spec.Agent)
		}
	}
	if req.CoordinatorInstructionPublisher {
		if err := s.admitInstructionPublisher(ctx, req, c, &spec, snapshot); err != nil {
			return nil, err
		}
		spec.CoordinatorInstructionPublisher = true
	}
	if req.CoordinatorInstructions {
		if err := s.admitCoordinatorInstructionOptIn(req, c, &spec, snapshot); err != nil {
			return nil, err
		}
		spec.CoordinatorInstructions = true
	}

	if req.Resources != nil {
		if err := s.authorizeResourceChoices(c); err != nil {
			return nil, err
		}
		values, err := v1alpha1.ParseSessionResources((*v1alpha1.SessionResources)(req.Resources), false)
		if err != nil {
			return nil, invalid(fieldError("resources", "%v", err))
		}
		spec.Resources = values.Canonical()
		req.Resources = (*apiv1.ResourceChoices)(spec.Resources)
	}

	sess := &v1alpha1.AgentSession{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: s.Policy.SessionNamespace,
			Labels:    map[string]string{v1alpha1.LabelDepth: fmt.Sprint(c.depth)},
		},
		Spec: spec,
	}
	if len(snapshot) != 0 {
		sess.Annotations = map[string]string{v1alpha1.AnnotationProjectSnapshot: string(snapshot)}
	}
	if identity != "" {
		// The admission record the controller requires before it runs the pod
		// as the account (controller.buildPod), and the launcher the shared
		// launch rule reads back (NamedCoordinatorSessionEligible). Every create
		// path rechecks both and that no other session holds the account
		// (admitNamedCoordinator) under the create lock, after an idempotent
		// repeat has had its answer.
		sess.Labels[templates.CoordinatorIdentityLabel] = identity
		if sess.Annotations == nil {
			sess.Annotations = map[string]string{}
		}
		sess.Annotations[NamedCoordinatorLauncherAnnotation] = string(s.namedCoordinatorLauncher(c))
	}
	if req.IdempotencyKey != "" {
		sess.Labels[v1alpha1.LabelIdempotencyKey] = req.IdempotencyKey
		if sess.Annotations == nil {
			sess.Annotations = map[string]string{}
		}
		sess.Annotations[v1alpha1.AnnotationRequestHash] = requestHash(req)
	}
	if c.kind == kindPolicy && c.parent == duetAccount {
		if sess.Annotations == nil {
			sess.Annotations = map[string]string{}
		}
		sess.Annotations[duetPolicyUID] = string(c.policy.UID)
	}
	if errs := metavalidation.ValidateAnnotations(sess.Annotations, field.NewPath("metadata", "annotations")); len(errs) != 0 {
		return nil, invalid(fieldError("project", "snapshot exceeds the aggregate annotation bound"))
	}
	s.bindUsageCaptureParent(ctx, c, sess)
	s.bindCoordinatorInstructionParent(ctx, c, sess)
	if err := s.confirmCoordinatorInstructionParent(ctx, c, sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// New launches use the same full-ID rule as agent-run and the portal.
// The agentd start/resume validator must also accept existing sessions.
func claudeLaunchModelError(model string) error {
	switch apiv1.CheckClaudeModel(model) {
	case apiv1.ClaudeModelAlias:
		return fmt.Errorf("model %q is an alias, which the CLI resolves to whatever its own version knows; give the full model id, such as claude-opus-5-5", model)
	case apiv1.ClaudeModelLatest:
		return fmt.Errorf("model %q is an alias that moves with each release; give the full model id, such as claude-opus-5-5", model)
	case apiv1.ClaudeModelNotFull:
		return fmt.Errorf("model %q is not a full Claude model id, such as claude-opus-5-5", model)
	}
	return protocol.ValidateClaudeModel(model)
}

// cursorEnabled refuses a cursor session unless the templates name the Secret
// key that holds the Cursor API key (DESIGN-058). It is configuration, not a
// flag, and the refusal comes before any session or pod exists. The API reads
// only the reference, never the Secret.
func (s *Server) cursorEnabled(ctx context.Context) error {
	if s.Templates == nil {
		return newError(http.StatusUnprocessableEntity, apiv1.CodeProviderUnconfigured, "cursor sessions are not enabled: the operator has no templates")
	}
	t, err := s.Templates(ctx)
	if err != nil {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "the templates cannot be read, so cursor enablement is unconfirmed; retry")
	}
	if t.Cursor == nil || t.Cursor.APIKey.Name == "" || t.Cursor.APIKey.Key == "" {
		return newError(http.StatusUnprocessableEntity, apiv1.CodeProviderUnconfigured, "cursor sessions are not enabled: the templates name no cursor.apiKey Secret key")
	}
	return nil
}

// admitCoordinatorInstructionOptIn accepts only an ordinary private catalog
// task child. The parent UID is not copied here and is not read from the body.
func (s *Server) admitCoordinatorInstructionOptIn(req apiv1.CreateSessionRequest, c *caller, spec *v1alpha1.AgentSessionSpec, snapshot []byte) error {
	deny := func(msg string) error {
		return invalid(fieldError("coordinatorInstructions", "%s", msg))
	}
	if c == nil || c.kind != kindSession || c.session == nil || c.session.UID == "" || c.parent == "" || c.session.Name != c.parent || !c.session.DeletionTimestamp.IsZero() || spec == nil || spec.Parent != c.session.Name {
		return deny("coordinator instruction opt-in requires the live authenticated parent session")
	}
	if c.session.Spec.Workspace != nil || spec.Workspace != nil {
		return deny("coordinator instruction opt-in rejects a shared workspace")
	}
	if c.session.Spec.ProjectCanary != nil || spec.ProjectCanary != nil || c.session.Spec.PrivatePilot != nil || spec.PrivatePilot != nil || projectcanary.IsPilot(c.session) || projectcanary.IsPilot(&v1alpha1.AgentSession{Spec: *spec}) || req.CanaryID != "" {
		return deny("coordinator instruction opt-in rejects a canary or pilot")
	}
	if s.callerHasTaskBudget(c) {
		return deny("coordinator instruction opt-in rejects a budget-bound launch")
	}
	if req.Mode != string(v1alpha1.ModeTask) || spec.Mode != v1alpha1.ModeTask || (spec.Agent != v1alpha1.AgentClaude && spec.Agent != v1alpha1.AgentCodex) {
		return deny("coordinator instruction opt-in rejects an unsupported mode")
	}
	if req.Project == "" || len(snapshot) == 0 || spec.Repo == "" || spec.Base == "" || !s.PrivateProjectTasks {
		return deny("coordinator instruction opt-in requires an accepted project binding")
	}
	if spec.Profile != "dev" || req.Restore != "" || len(req.Tools) > 0 || req.Name != "" || req.Lane != "" || spec.Caller != "" || spec.Lane != "" || spec.LLM != nil {
		return deny("coordinator instruction opt-in rejects unsupported scope")
	}
	return nil
}

// admitInstructionPublisher delivers a control client to a newly created
// ordinary project parent. Existing Session messaging authorization is unchanged.
func (s *Server) admitInstructionPublisher(ctx context.Context, req apiv1.CreateSessionRequest, c *caller, spec *v1alpha1.AgentSessionSpec, snapshot []byte) error {
	deny := func() error {
		return invalid(fieldError("coordinatorInstructionPublisher", "requires a trusted ordinary client creating a fresh private dev project task parent"))
	}
	if c == nil || c.kind != kindClient || c.depth > 1 || c.parent == "" || spec == nil || spec.Parent != c.parent ||
		req.CoordinatorInstructions || req.Project == "" || len(snapshot) == 0 || !s.PrivateProjectTasks ||
		spec.Repo == "" || spec.Base == "" || spec.Profile != "dev" || spec.Mode != v1alpha1.ModeTask || req.Mode != string(v1alpha1.ModeTask) ||
		(spec.Agent != v1alpha1.AgentClaude && spec.Agent != v1alpha1.AgentCodex) ||
		spec.Workspace != nil || spec.ProjectCanary != nil || spec.PrivatePilot != nil || projectcanary.IsPilot(&v1alpha1.AgentSession{Spec: *spec}) ||
		req.CanaryID != "" || s.callerHasTaskBudget(c) || req.Restore != "" || len(req.Tools) != 0 || req.Name != "" || req.Lane != "" ||
		spec.Caller != "" || spec.Lane != "" || spec.LLM != nil || s.profileIdentity(ctx, spec.Profile) != "" {
		return deny()
	}
	return nil
}

// confirmCoordinatorInstructionParent checks the UID the existing server-side
// binder copied from the live parent. A forged, human, sibling, or stale UID
// does not match. The parent does not itself need this opt-in.
func (s *Server) confirmCoordinatorInstructionParent(ctx context.Context, c *caller, sess *v1alpha1.AgentSession) error {
	if sess == nil || !sess.Spec.CoordinatorInstructions {
		return nil
	}
	if c == nil || c.kind != kindSession || c.session == nil || c.session.UID == "" || s.Live == nil {
		return invalid(fieldError("coordinatorInstructions", "coordinator instruction opt-in requires the live authenticated parent session"))
	}
	ns := c.session.Namespace
	if ns == "" {
		ns = s.Policy.SessionNamespace
	}
	var parent v1alpha1.AgentSession
	if err := s.Live.Get(ctx, types.NamespacedName{Namespace: ns, Name: c.session.Name}, &parent); err != nil || parent.UID == "" || parent.UID != c.session.UID || parent.Name != sess.Spec.Parent || !parent.DeletionTimestamp.IsZero() || sess.Spec.CoordinatorInstructionParentUID != string(parent.UID) {
		return invalid(fieldError("coordinatorInstructions", "coordinator instruction opt-in requires the live authenticated parent session"))
	}
	return nil
}

// checkAgentd runs agentd's own check on the session, with its final name.
func checkAgentd(sess *v1alpha1.AgentSession) error {
	check := sess
	capture := sess.Spec.ProjectCanary != nil && sess.Spec.ProjectCanary.CaptureOutput
	if sess.UID == "" && (sess.Spec.Workspace != nil || sess.Spec.CommonRules != nil || capture || projectcanary.IsPilot(sess)) {
		// Kubernetes assigns the real UID only after Create. This copy checks
		// document syntax and size; its validation-only UID is never persisted
		// or transported. The controller builds the pod with the actual API UID.
		check = sess.DeepCopy()
		check.UID = "00000000-0000-0000-0000-000000000000"
		if capture || sess.Spec.CommonRules != nil {
			// Reserve the full protocol UID bound in both document transports.
			// Capture still requires the API-assigned UID at actual Pod startup.
			check.UID = types.UID(strings.Repeat("x", 128))
		}
	}
	if err := controller.CheckAgentdSession(check); err != nil {
		return invalid(fieldError("", "%v", err))
	}
	return nil
}

// requestHash is the SHA-256 of the request as decoded: two requests that ask
// for the same session hash the same, whatever their JSON's spacing or order.
func requestHash(req apiv1.CreateSessionRequest) string {
	b, _ := json.Marshal(req)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
