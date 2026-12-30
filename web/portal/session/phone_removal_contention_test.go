package session

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

func TestPhoneRemovalUnderDatabaseContention(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, kind := range []string{"exclusive-fence", "waiting-fence", "token", "row"} {
		t.Run(kind, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			answers := [2]map[string]any{f.signedApproval(t, passkey, auth), f.signedApproval(t, passkey, auth)}
			readCount := f.operator.reads
			old := f.snapshotPhone(t, auth.phone)
			release := db.holdPhoneLock(t, kind, auth.phone)

			start := time.Now()
			removed := f.removePhone(auth)
			if !f.provider.revoked[testPhoneRefresh] || time.Since(start) > 4*phoneRemovalDBWait {
				t.Fatalf("held %s prevented prompt provider revocation, status=%d", kind, removed.Code)
			}
			if kind == "token" || kind == "row" {
				assertPhoneRemovalState(t, removed.Code, removed.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
			} else {
				assertPhoneRemovalState(t, removed.Code, removed.Body.Bytes(), http.StatusOK, "removed")
			}

			if kind != "row" {
				f.restorePhone(t, auth.phone, old)
			}
			f.assertRefused(t, phoneTestRequest(f.replica[1], "GET", f.path, phoneAuthCookie, auth, testPhoneOrigin, nil))
			release()
			f.restorePhone(t, auth.phone, old)
			for replica := range f.replica {
				f.assertRefused(t, phoneTestRequest(f.replica[replica], "GET", f.path, phoneAuthCookie, auth, testPhoneOrigin, nil))
				f.assertRefused(t, phoneTestRequest(f.replica[replica], "POST", f.path+"/answer",
					phoneAuthCookie, auth, testPhoneOrigin, answers[replica]))
			}
			if f.operator.reads != readCount {
				t.Fatal("the removed phone reached the operator after its record was restored")
			}
			if kind == "token" || kind == "row" {
				f.replica[0].gate.retryPhoneRemovals(context.Background(), Handle{}, make(map[Handle]phoneRemovalAttempt))
				f.assertStoredRemoval(t, auth.phone)
			}
		})
	}
}

func (db *phoneDBFixture) holdPhoneLock(t *testing.T, kind string, id Handle) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	t.Cleanup(cancel)
	conn, err := db.admin.Acquire(ctx)
	if err != nil {
		t.Fatal("open a disposable lock holder")
	}
	hold := conn.Hijack()
	t.Cleanup(func() { _ = hold.Close(context.Background()) })
	tx, err := hold.Begin(ctx)
	if err != nil {
		t.Fatal("start a disposable lock holder")
	}
	hi, lo := removalFenceKey(id)
	switch kind {
	case "exclusive-fence":
		_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1,$2)", hi, lo)
	case "both-fences":
		privateHi, privateLo := db.store[0].fenceSecret.key(id)
		_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1,$2), pg_advisory_xact_lock($3,$4)", hi, lo, privateHi, privateLo)
	case "waiting-fence":
		_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1,$2)", hi, lo)
	case "token":
		err = lockPhoneToken(ctx, tx, id)
	case "row":
		_, err = tx.Exec(ctx, "SELECT phone_id FROM portal.approval_phones WHERE phone_id=$1 FOR UPDATE", id[:])
	case "table":
		_, err = tx.Exec(ctx, "LOCK TABLE portal.approval_phones IN ACCESS EXCLUSIVE MODE")
	default:
		t.Fatal("unknown lock fixture")
	}
	if err != nil {
		t.Fatal("take the disposable lock")
	}

	if kind != "waiting-fence" {
		return func() {
			if tx.Rollback(ctx) != nil {
				t.Fatal("release the disposable lock")
			}
		}
	}
	conn, err = db.admin.Acquire(ctx)
	if err != nil {
		t.Fatal("open a disposable waiter")
	}
	waiter := conn.Hijack()
	waiterID := waiter.PgConn().PID()
	waitCtx, stopWait := context.WithCancel(ctx)
	done := make(chan struct{})
	var waitErr error
	go func() {
		_, waitErr = waiter.Exec(waitCtx, "SELECT pg_advisory_lock($1,$2)", hi, lo)
		close(done)
	}()
	t.Cleanup(func() {
		stopWait()
		<-done
		_ = waiter.Close(context.Background())
	})
	for {
		var waiting bool
		if db.admin.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_locks WHERE pid=$1 AND locktype='advisory' AND NOT granted)", waiterID).
			Scan(&waiting) != nil {
			t.Fatal("check for an advisory lock waiter")
		}
		if waiting {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	// Isolate the waiter in the production predicate. In a stable snapshot of
	// pg_locks the waiter also has a conflicting holder on the same key.
	onlyWaiter := strings.Replace(phoneRemovalFenceQuery, "FROM pg_catalog.pg_locks",
		"FROM (SELECT * FROM pg_catalog.pg_locks WHERE pid=$5) AS waiting_locks", 1)
	privateHi, privateLo := db.store[0].fenceSecret.key(id)
	var fenced bool
	if db.admin.QueryRow(ctx, onlyWaiter, int64(uint32(hi)), int64(uint32(lo)),
		int64(uint32(privateHi)), int64(uint32(privateLo)), waiterID).Scan(&fenced) != nil || !fenced {
		t.Fatal("the waiting advisory lock did not count as a fence")
	}
	return func() {
		if tx.Rollback(ctx) != nil {
			t.Fatal("release the disposable lock")
		}
		<-done
		if waitErr != nil {
			t.Fatal("let the disposable waiter take its lock")
		}
		if waiter.Close(ctx) != nil {
			t.Fatal("release the disposable waiter")
		}
	}
}

