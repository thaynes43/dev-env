package session

import (
	"context"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/thaynes43/dev-env/web/portal"
)

const (
	phoneRemovalInterval   = 5 * time.Second
	phoneRemovalMaxBackoff = 5 * time.Minute
	phoneUnfencedBackoff   = time.Minute
	phoneRemovalDBWait     = 250 * time.Millisecond
	maxUnopenedRemovals    = 4
)

type phoneRemovalAttempt struct {
	delay time.Duration
	due   time.Time
	fence *pgx.Conn
}

func (p phoneRemovalAttempt) retryAt(now time.Time, fenced bool) phoneRemovalAttempt {
	limit := phoneRemovalMaxBackoff
	if !fenced {
		limit = phoneUnfencedBackoff
	}
	delay := min(max(2*p.delay, phoneRemovalInterval), limit)
	return phoneRemovalAttempt{delay: delay, due: now.Add(delay)}
}

type pendingPhoneGrant struct {
	token  string
	proved bool
}

func (pendingPhoneGrant) String() string     { return "[pending phone grant]" }
func (p pendingPhoneGrant) GoString() string { return p.String() }

type unopenedPhoneRemoval struct {
	expiry time.Time
	self   bool
}

// Keep only unfinished removals in memory. An empty grant list is still a
// pending removal when a verified session requested it before the row opened.
type phoneRemovals struct {
	mu       sync.Mutex
	items    map[Handle][]pendingPhoneGrant
	unopened map[Handle]unopenedPhoneRemoval
	busy     map[Handle]bool
	fence    phoneRemovalFence
}

func (*phoneRemovals) String() string { return "[pending phone removals]" }

func newPhoneRemovals() *phoneRemovals {
	return &phoneRemovals{
		items: make(map[Handle][]pendingPhoneGrant), unopened: make(map[Handle]unopenedPhoneRemoval), busy: make(map[Handle]bool),
	}
}

func (p *phoneRemovals) contains(id Handle) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, pending := p.items[id]
	return pending
}

func (p *phoneRemovals) request(id Handle, now time.Time, self bool) (Handle, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, pending := p.items[id]; pending {
		if entry, ok := p.unopened[id]; ok && self {
			entry.self = true
			p.unopened[id] = entry
		}
		return Handle{}, false
	}
	var dropped Handle
	var evicted bool
	if len(p.unopened) >= maxUnopenedRemovals {
		if !self {
			return Handle{}, false
		}
		// A sealed approval session identifies its phone even when the
		// row is absent. Setup requests supply arbitrary IDs.
		for candidate, entry := range p.unopened {
			if !entry.self {
				dropped, evicted = candidate, true
				break
			}
		}
		if !evicted {
			return Handle{}, false
		}
		delete(p.unopened, dropped)
		delete(p.items, dropped)
	}
	p.items[id] = nil
	p.unopened[id] = unopenedPhoneRemoval{expiry: now.Add(phoneLifetime), self: self}
	return dropped, evicted
}

func (p *phoneRemovals) expireUnopened(now time.Time) []Handle {
	p.mu.Lock()
	defer p.mu.Unlock()
	var expired []Handle
	for id, entry := range p.unopened {
		if !now.Before(entry.expiry) && !p.busy[id] {
			delete(p.unopened, id)
			delete(p.items, id)
			expired = append(expired, id)
		}
	}
	return expired
}

func (p *phoneRemovals) remember(id Handle, token string) (newlyPending bool) {
	if token == "" {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	grants, pending := p.items[id]
	delete(p.unopened, id)
	for _, grant := range grants {
		if grant.token == token {
			return false
		}
	}
	p.items[id] = append(grants, pendingPhoneGrant{token: token})
	return !pending
}

func (p *phoneRemovals) grants(id Handle) []pendingPhoneGrant {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]pendingPhoneGrant(nil), p.items[id]...)
}

func (p *phoneRemovals) proved(id Handle, token string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, grant := range p.items[id] {
		if grant.token == token {
			p.items[id][i].proved = true
			return
		}
	}
}

func (p *phoneRemovals) finish(id Handle) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, grant := range p.items[id] {
		if !grant.proved {
			return
		}
	}
	delete(p.items, id)
	delete(p.unopened, id)
}

