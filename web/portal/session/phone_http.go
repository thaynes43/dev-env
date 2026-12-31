package session

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

const (
	phoneBrowserCookie      = "__Host-approval-browser"
	phoneLoginCookie        = "__Host-approval-login"
	phoneSetupCookie        = "__Host-approval-setup"
	phoneAuthCookie         = "__Host-approval-session"
	phoneSetupReceipt       = "__Host-approval-setup-finished"
	phoneCSRFHeader         = "X-CSRF-Token"
	phoneMaxBody            = 64 << 10
	phoneLoginExchangeLimit = 4
	phoneLoginExchangeWait  = 200 * time.Millisecond
	phoneLoginRetrySeconds  = 3
)

var errPhoneStaleLogin = fmt.Errorf("phone sign-in too old: %w", portal.ErrDenied)

type phoneAskSource interface {
	open(context.Context, string) (apiv1.AskList, error)
	readAsk(context.Context, string) (apiv1.Ask, error)
	answer(context.Context, string, apiv1.AskAnswerRequest) (*apiv1.Ask, error)
	phoneAdded(context.Context, time.Time) int
}

type phoneHTTP struct {
	gate           phoneGate
	passkeys       phonePasskeys
	provider       *phoneAuthentik
	verifier       *TokenVerifier
	asks           phoneAskSource
	origin         string
	loginExchanges chan struct{}
	openingUses    phoneOpeningUses
	answers        phoneAnswerAdmission
}

func newPhoneHTTP(store phoneStore, provider *phoneAuthentik, verifier *TokenVerifier, asks phoneAskSource, origin string) (*phoneHTTP, error) {
	u, err := configuredURL(origin)
	if err != nil || u.Path != "" || store.removalPool == nil || store.allow == nil || store.cookies == nil || provider == nil || verifier == nil || asks == nil ||
		provider.subject != store.person.Subject || verifier.issuer != store.person.Issuer ||
		verifier.clientID != provider.oauth.ClientID || provider.oauth.RedirectURL != origin+phoneLoginCallback {
		return nil, portal.ErrUnavailable
	}
	passkeys, err := newPhonePasskeys(u)
	if err != nil {
		return nil, err
	}
	return &phoneHTTP{
		gate:     phoneGate{store: store, identity: provider, removals: newPhoneRemovals(), work: make(chan struct{}, phoneWorkConnections)},
		passkeys: passkeys, provider: provider, verifier: verifier, asks: asks, origin: origin,
		loginExchanges: make(chan struct{}, phoneLoginExchangeLimit),
	}, nil
}

func (h *phoneHTTP) now() time.Time { return h.gate.store.db.now().UTC().Truncate(time.Microsecond) }

type phoneRoute struct {
	method, path string
	handle       func(*phoneHTTP, http.ResponseWriter, *http.Request) error
	ask          func(*phoneHTTP, http.ResponseWriter, *http.Request, string) error
}

func phoneAsset(_ *phoneHTTP, w http.ResponseWriter, r *http.Request) error {
	return servePhoneAsset(w, r)
}

// Both approval modes serve this list. The installed host gate handles the
// two probes before passing other requests to the approval router.
var phoneRoutes = [...]phoneRoute{
	{method: http.MethodGet, path: "/healthz"},
	{method: http.MethodGet, path: "/readyz"},
	{method: http.MethodGet, path: "/auth/bootstrap", handle: (*phoneHTTP).bootstrap},
	{method: http.MethodPost, path: "/auth/login", handle: (*phoneHTTP).startLogin},
	{method: http.MethodGet, path: phoneLoginCallback, handle: (*phoneHTTP).finishPhoneLoginPage},
	{method: http.MethodPost, path: "/auth/logout", handle: (*phoneHTTP).logout},
	{method: http.MethodGet, path: "/phone/setup", handle: (*phoneHTTP).setupPhonePage},
	{method: http.MethodPost, path: "/phone/setup/begin", handle: (*phoneHTTP).beginSetup},
	{method: http.MethodPost, path: "/phone/setup/finish", handle: (*phoneHTTP).finishSetup},
	{method: http.MethodPost, path: "/phone/open/begin", handle: (*phoneHTTP).beginOpen},
	{method: http.MethodPost, path: "/phone/open/finish", handle: (*phoneHTTP).finishOpen},
	{method: http.MethodGet, path: phoneSettingsPath, handle: (*phoneHTTP).thisPhonePage},
	{method: http.MethodGet, path: portal.PhoneScript, handle: phoneAsset},
	{method: http.MethodGet, path: portal.PhoneManifest, handle: phoneAsset},
	{method: http.MethodGet, path: portal.PhoneIcon, handle: phoneAsset},
	{method: http.MethodGet, path: portal.PhoneLargeIcon, handle: phoneAsset},
	{method: http.MethodPost, path: "/phone/remove", handle: (*phoneHTTP).removePhone},
	{method: http.MethodGet, path: AsksPath, handle: (*phoneHTTP).listPhonePage},
	{method: http.MethodGet, path: AsksPath + "/<id>", ask: (*phoneHTTP).readPhonePage},
	{method: http.MethodPost, path: AsksPath + "/<id>/challenge", ask: (*phoneHTTP).approveChallenge},
	{method: http.MethodPost, path: AsksPath + "/<id>" + apiv1.AskAnswerSuffix, ask: (*phoneHTTP).answerPhonePage},
}

