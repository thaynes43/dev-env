// Command dev-env-operator is the dev-env v2 control plane (DESIGN-001 3.1): it
// serves the /v1 API and reconciles AgentSession resources into pods and volumes.
// The access broker is a second mode of this binary (`dev-env-operator broker`,
// DESIGN-001 6.12), deployed as its own Deployment with its own ServiceAccount.
//
// Built so far: the AgentSession reconciler (plan 01 step 2), which creates each
// session's pod and volume from dev-env-templates, rescues a pod by exec before a
// suspend deletes it and archives a reaped session's volume after a verified
// rescue (plan 01 step 5, D-51), and the /v1 API (plan 01 step 3,
// internal/apiserver, D-46), which every replica serves on :8443, with its grant
// routes (plan 07 step 2, D-56). The broker mode (broker.go, internal/broker,
// D-61) decides, makes and revokes kube and break-glass grants (plan 07 step 3)
// and egress grants (step 5, D-64), whose expiry also has an operator backstop.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	coord "github.com/thaynes43/dev-env/api/coordination/v1alpha1"
	"github.com/thaynes43/dev-env/api/v1alpha1"
	"github.com/thaynes43/dev-env/internal/activity"
	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/allowancecollector"
	"github.com/thaynes43/dev-env/internal/apiserver"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/approvalpush"
	"github.com/thaynes43/dev-env/internal/asks"
	"github.com/thaynes43/dev-env/internal/broker"
	"github.com/thaynes43/dev-env/internal/codexhostpool"
	"github.com/thaynes43/dev-env/internal/codexworkbench"
	"github.com/thaynes43/dev-env/internal/contextpublication"
	"github.com/thaynes43/dev-env/internal/controller"
	"github.com/thaynes43/dev-env/internal/coordretention"
	"github.com/thaynes43/dev-env/internal/grantattest"
	"github.com/thaynes43/dev-env/internal/grantexpiry"
	"github.com/thaynes43/dev-env/internal/homeguard"
	"github.com/thaynes43/dev-env/internal/inbox"
	"github.com/thaynes43/dev-env/internal/podexec"
	"github.com/thaynes43/dev-env/internal/projectcanary"
	"github.com/thaynes43/dev-env/internal/scheduledwork/executor"
	"github.com/thaynes43/dev-env/internal/sessiondirectory"
	"github.com/thaynes43/dev-env/internal/sessionraise"
	"github.com/thaynes43/dev-env/internal/shelf"
	"github.com/thaynes43/dev-env/internal/standby"
	"github.com/thaynes43/dev-env/internal/summonquota"
	"github.com/thaynes43/dev-env/internal/taskbudget"
	"github.com/thaynes43/dev-env/internal/taskclaim"
	"github.com/thaynes43/dev-env/internal/templates"
	"github.com/thaynes43/dev-env/internal/usagetotals"
	"github.com/thaynes43/dev-env/internal/version"
)

const (
	binaryName = "dev-env-operator"
	// leaderElectionID is the Lease the two replicas compete for (DESIGN-001
	// 3.1). Only the leader reconciles.
	leaderElectionID = "dev-env-operator.dev-env.haynesops.com"
)

func main() {
	if len(os.Args) == 2 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version.Get().String(binaryName))
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "broker" {
		if err := runBroker(os.Args[2:]); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "%s broker: %v\n", binaryName, err)
			os.Exit(1)
		}
		return
	}
	if err := run(os.Args[1:]); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%s: %v\n", binaryName, err)
		os.Exit(1)
	}
}

type options struct {
	rescueIncidentOwners             *controller.RescueIncidentOwners
	coordinatorInstructionAgentImage string

	originalHome                 *homeguard.Binding
	directoryEnabled             bool
	directoryProjects            []string
	metadataDiscoveryProjects    []string
	retainedCommonRules          bool
	contextsEnabled              bool
	contextReadProjects          []string
	inboxEnabled                 bool
	inboxQuestions               bool
	parentNotes                  bool
	inboxProjects                []string
	inboxCoordinatorReadProjects []string
	portalQuestionAudit          bool
	portalQuestionProjects       []string
	taskClaimsEnabled            bool
	taskClaimReadProjects        []string
	portalTaskClaims             apiserver.PortalTaskClaimsConfig
	ownedRootPolicy              string
	nativeFixtureEnabled         bool
	nativeFixtureImage           string
	taskBudgetsEnabled           bool
	remindersAPI                 bool
	reminderCalendarRefs         []string
	taskBudgetNamespace          string
	taskBudgetWorkerImage        string
	pilotAgent                   *controller.PilotAgent
	taskPilotAgent               *controller.PilotAgent
	remotePilotAgent             *controller.PilotAgent
	codexRCAgent                 *controller.CodexRCAgent
	assignedTaskBudgets          map[string]string
	sessionNamespace             string
	ownNamespace                 string
	templatesNamespace           string
	policyNamespace              string
	templatesName                string
	leaderElect                  bool
	metricsAddr                  string
	probeAddr                    string
	kubeAPIQPS                   float64
	kubeAPIBurst                 int
	apiURL                       string
	apiAddr                      string
	apiTLSDir                    string
	humanSA                      string
	clientSAs                    []string
	grantApprovalURL             string
	grantAttestation             bool
	reservedDecisionClasses      []string
	reservedExcludedNamespaces   []string
	grantDelegates               []string
	grantPolicyDelegates         []string
	legacyGrantDelegates         []broker.LegacyDelegateBinding
	maintenanceEnabled           bool
	asksEnabled                  bool
	codexWorkbenchHosts          codexworkbench.Policy
	codexRemoteStopHosts         codexworkbench.RemoteStopHosts
	codexHostSelect              bool
	codexHostMaxPerCell          int
	codexHostMaxRunning          int
	codexHostHandsOff            string
	summonCreateKinds            []v1alpha1.SummonKind
	summonedLanes                bool
	summonQuota                  summonquota.Lines
	coordinatorEnabled           bool
	portalReaderEnabled          bool
	portalApprovalsIssuer        string
	approvalPushKeyFile          string
	approvalPushPrincipal        approvalpush.Principal
	approvalPush                 *apiserver.PortalApprovalPush
	portalConversationUsage      bool
	portalMessageTargets         map[string]string
	portalLaunchRepos            map[string]struct{}
	portalLaunchProfile          string
	portalLaunchMaxUnfinished    int
	portalConversationTargets    map[string]string
	privatePilot                 *projectcanary.PilotPolicy
	privateProjectTasks          bool
	managedCodexTasks            bool
	threadTitles                 bool
	codexRCEnabled               bool
	codexRCTargetFile            string
	codexRCTarget                *apiv1.CodexRCTarget
	privateHistoryRetention      bool
	privateTerminalRecord        bool
	terminalTaskPodReclaim       bool
	legacyTerminalTaskReclaim    bool
	terminalTaskReclaimGrace     time.Duration
	privateExecutorStop          bool
	homeHistoryArchive           bool
	historyArchiveReads          bool
	coordinationArchiveReads     bool
	coordinationRetention        bool
	coordinationRetentionGrace   time.Duration
	homeExpiryDelete             bool
	homeExpiryGrace              time.Duration
	// The task-session clean-up (ADR-020, DESIGN-061 2 item 8), all off or
	// at their defaults.
	taskSessionCleanup            bool
	taskCleanupGrace              time.Duration
	taskCleanupMaxActive          int
	taskCleanupMinSharedFree      resource.Quantity
	taskCleanupSessions           []string
	privateProjectCanariesEnabled bool
	privateProjectCanaries        *projectcanary.Policy
	managedChildDecisions         bool
	coordinatorHosts              []apiserver.CoordinatorHost
	standbyEnabled                bool
	scheduledWork                 scheduledWorkOptions
	childUsageCapture             bool
	standbyRepo, standbyModel     string
	standbyProfile, standbyEffort string
	catalogBinding                *apiserver.CatalogBinding
	providerSource                *providerSourceSelection
	aggregateAllowance            *aggregateAllowanceSelection
	allowanceCollector            *allowancecollector.Config
	allowanceHandoff              *allowanceHandoffSelection
	allowanceHandoffRefused       bool
	// sessionAllowances stores passive allowance readings from heartbeats
	// and serves them on the allowance route (DESIGN-059). Default off.
	sessionAllowances bool
	// titleRename names the sessions whose heartbeat answers carry the title
	// object. Empty names none (DESIGN-065 rule 8.3).
	titleRename apiserver.TitleRename
	// sessionRaiseDispatch lets a raised depth-2 session start one level of
	// children. Off by default. A non-empty profile list refuses startup
	// until DESIGN-066 slice (b) changes the pod.
	sessionRaiseDispatch  bool
	sessionRaiseProfiles  string
	sessionRaiseKeySecret string
}

// raiseActivationOn is when the activation loop is added. Dispatch or a
// profile list turns it on. Slice (a) refuses a non-empty profile list at
// startup, so that branch waits for slice (b).
func raiseActivationOn(dispatch bool, profiles string) bool {
	return dispatch || strings.TrimSpace(profiles) != ""
}

