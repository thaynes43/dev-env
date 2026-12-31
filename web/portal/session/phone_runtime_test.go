package session

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestPhoneBootstrapRenewsBrowserCookie(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	h := &phoneHTTP{gate: phoneGate{store: phoneStore{db: &PostgresStore{
		now: func() time.Time { return now },
	}}}}
	bootstrap := func(values ...string) *http.Cookie {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, testPhoneOrigin+"/auth/bootstrap", nil)
		for _, value := range values {
			r.AddCookie(&http.Cookie{Name: phoneBrowserCookie, Value: value})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		browser := findCookie(t, w, phoneBrowserCookie)
		var body map[string]string
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || body["csrf"] != browser.Value ||
			!browser.Expires.Equal(now.Add(phoneSessionTTL)) || browser.MaxAge != int(phoneSessionTTL/time.Second) ||
			!browser.HttpOnly || !browser.Secure || browser.SameSite != http.SameSiteLaxMode || browser.Path != "/" {
			t.Fatal("bootstrap must set a protected browser cookie and return its value as the CSRF token")
		}
		return browser
	}
	first := bootstrap()
	now = now.Add(time.Minute)
	if renewed := bootstrap(first.Value); renewed.Value != first.Value || !renewed.Expires.After(first.Expires) {
		t.Fatal("a second bootstrap must renew expiry without changing the browser handle")
	}
	if renewed := bootstrap("malformed"); renewed.Value == "malformed" {
		t.Fatal("bootstrap kept a malformed browser handle")
	}
	if renewed := bootstrap(first.Value, first.Value); renewed.Value == first.Value {
		t.Fatal("bootstrap kept an ambiguous browser handle")
	}
}

func TestPhonePrivateModeRoutesAndConfig(t *testing.T) {
	root := t.TempDir()
	absent := filepath.Join(t.TempDir(), "installed-mode")
	write := func(name string, data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal("write disposable mode configuration")
		}
	}
	appCert, key := selfSigned(t, testPhoneRP)
	_, issuerCA := mintNamed(t, "identity.approval.test")
	_, operatorCA := mintNamed(t, "operator.approval.test")
	_, dbCA := mintNamed(t, "localhost")
	config := phoneRuntimeConfig{
		Origin: testPhoneOrigin, Issuer: testPhoneIssuer, Subject: testPhoneSubject, ClientID: "synthetic-approval-client",
		OperatorOrigin: "https://operator.approval.test:9445", DatabasePort: 15434,
	}
	valid, err := json.Marshal(config)
	if err != nil {
		t.Fatal("marshal disposable mode configuration")
	}
	for name, content := range map[string][]byte{
		"config.json": valid, "tls.crt": appCert, "tls.key": key, "db-ca.crt": dbCA,
		"operator-ca.crt": operatorCA, "issuer-ca.crt": issuerCA,
		"oidc-secret": []byte("synthetic-private-canary"), "db-password": []byte("synthetic-password-canary"),
		"phone-key": []byte(base64.StdEncoding.EncodeToString(make([]byte, 32))), "phone-generation": []byte(strings.Repeat("p", 32)),
		"operator-token": []byte(fixtureOperatorToken(apiv1.TokenAudience, time.Now().Add(time.Hour))),
	} {
		write(name, content)
	}
	rt, err := loadPhoneRuntime(context.Background(), privatePhoneMode, root, absent)
	if err != nil {
		t.Fatal("validated disposable private config was refused")
	}
	defer rt.store.Close()
	defer rt.phone.gate.store.removalPool.Close()
	request := func(method, path, origin, host string, forwarded bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, origin+path, nil)
		if host != "" {
			r.Host = host
		}
		if forwarded {
			r.Header.Set("X-Forwarded-User", "synthetic")
		}
		w := httptest.NewRecorder()
		rt.handler.ServeHTTP(w, r)
		if w.Header().Get("Strict-Transport-Security") != "max-age=31536000" ||
			w.Header().Get("Cross-Origin-Opener-Policy") != "same-origin" {
			t.Errorf("%s %s (HTTP %d) lacks the private response headers", method, path, w.Code)
		}
		return w
	}
	if w := request("GET", "/auth/bootstrap", testPhoneOrigin, "", false); w.Code != http.StatusOK ||
		w.Header().Get("Cache-Control") != "no-store, no-transform" || w.Header().Get("Content-Security-Policy") != authPolicy ||
		w.Header().Get("Referrer-Policy") != "same-origin" || w.Header().Get("X-Frame-Options") != "DENY" ||
		w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("private mode did not apply the existing authentication headers")
	}
	if request("GET", "/readyz", testPhoneOrigin, "", false).Code != http.StatusOK ||
		request("GET", "/phone/app.js", testPhoneOrigin, "", false).Code != http.StatusOK ||
		request("PATCH", "/auth/bootstrap", testPhoneOrigin, "", false).Code != http.StatusMethodNotAllowed {
		t.Fatal("expected private readiness, asset and method responses")
	}
	for _, path := range []string{
		SessionsPath, AsksPath + "/ask-1111111111111111/answer/", AsksPath + "/%61sk-1111111111111111",
		AsksPath + "/ask-1111111111111111?x=y", "/phone/open/finish?", "/phone/setup/extra", "/assets/app.js", "/",
	} {
		if w := request("GET", path, testPhoneOrigin, "", false); w.Code != http.StatusNotFound {
			t.Errorf("private mode serves a path outside its allowlist, %s (%d)", path, w.Code)
		}
	}
	if request("GET", "/auth/bootstrap", "http:"+strings.TrimPrefix(testPhoneOrigin, "https:"), "", false).Code != http.StatusServiceUnavailable ||
		request("GET", "/auth/bootstrap", testPhoneOrigin, "other.approval.test:9443", false).Code != http.StatusServiceUnavailable ||
		request("GET", "/auth/bootstrap", testPhoneOrigin, "", true).Code != http.StatusForbidden {
		t.Fatal("TLS, exact host or forwarded identity stopped being required")
	}
	if _, err := loadPhoneRuntime(context.Background(), privatePhoneMode, root, t.TempDir()); err == nil {
		t.Fatal("private mode accepted an installed portal mount")
	}
	config.OperatorOrigin = "https://operator.dev-env.svc:8443"
	bad, _ := json.Marshal(config)
	write("config.json", bad)
	if _, err := loadPhoneRuntime(context.Background(), privatePhoneMode, root, absent); err == nil {
		t.Fatal("private mode accepted a real service destination")
	}
	write("config.json", []byte(strings.TrimSuffix(string(valid), "}")+`,"enableLaunch":true}`))
	if _, err := loadPhoneRuntime(context.Background(), privatePhoneMode, root, absent); err == nil {
		t.Fatal("private mode accepted a second feature's configuration field")
	}
	write("config.json", valid)
	write("pages-enabled", []byte("true"))
	if _, err := loadPhoneRuntime(context.Background(), privatePhoneMode, root, absent); err == nil {
		t.Fatal("private mode accepted a second feature's mount")
	}
}

