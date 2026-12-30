package session

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPhoneUnopenedRemovalsKeepFenceCapacityForOpenedRecords(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	ctx := context.Background()
	gate := f.replica[0].gate
	text, key, setup, err := f.replica[0].preparePhoneSession(Handle{})
	if err != nil {
		t.Fatal("prepare the disposable setup session")
	}
	setup.Created, setup.Refresh, setup.SetupAccess = db.now(), "synthetic-setup-grant", testPhoneAccess
	if err := gate.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		return gate.store.putSession(ctx, tx, key, setup, true)
	}); err != nil {
		t.Fatal("store the disposable setup session")
	}
	auth := phoneTestSession{text: text, csrf: setup.CSRF}
	remove := func(id Handle) {
		t.Helper()
		w := phoneTestRequest(f.replica[0], "POST", "/phone/remove", phoneSetupCookie, auth, testPhoneOrigin,
			map[string]string{"phone": phoneHandleText(id)})
		assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-unproven")
	}
	countFences := func() int {
		gate.removals.fence.mu.Lock()
		defer gate.removals.fence.mu.Unlock()
		return len(gate.removals.fence.owned)
	}
	for range 20 {
		_, id, err := randomHandle()
		if err != nil {
			t.Fatal("generate an absent phone ID")
		}
		remove(id)
	}
	if pending, fenced := len(gate.removals.ids()), countFences(); pending != 4 || fenced != 4 {
		t.Errorf("absent phones held %d pending entries and %d fences, want four each", pending, fenced)
	}

	self := f.addPhone(t, newSyntheticPasskey(t), db.now(), "synthetic-self-removal-grant")
	snapshot := f.snapshotPhone(t, self.phone)
	var expiry time.Time
	if err := db.admin.QueryRow(ctx, "SELECT expires_at FROM portal.approval_phones WHERE phone_id=$1", self.phone[:]).Scan(&expiry); err != nil {
		t.Fatal("read the self-removal record expiry")
	}
	deleteSelf := func() {
		t.Helper()
		if _, err := db.admin.Exec(ctx, "DELETE FROM portal.approval_phones WHERE phone_id=$1", self.phone[:]); err != nil {
			t.Fatal("delete the disposable self-removal record")
		}
	}
	deleteSelf()
	busy := gate.removals.ids()
	for _, id := range busy {
		if !gate.removals.begin(id) {
			t.Fatal("reserve an unopened setup removal as in flight")
		}
	}
	w := f.removePhone(self)
	for _, id := range busy {
		gate.removals.end(id)
	}
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-unproven")
	if pending, fenced := len(gate.removals.ids()), countFences(); pending != 4 || fenced != 4 || !gate.removals.contains(self.phone) {
		t.Errorf("self-removal held %d pending entries and %d fences, want four each including the authenticated phone", pending, fenced)
	}
	if _, err := db.admin.Exec(ctx, "INSERT INTO portal.approval_phones (phone_id,generation,expires_at,payload) VALUES ($1,$2,$3,$4)",
		self.phone[:], gate.store.db.generation, expiry, snapshot); err != nil {
		t.Fatal("restore the disposable self-removal record")
	}
	assertPhoneRefusedByBoth(t, f, self)
	deleteSelf()

	known := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	f.provider.mode = "down"
	w = phoneTestRequest(f.replica[0], "POST", "/phone/remove", phoneSetupCookie, auth, testPhoneOrigin,
		map[string]string{"phone": phoneHandleText(known.phone)})
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
	gate.removals.fence.mu.Lock()
	held := gate.removals.fence.owned[known.phone] != nil
	gate.removals.fence.mu.Unlock()
	if !held {
		t.Error("absent phones prevented fencing an opened record")
	}

	attempts := make(map[Handle]phoneRemovalAttempt)
	db.clock.Add(phoneLifetime.Microseconds() - 1)
	gate.retryPhoneRemovals(ctx, Handle{}, attempts)
	if pending := len(gate.removals.ids()); pending != 5 {
		t.Errorf("before expiry, retained %d pending entries, want five", pending)
	}
	db.clock.Add(1)
	gate.retryPhoneRemovals(ctx, Handle{}, attempts)
	if pending, fenced := len(gate.removals.ids()), countFences(); pending != 1 || fenced != 1 || !gate.removals.contains(known.phone) {
		t.Errorf("at expiry, retained %d pending entries and %d fences, want only the opened record", pending, fenced)
	}
}

