package agentd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type claudeSubagentFixture struct {
	Parent   []json.RawMessage
	Children map[string]struct {
		Metadata json.RawMessage
		Rows     []json.RawMessage
	}
}

func loadClaudeSubagentFixture(t *testing.T) (three, explore claudeSubagentFixture) {
	t.Helper()
	var fixture struct {
		Version        string
		Three, Explore claudeSubagentFixture
	}
	if err := json.Unmarshal(mustRead(t, "testdata/claude-subagent-2.1.354.json"), &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.Version != "2.1.354" {
		t.Fatal("unexpected CLI capture version")
	}
	return fixture.Three, fixture.Explore
}

type claudeSubagentRig struct {
	*claudeHistoryRig
	dir      string
	childDir string
}

func newClaudeSubagentRig(t *testing.T) *claudeSubagentRig {
	t.Helper()
	h := newClaudeHistoryRig(t)
	r := &claudeSubagentRig{claudeHistoryRig: h, dir: filepath.Join(h.s.WorkDir(), "shared"),
		childDir: filepath.Join(h.s.ClaudeConfigDir, "projects", "-work-repo", wakeConversation, "subagents")}
	// A pod-local ordinary checkout, shared by all three fixture children.
	writeRaw(t, filepath.Join(r.dir, ".git", "HEAD"), []byte(strings.Repeat("b", 40)+"\n"))
	r.apply(1)
	waitClaudeSubagentWorker(t, r.d)
	return r
}

func (r *claudeSubagentRig) rows(in []json.RawMessage) []string {
	r.t.Helper()
	lines := make([]string, 0, len(in))
	for _, raw := range in {
		var row map[string]json.RawMessage
		if err := json.Unmarshal(raw, &row); err != nil {
			r.t.Fatal(err)
		}
		var at time.Time
		if err := json.Unmarshal(row["timestamp"], &at); err != nil {
			r.t.Fatal(err)
		}
		origin := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		row["timestamp"], _ = json.Marshal(r.created.Add(at.Sub(origin)))
		if string(row["cwd"]) == `"/fixture/work/shared"` {
			row["cwd"], _ = json.Marshal(r.dir)
		}
		data, err := json.Marshal(row)
		if err != nil {
			r.t.Fatal(err)
		}
		lines = append(lines, string(data))
	}
	return lines
}

func (r *claudeSubagentRig) load(fixture claudeSubagentFixture, children bool) {
	r.t.Helper()
	r.transcript(r.rows(fixture.Parent)...)
	if children {
		for id, child := range fixture.Children {
			r.childTranscript("agent-"+id+".jsonl", strings.Join(r.rows(child.Rows), "\n"))
			writeRaw(r.t, filepath.Join(r.childDir, "agent-"+id+".meta.json"), child.Metadata)
		}
	}
}

func (r *claudeSubagentRig) pollAt(at time.Time) {
	r.t.Helper()
	r.now = at
	r.d.pollClaude(context.Background())
	waitClaudeSubagentWorker(r.t, r.d)
}

func (r *claudeSubagentRig) nextGeneration(n uint64, at time.Time) {
	r.t.Helper()
	r.now = at
	r.apply(n)
	waitClaudeSubagentWorker(r.t, r.d)
}

func (r *claudeSubagentRig) record() claudeSubagentRecord {
	r.t.Helper()
	record, raw, err := readClaudeSubagentRecord(r.s)
	if err != nil {
		r.t.Fatal(err)
	}
	for _, field := range []string{"synthetic private text", "toolUseResult", "authentication_failed", "usage", "prompt", "message"} {
		if bytes.Contains(raw, []byte(field)) {
			r.t.Fatalf("record retained transcript data %q", field)
		}
	}
	return record
}

func claudeSubagentByID(t *testing.T, record claudeSubagentRecord, id string) claudeSubagentIncident {
	t.Helper()
	for _, entry := range record.Entries {
		if entry.AgentID == id {
			return entry
		}
	}
	t.Fatal("missing subagent incident")
	return claudeSubagentIncident{}
}

func claudeSubagentTestAnswer(at time.Time) string {
	return acceptedTurnWith(at.Format(time.RFC3339Nano), "claude-sonnet-5-6", `{"input_tokens":3,"output_tokens":9}`, true)
}

func TestClaudeSubagentRecordPinnedThreeAndRefreshes(t *testing.T) {
	r := newClaudeSubagentRig(t)
	fixture, _ := loadClaudeSubagentFixture(t)
	r.load(fixture, true)
	start := r.created.Add(time.Minute)
	r.pollAt(start)
	first := r.record()
	if first.AppliedGeneration != 1 || first.DistinctSubagents != 3 || first.RejectedRequests != 3 || first.CoverageIncomplete {
		t.Fatalf("unexpected first record %+v", first)
	}
	for _, e := range first.Entries {
		if e.Kind != claudeSubagentInterrupted || e.State != claudeSubagentStopped ||
			e.RejectedGeneration != 1 || e.Dir != r.dir || e.Commit != strings.Repeat("b", 40) {
			t.Fatalf("unexpected child incident %+v", e)
		}
	}
	r.restartDaemon()
	refresh := start.Add(time.Minute)
	r.nextGeneration(2, refresh)
	second := r.record()
	if second.AppliedGeneration != 2 || second.DistinctSubagents != 3 || second.RejectedRequests != 3 {
		t.Fatalf("second generation lost or repeated evidence %+v", second)
	}
	for _, e := range second.Entries {
		if e.State != claudeSubagentStopped || e.RejectedGeneration != 1 {
			t.Fatalf("refresh rewrote the original failure %+v", e)
		}
	}
	id := second.Entries[0].AgentID
	original := strings.Join(r.rows(fixture.Children[id].Rows), "\n")
	name := "agent-" + id + ".jsonl"
	// An old request's delayed response cannot establish acceptance on a new login.
	r.childTranscript(name, strings.Join([]string{
		original, userTurn(refresh.Add(-time.Second)), claudeSubagentTestAnswer(refresh.Add(time.Second)),
	}, "\n"))
	r.pollAt(refresh.Add(2 * time.Second))
	if e := claudeSubagentByID(t, r.record(), id); e.State != claudeSubagentStopped {
		t.Fatalf("late old response changed the state %+v", e)
	}
	// The worker first sees the manual retry after another refresh. The
	// request and response still count against the second verified write.
	r.childTranscript(name, strings.Join([]string{
		original, userTurn(refresh.Add(3 * time.Second)), claudeSubagentTestAnswer(refresh.Add(4 * time.Second)),
	}, "\n"))
	r.nextGeneration(3, refresh.Add(5*time.Second))
	r.pollAt(refresh.Add(6 * time.Second))
	record := r.record()
	if e := claudeSubagentByID(t, record, id); e.State != claudeSubagentAnswered ||
		e.AnsweredGeneration != 2 || !e.AnsweredAt.Equal(refresh.Add(4*time.Second)) {
		t.Fatalf("manual retry was not attributed to the verified write %+v", e)
	}
	for _, e := range record.Entries {
		if e.AgentID != id && e.State != claudeSubagentStopped {
			t.Fatalf("one child's answer changed another child %+v", e)
		}
	}
	r.restartDaemon()
	r.pollAt(refresh.Add(7 * time.Second))
	if e := claudeSubagentByID(t, r.record(), id); e.State != claudeSubagentAnswered {
		t.Fatalf("restart lost the recorded answer %+v", e)
	}
	r.pollAt(start.Add(24 * time.Hour))
	if r.record().DistinctSubagents != 1 {
		t.Fatal("stopped incidents did not expire while the later answer was retained")
	}
	r.pollAt(refresh.Add(24*time.Hour + 4*time.Second))
	if r.record().DistinctSubagents != 0 {
		t.Fatal("answered incident did not expire")
	}
}

func TestClaudeSubagentRecordLongChildHasConclusiveSuffix(t *testing.T) {
	r := newClaudeSubagentRig(t)
	three, _ := loadClaudeSubagentFixture(t)
	r.load(three, true)
	pad := fmt.Sprintf(`{"type":"attachment","payload":%q}`, strings.Repeat("x", 1000))
	prefix := strings.Repeat(pad+"\n", 40)
	for id, child := range three.Children {
		r.childTranscript("agent-"+id+".jsonl", prefix+strings.Join(r.rows(child.Rows), "\n"))
	}
	at := r.created.Add(time.Minute)
	r.pollAt(at)
	got := r.record()
	if got.RejectedRequests != 3 || got.DistinctSubagents != 3 {
		t.Fatalf("clipped children were lost %+v", got)
	}
	for _, entry := range got.Entries {
		if entry.State != claudeSubagentStopped || entry.Kind != claudeSubagentInterrupted {
			t.Fatalf("complete rejection suffix was inconclusive %+v", entry)
		}
	}
	r.nextGeneration(2, at.Add(time.Second))
	id := got.Entries[0].AgentID
	name := "agent-" + id + ".jsonl"
	r.childTranscript(name, prefix+strings.Join(append(r.rows(three.Children[id].Rows),
		userTurn(at.Add(2*time.Second)), claudeSubagentTestAnswer(at.Add(3*time.Second))), "\n"))
	r.pollAt(at.Add(4 * time.Second))
	if entry := claudeSubagentByID(t, r.record(), id); entry.State != claudeSubagentAnswered {
		t.Fatalf("complete answer suffix was inconclusive %+v", entry)
	}
	id = got.Entries[1].AgentID
	name = "agent-" + id + ".jsonl"
	r.childTranscript(name, prefix+strings.Join(append(r.rows(three.Children[id].Rows),
		"{", userTurn(at.Add(2*time.Second)), claudeSubagentTestAnswer(at.Add(3*time.Second))), "\n"))
	r.pollAt(at.Add(5 * time.Second))
	if entry := claudeSubagentByID(t, r.record(), id); entry.State != claudeSubagentUnknown {
		t.Fatalf("a broken row after the rejection allowed an answer %+v", entry)
	}
}

func TestClaudeSubagentClippedChildUsesPreviouslyObservedRequest(t *testing.T) {
	r := newClaudeSubagentRig(t)
	r.transcript(userTurn(r.created.Add(time.Second)))
	at := r.created.Add(3 * time.Second)
	name := "agent-a123.jsonl"
	r.childTranscript(name, userTurn(at.Add(-time.Second))+"\n"+history401(at, true))
	r.pollAt(at.Add(time.Second))
	if entry := claudeSubagentByID(t, r.record(), "a123"); entry.State != claudeSubagentStopped {
		t.Fatalf("complete initial transcript did not establish the failure %+v", entry)
	}
	padding := fmt.Sprintf(`{"type":"attachment","timestamp":%q,"payload":%q}`,
		at.Add(-time.Second).Format(time.RFC3339Nano), strings.Repeat("x", 1000))
	r.childTranscript(name, userTurn(at.Add(-time.Second))+"\n"+strings.Repeat(padding+"\n", 20)+history401(at, true))
	r.restartDaemon()
	r.pollAt(at.Add(2 * time.Second))
	got := r.record()
	if entry := claudeSubagentByID(t, got, "a123"); entry.State != claudeSubagentStopped ||
		entry.RejectedGeneration != 1 || got.CoverageIncomplete {
		t.Fatalf("clipping lost a previously observed request %+v", got)
	}
}

func TestClaudeSubagentClippedParentCoverageUsesPreviousScan(t *testing.T) {
	r := newClaudeSubagentRig(t)
	at := r.created.Add(time.Minute)
	r.transcript(userTurn(at))
	r.pollAt(at.Add(time.Second)) // No incidents, so this scan is only in memory.
	if _, _, err := readClaudeSubagentRecord(r.s); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("empty pre-incident scan wrote a record")
	}
	r.childTranscript("agent-a123.jsonl", userTurn(at)+"\n"+history401(at.Add(time.Second), true))
	r.transcript(claudeSubagentParentPadding(at), userTurn(at.Add(2*time.Second)))
	r.pollAt(at.Add(3 * time.Second))
	if got := r.record(); got.CoverageIncomplete {
		t.Fatal("a clipped parent with overlap lost coverage")
	}
	r.restartDaemon()
	r.transcript(claudeSubagentParentPadding(at.Add(2*time.Second)), userTurn(at.Add(4*time.Second)))
	r.pollAt(at.Add(5 * time.Second))
	if got := r.record(); got.CoverageIncomplete {
		t.Fatal("restart ignored the saved observation time")
	}
	r.transcript(claudeSubagentParentPadding(at.Add(6*time.Second)), userTurn(at.Add(7*time.Second)))
	gapAt := at.Add(8 * time.Second)
	r.pollAt(gapAt)
	got := r.record()
	if !got.CoverageIncomplete || got.Entries[0].State != claudeSubagentStopped {
		t.Fatal("a gap in the parent tail was missed or affected a complete child")
	}
	r.pollAt(gapAt.Add(time.Second))
	if got := r.record(); !got.CoverageIncomplete || !got.OmittedUntil.Equal(gapAt.Add(claudeSubagentRetention)) {
		t.Fatal("overlapping parent tail cleared an unexpired coverage gap")
	}
	r.pollAt(gapAt.Add(claudeSubagentRetention - time.Second))
	if !r.record().CoverageIncomplete {
		t.Fatal("coverage gap expired early")
	}
	r.pollAt(gapAt.Add(claudeSubagentRetention))
	if got := r.record(); got.CoverageIncomplete || !got.OmittedUntil.IsZero() {
		t.Fatal("coverage gap did not expire after retention")
	}
}

