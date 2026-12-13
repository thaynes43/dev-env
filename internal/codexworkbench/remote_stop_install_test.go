package codexworkbench

import "testing"

func TestCodexStopInstallerHoldsUntilReleaseFloorAssigned(t *testing.T) {
	floor, assigned := CodexStopRecoveryInstallMinimum()
	if assigned != (floor != "") {
		t.Fatalf("installer floor %q reported assigned=%t", floor, assigned)
	}
}
