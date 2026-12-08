//go:build mjtesthooks

// The Go counterpart of mj-cli's `test-hooks` Cargo feature (Rust's main
// calls mj_core::test_hooks::enable_test_hooks under
// #[cfg(feature = "test-hooks")]): a build with the mjtesthooks tag turns on
// the crash-boundary hooks (MJ_TEST_HOOK) that the isolated integration tests
// of this package drive. The tests build the executable with this tag; the
// scripts and releases never do, so an installed mj never honours a hook.

package main

import "github.com/BrokkAi/mjolnir/go/internal/core"

func init() { core.EnableTestHooks() }
