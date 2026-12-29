// Package apiserver is the operator's /v1 API (DESIGN-001 3.4, D-46): HTTPS
// with a cert-manager certificate, JSON, every call authenticated by a
// TokenReview for the audience dev-env-operator (D-05) and authorized by the
// caller's class (Policy). It serves:
//
//	POST   /v1/sessions                    create a task session
//	GET    /v1/sessions                    list, with filters
//	GET    /v1/sessions/{name}             one session
//	DELETE /v1/sessions/{name}             reap: rescue, suspend, archive (D-45)
//	POST   /v1/sessions/{name}/heartbeat   agentd's status (D-41), the session's own pod only
//	POST   /v1/sessions/{name}/threads     start one Codex thread on that host (DESIGN-057 10), by exec;
//	PUT    /v1/sessions/{name}/threads/{thread}/title   rename one Codex thread on that host by exact ID;
//	                                       a session only on a host of its own profile or below it
//	POST   /v1/codex-hosts/select          choose a paired Codex host (DESIGN-063); off unless CodexHosts is set
//	POST   /v1/codex-hosts/release         clear this caller's lease on that host; off with select
//	GET    /v1/fleet                       what runs and waits, and on which revision
//	/v1/scheduled-work[/{name}[/cancel|/approve|/retry]]  scheduled agent work (DESIGN-054); off unless ScheduledWork is set
//	POST   /v1/asks                        create an ask (session); off unless Asks is set
//	GET    /v1/asks                        the caller's asks (?mine=true)
//	GET    /v1/asks/{id}                   the caller's ask
//	POST   /v1/asks/{id}/withdraw          withdraw an open ask
//	GET    /v1/portal/asks                 portal list (?state=open|all)
//	GET    /v1/portal/asks/{id}            portal read, any state
//	POST   /v1/portal/asks/{id}/answer     portal answer; v1 writes no inbox message
//	POST   /v1/grants                      request an access grant, sessions only (D-56)
//	GET    /v1/grants                      list, with filters
//	GET    /v1/grants/{name}               one grant
//	DELETE /v1/grants/{name}               release: set spec.release for the broker
//	POST   /v1/grants/{name}/attestation  (default off) the requesting session's claim that the user or a coordinator approved the grant; not verified human identity
//	POST   /v1/grants/{name}/decision     (default off) an allowlisted delegate's decision on another agent's grant (DESIGN-042 6.2); not a human decision
//	GET    /v1/history                     archived provider history of one project (DESIGN-025 8)
//	GET    /v1/history/{session}           one archived history's manifest, in pages
//	GET    /v1/history/{session}/file      one page of one archived file
//	GET    /v1/keeper-login/{provider}     the keeper's login state and expiry, workbench only (NB-01)
//	POST   /v1/keeper-login/{provider}/url   open a login ceremony: the sign-in link, to the workbench only
//	POST   /v1/keeper-login/{provider}/code  the one-time code (Claude), or wait for the device flow (Codex)
//	DELETE /v1/keeper-login/{provider}     abandon the open ceremony
//
// The API writes AgentSession objects and their status, and AccessGrant specs
// (never their status: the broker decides a grant); it never touches a pod or a
// volume. Agents have no write on AgentSessions (DESIGN-001 6.11), so every
// session they start comes through here, where its parent is taken from the
// token. Every replica serves the API; only the leader reconciles.
package apiserver

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/asks"
	"github.com/thaynes43/dev-env/internal/broker"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/contextpublication"
	"github.com/thaynes43/dev-env/internal/homeguard"
	"github.com/thaynes43/dev-env/internal/inbox"
	"github.com/thaynes43/dev-env/internal/modelgate"
	"github.com/thaynes43/dev-env/internal/projectcanary"
	"github.com/thaynes43/dev-env/internal/sessiondirectory"
	"github.com/thaynes43/dev-env/internal/shelf"
	"github.com/thaynes43/dev-env/internal/taskbudget"
	"github.com/thaynes43/dev-env/internal/taskclaim"
	"github.com/thaynes43/dev-env/internal/templates"
)

