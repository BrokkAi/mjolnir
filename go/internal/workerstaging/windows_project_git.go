package workerstaging

import (
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func windowsProjectLocator(ssh *core.SshTarget) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
}

// ProjectGitExecutor uses the pinned, already-published helper on Windows.
func ProjectGitExecutor(executor core.CommandExecutor, ssh *core.SshTarget) *targets.RemoteGitExecutor {
	return &targets.RemoteGitExecutor{Executor: executor, SSH: *ssh, WindowsGit: func(executor core.CommandExecutor, ssh *core.SshTarget, command *core.CommandSpec) (core.CommandOutput, error) {
		if command.Program != "git" && command.Program != "git.exe" {
			return core.CommandOutput{}, fmt.Errorf("expected Git command, got %q", command.Program)
		}
		return runWindowsProjectGit(executor, ssh, core.WindowsGitRequest{Args: command.Args, Env: command.Env})
	}}
}

func runWindowsProjectGit(executor core.CommandExecutor, ssh *core.SshTarget, request core.WindowsGitRequest) (core.CommandOutput, error) {
	encoded, err := core.EncodeWindowsGitRequest(request)
	if err != nil {
		return core.CommandOutput{}, err
	}
	return RunWindowsWorkerOperationForRecovery(executor, windowsProjectLocator(ssh), []string{"windows-git", "--request", encoded})
}

// ValidateBareProjectDirectory performs the same validation on either SSH host.
func ValidateBareProjectDirectory(ssh *core.SshTarget, path string, executor core.CommandExecutor) error {
	locator := windowsProjectLocator(ssh)
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() {
		if err := core.ValidateBareProjectPath(ssh.Os, path); err != nil {
			return err
		}
		result, err := runWindowsProjectGit(executor, ssh, core.WindowsGitRequest{ValidateProject: path})
		if err != nil {
			return err
		}
		return core.ValidateBareProjectOutput(ssh, path, result)
	}
	return core.ValidateBareProjectDirectory(ssh, path, executor)
}

// PrepareProjectHost makes the host helper available before admission.
func PrepareProjectHost(executor core.CommandExecutor, locator *core.TargetsTargetLocator) error {
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() {
		return PrepareWindowsCleanupWorker(executor, locator)
	}
	return nil
}

// PrepareProjectTemplate prepares an SSH host if project Git needs its helper.
func PrepareProjectTemplate(executor core.CommandExecutor, template core.TargetTemplate) error {
	sshTemplate, ok := template.(core.TargetTemplateSshBare)
	if !ok {
		return nil
	}
	ssh := core.SshTargetFromSshConnection(&sshTemplate.SSH)
	return PrepareProjectHost(executor, windowsProjectLocator(&ssh))
}

// WithPreparedProject prepares outside the caller's validation deadline and
// retries once if collection removes the helper before the read begins.
func WithPreparedProject[T any](executor core.CommandExecutor, template core.TargetTemplate, validate func() (T, error)) (T, error) {
	for attempt := 0; ; attempt++ {
		untimed := core.NewWithoutDeadline(executor)
		err := PrepareProjectTemplate(untimed, template)
		untimed.End()
		if err != nil {
			var zero T
			return zero, err
		}
		result, err := validate()
		if attempt != 0 || !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
			return result, err
		}
	}
}
