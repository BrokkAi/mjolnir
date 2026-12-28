// Part of the port of mj-worker/src/worker_runtime/util_mcp/monitor.rs: the
// `cfg(unix)` process group of a monitor's shell and Unix's ExitStatus Debug.

//go:build unix

package worker

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"sync"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// monitorProcess reserves the group ID until the last signal. Whether
// cancellation or leader exit wins, stop the group once before reaping.
func monitorProcess(command *exec.Cmd, group userShellTree) (wait func() error, closeGroup func(stopping bool)) {
	stop := sync.OnceFunc(group.Close)
	return func() error {
		err := core.WaitForExitWithoutReaping(command.Process.Pid)
		stop()
		return errors.Join(err, command.Wait())
	}, func(bool) { stop() }
}

// utilMCPMonitorCommand retains the Unix monitor shell.
func utilMCPMonitorCommand(_ context.Context, environment map[string]string, text string) (*exec.Cmd, error) {
	child := exec.Command("sh", "-c", text)
	child.Env = []string{}
	for key, value := range environment {
		child.Env = append(child.Env, key+"="+value)
	}
	return child, nil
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
