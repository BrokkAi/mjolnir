// Rust's wait_for_exit (mj-accounts/src/login_terminal.rs) on macOS, where
// golang.org/x/sys/unix has no Waitid wrapper.

package core

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// waitDarwinPPID is P_PID in <sys/wait.h>'s idtype_t (P_ALL, P_PID,
// P_PGID).
const waitDarwinPPID = 1

// WaitForExitWithoutReaping waits for the unreaped child pid to exit, with
// WNOWAIT so its process and group ids stay reserved until it is reaped.
func WaitForExitWithoutReaping(pid int) error {
	for {
		// siginfo_t is 104 bytes on macOS; waitid writes it on success.
		var info [104]byte
		_, _, errno := unix.Syscall6(unix.SYS_WAITID, waitDarwinPPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info[0])), unix.WEXITED|unix.WNOWAIT, 0, 0)
		switch errno {
		case 0:
			return nil
		case unix.EINTR:
			continue
		}
		return errno
	}
}
