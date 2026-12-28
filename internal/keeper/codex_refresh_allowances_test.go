package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	clocktesting "k8s.io/utils/clock/testing"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

// OP1154: for an HTTP 200 reply the keeper allows omitted ID or refresh tokens, an
// unchanged refresh token and extra fields, as the pinned Codex client does. The
// access token stays required, and a member written twice is refused. Every token,
// account and field name below is synthetic.

const codexAllowanceInput = "synthetic-input-canary"

func codexReplyServer(t *testing.T, reply func(body string) (int, string)) (*httptest.Server, *int) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	s := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, req *http.Request) {
		mu.Lock()
		calls++
		mu.Unlock()
		data, _ := io.ReadAll(req.Body)
		var sent map[string]string
		_ = json.Unmarshal(data, &sent)
		if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" ||
			len(sent) != 3 || sent["grant_type"] != "refresh_token" || sent["client_id"] != codexClientID {
			t.Error("wrong refresh request")
		}
		status, body := reply(sent["refresh_token"])
		out.WriteHeader(status)
		_, _ = io.WriteString(out, body)
	}))
	t.Cleanup(s.Close)
	return s, &calls
}

func TestCodexHTTPRefreshAcceptsWhatTheClientAccepts(t *testing.T) {
	const idToken, accessToken, nextRefresh = "synthetic-id", "synthetic-access", "synthetic-next-refresh"
	for _, tc := range []struct {
		name     string
		body     string
		reason   codexRefreshOutcome
		id       string
		refresh  string
		unknown  bool
		oddType  bool
		oddScope bool
	}{
		{name: "full", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":"synthetic-next-refresh"}`, id: idToken, refresh: nextRefresh},
		{name: "known-extras-any-type", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":"synthetic-next-refresh","token_type":7,"expires_in":"soon","scope":["a"]}`, id: idToken, refresh: nextRefresh, oddType: true, oddScope: true},
		{name: "token-type-object", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":"synthetic-next-refresh","token_type":{"a":1},"scope":"openid"}`, id: idToken, refresh: nextRefresh, oddType: true},
		{name: "scope-array", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":"synthetic-next-refresh","token_type":"Bearer","scope":["a"]}`, id: idToken, refresh: nextRefresh, oddScope: true},
		{name: "null-extras", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":"synthetic-next-refresh","token_type":null,"expires_in":null,"scope":null}`, id: idToken, refresh: nextRefresh},
		{name: "escaped-name-is-the-exact-name", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refre\u0073h_token":"synthetic-next-refresh"}`, id: idToken, refresh: nextRefresh},
		{name: "escaped-duplicate-member", body: `{"access_token":"synthetic-access","refresh_token":"synthetic-next-refresh","refre\u0073h_token":""}`, reason: codexRefreshDecode},
		{name: "unknown-field", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":"synthetic-next-refresh","new_field":{"n":[1]}}`, id: idToken, refresh: nextRefresh, unknown: true},
		{name: "id-absent", body: `{"access_token":"synthetic-access","refresh_token":"synthetic-next-refresh"}`, refresh: nextRefresh},
		{name: "id-null", body: `{"id_token":null,"access_token":"synthetic-access","refresh_token":"synthetic-next-refresh"}`, refresh: nextRefresh},
		{name: "id-empty", body: `{"id_token":"","access_token":"synthetic-access","refresh_token":"synthetic-next-refresh"}`, refresh: nextRefresh},
		{name: "refresh-absent", body: `{"id_token":"synthetic-id","access_token":"synthetic-access"}`, id: idToken},
		{name: "refresh-null", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":null}`, id: idToken},
		{name: "refresh-empty", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":""}`, id: idToken},
		{name: "refresh-same", body: `{"id_token":"synthetic-id","access_token":"synthetic-access","refresh_token":"` + codexAllowanceInput + `"}`, id: idToken, refresh: codexAllowanceInput},
		{name: "access-only", body: `{"access_token":"synthetic-access"}`},
		{name: "all-three", body: `{"access_token":"synthetic-access","refresh_token":"` + codexAllowanceInput + `","extra":1}`, refresh: codexAllowanceInput, unknown: true},
		{name: "access-absent", body: `{"id_token":"synthetic-id","refresh_token":"synthetic-next-refresh"}`, reason: codexRefreshMissing},
		{name: "access-null", body: `{"id_token":"synthetic-id","access_token":null,"refresh_token":"synthetic-next-refresh"}`, reason: codexRefreshMissing},
		{name: "access-empty", body: `{"id_token":"synthetic-id","access_token":"","refresh_token":"synthetic-next-refresh"}`, reason: codexRefreshMissing},
		{name: "empty-object", body: `{}`, reason: codexRefreshMissing},
		{name: "json-null", body: `null`, reason: codexRefreshMissing},
		{name: "duplicate-member", body: `{"access_token":"synthetic-access","access_token":"synthetic-other"}`, reason: codexRefreshDecode},
		{name: "duplicate-unknown-member", body: `{"access_token":"synthetic-access","x":1,"x":2}`, reason: codexRefreshDecode},
		{name: "trailing-document", body: `{"access_token":"synthetic-access"} {"access_token":"synthetic-other"}`, reason: codexRefreshDecode},
		{name: "id-wrong-type", body: `{"id_token":5,"access_token":"synthetic-access"}`, reason: codexRefreshDecode},
		{name: "access-wrong-type", body: `{"access_token":["synthetic-access"]}`, reason: codexRefreshDecode},
		{name: "refresh-wrong-type", body: `{"access_token":"synthetic-access","refresh_token":{"a":1}}`, reason: codexRefreshDecode},
		{name: "not-json", body: `access_token`, reason: codexRefreshDecode},
		{name: "empty-body", body: ``, reason: codexRefreshDecode},
		{name: "long-refresh", body: `{"access_token":"synthetic-access","refresh_token":"` + strings.Repeat("a", codexauth.MaxTokenBytes+1) + `"}`, reason: codexRefreshTokenSize},
		{name: "oversized", body: `{"access_token":"synthetic-access","pad":"` + strings.Repeat("a", codexauth.MaxBytes) + `"}`, reason: codexRefreshBody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, calls := codexReplyServer(t, func(string) (int, string) { return http.StatusOK, tc.body })
			x := newCodexHTTPRefresh()
			x.endpoint = s.URL
			got, err := x.refresh(context.Background(), newSecretValue(codexAllowanceInput))
			if *calls != 1 {
				t.Fatalf("POST count = %d, want exactly 1", *calls)
			}
			if reason := codexRefreshReason(err); reason != tc.reason || (err == nil) != (tc.reason == "") {
				t.Fatalf("outcome = %q, want %q", reason, tc.reason)
			}
			if err != nil {
				if got != (codexRefreshTokens{}) {
					t.Fatal("a refusal returned material")
				}
				return
			}
			if got.Access.Reveal() != accessToken || got.ID.Reveal() != tc.id || got.Refresh.Reveal() != tc.refresh || got.UnknownField != tc.unknown ||
				got.TokenTypeNotText != tc.oddType || got.ScopeNotText != tc.oddScope {
				t.Fatalf("reply decoded wrongly: unknown=%v token_type=%v scope=%v", got.UnknownField, got.TokenTypeNotText, got.ScopeNotText)
			}
		})
	}
}

func TestCodexHTTPRefreshRefusalsNeverReplayOrLeak(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized} {
		s, calls := codexReplyServer(t, func(string) (int, string) { return status, codexAllowanceInput })
		x := newCodexHTTPRefresh()
		x.endpoint = s.URL
		_, err := x.refresh(context.Background(), newSecretValue(codexAllowanceInput))
		want := map[int]codexRefreshOutcome{400: codexRefreshHTTP400, 401: codexRefreshHTTP401}[status]
		if *calls != 1 || codexRefreshReason(err) != want || strings.Contains(err.Error(), "canary") {
			t.Fatalf("status %d: calls=%d reason=%q", status, *calls, codexRefreshReason(err))
		}
	}
}

// codexAllowanceRun is one keeper worker against a loopback server. The server
// answers each POST from reply; the worker logs into log.
type codexAllowanceRun struct {
	w      *codexWorker
	p      *codexTestPublisher
	calls  *int
	log    *bytes.Buffer
	hub    *LoginHub
	sent   []string
	record codexRecord
}

func newCodexAllowanceRun(t *testing.T, reply func(run *codexAllowanceRun, sent string) (int, string)) *codexAllowanceRun {
	t.Helper()
	w, _, p := codexFixture(t)
	run := &codexAllowanceRun{w: w, p: p, log: &bytes.Buffer{}, hub: NewLoginHub(ProviderCodex)}
	w.Outcomes = newCodexRefreshOutcomes()
	w.Obs = run.hub
	w.Log = funcr.New(func(prefix, args string) { run.log.WriteString(prefix + args + "\n") }, funcr.Options{})
	s, calls := codexReplyServer(t, func(sent string) (int, string) {
		run.sent = append(run.sent, sent)
		return reply(run, sent)
	})
	run.calls = calls
	x := newCodexHTTPRefresh()
	x.endpoint = s.URL
	w.Transport = x
	run.record = dueCodexRecord(t, w)
	// The stored ID token differs from the stored access token, so a merge that
	// kept the wrong one cannot pass.
	run.record.Access.IDToken = syntheticCodexAccess(t, w.Clock.Now().Add(-9*24*time.Hour), 1, "synthetic-account", 12*24*time.Hour).IDToken
	saveCodexFixture(t, w, run.record)
	p.Run = func(a codexauth.Access) error {
		run.assertPublication(t, a)
		return nil
	}
	return run
}

// assertPublication checks one publication while it happens. Each due refresh
// publishes once, so publication n must carry generation n+1, and it must equal
// the record that is durably Ready at that moment. The generation comes from the
// call count, not from a: a stale publication cannot skip its own check. A test
// that replaces p.Run calls this first.
func (r *codexAllowanceRun) assertPublication(t *testing.T, a codexauth.Access) {
	t.Helper()
	if want := uint64(r.p.Calls) + 1; a.Generation != want {
		t.Errorf("publication %d carries generation %d, want %d", r.p.Calls, a.Generation, want)
	}
	d, err := r.w.load(context.Background())
	if err != nil || d.Record.Stage != codexReady || d.Record.AttemptUID != "" {
		t.Errorf("publication %d preceded the durable Ready record", r.p.Calls)
		return
	}
	if !sameCodexMaterial(codexRecord{Access: a, Refresh: d.Record.Refresh}, d.Record) {
		t.Errorf("publication %d differs from the durable Ready record", r.p.Calls)
	}
}

// next builds the replacement the server would issue now. Its ID token differs
// from its access token and from the stored one.
func (r *codexAllowanceRun) next(t *testing.T, account string) codexauth.Access {
	t.Helper()
	n := syntheticCodexAccess(t, r.w.Clock.Now(), 2, account, 10*24*time.Hour)
	n.IDToken = syntheticCodexAccess(t, r.w.Clock.Now(), 2, account, 11*24*time.Hour).IDToken
	return n
}

func codexReplyJSON(t *testing.T, members map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(members)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestCodexWorkerRefreshUsesAndLogsAllowances(t *testing.T) {
	const newRefresh = "synthetic-new-refresh-canary"
	const oldRefresh = "old-refresh-synthetic-canary" // dueCodexRecord's stored token
	for _, tc := range []struct {
		name         string
		members      func(n codexauth.Access, sent string) map[string]any
		words        string
		keepsID      bool
		keepsRefresh bool
	}{
		{name: "nothing-used", words: codexAllowancesNone, members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": newRefresh}
		}},
		{name: "standard-extras-are-not-unknown", words: codexAllowancesNone, members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": newRefresh, "token_type": "Bearer", "expires_in": 864000, "scope": "openid"}
		}},
		{name: "unknown-field", words: "unknown_field", members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": newRefresh, "synthetic_field_canary": map[string]any{"a": []int{1}}}
		}},
		{name: "token-type-not-text", words: "token_type_not_text", members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": newRefresh, "token_type": 7, "scope": "openid"}
		}},
		{name: "scope-not-text", words: "scope_not_text", members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": newRefresh, "token_type": "Bearer", "scope": []string{"synthetic-scope-canary"}}
		}},
		{name: "id-absent", words: "kept_id_token", keepsID: true, members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"access_token": n.AccessToken, "refresh_token": newRefresh}
		}},
		{name: "id-null", words: "kept_id_token", keepsID: true, members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": nil, "access_token": n.AccessToken, "refresh_token": newRefresh}
		}},
		{name: "id-empty", words: "kept_id_token", keepsID: true, members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": "", "access_token": n.AccessToken, "refresh_token": newRefresh}
		}},
		{name: "refresh-absent", words: "kept_refresh_token", keepsRefresh: true, members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken}
		}},
		{name: "refresh-null", words: "kept_refresh_token", keepsRefresh: true, members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": nil}
		}},
		{name: "refresh-empty", words: "kept_refresh_token", keepsRefresh: true, members: func(n codexauth.Access, _ string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": ""}
		}},
		{name: "refresh-same", words: "kept_refresh_token", keepsRefresh: true, members: func(n codexauth.Access, sent string) map[string]any {
			return map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": sent}
		}},
		{name: "all-five", words: "unknown_field,token_type_not_text,scope_not_text,kept_id_token,kept_refresh_token", keepsID: true, keepsRefresh: true, members: func(n codexauth.Access, sent string) map[string]any {
			return map[string]any{"access_token": n.AccessToken, "refresh_token": sent, "synthetic_field_canary": 1, "token_type": false, "scope": map[string]any{"a": 1}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, sent string) (int, string) {
				if len(run.sent) == 2 {
					// The next due refresh: a plain reply with a new refresh token.
					n := syntheticCodexAccess(t, run.w.Clock.Now(), 3, "synthetic-account", 10*24*time.Hour)
					return http.StatusOK, codexReplyJSON(t, map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": "synthetic-third-refresh-canary"})
				}
				return http.StatusOK, codexReplyJSON(t, tc.members(run.next(t, "synthetic-account"), sent))
			})
			wantID, wantRefresh := run.next(t, "synthetic-account").IDToken, newRefresh
			if tc.keepsID {
				wantID = run.record.Access.IDToken
			}
			if tc.keepsRefresh {
				wantRefresh = oldRefresh
			}
			run.p.Run = func(a codexauth.Access) error {
				run.assertPublication(t, a)
				if run.p.Calls != 1 {
					return nil
				}
				// The journal is Ready with the kept or new refresh token before
				// anything is published.
				d, err := run.w.load(context.Background())
				if err != nil || d.Record.Stage != codexReady || d.Record.Refresh.Reveal() != wantRefresh {
					t.Error("publication preceded the confirmed Ready record")
				}
				// The projection must pass the decoder agentd applies, and its
				// native file the one it writes.
				raw, err := codexauth.Encode(a, run.w.Clock.Now())
				if err != nil {
					t.Error("keeper cannot encode the replacement")
					return nil
				}
				if got, err := codexauth.Decode(raw, run.w.Clock.Now()); err != nil || got.IDToken != wantID || got.Generation != 2 {
					t.Error("agentd's decoder refused the projection or it lost the ID token")
				}
				if _, err := codexauth.NativeJSON(a, run.w.Clock.Now()); err != nil || bytes.Contains(raw, []byte("refresh_token")) {
					t.Error("native file refused or refresh token escaped")
				}
				return nil
			}
			if err := run.w.tick(context.Background()); err != nil || *run.calls != 1 || run.p.Calls != 1 || !run.w.ready.Load() || run.w.halted {
				t.Fatalf("refresh failed: err=%v calls=%d", err, *run.calls)
			}
			d, err := run.w.load(context.Background())
			if err != nil || d.Record.Stage != codexReady || d.Record.AttemptUID != "" || d.Record.Access.Generation != 2 ||
				d.Record.Refresh.Reveal() != wantRefresh || d.Record.Access.IDToken != wantID {
				t.Fatal("journal after Ready does not hold the expected material")
			}
			assertCodexRefreshOutcome(t, run.w.Outcomes, codexRefreshOK)
			assertCodexAcceptedLog(t, run.log.String(), tc.words, 1)
			if run.sent[0] != oldRefresh {
				t.Fatal("first POST did not send the stored refresh token")
			}

			// The next due refresh must work with whatever was kept.
			run.w.Clock.(*clocktesting.FakeClock).Step(9*24*time.Hour + 12*time.Hour)
			if err := run.w.tick(context.Background()); err != nil || run.p.Calls != 2 {
				t.Fatalf("second refresh failed: %v", err)
			}
			if len(run.sent) != 2 || run.sent[1] != wantRefresh {
				t.Fatal("second refresh did not send the kept refresh token")
			}
			d, err = run.w.load(context.Background())
			if err != nil || d.Record.Access.Generation != 3 || d.Record.Refresh.Reveal() != "synthetic-third-refresh-canary" {
				t.Fatal("second refresh did not reach generation 3")
			}
		})
	}
}

