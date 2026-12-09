//go:build linux

package main

import (
	"fmt"

	"golang.org/x/sys/unix"
)

const (
	ioctlGetTermios = unix.TCGETS
	// ioctlInputQueue asks for the bytes a terminal has not yet delivered.
	ioctlInputQueue = unix.TIOCINQ
)

// stableLocalFlags are the local flags that are terminal mode preferences.
func stableLocalFlags(flags uint64) uint64 { return flags }

// slaveName is the path of the slave side of the PTY master (Rust's ptsname).
func slaveName(master int) (string, error) {
	number, err := unix.IoctlGetInt(master, unix.TIOCGPTN)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("/dev/pts/%d", number), nil
}
