package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
	kjson "sigs.k8s.io/json"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/summonledger"
)

const (
	duetLedgerName    = "dev-env-duet-starts"
	duetLedgerKey     = "claude-duet"
	duetLedgerSchema  = "dev-env.duet-starts.v1"
	duetLedgerWindow  = 24 * time.Hour
	duetSlotTimeout   = 15 * time.Minute
	duetLedgerBytes   = 64 << 10
	duetLedgerRetries = 8
	duetCreateAttempt = v1alpha1.AnnotationDuetCreateAttempt

	duetPending = "pending"
	duetUnknown = "unknown"
	duetCreated = "created"
	duetFailed  = "failed"
)

type duetCharge struct {
	ID      string    `json:"id"`
	At      time.Time `json:"at"`
	Key     string    `json:"key,omitempty"`
	Hash    string    `json:"hash"`
	Name    string    `json:"name"`
	Attempt string    `json:"attempt"`
	State   string    `json:"state"`
}

// A worker charge survives the worker hold and any result of the create.
type duetWorkerCharge struct {
	Attempt string    `json:"attempt"`
	At      time.Time `json:"at"`
}

// A resume takes capacity but does not charge the daily budget. The exact
// resourceVersion fences its patch, including after an uncertain response.
type duetResume struct {
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
	RV   string    `json:"resourceVersion"`
	At   time.Time `json:"at,omitzero"`
}

type duetLedger struct {
	Schema                 string               `json:"schema"`
	Clock                  time.Time            `json:"clock"`
	Charges                []duetCharge         `json:"charges"`
	Resumes                []duetResume         `json:"resumes"`
	WorkerCharges          []duetWorkerCharge   `json:"workerCharges,omitempty"`
	Workers                []duetWorkerHold     `json:"workers,omitempty"`
	Publishes              []duetPublishCharge  `json:"publishes,omitempty"`
	PublishAttempts        []time.Time          `json:"publishAttempts,omitempty"` // Legacy attempts retain their Duet-wide charge.
	SessionPublishAttempts []duetPublishAttempt `json:"sessionPublishAttempts,omitempty"`
}

var duetRequestHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func decodeDuetLedger(raw string) (duetLedger, error) {
	var entry duetLedger
	malformed := errors.New("malformed Claude Duet start ledger")
	strict, err := kjson.UnmarshalStrict([]byte(raw), &entry)
	if err != nil || len(strict) != 0 || entry.Schema != duetLedgerSchema ||
		entry.Clock.IsZero() || entry.Charges == nil || entry.Resumes == nil {
		return entry, malformed
	}
	ids, pendingNames := map[string]bool{}, map[string]bool{}
	for _, ch := range entry.Charges {
		if !summonledger.DispatchIDPattern.MatchString(ch.ID) || ids[ch.ID] ||
			ch.At.IsZero() || ch.At.After(entry.Clock) || !duetRequestHash.MatchString(ch.Hash) ||
			len(validation.IsDNS1123Label(ch.Name)) != 0 ||
			!summonledger.DispatchIDPattern.MatchString(ch.Attempt) ||
			(ch.Key != "" && !duetRequestHash.MatchString(ch.Key)) {
			return entry, malformed
		}
		ids[ch.ID] = true
		switch ch.State {
		case duetPending, duetUnknown:
			if pendingNames[ch.Name] {
				return entry, malformed
			}
			pendingNames[ch.Name] = true
		case duetCreated, duetFailed:
		default:
			return entry, malformed
		}
	}
	for i, hold := range entry.Resumes {
		if len(validation.IsDNS1123Label(hold.Name)) != 0 || hold.UID == "" || hold.RV == "" || hold.At.After(entry.Clock) || pendingNames[hold.Name] {
			return entry, malformed
		}
		pendingNames[hold.Name] = true
		if hold.At.IsZero() {
			// Older ledgers did not timestamp resume holds. Use the last saved clock.
			entry.Resumes[i].At = entry.Clock
		}
	}
	workerCharges := make(map[string]time.Time, len(entry.WorkerCharges))
	for _, ch := range entry.WorkerCharges {
		if !summonledger.DispatchIDPattern.MatchString(ch.Attempt) || ids[ch.Attempt] ||
			!workerCharges[ch.Attempt].IsZero() || ch.At.IsZero() || ch.At.After(entry.Clock) {
			return entry, malformed
		}
		workerCharges[ch.Attempt] = ch.At
	}
	for _, hold := range entry.Workers {
		if at := workerCharges[hold.Attempt]; !at.IsZero() && (hold.ResumeUID != "" || !at.Equal(hold.At)) {
			return entry, malformed
		}
		if !hold.valid(entry.Clock) || ids[hold.Attempt] || pendingNames[hold.Name] {
			return entry, malformed
		}
		ids[hold.Attempt] = true
		pendingNames[hold.Name] = true
	}
	for _, ch := range entry.Publishes {
		if !duetRequestHash.MatchString(ch.Run) || ch.At.IsZero() || ch.At.After(entry.Clock) {
			return entry, malformed
		}
	}
	if len(entry.PublishAttempts)+len(entry.SessionPublishAttempts) > duetPublishAttemptLimit {
		return entry, malformed
	}
	for _, at := range entry.PublishAttempts {
		if at.IsZero() || at.After(entry.Clock) {
			return entry, malformed
		}
	}
	for _, attempt := range entry.SessionPublishAttempts {
		if !duetRequestHash.MatchString(attempt.Session) || attempt.At.IsZero() || attempt.At.After(entry.Clock) {
			return entry, malformed
		}
	}
	return entry, nil
}

