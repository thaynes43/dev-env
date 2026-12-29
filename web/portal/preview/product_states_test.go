package main

import (
	stdhtml "html"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestProductStatePreviews(t *testing.T) {
	dir := t.TempDir()
	if err := writeProductStates(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sessions-allowance-seen-varies", "sessions-allowance-measured", "sessions-allowance-stale", "sessions-allowance-unknown", "usage-allowance", "usage-allowance-stale", "usage-allowance-unknown", "usage-allowance-not-connected", "usage", "usage-empty", "usage-timed-out", "sessions-not-connected", "sessions-credential-unavailable", "sessions-unreachable", "sessions-timed-out", "sessions-refused", "sessions-contract-refused", "sessions-clock-ahead", "sessions-cancelled", "sessions-read-not-started", "sessions-empty", "sessions-stale", "sessions-current", "tasks-empty", "tasks-unavailable", "tasks-unknown", "tasks-not-connected"} {
		body, err := os.ReadFile(filepath.Join(dir, name+".html"))
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		if name == "sessions-timed-out" {
			const models = `<select id="launch-model" name="model" required><option value="claude-opus-5-5">claude-opus-5-5</option><option value="claude-sonnet-5-5">claude-sonnet-5-5</option><option value="claude-opus-5-6">claude-opus-5-6</option><option value="claude-sonnet-5-6">claude-sonnet-5-6</option></select>`
			if !strings.Contains(text, models) {
				t.Error("timed-out preview does not render all models in default-first order")
			}
		}
		if !strings.Contains(text, "Fixture preview") || strings.Contains(text, "<script") {
			t.Errorf("%s lacks fixture label or contains script", name)
		}
		footer := regexp.MustCompile(`<footer class="statusbar">(.*?)</footer>`).FindString(text)
		success := strings.Contains(name, "allowance") || name == "usage" || name == "usage-empty" || name == "sessions-empty" || name == "sessions-stale" || name == "sessions-current" || name == "tasks-empty"
		const updated = `Updated <time datetime="2026-10-29T13:59:00Z">29 Oct 2026, 13:59 UTC</time>`
		if success {
			if !strings.Contains(footer, updated) {
				t.Errorf("%s lacks synthetic successful read completion: %s", name, footer)
			}
			if (strings.HasPrefix(name, "sessions-") || strings.HasPrefix(name, "tasks-")) && !strings.Contains(text, `<p class="list-foot">`+updated+`</p>`) {
				t.Errorf("%s list foot differs from successful read completion", name)
			}
		} else if strings.Contains(footer, "Updated") || strings.Contains(text, `<p class="list-foot">`) {
			t.Errorf("%s failure preview claims successful read freshness", name)
		}
		if strings.HasPrefix(name, "usage") && (strings.Contains(text, `class="rail"`) || strings.Contains(text, `class="list"`) || strings.Count(text, `?view=usage" aria-current="page"`) != 2) {
			t.Errorf("%s has the session browser or wrong current nav", name)
		}
		if strings.HasPrefix(name, "usage") && (strings.Count(text, "<h1") != 1 || !strings.Contains(text, `<h1 id="usage-title">Usage</h1>`)) {
			t.Errorf("%s lacks its single Usage h1", name)
		}
		if strings.Contains(text, ">Retry</a>") && strings.Count(text, ">Retry</a>") != 1 {
			t.Errorf("%s repeats its failure recovery block", name)
		}
		if name == "sessions-timed-out" && !strings.Contains(text, `<form class="launch"`) {
			t.Error("timeout preview lost the independent New agent form")
		}
		if name == "usage" {
			if !strings.Contains(text, `?session=uid-synthetic-agent">synthetic-agent</a>`) {
				t.Error("Usage preview does not select its session by UID")
			}
			chart, fold := strings.Index(text, `class="usage-chart"`), strings.Index(text, `<details class="usage-fold"`)
			if chart < 0 || fold < 0 || chart > fold {
				t.Error("usage preview charts are not ahead of the tables")
			}
			for _, want := range []string{"synthetic-agent: 1000 tokens", "synthetic-agent: 0 tokens", "synthetic-agent: 0.75 USD", "Input follows each provider's own convention"} {
				if !strings.Contains(text, stdhtml.EscapeString(want)) {
					t.Errorf("usage preview lacks %s", want)
				}
			}
			if strings.Contains(text, "synthetic-agent: 1250 tokens") {
				t.Error("usage preview added cache reads to input")
			}
		}
		if name == "usage-empty" && (strings.Count(text, "No sessions in this read.") != 1 || strings.Count(text, "<dd>0</dd>") != 2 || strings.Contains(text, "<table>")) {
			t.Error("empty Usage preview lost zeros or has empty tables")
		}
		if strings.Contains(name, "timed-out") && (!strings.Contains(text, "timed out") || !strings.Contains(text, ">Retry</a>")) {
			t.Errorf("%s lacks timeout recovery", name)
		}
		if strings.Contains(name, "contract-refused") && !strings.Contains(text, "Page 2, row index 1") {
			t.Error("contract preview lost refusal position")
		}
	}
}

func TestAttentionStatePreviews(t *testing.T) {
	dir := t.TempDir()
	if err := writeProductStates(dir); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, reason, action string }{
		{"waiting-linked", "Waiting for your input", "Answer in Claude"},
		{"waiting-no-link", "Waiting for your input", "Remote Control link not reported"},
		{"waiting-not-reported", "Waiting for your input", "Remote Control state was not reported: answer from the session&#39;s terminal on the workbench."},
		{"waiting-state-not-reported", "Waiting for your input", "Remote Control state was not reported: answer from the session&#39;s terminal on the workbench."},
		{"waiting-unknown-state", "Waiting for your input", "Remote Control state future-state: answer from the session&#39;s terminal on the workbench."},
		{"waiting-login-required", "Waiting for your input", "Remote Control needs a login: answer from the session&#39;s terminal on the workbench."},
		{"waiting-unpaired", "Waiting for your input", "Remote Control is not paired: answer from the session&#39;s terminal on the workbench."},
		{"waiting-offline", "Waiting for your input", "Remote Control is offline: answer from the session&#39;s terminal on the workbench."},
		{"waiting-pairing", "Waiting for your input", "A pairing code was issued but pairing is not confirmed: answer from the session&#39;s terminal on the workbench."},
		{"waiting-errored", "Waiting for your input", "Remote Control reported an error: answer from the session&#39;s terminal on the workbench."},
		{"waiting-starting", "Waiting for your input", "Remote Control is starting: answer from the session&#39;s terminal on the workbench."},
		{"waiting-local", "Waiting for your input", "Answer in the session&#39;s terminal on the workbench."},
		{"task-failed", "Task failed", "its log is kept on the shared volume at logs/synthetic-attention.log"},
		{"task-timed-out", "Task timed out", "its log is kept on the shared volume at logs/synthetic-attention.log"},
		{"pod-failed", "Session pod failed", "agent-run show synthetic-attention"},
		{"agent-failed", "Agent stopped unexpectedly", "agent-run show synthetic-attention"},
		{"agent-interrupted", "Agent stopped unexpectedly", "agent-run show synthetic-attention"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := os.ReadFile(filepath.Join(dir, "attention-"+tc.name+".html"))
			if err != nil {
				t.Fatal(err)
			}
			s := string(body)
			for _, want := range []string{"Fixture preview", `class="attention-panel"`, tc.reason, tc.action, "The portal cannot show this session&#39;s conversation."} {
				if !strings.Contains(s, want) {
					t.Errorf("missing %s", want)
				}
			}
			if strings.Count(s, "<h1") != 1 || strings.Contains(s, "<script") || strings.Contains(s, "<form") {
				t.Fatal("unsafe preview or duplicate heading")
			}
			if strings.HasPrefix(tc.name, "waiting") && !strings.Contains(s, "Waiting for you") {
				t.Fatal("waiting subtitle missing")
			}
			if tc.name == "waiting-linked" && (strings.Count(s, `href="https://claude.ai/code/session_fixture-247"`) != 1 || strings.Contains(s, ">Open in Claude<svg")) {
				t.Fatal("Answer link is missing or the header duplicates it")
			}
			lastReported := tc.name == "pod-failed" || tc.name == "agent-failed" || tc.name == "agent-interrupted"
			if strings.Contains(s, "Last reported 1h ago · 29 Oct 2026, 13:00 UTC") != lastReported {
				t.Fatal("failure observation lacks its Last reported label, or task end was relabeled")
			}
			savedLog := tc.name == "task-failed" || tc.name == "task-timed-out" || tc.name == "pod-failed"
			if savedLog && strings.Contains(s, "agent-run log synthetic-attention") {
				t.Fatal("non-running session offers a live log")
			}
			if !strings.HasPrefix(tc.name, "waiting") && !strings.Contains(s, "1h ago · 29 Oct 2026, 13:00 UTC") {
				t.Fatal("failure time missing")
			}
		})
	}
}

