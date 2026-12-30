package frontdoor

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/agentrun"
	"github.com/thaynes43/dev-env/internal/apiserver/apiv1"
)

func TestDuetOpworkUsesTheCheckedLockAndBoundsComments(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "python3", "-I", "-B", "testdata/duet_opwork_proof.py",
		"../../images/agent/tools/openproject/opwork.py")
	cmd.Env = []string{"OPWORK_SESSION=claude-duet", "OPWORK_WRITE_ORIGIN=claude-duet"}
	var output capBuffer
	output.max = 4096
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Run(); err != nil {
		t.Fatalf("offline opwork proof: %v\n%s", err, output.String())
	}
}

func TestDuetReservedCommentMarkersNeverReachOpwork(t *testing.T) {
	p := newDuetProof(t)
	token := p.login().AccessToken
	before := p.workCalls()
	for _, text := range []string{"A note with OPwORK:note=fixture", "\u2003\n\tStructured checkpoint\n\nfixture"} {
		p.wantTool(token, "backlog_comment", map[string]any{"id": 41, "text": text}, true, "reserved tracker marker")
		p.wantTool(token, "backlog_order", map[string]any{"id": 41, "priority": text}, true, "reserved tracker marker")
	}
	if p.workCalls() != before {
		t.Fatal("a reserved marker reached the tracker helper")
	}
}

func newDuetOpworkProof(t *testing.T) (*duetProof, string) {
	t.Helper()
	p := newDuetProof(t)
	return p, installDuetOpworkFixture(t, p)
}

func installDuetOpworkFixture(t *testing.T, p *duetProof) string {
	t.Helper()
	source, err := filepath.Abs("../../images/agent/tools/openproject/opwork.py")
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := filepath.Abs("testdata/duet_opwork_proof.py")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(p.dir, "board.json")
	script := "#!/usr/bin/env python3\nimport runpy, sys\nsys.argv[:1] = [" +
		strconv.Quote(fixture) + ", " + strconv.Quote(source) + ", " + strconv.Quote(path) +
		"]\nrunpy.run_path(sys.argv[0], run_name='__main__')\n"
	writeFile(t, p.cfg.Opwork, script)
	return path
}

type duetProofBoard struct {
	Item        map[string]any `json:"item"`
	Comments    []string       `json:"comments"`
	Patches     int            `json:"patches"`
	PatchLocks  []int          `json:"patch_locks"`
	Race        bool           `json:"race"`
	Status      string         `json:"status"`
	Created     map[string]any `json:"created,omitempty"`
	Invocations []string       `json:"invocations,omitempty"`
}

func readDuetProofBoard(t *testing.T, path string) duetProofBoard {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state duetProofBoard
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	return state
}

