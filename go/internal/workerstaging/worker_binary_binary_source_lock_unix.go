//go:build !windows

// Port of mj-worker-staging/src/worker_binary/binary_source.rs (the pinned
// worker cache's shared lock and link count on Unix).

package workerstaging

import (
	"os"
	"syscall"
)

// linkedElsewhere reports whether a regular file has more than one hard link
// (Rust's `metadata.is_file() && metadata.nlink() > 1`; link counts are read
// only on Unix).
func linkedElsewhere(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && uint64(stat.Nlink) > 1
}
