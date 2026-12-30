// Package controller reconciles AgentSession resources into their pods and
// volumes (DESIGN-001 3.1, 3.2, 7; D-44).
//
// The rules of DESIGN-001 5.1 shape everything here, and the envtest suite in
// this package proves them:
//
//   - The pod and the volume have one owner reference, to their AgentSession,
//     and never one to the operator's Deployment (D-03).
//   - The operator never updates a session's pod or volume, and deletes a pod
//     only through deletePod, whose guard (guard.go) allows the Draining and
//     Suspended transitions only, and a suspend of a pod that ran only after a
//     rescue in it (D-51). Drain (DESIGN-001 5.2) allows that delete only after
//     a no-side-effect read has recorded the conversation and the existing stop
//     has run. drainPod is the caller; it does not lift a volume finalizer.
//     One exception, default off: stopPrivateExecutor sets a Reaping private
//     Session's executor's activeDeadlineSeconds after a confirmed stop intent
//     (DESIGN-025 4), and no other Pod write exists in the module
//     (TestOnlyStopPrivateExecutorPatchesPods).
//   - A finalizer holds every session, and its volume, until rescue: deleting
//     an AgentSession is a reap, never a cascade (D-45). deleteVolume, the
//     other guarded delete, archives a reaped session's volume only after a
//     verified rescue of its last pod (D-10, D-51).
//   - DESIGN-054's releaser (scheduled_work_release.go) lifts the
//     scheduled-work finalizer, and no other, once the session has ended or is
//     being deleted and its occurrence's outcome is in the ScheduledWork's
//     status. It never changes a session otherwise, and the rescue and archive
//     never wait on it.
//   - Reconcile is level-based: everything comes from the AgentSession, its pod,
//     its volume and the templates, so a fresh operator resumes where the last
//     one stopped. Nothing lives only in memory.
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/eventnote"
	"github.com/thaynes43/dev-env/internal/homeguard"
	"github.com/thaynes43/dev-env/internal/projectcanary"
	"github.com/thaynes43/dev-env/internal/sessiondirectory"
	"github.com/thaynes43/dev-env/internal/summonquota"
	"github.com/thaynes43/dev-env/internal/taskbudget"
	"github.com/thaynes43/dev-env/internal/templates"
)

// Condition types the reconciler sets.
const (
	// ConditionPodReady says whether the session's pod is Ready, and if not,
	// why: the scheduler's reason, a container's waiting reason, the
	// templates, or a pod that ended.
	ConditionPodReady = "PodReady"
	// ConditionOutdated is True when the pod runs an older template revision
	// than the current one (DESIGN-001 5.2). Idle drain reads it.
	ConditionOutdated = "Outdated"
	// ConditionRemovalBlocked is True while the session asks for its pod or
	// volume to go (suspend, or delete, which is a reap) and 5.1's guard keeps
	// them: no rescue yet, or none that makes the volume safe (D-45, D-51).
	// Codex stop also uses it when a fresh read or a record write cannot be confirmed.
	ConditionRemovalBlocked = "RemovalBlocked"
	// ConditionRescueFailed is D-10's rescueFailed mark: True when the newest
	// rescue ran and could not make the work safe, which blocks archive and
	// keeps the volume for a human; False when it succeeded (D-51).
	ConditionRescueFailed = "RescueFailed"
)

// rescueRetry is how soon a rescue that could not run is tried again.
const rescueRetry = time.Minute

// HoldRescueRetry is how soon a failed rescue in a hold pod runs again (D-55).
// A failure can pass on its own (CephFS or GitHub was down) or wait for a
// human to fix the worktree in the pod; either way the next try finds out. It
// is also the first wait of the transient retry, which doubles from there
// (transientRetryDelay).
const HoldRescueRetry = 15 * time.Minute

// MaxConcurrentReconciles lets a rescue, which can take minutes, run while other
// sessions are reconciled. Reconciles of one session never overlap.
const MaxConcurrentReconciles = 4

// CacheOptions scopes the manager's cache to what the operator may read
// (DESIGN-001 6.11, D-44): the sessions' namespace, and the one templates
// ConfigMap in its own namespace.
func CacheOptions(sessionNamespace string, tmpl types.NamespacedName) cache.Options {
	return cache.Options{
		DefaultNamespaces: map[string]cache.Config{sessionNamespace: {}},
		ByObject: map[client.Object]cache.ByObject{
			&corev1.ConfigMap{}: {
				Namespaces: map[string]cache.Config{tmpl.Namespace: {}},
				Field:      fields.OneTermEqualSelector("metadata.name", tmpl.Name),
			},
		},
	}
}

// Reconciler builds and watches session pods and volumes.
type Reconciler struct {
	// CodexWorkbenchHosts is always enforced; an empty name permits none.
	CodexWorkbenchHosts codexworkbench.Policy
	// CodexRemoteStopHosts affects construction only; existing pods are untouched.
	CodexRemoteStopHosts codexworkbench.RemoteStopHosts
	codexStopBackoff     codexStopBackoffs
	// Slice C leaves this unset in production. First use requires the same
	// exact identity in the approved admission policy and the controller.
	codexStopAckActor string
	// OriginalHome is an exact default-off lifecycle restriction, never an access grant.
	OriginalHome *homeguard.Binding
	// Client reads from the manager's cache and writes to the API server.
	Client client.Client
	// Templates is the dev-env-templates ConfigMap.
	Templates types.NamespacedName
	// APIURL is the operator API's base URL, given to agentd for its heartbeat
	// (D-41). Empty until the API is served (plan 01 step 3).
	APIURL string
	// ModelGateURL is set only on confined Claude executor pods.
	ModelGateURL string
	// PrivateHistoryRetention opts new/observed private lifecycles into a durable
	// fail-closed preservation boundary. Existing Pods are never restarted.
	PrivateHistoryRetention bool
	// PrivateTerminalRecord writes the durable terminal record of a private
	// executor and the missed marker (DESIGN-025 3, --enable-private-terminal-record).
	// Off, no new marks are written; existing ones stay and still count.
	PrivateTerminalRecord bool
	// PrivateExecutorTerminal counts the marks (MetricPrivateExecutorTerminal);
	// nil counts nothing.
	PrivateExecutorTerminal *prometheus.CounterVec
	// PrivateExecutorStop sends the stop request for a Reaping private
	// Session's recorded executor (DESIGN-025 4, --enable-private-executor-stop).
	// It acts only while PrivateTerminalRecord is on too. Off, no intent is
	// written and no Pod is patched.
	PrivateExecutorStop bool
	// TerminalTaskPodReclaim removes only terminal headless compute, default
	// off; DESIGN-025 24 keeps HOME/history retention separate.
	TerminalTaskPodReclaim   bool
	TerminalTaskReclaimGrace time.Duration
	// LegacyTerminalTaskReclaim permits the pre-2.71 usage receipt as exit
	// proof, default off and effective only with TerminalTaskPodReclaim.
	LegacyTerminalTaskReclaim bool
	// PrivateExecutorStops counts the stop requests
	// (MetricPrivateExecutorStopRequests); nil counts nothing.
	PrivateExecutorStops *prometheus.CounterVec
	// HomeHistoryArchive runs a private Session's HOME expiry up to Archived
	// (DESIGN-025 5, --enable-home-history-archive). It acts only while
	// PrivateTerminalRecord is on too. Off, no record is made and no hold pod
	// or export starts; a record stays in its phase, and the expiry's hold pod
	// is removed because nothing needs it (section 14).
	HomeHistoryArchive bool
	// HomeExpiryDelete lets the HOME expiry go past Archived (DESIGN-025 6.5,
	// 6.6, --enable-home-expiry-delete): the archive verified again, the HOME
	// deleted through expiryVolumeRemovalAllowed and a Reaping Session
	// released. It acts only while HomeHistoryArchive is on too; the operator
	// refuses to start with it unless the archive and the archived-history
	// reads are on. Off, a record stops at Archived with its HOME intact; one
	// already Deleting waits, its HOME kept, until the flag is on again.
	HomeExpiryDelete bool
	// HomeExpiryGrace is the grace; below DefaultHomeExpiryGrace counts as it.
	HomeExpiryGrace time.Duration
	// TaskSessionCleanup runs the task-session clean-up of ADR-020 and
	// DESIGN-061 on the expiry pipeline, for spec.mode task only: a purged
	// task's HOME is deleted once its agent's stop is proven, a finished one's
	// TaskCleanupGrace later, after a strict Git rescue in a hold pod and only
	// a bundle of unpushed work is kept; then the Session goes. It acts only
	// while PrivateTerminalRecord and PrivateExecutorStop are on too. Default
	// off: no record is made.
	TaskSessionCleanup bool
	// TaskCleanupGrace is the wait after a task's end that is not a reap
	// (168h by default; 1h to 168h).
	TaskCleanupGrace time.Duration
	// TaskCleanupMaxActive is how many clean-ups run at once (at most 3); 0
	// pauses the clean-up.
	TaskCleanupMaxActive int
	// TaskCleanupMinSharedFree pauses new clean-ups while the shared volume
	// has less free, in bytes.
	TaskCleanupMinSharedFree int64
	// TaskCleanupSessions, when not empty, are the only Session names allowed
	// to leave Waiting (a proof's allowlist).
	TaskCleanupSessions []string
	// RescueVerifier re-hashes a rescue's bundles in the shelf for the
	// clean-up (shelf.RescueVerifier); nil verifies nothing, so no Verified
	// bundle is kept and the clean-up pauses as shelf_unavailable.
	RescueVerifier RescueVerifier
	// TaskCleanupCounters count the clean-up's deletes and refusals; nil
	// counts nothing.
	TaskCleanupCounters *TaskCleanupCounters
	// taskCleanup is the leader's memory of the clean-up (task_cleanup.go).
	taskCleanup taskCleanupState
	// HistoryRelay runs the export in the hold pod and the archive commands
	// in the shelf; nil refuses the export with shelf_unavailable.
	HistoryRelay HistoryRelay
	// HomeExpiryCounters count refusals and archived bytes; nil counts
	// nothing.
	HomeExpiryCounters *HomeExpiryCounters
	// Now is the clock of the terminal record and its lease check; nil is
	// time.Now.
	Now                      func() time.Time
	confinedRescueWait       time.Duration
	RetainedCommonRules      bool
	SessionDirectory         *sessiondirectory.KubeStore
	PrivatePilot             *projectcanary.PilotPolicy
	PrivateProjectCanaries   *projectcanary.Policy
	PrivateProjectCloneOwner string
	ManagedCodexTasks        bool
	ManagedChildDecisions    bool
	// ManagedChildDecisionParents are exact validated coordinator namespace/SA refs.
	ManagedChildDecisionParents []string
	// APIReader reads from the API server, past the cache. The decisions that
	// must not trust a cache that may lag use it: that a rescued pod is still
	// the one the rescue ran in, that no pod exists before archive deletes a
	// volume, and that nothing is left before a deleted session is released.
	APIReader client.Reader
	// Rescuer runs agentd's rescue in a pod (D-51). Nil means no rescue can
	// run, so a pod that ran is never removed.
	Rescuer Rescuer
	// Restarter reads the launch record and, only after that proof is stored,
	// stops the agent for an idle drain (DESIGN-001 5.2). Nil uses Rescuer
	// when that value implements Restarter, which ExecRescuer does. With
	// neither, an outdated idle pod stays and the idle timer may still park it.
	Restarter Restarter
	// WorkspaceStopper requests exit only for shared executors. StopVerifier
	// supplies uncached typed Pod/Node/Lease reads; nil uses APIReader.
	WorkspaceStopper WorkspaceStopper
	StopVerifier     WorkspaceStopVerifier
	// TaskBudgets is opt-in retained authority. Bound sessions refuse delayed
	// launch when unavailable; unbound legacy sessions keep their lifecycle.
	TaskBudgets           *taskbudget.Service
	TaskBudgetWorkerImage string
	// PilotAgent runs the pods of the sessions with one parent and
	// idempotency key on another agent image (pilotImageFor). Keeping that to
	// one session is an operating rule, not a limit. Nil is off.
	PilotAgent *PilotAgent
	// TaskPilotAgent is an independently selected, default-off Codex task image.
	TaskPilotAgent *PilotAgent
	// RemotePilotAgent is an independent default-off ordinary Codex remote image.
	// Startup refuses tuple collisions; legacy precedence is defense in depth.
	RemotePilotAgent *PilotAgent
	// CodexRCAgent selects one existing remote Session UID for image adoption.
	// It never restarts a pod or changes the templates or other pilot mappings.
	CodexRCAgent *CodexRCAgent
	// CoordinatorInstructionAgentImage qualifies new explicitly enrolled ordinary
	// private task receivers. Empty refuses their construction; existing Pods stay.
	CoordinatorInstructionAgentImage string
	// Recorder emits the rescue's and the archive's events on the session; nil
	// emits none.
	Recorder events.EventRecorder
	// HoldRetry is how soon a failed rescue in a hold pod runs again, and the
	// transient retry's first wait; zero means HoldRescueRetry (D-55).
	HoldRetry time.Duration
	// ScheduledWorkReleaseHolds counts the scheduled-work release attempts held
	// back (MetricScheduledWorkReleaseHolds, DESIGN-054 S3a); nil counts
	// nothing. The releaser itself always runs: it has no flag.
	ScheduledWorkReleaseHolds *prometheus.CounterVec
	// ScheduledWorkLateSessions counts the releases of a session whose
	// occurrence was already final without naming it
	// (MetricScheduledWorkLateSessions); nil counts nothing.
	ScheduledWorkLateSessions prometheus.Counter
	// ScheduledWorkGateReadFailures counts the launch gate's failed reads
	// (MetricScheduledWorkGateReadFailures); nil counts nothing.
	ScheduledWorkGateReadFailures prometheus.Counter
	// SessionNamespace is where the sessions live. The scheduled-work sweep
	// lists the labelled sessions there from the API server; empty, or with no
	// APIReader, the sweep does not run and the releaser still acts on every
	// event.
	SessionNamespace string
	// ScheduledWorkSweepEvery is the sweep's interval; zero means
	// ScheduledWorkSweepEvery.
	ScheduledWorkSweepEvery time.Duration
	// ScheduledWorkNamespace holds the ScheduledWork objects; empty means the
	// templates' namespace (dev-env-system), where the Reminders live.
	ScheduledWorkNamespace string
	// SummonedLanes lets the leader admit summoned sessions
	// (--enable-summoned-lanes, DESIGN-064 5.9 and 6.7, OP777). Off, nothing
	// is admitted; the gate before ensure applies whatever it says, so a
	// summoned session never gets a volume or a pod without admission.
	SummonedLanes bool
	// SummonCreateKinds is the existing create switch, shared with the API.
	// A Pending filing records remote-off unless remote is enabled (OP801).
	SummonCreateKinds []v1alpha1.SummonKind
	// SummonFilingClock is the monotonic create-deadline clock; nil uses the
	// process clock. Now remains the injectable wall clock for ledger/status.
	SummonFilingClock SummonFilingClock
	// SummonAdmissionEvery is the admission's interval; zero means
	// SummonAdmissionEvery.
	SummonAdmissionEvery time.Duration
	// SummonQuota is story 743's quota gate for admission
	// (summonquota.Gate.DecideSession); nil admits. The admission pass calls
	// it last in the hold switch, only for a Queued session with spec.caller,
	// with the pass's context, marked by summonquota.WithPass, and keeps its
	// decision: a hold's condition names what the gate read (story 790).
	SummonQuota func(context.Context, *v1alpha1.AgentSession) summonquota.Decision
	// summonNudge asks the leader's admission for a pass now; nil when the
	// admission does not run.
	summonNudge chan struct{}
	// The two missing-heartbeat watchdog rows wait ten minutes after this
	// process's first leader admission pass (OP779 fix round 1, O1).
	summonWatchdogStart     sync.Once
	summonWatchdogStartedAt time.Time
	// releaseJudged, when set, sees every pass of the scheduled-work releaser:
	// the cached session it judged, whether it released, and when it asked to
	// look again. Tests set it to prove the releaser ran; the operator leaves
	// it nil.
	releaseJudged func(cached *v1alpha1.AgentSession, released bool, res ctrl.Result)

	// expiryCounted rate-limits the refusals no record holds (countExpiryOnce).
	expiryMu      sync.Mutex
	expiryCounted map[string]time.Time

	// terminalRefusals backs off the refused terminal checks of a private
	// executor, by Session name, each entry bound to its Session UID
	// (observeExecutorTerminal, DESIGN-025 25).
	terminalMu       sync.Mutex
	terminalRefusals map[types.NamespacedName]*terminalRefusal

	// rolloutHoldLogged is the last rollout hold state noteRolloutHold logged.
	rolloutHoldMu     sync.Mutex
	rolloutHoldLogged string
}

