package modelgate

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testModel     = "claude-opus-5-6"
	testWorkspace = "wrkspc_unit_fixture"
	testKey       = "sk-ant-api03-SYNTHETIC-FIXTURE"
	testMessage   = `{"model":"claude-opus-5-6","max_tokens":64,"messages":[{"role":"user","content":"fixture"}]}`
)

func fixtureGate(t *testing.T, operator func(context.Context, OperatorRequest) operatorReply, upstream http.RoundTripper) *Gate {
	t.Helper()
	dir := t.TempDir()
	keyFile, enabledFile, tokenFile := filepath.Join(dir, "key"), filepath.Join(dir, "enabled"), filepath.Join(dir, "token")
	for file, value := range map[string]string{keyFile: testKey, enabledFile: "true\n", tokenFile: "fixture.gate.token"} {
		if err := os.WriteFile(file, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	client := operatorClient{url: "https://operator.example.invalid/v1/model-gate", tokenFile: tokenFile,
		transport: smokeRoundTrip(func(r *http.Request) (*http.Response, error) {
			var req OperatorRequest
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				t.Error("could not decode fake operator request")
			}
			reply := operator(r.Context(), req)
			if reply.status == http.StatusOK {
				body, _ := json.Marshal(reply.auth)
				return &http.Response{StatusCode: reply.status, Body: io.NopCloser(bytes.NewReader(body))}, nil
			}
			body, _ := json.Marshal(map[string]any{"error": map[string]string{"reason": reply.reason}})
			return &http.Response{StatusCode: reply.status, Body: io.NopCloser(bytes.NewReader(body))}, nil
		})}
	g, err := newGate(Config{EnabledFile: enabledFile, APIKeyFile: keyFile, OperatorTokenFile: tokenFile, WorkspaceID: testWorkspace}, client, upstream, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func fixtureReply(req OperatorRequest, deadline time.Time) operatorReply {
	return operatorReply{status: http.StatusOK, auth: Authorization{
		Session: "fixture", SessionUID: "fixture-uid", Models: []string{testModel},
		Deadline: deadline, Reservation: req.Reservation,
	}}
}

func fixtureMessage(ctx context.Context, ip, token, body string) *http.Request {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, MessagesPath, strings.NewReader(body))
	r.RemoteAddr = ip
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	return r
}

func fixtureUpstream() *http.Response {
	return &http.Response{StatusCode: http.StatusOK,
		Header: http.Header{"Anthropic-Workspace-Id": {testWorkspace}, "Content-Type": {"application/json"}},
		Body:   io.NopCloser(strings.NewReader(`{"usage":{"input_tokens":1,"output_tokens":1}}`)),
	}
}

func TestModelGateUnverifiedSourceUsesNoSharedSlot(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	defer close(release)
	var initialChecks atomic.Int32
	g := fixtureGate(t, func(ctx context.Context, req OperatorRequest) operatorReply {
		switch {
		case req.Operation == OpSettle:
			return operatorReply{status: http.StatusNoContent}
		case req.PodToken == "fixture.invalid":
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return operatorReply{status: http.StatusForbidden}
		case req.Operation == OpAuthorize:
			initialChecks.Add(1)
		}
		return fixtureReply(req, time.Now().Add(time.Hour))
	}, smokeRoundTrip(func(*http.Request) (*http.Response, error) { return fixtureUpstream(), nil }))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for range 4 {
		go g.ServeHTTP(httptest.NewRecorder(), fixtureMessage(ctx, "198.51.100.1:1", "fixture.invalid", testMessage))
	}
	for range 4 {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("could not occupy source authorization slots")
		}
	}
	if len(g.incoming) != 0 || len(g.settling) != 0 {
		t.Fatal("unverified requests took shared gate slots")
	}
	for i := range 36 {
		w := httptest.NewRecorder()
		r := fixtureMessage(ctx, "198.51.100.1:"+strconv.Itoa(5000+i), "fixture.invalid", testMessage)
		r.Header.Set("X-Forwarded-For", "198.51.100.2")
		g.ServeHTTP(w, r)
		if w.Code != 429 || w.Header().Get("X-Should-Retry") != "true" || w.Header().Get("Retry-After") != RetryAfter {
			t.Fatal("source authorization overflow was not a retryable refusal")
		}
	}
	for range 2 {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, fixtureMessage(ctx, "198.51.100.2:2", "fixture.valid", testMessage))
		if w.Code != 200 {
			t.Fatal("an unrelated source could not use the model gate")
		}
	}
	if initialChecks.Load() != 1 {
		t.Fatal("positive initial authorization was not cached")
	}
	g.mu.Lock()
	cachedFor := time.Until(g.positive[sha256.Sum256([]byte("fixture.valid"))].expires)
	g.mu.Unlock()
	if cachedFor <= 0 || cachedFor > 5*time.Second {
		t.Fatal("positive authorization was cached outside its five-second bound")
	}
}

