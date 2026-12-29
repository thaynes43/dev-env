package session

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"

	"github.com/thaynes43/dev-env/web/portal"
)

// Inert stores exist only in tests. This is not a production persistence or
// multi-replica revocation claim.
type memoryStore struct {
	mu          sync.Mutex
	logins      map[Handle]Login
	sessions    map[Handle]Record
	fail        bool
	failRevoke  bool
	revocations int
	puts        int
}

func (s *memoryStore) PutLogin(_ context.Context, h Handle, v Login) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return errors.New("SECRET-STORE-CANARY")
	}
	s.logins[h] = v
	return nil
}
func (s *memoryStore) TakeLogin(_ context.Context, h Handle, state string, now time.Time) (Login, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return Login{}, portal.ErrUnavailable
	}
	v, ok := s.logins[h]
	if !ok || subtle.ConstantTimeCompare([]byte(v.State), []byte(state)) != 1 {
		return Login{}, portal.ErrDenied
	}
	delete(s.logins, h)
	if !now.Before(v.ExpiresAt) {
		return Login{ReturnTarget: v.ReturnTarget}, portal.ErrDenied
	}
	return v, nil
}
func (s *memoryStore) PutSession(_ context.Context, h Handle, v Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return errors.New("SECRET-STORE-CANARY")
	}
	s.sessions[h] = v
	s.puts++
	return nil
}
func (s *memoryStore) GetSession(_ context.Context, h Handle) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fail {
		return Record{}, errors.New("SECRET-STORE-CANARY")
	}
	v, ok := s.sessions[h]
	if !ok {
		return Record{}, portal.ErrDenied
	}
	return v, nil
}
func (s *memoryStore) RevokeSession(_ context.Context, h Handle) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revocations++
	if s.fail || s.failRevoke {
		return errors.New("SECRET-STORE-CANARY")
	}
	delete(s.sessions, h)
	return nil
}

type tripFunc func(*http.Request) (*http.Response, error)