func (r *Reconciler) holdRetry() time.Duration {
	if r.HoldRetry > 0 {
		return r.HoldRetry
	}
	return HoldRescueRetry
}

// SetupWithManager registers the reconciler. It watches sessions, the pods and
// volumes they control, and the templates ConfigMap, whose changes reach every
// session that still needs a pod.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager, opts ...func(*ctrl.Builder)) error {
	b := ctrl.NewControllerManagedBy(mgr).
		Named("agentsession").
		For(&v1alpha1.AgentSession{}).
		Watches(&v1alpha1.AgentSession{}, handler.EnqueueRequestsFromMapFunc(enqueueConfinedCoordinator)).
		Owns(&corev1.Pod{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.sessionsForTemplates)).
		WithOptions(controller.Options{MaxConcurrentReconciles: MaxConcurrentReconciles})
	if r.SessionNamespace != "" && r.APIReader != nil {
		// The scheduled-work sweep (DESIGN-054) queues the labelled sessions it
		// lists from the API server. It watches no ScheduledWork: the kind may
		// not be installed, and the manager must start without it.
		events := make(chan event.GenericEvent)
		every := r.ScheduledWorkSweepEvery
		if every <= 0 {
			every = ScheduledWorkSweepEvery
		}
		if err := mgr.Add(&scheduledWorkSweep{reader: r.APIReader, namespace: r.SessionNamespace, every: every, events: events,
			log: mgr.GetLogger().WithName("scheduled-work-sweep")}); err != nil {
			return err
		}
		b = b.WatchesRawSource(source.Channel(events, &handler.EnqueueRequestForObject{}))
	}
	if r.SummonedLanes && r.SessionNamespace != "" && r.APIReader != nil {
		// The leader's admission of summoned sessions (OP777). Its writes to a
		// session's status reach the reconciler through the session watch.
		r.summonNudge = make(chan struct{}, 1)
		every := r.SummonAdmissionEvery
		if every <= 0 {
			every = SummonAdmissionEvery
		}
		if err := mgr.Add(&summonAdmission{r: r, every: every, nudge: r.summonNudge,
			log: mgr.GetLogger().WithName("summoned-admission")}); err != nil {
			return err
		}
	}
	for _, o := range opts {
		o(b)
	}
	return b.Complete(r)
}

func (r *Reconciler) sessionsForTemplates(ctx context.Context, o client.Object) []reconcile.Request {
	if o.GetNamespace() != r.Templates.Namespace || o.GetName() != r.Templates.Name {
		return nil
	}
	var list v1alpha1.AgentSessionList
	if err := r.Client.List(ctx, &list); err != nil {
		log.FromContext(ctx).Error(err, "list sessions after a templates change")
		return nil
	}
	reqs := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
	}
	return reqs
}

