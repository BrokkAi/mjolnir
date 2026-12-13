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

// ReadInstalledLaunchFence distinguishes an older worker from a fenced root.
// The old CLI exits 2 and reports an unrecognized subcommand; a missing
// executable is ENOENT locally or command-not-found on the target.
func ReadInstalled(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (LaunchRecord, bool, error) {
	var record LaunchRecord
	executable := root + "/hel"
	if _, ok := targets.WindowsTargetOf(locator); ok {
		executable = targets.WindowsWorkerBinary(root)
	}
	command := Command(locator, executable, "read-launch", "--root", root)
	command.Purpose = "read worker launch state"
	output, err := executor.Execute(&command)
	if errors.Is(err, os.ErrNotExist) {
		return record, false, nil
	}
	if err != nil {
		return record, false, err
	}
	diagnostic := strings.ToLower(string(output.Stderr))
	if output.Status == 2 && (strings.Contains(diagnostic, "unrecognized subcommand") || strings.Contains(diagnostic, "unknown command")) {
		return record, false, nil
	}
	if output.Status == 127 && strings.Contains(diagnostic, "not found") {
		return record, false, nil
	}
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() && output.Status != 0 && output.Status != 255 {
		// where.exe's path:pattern form checks only this root; status 1
		// means absent, while 2 reports an error in the check itself.
		probe := core.SSHWindowsDirectCommandInHome(core.SshTrafficClassControl, windows.SSH, []string{"where.exe", "/Q", root + ":hel.exe"})
		found, err := executor.Execute(&probe)
		if err != nil {
			return record, false, err
		}
		if found.Status == 1 {
			return record, false, nil
		}
		if _, err := targets.CheckOutput(&probe, found); err != nil {
			return record, false, err
		}
	}
	if _, err := targets.CheckOutput(&command, output); err != nil {
		return record, false, err
	}
	if err := json.Unmarshal(output.Stdout, &record); err != nil {
		return record, false, fmt.Errorf("decode target launch state: %w", err)
	}
	return record, true, nil
}

// A new root is legacy. Walk to an accessible ancestor before treating a
// failed lookup as absence, so an inaccessible root remains an error.
const posixLayoutProbe = `if test -e "$1/$2" || test -L "$1/$2"; then exit 0; fi
p=$1
while :; do
    if test -d "$p"; then
        test -x "$p" && test -r "$p" || exit 2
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
	var command core.CommandSpec
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		command = core.SSHWindowsDirectCommandInHome(core.SshTrafficClassControl, windows.SSH, []string{"where.exe", "/Q", root + ":" + core.WorkerLaunchStateFile})
	} else {
		command = core.LocatorCommand(core.SshTrafficClassControl, locator, []string{"sh", "-c", posixLayoutProbe, "sh", root, core.WorkerLaunchStateFile})
	}
	command.Purpose = "inspect worker launch state"
	output, err := executor.Execute(&command)
	if err != nil {
		return core.WorkerRootLayout{}, err
	}
	if output.Status == 1 {
		return core.WorkerRootLayouts(false), nil
	}
	if _, err := targets.CheckOutput(&command, output); err != nil {
		return core.WorkerRootLayout{}, err
	}
	return core.WorkerRootLayouts(true), nil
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
