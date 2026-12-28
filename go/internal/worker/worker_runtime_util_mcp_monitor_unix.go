// Part of the port of mj-worker/src/worker_runtime/util_mcp/monitor.rs: the
// `cfg(unix)` process group of a monitor's shell and Unix's ExitStatus Debug.

//go:build unix

package worker

import (
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func monitorProcess(command *exec.Cmd, group userShellTree) (wait func() error, closeGroup func(stopping bool)) {
	return monitorExit(command, group.Close, core.WaitForExitWithoutReaping)
}

// Cancellation and natural exit share one group signal. Both must finish
// signalling before Wait releases the leader's process group ID.
func monitorExit(command *exec.Cmd, closeGroup func(), observe func(int) error) (func() error, func(bool)) {
	stopped := make(chan struct{})
	stop := sync.OnceFunc(func() {
		closeGroup()
		close(stopped)
	})
	wait := func() error {
		pid := command.Process.Pid
		if err := observe(pid); err != nil {
			slog.Warn("monitor exit watch failed, polling process state", "pid", pid, "error", err)
			pollMonitorExit(uint32(pid), stopped)
		}
		stop()
		return command.Wait()
	}
	return wait, func(bool) { stop() }
}

// A failed lookup cannot prove exit. Only a zombie or an explicit stop
// lets us proceed to reap without abandoning a running monitor's group.
func pollMonitorExit(pid uint32, stopped <-chan struct{}) {
	tick := time.NewTicker(workerStopPollInterval)
	defer tick.Stop()
	for {
		select {
		case <-stopped:
			return
		case <-tick.C:
			if entry, found, err := processTableLookup(pid); err == nil && found && entry.zombie {
				return
			}
		}
	}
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
