// Port of the Display of std::process::ExitStatus on Unix, which
// mj-core/src/worktree_observation.rs prints in a failed read's reason.

//go:build unix

package core

import (
	"fmt"
	"os"
	"syscall"
)

// exitStatusDisplay formats a process exit as Rust's ExitStatus Display
// does: "exit status: N", or "signal: N (SIGNAME)" for a signal, with
// "(core dumped)" appended when it dumped core. A signal UnixSignalName does
// not name prints without a name, as in Rust.
func exitStatusDisplay(state *os.ProcessState) string {
	if state == nil {
		return "unknown status"
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() {
		return fmt.Sprintf("exit status: %d", state.ExitCode())
	}
	name := ""
	if signalName, ok := UnixSignalName(int32(status.Signal())); ok {
		name = " (" + signalName + ")"
	}
	if status.CoreDump() {
		return fmt.Sprintf("signal: %d%s (core dumped)", int(status.Signal()), name)
	}
	return fmt.Sprintf("signal: %d%s", int(status.Signal()), name)
}
