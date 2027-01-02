// Port of mj-controller/src/controller/container_upgrade.rs.

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/buildcache"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Historical recreation may have started a replacement before publishing
// Running. A live journal wins over every older checkpoint.
func (c *Controller) ReconnectLegacyRestart(ctx context.Context, sessionID string, executor core.CommandExecutor) (bool, error) {
	return store.Run(ctx, sessionID, "observe legacy Restart worker", executor, func(ctx context.Context) (bool, error) {
		backend, root, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return false, err
		}
		output, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, root)
		if err != nil {
			return false, err
		}
		if output.Status != 0 {
			return false, errors.New("cannot establish legacy worker liveness; retaining its checkpoint and environment")
		}
		if strings.TrimSpace(string(output.Stdout)) == "dead" {
			return false, nil
		}
		if err := executor.BeginResumableWork(); err != nil {
			return false, err
		}
		plan, err := targets.ReconnectPlan(&backend, sessionID)
		if err != nil {
			return false, err
		}
		if len(plan.Commands) == 0 {
			return false, errors.New("legacy reconnect plan is empty")
		}
		reconnect := plan.Commands[0]
		connection, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, &reconnect, sessionID, executor, &backend, root, 300*time.Second)
		if err != nil {
			return false, err
		}
		// This call only observes the worker; the session actor makes its own
		// connection.
		defer connection.Close()
		if connection.OperationalState().Execution == core.RelayExecutionStateClosed {
			if err := executor.EndResumableWork("restore sealed legacy Restart"); err != nil {
				return false, err
			}
			return false, nil
		}
		harness := c.State.Sessions.GetShared(sessionID).HarnessKind
		native, err := sessionruntime.WaitForNativeSession(ctx, connection, executor, harness)
		if err != nil {
			return false, err
		}
		if _, err := c.reconcileInPlaceMoveForRepair(ctx, sessionID, connection, executor); err != nil {
			return false, err
		}
		if err := c.MarkWorkerConnected(ctx, sessionID, &native); err != nil {
			return false, err
		}
		return true, nil
	})
}

// Replace an explicitly selected container under the worker's atomic idle
// reservation. The private journal and profile are transferred separately from retained
// workspace/cache mounts; no checkpoint or worker-root reset is involved.
//
// Session ownership is an explicit capability.
func (c *Controller) UpgradeContainerWorker(ctx context.Context, admission *core.SessionAdmission, sessionID string, plan *targets.RetainedContainer, recovering bool, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, commit func() (bool, error), worker LifecycleWorker) error {
	if worker.Prepared != nil && worker.Prepared.Err != nil {
		return worker.Prepared.Err
	}
	record := c.State.Sessions.GetShared(sessionID)
	if record == nil {
		return errors.New("session missing")
	}
	target := record.Target
	if target == nil {
		return errors.New("container upgrade target disappeared")
	}
	backend, err := targets.BackendLocator(target, record, &c.Config)
	if err != nil {
		return err
	}
	if worker.Prepared != nil {
		if err := worker.Prepared.checkPlacement(backend, "container"); err != nil {
			return err
		}
	}
	root, err := core.WorkerRoot(&backend, sessionID)
	if err != nil {
		return err
	}
	reconnectPlan, err := targets.ReconnectPlan(&backend, sessionID)
	if err != nil {
		return err
	}
	if len(reconnectPlan.Commands) == 0 {
		return errors.New("worker reconnect plan is empty")
	}
	reconnect := reconnectPlan.Commands[0]
	for {
		if executor.CancellationRequested() {
			return core.OperationCancelled("pending container upgrade cancelled; environment retained")
		}
		attempt, err := c.upgradeContainerWorkerAttempt(ctx, admission, record, target, &backend, root, &reconnect, plan, recovering, executor, manager, commit, worker)
		if err != nil {
			return err
		}
		if attempt {
			return nil
		}
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
		if err := waitForContainerUpgrade(ctx, executor); err != nil {
			return err
		}
	}
}

// confirmUpgradeSource reports whether the container under the plan's name is
// still its confirmed source. Until the upgrade commits nothing can replace
// the container without that source, so its loss ends the upgrade while it
// can still be cancelled, before anything runs in whatever now has the name.
func confirmUpgradeSource(plan *targets.RetainedContainer, committed bool, executor core.CommandExecutor) (bool, error) {
	source, err := plan.SourceIsCurrent(executor)
	if err != nil {
		return false, err
	}
	if !source && !committed {
		return false, store.ContainerUpgradeSourceMissing()
	}
	return source, nil
}

