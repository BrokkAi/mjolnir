package workerstaging

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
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
			if !command.KeepStdinOpen {
				t.Error("the preparation's input is not kept open")
			}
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

func TestWindowsResumeRepairSkipsHarnessPreparation(t *testing.T) {
	const session = "0123456789abcdef"
	locator := windowsTestLocator()
	launch := managedCodexLaunch(session, `C:\project`, nil)
	executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
		return core.CommandOutput{}, fmt.Errorf("unexpected installer command %s", command.Purpose)
	}}
	if err := PrepareManagedHarnessForResumeRepair(executor, &locator, session, WorkerInstallHost{Path: "missing"}, &launch); err != nil {
		t.Fatal(err)
	}
}

func TestWindowsHarnessPreparationCleansOnlyDefiniteNonStarts(t *testing.T) {
	for _, stage := range []string{"stage managed harness launch configuration", "prepare exact managed harness"} {
		for _, failure := range []string{"not started", "unframed status 1", "transport status", "transport error", "started without completion"} {
			t.Run(stage+"/"+failure, func(t *testing.T) {
				source := filepath.Join(t.TempDir(), "worker")
				writeFixture(t, source, StampedWorker([]byte("new worker")))
				const session = "0123456789abcdef"
				locator := windowsTestLocator()
				launch := managedCodexLaunch(session, `C:\project`, nil)
				before := liveStagingNames(session)
				t.Cleanup(func() {
					for _, name := range liveStagingNames(session) {
						if !slices.Contains(before, name) {
							(&LiveStaging{key: liveStagingKey{dataDir: core.CurrentDataLayout().Root(), sessionID: session}, name: name}).Release()
						}
					}
				})
				base := newWindowsTestHost(nil, 0).executor()
				var purposes []string
				executor := &workerTestExecutor{execute: func(command *core.CommandSpec) (core.CommandOutput, error) {
					purposes = append(purposes, command.Purpose)
					if command.Purpose == stage {
						switch failure {
						case "not started":
							return core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}, nil
						case "unframed status 1":
							return core.CommandOutput{Status: 1, Stderr: []byte("cannot start")}, nil
						case "transport status":
							return core.CommandOutput{Status: 255}, nil
						case "transport error":
							return core.CommandOutput{}, errors.New("connection lost")
						default:
							return core.CommandOutput{Stderr: []byte("hel-run-start\n")}, nil
						}
					}
					if command.Purpose == "stage managed harness launch configuration" {
						return core.CommandOutput{Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, nil
					}
					return base.Execute(command)
				}}
				err := PrepareManagedHarnessForUpgrade(executor, &locator, session, WorkerInstallHost{Path: source}, &launch)
				if err == nil {
					t.Fatal("expected preparation failure")
				}
				retained := failure != "not started"
				if strings.Contains(err.Error(), "staging retained") != retained {
					t.Fatalf("incorrect failure classification: %v", err)
				}
				for _, purpose := range []string{"remove private harness preparation config", "discard private worker staging"} {
					found := false
					for _, got := range purposes {
						found = found || got == purpose
					}
					if found == retained {
						t.Errorf("cleanup %q: got %v; retained %v", purpose, found, retained)
					}
				}
				after := liveStagingNames(session)
				want := len(before)
				if retained {
					want++
				}
				if len(after) != want {
					t.Fatalf("registered staging before %v, after %v", before, after)
				}
			})
		}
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
