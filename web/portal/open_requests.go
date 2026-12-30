package portal

import (
	_ "embed"
	"html/template"
	"slices"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

//go:embed open_requests.html
var openRequestsHTML string

//go:embed open_requests.css
var openRequestsStyle string

// The list uses the finished page's return script on itself: a phone can keep
// the app in memory for hours, and an old list must not hide a new request.
var openRequestsPolicy = approvalAppPolicy(policy(askDecisionStyle+openRequestsStyle)) + "; script-src " + approvalScriptHash(askDecisionStandaloneResumeScript)
var openRequestsPushPolicy = openRequestsPolicy + " " + approvalScriptHash(approvalPushScript) + "; connect-src 'self'"

var openRequestsTemplate = template.Must(template.New("open-requests").Parse(strings.NewReplacer(
	"/*PORTAL_STYLE*/", askDecisionStyle+openRequestsStyle,
	"/*APPROVAL_PUSH*/", approvalPushScript,
	"/*RESUME*/", askDecisionStandaloneResumeScript,
).Replace(openRequestsHTML)))

type OpenRequestsPage struct {
	Asks                                      []apiv1.Ask
	Now                                       time.Time
	Href, BoardHref, Notice                   string
	ApprovalPushKey, ApprovalPushAction, CSRF string
}

type openRequestRow struct {
	Question, Agent, Kind, Href, TimeLeft, Deadline string
}

func RenderOpenRequests(page OpenRequestsPage, limit int) ([]byte, string, error) {
	if limit <= 0 || page.Now.IsZero() {
		return nil, "", ErrUnavailable
	}
	csp := openRequestsPolicy
	if page.ApprovalPushKey != "" {
		csp = openRequestsPushPolicy
	}
	view := struct {
		OpenRequestsPage
		Policy string
		Rows   []openRequestRow
	}{OpenRequestsPage: page, Policy: strings.Replace(csp, "; frame-ancestors 'none'", "", 1)}

	asks := slices.Clone(page.Asks)
	slices.SortFunc(asks, func(a, b apiv1.Ask) int {
		if byTime := b.CreatedAt.Compare(a.CreatedAt); byTime != 0 {
			return byTime
		}
		return strings.Compare(a.ID, b.ID)
	})
	for _, ask := range asks {
		if apiv1.ValidateAsk(ask) != nil {
			return nil, "", ErrUnavailable
		}
		if ask.EffectiveState(page.Now) != apiv1.AskStateOpen {
			continue
		}
		row := openRequestRow{
			Question: ask.Question, Agent: ask.Context.SessionName,
			Href: page.BoardHref + "/" + ask.ID, Kind: "Question", TimeLeft: "No deadline",
		}
		switch ask.Type {
		case apiv1.AskTypeApproval:
			row.Kind = "Approval"
		case apiv1.AskTypeGrant:
			row.Kind = "Access request"
		}
		if !ask.ExpiresAt.IsZero() {
			when := decisionTime(ask.ExpiresAt, page.Now)
			row.Deadline = when.UTC
			row.TimeLeft = strings.TrimPrefix(when.Relative, "in ") + " left"
		}
		view.Rows = append(view.Rows, row)
	}
	body := &boundedPagesBuffer{limit: limit}
	if err := openRequestsTemplate.Execute(body, view); err != nil {
		return nil, "", ErrUnavailable
	}
	return body.Bytes(), csp, nil
}
