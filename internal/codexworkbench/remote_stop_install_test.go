package codexworkbench

import "testing"

func TestCodexStopRecoveryInstallMinimum(t *testing.T) {
	floor, assigned := CodexStopRecoveryInstallMinimum()
	if floor != "2.116.0" || !assigned {
		t.Fatalf("installer floor = %q, assigned = %t, want 2.116.0 and true", floor, assigned)
	}
}
