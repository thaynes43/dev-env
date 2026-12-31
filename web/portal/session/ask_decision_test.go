package session

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func decisionApproval(now time.Time) apiv1.Ask {
	ask := syntheticAsk(now)
	ask.Type = apiv1.AskTypeApproval
	ask.Question = "Approve the synthetic check?"
	ask.Scope = &apiv1.AskScope{Action: "Run one check", Target: "Offline fixture", ExpiresAt: ask.ExpiresAt}
	return ask
}

func decisionGrant(now time.Time) apiv1.Ask {
	ask := syntheticAsk(now)
	ask.Type = apiv1.AskTypeGrant
	ask.Question = "Allow a shell in the synthetic worker?"
	ask.Options, ask.Recommended, ask.AllowFreeText = nil, "", false
	ask.ExpiresAt = time.Time{}
	ask.Grant = &apiv1.AskGrant{
		UID: "fixture-grant", ScopeDigest: strings.Repeat("a", 43), Type: apiv1.GrantTypePodExec,
		Target: "synthetic/preview-worker", Detail: "Shell in worker (synthetic). Privileged: no, host PID: no, protected target: no", TTL: "20m0s",
	}
	return ask
}

func decisionRequest(f *authFixture, h http.Handler, method, path string, form url.Values) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r := f.request(method, path, form.Encode())
	if method == http.MethodPost {
		r.Header.Set("Origin", f.e.config.Origin)
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	h.ServeHTTP(w, r)
	return w
}

var decisionHidden = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)

func decisionForm(t *testing.T, page *httptest.ResponseRecorder) url.Values {
	t.Helper()
	form := url.Values{"text": {""}, "optionId": {""}}
	for _, field := range decisionHidden.FindAllStringSubmatch(page.Body.String(), -1) {
		form.Set(field[1], html.UnescapeString(field[2]))
	}
	for _, name := range []string{"csrf", "requestID", "askID", "digest"} {
		if form.Get(name) == "" {
			t.Fatalf("form missing %s (status %d)", name, page.Code)
		}
	}
	return form
}

func assertDecisionCopy(t *testing.T, w *httptest.ResponseRecorder, status int, wants ...string) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("status %d, want %d", w.Code, status)
	}
	for _, want := range wants {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("page is missing %q", want)
		}
	}
}

func assertDecisionPolicy(t *testing.T, w *httptest.ResponseRecorder, resume bool) {
	t.Helper()
	const original = "default-src 'none'; style-src 'sha256-elZ4mA3RqcinUeAMuDpSjTTf96mZ26meBvZpizsNFvc='; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
	body := w.Body.String()
	want := original
	if resume {
		_, rest, start := strings.Cut(body, "<script>")
		script, _, end := strings.Cut(rest, "</script>")
		if !start || !end || strings.Count(body, "<script") != 1 {
			t.Fatal("finished page must have exactly one inline script")
		}
		digest := sha256.Sum256([]byte(script))
		source := "; script-src 'sha256-" + base64.StdEncoding.EncodeToString(digest[:]) + "'"
		want = strings.Replace(original, "; base-uri", source+"; base-uri", 1)
	} else if strings.Contains(body, "<script") {
		t.Fatal("scriptless page has a script")
	}
	if got := w.Header().Get("Content-Security-Policy"); got != want {
		t.Errorf("CSP = %q, want %q", got, want)
	}
	_, attrs, start := strings.Cut(body, `<meta http-equiv="Content-Security-Policy" content="`)
	meta, _, end := strings.Cut(attrs, `">`)
	if !start || !end || html.UnescapeString(meta) != strings.TrimSuffix(want, "; frame-ancestors 'none'") {
		t.Error("meta CSP does not match the header's content policy")
	}
}

func assertFinishedDecision(t *testing.T, w *httptest.ResponseRecorder, status int, title, question string) {
	t.Helper()
	h1 := `<h1 id="request-title">` + title + "</h1>"
	request := `<h2 class="kind" id="finished-request">Request</h2>`
	displayed := "<p><bdi>" + html.EscapeString(question) + "</bdi></p>"
	assertDecisionCopy(t, w, status, h1, request, displayed)
	body := w.Body.String()
	if strings.Index(body, h1) >= strings.Index(body, request) || strings.Index(body, request) >= strings.Index(body, displayed) ||
		strings.Contains(body, `class="relative"`) || strings.Contains(body, "less than 1 min") {
		t.Fatal("finished page showed relative time or put the question before the outcome")
	}
}

