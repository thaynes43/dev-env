package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
	"github.com/thaynes43/dev-env/internal/commonrules"
	"github.com/thaynes43/dev-env/internal/projectcatalog"
)

const managedCodexVersion = "0.177.3"

// The two qualified predecessors may migrate their retained host state.
const (
	retainedPinnedCodexVersion = "0.160.1"
	previousPinnedCodexVersion = "0.169.1"
)

var nativeThreadID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// prepareProjectTask binds the received immutable platform snapshot before any
// clone or provider launch. Catalog parsing here validates saved state; only the
// server's named catalog resolver admits a new task.
func prepareProjectTask(s *Settings, sess protocol.Session) error {
	if len(sess.ProjectSnapshot) == 0 {
		if len(sess.CommonRules) != 0 || s.RetainedCommonRules {
			return commonrules.ErrRefused
		}
		return nil
	}
	snapshot, err := acceptedProjectTask(*s, sess)
	if err != nil {
		return err
	}
	if _, err := StoreProjectSnapshot(*s, snapshot); err != nil {
		return err
	}
	if err := prepareCommonTask(*s, sess); err != nil {
		return err
	}
	s.TaskRepositoryURL = snapshot.Selected().URL()
	return nil
}

func acceptedProjectTask(s Settings, sess protocol.Session) (projectcatalog.Snapshot, error) {
	snapshot, err := projectcatalog.ParseSnapshot(sess.ProjectSnapshot)
	if err != nil {
		return projectcatalog.Snapshot{}, errors.New("invalid accepted project snapshot")
	}
	repo := snapshot.Selected()
	parts := strings.Split(repo.GitHub, "/")
	if repo.Name != sess.Repo || repo.DefaultBranch != sess.Base || len(parts) != 2 || s.RemoteBase != "https://github.com/"+parts[0] {
		return projectcatalog.Snapshot{}, errors.New("accepted project snapshot does not bind the configured clone and base")
	}
	return snapshot, nil
}

func providerProjectArgs(s Settings, sess protocol.Session, guard string, resumes ...bool) ([]string, error) {
	if len(sess.ProjectSnapshot) == 0 {
		return []string{claudeValueFlags[claudeFlagAppendSystemPrompt], guard}, nil
	}
	snapshot, err := projectcatalog.ParseSnapshot(sess.ProjectSnapshot)
	if err != nil {
		return nil, err
	}
	path, err := StoreProjectSnapshot(s, snapshot)
	if err != nil {
		return nil, err
	}
	if len(sess.CommonRules) != 0 {
		rules, err := readSavedProjectRules(path, snapshot)
		if err != nil {
			return nil, err
		}
		resume := len(resumes) > 0 && resumes[0]
		return retainedCommonArgs(s, sess, guard, resume, string(rules))
	}
	if sess.Agent == protocol.AgentClaude {
		return ProjectRuleInputs(sess.Agent, path, "", guard, snapshot)
	}
	developer, fallbacks, err := codexConfiguredInstructions(s)
	if err != nil {
		return nil, err
	}
	rules, err := readSavedProjectRules(path, snapshot)
	if err != nil {
		return nil, err
	}
	return projectRuleInputs(sess.Agent, path, developer, guard, snapshot, string(rules), fallbacks...)
}

// Read native configuration without rewriting it. A configured native profile
// can contribute developer text and fallback discovery just like the root.
func codexConfiguredInstructions(s Settings) (string, []string, error) {
	developer, fallbacks, _, err := codexConfiguredInputs(s)
	return developer, fallbacks, err
}

func codexConfiguredInputs(s Settings) (string, []string, int, error) {
	return codexConfiguredInputsAt(filepath.Join(s.CodexHome, "config.toml"))
}

type codexInstructionInputs struct {
	Developer   string   `toml:"developer_instructions"`
	Fallbacks   []string `toml:"project_doc_fallback_filenames"`
	DocMaxBytes *int     `toml:"project_doc_max_bytes"`
}

type codexInstructionConfig struct {
	codexInstructionInputs
	Profile  string                            `toml:"profile"`
	Profiles map[string]codexInstructionInputs `toml:"profiles"`
}

func readCodexInstructionConfig(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 256<<10 {
		return nil, errors.New("native Codex configuration type or size is unconfirmed")
	}
	return io.ReadAll(io.LimitReader(f, (256<<10)+1))
}

func codexConfiguredInputsAt(path string) (string, []string, int, error) {
	data, err := readCodexInstructionConfig(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, 0, nil
	}
	if err != nil {
		return "", nil, 0, errors.New("native Codex configuration is unreadable")
	}
	return codexConfiguredInputsBytes(data)
}

func decodeCodexInstructionConfig(data []byte) (codexInstructionConfig, error) {
	var cfg codexInstructionConfig
	if len(data) > 256<<10 || toml.Unmarshal(data, &cfg) != nil {
		return cfg, errors.New("native Codex configuration is invalid or exceeds its bound")
	}
	if _, ok := cfg.Profiles[cfg.Profile]; cfg.Profile != "" && !ok {
		return cfg, errors.New("native Codex configuration names an unknown profile")
	}
	return cfg, nil
}