func TestModelGateRateLimitsUnverifiedSourceAddresses(t *testing.T) {
	var checks int
	g := fixtureGate(t, func(_ context.Context, _ OperatorRequest) operatorReply {
		checks++
		return operatorReply{status: 403}
	}, nil)
	limited := 0
	for i := range 40 {
		r := fixtureMessage(t.Context(), "198.51.100.1:"+strconv.Itoa(5000+i), "fixture.invalid."+strconv.Itoa(i), testMessage)
		r.Header.Set("X-Forwarded-For", "198.51.100."+strconv.Itoa(i+3))
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		switch w.Code {
		case 403:
		case 429:
			limited++
			if w.Header().Get("X-Should-Retry") != "true" || w.Header().Get("Retry-After") == "" {
				t.Fatal("source rate refusal was not retryable")
			}
		default:
			t.Fatalf("unexpected status %d", w.Code)
		}
	}
	if checks < sourceCheckBurst || checks > sourceCheckBurst+4 || limited != 40-checks {
		t.Fatalf("one source made %d checks with %d refusals", checks, limited)
	}
	w := httptest.NewRecorder()
	g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.2:1", "fixture.invalid", testMessage))
	if w.Code != 403 {
		t.Fatal("a second source did not get its own authorization rate limit")
	}
}

func TestModelGateInputFloorFollowsTheConversationAndSession(t *testing.T) {
	var floors []int64
	g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
		if req.Operation == OpSettle {
			return operatorReply{status: 204}
		}
		if req.Operation == OpReserve {
			floors = append(floors, req.Estimate.Floor)
		}
		reply := fixtureReply(req, time.Now().Add(time.Minute))
		reply.auth.SessionUID = req.PodToken
		return reply
	}, smokeRoundTrip(func(*http.Request) (*http.Response, error) {
		res := fixtureUpstream()
		res.Body = io.NopCloser(strings.NewReader(`{"usage":{"input_tokens":10000,"cache_read_input_tokens":190000,"output_tokens":1}}`))
		return res, nil
	}))
	base := strings.Replace(testMessage, "{", `{"system":"fixture system",`, 1)
	next := strings.Replace(base, `"fixture"}]`, `"fixture"},{"role":"assistant","content":"second turn"}]`, 1)
	for _, tc := range []struct {
		body, token string
		floor       int64
	}{
		{base, "fixture.session-a", 0},
		{next, "fixture.session-a", 200_000},
		{strings.Replace(base, `"fixture"`, `"another message"`, 1), "fixture.session-a", 0},
		{strings.Replace(base, "fixture system", "other system", 1), "fixture.session-a", 0},
		{base, "fixture.session-b", 0},
	} {
		w := httptest.NewRecorder()
		g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.1:2", tc.token, tc.body))
		if w.Code != 200 || len(floors) == 0 || floors[len(floors)-1] != tc.floor {
			t.Fatalf("unexpected reserve floors for %s: %v, wanted %d with status %d", tc.token, floors, tc.floor, w.Code)
		}
	}
}

