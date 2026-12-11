package workerstaging

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWindowsUpgradeHarnessPreparationFailureLeavesLiveWorkerAlone(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	writeFixture(t, source, StampedWorker([]byte("new worker")))
	const session = "0123456789abcdef"
	locator := windowsTestLocator()
	launch := managedCodexLaunch(session, `C:\project`, nil)
	host := newWindowsTestHost(nil, 0)
	base := host.executor()
	var purposes []string
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		purposes = append(purposes, command.Purpose)
		if command.Purpose == "stage managed harness launch configuration" {
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		}
		if command.Purpose == "prepare exact managed harness" {
			return core.CommandOutput{Status: 1, Stderr: []byte("hel-run-start\ninstaller: no space left on device\nhel-run-exit: 1\n")}, nil
		}
		return base.Execute(command)
	}}
	err := PrepareManagedHarnessForUpgrade(executor, &locator, session, WorkerInstallHost{Path: source}, &launch)
	if err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Fatalf("installer failure was not returned: %v", err)
	}
	for _, purpose := range purposes {
		if strings.Contains(purpose, "stop") || strings.Contains(purpose, "start detached") || strings.Contains(purpose, "promote") {
			t.Fatalf("preparation touched the live worker: %s", purpose)
		}
	}
	for _, want := range []string{"stage managed harness launch configuration", "prepare exact managed harness", "remove private harness preparation config", "discard private worker staging"} {
		found := false
		for _, purpose := range purposes {
			found = found || purpose == want
		}
		if !found {
			t.Errorf("missing %q in %q", want, purposes)
		}
	}
}

func TestCheckpointOnlyReplacementSkipsHarnessPreparation(t *testing.T) {
	const session = "0123456789abcdef"
	locator := windowsTestLocator()
	launch := managedCodexLaunch(session, `C:\project`, nil)
	launch.RunMode = core.WorkerRunModeCheckpointOnly
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, fmt.Errorf("unexpected installer command %s", command.Purpose)
	}}
	if err := PrepareManagedHarnessForUpgrade(executor, &locator, session, WorkerInstallHost{Path: "missing"}, &launch); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsHarnessPreparationRetainsFilesWhenCompletionIsUnknown(t *testing.T) {
	source := filepath.Join(t.TempDir(), "worker")
	writeFixture(t, source, StampedWorker([]byte("new worker")))
	const session = "0123456789abcdef"
	locator := windowsTestLocator()
	launch := managedCodexLaunch(session, `C:\project`, nil)
	base := newWindowsTestHost(nil, 0).executor()
	var purposes []string
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		purposes = append(purposes, command.Purpose)
		switch command.Purpose {
		case "stage managed harness launch configuration":
			return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
		case "prepare exact managed harness":
			return core.CommandOutput{}, errors.New("connection lost")
		}
		return base.Execute(command)
	}}
	err := PrepareManagedHarnessForUpgrade(executor, &locator, session, WorkerInstallHost{Path: source}, &launch)
	if err == nil || !strings.Contains(err.Error(), "staging retained") {
		t.Fatalf("unknown completion: %v", err)
	}
	for _, purpose := range purposes {
		if purpose == "remove private harness preparation config" || purpose == "discard private worker staging" {
			t.Fatalf("removed files while the command might still run: %s", purpose)
		}
	}
}
