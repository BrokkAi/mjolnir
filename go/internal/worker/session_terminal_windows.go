//go:build windows

package worker

import (
	"log/slog"
	"os"
	"os/exec"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sessionTerminalCommand is PowerShell in cwd: Windows has no POSIX shell.
func sessionTerminalCommand(cwd string) (*exec.Cmd, error) {
	words, err := core.WindowsTerminalShell(cwd)
	if err != nil {
		return nil, err
	}
	command := exec.Command(words[0], words[1:]...)
	command.Env = os.Environ()
	return command, nil
}

// sessionTerminalHangUp has no hangup to send on Windows; the shell is ended
// by what it answers.
func sessionTerminalHangUp(command *exec.Cmd) (killRest func()) {
	return func() { sessionTerminalKill(command) }
}

// sessionTerminalKill ends the shell. Its children are in this worker's job
// object and go when the worker does.
func sessionTerminalKill(command *exec.Cmd) {
	if err := command.Process.Kill(); err != nil {
		slog.Debug("kill the session terminal's shell", "error", err)
	}
}

// sessionTerminalExit is a shell that has exited and been reaped.
type sessionTerminalExit struct {
	state *os.ProcessState
}

// awaitSessionTerminalExit waits for the shell to exit. Windows has no
// process group whose id a reaped shell would free.
func awaitSessionTerminalExit(command *exec.Cmd) *sessionTerminalExit {
	state, err := command.Process.Wait()
	if err != nil {
		slog.Warn("reap the session terminal's shell", "error", err)
	}
	return &sessionTerminalExit{state: state}
}

func (e *sessionTerminalExit) reap() uint32 {
	if e.state == nil {
		return 1
	}
	return uint32(e.state.ExitCode())
}

// sessionTerminalFinishOutput closes the console, which is what ends its
// output: ConPTY flushes a last frame while it closes, and closing can wait
// for that frame to be read, so the read goes on beside it.
func sessionTerminalFinishOutput(pty core.PTY, read <-chan struct{}) {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_ = pty.Close()
	}()
	<-read
	<-closed
}
