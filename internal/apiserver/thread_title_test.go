package apiserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const testNativeThreadID = "0199a000-0000-7000-8000-000000000002"

func TestThreadTitlesDefaultOff(t *testing.T) {
	const host = "codex-host"
	f := newFixture(t)
	f.codexHostPod(host)
	ex := &threadExec{out: hostThreadOutput(t, host, apiv1.ThreadResponded, "")}
	f.srv.Exec = ex
	startPath := apiv1.SessionThreadsPath(host)
	titlePath := apiv1.SessionThreadTitlePath(host, testNativeThreadID)
	req := apiv1.ThreadTitleRequest{Title: "A title"}
	// The legacy catch-all answers before it authenticates a caller.
	for _, token := range []string{"", tokHuman} {
		e := wantError(t, f.do(http.MethodPut, titlePath, token, req), http.StatusNotFound, apiv1.CodeNotFound)
		if e.Message != "no route PUT "+titlePath {
			t.Fatalf("unknown route message %q", e.Message)
		}
	}

	const legacyStart = `{"model":"gpt-6-astra","effort":"xhigh","name":"thread-1","repo":"dev-env","wait":"5m0s","handoff":"synthetic task"}`
	for _, title := range []string{`"A title"`, `""`, "null", "42"} {
		withTitle := strings.TrimSuffix(legacyStart, "}") + `,"title":` + title + "}"
		e := wantError(t, f.do(http.MethodPost, startPath, tokHuman, withTitle), http.StatusBadRequest, apiv1.CodeBadRequest)
		if e.Message != `the body is not a valid request: json: unknown field "title"` {
			t.Fatalf("legacy title refusal %q", e.Message)
		}
	}
	if ex.calls() != 0 {
		t.Fatalf("disabled title reached the host: %q", ex.cmds)
	}

	withoutTitle := f.do(http.MethodPost, startPath, tokHuman, legacyStart)
	threadAnswer(t, withoutTitle)
	const legacyCommand = "dev-agents/codex-host/agent: agentd ctl thread-start --model gpt-6-astra --effort xhigh --name thread-1 --wait 5m0s --repo dev-env"
	if ex.calls() != 1 || ex.cmds[0] != legacyCommand || ex.stdin[0] != "synthetic task" {
		t.Fatalf("legacy host command %q, stdin %q", ex.cmds, ex.stdin)
	}
	f.srv.ThreadTitles = true
	f.h = f.srv.Handler()
	enabled := f.do(http.MethodPost, startPath, tokHuman, legacyStart)
	threadAnswer(t, enabled)
	if withoutTitle.Body.String() != enabled.Body.String() || ex.calls() != 2 || ex.cmds[1] != legacyCommand || ex.stdin[1] != ex.stdin[0] {
		t.Fatalf("flag changed a legacy launch: off %s, on %s, exec %q", withoutTitle.Body, enabled.Body, ex.cmds)
	}
}

func TestStartThreadTitleWireCompatibility(t *testing.T) {
	const host = "codex-host"
	f := newFixture(t)
	f.srv.ThreadTitles = true
	f.h = f.srv.Handler()
	f.codexHostPod(host)
	ex := &threadExec{out: hostThreadOutput(t, host, apiv1.ThreadResponded, "")}
	f.srv.Exec = ex
	path := apiv1.SessionThreadsPath(host)
	// An installed client before OP1502 sends this exact shape.
	oldBody := `{"model":"gpt-6-astra","effort":"xhigh","name":"thread-1","repo":"dev-env","wait":"5m0s","handoff":"synthetic task"}`
	result := threadAnswer(t, f.do(http.MethodPost, path, tokHuman, oldBody))
	if result.Outcome != apiv1.ThreadResponded || ex.calls() != 1 || strings.Contains(ex.cmds[0], "--title") {
		t.Fatalf("old transport changed: %+v, commands %q", result, ex.cmds)
	}
	req := threadRequest()
	title := "  Café | 東京 "
	req.Title = &title
	result = threadAnswer(t, f.do(http.MethodPost, path, tokHuman, req))
	if result.Outcome != apiv1.ThreadResponded || ex.calls() != 2 || !strings.HasSuffix(ex.cmds[1], "--title Café | 東京") ||
		ex.stdin[1] != req.Handoff {
		t.Fatalf("title not forwarded exactly: %+v, commands %q", result, ex.cmds)
	}
	ex.code, ex.out, ex.stderr = exitCtlUsage, "", "agentd: usage: ctl thread-start --model M --effort E"
	result = threadAnswer(t, f.do(http.MethodPost, path, tokHuman, req))
	if result.Error == nil || result.Error.Code != "route_unsupported" || ex.calls() != 3 {
		t.Fatalf("old agentd refusal %+v, commands %q", result.Error, ex.cmds)
	}
	title = ""
	wantError(t, f.do(http.MethodPost, path, tokHuman, req), http.StatusUnprocessableEntity, apiv1.CodeInvalid)
	if ex.calls() != 3 {
		t.Fatal("invalid title reached the host")
	}
}

