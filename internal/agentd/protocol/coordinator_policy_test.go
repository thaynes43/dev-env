package protocol

import (
	"fmt"
	"maps"
	"slices"
	"testing"
)

func TestCoordinatorModelsInPinnedAgentCatalog(t *testing.T) {
	catalog := CodexAgentCatalog()
	models := slices.Sorted(maps.Keys(coordinatorAllowedEfforts))
	if want := []string{"gpt-6.1-sol", "gpt-6.3-astra"}; !slices.Equal(models, want) {
		t.Fatalf("coordinator models = %v, want %v", models, want)
	}
	for _, model := range models {
		if !slices.Contains(catalog.Models, model) {
			t.Errorf("coordinator model %q is missing from the pinned Codex %s catalog", model, catalog.Version)
		}
	}
}

func TestCoordinatorModelEffort(t *testing.T) {
	for _, tc := range []struct {
		model, effort string
		allowed       bool
	}{
		{"gpt-6.1-sol", "medium", true},
		{"gpt-6.3-astra", "high", true},
		{"gpt-6.1-sol", "", false},
		{"gpt-6.1-sol", "low", false},
		{"gpt-6.1-sol", "high", false},
		{"gpt-6.1-sol", "xhigh", false},
		{"gpt-6.1-sol", "max", false},
		{"gpt-6.1-sol", "ultra", false},
		{"gpt-6.1-sol", "persistent", false},
		{"gpt-6.1-sol", "MEDIUM", false},
		{"gpt-6.1-sol", " medium", false},
		{"gpt-6.1-sol", "unknown", false},
		{"gpt-6.3-astra", "", false},
		{"gpt-6.3-astra", "low", true},
		{"gpt-6.3-astra", "medium", true},
		{"gpt-6.3-astra", "xhigh", true},
		{"gpt-6.3-astra", "max", true},
		{"gpt-6.3-astra", "ultra", false},
		{"gpt-6.3-astra", "persistent", false},
		{"gpt-6.3-astra", "unknown", false},
		{"gpt-6.3-astra", "HIGH", false},
		{"gpt-6.3-astra", " high", false},
		{"gpt-6.3-astra", "high ", false},
		{"gpt-6.3-astra", "high\n", false},
		{"gpt-6.3-astra", "\t ", false},
		{"gpt-6.3-astra", "high\u00a0", false},
		{" gpt-6.3-astra", "high", false},
		{"gpt-6.3-astra ", "high", false},
		{"gpt-6.3-Astra", "high", false},
		{"gpt-6.3-\u0430stra", "high", false},
		{"gpt-6.1-sol\t", "medium", false},
		{"GPT-6.1-SOL", "medium", false},
		{"gpt-6.2-sol", "medium", false},
		{"gpt-6-astra", "high", false},
		{"astra", "high", false},
		{"", "high", false},
		{" \t", "medium", false},
	} {
		t.Run(fmt.Sprintf("%q with %q", tc.model, tc.effort), func(t *testing.T) {
			err := CoordinatorModelEffort(tc.model, tc.effort)
			if (err == nil) != tc.allowed {
				t.Fatalf("CoordinatorModelEffort(%q, %q) = %v, want allowed=%v", tc.model, tc.effort, err, tc.allowed)
			}
		})
	}
}

func TestCoordinatorModelEffortWithNoAllowedEfforts(t *testing.T) {
	const model = "gpt-6.3-astra"
	for _, tc := range []struct {
		name, requested string
		offered         []string
	}{
		{name: "empty list", requested: "high", offered: []string{}},
		{name: "empty effort", requested: "", offered: []string{""}},
		{name: "invalid catalog effort", requested: "unknown", offered: []string{"unknown"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowedEfforts := map[string][]string{model: tc.offered}
			want := fmt.Sprintf(`The coordinator request for model "gpt-6.3-astra" with effort %q cannot launch because this model has no allowed efforts.`, tc.requested)
			if err := coordinatorModelEffort(model, tc.requested, allowedEfforts); err == nil || err.Error() != want {
				t.Fatalf("coordinatorModelEffort(%q, %q) = %v, want %q", model, tc.requested, err, want)
			}
		})
	}
}

func TestCoordinatorModelEffortRefusal(t *testing.T) {
	for _, tc := range []struct{ model, effort, want string }{
		{"gpt-6.1-sol", "", `The coordinator request for model "gpt-6.1-sol" with effort "" requires an explicit allowed effort (medium).`},
		{"gpt-6.3-astra", "ultra\n", `The coordinator request for model "gpt-6.3-astra" with effort "ultra\n" requires an explicit allowed effort (low, medium, high, xhigh, max).`},
		{"unknown", "high", `The coordinator request for model "unknown" with effort "high" requires an allowed model (gpt-6.1-sol, gpt-6.3-astra).`},
	} {
		if err := CoordinatorModelEffort(tc.model, tc.effort); err == nil || err.Error() != tc.want {
			t.Errorf("CoordinatorModelEffort(%q, %q) = %v, want %q", tc.model, tc.effort, err, tc.want)
		}
	}
}
