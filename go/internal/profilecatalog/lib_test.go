// Port of mj-profile-catalog/src/lib.rs's test setup.

package profilecatalog

import "github.com/BrokkAi/mjolnir/go/internal/core"

// Rust: mj_core::enable_test_fixtures_on_startup!().
func init() { core.EnableTestFixtures() }
