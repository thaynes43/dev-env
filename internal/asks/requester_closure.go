package asks

import (
	"context"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func canCloseForRequester(obj *coord.Ask, now time.Time) bool {
	state, wanted := expiryStates(obj, now)
	return (obj.Spec.Type == string(apiv1.AskTypeInfo) || obj.Spec.Type == string(apiv1.AskTypeApproval)) &&
		state == apiv1.AskStateOpen && wanted == apiv1.AskStateOpen &&
		obj.Status.Answer == nil && obj.Status.Closure == nil &&
		obj.UID != "" && obj.Spec.Context.SessionName != "" && obj.Spec.Context.SessionUID != ""
}

type sessionObservation struct {
	uid   types.UID
	gone  bool
	ended bool
	at    time.Time
}

func (s *Sweeper) observeSession(ctx context.Context, name string) sessionObservation {
	var session v1alpha1.AgentSession
	err := s.Store.Live.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, &session)
	if err != nil {
		// A generic 404 can mean a missing resource or route. Only the
		// API server's not-found response for this exact object counts.
		var status apierrors.APIStatus
		if apierrors.IsNotFound(err) && errors.As(err, &status) {
			if d := status.Status().Details; d != nil && d.Name == name &&
				d.Group == v1alpha1.GroupVersion.Group && d.Kind == "agentsessions" {
				return sessionObservation{gone: true, at: s.now()}
			}
		}
		return sessionObservation{}
	}
	if session.Name != name || session.Namespace != Namespace || session.UID == "" || session.ResourceVersion == "" {
		return sessionObservation{}
	}
	switch session.Spec.Mode {
	case v1alpha1.ModeTask, v1alpha1.ModeRemote, v1alpha1.ModeLocal:
	default:
		return sessionObservation{}
	}
	o := sessionObservation{uid: session.UID, at: s.now()}
	if r := session.Status.TaskResult; session.Spec.Mode == v1alpha1.ModeTask && r != nil {
		switch r.State {
		case v1alpha1.TaskResultSucceeded, v1alpha1.TaskResultFailed, v1alpha1.TaskResultTimedOut, v1alpha1.TaskResultUnknown:
			o.ended = true
		}
	}
	return o
}

func (s *Sweeper) closeIfEnded(ctx context.Context, listed *coord.Ask, sessions map[string]sessionObservation, first time.Time) error {
	ref := listed.Spec.Context
	observation, ok := sessions[ref.SessionName]
	if !ok {
		observation = s.observeSession(ctx, ref.SessionName)
		sessions[ref.SessionName] = observation
	}
	switch {
	case observation.gone || observation.uid != "" && string(observation.uid) != ref.SessionUID:
		if first.IsZero() || observation.at.Before(first) {
			first = observation.at
		}
		s.absentSince[listed.UID] = first
		if observation.at.Sub(first) < time.Minute {
			return nil
		}
	case observation.ended && string(observation.uid) == ref.SessionUID:
	default:
		return nil
	}

	fresh, err := s.Store.load(ctx, listed.Name)
	if err != nil {
		delete(s.absentSince, listed.UID)
	}
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	now := s.now()
	if fresh.UID != listed.UID || fresh.ResourceVersion == "" ||
		fresh.Spec.Context.SessionName != ref.SessionName || fresh.Spec.Context.SessionUID != ref.SessionUID ||
		!canCloseForRequester(fresh, now) {
		return nil
	}
	const reason = apiv1.AskClosureRequesterEnded
	fresh.Status.State = string(apiv1.AskStateWithdrawn)
	fresh.Status.Closure = &coord.AskClosure{Reason: reason, At: metav1.NewTime(whole(now))}
	if err := s.Store.Client.Status().Update(ctx, fresh); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return nil // another writer won; the next sweep starts with a live scan
		}
		return err
	}
	delete(s.absentSince, listed.UID)
	s.Store.log().Info("ask closed", "id", fresh.Name, "reason", reason)
	Closed.WithLabelValues(reason).Inc()
	return s.repairClosureLabel(ctx, fresh)
}

func (s *Sweeper) repairClosureLabel(ctx context.Context, obj *coord.Ask) error {
	state := string(apiv1.AskStateWithdrawn)
	if obj.Labels[StateLabel] == state || obj.UID == "" || obj.ResourceVersion == "" || obj.DeletionTimestamp != nil {
		return nil
	}
	raw, err := stateLabelPatch(obj, state)
	if err != nil {
		return err
	}
	return s.Store.Client.Patch(ctx, obj.DeepCopy(), client.RawPatch(types.JSONPatchType, raw))
}