func (p *phoneRemovals) begin(id Handle) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy[id] {
		return false
	}
	p.busy[id] = true
	return true
}

func (p *phoneRemovals) end(id Handle) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.busy, id)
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

func (g phoneGate) remove(ctx context.Context, id Handle, self bool) (bool, error) {
	if dropped, ok := g.removals.request(id, g.store.db.now(), self); ok {
		g.releaseRemovalFence(ctx, dropped)
	}
	_, err := g.proveRemoval(context.WithoutCancel(ctx), id, true)
	return err == nil || len(g.removals.grants(id)) != 0, err
}

func (g phoneGate) pinRemovalFence(ctx context.Context, id Handle) *pgx.Conn {
	if !g.removals.contains(id) {
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, phoneRemovalDBWait)
	defer cancel()
	fence := g.removals.fence.pin(wait, g.store, id)
	if fence != nil && !g.removals.contains(id) {
		g.releaseRemovalFence(ctx, id)
		return nil
	}
	return fence
}

func (g phoneGate) releaseRemovalFence(ctx context.Context, id Handle) {
	wait, cancel := context.WithTimeout(context.WithoutCancel(ctx), phoneRemovalDBWait)
	defer cancel()
	g.removals.fence.unpin(wait, id, g.removals.contains)
}

func (g phoneGate) retryRemovals(ctx context.Context) {
	ticker := time.NewTicker(phoneRemovalInterval)
	defer ticker.Stop()
	var after Handle
	attempts := make(map[Handle]phoneRemovalAttempt)
	for ctx.Err() == nil {
		after = g.retryPhoneRemovals(ctx, after, attempts)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (g phoneGate) retryPhoneRemovals(ctx context.Context, after Handle, attempts map[Handle]phoneRemovalAttempt) Handle {
	for _, id := range g.removals.expireUnopened(g.store.db.now()) {
		g.releaseRemovalFence(ctx, id)
		delete(attempts, id)
	}
	seen := make(map[Handle]bool)
	retry := func(id Handle) {
		if ctx.Err() != nil || seen[id] {
			return
		}
		seen[id] = true
		attempt := attempts[id]
		if g.store.db.now().Before(attempt.due) {
			// A lost or replaced fence makes proof urgent. A database
			// rollback may have restored the row in the meantime.
			if g.pinRemovalFence(ctx, id) == attempt.fence {
				return
			}
		}
		if fence, err := g.proveRemoval(ctx, id, false); err != nil && g.removals.contains(id) {
			attempt = attempt.retryAt(g.store.db.now(), fence != nil)
			attempt.fence = fence
			attempts[id] = attempt
		} else {
			delete(attempts, id)
		}
	}
	// Locally remembered grants need no database scan before retrying.
	for _, id := range g.removals.ids() {
		retry(id)
	}
	// Also pick up sealed tombstones after a process restart.
	dbCtx, cancel := context.WithTimeout(ctx, phoneRemovalDBWait)
	ids, err := g.store.pendingPhoneIDs(dbCtx, after)
	cancel()
	if err == nil {
		after = Handle{}
		if len(ids) == 16 {
			after = ids[len(ids)-1]
		}
		for _, id := range ids {
			retry(id)
		}
	}
	for id := range attempts {
		if !g.removals.contains(id) {
			delete(attempts, id)
		}
	}
	return after
}

func (g phoneGate) proveRemoval(ctx context.Context, id Handle, requested bool) (*pgx.Conn, error) {
	if !g.removals.begin(id) {
		return g.pinRemovalFence(ctx, id), portal.ErrUnavailable
	}
	defer g.removals.end(id)
	pending := g.removals.contains(id)
	var fence *pgx.Conn
	if pending {
		fence = g.pinRemovalFence(ctx, id)
	}
	if len(g.removals.grants(id)) == 0 {
		// A database scan is only a hint. It must open a sealed tombstone
		// before it may fence a phone or revoke anything.
		wait, cancelWait := context.WithTimeout(ctx, phoneRemovalDBWait)
		record, err := g.store.readPhone(wait, g.store.removalPool, id, "")
		cancelWait()
		if err != nil {
			return fence, err
		}
		if !requested && !pending && !record.Removed {
			return nil, portal.ErrDenied
		}
		newlyPending := g.removals.remember(id, record.Refresh)
		if (newlyPending || !pending) && !record.Revoked {
			// This read may have started while a setup request held a
			// provisional fence that self-removal has since displaced.
			fence = g.pinRemovalFence(ctx, id)
		}
		if record.Revoked {
			g.removals.finish(id)
			if !g.removals.contains(id) {
				g.releaseRemovalFence(ctx, id)
				return nil, nil
			}
		}
	}

	// Fencing, marking and acquiring the token lock have separate waits.
	mark, cancelMark := context.WithTimeout(ctx, phoneRemovalDBWait)
	_ = g.store.runRemoval(mark, func(ctx context.Context, tx pgx.Tx) error {
		record, err := g.store.readPhone(ctx, tx, id, " FOR UPDATE NOWAIT")
		if err != nil {
			return err
		}
		g.removals.remember(id, record.Refresh)
		if record.Removed {
			return nil
		}
		record.Removed = true
		return g.store.updatePhone(ctx, tx, id, record)
	})
	cancelMark()

	wait, cancelWait := context.WithTimeout(ctx, phoneRemovalDBWait)
	defer cancelWait()
	proofCtx, cancelProof := context.WithTimeout(ctx, g.store.db.timeout)
	defer cancelProof()
	proofStarted, err := g.proveLocked(wait, proofCtx, id)
	if !proofStarted {
		// A held token or row lock, a missing row, or a lost connection
		// cannot suppress revocation of a grant we already opened.
		g.provePhoneGrants(proofCtx, id, "")
	}
	if err != nil {
		return g.pinRemovalFence(ctx, id), err
	}
	g.removals.finish(id)
	if g.removals.contains(id) {
		return fence, portal.ErrUnavailable
	}
	g.releaseRemovalFence(ctx, id)
	return nil, nil
}

func (g phoneGate) proveLocked(wait, proofCtx context.Context, id Handle) (bool, error) {
	tx, err := g.store.removalPool.BeginTx(wait, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, portal.ErrUnavailable
	}
	defer func() { _ = tx.Rollback(wait) }()
	if _, err := tx.Exec(wait, "SET LOCAL synchronous_commit = on"); err != nil {
		return false, portal.ErrUnavailable
	}
	if err := lockPhoneToken(wait, tx, id); err != nil {
		return false, err
	}
	seen, err := g.store.getPhone(wait, tx, id, false)
	if err != nil {
		return false, err
	}
	g.removals.remember(id, seen.Refresh)
	record, err := g.store.getPhone(wait, tx, id, true)
	if err != nil {
		return false, err
	}
	g.removals.remember(id, record.Refresh)
	refresh, proved := g.provePhoneGrants(proofCtx, id, record.Refresh)
	finish, cancel := context.WithTimeout(proofCtx, phoneRemovalDBWait)
	defer cancel()
	if !record.Revoked {
		record.Removed, record.Revoked, record.Refresh = true, proved, refresh
		if proved {
			record.Refresh = ""
		}
		if err := g.store.updatePhone(finish, tx, id, record); err != nil {
			return true, err
		}
	}
	if tx.Commit(finish) != nil || !proved {
		return true, portal.ErrUnavailable
	}
	return true, nil
}

func (g phoneGate) provePhoneGrants(ctx context.Context, id Handle, current string) (string, bool) {
	budget := 2
	for _, grant := range g.removals.grants(id) {
		if grant.proved {
			continue
		}
		if budget == 0 || ctx.Err() != nil {
			break
		}
		budget--
		tokens, err := g.identity.revokeAndProve(ctx, grant.token)
		if err == nil {
			g.removals.proved(id, grant.token)
			continue
		}
		// The proof may itself rotate a still-working grant. Retain both
		// until each is proven, and persist the replacement when locked.
		g.removals.remember(id, tokens.refresh)
		if current == grant.token && tokens.refresh != "" {
			current = tokens.refresh
		}
	}
	for _, grant := range g.removals.grants(id) {
		if !grant.proved {
			return current, false
		}
	}
	return current, true
}