// One pass of the retry loop in [`Controller::upgrade_container_worker`]: the
// worker permit, the idle reservation and the replacement. Nested in
// `upgrade_container_worker` in Rust (the `owner.scope(async { .. })` block).
func (c *Controller) upgradeContainerWorkerAttempt(ctx context.Context, admission *core.SessionAdmission, record *core.SessionRecord, target core.TargetLocator, backend *core.TargetsTargetLocator, root string, reconnect *core.CommandSpec, plan *targets.RetainedContainer, recovering bool, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, commit func() (bool, error), worker LifecycleWorker) (bool, error) {
	sessionID := record.ID
	owner, err := store.WorkerPermitAcquire(ctx, sessionID, admission)
	if err != nil {
		return false, err
	}
	defer owner.Release()
	ctx = owner.Scope(ctx)
	if err := owner.VerifyTarget(target); err != nil {
		return false, err
	}
	source, err := confirmUpgradeSource(plan, recovering, executor)
	if err != nil {
		return false, err
	}
	// The lease is dropped on every exit that has not handed it to its
	// replacement connection.
	var lease *IdleWorkspaceLease
	defer func() { dropIdleWorkspaceLease(lease) }()
	ensureSourceRunning := func() error {
		recovery, err := targets.TargetRecoveryPlan(backend, sessionID)
		if err != nil {
			return err
		}
		_, err = targets.EnsureRecoveryTargetRunning(executor, recovery)
		return err
	}
	if source {
		if recovering {
			if err := ensureSourceRunning(); err != nil {
				return false, err
			}
		}
		// Prepare while the source can still run, also when a previous daemon
		// committed the upgrade and stopped. Staging needs a running container.
		if worker.Prepared == nil {
			return false, worker.Request
		}
		liveness, err := worker.containerControl(owner, backend, executor, "liveness", source)
		if err != nil {
			return false, fmt.Errorf("cannot establish source worker liveness; container retained: %w", err)
		}
		if strings.TrimSpace(string(liveness.Stdout)) == "dead" {
			if !recovering {
				// Restart agent is not offered while this upgrade is retained,
				// and needs a live worker anyway.
				return false, core.RefusalPreconditionf("The agent's worker is not running, so the container was not upgraded. Cancel this upgrade and wait for Mjolnir to reconnect the agent, or Resume the session if it failed. Then upgrade the container again.").Final()
			}
		} else {
			handle, err := whileUpgradeActive(ctx, executor, func(ctx context.Context) (*sessionruntime.ManagedSessionHandle, error) {
				return manager.WaitForSession(ctx, sessionID, 5*time.Second)
			})
			if err != nil {
				return false, err
			}
			// The worker can stay busy for a whole turn, and every pass comes
			// here. Cancelling the running sync each time would keep a long
			// one from ever finishing, so let it end and try again.
			syncExclusion, free := manager.SessionGate.ProjectMemorySyncSlot(sessionID).TryExclusive()
			if !free {
				return false, nil
			}
			defer syncExclusion.Release()
			if err := executor.EndResumableWork("container worker swap"); err != nil {
				return false, err
			}
			acquired, err := whileUpgradeActive(ctx, executor, func(ctx context.Context) (idleLeaseAcquisition, error) {
				lease, ok, err := idleWorkspaceLeaseAcquireForReplacement(ctx, admission, handle, record.HarnessKind, core.WorkerReplacementOther)
				if err != nil || !ok {
					return idleLeaseAcquisition{}, err
				}
				return idleLeaseAcquisition{lease: &lease}, nil
			})
			if err != nil {
				return false, err
			}
			if acquired.lease == nil {
				if err := executor.BeginResumableWork(); err != nil {
					return false, err
				}
				return false, nil
			}
			lease = acquired.lease
			if lease.protocolVersion() < 21 {
				return false, errors.New("this worker predates atomic idle reservation; upgrade its worker in place before upgrading the container")
			}
			verified, err := lease.verifyForUpgrade(ctx)
			if err != nil {
				return false, err
			}
			if !verified {
				if err := executor.BeginResumableWork(); err != nil {
					return false, err
				}
				return false, nil
			}
		}
	}
	committed, err := commit()
	if err != nil {
		return false, err
	}
	if !committed {
		if err := executor.BeginResumableWork(); err != nil {
			return false, err
		}
		return false, nil
	}
	if source {
		if err := ensureSourceRunning(); err != nil {
			return false, fmt.Errorf("restore Mjolnir worker target: %w", err)
		}
		if _, err := worker.containerControl(owner, backend, executor, "stop", source); err != nil {
			return false, err
		}
		// The source and the committed intent survive handoff.
		// Copy only control state; mounted caches are excluded.
		if err := executor.BeginResumableWork(); err != nil {
			return false, err
		}
		// Discard the source pin before archiving the stopped worker root.
		worker.Prepared.closeSourceControl()
		if err := plan.CaptureControlState(executor); err != nil {
			return false, err
		}
	}
	if err := executor.EndResumableWork("replace session container"); err != nil {
		return false, err
	}
	identity, err := store.OwnershipIdentity()
	if err != nil {
		return false, err
	}
	// After control state is restored Replace only reconnects to the
	// existing replacement. Keep catalogs staged there by an earlier attempt.
	var envID string
	if !plan.ControlStateRestored {
		envID, err = store.AdmitEnvironmentWorkerID(sessionID, target)
		if err != nil {
			return false, err
		}
	}
	if err := plan.Replace(sessionID, identity.String(), executor); err != nil {
		return false, err
	}
	workerstaging.ForgetCatalogCacheForEnvironment(envID)
	if err := executor.BeginResumableWork(); err != nil {
		return false, err
	}
	liveness, err := worker.containerControl(owner, backend, executor, "liveness", false)
	if err != nil {
		return false, fmt.Errorf("cannot establish replacement worker liveness; environment retained: %w", err)
	}
	dead := strings.TrimSpace(string(liveness.Stdout)) == "dead"
	if !plan.ControlStateRestored {
		if dead {
			if err := plan.RestoreControlState(executor); err != nil {
				return false, err
			}
		}
		plan.ControlStateRestored = true
		if err := store.PrepareContainerUpgrade(sessionID, plan.OperationID, *plan); err != nil {
			return false, err
		}
	}
	connect := func() (*sessionruntime.StandaloneSession, error) {
		connection, err := sessionruntime.ConnectStartedWorkerWithTimeout(ctx, reconnect, sessionID, executor, backend, root, 300*time.Second)
		if err != nil {
			return nil, err
		}
		if _, err := sessionruntime.WaitForNativeSession(ctx, connection, executor, record.HarnessKind); err != nil {
			connection.Close()
			return nil, err
		}
		return connection, nil
	}
	var connection *sessionruntime.StandaloneSession
	if !dead {
		connection, err = connect()
		// Only a retained worker's own terminal preparation failure permits
		// replacing it. Surface a fresh boot's failure to the caller.
		if _, failed := errors.AsType[sessiontypes.HarnessPreparationFailure](err); err != nil && (source || !failed) {
			return false, err
		}
	}
	if connection == nil {
		if err := c.startReplacementWorker(ctx, owner, target, backend, root, executor, worker, !dead); err != nil {
			return false, err
		}
		if err := executor.BeginResumableWork(); err != nil {
			return false, err
		}
		connection, err = connect()
		if err != nil {
			return false, err
		}
	}
	// The replacement connection is closed on every exit that has not handed
	// it to the lease. A recovered upgrade has no lease to hand it to.
	handedOn := false
	defer func() {
		if !handedOn {
			connection.Close()
		}
	}()
	receipt, err := connection.ParkedMoveReceipt(ctx, sessionID)
	if err != nil {
		return false, err
	}
	if err := c.settleWorkerRestart(owner, connection.Snapshot(), receipt); err != nil {
		return false, err
	}
	if lease != nil {
		replacing := lease
		lease = nil
		handedOn = true
		replacing.finishReplacement(*connection)
	}
	return true, nil
}

