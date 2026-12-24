package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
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
	// The CLI gives the command time to exit on its own deadline.
	claudeWakeCommandLimit   = claudeWakeLimit + 5*time.Minute
	claudeWakeTranscriptWait = 10 * time.Second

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
	Version          int       `json:"version"`
	Generation       uint64    `json:"generation"`
	WrittenAt        time.Time `json:"writtenAt"`
	ConfirmedAt      time.Time `json:"confirmedAt"`
	AccountChange    uint64    `json:"accountChange,omitempty"`
	AccountSince     time.Time `json:"accountSince,omitzero"`
	Ready            bool      `json:"ready"`
	Rejected         bool      `json:"rejected"`
	LegacyGeneration uint64    `json:"legacyGeneration,omitempty"`
	LegacyThrough    time.Time `json:"legacyThrough,omitzero"`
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
	ctx, cancel := context.WithTimeout(ctx, claudeWakeLimit)
	defer cancel()
	watch := claudeWakeWatch{dir: args[1], id: args[3], callback: callback}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		if ctx.Err() != nil {
			return 1
		}
		switch watch.check(time.Now().UTC()) {
		case wakeStop:
			return 1
		case wakeClaimed:
			if ctx.Err() != nil {
				return 1
			}
			if _, err := io.WriteString(stderr, claudeWakeNotice+"\n"); err != nil {
				return 1
			}
			return 2
		}
		select {
		case <-ctx.Done():
			return 1
		case <-tick.C:
		}
	}
}

type claudeWakeStep uint8

const (
	wakeStop claudeWakeStep = iota
	wakeWait
	wakeClaimed
)

type claudeWakeWatch struct {
	dir, id  string
	callback claudeWakeCallback
	failure  lastTurn
	entered  time.Time
}

func (w *claudeWakeWatch) check(now time.Time) claudeWakeStep {
	if w.entered.IsZero() {
		w.entered = now
	}
	if w.failure.Revoked && !now.Before(w.failure.At.Add(claudeWakeLimit)) {
		return wakeStop
	}
	file, err := openClaudeWakeLogin(w.dir, false)
	if errors.Is(err, errClaudeWakeBusy) {
		return wakeWait
	}
	if err != nil {
		return wakeStop
	}
	defer func() { _ = file.Close() }()
	login, err := readClaudeWakeLogin(file)
	if err != nil {
		return wakeStop
	}
	var launch claudeWakeLaunch
	if readClaudeWakeJSON(w.dir, claudeWakeLaunchFile, &launch) != nil ||
		!launch.matches(w.id, w.callback) || !launch.FileLogin || !pidAlive(launch.Runner) {
		return wakeStop
	}
	// A resume callback can arrive just after Start and before run-agent has
	// recorded the CLI PID. That handoff must resolve before any claim.
	if launch.CLI.Pid == 0 && now.Sub(launch.StartedAt) < claudeWakeHookDelay {
		return wakeWait
	}
	if !pidAlive(launch.CLI) {
		return wakeStop
	}

	turn := claudeWakeLastTurn(launch)
	// On the pinned CLI StopFailure can run before the final assistant entry
	// reaches the transcript. Give that entry a short window to appear.
	if !turn.Revoked && !w.failure.Revoked && w.callback.Event == "StopFailure" &&
		now.Sub(w.entered) < claudeWakeTranscriptWait {
		return wakeWait
	}
	if !turn.Revoked || !conversationIDPattern.MatchString(turn.ID) || turn.At.IsZero() ||
		!now.Before(turn.At.Add(claudeWakeLimit)) ||
		(w.callback.Event == "StopFailure" && turn.At.Before(launch.StartedAt)) {
		return wakeStop
	}
	if w.failure.Revoked && w.failure != turn {
		return wakeStop
	}
	firstCheck := !w.failure.Revoked
	w.failure = turn
	eligible := login.permits(turn, now)
	if !firstCheck && !eligible {
		return wakeWait
	}
	claims, err := readClaudeWakeClaims(w.dir, launch.Conversation)
	if err != nil {
		return wakeStop
	}
	claims.prune(turn.ID, now)
	failure := claims.Failures[turn.ID]
	if failure.Generation != 0 || (!failure.At.IsZero() && !failure.At.Equal(turn.At)) {
		return wakeStop
	}
	watcher := agentPid{Pid: os.Getpid(), Start: procStartTime(os.Getpid())}
	if watcher.Start == "" {
		return wakeStop
	}
	if failure.Watching == launch.ID && failure.Watcher != watcher && pidAlive(failure.Watcher) {
		return wakeStop
	}
	if failure.Watching != launch.ID || failure.Watcher != watcher {
		failure.At = turn.At
		failure.Watching = launch.ID
		failure.Watcher = watcher
		claims.Failures[turn.ID] = failure
		if claims.save(w.dir) != nil {
			return wakeStop
		}
	}
	if !eligible || claims.Generation >= login.Generation ||
		claudeWakeTranscriptRejected(launch, login.WrittenAt, now) {
		return wakeWait
	}

	// Recheck the exact failure after scanning for newer-generation refusals.
	// The login lock serializes this claim with a new launch and a new write.
	if !pidAlive(launch.CLI) || claudeWakeLastTurn(launch) != turn {
		return wakeStop
	}
	failure.Generation, failure.ClaimedAt = login.Generation, now
	claims.Generation = login.Generation
	claims.Failures[turn.ID] = failure
	if claims.save(w.dir) != nil || !pidAlive(launch.CLI) || claudeWakeLastTurn(launch) != turn {
		return wakeStop
	}
	return wakeClaimed
}

func claudeWakeTranscriptRejected(launch claudeWakeLaunch, writtenAt, now time.Time) bool {
	settings := Settings{ClaudeConfigDir: launch.ConfigDir}
	l := Launch{Dir: launch.Dir, ConversationID: launch.Conversation}
	for _, observation := range readClaudeAuthObservations(settings, l, now.Add(rejectionSkew)) {
		if observation.Rejected && rejectionMayFollowWrite(observation, writtenAt) {
			return true
		}
	}
	return false
}

func claudeWakeLastTurn(launch claudeWakeLaunch) lastTurn {
	path := launch.transcriptPath()
	dir, err := portalOpenDirectory(filepath.Dir(path))
	if err != nil {
		return lastTurn{}
	}
	defer func() { _ = dir.Close() }()
	tail := readClaudeAuthTail(dir, filepath.Base(path), transcriptTailBytes)
	if !bytes.HasSuffix(tail, []byte{'\n'}) {
		return lastTurn{}
	}
	// A compaction is a new boundary even if Claude kept the same session ID.
	// An entry copied across it cannot take over the preceding failure.
	var compactedAt time.Time
	for line := range bytes.SplitSeq(tail, []byte{'\n'}) {
		if !bytes.Contains(line, []byte(`"compact_boundary"`)) {
			continue
		}
		var boundary struct {
			Type      string `json:"type"`
			Subtype   string `json:"subtype"`
			Timestamp string `json:"timestamp"`
		}
		if json.Unmarshal(line, &boundary) == nil && boundary.Type == "system" && boundary.Subtype == "compact_boundary" {
			parsed, err := time.Parse(time.RFC3339Nano, boundary.Timestamp)
			if err != nil {
				return lastTurn{}
			}
			compactedAt = parsed
		}
	}
	turn := classifyTranscript(tail)
	if !compactedAt.IsZero() && (!turn.At.After(compactedAt) || !turn.RequestAt.After(compactedAt)) {
		return lastTurn{}
	}
	return turn
}
