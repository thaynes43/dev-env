package keeper

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

func TestCodexHTTPRefreshIOReasons(t *testing.T) {
	for _, tc := range []struct {
		reason   codexRefreshOutcome
		endpoint string
		err      error
		calls    int
	}{
		{codexRefreshRequest, "://invalid-synthetic-canary", nil, 0},
		{codexRefreshTimeout, "https://unused.invalid", context.DeadlineExceeded, 1},
		{codexRefreshNetwork, "https://unused.invalid", errors.New("synthetic-network-canary"), 1},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			transport := newCodexHTTPRefresh()
			transport.endpoint = tc.endpoint
			calls := 0
			transport.Client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				return nil, tc.err
			})
			_, err := transport.refresh(context.Background(), newSecretValue("synthetic-input-canary"))
			if codexRefreshReason(err) != tc.reason || !errors.Is(err, errCodexRefresh) || calls != tc.calls {
				t.Fatalf("outcome = %q, calls = %d", codexRefreshReason(err), calls)
			}
			if strings.Contains(err.Error(), "canary") {
				t.Fatal("HTTP error leaked input")
			}
		})
	}
}

func TestCodexHTTPRefreshClientTimeout(t *testing.T) {
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		<-release
	}))
	defer server.Close()
	defer close(release)

	transport := newCodexHTTPRefresh()
	transport.endpoint = server.URL
	transport.Client.Timeout = 80 * time.Millisecond
	_, err := transport.refresh(context.Background(), newSecretValue("synthetic-input-canary"))
	if codexRefreshReason(err) != codexRefreshTimeout || !errors.Is(err, errCodexRefresh) || calls.Load() != 1 {
		t.Fatalf("outcome = %q, calls = %d", codexRefreshReason(err), calls.Load())
	}
}

func TestCodexHTTPRefreshBodyIOReasons(t *testing.T) {
	for _, tc := range []struct {
		err    error
		reason codexRefreshOutcome
	}{
		{context.Canceled, codexRefreshCanceled},
		{context.DeadlineExceeded, codexRefreshTimeout},
	} {
		t.Run(string(tc.reason), func(t *testing.T) {
			transport := newCodexHTTPRefresh()
			transport.endpoint = "https://unused.invalid"
			transport.Client.Transport = roundTripFunc(func(*http.Request) (*http.Response, error) {
				body := readerFunc(func([]byte) (int, error) { return 0, tc.err })
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(body)}, nil
			})
			_, err := transport.refresh(context.Background(), newSecretValue("synthetic-input-canary"))
			if codexRefreshReason(err) != tc.reason || !errors.Is(err, errCodexRefresh) {
				t.Fatalf("outcome = %q, want %q", codexRefreshReason(err), tc.reason)
			}
		})
	}
}

func TestCodexRefreshAttemptErrorWithoutCause(t *testing.T) {
	err := codexRefreshAttemptError{reason: codexRefreshNetwork}
	if err.Error() != errCodexRefresh.Error() || err.Unwrap() != nil || codexRefreshReason(err) != codexRefreshNetwork {
		t.Fatal("reasoned error without a cause did not keep its safe message and reason")
	}
}

type codexJournalFailure struct {
	client.Client
	failRead, failSave int
	reads, saves       int
}