// assertCodexAcceptedLog: n identical lines, each with the fixed message and the
// fixed allowance words, and nothing taken from a reply or the record.
func assertCodexAcceptedLog(t *testing.T, lines, words string, n int) {
	t.Helper()
	want := fmt.Sprintf(`"level"=0 "msg"="Codex refresh accepted" "allowances"=%q`, words)
	if got := strings.Split(strings.TrimSuffix(lines, "\n"), "\n"); len(got) != n || got[0] != want {
		t.Fatalf("log = %q, want %d line(s) %q", lines, n, want)
	}
	// The message and the allowance words are the allowed text; the rest of the
	// line must hold nothing from a reply, a record or a field name.
	rest := strings.ReplaceAll(strings.ReplaceAll(lines, want, ""), "\n", "")
	for _, leak := range []string{"canary", "synthetic-account", "synthetic_field", "id_token", "access_token", "refresh_token", "eyJ", "new_field", "token_type", "scope", "expires_in"} {
		if strings.Contains(rest, leak) {
			t.Fatalf("log carries %q", leak)
		}
	}
	if rest != "" {
		t.Fatal("log carries more than the fixed line")
	}
}

func TestCodexWorkerRefusedRepliesStillEndInNeedsLogin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   func(t *testing.T, run *codexAllowanceRun) string
		reason codexRefreshOutcome
	}{
		{name: "http-400", status: 400, reason: codexRefreshHTTP400},
		{name: "http-401", status: 401, reason: codexRefreshHTTP401},
		{name: "access-absent", reason: codexRefreshMissing, body: func(t *testing.T, run *codexAllowanceRun) string {
			return codexReplyJSON(t, map[string]any{"id_token": run.next(t, "synthetic-account").IDToken, "refresh_token": "synthetic-new-canary"})
		}},
		{name: "duplicate-member", reason: codexRefreshDecode, body: func(t *testing.T, run *codexAllowanceRun) string {
			return `{"access_token":"` + run.next(t, "synthetic-account").AccessToken + `","access_token":"synthetic-other"}`
		}},
		{name: "trailing-document", reason: codexRefreshDecode, body: func(t *testing.T, run *codexAllowanceRun) string {
			return codexReplyJSON(t, map[string]any{"access_token": run.next(t, "synthetic-account").AccessToken}) + ` {}`
		}},
		{name: "wrong-type", reason: codexRefreshDecode, body: func(t *testing.T, run *codexAllowanceRun) string {
			return codexReplyJSON(t, map[string]any{"access_token": run.next(t, "synthetic-account").AccessToken, "id_token": 5})
		}},
		{name: "id-token-for-another-account", reason: codexRefreshAccount, body: func(t *testing.T, run *codexAllowanceRun) string {
			return codexReplyJSON(t, map[string]any{"id_token": run.next(t, "other-synthetic-account").IDToken, "access_token": run.next(t, "synthetic-account").AccessToken, "refresh_token": "synthetic-new-canary"})
		}},
		{name: "access-token-for-another-account", reason: codexRefreshAccount, body: func(t *testing.T, run *codexAllowanceRun) string {
			return codexReplyJSON(t, map[string]any{"access_token": run.next(t, "other-synthetic-account").AccessToken})
		}},
		// Both tokens name the other account, so the ID token's own account check
		// passes and only the comparison with the stored account refuses it.
		{name: "access-and-id-for-another-account", reason: codexRefreshAccount, body: func(t *testing.T, run *codexAllowanceRun) string {
			n := run.next(t, "other-synthetic-account")
			return codexReplyJSON(t, map[string]any{"id_token": n.IDToken, "access_token": n.AccessToken, "refresh_token": "synthetic-new-canary"})
		}},
		{name: "unreadable-supplied-id-token", reason: codexRefreshClaims, body: func(t *testing.T, run *codexAllowanceRun) string {
			return codexReplyJSON(t, map[string]any{"id_token": "synthetic-id-canary", "access_token": run.next(t, "synthetic-account").AccessToken})
		}},
		{name: "access-too-short-lived", reason: codexRefreshLifetime, body: func(t *testing.T, run *codexAllowanceRun) string {
			return codexReplyJSON(t, map[string]any{"access_token": syntheticCodexAccess(t, run.w.Clock.Now(), 2, "synthetic-account", time.Minute).AccessToken})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, _ string) (int, string) {
				if tc.status != 0 {
					return tc.status, "synthetic-provider-canary"
				}
				return http.StatusOK, tc.body(t, run)
			})
			err := run.w.tick(context.Background())
			if codexRefreshReason(err) != tc.reason || strings.Contains(err.Error(), "canary") || *run.calls != 1 || run.p.Calls != 0 || !run.w.halted {
				t.Fatalf("outcome = %q, calls = %d", codexRefreshReason(err), *run.calls)
			}
			d, err := run.w.load(context.Background())
			if err != nil || d.Record.Stage != codexNeedsLogin || !d.Record.Refresh.Empty() {
				t.Fatal("the refresh token was not erased")
			}
			// One page: the hub holds NeedsLogin, and a later tick neither
			// POSTs again nor reports another refresh outcome.
			if run.hub.Snapshot()[ProviderCodex].State != LoginNeedsLogin {
				t.Fatal("the login state is not NeedsLogin")
			}
			if later := run.w.tick(context.Background()); codexRefreshReason(later) != "" || *run.calls != 1 {
				t.Fatal("a later tick posted again or counted another outcome")
			}
			assertCodexRefreshOutcome(t, run.w.Outcomes, tc.reason)
			if strings.Contains(run.log.String(), "accepted") || strings.Contains(run.log.String(), "canary") {
				t.Fatal("a refused reply logged success or leaked")
			}
		})
	}
}