// The outcome previews go through the live decoder and page builder. A
// recorded outcome links only its allowlisted pull requests; a missing one is
// Unknown; hostile text stays text.
func TestTaskOutcomeStatePreviews(t *testing.T) {
	dir := t.TempDir()
	if err := writeProductStates(dir); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		t.Helper()
		body, err := os.ReadFile(filepath.Join(dir, "outcome-"+name+".html"))
		if err != nil {
			t.Fatal(err)
		}
		s := string(body)
		if !strings.Contains(s, "Fixture preview") || strings.Count(s, "<h1") != 1 || strings.Contains(s, "<script") || strings.Contains(s, "<form") || strings.Contains(s, "<img") {
			t.Fatalf("%s: unsafe preview or duplicate heading", name)
		}
		return s
	}
	recorded := read("recorded")
	for _, want := range []string{"<h3>Task outcome</h3>", "Recorded</span><span>Written by the task when it exited.", "Opened PR 101 and PR 202; both wait for lead review.",
		`href="https://github.com/thaynes43/fixture-repo/pull/101" target="_blank" rel="noopener noreferrer">thaynes43/fixture-repo#101`,
		`href="https://github.com/thaynes43/fixture-ops/pull/202" target="_blank" rel="noopener noreferrer">thaynes43/fixture-ops#202`,
		`<dd class="mono">0f1e2d3</dd>`, `<dd class="mono">uid-synthetic-outcome</dd>`, `<dd class="mono">5e6f7a8b…</dd>`,
		"<dt>Process exit</dt><dd>Exited 0</dd>", "<dt>Phase</dt><dd>Suspended</dd>"} {
		if !strings.Contains(recorded, want) {
			t.Errorf("recorded: missing %s", want)
		}
	}
	none := read("none")
	if !strings.Contains(none, "Unknown</span><span>No outcome recorded.") || !strings.Contains(none, "<dt>Process exit</dt><dd>Exited 0</dd>") || strings.Contains(none, "Succeeded") || strings.Contains(none, `class="kv-link"`) {
		t.Error("none: a clean exit without an outcome is not Unknown")
	}
	hostile := read("hostile")
	if !strings.Contains(hostile, "&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt; &amp; &lt;img src=x onerror=alert(1)&gt; stays text") || !strings.Contains(hostile, "<dt>Phase</dt><dd>Archived</dd>") {
		t.Error("hostile: summary not escaped or phase lost")
	}
	links := read("hostile-links")
	if strings.Count(links, `class="kv-link"`) != 1 || strings.Contains(links, `href="javascript`) || strings.Contains(links, `href="https://github.com.example`) || strings.Contains(links, `href="https://github.com/someone-else`) ||
		!strings.Contains(links, "javascript:alert(1)") {
		t.Error("hostile-links: a refused link rendered, or its text was lost")
	}
	list := read("list")
	for _, want := range []string{"synthetic-outcome", "synthetic-no-outcome", "synthetic-running", `class="badge tone-muted">Exited 0`} {
		if !strings.Contains(list, want) {
			t.Errorf("list: missing %s", want)
		}
	}
}

