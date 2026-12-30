package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/thaynes43/dev-env/web/portal"
)

const (
	phoneLoginCallback   = "/auth/callback"
	phoneProviderTimeout = 2 * time.Second
	phoneProviderLimit   = 128 << 10
)

var errPhoneInvalidGrant = errors.New("phone refresh grant refused")

type phoneTokens struct {
	access, refresh, id string
	expires             time.Time
}

func (phoneTokens) String() string     { return "[redacted phone tokens]" }
func (t phoneTokens) GoString() string { return t.String() }

type phoneAuthentik struct {
	origin  string
	oauth   oauth2.Config
	client  *http.Client
	subject string
	now     func() time.Time
}

func (phoneAuthentik) String() string     { return "[redacted phone identity client]" }
func (a phoneAuthentik) GoString() string { return a.String() }

func newPhoneAuthentik(person portal.Principal, clientID, clientSecret, origin string, transport http.RoundTripper, now func() time.Time) (*phoneAuthentik, error) {
	issuer, err := configuredURL(person.Issuer)
	if err != nil || !phoneIssuerPath(issuer.Path) || !identityText(person.Subject) || !identityText(clientID) ||
		!bearerText(clientSecret) || transport == nil || now == nil {
		return nil, portal.ErrUnavailable
	}
	app, err := configuredURL(origin)
	if err != nil || app.Path != "" || app.Host == issuer.Host {
		return nil, portal.ErrUnavailable
	}
	upstream := "https://" + issuer.Host
	return &phoneAuthentik{
		origin: upstream, subject: person.Subject, now: now,
		oauth: oauth2.Config{
			ClientID: clientID, ClientSecret: clientSecret, RedirectURL: origin + phoneLoginCallback,
			Scopes:   []string{"openid", "profile", "offline_access"},
			Endpoint: oauth2.Endpoint{AuthURL: upstream + "/application/o/authorize/"},
		},
		client: &http.Client{
			Transport: transport, Timeout: phoneProviderTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func phoneIssuerPath(path string) bool {
	slug, ok := strings.CutPrefix(path, "/application/o/")
	slug, trailing := strings.CutSuffix(slug, "/")
	return ok && trailing && !strings.ContainsAny(slug, "./") && dnsName(slug) && !rejectedIssuerPath(slug)
}

func (a *phoneAuthentik) authorization(login Login) string {
	// Authentik 2026.8 treats max_age=0 as unset and can remember a previous
	// prompt=login in the same browser. A positive max_age forces an older
	// Authentik session to reauthenticate. The callback still requires signed
	// auth_time from this login attempt.
	return a.oauth.AuthCodeURL(login.State, oauth2.SetAuthURLParam("nonce", login.Nonce),
		oauth2.S256ChallengeOption(login.Verifier), oauth2.SetAuthURLParam("prompt", "login"),
		oauth2.SetAuthURLParam("max_age", "5"))
}

func (a *phoneAuthentik) exchange(ctx context.Context, code, verifier string) (phoneTokens, error) {
	if !bearerText(code) || len(code) > 4096 || len(verifier) != 43 {
		return phoneTokens{}, portal.ErrDenied
	}
	return a.token(ctx, url.Values{
		"grant_type": {"authorization_code"}, "code": {code},
		"code_verifier": {verifier}, "redirect_uri": {a.oauth.RedirectURL},
	}, true)
}

func (a *phoneAuthentik) refresh(ctx context.Context, refresh string) (phoneTokens, error) {
	if !bearerText(refresh) {
		return phoneTokens{}, portal.ErrDenied
	}
	return a.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}}, false)
}