func claudeSubagentParentPadding(stamp time.Time) string {
	row := fmt.Sprintf(`{"type":"attachment","timestamp":%q,"payload":%q}`,
		stamp.Format(time.RFC3339Nano), strings.Repeat("x", 1024))
	return strings.Repeat(row+"\n", 300)
}

func TestClaudeSubagentEmptyGapSurvivesRestart(t *testing.T) {
	r := newClaudeSubagentRig(t)
	if err := os.MkdirAll(r.childDir, 0o700); err != nil {
		t.Fatal(err)
	}
	at := r.created.Add(time.Minute)
	r.transcript(userTurn(at))
	r.pollAt(at.Add(time.Second))
	r.transcript(claudeSubagentParentPadding(at.Add(2*time.Second)), userTurn(at.Add(3*time.Second)))
	gapAt := at.Add(4 * time.Second)
	r.pollAt(gapAt)
	if got := r.record(); len(got.Entries) != 0 || !got.CoverageIncomplete {
		t.Fatal("did not persist the parent gap without incidents")
	}
	r.restartDaemon()
	r.pollAt(gapAt.Add(time.Second))
	if got := r.record(); len(got.Entries) != 0 || !got.CoverageIncomplete || !got.OmittedUntil.Equal(gapAt.Add(claudeSubagentRetention)) {
		t.Fatal("restart lost the saved parent gap without incidents")
	}
}

