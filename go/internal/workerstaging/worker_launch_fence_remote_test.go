package workerstaging

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type windowsFenceMissingExecutor struct {
	core.ProcessExecutor
	probe core.CommandOutput
}

func (e windowsFenceMissingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(command.Args, " ")
	if strings.Contains(args, "read-launch") {
		return core.CommandOutput{Status: 1, Stderr: []byte("worker failed")}, nil
	}
	if strings.Contains(args, "where.exe") && strings.Contains(args, ":hel.exe") {
		return e.probe, nil
	}
	panic("unexpected command: " + args)
}

func TestWindowsMissingFenceWorkerIsLegacyOnlyWhenAbsent(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	entered := []byte(core.WindowsHomeEntered + "\r\n")
	for _, tc := range []struct {
		probe     core.CommandOutput
		wantError bool
	}{
		{core.CommandOutput{Status: 1, Stdout: entered}, false},
		{core.CommandOutput{Stdout: entered}, true},
		{core.CommandOutput{Status: 2, Stdout: entered}, true},
		// A failed `cd` into the profile directory (#2947).
		{core.CommandOutput{Status: 1}, true},
	} {
		_, supported, err := ReadInstalledLaunchFence(windowsFenceMissingExecutor{probe: tc.probe}, locator, `C:\worker`)
		if supported || (err != nil) != tc.wantError {
			t.Fatalf("probe %+v: supported %v, error %v", tc.probe, supported, err)
		}
	}
}

type cutoverWindowsExecutor struct {
	core.ProcessExecutor
	calls    []string
	old      bool
	occupied bool
}

func (e *cutoverWindowsExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(command.Args, " ")
	e.calls = append(e.calls, args)
	if strings.Contains(args, "where.exe") {
		return core.CommandOutput{}, nil
	}
	if strings.Contains(args, "read-launch") {
		return core.CommandOutput{Stdout: []byte(`{"revision":1,"state":"cutover"}`)}, nil
	}
	if strings.Contains(args, "finish-cutover") {
		if e.old && !strings.Contains(args, "prepared.exe") {
			return core.CommandOutput{Status: 2, Stderr: []byte("unrecognized subcommand")}, nil
		}
		if e.occupied {
			return core.CommandOutput{Stdout: []byte("occupied")}, nil
		}
		return core.CommandOutput{Stdout: []byte("published")}, nil
	}
	panic("unexpected command: " + args)
}
func TestSettledWindowsCutoverUsesPreparedOnlyWhenNeeded(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		name          string
		old, occupied bool
		prepared      string
		wantError     bool
		preparedUsed  bool
	}{
		{name: "installed", prepared: `C:\prepared.exe`},
		{name: "old with prepared", old: true, prepared: `C:\prepared.exe`, preparedUsed: true},
		{name: "old without prepared", old: true, wantError: true},
		{name: "occupied", occupied: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor := &cutoverWindowsExecutor{old: tc.old, occupied: tc.occupied}
			layout, err := SettledWorkerRootLayout(executor, locator, `C:\worker`, tc.prepared)
			if (err != nil) != tc.wantError || (!tc.wantError && !layout.RequireLaunchID) {
				t.Fatalf("layout=%+v err=%v", layout, err)
			}
			used := false
			for _, call := range executor.calls {
				if strings.Contains(call, "finish-cutover") && strings.Contains(call, "prepared.exe") {
					used = true
				}
			}
			if used != tc.preparedUsed {
				t.Fatalf("commands: %v", executor.calls)
			}
		})
	}
}
