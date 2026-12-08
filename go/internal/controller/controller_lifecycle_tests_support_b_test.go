// Go-only helpers of part B of the port of the tests of
// mj-controller/src/controller/lifecycle/tests.rs. The helpers Rust has live
// in controller_lifecycle_tests_support_test.go.

package controller

import (
	"runtime"
	"testing"
)

// lifecycleBRequireUnix is Rust's `#[cfg(unix)]` on a test: the test does not
// exist on Windows.
func lifecycleBRequireUnix(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Rust: #[cfg(unix)]")
	}
}

// lifecycleBIgnoreOnWindows is Rust's `#[cfg_attr(windows, ignore = reason)]`
// on a test.
func lifecycleBIgnoreOnWindows(t *testing.T, reason string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip(reason)
	}
}
