package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

// The standalone pages share the production renderer. Preview controls are
// disabled and the files contain no forms, cookies, or form credentials.
func writeAskDecisions(dir string, now time.Time) error {
	records := asksPreviewRecords(now)
	approved, info, approval, expired, withdrawn, denied, answered := records[0], records[1], records[2], records[3], records[4], records[5], records[6]
	grant := apiv1.Ask{
		ID: "ask-0000000000000010", Type: apiv1.AskTypeGrant, Question: "Allow a shell to inspect the preview worker?",
		Context: approval.Context, CreatedAt: approval.CreatedAt, State: apiv1.AskStateOpen,
		Grant: &apiv1.AskGrant{UID: "synthetic-shell-grant", ScopeDigest: strings.Repeat("a", 43),
			Type: apiv1.GrantTypePodExec, Target: "synthetic/preview-worker-6db87886f5-t28v2",
			Detail: "Shell in worker (synthetic). Privileged: no, host PID: no, powerful ServiceAccount: no", TTL: "20m0s"},
	}
	optionsOnly := info
	optionsOnly.AllowFreeText = false
	textOnly := info
	textOnly.Options, textOnly.Recommended = nil, ""
	fixtures := []struct {
		name string
		page portal.AskDecisionPage
	}{
		{"approval", portal.AskDecisionPage{Ask: &approval, CanAnswer: true}},
		{"confirm", portal.AskDecisionPage{Ask: &approval, CanAnswer: true, Confirm: true}},
		{"grant", portal.AskDecisionPage{Ask: &grant, CanAnswer: true}},
		{"confirm-grant", portal.AskDecisionPage{Ask: &grant, CanAnswer: true, Confirm: true}},
		{"question", portal.AskDecisionPage{Ask: &info, CanAnswer: true}},
		{"question-options", portal.AskDecisionPage{Ask: &optionsOnly, CanAnswer: true}},
		{"question-text", portal.AskDecisionPage{Ask: &textOnly, CanAnswer: true}},
		{"receipt", portal.AskDecisionPage{Ask: &approved, Saved: true, NextHref: "ask-decision-question.html"}},
		{"receipt-denied", portal.AskDecisionPage{Ask: &denied, Saved: true, NoMore: true}},
		{"answered", portal.AskDecisionPage{Ask: &answered}},
		{"withdrawn", portal.AskDecisionPage{Ask: &withdrawn}},
		{"expired", portal.AskDecisionPage{Ask: &expired}},
		{"unknown", portal.AskDecisionPage{Unknown: true}},
		{"unavailable", portal.AskDecisionPage{}},
		{"read-only", portal.AskDecisionPage{Ask: &approval}},
		{"changed", portal.AskDecisionPage{Ask: &approval, CanAnswer: true, Notice: "This request changed. Look at it again."}},
		{"invalid", portal.AskDecisionPage{Ask: &info, CanAnswer: true, Notice: "Write an answer or choose an option."}},
		{"unclear", portal.AskDecisionPage{Ask: &grant, CanAnswer: true, Retry: true, RetryDecision: "approve", Notice: "We couldn’t confirm that your answer was saved."}},
	}
	for _, f := range fixtures {
		f.page.Preview, f.page.Now, f.page.OpenHref = true, now, "asks.html"
		f.page.DetailHref = "ask-decision-approval.html"
		if f.name == "confirm-grant" {
			f.page.DetailHref = "ask-decision-grant.html"
		}
		body, _, err := portal.RenderAskDecision(f.page, 896<<10)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "ask-decision-"+f.name+".html"), body, 0600); err != nil {
			return err
		}
	}
	return nil
}
