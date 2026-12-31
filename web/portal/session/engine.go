package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"golang.org/x/oauth2"
	"golang.org/x/time/rate"

	"github.com/thaynes43/dev-env/web/portal"
)

const sessionCookie = "__Host-portal"
const loginCookie = "__Host-portal-login"

// Keep the handle available after LoginTTL so a slow sign-in can recover its retry target.
const loginCookieTTL = 10 * time.Minute

const LandingPath = "/portal/projects/dev-env/environments/internal/attention"
const SessionsPath = "/portal/projects/dev-env/environments/internal/sessions"
const TasksPath = "/portal/projects/dev-env/environments/internal/tasks"

type Config struct {
	Origin, Callback string
	// All durations are explicit source configuration, not production defaults.
	// IdleTTL is a fixed lifetime from creation. Polling never extends it.
	// Cookie/session expiry is capped by both configured lifetimes and the
	// signed access-token deadline. Sliding activity requires separate review.
	LoginTTL, IdleTTL, AbsoluteTTL time.Duration
	Now                            func() time.Time
	Store                          Store
	Codes                          CodeClient
	Verifier                       *TokenVerifier
}

type Engine struct {
	loginAdmission     *rate.Limiter
	config             Config
	host, issuerOrigin string
	codeBinding        CodeBinding
}

func New(c Config) (*Engine, error) {
	origin, err := configuredURL(c.Origin)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.Path != "" || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, portal.ErrUnavailable
	}
	if c.Callback != c.Origin+"/auth/callback" || c.LoginTTL <= 0 || c.IdleTTL <= 0 || c.AbsoluteTTL <= 0 || c.IdleTTL > c.AbsoluteTTL || c.Now == nil || c.Store == nil || c.Codes == nil || c.Verifier == nil {
		return nil, portal.ErrUnavailable
	}
	issuer, err := url.Parse(c.Verifier.issuer)
	if err != nil {
		return nil, portal.ErrUnavailable
	}
	binding := c.Codes.Binding()
	endpoint, err := configuredURL(binding.AuthorizationEndpoint)
	if err != nil || endpoint.Host != issuer.Host || binding.Issuer != c.Verifier.issuer || binding.ClientID != c.Verifier.clientID || binding.Callback != c.Callback {
		return nil, portal.ErrUnavailable
	}
	return &Engine{loginAdmission: rate.NewLimiter(rate.Every(time.Second), 4), config: c, host: origin.Host, issuerOrigin: issuer.Scheme + "://" + issuer.Host, codeBinding: binding}, nil
}

func randomHandle() (string, Handle, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", Handle{}, portal.ErrUnavailable
	}
	text := base64.RawURLEncoding.EncodeToString(raw[:])
	return text, sha256.Sum256([]byte(text)), nil
}

func requestHandle(r *http.Request, name string) (Handle, error) {
	var value string
	found := false
	for _, cookie := range r.Cookies() {
		if cookie.Name == name {
			if found {
				return Handle{}, portal.ErrDenied
			}
			value = cookie.Value
			found = true
		}
	}
	if len(value) != 43 {
		return Handle{}, portal.ErrDenied
	}
	raw, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(raw) != 32 {
		return Handle{}, portal.ErrDenied
	}
	return sha256.Sum256([]byte(value)), nil
}

func cookie(w http.ResponseWriter, name, value string, expires time.Time, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, Expires: expires, MaxAge: maxAge})
}

func (e *Engine) Authenticate(r *http.Request) (portal.Principal, error) {
	key, record, err := e.current(r)
	if err != nil {
		return portal.Principal{}, err
	}
	if ref, ok := r.Context().Value(sessionContextKey{}).(sessionReference); ok && (ref.handle != key || ref.principal != record.Principal || ref.tokenDigest != sha256.Sum256([]byte(record.accessToken))) {
		return portal.Principal{}, portal.ErrDenied
	}
	return record.Principal, nil
}

type sessionContextKey struct{}
type sessionReference struct {
	handle      Handle
	principal   portal.Principal
	tokenDigest [32]byte
}

