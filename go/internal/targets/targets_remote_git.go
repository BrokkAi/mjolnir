// Port of mj-targets/src/targets/remote_git.rs.

package targets

import (
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RemoteGitExecutor reuses the same Git configuration resolver on a remote
// bare host.
type RemoteGitExecutor struct {
	core.CommandExecutorDefaults
	Executor   core.CommandExecutor
	SSH        core.SshTarget
	WindowsGit func(core.CommandExecutor, *core.SshTarget, *core.CommandSpec) (core.CommandOutput, error)
}

func (e *RemoteGitExecutor) windowsHost() bool {
	_, ok := WindowsTargetOf(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &e.SSH})
	return ok
}

func (e *RemoteGitExecutor) remote(command *core.CommandSpec) core.CommandSpec {

	arguments := []string{"env"}
	for _, key := range slices.Sorted(maps.Keys(command.Env)) {
		arguments = append(arguments, key+"="+command.Env[key])
	}
	arguments = append(arguments, command.Program)
	arguments = append(arguments, command.Args...)
	return core.SSHCommand(core.SshTrafficClassControl, &e.SSH, arguments).Wrapping(command)
}

func (e *RemoteGitExecutor) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	if e.windowsHost() {
		result, err := e.Execute(command)
		if err != nil {
			return result, err
		}
		if err := output.Truncate(0); err != nil {
			return result, err
		}
		if _, err := output.Seek(0, io.SeekStart); err != nil {
			return result, err
		}
		if _, err := output.Write(result.Stdout); err != nil {
			return result, err
		}
		result.Stdout = nil
		return result, nil
	}
	remote := e.remote(command)
	return core.ExecuteCommandToFile(e.Executor, &remote, output)
}

// RunsGitOnRemoteHost is always true: Git runs on e.SSH, over SSH or through
// its Windows helper.
func (e *RemoteGitExecutor) RunsGitOnRemoteHost() bool { return true }

func (e *RemoteGitExecutor) PauseDeadline() *core.DeadlinePause {
	return e.Executor.PauseDeadline()
}

func (e *RemoteGitExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.Executor.CancellationRequestedWithoutDeadline()
}

func (e *RemoteGitExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if e.windowsHost() {
		return e.executeWindows(e.Executor, command)
	}
	remote := e.remote(command)
	return e.Executor.Execute(&remote)
}

func (e *RemoteGitExecutor) executeWindows(executor core.CommandExecutor, command *core.CommandSpec) (core.CommandOutput, error) {
	if e.WindowsGit == nil {
		return core.CommandOutput{}, fmt.Errorf("Windows Git runner is unavailable")
	}
	if command.IsShutdownOnly() {
		executor = core.NewShutdownOnly(executor)
	}
	return e.WindowsGit(executor, &e.SSH, command)
}

// ExecuteCleanup is the Rust trait default: Execute.
func (e *RemoteGitExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.Execute(command)
}

// ExecuteCleanupWithTimeout is the Rust trait default: ExecuteCleanup.
func (e *RemoteGitExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return e.ExecuteCleanup(command)
}

func (e *RemoteGitExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	if e.windowsHost() {
		executor := core.NewWithoutDeadline(e.Executor)
		defer executor.End()
		return e.executeWindows(executor, command)
	}
	remote := e.remote(command)
	return e.Executor.ExecuteWithoutDeadline(&remote)
}

// ExecuteWithStdin streams input to Git on a POSIX host. The Windows helper
// takes its request as an argument and has no input stream.
func (e *RemoteGitExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if e.windowsHost() {
		return e.CommandExecutorDefaults.ExecuteWithStdin(command, input)
	}
	remote := e.remote(command)
	return e.Executor.ExecuteWithStdin(&remote, input)
}

func (e *RemoteGitExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if e.windowsHost() {
		return e.CommandExecutorDefaults.ExecuteWithStdin(command, input)
	}
	remote := e.remote(command)
	return e.Executor.ExecuteWithStdinWithoutDeadline(&remote, input)
}

func (e *RemoteGitExecutor) CancellationRequested() bool {
	return e.Executor.CancellationRequested()
}

func (e *RemoteGitExecutor) ShutdownInterrupted() bool {
	return e.Executor.ShutdownInterrupted()
}
