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
)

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
	// A late result would replace the previous warning with this error.
	unknown := filepath.Join(filepath.Dir(dead), "unknown")
	if err := os.Mkdir(unknown, 0o700); err != nil {
		t.Fatal(err)
	}
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	state.publishStagingWarning("previous", nil)
	before := state.stagingWarning.Load()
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
	var work sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		core.TrackBlockingWork(ctx, &work, func(ctx context.Context) struct{} {
			state.removeLeftoverStaging(ctx, executor, remove)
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
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("shutdown waited for blocked staging I/O")
	}
	finish()
	if state.stagingWarning.Load() != before || strings.Contains(logs.String(), "private staging") {
		t.Fatalf("canceled inspection changed the warning or logged: %s", logs)
	}
	if _, err := os.Stat(dead); err != nil {
		t.Fatalf("canceled inspection removed staging: %v", err)
	}
	if err := os.Remove(unknown); err != nil {
		t.Fatal(err)
	}
	var successor stagingSweep
	if path, err := successor.scan(t.Context(), nil, core.RemoveAllLeftover); err != nil || path != "" {
		t.Fatalf("successor warning: %q, %v", path, err)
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
	var sweep stagingSweep
	attempts := 0
	fail := func(string, core.Leftover) bool {
		attempts++
		return false
	}
	for _, status := range []int{0, 17, 0} {
		path, err := sweep.scan(t.Context(), statusExecutor{status: status}, fail)
		if status == 0 && (err != nil || path != dead) || status != 0 && err == nil {
			t.Fatalf("ps status %d: warning %q, %v", status, path, err)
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
	if path, err := sweep.scan(t.Context(), statusExecutor{}, fail); err == nil || path != other {
		t.Fatalf("partial inspection: warning %q, %v", path, err)
	}
	if err := os.Rename(unknown, dead); err != nil {
		t.Fatal(err)
	}
	if path, err := sweep.scan(t.Context(), statusExecutor{}, fail); err != nil || path != dead || attempts != 2 {
		t.Fatalf("complete inspection: warning %q, %v, %d attempts", path, err, attempts)
	}
}

func TestStagingLogsProcessFailureOnceUntilRecovery(t *testing.T) {
	path := deadStagingEntry(t)
	var sweep stagingSweep
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	logs := captureLifecycleLogs(t)
	for cycle := 1; cycle <= 2; cycle++ {
		for range 2 {
			state.publishStagingWarning(sweep.scan(t.Context(), statusExecutor{status: 17}, core.RemoveAllLeftover))
		}
		if state.stagingWarning.Load() == nil || strings.Count(logs.String(), "level=WARN") != cycle || !strings.Contains(logs.String(), "status 17") {
			t.Fatalf("expected a standing warning and one ps failure per outage, got %s", logs)
		}
		// A successful listing sees a child still using the same directory.
		state.publishStagingWarning(sweep.scan(t.Context(), statusExecutor{stdout: []byte(path)}, core.RemoveAllLeftover))
		if state.stagingWarning.Load() != nil {
			t.Fatal("warning survived a successful listing")
		}
	}
}
