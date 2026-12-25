package agentd

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// These buffers come from the existing auth-history scan. Only the optional
// worker interprets them for subagent records.
type claudeSubagentScan struct {
	identity                claudeAuthLaunch
	conversation, launchDir string
	now                     time.Time
	parent                  claudeTranscriptTail
	childDir                string
	children                []claudeSubagentTail
	omittedChildren         []claudeAuthChildTranscript
	incomplete              bool
}

type claudeSubagentTail struct {
	id   string
	tail claudeTranscriptTail
}

type claudeSubagentResponse struct {
	stamp       claudeAuthTime
	requestAt   time.Time
	id, dir     string
	priorAnswer bool
	kind        claudeSubagentResponseKind
}

type claudeSubagentResponseKind uint8

const (
	claudeChildOther claudeSubagentResponseKind = iota
	claudeChildRejected
	claudeChildAccepted
)

type claudeSubagentEvidence struct {
	responses   []claudeSubagentResponse
	firstAt     time.Time
	suffixStart int // index of the first conversational row after the last broken row
	broken      bool
	partialEnd  bool
	clipped     bool
}

// Only newline-terminated rows can establish evidence. A concurrent append
// may leave a final row with valid JSON before the writer finishes it.
func completeClaudeSubagentRows(tail claudeTranscriptTail) ([]byte, bool) {
	i := bytes.LastIndexByte(tail.data, '\n') + 1
	return tail.data[:i], tail.changed || i == 0 || i != len(tail.data)
}

func claudeSubagentCoverageGap(tailClipped bool, firstAt, since time.Time) bool {
	return tailClipped && (firstAt.IsZero() || firstAt.After(since))
}

func readClaudeSubagentEvidence(child claudeSubagentTail, now time.Time) claudeSubagentEvidence {
	rows, partialEnd := completeClaudeSubagentRows(child.tail)
	result := claudeSubagentEvidence{clipped: child.tail.clipped, partialEnd: partialEnd}
	var requestAt time.Time
	var priorAnswer bool
	for line := range bytes.SplitSeq(rows, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row struct {
			transcriptEntry
			AgentID string `json:"agentId"`
			Dir     string `json:"cwd"`
		}
		if json.Unmarshal(line, &row) != nil || (row.AgentID != "" && row.AgentID != child.id) {
			result.markBroken()
			requestAt = time.Time{}
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, row.Timestamp)
		if err == nil && result.firstAt.IsZero() && !at.After(now) {
			result.firstAt = at
		}
		if row.Type != "user" && row.Type != "assistant" {
			continue
		}
		stamp := claudeAuthTime{At: at.UTC(), PrecisionNanos: claudeTimestampPrecision(row.Timestamp)}
		if err != nil || stamp.end().After(now) {
			result.markBroken()
			requestAt = time.Time{}
			continue
		}
		response := claudeSubagentResponse{stamp: stamp, dir: row.Dir, priorAnswer: priorAnswer}
		switch {
		case row.Type == "user":
			requestAt = stamp.At
		case row.authRejected():
			response.kind = claudeChildRejected
			if claudeSubagentEntryID.MatchString(row.ID) {
				response.id = row.ID
			}
		case row.authAccepted():
			response.kind = claudeChildAccepted
			priorAnswer = true
		}
		if !requestAt.After(stamp.At) {
			response.requestAt = requestAt
		}
		result.responses = append(result.responses, response)
	}
	return result
}

func (e *claudeSubagentEvidence) markBroken() {
	e.broken = true
	e.suffixStart = len(e.responses)
}

type claudeSubagentParentFailure struct {
	toolID string
	stamp  claudeAuthTime
}

const claudeSubagentFailurePrefix = "Agent terminated early due to an API error: Failed to authenticate. API Error: 401"

var claudeSubagentResultNamesID = regexp.MustCompile(`(?i)agent[-_ ]?id\s*[:=>]`)

func claudeSubagentAuthResult(text string) bool {
	rest, ok := strings.CutPrefix(text, claudeSubagentFailurePrefix)
	return ok && (rest == "" || rest[0] < '0' || rest[0] > '9') && !claudeSubagentResultNamesID.MatchString(text)
}

