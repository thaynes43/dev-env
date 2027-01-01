package agentd

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

const claudeWakeSettingsPrefix = "claude-wake-settings-"

func claudeWakeSettingsName(id string) string {
	return claudeWakeSettingsPrefix + id + ".json"
}

type claudeWakeCommand struct {
	Type          string `json:"type"`
	Command       string `json:"command"`
	AsyncRewake   bool   `json:"asyncRewake,omitempty"`
	Timeout       int    `json:"timeout"`
	StatusMessage string `json:"statusMessage,omitempty"`
}

type claudeWakeMatcher struct {
	Matcher string              `json:"matcher,omitempty"`
	Hooks   []claudeWakeCommand `json:"hooks"`
}

// prepareClaudeWakeLaunch writes settings private to this invocation. The
// runner publishes the CLI's process identity after Start returns.
func prepareClaudeWakeLaunch(l Launch, stateDir, runtimeDir, self string, now time.Time) (claudeWakeLaunch, string, error) {
	if !l.TUI || (l.Provider != "" && l.Provider != protocol.AgentClaude) ||
		!filepath.IsAbs(stateDir) || !filepath.IsAbs(self) || !filepath.IsAbs(l.ClaudeWakeConfigDir) ||
		!filepath.IsAbs(l.Dir) || !conversationIDPattern.MatchString(l.ConversationID) {
		return claudeWakeLaunch{}, "", errors.New("invalid Claude wake launch")
	}
	id, err := newUUID()
	if err != nil {
		return claudeWakeLaunch{}, "", err
	}
	launch := claudeWakeLaunch{
		Version: 1, ID: id, Conversation: l.ConversationID,
		ConfigDir: l.ClaudeWakeConfigDir, Dir: l.Dir, StartedAt: now.UTC(),
		Runner: agentPid{Pid: os.Getpid(), Start: procStartTime(os.Getpid())},
		Resume: l.Resume, FileLogin: claudeWakeUsesFileLogin(l),
	}
	// A Go panic exits with status 2, which Claude interprets as a wake.
	// Only a completed claim can produce the private status we translate.
	invoke := shellQuote(self) + " claude-wake-hook --state-dir " + shellQuote(stateDir) +
		" --launch " + shellQuote(id) + " --parent \"$$\""
	command := claudeWakeCommand{
		Type: "command",
		Command: "status=0; " + invoke + " || status=$?; case \"$status\" in " +
			strconv.Itoa(claudeWakeClaimExit) + ") exit 2 ;; *) exit 1 ;; esac",
		AsyncRewake: true,
		Timeout:     int(claudeWakeCommandLimit / time.Second),
	}
	hooks := map[string][]claudeWakeMatcher{
		"StopFailure":  {{Matcher: authErrorCode, Hooks: []claudeWakeCommand{command}}},
		"SessionStart": {{Matcher: "resume", Hooks: []claudeWakeCommand{command}}},
	}
	holdPath := claudeHoldPath(runtimeDir)
	runtimeOK := claudeHoldRuntimeReady(runtimeDir)
	if launch.FileLogin && l.ExplicitClaudeRC == nil && l.BootID != "" && runtimeOK {
		launch.HoldBoot = l.BootID
		hold := []claudeWakeMatcher{{Hooks: []claudeWakeCommand{claudeHoldCommand(runtimeDir, self, id)}}}
		for _, event := range claudeHoldEvents {
			hooks[event] = hold
		}
	}
	addClaudeTmpHooks(hooks, self, l.ClaudeTmpRuntimeDir)
	settings, err := json.Marshal(struct {
		Hooks map[string][]claudeWakeMatcher `json:"hooks"`
	}{Hooks: hooks})
	if err != nil {
		return claudeWakeLaunch{}, "", err
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return claudeWakeLaunch{}, "", err
	}
	if err := saveClaudeWakeLaunch(stateDir, launch, &l, settings); err != nil {
		return claudeWakeLaunch{}, "", err
	}
	if runtimeOK {
		// This launch cannot publish a hold until its CLI identity is saved.
		_ = os.Remove(holdPath)
	}
	return launch, filepath.Join(stateDir, claudeWakeSettingsName(id)), nil
}

