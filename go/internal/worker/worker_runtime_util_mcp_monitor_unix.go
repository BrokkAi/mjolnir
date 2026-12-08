// Part of the port of mj-worker/src/worker_runtime/util_mcp/monitor.rs: the
// `cfg(unix)` process group of a monitor's shell and Unix's ExitStatus Debug.

//go:build unix

package worker

import (
	"fmt"
	"os/exec"
	"syscall"
)

// utilMCPMonitorProcAttr puts the monitor's shell in its own process group.
func utilMCPMonitorProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// utilMCPSuccessStatusDebug is Rust's Debug of a successful ExitStatus.
const utilMCPSuccessStatusDebug = "ExitStatus(unix_wait_status(0))"

// utilMCPExitStatusDebug is Rust's Debug of the ExitStatus of a failed wait.
func utilMCPExitStatusDebug(state *exec.ExitError) (string, bool) {
	status, ok := state.Sys().(syscall.WaitStatus)
	if !ok {
		return "", false
	}
	return fmt.Sprintf("ExitStatus(unix_wait_status(%d))", int(status)), true
}
