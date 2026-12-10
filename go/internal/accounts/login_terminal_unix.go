//go:build unix

// Port of the Unix parts of mj-accounts/src/login_terminal.rs.

package accounts

import (
	"errors"
	"log/slog"
	"os/exec"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// loginConsoleClosesOnExit: only ConPTY needs its console closed when the
// root exits.
const loginConsoleClosesOnExit = false

// startLoginTerminal starts command on a pseudo-terminal, as portable-pty's
// spawn_command does.
func startLoginTerminal(command *exec.Cmd, cols, rows uint16) (loginPty, *loginProcess, error) {
	pty, err := core.StartOnPTY(command, cols, rows)
	if err != nil {
		return nil, nil, err
	}
	return pty, &loginProcess{child: command, armed: true}, nil
}

func loginReadEnded(err error) bool {
	return core.PTYReadEnded(err)
}

func loginKillGroup(pid int) {
	core.TerminateProcessGroup(pid, syscall.SIGKILL)
}

func loginHangup(pid int) {
	// Reader/writer duplicates keep the master open, so explicitly wake the
	// root's cleanup owner before waiting for its exit.
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		slog.Debug("hang up login root", "error", err)
	}
}

// loginAbandonedCleanup waits for an abandoned root's exit without reaping
// it, then kills what it left in its group.
func loginAbandonedCleanup(pid int) {
	if err := core.WaitForExitWithoutReaping(pid); err != nil {
		slog.Warn("observe abandoned login cleanup", "error", err)
	}
	core.TerminateProcessGroup(pid, syscall.SIGKILL)
}

// loginWaitChild reaps the root and reports its exit code as portable-pty
// does: a root killed by a signal exited with 1.
func loginWaitChild(child *exec.Cmd) (uint32, error) {
	state, err := child.Process.Wait()
	if err != nil {
		return 0, err
	}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 1, nil
	}
	return uint32(state.ExitCode()), nil
}

// observeExit observes the root's exit without reaping it: the process id
// remains reserved until the terminal owner has signaled the group and
// drained the PTY.
func observeExit(process *loginProcess) (*core.JoinHandle[error], error) {
	if process.child == nil || process.child.Process == nil {
		return nil, errors.New("login child has no process id")
	}
	pid := process.child.Process.Pid
	return core.SpawnBlocking(func() error { return core.WaitForExitWithoutReaping(pid) }), nil
}
