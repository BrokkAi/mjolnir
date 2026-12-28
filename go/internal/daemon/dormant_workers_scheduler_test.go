package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDormantWorkerSweepsWaitBetweenPasses(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	const interval = 10 * time.Millisecond
	var passes []time.Time
	runDormantWorkerSweeps(ctx, interval, func(context.Context) {
		passes = append(passes, time.Now())
		if len(passes) == 2 {
			cancel()
		}
	})
	if len(passes) != 2 || passes[1].Sub(passes[0]) < interval {
		t.Fatalf("expected two sweeps at least %v apart, got %v", interval, passes)
	}
}

func TestDormantWorkerSweepResumesAfterDrainLapses(t *testing.T) {
	// Observe only this sweep's admissions and keep the real-time drain
	// timestamp out of tests that use a virtual clock.
	if isolateRuntimeFeedTest(t, daemonTestsModule) {
		return
	}
	gate := core.UpgradeGate()
	defer gate.ExpireDrainForTest()
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	started := make(chan context.Context)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDormantWorkerSweeps(ctx, time.Hour, func(pass context.Context) {
			select {
			case started <- pass:
				<-pass.Done()
			case <-pass.Done():
			}
		})
	}()
	next := func() context.Context {
		t.Helper()
		select {
		case pass := <-started:
			return pass
		case <-ctx.Done():
			t.Fatal("waiting for sweep")
			return nil
		}
	}
	first := next()
	if labels := gate.ActiveLabels(); len(labels) != 0 {
		t.Fatalf("unexpected admission during sweep: %v", labels)
	}
	gate.BeginDraining()
	select {
	case <-first.Done():
	case <-ctx.Done():
		t.Fatal("drain did not interrupt the sweep")
	}
	gate.ExpireDrainForTest()
	second := next()
	if second.Err() != nil {
		t.Fatal("resumed sweep already cancelled")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(daemonTestWait):
		t.Fatal("shutdown did not stop the sweep")
	}
}

func TestNamedDaemonDoesNotStartDormantWorkerSweeps(t *testing.T) {
	t.Setenv(core.InstanceEnv, "named")
	if task, done := startDormantWorkerSweeps(t.Context()); task != nil || done != nil {
		t.Fatal("named daemon started cross-instance collection")
	}
}
