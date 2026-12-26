package targets

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ErrWindowsHelperUnavailable means the pinned helper was not prepared on the target.
var ErrWindowsHelperUnavailable = errors.New("the Mjolnir worker is not on this Windows computer")

// Operations runs target steps without installing a worker.
type Operations struct {
	locator *core.TargetsTargetLocator
	stager  ControlWorkerStager
}

// OperationsFor binds target steps to one locator and worker stager.
func OperationsFor(locator *core.TargetsTargetLocator, stager ControlWorkerStager) Operations {
	return Operations{locator: locator, stager: stager}
}

func utf8String(data []byte) (string, error) {
	if !utf8.Valid(data) {
		return "", errors.New("invalid UTF-8")
	}
	return string(data), nil
}

const prepareReportDirScript = `set -eu
cd
mkdir -p -- "$1"
if [ -n "$2" ] && exclude=$(git -C "$2" rev-parse --git-path info/exclude 2>/dev/null); then
  case "$exclude" in /*) ;; *) exclude="$2/$exclude" ;; esac
  line="/$3/"
  if ! grep -qxF -- "$line" "$exclude" 2>/dev/null; then
    mkdir -p -- "$(dirname -- "$exclude")"
    if [ -s "$exclude" ] && [ -n "$(tail -c 1 -- "$exclude")" ]; then
      printf '
' >> "$exclude"
    fi
    printf '%s
' "$line" >> "$exclude"
  fi
fi
cd -- "$1"
pwd -P
`

// The argv that runs [`PREPARE_REPORT_DIR_SCRIPT`] for `directory`, adding
// the exclude line to `exclude_in` when given.
func prepareReportDirArgv(directory string, excludeIn *string) []string {
	exclude := ""
	if excludeIn != nil {
		exclude = *excludeIn
	}
	return []string{
		"sh",
		"-c",
		prepareReportDirScript,
		"sh",
		directory,
		exclude,
		core.ProjectReportRootDir,
	}
}

// EnsurePrivateDirectory creates a report directory and returns its resolved path.
func (o Operations) EnsurePrivateDirectory(executor core.CommandExecutor, sessionID string, directory string, excludeIn *string) (string, error) {
	if windows, ok := WindowsTargetOf(o.locator); ok {
		if windows.Local() {
			return core.PrepareSubagentReportDirectory(directory, excludeIn)
		}
		args := []string{"ensure-directory", "--path", core.TextForSSH(core.SshHostOsWindows, directory), "--print-absolute"}
		if excludeIn != nil {
			args = append(args, "--exclude-in", core.TextForSSH(core.SshHostOsWindows, *excludeIn))
		}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, args)
		if err != nil {
			return "", fmt.Errorf("create the sub-agent report directory on %v: %w", windows.SSH.Destination, err)
		}
		if output.Status != 0 {
			return "", fmt.Errorf("create the sub-agent report directory: %s", strings.TrimSpace(string(output.Stderr)))
		}
		text, err := utf8String(output.Stdout)
		if err != nil {
			return "", fmt.Errorf("the sub-agent report directory is not UTF-8: %w", err)
		}
		absolute := strings.TrimRight(text, "\r\n")
		if absolute == "" {
			return "", errors.New("the target did not report a sub-agent report directory")
		}
		return absolute, nil
	}
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		o.locator,
		sessionID,
		prepareReportDirArgv(directory, excludeIn),
		"create the sub-agent report directory",
	)
	if err != nil {
		return "", err
	}
	output, err := ExecuteChecked(executor, command)
	if err != nil {
		return "", err
	}
	text, err := utf8String(output.Stdout)
	if err != nil {
		return "", fmt.Errorf("the sub-agent report directory is not UTF-8: %w", err)
	}
	absolute := strings.TrimRight(text, "\n")
	if !strings.HasPrefix(absolute, "/") {
		return "", fmt.Errorf("the target did not report an absolute sub-agent report directory: %s", core.RustDebugString(absolute))
	}
	return absolute, nil
}

