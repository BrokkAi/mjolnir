package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"testing"
)

func TestRestoreTargetPathWindows(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Os: core.SshHostOsWindows}}
	for _, tc := range []struct{ in, want string }{{`C:\work\project`, `C:\work\project`}, {`\\server\share\project`, `\\server\share\project`}, {`.local/share/hel`, `~\.local\share\hel`}, {`~\.local\share`, `~\.local\share`}} {
		if got := restoreTargetPath(locator, tc.in); got != tc.want {
			t.Errorf("%q: got %q want %q", tc.in, got, tc.want)
		}
	}
}

func TestRestoreWorkspaceParentWindows(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Os: core.SshHostOsWindows}}
	for _, tc := range []struct{ checkout, want string }{
		{`C:\work\project`, `C:\work`},
		{`\\server\share\work\project`, `\\server\share\work`},
	} {
		parent, ok := restoreWorkspaceParent(locator, tc.checkout)
		if !ok {
			t.Fatalf("no parent for %q", tc.checkout)
		}
		spec := checkpoint.CheckpointRestoreSpec{WorkspaceRoot: restoreTargetPath(locator, parent)}
		if spec.WorkspaceRoot != tc.want {
			t.Errorf("checkout %q: workspace %q, want %q", tc.checkout, spec.WorkspaceRoot, tc.want)
		}
	}
}
