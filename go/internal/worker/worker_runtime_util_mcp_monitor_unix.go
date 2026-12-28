// Part of the port of mj-worker/src/worker_runtime/util_mcp/monitor.rs: the
// `cfg(unix)` process group of a monitor's shell and Unix's ExitStatus Debug.

//go:build unix

package worker

import (
	"context"
	"fmt"
	"os/exec"
	"sync"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func monitorProcess(command *exec.Cmd, group userShellTree) (wait func() error, closeGroup func(stopping bool)) {
	return monitorExit(func() error {
		return core.WaitForExitWithoutReaping(command.Process.Pid)
	}, command.Wait, group.Close)
}

// monitorExit lets cancellation and observed exit share one group signal.
// If observation fails, only an explicit stop may signal while we wait.
// Once reaped, the leader no longer reserves the group ID.
func monitorExit(observe, reap func() error, stop func()) (wait func() error, closeGroup func(stopping bool)) {
	var mu sync.Mutex
	closeGroup = func(stopping bool) {
		mu.Lock()
		defer mu.Unlock()
		if stopping && stop != nil {
			stop()
		}
		stop = nil
	}
	wait = func() error {
		if observe() == nil {
			closeGroup(true)
		}
		err := reap()
		closeGroup(false)
		return err
	}
	return wait, closeGroup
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