func TestThreadTitleAPIAuthorizationAndReceipt(t *testing.T) {
	const host, title = "codex-host", "Project task title"
	f := newFixture(t)
	f.srv.ThreadTitles = true
	f.h = f.srv.Handler()
	f.codexHostPod(host)
	path := apiv1.SessionThreadTitlePath(host, testNativeThreadID)
	receipt := apiv1.ThreadTitleResult{Host: host, ThreadID: testNativeThreadID, Title: title}
	raw, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	ex := &threadExec{out: string(raw)}
	f.srv.Exec = ex
	same := f.sessionPod("same-profile", "full", 0)
	other := f.sessionPod("other-profile", "dev", 0)
	// This GET feeds the strict reader in old agent-run show --json --once.
	// A native title operation should not add fields to that Session view.
	before := f.do(http.MethodGet, apiv1.SessionPath(host), tokHuman, nil)
	if before.Code != http.StatusOK {
		t.Fatalf("initial session view status %d", before.Code)
	}
	req := apiv1.ThreadTitleRequest{Title: " " + title + " "}
	post := func(tok string) *http.Response {
		return f.do(http.MethodPut, path, tok, req).Result()
	}
	resp := post(same)
	var got apiv1.ThreadTitleResult
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&got) != nil || got != receipt {
		t.Fatalf("receipt %+v, status %d", got, resp.StatusCode)
	}
	_ = resp.Body.Close()
	pod := sessionPodObject(t, f, host)
	expected := "dev-agents/" + host + "/agent: /usr/local/bin/agentd ctl thread-title --host " + host + " --thread " + testNativeThreadID +
		" --title " + title + " --expected-session-uid " + string(f.session(host).UID) + " --expected-pod-uid " + string(pod.UID)
	if ex.calls() != 1 || ex.cmds[0] != expected || ex.stdin[0] != "" {
		t.Fatalf("exec %q, stdin %q", ex.cmds, ex.stdin)
	}
	after := f.do(http.MethodGet, apiv1.SessionPath(host), tokHuman, nil)
	if after.Code != http.StatusOK || before.Body.String() != after.Body.String() || strings.Contains(after.Body.String(), title) {
		t.Fatalf("native title changed the legacy session view: %s", after.Body.String())
	}
	wantError(t, f.do(http.MethodPut, path, other, req), http.StatusForbidden, apiv1.CodeForbidden)
	wantError(t, f.do(http.MethodPut, apiv1.SessionThreadTitlePath(host, "short"), same, req), http.StatusUnprocessableEntity, apiv1.CodeInvalid)
	wantError(t, f.do(http.MethodPut, path, same, apiv1.ThreadTitleRequest{Title: "x\ny"}), http.StatusUnprocessableEntity, apiv1.CodeInvalid)
	if ex.calls() != 1 {
		t.Fatalf("refused requests reached exec: %q", ex.cmds)
	}
	f.sessionPod("middle", "dev", 1)
	f.editSession("middle", func(s *v1alpha1.AgentSession) { s.Spec.Parent = "other-profile" })
	f.editSession(host, func(s *v1alpha1.AgentSession) { s.Spec.Parent = "middle" })
	resp = post(other)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || ex.calls() != 2 {
		t.Fatalf("ancestor status %d, calls %d", resp.StatusCode, ex.calls())
	}
	ex.code, ex.out, ex.stderr = exitCtlUsage, "", "agentd: usage: ctl status | rescue"
	w := f.do(http.MethodPut, path, other, req)
	if got := decode[apiv1.ThreadTitleResult](t, w); got.Code != "route_unsupported" || got.Title != "" || ex.calls() != 3 {
		t.Fatalf("old agentd receipt %+v, calls %d", got, ex.calls())
	}
}

func TestThreadTitleAPICoordinatorGate(t *testing.T) {
	const host = "reserved"
	f := newFixture(t)
	f.srv.ThreadTitles = true
	f.h = f.srv.Handler()
	ex := coordinatorHostFixture(t, f, host)
	path := apiv1.SessionThreadTitlePath(host, testNativeThreadID)
	req := apiv1.ThreadTitleRequest{Coordinator: true, Title: "Reserved task"}
	ordinary := f.sessionPod("ordinary", "workbench", 0)
	wantError(t, f.do(http.MethodPut, path, ordinary, req), http.StatusForbidden, apiv1.CodeForbidden)
	req.Coordinator = false
	wantError(t, f.do(http.MethodPut, path, tokHuman, req), http.StatusForbidden, apiv1.CodeForbidden)
	if ex.calls() != 0 {
		t.Fatalf("blocked coordinator exec %q", ex.cmds)
	}
	workbench := hostCaller(t, f, "workbench")
	creationProfile(t, f, "workbench-parent", "workbench")
	req.Coordinator = true
	raw, err := json.Marshal(apiv1.ThreadTitleResult{Host: host, ThreadID: testNativeThreadID, Title: req.Title})
	if err != nil {
		t.Fatal(err)
	}
	ex.out = string(raw)
	w := f.do(http.MethodPut, path, workbench, req)
	if got := decode[apiv1.ThreadTitleResult](t, w); w.Code != http.StatusOK || got.Title != req.Title ||
		ex.calls() != 1 || !strings.HasSuffix(ex.cmds[0], "--coordinator") {
		t.Fatalf("authorized coordinator receipt %+v, status %d, commands %q", got, w.Code, ex.cmds)
	}
}