func TestClaudeSubagentChildFileBoundUsesModificationTime(t *testing.T) {
	r := newClaudeSubagentRig(t)
	at := r.created.Add(time.Minute)
	r.transcript(userTurn(at))
	setModified := func(i int, modified time.Time) {
		name := fmt.Sprintf("agent-%04x.jsonl", i)
		if err := os.Chtimes(filepath.Join(r.childDir, name), modified, modified); err != nil {
			t.Fatal(err)
		}
	}
	// Keep one known child in the record and make it older than the selected 32.
	r.childTranscript("agent-0000.jsonl", userTurn(at)+"\n"+history401(at.Add(time.Second), true))
	setModified(0, at.Add(time.Second))
	r.pollAt(at.Add(2 * time.Second))
	for i := 1; i < 40; i++ {
		r.childTranscript(fmt.Sprintf("agent-%04x.jsonl", i), userTurn(at))
		setModified(i, at.Add(2*time.Second))
	}
	r.pollAt(at.Add(3 * time.Second))
	if got := r.record(); got.CoverageIncomplete || got.DistinctSubagents != 1 {
		t.Fatal("omitting old children made coverage incomplete")
	} else if entry := claudeSubagentByID(t, got, "0000"); entry.State != claudeSubagentStopped {
		t.Fatal("omitting an unchanged child lost its recorded state")
	}
	r.restartDaemon()
	r.nextGeneration(2, at.Add(4*time.Second))
	if got := r.record(); got.CoverageIncomplete || claudeSubagentByID(t, got, "0000").State != claudeSubagentStopped {
		t.Fatal("restart or a new generation lost the unchanged child's state")
	}
	for i := range 40 {
		setModified(i, at.Add(5*time.Second+time.Duration(i)))
	}
	gapAt := at.Add(6 * time.Second)
	r.pollAt(gapAt)
	r.pollAt(gapAt.Add(time.Second))
	if got := r.record(); !got.CoverageIncomplete || !got.OmittedUntil.Equal(gapAt.Add(claudeSubagentRetention)) {
		t.Fatal("omitting recently modified children did not leave a lasting gap")
	} else if entry := claudeSubagentByID(t, got, "0000"); entry.State != claudeSubagentUnknown {
		t.Fatal("omitting a changed child kept a stale stopped state")
	}
}

