package modelgate

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/credentialredact"
)

type smokeRoundTrip func(*http.Request) (*http.Response, error)

func (fn smokeRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// CI runs the pinned image with --network none. The proxy mode also works
// with the pinned binary in a developer pod without a separate namespace.
func TestClaudeCodeModelGate(t *testing.T) {
	mode := os.Getenv("DUET_CLAUDE_SMOKE")
	if mode != "isolated" && mode != "proxy" {
		t.Skip("run with the pinned Claude binary and a loopback fixture")
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal("Claude binary is missing")
	}
	const opus, sonnet = "claude-opus-5-6", "claude-sonnet-5-6"
	const operatorToken, firstToken, secondToken = "fixture.operator.token", "fixture.pod.one", "fixture.pod.two"
	const apiKey, workspace = "sk-ant-api03-SYNTHETIC-CONSOLE-KEY", "wrkspc_cli_fixture"
	const answer, fileText = "mock-gateway-answer", "claude-tool-round-trip-fixture"
	dir := t.TempDir()
	write := func(name, value string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	trust := func(name string, server *httptest.Server) string {
		t.Helper()
		return write(name, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
	}
	tokenFile := write("projected.token", firstToken+"\n")
	fixtureFile := write("fixture.txt", fileText+"\n")
	enabled, key, gateToken := write("enabled", "true\n"), write("key", apiKey), write("gate.token", operatorToken)
	var tokens sync.Map
	var settled, overloads atomic.Int32
	var recovery, opusToolSent atomic.Bool
	var outageCalls atomic.Int32
	var outageAt atomic.Int64
	outageStarted := make(chan struct{})
	const outageDuration = 60 * time.Second
	operator := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != OperatorPath || r.Header.Get("Authorization") != "Bearer "+operatorToken {
			t.Error("unexpected operator route or credential")
			w.WriteHeader(403)
			return
		}
		var req OperatorRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("bad operator request")
			w.WriteHeader(400)
			return
		}
		now := time.Now()
		if opusToolSent.Load() && req.Operation == OpReserve && req.Model == opus && outageAt.CompareAndSwap(0, now.UnixNano()) {
			close(outageStarted)
		}
		if at := outageAt.Load(); at != 0 && now.Sub(time.Unix(0, at)) < outageDuration {
			outageCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		switch req.Operation {
		case OpAuthorize, OpReserve:
			if (req.PodToken != firstToken && req.PodToken != secondToken) ||
				(req.Model != "" && req.Model != opus && req.Model != sonnet) {
				t.Error("Claude did not use the projected token or pinned model")
				w.WriteHeader(403)
				return
			}
			auth := Authorization{Session: "duet-fixture", SessionUID: "fixture-uid", Models: []string{opus, sonnet}, Deadline: time.Now().Add(time.Minute)}
			if req.Operation == OpReserve {
				if req.Model == opus && overloads.CompareAndSwap(0, 1) {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				tokens.Store(req.PodToken, true)
				auth.Reservation = req.Reservation
			}
			if err := json.NewEncoder(w).Encode(auth); err != nil {
				t.Error("could not write fixture authorization")
			}
		case OpSettle:
			if req.Usage != nil && req.Usage.TotalInput() > 0 {
				settled.Add(1)
			}
			w.WriteHeader(204)
		default:
			t.Error("unexpected operator operation")
			w.WriteHeader(400)
		}
	}))
	defer operator.Close()

	starts := make(chan string, 2)
	parallel := make(chan struct{})
	var blockedCalls, maxRetry atomic.Int32
	transport := smokeRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != upstreamURL+MessagesPath || r.Header.Get("X-Api-Key") != apiKey ||
			r.Header.Get("Authorization") != "" {
			t.Error("Claude request crossed the wrong credential boundary")
		}
		body, err := io.ReadAll(r.Body)
		obj, ok := decodeObject(body)
		if err != nil || !ok || obj["service_tier"] != "standard_only" {
			t.Error("invalid Messages request at the provider")
		}
		model, _ := obj["model"].(string)
		output, _ := obj["max_tokens"].(int64)
		effort, _ := obj["output_config"].(map[string]any)
		if output <= 0 || output > MaxOutputTokens || model == opus && effort["effort"] != "xhigh" ||
			model == sonnet && effort["effort"] != "high" {
			t.Errorf("unexpected request model, effort or output limit: %s %v %d", model, effort["effort"], output)
		}
		hasResult := bytes.Contains(body, []byte(fileText))
		stop := "end_turn"
		var block map[string]any
		if !hasResult {
			if output != ClaudeMaxOutput {
				t.Errorf("Claude's initial output limit was %d", output)
			}
			if blockedCalls.Add(1) <= 2 {
				starts <- model
				select {
				case <-parallel:
				case <-r.Context().Done():
					return nil, r.Context().Err()
				}
			}
			stop = "tool_use"
			block = map[string]any{"type": "tool_use", "id": "toolu_fixture", "name": "Read", "input": map[string]string{"file_path": fixtureFile}}
			if recovery.Load() && model == opus {
				opusToolSent.Store(true)
			}
		} else if model == opus && maxRetry.CompareAndSwap(0, 1) {
			stop = "max_tokens"
			block = map[string]any{"type": "text", "text": "fixture truncated answer"}
		} else {
			if model == opus {
				maxRetry.Store(int32(output))
			}
			block = map[string]any{"type": "text", "text": answer}
		}
		if obj["stream"] != true {
			raw, _ := json.Marshal(map[string]any{"id": "msg_fixture", "model": model, "type": "message", "role": "assistant",
				"stop_reason": stop, "content": []any{block}, "usage": map[string]int{"input_tokens": 4, "output_tokens": 3}})
			return &http.Response{StatusCode: 200, Header: http.Header{
				"Content-Type": {"application/json"}, "Anthropic-Workspace-Id": {workspace},
			}, Body: io.NopCloser(bytes.NewReader(raw))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{
			"Content-Type": {"text/event-stream"}, "Anthropic-Workspace-Id": {workspace},
		}, Body: io.NopCloser(strings.NewReader(smokeStream(model, stop, block)))}, nil
	})
	config := Config{
		EnabledFile: enabled, APIKeyFile: key, WorkspaceID: workspace,
		OperatorURL: operator.URL, OperatorCAFile: trust("operator.pem", operator), OperatorTokenFile: gateToken,
		UpstreamTransport: transport,
	}
	var observed sync.Map
	startGate := func(addr string) *httptest.Server {
		t.Helper()
		handler, err := New(config, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		gateway := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.URL.Path == MessagesPath {
				body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
				if err == nil {
					r.Body = io.NopCloser(bytes.NewReader(body))
					obj, _ := decodeObject(body)
					observed.Store(fmt.Sprintf("request model=%v max_tokens=%v stream=%v", obj["model"], obj["max_tokens"], obj["stream"]), true)
				}
				// apiKeyHelper sends both forms. The gate only uses the bearer.
				if r.Header.Get("X-Api-Key") == "" || r.Header.Get("X-Api-Key") != podBearer(r) {
					t.Error("Claude did not use the helper's credentials")
				}
			}
			handler.ServeHTTP(w, r)
		}))
		if addr != "" {
			_ = gateway.Listener.Close()
			gateway.Listener, err = net.Listen("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
		}
		gateway.StartTLS()
		return gateway
	}
	gateway := startGate("")
	defer gateway.Close()
	gateURL := gateway.URL
	ca := trust("gate.pem", gateway)
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer blocked.Close()

	type result struct {
		model, out string
		err        error
	}
	run := func(model, effort, name string) result {
		timeout := 22 * time.Second
		if name == "recovery" {
			timeout = outageDuration + 35*time.Second
		}
		ctx, cancel := context.WithTimeout(t.Context(), timeout)
		defer cancel()
		home := filepath.Join(dir, name)
		if err := os.MkdirAll(home, 0o700); err != nil {
			return result{model: model, err: err}
		}
		cmd := exec.CommandContext(ctx, bin, "--model", model, "--effort", effort, "--settings", ClaudeSettings(tokenFile),
			"--setting-sources", "", "--strict-mcp-config", "--no-session-persistence", "--max-turns", "4",
			"--permission-mode", "dontAsk", "--allowedTools", "Read", "-p")
		cmd.Dir = dir
		cmd.Env = append([]string{
			"HOME=" + home, "CLAUDE_CONFIG_DIR=" + filepath.Join(home, ".claude"),
			"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "TERM=dumb", "CI=true",
		}, ClaudeEnv(gateURL, ca, model)...)
		if mode == "proxy" {
			cmd.Env = append(cmd.Env, "HTTPS_PROXY="+blocked.URL, "HTTP_PROXY="+blocked.URL,
				"ALL_PROXY="+blocked.URL, "NO_PROXY=127.0.0.1,localhost")
		}
		cmd.Stdin = strings.NewReader("Read the fixture file and report the test answer.\n")
		out, err := cmd.CombinedOutput()
		clean := credentialredact.Scrub(string(out), operatorToken, firstToken, secondToken, apiKey)
		return result{model: model, out: clean, err: err}
	}
	finished := make(chan result, 2)
	go func() { finished <- run(opus, "xhigh", "opus") }()
	go func() { finished <- run(sonnet, "high", "sonnet") }()
	var first, second string
	select {
	case first = <-starts:
	case <-time.After(15 * time.Second):
	}
	select {
	case second = <-starts:
	case <-time.After(7 * time.Second):
	}
	close(parallel)
	check := func(r result) {
		t.Helper()
		if r.err != nil || !strings.Contains(r.out, answer) {
			observed.Range(func(k, _ any) bool { t.Log(k); return true })
			t.Fatalf("%s did not complete its tool round trip: %v: %.1200s", r.model, r.err, r.out)
		}
	}
	check(<-finished)
	check(<-finished)
	if first == "" || second == "" || first == second || overloads.Load() != 1 {
		t.Fatal("the two CLI calls did not overlap across an overload retry")
	}
	limit := maxRetry.Load()
	if limit < ClaudeMaxOutput || limit > MaxOutputTokens {
		t.Fatalf("the CLI's output-limit retry did not stay inside the gate: %d", limit)
	}
	t.Logf("pinned CLI requested %d tokens after max_tokens stop (initial limit %d)", limit, ClaudeMaxOutput)
	replacement := write("next.token", secondToken+"\n")
	if err := os.Rename(replacement, tokenFile); err != nil {
		t.Fatal(err)
	}
	check(run(sonnet, "high", "rotated"))
	for _, token := range []string{firstToken, secondToken} {
		if _, ok := tokens.Load(token); !ok {
			t.Fatal("the helper did not read a newly projected token")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for settled.Load() < 7 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if settled.Load() < 7 {
		t.Fatal("the CLI's tool loops did not settle")
	}

	recovery.Store(true)
	go func() { finished <- run(opus, "xhigh", "recovery") }()
	select {
	case <-outageStarted:
	case <-time.After(15 * time.Second):
		t.Fatal("running Opus task did not reach the operator outage")
	}
	select {
	case r := <-finished:
		t.Fatalf("Opus stopped during the operator outage: %v: %.800s", r.err, r.out)
	case <-time.After(2*operatorTimeout + 5*time.Second):
	}
	addr := gateway.Listener.Addr().String()
	gateway.Close()
	select {
	case r := <-finished:
		t.Fatalf("Opus stopped while the gate listener was down: %v: %.800s", r.err, r.out)
	case <-time.After(8 * time.Second):
	}
	restarted := startGate(addr)
	defer restarted.Close()
	check(<-finished)
	if outageCalls.Load() < 4 || time.Since(time.Unix(0, outageAt.Load())) < outageDuration {
		t.Fatal("Opus did not complete across the full operator outage and gate restart")
	}
}

func smokeStream(model, stop string, block map[string]any) string {
	var stream strings.Builder
	event := func(kind string, fields map[string]any) {
		fields["type"] = kind
		data, _ := json.Marshal(fields)
		_, _ = fmt.Fprintf(&stream, "event: %s\ndata: %s\n\n", kind, data)
	}
	event("message_start", map[string]any{"message": map[string]any{"id": "msg_fixture", "type": "message", "role": "assistant",
		"content": []any{}, "model": model, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]int{"input_tokens": 4, "output_tokens": 0}}})
	if block["type"] == "tool_use" {
		event("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{
			"type": "tool_use", "id": block["id"], "name": block["name"], "input": map[string]any{},
		}})
		input, _ := json.Marshal(block["input"])
		event("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}})
	} else {
		event("content_block_start", map[string]any{"index": 0, "content_block": map[string]any{"type": "text", "text": ""}})
		event("content_block_delta", map[string]any{"index": 0, "delta": map[string]any{"type": "text_delta", "text": block["text"]}})
	}
	event("content_block_stop", map[string]any{"index": 0})
	event("message_delta", map[string]any{"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": 3}})
	event("message_stop", map[string]any{})
	return stream.String()
}