// ErrContainerControlNeedsPreparation asks the lifecycle to stage a private
// executable even if the installed file has the expected digest.
var ErrContainerControlNeedsPreparation = errors.New("container worker control needs preparation")

// Only status 78 proves no command ran. Retry with a private pin for the
// container serving this command. The replacement's pin also serves launch.
func (worker LifecycleWorker) containerControl(owner *store.WorkerPermit, backend *core.TargetsTargetLocator, executor core.CommandExecutor, subcommand string, source bool) (core.CommandOutput, error) {
	sessionID := owner.SessionID()
	root, err := core.WorkerRoot(backend, sessionID)
	if err != nil {
		return core.CommandOutput{}, err
	}
	var installed core.CommandSpec
	var purpose string
	switch subcommand {
	case "liveness":
		installed = workerstaging.WorkerLivenessCommand(backend, root).UnstagedCommand()
		purpose = "probe replacement worker liveness"
	case "stop":
		installed = workerstaging.StopWorkerCommand(backend, root).UnstagedCommand()
		purpose = "stop failed replacement worker"
	default:
		return core.CommandOutput{}, fmt.Errorf("unknown container control %q", subcommand)
	}
	output, err := executor.Execute(&installed)
	if err != nil {
		return core.CommandOutput{}, err
	}
	if output.Status != targets.WorkerControlUnstagedStatus {
		return targets.CheckOutput(&installed, output)
	}
	if worker.Prepared == nil {
		return output, ErrContainerControlNeedsPreparation
	}
	var staging *workerstaging.PreparedWorkerBinary
	if source {
		staging = worker.Prepared.sourceControl
		purpose = "run source worker " + subcommand
	} else {
		staging, err = worker.containerReplacementCandidate(backend, sessionID, executor)
		if err != nil {
			return output, err
		}
	}
	if staging == nil {
		return output, ErrContainerControlNeedsPreparation
	}
	executable, err := staging.Executable()
	if err != nil {
		return core.CommandOutput{}, err
	}
	command := launchfence.Command(backend, executable, subcommand, "--root", root).WithPurpose(purpose)
	return targets.ExecuteChecked(executor, command)
}