func TestAskDecisionStates(t *testing.T) {
	for _, tc := range []struct {
		name, copy string
		status     int
	}{
		{"open", "Approve the synthetic check?", http.StatusOK},
		{"answered", "Already denied", http.StatusOK},
		{"withdrawn", "Request withdrawn", http.StatusOK},
		{"expired", "Request expired", http.StatusOK},
		{"unknown", "Request not found", http.StatusNotFound},
		{"unavailable", "This request can’t be read right now", http.StatusServiceUnavailable},
		{"disconnected", "This request can’t be read right now", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			ask := decisionApproval(f.now)
			o.items[0] = ask
			other := syntheticAsk(f.now)
			other.ID, other.Question = "ask-aaaaaaaaaaaaaaaa", "Other request, never in this document"
			o.items = append(o.items, other)
			switch tc.name {
			case "answered":
				denied := false
				o.items[0].State = apiv1.AskStateAnswered
				o.items[0].Answer = &apiv1.AskAnswer{Approved: &denied, AnsweredAt: f.now,
					AnsweredBy: apiv1.AskActor{Issuer: f.e.config.Verifier.issuer, Subject: "another-authorized-user"}}
			case "withdrawn":
				o.items[0].State = apiv1.AskStateWithdrawn
			case "expired":
				o.items[0].ExpiresAt, o.items[0].Scope.ExpiresAt = f.now, f.now
			case "unknown":
				o.items = o.items[1:]
			case "unavailable":
				o.fail = true
			case "disconnected":
				c.Asks = nil
			}
			path := AsksPath + "/" + ask.ID
			w := decisionRequest(f, NewAssembly(c), http.MethodGet, path, nil)
			assertDecisionCopy(t, w, tc.status, tc.copy)
			body := w.Body.String()
			finished := tc.name == "answered" || tc.name == "withdrawn" || tc.name == "expired"
			assertDecisionPolicy(t, w, finished)
			if finished {
				assertFinishedDecision(t, w, tc.status, tc.copy, ask.Question)
			}
			for _, absent := range []string{"<nav", other.Question, "PRIVATE-OPERATOR-ERROR", "another-authorized-user"} {
				if strings.Contains(body, absent) {
					t.Errorf("unexpected output %q", absent)
				}
			}
			if tc.name != "open" {
				assertDecisionCopy(t, w, tc.status, `href="`+AsksPath+`">Open requests`)
				if strings.Contains(body, "<button") || strings.Contains(body, "<form") {
					t.Fatal("closed request has answer controls")
				}
			} else {
				assertDecisionCopy(t, w, tc.status, ">Approve</button>", ">Deny</button>", ask.Scope.Target, "Valid until", "If you say no", "Answer before",
					`<p class="kind">Approval</p>`, "Agent’s words", `<time datetime="2026-10-29T20:05:00Z">29 Oct 2026, 4:05 pm EDT</time>`, "(in 1 hr)")
				_, rest, start := strings.Cut(body, "<style>")
				style, _, end := strings.Cut(rest, "</style>")
				if !start || !end {
					t.Fatal("standalone page is missing its inline stylesheet")
				}
				digest := sha256.Sum256([]byte(style))
				if !strings.Contains(w.Header().Get("Content-Security-Policy"), "'sha256-"+base64.StdEncoding.EncodeToString(digest[:])+"'") {
					t.Fatal("CSP failed to bind the stylesheet")
				}
			}
			if len(o.answers) != 0 {
				t.Fatal("GET decided a request")
			}
			if w := decisionRequest(f, NewAssembly(c), http.MethodHead, path, nil); w.Code != tc.status || w.Body.Len() != 0 || len(o.answers) != 0 {
				t.Fatalf("HEAD returned status %d or a body or decided", w.Code)
			}
		})
	}
}

func TestAskDecisionEscapesFinishedRequest(t *testing.T) {
	f, c, o, _ := asksFixture(t)
	ask := decisionApproval(f.now)
	ask.Question = `</script><script>alert("fixture")</script><img src=x onerror=alert(1)>`
	ask.State = apiv1.AskStateWithdrawn
	o.items[0] = ask
	w := decisionRequest(f, NewAssembly(c), http.MethodGet, AsksPath+"/"+ask.ID, nil)
	assertFinishedDecision(t, w, http.StatusOK, "Request withdrawn", ask.Question)
	assertDecisionPolicy(t, w, true)
	if strings.Contains(w.Body.String(), ask.Question) || strings.Contains(w.Body.String(), "<img") {
		t.Fatal("finished page rendered agent text as markup")
	}
}

func TestRequesterClosureInPortalAndLateAnswer(t *testing.T) {
	const message = "The agent has finished. This request no longer needs an answer."
	for _, mode := range []string{"old operator", "closed before submit", "closed during submit"} {
		t.Run(mode, func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			ask := decisionApproval(f.now)
			ask.Question = `Is <preview> & "fixture" ready?`
			o.items[0] = ask
			path := AsksPath + "/" + ask.ID
			finish := func() {
				o.items[0].State = apiv1.AskStateWithdrawn
				if mode != "old operator" {
					o.items[0].Closure = &apiv1.AskClosure{Reason: apiv1.AskClosureRequesterEnded, At: f.now}
				}
			}
			posts := 0
			c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posts++
					finish()
					return askResponse(http.StatusConflict, "{}"), nil
				}
				if r.Header.Get(apiv1.AskClosureHeader) != "1" {
					t.Fatal("portal read did not opt in")
				}
				return o.trip(r)
			})}
			h := NewAssembly(c)
			form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
			form.Set("decision", "approve")
			if mode != "closed during submit" {
				finish()
			}
			late := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
			detail := decisionRequest(f, h, http.MethodGet, path, nil)
			board := decisionRequest(f, h, http.MethodGet, AsksPath, nil)
			if mode == "old operator" {
				assertFinishedDecision(t, detail, http.StatusOK, "Request withdrawn", ask.Question)
				assertDecisionCopy(t, board, http.StatusOK, "Withdrawn", html.EscapeString(ask.Question))
				assertDecisionCopy(t, late, http.StatusConflict, "This ask is already answered or withdrawn.")
			} else {
				assertFinishedDecision(t, detail, http.StatusOK, "Request closed", ask.Question)
				assertDecisionCopy(t, board, http.StatusOK, message, html.EscapeString(ask.Question))
				assertFinishedDecision(t, late, http.StatusConflict, "Request closed", ask.Question)
				assertDecisionCopy(t, late, http.StatusConflict, message)
				assertDecisionCopy(t, detail, http.StatusOK, message)
			}
			for _, page := range []*httptest.ResponseRecorder{late, detail, board} {
				body := page.Body.String()
				if strings.Contains(body, "<form") || strings.Contains(body, "<preview>") {
					t.Fatal("closed request exposed an answer form or unescaped question")
				}
			}
			if (mode == "closed during submit" && posts != 1) || (mode != "closed during submit" && posts != 0) {
				t.Fatalf("unexpected number of answer writes: %d", posts)
			}
		})
	}
}

