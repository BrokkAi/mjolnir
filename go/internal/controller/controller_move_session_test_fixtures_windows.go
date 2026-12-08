//go:build windows

// Port of the unix half of mj-controller/src/controller/move_session/test_fixtures.rs.

package controller

import "errors"

// The proxy group fixtures are `#[cfg(unix)]` in Rust: Windows has no process
// groups to query, and no test that uses them runs there.
func testProxyGroupExists(group int32) (bool, error) {
	return false, errors.New("process groups are only supported on Unix")
}
