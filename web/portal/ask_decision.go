package portal

import (
	_ "embed"
	"html/template"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

//go:embed ask_decision.html
var askDecisionHTML string

//go:embed ask_decision.css
var askDecisionStyle string

var askDecisionPolicy = strings.Replace(policy(askDecisionStyle), "form-action 'none'", "form-action 'self'", 1)

var askDecisionTemplate = func() *template.Template {
	t := template.Must(template.New("ask-decision").Parse(strings.Replace(askDecisionHTML, "/*PORTAL_STYLE*/", askDecisionStyle, 1)))
	template.Must(t.AddParseTree("ask-pod-exec-safety", asksTemplate.Lookup("ask-pod-exec-safety").Tree.Copy()))
	return t
}()

// AskDecisionPage contains one authorized Ask and any current form state.
type AskDecisionPage struct {
	Ask                                              *apiv1.Ask
	Now                                              time.Time
	OpenHref, DetailHref, AnswerHref, NextHref       string
	CSRF, Digest, RequestID, Notice                  string
	AnswerOption, AnswerText, RetryDecision, RetryOf string
	CanAnswer, Confirm, Retry, ReadOnly              bool
	Unknown, Saved, NoMore, Preview                  bool
}

func RenderAskDecision(page AskDecisionPage, limit int) ([]byte, string, error) {
	if limit <= 0 || page.Now.IsZero() {
		return nil, "", ErrUnavailable
	}
	view := struct {
		AskDecisionPage
		Policy, State, Title, Decision, RecordedOption    string
		GrantDuration, ScopeExpiry, AskExpiry, AnsweredAt string
		Grant, PodExec, Approval                          bool
	}{AskDecisionPage: page, Policy: strings.TrimSuffix(askDecisionPolicy, "; frame-ancestors 'none'")}
	if page.Ask == nil {
		view.Title = "This request can’t be read right now"
		if page.Unknown {
			view.Title = "Request not found"
		}
	} else {
		ask := *page.Ask
		if apiv1.ValidateAsk(ask) != nil {
			return nil, "", ErrUnavailable
		}
		view.State = string(ask.EffectiveState(page.Now))
		view.Title = ask.Question
		view.Grant, view.Approval = ask.Grant != nil, ask.Scope != nil
		if view.Grant {
			view.PodExec = ask.Grant.Type == apiv1.GrantTypePodExec
			view.GrantDuration = askGrantDuration(ask.Grant.TTL)
		}
		if view.Approval {
			view.ScopeExpiry = decisionTime(ask.Scope.ExpiresAt)
		}
		if !ask.ExpiresAt.IsZero() {
			view.AskExpiry = decisionTime(ask.ExpiresAt)
		}
		if answer := ask.Answer; answer != nil {
			view.Decision, view.AnsweredAt = "Answered", decisionTime(answer.AnsweredAt)
			if answer.Approved != nil {
				view.Decision = "Denied"
				if *answer.Approved {
					view.Decision = "Approved"
				}
			}
			for _, option := range ask.Options {
				if option.ID == answer.OptionID {
					view.RecordedOption = option.Label
				}
			}
		}
	}
	view.CanAnswer = page.CanAnswer && view.State == "open" && !page.ReadOnly &&
		(page.Preview || (page.CSRF != "" && page.Digest != ""))
	if view.CanAnswer && !view.Preview && view.RequestID == "" {
		id, err := newAskRequestID()
		if err != nil {
			return nil, "", ErrUnavailable
		}
		view.RequestID = id
	}
	view.Confirm = view.CanAnswer && page.Confirm
	view.Retry = view.CanAnswer && page.Retry
	if view.Confirm {
		view.Title = "Confirm approval"
	}
	body := &boundedPagesBuffer{limit: limit}
	if err := askDecisionTemplate.Execute(body, view); err != nil {
		return nil, "", ErrUnavailable
	}
	return body.Bytes(), askDecisionPolicy, nil
}

func decisionTime(at time.Time) string {
	return at.UTC().Format("2 Jan 2006, 15:04:05 UTC")
}
