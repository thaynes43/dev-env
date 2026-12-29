package frontdoor

import (
	"os/exec"
	"testing"
)

func TestDuetOpworkUsesTheCheckedLockAndBoundsComments(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "python3", "-I", "-B", "testdata/duet_opwork_proof.py",
		"../../images/agent/tools/openproject/opwork.py")
	cmd.Env = []string{"OPWORK_SESSION=claude-duet", "OPWORK_WRITE_ORIGIN=claude-duet"}
	var output capBuffer
	output.max = 4096
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Run(); err != nil {
		t.Fatalf("offline opwork proof: %v\n%s", err, output.String())
	}
}