// CodexPublishingFallbacks reads the same mounted Codex source used to
// render agentd's configuration. Protect every configured profile.
func CodexPublishingFallbacks(path string) ([]string, error) {
	data, err := readCodexInstructionConfig(path)
	if err != nil {
		return nil, errors.New("the mounted agentd Codex configuration is unreadable")
	}
	cfg, err := decodeCodexInstructionConfig(data)
	if err != nil {
		return nil, err
	}
	fallbacks := protocol.CodexProjectFallbacks(cfg.Fallbacks)
	for _, p := range cfg.Profiles {
		fallbacks = append(fallbacks, p.Fallbacks...)
	}
	return fallbacks, nil
}

func codexConfiguredInputsBytes(data []byte) (string, []string, int, error) {
	cfg, err := decodeCodexInstructionConfig(data)
	if err != nil {
		return "", nil, 0, err
	}
	if cfg.Profile != "" {
		p := cfg.Profiles[cfg.Profile]
		if p.Developer != "" {
			cfg.Developer = p.Developer
		}
		if p.DocMaxBytes != nil {
			cfg.DocMaxBytes = p.DocMaxBytes
		}
		if p.Fallbacks != nil {
			cfg.Fallbacks = p.Fallbacks
		}
	}
	docMax := 0
	if cfg.DocMaxBytes != nil {
		docMax = *cfg.DocMaxBytes
	}
	return cfg.Developer, cfg.Fallbacks, docMax, nil
}

var codexUnset = []string{
	"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "CODEX_AUTH_JSON", "CODEX_AUTH_TOKEN", "OPENAI_AUTH_TOKEN",
	"OPENAI_ACCESS_TOKEN", "CHATGPT_ACCESS_TOKEN", "OPENAI_REFRESH_TOKEN", "CHATGPT_REFRESH_TOKEN", "CODEX_REFRESH_TOKEN",
	"OPENAI_BASE_URL", "OPENAI_API_BASE", "OPENAI_ORGANIZATION", "OPENAI_PROJECT", "CODEX_HOME", "CODEX_LOGIN_URL", "CODEX_REFRESH_TOKEN_URL_OVERRIDE", "CODEX_APP_SERVER_LOGIN_CLIENT_ID",
	"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CONFIG_DIR", "AGENTD_OAUTH_ACCOUNT_FILE", "AGENTD_CODEX_ACCESS_FILE",
	"AGENTD_CODEX_REFRESH_TOKEN_FILE", "CODEX_AUTH_FILE", "OPENAI_AUTH_FILE",
}

func managedCodexAdmission(s Settings, sess protocol.Session, now time.Time) error {
	if !s.ManagedCodexTasks || sess.Mode != protocol.ModeTask || len(sess.ProjectSnapshot) == 0 {
		return errors.New("managed codex tasks are disabled or lack an accepted project snapshot")
	}
	if err := protocol.ValidateCodexEffort(sess.Model, sess.Effort); err != nil {
		return err
	}
	if sess.SessionUID == "" || (sess.Workspace != nil && sess.Workspace.SessionUID != sess.SessionUID) {
		return errors.New("managed Codex requires the existing Session UID")
	}
	if err := prepareProjectTask(&s, sess); err != nil {
		return err
	}
	if sess.MaxTurns() != 0 {
		return errors.New("native Codex exec has no exact max-turns contract; use limits.timeout")
	}
	if s.CodexAccessFile == "" || SyncCodexAccess(s, now) != nil {
		return ErrCodexAccess
	}
	if noSymlinkComponents(s.CodexHome) != nil {
		return errors.New("managed Codex requires a private provider home")
	}
	return nil
}

