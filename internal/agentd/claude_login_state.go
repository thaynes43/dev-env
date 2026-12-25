package agentd

import (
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
		if r := d.claudeLoginRejection; r != nil && !r.ObservedAt.Time().Before(launch.CreatedAt) {
			out.Rejection = r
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

// Observe on the login poll. A later heartbeat can resend this exact reading.
func (d *Daemon) observeClaudeLoginRejection() {
	if !d.projectsClaude() {
		return
	}
	l, ok := currentLaunch(d.S)
	var p agentPid
	if !ok || !l.TUI || readJSONFile(d.S.statePath(pidFile), &p) != nil || !pidAlive(p) {
		return
	}
	launch := claudeHistoryLaunch(d.S, d.Session.Mode, l)
	h, _, err := readClaudeAuthHistory(d.S)
	if err != nil || h.Launch == nil || *h.Launch != launch || len(h.Generations) == 0 {
		return
	}
	now := d.now().UTC()
	v := lookupRejection(d.S, now)
	if v.kind == rejectionUnverifiable {
		return
	}
	g := h.Generations[len(h.Generations)-1]
	if g.ConfirmedAt.After(now) {
		return
	}
	since := standingClaudeRejection(g, launch)
	for _, m := range []*claudeRejection{&v.m, d.unpersisted} {
		if m != nil && m.Generation == g.AppliedGeneration && !m.ObservedAt.Before(launch.CreatedAt) &&
			m.ObservedAt.After(g.LastAccepted.At) && !m.ObservedAt.After(now) && (since.IsZero() || m.ObservedAt.Before(since)) {
			since = m.ObservedAt
		}
	}
	if !since.After(now) {
		d.claudeLoginRejection = &protocol.ClaudeLoginRejection{
			ObservedAt: claudeAuthHeartbeatTimestamp(now),
			Since:      claudeAuthHeartbeatTimestamp(since),
		}
	}
}

func standingClaudeRejection(g claudeAuthGeneration, launch claudeAuthLaunch) time.Time {
	if g.LastRejectionLaunch == nil || *g.LastRejectionLaunch != launch ||
		!g.FirstAcceptedAfterLastRejection.IsZero() {
		return time.Time{}
	}
	if g.FirstRejectionLaunch != nil && *g.FirstRejectionLaunch == launch &&
		g.LastAccepted.At.Before(g.FirstRejection.end()) {
		return g.FirstRejection.end()
	}
	return g.LastRejection.end()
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
