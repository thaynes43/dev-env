package session

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/protocol/webauthncbor"
	"github.com/go-webauthn/webauthn/protocol/webauthncose"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/web/portal"
)

type phoneDBFixture struct {
	admin *pgxpool.Pool
	store [2]phoneStore
	clock atomic.Int64
}

func (f *phoneDBFixture) now() time.Time { return time.UnixMicro(f.clock.Load()).UTC() }

func newPhoneDBFixture(t *testing.T) *phoneDBFixture {
	t.Helper()
	dsn := os.Getenv("PORTAL_TEST_DATABASE_URL")
	requireHostedProof(t, dsn == "", "disposable PostgreSQL not configured; no phone DB proof")
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme != "postgres" || u.Hostname() != "localhost" ||
		u.Path != "/dev_env_v2_portal" || u.Query().Get("sslmode") != "verify-full" {
		t.Fatal("phone database fixture requires the portal loopback TLS gate")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal("configure phone test database")
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, "CREATE ROLE dev_env_approval_private LOGIN PASSWORD 'synthetic-phone-test-only' NOINHERIT NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS"); err != nil {
		t.Fatal("create disposable phone role")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP ROLE dev_env_approval_private"); err != nil {
			t.Error("remove disposable phone role")
		}
	})
	if _, err := admin.Exec(ctx, "CREATE DATABASE dev_env_approval_private"); err != nil {
		t.Fatal("create disposable phone database")
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP DATABASE dev_env_approval_private WITH (FORCE)"); err != nil {
			t.Error("remove disposable phone database")
		}
	})
	u.Path = "/dev_env_approval_private"
	phoneAdmin, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal("open isolated phone database")
	}
	t.Cleanup(phoneAdmin.Close)
	if _, err := phoneAdmin.Exec(ctx, `REVOKE ALL ON DATABASE dev_env_approval_private FROM PUBLIC;
		GRANT CONNECT ON DATABASE dev_env_approval_private TO dev_env_approval_private;
		CREATE SCHEMA portal; REVOKE ALL ON SCHEMA public FROM PUBLIC;`); err != nil {
		t.Fatal("isolate phone schema")
	}
	for _, file := range []string{"001_sessions.sql", "002_phone_approvals.sql"} {
		migration, err := os.ReadFile(filepath.Join("migrations", file))
		if err != nil {
			t.Fatal("read disposable schema")
		}
		if _, err := phoneAdmin.Exec(ctx, string(migration)); err != nil {
			t.Fatal("apply disposable schema")
		}
	}
	if _, err := phoneAdmin.Exec(ctx, `GRANT USAGE ON SCHEMA portal TO dev_env_approval_private;
		GRANT SELECT, INSERT, DELETE ON portal.sessions,portal.approval_challenges TO dev_env_approval_private;
		GRANT SELECT, INSERT, UPDATE ON portal.approval_phones TO dev_env_approval_private;`); err != nil {
		t.Fatal("grant the disposable phone role's scoped table operations")
	}
	port, err := strconv.Atoi(u.Port())
	if u.Port() == "" {
		port, err = 5432, nil
	}
	if err != nil || port <= 0 || port > 65535 {
		t.Fatal("invalid disposable port")
	}
	ca, err := os.ReadFile(u.Query().Get("sslrootcert"))
	roots := x509.NewCertPool()
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		t.Fatal("invalid disposable CA")
	}
	f := &phoneDBFixture{admin: phoneAdmin}
	f.clock.Store(time.Now().UTC().UnixMicro())
	allowDir := t.TempDir()
	for i := range f.store {
		store := fixtureStore(t)
		store.now, store.timeout = f.now, 9*time.Second
		config, err := postgresPoolConfig("localhost", "dev_env_approval_private", "synthetic-phone-test-only", roots)
		if err != nil {
			t.Fatal("configure disposable phone replica")
		}
		config.ConnConfig.Port = uint16(port)
		config.ConnConfig.Database = "dev_env_approval_private"
		mainPoolConfig := config.Copy()
		mainPoolConfig.MaxConns = phoneWorkConnections + 1
		store.pool, err = pgxpool.NewWithConfig(ctx, mainPoolConfig)
		if err != nil || store.pool.Ping(ctx) != nil {
			t.Fatal("connect disposable phone replica")
		}
		t.Cleanup(store.Close)
		removalPool, err := pgxpool.NewWithConfig(ctx, config)
		if err != nil {
			t.Fatal("configure disposable removal pool")
		}
		t.Cleanup(removalPool.Close)
		key := base64.StdEncoding.EncodeToString(make([]byte, 32))
		f.store[i] = phoneStore{db: store, person: testPhonePerson, removalPool: removalPool,
			allow: newPhoneAllowFiles(allowDir, key, store.generation), cookies: newPhoneSessionCookies(key, store.generation, privatePhoneMode)}
	}
	return f
}

type phoneOperatorFixture struct {
	mu       sync.Mutex
	asks     map[string]apiv1.Ask
	reads    int
	writes   int
	onRead   func()
	onAnswer func() bool
	onNotice func(context.Context, time.Time) int
}

func (o *phoneOperatorFixture) phoneAdded(ctx context.Context, at time.Time) int {
	if o.onNotice != nil {
		return o.onNotice(ctx, at)
	}
	return http.StatusOK
}

func (o *phoneOperatorFixture) open(context.Context, string) (apiv1.AskList, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reads++
	var list apiv1.AskList
	list.Complete = true
	for _, ask := range o.asks {
		if ask.State == apiv1.AskStateOpen {
			list.Asks = append(list.Asks, ask)
		}
	}
	return list, nil
}

func (o *phoneOperatorFixture) readAsk(_ context.Context, id string) (apiv1.Ask, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.reads++
	if o.onRead != nil {
		o.onRead()
	}
	ask, ok := o.asks[id]
	if !ok {
		return apiv1.Ask{}, errPhoneAskUnknown
	}
	return ask, nil
}

func (o *phoneOperatorFixture) answer(_ context.Context, id string, answer apiv1.AskAnswerRequest) (*apiv1.Ask, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.writes++
	if o.onAnswer != nil && !o.onAnswer() {
		return nil, portal.ErrUnavailable
	}
	ask := o.asks[id]
	if ask.State != apiv1.AskStateOpen {
		return nil, apiv1.ErrAskNotOpen
	}
	ask.State = apiv1.AskStateAnswered
	ask.Answer = &apiv1.AskAnswer{
		Approved: answer.Approved, AnsweredBy: answer.Actor, AnsweredAt: time.Now().UTC(),
	}
	o.asks[id] = ask
	return &ask, nil
}

type phoneHTTPFixture struct {
	db       *phoneDBFixture
	provider *phoneProviderFixture
	operator *phoneOperatorFixture
	replica  [2]*phoneHTTP
	ask      apiv1.Ask
	path     string
	digest   string
}

