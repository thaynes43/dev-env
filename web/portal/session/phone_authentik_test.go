package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/web/portal"
)

const (
	testPhoneOrigin  = "https://approve.approval.test:9443"
	testPhoneRP      = "approve.approval.test"
	testPhoneIssuer  = "https://identity.approval.test:9444/application/o/approval-private/"
	testPhoneSubject = "synthetic-approval-owner"
	testPhoneRefresh = "synthetic-phone-grant-canary"
	testPhoneAccess  = "synthetic-ephemeral-access-canary"
)

var testPhonePerson = portal.Principal{Issuer: testPhoneIssuer, Subject: testPhoneSubject}

type phoneProviderFixture struct {
	mu           sync.Mutex
	mode         string
	infoMode     string
	proofNoop    bool
	idToken      string
	onExchange   func(context.Context)
	onRefresh    func(context.Context, string)
	onRotated    func(context.Context)
	replacement  map[string]string
	issuedAccess map[string]bool
	revoked      map[string]bool
	refreshes    []string
	calls        []string
	revokes      []string
	exchanges    int
}

func newPhoneProviderFixture(t *testing.T, now func() time.Time) (*phoneProviderFixture, *phoneAuthentik) {
	t.Helper()
	fixture := &phoneProviderFixture{
		idToken: "synthetic-id", replacement: make(map[string]string),
		issuedAccess: map[string]bool{testPhoneAccess: true}, revoked: make(map[string]bool),
	}
	provider, err := newPhoneAuthentik(testPhonePerson, "synthetic-approval-client", "synthetic-client-canary", testPhoneOrigin, fixture, now)
	if err != nil {
		t.Fatal("construct disposable provider")
	}
	return fixture, provider
}