func TestModelGateKeepsThinkingAndSignatureAcrossTheProxy(t *testing.T) {
	const thinking = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"sk-ant-api03-FAKE-PATTERN-SHAPE-NOT-A-KEY\"}}\n\n"
	const signature = "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"fixture-signature\"}}\n\n"
	g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
		if req.Operation == OpSettle {
			return operatorReply{status: 204}
		}
		return fixtureReply(req, time.Now().Add(time.Minute))
	}, smokeRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{
			"Content-Type": {"text/event-stream"}, "Anthropic-Workspace-Id": {testWorkspace},
		}, Body: io.NopCloser(strings.NewReader(thinking + signature))}, nil
	}))
	w := httptest.NewRecorder()
	body := strings.Replace(testMessage, "{", `{"stream":true,`, 1)
	g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.1:2", "fixture.valid", body))
	if w.Code != 200 || w.Body.String() != thinking+signature {
		t.Fatal("gate rewrote bytes in a successful thinking or signature frame")
	}
}

// A plain reply too: only the gate's own secrets are replaced, never text that merely
// looks like one. The odd spacing shows that the reply was not encoded again.
func TestModelGateKeepsPlainSuccessByteForByte(t *testing.T) {
	const reply = "{ \"type\":\"message\",  \"content\":[{\"type\":\"thinking\",\"thinking\":\"Bearer validation of sk-ant-api03-FAKE-PATTERN-SHAPE-NOT-A-KEY\",\"signature\":\"fixture-signature\"},{\"type\":\"text\",\"text\":\"ops_total\"}], \"stop_reason\":\"end_turn\",\"usage\":{\"input_tokens\":7,\"output_tokens\":3,\"service_tier\":\"standard\"} }"
	g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
		if req.Operation == OpSettle {
			return operatorReply{status: 204}
		}
		return fixtureReply(req, time.Now().Add(time.Minute))
	}, smokeRoundTrip(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{
			"Content-Type": {"application/json"}, "Anthropic-Workspace-Id": {testWorkspace},
		}, Body: io.NopCloser(strings.NewReader(reply))}, nil
	}))
	w := httptest.NewRecorder()
	g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.1:2", "fixture.valid", testMessage))
	if w.Code != 200 || w.Body.String() != reply {
		t.Fatalf("gate rewrote a successful plain reply: %d %s", w.Code, w.Body.String())
	}
}

func TestModelGateRequestSizeRefusalAsksForCompaction(t *testing.T) {
	g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
		if req.Operation != OpAuthorize {
			t.Error("oversized request got beyond the body check")
		}
		return fixtureReply(req, time.Now().Add(time.Minute))
	}, nil)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.1:2", "fixture.valid", strings.Repeat("x", (4<<20)+1)))
	if w.Code != 413 || !strings.Contains(w.Body.String(), "Compact the conversation") {
		t.Fatal("the gate did not explain how to recover from the 4 MiB request limit")
	}
}

func TestModelGateRefusalTellsTheClientWhetherToRetry(t *testing.T) {
	for _, tc := range []struct {
		name, reason, retry string
		operator, status    int
	}{
		{"open-reservation", "", "true", 429, 429},
		{"spent", ReasonSpent, "false", 429, 429},
		{"operator-unavailable", "", "true", 503, 503},
		{"switch-or-latch", ReasonDisabled, "false", 503, 503},
		{"session-or-model", "", "false", 403, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
				if req.Operation == OpAuthorize {
					return fixtureReply(req, time.Now().Add(time.Minute))
				}
				if req.Operation == OpSettle {
					return operatorReply{status: http.StatusNoContent}
				}
				return operatorReply{status: tc.operator, reason: tc.reason}
			}, smokeRoundTrip(func(*http.Request) (*http.Response, error) {
				t.Error("a refused request reached the upstream")
				return fixtureUpstream(), nil
			}))
			w := httptest.NewRecorder()
			g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.1:2", "fixture.valid", testMessage))
			if w.Code != tc.status || w.Header().Get("X-Should-Retry") != tc.retry ||
				(w.Header().Get("Retry-After") == RetryAfter) != (tc.retry == "true") {
				t.Fatal("refusal status or retry instructions did not reach Claude Code")
			}
		})
	}
}

