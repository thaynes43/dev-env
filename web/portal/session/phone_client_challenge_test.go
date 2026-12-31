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
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"

	"github.com/thaynes43/dev-env/web/portal"
)

func TestPhoneOpeningRequiresASealedOneUseProof(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, name := range []string{"changed", "expired", "expires-during-refresh", "other-browser", "other-kind", "bad-signature", "use-write-failed", "two-replicas"} {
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
			restoreWrites := func() {}
			switch name {
			case "changed":
				body["challenge"] = changePhoneProof(t, options.ID)
			case "expired":
				db.clock.Add(phoneChallengeTTL.Microseconds())
			case "expires-during-refresh":
				f.provider.onRefresh = func(context.Context, string) { db.clock.Add(phoneChallengeTTL.Microseconds()) }
			case "other-browser":
				browser = newPhoneTestBrowser(t)
			case "other-kind":
				start := phoneTestRequest(f.replica[0], "POST", "/auth/login", phoneBrowserCookie, browser, testPhoneOrigin, nil)
				body["challenge"] = findCookie(t, start, phoneLoginCookie).Value
			case "bad-signature":
				body["credential"] = newSyntheticPasskey(t).assertion(t, auth.phone, options.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV)
			case "use-write-failed":
				ctx := context.Background()
				if _, err := db.admin.Exec(ctx, "ALTER TABLE portal.approval_challenges ADD CONSTRAINT disposable_open_use_refused CHECK (false) NOT VALID"); err != nil {
					t.Fatal("refuse disposable use writes")
				}
				restoreWrites = func() {
					t.Helper()
					if _, err := db.admin.Exec(ctx, "ALTER TABLE portal.approval_challenges DROP CONSTRAINT IF EXISTS disposable_open_use_refused"); err != nil {
						t.Fatal("restore disposable use writes")
					}
				}
				t.Cleanup(restoreWrites)
			}
			f.assertRefused(t, finish(1, browser))
			if name == "expires-during-refresh" {
				assertPhoneProofRows(t, f, 1)
				return
			}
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
			if name == "use-write-failed" {
				restoreWrites()
				if w := finish(1, browser); w.Code != http.StatusOK {
					t.Fatalf("an unavailable use write spent the valid proof on this replica, status=%d", w.Code)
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

func TestPhoneSealedOpeningAuthenticatesKindAndExpiry(t *testing.T) {
	db := fixtureStore(t)
	now := db.now()
	db.now = func() time.Time { return now }
	store := phoneStore{db: db, person: testPhonePerson}
	browser := Handle{1}
	expiry := now.Add(phoneChallengeTTL)
	payload := map[string]string{"challenge": "synthetic-opening"}
	sealed, err := store.sealClientChallenge("open", browser, expiry, payload)
	if err != nil {
		t.Fatal("seal the disposable opening")
	}
	var decoded map[string]string
	if _, err := store.openClientChallenge("open", browser, sealed, &decoded); err != nil || decoded["challenge"] != payload["challenge"] {
		t.Fatal("opening of the right kind must decode")
	}
	t.Run("kind", func(t *testing.T) {
		if _, err := store.openClientChallenge("login", browser, sealed, &decoded); !errors.Is(err, portal.ErrDenied) {
			t.Fatal("a proof opened under another kind with the same payload type")
		}
	})
	t.Run("expiry", func(t *testing.T) {
		now = expiry
		if _, err := store.openClientChallenge("open", browser, sealed, &decoded); !errors.Is(err, portal.ErrDenied) {
			t.Fatal("a sealed opening decoded at its expiry")
		}
	})
}

func TestPhoneOpeningRemembersProofAfterDatabaseRowIsDeleted(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	passkey := newSyntheticPasskey(t)
	auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
	browser := newPhoneTestBrowser(t)
	options := phoneOptions(t, phoneTestRequest(f.replica[0], "POST", "/phone/open/begin", phoneBrowserCookie, browser, testPhoneOrigin, nil))
	body := map[string]any{
		"challenge": options.ID, "credential": passkey.assertion(t, auth.phone, options.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV),
	}
	finish := func(i int) int {
		return phoneTestRequest(f.replica[i], "POST", "/phone/open/finish", phoneBrowserCookie, browser, testPhoneOrigin, body).Code
	}
	if status := finish(0); status != http.StatusOK {
		t.Fatalf("first opening returned %d", status)
	}
	if status := finish(1); status != http.StatusForbidden {
		t.Fatalf("other replica did not see the first use, status=%d", status)
	}
	tag, err := db.admin.Exec(context.Background(), "DELETE FROM portal.approval_challenges WHERE substring(payload for length($1::bytea))=$1", phoneChallengePrefix("open-use"))
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatal("delete exactly one use row in the disposable database")
	}
	for i := range f.replica {
		if status := finish(i); status != http.StatusForbidden {
			t.Errorf("replica %d accepted a seen proof after deletion, status=%d", i, status)
			// Clear any row left on failure so each replica independently tests memory.
			if _, err := db.admin.Exec(context.Background(), "DELETE FROM portal.approval_challenges"); err != nil {
				t.Fatal("clear replay row in the disposable database")
			}
		}
	}
}

func TestPhoneSignInRequiresASealedOneUseProof(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, name := range []string{"changed", "expired", "expires-during-exchange", "other-browser", "other-kind", "bad-code", "two-replicas"} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			browser := newPhoneTestBrowser(t)
			login, params := startTestPhoneLogin(t, f, browser)
			authentication := db.now()
			if name == "expires-during-exchange" {
				authentication = authentication.Add(time.Minute)
				f.provider.onExchange = func(context.Context) { db.clock.Add(phoneSetupTTL.Microseconds()) }
			}
			configureTestPhoneLogin(t, f, params, authentication)
			query := url.Values{"code": {"synthetic-code"}, "state": {params.Get("state")}}
			finish := func(i int) *httptest.ResponseRecorder {
				return phoneTestCallback(f.replica[i], phoneLoginCallback+"?"+query.Encode(), browser.text, login)
			}
			if name == "two-replicas" {
				assertSinglePhoneProof(t, http.StatusSeeOther, finish)
				// One winning use and one setup session.
				assertPhoneProofRows(t, f, 2)
				if len(f.provider.revokes) != 1 {
					t.Fatal("two completed exchanges must leave exactly one grant to revoke")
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
				if w := finish(1); w.Code != http.StatusSeeOther {
					t.Fatalf("the refused exchange spent the proof, status=%d", w.Code)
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

func startTestPhoneLogin(t *testing.T, f phoneHTTPFixture, browser phoneTestSession) (string, url.Values) {
	t.Helper()
	start := phoneTestRequest(f.replica[0], "POST", "/auth/login", phoneBrowserCookie, browser, testPhoneOrigin, nil)
	var data map[string]string
	if start.Code != http.StatusOK || json.Unmarshal(start.Body.Bytes(), &data) != nil {
		t.Fatalf("start disposable login, status=%d", start.Code)
	}
	authorization, err := url.Parse(data["authorizationURL"])
	if err != nil || authorization.Query().Get("state") == "" || authorization.Query().Get("nonce") == "" {
		t.Fatal("parse the disposable authorization URL")
	}
	return findCookie(t, start, phoneLoginCookie).Value, authorization.Query()
}

func configureTestPhoneLogin(t *testing.T, f phoneHTTPFixture, params url.Values, authentication time.Time) {
	t.Helper()
	key := newSyntheticPasskey(t).key
	cfg := VerifierConfig{Issuer: testPhoneIssuer, ClientID: f.replica[0].provider.oauth.ClientID, Algorithms: []string{oidc.ES256},
		Keys: &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&key.PublicKey}}, Now: f.db.now}
	verifier, err := NewTokenVerifier(cfg)
	if err != nil {
		t.Fatal("construct the disposable verifier")
	}
	f.replica[0].verifier, f.replica[1].verifier = verifier, verifier
	f.provider.idToken = signedFixture(t, key, jose.ES256, map[string]any{
		"iss": cfg.Issuer, "aud": cfg.ClientID, "sub": testPhoneSubject, "nonce": params.Get("nonce"),
		"iat": authentication.Unix(), "exp": authentication.Add(phoneSetupTTL).Unix(), "auth_time": authentication.Unix(),
	})
}

func phoneTestLoginURL(params url.Values, code string) string {
	return phoneLoginCallback + "?" + url.Values{"code": {code}, "state": {params.Get("state")}}.Encode()
}

func TestPhoneJunkCallbacksLeaveBothReplicasReadyForOwner(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	for i := range f.replica {
		stranger := newPhoneTestBrowser(t)
		cookie, params := startTestPhoneLogin(t, f, stranger)
		callback := phoneTestLoginURL(params, "synthetic-junk-code")
		for range 300 {
			f.assertRefused(t, phoneTestCallback(f.replica[i], callback, stranger.text, cookie))
		}
	}
	assertPhoneProofRows(t, f, 0)
	for i := range f.replica {
		owner := newPhoneTestBrowser(t)
		cookie, params := startTestPhoneLogin(t, f, owner)
		configureTestPhoneLogin(t, f, params, db.now())
		callback := phoneTestLoginURL(params, "synthetic-code")
		if w := phoneTestCallback(f.replica[i], callback, owner.text, cookie); w.Code != http.StatusSeeOther {
			t.Errorf("owner callback on replica %d after 300 junk callbacks returned %d", i, w.Code)
		}
	}
}

func TestPhoneBusyExchangesLeaveCallbackRetryable(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	stranger := newPhoneTestBrowser(t)
	strangerCookie, strangerParams := startTestPhoneLogin(t, f, stranger)
	strangerCallback := phoneTestLoginURL(strangerParams, "synthetic-junk-code")
	owner := newPhoneTestBrowser(t)
	ownerCookie, ownerParams := startTestPhoneLogin(t, f, owner)
	configureTestPhoneLogin(t, f, ownerParams, db.now())
	ownerCallback := phoneTestLoginURL(ownerParams, "synthetic-code")
	entered, release := make(chan struct{}, 4), make(chan struct{})
	f.provider.onExchange = func(ctx context.Context) {
		select {
		case <-release:
			return
		default:
		}
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	var blockers sync.WaitGroup
	unblock := sync.OnceFunc(func() { close(release); blockers.Wait() })
	defer unblock()
	for range 4 {
		blockers.Go(func() { phoneTestCallback(f.replica[0], strangerCallback, stranger.text, strangerCookie) })
	}
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for range 4 {
		select {
		case <-entered:
		case <-deadline.C:
			t.Fatal("the exchanges did not reach the disposable provider")
		}
	}
	callback := func() *httptest.ResponseRecorder {
		return phoneTestCallback(f.replica[0], ownerCallback, owner.text, ownerCookie)
	}
	if w := callback(); w.Code != http.StatusTooManyRequests || len(w.Result().Cookies()) != 0 {
		t.Fatalf("saturated exchange must return 429 and preserve the cookie, status=%d", w.Code)
	}
	assertPhoneProofRows(t, f, 0)
	unblock()
	if w := callback(); w.Code != http.StatusSeeOther {
		t.Fatalf("same callback after capacity was released returned %d", w.Code)
	}
}

func TestPhoneDuplicateSignInRevokesOnlyLosingGrant(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	browser := newPhoneTestBrowser(t)
	cookie, params := startTestPhoneLogin(t, f, browser)
	configureTestPhoneLogin(t, f, params, db.now())
	winner := phoneTestCallback(f.replica[0], phoneTestLoginURL(params, "synthetic-code"), browser.text, cookie)
	if winner.Code != http.StatusSeeOther {
		t.Fatalf("winning callback returned %d", winner.Code)
	}
	duplicate := phoneTestCallback(f.replica[1], phoneTestLoginURL(params, "synthetic-other-code"), browser.text, cookie)
	if duplicate.Code != http.StatusForbidden {
		t.Fatalf("duplicate callback returned %d", duplicate.Code)
	}
	setup := findCookie(t, winner, phoneSetupCookie)
	if w := phoneTestRequest(f.replica[1], "GET", "/phone/setup", phoneSetupCookie, phoneTestSession{text: setup.Value}, testPhoneOrigin, nil); w.Code != http.StatusOK {
		t.Fatalf("winning setup session returned %d", w.Code)
	}
	assertPhoneProofRows(t, f, 2)
	if !f.provider.revoked[testPhoneRefresh+"-2"] || f.provider.revoked[testPhoneRefresh] {
		t.Fatal("duplicate callback must revoke only its own grant")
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

func TestPhoneOpeningProofMemoryCapacityAndExpiry(t *testing.T) {
	var cache phoneOpeningUses
	now := time.Now()
	expiry := now.Add(phoneChallengeTTL)
	proof := func(phone, challenge int, expires time.Time) phoneClientChallenge {
		return phoneClientChallenge{id: Handle{byte(phone), byte(challenge >> 8), byte(challenge)}, expiry: expires}
	}
	for phone := range phoneEnrollmentCap {
		for challenge := range phoneChallengeCap {
			if err := cache.remember(now, proof(phone, challenge, expiry), Handle{byte(phone)}); err != nil {
				t.Fatalf("phone %d proof %d refused: %v", phone, challenge, err)
			}
		}
		if err := cache.remember(now, proof(phone, phoneChallengeCap, expiry), Handle{byte(phone)}); !errors.Is(err, portal.ErrUnavailable) {
			t.Fatalf("an over-capacity proof for phone %d returned %v", phone, err)
		}
	}
	newPhone := Handle{phoneEnrollmentCap}
	if err := cache.remember(now, proof(phoneEnrollmentCap, 0, expiry), newPhone); !errors.Is(err, portal.ErrUnavailable) {
		t.Fatalf("an over-capacity replica returned %v", err)
	}
	if err := cache.remember(now, proof(0, 0, expiry), Handle{}); !errors.Is(err, portal.ErrDenied) {
		t.Fatalf("memory pressure evicted a live proof: %v", err)
	}
	if err := cache.remember(expiry, proof(phoneEnrollmentCap, 0, expiry.Add(phoneChallengeTTL)), newPhone); err != nil {
		t.Fatalf("expired proofs did not free capacity: %v", err)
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
