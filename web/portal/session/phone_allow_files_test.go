package session

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

func TestPhoneAllowFilesCreationAndCleanup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	allow := newPhoneAllowFiles(dir, "synthetic-sealing-key", "synthetic-generation")
	older, cutoff, fresh := Handle{1}, Handle{2}, Handle{3}
	if len(allow.name(older)) != 64 || allow.name(older) == allow.name(cutoff) ||
		allow.name(older) == newPhoneAllowFiles(dir, "synthetic-sealing-key", "other-generation").name(older) ||
		allow.name(older) == newPhoneAllowFiles(dir, "other-sealing-key", "synthetic-generation").name(older) {
		t.Fatal("the allow filename is not bound to the key, generation and phone")
	}

	now := time.Now().Truncate(time.Second)
	for _, file := range []struct {
		id  Handle
		age time.Duration
	}{{older, phoneAllowLifetime + time.Second}, {cutoff, phoneAllowLifetime}, {fresh, time.Hour}} {
		if err := allow.create(ctx, file.id); err != nil {
			t.Fatal("create allow file")
		}
		if err := allow.create(ctx, file.id); err == nil {
			t.Fatal("creation replaced an existing allow file")
		}
		path := filepath.Join(dir, allow.name(file.id))
		if info, err := os.Stat(path); err != nil || info.Size() != 0 || info.Mode().Perm() != 0600 {
			t.Fatal("allow file must be empty and private")
		}
		last := now.Add(-file.age)
		if err := os.Chtimes(path, last, last); err != nil {
			t.Fatal("age the disposable allow file")
		}
	}
	allow.prune(ctx, now)
	if allow.check(ctx, older) == nil || allow.check(ctx, cutoff) != nil || allow.check(ctx, fresh) != nil {
		t.Fatal("cleanup did not remove only files strictly older than 31 days")
	}
}

func TestPhoneAllowFilesRefuseAnUnlinkedOpenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "allow")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDONLY, 0600)
	if err != nil {
		t.Fatal("open the disposable allow file")
	}
	defer func() { _ = file.Close() }()
	if err := checkPhoneAllowFD(int(file.Fd())); err != nil {
		t.Fatal("the linked regular file was refused")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal("unlink the file while its descriptor is open")
	}
	if err := checkPhoneAllowFD(int(file.Fd())); !errors.Is(err, portal.ErrDenied) {
		t.Fatal("an already-open file authorized after unlink")
	}
}

func TestPhoneAllowFilesBoundHungCalls(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	allow := newPhoneAllowFiles(dir, "synthetic-sealing-key", "synthetic-generation")
	id := Handle{1}
	if err := allow.create(ctx, id); err != nil || allow.check(ctx, id) != nil {
		t.Fatal("create the readable control file")
	}
	blocked := make(chan struct{})
	defer close(blocked)
	entered := make(chan struct{}, phoneAllowWorkers)
	exited := make(chan struct{}, phoneAllowWorkers)
	allow.openDir = func(path string) (*os.File, error) {
		entered <- struct{}{}
		<-blocked
		defer func() { exited <- struct{}{} }()
		return openPhoneAllowDir(path)
	}
	for range phoneAllowWorkers {
		start := time.Now()
		if err := allow.check(ctx, id); err == nil || time.Since(start) > 500*time.Millisecond {
			t.Fatal("a stalled check allowed the phone or exceeded 500 ms")
		}
		select {
		case <-entered:
		default:
			t.Fatal("the fixture did not stall inside a filesystem check")
		}
	}
	start := time.Now()
	if allow.check(ctx, id) == nil || time.Since(start) >= phoneAllowWait ||
		len(allow.workers) != phoneAllowWorkers || len(exited) != 0 {
		t.Fatal("the full worker cap did not refuse immediately")
	}
}

