package session

import (
	"context"
	"crypto"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"golang.org/x/time/rate"

	"github.com/thaynes43/dev-env/web/portal"
)

func TestPhoneOpeningRequiresASealedOneUseProof(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, name := range []string{"changed", "expired", "other-browser", "other-kind", "bad-signature", "two-replicas"} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			browser := newPhoneTestBrowser(t)
			options := phoneOptions(t, phoneTestRequest(f.replica[0], "POST", "/phone/open/begin", phoneBrowserCookie, browser, testPhoneOrigin, nil))
			assertion := passkey.assertion(t, auth.phone, options.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV)
			body := map[string]any{"challenge": options.ID, "credential": assertion}
			finish := func(replica int, browser phoneTestSession) *httptest.ResponseRecorder {
				return phoneTestRequest(f.replica[replica], "POST", "/phone/open/finish", phoneBrowserCookie, browser, testPhoneOrigin, body)
			}
			if name == "two-replicas" {
				assertSinglePhoneProof(t, http.StatusOK, func(i int) *httptest.ResponseRecorder { return finish(i, browser) })
				assertPhoneProofRows(t, f, 1)
				return
			}
			switch name {
			case "changed":
				body["challenge"] = changePhoneProof(t, options.ID)
			case "expired":
				db.clock.Add(phoneChallengeTTL.Microseconds())
			case "other-browser":
				browser = newPhoneTestBrowser(t)
			case "other-kind":
				start := phoneTestRequest(f.replica[0], "POST", "/auth/login", phoneBrowserCookie, browser, testPhoneOrigin, nil)
				body["challenge"] = findCookie(t, start, phoneLoginCookie).Value
			case "bad-signature":
				body["credential"] = newSyntheticPasskey(t).assertion(t, auth.phone, options.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV)
			}
			f.assertRefused(t, finish(1, browser))
			assertPhoneProofRows(t, f, 0)
			if len(f.provider.calls) != 0 {
				t.Fatal("an unproved opening reached Authentik")
			}
			if name == "bad-signature" {
				body["credential"] = assertion
				if w := finish(0, browser); w.Code != http.StatusOK {
					t.Fatalf("a bad signature spent the valid proof, status=%d", w.Code)
				}
			}
		})
	}
}

func TestPhoneOpeningReturnsTypedRecoveryAfterProof(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, test := range []struct {
		name string
		want phoneRefusalState
	}{
		{"removed", phoneRefused},
		{"ended", phoneRefused},
		{"unknown-credential", phoneRefused},
		{"wrong-signature", phoneTryAgain},
		{"wrong-signature-with-removed-phone", phoneTryAgain},
		{"wrong-signature-with-ended-phone", phoneTryAgain},
		{"inconsistent-user-handle", phoneRefused},
		{"wrong-browser", phoneTryAgain},
		{"wrong-challenge", phoneTryAgain},
		{"stale-challenge", phoneTryAgain},
		{"used-challenge", phoneTryAgain},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			created := db.now()
			if strings.Contains(test.name, "ended") {
				created = created.Add(-phoneLifetime)
			}
			auth := f.addPhone(t, passkey, created, testPhoneRefresh)
			if strings.Contains(test.name, "removed") {
				if w := phoneTestRequest(f.replica[0], "POST", "/phone/remove", phoneAuthCookie, auth, testPhoneOrigin, map[string]string{}); w.Code != http.StatusOK {
					t.Fatalf("remove fixture phone: %d", w.Code)
				}
			}
			browser := newPhoneTestBrowser(t)
			options := phoneOptions(t, phoneTestRequest(f.replica[0], "POST", "/phone/open/begin", phoneBrowserCookie, browser, testPhoneOrigin, nil))
			id, challenge := auth.phone, options.Options.PublicKey.Challenge
			switch test.name {
			case "unknown-credential":
				passkey = newSyntheticPasskey(t)
			case "inconsistent-user-handle":
				id = Handle{}
			case "wrong-signature", "wrong-signature-with-removed-phone", "wrong-signature-with-ended-phone":
				other := newSyntheticPasskey(t)
				other.credID = passkey.credID
				passkey = other
			case "wrong-browser":
				browser = newPhoneTestBrowser(t)
			case "wrong-challenge":
				challenge = strings.Repeat("x", 43)
			case "stale-challenge":
				db.clock.Add(phoneChallengeTTL.Microseconds())
			}
			proof := map[string]any{
				"challenge":  options.ID,
				"credential": passkey.assertion(t, id, challenge, testPhoneOrigin, testPhoneRP, phoneUV),
			}
			finish := func(replica int) *httptest.ResponseRecorder {
				return phoneTestRequest(f.replica[replica], "POST", "/phone/open/finish", phoneBrowserCookie, browser, testPhoneOrigin, proof)
			}
			if test.name == "used-challenge" {
				if w := finish(0); w.Code != http.StatusOK {
					t.Fatalf("initial opening: %d", w.Code)
				}
			}
			before := len(f.provider.calls)
			w := finish(1)
			f.assertRefused(t, w)
			var result struct{ State phoneRefusalState }
			if w.Code != http.StatusForbidden || json.Unmarshal(w.Body.Bytes(), &result) != nil || result.State != test.want {
				t.Fatalf("wanted typed %q, got %d %q", test.want, w.Code, result.State)
			}
			if len(w.Result().Cookies()) != 0 || len(f.provider.calls) != before || f.operator.reads != 0 {
				t.Fatal("an open refusal minted a cookie or contacted an upstream service")
			}
		})
	}
}