// Resolve the candidate before stopping a failed worker. Preparation may
// need another pass outside admission, even for an image-carried worker.
func (worker LifecycleWorker) containerReplacementCandidate(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) (*workerstaging.PreparedWorkerBinary, error) {
	if worker.Prepared == nil {
		return nil, worker.Request
	}
	if !worker.Prepared.ImageWorker || worker.Prepared.Candidate != nil {
		return worker.Prepared.Candidate, nil
	}
	build, carried, err := workerstaging.ImageWorkerBuild(backend, executor)
	if err != nil {
		return nil, err
	}
	if !carried || build != core.WorkerBuildID() {
		return nil, worker.Request
	}
	// The probe and launch share the same private image link. PreparedWorker
	// closes it on every exit, just like a host candidate.
	worker.Prepared.Candidate, err = workerstaging.StageWorkerBinaryForUpgrade(executor, backend, sessionID, workerstaging.WorkerInstallImage{})
	return worker.Prepared.Candidate, err
}

// Only a dead probe or a confirmed stop permits another start. Never
// overwrite a journal a replacement already advanced.
func (c *Controller) startReplacementWorker(ctx context.Context, owner *store.WorkerPermit, target core.TargetLocator, backend *core.TargetsTargetLocator, root string, executor core.CommandExecutor, worker LifecycleWorker, stopFailedWorker bool) error {
	sessionID := owner.SessionID()
	staging, err := worker.containerReplacementCandidate(backend, sessionID, executor)
	if err != nil {
		return err
	}
	if stopFailedWorker {
		if err := executor.EndResumableWork("stop failed container worker"); err != nil {
			return err
		}
		if _, err := worker.containerControl(owner, backend, executor, "stop", false); err != nil {
			return err
		}
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
	}
	if err := workerstaging.FenceDeadWorkerUsingCandidate(ctx, owner, executor, backend, root, staging); err != nil {
		return err
	}
	if err := owner.SettleDeadRestart(ctx, target); err != nil {
		return err
	}
	launch, err := c.currentWorkerLaunchConfig(sessionID, backend)
	if err != nil {
		return err
	}
	if err := executor.EndResumableWork("start container worker"); err != nil {
		return err
	}
	if staging != nil {
		if err := staging.InstallWithExecutor(owner, executor); err != nil {
			return err
		}
	}
	if err := c.prepareLaunchConfig(ctx, sessionID, backend, &launch, executor); err != nil {
		return err
	}
	if err := owner.BeginRestart(ctx, target, core.WorkerBuildID()); err != nil {
		return err
	}
	settings, err := workerstaging.EncodeWorkerLaunchSettings(&launch)
	if err != nil {
		return err
	}
	return workerstaging.StartWorkerDurably(ctx, owner, target, executor, backend, root, &c.Config.Github, settings)
}

// The answer of an idle reservation: nil when the worker is not idle yet.
// Nested in `upgrade_container_worker` in Rust, where the answer is an
// `Option`.
type idleLeaseAcquisition struct {
	lease *IdleWorkspaceLease
}

// Dropping an idle reservation disconnects its lease, which cancels the
// worker's barrier, and gives up its worker permit. Rust runs this as
// `Drop`; the Go lease has no destructor, so every exit that still holds one
// calls this. Closing a lease already handed back is harmless.
func dropIdleWorkspaceLease(lease *IdleWorkspaceLease) {
	if lease == nil {
		return
	}
	lease.lease.Close()
	lease.workerOwner.Release()
}

// The wait between two attempts, under the stage that tells the person why
// nothing is moving. Nested in `upgrade_container_worker` in Rust (`_stage`
// and `tokio::time::sleep`); the attempt ends with its context.
func waitForContainerUpgrade(ctx context.Context, executor core.CommandExecutor) error {
	stage := core.NewProvisionStageGuard(executor, core.ProvisionStage{Kind: core.ProvisionStageWaitingForContainerUpgrade})
	defer stage.End()
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Controller) RecoverRemovedRestartContainer(ctx context.Context, sessionID string, executor core.CommandExecutor) error {
	return c.recoverRemovedContainerWithMode(ctx, sessionID, executor, false, resumeRepair{}, nil)
}

func (c *Controller) recoverRemovedResumeContainer(ctx context.Context, sessionID string, resume resumeRepair, executor core.CommandExecutor, accountHolds AccountHolds) error {
	result := c.recoverRemovedContainerWithMode(ctx, sessionID, executor, true, resume, accountHolds)
	// A handoff is not a failure of the repair, as in settleRepairFailure.
	if result != nil && !isAccountHold(result) && !repairInterrupted(executor, result) {
		current := c.State.Sessions.GetMut(sessionID)
		if current == nil {
			return errors.New("repair session missing")
		}
		current.State = core.SessionStateError
		message := fmt.Sprintf("%s. Storage and current work were kept; retry Resume.", result.Error())
		current.LastError = &message
		if err := c.persistSessionState(sessionID); err != nil {
			return err
		}
	}
	return result
}

