package modelgate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/time/rate"

	"github.com/thaynes43/dev-env/internal/tokenfile"
)

var (
	errModelRefused  = errors.New("the model authorization ended")
	errModelDisabled = errors.New("the model gate is disabled")
)

const (
	upstreamURL = "https://api.anthropic.com"
	// Begin the lease at the operator request, not after its answer. This
	// leaves room for a bounded downstream write inside the 15-second limit.
	defaultPoll        = 5 * time.Second
	maxTrackedSessions = 256
	authTTL            = 5 * time.Second
	maxInputFloors     = 1024
	maxTrackedSources  = 1024
	sourceChecksPerSec = 4
	sourceCheckBurst   = 12
)

type Config struct {
	EnabledFile, APIKeyFile, WorkspaceID           string
	OperatorURL, OperatorCAFile, OperatorTokenFile string
	// Tests can intercept the fixed upstream request without using the public API.
	UpstreamTransport http.RoundTripper
	// PollInterval permits a shorter lease in the disposable integration test.
	PollInterval time.Duration
}

type Gate struct {
	cfg       Config
	operator  operatorClient
	upstream  http.RoundTripper
	audit     *log.Logger
	incoming  chan struct{}
	settling  chan struct{}
	mu        sync.Mutex
	draining  bool
	pending   sync.WaitGroup
	bySession map[string]int
	bySource  map[string]int
	positive  map[[sha256.Size]byte]cachedAuthorization
	sources   map[string]sourceChecks
	inputs    map[conversationKey]conversationInput
	counts    map[string][]time.Time
	tripped   atomic.Bool
	poll      time.Duration
}

type cachedAuthorization struct {
	auth    Authorization
	expires time.Time
}

type sourceChecks struct {
	limit *rate.Limiter
	last  time.Time
}

type conversationKey struct {
	session string
	prompt  [sha256.Size]byte
}