// Server holds the API's handlers and what they read and write.
type Server struct {
	SessionPublisher sessionPublisher
	// CodexWorkbenchHosts is always enforced; an empty name permits none.
	CodexWorkbenchHosts codexworkbench.Policy
	// TitleRename names the sessions whose heartbeat answers carry a title.
	// The zero value names none: those heartbeats stay the empty 204 of main,
	// so agentd types nothing. The title route itself stays on.
	TitleRename  TitleRename
	OriginalHome *homeguard.Binding // nil leaves original-HOME admission off
	// ResizeTemplates reads ceilings live when admitting a resize.
	ResizeTemplates func(context.Context) (*templates.Templates, error)
	// PortalConversationTargets is an explicit Session UID to name read scope; nil disables it.
	PortalConversationTargets map[string]string
	// PortalMessageTargets is an explicit session-name to immutable UID action scope. Nil disables the command endpoint.
	PortalMessageTargets map[string]string
	// PortalLaunchRepos is the set of repositories the portal may launch a
	// constrained session in. Nil or empty disables the launch endpoint.
	PortalLaunchRepos map[string]struct{}
	// PortalConversationUsage adds each interactive session's measured
	// conversation usage to the portal reader's activity view. Default off: an
	// older portal's strict decoder refuses the extra key, so the operator sends
	// it only after the portal that reads it is rolled.
	PortalConversationUsage bool
	// PortalLaunchProfile is the templates profile every launched session runs
	// on. The request cannot choose it. Empty makes the launch route refuse.
	PortalLaunchProfile string
	// Reminders turns on /v1/reminders (DESIGN-032); nil leaves the routes off.
	Reminders *ReminderConfig
	// ScheduledWork turns on /v1/scheduled-work (DESIGN-054 S5; the
	// --enable-scheduled-work-api flag sets it); nil leaves every route off (404).
	ScheduledWork *ScheduledWorkConfig
	// PortalLaunchMaxUnfinished caps the unfinished sessions whose parent starts
	// with "portal/". Zero or less means the default.
	PortalLaunchMaxUnfinished int
	SessionDirectory          *sessiondirectory.KubeStore
	SessionDirectoryProjects  []string
	MetadataDiscoveryProjects []string
	DirectoryContexts         *contextpublication.KubeStore
	// Separate payload scope; neither legacy reads nor TaskClaim metadata grants it.
	PublishedContexts            *contextpublication.KubeStore
	ContextReadProjects          []string
	Inbox                        *inbox.KubeStore
	InboxProjects                []string
	InboxCoordinatorReadProjects []string
	// InboxQuestions accepts ask and reply publications (DESIGN-014,
	// 2026-10-31). Default off: enable it only after the InboxMessage CRD with
	// kind and inReplyTo is installed.
	InboxQuestions bool
	// ParentNotes enables the session-parent note routes. Default off: the
	// routes answer 503 to an authenticated caller and store nothing.
	ParentNotes bool
	// parentWaits counts held waits on this Server. Each API replica has its own.
	parentWaits      parentWaitSlots
	confinedRequests confinedRequestLimiter
	// Every API replica mounts the same operator-only TLS key.
	ConfinedPageTLSKeyFile string
	confinedPageCursors    confinedPageCursors
	ModelGate              ModelGateConfig
	// Tests can stub provider readiness. Production uses ModelGate.
	ConfinedModelReady func(context.Context, v1alpha1.AgentKind) bool
	// Tests may expire the held wait without sleeping. Connection deadlines
	// still use holdResponse's wall clock.
	parentWaitTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// parentRefusalWait blocks until the fixed refusal time. Nil uses the wall
	// clock. Tests release it without sleeping; the time is still the one the
	// handler chose when the wait started.
	parentRefusalWait func(ctx context.Context, at time.Time)
	// PortalQuestionAudit serves GET /v1/portal/question-audit, a metadata-only
	// page of question and reply records for one explicit project and one live
	// session name and UID. Plain messages on the store page are omitted.
	// Default off. It does not admit the portal reader to /v1/inbox, and an
	// empty PortalQuestionProjects list leaves the route unregistered.
	// Source wiring is not a deployed permission.
	PortalQuestionAudit    bool
	PortalQuestionProjects []string
	// Nil leaves immutable coordination routes disabled. This store always reads Live.
	TaskClaims            *taskclaim.KubeStore
	TaskClaimReadProjects []string
	// PortalTaskClaims serves GET /v1/portal/task-claims (DESIGN-045); default off.
	PortalTaskClaims PortalTaskClaimsConfig
	// Nil keeps the first durable ledger unit inactive. Runtime activation also
	// needs protected storage, independently validated receipts and owned stop.
	TaskBudgets         *taskbudget.Service
	AssignedTaskBudgets map[string]string // configured HostID -> logical TaskUID
	NativeOwnerControl  NativeOwnerControl
	// Projects is a concrete uncached named ConfigMap binding, never a caller-supplied resolver.
	Projects *CatalogBinding
	// PrivateProjectTasks admits new catalog tasks into private repositories.
	// It is independent of the provider and shared-workspace feature gates.
	PrivatePilot        *projectcanary.PilotPolicy
	PrivateProjectTasks bool
	ManagedCodexTasks   bool
	CodexRCEnabled      bool
	CodexRCTarget       *apiv1.CodexRCTarget
	// CodexHosts serves POST /v1/codex-hosts/select and /release (DESIGN-063
	// slice 2). Nil leaves both unregistered.
	CodexHosts            *CodexHostConfig
	ManagedChildDecisions bool
	// Empty keeps new ordinary coordinator-instruction receiver admission off.
	CoordinatorInstructionAgentImage string
	// Canaries remain independent of ordinary private task admission. Nil is off.
	PrivateProjectCanaries  *projectcanary.Policy
	PrivateHistoryRetention bool
	RetainedCommonRules     bool
	PrivateCanaryTemplates  types.NamespacedName
	// Client reads from the manager's cache and writes to the API server.
	Client client.Client
	// Live reads straight from the API server (the manager's APIReader). A
	// create checks idempotency keys and running children with it, because the
	// cache can lag a create made a moment before.
	Live client.Reader
	// Auth authenticates bearer tokens.
	Auth Authenticator
	// Exec runs agentd's commands in a session's pod, for the log and message
	// routes (D-08, D-65). Nil answers those routes with 503.
	Exec PodExecutor
	// ThreadTitles enables the native thread rename route and titled starts.
	ThreadTitles bool
	// Policy names the callers the API serves.
	Policy Policy
	// Shelf lists the rescues on the shared volume, for GET /v1/rescues and a
	// restore (D-67). Nil answers both with 503.
	Shelf RescueShelf
	// HistoryReads turns the archived-history routes on (DESIGN-025 8,
	// --enable-history-archive-reads). Off, every history route answers 404,
	// as if no history existed.
	HistoryReads bool
	// History reads the shelf's history archive; nil answers 503.
	History HistoryArchive
	// ShelfSlots is the replica's limit on archive execs into the shelf
	// (DESIGN-024 section 5), shared with the HOME expiry's relay: every
	// history read takes one. Nil takes none.
	ShelfSlots *shelf.ExecSlots
	// CoordinationArchiveReads enables archived coordination GET fallbacks.
	// It is default-off until separately configured by the operator.
	CoordinationArchiveReads bool
	// CoordinationArchive is the typed, verified shelf transport. Nil leaves
	// an enabled archive read unavailable rather than creating a hidden client.
	CoordinationArchive CoordinationArchiveReader
	// KeeperLogin turns the workbench's keeper login routes on (NB-01): GET
	// /v1/keeper-login/{claude|codex} and the url, code and cancel calls beside
	// it. Nil answers them 503.
	KeeperLogin *KeeperLogin
	// Templates returns the current templates, or why they are unusable. Nil
	// skips the profile check and leaves the fleet's revision unknown.
	Templates func(context.Context) (*templates.Templates, error)
	// Log gets one line per request: never a token or a body.
	Log logr.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// SummonClock is the clock a summoning create's deadline is measured on,
	// and the context that carries it (DESIGN-064 5.9): the create runs under
	// one context, done summonCreateDeadline after the monotonic reading of
	// the ledger write before it. Nil is the process's own: time.Now, whose
	// monotonic reading the deadline keeps, and context.WithDeadline. Tests
	// set it.
	SummonClock SummonClock
	// SummonBoundary draws the 16 hex characters that fence a summon brief.
	// Nil draws them from crypto/rand. Tests set it so a render is fixed.
	SummonBoundary func() (string, error)
	// SummonCreateKinds are the session kinds a summoning caller may create,
	// from --summon-create-kinds (DESIGN-064 5.9, the correction of
	// 2026-11-12). A summoning create of any other kind is refused with 403
	// after the request's own checks and before anything is read back,
	// charged or created. The agentd transport bound is checked before it, on
	// the longest name the create may take (OP778, ruling D4), so a request
	// that fails that bound gets its own 422 whatever the switch says. Empty,
	// the default, refuses every summoning create;
	// the front door's and every other caller's creates are not affected.
	SummonCreateKinds []v1alpha1.SummonKind
	// SummonedLanes is the operator's --enable-summoned-lanes (DESIGN-064 5.9
	// and 6.7, OP777 and OP778): the same option that lets the leader admit.
	// On, a summoning create past its pool is created Queued (201) and the
	// leader admits it, and the caller's queues (limits.queued, and
	// limits.queuedUrgent per pool) are counted inside the create ledger's
	// compare-and-set. Off, a create past its pool is refused with 429, as
	// before, and no queue is counted.
	SummonedLanes bool
	// ChildUsageCapture records accepted direct-child usage on the parent.
	// Default off: no parent read or write and no receipt view.
	ChildUsageCapture bool
	// GrantApprovalURL is the base URL of the broker's approval page; a pending
	// grant's view links to it plus the grant's name. Empty links nothing.
	GrantApprovalURL string
	// GrantAttestation serves POST /v1/grants/{name}/attestation. Default off:
	// the route is not registered and answers 404.
	GrantAttestation bool
	// MaintenanceEnabled is held default off; new routes are absent until enabled.
	MaintenanceEnabled bool
	// GrantDelegates are the delegate ServiceAccounts, "<namespace>/<name>",
	// that may decide other agents' grants on POST /v1/grants/{name}/decision
	// (DESIGN-042 6.2). It must match the broker's --grant-delegates. Empty,
	// the default, leaves the route unregistered (404) and every other route
	// and view as before.
	// S7 is default off; exclusions are explicit reviewed bounds.
	ReservedDecisionClasses    []string
	ReservedExcludedNamespaces []string
	GrantDelegates             []string
	// GrantPolicyDelegates is the default-empty subset allowed exact policy reach.
	GrantPolicyDelegates []string
	LegacyGrantDelegates []broker.LegacyDelegateBinding
	// PolicyNamespace holds delegated GrantPolicies, read through Live before a decision.
	PolicyNamespace string
	// Asks serves /v1/asks and /v1/portal/asks (OpenProject Epic #254). Nil leaves both
	// unregistered. v1 does not write an inbox message when an ask is answered.
	Asks *asks.KubeStore
	// ProviderSourceReports is one fixed current-source slot.
	// Nil, or RouteEnabled false, leaves both methods unregistered.
	// Selection.MaxAge does not register the route.
	ProviderSourceReports *ProviderSourceReports
	// AggregateAllowanceReports serves /v1/provider-allowances.
	// Nil leaves the route unregistered. It is not the Codex current-source slot.
	// PUT is registered only when PublishEnabled is true.
	AggregateAllowanceReports *AggregateAllowanceReports
	// SessionAllowances stores passive allowance readings from heartbeats in
	// dev-env-system/dev-env-session-allowances (DESIGN-059), and the
	// allowance route serves them. Nil, the default, ignores the heartbeat
	// field and leaves the route as it was.
	SessionAllowances *SessionAllowanceStore
	// Raise is DESIGN-066. Nil leaves POST refused. With both flags off, POST
	// is refused, a pending or active record is shown as ignored, and the
	// depth exemption grants nothing. GET and DELETE still run.
	Raise *RaiseConfig
	// raiseIgnored remembers an ignored record's id and reason so the
	// operator logs that pair once.
	raiseIgnored sync.Map
	// raiseLogged remembers a state-change line's record id and state so
	// the operator logs that pair once, from whichever place first sees it.
	raiseLogged sync.Map

	// createMu serialises this replica's creates, so its idempotency,
	// child-count, grant-merge and pending-grant checks see each other's writes.
	createMu sync.Mutex
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// handler serves one route for one method. It returns the status and the body
// to send, or an error, which is a refusal when it is an *apiError and a 500
// otherwise.
type handler func(ctx context.Context, w http.ResponseWriter, r *http.Request, c *caller) (int, any, error)

// route is a path's handlers by method.
type route struct {
	methods map[string]handler
	// identityGuard is an optional, read-free gate before caller resolution.
	identityGuard func(Identity, *http.Request) error
	// quiet logs the route at debug level: heartbeats come every minute.
	quiet       bool
	coordinator bool
	// New private content routes hide authenticated classification refusals.
	inbox     bool
	directory bool
	// history hides a caller that cannot be classified as the archived
	// history's single reads hide everything outside the caller's scope: 404.
	history bool
}

// Handler returns the API's HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := apiServeMux{ServeMux: http.NewServeMux()}
	s.registerRoutes(mux)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, notFound("no route %s %s", r.Method, publicRequestPath(r.URL.Path)))
	})
	return mux.ServeMux
}