func TestTaskFailureStatePreviews(t *testing.T) {
	dir := t.TempDir()
	if err := writeProductStates(dir); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, reason string }{
		{"not-connected", "The Tasks source is not connected."},
		{"credential-unavailable", "The Tasks credential is unavailable."},
		{"unreachable", "The Tasks source could not be reached."},
		{"timed-out", "The Tasks read timed out."},
		{"refused", "The Tasks source refused the read (HTTP 403)."},
		{"non-200", "The Tasks source refused the read (HTTP 503)."},
		{"media-or-size", "The returned task data could not be read."},
		{"contract-refused", "Page 2, row index 1"},
		{"clock-ahead", "A Tasks timestamp is more than 2 seconds ahead"},
		{"cancelled", "The Tasks read was cancelled."},
		{"unavailable", "reason is Unknown"},
	} {
		for _, attention := range []bool{false, true} {
			name, href := "tasks-"+tc.name, "/portal/projects/dev-env/environments/internal/tasks"
			if attention {
				name += "-attention"
				href += "?show=attention"
			}
			body, err := os.ReadFile(filepath.Join(dir, name+".html"))
			if err != nil {
				t.Fatal(err)
			}
			s := string(body)
			for _, want := range []string{"Fixture preview", tc.reason, "Observed:", `datetime="2026-10-29T14:00:00Z"`, "Last successful read in this process:", `href="` + href + `">Retry</a>`} {
				if !strings.Contains(s, want) {
					t.Errorf("%s lacks %s", name, want)
				}
			}
			if strings.Count(s, `class="read-failure"`) != 1 || strings.Count(s, ">Retry</a>") != 1 || strings.Contains(s, "Updated <time") || strings.Contains(s, "SECRET-") || strings.Contains(s, "<form") {
				t.Errorf("%s has unsafe failure markup", name)
			}
			if tc.name == "not-connected" || tc.name == "unavailable" {
				if !strings.Contains(s, "Last successful read in this process: Unknown") {
					t.Errorf("%s lacks Unknown last success", name)
				}
			} else if !strings.Contains(s, `datetime="2026-10-29T13:59:00Z"`) {
				t.Errorf("%s lacks last success", name)
			}
		}
	}
}

