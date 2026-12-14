package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// waitWindowsPreparation keeps the blocking task owned until its target work
// has stopped and reaped its subprocesses, even if the caller cancels.
func waitWindowsPreparation[T any](ctx context.Context, work func() T) (T, error) {
	return core.SpawnBlockingIn(ctx, work).Join(context.WithoutCancel(ctx))
}

// windowsCreateHosts includes both the old placements to retire and the
// destination that a recovering owned create will reserve.
type windowsCreateHostInventory struct {
	recorded    []core.TargetsTargetLocator
	prospective *core.TargetsTargetLocator
}

func windowsCreateHosts(ctx context.Context, sessionID string) (windowsCreateHostInventory, error) {
	recorded, err := windowsCleanupHosts(ctx, sessionID)
	if err != nil {
		return windowsCreateHostInventory{}, err
	}
	prospective, err := blocking(ctx, func() (*core.TargetsTargetLocator, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		return windowsCreateDestination(&loaded, sessionID), nil
	})
	if err != nil {
		return windowsCreateHostInventory{}, err
	}
	return windowsCreateHostInventory{recorded: recorded, prospective: prospective}, nil
}

func windowsCreateDestination(loaded *controller.Controller, sessionID string) *core.TargetsTargetLocator {
	session := loaded.State.Sessions.GetShared(sessionID)
	owns, known := loaded.State.OwnsEnvironment(sessionID)
	if session == nil || !known || !owns {
		return nil
	}
	template, ok := loaded.Config.Targets[session.TargetTemplateID].(core.TargetTemplateSshBare)
	if !ok || template.SSH.Os != core.SshHostOsWindows {
		return nil
	}
	ssh := core.SshTargetFromSshConnection(&template.SSH)
	return &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}
}

func (h windowsCreateHostInventory) empty() bool {
	return len(h.recorded) == 0 && h.prospective == nil
}

func prepareWindowsCreateHosts(ctx context.Context, hosts windowsCreateHostInventory, control *LifecycleControl) error {
	executor := control.executor().WithCancellation(ctx)
	recorded := make([]core.TargetsTargetLocator, 0, len(hosts.recorded))
	for _, host := range hosts.recorded {
		if hosts.prospective == nil || !reflect.DeepEqual(host.SSH, hosts.prospective.SSH) {
			recorded = append(recorded, host)
		}
	}
	if err := prepareWindowsCleanupHostsUsing(ctx, recorded, executor); err != nil {
		return err
	}
	if executor.CancellationRequested() {
		return fmt.Errorf("%w while preparing Windows cleanup", core.ErrOperationCancelled)
	}
	if hosts.prospective != nil {
		result, err := waitWindowsPreparation(ctx, func() error {
			return workerstaging.PrepareWindowsCleanupWorker(ctx, executor, hosts.prospective)
		})
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if result != nil {
			return fmt.Errorf("prepare Windows launch destination: %w", result)
		}
	}
	if executor.CancellationRequested() {
		return fmt.Errorf("%w while preparing Windows launch", core.ErrOperationCancelled)
	}
	return nil
}

func sameWindowsCreateDestination(a, b windowsCreateHostInventory) bool {
	return reflect.DeepEqual(a.prospective, b.prospective)
}

func prepareRecoveringCreateHosts(ctx context.Context, session *core.SessionRecord, hosts windowsCreateHostInventory, control *LifecycleControl) (windowsCreateHostInventory, error) {
	sessionID := session.ID
	for {
		checked, err := loadPreparedCreateController(ctx, sessionID, hosts)
		if errors.Is(err, errWindowsCreateDestinationChanged) {
			hosts, err = windowsCreateHosts(ctx, sessionID)
			if err == nil {
				continue
			}
		}
		if err != nil {
			return hosts, err
		}
		if err := checked.ValidateProvisioningTargetAccess(session); err != nil {
			return hosts, err
		}
		prepareErr := prepareWindowsCreateHosts(ctx, hosts, control)
		if ctx.Err() != nil {
			return hosts, ctx.Err()
		}
		if control.executor().CancellationRequested() {
			return hosts, fmt.Errorf("%w while preparing Windows launch", core.ErrOperationCancelled)
		}
		current, err := windowsCreateHosts(ctx, sessionID)
		if err != nil {
			return hosts, err
		}
		if sameWindowsCreateDestination(hosts, current) {
			if prepareErr == nil && core.TestHooksEnabled() {
				if err := core.ReachTestHook("windows_create_prepared"); err != nil {
					return hosts, err
				}
			}
			return hosts, prepareErr
		}
		hosts = current
	}
}

var errWindowsCreateDestinationChanged = errors.New("Windows launch destination changed during preparation")

// Verify the prospective destination before carrying its prepared settings forward.
func loadPreparedCreateController(ctx context.Context, sessionID string, hosts windowsCreateHostInventory) (*controller.Controller, error) {
	loaded, err := blocking(ctx, controller.ControllerLoad)
	if err != nil {
		return nil, err
	}
	current := windowsCreateHostInventory{prospective: windowsCreateDestination(&loaded, sessionID)}
	if !sameWindowsCreateDestination(hosts, current) {
		return nil, errWindowsCreateDestinationChanged
	}
	return &loaded, nil
}

type windowsPreparationResult[T any] struct {
	value T
	err   error
}

