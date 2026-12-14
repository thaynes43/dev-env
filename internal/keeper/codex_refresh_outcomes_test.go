package keeper

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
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
			_, _, _, err := transport.refresh(context.Background(), newSecretValue("synthetic-input-canary"))
			if codexRefreshReason(err) != tc.reason || !errors.Is(err, errCodexRefresh) || calls != tc.calls {
				t.Fatalf("outcome = %q, calls = %d", codexRefreshReason(err), calls)
			}
			if strings.Contains(err.Error(), "canary") {
				t.Fatal("HTTP error leaked input")
			}
		})
	}
}

type codexReadbackFailure struct {
	client.Client
	reads int
}

func (c *codexReadbackFailure) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	c.reads++
	if c.reads == 3 { // Ready, intent, replacement.
		return errors.New("synthetic-readback-canary")
	}
	return c.Client.Get(ctx, key, obj, opts...)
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
	}{
		{"success", codexRefreshOK},
		{"publish-retry", codexRefreshOK},
		{"access-claims", codexRefreshClaims},
		{"id-claims", codexRefreshClaims},
		{"access-account", codexRefreshAccount},
		{"id-account", codexRefreshAccount},
		{"short-lifetime", codexRefreshLifetime},
		{"expired-lifetime", codexRefreshLifetime},
		{"generation-overflow", codexRefreshValidation},
		{"fence", codexRefreshFence},
		{"save", codexRefreshSave},
		{"journal", codexRefreshJournal},
		{"canceled-after-response", codexRefreshCanceled},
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
			switch tc.name {
			case "fence":
				w.Fence = func(_ context.Context, budget time.Duration) error {
					if budget == codexSaveTimeout+codexSafetyMargin {
						return errors.New("synthetic-fence-canary")
					}
					return nil
				}
			case "save":
				w.Journal.Client = &codexAmbiguousClient{Client: w.Journal.Client, Stage: codexIntent}
			case "journal":
				w.Journal.Client = &codexReadbackFailure{Client: w.Journal.Client}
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
			} else if !errors.Is(err, errCodexRefresh) || codexRefreshReason(err) != tc.reason || publisher.Calls != 0 {
				t.Fatalf("outcome = %q, publications = %d", codexRefreshReason(err), publisher.Calls)
			}
			// A following tick can retry publication or report the halt but
			// must never report another refresh outcome for this transaction.
			if later := w.tick(context.Background()); codexRefreshReason(later) != "" || transport.Calls != 1 {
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

func TestCodexRefreshRefusalStillPages(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		explicit bool
	}{
		{"scheduled-bad-request", http.StatusBadRequest, false},
		{"explicit-unauthorized", http.StatusUnauthorized, true},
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
			if lines := log.String(); strings.Count(lines, `"reason"="http_4xx"`) != 1 ||
				!strings.Contains(lines, "Codex authentication needs attention") ||
				strings.Contains(lines, "canary") || strings.Contains(lines, "synthetic-account") {
				t.Fatal("refresh log must carry one fixed reason without credential data")
			}
			assertCodexRefreshOutcome(t, w.Outcomes, codexRefreshHTTP4xx)
		})
	}
}