func TestReadingAgePreviewsSayTheFourStates(t *testing.T) {
	dir := t.TempDir()
	if err := writeProductStates(dir); err != nil {
		t.Fatal(err)
	}
	checks := map[string][]string{
		"usage-reading-fresh.html": {"34% of the week used", "resets Thursday 12 Nov 12:00 UTC", "reported 12 minutes ago", "Reported by a running session; not checked with the provider.", "allowance-last-fresh", "<strong>34% used</strong>", "Reported reset:"},
		"usage-reading-stale.html": {"34% of the week used", "session-stale", "reported 3 hours ago", "Reported by a running session; not checked with the provider."},
		"usage-reading-reset.html": {"allowance-last-over", "This window is over: the reported reset has passed, so its percent is not shown.", "Last reading was 10 Nov 10:00 UTC.", "Reported by a running session; not checked with the provider."},
		"usage-reading-none.html":  {"Nothing has reported yet. A reading appears when a new Codex task, or a remote Claude session, runs on a current image and the operator is collecting those readings.", ">No reading<", "Cursor&#39;s plan allowance can only be seen on Cursor&#39;s own page.", `href="https://cursor.com/dashboard"`, `target="_blank"`},
	}
	for name, wants := range checks {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %q", name, want)
			}
		}
		if name == "usage-reading-reset.html" && strings.Contains(text, "34% used") {
			t.Errorf("%s still shows the percent", name)
		}
	}
	none, err := os.ReadFile(filepath.Join(dir, "usage-reading-none.html"))
	if err != nil {
		t.Fatal(err)
	}
	claude := glanceTileText(string(none), "Claude")
	if strings.Contains(claude, ">Unknown<") || !strings.Contains(claude, ">No reading<") {
		t.Errorf("Claude no-reading tile:\n%s", claude)
	}
}

