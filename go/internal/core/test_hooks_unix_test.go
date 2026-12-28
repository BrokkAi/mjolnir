//go:build linux || darwin

package core

import "testing"

// A container's PID 1 may never reap the test. A signal-zero probe still
// succeeds for its zombie even though nobody can release the commands.
func TestHeldCommandsAbortWhileTheirTestIsUnreaped(t *testing.T) {
	root := t.TempDir()
	owner := heldCommandOwner(root)
	if err := SpawnChild(owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := owner.Wait(); err != nil {
			t.Error(err)
		}
	})
	if err := WaitForExitWithoutReaping(owner.Process.Pid); err != nil {
		t.Fatal(err)
	}
	checkHeldCommandsAbort(t, root)
}