func (f tripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type authFixture struct {
	e                *Engine
	store            *memoryStore
	now              time.Time
	nonce, challenge string
	subject          string
	accessTokenTTL   time.Duration
	exchanges        int
	exchangeFailure  bool
	exchangeAdvance  time.Duration
	callback         *http.Request
	session          *http.Cookie
}

func setupAuth(t *testing.T) *authFixture {
	t.Helper()
	f := &authFixture{now: time.Date(2026, 10, 23, 16, 0, 0, 0, time.UTC), store: &memoryStore{logins: map[Handle]Login{}, sessions: map[Handle]Record{}}}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	v, err := NewTokenVerifier(VerifierConfig{Issuer: "https://issuer.example/portal/", ClientID: "synthetic-client", Algorithms: []string{oidc.ES256}, Keys: &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, Now: func() time.Time { return f.now }})
	if err != nil {
		t.Fatal(err)
	}
	client, err := NewIssuerHTTPClient(v.issuer, map[string]string{"https://issuer.example/application/o/token/": "POST"}, tripFunc(func(r *http.Request) (*http.Response, error) {
		f.exchanges++
		if f.exchangeFailure {
			return nil, errors.New("SECRET-PROVIDER-CANARY")
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		verifier := r.PostForm.Get("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge || r.PostForm.Get("code") != "synthetic-code" || r.PostForm.Get("grant_type") != "authorization_code" || r.PostForm.Get("redirect_uri") != "https://portal.example/auth/callback" {
			t.Fatal("code/PKCE/callback binding missing")
		}
		id, syntheticCredential, ok := r.BasicAuth()
		if !ok || id != "synthetic-client" || syntheticCredential != "fixture-only-not-a-credential" {
			t.Fatal("confidential client authentication missing")
		}
		subject := f.subject
		if subject == "" {
			subject = "synthetic-subject"
		}
		claims := map[string]any{"iss": v.issuer, "aud": "synthetic-client", "sub": subject, "nonce": f.nonce, "iat": f.now.Unix(), "exp": f.now.Add(time.Hour).Unix()}
		idToken := signedFixture(t, key, jose.ES256, claims)
		accessToken := idToken
		if f.accessTokenTTL > 0 {
			claims["exp"] = f.now.Add(f.accessTokenTTL).Unix()
			accessToken = signedFixture(t, key, jose.ES256, claims)
		}
		body, err := json.Marshal(map[string]any{"id_token": idToken, "access_token": accessToken, "token_type": "Bearer", "expires_in": 3600})
		if err != nil {
			t.Fatal(err)
		}
		if f.exchangeAdvance != 0 {
			f.now = f.now.Add(f.exchangeAdvance)
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	}), time.Second, 64*1024)
	if err != nil {
		t.Fatal(err)
	}
	codes, err := NewCodeClient(CodeConfig{Issuer: v.issuer, ClientID: "synthetic-client", ClientSecret: "fixture-only-not-a-credential", Callback: "https://portal.example/auth/callback", AuthorizationURL: "https://issuer.example/authorize", TokenURL: "https://issuer.example/application/o/token/", AuthStyle: oauth2.AuthStyleInHeader, HTTPClient: client})
	if err != nil {
		t.Fatal(err)
	}
	f.e, err = New(Config{Origin: "https://portal.example", Callback: "https://portal.example/auth/callback", LoginTTL: time.Minute, IdleTTL: 2 * time.Minute, AbsoluteTTL: time.Hour, Now: func() time.Time { return f.now }, Store: f.store, Codes: codes, Verifier: v})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *authFixture) begin(t *testing.T) *http.Cookie {
	t.Helper()
	return f.beginAt(t, f.e, "/auth/login")
}

func (f *authFixture) beginAt(t *testing.T, handler http.Handler, path string) *http.Cookie {
	t.Helper()
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://portal.example"+path, nil))
	if w.Code != 303 {
		t.Fatalf("login start %d", w.Code)
	}
	destination, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	q := destination.Query()
	f.nonce = q.Get("nonce")
	f.challenge = q.Get("code_challenge")
	if q.Get("scope") != "openid profile" || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || strings.Contains(destination.String(), "fixture-only-not-a-credential") {
		t.Fatal("unsafe authorization request")
	}
	pending := findCookie(t, w, loginCookie)
	f.callback = httptest.NewRequest("GET", "https://portal.example/auth/callback?"+url.Values{"code": []string{"synthetic-code"}, "state": q["state"]}.Encode(), nil)
	f.callback.AddCookie(pending)
	return pending
}

func findCookie(t *testing.T, w *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == name {
			if !cookie.Secure || !cookie.HttpOnly || cookie.Path != "/" || cookie.Domain != "" || cookie.SameSite != http.SameSiteLaxMode {
				t.Fatal("unsafe cookie flags")
			}
			return cookie
		}
	}
	t.Fatalf("missing %s cookie", name)
	return nil
}

func (f *authFixture) login(t *testing.T) {
	t.Helper()
	f.begin(t)
	w := httptest.NewRecorder()
	f.e.ServeHTTP(w, f.callback)
	if w.Code != 303 {
		t.Fatalf("callback status %d: %s", w.Code, w.Body.String())
	}
	f.session = findCookie(t, w, sessionCookie)
}

func (f *authFixture) request(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, "https://portal.example"+path, strings.NewReader(body))
	if f.session != nil {
		r.AddCookie(f.session)
	}
	return r
}

func TestConfidentialLoginCookieAndReplay(t *testing.T) {
	f := setupAuth(t)
	target := AsksPath + "?ask=ask-0123456789abcdef"
	pending := f.beginAt(t, f.e, "/auth/login?"+url.Values{"return": {target}}.Encode())
	forgedSession := strings.Repeat("x", 43)
	f.callback.AddCookie(&http.Cookie{Name: sessionCookie, Value: forgedSession})
	w := httptest.NewRecorder()
	f.e.ServeHTTP(w, f.callback)
	if w.Code != 303 || w.Header().Get("Location") != target || f.exchanges != 1 {
		t.Fatal("login failed")
	}
	f.session = findCookie(t, w, sessionCookie)
	if f.session.Value == pending.Value || f.session.Value == forgedSession {
		t.Fatal("login handle became session")
	}
	principal, err := f.e.Authenticate(f.request("GET", "/portal/projects/dev-env/environments/internal/attention", ""))
	if err != nil || principal.Subject != "synthetic-subject" {
		t.Fatal("stored session refused")
	}
	w = httptest.NewRecorder()
	f.e.ServeHTTP(w, f.callback)
	assertCallbackRetry(t, w, http.StatusForbidden, AsksPath, f.callback)
	if f.exchanges != 1 || f.store.puts != 1 || strings.Contains(w.Body.String(), "synthetic-subject") {
		t.Fatal("callback replay accepted or leaked")
	}
}

func assertCallbackRetry(t *testing.T, w *httptest.ResponseRecorder, status int, target string, callback *http.Request) {
	t.Helper()
	body := w.Body.String()
	if w.Code != status || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("retry status %d or unexpected Location/Set-Cookie; want %d", w.Code, status)
	}
	if !strings.Contains(body, "Sign-in did not finish") || !strings.Contains(body, "Nothing was approved or changed.") ||
		strings.Count(body, "<a ") != 1 || !strings.Contains(body, `href="`+html.EscapeString(target)+`" rel="noreferrer">Start again</a>`) ||
		strings.Contains(body, "<script") {
		t.Fatal("missing static retry page or incorrect retry link")
	}
	_, afterStyleTag, hasStyle := strings.Cut(body, "<style>")
	style, _, closesStyle := strings.Cut(afterStyleTag, "</style>")
	if !hasStyle || !closesStyle || style == "" || strings.Count(body, "<style") != 1 {
		t.Fatal("retry page must contain exactly one stylesheet")
	}
	digest := sha256.Sum256([]byte(style))
	styleHash := "'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
	for _, value := range []string{callback.URL.Query().Get("code"), callback.URL.Query().Get("state"), "SECRET-PROVIDER-CANARY", "unrelated.example"} {
		if value != "" && strings.Contains(body, value) {
			t.Fatal("retry page exposed callback input or internal data")
		}
	}
	for name, value := range map[string]string{
		"Content-Type":            "text/html; charset=utf-8",
		"Cache-Control":           "no-store",
		"Referrer-Policy":         "same-origin",
		"X-Content-Type-Options":  "nosniff",
		"X-Frame-Options":         "DENY",
		"Content-Security-Policy": "default-src 'none'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'; style-src " + styleHash,
	} {
		if w.Header().Get(name) != value {
			t.Fatalf("retry page had unexpected %s", name)
		}
	}
}

