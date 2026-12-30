package session

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

func TestPhonePagesPrivateHeadersAndExactRoutes(t *testing.T) {
	f, provider := newPhoneProviderFixture(t, fixtureStore(t).now)
	ask := decisionApproval(provider.now())
	ops := &phoneOperatorFixture{asks: map[string]apiv1.Ask{ask.ID: ask}}
	h, err := newPhoneHTTP(phoneStore{db: fixtureStore(t), person: testPhonePerson, removalPool: &pgxpool.Pool{}, allow: newPhoneAllowFiles(t.TempDir(), "synthetic", "")}, provider,
		&TokenVerifier{issuer: testPhoneIssuer, clientID: provider.oauth.ClientID}, ops, testPhoneOrigin)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := url.Parse(testPhoneOrigin)
	if err != nil {
		t.Fatal(err)
	}
	private := productionGate(h, origin.Host)
	path := AsksPath + "/" + ask.ID
	request := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, testPhoneOrigin+path, nil)
		r.Header.Set("Accept", "text/html,application/xhtml+xml,*/*;q=0.8")
		private.ServeHTTP(w, r)
		return w
	}
	for _, target := range []string{path, AsksPath} {
		w := request(http.MethodGet, target)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/html") ||
			!strings.Contains(w.Body.String(), "Open with Face ID") ||
			!strings.Contains(w.Body.String(), `data-return="`+target+`"`) {
			t.Fatalf("cold page %s returned %d or lost its exact path", target, w.Code)
		}
		for _, secret := range []string{ask.Question, ask.Scope.Target, ask.Scope.Action, `id="answer"`, `<ul class="request-list">`} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatalf("cold page disclosed %q", secret)
			}
		}
		if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Vary") != "Accept" ||
			w.Header().Get("Referrer-Policy") != "same-origin" || w.Header().Get("X-Content-Type-Options") != "nosniff" ||
			w.Header().Get("X-Frame-Options") != "DENY" {
			t.Fatal("missing private page headers")
		}
		policy := w.Header().Get("Content-Security-Policy")
		for _, required := range []string{"default-src 'none'", "script-src 'self'", "style-src 'sha256-", "connect-src 'self'",
			"form-action 'self'", "worker-src 'none'", "frame-ancestors 'none'", "base-uri 'none'"} {
			if !strings.Contains(policy, required) {
				t.Errorf("missing CSP directive %q", required)
			}
		}
		if strings.Contains(policy, "unsafe-") || strings.Count(w.Body.String(), "<script") != 1 ||
			!strings.Contains(w.Body.String(), `<script src="/phone/app.js" defer></script>`) {
			t.Fatal("expected exactly one local script and no unsafe policy")
		}
	}
	if ops.reads != 0 || ops.writes != 0 || len(f.calls) != 0 {
		t.Fatal("cold page contacted an upstream service")
	}

	for _, failure := range []string{"/phone/setup", phoneLoginCallback + "?code=synthetic-code&state=synthetic-state"} {
		w := request(http.MethodGet, failure)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `href="`+AsksPath+`">Open requests</a>`) {
			t.Errorf("unrecoverable sign-in or setup did not offer the list, status %d", w.Code)
		}
		if failure != "/phone/setup" && (w.Header().Get("Referrer-Policy") != "no-referrer" || strings.Contains(w.Body.String(), "synthetic-code")) {
			t.Fatal("callback data can be disclosed by the error page")
		}
	}

	assets := map[string]string{
		portal.PhoneScript: "text/javascript", portal.PhoneManifest: "application/manifest+json",
		portal.PhoneIcon: "image/png", portal.PhoneLargeIcon: "image/png",
	}
	for path, media := range assets {
		w := request(http.MethodGet, path)
		if w.Code != http.StatusOK || !strings.HasPrefix(w.Header().Get("Content-Type"), media) || w.Body.Len() == 0 {
			t.Errorf("asset %s returned %d or the wrong media type", path, w.Code)
		}
		for _, suffix := range []string{"/", "?", "?x=1", ".backup"} {
			if w := request(http.MethodGet, path+suffix); w.Code != http.StatusNotFound {
				t.Errorf("asset alias %s%s returned %d", path, suffix, w.Code)
			}
		}
		if w := request(http.MethodPost, path); w.Code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s returned %d", path, w.Code)
		}
	}
	var manifest struct {
		StartURL string `json:"start_url"`
		Display  string `json:"display"`
	}
	if json.Unmarshal(request(http.MethodGet, portal.PhoneManifest).Body.Bytes(), &manifest) != nil ||
		manifest.StartURL != AsksPath || manifest.Display != "standalone" {
		t.Fatal("manifest does not start at the private list")
	}
	for _, bad := range []string{path + "/", path + "?next=1", path + "/answer", "/phone/",
		"/phone/this/", "/phone/service-worker.js", "/phone/icon-192%2epng", "/portal/"} {
		w := request(http.MethodGet, bad)
		if bad == path+apiv1.AskAnswerSuffix && w.Code == http.StatusMethodNotAllowed {
			continue
		}
		if w.Code != http.StatusNotFound {
			t.Errorf("unexpected page alias %s, status %d", bad, w.Code)
		}
	}

	installed, err := LoadProduction(writeRuntimeDir(t, "SYNTHETIC-PASSWORD-CANARY"))
	if err != nil {
		t.Fatal(err)
	}
	defer installed.Close()
	for _, privatePath := range []string{portal.PhoneScript, portal.PhoneManifest, portal.PhoneIcon, portal.PhoneLargeIcon,
		phoneSettingsPath, "/phone/setup", "/phone/open/begin"} {
		r := portalRequest(http.MethodGet, privatePath, "")
		r.Header.Set("Accept", "text/html")
		w := httptest.NewRecorder()
		installed.Handler.ServeHTTP(w, r)
		if w.Code < http.StatusBadRequest || strings.Contains(w.Body.String(), "Open with Face ID") ||
			strings.Contains(w.Body.String(), portal.PhoneScript) || len(w.Result().Cookies()) != 0 {
			t.Errorf("installed portal exposed %s", privatePath)
		}
	}
}

