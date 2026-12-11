package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// prepareWindowsCleanupTree inventories hosts under short database admission,
// then probes and publishes outside admission and worker permits.
func windowsCleanupHosts(ctx context.Context, sessionID string) ([]core.TargetsTargetLocator, error) {
	return blocking(ctx, func() ([]core.TargetsTargetLocator, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		seenEnvironments := map[string]bool{}
		seenHosts := map[string]bool{}
		var locators []core.TargetsTargetLocator
		collect := func(locator *core.TargetsTargetLocator) {
			windows, ok := targets.WindowsTargetOf(locator)
			if !ok || windows.Local() {
				return
			}
			key := fmt.Sprintf("%#v", *windows.SSH)
			if !seenHosts[key] {
				seenHosts[key] = true
				locators = append(locators, *locator)
			}
		}
		pending := []string{sessionID}
		for len(pending) != 0 {
			id := pending[0]
			pending = pending[1:]
			if seen[id] {
				continue
			}
			seen[id] = true
			children, err := store.ListSubagentIDs(id)
			if err != nil {
				return nil, err
			}
			pending = append(pending, children...)
			environments, err := store.WorkerEnvironments(id)
			if err != nil {
				return nil, err
			}
			for _, environment := range environments {
				if seenEnvironments[environment.ID] {
					continue
				}
				seenEnvironments[environment.ID] = true
				placement := environment.Placement
				if placement.Target != nil {
					locator, err := targets.RecordedBackendLocator(placement.Target, environment.OwnerSessionID, placement.TargetTemplateID, placement.Runtime, placement.MachineID, &loaded.Config)
					if err != nil {
						slog.Warn("could not resolve target for Windows cleanup preparation", "session_id", id, "error", err)
					} else {
						collect(&locator)
					}
				}
				workers, err := store.EnvironmentWorkers(environment.ID)
				if err != nil {
					return nil, err
				}
				for _, worker := range workers {
					locator, err := targets.RecordedBackendLocator(worker.Target, worker.SessionID, worker.TargetTemplateID, worker.Runtime, worker.MachineID, &loaded.Config)
					if err != nil {
						slog.Warn("could not resolve target for Windows cleanup preparation", "session_id", id, "error", err)
					} else {
						collect(&locator)
					}
				}
			}
			session := loaded.State.Sessions.GetShared(id)
			if session != nil && (session.Target != nil || session.ProjectDirectory != nil) {
				locator, err := controller.RawLaunchRecordBackend(session, &loaded.Config)
				if err != nil {
					slog.Warn("could not resolve target for Windows cleanup preparation", "session_id", id, "error", err)
				} else {
					collect(&locator)
				}
			}
		}
		return locators, nil
	})
}

func prepareWindowsCleanupTree(ctx context.Context, sessionID string) error {
	locators, err := windowsCleanupHosts(ctx, sessionID)
	if err != nil {
		return err
	}
	return prepareWindowsCleanupHosts(ctx, locators)
}

func prepareWindowsCleanupTreeControlled(ctx context.Context, sessionID string, control *LifecycleControl) error {
	locators, err := windowsCleanupHosts(ctx, sessionID)
	if err != nil {
		return err
	}
	return prepareWindowsCleanupHostsControlled(ctx, locators, control)
}

func prepareWindowsCleanupHostsControlled(ctx context.Context, locators []core.TargetsTargetLocator, control *LifecycleControl) error {
	executor := control.executor().WithCancellation(ctx)
	err := prepareWindowsCleanupHostsUsing(ctx, locators, executor)
	if err != nil {
		return err
	}
	if executor.CancellationRequested() {
		return errors.New("operation cancelled while preparing Windows cleanup")
	}
	return nil
}

// Preparation is restartable and may wait for an upload or store lock. It
// must not hold upgrade admission; cancellation stops its subprocesses.
func prepareWindowsCleanupHosts(ctx context.Context, locators []core.TargetsTargetLocator) error {
	if len(locators) == 0 {
		return nil
	}
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
	return prepareWindowsCleanupHostsUsing(ctx, locators, executor)
}

func prepareWindowsCleanupHostsUsing(ctx context.Context, locators []core.TargetsTargetLocator, executor core.CommandExecutor) error {
	_, err := core.SpawnBlockingIn(ctx, func() struct{} {
		for i := range locators {
			if err := workerstaging.PrepareWindowsCleanupWorker(executor, &locators[i]); err != nil {
				// The target-loss and cleanup policies decide what an unreachable host
				// means. Preparation must not prevent destroying a lost target.
				slog.Warn("could not prepare Windows cleanup worker", "error", err)
			}
			if ctx.Err() != nil || executor.CancellationRequested() {
				break
			}
		}
		return struct{}{}
	}).Join(ctx)
	return err
}

// afterStartupWindowsCleanupRecovery waits without admission and abandons
// preparation on shutdown or handoff. The durable intent remains for the
// next daemon when it cannot run.
func afterStartupWindowsCleanupRecovery(ctx, shutdown context.Context, work func(context.Context) error) error {
	recoveryCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(shutdown, cancel)()
	drained, stopWatching := watchDraining(recoveryCtx, true)
	defer stopWatching()
	if !waitForStartupRecoveryUnlessStopped(recoveryCtx, shutdown, drained) {
		return context.Canceled
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-drained:
			cancel()
		case <-done:
		case <-recoveryCtx.Done():
		}
	}()
	return work(recoveryCtx)
}