func (c *codexJournalFailure) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.reads++
	if c.reads == c.failRead {
		return errors.New("synthetic-readback-canary")
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (c *codexJournalFailure) Patch(ctx context.Context, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
	c.saves++
	if err := c.Client.Patch(ctx, obj, patch, opts...); err != nil {
		return err
	}
	if c.saves == c.failSave {
		return errors.New("synthetic-save-response-lost-canary")
	}
	return nil
}

func assertCodexRefreshOutcome(t *testing.T, counter *prometheus.CounterVec, want codexRefreshOutcome) {
	t.Helper()
	registry := prometheus.NewRegistry()
	registry.MustRegister(counter)
	families, err := registry.Gather()
	if err != nil || len(families) != 1 || families[0].GetName() != "dev_env_keeper_codex_refresh_outcomes_total" {
		t.Fatal("Codex refresh counter missing")
	}
	matched := false
	for _, metric := range families[0].Metric {
		labels := metric.GetLabel()
		if len(labels) != 1 || labels[0].GetName() != "outcome" {
			t.Fatal("unexpected refresh counter labels")
		}
		label, value := labels[0].GetValue(), metric.GetCounter().GetValue()
		if want != "" && label == string(want) && value == 1 {
			matched = true
		} else if value != 0 {
			t.Fatalf("unexpected refresh counter %s = %g", label, value)
		}
	}
	if want != "" && !matched {
		t.Fatalf("refresh counter did not record %s", want)
	}
}

func TestCodexJournaledRefreshOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason codexRefreshOutcome
		posts  int
	}{
		{"success", codexRefreshOK, 1},
		{"publish-retry", codexRefreshOK, 1},
		{"access-claims", codexRefreshClaims, 1},
		{"id-claims", codexRefreshClaims, 1},
		{"access-account", codexRefreshAccount, 1},
		{"id-account", codexRefreshAccount, 1},
		{"short-lifetime", codexRefreshLifetime, 1},
		{"expired-lifetime", codexRefreshLifetime, 1},
		{"generation-overflow", codexRefreshValidation, 1},
		{"intent-save", codexRefreshIntentSave, 0},
		{"intent-readback", codexRefreshIntentJournal, 0},
		{"rollback-fence", codexRefreshIntentFence, 0},
		{"rollback-save", codexRefreshIntentSave, 0},
		{"replacement-fence", codexRefreshFence, 1},
		{"replacement-save", codexRefreshSave, 1},
		{"replacement-readback", codexRefreshJournal, 1},
		{"ready-fence", codexRefreshFence, 1},
		{"ready-save", codexRefreshSave, 1},
		{"non-http-transport", codexRefreshNetwork, 1},
		{"canceled-after-response", codexRefreshCanceled, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, transport, publisher := codexFixture(t)
			w.Outcomes = newCodexRefreshOutcomes()
			assertCodexRefreshOutcome(t, w.Outcomes, "")
			record := dueCodexRecord(t, w)
			if tc.name == "generation-overflow" {
				record.Access.Generation = ^uint64(0)
			}
			saveCodexFixture(t, w, record)
			failedChecks := map[string][]int{
				"rollback-fence":    {2, 3},
				"rollback-save":     {2},
				"replacement-fence": {3},
				"ready-fence":       {4},
			}[tc.name]
			if len(failedChecks) != 0 {
				checks := 0
				w.Fence = func(context.Context, time.Duration) error {
					checks++
					if slices.Contains(failedChecks, checks) {
						return errors.New("synthetic-fence-canary")
					}
					return nil
				}
			}
			switch tc.name {
			case "intent-save":
				w.Journal.Client = &codexJournalFailure{Client: w.Journal.Client, failSave: 1}
			case "intent-readback":
				w.Journal.Client = &codexJournalFailure{Client: w.Journal.Client, failRead: 2}
			case "rollback-save", "replacement-save":
				w.Journal.Client = &codexJournalFailure{Client: w.Journal.Client, failSave: 2}
			case "replacement-readback":
				w.Journal.Client = &codexJournalFailure{Client: w.Journal.Client, failRead: 3}
			case "ready-save":
				w.Journal.Client = &codexJournalFailure{Client: w.Journal.Client, failSave: 3}
			case "publish-retry":
				publisher.Run = func(_ codexauth.Access) error {
					if publisher.Calls == 1 {
						return errors.New("synthetic-publication-unavailable")
					}
					return nil
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			transport.Run = func(context.Context, secretValue) (secretValue, secretValue, secretValue, error) {
				now := w.Clock.Now()
				next := syntheticCodexAccess(t, now, 2, "synthetic-account", 24*time.Hour)
				switch tc.name {
				case "access-claims":
					next.AccessToken = "synthetic-access-canary"
				case "id-claims":
					next.IDToken = "synthetic-id-canary"
				case "access-account":
					next.AccessToken = syntheticCodexAccess(t, now, 2, "other-synthetic-account", 24*time.Hour).AccessToken
				case "id-account":
					next.IDToken = syntheticCodexAccess(t, now, 2, "other-synthetic-account", 24*time.Hour).IDToken
				case "short-lifetime":
					next = syntheticCodexAccess(t, now, 2, "synthetic-account", time.Minute)
				case "expired-lifetime":
					next = syntheticCodexAccess(t, now, 2, "synthetic-account", -time.Minute)
				case "non-http-transport":
					return secretValue{}, secretValue{}, secretValue{}, errors.New("synthetic-transport-canary")
				case "canceled-after-response":
					cancel()
				}
				return newSecretValue(next.IDToken), newSecretValue(next.AccessToken), newSecretValue("synthetic-next-canary"), nil
			}
			err := w.tick(ctx)
			if tc.reason == codexRefreshOK {
				if (err != nil) != (tc.name == "publish-retry") || codexRefreshReason(err) != "" {
					t.Fatalf("unexpected publication result: %v", err)
				}
			} else if !errors.Is(err, errCodexRefresh) || codexRefreshReason(err) != tc.reason || publisher.Calls != 0 || !w.halted ||
				strings.Contains(err.Error(), "canary") {
				t.Fatalf("outcome = %q, publications = %d", codexRefreshReason(err), publisher.Calls)
			}
			if transport.Calls != tc.posts {
				t.Fatalf("transport calls = %d, want %d", transport.Calls, tc.posts)
			}
			// A following tick can retry publication or report the halt but
			// must never report another refresh outcome for this transaction.
			if later := w.tick(context.Background()); codexRefreshReason(later) != "" || transport.Calls != tc.posts {
				t.Fatal("a following tick treated the old transaction as a new refresh")
			}
			assertCodexRefreshOutcome(t, w.Outcomes, tc.reason)
		})
	}
}

