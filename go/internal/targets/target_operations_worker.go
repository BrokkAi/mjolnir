package targets

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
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
	purpose := map[string]string{"suspend-preflight": "suspend preflight target", "resolve-suspend-blockers": "resolve suspend blockers target", "restore-checkpoint": "restore target checkpoint", "restore-keep-s3": "restore keep files"}[subcommand]
	if purpose == "" {
		return core.CommandSpec{}, errors.New("unsupported worker stdin command")
	}
	// The worker passes the locale to the Git that restores a workspace.
	command, err := core.CommandOnLocator(core.SshTrafficClassBulk, o.locator, sessionID, core.InEnglishAt(o.locator, []string{root + "/" + binary, "worker", subcommand, "--spec", "-"}), purpose)
	if err != nil {
		return core.CommandSpec{}, err
	}
	if gzip {
		command = command.GzipSSHStdin()
	}
	return command, nil
}

// ListWindowsWorkerOwnershipMarkers lists ownership.json markers under a
// Windows target's workers root through the pinned read-only helper.
func (o Operations) ListWindowsWorkerOwnershipMarkers(executor core.CommandExecutor, workersRoot string) ([]string, error) {
	windows, ok := WindowsTargetOf(o.locator)
	if !ok {
		return nil, errors.New("listing worker ownership markers requires a Windows target")
	}
	if windows.Local() {
		return core.WorkerOwnershipMarkers(workersRoot)
	}
	output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, []string{
		"windows-probe", "--root", core.TextForSSH(core.SshHostOsWindows, workersRoot), "--mode", "recovery-markers",
	})
	if err != nil {
		return nil, fmt.Errorf("list worker ownership markers on %v: %w", windows.SSH.Destination, err)
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("list worker ownership markers failed (status %d): %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	text, err := utf8String(output.Stdout)
	if err != nil {
		return nil, fmt.Errorf("the worker ownership marker list is not UTF-8: %w", err)
	}
	markers := []string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			markers = append(markers, line)
		}
	}
	return markers, nil
}

// ReadWindowsWorkerOwnership reads a worker root's ownership.json, followed by
// its peer.json when there is one, through the pinned read-only helper.
func (o Operations) ReadWindowsWorkerOwnership(executor core.CommandExecutor, workerRoot string) ([]byte, error) {
	windows, ok := WindowsTargetOf(o.locator)
	if !ok {
		return nil, errors.New("reading worker ownership requires a Windows target")
	}
	if windows.Local() {
		return core.WorkerRecoveryRecords(workerRoot)
	}
	output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, []string{
		"windows-probe", "--root", core.TextForSSH(core.SshHostOsWindows, workerRoot), "--mode", "ownership",
	})
	if err != nil {
		return nil, fmt.Errorf("read worker ownership on %v: %w", windows.SSH.Destination, err)
	}
	if output.Status != 0 {
		return nil, fmt.Errorf("read worker ownership failed (status %d): %s", output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	return output.Stdout, nil
}

// WindowsDirectoryExists checks a directory on a Windows target. A POSIX
// target's directory is checked by workerstaging.DirectoryAvailable,
// whose probe tells an answer from a command that did not run (#2998).
func (o Operations) WindowsDirectoryExists(executor core.CommandExecutor, directory string) (bool, error) {
	windows, ok := WindowsTargetOf(o.locator)
	if !ok {
		return false, errors.New("Windows target required")
	}
	if windows.Local() {
		return core.DirectoryPresent(directory)
	}
	directory = core.TextForSSH(core.SshHostOsWindows, directory)
	output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, []string{"windows-probe", "--root", directory, "--mode", "directory"})
	if err != nil {
		return false, err
	}
	if output.Status != 0 {
		if output.Status == 1 && legacyWindowsNotDirectory(directory, strings.TrimRight(string(output.Stderr), "\r\n")) {
			return false, fmt.Errorf("%s is %w", directory, core.ErrPathNotDirectory)
		}
		return false, fmt.Errorf("probe directory: %s", output.Stderr)
	}
	switch strings.TrimSpace(string(output.Stdout)) {
	case "present":
		return true, nil
	case "absent":
		return false, nil
	case "not-directory":
		return false, fmt.Errorf("%s is %w", directory, core.ErrPathNotDirectory)
	default:
		return false, errors.New("invalid directory probe response")
	}
}

