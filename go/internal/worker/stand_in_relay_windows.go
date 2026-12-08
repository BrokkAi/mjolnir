// Port of the `cfg(windows)` parts of mj-worker/src/stand_in_relay.rs: the
// leased relay's journal owner lock on Windows (Rust's File::lock,
// LockFileEx over the whole file).

//go:build windows

package worker

import (
	"os"
	"syscall"

	"golang.org/x/sys/windows"
)

// standInLockExclusive waits for the exclusive lock on file.
func standInLockExclusive(file *os.File) error {
	overlapped := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, ^uint32(0), ^uint32(0), overlapped)
}

// standInLockExclusiveNow takes the exclusive lock on file without waiting;
// false means another process holds it.
func standInLockExclusiveNow(file *os.File) (bool, error) {
	return rootOwnerTryLock(file, false)
}

// standInDaemonProcAttr: Rust sets a process group only on Unix.
func standInDaemonProcAttr() *syscall.SysProcAttr { return nil }
