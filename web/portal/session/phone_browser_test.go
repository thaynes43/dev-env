package session

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const phoneBrowserClient = "synthetic-browser-client"
const phoneBrowserSecret = "synthetic-browser-only"
const phoneBrowserAuthorize = "/application/o/authorize/"

type phoneBrowserIdentity struct {
	mu             sync.Mutex
	origin, issuer string
	signer         jose.Signer
	keys           jose.JSONWebKeySet
	nonces         map[string]string
	revoked        map[string]bool
	serial, logins int
	down           bool
	failExchange   bool
	refuseLogin    bool
}

func (p *phoneBrowserIdentity) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down {
		phoneJSON(w, http.StatusServiceUnavailable, struct{}{})
		return
	}
	switch r.URL.Path {
	case phoneBrowserAuthorize:
		query := r.URL.Query()
		if query.Get("redirect_uri") != p.origin+phoneLoginCallback || query.Get("client_id") != phoneBrowserClient ||
			query.Has("prompt") || query.Get("code_challenge_method") != "S256" ||
			!strings.Contains(query.Get("scope"), "offline_access") || query.Get("max_age") != "120" {
			http.Error(w, "Invalid fixture authorization request", http.StatusBadRequest)
			return
		}
		p.logins++
		if p.refuseLogin {
			p.refuseLogin = false
			result := url.Values{"error": {"access_denied"}, "error_description": {"synthetic-provider-refusal"}, "state": {query.Get("state")}}
			http.Redirect(w, r, p.origin+phoneLoginCallback+"?"+result.Encode(), http.StatusSeeOther)
			return
		}
		p.serial++
		code := "synthetic-code-" + strconv.Itoa(p.serial)
		p.nonces[code] = query.Get("nonce")
		header := url.Values{"code": {code}, "state": {query.Get("state")}}
		http.Redirect(w, r, p.origin+phoneLoginCallback+"?"+header.Encode(), http.StatusSeeOther)
	case "/application/o/approval-private/jwks/":
		phoneJSON(w, http.StatusOK, p.keys)
	case authentikTokenPath:
		p.token(w, r)
	case "/application/o/userinfo/":
		if r.Header.Get("Authorization") != "Bearer "+testPhoneAccess {
			phoneJSON(w, http.StatusUnauthorized, struct{}{})
			return
		}
		phoneJSON(w, http.StatusOK, map[string]any{
			"sub": testPhoneSubject, "preferred_username": "synthetic-owner",
			"portal_is_active": true, "portal_is_admin": true,
		})
	case "/application/o/revoke/":
		if !p.client(r) {
			phoneJSON(w, http.StatusUnauthorized, struct{}{})
			return
		}
		p.revoked[r.PostForm.Get("token")] = true
		phoneJSON(w, http.StatusOK, struct{}{})
	case "/if/admin/":
		_, _ = io.WriteString(w, "Synthetic Authentik admin screen")
	default:
		http.NotFound(w, r)
	}
}

func (*phoneBrowserIdentity) client(r *http.Request) bool {
	return r.Method == http.MethodPost && r.ParseForm() == nil &&
		r.PostForm.Get("client_id") == phoneBrowserClient && r.PostForm.Get("client_secret") == phoneBrowserSecret
}

func (p *phoneBrowserIdentity) token(w http.ResponseWriter, r *http.Request) {
	if !p.client(r) {
		phoneJSON(w, http.StatusUnauthorized, struct{}{})
		return
	}
	response := map[string]any{"token_type": "Bearer", "expires_in": 300, "access_token": testPhoneAccess}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		if p.failExchange {
			p.failExchange = false
			phoneJSON(w, http.StatusServiceUnavailable, struct{}{})
			return
		}
		code := r.PostForm.Get("code")
		nonce := p.nonces[code]
		if nonce == "" || len(r.PostForm.Get("code_verifier")) != 43 || r.PostForm.Get("redirect_uri") != p.origin+phoneLoginCallback {
			phoneJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
		delete(p.nonces, code)
		now := time.Now().UTC()
		claims, _ := json.Marshal(map[string]any{
			"iss": p.issuer, "aud": phoneBrowserClient, "sub": testPhoneSubject,
			"nonce": nonce, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(), "auth_time": now.Unix(),
		})
		signed, err := p.signer.Sign(claims)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		compact, err := signed.CompactSerialize()
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		response["id_token"], response["refresh_token"] = compact, "refresh-"+code
	case "refresh_token":
		refresh := r.PostForm.Get("refresh_token")
		if p.revoked[refresh] || !strings.HasPrefix(refresh, "refresh-synthetic-code-") {
			phoneJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
			return
		}
	default:
		phoneJSON(w, http.StatusBadRequest, struct{}{})
		return
	}
	phoneJSON(w, http.StatusOK, response)
}

