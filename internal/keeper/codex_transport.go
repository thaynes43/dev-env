package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

// Pinned primary source: openai/codex d27764b82f7118f674371e6d6e76271d9d606edb,
// codex-rs/login/src/{auth/manager.rs,oauth/client.rs}. Native refresh uses JSON,
// unlike the form-encoded authorization-code exchange handled by the login CLI.
const (
	codexTokenURL       = "https://auth.openai.com/oauth/token"
	codexClientID       = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexRequestTimeout = 3 * time.Second
	codexSafetyMargin   = 2 * time.Second
	codexRequestBudget  = codexRequestTimeout + codexSaveTimeout + codexSafetyMargin
)

var errCodexRefresh = errors.New("codex refresh requires a fresh login")

type codexRefreshTransport interface {
	refresh(context.Context, secretValue) (secretValue, secretValue, secretValue, error)
}

type codexHTTPRefresh struct {
	Client   *http.Client
	endpoint string
}

func newCodexHTTPRefresh() *codexHTTPRefresh {
	return &codexHTTPRefresh{endpoint: codexTokenURL, Client: &http.Client{
		Timeout:       codexRequestTimeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		Transport:     &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: time.Second}).DialContext, TLSHandshakeTimeout: time.Second, ResponseHeaderTimeout: 2 * time.Second, DisableKeepAlives: true},
	}}
}

func (t *codexHTTPRefresh) refresh(ctx context.Context, token secretValue) (secretValue, secretValue, secretValue, error) {
	var body struct {
		Grant   string `json:"grant_type"`
		Client  string `json:"client_id"`
		Refresh string `json:"refresh_token"`
	}
	body.Grant, body.Client, body.Refresh = "refresh_token", codexClientID, token.Reveal()
	raw, _ := json.Marshal(body)
	c, cancel := context.WithTimeout(ctx, codexRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(c, http.MethodPost, t.endpoint, strings.NewReader(string(raw)))
	if err != nil {
		return codexHTTPFailure(codexRefreshRequest)
	}
	req.Header.Set("Content-Type", "application/json")
	// One POST only. No redirect, idempotency header, response-body logging or
	// retry, even on network errors: the old refresh token may already be spent.
	resp, err := t.Client.Do(req)
	if err != nil {
		return codexHTTPFailure(codexRefreshIOReason(err, codexRefreshNetwork))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return codexHTTPFailure(codexRefreshStatusReason(resp.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, codexauth.MaxBytes+1))
	if err != nil {
		return codexHTTPFailure(codexRefreshIOReason(err, codexRefreshBody))
	}
	if len(data) > codexauth.MaxBytes {
		return codexHTTPFailure(codexRefreshBody)
	}
	var tokens struct {
		ID      string          `json:"id_token"`
		Access  string          `json:"access_token"`
		Refresh string          `json:"refresh_token"`
		Type    string          `json:"token_type,omitempty"`
		Expires json.RawMessage `json:"expires_in,omitempty"`
		Scope   string          `json:"scope,omitempty"`
	}
	switch {
	case codexauth.DecodeStrict(data, &tokens) != nil:
		return codexHTTPFailure(codexRefreshDecode)
	case tokens.ID == "" || tokens.Access == "" || tokens.Refresh == "":
		return codexHTTPFailure(codexRefreshMissing)
	case len(tokens.Refresh) > codexauth.MaxTokenBytes:
		return codexHTTPFailure(codexRefreshTokenSize)
	case tokens.Refresh == token.Reveal():
		return codexHTTPFailure(codexRefreshSameToken)
	}
	return newSecretValue(tokens.ID), newSecretValue(tokens.Access), newSecretValue(tokens.Refresh), nil
}

func codexHTTPFailure(reason codexRefreshOutcome) (secretValue, secretValue, secretValue, error) {
	return secretValue{}, secretValue{}, secretValue{}, codexRefreshAttemptError{reason, errCodexRefresh}
}

func codexRefreshIOReason(err error, fallback codexRefreshOutcome) codexRefreshOutcome {
	var timedOut net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return codexRefreshCanceled
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timedOut) && timedOut.Timeout():
		return codexRefreshTimeout
	default:
		return fallback
	}
}

func codexRefreshStatusReason(status int) codexRefreshOutcome {
	switch status {
	case http.StatusBadRequest:
		return codexRefreshHTTP400
	case http.StatusUnauthorized:
		return codexRefreshHTTP401
	case http.StatusForbidden:
		return codexRefreshHTTP403
	case http.StatusTooManyRequests:
		return codexRefreshHTTP429
	}
	switch status / 100 {
	case 1:
		return codexRefreshHTTP1xx
	case 2:
		return codexRefreshHTTP2xx
	case 3:
		return codexRefreshHTTP3xx
	case 4:
		return codexRefreshHTTP4xx
	case 5:
		return codexRefreshHTTP5xx
	default:
		return codexRefreshHTTPOther
	}
}
