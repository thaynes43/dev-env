package agentd

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	claudeAuthChildBatch   = 64
	claudeAuthChildEntries = 4096
	claudeAuthChildFiles   = 32
	claudeAuthChildTail    = 16 << 10
)

// Precision is the width of the timestamp's final recorded digit.
type claudeAuthTime struct {
	At             time.Time `json:"at"`
	PrecisionNanos int64     `json:"precisionNanos"`
}

func (t claudeAuthTime) IsZero() bool { return t.At.IsZero() }

func (t claudeAuthTime) end() time.Time {
	return t.At.Add(time.Duration(t.PrecisionNanos))
}

type claudeAuthObservation struct {
	entryID           string
	parentTailClipped bool
	RequestAt         time.Time
	Stamp             claudeAuthTime
	Sidechain         bool
	Rejected          bool
	Count             uint8
}

type claudeAuthChildTranscript struct {
	name     string
	modified time.Time
}

func claudeAuthChildID(name string) string {
	return strings.TrimSuffix(strings.TrimPrefix(name, "agent-"), ".jsonl")
}

// Native child transcripts live under the launch's conversation directory.
// Cap the scan and read only bounded tails from the newest children it finds.
// A separately launched process has no binding here.
func readClaudeAuthObservations(s Settings, l Launch, now time.Time) []claudeAuthObservation {
	return scanClaudeAuthObservations(s, l, now, nil)
}