func TestPhoneSignInRequiresASealedOneUseProof(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, name := range []string{"changed", "expired", "expires-during-exchange", "other-browser", "other-kind", "bad-code", "two-replicas"} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			browser := newPhoneTestBrowser(t)
			start := phoneTestRequest(f.replica[0], "POST", "/auth/login", phoneBrowserCookie, browser, testPhoneOrigin, nil)
			login := findCookie(t, start, phoneLoginCookie).Value
			var data map[string]string
			if err := json.Unmarshal(start.Body.Bytes(), &data); err != nil {
				t.Fatal("read the disposable authorization URL")
			}
			authorization, err := url.Parse(data["authorizationURL"])
			if err != nil {
				t.Fatal("parse the disposable authorization URL")
			}
			key := newSyntheticPasskey(t).key
			cfg := VerifierConfig{Issuer: testPhoneIssuer, ClientID: f.replica[0].provider.oauth.ClientID, Algorithms: []string{oidc.ES256},
				Keys: &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, Now: db.now}
			verifier, err := NewTokenVerifier(cfg)
			if err != nil {
				t.Fatal("construct the disposable verifier")
			}
			f.replica[0].verifier, f.replica[1].verifier = verifier, verifier
			params := authorization.Query()
			authentication := db.now()
			if name == "expires-during-exchange" {
				authentication = authentication.Add(time.Minute)
				f.provider.onExchange = func() { db.clock.Add(phoneSetupTTL.Microseconds()) }
			}
			f.provider.idToken = signedFixture(t, key, jose.ES256, map[string]any{
				"iss": cfg.Issuer, "aud": cfg.ClientID, "sub": testPhoneSubject, "nonce": params.Get("nonce"),
				"iat": authentication.Unix(), "exp": authentication.Add(phoneSetupTTL).Unix(), "auth_time": authentication.Unix(),
			})
			query := url.Values{"code": {"synthetic-code"}, "state": {params.Get("state")}}
			finish := func(i int) *httptest.ResponseRecorder {
				return phoneTestCallback(f.replica[i], phoneLoginCallback+"?"+query.Encode(), browser.text, login)
			}
			if name == "two-replicas" {
				assertSinglePhoneProof(t, http.StatusSeeOther, finish)
				// One winning use and one setup session.
				assertPhoneProofRows(t, f, 2)
				if f.provider.revoked[testPhoneRefresh] {
					t.Fatal("the duplicate callback revoked the winning grant")
				}
				return
			}
			switch name {
			case "changed":
				login = changePhoneProof(t, login)
			case "expired":
				db.clock.Add(phoneSetupTTL.Microseconds())
			case "other-browser":
				browser = newPhoneTestBrowser(t)
			case "other-kind":
				login = phoneOptions(t, phoneTestRequest(f.replica[0], "POST", "/phone/open/begin", phoneBrowserCookie, browser, testPhoneOrigin, nil)).ID
			case "bad-code":
				f.replica[1].loginExchanges = rate.NewLimiter(0, 1)
				query.Set("code", "synthetic-refused-code")
			}
			f.assertRefused(t, finish(1))
			assertPhoneProofRows(t, f, 0)
			switch name {
			case "bad-code":
				if len(f.provider.calls) != 1 || f.provider.calls[0] != "POST "+authentikTokenPath {
					t.Fatal("the invalid callback code did not reach only the token endpoint")
				}
				query.Set("code", "synthetic-code")
				if w := finish(1); w.Code != http.StatusTooManyRequests || len(f.provider.calls) != 1 {
					t.Fatal("the exchange limiter did not bound Authentik calls")
				}
				if w := finish(0); w.Code != http.StatusSeeOther {
					t.Fatalf("the refused exchange spent the proof or another replica's allowance, status=%d", w.Code)
				}
			case "expires-during-exchange":
				if !f.provider.revoked[testPhoneRefresh] {
					t.Fatal("a grant exchanged after proof expiry was left live")
				}
			default:
				if len(f.provider.calls) != 0 {
					t.Fatal("an invalid login cookie reached Authentik")
				}
			}
		})
	}
}