func (c *Controller) recoverRemovedContainerWithMode(ctx context.Context, sessionID string, executor core.CommandExecutor, forResume bool, resume resumeRepair, accountHolds AccountHolds) error {
	record, ok := c.State.Sessions.Get(sessionID)
	if !ok {
		return errors.New("session missing")
	}
	var selection restoreSelection
	var err error
	if forResume {
		selection, err = c.repairSelection(resume, &record)
	} else {
		// Legacy Restart stages a full archive after recreating the container,
		// even when the checkout survives.
		selection, err = selectRestoreSource(&record, &c.Config, restoreScopeFullRestore, nil)
	}
	if err != nil {
		return err
	}
	// A session that names no native conversation needs nothing from a copy, so
	// a copy that failed verification does not stop its repair;
	// recoverMissingParentData reports the failures once the container is back.
	if _, none := selection.Source.(restoreSourceNone); none && !(forResume && record.NativeSessionID == nil) {
		if _, err := selection.intoSource(); err != nil {
			return err
		}
		return errors.New("The retained workspace was kept but no recovery copy holds the missing parent history. Supply a recovery archive and retry Resume.")
	}
	configured, err := SessionTarget(&c.Config, record.BundleID, record.TargetTemplateID, executor)
	if err != nil {
		return err
	}
	target, err := backendTarget(configured, core.AppliedContainerSettingsOf(&record).ResourceAllocation, containerOverridesForSession(&record))
	if err != nil {
		return err
	}
	if err := c.addRiverRuntime(&record, &target, executor); err != nil {
		return err
	}
	enforceCgroupCapableLimits(&target, nil, executor)
	canonical := record.Target
	if canonical == nil {
		name, err := core.ResourceName(sessionID)
		if err != nil {
			return err
		}
		canonical, err = locatorAfterProvisionNamed(configured, &target, sessionID, nil, executor, name)
		if err != nil {
			return err
		}
	}
	locator, err := targets.BackendLocator(canonical, &record, &c.Config)
	if err != nil {
		return err
	}
	{
		current := c.sessionForUpdate(sessionID)
		current.Target = canonical
		if !forResume {
			current.State = core.SessionStateClosing
		}
	}
	if err := c.persistSessionState(sessionID); err != nil {
		return err
	}
	_, template, ok := target.ImageHost()
	if !ok {
		return errors.New("legacy target is not a supported container")
	}
	mounts := slices.Clone(core.AppliedContainerSettingsOf(&record).AdditionalMounts)
	// Reattach recorded cache storage without discovery, allocation or
	// release. Historical applied settings contain only user attachments.
	retain := func(mountSource string, destination string) error {
		index := slices.IndexFunc(mounts, func(mount core.AdditionalMount) bool {
			return core.HostPathEqual(mount.Destination, destination)
		})
		if index >= 0 {
			mount := mounts[index]
			if !(core.HostPathEqual(mount.Source, mountSource) && mount.Access == core.MountAccessRw) {
				return errors.New("recorded cache mount conflicts with a retained attachment")
			}
		} else {
			mounts = append(mounts, core.AdditionalMount{
				Source:      mountSource,
				Destination: destination,
				Access:      core.MountAccessRw,
			})
		}
		return nil
	}
	if cache := record.BuildCache; cache != nil {
		if err := retain(cache.Directory, cache.Directory); err != nil {
			return err
		}
		if root, ok := cache.MountedTargetRoot(); ok {
			if err := retain(root, root); err != nil {
				return err
			}
		}
	}
	if record.TargetRuntime != nil && record.TargetRuntime.ToolCache != nil {
		cache := record.TargetRuntime.ToolCache
		var host buildcache.CacheHost
		switch locator.Kind {
		case core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker, core.TargetsTargetLocatorSshAppleContainer:
			ssh := locator.SSH.Clone()
			host = buildcache.CacheHost{SSH: &ssh}
		default:
		}
		if cache.Host != host.Key() {
			return errors.New("recorded native cache host changed; refusing legacy recovery")
		}
		if err := retain(cache.Directory, cache.Directory); err != nil {
			return err
		}
		home, err := host.Home(executor)
		if err != nil {
			return err
		}
		if err := retain(core.Join(home, ".nx"), cache.NxHome); err != nil {
			return err
		}
	}
	identity, err := store.OwnershipIdentity()
	if err != nil {
		return err
	}
	if forResume {
		// Recreating the container can take minutes. A handoff must not wait
		// for it: the accepted Resume replays under the next daemon.
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
	}
	envID, err := store.AdmitEnvironmentWorkerID(sessionID, canonical)
	if err != nil {
		return err
	}
	restoreRepositories, err := targets.RecoverRemovedContainer(
		&locator,
		template,
		sessionID,
		identity.String(),
		mounts,
		core.ContainerWorkspaceRoot(record.ContainerWorkspace),
		forResume,
		executor,
	)
	if err != nil {
		return err
	}
	workerstaging.ForgetCatalogCacheForEnvironment(envID)
	if forResume {
		if err := executor.EndResumableWork("recover removed container"); err != nil {
			return err
		}
	}
	{
		current := c.sessionForUpdate(sessionID)
		if !forResume {
			current.State = core.SessionStateClosing
		}
	}
	if err := c.persistSessionState(sessionID); err != nil {
		return err
	}
	if !forResume {
		return c.restoreLegacyContainer(ctx, sessionID, restoreRepositories, executor)
	}
	if restoreRepositories {
		return errors.New("retained workspace disappeared while replacing its container; recovery copy and any remaining storage were kept")
	}
	// Only the recreated container can show which account the Move committed.
	changed, err := c.settleCommittedInPlaceReload(sessionID, executor)
	if err != nil {
		return c.settleRepairFailure(sessionID, executor, err)
	}
	if changed {
		resume.selection = nil
	}
	record = *c.State.Sessions.GetShared(sessionID)
	if err := accountHolds.Refusal(record.LastProfile); err != nil {
		return c.settleRepairFailure(sessionID, executor, err)
	}
	environment := classifyResumeEnvironment(ctx, c, sessionID, executor)
	switch environment := environment.(type) {
	case resumeEnvironmentCheckoutMissing:
		selection, err := selectRestoreSource(&record, &c.Config, restoreScopeGitOnly, nil)
		if err != nil {
			return err
		}
		_, err = c.recoverMissingCheckout(ctx, sessionID, resume, executor, &selection, environment.worker(LifecycleWorker{}), nil)
		return err
	case resumeEnvironmentWorkerMissing:
		if record.NativeSessionID == nil {
			_, err := c.repairExistingEnvironment(ctx, sessionID, retainedWorkerMissing{}, resume, executor, LifecycleWorker{}, nil)
			return err
		}
	case resumeEnvironmentUnknown:
		return fmt.Errorf("replacement storage was kept; retry Resume when its components are reachable: %w", environment.value)
	default:
	}
	_, err = c.recoverMissingParentData(ctx, sessionID, resume, executor, LifecycleWorker{})
	return err
}

