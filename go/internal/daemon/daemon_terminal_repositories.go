// Port of mj-daemon/src/daemon/terminal_repositories.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/history"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// An accepted repair holds upgrade admission. Keep its deadline running
// through checkout discovery and verification as well as the write.
type repairExecutor struct {
	core.CancellableProcessExecutor
}

func (repairExecutor) PauseDeadline() *core.DeadlinePause { return core.DeadlinePauseNone() }

// A Go launch can ask about tracking before its project is saved. Resolve
// the same candidate again on confirmation, then check each proposed repair
// against the current checkout as for any saved project.
func preflightProject(c *controller.Controller, bundleID string, directory *string, executor core.CommandExecutor) (string, error) {
	if bundleID != "" || directory == nil {
		return bundleID, nil
	}
	if err := core.ValidateAbsoluteInput(*directory); err != nil {
		return "", err
	}
	defer executor.PauseDeadline().End()
	p, err := controller.PrepareLaunchProjectWithExecutor(c.Config, []string{*directory}, false, executor)
	if err != nil {
		return "", err
	}
	c.Config = p.Config
	return p.BundleID, nil
}

// Rust: `RepositoriesOperations::new_session_remote_repairs`.
func (r *RuntimeState) NewSessionRemoteRepairs(ctx context.Context, request client.NewSessionRemoteRepairsRequest) ([]core.LocalRemoteRepair, error) {
	configOnly := WithConfigOf(r, func(config *core.Config) controller.Controller {
		return controller.ConfigOnlyController(*config)
	})
	return prepareBeforeAdmission(ctx, r.shutdown, nil, 0, func(_ context.Context, running core.CancellableProcessExecutor) ([]core.LocalRemoteRepair, error) {
		executor := running.WithDeadline(30 * time.Second).WithIdentityProbeTimeout(30 * time.Second)
		id, err := preflightProject(&configOnly, request.BundleID, request.ProjectDirectory, executor)
		if err != nil {
			return nil, err
		}
		result, err := configOnly.PreflightNewSession(id, request.TargetID, nil, executor)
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
		executor := repairExecutor{core.CancellableProcessExecutorWithTimeout(30 * time.Second)}
		id, err := preflightProject(&configOnly, request.BundleID, request.ProjectDirectory, &executor)
		if err != nil {
			return struct{}{}, err
		}
		bundle, found := configOnly.Config.Bundles[id]
		if !found {
			return struct{}{}, errors.New("unknown bundle")
		}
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
func (r *RuntimeState) ScanRecovery(ctx context.Context, request client.ScanRecoveryRequest) (controller.OrphanScan, error) {
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) (controller.OrphanScan, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return controller.OrphanScan{}, err
		}
		return loaded.ScanOrphanWorkers(executor, request.AllInstances), nil
	})
}

func (r *RuntimeState) DestroyRecovery(ctx context.Context, request client.DestroyRecoveryRequest) (core.RecoveryDestroyOutcome, error) {
	if err := controller.ValidateRecoveryDestroyConfirmation(request.SessionID, request.Confirmation); err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	if err := controller.ValidateRecoveryResource(request.Resource); err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	if err := ensureNoActiveLifecycle(r); err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	if err := prepareOrphanWindowsCleanupUnlessDraining(ctx, request.SessionID, request.TargetID); err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	// A request cancelled before admission is still admitted, as one cancelled just after it is (#2125).
	work, err := core.UpgradeDestroyActivityUnlessDraining(request.SessionID)
	if err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	defer work.Release()
	return r.destroyAdmittedRecovery(context.WithoutCancel(ctx), request)
}

// destroyAdmittedRecovery is DestroyRecovery's work once it holds the destroy
// admission. ctx does not end with the request.
func (r *RuntimeState) destroyAdmittedRecovery(ctx context.Context, request client.DestroyRecoveryRequest) (core.RecoveryDestroyOutcome, error) {
	if err := ensureNoActiveLifecycle(r); err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	admission, err := r.sessionGateField.EnterForegroundWithProgress(ctx, request.SessionID, "destroy recovered environment", nil, r.sessionWait(request.SessionID))
	if err != nil {
		return core.RecoveryDestroyOutcome{}, err
	}
	owner, err := store.WorkerPermitAcquire(ctx, request.SessionID, admission)
	if err != nil {
		admission.Release()
		return core.RecoveryDestroyOutcome{}, err
	}
	return terminalBlocking(ctx, func() (core.RecoveryDestroyOutcome, error) {
		defer admission.Release()
		defer owner.Release()
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return core.RecoveryDestroyOutcome{}, err
		}
		return loaded.DestroyOrphanWorker(owner.ScopeBlocking(ctx), request.SessionID, request.TargetID, request.Resource, request.Confirmation, request.AllInstances, r.cleanupExecutor(request.SessionID))
	})
}

