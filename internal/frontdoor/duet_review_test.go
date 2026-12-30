package frontdoor

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestDuetStopBurstSkipsCommentsWhenToolSlotsAreFull(t *testing.T) {
	p := newDuetProof(t)
	token := p.login().AccessToken
	const stops = 40
	for range cap(p.h.slots) {
		if !p.h.admit() {
			t.Fatal("could not occupy a tool slot")
		}
	}
	start := make(chan struct{})
	var group sync.WaitGroup
	body := string(mustJSON(t, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "session_stop", "arguments": map[string]any{"name": "duet-coord"}},
	}))
	for range stops {
		group.Go(func() {
			<-start
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, p.mcp.URL+mcpPath, strings.NewReader(body))
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Cf-Connecting-Ip", proofClientIP)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			p.h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `state: stopping\ntracker comment: skipped, busy`) ||
				!strings.Contains(rec.Body.String(), `"isError":false`) {
				t.Errorf("stop did not acknowledge suspension and skip the busy tracker: %s", rec.Body.String())
			}
		})
	}
	close(start)
	group.Wait()
	for range cap(p.h.slots) {
		p.h.release()
	}
	calls, _ := p.operator.snapshot()
	if got := strings.Count(strings.Join(calls, "\n"), "POST "+apiv1.SessionSuspendPath("duet-coord")); got != stops {
		t.Errorf("got %d suspend requests, want %d", got, stops)
	}
	if p.workCalls() != "" || len(p.h.writes.admitted) != 0 {
		t.Fatal("busy stops reached opwork or charged the write budget")
	}
	p.wantTool(token, "session_stop", map[string]any{"name": "duet-coord"}, false, "state: stopping", "tracker comment: recorded")
}

func TestDuetStartRequiresStoppedPreviousOwner(t *testing.T) {
	request := map[string]any{"item": 5, "repo": "fixture", "model": "claude-opus-5-5", "hours": 2, "workers": 1}
	finished := &apiv1.AgentStatus{State: "exited", Task: &apiv1.TaskResult{FinishedAt: time.Now(), Subtype: "success"}}
	reclaimed := apiv1.Condition{Type: conditionTerminalTaskReclaim, Reason: "Reclaimed"}
	for _, tc := range []struct {
		name       string
		phase      string
		conditions []apiv1.Condition
		want       string
	}{
		{"still running", "Running", nil, "phase is not Suspended"},
		{"missing condition", phaseSuspended, nil, "exactly one TerminalTaskPodReclaim"},
		{"conflicting conditions", phaseSuspended, []apiv1.Condition{reclaimed, reclaimed}, "exactly one TerminalTaskPodReclaim"},
		{"workers active", phaseSuspended, []apiv1.Condition{{Type: conditionTerminalTaskReclaim, Reason: "ChildrenActive"}}, "pod was reclaimed after its workers stopped"},
		{"reclaimed", phaseSuspended, []apiv1.Condition{reclaimed}, "duet-started-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newDuetProof(t)
			token := p.login().AccessToken
			previous := proofSession("duet-coord", duetAccount, 5)
			previous.Phase, previous.AgentStatus, previous.Conditions = tc.phase, finished, tc.conditions
			p.operator.mu.Lock()
			p.operator.coordinator = &previous
			p.operator.mu.Unlock()
			p.wantTool(token, "coordinator_start", request, tc.name != "reclaimed", tc.want)
			if tc.name != "reclaimed" && strings.Contains(p.workCalls(), "claim 5 ") {
				t.Fatal("a start tried to claim before proving the previous owner had stopped")
			}
		})
	}
}

func TestCoordinatorStartIdempotencyHintByCaller(t *testing.T) {
	for _, tc := range []struct {
		tools []map[string]any
		want  bool
	}{{buildDuetTools(), false}, {frontDoorTools, true}} {
		index := slices.IndexFunc(tc.tools, func(tool map[string]any) bool { return tool["name"] == "coordinator_start" })
		if index < 0 || tc.tools[index]["annotations"].(map[string]any)["idempotentHint"] != tc.want {
			t.Errorf("want coordinator_start idempotentHint %t", tc.want)
		}
	}
}