// Reconcile creates what a session lacks and records what it sees. It never
// updates a volume, updates a pod only by the stop request of a Reaping private
// Session (DESIGN-025 4), and deletes one only through the guard: a pod in the
// Suspended transition after its rescue, a volume at archive (D-51).
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (out ctrl.Result, outcomeErr error) {
	var s v1alpha1.AgentSession
	if err := r.Client.Get(ctx, req.NamespacedName, &s); err != nil {
		if apierrors.IsNotFound(err) {
			// Released or deleted: a refusal still remembered for it has
			// nothing left to back off (DESIGN-025 25.3).
			r.forgetTerminalRefusal(req.NamespacedName)
		}
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	var confinedUntil time.Time
	var workerStop *metav1.Condition
	if s.Spec.Confined {
		if !wantsPodGone(&s) {
			deadline, stopReason, err := r.confinedDeadline(ctx, &s)
			if err != nil {
				return ctrl.Result{}, err
			}
			if stopReason != "" {
				err := r.suspendConfined(ctx, &s, stopReason)
				if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
					err = nil
				}
				return ctrl.Result{RequeueAfter: time.Second}, err
			}
			confinedUntil = deadline
			checkIn := deadline.Add(confinedDeadlineGrace).Sub(r.now())
			if !s.IsConfinedCoordinator() {
				checkIn = min(checkIn, confinedParentRecheck)
			}
			defer func() {
				if outcomeErr == nil {
					out = sooner(out, ctrl.Result{RequeueAfter: max(time.Second, checkIn)})
				}
			}()
		}
		workerStop = r.confinedWorkerStopStatus(ctx, &s)
		if workerStop != nil && workerStop.Status == metav1.ConditionFalse {
			defer func() {
				if outcomeErr == nil {
					out = sooner(out, ctrl.Result{RequeueAfter: confinedStopRetry})
				}
			}()
		}
	}
	if s.HomeResizePending() {
		return r.reconcileHomeResize(ctx, &s)
	}
	// DESIGN-064 6.6: retain a summoned outcome before any lifecycle cleanup.
	// Row 1 also uses taskResult's pure projection of stored task evidence;
	// only the ordinary observer below writes status.taskResult (OP740 Q-4).
	if changed, err := r.reconcileSummonOutcome(ctx, &s); err != nil {
		return ctrl.Result{}, err
	} else if changed {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	// A recorded summoned reap is carried out only after a terminal outcome
	// is stored, before any other lifecycle step (OP779 fix round 1, M1/M2).
	handled, reapErr := r.reconcileSummonReap(ctx, &s)
	if handled && reapErr == nil {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if summonReapFilingHold(&s, r.now()) != "" {
		// A held reap still runs the stop/release work below. Revisit its
		// timed hold even when no later Session event arrives (OP802).
		defer func() {
			if outcomeErr == nil {
				out = sooner(out, ctrl.Result{RequeueAfter: time.Minute})
			}
		}()
	}
	// DESIGN-064 5.9: a closed summoned session's reservation is released once
	// no launch can follow (OP777); until then the operator suspends it so
	// its pod goes (OP779). A failed reap must not skip this step; return
	// its error afterwards, retaining any release error too (OP779 N2).
	changed, releaseRecheck, releaseErr := r.reconcileSummonClosed(ctx, &s)
	if err := errors.Join(reapErr, releaseErr); err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		return ctrl.Result{RequeueAfter: time.Second}, nil
	}
	if releaseRecheck > 0 {
		// A present fenced pod's release waits only for its two time bounds,
		// which no event marks (story 780 fix round 1, coordinator answer
		// op780-fix1-q-1): run again by then, whatever else this asks for.
		defer func() {
			if outcomeErr == nil {
				out = sooner(out, ctrl.Result{RequeueAfter: releaseRecheck})
			}
		}()
	}
	// DESIGN-054's releaser precedes the other lifecycle work: it lifts only the
	// scheduled-work finalizer, and a held release never stops the rescue and
	// archive below. A session without that finalizer never reaches it.
	if controllerutil.ContainsFinalizer(&s, v1alpha1.ScheduledWorkFinalizer) {
		released, res := r.releaseScheduledWork(ctx, &s)
		if released {
			// The patch's event reconciles the newer session.
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if !s.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(&s, Finalizer) {
			// Rescue and archive are done (or never had anything to keep):
			// only the releaser still holds the session, so nothing else runs.
			return res, nil
		}
		defer func() {
			if outcomeErr == nil {
				out = sooner(out, res)
			}
		}()
	}
	if budgetBound(&s) {
		defer func() {
			if outcomeErr == nil && (out.RequeueAfter == 0 || out.RequeueAfter > taskBudgetPoll) {
				out.RequeueAfter = taskBudgetPoll
			}
		}()
	}

	if r.privateHistoryEnabled(&s) {
		if err := r.initializePrivateHistory(ctx, &s); err != nil {
			return ctrl.Result{RequeueAfter: time.Second}, err
		}
	}

	// The finalizer goes on before the session has anything to lose, so no
	// pod or volume of it ever exists without it (D-45).
	if s.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(&s, Finalizer) {
		if s.Spec.Workspace != nil {
			if err := r.initializeSharedAdmission(ctx, &s); err != nil {
				return ctrl.Result{}, err
			}
		}
		orig := s.DeepCopy()
		controllerutil.AddFinalizer(&s, Finalizer)
		if err := r.Client.Patch(ctx, &s, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{}, fmt.Errorf("add the finalizer: %w", err)
		}
	}

	pod, err := getOwned(ctx, r.Client, &s, s.Name, &corev1.Pod{})
	if err != nil {
		return ctrl.Result{}, err
	}
	// DESIGN-064 5.9 (OP780): the remote latch records its pod's UID once the
	// pod appears, before anything else here reads the latch.
	if changed, err := r.observeSummonExecutor(ctx, &s); err != nil || changed {
		return ctrl.Result{RequeueAfter: time.Second}, err
	}
	if budgetBound(&s) && s.Spec.Workspace == nil {
		if stop, err := r.reconcilePrivateTaskBudget(ctx, &s, &pod); stop || err != nil {
			return ctrl.Result{RequeueAfter: taskBudgetPoll}, err
		}
	} else if budgetBound(&s) {
		fresh := pod
		var readErr error
		if r.APIReader == nil {
			_, stopErr := r.suspendTaskBudget(ctx, &s, "uncached budget reader unavailable; all resources retained")
			return ctrl.Result{RequeueAfter: taskBudgetPoll}, stopErr
		}
		if r.APIReader != nil {
			fresh, readErr = getOwned(ctx, r.APIReader, &s, s.Name, &corev1.Pod{})
		}
		if readErr != nil {
			_, stopErr := r.suspendTaskBudget(ctx, &s, "uncached executor observation unavailable; all resources retained")
			return ctrl.Result{RequeueAfter: taskBudgetPoll}, stopErr
		}
		pod = fresh
		if changed, budgetErr := r.enforceTaskBudget(ctx, &s, pod.obj); changed || budgetErr != nil {
			if errors.Is(budgetErr, taskbudget.ErrConflict) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{RequeueAfter: time.Second}, budgetErr
		}
		if err := r.recordTaskBudgetFailure(ctx, &s, pod.obj); err != nil {
			if errors.Is(err, taskbudget.ErrConflict) && !errors.Is(err, taskbudget.ErrHistoryConflict) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			changed, stopErr := r.suspendTaskBudget(ctx, &s, "managed failure proof remains unavailable; retained executor cannot be replaced")
			if changed || stopErr != nil {
				return ctrl.Result{RequeueAfter: time.Second}, stopErr
			}
			// Uncertainty still requests stop; independent proof/rescue guards cleanup.
		}
		if managedBudgetExecutorExited(pod.obj) {
			changed, stopErr := r.suspendTaskBudget(ctx, &s, "managed executor exited; waiting for whole executor proof and workspace rescue")
			if changed || stopErr != nil {
				return ctrl.Result{RequeueAfter: time.Second}, stopErr
			}
		}
		if changed, budgetErr := r.enforceTaskBudget(ctx, &s, pod.obj); changed || budgetErr != nil {
			if errors.Is(budgetErr, taskbudget.ErrConflict) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			return ctrl.Result{RequeueAfter: time.Second}, budgetErr
		}
		// A child whose launch was never reserved cannot be running. Close it
		// once it is stopping with no Pod, so it stops being charged.
		if pod.missing && wantsPodGone(&s) {
			if err := r.recordTaskBudgetNeverLaunched(ctx, &s); err != nil {
				if errors.Is(err, taskbudget.ErrConflict) && !errors.Is(err, taskbudget.ErrHistoryConflict) {
					return ctrl.Result{RequeueAfter: time.Second}, nil
				}
				log.FromContext(ctx).Info("never-launched budget worker stays charged", "reason", err.Error())
			}
		}
	}
	claim, err := getOwned(ctx, r.Client, &s, HomeClaimName(s.Name), &corev1.PersistentVolumeClaim{})
	if err != nil {
		return ctrl.Result{}, err
	}

	if result, handled, err := r.reconcileCodexStop(ctx, &s, pod.obj); handled {
		return result, err
	}
	t, tErr := r.loadTemplates(ctx)
	obs := observation{pod: pod, claim: claim, templates: t, templatesErr: tErr, now: time.Now(), homeExpiryOn: r.homeExpiryOn(),
		confinedUntil: confinedUntil, confinedWorkerStop: workerStop,
		taskCleanupOn: r.taskCleanupOn(), taskCleanupGrace: r.taskCleanupGrace()}
	obs.codexHost = r.resolveCodexHost(&s, t)
	// During a templates outage an owned pod proves its current account.
	// Ordinary-account pods keep their normal status and reconcile path;
	// construction still requires readable templates and the build admission.
	obs.codexHostErr = obs.codexHost.check(&s)
	// An owned ordinary-account pod proves the running account even when its
	// creation profile disappeared. This permits observation, never construction.
	var hostRefusal *codexworkbench.Refusal
	if !pod.missing && pod.foreign == "" && codexworkbench.OrdinaryAccount(pod.obj.Spec.ServiceAccountName) &&
		errors.As(obs.codexHostErr, &hostRefusal) && hostRefusal.Reason == codexworkbench.TemplatesUnavailable {
		obs.codexHostErr = nil
	}
	if obs.codexHostErr != nil && !wantsPodGone(&s) {
		// Admission drift never triggers drain, idle suspension or replacement of
		// an existing agent pod. Its custodian owns the explicit stop.
		next := s.Status.DeepCopy()
		observe(&s, obs, next)
		if !apiequality.Semantic.DeepEqual(&s.Status, next) {
			s.Status = *next
			return r.writeStatus(ctx, &s, ctrl.Result{})
		}
		return ctrl.Result{}, nil
	}
	if s.Spec.Workspace != nil {
		result, err := r.reconcileSharedWorkspace(ctx, &s, &obs)
		if err != nil {
			return result, err
		}
		next := s.Status.DeepCopy()
		observe(&s, obs, next)
		// A disappeared shared executor is uncertain. Preserve the durable
		// memory that it existed so a later reconcile cannot treat it as a
		// fresh session merely because observation cleared PodName.
		if obs.pod.missing && !sharedRescued(&s) && s.Status.PodName != "" {
			next.PodName = s.Status.PodName
		}
		if !apiequality.Semantic.DeepEqual(&s.Status, next) {
			s.Status = *next
			return r.writeStatus(ctx, &s, result)
		}
		return result, nil
	}

	if privateHistoryProtected(&s) {
		before := s.Status.PrivateHistory.DeepCopy()
		r.observePrivateHistory(ctx, &s, &obs)
		if !apiequality.Semantic.DeepEqual(before, s.Status.PrivateHistory) {
			fresh, err := r.privateHistorySession(ctx, &s)
			if err != nil {
				return ctrl.Result{RequeueAfter: time.Second}, err
			}
			if fresh.ResourceVersion != s.ResourceVersion || !apiequality.Semantic.DeepEqual(before, fresh.Status.PrivateHistory) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}
			fresh.Status.PrivateHistory = s.Status.PrivateHistory.DeepCopy()
			// The terminal record or missed marker is written here, before
			// anything else in this reconcile, by the confirmed write. It is
			// counted once the API server acknowledges the update with it: the
			// schema keeps a stored mark for good, and a later reconcile that
			// finds it stored writes and counts nothing, so a re-read that
			// another write overtook must not lose the count.
			acknowledged, err := r.writePrivateHistoryAcknowledged(ctx, &s, fresh)
			if acknowledged && obs.privateTerminal != "" {
				r.countTerminal(obs.privateTerminal)
				log.FromContext(ctx).Info("stored a private executor mark", "mark", obs.privateTerminal, "confirmed", err == nil)
			}
			if err != nil {
				return ctrl.Result{RequeueAfter: time.Second}, err
			}
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		if wait := obs.privateTerminalRetry; wait > 0 {
			defer func() {
				if outcomeErr == nil && (out.RequeueAfter == 0 || out.RequeueAfter > wait) {
					out.RequeueAfter = wait
				}
			}()
		}
	}

	statusBeforeReclaim := s.Status.DeepCopy()
	reclaimResult, reclaimStop, reclaimErr := r.reconcileTerminalTaskReclaim(ctx, &s)
	if reclaimErr != nil || reclaimStop {
		return reclaimResult, reclaimErr
	}

	reclaimStatusChanged := !apiequality.Semantic.DeepEqual(statusBeforeReclaim, &s.Status)

	// DESIGN-025 5: the HOME expiry, up to Archived, after the observation
	// above confirmed the terminal record it rests on.
	expiryResult := reclaimResult
	if privateHistoryProtected(&s) {
		obs.expiryExecutorEnded = r.homeExpiryOn() && recordedExecutorEnded(&s, obs)
		res, stop, err := r.reconcileHomeExpiry(ctx, &s, &obs)
		if err != nil || stop {
			return res, err
		}
		expiryResult = sooner(expiryResult, res)
	}

	if s.Spec.SessionDirectory != nil {
		if err := r.observeSessionDirectory(ctx, &s); err != nil {
			return ctrl.Result{RequeueAfter: time.Second}, err
		}
	}
	// A hold pod (D-55) is never the pod a session wants: when the session
	// wants its pod again, the guard lets the hold pod go first.
	hold := !obs.pod.missing && obs.pod.foreign == "" && isHoldPod(obs.pod.obj)
	if obs.pod.missing && obs.claim.missing && s.HasResizeHomeRecord() && s.Status.ArchivedAt == nil && s.DeletionTimestamp.IsZero() {
		_, err := ReadResizeHomeForStart(ctx, r.APIReader, &s)
		switch {
		case errors.Is(err, ErrResizeHomeMissing):
			obs.buildErr = err
		case err != nil && !errors.Is(err, ErrResizeHomeUnavailable):
			return ctrl.Result{}, err
		}
	}

	var result ctrl.Result
	switch {
	case !wantsPodGone(&s) && !hold && r.taskCleanupOwns(&s):
		// The task clean-up owns this Session's HOME (DESIGN-061): a private
		// task never runs again (ADR-008), so nothing is started, and its
		// rescue in the clean-up's hold pod is not superseded by a Failed
		// task's operatingMode Running or a resume.
	case !wantsPodGone(&s) && !hold && s.Status.ArchivedAt != nil:
		// An archived session's volume is gone, so a new pod would start its
		// task again on a new volume: it is never resumed (D-62). It stays
		// Archived until it is reaped or restored from its bundle.
	case !wantsPodGone(&s) && errors.Is(obs.buildErr, ErrResizeHomeMissing):
		// Keep the rescue proof while the loss of HOME holds a recorded start.
	case !wantsPodGone(&s) && !hold:
		// A session that wants its pod can change its volume again: through
		// a new pod, or through the rescued pod itself when a resume came
		// before its delete. So the last rescue stops counting, and the
		// record says so before anything else happens here, a new pod
		// included (D-10: an old bundle never counts).
		if rec := s.Status.Rescue; rec != nil && rec.Result != "" && !rec.Superseded {
			rec.Superseded = true
			setRescueCondition(&s, &s.Status, "")
			return r.writeStatus(ctx, &s, ctrl.Result{RequeueAfter: time.Second})
		}
		if tErr != nil {
			break
		}
		if err := r.ensure(ctx, &s, t, &obs); err != nil {
			return ctrl.Result{}, err
		}
		// An idle outdated session drains (DESIGN-001 5.2) instead of parking
		// on the suspend timer. The timer still runs when drain does not apply.
		holdIdle, res, stop, err := r.drainIdle(ctx, &s, t, &obs)
		if err != nil || stop {
			return res, err
		}
		if !holdIdle {
			res, stop, err = r.idleTimer(ctx, &s, t, &obs)
			if err != nil || stop {
				return res, err
			}
		}
		result = sooner(result, res)
	case !obs.pod.missing && obs.pod.foreign == "":
		// Suspend or delete asks for the pod to go, or a hold pod is no longer
		// needed: rescue first, then 5.1's guard decides.
		res, stop, err := r.removePod(ctx, &s, &obs)
		if err != nil || stop {
			return res, err
		}
		result = res
	case !s.DeletionTimestamp.IsZero():
		// A deleted session with no pod: archive its volume after a
		// verified rescue, then let it go.
		res, done, err := r.archive(ctx, &s, &obs, true)
		if err != nil || done {
			return res, err
		}
		result = res
	case !obs.claim.missing || s.HasResizeHomeRecord():
		// A suspended session with no pod: its archive timer (D-09, D-62).
		// Once the archive is recorded it is due whatever the clock says, so
		// a delete that an operator restart interrupted is finished.
		due, wait := r.archiveDue(&s, t, obs)
		if !due && s.Status.ArchivedAt == nil {
			if wait > 0 {
				result = ctrl.Result{RequeueAfter: wait}
			}
			// A rescue that failed for a transient reason only runs again
			// before the timer, in a hold pod (D-55, DESIGN-001 4.4).
			res, err := r.retryTransientRescue(ctx, &s, &obs)
			if err != nil {
				return ctrl.Result{}, err
			}
			result = sooner(result, res)
			break
		}
		res, done, err := r.archive(ctx, &s, &obs, true)
		if err != nil || done {
			return res, err
		}
		result = res
	}

	result = sooner(result, expiryResult)
	next := s.Status.DeepCopy()
	observe(&s, obs, next)
	if reclaimStatusChanged || !apiequality.Semantic.DeepEqual(&s.Status, next) {
		s.Status = *next
		return r.writeStatus(ctx, &s, result)
	}
	return result, nil
}

// sooner is the result that reconciles first: a requeue after the shorter
// positive wait.
func sooner(a, b ctrl.Result) ctrl.Result {
	switch {
	case b.RequeueAfter <= 0:
		return a
	case a.RequeueAfter <= 0 || b.RequeueAfter < a.RequeueAfter:
		return b
	}
	return a
}

// writeStatus writes the session's status. A conflict or a missing session
// means a newer version is on its way through the cache; its event reconciles
// again.
func (r *Reconciler) writeStatus(ctx context.Context, s *v1alpha1.AgentSession, result ctrl.Result) (ctrl.Result, error) {
	if err := r.Client.Status().Update(ctx, s); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		return ctrl.Result{}, err
	}
	return result, nil
}

// removePod rescues the session's pod if an agent may run in it, records the
// verdict before anything else happens, then deletes the pod if 5.1's guard
// allows it (D-51). stop means the reconcile ends here with res.
func (r *Reconciler) removePod(ctx context.Context, s *v1alpha1.AgentSession, obs *observation) (res ctrl.Result, stop bool, err error) {
	if privateHistoryProtected(s) {
		// Legacy rescue may exec and change provider HOME. Retain the original
		// executor before either rescue or deletion, including uncertain history.
		obs.removalBlocked = errPrivateHistoryRetained
		// Terminal task compute reclaim owns non-Reaping stops and its retry
		// cadence. Do not repeat that path after a refusal or grace wait.
		// The one other: a closed summoned task that is suspended has its
		// recorded executor asked to end, as a reaped one's (OP779).
		if s.DeletionTimestamp.IsZero() {
			if summonStopDue(s) {
				return r.requestPrivateExecutorStop(ctx, s, obs)
			}
			return ctrl.Result{}, false, nil
		}
		// A Reaping private Session's recorded executor is asked to end
		// instead (DESIGN-025 4); its Pod object stays.
		return r.requestPrivateExecutorStop(ctx, s, obs)
	}
	pod := obs.pod.obj
	if !pod.DeletionTimestamp.IsZero() {
		// Going already; its last event reconciles again.
		return ctrl.Result{}, false, nil
	}
	confinedStop := s.Spec.Confined && wantsPodGone(s)
	if confinedStop && !rescueRanIn(s, pod) {
		// Use the live phase and resourceVersion before declaring that the
		// hold failed to start. A scheduler update may have overtaken the cache.
		pod, err = r.confinedRescueTarget(ctx, s, pod)
		if err != nil || pod == nil {
			return ctrl.Result{RequeueAfter: time.Second}, true, client.IgnoreNotFound(err)
		}
		if isHoldPod(pod) && pod.Status.Phase != corev1.PodRunning {
			if !podEnded(pod) && (pod.CreationTimestamp.IsZero() || r.now().Before(pod.CreationTimestamp.Add(confinedHoldDeadline))) {
				obs.removalBlocked = errHoldStarting
				r.holdWait(s, pod, obs)
				return ctrl.Result{RequeueAfter: confinedStopRetry}, false, nil
			}
			rec := r.endedConfinedHoldRescue(s, pod)
			if written, err := r.recordRescue(ctx, s, rec, confinedHoldEnded); err != nil || !written {
				return ctrl.Result{RequeueAfter: time.Second}, true, err
			}
			r.event(s, eventType(rec), "Rescue", confinedHoldEnded, rec.Message)
		}
	}
	if (!confinedStop || isHoldPod(pod)) && needsRescue(s, pod, time.Now(), r.holdRetry()) {
		if !confinedStop {
			if behind, err := r.cacheBehind(ctx, s, pod); err != nil || behind {
				// Wait for the cache before recording an ordinary rescue.
				return ctrl.Result{RequeueAfter: time.Second}, true, client.IgnoreNotFound(err)
			}
		}
		rec, reason, cur, err := r.rescue(ctx, s, pod)
		if err != nil {
			if !confinedStop {
				obs.removalBlocked = fmt.Errorf("the rescue could not run in pod %s, so the pod stays; retrying in %s: %w", pod.Name, rescueRetry, err)
				return ctrl.Result{RequeueAfter: rescueRetry}, false, nil
			}
			var readErr error
			cur, readErr = r.confinedRescueTarget(ctx, s, pod)
			if readErr != nil || cur == nil {
				return ctrl.Result{RequeueAfter: time.Second}, true, client.IgnoreNotFound(readErr)
			}
			// The first exec may still be running after a leader change.
			// Record the failed attempt and remove this hold before retrying.
			rec, reason = r.endedConfinedHoldRescue(s, cur), confinedHoldEnded
		}
		// A failure for a transient reason only runs again by itself
		// (DESIGN-001 4.4, #486), where a hold pod may run it.
		if reason != confinedHoldEnded && r.transientRetryRefused(s) == nil {
			scheduleTransientRetry(s, rec, reason, r.holdRetry())
		}
		// The record goes to the API server before the pod is deleted, so a
		// fresh operator never deletes a pod on a rescue it cannot see.
		if written, err := r.recordRescue(ctx, s, rec, reason); err != nil || !written {
			// The session changed during the rescue in a way that matters:
			// judge it again.
			return ctrl.Result{RequeueAfter: time.Second}, true, err
		}
		r.event(s, eventType(rec), "Rescue", reason, rec.Message)
		// Delete the pod as the API server has it now, so a status update the
		// kubelet made during the rescue does not void the precondition.
		pod = cur
	}
	if obs.removalBlocked = podRemovalAllowed(s, pod); obs.removalBlocked != nil {
		if isHoldPod(pod) {
			return r.holdWait(s, pod, obs), false, nil
		}
		return ctrl.Result{}, false, nil
	}
	if codexStopScope(s) && (CodexStopPodNamed(s, pod) || pod.Annotations[codexStopHomeUIDAnnotation] != "") {
		// A pod event can overtake the Session cache. This path can skip
		// rescue and its cache check when the original pod has already ended.
		// A same-HOME successor is still bound even after the name was removed.
		if r.APIReader == nil {
			return codexStopReread, true, errCodexStopRead
		}
		var fresh v1alpha1.AgentSession
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &fresh); err != nil {
			return codexStopReread, true, client.IgnoreNotFound(err)
		}
		capability, operation := fresh.Status.CodexRemoteStopCapability, fresh.Status.CodexRemoteStop
		qualified := capability != nil && capability.PodUID == string(pod.UID)
		untouchedHoldResume := isHoldPod(pod) && !wantsPodGone(&fresh)
		if fresh.UID != s.UID || fresh.Generation != s.Generation || codexStopPending(&fresh) ||
			qualified && !untouchedHoldResume || operation != nil && operation.PodUID == string(pod.UID) {
			return codexStopReread, true, nil
		}
	}
	if err := deletePod(ctx, r.Client, s, pod, nil); err != nil {
		if apierrors.IsConflict(err) {
			// The pod changed since the read; judge it again.
			return ctrl.Result{RequeueAfter: time.Second}, true, nil
		}
		return ctrl.Result{}, true, err
	}
	log.FromContext(ctx).Info("deleted the session pod", "pod", pod.Name, "uid", pod.UID, "hold", isHoldPod(pod), "suspend", s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended, "deleted", !s.DeletionTimestamp.IsZero())
	return ctrl.Result{}, false, nil
}