func TestConfinedClaudeEnvUsesTheTwentyMinuteCallLimit(t *testing.T) {
	env := ClaudeEnv("https://gate.example.invalid", "/fixture/gate.pem", testModel)
	for _, name := range []string{"API_TIMEOUT_MS", "CLAUDE_STREAM_FIRST_BYTE_TIMEOUT_MS", "CLAUDE_STREAM_IDLE_TIMEOUT_MS", "CLAUDE_BYTE_STREAM_IDLE_TIMEOUT_MS"} {
		if !slices.Contains(env, name+"=1200000") {
			t.Errorf("confined Claude has the wrong timeout for %s", name)
		}
	}
	if !slices.Contains(env, "CLAUDE_CODE_MAX_RETRIES=15") {
		t.Error("confined Claude did not get the retry budget used by the outage proof")
	}
}

func TestModelGatePriceAndRequestValidation(t *testing.T) {
	for _, tc := range []struct {
		dollars string
		want    int64
	}{
		{"10.56", 10_560_000_000}, {"0.000000001", 1}, {"3", 3_000_000_000},
		{"", 0}, {"0", 0}, {"1e3", 0}, {"-1", 0}, {"2.9999999999", 0}, {"2.", 0},
	} {
		if got, err := ParseDollars(tc.dollars); got != tc.want || (err != nil) != (tc.want == 0) {
			t.Errorf("dollar parsing for %q: %d %v", tc.dollars, got, err)
		}
	}
	usage := Usage{Input: 12, Output: 7, CacheWrite: 23, HourWrites: 3, CacheRead: 8}
	cost, ok := ActualCost("claude-opus-5-6", 32, usage)
	if !ok || cost != 313_600 {
		t.Fatalf("wrong cache-aware cost %d, valid=%t", cost, ok)
	}
	body := `{"model":"claude-opus-5-6","messages":[{"role":"user","content":"hi"}],"max_tokens":512`
	for _, field := range []string{
		`,"speed":"fast"`, `,"service_tier":"auto"`, `,"inference_geo":"us"`,
		`,"tools":[{"type":"web_search_20250305","name":"web_search"}]`, `,"mcp_servers":[]`,
		`,"model":"claude-opus-5-6"`, `,"m\u006fdel":"claude-sonnet-5-6"`, `,"max_tokens":1`,
	} {
		if _, err := requestBody([]byte(body+field+"}"), MessagesPath, nil); err == nil {
			t.Errorf("accepted unpriced or ambiguous field %s", field)
		}
	}
	if _, err := requestBody([]byte(body+"}"), MessagesPath, http.Header{"Anthropic-Beta": {"fast-mode-2026-02-01"}}); err == nil {
		t.Error("accepted an unpriced beta")
	}
	if _, err := requestBody([]byte(body+"}"), MessagesPath, nil); err != nil {
		t.Error("refused a priced Messages request")
	}
}
