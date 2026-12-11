//go:build !linux

// Non-Linux part of the tests in
// mj-worker/src/worker_runtime/relay_tests.rs.

package worker

import "testing"

// relayTestsOwnOrphans does nothing: only Linux has subreapers, and Rust
// becomes one only there. Elsewhere an orphan is reparented and reaped
// without the test's help.
func relayTestsOwnOrphans(*testing.T) {}
