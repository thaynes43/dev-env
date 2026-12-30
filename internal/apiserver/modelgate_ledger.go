package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/modelgate"
)

const (
	modelLedgerName  = "dev-env-duet-models"
	modelLedgerKey   = "claude-duet"
	modelLedgerBytes = 256 << 10
	modelLedgerMax   = 1024
	modelHoldTime    = modelgate.CallTimeout + time.Minute
	maxLedgerSpend   = 1_001_000_000_000_000_000
)

// ModelGateConfig is the operator's deployment-owned model-gate configuration.
type ModelGateConfig struct {
	URL, EnabledFile string
	Daily, Weekly    int64 // nanodollars
	LedgerReader     client.Reader
}

func (c ModelGateConfig) enabled() bool {
	return c.URL != "" && c.Daily > 0 && c.Weekly > 0 && modelgate.Enabled(c.EnabledFile)
}

type modelLedger struct {
	Schema   string                `json:"schema"`
	Clock    time.Time             `json:"clock"`
	Spend    *modelSpend           `json:"spend"`
	Calls    []modelCall           `json:"calls"`
	Last     map[string]modelInput `json:"last,omitempty"`
	Released map[string]time.Time  `json:"released,omitempty"`
	// A workspace mismatch stops all replicas until an operator reviews it.
	Tripped bool `json:"tripped,omitempty"`
}

type modelSpend struct {
	Daily  *int64 `json:"daily"`
	Weekly *int64 `json:"weekly"`
}

type modelCall struct {
	ID          string        `json:"id"`
	Session     string        `json:"session"`
	At          time.Time     `json:"at"`
	Model       string        `json:"model"`
	MaxOutput   int64         `json:"maxOutput"`
	Reserved    int64         `json:"reserved"`
	Tokens      int64         `json:"tokens"`
	Deadline    time.Time     `json:"deadline"`
	Ended       time.Time     `json:"ended,omitzero"`
	Gate        *modelGatePod `json:"gate,omitempty"`
	ExecutorUID string        `json:"executorUID,omitempty"`
}

type modelGatePod struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

func (c modelCall) openFor(gate modelGatePod) bool {
	return c.Ended.IsZero() && c.Gate != nil && *c.Gate == gate
}

type modelInput struct {
	Tokens   int64     `json:"tokens"`
	Deadline time.Time `json:"deadline"`
}

func modelLedgerUnavailable() *apiError {
	return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet model ledger is unavailable")
}

func modelGateDisabled() *apiError {
	e := newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet model gate is disabled")
	e.body.Reason = modelgate.ReasonDisabled
	return e
}

func modelDay(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }

func modelWeek(t time.Time) time.Time {
	return modelDay(t).AddDate(0, 0, -((int(t.UTC().Weekday()) + 6) % 7))
}

func decodeModelLedger(cm *corev1.ConfigMap) (modelLedger, error) {
	var l modelLedger
	if cm == nil || cm.ResourceVersion == "" || !cm.DeletionTimestamp.IsZero() || cm.Immutable != nil && *cm.Immutable {
		return l, modelLedgerUnavailable()
	}
	raw := cm.Data[modelLedgerKey]
	if raw == "" || len(raw) > modelLedgerBytes {
		return l, modelLedgerUnavailable()
	}
	strict, err := kjson.UnmarshalStrict([]byte(raw), &l)
	if err != nil || len(strict) != 0 || l.Schema != "dev-env.duet-models.v1" || l.Clock.IsZero() ||
		l.Spend == nil || l.Spend.Daily == nil || l.Spend.Weekly == nil || *l.Spend.Daily < 0 ||
		*l.Spend.Weekly < *l.Spend.Daily || *l.Spend.Weekly > maxLedgerSpend ||
		l.Calls == nil || len(l.Calls) > modelLedgerMax || len(l.Last) > modelLedgerMax || len(l.Released) > modelLedgerMax {
		return l, modelLedgerUnavailable()
	}
	seen := make(map[string]bool, len(l.Calls))
	for _, c := range l.Calls {
		upper, ok := (modelgate.InputEstimate{Cache: true, Hour: true}).Cost(c.Model, modelgate.MaxInputTokens, c.MaxOutput)
		_, released := l.Released[c.ID]
		if !ok || !modelgate.ValidReservation(c.ID) || seen[c.ID] || released || c.Session == "" ||
			(c.Gate != nil && (c.Gate.Name == "" || c.Gate.UID == "" || c.ExecutorUID == "")) ||
			c.At.IsZero() || c.At.After(l.Clock) || !c.Deadline.After(c.At) || c.Reserved <= 0 || c.Reserved > upper ||
			c.Tokens < 0 || c.Tokens > modelgate.MaxInputTokens+c.MaxOutput ||
			(c.Ended.IsZero() && c.Tokens < c.MaxOutput) ||
			(!c.Ended.IsZero() && (c.Ended.Before(c.At) || c.Ended.After(l.Clock))) {
			return l, modelLedgerUnavailable()
		}
		seen[c.ID] = true
	}
	for session, input := range l.Last {
		if session == "" || input.Tokens <= 0 || input.Tokens > modelgate.MaxInputTokens || !input.Deadline.After(l.Clock) {
			return l, modelLedgerUnavailable()
		}
	}
	for id, at := range l.Released {
		if !modelgate.ValidReservation(id) || at.IsZero() || at.After(l.Clock) {
			return l, modelLedgerUnavailable()
		}
	}
	return l, nil
}