func parseFlags(args []string) (options, error) {
	// The operator's own namespace, from the downward API in the Deployment;
	// dev-env-system when unset (D-02).
	ownNamespace := os.Getenv("POD_NAMESPACE")
	if ownNamespace == "" {
		ownNamespace = "dev-env-system"
	}
	o := options{ownNamespace: ownNamespace}
	fs := flag.NewFlagSet(binaryName, flag.ContinueOnError)
	rescueOwnersFile := fs.String("rescue-incident-owners-file", "", "optional deployment-owned bounded native rescue ownership acknowledgments; notification urgency only")
	fs.Func("original-home-binding", "default-off exact original HOME JSON tuple; restricts existing lifecycle only", func(raw string) error {
		if o.originalHome != nil {
			return errors.New("only one original HOME binding is supported")
		}
		b, err := homeguard.Parse(raw)
		o.originalHome = b
		return err
	})
	fs.StringVar(&o.sessionNamespace, "session-namespace", "dev-agents", "namespace of the AgentSessions and their pods and volumes (D-02)")
	fs.StringVar(&o.policyNamespace, "policy-namespace", ownNamespace, "namespace of delegated GrantPolicies read live before recording a delegate decision; must match the broker")
	fs.StringVar(&o.templatesNamespace, "templates-namespace", ownNamespace, "namespace of the templates ConfigMap; the leader-election Lease lives there too")
	fs.StringVar(&o.templatesName, "templates-name", templates.DefaultName, "name of the templates ConfigMap (D-04)")
	fs.BoolVar(&o.leaderElect, "leader-elect", true, "elect one leader among the replicas; only the leader reconciles")
	fs.StringVar(&o.metricsAddr, "metrics-bind-address", ":8080", "address of the Prometheus metrics endpoint; 0 turns it off")
	fs.StringVar(&o.probeAddr, "health-probe-bind-address", ":8081", "address of /healthz and /readyz")
	fs.Float64Var(&o.kubeAPIQPS, "kube-api-qps", defaultKubeAPIQPS, "most Kubernetes API requests a second for each resource kind, separately for controller-runtime's clients and its informers (one client-go token bucket per kind and client); pod exec streams (rescue, log, message) take no token; 0, the default, or less leaves the client-side limit off, as controller-runtime does")
	fs.IntVar(&o.kubeAPIBurst, "kube-api-burst", defaultKubeAPIBurst, "most requests sent at once before --kube-api-qps paces them (the token bucket's size); used only while the limit is on, and then at least 1")
	fs.StringVar(&o.apiURL, "api-url", "", "base URL of the operator's /v1 API that session pods report to (AGENTD_API_URL, D-41); empty turns their heartbeat off")
	fs.StringVar(&o.apiAddr, "api-bind-address", ":8443", "address of the /v1 API (HTTPS, D-46); 0 turns it off")
	fs.StringVar(&o.apiTLSDir, "api-tls-dir", "/etc/dev-env-operator/api-tls", "directory holding the /v1 API's tls.crt and tls.key, the cert-manager Secret's mount")
	fs.StringVar(&o.humanSA, "human-service-account", ownNamespace+"/dev-env-human", "Tom's ServiceAccount, <namespace>/<name>, whose token his laptop mints (D-05)")
	fs.StringVar(&o.grantApprovalURL, "grant-approval-url", "", "base URL of the broker's approval page, such as https://dev-env.example.com/grants/; a pending grant's view links to it plus the grant's name (D-56). Empty links nothing")
	fs.BoolVar(&o.maintenanceEnabled, "enable-maintenance-api", false, "HELD: authenticated bounded maintenance API after policy review")
	fs.BoolVar(&o.grantAttestation, "enable-grant-attestation", false, "serve POST /v1/grants/{name}/attestation, where a grant's requesting session records its claim that the user or a coordinator approved it (agent attestation, not verified human identity); off, the route does not exist")
	reservedClasses := fs.String("reserved-decision-classes", "", "HELD SOURCE ONLY: explicit S7 classes rd2,rd3a,rd3b,rd4-storage,rd4-hardware; empty disables reserved decisions and hardware audit. Must match operator/broker; Tom message references are agent assertions, never verified human consent")
	reservedExcluded := fs.String("reserved-excluded-namespaces", strings.Join(grantattest.ReservedDefaultExclusions(), ","), "HELD: exact reviewed namespace exclusion bounds for S7 namespaced cases; proposed defaults are not permanent human-only restrictions. Explicit empty changes the bound; no implicit fallback. Must match operator/broker and requires the held activation review")
	delegates := fs.String("grant-delegates", "", "HELD (DESIGN-042 6.2): comma-separated ServiceAccounts, <namespace>/<name>, that may decide other agents' grants on POST /v1/grants/{name}/decision: a configured coordinator host, or a session pod running as that account. Never the human, a client, workbench or portal account. The shared baseline account requires an exact --grant-legacy-delegates binding and policy designation. Must match the broker's --grant-delegates. Empty, the route does not exist")
	policyDelegates := fs.String("grant-policy-delegates", "", "HELD (DESIGN-042 6.6): default-empty subset of --grant-delegates allowed exact live delegated-policy reach outside their tree. Must match both services")
	legacyDelegates := fs.String("grant-legacy-delegates", "", "HELD: exact existing baseline Claude actors ns/sa:saUID:session:sessionUID:pod:podUID, at most four; requires both delegate lists. Default empty")
	fs.BoolVar(&o.asksEnabled, "enable-asks", false, "serve /v1/asks and /v1/portal/asks and run the leader-only expiry sweeper (OpenProject Epic #254); default off, asks live in dev-agents, and v1 does not deliver answers through the inbox")
	var codexWorkbenchSet bool
	var codexWorkbenchRaw string
	fs.Func("codex-workbench-hosts", "zero or one exact GitOps Codex host name allowed on the workbench account; empty permits none", func(v string) error {
		if codexWorkbenchSet {
			return errors.New("codex-workbench-hosts may be set only once")
		}
		codexWorkbenchSet = true
		codexWorkbenchRaw = v
		_, err := codexworkbench.Parse(v, "")
		return err
	})
	var codexRemoteStopSet bool
	var codexRemoteStopRaw string
	fs.Func("codex-remote-stop-hosts", "up to 16 exact Codex remote session names whose next pod uses the safe rescue stop; empty keeps the legacy stop everywhere", func(v string) error {
		if codexRemoteStopSet {
			return errors.New("codex-remote-stop-hosts may be set only once")
		}
		codexRemoteStopSet = true
		codexRemoteStopRaw = v
		_, err := codexworkbench.ParseRemoteStopHosts(v, "")
		return err
	})
	fs.BoolVar(&o.codexHostSelect, "enable-codex-host-select", false, "serve POST /v1/codex-hosts/select and /release (DESIGN-063); default off, and with it off the routes are not registered; needs the API")
	fs.IntVar(&o.codexHostMaxPerCell, "codex-host-max-running-per-cell", codexhostpool.DefaultMaxRunningPerCell, "normal running Codex hosts per profile; full or authorized fresh intent may use a second slot, within the fixed two-retained-host bound")
	fs.IntVar(&o.codexHostMaxRunning, "codex-host-max-running", codexhostpool.DefaultMaxRunning, "most running Codex hosts when host selection is on")
	var codexHostHandsOffSet bool
	fs.Func("codex-host-hands-off", "comma-separated Codex host names selection treats as protected; required with --enable-codex-host-select, and an empty value is a stated choice", func(v string) error {
		codexHostHandsOffSet = true
		o.codexHostHandsOff = v
		return nil
	})
	summonKinds := fs.String("summon-create-kinds", "", "comma-separated session kinds, task and remote, a summoning caller may create (DESIGN-064 5.9, the correction of 2026-11-12); empty, the default, refuses every summoning create with 403 after the request's own checks and before anything is read back, charged or created (the agentd transport bound is checked before it, so a request that fails that bound gets its own 422 whatever this says; OP778); task is named only once story 741 is installed, remote only once stories 741 and 745 are installed and the pinned agent image accepts a summoned remote session; the front door's and every other caller's creates are not affected")
	// Story 783 (DESIGN-064 6.9, slice a of item 743): the quota gate's lines.
	// No code defaults (ruling Q12 on item 743 comment 7458): empty is off.
	quotaNormal := fs.String("summon-normal-max-five-hour", "", "the quota gate's line for a normal summoned session (an upgrade): the operator leader holds it Queued while the plan's 5-hour usage window is past this percentage, a whole number from 1 to 100 (DESIGN-064 6.9, OP783); empty, the default, is off; needs --summon-usage-max-age; an urgent session (an escalation or a remediation) and every session without spec.caller are never gated, and a stale, missing or unreadable reading admits")
	quotaBulk := fs.String("summon-bulk-max-five-hour", "", "the quota gate's 5-hour line for a bulk summoned session (curation): held Queued while the plan's 5-hour usage window is past this percentage, a whole number from 1 to 100 (DESIGN-064 6.9, OP783); empty, the default, is off; needs --summon-usage-max-age")
	quotaWeekly := fs.String("summon-bulk-max-seven-day", "", "the quota gate's weekly line for a bulk summoned session (curation): held Queued while the plan's 7-day usage window is past this percentage, a whole number from 1 to 100 (DESIGN-064 6.9, C8, OP783); empty, the default, is off and the weekly window is not consulted; needs --summon-usage-max-age")
	fs.DurationVar(&o.summonQuota.MaxAge, "summon-usage-max-age", 0, "how old the newest session allowance reading may be before the quota gate treats it as stale and admits (DESIGN-064 6.9, C8, OP783); zero, the default, is unset, and any quota line then refuses to start; it changes nothing while every line is off")
	fs.BoolVar(&o.standbyEnabled, "enable-standby-session", false, "keep one standby remote Claude session ready: the leader creates it on start and again when the last one is gone; three creations in 30 minutes trip a circuit breaker (Story110 T25, plan 03); needs the API")
	fs.BoolVar(&o.scheduledWork.enabled, "enable-scheduled-work", false, "run the leader-only scheduled-work executor (DESIGN-054 S3b): it claims each due ScheduledWork occurrence with a compare-and-set and creates its session through the API's creation path under a derived name; default off; needs the API and leader election. Each occurrence dispatches only on a basis checked at its due time (a human owner, a live session owner or a human approval) that its dispatch template admits; the templates are the ConfigMap dev-env-scheduled-work in the operator's namespace, and without it, or without such a basis, the occurrence parks and nothing dispatches")
	fs.BoolVar(&o.scheduledWork.apiEnabled, "enable-scheduled-work-api", false, "serve /v1/scheduled-work (DESIGN-054 S5b): create, list, show, edit, cancel, approve and retry scheduled agent work, for agent-run schedule; default off, and every route answers 404 while off; needs the API (--api-bind-address), the ScheduledWork CRD installed and a reviewed Role on it, and get on the CRD and on the ConfigMap dev-env-scheduled-work for approve. It only records and decides items: nothing dispatches unless --enable-scheduled-work is also on")
	fs.IntVar(&o.scheduledWork.maxHeadless, "scheduled-work-max-headless", executor.DefaultMaxHeadless, "most unfinished headless scheduled-work occurrences at once (1 to 16), checked before the claim; one at the cap stays Pending until its grace ends, then is Skipped")
	fs.IntVar(&o.scheduledWork.maxInteractive, "scheduled-work-max-interactive", executor.DefaultMaxInteractive, "most unfinished interactive scheduled-work occurrences at once (1 to 16), checked before the claim")
	fs.DurationVar(&o.scheduledWork.headlessGrace, "scheduled-work-headless-grace", executor.DefaultHeadlessGrace, "how late a headless scheduled-work occurrence may still start (1m to 12h); later it is Skipped, and it is the session's start deadline")
	fs.DurationVar(&o.scheduledWork.interactiveGrace, "scheduled-work-interactive-grace", executor.DefaultInteractiveGrace, "how late an interactive scheduled-work occurrence may still start (1m to 12h)")
	fs.BoolVar(&o.sessionAllowances, "enable-session-allowances", false, "store each provider's newest passive allowance reading from session heartbeats in the existing ConfigMap dev-env-system/dev-env-session-allowances, and serve it on GET /v1/provider-allowances to the portal reader (DESIGN-059); default off, the heartbeat field is ignored and the route is unchanged; needs the API, get and update on that ConfigMap, and creates nothing")
	fs.BoolVar(&o.childUsageCapture, "enable-child-usage-capture", false, "copy an accepted direct child's initial usage observation onto its parent Session; default off (OpenProject #109)")
	fs.StringVar(&o.standbyRepo, "standby-repo", "haynes-ops", "repository of the standby remote session")
	fs.StringVar(&o.standbyModel, "standby-model", "claude-opus-5-5", "full model id of the standby remote session")
	fs.StringVar(&o.standbyProfile, "standby-profile", "full", "profile of the standby remote session; empty is the templates' default")
	fs.StringVar(&o.standbyEffort, "standby-effort", "xhigh", "effort of the standby remote session; empty leaves the CLI's default")
	fs.BoolVar(&o.coordinatorEnabled, "enable-coordinator-callers", false, "enable configured live-bound scoped coordinator callers")
	fs.BoolVar(&o.portalConversationUsage, "portal-conversation-usage", false, "add each interactive session's measured conversation usage to the portal reader's activity view; enable only after the portal that reads it is rolled")
	fs.BoolVar(&o.portalReaderEnabled, "enable-portal-reader", false, "accept the dev-agents/dev-env-v2-portal ServiceAccount for paginated dev-env session summaries only")
	portalApprovalsEnabled := fs.Bool("enable-portal-approvals", false, "accept the "+apiserver.PortalApprovalsServiceAccount+" ServiceAccount for open Ask listing, individual reads and answers, and new phone notices")
	fs.StringVar(&o.portalApprovalsIssuer, "portal-approvals-issuer", "", "exact HTTPS issuer reserved for answers from the approval app; requires --enable-portal-approvals")
	fs.StringVar(&o.approvalPushKeyFile, "approval-push-sealing-key-file", "", "public X25519 key file that enables the home portal approval push subscription route")
	fs.StringVar(&o.approvalPushPrincipal.Issuer, "approval-push-issuer", "", "exact home portal identity issuer for approval notifications")
	fs.StringVar(&o.approvalPushPrincipal.Subject, "approval-push-subject", "", "exact home portal identity subject for approval notifications")
	fs.Func("portal-send-target", "explicit send target name=SessionUID; repeat for each target", func(v string) error { return addPortalTarget(&o.portalMessageTargets, v, false) })
	fs.Func("portal-launch-repo", "repository the portal may launch a constrained claude session in; repeat for each repository", func(v string) error { return addPortalLaunchRepo(&o.portalLaunchRepos, v) })
	fs.StringVar(&o.portalLaunchProfile, "portal-launch-profile", "", "templates profile every portal-launched session runs on; required with --portal-launch-repo")
	fs.IntVar(&o.portalLaunchMaxUnfinished, "portal-launch-max-unfinished", apiv1.DefaultPortalLaunchMaxUnfinished, "most unfinished portal-launched sessions at once (1 to 8); only with --portal-launch-repo")
	fs.Func("portal-history-target", "explicit history target name=SessionUID; repeat for each target", func(v string) error { return addPortalTarget(&o.portalConversationTargets, v, true) })
	fs.BoolVar(&o.privateProjectTasks, "enable-private-project-tasks", false, "enable new accepted-project tasks with private repositories and worktrees")
	fs.BoolVar(&o.codexRCEnabled, "enable-codex-rc-thread", false, "enable the fixed qualified existing-daemon thread-and-handoff operation; default off, runtime activation requires separate approval")
	fs.BoolVar(&o.threadTitles, "enable-thread-titles", false, "serve native Codex thread rename and accept title on thread start through the API; default off")
	fs.StringVar(&o.codexRCTargetFile, "codex-rc-target-file", "", "deployment-owned bounded existing-host qualification packet")
	fs.StringVar(&o.coordinatorInstructionAgentImage, "coordinator-instruction-agent-image", "", "digest-pinned released image for new selected ordinary instruction publishers or receivers; empty refuses new selection")
	codexRCImage := fs.String("codex-rc-agent-image", "", "digest-pinned released agent image for one existing Codex remote Session; does not restart it")
	codexRCSession := fs.String("codex-rc-agent-session", "", "exact <session-name>/<SessionUID> for independent Codex RC image adoption; requires --codex-rc-agent-image")
	fs.BoolVar(&o.managedCodexTasks, "enable-managed-codex-tasks", false, "enable accepted-project managed Codex task admission")
	fs.BoolVar(&o.summonedLanes, "enable-summoned-lanes", false, "let the operator leader admit summoned sessions by the create ledger, their single-flight lane and their pool (DESIGN-064 5.9 and 6.7, OP777), and let the API create a summoning session past its pool as Queued, bounded by limits.queued and limits.queuedUrgent (OP778); off, nothing is admitted, the API refuses a create past its pool with 429, and a summoned session never gets a volume or a pod without admission whatever this says; --summon-create-kinds needs it")
	fs.BoolVar(&o.privateHistoryRetention, "enable-private-history-retention", false, "retain private managed HOME and durable Session identity on reap and suspended autoarchive")
	fs.BoolVar(&o.privateTerminalRecord, "enable-private-terminal-record", false, "record the durable terminal observation of a private executor, and the missed marker, in its Session's status (DESIGN-025 3); records only, deletes nothing")
	fs.BoolVar(&o.terminalTaskPodReclaim, "enable-terminal-task-pod-reclaim", false, "reclaim original terminal headless task compute after its grace; retains HOME, history and outcome (DESIGN-025 24); needs private terminal record and executor stop")
	fs.BoolVar(&o.legacyTerminalTaskReclaim, "enable-legacy-terminal-task-reclaim", false, "allow authenticated usage proof for terminal task executors older than 2.71.0; requires terminal task pod reclaim (DESIGN-025 24)")
	fs.DurationVar(&o.terminalTaskReclaimGrace, "terminal-task-pod-reclaim-grace", controller.DefaultTerminalTaskReclaimGrace, "positive grace after the confirmed original task exit observation, before compute reclaim")
	fs.BoolVar(&o.privateExecutorStop, "enable-private-executor-stop", false, "stop the recorded executor of a Reaping private Session with activeDeadlineSeconds, after a confirmed stop intent; an owner hold blocks it (DESIGN-025 4); needs --enable-private-terminal-record")
	fs.BoolVar(&o.homeHistoryArchive, "enable-home-history-archive", false, "retired by ADR-020: true refuses operator startup; DESIGN-061 F1 removes this code")
	fs.BoolVar(&o.historyArchiveReads, "enable-history-archive-reads", false, "retired by ADR-020: true refuses operator startup; DESIGN-061 F1 removes this code")
	fs.BoolVar(&o.coordinationArchiveReads, "enable-coordination-archive-reads", false, "serve default-off coordination archive fallbacks and archived-only lists to existing authorized callers; creates and ACL scopes stay unchanged (DESIGN-024 6)")
	fs.BoolVar(&o.coordinationRetention, "enable-coordination-retention", false, "run the leader-only coordination retention pass; default off, and refused unless archive reads are on (DESIGN-024 5)")
	fs.DurationVar(&o.coordinationRetentionGrace, "coordination-retention-grace", coordretention.DefaultGrace, "coordination retention grace after the latest absence; it may only lengthen 720h (DESIGN-024 5)")
	fs.BoolVar(&o.homeExpiryDelete, "enable-home-expiry-delete", false, "retired by ADR-020: true refuses operator startup; DESIGN-061 F1 removes this code")
	fs.DurationVar(&o.homeExpiryGrace, "home-expiry-grace", controller.DefaultHomeExpiryGrace, "the HOME expiry's grace after the recorded stop; it may only lengthen Q-31's 720h (DESIGN-025 13)")
	fs.BoolVar(&o.taskSessionCleanup, "enable-task-session-cleanup", false, "clean up finished and purged task Sessions (ADR-020, DESIGN-061): after a strict Git rescue in a hold pod keep only a bundle of unpushed work, delete the HOME, then the Session; false is the stop switch; needs --enable-private-terminal-record, --enable-private-executor-stop and --leader-elect")
	fs.DurationVar(&o.taskCleanupGrace, "task-cleanup-grace", controller.DefaultTaskCleanupGrace, "how long after a task Session's recorded end that is not a reap the clean-up waits when creating new records; existing dueAt is kept; 1h to 168h (DESIGN-061 1)")
	fs.IntVar(&o.taskCleanupMaxActive, "task-cleanup-max-active", controller.DefaultTaskCleanupMaxActive, "task clean-ups at once, at most 3; 0 pauses admission and active ones finish; --enable-task-session-cleanup=false is the stop switch (DESIGN-061 4)")
	o.taskCleanupMinSharedFree = *resource.NewQuantity(controller.DefaultTaskCleanupMinSharedFree, resource.BinarySI)
	fs.Func("task-cleanup-min-shared-free", "pause new task clean-ups while the shared volume has less free than this, for example 2Gi (DESIGN-061 4)", func(v string) error {
		q, err := resource.ParseQuantity(v)
		if err != nil {
			return err
		}
		o.taskCleanupMinSharedFree = q
		return nil
	})
	fs.Func("task-cleanup-sessions", "comma-separated Session names allowed at every step and before either delete, empty for all; excluded records park in any phase; --enable-task-session-cleanup=false is the stop switch (DESIGN-061 8)", func(v string) error {
		o.taskCleanupSessions = nil
		for _, name := range strings.Split(v, ",") {
			if name = strings.TrimSpace(name); name != "" {
				if errs := validation.IsDNS1123Subdomain(name); len(errs) != 0 {
					return fmt.Errorf("%q is not a Session name: %s", name, strings.Join(errs, "; "))
				}
				o.taskCleanupSessions = append(o.taskCleanupSessions, name)
			}
		}
		return nil
	})
	fs.BoolVar(&o.retainedCommonRules, "enable-retained-common-rules", false, "retain reviewed common instruction inputs for new fixed private managed canaries")
	fs.BoolVar(&o.privateProjectCanariesEnabled, "enable-private-project-canaries", false, "enable only two explicitly configured private managed subscription rule canaries")
	pilot := fs.String("private-project-pilot", "", "sealed absolute-window two-session dev-env Codex integration policy; global private admission remains off")
	canaries := fs.String("private-project-canaries", "", "strict operator-owned JSON records for at most two fixed private managed canaries")
	fs.BoolVar(&o.managedChildDecisions, "enable-managed-child-decisions", false, "enable private recorded child decisions and same-writer native continuation")
	fs.BoolVar(&o.remindersAPI, "enable-reminders-api", false, "serve /v1/reminders (DESIGN-032); needs the Reminder CRD installed and a reviewed Role on it")
	reminderRefs := fs.String("reminder-calendar-refs", "", "comma-separated calendar references reminders may name, such as haynesnetwork; empty accepts no calendar target")
	fs.BoolVar(&o.taskBudgetsEnabled, "enable-task-budgets", false, "enable retained finite managed task budget authority; native admission requires a separate trusted inspector")
	fs.BoolVar(&o.taskClaimsEnabled, "enable-task-claims", false, "enable immutable explicit TaskClaim ownership in the separate coordination API group")
	claimProjects := fs.String("task-claims-read-projects", "", "explicit comma-separated projects for bounded TaskClaim metadata discovery")
	portalTaskClaimsEnabled := fs.Bool("enable-portal-task-claims", false, "serve GET /v1/portal/task-claims, one page of a project's existing TaskClaims as an allowlist for the portal reader (DESIGN-045); default off and requires the portal reader, task claims and an explicit project subset. Source wiring is not a deployed permission")
	portalTaskClaimsProjects := fs.String("portal-task-claims-projects", "", "comma-separated projects, a subset of --task-claims-read-projects, whose claims the portal reader may list; empty leaves the route off")
	fs.BoolVar(&o.contextsEnabled, "enable-published-contexts", false, "enable immutable explicitly published context in the protected coordination API group")
	fs.BoolVar(&o.directoryEnabled, "enable-session-directory", false, "enable prospective immutable managed-canary session metadata directory")
	directoryProjects := fs.String("session-directory-projects", "", "explicit prospective directory enrollment projects")
	discoveryProjects := fs.String("metadata-discovery-projects", "", "separate explicit projects granting directory and retained context metadata discovery")
	contextProjects := fs.String("context-payload-read-projects", "", "explicit comma-separated projects whose sessions may publish context and whose published context payloads may be read")
	fs.BoolVar(&o.inboxEnabled, "enable-durable-inbox", false, "enable immutable API inbox messages and explicit read acknowledgements")
	inboxProjects := fs.String("inbox-projects", "", "explicit comma-separated projects enabled for durable Session inbox access")
	inboxCoordinatorProjects := fs.String("inbox-coordinator-read-projects", "", "separate explicit projects granting configured coordinators inbox content read only")
	fs.BoolVar(&o.inboxQuestions, "enable-inbox-questions", false, "accept inbox ask and reply publications and serve the thread view and sent box; requires enable-durable-inbox and the InboxMessage CRD with kind and inReplyTo")
	fs.BoolVar(&o.parentNotes, "enable-parent-notes", false, "accept child notes to recorded session parents and serve their inbox and sent box; requires enable-durable-inbox")
	fs.BoolVar(&o.portalQuestionAudit, "enable-portal-question-audit", false, "serve GET /v1/portal/question-audit, one page of question and reply metadata for an explicit project and live session; default off and requires the portal reader, durable inbox, inbox questions and an explicit project allowlist. Source wiring is not a deployed permission")
	portalQuestionProjects := fs.String("portal-question-projects", "", "comma-separated projects whose question and reply metadata the portal reader may audit; empty leaves the route off")
	fs.StringVar(&o.ownedRootPolicy, "owned-root-policy", "", "explicit operator-owned finite root policy ConfigMap in dev-env-system")
	fs.BoolVar(&o.nativeFixtureEnabled, "enable-native-lifecycle-fixture", false, "admit only the fixed isolated zero-task native lifecycle fixture")
	fs.StringVar(&o.nativeFixtureImage, "native-fixture-image", "", "signature-verified immutable agent image for the isolated fixture")
	fs.StringVar(&o.taskBudgetNamespace, "task-budget-namespace", "", "dedicated protected namespace for retained budget ConfigMaps")
	fs.StringVar(&o.taskBudgetWorkerImage, "task-budget-worker-image", "", "reviewed immutable worker image containing pre-boot budget deadline")
	pilotImage := fs.String("pilot-agent-image", "", "ghcr.io/thaynes43/dev-env:2.X.Y@sha256:<64 hex> for the sessions --pilot-agent-session selects; both or neither")
	pilotSession := fs.String("pilot-agent-session", "", "<creating session name>/<idempotency-key> of the sessions that run --pilot-agent-image; both or neither")
	taskPilotImage := fs.String("task-pilot-agent-image", "", "digest-pinned Codex task pilot image; pair with --task-pilot-agent-session")
	taskPilotSession := fs.String("task-pilot-agent-session", "", "<parent>/<idempotency-key> of Codex task pilot; pair with --task-pilot-agent-image")
	remotePilotImage := fs.String("remote-pilot-agent-image", "", "ghcr.io/thaynes43/dev-env:2.X.Y@sha256:<64 lowercase hex> with required release tag and digest; pair with --remote-pilot-agent-session")
	remotePilotSession := fs.String("remote-pilot-agent-session", "", "<parent>|<idempotency-key> of ordinary Codex remote pilot; parent is a session name or namespace/serviceaccount; pair with --remote-pilot-agent-image")
	assignedBudgets := fs.String("assigned-task-budgets", "", "explicit JSON configured HostID to TaskUID map")
	hosts := fs.String("coordinator-hosts", "", "explicit JSON host bindings; empty configures none")
	catalog := fs.String("project-catalog", "", "explicit accepted namespace/name ConfigMap binding")
	cloneOwner := fs.String("project-clone-owner", "", "configured GitHub clone owner for accepted project tasks")
	clients := fs.String("client-service-accounts", "dev-agents/dev-env-workbench", "comma-separated ServiceAccounts, <namespace>/<name>, of trusted clients that are not sessions: the workbench, and the v1 pod (dev/dev-env) until cutover (D-46)")
	var providerSourceEnabled bool
	fs.BoolVar(&providerSourceEnabled, "enable-provider-source-reports", false, "HELD SOURCE ONLY: serve the fixed Codex current-source slot when --provider-source-config is exact; default off, does not enable the API or the portal reader, and max age alone does not enable the route")
	providerSourceRaw := fs.String("provider-source-config", "", "HELD SOURCE ONLY: inline JSON selection for --enable-provider-source-reports; empty leaves the route off and is not a file path")
	var aggregateAllowanceEnabled bool
	fs.BoolVar(&aggregateAllowanceEnabled, "enable-aggregate-allowance-reports", false, "HELD SOURCE ONLY: serve the fixed aggregate allowance slot when --aggregate-allowance-config is exact; default off, does not enable the API or infer enable from max age")
	aggregateAllowanceRaw := fs.String("aggregate-allowance-config", "", "HELD SOURCE ONLY: inline JSON selection for --enable-aggregate-allowance-reports; empty leaves the route off and is not a file path")
	aggregateAllowanceFile := fs.String("aggregate-allowance-config-file", "", "default-off deployment-owned private aggregate selection file; mutually exclusive with inline config; does not create or authorize a private config mount")
	supplementalReader := &supplementalReaderFlag{}
	fs.Var(supplementalReader, "aggregate-allowance-supplemental-reader", "default-off public cached aggregate reader; one JSON object with namespace, name, sessionUID, serviceAccount, and serviceAccountUID; requires the existing private selection and does not read a Session, Pod, or ServiceAccount at startup")
	collectorEnabled := fs.Bool("enable-operator-allowance-collector", false, "default-off elected-operator recurring supported allowance acquisition; requires independent private configuration and existing selected host; grants no access")
	collectorFile := fs.String("allowance-collector-config-file", "", "absolute private operator-owned collector configuration; requires explicit enable and aggregate selection")
	handoffFile := fs.String("allowance-handoff-file", "", "absolute private file with one human-approved allowance handoff request, applied once by the elected operator that already holds the slot write authority; requires the enabled collector and an absolute path (a misuse of the flag is a startup error); an unreadable or invalid file is refused and logged without stopping the operator")
	titleRename := fs.String("title-rename-sessions", "", "comma-separated session names whose heartbeat answers carry the title object, or *; empty, the default, names no session, so agentd types nothing (DESIGN-065 rule 8.3)")
	fs.BoolVar(&o.sessionRaiseDispatch, "enable-session-raise-dispatch", false, "let a session at depth 2 that Tom raised start one level of children; default off (DESIGN-066)")
	fs.StringVar(&o.sessionRaiseProfiles, "session-raise-profiles", "", "comma-separated profiles a raise may name; empty, the default, names none. A non-empty list refuses startup until DESIGN-066 slice (b)")
	fs.StringVar(&o.sessionRaiseKeySecret, "session-raise-operator-key-secret", sessionraise.OperatorSecretName, "Secret holding the operator raise signing key; a missing Secret is logged and skipped")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	parsedTitleRename, parseErr := apiserver.ParseTitleRenameSessions(*titleRename)
	if parseErr != nil {
		return o, parseErr
	}
	o.titleRename = parsedTitleRename
	if strings.TrimSpace(o.sessionRaiseProfiles) != "" {
		// The period is part of the sentence DESIGN-066 requires.
		return o, errors.New("Profile raises need the pod change of DESIGN-066 slice (b).") //nolint:staticcheck // ST1005: the sentence is fixed by the design
	}
	if o.sessionRaiseKeySecret == "" {
		o.sessionRaiseKeySecret = sessionraise.OperatorSecretName
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	if !*collectorEnabled && *collectorFile != "" || *collectorEnabled && (!o.leaderElect || !aggregateAllowanceEnabled || *aggregateAllowanceFile == "" || *aggregateAllowanceRaw != "" || !filepath.IsAbs(*collectorFile)) {
		return o, allowancecollector.ErrCollector
	}
	if *handoffFile != "" && (!*collectorEnabled || !filepath.IsAbs(*handoffFile)) {
		return o, allowancecollector.ErrCollector
	}
	var codexWorkbenchErr error
	o.codexWorkbenchHosts, codexWorkbenchErr = codexworkbench.Parse(codexWorkbenchRaw, o.sessionNamespace)
	if codexWorkbenchErr != nil {
		return o, codexWorkbenchErr
	}
	var codexRemoteStopErr error
	o.codexRemoteStopHosts, codexRemoteStopErr = codexworkbench.ParseRemoteStopHosts(codexRemoteStopRaw, o.sessionNamespace)
	if codexRemoteStopErr != nil {
		return o, codexRemoteStopErr
	}
	if o.sessionNamespace == "" || o.templatesNamespace == "" || o.templatesName == "" || o.policyNamespace == "" {
		return o, errors.New("--session-namespace, --templates-namespace, --templates-name and --policy-namespace must not be empty")
	}
	if o.kubeAPIQPS > 0 && o.kubeAPIBurst < 1 {
		return o, errors.New("--kube-api-burst must be at least 1 while --kube-api-qps is above 0")
	}
	if o.originalHome != nil && o.originalHome.Namespace != o.sessionNamespace {
		return o, errors.New("--original-home-binding namespace must match --session-namespace")
	}
	if o.portalReaderEnabled && o.sessionNamespace != "dev-agents" {
		return o, errors.New("--enable-portal-reader requires --session-namespace=dev-agents")
	}
	portalApprovalsIssuerSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "portal-approvals-issuer" {
			portalApprovalsIssuerSet = true
		}
	})
	if *portalApprovalsEnabled != portalApprovalsIssuerSet {
		return o, errors.New("--enable-portal-approvals and --portal-approvals-issuer must be used together")
	}
	if *portalApprovalsEnabled {
		if !o.asksEnabled {
			return o, errors.New("--enable-portal-approvals requires --enable-asks")
		}
		if o.sessionNamespace != asks.Namespace {
			return o, errors.New("--enable-portal-approvals requires --session-namespace=dev-agents")
		}
		if ownNamespace == apiserver.PortalApprovalsNamespace {
			return o, fmt.Errorf("--enable-portal-approvals cannot run the operator in %s", ownNamespace)
		}
		raw := o.portalApprovalsIssuer
		u, err := url.Parse(raw)
		if err != nil || !strings.HasPrefix(raw, "https://") || u.Hostname() == "" || u.User != nil ||
			u.ForceQuery || u.RawQuery != "" || strings.ContainsAny(raw, "# \t\r\n") ||
			utf8.RuneCountInString(raw) > apiv1.AskActorIssuerMaxRunes {
			return o, errors.New("--portal-approvals-issuer must be an HTTPS URL with a host and no user information, query or fragment")
		}
	}
	if o.approvalPushKeyFile != "" || o.approvalPushPrincipal != (approvalpush.Principal{}) {
		if o.approvalPushKeyFile == "" || !o.asksEnabled || !o.portalReaderEnabled ||
			!apiv1.ValidPushPrincipal(o.approvalPushPrincipal.Issuer, o.approvalPushPrincipal.Subject) ||
			o.approvalPushPrincipal.Issuer == o.portalApprovalsIssuer {
			return o, errors.New("approval push requires enabled home portal Asks, a sealing public key, and a distinct home portal issuer and subject")
		}
		key, err := approvalpush.LoadSealingKey(o.approvalPushKeyFile)
		if err != nil {
			return o, errors.New("approval push sealing public key unavailable")
		}
		o.approvalPush = &apiserver.PortalApprovalPush{Namespace: ownNamespace, Key: key, Principal: o.approvalPushPrincipal}
	}
	if o.portalConversationUsage && !o.portalReaderEnabled {
		return o, errors.New("--portal-conversation-usage requires --enable-portal-reader")
	}
	if (len(o.portalMessageTargets) > 0 || len(o.portalConversationTargets) > 0 || len(o.portalLaunchRepos) > 0) && !o.portalReaderEnabled {
		return o, errors.New("portal action targets require --enable-portal-reader")
	}
	if len(o.portalLaunchRepos) > 0 {
		if len(validation.IsDNS1123Label(o.portalLaunchProfile)) != 0 {
			return o, errors.New("--portal-launch-repo requires --portal-launch-profile, a profile name")
		}
		// The workbench profile runs pods as the workbench ServiceAccount, with
		// exec rights and workbench treatment by this API; a portal launch never gets it.
		if o.portalLaunchProfile == "workbench" {
			return o, errors.New("--portal-launch-profile may not be workbench")
		}
		if o.portalLaunchMaxUnfinished < 1 || o.portalLaunchMaxUnfinished > apiv1.MaxPortalLaunchMaxUnfinished {
			return o, errors.New("--portal-launch-max-unfinished must be 1 to 8")
		}
	} else if o.portalLaunchProfile != "" || o.portalLaunchMaxUnfinished != apiv1.DefaultPortalLaunchMaxUnfinished {
		return o, errors.New("--portal-launch-profile and --portal-launch-max-unfinished need --portal-launch-repo")
	}
	if o.apiAddr != "0" {
		if o.apiTLSDir == "" {
			return o, errors.New("--api-tls-dir must not be empty while the API is on")
		}
		if _, err := apiserver.ParseServiceAccountRefs([]string{o.humanSA}); err != nil || o.humanSA == "" {
			return o, fmt.Errorf("--human-service-account: %q is not <namespace>/<serviceaccount>", o.humanSA)
		}
		refs, err := apiserver.ParseServiceAccountRefs(strings.Split(*clients, ","))
		if err != nil {
			return o, fmt.Errorf("--client-service-accounts: %w", err)
		}
		o.clientSAs = refs
		if o.grantApprovalURL != "" {
			u, err := url.Parse(o.grantApprovalURL)
			if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
				return o, fmt.Errorf("--grant-approval-url: %q is not an https URL with a host and no query", o.grantApprovalURL)
			}
		}
	}
	policy := apiserver.Policy{Human: o.humanSA, Clients: o.clientSAs, SessionNamespace: o.sessionNamespace, SessionServiceAccount: controller.ServiceAccountName, WorkbenchServiceAccount: templates.WorkbenchServiceAccount, NamedCoordinatorIdentities: true}
	var err error
	o.coordinatorHosts, err = apiserver.ParseCoordinatorHosts(*hosts, policy)
	if err != nil {
		return o, err
	}
	if o.legacyGrantDelegates, err = broker.ParseLegacyGrantDelegates(*legacyDelegates, o.sessionNamespace, controller.ServiceAccountName); err != nil {
		return o, err
	}
	if o.summonCreateKinds, err = parseSummonCreateKinds(*summonKinds); err != nil {
		return o, err
	}
	if o.summonQuota, err = parseSummonQuota(*quotaNormal, *quotaBulk, *quotaWeekly, o.summonQuota.MaxAge); err != nil {
		return o, err
	}
	o.reservedDecisionClasses, err = grantattest.ParseReservedClasses(*reservedClasses)
	if err != nil {
		return o, err
	}
	o.reservedExcludedNamespaces, err = grantattest.ParseReservedExclusions(*reservedExcluded)
	if err != nil {
		return o, err
	}
	if o.grantDelegates, err = apiserver.ParseGrantDelegatesWithLegacy(*delegates, policy, o.legacyGrantDelegates); err != nil {
		return o, err
	}
	if o.grantPolicyDelegates, err = broker.ParseGrantPolicyDelegates(*policyDelegates, o.grantDelegates); err != nil {
		return o, err
	}
	if err = broker.ValidateLegacyDelegateLists(o.legacyGrantDelegates, o.grantDelegates, o.grantPolicyDelegates); err != nil {
		return o, err
	}
	policy.Coordinators = o.coordinatorHosts
	if err := apiserver.ValidatePortalCaller(policy); err != nil {
		return o, err
	}
	// Reserve the approval identity even when this process has no API listener.
	approvalPolicy := policy
	approvalPolicy.Clients = splitComma(*clients)
	approvalPolicy.PortalApprovalsIssuer = o.portalApprovalsIssuer
	if err := apiserver.ValidatePortalApprovalsCaller(approvalPolicy); err != nil {
		return o, err
	}
	if *portalApprovalsEnabled {
		for _, ref := range o.grantDelegates {
			if strings.HasPrefix(ref, apiserver.PortalApprovalsNamespace+"/") {
				return o, fmt.Errorf("--grant-delegates may not name an account in the approval app namespace %s", apiserver.PortalApprovalsNamespace)
			}
		}
	}
	// A named coordinator identity is a session's account (DESIGN-042 6.4):
	// --human-service-account and --client-service-accounts may not name one.
	if err := apiserver.ValidateNamedCoordinatorPolicy(policy); err != nil {
		return o, err
	}
	if *catalog != "" || *cloneOwner != "" {
		parts := strings.Split(*catalog, "/")
		if len(parts) != 2 {
			return o, errors.New("project-catalog must be the explicit namespace/name")
		}
		b := &apiserver.CatalogBinding{Key: types.NamespacedName{Namespace: parts[0], Name: parts[1]}, CloneOwner: *cloneOwner}
		if err := b.Validate(); err != nil {
			return o, err
		}
		o.catalogBinding = b
	}
	if (o.coordinatorEnabled || o.managedCodexTasks || o.privateProjectTasks) && (o.apiAddr == "0" || o.catalogBinding == nil) {
		return o, errors.New("enabled task features require the API and a concrete accepted catalog binding")
	}
	if o.codexRCEnabled {
		if o.apiAddr == "0" || o.catalogBinding == nil || o.codexRCTargetFile == "" {
			return o, errors.New("codex RC requires existing API, catalog and explicit target packet")
		}
		if !filepath.IsAbs(o.codexRCTargetFile) {
			return o, errors.New("codex RC target file must be absolute")
		}
		file, err := os.Open(o.codexRCTargetFile)
		if err != nil {
			return o, errors.New("codex RC target packet unavailable")
		}
		raw, err := io.ReadAll(io.LimitReader(file, apiv1.CodexRCMaxPacket+1))
		_ = file.Close()
		if err != nil || len(raw) > apiv1.CodexRCMaxPacket {
			return o, errors.New("codex RC target packet unavailable")
		}
		o.codexRCTarget, err = apiserver.ParseCodexRCTarget(raw)
		if err != nil {
			return o, err
		}
	} else if o.codexRCTargetFile != "" {
		return o, errors.New("codex RC target requires explicit enable-codex-rc-thread")
	}
	if o.coordinatorEnabled && (!o.managedCodexTasks || len(o.coordinatorHosts) == 0) {
		return o, errors.New("coordinators require managed task support and explicit host bindings")
	}
	o.privateProjectCanaries, err = projectcanary.Parse(*canaries)
	if err != nil {
		return o, err
	}
	if o.retainedCommonRules && !o.privateProjectCanariesEnabled {
		return o, errors.New("retained common rules require the enabled fixed private canary route")
	}
	if o.privateProjectCanariesEnabled {
		if o.privateProjectCanaries.ValidateCommon(o.retainedCommonRules) != nil {
			return o, errors.New("common rule policy revisions do not match the enabled route")
		}
		if o.apiAddr == "0" || o.apiURL == "" || o.catalogBinding == nil || !o.privateHistoryRetention || o.privateProjectTasks || o.privateProjectCanaries.ValidateClients(o.clientSAs, o.managedCodexTasks, o.humanSA, o.sessionNamespace+"/"+controller.ServiceAccountName) != nil {
			return o, errors.New("private canaries require enabled API, fixed catalog, retention, exact client policy and disabled general private admission")
		}
		apiURL, err := url.Parse(o.apiURL)
		if err != nil || apiURL.Scheme != "https" || apiURL.Host == "" || apiURL.RawQuery != "" || apiURL.Fragment != "" {
			return o, errors.New("private canaries require a concrete HTTPS operator API URL")
		}
	} else {
		o.privateProjectCanaries = nil
	}
	o.privatePilot, err = projectcanary.ParsePilot(*pilot)
	if err != nil {
		return o, err
	}
	if o.privatePilot != nil && (o.privateProjectTasks || !o.managedCodexTasks || !o.privateHistoryRetention || !o.retainedCommonRules || o.apiAddr == "0" || o.apiURL == "" || o.catalogBinding == nil || o.catalogBinding.CloneOwner != "thaynes43" || !slices.Contains(o.clientSAs, projectcanary.PilotCaller) || o.sessionNamespace != "dev-agents" || o.taskBudgetNamespace != "dev-env-budgets" || !o.taskBudgetsEnabled) {
		return o, errors.New("sealed pilot requires existing narrow managed authority and disabled general private admission")
	}
	if o.managedChildDecisions && (!o.coordinatorEnabled || !o.managedCodexTasks) {
		return o, errors.New("managed child decisions require enabled configured coordinators and managed native tasks")
	}
	o.taskClaimReadProjects, err = apiserver.ParseTaskClaimReadProjects(*claimProjects)
	if err != nil {
		return o, err
	}
	if o.taskClaimsEnabled {
		if o.apiAddr == "0" || o.catalogBinding == nil || len(o.taskClaimReadProjects) == 0 || len(validation.IsDNS1123Label(o.templatesNamespace)) != 0 {
			return o, errors.New("task claims require the API, accepted catalog and explicit project metadata read scope")
		}
	} else if len(o.taskClaimReadProjects) != 0 {
		return o, errors.New("task claim read scope requires explicit enable-task-claims")
	}
	if o.portalTaskClaims, err = parsePortalTaskClaims(*portalTaskClaimsEnabled, *portalTaskClaimsProjects, o.portalReaderEnabled, o.taskClaimsEnabled, o.taskClaimReadProjects); err != nil {
		return o, err
	}

	o.contextReadProjects, err = apiserver.ParseContextReadProjects(*contextProjects)
	if err != nil {
		return o, err
	}
	if o.contextsEnabled {
		if o.apiAddr == "0" || o.catalogBinding == nil || len(o.contextReadProjects) == 0 || len(validation.IsDNS1123Label(o.templatesNamespace)) != 0 {
			return o, errors.New("published context requires the API, accepted catalog and explicit payload read scope")
		}
	} else if len(o.contextReadProjects) != 0 {
		return o, errors.New("context payload scope requires explicit enable-published-contexts")
	}

	o.directoryProjects, err = apiserver.ParseTaskClaimReadProjects(*directoryProjects)
	if err != nil {
		return o, err
	}
	o.metadataDiscoveryProjects, err = apiserver.ParseTaskClaimReadProjects(*discoveryProjects)
	if err != nil {
		return o, err
	}
	if o.directoryEnabled {
		if o.apiAddr == "0" || o.catalogBinding == nil || o.privateProjectCanaries == nil || !o.privateHistoryRetention || len(o.directoryProjects) == 0 || len(o.metadataDiscoveryProjects) == 0 || len(validation.IsDNS1123Label(o.templatesNamespace)) != 0 {
			return o, errors.New("session directory requires API, accepted catalog, private managed canaries, retention and explicit enrollment/discovery projects")
		}
		for _, project := range o.directoryProjects {
			if !slices.Contains(o.metadataDiscoveryProjects, project) {
				return o, errors.New("directory enrollment project requires explicit metadata discovery scope")
			}
		}
	} else if len(o.directoryProjects) != 0 || len(o.metadataDiscoveryProjects) != 0 {
		return o, errors.New("directory scopes require enable-session-directory")
	}
	o.inboxProjects, err = apiserver.ParseTaskClaimReadProjects(*inboxProjects)
	if err != nil {
		return o, err
	}
	o.inboxCoordinatorReadProjects, err = apiserver.ParseTaskClaimReadProjects(*inboxCoordinatorProjects)
	if err != nil {
		return o, err
	}
	if o.inboxEnabled {
		if o.apiAddr == "0" || o.catalogBinding == nil || len(o.inboxProjects) == 0 || len(validation.IsDNS1123Label(o.templatesNamespace)) != 0 {
			return o, errors.New("durable inbox requires API, accepted catalog and explicit project content scope")
		}
		for _, project := range o.inboxCoordinatorReadProjects {
			if !slices.Contains(o.inboxProjects, project) || !o.coordinatorEnabled {
				return o, errors.New("inbox coordinator content scope requires an enabled configured coordinator and enabled project")
			}
		}
	} else if len(o.inboxProjects) != 0 || len(o.inboxCoordinatorReadProjects) != 0 || o.inboxQuestions || o.parentNotes {
		return o, errors.New("inbox scopes, questions and parent notes require explicit enable-durable-inbox")
	}
	o.portalQuestionProjects, err = apiserver.ParseTaskClaimReadProjects(*portalQuestionProjects)
	if err != nil {
		return o, err
	}
	if o.portalQuestionAudit {
		if !o.portalReaderEnabled || !o.inboxEnabled || !o.inboxQuestions || len(o.portalQuestionProjects) == 0 {
			return o, errors.New("--enable-portal-question-audit requires --enable-portal-reader, --enable-durable-inbox, --enable-inbox-questions and at least one --portal-question-projects entry")
		}
		for _, project := range o.portalQuestionProjects {
			if !slices.Contains(o.inboxProjects, project) {
				return o, errors.New("--portal-question-projects must be a subset of --inbox-projects")
			}
		}
	} else if len(o.portalQuestionProjects) != 0 {
		return o, errors.New("--portal-question-projects requires --enable-portal-question-audit")
	}

	if o.privateProjectCanaries.OutputCaptureEnabled() && !o.contextsEnabled {
		return o, errors.New("managed output requires enabled protected context publication")
	}
	if *assignedBudgets != "" {
		if len(*assignedBudgets) > 4096 {
			return o, errors.New("task budget assignment exceeds bound")
		}
		d := json.NewDecoder(strings.NewReader(*assignedBudgets))
		if d.Decode(&o.assignedTaskBudgets) != nil || d.Decode(new(any)) != io.EOF || len(o.assignedTaskBudgets) > 32 {
			return o, errors.New("invalid task budget assignment")
		}
		for host, uid := range o.assignedTaskBudgets {
			known := false
			for _, h := range o.coordinatorHosts {
				if h.HostID == host {
					known = true
				}
			}
			if !known || !protocol.ValidTaskBudgetIdentifier(uid) {
				return o, errors.New("task budget assignment requires a known configured host and bounded task UID")
			}
		}
	}
	if o.taskBudgetsEnabled {
		if !o.coordinatorEnabled || !o.managedCodexTasks || len(o.assignedTaskBudgets) == 0 || o.taskBudgetNamespace == "" || o.taskBudgetNamespace == o.sessionNamespace || o.taskBudgetNamespace == o.templatesNamespace || !regexp.MustCompile(`^.+@sha256:[a-f0-9]{64}$`).MatchString(o.taskBudgetWorkerImage) {
			return o, errors.New("task budgets require configured coordinators, assignments, dedicated protected namespace and reviewed worker image digest")
		}
	} else if o.taskBudgetNamespace != "" || o.taskBudgetWorkerImage != "" || len(o.assignedTaskBudgets) > 0 {
		return o, errors.New("task budget configuration requires explicit enable-task-budgets")
	}
	if o.reminderCalendarRefs, err = parseReminderCalendarRefs(o.remindersAPI, *reminderRefs); err != nil {
		return o, err
	}
	pilotAgent, err := parsePilotAgent(*pilotImage, *pilotSession)
	if err != nil {
		return o, err
	}
	o.pilotAgent = pilotAgent
	taskPilot, err := parsePilotAgent(*taskPilotImage, *taskPilotSession)
	if err != nil {
		return o, errors.New(strings.ReplaceAll(err.Error(), "--pilot-agent-", "--task-pilot-agent-"))
	}
	o.taskPilotAgent = taskPilot
	if o.coordinatorInstructionAgentImage != "" {
		if !o.privateProjectTasks || controller.ValidateInstructionAgentImage(o.coordinatorInstructionAgentImage) != nil {
			return o, errors.New("--coordinator-instruction-agent-image requires private project tasks and a digest-pinned released ghcr.io/thaynes43/dev-env:2.X.Y image")
		}
	}
	if o.codexRCAgent, err = parseCodexRCAgent(*codexRCImage, *codexRCSession); err != nil {
		return o, err
	}
	if o.remotePilotAgent, err = parseRemotePilotAgent(*remotePilotImage, *remotePilotSession); err != nil {
		return o, err
	}
	for _, existing := range []struct {
		flag  string
		pilot *controller.PilotAgent
	}{{"--pilot-agent-session", o.pilotAgent}, {"--task-pilot-agent-session", o.taskPilotAgent}} {
		if p := existing.pilot; o.remotePilotAgent != nil && p != nil && p.Parent == o.remotePilotAgent.Parent && p.Key == o.remotePilotAgent.Key {
			return o, fmt.Errorf("--remote-pilot-agent-session must not equal %s (same parent and key)", existing.flag)
		}
	}
	if o.ownedRootPolicy != "" {
		if len(validation.IsDNS1123Subdomain(o.ownedRootPolicy)) != 0 || !o.taskBudgetsEnabled || o.nativeFixtureEnabled || !o.coordinatorEnabled || len(o.coordinatorHosts) != 1 || len(o.assignedTaskBudgets) != 1 {
			return o, errors.New("owned root needs one assigned coordinator, explicit policy and no fixture")
		}
	}
	if err := validateNativeFixtureOptions(o); err != nil {
		return o, err
	}
	if o.privateExecutorStop && !o.privateTerminalRecord {
		return o, errors.New("--enable-private-executor-stop requires --enable-private-terminal-record: the terminal record is what proves the stop (DESIGN-025 13)")
	}
	if o.terminalTaskPodReclaim && (!o.privateTerminalRecord || !o.privateExecutorStop) {
		return o, errors.New("--enable-terminal-task-pod-reclaim requires --enable-private-terminal-record and --enable-private-executor-stop")
	}
	if err := checkSummonCreateKinds(o); err != nil {
		return o, err
	}
	if o.legacyTerminalTaskReclaim && !o.terminalTaskPodReclaim {
		return o, errors.New("--enable-legacy-terminal-task-reclaim requires --enable-terminal-task-pod-reclaim")
	}
	if o.terminalTaskReclaimGrace < time.Second {
		return o, errors.New("--terminal-task-pod-reclaim-grace must be at least one second")
	}
	if o.homeHistoryArchive || o.historyArchiveReads || o.homeExpiryDelete {
		return o, errors.New("--enable-home-history-archive, --enable-history-archive-reads and --enable-home-expiry-delete were retired by ADR-020: enabling any of them refuses startup; DESIGN-061 F1 removes their code")
	}
	if o.homeExpiryGrace < controller.DefaultHomeExpiryGrace {
		return o, fmt.Errorf("--home-expiry-grace %s is under %s: the grace may only be lengthened (DESIGN-025 13)", o.homeExpiryGrace, controller.DefaultHomeExpiryGrace)
	}
	if err := validateTaskCleanupOptions(o); err != nil {
		return o, err
	}
	if o.coordinationRetention && !o.coordinationArchiveReads {
		return o, errors.New("--enable-coordination-retention requires --enable-coordination-archive-reads: a deleted coordination record must stay readable (DESIGN-024 5)")
	}
	if o.coordinationRetentionGrace < coordretention.DefaultGrace {
		return o, fmt.Errorf("--coordination-retention-grace %s is under %s: the grace may only be lengthened (DESIGN-024 5)", o.coordinationRetentionGrace, coordretention.DefaultGrace)
	}
	if o.standbyEnabled && o.apiAddr == "0" {
		return o, errors.New("--enable-standby-session requires the API (--api-bind-address): the standby is created through its creation path")
	}
	if err := o.scheduledWork.validate(o.apiAddr, o.leaderElect); err != nil {
		return o, err
	}
	if o.asksEnabled && o.apiAddr == "0" {
		return o, errors.New("--enable-asks requires the API (--api-bind-address)")
	}
	if o.asksEnabled && o.sessionNamespace != asks.Namespace {
		return o, errors.New("--enable-asks requires --session-namespace=dev-agents")
	}
	if o.asksEnabled && !o.leaderElect {
		return o, errors.New("--enable-asks requires leader election for the expiry sweeper")
	}
	if o.codexHostSelect && !codexHostHandsOffSet {
		return o, errors.New("--enable-codex-host-select requires --codex-host-hands-off; an empty value is allowed")
	}
	if o.codexHostSelect && o.apiAddr == "0" {
		return o, errors.New("--enable-codex-host-select requires the API (--api-bind-address)")
	}
	if o.codexHostSelect && (o.codexHostMaxPerCell < 1 || o.codexHostMaxRunning < 1) {
		return o, errors.New("--codex-host-max-running-per-cell and --codex-host-max-running must be at least 1")
	}
	if o.codexHostSelect {
		for _, name := range splitComma(o.codexHostHandsOff) {
			if len(validation.IsDNS1123Label(name)) > 0 {
				return o, fmt.Errorf("--codex-host-hands-off: %q is not a session name", name)
			}
		}
	}
	if o.privatePilot != nil && (!o.directoryEnabled || !slices.Contains(o.directoryProjects, projectcanary.PilotProject)) {
		return o, errors.New("sealed pilot requires the dev-env session directory")
	}
	if o.providerSource, err = parseProviderSourceConfig(providerSourceEnabled, *providerSourceRaw, o.apiAddr, o.sessionNamespace); err != nil {
		return o, err
	}
	if o.aggregateAllowance, err = parseAggregateAllowanceSelection(aggregateAllowanceEnabled, *aggregateAllowanceRaw, *aggregateAllowanceFile, o.apiAddr, o.sessionNamespace, supplementalReader); err != nil {
		return o, err
	}
	if o.allowanceCollector, err = parseAllowanceCollector(*collectorEnabled, *collectorFile, o.aggregateAllowance, o.leaderElect); err != nil {
		return o, err
	}
	// Optional maintenance must not take the core API down with a bad file.
	if o.allowanceHandoff, err = parseAllowanceHandoff(*handoffFile, o.allowanceCollector, o.aggregateAllowance); err != nil {
		o.allowanceHandoff, o.allowanceHandoffRefused = nil, true
	}
	if *rescueOwnersFile != "" {
		f, err := os.OpenFile(*rescueOwnersFile, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return o, errors.New("cannot read rescue incident ownership configuration")
		}
		info, statErr := f.Stat()
		if statErr != nil || !info.Mode().IsRegular() || info.Size() > 32<<10 {
			_ = f.Close()
			return o, errors.New("rescue incident ownership configuration must be a bounded regular file")
		}
		b, readErr := io.ReadAll(io.LimitReader(f, (32<<10)+1))
		closeErr := f.Close()
		if readErr != nil || closeErr != nil {
			return o, errors.New("cannot read rescue incident ownership configuration")
		}
		o.rescueIncidentOwners, err = controller.ParseRescueIncidentOwners(b)
		if err != nil {
			return o, err
		}
	}
	return o, nil
}

