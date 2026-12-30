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
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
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
	c.ApprovalApp = &ApprovalAppConfig{VAPIDPublicKey: approvalPublicKey(t), Issuer: f.e.config.Verifier.issuer, Subject: "synthetic-subject"}
	on := NewAssembly(c)
	detail := AsksPath + "/" + operator.items[0].ID
	for _, path := range []string{AsksPath, detail, SessionsPath, TasksPath} {
		a, b, d := get(old, path, true), get(on, path, true), get(manifestOnly, path, true)
		onAskPage := path == detail || path == AsksPath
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
			strings.Contains(b.Body.String(), approvalPushAction) != (path == AsksPath) {
			t.Fatalf("unexpected onboarding controls for %s", path)
		}
		if !onAskPage && (b.Body.String() != a.Body.String() || b.Header().Get("Content-Security-Policy") != a.Header().Get("Content-Security-Policy")) {
			t.Fatalf("non-Ask page changed on %s", path)
		}
	}
	openList := get(on, AsksPath, true)
	if policy := openList.Header().Get("Content-Security-Policy"); !strings.Contains(policy, "connect-src 'self'") ||
		strings.Contains(policy, "unsafe-inline") || !strings.Contains(openList.Body.String(), "data-csrf=") {
		t.Fatal("notification controls did not use a narrow policy")
	}
	for _, asset := range []string{portal.ApprovalAppManifest, portal.ApprovalAppIcon, portal.ApprovalAppLargeIcon} {
		a, b := get(old, asset, false), get(on, asset, false)
		if a.Code == 200 || b.Code != 200 || b.Header().Get("Location") != "" || b.Header().Get("Set-Cookie") != "" {
			t.Fatalf("unexpected off/on or sign-in behavior for %s", asset)
		}
		if asset == portal.ApprovalAppManifest {
			var manifest map[string]any
			if json.Unmarshal(b.Body.Bytes(), &manifest) != nil || manifest["display"] != "standalone" ||
				manifest["start_url"] != AsksPath || manifest["name"] != "dev-env Approvals" ||
				strings.Contains(b.Body.String(), c.ApprovalApp.VAPIDPublicKey) {
				t.Fatal("unexpected manifest contents")
			}
		}
	}
}

func TestApprovalPushPostAuthorizationAndMixedOperator(t *testing.T) {
	f, c, _, askForm := asksFixture(t)
	const subject = "synthetic-subject"
	key := approvalPublicKey(t)
	c.ApprovalApp = &ApprovalAppConfig{VAPIDPublicKey: key, Issuer: f.e.config.Verifier.issuer, Subject: subject}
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
	other.ApprovalApp = &ApprovalAppConfig{VAPIDPublicKey: key, Issuer: c.ApprovalApp.Issuer, Subject: "another-person"}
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
		saved.Issuer != c.ApprovalApp.Issuer || saved.Subject != subject || saved.Subscription == nil {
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
	operatorStatus = http.StatusNoContent
	form.Del("endpoint")
	form.Del("p256dh")
	form.Del("auth")
	if code := send(c, request()); code != http.StatusNoContent || saved.Subscription != nil {
		t.Fatalf("removal HTTP %d or wrote another subscription", code)
	}
}
