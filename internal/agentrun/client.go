package agentrun

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/version"
)

// Retries. A request that could not be sent, or that the API answered 502, 503
// or 504, is tried again after 1 s and then 2 s. Every route plan 01 calls is
// safe to repeat: GETs read, a DELETE of a session already being reaped
// answers 202 again, and a create carries an idempotency key, so a retry of
// one whose answer was lost gets the same session back (V-03, D-46).
var retryDelays = []time.Duration{time.Second, 2 * time.Second}

// maxResponse bounds what agent-run reads of an answer.
const maxResponse = 8 << 20

// fleetResourcesHeader marks one fleet call that opts into Pod spec resources.
// The value is only the presence of the key. Other calls leave it unset.
type fleetResourcesHeader struct{}

// sessionTaskClaimsHeader opts only explicit show reads into the claim join.
type sessionTaskClaimsHeader struct{}

type coordinatorLimitsHeader struct{}

func withCoordinatorLimits(ctx context.Context) context.Context {
	return context.WithValue(ctx, coordinatorLimitsHeader{}, true)
}

// grantTaskClaimsHeader is scoped to the explicit grant show request.
type grantTaskClaimsHeader struct{}

func withSessionTaskClaims(ctx context.Context) context.Context {
	return context.WithValue(ctx, sessionTaskClaimsHeader{}, true)
}

func withFleetResources(ctx context.Context) context.Context {
	return context.WithValue(ctx, fleetResourcesHeader{}, true)
}

type usageCaptureHeader struct{}

func withUsageCapture(ctx context.Context) context.Context {
	return context.WithValue(ctx, usageCaptureHeader{}, true)
}

// call sends one request to the API and decodes a 2xx answer into out. It
// returns the status code, or an *exitError that says what went wrong in
// words, with the exit code for its kind.
func (a *app) call(ctx context.Context, c *conn, method, path string, query url.Values, body, out any) (int, error) {
	return a.callWith(ctx, c, method, path, query, body, out, true)
}

// callOnce is call without retries, for a request that must not be sent
// twice: a message (D-65) may have reached its session even when the answer
// is lost.
func (a *app) callOnce(ctx context.Context, c *conn, method, path string, body, out any) (int, error) {
	return a.callWith(ctx, c, method, path, nil, body, out, false)
}

// errOversizeResponse is send's answer when a fenced connection's body is
// larger than maxResponse.
var errOversizeResponse = errors.New("the API response exceeds the size limit")

// A one-shot request (retry false: msg, canary create and the --once reads) is
// never repeated by agent-run. It exits ExitRetry ("try again later") only when
// nothing was sent: a token that could not be had, a port-forward that never
// came up, or a connection that was never made (nothingSent). Once it was sent,
// no confirmed answer exits ExitUnconfirmed, and a request that may have taken
// effect says not to repeat it (history-06).
func unconfirmed(method, path, detail string) error {
	if method == http.MethodGet {
		return fail(ExitUnconfirmed, "no confirmed answer to %s %s: %s; agent-run sent this one-shot request at most once and did not repeat it", method, path, detail)
	}
	return fail(ExitUnconfirmed, "no confirmed answer to %s %s: %s; agent-run sent this one-shot request at most once and did not repeat it. It may have taken effect: do not repeat it; observe its result first", method, path, detail)
}