// reconcilerForOptions is the flag-derived controller configuration used by run
// and the local original-HOME integration proof. Runtime clients are supplied by
// the caller; no alternate dispatch or admission path is introduced.
func reconcilerForOptions(o options) *controller.Reconciler {
	cloneOwner := ""
	if o.catalogBinding != nil {
		cloneOwner = o.catalogBinding.CloneOwner
	}
	var decisionParents []string
	if o.coordinatorEnabled && o.managedChildDecisions {
		for _, host := range o.coordinatorHosts {
			decisionParents = append(decisionParents, host.ServiceAccount)
		}
	}
	return &controller.Reconciler{
		CodexWorkbenchHosts:              o.codexWorkbenchHosts,
		CodexRemoteStopHosts:             o.codexRemoteStopHosts,
		CoordinatorInstructionAgentImage: o.coordinatorInstructionAgentImage,

		TaskBudgetWorkerImage:       o.taskBudgetWorkerImage,
		PilotAgent:                  o.pilotAgent,
		TaskPilotAgent:              o.taskPilotAgent,
		RemotePilotAgent:            o.remotePilotAgent,
		CodexRCAgent:                o.codexRCAgent,
		Templates:                   types.NamespacedName{Namespace: o.templatesNamespace, Name: o.templatesName},
		APIURL:                      o.apiURL,
		ManagedCodexTasks:           o.managedCodexTasks,
		RetainedCommonRules:         o.retainedCommonRules,
		PrivateHistoryRetention:     o.privateHistoryRetention,
		SummonedLanes:               o.summonedLanes,
		SummonCreateKinds:           o.summonCreateKinds,
		PrivateTerminalRecord:       o.privateTerminalRecord,
		TerminalTaskPodReclaim:      o.terminalTaskPodReclaim,
		LegacyTerminalTaskReclaim:   o.legacyTerminalTaskReclaim,
		TerminalTaskReclaimGrace:    o.terminalTaskReclaimGrace,
		PrivateExecutorStop:         o.privateExecutorStop,
		HomeHistoryArchive:          o.homeHistoryArchive,
		HomeExpiryGrace:             o.homeExpiryGrace,
		HomeExpiryDelete:            o.homeExpiryDelete,
		TaskSessionCleanup:          o.taskSessionCleanup,
		TaskCleanupGrace:            o.taskCleanupGrace,
		TaskCleanupMaxActive:        o.taskCleanupMaxActive,
		TaskCleanupMinSharedFree:    o.taskCleanupMinSharedFree.Value(),
		TaskCleanupSessions:         o.taskCleanupSessions,
		PrivateProjectCanaries:      o.privateProjectCanaries,
		PrivatePilot:                o.privatePilot,
		PrivateProjectCloneOwner:    cloneOwner,
		ManagedChildDecisions:       o.managedChildDecisions,
		ManagedChildDecisionParents: decisionParents,
		OriginalHome:                o.originalHome,
	}
}

