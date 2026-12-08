// Part of the port of mj-worker/src/worker_runtime/util_mcp/monitor.rs: a
// Windows monitor's shell has no process group, and Windows's ExitStatus
// Debug.

//go:build windows

package worker

import (
	"fmt"
	"os/exec"
	"syscall"
)

// utilMCPMonitorProcAttr: Rust calls process_group only on Unix.
func utilMCPMonitorProcAttr() *syscall.SysProcAttr { return nil }

// utilMCPSuccessStatusDebug is Rust's Debug of a successful ExitStatus.
const utilMCPSuccessStatusDebug = "ExitStatus(ExitStatus(0))"

// utilMCPExitStatusDebug is Rust's Debug of the ExitStatus of a failed wait.
func utilMCPExitStatusDebug(state *exec.ExitError) (string, bool) {
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("ExitStatus(ExitStatus(%d))", status.ExitCode), true
}
