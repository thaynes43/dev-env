package frontdoor

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestAuthentikCIScopesTheProofAndRequiresSuccess(t *testing.T) {
	var ci struct {
		Jobs map[string]struct {
			If    string
			Needs any
			Steps []struct {
				ID   string
				Run  string
				With map[string]string
			}
		}
	}
	raw, err := os.ReadFile("../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &ci); err != nil {
		t.Fatal(err)
	}
	var filters map[string][]string
	for _, step := range ci.Jobs["changes"].Steps {
		if step.ID == "filter" {
			if err := yaml.Unmarshal([]byte(step.With["filters"]), &filters); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := []string{"internal/frontdoor/**", "cmd/dev-env-frontdoor/**"}
	if got := filters["frontdoor_authentik"]; !slices.Equal(got, want) {
		t.Errorf("Authentik file filter = %v, want %v", got, want)
	}
	if ci.Jobs["frontdoor-authentik"].If != "needs.changes.outputs.frontdoor_authentik == 'true'" {
		t.Error("Authentik proof does not follow its file filter")
	}
	aggregate := ci.Jobs["success"]
	needs, _ := aggregate.Needs.([]any)
	if !slices.Contains(needs, "frontdoor-authentik") || aggregate.If != "always()" || len(aggregate.Steps) != 1 {
		t.Fatal("CI - Success does not check the Authentik result")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Log("jq is unavailable to exercise the aggregate step locally")
		return
	}
	for _, tc := range []struct {
		result string
		code   int
	}{{"skipped", 0}, {"success", 0}, {"failure", 1}, {"cancelled", 1}} {
		cmd := exec.CommandContext(t.Context(), "bash", "-c", aggregate.Steps[0].Run)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), `NEEDS={"frontdoor-authentik":{"result":"` + tc.result + `"}}`}
		out, err := cmd.CombinedOutput()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code {
			t.Errorf("aggregate on Authentik %s: want exit %d, got %v (%s)", tc.result, tc.code, err, out)
		}
	}
}

func TestAuthentikBlueprintSwitchCommentMatchesProofPin(t *testing.T) {
	const dir = "testdata/authentik/"
	blueprint, err := os.ReadFile(dir + "100-dev-env-duet-oidc.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitN(string(blueprint), "\n", 21)
	if len(lines) < 21 || lines[19] != "# The off switch is dev-env-system/duet/switch/enabled.txt." {
		t.Error("blueprint line 20 does not name the installed off switch")
	}
	runner, err := os.ReadFile(dir + "run.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(runner), fmt.Sprintf("\nblueprint_sha=%x\n", sha256.Sum256(blueprint))) {
		t.Error("the Authentik proof runner pins a different blueprint")
	}
}
