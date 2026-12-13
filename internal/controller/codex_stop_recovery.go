package controller

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
)

type codexStopRescuer interface {
	ProbeCodexStopRecovery(context.Context, client.Reader, *v1alpha1.AgentSession, *corev1.Pod) (CodexStopProbe, error)
	RescueCodexStop(context.Context, *v1alpha1.AgentSession, *corev1.Pod, protocol.CodexStopBinding) (protocol.RescueReport, error)
}

var (
	codexStopReread = ctrl.Result{RequeueAfter: time.Second}
	codexStopRetry  = ctrl.Result{RequeueAfter: rescueRetry}
)

const (
	codexStopPendingReason   = "CodexStopPending"
	codexStopPendingMessage  = "Stop and rescue are pending. A resume waits for this pod to be replaced."
	codexStopConflictReason  = "CodexStopBindingConflict"
	codexStopConflictMessage = "The recorded Codex stop target could not be confirmed. The pod and HOME are retained."
	codexStopImageUnresolved = "CodexStopImageDigestUnresolved"
)

// Throttle the supported unbound refusal on unrelated watch events while
// the image digest is unresolved. Durable retry timing begins with an operation.
type codexStopFallbackAttempts struct {
	mu        sync.Mutex
	nextByPod map[types.UID]time.Time
}

func (a *codexStopFallbackAttempts) next(pod types.UID, now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	if wait := a.nextByPod[pod].Sub(now); wait > 0 {
		return wait
	}
	for uid, deadline := range a.nextByPod {
		if !now.Before(deadline) {
			delete(a.nextByPod, uid)
		}
	}
	if a.nextByPod == nil {
		a.nextByPod = make(map[types.UID]time.Time)
	}
	a.nextByPod[pod] = now.Add(rescueRetry)
	return 0
}

type codexStopView struct {
	s    *v1alpha1.AgentSession
	pod  *corev1.Pod
	home *corev1.PersistentVolumeClaim
}

func (r *Reconciler) readCodexStopView(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod) *codexStopView {
	if r.APIReader == nil || pod == nil {
		return nil
	}
	var current v1alpha1.AgentSession
	var target corev1.Pod
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &current); err != nil ||
		current.UID != s.UID || current.Generation != s.Generation {
		return nil
	}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(pod), &target); err != nil ||
		target.UID == "" || target.UID != pod.UID || !target.DeletionTimestamp.IsZero() ||
		!CodexStopPodNamed(&current, &target) || !codexStopProtectedExec(&target) {
		return nil
	}
	v := &codexStopView{s: &current, pod: &target}
	var claim corev1.PersistentVolumeClaim
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: HomeClaimName(s.Name)}, &claim); err == nil &&
		codexStopUsesHome(&current, &target, &claim) {
		v.home = &claim
	}
	return v
}

func (v *codexStopView) originalHome() bool {
	return v.home != nil && v.pod.Annotations[codexStopHomeUIDAnnotation] == string(v.home.UID)
}

func (v *codexStopView) matchesCapability(c *v1alpha1.CodexRemoteStopCapability) bool {
	if c == nil || c.Version != protocol.CodexStopRecoveryProtocol || !v.originalHome() ||
		c.SessionUID != string(v.s.UID) || c.PodUID != string(v.pod.UID) ||
		c.HomeClaimName != v.home.Name || c.HomeClaimUID != string(v.home.UID) ||
		c.NodeName != v.pod.Spec.NodeName || c.NodeName == "" || c.NodeUID == "" {
		return false
	}
	image := codexStopObservedImage(v.pod)
	return c.ImageDigest != "" &&
		codexStopPullableImage(image.specImage, c.ImageID) == c.ImageDigest &&
		codexStopPullableImage(image.specImage, image.imageID) == c.ImageDigest
}