func TestPhoneRemovalFenceSurvivesAnotherFailedPin(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	first := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	second := f.addPhone(t, newSyntheticPasskey(t), db.now(), "synthetic-other-phone")
	old := f.snapshotPhone(t, first.phone)
	f.provider.mode = "down"
	w := f.removePhone(first)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")

	release := db.holdPhoneLock(t, "both-fences", second.phone)
	w = f.removePhone(second)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
	release()

	f.restorePhone(t, first.phone, old)
	f.provider.mode = ""
	before := len(f.provider.refreshes)
	f.assertRefused(t, phoneTestRequest(f.replica[1], "GET", f.path, phoneAuthCookie, first, testPhoneOrigin, nil))
	if len(f.provider.refreshes) != before || f.operator.reads != 0 {
		t.Fatal("the failed pin released the other phone's live fence")
	}
}

func TestPhoneRemovalReportsMissingGrant(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	if _, err := db.admin.Exec(context.Background(), "DELETE FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]); err != nil {
		t.Fatal("delete disposable phone row")
	}
	w := f.removePhone(auth)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-unproven")
	auth.csrf = strings.Repeat("x", 43)
	if w := f.removePhone(auth); w.Code != http.StatusForbidden {
		t.Fatalf("invalid CSRF received missing-record state, status=%d", w.Code)
	}
	if len(f.provider.calls) != 0 || f.operator.writes != 0 {
		t.Fatal("a missing grant reached a backend")
	}
}

func TestPhoneRemovalRevokesWhileReplacementIsInFlight(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, name := range []string{"token-lock", "token-and-exclusive-fence"} {
		t.Run(name, func(t *testing.T) {
			testPhoneRemovalWithInFlightReplacement(t, db, name == "token-and-exclusive-fence")
		})
	}
}

