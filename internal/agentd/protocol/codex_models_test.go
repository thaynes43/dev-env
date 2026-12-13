package protocol

import (
	"encoding/hex"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/version"
)

// This is an independent list of what main's switch accepted after PR 1298.
// It also checks every current table entry that the switch would refuse.
func TestCodexModelAdmissionUnchanged(t *testing.T) {
	prior := map[string]bool{
		"gpt-6.3-astra": true, "gpt-6.2-sol": true, "gpt-6.2-astra": true,
		"gpt-6-astra": true, "gpt-6.1-sol": true, "gpt-6.1-terra": true,
		"gpt-6-sol": true, "gpt-6-luna": false, "gpt-5.6-sol": true,
		"gpt-5.6-terra": true, "gpt-5.6-luna": false, "gpt-5.5": false,
	}
	check := func(id string) {
		t.Helper()
		ultra, permitted := prior[id]
		if got := ValidateCodexModel(id) == nil; got != permitted {
			t.Errorf("model %q permitted = %v, want %v", id, got, permitted)
		}
		for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max", "ultra", "minimal", "Medium", "ultracode", "none", "persistent"} {
			supported := effort == "" || effort == "low" || effort == "medium" || effort == "high" ||
				effort == "xhigh" || effort == "max" && id != "gpt-5.5" || effort == "ultra" && ultra
			if got := ValidateCodexEffort(id, effort) == nil; got != (permitted && supported) {
				t.Errorf("model %q effort %q permitted = %v, want %v", id, effort, got, permitted && supported)
			}
		}
	}
	for id := range prior {
		check(id)
	}
	for id := range codexModels {
		check(id)
	}
	for _, id := range []string{"", " ", "gpt-6.3", "gpt-6.3-astra-latest", "astra", "gpt-6.1-sol ", "GPT-6.1-SOL"} {
		check(id)
	}
}

func checkCodexCatalogCoverage(catalog CodexCatalog) error {
	pin, err := version.ParseSemantic(catalog.Version)
	if err != nil {
		return err
	}
	var unclassified []string
	for _, id := range catalog.Models {
		if _, ok := codexModels[id]; !ok {
			unclassified = append(unclassified, id)
		}
	}
	if len(unclassified) > 0 {
		slices.Sort(unclassified)
		return fmt.Errorf("unclassified model IDs: %s; add an explicit admission decision or a known, not adopted reason", strings.Join(unclassified, ", "))
	}
	var missing []string
	for id, model := range codexModels {
		if model.notAdopted != "" || model.qualifiedSince == "" {
			continue
		}
		since, err := version.ParseSemantic(model.qualifiedSince)
		if err != nil {
			return fmt.Errorf("invalid qualification pin for %s: %w", id, err)
		}
		if pin.AtLeast(since) && !slices.Contains(catalog.Models, id) {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("missing qualified model IDs: %s; refresh the complete snapshot or review the recorded qualification", strings.Join(missing, ", "))
	}
	return nil
}

func TestPinnedCodexCatalogCoverage(t *testing.T) {
	agent := CodexAgentCatalog()
	checkCodexCatalogPin(t, agent, "../../../images/agent/Dockerfile")
	checkCodexCatalogPin(t, CodexLoginHelperCatalog(), "../../../images/codex-login/Dockerfile")
	files, err := codexCatalogs.ReadDir("codex-catalogs")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		name := file.Name()
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		t.Run(name, func(t *testing.T) {
			catalog := readCodexCatalog(name)
			checkCodexCatalogSnapshot(t, catalog)
			if version, ok := strings.CutPrefix(strings.TrimSuffix(name, ".json"), "agent-"); ok && version != catalog.Version {
				t.Fatalf("snapshot filename records pin %s, snapshot contains %s", version, catalog.Version)
			}
			if name == "login-helper.json" && len(catalog.AgentImageDigests) != 0 {
				t.Fatal("the login helper snapshot must not record agent image digests")
			}
			if err := checkCodexCatalogCoverage(catalog); err != nil {
				t.Fatalf("Codex catalog %s: %v", catalog.Version, err)
			}
		})
	}
}

