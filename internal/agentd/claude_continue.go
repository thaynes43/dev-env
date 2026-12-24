package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/sessiontitle"
)

// Recovery uses the last main-chain failure, the recorded credential write
// and the CLI's idle prompt. The transcript records a request-start proxy,
// not the token used. A reservation is durable before the first paste and
// belongs to the transcript entry, even if the CLI or agentd restarts.

const (
	continueReceiptFile = "claude-continue.json"
	continueStatePrefix = "claude-continue-"
	// transcriptTailBytes bounds how much of the transcript's end is read.
	transcriptTailBytes = 256 << 10
	// continueFrom names the sender of the automatic message.
	continueFrom = "agentd/claude-login"
	continueText = "agentd applied a keeper-provided Claude login generation and observed an authentication error in this session. Please retry the work once with the available login. If authentication still fails, report the blocker; do not change credentials or start another login."
)

var conversationIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// authErrorMarkers are lower-case fragments of the revoked/expired-token error.
var authErrorMarkers = []string{"oauth token has been revoked", "oauth token has expired", "authentication_error", "please run /login"}

// authErrorCode is the transcript entry's top-level error code for a 401.
const authErrorCode = "authentication_failed"

type continueReceipt struct {
	Version        int       `json:"version,omitempty"`
	Generation     uint64    `json:"generation"`
	Outcome        string    `json:"outcome"` // waiting, sending, sent or skipped
	EvaluatedAt    time.Time `json:"evaluatedAt"`
	UnkeyedThrough time.Time `json:"unkeyedThrough,omitzero"`
}

// lastTurn is the transcript's last conversational entry.
type lastTurn struct {
	ID      string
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
	ID          string `json:"uuid"`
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
		t := lastTurn{ID: e.ID, User: e.Type == "user"}
		t.At, _ = time.Parse(time.RFC3339Nano, e.Timestamp)
		t.At = t.At.UTC()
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
				t.RequestAt = requestTime(lines[:i], false)
			}
		}
		return t
	}
	return lastTurn{}
}

// requestTime returns the nearest preceding user or tool-result timestamp
// on the same chain. A missing or undated request leaves the start unknown.
func requestTime(before [][]byte, sidechain bool) time.Time {
	for i := len(before) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(before[i])
		if len(line) == 0 {
			continue
		}
		var e transcriptEntry
		if json.Unmarshal(line, &e) != nil || e.IsSidechain != sidechain || e.Type != "user" {
			continue
		}
		at, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
		return at.UTC()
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

const (
	continueHeld       = "Claude login was rejected; waiting for the next login before continuing"
	continuePromptHeld = "Claude continue is waiting for an idle and empty prompt"
	continueUnknown    = "Claude continue is waiting for the session owner"
	continueUncertain  = "Claude continue after renewal was not confirmed and will not be repeated"
)

// continueFailure is private state for one failed entry in one conversation.
// A hold does not consume the entry's chance to recover on a later poll.
type continueFailure struct {
	Outcome    string `json:"outcome,omitempty"`
	HoldLogged bool   `json:"holdLogged,omitempty"`
}

func continueFailureName(conversation, entry string) string {
	return continueStatePrefix + "failure-" + conversation + "." + entry + ".json"
}

func readContinueState(path string, dst any) error {
	raw, err := readBounded(path, 4<<10)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, dst)
}

func saveContinueFailure(path string, state continueFailure) error {
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeFileDurable(path, raw, 0o600)
}

func (d *Daemon) continueLaunch() (Launch, agentPid, bool) {
	l, ok := currentLaunch(d.S)
	p := liveCLI(d.S)
	return l, p, ok && l.TUI && l.Session == d.Session.Name && l.SessionUID == d.Session.SessionUID &&
		d.Session.Mode == protocol.ModeRemote && (l.Provider == "" || l.Provider == protocol.AgentClaude) &&
		continueUsesFileLogin(l) && pidAlive(p)
}

func continueUsesFileLogin(l Launch) bool {
	for _, name := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_OAUTH_REFRESH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if !slices.Contains(l.Unset, name) || slices.ContainsFunc(l.Env, func(entry string) bool {
			return strings.HasPrefix(entry, name+"=")
		}) {
			return false
		}
	}
	return true
}