func TestClaudeSubagentRecordCoalescesObservationTimeWrites(t *testing.T) {
	r := newClaudeSubagentRig(t)
	at := r.created.Add(time.Minute)
	r.transcript(userTurn(at.Add(-2 * time.Second)))
	r.childTranscript("agent-a123.jsonl", history401(at.Add(-time.Second), true))
	r.pollAt(at)
	path := r.s.statePath(claudeSubagentRecordFile)
	before := mustRead(t, path)
	pollAt := at.Add(59 * time.Second)
	r.pollAt(pollAt)
	if !bytes.Equal(mustRead(t, path), before) {
		t.Fatal("a time-only change rewrote the record inside a minute")
	}
	if !r.d.claudeSubagents.observedAt.Equal(pollAt) {
		t.Fatal("coalescing discarded the in-memory observation time")
	}
	r.pollAt(at.Add(time.Minute))
	if !r.record().ObservedAt.Equal(at.Add(time.Minute)) {
		t.Fatal("saved observation time did not advance after a minute")
	}
	r.transcript("{", userTurn(at.Add(time.Minute)))
	r.pollAt(at.Add(time.Minute + time.Second))
	if got := r.record(); !got.CoverageIncomplete || !got.OmittedUntil.IsZero() {
		t.Fatal("coalescing hid a transient coverage change")
	}
	r.transcript(userTurn(at.Add(time.Minute)))
	r.pollAt(at.Add(time.Minute + 2*time.Second))
	if r.record().CoverageIncomplete {
		t.Fatal("a broken parent row left a lasting coverage gap")
	}
}

