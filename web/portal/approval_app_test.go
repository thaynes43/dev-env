package portal

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestApprovalAppOffKeepsLegacyPageBytes(t *testing.T) {
	// Record independently from main e0966404 using these fixed inputs.
	// The closed fixture includes the existing resume script and its CSP.
	now := time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)
	ask := apiv1.Ask{
		ID: "ask-0000000000000001", Type: apiv1.AskTypeInfo, Question: "Which fixture should run?",
		Context:   apiv1.AskContext{SessionName: "test-session", SessionUID: "test-uid"},
		CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), State: apiv1.AskStateOpen, AllowFreeText: true,
	}
	closed := ask
	closed.State = apiv1.AskStateWithdrawn
	const list = "/portal/projects/dev-env/environments/internal/asks"
	const limit = 1 << 20
	for _, fixture := range []struct {
		name, htmlHash, cspHash string
		ask                     *apiv1.Ask
	}{
		{"list", "01def04afab69e3c51e0718576f4524c0dc11142174406acd11d802cc5ef1930", "86a15ad6fef7ac3012125bee7df1703d85c3da162f346acd4047d9d21245096b", nil},
		{"open", "8fae34a21c208ef1f50c24d5cc74e210c4c846d48d357e44c93ba40629d5e5c6", "ddfe052e2b66cf092adc6c48ba50555320a4eb54b5b5c18112740046c5225c8b", &ask},
		{"closed", "2bb7e7bae1252e00a4793d279a8370ed9f5633bf222c8fd368fe119963045428", "efba5ce4f3f9b8bc43d91a424f2bf4fcdca7b1222f9050195e69cb11622f9e6d", &closed},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			var body []byte
			var csp string
			var err error
			if fixture.ask == nil {
				body, csp, err = RenderAsks(AsksPage{Now: now, Connected: true, Complete: true, Asks: []apiv1.Ask{ask}}, limit)
			} else {
				body, csp, err = RenderAskDecision(AskDecisionPage{Now: now, OpenHref: list, DetailHref: list + "/" + ask.ID, Ask: fixture.ask}, limit)
			}
			if err != nil || fmt.Sprintf("%x", sha256.Sum256(body)) != fixture.htmlHash ||
				fmt.Sprintf("%x", sha256.Sum256([]byte(csp))) != fixture.cspHash {
				t.Fatal("disabled app changed the legacy page or response CSP")
			}
		})
	}
}

func TestApprovalAppPolicyHashesRenderedBytes(t *testing.T) {
	now := time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)
	for key, scripts := range map[string]int{"": 1, "fixture-public-key": 2} {
		list, csp, err := RenderOpenRequests(OpenRequestsPage{
			Now: now, Href: "/asks/open", ApprovalPushKey: key, ApprovalPushAction: "/fixture-action",
		}, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(csp, "unsafe-inline") || !strings.Contains(string(list), `id="open-requests" href="/asks/open"`) {
			t.Fatal("the list has a loose policy or no link to refresh itself")
		}
		for resource, want := range map[string]int{"script": scripts, "style": 1} {
			_, directive, found := strings.Cut(csp, resource+"-src ")
			directive, _, _ = strings.Cut(directive, ";")
			parts := strings.Split(string(list), "<"+resource+">")[1:]
			if !found || len(parts) != want || len(strings.Fields(directive)) != want {
				t.Fatalf("%s: %d blocks, policy %q", resource, len(parts), directive)
			}
			for _, part := range parts {
				raw, _, closed := strings.Cut(part, "</"+resource+">")
				if !closed || !strings.Contains(directive, approvalScriptHash(raw)) {
					t.Fatalf("CSP does not allow the exact rendered %s", resource)
				}
			}
		}
	}
}

func TestApprovalAppResumeOnlyOnFinishedPage(t *testing.T) {
	now := time.Date(2026, 12, 30, 20, 0, 0, 0, time.UTC)
	ask := apiv1.Ask{
		ID: "ask-0000000000000001", Type: apiv1.AskTypeInfo, Question: "Which fixture should run?",
		Context:   apiv1.AskContext{SessionName: "test-session", SessionUID: "test-uid"},
		CreatedAt: now.Add(-time.Hour), ExpiresAt: now.Add(time.Hour), State: apiv1.AskStateOpen, AllowFreeText: true,
	}
	for _, tc := range []struct {
		name   string
		state  apiv1.AskState
		retry  bool
		script bool
	}{
		{"open", apiv1.AskStateOpen, false, false},
		{"retry", apiv1.AskStateOpen, true, false},
		{"finished", apiv1.AskStateWithdrawn, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ask.State = tc.state
			body, csp, err := RenderAskDecision(AskDecisionPage{
				Now: now, Ask: &ask, ApprovalApp: true, OpenHref: "/asks/open",
				DetailHref: "/asks/" + ask.ID, AnswerHref: "/asks/" + ask.ID + "/answer",
				Retry: tc.retry, CanAnswer: true, CSRF: "fixture", Digest: "fixture",
			}, 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			_, tail, script := strings.Cut(string(body), "<script>")
			if script != tc.script {
				t.Fatalf("resume script present = %t", script)
			}
			if script {
				raw, _, closed := strings.Cut(tail, "</script>")
				if !closed || !strings.Contains(csp, "script-src "+approvalScriptHash(raw)) ||
					!strings.Contains(raw, "pagehide") || !strings.Contains(raw, "setTimeout") ||
					!strings.Contains(raw, `addEventListener("navigate"`) {
					t.Fatal("app return timer or its exact policy hash was missing")
				}
			}
		})
	}
}
