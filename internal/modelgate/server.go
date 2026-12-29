package modelgate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thaynes43/dev-env/internal/tokenfile"
)

const (
	upstreamURL = "https://api.anthropic.com"
	// Begin the lease at the operator request, not after its answer. This
	// leaves room for a bounded downstream write inside the 15-second limit.
	authLeaseDuration = 11 * time.Second
)

type Config struct {
	EnabledFile, APIKeyFile, WorkspaceID           string
	OperatorURL, OperatorCAFile, OperatorTokenFile string
	// Tests can intercept the fixed upstream request without using the public API.
	UpstreamTransport http.RoundTripper
}

type gate struct {
	cfg       Config
	operator  operatorClient
	upstream  http.RoundTripper
	audit     *log.Logger
	incoming  chan struct{}
	mu        sync.Mutex
	bySession map[string]int
	tripped   atomic.Bool
	poll      time.Duration
}

type auditCall struct {
	Session    string `json:"session,omitempty"`
	Model      string `json:"model,omitempty"`
	Status     int    `json:"status"`
	Input      int64  `json:"inputTokens"`
	Output     int64  `json:"outputTokens"`
	CacheWrite int64  `json:"cacheWriteTokens"`
	CacheRead  int64  `json:"cacheReadTokens"`
	Duration   int64  `json:"durationMs"`
	Outcome    string `json:"outcome"`
}

func New(cfg Config, audit io.Writer) (http.Handler, error) {
	operator, err := newOperatorClient(cfg.OperatorURL, cfg.OperatorCAFile, cfg.OperatorTokenFile)
	if err != nil {
		return nil, err
	}
	upstream := cfg.UpstreamTransport
	if upstream == nil {
		upstream = directTransport(nil)
	}
	return newGate(cfg, operator, upstream, audit)
}

func newGate(cfg Config, operator operatorClient, upstream http.RoundTripper, audit io.Writer) (*gate, error) {
	if cfg.EnabledFile == "" || cfg.APIKeyFile == "" || !strings.HasPrefix(cfg.WorkspaceID, "wrkspc_") ||
		!validCredential(cfg.WorkspaceID, 128) || cfg.WorkspaceID == "wrkspc_" {
		return nil, errors.New("model gate requires the enable switch, Console key file, and workspace ID")
	}
	if _, err := readAPIKey(cfg.APIKeyFile); err != nil {
		return nil, err
	}
	return &gate{
		cfg: cfg, operator: operator, upstream: upstream, audit: log.New(audit, "", 0),
		incoming: make(chan struct{}, 32), bySession: make(map[string]int), poll: 5 * time.Second,
	}, nil
}

func readAPIKey(path string) (string, error) {
	raw, err := tokenfile.Read(path, 512)
	key := strings.TrimSpace(string(raw))
	if err != nil || !strings.HasPrefix(key, "sk-ant-api") || !validCredential(key, 512) {
		return "", errors.New("the Claude Console API key is unavailable")
	}
	return key, nil
}

func (g *gate) enabled() bool {
	return !g.tripped.Load() && Enabled(g.cfg.EnabledFile)
}