func TestPhoneRemovalRetriesAnUnreadableRecord(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, kind := range []string{"table", "removal-pool-held", "deleted-row"} {
		t.Run(kind, func(t *testing.T) {
			f := db.fixture(t)
			ctx := context.Background()
			auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
			old := f.snapshotPhone(t, auth.phone)
			var expiry time.Time
			if db.admin.QueryRow(ctx, "SELECT expires_at FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]).Scan(&expiry) != nil {
				t.Fatal("snapshot the enrolled phone expiry")
			}
			release := func() {}
			switch kind {
			case "table":
				release = db.holdPhoneLock(t, "table", auth.phone)
			case "removal-pool-held":
				release = holdPhoneRemovalPool(t, db.store[0].removalPool)
			case "deleted-row":
				if _, err := db.admin.Exec(ctx, "DELETE FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]); err != nil {
					t.Fatal("delete the disposable phone row")
				}
			}
			w := f.removePhone(auth)
			release()
			assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-unproven")
			if kind == "deleted-row" {
				if _, err := db.admin.Exec(ctx, `INSERT INTO portal.approval_phones (phone_id,generation,expires_at,payload)
					VALUES ($1,$2,$3,$4)`, auth.phone[:], db.store[0].db.generation, expiry, old); err != nil {
					t.Fatal("restore the deleted sealed phone")
				}
			} else {
				f.restorePhone(t, auth.phone, old)
			}
			assertPhoneRefusedByBoth(t, f, auth)
			if len(f.provider.calls) != 0 {
				t.Fatal("a phone with an unopened pending removal reached Authentik")
			}
			f.replica[0].gate.retryPhoneRemovals(ctx, Handle{}, make(map[Handle]phoneRemovalAttempt))
			if !f.provider.revoked[testPhoneRefresh] {
				t.Fatal("the retry did not revoke the restored grant")
			}
			f.assertStoredRemoval(t, auth.phone)
			f.restorePhone(t, auth.phone, old)
			assertPhoneRefusedByBoth(t, f, auth)
		})
	}
}

func TestPhoneRemovalJunkCookieLeavesRemovalPoolFree(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	for _, replica := range f.replica {
		pool := replica.gate.store.removalPool
		release := holdPhoneRemovalPool(t, pool)
		before := pool.Stat().CanceledAcquireCount()
		junk := newPhoneTestBrowser(t)
		f.assertRefused(t, phoneTestRequest(replica, "POST", "/phone/remove", phoneAuthCookie, junk, testPhoneOrigin, map[string]string{}))
		f.assertRefused(t, phoneTestRequest(replica, "POST", "/phone/remove", phoneSetupCookie, junk, testPhoneOrigin,
			map[string]string{"phone": phoneHandleText(auth.phone)}))
		if pool.Stat().CanceledAcquireCount() != before {
			t.Fatal("a junk cookie waited for a removal connection")
		}
		release()
	}
	if len(f.provider.calls) != 0 {
		t.Fatal("a junk cookie reached Authentik")
	}
}

