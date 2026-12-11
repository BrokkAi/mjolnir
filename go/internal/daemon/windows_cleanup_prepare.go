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
			if session != nil && session.ProjectDirectory != nil {
				if template, ok := loaded.Config.Targets[session.TargetTemplateID].(core.TargetTemplateSshBare); ok && template.SSH.Os.IsWindows() {
					ssh := core.SshTargetFromSshConnection(&template.SSH)
					collect(&core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh})
				}
			}
			if session != nil && session.Target != nil {
				locator, err := targets.BackendLocator(session.Target, session, &loaded.Config)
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
			if ctx.Err() != nil {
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

// preparePhoneDestroyRetry runs only after the accepted phone action and its
// destroy lifecycle have both given up admission. The session remains Error;
// this work only prepares the host for the person's next destroy.
func (r *RuntimeState) preparePhoneDestroyRetry(ctx context.Context, sessionID string, destroyHold *core.UpgradeWork) {
	goLogged("prepare Windows worker after phone destroy", func() {
		err := afterStartupWindowsCleanupRecovery(ctx, ctx, func(recoveryCtx context.Context) error {
			if destroyHold != nil {
				select {
				case <-destroyHold.Done():
				case <-recoveryCtx.Done():
					return recoveryCtx.Err()
				}
			}
			gate := r.sessionGate()
			changed := gate.Subscribe()
			var attempt *core.RecoveryAttempt
			for {
				if core.UpgradeIsDraining() {
					return context.Canceled
				}
				var refusal *core.RecoveryRefusal
				attempt, refusal = gate.TryStart(sessionID, core.BackgroundWorkWorkerPreparation)
				if refusal == nil {
					break
				}
				if !gate.WaitForBackgroundRelease(recoveryCtx, sessionID, core.BackgroundWorkWorkerPreparation, changed) {
					return recoveryCtx.Err()
				}
			}
			defer attempt.Release()
			hosts, err := windowsCleanupHosts(recoveryCtx, sessionID)
			if err != nil {
				return err
			}
			executor := core.NewCancellableProcessExecutor(attempt.Cancellation()).WithCancellation(recoveryCtx)
			if err := prepareWindowsCleanupHostsUsing(recoveryCtx, hosts, executor); err != nil {
				return err
			}
			if attempt.Cancelled() {
				return context.Canceled
			}
			return nil
		})
		if err != nil && !errors.Is(err, context.Canceled) {
			slog.Warn("could not prepare Windows worker after destroy; retry destroy", "session_id", sessionID, "error", err)
		}
	})
}
