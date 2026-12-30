package asks

import (
	"context"
	"errors"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
)

func canCloseForRequester(obj *coord.Ask, now time.Time) bool {
	state, wanted := expiryStates(obj, now)
	return (obj.Spec.Type == string(apiv1.AskTypeInfo) || obj.Spec.Type == string(apiv1.AskTypeApproval)) &&
		state == apiv1.AskStateOpen && wanted == apiv1.AskStateOpen &&
		obj.Status.Answer == nil && obj.Status.Closure == nil &&
		obj.UID != "" && obj.Spec.Context.SessionName != "" && obj.Spec.Context.SessionUID != ""
}

type sessionObservation struct {
	session *v1alpha1.AgentSession
	gone    bool
	at      time.Time
}

func (s *Sweeper) observeSession(ctx context.Context, name string) sessionObservation {
	var session v1alpha1.AgentSession
	err := s.Store.Live.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: name}, &session)
	if err != nil {
		return sessionObservation{
			gone: objectNotFound(err, name, v1alpha1.GroupVersion.WithResource("agentsessions").GroupResource()),
			at:   s.now(),
		}
	}
	if session.Name != name || session.Namespace != Namespace || session.UID == "" || session.ResourceVersion == "" {
		return sessionObservation{}
	}
	switch session.Spec.Mode {
	case v1alpha1.ModeTask, v1alpha1.ModeRemote, v1alpha1.ModeLocal:
	default:
		return sessionObservation{}
	}
	return sessionObservation{session: &session, at: s.now()}
}

// A generic 404 can mean a missing resource or route. Only an exact
// object-not-found response supplies evidence of absence.
func objectNotFound(err error, name string, resource schema.GroupResource) bool {
	var status apierrors.APIStatus
	if !apierrors.IsNotFound(err) || !errors.As(err, &status) {
		return false
	}
	d := status.Status().Details
	return d != nil && d.Name == name && d.Group == resource.Group && d.Kind == resource.Resource
}

func (o sessionObservation) absent(uid string) bool {
	return o.gone || (o.session != nil && string(o.session.UID) != uid)
}

func (s *Sweeper) taskEndedFor(o sessionObservation, ask *coord.Ask) bool {
	session := o.session
	if session == nil || string(session.UID) != ask.Spec.Context.SessionUID || session.Spec.Mode != v1alpha1.ModeTask {
		return false
	}
	r, a := session.Status.TaskResult, session.Status.Agent
	if r == nil || a == nil || a.Status != protocol.AgentExited || a.Task == nil {
		return false
	}
	finished, created := a.Task.FinishedAt, ask.Spec.CreatedAt
	// Both fields have second precision. The same second could contain an
	// Ask from a continued executor that started just after the task exit.
	if finished.IsZero() || finished.After(o.at) || created.IsZero() || !created.Before(&finished) {
		return false
	}
	switch r.State {
	case v1alpha1.TaskResultSucceeded, v1alpha1.TaskResultFailed, v1alpha1.TaskResultTimedOut, v1alpha1.TaskResultUnknown:
	default:
		return false
	}
	if session.Spec.Caller != "" || session.Spec.Agent == v1alpha1.AgentCursor {
		return true // BuildResume refuses a summoned session or a Cursor task.
	}
	return (session.Spec.Agent == v1alpha1.AgentClaude || session.Spec.Agent == v1alpha1.AgentCodex) &&
		s.PrivateTaskResumeLatched != nil && s.PrivateTaskResumeLatched(session)
}

