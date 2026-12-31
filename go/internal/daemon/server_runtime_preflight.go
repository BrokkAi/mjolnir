// Port of mj-daemon/src/server_runtime/preflight.rs.

package daemon

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/server"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Cancel the shared subprocess executor when its request owner goes away.
type processCancellationGuard struct {
	value *atomic.Bool
}

// Rust: `Drop::drop`.
func (p *processCancellationGuard) Drop() {
	p.value.Store(true)
}

// The blocking work keeps its slot until a cancelled subprocess exits.
//
// ctx stands for the Rust future: when it ends before the work does, the
// executor is cancelled and this returns, while the work keeps running, and
// keeps the slot, until it has seen the cancellation and exited. A call under a
// context that has already ended does not start the work and frees the slot,
// as a future dropped before its first poll does.
func cancellableBlocking[T any](ctx context.Context, slot *async.SemaphorePermit, work func(*atomic.Bool) T) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		slot.Release()
		return zero, err
	}
	cancelled := new(atomic.Bool)
	cancel := processCancellationGuard{value: cancelled}
	defer cancel.Drop()
	task := core.SpawnBlockingIn(ctx, func() T {
		defer slot.Release()
		return work(cancelled)
	})
	select {
	case <-task.Done():
		return task.Join(context.Background())
	case <-ctx.Done():
		logAbandonedTask("abandoned cancellable blocking work", task)
		return zero, ctx.Err()
	}
}

type resumePreflightResult = server.InnerResult[server.PreflightResume, server.PreflightFailure]

// What resuming this session on this target does to its repository content.
//
// Anything but a local-checkout conversion is `Ready` and reads nothing:
// the compatibility gate is a pure function, so a browser may ask about
// every destination it offers. A target the gate refuses, or a conversion the
// plan refuses, is `Unavailable` with the refusal's words, which tell a person
// to choose another target, add a remote or commit a submodule. Any other
// failure means the controller could not check, which is no reason for the
// person to change anything.
//
// An attached session whose working directory is confirmed gone is
// `MissingDirectory`: the person picks another directory on the same target.
//
// Wakes, launch retries and already-running sessions need no repository check.
//
// ctx is the request's: reading the recovery copy and repairing the checkout
// stop with it, and the executor stops the commands they start.
func runResumePreflight(ctx context.Context, config core.Config, state core.StateState, sessionID string, profileID *string, targetID string, restoresNothing bool, cancelled *atomic.Bool) resumePreflightResult {
	return runResumePreflightWithExecutor(ctx, config, state, sessionID, profileID, targetID, restoresNothing, core.NewCancellableProcessExecutor(cancelled).WithDeadline(30*time.Second))
}

func runResumePreflightWithExecutor(ctx context.Context, config core.Config, state core.StateState, sessionID string, profileID *string, targetID string, restoresNothing bool, executor core.CommandExecutor) resumePreflightResult {
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return resumeUnavailable(l10n.Msg("This session is no longer available."))
	}
	if restoresNothing {
		return server.InnerOk[server.PreflightResume, server.PreflightFailure](server.PreflightResumeReady{})
	}
	checkout, err := state.Checkout(sessionID)
	if err != nil {
		return resumePreflightFailure(sessionID, err)
	}
	plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &config, targetID)
	if err != nil {
		return resumeUnavailable(server.ResumeRefusalWords(err))
	}
	controllerArg := controller.Controller{Config: config, State: state}
	if plan != client.ResumePlanNeedsDaemonDecision && plan != client.ResumePlanRawToWorkspace {
		repair, err := controllerArg.PreflightResumeRepair(ctx, sessionID, profileID, targetID, executor)
		if err != nil {
			return resumePreflightFailure(sessionID, err)
		}
		// An attached session whose directory is confirmed gone cannot resume
		// in place; the controller alone decides that, and nil means this
		// resume is not one. A repair failure above takes precedence.
		offer, err := controllerArg.PreflightMissingResumeDirectory(ctx, sessionID, targetID, repair, executor)
		if err != nil {
			return resumePreflightFailure(sessionID, err)
		}
		if offer != nil {
			return server.InnerOk[server.PreflightResume, server.PreflightFailure](server.PreflightResumeMissingDirectory{
				OriginalDirectory:        offer.OriginalDirectory,
				TargetID:                 offer.TargetID,
				HasSavedUncommittedEdits: offer.HasSavedUncommittedEdits,
			})
		}
		return server.InnerOk[server.PreflightResume, server.PreflightFailure](server.PreflightResumeReady{})
	}
	// One call applies the placement rule and the repository check, so they
	// share a single probe of the environment.
	preflight, err := controllerArg.PreflightResumeRepositorySourcesWithToken(ctx, sessionID, profileID, targetID, nil, executor)
	if err != nil {
		return resumePreflightFailure(sessionID, err)
	}
	converting, ok := preflight.(core.ResumeRepositorySourcePreflightConvertingRawCheckout)
	if !ok {
		return server.InnerOk[server.PreflightResume, server.PreflightFailure](server.PreflightResumeReady{})
	}
	return server.InnerOk[server.PreflightResume, server.PreflightFailure](server.PreflightResumeConvertingRawCheckout{Preview: converting.Preview})
}