func TestPhoneRemovalRetriesOnFenceLossBeforeBackoff(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, name := range []string{"provider-restored", "fence-still-unavailable"} {
		t.Run(name, func(t *testing.T) {
			f := db.fixture(t)
			ctx := context.Background()
			auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
			old := f.snapshotPhone(t, auth.phone)
			f.provider.mode = "down"
			w := f.removePhone(auth)
			assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
			gate := f.replica[0].gate
			attempts := make(map[Handle]phoneRemovalAttempt)
			for range 8 {
				gate.retryPhoneRemovals(ctx, Handle{}, attempts)
				if attempts[auth.phone].delay == phoneRemovalMaxBackoff {
					break
				}
				db.clock.Store(attempts[auth.phone].due.UnixMicro())
			}
			if attempts[auth.phone].delay != phoneRemovalMaxBackoff {
				t.Fatal("the held fence did not reach the long retry backoff")
			}
			entry := gate.removals.fence.owned[auth.phone]
			if entry == nil || entry.conn == nil {
				t.Fatal("removal did not hold a fence")
			}
			var killed bool
			if db.admin.QueryRow(ctx, "SELECT pg_terminate_backend($1, 2000)", entry.conn.PgConn().PID()).Scan(&killed) != nil || !killed {
				t.Fatal("disconnect the disposable fence backend")
			}
			f.restorePhone(t, auth.phone, old)
			if name == "provider-restored" {
				f.provider.mode = ""
			} else {
				release := db.holdPhoneLock(t, "both-fences", auth.phone)
				defer release()
			}
			before := len(f.provider.calls)
			gate.retryPhoneRemovals(ctx, Handle{}, attempts)
			if len(f.provider.calls) == before {
				t.Fatal("the next tick waited for the old backoff after fence loss")
			}
			if name == "provider-restored" {
				if !f.provider.revoked[testPhoneRefresh] {
					t.Fatal("the next tick did not revoke the restored grant")
				}
				f.restorePhone(t, auth.phone, old)
			} else if delay, ok := attempts[auth.phone]; !ok || delay.due.Sub(db.now()) > time.Minute {
				t.Fatal("the retry backoff exceeded one minute with no fence")
			}
			assertPhoneRefusedByBoth(t, f, auth)
		})
	}
}

func TestPhoneRemovalMarkAndTokenLockHaveSeparateDeadlines(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	tx, err := db.admin.Begin(ctx)
	if err != nil {
		t.Fatal("start a disposable transaction")
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockPhoneToken(ctx, tx, auth.phone); err != nil {
		t.Fatal("hold the token lock")
	}
	marked := make(chan struct{})
	db.store[0].db.beforeCommit = func(ctx context.Context) error {
		select {
		case <-time.After(160 * time.Millisecond):
			close(marked)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() { db.store[0].db.beforeCommit = nil }()
	released := make(chan error, 1)
	go func() {
		select {
		case <-marked:
			time.Sleep(140 * time.Millisecond)
			released <- tx.Rollback(ctx)
		case <-ctx.Done():
			released <- ctx.Err()
		}
	}()
	opened, removeErr := f.replica[0].gate.remove(ctx, auth.phone, true)
	if err := <-released; err != nil {
		t.Fatalf("release the disposable token lock: %v", err)
	}
	if !opened || removeErr != nil {
		t.Fatal("marking consumed the token lock time budget")
	}
	f.assertStoredRemoval(t, auth.phone)
}

func holdPhoneRemovalPool(t *testing.T, pool *pgxpool.Pool) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var held []*pgxpool.Conn
	release := func() {
		for _, conn := range held {
			conn.Release()
		}
		held = nil
	}
	t.Cleanup(release)
	for range pool.Config().MaxConns {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatal("saturate the disposable removal pool")
		}
		held = append(held, conn)
	}
	return release
}

func assertPhoneRefusedByBoth(t *testing.T, f phoneHTTPFixture, auth phoneTestSession) {
	t.Helper()
	for _, replica := range f.replica {
		f.assertRefused(t, phoneTestRequest(replica, "GET", f.path, phoneAuthCookie, auth, testPhoneOrigin, nil))
	}
	if f.operator.reads != 0 {
		t.Fatal("a phone pending removal reached the operator")
	}
}
