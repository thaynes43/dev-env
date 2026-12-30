package session

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

const maxPhoneRemovalFences = 16

// Each pending fence has its own connection. A failed query or connection
// teardown for one phone cannot release another phone's session lock.
type phoneRemovalFence struct {
	mu     sync.Mutex
	owned  map[Handle]*phoneFenceConnection
	closed bool
}

type phoneFenceConnection struct {
	mu   sync.Mutex
	conn *pgx.Conn
}

func removalFenceKey(id Handle) (int32, int32) {
	hash := sha256.Sum256(append([]byte("approval/unfinished-removal/"), id[:]...))
	return int32(binary.BigEndian.Uint32(hash[:4])), int32(binary.BigEndian.Uint32(hash[4:8]))
}

type phoneFenceSecret [sha256.Size]byte

func (phoneFenceSecret) String() string     { return "[phone fence key]" }
func (s phoneFenceSecret) GoString() string { return s.String() }

func newPhoneFenceSecret(sealingKey string) phoneFenceSecret {
	mac := hmac.New(sha256.New, []byte(sealingKey))
	_, _ = mac.Write([]byte("dev-env/approval/removal-fence/v1"))
	return phoneFenceSecret(mac.Sum(nil))
}

func (s phoneFenceSecret) key(id Handle) (int32, int32) {
	mac := hmac.New(sha256.New, s[:])
	_, _ = mac.Write(id[:])
	sum := mac.Sum(nil)
	return int32(binary.BigEndian.Uint32(sum[:4])), int32(binary.BigEndian.Uint32(sum[4:8]))
}

// reserve returns a locked entry. Database operations on it do not occupy
// the mutex guarding other phones' entries.
func (f *phoneRemovalFence) reserve(id Handle) *phoneFenceConnection {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	if entry := f.owned[id]; entry != nil {
		if entry.mu.TryLock() {
			return entry
		}
		return nil
	}
	if len(f.owned) >= maxPhoneRemovalFences {
		return nil
	}
	if f.owned == nil {
		f.owned = make(map[Handle]*phoneFenceConnection)
	}
	entry := &phoneFenceConnection{}
	entry.mu.Lock()
	f.owned[id] = entry
	return entry
}

// The connection identity lets retries detect replacement even if another
// request recovered the fence first. Callers must not use the connection.
func (f *phoneRemovalFence) pin(ctx context.Context, store phoneStore, id Handle) *pgx.Conn {
	if ctx.Err() != nil {
		return nil
	}
	entry := f.reserve(id)
	if entry == nil {
		return nil
	}
	defer entry.mu.Unlock()
	if entry.conn != nil {
		if entry.conn.Ping(ctx) == nil {
			return entry.conn
		}
		_ = entry.conn.Close(ctx)
		entry.conn = nil
	}
	conn, err := pgx.ConnectConfig(ctx, store.removalPool.Config().ConnConfig)
	if err == nil {
		hi, lo := removalFenceKey(id)
		privateHi, privateLo := store.fenceSecret.key(id)
		var held, privateHeld bool
		// The private key keeps a fence in our own session when a user
		// holds the public key exclusively and later releases it. That
		// release cannot let a pre-removal refresh persist as active.
		if err := conn.QueryRow(ctx, `SELECT pg_catalog.pg_try_advisory_lock_shared($1,$2),
			pg_catalog.pg_try_advisory_lock_shared($3,$4)`, privateHi, privateLo, hi, lo).Scan(&privateHeld, &held); err == nil && (held || privateHeld) {
			entry.conn = conn
			return conn
		}
		_ = conn.Close(ctx)
	}
	f.release(id, entry)
	return nil
}

func (f *phoneRemovalFence) release(id Handle, entry *phoneFenceConnection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.owned[id] == entry {
		delete(f.owned, id)
	}
}

func (f *phoneRemovalFence) unpin(ctx context.Context, id Handle, pending func(Handle) bool) {
	f.mu.Lock()
	entry := f.owned[id]
	f.mu.Unlock()
	if entry == nil {
		return
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	// Keep the pending check and detachment in the same critical section
	// as reserve. A concurrent promotion can retain this fence or reserve a
	// replacement once the old entry is detached.
	f.mu.Lock()
	detached := f.owned[id] == entry && !pending(id)
	if detached {
		delete(f.owned, id)
	}
	f.mu.Unlock()
	if detached && entry.conn != nil {
		_ = entry.conn.Close(ctx)
		entry.conn = nil
	}
}

func (f *phoneRemovalFence) close() {
	f.mu.Lock()
	entries := f.owned
	f.owned, f.closed = nil, true
	f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, entry := range entries {
		entry.mu.Lock()
		if entry.conn != nil {
			_ = entry.conn.Close(ctx)
			entry.conn = nil
		}
		entry.mu.Unlock()
	}
}

// All lock modes and waiters fence a phone. The two-int namespace
// is separate from the bigint transaction lock used for token refresh.
const phoneRemovalFenceQuery = `SELECT EXISTS (
	SELECT 1 FROM pg_catalog.pg_locks
	WHERE locktype='advisory' AND objsubid=2
	  AND database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database())
	  AND (classid,objid) IN ((($1::bigint)::oid,($2::bigint)::oid), (($3::bigint)::oid,($4::bigint)::oid))
)`

func (s phoneStore) removalFenced(ctx context.Context, tx pgx.Tx, id Handle) (bool, error) {
	hi, lo := removalFenceKey(id)
	privateHi, privateLo := s.fenceSecret.key(id)
	var fenced bool
	err := tx.QueryRow(ctx, phoneRemovalFenceQuery, int64(uint32(hi)), int64(uint32(lo)),
		int64(uint32(privateHi)), int64(uint32(privateLo))).Scan(&fenced)
	if err != nil {
		return false, portal.ErrUnavailable
	}
	return fenced, nil
}
