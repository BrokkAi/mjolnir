//go:build unix

package targets

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A full disk must be recognised on a host that does not use English (#2578).
func TestSuspendRecordOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	for _, inContainer := range []bool{false, true} {
		t.Run(map[bool]string{false: "host", true: "container"}[inContainer], func(t *testing.T) {
			host := NewFullDiskHost(t)
			locator, full := host.Bare(), host.Home
			if inContainer {
				locator, full = host.Container(), WholeHost
			}
			err := OperationsFor(locator, nil).WriteSuspendRecord(core.ProcessExecutor{}, FullDiskSession, host.Home+"/worker", "record.json", true)
			host.CheckRecorded(t, err, full)
		})
	}
}

// A failure over SSH is recorded against the login that ran the command, even
// though the executor has leased the command's SSH session by the time the
// command finishes, and another login of the host stays writable.
func TestAFullDiskNamingNoPathHoldsOnlyTheLoginThatRanTheCommand(t *testing.T) {
	host := NewFullDiskHost(t)
	err := OperationsFor(host.Container(), nil).WriteSuspendRecord(core.ProcessExecutor{}, FullDiskSession, host.Home+"/worker", "record.json", true)
	host.CheckRecorded(t, err, WholeHost)
	if EnsureRoom(host.Bare(), host.Home+"/x", 0, "write") == nil {
		t.Error("the login that ran the failed command is not held")
	}
	other := host.Bare()
	other.SSH = host.Other
	storageMustHaveRoom(t, EnsureRoom(other, host.Home+"/x", 0, "write"))
}

// A command that was sent as JSON before it ran is charged to its connection
// as well: the SSH session it carries is read back, and the executor leases it
// before the command finishes.
func TestAFullDiskFailureOfACommandReadFromJSONIsChargedToItsConnection(t *testing.T) {
	host := NewFullDiskHost(t)
	command := core.SSHCommandOwned(core.SshTrafficClassControl, host.SSH, []string{"sh", "-c", "LC_ALL=C cat > out"})
	data, err := json.Marshal(command)
	if err != nil {
		t.Fatal(err)
	}
	var restored core.CommandSpec
	if err := json.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	output, err := core.ProcessExecutor{}.Execute(&restored)
	if err != nil || output.Status == 0 {
		t.Fatalf("the write on the full disk did not fail: status %d, err %v", output.Status, err)
	}
	host.CheckHeld(t, WholeHost)
}

// `tar` translates the full disk too (#2599).
func TestContainerControlStateOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	for name, transfer := range map[string]func(*RetainedContainer, core.CommandExecutor) error{
		"capture": (*RetainedContainer).CaptureControlState,
		"restore": (*RetainedContainer).RestoreControlState,
	} {
		t.Run(name, func(t *testing.T) {
			host := NewFullDiskHost(t)
			// macOS has no flock, which the container's image provides.
			bin := t.TempDir()
			core.InstallScriptOnlyFake(bin, "flock", "shift 2\nexec \"$@\"\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			plan := ContainerUpgradeTestPlan(FullDiskSession)
			plan.Locator = *host.Container()
			plan.controlState = &controlState{Root: "/var/lib/hel/root", StagingDirectory: "/var/lib/hel/stage", Excludes: []string{}}
			host.CheckRecorded(t, transfer(&plan, core.ProcessExecutor{}), WholeHost)
		})
	}
}

// `cp` translates the full disk too (#2599).
func TestManagedCopyOntoAFullForeignLanguageDiskIsRecorded(t *testing.T) {
	host := NewFullDiskHost(t)
	target := core.ManagedWorktreeTargetSsh{Destination: host.SSH.Destination}
	err := CopyFileOnManagedTarget(core.ProcessExecutor{}, target, host.Home+"/from", host.Home+"/to", "copy a file")
	host.CheckRecorded(t, err, host.Home)
}
