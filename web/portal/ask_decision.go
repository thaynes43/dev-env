package portal

import (
	_ "embed"
	"fmt"
	"html/template"
	"strings"
	"time"
	_ "time/tzdata"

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
	FailureTitle, RecoveryHref, RecoveryLabel        string
	CanAnswer, Confirm, Retry, ReadOnly              bool
	Unknown, Saved, NoMore, Preview                  bool
}

func RenderAskDecision(page AskDecisionPage, limit int) ([]byte, string, error) {
	if limit <= 0 || page.Now.IsZero() {
		return nil, "", ErrUnavailable
	}
	view := struct {
		AskDecisionPage
		Policy, State, Title, Kind, Decision, RecordedOption string
		GrantDuration, ConfirmLabel, RetryLabel              string
		ScopeExpiry, AskExpiry, AnsweredAt                   askDecisionTime
		Grant, PodExec, Approval, AgentHeadline              bool
	}{AskDecisionPage: page, Policy: strings.TrimSuffix(askDecisionPolicy, "; frame-ancestors 'none'")}
	if page.Ask == nil {
		view.Title = "This request can’t be read right now"
		if page.Unknown {
			view.Title = "Request not found"
		}
		if page.FailureTitle != "" {
			view.Title = page.FailureTitle
		}
	} else {
		ask := *page.Ask
		if apiv1.ValidateAsk(ask) != nil {
			return nil, "", ErrUnavailable
		}
		view.State = string(ask.EffectiveState(page.Now))
		view.Title = ask.Question
		view.Grant, view.Approval = ask.Grant != nil, ask.Scope != nil
		view.AgentHeadline = view.Grant || view.Approval
		view.Kind = "Question"
		view.ConfirmLabel = "Confirm approval"
		if view.Grant {
			view.Kind = "Access request"
			view.PodExec = ask.Grant.Type == apiv1.GrantTypePodExec
			view.GrantDuration = askGrantDuration(ask.Grant.TTL)
			view.ConfirmLabel = "Approve for " + view.GrantDuration
			if view.PodExec {
				view.ConfirmLabel = "Allow new shells for " + view.GrantDuration
			}
		}
		if view.Approval {
			view.Kind = "Approval"
			view.ScopeExpiry = decisionTime(ask.Scope.ExpiresAt, page.Now)
		}
		if !ask.ExpiresAt.IsZero() {
			view.AskExpiry = decisionTime(ask.ExpiresAt, page.Now)
		}
		if answer := ask.Answer; answer != nil {
			view.Decision, view.AnsweredAt = "Answered", decisionTime(answer.AnsweredAt, page.Now)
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
		view.AgentHeadline = false
	}
	if view.Retry {
		switch page.RetryDecision {
		case "approve":
			view.RetryLabel = "Send Approve again"
		case "deny":
			view.RetryLabel = "Send Deny again"
		default:
			view.RetryLabel = "Send same answer"
		}
	}
	body := &boundedPagesBuffer{limit: limit}
	if err := askDecisionTemplate.Execute(body, view); err != nil {
		return nil, "", ErrUnavailable
	}
	return body.Bytes(), askDecisionPolicy, nil
}

const askDecisionZone = "America/New_York"

var askDecisionLocation = func() *time.Location {
	loc, err := time.LoadLocation(askDecisionZone)
	if err != nil {
		panic(err)
	}
	return loc
}()

type askDecisionTime struct {
	UTC, Local, Relative string
}

func decisionTime(at, now time.Time) askDecisionTime {
	delta := at.Sub(now)
	elapsed := delta.Abs()
	var amount string
	switch {
	case elapsed >= 24*time.Hour:
		amount = fmt.Sprintf("%d d", elapsed/(24*time.Hour))
	case elapsed >= time.Hour:
		amount = fmt.Sprintf("%d hr", elapsed/time.Hour)
		if minutes := elapsed % time.Hour / time.Minute; minutes != 0 {
			amount += fmt.Sprintf(" %d min", minutes)
		}
	case elapsed >= time.Minute:
		amount = fmt.Sprintf("%d min", elapsed/time.Minute)
	default:
		amount = "less than 1 min"
	}
	relative := amount + " ago"
	if delta > 0 {
		relative = "in " + amount
	} else if delta == 0 {
		relative = "now"
	}
	return askDecisionTime{at.UTC().Format(time.RFC3339Nano), at.In(askDecisionLocation).Format("2 Jan 2006, 3:04 pm MST"), relative}
}
