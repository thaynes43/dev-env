package protocol

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestCodexStopExplicitCapabilityDoesNotDependOnVersionStamp(t *testing.T) {
	for _, stamp := range []string{"dev", "2.114.0-rc.1", "v2.114.0", "9999.0.0"} {
		t.Run(stamp, func(t *testing.T) {
			var out bytes.Buffer
			if err := EncodeCodexStopVersion(&out, stamp); err != nil {
				t.Fatal(err)
			}
			want := fmt.Sprintf("{\"binary\":\"agentd\",\"version\":%q,\"codexStopRecovery\":1}\n", stamp)
			if got := out.String(); got != want {
				t.Fatalf("version object = %q, want %q", got, want)
			}
			got, err := ParseCodexStopVersion(out.Bytes())
			if err != nil || got.Version != stamp {
				t.Fatalf("probe returned %+v, %v", got, err)
			}
		})
	}
	unknown := []byte(`{"binary":"agentd","version":"dev","codexStopRecovery":1,"extra":{"x":1}}`)
	if _, err := ParseCodexStopVersion(unknown); err != nil {
		t.Fatal(err)
	}
}

func TestCodexStopRefusesInvalidVersionAnswer(t *testing.T) {
	for _, fixture := range []struct {
		name, answer string
	}{
		{"plain", "agentd 9999.0.0 (commit ffffffffffff, go1.27.1, linux/amd64)"},
		{"non-object", `[]`},
		{"missing binary", `{"version":"dev","codexStopRecovery":1}`},
		{"wrong binary", `{"binary":"agent-run","version":"dev","codexStopRecovery":1}`},
		{"missing version", `{"binary":"agentd","codexStopRecovery":1}`},
		{"empty version", `{"binary":"agentd","version":"","codexStopRecovery":1}`},
		{"non-printable version", `{"binary":"agentd","version":"dev\n","codexStopRecovery":1}`},
		{"long version", `{"binary":"agentd","version":"` + strings.Repeat("v", 65) + `","codexStopRecovery":1}`},
		{"non-string version", `{"binary":"agentd","version":42,"codexStopRecovery":1}`},
		{"missing capability", `{"binary":"agentd","version":"9999.0.0"}`},
		{"wrong capability key", `{"binary":"agentd","version":"dev","CodexStopRecovery":1}`},
		{"duplicate capability", `{"binary":"agentd","version":"dev","codexStopRecovery":1,"codexStopRecovery":1}`},
		{"duplicate unknown", `{"binary":"agentd","version":"dev","codexStopRecovery":1,"extra":0,"extra":0}`},
		{"null capability", `{"binary":"agentd","version":"dev","codexStopRecovery":null}`},
		{"string capability", `{"binary":"agentd","version":"dev","codexStopRecovery":"1"}`},
		{"float capability", `{"binary":"agentd","version":"dev","codexStopRecovery":1.0}`},
		{"wrong protocol", `{"binary":"agentd","version":"dev","codexStopRecovery":2}`},
		{"trailing object", `{"binary":"agentd","version":"dev","codexStopRecovery":1}{}`},
		{"oversize", `{"binary":"agentd","version":"dev","codexStopRecovery":1}` + strings.Repeat(" ", 4096)},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			if got, err := ParseCodexStopVersion([]byte(fixture.answer)); err == nil {
				t.Fatalf("accepted %+v", got)
			}
		})
	}
}

// DESIGN-068 §2.1 pins these three old binaries. Both image-style and
// distributable CLI stamps use the plain formatter and cannot qualify.
func TestCodexStopHistoricalPlainVersionFixtures(t *testing.T) {
	for _, fixture := range []struct{ release, commit string }{
		{"2.103.0", "3cb7bc19c2e3"},
		{"2.104.0", "fc895515aa00"},
		{"2.109.0", "4576341cafd2"},
	} {
		for _, prefix := range []string{"", "v"} {
			t.Run(prefix+fixture.release, func(t *testing.T) {
				out := fmt.Sprintf("agentd %s%s (commit %s, go1.27.1, linux/amd64)\n", prefix, fixture.release, fixture.commit)
				if _, err := ParseCodexStopVersion([]byte(out)); err == nil {
					t.Fatal("historical plain answer was mistaken for a recovery capability")
				}
			})
		}
	}
}
