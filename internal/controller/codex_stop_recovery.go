package controller

import (
	"context"
	"errors"
	"fmt"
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
)

type codexStopRescuer interface {
	ProbeCodexStopRecovery(context.Context, client.Reader, *v1alpha1.AgentSession, *corev1.Pod) (CodexStopProbe, error)
	RescueCodexStop(context.Context, *v1alpha1.AgentSession, *corev1.Pod, protocol.CodexStopBinding) (protocol.RescueReport, error)
}

var (
	codexStopReread         = ctrl.Result{RequeueAfter: time.Second}
	codexStopRetry          = ctrl.Result{RequeueAfter: rescueRetry}
	errCodexStopRead        = errors.New("could not read the current Codex stop target")
	errCodexStopUnpersisted = errors.New("the Codex stop recovery record did not persist")
)

const (
	codexStopPendingReason     = "CodexStopPending"
	codexStopPendingMessage    = "Resume is waiting. This computer started stopping and cannot restart in the same running instance. We are finishing its stop and saving its work. Your saved files and history are kept."
	codexStopConflictReason    = "CodexStopBindingConflict"
	codexStopConflictMessage   = "The recorded Codex stop binding could not be confirmed. HOME is retained while recovery waits."
	codexStopImageUnresolved   = "CodexStopImageDigestUnresolved"
	codexStopRecordUnpersisted = "CodexStopRecordNotPersisted"
	codexStopReadUnavailable   = "CodexStopTargetReadUnavailable"
	codexStopBackoffInitial    = 5 * time.Second
	codexStopBackoffMax        = 5 * time.Minute
)

// Pace qualification and unconfirmed status writes even on watch events.
// A confirmed stop attempt still uses the durable LastAttemptAt deadline.
type codexStopBackoffs struct {
	mu    sync.Mutex
	byKey map[codexStopBackoffKey]codexStopBackoff
}

type codexStopBackoffKey struct {
	pod           types.UID
	generation    int64
	holdOperation string
}

type codexStopBackoff struct {
	reason   string
	delay    time.Duration
	deadline time.Time
}

func (a *codexStopBackoffs) remaining(key codexStopBackoffKey, now time.Time) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.byKey[key].deadline.Sub(now)
}

func (a *codexStopBackoffs) fail(key codexStopBackoffKey, reason string, now time.Time, initial time.Duration) time.Duration {
	a.mu.Lock()
	defer a.mu.Unlock()
	// Reclaim abandoned keys after a full retry window has passed. Hold keys
	// can outlive their pods, so the same expiry applies to them.
	for old, retry := range a.byKey {
		if now.Sub(retry.deadline) > codexStopBackoffMax {
			delete(a.byKey, old)
		}
	}
	previous := a.byKey[key]
	delay := initial
	if previous.delay > 0 && (previous.reason == reason || key.holdOperation != "") {
		delay = min(2*previous.delay, codexStopBackoffMax)
	}
	if a.byKey == nil {
		a.byKey = make(map[codexStopBackoffKey]codexStopBackoff)
	}
	a.byKey[key] = codexStopBackoff{reason: reason, delay: delay, deadline: now.Add(delay)}
	return delay
}

func (a *codexStopBackoffs) clear(key codexStopBackoffKey) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.byKey, key)
}

type codexStopView struct {
	s     *v1alpha1.AgentSession
	pod   *corev1.Pod
	home  *corev1.PersistentVolumeClaim
	ended *v1alpha1.CodexRemoteStopTermination
}

func (v *codexStopView) backoffKey() codexStopBackoffKey {
	if op := v.s.Status.CodexRemoteStop; op != nil && op.Phase == v1alpha1.CodexRemoteStopRecoveryHold {
		return codexStopBackoffKey{pod: v.pod.UID, holdOperation: op.OperationID}
	}
	return codexStopBackoffKey{pod: v.pod.UID, generation: v.s.Generation}
}