func (route phoneRoute) match(path string) (string, bool) {
	if route.ask == nil {
		return "", path == route.path
	}
	prefix, suffix, _ := strings.Cut(route.path, "<id>")
	tail, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return "", false
	}
	id, ok := strings.CutSuffix(tail, suffix)
	return id, ok && apiv1.ValidAskID(id)
}

func (h *phoneHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	authHeaders(w)
	w.Header().Set("Vary", "Accept")
	hasQueryRoute := r.URL.Path == phoneLoginCallback || (r.URL.Path == AsksPath && r.Method == http.MethodGet)
	if r.URL.RawPath != "" || r.URL.ForceQuery || (r.URL.RawQuery != "" && !hasQueryRoute) {
		http.NotFound(w, r)
		return
	}
	for _, route := range phoneRoutes {
		id, matches := route.match(r.URL.Path)
		if !matches || (route.handle == nil && route.ask == nil) {
			continue
		}
		if route.path == phoneLoginCallback {
			w.Header().Set("Referrer-Policy", "no-referrer")
		}
		if r.Method != route.method {
			methodFailure(w, route.method)
			return
		}
		if r.Method == http.MethodPost && (len(r.Header.Values("Origin")) != 1 || r.Header.Get("Origin") != h.origin) {
			authFailure(w, portal.ErrDenied)
			return
		}
		var err error
		if route.ask != nil {
			err = route.ask(h, w, r, id)
		} else {
			err = route.handle(h, w, r)
		}
		if err != nil {
			authFailure(w, err)
		}
		return
	}
	http.NotFound(w, r)
}

func phoneCSRF(r *http.Request) *string {
	csrf := r.Header.Get(phoneCSRFHeader)
	if len(csrf) != 43 || len(r.Header.Values(phoneCSRFHeader)) != 1 {
		csrf = ""
	}
	return &csrf
}

func phoneCSRFMatches(r *http.Request, want string) bool {
	return subtle.ConstantTimeCompare([]byte(*phoneCSRF(r)), []byte(want)) == 1
}

func phoneBootstrapKey(r *http.Request) (Handle, error) {
	key, err := requestHandle(r, phoneBrowserCookie)
	csrf := *phoneCSRF(r)
	if err != nil || csrf == "" || sha256.Sum256([]byte(csrf)) != key {
		return Handle{}, portal.ErrDenied
	}
	return key, nil
}

func phoneJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func phoneInput(w http.ResponseWriter, r *http.Request, required []string, optional ...string) (map[string]json.RawMessage, error) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Type")) != 1 {
		return nil, portal.ErrDenied
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, phoneMaxBody))
	if err != nil {
		return nil, portal.ErrDenied
	}
	fields, ok := askObject(data, required, optional...)
	if !ok {
		return nil, portal.ErrDenied
	}
	return fields, nil
}

