//go:build !windows

// Port of the unix half of mj-controller/src/controller/move_session/test_fixtures.rs.

package controller

import (
	"errors"
	"os"
	"runtime"
	"syscall"
)

// Whether the process group still has a member. Signal zero only queries the
// positive, fixture-owned group.
func testProxyGroupExists(group int32) (bool, error) {
	err := syscall.Kill(-int(group), 0)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, syscall.ESRCH) {
		return false, nil
	}
	// On macOS, kill(-pgid, 0) returns EPERM when the only remaining
	// members of a process group are zombies/exiting (or if the pgid was
	// recycled to another user); no live fixture process remains.
	if runtime.GOOS == "darwin" && errors.Is(err, syscall.EPERM) {
		return false, nil
	}
	return false, os.NewSyscallError("kill", err)
}