// A completed operation is the HOME latch for the new pod. It supplies no
// stop intent or evidence for that pod.
func pendingCodexStopOperation(s *v1alpha1.AgentSession) *v1alpha1.CodexRemoteStopStatus {
	op := s.Status.CodexRemoteStop
	if op != nil && op.Phase != v1alpha1.CodexRemoteStopComplete {
		return op
	}
	return nil
}

func (r *Reconciler) readCodexStopView(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod) (*codexStopView, error) {
	if r.APIReader == nil {
		return nil, errCodexStopRead
	}
	var current v1alpha1.AgentSession
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &current); err != nil {
		return nil, codexStopReadError("Session", err)
	}
	if current.UID != s.UID || current.Generation != s.Generation {
		return nil, nil
	}
	var target corev1.Pod
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(pod), &target); err != nil {
		return nil, codexStopReadError("pod", err)
	}
	if target.UID == "" || target.UID != pod.UID || !target.DeletionTimestamp.IsZero() ||
		!CodexStopPodNamed(&current, &target) || !codexStopProtectedExec(&target) {
		return nil, nil
	}
	v := &codexStopView{s: &current, pod: &target}
	var claim corev1.PersistentVolumeClaim
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: HomeClaimName(s.Name)}, &claim); err != nil {
		return v, codexStopReadError("HOME claim", err)
	}
	if codexStopUsesHome(&current, &target, &claim) {
		v.home = &claim
	}
	return v, nil
}

func codexStopReadError(resource string, err error) error {
	if apierrors.IsNotFound(err) {
		return nil
	}
	return fmt.Errorf("%w: read %s: %w", errCodexStopRead, resource, err)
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
		op.Phase == v1alpha1.CodexRemoteStopPending && op.PodRole == codexStopPodRole(v.pod) && codexStopRequest(op).Valid() &&
		op.SessionUID == c.SessionUID && op.PodUID == c.PodUID &&
		op.HomeClaimName == c.HomeClaimName && op.HomeClaimUID == c.HomeClaimUID &&
		op.NodeName == c.NodeName && op.NodeUID == c.NodeUID && op.RecoveryImageDigest == c.ImageDigest &&
		!op.StartedAt.IsZero() && !op.LastAttemptAt.Before(&op.StartedAt) &&
		op.Receipt == nil && op.Rescue == nil && op.RemovalCommittedAt == nil &&
		op.Terminated == nil && op.RecoveryAck == nil && op.RecoveryHoldUID == "" &&
		op.RecoveryHoldNodeName == "" && op.RecoveryHoldNodeUID == "" && op.RecoveryHoldRescueAttempted == nil &&
		!op.RecoveryHoldRemovalPending && op.RecoveryHoldTerminated == nil && op.RecoveryHoldAck == nil
}

func codexStopRequest(op *v1alpha1.CodexRemoteStopStatus) protocol.CodexStopBinding {
	podUID := op.PodUID
	if op.Phase == v1alpha1.CodexRemoteStopRecoveryHold {
		podUID = op.RecoveryHoldUID
	}
	return protocol.CodexStopBinding{OperationID: op.OperationID, SessionUID: op.SessionUID, PodUID: podUID}
}

