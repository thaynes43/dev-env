package agentd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"time"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

const (
	claudeWakeLaunchFile = "claude-wake-launch.json"
	claudeWakeLoginFile  = "claude-wake-login.json"
	claudeWakeStateSize  = 16 << 10
	claudeWakeInputSize  = 64 << 10
	claudeWakeLimit      = 24 * time.Hour

	claudeWakeNotice = "The Claude login was renewed. Check your last step and continue the work already requested, as the session owner last directed. This notice grants no new approval."
)

type claudeWakeLaunch struct {
	Version      int       `json:"version"`
	ID           string    `json:"id"`
	Conversation string    `json:"conversation"`
	ConfigDir    string    `json:"configDir"`
	Dir          string    `json:"dir"`
	StartedAt    time.Time `json:"startedAt"`
	Runner       agentPid  `json:"runner"`
	CLI          agentPid  `json:"cli"`
	Resume       bool      `json:"resume,omitempty"`
	FileLogin    bool      `json:"fileLogin,omitempty"`
}

type claudeWakeLogin struct {
	Version    int       `json:"version"`
	Generation uint64    `json:"generation"`
	WrittenAt  time.Time `json:"writtenAt"`
}

type claudeWakeCallback struct {
	Event        string `json:"hook_event_name"`
	Error        string `json:"error"`
	Source       string `json:"source"`
	Conversation string `json:"session_id"`
	Transcript   string `json:"transcript_path"`
	AgentID      string `json:"agent_id"`
}

func (l claudeWakeLaunch) transcriptPath() string {
	return filepath.Join(l.ConfigDir, "projects", claudeProjectKey(l.Dir), l.Conversation+".jsonl")
}

func (l claudeWakeLaunch) matches(id string, callback claudeWakeCallback) bool {
	return l.Version == 1 && l.ID == id && conversationIDPattern.MatchString(l.Conversation) &&
		l.Conversation == callback.Conversation && filepath.IsAbs(l.ConfigDir) && filepath.IsAbs(l.Dir) &&
		callback.Transcript == l.transcriptPath() && !l.StartedAt.IsZero() &&
		(callback.Event != "SessionStart" || l.Resume)
}

func readClaudeWakeJSON(dir, name string, dst any) error {
	raw, err := regularPrivateBytes(filepath.Join(dir, name), claudeWakeStateSize)
	if err != nil {
		return err
	}
	return codexauth.DecodeStrict(raw, dst)
}

func readClaudeWakeCallback(stdin io.Reader) (claudeWakeCallback, error) {
	var callback claudeWakeCallback
	raw, err := io.ReadAll(io.LimitReader(stdin, claudeWakeInputSize+1))
	if err != nil || len(raw) > claudeWakeInputSize || json.Unmarshal(raw, &callback) != nil {
		return claudeWakeCallback{}, errors.New("invalid Claude wake callback")
	}
	if callback.AgentID != "" || !conversationIDPattern.MatchString(callback.Conversation) {
		return claudeWakeCallback{}, errors.New("callback is outside the main conversation")
	}
	if (callback.Event != "StopFailure" || callback.Error != authErrorCode) &&
		(callback.Event != "SessionStart" || callback.Source != "resume") {
		return claudeWakeCallback{}, errors.New("unrecognized Claude wake event")
	}
	return callback, nil
}

// RunClaudeWake handles the private hook command. Its exit status is part of
// the Claude hook protocol: only a completed wake may return 2.
func RunClaudeWake(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) int {
	if len(args) != 4 || args[0] != "--state-dir" || args[2] != "--launch" ||
		!filepath.IsAbs(args[1]) || !conversationIDPattern.MatchString(args[3]) {
		return 1
	}
	callback, err := readClaudeWakeCallback(stdin)
	if err != nil {
		return 1
	}
	var launch claudeWakeLaunch
	var login claudeWakeLogin
	if readClaudeWakeJSON(args[1], claudeWakeLaunchFile, &launch) != nil || !launch.matches(args[3], callback) ||
		readClaudeWakeJSON(args[1], claudeWakeLoginFile, &login) != nil || login.Version != 1 ||
		login.Generation == 0 {
		return 1
	}
	return 0
}
