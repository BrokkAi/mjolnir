package workerstaging

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestWorkerBinaryNameMatchesInstallationOnBothTargets(t *testing.T) {
	for _, tc := range []struct {
		os          core.SshHostOs
		input, want string
	}{
		{core.SshHostOsWindows, "hel", "hel.exe"},
		{core.SshHostOsWindows, targets.ControlWorkerName, "hel-control.exe"},
		{core.SshHostOsWindows, "other", "other.exe"},
		{core.SshHostOsWindows, "already.exe", "already.exe"},
		{core.SshHostOsPosix, "hel", "hel"},
		{core.SshHostOsPosix, targets.ControlWorkerName, "hel-control"},
	} {
		locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Os: tc.os}}
		if got := WorkerBinaryNameForTarget(locator, tc.input); got != tc.want {
			t.Errorf("%s %q: got %q, want %q", tc.os, tc.input, got, tc.want)
		}
	}
}
