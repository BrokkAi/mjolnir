// Rust's wait_for_exit (mj-accounts/src/login_terminal.rs) on the other
// Unix systems, which Go's bindings give no waitid.

//go:build unix && !linux && !darwin

package core

import "errors"

// WaitForExitWithoutReaping would wait for the unreaped child pid to exit
// with WNOWAIT; without waitid the exit cannot be observed without reaping
// it.
func WaitForExitWithoutReaping(int) error {
	return errors.New("observing a child's exit without reaping it needs waitid, which Go offers on Linux and macOS only")
}
