//go:build windows

// Port of mj-worker-staging/src/worker_binary/binary_source.rs (the pinned
// worker cache's shared lock on Windows, where link counts are not read).

package workerstaging

import (
	"os"

	"golang.org/x/sys/windows"
)

// lockSharedBlocking takes a shared lock on file, waiting for an exclusive
// holder (Rust's File::lock_shared, LockFileEx over the whole file).
func lockSharedBlocking(file *os.File) error {
	overlapped := new(windows.Overlapped)
	return windows.LockFileEx(windows.Handle(file.Fd()), 0, 0, ^uint32(0), ^uint32(0), overlapped)
}

// linkedElsewhere is false on Windows: Rust reads link counts only on Unix.
func linkedElsewhere(os.FileInfo) bool { return false }
