// Port of the `#[cfg(test)]` items of mj-session-runtime/src/lib.rs.

package sessionruntime

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// Rust: `mj_core::enable_test_fixtures_on_startup!()`.
func init() {
	core.EnableTestFixtures()
}

// Stand-in relays that tests start by running this test binary again; see
// `worker.ServeLatchRelay` and `worker.ServeLeasedRelay`. The test binaries
// of the packages whose tests start one each define these, under the Go names
// of the Rust tests of `mj_core::test_hooks`. Run on their own they do
// nothing: they serve only when a parent test names a relay root.

// TestLatchRelayChildServesStdio is `stand_in_relay::latch_relay_child_serves_stdio`.
func TestLatchRelayChildServesStdio(t *testing.T) {
	worker.ServeLatchRelay()
}

// TestLeasedRelayChildServesStdio is `stand_in_relay::leased_relay_child_serves_stdio`.
func TestLeasedRelayChildServesStdio(t *testing.T) {
	defer smHoldReconnectProxyLock(t)()
	worker.ServeLeasedRelay()
}
