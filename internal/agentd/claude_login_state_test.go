package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
)

func TestClaudeLoginHeartbeatReportsStoppedThenAnswered(t *testing.T) {
	r := newClaudeSubagentRig(t)
	fixture, _ := loadClaudeSubagentFixture(t)
	r.load(fixture, true)
	at := r.created.Add(time.Minute)
	r.pollAt(at)

	var st protocol.Status
	r.d.Send = func(_ context.Context, status protocol.Status) error {
		st = status
		return nil
	}
	r.d.beat(t.Context())
	first := st.ClaudeLoginState
	if !first.Valid() || first.Subagents == nil || first.Subagents.Stopped != 3 || first.Subagents.Interrupted != 3 ||
		first.Subagents.RejectedRequests != 3 || first.Subagents.StoppedAfterNewerLoginSince != "" ||
		!first.Subagents.CoverageComplete || !first.Subagents.ObservedAt.Time().Equal(at) {
		t.Fatalf("unexpected first subagent summary %+v", first)
	}
	raw, err := json.Marshal(first)
	if err != nil || len(raw) > protocol.ClaudeLoginStateMaxBytes {
		t.Fatalf("bad summary wire size %d, error %v", len(raw), err)
	}
	for _, e := range r.record().Entries {
		for _, private := range []string{e.AgentID, e.Dir, e.Commit} {
			if private != "" && bytes.Contains(raw, []byte(private)) {
				t.Fatal("summary includes private incident data")
			}
		}
	}
	r.now = at.Add(time.Minute)
	r.d.beat(t.Context())
	if *st.ClaudeLoginState.Subagents != *first.Subagents ||
		*st.ClaudeLoginState.Rejection != *first.Rejection {
		t.Fatal("heartbeat refreshed the observation without a poll")
	}

	refresh := at.Add(2 * time.Minute)
	r.nextGeneration(2, refresh)
	r.d.beat(t.Context())
	later := st.ClaudeLoginState
	if later.Subagents.Stopped != 3 || !later.Subagents.StoppedAfterNewerLoginSince.Time().Equal(refresh) ||
		later.Rejection == nil || later.Rejection.Since != "" {
		t.Fatal("the new login should clear the standing rejection and leave the subagents stopped")
	}
	for id, child := range fixture.Children {
		original := strings.Join(r.rows(child.Rows), "\n")
		r.childTranscript("agent-"+id+".jsonl", strings.Join([]string{
			original, userTurn(refresh.Add(time.Second)), claudeSubagentTestAnswer(refresh.Add(2 * time.Second)),
		}, "\n"))
	}
	r.pollAt(refresh.Add(3 * time.Second))
	r.d.beat(t.Context())
	got := st.ClaudeLoginState.Subagents
	if got.Stopped != 0 || got.Answered != 3 || got.StoppedAfterNewerLoginSince != "" || got.RejectedRequests != 3 {
		t.Fatalf("unexpected recovery summary %+v", got)
	}
}

func TestClaudeLoginHeartbeatCountsNoIDAsUnknown(t *testing.T) {
	r := newClaudeSubagentRig(t)
	_, explore := loadClaudeSubagentFixture(t)
	r.load(explore, false)
	r.pollAt(r.created.Add(time.Minute))
	got := r.d.claudeLoginHeartbeat()
	if !got.Valid() || got.Subagents == nil || got.Subagents.NoID != 1 || got.Subagents.UnknownState != 1 ||
		got.Subagents.Stopped != 0 || got.Subagents.Answered != 0 || got.Subagents.RejectedRequests != 1 {
		t.Fatalf("bad no-id summary %+v", got)
	}
	raw, err := json.Marshal(got)
	if err != nil || bytes.Contains(raw, []byte(r.record().Entries[0].ParentToolID)) {
		t.Fatal("summary contains a tool ID")
	}
}

func TestClaudeLoginStandingRejectionAfterSameLoginAnswer(t *testing.T) {
	r := newClaudeHistoryRig(t)
	r.apply(1)
	first := r.created.Add(2 * time.Second)
	accepted := first.Add(time.Minute)
	last := first.Add(5 * time.Minute)
	r.transcript(history401(first, false), acceptedTurn(accepted), history401(last, false))
	r.observeAfter(last)
	state := r.d.claudeLoginHeartbeat()
	if !state.Valid() || state.Rejection == nil || state.Rejection.Since.Time().Before(last) ||
		!state.Rejection.ObservedAt.Time().Equal(r.now) {
		t.Fatalf("the first rejection is already resolved, report %+v", state)
	}
}

func TestClaudeLoginStateIncludesWakeAndHoldObservations(t *testing.T) {
	r := newClaudeHoldRig(t)
	r.armFirst()
	at := fixtureClaudeDue.Add(time.Minute)
	r.at(at)
	r.update(2, 2, at.Add(8*time.Hour))
	hold := r.h.lastOutcome.Load()
	if hold == nil || hold.Outcome != "released-after-write" || !hold.ObservedAt.Time().Equal(at) {
		t.Fatalf("bad hold outcome %+v", hold)
	}

	history := newClaudeHistoryRig(t)
	history.apply(1)
	rejectionAt := history.created.Add(time.Minute)
	history.transcript(history401(rejectionAt, false))
	history.observeAfter(rejectionAt.Add(claudeWakeHookDelay))
	wake := history.d.claudeLoginHeartbeat().Wake
	if wake == nil || wake.State != protocol.ClaudeWakeHeld || !wake.ObservedAt.Time().Equal(history.now) {
		t.Fatalf("bad wake observation %+v", wake)
	}
}
