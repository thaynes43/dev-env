package apiserver

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/modelgate"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
	"github.com/thaynes43/dev-env/internal/templates"
)

const (
	duetProfile                = "duet"
	duetWorkerMinimumRemaining = 10 * time.Minute
)

func confinedDenied() error {
	return forbidden("confined session access is limited to its own session and direct children")
}

// Use the registered ServeMux pattern and method. A new path or method has
// no permission until it is added here. Handlers check the target's live UID.
func confinedCallerAllowed(c *caller, r *http.Request) error {
	if c.kind != kindConfined {
		return nil
	}
	switch r.Method {
	case http.MethodGet:
		switch r.Pattern {
		case apiv1.SessionPublishPattern:
			if r.PathValue("name") == c.session.Name {
				return nil
			}
		case apiv1.SessionsPath, apiv1.SessionsPath + "/{name}", apiv1.SessionsPath + "/{name}/log",
			apiv1.InboxPath, apiv1.InboxPath + "/{message}", apiv1.InboxPath + "/{message}/ack",
			apiv1.ParentNotesPath, apiv1.ParentNotesPath + "/{message}", apiv1.ParentNotesPath + "/{message}/wait", apiv1.ParentNotesWaitAnyPath:
			return nil
		}
	case http.MethodPost:
		switch r.Pattern {
		case apiv1.SessionsPath:
			if isConfinedCoordinator(c.session) {
				return nil
			}
		case apiv1.SessionsPath + "/{name}/heartbeat", apiv1.SessionsPath + "/{name}/outcome", apiv1.SessionPublishPattern:
			if r.PathValue("name") == c.session.Name {
				return nil
			}
		case apiv1.SessionsPath + "/{name}/messages", apiv1.SessionsPath + "/{name}/suspend", apiv1.SessionsPath + "/{name}/resume",
			apiv1.InboxPath, apiv1.InboxPath + "/{message}/ack", apiv1.ParentNotesPath, apiv1.ParentNotesPath + "/{message}/answer":
			return nil
		}
	}
	return confinedDenied()
}

func isConfinedCoordinator(sess *v1alpha1.AgentSession) bool {
	return sess.IsConfinedCoordinator()
}

func wantsConfinedPodStopped(sess *v1alpha1.AgentSession) bool {
	return sess.Spec.OperatingMode == v1alpha1.OperatingModeSuspended || !sess.DeletionTimestamp.IsZero()
}

func confinedChild(parent, child *v1alpha1.AgentSession) bool {
	return parent.OwnsConfinedWorker(child)
}

// A catalog alias can be reassigned after the coordinator creates its
// snapshot. Match the resolved repository as well as the session's name.
func sameConfinedRepository(parent, worker *v1alpha1.AgentSession) bool {
	if parent.Spec.Repo != worker.Spec.Repo {
		return false
	}
	a := parent.Annotations[v1alpha1.AnnotationProjectSnapshot]
	b := worker.Annotations[v1alpha1.AnnotationProjectSnapshot]
	if a == "" || b == "" {
		return a == b
	}
	left, leftErr := projectcatalog.ParseSnapshot([]byte(a))
	right, rightErr := projectcatalog.ParseSnapshot([]byte(b))
	return leftErr == nil && rightErr == nil &&
		left.Selected().Name == parent.Spec.Repo && right.Selected().Name == worker.Spec.Repo &&
		strings.EqualFold(left.Selected().GitHub, right.Selected().GitHub)
}

func confinedOwn(c *caller, sess *v1alpha1.AgentSession) bool {
	return sess.Spec.Confined && sess.Name == c.session.Name && sess.UID == c.session.UID
}

func (s *Server) confinedSession(ctx context.Context, key types.NamespacedName, c *caller, allowSelf bool) (*v1alpha1.AgentSession, error) {
	var sess v1alpha1.AgentSession
	if s.Live == nil || s.Live.Get(ctx, key, &sess) != nil {
		return nil, confinedDenied()
	}
	own := allowSelf && confinedOwn(c, &sess)
	if !own && !confinedChild(c.session, &sess) {
		return nil, confinedDenied()
	}
	return &sess, nil
}

