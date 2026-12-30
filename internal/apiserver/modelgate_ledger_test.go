package apiserver

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/internal/modelgate"
)

func modelLedgerRequest(model string, output, body int64) modelgate.OperatorRequest {
	return modelgate.OperatorRequest{
		Model: model, MaxOutput: output, Reservation: uuid.NewString(),
		Estimate: modelgate.InputEstimate{BodyTokens: body, Cache: true},
	}
}

func modelLedgerRefusal(t *testing.T, err error, status int, reason string) {
	t.Helper()
	var refusal *apiError
	if !errors.As(err, &refusal) || refusal.status != status || refusal.body.Reason != reason {
		t.Fatalf("expected model refusal %d %q, got %v", status, reason, err)
	}
}

func TestModelLedgerInFlightAndRateIgnoreCacheReads(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	auth := modelgate.Authorization{SessionUID: "fixture-a", Deadline: f.now.Add(time.Hour)}
	other := modelgate.Authorization{SessionUID: "fixture-b", Deadline: auth.Deadline}
	reserve := func(auth modelgate.Authorization, body int64) string {
		t.Helper()
		req := modelLedgerRequest(proofModel, 32_000, body)
		if err := f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}); err != nil {
			t.Fatal(err)
		}
		return req.Reservation
	}
	settle := func(id string, u *modelgate.Usage) {
		t.Helper()
		if err := f.srv.settleModelCall(t.Context(), modelgate.OperatorRequest{Reservation: id, Usage: u}, nil); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	for range 4 {
		ids = append(ids, reserve(auth, 195_000))
	}
	req := modelLedgerRequest(proofModel, 32_000, 1)
	modelLedgerRefusal(t, f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}), http.StatusTooManyRequests, "")
	settle(reserve(other, 195_000), &modelgate.Usage{Input: 5, Output: 10})
	for _, id := range ids {
		settle(id, &modelgate.Usage{Input: 10_000, CacheRead: 190_000, Output: 1000})
	}
	// Each new reservation uses the previous 200K measurement. Several
	// successive tool turns fit because the 190K cached reads are excluded.
	for range 12 {
		settle(reserve(auth, 1), &modelgate.Usage{Input: 10_000, CacheRead: 190_000, Output: 1000})
	}
	_, l, err := f.srv.readModelLedger(t.Context())
	if err != nil || l.Last[auth.SessionUID].Tokens != 200_000 || l.Calls[len(l.Calls)-1].Tokens != 11_000 {
		t.Fatal("usage was lost or cache reads counted toward the token rate")
	}
	for i := 16; i < modelgate.RequestsPerMin; i++ {
		settle(reserve(auth, 1), &modelgate.Usage{})
	}
	modelLedgerRefusal(t, f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}), http.StatusTooManyRequests, "")
	f.now = f.now.Add(time.Minute)
	req = modelLedgerRequest(proofModel, 32_000, 1)
	req.Estimate.Images, req.Estimate.Hour = 2, true
	if err := f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}); err != nil {
		t.Fatal(err)
	}
	_, l, err = f.srv.readModelLedger(t.Context())
	want, _ := req.Estimate.Cost(proofModel, 214_568, req.MaxOutput)
	if err != nil || len(l.Calls) != 1 || l.Calls[0].Reserved != want || l.Calls[0].Tokens != 246_568 {
		t.Fatal("reservation forgot the prior measured input, image overhead or the one-hour price")
	}
}

