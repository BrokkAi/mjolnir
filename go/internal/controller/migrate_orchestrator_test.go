// Port of the `#[cfg(test)]` module of mj-controller/src/migrate/orchestrator.rs.

package controller

import (
	"io"
	"math"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestStagedBytesCountTowardSpaceAndRecoveryIsNotBlocked(t *testing.T) {
	number := func(value uint64) *uint64 { return &value }
	if err := checkMigrationSpace("data", number(40), 60, 100, false); err != nil {
		t.Fatal(err)
	}
	if err := checkMigrationSpace("data", number(40), 59, 100, false); err == nil {
		t.Fatal("a shortfall of one byte was accepted")
	}
	if err := checkMigrationSpace("data", number(0), 0, 100, true); err != nil {
		t.Fatal(err)
	}
	if err := checkMigrationSpace("data", number(math.MaxUint64-1), 2, math.MaxUint64, false); err != nil {
		t.Fatal(err)
	}
	if err := checkMigrationSpace("data", nil, 0, math.MaxUint64, false); err != nil {
		t.Fatal(err)
	}
}

func TestBareRemoteCommandAddsInstallerPathsAfterTheSessionPath(t *testing.T) {
	line := MigrationRemoteCommandLine("mj", []string{"mj", "migrate-receive"})
	if !strings.Contains(line, `PATH="$PATH:$HOME/.local/bin:$HOME/.cargo/bin";`) {
		t.Fatal(line)
	}
	if !strings.Contains(line, `exec "$@"`) {
		t.Fatal(line)
	}
	if !strings.HasSuffix(line, " 'mj' 'migrate-receive'") {
		t.Fatal(line)
	}
	explicit := []string{"/opt/mj/bin/mj"}
	if got, want := MigrationRemoteCommandLine(explicit[0], explicit), core.RemoteCommandLine(explicit); got != want {
		t.Fatalf("explicit path command = %q, want %q", got, want)
	}
}

func TestUncertainMigrationNamesTheDestinationInstance(t *testing.T) {
	t.Setenv(core.InstanceEnv, "source")
	for instance, want := range map[string]string{"": "mj daemon status", "-dest": "mj --instance=-dest daemon status"} {
		plan := SenderPlan{destinationInstance: instance}
		if err := plan.uncertain(io.ErrUnexpectedEOF); !strings.Contains(err.Error(), "`"+want+"`") {
			t.Errorf("destination %q: %v", instance, err)
		}
	}
}

func TestMigrationDestinationSpace(t *testing.T) {
	const gib = 1 << 30
	bytes := func(n uint64) *uint64 { return &n }
	shared := func(data, config *uint64) HelloAck {
		return HelloAck{DataDir: "/data", ConfigDir: "/config", SharedRoots: true,
			AvailableBytesData: data, AvailableBytesConfig: config}
	}
	ten, twelve := bytes(10*gib), bytes(12*gib)
	equal := shared(ten, ten)
	equal.SharedRoots = false
	equal.ConfigDir = equal.DataDir
	staged := shared(ten, ten)
	staged.StagedBytesData, staged.StagedBytesConfig = gib, gib
	overflow := shared(bytes(1), bytes(1))
	overflow.StagedBytesData, overflow.StagedBytesConfig = math.MaxUint64-1, 2
	distinct := shared(ten, ten)
	distinct.SharedRoots = false

	for _, tc := range []struct {
		name              string
		hello             HelloAck
		data, config      uint64
		resuming, wantErr bool
	}{
		{"reported shared roots", shared(ten, ten), 7 * gib, 5 * gib, false, true},
		{"equal paths without flag", equal, 7 * gib, 5 * gib, false, true},
		{"exact fit", shared(twelve, twelve), 7 * gib, 5 * gib, false, false},
		{"smaller data reading", shared(ten, twelve), 7 * gib, 5 * gib, false, true},
		{"smaller config reading", shared(twelve, ten), 7 * gib, 5 * gib, false, true},
		{"only data known", shared(ten, nil), 7 * gib, 5 * gib, false, true},
		{"only config known", shared(nil, ten), 7 * gib, 5 * gib, false, true},
		{"both unknown", shared(nil, nil), 7 * gib, 5 * gib, false, false},
		{"both staged credits", staged, 7 * gib, 5 * gib, false, false},
		{"one byte short after credits", staged, 7 * gib, 5*gib + 1, false, true},
		{"staged sum saturates", overflow, math.MaxUint64 - 1, 1, false, false},
		{"required sum saturates", shared(ten, ten), math.MaxUint64, 1, false, true},
		{"recovery", shared(ten, ten), 7 * gib, 5 * gib, true, false},
		{"distinct budgets", distinct, 7 * gib, 5 * gib, false, false},
		{"distinct data short", distinct, 10*gib + 1, 0, false, true},
		{"distinct config short", distinct, 0, 10*gib + 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.hello.checkSpace(tc.data, tc.config, tc.resuming); (err != nil) != tc.wantErr {
				t.Fatalf("checkSpace() error = %v, wantErr %t", err, tc.wantErr)
			}
		})
	}
}

func TestSourceSSHArgAliases(t *testing.T) {
	home := t.TempDir()
	layout := migrationSourceLayout{dataDir: filepath.Join(home, "data"), configDir: filepath.Join(home, "config"), shared: true}
	for _, args := range [][]string{{"-i", "~/data/ec2/key"}, {"-o", "UserKnownHostsFile=~/data/ec2/hosts"}} {
		requireErrorContains(t, layout.checkSourceSSHArgs(args, home, HelloAck{}), "data directory alias")
		requireNoError(t, layout.checkSourceSSHArgs(args, home, HelloAck{reportsSharedRoots: true}))
	}
}

func TestNamedUserKnownHostsStayWithSSH(t *testing.T) {
	home := t.TempDir()
	for _, shared := range []bool{false, true} {
		layout := migrationSourceLayout{dataDir: filepath.Join(home, "data"), configDir: filepath.Join(home, "config"), shared: shared}
		ssh := core.SshConnection{ExtraArgs: []string{"-o", "UserKnownHostsFile=~alice/.ssh/known_hosts"}}
		requireNoError(t, layout.checkSourceSSHArgs(ssh.ExtraArgs, home, HelloAck{}))
		copied, err := copiedSSHCredentials(&ssh, layout, home)
		requireNoError(t, err)
		if copied {
			t.Fatal("named-user known-hosts file marked for copying")
		}

		ssh.ExtraArgs = append(ssh.ExtraArgs, "-o", "UserKnownHostsFile=~/data/ec2/hosts")
		copied, err = copiedSSHCredentials(&ssh, layout, home)
		requireNoError(t, err)
		if copied != shared {
			t.Errorf("shared=%t: copied=%t", shared, copied)
		}
		err = layout.checkSourceSSHArgs(ssh.ExtraArgs, home, HelloAck{})
		if shared {
			requireErrorContains(t, err, "data directory alias")
		} else {
			requireNoError(t, err)
		}
		requireNoError(t, layout.checkSourceSSHArgs(ssh.ExtraArgs, home, HelloAck{reportsSharedRoots: true}))
	}
}