func TestClaudeSubagentRecordParentResultWithoutID(t *testing.T) {
	_, explore := loadClaudeSubagentFixture(t)
	t.Run("linked pinned transcript", func(t *testing.T) {
		r := newClaudeSubagentRig(t)
		r.load(explore, true)
		r.pollAt(r.created.Add(time.Minute))
		got := r.record()
		if got.RejectedRequests != 1 || got.DistinctSubagents != 1 || got.CoverageIncomplete ||
			got.Entries[0].Kind != claudeSubagentBeforeStart || got.Entries[0].State != claudeSubagentStopped {
			t.Fatalf("foreground result duplicated or hid its child %+v", got)
		}
	})
	t.Run("synthetic absence of the pinned transcript", func(t *testing.T) {
		r := newClaudeSubagentRig(t)
		r.load(explore, false)
		if err := os.MkdirAll(r.childDir, 0o700); err != nil {
			t.Fatal(err)
		}
		r.pollAt(r.created.Add(time.Minute))
		got := r.record()
		if got.RejectedRequests != 1 || got.DistinctSubagents != 0 || len(got.Entries) != 1 ||
			got.Entries[0].Kind != claudeSubagentNoID || got.Entries[0].State != claudeSubagentUnknown ||
			got.Entries[0].AgentID != "" || got.Entries[0].Dir != "" {
			t.Fatalf("wrong no-id record %+v", got)
		}
		r.nextGeneration(2, r.created.Add(2*time.Minute))
		if r.record().Entries[0].State != claudeSubagentUnknown {
			t.Fatal("a new generation cannot answer a result without a transcript")
		}
		// The linked child can arrive after the parent result has left its tail.
		r.load(explore, true)
		r.transcript(userTurn(r.created.Add(3 * time.Minute)))
		r.pollAt(r.created.Add(4 * time.Minute))
		got = r.record()
		if got.RejectedRequests != 1 || got.DistinctSubagents != 1 || len(got.Entries) != 1 {
			t.Fatalf("late matching transcript was counted alongside the parent result %+v", got)
		}
	})
}