func checkCodexCatalogPin(t *testing.T, catalog CodexCatalog, dockerfile string) {
	t.Helper()
	data, err := os.ReadFile(dockerfile)
	if err != nil {
		t.Fatal(err)
	}
	var pins []string
	for line := range strings.Lines(string(data)) {
		if pin, ok := strings.CutPrefix(strings.TrimSpace(line), "ARG CODEX_VERSION="); ok {
			pins = append(pins, pin)
		}
	}
	if len(pins) != 1 || pins[0] == "" || pins[0] != catalog.Version {
		t.Fatalf("%s Codex pin %q is missing a matching catalog snapshot (snapshot %q); refresh it as described in docs/cli-model-upgrades.md", dockerfile, pins, catalog.Version)
	}
}

func checkCodexCatalogSnapshot(t *testing.T, catalog CodexCatalog) {
	t.Helper()
	_, commitErr := hex.DecodeString(catalog.Commit)
	_, hashErr := hex.DecodeString(catalog.SHA256)
	if len(catalog.Commit) != 40 || commitErr != nil || len(catalog.SHA256) != 64 || hashErr != nil {
		t.Fatalf("Codex catalog %s needs a 40-digit hex commit and 64-digit hex SHA-256", catalog.Version)
	}
	if len(catalog.Models) == 0 || slices.Contains(catalog.Models, "") || !slices.IsSorted(catalog.Models) ||
		len(slices.Compact(slices.Clone(catalog.Models))) != len(catalog.Models) {
		t.Fatalf("Codex catalog %s needs a complete, sorted, unique slug list", catalog.Version)
	}
}

func TestStaleCodexCatalogNamesNewID(t *testing.T) {
	catalog := CodexCatalog{Version: "0.169.1", Models: []string{"gpt-6.1-sol", "gpt-test-unclassified"}}
	err := checkCodexCatalogCoverage(catalog)
	if err == nil || !strings.Contains(err.Error(), "unclassified model IDs: gpt-test-unclassified;") {
		t.Fatalf("stale catalog error = %v", err)
	}
	t.Log(err)
}

func TestCodexCatalogCoverageNamesMissingQualifiedID(t *testing.T) {
	const model = "gpt-6.1-sol"
	for _, catalog := range []CodexCatalog{CodexAgentCatalog(), CodexLoginHelperCatalog(), readCodexCatalog("agent-0.160.1.json"), readCodexCatalog("agent-0.169.1.json")} {
		catalog.Models = slices.DeleteFunc(catalog.Models, func(id string) bool { return id == model })
		err := checkCodexCatalogCoverage(catalog)
		if err == nil || !strings.Contains(err.Error(), "missing qualified model IDs: "+model+";") {
			t.Errorf("catalog %s missing-model error = %v", catalog.Version, err)
		}
	}
}

func TestRecordedAgentImageDigestsResolveCatalogs(t *testing.T) {
	for _, tc := range []struct {
		digest, version string
		hasAstra62      bool
		hasAstra63      bool
	}{
		{"sha256:0ce285b51dcb0b40168ef3be40476db28080c0a1d36db3decb0fffdc40ec0ffb", "0.160.1", false, false},
		{"sha256:7fe98556e21bc8b65fda6d72732d3dd05ea34085fded1dbe1202bf26c70402f7", "0.169.1", true, false},
		{"sha256:a9b9597701263d185f300cab931057a54acf8043be89a2d3307a802e134bf87f", "0.177.3", true, true},
	} {
		catalog := CodexCatalogForAgentDigest(tc.digest)
		if catalog.Version != tc.version || slices.Contains(catalog.Models, "gpt-6.2-astra") != tc.hasAstra62 ||
			slices.Contains(catalog.Models, "gpt-6.3-astra") != tc.hasAstra63 {
			t.Fatalf("unexpected catalog for recorded agent image %s: %+v", tc.digest, catalog)
		}
	}
	if manifest := CodexCatalogForAgentDigest("sha256:" + strings.Repeat("0", 64)); manifest.Version != "" {
		t.Fatalf("unrecorded digest resolved to catalog %s", manifest.Version)
	}
}
