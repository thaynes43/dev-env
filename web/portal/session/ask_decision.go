package session

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

const reopenAskLabel = "Open the request again"

var errAskReplayMismatch = errors.New("reserved ask answer did not match the current record")

// Only the exact, unencoded detail path is allowed by the sign-in return.
func askDecisionID(u *url.URL, answer bool) string {
	if u.RawPath != "" || u.RawQuery != "" || u.ForceQuery {
		return ""
	}
	id, ok := strings.CutPrefix(u.Path, AsksPath+"/")
	if !ok {
		return ""
	}
	if answer {
		id, ok = strings.CutSuffix(id, apiv1.AskAnswerSuffix)
		if !ok {
			return ""
		}
	}
	if !apiv1.ValidAskID(id) {
		return ""
	}
	return id
}

// The operator retains immutable Ask specs. Bind the form to the displayed
// spec, independent of lifecycle, so identical retries can find a saved answer.
func askViewDigest(ask apiv1.Ask) (string, error) {
	data, err := json.Marshal(struct {
		ID            string
		Type          apiv1.AskType
		Question      string
		Options       []apiv1.AskOption
		Recommended   string
		AllowFreeText bool
		Context       apiv1.AskContext
		ExpiresAt     time.Time
		Scope         *apiv1.AskScope
		Grant         *apiv1.AskGrant
	}{
		ask.ID, ask.Type, ask.Question, ask.Options, ask.Recommended, ask.AllowFreeText,
		ask.Context, ask.ExpiresAt, ask.Scope, ask.Grant,
	})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return base64.RawURLEncoding.EncodeToString(digest[:]), nil
}