func (l *modelLedger) advance(now time.Time) {
	now = now.UTC()
	if !now.After(l.Clock) {
		return
	}
	if !modelDay(now).Equal(modelDay(l.Clock)) {
		*l.Spend.Daily = 0
	}
	if !modelWeek(now).Equal(modelWeek(l.Clock)) {
		*l.Spend.Weekly = 0
	}
	l.Clock = now
	l.Calls = slices.DeleteFunc(l.Calls, func(c modelCall) bool {
		if !c.Ended.IsZero() {
			return now.Sub(c.Ended) >= time.Minute && now.Sub(c.At) >= time.Minute
		}
		if now.Sub(c.At) < modelHoldTime {
			return false
		}
		l.charge(c.Reserved)
		return true
	})
	for uid, input := range l.Last {
		if !now.Before(input.Deadline) {
			delete(l.Last, uid)
		}
	}
	for id, at := range l.Released {
		if now.Sub(at) >= time.Minute {
			delete(l.Released, id)
		}
	}
}

func (l *modelLedger) charge(cost int64) {
	*l.Spend.Daily += cost
	*l.Spend.Weekly += cost
}

func (l modelLedger) checkBudget(c ModelGateConfig, price int64) error {
	if l.Tripped {
		return modelGateDisabled()
	}
	daily, weekly := c.Daily-*l.Spend.Daily, c.Weekly-*l.Spend.Weekly
	for _, limit := range []struct {
		name string
		left int64
	}{{"daily", daily}, {"weekly", weekly}} {
		if limit.left < price {
			e := tooManyRequests("Claude Duet %s model budget is spent or cannot cover this call", limit.name)
			e.body.Reason = modelgate.ReasonSpent
			return e
		}
	}
	var reserved int64
	for _, call := range l.Calls {
		if call.Ended.IsZero() {
			reserved += call.Reserved
		}
	}
	if min(daily, weekly)-reserved < price {
		return tooManyRequests("Claude Duet model budget is held by open calls")
	}
	return nil
}

func (s *Server) checkDuetStartSpend(ctx context.Context, p v1alpha1.CallerPolicySpec, agent, model string, now time.Time) error {
	if agent != "claude" {
		return s.checkDuetAllowance(ctx, p, agent, now)
	}
	if !s.ModelGate.enabled() {
		return modelGateDisabled()
	}
	price, ok := modelgate.TypicalCost(model)
	if !ok {
		return forbidden("Claude Duet model is not priced")
	}
	var stamp time.Time
	_, l, err := s.readModelLedger(context.WithValue(ctx, modelClockKey{}, &stamp))
	if err != nil {
		return err
	}
	billingTime, err := s.modelLedgerTime(l, stamp)
	if err != nil {
		return err
	}
	l.advance(billingTime)
	return l.checkBudget(s.ModelGate, price)
}

func (s *Server) readModelLedger(ctx context.Context) (*corev1.ConfigMap, modelLedger, error) {
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: callerPolicyNamespace, Name: modelLedgerName}
	reader := s.ModelGate.LedgerReader
	if reader == nil {
		reader = s.Live
	}
	if reader == nil || s.Client == nil || reader.Get(ctx, key, &cm) != nil {
		return nil, modelLedger{}, modelLedgerUnavailable()
	}
	l, err := decodeModelLedger(&cm)
	return &cm, l, err
}

func (s *Server) updateModelLedger(ctx context.Context, update func(*modelLedger) (bool, error)) error {
	for range duetLedgerRetries {
		var stamp time.Time
		cm, l, err := s.readModelLedger(context.WithValue(ctx, modelClockKey{}, &stamp))
		if err != nil {
			return err
		}
		billingTime, err := s.modelLedgerTime(l, stamp)
		if err != nil {
			return err
		}
		l.advance(billingTime)
		changed, err := update(&l)
		if err != nil || !changed {
			return err
		}
		raw, err := json.Marshal(l)
		if err != nil || len(raw) > modelLedgerBytes {
			return modelLedgerUnavailable()
		}
		cm.Data[modelLedgerKey] = string(raw)
		err = s.Client.Update(ctx, cm, client.FieldOwner("dev-env-duet-models"))
		if apierrors.IsConflict(err) {
			continue
		}
		if err != nil {
			return modelLedgerUnavailable()
		}
		return nil
	}
	return modelLedgerUnavailable()
}