func TestPhoneProvenUseCapacity(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	first := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	second := f.addPhone(t, newSyntheticPasskey(t), db.now(), "synthetic-other-phone")
	ctx := context.Background()
	use := func(i int, kind string, phone Handle) error {
		_, id, err := randomHandle()
		if err != nil {
			t.Fatal("generate a disposable proof handle")
		}
		return db.store[i%2].recordClientUse(ctx, kind, phoneClientChallenge{id, db.now().Add(phoneChallengeTTL)}, phone)
	}
	for _, kind := range []string{"open-use", "login-use"} {
		phone := Handle{}
		if kind == "open-use" {
			phone = first.phone
		}
		for i := range phoneChallengeCap {
			if err := use(i, kind, phone); err != nil {
				t.Fatalf("proven %s number %d refused: %v", kind, i, err)
			}
		}
		if err := use(0, kind, phone); !errors.Is(err, portal.ErrUnavailable) {
			t.Fatalf("the %s cap returned %v", kind, err)
		}
	}
	if err := use(1, "open-use", second.phone); err != nil {
		t.Fatalf("a full bucket for one phone blocked another: %v", err)
	}
	db.clock.Add(phoneChallengeTTL.Microseconds())
	if err := use(1, "open-use", first.phone); err != nil {
		t.Fatalf("expired uses did not release capacity: %v", err)
	}
}

func changePhoneProof(t *testing.T, text string) string {
	t.Helper()
	data, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || len(data) == 0 {
		t.Fatal("decode the disposable proof")
	}
	data[len(data)-1] ^= 1
	return base64.RawURLEncoding.EncodeToString(data)
}

func assertPhoneProofRows(t *testing.T, f phoneHTTPFixture, want int) {
	t.Helper()
	var rows int
	if err := f.db.admin.QueryRow(context.Background(), "SELECT count(*) FROM portal.approval_challenges").Scan(&rows); err != nil || rows != want {
		t.Fatalf("challenge rows=%d, want %d, err=%v", rows, want, err)
	}
}

func assertSinglePhoneProof(t *testing.T, success int, finish func(int) *httptest.ResponseRecorder) {
	t.Helper()
	start := make(chan struct{})
	results := make(chan int, 2)
	for i := range 2 {
		go func() { <-start; results <- finish(i).Code }()
	}
	close(start)
	first, second := <-results, <-results
	if min(first, second) != min(success, http.StatusForbidden) || max(first, second) != max(success, http.StatusForbidden) {
		t.Fatalf("the two replicas returned %d and %d, want %d and 403", first, second, success)
	}
}