// The Session can retain an exited heartbeat while its next executor starts.
// Check the pod by Session name, even if status.podName has not caught up.
func (s *Sweeper) executorMatchesExit(ctx context.Context, session *v1alpha1.AgentSession) bool {
	var pod corev1.Pod
	err := s.Store.Live.Get(ctx, client.ObjectKeyFromObject(session), &pod)
	if err != nil {
		return objectNotFound(err, session.Name, corev1.Resource("pods"))
	}
	if pod.Name != session.Name || pod.Namespace != session.Namespace || pod.UID == "" || pod.ResourceVersion == "" || !metav1.IsControlledBy(&pod, session) {
		return false
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return true
	}
	a := session.Status.Agent
	if pod.Status.Phase != corev1.PodRunning || pod.DeletionTimestamp != nil || a.PodUID != string(pod.UID) || a.Boot != protocol.BootReady {
		return false
	}
	if session.Spec.Caller == "" && session.Spec.Agent != v1alpha1.AgentCursor && !controller.PodPrivateTaskResumeLatched(session, &pod) {
		return false
	}
	now, heartbeat := s.now(), a.LastHeartbeat
	if heartbeat.IsZero() || heartbeat.After(now) || now.Sub(heartbeat.Time) > 2*time.Minute || heartbeat.Before(&a.Task.FinishedAt) {
		return false
	}
	// A private Claude continuation can start in this same container before
	// agentd posts a heartbeat. Its Remote Control report plus exited shows
	// the one permitted continuation has already run and stopped.
	if session.Spec.Agent == v1alpha1.AgentClaude && session.Spec.Caller == "" && session.Spec.Workspace == nil {
		rc := session.Status.RemoteControl
		if rc == nil || rc.Name == "" || (rc.State != protocol.RemoteOffline && rc.State != protocol.RemoteLoginRequired) {
			return false
		}
	}
	for _, container := range pod.Status.ContainerStatuses {
		if container.Name == controller.ContainerName {
			run := container.State.Running
			return run != nil && !run.StartedAt.IsZero() && heartbeat.After(run.StartedAt.Time)
		}
	}
	return false
}

func (s *Sweeper) closeIfEnded(ctx context.Context, listed *coord.Ask, sessions map[string]sessionObservation, first time.Time) error {
	ref := listed.Spec.Context
	observation, ok := sessions[ref.SessionName]
	if !ok {
		observation = s.observeSession(ctx, ref.SessionName)
		sessions[ref.SessionName] = observation
	}
	absent := observation.absent(ref.SessionUID)
	if absent {
		if first.IsZero() || observation.at.Before(first) {
			first = observation.at
		}
		s.absentSince[listed.UID] = first
		if observation.at.Sub(first) < time.Minute {
			return nil
		}
	} else if !s.taskEndedFor(observation, listed) {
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
	if fresh.UID != listed.UID || fresh.ResourceVersion == "" ||
		fresh.Spec.Context.SessionName != ref.SessionName || fresh.Spec.Context.SessionUID != ref.SessionUID ||
		!canCloseForRequester(fresh, s.now()) {
		delete(s.absentSince, listed.UID)
		return nil
	}
	// Recheck the same proof after the fresh Ask read. A continuation may
	// have reported activity in the time since the first Session read.
	latest := s.observeSession(ctx, ref.SessionName)
	if absent {
		if !latest.absent(ref.SessionUID) || latest.at.Sub(first) < time.Minute {
			delete(s.absentSince, listed.UID)
			return nil
		}
	} else if !s.taskEndedFor(latest, fresh) || !s.executorMatchesExit(ctx, latest.session) {
		return nil
	}
	now := s.now()
	if !canCloseForRequester(fresh, now) {
		delete(s.absentSince, listed.UID)
		return nil
	}
	const reason = apiv1.AskClosureRequesterEnded
	stored := fresh.DeepCopy()
	fresh.Status.State = string(apiv1.AskStateWithdrawn)
	fresh.Status.Closure = &coord.AskClosure{Reason: reason, At: metav1.NewTime(whole(now))}
	patch := client.MergeFromWithOptions(stored, client.MergeFromWithOptimisticLock{})
	data, err := patch.Data(fresh)
	if err != nil {
		return err
	}
	// Decode into a target without the desired closure. A stale CRD can
	// prune it from the response, and decoding cannot clear an omitted field.
	if err := s.Store.Client.Status().Patch(ctx, fresh, client.RawPatch(patch.Type(), data), client.WithSubResourceBody(stored)); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return nil // another writer won; the next sweep starts with a live scan
		}
		return err
	}
	delete(s.absentSince, listed.UID)
	if c := stored.Status.Closure; c == nil || c.Reason != reason || !c.At.Equal(&fresh.Status.Closure.At) {
		s.closureDisabled = true
		s.Store.log().Error(nil, "ask status update dropped closure; requester closures disabled until operator restart")
		return s.repairClosureLabel(ctx, stored)
	}
	s.Store.log().Info("ask closed", "id", stored.Name, "reason", reason)
	Closed.WithLabelValues(reason).Inc()
	return s.repairClosureLabel(ctx, stored)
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