// The session's record for an edit under the controller's own state, which
// Rust reads with `get_mut(..).unwrap()` right after the record was
// written.
func (c *Controller) sessionForUpdate(sessionID string) *core.SessionRecord {
	current := c.State.Sessions.GetMut(sessionID)
	if current == nil {
		panic("called `Option::unwrap()` on a `None` value")
	}
	return current
}

func (c *Controller) containerSettingsSession(sessionID string) (*core.SessionRecord, error) {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, core.RefusalPreconditionf("session is missing")
	}
	return session, nil
}

func (c *Controller) PlanContainerUpgrade(sessionID string, operationID string, executor core.CommandExecutor, accountHolds AccountHolds) (targets.RetainedContainer, error) {
	return c.planContainerReplacement(sessionID, operationID, nil, executor, accountHolds)
}

// editableContainer returns the applied snapshot and template only when the
// configured engine still reaches this session's own container.
func (c *Controller) editableContainer(sessionID string) (*core.ContainerSettings, *core.ContainerTemplate, error) {
	record, err := c.containerSettingsSession(sessionID)
	if err != nil {
		return nil, nil, err
	}
	if err := record.RequireNoPendingResize(); err != nil {
		return nil, nil, err
	}
	switch record.State {
	case core.SessionStateRunning, core.SessionStateDisconnected, core.SessionStateParked:
	default:
		return nil, nil, nil
	}
	if !ownsStorageEditableContainer(record.Target) {
		return nil, nil, nil
	}
	current, err := record.TargetRuntimeSettings(&c.Config)
	if err != nil {
		return nil, nil, err
	}
	template, err := c.Config.ConfiguredTarget(record.TargetTemplateID)
	if err != nil {
		return nil, nil, err
	}
	configured := core.TargetRuntimeSettingsFromTemplate(template)
	if configured.Kind != current.Kind || !targetConnectionsEqual(configured.Connection, current.Connection) {
		return nil, nil, nil
	}
	// Desired settings on old records may already differ from their live
	// mounts. Only an applied snapshot identifies which binds we may edit.
	applied := current.ContainerSettings
	if applied == nil {
		return nil, nil, nil
	}
	return applied, template.Container(), nil
}

// ContainerResize is a change to an existing container. Size is the requested
// limit, even when the request clears an override back to a target default.
type ContainerResize struct {
	Backend core.TargetsTargetLocator
	Size    core.SessionResourceAllocationContainer
}

// PlanContainerResize does not inspect, start or change the container.
func (c *Controller) PlanContainerResize(sessionID string, settings *core.ContainerSettingsChange) (*ContainerResize, error) {
	applied, template, err := c.editableContainer(sessionID)
	if err != nil || applied == nil || !slices.Equal(applied.AdditionalMounts, settings.Mounts) {
		return nil, err
	}
	// A lost reply leaves the earlier update free to land later. Only a
	// replacement can apply new settings independently of that command.
	if applied.UnconfirmedResize != nil {
		return nil, nil
	}
	size, ok := effectiveContainerSize(template, settings.ResourceAllocation).(core.SessionResourceAllocationContainer)
	if !ok {
		return nil, nil
	}
	record := c.State.Sessions.GetShared(sessionID)
	if applied.ResourceAllocation == size && effectiveContainerSize(template, record.ResourceAllocation) == size {
		return nil, nil
	}
	backend, err := targets.BackendLocator(record.Target, record, &c.Config)
	if err != nil {
		return nil, err
	}
	return &ContainerResize{Backend: backend, Size: size}, nil
}