func serveAskDecision(w http.ResponseWriter, r *http.Request, c AssemblyConfig, key Handle, record Record, username, id string) {
	href := AsksPath + "/" + id
	page := portal.AskDecisionPage{OpenHref: AsksPath, DetailHref: href, AnswerHref: href + apiv1.AskAnswerSuffix}
	post := r.Method == http.MethodPost
	if post {
		if err := parseAskForm(w, r, c.Session, record, true); err != nil || r.PostForm.Get("askID") != id {
			askDecisionFormFailure(w, r, href, http.StatusForbidden, "This form could not be accepted.", true)
			return
		}
	}

	ask, err := c.Asks.readAsk(r.Context(), id)
	if err != nil {
		status := http.StatusServiceUnavailable
		if sessionFailure(err).HTTPStatus == http.StatusNotFound {
			page.Unknown, status = true, http.StatusNotFound
		}
		if post {
			page.Notice = "Nothing was sent."
		}
		renderAskDecision(w, r, c, key, record, page, status)
		return
	}
	page.Ask = &ask

	if !post {
		if askAnsweredByViewer(&ask, record) {
			page.NextHref, page.NoMore = nextOpenAsk(r, c, id)
		}
		renderAskDecision(w, r, c, key, record, page, http.StatusOK)
		return
	}

	digest, err := askViewDigest(ask)
	if err != nil {
		askDecisionFormFailure(w, r, href, http.StatusServiceUnavailable, "This request could not be checked.", true)
		return
	}
	if subtle.ConstantTimeCompare([]byte(digest), []byte(r.PostForm.Get("digest"))) != 1 {
		page.Notice = "This request changed. Look at it again."
		renderAskDecision(w, r, c, key, record, page, http.StatusConflict)
		return
	}
	r.PostForm.Del("digest")
	binding := askAnswerBinding{viewDigest: digest, retryOf: r.PostForm.Get("retryOf")}
	r.PostForm.Del("retryOf")
	page.AnswerText, page.AnswerOption = apiv1.NormalizeAskText(r.PostForm.Get("text")), r.PostForm.Get("optionId")

	switch r.PostForm.Get("decision") {
	case "review":
		// Forms from before one-tap approval can still ask to reopen the page.
		if ask.Type == apiv1.AskTypeInfo || len(r.PostForm) != 6 || page.AnswerOption != "" || binding.retryOf != "" {
			askDecisionFormFailure(w, r, href, http.StatusForbidden, "This form could not be accepted.", true)
			return
		}
		renderAskDecision(w, r, c, key, record, page, http.StatusOK)
		return
	case "approve", "deny":
		// These buttons submit an explicit decision. The common handler
		// still requires the board's checkbox on board submissions.
		if !r.PostForm.Has("confirm") {
			r.PostForm.Set("confirm", "yes")
		}
	}

	result, err := postAskAnswer(r, c, key, record, username, ask, binding)
	if err == nil {
		page.Ask, page.Saved = result.ask, result.dispatched
		page.NextHref, page.NoMore = nextOpenAsk(r, c, id)
		renderAskDecision(w, r, c, key, record, page, http.StatusOK)
		return
	}
	if errors.Is(err, errAskReplayMismatch) {
		page.Ask, page.ReadOnly = result.ask, true
		renderAskDecision(w, r, c, key, record, page, http.StatusConflict)
		return
	}
	if errors.Is(err, errAskReservation) || errors.Is(err, errAskAuthorization) {
		askDecisionAuthFailure(w, r, c, href, err, "")
		return
	}
	if result.dispatched && errors.Is(err, portal.ErrDenied) {
		writeAskDecisionFailure(w, r, http.StatusForbidden, "Your answer was not accepted.", "", href, reopenAskLabel)
		return
	}
	status, notice := askAnswerNotice(err)
	switch {
	case errors.Is(err, portal.ErrDenied):
		askDecisionFormFailure(w, r, href, http.StatusForbidden, "This form could not be accepted.", binding.retryOf == "")
		return
	case status == 0:
		askDecisionFormFailure(w, r, href, http.StatusServiceUnavailable, "This answer could not be processed.", binding.retryOf == "")
		return
	case status == http.StatusBadRequest:
		askDecisionFormFailure(w, r, href, status, notice, !result.dispatched && binding.retryOf == "")
		return
	}
	page.Notice = notice
	switch {
	case errors.Is(err, errAskUnconfirmed), errors.Is(err, errAskNotRecorded):
		page.Notice = "We couldn’t confirm that your answer was saved."
		page.Retry, page.RetryOf = true, r.PostForm.Get("requestID")
		page.RetryDecision = r.PostForm.Get("decision")
	case errors.Is(err, apiv1.ErrAskNotOpen), errors.Is(err, apiv1.ErrAskExpired):
		// Another answer or lifecycle update may have won after the form's
		// read. Show the current record with no stale decision controls.
		page.ReadOnly = true
		if result.dispatched {
			fresh, err := c.Asks.readAsk(r.Context(), id)
			if err == nil && fresh.EffectiveState(c.Now()) != apiv1.AskStateOpen {
				page.Ask, page.Notice = &fresh, ""
			} else {
				page.Ask, page.FailureTitle, page.Notice = nil, notice, ""
			}
		} else if page.Ask.Answer != nil || page.Ask.Closure != nil {
			page.Notice = ""
		}
	}
	renderAskDecision(w, r, c, key, record, page, status)
}

// Reusing a reservation only reads the Ask. An identical recorded answer
// resolves it as a receipt. An open Ask can still receive the first send.
func readReservedAskAnswer(r *http.Request, c AssemblyConfig, id, digest string, request apiv1.AskAnswerRequest) (askAnswerResult, error) {
	ask, err := c.Asks.readAsk(r.Context(), id)
	if err != nil {
		return askAnswerResult{}, errAskNotRecorded
	}
	freshDigest, err := askViewDigest(ask)
	if err == nil && freshDigest == digest {
		if ask.State == apiv1.AskStateAnswered && sameAskAnswer(ask.Answer, request) {
			return askAnswerResult{ask: &ask}, nil
		}
		if ask.EffectiveState(c.Now()) == apiv1.AskStateOpen {
			return askAnswerResult{}, errAskNotRecorded
		}
	}
	return askAnswerResult{ask: &ask}, errAskReplayMismatch
}