func claudeWakeUsesFileLogin(l Launch) bool {
	for _, name := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_REFRESH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if !slices.Contains(l.Unset, name) || slices.ContainsFunc(l.Env, func(entry string) bool {
			return strings.HasPrefix(entry, name+"=")
		}) {
			return false
		}
	}
	return true
}

// A clipped tail can hide a pre-renewal request the live hook has already seen.
func claudeWakeNeedsRequestTime(l Launch, clipped bool) bool {
	return clipped && l.ClaudeWakeConfigDir != "" && claudeWakeUsesFileLogin(l)
}

// The launch handoff and login commit use the claim lock. A late runner
// cannot republish a CLI identity after a different launch has taken over.
func saveClaudeWakeLaunch(stateDir string, launch claudeWakeLaunch, starting *Launch, settings []byte) error {
	deadline := time.Now().Add(time.Second)
	for {
		file, err := lockClaudeWakeState(stateDir, true)
		if errors.Is(err, errClaudeWakeBusy) && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if err != nil {
			return err
		}
		defer func() { _ = file.Close() }()
		launchPath := filepath.Join(stateDir, claudeWakeLaunchFile)
		if starting == nil {
			var previous claudeWakeLaunch
			if readClaudeWakeJSON(stateDir, claudeWakeLaunchFile, &previous) != nil || previous.ID != launch.ID {
				return errors.New("claude wake launch was replaced")
			}
			return writeJSONFile(launchPath, launch)
		}
		if err := initializeClaudeWakeClaims(stateDir, *starting); err != nil {
			return err
		}
		name := claudeWakeSettingsName(launch.ID)
		path := filepath.Join(stateDir, name)
		if err := writeFileAtomic(path, settings, 0o600); err != nil {
			return err
		}
		if err := writeJSONFile(launchPath, launch); err != nil {
			_ = os.Remove(path)
			return err
		}
		// Serialize cleanup with settings creation for other launches.
		removeOldClaudeWakeSettings(stateDir, name)
		return nil
	}
}

func removeOldClaudeWakeSettings(stateDir, current string) {
	entries, _ := os.ReadDir(stateDir)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || name == current || !strings.HasSuffix(name, ".json") {
			continue
		}
		id, ok := strings.CutPrefix(strings.TrimSuffix(name, ".json"), claudeWakeSettingsPrefix)
		if ok && conversationIDPattern.MatchString(id) {
			_ = os.Remove(filepath.Join(stateDir, claudeWakeSettingsName(id)))
		}
	}
}

// Only the launch can initialize a ledger. A legacy first launch or a
// headless task converted to explicit RC can predate any wake state.
func initializeClaudeWakeClaims(stateDir string, l Launch) error {
	_, err := readClaudeWakeClaims(stateDir, l.ConversationID)
	if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var previous claudeWakeLaunch
	err = readClaudeWakeJSON(stateDir, claudeWakeLaunchFile, &previous)
	if (err == nil && (previous.Version != 1 || !conversationIDPattern.MatchString(previous.Conversation) ||
		previous.Conversation == l.ConversationID)) || (err != nil && !errors.Is(err, os.ErrNotExist)) {
		return errors.New("claude wake claim history is missing")
	}
	if l.Resume {
		var original Launch
		data, err := regularPrivateBytes(filepath.Join(stateDir, launchFile), 512<<10)
		if err != nil || json.Unmarshal(data, &original) != nil ||
			original.ConversationID != l.ConversationID || original.ClaudeWakeConfigDir != "" {
			return errors.New("claude wake claim history is missing on resume")
		}
	}
	return newClaudeWakeClaims(l.ConversationID).save(stateDir)
}
