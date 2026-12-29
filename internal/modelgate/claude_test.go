package modelgate

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/credentialredact"
)

type smokeRoundTrip func(*http.Request) (*http.Response, error)

func (fn smokeRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

// CI runs this inside the agent image with --network none. Native mode only
// uses the loopback fixture. A local developer can opt into the rejecting
// loopback proxy when a network namespace is unavailable.
func TestClaudeCodeModelGate(t *testing.T) {
	mode := os.Getenv("DUET_CLAUDE_SMOKE")
	if mode != "isolated" && mode != "proxy" {
		t.Skip("run with the real Claude binary in an isolated network namespace")
	}
	bin, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal("Claude binary is missing")
	}
	const model = "claude-sonnet-5-6"
	const operatorToken = "fixture.operator.token"
	const firstToken = "fixture.pod.one"
	const secondToken = "fixture.pod.two"
	const apiKey = "sk-ant-api03-SYNTHETIC-CONSOLE-KEY"
	const workspace = "wrkspc_cli_fixture"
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
	enabled, key, gateToken := write("enabled", "true\n"), write("key", apiKey), write("gate.token", operatorToken)
	var tokens sync.Map
	var settled atomic.Int32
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
		switch req.Operation {
		case OpAuthorize, OpReserve:
			if req.PodToken != firstToken && req.PodToken != secondToken || req.Model != "" && req.Model != model {
				t.Error("Claude did not use the projected token or pinned model")
				w.WriteHeader(403)
				return
			}
			auth := Authorization{Session: "duet-fixture", SessionUID: "fixture-uid", Models: []string{model}, Deadline: time.Now().Add(time.Minute)}
			if req.Operation == OpReserve {
				tokens.Store(req.PodToken, true)
				auth.Reservation = "fixture-reservation"
			}
			if err := json.NewEncoder(w).Encode(auth); err != nil {
				t.Error("could not write fixture authorization")
			}
		case OpSettle:
			if req.Usage != nil {
				settled.Add(1)
			}
			w.WriteHeader(204)
		default:
			t.Error("unexpected operator operation")
			w.WriteHeader(400)
		}
	}))
	defer operator.Close()
	var calls atomic.Int32
	transport := smokeRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != upstreamURL+MessagesPath || r.Header.Get("X-Api-Key") != apiKey ||
			r.Header.Get("Authorization") != "" {
			t.Error("Claude request did not cross the credential boundary correctly")
		}
		calls.Add(1)
		const response = `event: message_start
data: {"type":"message_start","message":{"id":"msg_fixture","type":"message","role":"assistant","content":[],"model":"claude-sonnet-5-6","stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":4,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"mock-gateway-answer"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":3}}

event: message_stop
data: {"type":"message_stop"}

`
		return &http.Response{StatusCode: 200, Header: http.Header{
			"Content-Type": {"text/event-stream"}, "Anthropic-Workspace-Id": {workspace},
		}, Body: io.NopCloser(strings.NewReader(response))}, nil
	})
	handler, err := New(Config{
		EnabledFile: enabled, APIKeyFile: key, WorkspaceID: workspace,
		OperatorURL: operator.URL, OperatorCAFile: trust("operator.pem", operator), OperatorTokenFile: gateToken,
		UpstreamTransport: transport,
	}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	var observed sync.Map
	gateway := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Record only capability names and JSON keys on test failure. These
		// help qualify each CLI pin without printing prompts or credentials.
		if r.Method == http.MethodPost && r.URL.Path == MessagesPath {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(body))
				obj, _ := decodeObject(body)
				for name := range obj {
					observed.Store("body:"+name, true)
				}
			}
			for _, v := range r.Header.Values("Anthropic-Beta") {
				observed.Store("beta:"+v, true)
			}
			// The helper sends both forms. The gate only uses the bearer.
			if r.Header.Get("X-Api-Key") == "" || r.Header.Get("X-Api-Key") != podBearer(r) {
				t.Error("Claude did not use the documented helper headers")
			}
		}
		handler.ServeHTTP(w, r)
	}))
	defer gateway.Close()
	ca := trust("gate.pem", gateway)
	blocked := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer blocked.Close()

	run := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "--model", model, "--effort", "high", "--settings", ClaudeSettings(tokenFile),
			"--setting-sources", "", "--strict-mcp-config", "--no-session-persistence", "--max-turns", "1", "-p")
		cmd.Dir = dir
		cmd.Env = append([]string{
			"HOME=" + dir, "CLAUDE_CONFIG_DIR=" + filepath.Join(dir, ".claude"),
			"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "TERM=dumb",
			"CI=true", "API_TIMEOUT_MS=8000",
		}, ClaudeEnv(gateway.URL, ca, model)...)
		if mode == "proxy" {
			cmd.Env = append(cmd.Env, "HTTPS_PROXY="+blocked.URL, "HTTP_PROXY="+blocked.URL,
				"ALL_PROXY="+blocked.URL, "NO_PROXY=127.0.0.1,localhost")
		}
		cmd.Stdin = strings.NewReader("Reply with the test answer.\n")
		out, err := cmd.CombinedOutput()
		clean := credentialredact.Scrub(string(out), operatorToken, firstToken, secondToken, apiKey)
		if err != nil || !strings.Contains(clean, "mock-gateway-answer") {
			observed.Range(func(k, _ any) bool { t.Log(k); return true })
			if len(clean) > 1200 {
				clean = clean[:1200]
			}
			t.Fatalf("Claude did not complete via the model gate: %v: %s", err, clean)
		}
	}
	run()
	replacement := write("next.token", secondToken+"\n")
	if err := os.Rename(replacement, tokenFile); err != nil {
		t.Fatal(err)
	}
	run()
	for _, token := range []string{firstToken, secondToken} {
		if _, ok := tokens.Load(token); !ok {
			t.Fatal("the helper did not read a newly projected token")
		}
	}
	if calls.Load() < 2 || settled.Load() < 2 {
		t.Fatal("the CLI did not complete two settled streams")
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
	cost, ok := ActualCost("claude-opus-5-6", 32, false, usage)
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
