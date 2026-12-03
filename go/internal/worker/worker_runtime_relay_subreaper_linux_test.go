// Linux part of the tests in mj-worker/src/worker_runtime/relay_tests.rs.

package worker

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// relayTestsOwnOrphans makes the test process the subreaper of fixture
// orphans instead of relying on the test host's PID 1 reaper (Rust:
// `#[cfg(target_os = "linux")] become_subreaper()`).
func relayTestsOwnOrphans(t *testing.T) {
	t.Helper()
	if err := core.OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
}