// ResumeWithoutRestore handles parked wakes and failed launches at their
// recorded placement before consulting the ordinary Resume decision. A
// non-nil record means there is no repository restore to check. Preflight
// reads the publication and local records without contacting a worker.
func (r *RuntimeState) ResumeWithoutRestore(sessionID string, profileID *string, targetID string, projection *wiretypes.RuntimeProjection) (*core.SessionRecord, error) {
	asked := func(record *core.SessionRecord) client.ResumeSessionRequest {
		request := autoSuspendedResumeRequest(record)
		request.ProfileID = controller.RequestedResumeProfile(record, profileID)
		request.TargetTemplateID = targetID
		return request
	}
	if parked, err := r.parkedForResume(sessionID, asked); parked != nil || err != nil {
		return parked, err
	}
	failed, err := store.ReadFailedLaunchRecord(sessionID)
	if err != nil {
		return nil, err
	}
	if failed != nil {
		if err := validateFailedLaunchRequest(asked(failed), failed); err != nil {
			return failed, err
		}
		if err := r.accountHolds().Refusal(failed.LastProfile); err != nil {
			return failed, err
		}
		configured := controller.ConfigOnlyController(projection.Metadata.InstalledConfig())
		return failed, configured.ValidateRetryLaunchPlacement(failed)
	}
	session := projection.Records.GetShared(sessionID)
	if session == nil {
		return nil, nil
	}
	if targetID == "" {
		targetID = session.TargetTemplateID
	}
	view := projection.Sessions.GetShared(sessionID)
	checked := controller.Controller{Config: projection.Metadata.InstalledConfig(), State: core.StateState{
		Sessions: projection.Records, EnvironmentOwners: projection.EnvironmentOwners, Subagents: projection.Subagents,
	}}
	route, err := r.decideOrdinaryResume(&checked, session, projection.Moves.GetShared(sessionID),
		controller.RequestedResumeProfile(session, profileID), targetID, view != nil && view.Connected)
	if err != nil {
		return nil, err
	}
	if route == resumeAlreadyRunning {
		return session, nil
	}
	return nil, nil
}

func resumeUnavailable(words l10n.Message) resumePreflightResult {
	return server.InnerOk[server.PreflightResume, server.PreflightFailure](server.PreflightResumeUnavailable{Detail: words.English(), Words: words})
}

// resumePreflightFailure is the answer for a resume check that failed: the
// refusal's words when the person can act on it, as new-session preflight
// decides (newPreflightFailure), and otherwise a controller failure whose
// detail stays in the log.
func resumePreflightFailure(sessionID string, err error) resumePreflightResult {
	if words, ok := server.CallerFailureWords(err); ok {
		return resumeUnavailable(words)
	}
	message := errorChainText(err)
	if server.IsOperationalFailure(err) {
		slog.Error("resume preflight could not check the checkout", "session_id", sessionID, "error", err)
	}
	return server.InnerErr[server.PreflightResume, server.PreflightFailure](server.PreflightFailureController{Message: message})
}

