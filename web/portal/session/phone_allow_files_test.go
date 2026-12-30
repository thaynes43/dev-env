package session

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sys/unix"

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
	drainBy := time.Now().Add(2 * time.Second)
	for len(allow.workers) != 0 && time.Now().Before(drainBy) {
		time.Sleep(time.Millisecond)
	}
	if len(allow.workers) != 0 {
		t.Fatal("prune kept a worker after the deadline on healthy storage")
	}
	if allow.check(ctx, older) == nil || allow.check(ctx, cutoff) != nil || allow.check(ctx, fresh) != nil {
		t.Fatal("cleanup did not remove only files strictly older than 31 days")
	}
}

func TestPhoneAllowFilesPruneInBatches(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	allow := newPhoneAllowFiles(dir, "synthetic-sealing-key", "synthetic-generation")
	now := time.Now()
	old := now.Add(-phoneAllowLifetime - time.Hour)
	const files = 96
	for i := range files {
		path := filepath.Join(dir, allow.name(Handle{byte(i)}))
		if os.WriteFile(path, nil, 0600) != nil || os.Chtimes(path, old, old) != nil {
			t.Fatal("create and age disposable allow files")
		}
	}
	count := func() int {
		t.Helper()
		files, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal("read disposable allow directory")
		}
		return len(files)
	}
	allow.prune(ctx, now)
	if remaining := count(); remaining == 0 || remaining == files {
		t.Fatalf("one prune pass should remove some of %d expired files, got %d remaining", files, remaining)
	}
	for range files {
		allow.prune(ctx, now)
		if count() == 0 {
			break
		}
	}
	if count() != 0 {
		t.Fatal("bounded prune passes did not finish deleting expired files")
	}

	// Age only the entries after a fresh prefix in directory order.
	// Reopening at offset zero on every pass would strand these entries.
	for i := range files {
		if err := os.WriteFile(filepath.Join(dir, allow.name(Handle{byte(i)})), nil, 0600); err != nil {
			t.Fatal("create disposable fresh allow files")
		}
	}
	stream, err := os.Open(dir)
	if err != nil {
		t.Fatal("open disposable allow directory")
	}
	names, err := stream.Readdirnames(-1)
	if closeErr := stream.Close(); err != nil || closeErr != nil || len(names) != files {
		t.Fatal("read the disposable entries in directory order")
	}
	for _, name := range names[files/2:] {
		if err := os.Chtimes(filepath.Join(dir, name), old, old); err != nil {
			t.Fatal("age disposable allow files after the fresh prefix")
		}
	}
	for range files {
		allow.prune(ctx, time.Now())
		if count() == files/2 {
			return
		}
	}
	t.Fatal("bounded prune passes did not advance past the fresh prefix")
}

// Interrupt a prune pass at a deterministic entry boundary.
type phonePruneTestContext struct {
	context.Context
	cancel context.CancelFunc
	visits int
}

func (c *phonePruneTestContext) Err() error {
	if c.visits == 1 {
		c.cancel()
	}
	c.visits++
	return c.Context.Err()
}

func TestPhoneAllowFilesPruneResumesInterruptedBatch(t *testing.T) {
	dir := t.TempDir()
	allow := newPhoneAllowFiles(dir, "synthetic-sealing-key", "synthetic-generation")
	now := time.Now()
	for i := range 8 {
		path := filepath.Join(dir, allow.name(Handle{byte(i)}))
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal("create a disposable allow file")
		}
	}
	stream, err := openPhoneAllowDir(dir)
	if err != nil {
		t.Fatal("open the disposable allow directory")
	}
	defer func() { _ = stream.Close() }()
	names, err := stream.Readdirnames(-1)
	if err != nil || len(names) != 8 {
		t.Fatal("read disposable entries in directory order")
	}
	last := filepath.Join(dir, names[len(names)-1])
	old := now.Add(-phoneAllowLifetime - time.Hour)
	if err := os.Chtimes(last, old, old); err != nil {
		t.Fatal("age only the entry after the fresh prefix")
	}
	for range names {
		ctx, cancel := context.WithCancel(context.Background())
		err := allow.pruneBatch(&phonePruneTestContext{Context: ctx, cancel: cancel}, stream, now)
		cancel()
		if err != nil {
			t.Fatal("prune a disposable batch")
		}
	}
	if _, err := os.Stat(last); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("interrupted prune passes got stuck at the fresh prefix")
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
	err := allow.check(ctx, id)
	if elapsed := time.Since(start); !errors.Is(err, portal.ErrUnavailable) ||
		elapsed < phoneAllowWait || elapsed > 500*time.Millisecond ||
		len(allow.workers) != phoneAllowWorkers || len(exited) != 0 {
		t.Fatalf("the full worker cap should refuse at the deadline, took %v", elapsed)
	}
}