// API registrations take protected routes. This keeps the authentication and
// the confined allowlist on every new action, including optional routes.
type protectedRoute struct{ http.Handler }

type routeMux interface {
	Handle(string, protectedRoute)
}

type apiServeMux struct{ *http.ServeMux }

func (m apiServeMux) Handle(pattern string, route protectedRoute) {
	m.ServeMux.Handle(pattern, route)
}

func (s *Server) registerRoutes(mux routeMux) {
	s.registerModelGate(mux)
	if len(s.PortalConversationTargets) > 0 {
		mux.Handle(apiv1.PortalConversationPrefix+"{uid}/conversation", s.serve(route{methods: map[string]handler{http.MethodGet: s.portalConversation}}))
	}
	if len(s.PortalMessageTargets) > 0 {
		mux.Handle(apiv1.PortalSessionMessagesPath, s.serve(route{methods: map[string]handler{http.MethodPost: s.portalMessage}}))
	}
	if len(s.PortalLaunchRepos) > 0 {
		mux.Handle(apiv1.PortalLaunchPath, s.serve(route{methods: map[string]handler{http.MethodPost: s.portalLaunch}}))
	}
	if s.portalQuestionAuditEnabled() {
		mux.Handle(apiv1.PortalQuestionAuditPath, s.serve(route{methods: map[string]handler{http.MethodGet: s.portalQuestionAudit}}))
	}
	s.registerPortalTaskClaims(mux)
	s.registerCodexRC(mux)
	s.registerReminders(mux)
	s.registerScheduledWork(mux)
	s.registerAsks(mux)
	s.registerCodexHosts(mux)
	mux.Handle(apiv1.CanariesPath+"/{id}/result", s.canaryResultRoute())
	mux.Handle(apiv1.SessionDirectoryPath, s.serve(route{directory: true, coordinator: true, methods: map[string]handler{http.MethodGet: s.listDirectory}}))
	mux.Handle(apiv1.SessionDirectoryPath+"/{directory}", s.serve(route{directory: true, coordinator: true, methods: map[string]handler{http.MethodGet: s.getDirectory}}))
	mux.Handle(apiv1.SessionDirectoryPath+"/{directory}/contexts", s.serve(route{directory: true, coordinator: true, methods: map[string]handler{http.MethodGet: s.listDirectoryContexts}}))
	mux.Handle(apiv1.PublishedContextsPath, s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.publishContext, http.MethodGet: s.listPublishedContexts}}))
	mux.Handle(apiv1.PublishedContextsPath+"/{context}", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodGet: s.getPublishedContext}}))
	mux.Handle(apiv1.InboxPath, s.serve(route{inbox: true, coordinator: true, methods: map[string]handler{http.MethodPost: s.publishInbox, http.MethodGet: s.listInbox}}))
	mux.Handle(apiv1.InboxPath+"/{message}", s.serve(route{inbox: true, coordinator: true, methods: map[string]handler{http.MethodGet: s.readInbox}}))
	mux.Handle(apiv1.InboxPath+"/{message}/ack", s.serve(route{inbox: true, coordinator: true, methods: map[string]handler{http.MethodPost: s.ackInbox, http.MethodGet: s.readInboxAck}}))
	s.registerParentNotes(mux)
	mux.Handle(apiv1.SessionsPath+"/{name}/instruction-attempt", s.serve(route{inbox: true, coordinator: true, methods: map[string]handler{http.MethodPost: s.registerInstructionAttempt, http.MethodGet: s.readInstructionAddress}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/instructions", s.serve(route{inbox: true, coordinator: true, methods: map[string]handler{http.MethodPost: s.publishInstruction, http.MethodGet: s.listPendingInstructions}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/instructions/{key}/consume", s.serve(route{inbox: true, coordinator: true, methods: map[string]handler{http.MethodPost: s.consumeInstruction}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/instructions/{key}", s.serve(route{inbox: true, coordinator: true, methods: map[string]handler{http.MethodGet: s.readInstruction}}))
	mux.Handle(apiv1.TaskClaimsPath, s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.createTaskClaim, http.MethodGet: s.listTaskClaims}}))
	mux.Handle(apiv1.TaskClaimsPath+"/{claim}", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodGet: s.getTaskClaim}}))
	mux.Handle(apiv1.TaskBudgetsPath, s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.createTaskBudget}}))
	mux.Handle(apiv1.TaskBudgetsPath+"/{uid}", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodGet: s.getTaskBudget}}))
	mux.Handle(apiv1.TaskBudgetsPath+"/{uid}/admit", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.admitTaskBudget}}))
	mux.Handle(apiv1.TaskBudgetsPath+"/{uid}/observe", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.observeTaskBudget}}))
	mux.Handle(apiv1.TaskBudgetsPath+"/{uid}/events", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.recordTaskBudgetEvent}}))
	mux.Handle(apiv1.TaskBudgetsPath+"/{uid}/continue", s.serve(route{methods: map[string]handler{http.MethodPost: s.continueTaskBudget}}))
	mux.Handle(apiv1.TaskBudgetsPath+"/{uid}/native", s.serve(route{methods: map[string]handler{http.MethodPost: s.nativeControl}}))
	mux.Handle(apiv1.TaskBudgetsPath+"/{uid}/native-consume", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.consumeNativeControl}}))
	mux.Handle(apiv1.TaskBudgetsPath+"/{uid}/extend", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.extendTaskBudget}}))
	mux.Handle(apiv1.PilotPreflightPath, s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.preflightPrivatePilot}}))
	mux.Handle(apiv1.SessionsPath, s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodGet:  s.listSessions,
		http.MethodPost: s.createSession,
	}}))
	mux.Handle(apiv1.SessionsPath+"/{name}", s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodGet:    s.getSession,
		http.MethodDelete: s.reapSession,
	}}))
	mux.Handle(apiv1.SessionPublishPattern, s.serve(route{methods: map[string]handler{http.MethodPost: s.publishSession, http.MethodGet: s.readPublishedPull}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/raise", s.serve(route{coordinator: false, methods: map[string]handler{
		http.MethodGet:    s.getRaise,
		http.MethodPost:   s.postRaise,
		http.MethodDelete: s.deleteRaise,
	}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/log", s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodGet: s.sessionLog,
	}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/messages", s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodPost: s.sendMessage,
	}}))
	// Narrower than messages (threads.go): no coordinator, since thread-start
	// takes no target fences, and a session reaches only a host of its own
	// profile or one below it, since a handoff is an always-allow first instruction.
	mux.Handle(apiv1.SessionsPath+"/{name}/threads", s.serve(route{methods: map[string]handler{
		http.MethodPost: s.startThread,
	}}))
	if s.ThreadTitles {
		mux.Handle(apiv1.SessionsPath+"/{name}/threads/{thread}/title", s.serve(route{methods: map[string]handler{
			http.MethodPut: s.renameThreadTitle,
		}}))
	}
	mux.Handle(apiv1.SessionsPath+"/{name}/decision", s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodGet:  s.readChildDecision,
		http.MethodPost: s.answerChildDecision,
	}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/suspend", s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodPost: s.suspendSession,
	}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/resume", s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodPost: s.resumeSession,
	}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/resize", s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodPost: s.resizeSession,
	}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/title", s.serve(route{coordinator: true, methods: map[string]handler{
		http.MethodPut: s.setTitle,
	}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/decision-authority", s.serve(route{methods: map[string]handler{http.MethodGet: s.ownDecisionAuthority}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/outcome", s.serve(route{methods: map[string]handler{http.MethodPost: s.reportOutcome}}))
	mux.Handle(apiv1.SessionsPath+"/{name}/heartbeat", s.serve(route{quiet: true, methods: map[string]handler{
		http.MethodPost: s.heartbeat,
	}}))
	mux.Handle(apiv1.GrantsPath, s.serve(route{methods: map[string]handler{
		http.MethodGet:  s.listGrants,
		http.MethodPost: s.createGrant,
	}}))
	// With delegates configured, a listed coordinator host may read the one
	// grant it decides (getGrant checks the list); it never releases one.
	mux.Handle(apiv1.GrantsPath+"/{name}", s.serve(route{coordinator: len(s.GrantDelegates) > 0, methods: map[string]handler{
		http.MethodGet:    s.getGrant,
		http.MethodDelete: s.releaseGrant,
	}}))
	if slices.Contains(s.ReservedDecisionClasses, "rd4-hardware") {
		mux.Handle(apiv1.GrantsPath+"/{name}/hardware-intent", s.serve(route{methods: map[string]handler{http.MethodPost: s.hardwareIntent}}))
	}
	if s.MaintenanceEnabled {
		mux.Handle(apiv1.GrantsPath+"/{name}/maintenance-decision", s.serve(route{methods: map[string]handler{http.MethodPost: s.decideMaintenance}}))
		mux.Handle(apiv1.GrantsPath+"/{name}/maintenance-exec", s.serve(route{methods: map[string]handler{http.MethodPost: s.execMaintenance}}))
	}
	if s.GrantAttestation {
		mux.Handle(apiv1.GrantsPath+"/{name}/attestation", s.serve(route{methods: map[string]handler{http.MethodPost: s.attestGrant}}))
	}
	if len(s.GrantDelegates) > 0 {
		// A configured coordinator host is one delegate form, so the route
		// admits coordinator callers; the handler admits listed delegates only.
		mux.Handle(apiv1.GrantsPath+"/{name}/decision", s.serve(route{coordinator: true, methods: map[string]handler{http.MethodPost: s.decideGrant}}))
	}
	mux.Handle(apiv1.ActivitiesPath, s.serve(route{methods: map[string]handler{
		http.MethodGet:  s.listActivities,
		http.MethodPost: s.declareActivity,
	}}))
	mux.Handle(apiv1.ActivitiesPath+"/{name}", s.serve(route{methods: map[string]handler{
		http.MethodDelete: s.endActivity,
	}}))
	mux.Handle(apiv1.RescuesPath, s.serve(route{methods: map[string]handler{
		http.MethodGet: s.listRescues,
	}}))
	mux.Handle(apiv1.HistoryPath, s.serve(route{coordinator: true, identityGuard: s.historyRoutesOn, methods: map[string]handler{http.MethodGet: s.listHistory}}))
	mux.Handle(apiv1.HistoryPath+"/{session}", s.serve(route{coordinator: true, history: true, identityGuard: s.historyRoutesOn, methods: map[string]handler{http.MethodGet: s.getHistory}}))
	mux.Handle(apiv1.HistoryPath+"/{session}/file", s.serve(route{coordinator: true, history: true, identityGuard: s.historyRoutesOn, methods: map[string]handler{http.MethodGet: s.readHistoryFile}}))
	// The keeper login (NB-01): the workbench only, checked in each handler.
	mux.Handle(apiv1.KeeperLoginPath+"/{provider}", s.serve(route{methods: map[string]handler{
		http.MethodGet:    s.keeperLoginStatus,
		http.MethodDelete: s.keeperLoginCancel,
	}}))
	mux.Handle(apiv1.KeeperLoginPath+"/{provider}/url", s.serve(route{methods: map[string]handler{http.MethodPost: s.keeperLoginURL}}))
	mux.Handle(apiv1.KeeperLoginPath+"/{provider}/code", s.serve(route{methods: map[string]handler{http.MethodPost: s.keeperLoginCode}}))
	mux.Handle(apiv1.LaunchPreflightPath, s.serve(route{methods: map[string]handler{
		http.MethodGet: s.launchPreflight,
	}}))
	mux.Handle(apiv1.FleetPath, s.serve(route{methods: map[string]handler{
		http.MethodGet: s.fleet,
	}}))
	if s.ProviderSourceReports.RouteEnabled() {
		mux.Handle(ProviderSourceReportPath, s.serve(route{methods: map[string]handler{
			http.MethodGet: s.ProviderSourceReports.Handle,
			http.MethodPut: s.ProviderSourceReports.Handle,
		}}))
	}
	if s.AggregateAllowanceReports.RouteEnabled() {
		methods := map[string]handler{http.MethodGet: s.AggregateAllowanceReports.Handle}
		if s.AggregateAllowanceReports.PublishEnabled() {
			methods[http.MethodPut] = s.AggregateAllowanceReports.Handle
		}
		mux.Handle(ProviderAllowanceReportsPath, s.serve(route{methods: methods}))
	}

}