// Rust: `RepositoriesOperations::resume_repository_preflight`.
func (r *RuntimeState) ResumeRepositoryPreflight(ctx context.Context, request client.ResumeRepositoryPreflightRequest) (core.ResumeRepositorySourcePreflight, error) {
	// The request ending, however it ends, cancels the preflight.
	cancelled, cancelRequest := context.WithCancel(ctx)
	defer cancelRequest()
	deadline := 30 * time.Second
	return processProbe(ctx, &deadline, func(executor *core.CancellableProcessExecutor) (core.ResumeRepositorySourcePreflight, error) {
		// Once teardown begins, only Destroy can continue; say so before any
		// host is probed, as Resume itself does.
		if err := refuseAfterTeardown(request.SessionID); err != nil {
			return nil, err
		}
		projection, err := r.runtimePublication()
		if err != nil {
			return nil, err
		}
		decided, err := r.ResumeWithoutRestore(request.SessionID, request.ProfileID, request.TargetID, &projection)
		if err != nil {
			return nil, err
		}
		if decided != nil {
			return core.ResumeRepositorySourcePreflightReady{Value: controller.AdvisoryResumeRepositoryReceipt(decided)}, nil
		}
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return nil, err
		}
		cancellable := executor.WithCancellation(cancelled)
		preflight, err := loaded.PreflightResumeRepositorySources(cancelled, request.SessionID, request.ProfileID, request.TargetID, &cancellable)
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
		return history.ArchiveSpacePreview(request.OlderThanDays, func(config *core.Config, state *core.StateState, now time.Time, days uint32) ([]string, error) {
			held := controller.Controller{Config: *config, State: *state}
			selection, err := runtimeStateArchiveSelection(&held, now, days)
			if err != nil {
				return nil, err
			}
			ready := []string{}
			for _, id := range selection.Ready {
				// Previous versions also recorded the owner's recovery refusal
				// on borrowers. Only owners still run that checkout check.
				owns, _ := state.OwnsEnvironment(id)
				if owns && state.Sessions.GetShared(id).FailureKind() == core.SessionFailureArchiveRecovery {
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

	origin, err := saveVerifiedResumeOrigin(ctx, state, request.SessionID, &loaded, repair)
	if err != nil {
		return nil, err
	}
	return terminalBlocking(ctx, func() (core.ResumeRepositorySourcePreflight, error) {
		return origin.CheckRemaining(&loaded, &executor)
	})
}

// Archive holds the same exclusion from its final read through deletion.
// Keep network verification outside the guard and reload after waiting so
// a stale repair cannot overwrite a newer source or resurrect a session.
func saveVerifiedResumeOrigin(ctx context.Context, state *RuntimeState, sessionID string, loaded *controller.Controller, repair *controller.VerifiedResumeOrigin) (controller.SavedResumeOrigin, error) {
	var zero controller.SavedResumeOrigin
	syncGuard, err := state.sessionManager.HoldLiveSync(ctx, sessionID)
	if err != nil {
		return zero, err
	}
	admission, err := core.UpgradeGate().EnterUnlessDraining("repository origin replacement")
	if err != nil {
		syncGuard.Release()
		return zero, err
	}
	// Once the save starts it finishes and publishes even if the caller leaves.
	detached := context.WithoutCancel(ctx)
	type savedOutcome struct {
		value controller.SavedResumeOrigin
		err   error
	}
	joined, joinErr := core.Spawn(func() savedOutcome {
		defer admission.Release()
		defer syncGuard.Release()
		value, err := terminalBlocking(detached, func() (controller.SavedResumeOrigin, error) {
			if sessionruntime.MoveOwnsSession(sessionID) {
				return zero, errors.New("session is moving; repair its repository after Move finishes")
			}
			fresh, err := controller.ControllerLoad()
			if err != nil {
				return zero, err
			}
			before := loaded.State.Sessions.GetShared(sessionID)
			now := fresh.State.Sessions.GetShared(sessionID)
			if before == nil || now == nil || before.State != now.State ||
				now.UpdatedAt != before.UpdatedAt || now.BundleID != before.BundleID ||
				now.RecoverySHA256() != before.RecoverySHA256() || !reflect.DeepEqual(now.Project, before.Project) {
				return zero, errors.New("session changed during repository verification; retry the repair")
			}
			*loaded = fresh
			return repair.Save(loaded)
		})
		refreshRuntimeController(detached, state)
		return savedOutcome{value: value, err: err}
	}).Join(ctx)
	if joinErr != nil {
		if ctx.Err() != nil && errors.Is(joinErr, ctx.Err()) {
			return zero, joinErr
		}
		return zero, fmt.Errorf("repository origin replacement task panicked: %w", joinErr)
	}
	return joined.value, joined.err
}