// RemoveWorkerRootFile removes a single file from a worker root; a missing
// file is already removed. purpose names the file's role for the command.
func (o Operations) RemoveWorkerRootFile(executor core.CommandExecutor, workerRoot, name, purpose string) error {
	if err := core.ValidateWorkerRootFileName(name); err != nil {
		return err
	}
	if windows, ok := WindowsTargetOf(o.locator); ok {
		if windows.Local() {
			return core.RemoveWorkerRootFile(workerRoot, name)
		}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, []string{"remove-worker-root-file", "--root", core.TextForSSH(core.SshHostOsWindows, workerRoot), "--name", name})
		if err != nil {
			return fmt.Errorf("remove worker root file on %v: %w", windows.SSH.Destination, err)
		}
		if output.Status != 0 {
			return fmt.Errorf("remove worker root file: %s", strings.TrimSpace(string(output.Stderr)))
		}
		return nil
	}
	path := fmt.Sprintf("%s/%s", strings.TrimRight(workerRoot, "/"), name)
	script := fmt.Sprintf("rm -f -- %s", core.PosixQuote(path))
	command := core.LocatorCommand(core.SshTrafficClassControl, o.locator, []string{"sh", "-c", script}).WithPurpose(purpose)
	output, err := executor.ExecuteCleanup(&command)
	if err != nil {
		return err
	}
	_, err = CheckOutput(&command, output)
	return err
}

// removeReportDirsWorkerScript runs the worker's handle-anchored report walk
// on a POSIX target. It probes the root's installed worker and any staged
// control worker on the target, then exits WorkerControlUnstagedStatus so
// RunStagedControlCommand can stage the current build once.
func removeReportDirsWorkerScript(workerRoot string, args []string) string {
	root := core.PosixQuote(workerRoot)
	return fmt.Sprintf(`hel_root=%[1]s
hel_bin=
for hel_candidate in "$hel_root/hel" "$hel_root"/%[2]s*; do
    if [ -f "$hel_candidate" ] && [ -x "$hel_candidate" ] \
        && "$hel_candidate" worker remove-subagent-reports --help >/dev/null 2>&1; then
        hel_bin=$hel_candidate
        break
    fi
done
if [ -z "$hel_bin" ]; then
    echo "no worker in $hel_root serves 'worker remove-subagent-reports'" >&2
    exit %[3]d
fi
exec "$hel_bin" %[4]s
`, root, ControlWorkerName, WorkerControlUnstagedStatus, core.JoinRemoteCommand(args))
}

// RemoveSubagentReports reclaims only the specified child report directories.
func (o Operations) RemoveSubagentReports(executor core.CommandExecutor, sessionID, reportRoot, expectedRoot string, childIDs []string) error {
	if err := core.ValidateSubagentReportRoot(o.locator.HostOS(), reportRoot); err != nil {
		return err
	}
	if err := core.ValidateSubagentReportIDs(childIDs); err != nil {
		return err
	}
	if windows, ok := WindowsTargetOf(o.locator); ok {
		if windows.Local() {
			return core.RemoveSubagentReports(reportRoot, expectedRoot, childIDs)
		}
		args := []string{"remove-subagent-reports", "--root", core.TextForSSH(core.SshHostOsWindows, reportRoot), "--expected-root", core.TextForSSH(core.SshHostOsWindows, expectedRoot)}
		for _, id := range childIDs {
			args = append(args, "--child", id)
		}
		output, err := o.stager.RunWindowsStoreOperation(executor, o.locator, args)
		if err != nil {
			return fmt.Errorf("remove sub-agent reports on %s: %w", windows.SSH.Destination, err)
		}
		if output.Status != 0 {
			return fmt.Errorf("remove sub-agent report directories: %s", strings.TrimSpace(string(output.Stderr)))
		}
		return nil
	}
	expected := expectedRoot
	if expected == "" {
		expected = reportRoot
	}
	if o.locator.Kind == core.TargetsTargetLocatorLocalBare {
		return core.RemoveSubagentReports(reportRoot, expected, childIDs)
	}
	workerRoot, err := core.WorkerRoot(o.locator, sessionID)
	if err != nil {
		return err
	}
	args := []string{"worker", "remove-subagent-reports", "--root", reportRoot, "--expected-root", expected}
	for _, childID := range childIDs {
		args = append(args, "--child", childID)
	}
	script := removeReportDirsWorkerScript(workerRoot, args)
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, []string{"sh", "-c", script}, "remove sub-agent report directories")
	if err != nil {
		return err
	}
	if o.stager == nil {
		output, err := executor.Execute(&command)
		if err != nil {
			return err
		}
		if output.Status == WorkerControlUnstagedStatus {
			return fmt.Errorf("no worker in %s serves remove-subagent-reports", workerRoot)
		}
		_, err = CheckOutput(&command, output)
		return err
	}
	output, err := RunStagedControlCommand(executor, o.stager, o.locator, sessionID, &command)
	if err != nil {
		return err
	}
	_, err = CheckOutput(&command, output)
	return err
}
