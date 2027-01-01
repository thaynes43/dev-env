package protocol

import (
	"net/url"
	"time"
)

// TmpLimitEnv carries the pod's resolved /tmp EmptyDir sizeLimit in bytes.
const TmpLimitEnv = "AGENTD_TMP_LIMIT_BYTES"

// SessionTmp is the latest allocated-byte observation of the /tmp EmptyDir.
type SessionTmp struct {
	UsedBytes  int64     `json:"usedBytes"`
	LimitBytes int64     `json:"limitBytes"`
	Complete   bool      `json:"complete"`
	ObservedAt time.Time `json:"observedAt"`
}

// HeartbeatPath is the API route agentd posts its status to (D-41), with the
// pod's projected ServiceAccount token. The operator checks that the token's
// bound pod belongs to the session named in the path.
func HeartbeatPath(session string) string {
	return "/v1/sessions/" + url.PathEscape(session) + "/heartbeat"
}

// Boot phases: agentd's own view of its boot (DESIGN-001 3.6).
const (
	BootBooting = "booting"
	BootReady   = "ready"
	BootFailed  = "failed"
)

// Agent states. Claude's interactive states (busy, idle, waiting) arrive with
// plan 02's idle detection; a task, or a TUI (D-58), is busy while it runs.
const (
	// AgentPending: the boot has not started the agent yet.
	AgentPending = "pending"
	// AgentBusy: the agent process is running, and for a TUI, Claude says it
	// is working (D-59).
	AgentBusy = "busy"
	// AgentIdle: a TUI whose Claude waits for its next prompt (D-59).
	AgentIdle = "idle"
	// AgentWaiting: a TUI whose Claude waits on a person, such as a question
	// it asked (D-59). It is not working either.
	AgentWaiting = "waiting"
	// AgentExited: the agent finished; Task holds how.
	AgentExited = "exited"
	// AgentFailed: agentd could not start the agent; Error says why.
	AgentFailed = "failed"
	// AgentInterrupted: the agent was started and its process is gone without
	// a result. agentd never runs a task's prompt twice (D-42); the next boot
	// resumes the conversation in the TUI (D-58).
	AgentInterrupted = "interrupted"
	// AgentLoginRequired: a remote session's pod has no usable Claude login
	// yet (or its login lapsed), so agentd has not started the agent. It is
	// not working; agent-run login sets the login up (Story110 T03).
	AgentLoginRequired = "login-required"
)

// Remote Control entry states (backlog 03, Story110 T03). The operator copies
// them to status.remoteControl.state as free text.
const (
	// RemoteLoginRequired: no usable login, so no entry yet.
	RemoteLoginRequired = "login-required"
	// RemoteStarting: the CLI runs and has not registered an entry.
	RemoteStarting = "starting"
	// RemoteRegistered: the CLI's session record holds a bridge session id.
	RemoteRegistered = "registered"
	// RemoteOffline: the CLI is not running.
	RemoteOffline = "offline"

	// A connected Codex daemon either has or has not issued a pairing code.
	// Issuance alone gives no observation of the phone.
	CodexRemoteUnpaired   = "unpaired"
	CodexRemoteCodeIssued = "pair-code-issued"
	CodexRemoteErrored    = "errored"
)

// RemoteControl is a remote session's Remote Control entry, read from the
// CLI's own session record (backlog 03 "Links"). The URL is set only once the
// entry is registered.
type RemoteControl struct {
	// Name is the session's stable name. Title is the display title passed to
	// --remote-control when the session has role text; empty means the stable
	// name was passed (DESIGN-065).
	Name          string        `json:"name,omitempty"`
	SessionID     string        `json:"sessionId,omitempty"`
	URL           string        `json:"url,omitempty"`
	State         string        `json:"state,omitempty"`
	Title         string        `json:"title,omitempty"`
	ProviderTitle string        `json:"providerTitle,omitempty"`
	Rename        *RemoteRename `json:"rename,omitempty"`
}

