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
	WindowsGit func(core.CommandExecutor, *core.SshTarget, *core.CommandSpec, string) (core.CommandOutput, error)
}

func (e *RemoteGitExecutor) windowsHost() bool {
	_, ok := WindowsTargetOf(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &e.SSH})
	return ok
}

func (e *RemoteGitExecutor) remote(command *core.CommandSpec, sshRead bool) (core.CommandSpec, error) {
	if command.ClearEnv {
		return core.CommandSpec{}, fmt.Errorf("cannot clear the remote Git environment")
	}
	var arguments []string
	if sshRead {
		arguments = []string{"sh", "-c", `[ -n "${GIT_SSH_COMMAND+set}${GIT_SSH+set}" ] && exit 0; exec "$@"`, "mj-ssh-command-read"}
	}
	arguments = append(arguments, "env")
	for _, key := range command.EnvRemove {
		if err := core.ValidateInheritedEnvironmentName(key); err != nil {
			return core.CommandSpec{}, err
		}
		arguments = append(arguments, "-u", key)
	}
	for _, key := range slices.Sorted(maps.Keys(command.Env)) {
		if err := core.ValidateInheritedEnvironmentName(key); err != nil {
			return core.CommandSpec{}, err
		}
		if !slices.Contains(command.EnvRemove, key) {
			arguments = append(arguments, key+"="+command.Env[key])
		}
	}
	arguments = append(arguments, command.Program)
	arguments = append(arguments, command.Args...)
	return core.SSHCommand(core.SshTrafficClassControl, &e.SSH, arguments).Wrapping(command), nil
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
	remote, err := e.remote(command, false)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return core.ExecuteCommandToFile(e.Executor, &remote, output)
}

// ExecuteSSHCommandRead is core.RemoteHostGitExecutor's read: on a POSIX
// host one SSH command, in which sh answers 0 when the host sets
// GIT_SSH_COMMAND or GIT_SSH and otherwise execs the read under `env -u`; on Windows one
// helper request whose SkipWhenEnvSet does the same.
func (e *RemoteGitExecutor) ExecuteSSHCommandRead(command *core.CommandSpec) (core.CommandOutput, error) {
	if e.windowsHost() {
		return e.executeWindows(e.Executor, command, "GIT_SSH_COMMAND")
	}
	remote, err := e.remote(command, true)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return e.Executor.Execute(&remote)
}

func (e *RemoteGitExecutor) PauseDeadline() *core.DeadlinePause {
	return e.Executor.PauseDeadline()
}

func (e *RemoteGitExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.Executor.CancellationRequestedWithoutDeadline()
}

func (e *RemoteGitExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	if e.windowsHost() {
		return e.executeWindows(e.Executor, command, "")
	}
	remote, err := e.remote(command, false)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return e.Executor.Execute(&remote)
}

func (e *RemoteGitExecutor) executeWindows(executor core.CommandExecutor, command *core.CommandSpec, skipWhenEnvSet string) (core.CommandOutput, error) {
	if command.ClearEnv {
		return core.CommandOutput{}, fmt.Errorf("cannot clear the remote Git environment")
	}
	if e.WindowsGit == nil {
		return core.CommandOutput{}, fmt.Errorf("Windows Git runner is unavailable")
	}
	if command.IsShutdownOnly() {
		executor = core.NewShutdownOnly(executor)
	}
	return e.WindowsGit(executor, &e.SSH, command, skipWhenEnvSet)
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
		return e.executeWindows(executor, command, "")
	}
	remote, err := e.remote(command, false)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return e.Executor.ExecuteWithoutDeadline(&remote)
}

// ExecuteWithStdin streams input to Git on a POSIX host. The Windows helper
// takes its request as an argument and has no input stream.
func (e *RemoteGitExecutor) ExecuteWithStdin(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if e.windowsHost() {
		return e.CommandExecutorDefaults.ExecuteWithStdin(command, input)
	}
	remote, err := e.remote(command, false)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return e.Executor.ExecuteWithStdin(&remote, input)
}

func (e *RemoteGitExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	if e.windowsHost() {
		return e.CommandExecutorDefaults.ExecuteWithStdin(command, input)
	}
	remote, err := e.remote(command, false)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return e.Executor.ExecuteWithStdinWithoutDeadline(&remote, input)
}

func (e *RemoteGitExecutor) CancellationRequested() bool {
	return e.Executor.CancellationRequested()
}

func (e *RemoteGitExecutor) ShutdownInterrupted() bool {
	return e.Executor.ShutdownInterrupted()
}

func (e *RemoteGitExecutor) HoldsUpgradeAdmission() bool {
	return e.Executor.HoldsUpgradeAdmission()
}