func TestLoginReturnTargetAllowlist(t *testing.T) {
	fullCursor := AsksPath + "?cursor=" + strings.Repeat("%2f", 1024)
	encodedCursor := AsksPath + "?cursor=page%20%E2%80%A8%26next"
	for _, tc := range []struct{ name, target, want string }{
		{name: "missing"},
		{name: "sessions", target: SessionsPath, want: SessionsPath},
		{name: "asks", target: AsksPath, want: AsksPath},
		{name: "full cursor", target: fullCursor, want: fullCursor},
		{name: "percent-encoded cursor", target: encodedCursor, want: encodedCursor},
		{name: "absolute same origin", target: "https://portal.example" + AsksPath},
		{name: "scheme relative", target: "//portal.example" + AsksPath},
		{name: "other host", target: "https://unrelated.example" + AsksPath},
		{name: "backslash", target: `/\unrelated.example` + AsksPath},
		{name: "encoded backslash", target: AsksPath + "?cursor=page%5Cnext"},
		{name: "encoded slash", target: "/%70ortal%2fprojects/dev-env/environments/internal/asks"},
		{name: "encoded traversal", target: AsksPath + "/%2e%2e/asks"},
		{name: "traversal", target: AsksPath + "/../asks"},
		{name: "raw space", target: AsksPath + "?cursor=page next"},
		{name: "raw Unicode line separator", target: AsksPath + "?cursor=page\u2028next"},
		{name: "raw Unicode direction override", target: AsksPath + "?cursor=page\u202enext"},
		{name: "control character", target: AsksPath + "?cursor=page\tnext"},
		{name: "encoded control character", target: AsksPath + "?cursor=page%09next"},
		{name: "fragment", target: AsksPath + "#"},
		{name: "overlong", target: AsksPath + "?cursor=page" + strings.Repeat("&", 4096)},
		{name: "non-asks path", target: TasksPath},
		{name: "ask answer route", target: AsksPath + "/answer"},
		{name: "extra query key", target: AsksPath + "?other=value"},
		{name: "empty leading query part", target: AsksPath + "?&cursor=page"},
		{name: "empty middle query part", target: AsksPath + "?cursor=page&&ask=ask-0123456789abcdef"},
		{name: "empty trailing query part", target: AsksPath + "?cursor=page&"},
		{name: "only empty query parts", target: AsksPath + "?&"},
		{name: "duplicate ask", target: AsksPath + "?ask=ask-0123456789abcdef&ask=ask-aaaaaaaaaaaaaaaa"},
		{name: "malformed escape", target: AsksPath + "?cursor=%zz"},
		{name: "sessions query", target: SessionsPath + "?cursor=page"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupAuth(t)
			f.beginAt(t, f.e, "/auth/login?"+url.Values{"return": {tc.target}}.Encode())
			for _, login := range f.store.logins {
				if login.ReturnTarget != tc.want {
					t.Fatal("unexpected return target in pending login")
				}
			}
			want := tc.want
			if want == "" {
				want = SessionsPath
			}
			w := httptest.NewRecorder()
			f.e.ServeHTTP(w, f.callback)
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != want {
				t.Fatalf("callback status %d or unexpected destination", w.Code)
			}
		})
	}
}

