//go:build unix

// Port of mj-core/src/credentials/mcode.rs: the flags mcode's lock sentinel
// is opened with on Unix.

package core

import "syscall"

// mcodeSentinelFlags refuse a symbolic link and never block on a FIFO, as
// Rust's `custom_flags(O_NOFOLLOW | O_NONBLOCK)` does.
const mcodeSentinelFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