func buildCodexLaunch(s Settings, sess protocol.Session, ws protocol.Workspace, first *Launch, bootID string, now time.Time) (Launch, error) {
	if err := managedCodexAdmission(s, sess, now); err != nil {
		return Launch{}, err
	}
	guard := taskGuard(ws, s.WorkDir())
	if sess.Workspace != nil {
		guard = sharedGuard(ws, true)
	}
	ordinaryInstructions := s.CoordinatorInstructions && !s.ManagedChildDecisions && sess.Workspace == nil && first == nil &&
		sess.Mode == protocol.ModeTask && protocol.ValidTaskBudgetIdentifier(sess.SessionUID) && protocol.ValidTaskBudgetIdentifier(s.PodUID)
	if s.ManagedChildDecisions {
		guard += "\n\n" + managedChildDecisionGuard
		if s.CoordinatorInstructions {
			guard += "\n\n" + nativeInstructionPullGuidance
		}
	} else if ordinaryInstructions {
		guard += "\n\n" + ordinaryInstructionPullGuidance
	}
	if first != nil {
		if err := validateCommonResume(s, sess, *first); err != nil {
			return Launch{}, err
		}
	}
	projectArgs, err := providerProjectArgs(s, sess, guard, first != nil)
	if err != nil {
		return Launch{}, err
	}
	l := Launch{Provider: protocol.AgentCodex, Session: sess.Name, SessionUID: sess.SessionUID, Dir: ws.Worktree,
		Env: []string{"CODEX_HOME=" + s.CodexHome}, Unset: append(append([]string{}, unsetForAgent...), codexUnset...),
		LogPath: s.LogPath(sess.Name), EventsPath: s.statePath(eventsFile), BootID: bootID, CreatedAt: now.UTC()}
	if s.ManagedChildDecisions {
		if sess.Workspace == nil || s.PodUID == "" {
			return Launch{}, errors.New("managed child decisions require an exact shared task and Pod binding")
		}
		id, err := newUUID()
		if err != nil {
			return Launch{}, err
		}
		l.NativeInvocationID, l.PodUID, l.ChildDecisions = id, s.PodUID, true
		l.CoordinatorInstructions = s.CoordinatorInstructions
	} else if ordinaryInstructions {
		l.PodUID = s.PodUID
		l.CoordinatorInstructions = true
	}
	if sess.CaptureOutput && first == nil {
		if sess.Validate() != nil || !apiv1.ValidContextUID(s.PodUID) {
			return Launch{}, errors.New("managed capture requires original task and pod")
		}
		l.CaptureOutput, l.CaptureModel, l.PodUID = true, sess.Model, s.PodUID
	}
	argv := []string{s.CodexBin, "exec", "--json", "--color", "never"}
	if first != nil {
		if !first.NativeThreadConfirmed || first.Provider != protocol.AgentCodex || first.Session != sess.Name || first.SessionUID != sess.SessionUID || first.Dir != ws.Worktree || !nativeThreadID.MatchString(first.ConversationID) {
			return Launch{}, errors.New("native Codex identity or worktree is uncertain; the initial prompt cannot be replayed")
		}
		// Existing task-resume behavior returns the confirmed conversation in
		// its native TUI with no prompt, matching Claude's resume contract.
		argv = []string{s.CodexBin, "resume", first.ConversationID, "--no-daemon"}
		l.ConversationID, l.TUI, l.Resume, l.NativeThreadConfirmed = first.ConversationID, true, true, true
		// Preserve the first immutable Session owner and bind this resumed
		// invocation to its current pod only when the original pod was bound.
		if first.PodUID != "" && apiv1.ValidContextUID(s.PodUID) {
			l.PodUID = s.PodUID
		}
	} else {
		l.Prompt, l.Timeout = sess.Prompt, sess.TimeoutDuration()
	}
	argv = append(argv, "--model", sess.Model, "--dangerously-bypass-approvals-and-sandbox",
		"-c", `model_provider="openai"`, "-c", `openai_base_url=""`, "-c", `chatgpt_base_url="https://chatgpt.com/backend-api/"`, "-c", `forced_login_method="chatgpt"`, "-c", `cli_auth_credentials_store="file"`)
	if sess.Effort != "" {
		value, _ := json.Marshal(sess.Effort)
		argv = append(argv, "-c", "model_reasoning_effort="+string(value))
	}
	l.Argv = append(argv, projectArgs...)
	l.CommonInputs, err = commonLaunchBinding(s, sess)
	if err != nil {
		return Launch{}, err
	}
	if first == nil {
		if err := bindInitialUsage(&l, sess, s.PodUID); err != nil {
			return Launch{}, err
		}
	}
	return l, nil
}

// Version checks do not authenticate or contact a provider. A changed native
// JSONL contract is refused before the task process is spawned.
func verifyManagedCodexCLI(l Launch) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.Argv[0], "--version")
	cmd.Env = agentEnv(os.Environ(), l)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "codex-cli "+managedCodexVersion {
		return errors.New("managed Codex requires pinned native CLI " + managedCodexVersion)
	}
	return nil
}

// afterCodexThreadIdentity is nil in production. Tests use it to pause after
// the live thread fields change and before the launch file is replaced.
var afterCodexThreadIdentity func()

// persistCodexThread makes the first launch's native identity durable before
// acknowledging it in the readable stream. A second, different identity is an
// ambiguity, never a new conversation or a reason to replay the prompt.
func persistCodexThread(path string, l *Launch, id string) error {
	if !nativeThreadID.MatchString(id) || l.ConversationID != "" {
		return errors.New("unexpected native Codex thread identity")
	}
	l.ConversationID, l.NativeThreadConfirmed = id, true
	// Nil outside tests. A test can observe that the live fields changed
	// before the durable write, while registration still holds its snapshot.
	if afterCodexThreadIdentity != nil {
		afterCodexThreadIdentity()
	}
	if err := writeWorkspaceJSON(path, *l); err != nil {
		l.ConversationID, l.NativeThreadConfirmed = "", false
		return fmt.Errorf("native thread receipt is not durable: %w", err)
	}
	return nil
}
