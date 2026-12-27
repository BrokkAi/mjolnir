// Port of the `cfg(unix)` parts of mj-checkpoint/src/checkpoint.rs and its
// submodules.

//go:build unix

package checkpoint

import "syscall"

// Refuse final symlinks when writing private files.
const checkpointNoFollow = syscall.O_NOFOLLOW
