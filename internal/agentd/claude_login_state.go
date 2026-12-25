package agentd

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

// The report reads the private evidence in place. Neither the launch identity
// nor any individual incident leaves the pod in this view.
func (d *Daemon) claudeLoginHeartbeat() *protocol.ClaudeLoginState {
	if !d.projectsClaude() {
		return nil
	}
	out := &protocol.ClaudeLoginState{LastHold: d.claudeHold.lastOutcome.Load()}
	if launch, ok := currentLaunch(d.S); ok {
		if r, _, err := readClaudeSubagentRecord(d.S); err == nil && r.Launch == claudeHistoryLaunch(d.S, d.Session.Mode, launch) {
			h, _, _ := readClaudeAuthHistory(d.S)
			out.Subagents = summarizeClaudeSubagents(r, h)
		}
		if r := d.claudeLoginRejection; r != nil && !r.report.ObservedAt.Time().Before(launch.CreatedAt) {
			out.Rejection = &r.report
		}
		if w := d.claudeLoginWake; w != nil && !w.ObservedAt.Time().Before(launch.CreatedAt) {
			out.Wake = w
		}
	}
	if !out.Valid() {
		return nil
	}
	return out
}

func summarizeClaudeSubagents(r claudeSubagentRecord, h claudeAuthHistory) *protocol.ClaudeLoginSubagents {
	out := &protocol.ClaudeLoginSubagents{
		ObservedAt:       claudeAuthHeartbeatTimestamp(r.ObservedAt),
		CoverageComplete: !r.CoverageIncomplete,
		RejectedRequests: r.RejectedRequests,
	}
	var oldestStop time.Time
	for _, e := range r.Entries {
		switch e.State {
		case claudeSubagentStopped:
			out.Stopped++
			at := claudeStoppedAfterNewerLogin(e, r, h)
			if !at.IsZero() && (oldestStop.IsZero() || at.Before(oldestStop)) {
				oldestStop = at
			}
		case claudeSubagentAnswered:
			out.Answered++
		case claudeSubagentUnknown:
			out.UnknownState++
		}
		switch e.Kind {
		case claudeSubagentBeforeStart:
			out.BeforeStart++
		case claudeSubagentInterrupted:
			out.Interrupted++
		case claudeSubagentNoID:
			out.NoID++
		case claudeSubagentUnknownKind:
			out.UnknownKind++
		}
	}
	out.StoppedAfterNewerLoginSince = claudeAuthHeartbeatTimestamp(oldestStop)
	return out
}

func claudeStoppedAfterNewerLogin(e claudeSubagentIncident, r claudeSubagentRecord, h claudeAuthHistory) time.Time {
	if e.RejectedGeneration == 0 {
		return time.Time{}
	}
	for _, g := range h.Generations {
		if g.AppliedGeneration > e.RejectedGeneration && g.AppliedGeneration <= r.AppliedGeneration &&
			!g.CredentialWrittenAt.IsZero() && !g.CredentialWrittenAt.After(r.ObservedAt) {
			return maxWakeTime(g.CredentialWrittenAt, e.LastRejection.end())
		}
	}
	return time.Time{}
}

type claudeLoginRejectionReading struct {
	generation uint64
	report     protocol.ClaudeLoginRejection
}

