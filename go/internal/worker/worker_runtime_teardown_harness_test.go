//go:build unix

package worker

import (
	"context"
	"sync"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A preparation that finished just as the worker stopped hands back a running
// harness. Stopping it ends its project tools install before the worker closes
// the relay: an install that outlived the close would report its result to a
// writer that is gone (#2750).
func TestStoppingAStartedPreparationEndsItsProjectToolsInstallBeforeTheRelayCloses(t *testing.T) {
	relay := NewRelayCell(rtMust(openRelay(t, t.TempDir(), "writer-test", "test")))
	installCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The install is held at its start until the test lets it go, or until it
	// is cancelled, as a real one waits on mise.
	resume := make(chan struct{})
	installer := &backgroundInstall{cancel: cancel, task: core.Spawn(func() struct{} {
		select {
		case <-resume:
		case <-installCtx.Done():
		}
		new(projectToolsInstall).run(installCtx, t.TempDir(), relay)
		return struct{}{}
	})}
	running := &runningHarness{
		projectTools: installer,
		acpShutdown:  func() {},
		eventAbort:   func() {},
		shellCleanup: new(sync.WaitGroup),
		eventTask:    core.Spawn(func() coordinatorResult { return coordinatorResult{} }),
		acpTask:      core.Spawn(func() error { return nil }),
	}
	prepared := core.Spawn(func() preparationOutcome { return preparationOutcomeStarted{Value: running} })
	<-prepared.Done()

	stopPreparation(func() {}, prepared)
	relay.Close()
	close(resume)
	if _, err := installer.task.Join(context.Background()); err != nil {
		t.Fatalf("the install outlived the relay: %v", err)
	}
}
