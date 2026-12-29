package apiserver

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/modelgate"
)

func TestModelLedgerInFlightRequestsAndTokenCaps(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	auth := modelgate.Authorization{SessionUID: "fixture-a", Deadline: f.now.Add(time.Hour)}
	other := modelgate.Authorization{SessionUID: "fixture-b", Deadline: auth.Deadline}
	const model = "claude-opus-5-6"
	wantLimit := func(err error) {
		t.Helper()
		var refusal *apiError
		if !errors.As(err, &refusal) || refusal.status != http.StatusTooManyRequests {
			t.Fatalf("expected model limit, got %v", err)
		}
	}
	reserve := func(auth modelgate.Authorization, req modelgate.OperatorRequest) string {
		t.Helper()
		id, err := f.srv.reserveModelCall(t.Context(), auth, req)
		if err != nil || id == "" {
			t.Fatalf("reserve fixture call: %v", err)
		}
		return id
	}
	settle := func(id string, u *modelgate.Usage) {
		t.Helper()
		if err := f.srv.settleModelCall(t.Context(), modelgate.OperatorRequest{Reservation: id, Usage: u}); err != nil {
			t.Fatal(err)
		}
	}
	req := modelgate.OperatorRequest{Model: model, MaxOutput: modelgate.MaxOutputTokens}
	a, b := reserve(auth, req), reserve(auth, req)
	_, err := f.srv.reserveModelCall(t.Context(), auth, req)
	wantLimit(err)
	settle(reserve(other, req), &modelgate.Usage{Input: 5, Output: 10})
	settle(a, nil) // broken stream keeps its minute reservation
	_, err = f.srv.reserveModelCall(t.Context(), auth, req)
	wantLimit(err)
	settle(b, &modelgate.Usage{Input: 100, Output: 250})
	// A replay cannot refund the same reservation twice or affect the other session.
	_, before, err := f.srv.readModelLedger(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	settle(b, &modelgate.Usage{})
	_, after, err := f.srv.readModelLedger(t.Context())
	if err != nil || *before.Spend.Daily != *after.Spend.Daily || *before.Spend.Weekly != *after.Spend.Weekly {
		t.Fatal("duplicate settlement changed spending")
	}

	f.now = f.now.Add(time.Minute)
	for range modelgate.RequestsPerMin {
		settle(reserve(auth, modelgate.OperatorRequest{Model: model, Count: true}), &modelgate.Usage{Input: 10})
	}
	_, err = f.srv.reserveModelCall(t.Context(), auth, modelgate.OperatorRequest{Model: model, Count: true})
	wantLimit(err)
	f.now = f.now.Add(time.Minute)
	settle(reserve(auth, modelgate.OperatorRequest{Model: model, Count: true}), &modelgate.Usage{Input: 10})
}

func TestModelLedgerSettlementAfterMidnight(t *testing.T) {
	f := readyDuetFixture(t, duetPolicy())
	// This UTC boundary is within the same Monday-based budget week.
	f.now = time.Date(2026, 10, 6, 23, 59, 59, 0, time.UTC)
	auth := modelgate.Authorization{SessionUID: "fixture-a", Deadline: f.now.Add(time.Hour)}
	req := modelgate.OperatorRequest{Model: "claude-sonnet-5-6", MaxOutput: 32}
	id, err := f.srv.reserveModelCall(t.Context(), auth, req)
	if err != nil {
		t.Fatal(err)
	}
	f.now = f.now.Add(2 * time.Second)
	u := &modelgate.Usage{Input: 12, Output: 8}
	if err := f.srv.settleModelCall(t.Context(), modelgate.OperatorRequest{Reservation: id, Usage: u}); err != nil {
		t.Fatal(err)
	}
	cost, _ := modelgate.ActualCost(req.Model, req.MaxOutput, false, *u)
	_, ledger, err := f.srv.readModelLedger(t.Context())
	if err != nil || *ledger.Spend.Daily != 0 || *ledger.Spend.Weekly != cost {
		t.Fatal("settlement changed a fresh day or lost the week's cost")
	}
}