func codexStopPodRole(p *corev1.Pod) v1alpha1.CodexRemoteStopPodRole {
	if isHoldPod(p) {
		return v1alpha1.CodexRemoteStopHold
	}
	return v1alpha1.CodexRemoteStopExecutor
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

// reconcileCodexStop owns the recorded operation ahead of the legacy lifecycle.
func (r *Reconciler) reconcileCodexStop(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod) (ctrl.Result, bool, error) {
	capability, operation := s.Status.CodexRemoteStopCapability, s.Status.CodexRemoteStop
	if !codexStopScope(s) {
		if capability == nil && operation == nil {
			return ctrl.Result{}, false, nil
		}
		return r.clearIneligibleCodexStopRecords(ctx, s)
	}
	rescuer, hasRescuer := r.Rescuer.(codexStopRescuer)
	if operation != nil {
		return r.reconcileCodexStopOperation(ctx, s, rescuer)
	}
	if capability != nil {
		return r.reconcileCodexStopCapability(ctx, s, rescuer)
	}
	if !hasRescuer || !codexStopShouldQualify(s, pod, r.clock(), r.holdRetry()) {
		return ctrl.Result{}, false, nil
	}

	return r.advanceCodexStop(ctx, s, pod, rescuer)
}

// Agent, mode and workspace are immutable. A status-only disqualifier such as
// contradictory private history provides no authority to clear either latch.
func (r *Reconciler) clearIneligibleCodexStopRecords(ctx context.Context, s *v1alpha1.AgentSession) (ctrl.Result, bool, error) {
	if r.APIReader == nil {
		return ctrl.Result{}, true, errCodexStopRead
	}
	var live v1alpha1.AgentSession
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &live); err != nil {
		return codexStopReread, true, client.IgnoreNotFound(err)
	}
	if live.UID != s.UID || live.Generation != s.Generation || codexStopScope(&live) {
		return codexStopReread, true, nil
	}
	if live.Status.CodexRemoteStopCapability == nil && live.Status.CodexRemoteStop == nil {
		return ctrl.Result{}, false, nil
	}
	next := live.DeepCopy()
	next.Status.CodexRemoteStopCapability, next.Status.CodexRemoteStop = nil, nil
	err := r.Client.Status().Patch(ctx, next, client.MergeFromWithOptions(&live, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		err = nil
	}
	return codexStopReread, true, err
}

func codexStopShouldQualify(s *v1alpha1.AgentSession, pod *corev1.Pod, now time.Time, holdRetry time.Duration) bool {
	return CodexStopPodNamed(s, pod) && pod.DeletionTimestamp.IsZero() && wantsPodGone(s) && needsRescue(s, pod, now, holdRetry)
}

func (r *Reconciler) advanceCodexStop(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	if pod == nil || privateHistoryProtected(s) {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if pendingCodexStopOperation(s) != nil || wantsPodGone(s) {
		key := codexStopBackoffKey{pod: pod.UID, generation: s.Generation}
		if wait := r.codexStopBackoff.remaining(key, r.clock()); wait > 0 {
			return ctrl.Result{RequeueAfter: wait}, true, nil
		}
	}
	v, err := r.readCodexStopView(ctx, s, pod)
	if err != nil {
		return r.reportCodexStopReadError(ctx, s, err)
	}
	if v == nil {
		return r.blockCodexStop(ctx, s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	if v.s.ResourceVersion != s.ResourceVersion || v.pod.ResourceVersion != pod.ResourceVersion {
		return codexStopReread, true, nil
	}
	op, capability := pendingCodexStopOperation(v.s), v.s.Status.CodexRemoteStopCapability
	if op == nil && (capability == nil || capability.PodUID != string(v.pod.UID)) {
		if rescuer == nil {
			return r.blockCodexStop(ctx, v.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
		}
		return r.qualifyCodexStop(ctx, v, rescuer)
	}
	if !v.matchesCapability(capability) {
		return r.blockCodexStop(ctx, v.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	nodeUID := r.codexStopNodeUID(ctx, capability.NodeName, "")
	if nodeUID == "" {
		return r.blockCodexStop(ctx, v.s, codexStopReadUnavailable,
			"The recorded pod's node could not be confirmed. The pod and HOME are retained.", codexStopRetry, v.pod)
	}
	if nodeUID != capability.NodeUID {
		return r.blockCodexStop(ctx, v.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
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
	current, err := r.readCodexStopView(ctx, v.s, v.pod)
	if err != nil {
		return r.reportCodexStopReadError(ctx, v.s, err)
	}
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
		_, _ = r.Rescuer.Rescue(ctx, current.pod)
		wait := r.codexStopBackoff.fail(current.backoffKey(), codexStopImageUnresolved, r.clock(), rescueRetry)
		return r.blockCodexStop(ctx, current.s, codexStopImageUnresolved,
			"Stop is waiting. We cannot verify the recovery image digest for this computer. Your saved files are kept.", ctrl.Result{RequeueAfter: wait})
	}
	nodeUID := r.codexStopNodeUID(ctx, current.pod.Spec.NodeName, "")
	observed := codexStopObservedImage(current.pod)
	if nodeUID == "" || !current.originalHome() ||
		observed.specImage != probe.PodImage || observed.imageID != probe.ImageID || observed.restarts != probe.ContainerRestartCount {
		return r.blockCodexStop(ctx, current.s, codexStopConflictReason, codexStopConflictMessage, codexStopRetry)
	}
	next := current.s.DeepCopy()
	next.Status.CodexRemoteStopCapability = current.capability(probe, image, nodeUID)
	confirmed, err := r.writeCodexStopAcknowledged(ctx, current, next)
	if err != nil || confirmed == nil {
		return r.retryCodexStopAcknowledgement(ctx, current, confirmed, err)
	}
	return r.attemptCodexStop(ctx, confirmed, rescuer)
}

func (v *codexStopView) capability(probe CodexStopProbe, image, nodeUID string) *v1alpha1.CodexRemoteStopCapability {
	return &v1alpha1.CodexRemoteStopCapability{
		Version: protocol.CodexStopRecoveryProtocol, SessionUID: string(v.s.UID), PodUID: string(v.pod.UID),
		HomeClaimName: v.home.Name, HomeClaimUID: string(v.home.UID),
		NodeName: v.pod.Spec.NodeName, NodeUID: nodeUID, AgentVersion: probe.Version.Version,
		ImageID: probe.ImageID, ImageDigest: image, ContainerRestartCount: probe.ContainerRestartCount,
		VerifiedAt: metav1.NewTime(probe.VerifiedAt.Truncate(time.Second)),
	}
}

func (r *Reconciler) attemptCodexStop(ctx context.Context, v *codexStopView, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	if podEnded(v.pod) || podNeverStarted(v.pod) {
		return r.blockCodexStop(ctx, v.s, codexStopPendingReason, codexStopPendingMessage, codexStopRetry)
	}
	op := pendingCodexStopOperation(v.s)
	now := metav1.NewTime(r.clock().Truncate(time.Second))
	message := codexStopPendingMessage
	if op != nil {
		blocked := meta.FindStatusCondition(v.s.Status.Conditions, ConditionRemovalBlocked)
		if blocked != nil && blocked.Reason == codexStopPendingReason {
			message = blocked.Message
		}
		if wait := op.LastAttemptAt.Add(rescueRetry).Sub(r.clock()); wait > 0 {
			if blocked != nil && blocked.Reason == codexStopRecordUnpersisted {
				return r.blockCodexStop(ctx, v.s, blocked.Reason, blocked.Message, ctrl.Result{RequeueAfter: wait})
			}
			return r.blockCodexStop(ctx, v.s, codexStopPendingReason, message, ctrl.Result{RequeueAfter: wait})
		}
		if wait := codexStopHoldRetryWait(v.s, v.pod, r.clock(), r.holdRetry()); wait > 0 {
			return r.blockCodexStop(ctx, v.s, codexStopPendingReason,
				"The hold pod is waiting to retry its rescue.", ctrl.Result{RequeueAfter: wait})
		}
	}
	next := v.s.DeepCopy()
	if op == nil {
		next.Status.CodexRemoteStop = newCodexStopOperation(next.Status.CodexRemoteStopCapability, codexStopPodRole(v.pod), now)
	}
	next.Status.CodexRemoteStop.LastAttemptAt = now
	setCodexStopBlocked(next, codexStopPendingReason, message)
	confirmed, err := r.writeCodexStopAcknowledged(ctx, v, next)
	if err != nil || confirmed == nil {
		return r.retryCodexStopAcknowledgement(ctx, v, confirmed, err)
	}
	if !confirmed.matchesOperation(confirmed.s.Status.CodexRemoteStop, confirmed.s.Status.CodexRemoteStopCapability) ||
		podEnded(confirmed.pod) || podNeverStarted(confirmed.pod) {
		return codexStopRetry, true, nil
	}
	return r.runCodexStop(ctx, confirmed, rescuer)
}

func newCodexStopOperation(c *v1alpha1.CodexRemoteStopCapability, role v1alpha1.CodexRemoteStopPodRole, now metav1.Time) *v1alpha1.CodexRemoteStopStatus {
	return &v1alpha1.CodexRemoteStopStatus{
		Version: protocol.CodexStopRecoveryProtocol, OperationID: uuid.NewString(), SessionUID: c.SessionUID,
		PodUID: c.PodUID, PodRole: role, HomeClaimName: c.HomeClaimName, HomeClaimUID: c.HomeClaimUID,
		NodeName: c.NodeName, NodeUID: c.NodeUID, RecoveryImageDigest: c.ImageDigest,
		StartedAt: now, LastAttemptAt: now, Phase: v1alpha1.CodexRemoteStopPending,
	}
}

func codexStopHoldRetryWait(s *v1alpha1.AgentSession, pod *corev1.Pod, now time.Time, retry time.Duration) time.Duration {
	if isHoldPod(pod) && wantsPodGone(s) && rescueRanIn(s, pod) {
		if at, failed := nextRescueRetry(s, retry); failed {
			return at.Sub(now)
		}
	}
	return 0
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
	current, err := r.readCodexStopView(ctx, v.s, v.pod)
	if err != nil || current == nil {
		return nil, err
	}
	// A response decoded into the sent object may retain a field the server
	// pruned. Only the uncached read into a fresh object confirms persistence.
	if !matches(next) || !matches(current.s) {
		return current, errCodexStopUnpersisted
	}
	if !current.matchesCapability(capability) {
		return nil, nil
	}
	recordedNodeUID := ""
	previous := v.s.Status.CodexRemoteStopCapability
	sameCapability := previous != nil && previous.PodUID == capability.PodUID
	if sameCapability && (operation == nil || operation.RecoveryHoldUID == "") {
		recordedNodeUID = capability.NodeUID
	}
	if r.codexStopNodeUID(ctx, capability.NodeName, recordedNodeUID) != capability.NodeUID {
		return nil, nil
	}
	// The first capability ACK must still describe the observation that
	// qualified it. Subsequent attempts use the immutable capability even
	// across an agent-container restart on this pod and image.
	if !sameCapability &&
		codexStopObservedImage(current.pod) != codexStopObservedImage(v.pod) {
		return nil, nil
	}
	return current, nil
}

func (r *Reconciler) retryCodexStopAcknowledgement(ctx context.Context, before, current *codexStopView, err error) (ctrl.Result, bool, error) {
	switch {
	case errors.Is(err, errCodexStopUnpersisted):
		wait := r.codexStopBackoff.fail(before.backoffKey(), codexStopRecordUnpersisted, r.clock(), codexStopBackoffInitial)
		return r.reportCodexStopCondition(ctx, current.s, codexStopRecordUnpersisted,
			"The Codex stop recovery record could not be confirmed after the write. Check the AgentSession CRD copy.", ctrl.Result{RequeueAfter: wait})
	case errors.Is(err, errCodexStopRead):
		return r.reportCodexStopReadError(ctx, before.s, err)
	default:
		return codexStopReread, true, err
	}
}

func (r *Reconciler) runCodexStop(ctx context.Context, v *codexStopView, rescuer codexStopRescuer) (ctrl.Result, bool, error) {
	op := v.s.Status.CodexRemoteStop
	request := codexStopRequest(op)
	recoveryHold := op.Phase == v1alpha1.CodexRemoteStopRecoveryHold
	report, stopErr := rescuer.RescueCodexStop(ctx, v.s, v.pod, request)
	current, err := r.readCodexStopView(ctx, v.s, v.pod)
	if err != nil {
		return r.reportCodexStopReadError(ctx, v.s, err)
	}
	recordedNode := v.s.Status.CodexRemoteStopCapability.NodeUID
	if recoveryHold {
		recordedNode = ""
	}
	if current == nil || !apiequality.Semantic.DeepEqual(op, current.s.Status.CodexRemoteStop) ||
		!apiequality.Semantic.DeepEqual(v.s.Status.CodexRemoteStopCapability, current.s.Status.CodexRemoteStopCapability) ||
		!current.matchesAttemptTarget() ||
		r.codexStopNodeUID(ctx, current.pod.Spec.NodeName, recordedNode) != current.s.Status.CodexRemoteStopCapability.NodeUID {
		// A resume before commit changes the generation. Retry this same
		// operation against the new generation; never relabel this report.
		return codexStopReread, true, nil
	}
	switch {
	case errors.Is(stopErr, errCodexStopReceipt), stopErr == nil && !codexStopReportMatches(report, request):
		return r.blockCodexStop(ctx, current.s, codexStopPendingReason,
			"The Codex stop receipt does not match the recorded operation. Stop will retry.", codexStopRetry)
	case stopErr != nil:
		message := "The stop or rescue did not finish. We will try again. Resuming again will keep waiting."
		switch {
		case strings.Contains(stopErr.Error(), "codex host lifecycle is busy; stop and launch cannot overlap"):
			message = "The computer is busy. We will try again. Resuming again will keep waiting."
		case strings.Contains(stopErr.Error(), "codex writers did not quiesce within the stop budget"):
			message = "A process has not stopped. We will try again. Resuming again will keep waiting."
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
	if (recoveryHold || isHoldPod(current.pod) && wantsPodGone(current.s)) && record.Result == v1alpha1.RescueFailed {
		setCodexStopBlocked(next, codexStopPendingReason, "The hold pod's rescue failed. HOME is retained while it waits to retry.")
		result, err := r.writeStatus(ctx, next, codexStopRetry)
		return result, true, err
	}
	setCodexStopBlocked(next, codexStopPendingReason, "The stop and rescue are recorded. Waiting for the old computer to be removed.")
	done := next.Status.CodexRemoteStop
	done.Receipt = &v1alpha1.CodexRemoteStopReceipt{
		Version: protocol.CodexStopRecoveryProtocol, OperationID: request.OperationID, SessionUID: request.SessionUID, PodUID: request.PodUID,
	}
	done.Rescue = &v1alpha1.CodexRemoteStopRescue{PodUID: record.PodUID, Generation: record.Generation, Stamp: record.Stamp, Result: string(record.Result)}
	done.RemovalCommittedAt = &now
	done.Phase = v1alpha1.CodexRemoteStopRemovalCommitted
	confirmed, err := r.writeCodexStopAcknowledged(ctx, current, next)
	if err != nil || confirmed == nil {
		return r.retryCodexStopAcknowledgement(ctx, current, confirmed, err)
	}
	r.codexStopBackoff.clear(current.backoffKey())
	r.event(confirmed.s, eventType(record), "Rescue", reason, record.Message)
	return codexStopReread, true, nil
}

func (v *codexStopView) matchesAttemptTarget() bool {
	op, c := v.s.Status.CodexRemoteStop, v.s.Status.CodexRemoteStopCapability
	if !v.matchesCapability(c) {
		return false
	}
	if op != nil && op.Phase == v1alpha1.CodexRemoteStopRecoveryHold {
		// The CRD only permits removal pending for an explicitly unadmitted hold.
		// Keep the two checks together at the rescue boundary.
		return codexStopSourceExitRecorded(op) && op.RecoveryHoldTerminated == nil && op.RecoveryHoldAck == nil &&
			!op.RecoveryHoldRemovalPending && v.matchesRecoveryHold() && codexStopHoldAdmitted(op) && v.matchesRecoveryHoldCapability()
	}
	return v.matchesOperation(op, c)
}

func (r *Reconciler) reportCodexStopReadError(ctx context.Context, s *v1alpha1.AgentSession, err error) (ctrl.Result, bool, error) {
	ctrl.LoggerFrom(ctx).V(1).Info("waiting for a fresh Codex stop target read", "error", err)
	return r.reportCodexStopCondition(ctx, s, codexStopReadUnavailable,
		"The current Codex stop target could not be read. Stop decisions wait for a fresh read.", codexStopRetry)
}

func (r *Reconciler) reportCodexStopCondition(ctx context.Context, s *v1alpha1.AgentSession, reason, message string, result ctrl.Result) (ctrl.Result, bool, error) {
	next := s.DeepCopy()
	if codexStopPending(s) || reason == codexStopConflictReason {
		setCodexStopBlocked(next, reason, message)
	} else {
		meta.SetStatusCondition(&next.Status.Conditions, metav1.Condition{
			Type: ConditionRemovalBlocked, Status: metav1.ConditionTrue,
			Reason: reason, Message: message, ObservedGeneration: s.Generation,
		})
	}
	if apiequality.Semantic.DeepEqual(next.Status, s.Status) {
		return result, true, nil
	}
	// Only change the diagnostic. A failed read or unconfirmed write gives
	// no basis for replacing any part of the stored stop binding or readiness.
	err := r.Client.Status().Patch(ctx, next, client.MergeFromWithOptions(s, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
		err = nil
	}
	return result, true, err
}

func (r *Reconciler) blockCodexStop(ctx context.Context, s *v1alpha1.AgentSession, reason, message string, result ctrl.Result, observed ...*corev1.Pod) (ctrl.Result, bool, error) {
	next := s.DeepCopy()
	if len(observed) == 1 {
		observeCodexStopPod(next, observed[0])
	}
	setCodexStopBlocked(next, reason, message)
	if apiequality.Semantic.DeepEqual(next.Status, s.Status) {
		return result, true, nil
	}
	result, err := r.writeStatus(ctx, next, result)
	return result, true, err
}

func observeCodexStopPod(s *v1alpha1.AgentSession, pod *corev1.Pod) {
	s.Status.PodName, s.Status.NodeName, s.Status.Revision = "", "", ""
	if pod == nil || !controlledBySession(pod, s) {
		clearCodexStopHoldDetail(&s.Status)
		meta.RemoveStatusCondition(&s.Status.Conditions, ConditionOutdated)
		return
	}
	s.Status.PodName, s.Status.NodeName = pod.Name, pod.Spec.NodeName
	s.Status.Revision = pod.Labels[v1alpha1.LabelRevision]
	if isHoldPod(pod) {
		meta.RemoveStatusCondition(&s.Status.Conditions, ConditionOutdated)
		meta.SetStatusCondition(&s.Status.Conditions, codexStopHoldDetail(s, pod))
	} else {
		clearCodexStopHoldDetail(&s.Status)
	}
}

func setCodexStopBlocked(s *v1alpha1.AgentSession, reason, message string) {
	st := &s.Status
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: ConditionRemovalBlocked, Status: metav1.ConditionTrue,
		Reason: reason, Message: truncate(message), ObservedGeneration: s.Generation,
	})
	if ProjectCodexStopStatus(s, st) {
		return
	}
	// Qualification and contradictory bindings can also block a stop before
	// there is a recorded operation.
	st.Phase, st.PendingReason = v1alpha1.PhasePending, message
	if s.Spec.OperatingMode != v1alpha1.OperatingModeSuspended || !s.DeletionTimestamp.IsZero() {
		st.SuspendedAt = nil
	}
	meta.SetStatusCondition(&st.Conditions, metav1.Condition{
		Type: ConditionPodReady, Status: metav1.ConditionFalse,
		Reason: reason, Message: truncate(message), ObservedGeneration: s.Generation,
	})
}