// serve authenticates, classifies and dispatches a request, writes the answer
// and logs one line.
func (s *Server) serve(rt route) protectedRoute {
	allowed := make([]string, 0, len(rt.methods))
	for m := range rt.methods {
		allowed = append(allowed, m)
	}
	slices.Sort(allowed)
	allow := strings.Join(allowed, ", ")
	return protectedRoute{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r = r.WithContext(withCodexHostAdmission(r.Context()))
		start := s.now()
		var c *caller
		var duetStart bool
		status, err := func() (int, error) {
			h, ok := rt.methods[r.Method]
			if !ok {
				w.Header().Set("Allow", allow)
				return http.StatusMethodNotAllowed, newError(http.StatusMethodNotAllowed, apiv1.CodeMethodNotAllowed, "%s takes %s", publicRequestPath(r.URL.Path), allow)
			}
			tok, err := bearerToken(r)
			if err != nil {
				return 0, err
			}
			id, err := s.Auth.Authenticate(r.Context(), tok)
			if err != nil {
				return 0, err
			}
			create := r.Method == http.MethodPost && r.Pattern == apiv1.SessionsPath
			duetStart = create && id.serviceAccountRef() == duetAccount
			if rt.identityGuard != nil {
				if err := rt.identityGuard(id, r); err != nil {
					return 0, err
				}
			}
			// The reserved account keeps only its own stop route when its
			// policy is removed. Stopping must never depend on admission.
			if id.serviceAccountRef() == duetAccount && r.Method == http.MethodPost && r.Pattern == apiv1.SessionsPath+"/{name}/suspend" {
				c = &caller{kind: kindPolicy, identity: id, parent: duetAccount}
			} else if c, err = s.resolveCaller(r.Context(), id); err != nil {
				if rt.directory {
					return 0, directoryHidden()
				}
				var refusal *apiError
				if rt.inbox && errors.As(err, &refusal) && (refusal.status == http.StatusForbidden || refusal.status == http.StatusNotFound) {
					return 0, inboxHidden()
				}
				if rt.history && errors.As(err, &refusal) && (refusal.status == http.StatusForbidden || refusal.status == http.StatusNotFound) {
					return 0, historyHidden()
				}
				return 0, err
			}
			if c.kind == kindModelGate && r.Pattern != modelgate.OperatorPath {
				return 0, forbidden("the model gate has no other operator access")
			}
			duetStart = duetStart || create && c.kind == kindConfined
			if create {
				if err := s.limitConfinedRequest(w, c, r); err != nil {
					return 0, err
				}
			}
			if err := confinedCallerAllowed(c, r); err != nil {
				return 0, err
			}
			if !create {
				if err := s.limitConfinedRequest(w, c, r); err != nil {
					return 0, err
				}
			}
			if err := coordinatorAllowed(c, rt.coordinator); err != nil {
				return 0, err
			}
			if err := policyCallerAllowed(c, r); err != nil {
				return 0, err
			}
			if err := summonCallerAllowed(c, r); err != nil {
				return 0, err
			}
			if c.kind == kindPortalReader {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == apiv1.SessionsPath:
				case r.PathValue("name") != "" && r.URL.Path == apiv1.SessionRaisePath(r.PathValue("name")):
					// The raise handler returns the section 6.7 sentence.
				case len(s.PortalMessageTargets) > 0 && r.Method == http.MethodPost && r.URL.Path == apiv1.PortalSessionMessagesPath:
				case len(s.PortalLaunchRepos) > 0 && r.Method == http.MethodPost && r.URL.Path == apiv1.PortalLaunchPath:
				case len(s.PortalConversationTargets) > 0 && r.Method == http.MethodGet && r.URL.Path == apiv1.PortalConversationPrefix+r.PathValue("uid")+"/conversation":
				case s.portalAskRoute(r):
				case PortalProviderSourceGET(s.ProviderSourceReports.RouteEnabled(), r.Method, r.URL.Path):
				case PortalAggregateAllowanceGET(s.AggregateAllowanceReports.RouteEnabled(), r.Method, r.URL.Path):
				case s.portalQuestionAuditEnabled() && r.Method == http.MethodGet && r.URL.Path == apiv1.PortalQuestionAuditPath:
				case s.portalTaskClaimsRoute(r):
				default:
					return 0, forbidden("the portal reader may only list session summaries")
				}
			}
			status, body, err := h(r.Context(), w, r, c)
			if err != nil {
				return 0, err
			}
			if !providerAttribution(r) {
				body = legacyUsageShape(body)
			}
			if c.kind != kindPolicy && r.Header.Get(apiv1.CallerPolicyLimitsHeader) != apiv1.CallerPolicyLimitsV1 {
				body = withoutCallerWorkerCap(body)
			}
			if r.Header.Get(apiv1.TaskOutcomeHeader) != apiv1.TaskOutcomeV1 {
				body = withoutTaskOutcome(body)
			}
			if r.Header.Get(apiv1.TaskBudgetStallHeader) != apiv1.TaskBudgetStallV1 {
				body = withoutTaskBudgetStall(body)
			}
			if body == nil {
				w.WriteHeader(status)
			} else {
				writeJSON(w, status, body)
			}
			return status, nil
		}()
		if err != nil {
			var ae *apiError
			if !errors.As(err, &ae) {
				s.Log.Error(err, "request failed", "method", r.Method, "path", coordinatorLogPath(r, c))
				ae = internal("the operator failed this request; its log has the cause")
			}
			if duetStart {
				switch ae.body.Reason {
				case apiv1.ReasonStartNotCharged, apiv1.ReasonStartCharged, apiv1.ReasonStartUnknown:
				default:
					ae = withStartReason(ae, apiv1.ReasonStartNotCharged)
				}
			}
			status = ae.status
			writeError(w, ae)
		}
		who := "unauthenticated"
		if c != nil {
			who = c.String()
		}
		lg := s.Log
		if rt.quiet && err == nil {
			lg = lg.V(1)
		}
		lg.Info("request", "method", r.Method, "path", coordinatorLogPath(r, c), "status", status, "caller", who,
			"durationMs", s.now().Sub(start).Milliseconds())
	})}
}