func duetLedgerUnavailable(state string) *apiError {
	return newError(http.StatusServiceUnavailable, apiv1.CodeUnavailable, "Claude Duet start ledger %s/%s %s",
		callerPolicyNamespace, duetLedgerName, state)
}

func (s *Server) readDuetLedger(ctx context.Context) (*corev1.ConfigMap, duetLedger, error) {
	var cm corev1.ConfigMap
	key := client.ObjectKey{Namespace: callerPolicyNamespace, Name: duetLedgerName}
	if s.Live == nil || s.Client == nil {
		return nil, duetLedger{}, duetLedgerUnavailable("is unreadable")
	}
	if err := s.Live.Get(ctx, key, &cm); err != nil {
		switch {
		case apierrors.IsNotFound(err):
			return nil, duetLedger{}, duetLedgerUnavailable("is missing")
		default:
			return nil, duetLedger{}, duetLedgerUnavailable("is unreadable")
		}
	}
	if !cm.DeletionTimestamp.IsZero() || cm.ResourceVersion == "" || (cm.Immutable != nil && *cm.Immutable) {
		return nil, duetLedger{}, duetLedgerUnavailable("is unwritable")
	}
	raw, present := cm.Data[duetLedgerKey]
	if !present {
		return nil, duetLedger{}, duetLedgerUnavailable("is missing its claude-duet entry")
	}
	if len(raw) > duetLedgerBytes {
		return nil, duetLedger{}, duetLedgerUnavailable("is full")
	}
	entry, err := decodeDuetLedger(raw)
	if err != nil {
		return nil, duetLedger{}, duetLedgerUnavailable("is malformed")
	}
	return &cm, entry, nil
}

func (s *Server) writeDuetLedger(ctx context.Context, cm *corev1.ConfigMap, entry duetLedger) error {
	raw, err := json.Marshal(entry)
	if err != nil {
		return duetLedgerUnavailable("cannot be encoded")
	}
	if len(raw) > duetLedgerBytes {
		return duetLedgerUnavailable("is full")
	}
	cm.Data[duetLedgerKey] = string(raw)
	// Update carries the resourceVersion of the uncached read. A writer never
	// sets it itself, patches without a precondition, or recreates the object.
	err = s.Client.Update(ctx, cm, client.FieldOwner("dev-env-duet-starts"))
	switch {
	case err == nil, apierrors.IsConflict(err):
		return err
	case apierrors.IsNotFound(err):
		return duetLedgerUnavailable("is missing")
	case definiteSessionWriteRefusal(err):
		return duetLedgerUnavailable("could not be written")
	default:
		return &duetLedgerWriteUnconfirmed{duetLedgerUnavailable("could not be written")}
	}
}