// IdleTimerSuspender is the value of AnnotationSuspendedBy when the idle timer
// suspended the session (D-60).
const IdleTimerSuspender = "idle-timer"

// idleTimer suspends a session that has been idle past its window (D-09,
// D-60): it writes spec.operatingMode Suspended, as the API's suspend does,
// and the usual rescue and pod delete follow. Otherwise it asks to be called
// back at the deadline; heartbeats, which update the session every minute,
// also reconcile it. stop means the reconcile ends here with res.
func (r *Reconciler) idleTimer(ctx context.Context, s *v1alpha1.AgentSession, t *templates.Templates, obs *observation) (res ctrl.Result, stop bool, err error) {
	deadline, why, ok := idleDeadline(s, t, obs.pod)
	if !ok {
		return ctrl.Result{}, false, nil
	}
	now := time.Now()
	if now.Before(deadline) {
		return ctrl.Result{RequeueAfter: deadline.Sub(now) + time.Second}, false, nil
	}
	orig := s.DeepCopy()
	s.Spec.OperatingMode = v1alpha1.OperatingModeSuspended
	if s.Annotations == nil {
		s.Annotations = map[string]string{}
	}
	s.Annotations[v1alpha1.AnnotationSuspendedBy] = IdleTimerSuspender
	if err := r.Client.Patch(ctx, s, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: time.Second}, true, nil
		}
		return ctrl.Result{}, true, fmt.Errorf("suspend an idle session: %w", err)
	}
	log.FromContext(ctx).Info("suspended an idle session", "why", why)
	r.event(s, corev1.EventTypeNormal, "Suspend", "IdleSuspend", why)
	return ctrl.Result{RequeueAfter: time.Second}, true, nil
}

// idleDeadline is when the idle timer suspends the session, and why (D-60). It
// runs only while the session's own pod runs and is Ready, and its agent has
// reported a state that is not busy: a busy agent, or one that has not
// reported yet, is never suspended. The window is spec.lifecycle's, else the
// templates' for the mode (D-09: a task after 1h, the others after 72h). It
// counts from the newest of the agent's lastActivity, the pod's start and the
// API's last resume, so a resumed session gets a whole window.
func idleDeadline(s *v1alpha1.AgentSession, t *templates.Templates, pod owned[*corev1.Pod]) (time.Time, string, bool) {
	a := s.Status.Agent
	if pod.missing || pod.foreign != "" || isHoldPod(pod.obj) || !pod.obj.DeletionTimestamp.IsZero() ||
		pod.obj.Status.Phase != corev1.PodRunning || !podReady(pod.obj) || a == nil || a.Status == "" || a.Status == protocol.AgentBusy {
		return time.Time{}, "", false
	}
	// Shared boot and final run-agent admission may queue for the common Git
	// lock. Their observational heartbeat is progress, not idle activity.
	if s.Spec.Workspace != nil && (a.Boot == protocol.BootBooting || a.Status == protocol.AgentPending) {
		return time.Time{}, "", false
	}
	window := t.IdleSuspendAfter(s.Spec.Mode)
	if l := s.Spec.Lifecycle; l != nil && l.IdleSuspendAfter != nil {
		window = l.IdleSuspendAfter.Duration
	}
	last := s.CreationTimestamp.Time
	if st := pod.obj.Status.StartTime; st != nil && st.After(last) {
		last = st.Time
	}
	if a.LastActivity != nil && a.LastActivity.After(last) {
		last = a.LastActivity.Time
	}
	// A resume that landed while an idle suspend's rescue ran keeps the old
	// pod, whose start and activity are old: count from the resume as well.
	if at, err := time.Parse(time.RFC3339, s.Annotations[v1alpha1.AnnotationResumedAt]); err == nil && at.After(last) {
		last = at
	}
	why := fmt.Sprintf("the agent was %s and nothing happened since %s, %s ago; the idle window is %s (D-09)",
		a.Status, last.UTC().Format(time.RFC3339), time.Since(last).Round(time.Minute), window)
	return last.Add(window), why, true
}

// holdWait says why a hold pod stays and when to look at it again (D-55). A
// pod that is starting is looked at when it changes; a failed rescue runs
// again HoldRetry after it ended, or at its backoff when it failed for a
// transient reason only.
func (r *Reconciler) holdWait(s *v1alpha1.AgentSession, pod *corev1.Pod, obs *observation) ctrl.Result {
	rec := s.Status.Rescue
	switch {
	case errors.Is(obs.removalBlocked, errHoldStarting):
		_, msg := pendingReason(pod)
		obs.removalBlocked = fmt.Errorf("%w: %s", errHoldStarting, msg)
		if _, transient := transientRetryAt(s, r.holdRetry()); transient {
			obs.removalBlocked = fmt.Errorf("%w; it is there because %w: %s", obs.removalBlocked, errTransientRetry, rec.Message)
		} else if why := volumeRemovalAllowed(s, false, true); why != nil {
			obs.removalBlocked = fmt.Errorf("%w; it is there because %w", obs.removalBlocked, why)
		}
	case rec != nil && rec.Result == v1alpha1.RescueFailed && rec.At != nil && rescueRanIn(s, pod):
		next, _ := nextRescueRetry(s, r.holdRetry())
		obs.removalBlocked = fmt.Errorf("%w; the rescue in it failed and runs again at %s: %s", errHoldRescuing, next.UTC().Format(time.RFC3339), rec.Message)
		return ctrl.Result{RequeueAfter: max(time.Second, time.Until(next))}
	}
	return ctrl.Result{}
}

// startHoldPod gives a session whose volume needs a rescue, and that has no pod
// to run it in, a hold pod (D-55): its pod was preempted, evicted or never
// started, or the rescue in it failed. The operator then rescues in the hold pod
// as in any session pod, and the guard lets it go once the volume is safe.
func (r *Reconciler) startHoldPod(ctx context.Context, s *v1alpha1.AgentSession, obs *observation) error {
	why := obs.removalBlocked
	switch {
	case codexStopPending(s):
		obs.removalBlocked = errCodexStopActive
		return nil
	case volumeTerminating(*obs):
		obs.removalBlocked = fmt.Errorf("%w; the volume is being deleted, so no hold pod can mount it to rescue it, and a human decides (D-45)", why)
		return nil
	case obs.templatesErr != nil:
		obs.removalBlocked = fmt.Errorf("%w; no hold pod can start until the templates are fixed: %w", why, obs.templatesErr)
		return nil
	}
	home, err := ReadResizeHomeForStart(ctx, r.APIReader, s)
	switch {
	case errors.Is(err, ErrResizeHomeMissing):
		obs.removalBlocked = errors.New(MissingResizeHomeMessage(s))
		return nil
	case errors.Is(err, ErrResizeHomeUnavailable):
		obs.removalBlocked = err
		return nil
	case err != nil:
		return err
	case home != nil:
		obs.claim = owned[*corev1.PersistentVolumeClaim]{obj: home}
	}
	pod, err := r.holdPod(s, obs.templates)
	if err != nil {
		obs.removalBlocked = fmt.Errorf("%w; the hold pod cannot be built: %w", why, err)
		return nil
	}
	if err := r.bindCodexStopPodHome(ctx, s, pod, obs.claim.obj); err != nil {
		obs.removalBlocked = err
		return nil
	}
	if err := r.create(ctx, "hold pod", pod); err != nil {
		return err
	}
	log.FromContext(ctx).Info("created a hold pod to rescue the session volume", "pod", pod.Name, "why", why.Error())
	r.event(s, corev1.EventTypeNormal, "Rescue", "HoldPod", "created hold pod "+pod.Name+" to rescue the volume: "+why.Error())
	obs.pod = owned[*corev1.Pod]{obj: pod}
	obs.removalBlocked = fmt.Errorf("%w: created it, because %w", errHoldStarting, why)
	return nil
}