func TestAskDecisionSignInReturnsToExactRequest(t *testing.T) {
	for _, admitted := range []bool{true, false} {
		t.Run(strconv.FormatBool(admitted), func(t *testing.T) {
			f, c, o := asksSetup(t)
			if !admitted {
				c.Authorizer = currentFixture(f, func(*http.Request) (*http.Response, error) {
					return userInfoResponse(strings.Replace(currentAllow, `"portal_is_admin":true`, `"portal_is_admin":false`, 1)), nil
				})
			}
			h := NewAssembly(c)
			target := AsksPath + "/" + o.items[0].ID
			w := decisionRequest(f, h, http.MethodGet, target, nil)
			login := "/auth/login?" + url.Values{"return": {target}}.Encode()
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != login || o.reads != 0 {
				t.Fatal("signed-out GET did not preserve only the detail link")
			}
			if w := decisionRequest(f, h, http.MethodPost, target+"/answer", nil); w.Code != http.StatusForbidden || w.Header().Get("Location") != "" || o.reads != 0 {
				t.Fatal("signed-out POST bypassed authentication")
			}
			f.beginAt(t, h, login)
			w = httptest.NewRecorder()
			h.ServeHTTP(w, f.callback)
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != target {
				t.Fatal("callback dropped exact target or leaked callback data")
			}
			f.session = findCookie(t, w, sessionCookie)
			w = decisionRequest(f, h, http.MethodGet, target, nil)
			if admitted {
				assertDecisionCopy(t, w, http.StatusOK, o.items[0].Question, "Choose an answer", "Your answer", "Small fixture")
				_, record, err := f.e.current(f.request(http.MethodGet, target, ""))
				if err != nil {
					t.Fatal(err)
				}
				token, err := os.ReadFile(c.Asks.path)
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{record.accessToken, f.session.Value, string(token), "synthetic-code", f.nonce} {
					if secret == "" || strings.Contains(w.Body.String(), secret) || strings.Contains(w.Header().Get("Location"), secret) {
						t.Fatal("unexpected token in the response")
					}
				}
			} else {
				if w.Code != http.StatusForbidden || w.Header().Get("Location") != "" || o.reads != 0 || strings.Contains(w.Body.String(), o.items[0].Question) {
					t.Fatal("wrong person read the targeted request")
				}
				w = decisionRequest(f, h, http.MethodPost, target+"/answer", url.Values{"askID": {o.items[0].ID}})
				if w.Code != http.StatusForbidden || o.reads != 0 || len(o.answers) != 0 {
					t.Fatal("wrong person reached the decision handler")
				}
			}
			if len(o.answers) != 0 {
				t.Fatal("sign-in decided a request")
			}
		})
	}
}

func TestAskDecisionReceiptAddress(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			f, c, o := asksSetup(t)
			h := NewAssembly(c)
			detail := AsksPath + "/" + o.items[0].ID
			receipt := detail + "/answer"
			login := "/auth/login?" + url.Values{"return": {detail}}.Encode()
			assertRedirect := func(method, from, to string) {
				t.Helper()
				w := decisionRequest(f, h, method, from, nil)
				if w.Code != http.StatusSeeOther || w.Header().Get("Location") != to || w.Body.Len() != 0 {
					t.Fatalf("%s %s returned %d to %q or a body", method, from, w.Code, w.Header().Get("Location"))
				}
			}
			assertRedirect(method, receipt, detail)
			assertRedirect(method, detail, login)
			if o.reads != 0 || len(o.answers) != 0 {
				t.Fatal("signed-out redirect read or decided an Ask")
			}
			f.beginAt(t, h, login)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, f.callback)
			if w.Code != http.StatusSeeOther || w.Header().Get("Location") != detail {
				t.Fatal("sign-in did not return to the exact detail URL")
			}
			f.session = findCookie(t, w, sessionCookie)
			assertRedirect(method, receipt, detail)
			for _, invalid := range []string{
				AsksPath + "/bad-id/answer",
				receipt + "/extra",
				receipt + "?ask=" + o.items[0].ID,
				receipt + "?",
				detail + "%2fanswer",
				detail + "/%61nswer",
			} {
				w := decisionRequest(f, h, method, invalid, nil)
				if w.Code != http.StatusForbidden || w.Header().Get("Location") != "" {
					t.Errorf("%s %s should be refused, got %d", method, invalid, w.Code)
				}
			}
			w = decisionRequest(f, h, http.MethodPut, receipt, nil)
			if w.Code != http.StatusForbidden || w.Header().Get("Location") != "" {
				t.Errorf("PUT to receipt address should be refused, got %d", w.Code)
			}
			if o.reads != 0 || len(o.answers) != 0 {
				t.Fatal("receipt redirect or refused address read or decided an Ask")
			}
			w = decisionRequest(f, h, http.MethodGet, detail, nil)
			assertDecisionCopy(t, w, http.StatusOK, o.items[0].Question)
			if len(o.answers) != 0 {
				t.Fatal("opening the detail URL decided an Ask")
			}
		})
	}
}

func TestAskDecisionHostileRoutesAndForms(t *testing.T) {
	f, c, o, _ := asksFixture(t)
	h := NewAssembly(c)
	id := o.items[0].ID
	path := AsksPath + "/" + id
	for _, target := range []string{
		path + "/", path + "?", path + "?ask=" + id, path + "#fragment", path + "/answer",
		AsksPath + "//" + id, AsksPath + "/%61" + id[1:], AsksPath + "/%2f" + id,
		AsksPath + "/../asks/" + id, AsksPath + "/%2e%2e/asks/" + id,
		AsksPath + "/%5c" + id, "https://portal.example" + path, "//portal.example" + path,
	} {
		if validLoginReturn(target) {
			t.Errorf("hostile sign-in target accepted %q", target)
		}
		if strings.HasPrefix(target, AsksPath+"/") && target != path+"/answer" && !strings.Contains(target, "#") {
			if w := decisionRequest(f, h, http.MethodGet, target, nil); w.Code != http.StatusForbidden {
				t.Errorf("hostile route status %d for %q", w.Code, target)
			}
		}
	}
	form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
	form.Set("optionId", "small")
	for _, tc := range []string{"csrf", "duplicate-origin", "foreign-origin", "id", "query", "duplicate-digest"} {
		t.Run(tc, func(t *testing.T) {
			target, body, origin := path+"/answer", form.Encode(), f.e.config.Origin
			switch tc {
			case "csrf":
				body = strings.Replace(body, form.Get("csrf"), "forged", 1)
			case "foreign-origin":
				origin = "https://foreign.example"
			case "id":
				target = AsksPath + "/ask-aaaaaaaaaaaaaaaa/answer"
			case "query":
				target += "?decision=approve"
			case "duplicate-digest":
				body += "&digest=second"
			}
			r := f.request(http.MethodPost, target, body)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			r.Header.Set("Origin", origin)
			if tc == "duplicate-origin" {
				r.Header.Add("Origin", origin)
			}
			w := httptest.NewRecorder()
			reads := o.reads
			h.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden || o.reads != reads || len(o.answers) != 0 {
				t.Fatalf("hostile POST reached the operator (status %d)", w.Code)
			}
		})
	}
}