func TestPhoneRoutesAbsentFromInstalledMode(t *testing.T) {
	rt, err := LoadProduction(writeRuntimeDir(t, "SYNTHETIC-PASSWORD-CANARY"))
	if err != nil {
		t.Fatal("installed runtime fixture failed")
	}
	defer rt.Close()
	ask := AsksPath + "/ask-1111111111111111"
	for _, route := range []struct{ method, path, unregistered string }{
		{"GET", "/auth/bootstrap", "/auth/unregistered"},
		{"GET", "/phone/setup", "/phone/unregistered"},
		{"POST", "/phone/setup/begin", "/phone/setup/unregistered"},
		{"POST", "/phone/setup/finish", "/phone/setup/unregistered"},
		{"POST", "/phone/open/begin", "/phone/open/unregistered"},
		{"POST", "/phone/open/finish", "/phone/open/unregistered"},
		{"POST", "/phone/remove", "/phone/unregistered"},
		{"POST", ask + "/challenge", ask + "/unregistered"},
	} {
		// Compare with each installed router's actual missing-path response.
		// An unsupported method also detects a registered private route
		// without relying on whether access to its intended method succeeds.
		for _, method := range []string{route.method, http.MethodPatch} {
			request := func(path string) *httptest.ResponseRecorder {
				r := portalRequest(method, path, "")
				r.Header.Set("Origin", productionOrigin)
				r.Header.Set(phoneCSRFHeader, strings.Repeat("c", 43))
				w := httptest.NewRecorder()
				rt.Handler.ServeHTTP(w, r)
				if w.Header().Get("Strict-Transport-Security") != "" || w.Header().Get("Cross-Origin-Opener-Policy") != "" {
					t.Fatal("private response headers appeared on the installed portal")
				}
				return w
			}
			missing, got := request(route.unregistered), request(route.path)
			if got.Code != missing.Code || got.Body.String() != missing.Body.String() ||
				!reflect.DeepEqual(got.Header(), missing.Header()) {
				t.Fatalf("%s %s differs from an unregistered route, status=%d want=%d", method, route.path, got.Code, missing.Code)
			}
			if len(got.Result().Cookies()) != 0 {
				t.Fatal("unknown route set a cookie in installed mode")
			}
		}
	}
}

func TestPhoneRemovalRetryBackoff(t *testing.T) {
	var attempt phoneRemovalAttempt
	now := time.Now()
	for _, delay := range []time.Duration{5, 10, 20, 40, 80, 160, 300, 300} {
		attempt = attempt.retryAt(now)
		if attempt.delay != delay*time.Second || attempt.due.Sub(now) != attempt.delay {
			t.Fatalf("wrong retry delay at %v", delay*time.Second)
		}
		now = attempt.due
	}
}
