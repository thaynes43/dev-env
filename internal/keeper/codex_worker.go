package keeper

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/uuid"
	"k8s.io/utils/clock"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

// CodexOptions is disabled by default. Enabling requires separately reviewed
// named-Secret RBAC and the isolated login-helper staging mount.
type CodexOptions struct {
	Enabled       bool
	JournalSecret string
	LiveSecret    string
	LoginDir      string
}

type codexPublisher interface {
	publish(context.Context, codexauth.Access, time.Time) error
}

// codexWorker serializes login/adoption and rotating-token requests. It is a
// separate leader runnable, never a generic Keeper.Job or retrying credential job.
type codexWorker struct {
	Journal   *codexJournal
	Transport codexRefreshTransport
	Publisher codexPublisher
	Fence     func(context.Context, time.Duration) error
	Clock     clock.Clock
	LoginDir  string
	Identity  string
	Log       logr.Logger
	mu        sync.Mutex
	published uint64
	halted    bool
	ready     atomic.Bool
	// Obs receives the journal's state for the login gauges and the notifier;
	// nil keeps the worker as it was.
	Obs *LoginHub
	// Outcomes counts journaled refreshes through replacement confirmation.
	Outcomes *prometheus.CounterVec
}

type codexLoaded struct {
	Secret *corev1.Secret
	Record codexRecord
}

var errCodexGenerationMismatch = errors.New("codex generation does not match")

// errCodexLoginInProgress is errCodexRefresh while a live login reservation holds
// the journal: begin pauses refresh until adoption or cancel, so the worker's tick
// finds a non-Ready record for the ceremony's whole life (LIVE-238a, O3). It stays an
// errCodexRefresh for every caller; only the log line differs.
var errCodexLoginInProgress = fmt.Errorf("%w: a login ceremony holds the reservation", errCodexRefresh)

func (*codexWorker) NeedLeaderElection() bool { return true }