func TestAskDecisionPostRefusals(t *testing.T) {
	for _, name := range []string{"ended session", "removed group", "identity unavailable", "bad origin", "bad form token", "reservation conflict", "session ended during replay"} {
		t.Run(name, func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			o.items[0] = decisionApproval(f.now)
			path := AsksPath + "/" + o.items[0].ID
			allowed, unavailable, writes := true, false, 0
			var originalDispatched bool
			replay := name == "reservation conflict" || name == "session ended during replay"
			c.Authorizer = currentFixture(f, func(*http.Request) (*http.Response, error) {
				if unavailable {
					return askResponse(http.StatusServiceUnavailable, "{}"), nil
				}
				if !allowed {
					return userInfoResponse(strings.Replace(currentAllow, `"portal_is_admin":true`, `"portal_is_admin":false`, 1)), nil
				}
				return userInfoResponse(currentAllow), nil
			})
			c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return o.trip(r)
				}
				if !originalDispatched && replay {
					originalDispatched = true
					return nil, errors.New("PRIVATE-LOST-RESPONSE")
				}
				writes++
				return o.trip(r)
			})}
			h := NewAssembly(c)
			form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
			form.Set("decision", "deny")
			origin := f.e.config.Origin
			status := http.StatusForbidden
			reopen := `href="` + path + `">Open the request again`
			var want []string
			switch name {
			case "ended session":
				f.now = f.session.Expires.Add(time.Second)
				login := "/auth/login?" + url.Values{"return": {path}}.Encode()
				want = []string{"Your sign-in ended.", `href="` + login + `">Sign in again`}
			case "removed group":
				allowed = false
				want = []string{"You’re no longer allowed to answer this request."}
			case "identity unavailable":
				unavailable, status = true, http.StatusServiceUnavailable
				want = []string{"Your access could not be verified.", reopen}
			case "bad origin":
				origin = "https://foreign.example"
			case "bad form token":
				form.Set("csrf", "bad-token")
			case "reservation conflict", "session ended during replay":
				unclear := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
				assertDecisionCopy(t, unclear, http.StatusServiceUnavailable, "Send Deny again")
				form.Set("decision", "approve")
				form.Set("confirm", "yes")
				want = []string{"Your first answer may have been saved.", reopen}
				if name == "session ended during replay" {
					// The initial authorization succeeds. Expire the session on the
					// fresh Ask read just before the reservation refuses the replay.
					o.onRead = func() { f.now = f.session.Expires.Add(time.Second) }
					login := "/auth/login?" + url.Values{"return": {path}}.Encode()
					want = []string{"Your sign-in ended.", "Your first answer may have been saved.", `href="` + login + `">Sign in again`}
				}
			}
			if name == "bad origin" || name == "bad form token" {
				want = []string{"This form could not be accepted.", reopen}
			}
			if !replay {
				want = append(want, "Nothing was sent.")
			}
			r := f.request(http.MethodPost, path+"/answer", form.Encode())
			r.Header.Set("Origin", origin)
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			assertDecisionCopy(t, w, status, want...)
			assertDecisionPolicy(t, w, false)
			body := w.Body.String()
			if w.Header().Get("Content-Type") != "text/html; charset=utf-8" || w.Header().Get("Location") != "" || writes != 0 || len(o.answers) != 0 ||
				strings.Contains(body, "PRIVATE-") || strings.Contains(body, "<form") || strings.Contains(body, "<button") || strings.Contains(body, o.items[0].Question) {
				t.Fatal("refusal leaked data, offered a decision, or reached the operator write endpoint")
			}
			if name == "removed group" && strings.Contains(body, "<a ") || replay && strings.Contains(body, "Nothing was sent.") {
				t.Fatal("refusal offered a sign-in loop or claimed the outcome was certain")
			}
		})
	}
}

func TestAskDecisionReceiptRefusedAfterOperatorSave(t *testing.T) {
	for _, name := range []string{"ended session", "removed group"} {
		t.Run(name, func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			o.items[0] = decisionApproval(f.now)
			path := AsksPath + "/" + o.items[0].ID
			allowed := true
			c.Authorizer = currentFixture(f, func(*http.Request) (*http.Response, error) {
				userInfo := currentAllow
				if !allowed {
					userInfo = strings.Replace(userInfo, `"portal_is_admin":true`, `"portal_is_admin":false`, 1)
				}
				return userInfoResponse(userInfo), nil
			})
			c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
				response, err := o.trip(r)
				if r.Method == http.MethodPost && err == nil {
					if name == "ended session" {
						f.now = f.session.Expires.Add(time.Second)
					} else {
						allowed = false
					}
				}
				return response, err
			})}
			h := NewAssembly(c)
			form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
			form.Set("decision", "deny")
			w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
			assertDecisionCopy(t, w, http.StatusForbidden, "Your answer was saved.")
			body := w.Body.String()
			if name == "ended session" {
				login := "/auth/login?" + url.Values{"return": {path}}.Encode()
				assertDecisionCopy(t, w, http.StatusForbidden, "Your sign-in ended.", `href="`+login+`">Sign in again`)
			} else {
				assertDecisionCopy(t, w, http.StatusForbidden, "You’re no longer allowed to answer this request.")
				if strings.Contains(body, "<a ") {
					t.Fatal("removed group was sent into a sign-in loop")
				}
			}
			if len(o.answers) != 1 || o.items[0].State != apiv1.AskStateAnswered || strings.Contains(body, o.items[0].Question) ||
				strings.Contains(body, "may have been saved") || strings.Contains(body, "Nothing was sent.") ||
				strings.Contains(body, "Denied") || strings.Contains(body, "<form") {
				t.Fatal("receipt refusal leaked request details or misrepresented the outcome")
			}
		})
	}
}

