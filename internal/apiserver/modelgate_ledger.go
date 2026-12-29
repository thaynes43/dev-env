package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/uuid"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/modelgate"
)

const (
	modelLedgerKey   = "model-gate"
	modelLedgerBytes = 256 << 10
	modelLedgerMax   = 1024
)

// ModelGateConfig is the operator's deployment-owned model-gate configuration.
type ModelGateConfig struct {
	URL, EnabledFile string
	Daily, Weekly    int64 // nanodollars
}

func (c ModelGateConfig) enabled() bool {
	return c.URL != "" && c.Daily > 0 && c.Weekly > 0 && modelgate.Enabled(c.EnabledFile)
}

type modelLedger struct {
	Schema string      `json:"schema"`
	Clock  time.Time   `json:"clock"`
	Spend  *modelSpend `json:"spend"`
	Calls  []modelCall `json:"calls"`
	// A workspace mismatch stops all replicas until an operator reviews it.
	Tripped bool `json:"tripped,omitempty"`
}

type modelSpend struct {
	Daily  *int64 `json:"daily"`
	Weekly *int64 `json:"weekly"`
}

type modelCall struct {
	ID        string    `json:"id"`
	Session   string    `json:"session"`
	At        time.Time `json:"at"`
	Model     string    `json:"model"`
	MaxOutput int64     `json:"maxOutput,omitempty"`
	Count     bool      `json:"count,omitempty"`
	Tokens    int64     `json:"tokens"`
	Ended     time.Time `json:"ended,omitzero"`
}

func modelLedgerUnavailable() *apiError {
	return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet model ledger is unavailable")
}

func modelWeek(t time.Time) time.Time {
	return t.UTC().Truncate(24*time.Hour).AddDate(0, 0, -((int(t.UTC().Weekday()) + 6) % 7))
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
		*l.Spend.Weekly < *l.Spend.Daily || *l.Spend.Weekly > 1_000_000_000_999_999_999 ||
		l.Calls == nil || len(l.Calls) > modelLedgerMax {
		return l, modelLedgerUnavailable()
	}
	seen := make(map[string]bool, len(l.Calls))
	for _, c := range l.Calls {
		_, tokens, ok := modelgate.WorstCase(c.Model, c.MaxOutput, c.Count)
		if !ok || c.ID == "" || seen[c.ID] || c.Session == "" || c.At.IsZero() || c.At.After(l.Clock) ||
			c.Tokens < 0 || c.Tokens > tokens || c.Ended.IsZero() && c.Tokens != tokens ||
			!c.Ended.IsZero() && (c.Ended.Before(c.At) || c.Ended.After(l.Clock)) {
			return l, modelLedgerUnavailable()
		}
		seen[c.ID] = true
	}
	return l, nil
}

func (l *modelLedger) advance(now time.Time) {
	now = now.UTC()
	if !now.After(l.Clock) {
		return
	}
	if !now.Truncate(24 * time.Hour).Equal(l.Clock.UTC().Truncate(24 * time.Hour)) {
		*l.Spend.Daily = 0
	}
	if !modelWeek(now).Equal(modelWeek(l.Clock)) {
		*l.Spend.Weekly = 0
	}
	l.Clock = now
	l.Calls = slices.DeleteFunc(l.Calls, func(c modelCall) bool {
		if !c.Ended.IsZero() {
			return now.Sub(c.Ended) >= time.Minute
		}
		return now.Sub(c.At) >= modelgate.CallTimeout+15*time.Second
	})
}

func (l modelLedger) checkBudget(c ModelGateConfig, price int64) error {
	if l.Tripped {
		return modelLedgerUnavailable()
	}
	if c.Daily-*l.Spend.Daily < price || c.Daily <= *l.Spend.Daily {
		return tooManyRequests("Claude Duet daily model budget is spent or cannot cover the reservation")
	}
	if c.Weekly-*l.Spend.Weekly < price || c.Weekly <= *l.Spend.Weekly {
		return tooManyRequests("Claude Duet weekly model budget is spent or cannot cover the reservation")
	}
	return nil
}

func (s *Server) checkDuetStartSpend(ctx context.Context, cm *corev1.ConfigMap, p v1alpha1.CallerPolicySpec, agent string, now time.Time) error {
	if agent != "claude" {
		return s.checkDuetAllowance(ctx, p, agent, now)
	}
	if !s.ModelGate.enabled() {
		return modelLedgerUnavailable()
	}
	l, err := decodeModelLedger(cm)
	if err != nil {
		return err
	}
	l.advance(now)
	return l.checkBudget(s.ModelGate, 0)
}

