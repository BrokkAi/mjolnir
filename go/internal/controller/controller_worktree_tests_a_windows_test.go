//go:build windows

package controller

import "errors"

// pathDevice has no Windows counterpart: the tests that call it are
// `#[cfg(unix)]` in Rust and skip on Windows.
func pathDevice(string) (uint64, error) {
	return 0, errors.New("device numbers are not available on Windows")
}
