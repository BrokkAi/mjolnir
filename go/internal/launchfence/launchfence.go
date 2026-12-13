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

// ReadWorkerRootFence selects the root layout from the installed worker's
// launch record; an older or absent installed worker is a legacy root.
func ReadWorkerRoot(executor core.CommandExecutor, locator *core.TargetsTargetLocator, root string) (LaunchRecord, bool, error) {
	record, supported, err := ReadInstalled(executor, locator, root)
	return record, supported && record.Revision != 0, err
}

// LocalSettingsPath selects the layout on the machine hosting the root.
func LocalSettingsPath(root string) (string, error) {
	locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	_, fenced, err := ReadWorkerRoot(core.ProcessExecutor{}, &locator, root)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, core.CurrentWorkerSettingsName(fenced)), nil
}