func phoneHandle(raw json.RawMessage) (Handle, bool) {
	text, ok := jsonString(raw)
	if !ok || len(text) != 43 {
		return Handle{}, false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(text)
	if err != nil || len(decoded) != len(Handle{}) {
		return Handle{}, false
	}
	return Handle(decoded), true
}

func phoneHandleText(id Handle) string { return base64.RawURLEncoding.EncodeToString(id[:]) }

func (h *phoneHTTP) bootstrap(w http.ResponseWriter, r *http.Request) error {
	var text string
	if _, err := requestHandle(r, phoneBrowserCookie); err == nil {
		existing, _ := r.Cookie(phoneBrowserCookie)
		text = existing.Value
	} else {
		var err error
		text, _, err = randomHandle()
		if err != nil {
			return err
		}
	}
	cookie(w, phoneBrowserCookie, text, h.now().Add(phoneSessionTTL), int(phoneSessionTTL/time.Second))
	phoneJSON(w, http.StatusOK, map[string]string{"csrf": text})
	return nil
}

func (h *phoneHTTP) startLogin(w http.ResponseWriter, r *http.Request) error {
	browser, err := phoneBootstrapKey(r)
	if err != nil {
		return err
	}
	var target string
	if r.ContentLength != 0 {
		fields, err := phoneInput(w, r, nil, "return")
		if err != nil {
			return err
		}
		if raw := fields["return"]; raw != nil {
			var valid bool
			target, valid = jsonString(raw)
			u, err := url.Parse(target)
			if !valid || err != nil || !validLoginReturn(target) || (target != AsksPath && askDecisionID(u, false) == "") {
				return portal.ErrDenied
			}
		}
	}
	state, _, err := randomHandle()
	if err != nil {
		return err
	}
	nonce, _, err := randomHandle()
	if err != nil {
		return err
	}
	pkce, _, err := randomHandle()
	if err != nil {
		return err
	}
	login := Login{State: state, Nonce: nonce, Verifier: pkce, ExpiresAt: h.now().Add(phoneSetupTTL), ReturnTarget: target}
	sealed, err := h.gate.store.sealClientChallenge("login", browser, login.ExpiresAt, login)
	if err != nil {
		return err
	}
	cookie(w, phoneLoginCookie, sealed, login.ExpiresAt, int(phoneSetupTTL/time.Second))
	phoneJSON(w, http.StatusOK, map[string]string{"authorizationURL": h.provider.authorization(login)})
	return nil
}

func (h *phoneHTTP) finishLogin(w http.ResponseWriter, r *http.Request, recovery *string) error {
	browser, err := requestHandle(r, phoneBrowserCookie)
	cookies := r.CookiesNamed(phoneLoginCookie)
	if err != nil || len(cookies) != 1 {
		return portal.ErrDenied
	}
	q, queryErr := url.ParseQuery(r.URL.RawQuery)
	if queryErr != nil || len(r.URL.RawQuery) > 8192 || !validPhoneCallback(q) {
		return portal.ErrDenied
	}
	var login Login
	proof, err := h.gate.store.openClientChallenge("login", browser, cookies[0].Value, &login)
	code := q.Get("code")
	if err != nil || q.Get("state") != login.State {
		return portal.ErrDenied
	}
	*recovery = phoneReturnPath(login.ReturnTarget)
	if q.Get("error") != "" || !bearerText(code) || len(code) > 4096 {
		return portal.ErrDenied
	}
	wait := time.NewTimer(phoneLoginExchangeWait)
	defer wait.Stop()
	select {
	case h.loginExchanges <- struct{}{}:
	case <-r.Context().Done():
		return portal.ErrUnavailable
	case <-wait.C:
		w.Header().Set("Retry-After", strconv.Itoa(phoneLoginRetrySeconds))
		if phoneWantsPage(r) {
			page := h.page(*recovery)
			page.Screen, page.Title = "login-retry", "Wait a few seconds"
			page.RetrySeconds = phoneLoginRetrySeconds
			return writePhonePage(w, http.StatusTooManyRequests, page)
		}
		http.Error(w, "Wait a few seconds.", http.StatusTooManyRequests)
		return nil
	}
	if !h.now().Before(proof.expiry) {
		<-h.loginExchanges
		return portal.ErrDenied
	}
	cookie(w, phoneLoginCookie, "", time.Unix(1, 0), -1)
	tokens, err := h.provider.exchange(r.Context(), code, login.Verifier)
	<-h.loginExchanges
	kept := false
	defer func() {
		if !kept {
			h.gate.discardSetupGrant(r.Context(), tokens.refresh, Handle{})
		}
	}()
	if err != nil {
		return err
	}
	// Require the provider's signed authentication instant. A code freshly
	// minted from an old SSO session is insufficient to add a credential.
	authenticated, err := h.verifyPhoneLogin(r.Context(), tokens, login.Nonce)
	if err != nil {
		return err
	}
	if _, err := h.provider.userInfo(r.Context(), tokens.access); err != nil {
		return err
	}
	if err := h.gate.store.recordClientUse(r.Context(), "login-use", proof, Handle{}); err != nil {
		return err
	}
	maxAge := int(authenticated.Add(phoneSetupTTL).Sub(h.now()) / time.Second)
	if maxAge < 1 {
		return portal.ErrDenied
	}
	text, err := h.newSetupSession(r.Context(), phoneSession{
		Created: authenticated, Refresh: tokens.refresh, SetupAccess: tokens.access, ReturnTarget: login.ReturnTarget,
	})
	if err != nil {
		return err
	}
	kept = true
	cookie(w, phoneSetupCookie, text, authenticated.Add(phoneSetupTTL), maxAge)
	http.Redirect(w, r, "/phone/setup", http.StatusSeeOther)
	return nil
}

func (h *phoneHTTP) verifyPhoneLogin(ctx context.Context, tokens phoneTokens, nonce string) (time.Time, error) {
	principal, err := h.verifier.Verify(ctx, tokens.id, nonce)
	if err != nil || principal != h.gate.store.person {
		return time.Time{}, portal.ErrDenied
	}
	id, err := h.verifier.verifier.Verify(ctx, tokens.id)
	if err != nil || (id.AccessTokenHash != "" && id.VerifyAccessToken(tokens.access) != nil) {
		return time.Time{}, portal.ErrDenied
	}
	var claims struct {
		AuthTime int64 `json:"auth_time"`
	}
	if id.Claims(&claims) != nil || claims.AuthTime <= 0 {
		return time.Time{}, portal.ErrDenied
	}
	authTime := time.Unix(claims.AuthTime, 0).UTC()
	now := h.now()
	if authTime.After(now) {
		return time.Time{}, portal.ErrDenied
	}
	if now.Sub(authTime) > phoneLoginMaxAge+phoneLoginAllowance {
		return time.Time{}, errPhoneStaleLogin
	}
	return authTime, nil
}

func (h *phoneHTTP) newSetupSession(ctx context.Context, session phoneSession) (string, error) {
	text, key, prepared, err := h.preparePhoneSession(phoneSetupCookie, Handle{})
	if err != nil {
		return "", err
	}
	session.CSRF = prepared.CSRF
	return text, h.gate.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return h.gate.store.putSession(ctx, tx, key, session, true)
	})
}

