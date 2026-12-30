package apiserver

import (
	"context"
	"net/http"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/templates"
)

func (s *Server) authorizeResourceChoices(c *caller) error {
	switch c.kind {
	case kindHuman, kindClient:
		return nil
	case kindSession:
		if !s.callerHasTaskBudget(c) && (c.session == nil || c.session.Spec.Workspace == nil) {
			return nil
		}
	case kindCoordinator:
		return coordinatorDenied()
	}
	return forbidden("resource choices are available only for ordinary private session creates")
}

func (s *Server) admitCreateResources(ctx context.Context, sess *v1alpha1.AgentSession) error {
	if sess.Spec.Resources == nil {
		return nil
	}
	// Reuse the pinned host admission snapshot when this is a Codex remote
	// create. Otherwise this is the admission's current template read.
	var t *templates.Templates
	if memo, ok := ctx.Value(codexHostAdmissionKey{}).(*codexHostAdmission); ok && memo.loaded {
		t = memo.templates
	} else {
		t, _ = s.codexHostTemplates(ctx)
	}
	if t == nil {
		return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "The resource ceilings cannot be read.")
	}
	if _, err := t.AdmitResourceChoices(sess); err != nil {
		return invalid(fieldError("resources", "%v", err))
	}
	return nil
}

func (s *Server) createRetry(ctx context.Context, key string, candidate *v1alpha1.AgentSession) (*v1alpha1.AgentSession, error) {
	if key == "" {
		return nil, nil
	}
	existing, err := s.byIdempotencyKey(ctx, candidate.Spec.Parent, key)
	if err != nil || existing == nil {
		return existing, err
	}
	if candidate.Spec.Parent == duetAccount && existing.Annotations[duetPolicyUID] != candidate.Annotations[duetPolicyUID] {
		return nil, newError(http.StatusConflict, apiv1.CodeConflict, "idempotency key is unavailable")
	}
	if existing.Annotations[v1alpha1.AnnotationRequestHash] != candidate.Annotations[v1alpha1.AnnotationRequestHash] {
		return nil, newError(http.StatusConflict, apiv1.CodeConflict,
			"idempotency key %q already created session %s with a different request", key, existing.Name)
	}
	return existing, nil
}

func createRetryResponse(w http.ResponseWriter, replay *v1alpha1.AgentSession, err error) (int, any, error) {
	if err != nil {
		return 0, nil, err
	}
	w.Header().Set("Location", apiv1.SessionPath(replay.Name))
	return http.StatusOK, view(replay, false), nil
}

func requestedResources(res templates.ResolvedResources) *apiv1.RequestedResources {
	return &apiv1.RequestedResources{
		Preset:        string(res.Preset),
		CPURequest:    res.Requirements.Requests.Cpu().String(),
		CPULimit:      res.Requirements.Limits.Cpu().String(),
		MemoryRequest: res.Requirements.Requests.Memory().String(),
		MemoryLimit:   res.Requirements.Limits.Memory().String(),
		TmpLimit:      res.Tmp.String(),
		HomeRequest:   res.Home.String(),
	}
}
