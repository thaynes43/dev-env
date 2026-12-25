package agentd

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// transcriptTailBytes bounds the transcript tail used for live auth evidence.
const transcriptTailBytes = 256 << 10

var conversationIDPattern = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// authErrorMarkers are lower-case fragments of the revoked/expired-token error.
var authErrorMarkers = []string{"oauth token has been revoked", "oauth token has expired", "authentication_error", "please run /login"}

// authErrorCode is the transcript entry's top-level error code for a 401.
const authErrorCode = "authentication_failed"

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
	// request); zero when none is in the tail. The rejection marker attributes a
	// 401 by it. Only set for an auth error.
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
		return at.UTC()
	}
	return time.Time{}
}

type claudeTranscriptTail struct {
	data    []byte
	clipped bool
	changed bool
}

// readTranscriptTail returns the bounded tail with any cut first line dropped.
func readTranscriptTail(s Settings, conversationID string) claudeTranscriptTail {
	if !conversationIDPattern.MatchString(conversationID) {
		return claudeTranscriptTail{}
	}
	matches, _ := filepath.Glob(filepath.Join(s.ClaudeConfigDir, "projects", "*", conversationID+".jsonl"))
	for _, path := range matches {
		if tail := readTail(path); tail.data != nil {
			return tail
		}
	}
	return claudeTranscriptTail{}
}

func readTail(path string) claudeTranscriptTail {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return claudeTranscriptTail{}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return claudeTranscriptTail{}
	}
	defer func() { _ = f.Close() }()
	return boundedTranscriptTail(f, fi.Size(), transcriptTailBytes)
}

func boundedTranscriptTail(f *os.File, size, limit int64) claudeTranscriptTail {
	cut := size > limit
	if cut {
		if _, err := f.Seek(size-limit, io.SeekStart); err != nil {
			return claudeTranscriptTail{}
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return claudeTranscriptTail{}
	}
	changed := int64(len(raw)) != min(size, limit)
	if cut {
		i := bytes.IndexByte(raw, '\n')
		if i < 0 {
			return claudeTranscriptTail{}
		}
		raw = raw[i+1:]
	}
	return claudeTranscriptTail{data: raw, clipped: cut, changed: changed}
}
