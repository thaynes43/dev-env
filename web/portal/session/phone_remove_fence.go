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
	mu    sync.Mutex
	owned map[Handle]*pgx.Conn
}

func removalFenceKey(id Handle) (int32, int32) {
	hash := sha256.Sum256(append([]byte("approval/unfinished-removal/"), id[:]...))
	return int32(binary.BigEndian.Uint32(hash[:4])), int32(binary.BigEndian.Uint32(hash[4:8]))
}

func (f *phoneRemovalFence) pin(ctx context.Context, pool *pgxpool.Pool, id Handle) {
	if !f.mu.TryLock() {
		return
	}
	defer f.mu.Unlock()
	if conn := f.owned[id]; conn != nil {
		if conn.Ping(ctx) == nil {
			return
		}
		delete(f.owned, id)
		_ = conn.Close(ctx)
	}
	if len(f.owned) >= maxPhoneRemovalFences || ctx.Err() != nil {
		return
	}
	conn, err := pgx.ConnectConfig(ctx, pool.Config().ConnConfig)
	if err != nil {
		return
	}
	hi, lo := removalFenceKey(id)
	var held bool
	if err := conn.QueryRow(ctx, "SELECT pg_catalog.pg_try_advisory_lock_shared($1,$2)", hi, lo).Scan(&held); err != nil || !held {
		_ = conn.Close(ctx)
		return
	}
	if f.owned == nil {
		f.owned = make(map[Handle]*pgx.Conn)
	}
	f.owned[id] = conn
}

func (f *phoneRemovalFence) unpin(ctx context.Context, id Handle, pending func(Handle) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if conn := f.owned[id]; conn != nil && !pending(id) {
		delete(f.owned, id)
		_ = conn.Close(ctx)
	}
}

func (f *phoneRemovalFence) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for _, conn := range f.owned {
		_ = conn.Close(ctx)
	}
	clear(f.owned)
}

func phoneRemovalFenced(ctx context.Context, tx pgx.Tx, id Handle) (bool, error) {
	hi, lo := removalFenceKey(id)
	var fenced bool
	// A conflicting lock also fences the phone. A waiting lock counts even
	// if the holder left between pg_locks sampling the lock and wait queues.
	err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_locks
		WHERE locktype='advisory' AND objsubid=2
		  AND database=(SELECT oid FROM pg_catalog.pg_database WHERE datname=current_database())
		  AND classid=($1::bigint)::oid AND objid=($2::bigint)::oid
	)`, int64(uint32(hi)), int64(uint32(lo))).Scan(&fenced)
	if err != nil {
		return false, portal.ErrUnavailable
	}
	return fenced, nil
}