func (f *phoneProviderFixture) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, r.Method+" "+r.URL.Path)
	mode, infoMode, block, rotated, idToken := f.mode, f.infoMode, f.onRefresh, f.onRotated, f.idToken
	exchange := f.onExchange
	f.mu.Unlock()
	if r.URL.Host != "identity.approval.test:9444" || r.URL.Scheme != "https" || r.URL.RawQuery != "" {
		return nil, errors.New("unexpected identity destination")
	}
	if r.Method == http.MethodPost {
		if r.ParseForm() != nil || r.PostForm.Get("client_id") != "synthetic-approval-client" ||
			r.PostForm.Get("client_secret") != "synthetic-client-canary" {
			return phoneProviderResponse(http.StatusUnauthorized, "application/json", `{}`), nil
		}
	}
	if r.URL.Path == "/application/o/userinfo/" {
		switch infoMode {
		case "no-group":
			return phoneProviderResponse(http.StatusOK, "application/json", `{"sub":"synthetic-approval-owner","portal_is_active":true,"portal_is_admin":false}`), nil
		case "inactive":
			return phoneProviderResponse(http.StatusOK, "application/json", `{"sub":"synthetic-approval-owner","portal_is_active":false,"portal_is_admin":true}`), nil
		case "wrong-subject":
			return phoneProviderResponse(http.StatusOK, "application/json", `{"sub":"somebody-else","portal_is_active":true,"portal_is_admin":true}`), nil
		case "duplicate":
			return phoneProviderResponse(http.StatusOK, "application/json", `{"sub":"somebody-else","sub":"synthetic-approval-owner","portal_is_active":true,"portal_is_admin":true}`), nil
		case "userinfo-redirect":
			return phoneProviderRedirect(), nil
		case "userinfo-down":
			return phoneProviderResponse(http.StatusServiceUnavailable, "application/json", "{}"), nil
		}
		access, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		f.mu.Lock()
		issued := f.issuedAccess[access]
		f.mu.Unlock()
		if r.Method != http.MethodGet || !bearer || !issued {
			return phoneProviderResponse(http.StatusUnauthorized, "application/json", "{}"), nil
		}
		return phoneProviderResponse(http.StatusOK, "application/json", `{"sub":"synthetic-approval-owner","preferred_username":"synthetic-owner","portal_is_active":true,"portal_is_admin":true}`), nil
	}
	switch mode {
	case "down":
		return nil, errors.New("network refused " + testPhoneRefresh)
	case "slow":
		<-r.Context().Done()
		return nil, r.Context().Err()
	case "oversized":
		return phoneProviderResponse(http.StatusOK, "application/json", strings.Repeat(" ", phoneProviderLimit+1)), nil
	case "wrong-type":
		return phoneProviderResponse(http.StatusOK, "text/plain", "{}"), nil
	case "redirect":
		return phoneProviderRedirect(), nil
	}
	if r.URL.Path == "/application/o/revoke/" && r.Method == http.MethodPost {
		f.mu.Lock()
		f.revokes = append(f.revokes, r.PostForm.Get("token"))
		if !f.proofNoop && r.PostForm.Get("token_type_hint") == "refresh_token" {
			f.revoked[r.PostForm.Get("token")] = true
		}
		f.mu.Unlock()
		return phoneProviderResponse(http.StatusOK, "application/json", "{}"), nil
	}
	if r.URL.Path != authentikTokenPath || r.Method != http.MethodPost {
		return nil, errors.New("unexpected provider operation")
	}
	if r.PostForm.Get("grant_type") == "authorization_code" {
		if len(r.PostForm.Get("code_verifier")) != 43 || r.PostForm.Get("redirect_uri") != testPhoneOrigin+phoneLoginCallback {
			return phoneProviderResponse(http.StatusBadRequest, "application/json", `{"error":"invalid_grant"}`), nil
		}
		if exchange != nil {
			exchange(r.Context())
		}
		if code := r.PostForm.Get("code"); code != "synthetic-code" && code != "synthetic-other-code" {
			return phoneProviderResponse(http.StatusBadRequest, "application/json", `{"error":"invalid_grant"}`), nil
		}
		f.mu.Lock()
		f.exchanges++
		access, refresh := testPhoneAccess, testPhoneRefresh
		if f.exchanges > 1 {
			access = fmt.Sprintf("%s-%d", access, f.exchanges)
			refresh = fmt.Sprintf("%s-%d", refresh, f.exchanges)
		}
		f.issuedAccess[access] = true
		f.mu.Unlock()
		return phoneProviderResponse(http.StatusOK, "application/json", fmt.Sprintf(
			`{"token_type":"Bearer","expires_in":300,"access_token":%q,"refresh_token":%q,"id_token":%q}`,
			access, refresh, idToken)), nil
	}
	refresh := r.PostForm.Get("refresh_token")
	f.mu.Lock()
	f.refreshes = append(f.refreshes, refresh)
	f.mu.Unlock()
	if block != nil {
		block(r.Context(), refresh)
	}
	f.mu.Lock()
	revoked, replacement := f.revoked[refresh], f.replacement[refresh]
	if !revoked && replacement != "" {
		f.revoked[refresh] = true
	}
	f.mu.Unlock()
	switch {
	case mode == "invalid-grant-with-token":
		return phoneProviderResponse(http.StatusBadRequest, "application/json",
			`{"error":"invalid_grant","request_id":"synthetic-request-id","access_token":"synthetic"}`), nil
	case revoked:
		return phoneProviderResponse(http.StatusBadRequest, "application/json",
			`{"error":"invalid_grant","error_description":"Invalid grant","request_id":"synthetic-request-id"}`), nil
	case mode == "invalid-grant":
		return phoneProviderResponse(http.StatusBadRequest, "application/json", `{"error":"invalid_grant"}`), nil
	}
	if mode == "wrong-token-type" {
		return phoneProviderResponse(http.StatusOK, "application/json", `{"token_type":"Other","expires_in":300,"access_token":"synthetic"}`), nil
	}
	if replacement != "" {
		if rotated != nil {
			rotated(r.Context())
		}
		return phoneProviderResponse(http.StatusOK, "application/json", fmt.Sprintf(
			`{"token_type":"Bearer","expires_in":300,"access_token":%q,"refresh_token":%q}`, testPhoneAccess, replacement)), nil
	}
	return phoneProviderResponse(http.StatusOK, "application/json", fmt.Sprintf(
		`{"token_type":"Bearer","expires_in":300,"access_token":%q}`, testPhoneAccess)), nil
}