func TestCodexRefreshFenceDeferralsDoNotCount(t *testing.T) {
	for _, tc := range []struct {
		name        string
		failOnCheck int
	}{
		{"before-intent", 1},
		{"confirmed-rollback", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, transport, publisher := codexFixture(t)
			w.Outcomes = newCodexRefreshOutcomes()
			record := dueCodexRecord(t, w)
			saveCodexFixture(t, w, record)
			checks := 0
			w.Fence = func(_ context.Context, budget time.Duration) error {
				if budget == codexRequestBudget {
					checks++
					if checks >= tc.failOnCheck {
						return errors.New("synthetic leadership budget unavailable")
					}
				}
				return nil
			}
			ctx := context.Background()
			first, second := w.tick(ctx), w.tick(ctx)
			if first == nil || second == nil || codexRefreshReason(first) != "" || codexRefreshReason(second) != "" {
				t.Fatal("safe deferral was reported as a refresh outcome")
			}
			if w.halted || transport.Calls != 0 || publisher.Calls != 0 {
				t.Fatal("safe pre-POST deferral halted, dispatched or published")
			}
			d, err := w.load(ctx)
			if err != nil || d.Record.Stage != codexReady || !sameCodexMaterial(d.Record, record) {
				t.Fatal("safe deferral did not preserve the Ready record")
			}
			assertCodexRefreshOutcome(t, w.Outcomes, "")
		})
	}
}

func TestCodexRefreshStartLogsCanceledAttempt(t *testing.T) {
	w, transport, publisher := codexFixture(t)
	w.Outcomes = newCodexRefreshOutcomes()
	var log bytes.Buffer
	w.Log = funcr.New(func(prefix, args string) { log.WriteString(prefix + args + "\n") }, funcr.Options{})
	saveCodexFixture(t, w, dueCodexRecord(t, w))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	transport.Run = func(context.Context, secretValue) (secretValue, secretValue, secretValue, error) {
		cancel()
		return secretValue{}, secretValue{}, secretValue{}, context.Canceled
	}
	if err := w.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if transport.Calls != 1 || publisher.Calls != 0 || !w.halted {
		t.Fatal("shutdown did not stop the refresh after one transport call")
	}
	assertCodexRefreshErrorLog(t, log.String(), codexRefreshCanceled)
	assertCodexRefreshOutcome(t, w.Outcomes, codexRefreshCanceled)
}

func TestCodexRefreshOnceLogsAttemptFailure(t *testing.T) {
	w, transport, publisher := codexFixture(t)
	w.Outcomes = newCodexRefreshOutcomes()
	var log bytes.Buffer
	w.Log = funcr.New(func(prefix, args string) { log.WriteString(prefix + args + "\n") }, funcr.Options{})
	record := dueCodexRecord(t, w)
	saveCodexFixture(t, w, record)
	transport.Run = func(context.Context, secretValue) (secretValue, secretValue, secretValue, error) {
		return secretValue{}, secretValue{}, secretValue{}, errors.New("synthetic-transport-canary")
	}
	result := w.refreshOnce(context.Background(), record.Access.Generation)
	if result.OK || result.Code != "NeedsLogin" || transport.Calls != 1 || publisher.Calls != 0 {
		t.Fatal("explicit refresh did not halt after one transport call")
	}
	assertCodexRefreshErrorLog(t, log.String(), codexRefreshNetwork)
	assertCodexRefreshOutcome(t, w.Outcomes, codexRefreshNetwork)
}

