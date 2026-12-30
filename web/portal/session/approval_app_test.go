package session

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/approvalpush"
	"github.com/thaynes43/dev-env/web/portal"
)

func approvalPublicKey(t *testing.T) string {
	t.Helper()
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes())
}

func TestApprovalAppAssetsAndPageScope(t *testing.T) {
	f, c, operator, _ := asksFixture(t)
	get := func(handler http.Handler, path string, signedIn bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := f.request(http.MethodGet, path, "")
		if !signedIn {
			r.Header.Del("Cookie")
		}
		handler.ServeHTTP(w, r)
		return w
	}
	old := NewAssembly(c)
	c.ApprovalApp = &ApprovalAppConfig{}
	manifestOnly := NewAssembly(c)
	c.ApprovalApp = &ApprovalAppConfig{VAPIDPublicKey: approvalPublicKey(t), Owner: approvalOwner(f.e.config.Verifier.issuer, "synthetic-subject")}
	on := NewAssembly(c)
	detail := AsksPath + "/" + operator.items[0].ID
	for _, path := range []string{AsksPath, OpenRequestsPath, detail, SessionsPath, TasksPath} {
		a, b, d := get(old, path, true), get(on, path, true), get(manifestOnly, path, true)
		onAskPage := path == detail || path == OpenRequestsPath
		for _, enabled := range []*httptest.ResponseRecorder{b, d} {
			body := enabled.Body.String()
			if strings.Contains(body, portal.ApprovalAppManifest) != onAskPage ||
				strings.Contains(body, portal.ApprovalAppIcon) != onAskPage ||
				strings.Contains(enabled.Header().Get("Content-Security-Policy"), "manifest-src 'self'") != onAskPage {
				t.Fatalf("manifest or icons have the wrong scope on %s", path)
			}
		}
		if strings.Contains(a.Body.String(), portal.ApprovalAppManifest) ||
			strings.Contains(d.Body.String(), approvalPushAction) ||
			strings.Contains(b.Body.String(), approvalPushAction) != (path == OpenRequestsPath) {
			t.Fatalf("unexpected onboarding controls for %s", path)
		}
		if (path == SessionsPath || path == TasksPath) && (b.Body.String() != a.Body.String() || b.Header().Get("Content-Security-Policy") != a.Header().Get("Content-Security-Policy")) {
			t.Fatalf("non-Ask page changed on %s", path)
		}
	}
	openList := get(on, OpenRequestsPath, true)
	if policy := openList.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "connect-src 'self'") ||
		strings.Contains(policy, "unsafe-inline") || !strings.Contains(openList.Body.String(), "data-csrf=") {
		t.Fatal("notification controls did not use a narrow policy")
	}
	if missing := get(old, OpenRequestsPath, true); missing.Code != http.StatusForbidden {
		t.Fatalf("disabled open requests route: HTTP %d", missing.Code)
	}
	login := get(on, OpenRequestsPath, false)
	loginQuery := url.Values{loginReturnParam: {OpenRequestsPath}}
	if login.Code != http.StatusSeeOther ||
		login.Header().Get("Location") != "/auth/login?"+loginQuery.Encode() {
		t.Fatal("open requests did not use the Ask sign-in flow")
	}
	for _, asset := range []string{portal.ApprovalAppManifest, portal.ApprovalAppIcon, portal.ApprovalAppLargeIcon} {
		a, b := get(old, asset, false), get(on, asset, false)
		if a.Code == 200 || b.Code != 200 || b.Header().Get("Location") != "" || b.Header().Get("Set-Cookie") != "" {
			t.Fatalf("unexpected off/on or sign-in behavior for %s", asset)
		}
		if asset == portal.ApprovalAppManifest {
			var manifest map[string]any
			if json.Unmarshal(b.Body.Bytes(), &manifest) != nil || manifest["display"] != "standalone" ||
				manifest["start_url"] != OpenRequestsPath || manifest["name"] != "dev-env Approvals" ||
				strings.Contains(b.Body.String(), c.ApprovalApp.VAPIDPublicKey) {
				t.Fatal("unexpected manifest contents")
			}
		}
	}
}

