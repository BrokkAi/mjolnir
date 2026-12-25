//go:build linux

package core

import (
	"os/exec"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// A child that its wait owner collects while the reaper reads its stat is
// gone, not a failure: procfs reports such a read as ESRCH.
func TestOrphanReaperToleratesChildrenCollectedWhileItReadsThem(t *testing.T) {
	// Becoming a subreaper changes this process for good.
	if !InAProcessOfItsOwn(t) {
		return
	}
	if err := OrphansBecomeSubreaper(); err != nil {
		t.Fatal(err)
	}
	var stop atomic.Bool
	var spawners sync.WaitGroup
	failures := make(chan error, 16)
	for range 8 {
		spawners.Go(func() {
			for !stop.Load() {
				command := exec.Command("true")
				if err := spawnChild(command); err != nil {
					failures <- err
					return
				}
				if err := command.Wait(); err != nil {
					failures <- err
					return
				}
			}
		})
	}
	reaps := 0
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); reaps++ {
		if err := OrphansReapAdoptedChildren(); err != nil {
			stop.Store(true)
			spawners.Wait()
			t.Fatalf("reap %d: %v", reaps, err)
		}
	}
	stop.Store(true)
	spawners.Wait()
	close(failures)
	for err := range failures {
		t.Fatalf("a spawner failed: %v", err)
	}
	t.Logf("%d reaps", reaps)
}
