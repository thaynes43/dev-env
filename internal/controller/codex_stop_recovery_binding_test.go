package controller

import (
	"strings"
	"testing"
)

func TestCodexStopPullableImageRequiresManifestEvidence(t *testing.T) {
	const repo = "registry.example:5000/dev/agent"
	digest := "sha256:" + strings.Repeat("a", 64)
	other := "sha256:" + strings.Repeat("b", 64)
	pin := repo + "@" + digest
	for _, tc := range []struct {
		name, spec, runtime, want string
	}{
		{"pinned manifest", pin, pin, pin},
		{"pinned identity", pin, digest, pin},
		{"tagged manifest", repo + ":v2", "docker-pullable://" + pin, pin},
		{"tag alone", repo + ":v2", repo + ":v2", ""},
		{"bare hash with tag", repo + ":v2", digest, ""},
		{"different bare hash", pin, other, ""},
		{"different manifest", pin, repo + "@" + other, ""},
		{"different repository", repo + ":v2", "other.example/dev/agent@" + digest, ""},
		{"runtime-specific hash", repo + ":v2", "containerd://" + digest, ""},
		{"malformed digest", repo + ":v2", repo + "@sha256:bad", ""},
		{"oversized", strings.Repeat("a", 513), strings.Repeat("a", 513) + "@" + digest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codexStopPullableImage(tc.spec, tc.runtime); got != tc.want {
				t.Fatalf("pullable image = %q, want %q", got, tc.want)
			}
		})
	}
}