func (a *phoneAuthentik) token(ctx context.Context, form url.Values, exchange bool) (phoneTokens, error) {
	status, body, err := a.call(ctx, http.MethodPost, authentikTokenPath, form, "")
	if err != nil {
		return phoneTokens{}, err
	}
	fields, err := jsonObject(body)
	if err != nil {
		return phoneTokens{}, portal.ErrUnavailable
	}
	// Authentik includes its request ID alongside the OAuth error fields.
	if status == http.StatusBadRequest && bytes.Equal(bytes.TrimSpace(fields["error"]), []byte(`"invalid_grant"`)) &&
		exactKeys(fields, []string{"error"}, "error_description", "error_uri", "request_id") {
		if exchange {
			return phoneTokens{}, portal.ErrDenied
		}
		return phoneTokens{}, errPhoneInvalidGrant
	}
	if status != http.StatusOK || fields["error"] != nil {
		return phoneTokens{}, portal.ErrUnavailable
	}
	var result phoneTokens
	if value, exists := fields["refresh_token"]; exists {
		refresh, ok := jsonString(value)
		if !ok || !bearerText(refresh) || len(refresh) > 32<<10 {
			return phoneTokens{}, portal.ErrUnavailable
		}
		result.refresh = refresh
	}
	access, accessOK := jsonString(fields["access_token"])
	kind, kindOK := jsonString(fields["token_type"])
	var lifetime int
	if !accessOK || !bearerText(access) || !kindOK || !strings.EqualFold(kind, "bearer") ||
		json.Unmarshal(fields["expires_in"], &lifetime) != nil || lifetime <= 0 || lifetime > 86400 {
		return result, portal.ErrUnavailable
	}
	result.access, result.expires = access, a.now().Add(time.Duration(lifetime)*time.Second)
	if exchange {
		id, ok := jsonString(fields["id_token"])
		if !ok || !bearerText(id) || result.refresh == "" {
			return result, portal.ErrUnavailable
		}
		result.id = id
	}
	return result, nil
}

func (a *phoneAuthentik) userInfo(ctx context.Context, access string) (string, error) {
	if !bearerText(access) {
		return "", portal.ErrDenied
	}
	status, body, err := a.call(ctx, http.MethodGet, "/application/o/userinfo/", nil, access)
	if err != nil {
		return "", err
	}
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		return "", portal.ErrDenied
	}
	if status != http.StatusOK {
		return "", portal.ErrUnavailable
	}
	username, allowed := parseUserInfo(body, a.subject)
	if !allowed {
		return "", portal.ErrDenied
	}
	return username, nil
}

func (a *phoneAuthentik) revoke(ctx context.Context, refresh string) error {
	status, body, err := a.call(ctx, http.MethodPost, "/application/o/revoke/", url.Values{
		"token": {refresh}, "token_type_hint": {"refresh_token"},
	}, "")
	if err != nil || status != http.StatusOK {
		return portal.ErrUnavailable
	}
	fields, err := jsonObject(body)
	if err != nil || len(fields) != 0 {
		return portal.ErrUnavailable
	}
	return nil
}

// A 200 at revoke is also the response for an unknown token. Only the exact
// invalid_grant reply from a new refresh proves refusal. If proof instead
// rotates the token, hand the replacement back so a retry can revoke it.
func (a *phoneAuthentik) revokeAndProve(ctx context.Context, refresh string) (phoneTokens, error) {
	if err := a.revoke(ctx, refresh); err != nil {
		return phoneTokens{}, err
	}
	tokens, err := a.refresh(ctx, refresh)
	if errors.Is(err, errPhoneInvalidGrant) {
		return phoneTokens{}, nil
	}
	return tokens, portal.ErrUnavailable
}

func (a *phoneAuthentik) call(ctx context.Context, method, path string, form url.Values, token string) (int, []byte, error) {
	// The paths are constants in the methods above. There is no discovery, URL
	// input from Authentik responses, alternate issuer, cookie jar or retry.
	var body io.Reader
	if form != nil {
		form.Set("client_id", a.oauth.ClientID)
		form.Set("client_secret", a.oauth.ClientSecret)
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, a.origin+path, body)
	if err != nil {
		return 0, nil, portal.ErrUnavailable
	}
	req.GetBody = nil
	req.Header.Set("Accept", "application/json")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := a.client.Do(req)
	if err != nil || res.Body == nil {
		return 0, nil, portal.ErrUnavailable
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		return res.StatusCode, nil, nil
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusBadRequest {
		return 0, nil, portal.ErrUnavailable
	}
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || res.ContentLength > phoneProviderLimit {
		return 0, nil, portal.ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, phoneProviderLimit+1))
	if err != nil || len(raw) > phoneProviderLimit {
		return 0, nil, portal.ErrUnavailable
	}
	return res.StatusCode, raw, nil
}