// recordRescue writes the rescue record onto the newest version of the session
// and, on success, makes s that version. agentd's heartbeat patches the
// session's status every minute, so a session read before a rescue that took
// minutes is out of date by the time the record is written. The record is
// written only while the session is the one the rescue ran for: same UID, same
// generation, still asking for its pod to go. Otherwise it reports false and
// the next reconcile judges the session again.
func (r *Reconciler) recordRescue(ctx context.Context, s *v1alpha1.AgentSession, rec *v1alpha1.RescueStatus, reason string) (bool, error) {
	for range 5 {
		var fresh v1alpha1.AgentSession
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &fresh); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		if fresh.UID != s.UID || fresh.Generation != rec.Generation || (!wantsPodGone(&fresh) && fresh.Spec.Workspace == nil) {
			return false, nil
		}
		fresh.Status.Rescue = rec
		setRescueCondition(&fresh, &fresh.Status, reason)
		err := r.Client.Status().Update(ctx, &fresh)
		if err == nil {
			*s = fresh
			return true, nil
		}
		if !apierrors.IsConflict(err) {
			return false, client.IgnoreNotFound(err)
		}
	}
	return false, nil
}

// cacheBehind reports whether the API server has a newer session or pod than
// the cache gave this reconcile.
func (r *Reconciler) cacheBehind(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod) (bool, error) {
	var fs v1alpha1.AgentSession
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &fs); err != nil {
		return false, err
	}
	var fp corev1.Pod
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(pod), &fp); err != nil {
		return false, err
	}
	return fs.ResourceVersion != s.ResourceVersion || fp.ResourceVersion != pod.ResourceVersion, nil
}

// rescue runs agentd's rescue in the pod and returns its verdict and the pod
// as the API server has it afterwards. An error means it did not run, or ran
// in a pod that has since been replaced.
func (r *Reconciler) rescue(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod) (*v1alpha1.RescueStatus, string, *corev1.Pod, error) {
	return r.rescueWithProof(ctx, s, pod, nil)
}

func (r *Reconciler) rescueWithProof(ctx context.Context, s *v1alpha1.AgentSession, pod *corev1.Pod, proof *protocol.WorkspaceStopProof) (*v1alpha1.RescueStatus, string, *corev1.Pod, error) {
	if r.Rescuer == nil {
		return nil, "", nil, errors.New("the operator has no rescuer")
	}
	log.FromContext(ctx).Info("rescuing the session pod", "pod", pod.Name, "uid", pod.UID)
	var rep protocol.RescueReport
	var err error
	if s.Spec.Workspace != nil {
		shared, ok := r.Rescuer.(WorkspaceRescuer)
		if !ok || proof == nil {
			return nil, "", nil, errors.New("shared rescue has no fresh-proof executor")
		}
		rep, err = shared.RescueWorkspace(ctx, pod, proof)
	} else if s.Spec.Confined {
		if !isHoldPod(pod) {
			return nil, "", nil, errors.New("confined rescue requires its hold pod")
		}
		rep, err = rescueConfined(ctx, r.Rescuer, pod, r.confinedRescueTimeout())
	} else {
		rep, err = r.Rescuer.Rescue(ctx, pod)
	}
	if err != nil {
		return nil, "", nil, err
	}
	// exec reaches a pod by name: make sure the report came from this one.
	var cur corev1.Pod
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(pod), &cur); err != nil {
		return nil, "", nil, fmt.Errorf("read the pod after the rescue: %w", err)
	}
	if cur.UID != pod.UID {
		return nil, "", nil, fmt.Errorf("the pod was replaced during the rescue (uid %s, now %s)", pod.UID, cur.UID)
	}
	if s.Spec.Workspace != nil {
		currentProof, err := workspaceHoldProof(&cur)
		if err != nil || currentProof == nil || currentProof.Validate(s.Spec.Workspace.ID, s.Name, string(s.UID), proof.PodUID) != nil ||
			!controlledBySession(&cur, s) || !cur.DeletionTimestamp.IsZero() ||
			cur.Annotations[privateHomeUIDAnnotation] != s.Status.SharedPrivateHomeUID || cur.Annotations[privateHomeUIDAnnotation] != pod.Annotations[privateHomeUIDAnnotation] {
			return nil, "", nil, errors.New("shared hold ownership or original home binding changed during rescue")
		}
	}
	rec, reason := verdict(s, pod, rep, metav1.Now())
	log.FromContext(ctx).Info("rescued the session pod", "pod", pod.Name, "result", rec.Result, "reason", reason, "bundle", rec.LastBundle)
	return rec, reason, &cur, nil
}

// archiveDue reports whether a suspended session's archive timer is due, and
// otherwise how long until it is (D-62): status.suspendedAt plus
// spec.lifecycle.archiveAfter, else the templates'. A session the operator has
// not yet seen suspended has no timer yet. Without a spec override and with
// templates that do not load, the timer is not due: their window may be longer
// than D-09's default, and archive never runs early.
func (r *Reconciler) archiveDue(s *v1alpha1.AgentSession, t *templates.Templates, obs observation) (bool, time.Duration) {
	if s.Status.SuspendedAt == nil {
		return false, time.Second
	}
	at, known := archiveDeadline(s, t)
	if !known {
		return false, time.Minute
	}
	if obs.now.Before(at) {
		return false, at.Sub(obs.now) + time.Second
	}
	return true, 0
}

// archiveDeadline is when a suspended session's archive timer is due (D-62):
// status.suspendedAt plus spec.lifecycle.archiveAfter, else the templates'.
// known is false when the session has no archiveAfter of its own and the
// templates do not load: the window is unknown, never the default. The caller
// checks that suspendedAt is set. archiveDue and the HOME expiry's trigger
// (DESIGN-025 2) both use it, so they never disagree.
func archiveDeadline(s *v1alpha1.AgentSession, t *templates.Templates) (at time.Time, known bool) {
	var after time.Duration
	switch l := s.Spec.Lifecycle; {
	case l != nil && l.ArchiveAfter != nil:
		after = l.ArchiveAfter.Duration
	case t != nil:
		after = t.ArchiveAfter()
	default:
		return time.Time{}, false
	}
	return s.Status.SuspendedAt.Add(after), true
}

// archive deletes a session's volume once the guard allows it: a reaped
// session's, which it then lets go when nothing of it is left (D-10, D-51), or
// a suspended session's whose archive timer is due, which stays as an Archived
// record (D-62). With no valid rescue and no pod, a hold pod rescues the volume
// first (D-55). done means the reconcile ends here with res.
func (r *Reconciler) archive(ctx context.Context, s *v1alpha1.AgentSession, obs *observation, archiveDue bool) (res ctrl.Result, done bool, err error) {
	// A cached pre-admission Session must not bypass a durable original-HOME
	// restriction after startup configuration is removed.
	var fresh v1alpha1.AgentSession
	if r.APIReader == nil {
		return ctrl.Result{}, false, homeguard.ErrUnsafe
	}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &fresh); err != nil {
		return ctrl.Result{}, false, err
	}
	if fresh.UID != s.UID {
		return ctrl.Result{}, false, homeguard.ErrUnsafe
	}
	// A resize can be admitted after Reconcile read a non-Pending cache entry.
	if fresh.HomeResizePending() {
		return ctrl.Result{RequeueAfter: time.Second}, false, nil
	}
	if codexStopPending(&fresh) || codexStopRecordsChanged(s, &fresh) {
		obs.removalBlocked = errCodexStopActive
		return ctrl.Result{RequeueAfter: time.Second}, false, nil
	}
	if _, exists := fresh.Annotations[homeguard.Annotation]; exists {
		obs.removalBlocked = homeguard.ErrUnsafe
		return ctrl.Result{}, false, nil
	}

	if b, e := homeguard.Select(r.OriginalHome, s.Namespace, s.Name, string(s.UID), s.Annotations); b != nil || e != nil {
		obs.removalBlocked = homeguard.ErrUnsafe
		return ctrl.Result{}, false, nil
	}

	// A private HOME stays. The one pass is DESIGN-025 section 23: a reaped
	// never-started Session whose cache already shows no claim. The empty
	// path below asks the API server before releaseIfEmpty lifts anything,
	// and this function still never reaches deleteVolume for that Session.
	if r.privateHistoryEnabled(s) && (neverStartedReleaseAllowed(s) != nil || !obs.claim.missing || obs.claim.foreign != "") {
		obs.removalBlocked = errPrivateHistoryRetained
		return ctrl.Result{}, false, nil
	}
	if s.Spec.Workspace != nil {
		// Even a missing/foreign claim must not reach legacy empty-session
		// release. Shared reap has one independent retention proof path.
		obs.removalBlocked = errors.New("shared task rescue does not archive its private home; the home and workspace claim stay retained")
		return ctrl.Result{}, false, nil
	}
	if (obs.claim.missing || obs.claim.foreign != "") && s.DeletionTimestamp.IsZero() {
		if obs.claim.foreign != "" {
			obs.removalBlocked = errors.New("a volume of the session's name is not the session's; the operator leaves it alone")
		}
		if archiveDue && errors.Is(obs.buildErr, ErrResizeHomeMissing) && rescued(&fresh) {
			// The HOME is already gone. Record the archive against the normal
			// rescue proof after confirming that no pod has appeared either.
			if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &corev1.Pod{}); !apierrors.IsNotFound(err) {
				return ctrl.Result{RequeueAfter: time.Second}, true, err
			}
			if written, err := r.recordArchive(ctx, s, obs.now); err != nil || !written {
				return ctrl.Result{RequeueAfter: time.Second}, true, err
			}
		}
		return ctrl.Result{}, false, nil
	}
	if name, uid, recorded := codexStopRecordedHome(&fresh); recorded && !obs.claim.missing && obs.claim.foreign == "" {
		claim := obs.claim.obj
		var live corev1.PersistentVolumeClaim
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(claim), &live); err != nil {
			return codexStopReread, true, client.IgnoreNotFound(err)
		}
		if live.UID != claim.UID || string(live.UID) != uid || live.Name != name || !controlledBySessionObject(&live, &fresh) {
			obs.removalBlocked = errCodexStopOriginalHome
			return ctrl.Result{}, false, nil
		}
		obs.claim.obj = &live
	}
	if obs.claim.missing || obs.claim.foreign != "" {
		// Nothing of the session's to archive: release it if the API server
		// has no pod or volume of its names either.
		released, err := r.releaseIfEmpty(ctx, s)
		if err != nil || released {
			return ctrl.Result{}, true, err
		}
		if obs.claim.foreign == "" {
			// The cache has not seen the claim, or a pod, the API server
			// has; their events reconcile again.
			return ctrl.Result{RequeueAfter: time.Second}, false, nil
		}
		obs.removalBlocked = errors.New("a volume of the session's name is not the session's; the operator leaves it alone, and the session stays until a human removes it")
		return ctrl.Result{}, false, nil
	}
	// Archive must not trust a cache that may not have seen a new pod yet.
	podExists := true
	if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Name}, &corev1.Pod{}); apierrors.IsNotFound(err) {
		podExists = false
	} else if err != nil {
		return ctrl.Result{}, true, err
	}
	obs.removalBlocked = volumeRemovalAllowed(s, podExists, archiveDue)
	if errors.Is(obs.removalBlocked, errArchiveNotRecorded) {
		// Record the archive before the volume goes, so a restart or a
		// resume in between can never find the volume gone and the session
		// resumable (D-62): a resume of an archived session is refused.
		if written, err := r.recordArchive(ctx, s, obs.now); err != nil || !written {
			return ctrl.Result{RequeueAfter: time.Second}, true, err
		}
		obs.removalBlocked = volumeRemovalAllowed(s, podExists, archiveDue)
	}
	if obs.removalBlocked != nil {
		if !podExists && !rescued(s) && s.Spec.Workspace == nil {
			if s.Spec.Confined {
				if wait, ok := confinedRescueRetryAllowed(s, obs.now, r.holdRetry()); !ok {
					obs.removalBlocked = errors.New("confined HOME kept after a failed rescue; follow docs/confined-rescue.md")
					return ctrl.Result{RequeueAfter: wait}, false, nil
				}
			}
			// No valid rescue and no pod to run one in: a hold pod (D-55).
			return ctrl.Result{}, false, r.startHoldPod(ctx, s, obs)
		}
		return ctrl.Result{}, false, nil
	}
	claim := obs.claim.obj
	lifting := controllerutil.ContainsFinalizer(claim, Finalizer)
	if err := deleteVolume(ctx, r.Client, s, claim, podExists, archiveDue); err != nil {
		if apierrors.IsConflict(err) {
			// The claim changed (the delete itself does that); lift the
			// finalizer from its new version.
			return ctrl.Result{RequeueAfter: time.Second}, true, nil
		}
		return ctrl.Result{}, true, err
	}
	obs.archived = true
	if lifting {
		log.FromContext(ctx).Info("archived the session volume", "claim", claim.Name, "rescue", s.Status.Rescue.Stamp, "bundle", s.Status.Rescue.LastBundle)
		r.event(s, corev1.EventTypeNormal, "Archive", "Archived",
			fmt.Sprintf("deleted volume %s after the rescue %s (%s): %s", claim.Name, s.Status.Rescue.Stamp, s.Status.Rescue.Result, s.Status.Rescue.Message))
	}
	// The claim goes once its other finalizers do; its delete event comes
	// back here and releases the session.
	return ctrl.Result{}, false, nil
}

