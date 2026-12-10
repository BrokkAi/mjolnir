// Port of mj-worker/src/authorized_keys.rs: elsewhere the file modes do not
// apply, as in Rust's `#[cfg(not(unix))]` branches.

//go:build windows

package worker

import (
	"os"

	"golang.org/x/sys/windows"
)

func chmodSSHDir(string) error { return nil }

func setFileMode0600(*os.File) error { return nil }

// authorizedKeysLockExclusive waits for the exclusive lock on file. Rust took
// none here; without one, concurrent edits read the same lines and the later
// rename dropped the earlier edit, or was refused while another edit had
// `authorized_keys` open.
func authorizedKeysLockExclusive(file *os.File) error {
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK,
		0, ^uint32(0), ^uint32(0), new(windows.Overlapped))
}

func authorizedKeysUnlock(file *os.File) {
	_ = windows.UnlockFileEx(windows.Handle(file.Fd()), 0, ^uint32(0), ^uint32(0), new(windows.Overlapped))
}
