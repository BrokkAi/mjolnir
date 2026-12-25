// Port of mj-daemon/src/server_runtime/preflight.rs.

package daemon

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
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

// What resuming this session on this target does to its repository content.
//
// Anything but a local-checkout conversion is `Ready` and reads nothing:
// the compatibility gate is a pure function, so a browser may ask about
// every destination it offers. A conversion that cannot be planned reports
// the plan's own message, which is what tells a person to add a remote or
// commit a submodule.
func runResumePreflight(config core.Config, state core.StateState, sessionID string, targetID string, cancelled *atomic.Bool) server.PreflightResume {
	session := state.Sessions.GetShared(sessionID)
	if session == nil {
		return server.PreflightResumeUnavailable{Detail: "this session is no longer available"}
	}
	checkout, err := state.Checkout(sessionID)
	if err != nil {
		return server.PreflightResumeUnavailable{Detail: errorChainText(err)}
	}
	plan, err := client.ResumeCompatibilityWithCheckout(session, checkout, &config, targetID)
	if err != nil {
		return server.PreflightResumeUnavailable{Detail: err.Error()}
	}
	if plan != client.ResumePlanNeedsDaemonDecision && plan != client.ResumePlanRawToWorkspace {
		return server.PreflightResumeReady{}
	}
	executor := core.NewCancellableProcessExecutor(cancelled).WithDeadline(30 * time.Second)
	controllerArg := controller.Controller{Config: config, State: state}
	preflight, err := controllerArg.PreflightResumeRepositorySourcesWithToken(sessionID, targetID, nil, executor)
	if err != nil {
		return server.PreflightResumeUnavailable{Detail: errorChainText(err)}
	}
	converting, ok := preflight.(core.ResumeRepositorySourcePreflightConvertingRawCheckout)
	if !ok {
		return server.PreflightResumeReady{}
	}
	preview := *converting.Preview
	preview.FetchURL = core.DisplayNetworkURL(preview.FetchURL)
	preview.PushURLs = core.DisplayNetworkURLs(preview.PushURLs)
	return server.PreflightResumeConvertingRawCheckout{Preview: &preview}
}

func runNewPreflightWithExecutor(config core.Config, bundleID string, targetID string, projectDirectory *string, executor core.CommandExecutor) (client.PreflightNew, error) {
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
	if result.ReviewTurnsOff {
		notice := core.PlainDirectoryReviewOff
		reviewNotice = &notice
	}
	return client.PreflightNew{
		ProjectDirectory:     result.ProjectDirectory,
		ManagedWorktree:      result.ManagedWorktree,
		RemoteRepairs:        result.RemoteRepairs,
		DirtyRepositories:    []string{},
		RemoteRepositories:   repositories,
		LocalChangesExcluded: result.LocalChangesExcluded,
		ReviewNotice:         reviewNotice,
	}, nil
}

// Full launch interpretation for HTTP and authenticated control requests.
func preflightNewRequest(config core.Config, request client.NewSessionPreflightRequest, executor core.CancellableProcessExecutor) (client.PreflightNew, error) {
	state := core.NewStateState()
	snapshot := server.ViewerSnapshotFromConfigState(&config, &state, 0)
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
			return client.PreflightNew{}, core.RefusalUnusable("remote repair requires an isolated target") //l10n:ignore Host diagnostic kept as written; browser preflight shows its own translated sentence.
		}
		bundle, found := config.Bundles[request.BundleID]
		if !found {
			return client.PreflightNew{}, errors.New("unknown bundle")
		}
		if err := core.ApplyRepositoryRemoteRepairs(&bundle, request.RemoteRepairs, executor); err != nil {
			return client.PreflightNew{}, err
		}
	}
	return runNewPreflightWithExecutor(config, request.BundleID, request.TargetID, request.ProjectDirectory, executor)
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