func claudeSubagentParentFailures(scan *claudeSubagentScan, since time.Time) (failures []claudeSubagentParentFailure, incomplete, gap bool) {
	rows, incomplete := completeClaudeSubagentRows(scan.parent)
	var firstAt time.Time
	agents := make(map[string]bool)
	for line := range bytes.SplitSeq(rows, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var row struct {
			transcriptEntry
			ToolResult json.RawMessage `json:"toolUseResult"`
		}
		if json.Unmarshal(line, &row) != nil {
			incomplete = true
			continue
		}
		if firstAt.IsZero() {
			at, err := time.Parse(time.RFC3339Nano, row.Timestamp)
			if err == nil && !at.After(scan.now) {
				firstAt = at
			}
		}
		if row.IsSidechain || (row.Type != "assistant" && row.Type != "user") {
			continue
		}
		if row.Type == "user" && len(row.ToolResult) == 0 {
			continue
		}
		var message struct {
			Content []struct {
				Type   string          `json:"type"`
				Name   string          `json:"name"`
				ID     string          `json:"id"`
				ToolID string          `json:"tool_use_id"`
				Error  bool            `json:"is_error"`
				Body   json.RawMessage `json:"content"`
			} `json:"content"`
		}
		if json.Unmarshal(row.Message, &message) != nil {
			continue
		}
		for _, b := range message.Content {
			if row.Type == "assistant" && b.Type == "tool_use" && b.Name == "Agent" && claudeSubagentToolID.MatchString(b.ID) {
				agents[b.ID] = true
			}
			if row.Type != "user" || b.Type != "tool_result" || !b.Error || !agents[b.ToolID] {
				continue
			}
			var text, result string
			if json.Unmarshal(b.Body, &text) != nil || json.Unmarshal(row.ToolResult, &result) != nil ||
				!claudeSubagentAuthResult(text) || !strings.HasPrefix(result, "Error: ") ||
				!claudeSubagentAuthResult(strings.TrimPrefix(result, "Error: ")) {
				continue
			}
			at, err := time.Parse(time.RFC3339Nano, row.Timestamp)
			stamp := claudeAuthTime{At: at.UTC(), PrecisionNanos: claudeTimestampPrecision(row.Timestamp)}
			if err != nil || stamp.end().After(scan.now) {
				incomplete = true
			} else if !stamp.At.Before(scan.identity.CreatedAt) {
				failures = append(failures, claudeSubagentParentFailure{b.ToolID, stamp})
			}
		}
	}
	gap = !scan.parent.changed && claudeSubagentCoverageGap(scan.parent.clipped, firstAt, since)
	return failures, incomplete, gap
}

// The pinned CLI can omit an ID from the parent result even though it wrote a
// child transcript. Use its per-child metadata to join those two observations.
// Read only metadata for the files already selected by the auth scan.
func claudeSubagentLinkedResults(scan *claudeSubagentScan) (map[string]string, bool) {
	dir, err := portalOpenDirectory(scan.childDir)
	if err != nil {
		return nil, len(scan.children) != 0
	}
	defer func() { _ = dir.Close() }()
	linked := make(map[string]string)
	incomplete := false
	for _, child := range scan.children {
		if !claudeSubagentID.MatchString(child.id) {
			continue
		}
		tail := readClaudeAuthTail(dir, "agent-"+child.id+".meta.json", claudeAuthChildTail)
		var metadata struct {
			ToolID string `json:"toolUseId"`
		}
		if tail.clipped || tail.changed || json.Unmarshal(tail.data, &metadata) != nil || !claudeSubagentToolID.MatchString(metadata.ToolID) {
			incomplete = true
			continue
		}
		linked[metadata.ToolID] = child.id
	}
	return linked, incomplete
}

func claudeSubagentAbsPath(s Settings, path string, roots ...string) bool {
	if s.Home == "" || len(path) > claudeSubagentPathLimit || !filepath.IsAbs(path) ||
		filepath.Clean(path) != path || strings.ContainsAny(path, "\x00\r\n") {
		return false
	}
	for _, root := range roots {
		if filepath.IsAbs(root) && path != root && strings.HasPrefix(path, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