func TestClaudeSubagentRecordIncompleteEvidence(t *testing.T) {
	r := newClaudeSubagentRig(t)
	r.transcript(userTurn(r.created.Add(time.Second)))
	at := r.created.Add(2 * time.Second)
	name := "agent-a123.jsonl"
	// Force the tail to elide any earlier answer. The bad child name
	// also contains a valid rejection and must not become an identity.
	r.childTranscript(name, strings.Repeat("x", claudeAuthChildTail)+"\n"+history401(at, true))
	r.childTranscript("agent-not-an-id.jsonl", history401(at, true))
	r.pollAt(at.Add(time.Second))
	got := r.record()
	if !got.CoverageIncomplete || got.DistinctSubagents != 1 || got.Entries[0].Kind != claudeSubagentUnknownKind ||
		got.Entries[0].State != claudeSubagentUnknown {
		t.Fatalf("clipped or bad-name evidence was promoted %+v", got)
	}
	r.childTranscript(name, strings.Join([]string{userTurn(at.Add(-time.Second)), history401(at, true)}, "\n"))
	r.nextGeneration(2, at.Add(2*time.Second))
	answer := strings.Join([]string{history401(at, true), userTurn(at.Add(3 * time.Second)), claudeSubagentTestAnswer(at.Add(4 * time.Second))}, "\n")
	writeRaw(t, filepath.Join(r.childDir, name), []byte(answer)) // Provider has not finished its final line.
	r.pollAt(at.Add(5 * time.Second))
	if got := r.record(); !got.CoverageIncomplete || got.Entries[0].State != claudeSubagentUnknown {
		t.Fatalf("a partial line became an answer %+v", got)
	}
	if err := os.Remove(filepath.Join(r.childDir, name)); err != nil {
		t.Fatal(err)
	}
	r.pollAt(at.Add(6 * time.Second))
	if got := r.record(); got.Entries[0].State != claudeSubagentUnknown {
		t.Fatalf("missing transcript became an answer %+v", got)
	}
	r.childTranscript(name, answer)
	// A partial state file must never supply a successful answer.
	path := r.s.statePath(claudeSubagentRecordFile)
	saved := mustRead(t, path)
	if err := writeClaudePrivateAtomic(path, []byte("{")); err != nil {
		t.Fatal(err)
	}
	r.pollAt(at.Add(7 * time.Second))
	if _, _, err := readClaudeSubagentRecord(r.s); err == nil {
		t.Fatal("partial state was accepted or replaced")
	}
	if err := writeClaudePrivateAtomic(path, saved); err != nil {
		t.Fatal(err)
	}
	r.pollAt(at.Add(8 * time.Second))
	if got := r.record(); got.Entries[0].State != claudeSubagentAnswered {
		t.Fatalf("complete evidence did not establish an answer %+v", got)
	}
}

func TestClaudeSubagentRecordCountsRequestsAndClearsOnLaunch(t *testing.T) {
	r := newClaudeSubagentRig(t)
	r.transcript(userTurn(r.created.Add(time.Second)))
	at := r.created.Add(2 * time.Second)
	r.childTranscript("agent-ab12.jsonl", strings.Join([]string{
		userTurn(at), history401(at.Add(time.Second), true),
		userTurn(at.Add(2 * time.Second)), history401(at.Add(3*time.Second), true),
		userTurn(at.Add(4 * time.Second)), history401(at.Add(5*time.Second), true),
	}, "\n"))
	r.pollAt(at.Add(6 * time.Second))
	r.pollAt(at.Add(7 * time.Second))
	if got := r.record(); got.RejectedRequests != 3 || got.DistinctSubagents != 1 ||
		got.Entries[0].Commit != "" || got.Entries[0].Dir != "" {
		t.Fatalf("requests, subagents or missing worktree conflated %+v", got)
	}
	launch := Launch{BootID: "123456abcdef", CreatedAt: at.Add(8 * time.Second), ConversationID: wakeConversation, TUI: true, Dir: "/work/repo"}
	writeJSON(t, r.s.statePath(bootFile), bootRecord{BootID: launch.BootID})
	writeJSON(t, r.s.statePath(resumeFile), launch)
	r.pollAt(at.Add(9 * time.Second))
	got := r.record()
	if len(got.Entries) != 0 || got.Launch.BootID != launch.BootID {
		t.Fatalf("a new launch retained older incidents %+v", got)
	}
}

