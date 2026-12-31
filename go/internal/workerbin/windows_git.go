package workerbin

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// runGit decodes data carried as one cmd-safe argument and runs Git directly.
func runGit(encoded string) int {
	request, err := core.DecodeWindowsGitRequest(encoded)
	if err != nil {
		return reportMainError(err)
	}
	if request.ValidateProject != "" {
		path := request.ValidateProject
		info, err := os.Stat(path)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return reportMainError(err)
			}
			fmt.Fprintln(os.Stderr, core.WindowsGitMissingDirectorySentinel)
			return core.WindowsGitMissingDirectoryStatus
		}
		if !info.IsDir() {
			fmt.Fprintln(os.Stderr, core.WindowsGitMissingDirectorySentinel)
			return core.WindowsGitMissingDirectoryStatus
		}
		// --show-toplevel refuses a repository without a work tree, as
		// the POSIX host's script does; LC_ALL=C keeps Git's words readable.
		probe := exec.Command("git", "-C", path, "rev-parse", "--show-toplevel")
		probe.Env = append(os.Environ(), "LC_ALL=C")
		result, err := core.RunWithInput(probe, nil)
		if err != nil {
			return reportMainError(err)
		}
		if !result.Status.Success() {
			if _, err := os.Stderr.Write(result.Stderr); err != nil {
				return reportMainError(err)
			}
			return result.Status.ExitCode()
		}
		request.Args = []string{"-C", path, "rev-parse", "--verify", "HEAD"}
	}
	command := exec.Command("git", request.Args...)
	if request.SkipWhenEnvSet != "" {
		if err := core.ValidateInheritedEnvironmentName(request.SkipWhenEnvSet); err != nil {
			return reportMainError(err)
		}
		// The SSH config read names GIT_SSH_COMMAND on the wire. Git can
		// also inherit an executable through GIT_SSH.
		if _, set := os.LookupEnv(request.SkipWhenEnvSet); set || (request.SkipWhenEnvSet == "GIT_SSH_COMMAND" && core.GitSSHEnvironmentSet()) {
			return 0
		}
	}
	for name := range request.Env {
		if err := core.ValidateInheritedEnvironmentName(name); err != nil {
			return reportMainError(err)
		}
	}
	for _, name := range request.EnvRemove {
		if err := core.ValidateInheritedEnvironmentName(name); err != nil {
			return reportMainError(err)
		}
	}
	command.Env = core.ChildEnvironmentForTarget(os.Environ(), request.Env, request.EnvRemove, core.ThisMachineOS())
	state, err := core.RunInteractive(command)
	if err != nil {
		return reportMainError(err)
	}
	return state.ExitCode()
}
