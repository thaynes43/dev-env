package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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

func TestClaudeLoginStandingRejectionDoesNotRestartOnAnotherFailure(t *testing.T) {
	r := newClaudeSubagentRig(t)
	first := r.created.Add(2 * time.Second)
	accepted := first.Add(time.Minute)
	unresolved := first.Add(2 * time.Minute)
	r.transcript(history401(first, true), acceptedTurn(accepted), history401(unresolved, true))
	r.pollAt(unresolved.Add(time.Second))
	state := r.d.claudeLoginHeartbeat()
	if !state.Valid() || state.Rejection == nil || state.Rejection.Since.Time().Before(unresolved) ||
		!state.Rejection.ObservedAt.Time().Equal(r.now) {
		t.Fatalf("the first rejection is already resolved, report %+v", state)
	}
	r.restartDaemon()
	retry := unresolved.Add(2 * time.Minute)
	r.appendTurn(history401(retry, true))
	r.pollAt(retry.Add(time.Second))
	if got := r.d.claudeLoginHeartbeat().Rejection; got == nil || got.Since != state.Rejection.Since {
		t.Fatalf("another rejection on the same login changed when it began: %+v", got)
	}

	retries := make([]string, 0, claudeAuthCountLimit)
	for i := range int(claudeAuthCountLimit) {
		retries = append(retries, history401(retry.Add(time.Duration(i+1)*time.Second), true))
	}
	r.appendTurn(retries...)
	r.pollAt(retry.Add(2 * time.Minute))
	if h, _ := r.history(); h.Generations[0].RejectionCount != claudeAuthCountLimit {
		t.Fatal("fixture did not saturate the history")
	}
	if got := r.d.claudeLoginHeartbeat().Rejection; got == nil || got.Since != state.Rejection.Since {
		t.Fatalf("saturation changed the live standing rejection: %+v", got)
	}
	r.restartDaemon()
	r.pollAt(retry.Add(3 * time.Minute))
	if got := r.d.claudeLoginHeartbeat(); got != nil && got.Rejection != nil {
		t.Fatalf("restart invented a new start for a saturated rejection: %+v", got.Rejection)
	}
}

func TestClaudeLoginStandingRejectionRequiresReadableNewEvidence(t *testing.T) {
	r := newClaudeSubagentRig(t)
	at := r.created.Add(time.Minute)
	r.transcript(history401(at, false))
	r.pollAt(at.Add(time.Second))
	first := r.d.claudeLoginHeartbeat().Rejection
	if first == nil || first.Since == "" {
		t.Fatal("the rejection did not reach the initial observation")
	}

	path := filepath.Join(r.s.ClaudeConfigDir, "projects", "-work-repo", wakeConversation+".jsonl")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	r.pollAt(at.Add(2 * time.Minute))
	if got := r.d.claudeLoginHeartbeat().Rejection; got == nil || *got != *first {
		t.Fatalf("an unreadable transcript refreshed earlier evidence: %+v", got)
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

	history := newWakeRig(t, protocol.ModeRemote, true, true)
	_, failed := history.afterFailure()
	history.at(failed.Add(claudeWakeHookDelay))
	history.d.observeClaudeWake()
	wake := history.d.claudeLoginHeartbeat().Wake
	if wake == nil || wake.State != protocol.ClaudeWakeHeld || !wake.ObservedAt.Time().Equal(history.d.now()) {
		t.Fatalf("bad wake observation %+v", wake)
	}
}
