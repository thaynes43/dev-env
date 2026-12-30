package session

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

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

func (f *phoneRemovalFence) pin(ctx context.Context, pool *pgxpool.Pool, id Handle) {
	if ctx.Err() != nil {
		return
	}
	entry := f.reserve(id)
	if entry == nil {
		return
	}
	defer entry.mu.Unlock()
	if entry.conn != nil {
		if entry.conn.Ping(ctx) == nil {
			return
		}
		_ = entry.conn.Close(ctx)
		entry.conn = nil
	}
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err == nil {
		hi, lo := removalFenceKey(id)
		var held bool
		if err := conn.QueryRow(ctx, "SELECT pg_catalog.pg_try_advisory_lock_shared($1,$2)", hi, lo).Scan(&held); err == nil && held {
			entry.conn = conn
			return
		}
		_ = conn.Close(ctx)
	}
	f.release(id, entry)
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
	if !pending(id) {
		f.release(id, entry)
		if entry.conn != nil {
			_ = entry.conn.Close(ctx)
			entry.conn = nil
		}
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
	  AND classid=($1::bigint)::oid AND objid=($2::bigint)::oid
)`

func phoneRemovalFenced(ctx context.Context, tx pgx.Tx, id Handle) (bool, error) {
	hi, lo := removalFenceKey(id)
	var fenced bool
	err := tx.QueryRow(ctx, phoneRemovalFenceQuery, int64(uint32(hi)), int64(uint32(lo))).Scan(&fenced)
	if err != nil {
		return false, portal.ErrUnavailable
	}
	return fenced, nil
}
