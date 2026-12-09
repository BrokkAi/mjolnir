//go:build unix && !linux

package main

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// leaderExited is whether the child pid has exited, without reaping it: the
// zombie stays, so its pid and group id stay reserved. There is no waitid here,
// so a one-shot EVFILT_PROC watch for NOTE_EXIT asks instead, without waiting.
// For a child that has already exited the kernel either reports NOTE_EXIT or
// refuses the watch with ESRCH; the caller holds the only reaper, so a child
// that has not been reaped and is refused is a zombie.
func leaderExited(pid int) bool {
	kq, err := unix.Kqueue()
	if err != nil {
		panic(fmt.Sprintf("kqueue: %v", err))
	}
	defer func() { _ = unix.Close(kq) }()
	// SetKevent sets Ident in the width the platform's Kevent_t has.
	change := make([]unix.Kevent_t, 1)
	unix.SetKevent(&change[0], pid, unix.EVFILT_PROC, unix.EV_ADD|unix.EV_ONESHOT)
	change[0].Fflags = unix.NOTE_EXIT
	events := make([]unix.Kevent_t, 1)
	for {
		n, err := unix.Kevent(kq, change, events, &unix.Timespec{})
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.ESRCH):
			return true
		case err != nil:
			panic(fmt.Sprintf("kevent %d: %v", pid, err))
		case n == 0:
			return false
		}
		event := events[0]
		switch {
		case event.Flags&unix.EV_ERROR != 0 && event.Data == int64(unix.ESRCH):
			return true
		case event.Flags&unix.EV_ERROR != 0:
			panic(fmt.Sprintf("kevent %d: %v", pid, unix.Errno(event.Data)))
		case event.Fflags&unix.NOTE_EXIT != 0:
			return true
		default:
			panic(fmt.Sprintf("kevent %d: unexpected event %+v", pid, event))
		}
	}
}
