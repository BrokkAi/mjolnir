// Port of mj-daemon/src/daemon/terminal_setup.rs.

package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/setup"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// Rust: `SetupOperations::set_quota_preferred`.
func (r *RuntimeState) SetQuotaPreferred(ctx context.Context, request client.SetQuotaPreferredRequest) error {
	return r.setPreferredProfile(ctx, request.ProfileID, request.Preferred)
}

// Rust: `SetupOperations::config`.
func (r *RuntimeState) Config(ctx context.Context) (core.Config, error) {
	return WithConfigOf(r, func(config *core.Config) core.Config { return *config }), nil
}

// Rust: `SetupOperations::first_run_setup_due`.
func (r *RuntimeState) FirstRunSetupDue(ctx context.Context) (bool, error) {
	return terminalBlocking(ctx, func() (bool, error) {
		return setup.AutomaticSetupDue(core.ConfigPath(), core.CurrentDataLayout().Root())
	})
}

// Rust: `SetupOperations::run_first_run_setup`.
func (r *RuntimeState) RunFirstRunSetup(ctx context.Context, request client.RunFirstRunSetupRequest, shutdown context.Context) (client.FirstRunSetupReport, bool, error) {
	return runFirstRunSetup(ctx, r, request.ProjectDirectory, shutdown)
}

// Rust: `SetupOperations::run_doctor`.
func (r *RuntimeState) RunDoctor(ctx context.Context) ([]string, error) {
	// Not `blocking`: the doctor only reads, so it takes no upgrade
	// admission, and a handoff abandons it instead of waiting for it.
	return processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) ([]string, error) {
		prerequisites := &prerequisiteExecutor{value: executor}
		checks := setup.RunWithConfigPath(
			core.ConfigPath(),
			prerequisites,
			targets.CurrentApplePlatform(prerequisites),
			setup.DoctorOptions{Smoke: false},
		)
		return setup.WelcomeErrors(checks), nil
	})
}

// Rust: `SetupOperations::save_setup`.
func (r *RuntimeState) SaveSetup(ctx context.Context, request client.SaveSetupRequest) (client.SetupSaveResult, error) {
	var capabilities *core.ProfileCapabilitiesSnapshot
	if catalog, found := r.profileCatalog.Get(); found {
		snapshot := catalog.Snapshot()
		capabilities = snapshot.Get()
	}
	saved, err := terminalBlocking(ctx, func() (core.Config, error) {
		// Secrets go first: a saved profile that references one must find it.
		if len(request.Secrets) > 0 {
			if err := core.SaveSecrets(core.SecretsPathBeside(core.ConfigPath()), request.Secrets); err != nil {
				return core.Config{}, err
			}
		}
		sessions, err := store.LoadState()
		if err != nil {
			return core.Config{}, err
		}
		return client.SaveAtWithCapabilities(core.ConfigPath(), request.Original, request.Updated, &sessions, capabilities)
	})
	if err != nil {
		return client.SetupSaveResult{}, err
	}
	result := client.SetupSaveResult{Config: saved}
	if revision := refreshRuntimeController(ctx, r); revision != 0 && r.activity.incarnation != "" {
		result.Receipt = &client.SetupSaveReceipt{Incarnation: r.activity.incarnation, Revision: revision}
	}
	return result, nil
}

// Rust: `SetupOperations::api_credential`.
func (r *RuntimeState) APICredential(ctx context.Context) (string, error) {
	credential, found := r.apiCredential.Get()
	if !found {
		return "", errors.New("the HTTP API credential is not ready")
	}
	return credential, nil
}

// Rust: `SetupOperations::web_access`.
func (r *RuntimeState) WebAccess(ctx context.Context) (client.WebViewerAccess, error) {
	return r.WebViewer.Access(), nil
}

// Rust: `SetupOperations::recover_web_viewer`.
func (r *RuntimeState) RecoverWebViewer(ctx context.Context, request client.RecoverWebViewerRequest) error {
	return r.WebViewer.Recover(request.Action)
}

