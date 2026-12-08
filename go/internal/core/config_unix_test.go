//go:build unix

// Port of the Unix parts of mj-core/src/config/tests.rs.

package core

import (
	"syscall"
	"testing"
)

// configTestMkfifo makes a FIFO at path, as the Rust test's `libc::mkfifo`.
func configTestMkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
}
