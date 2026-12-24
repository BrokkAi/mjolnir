//go:build unix && !linux

package core

import (
	"errors"
	"syscall"
	"time"
)

// adoptOrphans does nothing: launchd reaps orphans, and stopOwnedGroup does not
// have to be their parent.
func adoptOrphans() error { return nil }

// stopOwnedGroup kills the process group of the unreaped child leader, waits
// until everything in it has ended, and returns leader's status.
//
// Darwin does not count ended processes when it signals a group, so the kill
// fails once nothing in the group runs (see SignalProcessGroup). leader is
// reaped last and keeps the group's number from being reused until then.
func stopOwnedGroup(leader int) (syscall.WaitStatus, error) {
	for delay := time.Millisecond; syscall.Kill(-leader, syscall.SIGKILL) == nil; delay = min(2*delay, 50*time.Millisecond) {
		time.Sleep(delay)
	}
	var status syscall.WaitStatus
	for {
		_, err := syscall.Wait4(leader, &status, 0, nil)
		if !errors.Is(err, syscall.EINTR) {
			return status, err
		}
	}
}
