// Port of the `#[cfg(not(unix))]` parts of mj-controller/src/migrate/transfer/fsops.rs.

//go:build !(linux || darwin)

package controller

// availableBytesOn is None where the platform gives no answer.
func availableBytesOn(path string) (uint64, bool) {
	return 0, false
}
