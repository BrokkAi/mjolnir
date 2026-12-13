package workerstaging

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type windowsFenceMissingExecutor struct {
	core.ProcessExecutor
	probeStatus int
}

func (e windowsFenceMissingExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	args := strings.Join(command.Args, " ")
	if strings.Contains(args, "read-launch") {
		return core.CommandOutput{Status: 1, Stderr: []byte("worker failed")}, nil
	}
	if strings.Contains(args, "where.exe") && strings.Contains(args, ":hel.exe") {
		return core.CommandOutput{Status: e.probeStatus}, nil
	}
	panic("unexpected command: " + args)
}

func TestWindowsMissingFenceWorkerIsLegacyOnlyWhenAbsent(t *testing.T) {
	locator := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &core.SshTarget{Destination: "windows", Os: core.SshHostOsWindows}}
	for _, tc := range []struct {
		status    int
		wantError bool
	}{{1, false}, {0, true}, {2, true}} {
		_, supported, err := ReadInstalledLaunchFence(windowsFenceMissingExecutor{probeStatus: tc.status}, locator, `C:\worker`)
		if supported || (err != nil) != tc.wantError {
			t.Fatalf("probe %d: supported %v, error %v", tc.status, supported, err)
		}
	}
}