func proxyError(w http.ResponseWriter, status int, message string) {
	kind := "api_error"
	switch status {
	case http.StatusUnauthorized:
		kind = "authentication_error"
	case http.StatusForbidden:
		kind = "permission_error"
	case http.StatusTooManyRequests:
		kind = "rate_limit_error"
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusMethodNotAllowed, http.StatusNotFound:
		kind = "invalid_request_error"
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Should-Retry", "false")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error", "error": map[string]string{"type": kind, "message": message},
	})
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	audit := auditCall{Status: http.StatusServiceUnavailable, Outcome: "refused"}
	defer func() {
		audit.Duration = time.Since(start).Milliseconds()
		data, _ := json.Marshal(audit)
		g.audit.Print(string(data))
	}()
	fail := func(status int, message string) {
		audit.Status = status
		proxyError(w, status, message)
	}
	w.Header().Set("Cache-Control", "no-store")
	if !g.enabled() {
		fail(http.StatusServiceUnavailable, "Claude Duet model gate is disabled")
		return
	}
	path, ok := modelPath(r)
	if !ok {
		fail(http.StatusNotFound, "model route is unavailable")
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		fail(http.StatusMethodNotAllowed, "model requests require POST")
		return
	}
	token := podBearer(r)
	if token == "" {
		fail(http.StatusUnauthorized, "a pod bearer token is required")
		return
	}
	select {
	case g.incoming <- struct{}{}:
		defer func() { <-g.incoming }()
	default:
		fail(http.StatusTooManyRequests, "model gate is busy")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), CallTimeout)
	defer cancel()
	check := OperatorRequest{Operation: OpAuthorize, PodToken: token}
	auth, status := g.operator.call(ctx, check)
	if status != http.StatusOK {
		fail(status, "model authorization refused")
		return
	}
	audit.Session = auth.Session
	release := g.acquire(auth.SessionUID)
	if release == nil {
		fail(http.StatusTooManyRequests, "model gate session is busy")
		return
	}
	defer release()
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Encoding")) != 0 {
		fail(http.StatusBadRequest, "model requests require uncompressed JSON")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		fail(http.StatusRequestEntityTooLarge, "model request body exceeds its size or time bound")
		return
	}
	opts, err := requestBody(raw, path, r.Header)
	if err != nil {
		fail(http.StatusBadRequest, "invalid or unsupported Claude Messages request")
		return
	}
	if _, ok := ModelPrice(opts.model); ok {
		audit.Model = opts.model
	}
	if !slices.Contains(auth.Models, opts.model) {
		fail(http.StatusForbidden, "model authorization refused")
		return
	}
	check.Model = opts.model
	if opts.metadata {
		// The pod cannot assign an upstream user ID. Preserve the other
		// fields as raw JSON, including system block order and tool schemas.
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			fail(http.StatusBadRequest, "invalid model request")
			return
		}
		delete(fields, "metadata")
		raw, err = json.Marshal(fields)
		if err != nil {
			fail(http.StatusBadRequest, "invalid model request")
			return
		}
	}
	key, err := readAPIKey(g.cfg.APIKeyFile)
	if err != nil || !g.enabled() {
		fail(http.StatusServiceUnavailable, "model gate unavailable")
		return
	}
	hold := check
	hold.Operation, hold.Count, hold.MaxOutput = OpReserve, opts.count, opts.maxOutput
	reserveStarted := time.Now()
	held, status := g.operator.call(ctx, hold)
	if status != http.StatusOK || !sameAuthorization(auth, held, opts.model) || !validCredential(held.Reservation, 64) {
		if status == http.StatusOK {
			status = http.StatusServiceUnavailable
		}
		fail(status, "model reservation refused")
		return
	}
	var usage *Usage
	defer func() {
		if usage != nil {
			if _, ok := ActualCost(opts.model, opts.maxOutput, opts.count, *usage); ok {
				audit.Input, audit.Output = usage.TotalInput(), usage.Output
				audit.CacheWrite, audit.CacheRead = usage.CacheWrite, usage.CacheRead
			} else {
				usage = nil
			}
		}
		_, status := g.operator.call(context.WithoutCancel(ctx), OperatorRequest{Operation: OpSettle, Reservation: held.Reservation, Usage: usage})
		switch {
		case status != http.StatusNoContent:
			audit.Outcome = "settlement_unconfirmed"
		case usage != nil:
			audit.Outcome = "settled"
		default:
			audit.Outcome = "reservation_retained"
		}
	}()

	ctx, stop := context.WithDeadline(ctx, held.Deadline)
	defer stop()
	if ctx.Err() != nil || !g.enabled() {
		fail(http.StatusServiceUnavailable, "model authorization ended")
		return
	}
	lease := time.AfterFunc(time.Until(reserveStarted.Add(authLeaseDuration)), stop)
	defer lease.Stop()
	go g.watch(ctx, stop, lease, held, check)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL+path, bytes.NewReader(raw))
	if err != nil {
		fail(http.StatusBadGateway, "model provider unavailable")
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if opts.stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	req.Header.Set("Anthropic-Version", "2023-06-01")
	if opts.betas != "" {
		req.Header.Set("Anthropic-Beta", opts.betas)
	}
	req.Header.Set("X-Api-Key", key)
	res, err := g.upstream.RoundTrip(req)
	if err != nil {
		fail(http.StatusBadGateway, "model provider unavailable")
		return
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK && (res.StatusCode < http.StatusBadRequest || res.StatusCode >= 600) {
		fail(http.StatusBadGateway, "invalid model provider response status")
		return
	}
	if !g.workspaceAllowed(ctx, res) {
		fail(http.StatusBadGateway, "model provider workspace could not be verified")
		return
	}
	if ctx.Err() != nil || !g.enabled() {
		fail(http.StatusServiceUnavailable, "model authorization ended")
		return
	}
	// The gate's projected token travels only to the operator. Read it
	// defensively here so neither a provider error nor a successful frame
	// can echo it, even while a projected volume is rotating.
	serviceToken, _ := tokenfile.Read(g.cfg.OperatorTokenFile, 8192)
	secrets := []string{key, token, strings.TrimSpace(string(serviceToken)), r.Header.Get("X-Api-Key")}
	if opts.stream && res.StatusCode == http.StatusOK {
		mimeType, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type"))
		if mimeType != "text/event-stream" {
			fail(http.StatusBadGateway, "model provider did not return an event stream")
			return
		}
		audit.Status = http.StatusOK
		usage = streamResponse(ctx, w, res, secrets)
		return
	}
	audit.Status, usage = plainResponse(w, res, opts, secrets)
}

// acquire also bounds unread request bodies on this replica. The operator's
// durable reservation independently limits in-flight upstream work across replicas.
func (g *gate) acquire(uid string) func() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.bySession[uid] >= MaxInFlight {
		return nil
	}
	g.bySession[uid]++
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.bySession[uid]--
		if g.bySession[uid] == 0 {
			delete(g.bySession, uid)
		}
	}
}

func (g *gate) workspaceAllowed(ctx context.Context, res *http.Response) bool {
	ids := res.Header.Values("Anthropic-Workspace-Id")
	if len(ids) == 1 && ids[0] == g.cfg.WorkspaceID {
		return true
	}
	// Anthropic can omit the workspace header on failures that occur before
	// the request resolves to an account. Keep the reservation and return no body.
	if len(ids) == 0 && res.StatusCode >= http.StatusBadRequest {
		return false
	}
	g.tripped.Store(true)
	_, _ = g.operator.call(context.WithoutCancel(ctx), OperatorRequest{Operation: OpTrip})
	return false
}

func sameAuthorization(first, next Authorization, model string) bool {
	return first.SessionUID == next.SessionUID && first.Session == next.Session && slices.Contains(next.Models, model)
}

func (g *gate) watch(ctx context.Context, stop context.CancelFunc, lease *time.Timer, held Authorization, req OperatorRequest) {
	ticker := time.NewTicker(g.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !g.enabled() {
				stop()
				return
			}
			started := time.Now()
			next, status := g.operator.call(ctx, req)
			if status != http.StatusOK || !sameAuthorization(held, next, req.Model) ||
				!lease.Reset(time.Until(started.Add(authLeaseDuration))) {
				stop()
				return
			}
		}
	}
}