func TestDuetBoardTextThroughMCP(t *testing.T) {
	p, path := newDuetOpworkProof(t)
	token := p.login().AccessToken
	store := func(state duetProofBoard) { writeFile(t, path, string(mustJSON(t, state))) }
	load := func() duetProofBoard { return readDuetProofBoard(t, path) }

	scope := strings.Repeat("Café scope mentions Meatball.\r\n", 90)
	acceptance := strings.Repeat("A full acceptance sentence.\n", 70)
	constraints := strings.Repeat("A full constraint sentence.\n", 75)
	rawField := func(text string) map[string]string { return map[string]string{"raw": text} }
	state := duetProofBoard{
		Item: map[string]any{
			"lockVersion": 9, "subject": "A title about Meatball", "customField6": "meatball-fixture-key",
			"description": rawField(scope), "customField4": rawField(acceptance), "customField5": rawField(constraints),
		},
		Comments: []string{},
	}
	store(state)
	id := map[string]any{"id": 41}
	comment := "Ask Meatball to check the board."
	p.wantTool(token, "backlog_comment", map[string]any{"id": 41, "text": comment}, false, "recorded")
	show := func(want ...string) string { return p.wantTool(token, "backlog_show", id, false, want...) }
	result := show("A title about Meatball", "source-key: [redacted]-fixture-key", comment,
		"description: "+scope, "acceptance: "+acceptance, "constraints: "+constraints)
	matches := regexp.MustCompile(`lock=(\d+)`).FindStringSubmatch(result)
	if len(matches) != 2 || matches[1] != "9" {
		t.Fatal("backlog_show did not return the item lock")
	}
	lock, err := strconv.Atoi(matches[1])
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]string{"description": scope, "acceptance": acceptance, "constraints": constraints}
	groom := func(lock any, fields map[string]string, failure bool, want ...string) {
		p.wantTool(token, "backlog_groom", map[string]any{"id": 41, "lock": lock, "fields": fields}, failure, want...)
	}
	for _, invalid := range []any{nil, -1, 1.5, "9"} {
		groom(invalid, fields, true, "lock must be")
	}
	groom(lock, map[string]string{"description": "Board text [redacted]"}, true, "description contains", "save the placeholder")
	groom(lock, map[string]string{"constraints": "Board text [truncated]"}, true, "constraints contains", "save the placeholder")
	if got := load(); got.Patches != 0 || len(got.Comments) != 1 || !strings.Contains(got.Comments[0], comment) {
		t.Fatal("a refused groom wrote to the board or the comment changed")
	}

	groom(lock, fields, false, "groomed (read back)")
	show("lock=10", "description: "+scope, "acceptance: "+acceptance, "constraints: "+constraints)
	groom(lock, map[string]string{"description": "stale overwrite"}, true, "read it again")
	state = load()
	if state.Patches != 1 || len(state.Comments) != 2 {
		t.Fatal("the stale groom sent a write")
	}
	state.Race = true
	store(state)
	groom(lock+1, map[string]string{"description": "racing overwrite"}, true, "read it again")
	show("lock=11", "description: edit made during the PATCH")
	state = load()
	if state.Patches != 2 || len(state.Comments) != 2 {
		t.Fatal("the racing groom retried or wrote an attribution comment")
	}
	state.Item["description"] = rawField(scope)
	state.Item["customField2"] = "meatball-fixture-owner"
	store(state)
	show("owner=<[redacted]-fixture-owner>")
	groom(lock+2, fields, false, `owner: "meatball-fixture-owner"`)
	state = load()
	delete(state.Item, "customField2")

	startArgs := map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-5", "hours": 2, "workers": 1}
	for _, field := range []struct{ key, name, content string }{
		{"description", "scope", scope},
		{"customField4", "acceptance", acceptance},
		{"customField5", "constraints", constraints},
	} {
		state.Item[field.key] = rawField(strings.Repeat("界", opworkOutputCap/3))
		store(state)
		if text := show(); !strings.Contains(text, "lock=12") || !strings.Contains(text, "\n[truncated]\n") {
			t.Errorf("large %s did not return the current lock and truncation marker", field.name)
		}
		state.Item[field.key] = rawField(strings.Repeat("界", protocol.MaxPromptBytes/3+1))
		store(state)
		p.wantTool(token, "coordinator_start", startArgs, true, field.name, "does not fit in the coordinator prompt")
		state.Item[field.key] = rawField(field.content)
	}
	state.Item["customField5"] = rawField(strings.Repeat("<", protocol.MaxPromptBytes/6))
	store(state)
	p.wantTool(token, "coordinator_start", startArgs, true, "constraints does not fit in the coordinator prompt")
	if got := load(); got.Patches != 3 || got.Item["customField2"] != nil {
		t.Fatal("an oversized brief wrote a claim")
	}
	if _, creates := p.operator.snapshot(); len(creates) != 0 {
		t.Fatal("an oversized brief started a coordinator")
	}

	state.Item["customField5"] = rawField(constraints)
	store(state)
	p.wantTool(token, "coordinator_start", startArgs, false, "duet-started-41")
	_, creates := p.operator.snapshot()
	if len(creates) != 1 {
		t.Fatalf("want one coordinator create, got %d", len(creates))
	}
	_, block, found := strings.Cut(creates[0].Prompt, "<openproject-item-data>\n")
	data, _, closed := strings.Cut(block, "\n</openproject-item-data>")
	var item agentrun.DuetWorkItem
	if !found || !closed || json.Unmarshal([]byte(data), &item) != nil ||
		item.Subject != "A title about Meatball" ||
		item.Description != scope || item.Acceptance != acceptance || item.Constraints != constraints {
		t.Fatal("the coordinator brief did not preserve the complete board text")
	}
}