func TestLoginCallbackRejectsUnvalidatedStoredReturnTarget(t *testing.T) {
	for _, tc := range []struct{ name, target string }{
		{name: "absolute", target: "https://unrelated.example/"},
		{name: "scheme relative", target: "//x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupAuth(t)
			handle, key, err := randomHandle()
			if err != nil {
				t.Fatal(err)
			}
			login := Login{
				State:        strings.Repeat("s", 43),
				Nonce:        strings.Repeat("n", 43),
				Verifier:     strings.Repeat("v", 43),
				ExpiresAt:    f.now.Add(time.Minute),
				ReturnTarget: tc.target,
			}
			f.nonce = login.Nonce
			challenge := sha256.Sum256([]byte(login.Verifier))
			f.challenge = base64.RawURLEncoding.EncodeToString(challenge[:])
			q := url.Values{"code": {"synthetic-code"}, "state": {login.State}}
			r := f.request(http.MethodGet, "/auth/callback?"+q.Encode(), "")
			r.AddCookie(&http.Cookie{Name: loginCookie, Value: handle})
			if err := f.store.PutLogin(r.Context(), key, login); err != nil {
				t.Fatal(err)
			}

			w := httptest.NewRecorder()
			f.e.ServeHTTP(w, r)
			if location := w.Header().Get("Location"); w.Code != http.StatusSeeOther || location != SessionsPath {
				t.Fatalf("callback status %d, Location %q; want %d, %q", w.Code, location, http.StatusSeeOther, SessionsPath)
			}
		})
	}
}

