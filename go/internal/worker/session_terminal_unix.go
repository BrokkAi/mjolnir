// The worker runs on Linux, macOS and Windows; this is the first two.

//go:build linux || darwin

package worker

import (
	"log/slog"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sessionTerminalShell enters the directory it is given and replaces itself
// with a login shell: the account's own when the target names one, as a
// container often does not.
const sessionTerminalShell = `cd -- "$1" 2>/dev/null || echo "mj: cannot enter $1; staying in $PWD" >&2
if [ -n "${SHELL:-}" ] && [ -x "$SHELL" ]; then exec "$SHELL" -l; fi
if command -v bash >/dev/null 2>&1; then exec bash -l; fi
exec sh -l`

// sessionTerminalCommand is the shell of a session that works in cwd. It is
// the person's own shell, so it starts from this worker's environment and
// its login files, not from the harness's session environment, which is
// rebuilt with each harness start and carries the profile's credentials.
func sessionTerminalCommand(cwd string) (*exec.Cmd, error) {
	command := exec.Command("sh", "-c", sessionTerminalShell, "mj-terminal", cwd)
	command.Env = append(os.Environ(), "TERM="+SessionTerminalType)
	return command, nil
}

// sessionTerminalHangUp sends the shell what a closed terminal window sends
// it, which a shell passes on to its jobs, and answers what kills the ones
// that stay. The shell's process tree is read first, while its jobs are still
// its children: a job runs in a process group of its own, and one that
// outlives the shell is adopted by another process, so afterwards nothing
// would say it belonged to this terminal.
func sessionTerminalHangUp(command *exec.Cmd) (killRest func()) {
	pid := command.Process.Pid
	var tree *stopTree
	if table, err := processTableList(); err != nil {
		slog.Warn("list the session terminal's processes", "error", err)
	} else {
		snapshot := stopTreeSnapshot(table, uint32(pid))
		tree = &snapshot
	}
	if err := syscall.Kill(pid, syscall.SIGHUP); err != nil {
		slog.Debug("hang up the session terminal's shell", "error", err)
	}
	return func() {
		if tree == nil {
			sessionTerminalKill(command)
			return
		}
		table, err := processTableList()
		if err != nil {
			slog.Warn("list the session terminal's processes", "error", err)
			sessionTerminalKill(command)
			return
		}
		// Only members that are still the same processes, and what descends
		// from them now.
		left := tree.refreshed(table)
		var failures []string
		stopSignalTree(&left, syscall.SIGKILL, uint32(syscall.Getpgrp()), &failures)
		if len(failures) > 0 {
			slog.Debug("kill the session terminal's processes", "errors", failures)
		}
	}
}

// sessionTerminalKill kills whatever is left in the shell's process group.
// The shell leads its own session, so its pid names the group.
func sessionTerminalKill(command *exec.Cmd) {
	core.TerminateProcessGroup(command.Process.Pid, syscall.SIGKILL)
}

// sessionTerminalExit is a shell that has exited, reaped or not.
type sessionTerminalExit struct {
	command *exec.Cmd
	// state is set when observing the exit had to reap.
	state *os.ProcessState
}

// awaitSessionTerminalExit waits for the shell to exit and leaves it
// unreaped, so its process id still names its group for sessionTerminalKill.
// A Unix without waitid cannot observe an exit without reaping; there the
// exit is reaped at once.
func awaitSessionTerminalExit(command *exec.Cmd) *sessionTerminalExit {
	if err := core.WaitForExitWithoutReaping(command.Process.Pid); err == nil {
		return &sessionTerminalExit{command: command}
	}
	state, err := command.Process.Wait()
	if err != nil {
		slog.Warn("reap the session terminal's shell", "error", err)
	}
	return &sessionTerminalExit{command: command, state: state}
}

// reap reports the shell's exit code; a shell killed by a signal reports 128
// plus the signal, as a shell does of a child.
func (e *sessionTerminalExit) reap() uint32 {
	state := e.state
	if state == nil {
		reaped, err := e.command.Process.Wait()
		if err != nil {
			slog.Warn("reap the session terminal's shell", "error", err)
			return 1
		}
		state = reaped
	}
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + uint32(status.Signal())
	}
	return uint32(state.ExitCode())
}

// sessionTerminalFinishOutput lets the last output arrive after the shell
// has exited, then closes the terminal. read ends by itself once no process
// holds the terminal. A job that outlived the shell can hold it open, as a
// `nohup` job outlives a closed terminal window; it gets the bound a `!`
// command's leftovers get, and then the terminal is closed without waiting
// for the read, which ends when that job does.
func sessionTerminalFinishOutput(pty core.PTY, read <-chan struct{}) {
	select {
	case <-read:
	case <-time.After(userShellDrainTimeout):
	}
	_ = pty.Close()
}