func (db *phoneDBFixture) fixture(t *testing.T) phoneHTTPFixture {
	t.Helper()
	// The schema belongs to this disposable test. Resetting it keeps the cases
	// independent while still exercising the same two replica connection pools.
	if _, err := db.admin.Exec(context.Background(), "TRUNCATE portal.sessions, portal.approval_phones, portal.approval_challenges"); err != nil {
		t.Fatal("reset disposable phone fixture")
	}
	db.clock.Store(time.Now().UTC().UnixMicro())
	fake, provider := newPhoneProviderFixture(t, db.now)
	ask := decisionApproval(db.now())
	digest, err := askViewDigest(ask)
	if err != nil {
		t.Fatal("fixture view digest")
	}
	o := &phoneOperatorFixture{asks: map[string]apiv1.Ask{ask.ID: ask}}
	f := phoneHTTPFixture{db: db, provider: fake, operator: o, ask: ask, path: AsksPath + "/" + ask.ID, digest: digest}
	for i, store := range db.store {
		f.replica[i], err = newPhoneHTTP(store, provider, &TokenVerifier{issuer: testPhoneIssuer, clientID: provider.oauth.ClientID}, o, testPhoneOrigin)
		if err != nil {
			t.Fatal("construct phone server replica")
		}
	}
	return f
}

type syntheticPasskey struct {
	key    *ecdsa.PrivateKey
	credID []byte
	public []byte
}

func newSyntheticPasskey(t *testing.T) syntheticPasskey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal("generate disposable test authenticator")
	}
	public, err := key.PublicKey.Bytes()
	if err != nil || len(public) != 65 {
		t.Fatal("encode disposable P-256 public key")
	}
	id := sha256.Sum256(public)
	data, err := webauthncbor.Marshal(webauthncose.EC2PublicKeyData{
		PublicKeyData: webauthncose.PublicKeyData{KeyType: 2, Algorithm: -7}, Curve: 1,
		XCoord: public[1:33], YCoord: public[33:65],
	})
	if err != nil {
		t.Fatal("marshal disposable COSE public key")
	}
	return syntheticPasskey{key, id[:], data}
}

func (p syntheticPasskey) stored(t *testing.T) []byte {
	t.Helper()
	data, err := marshalPhoneCredential(&webauthn.Credential{
		ID: p.credID, PublicKey: p.public, AttestationType: "none",
		Flags: webauthn.NewCredentialFlags(protocol.FlagUserPresent | protocol.FlagUserVerified),
	})
	if err != nil {
		t.Fatal("store disposable public passkey")
	}
	return data
}

type phoneTestSession struct {
	phone Handle
	text  string
	csrf  string
}

func (f phoneHTTPFixture) addPhone(t *testing.T, passkey syntheticPasskey, created time.Time, refresh string) phoneTestSession {
	t.Helper()
	_, phone, err := randomHandle()
	if err != nil {
		t.Fatal("generate test phone ID")
	}
	store := f.db.store[0]
	record := phoneRecord{Credential: passkey.stored(t), Refresh: refresh, SetupAt: created}
	if err := f.replica[0].gate.enroll(context.Background(), phone, func(ctx context.Context, tx pgx.Tx) error {
		return store.addPhone(ctx, tx, phone, record)
	}); err != nil {
		t.Fatal("add disposable phone")
	}
	return f.addSession(t, f.db.store[0], phone, f.db.now())
}

func (f phoneHTTPFixture) addSession(t *testing.T, store phoneStore, id Handle, created time.Time) phoneTestSession {
	t.Helper()
	text, key, s, err := f.replica[0].preparePhoneSession(phoneAuthCookie, id)
	if err != nil {
		t.Fatal("generate disposable browser session")
	}
	s.Created = created
	if err := store.db.run(context.Background(), func(ctx context.Context, tx pgx.Tx) error {
		return store.putSession(ctx, tx, key, s, false)
	}); err != nil {
		t.Fatal("create disposable browser session")
	}
	return phoneTestSession{id, text, s.CSRF}
}

func phoneTestRequest(h http.Handler, method, path, cookieName string, auth phoneTestSession, origin string, body any) *httptest.ResponseRecorder {
	var content []byte
	if body != nil {
		content, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, testPhoneOrigin+path, bytes.NewReader(content))
	if auth.text != "" {
		r.AddCookie(&http.Cookie{Name: cookieName, Value: auth.text})
	}
	if method == http.MethodPost {
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set(phoneCSRFHeader, auth.csrf)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func phoneTestCallback(h http.Handler, path, browser, login string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, testPhoneOrigin+path, nil)
	r.Header.Set("Accept", "text/html")
	r.AddCookie(&http.Cookie{Name: phoneBrowserCookie, Value: browser})
	r.AddCookie(&http.Cookie{Name: phoneLoginCookie, Value: login})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func (f phoneHTTPFixture) tlsServers(t *testing.T) [2]*httptest.Server {
	t.Helper()
	var server [2]*httptest.Server
	for i := range server {
		server[i] = httptest.NewTLSServer(productionGate(f.replica[i], strings.TrimPrefix(testPhoneOrigin, "https://")))
		server[i].Client().Timeout = 12 * time.Second
		t.Cleanup(server[i].Close)
	}
	return server
}

func phoneTestTLS(server *httptest.Server, method, path string, auth phoneTestSession, body any) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	raw, err := json.Marshal(body)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return w
	}
	r, err := http.NewRequest(method, server.URL+path, bytes.NewReader(raw))
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return w
	}
	r.Host = strings.TrimPrefix(testPhoneOrigin, "https://")
	r.AddCookie(&http.Cookie{Name: phoneAuthCookie, Value: auth.text})
	r.Header.Set("Origin", testPhoneOrigin)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set(phoneCSRFHeader, auth.csrf)
	response, err := server.Client().Do(r)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return w
	}
	defer func() { _ = response.Body.Close() }()
	w.WriteHeader(response.StatusCode)
	_, _ = io.Copy(w.Body, io.LimitReader(response.Body, 64<<10))
	return w
}

func (f phoneHTTPFixture) deny(replica int, auth phoneTestSession) *httptest.ResponseRecorder {
	return phoneTestRequest(f.replica[replica], "POST", f.path+"/answer", phoneAuthCookie, auth, testPhoneOrigin,
		map[string]string{"decision": "deny", "digest": f.digest})
}

