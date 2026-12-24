package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// The 401-window continue (plan 03, Story110 T09 increment 2). When the
// keeper's access token is revoked or lapses before agentd merges the next
// generation, the TUI's last turn ends in an authentication error and the CLI
// sits idle. Agentd sends at most one `continue` per applied generation through
// Deliver, and only for a 401 attributed to an older generation. A rejection
// of the applied generation stays eligible for its replacement across polls
// and restarts. Delivery does not prove the retry authenticated successfully.
//
// Signal: the last conversational entry of the session's own transcript
// (projects/*/<conversation id>.jsonl under the Claude config dir). agentd
// holds no turn record of its own for a TUI, so the transcript is the only
// source. The CLI's exact error text is Unknown until the real checkpoint:
// the match below is for the shape a synthetic fixture uses (an assistant
// entry flagged isApiErrorMessage, or one without a real model response whose
// text starts "API Error", naming a revoked or expired OAuth token) and is the
// one thing to confirm there.
//
// Never twice: claude-continue.json records the generation, outcome and evaluation
// cutoff. A first healthy evaluation establishes a skipped baseline. A newer
// generation observed without an eligible error stays waiting with the prior
// cutoff, across polls and restarts, so a delayed transcript entry is not lost.
// Sending is persisted before Deliver; sending and sent are terminal for that
// generation, including an uncertain send. Only a confirmed failure before the
// paste is retried. A last user turn or an agent not yet running decides nothing.

const (
	continueReceiptFile = "claude-continue.json"
	continueHoldLogFile = "claude-continue-hold-log.json"
	// transcriptTailBytes bounds how much of the transcript's end is read.
	transcriptTailBytes = 256 << 10
	// continueFrom is the sender Deliver names; it is not a session, so no reply hint.
	continueFrom = "agentd/claude-login"
	continueText = "agentd applied a keeper-provided Claude login generation and observed an authentication error in this session. Please retry the work once with the available login. If authentication still fails, report the blocker; do not change credentials or start another login."
)

var conversationIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// authErrorMarkers are lower-case fragments of the revoked/expired-token error.
var authErrorMarkers = []string{"oauth token has been revoked", "oauth token has expired", "authentication_error", "please run /login"}

// authErrorCode is the transcript entry's top-level error code for a 401.
const authErrorCode = "authentication_failed"

type continueReceipt struct {
	Generation  uint64    `json:"generation"`
	Outcome     string    `json:"outcome"` // waiting, sending, sent or skipped
	EvaluatedAt time.Time `json:"evaluatedAt"`
}

// lastTurn is the transcript's last conversational entry.
type lastTurn struct {
	Revoked bool
	// User: the last entry is a user turn, a request that may still be in flight.
	User bool
	// APIError: the last entry is an assistant API-error entry of any kind
	// (Revoked is the authentication kind).
	APIError bool
	// Accepted: the last entry is an assistant entry that is not an API error and
	// carries a real model response: a model name other than the CLI's synthetic
	// placeholder and a usage record. That is the only thing that counts as proof
	// the provider accepted a request; a user turn, an error or an entry without
	// them proves nothing. The shape is the synthetic fixture's: the real CLI's is
	// Unknown until a checkpoint, and if it lacks these fields nothing is Accepted
	// and a marker clears only by a newer generation.
	Accepted bool
	At       time.Time
	// RequestAt: for an assistant entry, the timestamp of the nearest earlier
	// non-sidechain user entry (the prompt or the tool_result that triggered the
	// request); zero when none is in the tail. Used to attribute a 401 to the
	// login generation. Only set for an auth error.
	RequestAt time.Time
}

type transcriptEntry struct {
	Type        string `json:"type"`
	IsSidechain bool   `json:"isSidechain"`
	IsAPIError  bool   `json:"isApiErrorMessage"`
	// APIErrorStatus and Error are the CLI's top-level fields on an API error
	// entry. Raw, so a field of an unexpected type never fails the whole line.
	APIErrorStatus json.RawMessage `json:"apiErrorStatus"`
	Error          json.RawMessage `json:"error"`
	Timestamp      string          `json:"timestamp"`
	Message        json.RawMessage `json:"message"`
}

