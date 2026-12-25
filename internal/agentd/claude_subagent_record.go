package agentd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/thaynes43/dev-env/internal/codexauth"
)

const (
	claudeSubagentRecordFile     = "claude-subagents.json"
	claudeSubagentRecordLock     = "claude-subagents.lock"
	claudeSubagentRecordBytes    = codexauth.MaxBytes
	claudeSubagentRecordEntries  = 64
	claudeSubagentRejectionLimit = 32
	claudeSubagentRetention      = 24 * time.Hour
	claudeSubagentWriteInterval  = time.Minute
	claudeSubagentPathLimit      = 1024
)

var errClaudeSubagentRecordInvalid = errors.New("invalid Claude subagent record contents")

// The pinned CLI uses lowercase hexadecimal agent IDs. Correlation keys for
// parent results are tool-use IDs, never names derived from result text.
var (
	claudeSubagentID       = regexp.MustCompile(`^[0-9a-f]{1,64}$`)
	claudeSubagentToolID   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	claudeSubagentEntryID  = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	claudeSubagentCommitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

type claudeSubagentKind string
type claudeSubagentState string

const (
	claudeSubagentBeforeStart claudeSubagentKind = "before-start"
	claudeSubagentInterrupted claudeSubagentKind = "interrupted"
	claudeSubagentNoID        claudeSubagentKind = "no-id"
	claudeSubagentUnknownKind claudeSubagentKind = "unknown"

	claudeSubagentStopped  claudeSubagentState = "stopped"
	claudeSubagentAnswered claudeSubagentState = "answered"
	claudeSubagentUnknown  claudeSubagentState = "unknown"
)

type claudeSubagentRecord struct {
	Version            int                      `json:"version"`
	Launch             claudeAuthLaunch         `json:"launch"`
	ObservedAt         time.Time                `json:"observedAt"`
	AppliedGeneration  uint64                   `json:"appliedGeneration,omitempty"`
	CoverageIncomplete bool                     `json:"coverageIncomplete"`
	OmittedUntil       time.Time                `json:"omittedUntil,omitzero"`
	RejectedRequests   int                      `json:"rejectedRequests"`
	DistinctSubagents  int                      `json:"distinctSubagents"`
	Entries            []claudeSubagentIncident `json:"entries"`
}

type claudeSubagentIncident struct {
	AgentID            string                    `json:"agentId,omitempty"`
	ParentToolID       string                    `json:"parentToolId,omitempty"`
	Kind               claudeSubagentKind        `json:"kind"`
	State              claudeSubagentState       `json:"state"`
	RejectedGeneration uint64                    `json:"rejectedGeneration,omitempty"`
	FirstRejectedAt    time.Time                 `json:"firstRejectedAt"`
	LastRejection      claudeAuthTime            `json:"lastRejection"`
	AnsweredAt         time.Time                 `json:"answeredAt,omitzero"`
	AnsweredGeneration uint64                    `json:"answeredGeneration,omitempty"`
	Dir                string                    `json:"dir,omitempty"`
	Commit             string                    `json:"commit,omitempty"`
	SeenRejections     []claudeSubagentRejection `json:"seenRejections"`
}

type claudeSubagentRejection struct {
	EntryID string    `json:"entryId,omitempty"`
	At      time.Time `json:"at"`
}

func (r claudeSubagentRecord) valid() bool {
	if r.Version != 1 || !r.Launch.valid() || r.ObservedAt.Before(r.Launch.CreatedAt) ||
		len(r.Entries) > claudeSubagentRecordEntries {
		return false
	}
	agents, tools := make(map[string]bool), make(map[string]bool)
	requests := 0
	for _, e := range r.Entries {
		if !e.valid(r.Launch.CreatedAt) || e.LastRejection.end().After(r.ObservedAt) ||
			e.AnsweredAt.After(r.ObservedAt) || agents[e.AgentID] || tools[e.ParentToolID] {
			return false
		}
		if e.AgentID != "" {
			agents[e.AgentID] = true
		} else {
			tools[e.ParentToolID] = true
		}
		requests += len(e.SeenRejections)
	}
	return r.RejectedRequests == requests && r.DistinctSubagents == len(agents)
}

func (e claudeSubagentIncident) valid(launchAt time.Time) bool {
	switch e.Kind {
	case claudeSubagentBeforeStart, claudeSubagentInterrupted, claudeSubagentUnknownKind:
		if !claudeSubagentID.MatchString(e.AgentID) || e.ParentToolID != "" {
			return false
		}
	case claudeSubagentNoID:
		if e.AgentID != "" || !claudeSubagentToolID.MatchString(e.ParentToolID) ||
			e.State != claudeSubagentUnknown || e.Dir != "" || e.Commit != "" || len(e.SeenRejections) != 1 {
			return false
		}
	default:
		return false
	}
	switch e.State {
	case claudeSubagentStopped, claudeSubagentUnknown:
		if !e.AnsweredAt.IsZero() || e.AnsweredGeneration != 0 {
			return false
		}
	case claudeSubagentAnswered:
		if e.AnsweredAt.Before(e.LastRejection.end()) || e.RejectedGeneration == 0 ||
			e.AnsweredGeneration <= e.RejectedGeneration {
			return false
		}
	default:
		return false
	}
	if e.FirstRejectedAt.Before(launchAt) || e.LastRejection.At.Before(e.FirstRejectedAt) ||
		e.LastRejection.PrecisionNanos < 1 || e.LastRejection.PrecisionNanos > int64(time.Second) ||
		len(e.SeenRejections) == 0 || len(e.SeenRejections) > claudeSubagentRejectionLimit {
		return false
	}
	for _, k := range e.SeenRejections {
		if k.At.Before(e.FirstRejectedAt) || (k.EntryID != "" && !claudeSubagentEntryID.MatchString(k.EntryID)) {
			return false
		}
	}
	return (e.Dir == "" || (len(e.Dir) <= claudeSubagentPathLimit && filepath.IsAbs(e.Dir) && filepath.Clean(e.Dir) == e.Dir)) &&
		(e.Commit == "" || (e.Dir != "" && claudeSubagentCommitID.MatchString(e.Commit)))
}

func readClaudeSubagentRecord(s Settings) (claudeSubagentRecord, []byte, error) {
	var r claudeSubagentRecord
	dir, err := portalOpenDirectory(s.StateDir)
	if err != nil {
		return r, nil, err
	}
	defer func() { _ = dir.Close() }()
	fd, err := syscall.Openat(int(dir.Fd()), claudeSubagentRecordFile, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return r, nil, err
	}
	f := os.NewFile(uintptr(fd), claudeSubagentRecordFile)
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 ||
		info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return r, nil, errors.New("subagent record is not a private regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, claudeSubagentRecordBytes+1))
	if err != nil {
		return r, nil, err
	}
	if len(raw) > claudeSubagentRecordBytes || codexauth.DecodeStrict(raw, &r) != nil || !r.valid() {
		return claudeSubagentRecord{}, raw, errClaudeSubagentRecordInvalid
	}
	return r, raw, nil
}

// Entries are ordered from newest to oldest. Drop the oldest when either
// record limit is reached and report the missing coverage.
func saveClaudeSubagentRecord(s Settings, r claudeSubagentRecord, before []byte, savedAt time.Time) bool {
	for {
		if len(r.Entries) >= claudeSubagentRecordEntries {
			r.CoverageIncomplete = true
			for _, entry := range r.Entries[claudeSubagentRecordEntries:] {
				r.noteOmitted(entry)
			}
			r.Entries = r.Entries[:claudeSubagentRecordEntries]
		}
		r.RejectedRequests, r.DistinctSubagents = 0, 0
		for _, e := range r.Entries {
			r.RejectedRequests += len(e.SeenRejections)
			if e.AgentID != "" {
				r.DistinctSubagents++
			}
			r.CoverageIncomplete = r.CoverageIncomplete || len(e.SeenRejections) == claudeSubagentRejectionLimit
		}
		// Coalesce time-only changes against the last write. Reconcile still
		// advances the worker's in-memory observation time after each scan.
		if !savedAt.IsZero() && r.ObservedAt.Before(savedAt.Add(claudeSubagentWriteInterval)) {
			candidate := r
			candidate.ObservedAt = savedAt
			if raw, err := json.Marshal(candidate); err == nil && bytes.Equal(raw, before) {
				return true
			}
		}
		raw, err := json.Marshal(r)
		if err != nil {
			return false
		}
		if len(raw) < claudeSubagentRecordBytes {
			return r.valid() && (bytes.Equal(raw, before) || writeClaudePrivateAtomic(s.statePath(claudeSubagentRecordFile), raw) == nil)
		}
		r.CoverageIncomplete = true
		r.noteOmitted(r.Entries[len(r.Entries)-1])
		r.Entries = r.Entries[:len(r.Entries)-1]
	}
}

func (r *claudeSubagentRecord) noteCoverageGap(at time.Time) {
	r.CoverageIncomplete = true
	r.OmittedUntil = maxClaudeSubagentTime(r.OmittedUntil, at.Add(claudeSubagentRetention))
}

func (r *claudeSubagentRecord) noteOmitted(entry claudeSubagentIncident) {
	expiry := maxClaudeSubagentTime(entry.LastRejection.At, entry.AnsweredAt).Add(claudeSubagentRetention)
	r.OmittedUntil = maxClaudeSubagentTime(r.OmittedUntil, expiry)
}
