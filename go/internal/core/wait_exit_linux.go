// Rust's wait_for_exit (mj-accounts/src/login_terminal.rs) on Linux.

package core

import (
	"errors"

	"golang.org/x/sys/unix"
)

// WaitForExitWithoutReaping waits for the unreaped child pid to exit, with
// WNOWAIT so its process and group ids stay reserved until it is reaped.
func WaitForExitWithoutReaping(pid int) error {
	for {
		var info unix.Siginfo
		// This is our unreaped child; WNOWAIT reserves its group id.
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if err == nil {
			return nil
		}
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