func glanceTileText(section, provider string) string {
	for _, tile := range strings.Split(section, `<li class="glance-tile">`)[1:] {
		if strings.Contains(tile, `<h3 class="glance-name">`+provider+`</h3>`) {
			return tile
		}
	}
	return ""
}

func TestAllowancePreviewsUseMappedStates(t *testing.T) {
	dir := t.TempDir()
	if err := writeProductStates(dir); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                                        string
		percent, stale, unknown, disconnected, last bool
	}{
		{"sessions-allowance-measured", true, false, false, false, false},
		{"sessions-allowance-stale", true, true, false, false, false},
		{"sessions-allowance-unknown", false, false, true, false, false},
		{"usage-allowance", true, false, false, false, false},
		{"usage-allowance-stale", true, true, false, false, false},
		{"usage-allowance-unknown", false, false, true, false, false},
		{"usage-allowance-last-reported", false, false, false, false, true},
		{"sessions-allowance-last-reported", false, false, false, false, true},
		{"usage-allowance-not-connected", false, false, false, true, false},
		{"usage", false, false, false, true, false},
		{"usage-empty", false, false, false, true, false},
	} {
		body, err := os.ReadFile(filepath.Join(dir, tc.name+".html"))
		if err != nil {
			t.Fatal(err)
		}
		text := string(body)
		pattern := `(?s)<div class="allowance-strip">.*?</ul>(?:</details>)?</div>`
		if strings.HasPrefix(tc.name, "usage") {
			pattern = `(?s)<section class="allowance".*?Plan limits.*?</section>`
		}
		block := regexp.MustCompile(pattern).FindString(text)
		if block == "" {
			t.Fatalf("%s: no allowance", tc.name)
		}
		// A last-reported value is kept apart from the current state. It
		// appears only for Unknown, never draws a meter and names its account.
		last := regexp.MustCompile(`(?s)<div class="allowance-last">.*?</ul></div>`)
		lastBlocks := last.FindAllString(block, -1)
		// The compact Sessions strip shows only the state; Usage shows the
		// lines. A mismatched binding (the unknown fixture) shows none.
		if (len(lastBlocks) > 0) != (tc.last && strings.HasPrefix(tc.name, "usage")) {
			t.Errorf("%s: last-reported blocks %d", tc.name, len(lastBlocks))
		}
		for _, l := range lastBlocks {
			if !strings.Contains(l, "Last reported, not current") || !strings.Contains(l, "Account verified") || !strings.Contains(l, "Not current: the provider did not report when it measured this.") || strings.Contains(l, "meter") || strings.Contains(l, "Resets in") {
				t.Errorf("%s: last-reported block %s", tc.name, l)
			}
		}
		block = last.ReplaceAllString(block, "")
		if (strings.Contains(block, "62% left") || strings.Contains(block, "62% remaining")) != tc.percent || strings.Contains(block, "Stale") != tc.stale || strings.Contains(block, "Account binding unverified") != tc.unknown || !strings.Contains(block, "Cursor") {
			t.Errorf("%s: wrong states %s", tc.name, block)
		}
		// The fixture sends no Cursor source. Missing source stays Unknown.
		// It is not Not connected and it is not a percent quota.
		cursorAt := strings.Index(block, ">Cursor")
		if cursorAt < 0 {
			t.Fatalf("%s: cursor missing", tc.name)
		}
		cursor := block[cursorAt:]
		if strings.Contains(cursor, "%") || strings.Contains(cursor, "meter-fill") || strings.Contains(cursor, "62") || strings.Contains(cursor, "38") || !strings.Contains(cursor, "No percent allowance reported") {
			t.Errorf("%s: missing cursor source became a quota: %s", tc.name, cursor)
		}
		// The Grok row (OP192 S1) is Not connected in every preview state.
		wantNotConnected := 1
		if tc.disconnected && !strings.HasPrefix(tc.name, "usage") {
			wantNotConnected = 3
		}
		if tc.disconnected && strings.HasPrefix(tc.name, "usage") {
			if !strings.Contains(block, "Nothing has reported yet. A reading appears when a new Codex task, or a remote Claude session, runs on a current image and the operator is collecting those readings.") || strings.Count(block, ">No reading<") != 2 {
				t.Errorf("%s: Claude and Codex should say nothing has reported yet", tc.name)
			}
		}
		if strings.Count(block, "Not connected") != wantNotConnected {
			t.Errorf("%s: Not connected count %d, want %d: %s", tc.name, strings.Count(block, "Not connected"), wantNotConnected, block)
		}
		for _, ref := range []string{"anthropic-primary-window", "openai-primary-window", "anthropic-secondary-window", "openai-secondary-window"} {
			if strings.Contains(text, ref) {
				t.Errorf("%s displays opaque reference %q", tc.name, ref)
			}
		}
		if tc.percent && (!strings.Contains(block, "7 days") || !strings.Contains(block, "5 hours")) {
			t.Errorf("%s lacks duration labels", tc.name)
		}
		if tc.percent && strings.HasPrefix(tc.name, "sessions") && !strings.Contains(block, ">+1 more</a>") {
			t.Errorf("%s lacks window overflow", tc.name)
		}
		if tc.percent && strings.HasPrefix(tc.name, "usage") && strings.Count(block, `class="allowance-window"`) != 6 {
			t.Errorf("%s lacks full windows", tc.name)
		}
	}
}