// Neither engine removes a limit on update with a zero value.
func effectiveContainerSize(template *core.ContainerTemplate, override core.SessionResourceAllocation) core.SessionResourceAllocation {
	if override == nil {
		if defaults := template.DefaultHostContainerSize(); defaults != nil {
			return core.SessionResourceAllocationContainer(*defaults)
		}
	}
	return override
}

// PlanContainerSettingsReplacement plans the replacement that applies settings
// to the session's container now. It reports false when the settings can only
// wait for the next container. Planning starts nothing: a parked session is
// woken once its owner has confirmed the plan.
func (c *Controller) PlanContainerSettingsReplacement(sessionID string, operationID string, settings *core.ContainerSettingsChange, executor core.CommandExecutor, accountHolds AccountHolds) (targets.RetainedContainer, bool, error) {
	applied, template, err := c.editableContainer(sessionID)
	if err != nil || applied == nil {
		return targets.RetainedContainer{}, false, err
	}
	if ((applied.UnconfirmedResize == nil || applied.ResourceAllocation == *applied.UnconfirmedResize) &&
		reflect.DeepEqual(applied.ResourceAllocation, effectiveContainerSize(template, settings.ResourceAllocation)) &&
		slices.Equal(applied.AdditionalMounts, settings.Mounts)) ||
		slices.ContainsFunc(settings.Mounts, func(mount core.AdditionalMount) bool { return mount.Access == core.MountAccessCow }) {
		return targets.RetainedContainer{}, false, nil
	}
	if _, err := c.ValidateSessionContainerSettings(sessionID, settings.ResourceAllocation, settings.Mounts, executor); err != nil {
		return targets.RetainedContainer{}, false, err
	}
	plan, err := c.planContainerReplacement(sessionID, operationID, settings, executor, accountHolds)
	if errors.Is(err, targets.ErrRetainedContainerMissing) {
		return targets.RetainedContainer{}, false, nil
	}
	if err != nil {
		if refusal, ok := core.RefusalOf(err); ok {
			if code, ok := refusal.Code(); ok && code == "container-storage-not-preserved" {
				return targets.RetainedContainer{}, false, nil
			}
		}
		return targets.RetainedContainer{}, false, err
	}
	return plan, true, nil
}

// A container this session owns, on an engine whose binds can be edited:
// Podman or Docker, local or over SSH, and not borrowed from a parent.
func ownsStorageEditableContainer(locator core.TargetLocator) bool {
	switch locator := locator.(type) {
	case core.TargetLocatorLocalPodman:
		return locator.BorrowedFrom == nil
	case core.TargetLocatorSshPodman:
		return locator.BorrowedFrom == nil
	case core.TargetLocatorLocalDocker:
		return locator.BorrowedFrom == nil
	case core.TargetLocatorSshDocker:
		return locator.BorrowedFrom == nil
	default:
		return false
	}
}

// Rust compares two connections with `!=`: the same kind and, for SSH, the
// same destination, user, key and extra arguments.
func targetConnectionsEqual(left core.TargetConnection, right core.TargetConnection) bool {
	switch left := left.(type) {
	case core.TargetConnectionLocal:
		_, ok := right.(core.TargetConnectionLocal)
		return ok
	case core.TargetConnectionSsh:
		other, ok := right.(core.TargetConnectionSsh)
		return ok && left.SSH.Host == other.SSH.Host &&
			reflect.DeepEqual(left.SSH.User, other.SSH.User) &&
			reflect.DeepEqual(left.SSH.IdentityFile, other.SSH.IdentityFile) &&
			slices.Equal(left.SSH.ExtraArgs, other.SSH.ExtraArgs)
	case core.TargetConnectionAws:
		return reflect.DeepEqual(left, right)
	}
	panic(fmt.Sprintf("unclassified target connection %T", left))
}

// The container settings a target template names, when its target can be
// replaced with storage preserved.
func replaceableContainerTemplate(template core.TargetTemplate) (core.ContainerTemplate, bool) {
	switch template := template.(type) {
	case core.TargetTemplateLocalPodman:
		return template.ContainerTemplate, true
	case core.TargetTemplateLocalDocker:
		return template.ContainerTemplate, true
	case core.TargetTemplateSshPodman:
		return template.ContainerTemplate, true
	case core.TargetTemplateSshDocker:
		return template.ContainerTemplate, true
	case core.TargetTemplateSshNitro:
		return template.ContainerTemplate, true
	default:
		return core.ContainerTemplate{}, false
	}
}