func TestModelLedgerSettlesAboveEstimateAndDistinguishesOpenMoney(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	auth := modelgate.Authorization{SessionUID: "fixture-a", Deadline: f.now.Add(time.Hour)}
	req := modelLedgerRequest(proofModel, 32, 20)
	estimate, _ := req.Estimate.Cost(req.Model, 5020, req.MaxOutput)
	f.srv.ModelGate.Daily, f.srv.ModelGate.Weekly = estimate, 2*estimate
	if err := f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}); err != nil {
		t.Fatal(err)
	}
	next := modelLedgerRequest(req.Model, req.MaxOutput, 20)
	modelLedgerRefusal(t, f.srv.reserveModelCall(t.Context(), auth, next, modelGatePod{}), http.StatusTooManyRequests, "")
	settle := modelgate.OperatorRequest{Reservation: req.Reservation, Usage: &modelgate.Usage{Input: 21_000, Output: 7, US: true}}
	if err := f.srv.settleModelCall(t.Context(), settle, nil); err != nil {
		t.Fatal(err)
	}
	actual, _ := modelgate.ActualCost(req.Model, req.MaxOutput, *settle.Usage)
	for range 2 {
		_, l, err := f.srv.readModelLedger(t.Context())
		if err != nil || actual <= estimate || *l.Spend.Daily != actual || *l.Spend.Weekly != actual {
			t.Fatal("ledger did not record measured overspend exactly once")
		}
		modelLedgerRefusal(t, f.srv.reserveModelCall(t.Context(), auth, next, modelGatePod{}), http.StatusTooManyRequests, modelgate.ReasonSpent)
		settle.Usage = &modelgate.Usage{}
		if err := f.srv.settleModelCall(t.Context(), settle, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestModelLedgerSettlementAfterMidnight(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	f.now = time.Date(2026, 10, 4, 23, 59, 59, 0, time.UTC) // Sunday, one second before both resets.
	auth := modelgate.Authorization{SessionUID: "fixture-a", Deadline: f.now.Add(time.Hour)}
	req := modelLedgerRequest("claude-sonnet-5-6", 32, 20)
	if err := f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}); err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Second)
	u := &modelgate.Usage{Input: 12, Output: 8}
	if err := f.srv.settleModelCall(t.Context(), modelgate.OperatorRequest{Reservation: req.Reservation, Usage: u}, nil); err != nil {
		t.Fatal(err)
	}
	cost, _ := modelgate.ActualCost(req.Model, req.MaxOutput, *u)
	_, ledger, err := f.srv.readModelLedger(t.Context())
	if err != nil || *ledger.Spend.Daily != cost || *ledger.Spend.Weekly != cost {
		t.Fatal("settlement lost the charge across the day and week rollover")
	}
}

func TestModelLedgerChargesExpiredReservationsAfterRollover(t *testing.T) {
	var daily, weekly int64 = 10, 20
	sunday := time.Date(2026, 10, 4, 23, 59, 59, 0, time.UTC)
	l := modelLedger{Clock: sunday, Spend: &modelSpend{Daily: &daily, Weekly: &weekly},
		Calls: []modelCall{{At: sunday, Reserved: 30}}}
	l.advance(sunday.Add(modelHoldTime))
	if len(l.Calls) != 0 || daily != 30 || weekly != 30 {
		t.Fatal("rollover lost the estimate on an expired reservation")
	}
}

func TestModelLedgerCancellationFencesALateReservation(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	auth := modelgate.Authorization{SessionUID: "fixture-a", Deadline: f.now.Add(time.Hour)}
	req := modelLedgerRequest(proofModel, 32, 20)
	cancel := modelgate.OperatorRequest{Reservation: req.Reservation, Usage: &modelgate.Usage{}, CancelReserve: true}
	if err := f.srv.settleModelCall(t.Context(), cancel, nil); err != nil {
		t.Fatal(err)
	}
	modelLedgerRefusal(t, f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}), http.StatusForbidden, "")
	_, ledger, err := f.srv.readModelLedger(t.Context())
	if err != nil || len(ledger.Calls) != 0 || *ledger.Spend.Daily != 0 {
		t.Fatal("late reservation survived cancellation")
	}
}

type clockedModelReader struct {
	client.Reader
	now time.Time
}

func (r *clockedModelReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if stamp, ok := ctx.Value(modelClockKey{}).(*time.Time); ok {
		*stamp = r.now
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestModelLedgerDoesNotOpenTheNextDayOrWeekFromLocalTime(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	f.now = time.Date(2026, 10, 4, 23, 59, 58, 0, time.UTC) // Sunday
	spendDuetBudget(t, f, f.srv.ModelGate.Daily, f.srv.ModelGate.Weekly)
	reader := &clockedModelReader{Reader: f.c, now: f.now}
	f.srv.ModelGate.LedgerReader = reader
	f.now = f.now.Add(3 * time.Second) // Monday locally, within the skew tolerance.
	auth := modelgate.Authorization{SessionUID: "clock-fixture", Deadline: f.now.Add(time.Hour)}
	req := modelLedgerRequest(proofModel, 32, 20)
	modelLedgerRefusal(t, f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}), http.StatusTooManyRequests, modelgate.ReasonSpent)
	reader.now = f.now
	if err := f.srv.reserveModelCall(t.Context(), auth, req, modelGatePod{}); err != nil {
		t.Fatalf("the new UTC day and week did not open after Kubernetes reached Monday: %v", err)
	}
}
