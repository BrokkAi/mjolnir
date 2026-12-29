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
	dead := deadStagingEntry(t)
	live, err := core.CreateSecretStaging()
	if err != nil {
		t.Fatal(err)
	}
	defer live.Drop()
	// The late read would report this error and authorize removing dead.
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
	listing := blockedStagingListing{started: make(chan struct{}), release: make(chan struct{})}
	var reads sync.WaitGroup
	done := make(chan struct{})
	go func() {
		defer close(done)
		core.TrackBlockingWork(ctx, &reads, func(ctx context.Context) struct{} {
			state.removeLeftoverStaging(ctx, listing)
			return struct{}{}
		})
	}()
	select {
	case <-listing.started:
	case <-done:
		t.Fatal("sweep exited without checking for staging children")
	case <-time.After(5 * time.Second):
		cancel()
		close(listing.release)
		t.Fatal("process listing never started")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("shutdown waited for the blocked process listing")
	}
	close(listing.release)
	<-done
	reads.Wait()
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
	if path, err := successor.scan(t.Context(), nil); err != nil || path != "" {
		t.Fatalf("successor warning: %q, %v", path, err)
	}
	if _, err := os.Stat(dead); !os.IsNotExist(err) {
		t.Fatalf("successor left dead staging: %v", err)
	}
	if _, err := os.Stat(live.Path); err != nil {
		t.Fatalf("successor removed live staging: %v", err)
	}
}

func TestStagingLogsProcessFailureOnceUntilRecovery(t *testing.T) {
	path := deadStagingEntry(t)
	var sweep stagingSweep
	state := RuntimeState{revisions: newRuntimeRevisions(0)}
	logs := captureLifecycleLogs(t)
	for cycle := 1; cycle <= 2; cycle++ {
		for range 2 {
			state.publishStagingWarning(sweep.scan(t.Context(), statusExecutor{status: 17}))
		}
		if state.stagingWarning.Load() == nil || strings.Count(logs.String(), "level=WARN") != cycle || !strings.Contains(logs.String(), "status 17") {
			t.Fatalf("expected a standing warning and one ps failure per outage, got %s", logs)
		}
		// A successful listing sees a child still using the same directory.
		state.publishStagingWarning(sweep.scan(t.Context(), statusExecutor{stdout: []byte(path)}))
		if state.stagingWarning.Load() != nil {
			t.Fatal("warning survived a successful listing")
		}
	}
}
