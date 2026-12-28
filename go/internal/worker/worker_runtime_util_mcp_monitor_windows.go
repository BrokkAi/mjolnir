// Part of the port of mj-worker/src/worker_runtime/util_mcp/monitor.rs: a
// Windows monitor shell and Windows ExitStatus Debug.

//go:build windows

package worker

import (
	"fmt"
	"os/exec"
	"syscall"
)

// monitorProcess uses the job handle even if the leader exits first.
// Explicit termination preserves the nonzero status and timeout diagnostics.
func monitorProcess(command *exec.Cmd, group userShellTree) (wait func() error, closeGroup func(stopping bool)) {
	return command.Wait, func(stopping bool) {
		if stopping {
			group.Kill()
		}
		group.Close()
	}
}

// utilMCPMonitorCommand uses the Git for Windows bash that runs agent shell
// commands, found from the session's git.exe without running it.
func utilMCPMonitorCommand(environment map[string]string, text string) (*exec.Cmd, error) {
	bash, err := monitorGitBash(environment)
	if err != nil {
		return nil, err
	}
	return childCommand(bash, []string{"-c", text}, environment), nil
}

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
