package frontdoor

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestDuetAdmitsEveryMeatballTool(t *testing.T) {
	operator := httptest.NewTLSServer(http.HandlerFunc(parityOperator))
	t.Cleanup(operator.Close)
	p := newDuetProofOn(t, t.TempDir(), operator, "fixture-duet-operator")
	// The two tool instances see equivalent caller-scoped fixture data.
	// The joint test separately exercises the real operator and tracker helper.
	writeFile(t, p.cfg.Opwork, parityTracker)
	duetAuthority := filepath.Join(p.dir, "duet-authority")
	writeFile(t, duetAuthority, "Fixture Duet authority.\n")
	p.h.authorityFile = duetAuthority

	bearer := "fixture-meatball-bearer"
	bearerFile := filepath.Join(p.dir, "meatball-bearer")
	operatorFile := filepath.Join(p.dir, "meatball-operator")
	authorityFile := filepath.Join(p.dir, "meatball-authority")
	writeFile(t, bearerFile, bearer)
	writeFile(t, operatorFile, "fixture-meatball-operator")
	writeFile(t, authorityFile, "Fixture Meatball authority.\n")
	h, op, err := newHandler(Config{
		Caller: meatball, BearerFile: bearerFile, OperatorTokenFile: operatorFile,
		AuthorityFile: authorityFile, APIURL: p.cfg.APIURL, CAFile: p.cfg.CAFile,
		Opwork: p.cfg.Opwork, TrackerFile: p.cfg.TrackerFile,
	}, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(op.Close)

	token := p.login().AccessToken
	cases := []struct {
		tool                   string
		args                   any
		meatballText, duetText string
	}{
		{"backlog_find", map[string]any{"text": "fixture", "epic": 40}, "search fixture", "search fixture"},
		{"backlog_show", map[string]int{"id": 41}, "show fixture", "show fixture"},
		{"backlog_create", map[string]any{"epic": 40, "title": "fixture", "scope": "scope", "acceptance": "checked"}, "create fixture", "create fixture"},
		{"backlog_groom", map[string]any{"id": 41, "fields": map[string]string{"description": "fixture"}}, "groom fixture", `owner: "other-owner"`},
		{"backlog_order", map[string]any{"id": 41, "priority": "High"}, "order fixture", `owner: "other-owner"`},
		{"backlog_close", map[string]any{"id": 41, "evidence": "fixture checks passed"}, "complete fixture", "complete fixture"},
		{"coordinator_start", map[string]any{"item": 42, "project": "fixture", "model": "gpt-6-astra", "hours": 4, "workers": 4}, "fixture-start", "fixture-start"},
		{"session_status", map[string]int{"item": 5}, "fixture-session", "fixture-session"},
		{"session_stop", map[string]string{"name": "fixture-session"}, "fixture-session", "stopping"},
		{"waiting_on_tom", nil, "search fixture", "search fixture"},
		{"standing_authority", nil, "Fixture Meatball authority.", "Fixture Duet authority."},
		{"parent_waiting", map[string]int{"limit": 100}, proofNoteName(90), proofNoteName(90)},
		{"parent_read", map[string]string{"name": proofNoteName(90)}, "fixture note", "fixture note"},
		{"parent_answer", map[string]string{"name": proofNoteName(90), "key": "answer", "text": "checked"}, "checked", "checked"},
		{"parent_send", map[string]string{"session": "fixture-session", "key": "send", "text": "please report"}, proofNoteName(92), proofNoteName(92)},
	}
	covered := make(map[string]bool)
	for _, tc := range cases {
		covered[tc.tool] = true
		t.Run(tc.tool, func(t *testing.T) {
			body := mustJSON(t, map[string]any{
				"jsonrpc": "2.0", "id": 1, "method": "tools/call",
				"params": map[string]any{"name": tc.tool, "arguments": tc.args},
			})
			req := httptest.NewRequest(http.MethodPost, mcpPath, strings.NewReader(string(body)))
			req.Header.Set("Authorization", "Bearer "+bearer)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			var got struct {
				Result struct {
					IsError *bool
					Content []struct{ Text string }
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK ||
				got.Result.IsError == nil || *got.Result.IsError || len(got.Result.Content) != 1 ||
				!strings.Contains(got.Result.Content[0].Text, tc.meatballText) {
				t.Fatalf("Meatball did not admit the shared arguments: %s", rec.Body.String())
			}
			p.t = t
			p.wantTool(token, tc.tool, tc.args, false, tc.duetText)
		})
	}
	for _, tool := range frontDoorTools {
		name := tool["name"].(string)
		if !covered[name] {
			t.Errorf("missing comparison for %s", name)
		}
	}
}

const parityTracker = `#!/bin/sh
set -eu
shift
case "$1:${3-}" in
  show:--edit-state)
    owner=other-owner
    if [ "$2" = 42 ]; then owner=''; fi
    printf '{"id":%s,"lockVersion":9,"owner":"%s","status":"Ready","priority":"Normal","hold":false,"closed":false,"context":{"subject":"fixture"}}\n' "$2" "$owner"
    ;;
  show:--comments-json) echo '{"lines":["show fixture"],"comments":[]}' ;;
  claim:*) echo '{"id":42,"lockVersion":10,"owner":"claude-duet","status":"In progress"}' ;;
  *) printf '%s fixture\n' "$1" ;;
esac
`

func parityOperator(w http.ResponseWriter, r *http.Request) {
	caller := proofCaller()
	switch r.Header.Get("Authorization") {
	case "Bearer fixture-duet-operator":
	case "Bearer fixture-meatball-operator":
		caller.ServiceAccount = apiv1.MeatballServiceAccount
	default:
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	session := proofSession("fixture-session", caller.ServiceAccount, 5)
	note := apiv1.InboxMetadata{
		Name: proofNoteName(90), UID: "fixture-incoming", Kind: "question", Project: "fixture",
		Sender: proofSessionParty(session.Name), CallerRecipient: caller,
	}
	switch r.Method + " " + r.URL.Path {
	case "GET " + apiv1.SessionsPath:
		writeJSON(w, http.StatusOK, apiv1.SessionList{Sessions: []apiv1.Session{session}})
	case "POST " + apiv1.SessionsPath:
		var req apiv1.CreateSessionRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		session = proofSession("fixture-start", caller.ServiceAccount, 42)
		session.IdempotencyKey = req.IdempotencyKey
		writeJSON(w, http.StatusCreated, session)
	case "GET " + apiv1.SessionPath(session.Name), "DELETE " + apiv1.SessionPath(session.Name):
		writeJSON(w, http.StatusOK, session)
	case "POST " + apiv1.SessionSuspendPath(session.Name):
		writeJSON(w, http.StatusAccepted, session)
	case "GET " + apiv1.ParentNotesPath:
		writeJSON(w, http.StatusOK, apiv1.InboxList{Items: []apiv1.InboxMetadata{note}})
	case "GET " + apiv1.ParentNotesPath + "/" + note.Name:
		writeJSON(w, http.StatusOK, apiv1.InboxMessage{InboxMetadata: note, Text: "fixture note"})
	case "POST " + apiv1.ParentNotesPath + "/" + note.Name + "/answer":
		writeJSON(w, http.StatusCreated, apiv1.InboxResult{Message: apiv1.InboxMetadata{
			Name: proofNoteName(91), UID: "fixture-answer", Kind: "reply", CallerSender: caller, Recipient: note.Sender,
			InReplyTo: &apiv1.InboxMessageRef{Name: note.Name, UID: note.UID},
		}})
	case "POST " + apiv1.ParentNotesPath:
		writeJSON(w, http.StatusCreated, apiv1.InboxResult{Message: apiv1.InboxMetadata{
			Name: proofNoteName(92), UID: "fixture-sent", CallerSender: caller,
			Recipient: apiv1.TaskClaimOwner{Name: session.Name, UID: session.UID},
		}})
	default:
		writeJSON(w, http.StatusForbidden, apiv1.ErrorResponse{Error: apiv1.Error{Code: apiv1.CodeForbidden, Message: "fixture route unavailable"}})
	}
}
