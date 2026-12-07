//go:build !windows

// Port of mj-worker-staging/src/worker_binary/binary_source.rs (the pinned
// worker cache's shared lock and link count on Unix).

package workerstaging

import (
	"errors"
	"os"
	"syscall"
)

// lockSharedBlocking takes a shared lock on file, waiting for an exclusive
// holder (Rust's File::lock_shared, flock(LOCK_SH)).
func lockSharedBlocking(file *os.File) error {
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_SH)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		return err
	}
}

// linkedElsewhere reports whether a regular file has more than one hard link
// (Rust's `metadata.is_file() && metadata.nlink() > 1`; link counts are read
// only on Unix).
func linkedElsewhere(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && uint64(stat.Nlink) > 1
}