func TestOpenRequestsReadsOnlyOpenAndChecksLiveAccess(t *testing.T) {
	f, c, _, _ := asksFixture(t)
	c.ApprovalApp = &ApprovalAppConfig{}
	ask := syntheticAsk(f.now)
	ask.Question = `A long <script>alert("fixture")</script> question`
	newest := ask
	newest.ID, newest.Question = "ask-0123456789abcdee", "Newest request"
	newest.CreatedAt = ask.CreatedAt.Add(time.Minute)
	cases := []struct {
		name, want string
		asks       []apiv1.Ask
		status     int
		complete   bool
	}{
		{"open requests", "Newest request", []apiv1.Ask{ask, newest}, http.StatusOK, true},
		{"empty", "Nothing needs you.", nil, http.StatusOK, true},
		{"partial", "The list is incomplete. More requests may need you.", []apiv1.Ask{ask}, http.StatusOK, false},
		{"partial empty", "The list is incomplete. More requests may need you.", nil, http.StatusOK, false},
		{"unavailable", "Open requests could not be read.", nil, http.StatusServiceUnavailable, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reads := 0
			c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
				reads++
				if r.URL.Path != apiv1.PortalAsksPath || r.URL.Query().Get(apiv1.AskQueryState) != apiv1.AskStateFilterOpen {
					t.Fatal("the app read outside the open list")
				}
				if tc.status != http.StatusOK {
					return askResponse(tc.status, "{}"), nil
				}
				body, err := json.Marshal(apiv1.AskList{Asks: append([]apiv1.Ask{}, tc.asks...), Complete: tc.complete})
				if err != nil {
					t.Fatal(err)
				}
				return askResponse(http.StatusOK, string(body)), nil
			})}
			w := httptest.NewRecorder()
			NewAssembly(c).ServeHTTP(w, f.request(http.MethodGet, OpenRequestsPath, ""))
			body := w.Body.String()
			if reads != 1 || w.Code != tc.status || !strings.Contains(body, tc.want) ||
				!strings.Contains(body, `href="`+AsksPath+`">All requests and history`) {
				t.Fatalf("open list returned HTTP %d with %d reads", w.Code, reads)
			}
			if tc.name != "empty" && strings.Contains(body, "Nothing needs you.") {
				t.Fatal("an incomplete, unreadable or nonempty list looks empty")
			}
			if tc.name == "open requests" {
				escaped := strings.Index(body, "A long &lt;script&gt;")
				if escaped < 0 || strings.Contains(body, "<script>alert") ||
					strings.Index(body, "Newest request") > escaped ||
					!strings.Contains(body, `href="`+AsksPath+"/"+ask.ID+`"`) ||
					!strings.Contains(body, "synthetic-agent") || !strings.Contains(body, "Question") ||
					!strings.Contains(body, "1 hr left") {
					t.Fatal("open rows lost their ordering, escaping or metadata")
				}
			}
		})
	}
	probes := 0
	c.Authorizer = currentFixture(f, func(*http.Request) (*http.Response, error) {
		probes++
		if probes == 2 {
			return userInfoResponse(strings.Replace(currentAllow, `"portal_is_admin":true`, `"portal_is_admin":false`, 1)), nil
		}
		return userInfoResponse(currentAllow), nil
	})
	w := httptest.NewRecorder()
	NewAssembly(c).ServeHTTP(w, f.request(http.MethodGet, OpenRequestsPath, ""))
	if w.Code != http.StatusForbidden || probes != 2 || strings.Contains(w.Body.String(), "Open requests") {
		t.Fatal("the app did not recheck live access before rendering")
	}
}

