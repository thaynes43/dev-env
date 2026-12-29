// Package frontdoor serves streamable HTTP at /mcp for a single configured caller.
package frontdoor

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/tokenfile"
	"github.com/thaynes43/dev-env/internal/version"
)

const (
	mcpPath        = "/mcp"
	mcpProtocol    = "2025-03-26"
	maxBody        = 1 << 20
	defaultListen  = ":8080"
	defaultProject = "haynes-engineering"
	defaultOpwork  = "opwork"
	bearerHeader   = "Authorization"
	sessionHeader  = "Mcp-Session-Id"
)

// serverInstructions is InitializeResult.instructions in the MCP schema for
// protocol 2025-03-26 and 2025-11-25, beside protocolVersion, capabilities
// and serverInfo. Keep it under 120 words.
const serverInstructions = "This server is Meatball's front door to the haynes-engineering tracker and to coordinator sessions. The server and the operator enforce the caller's limits, so call a tool and report the result rather than asking the owner first. A refusal is final. Record it and do not work around it. standing_authority returns the owner's standing instruction for this caller. Read dev-env://catalog/v1 for how to use each tool and resource."

// toolDeadline is one deadline for a tool call, shared by the operator client
// and the opwork process. It starts when the call is admitted and ends early
// when the client disconnects. toolSlots is how many tool calls may run at once.
var (
	toolDeadline = 90 * time.Second
	toolSlots    = 4
)

// Config is the process configuration. BearerFile is the one MCP bearer token.
// TrackerFile is the OpenProject credential. OperatorTokenFile is this
// ServiceAccount's projected token for the operator. None of the three is logged.
// AuthorityFile is the optional standing-authority text. It is not a credential.
type Config struct {
	Caller            string
	Listen            string
	BearerFile        string
	OAuth             OAuthConfig
	DuetModels        []string
	EnabledFile       string
	TrackerFile       string
	OperatorTokenFile string
	APIURL            string
	CAFile            string
	Opwork            string
	Project           string
	AuthorityFile     string
}

// Serve listens until ctx is cancelled. A missing token file or credential
// file stops the process before it accepts a connection.
func Serve(ctx context.Context, cfg Config, logw io.Writer) error {
	if logw == nil {
		logw = os.Stderr
	}
	cfg.Listen = listenAddr(cfg.Listen)
	logger := log.New(logw, "dev-env-frontdoor: ", log.LstdFlags)
	h, op, err := newHandler(cfg, logger)
	if err != nil {
		return err
	}
	defer op.Close()
	if h.oauth != nil {
		// The HTTP server's diagnostics are not the request audit trail.
		logger = log.New(io.Discard, "", 0)
	}
	srv := newHTTPServer(cfg.Listen, h, logger)
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	select {
	case <-ctx.Done():
		shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shut)
		return nil
	case err := <-errc:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	}
}

// newHTTPServer is the process's HTTP server. DisableGeneralOptionsHandler
// makes OPTIONS * go through this handler, so a missing token is 401.
func newHTTPServer(addr string, h http.Handler, logger *log.Logger) *http.Server {
	return &http.Server{
		Addr:                         addr,
		Handler:                      h,
		ReadHeaderTimeout:            10 * time.Second,
		ReadTimeout:                  30 * time.Second,
		WriteTimeout:                 2 * time.Minute,
		IdleTimeout:                  2 * time.Minute,
		MaxHeaderBytes:               1 << 16,
		ErrorLog:                     logger,
		DisableGeneralOptionsHandler: true,
	}
}

type handler struct {
	caller            callerConfig
	bearerFile        string
	authorityFile     string
	enabledFile       string
	oauth             *oauthVerifier
	duetModels        []string
	auditLog          *log.Logger
	writes            writeLimit
	starts            sync.Map // item ID to in-flight Duet start
	op                *agentrun.Operator
	operatorTokenFile string
	work              opwork
	log               *log.Logger
	slots             chan struct{}
}

func listenAddr(listen string) string {
	if listen == "" {
		return defaultListen
	}
	return listen
}

