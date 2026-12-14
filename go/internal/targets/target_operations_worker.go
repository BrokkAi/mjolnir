package targets

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// WorkerStdinCommand runs a worker subcommand with its spec on stdin.
func (o Operations) WorkerStdinCommand(sessionID, binary, subcommand string, gzip bool) (core.CommandSpec, error) {
	if binary == "" || strings.ContainsAny(binary, `/\`) || strings.Contains(binary, "..") {
		return core.CommandSpec{}, fmt.Errorf("invalid worker binary name %s", core.RustDebugString(binary))
	}
	if windows, ok := WindowsTargetOf(o.locator); ok {
		root, err := core.WorkerRoot(o.locator, sessionID)
		if err != nil {
			return core.CommandSpec{}, err
		}
		if binary == "hel" {
			binary = "hel.exe"
		}
		executable := WindowsWorkerFile(root, binary)
		if windows.Local() {
			executable = filepath.Join(root, binary)
			return core.NewCommandSpec(executable, []string{"worker", subcommand, "--spec", "-"}), nil
		}
		return core.SSHWindowsDirectCommandInHome(core.SshTrafficClassBulk, windows.SSH, []string{executable, "worker", subcommand, "--spec", "-"}), nil
	}
	root, err := core.WorkerRoot(o.locator, sessionID)
	if err != nil {
		return core.CommandSpec{}, err
	}
	purpose := map[string]string{"suspend-preflight": "suspend preflight target", "resolve-suspend-blockers": "resolve suspend blockers target", "restore-checkpoint": "restore target checkpoint"}[subcommand]
	if purpose == "" {
		return core.CommandSpec{}, errors.New("unsupported worker stdin command")
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassBulk, o.locator, sessionID, []string{root + "/" + binary, "worker", subcommand, "--spec", "-"}, purpose)
	if err != nil {
		return core.CommandSpec{}, err
	}
	if gzip {
		command = command.GzipSSHStdin()
	}
	return command, nil
}

// DirectoryExists checks a target directory without installing a helper.
func (o Operations) DirectoryExists(executor core.CommandExecutor, sessionID, directory string) (bool, error) {
	if windows, ok := WindowsTargetOf(o.locator); ok {
		if windows.Local() {
			info, err := os.Stat(directory)
			if errors.Is(err, os.ErrNotExist) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			return info.IsDir(), nil
		}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, []string{"windows-probe", "--root", core.TextForSSH(core.SshHostOsWindows, directory), "--mode", "directory"})
		if err != nil {
			return false, err
		}
		if output.Status != 0 {
			return false, fmt.Errorf("probe directory: %s", output.Stderr)
		}
		switch strings.TrimSpace(string(output.Stdout)) {
		case "present":
			return true, nil
		case "absent":
			return false, nil
		default:
			return false, errors.New("invalid directory probe response")
		}
	}
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, []string{"test", "-d", directory}, "verify retained worker root")
	if err != nil {
		return false, err
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	if output.Status == 0 {
		return true, nil
	}
	if output.Status == 1 {
		return false, nil
	}
	return false, fmt.Errorf("verify retained worker root: status %d: %s", output.Status, output.Stderr)
}

// UploadWindowsFile streams a local file through the prepared worker helper.
func (o Operations) UploadWindowsFile(executor core.CommandExecutor, source, destination string) error {
	windows, ok := WindowsTargetOf(o.locator)
	if !ok || windows.Local() {
		return errors.New("remote Windows target required")
	}
	info, err := os.Stat(source)
	if err != nil {
		return fmt.Errorf("measure %s: %w", source, err)
	}
	runner, ok := o.stager.(interface {
		RunWindowsStoreOperationWithInputFile(core.CommandExecutor, *core.TargetsTargetLocator, []string, string) (core.CommandOutput, error)
	})
	if !ok {
		return ErrWindowsHelperUnavailable
	}
	args := []string{"write-private-file", "--path", core.TextForSSH(core.SshHostOsWindows, destination), "--size", strconv.FormatInt(info.Size(), 10)}
	output, err := runner.RunWindowsStoreOperationWithInputFile(executor, o.locator, args, source)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return fmt.Errorf("upload checkpoint: status %d: %s", output.Status, output.Stderr)
	}
	return nil
}

// WindowsCheckoutGit runs Git through the pinned Windows helper's encoded request.
func (o Operations) WindowsCheckoutGit(executor core.CommandExecutor, args []string, purpose string) (core.CommandOutput, error) {
	windows, ok := WindowsTargetOf(o.locator)
	if !ok {
		return core.CommandOutput{}, errors.New("Windows target required")
	}
	if windows.Local() {
		command := core.NewCommandSpec("git", args).WithPurpose(purpose)
		return executor.Execute(&command)
	}
	encoded, err := core.EncodeWindowsGitRequest(core.WindowsGitRequest{Args: args})
	if err != nil {
		return core.CommandOutput{}, err
	}
	return o.stager.RunWindowsStoreOperation(executor, o.locator, []string{"windows-git", "--request", encoded})
}

// WorkerBuildIDCommand identifies the installed worker's preflight protocol.
func (o Operations) WorkerBuildIDCommand(sessionID string) (core.CommandSpec, error) {
	root, err := core.WorkerRoot(o.locator, sessionID)
	if err != nil {
		return core.CommandSpec{}, err
	}
	const purpose = "identify worker preflight protocol"
	if windows, ok := WindowsTargetOf(o.locator); ok {
		return windows.WorkerCommand(core.SshTrafficClassControl, root, []string{"build-id"}).WithPurpose(purpose), nil
	}
	return core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, []string{root + "/hel", "worker", "build-id"}, purpose)
}
