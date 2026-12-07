// Port of the Display of std::process::ExitStatus on Windows, which
// mj-core/src/worktree_observation.rs prints in a failed read's reason.

//go:build windows

package core

import (
	"fmt"
	"os"
)

// exitStatusDisplay formats a process exit as Rust's ExitStatus Display does
// on Windows: exit codes with the high bit set, which typically mean an
// unhandled exception, print in hex.
func exitStatusDisplay(state *os.ProcessState) string {
	if state == nil {
		return "unknown status"
	}
	code := uint32(state.ExitCode())
	if code&0x80000000 != 0 {
		return fmt.Sprintf("exit code: %#x", code)
	}
	return fmt.Sprintf("exit code: %d", code)
}
