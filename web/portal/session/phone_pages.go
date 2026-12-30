package session

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

const phoneSettingsPath = "/phone/this"

func phoneWantsPage(r *http.Request) bool {
	for _, entry := range strings.Split(r.Header.Get("Accept"), ",") {
		media, params, err := mime.ParseMediaType(strings.TrimSpace(entry))
		if err == nil && media == "text/html" && params["q"] != "0" {
			return true
		}
	}
	return false
}

func phoneReturnPath(target string) string {
	if target == AsksPath {
		return target
	}
	u, err := url.Parse(target)
	if err == nil && validLoginReturn(target) && askDecisionID(u, false) != "" {
		return target
	}
	return AsksPath
}

func (h *phoneHTTP) page(target string) portal.PhoneApprovalPage {
	return portal.PhoneApprovalPage{
		ReturnTo: target, OpenHref: AsksPath, PhoneHref: phoneSettingsPath, Now: h.now(),
		RetrySeconds: int(phoneAnswerRetryDelay / time.Second),
	}
}

func writePhonePage(w http.ResponseWriter, status int, page portal.PhoneApprovalPage) error {
	body, policy, err := portal.RenderPhoneApproval(page, 1<<20)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", policy)
	w.WriteHeader(status)
	_, _ = w.Write(body)
	return nil
}

func (h *phoneHTTP) unlockPage(w http.ResponseWriter, target, message string) error {
	page := h.page(target)
	page.Screen, page.Title, page.Message = "unlock", "Open your request", message
	if target == AsksPath {
		page.Title = "Open requests"
	}
	return writePhonePage(w, http.StatusOK, page)
}

func (h *phoneHTTP) problemPage(w http.ResponseWriter, status int, target, title, message string) error {
	page := h.page(target)
	page.Screen, page.Title, page.Message = "problem", title, message
	return writePhonePage(w, status, page)
}

func (h *phoneHTTP) readPhonePage(w http.ResponseWriter, r *http.Request, id string) error {
	if !phoneWantsPage(r) {
		return h.readAsk(w, r, id)
	}
	path := AsksPath + "/" + id
	_, decision, view, err := h.getAsk(r, id, nil)
	switch {
	case errors.Is(err, portal.ErrDenied):
		return h.unlockPage(w, path, "")
	case errors.Is(err, errPhoneAskUnknown), sessionFailure(err).HTTPStatus == http.StatusNotFound:
		page := h.page(path)
		page.Screen, page.Title = "missing", "Request not found"
		page.Message = "Check the original link or look for the request in the open list."
		return writePhonePage(w, http.StatusNotFound, page)
	case err != nil:
		return h.problemPage(w, http.StatusServiceUnavailable, path, "Can’t open this request",
			"Check your connection and try again. Sign-in may be temporarily unavailable.")
	default:
		retry, err := h.pendingPageAnswer(r.Context(), decision, view)
		switch {
		case errors.Is(err, errPhonePageAnswerChanged):
			return h.problemPage(w, http.StatusConflict, path, "Request changed",
				"An earlier answer couldn’t be confirmed for these details. Open the request again to check its state. If it stays open, ask the agent for a new request.")
		case err != nil:
			return h.problemPage(w, http.StatusServiceUnavailable, path, "Can’t check the answer",
				"Check your connection and open the request again.")
		default:
			return h.writeRequestPage(w, http.StatusOK, path, view, false, retry)
		}
	}
}

type phonePageAnswer struct {
	decision string
	wait     time.Duration
}

var errPhonePageAnswerChanged = errors.New("phone page answer no longer matches")

