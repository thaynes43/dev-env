package protocol

import (
	"fmt"
	"testing"
)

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
		{"gpt-6.3-astra", "", false},
		{"gpt-6.3-astra", "low", false},
		{"gpt-6.3-astra", "medium", false},
		{"gpt-6.3-astra", "xhigh", false},
		{"gpt-6.3-astra", "max", false},
		{"gpt-6.3-astra", "ultra", false},
		{"gpt-6.3-astra", "persistent", false},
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
