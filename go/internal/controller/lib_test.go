// Port of the `#[cfg(test)]` items of mj-controller/src/lib.rs.

package controller

import (
	"strings"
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
// controller_tests_init_test.go.

// TestLatchRelayChildServesStdio is `stand_in_relay::latch_relay_child_serves_stdio`.
func TestLatchRelayChildServesStdio(t *testing.T) {
	worker.ServeLatchRelay()
}

// TestLeasedRelayChildServesStdio is `stand_in_relay::leased_relay_child_serves_stdio`.
func TestLeasedRelayChildServesStdio(t *testing.T) {
	worker.ServeLeasedRelay()
}

// skipWhenUnported runs body and skips t when body reaches a function whose
// body another unit has not ported yet: those stubs panic with
// "unported: <rust path> <function>". The test then runs by itself once the
// stub is filled. Any other panic is the test's failure.
//
// A stub reached on a goroutine other than the caller's cannot be caught
// here; a test whose flow does that is skipped with t.Skip, naming the unit
// whose body it waits for.
func skipWhenUnported(t *testing.T, body func()) {
	t.Helper()
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		if message, ok := recovered.(string); ok && strings.HasPrefix(message, "unported: ") {
			t.Skipf("needs %s (not yet ported)", strings.TrimPrefix(message, "unported: "))
			return
		}
		panic(recovered)
	}()
	body()
}