// TemplatesFrom returns a Templates function that reads the templates ConfigMap
// through c (the manager's cache) and parses it.
func TemplatesFrom(c client.Reader, key types.NamespacedName) func(context.Context) (*templates.Templates, error) {
	return func(ctx context.Context) (*templates.Templates, error) {
		var cm corev1.ConfigMap
		if err := c.Get(ctx, key, &cm); err != nil {
			return nil, fmt.Errorf("templates %s: %w", key, err)
		}
		return templates.Parse(cm.Data)
	}
}

// Runner serves the API over HTTPS as a manager runnable on every replica
// (NeedLeaderElection is false). The certificate is cert-manager's, mounted from
// its Secret as tls.crt and tls.key; a renewal is picked up without a restart.
type Runner struct {
	// Addr is the listen address, for example :8443 (DESIGN-001 8.4).
	Addr string
	// CertDir holds tls.crt and tls.key.
	CertDir string
	// Handler is the Server's Handler.
	Handler http.Handler
	// ErrorLog gets the HTTP server's own errors, such as a failed handshake.
	ErrorLog *log.Logger

	ready atomic.Bool
	bound atomic.Value // string: the bound address, once listening
}

// NeedLeaderElection is false: every replica serves the API.
func (r *Runner) NeedLeaderElection() bool { return false }

