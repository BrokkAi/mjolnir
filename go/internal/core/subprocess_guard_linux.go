package core

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// adoptOrphans makes this process the parent of each descendant whose own
// parent ends, so that stopOwnedGroup can wait for it.
func adoptOrphans() error { return OrphansBecomeSubreaper() }

// stopOwnedGroup kills the process group of the unreaped child leader, waits
// until everything in it has ended, and returns leader's status.
//
// It waits for the group alone: a descendant that left the group is also
// adopted, and may never end. A process is adopted before its parent shows as
// ended, so once the group has no child left here it is empty. (The exception is
// a killed process whose parent left the group and still runs: only that parent
// can wait for it.) Each kill
// comes while an ended process is still unreaped and keeps the group's number
// from being reused. It also reaches what that process forked during the kill
// before.
func stopOwnedGroup(leader int) (syscall.WaitStatus, error) {
	var status syscall.WaitStatus
	killProcessGroup(leader)
	for {
		err := unix.Waitid(unix.P_PGID, leader, nil, unix.WEXITED|unix.WNOWAIT, nil)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ECHILD):
			return status, nil
		case err != nil:
			return status, err
		}
		killProcessGroup(leader)
		// Any ended process will do: the last one reaped is always one that
		// had ended before the kill above.
		var ended syscall.WaitStatus
		pid, err := syscall.Wait4(-leader, &ended, syscall.WNOHANG, nil)
		if err != nil && !errors.Is(err, syscall.EINTR) {
			return status, err
		}
		if pid == leader {
			status = ended
		}
	}
}