func (v *codexStopView) matchesOperation(op *v1alpha1.CodexRemoteStopStatus, c *v1alpha1.CodexRemoteStopCapability) bool {
	return op != nil && op.Version == protocol.CodexStopRecoveryProtocol &&
		op.Phase == v1alpha1.CodexRemoteStopPending && op.PodRole == v1alpha1.CodexRemoteStopExecutor &&
		!isHoldPod(v.pod) && codexStopRequest(op).Valid() &&
		op.SessionUID == c.SessionUID && op.PodUID == c.PodUID &&
		op.HomeClaimName == c.HomeClaimName && op.HomeClaimUID == c.HomeClaimUID &&
		op.NodeName == c.NodeName && op.NodeUID == c.NodeUID && op.RecoveryImageDigest == c.ImageDigest &&
		!op.StartedAt.IsZero() && !op.LastAttemptAt.Before(&op.StartedAt) &&
		op.Receipt == nil && op.Rescue == nil && op.RemovalCommittedAt == nil &&
		op.Terminated == nil && op.RecoveryAck == nil && op.RecoveryHoldUID == "" &&
		op.RecoveryHoldNodeName == "" && op.RecoveryHoldNodeUID == "" && op.RecoveryHoldRescueAttempted == nil &&
		op.RecoveryHoldTerminated == nil && op.RecoveryHoldAck == nil
}

func codexStopRequest(op *v1alpha1.CodexRemoteStopStatus) protocol.CodexStopBinding {
	return protocol.CodexStopBinding{OperationID: op.OperationID, SessionUID: op.SessionUID, PodUID: op.PodUID}
}

func (r *Reconciler) codexStopNodeUID(ctx context.Context, name string, recorded string) string {
	var node corev1.Node
	if name == "" {
		return ""
	}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, &node); err != nil {
		// Reuse the confirmed target's node identity when it is unreadable.
		// This value identifies the node and carries no exit evidence.
		return recorded
	}
	if !node.DeletionTimestamp.IsZero() {
		return ""
	}
	return string(node.UID)
}

// reconcileCodexStop owns the original executor's operation ahead of the
// legacy lifecycle. Slice B2 consumes RemovalCommitted and handles loss and
// holds. Until then this lane retains the target even after a completed rescue.
func (r *Reconciler) reconcileCodexStop(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod) (ctrl.Result, bool, error) {
	if !codexworkbench.IsHost(s) || s.Spec.Workspace != nil {
		return ctrl.Result{}, false, nil
	}
	capability, operation := s.Status.CodexRemoteStopCapability, s.Status.CodexRemoteStop
	recorded := capability != nil || operation != nil
	rescuer, hasRescuer := r.Rescuer.(codexStopRescuer)
	if !recorded && (!hasRescuer || !CodexStopPodNamed(s, pod) || isHoldPod(pod) ||
		!pod.DeletionTimestamp.IsZero() || !wantsPodGone(s) || !needsRescue(s, pod, r.clock(), r.holdRetry())) {
		return ctrl.Result{}, false, nil
	}

	return r.advanceCodexStop(ctx, s, pod, rescuer)
}