func TestDuetShowsLargeItemAfterRedactingTheCompleteField(t *testing.T) {
	p, path := newDuetOpworkProof(t)
	token := p.login().AccessToken
	id := map[string]any{"id": 41}
	const owner = "agent | worktree previous-coord | branch agent/previous-coord"
	state := duetProofBoard{
		Item:     map[string]any{"lockVersion": 72, "subject": "Large fixture item", "customField2": owner},
		Status:   "In review",
		Comments: []string{"recent fixture comment"},
	}
	store := func(description string) {
		state.Item["description"] = map[string]string{"raw": description}
		writeFile(t, path, string(mustJSON(t, state)))
	}
	const tail = "description starts here "
	store(tail + strings.Repeat("x", 2<<20))
	got := p.wantTool(token, "backlog_show", id, false, "[In review]", "lock=72", "owner=<"+owner+">", "\n[truncated]\n", "recent fixture comment")
	beforeMarker, _, found := strings.Cut(got, "\n[truncated]\n")
	_, body, hasBody := strings.Cut(beforeMarker, tail)
	if !found || !hasBody || len(body) < 1000 || len(got) > opworkOutputCap {
		t.Fatal("large item did not return bounded field text with the legacy truncation marker")
	}
	// Twelve bytes of this fake credential fit before the cut. The complete
	// credential must be redacted while it still matches the scrubber.
	const fake = "ghp_made_up_fixture_1234567890"
	store(tail + strings.Repeat("x", len(body)-12) + " " + fake + strings.Repeat("界", 50_000))
	got = p.wantTool(token, "backlog_show", id, false, "[redacted]", "\n[truncated]\n")
	if strings.Contains(got, "ghp_") || len(got) > opworkOutputCap || !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
		t.Fatal("truncation exposed a credential fragment or invalid UTF-8")
	}
}

func TestDuetArchivedOwnerTakeoverOnlyOnStart(t *testing.T) {
	finished := &apiv1.AgentStatus{State: "exited", Task: &apiv1.TaskResult{FinishedAt: time.Now(), Subtype: "success"}}
	for _, tc := range []struct {
		name       string
		agent      *apiv1.AgentStatus
		reason     string
		want       string
		blocked    bool
		checkClose bool
	}{
		{"finished and reclaimed", finished, "Reclaimed", "duet-started-41", false, true},
		{"finished without proof", finished, "", "exactly one TerminalTaskPodReclaim", true, false},
		{"finished and expiry protected", finished, "Protected", "pod was reclaimed after its workers stopped", true, false},
		{"archived before task ended", &apiv1.AgentStatus{State: "busy"}, "", "duet-started-41", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, path := newDuetOpworkProof(t)
			token := p.login().AccessToken
			previous := proofSession("duet-coord", duetAccount, 41)
			previous.Phase, previous.AgentStatus, previous.Conditions = "Archived", tc.agent, nil
			if tc.reason != "" {
				previous.Conditions = []apiv1.Condition{{Type: conditionTerminalTaskReclaim, Reason: tc.reason}}
			}
			p.operator.mu.Lock()
			p.operator.coordinator = &previous
			p.operator.mu.Unlock()
			const owner = "agent | worktree duet-coord | branch agent/duet-coord"
			writeFile(t, path, string(mustJSON(t, duetProofBoard{
				Item: map[string]any{"customField2": owner, "lockVersion": 9}, Comments: []string{},
			})))
			if tc.checkClose {
				p.wantTool(token, "backlog_close", map[string]any{"id": 41, "evidence": "fixture task finished"}, true,
					"Takeover not attempted", "phase is not Suspended")
				if state := readDuetProofBoard(t, path); state.Patches != 0 || state.Item["customField2"] != owner {
					t.Fatal("close changed an archived owner's item")
				}
			}
			args := map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-5", "hours": 2, "workers": 1}
			if tc.blocked {
				p.wantTool(token, "coordinator_start", args, true, tc.want, "A person can release the item")
				if state := readDuetProofBoard(t, path); state.Patches != 0 || state.Item["customField2"] != owner {
					t.Fatal("start tried to claim without reclaim proof")
				}
				return
			}
			p.wantTool(token, "coordinator_start", args, false, tc.want)
			if state := readDuetProofBoard(t, path); state.Patches != 1 || state.Item["customField2"] != duet {
				t.Fatal("start did not take over the archived owner's item")
			}
		})
	}
}