// The durable answer intent survives reloads. Show only the decision that
// matches it for this exact display and account. The answer route still
// enforces the intent and verifies a fresh passkey assertion for Approve.
func (h *phoneHTTP) pendingPageAnswer(ctx context.Context, checked phoneDecision, view phoneAskView) (phonePageAnswer, error) {
	if view.State != apiv1.AskStateOpen {
		return phonePageAnswer{}, nil
	}
	var intent phoneAnswerIntent
	var found bool
	if err := h.gate.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		intent, found, err = h.gate.store.answerIntent(ctx, tx, phoneAnswerKey(view.Ask.ID))
		return err
	}); err != nil || !found {
		return phonePageAnswer{}, err
	}
	actor := apiv1.AskActor{Issuer: h.gate.store.person.Issuer, Subject: h.gate.store.person.Subject}
	if view.Ask.Type == apiv1.AskTypeGrant {
		actor.Username = checked.username
	}
	for _, approve := range []bool{true, false} {
		// Match the binding written by phoneStore.reserveAnswer.
		data, err := json.Marshal(struct {
			Digest  string
			Request apiv1.AskAnswerRequest
		}{view.Digest, apiv1.AskAnswerRequest{Approved: &approve, Actor: actor}})
		if err != nil {
			return phonePageAnswer{}, err
		}
		if intent.Digest == sha256.Sum256(data) {
			if intent.Settled {
				return phonePageAnswer{}, errPhonePageAnswerChanged
			}
			decision := "deny"
			if approve {
				decision = "approve"
			}
			return phonePageAnswer{decision, max(0, intent.Attempt.Add(phoneAnswerRetryDelay).Sub(h.now()))}, nil
		}
	}
	return phonePageAnswer{}, errPhonePageAnswerChanged
}

func (h *phoneHTTP) writeRequestPage(w http.ResponseWriter, status int, path string, view phoneAskView, saved bool, retry phonePageAnswer) error {
	page := h.page(path)
	page.Screen, page.Ask, page.Digest, page.CSRF = "request", &view.Ask, view.Digest, view.CSRF
	page.Saved, page.CanAnswer, page.RetryDecision = saved, view.State == apiv1.AskStateOpen, retry.decision
	page.RetryWaitMillis = (retry.wait + time.Millisecond - 1).Milliseconds()
	return writePhonePage(w, status, page)
}

func (h *phoneHTTP) setupPhonePage(w http.ResponseWriter, r *http.Request) error {
	if !phoneWantsPage(r) {
		return h.setupStatus(w, r)
	}
	_, setup, err := h.setupSession(r, false)
	if err != nil {
		return h.problemPage(w, authStatus(err), "", "Setup has ended",
			"Open the original request link and sign in again. If you opened the app from your Home Screen, reopen it there.")
	}
	page := h.page(phoneReturnPath(setup.ReturnTarget))
	page.Screen, page.Title, page.CSRF = "setup", "Set up this phone", setup.CSRF
	page.Message = "Use Face ID to open requests on this phone for the next 30 days."
	return writePhonePage(w, http.StatusOK, page)
}

// An OAuth refusal can recover its exact return only after the ordinary
// callback verifies the stored state. Provider errors are never displayed.
func validPhoneCallback(query url.Values) bool {
	if len(query["state"]) != 1 || len(query.Get("state")) != 43 {
		return false
	}
	if len(query["code"]) == 1 && query.Get("code") != "" {
		return len(query) == 2
	}
	if len(query["error"]) != 1 || query.Get("error") == "" {
		return false
	}
	for key, values := range query {
		if len(values) != 1 {
			return false
		}
		switch key {
		case "state", "error", "error_description", "error_uri":
		default:
			return false
		}
	}
	return true
}

func (h *phoneHTTP) finishPhoneLoginPage(w http.ResponseWriter, r *http.Request) error {
	var recovery string
	err := h.finishLogin(w, r, &recovery)
	if err == nil || !phoneWantsPage(r) {
		return err
	}
	message := "Check your connection. Open the original request link and try signing in again."
	if recovery != "" {
		message = "Check your connection. Then try again to return to the request link."
	}
	return h.problemPage(w, authStatus(err), recovery, "Couldn’t finish sign-in", message)
}

