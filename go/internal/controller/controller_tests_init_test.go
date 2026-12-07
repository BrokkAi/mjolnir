// Port of the `#[cfg(test)] mj_core::enable_test_fixtures_on_startup!()` in
// mj-controller/src/lib.rs: the Go test binary enables the fixtures
// (test hooks and the like) before any test runs.

package controller

import "github.com/BrokkAi/mjolnir/go/internal/core"

func init() { core.EnableTestFixtures() }
