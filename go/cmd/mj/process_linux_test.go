//go:build linux

package main

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// leaderExited is whether the child pid has exited, without reaping it: the
// zombie stays, so its pid and group id stay reserved. waitid with WNOWAIT
// leaves the siginfo zeroed when no child is waitable (WNOHANG) and fills it,
// si_signo = SIGCHLD, for an exited one.
func leaderExited(pid int) bool {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOHANG|unix.WNOWAIT, nil)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil:
			// The caller owns the only reaper, so the child cannot be gone.
			panic(fmt.Sprintf("waitid %d: %v", pid, err))
		}
		return info.Signo != 0
	}
}
