package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const (
	// ConditionConfinedWorkersStopped shows whether the coordinator's stop
	// has reached every worker of the stopped run.
	ConditionConfinedWorkersStopped = "ConfinedWorkersStopped"

	confinedDeadlineGrace = 10 * time.Minute
	confinedRescueLimit   = 2 * time.Minute
	confinedHoldDeadline  = 15 * time.Minute
	confinedHoldEnded     = "ConfinedHoldEndedBeforeRescue"
	confinedStopRetry     = 5 * time.Second
	confinedParentRecheck = 30 * time.Second
)

func (r *Reconciler) confinedDeadline(ctx context.Context, s *v1alpha1.AgentSession) (time.Time, string, error) {
	deadline := s.ConfinedDeadline()
	if deadline.IsZero() || !r.now().Before(deadline.Add(confinedDeadlineGrace)) {
		return deadline, "confined-deadline", nil
	}
	if !s.IsConfinedCoordinator() {
		if r.APIReader == nil {
			return time.Time{}, "", errors.New("confined workers require a live coordinator reader")
		}
		var parent v1alpha1.AgentSession
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: s.Spec.Parent}, &parent)
		if err != nil && !apierrors.IsNotFound(err) {
			return time.Time{}, "", fmt.Errorf("read confined worker coordinator: %w", err)
		}
		if apierrors.IsNotFound(err) || !parent.OwnsConfinedWorker(s) || wantsPodGone(&parent) ||
			parent.Status.ArchivedAt != nil || parent.Annotations[v1alpha1.AnnotationDuetRun] != s.Annotations[v1alpha1.AnnotationDuetRun] {
			return deadline, "confined-coordinator-stop", nil
		}
		if bound := parent.ConfinedDeadline(); bound.Before(deadline) {
			deadline = bound
		}
	}
	if deadline.IsZero() || !r.now().Before(deadline.Add(confinedDeadlineGrace)) {
		return deadline, "confined-deadline", nil
	}
	return deadline, "", nil
}

func (r *Reconciler) suspendConfined(ctx context.Context, s *v1alpha1.AgentSession, reason string) error {
	_, err := PatchConfinedSuspend(ctx, r.Client, s, reason)
	return err
}

// PatchConfinedSuspend compares the session identity and run in the same write
// that suspends it. Status (including heartbeat resource versions) is irrelevant.
func PatchConfinedSuspend(ctx context.Context, c client.Client, s *v1alpha1.AgentSession, reason string) (*v1alpha1.AgentSession, error) {
	type operation struct {
		Op    string `json:"op"`
		Path  string `json:"path"`
		Value any    `json:"value"`
	}
	ops := []operation{{"test", "/metadata/uid", s.UID}}
	if s.Generation != 0 {
		ops = append(ops, operation{"test", "/metadata/generation", s.Generation})
	}
	annotationsPath := "/metadata/annotations"
	if run, present := s.Annotations[v1alpha1.AnnotationDuetRun]; present {
		ops = append(ops, operation{"test", annotationsPath + "/dev-env.haynesops.com~1duet-run", run})
	} else if len(s.Annotations) != 0 {
		// A first run has no annotation, so test the map to prove absence.
		ops = append(ops, operation{"test", annotationsPath, s.Annotations})
	}
	if len(s.Annotations) == 0 {
		ops = append(ops, operation{"add", annotationsPath, map[string]string{v1alpha1.AnnotationSuspendedBy: reason}})
	} else {
		ops = append(ops, operation{"add", annotationsPath + "/dev-env.haynesops.com~1suspended-by", reason})
	}
	ops = append(ops, operation{"add", "/spec/operatingMode", v1alpha1.OperatingModeSuspended})
	body, err := json.Marshal(ops)
	if err != nil {
		return nil, err
	}
	next := s.DeepCopy()
	next.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if err := c.Patch(ctx, next, client.RawPatch(types.JSONPatchType, body)); err != nil {
		if apierrors.IsInvalid(err) {
			return nil, apierrors.NewConflict(v1alpha1.GroupVersion.WithResource("agentsessions").GroupResource(), s.Name, errors.New("the confined session changed before suspend"))
		}
		return nil, err
	}
	return next, nil
}