func (f *phoneProviderFixture) sentRevoke(grant string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, token := range f.revokes {
		if token == grant {
			return true
		}
	}
	return false
}

func phoneProviderRedirect() *http.Response {
	// A 303 permits Go's default client to follow a POST even when the
	// source request body cannot be replayed. The fixture records the hop.
	res := phoneProviderResponse(http.StatusSeeOther, "application/json", "{}")
	res.Header.Set("Location", "https://escape.invalid/collect")
	return res
}

func phoneProviderResponse(status int, media, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {media}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestPhoneAuthentikCodeRefreshAndRevoke(t *testing.T) {
	ctx := context.Background()
	f, provider := newPhoneProviderFixture(t, time.Now)
	url, err := url.Parse(provider.authorization(Login{State: "state", Nonce: "nonce", Verifier: strings.Repeat("v", 43)}))
	if err != nil {
		t.Fatal("malformed authorization URL")
	}
	q := url.Query()
	if url.Host != "identity.approval.test:9444" || url.Path != "/application/o/authorize/" ||
		q.Get("scope") != "openid profile offline_access" || q.Get("code_challenge_method") != "S256" ||
		q.Get("state") != "state" || q.Get("nonce") != "nonce" || q.Get("prompt") != "login" || q.Get("max_age") != "0" ||
		strings.Contains(url.String(), "canary") {
		t.Fatal("wrong authorization contract")
	}
	tokens, err := provider.exchange(ctx, "synthetic-code", strings.Repeat("v", 43))
	if err != nil || tokens.access != testPhoneAccess || tokens.refresh != testPhoneRefresh || tokens.id == "" {
		t.Fatal("code exchange lost the offline grant")
	}
	tokens, err = provider.refresh(ctx, testPhoneRefresh)
	if err != nil || tokens.access != testPhoneAccess || tokens.refresh != "" {
		t.Fatal("ordinary refresh with omitted token was refused")
	}
	f.replacement[testPhoneRefresh] = "synthetic-replacement"
	tokens, err = provider.refresh(ctx, testPhoneRefresh)
	if err != nil || tokens.refresh != "synthetic-replacement" {
		t.Fatal("rotated grant was lost")
	}

	f.proofNoop = true
	if _, err := provider.revokeAndProve(ctx, tokens.refresh); !errors.Is(err, portal.ErrUnavailable) {
		t.Fatal("accepted revoke acknowledgement without refresh refusal")
	}
	f.proofNoop = false
	if _, err := provider.revokeAndProve(ctx, tokens.refresh); err != nil {
		t.Fatal("did not recognize invalid_grant proof")
	}
	if _, err := provider.refresh(ctx, tokens.refresh); !errors.Is(err, errPhoneInvalidGrant) {
		t.Fatal("revoked grant was usable")
	}
	if _, err := provider.userInfo(ctx, testPhoneAccess); err != nil {
		t.Fatal("fixture must retain already-issued access for the revocation proof")
	}
	for _, mode := range []string{"down", "slow", "oversized", "wrong-type", "redirect", "wrong-token-type", "invalid-grant-with-token"} {
		t.Run(mode, func(t *testing.T) {
			f, provider := newPhoneProviderFixture(t, time.Now)
			f.mode, provider.client.Timeout = mode, 40*time.Millisecond
			if _, err := provider.refresh(ctx, testPhoneRefresh); !errors.Is(err, portal.ErrUnavailable) ||
				strings.Contains(fmt.Sprint(err), "canary") || len(f.calls) != 1 {
				t.Fatal("provider failure leaked, redirected, retried or succeeded")
			}
		})
	}
}
