// Package launchfence reads a target's installed-worker launch state.
package launchfence

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

type LaunchState string

const (
	LaunchCutover  LaunchState = "cutover"
	LaunchPending  LaunchState = "pending"
	LaunchAccepted LaunchState = "accepted"
	LaunchRevoked  LaunchState = "revoked"
)

type LaunchRecord struct {
	Revision         uint64      `json:"revision"`
	OperationID      string      `json:"operation_id"`
	State            LaunchState `json:"state"`
	BuildID          string      `json:"build_id"`
	BootInputs       string      `json:"boot_inputs"`
	IncludedReloadID string      `json:"included_reload_id,omitempty"`
}

// WorkerInstallRequired means a fenced root needs a current installed worker.
type WorkerInstallRequired struct{ Root string }

func (e *WorkerInstallRequired) Error() string {
	return fmt.Sprintf("install the daemon's worker build in %s before reading its launch fence", e.Root)
}

func Command(locator *core.TargetsTargetLocator, executable string, args ...string) core.CommandSpec {
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		if windows.Local() {
			return core.NewCommandSpec(executable, append([]string{"worker"}, args...))
		}
		return targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, windows.SSH, executable, args)
	}
	return core.LocatorCommand(core.SshTrafficClassControl, locator, append([]string{executable, "worker"}, args...))
}

// ReadInstalled distinguishes an older worker from a fenced root.
func ReadInstalled(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (LaunchRecord, bool, error) {
	var record LaunchRecord
	command := Command(locator, InstalledWorker(locator, root), "read-launch", "--root", root)
	command.Purpose = "read worker launch state"
	output, err := executor.Execute(&command)
	unavailable, err := InstalledUnavailable(executor, locator, root, output, err)
	if unavailable || err != nil {
		return record, false, err
	}
	if _, err := targets.CheckOutput(&command, output); err != nil {
		return record, false, err
	}
	if err := json.Unmarshal(output.Stdout, &record); err != nil {
		return record, false, fmt.Errorf("decode target launch state: %w", err)
	}
	return record, true, nil
}

// InstalledWorker is the path of the worker installed in root.
func InstalledWorker(locator *core.TargetsTargetLocator, root string) string {
	if _, ok := targets.WindowsTargetOf(locator); ok {
		return targets.WindowsWorkerBinary(root)
	}
	return root + "/hel"
}

// InstalledUnavailable is whether the worker installed in root could not run
// a command, given that command's result: no worker is installed, or an
// older one rejected the command line with clap's usage error because it
// does not know the subcommand or one of its options. A local start reports
// a missing executable as ENOENT. On other targets the executor starts SSH or
// a container engine, so its own failure says nothing about the worker; a
// failed command is followed by a check that the worker is absent, because
// the shell, SSH server or engine that reports a failed start words it, and
// chooses its status, in its own way (#2814).
func InstalledUnavailable(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string, output core.CommandOutput, err error) (bool, error) {
	local := locator.Kind == core.TargetsTargetLocatorLocalBare
	if local && errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if RejectedCommandLine(output) {
		return true, nil
	}
	if output.Status == 0 || output.Status == 255 || local {
		return false, nil
	}
	_, isWindows := targets.WindowsTargetOf(locator)
	name := "hel"
	if isWindows {
		name = "hel.exe"
	}
	present, err := probeRoot(executor, locator, root, name, "check for an installed worker")
	return !present && err == nil, err
}

// RejectedCommandLine is whether a worker that ran refused the command line
// with clap's usage error because it does not know the subcommand or one of
// its options: what a worker older than the command answers.
func RejectedCommandLine(output core.CommandOutput) bool {
	if output.Status != 2 {
		return false
	}
	diagnostic := strings.ToLower(string(output.Stderr))
	return strings.Contains(diagnostic, "unrecognized subcommand") || strings.Contains(diagnostic, "unexpected argument") || strings.Contains(diagnostic, "unknown command")
}

// A new root is legacy. Walk to an accessible ancestor before treating a
// failed lookup as absence, so an inaccessible root remains an error. Absence
// is also printed, because a container engine that cannot run the probe
// exits 1 as well (#2926).
const posixLayoutProbe = `if test -e "$1/$2" || test -L "$1/$2"; then exit 0; fi
p=$1
while :; do
    if test -d "$p"; then
        test -x "$p" && test -r "$p" || exit 2
        echo absent
        exit 1
    fi
    if test -e "$p" || test -L "$p"; then exit 2; fi
    case "$p" in
        */*) next=${p%/*}; test -n "$next" || next=/ ;;
        *) next=. ;;
    esac
    test "$next" != "$p" || exit 2
    p=$next
done`

// ReadLayout selects the root layout solely from the persisted launch record.
func ReadLayout(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (core.WorkerRootLayout, error) {
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		return core.LocalWorkerRootLayout(root)
	}
	fenced, err := probeRoot(executor, locator, root, core.WorkerLaunchStateFile, "inspect worker launch state")
	if err != nil {
		return core.WorkerRootLayout{}, err
	}
	return core.WorkerRootLayouts(fenced), nil
}

// probeRoot reports whether root on a remote or container target holds
// name. A root that does not exist holds nothing; an inaccessible root, or a
// probe that did not run, is an error.
func probeRoot(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root, name, purpose string) (bool, error) {
	var command core.CommandSpec
	// Status 1 is absence only with this line from the probe itself, because
	// whatever fails before the probe runs can exit 1 too.
	marker := "absent"
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		// where.exe's path:pattern form checks only this root; status 1
		// means absent, while 2 reports an error in the check itself. A
		// failed `cd` into the profile directory also exits 1, without the
		// line printed once it succeeded (#2947).
		command = core.SSHWindowsDirectCommandInHomeReportingEntry(core.SshTrafficClassControl, windows.SSH, []string{"where.exe", "/Q", root + ":" + name})
		marker = core.WindowsHomeEntered
	} else {
		command = core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", posixLayoutProbe, "sh", root, name})
	}
	command.Purpose = purpose
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	if output.Status == 1 && strings.TrimSpace(string(output.Stdout)) == marker {
		return false, nil
	}
	if _, err := targets.CheckOutput(&command, output); err != nil {
		return false, err
	}
	return true, nil
}

