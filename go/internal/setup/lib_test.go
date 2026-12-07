// Port of the `#[cfg(test)]` items of mj-setup/src/lib.rs.

package setup

import "github.com/BrokkAi/mjolnir/go/internal/core"

// Rust: `mj_core::enable_test_fixtures_on_startup!()`.
func init() {
	core.EnableTestFixtures()
}