func (s *Server) reserveModelCall(ctx context.Context, auth modelgate.Authorization, req modelgate.OperatorRequest, gate modelGatePod) error {
	if !modelgate.ValidReservation(req.Reservation) || !req.Estimate.Valid() {
		return forbidden("invalid Claude Duet model reservation")
	}
	return s.updateModelLedger(ctx, func(l *modelLedger) (bool, error) {
		if !s.ModelGate.enabled() || l.Tripped {
			return false, modelGateDisabled()
		}
		if !l.Clock.Before(auth.Deadline) {
			return false, forbidden("the Claude Duet session has ended")
		}
		input := req.Estimate.Tokens(l.Last[auth.SessionUID].Tokens)
		cost, ok := req.Estimate.Cost(req.Model, input, req.MaxOutput)
		if !ok {
			return false, forbidden("Claude Duet model reservation is not priced")
		}
		if err := l.checkBudget(s.ModelGate, cost); err != nil {
			return false, err
		}
		inFlight, requests, used := 0, 0, int64(0)
		if _, released := l.Released[req.Reservation]; released {
			return false, forbidden("Claude Duet model reservation already ended")
		}
		for _, c := range l.Calls {
			if c.ID == req.Reservation {
				return false, forbidden("Claude Duet model reservation already exists")
			}
			if auth.SessionUID != c.Session {
				continue
			}
			if c.Ended.IsZero() {
				inFlight++
			}
			if l.Clock.Sub(c.At) < time.Minute {
				requests++
			}
			if c.Ended.IsZero() || l.Clock.Sub(c.Ended) < time.Minute {
				used += c.Tokens
			}
		}
		tokens := input + req.MaxOutput
		if len(l.Calls) >= modelLedgerMax || inFlight >= modelgate.MaxInFlight ||
			requests >= modelgate.RequestsPerMin || used+tokens > modelgate.TokensPerMin {
			return false, tooManyRequests("Claude Duet model call limit is reached")
		}
		call := modelCall{
			ID: req.Reservation, Session: auth.SessionUID, At: l.Clock, Model: req.Model,
			MaxOutput: req.MaxOutput, Reserved: cost, Tokens: tokens, Deadline: auth.Deadline,
		}
		if gate.UID != "" {
			call.Gate = &gate
			call.ExecutorUID = auth.PodUID
		}
		l.Calls = append(l.Calls, call)
		return true, nil
	})
}

func (s *Server) settleModelCall(ctx context.Context, req modelgate.OperatorRequest, drainingGate *modelGatePod) error {
	return s.updateModelLedger(ctx, func(l *modelLedger) (bool, error) {
		for i := range l.Calls {
			c := &l.Calls[i]
			if c.ID != req.Reservation {
				continue
			}
			if drainingGate != nil && !c.openFor(*drainingGate) {
				return false, forbidden("a draining model gate may only settle its own open calls")
			}
			if !c.Ended.IsZero() {
				return false, nil
			}
			c.Ended = l.Clock
			cost := c.Reserved
			if req.Usage != nil {
				if actual, ok := modelgate.ActualCost(c.Model, c.MaxOutput, *req.Usage); ok {
					cost = actual
					c.Tokens = req.Usage.RateTokens()
					if input := req.Usage.TotalInput(); input > 0 && c.Deadline.After(l.Clock) {
						if l.Last == nil {
							l.Last = make(map[string]modelInput)
						}
						l.Last[c.Session] = modelInput{Tokens: input, Deadline: c.Deadline}
					}
				}
			}
			l.charge(cost)
			return true, nil
		}
		// A cancellation before upstream dispatch can race the reserve write.
		// Record it under the same resourceVersion to fence a delayed reserve.
		if drainingGate != nil {
			return false, forbidden("a draining model gate may only settle its own open calls")
		}
		if !req.CancelReserve {
			return false, nil
		}
		if _, released := l.Released[req.Reservation]; released {
			return false, nil
		}
		if len(l.Released) >= modelLedgerMax {
			return false, modelLedgerUnavailable()
		}
		if l.Released == nil {
			l.Released = make(map[string]time.Time)
		}
		l.Released[req.Reservation] = l.Clock
		return true, nil
	})
}
