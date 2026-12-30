// Command dev-env-keeper is the only holder of dev-env v2's rotating credentials
// and GitHub App keys (DESIGN-001 3.1). It mints and refreshes them and writes
// the short-lived results into Secrets that session pods read. It runs as one
// replica, and a Lease keeps any second process waiting, so each rotating
// refresh token has exactly one owner.
//
// It is a binary of its own, shipped in the operator image (D-38). It links no
// /v1 API server and no controllers.
//
// Built so far (plan 01 step 6, D-52): the haynes-dev-bot installation token,
// minted every 40 minutes into dev-agents/dev-env-gh-token, with /healthz and
// /readyz. With --enable-ops-gh-token (default off, DESIGN-064 6.2) it also
// mints the haynes-ops-bot token into dev-agents/dev-env-ops-gh-token on the
// same schedule. Off, the mints are the dev bot's alone. internal/keeper holds
// the work; this file reads the flags.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/thaynes43/dev-env/internal/keeper"
	"github.com/thaynes43/dev-env/internal/sessionraise"
	"github.com/thaynes43/dev-env/internal/version"
)

const binaryName = "dev-env-keeper"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "validate-ssh-ca" {
		os.Exit(validateSSHCA(os.Args[2:], os.Stdout))
	}
	if len(os.Args) > 1 && (os.Args[1] == "codex-login" || os.Args[1] == "codex-auth-status" || os.Args[1] == "codex-auth-refresh-once" || os.Args[1] == "codex-login-idle") {
		os.Exit(codexLoginCommand(os.Args[1:], os.Stdin, os.Stdout))
	}
	if len(os.Args) > 1 && os.Args[1] == "notify-test" {
		os.Exit(notifyTest(os.Args[2:], os.Stdout))
	}
	if len(os.Args) == 2 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		fmt.Println(version.Get().String(binaryName))
		return
	}
	if err := run(os.Args[1:]); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "%s: %v\n", binaryName, err)
		os.Exit(1)
	}
}