func TestModelGateCapacityRefusalsAreRetryableServiceUnavailable(t *testing.T) {
	for _, name := range []string{"incoming", "settling"} {
		t.Run(name, func(t *testing.T) {
			g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
				if req.Operation != OpAuthorize {
					t.Error("a request beyond capacity tried to reserve a call")
				}
				return fixtureReply(req, time.Now().Add(time.Minute))
			}, nil)
			queue := g.incoming
			if name == "settling" {
				queue = g.settling
			}
			for range cap(queue) {
				queue <- struct{}{}
			}
			w := httptest.NewRecorder()
			g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.1:2", "fixture.valid", testMessage))
			if w.Code != 503 || w.Header().Get("X-Should-Retry") != "true" || w.Header().Get("Retry-After") != RetryAfter {
				t.Fatal("a local capacity refusal was not a retryable 503")
			}
		})
	}
}

func TestModelGateSettlesLostReservationAfterClientCancellation(t *testing.T) {
	reserved := make(chan string, 1)
	released := make(chan OperatorRequest, 1)
	var attempts atomic.Int32
	g := fixtureGate(t, func(ctx context.Context, req OperatorRequest) operatorReply {
		switch req.Operation {
		case OpReserve:
			reserved <- req.Reservation // Persisted, but no reply got to the gate.
			<-ctx.Done()
			return operatorReply{status: http.StatusServiceUnavailable}
		case OpSettle:
			if attempts.Add(1) == 1 {
				return operatorReply{status: http.StatusServiceUnavailable}
			}
			released <- req
			return operatorReply{status: http.StatusNoContent}
		default:
			return fixtureReply(req, time.Now().Add(time.Hour))
		}
	}, smokeRoundTrip(func(*http.Request) (*http.Response, error) {
		t.Error("a call with no confirmed reservation reached the upstream")
		return fixtureUpstream(), nil
	}))
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	returned := make(chan struct{})
	go func() {
		g.ServeHTTP(httptest.NewRecorder(), fixtureMessage(ctx, "198.51.100.1:2", "fixture.valid", testMessage))
		close(returned)
	}()
	var id string
	select {
	case id = <-reserved:
	case <-ctx.Done():
		t.Fatal("gate did not send a reservation")
	}
	cancel()
	select {
	case <-returned:
	case <-time.After(200 * time.Millisecond):
		t.Fatal("settlement delayed the canceled response")
	}
	select {
	case req := <-released:
		if !ValidReservation(id) || req.Reservation != id || !req.CancelReserve || req.Usage == nil || *req.Usage != (Usage{}) ||
			attempts.Load() != 2 {
			t.Fatal("the gate did not retry release at zero with its own reservation ID")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gate did not retry settling after its client left")
	}
}

func TestModelGateRetriesRechecksWithoutExtendingAnUnconfirmedLease(t *testing.T) {
	for _, tc := range []struct {
		name     string
		statuses []int
		want     int
		retry    string
	}{
		{"recovery then refusal", []int{503, 200, 403}, 403, "false"},
		{"unavailable until expiry", []int{503, 503}, 503, "true"},
		{"switch disabled", []int{503}, 503, "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checks atomic.Int32
			g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
				if req.Operation == OpSettle {
					return operatorReply{status: 204}
				}
				if req.Operation == OpAuthorize && req.Model != "" {
					i := int(checks.Add(1)) - 1
					if i >= len(tc.statuses) {
						t.Error("the gate rechecked after it should have stopped")
						return operatorReply{status: 403}
					}
					if status := tc.statuses[i]; status != 200 {
						reply := operatorReply{status: status}
						if tc.name == "switch disabled" {
							reply.reason = ReasonDisabled
						}
						return reply
					}
				}
				return fixtureReply(req, time.Now().Add(time.Minute))
			}, smokeRoundTrip(func(r *http.Request) (*http.Response, error) {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}))
			g.poll = 125 * time.Millisecond
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			w := httptest.NewRecorder()
			g.ServeHTTP(w, fixtureMessage(ctx, "198.51.100.1:2", "fixture.valid", testMessage))
			if ctx.Err() != nil || int(checks.Load()) != len(tc.statuses) {
				t.Fatalf("stream ended after %d rechecks, want %d", checks.Load(), len(tc.statuses))
			}
			if w.Code != tc.want || w.Header().Get("X-Should-Retry") != tc.retry {
				t.Fatalf("wrong refusal after the lease ended: status %d, headers %v", w.Code, w.Header())
			}
		})
	}
}