func (e *Engine) bind(r *http.Request) *http.Request {
	key, record, err := e.current(r)
	if err != nil {
		return r
	}
	ref := sessionReference{handle: key, principal: record.Principal, tokenDigest: sha256.Sum256([]byte(record.accessToken))}
	return r.WithContext(context.WithValue(r.Context(), sessionContextKey{}, ref))
}

func (e *Engine) current(r *http.Request) (Handle, Record, error) {
	if e == nil || e.config.Store == nil {
		return Handle{}, Record{}, portal.ErrUnavailable
	}
	if r.Context().Err() != nil {
		return Handle{}, Record{}, portal.ErrUnavailable
	}
	if r.TLS == nil || r.Host != e.host {
		return Handle{}, Record{}, portal.ErrDenied
	}
	key, err := requestHandle(r, sessionCookie)
	if err != nil {
		return Handle{}, Record{}, portal.ErrDenied
	}
	record, err := e.config.Store.GetSession(r.Context(), key)
	if err != nil {
		return Handle{}, Record{}, normalize(err)
	}
	if r.Context().Err() != nil {
		return Handle{}, Record{}, portal.ErrUnavailable
	}
	now := e.config.Now()
	if !validRecord(record, now) || record.Principal.Issuer != e.config.Verifier.issuer {
		return Handle{}, Record{}, portal.ErrDenied
	}
	return key, record, nil
}

// ServeHTTP serves authentication routes only. The assembly routes portal reads
// separately and supplies buffering/panic containment before runtime wiring.
func (e *Engine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	e.serveHTTP(w, r, false)
}

func (e *Engine) serveHTTP(w http.ResponseWriter, r *http.Request, approvalApp bool) {
	authHeaders(w)
	if e == nil || r.TLS == nil || r.Host != e.host || r.URL.RawPath != "" {
		authFailure(w, portal.ErrUnavailable)
		return
	}
	switch r.URL.Path {
	case "/auth/login":
		if r.Method != "GET" {
			methodFailure(w, "GET")
			return
		}
		e.begin(w, r, approvalApp)
	case "/auth/callback":
		if r.Method != "GET" {
			methodFailure(w, "GET")
			return
		}
		e.callback(w, r, approvalApp)
	case "/auth/logout":
		if r.Method != "GET" && r.Method != "POST" {
			methodFailure(w, "GET, POST")
			return
		}
		e.logout(w, r)
	default:
		authFailure(w, portal.ErrDenied)
	}
}

const loginReturnParam = "return"
const maxLoginReturnBytes = 4096 // Fits a fully percent-encoded Ask cursor and the rest of the URL.

func validLoginReturn(target string) bool {
	if len(target) == 0 || len(target) > maxLoginReturnBytes || target[0] != '/' || strings.HasPrefix(target, "//") || strings.Contains(target, "#") {
		return false
	}
	for i := range len(target) {
		if target[i] < 0x21 || target[i] > 0x7e {
			return false
		}
	}
	decoded, err := url.PathUnescape(target)
	if err != nil || strings.ContainsRune(decoded, '\\') || strings.ContainsFunc(decoded, unicode.IsControl) {
		return false
	}
	u, err := url.Parse(target)
	if err != nil || u.Scheme != "" || u.Host != "" || u.RawPath != "" {
		return false
	}
	switch u.Path {
	case AsksPath:
		if strings.HasPrefix(u.RawQuery, "&") || strings.HasSuffix(u.RawQuery, "&") || strings.Contains(u.RawQuery, "&&") {
			return false
		}
		_, _, ok := asksQuery(u, http.MethodGet)
		return ok
	case SessionsPath, OpenRequestsPath:
		return target == u.Path
	default:
		return askDecisionID(u, false) != ""
	}
}