// A kept refresh token goes through intent, replacement, readback and Ready like
// a new one, and an interrupted replacement is still an unresolved intent.
func TestCodexKeptRefreshTokenCrashBoundaryIsStillRefused(t *testing.T) {
	for _, stage := range []string{codexIntent, codexReady} {
		t.Run(stage, func(t *testing.T) {
			run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, _ string) (int, string) {
				n := run.next(t, "synthetic-account")
				return http.StatusOK, codexReplyJSON(t, map[string]any{"access_token": n.AccessToken})
			})
			w := run.w
			c := &codexAmbiguousClient{Client: w.Journal.Client, Stage: stage, BlockTombstone: true}
			w.Journal.Client = c
			if w.tick(context.Background()) == nil || *run.calls != 1 || run.p.Calls != 0 {
				t.Fatal("an ambiguous replacement was accepted or published")
			}
			if w.tick(context.Background()) == nil || *run.calls != 1 {
				t.Fatal("a halted keeper retried")
			}
			c.BlockTombstone = false
			leader := &codexWorker{Journal: w.Journal, Transport: w.Transport, Publisher: run.p, Fence: w.Fence, Clock: w.Clock}
			err := leader.tick(context.Background())
			if *run.calls != 1 {
				t.Fatal("recovery repeated a POST")
			}
			if stage == codexIntent && (err == nil || run.p.Calls != 0) {
				t.Fatal("an unconfirmed replacement escaped recovery")
			}
			if stage == codexReady && (err != nil || run.p.Calls != 1) {
				t.Fatal("a confirmed replacement was refreshed again or not published")
			}
		})
	}
}