func TestModelGateProviderErrorsWithAndWithoutWorkspace(t *testing.T) {
	for _, tc := range []struct {
		name, workspace, body, retry string
		upstream, want               int
		free                         bool
	}{
		{"overload", "", `{"type":"error","error":{"type":"overloaded_error","message":"retry"}}`, "true", 529, 529, true},
		{"rate limit", testWorkspace, `{"type":"error","error":{"type":"rate_limit_error","message":"stop"}}`, "false", 429, 429, true},
		{"invalid error", "", `{"type":"error"}`, "false", 503, 502, false},
		{"unverified success", "", `{"usage":{"input_tokens":10,"output_tokens":8}}`, "false", 200, 502, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settled := make(chan *Usage, 1)
			g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
				if req.Operation == OpSettle {
					settled <- req.Usage
					return operatorReply{status: 204}
				}
				return fixtureReply(req, time.Now().Add(time.Minute))
			}, smokeRoundTrip(func(*http.Request) (*http.Response, error) {
				res := &http.Response{StatusCode: tc.upstream, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(tc.body))}
				if tc.workspace != "" {
					res.Header.Set("Anthropic-Workspace-Id", tc.workspace)
				}
				res.Header.Set("X-Should-Retry", tc.retry)
				res.Header.Set("Retry-After", "8")
				return res, nil
			}))
			w := httptest.NewRecorder()
			g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.1:2", "fixture.valid", testMessage))
			if w.Code != tc.want || w.Header().Get("X-Should-Retry") != tc.retry || tc.free && w.Header().Get("Retry-After") != "8" {
				t.Fatalf("unexpected downstream status or retry headers: %d %v", w.Code, w.Header())
			}
			select {
			case usage := <-settled:
				if tc.free && (usage == nil || *usage != (Usage{})) || !tc.free && usage != nil {
					t.Fatalf("unexpected settlement: %+v", usage)
				}
			case <-time.After(time.Second):
				t.Fatal("did not settle the upstream reply")
			}
		})
	}
}