type phoneTestOptions struct {
	ID      string `json:"challenge"`
	Options struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
			User      struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"publicKey"`
	} `json:"options"`
}

func phoneOptions(t *testing.T, w *httptest.ResponseRecorder) phoneTestOptions {
	t.Helper()
	var options phoneTestOptions
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &options) != nil ||
		options.ID == "" || options.Options.PublicKey.Challenge == "" {
		t.Fatalf("ceremony did not start, status %d", w.Code)
	}
	return options
}

func (f phoneHTTPFixture) askChallenge(t *testing.T, auth phoneTestSession) phoneTestOptions {
	t.Helper()
	return phoneOptions(t, phoneTestRequest(f.replica[0], "POST", f.path+"/challenge", phoneAuthCookie, auth, testPhoneOrigin,
		map[string]string{"digest": f.digest}))
}

func (p syntheticPasskey) assertion(t *testing.T, phone Handle, challenge, origin, rp string, flags protocol.AuthenticatorFlags) json.RawMessage {
	t.Helper()
	data := phoneClientData(t, "webauthn.get", challenge, origin)
	auth := phoneAuthenticatorData(rp, flags)
	clientDigest := sha256.Sum256(data)
	digest := sha256.Sum256(append(bytes.Clone(auth), clientDigest[:]...))
	signed, err := ecdsa.SignASN1(rand.Reader, p.key, digest[:])
	if err != nil {
		t.Fatal("sign with disposable virtual authenticator")
	}
	return p.response(t, map[string]string{
		"clientDataJSON": phoneB64(data), "authenticatorData": phoneB64(auth),
		"signature": phoneB64(signed), "userHandle": phoneB64(phone[:]),
	})
}

func (p syntheticPasskey) registration(t *testing.T, challenge, origin string) json.RawMessage {
	t.Helper()
	auth := phoneAuthenticatorData(testPhoneRP, phoneUV|protocol.FlagAttestedCredentialData)
	auth = append(auth, make([]byte, 16)...)
	auth = binary.BigEndian.AppendUint16(auth, uint16(len(p.credID)))
	auth = append(auth, p.credID...)
	auth = append(auth, p.public...)
	obj, err := webauthncbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": auth})
	if err != nil {
		t.Fatal("marshal disposable none attestation")
	}
	return p.response(t, map[string]string{
		"clientDataJSON":    phoneB64(phoneClientData(t, "webauthn.create", challenge, origin)),
		"attestationObject": phoneB64(obj),
	})
}

func (p syntheticPasskey) response(t *testing.T, response map[string]string) json.RawMessage {
	t.Helper()
	id := phoneB64(p.credID)
	raw, err := json.Marshal(map[string]any{
		"id": id, "rawId": id, "type": "public-key", "response": response, "clientExtensionResults": map[string]any{},
	})
	if err != nil {
		t.Fatal("marshal test browser reply")
	}
	return raw
}

const phoneUV = protocol.FlagUserPresent | protocol.FlagUserVerified

func phoneClientData(t *testing.T, typ, challenge, origin string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": origin, "crossOrigin": false})
	if err != nil {
		t.Fatal("marshal test client data")
	}
	return raw
}

func phoneAuthenticatorData(rp string, flags protocol.AuthenticatorFlags) []byte {
	hash := sha256.Sum256([]byte(rp))
	data := append(hash[:], byte(flags))
	return binary.BigEndian.AppendUint32(data, 0)
}

func phoneB64(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func (f phoneHTTPFixture) assertRefused(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if response.Code < 400 || f.operator.writes != 0 || strings.Contains(response.Body.String(), "canary") {
		t.Fatalf("wanted fail-closed response and zero operator writes, got status=%d writes=%d", response.Code, f.operator.writes)
	}
}

func TestPhoneApprovalPostgres(t *testing.T) {
	db := newPhoneDBFixture(t)
	t.Run("session-record-and-current-identity", func(t *testing.T) { testPhoneGateRefusals(t, db) })
	t.Run("bound-signature-and-one-use", func(t *testing.T) { testPhoneSignatures(t, db) })
	t.Run("removal-across-replicas", func(t *testing.T) { testPhoneRemoval(t, db) })
	t.Run("unfinished-removal-retries", func(t *testing.T) { testPhoneRemovalRetry(t, db) })
	t.Run("same-token-serializes-and-rotation-persists", func(t *testing.T) { testPhoneTokenLock(t, db) })
	t.Run("setup-and-discoverable-opening", func(t *testing.T) { testPhoneEnrollment(t, db) })
	t.Run("answer-intent-and-final-authorization", func(t *testing.T) { testPhoneAnswerIntent(t, db) })
}

func testPhoneGateRefusals(t *testing.T, db *phoneDBFixture) {
	ctx := context.Background()
	for _, name := range []string{
		"unknown-session", "expired-session", "copied-phone", "copied-person", "copied-generation", "changed-record",
		"added-record", "day-30", "group-removed", "account-off", "wrong-subject", "duplicate-subject",
		"invalid-refresh", "provider-down", "provider-slow", "provider-oversized", "provider-wrong-type",
		"provider-redirect", "userinfo-redirect", "userinfo-down", "wrong-token-type",
	} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			setupAt := db.now()
			if name == "day-30" {
				setupAt = setupAt.Add(-phoneLifetime + time.Second)
			}
			auth := f.addPhone(t, newSyntheticPasskey(t), setupAt, testPhoneRefresh)
			h := f.replica[1]
			var sql string
			var args []any
			switch name {
			case "unknown-session":
				auth.text, _, _ = randomHandle()
			case "expired-session":
				auth = f.addSession(t, db.store[0], auth.phone, db.now().Add(-phoneSessionTTL))
			case "copied-phone", "added-record":
				_, target, _ := randomHandle()
				if name == "copied-phone" {
					sql = `INSERT INTO portal.approval_phones (phone_id,generation,expires_at,payload)
						SELECT $1,generation,expires_at,payload FROM portal.approval_phones WHERE phone_id=$2`
					args = []any{target[:], auth.phone[:]}
				} else {
					sql = `INSERT INTO portal.approval_phones (phone_id,generation,expires_at,payload)
						SELECT $1,generation,expires_at,decode(repeat('a1', 64),'hex') FROM portal.approval_phones WHERE phone_id=$2`
					args = []any{target[:], auth.phone[:]}
				}
				auth = f.addSession(t, db.store[0], target, db.now())
			case "copied-person":
				h.gate.store.person.Subject = "somebody-else"
				auth = f.addSession(t, h.gate.store, auth.phone, db.now())
			case "copied-generation":
				copy := *db.store[1].db
				copy.generation = strings.Repeat("n", 32)
				h.gate.store.db = &copy
				sql = "UPDATE portal.approval_phones SET generation=$1 WHERE phone_id=$2"
				args = []any{copy.generation, auth.phone[:]}
				auth = f.addSession(t, h.gate.store, auth.phone, db.now())
			case "changed-record":
				sql = "UPDATE portal.approval_phones SET payload=set_byte(payload,40,get_byte(payload,40)#1) WHERE phone_id=$1"
				args = []any{auth.phone[:]}
			case "day-30":
				db.clock.Add(time.Second.Microseconds())
				auth = f.addSession(t, db.store[0], auth.phone, db.now())
			case "group-removed":
				f.provider.infoMode = "no-group"
			case "account-off":
				f.provider.infoMode = "inactive"
			case "wrong-subject":
				f.provider.infoMode = "wrong-subject"
			case "duplicate-subject":
				f.provider.infoMode = "duplicate"
			case "userinfo-down", "userinfo-redirect":
				f.provider.infoMode = name
			case "invalid-refresh":
				f.provider.mode = "invalid-grant"
			case "wrong-token-type":
				f.provider.mode = name
			default:
				f.provider.mode = strings.TrimPrefix(name, "provider-")
				h.provider.client.Timeout = 65 * time.Millisecond
			}
			if sql != "" {
				if _, err := db.admin.Exec(ctx, sql, args...); err != nil {
					t.Fatal("set synthetic hostile database row")
				}
			}
			page := phoneTestRequest(h, "GET", f.path, phoneAuthCookie, auth, testPhoneOrigin, nil)
			answer := f.deny(1, auth)
			f.assertRefused(t, page)
			f.assertRefused(t, answer)
			for _, call := range f.provider.calls {
				if strings.HasSuffix(call, "/collect") {
					t.Fatalf("%s followed a provider redirect", name)
				}
			}

			if f.operator.reads != 0 {
				t.Fatalf("%s read the operator before authorization: %d", name, f.operator.reads)
			}
		})
	}
}

func testPhoneSignatures(t *testing.T, db *phoneDBFixture) {
	for _, name := range []string{
		"valid", "repeated-across-replicas", "late", "another-request", "another-digest", "another-decision",
		"borrowed-decision-proof", "another-session", "another-phone", "no-user-verification",
		"wrong-origin", "wrong-relying-party", "wrong-http-origin", "wrong-csrf", "wrong-challenge",
		"another-key", "signature-modified",
	} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			// This control also ensures a link preview never decides anything.
			if w := phoneTestRequest(f.replica[0], "GET", f.path, phoneAuthCookie, auth, testPhoneOrigin, nil); w.Code != http.StatusOK || f.operator.writes != 0 {
				t.Fatal("opening the request failed or recorded an answer")
			}
			ceremony := f.askChallenge(t, auth)
			challenge := ceremony.Options.PublicKey.Challenge
			origin, rp, flags := testPhoneOrigin, testPhoneRP, phoneUV
			path, digest, decision, postOrigin := f.path, f.digest, "approve", testPhoneOrigin
			switch name {
			case "late":
				db.clock.Add(phoneChallengeTTL.Microseconds())
			case "another-request":
				other := f.ask
				other.ID = "ask-0202020202020202"
				f.operator.asks[other.ID] = other
				digest, _ = askViewDigest(other)
				path = AsksPath + "/" + other.ID
			case "another-digest":
				other := f.ask
				other.Question = "Changed synthetic scope shown on the page"
				f.operator.asks[f.ask.ID] = other
				digest, _ = askViewDigest(other)
			case "another-decision":
				decision = "deny"
			case "borrowed-decision-proof":
				// A server-issued ceremony for a different decision must not
				// authorize approval, even with a valid signature.
				raw, _ := json.Marshal(ceremony.ID)
				id, _ := phoneHandle(raw)
				var saved phoneCeremony
				if err := db.store[0].takeChallenge(context.Background(), "approve", id, auth.phone, &saved); err != nil {
					t.Fatal("read synthetic ceremony")
				}
				saved.Binding.Decision = "deny"
				if err := db.store[0].putChallenge(context.Background(), "approve", id, auth.phone, saved, saved.Session.Expires); err != nil {
					t.Fatal("write synthetic ceremony with a different binding")
				}
			case "another-session":
				auth = f.addSession(t, db.store[1], auth.phone, db.now())
			case "another-phone":
				auth = f.addPhone(t, passkey, db.now(), "second-synthetic-grant")
			case "no-user-verification":
				flags = protocol.FlagUserPresent
			case "wrong-origin":
				origin = "https://other.approval.test:9443"
			case "wrong-relying-party":
				rp = "other.approval.test"
			case "wrong-http-origin":
				postOrigin = "https://other.approval.test:9443"
			case "wrong-csrf":
				auth.csrf = strings.Repeat("x", 43)
			case "wrong-challenge":
				challenge = strings.Repeat("x", 43)
			case "another-key":
				passkey = newSyntheticPasskey(t)
			}
			assertion := passkey.assertion(t, auth.phone, challenge, origin, rp, flags)
			if name == "signature-modified" {
				var object map[string]json.RawMessage
				var response map[string]string
				_ = json.Unmarshal(assertion, &object)
				_ = json.Unmarshal(object["response"], &response)
				response["signature"] = "dGFtcGVy"
				object["response"], _ = json.Marshal(response)
				assertion, _ = json.Marshal(object)
			}
			payload := map[string]any{"decision": decision, "digest": digest, "challenge": ceremony.ID, "credential": assertion}
			send := func(i int) *httptest.ResponseRecorder {
				return phoneTestRequest(f.replica[i], "POST", path+"/answer", phoneAuthCookie, auth, postOrigin, payload)
			}
			switch name {
			case "valid":
				if w := send(1); w.Code != http.StatusOK || f.operator.writes != 1 {
					t.Fatalf("valid signed approval refused: status=%d writes=%d", w.Code, f.operator.writes)
				}
				answer := f.operator.asks[f.ask.ID].Answer
				if answer == nil || answer.Approved == nil || !*answer.Approved ||
					answer.AnsweredBy.Issuer != testPhoneIssuer || answer.AnsweredBy.Subject != testPhoneSubject {
					t.Fatal("wrong approval or actor")
				}
			case "repeated-across-replicas":
				servers := f.tlsServers(t)
				start := make(chan struct{})
				done := make(chan int, 2)
				for i := range f.replica {
					go func() { <-start; done <- phoneTestTLS(servers[i], "POST", path+"/answer", auth, payload).Code }()
				}
				close(start)
				r1, r2 := <-done, <-done
				if f.operator.writes != 1 || min(r1, r2) != http.StatusOK || max(r1, r2) != http.StatusForbidden {
					t.Fatalf("one challenge produced %d sends, with statuses %d and %d", f.operator.writes, r1, r2)
				}
			default:
				f.assertRefused(t, send(1))
			}
		})
	}
}

func testPhoneRemoval(t *testing.T, db *phoneDBFixture) {
	for _, name := range []string{"between-page-and-answer", "provider-offline-while-marked", "restore-after-revocation"} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			ceremony := f.askChallenge(t, auth)
			assertion := passkey.assertion(t, auth.phone, ceremony.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV)
			var before []byte
			if err := db.admin.QueryRow(context.Background(), "SELECT payload FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]).Scan(&before); err != nil {
				t.Fatal("snapshot the disposable sealed record")
			}
			if name == "provider-offline-while-marked" {
				f.provider.mode = "down"
			}
			remove := func() *httptest.ResponseRecorder {
				return phoneTestRequest(f.replica[0], "POST", "/phone/remove", phoneAuthCookie, auth, testPhoneOrigin, map[string]string{})
			}
			w := remove()
			if name == "provider-offline-while-marked" {
				if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "removal-pending") {
					t.Fatal("removal with an unavailable provider was incorrectly confirmed")
				}
				f.provider.mode = ""
				// Authentik recovered and the grant still works. The local
				// mark must already deny a request on the other replica.
				before := len(f.provider.calls)
				f.assertRefused(t, f.deny(1, auth))
				if len(f.provider.calls) != before {
					t.Fatal("a marked phone reached the recovered provider")
				}
				w = remove()
			}
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "removed") {
				t.Fatalf("revocation proof not confirmed, status=%d", w.Code)
			}
			if name == "restore-after-revocation" {
				if _, err := db.admin.Exec(context.Background(), "UPDATE portal.approval_phones SET removed=false,revoked=false,payload=$2 WHERE phone_id=$1",
					auth.phone[:], before); err != nil {
					t.Fatal("restore the disposable phone snapshot")
				}
				if _, err := f.replica[1].provider.userInfo(context.Background(), testPhoneAccess); err != nil {
					t.Fatal("already-issued access must still work in this fixture")
				}
			}
			response := phoneTestRequest(f.replica[1], "POST", f.path+"/answer", phoneAuthCookie, auth, testPhoneOrigin,
				map[string]any{"decision": "approve", "digest": f.digest, "challenge": ceremony.ID, "credential": assertion})
			f.assertRefused(t, response)
		})
	}

	t.Run("mark-wins-during-refresh-and-revokes-the-rotation", func(t *testing.T) {
		f := db.fixture(t)
		servers := f.tlsServers(t)
		auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
		f.provider.replacement[testPhoneRefresh] = "synthetic-rotated-while-removing"
		var original []byte
		if err := db.admin.QueryRow(context.Background(), "SELECT payload FROM portal.approval_phones WHERE phone_id=$1",
			auth.phone[:]).Scan(&original); err != nil {
			t.Fatal("read the disposable pre-removal record")
		}
		started, release := make(chan struct{}), make(chan struct{})
		var first atomic.Bool
		f.provider.onRefresh = func(ctx context.Context, token string) {
			if token == testPhoneRefresh && first.CompareAndSwap(false, true) {
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
		}
		read, removed := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go func() {
			read <- phoneTestTLS(servers[0], "GET", f.path, auth, nil)
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("refresh never reached the disposable provider")
		}
		go func() {
			removed <- phoneTestTLS(servers[1], "POST", "/phone/remove", auth, map[string]string{})
		}()
		watch, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		for {
			var marked bool
			if err := db.admin.QueryRow(watch, "SELECT removed FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]).Scan(&marked); err != nil {
				close(release)
				<-read
				<-removed
				t.Fatal("removal could not commit while refresh held its token lock")
			}
			if marked {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		f.assertRefused(t, f.deny(1, auth))
		// Restore the original payload while the old refresh is still in
		// flight. Its replacement must be retained as a removed grant.
		_, restoreErr := db.admin.Exec(watch, "UPDATE portal.approval_phones SET removed=false,payload=$2 WHERE phone_id=$1",
			auth.phone[:], original)
		close(release)
		if restoreErr != nil {
			<-read
			<-removed
			t.Fatal("restore the old disposable phone record during its refresh")
		}
		f.assertRefused(t, <-read)
		if w := <-removed; w.Code != http.StatusOK || !f.provider.revoked["synthetic-rotated-while-removing"] {
			t.Fatal("removal failed to revoke the replacement from the in-flight refresh")
		}
		if f.operator.reads != 0 {
			t.Fatal("a request released data after the removal mark")
		}
	})
}

func testPhoneTokenLock(t *testing.T, db *phoneDBFixture) {
	t.Run("rotation-and-omission", func(t *testing.T) {
		f := db.fixture(t)
		servers := f.tlsServers(t)
		auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
		started, second, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls atomic.Int32
		f.provider.replacement[testPhoneRefresh] = "synthetic-fresh-rotation"
		f.provider.onRefresh = func(ctx context.Context, _ string) {
			switch calls.Add(1) {
			case 1:
				close(started)
				select {
				case <-release:
				case <-ctx.Done():
				}
			case 2:
				close(second)
			}
		}
		read := make(chan int, 2)
		fetch := func(replica int) {
			read <- phoneTestTLS(servers[replica], "GET", f.path, auth, nil).Code
		}
		go fetch(0)
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("refresh never reached the disposable provider")
		}
		go fetch(1)
		select {
		case <-second:
			close(release)
			<-read
			<-read
			t.Fatal("a second replica used a refresh token before the first committed its rotation")
		case <-time.After(100 * time.Millisecond):
		}
		close(release)
		firstCode, secondCode := <-read, <-read
		if firstCode != http.StatusOK || secondCode != http.StatusOK || len(f.provider.refreshes) != 2 ||
			f.provider.refreshes[0] != testPhoneRefresh || f.provider.refreshes[1] != "synthetic-fresh-rotation" ||
			f.operator.writes != 0 {
			t.Fatalf("refresh handoff across replicas failed, statuses %d and %d", firstCode, secondCode)
		}
		if w := phoneTestRequest(f.replica[0], "GET", f.path, phoneAuthCookie, auth, testPhoneOrigin, nil); w.Code != http.StatusOK ||
			f.provider.refreshes[2] != "synthetic-fresh-rotation" {
			t.Fatal("omitted replacement cleared the stored refresh token")
		}
	})
	t.Run("crosses-day-30-in-provider", func(t *testing.T) {
		f := db.fixture(t)
		start := db.now().Add(-phoneLifetime).Add(time.Second)
		auth := f.addPhone(t, newSyntheticPasskey(t), start, testPhoneRefresh)
		f.provider.replacement[testPhoneRefresh] = "synthetic-after-deadline"
		f.provider.onRefresh = func(context.Context, string) { db.clock.Add((2 * time.Second).Microseconds()) }
		f.assertRefused(t, f.deny(0, auth))
		if len(f.provider.calls) != 1 || f.operator.reads != 0 {
			t.Fatal("crossing the absolute deadline reached UserInfo or the operator")
		}
		err := db.store[1].db.run(context.Background(), func(ctx context.Context, tx pgx.Tx) error {
			record, err := db.store[1].getPhone(ctx, tx, auth.phone, false)
			if err != nil || record.SetupAt != start || record.Refresh != testPhoneRefresh {
				t.Error("day-30 refresh wrote a new token or moved the setup time")
			}
			return err
		})
		if err != nil {
			t.Fatal("read persisted phone after cutoff")
		}
	})
}

func testPhoneAnswerIntent(t *testing.T, db *phoneDBFixture) {
	t.Run("group-removed-after-read-before-dispatch", func(t *testing.T) {
		f := db.fixture(t)
		a := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
		f.operator.onRead = func() {
			f.provider.mu.Lock()
			f.provider.infoMode = "no-group"
			f.provider.mu.Unlock()
		}
		f.assertRefused(t, f.deny(1, a))
		if f.operator.reads != 1 {
			t.Fatal("test did not reach the protected read before checking again")
		}
	})
	t.Run("unclear-answer-accepts-only-an-identical-retry", func(t *testing.T) {
		f := db.fixture(t)
		p := newSyntheticPasskey(t)
		a := f.addPhone(t, p, db.now(), testPhoneRefresh)
		f.operator.onAnswer = func() bool { return false }
		if w := f.deny(0, a); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "unconfirmed") {
			t.Fatal("unclear operator outcome was not reported")
		}
		if w := f.deny(1, a); w.Code != http.StatusServiceUnavailable || f.operator.writes != 1 {
			t.Fatal("immediate retry caused another write")
		}
		db.clock.Add(phoneAnswerRetryDelay.Microseconds())
		options := f.askChallenge(t, a)
		raw := p.assertion(t, a.phone, options.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV)
		w := phoneTestRequest(f.replica[1], "POST", f.path+"/answer", phoneAuthCookie, a, testPhoneOrigin,
			map[string]any{"decision": "approve", "digest": f.digest, "challenge": options.ID, "credential": raw})
		if w.Code != http.StatusForbidden || f.operator.writes != 1 {
			t.Fatal("a changed decision retried an unconfirmed answer")
		}
		f.operator.onAnswer = nil
		if w = f.deny(1, a); w.Code != http.StatusOK || f.operator.writes != 2 {
			t.Fatal("identical retry did not record the answer")
		}
	})
}

func testPhoneEnrollment(t *testing.T, db *phoneDBFixture) {
	for _, name := range []string{"full-flow", "recent-authentication", "old-authentication", "future-authentication", "missing-authentication-time", "wrong-subject", "wrong-nonce",
		"setup-expired", "setup-abandoned", "invalid-registration", "fourth-phone", "session-write-failed", "restored-setup"} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			p := newSyntheticPasskey(t)
			if name == "full-flow" {
				assertAnonymousPhoneStartsLeaveNoRows(t, f)
			}
			cfg := VerifierConfig{Issuer: testPhoneIssuer, ClientID: f.replica[0].provider.oauth.ClientID, Algorithms: []string{oidc.ES256},
				Keys: &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&p.key.PublicKey}}, Now: db.now}
			v, err := NewTokenVerifier(cfg)
			if err != nil {
				t.Fatal("construct synthetic OIDC signature verifier")
			}
			f.replica[0].verifier, f.replica[1].verifier = v, v

			boot := phoneTestRequest(f.replica[0], "GET", "/auth/bootstrap", "", phoneTestSession{}, testPhoneOrigin, nil)
			browser := findCookie(t, boot, phoneBrowserCookie)
			var status map[string]string
			if err := json.Unmarshal(boot.Body.Bytes(), &status); err != nil || status["csrf"] == "" {
				t.Fatal("no browser CSRF token")
			}
			bootAuth := phoneTestSession{text: browser.Value, csrf: status["csrf"]}
			start := phoneTestRequest(f.replica[0], "POST", "/auth/login", phoneBrowserCookie, bootAuth, testPhoneOrigin, map[string]string{"return": f.path})
			login := findCookie(t, start, phoneLoginCookie)
			if err := json.Unmarshal(start.Body.Bytes(), &status); err != nil || start.Code != http.StatusOK {
				t.Fatal("no login URL")
			}
			location, err := url.Parse(status["authorizationURL"])
			if err != nil {
				t.Fatal("malformed login URL")
			}
			params := location.Query()
			authTime := db.now().Unix()
			switch name {
			case "recent-authentication":
				authTime = db.now().Add(-123 * time.Second).Unix()
			case "old-authentication":
				authTime = db.now().Add(-126 * time.Second).Unix()
			case "future-authentication":
				authTime = db.now().Add(time.Second).Unix()
			}
			claims := map[string]any{
				"iss": cfg.Issuer, "aud": cfg.ClientID, "sub": testPhoneSubject, "nonce": params.Get("nonce"),
				"iat": db.now().Unix(), "exp": db.now().Add(5 * time.Minute).Unix(), "auth_time": authTime,
			}
			switch name {
			case "missing-authentication-time":
				delete(claims, "auth_time")
			case "wrong-subject":
				claims["sub"] = "somebody-else"
			case "wrong-nonce":
				claims["nonce"] = strings.Repeat("x", 43)
			}
			f.provider.idToken = signedFixture(t, p.key, jose.ES256, claims)
			callback := phoneLoginCallback + "?" + url.Values{"code": {"synthetic-code"}, "state": {params.Get("state")}}.Encode()
			finish := phoneTestCallback(f.replica[1], callback, bootAuth.text, login.Value)
			switch name {
			case "old-authentication", "future-authentication", "missing-authentication-time", "wrong-subject", "wrong-nonce":
				f.assertRefused(t, finish)
				if name == "old-authentication" && (finish.Code != http.StatusForbidden ||
					!strings.Contains(finish.Body.String(), "Your Authentik sign-in is too old") ||
					!strings.Contains(finish.Body.String(), `href="`+f.path+`">Try again</a>`)) {
					t.Fatal("stale sign-in did not give the browser a way back to the exact request")
				}
				for _, cookie := range finish.Result().Cookies() {
					if cookie.Name == phoneSetupCookie {
						t.Fatal("failed or stale sign-in minted an enrollment session")
					}
				}
				if !f.provider.revoked[testPhoneRefresh] {
					t.Fatal("a failed callback left the exchanged setup grant live")
				}
				return
			}
			if finish.Code != http.StatusSeeOther || finish.Header().Get("Location") != "/phone/setup" {
				t.Fatalf("fresh full sign-in failed with status %d", finish.Code)
			}
			setup := findCookie(t, finish, phoneSetupCookie)
			if want := time.Unix(authTime, 0).Add(phoneSetupTTL); !setup.Expires.Equal(want) {
				t.Fatal("setup expiration was not anchored to the signed authentication time")
			}
			replay := phoneTestCallback(f.replica[0], callback, bootAuth.text, login.Value)
			f.assertRefused(t, replay)
			setupPage := phoneTestRequest(f.replica[0], "GET", "/phone/setup", phoneSetupCookie, phoneTestSession{text: setup.Value}, testPhoneOrigin, nil)
			status = nil
			if setupPage.Code != http.StatusOK || json.Unmarshal(setupPage.Body.Bytes(), &status) != nil || status["csrf"] == "" || status["return"] != f.path {
				t.Fatal("no setup CSRF token")
			}
			setupAuth := phoneTestSession{text: setup.Value, csrf: status["csrf"]}
			f.assertRefused(t, f.deny(0, setupAuth))
			setupHandle, _, _ := strings.Cut(setup.Value, ".")
			setupKey := sha256.Sum256([]byte(setupHandle))
			var setupExpiry time.Time
			var setupPayload []byte
			if err := db.admin.QueryRow(context.Background(),
				"SELECT expires_at,payload FROM portal.approval_challenges WHERE handle=$1", setupKey[:]).
				Scan(&setupExpiry, &setupPayload); err != nil {
				t.Fatal("snapshot the real pre-enrollment setup row")
			}

			if name == "setup-abandoned" {
				db.clock.Add(phoneSetupTTL.Microseconds())
				f.replica[0].gate.expireSetups(context.Background())
				f.replica[1].gate.expireSetups(context.Background())
				var winningRevokes int
				for _, token := range f.provider.revokes {
					if token == testPhoneRefresh {
						winningRevokes++
					}
				}
				if winningRevokes != 1 {
					t.Fatal("the two replicas did not reclaim the abandoned setup grant exactly once")
				}
				f.assertRefused(t, phoneTestRequest(f.replica[0], "GET", "/phone/setup", phoneSetupCookie, setupAuth, testPhoneOrigin, nil))
				return
			}

			if name == "setup-expired" {
				db.clock.Add((4 * time.Minute).Microseconds())
			}
			reg := phoneOptions(t, phoneTestRequest(f.replica[0], "POST", "/phone/setup/begin", phoneSetupCookie, setupAuth, testPhoneOrigin, nil))
			phoneID := reg.Options.PublicKey.User.ID
			registration := p.registration(t, reg.Options.PublicKey.Challenge, testPhoneOrigin)
			regBody := map[string]any{"challenge": reg.ID, "phone": phoneID, "credential": registration}
			if name == "fourth-phone" {
				// Another session can occupy the last slot after options were issued.
				for i := range 3 {
					f.addPhone(t, p, db.now(), "synthetic-prior-phone-"+strconv.Itoa(i))
				}
				full := phoneTestRequest(f.replica[0], "POST", "/phone/setup/begin", phoneSetupCookie, setupAuth, testPhoneOrigin, nil)
				if full.Code != http.StatusForbidden || !strings.Contains(full.Body.String(), "phone-limit") {
					t.Fatal("setup started a new passkey while all slots were occupied")
				}
			}
			if name == "invalid-registration" {
				regBody["credential"] = json.RawMessage("{}")
			}
			if name == "setup-expired" {
				db.clock.Add(time.Minute.Microseconds())
			}
			restoreSessionWrites := func() {}
			if name == "session-write-failed" {
				ctx := context.Background()
				if _, err := db.admin.Exec(ctx, "ALTER TABLE portal.sessions ADD CONSTRAINT disposable_write_refused CHECK (false) NOT VALID"); err != nil {
					t.Fatal("refuse disposable session writes")
				}
				restoreSessionWrites = func() {
					if _, err := db.admin.Exec(ctx, "ALTER TABLE portal.sessions DROP CONSTRAINT IF EXISTS disposable_write_refused"); err != nil {
						t.Error("restore disposable session writes")
					}
				}
				t.Cleanup(restoreSessionWrites)
			}
			registered := phoneTestRequest(f.replica[1], "POST", "/phone/setup/finish", phoneSetupCookie, setupAuth, testPhoneOrigin, regBody)
			switch name {
			case "setup-expired":
				f.assertRefused(t, registered)
				f.replica[0].gate.expireSetups(context.Background())
				if !f.provider.revoked[testPhoneRefresh] {
					t.Fatal("the expired setup grant survived cleanup")
				}
				return
			case "invalid-registration", "fourth-phone", "session-write-failed":
				f.assertRefused(t, registered)
				if f.provider.revoked[testPhoneRefresh] {
					t.Fatal("a retryable enrollment revoked the setup grant")
				}
				if name == "fourth-phone" {
					if _, err := db.admin.Exec(context.Background(), "DELETE FROM portal.approval_phones"); err != nil {
						t.Fatal("free the disposable enrollment slots")
					}
				}
				restoreSessionWrites()
				var phoneRows int
				if err := db.admin.QueryRow(context.Background(), "SELECT count(*) FROM portal.approval_phones").Scan(&phoneRows); err != nil || phoneRows != 0 {
					t.Fatal("failed enrollment left a phone row")
				}
				regBody["credential"] = registration
				f.assertRefused(t, phoneTestRequest(f.replica[0], "POST", "/phone/setup/finish", phoneSetupCookie, setupAuth, testPhoneOrigin, regBody))
				fresh := phoneOptions(t, phoneTestRequest(f.replica[1], "POST", "/phone/setup/begin", phoneSetupCookie, setupAuth, testPhoneOrigin, nil))
				retry := phoneTestRequest(f.replica[0], "POST", "/phone/setup/finish", phoneSetupCookie, setupAuth, testPhoneOrigin, map[string]any{
					"challenge": fresh.ID, "phone": fresh.Options.PublicKey.User.ID,
					"credential": p.registration(t, fresh.Options.PublicKey.Challenge, testPhoneOrigin),
				})
				if retry.Code != http.StatusOK {
					t.Fatalf("fresh registration with the same setup session returned %d", retry.Code)
				}
				return
			}
			if registered.Code != http.StatusOK || json.Unmarshal(registered.Body.Bytes(), &status) != nil || status["return"] != f.path {
				t.Fatalf("valid enrollment or return to the selected Ask failed with status %d", registered.Code)
			}
			first := findCookie(t, registered, phoneAuthCookie)
			if first.MaxAge > int(phoneSessionTTL/time.Second) || !first.Secure || !first.HttpOnly || first.Path != "/" {
				t.Fatal("approval cookie did not have the expected lifetime and flags")
			}
			f.assertRefused(t, phoneTestRequest(f.replica[0], "POST", "/phone/setup/finish", phoneSetupCookie, setupAuth, testPhoneOrigin, regBody))

			if name == "restored-setup" {
				ctx := context.Background()
				if _, err := db.admin.Exec(ctx,
					"INSERT INTO portal.approval_challenges (handle,generation,expires_at,payload) VALUES ($1,$2,$3,$4)",
					setupKey[:], db.store[0].db.generation, setupExpiry, setupPayload); err != nil {
					t.Fatal("restore the consumed setup row before expiry")
				}
				reg := phoneOptions(t, phoneTestRequest(f.replica[0], "POST", "/phone/setup/begin", phoneSetupCookie, setupAuth, testPhoneOrigin, nil))
				replayed := phoneTestRequest(f.replica[0], "POST", "/phone/setup/finish", phoneSetupCookie, setupAuth, testPhoneOrigin, map[string]any{
					"challenge": reg.ID, "phone": reg.Options.PublicKey.User.ID,
					"credential": newSyntheticPasskey(t).registration(t, reg.Options.PublicKey.Challenge, testPhoneOrigin),
				})
				var phones int
				if err := db.admin.QueryRow(ctx, "SELECT count(*) FROM portal.approval_phones").Scan(&phones); err != nil ||
					replayed.Code != http.StatusForbidden || phones != 1 || f.provider.revoked[testPhoneRefresh] {
					t.Fatalf("restored setup returned %d with %d enrolled phones, want 403 and one phone with its grant intact", replayed.Code, phones)
				}
				return
			}

			// The cold opening path uses only the browser CSRF and a
			// discoverable assertion. No old session or Authentik login cookie.
			open := phoneOptions(t, phoneTestRequest(f.replica[0], "POST", "/phone/open/begin", phoneBrowserCookie, bootAuth, testPhoneOrigin, nil))
			userID := json.RawMessage(strconv.Quote(phoneID))
			id, ok := phoneHandle(userID)
			if !ok {
				t.Fatal("registration did not return a phone handle")
			}
			openBody := map[string]any{
				"challenge":  open.ID,
				"credential": p.assertion(t, id, open.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV),
			}
			opened := phoneTestRequest(f.replica[1], "POST", "/phone/open/finish", phoneBrowserCookie, bootAuth, testPhoneOrigin, openBody)
			if opened.Code != http.StatusOK {
				t.Fatalf("valid discoverable login refused with status %d", opened.Code)
			}
			second := findCookie(t, opened, phoneAuthCookie)
			if second.Value == first.Value {
				t.Fatal("discoverable login reused the prior session")
			}
			f.assertRefused(t, phoneTestRequest(f.replica[0], "POST", "/phone/open/finish", phoneBrowserCookie, bootAuth, testPhoneOrigin, openBody))
			db.clock.Add(phoneSetupTTL.Microseconds())
			if _, err := db.admin.Exec(context.Background(),
				"INSERT INTO portal.approval_challenges (handle,generation,expires_at,payload) VALUES ($1,$2,$3,$4)",
				setupKey[:], db.store[0].db.generation, setupExpiry, setupPayload); err != nil {
				t.Fatal("restore the consumed setup row")
			}
			f.replica[1].gate.expireSetups(context.Background())
			if f.provider.revoked[testPhoneRefresh] {
				t.Fatal("setup cleanup revoked a successfully enrolled phone")
			}
			for _, replica := range f.replica {
				if w := phoneTestRequest(replica, "GET", f.path, phoneAuthCookie, phoneTestSession{text: second.Value}, testPhoneOrigin, nil); w.Code != http.StatusOK || f.operator.writes != 0 {
					t.Fatal("fresh phone session could not read the selected ask after setup cleanup")
				}
			}
			status = nil
			if json.Unmarshal(opened.Body.Bytes(), &status) != nil || status["csrf"] == "" {
				t.Fatal("opening did not return its session CSRF token")
			}
			auth := phoneTestSession{phone: id, text: second.Value, csrf: status["csrf"]}
			approved := phoneTestRequest(f.replica[1], "POST", f.path+"/answer", phoneAuthCookie, auth, testPhoneOrigin, f.signedApproval(t, p, auth))
			if approved.Code != http.StatusOK || f.operator.writes != 1 {
				t.Fatalf("valid phone approval returned %d with %d operator writes", approved.Code, f.operator.writes)
			}
		})
	}
}

func TestPhoneLegacySetupRetainsRotatedGrantAfterEnrollmentFailure(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	ctx := context.Background()
	text, key, setup, err := f.replica[0].preparePhoneSession(phoneSetupCookie, Handle{})
	if err != nil {
		t.Fatal("prepare the legacy setup session")
	}
	setup.Created, setup.Refresh = db.now(), testPhoneRefresh
	if err := db.store[0].db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		purpose, ttl := phoneSessionPurpose(true)
		expiry := setup.Created.Add(ttl)
		data, err := db.store[0].db.encrypt(db.store[0].row(purpose, key, Handle{}, expiry, false), setup)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "INSERT INTO portal.sessions (handle,generation,version,expires_at,payload) VALUES ($1,$2,1,$3,$4)",
			key[:], db.store[0].db.generation, expiry, data)
		return err
	}); err != nil {
		t.Fatal("seal a legacy setup session in its original table")
	}
	browser := phoneTestSession{text: text, csrf: setup.CSRF}
	passkey := newSyntheticPasskey(t)
	registration := func(i int) map[string]any {
		begin := phoneOptions(t, phoneTestRequest(f.replica[i], "POST", "/phone/setup/begin", phoneSetupCookie, browser, testPhoneOrigin, nil))
		return map[string]any{"challenge": begin.ID, "phone": begin.Options.PublicKey.User.ID,
			"credential": passkey.registration(t, begin.Options.PublicKey.Challenge, testPhoneOrigin)}
	}
	finish := func(i int, proof map[string]any) *httptest.ResponseRecorder {
		return phoneTestRequest(f.replica[i], "POST", "/phone/setup/finish", phoneSetupCookie, browser, testPhoneOrigin, proof)
	}
	const replacement = "synthetic-upgraded-setup-token"
	f.provider.replacement[testPhoneRefresh] = replacement
	f.provider.infoMode = "no-group"
	first := registration(0)
	commits := 0
	db.store[1].db.beforeCommit = func(context.Context) error {
		commits++
		if commits == 3 {
			// Session lookup and challenge consumption already committed.
			return portal.ErrUnavailable
		}
		return nil
	}
	f.assertRefused(t, finish(1, first))
	db.store[1].db.beforeCommit = nil
	if commits != 4 || len(f.provider.refreshes) != 1 {
		t.Fatal("recovering the legacy setup write did not preserve the first exchange")
	}
	var saved phoneSession
	if err := db.store[0].db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		saved, err = db.store[0].session(ctx, tx, key, true, false)
		return err
	}); err != nil || saved.Refresh != replacement || saved.Created != setup.Created {
		t.Fatal("failed enrollment did not preserve the upgraded setup grant and deadline")
	}
	f.provider.infoMode = ""
	f.assertRefused(t, finish(0, first))
	if w := finish(0, registration(1)); w.Code != http.StatusOK || f.provider.revoked[replacement] {
		t.Fatalf("retry with the rotated setup grant returned %d", w.Code)
	}
}

func testPhoneRemovalRetry(t *testing.T, db *phoneDBFixture) {
	for _, name := range []string{"deleted-tombstone", "rolled-back-tombstone", "other-replica-recovers-tombstone"} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
			var old []byte
			var expiry time.Time
			ctx := context.Background()
			if err := db.admin.QueryRow(ctx, "SELECT payload,expires_at FROM portal.approval_phones WHERE phone_id=$1",
				auth.phone[:]).Scan(&old, &expiry); err != nil {
				t.Fatal("take the disposable pre-removal snapshot")
			}
			f.provider.mode = "down"
			remove := phoneTestRequest(f.replica[0], "POST", "/phone/remove", phoneAuthCookie, auth, testPhoneOrigin, map[string]string{})
			if remove.Code != http.StatusServiceUnavailable || !strings.Contains(remove.Body.String(), "removal-pending") {
				t.Fatal("test did not start an unfinished removal")
			}
			switch name {
			case "deleted-tombstone":
				if _, err := db.admin.Exec(ctx, "DELETE FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]); err != nil {
					t.Fatal("delete the disposable tombstone")
				}
			case "rolled-back-tombstone":
				if _, err := db.admin.Exec(ctx, "UPDATE portal.approval_phones SET removed=false,payload=$2 WHERE phone_id=$1", auth.phone[:], old); err != nil {
					t.Fatal("undo the disposable tombstone")
				}
			}
			f.provider.mode = ""
			replica := 0
			if name == "rolled-back-tombstone" {
				// The server that took the removal still refuses it before
				// Authentik has seen the retry.
				f.assertRefused(t, f.deny(0, auth))
				// The other replica neither marked nor remembers this phone.
				// The absent allow file must refuse it before a refresh can
				// rotate the restored grant to a token the remover never saw.
				f.provider.replacement[testPhoneRefresh] = "synthetic-rollback-rotation"
				before := len(f.provider.refreshes)
				f.assertRefused(t, f.deny(1, auth))
				if len(f.provider.refreshes) != before {
					t.Fatal("restored phone rotated its grant on the other replica")
				}
			}
			if name == "other-replica-recovers-tombstone" {
				replica = 1
			}
			f.replica[replica].gate.retryPhoneRemovals(ctx, Handle{}, make(map[Handle]phoneRemovalAttempt))
			if !f.provider.revoked[testPhoneRefresh] {
				t.Fatal("background retry did not revoke the grant on recovery")
			}
			if name == "deleted-tombstone" {
				if _, err := db.admin.Exec(ctx,
					"INSERT INTO portal.approval_phones (phone_id,generation,expires_at,payload) VALUES ($1,$2,$3,$4)",
					auth.phone[:], db.store[0].db.generation, expiry, old); err != nil {
					t.Fatal("restore the old sealed disposable phone after retry")
				}
			} else {
				var marked, revoked bool
				if err := db.admin.QueryRow(ctx, "SELECT removed,revoked FROM portal.approval_phones WHERE phone_id=$1",
					auth.phone[:]).Scan(&marked, &revoked); err != nil || !marked || !revoked {
					t.Fatal("the retry did not durably finish the marked removal")
				}
			}
			f.assertRefused(t, f.deny(1, auth))
		})
	}
}