// oneShotRefusal maps a non-2xx answer to a one-shot request. A 5xx is no
// confirmed answer; a 429 is a refusal. Other answers map as refusal does.
// nothingSent reports whether a transport error proves the request never left
// agent-run: the connection was never made (a refused or timed-out dial, or a
// name that did not resolve). Anything later (a TLS handshake, a reset, a lost
// answer) may follow a request the API received, so it does not count.
func nothingSent(err error) bool {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

func oneShotRefusal(c *conn, method, path string, status int, raw []byte) error {
	if status < 500 && status != http.StatusTooManyRequests {
		return refusal(c, status, raw)
	}
	detail := fmt.Sprintf("the API answered %d %s", status, http.StatusText(status))
	var doc apiv1.ErrorResponse
	if json.Unmarshal(raw, &doc) == nil && doc.Error.Code != "" {
		detail = fmt.Sprintf("the API answered %d %s: %s", status, doc.Error.Code, doc.Error.Message)
	}
	if status == http.StatusTooManyRequests {
		return fail(ExitFailed, "%s %s was refused (%s); agent-run did not repeat this one-shot request", method, path, detail)
	}
	return unconfirmed(method, path, detail)
}

func (a *app) callWith(ctx context.Context, c *conn, method, path string, query url.Values, body, out any, retry bool) (int, error) {
	return a.callWithRetryObserver(ctx, c, method, path, query, body, out, retry, nil)
}

// callWithRetryObserver preserves callWith's retry policy and reports only
// retries that actually occur. Delegate decisions use this to explain a 409
// after an earlier attempt whose result may have been lost.
func (a *app) callWithRetryObserver(ctx context.Context, c *conn, method, path string, query url.Values, body, out any, retry bool, onRetry func(int, error)) (httpStatus int, callErr error) {
	var answer []byte
	if ctx.Value(operatorDiagnosticsKey{}) != nil {
		defer func() { callErr = safeOperatorError(ctx, httpStatus, answer, callErr) }()
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return 0, err
		}
	}
	target := c.url + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	for attempt := 0; ; attempt++ {
		status, headers, raw, err := a.sendWithHeaders(ctx, c, method, target, payload)
		answer = raw
		var ee *exitError
		if errors.As(err, &ee) {
			// A token that could not be read or minted: retrying changes nothing.
			return 0, err
		}
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return 0, fail(ExitAuth, "the API at %s has a certificate agent-run does not trust: %v; give its CA with --ca-file or %s (in the cluster, such as the v1 pod, the pinned CA is in ConfigMap %s/%s, key ca.crt)", c.url, certErr.Err, envCAFile, SessionNamespace, apiCAConfigMap)
		}
		// A one-shot write whose answer cannot be read may still have taken
		// effect; a read with an unreadable answer simply failed.
		writeOnce := !retry && method != http.MethodGet
		if errors.Is(err, errOversizeResponse) {
			if writeOnce {
				return status, unconfirmed(method, path, fmt.Sprintf("the response exceeds the %d-byte limit", maxResponse))
			}
			return status, fail(ExitFailed, "the API response exceeds the %d-byte limit", maxResponse)
		}
		retryable := err != nil || status == http.StatusBadGateway || status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout
		if retry && retryable && attempt < len(retryDelays) && ctx.Err() == nil && a.env.Sleep(ctx, retryDelays[attempt]) == nil {
			if onRetry != nil {
				onRetry(status, err)
			}
			continue
		}
		if err != nil {
			if !retry {
				if ctx.Err() != nil {
					return 0, unconfirmed(method, path, fmt.Sprintf("stopped: %v", ctx.Err()))
				}
				if nothingSent(err) {
					return 0, fail(ExitRetry, "could not reach the API at %s: %v; nothing was sent: the connection for %s %s was never made", c.url, err, method, path)
				}
				return 0, unconfirmed(method, path, fmt.Sprintf("could not complete the exchange with %s: %v", c.url, err))
			}
			if ctx.Err() != nil {
				return 0, fail(ExitFailed, "%s %s: stopped: %v", method, path, ctx.Err())
			}
			return 0, fail(ExitRetry, "could not reach the API at %s: %v", c.url, err)
		}
		if status/100 != 2 {
			if !retry {
				return status, oneShotRefusal(c, method, path, status, raw)
			}
			return status, refusal(c, status, raw)
		}
		if query.Get(apiv1.ClaudeAuthHistoryQuery) == apiv1.ClaudeAuthHistoryV1 &&
			headers.Get(apiv1.ClaudeAuthHistoryHeader) != apiv1.ClaudeAuthHistoryV1 {
			return status, fail(ExitFailed, "the operator does not offer the Claude auth history view")
		}
		if out != nil && (len(raw) > 0 || ctx.Value(operatorDiagnosticsKey{}) != nil) {
			if err := json.Unmarshal(raw, out); err != nil {
				if writeOnce {
					return status, unconfirmed(method, path, fmt.Sprintf("the answer is not the expected JSON: %v", err))
				}
				return status, fail(ExitFailed, "the API answered %s %s with a body that is not the expected JSON: %v", method, path, err)
			}
		}
		return status, nil
	}
}

// send makes one attempt. A transport failure comes back as a plain error;
// a failure to get a token as an *exitError.
func (a *app) send(ctx context.Context, c *conn, method, target string, payload []byte) (int, []byte, error) {
	status, _, raw, err := a.sendWithHeaders(ctx, c, method, target, payload)
	return status, raw, err
}