// recordArchive writes status.archivedAt onto the newest version of a
// suspended session, before its volume is deleted, and on success makes s that
// version (D-62). It writes only while the session is the one the archive was
// judged for: same UID, still suspended and not deleted, and the same valid
// rescue. Otherwise it reports false, and the next reconcile judges it again.
func (r *Reconciler) recordArchive(ctx context.Context, s *v1alpha1.AgentSession, now time.Time) (bool, error) {
	if r.privateHistoryEnabled(s) {
		return false, errPrivateHistoryRetained
	}
	for range 5 {
		var fresh v1alpha1.AgentSession
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &fresh); err != nil {
			return false, client.IgnoreNotFound(err)
		}
		// Each retry must reject a HOME resize admitted after the archive decision.
		switch {
		case fresh.UID != s.UID, !fresh.DeletionTimestamp.IsZero(), fresh.Spec.OperatingMode != v1alpha1.OperatingModeSuspended,
			fresh.HomeResizePending(), codexStopPending(&fresh), codexStopRecordsChanged(s, &fresh), !rescued(&fresh),
			s.Status.Rescue == nil || fresh.Status.Rescue.PodUID != s.Status.Rescue.PodUID || fresh.Status.Rescue.Stamp != s.Status.Rescue.Stamp:
			return false, nil
		case fresh.Status.ArchivedAt != nil:
			*s = fresh
			return true, nil
		}
		t := metav1.NewTime(now)
		fresh.Status.ArchivedAt = &t
		err := r.Client.Status().Update(ctx, &fresh)
		if err == nil {
			*s = fresh
			return true, nil
		}
		if !apierrors.IsConflict(err) {
			return false, client.IgnoreNotFound(err)
		}
	}
	return false, nil
}

func (r *Reconciler) event(s *v1alpha1.AgentSession, typ, action, reason, note string) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(s, nil, typ, reason, action, "%s", eventnote.Bound(note))
}

func eventType(rec *v1alpha1.RescueStatus) string {
	if rec.Result == v1alpha1.RescueFailed {
		return corev1.EventTypeWarning
	}
	return corev1.EventTypeNormal
}

// rescueReason is the RescueFailed reason to keep: the one the verdict gave,
// while the condition still matches the record, else one from the record.
func rescueReason(st *v1alpha1.AgentSessionStatus) string {
	r := st.Rescue
	if r == nil {
		return ""
	}
	if c := meta.FindStatusCondition(st.Conditions, ConditionRescueFailed); c != nil &&
		(c.Status == metav1.ConditionTrue) == (r.Result == v1alpha1.RescueFailed) {
		return c.Reason
	}
	if r.Result == v1alpha1.RescueFailed {
		return "RescueFailed"
	}
	return string(r.Result)
}

// setRescueCondition sets RescueFailed from the newest rescue record.
func setRescueCondition(s *v1alpha1.AgentSession, st *v1alpha1.AgentSessionStatus, reason string) {
	r := st.Rescue
	if r == nil || r.Result == "" || r.Superseded {
		meta.RemoveStatusCondition(&st.Conditions, ConditionRescueFailed)
		return
	}
	c := metav1.Condition{Type: ConditionRescueFailed, Status: metav1.ConditionFalse, Reason: conditionReason(reason),
		Message: truncate(r.Message), ObservedGeneration: s.Generation}
	if r.Result == v1alpha1.RescueFailed {
		c.Status = metav1.ConditionTrue
	}
	meta.SetStatusCondition(&st.Conditions, c)
}

// releaseIfEmpty removes the finalizer from a deleted session that has no pod and
// no volume, so the API server can finish the delete. It asks the API server, not
// the cache: a volume the cache has not seen yet would otherwise lose its owner
// (D-45). Any pod or volume of the session's names keeps the finalizer, whoever
// controls it.
func (r *Reconciler) releaseIfEmpty(ctx context.Context, s *v1alpha1.AgentSession) (bool, error) {
	if codexStopPending(s) {
		return false, errCodexStopActive
	}
	// A protected private Session stays unless its HOME expiry is Expired
	// (DESIGN-025 6.6) or it is the never-started reap in section 23. Either
	// exception still requires the uncached NotFound reads below. A present
	// Pod or HOME keeps the finalizer, and this function does not delete either.
	if r.privateHistoryEnabled(s) && expiryReleaseAllowed(s) != nil && neverStartedReleaseAllowed(s) != nil {
		return false, errPrivateHistoryRetained
	}
	if !controllerutil.ContainsFinalizer(s, Finalizer) {
		return false, nil
	}
	objects := []struct {
		name string
		obj  client.Object
	}{{s.Name, &corev1.Pod{}}, {HomeClaimName(s.Name), &corev1.PersistentVolumeClaim{}}}
	if s.Spec.Workspace != nil {
		objects = append(objects, struct {
			name string
			obj  client.Object
		}{workspaceHoldName(s), &corev1.Pod{}})
	}
	for _, o := range objects {
		err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: o.name}, o.obj)
		if err == nil {
			return false, nil
		}
		if !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	return true, releaseSession(ctx, r.Client, s)
}

// releaseSession removes the session's finalizer. With releaseVolume and
// releaseExpiryHome it is the only place that lifts a finalizer, and only
// releaseIfEmpty calls it (TestOnlyTheGuardDeletes). It keeps every protected
// private Session except a HOME expiry that is Expired (expiryReleaseAllowed)
// and the never-started reap in DESIGN-025 section 23. Canary originals always
// stay. releaseIfEmpty has already required uncached NotFound for the Pod and
// the HOME; this function does not delete either.
func releaseSession(ctx context.Context, c client.Client, s *v1alpha1.AgentSession) error {
	if codexStopPending(s) {
		return errCodexStopActive
	}
	if privateHistoryProtected(s) && expiryReleaseAllowed(s) != nil && neverStartedReleaseAllowed(s) != nil {
		return errPrivateHistoryRetained
	}
	orig := s.DeepCopy()
	controllerutil.RemoveFinalizer(s, Finalizer)
	if err := c.Patch(ctx, s, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
		return client.IgnoreNotFound(err)
	}
	log.FromContext(ctx).Info("released a deleted session that has no pod and no volume left")
	return nil
}

// ensure creates the volume and the pod when the session has no pod. It builds
// the pod first, so a session that can never start (one agentd would refuse, or
// one the templates cannot serve) gets no volume either. A pod or volume of the
// session's names that the session does not control is left alone and reported.
func (r *Reconciler) ensure(ctx context.Context, s *v1alpha1.AgentSession, t *templates.Templates, obs *observation) error {
	if codexStopPending(s) {
		obs.removalBlocked = errCodexStopActive
		return nil
	}
	if !obs.pod.missing {
		return nil
	}
	if obs.codexHost == nil {
		obs.codexHost = r.resolveCodexHost(s, t)
	}
	if err := obs.codexHost.check(s); err != nil {
		obs.codexHostErr = err
		return nil
	}
	home, err := ReadResizeHomeForStart(ctx, r.APIReader, s)
	switch {
	case errors.Is(err, ErrResizeHomeUnavailable), errors.Is(err, ErrResizeHomeMissing):
		obs.buildErr = err
		return nil
	case err != nil:
		return err
	case home != nil:
		obs.claim = owned[*corev1.PersistentVolumeClaim]{obj: home}
	}

	// Every resource-building caller, including a stored shared-workspace
	// lifecycle, must pass the summoned-session gate (OP777, G1).
	if build, err := r.summonGate(ctx, s); err != nil || !build {
		return err
	}
	b, guardErr := r.originalHome(ctx, s)
	if guardErr != nil {
		obs.removalBlocked = guardErr
		if !errors.Is(guardErr, homeguard.ErrUnsafe) && !errors.Is(guardErr, errCodexStopActive) {
			return guardErr
		}
		return nil
	}
	if name, uid, recorded := codexStopRecordedHome(s); recorded {
		var home corev1.PersistentVolumeClaim
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: s.Namespace, Name: name}, &home)
		if !codexStopHomeMatches(s, &home, name, uid) || err != nil {
			obs.removalBlocked = errCodexStopOriginalHome
			return client.IgnoreNotFound(err)
		}
		obs.claim = owned[*corev1.PersistentVolumeClaim]{obj: &home}
	}
	if b != nil {
		// Cached absence must never create a replacement claim for this target.
		var claim corev1.PersistentVolumeClaim
		if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: b.Namespace, Name: b.Claim()}, &claim); err != nil {
			obs.removalBlocked = originalHomeReadError(err)
			if !errors.Is(obs.removalBlocked, homeguard.ErrUnsafe) {
				return obs.removalBlocked
			}
			return nil
		}
		obs.claim = owned[*corev1.PersistentVolumeClaim]{obj: &claim}
	}
	if err := r.validateProjectCanary(ctx, s, t); err != nil {
		obs.removalBlocked = err
		return nil
	}
	if s.Spec.SessionDirectory != nil {
		if r.SessionDirectory == nil || r.SessionDirectory.Ensure(ctx, s) != nil {
			obs.removalBlocked = sessiondirectory.ErrUnavailable
			return nil
		}
	}
	if s.Spec.Workspace != nil && s.Status.SharedPrivateHomeUID != "" {
		if _, err := r.workspacePrivateHome(ctx, s, types.UID(s.Status.SharedPrivateHomeUID)); err != nil {
			obs.removalBlocked = err
			return nil
		}
	}
	if privateHistoryProtected(s) {
		if err := r.admitPrivateHistory(ctx, s); err != nil {
			obs.removalBlocked = err
			return nil
		}
	}
	if obs.claim.missing {
		// The first pod of a scheduled session (DESIGN-054 launch gate);
		// any other session reads nothing here.
		if err := r.scheduledLaunchGate(ctx, s); err != nil {
			if errors.As(err, new(sessionInvalidError)) {
				obs.buildErr = err
				return nil
			}
			return err
		}
	}
	podSession := s
	if s.Spec.Confined {
		remaining := obs.confinedUntil.Sub(r.now())
		if remaining <= 0 {
			return nil
		}
		podSession = s.DeepCopy()
		podSession.Spec.Limits.Timeout.Duration = remaining
	}
	pod, err := r.sessionPod(podSession, t, obs.codexHost)
	if err != nil {
		obs.buildErr = err
		return nil
	}
	if obs.claim.missing {
		claim, err := buildHomeClaim(s, t)
		if err != nil {
			obs.buildErr = err
			return nil
		}
		if s.Spec.Workspace != nil {
			if err := r.startSharedAdmission(ctx, s); err != nil {
				obs.removalBlocked = err
				return nil
			}
		}
		// Directory and retention I/O may cross the sealed admission window.
		if projectcanary.IsPilot(s) {
			if err := r.validatePrivatePilot(ctx, s, t); err != nil {
				obs.removalBlocked = err
				return nil
			}
		}
		if err := r.create(ctx, "volume", claim); err != nil {
			return err
		}
		log.FromContext(ctx).Info("created the session volume", "claim", claim.Name, "storageClass", *claim.Spec.StorageClassName)
		obs.claim = owned[*corev1.PersistentVolumeClaim]{obj: claim}
	}
	if obs.claim.foreign != "" || volumeTerminating(*obs) {
		return nil
	}
	if s.Spec.Workspace != nil {
		if err := r.startSharedAdmission(ctx, s); err != nil {
			obs.removalBlocked = err
			return nil
		}
		if err := r.bindSharedPrivateHome(ctx, s); err != nil {
			obs.removalBlocked = err
			return nil
		}
	}
	// reserved is the executor latch this reconcile wrote. Until Create is
	// called for it, a return caused by a failed observation records a known
	// non-attempt over that same write, so a transient error cannot burn a
	// one-shot canary (DESIGN-019). A Create that was called is never recorded
	// that way, and neither is a latch another reconciler wrote.
	var reserved executorReservation
	if privateHistoryProtected(s) {
		if err := r.bindPrivateHistoryHome(ctx, s); err != nil {
			obs.removalBlocked = err
			return nil
		}
		var err error
		reserved, err = r.reservePrivateExecutor(ctx, s)
		if err != nil {
			// An acknowledged latch write whose confirmation failed may be
			// marked; no Create was called for it. An unacknowledged write
			// (a Conflict, or a result unknown) returns no reservation.
			r.recordExecutorNotCreated(ctx, s, reserved)
			obs.removalBlocked = err
			return nil
		}
		pod.Annotations[privateHistoryHomeAnnotation] = s.Status.PrivateHistory.HomeUID
		pod.Annotations[privateHistoryExecutorAnnotation] = s.Status.PrivateHistory.ExecutorIntent
	} else if summonRemoteLatched(s) {
		// DESIGN-064 5.9 (OP780): a summoned remote session's one pod attempt
		// is recorded and confirmed before its create, so no path makes a
		// second pod.
		var err error
		reserved, err = r.reserveSummonExecutor(ctx, s)
		if err != nil {
			r.recordExecutorNotCreated(ctx, s, reserved)
			obs.removalBlocked = err
			return nil
		}
		pod.Annotations[summonExecutorAnnotation] = s.Status.Summon.Executor.Intent
	}
	if budgetBound(s) {
		l, err := r.observeTaskBudget(ctx, s, nil)
		if err != nil || l.Latched {
			obs.removalBlocked = taskbudget.ErrUnavailable
			return nil
		}
		if r.TaskBudgetWorkerImage == "" || len(pod.Spec.Containers) != 1 || pod.Spec.Containers[0].Image != r.TaskBudgetWorkerImage {
			obs.removalBlocked = taskbudget.ErrUnavailable
			return nil
		}

		// No automated progress adapter exists: the first checkpoint is a strict
		// immutable local deadline too, so operator loss cannot turn it into 45m.
		deadline := l.Binding.Deadline
		if l.NextCheckpoint.Before(deadline) {
			deadline = l.NextCheckpoint
		}
		seconds := int64((deadline.Sub(l.AccountedAt) + time.Second - 1) / time.Second)
		if seconds <= 0 {
			obs.removalBlocked = taskbudget.ErrDenied
			return nil
		}
		pod.Spec.ActiveDeadlineSeconds = &seconds
		grace := int64(5)
		pod.Spec.TerminationGracePeriodSeconds = &grace
		for i := range pod.Spec.Containers[0].Env {
			if pod.Spec.Containers[0].Env[i].Name != protocol.TaskBudgetEnv {
				continue
			}
			var budget protocol.TaskBudgetDeadline
			if err := json.Unmarshal([]byte(pod.Spec.Containers[0].Env[i].Value), &budget); err != nil {
				return err
			}
			budget.Deadline = deadline
			if s.Spec.Workspace == nil {
				budget.CampaignDeadline = l.Binding.Deadline
			}
			encoded, err := json.Marshal(budget)
			if err != nil {
				return err
			}
			pod.Spec.Containers[0].Env[i].Value = string(encoded)
		}
		if _, err = r.TaskBudgets.ReserveManagedLaunch(ctx, l.Binding, s.Annotations[taskbudget.WorkerAnnotation]); err != nil {
			obs.removalBlocked = err
			return nil
		}
	}
	if err := r.validateProjectCanary(ctx, s, t); err != nil {
		// A failed read is a known non-attempt; a changed authority after the
		// intent stays latched and never rearms.
		if errors.Is(err, errCanaryUnobserved) {
			r.recordExecutorNotCreated(ctx, s, reserved)
		}
		obs.removalBlocked = err
		return nil
	}
	if b != nil {
		if _, err := r.originalHome(ctx, s); err != nil {
			obs.removalBlocked = err
			if !errors.Is(err, homeguard.ErrUnsafe) {
				return err
			}
			return nil
		}
		addOriginalHomeVerifier(pod, *b)
	}
	// Final construction boundary uses the same policy and resolved account.
	if err := obs.codexHost.check(s); err != nil {
		obs.codexHostErr = err
		return nil
	}
	if err := r.bindCodexStopPodHome(ctx, s, pod, obs.claim.obj); err != nil {
		obs.removalBlocked = err
		return nil
	}
	if s.Spec.Confined {
		var live v1alpha1.AgentSession
		if r.APIReader == nil {
			return errors.New("the live confined launch reader is unavailable")
		}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(s), &live); err != nil {
			return client.IgnoreNotFound(err)
		}
		if live.UID != s.UID || live.Generation != s.Generation || wantsPodGone(&live) {
			return nil
		}
		until, stopReason, err := r.confinedDeadline(ctx, &live)
		if err != nil || stopReason != "" || !r.now().Before(until) {
			return err
		}
		setConfinedPodDeadline(pod, until.Sub(r.now())+confinedDeadlineGrace+r.confinedRescueTimeout())
	}
	if err := r.create(ctx, "pod", pod); err != nil {
		return err
	}
	log.FromContext(ctx).Info("created the session pod", "pod", pod.Name, "revision", pod.Labels[v1alpha1.LabelRevision], "image", pod.Spec.Containers[0].Image)
	obs.pod = owned[*corev1.Pod]{obj: pod}
	return nil
}