func TestStateExpiryAndFailedExchangeDoNotReplay(t *testing.T) {
	for _, mode := range []string{"wrong-state", "expired-state", "expired-and-cleaned-up", "expired-with-hostile-target", "failed-exchange", "expired-during-exchange"} {
		t.Run(mode, func(t *testing.T) {
			f := setupAuth(t)
			target := AsksPath + "?cursor=page%2f%2b%2e&ask=ask-0123456789abcdef"
			pending := f.beginAt(t, f.e, "/auth/login?"+url.Values{"return": {target}}.Encode())
			if pending.MaxAge != 600 || !pending.Expires.Equal(f.now.Add(10*time.Minute)) {
				t.Fatalf("pending cookie must last 10 minutes, got Max-Age %d and Expires %v", pending.MaxAge, pending.Expires)
			}
			loginKey := sha256.Sum256([]byte(pending.Value))
			if expiry := f.store.logins[loginKey].ExpiresAt; !expiry.Equal(f.now.Add(time.Minute)) {
				t.Fatalf("pending server record must expire after one minute, got ExpiresAt %v", expiry)
			}
			wantStatus, wantTarget, wantExchanges := http.StatusForbidden, target, 0
			if mode == "wrong-state" {
				q := f.callback.URL.Query()
				q.Set("state", strings.Repeat("x", 43))
				f.callback.URL.RawQuery = q.Encode()
				wantTarget = AsksPath
			}
			if mode == "expired-state" || mode == "expired-and-cleaned-up" || mode == "expired-with-hostile-target" {
				f.now = f.now.Add(time.Minute)
			}
			if mode == "expired-and-cleaned-up" {
				delete(f.store.logins, loginKey)
				wantTarget = AsksPath
			}
			if mode == "expired-with-hostile-target" {
				for key, login := range f.store.logins {
					login.ReturnTarget = `https://unrelated.example/?x="><script>`
					f.store.logins[key] = login
				}
				wantTarget = AsksPath
			}
			if mode == "failed-exchange" {
				f.exchangeFailure = true
				wantStatus, wantExchanges = http.StatusServiceUnavailable, 1
			}
			if mode == "expired-during-exchange" {
				f.exchangeAdvance = time.Minute
				wantExchanges = 1
			}
			w := httptest.NewRecorder()
			f.e.ServeHTTP(w, f.callback)
			assertCallbackRetry(t, w, wantStatus, wantTarget, f.callback)
			if f.store.puts != 0 || f.exchanges != wantExchanges {
				t.Fatal("failed transaction created a session or unexpectedly reached the provider")
			}
			if mode != "wrong-state" {
				f.exchangeFailure = false
				w = httptest.NewRecorder()
				f.e.ServeHTTP(w, f.callback)
				assertCallbackRetry(t, w, http.StatusForbidden, AsksPath, f.callback)
				if f.store.puts != 0 || f.exchanges != wantExchanges {
					t.Fatal("failed transaction replayed")
				}
			}
		})
	}
}

func TestCallbackRejectsMalformedParametersAndLoginCookies(t *testing.T) {
	for _, mode := range []string{"provider-denied", "missing-code", "missing-state", "duplicate-code", "duplicate-state", "extra-iss", "extra-session-state", "extra-return", "oversized-code", "malformed-query", "missing-cookie", "duplicate-cookie", "empty-duplicate-cookie"} {
		t.Run(mode, func(t *testing.T) {
			f := setupAuth(t)
			target := AsksPath + "?ask=ask-0123456789abcdef"
			pending := f.beginAt(t, f.e, "/auth/login?"+url.Values{"return": {target}}.Encode())
			r := f.callback
			r.Header.Set("Referer", "https://unrelated.example/")
			q := r.URL.Query()
			switch mode {
			case "provider-denied":
				q.Del("code")
				q.Set("error", "access_denied")
				q.Set("error_description", "https://unrelated.example/")
			case "missing-code":
				q.Del("code")
			case "missing-state":
				q.Del("state")
			case "duplicate-code":
				q.Add("code", "synthetic-code")
			case "duplicate-state":
				q.Add("state", q.Get("state"))
			case "extra-iss":
				q.Set("iss", f.e.config.Verifier.issuer)
			case "extra-session-state":
				q.Set("session_state", "synthetic")
			case "extra-return":
				q.Set("return", "https://unrelated.example/")
			case "oversized-code":
				q.Set("code", strings.Repeat("x", 4097))
			case "missing-cookie":
				r.Header.Del("Cookie")
			case "duplicate-cookie":
				r.AddCookie(pending)
			case "empty-duplicate-cookie":
				r.Header.Set("Cookie", loginCookie+"=; "+loginCookie+"="+pending.Value)
			}
			r.URL.RawQuery = q.Encode()
			if mode == "malformed-query" {
				r.URL.RawQuery = "code=%ZZ&state=" + q.Get("state")
			}
			w := httptest.NewRecorder()
			f.e.ServeHTTP(w, r)
			switch mode {
			case "missing-state", "duplicate-state", "malformed-query", "missing-cookie", "duplicate-cookie", "empty-duplicate-cookie":
				target = AsksPath
			}
			assertCallbackRetry(t, w, http.StatusForbidden, target, r)
			if f.exchanges != 0 || f.store.puts != 0 {
				t.Fatal("invalid callback reached exchange or leaked success/data")
			}
		})
	}
}

