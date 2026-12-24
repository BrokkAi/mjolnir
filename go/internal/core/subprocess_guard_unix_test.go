//go:build unix

package core

import (
	"errors"
	"io/fs"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
)

// The guard starts before the command, so a command that cannot start must take
// its guard with it.
func TestACommandThatCannotStartLeavesNoGuard(t *testing.T) {
	command := exec.Command(filepath.Join(t.TempDir(), "missing"))
	if _, err := CaptureUntilOwnerExits(t.Context(), command); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error = %v", err)
	}
	guard := command.SysProcAttr.Pgid
	if guard == 0 {
		t.Fatal("no guard was started")
	}
	// A guard that was killed and not reaped would still accept this.
	if err := syscall.Kill(guard, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("guard %d is still there: %v", guard, err)
	}
}