func (e *Engine) begin(w http.ResponseWriter, r *http.Request, approvalApp bool) {
	loginQuery, err := url.ParseQuery(r.URL.RawQuery)
	returns := loginQuery[loginReturnParam]
	if err != nil || r.URL.ForceQuery || (r.URL.RawQuery != "" && (len(loginQuery) != 1 || len(returns) == 0)) {
		authFailure(w, portal.ErrDenied)
		return
	}
	var returnTarget string
	if len(returns) == 1 && (approvalApp || returns[0] != OpenRequestsPath) && validLoginReturn(returns[0]) {
		returnTarget = returns[0]
	}
	// The process limiter bounds database traffic. Production also consumes the
	// shared bucket before allocating a login, preserving burst 4/rate 1 per
	// second across replicas and process restarts.
	if e.loginAdmission == nil || !e.loginAdmission.AllowN(e.config.Now(), 1) {
		authFailure(w, portal.ErrUnavailable)
		return
	}
	if store, ok := e.config.Store.(*PostgresStore); ok {
		if err := store.AdmitLogin(r.Context()); err != nil {
			authFailure(w, portal.ErrUnavailable)
			return
		}
	}
	handle, key, err := randomHandle()
	if err != nil {
		authFailure(w, err)
		return
	}
	state, _, err := randomHandle()
	if err != nil {
		authFailure(w, err)
		return
	}
	nonce, _, err := randomHandle()
	if err != nil {
		authFailure(w, err)
		return
	}
	verifier, _, err := randomHandle()
	if err != nil {
		authFailure(w, err)
		return
	}
	destination, err := e.config.Codes.AuthorizationURL(state, nonce, verifier)
	u, parseErr := url.Parse(destination)
	if err != nil || parseErr != nil || u.Scheme+"://"+u.Host != e.issuerOrigin || u.User != nil || u.Fragment != "" {
		authFailure(w, portal.ErrUnavailable)
		return
	}
	q, err := url.ParseQuery(u.RawQuery)
	endpoint := *u
	endpoint.RawQuery = ""
	if err != nil || endpoint.String() != e.codeBinding.AuthorizationEndpoint || len(q) != 8 || len(q["state"]) != 1 || q.Get("state") != state || q.Get("nonce") != nonce || q.Get("client_id") != e.codeBinding.ClientID || q.Get("redirect_uri") != e.config.Callback || q.Get("response_type") != "code" || q.Get("scope") != "openid profile" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") != oauth2.S256ChallengeFromVerifier(verifier) {
		authFailure(w, portal.ErrUnavailable)
		return
	}
	for _, values := range q {
		if len(values) != 1 {
			authFailure(w, portal.ErrUnavailable)
			return
		}
	}
	now := e.config.Now()
	expires := now.Add(e.config.LoginTTL)
	if err = e.config.Store.PutLogin(r.Context(), key, Login{State: state, Nonce: nonce, Verifier: verifier, ExpiresAt: expires, ReturnTarget: returnTarget}); err != nil {
		authFailure(w, normalize(err))
		return
	}
	cookie(w, loginCookie, handle, now.Add(loginCookieTTL), int(loginCookieTTL/time.Second))
	w.Header().Set("Location", destination)
	w.WriteHeader(http.StatusSeeOther)
}

