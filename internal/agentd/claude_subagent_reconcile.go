package agentd

import (
	"bytes"
	"cmp"
	"errors"
	"os"
	"slices"
	"time"
)

func (d *Daemon) observeClaudeSubagents(scan *claudeSubagentScan) {
	if scan == nil || !d.claudeSubagentBusy.CompareAndSwap(false, true) {
		return
	}
	s := d.S
	go func() {
		defer d.claudeSubagentBusy.Store(false)
		reconcileClaudeSubagents(s, scan)
	}()
}

func reconcileClaudeSubagents(s Settings, scan *claudeSubagentScan) {
	r, before, err := readClaudeSubagentRecord(s)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return
	}
	if r.Launch != scan.identity {
		r = claudeSubagentRecord{Version: 1, Launch: scan.identity}
	}
	previousAt := r.ObservedAt
	history, _, _ := readClaudeAuthHistory(s)
	updateClaudeSubagentRecord(s, scan, history, &r)
	if len(r.Entries) == 0 && before == nil {
		return
	}
	lock, err := lockClaudeState(s.StateDir, claudeSubagentRecordLock, true)
	if err != nil {
		return
	}
	defer func() { _ = lock.Close() }()
	_, current, err := readClaudeSubagentRecord(s)
	if (err != nil && !errors.Is(err, os.ErrNotExist)) || !bytes.Equal(current, before) {
		return
	}
	// The worker can finish after a new launch. Keep each file tied to the
	// launch that supplied the evidence and never overwrite a newer snapshot.
	l, ok := currentLaunch(s)
	if ok && l.BootID == scan.identity.BootID && l.CreatedAt.Equal(scan.identity.CreatedAt) &&
		l.ConversationID == scan.conversation && l.Dir == scan.launchDir {
		saveClaudeSubagentRecord(s, r, before, previousAt)
	}
}

func updateClaudeSubagentRecord(s Settings, scan *claudeSubagentScan, h claudeAuthHistory, r *claudeSubagentRecord) {
	if scan.now.Before(r.ObservedAt) {
		return
	}
	cutoff := scan.now.Add(-claudeSubagentRetention)
	r.ObservedAt, r.AppliedGeneration = scan.now, 0
	h.Generations = slices.DeleteFunc(h.Generations, func(g claudeAuthGeneration) bool {
		return g.ConfirmedAt.After(scan.now)
	})
	for _, generation := range h.Generations {
		r.AppliedGeneration = generation.AppliedGeneration
	}
	if !r.OmittedUntil.After(scan.now) {
		r.OmittedUntil = time.Time{}
	}
	r.CoverageIncomplete = scan.incomplete || r.AppliedGeneration == 0 || !r.OmittedUntil.IsZero()
	entries := make(map[string]claudeSubagentIncident)
	hasNoID := false
	for _, entry := range r.Entries {
		if !maxClaudeSubagentTime(entry.LastRejection.At, entry.AnsweredAt).After(cutoff) {
			continue
		}
		key := entry.AgentID
		if key == "" {
			key = "tool:" + entry.ParentToolID
			hasNoID = true
		}
		if entry.State != claudeSubagentAnswered {
			entry.State = claudeSubagentUnknown
		}
		entries[key] = entry
	}

	locations := make(map[string]claudeSubagentLocation)
	seenChildren := make(map[string]bool, len(scan.children))
	for _, child := range scan.children {
		if !claudeSubagentID.MatchString(child.id) {
			r.CoverageIncomplete = true
			continue
		}
		seenChildren[child.id] = true
		evidence := readClaudeSubagentEvidence(child, scan.now)
		r.CoverageIncomplete = r.CoverageIncomplete || evidence.incomplete
		entry, known := entries[child.id]
		if !known {
			if len(evidence.responses) == 0 || evidence.responses[len(evidence.responses)-1].kind != claudeChildRejected {
				continue
			}
			entry = claudeSubagentIncident{AgentID: child.id}
		}
		if rejection := updateClaudeSubagentIncident(&entry, evidence, &h, scan.identity.CreatedAt, cutoff, r.AppliedGeneration != 0); rejection != nil {
			loc, seen := locations[rejection.dir]
			if !seen {
				loc = readClaudeSubagentLocation(s, rejection.dir)
				locations[rejection.dir] = loc
			}
			entry.Dir, entry.Commit = loc.dir, loc.commit
		}
		if len(entry.SeenRejections) != 0 {
			entries[child.id] = entry
		}
	}
	failures, incomplete := claudeSubagentParentFailures(scan)
	r.CoverageIncomplete = r.CoverageIncomplete || incomplete
	if len(failures) != 0 || hasNoID {
		linked, incomplete := claudeSubagentLinkedResults(scan)
		r.CoverageIncomplete = r.CoverageIncomplete || incomplete
		for toolID, agentID := range linked {
			if _, known := entries[agentID]; known {
				delete(entries, "tool:"+toolID)
			}
		}
		for _, failure := range failures {
			key := "tool:" + failure.toolID
			if _, known := entries[linked[failure.toolID]]; known {
				continue
			}
			if !failure.stamp.At.After(cutoff) {
				continue
			}
			entry, known := entries[key]
			if !known {
				entry = claudeSubagentIncident{ParentToolID: failure.toolID, Kind: claudeSubagentNoID,
					State: claudeSubagentUnknown, FirstRejectedAt: failure.stamp.At, LastRejection: failure.stamp,
					SeenRejections: []claudeSubagentRejection{{At: failure.stamp.At}}}
			}
			if entry.RejectedGeneration == 0 {
				if g := h.generationAt(failure.stamp); g != nil {
					entry.RejectedGeneration = g.AppliedGeneration
				}
			}
			entries[key] = entry
		}
	}
	r.Entries = r.Entries[:0]
	for _, entry := range entries {
		if entry.AgentID != "" && !seenChildren[entry.AgentID] {
			r.CoverageIncomplete = true
		}
		r.Entries = append(r.Entries, entry)
	}
	slices.SortFunc(r.Entries, func(a, b claudeSubagentIncident) int {
		aAt := maxClaudeSubagentTime(a.LastRejection.At, a.AnsweredAt)
		bAt := maxClaudeSubagentTime(b.LastRejection.At, b.AnsweredAt)
		if byTime := bAt.Compare(aAt); byTime != 0 {
			return byTime
		}
		if byAgent := cmp.Compare(a.AgentID, b.AgentID); byAgent != 0 {
			return byAgent
		}
		return cmp.Compare(a.ParentToolID, b.ParentToolID)
	})
}

func maxClaudeSubagentTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return b
	}
	return a
}

// Keep the most recent rejection as the incident boundary. A later rejection
// under the same ID can reopen an answered incident without counting a new child.
func updateClaudeSubagentIncident(e *claudeSubagentIncident, evidence claudeSubagentEvidence, h *claudeAuthHistory,
	launchAt, cutoff time.Time, generationKnown bool) *claudeSubagentResponse {
	var latest *claudeSubagentResponse
	for i := range evidence.responses {
		response := &evidence.responses[i]
		stamp := response.stamp
		if response.kind != claudeChildRejected || stamp.At.Before(launchAt) || !stamp.At.After(cutoff) {
			continue
		}
		e.countRejection(*response)
		if stamp.end().Before(e.LastRejection.end()) {
			continue
		}
		if stamp.end().After(e.LastRejection.end()) {
			hadAnswer := e.Kind == claudeSubagentInterrupted ||
				(!e.AnsweredAt.IsZero() && e.AnsweredAt.Before(stamp.At))
			e.LastRejection = stamp
			e.RejectedGeneration = 0
			e.Kind = claudeSubagentUnknownKind
			if hadAnswer {
				e.Kind = claudeSubagentInterrupted
			}
			latest = response
			e.AnsweredAt, e.AnsweredGeneration = time.Time{}, 0
			e.State = claudeSubagentUnknown
		}
		if response.priorAnswer {
			e.Kind = claudeSubagentInterrupted
		} else if !evidence.incomplete && e.Kind == claudeSubagentUnknownKind {
			e.Kind = claudeSubagentBeforeStart
		}
		if e.RejectedGeneration == 0 && (!evidence.incomplete || !response.requestAt.IsZero()) {
			e.RejectedGeneration = claudeSubagentRejectedGeneration(h, *response)
		}
	}
	if e.LastRejection.IsZero() || e.State == claudeSubagentAnswered {
		return latest
	}
	if evidence.incomplete || !generationKnown || e.RejectedGeneration == 0 || len(evidence.responses) == 0 {
		return latest
	}
	e.State = claudeSubagentStopped
	for _, response := range evidence.responses {
		if response.kind != claudeChildAccepted || response.stamp.At.Before(e.LastRejection.end()) {
			continue
		}
		g := h.generationAt(claudeAuthTime{At: response.requestAt})
		if g != nil && g.AppliedGeneration > e.RejectedGeneration && !g.CredentialWrittenAt.IsZero() &&
			response.requestAt.After(g.CredentialWrittenAt) {
			e.State = claudeSubagentAnswered
			e.AnsweredAt, e.AnsweredGeneration = response.stamp.At, g.AppliedGeneration
			return latest
		}
		// A no-op confirmation or a tail without the request cannot establish
		// which write the request followed.
		current := h.generationAt(response.stamp)
		if current == nil || (current.AppliedGeneration > e.RejectedGeneration &&
			(g == nil || (g.AppliedGeneration > e.RejectedGeneration && g.CredentialWrittenAt.IsZero()))) {
			e.State = claudeSubagentUnknown
		}
	}
	last := evidence.responses[len(evidence.responses)-1]
	if last.kind == claudeChildOther || last.stamp.end().Before(e.LastRejection.end()) {
		e.State = claudeSubagentUnknown
	}
	return latest
}

func claudeSubagentRejectedGeneration(h *claudeAuthHistory, response claudeSubagentResponse) uint64 {
	g := h.generationAt(response.stamp)
	if g != nil && !response.requestAt.IsZero() && response.requestAt.Before(g.ConfirmedAt) {
		g = h.generationAt(claudeAuthTime{At: response.requestAt})
	}
	if g == nil {
		return 0
	}
	return g.AppliedGeneration
}

func (e *claudeSubagentIncident) countRejection(response claudeSubagentResponse) {
	if len(e.SeenRejections) == claudeSubagentRejectionLimit {
		return
	}
	key := claudeSubagentRejection{EntryID: response.id, At: response.stamp.At}
	for _, prior := range e.SeenRejections {
		if prior == key || (key.EntryID != "" && key.EntryID == prior.EntryID) {
			return
		}
	}
	e.SeenRejections = append(e.SeenRejections, key)
	if e.FirstRejectedAt.IsZero() || key.At.Before(e.FirstRejectedAt) {
		e.FirstRejectedAt = key.At
	}
}
