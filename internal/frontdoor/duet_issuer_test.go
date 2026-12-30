package frontdoor

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/thaynes43/dev-env/internal/frontdoor/testdata/oauthclient"
)

const (
	issuerClientID = "fixture-registered-client"
	issuerSecret   = "fixture-made-up-secret"
	issuerRedirect = "https://callback.example.test/mcp"
	issuerSubject  = "fixture-audit-subject"
	issuerKID      = "fixture-signing-key"
)

type throwawayIssuer struct {
	server *httptest.Server
	key    *rsa.PrivateKey
	signer jose.Signer

	mu        sync.Mutex
	resource  string
	active    bool
	codes     map[string]string
	refreshes map[string]bool
	next      int
}

func newThrowawayIssuer(t *testing.T, resource string) *throwawayIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	i := &throwawayIssuer{
		key: key, signer: fixtureSigner(t, jose.RS256, key, issuerKID),
		resource: resource, active: true, codes: map[string]string{}, refreshes: map[string]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /authorize", i.authorize)
	mux.HandleFunc("POST /token", i.token)
	i.server = httptest.NewTLSServer(mux)
	t.Cleanup(i.server.Close)
	return i
}

func fixtureSigner(t *testing.T, alg jose.SignatureAlgorithm, key any, kid string) jose.Signer {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: alg, Key: key}, new(jose.SignerOptions).WithHeader("kid", kid))
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func (i *throwawayIssuer) issuerURL() string {
	return i.server.URL + "/issuer/"
}

func (i *throwawayIssuer) client() oauthclient.Client {
	client := *i.server.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return oauthclient.Client{
		HTTP: &client, AuthorizeURL: i.server.URL + "/authorize", TokenURL: i.server.URL + "/token",
		ID: issuerClientID, Secret: issuerSecret, Redirect: issuerRedirect,
		Resource: i.resource, Scope: "openid dev-env-duet offline_access",
	}
}

func (i *throwawayIssuer) jwk() jose.JSONWebKey {
	return jose.JSONWebKey{Key: &i.key.PublicKey, KeyID: issuerKID, Algorithm: string(jose.RS256), Use: "sig"}
}

func (i *throwawayIssuer) authorize(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	challenge := query.Get("code_challenge")
	i.mu.Lock()
	defer i.mu.Unlock()
	if !i.active || query.Get("client_id") != issuerClientID || query.Get("redirect_uri") != issuerRedirect ||
		query.Get("response_type") != "code" || query.Get("resource") != i.resource ||
		query.Get("scope") != "openid dev-env-duet offline_access" ||
		query.Get("code_challenge_method") != "S256" || len(challenge) != 43 {
		writeJSON(w, http.StatusBadRequest, oauthclient.Grant{Error: "invalid_request"})
		return
	}
	i.next++
	code := "fixture-code-" + strconv.Itoa(i.next)
	i.codes[code] = challenge
	redirect := issuerRedirect + "?" + url.Values{"code": {code}, "state": {query.Get("state")}}.Encode()
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (i *throwawayIssuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, oauthclient.Grant{Error: "invalid_request"})
		return
	}
	client, secret, ok := r.BasicAuth()
	if !ok || client != issuerClientID || secret != issuerSecret || r.Form.Get("resource") != i.resource {
		writeJSON(w, http.StatusUnauthorized, oauthclient.Grant{Error: "invalid_client"})
		return
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	valid := false
	switch r.Form.Get("grant_type") {
	case "authorization_code":
		code, verifier := r.Form.Get("code"), r.Form.Get("code_verifier")
		challenge := i.codes[code]
		valid = i.active && challenge != "" && len(verifier) >= 43 && oauthclient.Challenge(verifier) == challenge &&
			r.Form.Get("redirect_uri") == issuerRedirect
		if valid {
			delete(i.codes, code)
		}
	case "refresh_token":
		refresh := r.Form.Get("refresh_token")
		valid = i.refreshes[refresh]
		if valid {
			delete(i.refreshes, refresh)
		}
	}
	if !valid {
		writeJSON(w, http.StatusBadRequest, oauthclient.Grant{Error: "invalid_grant"})
		return
	}
	i.next++
	suffix := strconv.Itoa(i.next)
	claims := i.claims("fixture-audit-jti-" + suffix)
	if !i.active {
		claims["aud"] = []string{issuerClientID}
	}
	signed, err := jwt.Signed(i.signer).Claims(claims).Serialize()
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	refresh := "fixture-refresh-" + suffix
	i.refreshes[refresh] = true
	writeJSON(w, http.StatusOK, oauthclient.Grant{AccessToken: signed, RefreshToken: refresh})
}

func (i *throwawayIssuer) claims(id string) map[string]any {
	now := time.Now().Unix()
	return map[string]any{
		"iss": i.issuerURL(), "sub": issuerSubject, "aud": []string{issuerClientID, i.resource},
		"azp": issuerClientID, "scope": "openid dev-env-duet offline_access",
		"iat": now, "exp": now + 300, "jti": id,
	}
}

func (i *throwawayIssuer) deactivate() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.active = false
}

func (i *throwawayIssuer) sign(t *testing.T, signer jose.Signer, mutate func(map[string]any)) string {
	t.Helper()
	claims := i.claims("fixture-audit-jti-test")
	if mutate != nil {
		mutate(claims)
	}
	signed, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func (i *throwawayIssuer) jwks(t *testing.T, keys ...jose.JSONWebKey) string {
	t.Helper()
	raw, err := json.Marshal(jose.JSONWebKeySet{Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}
