package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"testing"
)

func TestRestoreTargetPathWindows(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Os: core.SshHostOsWindows}}
	for _, tc := range []struct{ in, want string }{{`C:\work\project`, `C:\work\project`}, {`\\server\share\project`, `\\server\share\project`}, {`.local/share/hel`, `~\.local\share\hel`}} {
		if got := restoreTargetPath(locator, tc.in); got != tc.want {
			t.Errorf("%q: got %q want %q", tc.in, got, tc.want)
		}
	}
}
