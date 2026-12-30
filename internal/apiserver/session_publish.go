package apiserver

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"unicode/utf8"

	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
	"github.com/thaynes43/dev-env/internal/sessionpublish"
)

type sessionPublisher interface {
	Allows(repo string) bool
	Publish(context.Context, string, string, string, apiv1.PublishRequest, func(context.Context) error, func(context.Context) error, func(context.Context) error) (apiv1.PublishResult, error)
}

func (s *Server) publishSession(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if c.kind != kindConfined || c.session == nil || r.PathValue("name") != c.session.Name {
		return 0, nil, confinedDenied()
	}
	if s.SessionPublisher == nil {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodePublishDisabled, "session publishing is disabled on this operator")
	}
	if err := s.AuthorizeConfinedPublish(ctx, c); err != nil {
		return 0, nil, err
	}
	snapshot, err := projectcatalog.ParseSnapshot([]byte(c.session.Annotations[v1alpha1.AnnotationProjectSnapshot]))
	if err != nil || snapshot.Selected().Name != c.session.Spec.Repo || c.session.Spec.Workspace != nil ||
		!s.SessionPublisher.Allows(snapshot.Selected().GitHub) {
		return 0, nil, forbidden("the session repository is outside the publish list")
	}
	var req apiv1.PublishRequest
	if err := readPublishRequest(w, r, &req); err != nil {
		return 0, nil, err
	}
	var fence publishFence
	admitted := false
	admit := func(ctx context.Context) error {
		var err error
		fence, err = s.takePublishFence(ctx, c)
		if err != nil {
			return err
		}
		admitted = true
		return s.chargePublish(ctx, c, fence)
	}
	beforeGitHub := func(ctx context.Context) error { return s.recordPublishAttempt(ctx, c.session) }
	result, err := s.SessionPublisher.Publish(ctx, snapshot.Selected().GitHub, c.session.Name, string(c.session.UID), req,
		beforeGitHub, admit, func(ctx context.Context) error { return s.authorizePublishWrite(ctx, c, fence) })
	if admitted && !errors.Is(err, sessionpublish.ErrUnknown) {
		s.releasePublishFence(ctx, c, fence)
	}
	if err != nil {
		return 0, nil, sessionPublishError(err)
	}
	return http.StatusOK, result, nil
}

func (s *Server) readPublishedPull(ctx context.Context, _ http.ResponseWriter, r *http.Request, c *caller) (int, any, error) {
	if c.kind != kindConfined || c.session == nil || r.PathValue("name") != c.session.Name {
		return 0, nil, confinedDenied()
	}
	reader, ok := s.SessionPublisher.(interface {
		Status(context.Context, string, string, string) (apiv1.PublishedPull, error)
	})
	if !ok {
		return 0, nil, newError(http.StatusServiceUnavailable, apiv1.CodePublishDisabled, "session publishing is disabled on this operator")
	}
	own, err := s.confinedSession(ctx, client.ObjectKeyFromObject(c.session), c, true)
	if err != nil || !confinedOwn(c, own) {
		return 0, nil, confinedDenied()
	}
	snapshot, err := projectcatalog.ParseSnapshot([]byte(own.Annotations[v1alpha1.AnnotationProjectSnapshot]))
	if err != nil || snapshot.Selected().Name != own.Spec.Repo || own.Spec.Workspace != nil ||
		!s.SessionPublisher.Allows(snapshot.Selected().GitHub) {
		return 0, nil, forbidden("the session repository is outside the publish list")
	}
	result, err := reader.Status(ctx, snapshot.Selected().GitHub, own.Name, string(own.UID))
	if errors.Is(err, sessionpublish.ErrPullNotFound) {
		return 0, nil, newError(http.StatusNotFound, apiv1.CodeNotFound, "%s", err)
	}
	if err != nil {
		return 0, nil, sessionPublishError(err)
	}
	return http.StatusOK, result, nil
}

func readPublishRequest(w http.ResponseWriter, r *http.Request, req *apiv1.PublishRequest) error {
	if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || media != "application/json" {
		return newError(http.StatusUnsupportedMediaType, apiv1.CodeUnsupportedMediaType, "the publish body must be application/json")
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, apiv1.MaxPublishRequest))
	if err != nil {
		var size *http.MaxBytesError
		if errors.As(err, &size) {
			return newError(http.StatusRequestEntityTooLarge, apiv1.CodeTooLarge, "the publish body exceeds its size limit")
		}
		return badRequest("could not read the publish body")
	}
	strict, err := kjson.UnmarshalStrict(raw, req)
	if !utf8.Valid(raw) || err != nil || len(strict) != 0 {
		return badRequest("the publish body is not a valid request")
	}
	return nil
}

func sessionPublishError(err error) *apiError {
	var response *apiError
	switch {
	case errors.As(err, &response):
		copy := *response
		response = &copy
	case errors.Is(err, sessionpublish.ErrInput):
		response = invalid(fieldError("", "%s", err))
	case errors.Is(err, sessionpublish.ErrRepo):
		response = forbidden("%s", err)
	case errors.Is(err, sessionpublish.ErrConflict):
		response = newError(http.StatusConflict, apiv1.CodeConflict, "%s", err)
	case errors.Is(err, sessionpublish.ErrUnknown):
		response = newError(http.StatusBadGateway, apiv1.CodePublishUnknown, "the publish outcome is unknown. Retry only the identical intent")
	default:
		response = newError(http.StatusBadGateway, apiv1.CodePublishRefused, "%s", err)
	}
	var updated *sessionpublish.RefUpdated
	if errors.As(err, &updated) {
		response.body.Message += ". The branch was written at " + updated.Head
	}
	return response
}
