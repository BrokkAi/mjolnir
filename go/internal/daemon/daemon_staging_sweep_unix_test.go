//go:build unix

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerlaunch"
)

func (s *stagingSweep) useListing(executor core.CommandExecutor) {
	s.check = func(_ core.CommandExecutor, paths []string) ([]string, []string, error) {
		return workerlaunch.CheckStagingChildren(executor, paths)
	}
}

type blockedStagingListing struct {
	statusExecutor
	started chan struct{}
	release chan struct{}
}

func (p blockedStagingListing) Execute(*core.CommandSpec) (core.CommandOutput, error) {
	close(p.started)
	<-p.release
	return core.CommandOutput{}, nil
}

func TestStagingShutdownLeavesBlockedInspectionForSuccessor(t *testing.T) {
	testBlockedStagingShutdown(t, false)
}

func TestStagingShutdownLeavesBlockedRemovalForSuccessor(t *testing.T) {
	testBlockedStagingShutdown(t, true)
}

func testBlockedStagingShutdown(t *testing.T, blockRemoval bool) {
	t.Helper()
	dead := deadStagingEntry(t)
	live, err := core.CreateSecretStaging()
	if err != nil {
		t.Fatal(err)
	}
	defer live.Drop()
	// The inspection error must be visible even while the next step blocks.
	unknown := filepath.Join(filepath.Dir(dead), "unknown")
	if err := os.Mkdir(unknown, 0o700); err != nil {
		t.Fatal(err)
	}
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	logs := captureLifecycleLogs(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	var executor core.CommandExecutor = blockedStagingListing{started: started, release: release}
	remove := core.RemoveAllLeftover
	if blockRemoval {
		executor = statusExecutor{}
		remove = func(string, core.Leftover) bool {
			close(started)
			<-release
			return false
		}
	}
	sweep := newStagingSweep()
	sweep.useListing(executor)
	sweep.remove = remove
	var work sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		core.TrackBlockingWork(ctx, &work, func(ctx context.Context) struct{} {
			state.removeLeftoverStaging(ctx, sweep)
			return struct{}{}
		})
	}()
	finish := sync.OnceFunc(func() {
		cancel()
		close(release)
		<-done
		work.Wait()
	})
	t.Cleanup(finish)
	select {
	case <-started:
	case <-done:
		t.Fatal("sweep exited before blocking")
	case <-time.After(5 * time.Second):
		t.Fatal("sweep never reached the blocked operation")
	}
	before := state.stagingWarning.Load()
	if before == nil || !strings.Contains(before.English(), "Could not check") {
		t.Error("inspection error hidden by blocked I/O")
	}
	priorLogs := logs.String()
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("shutdown waited for blocked staging I/O")
	}
	finish()
	if state.stagingWarning.Load() != before || logs.String() != priorLogs {
		t.Fatalf("canceled inspection changed the warning or logged: %s", logs)
	}
	if _, err := os.Stat(dead); err != nil {
		t.Fatalf("canceled inspection removed staging: %v", err)
	}
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	successor := newStagingSweep()
	successor.scan(t.Context(), &state)
	if warning := state.stagingWarning.Load(); warning != nil {
		t.Fatalf("successor warning: %q", warning.English())
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("successor left dead staging: %v", err)
	}
	if _, err := os.Stat(live.Path); err != nil {
		t.Fatalf("successor removed live staging: %v", err)
	}
}

func TestStagingIncompleteScanRetainsFailedRemovals(t *testing.T) {
	dead := deadStagingEntry(t)
	sweep := newStagingSweep()
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	attempts := 0
	sweep.remove = func(string, core.Leftover) bool {
		attempts++
		return false
	}
	for _, status := range []int{0, 17, 0} {
		sweep.useListing(statusExecutor{status: status})
		sweep.scan(t.Context(), &state)
		if (sweep.lastErr == "") != (status == 0) || state.stagingWarning.Load() == nil {
			t.Fatalf("ps status %d: unexpected inspection result %q", status, sweep.lastErr)
		}
	}
	if attempts != 1 {
		t.Fatalf("retried a failed removal after an incomplete listing: %d attempts", attempts)
	}

	// A partial inventory can also find a new failed removal while
	// missing the old one. The next complete scan must remember both.
	unknown := filepath.Join(filepath.Dir(dead), "unknown")
	if err := os.Rename(dead, unknown); err != nil {
		t.Fatal(err)
	}
	other := dead + "5"
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	sweep.scan(t.Context(), &state)
	if sweep.lastErr == "" || !sweep.unremoved[other] {
		t.Fatal("partial inspection missed new removal failure")
	}
	if err := os.Rename(unknown, dead); err != nil {
		t.Fatal(err)
	}
	sweep.scan(t.Context(), &state)
	if sweep.lastErr != "" || !sweep.unremoved[dead] || attempts != 2 {
		t.Fatalf("complete inspection: %q, %d attempts", sweep.lastErr, attempts)
	}
}

func TestStagingLogsProcessFailureOnceUntilRecovery(t *testing.T) {
	path := deadStagingEntry(t)
	sweep := newStagingSweep()
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	logs := captureLifecycleLogs(t)
	for cycle := 1; cycle <= 2; cycle++ {
		sweep.useListing(statusExecutor{status: 17})
		for range 2 {
			sweep.scan(t.Context(), &state)
		}
		if state.stagingWarning.Load() == nil || strings.Count(logs.String(), "level=WARN") != cycle || !strings.Contains(logs.String(), "status 17") {
			t.Fatalf("expected a standing warning and one ps failure per outage, got %s", logs)
		}
		// A successful listing sees a child still using the same directory.
		sweep.useListing(statusExecutor{stdout: []byte(path)})
		sweep.scan(t.Context(), &state)
		if state.stagingWarning.Load() != nil {
			t.Fatal("warning survived a successful listing")
		}
	}
}