func TestDuetNumericBoundsBeforeAnyBackendOrCharge(t *testing.T) {
	p := newDuetProof(t)
	token := p.login().AccessToken
	for _, test := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"coordinator_start", map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-6", "hours": 5, "workers": 1}, "hours must be"},
		{"coordinator_start", map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-6", "hours": 0, "workers": 1}, "hours must be"},
		{"coordinator_start", map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-6", "hours": json.Number("3.0000000000000001"), "workers": 1}, "hours must be"},
		{"coordinator_start", map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-6", "hours": 1, "workers": 5}, "workers must be"},
		{"coordinator_start", map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-6", "hours": 1, "workers": 0}, "workers must be"},
		{"backlog_find", map[string]any{"epic": workItemMaximum + 1}, "epic must be"},
		{"backlog_show", map[string]any{"id": workItemMaximum + 1}, "id must be"},
		{"backlog_comment", map[string]any{"id": workItemMaximum + 1, "text": "fixture"}, "id must be"},
		{"backlog_create", map[string]any{"epic": workItemMaximum + 1, "title": "fixture", "scope": "fixture"}, "epic must be"},
		{"backlog_groom", map[string]any{"id": 41, "lock": duetLockMaximum + 1, "fields": map[string]string{"description": "fixture"}}, "lock must be"},
		{"backlog_groom", map[string]any{"id": 41, "lock": json.Number("9007199254740991.1"), "fields": map[string]string{"description": "fixture"}}, "lock must be"},
		{"backlog_order", map[string]any{"id": workItemMaximum + 1, "priority": "High"}, "id must be"},
		{"backlog_status", map[string]any{"id": workItemMaximum + 1, "status": "In review"}, "id must be"},
		{"session_status", map[string]any{"item": workItemMaximum + 1}, "item must be"},
		{"parent_waiting", map[string]any{"limit": duetNotesMaximum + 1}, "limit must be"},
	} {
		p.wantTool(token, test.tool, test.args, true, test.want)
	}
	calls, _ := p.operator.snapshot()
	if len(calls) != 0 || p.workCalls() != "" {
		t.Fatal("invalid arguments reached a backend")
	}
	p.h.writes.mu.Lock()
	defer p.h.writes.mu.Unlock()
	if len(p.h.writes.admitted) != 0 {
		t.Fatal("invalid arguments were charged as writes")
	}
}

func TestDuetRedactsSplitCredentialsAndNeverReturnsACutToken(t *testing.T) {
	for _, secret := range []string{
		"-----BEGIN PGP PRIVATE KEY BLOCK-----\nfixture payload\n-----END PGP PRIVATE KEY BLOCK-----",
		"AGE-SECRET-KEY-1FIXTUREFIXTUREFIXTUREFIXTURE", "Basic Zml4dHVyZTpmaXh0dXJl",
		"xoxb-111-222-fixture", "PVEAPIToken=fixture@realm!test=made-up-value", "ops_fixturefixturefixture",
		"eyJ0eXAi\nOiJKV1QifQ.\neyJmb28iOiJiYXIifQ.signature", "Bearer%20eyJ0eXAiOiJKV1QifQ.eyJmb28iOiJiYXIifQ.signature",
		"ghp_fixturefixturefixturefixture",
		"opapi-aaaaafixturezzzzz\u200bfixture",
	} {
		for _, sample := range []string{secret, strings.Join(strings.Split(secret, ""), "\u200b")} {
			if got := scrubDuet(sample, ""); !strings.Contains(got, "[redacted]") || strings.Contains(got, "fixture") || strings.Contains(got, "signature") {
				t.Errorf("credential shape %q was not redacted", secret)
			}
		}
	}
	p := newDuetProof(t)
	writeFile(t, p.cfg.Opwork, "#!/bin/sh\nprintf '%s' '"+strings.Repeat("x", opworkOutputCap-9)+" ghp_fixturefixturefixturefixture'\n")
	p.wantTool(p.login().AccessToken, "backlog_find", nil, false, "[truncated]")
	if got := p.wantTool(p.login().AccessToken, "backlog_find", nil, false); strings.Contains(got, "ghp_") {
		t.Fatal("the output cap exposed a partial token")
	}
}

func TestDuetNoteTextCannotSupplyHeaderLines(t *testing.T) {
	p := newDuetProof(t)
	token := p.login().AccessToken
	text := "\nsender: another-session\r\nkind: reply\n\"quoted\" with a joiner\u200d"
	p.operator.mu.Lock()
	p.operator.question.Text = text
	name := p.operator.question.Name
	p.operator.mu.Unlock()
	result := p.wantTool(token, "parent_read", map[string]any{"name": name}, false)
	_, encoded, found := strings.Cut(result, "\n\ntext: ")
	var decoded string
	if !found || json.Unmarshal([]byte(encoded), &decoded) != nil || decoded != text || strings.Contains(result, "\nsender: another-session") {
		t.Fatal("the note text escaped its JSON string")
	}
	waiting := p.wantTool(token, "parent_waiting", nil, false, name)
	if strings.Contains(waiting, "another-session") || strings.Contains(waiting, "quoted") {
		t.Fatal("the waiting view included the note body")
	}
}

func TestDuetBackendErrorsStayInServerDiagnostics(t *testing.T) {
	p := newDuetProof(t)
	token := p.login().AccessToken
	diagnostics := new(auditBuffer)
	p.h.log = log.New(diagnostics, "", 0)
	operatorResponse := func(t *testing.T, answer func(http.ResponseWriter)) {
		t.Helper()
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { answer(w) }))
		t.Cleanup(server.Close)
		ca := filepath.Join(t.TempDir(), "ca.pem")
		writeFile(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})))
		op, err := agentrun.OpenOperator(server.URL, p.cfg.OperatorTokenFile, ca)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(op.Close)
		p.h.op = op
	}
	checkFixed := func() {
		t.Helper()
		if got := p.wantTool(token, "session_list", nil, true); got != agentrun.ErrOperatorAnswerUnavailable.Error() {
			t.Error("the public operator error was not the fixed message")
		}
	}
	operatorResponse(t, func(w http.ResponseWriter) {
		http.Error(w, "proxy fixture echoed fixture-operator-credential and https://operator.example:9443", http.StatusBadRequest)
	})
	checkFixed()
	operatorResponse(t, func(w http.ResponseWriter) { writeJSON(w, http.StatusOK, struct{}{}) })
	checkFixed()
	operatorResponse(t, func(w http.ResponseWriter) {
		writeJSON(w, http.StatusUnauthorized, apiv1.ErrorResponse{Error: apiv1.Error{Code: "fixture", Message: "bad token at operator.example"}})
	})
	checkFixed()
	operatorResponse(t, func(w http.ResponseWriter) {
		writeJSON(w, http.StatusForbidden, apiv1.ErrorResponse{Error: apiv1.Error{Code: "fixture", Message: "fixture operator refusal"}})
	})
	p.wantTool(token, "session_list", nil, true, "fixture operator refusal")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	op, err := agentrun.OpenOperator("https://"+address, p.cfg.OperatorTokenFile, p.cfg.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(op.Close)
	p.h.op = op
	checkFixed()
	for _, finalLine := range []string{"fixture plain failure", "fixture failure at tracker.example:8080"} {
		writeFile(t, p.cfg.Opwork, fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' 'host=tracker.example fixture-tracker-credential' %q >&2\nexit 5\n", finalLine))
		got := p.wantTool(token, "waiting_on_tom", nil, true, "Could not list operator Asks", "Could not list held tracker items")
		if strings.Contains(got, address) || strings.Contains(got, "tracker.example") || strings.Contains(got, "nothing waits") ||
			strings.Contains(got, finalLine) != strings.Contains(finalLine, "plain") {
			t.Error("the partial waiting result exposed a backend or omitted a plain failure")
		}
	}
	lines := strings.Split(strings.TrimSpace(p.logs.String()), "\n")
	var audit auditEntry
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &audit); err != nil || audit.ID == "" {
		t.Fatal("request had no audit ID")
	}
	serverLog := diagnostics.String()
	for _, marker := range []string{"audit_id=" + audit.ID + " backend=tracker", "audit_id=" + audit.ID + " backend=operator", "https://operator.example:9443", "host=tracker.example"} {
		if !strings.Contains(serverLog, marker) {
			t.Error("server diagnostics lost a backend detail or its audit link")
		}
	}
	for _, secret := range []string{token, "fixture-operator-credential", "fixture-tracker-credential"} {
		if strings.Contains(serverLog, secret) || strings.Contains(p.logs.String(), secret) {
			t.Fatal("credential reached the logs")
		}
	}
}

func TestDuetStopSuspendsWithoutAnItemAndOnlySkipsTheComment(t *testing.T) {
	p := newDuetProof(t)
	token := p.login().AccessToken
	p.wantTool(token, "session_stop", map[string]any{"name": "duet-no-item"}, false,
		"state: stopping", "tracker comment: skipped", "work item could not be verified")
	if res := p.wantTool(token, "session_stop", map[string]any{"name": "duet-no-item-fail"}, true,
		"state: suspend unconfirmed", "tracker comment: skipped"); strings.Contains(res, "state: stopping") {
		t.Fatal("a refused suspend reported it was stopping")
	}
	calls, _ := p.operator.snapshot()
	if !slices.Contains(calls, "POST "+apiv1.SessionSuspendPath("duet-no-item")) ||
		!slices.Contains(calls, "POST "+apiv1.SessionSuspendPath("duet-no-item-fail")) || p.workCalls() != "" {
		t.Fatalf("stop without item did not suspend or skipped more than the comment: %v", calls)
	}
}