// Older probes also printed "leads to no directory" for access and I/O
// errors. Recognize only a missing target and the exact path they checked.
func legacyWindowsNotDirectory(directory, message string) bool {
	for {
		if message == directory+" is not a directory" {
			return true
		}
		if cause, ok := strings.CutPrefix(message, directory+" leads to no directory: CreateFile "+directory+": "); ok {
			return cause == "The system cannot find the file specified." || cause == "The system cannot find the path specified."
		}
		parent := core.ParentForSSH(core.SshHostOsWindows, directory)
		if parent == directory {
			return false
		}
		directory = parent
	}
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
	return o.WindowsCheckoutGitWithInput(executor, args, nil, purpose)
}

// WindowsCheckoutGitWithInput passes stdin separately from the encoded request.
func (o Operations) WindowsCheckoutGitWithInput(executor core.CommandExecutor, args []string, stdin []byte, purpose string) (core.CommandOutput, error) {
	return o.WindowsCheckoutGitWithEnv(executor, args, nil, stdin, purpose)
}

// WindowsCheckoutGitWithEnv sets env on Git itself, including on an SSH host.
func (o Operations) WindowsCheckoutGitWithEnv(executor core.CommandExecutor, args []string, env map[string]string, stdin []byte, purpose string) (core.CommandOutput, error) {
	windows, ok := WindowsTargetOf(o.locator)
	if !ok {
		return core.CommandOutput{}, errors.New("Windows target required")
	}
	if windows.Local() {
		command := core.NewCommandSpec("git", args).WithPurpose(purpose)
		maps.Copy(command.Env, env)
		if stdin != nil {
			command = command.WithSensitiveStdin(stdin)
		}
		return executor.Execute(&command)
	}
	encoded, err := core.EncodeWindowsGitRequest(core.WindowsGitRequest{Args: args, Env: env})
	if err != nil {
		return core.CommandOutput{}, err
	}
	helper := []string{"windows-git", "--request", encoded}
	if stdin == nil {
		return o.stager.RunWindowsStoreOperation(executor, o.locator, helper)
	}
	runner, ok := o.stager.(interface {
		RunWindowsStoreOperationWithInput(core.CommandExecutor, *core.TargetsTargetLocator, []string, []byte) (core.CommandOutput, error)
	})
	if !ok {
		return core.CommandOutput{}, ErrWindowsHelperUnavailable
	}
	return runner.RunWindowsStoreOperationWithInput(executor, o.locator, helper, stdin)
}

// WorkerBuildIDCommand identifies the installed worker's preflight protocol.
func (o Operations) WorkerBuildIDCommand(sessionID string) (core.CommandSpec, error) {
	return o.InstalledWorkerCommand(sessionID, []string{"build-id"}, "identify worker preflight protocol")
}

// InstalledWorkerCommand uses the session's worker in place without staging it.
func (o Operations) InstalledWorkerCommand(sessionID string, args []string, purpose string) (core.CommandSpec, error) {
	root, err := core.WorkerRoot(o.locator, sessionID)
	if err != nil {
		return core.CommandSpec{}, err
	}
	if windows, ok := WindowsTargetOf(o.locator); ok {
		return windows.WorkerCommand(core.SshTrafficClassControl, root, args).WithPurpose(purpose), nil
	}
	return core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, append([]string{root + "/hel", "worker"}, args...), purpose)
}

// RestoreKeepS3ViaWorker streams credentials only on stdin.
func RestoreKeepS3ViaWorker(locator *core.TargetsTargetLocator, sessionID string, specJSON []byte, executor core.CommandExecutor) error {
	command, err := OperationsFor(locator, nil).WorkerStdinCommand(sessionID, "hel", "restore-keep-s3", false)
	if err != nil {
		return err
	}
	command = command.WithSensitiveStdin(specJSON)
	command.SensitiveOutput = true
	output, err := executor.Execute(&command)
	if err != nil {
		return errors.New("keep restore worker failed")
	}
	if output.Status != 0 {
		if reason := classifyKeepS3RestoreFailure(string(output.Stderr)); reason != "" {
			return fmt.Errorf("keep restore worker failed with status %d: %s", output.Status, reason)
		}
		return fmt.Errorf("keep restore worker failed with status %d", output.Status)
	}
	return nil
}