func assertCodexRefreshErrorLog(t *testing.T, lines string, reason codexRefreshOutcome) {
	t.Helper()
	if strings.Count(lines, "\n") != 1 ||
		!strings.Contains(lines, `"msg"="Codex authentication needs attention"`) ||
		!strings.Contains(lines, `"error"="`+errCodexRefresh.Error()+`"`) ||
		!strings.Contains(lines, `"reason"="`+string(reason)+`"`) ||
		strings.Contains(lines, "canary") || strings.Contains(lines, "synthetic-account") {
		t.Fatal("refresh must log exactly one error with a fixed reason and no credential data")
	}
}

func TestCodexRefreshRefusalStillPages(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		reason   codexRefreshOutcome
		explicit bool
		// reply, when set, is a 200 reply built from the stored record.
		reply func(codexRecord) string
	}{
		{"scheduled-bad-request", http.StatusBadRequest, codexRefreshHTTP400, false, nil},
		{"explicit-unauthorized", http.StatusUnauthorized, codexRefreshHTTP401, true, nil},
		// A kept refresh token and the stored access token add no lifetime.
		{"scheduled-no-new-lifetime", http.StatusOK, codexRefreshLifetime, false, func(r codexRecord) string {
			return `{"access_token":"` + r.Access.AccessToken + `"}`
		}},
		{"explicit-no-new-lifetime", http.StatusOK, codexRefreshLifetime, true, func(r codexRecord) string {
			return `{"access_token":"` + r.Access.AccessToken + `","refresh_token":"` + r.Refresh.Reveal() + `"}`
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _, publisher := codexFixture(t)
			notices := newNoticeFix(t, w.Clock.Now())
			w.Obs, w.Outcomes = notices.hub, newCodexRefreshOutcomes()
			var log bytes.Buffer
			w.Log = funcr.New(func(prefix, args string) { log.WriteString(prefix + args + "\n") }, funcr.Options{})
			record := dueCodexRecord(t, w)
			saveCodexFixture(t, w, record)
			w.observe(record)
			notices.tick()

			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				out.Header().Set("X-Internal", "synthetic-header-canary")
				out.WriteHeader(tc.status)
				if tc.reply != nil {
					_, _ = io.WriteString(out, tc.reply(record))
					return
				}
				_, _ = io.WriteString(out, "synthetic-body-canary")
			}))
			defer server.Close()
			transport := newCodexHTTPRefresh()
			transport.endpoint = server.URL
			w.Transport = transport
			ctx := context.Background()
			if tc.explicit {
				result := w.refreshOnce(ctx, record.Access.Generation)
				if result.OK || result.Code != "NeedsLogin" {
					t.Fatal("explicit refresh did not report NeedsLogin")
				}
			} else {
				err := w.tick(ctx)
				if !errors.Is(err, errCodexRefresh) {
					t.Fatal("scheduled refresh did not require a new login")
				}
				w.logTickError(err)
			}
			assertCodexRefreshErrorLog(t, log.String(), tc.reason)
			notices.tick()
			if w.Obs.Snapshot()[ProviderCodex].State != LoginNeedsLogin || notices.fake.count() != 1 {
				t.Fatal("refresh refusal did not follow the login page path")
			}
			last := notices.fake.last().form
			if last.Get("title") != "Keeper needs login (codex)" || last.Get("priority") != "1" {
				t.Fatal("the refusal changed the notice title or urgency")
			}
			w.logTickError(w.tick(ctx))
			notices.tick()
			if calls.Load() != 1 || publisher.Calls != 0 || notices.fake.count() != 1 {
				t.Fatal("refusal was replayed, published or paged twice")
			}
			if strings.Count(log.String(), `"reason"=`) != 1 {
				t.Fatal("halted poll repeated the attempt reason")
			}
			assertCodexRefreshOutcome(t, w.Outcomes, tc.reason)
		})
	}
}
