// Part of the port of mj-worker/src/worker_runtime/util_mcp/monitor.rs: a
// Windows monitor shell and Windows ExitStatus Debug.

//go:build windows

package worker

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
// commands, found beside the Git for Windows sh used by our fixtures.
func utilMCPMonitorCommand(ctx context.Context, environment map[string]string, text string) (*exec.Cmd, error) {
	git, err := resolveCommand("git.exe", environment)
	if err != nil {
		return nil, fmt.Errorf("find Git for Windows bash for monitor: %w", err)
	}
	shell, err := core.POSIXShellFromGit(ctx, childCommand(git, []string{"--exec-path"}, environment))
	if err != nil {
		return nil, fmt.Errorf("find Git for Windows bash for monitor: %w", err)
	}
	bash := filepath.Join(filepath.Dir(shell), "bash.exe")
	if info, err := os.Stat(bash); err != nil {
		return nil, fmt.Errorf("find Git for Windows bash for monitor: %w", err)
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("Git for Windows bash is not a regular file: %s", bash)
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
