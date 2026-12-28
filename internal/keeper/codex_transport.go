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
	refresh(context.Context, secretValue) (codexRefreshTokens, error)
}

// codexRefreshTokens is what a 200 reply supplied. ID and Refresh are empty when
// the reply left them out (absent, null or ""): the worker keeps the stored
// value. The pinned client does that for absent and null only; for "" it aborts
// on an empty id_token and stores an empty refresh_token, so the keeper is
// deliberately more lenient there. Access is never empty. UnknownField only
// reports that the reply held a member this keeper does not read; it never
// names it.
type codexRefreshTokens struct {
	ID, Access, Refresh secretValue
	UnknownField        bool
}

// codexRefreshReply is the 200 body. token_type, scope and expires_in are read
// by no one; raw JSON lets a value of any type through, as the pinned client
// ignores them.
type codexRefreshReply struct {
	ID      string          `json:"id_token"`
	Access  string          `json:"access_token"`
	Refresh string          `json:"refresh_token"`
	Type    json.RawMessage `json:"token_type,omitempty"`
	Expires json.RawMessage `json:"expires_in,omitempty"`
	Scope   json.RawMessage `json:"scope,omitempty"`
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

func (t *codexHTTPRefresh) refresh(ctx context.Context, token secretValue) (codexRefreshTokens, error) {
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
	// The tolerant decode decides acceptance: it ignores unknown members, like
	// the pinned client, and still refuses duplicates, trailing documents and
	// wrong types. A strict decode of the same bytes only sets the evidence flag.
	var tokens codexRefreshReply
	if codexauth.DecodeTolerant(data, &tokens) != nil {
		return codexHTTPFailure(codexRefreshDecode)
	}
	switch {
	case tokens.Access == "":
		return codexHTTPFailure(codexRefreshMissing)
	case len(tokens.Refresh) > codexauth.MaxTokenBytes:
		return codexHTTPFailure(codexRefreshTokenSize)
	}
	var strict codexRefreshReply
	unknown := codexauth.DecodeStrict(data, &strict) != nil
	return codexRefreshTokens{ID: newSecretValue(tokens.ID), Access: newSecretValue(tokens.Access), Refresh: newSecretValue(tokens.Refresh), UnknownField: unknown}, nil
}

func codexHTTPFailure(reason codexRefreshOutcome) (codexRefreshTokens, error) {
	return codexRefreshTokens{}, codexRefreshAttemptError{reason, errCodexRefresh}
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