func (r *Reconciler) advanceCodexStop(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	if pod == nil || privateHistoryProtected(s) {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	v := r.readCodexStopView(ctx, s, pod)
	if v == nil {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if v.s.ResourceVersion != s.ResourceVersion || v.pod.ResourceVersion != pod.ResourceVersion {
		return codexStopReread, true, nil
	}
	op, capability := v.s.Status.CodexRemoteStop, v.s.Status.CodexRemoteStopCapability
	if capability == nil && op == nil {
		if rescuer == nil {
			return r.blockCodexStop(ctx, v.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
		}
		return r.qualifyCodexStop(ctx, v, rescuer)
	}
	if !v.matchesCapability(capability) ||
		r.codexStopNodeUID(ctx, capability.NodeName, capability.NodeUID) != capability.NodeUID {
		return r.blockCodexStop(ctx, v.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if op != nil && op.Phase == v1alpha1.CodexRemoteStopRemovalCommitted {
		return r.blockCodexStop(ctx, v.s, codexStopPendingReason, "The stop and rescue are recorded. Replacement is pending.", ctrl.Result{})
	}
	if op != nil && !v.matchesOperation(op, capability) {
		return r.blockCodexStop(ctx, v.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if op == nil && !wantsPodGone(v.s) {
		return ctrl.Result{}, false, nil
	}
	if rescuer == nil {
		return r.blockCodexStop(ctx, v.s, codexStopPendingReason, codexStopPendingMessage, codexStopRetry)
	}
	return r.attemptCodexStop(ctx, v, rescuer)
}

func (r *Reconciler) qualifyCodexStop(ctx context.Context, v *codexStopView, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	probe, probeErr := rescuer.ProbeCodexStopRecovery(ctx, r.APIReader, v.s, v.pod)
	current := r.readCodexStopView(ctx, v.s, v.pod)
	if current == nil || current.s.ResourceVersion != v.s.ResourceVersion ||
		codexStopObservedImage(current.pod) != codexStopObservedImage(v.pod) ||
		errors.Is(probeErr, errCodexStopExecTarget) {
		return codexStopReread, true, nil
	}
	if probeErr != nil {
		// The old image uses the existing rescue path, which checks cache
		// currency again and uses the protected legacy argv for this pod.
		return ctrl.Result{}, false, nil
	}
	image := codexStopPullableImage(probe.PodImage, probe.ImageID)
	if image == "" {
		// This agent advertised the bound protocol. The compatibility
		// request must refuse cleanly. Even an inconsistent success report
		// here is no evidence and cannot enter the legacy removal path.
		wait := r.codexStopFallback.next(current.pod.UID, r.clock())
		if wait == 0 {
			_, _ = r.Rescuer.Rescue(ctx, current.pod)
			wait = rescueRetry
		}
		return r.blockCodexStop(ctx, current.s, codexStopImageUnresolved,
			"Stop is waiting for a verified recovery image digest. HOME is retained.", ctrl.Result{RequeueAfter: wait})
	}
	nodeUID := r.codexStopNodeUID(ctx, current.pod.Spec.NodeName, "")
	observed := codexStopObservedImage(current.pod)
	if nodeUID == "" || !current.originalHome() ||
		observed.specImage != probe.PodImage || observed.imageID != probe.ImageID || observed.restarts != probe.ContainerRestartCount {
		return r.blockCodexStop(ctx, current.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	next := current.s.DeepCopy()
	next.Status.CodexRemoteStopCapability = &v1alpha1.CodexRemoteStopCapability{
		Version: protocol.CodexStopRecoveryProtocol, SessionUID: string(next.UID), PodUID: string(current.pod.UID),
		HomeClaimName: current.home.Name, HomeClaimUID: string(current.home.UID),
		NodeName: current.pod.Spec.NodeName, NodeUID: nodeUID, AgentVersion: probe.Version.Version,
		ImageID: probe.ImageID, ImageDigest: image, ContainerRestartCount: probe.ContainerRestartCount,
		VerifiedAt: metav1.NewTime(probe.VerifiedAt.Truncate(time.Second)),
	}
	confirmed, err := r.writeCodexStopAcknowledged(ctx, current, next)
	if err != nil || confirmed == nil {
		return codexStopReread, true, err
	}
	return r.attemptCodexStop(ctx, confirmed, rescuer)
}

func (r *Reconciler) attemptCodexStop(ctx context.Context, v *codexStopView, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	if podEnded(v.pod) || podNeverStarted(v.pod) || isHoldPod(v.pod) {
		return r.blockCodexStop(ctx, v.s, codexStopPendingReason, codexStopPendingMessage, codexStopRetry)
	}
	op := v.s.Status.CodexRemoteStop
	now := metav1.NewTime(r.clock().Truncate(time.Second))
	if op != nil {
		if wait := op.LastAttemptAt.Add(rescueRetry).Sub(r.clock()); wait > 0 {
			message := codexStopPendingMessage
			if blocked := meta.FindStatusCondition(v.s.Status.Conditions, ConditionRemovalBlocked); blocked != nil &&
				blocked.Reason == codexStopPendingReason {
				message = blocked.Message
			}
			return r.blockCodexStop(ctx, v.s, codexStopPendingReason, message, ctrl.Result{RequeueAfter: wait})
		}
	}
	next := v.s.DeepCopy()
	if op == nil {
		c := next.Status.CodexRemoteStopCapability
		next.Status.CodexRemoteStop = &v1alpha1.CodexRemoteStopStatus{
			Version: protocol.CodexStopRecoveryProtocol, OperationID: uuid.NewString(), SessionUID: c.SessionUID,
			PodUID: c.PodUID, PodRole: v1alpha1.CodexRemoteStopExecutor, HomeClaimName: c.HomeClaimName, HomeClaimUID: c.HomeClaimUID,
			NodeName: c.NodeName, NodeUID: c.NodeUID, RecoveryImageDigest: c.ImageDigest,
			StartedAt: now, Phase: v1alpha1.CodexRemoteStopPending,
		}
	}
	next.Status.CodexRemoteStop.LastAttemptAt = now
	setCodexStopBlocked(next, codexStopPendingReason, codexStopPendingMessage)
	confirmed, err := r.writeCodexStopAcknowledged(ctx, v, next)
	if err != nil || confirmed == nil {
		return codexStopReread, true, err
	}
	if !confirmed.matchesOperation(confirmed.s.Status.CodexRemoteStop, confirmed.s.Status.CodexRemoteStopCapability) ||
		podEnded(confirmed.pod) || podNeverStarted(confirmed.pod) {
		return codexStopRetry, true, nil
	}
	return r.runCodexStop(ctx, confirmed, rescuer)
}

func (r *Reconciler) writeCodexStopAcknowledged(ctx context.Context, v *codexStopView, next *v1alpha1.AgentSession) (*codexStopView, error) {
	capability := next.Status.CodexRemoteStopCapability.DeepCopy()
	operation := next.Status.CodexRemoteStop.DeepCopy()
	rescue := next.Status.Rescue.DeepCopy()
	matches := func(s *v1alpha1.AgentSession) bool {
		return s.UID == v.s.UID && s.Generation == v.s.Generation &&
			apiequality.Semantic.DeepEqual(capability, s.Status.CodexRemoteStopCapability) &&
			apiequality.Semantic.DeepEqual(operation, s.Status.CodexRemoteStop) &&
			apiequality.Semantic.DeepEqual(rescue, s.Status.Rescue)
	}
	if err := r.Client.Status().Update(ctx, next); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	if !matches(next) {
		return nil, nil
	}
	current := r.readCodexStopView(ctx, v.s, v.pod)
	if current == nil || !matches(current.s) || !current.matchesCapability(capability) {
		return nil, nil
	}
	recordedNodeUID := ""
	if v.s.Status.CodexRemoteStopCapability != nil {
		recordedNodeUID = capability.NodeUID
	}
	if r.codexStopNodeUID(ctx, capability.NodeName, recordedNodeUID) != capability.NodeUID {
		return nil, nil
	}
	// The first capability ACK must still describe the observation that
	// qualified it. Subsequent attempts use the immutable capability even
	// across an agent-container restart on this pod and image.
	if v.s.Status.CodexRemoteStopCapability == nil &&
		codexStopObservedImage(current.pod) != codexStopObservedImage(v.pod) {
		return nil, nil
	}
	return current, nil
}

func (r *Reconciler) runCodexStop(ctx context.Context, v *codexStopView, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	op := v.s.Status.CodexRemoteStop
	request := codexStopRequest(op)
	report, stopErr := rescuer.RescueCodexStop(ctx, v.s, v.pod, request)
	current := r.readCodexStopView(ctx, v.s, v.pod)
	if current == nil || !apiequality.Semantic.DeepEqual(op, current.s.Status.CodexRemoteStop) ||
		!apiequality.Semantic.DeepEqual(v.s.Status.CodexRemoteStopCapability, current.s.Status.CodexRemoteStopCapability) ||
		!current.matchesCapability(current.s.Status.CodexRemoteStopCapability) ||
		!current.matchesOperation(op, current.s.Status.CodexRemoteStopCapability) ||
		r.codexStopNodeUID(ctx, op.NodeName, op.NodeUID) != op.NodeUID {
		// A resume before commit changes the generation. Retry this same
		// operation against the new generation; never relabel this report.
		return codexStopReread, true, nil
	}
	switch {
	case errors.Is(stopErr, errCodexStopReceipt), stopErr == nil && !codexStopReportMatches(report, request):
		return r.blockCodexStop(ctx, current.s, codexStopPendingReason,
			"The Codex stop receipt does not match the recorded operation. Stop will retry.", codexStopRetry)
	case stopErr != nil:
		message := "The Codex stop or rescue did not finish. Stop will retry."
		if strings.Contains(stopErr.Error(), "codex host lifecycle is busy; stop and launch cannot overlap") {
			message = "The Codex lifecycle is busy. Stop will retry."
		}
		return r.blockCodexStop(ctx, current.s, codexStopPendingReason, message, codexStopRetry)
	case len(report.Stamp) == 0 || len(report.Stamp) > 128:
		return r.blockCodexStop(ctx, current.s, codexStopPendingReason,
			"The Codex rescue report has an invalid stamp. Stop will retry.", codexStopRetry)
	}
	now := metav1.NewTime(r.clock().Truncate(time.Second))
	record, reason := verdict(current.s, current.pod, report, now)
	if reason == "ReportMismatch" {
		return r.blockCodexStop(ctx, current.s, codexStopPendingReason,
			"The Codex rescue report has contradictory evidence. Stop will retry.", codexStopRetry)
	}
	if r.transientRetryRefused(current.s) == nil {
		scheduleTransientRetry(current.s, record, reason, r.holdRetry())
	}
	next := current.s.DeepCopy()
	next.Status.Rescue = record
	setRescueCondition(next, &next.Status, reason)
	setCodexStopBlocked(next, codexStopPendingReason, "The stop and rescue are recorded. Replacement is pending.")
	done := next.Status.CodexRemoteStop
	done.Receipt = &v1alpha1.CodexRemoteStopReceipt{
		Version: protocol.CodexStopRecoveryProtocol, OperationID: op.OperationID, SessionUID: op.SessionUID, PodUID: op.PodUID,
	}
	done.Rescue = &v1alpha1.CodexRemoteStopRescue{PodUID: record.PodUID, Generation: record.Generation, Stamp: record.Stamp, Result: string(record.Result)}
	done.RemovalCommittedAt = &now
	done.Phase = v1alpha1.CodexRemoteStopRemovalCommitted
	confirmed, err := r.writeCodexStopAcknowledged(ctx, current, next)
	if err != nil || confirmed == nil {
		return codexStopReread, true, err
	}
	r.event(confirmed.s, eventType(record), "Rescue", reason, record.Message)
	return ctrl.Result{}, true, nil
}

func (r *Reconciler) blockCodexStop(ctx context.Context, s *v1alpha1.AgentSession, reason, message string, result ctrl.Result) (ctrl.Result, bool, error) {
	next := s.DeepCopy()
	setCodexStopBlocked(next, reason, message)
	if apiequality.Semantic.DeepEqual(next.Status, s.Status) {
		return result, true, nil
	}
	result, err := r.writeStatus(ctx, next, result)
	return result, true, err
}

func setCodexStopBlocked(s *v1alpha1.AgentSession, reason, message string) {
	s.Status.Phase = v1alpha1.PhasePending
	if s.Status.CodexRemoteStop != nil && s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended && s.DeletionTimestamp.IsZero() {
		s.Status.Phase = v1alpha1.PhaseSuspended
	}
	s.Status.PendingReason = message
	for _, c := range []metav1.Condition{
		{Type: ConditionPodReady, Status: metav1.ConditionFalse},
		{Type: ConditionRemovalBlocked, Status: metav1.ConditionTrue},
	} {
		c.Reason, c.Message, c.ObservedGeneration = reason, message, s.Generation
		meta.SetStatusCondition(&s.Status.Conditions, c)
	}
}