func (w *codexWorker) Start(ctx context.Context) error {
	server, err := w.serveControl(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = server.Close() }()
	for {
		if ctx.Err() != nil {
			return nil
		}
		w.mu.Lock()
		err := w.tick(ctx)
		w.mu.Unlock()
		if ctx.Err() == nil || codexRefreshReason(err) != "" {
			w.logTickError(err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-w.Clock.After(30 * time.Second):
		}
	}
}

// observe hands the journal's state to the gauges: words only. Codex has no
// known login lapse date (its refresh token carries no expiry), so it never
// reports one and its lapse series stays absent. A live ceremony reservation is
// its own state, so a deliberate renewal does not look like a lapse.
func (w *codexWorker) observe(r codexRecord) {
	switch {
	case w.loginReservationLive(r):
		// Checked before halted: begin sets halted for the ceremony's whole life.
		w.Obs.Report(ProviderCodex, LoginInProgress, time.Time{})
	case w.halted:
		w.Obs.Report(ProviderCodex, LoginNeedsLogin, time.Time{})
	case r.Stage == codexReady:
		w.Obs.Report(ProviderCodex, LoginReady, time.Time{})
	default:
		w.Obs.Report(ProviderCodex, LoginNeedsLogin, time.Time{})
	}
}

// loginReservationLive: a ceremony's reservation is held and not yet expired.
func (w *codexWorker) loginReservationLive(r codexRecord) bool {
	return r.Stage == codexNeedsLogin && !r.LoginUntil.IsZero() && w.Clock.Now().Before(r.LoginUntil)
}

// logTickError reports a failed tick. A login ceremony in progress is expected
// (it pauses refresh by design), so it is not an ERROR line (LIVE-238a, O3).
func (w *codexWorker) logTickError(err error) {
	reason := codexRefreshReason(err)
	switch {
	case err == nil:
	case errors.Is(err, errCodexLoginInProgress):
		w.Log.V(1).Info("Codex login ceremony in progress; refresh is paused until it ends")
	case reason != "":
		w.Log.Error(err, "Codex authentication needs attention", "reason", string(reason))
	default:
		w.Log.Error(err, "Codex authentication needs attention")
	}
}

func (w *codexWorker) load(ctx context.Context) (*codexLoaded, error) {
	c, cancel := context.WithTimeout(ctx, codexSaveTimeout)
	defer cancel()
	s, r, err := w.Journal.load(c)
	if err != nil {
		return nil, err
	}
	return &codexLoaded{Secret: s, Record: r}, nil
}

func (w *codexWorker) tick(ctx context.Context) error {
	return w.tickExpected(ctx, 0)
}

// A positive expected generation is an explicit acceptance request. It uses
// the normal transaction and bypasses only its due-time test.
func (w *codexWorker) tickExpected(ctx context.Context, expected uint64) error {
	d, err := w.load(ctx)
	if err != nil {
		w.ready.Store(false)
		return err
	}
	if expected != 0 {
		if d.Record.Access.Generation != expected {
			return errCodexGenerationMismatch
		}
		if w.halted || d.Record.Stage != codexReady || d.Record.Access.Generation == ^uint64(0) || d.Record.Access.Validate(w.Clock.Now()) != nil {
			return errCodexRefresh
		}
	}
	if w.expiredLoginReservation(d.Record) {
		if w.finishExpiredLogin(ctx, d) != nil {
			return w.needsLogin(ctx)
		}
		d, err = w.load(ctx)
		if err != nil {
			return w.needsLogin(ctx)
		}
	}
	// After the expired reservation is settled, so an abandoned renewal that the
	// tick has just restored to Ready is never reported as NeedsLogin.
	w.observe(d.Record)
	if w.halted {
		if w.loginReservationLive(d.Record) {
			return errCodexLoginInProgress
		}
		return errCodexRefresh
	}
	r := d.Record
	if r.Stage == codexIntent {
		return w.needsLogin(ctx)
	}
	if r.Stage != codexReady {
		w.ready.Store(false)
		if w.loginReservationLive(r) {
			return errCodexLoginInProgress
		}
		return errCodexRefresh
	}
	now := w.Clock.Now()
	if r.Access.LastRefresh.After(now.Add(time.Minute)) {
		return w.needsLogin(ctx)
	}
	// About a day early for the observed ten-day token, but derive the lead
	// from each actual lifetime. Even the minimum lifetime leaves >5m plus
	// projection/poll latency before native clients try their empty refresh.
	lead := min(24*time.Hour, r.Access.ExpiresAt.Sub(r.Access.LastRefresh)/3)
	if expected != 0 || !now.Before(r.Access.ExpiresAt.Add(-lead)) {
		r, err = w.refresh(ctx, d)
		outcome := codexRefreshReason(err)
		if err == nil {
			outcome = codexRefreshOK
		}
		if w.Outcomes != nil && outcome != "" {
			w.Outcomes.WithLabelValues(string(outcome)).Inc()
		}
		if err != nil {
			return err
		}
	}
	if r.Access.Validate(w.Clock.Now()) != nil {
		return w.needsLogin(ctx)
	}
	if w.published != r.Access.Generation {
		if w.Fence(ctx, codexSaveTimeout+codexSafetyMargin) != nil {
			w.ready.Store(false)
			return errors.New("codex leadership budget is unavailable")
		}
		if err = w.Publisher.publish(ctx, r.Access, w.Clock.Now()); err != nil {
			w.ready.Store(false)
			return err
		}
		w.published = r.Access.Generation
	}
	w.ready.Store(true)
	return nil
}

// refresh runs the journaled transaction through a confirmed Ready save. The
// caller serializes it and handles access publication afterward.
func (w *codexWorker) refresh(ctx context.Context, d *codexLoaded) (codexRecord, error) {
	if w.Fence(ctx, codexRequestBudget) != nil {
		w.ready.Store(false)
		return codexRecord{}, errors.New("codex leadership budget is unavailable")
	}
	r := d.Record
	r.Stage, r.AttemptUID = codexIntent, string(uuid.NewUUID())
	r.LoginUntil = time.Time{}
	if w.Journal.save(ctx, d.Secret, r) != nil {
		return w.failRefresh(ctx, codexRefreshIntentSave)
	}
	// Re-read the journal and Lease after intent; never POST unless the
	// durable state and the complete remaining budget still match.
	d, err := w.load(ctx)
	if err != nil || d.Record.Stage != codexIntent || d.Record.AttemptUID != r.AttemptUID || !sameCodexMaterial(d.Record, r) {
		return w.failRefresh(ctx, codexRefreshIntentJournal)
	}
	if w.Fence(ctx, codexRequestBudget) != nil {
		// This same serialized attempt has not called the transport. Only a
		// confirmed shorter-budget CAS may restore its known unused token.
		if w.Fence(ctx, codexSaveTimeout+codexSafetyMargin) != nil {
			return w.failRefresh(ctx, codexRefreshIntentFence)
		}
		r.Stage, r.AttemptUID = codexReady, ""
		if w.Journal.save(ctx, d.Secret, r) != nil {
			return w.failRefresh(ctx, codexRefreshIntentSave)
		}
		w.ready.Store(false)
		return codexRecord{}, errors.New("codex refresh deferred for leadership budget")
	}
	got, err := w.Transport.refresh(ctx, r.Refresh)
	if err != nil {
		reason := codexRefreshReason(err)
		if reason == "" {
			reason = codexRefreshIOReason(err, codexRefreshNetwork)
		}
		return w.failRefresh(ctx, reason)
	}
	if err := ctx.Err(); err != nil {
		return w.failRefresh(ctx, codexRefreshIOReason(err, codexRefreshCanceled))
	}
	// A field the reply left out keeps its stored value. A supplied ID token
	// still faces the claims and account checks below.
	id, refresh, allowances := codexMergeRefresh(r, got)
	access := got.Access
	account, exp, err := codexauth.Claims(access.Reveal())
	if err != nil {
		return w.failRefresh(ctx, codexRefreshClaims)
	}
	if account != r.Access.AccountID {
		return w.failRefresh(ctx, codexRefreshAccount)
	}
	next := codexRecord{Access: codexauth.Access{Generation: r.Access.Generation + 1, AccountID: account, IDToken: id.Reveal(), AccessToken: access.Reveal(), ExpiresAt: exp, LastRefresh: w.Clock.Now().UTC()}, Refresh: refresh, Stage: codexIntent, AttemptUID: r.AttemptUID}
	now := w.Clock.Now()
	if next.Access.Validate(now) != nil {
		// Keep Access.Validate as the acceptance check. Inspect a refused
		// record only to distinguish the fault without exposing its contents.
		idAccount, _, err := codexauth.Claims(next.Access.IDToken)
		switch {
		case err != nil:
			return w.failRefresh(ctx, codexRefreshClaims)
		case idAccount != account:
			return w.failRefresh(ctx, codexRefreshAccount)
		case !now.Before(exp):
			return w.failRefresh(ctx, codexRefreshLifetime)
		default:
			return w.failRefresh(ctx, codexRefreshValidation)
		}
	}
	if !exp.After(w.Clock.Now().Add(codexauth.MinLifetime)) {
		return w.failRefresh(ctx, codexRefreshLifetime)
	}
	// A reply that keeps the refresh token and does not move the access expiry
	// later adds no lifetime. Accepting it would bump the generation and cut the
	// next refresh lead (a third of the remaining life) each time, until a login
	// lapse gave about 17 minutes of warning instead of about a day. A newly
	// issued refresh token is exempt: refusing it would discard a new credential.
	if refresh.Reveal() == r.Refresh.Reveal() && !exp.After(r.Access.ExpiresAt) {
		return w.failRefresh(ctx, codexRefreshLifetime)
	}
	if w.Fence(ctx, codexSaveTimeout+codexSafetyMargin) != nil {
		return w.failRefresh(ctx, codexRefreshFence)
	}
	// A CAS stores replacement refresh material BEFORE access publication.
	// Any response/persist ambiguity stops this process and records a
	// NeedsLogin tombstone when the current leader can still persist it.
	if w.Journal.save(ctx, d.Secret, next) != nil {
		return w.failRefresh(ctx, codexRefreshSave)
	}
	// Replacement and readiness are separate transitions. If the material
	// write's acknowledgement is lost, even an applied write is still an
	// Intent and recovery refuses it. Only confirmed material becomes Ready.
	d, err = w.load(ctx)
	if err != nil || d.Record.Stage != codexIntent || d.Record.AttemptUID != next.AttemptUID || !sameCodexMaterial(d.Record, next) {
		return w.failRefresh(ctx, codexRefreshJournal)
	}
	if w.Fence(ctx, codexSaveTimeout+codexSafetyMargin) != nil {
		return w.failRefresh(ctx, codexRefreshFence)
	}
	next.Stage, next.AttemptUID = codexReady, ""
	if w.Journal.save(ctx, d.Secret, next) != nil {
		return w.failRefresh(ctx, codexRefreshSave)
	}
	// Evidence for OP1154: which reply allowances this refresh used. Fixed words
	// only; nothing from the reply is logged.
	w.Log.Info("Codex refresh accepted", "allowances", codexAllowanceWords(allowances))
	return next, nil
}

func (w *codexWorker) failRefresh(ctx context.Context, reason codexRefreshOutcome) (codexRecord, error) {
	return codexRecord{}, codexRefreshAttemptError{reason, w.needsLogin(ctx)}
}

// needsLogin never dispatches or retries a rotating request. An interrupted
// intent is itself a durable refusal after leadership loss; a live leader also
// clears refresh material and tombstones even a CAS whose response was lost.
func (w *codexWorker) needsLogin(ctx context.Context) error {
	w.halted = true
	w.Obs.Report(ProviderCodex, LoginNeedsLogin, time.Time{})
	w.ready.Store(false)
	if w.Fence(ctx, codexSaveTimeout+codexSafetyMargin) == nil {
		if d, err := w.load(ctx); err == nil {
			r := d.Record
			r.Stage, r.Refresh, r.LoginUntil, r.LoginOwner = codexNeedsLogin, secretValue{}, time.Time{}, ""
			r.ResumeOnCancel = false
			_ = w.Journal.save(ctx, d.Secret, r)
		}
	}
	return errCodexRefresh
}
