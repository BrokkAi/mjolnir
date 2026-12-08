//go:build !unix

// Port of the non-Unix parts of mj-core/src/config/tests.rs.

package core

import "testing"

// configTestMkfifo: Rust's FIFO case is cfg(unix); no caller reaches this.
func configTestMkfifo(t *testing.T, _ string) {
	t.Helper()
	t.Skip("FIFOs exist on Unix only")
}