// The notice is emitted after registration and session creation commit. The
// private runtime supplies no delivery function.
type phoneSetupNotice struct {
	Person portal.Principal
	At     time.Time
}

func (h *phoneHTTP) finishSetupWithNotice(w http.ResponseWriter, r *http.Request) error {
	if h.setupNotice == nil {
		return h.finishSetup(w, r)
	}
	response := phonePageReply{ResponseWriter: w}
	if err := h.finishSetup(&response, r); err != nil {
		return err
	}
	if response.status == http.StatusOK {
		h.setupNotice(context.WithoutCancel(r.Context()), phoneSetupNotice{h.gate.store.person, h.now()})
	}
	return nil
}

// Use the same JSON handlers for browser pages and programmatic clients.
// The page adapter needs the status and, for a recorded response, its Ask.
type phonePageReply struct {
	http.ResponseWriter
	status int
}

func (w *phonePageReply) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

type phonePageBuffer struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (w *phonePageBuffer) Header() http.Header         { return w.header }
func (w *phonePageBuffer) WriteHeader(status int)      { w.status = status }
func (w *phonePageBuffer) Write(p []byte) (int, error) { return w.body.Write(p) }

func (h *phoneHTTP) listPhonePage(w http.ResponseWriter, r *http.Request) error {
	if !phoneWantsPage(r) {
		return h.openAsks(w, r)
	}
	_, _, ok := asksQuery(r.URL, r.Method)
	if !ok {
		return h.problemPage(w, http.StatusBadRequest, AsksPath, "Can’t open this list", "Open the first page of requests.")
	}
	reply := phonePageBuffer{header: make(http.Header)}
	err := h.openAsks(&reply, r)
	if errors.Is(err, portal.ErrDenied) {
		return h.unlockPage(w, AsksPath, "")
	}
	var result struct{ Page apiv1.AskList }
	if err != nil || reply.status != http.StatusOK || json.Unmarshal(reply.body.Bytes(), &result) != nil {
		return h.problemPage(w, http.StatusServiceUnavailable, AsksPath, "Can’t open requests", "Check your connection and try again.")
	}
	page := h.page(AsksPath)
	page.Screen, page.Title = "list", "Open requests"
	for _, ask := range result.Page.Asks {
		page.Items = append(page.Items, portal.PhoneApprovalItem{Title: ask.Question, Href: AsksPath + "/" + ask.ID})
	}
	if result.Page.NextCursor != "" {
		page.NextHref = AsksPath + "?cursor=" + url.QueryEscape(result.Page.NextCursor)
	}
	return writePhonePage(w, http.StatusOK, page)
}

func (h *phoneHTTP) thisPhonePage(w http.ResponseWriter, r *http.Request) error {
	key, err := requestHandle(r, phoneAuthCookie)
	if err != nil {
		return h.unlockPage(w, AsksPath, "Open your requests, then choose This phone.")
	}
	page := h.page(phoneSettingsPath)
	page.Screen, page.Title = "phone", "This phone"
	if issuer, err := url.Parse(h.gate.store.person.Issuer); err == nil {
		page.AuthentikHref = issuer.ResolveReference(&url.URL{Path: "/if/admin/"}).String()
	}
	err = h.gate.decide(r.Context(), key, nil, func(_ context.Context, _ pgx.Tx, current phoneDecision) error {
		page.SetupAt = current.grantEnd.Add(-phoneLifetime)
		page.EndsAt, page.CSRF = current.grantEnd, current.session.CSRF
		return nil
	})
	if err != nil {
		// The removal endpoint can revoke this phone even if the provider is
		// down. Use only the local session to draw that control, with no dates.
		page.SetupAt, page.EndsAt, page.CSRF = time.Time{}, time.Time{}, ""
		if localErr := h.gate.store.db.run(r.Context(), func(ctx context.Context, tx pgx.Tx) error {
			session, readErr := h.gate.store.session(ctx, tx, key, false, false)
			if readErr == nil {
				page.CSRF = session.CSRF
			}
			return readErr
		}); localErr != nil {
			return h.unlockPage(w, AsksPath, "Open your requests, then choose This phone.")
		}
		page.Message = "Can’t check this phone’s setup. You can still try removing it here."
	}
	page.CanRemove = page.CSRF != ""
	return writePhonePage(w, http.StatusOK, page)
}

