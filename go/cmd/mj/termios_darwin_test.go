//go:build darwin

package main

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	ioctlGetTermios = unix.TIOCGETA
	// FIONREAD, which x/sys does not name on macOS.
	ioctlInputQueue = 0x4004667f
)

// stableLocalFlags are the local flags that are terminal mode preferences:
// PENDIN is transient kernel state, not one.
func stableLocalFlags(flags uint64) uint64 { return flags &^ unix.PENDIN }

// slaveName is the path of the slave side of the PTY master (Rust's ptsname).
func slaveName(master int) (string, error) {
	var name [128]byte
	if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(master), unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))); errno != 0 {
		return "", errno
	}
	return unix.ByteSliceToString(name[:]), nil
}