func TestPhoneAllowFilesWaitForWorker(t *testing.T) {
	ctx := context.Background()
	allow := newPhoneAllowFiles(t.TempDir(), "synthetic-sealing-key", "synthetic-generation")
	id := Handle{1}
	if err := allow.create(ctx, id); err != nil {
		t.Fatal("create the readable control file")
	}
	for range phoneAllowWorkers {
		allow.workers <- struct{}{}
	}
	defer func() {
		for range phoneAllowWorkers - 1 {
			<-allow.workers
		}
	}()
	result := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		close(started)
		result <- allow.check(ctx, id)
	}()
	<-started
	select {
	case err := <-result:
		<-allow.workers
		t.Fatalf("the operation returned before a slot became free: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	<-allow.workers
	if err := <-result; err != nil {
		t.Fatal("the operation failed after a slot became free within its deadline")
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

func TestPhoneAllowFilesFailedUnlinkMarksForOtherReplica(t *testing.T) {
	db := newPhoneDBFixture(t)
	f := db.fixture(t)
	ctx := context.Background()
	passkey := newSyntheticPasskey(t)
	auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
	allow := f.replica[0].gate.store.allow
	path := filepath.Join(allow.dir, allow.name(auth.phone))
	// unlinkat will fail on the directory. Restore the regular marker
	// before checking refusal so both replicas can read the marker.
	if os.Remove(path) != nil || os.Mkdir(path, 0700) != nil {
		t.Fatal("substitute a directory to make unlink fail")
	}
	w := f.removePhone(auth)
	assertPhoneRemovalState(t, w.Code, w.Body.Bytes(), http.StatusServiceUnavailable, "removal-pending")
	if os.Remove(path) != nil || os.WriteFile(path, nil, 0600) != nil {
		t.Fatal("restore the fixture marker for a retry")
	}
	f.assertPhoneOperationsRefused(t, passkey, auth)
	record, err := f.replica[1].gate.readPhoneForRemoval(ctx, auth.phone)
	if err != nil || !record.Removed || record.Revoked || len(f.provider.calls) != 0 {
		t.Fatal("a failed unlink must commit a sealed removal mark and leave revocation pending")
	}
	h, err := newPhoneHTTP(db.store[0], f.replica[0].provider, f.replica[0].verifier, f.operator, testPhoneOrigin)
	if err != nil {
		t.Fatal("restart the disposable replica that requested removal")
	}
	f.replica[0] = h
	f.assertPhoneOperationsRefused(t, passkey, auth)
	f.replica[1].gate.retryPhoneRemovals(ctx, Handle{}, make(map[Handle]phoneRemovalAttempt))
	if !errors.Is(allow.check(ctx, auth.phone), portal.ErrDenied) || !f.provider.revoked[testPhoneRefresh] {
		t.Fatal("the other replica did not unlink the marker and revoke the grant from the sealed mark")
	}
	f.assertStoredRemoval(t, auth.phone)
}

func TestPhoneAllowFilesRotationSurvivesStorageFailure(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, failure := range []string{"timeout", "full-cap", "io-error"} {
		t.Run(failure, func(t *testing.T) {
			f := db.fixture(t)
			passkey := newSyntheticPasskey(t)
			auth := f.addPhone(t, passkey, db.now(), testPhoneRefresh)
			const replacement = "synthetic-rotation-after-storage-failure"
			f.provider.replacement[testPhoneRefresh] = replacement
			allow := f.replica[0].gate.store.allow
			fault := newPhoneAllowFiles(allow.dir, "synthetic-sealing-key", allow.generation)
			fault.key = allow.key
			f.replica[0].gate.store.allow = fault
			blocked := make(chan struct{})
			var calls atomic.Int32
			fault.openDir = func(path string) (*os.File, error) {
				check := calls.Add(1)
				if check == 3 && failure == "timeout" {
					<-blocked
				}
				if check == 4 && failure == "io-error" {
					return nil, unix.EIO
				}
				return openPhoneAllowDir(path)
			}
			if failure == "full-cap" {
				f.provider.onRefresh = func(_ context.Context, token string) {
					if token == testPhoneRefresh {
						for range phoneAllowWorkers {
							fault.workers <- struct{}{}
						}
					}
				}
			}
			w := f.tryPhoneOpen(t, f.replica[0], passkey, auth.phone)
			close(blocked)
			if failure == "full-cap" {
				for range phoneAllowWorkers {
					<-fault.workers
				}
			}
			if w.Code != http.StatusServiceUnavailable {
				t.Errorf("open during a rotation storage failure returned %d, want 503", w.Code)
			}
			id := auth.phone
			record, err := f.replica[1].gate.readPhoneForRemoval(context.Background(), id)
			if err != nil || record.Removed || record.Refresh != replacement || f.replica[0].gate.removals.contains(id) {
				t.Error("storage failure during rotation should persist the replacement on an active phone")
			}
			if err := allow.check(context.Background(), id); err != nil {
				t.Error("storage failure during rotation removed the allow file")
			}
			for i, replica := range f.replica {
				if w := f.tryPhoneOpen(t, replica, passkey, id); w.Code != http.StatusOK {
					t.Errorf("replica %d could not reopen after storage recovered, got %d", i+1, w.Code)
				}
			}
			if got := f.provider.refreshes; len(got) != 3 || got[1] != replacement || got[2] != replacement {
				t.Error("a normal open on each replica should use the persisted replacement")
			}
		})
	}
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
	err = (phoneGate{store: s, work: make(chan struct{}, phoneWorkConnections)}).enroll(ctx, id, func(ctx context.Context, tx pgx.Tx) error { return s.addPhone(ctx, tx, id, record) })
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

func TestPhoneAllowFilesUnconfirmedEnrollmentRevokesGrant(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, scenario := range []string{"commit-response-lost", "rolled-back"} {
		t.Run(scenario, func(t *testing.T) {
			testPhoneAllowFilesEnrollmentCommit(t, db, scenario == "commit-response-lost")
		})
	}
}

func testPhoneAllowFilesEnrollmentCommit(t *testing.T, db *phoneDBFixture, committed bool) {
	t.Helper()
	f := db.fixture(t)
	ctx := context.Background()
	h := f.replica[0]
	s := h.gate.store

	// Use a pool with one connection so the pre-commit hook can commit its
	// transaction on the wire, then surface the failure through the normal handler.
	var conn *pgx.Conn
	config := s.db.pool.Config()
	config.MaxConns = 1
	config.AfterConnect = func(_ context.Context, connected *pgx.Conn) error {
		conn = connected
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal("open the disposable enrollment pool")
	}
	t.Cleanup(pool.Close)
	store := *s.db
	store.pool = pool
	h.gate.store.db = &store
	text, key, setup, err := h.preparePhoneSession(phoneSetupCookie, Handle{})
	if err != nil {
		t.Fatal("prepare the disposable setup session")
	}
	setup.Created, setup.Refresh, setup.SetupAccess = db.now(), testPhoneRefresh, testPhoneAccess
	if err := store.run(ctx, func(ctx context.Context, tx pgx.Tx) error { return s.putSession(ctx, tx, key, setup, true) }); err != nil {
		t.Fatal("seal the disposable setup session")
	}
	browser := phoneTestSession{text: text, csrf: setup.CSRF}
	passkey := newSyntheticPasskey(t)
	registration := func(replica *phoneHTTP) (Handle, map[string]any) {
		t.Helper()
		options := phoneOptions(t, phoneTestRequest(replica, "POST", "/phone/setup/begin", phoneSetupCookie, browser, testPhoneOrigin, nil))
		id, ok := phoneHandle(json.RawMessage(strconv.Quote(options.Options.PublicKey.User.ID)))
		if !ok {
			t.Fatal("the registration did not return a phone ID")
		}
		return id, map[string]any{
			"challenge": options.ID, "phone": options.Options.PublicKey.User.ID,
			"credential": passkey.registration(t, options.Options.PublicKey.Challenge, testPhoneOrigin),
		}
	}
	id, body := registration(h)
	store.beforeCommit = func(ctx context.Context) error {
		if s.allow.check(ctx, id) != nil {
			return nil
		}
		if committed {
			if tag, err := conn.Exec(ctx, "COMMIT"); err != nil || tag.String() != "COMMIT" {
				t.Fatal("commit the disposable enrollment before simulating the lost result")
			}
		}
		return portal.ErrUnavailable
	}
	w := phoneTestRequest(h, "POST", "/phone/setup/finish", phoneSetupCookie, browser, testPhoneOrigin, body)
	store.beforeCommit = nil
	if w.Code != http.StatusServiceUnavailable || !errors.Is(s.allow.check(ctx, id), portal.ErrDenied) {
		t.Fatal("enrollment with an unknown commit result should refuse and remove the file")
	}
	if !committed {
		newID, retry := registration(f.replica[1])
		if w := phoneTestRequest(f.replica[1], "POST", "/phone/setup/finish", phoneSetupCookie, browser, testPhoneOrigin, retry); w.Code != http.StatusOK {
			t.Fatalf("registration after rollback returned %d, want 200", w.Code)
		}
		h.gate.retryPhoneRemovals(ctx, Handle{}, make(map[Handle]phoneRemovalAttempt))
		if f.provider.revoked[testPhoneRefresh] || f.tryPhoneOpen(t, h, passkey, newID).Code != http.StatusOK {
			t.Fatal("removal of the rolled-back enrollment revoked the successful retry")
		}
		return
	}
	if record, err := f.replica[1].gate.readPhoneForRemoval(ctx, id); err != nil || record.Refresh != testPhoneRefresh {
		t.Fatal("the lost result fixture did not leave the committed enrollment")
	}
	for i, replica := range f.replica {
		if w := f.tryPhoneOpen(t, replica, passkey, id); !phoneAuthorizationRefused(w.Code) {
			t.Errorf("replica %d opened an unconfirmed enrollment", i+1)
		}
	}
	f.replica[1].gate.retryPhoneRemovals(ctx, Handle{}, make(map[Handle]phoneRemovalAttempt))
	if !f.provider.revoked[testPhoneRefresh] {
		t.Fatal("removal work did not revoke the unconfirmed enrollment's refresh grant")
	}
	f.assertStoredRemoval(t, id)
}

func TestPhoneAllowFilesAnswerRechecksAfterOperatorRead(t *testing.T) {
	db := newPhoneDBFixture(t)
	for _, state := range []string{"open", "already-answered"} {
		t.Run(state, func(t *testing.T) {
			f := db.fixture(t)
			auth := f.addPhone(t, newSyntheticPasskey(t), db.now(), testPhoneRefresh)
			if state == "already-answered" {
				if w := f.deny(1, auth); w.Code != http.StatusOK {
					t.Fatal("set up an existing answer on the other replica")
				}
			}
			f.operator.onRead = func() {
				if err := f.replica[1].gate.store.allow.remove(context.Background(), auth.phone); err != nil {
					t.Fatal("unlink the allow file while the operator read is in progress")
				}
			}
			if w := f.deny(0, auth); w.Code != http.StatusForbidden {
				t.Errorf("answer after unlink during the operator read returned %d, want 403", w.Code)
			}
			if state == "already-answered" {
				if f.operator.writes != 1 {
					t.Fatal("the finished answer was sent again")
				}
				return
			}
			s := f.replica[1].gate.store
			err := s.db.run(context.Background(), func(ctx context.Context, tx pgx.Tx) error {
				_, found, err := s.answerIntent(ctx, tx, phoneAnswerKey(f.ask.ID))
				if found {
					t.Error("answer reserved an intent after the allow file was removed")
				}
				return err
			})
			if err != nil || f.operator.writes != 0 {
				t.Fatal("answer crossed the operator write boundary")
			}
		})
	}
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
					// once under the row lock. The first also checks after
					// the operator read. The eighth check is at dispatch.
					if checks.Add(1) == 8 {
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