func TestClaudeSubagentRecordRecoversFromPersistentCorruption(t *testing.T) {
	for _, newLaunch := range []bool{false, true} {
		t.Run(fmt.Sprintf("new launch %t", newLaunch), func(t *testing.T) {
			r := newClaudeSubagentRig(t)
			at := r.created.Add(time.Minute)
			r.transcript(userTurn(at))
			r.childTranscript("agent-a123.jsonl", userTurn(at)+"\n"+history401(at.Add(time.Second), true))
			r.pollAt(at.Add(2 * time.Second))
			path := r.s.statePath(claudeSubagentRecordFile)
			if err := writeClaudePrivateAtomic(path, []byte("{")); err != nil {
				t.Fatal(err)
			}
			r.pollAt(at.Add(3 * time.Second))
			if _, _, err := readClaudeSubagentRecord(r.s); !errors.Is(err, errClaudeSubagentRecordInvalid) {
				t.Fatal("one invalid read immediately reset the record")
			}
			if newLaunch {
				launch := Launch{BootID: "123456abcdef", CreatedAt: at.Add(4 * time.Second), ConversationID: wakeConversation, TUI: true, Dir: "/work/repo"}
				writeJSON(t, r.s.statePath(bootFile), bootRecord{BootID: launch.BootID})
				writeJSON(t, r.s.statePath(resumeFile), launch)
				r.pollAt(at.Add(5 * time.Second))
				if got := r.record(); !got.CoverageIncomplete || len(got.Entries) != 0 || got.Launch.BootID != launch.BootID {
					t.Fatalf("new launch did not rebuild the corrupt file %+v", got)
				}
				return
			}
			r.pollAt(at.Add(4 * time.Second))
			if _, _, err := readClaudeSubagentRecord(r.s); !errors.Is(err, errClaudeSubagentRecordInvalid) {
				t.Fatal("the record was rebuilt before the third invalid read")
			}
			r.pollAt(at.Add(5 * time.Second))
			if got := r.record(); !got.CoverageIncomplete || len(got.Entries) != 1 {
				t.Fatalf("persistent corruption did not rebuild the record %+v", got)
			}
			r.pollAt(at.Add(6 * time.Second))
			if got := r.record(); !got.CoverageIncomplete || !got.OmittedUntil.Equal(at.Add(5*time.Second+claudeSubagentRetention)) {
				t.Fatal("a clean scan cleared the gap left by rebuilding an invalid record")
			}
		})
	}
}

func TestClaudeSubagentRecordOverflow(t *testing.T) {
	t.Run("transcript scan", func(t *testing.T) {
		r := newClaudeSubagentRig(t)
		r.transcript(userTurn(r.created.Add(time.Second)))
		at := r.created.Add(2 * time.Second)
		for i := range claudeAuthChildFiles + 1 {
			r.childTranscript(fmt.Sprintf("agent-%04x.jsonl", i), history401(at, true))
		}
		for i := range claudeAuthChildEntries {
			writeRaw(t, filepath.Join(r.childDir, fmt.Sprintf("other-%04x", i)), nil)
		}
		r.pollAt(at.Add(time.Second))
		got := r.record()
		if !got.CoverageIncomplete || got.DistinctSubagents == 0 || got.DistinctSubagents > claudeAuthChildFiles ||
			got.RejectedRequests != got.DistinctSubagents {
			t.Fatalf("unbounded or misleading scan %+v", got)
		}
	})
	t.Run("record bytes and entries", func(t *testing.T) {
		r := newClaudeSubagentRig(t)
		for requestCount, want := range map[int]int{1: claudeSubagentRecordEntries, claudeSubagentRejectionLimit: 0} {
			record := claudeSubagentRecord{Version: 1, Launch: claudeAuthLaunch{BootID: historyBootID, CreatedAt: r.created, Source: claudeSourceProjection},
				ObservedAt: r.created.Add(time.Minute), AppliedGeneration: 1}
			for i := range claudeSubagentRecordEntries + 1 {
				at := r.created.Add(time.Duration(claudeSubagentRecordEntries+1-i) * time.Millisecond)
				entry := claudeSubagentIncident{AgentID: fmt.Sprintf("%04x", i), Kind: claudeSubagentInterrupted,
					State: claudeSubagentStopped, FirstRejectedAt: at, LastRejection: claudeAuthTime{At: at, PrecisionNanos: 1},
					Dir: r.dir, RejectedGeneration: 1}
				for j := range requestCount {
					entry.SeenRejections = append(entry.SeenRejections, claudeSubagentRejection{
						EntryID: fmt.Sprintf("00000000-0000-4000-8000-%012x", j), At: at.Add(time.Duration(j))})
				}
				record.Entries = append(record.Entries, entry)
			}
			saveClaudeSubagentRecord(r.s, record, nil, time.Time{})
			got, raw, err := readClaudeSubagentRecord(r.s)
			if err != nil || len(raw) >= claudeSubagentRecordBytes || !got.CoverageIncomplete ||
				got.OmittedUntil.IsZero() || len(got.Entries) == 0 || got.Entries[0].AgentID != "0000" ||
				(want != 0 && len(got.Entries) != want) || (want == 0 && len(got.Entries) >= claudeSubagentRecordEntries) {
				t.Fatalf("record bounds not enforced, %d entries and %d bytes, %v", len(got.Entries), len(raw), err)
			}
		}
	})
}