func scanClaudeAuthObservations(s Settings, l Launch, now time.Time, snapshot *claudeSubagentScan) []claudeAuthObservation {
	if snapshot != nil {
		snapshot.incomplete = true
	}
	if !conversationIDPattern.MatchString(l.ConversationID) || !filepath.IsAbs(l.Dir) {
		return nil
	}
	project := filepath.Join(s.ClaudeConfigDir, "projects", claudeProjectKey(l.Dir))
	dir, err := portalOpenDirectory(project)
	if err != nil {
		return nil
	}
	defer func() { _ = dir.Close() }()
	parent := readClaudeAuthTail(dir, l.ConversationID+".jsonl", transcriptTailBytes)
	if snapshot != nil {
		snapshot.parent = parent
	}
	observations := appendClaudeAuthObservations(nil, parent.data, l.CreatedAt, now, false)
	for i := range observations {
		observations[i].parentTailClipped = parent.clipped
	}

	childDir := filepath.Join(project, l.ConversationID, "subagents")
	children, err := portalOpenDirectory(childDir)
	if err != nil {
		return observations
	}
	defer func() { _ = children.Close() }()
	if snapshot != nil {
		snapshot.childDir = childDir
		snapshot.incomplete = false
	}
	var recent []claudeAuthChildTranscript
	for remaining := claudeAuthChildEntries; remaining > 0; {
		names, readErr := children.Readdirnames(min(remaining, claudeAuthChildBatch))
		remaining -= len(names)
		if snapshot != nil && (remaining == 0 || (readErr != nil && readErr != io.EOF)) {
			snapshot.incomplete = true
		}
		for _, name := range names {
			if !strings.HasPrefix(name, "agent-") || !strings.HasSuffix(name, ".jsonl") {
				continue
			}
			var st unix.Stat_t
			if unix.Fstatat(int(children.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG {
				recent = append(recent, claudeAuthChildTranscript{name, time.Unix(st.Mtim.Sec, st.Mtim.Nsec)})
			} else if snapshot != nil {
				snapshot.incomplete = true
			}
		}
		slices.SortFunc(recent, func(a, b claudeAuthChildTranscript) int {
			if byTime := b.modified.Compare(a.modified); byTime != 0 {
				return byTime
			}
			return cmp.Compare(a.name, b.name)
		})
		keep := min(len(recent), claudeAuthChildFiles)
		if snapshot != nil {
			snapshot.omittedChildren = append(snapshot.omittedChildren, recent[keep:]...)
		}
		recent = recent[:keep]
		if readErr != nil {
			break
		}
	}
	// Two native files can report rejections at the same instant. Count
	// each source once at that timestamp and retain no source identifiers.
	byTimestamp := make(map[time.Time]claudeAuthObservation)
	seen := make(map[time.Time]bool)
	for _, child := range recent {
		tail := readClaudeAuthTail(children, child.name, claudeAuthChildTail)
		if snapshot != nil {
			snapshot.children = append(snapshot.children, claudeSubagentTail{claudeAuthChildID(child.name), tail})
		}
		clear(seen)
		for _, o := range appendClaudeAuthObservations(nil, tail.data, l.CreatedAt, now, true) {
			at := o.Stamp.At
			if seen[at] {
				continue
			}
			seen[at] = true
			merged := byTimestamp[at]
			if merged.Count == 0 {
				byTimestamp[at] = o
				continue
			}
			if o.Stamp.PrecisionNanos > merged.Stamp.PrecisionNanos {
				merged.Stamp = o.Stamp
			}
			if !merged.RequestAt.IsZero() && (o.RequestAt.IsZero() || o.RequestAt.After(merged.RequestAt)) {
				merged.RequestAt = o.RequestAt
			}
			merged.Count++
			byTimestamp[at] = merged
		}
	}
	sidechains := make([]claudeAuthObservation, 0, len(byTimestamp))
	for _, o := range byTimestamp {
		sidechains = append(sidechains, o)
	}
	slices.SortFunc(sidechains, func(a, b claudeAuthObservation) int { return a.Stamp.At.Compare(b.Stamp.At) })
	observations = append(observations, sidechains...)
	return observations
}

func readClaudeAuthTail(dir *os.File, name string, limit int64) claudeTranscriptTail {
	fd, err := syscall.Openat(int(dir.Fd()), name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return claudeTranscriptTail{}
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Sys().(*syscall.Stat_t).Nlink != 1 {
		return claudeTranscriptTail{}
	}
	return boundedTranscriptTail(f, fi.Size(), limit)
}

func appendClaudeAuthObservations(observations []claudeAuthObservation, tail []byte, launchAt, now time.Time, nativeChild bool) []claudeAuthObservation {
	var requestAt time.Time
	for line := range bytes.SplitSeq(tail, []byte("\n")) {
		var e transcriptEntry
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, e.Timestamp)
		if e.Type == "user" && (nativeChild || !e.IsSidechain) {
			requestAt = at
		}
		if e.Type != "assistant" {
			continue
		}
		if err != nil || at.Before(launchAt) {
			continue
		}
		stamp := claudeAuthTime{At: at.UTC(), PrecisionNanos: claudeTimestampPrecision(e.Timestamp)}
		// A future-stamped response could move across a credential write on
		// the next poll. Wait until the full recorded interval has elapsed.
		if stamp.end().After(now) {
			continue
		}
		sidechain := nativeChild || e.IsSidechain
		rejected := e.authRejected()
		// Only structured rejection evidence is needed from a sidechain.
		// Acceptance needs a parent response with model and usage evidence.
		if !rejected && (sidechain || !e.authAccepted()) {
			continue
		}
		o := claudeAuthObservation{Stamp: stamp, Sidechain: sidechain, Rejected: rejected, Count: 1}
		if rejected && !sidechain {
			o.entryID = e.ID
		}
		if rejected && (nativeChild || !sidechain) && !requestAt.After(at) {
			o.RequestAt = requestAt
		}
		observations = append(observations, o)
	}
	return observations
}

func (e transcriptEntry) authRejected() bool {
	return e.IsAPIError && (string(e.APIErrorStatus) == "401" || string(e.Error) == `"`+authErrorCode+`"`)
}

func (e transcriptEntry) authAccepted() bool {
	return !e.IsAPIError && len(e.APIErrorStatus) == 0 && len(e.Error) == 0 && acceptedResponse(e.Message)
}

func claudeTimestampPrecision(timestamp string) int64 {
	precision := int64(time.Second)
	if i := strings.IndexAny(timestamp, ".,"); i >= 0 {
		for _, digit := range timestamp[i+1:] {
			if digit < '0' || digit > '9' || precision == 1 {
				break
			}
			precision /= 10
		}
	}
	return precision
}

// A response entirely before a write, or a known request before the write,
// is evidence about an older login. For the history and the rejection veto,
// retain a later response even if its request start was outside the tail.
func rejectionMayFollowWrite(o claudeAuthObservation, writtenAt time.Time) bool {
	return !writtenAt.IsZero() && o.Stamp.end().After(writtenAt) &&
		(o.RequestAt.IsZero() || !o.RequestAt.Before(writtenAt))
}