func (d *Daemon) continueAfterRenewal(ctx context.Context) {
	if !d.projectsClaude() || d.claudeSyncErr != nil || d.Session.Mode != protocol.ModeRemote {
		return
	}
	unlock, ok := tryDeliverLock(d.S)
	if !ok {
		return
	}
	defer unlock()

	l, p, ok := d.continueLaunch()
	if !ok {
		return
	}
	var applied claudeReceipt
	if readJSONFile(d.S.statePath("claude-access-generation.json"), &applied) != nil || applied.Generation == 0 {
		return
	}
	// Keep reading the old format. Its cutoff may cover a send whose entry
	// ID was never recorded, including an interrupted paste.
	var prev continueReceipt
	err := readContinueState(d.S.statePath(continueReceiptFile), &prev)
	havePrev := err == nil
	if !havePrev && !isNotExist(err) {
		return
	}
	if havePrev && (prev.Generation == 0 || prev.Generation > applied.Generation || prev.EvaluatedAt.IsZero() || prev.Version > 1) {
		return
	}
	now := d.now()
	if skipContinueForAccount(d.S, applied.Generation, now, havePrev, prev) {
		return
	}
	tail, ok := readTranscriptTail(d.S, l.ConversationID)
	if !ok {
		return
	}
	turn := classifyTranscript(tail)
	if turn.User {
		return
	}
	if !turn.Revoked {
		rememberContinueBaseline(d.S, applied.Generation, now, prev)
		return
	}

	id := turn.ID
	validID := conversationIDPattern.MatchString(id)
	if !validID {
		// Legacy entries lack an ID. Timestamp can deduplicate a diagnostic
		// but can never authorize an attempt.
		id = fmt.Sprintf("undocumented.%d", turn.At.UnixNano())
	}
	path := d.S.statePath(continueFailureName(l.ConversationID, id))
	var state continueFailure
	if err := readContinueState(path, &state); err != nil && !isNotExist(err) {
		return
	}
	switch state.Outcome {
	case "sending":
		// A previous process stopped after reserving the send.
		d.reportUncertainContinue(path, state)
		return
	case "":
	default:
		return
	}

	gen := readClaudeAppliedHistory(d.S, applied.Generation)
	switch attribution := attributeClaudeRejection(gen.CredentialWrittenAt, turn, now); {
	case attribution == claudeRejectionUnknown || !validID:
		d.reportHeldContinue(path, state, continueUnknown)
		return
	case attribution == claudeRejectionCurrent || d.continueGenerationRejected(l, gen, applied.Generation):
		d.reportHeldContinue(path, state, continueHeld)
		return
	}
	unkeyedThrough := continueUnkeyedThrough(prev)
	if !turn.At.After(prev.EvaluatedAt) || (!unkeyedThrough.IsZero() && !turn.RequestAt.After(unkeyedThrough)) {
		return
	}
	d.sendClaudeContinue(ctx, l, p, applied, turn, path, state)
}

// Old receipts named a generation and an evaluation time, not the entry.
// A later response timestamp alone cannot prove this was a different
// failure. Require a request that began after the old evaluation, allowing
// for clock skew. Old waiting receipts can carry a previous send's time.
func continueUnkeyedThrough(prev continueReceipt) time.Time {
	if prev.Version == 0 && (prev.Outcome == "sent" || prev.Outcome == "sending" || prev.Outcome == "waiting") {
		return prev.EvaluatedAt.Add(rejectionSkew)
	}
	return prev.UnkeyedThrough
}

func rememberContinueBaseline(s Settings, generation uint64, now time.Time, prev continueReceipt) {
	if prev.Generation == generation {
		return
	}
	outcome := "skipped"
	if prev.Generation != 0 {
		outcome = "waiting"
		now = prev.EvaluatedAt
	}
	_ = writeJSONFile(s.statePath(continueReceiptFile), continueReceipt{
		Version: 1, Generation: generation, Outcome: outcome, EvaluatedAt: now, UnkeyedThrough: continueUnkeyedThrough(prev),
	})
}

func readClaudeAppliedHistory(s Settings, generation uint64) claudeAuthGeneration {
	h, _, _ := readClaudeAuthHistory(s)
	for _, g := range h.Generations {
		if g.AppliedGeneration == generation {
			return g
		}
	}
	return claudeAuthGeneration{}
}

func (d *Daemon) continueGenerationRejected(l Launch, gen claudeAuthGeneration, generation uint64) bool {
	if gen.RejectionCount > 0 || (d.unpersisted != nil && d.unpersisted.Generation == generation) {
		return true
	}
	marker, status, _ := readRejectionFile(d.S, d.now())
	if status == rejectionValid && marker.Generation == generation {
		return true
	}
	// Include all retained evidence since the credential write, even from a
	// prior launch if agentd stopped before recording the rejection.
	l.CreatedAt = time.Time{}
	for _, o := range readClaudeAuthObservations(d.S, l, d.now().Add(rejectionSkew)) {
		if o.Rejected && rejectionMayFollowWrite(o, gen.CredentialWrittenAt) {
			return true
		}
	}
	return false
}

