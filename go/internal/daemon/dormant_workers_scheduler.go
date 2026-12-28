package daemon

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func startDormantWorkerSweeps(shutdown context.Context) (*core.JoinHandle[async.Result[struct{}]], <-chan struct{}) {
	_, container := core.DaemonContainer()
	if _, named := core.InstanceName(); named || container {
		return nil, nil
	}
	task := resultTask(func() error {
		// Match the store's hourly maintenance interval.
		runDormantWorkerSweeps(shutdown, time.Hour, sweepDormantWorkers)
		return nil
	})
	return task, task.Done()
}

func runDormantWorkerSweeps(shutdown context.Context, interval time.Duration, sweep func(context.Context)) {
	if core.UpgradeWaitForStartupRecovery(shutdown) != nil {
		return
	}
	for shutdown.Err() == nil {
		if !core.UpgradeGate().WaitAfterDraining(shutdown) {
			// A closed gate precedes service shutdown. Stay supervised until then.
			<-shutdown.Done()
			return
		}
		if !runDormantWorkerSweep(shutdown, sweep) {
			// Retry an interrupted pass as soon as an abandoned drain lapses.
			continue
		}
		select {
		case <-shutdown.Done():
			return
		case <-time.After(interval):
		}
	}
}

func runDormantWorkerSweep(shutdown context.Context, sweep func(context.Context)) bool {
	ctx, cancel := context.WithCancel(shutdown)
	defer cancel()
	_, stop := cancelOnDrain(ctx, cancel)
	defer stop()
	if ctx.Err() != nil || core.UpgradeIsDraining() {
		return false
	}
	sweep(ctx)
	return ctx.Err() == nil
}