func TestModelGateShutdownWaitsForStreamsAndTheirSettlements(t *testing.T) {
	for _, tc := range []struct {
		name   string
		grace  time.Duration
		finish bool
	}{
		{"natural completion", 2 * time.Second, true},
		{"grace expires", 250 * time.Millisecond, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settled := make(chan *Usage, 1)
			finishStream, finishSettlement := make(chan struct{}, 1), make(chan struct{}, 1)
			g := fixtureGate(t, func(ctx context.Context, req OperatorRequest) operatorReply {
				if req.Operation == OpSettle {
					settled <- req.Usage
					select {
					case <-finishSettlement:
					case <-ctx.Done():
					}
					return operatorReply{status: 204}
				}
				return fixtureReply(req, time.Now().Add(time.Minute))
			}, smokeRoundTrip(func(r *http.Request) (*http.Response, error) {
				body, writer := io.Pipe()
				wire := smokeStream(testModel, "end_turn", map[string]any{"type": "text", "text": "fixture"})
				start, rest, _ := strings.Cut(wire, "\n\n")
				go func() {
					defer func() { _ = writer.Close() }()
					_, _ = io.WriteString(writer, start+"\n\n")
					select {
					case <-r.Context().Done():
					case <-finishStream:
						_, _ = io.WriteString(writer, rest)
					}
				}()
				return &http.Response{StatusCode: 200, Body: body, Header: http.Header{
					"Content-Type": {"text/event-stream"}, "Anthropic-Workspace-Id": {testWorkspace},
				}}, nil
			}))
			requests, cancelRequests := context.WithCancel(t.Context())
			defer cancelRequests()
			server := httptest.NewUnstartedServer(g)
			server.Config.BaseContext = func(net.Listener) context.Context { return requests }
			server.Start()
			defer server.Close()
			defer close(finishSettlement)
			body := strings.Replace(testMessage, "{", `{"stream":true,`, 1)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+MessagesPath, strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer fixture.valid")
			req.Header.Set("Content-Type", "application/json")
			response, err := server.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = response.Body.Close() }()
			start := time.Now()
			done := make(chan struct{})
			go func() {
				g.Shutdown(server.Config, cancelRequests, tc.grace)
				close(done)
			}()
			for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
				g.mu.Lock()
				draining := g.draining
				g.mu.Unlock()
				if draining {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("gate did not start draining")
				}
			}
			newCall := httptest.NewRecorder()
			g.ServeHTTP(newCall, fixtureMessage(t.Context(), "198.51.100.1:2", "fixture.valid", testMessage))
			if newCall.Code != 503 || newCall.Header().Get("X-Should-Retry") != "true" {
				t.Fatal("gate did not give a retryable refusal for new calls during drain")
			}
			if tc.finish {
				finishStream <- struct{}{}
			}
			var usage *Usage
			select {
			case usage = <-settled:
			case <-time.After(3 * time.Second):
				t.Fatal("stream did not end and settle within its drain bound")
			}
			wantOutput := int64(64)
			if tc.finish {
				wantOutput = 3
			} else if time.Since(start) < tc.grace {
				t.Fatal("forced shutdown canceled the stream before the grace elapsed")
			}
			if usage == nil || usage.Input != 4 || usage.Output != wantOutput {
				t.Fatalf("wrong measured usage after drain: %+v", usage)
			}
			select {
			case <-done:
				t.Fatal("gate exited before settlement")
			case <-time.After(50 * time.Millisecond):
			}
			finishSettlement <- struct{}{}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("gate did not exit after settling its last call")
			}
		})
	}
}

func TestModelGateUsesTheShorterSessionOrCallDeadline(t *testing.T) {
	for _, duration := range []time.Duration{2 * time.Hour, 80 * time.Millisecond} {
		deadline := time.Now().Add(duration)
		g := fixtureGate(t, func(_ context.Context, req OperatorRequest) operatorReply {
			if req.Operation == OpSettle {
				return operatorReply{status: http.StatusNoContent}
			}
			return fixtureReply(req, deadline)
		}, smokeRoundTrip(func(r *http.Request) (*http.Response, error) {
			got, ok := r.Context().Deadline()
			if !ok || got.After(deadline) || time.Until(got) > 20*time.Minute ||
				duration < time.Second && !got.Equal(deadline) ||
				duration > time.Minute && time.Until(got) < 19*time.Minute {
				t.Error("the upstream did not receive the correct call deadline")
			}
			if duration < time.Second {
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return fixtureUpstream(), nil
		}))
		w := httptest.NewRecorder()
		g.ServeHTTP(w, fixtureMessage(t.Context(), "198.51.100.1:2", "fixture.valid", testMessage))
		if duration < time.Second && w.Code == http.StatusOK || duration > time.Minute && w.Code != http.StatusOK {
			t.Fatal("call did not follow its deadline")
		}
	}
}