func TestCodexMergeRefreshOrderAndWords(t *testing.T) {
	old := codexRecord{Refresh: newSecretValue("old-refresh"), Access: codexauth.Access{IDToken: "old-id"}}
	id, refresh, used := codexMergeRefresh(old, codexRefreshTokens{Access: newSecretValue("a"), Refresh: newSecretValue("old-refresh"), UnknownField: true})
	if id.Reveal() != "old-id" || refresh.Reveal() != "old-refresh" || codexAllowanceWords(used) != "unknown_field,kept_id_token,kept_refresh_token" {
		t.Fatal("allowances out of order or wrong")
	}
	id, refresh, used = codexMergeRefresh(old, codexRefreshTokens{ID: newSecretValue("n-id"), Access: newSecretValue("a"), Refresh: newSecretValue("n-ref")})
	if id.Reveal() != "n-id" || refresh.Reveal() != "n-ref" || codexAllowanceWords(used) != "none" {
		t.Fatal("supplied material was not taken")
	}
}

// A reply that keeps the refresh token and adds no lifetime is refused as
// lifetime: it would bump the generation and shrink the refresh lead each time.
func TestCodexKeptRefreshTokenWithNoNewLifetimeIsRefused(t *testing.T) {
	for _, refresh := range []struct {
		name   string
		member func(sent string) map[string]any
	}{
		{"absent", func(string) map[string]any { return map[string]any{} }},
		{"null", func(string) map[string]any { return map[string]any{"refresh_token": nil} }},
		{"empty", func(string) map[string]any { return map[string]any{"refresh_token": ""} }},
		{"repeated", func(sent string) map[string]any { return map[string]any{"refresh_token": sent} }},
	} {
		for _, access := range []struct {
			name  string
			token func(t *testing.T, run *codexAllowanceRun) string
		}{
			{"same-access-token", func(_ *testing.T, run *codexAllowanceRun) string { return run.record.Access.AccessToken }},
			{"equal-expiry", func(t *testing.T, run *codexAllowanceRun) string {
				// Same expiry, so a different token needs a different signature.
				return syntheticCodexAccess(t, run.w.Clock.Now(), 2, "synthetic-account", 24*time.Hour).AccessToken + "x"
			}},
			{"earlier-expiry", func(t *testing.T, run *codexAllowanceRun) string {
				return syntheticCodexAccess(t, run.w.Clock.Now(), 2, "synthetic-account", 23*time.Hour).AccessToken
			}},
		} {
			t.Run(refresh.name+"/"+access.name, func(t *testing.T) {
				run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, sent string) (int, string) {
					members := refresh.member(sent)
					members["access_token"] = access.token(t, run)
					return http.StatusOK, codexReplyJSON(t, members)
				})
				if !run.record.Access.ExpiresAt.Equal(run.w.Clock.Now().Add(24 * time.Hour)) {
					t.Fatal("fixture expiry changed; the equal-expiry case no longer is")
				}
				err := run.w.tick(context.Background())
				if codexRefreshReason(err) != codexRefreshLifetime || *run.calls != 1 || run.p.Calls != 0 || !run.w.halted {
					t.Fatalf("outcome = %q, calls = %d", codexRefreshReason(err), *run.calls)
				}
				d, err := run.w.load(context.Background())
				if err != nil || d.Record.Stage != codexNeedsLogin || !d.Record.Refresh.Empty() {
					t.Fatal("the refresh token was not erased")
				}
				if run.hub.Snapshot()[ProviderCodex].State != LoginNeedsLogin {
					t.Fatal("the login state is not NeedsLogin")
				}
				if later := run.w.tick(context.Background()); codexRefreshReason(later) != "" || *run.calls != 1 {
					t.Fatal("a later tick posted again")
				}
				assertCodexRefreshOutcome(t, run.w.Outcomes, codexRefreshLifetime)
				if strings.Contains(run.log.String(), "accepted") {
					t.Fatal("a refused reply logged success")
				}
			})
		}
	}
}