// create creates an object. AlreadyExists means the cache had not caught up, or
// a foreign object took the name; the next reconcile sees which.
func (r *Reconciler) create(ctx context.Context, kind string, o client.Object) error {
	if err := r.Client.Create(ctx, o); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("%s %s already exists; retrying once the cache has it", kind, o.GetName())
		}
		return fmt.Errorf("create %s %s: %w", kind, o.GetName(), err)
	}
	return nil
}

func (r *Reconciler) loadTemplates(ctx context.Context) (*templates.Templates, error) {
	var cm corev1.ConfigMap
	if err := r.Client.Get(ctx, r.Templates, &cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("templates: ConfigMap %s not found", r.Templates)
		}
		return nil, fmt.Errorf("templates: %w", err)
	}
	t, err := templates.Parse(cm.Data)
	if err != nil {
		return nil, fmt.Errorf("templates %s: %w", r.Templates, err)
	}
	r.noteRolloutHold(ctx, t)
	return t, nil
}

// owned is the result of looking up a session's pod or volume by name.
type owned[T client.Object] struct {
	obj T
	// missing: no object has the name.
	missing bool
	// foreign: an object has the name but the session does not control it;
	// the text says what owns it.
	foreign string
}

func getOwned[T client.Object](ctx context.Context, c client.Reader, s *v1alpha1.AgentSession, name string, obj T) (owned[T], error) {
	if err := c.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: name}, obj); err != nil {
		if apierrors.IsNotFound(err) {
			return owned[T]{missing: true}, nil
		}
		return owned[T]{}, err
	}
	if !metav1.IsControlledBy(obj, s) {
		return owned[T]{foreign: describeOwner(obj)}, nil
	}
	return owned[T]{obj: obj}, nil
}

func describeOwner(o metav1.Object) string {
	if ref := metav1.GetControllerOf(o); ref != nil {
		return fmt.Sprintf("%s %s (uid %s)", ref.Kind, ref.Name, ref.UID)
	}
	return "no controller"
}

// observation is what one reconcile found.
type observation struct {
	confinedUntil      time.Time
	confinedWorkerStop *metav1.Condition
	codexHost          *codexHostBuild
	codexHostErr       error
	pod                owned[*corev1.Pod]
	claim              owned[*corev1.PersistentVolumeClaim]
	templates          *templates.Templates
	templatesErr       error
	buildErr           error
	// removalBlocked is why the guard keeps a pod or volume the session asks
	// to be rid of (suspend or delete).
	removalBlocked error
	// archived: this reconcile deleted the session's volume, or lifted its
	// finalizer, after a verified rescue.
	archived              bool
	privateHistoryUnknown error
	// privateTerminal is the mark this observation added to the private
	// retention record (terminalRecorded or terminalMissed), counted once its
	// confirmed write lands (DESIGN-025 3).
	privateTerminal string
	// privateTerminalRetry: the recorded executor is terminal but a check
	// failed, now or within its backoff; the reconcile asks again after this
	// wait (30 seconds doubling to 30 minutes, DESIGN-025 25).
	privateTerminalRetry time.Duration
	// privateTerminalRefusal is why that check failed, for the conditions.
	privateTerminalRefusal string
	// homeExpiryOn is whether this operator runs the HOME expiry's history
	// archive (homeExpiryOn), for the conditions' next step.
	homeExpiryOn bool
	// taskCleanupOn and taskCleanupGrace are the task clean-up's flag and
	// grace (DESIGN-061), for the conditions of the Sessions it owns.
	taskCleanupOn    bool
	taskCleanupGrace time.Duration
	// privateExecutorEnded: the recorded executor is gone after its confirmed
	// terminal record, so its absence is ExecutorEnded, not Unknown.
	privateExecutorEnded bool
	// privateStopErr: the stop request for a Reaping private executor failed
	// this reconcile (DESIGN-025 4); RemovalBlocked names it.
	privateStopErr error
	// homeExpiry is what the HOME expiry found this reconcile that its record
	// does not say (DESIGN-025 5): Unknown, a hold, a refusal, a waiting step.
	homeExpiry *homeExpiryNote
	// expiryExecutorEnded: the HOME expiry is on and the Pod of the Session's
	// name is its recorded executor, ended, with its terminal record
	// confirmed; the archive timer starts as if the Pod were gone.
	expiryExecutorEnded bool
	// now is the reconcile's clock, for the timers' status fields.
	now time.Time
}

// observe writes the session's status from what the reconcile found. It is a
// pure function of its inputs, so a fresh operator computes the same status.
func observe(s *v1alpha1.AgentSession, obs observation, st *v1alpha1.AgentSessionStatus) {
	before := slices.Clone(st.Conditions)
	defer func() { keepTransitionTimes(before, st.Conditions) }()
	st.PodName, st.NodeName, st.Revision = "", "", ""
	pod := obs.pod.obj
	hasPod := obs.pod.foreign == "" && !obs.pod.missing
	if hasPod {
		st.PodName = pod.Name
		st.NodeName = pod.Spec.NodeName
		st.Revision = pod.Labels[v1alpha1.LabelRevision]
	}

	// The archive timer's clock (D-62): it starts when the operator first sees
	// the session suspended with no pod of its own, and stops on a resume.
	switch {
	case s.Spec.OperatingMode != v1alpha1.OperatingModeSuspended || !s.DeletionTimestamp.IsZero():
		st.SuspendedAt = nil
	case st.SuspendedAt == nil && (obs.pod.missing || obs.expiryExecutorEnded):
		// With the HOME expiry on, a private executor whose terminal record
		// is confirmed is no pod of the Session's own: it never runs again
		// (DESIGN-025 2), so its timer starts as for a Pod that is gone.
		t := metav1.NewTime(obs.now)
		st.SuspendedAt = &t
	}
	if obs.archived && s.DeletionTimestamp.IsZero() && st.ArchivedAt == nil {
		t := metav1.NewTime(obs.now)
		st.ArchivedAt = &t
	}

	phase, ready := podPhase(s, obs)
	if condition := obs.confinedWorkerStop; condition != nil {
		meta.SetStatusCondition(&st.Conditions, *condition)
		if phase == v1alpha1.PhaseSuspended && condition.Status != metav1.ConditionTrue {
			phase = v1alpha1.PhasePending
			ready = metav1.Condition{Status: metav1.ConditionFalse, Reason: condition.Reason, Message: condition.Message}
		}
	}
	ready.Reason = conditionReason(ready.Reason)
	ready.Message = truncate(ready.Message)
	st.Phase = phase
	st.TaskResult = taskResult(s, st.Agent)
	st.PendingReason = ""
	if phase == v1alpha1.PhasePending {
		st.PendingReason = ready.Message
	}
	ready.Type = ConditionPodReady
	ready.ObservedGeneration = s.Generation
	meta.SetStatusCondition(&st.Conditions, ready)

	setRescueCondition(s, st, rescueReason(st))
	// This is the legacy removal path. reconcileCodexStop handles every
	// pending stop before it reaches this path. If observe receives both
	// diagnostics, ProjectCodexStopStatus below owns the stop block.
	if obs.removalBlocked != nil {
		reason, what := "SuspendNeedsRescue", "suspend waits"
		switch {
		case !s.DeletionTimestamp.IsZero():
			reason, what = "DeleteNeedsRescue", "delete is a reap and waits"
		case errors.Is(obs.removalBlocked, errDrainNeedsRestart):
			reason, what = "DrainNeedsRestart", "drain waits"
		case errors.Is(obs.removalBlocked, errSummonedNotDrained):
			reason, what = "SummonedNotDrained", "a summoned session is not drained"
		}
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: ConditionRemovalBlocked, Status: metav1.ConditionTrue,
			Reason: reason, Message: truncate(what + ": " + obs.removalBlocked.Error()), ObservedGeneration: s.Generation})
	}
	// A protected private Session that wants its pod gone always shows
	// RemovalBlocked, set by its own rules below. The condition goes only when
	// neither sets it: removing it first and setting it again gave it a new
	// lastTransitionTime on every reconcile, so every reconcile wrote the
	// status and the write's own event queued the next one (haynes-ops#4663).
	removalSet := setPrivateHistoryConditions(s, obs, st)
	if !removalSet && obs.removalBlocked == nil && !codexStopPending(s) {
		meta.RemoveStatusCondition(&st.Conditions, ConditionRemovalBlocked)
	}
	if privateHistoryProtected(s) {
		setHomeExpiryCondition(s, obs, st)
	}
	ProjectCodexStopStatus(s, st)

	// A hold pod runs no agent, so no drain is due for it (D-55).
	agentPod := hasPod && !isHoldPod(pod)
	switch {
	case agentPod && obs.templates != nil:
		cur, revisionErr := sessionTemplateRevision(s, obs.templates)
		c := metav1.Condition{Type: ConditionOutdated, Status: metav1.ConditionFalse, Reason: "CurrentRevision",
			Message: "the pod runs the current template revision " + cur, ObservedGeneration: s.Generation}
		if st.Revision != cur {
			c.Status, c.Reason = metav1.ConditionTrue, "OlderRevision"
			c.Message = fmt.Sprintf("the pod runs template revision %s; the current one is %s", st.Revision, cur)
			if obs.templates.NewSessionsOnly() {
				// DESIGN-001 5.2, 2026-11-04 note: the hold is visible on every
				// session it keeps.
				c.Reason = "OlderRevisionHeld"
				c.Message += fmt.Sprintf("; automatic drain is held for image %s (templates rollout.newSessionsOnlyImage), so this session moves only by its own suspend and resume", obs.templates.Image)
			}
		}
		if revisionErr != nil {
			c.Status, c.Reason = metav1.ConditionUnknown, "TemplatesInvalid"
			c.Message = "the current template revision could not be calculated"
		}
		meta.SetStatusCondition(&st.Conditions, c)
	case agentPod:
		meta.SetStatusCondition(&st.Conditions, metav1.Condition{Type: ConditionOutdated, Status: metav1.ConditionUnknown,
			Reason: "TemplatesInvalid", Message: truncate("the current template revision is unknown: " + obs.templatesErr.Error()), ObservedGeneration: s.Generation})
	default:
		meta.RemoveStatusCondition(&st.Conditions, ConditionOutdated)
	}
}

