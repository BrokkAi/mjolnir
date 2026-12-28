package workerstaging

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// ErrWindowsProjectHelperNotPublished is a confirmed absent host helper; it
// excludes an unavailable local pin and SSH transport failures.
var ErrWindowsProjectHelperNotPublished = errors.New("Windows project helper is not published")

func windowsProjectLocator(ssh *core.SshTarget) *core.TargetsTargetLocator {
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: ssh}
}

// ProjectGit keeps one pinned runner for a project inspection.
type ProjectGit struct {
	executor  core.CommandExecutor
	ssh       *core.SshTarget
	once      sync.Once
	runner    *WindowsStoreRunner
	runnerErr error
}

func NewProjectGit(executor core.CommandExecutor, ssh *core.SshTarget) *ProjectGit {
	return &ProjectGit{executor: executor, ssh: ssh}
}

// ProjectGitExecutor uses one pinned, already-published helper per inspection.
func ProjectGitExecutor(executor core.CommandExecutor, ssh *core.SshTarget) *targets.RemoteGitExecutor {
	return NewProjectGit(executor, ssh).Executor()
}

func (p *ProjectGit) Executor() *targets.RemoteGitExecutor {
	return &targets.RemoteGitExecutor{Executor: p.executor, SSH: *p.ssh, WindowsGit: func(executor core.CommandExecutor, _ *core.SshTarget, command *core.CommandSpec, skipWhenEnvSet string) (core.CommandOutput, error) {
		if command.Program != "git" && command.Program != "git.exe" {
			return core.CommandOutput{}, fmt.Errorf("expected Git command, got %q", command.Program)
		}
		return p.run(executor, command, windowsGitRequest(command, skipWhenEnvSet))
	}}
}

func windowsGitRequest(command *core.CommandSpec, skipWhenEnvSet string) core.WindowsGitRequest {
	return core.WindowsGitRequest{Args: command.Args, Env: command.Env, EnvRemove: command.EnvRemove, SkipWhenEnvSet: skipWhenEnvSet}
}

func (p *ProjectGit) run(executor core.CommandExecutor, inner *core.CommandSpec, request core.WindowsGitRequest) (core.CommandOutput, error) {
	encoded, err := core.EncodeWindowsGitRequest(request)
	if err != nil {
		return core.CommandOutput{}, err
	}
	p.once.Do(func() {
		p.runner, p.runnerErr = NewPinnedWindowsStoreRunnerReadOnly(executor, windowsProjectLocator(p.ssh))
	})
	if p.runnerErr != nil {
		return core.CommandOutput{}, p.runnerErr
	}
	copy := *p.runner
	copy.executor = executor
	output, err := copy.runWithInput([]string{"windows-git", "--request", encoded}, false, true, "", inner)
	if errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		return output, fmt.Errorf("%w: %w", ErrWindowsProjectHelperNotPublished, err)
	}
	return output, err
}

// Validate performs project validation using the same runner as Git discovery.
func (p *ProjectGit) Validate(path string) error {
	if windows, ok := targets.WindowsTargetOf(windowsProjectLocator(p.ssh)); ok && !windows.Local() {
		if err := core.ValidateBareProjectPath(p.ssh.Os, path); err != nil {
			return err
		}
		result, err := p.run(p.executor, nil, core.WindowsGitRequest{ValidateProject: path})
		if err != nil {
			return err
		}
		return core.ValidateBareProjectOutput(p.ssh, path, result)
	}
	return core.ValidateBareProjectDirectory(p.ssh, path, p.executor)
}

// ValidateBareProjectDirectory performs the same validation on either SSH host.
func ValidateBareProjectDirectory(ssh *core.SshTarget, path string, executor core.CommandExecutor) error {
	return NewProjectGit(executor, ssh).Validate(path)
}

// PrepareProjectHost makes the host helper available before admission.
func PrepareProjectHost(executor core.CommandExecutor, locator *core.TargetsTargetLocator) error {
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() {
		return PrepareWindowsCleanupWorker(context.Background(), executor, locator)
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

// WithPreparedProject validates read-only first. Only a confirmed absent host
// helper triggers preparation outside the validation deadline and one retry.
func WithPreparedProject[T any](executor core.CommandExecutor, template core.TargetTemplate, validate func() (T, error)) (T, error) {
	result, err := validate()
	if !errors.Is(err, ErrWindowsProjectHelperNotPublished) {
		return result, err
	}
	untimed := core.NewWithoutDeadline(executor)
	err = PrepareProjectTemplate(untimed, template)
	untimed.End()
	if err != nil {
		var zero T
		return zero, err
	}
	return validate()
}

// RunWindowsSessionGit runs Git on an SSH Windows host through the session's
// own installed worker. Unlike the daemon's pinned helper, that worker is
// there for as long as the session is, including after a daemon upgrade, and
// needs no command to find out which build the host takes.
func RunWindowsSessionGit(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, git *core.CommandSpec) (core.CommandOutput, error) {
	ssh := WindowsHost(locator)
	if ssh == nil {
		return core.CommandOutput{}, errors.New("Windows host required")
	}
	root, err := core.WorkerRoot(locator, sessionID)
	if err != nil {
		return core.CommandOutput{}, err
	}
	encoded, err := core.EncodeWindowsGitRequest(windowsGitRequest(git, ""))
	if err != nil {
		return core.CommandOutput{}, err
	}
	command := targets.WindowsWorkerCommand(core.SshTrafficClassControl, ssh, root,
		[]string{"--hel-run", "windows-git", "--request", encoded}).WithPurpose(git.Purpose)
	return runWindowsStoreOperation(false, func() (core.CommandOutput, error) {
		output, err := executor.Execute(&command)
		if err == nil && windowsStoreDidNotStart(output) {
			err = fmt.Errorf("the session's worker did not start on this Windows computer; it may not be installed yet: %s", bytes.TrimSpace(output.Stderr))
		}
		return output, err
	}, func() error { return errors.New("the session's worker did not start") })
}
