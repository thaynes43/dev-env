package session

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestPhoneReadLimitIsPerSession(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
	other := f.addSession(t, db.store[0], auth.phone, db.now())
	var offset atomic.Int64
	start := db.now()
	for _, store := range db.store {
		store.db.admissionNow = func(time.Time) time.Time { return start.Add(time.Duration(offset.Load())) }
	}
	get := func(replica int, path string, session phoneTestSession) int {
		return phoneTestRequest(f.replica[replica], "GET", path, phoneAuthCookie, session, testPhoneOrigin, nil).Code
	}
	for i := range phoneReadBurst {
		paths := []string{AsksPath, f.path}
		if status := get(i%2, paths[i%2], auth); status != http.StatusOK {
			t.Fatalf("admitted read returned %d", status)
		}
	}
	before := len(f.provider.calls)
	if status := get(1, f.path, auth); status != http.StatusTooManyRequests || len(f.provider.calls) != before || f.operator.reads != phoneReadBurst {
		t.Fatalf("excess read reached a backend or was admitted, status=%d", status)
	}
	if status := get(0, f.path, other); status != http.StatusOK {
		t.Fatalf("one session's read limit blocked another, status=%d", status)
	}
	offset.Add(int64(phoneReadInterval))
	if status := get(1, f.path, auth); status != http.StatusOK {
		t.Fatalf("a session did not regain read capacity, status=%d", status)
	}
}

func TestPhoneRemovalHasCapacityWithBothReadConnectionsBusy(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	servers := f.tlsServers(t)
	passkey := newSyntheticPasskey(t)
	target := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
	readers := [2]phoneTestSession{
		f.addPhone(t, passkey, db.now(), "synthetic-busy-reader-a"),
		f.addPhone(t, passkey, db.now(), "synthetic-busy-reader-b"),
	}
	started, release := make(chan struct{}, len(readers)), make(chan struct{})
	f.provider.onRefresh = func(ctx context.Context, token string) {
		if token == testPhoneRefresh {
			return
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
	}
	done := make(chan int, len(readers))
	for _, reader := range readers {
		go func() { done <- phoneTestTLS(servers[0], "GET", f.path, reader, nil).Code }()
	}
	defer func() {
		close(release)
		for range readers {
			if status := <-done; status != http.StatusOK {
				t.Errorf("disposable reader returned %d", status)
			}
		}
	}()
	for range readers {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("read did not occupy its database connection")
		}
	}
	if got := db.store[0].db.pool.Stat().AcquiredConns(); got != 2 {
		t.Fatalf("expected to occupy both read connections, acquired %d", got)
	}
	w := f.removePhone(target)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusOK, "removed")
	f.assertStoredRemoval(t, target.phone)
	if !f.provider.sentRevoke(testPhoneRefresh) {
		t.Fatal("removal with busy read connections never revoked the grant")
	}
}
