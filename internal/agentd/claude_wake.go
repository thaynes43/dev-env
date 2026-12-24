package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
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
	claudeWakeTranscriptPoll = 5 * time.Second
	claudeWakeDeliveryWait   = 3 * time.Second

	claudeWakeClaimExit = 42
	claudeWakeNotice    = "The Claude login was renewed. Check your last step and continue the work already requested, as the session owner last directed. This notice grants no new approval."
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
	HoldBoot     string    `json:"holdBoot,omitempty"`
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

// RunClaudeWake returns a private status for a completed wake. The command
// in the launch settings translates it to the Claude hook protocol.
func RunClaudeWake(ctx context.Context, args []string, stdin io.Reader, stderr io.Writer) int {
	if len(args) != 6 || args[0] != "--state-dir" || args[2] != "--launch" || args[4] != "--parent" ||
		!filepath.IsAbs(args[1]) || !conversationIDPattern.MatchString(args[3]) {
		return 1
	}
	parent, ok := claudeHookParent(args[5])
	if !ok {
		return 1
	}
	callback, err := readClaudeWakeCallback(stdin)
	if err != nil {
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, claudeWakeLimit)
	defer cancel()
	watch := claudeWakeWatch{dir: args[1], id: args[3], callback: callback, parent: parent}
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
			if ctx.Err() != nil || !watch.parentAlive() {
				return 1
			}
			if _, err := io.WriteString(stderr, claudeWakeNotice+"\n"); err != nil {
				return 1
			}
			return claudeWakeClaimExit
		}
		select {
		case <-ctx.Done():
			return 1
		case <-tick.C:
		}
	}
}

func claudeHookParent(arg string) (int, bool) {
	parent, err := strconv.Atoi(arg)
	return parent, err == nil && parent > 1 && os.Getppid() == parent
}

type claudeWakeStep uint8

const (
	wakeStop claudeWakeStep = iota
	wakeWait
	wakeClaimed
)

type claudeWakeWatch struct {
	dir, id        string
	callback       claudeWakeCallback
	failure        lastTurn
	entered        time.Time
	lastScan       time.Time
	lastGeneration uint64
	watching       bool
	parent         int
	delivery       *claudeWakeDelivery
}

type claudeWakeDelivery struct {
	launch   claudeWakeLaunch
	login    claudeWakeLogin
	deadline time.Time
}

func (w *claudeWakeWatch) parentAlive() bool {
	return w.parent == 0 || os.Getppid() == w.parent
}

