// Port of the platform-independent tests in mj-cli/src/daemon/wait_exit.rs.

package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestSequentialWaiterDoesNotReuseAClaimedLockFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "waiter.lock")
	first, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	check(t, err)
	defer first.Close()
	observation, err := waiterStartObservation(first, path)
	check(t, err)
	if observation != core.WaiterStartAcquired {
		t.Fatalf("observation %v", observation)
	}
	_, err = fmt.Fprintf(first, "%d\n", os.Getpid())
	check(t, err)
	check(t, core.NewFileLock(first).Release())
	second, err := os.OpenFile(path, os.O_RDWR, 0)
	check(t, err)
	defer second.Close()
	observation, err = waiterStartObservation(second, path)
	check(t, err)
	if observation != core.WaiterStartOccupied {
		t.Fatalf("observation %v", observation)
	}
	if core.WaiterAtStart(observation) != core.WaiterDecisionExit {
		t.Fatal("a waiter spawned a second daemon for a claimed launch")
	}
	check(t, core.NewFileLock(second).Release())
}