func (e *Engine) callback(w http.ResponseWriter, r *http.Request, approvalApp bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	state := q.Get("state")
	if err != nil || len(q["state"]) != 1 || len(state) != 43 {
		callbackFailure(w, portal.ErrDenied, "")
		return
	}
	key, err := requestHandle(r, loginCookie)
	if err != nil {
		callbackFailure(w, portal.ErrDenied, "")
		return
	}
	now := e.config.Now()
	login, err := e.config.Store.TakeLogin(r.Context(), key, state, now)
	if !approvalApp && login.ReturnTarget == OpenRequestsPath {
		login.ReturnTarget = ""
	}
	if err == nil && subtle.ConstantTimeCompare([]byte(login.State), []byte(state)) != 1 {
		callbackFailure(w, portal.ErrDenied, "")
		return
	}
	// A denied or malformed response with a bound cookie and state can still
	// recover its return target. Only the exact success shape can reach exchange.
	code := q.Get("code")
	if len(q) != 2 || len(q["code"]) != 1 || code == "" || len(code) > 4096 {
		callbackFailure(w, portal.ErrDenied, login.ReturnTarget)
		return
	}
	if err != nil {
		callbackFailure(w, err, login.ReturnTarget)
		return
	}
	if !now.Before(login.ExpiresAt) || len(login.Nonce) != 43 || len(login.Verifier) != 43 {
		callbackFailure(w, portal.ErrDenied, login.ReturnTarget)
		return
	}
	// Consume before exchange. An interrupted/failed exchange needs a new login,
	// never a blind replay of this authorization code or transaction.
	raw, err := e.config.Codes.Exchange(r.Context(), code, login.Verifier)
	if err != nil {
		callbackFailure(w, err, login.ReturnTarget)
		return
	}
	principal, tokenExpiry, err := e.config.Verifier.verifyExchange(r.Context(), raw, login.Nonce)
	if err != nil {
		callbackFailure(w, err, login.ReturnTarget)
		return
	}
	if !e.config.Now().Before(login.ExpiresAt) {
		callbackFailure(w, portal.ErrDenied, login.ReturnTarget)
		return
	}
	handle, sessionKey, err := randomHandle()
	if err != nil {
		callbackFailure(w, err, login.ReturnTarget)
		return
	}
	csrf, _, err := randomHandle()
	if err != nil {
		callbackFailure(w, err, login.ReturnTarget)
		return
	}
	now = e.config.Now()
	expires := now.Add(e.config.IdleTTL)
	if absolute := now.Add(e.config.AbsoluteTTL); absolute.Before(expires) {
		expires = absolute
	}
	if tokenExpiry.Before(expires) {
		expires = tokenExpiry
	}
	// Max-Age takes precedence over Expires in browsers. Floor it so a
	// fractional remaining second never extends the token's cookie deadline.
	maxAge := int(expires.Sub(now) / time.Second)
	if maxAge <= 0 {
		callbackFailure(w, portal.ErrDenied, login.ReturnTarget)
		return
	}
	record := Record{Principal: principal, CSRF: csrf, CreatedAt: now, IdleExpiresAt: expires, ExpiresAt: expires, accessToken: raw.accessToken, tokenExpiresAt: tokenExpiry}
	if err = e.config.Store.PutSession(r.Context(), sessionKey, record); err != nil {
		callbackFailure(w, err, login.ReturnTarget)
		return
	}
	cookie(w, loginCookie, "", time.Unix(1, 0), -1)
	cookie(w, sessionCookie, handle, record.ExpiresAt, maxAge)
	destination := SessionsPath
	if validLoginReturn(login.ReturnTarget) {
		destination = login.ReturnTarget
	}
	w.Header().Set("Location", destination)
	w.WriteHeader(http.StatusSeeOther)
}

const callbackRetryStyle = `
:root {
  color-scheme: dark;
  --bg: #111214;
  --surface: #191a1d;
  --ink: #e8e8ed;
  --muted: #adaeb8;
  --line: #3c3d44;
  --accent: #c5b1e9;
  --on-accent: #2f233f;
  --focus: #dfcef8;
}
@media (prefers-color-scheme: light) {
  :root {
    color-scheme: light;
    --bg: #f2f2f4;
    --surface: #fcfcfd;
    --ink: #242429;
    --muted: #606069;
    --line: #d4d4dc;
    --accent: #68528f;
    --on-accent: #fff;
    --focus: #7652a4;
  }
}
body {
  margin: 0;
  padding: clamp(24px, 7vw, 72px) 16px;
  background: var(--bg);
  color: var(--ink);
  font: 1rem/1.5 Inter, -apple-system, BlinkMacSystemFont, "Segoe UI", Roboto, Arial, sans-serif;
}
main {
  box-sizing: border-box;
  max-width: 28rem;
  margin-inline: auto;
  padding: 24px;
  border: 1px solid var(--line);
  border-radius: 8px;
  background: var(--surface);
}
h1 { margin: 0; font-size: 1.5rem; line-height: 1.25; }
p { margin: 12px 0 0; color: var(--muted); }
a {
  display: inline-flex;
  align-items: center;
  min-height: 44px;
  margin-top: 20px;
  padding: 0 16px;
  border-radius: 6px;
  background: var(--accent);
  color: var(--on-accent);
  font-weight: 600;
  text-decoration: none;
}
a:focus-visible { outline: 3px solid var(--focus); outline-offset: 3px; }
`