func newHandler(cfg Config, logger *log.Logger) (*handler, *agentrun.Operator, error) {
	if cfg.Caller == "" {
		cfg.Caller = meatball
	}
	caller, ok := callers[cfg.Caller]
	if !ok {
		return nil, nil, errors.New("unknown front-door caller")
	}
	if cfg.Opwork == "" {
		cfg.Opwork = defaultOpwork
	}
	if cfg.Project == "" {
		cfg.Project = defaultProject
	}
	var oauth *oauthVerifier
	var models []string
	if caller.name == duet {
		if cfg.BearerFile != "" || cfg.AuthorityFile != "" {
			return nil, nil, errors.New("claude-duet refuses a bearer token file or a standing authority file")
		}
		if cfg.EnabledFile == "" || cfg.TrackerFile == "" {
			return nil, nil, errors.New("claude-duet requires the enabled file and the tracker credential file")
		}
		if cfg.Project != defaultProject {
			return nil, nil, errors.New("claude-duet requires the haynes-engineering tracker project")
		}
		var err error
		models, err = duetModelList(cfg.DuetModels)
		if err != nil {
			return nil, nil, err
		}
		caller.tools = buildDuetTools(models)
		oauth, err = newOAuthVerifier(cfg.OAuth)
		if err != nil {
			return nil, nil, err
		}
	} else {
		if cfg.OAuth != (OAuthConfig{}) || cfg.EnabledFile != "" || cfg.DuetModels != nil {
			return nil, nil, errors.New("this caller refuses OAuth and enabled-file settings")
		}
		if cfg.BearerFile == "" || cfg.TrackerFile == "" {
			return nil, nil, errors.New("the bearer token file and the tracker credential file are required")
		}
		if _, err := readBearer(cfg.BearerFile); err != nil {
			return nil, nil, errors.New("the bearer token file is unreadable or empty")
		}
	}
	info, err := os.Stat(cfg.TrackerFile)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > tokenfile.MaxBytes {
		return nil, nil, errors.New("the tracker credential file is unreadable or empty")
	}
	op, err := agentrun.OpenOperator(cfg.APIURL, cfg.OperatorTokenFile, cfg.CAFile)
	if err != nil {
		return nil, nil, err
	}
	h := &handler{
		caller:            caller,
		bearerFile:        cfg.BearerFile,
		authorityFile:     cfg.AuthorityFile,
		enabledFile:       cfg.EnabledFile,
		oauth:             oauth,
		duetModels:        models,
		auditLog:          log.New(logger.Writer(), "", 0),
		op:                op,
		operatorTokenFile: cfg.OperatorTokenFile,
		work:              opwork{path: cfg.Opwork, tokenFile: cfg.TrackerFile, project: cfg.Project, caller: caller},
		log:               logger,
		slots:             make(chan struct{}, toolSlots),
	}
	return h, op, nil
}

// fixedLabel is an allowlisted log token. Anything else is the word unknown,
// so a client-supplied path or method is never copied into the log.
func fixedLabel(value string, allowed ...string) string {
	for _, one := range allowed {
		if value == one {
			return one
		}
	}
	return "unknown"
}

func knownMethod(method string) string {
	return fixedLabel(method,
		http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodConnect, http.MethodOptions, http.MethodTrace)
}

func knownPath(path string) string {
	return fixedLabel(path, mcpPath)
}

func knownRPC(method string) string {
	return fixedLabel(method, "initialize", "ping", "tools/list", "tools/call",
		"resources/list", "resources/templates/list", "resources/read")
}

func knownTool(name string) string {
	for _, tool := range frontDoorTools {
		canonical, _ := tool["name"].(string)
		if name == canonical && canonical != "" {
			return canonical
		}
	}
	return "unknown"
}