func TestApprovalPushPostAuthorizationAndMixedOperator(t *testing.T) {
	f, c, _, askForm := asksFixture(t)
	const subject = "synthetic-subject"
	key := approvalPublicKey(t)
	c.ApprovalApp = &ApprovalAppConfig{VAPIDPublicKey: key, Owner: approvalOwner(f.e.config.Verifier.issuer, "synthetic-subject")}
	calls, operatorStatus := 0, http.StatusNoContent
	var saved apiv1.ApprovalPushRequest
	c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodPost || r.URL.Path != apiv1.PortalApprovalPushPath || r.URL.Host != "dev-env-operator.dev-env-system.svc.cluster.local:8443" ||
			!strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || r.GetBody != nil || r.Header.Get("Content-Type") != mediaJSON ||
			json.NewDecoder(r.Body).Decode(&saved) != nil || !saved.Valid() {
			t.Fatal("operator push binding lost")
		}
		return &http.Response{StatusCode: operatorStatus, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	form := url.Values{
		"csrf": {askForm.Get("csrf")}, "phoneId": {base64.RawURLEncoding.EncodeToString(make([]byte, 16))},
		"endpoint": {"https://web.push.apple.com/fixture"}, "p256dh": {key},
		"auth": {base64.RawURLEncoding.EncodeToString(make([]byte, 16))},
	}
	request := func() *http.Request {
		r := f.request(http.MethodPost, approvalPushAction, form.Encode())
		r.Header.Set("Origin", f.e.config.Origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		return r
	}
	send := func(conf AssemblyConfig, r *http.Request) int {
		w := httptest.NewRecorder()
		NewAssembly(conf).ServeHTTP(w, r)
		return w.Code
	}
	for _, tc := range []struct {
		name string
		edit func(*http.Request)
	}{
		{"wrong method", func(r *http.Request) { r.Method = http.MethodGet }},
		{"wrong origin", func(r *http.Request) { r.Header.Set("Origin", "https://other.example") }},
		{"no origin", func(r *http.Request) { r.Header.Del("Origin") }},
		{"duplicate origin", func(r *http.Request) { r.Header.Add("Origin", f.e.config.Origin) }},
		{"wrong type", func(r *http.Request) { r.Header.Set("Content-Type", "application/json") }},
		{"query", func(r *http.Request) { r.URL.RawQuery = "plus=1" }},
		{"empty query", func(r *http.Request) { r.URL.ForceQuery = true }},
		{"encoded path", func(r *http.Request) { r.URL.RawPath = AsksPath + "/%6eotifications" }},
		{"no session", func(r *http.Request) { r.Header.Del("Cookie") }},
		{"bad CSRF", func(r *http.Request) {
			r.Body = io.NopCloser(strings.NewReader(strings.Replace(form.Encode(), askForm.Get("csrf"), "invalid", 1)))
		}},
		{"duplicate CSRF", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(form.Encode() + "&csrf=duplicate")) }},
		{"client identity", func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader(form.Encode() + "&issuer=untrusted")) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := request()
			tc.edit(r)
			if code := send(c, r); code < 400 || calls != 0 {
				t.Fatalf("request reached the operator or returned HTTP %d", code)
			}
		})
	}
	off := c
	off.ApprovalApp = nil
	if code := send(off, request()); code < 400 || calls != 0 {
		t.Fatal("the home portal route was not absent by default")
	}
	other := c
	other.ApprovalApp = &ApprovalAppConfig{VAPIDPublicKey: key, Owner: approvalOwner(c.ApprovalApp.Owner.Issuer, "another-person")}
	if code := send(other, request()); code != http.StatusForbidden || calls != 0 {
		t.Fatal("unexpected person could set notifications")
	}
	for _, denyAt := range []int{1, 2} {
		probes := 0
		limited := c
		limited.Authorizer = currentFixture(f, func(*http.Request) (*http.Response, error) {
			probes++
			if probes >= denyAt {
				return userInfoResponse(strings.Replace(currentAllow, `"portal_is_admin":true`, `"portal_is_admin":false`, 1)), nil
			}
			return userInfoResponse(currentAllow), nil
		})
		if code := send(limited, request()); code != http.StatusForbidden || calls != 0 {
			t.Fatal("removed access reached operator")
		}
	}
	if code := send(c, request()); code != http.StatusNoContent || calls != 1 ||
		saved.Issuer != c.ApprovalApp.Owner.Issuer || saved.Subject != subject || saved.Subscription == nil {
		t.Fatalf("signup HTTP %d or wrong actor", code)
	}
	operatorStatus = http.StatusNotFound
	if code := send(c, request()); code != http.StatusServiceUnavailable {
		t.Fatalf("old operator HTTP %d", code)
	}
	operatorStatus = http.StatusConflict
	if code := send(c, request()); code != http.StatusConflict {
		t.Fatalf("full operator HTTP %d", code)
	}
	operatorStatus = http.StatusGone
	if code := send(c, request()); code != http.StatusGone {
		t.Fatalf("gone subscription HTTP %d", code)
	}
	operatorStatus = http.StatusNoContent
	form.Del("endpoint")
	form.Del("p256dh")
	form.Del("auth")
	if code := send(c, request()); code != http.StatusNoContent || saved.Subscription != nil {
		t.Fatalf("removal HTTP %d or wrote another subscription", code)
	}
}

func approvalOwner(issuer, subject string) approvalpush.Principal {
	return approvalpush.Principal{Issuer: issuer, SubjectSHA256: approvalpush.SubjectSHA256(subject)}
}

func TestApprovalAppMountedConfiguration(t *testing.T) {
	key := approvalPublicKey(t)
	digest := approvalpush.SubjectSHA256("synthetic-subject")
	full := func(issuer, name, value string) string {
		return `{"enabled":true,"vapidPublicKey":"` + key + `","issuer":"` + issuer + `","` + name + `":"` + value + `"}`
	}
	const issuer = "https://issuer.example/"
	for _, tc := range []struct {
		name, file   string
		on, push, ok bool
	}{
		{"absent", "", false, false, true},
		{"off", `{"enabled":false}`, false, false, true},
		{"list only", `{"enabled":true}`, true, false, true},
		{"push", full(issuer, "subjectSha256", digest), true, true, true},
		{"plain subject", full(issuer, "subject", "synthetic-subject"), false, false, false},
		{"subject in the digest", full(issuer, "subjectSha256", "synthetic-subject"), false, false, false},
		{"upper-case digest", full(issuer, "subjectSha256", strings.ToUpper(digest)), false, false, false},
		{"plain issuer", full("http://issuer.example/", "subjectSha256", digest), false, false, false},
		{"no owner", `{"enabled":true,"vapidPublicKey":"` + key + `"}`, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.file != "" {
				if err := os.MkdirAll(filepath.Join(root, "config"), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "config", "approval-app.json"), []byte(tc.file), 0600); err != nil {
					t.Fatal(err)
				}
			}
			app, err := optionalApprovalApp(root, &AsksSource{})
			if (err == nil) != tc.ok || (app != nil) != tc.on ||
				app.canSubscribe(portal.Principal{Issuer: issuer, Subject: "synthetic-subject"}) != tc.push ||
				app.canSubscribe(portal.Principal{Issuer: issuer, Subject: digest}) {
				t.Fatalf("app on = %t, error = %v", app != nil, err)
			}
		})
	}
}