// A newly issued refresh token is never discarded for want of lifetime: the
// reply with an equal expiry is accepted, as it was before this change.
func TestCodexNewRefreshTokenWithEqualExpiryIsAccepted(t *testing.T) {
	run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, _ string) (int, string) {
		same := syntheticCodexAccess(t, run.w.Clock.Now(), 2, "synthetic-account", 24*time.Hour).AccessToken + "x"
		return http.StatusOK, codexReplyJSON(t, map[string]any{"access_token": same, "refresh_token": "synthetic-new-refresh-canary"})
	})
	if err := run.w.tick(context.Background()); err != nil || *run.calls != 1 || run.p.Calls != 1 {
		t.Fatalf("a new refresh token was refused: %v", err)
	}
	d, err := run.w.load(context.Background())
	if err != nil || d.Record.Stage != codexReady || d.Record.Access.Generation != 2 || d.Record.Refresh.Reveal() != "synthetic-new-refresh-canary" ||
		!d.Record.Access.ExpiresAt.Equal(run.record.Access.ExpiresAt) {
		t.Fatal("the new credential was not stored")
	}
}

// Access.Validate reads only the account from an ID token, so a kept ID token
// that has expired is accepted and published.
func TestCodexKeptExpiredIDTokenIsAcceptedAndPublished(t *testing.T) {
	run := newCodexAllowanceRun(t, func(run *codexAllowanceRun, _ string) (int, string) {
		return http.StatusOK, codexReplyJSON(t, map[string]any{"access_token": run.next(t, "synthetic-account").AccessToken, "refresh_token": "synthetic-new-refresh-canary"})
	})
	expired := syntheticCodexAccess(t, run.w.Clock.Now(), 1, "synthetic-account", -48*time.Hour).IDToken
	if _, exp, err := codexauth.Claims(expired); err != nil || !exp.Before(run.w.Clock.Now()) {
		t.Fatal("fixture ID token is not expired")
	}
	run.record.Access.IDToken = expired
	saveCodexFixture(t, run.w, run.record)
	run.p.Run = func(a codexauth.Access) error {
		run.assertPublication(t, a)
		raw, err := codexauth.Encode(a, run.w.Clock.Now())
		if err != nil {
			t.Error("the keeper cannot encode the projection")
			return nil
		}
		if got, err := codexauth.Decode(raw, run.w.Clock.Now()); err != nil || got.IDToken != expired {
			t.Error("agentd's decoder refused the projection or it lost the kept ID token")
		}
		return nil
	}
	if err := run.w.tick(context.Background()); err != nil || run.p.Calls != 1 || !run.w.ready.Load() {
		t.Fatalf("an expired kept ID token was refused: %v", err)
	}
	assertCodexAcceptedLog(t, run.log.String(), "kept_id_token", 1)
}
