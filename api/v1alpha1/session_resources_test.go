package v1alpha1

import (
	"strings"
	"testing"
)

func TestResourceQuantityExactPrecisionAndRange(t *testing.T) {
	for _, tc := range []struct {
		value string
		cpu   bool
		max   int64
		want  string
	}{
		{"8e+0000", true, MaxSessionCPU, "8"},
		{"+.002", true, MaxSessionCPU, "2m"},
		{"0.0009765625Ki", false, MaxSessionTmp, "1"},
		{"1.5Gi", false, MaxSessionMemory, "1536Mi"},
		{"1.7500000000000000000001", true, MaxSessionCPU, ""},
		{"1.00000000001", false, MaxSessionMemory, ""},
		{"9Ei", false, 9223372036854775807, ""},
		{"1e999999999", false, MaxSessionMemory, ""},
		{"-1", true, MaxSessionCPU, ""},
		{"0", true, MaxSessionCPU, ""},
		{"8 ", true, MaxSessionCPU, ""},
		{strings.Repeat("0", 32) + "2", true, MaxSessionCPU, ""},
	} {
		t.Run(tc.value, func(t *testing.T) {
			got, err := parseResourceQuantity(tc.value, tc.cpu, tc.max)
			if tc.want == "" {
				if err == nil {
					t.Fatalf("accepted as %s", got.String())
				}
			} else if err != nil || got.String() != tc.want {
				t.Fatalf("got %s, %v, want %s", got.String(), err, tc.want)
			}
		})
	}
}