type duetLedgerWriteUnconfirmed struct{ *apiError }

func (e *duetLedgerWriteUnconfirmed) Unwrap() error { return e.apiError }

// No Session write followed this ledger error. A new live read may prove
// whether the exact charge landed. If it cannot, the claim stays with Duet.
func (s *Server) duetStartLedgerRefusal(ctx context.Context, err error, ledgerUID types.UID, ledgerRV, attempt string, at time.Time, worker bool) error {
	var uncertain *duetLedgerWriteUnconfirmed
	if !errors.As(err, &uncertain) {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), duetSettleTimeout)
	defer cancel()
	if cm, entry, err := s.readDuetLedger(ctx); err == nil && cm.UID == ledgerUID {
		charged := false
		if worker {
			charged = slices.ContainsFunc(entry.WorkerCharges, func(ch duetWorkerCharge) bool { return ch.Attempt == attempt })
		} else {
			charged = slices.ContainsFunc(entry.Charges, func(ch duetCharge) bool { return ch.Attempt == attempt })
		}
		if charged {
			if worker {
				s.settleDuetWorker(ctx, attempt)
			} else {
				s.settleDuetCharge(ctx, attempt, duetFailed)
			}
			return withStartReason(duetLedgerUnavailable("write was confirmed after its acknowledgement was lost; no session was started"), apiv1.ReasonStartCharged)
		}
		// A later resourceVersion fences the old CAS. The clock check rules
		// out a charge that landed and has already rolled out of the window.
		if cm.ResourceVersion != ledgerRV && entry.Clock.Sub(at) <= duetLedgerWindow {
			return withStartReason(duetLedgerUnavailable("write did not land; no session was started"), apiv1.ReasonStartNotCharged)
		}
	}
	return withStartReason(duetLedgerUnavailable("charge is unknown; no session was started"), apiv1.ReasonStartUnknown)
}

type duetSessions struct {
	sessions map[string]*v1alpha1.AgentSession
	pods     map[types.UID]*corev1.Pod
	// Owners of executor Pods left behind by a deleted Session, with their
	// coordinator UIDs. An unstamped legacy executor has an unknown root.
	orphans map[types.UID]types.UID
}

func (s *Server) listDuetAdmissionSessions(ctx context.Context) (duetSessions, error) {
	var list v1alpha1.AgentSessionList
	if err := s.Live.List(ctx, &list, client.InNamespace(s.Policy.SessionNamespace)); err != nil {
		return duetSessions{}, fromKubeError(err, "count Claude Duet sessions")
	}
	sessions := duetSessions{
		sessions: make(map[string]*v1alpha1.AgentSession, len(list.Items)),
		pods:     make(map[types.UID]*corev1.Pod),
		orphans:  make(map[types.UID]types.UID),
	}
	for i := range list.Items {
		sessions.sessions[list.Items[i].Name] = &list.Items[i]
	}
	var pods corev1.PodList
	if err := s.Live.List(ctx, &pods, client.InNamespace(s.Policy.SessionNamespace)); err != nil {
		return duetSessions{}, fromKubeError(err, "check Claude Duet executor pods")
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		owner := metav1.GetControllerOf(pod)
		if owner == nil || owner.UID == "" || owner.Name != pod.Name ||
			owner.Kind != "AgentSession" || owner.APIVersion != v1alpha1.GroupVersion.String() || duetRescueHold(pod) {
			continue
		}
		if session := sessions.sessions[owner.Name]; session != nil && session.UID == owner.UID {
			if session.Spec.Confined {
				sessions.pods[owner.UID] = pod
			}
			continue
		}
		if root := types.UID(pod.Annotations[v1alpha1.AnnotationDuetCoordinatorUID]); root != "" {
			if !duetExecutorTerminated(pod) {
				sessions.orphans[owner.UID] = root
			}
		} else if legacyDuetExecutor(pod) && !duetExecutorTerminated(pod) {
			sessions.orphans[owner.UID] = ""
		}
	}
	return sessions, nil
}