func TestBackToBackTabsKeepStateBoundToLatestBrowserCookie(t *testing.T) {
	f := setupAuth(t)
	f.begin(t)
	firstQuery := f.callback.URL.RawQuery
	latestCookie := f.begin(t)
	latestCallback := f.callback
	// The browser now carries the second login cookie. A callback from the
	// earlier tab must not consume the second tab's transaction.
	wrongTab := httptest.NewRequest("GET", "https://portal.example/auth/callback?"+firstQuery, nil)
	wrongTab.AddCookie(latestCookie)
	w := httptest.NewRecorder()
	f.e.ServeHTTP(w, wrongTab)
	if w.Code != 403 || f.exchanges != 0 {
		t.Fatal("cross-tab state mismatch accepted")
	}
	w = httptest.NewRecorder()
	f.e.ServeHTTP(w, latestCallback)
	if w.Code != 303 || f.exchanges != 1 || f.store.puts != 1 {
		t.Fatal("wrong-state attempt consumed the current transaction")
	}
	_ = findCookie(t, w, sessionCookie)
}

type alteredCodes struct {
	CodeClient
	mode string
}

func (c alteredCodes) AuthorizationURL(state, nonce, verifier string) (string, error) {
	raw, err := c.CodeClient.AuthorizationURL(state, nonce, verifier)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", err
	}
	q := u.Query()
	switch c.mode {
	case "nonce":
		q.Set("nonce", "other")
	case "callback":
		q.Set("redirect_uri", "https://evil.example/auth/callback")
	case "scope":
		q.Set("scope", "openid profile offline_access")
	case "pkce":
		q.Set("code_challenge_method", "plain")
	case "extra":
		q.Set("client_secret", "SYNTHETIC-CANARY")
	case "duplicate":
		q.Add("state", state)
	case "path":
		u.Path = "/other"
	case "origin":
		u.Host = "evil.example"
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func TestEngineRejectsMismatchedClientAndAuthorizationParameters(t *testing.T) {
	for _, mode := range []string{"issuer", "client", "callback"} {
		t.Run("binding-"+mode, func(t *testing.T) {
			f := setupAuth(t)
			config := f.e.config
			original := config.Codes.(*OAuthCodeClient)
			copyClient := *original
			switch mode {
			case "issuer":
				copyClient.issuer = "https://other.example/"
			case "client":
				copyClient.config.ClientID = "other-client"
			case "callback":
				copyClient.config.RedirectURL = "https://evil.example/auth/callback"
			}
			config.Codes = &copyClient
			if e, err := New(config); !errors.Is(err, portal.ErrUnavailable) || e != nil {
				t.Fatal("mismatched bindings accepted")
			}
		})
	}
	for _, mode := range []string{"nonce", "callback", "scope", "pkce", "extra", "duplicate", "path", "origin"} {
		t.Run("authorization-"+mode, func(t *testing.T) {
			f := setupAuth(t)
			config := f.e.config
			config.Codes = alteredCodes{config.Codes, mode}
			e, err := New(config)
			if err != nil {
				t.Fatal(err)
			}
			w := httptest.NewRecorder()
			e.ServeHTTP(w, httptest.NewRequest("GET", "https://portal.example/auth/login", nil))
			if w.Code != 503 || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" || len(f.store.logins) != 0 || strings.Contains(w.Body.String(), "CANARY") {
				t.Fatal("invalid authorization parameters escaped")
			}
		})
	}
}

