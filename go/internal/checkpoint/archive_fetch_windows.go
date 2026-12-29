//go:build windows

// Port of mj-checkpoint/src/archive/fetch.rs: the Windows halves of the
// fetch destination lock (Rust's File::lock, LockFileEx) and of the
// anonymous spool file (tempfile::tempfile_in, which deletes on close).

package checkpoint

import (
	"os"

	"github.com/BrokkAi/mjolnir/go/internal/core"

	"golang.org/x/sys/windows"
)

// fetchLockExclusive waits for the exclusive lock on file.
func fetchLockExclusive(file *os.File) error {
	var overlapped windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, ^uint32(0), ^uint32(0), &overlapped)
}

// fetchAnonymousFile creates a file in directory that Windows deletes when
// its last handle closes, so nothing is left behind.
func fetchAnonymousFile(directory string) (*os.File, error) {
	return core.CreateOwnerOnlySpool(directory, ".tmp")
}