func (c *Controller) planContainerReplacement(sessionID string, operationID string, settings *core.ContainerSettingsChange, executor core.CommandExecutor, accountHolds AccountHolds) (targets.RetainedContainer, error) {
	session, err := c.containerSettingsSession(sessionID)
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	if err := session.RequireNoPendingResize(); err != nil {
		return targets.RetainedContainer{}, err
	}
	if session.Target == nil {
		return targets.RetainedContainer{}, core.RefusalPreconditionf("session has no retained container")
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	resolved, err := SessionTarget(&c.Config, session.BundleID, session.TargetTemplateID, executor)
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	container, ok := replaceableContainerTemplate(resolved)
	if !ok {
		return targets.RetainedContainer{}, core.RefusalPreconditionf("this target does not support storage-preserving container upgrades")
	}
	workspace := core.ContainerWorkspaceRoot(session.ContainerWorkspace)
	root, err := core.WorkerRoot(&backend, sessionID)
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	runtime, err := session.TargetRuntimeSettings(&c.Config)
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	referenced := make(map[string]struct{}, len(runtime.EnvironmentReferences))
	for name := range runtime.EnvironmentReferences {
		referenced[name] = struct{}{}
	}
	plan, err := targets.InspectRetainedContainer(
		&backend,
		sessionID,
		container.Image,
		operationID,
		workspace,
		root,
		referenced,
		session.State == core.SessionStateParked,
		executor,
	)
	if errors.Is(err, targets.ErrRetainedContainerMissing) {
		// The person learns why the container cannot be upgraded; callers
		// still find the sentinel with errors.Is.
		return targets.RetainedContainer{}, core.RefusalPreconditionf("the existing container is missing; Restart and upgrade cannot reconstruct its filesystem").Wrap(err)
	}
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	if settings != nil {
		if err := plan.ApplySettings(core.AppliedContainerSettingsOf(session).AdditionalMounts, settings, workspace, &container); err != nil {
			return targets.RetainedContainer{}, err
		}
	}
	if !(container.PullPolicy != core.ImagePullPolicyNever || plan.PreparedImage != nil) {
		return targets.RetainedContainer{}, core.RefusalPreconditionf("target image is not cached and pull_policy is never; fetch the image before requesting an upgrade")
	}
	// The replacement relaunches the session's current profile in the
	// retained runtime. Every route to a new replacement plans here first,
	// and a confirmation plans again before it records anything, so this is
	// the one check that the account can log in there and is not held. A
	// recorded replacement does not plan again, so its recovery finishes.
	profile, err := c.Config.NamedProfile(session.LastProfile)
	if err != nil {
		return targets.RetainedContainer{}, err
	}
	if err := c.launchRefusal(session, session.LastProfile, profile, session.TargetTemplateID, true); err != nil {
		return targets.RetainedContainer{}, err
	}
	if err := accountHolds.Refusal(session.LastProfile); err != nil {
		return targets.RetainedContainer{}, err
	}
	return plan, nil
}

func (c *Controller) RecordContainerUpgrade(sessionID string, plan *targets.RetainedContainer) error {
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return errors.New("session disappeared during container upgrade")
	}
	if record.TargetRuntime != nil && record.TargetRuntime.ContainerSettings != nil {
		runtime := *record.TargetRuntime
		settings := *runtime.ContainerSettings
		if plan.ReplacesSettings() {
			settings = core.ContainerSettingsRequested(record)
			// Clearing an override can still create a bounded container.
			if size := plan.ReplacementSize(); size != nil {
				settings.ResourceAllocation = size
			}
		} else if settings.UnconfirmedResize != nil {
			// The new container inherits the inspected limits. A delayed
			// resize can only affect the old container's immutable ID.
			settings.ResourceAllocation = plan.ReplacementSize()
			settings.UnconfirmedResize = nil
		}
		runtime.ContainerSettings = &settings
		record.TargetRuntime = &runtime
	}
	return c.persistSessionState(sessionID)
}

// Pending relay waits yield immediately when daemon handoff interrupts them.
//
// The wait runs on its own goroutine and is cancelled through its context
// when the executor reports an interruption; it is always awaited, so its
// result is never dropped. A wait that finished before it could be
// cancelled keeps its result, which is the branch Rust's `select!` takes when
// the future is ready.
func whileUpgradeActive[T any](ctx context.Context, executor core.CommandExecutor, future func(ctx context.Context) (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan outcome, 1)
	go func() {
		value, err := future(waitCtx)
		done <- outcome{value: value, err: err}
	}()
	ticker := time.NewTicker(sessionruntime.CancellationPollInterval)
	defer ticker.Stop()
	for {
		select {
		case result := <-done:
			return result.value, result.err
		case <-ticker.C:
			if executor.CancellationRequested() {
				cancel()
				result := <-done
				if result.err == nil {
					return result.value, nil
				}
				var zero T
				return zero, errors.New("container upgrade interrupted; retained intent will recover")
			}
		}
	}
}
