package protocol

import "testing"

func TestCoordinatorModelEffort(t *testing.T) {
	for _, tc := range []struct {
		name          string
		model, effort string
		allowed       bool
	}{
		{"sol medium", "gpt-6.1-sol", "medium", true},
		{"astra low", "gpt-6.3-astra", "low", true},
		{"astra medium", "gpt-6.3-astra", "medium", true},
		{"astra high", "gpt-6.3-astra", "high", true},
		{"astra xhigh", "gpt-6.3-astra", "xhigh", true},
		{"astra max", "gpt-6.3-astra", "max", true},
		{"sol high", "gpt-6.1-sol", "high", false},
		{"astra ultra", "gpt-6.3-astra", "ultra", false},
		{"persistent effort", "gpt-6.3-astra", "persistent", false},
		{"model alias", "astra", "high", false},
		{"other model", "gpt-6-astra", "high", false},
		{"empty model", "", "high", false},
		{"empty effort", "gpt-6.3-astra", "", false},
		{"leading space in model", " gpt-6.3-astra", "high", false},
		{"trailing space in model", "gpt-6.3-astra ", "high", false},
		{"whitespace model", "\t ", "high", false},
		{"leading space in effort", "gpt-6.3-astra", " high", false},
		{"trailing space in effort", "gpt-6.3-astra", "high ", false},
		{"whitespace effort", "gpt-6.3-astra", "\t ", false},
		{"unicode space in effort", "gpt-6.3-astra", "\u00a0high", false},
		{"case variant model", "GPT-6.3-Astra", "high", false},
		{"case variant effort", "gpt-6.3-astra", "HIGH", false},
		{"unicode lookalike model", "gpt-6.3-\u0430stra", "high", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := CoordinatorModelEffort(tc.model, tc.effort)
			if (err == nil) != tc.allowed {
				t.Fatalf("CoordinatorModelEffort(%q, %q) = %v, want allowed=%t", tc.model, tc.effort, err, tc.allowed)
			}
		})
	}
}