func (s *Server) readConfinedCoordinator(ctx context.Context, key types.NamespacedName, uid types.UID) (*v1alpha1.AgentSession, error) {
	var root v1alpha1.AgentSession
	if s.Live == nil || s.Live.Get(ctx, key, &root) != nil || uid == "" || root.UID != uid ||
		!root.IsConfinedCoordinator() || root.Spec.Profile != duetProfile || !root.DeletionTimestamp.IsZero() ||
		root.Spec.OperatingMode == v1alpha1.OperatingModeSuspended || root.Status.ArchivedAt != nil {
		return nil, confinedDenied()
	}
	return &root, nil
}

func (s *Server) requireDuetPolicy(ctx context.Context) (*v1alpha1.CallerPolicy, error) {
	p, err := s.readCallerPolicy(ctx, duetAccount)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, forbidden("Claude Duet CallerPolicy is unavailable")
	}
	return p, nil
}

func (s *Server) confinedWorkerAdmission(ctx context.Context, parent *v1alpha1.AgentSession) (*v1alpha1.AgentSession, *v1alpha1.CallerPolicy, error) {
	root, err := s.readConfinedCoordinator(ctx, types.NamespacedName{Namespace: parent.Namespace, Name: parent.Name}, parent.UID)
	if err != nil {
		return nil, nil, err
	}
	p, err := s.requireDuetPolicy(ctx)
	return root, p, err
}

// AuthorizeConfinedPublish is the gate for code publishing. Check it at the
// write boundary using the caller resolved by the operator's authentication.
func (s *Server) AuthorizeConfinedPublish(ctx context.Context, c *caller) error {
	_, err := s.confinedExecutionPolicy(ctx, c)
	return err
}

func (s *Server) confinedExecutionPolicy(ctx context.Context, c *caller) (*v1alpha1.CallerPolicy, error) {
	if c == nil || c.kind != kindConfined || c.session == nil {
		return nil, confinedDenied()
	}
	own, err := s.confinedSession(ctx, types.NamespacedName{Namespace: c.session.Namespace, Name: c.session.Name}, c, true)
	if err != nil || !confinedOwn(c, own) || own.Spec.OperatingMode == v1alpha1.OperatingModeSuspended ||
		!own.DeletionTimestamp.IsZero() || own.Spec.Profile != duetProfile || own.Status.ArchivedAt != nil || !s.now().Before(own.ConfinedDeadline()) {
		return nil, confinedDenied()
	}
	if !own.IsConfinedCoordinator() {
		root, err := s.readConfinedCoordinator(ctx, types.NamespacedName{Namespace: own.Namespace, Name: own.Spec.Parent}, types.UID(own.Annotations[callerParentUID]))
		if err != nil || !root.OwnsConfinedWorker(own) || root.Annotations[v1alpha1.AnnotationDuetRun] != own.Annotations[v1alpha1.AnnotationDuetRun] ||
			!s.now().Before(root.ConfinedDeadline()) {
			return nil, confinedDenied()
		}
	}
	return s.requireDuetPolicy(ctx)
}

func (s *Server) checkConfinedResume(ctx context.Context, sess *v1alpha1.AgentSession) error {
	if err := s.checkConfinedProfile(ctx, sess.Spec.Agent, sess.Spec.Model); err != nil {
		return err
	}
	if !s.now().Before(sess.ConfinedDeadline()) {
		return forbidden("the Claude Duet session has reached its deadline")
	}
	if sess.IsConfinedCoordinator() {
		if sess.Spec.Limits.MaxWorkers == nil {
			return confinedDenied()
		}
	} else {
		root, err := s.readConfinedCoordinator(ctx, types.NamespacedName{Namespace: sess.Namespace, Name: sess.Spec.Parent}, types.UID(sess.Annotations[callerParentUID]))
		if err != nil || !root.OwnsConfinedWorker(sess) || !sameConfinedRepository(root, sess) || !s.now().Before(root.ConfinedDeadline()) {
			return confinedDenied()
		}
		if sess.Spec.OperatingMode != v1alpha1.OperatingModeSuspended &&
			sess.Annotations[v1alpha1.AnnotationDuetRun] != root.Annotations[v1alpha1.AnnotationDuetRun] {
			return confinedDenied()
		}
	}
	if _, err := s.requireDuetPolicy(ctx); err != nil {
		return err
	}
	sh, ok := s.Shelf.(interface {
		CheckConfinedRescueMount(context.Context) error
	})
	if !ok {
		return confinedRescueUnavailable()
	}
	if err := sh.CheckConfinedRescueMount(ctx); err != nil {
		s.Log.Error(err, "check Claude Duet rescue mount", "session", sess.Name)
		return confinedRescueUnavailable()
	}
	return nil
}

