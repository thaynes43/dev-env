// Package oauthclient drives the MCP OAuth exchange in local integration tests.
package oauthclient

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

type Client struct {
	HTTP         *http.Client
	AuthorizeURL string
	TokenURL     string
	ID           string
	Secret       string
	Redirect     string
	Resource     string
	Scope        string
}

type Grant struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	Error        string `json:"error"`
}

func Challenge(verifier string) string {
	digest := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(digest[:])
}

// AuthorizationRequest lets a test use the same client with a local browser
// flow or a throwaway issuer. Tests choose whether to follow redirects.
func (c Client) AuthorizationRequest(ctx context.Context, challenge, method, state string) (*http.Request, error) {
	values := url.Values{
		"response_type": {"code"},
		"client_id":     {c.ID},
		"redirect_uri":  {c.Redirect},
		"resource":      {c.Resource},
		"scope":         {c.Scope},
		"state":         {state},
	}
	if challenge != "" {
		values.Set("code_challenge", challenge)
		values.Set("code_challenge_method", method)
	}
	return http.NewRequestWithContext(ctx, http.MethodGet, c.AuthorizeURL+"?"+values.Encode(), nil)
}

func (c Client) Exchange(ctx context.Context, code, verifier string) (Grant, int, error) {
	values := url.Values{
		"grant_type":   {"authorization_code"},
		"code":         {code},
		"redirect_uri": {c.Redirect},
		"resource":     {c.Resource},
	}
	if verifier != "" {
		values.Set("code_verifier", verifier)
	}
	return c.token(ctx, values)
}

func (c Client) Refresh(ctx context.Context, refresh string) (Grant, int, error) {
	return c.token(ctx, url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {refresh},
		"resource":      {c.Resource},
	})
}

func (c Client) token(ctx context.Context, values url.Values) (Grant, int, error) {
	var grant Grant
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(values.Encode()))
	if err != nil {
		return grant, 0, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(c.ID, c.Secret)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return grant, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(resp.Body).Decode(&grant); err != nil {
		return Grant{}, resp.StatusCode, fmt.Errorf("decode token response with HTTP %d: %w", resp.StatusCode, err)
	}
	return grant, resp.StatusCode, nil
}