func enqueueConfinedCoordinator(_ context.Context, obj client.Object) []ctrl.Request {
	worker, ok := obj.(*v1alpha1.AgentSession)
	if !ok || !worker.Spec.Confined || worker.IsConfinedCoordinator() || worker.Annotations[v1alpha1.AnnotationCapacityParentUID] == "" {
		return nil
	}
	return []ctrl.Request{{NamespacedName: client.ObjectKey{Namespace: worker.Namespace, Name: worker.Spec.Parent}}}
}

func (r *Reconciler) confinedWorkerStopStatus(ctx context.Context, root *v1alpha1.AgentSession) *metav1.Condition {
	if !root.IsConfinedCoordinator() || !wantsPodGone(root) && root.Annotations[v1alpha1.AnnotationDuetRun] == "" {
		return nil
	}
	condition := &metav1.Condition{
		Type: ConditionConfinedWorkersStopped, ObservedGeneration: root.Generation,
		Status: metav1.ConditionTrue, Reason: "WorkersStopped", Message: "The stopped coordinator run has no active worker pods.",
	}
	if err := r.stopConfinedWorkers(ctx, root, condition); err != nil {
		condition.Status, condition.Reason = metav1.ConditionFalse, "WorkerStopRetry"
		condition.Message = "The operator could not finish suspending the workers and will retry."
		ctrl.LoggerFrom(ctx).Error(err, "stop confined coordinator workers", "session", root.Name)
	}
	return condition
}

func (r *Reconciler) stopConfinedWorkers(ctx context.Context, root *v1alpha1.AgentSession, condition *metav1.Condition) error {
	if r.APIReader == nil {
		return errors.New("the live worker reader is unavailable")
	}
	var list v1alpha1.AgentSessionList
	if err := r.APIReader.List(ctx, &list, client.InNamespace(root.Namespace)); err != nil {
		return err
	}
	var failures error
	for i := range list.Items {
		worker := &list.Items[i]
		if !root.OwnsConfinedWorker(worker) || !wantsPodGone(root) && root.Annotations[v1alpha1.AnnotationDuetRun] == worker.Annotations[v1alpha1.AnnotationDuetRun] {
			continue
		}
		if !wantsPodGone(worker) && worker.Status.ArchivedAt == nil {
			// The list could have raced a coordinator resume. Confirm the
			// same coordinator run before touching a worker from that list.
			var live v1alpha1.AgentSession
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(root), &live); err != nil {
				return errors.Join(failures, err)
			}
			if live.UID != root.UID || wantsPodGone(&live) != wantsPodGone(root) ||
				live.Annotations[v1alpha1.AnnotationDuetRun] != root.Annotations[v1alpha1.AnnotationDuetRun] {
				return errors.Join(failures, errors.New("coordinator changed while stopping workers"))
			}
			if err := r.suspendConfined(ctx, worker, "confined-coordinator-stop"); err != nil {
				failures = errors.Join(failures, client.IgnoreNotFound(err))
			}
			condition.Status = metav1.ConditionFalse
		}
		pod, err := getOwned(ctx, r.APIReader, worker, worker.Name, &corev1.Pod{})
		switch {
		case err != nil:
			failures = errors.Join(failures, err)
		case pod.obj != nil && !podEnded(pod.obj):
			condition.Status = metav1.ConditionFalse
		}
	}
	if condition.Status == metav1.ConditionFalse {
		condition.Reason, condition.Message = "WorkersStopping", "The operator is waiting for the worker pods to stop."
	}
	return failures
}