func (h *phoneHTTP) answerPhonePage(w http.ResponseWriter, r *http.Request, id string) error {
	media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if media != "application/x-www-form-urlencoded" {
		return h.answerAsk(w, r, id)
	}
	path := AsksPath + "/" + id
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if len(r.Header.Values("Content-Type")) != 1 || r.ParseForm() != nil || r.PostForm.Get("decision") != "deny" ||
		len(r.Header.Values(phoneCSRFHeader)) != 0 || !validPhoneDenyForm(r.PostForm) {
		return h.problemPage(w, http.StatusForbidden, path, "Couldn’t send Deny", "Open the request again to see its current state.")
	}

	data, err := json.Marshal(map[string]string{"decision": "deny", "digest": r.PostForm.Get("digest")})
	if err != nil {
		return err
	}
	api := r.Clone(r.Context())
	api.Body = io.NopCloser(bytes.NewReader(data))
	api.ContentLength = int64(len(data))
	api.Header.Set("Content-Type", "application/json")
	api.Header.Set(phoneCSRFHeader, r.PostForm.Get("csrf"))
	reply := phonePageBuffer{header: make(http.Header)}
	err = h.answerAsk(&reply, api, id)
	var saved apiv1.Ask
	if err == nil && reply.status == http.StatusOK && json.Unmarshal(reply.body.Bytes(), &saved) == nil &&
		saved.ID == id && saved.Answer != nil && saved.Answer.Approved != nil && !*saved.Answer.Approved {
		return h.writeRequestPage(w, http.StatusOK, path, phoneAskView{Ask: saved}, true, phonePageAnswer{})
	}
	var result struct{ State string }
	_ = json.Unmarshal(reply.body.Bytes(), &result)
	_, _, current, readErr := h.getAsk(r, id, nil)
	if readErr == nil && current.Digest != r.PostForm.Get("digest") {
		return h.problemPage(w, http.StatusConflict, path, "Request changed", "Open the request again and check the new details before answering.")
	}
	if readErr == nil && current.State != apiv1.AskStateOpen {
		return h.writeRequestPage(w, http.StatusOK, path, current, false, phonePageAnswer{})
	}
	if result.State == "unconfirmed" && readErr == nil {
		return h.writeRequestPage(w, http.StatusServiceUnavailable, path, current, false, phonePageAnswer{"deny", phoneAnswerRetryDelay})
	}
	if result.State == "unconfirmed" || errors.Is(err, portal.ErrUnavailable) || reply.status == http.StatusOK {
		return h.problemPage(w, http.StatusServiceUnavailable, path, "Answer not confirmed",
			"Check your connection and open the request again. If it is still open, send only Deny again.")
	}
	status := authStatus(err)
	if reply.status != 0 {
		status = reply.status
	}
	return h.problemPage(w, status, path, "Couldn’t send Deny", "Open the request again to see its current state.")
}

func validPhoneDenyForm(values url.Values) bool {
	if len(values) < 3 || len(values) > 4 || len(values["decision"]) != 1 || len(values["csrf"]) != 1 || len(values["digest"]) != 1 {
		return false
	}
	return len(values) == 3 || (len(values["retry"]) == 1 && values.Get("retry") == "yes")
}

func servePhoneAsset(w http.ResponseWriter, r *http.Request) error {
	body, contentType := portal.PhoneApprovalAsset(r.URL.Path)
	w.Header().Set("Content-Type", contentType)
	_, _ = w.Write(body)
	return nil
}