func duetRescueHold(pod *corev1.Pod) bool {
	if pod.Labels[v1alpha1.LabelHold] != "true" || pod.Annotations[v1alpha1.AnnotationDuetCoordinatorUID] != "" ||
		len(pod.Spec.Containers) != 1 || len(pod.Spec.InitContainers) != 0 || len(pod.Spec.EphemeralContainers) != 0 {
		return false
	}
	container := pod.Spec.Containers[0]
	return container.Name == controller.ContainerName && len(container.Command) == 0 && slices.Equal(container.Args, controller.HoldArgs)
}

func legacyDuetExecutor(pod *corev1.Pod) bool {
	if pod.Labels[v1alpha1.LabelProfile] != duetProfile {
		return false
	}
	return slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool {
		return c.Name == controller.ContainerName && slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool {
			return e.Name == protocol.ConfinedEnv && e.Value == "true" && e.ValueFrom == nil
		})
	})
}

func (observed duetSessions) orphanSlots(parent types.UID) int {
	count := 0
	for owner, root := range observed.orphans {
		switch {
		case root == "":
			// Old Pods did not record their role. Keep capacity reserved
			// until Kubernetes confirms that executor stopped.
			count++
		case parent == "" && owner == root:
			count++
		case parent != "" && parent == root && owner != root:
			count++
		}
	}
	return count
}

func (observed duetSessions) unfinished(sess *v1alpha1.AgentSession) bool {
	if !sess.Spec.Confined {
		return duetUnfinished(sess)
	}
	if pod := observed.pods[sess.UID]; pod != nil {
		return !duetExecutorTerminated(pod)
	}
	// A running Session with no Pod can still get an executor. Keep its
	// reservation across the initial launch and any replacement.
	return sess.Spec.OperatingMode != v1alpha1.OperatingModeSuspended &&
		sess.DeletionTimestamp.IsZero() && sess.Status.ArchivedAt == nil && sess.Status.Phase != v1alpha1.PhaseArchived
}

func duetExecutorTerminated(pod *corev1.Pod) bool {
	// Container status alone may describe a container between restarts. A
	// terminal Pod will never restart its containers.
	if pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded {
		return false
	}
	if len(pod.Spec.Containers) == 0 {
		return false
	}
	return duetContainersTerminated(pod.Spec.Containers, pod.Status.ContainerStatuses) &&
		duetContainersTerminated(pod.Spec.InitContainers, pod.Status.InitContainerStatuses) &&
		duetEphemeralTerminated(pod)
}

func duetContainersTerminated(containers []corev1.Container, statuses []corev1.ContainerStatus) bool {
	if len(statuses) != len(containers) {
		return false
	}
	for _, container := range containers {
		if !duetContainerTerminated(container.Name, statuses) {
			return false
		}
	}
	return true
}

func duetEphemeralTerminated(pod *corev1.Pod) bool {
	if len(pod.Status.EphemeralContainerStatuses) != len(pod.Spec.EphemeralContainers) {
		return false
	}
	for _, container := range pod.Spec.EphemeralContainers {
		if !duetContainerTerminated(container.Name, pod.Status.EphemeralContainerStatuses) {
			return false
		}
	}
	return true
}

func duetContainerTerminated(name string, statuses []corev1.ContainerStatus) bool {
	return slices.ContainsFunc(statuses, func(status corev1.ContainerStatus) bool {
		return status.Name == name && status.State.Terminated != nil
	})
}