// Check the live stop intent and Pod UID without depending on the heartbeat
// resourceVersion. The recorded rescue and delete still use preconditions.
func (r *Reconciler) confinedRescueTarget(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod) (*corev1.Pod, error) {
	if r.APIReader == nil {
		return nil, errors.New("the live rescue reader is unavailable")
	}
	var current v1alpha1.AgentSession
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &current); err != nil {
		return nil, err
	}
	if current.UID != s.UID || current.Generation != s.Generation || !wantsPodGone(&current) {
		return nil, nil
	}
	owned, err := getOwned(ctx, r.APIReader, &current, pod.Name, &corev1.Pod{})
	if err != nil || owned.obj == nil || owned.obj.UID != pod.UID || !owned.obj.DeletionTimestamp.IsZero() {
		return nil, err
	}
	return owned.obj, nil
}

// A pod's deadline starts before volume attach and image pull. Only
// shorten it once the hold container is up and rescue is about to start.
// Kubelet can still kill the pod if the controller stops during an exec.
func (r *Reconciler) armConfinedHoldRescue(ctx context.Context, pod *corev1.Pod) error {
	if pod.Status.StartTime == nil {
		return nil
	}
	remaining := r.confinedRescueTimeout() + confinedHoldMargin
	elapsed := max(0, r.now().Sub(pod.Status.StartTime.Time))
	seconds := int64((elapsed + remaining + time.Second - 1) / time.Second)
	if pod.Spec.ActiveDeadlineSeconds != nil && *pod.Spec.ActiveDeadlineSeconds <= seconds {
		return nil
	}
	before := pod.DeepCopy()
	pod.Spec.ActiveDeadlineSeconds = ptr.To(seconds)
	return r.Client.Patch(ctx, pod, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
}

func (r *Reconciler) endedConfinedHoldRescue(s *v1alpha1.AgentSession, pod *corev1.Pod) *v1alpha1.RescueStatus {
	rec, _ := r.failedConfinedRescue(s, pod, nil)
	rec.Message = "The confined hold pod ended before it could rescue the HOME. Its HOME volume stays."
	if r.transientRetryRefused(s) == nil {
		scheduleTransientRetry(s, rec, confinedHoldEnded, r.holdRetry())
	}
	return rec
}

func (r *Reconciler) confinedRescueTimeout() time.Duration {
	if r.confinedRescueWait > 0 {
		return r.confinedRescueWait
	}
	return confinedRescueLimit
}

func rescueConfined(ctx context.Context, rescuer Rescuer, pod *corev1.Pod, timeout time.Duration) (protocol.RescueReport, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type result struct {
		report protocol.RescueReport
		err    error
	}
	done := make(chan result, 1)
	go func() {
		report, err := rescuer.Rescue(ctx, pod)
		done <- result{report, err}
	}()
	select {
	case res := <-done:
		return res.report, res.err
	case <-ctx.Done():
		return protocol.RescueReport{}, ctx.Err()
	}
}

func (r *Reconciler) failedConfinedRescue(s *v1alpha1.AgentSession, pod *corev1.Pod, err error) (*v1alpha1.RescueStatus, string) {
	now := metav1.NewTime(r.now())
	message := "The confined pod rescue did not complete. The operator is stopping the pod and keeping its HOME volume."
	reason := "ConfinedRescueUnavailable"
	if errors.Is(err, context.DeadlineExceeded) {
		message = "The confined pod rescue timed out. The operator is stopping the pod and keeping its HOME volume."
		reason = "ConfinedRescueTimedOut"
	}
	result := &v1alpha1.RescueStatus{PodUID: string(pod.UID), Generation: s.Generation, At: &now, Result: v1alpha1.RescueFailed, Message: message}
	if previous := s.Status.Rescue; previous != nil {
		result.LastBundle = previous.LastBundle
	}
	return result, reason
}

// Bound kubelet execution even if the controller is interrupted during a
// rescue. The reconcile clock is still authoritative for when to suspend.
func setConfinedPodDeadline(pod *corev1.Pod, until time.Duration) {
	seconds := max(1, int64(until.Round(time.Second)/time.Second))
	pod.Spec.ActiveDeadlineSeconds = ptr.To(seconds)
}