func classifyKeepS3RestoreFailure(stderr string) string {
	switch {
	case core.ReportsNoSpace(stderr) || strings.Contains(stderr, "destination disk is full while restoring keep files"):
		return "destination disk is full while restoring keep files"
	case strings.Contains(stderr, "destination filesystem cannot represent colliding keep path"):
		return "destination filesystem cannot represent colliding keep paths (for example, case-insensitive targets cannot store names differing only in case); resume onto a case-sensitive target"
	case strings.Contains(stderr, "keep restore hash mismatch"):
		return "keep file verification failed (SHA-256 hash mismatch)"
	case strings.Contains(stderr, "keep restore size mismatch"):
		return "keep file verification failed (size mismatch)"
	case strings.Contains(stderr, "keep restore download failed"):
		return "S3 download failed"
	case strings.Contains(stderr, "keep restore file verification or write failed"):
		return "keep file verification or write failed"
	case strings.Contains(stderr, "unsafe keep directory") || strings.Contains(stderr, "refusing symlink in keep path") || strings.Contains(stderr, "keep path or ancestor is not a directory"):
		return "refused symlink or unsafe keep directory on destination"
	case strings.Contains(stderr, "colliding keep paths"):
		return "keep manifest contains colliding paths"
	case strings.Contains(stderr, "duplicate keep path") || strings.Contains(stderr, "invalid keep path") || strings.Contains(stderr, "invalid keep restore path"):
		return "keep manifest contains an invalid path"
	case strings.Contains(stderr, "invalid keep hash") || strings.Contains(stderr, "keep file too large"):
		return "keep manifest metadata is invalid"
	case strings.Contains(stderr, "invalid keep restore spec") || strings.Contains(stderr, "invalid keep restore destination") || strings.Contains(stderr, "invalid keep restore stage") || strings.Contains(stderr, "invalid keep restore URL") || strings.Contains(stderr, "invalid keep restore request"):
		return "invalid keep restore specification"
	}
	if code, ok := keepS3RestoreHTTPStatus(stderr); ok {
		return fmt.Sprintf("S3 download returned HTTP %s", code)
	}
	if strings.Contains(core.ASCIILowercase(stderr), "permission denied") {
		return "permission denied on destination keep directory"
	}
	return ""
}

func keepS3RestoreHTTPStatus(stderr string) (string, bool) {
	const marker = "keep restore download returned status "
	for {
		_, rest, ok := strings.Cut(stderr, marker)
		if !ok {
			return "", false
		}
		if len(rest) >= 3 && rest[0] >= '1' && rest[0] <= '5' && rest[1] >= '0' && rest[1] <= '9' && rest[2] >= '0' && rest[2] <= '9' && (len(rest) == 3 || rest[3] < '0' || rest[3] > '9') {
			return rest[:3], true
		}
		stderr = rest
	}
}

// ReadStagedLogin reads a remote worker's ownership and copied login after it stops.
func (o Operations) ReadStagedLogin(executor core.CommandExecutor, workerRoot, home string, kind core.HarnessKind) (ownership, login []byte, err error) {
	var command core.CommandSpec
	if windows, ok := WindowsTargetOf(o.locator); ok {
		command = windows.WorkerCommand(core.SshTrafficClassControl, workerRoot, []string{
			"windows-probe", "--root", core.TextForSSH(core.SshHostOsWindows, workerRoot), "--mode", "staged-login",
			"--home", core.TextForSSH(core.SshHostOsWindows, home), "--harness", string(kind),
		})
	} else {
		relativeLogin, ok := core.CopiedLoginRelativePath(kind)
		if !ok {
			return nil, nil, errors.New("no copied login path")
		}
		ownershipPath := fmt.Sprintf("%s/ownership.json", strings.TrimRight(workerRoot, "/"))
		stagedPath := fmt.Sprintf("%s/%s", strings.TrimRight(home, "/"), relativeLogin)
		stagedParent, ok := core.HostPathParent(stagedPath)
		if !ok {
			return nil, nil, errors.New("staged login parent")
		}
		command = core.LocatorCommand(core.SshTrafficClassControl, o.locator, []string{
			"sh",
			"-c",
			"set -e; if [ -e \"$1\" ] || [ -L \"$1\" ]; then cat -- \"$1\"; fi; printf '\\0'; if [ ! -L \"$3\" ] && [ ! -L \"$4\" ] && [ ! -L \"$2\" ] && [ -f \"$2\" ]; then cat -- \"$2\"; fi",
			"mj-pull-native-login",
			ownershipPath,
			stagedPath,
			home,
			stagedParent,
		})
	}
	command.Purpose = "read staged native login"
	command.SensitiveOutput = true
	output, err := executor.Execute(&command)
	if err != nil {
		return nil, nil, fmt.Errorf("execute staged native login read: %w", err)
	}
	if output.Status != 0 {
		return nil, nil, fmt.Errorf("read staged native login from target exited with status %d: %s",
			output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	separator := slices.Index(output.Stdout, 0)
	if separator < 0 {
		return nil, nil, errors.New("unexpected staged native login probe output without separator")
	}

	if separator > 0 {
		ownership = output.Stdout[:separator]
	}
	if separator+1 < len(output.Stdout) {
		login = output.Stdout[separator+1:]
	}
	return ownership, login, nil
}