func testPhoneRemovalWithInFlightReplacement(t *testing.T, db *phoneDBFixture, holdFence bool) {
	t.Helper()
	f := db.fixture(t)
	servers := f.tlsServers(t)
	auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	old := f.snapshotPhone(t, auth.phone)

	const replacement = "synthetic-in-flight-replacement"
	f.provider.replacement[testPhoneRefresh] = replacement
	issued, deliver := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	f.provider.onRotated = func(ctx context.Context) {
		if once.CompareAndSwap(false, true) {
			close(issued)
			select {
			case <-deliver:
			case <-ctx.Done():
			}
		}
	}
	read := make(chan int, 1)
	go func() {
		read <- phoneTestTLS(servers[1], "GET", f.path, auth, nil).Code
	}()
	select {
	case <-issued:
	case <-time.After(2 * time.Second):
		close(deliver)
		<-read
		t.Fatal("refresh never issued a replacement")
	}
	var releaseFence func()
	if holdFence {
		releaseFence = db.holdPhoneLock(t, "exclusive-fence", auth.phone)
	}
	w := f.removePhone(auth)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
	if !f.provider.sentRevoke(testPhoneRefresh) {
		close(deliver)
		<-read
		t.Fatal("in-flight refresh suppressed the revoke call")
	}
	f.restorePhone(t, auth.phone, old)
	if holdFence {
		releaseFence()
	}
	close(deliver)
	if status := <-read; status < 400 {
		t.Fatalf("in-flight read served after the removal, status=%d", status)
	}
	f.replica[0].gate.retryPhoneRemovals(context.Background(), Handle{}, make(map[Handle]phoneRemovalAttempt))
	f.replica[1].gate.retryPhoneRemovals(context.Background(), Handle{}, make(map[Handle]phoneRemovalAttempt))
	f.assertStoredRemoval(t, auth.phone)
	if !f.provider.revoked[replacement] || f.operator.reads != 0 || f.operator.writes != 0 {
		t.Fatal("an in-flight replacement survived or the removed phone reached the operator")
	}
}

func (f phoneHTTPFixture) removePhone(auth phoneTestSession) *httptest.ResponseRecorder {
	return phoneTestRequest(f.replica[0], "POST", "/phone/remove", phoneAuthCookie, auth, testPhoneOrigin, map[string]string{})
}

func (f phoneHTTPFixture) signedApproval(t *testing.T, passkey syntheticPasskey, auth phoneTestSession) map[string]any {
	t.Helper()
	ceremony := f.askChallenge(t, auth)
	return map[string]any{
		"decision": "approve", "digest": f.digest, "challenge": ceremony.ID,
		"credential": passkey.assertion(t, auth.phone, ceremony.Options.PublicKey.Challenge, testPhoneOrigin, testPhoneRP, phoneUV),
	}
}

func (f phoneHTTPFixture) snapshotPhone(t *testing.T, id Handle) []byte {
	t.Helper()
	var old []byte
	if err := f.db.admin.QueryRow(context.Background(), "SELECT payload FROM portal.approval_phones WHERE phone_id=$1", id[:]).Scan(&old); err != nil {
		t.Fatal("snapshot disposable phone row")
	}
	return old
}

func (f phoneHTTPFixture) restorePhone(t *testing.T, id Handle, payload []byte) {
	t.Helper()
	if _, err := f.db.admin.Exec(context.Background(),
		"UPDATE portal.approval_phones SET removed=false,revoked=false,payload=$2 WHERE phone_id=$1", id[:], payload); err != nil {
		t.Fatal("restore disposable phone row")
	}
}

func (f phoneHTTPFixture) assertStoredRemoval(t *testing.T, id Handle) {
	t.Helper()
	err := f.db.store[1].db.run(context.Background(), func(ctx context.Context, tx pgx.Tx) error {
		r, err := f.db.store[1].getPhone(ctx, tx, id, false)
		if err != nil || !r.Removed || !r.Revoked || r.Refresh != "" {
			return portal.ErrDenied
		}
		return nil
	})
	if err != nil {
		t.Fatal("removal proof was not committed in a sealed tombstone")
	}
}

func assertPhoneRemovalState(t *testing.T, status int, body []byte, wantStatus int, wantState string) {
	t.Helper()
	var fields map[string]string
	if status != wantStatus || json.Unmarshal(body, &fields) != nil || len(fields) != 1 || fields["state"] != wantState {
		t.Fatalf("want %d %s, got %d %q", wantStatus, wantState, status, body)
	}
}
