package session

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The provider grant remains valid throughout these tests. Only the
// persisted removal state can prevent a restored row from authorizing.
func TestPhoneRestoredRowRefused(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, name := range []string{"restore-after-disconnect", "restore-after-restart"} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			old := f.snapshotPhone(t, auth.phone)
			f.provider.mode = "down"
			w := f.removePhone(auth)
			assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
			f.killPhoneBackends(t)
			if name == "restore-after-restart" {
				f.restartPhoneReplicas(t)
			}
			f.restorePhone(t, auth.phone, old)
			f.provider.mode = ""
			f.assertPhoneOperationsRefused(t, passkey, auth)
		})
	}
}

func (f phoneHTTPFixture) killPhoneBackends(t *testing.T) {
	t.Helper()
	var total, killed int
	err := f.db.admin.QueryRow(context.Background(), `SELECT count(*), count(*) FILTER (WHERE stopped) FROM (
		SELECT pg_terminate_backend(pid, 2000) AS stopped FROM pg_stat_activity
		WHERE usename='dev_env_approval_private' AND datname=current_database()) AS backends`).Scan(&total, &killed)
	if err != nil || killed == 0 || killed != total {
		t.Fatal("did not disconnect the disposable app backends")
	}
	for _, store := range f.db.store {
		store.db.pool.Reset()
		store.removalPool.Reset()
	}
}

func (f *phoneHTTPFixture) restartPhoneReplicas(t *testing.T) {
	t.Helper()
	for i, previous := range f.replica {
		h, err := newPhoneHTTP(previous.gate.store, previous.provider, previous.verifier, f.operator, testPhoneOrigin)
		if err != nil {
			t.Fatal("restart the disposable phone replica")
		}
		f.replica[i] = h
	}
}

func (f phoneHTTPFixture) tryPhoneOpen(t *testing.T, replica *phoneHTTP, passkey syntheticPasskey, id Handle) *httptest.ResponseRecorder {
	t.Helper()
	browser := newPhoneTestBrowser(t)
	options := phoneOptions(t, phoneTestRequest(replica, "POST", "/phone/open/begin", phoneBrowserCookie, browser, testPhoneOrigin, nil))
	return phoneTestRequest(replica, "POST", "/phone/open/finish", phoneBrowserCookie, browser, testPhoneOrigin, map[string]any{
		"challenge":  options.ID,
		"credential": passkey.assertion(t, id, options.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV),
	})
}

func (f phoneHTTPFixture) assertPhoneOperationsRefused(t *testing.T, passkey syntheticPasskey, auth phoneTestSession) {
	t.Helper()
	beforeCalls, beforeReads, beforeWrites := len(f.provider.calls), f.operator.reads, f.operator.writes
	for i, replica := range f.replica {
		open := f.tryPhoneOpen(t, replica, passkey, auth.phone).Code
		read := phoneTestRequest(replica, "GET", f.path, phoneAuthCookie, auth, testPhoneOrigin, nil).Code
		answer := f.deny(i, auth).Code
		if !phoneAuthorizationRefused(open) || !phoneAuthorizationRefused(read) || !phoneAuthorizationRefused(answer) {
			t.Errorf("replica %d served a refused phone: open/read/answer = %d/%d/%d", i+1, open, read, answer)
		}
	}
	if len(f.provider.calls) != beforeCalls || f.operator.reads != beforeReads || f.operator.writes != beforeWrites {
		t.Error("a refused phone reached the provider or the operator")
	}
}

func phoneAuthorizationRefused(status int) bool {
	return status == http.StatusForbidden || status == http.StatusServiceUnavailable
}