func TestPhonePagesKeepOnlyExactReturn(t *testing.T) {
	path := AsksPath + "/ask-0123456789abcdef"
	for _, target := range []string{AsksPath, path} {
		if phoneReturnPath(target) != target {
			t.Errorf("return target %s changed", target)
		}
	}
	for _, target := range []string{path + "#here", path + "?", path + "/answer", path + "?x=1",
		AsksPath + "?cursor=next", path + "/", "//approval.test" + path, "https://approval.test" + path,
		AsksPath + "/%61sk-0123456789abcdef", "/sessions"} {
		if phoneReturnPath(target) != AsksPath {
			t.Errorf("unsafe or inexact return target accepted: %s", target)
		}
	}
}

func TestPhonePagesDenyWithoutScriptPostgres(t *testing.T) {
	f := newPhoneDBFixture(t).fixture(t)
	auth := f.addPhone(t, newSyntheticPasskey(t), f.db.now(), testPhoneRefresh)
	h := f.replica[0]
	get := httptest.NewRequest(http.MethodGet, testPhoneOrigin+f.path, nil)
	get.Header.Set("Accept", "text/html")
	get.AddCookie(&http.Cookie{Name: phoneAuthCookie, Value: auth.text})
	page := httptest.NewRecorder()
	h.ServeHTTP(page, get)
	form := url.Values{"decision": {"deny"}}
	for _, name := range []string{"csrf", "digest"} {
		input := regexp.MustCompile(`name="` + name + `" value="([A-Za-z0-9_-]+)"`).FindStringSubmatch(page.Body.String())
		if page.Code != http.StatusOK || len(input) != 2 {
			t.Fatal("live page did not include the fallback form")
		}
		form.Set(name, input[1])
	}
	post := func(origin string, input url.Values) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, testPhoneOrigin+f.path+apiv1.AskAnswerSuffix, strings.NewReader(input.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.Header.Set("Origin", origin)
		r.AddCookie(&http.Cookie{Name: phoneAuthCookie, Value: auth.text})
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := post("https://wrong.test", form); w.Code != http.StatusForbidden || f.operator.writes != 0 {
		t.Fatal("cross-origin fallback submitted an answer")
	}
	form.Set("decision", "approve")
	if w := post(testPhoneOrigin, form); w.Code != http.StatusForbidden || f.operator.writes != 0 {
		t.Fatal("form approved without user verification")
	}
	form.Set("decision", "deny")
	expectedCSRF := form.Get("csrf")
	form.Set("csrf", strings.Repeat("x", 43))
	if w := post(testPhoneOrigin, form); w.Code != http.StatusForbidden || f.operator.writes != 0 {
		t.Fatal("form accepted a mismatched token")
	}
	form.Set("csrf", expectedCSRF)
	for range 2 {
		w := post(testPhoneOrigin, form)
		if w.Code != http.StatusOK || f.operator.writes != 1 ||
			!strings.Contains(w.Body.String(), "Denied. Your answer is saved.") ||
			!strings.Contains(w.Body.String(), "You can close this page.") || strings.Contains(w.Body.String(), `id="approve"`) {
			t.Fatalf("Deny did not produce one recorded receipt, status %d, writes %d", w.Code, f.operator.writes)
		}
	}
}

func TestPhonePagesNoticeAfterCommittedSetupPostgres(t *testing.T) {
	f := newPhoneDBFixture(t).fixture(t)
	h := f.replica[0]
	created := h.now()
	setupText, err := h.newSession(t.Context(), phoneSession{
		Created: created, Refresh: testPhoneRefresh, ReturnTarget: f.path,
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	setup := phoneTestSession{text: setupText}
	w := phoneTestRequest(h, http.MethodGet, "/phone/setup", phoneSetupCookie, setup, testPhoneOrigin, nil)
	var status map[string]string
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &status) != nil || status["return"] != f.path || status["csrf"] == "" {
		t.Fatal("setup fixture lost its exact return")
	}
	setup.csrf = status["csrf"]
	ready := phoneOptions(t, phoneTestRequest(h, http.MethodPost, "/phone/setup/begin", phoneSetupCookie, setup, testPhoneOrigin, nil))
	id, ok := phoneHandle(json.RawMessage(strconv.Quote(ready.Options.PublicKey.User.ID)))
	if !ok {
		t.Fatal("setup did not return a phone handle")
	}
	notices := make(chan struct{}, 2)
	release := make(chan struct{})
	finished := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	h.setupNotice = func(ctx context.Context, notice phoneSetupNotice) {
		if notice.Person != testPhonePerson || !notice.At.Equal(created) {
			t.Error("setup notice has the wrong account or time")
		}
		err := f.replica[1].gate.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
			phone, err := f.replica[1].gate.store.getPhone(ctx, tx, id, false)
			if err == nil && (!phone.active(f.db.now()) || phone.Label != "iPhone, Safari") {
				t.Error("the committed phone was inactive or its sealed label was incorrect")
			}
			return err
		})
		if err != nil {
			t.Error("notice arrived before a separate replica could read the committed phone")
		}
		notices <- struct{}{}
		<-release
		close(finished)
	}
	body := map[string]any{
		"challenge": ready.ID, "phone": ready.Options.PublicKey.User.ID,
		"credential": newSyntheticPasskey(t).registration(t, ready.Options.PublicKey.Challenge, testPhoneOrigin),
		"label":      " iPhone,   Saf\x00ari\u202e ",
	}
	post := func(auth phoneTestSession) *httptest.ResponseRecorder {
		return phoneTestRequest(h, http.MethodPost, "/phone/setup/finish", phoneSetupCookie, auth, testPhoneOrigin, body)
	}
	bad := setup
	bad.csrf = strings.Repeat("x", 43)
	if w := post(bad); w.Code != http.StatusForbidden || len(notices) != 0 {
		t.Fatal("refused setup emitted a notice")
	}
	reply := make(chan *httptest.ResponseRecorder, 1)
	go func() { reply <- post(setup) }()
	select {
	case w := <-reply:
		if w.Code != http.StatusOK {
			t.Fatalf("committed setup returned %d", w.Code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the setup notice held up the response")
	}
	select {
	case <-notices:
	case <-time.After(3 * time.Second):
		t.Fatal("committed setup did not emit a notice")
	}
	unblock()
	<-finished
	if w := post(setup); w.Code != http.StatusForbidden || len(notices) != 0 {
		t.Fatal("replayed setup emitted a second notice")
	}
}

func TestCleanPhoneLabel(t *testing.T) {
	for input, want := range map[string]string{
		" iPhone,   Safari\n\u202e ": "iPhone, Safari",
		"\u202f Café <script> ":      "Caf script",
		strings.Repeat("a", 200):     strings.Repeat("a", 40),
		" , -- \x00\u202e ":          "",
	} {
		if got := cleanPhoneLabel(input); got != want {
			t.Errorf("cleanPhoneLabel(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestPhonePagesRefusesDuplicateEnrollmentWithoutEndingSetup(t *testing.T) {
	f := newPhoneDBFixture(t).fixture(t)
	h := f.replica[0]
	passkey := newSyntheticPasskey(t)
	f.addPhone(t, passkey, h.now(), "synthetic-existing-phone-grant")
	setup := phoneSession{Created: h.now(), Refresh: testPhoneRefresh, SetupAccess: testPhoneAccess, ReturnTarget: f.path}
	text, err := h.newSession(t.Context(), setup, true)
	if err != nil {
		t.Fatal(err)
	}
	browser := phoneTestSession{text: text}
	status := phoneTestRequest(h, "GET", "/phone/setup", phoneSetupCookie, browser, testPhoneOrigin, nil)
	var result map[string]string
	if json.Unmarshal(status.Body.Bytes(), &result) != nil || result["csrf"] == "" {
		t.Fatal("setup did not return a CSRF token")
	}
	browser.csrf = result["csrf"]
	begin := phoneOptions(t, phoneTestRequest(h, "POST", "/phone/setup/begin", phoneSetupCookie, browser, testPhoneOrigin, nil))
	duplicate := map[string]any{
		"challenge": begin.ID, "phone": begin.Options.PublicKey.User.ID,
		"credential": passkey.registration(t, begin.Options.PublicKey.Challenge, testPhoneOrigin),
	}
	w := phoneTestRequest(f.replica[1], "POST", "/phone/setup/finish", phoneSetupCookie, browser, testPhoneOrigin, duplicate)
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "already-set-up") || len(w.Result().Cookies()) != 0 {
		t.Fatalf("duplicate credential was not refused, status %d", w.Code)
	}
	w = phoneTestRequest(f.replica[1], "GET", "/phone/setup", phoneSetupCookie, browser, testPhoneOrigin, nil)
	if w.Code != http.StatusOK || f.provider.revoked[testPhoneRefresh] || f.operator.writes != 0 {
		t.Fatal("duplicate enrollment ended setup or sent an answer")
	}
}

func TestPhonePagesLoginStoresExactListOrRequestPostgres(t *testing.T) {
	f := newPhoneDBFixture(t).fixture(t)
	h := f.replica[0]
	w := phoneTestRequest(h, http.MethodGet, "/auth/bootstrap", "", phoneTestSession{}, testPhoneOrigin, nil)
	browser := findCookie(t, w, phoneBrowserCookie)
	var bootstrap map[string]string
	if json.Unmarshal(w.Body.Bytes(), &bootstrap) != nil || bootstrap["csrf"] == "" {
		t.Fatal("open bootstrap refused")
	}
	auth := phoneTestSession{text: browser.Value, csrf: bootstrap["csrf"]}
	for _, target := range []string{AsksPath, f.path, f.path + "?next=other", AsksPath + "?cursor=page", f.path + "/answer",
		"https://outside.test" + f.path, "/phone/setup"} {
		w := phoneTestRequest(h, http.MethodPost, "/auth/login", phoneBrowserCookie, auth, testPhoneOrigin, map[string]string{"return": target})
		if target != AsksPath && target != f.path {
			if w.Code != http.StatusForbidden {
				t.Errorf("inexact target %s returned %d", target, w.Code)
			}
			continue
		}
		loginCookie := findCookie(t, w, phoneLoginCookie)
		r := httptest.NewRequest(http.MethodGet, testPhoneOrigin+phoneLoginCallback, nil)
		r.AddCookie(browser)
		id, err := requestHandle(r, phoneBrowserCookie)
		if err != nil {
			t.Fatal(err)
		}
		var login Login
		if _, err := h.gate.store.openClientChallenge("login", id, loginCookie.Value, &login); err != nil ||
			w.Code != http.StatusOK || login.ReturnTarget != target {
			t.Fatalf("exact target %s was not stored", target)
		}
	}
}

func TestPhonePagesReloadKeepsPendingAnswerPostgres(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, test := range []struct {
		name, retry, unavailable string
		approved                 bool
	}{
		{"approve", "Send Approve again", "Send Deny again", true},
		{"deny", "Send Deny again", "Send Approve again", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := db.fixture(t)
			h := f.replica[0]
			auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
			request := apiv1.AskAnswerRequest{Approved: &test.approved, Actor: apiv1.AskActor{
				Issuer: testPhonePerson.Issuer, Subject: testPhonePerson.Subject,
			}}
			if err := h.gate.store.db.run(t.Context(), func(ctx context.Context, tx pgx.Tx) error {
				_, err := h.gate.store.reserveAnswer(ctx, tx, f.ask, f.digest, request)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, testPhoneOrigin+f.path, nil)
			r.Header.Set("Accept", "text/html")
			r.AddCookie(&http.Cookie{Name: phoneAuthCookie, Value: auth.text})
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			body := w.Body.String()
			if w.Code != http.StatusOK || !strings.Contains(body, "Answer not confirmed") ||
				!strings.Contains(body, test.retry) || strings.Contains(body, test.unavailable) ||
				strings.Contains(body, `class="footer"`) || f.operator.writes != 0 {
				t.Fatalf("reload lost its only safe retry, status %d, writes %d", w.Code, f.operator.writes)
			}
			if test.approved {
				deny := url.Values{"decision": {"deny"}, "csrf": {auth.csrf}, "digest": {f.digest}}
				r := httptest.NewRequest(http.MethodPost, testPhoneOrigin+f.path+apiv1.AskAnswerSuffix, strings.NewReader(deny.Encode()))
				r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				r.Header.Set("Origin", testPhoneOrigin)
				r.AddCookie(&http.Cookie{Name: phoneAuthCookie, Value: auth.text})
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != http.StatusConflict || f.operator.writes != 0 ||
					!strings.Contains(html.UnescapeString(w.Body.String()), phoneApprovePendingMessage) {
					t.Fatalf("plain Deny lost the pending Approve explanation, status %d", w.Code)
				}
			}
		})
	}
}

func TestPhonePagesOAuthErrorUsesOnlyVerifiedReturnPostgres(t *testing.T) {
	f := newPhoneDBFixture(t).fixture(t)
	h := f.replica[0]
	for _, test := range []struct{ match, bound bool }{{false, true}, {true, false}, {true, true}} {
		browser, browserKey, err := randomHandle()
		if err != nil {
			t.Fatal(err)
		}
		login := Login{
			State: strings.Repeat("s", 43), ExpiresAt: f.db.now().Add(phoneSetupTTL), ReturnTarget: f.path,
		}
		text, err := h.gate.store.sealClientChallenge("login", browserKey, login.ExpiresAt, login)
		if err != nil {
			t.Fatal(err)
		}
		state := strings.Repeat("x", 43)
		if test.match {
			state = login.State
		}
		query := url.Values{"error": {"access_denied"}, "error_description": {"synthetic callback error"}, "state": {state}}
		r := httptest.NewRequest(http.MethodGet, testPhoneOrigin+phoneLoginCallback+"?"+query.Encode(), nil)
		r.Header.Set("Accept", "text/html")
		r.AddCookie(&http.Cookie{Name: phoneLoginCookie, Value: text})
		if test.bound {
			r.AddCookie(&http.Cookie{Name: phoneBrowserCookie, Value: browser})
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != http.StatusForbidden || w.Header().Get("Referrer-Policy") != "no-referrer" ||
			!strings.Contains(html.UnescapeString(body), "Sign-in didn't finish. Open the request link again and sign in.") ||
			strings.Contains(body, "Check your connection") ||
			strings.Contains(body, "synthetic callback error") ||
			strings.Contains(body, `href="`+f.path+`">Try again</a>`) != (test.match && test.bound) {
			t.Fatalf("OAuth failure handled incorrectly for matching state=%t, bound browser=%t, status=%d", test.match, test.bound, w.Code)
		}
	}
	if len(f.provider.calls) != 0 || f.operator.reads != 0 || f.operator.writes != 0 {
		t.Fatal("an OAuth error contacted the identity provider or operator")
	}
}