func TestClaudeSubagentRecordBusyDoesNotDelayProjection(t *testing.T) {
	r := newClaudeSubagentRig(t)
	lock, err := lockClaudeState(r.s.StateDir, claudeSubagentRecordLock, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Close() }()
	r.transcript(userTurn(r.created.Add(time.Second)))
	r.childTranscript("agent-a123.jsonl", history401(r.created.Add(2*time.Second), true))
	r.nextGeneration(2, r.created.Add(time.Minute))
	if got := readClaudeAppliedHistory(r.s, 2); got.CredentialWrittenAt.IsZero() || r.d.claudeSyncErr != nil {
		t.Fatal("busy optional state affected the credentials write")
	}
	if _, _, err := readClaudeSubagentRecord(r.s); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a busy subagent record was replaced")
	}
}

func TestClaudeSubagentRecordRequiresKnownWrite(t *testing.T) {
	r := newClaudeSubagentRig(t)
	r.transcript(userTurn(r.created.Add(time.Second)))
	at := r.created.Add(2 * time.Second)
	name := "agent-a123.jsonl"
	r.childTranscript(name, history401(at, true))
	r.pollAt(at.Add(time.Second))
	confirmed := at.Add(2 * time.Second)
	recordClaudeApplied(r.s, 2, confirmed, time.Time{})
	r.childTranscript(name, strings.Join([]string{
		history401(at, true), userTurn(confirmed.Add(time.Second)), claudeSubagentTestAnswer(confirmed.Add(2 * time.Second)),
	}, "\n"))
	r.pollAt(confirmed.Add(3 * time.Second))
	got := r.record()
	if got.AppliedGeneration != 2 || got.Entries[0].State != claudeSubagentUnknown {
		t.Fatalf("confirmation without a write was treated as a new answer %+v", got)
	}
}

func TestClaudeSubagentWorktreeHeadStaysInPodWorkDirs(t *testing.T) {
	r := newClaudeSubagentRig(t)
	const ref = "refs/heads/branch"
	head := strings.Repeat("a", 40)
	root := filepath.Join(r.s.WorkDir(), "linked")
	admin := filepath.Join(r.s.ReposDir(), "demo", ".git", "worktrees", "linked")
	common := filepath.Dir(filepath.Dir(admin))
	writeRaw(t, filepath.Join(root, ".git"), []byte("gitdir: "+admin+"\n"))
	writeRaw(t, filepath.Join(admin, "commondir"), []byte("../..\n"))
	writeRaw(t, filepath.Join(admin, "HEAD"), []byte("ref: "+ref+"\n"))
	writeRaw(t, filepath.Join(common, "packed-refs"), []byte(head+" "+ref+"\n"))
	subdir := filepath.Join(root, "src")
	if err := os.MkdirAll(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := readClaudeSubagentLocation(r.s, subdir); got.dir != subdir || got.commit != head {
		t.Fatalf("linked worktree HEAD was not resolved %+v", got)
	}
	head = strings.Repeat("c", 40)
	writeRaw(t, filepath.Join(common, ref), []byte(head+"\n"))
	if got := readClaudeSubagentLocation(r.s, root); got.commit != head {
		t.Fatalf("loose branch ref did not take precedence %+v", got)
	}
	outside := t.TempDir()
	writeRaw(t, filepath.Join(outside, "HEAD"), []byte(head+"\n"))
	writeRaw(t, filepath.Join(root, ".git"), []byte("gitdir: "+outside+"\n"))
	if got := readClaudeSubagentLocation(r.s, root); got.dir != root || got.commit != "" {
		t.Fatalf("followed an administrative path outside the pod's work directories %+v", got)
	}
	link := filepath.Join(r.s.WorkDir(), "linked-outside")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	if got := readClaudeSubagentLocation(r.s, link); got.dir != "" || got.commit != "" {
		t.Fatalf("followed a symlink outside the pod's work directories %+v", got)
	}
	missing := filepath.Join(r.s.WorkDir(), "missing")
	if got := readClaudeSubagentLocation(r.s, missing); got.dir != missing || got.commit != "" {
		t.Fatalf("missing worktree was attributed a commit %+v", got)
	}
}
