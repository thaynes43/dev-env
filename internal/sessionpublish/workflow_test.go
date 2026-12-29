package sessionpublish

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

type testWorkflow struct {
	Jobs map[string]struct {
		If    string `json:"if"`
		Steps []struct {
			ID, If, Run string
			Env         map[string]string
		}
	}
}

func readWorkflow(t *testing.T, name string) testWorkflow {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name+".yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow testWorkflow
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatal(err)
	}
	return workflow
}

func TestClaudeWorkflowsKeepDuetBeforeSecretAccess(t *testing.T) {
	review := readWorkflow(t, "claude-code-review").Jobs["claude-advisory-review"]
	condition := "!startsWith(github.event.pull_request.head.ref, 'duet/')"
	if !strings.Contains(review.If, condition) {
		t.Fatal("automatic Claude review must skip Duet branches")
	}
	handler := readWorkflow(t, "claude").Jobs["claude-assistant"]
	for _, event := range []string{"pull_request_review_comment", "pull_request_review"} {
		marker := "(github.event_name == '" + event + "' &&"
		_, clause, found := strings.Cut(handler.If, marker)
		if clause, _, _ = strings.Cut(clause, "(github.event_name =="); !found || !strings.Contains(clause, condition) {
			t.Fatalf("%s must skip Duet branches", event)
		}
	}
	if len(handler.Steps) < 2 || handler.Steps[0].ID != "publish-fence" ||
		!strings.Contains(handler.Steps[0].Env["PR_COMMENT"], "github.event.issue.pull_request != null") ||
		handler.Steps[0].Env["GH_TOKEN"] != "${{ github.token }}" ||
		handler.Steps[1].If != "steps.publish-fence.outputs.allowed == 'true'" {
		t.Fatal("issue-comment branch lookup must run before the Claude login gate")
	}
	for _, step := range handler.Steps[2:] {
		if step.If != "steps.gate.outputs.present == 'true'" {
			t.Fatal("Claude steps must require the login gate")
		}
	}

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gh := filepath.Join(dir, "gh")
	fake := `#!/bin/sh
[ "$PR_COMMENT" = true ] || exit 7
[ "$#" -eq 6 ] && [ "$1 $2 $3 $4 $5" = "api --method GET repos/example/project/pulls/12 --jq" ] || exit 8
[ "$GH_TOKEN" = made-up-workflow-token ] || exit 9
[ "$FAKE_HEAD" != lookup-error ] || exit 1
printf '%s\n' "$FAKE_HEAD"
`
	if err := os.WriteFile(gh, []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, isPR, ref, number string
		allowed, fails          bool
	}{
		{"issue comment", "false", "lookup-error", "11", true, false},
		{"ordinary PR comment", "true", "agent/fixture", "12", true, false},
		{"Duet PR comment", "true", "duet/fixture", "12", false, false},
		{"folded Duet PR comment", "true", "DUET/fixture", "12", false, false},
		{"missing head", "true", "", "12", false, true},
		{"lookup failure", "true", "lookup-error", "12", false, true},
		{"missing issue number", "true", "duet/fixture", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := filepath.Join(t.TempDir(), "github-output")
			cmd := exec.CommandContext(t.Context(), bash, "-e", "-o", "pipefail", "-c", handler.Steps[0].Run)
			cmd.Env = []string{
				"PATH=" + dir, "GITHUB_OUTPUT=" + out, "GITHUB_REPOSITORY=example/project",
				"GH_TOKEN=made-up-workflow-token", "FAKE_HEAD=" + tc.ref, "PR_COMMENT=" + tc.isPR, "PR_NUMBER=" + tc.number,
			}
			if err := cmd.Run(); (err != nil) != tc.fails {
				t.Fatalf("publish fence exited with %v, failure wanted %v", err, tc.fails)
			}
			got, _ := os.ReadFile(out)
			if (string(got) == "allowed=true\n") != tc.allowed {
				t.Fatalf("Claude gate allowed = %q, want %v", got, tc.allowed)
			}
		})
	}
}