// parentNoteInbox is the inbox store the API uses. Parent-note waits watch
// through a client built from the manager's config and scheme. The manager's
// cached client does not watch, and a nil watcher is not filled in later.
func parentNoteInbox(c client.Client, live client.Reader, cfg *rest.Config, scheme *runtime.Scheme, namespace string) (*inbox.KubeStore, error) {
	watcher, err := client.NewWithWatch(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("parent-note watch client: %w", err)
	}
	return &inbox.KubeStore{Client: c, Live: live, Watcher: watcher, Namespace: namespace}, nil
}

func run(args []string) error {
	o, err := parseFlags(args)
	if err != nil {
		return err
	}
	logHandler := slog.NewJSONHandler(os.Stderr, nil)
	ctrl.SetLogger(logr.FromSlogHandler(logHandler))
	log := ctrl.Log.WithName(binaryName)
	log.Info("starting", "version", version.Get().String(binaryName),
		"sessionNamespace", o.sessionNamespace, "templates", o.templatesNamespace+"/"+o.templatesName,
		"summonCreateKinds", summonCreateKindsValue(o.summonCreateKinds), "summonedLanes", o.summonedLanes)

	if o.approvalPush != nil {
		log.Info("approval push sealing key", "fingerprint", approvalpush.Fingerprint(o.approvalPush.Key.Bytes()))
	}

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	if err := coord.AddToScheme(scheme); err != nil {
		return err
	}

	templatesKey := types.NamespacedName{Namespace: o.templatesNamespace, Name: o.templatesName}
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	limitKubeAPI(cfg, o.kubeAPIQPS, o.kubeAPIBurst)
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme: scheme,
		// The operator's RBAC reaches dev-agents (and dev-tools, later) only,
		// plus the templates in its own namespace (DESIGN-001 6.11, D-44).
		Cache:                         controller.CacheOptions(o.sessionNamespace, templatesKey),
		Metrics:                       metricsserver.Options{BindAddress: o.metricsAddr},
		HealthProbeBindAddress:        o.probeAddr,
		LeaderElection:                o.leaderElect,
		LeaderElectionID:              leaderElectionID,
		LeaderElectionNamespace:       o.templatesNamespace,
		LeaderElectionReleaseOnCancel: true,
	})
	if err != nil {
		return err
	}
	if o.portalApprovalsIssuer != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		err := apiserver.ValidatePortalApprovalsCallerPolicies(ctx, mgr.GetAPIReader())
		cancel()
		if err != nil {
			return err
		}
	}
	// Rescue runs agentd in the session's pod by exec (D-08, D-51).
	rescuer, err := controller.NewExecRescuer(cfg)
	if err != nil {
		return err
	}
	var budgets *taskbudget.Service
	if o.taskBudgetsEnabled {
		budgets = &taskbudget.Service{Store: taskbudget.KubeStore{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Namespace: o.taskBudgetNamespace}, Validator: controller.ManagedBudgetEvidenceValidator{Reader: mgr.GetAPIReader()}, ManagedInspector: controller.ManagedPodAdmissionInspector{Reader: mgr.GetAPIReader(), Templates: templatesKey, Image: o.taskBudgetWorkerImage}}
		budgets.NativeInspector, err = newNativeFixtureInspector(mgr.GetAPIReader(), o.nativeFixtureImage, o.nativeFixtureEnabled)
		if err != nil {
			return err
		}
	}
	directoryStore := &sessiondirectory.KubeStore{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Namespace: o.templatesNamespace}
	// Registered whatever the flag says, so the series exist at 0 (DESIGN-025 10).
	terminalCounter := controller.NewPrivateExecutorTerminalCounter()
	ctrlmetrics.Registry.MustRegister(terminalCounter)
	stopCounter := controller.NewPrivateExecutorStopCounter()
	ctrlmetrics.Registry.MustRegister(stopCounter)
	expiryCounters := controller.NewHomeExpiryCounters()
	ctrlmetrics.Registry.MustRegister(expiryCounters.Collectors()...)
	taskCleanupCounters := controller.NewTaskCleanupCounters()
	ctrlmetrics.Registry.MustRegister(taskCleanupCounters.Collectors()...)
	// The scheduled-work releaser has no flag (DESIGN-054 S3a), so its
	// counter is always there.
	releaseHolds := controller.NewScheduledWorkReleaseHoldsCounter()
	ctrlmetrics.Registry.MustRegister(releaseHolds)
	lateSessions := controller.NewScheduledWorkLateSessionsCounter()
	ctrlmetrics.Registry.MustRegister(lateSessions)
	gateReadFailures := controller.NewScheduledWorkGateReadFailuresCounter()
	ctrlmetrics.Registry.MustRegister(gateReadFailures)
	// The API's log and message routes run agentd in a session's pod (D-65),
	// and the HOME expiry's relay runs the history export there and the
	// archive commands in the shelf (DESIGN-025 6.4).
	podExec, err := podexec.New(cfg)
	if err != nil {
		return err
	}
	var nativeControl apiserver.NativeOwnerControl
	if o.ownedRootPolicy != "" {
		if budgets == nil || o.nativeFixtureEnabled || !o.coordinatorEnabled || len(o.coordinatorHosts) != 1 || len(o.assignedTaskBudgets) != 1 {
			return errors.New("owned-root policy needs one explicit assigned coordinator and no fixture")
		}
		root := &taskbudget.OwnedRootInspector{Reader: mgr.GetAPIReader(), Policy: client.ObjectKey{Namespace: "dev-env-system", Name: o.ownedRootPolicy}, Probe: controller.OwnedRootProber{Exec: podExec}, AssignedHost: o.coordinatorHosts[0].HostID, AssignedTask: o.assignedTaskBudgets[o.coordinatorHosts[0].HostID], AssignedPod: o.coordinatorHosts[0].PodName, AssignedParent: o.coordinatorHosts[0].ServiceAccount}
		budgets.NativeInspector = root
		budgets.Validator = controller.OwnedRootBudgetValidator{Root: root, Managed: budgets.Validator}
		nativeControl = controller.OwnedNativeControl{Root: root, Exec: podExec}
	}
	// The shelf pod holds the shared volume: rescues are listed, restored
	// from and pruned through it (D-67), and history archived through it.
	rescueShelf := &shelf.Shelf{Reader: mgr.GetAPIReader(), Exec: podExec, Namespace: o.sessionNamespace}
	// One limit on this replica's archive execs into the shelf (DESIGN-024
	// section 5): the HOME expiry's relay and the history reads share it.
	shelfSlots := shelf.NewExecSlots(shelf.DefaultExecSlots)
	r := reconcilerForOptions(o)
	r.TaskBudgets = budgets
	r.SessionDirectory = directoryStore
	r.Client = mgr.GetClient()
	r.PrivateExecutorTerminal = terminalCounter
	r.PrivateExecutorStops = stopCounter
	r.HomeExpiryCounters = expiryCounters
	r.ScheduledWorkReleaseHolds = releaseHolds
	r.ScheduledWorkLateSessions = lateSessions
	r.ScheduledWorkGateReadFailures = gateReadFailures
	r.SessionNamespace = o.sessionNamespace
	r.ScheduledWorkNamespace = o.templatesNamespace
	r.HistoryRelay = &controller.ExecHistoryRelay{Exec: podExec, Shelf: rescueShelf, Slots: shelfSlots}
	// The task clean-up's bundle verify and free-space check take one of the
	// same shelf exec slots (DESIGN-061 3.1).
	r.RescueVerifier = &shelf.RescueVerifier{Shelf: rescueShelf, Slots: shelfSlots}
	r.TaskCleanupCounters = taskCleanupCounters
	r.APIReader = mgr.GetAPIReader()
	// The quota gate (story 783): nil with every line unset, so the seam
	// admits as before and nothing is read.
	r.SummonQuota = summonQuotaHook(o.summonQuota, mgr.GetAPIReader(), ctrl.Log.WithName("summoned-quota"), nil)
	if r.SummonQuota != nil {
		log.Info("summoned quota gate on", "normalMaxFiveHour", o.summonQuota.NormalFiveHour, "bulkMaxFiveHour", o.summonQuota.BulkFiveHour,
			"bulkMaxSevenDay", o.summonQuota.BulkSevenDay, "usageMaxAge", o.summonQuota.MaxAge.String())
	}
	r.Rescuer = rescuer
	r.WorkspaceStopper = rescuer
	r.Recorder = mgr.GetEventRecorder(binaryName)
	if err := r.SetupWithManager(mgr); err != nil {
		return err
	}
	// Egress grants have no token expiry. The operator revokes their policies
	// at expiresAt even when the broker is unavailable (plan 07 step 5, D-64).
	expiry := &grantexpiry.Reconciler{
		Client: mgr.GetClient(), APIReader: mgr.GetAPIReader(), SessionNamespace: o.sessionNamespace,
	}
	if err := expiry.SetupWithManager(mgr); err != nil {
		return err
	}
	// The sessions' metrics, read from the cache at scrape time on every
	// replica: the RescueFailed page's source (D-57).
	ctrlmetrics.Registry.MustRegister(&controller.SessionCollector{Reader: mgr.GetCache(), Namespace: o.sessionNamespace, TerminalTaskReclaim: o.terminalTaskPodReclaim, RescueIncidentOwners: o.rescueIncidentOwners,
		TaskCleanupOn: o.taskSessionCleanup && o.privateTerminalRecord && o.privateExecutorStop})
	// The HOME expiry's gauges, read from the same cache at scrape time
	// (DESIGN-025 10).
	ctrlmetrics.Registry.MustRegister(&controller.HomeExpiryCollector{Reader: mgr.GetCache(), Namespace: o.sessionNamespace, DeleteOn: o.homeExpiryDelete,
		TaskCleanupOn: o.taskSessionCleanup && o.privateTerminalRecord && o.privateExecutorStop})
	// The task clean-up's gauges (DESIGN-061 6): states from the same cache,
	// pauses from the leader's memory.
	ctrlmetrics.Registry.MustRegister(&controller.TaskCleanupCollector{Reader: mgr.GetCache(), Namespace: o.sessionNamespace, Reconciler: r})
	// The scheduled sessions whose release is held, read from the same cache
	// at scrape time: DESIGN-054's page source (S6).
	ctrlmetrics.Registry.MustRegister(&controller.ScheduledWorkReleaseCollector{Reader: mgr.GetCache(), Namespace: o.sessionNamespace})
	// Standby observations, read from the API reader on every replica at scrape
	// time. The flag selects enabled or disabled; registration itself is unconditional.
	if err := standby.RegisterCollector(ctrlmetrics.Registry, standbyCollector(o, mgr.GetAPIReader())); err != nil {
		return fmt.Errorf("register standby metrics: %w", err)
	}
	// Task usage totals outlive Session clean-up (DESIGN-059, OP524). Every
	// replica registers the counters. Only the leader adds. With leader
	// election off, leaderNow is nil and nothing is added.
	usageTotals := usagetotals.NewCounters()
	if err := usageTotals.Register(ctrlmetrics.Registry); err != nil {
		return fmt.Errorf("register task usage totals: %w", err)
	}
	if err := (&usagetotals.Reconciler{
		Client:           mgr.GetClient(),
		Counters:         usageTotals,
		SessionNamespace: o.sessionNamespace,
		Elected:          leaderNow(mgr, o.leaderElect),
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("task usage totals: %w", err)
	}
	// Expired declare-activity declarations go within a minute (D-17, D-66).
	if err := mgr.Add(&activity.Reaper{Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Namespace: o.templatesNamespace,
		Log: ctrl.Log.WithName("activities")}); err != nil {
		return err
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	// The shelf's pruner runs in the leader (D-67).
	if err := mgr.Add(&shelf.Pruner{Shelf: rescueShelf, Reader: mgr.GetAPIReader(), Namespace: o.sessionNamespace,
		Templates: apiserver.TemplatesFrom(mgr.GetClient(), templatesKey), Log: ctrl.Log.WithName("shelf")}); err != nil {
		return err
	}
	// Coordination retention is leader-only and stays off unless the flag is set
	// (DESIGN-024 5). The flag is refused at parse time when archive reads are off.
	if o.coordinationRetention {
		if err := mgr.Add(newCoordinationRetention(o, mgr.GetClient(), mgr.GetAPIReader(), rescueShelf, &shelf.CoordinationArchive{Shelf: rescueShelf}, shelfSlots, ctrl.Log.WithName("coordination-retention"))); err != nil {
			return err
		}
	}
	if o.apiAddr != "0" {
		var claims *taskclaim.KubeStore
		if o.taskClaimsEnabled {
			claims = &taskclaim.KubeStore{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Namespace: o.templatesNamespace}
		}
		var contexts *contextpublication.KubeStore
		if o.contextsEnabled {
			contexts = &contextpublication.KubeStore{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Namespace: o.templatesNamespace}
		}
		var inboxStore *inbox.KubeStore
		if o.inboxEnabled {
			inboxStore, err = parentNoteInbox(mgr.GetClient(), mgr.GetAPIReader(), mgr.GetConfig(), mgr.GetScheme(), o.templatesNamespace)
			if err != nil {
				return err
			}
		}
		// Export live project record counts and lifetime source Session bounds.
		// Enabled archive-backed retention can free project capacity after eligible
		// records meet the minimum 30-day absence requirement for required Sessions.
		var recordKinds []taskclaim.RecordKind
		if claims != nil {
			recordKinds = append(recordKinds, taskclaim.RecordKind{Kind: "TaskClaim", Limits: claims.Limits.Effective(taskclaim.DefaultLimits)})
		}
		if contexts != nil {
			recordKinds = append(recordKinds, taskclaim.RecordKind{Kind: "PublishedContext", Limits: contexts.Limits.Effective(contextpublication.DefaultLimits)})
		}
		if inboxStore != nil {
			recordKinds = append(recordKinds, taskclaim.RecordKind{Kind: "InboxMessage", Limits: inboxStore.Limits.Effective(inbox.DefaultLimits)})
		}
		if len(recordKinds) > 0 {
			ctrlmetrics.Registry.MustRegister(&taskclaim.RecordCollector{Reader: mgr.GetAPIReader(), Namespace: o.templatesNamespace, Kinds: recordKinds})
		}
		var askStore *asks.KubeStore
		if o.asksEnabled {
			askStore = &asks.KubeStore{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Namespace: o.sessionNamespace, Log: ctrl.Log.WithName("asks")}
			if err := mgr.Add(&asks.Sweeper{Enabled: true, Store: *askStore, PrivateTaskResumeLatched: r.PrivateTaskResumeLatched}); err != nil {
				return err
			}
			if err := asks.RegisterMetrics(ctrlmetrics.Registry); err != nil {
				return err
			}
		}
		var directories *sessiondirectory.KubeStore
		var directoryContexts *contextpublication.KubeStore
		if o.directoryEnabled {
			directories = directoryStore
			directoryContexts = &contextpublication.KubeStore{Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Namespace: o.templatesNamespace}
		}
		// Fixed current-source slot. Nil unless the explicit selection parsed.
		// Construction does not read, list or watch the ConfigMap.
		sourceReports, err := providerSourceReports(o.providerSource, mgr.GetClient(), mgr.GetAPIReader())
		if err != nil {
			return err
		}
		// Fixed aggregate slot. Nil unless the explicit selection parsed.
		// Construction does not read, list, or watch the ConfigMap.
		aggregateReports, err := aggregateAllowanceReports(o.aggregateAllowance, mgr.GetClient(), mgr.GetAPIReader())
		if err != nil {
			return err
		}
		if o.allowanceCollector != nil {
			remote, err := allowancecollector.NewRemote(podExec, "/usr/local/bin/agent-run")
			if err != nil {
				return err
			}
			aggregateReports.OperatorProducer = true
			if err = mgr.Add(&allowancecollector.Runner{Config: o.allowanceCollector, Client: mgr.GetClient(), Live: mgr.GetAPIReader(), Remote: remote}); err != nil {
				return err
			}
			if o.allowanceHandoffRefused {
				log.Info("allowance handoff file refused; no handoff will be attempted")
			}
			if o.allowanceHandoff != nil {
				// Uncached: the handoff reads the live slot, host and home volume.
				direct, err := client.New(mgr.GetConfig(), client.Options{Scheme: mgr.GetScheme()})
				if err != nil {
					return err
				}
				handoffLog := ctrl.Log.WithName("allowance-handoff")
				if err = mgr.Add(&allowancecollector.HandoffRunner{Approved: o.allowanceHandoff.approved, Snapshot: o.allowanceHandoff.snapshot, Running: o.allowanceCollector, Trust: o.aggregateAllowance.trust, PublisherUID: string(o.aggregateAllowance.publisherUID), PublisherSA: o.aggregateAllowance.publisherSA, Client: direct, Logf: func(s string) { handoffLog.Info(s) }}); err != nil {
					return err
				}
			}
		}
		api := &apiserver.Server{
			CodexWorkbenchHosts: o.codexWorkbenchHosts,
			TitleRename:         o.titleRename,
			Raise: &apiserver.RaiseConfig{
				Dispatch:       o.sessionRaiseDispatch,
				Namespace:      o.templatesNamespace,
				OperatorSecret: o.sessionRaiseKeySecret,
			},
			CoordinatorInstructionAgentImage: o.coordinatorInstructionAgentImage,

			PortalMessageTargets:      o.portalMessageTargets,
			PortalLaunchRepos:         o.portalLaunchRepos,
			PortalConversationUsage:   o.portalConversationUsage,
			PortalLaunchProfile:       o.portalLaunchProfile,
			PortalLaunchMaxUnfinished: o.portalLaunchMaxUnfinished,
			PortalConversationTargets: o.portalConversationTargets,
			SessionDirectory:          directories, SessionDirectoryProjects: o.directoryProjects, MetadataDiscoveryProjects: o.metadataDiscoveryProjects, DirectoryContexts: directoryContexts,
			PublishedContexts: contexts, ContextReadProjects: o.contextReadProjects,
			Inbox: inboxStore, InboxProjects: o.inboxProjects, InboxCoordinatorReadProjects: o.inboxCoordinatorReadProjects, InboxQuestions: o.inboxQuestions, ParentNotes: o.parentNotes,
			PortalQuestionAudit: o.portalQuestionAudit, PortalQuestionProjects: o.portalQuestionProjects,
			TaskClaims: claims, TaskClaimReadProjects: o.taskClaimReadProjects, PortalTaskClaims: o.portalTaskClaims,
			Client:      mgr.GetClient(),
			TaskBudgets: budgets, AssignedTaskBudgets: o.assignedTaskBudgets,
			NativeOwnerControl: nativeControl,
			Live:               mgr.GetAPIReader(),
			OriginalHome:       o.originalHome,
			Auth:               apiserver.TokenReviewer{Client: mgr.GetClient()},
			Policy: apiserver.Policy{
				Human:                   o.humanSA,
				Clients:                 o.clientSAs,
				SessionNamespace:        o.sessionNamespace,
				SessionServiceAccount:   controller.ServiceAccountName,
				WorkbenchServiceAccount: templates.WorkbenchServiceAccount,
				// A session pod may run as dev-env-coordinator-<name> only when
				// a profile names it (DESIGN-042 6.4, S4); none does until P6.
				NamedCoordinatorIdentities: true,
				CoordinatorEnabled:         o.coordinatorEnabled, Coordinators: o.coordinatorHosts,
				PortalReaderEnabled:   o.portalReaderEnabled,
				PortalApprovalsIssuer: o.portalApprovalsIssuer,
				// declare-activity's declarations live beside the operator
				// (D-66).
				ActivityNamespace: o.templatesNamespace,
			},
			PrivatePilot:  o.privatePilot,
			Reminders:     reminderConfig(o),
			ScheduledWork: scheduledWorkAPIConfig(o),
			Projects:      o.catalogBinding, PrivateProjectTasks: o.privateProjectTasks, ManagedCodexTasks: o.managedCodexTasks, CodexRCEnabled: o.codexRCEnabled, CodexRCTarget: o.codexRCTarget, ManagedChildDecisions: o.managedChildDecisions,
			PrivateProjectCanaries: o.privateProjectCanaries, RetainedCommonRules: o.retainedCommonRules,
			PrivateHistoryRetention: o.privateHistoryRetention, PrivateCanaryTemplates: templatesKey,
			ChildUsageCapture:          o.childUsageCapture,
			Exec:                       podExec,
			ThreadTitles:               o.threadTitles,
			KeeperLogin:                &apiserver.KeeperLogin{Namespace: o.templatesNamespace, Exec: podExec, Leader: leaderNow(mgr, o.leaderElect)},
			Shelf:                      rescueShelf,
			HistoryReads:               o.historyArchiveReads,
			History:                    &shelf.HistoryReader{Shelf: rescueShelf},
			ShelfSlots:                 shelfSlots,
			CoordinationArchiveReads:   o.coordinationArchiveReads,
			CoordinationArchive:        &shelf.CoordinationArchive{Shelf: rescueShelf},
			Templates:                  apiserver.TemplatesFrom(mgr.GetClient(), templatesKey),
			ResizeTemplates:            apiserver.TemplatesFrom(mgr.GetAPIReader(), templatesKey),
			Log:                        ctrl.Log.WithName("api"),
			GrantApprovalURL:           o.grantApprovalURL,
			GrantAttestation:           o.grantAttestation,
			MaintenanceEnabled:         o.maintenanceEnabled,
			GrantDelegates:             o.grantDelegates,
			ReservedDecisionClasses:    o.reservedDecisionClasses,
			ReservedExcludedNamespaces: o.reservedExcludedNamespaces,
			GrantPolicyDelegates:       o.grantPolicyDelegates,
			LegacyGrantDelegates:       o.legacyGrantDelegates,
			PolicyNamespace:            o.policyNamespace,
			Asks:                       askStore,
			PhoneNoticeNamespace:       o.ownNamespace,
			ApprovalPush:               o.approvalPush,
			ProviderSourceReports:      sourceReports,
			AggregateAllowanceReports:  aggregateReports,
			SummonCreateKinds:          o.summonCreateKinds,
			SummonedLanes:              o.summonedLanes,
		}
		if o.codexHostSelect {
			api.CodexHosts = &apiserver.CodexHostConfig{
				MaxRunningPerCell: o.codexHostMaxPerCell,
				MaxRunning:        o.codexHostMaxRunning,
				HandsOff:          splitComma(o.codexHostHandsOff),
			}
		}
		// Passive allowance readings (DESIGN-059): default off. Reads are
		// uncached; the one write is an Update with the read resourceVersion.
		if o.sessionAllowances {
			sessions := &apiserver.SessionAllowanceStore{Writer: mgr.GetClient(), Live: mgr.GetAPIReader()}
			api.SessionAllowances = sessions
			// GET /v1/provider-allowances serves the readings whatever the
			// slot's state. Without a slot selection the route is GET-only for
			// the portal reader and takes no trust from any private config.
			if aggregateReports != nil {
				aggregateReports.Sessions = sessions
			} else {
				api.AggregateAllowanceReports = &apiserver.AggregateAllowanceReports{
					Enabled: true, Sessions: sessions,
					PortalNamespace: aggregatePortalNamespace, PortalServiceAccount: aggregatePortalAccount,
				}
			}
		}
		if err := mgr.Add(&apiserver.RaiseKeyOwner{Server: api}); err != nil {
			return err
		}
		if raiseActivationOn(o.sessionRaiseDispatch, o.sessionRaiseProfiles) {
			if err := mgr.Add(&apiserver.RaiseActivator{Server: api}); err != nil {
				return err
			}
		}
		// The standby session is default off. It is made through the API's own
		// creation path and found again by its label (Story110 T25, plan 03).
		if o.standbyEnabled {
			if err := mgr.Add(&standby.Runnable{
				Reader: mgr.GetAPIReader(), Client: mgr.GetClient(),
				SessionNamespace: o.sessionNamespace, StateNamespace: o.templatesNamespace,
				Request: apiv1.CreateSessionRequest{Repo: o.standbyRepo, Agent: "claude", Mode: "remote",
					Model: o.standbyModel, Effort: o.standbyEffort, Profile: o.standbyProfile},
				Create: api.CreateStandby,
				Log:    ctrl.Log.WithName("standby"),
			}); err != nil {
				return err
			}
		}
		// The scheduled-work executor is default off (DESIGN-054 S3b). It
		// creates through the API's fixed-name entry, so it needs the API.
		if ex := newScheduledWorkExecutor(o, mgr.GetClient(), mgr.GetAPIReader(), api, ctrl.Log.WithName("scheduled-work")); ex != nil {
			ctrlmetrics.Registry.MustRegister(ex.SchemaMissing, ex.SchemaReadFailures)
			if err := mgr.Add(ex); err != nil {
				return err
			}
		}
		runner := &apiserver.Runner{
			Addr:     o.apiAddr,
			CertDir:  o.apiTLSDir,
			Handler:  api.Handler(),
			ErrorLog: slog.NewLogLogger(logHandler, slog.LevelWarn),
		}
		if err := mgr.Add(runner); err != nil {
			return err
		}
		if err := mgr.AddReadyzCheck("api", runner.ReadyCheck); err != nil {
			return err
		}
	}
	return mgr.Start(ctrl.SetupSignalHandler())
}

// newCoordinationRetention builds the default-off retention runnable. A false
// flag returns nil so the process does not start a pass.
func newCoordinationRetention(o options, c client.Client, reader client.Reader, pods *shelf.Shelf, archive *shelf.CoordinationArchive, slots *shelf.ExecSlots, log logr.Logger) *coordretention.Runnable {
	if !o.coordinationRetention {
		return nil
	}
	return &coordretention.Runnable{
		Enabled:    true,
		Grace:      o.coordinationRetentionGrace,
		Client:     c,
		Reader:     reader,
		Namespace:  o.templatesNamespace,
		Reconciled: map[string]bool{o.sessionNamespace: true},
		Kinds: map[coordretention.Kind]bool{
			coordretention.TaskClaim:        o.taskClaimsEnabled,
			coordretention.PublishedContext: o.contextsEnabled,
			coordretention.InboxMessage:     o.inboxEnabled,
			coordretention.InboxReadAck:     o.inboxEnabled,
		},
		Pods:       pods,
		Archive:    archive,
		Slots:      slots,
		Log:        log,
		Registerer: ctrlmetrics.Registry,
	}
}

// standbyCollector is the process-wide standby observation collector. Enabled
// copies --enable-standby-session. The API reader is used only while that flag
// is set. The collector does not create a session or update the breaker.
func standbyCollector(o options, reader client.Reader) *standby.Collector {
	return &standby.Collector{
		Reader:           reader,
		SessionNamespace: o.sessionNamespace,
		StateNamespace:   o.templatesNamespace,
		Enabled:          o.standbyEnabled,
	}
}

// leaderNow reports whether this replica currently leads: the manager's elected
// channel closes when it wins the Lease. The keeper login routes (NB-01) hold a
// ceremony in one replica's memory, so only the leader opens one.
func leaderNow(mgr ctrl.Manager, elect bool) func() bool {
	if !elect {
		// Without election every replica's channel closes at once, so two
		// replicas would both claim ceremonies. A nil answer fails closed.
		return nil
	}
	return func() bool {
		select {
		case <-mgr.Elected():
			return true
		default:
			return false
		}
	}
}

// addPortalLaunchRepo accepts each repository once, up to the bound. The name
// follows the AgentSession schema's rule for spec.repo.
func addPortalLaunchRepo(repos *map[string]struct{}, value string) error {
	if !apiv1.ValidRepoName(value) {
		return errors.New("invalid portal launch repo")
	}
	if _, dup := (*repos)[value]; dup {
		return errors.New("duplicate portal launch repo")
	}
	if len(*repos) >= apiv1.MaxPortalLaunchRepos {
		return errors.New("too many portal launch repos")
	}
	if *repos == nil {
		*repos = make(map[string]struct{})
	}
	(*repos)[value] = struct{}{}
	return nil
}

// addPortalTarget accepts each name and UID at most once per action.
func addPortalTarget(targets *map[string]string, value string, byUID bool) error {
	parts := strings.Split(value, "=")
	if len(parts) != 2 || len(validation.IsDNS1123Label(parts[0])) != 0 || !apiv1.ValidContextUID(parts[1]) {
		return errors.New("invalid portal target")
	}
	if *targets == nil {
		*targets = make(map[string]string)
	}
	for key, v := range *targets {
		if (!byUID && (key == parts[0] || v == parts[1])) || (byUID && (key == parts[1] || v == parts[0])) {
			return errors.New("duplicate portal target")
		}
	}
	if len(*targets) >= 64 {
		return errors.New("too many portal targets")
	}
	if byUID {
		(*targets)[parts[1]] = parts[0]
	} else {
		(*targets)[parts[0]] = parts[1]
	}
	return nil
}

// pilotAgentImage is the syntax of the pilot image: the agent repository, a 2.x
// tag (the line the image audit covers) and a digest. It checks syntax only;
// the signature is checked elsewhere (the publish workflow's cosign verify,
// review and the cluster's image audit).
var pilotAgentImage = regexp.MustCompile(`^ghcr\.io/thaynes43/dev-env:2\.[0-9]+\.[0-9]+@sha256:[a-f0-9]{64}$`)

// parsePilotAgent checks the pilot agent flags. Both empty is off (nil). Only
// one set, or either invalid, is an error, so a typo cannot start the operator
// with a half-selected pilot. The image must carry a 2.x tag and a sha256 digest;
// the session is <parent>/<key>, a DNS-1123 label and a non-empty label value.
func parsePilotAgent(image, session string) (*controller.PilotAgent, error) {
	if image == "" && session == "" {
		return nil, nil
	}
	if image == "" || session == "" {
		return nil, errors.New("--pilot-agent-image and --pilot-agent-session must be set together")
	}
	if !pilotAgentImage.MatchString(image) {
		return nil, errors.New("--pilot-agent-image must be ghcr.io/thaynes43/dev-env:2.X.Y@sha256:<64 lowercase hex>")
	}
	parent, key, ok := strings.Cut(session, "/")
	if !ok || strings.Contains(key, "/") || len(validation.IsDNS1123Label(parent)) != 0 || key == "" || len(validation.IsValidLabelValue(key)) != 0 {
		return nil, errors.New("--pilot-agent-session must be <parent>/<key>: a DNS-1123 label parent and a non-empty label-value key")
	}
	return &controller.PilotAgent{Image: image, Parent: parent, Key: key}, nil
}

// The remote pilot requires both a 2.x release tag and a digest from the same
// agent repository, matching the signature-audit policy's image references.
var remotePilotAgentImage = regexp.MustCompile(`^ghcr\.io/thaynes43/dev-env:2\.[0-9]+\.[0-9]+@sha256:[a-f0-9]{64}$`)

// parseRemotePilotAgent is independent of the existing usage/task pilot flags.
// A parent is a session name or namespace/ServiceAccount. Neither that syntax
// nor a label-value key permits '|', so exactly one separator is unambiguous.
func parseRemotePilotAgent(image, session string) (*controller.PilotAgent, error) {
	if image == "" && session == "" {
		return nil, nil
	}
	if image == "" || session == "" {
		return nil, errors.New("--remote-pilot-agent-image and --remote-pilot-agent-session must be set together")
	}
	if !remotePilotAgentImage.MatchString(image) {
		return nil, errors.New("--remote-pilot-agent-image must be ghcr.io/thaynes43/dev-env:2.X.Y@sha256:<64 lowercase hex>; release tag and digest are both required")
	}
	parent, key, ok := strings.Cut(session, "|")
	validParent := len(validation.IsDNS1123Label(parent)) == 0
	if namespace, name, slash := strings.Cut(parent, "/"); slash {
		validParent = len(validation.IsDNS1123Label(namespace)) == 0 && len(validation.IsDNS1123Subdomain(name)) == 0
	}
	if !ok || !validParent || len(parent) > 253 || key == "" || len(validation.IsValidLabelValue(key)) != 0 {
		return nil, errors.New("--remote-pilot-agent-session must be <parent>|<key>: parent is a DNS-1123 session name or namespace/serviceaccount, key is a non-empty label value, with exactly one '|'")
	}
	return &controller.PilotAgent{Image: image, Parent: parent, Key: key}, nil
}

// validateTaskCleanupOptions refuses the task clean-up's flags out of their
// bounds (DESIGN-061 2, item 8): the clean-up needs the terminal record and the
// executor stop; the grace is 1h to 168h; at most 3 run at once (one of the
// four reconcile workers stays free), 0 pausing; the free-space floor is not
// negative.
func validateTaskCleanupOptions(o options) error {
	switch {
	case o.taskSessionCleanup && !o.leaderElect:
		return errors.New("--enable-task-session-cleanup requires --leader-elect=true (DESIGN-061 4)")
	case o.taskSessionCleanup && (!o.privateTerminalRecord || !o.privateExecutorStop):
		return errors.New("--enable-task-session-cleanup requires --enable-private-terminal-record and --enable-private-executor-stop: the terminal record is the stop proof, and the stop gives a purged task its record (DESIGN-061)")
	case o.taskCleanupGrace < controller.MinTaskCleanupGrace || o.taskCleanupGrace > controller.MaxTaskCleanupGrace:
		return fmt.Errorf("--task-cleanup-grace %s is outside %s to %s (DESIGN-061 2)", o.taskCleanupGrace, controller.MinTaskCleanupGrace, controller.MaxTaskCleanupGrace)
	case o.taskCleanupMaxActive < 0 || o.taskCleanupMaxActive > controller.MaxTaskCleanupMaxActive:
		return fmt.Errorf("--task-cleanup-max-active %d is outside 0 to %d (DESIGN-061 4)", o.taskCleanupMaxActive, controller.MaxTaskCleanupMaxActive)
	case o.taskCleanupMinSharedFree.Sign() < 0:
		return errors.New("--task-cleanup-min-shared-free must not be negative")
	}
	return nil
}

func splitComma(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

// parseSummonCreateKinds reads --summon-create-kinds: a comma-separated list
// of task and remote, each at most once, exactly as written. Empty is no kind.
// An unknown value, a repeated value or an empty element refuses to start.
func parseSummonCreateKinds(raw string) ([]v1alpha1.SummonKind, error) {
	if raw == "" {
		return nil, nil
	}
	var out []v1alpha1.SummonKind
	for _, part := range strings.Split(raw, ",") {
		kind := v1alpha1.SummonKind(part)
		switch {
		case part == "":
			return nil, fmt.Errorf("--summon-create-kinds %q has an empty element; name task, remote or both, or leave it empty", raw)
		case kind != v1alpha1.SummonKindTask && kind != v1alpha1.SummonKindRemote:
			return nil, fmt.Errorf("--summon-create-kinds: %q is not a summoning session kind; the kinds are task and remote", part)
		case slices.Contains(out, kind):
			return nil, fmt.Errorf("--summon-create-kinds names %s more than once", part)
		}
		out = append(out, kind)
	}
	return out, nil
}

// checkSummonCreateKinds refuses to start with summoning creates switched on
// where the operator cannot hold them (OP777, ruling D8 on item 741): any kind
// without --enable-summoned-lanes, since nothing would ever admit it; and task
// without both task latch flags, since a summoned task is admitted only when
// the private task latch applies to it (DESIGN-064 5.9). Remote is no longer
// refused: slice d of item 741 (OP780) built the remote latch into this
// binary. Naming remote still waits, in haynes-ops, for story 745 and an
// agent image that carries agentd's half of the latch. Lanes also require
// leader election, even with no creates switched on.
func checkSummonCreateKinds(o options) error {
	if o.summonedLanes && !o.leaderElect {
		return errors.New("--enable-summoned-lanes requires --leader-elect: admission runs only in the elected operator leader")
	}
	if len(o.summonCreateKinds) == 0 {
		return nil
	}
	if !o.summonedLanes {
		return errors.New("--summon-create-kinds requires --enable-summoned-lanes: without the leader's admission no summoned session would ever start (DESIGN-064 5.9, OP777)")
	}
	if slices.Contains(o.summonCreateKinds, v1alpha1.SummonKindTask) && (!o.privateHistoryRetention || !o.terminalTaskPodReclaim) {
		return errors.New("--summon-create-kinds=task requires --enable-private-history-retention and --enable-terminal-task-pod-reclaim: a summoned task is admitted only under both halves of the private task latch (DESIGN-064 5.9)")
	}
	return nil
}

// summonCreateKindsValue is the switch's value for the start line: the kinds
// as the flag names them, and "" when none is.
func summonCreateKindsValue(kinds []v1alpha1.SummonKind) string {
	parts := make([]string, len(kinds))
	for i, k := range kinds {
		parts[i] = string(k)
	}
	return strings.Join(parts, ",")
}

// parseSummonQuota reads the quota gate's flags (story 783, DESIGN-064 6.9).
// Each line is empty, which is off, or a whole number from 1 to 100 written
// plainly; a set line needs a positive --summon-usage-max-age. A max age with
// every line off is inert.
func parseSummonQuota(normal, bulk, weekly string, maxAge time.Duration) (summonquota.Lines, error) {
	l := summonquota.Lines{MaxAge: maxAge}
	for _, f := range []struct {
		name, raw string
		line      *int
	}{
		{"summon-normal-max-five-hour", normal, &l.NormalFiveHour},
		{"summon-bulk-max-five-hour", bulk, &l.BulkFiveHour},
		{"summon-bulk-max-seven-day", weekly, &l.BulkSevenDay},
	} {
		if f.raw == "" {
			continue
		}
		n, err := strconv.Atoi(f.raw)
		if err != nil || n < 1 || n > 100 || strconv.Itoa(n) != f.raw {
			return summonquota.Lines{}, fmt.Errorf("--%s=%q: a quota line is a whole percentage of its window from 1 to 100; leave it empty to switch that line off (DESIGN-064 6.9, OP783)", f.name, f.raw)
		}
		*f.line = n
	}
	if l.Set() && maxAge <= 0 {
		return summonquota.Lines{}, errors.New("--summon-usage-max-age must be a positive duration while a summon quota line is set: it says when a usage reading is stale, and a stale reading admits (DESIGN-064 6.9, OP783)")
	}
	return l, nil
}

// summonQuotaHook is the reconciler's SummonQuota for these lines: nil when
// every line is unset, so the seam admits and the store is never read.
func summonQuotaHook(lines summonquota.Lines, live client.Reader, log logr.Logger, now func() time.Time) func(context.Context, *v1alpha1.AgentSession) summonquota.Decision {
	if !lines.Set() {
		return nil
	}
	return summonQuotaGate(lines, live, log, now).DecideSession
}

// summonQuotaGate builds the gate on the session allowance store's Newest,
// read uncached through live. The gate's store is its own, read only: its
// writer refuses, and it does not depend on --enable-session-allowances.
// With that flag off no new reading is written; nothing clears the old ones,
// so they go stale, and a stale or missing reading admits.
func summonQuotaGate(lines summonquota.Lines, live client.Reader, log logr.Logger, now func() time.Time) *summonquota.Gate {
	store := &apiserver.SessionAllowanceStore{Writer: quotaReadOnly{}, Live: live}
	return &summonquota.Gate{Lines: lines, Now: now, Log: log, Read: func(ctx context.Context) (map[string]summonquota.Reading, error) {
		newest, err := store.Newest(ctx)
		if err != nil {
			return nil, err
		}
		out := make(map[string]summonquota.Reading, len(newest))
		for agent, r := range newest {
			out[agent] = summonquota.Reading{ReadAt: r.ReadAt, Windows: r.Windows}
		}
		return out, nil
	}}
}

// quotaReadOnly is the quota gate store's writer: SessionAllowanceStore needs
// one to be ready, and the gate only reads.
type quotaReadOnly struct{}

func (quotaReadOnly) Update(context.Context, client.Object, ...client.UpdateOption) error {
	return errors.New("the summoned quota gate never writes the session allowance readings")
}