// ReadWorkerRoot reads the record after selecting the layout independently of
// the installed worker's capabilities.
func ReadWorkerRoot(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (LaunchRecord, bool, error) {
	layout, err := ReadLayout(executor, locator, root)
	if err != nil {
		return LaunchRecord{}, false, err
	}
	return ReadWorkerRootWithLayout(executor, locator, root, layout)
}

// ReadWorkerRootWithLayout reads a root using the layout selected by its caller.
func ReadWorkerRootWithLayout(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string, layout core.WorkerRootLayout) (LaunchRecord, bool, error) {
	var record LaunchRecord
	if !layout.RequireLaunchID {
		return record, false, nil
	}
	var err error
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() {
		record, capable, err := ReadInstalled(executor, locator, root)
		if err != nil {
			return record, true, err
		}
		if !capable {
			return record, true, &WorkerInstallRequired{Root: root}
		}
		return record, true, nil
	}
	var data []byte
	if locator.Kind == core.TargetsTargetLocatorLocalBare {
		data, err = os.ReadFile(filepath.Join(root, core.WorkerLaunchStateFile))
	} else {
		command := core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"cat", root + "/" + core.WorkerLaunchStateFile})
		command.Purpose = "read worker launch state"
		var output core.CommandOutput
		output, err = executor.Execute(&command)
		if err == nil {
			_, err = targets.CheckOutput(&command, output)
			data = output.Stdout
		}
	}
	if err != nil {
		return record, true, err
	}
	if err = json.Unmarshal(data, &record); err != nil {
		return record, true, fmt.Errorf("decode target launch state: %w", err)
	}
	return record, true, nil
}

// LocalSettingsPath selects the layout on the machine hosting the root.
func LocalSettingsPath(root string) (string, error) {
	return core.CurrentLocalWorkerSettingsPath(root)
}