type phoneBrowserOperator struct {
	mu           sync.Mutex
	asks         map[string]apiv1.Ask
	writes       map[string]int
	fail         map[string]bool
	reads        int
	token        string
	noticeStatus int
}

func (o *phoneBrowserOperator) serve(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+o.token {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.Method == http.MethodPost && r.URL.Path == apiv1.PortalPhoneAddedPath {
		status := o.noticeStatus
		if status == 0 {
			status = http.StatusOK
		}
		w.WriteHeader(status)
		return
	}
	if r.Method == http.MethodGet {
		o.reads++
		if r.URL.Path == apiv1.PortalAsksPath {
			page := apiv1.AskList{Asks: []apiv1.Ask{}, Complete: true}
			for _, ask := range o.asks {
				if ask.EffectiveState(time.Now()) == apiv1.AskStateOpen {
					page.Asks = append(page.Asks, ask)
				}
			}
			sort.Slice(page.Asks, func(i, j int) bool { return page.Asks[i].ID < page.Asks[j].ID })
			phoneJSON(w, http.StatusOK, page)
			return
		}
	}
	path, _ := strings.CutPrefix(r.URL.Path, apiv1.PortalAsksPath+"/")
	id, answer := strings.CutSuffix(path, apiv1.AskAnswerSuffix)
	ask, exists := o.asks[id]
	switch {
	case !exists:
		http.NotFound(w, r)
	case r.Method == http.MethodGet && !answer:
		phoneJSON(w, http.StatusOK, ask)
	case r.Method == http.MethodPost && answer:
		o.writes[id]++
		var request apiv1.AskAnswerRequest
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.ValidateForAt(ask, time.Now()) != nil {
			phoneJSON(w, http.StatusConflict, struct{}{})
			return
		}
		if o.fail[id] {
			delete(o.fail, id)
			phoneJSON(w, http.StatusServiceUnavailable, struct{}{})
			return
		}
		ask.State = apiv1.AskStateAnswered
		ask.Answer = &apiv1.AskAnswer{Approved: request.Approved, AnsweredAt: time.Now().UTC(), AnsweredBy: request.Actor}
		o.asks[id] = ask
		phoneJSON(w, http.StatusOK, ask)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

type phoneBrowserCase struct {
	Path, Title string
}

func TestPhoneBrowser(t *testing.T) {
	shots := os.Getenv("PHONE_BROWSER_SHOTS")
	if os.Getenv("PHONE_BROWSER_ENGINE") == "both" {
		requireHostedProof(t, shots == "", "set PHONE_BROWSER_SHOTS to run the disposable Playwright walk")
	} else if shots == "" {
		t.Skip("set PHONE_BROWSER_SHOTS to run the disposable Playwright walk")
	}
	if !filepath.IsAbs(shots) {
		t.Fatal("PHONE_BROWSER_SHOTS must be an absolute path")
	}
	db := newPhoneDBFixture(t)
	appListener := phoneBrowserListener(t)
	appHost, identityHost, operatorHost := "app.approval.test", "identity.approval.test", "operator.approval.test"
	appOrigin := phoneBrowserOrigin(appHost, appListener.Addr())
	provider, providerCA := phoneBrowserTLS(t, identityHost)
	operator, operatorCA := phoneBrowserTLS(t, operatorHost)
	issuer := phoneBrowserOrigin(identityHost, provider.Listener.Addr()) + "/application/o/approval-private/"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, &jose.SignerOptions{
		ExtraHeaders: map[jose.HeaderKey]any{"kid": "browser-fixture"},
	})
	if err != nil {
		t.Fatal(err)
	}
	identity := &phoneBrowserIdentity{
		origin: appOrigin, issuer: issuer, signer: signer,
		keys: jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "browser-fixture", Algorithm: "RS256", Use: "sig"}}},
	}
	provider.Config.Handler = http.HandlerFunc(identity.serve)
	provider.StartTLS()
	operatorToken := fixtureOperatorToken(apiv1.TokenAudience, time.Now().Add(time.Hour))
	ops := &phoneBrowserOperator{token: operatorToken}
	operator.Config.Handler = http.HandlerFunc(ops.serve)
	operator.StartTLS()

	root := t.TempDir()
	appCert, appKey := selfSigned(t, appHost)
	dsn, err := url.Parse(os.Getenv("PORTAL_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal("invalid synthetic database DSN")
	}
	ca, err := os.ReadFile(dsn.Query().Get("sslrootcert"))
	if err != nil {
		t.Fatal("read synthetic database CA")
	}
	port := 5432
	if dsn.Port() != "" {
		port, err = strconv.Atoi(dsn.Port())
		if err != nil {
			t.Fatal("invalid synthetic database port")
		}
	}
	config, err := json.Marshal(phoneRuntimeConfig{
		Origin: appOrigin, Issuer: issuer, OperatorOrigin: phoneBrowserOrigin(operatorHost, operator.Listener.Addr()),
		ClientID: phoneBrowserClient, Subject: testPhoneSubject, DatabasePort: port,
	})
	if err != nil {
		t.Fatal(err)
	}
	for path, value := range map[string][]byte{
		"config.json": config, "tls.crt": appCert, "tls.key": appKey, "issuer-ca.crt": providerCA, "operator-ca.crt": operatorCA,
		"db-ca.crt": ca, "oidc-secret": []byte(phoneBrowserSecret), "operator-token": []byte(operatorToken),
		"db-password": []byte("synthetic-phone-test-only"), "phone-generation": []byte(strings.Repeat("b", 32)),
		"phone-key": []byte(base64.StdEncoding.EncodeToString(make([]byte, 32))),
	} {
		if err := os.WriteFile(filepath.Join(root, path), value, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(filepath.Dir(root), phoneAllowMount), 0700); err != nil {
		t.Fatal("create disposable browser allow directory")
	}
	runtime, err := loadPhoneRuntime(context.Background(), privatePhoneMode, root, filepath.Join(t.TempDir(), "no-installed-portal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.store.Close)
	t.Cleanup(runtime.phone.gate.store.removalPool.Close)
	var clock, readClock, frozenReadClock atomic.Int64
	runtime.store.now = func() time.Time { return time.Now().Add(time.Duration(clock.Load())) }
	runtime.store.admissionNow = func(now time.Time) time.Time {
		if frozen := frozenReadClock.Load(); frozen != 0 {
			now = time.Unix(0, frozen)
		}
		return now.Add(time.Duration(readClock.Load()))
	}
	app := &http.Server{Handler: runtime.handler, ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)}
	t.Cleanup(func() { _ = app.Close() })
	go func() { _ = app.Serve(tls.NewListener(appListener, runtime.tls)) }()

	cases := make(map[string]phoneBrowserCase)
	for i, name := range []string{"open", "approve", "deny", "cancel", "answered", "change", "lost", "double",
		"withdrawn", "expired", "no-script", "retry", "shift", "long", "stale-deny", "limited", "pending-link"} {
		cases[name] = phoneBrowserCase{
			Path:  fmt.Sprintf("%s/ask-%016x", AsksPath, i+1),
			Title: "Run the " + name + " check on sample files?",
		}
	}
	long := cases["long"]
	text := strings.Repeat("Please approve this read-only check of the sample files. ", 20)
	long.Title = text[:apiv1.AskQuestionMaxRunes-1] + "?"
	cases["long"] = long
	control := &phoneBrowserControl{
		db: db, identity: identity, operator: ops, store: runtime.phone.gate.store, cases: cases,
		loginExchanges: runtime.phone.loginExchanges,
		clock:          &clock, readClock: &readClock, frozenReadClock: &frozenReadClock,
		layoutCredential: newSyntheticPasskey(t).stored(t),
		extraCredentials: [2]json.RawMessage{newSyntheticPasskey(t).stored(t), newSyntheticPasskey(t).stored(t)},
	}
	destinations := map[string]string{
		strings.TrimPrefix(appOrigin, "https://"):                                                  appListener.Addr().String(),
		strings.TrimPrefix(phoneBrowserOrigin(identityHost, provider.Listener.Addr()), "https://"): provider.Listener.Addr().String(),
	}
	controlServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			phoneBrowserTunnel(w, destinations[r.Host])
			return
		}
		control.serve(w, r)
	}))
	t.Cleanup(controlServer.Close)
	manifest, err := json.Marshal(map[string]any{
		"origin": appOrigin, "control": controlServer.URL, "rpId": appHost, "cases": cases,
		"list": AsksPath, "settings": phoneSettingsPath, "sessionCookie": phoneAuthCookie,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, "node", "../phone_approval_browser.cjs", string(manifest), shots)
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "KUBERNETES_") && !strings.HasPrefix(entry, "KUBECONFIG=") {
			command.Env = append(command.Env, entry)
		}
	}
	out, err := command.CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatalf("disposable browser walk failed: %v", err)
	}
}

func phoneBrowserListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func phoneBrowserOrigin(host string, addr net.Addr) string {
	return "https://" + net.JoinHostPort(host, strconv.Itoa(addr.(*net.TCPAddr).Port))
}

func phoneBrowserTLS(t *testing.T, host string) (*httptest.Server, []byte) {
	t.Helper()
	cert, ca := mintNamed(t, host)
	server := &httptest.Server{
		Listener: phoneBrowserListener(t),
		TLS:      &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}},
		Config:   &http.Server{ReadHeaderTimeout: 5 * time.Second, ErrorLog: log.New(io.Discard, "", 0)},
	}
	t.Cleanup(server.Close)
	return server, ca
}

func phoneBrowserTunnel(w http.ResponseWriter, destination string) {
	if destination == "" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	upstream, err := net.DialTimeout("tcp4", destination, time.Second)
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = upstream.Close() }()
	controller := http.NewResponseController(w)
	client, buffer, err := controller.Hijack()
	if err != nil {
		return
	}
	defer func() { _ = client.Close() }()
	if _, err := buffer.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || buffer.Flush() != nil {
		return
	}
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(upstream, buffer)
		_ = upstream.(*net.TCPConn).CloseWrite()
		close(done)
	}()
	_, _ = io.Copy(client, upstream)
	_ = client.Close()
	<-done
}