// RemoteRename is agentd's typed-rename report (DESIGN-065 rule 8.8). It
// carries no title text. An older operator drops the object.
type RemoteRename struct {
	State    string    `json:"state,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	Since    time.Time `json:"since,omitempty"`
	Attempts int       `json:"attempts,omitempty"`
}

// Boot step states and the project bootstrap step name.
const (
	StepOK   = "ok"
	StepWarn = "warn"
	StepSkip = "skip"
	StepFail = "fail"

	StepProjectBootstrap = "project-bootstrap"
)

// Step is the outcome of one boot step. Steps never stop the boot: a failed
// one is reported and the next one runs.
type Step struct {
	Name string `json:"name"`
	// State is ok, warn (done with a problem worth reading), skip (nothing to
	// do here) or fail.
	State string   `json:"state"`
	Notes []string `json:"notes,omitempty"`
}

// Status is what agentd reports, in each heartbeat and from
// `agentd ctl status`. The operator copies it into the AgentSession's status.
type Status struct {
	// CodexHostMemory is absent unless this Codex remote host can measure its finite cgroup v2 budget.
	CodexHostMemory *CodexHostMemory `json:"codexHostMemory,omitempty"`
	// SessionMemory is the finite cgroup v2 reading for the agent container.
	SessionMemory *CodexHostMemory `json:"sessionMemory,omitempty"`
	SessionTmp    *SessionTmp      `json:"sessionTmp,omitempty"`
	// ClaudeAuthHistory is the bounded diagnostic snapshot from a Claude session.
	ClaudeAuthHistory *ClaudeAuthHistory `json:"claudeAuthHistory,omitempty"`
	// ClaudeLoginState is separate so older operators still strictly decode history.
	ClaudeLoginState *ClaudeLoginState `json:"claudeLoginState,omitempty"`
	Session          string            `json:"session"`
	// Model and Effort are the session's configured values, not proof of the
	// serving model (DESIGN-018).
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Agentd is agentd's version line.
	Agentd   string    `json:"agentd"`
	BootID   string    `json:"bootId"`
	BootedAt time.Time `json:"bootedAt"`
	Boot     string    `json:"boot"`
	// Problems are the boot steps that warned or failed.
	Problems         []Step            `json:"problems,omitempty"`
	Workspace        *Workspace        `json:"workspace,omitempty"`
	Agent            AgentState        `json:"agent"`
	Usage            *Usage            `json:"usage,omitempty"`
	UsageObservation *UsageObservation `json:"usageObservation,omitempty"`
	TaskOutcome      *TaskOutcome      `json:"taskOutcome,omitempty"`
	// ConversationUsage is the registered interactive conversation's cumulative
	// usage (DESIGN-029). It is absent for a task session, for an agentd that does
	// not measure it, and whenever the measurement is Unknown. An operator that
	// does not know the field ignores it.
	ConversationUsage *ConversationUsage `json:"conversationUsage,omitempty"`
	Decision          *DecisionOutcome   `json:"decision,omitempty"`
	// RemoteControl is set for a remote session, and for one accepted explicit
	// Claude remote-control continuation of a retained private task. The URL is
	// present only after the live CLI session record has a bridge id. A
	// headless (-p) launch never sets it. Session mode is unchanged.
	RemoteControl *RemoteControl `json:"remoteControl,omitempty"`
	// ProjectBootstrap is the boot's private catalog bootstrap, when it ran:
	// catalog names, states, steps and reason codes only (DESIGN-006).
	ProjectBootstrap *ProjectBootstrap `json:"projectBootstrap,omitempty"`
	// HomeHeadroom is agentd's bounded statfs observation of the filesystem
	// holding $HOME: numbers and a closed state word, never a path. Absent means
	// not measured. An operator that does not know the field ignores it.
	HomeHeadroom *HomeHeadroom `json:"homeHeadroom,omitempty"`
	// Allowance is one passive allowance reading from this session's own CLI
	// (DESIGN-059): absent when there is none, or when agentd refused to send
	// it. An operator that does not know the field ignores it.
	Allowance *AllowanceReading `json:"allowance,omitempty"`
	// Start is how a summoned task's start went after its model pre-flight
	// (DESIGN-064 6.9, OP791): the model it started on, or why no model was
	// usable. Absent for every other session, and while the pre-flight
	// runs. An operator that does not know the field ignores it.
	Start *StartRecord `json:"start,omitempty"`
	// Brief is a summoned remote session's brief delivery claim, derived from
	// its first-launch handoff (DESIGN-064 6.10, OP795). Absent for every
	// other session. It says nothing about the provider reading or answering
	// the brief. An older operator ignores it.
	Brief      string    `json:"brief,omitempty"`
	ObservedAt time.Time `json:"observedAt"`
}

// The closed set of brief delivery claims (DESIGN-064 6.10, OP795).
const (
	BriefPending     = "pending"
	BriefLaunched    = "launched"
	BriefUnconfirmed = "unconfirmed"
	BriefNotLaunched = "not-launched"
)

// StartRecord is a summoned task's start after its model pre-flight
// (DESIGN-064 6.9, OP791). Exactly one of Model and Failure is set.
type StartRecord struct {
	// Model is the full model id the task started on: the session's model,
	// or its fallback when the model did not answer.
	Model string `json:"model,omitempty"`
	// FallbackCause is set only beside a Model that is the fallback: why the
	// session's own model did not answer. One of StartFailures except
	// StartFailureLoginRejected, which tries no fallback.
	FallbackCause string `json:"fallbackCause,omitempty"`
	// Failure is why nothing started: one of StartFailures, the cause of the
	// last model tried. A start the start deadline refused is not recorded
	// here; it is run-agent's start fence refusal (DESIGN-064 5.9).
	Failure string `json:"failure,omitempty"`
}

// The causes of a summoned task's start failure (DESIGN-064 6.9, OP791).
const (
	// StartFailureModelRefused: the provider's API error names the model as
	// unknown, invalid or unavailable.
	StartFailureModelRefused = "ModelRefused"
	// StartFailureQuotaRefused: the provider's API error names a usage limit,
	// a rate limit or spent credits.
	StartFailureQuotaRefused = "QuotaRefused"
	// StartFailureLoginRejected: the provider rejected the login. The
	// fallback runs on the same token, so it is not tried.
	StartFailureLoginRejected = "LoginRejected"
	// StartFailureNoAnswer: no answer inside the turn's own 90-second
	// limit, or a failure agentd does not recognise.
	StartFailureNoAnswer = "NoAnswer"
)

// StartFailures is the fixed set of StartRecord.Failure values.
var StartFailures = []string{StartFailureModelRefused, StartFailureQuotaRefused, StartFailureLoginRejected, StartFailureNoAnswer}

// Workspace is the session's clone and worktree (D-15).
type Workspace struct {
	Clone    string `json:"clone"`
	Worktree string `json:"worktree"`
	Branch   string `json:"branch,omitempty"`
	// Head is the worktree's live HEAD, not where the task started.
	Head string `json:"head,omitempty"`
	// Source is a private project task's recorded source pin. It is absent for
	// other sessions and for a task created before agentd recorded one.
	Source *TaskSource `json:"source,omitempty"`
}

// TaskSource is the source pin of a private project task (DESIGN-006): the
// accepted repository and the immutable commit its worktree was created from.
// agentd records it once, in ~/.agentd/task-source.json, before it creates the
// task's worktree. A resume or a later fetch never rewrites it.
type TaskSource struct {
	Version    int    `json:"version"`
	Session    string `json:"session"`
	SessionUID string `json:"sessionUID,omitempty"`
	// Repo is the catalog's local alias; GitHub is the owner/name identity.
	Repo   string `json:"repo"`
	GitHub string `json:"github"`
	// Branch is the declared branch that was fetched; Commit is the pin.
	Branch          string    `json:"branch"`
	Commit          string    `json:"commit"`
	FetchedAt       time.Time `json:"fetchedAt"`
	CatalogRevision string    `json:"catalogRevision"`
	RulesRevision   string    `json:"rulesRevision"`
}

// AgentState is the agent process's state.
type AgentState struct {
	State string `json:"state"`
	// ConversationID is the agent's session id (claude --session-id), the
	// handle a later resume uses.
	ConversationID string     `json:"conversationId,omitempty"`
	StartedAt      *time.Time `json:"startedAt,omitempty"`
	// LastActivity is the newest sign of activity (D-59): the task's log, the
	// last change of Claude's own status, an attached client (now), or a
	// change in the worktree. The operator's idle timers read it.
	LastActivity *time.Time `json:"lastActivity,omitempty"`
	// Attached is how many clients are attached to the agent's tmux session.
	Attached int         `json:"attached,omitempty"`
	Task     *TaskResult `json:"task,omitempty"`
	Error    string      `json:"error,omitempty"`
}

// TaskResult is how a task ended.
type TaskResult struct {
	// ExitSource is emitted only after Wait, for the confirmed initial attempt.
	// A saved result without it is an outcome, not provider-stop evidence.
	ExitSource *UsageSource `json:"exitSource,omitempty"`
	ExitCode   int          `json:"exitCode"`
	FinishedAt time.Time    `json:"finishedAt"`
	// TimedOut is set when agentd stopped the task at limits.timeout.
	TimedOut bool `json:"timedOut,omitempty"`
	// Subtype and IsError come from the CLI's result event: success,
	// error_max_turns, error_during_execution.
	Subtype  string `json:"subtype,omitempty"`
	IsError  bool   `json:"isError,omitempty"`
	NumTurns int    `json:"numTurns,omitempty"`
}

// Usage is the cost record of V-16, from the CLI's result event.
type Usage struct {
	CostUSD                  float64 `json:"costUSD"`
	InputTokens              int64   `json:"inputTokens"`
	OutputTokens             int64   `json:"outputTokens"`
	CacheReadInputTokens     int64   `json:"cacheReadInputTokens,omitempty"`
	CacheCreationInputTokens int64   `json:"cacheCreationInputTokens,omitempty"`
}

// RestartReport is what `agentd ctl prepare-restart` prints (DESIGN-001 5.2
// step 2, D-58): what the next boot on the volume resumes, and what stopping
// the agent did. The conversation is on the volume (~/.agentd/launch.json), so
// a new pod on the same volume resumes it.
type RestartReport struct {
	Session string `json:"session"`
	// ConversationID is the conversation the next boot resumes; empty when
	// the agent was never launched, so the next boot starts it fresh.
	ConversationID string `json:"conversationId,omitempty"`
	// Resumable: the next boot resumes ConversationID in the TUI.
	Resumable bool `json:"resumable"`
	// Attached is the live tmux client count from `prepare-restart --dry-run`.
	// Nil means this report did not count clients. Drain stops the agent only
	// when the count is present and zero.
	Attached *int `json:"attached,omitempty"`
	// Agent is what the stop did to the agent CLI. The dry-run leaves it empty.
	Agent *AgentStop `json:"agent,omitempty"`
}
