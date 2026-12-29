package controller

import (
	"testing"

	"golang.org/x/sys/unix"
)

// Adoption alone cannot tell us whether an unrelated login was opened.
func watchParkLogin(t *testing.T, path string) func() {
	t.Helper()
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	requireNoError(t, err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	_, err = unix.InotifyAddWatch(fd, path, unix.IN_OPEN)
	requireNoError(t, err)
	return func() {
		var buf [unix.SizeofInotifyEvent]byte
		if _, err := unix.Read(fd, buf[:]); err != unix.EAGAIN {
			requireNoError(t, err)
			t.Fatal("opened another profile's login")
		}
	}
}