type phoneBrowserControl struct {
	db               *phoneDBFixture
	identity         *phoneBrowserIdentity
	operator         *phoneBrowserOperator
	store            phoneStore
	cases            map[string]phoneBrowserCase
	loginExchanges   chan struct{}
	clock            *atomic.Int64
	readClock        *atomic.Int64
	frozenReadClock  *atomic.Int64
	layoutCredential json.RawMessage
	extraCredentials [2]json.RawMessage
}

func (c *phoneBrowserControl) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	o, p := c.operator, c.identity
	o.mu.Lock()
	defer o.mu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	id := strings.TrimPrefix(c.cases[r.URL.Query().Get("case")].Path, AsksPath+"/")
	switch r.URL.Path {
	case "/snapshot":
		total := 0
		for _, writes := range o.writes {
			total += writes
		}
		phoneJSON(w, http.StatusOK, map[string]any{"writes": o.writes[id], "totalWrites": total, "reads": o.reads, "logins": p.logins})
		return
	case "/reset":
		c.clock.Store(0)
		c.readClock.Store(0)
		c.frozenReadClock.Store(0)
		if _, err := c.db.admin.Exec(r.Context(), "TRUNCATE portal.sessions, portal.approval_phones, portal.approval_challenges"); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		o.asks, o.writes, o.fail, o.reads = make(map[string]apiv1.Ask), make(map[string]int), make(map[string]bool), 0
		o.noticeStatus = 0
		p.nonces, p.revoked, p.down, p.logins = make(map[string]string), make(map[string]bool), false, 0
		p.failExchange, p.refuseLogin = false, false
		for name, item := range c.cases {
			now := time.Now().UTC()
			if name == "expired" {
				now = now.Add(-24 * time.Hour)
			}
			ask := decisionApproval(now)
			ask.ID, ask.Question = strings.TrimPrefix(item.Path, AsksPath+"/"), item.Title
			ask.Context.SessionName, ask.Scope.Target = "sample-agent", "Sample files"
			ask.Context.WorkPackage = 424242
			if name == "withdrawn" {
				ask.State = apiv1.AskStateWithdrawn
			}
			o.asks[ask.ID] = ask
		}
	case "/outage":
		p.down = r.URL.Query().Get("on") == "1"
	case "/fail-exchange":
		p.failExchange = true
	case "/refuse-authorization":
		p.refuseLogin = true
	case "/login-exchanges":
		// The walk holds capacity before starting sign-in and releases it
		// after the callback has returned 429.
		slots := c.loginExchanges
		hold := r.URL.Query().Get("hold") == "1"
		if hold && len(slots) == 0 {
			for range cap(slots) {
				slots <- struct{}{}
			}
		} else if !hold && len(slots) == cap(slots) {
			for range cap(slots) {
				<-slots
			}
		} else {
			w.WriteHeader(http.StatusConflict)
			return
		}
	case "/phone-notice-status":
		status, err := strconv.Atoi(r.URL.Query().Get("status"))
		if err != nil || (status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		o.noticeStatus = status
	case "/fail-write":
		o.fail[id] = true
	case "/changed":
		ask := o.asks[id]
		ask.Scope.Target = "A different sample folder"
		o.asks[id] = ask
	case "/answered":
		ask := o.asks[id]
		denied := false
		ask.State = apiv1.AskStateAnswered
		ask.Answer = &apiv1.AskAnswer{
			Approved: &denied, AnsweredAt: time.Now().UTC(),
			AnsweredBy: apiv1.AskActor{Issuer: "https://another.example.test", Subject: "another-person"},
		}
		o.asks[id] = ask
	case "/layout-session":
		session, err := c.layoutSession(r.Context(), c.layoutCredential, 0)
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		phoneJSON(w, http.StatusOK, map[string]string{"session": session})
		return
	case "/seed-two-phones":
		for i, credential := range c.extraCredentials {
			if _, err := c.layoutSession(r.Context(), credential, time.Duration(i+1)*24*time.Hour); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
	case "/advance-clock":
		switch r.URL.Query().Get("past") {
		case "challenge":
			c.clock.Store(int64(phoneChallengeTTL + time.Second))
		case "session":
			c.clock.Store(int64(phoneSessionTTL + time.Second))
		case "":
			c.clock.Store(0)
		default:
			w.WriteHeader(http.StatusBadRequest)
			return
		}
	case "/advance-read-window":
		c.readClock.Add(int64(phoneReadBurst * phoneReadInterval))
	case "/freeze-read-window":
		if r.URL.Query().Get("on") == "1" {
			c.frozenReadClock.Store(time.Now().UnixNano())
		} else {
			c.frozenReadClock.Store(0)
		}
	case "/past-30-days":
		if err := c.expirePhone(r.Context()); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	default:
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *phoneBrowserControl) expirePhone(ctx context.Context) error {
	return c.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var raw []byte
		if err := tx.QueryRow(ctx, "SELECT phone_id FROM portal.approval_phones WHERE NOT removed AND generation=$1", c.store.db.generation).Scan(&raw); err != nil {
			return err
		}
		if len(raw) != len(Handle{}) {
			return errors.New("invalid fixture phone handle")
		}
		id := Handle(raw)
		phone, err := c.store.getPhone(ctx, tx, id, true)
		if err != nil {
			return err
		}
		phone.SetupAt = phone.SetupAt.Add(-phoneLifetime - time.Minute)
		expiry, sealed, err := c.store.encodePhone(id, phone)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE portal.approval_phones SET expires_at=$2,payload=$3 WHERE phone_id=$1", raw, expiry, sealed)
		return err
	})
}

// WebKit checks layout with a disposable session seeded on the server.
// Chromium separately proves the actual registration and assertion flow.
func (c *phoneBrowserControl) layoutSession(ctx context.Context, credential json.RawMessage, age time.Duration) (string, error) {
	text, sessionKey, err := c.store.cookies.newHandle(phoneAuthCookie)
	if err != nil {
		return "", err
	}
	_, phone, err := randomHandle()
	if err != nil {
		return "", err
	}
	csrf, _, err := randomHandle()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	err = (phoneGate{store: c.store, work: make(chan struct{}, phoneWorkConnections)}).enroll(ctx, phone, func(ctx context.Context, tx pgx.Tx) error {
		record := phoneRecord{
			Credential: credential, Refresh: "refresh-synthetic-code-layout-" + phoneHandleText(phone), SetupAt: now.Add(-age),
		}
		if err := c.store.addPhone(ctx, tx, phone, record); err != nil {
			return err
		}
		return c.store.putSession(ctx, tx, sessionKey, phoneSession{Created: now, Phone: phone, CSRF: csrf}, false)
	})
	return text, err
}
