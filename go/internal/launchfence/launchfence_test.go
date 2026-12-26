package launchfence

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestReadWorkerRootUsesRecordWithoutInstalledWorker(t *testing.T) {
	for _, state := range []string{"pending", "cutover"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{"revision":1,"state":"`+state+`"}`), 0600); err != nil {
				t.Fatal(err)
			}
			// A present pre-fence executable cannot determine the layout either.
			if state == "pending" {
				if err := os.WriteFile(filepath.Join(root, "hel"), []byte("old"), 0700); err != nil {
					t.Fatal(err)
				}
			}
			locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
			record, fenced, err := ReadWorkerRoot(core.ProcessExecutor{}, &locator, root)
			if err != nil || !fenced || string(record.State) != state {
				t.Fatalf("record=%+v fenced=%v err=%v", record, fenced, err)
			}
		})
	}
}

type windowsExecutor struct {
	core.ProcessExecutor
	commands []string
	outputs  []core.CommandOutput
	err      error
}

func (e *windowsExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	e.commands = append(e.commands, strings.Join(command.Args, " "))
	if len(e.outputs) == 0 {
		return core.CommandOutput{}, e.err
	}
	output := e.outputs[0]
	e.outputs = e.outputs[1:]
	return output, nil
}

// windowsAbsent is where.exe's "not found" after the line entered the
// profile directory.
var windowsAbsent = core.CommandOutput{Status: 1, Stdout: []byte(core.WindowsHomeEntered + "\r\n")}

func TestReadWorkerRootRemoteWindows(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "win", Os: core.SshHostOsWindows}}
	transport := errors.New("transport failed")
	for _, tc := range []struct {
		name        string
		outputs     []core.CommandOutput
		err         error
		wantInstall bool
		wantError   bool
	}{
		{"record", []core.CommandOutput{{}, {Stdout: []byte(`{"revision":3,"state":"pending"}`)}}, nil, false, false},
		{"missing", []core.CommandOutput{{}, {Status: 1}, windowsAbsent}, nil, true, true},
		{"old", []core.CommandOutput{{}, {Status: 2, Stderr: []byte("unrecognized subcommand")}}, nil, true, true},
		{"transport", []core.CommandOutput{{}}, transport, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &windowsExecutor{outputs: tc.outputs, err: tc.err}
			record, fenced, err := ReadWorkerRoot(executor, locator, `workers\abc`)
			if !fenced || (err != nil) != tc.wantError {
				t.Fatalf("record=%+v fenced=%v err=%v", record, fenced, err)
			}
			var install *WorkerInstallRequired
			if errors.As(err, &install) != tc.wantInstall {
				t.Fatalf("install error: %v", err)
			}
			if len(executor.commands) < 2 || !strings.Contains(executor.commands[0], "where.exe") || !strings.Contains(executor.commands[1], "read-launch") {
				t.Fatalf("commands: %v", executor.commands)
			}
			if err == nil && record.Revision != 3 {
				t.Fatalf("record: %+v", record)
			}
		})
	}
}

func TestReadWorkerRootWithLayoutDoesNotSelectAgain(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "win", Os: core.SshHostOsWindows}}
	executor := &windowsExecutor{outputs: []core.CommandOutput{{Stdout: []byte(`{"revision":2,"state":"accepted"}`)}}}
	record, fenced, err := ReadWorkerRootWithLayout(executor, locator, `workers\abc`, core.WorkerRootLayouts(true))
	if err != nil || !fenced || record.Revision != 2 || len(executor.commands) != 1 || !strings.Contains(executor.commands[0], "read-launch") {
		t.Fatalf("record=%+v fenced=%v err=%v commands=%v", record, fenced, err, executor.commands)
	}
	_, fenced, err = ReadWorkerRootWithLayout(executor, locator, `workers\abc`, core.WorkerRootLayouts(false))
	if err != nil || fenced || len(executor.commands) != 1 {
		t.Fatalf("legacy fenced=%v err=%v commands=%v", fenced, err, executor.commands)
	}
}

// A container engine that cannot run a command exits 1, as the absence probe
// does, so only the probe's own answer may report the worker as absent.
func TestReadInstalledKeepsAStoppedContainerAnError(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "c"}
	stopped := core.CommandOutput{Status: 1, Stderr: []byte("Error response from daemon: container c is not running")}
	executor := &windowsExecutor{outputs: []core.CommandOutput{stopped, stopped}}
	_, installed, err := ReadInstalled(executor, locator, "/root/worker")
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("installed %v, error %v", installed, err)
	}
	if len(executor.commands) != 2 {
		t.Fatalf("commands: %q", executor.commands)
	}
	executor = &windowsExecutor{outputs: []core.CommandOutput{stopped, {Status: 1, Stdout: []byte("absent\n")}}}
	if _, installed, err := ReadInstalled(executor, locator, "/root/worker"); err != nil || installed {
		t.Fatalf("absent worker: installed %v, error %v", installed, err)
	}
}

// The layout probe exits 1 for absence, as an engine that cannot run it does,
// so only the probe's printed answer may select the legacy layout.
func TestReadLayoutKeepsAStoppedContainerAnError(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "c"}
	stopped := core.CommandOutput{Status: 1, Stderr: []byte("Error response from daemon: container c is not running")}
	executor := &windowsExecutor{outputs: []core.CommandOutput{stopped}}
	if layout, err := ReadLayout(executor, locator, "/root/worker"); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("stopped container: layout %+v, error %v", layout, err)
	}
	executor = &windowsExecutor{outputs: []core.CommandOutput{{Status: 1, Stdout: []byte("absent\n")}}}
	if layout, err := ReadLayout(executor, locator, "/root/worker"); err != nil || layout != core.WorkerRootLayouts(false) {
		t.Fatalf("absent launch state: layout %+v, error %v", layout, err)
	}
}

// cmd.exe exits 1 when `cd /d "%USERPROFILE%"` fails, before where.exe runs,
// as where.exe does when it finds nothing: only the second may read as
// absence, for both callers of the probe.
func TestWindowsProbeReadsAbsenceOnlyAfterEnteringHome(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "win", Os: core.SshHostOsWindows}}
	failed := core.CommandOutput{Status: 1, Stderr: []byte("worker failed")}
	for _, tc := range []struct {
		name      string
		probe     core.CommandOutput
		present   bool
		wantError string
	}{
		{"cd failed", core.CommandOutput{Status: 1, Stderr: []byte("The system cannot find the path specified.\r\n")}, false, "cannot find the path"},
		{"absent", windowsAbsent, false, ""},
		{"present", core.CommandOutput{Stdout: []byte(core.WindowsHomeEntered + "\r\n")}, true, ""},
		{"where.exe error", core.CommandOutput{Status: 2, Stdout: []byte(core.WindowsHomeEntered + "\r\n"), Stderr: []byte("ERROR: Invalid pattern")}, false, "Invalid pattern"},
		{"ssh failed", core.CommandOutput{Status: 255, Stderr: []byte("Connection reset")}, false, "Connection reset"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &windowsExecutor{outputs: []core.CommandOutput{tc.probe}}
			layout, err := ReadLayout(executor, locator, `workers\abc`)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("layout %+v, error %v", layout, err)
				}
			} else if err != nil || layout != core.WorkerRootLayouts(tc.present) {
				t.Fatalf("layout %+v, error %v", layout, err)
			}
			if len(executor.commands) != 1 || !strings.Contains(executor.commands[0], "echo "+core.WindowsHomeEntered+"&& ") {
				t.Fatalf("commands: %q", executor.commands)
			}
			executor = &windowsExecutor{outputs: []core.CommandOutput{tc.probe}}
			unavailable, err := InstalledUnavailable(executor, locator, `workers\abc`, failed, nil)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("unavailable %v, error %v", unavailable, err)
				}
			} else if err != nil || unavailable == tc.present {
				t.Fatalf("unavailable %v, error %v", unavailable, err)
			}
		})
	}
}
