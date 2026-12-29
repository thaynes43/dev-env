package frontdoor

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/thaynes43/dev-env/internal/agentd/protocol"
	"github.com/thaynes43/dev-env/internal/agentrun"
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

func TestDuetBoardTextThroughMCP(t *testing.T) {
	p := newDuetProof(t)
	token := p.login().AccessToken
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

	type board struct {
		Item     map[string]any `json:"item"`
		Comments []string       `json:"comments"`
		Patches  int            `json:"patches"`
		Race     bool           `json:"race"`
	}
	store := func(state board) { writeFile(t, path, string(mustJSON(t, state))) }
	load := func() board {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var state board
		if err := json.Unmarshal(raw, &state); err != nil {
			t.Fatal(err)
		}
		return state
	}

	scope := strings.Repeat("Café scope mentions Meatball.\r\n", 90)
	acceptance := strings.Repeat("A full acceptance sentence.\n", 70)
	constraints := strings.Repeat("A full constraint sentence.\n", 75)
	rawField := func(text string) map[string]string { return map[string]string{"raw": text} }
	state := board{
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
	groom(lock+2, fields, true, "another owner")
	delete(state.Item, "customField2")

	startArgs := map[string]any{"item": 41, "repo": "fixture", "model": "claude-opus-5-6", "hours": 2, "workers": 1}
	for _, field := range []struct{ key, name, content string }{
		{"description", "scope", scope},
		{"customField4", "acceptance", acceptance},
		{"customField5", "constraints", constraints},
	} {
		state.Item[field.key] = rawField(strings.Repeat("界", opworkOutputCap/3))
		store(state)
		p.wantTool(token, "backlog_show", id, true, field.name, "would be cut by the output cap")
		state.Item[field.key] = rawField(strings.Repeat("界", protocol.MaxPromptBytes/3+1))
		store(state)
		p.wantTool(token, "coordinator_start", startArgs, true, field.name, "does not fit in the coordinator prompt")
		state.Item[field.key] = rawField(field.content)
	}
	state.Item["customField5"] = rawField(strings.Repeat("<", protocol.MaxPromptBytes/6))
	store(state)
	p.wantTool(token, "coordinator_start", startArgs, true, "constraints does not fit in the coordinator prompt")
	if got := load(); got.Patches != 2 || got.Item["customField2"] != nil {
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
