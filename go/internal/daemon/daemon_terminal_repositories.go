// Port of mj-daemon/src/daemon/terminal_repositories.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessionwiki"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Rust: `RepositoriesOperations::new_session_remote_repairs`.
func (r *RuntimeState) NewSessionRemoteRepairs(ctx context.Context, request client.NewSessionRemoteRepairsRequest) ([]core.LocalRemoteRepair, error) {
	configOnly := WithConfigOf(r, func(config *core.Config) controller.Controller {
		return controller.ConfigOnlyController(*config)
	})
	deadline := 30 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) ([]core.LocalRemoteRepair, error) {
		result, err := configOnly.PreflightNewSession(request.BundleID, request.TargetID, nil, executor)
		if err != nil {
			return nil, err
		}
		return result.RemoteRepairs, nil
	})
}

// Rust: `RepositoriesOperations::repair_repository_remotes`.
func (r *RuntimeState) RepairRepositoryRemotes(ctx context.Context, request client.RepairRepositoryRemotesRequest) error {
	configOnly := WithConfigOf(r, func(config *core.Config) controller.Controller {
		return controller.ConfigOnlyController(*config)
	})
	if _, err := terminalBlocking(ctx, func() (struct{}, error) {
		bundle, found := configOnly.Config.Bundles[request.BundleID]
		if !found {
			return struct{}{}, errors.New("unknown bundle")
		}
		executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithDeadline(30 * time.Second)
		return struct{}{}, core.ApplyRepositoryRemoteRepairs(&bundle, request.Repairs, &executor)
	}); err != nil {
		return err
	}
	refreshRuntimeController(ctx, r)
	return nil
}

// Rust: `RepositoriesOperations::session_project_source`.
func (r *RuntimeState) SessionProjectSource(ctx context.Context, request client.SessionProjectSourceRequest) (core.ProjectSourceIdentity, error) {
	held := WithControllerOf(r, func(held *controller.Controller) controller.Controller {
		return controller.Controller{Config: held.Config, State: held.State}
	})
	deadline := 8 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) (core.ProjectSourceIdentity, error) {
		return held.ResolveSessionProjectSource(request.SessionID, executor)
	})
}

// Rust: `RepositoriesOperations::scan_recovery`.
func (r *RuntimeState) ScanRecovery(ctx context.Context, request client.ScanRecoveryRequest) (core.RecoveryScan, error) {
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (core.RecoveryScan, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return core.RecoveryScan{}, err
		}
		return loaded.ScanOrphanWorkers(executor, request.AllInstances), nil
	})
}

// PrepareDestroyRecovery checks the destructive confirmation and prepares the
// cleanup helper for the Windows host of the orphan the destroy will remove.
// It runs before the destroy admission; DestroyRecovery repeats the checks
// once admitted.
func (r *RuntimeState) PrepareDestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) error {
	if err := controller.ValidateRecoveryDestroyConfirmation(request.SessionID, request.Confirmation); err != nil {
		return err
	}
	if err := ensureNoActiveLifecycle(r); err != nil {
		return err
	}
	return prepareOrphanWindowsCleanupUnlessDraining(ctx, request.SessionID, request.TargetID)
}

// Rust: `RepositoriesOperations::destroy_recovery`.
func (r *RuntimeState) DestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) error {
	if err := ensureNoActiveLifecycle(r); err != nil {
		return err
	}
	admission, err := r.sessionGateField.EnterForeground(ctx, request.SessionID, "destroy recovered environment", core.LifecycleOriginPerson, new(atomic.Bool), &core.ProcessExecutor{})
	if err != nil {
		return err
	}
	owner, err := store.WorkerPermitAcquire(ctx, request.SessionID, admission)
	if err != nil {
		admission.Release()
		return err
	}
	_, err = terminalBlocking(ctx, func() (struct{}, error) {
		defer admission.Release()
		defer owner.Release()
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return struct{}{}, err
		}
		return struct{}{}, loaded.DestroyOrphanWorker(owner.ScopeBlocking(context.WithoutCancel(ctx)), request.SessionID, request.TargetID, request.Confirmation, request.AllInstances, &core.ProcessExecutor{})
	})
	return err
}

// Rust: `RepositoriesOperations::resume_repository_preflight`.
func (r *RuntimeState) ResumeRepositoryPreflight(ctx context.Context, request client.ResumeRepositoryPreflightRequest) (core.ResumeRepositorySourcePreflight, error) {
	// The request ending, however it ends, cancels the preflight.
	cancelled, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	deadline := 30 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) (core.ResumeRepositorySourcePreflight, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		cancellable := executor.WithCancellation(cancelled)
		preflight, err := loaded.PreflightResumeRepositorySources(cancelled, request.SessionID, request.TargetID, &cancellable)
		if err != nil && cancelled.Err() != nil {
			return nil, errors.New("resume repository preflight cancelled")
		}
		return preflight, err
	})
}