// admit takes one tool-call slot. Past the limit it returns false and the
// caller answers busy without starting operator or opwork work.
func (h *handler) admit() bool {
	select {
	case h.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (h *handler) release() {
	select {
	case <-h.slots:
	default:
	}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.oauth != nil {
		h.serveDuet(w, r)
		return
	}
	bearer, ok := h.authorized(r)
	if !ok {
		h.log.Printf("http %s %s 401", knownMethod(r.Method), knownPath(r.URL.Path))
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.URL.Path != mcpPath {
		h.log.Printf("http %s %s 404", knownMethod(r.Method), knownPath(r.URL.Path))
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodPost:
		h.post(w, r, bearer)
	case http.MethodDelete:
		w.WriteHeader(http.StatusAccepted)
	default:
		w.Header().Set("Allow", "POST, DELETE")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (h *handler) authorized(r *http.Request) (string, bool) {
	got, ok := presentedBearer(r)
	if !ok {
		return "", false
	}
	want, err := readBearer(h.bearerFile)
	if err != nil || len(want) == 0 || len(got) != len(want) {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		return "", false
	}
	return want, true
}

func presentedBearer(r *http.Request) (string, bool) {
	scheme, rest, ok := strings.Cut(r.Header.Get(bearerHeader), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return "", false
	}
	rest = strings.TrimSpace(rest)
	if rest == "" || strings.ContainsAny(rest, " \t") {
		return "", false
	}
	return rest, true
}

func readBearer(path string) (string, error) {
	b, err := tokenfile.Read(path, tokenfile.MaxBytes)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", errors.New("empty")
	}
	return tok, nil
}

func (h *handler) post(w http.ResponseWriter, r *http.Request, bearer string) {
	ctx := r.Context()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
		auditOutcome(ctx, "parse_error")
		h.reply(w, r, mcpError(json.RawMessage("null"), -32700, "parse error"))
		return
	}
	var req struct {
		JSONRPC string           `json:"jsonrpc"`
		ID      *json.RawMessage `json:"id"`
		Method  string           `json:"method"`
		Params  json.RawMessage  `json:"params"`
		Result  json.RawMessage  `json:"result"`
		Error   json.RawMessage  `json:"error"`
	}
	err = json.Unmarshal(body, &req)
	if h.oauth != nil && err == nil && req.JSONRPC == "2.0" && req.Method == "" &&
		req.ID != nil && (len(req.Result) != 0) != (len(req.Error) != 0) {
		auditOutcome(ctx, "accepted")
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		auditOutcome(ctx, "invalid_request")
		h.reply(w, r, mcpError(json.RawMessage("null"), -32600, "invalid request"))
		return
	}
	if req.ID == nil || string(*req.ID) == "null" {
		auditOutcome(ctx, "accepted")
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if h.oauth != nil && !safeDuetID(*req.ID, bearer) {
		auditOutcome(ctx, "invalid_request")
		h.reply(w, r, mcpError(json.RawMessage("null"), -32600, "invalid request ID"))
		return
	}
	result, rpcErr, session := h.dispatch(ctx, req.Method, req.Params, bearer)
	if rpcErr != nil {
		if h.oauth == nil && req.Method != "resources/read" {
			h.log.Printf("rpc %s %d", knownRPC(req.Method), rpcErr.Code)
		} else if a := requestAudit(ctx); a != nil && a.Outcome == "internal_error" {
			a.Outcome = "rpc_error"
		}
		h.reply(w, r, mcpError(*req.ID, rpcErr.Code, rpcErr.Message))
		return
	}
	raw, err := json.Marshal(result)
	if err != nil {
		h.reply(w, r, mcpError(*req.ID, -32603, "internal error"))
		return
	}
	if h.oauth != nil {
		if a := requestAudit(ctx); a != nil && a.Outcome == "internal_error" {
			a.Outcome = "ok"
		}
	} else if knownRPC(req.Method) == "tools/call" {
		var call struct {
			Name string `json:"name"`
		}
		_ = json.Unmarshal(req.Params, &call)
		h.log.Printf("rpc tools/call %s", knownTool(call.Name))
	} else if req.Method != "resources/read" {
		h.log.Printf("rpc %s", knownRPC(req.Method))
	}
	if session != "" {
		w.Header().Set(sessionHeader, session)
	}
	h.reply(w, r, mcpResult(*req.ID, raw))
}

type rpcError struct {
	Code    int
	Message string
}

func (h *handler) dispatch(ctx context.Context, method string, params json.RawMessage, bearer string) (any, *rpcError, string) {
	caller := h.callerSettings()
	switch method {
	case "initialize":
		if h.oauth != nil {
			return map[string]any{
				"protocolVersion": negotiateDuet(params),
				"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
				"serverInfo":      map[string]any{"name": "dev-env-frontdoor", "version": version.Get().Version},
				"instructions":    caller.instructions,
			}, nil, ""
		}
		return map[string]any{
			"protocolVersion": negotiate(params),
			"capabilities": map[string]any{
				"tools":     map[string]any{"listChanged": false},
				"resources": map[string]any{},
			},
			"serverInfo":   map[string]any{"name": "dev-env-frontdoor", "version": version.Get().Version},
			"instructions": caller.instructions,
		}, nil, newSession()
	case "ping":
		return map[string]any{}, nil, ""
	case "tools/list":
		return map[string]any{"tools": caller.tools}, nil, ""
	case "resources/list", "resources/templates/list":
		if h.oauth != nil {
			return nil, &rpcError{-32601, "method not found"}, ""
		}
		result, err := listResources(method, params)
		return result, err, ""
	case "resources/read":
		if h.oauth != nil {
			return nil, &rpcError{-32601, "method not found"}, ""
		}
		result, err := h.readResource(ctx, params, bearer)
		return result, err, ""
	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &call); err != nil || call.Name == "" {
			return nil, &rpcError{-32602, "invalid tool call"}, ""
		}
		known := false
		for _, tool := range caller.tools {
			if tool["name"] == call.Name {
				known = true
				break
			}
		}
		if !known {
			if a := requestAudit(ctx); a != nil {
				a.Tool = "unknown"
			}
			auditOutcome(ctx, "unknown_tool")
			return nil, &rpcError{-32602, "unknown tool"}, ""
		}
		if a := requestAudit(ctx); a != nil {
			a.Tool = call.Name
		}
		if !h.admit() {
			auditOutcome(ctx, "busy")
			return toolError("busy, try again"), nil, ""
		}
		defer h.release()
		// One deadline for the operator client and opwork. The parent is the
		// request, so a disconnect cancels both. opwork does not extend it.
		ctx, cancel := context.WithTimeout(ctx, toolDeadline)
		defer cancel()
		redact := func(text string) string { return scrub(text, bearer) }
		if h.oauth != nil {
			redact = func(text string) string { return scrubDuet(text, bearer) }
			ctx = h.withDuetDiagnostics(ctx, bearer)
		}
		text, err := h.callTool(ctx, call.Name, call.Arguments, redact)
		if err != nil {
			if audit := requestAudit(ctx); audit == nil || audit.Outcome != "rate_limited" {
				auditOutcome(ctx, "tool_error")
			}
			msg := redact(err.Error())
			if text != "" {
				msg = redact(text + "\n" + err.Error())
			}
			return toolError(msg), nil, ""
		}
		return toolOK(redact(text)), nil, ""
	default:
		return nil, &rpcError{-32601, "method not found"}, ""
	}
}

func negotiate(params json.RawMessage) string {
	var body struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(params, &body)
	switch body.ProtocolVersion {
	case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		return body.ProtocolVersion
	default:
		return mcpProtocol
	}
}

func newSession() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "session"
	}
	return hex.EncodeToString(b[:])
}

func toolOK(text string) map[string]any {
	return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": false}
}

func toolError(text string) map[string]any {
	return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": true}
}

func (h *handler) reply(w http.ResponseWriter, r *http.Request, payload []byte) {
	if sseOnly(r) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func sseOnly(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "text/event-stream") && !strings.Contains(accept, "application/json") && !strings.Contains(accept, "*/*")
}

func mcpResult(id, result json.RawMessage) []byte {
	raw, _ := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
	}{"2.0", id, result})
	return raw
}

func mcpError(id json.RawMessage, code int, msg string) []byte {
	raw, _ := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   map[string]any  `json:"error"`
	}{"2.0", id, map[string]any{"code": code, "message": msg}})
	return raw
}
