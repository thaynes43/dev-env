package asks

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

// Sweeper closes unanswered Asks in the operator leader. Enabled is the
// operator's --enable-asks flag; disabled means no reads or writes at all.
type Sweeper struct {
	Enabled bool
	Store   KubeStore
	Clock   clock.Clock
	Every   time.Duration

	// PrivateTaskResumeLatched is the controller's boot decision for a new
	// provider pod under the current flags.
	PrivateTaskResumeLatched func(*v1alpha1.AgentSession) bool

	// Only the leader's sweep loop owns these observations.
	absentSince     map[types.UID]time.Time
	closureDisabled bool
}

func (*Sweeper) NeedLeaderElection() bool { return true }

func (s *Sweeper) Start(ctx context.Context) error {
	if !s.Enabled {
		return nil
	}
	clk := s.Clock
	if clk == nil {
		clk = clock.RealClock{}
	}
	every := s.Every
	if every <= 0 {
		every = time.Minute
	}
	for {
		s.Sweep(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-clk.After(every):
		}
	}
}

// Sweep runs on the leader loop. Each status mutation rereads the Ask live
// and uses its resourceVersion.
func (s *Sweeper) Sweep(ctx context.Context) {
	if !s.Enabled || s.Store.ready() != nil {
		return
	}
	now := s.now()
	previous := s.absentSince
	s.absentSince = make(map[types.UID]time.Time)
	candidates, err := s.sweepPages(ctx, now)
	if err != nil {
		s.Store.log().Error(nil, "ask sweep scan failed", "reason", expiryErrorReason(err))
		return
	}
	sessions := make(map[string]sessionObservation)
	for _, obj := range candidates {
		if s.closureDisabled {
			break
		}
		if err := s.closeIfEnded(ctx, obj, sessions, previous[obj.UID]); err != nil {
			s.Store.log().Error(nil, "ask requester closure failed", "id", obj.Name, "reason", expiryErrorReason(err))
		}
	}
}

func (s *Sweeper) sweepAsk(ctx context.Context, obj *coord.Ask, now time.Time) error {
	state, wanted := expiryStates(obj, now)
	switch {
	case state == apiv1.AskStateWithdrawn && obj.Status.Closure != nil:
		return s.repairClosureLabel(ctx, obj)
	case state == apiv1.AskStateAnswered || state == apiv1.AskStateWithdrawn:
		return nil
	case state != wanted || obj.Labels[StateLabel] != string(wanted):
		return s.expire(ctx, obj.Name, now)
	}
	return nil
}

func (s *Sweeper) now() time.Time {
	if s.Clock != nil {
		return s.Clock.Now()
	}
	return time.Now()
}

// Sweep at most nine pages of 500 records (namespace capacity is 4096).
// Ignore the state label so records remain visible after a partial write.
// Expire and repair each page as it arrives. Closure needs a complete scan.
func (s *Sweeper) sweepPages(ctx context.Context, now time.Time) ([]*coord.Ask, error) {
	var candidates []*coord.Ask
	cursor := ""
	for page := 0; page < 9; page++ {
		var list coord.AskList
		if err := s.Store.Live.List(ctx, &list, client.InNamespace(Namespace), client.Limit(500), client.Continue(cursor)); err != nil {
			return nil, err
		}
		for i := range list.Items {
			obj := &list.Items[i]
			if err := s.sweepAsk(ctx, obj, now); err != nil {
				s.Store.log().Error(nil, "ask expiry or label repair failed", "id", obj.Name, "reason", expiryErrorReason(err))
				continue
			}
			if !s.closureDisabled && canCloseForRequester(obj, now) {
				candidates = append(candidates, obj)
			}
		}
		cursor = list.Continue
		if cursor == "" {
			return candidates, nil
		}
	}
	return nil, ErrUnavailable
}

func expiryErrorReason(err error) string {
	switch {
	case errors.Is(err, ErrNotFound):
		return "NotFound"
	case errors.Is(err, ErrUnavailable):
		return "Unavailable"
	case errors.Is(err, ErrConflict):
		return "Conflict"
	default:
		return string(apierrors.ReasonForError(err))
	}
}

// expiryStates reads only lifecycle fields, without validating Ask prose.
// A grant ask has no deadline. The sweeper does not move it to expired
// because a clock passed; an empty state still reads as open.
func expiryStates(obj *coord.Ask, now time.Time) (apiv1.AskState, apiv1.AskState) {
	state := apiv1.AskState(obj.Status.State)
	if state == "" {
		state = apiv1.AskStateOpen
	}
	if obj.Spec.Type == string(apiv1.AskTypeGrant) {
		return state, state
	}
	wire := apiv1.Ask{State: state, Type: apiv1.AskType(obj.Spec.Type), ExpiresAt: obj.Spec.ExpiresAt.Time}
	if obj.Spec.Scope != nil {
		wire.Scope = &apiv1.AskScope{ExpiresAt: obj.Spec.Scope.ExpiresAt.Time}
	}
	return state, wire.EffectiveState(now)
}

func (s *Sweeper) expire(ctx context.Context, id string, now time.Time) error {
	for attempt := 0; attempt < 4; attempt++ {
		obj, err := s.Store.load(ctx, id)
		if err != nil {
			return err
		}
		state, wanted := expiryStates(obj, now)
		switch state {
		case apiv1.AskStateAnswered, apiv1.AskStateWithdrawn:
			return nil // neither their status nor their metadata is ours to change
		case apiv1.AskStateOpen, apiv1.AskStateExpired:
		default:
			return ErrUnavailable
		}
		if state == apiv1.AskStateOpen && wanted == apiv1.AskStateExpired {
			obj.Status.State = string(wanted)
			if err := s.Store.Client.Status().Update(ctx, obj); err != nil {
				if apierrors.IsConflict(err) {
					continue // an answer may have won; reread before doing anything
				}
				return err
			}
		}
		if obj.Labels[StateLabel] == string(wanted) {
			return nil
		}
		base := obj.DeepCopy()
		if obj.Labels == nil {
			obj.Labels = map[string]string{}
		}
		obj.Labels[StateLabel] = string(wanted)
		// The optimistic lock prevents a label repair overwriting the state
		// label of an answer that committed since our read.
		err = s.Store.Client.Patch(ctx, obj, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
		if apierrors.IsConflict(err) {
			continue
		}
		return err
	}
	return ErrConflict
}