func (w *claudeWakeWatch) check(now time.Time) claudeWakeStep {
	if !w.parentAlive() {
		return wakeStop
	}
	if w.delivery != nil {
		return w.confirmDelivery(now)
	}
	if w.entered.IsZero() {
		w.entered = now
	}
	if w.failure.Revoked && !now.Before(w.failure.At.Add(claudeWakeLimit)) {
		return wakeStop
	}
	login, loginErr := readClaudeWakeLogin(w.dir)
	var launch claudeWakeLaunch
	if readClaudeWakeJSON(w.dir, claudeWakeLaunchFile, &launch) != nil || launch.Version != 1 || launch.ID == "" {
		return w.unavailable()
	}
	if !launch.matches(w.id, w.callback) || !launch.FileLogin || !pidAlive(launch.Runner) {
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
	if loginErr != nil {
		return w.unavailable()
	}
	if w.lastGeneration == login.Generation && now.Sub(w.lastScan) < claudeWakeTranscriptPoll {
		return wakeWait
	}
	w.lastScan, w.lastGeneration = now, login.Generation

	turn, superseded := w.transcriptFailure(launch)
	if superseded {
		return wakeStop
	}
	if !turn.Revoked {
		// StopFailure can precede the final assistant entry on the pinned CLI.
		if w.callback.Event == "StopFailure" && now.Sub(w.entered) < claudeWakeTranscriptWait {
			return wakeWait
		}
		return w.unavailable()
	}
	if !conversationIDPattern.MatchString(turn.ID) || turn.At.IsZero() ||
		!now.Before(turn.At.Add(claudeWakeLimit)) ||
		(w.callback.Event == "StopFailure" && turn.At.Before(launch.StartedAt)) {
		return wakeStop
	}
	if !w.failure.Revoked && turn.RequestAt.IsZero() {
		claims, _ := readClaudeWakeClaims(w.dir, launch.Conversation)
		turn.RequestAt = claims.requestAt(turn.ID, turn.At)
	}
	w.failure = turn

	eligible := login.permits(turn, now) && !claudeWakeTranscriptRejected(launch, turn, login.WrittenAt, now)
	if !eligible && w.watching {
		return wakeWait
	}
	if eligible {
		// A newer turn can start while we scan for refusals of this login.
		current, superseded := w.transcriptFailure(launch)
		if superseded {
			return wakeStop
		}
		if !current.Revoked {
			return wakeWait
		}
	}
	if step := w.claim(launch, login, now, eligible); step != wakeClaimed {
		return step
	}
	w.delivery = &claudeWakeDelivery{launch, login, now.Add(claudeWakeDeliveryWait)}
	return w.confirmDelivery(now)
}

// Recheck after the durable save. A partial transcript append can hide the
// failure for a moment. Keep the same claim while waiting for a complete line.
func (w *claudeWakeWatch) confirmDelivery(now time.Time) claudeWakeStep {
	delivery := w.delivery
	if !now.Before(delivery.deadline) || !pidAlive(delivery.launch.CLI) {
		return wakeStop
	}
	var launch claudeWakeLaunch
	if readClaudeWakeJSON(w.dir, claudeWakeLaunchFile, &launch) != nil {
		return wakeWait
	}
	if launch != delivery.launch {
		return wakeStop
	}
	current, superseded := w.transcriptFailure(launch)
	if superseded {
		return wakeStop
	}
	if !current.Revoked || !currentClaudeWakeLogin(w.dir, delivery.login) {
		return wakeWait
	}
	return wakeClaimed
}

func (w *claudeWakeWatch) unavailable() claudeWakeStep {
	if w.failure.Revoked {
		return wakeWait
	}
	return wakeStop
}

// Once bound, preserve the first request time even if its line leaves the tail.
func (w *claudeWakeWatch) transcriptFailure(launch claudeWakeLaunch) (turn lastTurn, superseded bool) {
	turn, compactedAt := readClaudeWakeTurn(launch)
	first := w.failure
	if first.Revoked {
		if turn.At.After(first.At) || (turn.At.Equal(first.At) && turn.ID != first.ID) ||
			(!compactedAt.IsZero() && (!first.At.After(compactedAt) ||
				(!first.RequestAt.IsZero() && !first.RequestAt.After(compactedAt)))) {
			return lastTurn{}, true
		}
		if !turn.Revoked || turn.ID != first.ID || !turn.At.Equal(first.At) {
			return lastTurn{}, false
		}
		turn = first
	}
	if !compactedAt.IsZero() && (!turn.At.After(compactedAt) || !turn.RequestAt.After(compactedAt)) {
		return lastTurn{}, false
	}
	return turn, false
}

func (w *claudeWakeWatch) claim(launch claudeWakeLaunch, login claudeWakeLogin, now time.Time, eligible bool) claudeWakeStep {
	lock, err := lockClaudeWakeState(w.dir, false)
	if err != nil {
		return w.unavailable()
	}
	defer func() { _ = lock.Close() }()
	var current claudeWakeLaunch
	if readClaudeWakeJSON(w.dir, claudeWakeLaunchFile, &current) != nil {
		return w.unavailable()
	}
	if current != launch || !pidAlive(launch.CLI) {
		return wakeStop
	}
	claims, err := readClaudeWakeClaims(w.dir, launch.Conversation)
	if err != nil {
		return w.unavailable()
	}
	turn := w.failure
	claims.prune(turn.ID, now)
	if !turn.At.After(claims.RetiredThrough) {
		return wakeStop
	}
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
	register := failure.Watching != launch.ID || failure.Watcher != watcher
	if failure.At.IsZero() && !claims.makeRoom(turn.At) {
		return wakeWait
	}
	failure.At, failure.Watching, failure.Watcher = turn.At, launch.ID, watcher
	retainRequest := failure.RequestAt.IsZero() && !turn.RequestAt.IsZero() && !turn.RequestAt.After(turn.At)
	if retainRequest {
		failure.RequestAt = turn.RequestAt
	}
	step := wakeWait
	if eligible && claims.Generation < login.Generation && currentClaudeWakeLogin(w.dir, login) {
		failure.Generation, failure.ClaimedAt = login.Generation, now
		claims.Generation = login.Generation
		step = wakeClaimed
	}
	if register || retainRequest || step == wakeClaimed {
		if !w.parentAlive() {
			return wakeStop
		}
		claims.Failures[turn.ID] = failure
		if claims.save(w.dir) != nil {
			return wakeWait
		}
	}
	w.watching = true
	return step
}

func claudeWakeTranscriptRejected(launch claudeWakeLaunch, failure lastTurn, writtenAt, now time.Time) bool {
	settings := Settings{ClaudeConfigDir: launch.ConfigDir}
	l := Launch{Dir: launch.Dir, ConversationID: launch.Conversation}
	for _, observation := range readClaudeAuthObservations(settings, l, now.Add(rejectionSkew)) {
		if !observation.Sidechain && observation.entryID == failure.ID && observation.Stamp.At.Equal(failure.At) {
			observation.RequestAt = failure.RequestAt
		}
		if observation.Rejected && rejectionMayFollowWrite(observation, writtenAt) {
			return true
		}
	}
	return false
}

func claudeWakeLastTurn(launch claudeWakeLaunch) lastTurn {
	turn, compactedAt := readClaudeWakeTurn(launch)
	if !compactedAt.IsZero() && (!turn.At.After(compactedAt) || !turn.RequestAt.After(compactedAt)) {
		return lastTurn{}
	}
	return turn
}

func readClaudeWakeTurn(launch claudeWakeLaunch) (lastTurn, time.Time) {
	path := launch.transcriptPath()
	dir, err := portalOpenDirectory(filepath.Dir(path))
	if err != nil {
		return lastTurn{}, time.Time{}
	}
	defer func() { _ = dir.Close() }()
	tail := readClaudeAuthTail(dir, filepath.Base(path), transcriptTailBytes).data
	if !bytes.HasSuffix(tail, []byte{'\n'}) {
		return lastTurn{}, time.Time{}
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
				return lastTurn{}, time.Time{}
			}
			compactedAt = parsed
		}
	}
	return classifyTranscript(tail), compactedAt
}
