package protocol

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

// This is an independent list of what the original switch accepted. It also
// checks every current table entry that the original switch would refuse.
func TestCodexModelAdmissionUnchanged(t *testing.T) {
	prior := map[string]bool{
		"gpt-6.2-sol": true, "gpt-6.2-astra": true,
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
		for _, effort := range []string{"", "low", "medium", "high", "xhigh", "max", "ultra", "minimal", "Medium"} {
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
	for _, id := range []string{"", " ", "gpt-6.3-astra", "astra", "gpt-6.1-sol ", "GPT-6.1-SOL"} {
		check(id)
	}
}

func checkCodexCatalogCoverage(catalog CodexCatalog) error {
	var missing []string
	for _, id := range catalog.Models {
		if _, ok := codexModels[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return fmt.Errorf("Codex agent catalog %s has unclassified model IDs: %s; add an explicit admission decision or a known, not adopted reason", catalog.Version, strings.Join(missing, ", "))
	}
	return nil
}

func TestPinnedCodexCatalogCoverage(t *testing.T) {
	agent := CodexAgentCatalog()
	checkCodexCatalogPin(t, agent, "../../../images/agent/Dockerfile")
	checkCodexCatalogPin(t, CodexLoginHelperCatalog(), "../../../images/codex-login/Dockerfile")
	if err := checkCodexCatalogCoverage(agent); err != nil {
		t.Fatal(err)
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
	if len(catalog.Commit) != 40 || len(catalog.SHA256) != 64 || len(catalog.Models) == 0 ||
		slices.Contains(catalog.Models, "") || !slices.IsSorted(catalog.Models) ||
		len(slices.Compact(slices.Clone(catalog.Models))) != len(catalog.Models) {
		t.Fatalf("Codex catalog %s needs provenance and a complete, sorted, unique slug list", catalog.Version)
	}
}

func TestStaleCodexCatalogNamesNewID(t *testing.T) {
	catalog := CodexCatalog{Version: "fixture", Models: []string{CodexCoordinatorModel, "gpt-test-unclassified"}}
	err := checkCodexCatalogCoverage(catalog)
	if err == nil || !strings.Contains(err.Error(), "unclassified model IDs: gpt-test-unclassified;") {
		t.Fatalf("stale catalog error = %v", err)
	}
	t.Log(err)
}

func TestRecordedAgentImageDigestsSeparateOldAndCurrentCatalogs(t *testing.T) {
	earlier, current := CodexLoginHelperCatalog(), CodexAgentCatalog()
	if len(earlier.AgentImageDigests) == 0 || len(current.AgentImageDigests) == 0 {
		t.Fatal("expected immutable image evidence for both recorded agent releases")
	}
	for _, catalog := range []CodexCatalog{earlier, current} {
		for _, digest := range catalog.AgentImageDigests {
			if got := CodexCatalogForAgentDigest(digest); got.Version != catalog.Version {
				t.Fatalf("image %s maps to %q, want %q", digest, got.Version, catalog.Version)
			}
		}
	}
	if old, current := slices.Contains(earlier.Models, "gpt-6.2-astra"), slices.Contains(current.Models, "gpt-6.2-astra"); old || !current {
		t.Fatalf("expected 6.2 Astra in the recorded current catalog only (old=%v, current=%v)", old, current)
	}
	if manifest := CodexCatalogForAgentDigest("sha256:" + strings.Repeat("0", 64)); manifest.Version != "" {
		t.Fatalf("unrecorded digest resolved to catalog %s", manifest.Version)
	}
}