func askDecisionAuthFailure(w http.ResponseWriter, r *http.Request, c AssemblyConfig, href string, err error, notice string) {
	status, title := http.StatusServiceUnavailable, "Your access could not be verified."
	var link, label string
	if errors.Is(err, portal.ErrDenied) {
		status, title = http.StatusForbidden, "You’re no longer allowed to answer this request."
		if errors.Is(err, errAskReservation) {
			title = "Your first answer may have been saved."
			link, label = href, reopenAskLabel
		}
		if _, sessionErr := c.Session.Authenticate(r); errors.Is(sessionErr, portal.ErrDenied) {
			if errors.Is(err, errAskReservation) {
				notice = title
			}
			title = "Your sign-in ended."
			link = "/auth/login?" + url.Values{loginReturnParam: {href}}.Encode()
			label = "Sign in again"
		}
	} else {
		link, label = href, reopenAskLabel
	}
	writeAskDecisionFailure(w, r, status, title, notice, link, label)
}

func askDecisionFormFailure(w http.ResponseWriter, r *http.Request, href string, status int, title string, nothingSent bool) {
	var notice string
	if nothingSent {
		notice = "Nothing was sent."
	}
	writeAskDecisionFailure(w, r, status, title, notice, href, reopenAskLabel)
}

func writeAskDecisionFailure(w http.ResponseWriter, r *http.Request, status int, title, notice, link, label string) {
	writeAskDecision(w, r, portal.AskDecisionPage{
		Now: time.Now(), FailureTitle: title, Notice: notice, RecoveryHref: link, RecoveryLabel: label,
	}, status)
}

func nextOpenAsk(r *http.Request, c AssemblyConfig, id string) (href string, noMore bool) {
	token, err := c.Asks.credential()
	if err != nil {
		return "", false
	}
	// Leave time to release the receipt even if this secondary read stalls.
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	asks, complete, err := c.Asks.readOpen(ctx, token)
	if err != nil {
		return "", false
	}
	now := c.Now()
	for _, ask := range asks {
		if ask.ID != id && ask.EffectiveState(now) == apiv1.AskStateOpen {
			return AsksPath + "/" + ask.ID, false
		}
	}
	return "", complete
}

func askAnsweredByViewer(ask *apiv1.Ask, record Record) bool {
	return ask.Answer != nil && ask.Answer.AnsweredBy.Issuer == record.Principal.Issuer &&
		ask.Answer.AnsweredBy.Subject == record.Principal.Subject
}

func renderAskDecision(w http.ResponseWriter, r *http.Request, c AssemblyConfig, key Handle, record Record, page portal.AskDecisionPage, status int) {
	_, username, err := freshAskAuthorization(c, r, key, record)
	if err != nil {
		if r.Method == http.MethodPost {
			var notice string
			if page.Saved {
				notice = "Your answer was saved."
			} else if page.Retry {
				notice = "Your answer may have been saved."
			}
			askDecisionAuthFailure(w, r, c, page.DetailHref, err, notice)
		} else {
			authFailure(w, err)
		}
		return
	}
	page.Now = c.Now()
	page.ApprovalApp = c.ApprovalApp != nil
	if page.ApprovalApp {
		page.OpenHref = OpenRequestsPath
	}
	if page.Ask != nil {
		page.AnsweredByViewer = askAnsweredByViewer(page.Ask, record)
	}
	if status == http.StatusConflict || status == http.StatusServiceUnavailable {
		page.RecoveryHref, page.RecoveryLabel = page.DetailHref, reopenAskLabel
	}
	if page.Ask != nil && page.Ask.EffectiveState(page.Now) == apiv1.AskStateOpen && !page.ReadOnly {
		_, page.CanAnswer = c.Session.config.Store.(commandReceipts)
		if page.Ask.Type == apiv1.AskTypeGrant {
			page.CanAnswer = page.CanAnswer && apiv1.ValidAskUsername(username)
		}
		if page.CanAnswer {
			page.CSRF = record.CSRF
			page.Digest, err = askViewDigest(*page.Ask)
			if err != nil {
				authFailure(w, portal.ErrUnavailable)
				return
			}
		}
	}
	writeAskDecision(w, r, page, status)
}

func writeAskDecision(w http.ResponseWriter, r *http.Request, page portal.AskDecisionPage, status int) {
	body, policy, err := portal.RenderAskDecision(page, maximumResponse*7/8)
	if err != nil {
		authFailure(w, err)
		return
	}
	w.Header().Set("Content-Security-Policy", policy)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}