var callbackRetryPolicy = func() string {
	digest := sha256.Sum256([]byte(callbackRetryStyle))
	return authPolicy + "; style-src 'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
}()

var callbackRetryPage = template.Must(template.New("callback retry").Parse(`<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Sign-in did not finish</title>
  <style>` + callbackRetryStyle + `</style>
</head>
<body>
  <main>
    <h1>Sign-in did not finish</h1>
    <p>Nothing was approved or changed.</p>
    <a href="{{.}}" rel="noreferrer">Start again</a>
  </main>
</body>
</html>`))

func callbackFailure(w http.ResponseWriter, err error, target string) {
	if !validLoginReturn(target) {
		target = AsksPath
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", callbackRetryPolicy)
	w.WriteHeader(authStatus(err))
	_ = callbackRetryPage.Execute(w, target)
}

func validRecord(r Record, now time.Time) bool {
	return identityText(r.Principal.Issuer) && identityText(r.Principal.Subject) && bearerText(r.accessToken) && !r.CreatedAt.IsZero() && !r.CreatedAt.After(now) && now.Before(r.IdleExpiresAt) && now.Before(r.ExpiresAt) && now.Before(r.tokenExpiresAt) && !r.IdleExpiresAt.After(r.ExpiresAt) && !r.ExpiresAt.After(r.tokenExpiresAt) && len(r.CSRF) == 43
}

var logoutForm = template.Must(template.New("logout").Parse(`<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Portal logout</title></head><body><main><h1>Portal logout</h1><form method="post" action="/auth/logout"><input type="hidden" name="csrf" value="{{.}}"><button type="submit">Log out of this portal</button></form></main></body></html>`))

func (e *Engine) logout(w http.ResponseWriter, r *http.Request) {
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		authFailure(w, portal.ErrDenied)
		return
	}
	key, record, err := e.current(r)
	if err != nil {
		authFailure(w, err)
		return
	}
	if r.Method == "GET" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = logoutForm.Execute(w, record.CSRF)
		return
	}
	if r.Header.Get("Origin") != e.config.Origin || len(r.Header.Values("Origin")) != 1 {
		authFailure(w, portal.ErrDenied)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err = r.ParseForm(); err != nil || len(r.PostForm) != 1 || len(r.PostForm["csrf"]) != 1 || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(record.CSRF)) != 1 {
		authFailure(w, portal.ErrDenied)
		return
	}
	if err = e.config.Store.RevokeSession(r.Context(), key); err != nil {
		authFailure(w, normalize(err))
		return
	}
	cookie(w, sessionCookie, "", time.Unix(1, 0), -1)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "Portal session revoked. Identity-provider SSO status is separate.\n")
}

func normalize(err error) error {
	if errors.Is(err, portal.ErrDenied) {
		return portal.ErrDenied
	}
	return portal.ErrUnavailable
}
func authFailure(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(authStatus(err))
	_, _ = io.WriteString(w, "Portal authentication unavailable or denied.\n")
}
func authStatus(err error) int {
	if errors.Is(err, portal.ErrDenied) {
		return http.StatusForbidden
	}
	return http.StatusServiceUnavailable
}
func methodFailure(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusMethodNotAllowed)
	_, _ = io.WriteString(w, "Portal authentication unavailable or denied.\n")
}

const authPolicy = "default-src 'none'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

func authHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", authPolicy)
}

// Compile-time interface proof; request headers never select the principal.
var _ portal.Authenticator = (*Engine)(nil)

func (sessionReference) String() string     { return "[redacted portal session reference]" }
func (r sessionReference) GoString() string { return r.String() }

func (Config) String() string     { return "[redacted portal engine config]" }
func (c Config) GoString() string { return c.String() }
func (Engine) String() string     { return "[redacted portal engine]" }
func (e Engine) GoString() string { return e.String() }
