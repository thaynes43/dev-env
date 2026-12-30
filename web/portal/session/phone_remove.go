package session

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

const phoneRemovalInterval = 5 * time.Second

type pendingPhoneGrant struct {
	token string
	end   time.Time
}

func (pendingPhoneGrant) String() string     { return "[pending phone grant]" }
func (p pendingPhoneGrant) GoString() string { return p.String() }

// Keep only unfinished revocations in memory. A writable-database rollback
// cannot erase this replica's pending token or stop it retrying with Authentik.
type phoneRemovals struct {
	mu    sync.Mutex
	items map[Handle][]pendingPhoneGrant
}

func (*phoneRemovals) String() string { return "[pending phone removals]" }

func newPhoneRemovals() *phoneRemovals {
	return &phoneRemovals{items: make(map[Handle][]pendingPhoneGrant)}
}

func (p *phoneRemovals) contains(id Handle) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.items[id]) != 0
}

func (p *phoneRemovals) remember(id Handle, token string, end time.Time) {
	if token == "" {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, grant := range p.items[id] {
		if grant.token == token {
			return
		}
	}
	p.items[id] = append(p.items[id], pendingPhoneGrant{token, end})
}

func (p *phoneRemovals) grants(id Handle) []pendingPhoneGrant {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]pendingPhoneGrant(nil), p.items[id]...)
}

func (p *phoneRemovals) forget(id Handle, token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, grant := range p.items[id] {
		if grant.token == token {
			grants := p.items[id]
			grants[i] = grants[len(grants)-1]
			grants[len(grants)-1] = pendingPhoneGrant{}
			p.items[id] = grants[:len(grants)-1]
			break
		}
	}
	if len(p.items[id]) == 0 {
		delete(p.items, id)
	}
}

func (p *phoneRemovals) ids() []Handle {
	p.mu.Lock()
	defer p.mu.Unlock()
	ids := make([]Handle, 0, len(p.items))
	for id := range p.items {
		ids = append(ids, id)
	}
	return ids
}

func (g phoneGate) remove(ctx context.Context, id Handle) (bool, error) {
	record, err := g.store.markPhoneRemoved(ctx, id)
	if err != nil {
		// A previously accepted removal can still finish if its row vanished.
		if !g.removals.contains(id) {
			return false, err
		}
	} else {
		g.removals.remember(id, record.Refresh, record.SetupAt.Add(phoneLifetime))
	}
	return true, g.proveRemoval(context.WithoutCancel(ctx), id)
}

func (g phoneGate) retryRemovals(ctx context.Context) {
	ticker := time.NewTicker(phoneRemovalInterval)
	defer ticker.Stop()
	var after Handle
	for ctx.Err() == nil {
		after = g.retryPhoneRemovals(ctx, after)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (g phoneGate) retryPhoneRemovals(ctx context.Context, after Handle) Handle {
	// Recover database-backed tombstones after a process restart. Awaiting
	// work remembered locally still runs if the database list was rolled back.
	ids, err := g.store.pendingPhoneIDs(ctx, after)
	if err == nil {
		after = Handle{}
		if len(ids) == 16 {
			after = ids[len(ids)-1]
		}
	}
	seen := make(map[Handle]bool, len(ids))
	for _, id := range append(ids, g.removals.ids()...) {
		if ctx.Err() != nil {
			break
		}
		if !seen[id] {
			seen[id] = true
			_ = g.proveRemoval(ctx, id)
		}
	}
	return after
}

func (g phoneGate) proveRemoval(ctx context.Context, id Handle) error {
	var proof error
	err := g.store.db.run(ctx, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockPhoneToken(ctx, tx, id); err != nil {
			return err
		}
		record, err := g.store.getPhone(ctx, tx, id, true)
		onDisk := err == nil
		if err != nil && !errors.Is(err, portal.ErrDenied) {
			return err
		}
		if onDisk && !record.Removed {
			if !g.removals.contains(id) {
				// The untrusted SQL list cannot cause an active grant to
				// be revoked. A real mark or local pending intent is needed.
				return portal.ErrDenied
			}
			record.Removed = true
			if err := g.store.updatePhone(ctx, tx, id, record); err != nil {
				return err
			}
		}
		if onDisk {
			g.removals.remember(id, record.Refresh, record.SetupAt.Add(phoneLifetime))
		}
		// At most two grant proofs per transaction. A refresh concurrent with
		// removal can leave both its original and replacement to prove.
		for i, grant := range g.removals.grants(id) {
			if i == 2 || ctx.Err() != nil {
				proof = portal.ErrUnavailable
				break
			}
			tokens, err := g.identity.revokeAndProve(ctx, grant.token)
			if err == nil {
				g.removals.forget(id, grant.token)
				continue
			}
			proof = portal.ErrUnavailable
			if tokens.refresh == "" || tokens.refresh == grant.token || !g.store.db.now().Before(grant.end) {
				continue
			}
			// A failed proof may itself have rotated a still-working grant.
			g.removals.remember(id, tokens.refresh, grant.end)
			g.removals.forget(id, grant.token)
			if onDisk && record.Refresh == grant.token {
				record.Refresh = tokens.refresh
				if err := g.store.updatePhone(ctx, tx, id, record); err != nil {
					return err
				}
			}
		}
		if !onDisk || record.Revoked || proof != nil || g.removals.contains(id) {
			return nil
		}
		record.Revoked, record.Refresh = true, ""
		return g.store.updatePhone(ctx, tx, id, record)
	})
	if err != nil {
		return err
	}
	return proof
}
