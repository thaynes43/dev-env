package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/sessionpublish"
)

type publishProbe struct {
	repo        string
	validate    func(apiv1.PublishRequest) error
	checkGitHub func() error
	write       func(context.Context, string, string, string, apiv1.PublishRequest, func(context.Context) error) (apiv1.PublishResult, error)
}

func (p publishProbe) Allows(repo string) bool { return repo == p.repo }

func (p publishProbe) Publish(ctx context.Context, repo, session, uid string, req apiv1.PublishRequest, beforeGitHub, admit, auth func(context.Context) error) (apiv1.PublishResult, error) {
	if p.validate != nil {
		if err := p.validate(req); err != nil {
			return apiv1.PublishResult{}, err
		}
	}
	if err := beforeGitHub(ctx); err != nil {
		return apiv1.PublishResult{}, err
	}
	if p.checkGitHub != nil {
		if err := p.checkGitHub(); err != nil {
			return apiv1.PublishResult{}, err
		}
	}
	if err := admit(ctx); err != nil {
		return apiv1.PublishResult{}, err
	}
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

type publishStatusProbe struct {
	publishProbe
	read func(context.Context, string, string, string) (apiv1.PublishedPull, error)
}

func (p publishStatusProbe) Status(ctx context.Context, repo, session, uid string) (apiv1.PublishedPull, error) {
	return p.read(ctx, repo, session, uid)
}

func TestConfinedPublishStatusIsLimitedToTheCallingSession(t *testing.T) {
	f, root, token := confinedFixture(t)
	child := createConfinedWorker(t, f, token)
	childToken := bindDuetSessionPod(t, f, child.Name)
	path := apiv1.SessionPublishPath(root.Name)
	calls := 0
	f.srv.SessionPublisher = publishStatusProbe{publishProbe: publishProbe{repo: "thaynes43/actual-source"},
		read: func(_ context.Context, repo, name, uid string) (apiv1.PublishedPull, error) {
			calls++
			if repo != "thaynes43/actual-source" || name != root.Name || uid != root.UID {
				t.Fatal("status used an identity or repository supplied by the request")
			}
			return apiv1.PublishedPull{State: "open", Checks: []apiv1.PublishedCheck{{Name: "CI", Conclusion: "success"}}}, nil
		},
	}
	for _, caller := range []string{childToken, tokHuman, tokDuet, tokClient} {
		wantStatus(t, f.do(http.MethodGet, path, caller, nil), 403)
	}
	result := f.do(http.MethodGet, path, token, nil)
	wantStatus(t, result, 200)
	pull := decode[apiv1.PublishedPull](t, result)
	if calls != 1 || len(pull.Checks) != 1 || pull.Checks[0].Conclusion != "success" {
		t.Fatalf("status did not return the bounded own pull data: %+v", pull)
	}
}

func TestConfinedPublishLimitsAreSharedAndPerRun(t *testing.T) {
	f, root, token := confinedFixture(t)
	child := createConfinedWorker(t, f, token)
	childToken := bindDuetSessionPod(t, f, child.Name)
	other := secondDuetReplica(f)
	writes, reads := 0, 0
	probe := publishProbe{repo: "thaynes43/actual-source",
		checkGitHub: func() error { reads++; return nil },
		write: func(ctx context.Context, _, _, _ string, _ apiv1.PublishRequest, auth func(context.Context) error) (apiv1.PublishResult, error) {
			writes++
			return apiv1.PublishResult{Head: strings.Repeat("a", 40)}, auth(ctx)
		},
	}
	f.srv.SessionPublisher, other.srv.SessionPublisher = probe, probe
	publish := func(replica *fixture, session, token string, want int) *httptest.ResponseRecorder {
		t.Helper()
		reply := replica.do(http.MethodPost, apiv1.SessionPublishPath(session), token, apiv1.PublishRequest{Title: "Fixture"})
		wantStatus(t, reply, want)
		return reply
	}
	for i := range 6 {
		if i%2 == 0 {
			publish(f, root.Name, token, 200)
		} else {
			publish(other, root.Name, token, 200)
		}
	}
	reply := publish(other, child.Name, childToken, 429)
	if !strings.Contains(reply.Body.String(), "6 times per hour") || writes != 6 || reads != 6 {
		t.Fatalf("hourly limit did not refuse before GitHub: %s, reads=%d writes=%d", reply.Body, reads, writes)
	}
	f.now = f.now.Add(time.Hour)
	other.now = f.now
	for range 6 {
		publish(other, root.Name, token, 200)
	}
	f.now = f.now.Add(time.Hour)
	other.now = f.now
	reply = publish(f, root.Name, token, 429)
	if !strings.Contains(reply.Body.String(), "12 times per run") || writes != 12 || reads != 12 {
		t.Fatalf("run limit did not refuse before GitHub: %s, reads=%d writes=%d", reply.Body, reads, writes)
	}
	publish(other, child.Name, childToken, 200)
	_, ledger := currentDuetLedger(t, f)
	if len(ledger.Publishes) != 13 {
		t.Fatalf("publish budget did not persist confirmed attempts across replicas: %+v", ledger.Publishes)
	}
}

func TestConfinedPublishRefusalsSpendNoLedgerChargeAndAreBounded(t *testing.T) {
	f, root, token := confinedFixture(t)
	attempts := 0
	f.srv.SessionPublisher = publishProbe{
		repo: "thaynes43/actual-source",
		validate: func(apiv1.PublishRequest) error {
			attempts++
			if f.session(root.Name).Annotations[sessionPublishFenceAnnotation] != "" {
				t.Fatal("publish took a fence before validation")
			}
			return sessionpublish.ErrInput
		},
	}
	path := apiv1.SessionPublishPath(root.Name)
	for range 6 {
		wantStatus(t, f.do(http.MethodPost, path, token, apiv1.PublishRequest{Title: "Fixture"}), http.StatusUnprocessableEntity)
	}
	wantStatus(t, f.do(http.MethodPost, path, token, apiv1.PublishRequest{Title: "Fixture"}), http.StatusTooManyRequests)
	_, ledger := currentDuetLedger(t, f)
	if attempts != 6 || len(ledger.Publishes) != 0 || len(ledger.SessionPublishAttempts) != 0 {
		t.Fatalf("local refusals were unbounded or spent a charge: calls=%d writes=%d GitHub attempts=%d", attempts, len(ledger.Publishes), len(ledger.SessionPublishAttempts))
	}
}

func TestConfinedGitHubPublishAttemptsShareARollingHourAcrossReplicas(t *testing.T) {
	f, root, token := confinedFixture(t)
	firstWorker := createConfinedWorker(t, f, token)
	secondWorker := createConfinedWorker(t, f, token)
	callers := []struct{ name, token string }{
		{root.Name, token},
		{firstWorker.Name, bindDuetSessionPod(t, f, firstWorker.Name)},
		{secondWorker.Name, bindDuetSessionPod(t, f, secondWorker.Name)},
	}
	other := secondDuetReplica(f)
	first := f.now
	reads := 0
	probe := publishProbe{
		repo: "thaynes43/actual-source",
		checkGitHub: func() error {
			reads++
			return sessionpublish.ErrInput // The tree-dependent plan refused this intent.
		},
	}
	f.srv.SessionPublisher, other.srv.SessionPublisher = probe, probe
	path := apiv1.SessionPublishPath(root.Name)
	for i := range 30 {
		f.now = first.Add(time.Duration(i) * 10 * time.Second)
		other.now = f.now
		replica := []*fixture{f, other}[i%2]
		caller := callers[i/10]
		if i == 10 {
			reply := replica.do(http.MethodPost, path, token, apiv1.PublishRequest{})
			wantStatus(t, reply, http.StatusTooManyRequests)
			if !strings.Contains(reply.Body.String(), "10 publish attempts") || reads != 10 {
				t.Fatal("one session got more than ten attempts")
			}
		}
		wantStatus(t, replica.do(http.MethodPost, apiv1.SessionPublishPath(caller.name), caller.token, apiv1.PublishRequest{}), http.StatusUnprocessableEntity)
	}
	f.now = first.Add(59 * time.Minute)
	other.now = f.now
	for _, replica := range []*fixture{f, other} {
		reply := replica.do(http.MethodPost, path, token, apiv1.PublishRequest{})
		wantStatus(t, reply, http.StatusTooManyRequests)
		if !strings.Contains(reply.Body.String(), "30 publish attempts to GitHub per hour") {
			t.Fatalf("the global attempt limit did not refuse the request: %s", reply.Body)
		}
	}
	_, ledger := currentDuetLedger(t, f)
	if reads != 30 || len(ledger.SessionPublishAttempts) != 30 || len(ledger.Publishes) != 0 {
		t.Fatalf("unexpected shared counts: GitHub=%d attempts=%d writes=%d", reads, len(ledger.SessionPublishAttempts), len(ledger.Publishes))
	}
	f.now, other.now = first.Add(time.Hour), first.Add(time.Hour)
	wantStatus(t, other.do(http.MethodPost, path, token, apiv1.PublishRequest{}), http.StatusUnprocessableEntity)
	wantStatus(t, f.do(http.MethodPost, path, token, apiv1.PublishRequest{}), http.StatusTooManyRequests)
	if reads != 31 {
		t.Fatalf("exactly one attempt expired: GitHub calls=%d", reads)
	}
}

func TestConfinedLegacyPublishAttemptsStillCountForDuet(t *testing.T) {
	f, root, token := confinedFixture(t)
	cm, ledger := currentDuetLedger(t, f)
	ledger.Clock = f.now
	for range duetPublishAttemptLimit - 1 {
		ledger.PublishAttempts = append(ledger.PublishAttempts, f.now)
	}
	raw, err := json.Marshal(ledger)
	if err != nil {
		t.Fatal(err)
	}
	cm.Data[duetLedgerKey] = string(raw)
	f.mustUpdate(cm)
	reads := 0
	f.srv.SessionPublisher = publishProbe{repo: "thaynes43/actual-source", checkGitHub: func() error {
		reads++
		return sessionpublish.ErrInput
	}}
	path := apiv1.SessionPublishPath(root.Name)
	wantStatus(t, f.do(http.MethodPost, path, token, apiv1.PublishRequest{}), 422)
	wantStatus(t, f.do(http.MethodPost, path, token, apiv1.PublishRequest{}), 429)
	if reads != 1 {
		t.Fatalf("legacy attempts did not preserve the Duet-wide cap: %d reads", reads)
	}
}
