// Port of the `#[cfg(test)]` module of mj-controller/src/migrate/orchestrator.rs.

package controller

import (
	"math"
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