func TestPhoneAllowFilesRefuseOnBothReplicas(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, kind := range []string{"empty-directory", "missing-directory", "no-permission", "unreadable-file", "hanging-directory", "symlink", "wrong-type"} {
		t.Run(kind, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			allow := f.replica[0].gate.store.allow
			dir := allow.dir
			path := filepath.Join(dir, allow.name(auth.phone))
			switch kind {
			case "empty-directory", "missing-directory":
				saved := dir + "-saved"
				if err := os.Rename(dir, saved); err != nil {
					t.Fatal("move the disposable allow directory")
				}
				t.Cleanup(func() {
					if kind == "empty-directory" {
						_ = os.Remove(dir)
					}
					if err := os.Rename(saved, dir); err != nil {
						t.Error("restore the disposable allow directory")
					}
				})
				if kind == "empty-directory" && os.Mkdir(dir, 0700) != nil {
					t.Fatal("replace the disposable allow directory with an empty directory")
				}
			case "no-permission":
				if os.Geteuid() == 0 {
					t.Skip("directory permissions require an unprivileged test user")
				}
				if os.Chmod(dir, 0000) != nil {
					t.Fatal("make the disposable allow directory unreadable")
				}
				t.Cleanup(func() {
					if os.Chmod(dir, 0700) != nil {
						t.Error("restore allow directory permissions")
					}
				})
			case "unreadable-file":
				if os.Geteuid() == 0 {
					t.Skip("file permissions require an unprivileged test user")
				}
				if os.Chmod(path, 0000) != nil {
					t.Fatal("make the disposable allow file unreadable")
				}
			case "hanging-directory":
				blocked := make(chan struct{})
				t.Cleanup(func() { close(blocked) })
				for i, h := range f.replica {
					hung := newPhoneAllowFiles(dir, "synthetic-sealing-key", allow.generation)
					// Use the same filename for the valid row on each copy.
					hung.key = f.db.store[i].allow.key
					hung.openDir = func(path string) (*os.File, error) {
						<-blocked
						return openPhoneAllowDir(path)
					}
					h.gate.store.allow = hung
				}
			case "symlink", "wrong-type":
				if os.Remove(path) != nil {
					t.Fatal("remove the disposable allow file")
				}
				if kind == "symlink" {
					target := filepath.Join(t.TempDir(), "regular")
					if os.WriteFile(target, nil, 0600) != nil || os.Symlink(target, path) != nil {
						t.Fatal("substitute a symlink to an accessible regular file")
					}
				} else if os.Mkdir(path, 0700) != nil {
					t.Fatal("substitute a directory for the allow file")
				}
			}
			f.assertPhoneOperationsRefused(t, passkey, auth)
		})
	}
}