// The replacement model gate must affirm readiness before a start can
// charge. The production model gate handles Claude only.
func (s *Server) checkConfinedModel(ctx context.Context, agent v1alpha1.AgentKind, model string) error {
	_, priced := modelgate.ModelPrice(model)
	if agent == v1alpha1.AgentClaude && priced && s.ModelGate.enabled() {
		return nil
	}
	if s.ConfinedModelReady != nil && s.ConfinedModelReady(ctx, agent) {
		return nil
	}
	return forbidden("Claude Duet cannot start %s: the model gate is not ready", agent)
}

func (s *Server) checkConfinedProfile(ctx context.Context, agent v1alpha1.AgentKind, model string) error {
	if s.Templates != nil {
		if t, err := s.Templates(ctx); err == nil && t != nil {
			if _, p, err := t.Profile(duetProfile); err == nil && p.KubernetesAccess == templates.KubernetesAccessNone && p.ServiceAccount == "" {
				if err := controller.CheckConfinedCredentials(p); err != nil {
					return forbidden("%v", err)
				}
				return s.checkConfinedModel(ctx, agent, model)
			}
		}
	}
	return forbidden("confined sessions require the duet profile with no Kubernetes access")
}

func (s *Server) prepareConfinedChild(ctx context.Context, c *caller, req *apiv1.CreateSessionRequest) error {
	if req.Mode != "task" || req.FreshHost || req.Restore != "" || req.Resources != nil || req.CoordinatorInstructions ||
		req.CoordinatorInstructionPublisher || req.CanaryID != "" {
		return confinedDenied()
	}
	root, p, err := s.confinedWorkerAdmission(ctx, c.session)
	if err != nil {
		return err
	}
	project := ""
	if raw := root.Annotations[v1alpha1.AnnotationProjectSnapshot]; raw != "" {
		snapshot, err := projectcatalog.ParseSnapshot([]byte(raw))
		if err != nil || snapshot.Selected().Name != root.Spec.Repo {
			return confinedDenied()
		}
		project = snapshot.Project()
	}
	if req.Project != "" && req.Project != project {
		return invalid(fieldError("repo", "a Claude Duet worker uses its coordinator's repository"))
	}
	req.Project = project
	if req.Repo == "" {
		req.Repo = root.Spec.Repo
	}
	req.Profile = duetProfile
	if req.Model == "" && req.Agent == string(c.session.Spec.Agent) {
		req.Model = c.session.Spec.Model
	}
	agent, effort, ok := policyModelPreset(duetAccount, req.Model)
	if !ok || !slices.Contains(p.Spec.Models, req.Model) || req.Agent != agent {
		return invalid(fieldError("model", "the worker must use an agent and model allowed by the Claude Duet CallerPolicy"))
	}
	req.Effort = effort
	limit, _ := time.ParseDuration(p.Spec.MaxTimeout)
	if req.Limits == nil {
		req.Limits = &apiv1.Limits{}
	} else {
		limits := *req.Limits
		req.Limits = &limits
	}
	if req.Limits.Timeout == "" {
		req.Limits.Timeout = p.Spec.MaxTimeout
	}
	if timeout, err := time.ParseDuration(req.Limits.Timeout); err != nil || timeout <= 0 || timeout > limit {
		return invalid(fieldError("limits.timeout", "the worker timeout must be positive and at most %s", p.Spec.MaxTimeout))
	}
	return s.checkConfinedProfile(ctx, v1alpha1.AgentKind(req.Agent), req.Model)
}

func (s *Server) reserveConfinedRescueDirectory(ctx context.Context, name string) error {
	shelf, ok := s.Shelf.(interface {
		ReserveRescueDirectory(context.Context, string) (bool, error)
	})
	if !ok {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet requires a shelf that can reserve rescue directories")
	}
	created, err := shelf.ReserveRescueDirectory(ctx, name)
	if err != nil {
		s.Log.Error(err, "reserve Claude Duet rescue directory", "session", name)
		return confinedRescueUnavailable()
	}
	if !created {
		return newError(http.StatusConflict, apiv1.CodeConflict, "Claude Duet rescue directory already exists")
	}
	return nil
}

func confinedRescueUnavailable() *apiError {
	return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable,
		"Claude Duet needs a writable %s claim mounted in the shelf", protocol.ConfinedRescueClaim)
}