func TestDuetClaimRecoveryThroughMCP(t *testing.T) {
	p, path := newDuetOpworkProof(t)
	token := p.login().AccessToken
	startArgs := map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-5", "hours": 2, "workers": 1}
	releaseArgs := map[string]any{"id": 41, "status": "Ungroomed"}
	store := func(owner, status string) {
		writeFile(t, path, string(mustJSON(t, duetProofBoard{
			Item: map[string]any{"customField2": owner, "lockVersion": 9}, Status: status, Comments: []string{},
		})))
	}
	replyWith := func(reply func(http.ResponseWriter, apiv1.CreateSessionRequest)) {
		p.operator.mu.Lock()
		defer p.operator.mu.Unlock()
		p.operator.createReply = reply
	}
	refusal := func(status int) func(http.ResponseWriter, apiv1.CreateSessionRequest) {
		return func(w http.ResponseWriter, _ apiv1.CreateSessionRequest) {
			writeJSON(w, status, apiv1.ErrorResponse{Error: apiv1.Error{
				Code: "fixture_refusal", Message: "fixture operator refusal",
			}})
		}
	}
	start := func(failure bool, want ...string) string {
		return p.wantTool(token, "coordinator_start", startArgs, failure, want...)
	}
	check := func(owner, status string, locks ...int) {
		t.Helper()
		state := readDuetProofBoard(t, path)
		if state.Item["customField2"] != owner || state.Status != status || !slices.Equal(state.PatchLocks, locks) {
			t.Errorf("unexpected board owner, status or patch locks after the start or release")
		}
	}
	for _, c := range []struct {
		status   int
		restores bool
	}{
		{503, false},
		{429, true},
		{409, false},
		{408, false},
		{422, true},
	} {
		store("", "Ready")
		replyWith(refusal(c.status))
		if c.restores {
			start(true, "fixture operator refusal", "is unclaimed again")
			check("", "Ready", 9, 10)
		} else {
			start(true, "fixture operator refusal", "remains claimed", "Check session_list")
			check(duet, "In progress", 9)
		}
	}
	for _, status := range []int{200, 429, 502} {
		store("", "Ready")
		replyWith(func(w http.ResponseWriter, _ apiv1.CreateSessionRequest) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte("unreadable response"))
		})
		start(true, "remains claimed", "Check session_list")
		check(duet, "In progress", 9)
	}

	owner := "agent | worktree duet-owner-41 | branch agent/duet-owner-41"
	store(owner, "In review")
	replyWith(refusal(429))
	start(true, "returned to its previous coordinator")
	check(owner, "In review", 9, 10)
	store(duet, "In review")
	start(true, "already claimed by Claude Duet")
	check(duet, "In review")

	store("", "Ready")
	replyWith(func(w http.ResponseWriter, _ apiv1.CreateSessionRequest) {
		// Simulate a board edit after the rollback reads its checked claim,
		// immediately before OpenProject compares the PATCH lock.
		board := duetProofBoard{
			Item:   map[string]any{"customField2": duet, "lockVersion": 10},
			Status: "In progress", PatchLocks: []int{9}, Patches: 1, Race: true, Comments: []string{},
		}
		raw, err := json.Marshal(board)
		if err != nil || os.WriteFile(path, raw, 0o600) != nil {
			t.Error("could not stage concurrent board edit")
			w.WriteHeader(500)
			return
		}
		refusal(429)(w, apiv1.CreateSessionRequest{})
	})
	start(true, "changed after the claim", "Read it again")
	check(duet, "In progress", 9, 10)
	raced := readDuetProofBoard(t, path)
	if raced.Item["lockVersion"] != float64(11) || raced.Item["description"].(map[string]any)["raw"] != "edit made during the PATCH" {
		t.Fatal("restore overwrote the concurrent board edit")
	}

	store("", "Ready")
	replyWith(refusal(429))
	start(true, "is unclaimed again")
	replyWith(func(w http.ResponseWriter, in apiv1.CreateSessionRequest) {
		s := proofSession("duet-started-41", duetAccount, 41)
		s.IdempotencyKey = in.IdempotencyKey
		if s.IdempotencyKey != "coordinator-41-claim-12" {
			t.Error("retry did not bind its own claim lock")
		}
		writeJSON(w, http.StatusCreated, s)
	})
	start(false, "duet-started-41")
	check(duet, "In progress", 9, 10, 11)

	p.operator.mu.Lock()
	p.operator.liveItem = 41
	p.operator.mu.Unlock()
	p.wantTool(token, "backlog_status", releaseArgs, true, "still live", "claim was not released")
	check(duet, "In progress", 9, 10, 11)
	p.operator.mu.Lock()
	p.operator.liveItem = 0
	p.operator.mu.Unlock()
	p.wantTool(token, "backlog_status", releaseArgs, false, "claim released")
	check("", "Ungroomed", 9, 10, 11, 12)
	foreign := "agent | worktree other-coord | branch agent/other-coord"
	store(foreign, "In progress")
	p.wantTool(token, "backlog_status", releaseArgs, true, "another owner")
	check(foreign, "In progress")
}