type conversationInput struct {
	tokens int64
	end    time.Time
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

func New(cfg Config, audit io.Writer) (*Gate, error) {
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

func newGate(cfg Config, operator operatorClient, upstream http.RoundTripper, audit io.Writer) (*Gate, error) {
	if cfg.EnabledFile == "" || cfg.APIKeyFile == "" || !strings.HasPrefix(cfg.WorkspaceID, "wrkspc_") ||
		!validCredential(cfg.WorkspaceID, 128) || cfg.WorkspaceID == "wrkspc_" {
		return nil, errors.New("model gate requires the enable switch, Console key file, and workspace ID")
	}
	if _, err := readAPIKey(cfg.APIKeyFile); err != nil {
		return nil, err
	}
	poll := cfg.PollInterval
	if poll <= 0 || poll > defaultPoll {
		poll = defaultPoll
	}
	return &Gate{
		cfg: cfg, operator: operator, upstream: upstream, audit: log.New(audit, "", 0),
		incoming: make(chan struct{}, 32), settling: make(chan struct{}, 128), bySession: make(map[string]int), poll: poll,
		bySource: make(map[string]int), positive: make(map[[sha256.Size]byte]cachedAuthorization),
		sources: make(map[string]sourceChecks), inputs: make(map[conversationKey]conversationInput),
		counts: make(map[string][]time.Time),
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

func (g *Gate) enabled() bool {
	return !g.tripped.Load() && Enabled(g.cfg.EnabledFile)
}

func proxyError(w http.ResponseWriter, status int, message string) {
	writeProxyError(w, status, message, false)
}

func proxyCanceled(w http.ResponseWriter, ctx context.Context) int {
	cause := context.Cause(ctx)
	switch {
	case errors.Is(cause, errModelRefused):
		proxyError(w, http.StatusForbidden, "model authorization ended")
		return http.StatusForbidden
	case errors.Is(cause, errModelDisabled):
		proxyError(w, http.StatusServiceUnavailable, "Claude Duet model gate is disabled")
	default:
		writeProxyError(w, http.StatusServiceUnavailable, "model call was interrupted. Try again shortly.", true)
	}
	return http.StatusServiceUnavailable
}

func writeProxyError(w http.ResponseWriter, status int, message string, retry bool) {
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
	if retry {
		w.Header().Set("X-Should-Retry", "true")
		w.Header().Set("Retry-After", RetryAfter)
	} else {
		w.Header().Set("X-Should-Retry", "false")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error", "error": map[string]string{"type": kind, "message": message},
	})
}

// Shutdown drains HTTP requests and waits for reserved calls to settle. The
// request context is independent of SIGTERM so live stop checks keep running.
func (g *Gate) Shutdown(srv *http.Server, cancelRequests context.CancelFunc, grace time.Duration) {
	g.mu.Lock()
	g.draining = true
	g.mu.Unlock()
	drain, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	if srv.Shutdown(drain) != nil {
		cancelRequests()
		_ = srv.Close()
	}
	g.pending.Wait()
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	g.mu.Lock()
	if g.draining {
		g.mu.Unlock()
		writeProxyError(w, http.StatusServiceUnavailable, "Claude Duet model gate is draining", true)
		g.logCall(auditCall{Status: http.StatusServiceUnavailable, Outcome: "draining"})
		return
	}
	g.pending.Add(1)
	g.mu.Unlock()
	defer g.pending.Done()

	start := time.Now()
	audit := auditCall{Status: http.StatusServiceUnavailable, Outcome: "refused"}
	var finishAudit func(auditCall)
	defer func() {
		audit.Duration = time.Since(start).Milliseconds()
		if finishAudit != nil {
			finishAudit(audit)
			return
		}
		g.logCall(audit)
	}()
	fail := func(status int, message string) {
		audit.Status = status
		proxyError(w, status, message)
	}
	retry := func(status int, message string) {
		audit.Status = status
		writeProxyError(w, status, message, true)
	}
	refuse := func(reply operatorReply) {
		switch {
		case !g.enabled() || reply.reason == ReasonDisabled:
			fail(http.StatusServiceUnavailable, "Claude Duet model gate is disabled")
		case reply.reason == ReasonSpent:
			fail(http.StatusTooManyRequests, "Claude Duet model budget cannot cover this call")
		case reply.status == http.StatusTooManyRequests:
			retry(http.StatusTooManyRequests, "Claude Duet model capacity is in use. Try again shortly.")
		case reply.status == http.StatusServiceUnavailable:
			retry(http.StatusServiceUnavailable, "Claude Duet model operator is temporarily unavailable")
		default:
			fail(reply.status, "This session or model is no longer authorized for Claude Duet")
		}
	}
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
	ctx, cancel := context.WithDeadline(r.Context(), start.Add(CallTimeout))
	defer cancel()
	check := OperatorRequest{Operation: OpAuthorize, PodToken: token}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	reply := g.authorize(ctx, check, ip)
	if reply.status != http.StatusOK {
		refuse(reply)
		return
	}
	auth := reply.auth
	audit.Session = auth.Session
	ctx, endSession := context.WithDeadlineCause(ctx, auth.Deadline, errModelRefused)
	defer endSession()
	if ctx.Err() != nil {
		fail(http.StatusForbidden, "The Claude Duet session has ended")
		return
	}
	release := g.acquire(g.bySession, auth.SessionUID)
	if release == nil {
		retry(http.StatusTooManyRequests, "This session has four model calls in flight")
		return
	}
	defer release()
	select {
	case g.incoming <- struct{}{}:
		defer func() { <-g.incoming }()
	default:
		retry(http.StatusServiceUnavailable, "Claude Duet model gate is busy")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(minTime(start.Add(ReadTimeout), auth.Deadline))
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || len(r.Header.Values("Content-Encoding")) != 0 {
		fail(http.StatusBadRequest, "model requests require uncompressed JSON")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		fail(http.StatusRequestEntityTooLarge, "model request exceeds the 4 MiB size or read time limit. Compact the conversation and retry.")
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
	raw, err = upstreamBody(raw, opts.count)
	if err != nil {
		fail(http.StatusBadRequest, "invalid model request")
		return
	}
	key, err := readAPIKey(g.cfg.APIKeyFile)
	if !g.enabled() {
		fail(http.StatusServiceUnavailable, "model gate unavailable")
		return
	}
	if err != nil {
		retry(http.StatusServiceUnavailable, "model gate key is temporarily unavailable")
		return
	}
	var usage *Usage
	dispatched, workspaceMismatch := false, false
	leaseStarted := time.Now()
	if opts.count {
		if !g.allowCount(auth.SessionUID) {
			retry(http.StatusTooManyRequests, "This session has reached the token count rate limit")
			return
		}
		// Count requests have no reservation. Check the model live before
		// spending a free request, and apply the same stop checks.
		reply := g.operator.call(ctx, check)
		if reply.status != http.StatusOK || !sameAuthorization(auth, reply.auth, opts.model) {
			if reply.status == http.StatusOK {
				reply.status = http.StatusForbidden
			}
			refuse(reply)
			return
		}
		auth = reply.auth
	} else {
		conversation := conversationKey{auth.SessionUID, opts.conversation}
		opts.estimate.Floor = g.inputFloor(conversation, time.Now())
		select {
		case g.settling <- struct{}{}:
		default:
			retry(http.StatusServiceUnavailable, "Claude Duet model settlement is busy")
			return
		}
		id := uuid.NewString()
		hold := check
		hold.Operation, hold.Reservation, hold.MaxOutput, hold.Estimate = OpReserve, id, opts.maxOutput, opts.estimate
		held := g.operator.call(ctx, hold)
		if held.status == http.StatusOK || held.status == http.StatusServiceUnavailable && held.reason != ReasonDisabled {
			// The operator may have persisted the reservation even if its
			// response never arrived. We already know the ID and whether we
			// started an upstream request.
			usage = &Usage{}
			finishAudit = func(audit auditCall) {
				if usage != nil {
					if _, valid := ActualCost(opts.model, opts.maxOutput, *usage); valid {
						audit.Input, audit.Output = usage.TotalInput(), usage.Output
						audit.CacheWrite, audit.CacheRead = usage.CacheWrite, usage.CacheRead
						g.recordInput(conversation, audit.Input, auth.Deadline)
					} else {
						usage = nil
					}
				}
				settlement := OperatorRequest{Operation: OpSettle, Reservation: id, Usage: usage,
					CancelReserve: !dispatched, TripWorkspace: workspaceMismatch}
				g.pending.Go(func() {
					defer func() { <-g.settling }()
					g.settle(ctx, audit, settlement)
				})
			}
		} else {
			<-g.settling
		}
		if held.status != http.StatusOK || !sameAuthorization(auth, held.auth, opts.model) || held.auth.Reservation != id {
			if held.status == http.StatusOK {
				held.status = http.StatusForbidden
			}
			refuse(held)
			return
		}
		auth = held.auth
		check.Reservation = id
	}

	ctx, deadline := context.WithDeadlineCause(ctx, auth.Deadline, errModelRefused)
	defer deadline()
	if !g.enabled() {
		fail(http.StatusServiceUnavailable, "Claude Duet model gate is disabled")
		return
	}
	if ctx.Err() != nil {
		audit.Status = proxyCanceled(w, ctx)
		return
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	lease := time.AfterFunc(time.Until(leaseStarted.Add(g.leaseDuration())), func() { stop(nil) })
	defer lease.Stop()
	go g.watch(ctx, stop, lease, auth, check)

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
	if !opts.count {
		usage = nil
		dispatched = true
	}
	res, err := g.upstream.RoundTrip(req)
	if err != nil {
		if ctx.Err() != nil {
			audit.Status = proxyCanceled(w, ctx)
		} else {
			retry(http.StatusServiceUnavailable, "model provider is temporarily unavailable")
		}
		return
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK && (res.StatusCode < http.StatusBadRequest || res.StatusCode >= 600) {
		fail(http.StatusBadGateway, "invalid model provider response status")
		return
	}
	allowed, workspaceMismatch := g.workspaceAllowed(res)
	if firstMismatch := workspaceMismatch && g.tripped.CompareAndSwap(false, true); firstMismatch && opts.count {
		// Counts are free and have no reservation to carry the latch.
		g.pending.Go(func() { _ = g.finish(ctx, OperatorRequest{Operation: OpTrip}) })
	}
	if !allowed {
		fail(http.StatusBadGateway, "model provider workspace could not be verified")
		return
	}
	if !g.enabled() {
		fail(http.StatusServiceUnavailable, "Claude Duet model gate is disabled")
		return
	}
	if ctx.Err() != nil {
		audit.Status = proxyCanceled(w, ctx)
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
		usage = streamResponse(ctx, w, res, opts, secrets)
		return
	}
	audit.Status, usage = plainResponse(ctx, w, res, opts, secrets)
}

func (g *Gate) logCall(audit auditCall) {
	data, _ := json.Marshal(audit)
	g.audit.Print(string(data))
}

func (g *Gate) settle(ctx context.Context, audit auditCall, settlement OperatorRequest) {
	result := g.finish(ctx, settlement)
	switch {
	case !result:
		audit.Outcome = "settlement_unconfirmed"
	case settlement.Usage != nil:
		audit.Outcome = "settled"
	default:
		audit.Outcome = "reservation_retained"
	}
	g.logCall(audit)
}

func (g *Gate) acquire(slots map[string]int, key string) func() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if slots[key] >= MaxInFlight {
		return nil
	}
	slots[key]++
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		slots[key]--
		if slots[key] == 0 {
			delete(slots, key)
		}
	}
}

func (g *Gate) authorize(ctx context.Context, check OperatorRequest, source string) operatorReply {
	key := sha256.Sum256([]byte(check.PodToken))
	start := time.Now()
	g.mu.Lock()
	cached, found := g.positive[key]
	g.mu.Unlock()
	if found && start.Before(cached.expires) {
		return operatorReply{auth: cached.auth, status: http.StatusOK}
	}
	if !g.allowSourceCheck(source, start) {
		return operatorReply{status: http.StatusTooManyRequests}
	}
	release := g.acquire(g.bySource, source)
	if release == nil {
		return operatorReply{status: http.StatusTooManyRequests}
	}
	defer release()
	reply := g.operator.call(ctx, check)
	if reply.status == http.StatusOK {
		g.mu.Lock()
		defer g.mu.Unlock()
		for token, saved := range g.positive {
			if !start.Before(saved.expires) {
				delete(g.positive, token)
			}
		}
		if len(g.positive) < maxTrackedSessions {
			g.positive[key] = cachedAuthorization{reply.auth, minTime(start.Add(authTTL), reply.auth.Deadline)}
		}
	}
	return reply
}

func (g *Gate) allowSourceCheck(source string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	checks, found := g.sources[source]
	if !found {
		if len(g.sources) >= maxTrackedSources {
			for addr, saved := range g.sources {
				if now.Sub(saved.last) >= time.Minute {
					delete(g.sources, addr)
				}
			}
			if len(g.sources) >= maxTrackedSources {
				return false
			}
		}
		checks.limit = rate.NewLimiter(sourceChecksPerSec, sourceCheckBurst)
	}
	checks.last = now
	g.sources[source] = checks
	return checks.limit.AllowN(now, 1)
}

func (g *Gate) inputFloor(key conversationKey, now time.Time) int64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	input := g.inputs[key]
	if now.Before(input.end) {
		return input.tokens
	}
	delete(g.inputs, key)
	return 0
}

func (g *Gate) recordInput(key conversationKey, tokens int64, end time.Time) {
	now := time.Now()
	if key.prompt == ([sha256.Size]byte{}) || tokens == 0 || !now.Before(end) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.inputs) >= maxInputFloors {
		for key, input := range g.inputs {
			if !now.Before(input.end) {
				delete(g.inputs, key)
			}
		}
		if _, found := g.inputs[key]; !found && len(g.inputs) >= maxInputFloors {
			return
		}
	}
	g.inputs[key] = conversationInput{tokens: tokens, end: end}
}

func (g *Gate) allowCount(uid string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	for session, calls := range g.counts {
		if now.Sub(calls[len(calls)-1]) >= time.Minute {
			delete(g.counts, session)
		}
	}
	calls, exists := g.counts[uid]
	if !exists && len(g.counts) >= maxTrackedSessions {
		return false
	}
	calls = slices.DeleteFunc(calls, func(at time.Time) bool { return now.Sub(at) >= time.Minute })
	if len(calls) >= CountPerMin {
		return false
	}
	g.counts[uid] = append(calls, now)
	return true
}

func (g *Gate) finish(ctx context.Context, request OperatorRequest) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	delay := 250 * time.Millisecond
	for {
		reply := g.operator.call(ctx, request)
		switch reply.status {
		case http.StatusNoContent:
			return true
		case http.StatusUnauthorized, http.StatusForbidden:
			return false
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		delay = min(delay*2, 4*time.Second)
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (g *Gate) leaseDuration() time.Duration {
	return 2*g.poll + g.poll/5
}

func (g *Gate) workspaceAllowed(res *http.Response) (allowed, mismatch bool) {
	ids := res.Header.Values("Anthropic-Workspace-Id")
	if len(ids) == 0 && res.StatusCode >= http.StatusBadRequest {
		return true, false // Only a complete provider error can settle at zero.
	}
	if len(ids) == 1 && ids[0] == g.cfg.WorkspaceID {
		return true, false
	}
	// Missing or repeated matching headers are ambiguous for this call.
	return false, slices.ContainsFunc(ids, func(id string) bool { return id != g.cfg.WorkspaceID })
}

func sameAuthorization(first, next Authorization, model string) bool {
	return first.SessionUID == next.SessionUID && first.Session == next.Session && slices.Contains(next.Models, model)
}

func (g *Gate) watch(ctx context.Context, stop context.CancelCauseFunc, lease *time.Timer, held Authorization, req OperatorRequest) {
	ticker := time.NewTicker(g.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !g.enabled() {
				stop(errModelDisabled)
				return
			}
			started := time.Now()
			reply := g.operator.call(ctx, req)
			if reply.reason == ReasonDisabled {
				stop(errModelDisabled)
				return
			}
			if reply.status == http.StatusServiceUnavailable || reply.status == http.StatusTooManyRequests {
				continue // A transient failure cannot renew the lease.
			}
			if reply.status != http.StatusOK || !sameAuthorization(held, reply.auth, req.Model) {
				stop(errModelRefused)
				return
			}
			if !lease.Reset(time.Until(minTime(started.Add(g.leaseDuration()), reply.auth.Deadline))) {
				stop(nil)
				return
			}
		}
	}
}