func TestLocalRevocationExpiryAndPolling(t *testing.T) {
	// With no activity path, IdleTTL is the effective fixed lifetime. The
	// after-both-deadlines case cannot isolate the later absolute-time check.
	for _, mode := range []string{"revoke", "idle-expiry", "after-both-deadlines", "unavailable", "duplicate-cookie", "forged-cookie", "wrong-host", "plain-http"} {
		t.Run(mode, func(t *testing.T) {
			f := setupAuth(t)
			f.login(t)
			r := f.request("GET", "/portal/projects/dev-env/environments/internal/attention", "")
			f.now = f.now.Add(time.Minute)
			if _, err := f.e.Authenticate(r); err != nil {
				t.Fatal(err)
			}
			if f.store.puts != 1 {
				t.Fatal("polling rewrote session")
			}
			switch mode {
			case "revoke":
				key, _ := requestHandle(r, sessionCookie)
				if err := f.store.RevokeSession(context.Background(), key); err != nil {
					t.Fatal(err)
				}
			case "idle-expiry":
				f.now = f.now.Add(time.Minute)
			case "after-both-deadlines":
				f.now = f.now.Add(time.Hour)
			case "unavailable":
				f.store.fail = true
			case "duplicate-cookie":
				r.AddCookie(f.session)
			case "forged-cookie":
				r.Header.Set("Cookie", sessionCookie+"="+strings.Repeat("x", 43))
				r.Header.Set("X-Forwarded-User", "synthetic-subject")
			case "wrong-host":
				r.Host = "evil.example"
			case "plain-http":
				r.TLS = nil
			}
			p, err := f.e.Authenticate(r)
			if err == nil || p != (portal.Principal{}) {
				t.Fatal("invalid session authenticated")
			}
			if f.exchanges != 1 {
				t.Fatal("session verification contacted provider")
			}
		})
	}
}

func TestLogoutRequiresOriginAndSessionBoundCSRF(t *testing.T) {
	for _, mode := range []string{"valid", "missing-origin", "wrong-origin", "duplicate-origin", "missing-csrf", "wrong-csrf", "lookup-failure", "revoke-failure"} {
		t.Run(mode, func(t *testing.T) {
			f := setupAuth(t)
			f.login(t)
			r := f.request("GET", "/auth/logout", "")
			w := httptest.NewRecorder()
			f.e.ServeHTTP(w, r)
			key, _ := requestHandle(r, sessionCookie)
			record, err := f.store.GetSession(context.Background(), key)
			if err != nil || !strings.Contains(w.Body.String(), record.CSRF) {
				t.Fatal("logout form missing bound CSRF")
			}
			csrf := record.CSRF
			if mode == "missing-csrf" {
				csrf = ""
			}
			if mode == "wrong-csrf" {
				csrf = strings.Repeat("x", 43)
			}
			r = f.request("POST", "/auth/logout", url.Values{"csrf": []string{csrf}}.Encode())
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", "https://portal.example")
			if mode == "missing-origin" {
				r.Header.Del("Origin")
			}
			if mode == "wrong-origin" {
				r.Header.Set("Origin", "https://evil.example")
			}
			if mode == "duplicate-origin" {
				r.Header.Add("Origin", "https://evil.example")
			}
			if mode == "lookup-failure" {
				f.store.fail = true
			}
			if mode == "revoke-failure" {
				f.store.failRevoke = true
			}
			w = httptest.NewRecorder()
			f.e.ServeHTTP(w, r)
			if mode == "valid" {
				if w.Code != 200 || findCookie(t, w, sessionCookie).MaxAge != -1 {
					t.Fatal("logout failed")
				}
				if _, err = f.e.Authenticate(f.request("GET", "/auth/logout", "")); !errors.Is(err, portal.ErrDenied) {
					t.Fatal("revoked session survived")
				}
			} else {
				if w.Code == 200 || w.Header().Get("Set-Cookie") != "" || strings.Contains(w.Body.String(), "CANARY") {
					t.Fatal("invalid logout succeeded or leaked")
				}
				if mode == "revoke-failure" {
					if f.store.revocations != 1 {
						t.Fatal("revoke failure branch was not reached")
					}
					if _, err := f.e.Authenticate(f.request("GET", "/auth/logout", "")); err != nil {
						t.Fatal("failed revocation incorrectly claimed success")
					}
				}
			}
			if f.exchanges != 1 {
				t.Fatal("logout contacted provider")
			}
		})
	}
}