// Rust: `SetupOperations::inspect_web_listener`.
func (r *RuntimeState) InspectWebListener(ctx context.Context) ([]client.WebListenerProcess, error) {
	address, err := r.WebViewer.ConflictAddress()
	if err != nil {
		return nil, err
	}
	processes, err := processProbe(ctx, nil, func(executor *core.CancellableProcessExecutor) ([]client.WebListenerProcess, error) {
		return inspectListenerCancellable(address, executor.CancellationFlag())
	})
	if err != nil {
		return nil, err
	}
	current, err := r.WebViewer.ConflictAddress()
	if err != nil {
		return nil, err
	}
	if current != address {
		return nil, errors.New("The viewer address changed. Inspect again.")
	}
	return processes, nil
}

// Rust: `SetupOperations::save_spinner_style`.
func (r *RuntimeState) SaveSpinnerStyle(ctx context.Context, request client.SaveSpinnerStyleRequest) error {
	// Hold the configuration owner through persistence and publication:
	// an acknowledged save must be visible to the next dashboard.
	mutation, held := lockUnlessDone(ctx, &r.configMutation)
	if !held {
		return ctx.Err()
	}
	defer r.configMutation.Unlock()
	config, err := terminalBlocking(ctx, func() (core.Config, error) {
		updated, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
			config.Spinner = request.Style
			return struct{}{}, nil
		})
		return updated, err
	})
	if err != nil {
		return err
	}
	r.configureInactivity(mutation, config.Advanced.AutoAfkMinutes)
	review := r.reviewConfig.Lock()
	*review = config.Review
	r.reviewConfig.Unlock()
	withOwner(r, func(owner *runtimeStateOwner) struct{} {
		owner.installConfig(config)
		return struct{}{}
	})
	r.publishRevision()
	return nil
}

// Rust: `SetupOperations::check_availability`.
func (r *RuntimeState) CheckAvailability(ctx context.Context) error {
	return r.requestAvailabilityCheck()
}

// Rust: `SetupOperations::host_capacity`.
func (r *RuntimeState) HostCapacity(ctx context.Context) ([]core.HostCapacityRow, error) {
	if r.capacityFeed() == nil {
		return nil, serviceStopped(capacityServiceStopped)
	}
	projection, err := r.runtimePublication()
	if err != nil {
		return nil, err
	}
	published := *projection.Metadata.HostCapacities.Get()
	rows := make([]core.HostCapacityRow, len(published))
	for index := range published {
		rows[index] = published[index].Reading
	}
	return rows, nil
}

// Rust: `SetupOperations::refresh_capacity`.
func (r *RuntimeState) RefreshCapacity(ctx context.Context) error {
	if feed := r.capacityFeed(); feed == nil || !feed.requestRefresh() {
		return serviceStopped(capacityServiceStopped)
	}
	return nil
}

// Rust: `SetupOperations::refresh_quota`.
func (r *RuntimeState) RefreshQuota(ctx context.Context, requestID string) (*client.QuotaRefreshReceipt, error) {
	return r.requestQuotaRefresh(requestID)
}

// Rust: `SetupOperations::probe_quota_profiles`.
func (r *RuntimeState) ProbeQuotaProfiles(ctx context.Context, request client.ProbeQuotaProfilesRequest) error {
	config := withOwner(r, func(owner *runtimeStateOwner) core.Config { return owner.controller().Config })
	for _, id := range request.ProfileIDs {
		if _, found := config.Profiles[id]; !found {
			return fmt.Errorf("no profile named %s is configured", core.RustDebugString(id))
		}
	}
	return r.probeQuotaProfiles(slices.Clone(request.ProfileIDs), request.Forced, request.RequestID)
}