func (a *app) sendWithHeaders(ctx context.Context, c *conn, method, target string, payload []byte) (int, http.Header, []byte, error) {
	tok, err := c.token.Token(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	var rd io.Reader
	if payload != nil {
		rd = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return 0, nil, nil, fail(ExitUsage, "%v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", BinaryName+"/"+version.Get().Version)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// This client reads provider-reported usage and attribution (DESIGN-018);
	// an older operator ignores the header.
	req.Header.Set(apiv1.AttributionHeader, apiv1.AttributionProvider)
	req.Header.Set(apiv1.TaskOutcomeHeader, apiv1.TaskOutcomeV1)
	if ctx.Value(coordinatorLimitsHeader{}) != nil {
		req.Header.Set(apiv1.CallerPolicyLimitsHeader, apiv1.CallerPolicyLimitsV1)
	}
	// This client decodes the task budget stall signal (decision 94); an
	// older operator ignores the header and an older client never sends it.
	req.Header.Set(apiv1.TaskBudgetStallHeader, apiv1.TaskBudgetStallV1)
	if ctx.Value(grantTaskClaimsHeader{}) != nil {
		req.Header.Set(apiv1.GrantTaskClaimsHeader, apiv1.GrantTaskClaimsV1)
	}
	if ctx.Value(sessionTaskClaimsHeader{}) != nil {
		req.Header.Set(apiv1.SessionTaskClaimsHeader, apiv1.SessionTaskClaimsV1)
	}
	if ctx.Value(fleetResourcesHeader{}) != nil {
		req.Header.Set(apiv1.FleetHeader, apiv1.FleetResourcesV1)
	}
	if ctx.Value(usageCaptureHeader{}) != nil {
		req.Header.Set(apiv1.UsageCaptureHeader, apiv1.UsageCaptureDirectV1)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	limit := int64(maxResponse)
	if c.rejectOversizeResponse {
		limit++
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		return 0, nil, nil, err
	}
	if c.rejectOversizeResponse && len(raw) > maxResponse {
		return resp.StatusCode, nil, nil, errOversizeResponse
	}
	return resp.StatusCode, resp.Header, raw, nil
}

// flagOf names a request field by the flag that sets it, so a refusal points
// at what the caller typed.
var flagOf = map[string]string{
	"repo":            "--repo",
	"base":            "--base",
	"agent":           "--agent",
	"model":           "--model",
	"title":           "--title",
	"effort":          "--effort",
	"prompt":          "-p",
	"size":            "--size",
	"profile":         "--profile",
	"limits.timeout":  "--timeout",
	"limits.maxTurns": "--max-turns",
	"idempotencyKey":  "--idempotency-key",
}

// refusal turns an API error into a message and an exit code (D-46's codes).
func refusal(c *conn, status int, raw []byte) error {
	var doc apiv1.ErrorResponse
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Error.Code == "" {
		snippet := strings.TrimSpace(string(raw))
		if len(snippet) > 200 {
			snippet = snippet[:200] + "..."
		}
		code := ExitFailed
		switch {
		case status == http.StatusUnauthorized || status == http.StatusForbidden:
			code = ExitAuth
		case status == http.StatusNotFound:
			code = ExitNotFound
		case status == http.StatusTooManyRequests || status >= 500:
			code = ExitRetry
		}
		return fail(code, "the API answered %d %s, not an API error: %s", status, http.StatusText(status), firstOf(snippet, "(no body)"))
	}
	e := doc.Error
	tag := fmt.Sprintf("(%d %s)", status, e.Code)
	switch status {
	case http.StatusUnauthorized:
		return fail(ExitAuth, "the API did not accept the token %s: %s\nagent-run sent %s; it must be a ServiceAccount token for the audience %s",
			tag, e.Message, c.token.Describe(), apiv1.TokenAudience)
	case http.StatusForbidden:
		return fail(ExitAuth, "not allowed %s: %s", tag, e.Message)
	case http.StatusNotFound:
		return fail(ExitNotFound, "%s %s", e.Message, tag)
	case http.StatusTooManyRequests:
		return fail(ExitRetry, "%s %s", e.Message, tag)
	case http.StatusServiceUnavailable:
		return fail(ExitRetry, "the operator is unavailable %s: %s; try again shortly", tag, e.Message)
	case http.StatusInternalServerError:
		return fail(ExitFailed, "the operator failed %s: %s", tag, e.Message)
	}
	if len(e.Fields) == 0 {
		return fail(ExitFailed, "the API refused the request %s: %s", tag, e.Message)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "the API refused the request %s:", tag)
	for _, f := range e.Fields {
		name := f.Field
		if fl, ok := flagOf[f.Field]; ok {
			name = fl
		}
		if name == "" {
			fmt.Fprintf(&b, "\n  %s", f.Message)
		} else {
			fmt.Fprintf(&b, "\n  %s: %s", name, f.Message)
		}
	}
	return fail(ExitFailed, "%s", b.String())
}