// prepareWindowsBeforeAdmission owns restartable target work until its subprocesses exit.
func prepareWindowsBeforeAdmission[T any](ctx context.Context, shutdown context.Context, cancelled *atomic.Bool, timeout time.Duration, bestEffort bool, step func(context.Context, core.CancellableProcessExecutor) (T, error)) (T, error) {
	prepCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if shutdown != nil {
		defer context.AfterFunc(shutdown, cancel)()
	}
	draining, stop := cancelOnDrain(prepCtx, cancel)
	defer stop()
	if cancelled == nil {
		cancelled = new(atomic.Bool)
	}
	executor := core.NewCancellableProcessExecutor(cancelled).WithCancellation(prepCtx).WithShutdownCancellation(shutdown)
	if timeout > 0 {
		executor = executor.WithDeadline(timeout)
	}
	result, joinErr := waitWindowsPreparation(prepCtx, func() windowsPreparationResult[T] {
		value, err := step(prepCtx, executor)
		return windowsPreparationResult[T]{value: value, err: err}
	})
	handoff := core.UpgradeIsDraining()
	select {
	case <-draining:
		handoff = true
	default:
	}
	if handoff {
		return result.value, core.UpgradeHandoffWaitingRefusal()
	}
	if joinErr != nil {
		return result.value, joinErr
	}
	if prepCtx.Err() != nil {
		return result.value, prepCtx.Err()
	}
	if result.err != nil && bestEffort && !errors.Is(result.err, context.Canceled) && !errors.Is(result.err, context.DeadlineExceeded) && !errors.Is(result.err, core.ErrOperationCancelled) && !core.IsRuntimeShuttingDown(result.err) {
		slog.Warn("could not prepare Windows cleanup worker", "error", result.err)
		return result.value, nil
	}
	return result.value, result.err
}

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

// prepareOrphanWindowsCleanupUnlessDraining prepares outside admission and
// abandons the upload on a daemon handoff, which the recovery request then
// reports as retryable.
func prepareOrphanWindowsCleanupUnlessDraining(ctx context.Context, sessionID, targetID string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	drained, stop := watchDraining(ctx, true)
	defer stop()
	go func() {
		select {
		case <-drained:
			cancel()
		case <-ctx.Done():
		}
	}()
	if core.UpgradeIsDraining() {
		return core.UpgradeHandoffWaitingRefusal()
	}
	err := prepareOrphanWindowsCleanup(ctx, sessionID, targetID)
	if core.UpgradeIsDraining() {
		return core.UpgradeHandoffWaitingRefusal()
	}
	return err
}

func prepareOrphanWindowsCleanup(ctx context.Context, sessionID, targetID string) error {
	loaded, err := controller.ControllerLoad()
	if err != nil {
		return err
	}
	template, ok := loaded.Config.Targets[targetID].(core.TargetTemplateSshBare)
	if !ok || template.SSH.Os != core.SshHostOsWindows {
		return nil
	}
	targetHost := func() core.TargetsTargetLocator {
		ssh := core.SshTargetFromSshConnection(&template.SSH)
		return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh}
	}
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(ctx)
	scan, scanErr := loaded.ScanOrphanWorkersOnTarget(targetID, executor, true)
	if scanErr != nil {
		if !errors.Is(scanErr, targets.ErrWindowsHelperUnavailable) &&
			!errors.Is(scanErr, workerstaging.ErrWindowsWorkerNeedsPreparation) {
			return scanErr
		}
		// Discovery runs through the pinned helper, so publish it on the
		// configured target host before looking for the orphan there.
		if err := prepareWindowsCleanupHostsUsing(ctx, []core.TargetsTargetLocator{targetHost()}, executor); err != nil {
			return err
		}
		scan, scanErr = loaded.ScanOrphanWorkersOnTarget(targetID, executor, true)
		if scanErr != nil {
			return scanErr
		}
	}
	hosts := []core.TargetsTargetLocator{}
	addHost := func(host *core.TargetsTargetLocator) {
		for _, existing := range hosts {
			if reflect.DeepEqual(existing, *host) {
				return
			}
		}
		hosts = append(hosts, *host)
	}
	for _, candidate := range scan.Candidates {
		if candidate.SessionID != sessionID {
			continue
		}
		backend, err := targets.RecordedBackendLocator(
			candidate.Locator, candidate.SessionID, candidate.TargetTemplateID, nil, nil, &loaded.Config)
		if err != nil {
			slog.Warn("could not resolve the discovered orphan's Windows cleanup host", "session_id", sessionID, "error", err)
			continue
		}
		if windows, ok := targets.WindowsTargetOf(&backend); ok && !windows.Local() {
			addHost(&backend)
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	return prepareWindowsCleanupHostsUsing(ctx, hosts, executor)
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
	// Wait for cancellation to terminate and reap the executor’s subprocesses.
	// A cancel may wait for one in-progress read of the local worker file, or
	// for another launch’s first read of it; the network download, cache lock
	// and SSH upload stop promptly.
	result, err := waitWindowsPreparation(ctx, func() error {
		for i := range locators {
			if err := workerstaging.PrepareWindowsCleanupWorker(ctx, executor, &locators[i]); err != nil {
				if cancelled := ctx.Err(); cancelled != nil {
					return cancelled
				}
				if executor.CancellationRequested() {
					return core.ErrOperationCancelled
				}
				if errors.Is(err, context.Canceled) || errors.Is(err, core.ErrOperationCancelled) {
					return err
				}
				// The target-loss and cleanup policies decide what an unreachable host
				// means. Preparation must not prevent destroying a lost target.
				slog.Warn("could not prepare Windows cleanup worker", "error", err)
			}
			if ctx.Err() != nil || executor.CancellationRequested() {
				if err := ctx.Err(); err != nil {
					return err
				}
				return core.ErrOperationCancelled
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return result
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
