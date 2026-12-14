//go:build windows

// Port of mj-worker-staging/src/worker_binary/binary_source.rs (the pinned
// worker cache's shared lock on Windows, where link counts are not read).

package workerstaging

import (
	"os"
)

// linkedElsewhere is false on Windows: Rust reads link counts only on Unix.
func linkedElsewhere(os.FileInfo) bool { return false }
