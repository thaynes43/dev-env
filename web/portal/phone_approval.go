package portal

import (
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"html/template"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

//go:embed phone_approval.html phone_approval.css phone_approval.js phone_approval.webmanifest phone_approval_192.png phone_approval_512.png
var phoneApprovalFiles embed.FS

var phoneApprovalStyle = askDecisionStyle + "\n" + string(phoneFile("phone_approval.css"))

var phoneApprovalTemplate = func() *template.Template {
	body := strings.Replace(string(phoneFile("phone_approval.html")), "/*PORTAL_STYLE*/", phoneApprovalStyle, 1)
	t := template.Must(template.New("phone").Parse(body))
	for _, name := range []string{"decision-time", "ask-pod-exec-safety"} {
		template.Must(t.AddParseTree(name, askDecisionTemplate.Lookup(name).Tree.Copy()))
	}
	return t
}()

var phoneApprovalPolicy = func() string {
	digest := sha256.Sum256([]byte(phoneApprovalStyle))
	return "default-src 'none'; script-src 'self'; style-src 'sha256-" +
		base64.StdEncoding.EncodeToString(digest[:]) +
		"'; connect-src 'self'; img-src 'self'; manifest-src 'self'; object-src 'none';" +
		" form-action 'self'; base-uri 'none'; frame-ancestors 'none'; worker-src 'none'"
}()

const (
	PhoneScript    = "/phone/app.js"
	PhoneManifest  = "/phone/app.webmanifest"
	PhoneIcon      = "/phone/icon-192.png"
	PhoneLargeIcon = "/phone/icon-512.png"
)

// PhoneApprovalAsset exposes the private app's exact, embedded asset set.
func PhoneApprovalAsset(path string) ([]byte, string) {
	switch path {
	case PhoneScript:
		return phoneFile("phone_approval.js"), "text/javascript; charset=utf-8"
	case PhoneManifest:
		return phoneFile("phone_approval.webmanifest"), "application/manifest+json"
	case PhoneIcon:
		return phoneFile("phone_approval_192.png"), "image/png"
	case PhoneLargeIcon:
		return phoneFile("phone_approval_512.png"), "image/png"
	default:
		return nil, ""
	}
}

func phoneFile(name string) []byte {
	data, err := phoneApprovalFiles.ReadFile(name)
	if err != nil {
		panic(err)
	}
	return data
}

// PhoneApprovalPage is rendered only after the private handler chooses the
// screen. Ask and Items must come from an authorized read.
type PhoneApprovalPage struct {
	Screen, Title, Message, ReturnTo, OpenHref, NextHref   string
	PhoneHref, AuthentikHref, CSRF, Digest, RetryDecision  string
	Ask                                                    *apiv1.Ask
	Items                                                  []PhoneApprovalItem
	Phones                                                 []PhoneApprovalDevice
	Now                                                    time.Time
	RetrySeconds                                           int
	RetryWaitMillis                                        int64
	CanAnswer, Saved, CanRemove, PhoneLimit, SetupFinished bool
}

type PhoneApprovalItem struct {
	Title, Href string
}

type PhoneApprovalDevice struct {
	ID, Label       string
	Current         bool
	SetupAt, EndsAt time.Time
}

type phoneDeviceView struct {
	ID, Label, Date string
	Current         bool
	SetupAt, EndsAt askDecisionTime
}

func RenderPhoneApproval(page PhoneApprovalPage, limit int) ([]byte, string, error) {
	view := struct {
		PhoneApprovalPage
		State, Kind, Decision, GrantDuration, Receipt, ClosureText string
		AskExpiry, ScopeExpiry, AnsweredAt                         askDecisionTime
		Grant, PodExec, Approval, FocusResult                      bool
		Devices                                                    []phoneDeviceView
	}{PhoneApprovalPage: page}
	view.FocusResult = page.Screen == "problem" || page.Screen == "missing" || page.Screen == "sign-in" ||
		page.Screen == "login-retry" || page.PhoneLimit || page.RetryDecision != ""
	if ask := page.Ask; ask != nil {
		if apiv1.ValidateAsk(*ask) != nil {
			return nil, "", ErrUnavailable
		}
		view.Title = ask.Question
		view.State = string(ask.EffectiveState(page.Now))
		if ask.Closure != nil {
			view.ClosureText = askRequesterEndedText
		}
		view.Grant, view.Approval = ask.Grant != nil, ask.Scope != nil
		if view.Grant {
			view.Kind = "Access request"
			view.PodExec = ask.Grant.Type == apiv1.GrantTypePodExec
			view.GrantDuration = askGrantDuration(ask.Grant.TTL)
		}
		if view.Approval {
			view.Kind = "Approval"
			view.ScopeExpiry = phoneTime(ask.Scope.ExpiresAt, page.Now)
		}
		if !ask.ExpiresAt.IsZero() {
			view.AskExpiry = phoneTime(ask.ExpiresAt, page.Now)
		}
		if ask.Answer != nil {
			view.AnsweredAt = phoneTime(ask.Answer.AnsweredAt, page.Now)
			view.Decision = "Answered"
			if ask.Answer.Approved != nil {
				view.Decision = "Denied"
				if *ask.Answer.Approved {
					view.Decision = "Approved"
				}
			}
		}
		if view.State == "answered" {
			view.Receipt = view.Decision + ". Your answer is saved."
			if !page.Saved {
				view.Receipt = "Already answered. " + view.Decision + "."
			}
		}
		view.FocusResult = view.FocusResult || view.State != "open"
	}
	view.CanAnswer = view.CanAnswer && view.State == "open" && view.CSRF != "" && view.Digest != ""
	for _, phone := range page.Phones {
		view.Devices = append(view.Devices, phoneDeviceView{
			ID: phone.ID, Label: phone.Label, Date: PhoneApprovalSetupDate(phone.SetupAt),
			Current: phone.Current, SetupAt: phoneTime(phone.SetupAt, page.Now), EndsAt: phoneTime(phone.EndsAt, page.Now),
		})
	}
	body := &boundedPagesBuffer{limit: limit}
	if err := phoneApprovalTemplate.Execute(body, view); err != nil {
		return nil, "", ErrUnavailable
	}
	return body.Bytes(), phoneApprovalPolicy, nil
}

// PhoneApprovalSetupDate matches the Eastern dates on the phone cards.
func PhoneApprovalSetupDate(at time.Time) string {
	return at.In(askDecisionLocation).Format("2 Jan 2006")
}

func phoneTime(at, now time.Time) askDecisionTime {
	value := decisionTime(at, now)
	words := strings.Fields(value.Relative)
	for i := 1; i < len(words); i++ {
		switch words[i] {
		case "d":
			words[i] = "day"
		case "hr":
			words[i] = "hour"
		case "min":
			words[i] = "minute"
		default:
			continue
		}
		if words[i-1] != "1" {
			words[i] += "s"
		}
	}
	value.Relative = strings.Join(words, " ")
	return value
}