func TestAskDecisionOperatorRefusesAnswer(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			o.items[0] = decisionApproval(f.now)
			path := AsksPath + "/" + o.items[0].ID
			sends := 0
			c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					sends++
					return askResponse(status, "private upstream refusal"), nil
				}
				return o.trip(r)
			})}
			h := NewAssembly(c)
			form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
			form.Set("decision", "deny")
			w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
			assertDecisionCopy(t, w, http.StatusForbidden, "Your answer was not accepted.", `href="`+path+`">Open the request again`)
			body := w.Body.String()
			if sends != 1 || len(o.answers) != 0 || strings.Contains(body, "no longer allowed") ||
				strings.Contains(body, "private upstream refusal") || strings.Contains(body, "Nothing was sent.") ||
				strings.Contains(body, "<form") {
				t.Fatal("operator refusal suggested a personal access problem, exposed private text or offered a decision")
			}
		})
	}
}

func TestAskDecisionGrantControlsFollowScope(t *testing.T) {
	for _, tc := range []struct {
		grantType string
		button    string
	}{
		{apiv1.GrantTypePodExec, "Allow new shells for 2 hours"},
		{"egress", "Approve for 2 hours"},
	} {
		t.Run(tc.grantType, func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			grant := decisionGrant(f.now)
			grant.Grant.Type, grant.Grant.Target, grant.Grant.Detail = tc.grantType, "خادم 123", "تفاصيل 456"
			grant.Grant.TTL = "2h0m0s"
			o.items[0] = grant
			user := strings.TrimSuffix(currentAllow, "}") + `,"preferred_username":"fixture-approver"}`
			c.Authorizer = currentFixture(f, func(*http.Request) (*http.Response, error) { return userInfoResponse(user), nil })
			h := NewAssembly(c)
			path := AsksPath + "/" + grant.ID
			w := decisionRequest(f, h, http.MethodGet, path, nil)
			assertDecisionCopy(t, w, http.StatusOK, `<p class="kind">Access request</p>`, "Agent’s words", `class="layout layout-actions"`)
			main, footer, hasFooter := strings.Cut(w.Body.String(), `<footer class="footer">`)
			details := []string{"<bdi>خادم 123</bdi>", `<bdi class="access-detail">تفاصيل 456</bdi>`, "<dt>Allows</dt>", "2 hours</dd>"}
			if tc.grantType == apiv1.GrantTypePodExec {
				details = append(details, "The deadline stops new shells.", "the shell can open in the replacement pod.")
			}
			for _, detail := range details {
				if !strings.Contains(main, detail) {
					t.Errorf("grant scope is missing %q above the footer", detail)
				}
			}
			if !hasFooter || strings.Contains(main, "<button") || !strings.Contains(footer, `name="decision" value="approve" >`+tc.button+"</button>") ||
				!strings.Contains(footer, `name="decision" value="deny" >Deny</button>`) || len(o.answers) != 0 {
				t.Fatal("grant should show both scoped decision controls in the footer")
			}
		})
	}
}

func TestAskDecisionLegacyReviewDoesNotAnswer(t *testing.T) {
	f, c, o, _ := asksFixture(t)
	o.items[0] = decisionApproval(f.now)
	path := AsksPath + "/" + o.items[0].ID
	h := NewAssembly(c)
	form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
	form.Set("decision", "review")
	form.Set("text", "Keep the old form’s note")
	w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
	assertDecisionCopy(t, w, http.StatusOK, o.items[0].Question, `name="decision" value="approve"`, "Keep the old form’s note")
	assertDecisionPolicy(t, w, false)
	renewed := decisionForm(t, w)
	store := f.e.config.Store.(*askSessionStore).commandReceipts.(*commandMemory)
	if store.reserves != 0 || len(o.answers) != 0 || renewed.Get("requestID") == form.Get("requestID") ||
		renewed.Get("digest") != form.Get("digest") || renewed.Has("confirm") {
		t.Fatal("old review should reopen the current request without reserving or sending an answer")
	}
}

