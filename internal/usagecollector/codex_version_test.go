package usagecollector

import "testing"

func TestQualifiedCodexVersions(t *testing.T) {
	for version, want := range map[string]bool{
		"codex-cli 0.160.1":   true,
		"codex-cli 0.169.1":   true,
		"codex-cli 0.177.3":   true,
		"codex-cli 0.177.3\n": true,
		"codex-cli 0.169.0":   false,
		"codex-cli 0.170.0":   false,
		"codex-cli 0.177.2":   false,
		"0.177.3":             false,
		"unknown":             false,
	} {
		if got := qualifiedCodexVersion(version); got != want {
			t.Fatalf("%q accepted=%v, want %v", version, got, want)
		}
	}
}