func TestPhoneAllowFilesRemovalOrdering(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, kind := range []string{"restore-immediately", "provider-down", "unreadable-row", "deleted-row", "database-disconnect-during-removal", "busy-removal"} {
		t.Run(kind, func(t *testing.T) {
			f := db.fixture(t)
			ctx := context.Background()
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			store := f.replica[0].gate.store
			old := f.snapshotPhone(t, auth.phone)
			var expiry time.Time
			if db.admin.QueryRow(ctx, "SELECT expires_at FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]).Scan(&expiry) != nil {
				t.Fatal("read the disposable phone row's expiry")
			}
			switch kind {
			case "provider-down":
				f.provider.mode = "down"
			case "unreadable-row":
				if _, err := db.admin.Exec(ctx, "UPDATE portal.approval_phones SET payload=set_byte(payload, 0, (get_byte(payload, 0)+1)%256) WHERE phone_id=$1", auth.phone[:]); err != nil {
					t.Fatal("make the disposable phone record unreadable")
				}
			case "deleted-row":
				if _, err := db.admin.Exec(ctx, "DELETE FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]); err != nil {
					t.Fatal("delete the disposable phone row")
				}
			case "database-disconnect-during-removal":
				f.provider.mode = "down"
				hooked := false
				store.db.beforeCommit = func(context.Context) error {
					if hooked {
						if store.allow.check(ctx, auth.phone) == nil {
							t.Error("database mark ran before unlink")
						}
						f.killPhoneBackends(t)
						return portal.ErrUnavailable
					}
					hooked = true // The first commit is session and CSRF proof.
					return nil
				}
				t.Cleanup(func() { store.db.beforeCommit = nil })
			case "busy-removal":
				if !f.replica[0].gate.removals.begin(auth.phone) {
					t.Fatal("reserve a busy removal")
				}
				defer f.replica[0].gate.removals.end(auth.phone)
			}
			w := f.removePhone(auth)
			store.db.beforeCommit = nil
			switch kind {
			case "restore-immediately":
				assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusOK, "removed")
			case "provider-down", "database-disconnect-during-removal":
				assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
			default:
				assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-unproven")
			}
			if !errors.Is(store.allow.check(ctx, auth.phone), portal.ErrDenied) {
				t.Fatal("the removal did not unlink the file")
			}
			if kind == "deleted-row" {
				if _, err := db.admin.Exec(ctx, `INSERT INTO portal.approval_phones (phone_id,generation,expires_at,payload)
					VALUES ($1,$2,$3,$4)`, auth.phone[:], store.db.generation, expiry, old); err != nil {
					t.Fatal("restore the disposable deleted phone")
				}
			} else {
				f.restorePhone(t, auth.phone, old)
			}
			f.assertPhoneOperationsRefused(t, passkey, auth)
			if kind == "unreadable-row" || kind == "deleted-row" || kind == "provider-down" {
				f.restartPhoneReplicas(t)
				f.assertPhoneOperationsRefused(t, passkey, auth)
			}
		})
	}
}

func TestPhoneAllowFilesFailedUnlinkRetriesBeforeMarkOrRevoke(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	ctx := context.Background()
	passkey := newSyntheticPasskey(t)
	auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
	h := f.replica[0]
	allow := h.gate.store.allow
	path := filepath.Join(allow.dir, allow.name(auth.phone))
	// unlinkat will fail on the directory. Restore the regular marker
	// before the retry so local refusal has to work on its own.
	if os.Remove(path) != nil || os.Mkdir(path, 0700) != nil {
		t.Fatal("substitute a directory to make unlink fail")
	}
	w := f.removePhone(auth)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
	if os.Remove(path) != nil || os.WriteFile(path, nil, 0600) != nil {
		t.Fatal("restore the fixture marker for a retry")
	}
	f.assertRefused(t, f.tryPhoneOpen(t, h, passkey, auth.phone))
	f.assertRefused(t, phoneTestRequest(h, "GET", f.path, phoneAuthCookie, auth, testPhoneOrigin, nil))
	f.assertRefused(t, f.deny(0, auth))
	var marked bool
	if err := db.admin.QueryRow(ctx, "SELECT removed FROM portal.approval_phones WHERE phone_id=$1", auth.phone[:]).Scan(&marked); err != nil ||
		marked || len(f.provider.calls) != 0 {
		t.Fatal("a failed unlink allowed use or reached the mark or revocation")
	}
	h.gate.retryPhoneRemovals(ctx, Handle{}, make(map[Handle]phoneRemovalAttempt))
	f.assertStoredRemoval(t, auth.phone)
	f.assertPhoneOperationsRefused(t, passkey, auth)
}