func TestAskDecisionReservedAnswerUsesOneFreshRead(t *testing.T) {
	for _, name := range []string{"identical", "different answer", "different person", "open", "changed digest", "expired"} {
		t.Run(name, func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			o.items[0] = decisionApproval(f.now)
			if name == "expired" {
				o.items[0].ExpiresAt = f.now.Add(time.Second)
			}
			ask := o.items[0]
			path := AsksPath + "/" + ask.ID
			var firstRequest apiv1.AskAnswerRequest
			replaying := false
			detailReads, sends := 0, 0
			c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					sends++
					if sends > 1 {
						return o.trip(r)
					}
					if err := json.NewDecoder(r.Body).Decode(&firstRequest); err != nil {
						t.Fatal(err)
					}
					return nil, errors.New("synthetic lost response")
				}
				if replaying && r.URL.Path == apiv1.PortalAskPath(ask.ID) {
					detailReads++
					if detailReads == 2 {
						answer := apiv1.AskAnswer{Approved: firstRequest.Approved, Text: firstRequest.Text, AnsweredBy: firstRequest.Actor, AnsweredAt: f.now}
						switch name {
						case "open":
							return o.trip(r)
						case "changed digest":
							o.items[0].Question = "Changed synthetic request"
							return o.trip(r)
						case "expired":
							f.now = ask.ExpiresAt
							return o.trip(r)
						case "different answer":
							answer.Text = "Some other answer"
						case "different person":
							answer.AnsweredBy.Subject = "another-actor"
						}
						o.items[0].State, o.items[0].Answer = apiv1.AskStateAnswered, &answer
					}
				}
				return o.trip(r)
			})}
			h := NewAssembly(c)
			form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
			form.Set("decision", "approve")
			form.Set("text", "Exact synthetic answer")
			unclear := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
			assertDecisionCopy(t, unclear, http.StatusServiceUnavailable, "Send Approve again")
			assertDecisionPolicy(t, unclear, false)
			replaying = true
			w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
			reopen := `href="` + path + `">Open the request again`
			if sends != 1 || len(o.answers) != 0 || detailReads != 2 {
				t.Fatalf("replay read %d details, sent %d times, and saved %d answers", detailReads, sends, len(o.answers))
			}
			switch name {
			case "identical":
				assertFinishedDecision(t, w, http.StatusOK, "Already approved", ask.Question)
			case "different answer":
				assertFinishedDecision(t, w, http.StatusConflict, "Already approved", ask.Question)
				assertDecisionCopy(t, w, http.StatusConflict, reopen)
			case "different person":
				assertFinishedDecision(t, w, http.StatusConflict, "Already approved", ask.Question)
				assertDecisionCopy(t, w, http.StatusConflict, reopen)
			case "changed digest":
				assertDecisionCopy(t, w, http.StatusConflict, "Changed synthetic request", reopen)
			case "expired":
				assertDecisionCopy(t, w, http.StatusConflict, "Request expired", reopen)
			case "open":
				assertDecisionCopy(t, w, http.StatusConflict, "We couldn’t confirm that your answer was saved.", "Send Approve again", reopen)
				assertDecisionPolicy(t, w, false)
				if strings.Count(w.Body.String(), "<button") != 1 {
					t.Fatal("open replay offered another decision")
				}
				retry := decisionForm(t, w)
				if retry.Get("requestID") == form.Get("requestID") || retry.Get("retryOf") != form.Get("requestID") ||
					retry.Get("decision") != "approve" || retry.Get("text") != form.Get("text") || retry.Get("digest") != form.Get("digest") {
					t.Fatal("retry was not bound to the first answer")
				}
				w = decisionRequest(f, h, http.MethodPost, path+"/answer", retry)
				assertFinishedDecision(t, w, http.StatusOK, "You approved this request", ask.Question)
				if sends != 2 || len(o.answers) != 1 {
					t.Fatalf("retry sent %d times and saved %d answers in total", sends, len(o.answers))
				}
				return
			}
			assertDecisionPolicy(t, w, name == "identical")
			if strings.Contains(w.Body.String(), "<form") || strings.Contains(w.Body.String(), "may have been saved") ||
				strings.Contains(w.Body.String(), "You approved this request") {
				t.Fatal("closed or changed replay offered an answer or showed an incorrect receipt")
			}
		})
	}
}

func TestAskDecisionApproveAndDeny(t *testing.T) {
	for _, kind := range []apiv1.AskType{apiv1.AskTypeApproval, apiv1.AskTypeGrant} {
		for _, approve := range []bool{true, false} {
			t.Run(string(kind)+"/approve="+strconv.FormatBool(approve), func(t *testing.T) {
				f, c, o, _ := asksFixture(t)
				ask := decisionApproval(f.now)
				if kind == apiv1.AskTypeGrant {
					ask = decisionGrant(f.now)
					user := strings.TrimSuffix(currentAllow, "}") + `,"preferred_username":"fixture-approver"}`
					c.Authorizer = currentFixture(f, func(*http.Request) (*http.Response, error) { return userInfoResponse(user), nil })
				}
				o.items[0] = ask
				path := AsksPath + "/" + ask.ID
				h := NewAssembly(c)
				initial := decisionRequest(f, h, http.MethodGet, path, nil)
				form := decisionForm(t, initial)
				if kind == apiv1.AskTypeGrant {
					assertDecisionCopy(t, initial, http.StatusOK, ask.Grant.Target, ask.Grant.Detail, "20 minutes", "The deadline stops new shells.", "the shell can open in the replacement pod.", "This grant is denied and nothing is installed.")
				}
				title, later := "You denied this request", "Already denied"
				if approve {
					form.Set("decision", "approve")
					form.Set("text", "A note from the one-tap form")
					title, later = "You approved this request", "Already approved"
				} else {
					form.Set("decision", "deny")
				}
				w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
				if w.Code != http.StatusOK || w.Header().Get("Location") != "" || len(o.answers) != 1 ||
					o.answers[0].Approved == nil || *o.answers[0].Approved != approve || o.answers[0].Text != form.Get("text") {
					t.Fatalf("wrong decision result (status %d, answers %d)", w.Code, len(o.answers))
				}
				actor := o.answers[0].Actor
				if actor.Issuer != f.e.config.Verifier.issuer || actor.Subject != "synthetic-subject" ||
					(kind == apiv1.AskTypeGrant && actor.Username != "fixture-approver") {
					t.Fatal("decision lost current actor")
				}
				assertFinishedDecision(t, w, http.StatusOK, title, ask.Question)
				assertDecisionCopy(t, w, http.StatusOK, "29 Oct 2026, 3:05 pm EDT", "Nothing else needs you. You can close this page.")
				assertDecisionPolicy(t, w, true)
				if strings.Contains(w.Body.String(), "<button") {
					t.Fatal("receipt offers another decision")
				}
				for _, w := range []*httptest.ResponseRecorder{
					decisionRequest(f, h, http.MethodGet, path, nil),
					decisionRequest(f, h, http.MethodPost, path+"/answer", form),
				} {
					assertFinishedDecision(t, w, http.StatusOK, later, ask.Question)
					assertDecisionCopy(t, w, http.StatusOK, "29 Oct 2026, 3:05 pm EDT")
					if strings.Contains(w.Body.String(), title) || len(o.answers) != 1 {
						t.Fatal("history or an identical resend looked like a new answer")
					}
				}
				form.Set("text", "changed answer")
				if w := decisionRequest(f, h, http.MethodPost, path+"/answer", form); w.Code != http.StatusConflict || len(o.answers) != 1 {
					t.Fatal("changed resend reached the operator")
				}
			})
		}
	}
}