// Observe from the login poll's bounded read. A missing or incomplete parent
// tail can hide an acceptance, so it cannot refresh a standing rejection.
func (d *Daemon) observeClaudeLoginRejection(h claudeAuthHistory, scan *claudeSubagentScan) {
	if scan == nil || len(h.Generations) == 0 {
		return
	}
	rows, partial := completeClaudeSubagentRows(scan.parent)
	if partial || len(bytes.TrimSpace(rows)) == 0 {
		return
	}
	for row := range bytes.SplitSeq(rows, []byte{'\n'}) {
		if len(bytes.TrimSpace(row)) != 0 && !json.Valid(row) {
			return
		}
	}

	now := scan.now
	v := lookupRejection(d.S, now)
	g := h.Generations[len(h.Generations)-1]
	if v.kind == rejectionUnverifiable || g.ConfirmedAt.After(now) ||
		(v.applied > g.AppliedGeneration && d.claudeSyncErr == nil) {
		// The receipt can advance before a failed credentials write. When a
		// successful sync outruns history, the older history cannot tell.
		return
	}
	var previous time.Time
	if r := d.claudeLoginRejection; r != nil && r.generation == g.AppliedGeneration {
		previous = r.report.Since.Time()
	}
	since, known := standingClaudeRejection(g, scan.identity, previous)
	if !known {
		return
	}
	for _, m := range []*claudeRejection{&v.m, d.unpersisted} {
		if m != nil && m.Generation == g.AppliedGeneration && !m.ObservedAt.Before(scan.identity.CreatedAt) &&
			m.ObservedAt.After(g.LastAccepted.At) && !m.ObservedAt.After(now) && (since.IsZero() || m.ObservedAt.Before(since)) {
			since = m.ObservedAt
		}
	}
	if since.IsZero() && g.CredentialWrittenAt.IsZero() && g.LastAccepted.IsZero() {
		// A no-op confirmation with no accepted response gives no write boundary.
		return
	}
	if !since.After(now) {
		d.claudeLoginRejection = &claudeLoginRejectionReading{
			generation: g.AppliedGeneration,
			report: protocol.ClaudeLoginRejection{
				ObservedAt: claudeAuthHeartbeatTimestamp(now),
				Since:      claudeAuthHeartbeatTimestamp(since),
			},
		}
	}
}

func standingClaudeRejection(g claudeAuthGeneration, launch claudeAuthLaunch, previous time.Time) (time.Time, bool) {
	if g.LastRejectionLaunch == nil || *g.LastRejectionLaunch != launch ||
		!g.FirstAcceptedAfterLastRejection.IsZero() {
		return time.Time{}, true
	}
	if g.FirstRejectionLaunch != nil && *g.FirstRejectionLaunch == launch &&
		g.LastAccepted.At.Before(g.FirstRejection.end()) {
		return g.FirstRejection.end(), true
	}
	unresolvedAfter := maxWakeTime(launch.CreatedAt, g.LastAccepted.end())
	since := g.LastRejection.end()
	// Keep the earlier observed start if subsequent rejections saturate the
	// saved keys. A later accepted response or a new launch retires it.
	if !previous.Before(unresolvedAfter) && !previous.After(since) {
		since = previous
	} else if g.RejectionCount == claudeAuthCountLimit {
		// After a restart, a saturated history can have lost the start of
		// this rejection. Let the last report age instead of resetting it
		// to the latest retry.
		return time.Time{}, false
	}
	for _, key := range g.SeenRejections {
		// Deduplication keys retain the instant but omit its precision.
		if end := key.At.Add(time.Second); !key.At.Before(unresolvedAfter) && end.Before(since) {
			since = end
		}
	}
	return since, true
}

func (d *Daemon) recordClaudeLoginWake(report claudeWakeReport, now time.Time) {
	state := protocol.ClaudeWakeHeld
	switch report {
	case 0:
		state = protocol.ClaudeWakeClear
	case wakeNextLogin:
		state = protocol.ClaudeWakeWaitingForLogin
	case wakeUncertain:
		state = protocol.ClaudeWakeUncertain
	}
	d.claudeLoginWake = &protocol.ClaudeLoginWake{ObservedAt: claudeAuthHeartbeatTimestamp(now), State: state}
}

// Translate the hold worker's fixed log outcomes at the reporting boundary.
func claudeLoginHoldOutcome(outcome string) string {
	switch outcome {
	case "released after credentials write":
		return "released-after-write"
	case "reached limit":
		return "reached-limit"
	case "clock unavailable":
		return "clock-unavailable"
	case "superseded before hold":
		return "superseded"
	case "claim state unavailable":
		return "claim-unavailable"
	case "claim lost; generation skipped":
		return "claim-lost"
	case "lost claim could not be saved", "claim could not be saved":
		return "claim-save-failed"
	case "claim already used before agentd restart":
		return "interrupted-by-restart"
	case "window passed":
		return "window-passed"
	case "hooks disabled":
		return "hooks-disabled"
	case "boot identity unavailable":
		return "boot-unavailable"
	case "launch or login changed before publication":
		return "changed-before-publication"
	case "window ended before publication":
		return "window-ended-before-publication"
	case "hold could not be published":
		return "publication-failed"
	}
	return ""
}