func TestAllowancePreviewStatesAreUniformAndSeenVariesIsExplicit(t *testing.T) {
	dir := t.TempDir()
	if err := writeProductStates(dir); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"measured", "stale", "seen-varies"} {
		allowances, err := allowancePreview(state)
		if err != nil {
			t.Fatal(err)
		}
		for _, allowance := range allowances {
			if allowance.Provider == "Cursor" {
				if string(allowance.Value) != "Unknown" || len(allowance.Windows) != 0 {
					t.Errorf("%s cursor: %+v", state, allowance)
				}
				continue
			}
			if allowance.Provider == "Grok" {
				if string(allowance.Value) != "Not connected" || len(allowance.Windows) != 0 || len(allowance.LastReported) != 0 {
					t.Errorf("%s grok: %+v", state, allowance)
				}
				continue
			}
			want := "Measured"
			if state == "stale" {
				want = "Stale"
			}
			if string(allowance.Value) != want {
				t.Errorf("%s provider %s: %s, want %s", state, allowance.Provider, allowance.Value, want)
			}
		}
		body, err := os.ReadFile(filepath.Join(dir, "sessions-allowance-"+state+".html"))
		if err != nil {
			t.Fatal(err)
		}
		block := regexp.MustCompile(`(?s)<div class="allowance-strip">.*?</ul>(?:</details>)?</div>`).FindString(string(body))
		if block == "" {
			t.Fatalf("%s: missing strip", state)
		}
		wantVaries, wantStale := 0, 0
		if state == "seen-varies" {
			wantVaries = 2
		}
		if state == "stale" {
			wantStale = 2
		}
		if strings.Count(block, "Seen varies · see Usage") != wantVaries || strings.Count(block, `>Stale</span>`) != wantStale {
			t.Errorf("%s: wrong per-provider seen or stale states: %s", state, block)
		}
	}
}