func TestAskDecisionRejectsChangedDigest(t *testing.T) {
	for _, field := range []string{"question", "options", "scope", "expiry", "grant UID", "grant type", "grant target", "grant detail", "grant TTL", "type"} {
		t.Run(field, func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			ask := decisionApproval(f.now)
			grant := strings.HasPrefix(field, "grant ")
			if grant {
				ask = decisionGrant(f.now)
				user := strings.TrimSuffix(currentAllow, "}") + `,"preferred_username":"fixture-approver"}`
				c.Authorizer = currentFixture(f, func(*http.Request) (*http.Response, error) { return userInfoResponse(user), nil })
			}
			o.items[0] = ask
			path := AsksPath + "/" + ask.ID
			h := NewAssembly(c)
			form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
			form.Set("decision", "approve")
			changed := &o.items[0]
			switch field {
			case "question":
				changed.Question = "Updated synthetic request"
			case "options":
				changed.Options[0].Description = "A different option description"
			case "scope":
				changed.Scope.Target = "A different valid target"
			case "expiry":
				changed.ExpiresAt = changed.ExpiresAt.Add(-time.Minute)
			case "grant UID":
				changed.Grant.UID = "another-grant"
			case "grant type":
				changed.Grant.Type = "egress"
			case "grant target":
				changed.Grant.Target = "synthetic/other-worker"
			case "grant detail":
				changed.Grant.Detail = "Different scope details"
			case "grant TTL":
				changed.Grant.TTL = "19m0s"
			case "type":
				changed.Type, changed.Scope = apiv1.AskTypeInfo, nil
			}
			w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
			assertDecisionCopy(t, w, http.StatusConflict, "This request changed. Look at it again.", changed.Question,
				`href="`+path+`">Open the request again`)
			assertDecisionPolicy(t, w, false)
			if len(o.answers) != 0 || decisionForm(t, w).Get("digest") == form.Get("digest") {
				t.Fatal("mismatched view did not provide a fresh request")
			}
		})
	}
}

func TestAskDecisionExpiryBetweenViewAndAnswer(t *testing.T) {
	f, c, o, _ := asksFixture(t)
	o.items[0] = decisionApproval(f.now)
	o.items[0].ExpiresAt, o.items[0].Scope.ExpiresAt = f.now.Add(time.Second), f.now.Add(time.Second)
	path := AsksPath + "/" + o.items[0].ID
	h := NewAssembly(c)
	form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
	form.Set("decision", "approve")
	f.now = f.now.Add(time.Second)
	w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
	assertDecisionCopy(t, w, http.StatusGone, "Request expired", "Open requests")
	assertDecisionPolicy(t, w, false)
	if len(o.answers) != 0 || strings.Contains(w.Body.String(), "<button") {
		t.Fatal("expired request could still be decided")
	}
}

func TestAskDecisionLostResponse(t *testing.T) {
	for _, saved := range []bool{true, false} {
		t.Run(strconv.FormatBool(saved), func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			o.items[0] = decisionApproval(f.now)
			calls := 0
			c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodPost {
					return o.trip(r)
				}
				calls++
				if saved || calls > 1 {
					resp, err := o.trip(r)
					if err != nil {
						t.Fatal(err)
					}
					if calls > 1 {
						return resp, nil
					}
					_ = resp.Body.Close()
				}
				return nil, errors.New("PRIVATE-LOST-RESPONSE")
			})}
			path := AsksPath + "/" + o.items[0].ID
			h := NewAssembly(c)
			form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
			form.Set("decision", "deny")
			form.Set("text", "Synthetic note")
			w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
			assertDecisionCopy(t, w, http.StatusServiceUnavailable, "couldn’t confirm", "Send Deny again", `href="`+path+`">Open the request again`)
			if calls != 1 || strings.Contains(w.Body.String(), "PRIVATE-") || strings.Contains(w.Body.String(), ">Approve</button>") || strings.Contains(w.Body.String(), ">Deny</button>") {
				t.Fatal("ambiguous response offered a different decision or leaked private data")
			}
			retry := decisionForm(t, w)
			if retry.Get("requestID") == form.Get("requestID") || retry.Get("retryOf") != form.Get("requestID") ||
				retry.Get("decision") != "deny" || retry.Get("text") != form.Get("text") || retry.Get("digest") != form.Get("digest") {
				t.Fatal("retry changed the original answer")
			}
			retry.Set("decision", "approve")
			w = decisionRequest(f, h, http.MethodPost, path+"/answer", retry)
			if calls != 1 || (w.Code != http.StatusForbidden && w.Code != http.StatusConflict) {
				t.Fatal("after ambiguous outcome a changed answer dispatched")
			}
			retry.Set("decision", "deny")
			w = decisionRequest(f, h, http.MethodPost, path+"/answer", retry)
			wantCalls := 2
			if saved {
				wantCalls = 1
			}
			if w.Code != http.StatusOK || calls != wantCalls || len(o.answers) != 1 {
				t.Fatalf("identical retry status=%d sends=%d saves=%d", w.Code, calls, len(o.answers))
			}
		})
	}
}