func TestPhoneAllowFilesEnrollmentRollbackAndSlots(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	ctx := context.Background()
	s := db.store[0]
	for i := range phoneEnrollmentCap {
		auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), "synthetic-slot-"+strconv.Itoa(i))
		if err := s.allow.remove(ctx, auth.phone); err != nil {
			t.Fatal("remove the fixture's allow file without changing the row")
		}
	}
	// The three older rows have no allow files. A new enrollment still
	// fits and must create its file before its SQL commit.
	_, id, err := randomHandle()
	if err != nil {
		t.Fatal("generate disposable phone handle")
	}
	record := phoneRecord{Credential: newSyntheticPasskey(t).stored(t), Refresh: "synthetic-rollback-grant", SetupAt: db.now()}
	s.db.beforeCommit = func(ctx context.Context) error {
		if s.allow.check(ctx, id) != nil {
			t.Error("commit started before the allow file existed")
		}
		return portal.ErrUnavailable
	}
	err = s.enroll(ctx, id, func(ctx context.Context, tx pgx.Tx) error { return s.addPhone(ctx, tx, id, record) })
	s.db.beforeCommit = nil
	if !errors.Is(err, portal.ErrUnavailable) || !errors.Is(s.allow.check(ctx, id), portal.ErrDenied) {
		t.Fatal("enrollment did not roll back its allow file")
	}
	var rows int
	if err := db.admin.QueryRow(ctx, "SELECT count(*) FROM portal.approval_phones").Scan(&rows); err != nil || rows != phoneEnrollmentCap {
		t.Fatal("failed enrollment changed the original rows")
	}
	f.addPhone(t, newSyntheticPasskey(t), db.now(), "synthetic-valid-fourth-row")
}

func TestPhoneAllowFilesAnswerDispatchBoundary(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, kind := range []string{"before-final-check", "after-final-check"} {
		t.Run(kind, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			entered, release := make(chan struct{}), make(chan struct{})
			allow := f.replica[0].gate.store.allow
			if kind == "before-final-check" {
				testAllow := newPhoneAllowFiles(allow.dir, "synthetic-sealing-key", allow.generation)
				testAllow.key = allow.key
				var checks atomic.Int32
				testAllow.openDir = func(dir string) (*os.File, error) {
					// Each decide checks twice around the token lock and
					// once under the row lock. The seventh is at dispatch.
					if checks.Add(1) == 7 {
						close(entered)
						<-release
					}
					return openPhoneAllowDir(dir)
				}
				f.replica[0].gate.store.allow = testAllow
			} else {
				f.operator.onAnswer = func() bool {
					close(entered)
					<-release
					return true
				}
			}
			answer := make(chan int, 1)
			go func() { answer <- f.deny(0, auth).Code }()
			select {
			case <-entered:
			case <-time.After(2 * time.Second):
				close(release)
				t.Fatal("the answer did not reach the dispatch boundary")
			}

			removal := make(chan int, 1)
			go func() {
				removal <- phoneTestRequest(f.replica[1], "POST", "/phone/remove", phoneAuthCookie, auth, testPhoneOrigin, map[string]string{}).Code
			}()
			path := filepath.Join(allow.dir, allow.name(auth.phone))
			deadline := time.Now().Add(time.Second)
			for {
				if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
					break
				}
				if time.Now().After(deadline) {
					close(release)
					<-answer
					<-removal
					t.Fatal("removal could not unlink while an answer held the row lock")
				}
				time.Sleep(time.Millisecond)
			}
			close(release)
			status := <-answer
			<-removal
			if kind == "after-final-check" {
				if status != http.StatusOK || f.operator.writes != 1 {
					t.Fatal("the already dispatched answer did not complete once")
				}
			} else if !phoneAuthorizationRefused(status) || f.operator.writes != 0 {
				t.Fatal("removal before the final check let an answer through")
			}
			f.assertPhoneOperationsRefused(t, passkey, auth)
		})
	}
}

func TestPhoneAllowFilesFailedRemovalDoesNotRestoreAnotherPhone(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	passkey := newSyntheticPasskey(t)
	first := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
	second := f.addPhone(t, newSyntheticPasskey(t), db.now(), "synthetic-other-phone")
	old := f.snapshotPhone(t, first.phone)
	f.provider.mode = "down"
	w := f.removePhone(first)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")

	allow := f.replica[0].gate.store.allow
	secondPath := filepath.Join(allow.dir, allow.name(second.phone))
	if os.Remove(secondPath) != nil || os.Mkdir(secondPath, 0700) != nil {
		t.Fatal("make the second phone's allow file impossible to unlink")
	}
	w = f.removePhone(second)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")

	f.restorePhone(t, first.phone, old)
	f.provider.mode = ""
	f.assertPhoneOperationsRefused(t, passkey, first)
}