// validateSSHCA exits before the normal keeper's Kubernetes and credential setup.
// Flag parsing and validation errors are represented only by fixed failure codes.
func validateSSHCA(args []string, out io.Writer) int {
	result := keeper.SSHCAValidation{Version: 1, FailureCode: keeper.SSHCAInvalidArguments}
	fs := flag.NewFlagSet("validate-ssh-ca", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	caDir := fs.String("ssh-ca-dir", keeper.DefaultSSHCAPath, "local CA projection")
	if fs.Parse(args) == nil && fs.NArg() == 0 && *caDir != "" {
		result = keeper.ValidateSSHCA(*caDir)
	}
	if json.NewEncoder(out).Encode(result) != nil || !result.Valid {
		return 1
	}
	return 0
}

// notifyClient is nil in production (the sender's own bounded client); tests set
// a client that trusts their fake server.
var notifyClient *http.Client

// noticeFailureLog is stderr in production, the same stream as the keeper's
// logger. A bad notice flag writes one line here and does not fail parseFlags.
// Tests replace it.
var noticeFailureLog io.Writer = os.Stderr

// notifyTest is the one-shot test trigger: it reads the same Pushover files as
// the keeper, sends one fixed notice and prints only "sent" or a token-free
// error. Run it with `kubectl exec -c app` in the keeper pod.
func notifyTest(args []string, out io.Writer) int {
	fs := flag.NewFlagSet("notify-test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	n := keeper.NoticeOptions{}
	fs.StringVar(&n.TokenFile, "pushover-token-file", keeper.DefaultPushoverTokenFile, "")
	fs.StringVar(&n.UserFile, "pushover-user-file", keeper.DefaultPushoverUserFile, "")
	fs.StringVar(&n.URL, "pushover-url", keeper.DefaultPushoverURL, "")
	if fs.Parse(args) != nil || fs.NArg() != 0 || !strings.HasPrefix(n.URL, "https://") {
		_, _ = fmt.Fprintln(out, "notify-test: usage: notify-test [--pushover-token-file F] [--pushover-user-file F]")
		return 2
	}
	if !keeper.PushoverCredentialsPresent(n.TokenFile, n.UserFile) {
		_, _ = fmt.Fprintln(out, "notify-test: no Pushover credentials")
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := keeper.SendTestNotice(ctx, &keeper.PushoverSender{URL: n.URL, TokenFile: n.TokenFile, UserFile: n.UserFile, Client: notifyClient}); err != nil {
		_, _ = fmt.Fprintf(out, "notify-test: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintln(out, "sent")
	return 0
}

type options struct {
	namespace        string
	secretNamespace  string
	ghTokenSecret    string
	githubAppDir     string
	githubAPIURL     string
	permissions      map[string]string
	opsGHToken       bool
	opsGHTokenSecret string
	opsGitHubAppDir  string
	opsPermissions   map[string]string
	opsRepositories  []string
	interval         time.Duration
	leaderElect      bool
	metricsAddr      string
	probeAddr        string
	proxmoxGrants    keeper.ProxmoxGrantOptions
	hwsshGrants      keeper.HWSSHGrantOptions
	codexAuth        keeper.CodexOptions
	claudeAuth       keeper.ClaudeOptions
	notices          keeper.NoticeOptions
	reminders        keeper.RemindersOptions
	askNotifications keeper.AskNotificationOptions
	phoneNotices     keeper.PhoneNoticeOptions
	summonPages      keeper.SummonPageOptions
	raiseNotices     bool
	raiseKeySecret   string
}

func defaultPermissions() string {
	return mustPermissions(keeper.DefaultDevBotPermissions)
}

func defaultOpsPermissions() string {
	return mustPermissions(keeper.DefaultOpsBotPermissions)
}

func mustPermissions(p map[string]string) string {
	b, err := json.Marshal(p)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// summonPageFlags are the pager's flags (story 782 fix round 1, F2): no value
// given to one of them can stop the keeper. A malformed one disables only the
// pager, logged without its value.
var summonPageFlags = map[string]bool{"enable-summon-pages": true, "summon-pages-portal-origin": true, "summon-pages-drill": true, "summon-pages-state-configmap": true}

// summonPagesBool parses the summon and raise pager switches. A value that
// is not a boolean turns that pager off and is reported after parsing, never
// as a parse error.
type summonPagesBool struct {
	on, malformed *bool
}

func (b summonPagesBool) IsBoolFlag() bool { return true }

func (b summonPagesBool) String() string {
	return strconv.FormatBool(b.on != nil && *b.on)
}

func (b summonPagesBool) Set(v string) error {
	on, err := strconv.ParseBool(v)
	if err != nil {
		*b.malformed = true
		on = false
	}
	*b.on = on
	return nil
}

// trailingSummonPageFlag reports whether args end with a summon or raise
// pager flag that takes a value and has none, which the flag package refuses
// for the whole command line. It walks args as the flag package does.
func trailingSummonPageFlag(fs *flag.FlagSet, args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if len(a) < 2 || a[0] != '-' || a == "--" {
			return "", false // the flags end here
		}
		name := strings.TrimPrefix(a[1:], "-")
		if name == "" || name[0] == '-' || name[0] == '=' {
			return "", false
		}
		if strings.Contains(name, "=") {
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			return "", false
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
			continue
		}
		if i == len(args)-1 {
			return name, summonPageFlags[name] || name == "session-raise-keeper-key-secret"
		}
		i++ // its value
	}
	return "", false
}

func parseFlags(args []string) (options, error) {
	// The keeper's own namespace, from the downward API in the Deployment;
	// dev-env-system when unset (D-02).
	ownNamespace := os.Getenv("POD_NAMESPACE")
	if ownNamespace == "" {
		ownNamespace = "dev-env-system"
	}
	var o options
	fs := flag.NewFlagSet(binaryName, flag.ContinueOnError)
	fs.StringVar(&o.namespace, "namespace", ownNamespace, "the keeper's own namespace, where its leader-election Lease lives")
	fs.StringVar(&o.secretNamespace, "secret-namespace", "dev-agents", "namespace of the Secrets session pods mount (D-02)")
	fs.StringVar(&o.ghTokenSecret, "gh-token-secret", keeper.DefaultGHTokenSecret, "Secret the gh token goes into, key "+keeper.GHTokenKey+" (D-13); GitOps creates it empty")
	fs.StringVar(&o.githubAppDir, "github-app-dir", "/etc/dev-env-keeper/github-dev-bot", "directory of the haynes-dev-bot App's files: "+
		strings.Join([]string{keeper.AppFileClientID + " or " + keeper.AppFileAppID, keeper.AppFileInstallationID, keeper.AppFilePrivateKey}, ", ")+"; read at every mint")
	fs.StringVar(&o.githubAPIURL, "github-api-url", keeper.DefaultGitHubAPIURL, "GitHub's REST API")
	perms := fs.String("gh-token-permissions", defaultPermissions(), "JSON permission set that down-scopes the token; only permissions the App holds, or GitHub refuses the mint")
	fs.BoolVar(&o.opsGHToken, "enable-ops-gh-token", false, "mint the haynes-ops-bot installation token into the ops Secret (DESIGN-064 6.2); default off, and off leaves the keeper's mints unchanged")
	fs.StringVar(&o.opsGHTokenSecret, "ops-gh-token-secret", keeper.DefaultOpsGHTokenSecret, "Secret the ops token goes into, key "+keeper.GHTokenKey+"; GitOps creates it empty; used only with --enable-ops-gh-token")
	fs.StringVar(&o.opsGitHubAppDir, "ops-github-app-dir", keeper.DefaultOpsGitHubAppDir, "directory of the haynes-ops-bot App's files, read at every mint: "+
		strings.Join([]string{keeper.AppFileClientID + " or " + keeper.AppFileAppID, keeper.AppFileInstallationID, keeper.AppFilePrivateKey}, ", "))
	opsPerms := fs.String("ops-gh-token-permissions", defaultOpsPermissions(), "JSON permission set that down-scopes the ops token; default is v1's haynes-ops-bot set")
	opsRepos := fs.String("ops-gh-token-repositories", "", "comma-separated repository names (not owner/name) the ops token may access; required with --enable-ops-gh-token")
	fs.DurationVar(&o.interval, "refresh-interval", keeper.DefaultInterval, "longest wait between two mints; a token is also refreshed after two thirds of its life")
	fs.BoolVar(&o.leaderElect, "leader-elect", true, "hold the keeper's Lease before refreshing anything (one owner per credential)")
	fs.StringVar(&o.metricsAddr, "metrics-bind-address", ":8080", "address of the Prometheus metrics endpoint; 0 turns it off")
	fs.StringVar(&o.probeAddr, "health-probe-bind-address", ":8081", "address of /healthz and /readyz")
	fs.BoolVar(&o.proxmoxGrants.Enabled, "enable-proxmox-grants", false, "enable keeper PVE credential jobs; requires CA, pinned host trust and leader election")
	fs.BoolVar(&o.hwsshGrants.Enabled, "enable-hw-ssh-grants", false, "lease the static shared hw-ssh key into a session pod for an approved hw-ssh credential grant (D-89); needs get on the named key Secret. Removing the lease is not revocation: the key stays valid on every host")
	fs.StringVar(&o.hwsshGrants.KeySecret, "hw-ssh-key-secret", keeper.DefaultHWSSHKeySecret, "Secret in the session namespace holding the static key as base64 under HW_SSH_PRIVATE_KEY_B64")
	fs.BoolVar(&o.codexAuth.Enabled, "enable-codex-auth", false, "enable the dedicated keeper-only Codex auth worker; requires reviewed named-secret RBAC and isolated login helper")
	fs.StringVar(&o.codexAuth.JournalSecret, "codex-auth-journal-secret", keeper.DefaultCodexJournalSecret, "keeper-only private Codex auth journal Secret")
	fs.StringVar(&o.codexAuth.LiveSecret, "codex-live-secret", keeper.DefaultCodexLiveSecret, "access-only Codex projection Secret in secret-namespace")
	fs.StringVar(&o.codexAuth.LoginDir, "codex-login-dir", keeper.DefaultCodexLoginDir, "keeper/helper-only tmpfs staging and private control socket")
	fs.BoolVar(&o.claudeAuth.Enabled, "enable-claude-auth", false, "enable the keeper-only worker that keeps the shared Claude login fresh; requires reviewed named-secret RBAC")
	fs.StringVar(&o.claudeAuth.JournalSecret, "claude-auth-journal-secret", keeper.DefaultClaudeJournalSecret, "keeper-only private Claude auth journal Secret")
	fs.StringVar(&o.claudeAuth.LiveSecret, "claude-live-secret", keeper.DefaultClaudeLiveSecret, "access-only Claude projection Secret in secret-namespace")
	fs.StringVar(&o.claudeAuth.LoginDir, "claude-login-dir", keeper.DefaultClaudeLoginDir, "keeper/helper-only memory-backed staging and private control socket for the Claude login ceremony")
	fs.BoolVar(&o.claudeAuth.EarlyRecovery.Enabled, "enable-claude-early-recovery", false, "probe the keeper's own Claude access token and recover once from a 401 (DESIGN-069); default off")
	fs.DurationVar(&o.claudeAuth.EarlyRecovery.ProbeInterval, "claude-early-probe-interval", keeper.DefaultClaudeProbeInterval, "interval between keeper Claude profile probes when early recovery is enabled")
	fs.DurationVar(&o.claudeAuth.EarlyRecovery.MinInterval, "claude-early-min-interval", keeper.DefaultClaudeEarlyInterval, "minimum interval between early Claude refresh attempts and recovery verification bound")
	fs.IntVar(&o.claudeAuth.EarlyRecovery.MaxAttemptsPerDay, "claude-early-max-attempts-per-day", keeper.DefaultClaudeEarlyDailyLimit, "maximum early Claude refresh attempts per login in a rolling 24 hours (1 to 32)")
	fs.StringVar(&o.proxmoxGrants.SessionNamespace, "session-namespace", "dev-agents", "namespace containing credential grants and session pods")
	var raisePagesMalformed bool
	fs.Var(summonPagesBool{on: &o.raiseNotices, malformed: &raisePagesMalformed}, "enable-session-raise-notices", "enable raise and take-back notices at any hour and initialize/publish their signing key once at leader start (DESIGN-066); default off, decided once at startup; off touches no raise objects; needs leader election and valid Pushover configuration; write --enable-session-raise-notices=true (or =false); a malformed value (=x) disables only this pager; the two-argument form (--enable-session-raise-notices true/false) is an unexpected argument and stops the keeper")
	fs.StringVar(&o.raiseKeySecret, "session-raise-keeper-key-secret", sessionraise.KeeperSecretName, "Secret holding the keeper raise-notice signing key; used only with --enable-session-raise-notices; a missing Secret is logged and skipped")
	fs.StringVar(&o.proxmoxGrants.JournalSecret, "credential-journal-secret", keeper.DefaultCredentialJournalSecret, "keeper-only durable credential journal Secret in its own namespace")
	fs.StringVar(&o.proxmoxGrants.CADir, "ssh-ca-dir", keeper.DefaultSSHCAPath, "mounted Ed25519 CA directory (private-key/public-key)")
	fs.StringVar(&o.proxmoxGrants.TargetsFile, "proxmox-ssh-targets-file", keeper.DefaultSSHTargetsFile, "mounted JSON list of explicit pinned SSH host:22 targets")
	fs.StringVar(&o.proxmoxGrants.KnownHostsFile, "ssh-known-hosts-file", keeper.DefaultSSHKnownHostsFile, "mounted strict OpenSSH known-hosts file")
	fs.StringVar(&o.notices.TokenFile, "pushover-token-file", keeper.DefaultPushoverTokenFile, "file holding the dev-env Pushover application token; notices are off unless it and the user file exist and are not empty")
	fs.StringVar(&o.notices.UserFile, "pushover-user-file", keeper.DefaultPushoverUserFile, "file holding the Pushover user key")
	fs.StringVar(&o.notices.URL, "pushover-url", keeper.DefaultPushoverURL, "Pushover's message endpoint (HTTPS only)")
	fs.StringVar(&o.notices.Zone, "notice-timezone", keeper.DefaultNoticeZone, "time zone of the daytime window and the calendar day of the warning")
	fs.StringVar(&o.notices.WindowStart, "notice-window-start", keeper.DefaultNoticeWindowStart, "the warning is sent from this local time (HH:MM)")
	fs.StringVar(&o.notices.WindowEnd, "notice-window-end", keeper.DefaultNoticeWindowEnd, "the warning is not sent from this local time (HH:MM)")
	fs.BoolVar(&o.reminders.Enabled, "enable-reminders", false, "run the reminder scheduler (DESIGN-032): delivers due Reminder objects by Pushover with the credential files above; needs leader election and a reviewed Role on the reminders")
	fs.StringVar(&o.reminders.Namespace, "reminder-namespace", "", "namespace of the Reminder objects; the keeper's own namespace when empty")
	fs.DurationVar(&o.reminders.Every, "reminder-poll", 30*time.Second, "how often the scheduler looks for due reminders")
	fs.DurationVar(&o.reminders.MissGrace, "reminder-miss-grace", 6*time.Hour, "how late a recurring occurrence may still fire; older ones are recorded as missed")
	fs.StringVar(&o.notices.StateConfigMap, "notice-state-configmap", keeper.DefaultNoticeStateConfigMap, "ConfigMap in the keeper's namespace that keeps the notice deduplication state")
	fs.BoolVar(&o.phoneNotices.Enabled, "enable-phone-notices", false, "notify Tom about new approval phones at any hour; needs leader election, an HTTPS removal URL, and get/update on dev-env-phone-notices")
	fs.StringVar(&o.phoneNotices.Link, "phone-notice-removal-url", "", "HTTPS link for managing approval phones; required with --enable-phone-notices")
	fs.BoolVar(&o.askNotifications.Enabled, "enable-ask-notifications", false, "send coalesced new-Ask pushes; source only, activation awaits Q-255-02 and GitOps RBAC")
	fs.StringVar(&o.askNotifications.PortalOrigin, "ask-notify-portal-origin", "", "HTTPS portal origin for authenticated Ask board GET links")
	fs.StringVar(&o.askNotifications.ApprovalOrigin, "ask-notify-approval-origin", "", "optional HTTPS phone app origin for approval and grant Ask links; must differ from --ask-notify-portal-origin")
	fs.StringVar(&o.askNotifications.Window, "ask-notify-window", "", "optional ALLOWED local delivery window HH:MM-HH:MM; empty permits all hours within caps")
	fs.StringVar(&o.askNotifications.Timezone, "ask-notify-timezone", keeper.DefaultNoticeZone, "IANA timezone for the Ask delivery window; independent of login notices")
	fs.StringVar(&o.askNotifications.StateConfigMap, "ask-notify-state-configmap", keeper.DefaultAskNotificationConfigMap, "precreated keeper-owned ConfigMap for Ask dedupe, rate timestamps and content-free page records")
	fs.StringVar(&o.askNotifications.ApprovalPush.Mode, "approval-push-mode", "", "home approval app delivery: both, own-first, or empty to disable")
	fs.StringVar(&o.askNotifications.ApprovalPush.OpeningKeyFile, "approval-push-opening-key-file", "", "keeper-only X25519 private key file for approval push subscriptions")
	fs.StringVar(&o.askNotifications.ApprovalPush.VAPIDKeyFile, "approval-push-vapid-key-file", "", "keeper-only PKCS#8 P-256 signing key (PEM) for Web Push")
	fs.StringVar(&o.askNotifications.ApprovalPush.Principal.Issuer, "approval-push-issuer", "", "exact home portal identity issuer for approval notifications")
	fs.StringVar(&o.askNotifications.ApprovalPush.Principal.Subject, "approval-push-subject", "", "exact home portal identity subject for approval notifications")
	var summonPagesMalformed bool
	fs.Var(summonPagesBool{on: &o.summonPages.Enabled, malformed: &summonPagesMalformed}, "enable-summon-pages", "page Tom once per failed, lost or escalated summoned session and once per recorded lifecycle event (DESIGN-064 6.8), at most 6 pages in any 60 minutes; needs leader election, the precreated ledger ConfigMap, list on agentsessions in --session-namespace and the Pushover files above; a malformed pager flag disables only the pager")
	fs.StringVar(&o.summonPages.PortalOrigin, "summon-pages-portal-origin", "", "HTTPS console origin: a page whose session has no verified Remote Control link links the console's sessions list here")
	fs.StringVar(&o.summonPages.Drill, "summon-pages-drill", "", "send one page starting DRILL for this id, once ever (1 to 63 lower-case letters, digits or hyphens); empty sends none")
	fs.StringVar(&o.summonPages.StateConfigMap, "summon-pages-state-configmap", keeper.DefaultSummonPagesConfigMap, "precreated keeper-owned ConfigMap for the pager's dedupe, rate window and content-free page records; get and update by name only")
	// A pager flag given last with no value would fail the whole parse: it is
	// dropped, and the pager is turned off below (F2).
	summonPagesProblem, summonPagesFlag := "", ""
	raisePagesProblem, raisePagesFlag := "", ""
	if name, ok := trailingSummonPageFlag(fs, args); ok {
		args = args[:len(args)-1]
		if name == "session-raise-keeper-key-secret" {
			raisePagesProblem, raisePagesFlag = "a pager flag was given last with no value", name
		} else {
			summonPagesProblem, summonPagesFlag = "a pager flag was given last with no value", name
		}
	}
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if summonPagesMalformed {
		summonPagesProblem, summonPagesFlag = "the flag's value is not true or false", "enable-summon-pages"
	}
	if raisePagesMalformed {
		raisePagesProblem, raisePagesFlag = "the flag's value is not true or false", "enable-session-raise-notices"
	}
	if fs.NArg() > 0 {
		return o, fmt.Errorf("unexpected arguments %q", fs.Args())
	}
	if o.namespace == "" || o.secretNamespace == "" || o.ghTokenSecret == "" || o.githubAppDir == "" || o.githubAPIURL == "" {
		return o, errors.New("--namespace, --secret-namespace, --gh-token-secret, --github-app-dir and --github-api-url must not be empty")
	}
	if !strings.HasPrefix(o.githubAPIURL, "https://") {
		return o, fmt.Errorf("--github-api-url %q: HTTPS only", o.githubAPIURL)
	}
	if o.interval < time.Minute {
		return o, fmt.Errorf("--refresh-interval %s: at least 1m", o.interval)
	}
	if o.proxmoxGrants.Enabled && (!o.leaderElect || o.proxmoxGrants.SessionNamespace == "" || o.proxmoxGrants.JournalSecret == "" || o.proxmoxGrants.CADir == "" || o.proxmoxGrants.TargetsFile == "" || o.proxmoxGrants.KnownHostsFile == "") {
		return o, errors.New("proxmox grants require leader election and nonempty credential configuration paths")
	}
	if o.hwsshGrants.Enabled && (!o.leaderElect || o.hwsshGrants.KeySecret == "") {
		return o, errors.New("hw-ssh grants require leader election and a named key Secret")
	}
	if o.codexAuth.Enabled && (!o.leaderElect || o.codexAuth.JournalSecret == "" || o.codexAuth.LiveSecret == "" || !filepath.IsAbs(o.codexAuth.LoginDir) || o.namespace == o.secretNamespace) {
		return o, errors.New("codex auth requires leader election, separate private/public namespaces and nonempty named configuration")
	}
	if o.claudeAuth.Enabled && (!o.leaderElect || o.claudeAuth.JournalSecret == "" || o.claudeAuth.LiveSecret == "" || !filepath.IsAbs(o.claudeAuth.LoginDir) || o.namespace == o.secretNamespace) {
		return o, errors.New("claude auth requires leader election, separate private/public namespaces, an absolute login directory and nonempty named configuration")
	}
	if err := o.claudeAuth.ValidateEarlyRecovery(); err != nil {
		return o, err
	}
	if err := o.phoneNotices.Validate(o.notices, o.leaderElect); err != nil {
		return o, err
	}
	o.askNotifications = o.askNotifications.DisableInvalid(o.notices, o.leaderElect,
		logr.FromSlogHandler(slog.NewJSONHandler(noticeFailureLog, nil)).WithName(binaryName))
	// The pager lists sessions where the credential grants live; a bad pager
	// flag turns the pager off and is logged, and stops nothing else.
	o.summonPages.SessionNamespace = o.proxmoxGrants.SessionNamespace
	if summonPagesProblem != "" {
		o.summonPages.Enabled = false
		logr.FromSlogHandler(slog.NewJSONHandler(noticeFailureLog, nil)).WithName(binaryName).
			Error(nil, "summon pages disabled: invalid configuration", "reason", summonPagesProblem, "flag", summonPagesFlag)
	}
	o.summonPages = o.summonPages.DisableInvalid(o.notices, o.askNotifications, o.leaderElect,
		logr.FromSlogHandler(slog.NewJSONHandler(noticeFailureLog, nil)).WithName(binaryName))
	if o.raiseNotices && (!o.leaderElect || o.raiseKeySecret == "" || o.notices.Validate() != nil) && raisePagesProblem == "" {
		raisePagesProblem = "leader election, a named key Secret and valid notice configuration are required"
	}
	if raisePagesProblem != "" {
		o.raiseNotices = false
		logr.FromSlogHandler(slog.NewJSONHandler(noticeFailureLog, nil)).WithName(binaryName).
			Error(nil, "raise notices disabled: invalid configuration", "reason", raisePagesProblem, "flag", raisePagesFlag)
	}
	if err := o.notices.Validate(); err != nil {
		// Plan 13, story 13.1 follow-up 1: a bad notice flag disables notices
		// and is logged. It must not stop the credential keeper.
		o.notices.Disabled = true
		logr.FromSlogHandler(slog.NewJSONHandler(noticeFailureLog, nil)).WithName(binaryName).Error(err, "notices disabled")
	}
	p, err := keeper.ParsePermissions(*perms)
	if err != nil {
		return o, fmt.Errorf("--gh-token-permissions: %w", err)
	}
	o.permissions = p
	// Ops permissions and repositories are validated only when the loop is on.
	// A bad ops setting must not stop the dev bot's mint.
	if o.opsGHToken {
		if o.opsGHTokenSecret == "" || o.opsGitHubAppDir == "" {
			return o, errors.New("--ops-gh-token-secret and --ops-github-app-dir must not be empty when --enable-ops-gh-token is set")
		}
		if o.opsGHTokenSecret == o.ghTokenSecret {
			return o, errors.New("--ops-gh-token-secret must not be the dev bot's Secret")
		}
		// Clean drops a trailing slash and dot segments. It does not resolve a
		// symlink; the mint compares issuers for that.
		if filepath.Clean(o.opsGitHubAppDir) == filepath.Clean(o.githubAppDir) {
			return o, errors.New("--ops-github-app-dir must not be the dev bot's App directory")
		}
		op, err := keeper.ParsePermissions(*opsPerms)
		if err != nil {
			return o, fmt.Errorf("--ops-gh-token-permissions: %w", err)
		}
		o.opsPermissions = op
		repos, err := keeper.ParseRepositories(*opsRepos)
		if err != nil {
			return o, fmt.Errorf("--ops-gh-token-repositories: %w", err)
		}
		o.opsRepositories = repos
		if len(repos) == 0 {
			return o, errors.New("--ops-gh-token-repositories is required with --enable-ops-gh-token, so the token is limited to that list")
		}
	}
	return o, nil
}

// keeperOptions is the keeper configuration the flags select. With the ops
// flag off, OpsGitHubApp is nil and the dev App's repository list is empty.
func (o options) keeperOptions(userAgent string) keeper.Options {
	k := keeper.Options{
		Namespace:     o.namespace,
		GHTokenSecret: types.NamespacedName{Namespace: o.secretNamespace, Name: o.ghTokenSecret},
		GitHubApp: &keeper.GitHubApp{
			Dir:         o.githubAppDir,
			APIURL:      o.githubAPIURL,
			Permissions: o.permissions,
			UserAgent:   userAgent,
		},
		ProxmoxGrants:    o.proxmoxGrants,
		HWSSHGrants:      o.hwsshGrants,
		CodexAuth:        o.codexAuth,
		ClaudeAuth:       o.claudeAuth,
		Notices:          o.notices,
		Reminders:        o.reminders,
		AskNotifications: o.askNotifications,
		PhoneNotices:     o.phoneNotices,
		SummonPages:      o.summonPages,
		RaisePages: keeper.RaisePageOptions{
			Enabled:          o.raiseNotices,
			SessionNamespace: o.proxmoxGrants.SessionNamespace,
			KeySecret:        o.raiseKeySecret,
		},
		Interval:    o.interval,
		LeaderElect: o.leaderElect,
		MetricsAddr: o.metricsAddr,
		ProbeAddr:   o.probeAddr,
	}
	if !o.opsGHToken {
		return k
	}
	k.OpsGHTokenSecret = types.NamespacedName{Namespace: o.secretNamespace, Name: o.opsGHTokenSecret}
	k.OpsGitHubApp = &keeper.GitHubApp{
		Dir:          o.opsGitHubAppDir,
		APIURL:       o.githubAPIURL,
		Permissions:  o.opsPermissions,
		Repositories: o.opsRepositories,
		UserAgent:    userAgent,
	}
	return k
}

func run(args []string) error {
	o, err := parseFlags(args)
	if err != nil {
		return err
	}
	log := logr.FromSlogHandler(slog.NewJSONHandler(os.Stderr, nil))
	ctrl.SetLogger(log)
	log = log.WithName(binaryName)
	info := version.Get()
	started := []any{"version", info.String(binaryName), "namespace", o.namespace,
		"ghTokenSecret", o.secretNamespace + "/" + o.ghTokenSecret, "githubAppDir", o.githubAppDir}
	if o.opsGHToken {
		started = append(started, "opsGHTokenSecret", o.secretNamespace+"/"+o.opsGHTokenSecret, "opsGitHubAppDir", o.opsGitHubAppDir)
	}
	log.Info("starting", started...)

	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	kopts := o.keeperOptions(binaryName + "/" + info.Version)
	kopts.Log = log
	return keeper.Run(ctrl.SetupSignalHandler(), cfg, kopts)
}
