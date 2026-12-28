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
// deliberately more lenient there. Access is never empty. The flags are evidence
// only: the reply held a member this keeper does not read, or a token_type or
// scope that was neither a string nor null. They never carry a name or a value.
type codexRefreshTokens struct {
	ID, Access, Refresh secretValue
	UnknownField        bool
	TokenTypeNotText    bool
	ScopeNotText        bool
}

// decodeCodexReply reads a 200 body by exact member name, as the pinned client
// does. Decoding into a struct would not: encoding/json also matches a name that
// differs in case or by a Unicode fold (REFRESH_TOKEN, refre\u017fh_token), the
// last match wins, and the duplicate check compares exact names. An empty alias
// could then hide a new refresh token or an ID token for another account. Here
// an alias is one more unknown member. DecodeTolerant still bounds size and
// nesting and refuses a duplicate member or a trailing document.
func decodeCodexReply(data []byte) (codexRefreshTokens, error) {
	var members map[string]json.RawMessage
	if codexauth.DecodeTolerant(data, &members) != nil {
		return codexRefreshTokens{}, errCodexRefresh
	}
	var got codexRefreshTokens
	for name := range members {
		switch name {
		case "id_token", "access_token", "refresh_token", "token_type", "expires_in", "scope":
		default:
			got.UnknownField = true
		}
	}
	for name, token := range map[string]*secretValue{"id_token": &got.ID, "access_token": &got.Access, "refresh_token": &got.Refresh} {
		text, ok := codexReplyText(members[name])
		if !ok {
			return codexRefreshTokens{}, errCodexRefresh
		}
		*token = newSecretValue(text)
	}
	_, typeOK := codexReplyText(members["token_type"])
	_, scopeOK := codexReplyText(members["scope"])
	got.TokenTypeNotText, got.ScopeNotText = !typeOK, !scopeOK
	return got, nil
}

// codexReplyText reads a member as text. Absent and null read as empty; any
// other type is not ok. No encoding/json error leaves here, as it can quote input.
func codexReplyText(raw json.RawMessage) (text string, ok bool) {
	if len(raw) == 0 {
		return "", true
	}
	ok = json.Unmarshal(raw, &text) == nil
	return text, ok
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
	tokens, err := decodeCodexReply(data)
	switch {
	case err != nil:
		return codexHTTPFailure(codexRefreshDecode)
	case tokens.Access.Empty():
		return codexHTTPFailure(codexRefreshMissing)
	case len(tokens.Refresh.Reveal()) > codexauth.MaxTokenBytes:
		return codexHTTPFailure(codexRefreshTokenSize)
	}
	return tokens, nil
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