func TestAskDecisionConcurrentAnswers(t *testing.T) {
	f, c, o, _ := asksFixture(t)
	o.items[0] = decisionApproval(f.now)
	path := AsksPath + "/" + o.items[0].ID
	h := NewAssembly(c)
	first := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
	second := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
	first.Set("decision", "approve")
	second.Set("decision", "deny")
	// Both portal requests must reach the operator's answer boundary with the
	// same open read. Model the operator's status compare-and-set there.
	var mu sync.Mutex
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodPost && o.items[0].State != apiv1.AskStateOpen {
			return askResponse(http.StatusConflict, "{}"), nil
		}
		return o.trip(r)
	})}
	results := make(chan *httptest.ResponseRecorder, 2)
	for _, form := range []url.Values{first, second} {
		go func() { results <- decisionRequest(f, h, http.MethodPost, path+"/answer", form) }()
	}
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("both answers did not reach the operator concurrently")
		}
	}
	unblock()
	var one, two *httptest.ResponseRecorder
	for _, result := range []**httptest.ResponseRecorder{&one, &two} {
		select {
		case *result = <-results:
		case <-time.After(5 * time.Second):
			t.Fatal("concurrent answer did not finish")
		}
	}
	statuses := map[int]*httptest.ResponseRecorder{one.Code: one, two.Code: two}
	if len(o.answers) != 1 || statuses[http.StatusOK] == nil || statuses[http.StatusConflict] == nil ||
		strings.Contains(statuses[http.StatusConflict].Body.String(), "<button") {
		t.Fatalf("concurrent outcomes %d and %d, saved=%d", one.Code, two.Code, len(o.answers))
	}
	label := "Already denied"
	if *o.items[0].Answer.Approved {
		label = "Already approved"
	}
	assertFinishedDecision(t, statuses[http.StatusConflict], http.StatusConflict, label, o.items[0].Question)
	assertDecisionCopy(t, statuses[http.StatusConflict], http.StatusConflict, `href="`+path+`">Open the request again`)
	assertDecisionPolicy(t, statuses[http.StatusConflict], false)
}

func TestAskDecisionConcurrentDuplicateApproval(t *testing.T) {
	f, c, o, _ := asksFixture(t)
	o.items[0] = decisionApproval(f.now)
	path := AsksPath + "/" + o.items[0].ID
	h := NewAssembly(c)
	form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
	form.Set("decision", "approve")
	started, release := make(chan struct{}, 2), make(chan struct{})
	var mu sync.Mutex
	c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			started <- struct{}{}
			<-release
		}
		mu.Lock()
		defer mu.Unlock()
		return o.trip(r)
	})}
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	answers := make(chan *httptest.ResponseRecorder, 2)
	post := func() { answers <- decisionRequest(f, h, http.MethodPost, path+"/answer", form) }
	go post()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first approval did not reach the operator")
	}
	go post()
	select {
	case <-started:
		t.Fatal("duplicate approval reached the operator")
	case duplicate := <-answers:
		assertDecisionCopy(t, duplicate, http.StatusConflict, "Send Approve again")
	case <-time.After(5 * time.Second):
		t.Fatal("duplicate approval did not return")
	}
	unblock()
	select {
	case sent := <-answers:
		assertFinishedDecision(t, sent, http.StatusOK, "You approved this request", o.items[0].Question)
	case <-time.After(5 * time.Second):
		t.Fatal("first approval did not return")
	}
	if len(o.answers) != 1 {
		t.Fatalf("duplicate approval saved %d answers", len(o.answers))
	}
}

func TestAskDecisionConflictLinksBackWhenFreshReadFails(t *testing.T) {
	f, c, o, _ := asksFixture(t)
	o.items[0] = decisionApproval(f.now)
	path := AsksPath + "/" + o.items[0].ID
	sends := 0
	c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			sends++
			return askResponse(http.StatusConflict, "{}"), nil
		}
		if sends > 0 {
			return askResponse(http.StatusServiceUnavailable, "{}"), nil
		}
		return o.trip(r)
	})}
	h := NewAssembly(c)
	form := decisionForm(t, decisionRequest(f, h, http.MethodGet, path, nil))
	form.Set("decision", "deny")
	w := decisionRequest(f, h, http.MethodPost, path+"/answer", form)
	assertDecisionCopy(t, w, http.StatusConflict, `href="`+path+`">Open the request again`)
	if sends != 1 || strings.Contains(w.Body.String(), o.items[0].Question) || strings.Contains(w.Body.String(), "<form") {
		t.Fatal("conflict rendered a stale request or an answer form")
	}
}

func TestAskDecisionQuestionAndNextRequest(t *testing.T) {
	for _, option := range []string{"small", ""} {
		t.Run("option="+option, func(t *testing.T) {
			f, c, o, _ := asksFixture(t)
			ask := o.items[0]
			next := decisionApproval(f.now)
			next.ID, next.Question = "ask-aaaaaaaaaaaaaaaa", "Do the next synthetic check?"
			o.items = append(o.items, next)
			path := AsksPath + "/" + ask.ID
			h := NewAssembly(c)
			w := decisionRequest(f, h, http.MethodGet, path, nil)
			assertDecisionCopy(t, w, http.StatusOK, `<p class="kind">Question</p>`, "Choose an answer", "Small fixture", "Your answer", "Send answer")
			form := decisionForm(t, w)
			form.Set("optionId", option)
			if option == "" {
				form.Set("text", "Synthetic text only")
			}
			w = decisionRequest(f, h, http.MethodPost, path+"/answer", form)
			if w.Code != http.StatusOK || len(o.answers) != 1 || o.answers[0].OptionID != option || o.answers[0].Text != form.Get("text") || o.answers[0].Approved != nil {
				t.Fatal("question answer lost")
			}
			assertFinishedDecision(t, w, http.StatusOK, "You answered this request", ask.Question)
			assertDecisionCopy(t, w, http.StatusOK, `href="`+AsksPath+"/"+next.ID+`">Next request`)
			assertDecisionPolicy(t, w, true)
			if strings.Contains(w.Body.String(), next.Question) || strings.Contains(w.Body.String(), "Nothing else needs you.") {
				t.Fatal("receipt projected another request")
			}
			c.Asks.client = &http.Client{Transport: tripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == apiv1.PortalAsksPath {
					return askResponse(http.StatusServiceUnavailable, "{}"), nil
				}
				return o.trip(r)
			})}
			w = decisionRequest(f, h, http.MethodGet, path, nil)
			assertFinishedDecision(t, w, http.StatusOK, "Already answered", ask.Question)
			assertDecisionCopy(t, w, http.StatusOK, "Open requests")
			if strings.Contains(w.Body.String(), "Nothing else needs you.") || strings.Contains(w.Body.String(), "Next request") {
				t.Fatal("receipt claimed a queue state after the list read failed")
			}
		})
	}
}