// keepTransitionTimes gives each condition whose status this observation did
// not change the lastTransitionTime it had before, however observe arrived at
// it: a condition's transition time moves only when its status does
// (metav1.Condition). A fresh time on an unchanged condition makes the status
// differ on every reconcile, so every reconcile writes it, and each write's
// watch event queues the next reconcile (haynes-ops#4663).
func keepTransitionTimes(before, after []metav1.Condition) {
	for i := range after {
		old := meta.FindStatusCondition(before, after[i].Type)
		if old != nil && old.Status == after[i].Status && !old.LastTransitionTime.IsZero() {
			after[i].LastTransitionTime = old.LastTransitionTime
		}
	}
}

// taskResult is status.taskResult: how a task-mode session's task ended, from
// agent.task (DESIGN-021). The phase stays the pod's (D-44), so an ended canary
// is Failed whatever its task did; this is where its success or failure shows.
// It is a pure function of status, so a fresh operator computes the same.
func taskResult(s *v1alpha1.AgentSession, a *v1alpha1.AgentStatus) *v1alpha1.TaskResultStatus {
	if h := s.Status.PrivateHistory; h != nil && h.TaskTerminal != nil {
		a = &v1alpha1.AgentStatus{Task: &h.TaskTerminal.Task}
	}
	if s.Spec.Mode != v1alpha1.ModeTask || a == nil || a.Task == nil {
		return nil
	}
	t := a.Task
	// The heartbeat clips the subtype to 128 bytes, so the sentence stays far
	// inside the schema's 1024.
	v := apiv1.TaskResult{ExitCode: t.ExitCode, TimedOut: t.TimedOut, Subtype: t.Subtype, IsError: t.IsError, NumTurns: t.NumTurns}.Verdict()
	return &v1alpha1.TaskResultStatus{State: v1alpha1.TaskResultState(v.State), Reason: v.Reason, Message: v.Message}
}

// reasonPattern is metav1.Condition's rule for a reason. Reasons from the
// kubelet and the scheduler are CamelCase words, but a status the API server
// refuses would stall the session's every update, so a stray one is replaced.
var reasonPattern = regexp.MustCompile(`^[A-Za-z]([A-Za-z0-9_,:]*[A-Za-z0-9_])?$`)

func conditionReason(r string) string {
	if len(r) > 1024 || !reasonPattern.MatchString(r) {
		return "NotReady"
	}
	return r
}

// maxMessage keeps a condition message well inside the API's limit (32768).
const maxMessage = 4096

func truncate(msg string) string {
	if len(msg) <= maxMessage {
		return msg
	}
	return msg[:maxMessage-3] + "..."
}

// volumeTerminating reports whether the session's volume exists and is being
// deleted. A new pod would never start on it.
func volumeTerminating(obs observation) bool {
	return !obs.claim.missing && obs.claim.foreign == "" && !obs.claim.obj.DeletionTimestamp.IsZero()
}

// podPhase maps the session's pod to a phase and the PodReady condition.
func podPhase(s *v1alpha1.AgentSession, obs observation) (v1alpha1.SessionPhase, metav1.Condition) {
	notReady := func(reason, msg string) metav1.Condition {
		return metav1.Condition{Status: metav1.ConditionFalse, Reason: reason, Message: msg}
	}
	pod := obs.pod.obj
	switch {
	case codexStopPending(s):
		phase, pending, block := codexStopStatus(s, &s.Status)
		if pod != nil && obs.pod.foreign == "" && isHoldPod(pod) {
			return phase, codexStopHoldDetail(s, pod)
		}
		return phase, notReady(block.Reason, pending)
	case obs.codexHostErr != nil && !wantsPodGone(s):
		var refusal *codexworkbench.Refusal
		if errors.As(obs.codexHostErr, &refusal) {
			phase := v1alpha1.PhasePending
			if !obs.pod.missing {
				// Keep observing a preserved pod, including a later terminal state.
				present := obs
				present.codexHostErr = nil
				phase, _ = podPhase(s, present)
			}
			return phase, notReady(refusal.Reason, refusal.Message)
		}
		return v1alpha1.PhasePending, notReady(codexworkbench.TemplatesUnavailable, obs.codexHostErr.Error())
	case privateHistoryProtected(s) && obs.pod.missing && obs.privateHistoryUnknown != nil:
		if s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended && s.DeletionTimestamp.IsZero() {
			return v1alpha1.PhaseSuspended, notReady("PreservationUnknown", obs.privateHistoryUnknown.Error())
		}
		return v1alpha1.PhasePending, notReady("PreservationUnknown", obs.privateHistoryUnknown.Error())
	case privateHistoryProtected(s) && obs.privateHistoryUnknown == nil && taskPolicyOf(s, obs.taskCleanupOn) && executorTerminalRecorded(s.Status.PrivateHistory):
		// DESIGN-061 6: a task Session the clean-up owns says its step.
		phase := v1alpha1.PhaseFailed
		switch {
		case !s.DeletionTimestamp.IsZero():
			phase = v1alpha1.PhasePending
		case s.Status.ArchivedAt != nil && homeExpiryRemovingHome(s):
			phase = v1alpha1.PhaseArchived
		case s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended:
			phase = v1alpha1.PhaseSuspended
		}
		return phase, notReady(taskCleanupText(s, obs))
	case privateHistoryProtected(s) && obs.pod.missing && obs.privateExecutorEnded && !wantsPodGone(s):
		rec := s.Status.PrivateHistory.ExecutorTerminal
		return v1alpha1.PhaseFailed, notReady("ExecutorEnded", fmt.Sprintf("the recorded private executor ended (%s %s) and its Pod is gone; its HOME is kept and no replacement starts", rec.Phase, rec.Reason))
	case privateHistoryProtected(s) && obs.pod.missing && s.DeletionTimestamp.IsZero() && s.Status.ArchivedAt != nil && homeExpiryRemovingHome(s):
		// DESIGN-025 6.5: a suspended private Session whose HOME expiry
		// recorded Deleting is archived (D-62) until it is reaped.
		if e := s.Status.PrivateHistory.Expiry; e.Archive == nil {
			// A task Session's clean-up keeps a bundle, not an archive
			// (DESIGN-061).
			return v1alpha1.PhaseArchived, notReady("Archived", fmt.Sprintf("the task clean-up deletes the HOME %s and keeps %s; the session is not resumed (DESIGN-061)",
				HomeClaimName(s.Name), keptName(s, e)))
		}
		return v1alpha1.PhaseArchived, notReady("Archived", fmt.Sprintf("the HOME expiry archived the history as %s and deletes the HOME %s; an archived session is not resumed: read its history with agent-run history (DESIGN-025)",
			s.Status.PrivateHistory.Expiry.Archive.Entry, HomeClaimName(s.Name)))
	case privateHistoryProtected(s) && obs.pod.missing && s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended && s.DeletionTimestamp.IsZero() &&
		s.Status.PrivateHistory.TaskTerminal != nil && executorTerminalRecorded(s.Status.PrivateHistory):
		return v1alpha1.PhaseSuspended, notReady("TaskPodReclaimed", "terminal task compute is absent with confirmed stop proof; original HOME, history and outcome remain retained")
	case privateHistoryProtected(s) && wantsPodGone(s):
		// DESIGN-025 25: ExecutorEnded when the terminal record proves the
		// agent stopped, RetentionPending and why when nothing proves it yet.
		phase := v1alpha1.PhasePending
		if s.DeletionTimestamp.IsZero() {
			phase = v1alpha1.PhaseSuspended
		}
		return phase, notReady(privateRetention(s, obs))
	case obs.pod.foreign != "":
		return v1alpha1.PhasePending, notReady("NameTaken", fmt.Sprintf("a pod named %s exists and its controller is %s, not this session; the operator leaves it alone", s.Name, obs.pod.foreign))
	case obs.claim.foreign != "":
		return v1alpha1.PhasePending, notReady("NameTaken", fmt.Sprintf("a volume named %s exists and its controller is %s, not this session; the operator leaves it alone", HomeClaimName(s.Name), obs.claim.foreign))
	case obs.pod.missing && !s.DeletionTimestamp.IsZero() && (obs.archived || (rescued(s) && volumeTerminating(obs))):
		return v1alpha1.PhaseArchived, notReady("Archived", fmt.Sprintf("the volume %s was deleted after the rescue %s; the session goes once the volume is gone", HomeClaimName(s.Name), s.Status.Rescue.Stamp))
	case obs.pod.missing && s.DeletionTimestamp.IsZero() && (s.Status.ArchivedAt != nil || obs.archived || (volumeTerminating(obs) && s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended && rescued(s))):
		if obs.claim.missing && s.HasResizeHomeRecord() {
			return v1alpha1.PhaseArchived, notReady("Archived", fmt.Sprintf("the recorded HOME claim %s is gone. Restore the session from its rescue bundle (D-62)", HomeClaimName(s.Name)))
		}
		stamp := ""
		if s.Status.Rescue != nil {
			stamp = s.Status.Rescue.Stamp
		}
		return v1alpha1.PhaseArchived, notReady("Archived", fmt.Sprintf("the archive timer deleted the volume %s after the rescue %s; an archived session is not resumed, because a new volume would start its task again: restore it from its bundle instead (D-62)", HomeClaimName(s.Name), stamp))
	case obs.pod.missing && errors.Is(obs.buildErr, ErrResizeHomeMissing):
		phase := v1alpha1.PhasePending
		if s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended {
			phase = v1alpha1.PhaseSuspended
		}
		return phase, notReady("OriginalHomeUnavailable", MissingResizeHomeMessage(s))
	case obs.pod.missing && s.Spec.OperatingMode == v1alpha1.OperatingModeSuspended:
		return v1alpha1.PhaseSuspended, notReady("Suspended", "the session is suspended; its volume is kept")
	case obs.pod.missing && !s.DeletionTimestamp.IsZero():
		return v1alpha1.PhasePending, notReady("Deleting", "the session is being deleted and has no pod")
	case obs.pod.missing && volumeTerminating(obs):
		return v1alpha1.PhasePending, notReady("VolumeTerminating", fmt.Sprintf("the volume %s is being deleted, so no pod starts on it", HomeClaimName(s.Name)))
	case obs.pod.missing && obs.templatesErr != nil:
		return v1alpha1.PhasePending, notReady("TemplatesInvalid", obs.templatesErr.Error())
	case obs.pod.missing && errors.As(obs.buildErr, new(sessionInvalidError)):
		return v1alpha1.PhaseFailed, notReady("SessionInvalid", obs.buildErr.Error())
	case obs.pod.missing && errors.Is(obs.buildErr, ErrResizeHomeUnavailable):
		return v1alpha1.PhasePending, notReady("OriginalHomeUnavailable", obs.buildErr.Error())
	case obs.pod.missing && obs.buildErr != nil:
		return v1alpha1.PhasePending, notReady("PodSpecInvalid", obs.buildErr.Error())
	case obs.pod.missing:
		return v1alpha1.PhasePending, notReady("Creating", "creating the pod")
	case isHoldPod(pod):
		// The 4.1 edge "Failed → Suspended: rescue what is on the volume": no
		// agent runs, and the pod holds the volume for its rescue (D-55).
		return v1alpha1.PhaseSuspended, codexStopHoldDetail(s, pod)
	case !pod.DeletionTimestamp.IsZero():
		return v1alpha1.PhasePending, notReady("PodTerminating", "the pod is terminating; a new one starts on the same volume once it is gone")
	case pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded:
		reason := pod.Status.Reason
		if reason == "" {
			reason = string(pod.Status.Phase)
		}
		return v1alpha1.PhaseFailed, notReady("PodEnded", fmt.Sprintf("the pod ended (%s): %s; its volume is kept", reason, pod.Status.Message))
	case pod.Status.Phase == corev1.PodRunning && podReady(pod) && (drainEligible(s, pod, templateRevision(obs)) || drainStopRecorded(s, pod)):
		return v1alpha1.PhaseDraining, metav1.Condition{Status: metav1.ConditionTrue, Reason: "PodReady",
			Message: "the pod is Ready on " + pod.Spec.NodeName + " and idle on an older template revision, so it drains (DESIGN-001 5.2)"}
	case pod.Status.Phase == corev1.PodRunning && podReady(pod):
		return v1alpha1.PhaseRunning, metav1.Condition{Status: metav1.ConditionTrue, Reason: "PodReady", Message: "the pod is Ready on " + pod.Spec.NodeName}
	default:
		reason, msg := pendingReason(pod)
		return v1alpha1.PhasePending, notReady(reason, msg)
	}
}

func podReady(p *corev1.Pod) bool {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// pendingReason is the scheduler's reason when the pod is not placed (D-21),
// else the first container's waiting reason.
func pendingReason(p *corev1.Pod) (string, string) {
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			reason := c.Reason
			if reason == "" {
				reason = "Unschedulable"
			}
			return reason, c.Message
		}
	}
	if p.Spec.NodeName == "" {
		return "Scheduling", "waiting for the scheduler to place the pod"
	}
	for _, cs := range append(append([]corev1.ContainerStatus{}, p.Status.InitContainerStatuses...), p.Status.ContainerStatuses...) {
		if w := cs.State.Waiting; w != nil {
			msg := w.Reason
			if w.Message != "" {
				msg += ": " + w.Message
			}
			return w.Reason, msg
		}
		if t := cs.State.Terminated; t != nil {
			return "ContainerTerminated", fmt.Sprintf("container %s exited %d (%s); the kubelet restarts it", cs.Name, t.ExitCode, t.Reason)
		}
	}
	return "Starting", "the pod is placed on " + p.Spec.NodeName + " and starting"
}