func TestDuetShowsRedactedCommentExcerptsAndReadsOneWholeCheckpoint(t *testing.T) {
	p, path := newDuetOpworkProof(t)
	token := p.login().AccessToken
	const credential = "ghp_made_up_fixture_1234567890"
	// The token starts before the preview boundary and ends after it.
	prefix := strings.Repeat("work ", 54)
	const tail = "checkpoint gives the next action"
	checkpoint := prefix + credential + "\n" + tail
	writeFile(t, path, string(mustJSON(t, duetProofBoard{
		Item:     map[string]any{"lockVersion": 4, "subject": "Fixture item"},
		Comments: []string{checkpoint, strings.Repeat("x", duetCommentBytes+1)},
	})))
	preview := p.wantTool(token, "backlog_show", map[string]any{"id": 41}, false,
		"work work", " [truncated]", "comment exceeds the size limit")
	if strings.Contains(preview, "ghp_") || strings.Contains(preview, tail) || strings.Contains(preview, "checkp") {
		t.Fatalf("preview exposed a cut credential or word: %q", preview)
	}
	full := p.wantTool(token, "backlog_show", map[string]any{"id": 41, "comment": 1}, false, "[1 ", "[redacted]", tail)
	if strings.Contains(full, "ghp_") || strings.Contains(full, "[truncated]") || strings.Contains(full, "Fixture item") {
		t.Fatalf("full comment was truncated, leaked a credential, or returned other content: %q", full)
	}
	p.wantTool(token, "backlog_show", map[string]any{"id": 41, "comment": 2}, true, "full comment exceeds the size limit")
	for _, n := range []int{998, 999} {
		got := p.wantTool(token, "backlog_show", map[string]any{"id": 41, "comment": n}, true, "No comment with that number belongs to this item")
		if strings.Contains(got, "foreign checkpoint") {
			t.Fatal("foreign comment text was disclosed")
		}
	}
	p.wantTool(token, "backlog_show", map[string]any{"id": 41, "comment": 1.5}, true, "positive whole comment number")
}