// acceptedResponse: the message names a model other than "<synthetic>" and
// carries a usage record, as a response the provider returned does.
func acceptedResponse(msg json.RawMessage) bool {
	var m struct {
		Model string          `json:"model"`
		Usage json.RawMessage `json:"usage"`
	}
	if json.Unmarshal(msg, &m) != nil {
		return false
	}
	if m.Model == "" || m.Model == "<synthetic>" {
		return false
	}
	// A real response used tokens. An all-zero or empty record is what a locally
	// built error entry carries, so it is not proof the provider answered.
	var raw map[string]json.RawMessage
	if json.Unmarshal(m.Usage, &raw) != nil {
		return false
	}
	var total int64
	for _, k := range []string{"input_tokens", "output_tokens", "cache_creation_input_tokens", "cache_read_input_tokens"} {
		var n int64
		if json.Unmarshal(raw[k], &n) == nil && n > 0 {
			total += n
		}
	}
	return total > 0
}

// entryText joins the text blocks of a message.
func entryText(msg json.RawMessage) string {
	var m struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(msg, &m) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(m.Content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(m.Content, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == "text" {
			b.WriteString(bl.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// classifyTranscript scans the tail from the end for the last user or
// assistant entry outside a sidechain.
func classifyTranscript(tail []byte) lastTurn { return classifyEntries(tail, false) }

// classifyLastAssistant is the same scan for the most recent assistant entry,
// looking past trailing user and tool_result entries.
func classifyLastAssistant(tail []byte) lastTurn { return classifyEntries(tail, true) }

func classifyEntries(tail []byte, assistantOnly bool) lastTurn {
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) == 0 {
			continue
		}
		var e transcriptEntry
		if json.Unmarshal(line, &e) != nil || e.IsSidechain || (e.Type != "user" && e.Type != "assistant") {
			continue
		}
		if assistantOnly && e.Type != "assistant" {
			continue
		}
		t := lastTurn{User: e.Type == "user"}
		t.At, _ = time.Parse(time.RFC3339Nano, e.Timestamp)
		if e.Type == "assistant" {
			text := strings.ToLower(entryText(e.Message))
			// The "API Error" text prefix marks an error only on an entry without a
			// real model response: a reply that quotes an error is still a reply.
			response := acceptedResponse(e.Message)
			if e.IsAPIError || (!response && strings.HasPrefix(strings.TrimSpace(text), "api error")) {
				t.APIError = true
				if string(e.APIErrorStatus) == "401" || string(e.Error) == `"`+authErrorCode+`"` {
					t.Revoked = true
				}
				for _, m := range authErrorMarkers {
					if strings.Contains(text, m) {
						t.Revoked = true
					}
				}
			}
			t.Accepted = !t.APIError && !t.Revoked && response
			if t.Revoked {
				t.RequestAt = requestTime(lines[:i])
			}
		}
		return t
	}
	return lastTurn{}
}

// requestTime is the timestamp of the nearest user entry before the given lines'
// end, outside a sidechain; zero when there is none or it has no timestamp.
func requestTime(before [][]byte) time.Time {
	for i := len(before) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(before[i])
		if len(line) == 0 {
			continue
		}
		var e transcriptEntry
		if json.Unmarshal(line, &e) != nil || e.IsSidechain || e.Type != "user" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
		return at
	}
	return time.Time{}
}

// readTranscriptTail returns the last transcriptTailBytes of the session's
// transcript, a cut first line dropped; false when there is no transcript.
func readTranscriptTail(s Settings, conversationID string) ([]byte, bool) {
	if !conversationIDPattern.MatchString(conversationID) {
		return nil, false
	}
	matches, _ := filepath.Glob(filepath.Join(s.ClaudeConfigDir, "projects", "*", conversationID+".jsonl"))
	for _, path := range matches {
		if raw, ok := readTail(path); ok {
			return raw, true
		}
	}
	return nil, false
}

func readTail(path string) ([]byte, bool) {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	return boundedTranscriptTail(f, fi.Size(), transcriptTailBytes)
}

func boundedTranscriptTail(f *os.File, size, limit int64) ([]byte, bool) {
	cut := size > limit
	if cut {
		if _, err := f.Seek(size-limit, io.SeekStart); err != nil {
			return nil, false
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, false
	}
	if cut {
		i := bytes.IndexByte(raw, '\n')
		if i < 0 {
			return nil, false
		}
		raw = raw[i+1:]
	}
	return raw, true
}

// continueAfterRenewal runs on the poll after the projection sync. It acts
// once per applied generation, and only when the last sync applied cleanly (a
// held-back or refused merge never gets here), the session is a Claude
// remote/local TUI and the last turn's 401 predates the applied login.
func (d *Daemon) continueAfterRenewal(ctx context.Context) {
	if !d.projectsClaude() || d.claudeSyncErr != nil || d.Session.Mode == protocol.ModeTask {
		return
	}
	appliedPath := d.S.statePath("claude-access-generation.json")
	var applied claudeReceipt
	if readJSONFile(appliedPath, &applied) != nil || applied.Generation == 0 {
		return
	}
	receiptPath := d.S.statePath(continueReceiptFile)
	var prev continueReceipt
	havePrev := false
	if err := readJSONFile(receiptPath, &prev); err == nil {
		if prev.Generation > applied.Generation {
			return
		}
		havePrev = true
	} else if !isNotExist(err) {
		// An unreadable receipt could hide a send already made: do nothing.
		return
	}
	if skipContinueForAccount(d.S, applied.Generation, d.now(), havePrev, prev) {
		return
	}
	// Nothing is decided until the agent runs: Deliver would refuse anyway, and
	// no receipt for this generation means the next poll looks again.
	l, ok := currentLaunch(d.S)
	var p agentPid
	if !ok || !l.TUI || readJSONFile(d.S.statePath(pidFile), &p) != nil || !pidAlive(p) {
		return
	}
	now := d.now()
	var turn lastTurn
	if tail, ok := readTranscriptTail(d.S, l.ConversationID); ok {
		turn = classifyTranscript(tail)
	}
	// A user turn last may be a request still in flight on the old token, whose
	// 401 has not been written yet: decide nothing, look again next poll.
	if turn.User {
		return
	}
	if turn.Revoked {
		attribution := attributeClaudeRejection(appliedPath, turn, now)
		if attribution == claudeRejectionCurrent {
			d.logClaudeContinueHold(applied.Generation)
		}
		if attribution != claudeRejectionOlder {
			return
		}
	}
	if havePrev && prev.Generation == applied.Generation && prev.Outcome != "waiting" && prev.Outcome != "skipped" {
		return
	}
	// An error older than the previous evaluation belongs to a generation that
	// was already handled.
	stale := havePrev && !turn.At.IsZero() && !turn.At.After(prev.EvaluatedAt)
	if !turn.Revoked || stale {
		// A replacement may reach the pod before the client records its old-token
		// failure. Keep that generation eligible until a new error arrives. Its
		// prior evaluation cutoff stays fixed: the error may have happened before
		// this observation but not yet reached the transcript. The first observed
		// generation establishes only a baseline; it does not authorize retrying
		// a later failure on its own.
		if havePrev && prev.Generation == applied.Generation {
			return
		}
		outcome := "skipped"
		cutoff := now
		if havePrev {
			outcome = "waiting"
			cutoff = prev.EvaluatedAt
		}
		_ = writeJSONFile(receiptPath, continueReceipt{applied.Generation, outcome, cutoff})
		return
	}
	if writeJSONFile(receiptPath, continueReceipt{applied.Generation, "sending", now}) != nil {
		return
	}
	err := Deliver(ctx, d.R, d.S, d.Session, continueFrom, continueText)
	switch {
	case err == nil:
		_ = writeJSONFile(receiptPath, continueReceipt{applied.Generation, "sent", now})
		d.Log.Info("Claude session continued after the login was renewed")
	case errors.Is(err, ErrNotAddressable), errors.Is(err, errNotSent):
		// Nothing reached the pane: put the earlier receipt back and look again next poll.
		if havePrev {
			_ = writeJSONFile(receiptPath, prev)
		} else {
			_ = os.Remove(receiptPath)
		}
	default:
		// The receipt stays "sending": a send that may have happened is not repeated.
		d.Log.Warn("Claude continue after renewal was not confirmed and will not be repeated")
	}
}

// This file deduplicates the diagnostic across restarts. Holding a 401 leaves
// the continue receipt and its cutoff intact.
func (d *Daemon) logClaudeContinueHold(generation uint64) {
	path := d.S.statePath(continueHoldLogFile)
	var logged uint64
	if err := readJSONFile(path, &logged); err != nil && !isNotExist(err) {
		return
	}
	if logged < generation && writeJSONFile(path, generation) == nil {
		d.Log.Info("Claude login was rejected; waiting for the next login before continuing")
	}
}