func (h *phoneHTTP) setupSession(r *http.Request, csrf bool) (Handle, phoneSession, error) {
	key, err := h.gate.store.cookies.requestHandle(r, phoneSetupCookie)
	if err != nil {
		return key, phoneSession{}, err
	}
	var session phoneSession
	err = h.gate.store.db.run(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		var err error
		session, err = h.gate.store.session(ctx, tx, key, true, false)
		return err
	})
	if err == nil && csrf && !phoneCSRFMatches(r, session.CSRF) {
		return key, phoneSession{}, portal.ErrDenied
	}
	return key, session, err
}

func (h *phoneHTTP) setupStatus(w http.ResponseWriter, r *http.Request) error {
	_, session, err := h.setupSession(r, false)
	if err != nil {
		return err
	}
	phoneJSON(w, http.StatusOK, map[string]string{"csrf": session.CSRF, "return": session.ReturnTarget})
	return nil
}

func (h *phoneHTTP) logout(w http.ResponseWriter, r *http.Request) error {
	key, err := h.gate.store.cookies.requestHandle(r, phoneAuthCookie)
	if err != nil {
		return err
	}
	err = h.gate.store.db.run(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
		session, err := h.gate.store.session(ctx, tx, key, false, true)
		if err != nil || !phoneCSRFMatches(r, session.CSRF) {
			return portal.ErrDenied
		}
		return nil
	})
	if err != nil {
		return err
	}
	cookie(w, phoneAuthCookie, "", time.Unix(1, 0), -1)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func phoneAskFailure(w http.ResponseWriter, err error) error {
	switch {
	case errors.Is(err, portal.ErrDenied):
		return portal.ErrDenied
	case errors.Is(err, errPhoneReadLimited):
		w.WriteHeader(http.StatusTooManyRequests)
	case errors.Is(err, apiv1.ErrAskNotOpen), errors.Is(err, apiv1.ErrAskExpired):
		phoneJSON(w, http.StatusConflict, map[string]string{"state": "closed"})
	case errors.Is(err, errPhoneAskUnknown), sessionFailure(err).HTTPStatus == http.StatusNotFound:
		http.Error(w, "Request not found.", http.StatusNotFound)
	default:
		return portal.ErrUnavailable
	}
	return nil
}
