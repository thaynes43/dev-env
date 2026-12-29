package apiserver

import (
	"context"
	"net/http"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/templates"
)

const duetProfile = "duet"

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
		case apiv1.SessionsPath + "/{name}/heartbeat", apiv1.SessionsPath + "/{name}/outcome":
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
	return sess.Spec.Confined && sess.Spec.Parent == duetAccount
}

func confinedChild(parent, child *v1alpha1.AgentSession) bool {
	return isConfinedCoordinator(parent) && child.Spec.Confined && child.UID != "" && parent.UID != "" &&
		child.Spec.Parent == parent.Name && child.Annotations[callerParentUID] == string(parent.UID)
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

func (s *Server) confinedPolicy(ctx context.Context, parent *v1alpha1.AgentSession) (*v1alpha1.CallerPolicy, error) {
	var current v1alpha1.AgentSession
	if s.Live == nil || s.Live.Get(ctx, types.NamespacedName{Namespace: parent.Namespace, Name: parent.Name}, &current) != nil ||
		current.UID != parent.UID || !current.DeletionTimestamp.IsZero() || !isConfinedCoordinator(&current) ||
		current.Spec.Profile != duetProfile || current.Spec.OperatingMode == v1alpha1.OperatingModeSuspended {
		return nil, confinedDenied()
	}
	p, err := s.readCallerPolicy(ctx, duetAccount)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, forbidden("Claude Duet CallerPolicy is unavailable")
	}
	return p, nil
}

func (s *Server) checkConfinedProfile(ctx context.Context) error {
	if s.Templates != nil {
		if t, err := s.Templates(ctx); err == nil && t != nil {
			if _, p, err := t.Profile(duetProfile); err == nil && p.KubernetesAccess == templates.KubernetesAccessNone && p.ServiceAccount == "" {
				return nil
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
	p, err := s.confinedPolicy(ctx, c.session)
	if err != nil {
		return err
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
	return s.checkConfinedProfile(ctx)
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
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "could not reserve a Claude Duet rescue directory")
	}
	if !created {
		return newError(http.StatusConflict, apiv1.CodeConflict, "Claude Duet rescue directory already exists")
	}
	return nil
}
