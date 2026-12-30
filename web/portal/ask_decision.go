package portal

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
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

//go:embed ask_decision.js
var askDecisionResumeScript string

var askDecisionPolicy = strings.Replace(policy(askDecisionStyle), "form-action 'none'", "form-action 'self'", 1)

var askDecisionFinishedPolicy = func() string {
	digest := sha256.Sum256([]byte(askDecisionResumeScript))
	return strings.Replace(askDecisionPolicy, "; base-uri", "; script-src 'sha256-"+base64.StdEncoding.EncodeToString(digest[:])+"'; base-uri", 1)
}()

//go:embed ask_decision_app.js
var askDecisionStandaloneResumeScript string

var askDecisionAppResumeScript = `if (matchMedia("(display-mode: standalone)").matches || navigator.standalone === true) {
` + askDecisionStandaloneResumeScript + `} else {
` + askDecisionResumeScript + "}"
var askDecisionAppFinishedPolicy = strings.Replace(askDecisionFinishedPolicy,
	approvalScriptHash(askDecisionResumeScript), approvalScriptHash(askDecisionAppResumeScript), 1)

var askDecisionTemplate = func() *template.Template {
	source := strings.NewReplacer("/*PORTAL_STYLE*/", askDecisionStyle, "/*PORTAL_RESUME*/", askDecisionResumeScript, "/*APP_RESUME*/", askDecisionAppResumeScript).Replace(askDecisionHTML)
	t := template.Must(template.New("ask-decision").Parse(source))
	template.Must(t.AddParseTree("ask-pod-exec-safety", asksTemplate.Lookup("ask-pod-exec-safety").Tree.Copy()))
	return t
}()

// AskDecisionPage contains one authorized Ask and any current form state.
type AskDecisionPage struct {
	ApprovalApp                                       bool
	Ask                                               *apiv1.Ask
	Now                                               time.Time
	OpenHref, DetailHref, AnswerHref, NextHref        string
	CSRF, Digest, Notice                              string
	AnswerOption, AnswerText, RetryDecision, RetryOf  string
	FailureTitle, RecoveryHref, RecoveryLabel         string
	CanAnswer, Retry, ReadOnly                        bool
	Unknown, Saved, AnsweredByViewer, NoMore, Preview bool
}

const askRequesterEndedText = "The agent has finished. This request no longer needs an answer."

func RenderAskDecision(page AskDecisionPage, limit int) ([]byte, string, error) {
	if limit <= 0 || page.Now.IsZero() {
		return nil, "", ErrUnavailable
	}
	view := struct {
		AskDecisionPage
		Policy, State, Title, Kind, ApproveLabel, RetryLabel  string
		GrantDuration, RecordedOption, RequestID, ClosureText string
		ScopeExpiry, AskExpiry, FinishedAt                    askDecisionTime
		Grant, PodExec, Approval, Finished, Resume            bool
	}{AskDecisionPage: page}
	csp := askDecisionPolicy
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
		state := ask.EffectiveState(page.Now)
		view.State = string(state)
		view.Title = ask.Question
		view.Grant, view.Approval = ask.Grant != nil, ask.Scope != nil
		view.Kind = "Question"
		view.ApproveLabel = "Approve"
		if view.Grant {
			view.Kind = "Access request"
			view.PodExec = ask.Grant.Type == apiv1.GrantTypePodExec
			view.GrantDuration = askGrantDuration(ask.Grant.TTL)
			view.ApproveLabel = "Approve for " + view.GrantDuration
			if view.PodExec {
				view.ApproveLabel = "Allow new shells for " + view.GrantDuration
			}
		}
		if view.Approval {
			view.Kind = "Approval"
			view.ScopeExpiry = decisionTime(ask.Scope.ExpiresAt, page.Now)
		}
		if !ask.ExpiresAt.IsZero() {
			view.AskExpiry = decisionTime(ask.ExpiresAt, page.Now)
		}
		switch state {
		case apiv1.AskStateAnswered:
			answer := ask.Answer
			view.Finished, view.FinishedAt = true, decisionTime(answer.AnsweredAt, page.Now)
			view.Title = askDecisionReceiptTitle(answer, page.Saved && page.AnsweredByViewer)
			for _, option := range ask.Options {
				if option.ID == answer.OptionID {
					view.RecordedOption = option.Label
				}
			}
		case apiv1.AskStateWithdrawn:
			view.Finished, view.Title = true, "Request withdrawn"
			if ask.Closure != nil {
				view.Title, view.ClosureText = "Request closed", askRequesterEndedText
				view.FinishedAt = decisionTime(ask.Closure.At, page.Now)
			}
		case apiv1.AskStateExpired:
			view.Finished, view.Title, view.FinishedAt = true, "Request expired", view.AskExpiry
		}
	}
	view.Resume = view.Finished && page.OpenHref != "" && !page.ReadOnly && page.Notice == "" && page.RecoveryHref == ""
	if view.Resume {
		csp = askDecisionFinishedPolicy
	}
	if page.ApprovalApp {
		if view.Resume {
			csp = askDecisionAppFinishedPolicy
		}
		csp = approvalAppPolicy(csp)
	}
	view.Policy = strings.Replace(csp, "; frame-ancestors 'none'", "", 1)
	view.CanAnswer = page.CanAnswer && view.State == "open" && !page.ReadOnly &&
		(page.Preview || (page.CSRF != "" && page.Digest != ""))
	if view.CanAnswer && !view.Preview {
		id, err := newAskRequestID()
		if err != nil {
			return nil, "", ErrUnavailable
		}
		view.RequestID = id
	}
	view.Retry = view.CanAnswer && page.Retry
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
	return body.Bytes(), csp, nil
}

func askDecisionReceiptTitle(answer *apiv1.AskAnswer, justAnswered bool) string {
	switch {
	case answer.Approved == nil:
		if justAnswered {
			return "You answered this request"
		}
		return "Already answered"
	case *answer.Approved:
		if justAnswered {
			return "You approved this request"
		}
		return "Already approved"
	default:
		if justAnswered {
			return "You denied this request"
		}
		return "Already denied"
	}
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