func (ch duetCharge) matches(sess *v1alpha1.AgentSession) bool {
	return sess != nil && sess.Spec.Parent == duetAccount && sess.Annotations[duetCreateAttempt] == ch.Attempt
}

func (ch duetCharge) holdsSlot() bool {
	return ch.State == duetPending || ch.State == duetUnknown
}

func (ch duetCharge) pendingKey(key string) bool {
	// Legacy keyed charges stored the key digest as their ID.
	return key != "" && ch.State == duetPending && (ch.Key == key || ch.ID == key)
}

// Read the ledger before listing sessions. Release an unseen attempt only
// after its write window has closed. A concurrent ledger change conflicts
// with the optimistic update that uses this observation.
func (e *duetLedger) observe(sessions duetSessions, now time.Time) {
	if now.After(e.Clock) {
		e.Clock = now
	}
	for i := range e.Charges {
		ch := &e.Charges[i]
		if !ch.holdsSlot() {
			continue
		}
		switch {
		case ch.matches(sessions.sessions[ch.Name]):
			ch.State = duetCreated
		case e.Clock.Sub(ch.At) >= duetSlotTimeout:
			ch.State = duetFailed
		}
	}
	e.Resumes = slices.DeleteFunc(e.Resumes, func(hold duetResume) bool {
		sess := sessions.sessions[hold.Name]
		// A different resourceVersion or UID fences the old patch. If the
		// original record is unchanged, no successful resume was observed.
		return (sess != nil && (sess.UID != hold.UID || sess.ResourceVersion != hold.RV)) ||
			e.Clock.Sub(hold.At) >= duetSlotTimeout
	})
	e.Workers = slices.DeleteFunc(e.Workers, func(hold duetWorkerHold) bool { return hold.observed(sessions, e.Clock) })
	e.WorkerCharges = slices.DeleteFunc(e.WorkerCharges, func(ch duetWorkerCharge) bool {
		return e.Clock.Sub(ch.At) > duetLedgerWindow
	})
	e.Charges = slices.DeleteFunc(e.Charges, func(ch duetCharge) bool {
		return !ch.holdsSlot() && e.Clock.Sub(ch.At) > duetLedgerWindow
	})
}

func (e duetLedger) checkCapacity(sessions duetSessions, except types.UID, limit int32) error {
	used := len(e.Resumes) + sessions.orphanSlots("")
	for _, ch := range e.Charges {
		if ch.holdsSlot() {
			used++
		}
	}
	for _, sess := range sessions.sessions {
		if sess.Spec.Parent == duetAccount && (except == "" || sess.UID != except) && sessions.unfinished(sess) {
			used++
		}
	}
	if used >= int(limit) {
		return tooManyRequests("Claude Duet has reached its %d unfinished session limit (including unconfirmed starts or resumes)", limit)
	}
	return nil
}

func duetUnfinished(sess *v1alpha1.AgentSession) bool {
	if unfinished(sess) {
		return true
	}
	if sess.Spec.OperatingMode != v1alpha1.OperatingModeRunning || !sess.DeletionTimestamp.IsZero() ||
		sess.Annotations[v1alpha1.AnnotationResumedAt] == "" {
		return false
	}
	// Between the optimistic resume patch and reconciliation, status can
	// still describe the previous generation. A stale terminal phase or
	// heartbeat must not open a second slot.
	ready := meta.FindStatusCondition(sess.Status.Conditions, controller.ConditionPodReady)
	if ready == nil || ready.ObservedGeneration != sess.Generation {
		return true
	}
	// A terminal heartbeat may belong to the old pod. A suspended phase
	// can also describe a hold pod that the pending resume will replace.
	switch sess.Status.Phase {
	case v1alpha1.PhasePending, v1alpha1.PhaseRunning, v1alpha1.PhaseDraining, v1alpha1.PhaseSuspended:
		return true
	default:
		return false
	}
}
