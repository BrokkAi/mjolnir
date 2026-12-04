//go:build !linux

// Port of mj-cli/src/daemon.rs: only Linux probes a user manager, so no
// other system starts a probe in a group of its own.

package cli

import "os/exec"

// putInOwnProcessGroup is a no-op off Linux, where no user manager probe
// runs.
func putInOwnProcessGroup(*exec.Cmd) {}