func runNewPreflightWithExecutor(config core.Config, bundleID string, targetID string, projectDirectory *string, executor core.CommandExecutor) (client.PreflightNew, error) {
	if template, ok := config.Targets[targetID].(core.TargetTemplateSshBare); ok && projectDirectory != nil && template.SSH.Os.IsPosix() {
		if err := core.ValidateAbsoluteInput(*projectDirectory); err != nil {
			return client.PreflightNew{}, err
		}
		if _, err := config.EnsureTargetEnabled(targetID); err != nil {
			return client.PreflightNew{}, err
		}
		if _, err := detectLaunchWindows(&config, template, "", executor); err != nil {
			return client.PreflightNew{}, err
		}
	}
	configOnly := controller.ConfigOnlyController(config)
	resolve := func() (controller.NewSessionPreflight, error) {
		return configOnly.PreflightNewSession(bundleID, targetID, projectDirectory, executor)
	}
	var result controller.NewSessionPreflight
	var err error
	if template, ok := config.Targets[targetID]; ok && projectDirectory != nil {
		result, err = workerstaging.WithPreparedProject(executor, template, resolve)
	} else {
		result, err = resolve()
	}
	if err != nil {
		return client.PreflightNew{}, err
	}

	repositories := make([]client.PreflightRepository, 0, len(result.RemoteRepositories))
	for _, repository := range result.RemoteRepositories {
		repositories = append(repositories, client.PreflightRepository{
			ID:            repository.ID,
			FetchURL:      repository.FetchURL,
			DefaultBranch: repository.DefaultBranch,
			PushURLs:      repository.PushURLs,
		})
	}
	var reviewNotice *string
	if result.ReviewNotice != nil {
		english := result.ReviewNotice.English()
		reviewNotice = &english
	}
	return client.PreflightNew{
		ProjectDirectory:     result.ProjectDirectory,
		PlainDirectory:       result.PlainDirectory,
		ManagedWorktree:      result.ManagedWorktree,
		RemoteRepairs:        result.RemoteRepairs,
		DirtyRepositories:    []string{},
		RemoteRepositories:   repositories,
		LocalChangesExcluded: result.LocalChangesExcluded,
		ReviewNotice:         reviewNotice,
		ReviewNoticeWords:    result.ReviewNotice,
	}, nil
}

// Full launch interpretation for HTTP and authenticated control requests.
func preflightNewRequest(config core.Config, request client.NewSessionPreflightRequest, executor core.CommandExecutor) (client.PreflightNew, error) {
	state := core.NewStateState()
	snapshot := server.ViewerSnapshotFromConfigState(&config, &state, 0)
	var bundleSize *core.HostContainerSize
	// Go mode previews the same unsaved checkout that registration will
	// resolve. A bare directory always belongs to its target.
	if target, ok := config.Targets[request.TargetID]; ok && !core.IsBareProjectTarget(target) && request.BundleID == "" && request.ProjectDirectory != nil {
		if err := server.ValidateNewPreflightBeforeDiscovery(&request, &snapshot); err != nil {
			return client.PreflightNew{}, err
		}
		c := controller.ConfigOnlyController(config)
		id, err := preflightProject(&c, "", request.ProjectDirectory, executor)
		if err != nil {
			return client.PreflightNew{}, err
		}
		bundleSize = c.Config.BundleContainerSize(id)
		config, request.BundleID, request.ProjectDirectory = c.Config, id, nil
		snapshot = server.ViewerSnapshotFromConfigState(&config, &state, 0)
	}
	if err := server.ValidateNewPreflight(&request, &snapshot); err != nil {
		return client.PreflightNew{}, err
	}
	if err := validateNewMounts(&config, request.TargetID, request.AdditionalMounts, executor); err != nil {
		return client.PreflightNew{}, &errorContext{message: (&invalidNewMount{}).Error(), cause: err, value: &invalidNewMount{}}
	}
	if len(request.RemoteRepairs) != 0 {
		target, found := config.Targets[request.TargetID]
		if !found {
			return client.PreflightNew{}, errors.New("unknown target")
		}
		if core.IsBareProjectTarget(target) || request.ProjectDirectory != nil {
			return client.PreflightNew{}, core.RefusalUnusablef("remote repair requires an isolated target")
		}
		bundle, found := config.Bundles[request.BundleID]
		if !found {
			return client.PreflightNew{}, errors.New("unknown bundle")
		}
		if err := core.ApplyRepositoryRemoteRepairs(&bundle, request.RemoteRepairs, executor); err != nil {
			return client.PreflightNew{}, err
		}
	}
	result, err := runNewPreflightWithExecutor(config, request.BundleID, request.TargetID, request.ProjectDirectory, executor)
	if err == nil {
		result.BundleSize = bundleSize
	}
	return result, err
}

func validateNewMounts(config *core.Config, targetID string, mounts []core.AdditionalMount, executor core.CommandExecutor) error {
	controllerArg := controller.ConfigOnlyController(*config)
	for _, mount := range mounts {
		if _, _, err := controllerArg.ValidateMountSource(targetID, mount.Source, executor); err != nil {
			return err
		}
	}
	return nil
}

type invalidNewMount struct{}

// Rust: `Display::fmt`.
func (i *invalidNewMount) Error() string {
	return "attached directory validation failed"
}
