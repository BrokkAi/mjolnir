// Port of mj-targets/src/targets/remote_git.rs.

package targets

import (
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RemoteGitExecutor reuses the same Git configuration resolver on a remote
// bare host.
type RemoteGitExecutor struct {
	core.CommandExecutorDefaults
	Executor core.CommandExecutor
	SSH      core.SshTarget
}

// windowsGitCommand is a Git command on a Windows host. `cmd.exe` expands `%`
// even inside double quotes (Git formats such as `--format=%(objectname)`
// contain it) and cannot carry a `"`, so a command with either, or an
// environment override, runs through PowerShell, which starts Git with the
// arguments as written; every other command runs directly. Both leave Git's
// stdout bytes unchanged.
func windowsGitCommand(ssh *core.SshTarget, command *core.CommandSpec) core.CommandSpec {
	argv := append([]string{command.Program}, command.Args...)
	if len(command.Env) == 0 && !slices.ContainsFunc(argv, func(argument string) bool {
		return strings.ContainsAny(argument, `%"`)
	}) {
		return core.SSHWindowsDirectCommand(core.SshTrafficClassControl, ssh, argv)
	}
	script, err := func() (string, error) {
		var script strings.Builder
		for _, name := range slices.Sorted(maps.Keys(command.Env)) {
			if err := core.ValidateInheritedEnvironmentName(name); err != nil {
				return "", err
			}
			literal, err := core.PowershellLiteral(command.Env[name])
			if err != nil {
				return "", err
			}
			script.WriteString("$env:" + name + " = " + literal + "; ")
		}
		call, err := core.PowershellNativeCall(command.Program, command.Args)
		if err != nil {
			return "", err
		}
		script.WriteString(call)
		return script.String(), nil
	}()
	return core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, script, err)
}

func (e *RemoteGitExecutor) remote(command *core.CommandSpec) core.CommandSpec {
	if e.SSH.Os.IsWindows() {
		remote := windowsGitCommand(&e.SSH, command).WithPurpose(command.Purpose)
		if command.IsShutdownOnly() {
			return remote.ShutdownOnly()
		}
		return remote
	}
	arguments := []string{"env"}
	for _, key := range slices.Sorted(maps.Keys(command.Env)) {
		arguments = append(arguments, key+"="+command.Env[key])
	}
	arguments = append(arguments, command.Program)
	arguments = append(arguments, command.Args...)
	remote := core.SSHCommand(core.SshTrafficClassControl, &e.SSH, arguments).WithPurpose(command.Purpose)
	if command.IsShutdownOnly() {
		return remote.ShutdownOnly()
	}
	return remote
}

func (e *RemoteGitExecutor) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	remote := e.remote(command)
	return core.ExecuteCommandToFile(e.Executor, &remote, output)
}

func (e *RemoteGitExecutor) PauseDeadline() *core.DeadlinePause {
	return e.Executor.PauseDeadline()
}

func (e *RemoteGitExecutor) CancellationRequestedWithoutDeadline() bool {
	return e.Executor.CancellationRequestedWithoutDeadline()
}

func (e *RemoteGitExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	remote := e.remote(command)
	return e.Executor.Execute(&remote)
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
	remote := e.remote(command)
	return e.Executor.ExecuteWithoutDeadline(&remote)
}

func (e *RemoteGitExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	// Like ExecuteWithStdin, streamed input is not supported here.
	return e.ExecuteWithStdin(command, input)
}

func (e *RemoteGitExecutor) CancellationRequested() bool {
	return e.Executor.CancellationRequested()
}

func (e *RemoteGitExecutor) ShutdownInterrupted() bool {
	return e.Executor.ShutdownInterrupted()
}