func (s *Server) readModelLedger(ctx context.Context) (*corev1.ConfigMap, modelLedger, error) {
	// Share the resourceVersion with start charges. Moving these keys into
	// separate objects would let a start race past a newly spent budget.
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: callerPolicyNamespace, Name: duetLedgerName}
	if s.Live == nil || s.Client == nil || s.Live.Get(ctx, key, &cm) != nil {
		return nil, modelLedger{}, modelLedgerUnavailable()
	}
	l, err := decodeModelLedger(&cm)
	return &cm, l, err
}

func (s *Server) updateModelLedger(ctx context.Context, update func(*modelLedger) error) error {
	for range duetLedgerRetries {
		cm, l, err := s.readModelLedger(ctx)
		if err != nil {
			return err
		}
		l.advance(s.now())
		if err := update(&l); err != nil {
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
			// An unconfirmed reservation never permits a call. It may have
			// been persisted, in which case the budget holds the whole amount.
			return modelLedgerUnavailable()
		}
		return nil
	}
	return modelLedgerUnavailable()
}

func (s *Server) reserveModelCall(ctx context.Context, auth modelgate.Authorization, req modelgate.OperatorRequest) (string, error) {
	cost, tokens, ok := modelgate.WorstCase(req.Model, req.MaxOutput, req.Count)
	if !ok {
		return "", forbidden("Claude Duet model reservation is not priced")
	}
	id := string(uuid.NewUUID())
	err := s.updateModelLedger(ctx, func(l *modelLedger) error {
		if !s.ModelGate.enabled() || !s.now().Before(auth.Deadline) || l.Clock.After(s.now().UTC().Add(5*time.Second)) {
			return modelLedgerUnavailable()
		}
		if err := l.checkBudget(s.ModelGate, cost); err != nil {
			return err
		}
		inFlight, requests, used := 0, 0, int64(0)
		for _, c := range l.Calls {
			if auth.SessionUID != c.Session {
				continue
			}
			if c.Ended.IsZero() {
				inFlight++
			}
			// Hold the rate reservation while the stream can still generate
			// tokens, even if it began in an earlier minute.
			if l.Clock.Sub(c.At) < time.Minute {
				requests++
			}
			if c.Ended.IsZero() || l.Clock.Sub(c.Ended) < time.Minute {
				used += c.Tokens
			}
		}
		if len(l.Calls) >= modelLedgerMax || inFlight >= modelgate.MaxInFlight ||
			requests >= modelgate.RequestsPerMin || used+tokens > modelgate.TokensPerMin {
			return tooManyRequests("Claude Duet model call limit is reached")
		}
		*l.Spend.Daily += cost
		*l.Spend.Weekly += cost
		l.Calls = append(l.Calls, modelCall{
			ID: id, Session: auth.SessionUID, At: l.Clock, Model: req.Model,
			MaxOutput: req.MaxOutput, Count: req.Count, Tokens: tokens,
		})
		return nil
	})
	return id, err
}

func (s *Server) settleModelCall(ctx context.Context, req modelgate.OperatorRequest) error {
	return s.updateModelLedger(ctx, func(l *modelLedger) error {
		for i := range l.Calls {
			c := &l.Calls[i]
			if c.ID != req.Reservation || !c.Ended.IsZero() {
				continue
			}
			c.Ended = l.Clock
			if req.Usage == nil {
				return nil // A broken call keeps its reservation.
			}
			reserved, _, _ := modelgate.WorstCase(c.Model, c.MaxOutput, c.Count)
			actual, ok := modelgate.ActualCost(c.Model, c.MaxOutput, c.Count, *req.Usage)
			if !ok || actual > reserved {
				return nil
			}
			refund := reserved - actual
			sameDay := c.At.UTC().Truncate(24 * time.Hour).Equal(l.Clock.UTC().Truncate(24 * time.Hour))
			sameWeek := modelWeek(c.At).Equal(modelWeek(l.Clock))
			if sameDay && refund > *l.Spend.Daily || sameWeek && refund > *l.Spend.Weekly {
				return modelLedgerUnavailable()
			}
			if sameDay {
				*l.Spend.Daily -= refund
			}
			if sameWeek {
				*l.Spend.Weekly -= refund
			}
			c.Tokens = req.Usage.TotalInput() + req.Usage.Output
			return nil
		}
		// An already settled or expired ID cannot issue a second refund.
		return nil
	})
}
