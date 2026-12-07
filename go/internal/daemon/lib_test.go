// Port of the `#[cfg(test)]` items of mj-daemon/src/lib.rs.

package daemon

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Stand-in relays that tests start by running this test binary again; see
// `worker.ServeLatchRelay` and `worker.ServeLeasedRelay`. mj-controller's and
// mj-daemon's test binaries both define these, under the Go names of the Rust
// tests of `mj_core::test_hooks`. Run on their own they do nothing: they serve
// only when a parent test names a relay root.
//
// `mj_core::enable_test_fixtures_on_startup!()` is `init` in
// daemon_owner_test.go.

// TestLatchRelayChildServesStdio is `stand_in_relay::latch_relay_child_serves_stdio`.
func TestLatchRelayChildServesStdio(t *testing.T) {
	worker.ServeLatchRelay()
}

// TestLeasedRelayChildServesStdio is `stand_in_relay::leased_relay_child_serves_stdio`.
func TestLeasedRelayChildServesStdio(t *testing.T) {
	worker.ServeLeasedRelay()
}
