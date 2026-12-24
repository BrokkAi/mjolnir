// Rust's wait_for_exit (mj-accounts/src/login_terminal.rs) on macOS.

package core

import (
	"errors"

	"golang.org/x/sys/unix"
)

// WaitForExitWithoutReaping waits for the unreaped child pid to exit. The
// child's process and group ids stay reserved until it is reaped.
//
// waitid with WEXITED and WNOWAIT, as on Linux, also returns on macOS for a
// child that was only stopped (https://go.dev/issue/19314). A kqueue watch
// for NOTE_EXIT reports the exit alone. The kernel refuses the watch with
// ESRCH for a child that has already exited.
func WaitForExitWithoutReaping(pid int) error {
	kq, err := unix.Kqueue()
	if err != nil {
		return err
	}
	defer unix.Close(kq) //nolint:errcheck // nothing was written to it
	changes := make([]unix.Kevent_t, 1)
	unix.SetKevent(&changes[0], pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	changes[0].Fflags = unix.NOTE_EXIT
	events := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, changes, events, nil)
		if err == nil && n > 0 && events[0].Flags&unix.EV_ERROR != 0 {
			err = unix.Errno(events[0].Data)
		}
		switch {
		case errors.Is(err, unix.EINTR), err == nil && n == 0:
			// Adding the same watch again replaces it.
			continue
		case errors.Is(err, unix.ESRCH):
			return nil
		}
		return err
	}
}
