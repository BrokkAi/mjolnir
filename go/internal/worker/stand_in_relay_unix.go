// Port of the `cfg(unix)` parts of mj-worker/src/stand_in_relay.rs: the
// leased relay's journal owner lock (Rust's File::lock, flock(LOCK_EX)) and
// the daemon's own process group.

//go:build unix

package worker

import (
	"errors"
	"os"
	"syscall"
)

// standInLockExclusive waits for the exclusive lock on file.
func standInLockExclusive(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// standInLockExclusiveNow takes the exclusive lock on file without waiting;
// false means another process holds it.
func standInLockExclusiveNow(file *os.File) (bool, error) {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return true, nil
		case errors.Is(err, syscall.EINTR):
		case errors.Is(err, syscall.EWOULDBLOCK):
			return false, nil
		default:
			return false, err
		}
	}
}

// standInDaemonProcAttr puts the daemon in a process group of its own so it
// outlives the proxy that started it.
func standInDaemonProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}
