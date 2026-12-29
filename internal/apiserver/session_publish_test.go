package apiserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/sessionpublish"
)

type publishProbe struct {
	repo  string
	write func(context.Context, string, string, string, apiv1.PublishRequest, func(context.Context) error) (apiv1.PublishResult, error)
}

func (p publishProbe) Allows(repo string) bool { return repo == p.repo }

func (p publishProbe) Publish(ctx context.Context, repo, session, uid string, req apiv1.PublishRequest, auth func(context.Context) error) (apiv1.PublishResult, error) {
	return p.write(ctx, repo, session, uid, req, auth)
}

func TestSessionPublishRoutePinsLiveIdentityAndRepository(t *testing.T) {
	f, root, token := confinedFixture(t)
	child := createConfinedWorker(t, f, token)
	childToken := bindDuetSessionPod(t, f, child.Name)
	path := apiv1.SessionPublishPath(root.Name)
	for _, caller := range []string{tokHuman, tokDuet, tokClient, childToken} {
		wantError(t, f.do(http.MethodPost, path, caller, struct{}{}), http.StatusForbidden, apiv1.CodeForbidden)
	}
	wantError(t, f.do(http.MethodPost, path, token, struct{}{}), http.StatusServiceUnavailable, apiv1.CodePublishDisabled)
	f.srv.SessionPublisher = publishProbe{repo: "example/not-selected"}
	wantError(t, f.do(http.MethodPost, path, token, struct{}{}), http.StatusForbidden, apiv1.CodeForbidden)

	probe := publishProbe{
		repo: "thaynes43/actual-source",
		write: func(ctx context.Context, repo, session, uid string, req apiv1.PublishRequest, auth func(context.Context) error) (apiv1.PublishResult, error) {
			if repo != "thaynes43/actual-source" || session != root.Name || uid != root.UID || req.Title != "Fixture" {
				t.Fatal("the route did not derive the target from the authenticated Session")
			}
			if err := auth(ctx); err != nil {
				t.Fatal(err)
			}
			return apiv1.PublishResult{URL: "https://github.com/thaynes43/actual-source/pull/1", Head: strings.Repeat("a", 40)}, nil
		},
	}
	f.srv.SessionPublisher = probe
	wantError(t, f.do(http.MethodPost, path, token, map[string]string{"repo": "example/injected"}), http.StatusBadRequest, apiv1.CodeBadRequest)
	wantError(t, f.do(http.MethodPost, path, token, apiv1.PublishRequest{Body: strings.Repeat("x", apiv1.MaxPublishRequest)}), http.StatusRequestEntityTooLarge, apiv1.CodeTooLarge)
	wantStatus(t, f.do(http.MethodPost, path, token, apiv1.PublishRequest{Title: "Fixture"}), http.StatusOK)

	session := f.session(root.Name)
	session.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	f.mustUpdate(session)
	wantError(t, f.do(http.MethodPost, path, token, apiv1.PublishRequest{Title: "Fixture"}), http.StatusForbidden, apiv1.CodeForbidden)
}

func TestSessionPublishReauthorizesAfterPolicyRemoval(t *testing.T) {
	f, root, token := confinedFixture(t)
	f.srv.SessionPublisher = publishProbe{
		repo: "thaynes43/actual-source",
		write: func(ctx context.Context, _, _, _ string, _ apiv1.PublishRequest, auth func(context.Context) error) (apiv1.PublishResult, error) {
			if err := f.c.Delete(ctx, duetPolicy()); err != nil {
				t.Fatal(err)
			}
			return apiv1.PublishResult{}, auth(ctx)
		},
	}
	wantError(t, f.do(http.MethodPost, apiv1.SessionPublishPath(root.Name), token, apiv1.PublishRequest{}), http.StatusForbidden, apiv1.CodeForbidden)
}

func TestSessionPublishSerializesReplicasAndKeepsAnUnknownFence(t *testing.T) {
	f, root, token := confinedFixture(t)
	other := workerReplica(f)
	path := apiv1.SessionPublishPath(root.Name)
	entered := make(chan struct{})
	release := make(chan struct{})
	f.srv.SessionPublisher = publishProbe{
		repo: "thaynes43/actual-source",
		write: func(ctx context.Context, _, _, _ string, _ apiv1.PublishRequest, auth func(context.Context) error) (apiv1.PublishResult, error) {
			close(entered)
			select {
			case <-ctx.Done():
				return apiv1.PublishResult{}, ctx.Err()
			case <-release:
			}
			if err := auth(ctx); err != nil {
				return apiv1.PublishResult{}, err
			}
			return apiv1.PublishResult{}, sessionpublish.ErrUnknown
		},
	}
	other.srv.SessionPublisher = publishProbe{repo: "thaynes43/actual-source"}
	pending := make(chan *httptest.ResponseRecorder, 1)
	go func() { pending <- f.do(http.MethodPost, path, token, apiv1.PublishRequest{}) }()
	select {
	case <-entered:
	case result := <-pending:
		t.Fatalf("first publish never entered: HTTP %d", result.Code)
	case <-t.Context().Done():
		t.Fatal("test context ended before the first publish")
	}
	wantError(t, other.do(http.MethodPost, path, token, apiv1.PublishRequest{}), http.StatusConflict, apiv1.CodeConflict)
	close(release)
	wantError(t, <-pending, http.StatusBadGateway, apiv1.CodePublishUnknown)
	wantError(t, other.do(http.MethodPost, path, token, apiv1.PublishRequest{}), http.StatusConflict, apiv1.CodeConflict)

	f.now = f.now.Add(sessionPublishFenceLifetime)
	other.srv.SessionPublisher = publishProbe{
		repo: "thaynes43/actual-source",
		write: func(ctx context.Context, _, _, _ string, _ apiv1.PublishRequest, auth func(context.Context) error) (apiv1.PublishResult, error) {
			return apiv1.PublishResult{}, auth(ctx)
		},
	}
	wantStatus(t, other.do(http.MethodPost, path, token, apiv1.PublishRequest{}), http.StatusOK)
	if fence := f.session(root.Name).Annotations[sessionPublishFenceAnnotation]; fence != "" {
		t.Fatal("confirmed publish did not release its reservation")
	}
}