// Rust: `SetupOperations::subagent_options`.
func (r *RuntimeState) SubagentOptions(ctx context.Context, request client.SubagentOptionsRequest) (core.SubagentOptions, error) {
	catalog, found := r.profileCatalog.Get()
	if !found {
		return core.SubagentOptions{}, errors.New("profile catalogue unavailable")
	}
	selection := profilecatalog.ModelSelectionKey{}
	if request.Harness != nil {
		selection.Harness = *request.Harness
	}
	if request.Model != nil {
		selection.Model = *request.Model
	}
	if request.Config != nil {
		return catalog.DraftOptionsFor(ctx, request.Config, request.Profile, selection)
	}
	config := r.workerControllerProjection().Config
	return catalog.OptionsFor(ctx, &config, request.Profile, selection)
}

// Rust: `SetupOperations::warm_profile_capabilities`.
func (r *RuntimeState) WarmProfileCapabilities(ctx context.Context, request client.WarmProfileCapabilitiesRequest) error {
	catalog, found := r.profileCatalog.Get()
	if !found {
		return errors.New("profile catalogue unavailable")
	}
	catalog.Ensure(&request.Config)
	return nil
}

// Rust: `SetupOperations::rename_profile`.
func (r *RuntimeState) RenameProfile(ctx context.Context, request client.RenameProfileRequest) error {
	if _, held := lockUnlessDone(ctx, &r.configMutation); !held {
		return ctx.Err()
	}
	defer r.configMutation.Unlock()
	if err := ensureNoActiveLifecycle(r); err != nil {
		return err
	}
	renamed, err := terminalBlocking(ctx, func() (controller.Controller, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return controller.Controller{}, err
		}
		if err := loaded.RenameProfileID(request.OldID, request.NewID); err != nil {
			return controller.Controller{}, err
		}
		return loaded, nil
	})
	if err != nil {
		return err
	}
	installRenamedController(r, renamed)
	_, err = terminalBlocking(ctx, func() (struct{}, error) {
		r.reloadPreferredProfilesFromStore()
		return struct{}{}, nil
	})
	return err
}

// Rust: `SetupOperations::rename_target`.
func (r *RuntimeState) RenameTarget(ctx context.Context, request client.RenameTargetRequest) error {
	if _, held := lockUnlessDone(ctx, &r.configMutation); !held {
		return ctx.Err()
	}
	defer r.configMutation.Unlock()
	if err := ensureNoActiveLifecycle(r); err != nil {
		return err
	}
	renamed, err := terminalBlocking(ctx, func() (controller.Controller, error) {
		loaded, err := controller.ControllerLoad()
		if err != nil {
			return controller.Controller{}, err
		}
		if err := loaded.RenameTargetID(request.OldID, request.NewID); err != nil {
			return controller.Controller{}, err
		}
		return loaded, nil
	})
	if err != nil {
		return err
	}
	installRenamedController(r, renamed)
	return nil
}

func runFirstRunSetup(ctx context.Context, state *RuntimeState, projectDirectory *string, shutdown context.Context) (client.FirstRunSetupReport, bool, error) {
	// Lock acquisition and discovery are cancellable. Only the final local
	// save and publication keep the handoff open.
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithCancellation(shutdown)
	defer executor.CancelOnDrop().Cancel()
	type setupOutcome struct {
		report client.FirstRunSetupReport
		found  bool
		err    error
	}
	// The task finishes by itself when the request leaves: the save and its
	// publication are not abandoned halfway.
	detached := context.WithoutCancel(ctx)
	joined, joinErr := core.Spawn(func() setupOutcome {
		type run struct {
			outcome   setupOutcome
			admission *core.UpgradeWork
		}
		finished, taskErr := terminalBlocking(detached, func() (run, error) {
			var finished run
			prerequisites := &prerequisiteExecutor{value: &executor}
			finished.outcome.report, finished.outcome.found, finished.outcome.err = setup.RunSetup(
				core.ConfigPath(),
				core.CurrentDataLayout().Root(),
				projectDirectory,
				prerequisites,
				executor.IsCancelledWithoutDeadline,
				func() error {
					admission, err := core.UpgradeGate().EnterUnlessDraining("first-run setup")
					if err != nil {
						return err
					}
					finished.admission = admission
					return nil
				},
			)
			return finished, nil
		})
		if taskErr != nil {
			return setupOutcome{err: taskErr}
		}
		defer finished.admission.Release()
		if finished.admission != nil {
			refreshRuntimeController(detached, state)
		}
		return finished.outcome
	}).Join(ctx)
	if joinErr != nil {
		if ctx.Err() != nil && errors.Is(joinErr, ctx.Err()) {
			return client.FirstRunSetupReport{}, false, joinErr
		}
		return client.FirstRunSetupReport{}, false, fmt.Errorf("first-run setup task panicked: %w", joinErr)
	}
	return joined.report, joined.found, joined.err
}

