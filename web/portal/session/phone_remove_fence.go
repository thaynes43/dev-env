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

// A session advisory lock puts a pending removal outside the SQL rows a
// replay can replace. All replicas see it on the same database primary.
// Keep one separate connection per server, regardless of the phone count,
// so unfinished removals do not borrow a normal transaction pool slot.
type phoneRemovalFence struct {
	mu    sync.Mutex
	conn  *pgx.Conn
	owned map[Handle]bool
}

func removalFenceKey(id Handle) (int32, int32) {
	hash := sha256.Sum256(append([]byte("approval/unfinished-removal/"), id[:]...))
	return int32(binary.BigEndian.Uint32(hash[:4])), int32(binary.BigEndian.Uint32(hash[4:8]))
}

func (f *phoneRemovalFence) pin(ctx context.Context, pool *pgxpool.Pool, id Handle) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conn != nil && f.conn.IsClosed() {
		f.conn = nil
		f.owned = nil
	}
	if f.conn == nil {
		conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
		if err != nil {
			return portal.ErrUnavailable
		}
		f.conn = conn
		f.owned = make(map[Handle]bool)
	}
	// Refresh the connection's state even when this process already took
	// the lock. A dead backend forfeits all of its session locks.
	if f.owned[id] {
		if f.conn.Ping(ctx) == nil {
			return nil
		}
		f.closeLocked()
		return portal.ErrUnavailable
	}
	hi, lo := removalFenceKey(id)
	if _, err := f.conn.Exec(ctx, "SELECT pg_catalog.pg_advisory_lock_shared($1,$2)", hi, lo); err != nil {
		f.closeLocked()
		return portal.ErrUnavailable
	}
	f.owned[id] = true
	return nil
}

func (f *phoneRemovalFence) unpin(ctx context.Context, id Handle, pending func(Handle) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conn == nil || !f.owned[id] || pending(id) {
		return
	}
	hi, lo := removalFenceKey(id)
	if _, err := f.conn.Exec(ctx, "SELECT pg_catalog.pg_advisory_unlock_shared($1,$2)", hi, lo); err != nil {
		f.closeLocked()
		return
	}
	delete(f.owned, id)
	if len(f.owned) == 0 {
		f.closeLocked()
	}
}

func (f *phoneRemovalFence) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closeLocked()
}

func (f *phoneRemovalFence) closeLocked() {
	if f.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = f.conn.Close(ctx)
		f.conn = nil
		f.owned = nil
	}
}

func phoneRemovalFenced(ctx context.Context, tx pgx.Tx, id Handle) (bool, error) {
	hi, lo := removalFenceKey(id)
	var fenced bool
	// The two-int advisory key uses objsubid=2. It is distinct from
	// the per-phone bigint transaction lock that serializes token use.
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_locks
		WHERE locktype='advisory' AND mode='ShareLock' AND granted AND objsubid=2
		  AND database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database())
		  AND classid=($1::bigint)::oid AND objid=($2::bigint)::oid
	)`, int64(uint32(hi)), int64(uint32(lo))).Scan(&fenced)
	if err != nil {
		return false, portal.ErrUnavailable
	}
	return fenced, nil
}
