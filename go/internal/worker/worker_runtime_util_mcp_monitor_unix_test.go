//go:build unix

package worker

import (
	"fmt"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestMonitorExitOrdersGroupStopAndReaping(t *testing.T) {
	for _, test := range []struct {
		name               string
		watchFails, cancel bool
	}{
		{"observed exit", false, false},
		{"fallback descendant", true, false},
		{"stop during fallback", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			script := "sleep 30 & echo $!"
			if test.cancel {
				script += "; wait"
			}
			command := exec.Command("sh", "-c", script)
			stdout, stderr, group, err := startUserShell(t.Context(), command)
			if err != nil {
				t.Fatal(err)
			}
			defer stdout.Close()
			defer stderr.Close()
			signals := 0
			wait, stop := monitorExit(command, func() {
				signals++
				if _, found, err := processTableLookup(uint32(command.Process.Pid)); err != nil || !found {
					t.Errorf("leader already gone at group cleanup: %v", err)
				}
				group.Close()
			}, func(pid int) error {
				if test.watchFails {
					return syscall.EMFILE
				}
				return core.WaitForExitWithoutReaping(pid)
			})
			var descendant int
			if _, err := fmt.Fscanln(stdout, &descendant); err != nil {
				stop(true)
				t.Fatalf("reading descendant pid: %v (wait: %v)", err, wait())
			}
			done := make(chan error, 1)
			go func() { done <- wait() }()
			if test.cancel {
				select {
				case err := <-done:
					t.Fatalf("failed watch ended live monitor: %v", err)
				case <-time.After(2 * workerStopPollInterval):
					stop(true)
				}
			}
			select {
			case err := <-done:
				if (err != nil) != test.cancel {
					t.Errorf("monitor wait: %v, cancelled: %t", err, test.cancel)
				}
			case <-time.After(3 * time.Second):
				stop(true)
				t.Fatalf("monitor did not finish (wait after stop: %v)", <-done)
			}
			stop(true)
			if signals != 1 {
				t.Errorf("group signalled %d times", signals)
			}
			awaitMonitorDescendantExit(t, descendant)
		})
	}
}