// Rust: `RepositoriesOperations::replace_resume_repository_origin`.
func (r *RuntimeState) ReplaceResumeRepositoryOrigin(ctx context.Context, request client.ReplaceResumeRepositoryOriginRequest, shutdown context.Context) (core.ResumeRepositorySourcePreflight, error) {
	return replaceResumeRepositoryOrigin(ctx, r, request, shutdown)
}

// Rust: `RepositoriesOperations::archive_space_preview`.
func (r *RuntimeState) ArchiveSpacePreview(ctx context.Context, request client.ArchiveSpacePreviewRequest) (core.ArchiveSpacePreview, error) {
	return terminalBlocking(ctx, func() (core.ArchiveSpacePreview, error) {
		return sessionwiki.ArchiveSpacePreview(request.OlderThanDays, func(config *core.Config, state *core.StateState, now time.Time, days uint32) ([]string, error) {
			held := controller.Controller{Config: *config, State: *state}
			selection, err := runtimeStateArchiveSelection(&held, now, days)
			if err != nil {
				return nil, err
			}
			ready := []string{}
			for _, id := range selection.Ready {
				if lastError := held.State.Sessions.Index(id).LastError; lastError != nil && controller.IsArchiveRecoveryRefusal(*lastError) {
					continue
				}
				ready = append(ready, id)
			}
			return ready, nil
		})
	})
}

func replaceResumeRepositoryOrigin(ctx context.Context, state *RuntimeState, request client.ReplaceResumeRepositoryOriginRequest, shutdown context.Context) (core.ResumeRepositorySourcePreflight, error) {
	// The daemon's shutdown, or the request ending, cancels the verification.
	shutdownCtx, cancelRequest := context.WithCancel(shutdown)
	defer cancelRequest()
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).
		WithDeadline(30 * time.Second).
		WithCancellation(shutdownCtx)
	defer executor.CancelOnDrop().Cancel()
	type prepared struct {
		controller  controller.Controller
		preparation controller.ResumeOriginPreparation
	}
	verified, err := terminalBlocking(ctx, func() (prepared, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return prepared{}, err
		}
		preparation, err := loaded.PrepareResumeRepositoryOrigin(shutdownCtx, request.SessionID, request.RepositoryID, request.Replacement, &executor)
		if shutdownCtx.Err() != nil {
			return prepared{}, errors.New("repository origin verification cancelled during daemon shutdown")
		}
		if err != nil {
			return prepared{}, err
		}
		return prepared{controller: loaded, preparation: preparation}, nil
	})
	if err != nil {
		return nil, err
	}
	var repair *controller.VerifiedResumeOrigin
	switch preparation := verified.preparation.(type) {
	case controller.ResumeOriginPreparationMismatch:
		return core.ResumeRepositorySourcePreflightRepositoryMoved{Value: preparation.Value}, nil
	case controller.ResumeOriginPreparationVerified:
		repair = preparation.Value
	default:
		panic(fmt.Sprintf("unknown resume origin preparation %T", preparation))
	}
	loaded := verified.controller

	// The network verification above and the remaining-source checks below
	// can both be abandoned during handoff. Only save and publication hold it.
	admission, err := core.UpgradeGate().EnterUnlessDraining("repository origin replacement")
	if err != nil {
		return nil, err
	}
	// Once the save starts it finishes and publishes whether or not the
	// request waits for it, as a spawned task does.
	detached := context.WithoutCancel(ctx)
	type saved struct {
		controller controller.Controller
		origin     controller.SavedResumeOrigin
	}
	type savedOutcome struct {
		value saved
		err   error
	}
	joined, joinErr := core.Spawn(func() savedOutcome {
		defer admission.Release()
		value, err := terminalBlocking(detached, func() (saved, error) {
			if sessionruntime.MoveOwnsSession(request.SessionID) {
				return saved{}, errors.New("session is moving; repair its repository after Move finishes")
			}
			origin, err := repair.Save(&loaded)
			if err != nil {
				return saved{}, err
			}
			return saved{controller: loaded, origin: origin}, nil
		})
		refreshRuntimeController(detached, state)
		return savedOutcome{value: value, err: err}
	}).Join(ctx)
	if joinErr != nil {
		if ctx.Err() != nil && errors.Is(joinErr, ctx.Err()) {
			return nil, joinErr
		}
		return nil, fmt.Errorf("repository origin replacement task panicked: %w", joinErr)
	}
	if joined.err != nil {
		return nil, joined.err
	}
	return terminalBlocking(ctx, func() (core.ResumeRepositorySourcePreflight, error) {
		return joined.value.origin.CheckRemaining(&joined.value.controller, &executor)
	})
}