// Preserve the prerequisite timeout for each command while sharing the
// HTTP request's cancellation across the whole discovery pass.
type prerequisiteExecutor struct {
	core.CommandExecutorDefaults
	value *core.CancellableProcessExecutor
}

func (p *prerequisiteExecutor) withProbeTimeout(command *core.CommandSpec, run func(*core.CancellableProcessExecutor) (core.CommandOutput, error)) (core.CommandOutput, error) {
	timeout := setup.ProbeTimeout
	executor := p.value.WithDeadline(timeout)
	output, err := run(&executor)
	if err != nil && executor.IsCancelled() && !executor.IsCancelledWithoutDeadline() {
		return core.CommandOutput{}, &core.CommandTimedOut{Program: command.Program, Purpose: command.Purpose, Timeout: timeout}
	}
	return output, err
}

// Rust: `CommandExecutor::execute_to_file`.
func (p *prerequisiteExecutor) ExecuteToFile(command *core.CommandSpec, output *os.File) (core.CommandOutput, error) {
	return p.withProbeTimeout(command, func(executor *core.CancellableProcessExecutor) (core.CommandOutput, error) {
		return executor.ExecuteToFile(command, output)
	})
}

// Rust: `CommandExecutor::pause_deadline`.
func (p *prerequisiteExecutor) PauseDeadline() *core.DeadlinePause {
	return core.DeadlinePauseNone()
}

// Rust: `CommandExecutor::execute_without_deadline`.
func (p *prerequisiteExecutor) ExecuteWithoutDeadline(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.value.ExecuteWithoutDeadline(command)
}

// Rust: `CommandExecutor::execute_with_stdin_without_deadline`.
func (p *prerequisiteExecutor) ExecuteWithStdinWithoutDeadline(command *core.CommandSpec, input io.Reader) (core.CommandOutput, error) {
	return p.value.ExecuteWithStdinWithoutDeadline(command, input)
}

// Rust: `CommandExecutor::cancellation_requested_without_deadline`.
func (p *prerequisiteExecutor) CancellationRequestedWithoutDeadline() bool {
	return p.value.IsCancelledWithoutDeadline()
}

// Rust: `CommandExecutor::execute`.
func (p *prerequisiteExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.withProbeTimeout(command, func(executor *core.CancellableProcessExecutor) (core.CommandOutput, error) {
		return executor.Execute(command)
	})
}

// The trait's default cleanup methods run the command as `execute` does.
func (p *prerequisiteExecutor) ExecuteCleanup(command *core.CommandSpec) (core.CommandOutput, error) {
	return p.Execute(command)
}

func (p *prerequisiteExecutor) ExecuteCleanupWithTimeout(command *core.CommandSpec, _ time.Duration) (core.CommandOutput, error) {
	return p.ExecuteCleanup(command)
}

// Rust: `CommandExecutor::cancellation_requested`.
func (p *prerequisiteExecutor) CancellationRequested() bool {
	return p.value.IsCancelled()
}
