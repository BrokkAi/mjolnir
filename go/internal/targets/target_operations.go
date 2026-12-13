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

// RemoveWorkerRootFile removes a single file after the worker has stopped.
func (o Operations) RemoveWorkerRootFile(executor core.CommandExecutor, workerRoot, name string) error {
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
	command := core.LocatorCommand(core.SshTrafficClassControl, o.locator, []string{"sh", "-c", script}).WithPurpose("remove a parked sub-agent's daemon-return notice")
	output, err := executor.ExecuteCleanup(&command)
	if err != nil {
		return err
	}
	_, err = CheckOutput(&command, output)
	return err
}

const removeReportDirsScript = `set -eu
cd
root=$1
shift
case "$root" in /*) ;; *) root="$(pwd -P)/$root" ;; esac
if [ -L "$root" ]; then echo 'refusing a symlinked report root' >&2; exit 1; fi
case "$root" in
*/.mj/agents)
    if [ -L "${root%/agents}" ]; then echo 'refusing a symlinked report root' >&2; exit 1; fi ;;
esac
[ -e "$root" ] || exit 0
cd -- "$root"
status=0
for child do
    case "$child" in ''|*[!0123456789abcdefABCDEF]*) echo 'invalid report child id' >&2; exit 1;; esac
    rm -rf -- "$child" || status=1
done
# A shared bare-project root survives while anyone else's reports remain.
name=${root##*/}
cd ..
remaining=$(ls -A -- "$name")
if [ -z "$remaining" ]; then
    rmdir -- "$name"
fi
exit "$status"
`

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
	argv := []string{"sh", "-c", removeReportDirsScript, "mj-remove-reports", reportRoot}
	argv = append(argv, childIDs...)
	command, err := core.CommandOnLocator(core.SshTrafficClassControl, o.locator, sessionID, argv, "remove sub-agent report directories")
	if err != nil {
		return err
	}
	_, err = ExecuteChecked(executor, command)
	return err
}