// ReadyCheck is a readyz check: ready once the API listens.
func (r *Runner) ReadyCheck(_ *http.Request) error {
	if !r.ready.Load() {
		return errors.New("the /v1 API is not listening yet")
	}
	return nil
}

// boundAddr is the address the API listens on, once it does.
func (r *Runner) boundAddr() string {
	if v, ok := r.bound.Load().(string); ok {
		return v
	}
	return ""
}

// Start serves until ctx ends, then drains the existing eighteen-second owner
// HTTP envelope (including preflight) plus one second for its response. A certificate
// watcher that fails stops the API with its error, so the pod restarts rather
// than serve a certificate that no longer renews.
func (r *Runner) Start(ctx context.Context) error {
	cw, err := certwatcher.New(filepath.Join(r.CertDir, "tls.crt"), filepath.Join(r.CertDir, "tls.key"))
	if err != nil {
		return fmt.Errorf("the /v1 API's certificate: %w", err)
	}
	ln, err := net.Listen("tcp", r.Addr)
	if err != nil {
		return fmt.Errorf("the /v1 API: %w", err)
	}
	srv := &http.Server{
		Handler: r.Handler,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS13,
			GetCertificate: cw.GetCertificate,
		},
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    64 << 10,
		ErrorLog:          r.ErrorLog,
		// Requests do not inherit ctx: at shutdown, Shutdown lets the ones in
		// flight finish rather than cancel them halfway through a write.
	}

	wctx, stopWatch := context.WithCancel(ctx)
	defer stopWatch()
	watchErr := make(chan error, 1)
	go func() { watchErr <- cw.Start(wctx) }()

	var failure error
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-ctx.Done():
		case err := <-watchErr:
			if err == nil {
				err = errors.New("stopped")
			}
			failure = fmt.Errorf("the /v1 API's certificate watcher: %w", err)
		}
		r.ready.Store(false)
		sctx, cancel := context.WithTimeout(context.Background(), apiv1.NativeControlRequestTimeout+3*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	r.bound.Store(ln.Addr().String())
	r.ready.Store(true)
	err = srv.ServeTLS(ln, "", "")
	if !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-done
	return failure
}
