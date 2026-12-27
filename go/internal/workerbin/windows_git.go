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
		probe, err := core.RunWithInput(exec.Command("git", "-C", path, "rev-parse", "--git-dir"), nil)
		if err != nil {
			return reportMainError(err)
		}
		if !probe.Status.Success() {
			if _, err := os.Stderr.Write(probe.Stderr); err != nil {
				return reportMainError(err)
			}
			return probe.Status.ExitCode()
		}
		request.Args = []string{"-C", path, "rev-parse", "--verify", "HEAD"}
	}
	command := exec.Command("git", request.Args...)
	if request.SkipWhenEnvSet != "" {
		if err := core.ValidateInheritedEnvironmentName(request.SkipWhenEnvSet); err != nil {
			return reportMainError(err)
		}
		if _, set := os.LookupEnv(request.SkipWhenEnvSet); set {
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
	state, err := core.RunInherited(command)
	if err != nil {
		return reportMainError(err)
	}
	return state.ExitCode()
}