func (d *Daemon) reportHeldContinue(path string, state continueFailure, line string) {
	if !state.HoldLogged {
		state.HoldLogged = true
		if saveContinueFailure(path, state) == nil {
			d.Log.Info(line)
		}
	}
}

func (d *Daemon) reportUncertainContinue(path string, state continueFailure) {
	state.Outcome = "uncertain"
	if saveContinueFailure(path, state) == nil {
		d.Log.Warn(continueUncertain)
	}
}

func (d *Daemon) continueStillEligible(l Launch, p agentPid, applied claudeReceipt, turn lastTurn) bool {
	fresh, current, ok := d.continueLaunch()
	if !ok || current != p || fresh.BootID != l.BootID || !fresh.CreatedAt.Equal(l.CreatedAt) ||
		fresh.ConversationID != l.ConversationID || fresh.Dir != l.Dir {
		return false
	}
	var receipt claudeReceipt
	if readJSONFile(d.S.statePath("claude-access-generation.json"), &receipt) != nil || receipt != applied {
		return false
	}
	verdict, _ := accountVerdictFor(d.S, applied.Generation)
	if verdict != accountOK {
		return false
	}
	tail, ok := readTranscriptTail(d.S, l.ConversationID)
	if !ok || classifyTranscript(tail) != turn {
		return false
	}
	gen := readClaudeAppliedHistory(d.S, applied.Generation)
	return attributeClaudeRejection(gen.CredentialWrittenAt, turn, d.now()) == claudeRejectionOlder &&
		!d.continueGenerationRejected(fresh, gen, applied.Generation)
}

func (d *Daemon) sendClaudeContinue(ctx context.Context, l Launch, p agentPid, applied claudeReceipt, turn lastTurn, path string, state continueFailure) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	r, s := d.R, d.S
	rec, failure := readTitleRecord(s, p)
	if failure != "" || rec.status != "idle" {
		d.reportHeldContinue(path, state, continuePromptHeld)
		return
	}
	pane, reason := foregroundPane(ctx, r, s, p)
	if reason != "" || !d.continuePromptMatches(ctx, p, pane, rec, "") {
		d.reportHeldContinue(path, state, continuePromptHeld)
		return
	}

	msg := messageText(continueFrom, continueText)
	buffer := "agentd-msg-" + newBootID()
	if _, err := r.Run(ctx, Cmd{Name: s.TmuxBin, Args: []string{"load-buffer", "-b", buffer, "-"}, Stdin: strings.NewReader(msg)}); err != nil {
		return
	}
	defer func() { _, _ = renameRun(ctx, r, Cmd{Name: s.TmuxBin, Args: []string{"delete-buffer", "-b", buffer}}) }()
	if !d.continueStillEligible(l, p, applied, turn) || !d.continuePromptMatches(ctx, p, pane, rec, "") {
		return
	}
	reserved := state
	reserved.Outcome = "sending"
	if saveContinueFailure(path, reserved) != nil {
		return
	}
	if !d.continueStillEligible(l, p, applied, turn) || !d.continuePromptMatches(ctx, p, pane, rec, "") {
		_ = saveContinueFailure(path, state)
		return
	}
	if _, err := r.Run(ctx, Cmd{Name: s.TmuxBin, Args: []string{"paste-buffer", "-b", buffer, "-d", "-p", "-r", "-t", pane.id}}); err != nil {
		d.reportUncertainContinue(path, reserved)
		return
	}
	time.Sleep(deliverSettle)
	if !d.continueStillEligible(l, p, applied, turn) || !d.continuePromptMatches(ctx, p, pane, rec, msg) {
		d.reportUncertainContinue(path, reserved)
		return
	}
	if _, err := r.Run(ctx, Cmd{Name: s.TmuxBin, Args: []string{"send-keys", "-t", pane.id, "Enter"}}); err != nil {
		d.reportUncertainContinue(path, reserved)
		return
	}
	reserved.Outcome = "sent"
	if saveContinueFailure(path, reserved) != nil {
		d.reportUncertainContinue(path, reserved)
		return
	}
	d.Log.Info("Claude session continued after the login was renewed")
}

func (d *Daemon) continuePromptMatches(ctx context.Context, p agentPid, pane paneSnap, rec titleRecord, text string) bool {
	again, reason := foregroundPane(ctx, d.R, d.S, p)
	if reason != "" || again != pane {
		return false
	}
	input, _ := readClaudeInput(ctx, d.R, d.S, pane.id, text)
	if !sameQuietTitleRecord(d.S, p, rec) {
		return false
	}
	if text == "" {
		return input == sessiontitle.InputEmpty
	}
	return input == sessiontitle.InputExact
}
