package agentrun

import (
	"strings"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

const loginChangingOver = "login changing over"

func claudeLoginChangingOver(s apiv1.Session, now time.Time) bool {
	if s.Agent != protocol.AgentClaude {
		return false
	}
	if a := s.AgentStatus; a != nil {
		if strings.HasPrefix(a.Message, "login-required:") {
			return false
		}
		if strings.HasPrefix(a.Message, "refreshing:") && a.LastHeartbeat != nil &&
			!a.LastHeartbeat.After(now) && now.Sub(*a.LastHeartbeat) < protocol.ClaudeLoginStateMaxAge {
			return true
		}
	}
	if state := s.ClaudeLoginState; state.Valid() && state.Rejection != nil {
		r := state.Rejection
		return r.Since != "" && protocol.ClaudeLoginObservationFresh(now, r.ObservedAt) &&
			now.Sub(r.Since.Time()) < protocol.ClaudeLoginRejectionWarningAge
	}
	return false
}

func printClaudeLoginState(row func(string, string, ...any), s apiv1.Session, now time.Time) {
	state := s.ClaudeLoginState
	if s.Agent != protocol.AgentClaude || !state.Valid() {
		return
	}
	observed := func(at protocol.ClaudeAuthTimestamp) string {
		t := at.Time()
		if t.After(now) {
			return "observation timestamp is ahead of this clock"
		}
		text := "observed " + age(now, t) + " ago"
		if !protocol.ClaudeLoginObservationFresh(now, at) {
			text += ", stale"
		}
		return text
	}
	if a := state.Subagents; a != nil {
		when := observed(a.ObservedAt)
		row("Claude subagents by state", "%d stopped, %d answered, %d unknown (%s)", a.Stopped, a.Answered, a.UnknownState, when)
		row("Claude subagents by kind", "%d before-start, %d interrupted, %d no-id, %d unknown (%s)",
			a.BeforeStart, a.Interrupted, a.NoID, a.UnknownKind, when)
		coverage := "complete"
		if !a.CoverageComplete {
			coverage = "incomplete"
		}
		row("Claude subagent coverage", "%s (%s)", coverage, when)
		row("Claude subagent rejected requests", "%d (%s)", a.RejectedRequests, when)
		if since := a.StoppedAfterNewerLoginSince.Time(); !since.IsZero() {
			row("Claude stop after newer login", "%s at observation (%s)", age(a.ObservedAt.Time(), since), when)
		}
	}
	if r := state.Rejection; r != nil {
		when := observed(r.ObservedAt)
		switch {
		case r.Since == "":
			row("Claude login", "no standing rejection observed (%s)", when)
		case !protocol.ClaudeLoginObservationFresh(now, r.ObservedAt):
			row("Claude login", "rejection had stood for %s (%s)", age(r.ObservedAt.Time(), r.Since.Time()), when)
		case claudeLoginChangingOver(s, now):
			row("Claude login", "%s, rejection standing for %s (%s)", loginChangingOver, age(now, r.Since.Time()), when)
		default:
			row("Claude login", "rejection standing for %s without a newer login (%s)", age(now, r.Since.Time()), when)
		}
	}
	if w := state.Wake; w != nil {
		text := w.State
		switch w.State {
		case protocol.ClaudeWakeWaitingForLogin:
			text = "waiting for a newer login"
		case protocol.ClaudeWakeClear:
			text = "no hold or uncertainty observed"
		}
		row("Claude wake", "%s (%s)", text, observed(w.ObservedAt))
	}
	if h := state.LastHold; h != nil {
		row("Claude last login hold", "%s (%s)", strings.ReplaceAll(h.Outcome, "-", " "), observed(h.ObservedAt))
	}
}
