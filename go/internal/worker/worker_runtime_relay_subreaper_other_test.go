//go:build unix && !linux

// Non-Linux Unix part of the tests in
// mj-worker/src/worker_runtime/relay_tests.rs.

package worker

import "testing"

// relayTestsOwnOrphans does nothing: only Linux has subreapers, and Rust
// becomes one only there.
func relayTestsOwnOrphans(*testing.T) {}
