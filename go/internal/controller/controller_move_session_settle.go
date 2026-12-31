// Port of mj-controller/src/controller/move_session.rs: in-place settlement, source cleanup and destination validation.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/launchfence"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func (c *Controller) cleanupSettledMoveKeepS3(ctx context.Context, sessionID string, executor core.CommandExecutor) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil || current.Target == nil {
		return
	}
	backend, err := targets.BackendLocator(current.Target, current, &c.Config)
	if err == nil {
		c.cleanupSettledKeepS3(ctx, sessionID, &backend, executor)
	}
}

func (c *Controller) cleanupSettledKeepS3(ctx context.Context, sessionID string, backend *core.TargetsTargetLocator, executor core.CommandExecutor) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return
	}
	template, ok := c.Config.Targets[current.TargetTemplateID]
	if !ok {
		return
	}
	if err := c.CleanupSessionKeepS3AfterMove(ctx, sessionID, template, backend, executor); err != nil {
		slog.Warn("could not clean up the previous EC2 keep S3 destination after Move", "session_id", sessionID, "error", err)
	}
}

func moveDestinationProfile(op *core.MoveOperation) string {
	if op.Selection.ProfileID != nil {
		return *op.Selection.ProfileID
	}
	return op.SourceProfileID
}

// movedWithoutNativeHistory reports whether the session is on the destination
// of an in-place Move that did not carry its native conversation over, and has
// named no conversation since. It reads only what the Move fixed when it was
// accepted, because a reload that fails after its commit releases the fence.
func (c *Controller) movedWithoutNativeHistory(record *core.SessionRecord) (bool, error) {
	if record.NativeSessionID != nil {
		return false, nil
	}
	op, err := store.LoadMoveOperation(record.ID)
	if err != nil {
		return false, err
	}
	if op == nil || !op.InPlace || record.LastProfile != moveDestinationProfile(op) {
		return false, nil
	}
	continuity, err := c.moveNativeContinuity(op)
	return !continuity, err
}

func (c *Controller) moveNativeContinuity(operation *core.MoveOperation) (bool, error) {
	if preparation := operation.AcceptedPreparation; preparation != nil {
		return !preparation.CrossHarness, nil
	}
	// Rust's `unwrap_or` evaluates the session lookup, and its `?`, whether
	// or not the source profile is still configured.
	session := c.State.Sessions.GetShared(operation.Selection.SessionID)
	if session == nil {
		return false, errors.New("Move session missing")
	}
	sourceKind := session.HarnessKind
	if profile, err := c.Config.NamedProfile(operation.SourceProfileID); err == nil {
		sourceKind = profile.Kind
	}
	return c.Config.NativeContinuity(sourceKind, operation.SourceProfileID, moveDestinationProfile(operation))
}

func (c *Controller) applyInPlaceDestination(operation *core.MoveOperation) error {
	nativeContinuity, err := c.moveNativeContinuity(operation)
	if err != nil {
		return err
	}
	profileID := moveDestinationProfile(operation)
	profile, err := c.Config.NamedProfile(profileID)
	if err != nil {
		return err
	}
	session := c.State.Sessions.GetMut(operation.Selection.SessionID)
	if session == nil {
		return errors.New("Move session missing")
	}
	session.LastProfile = profileID
	session.HarnessKind = profile.Kind
	if operation.Selection.TargetTemplateID != nil {
		session.TargetTemplateID = *operation.Selection.TargetTemplateID
	} else {
		session.TargetTemplateID = operation.SourceTargetTemplateID
	}
	if policy := operation.Selection.Subagents; policy != nil {
		cloned := *policy
		session.Subagents = &cloned
	}
	if choice := operation.Selection.OracleChoice; choice != nil {
		cloned := *choice
		session.OracleChoice = &cloned
	}
	if !nativeContinuity {
		session.NativeSessionID = nil
	}
	session.UpdatedAt = now()
	return nil
}

func (c *Controller) settleRecoveredReloadFailure(operation *core.MoveOperation, executor core.CommandExecutor, message string) error {
	launch, found, err := c.committedInPlaceLaunch(operation, executor)
	if err != nil {
		return err
	}
	failure := committedReloadFailure{message: message}
	if found {
		session := c.State.Sessions.Index(operation.Selection.SessionID)
		failure.aws = launch.WorkerAWS(session.HostOS(&c.Config))
	}
	return c.settleInPlaceReloadFailure(operation, failure)
}

// Publish the new profile and the worker's commitment together. Recovery
// must know the switch happened even if the worker disappears immediately.
func (c *Controller) adoptInPlaceDestination(operation *core.MoveOperation, previous *core.SessionRecord, nativeContinuity bool) error {
	adopted := *operation
	event := core.MoveMachineEventKindReloadCommitted
	if nativeContinuity {
		event = core.MoveMachineEventKindHandoffInstalled
	}
	core.MoveMachineStep(&adopted, core.MoveMachineEvent{Kind: event})
	adopted.UpdatedAt = now()
	id := operation.Selection.SessionID
	if err := store.AdoptMoveDestination(&adopted, c.State.Sessions.Index(id)); err != nil {
		// Repair can save this session again when it reports the failure.
		c.State.Sessions.Insert(id, *previous)
		return err
	}
	*operation = adopted
	return nil
}

// Keep the cross-harness handoff pending until the relay accepts the context.
func installInPlaceHandoff(ctx context.Context, operation *core.MoveOperation, conn *sessionruntime.StandaloneSession, handoff string) error {
	if err := conn.Client.InstallPromptContext(ctx, handoff); err != nil {
		return err
	}
	installed := *operation
	core.MoveMachineStep(&installed, core.MoveMachineEvent{Kind: core.MoveMachineEventKindHandoffInstalled})
	installed.UpdatedAt = now()
	if err := store.SaveMoveOperation(&installed); err != nil {
		return err
	}
	*operation = installed
	return nil
}

func (c *Controller) settleInPlaceReloadFailure(operation *core.MoveOperation, failure committedReloadFailure) error {
	sessionID := operation.Selection.SessionID
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return errors.New("Move session missing")
	}
	previous := *current
	if err := c.applyInPlaceDestination(operation); err != nil {
		return err
	}
	session := c.State.Sessions.GetMut(sessionID)
	if session == nil {
		return errors.New("Move session missing")
	}
	session.State = core.SessionStateError
	lastError := failure.message
	session.LastError = &lastError
	failure.aws.Apply(session)
	if err := store.SaveResumedSession(session, nil); err != nil {
		c.State.Sessions.Insert(sessionID, previous)
		return err
	}
	// Only the first settlement after dispatch release closes queue admission.
	notice := core.NoInPlaceMoveNotice
	if operation.QueueAdmissionIncomplete() {
		notice = core.InPlaceMoveReloadFailed
	}
	// Unfence only after the row names the same account as committed disk.
	// Keep finishMoveResult from saving the settlement without its notice
	// if this transaction fails.
	settled := *operation
	core.MoveMachineStep(&settled, core.MoveMachineEvent{Kind: core.MoveMachineEventKindReloadFailedAfterCommit})
	settled.Error = &failure.message
	settled.UpdatedAt = now()
	if err := store.SaveMoveOperationWithNotice(&settled, notice); err != nil {
		return err
	}
	*operation = settled
	return nil
}

func pendingMoveReload(backend *core.TargetsTargetLocator, id, root string, layout core.WorkerRootLayout, executor core.CommandExecutor) (core.PendingInPlaceReload, bool, error) {
	return readWire[core.PendingInPlaceReload](backend, id, root, layout.PendingReload, executor)
}

func (c *Controller) committedInPlaceLaunch(operation *core.MoveOperation, executor core.CommandExecutor) (core.WorkerLaunchConfig, bool, error) {
	id := operation.Selection.SessionID
	session := c.State.Sessions.GetShared(id)
	if session == nil {
		return core.WorkerLaunchConfig{}, false, errors.New("Move session missing")
	}
	if session.Target == nil {
		return core.WorkerLaunchConfig{}, false, errors.New("Move target missing")
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return core.WorkerLaunchConfig{}, false, err
	}
	root, err := core.WorkerRoot(&backend, id)
	if err != nil {
		return core.WorkerLaunchConfig{}, false, err
	}
	layout, err := workerstaging.SettledWorkerRootLayout(executor, &backend, root, "")
	if err != nil {
		return core.WorkerLaunchConfig{}, false, err
	}
	return committedInPlaceLaunchWithLayout(operation, &backend, root, layout, executor)
}

func committedInPlaceLaunchWithLayout(operation *core.MoveOperation, backend *core.TargetsTargetLocator, root string, layout core.WorkerRootLayout, executor core.CommandExecutor) (core.WorkerLaunchConfig, bool, error) {
	id := operation.Selection.SessionID
	pending, found, err := pendingMoveReload(backend, id, root, layout, executor)
	if err != nil {
		return core.WorkerLaunchConfig{}, false, err
	}
	if found && pending.OperationID == operation.OperationID {
		if err := core.ValidateCandidateID(pending.CandidateID); err != nil {
			return core.WorkerLaunchConfig{}, false, err
		}
		candidate, found, err := readWire[core.WorkerLaunchConfig](
			backend,
			id,
			root,
			fmt.Sprintf("%s/%s/%s", layout.ReloadCandidates, pending.CandidateID, layout.Settings),
			executor,
		)
		if err != nil || found {
			return candidate, found, err
		}
	}
	launch, found, err := readWire[core.WorkerLaunchConfig](backend, id, root, layout.Settings, executor)
	if err != nil {
		return core.WorkerLaunchConfig{}, false, err
	}
	if found && launch.AcceptedReloadOperationID != nil && *launch.AcceptedReloadOperationID == operation.OperationID {
		return launch, true, nil
	}
	return core.WorkerLaunchConfig{}, false, nil
}

func (c *Controller) committedInPlaceFailure(operation *core.MoveOperation, executor core.CommandExecutor) (committedReloadFailure, bool, error) {
	id := operation.Selection.SessionID
	session := c.State.Sessions.GetShared(id)
	if session == nil {
		return committedReloadFailure{}, false, errors.New("Move session missing")
	}
	if session.Target == nil {
		return committedReloadFailure{}, false, errors.New("Move target missing")
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return committedReloadFailure{}, false, err
	}
	root, err := core.WorkerRoot(&backend, id)
	if err != nil {
		return committedReloadFailure{}, false, err
	}
	layout, err := workerstaging.SettledWorkerRootLayout(executor, &backend, root, "")
	if err != nil {
		return committedReloadFailure{}, false, err
	}
	record, _, err := launchfence.ReadWorkerRootWithLayout(executor, &backend, root, layout)
	if err != nil {
		return committedReloadFailure{}, false, err
	}
	if layout.RequireLaunchID && (record.State != worker.LaunchAccepted || record.OperationID == "") {
		return committedReloadFailure{}, false, nil
	}
	exit, found, err := readWorkerExitRecord(&backend, id, root, layout.ExitEvidence, executor)
	if err != nil {
		return committedReloadFailure{}, false, err
	}
	if !found || exit == nil || (layout.RequireLaunchID && exit.LaunchID != record.OperationID) || exit.HarnessStartupFailure == nil {
		return committedReloadFailure{}, false, nil
	}
	liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, id, root)
	if err != nil {
		return committedReloadFailure{}, false, err
	}
	if liveness.Status != 0 {
		return committedReloadFailure{}, false, errors.New("cannot determine failed reload worker liveness")
	}
	if strings.TrimSpace(core.LossyUTF8(liveness.Stdout)) != "dead" {
		return committedReloadFailure{}, false, nil
	}
	launch, found, err := committedInPlaceLaunchWithLayout(operation, &backend, root, layout, executor)
	if err != nil {
		return committedReloadFailure{}, false, err
	}
	if !found {
		return committedReloadFailure{}, false, nil
	}
	failure := workerstaging.ReportStartupFailure(id, exit.HarnessStartupFailure)
	return committedReloadFailure{message: failure.Message, aws: launch.WorkerAWS(backend.HostOS())}, true, nil
}

// Close takes over only after the Move owner has actually stopped. A
// placement published during cloning is not a destination worker.
//
// Changed from the generated declaration: it takes the context that carries
// the caller's worker permit, which Rust's `run_blocking` finds in the thread.
func (c *Controller) CleanupRetainedMoveSource(ctx context.Context, sessionID string, operationID string, executor core.CommandExecutor) error {
	_, err := store.RunBlocking(ctx, sessionID, "cleanup retained move source", executor, func(ctx context.Context) (struct{}, error) {
		sources, err := store.RetainedMoveSources(sessionID)
		if err != nil {
			return struct{}{}, err
		}
		var retained *core.RetainedMoveSource
		for i := range sources {
			if sources[i].OperationID == operationID {
				retained = &sources[i]
				break
			}
		}
		if retained == nil {
			return struct{}{}, errors.New("retained Move source is missing")
		}
		source := &retained.Source
		environment, err := store.RetainedMoveEnvironment(operationID)
		if err != nil {
			return struct{}{}, err
		}
		if environment == nil {
			return struct{}{}, errors.New("retained Move source has no recorded environment owner")
		}
		var loss *ConfirmedTargetLoss
		distinctHost := func(other *core.SessionRecord) (bool, error) {
			oldIdentity, oldOK := recordedSSHIdentity(source)
			newIdentity, newOK := recordedSSHIdentity(other)
			if !oldOK || !newOK || core.HostPathEqual(oldIdentity, newIdentity) {
				return false, nil
			}
			if loss == nil {
				term, terminated, err := placementEc2Terminated(source.TargetRuntime)
				if err != nil {
					return false, err
				}
				candidate := &ConfirmedTargetLoss{target: source.Target, machineID: environment.Placement.MachineID, targetTemplateID: source.TargetTemplateID, ec2Operation: term.Operation}
				if !terminated {
					instance, found := RecordedEc2HostForSession(source, core.Ec2RecordsDir())
					if !found {
						return false, nil
					}
					gone, err := ec2InstanceGone(ctx, &instance, executor)
					if err != nil || !gone {
						return false, err
					}
					candidate.noteEc2Loss(source, &instance)
				}
				placement := environment.Placement
				placementSession := &core.SessionRecord{TargetRuntime: placement.Runtime}
				placementIdentity, ok := recordedSSHIdentity(placementSession)
				if !ok || !core.HostPathEqual(placementIdentity, oldIdentity) ||
					!reflect.DeepEqual(placement.Target, source.Target) ||
					source.MachineID != nil && !optionalMachineIDEqual(placement.MachineID, source.MachineID) || placement.TargetTemplateID != source.TargetTemplateID {
					return false, errors.New("retained source no longer matches its environment placement")
				}
				loss = candidate
			}
			return true, nil
		}
		for session := range c.State.Sessions.Values() {
			if session.Target != nil && source.Target != nil && reflect.DeepEqual(session.Target, source.Target) {
				distinct, err := distinctHost(session)
				if err != nil {
					return struct{}{}, err
				}
				if !distinct {
					return struct{}{}, errors.New("retained source is still referenced by an active session")
				}
			}
		}
		if checkout, ok := source.RecordCheckout().(core.CheckoutManagedWorktree); ok {
			for otherID := range c.State.Sessions.Keys() {
				other, err := c.State.Checkout(otherID)
				if err != nil {
					continue
				}
				if managed, ok := other.(core.CheckoutManagedWorktree); ok && reflect.DeepEqual(managed.Worktree, checkout.Worktree) {
					distinct, err := distinctHost(c.State.Sessions.GetShared(otherID))
					if err != nil {
						return struct{}{}, err
					}
					if !distinct {
						return struct{}{}, errors.New("retained checkout is still referenced by a session")
					}
				}
			}
		}
		if _, _, err := retireOwnedEnvironmentWithLoss(ctx, *environment, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove, cloneRetirementPrerequisiteNone, loss); err != nil {
			return struct{}{}, err
		}
		return struct{}{}, store.ForgetRetainedMoveSource(operationID)
	})
	return err
}

// settleSupersededMoveSource persists the settled source and releases the
// Move's restore authority in one commit.
//
// Rust: `settle_superseded_move_source_with_close_kind(record, environment,
// operation_id, settlement.is_suspend_like(), settlement.close_kind())`.
func settleSupersededMoveSource(record *core.SessionRecord, environmentID *string, operationID string, settlement SuspendSettlement) error {
	return store.SettleSupersededMoveSourceWithCloseKind(record, environmentID, operationID, settlement.IsSuspendLike(), settlement.CloseKind())
}

func (c *Controller) SettleSupersededMoveForClose(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, beforeClose BeforeClose, settlement SuspendSettlement) (bool, error) {
	operation, err := store.LoadMoveOperation(sessionID)
	if err != nil {
		return false, err
	}
	if operation == nil {
		return false, nil
	}
	if operation.Phase != core.MovePhaseCancelled || operation.IsResolved() || operation.QueueAdmissionStarted {
		return false, nil
	}
	if closeRefusedByUnsealedMove(operation) {
		return false, sessiontypes.LifecycleFailureReasonUnsealedMoveSource
	}
	if operation.InPlace {
		reconciled, err := c.ReconcileCancelledInPlaceMove(ctx, sessionAdmission, operation, executor, manager, true)
		if err != nil {
			return false, err
		}
		switch reconciled := reconciled.(type) {
		case InPlaceMoveReconciliationResolved, InPlaceMoveReconciliationFailedAfterCommit:
			return false, nil
		case InPlaceMoveReconciliationNeedsRepair:
			return false, reconciled.Value
		}
		return false, fmt.Errorf("unknown in-place Move reconciliation %T", reconciled)
	}
	source := *operation.RecoverySession
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return false, errors.New("Move session disappeared")
	}
	// Restore publishes a boot owner before launching the harness. It
	// may already accept work before Running or StartingQueue is saved.
	if core.DestinationBlocksSupersedingClose(current, operation, nil) {
		return false, nil
	}
	boot, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return false, err
	}
	var bootTarget core.TargetLocator
	if boot != nil {
		bootTarget = boot.Target
	}
	if core.DestinationBlocksSupersedingClose(current, operation, bootTarget) {
		return false, nil
	}
	retainedSource := operation.RetainsSourceEnvironment() && source.Target != nil
	clonePrerequisite := cloneRetirementPrerequisiteNone
	if !retainedSource {
		verified := operation.Checkpoint
		if verified == nil {
			return false, errors.New("superseded Move has no full source checkpoint")
		}
		if err := verifyInstalledCheckpointGate(sessionID, verified); err != nil {
			return false, err
		}
		clonePrerequisite = cloneRetirementPrerequisiteForCheckpoint(verified)
	}
	if beforeClose != nil {
		if err := beforeClose(ctx); err != nil {
			return false, err
		}
	}
	// Created/CleanupPending destinations may not have a target locator
	// yet. Their durable owner must still retire them before resolution.
	if err := c.CleanupPreparedMoveDestination(ctx, operation, executor); err != nil {
		return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonCleanup)
	}
	if retainedSource {
		sourceEnvironment, err := store.MoveSourceEnvironment(operation.OperationID)
		if err != nil {
			return false, err
		}
		if sourceEnvironment == nil {
			return false, errors.New("superseded Move has no durable source environment")
		}
		sourceTarget := source.Target
		if sourceTarget == nil {
			return false, errors.New("Move source has no target")
		}
		if !(sourceEnvironment.OwnerSessionID == sessionID &&
			sourceEnvironment.Phase == store.EnvironmentPhaseActive &&
			sourceEnvironment.Placement.Target != nil &&
			sourceEnvironment.Placement.Target.SameResource(sourceTarget)) {
			return false, errors.New("superseded Move no longer owns its retained source")
		}
		var currentDestination core.TargetLocator
		if current.Target != nil && !current.Target.SameResource(sourceTarget) {
			currentDestination = current.Target
		}
		// A crash after creating a destination checkout (even before
		// runtime provisioning sets `current.target`) leaves the
		// session bound to a distinct provisional environment in the
		// ledger. Retire it before rebinding the session to the
		// retained source.
		var provisionalDestination *store.EnvironmentRecord
		destination, err := store.SessionEnvironment(sessionID)
		if err != nil {
			return false, err
		}
		if destination != nil && destination.ID != sourceEnvironment.ID {
			if destination.OwnerSessionID != sessionID {
				return false, errors.New("superseded Move no longer owns its provisional destination")
			}
			if currentDestination != nil {
				if destination.Placement.Target == nil || !destination.Placement.Target.SameResource(currentDestination) {
					return false, errors.New("superseded Move no longer owns its provisional destination")
				}
			} else if destination.Placement.Target != nil && destination.Placement.Target.SameResource(sourceTarget) {
				return false, errors.New("provisional Move destination still names the retained source")
			}
			provisionalDestination = destination
		} else if currentDestination != nil {
			return false, errors.New("superseded Move has no durable destination environment")
		}
		if provisionalDestination != nil {
			sourceWorktree := sourceEnvironment.Placement.ManagedWorktree
			destinationWorktree := provisionalDestination.Placement.ManagedWorktree
			// A destination that may be the source checkout is never
			// removed: a spelling of its SSH arguments read with doubt
			// keeps the checkout rather than proving it another one.
			if sourceWorktree != nil && destinationWorktree != nil &&
				sourceWorktree.WorktreeRoot == destinationWorktree.WorktreeRoot &&
				sourceWorktree.Target.MayShareLocation(destinationWorktree.Target) {
				return false, errors.New("provisional Move destination still names the source checkout")
			}
			if _, _, err := retireOwnedEnvironment(ctx, *provisionalDestination, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove); err != nil {
				return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonCleanup)
			}
		}
		backend, err := targets.BackendLocator(sourceTarget, &source, &c.Config)
		if err != nil {
			return false, err
		}
		// Stop any surviving or sealed source worker before resolving
		// the Move so a failed stop keeps the operation retryable and
		// Resume cannot reattach to a sealed relay.
		if err := stopRetainedSourceWorker(&backend, sessionID, executor); err != nil {
			return false, err
		}
		// Clear any OriginDelta quiescence wire files left by the
		// abandoned Move so a later Suspend on the resumed source
		// cannot adopt the Move's old request or receipt.
		if err := clearSuspendRecordsAtTarget(&backend, sessionID, executor); err != nil {
			return false, fmt.Errorf("clear retained Move source suspend records before retry: %w", err)
		}
		retained := source
		retained.ResourceAllocation = current.ResourceAllocation
		retained.AdditionalMounts = current.AdditionalMounts
		retained.State = core.SessionStateError
		lastError := sessiontypes.LifecycleFailureReasonRetainedMoveSource.String()
		retained.LastError = &lastError
		retained.UpdatedAt = now()
		if err := settleSupersededMoveSource(&retained, &sourceEnvironment.ID, operation.OperationID, settlement); err != nil {
			return false, err
		}
		c.State.Sessions.Insert(sessionID, retained)
	} else {
		// The environment ledger owns both identities, even when the
		// failed provisioning left only a partial destination checkout.
		sourceEnvironment, err := store.MoveSourceEnvironment(operation.OperationID)
		if err != nil {
			return false, err
		}
		currentRecord := *current
		destinationEnvironment, err := store.SessionEnvironment(sessionID)
		if err != nil {
			return false, err
		}
		hasProvisionalDestination := destinationEnvironment != nil &&
			(sourceEnvironment == nil || destinationEnvironment.ID != sourceEnvironment.ID)
		if currentRecord.Target != nil || hasProvisionalDestination {
			prerequisite := clonePrerequisite
			if hasProvisionalDestination {
				prerequisite = cloneRetirementPrerequisiteNone
			}
			if err := retireSessionEnvironmentWithClonePrerequisite(ctx, &currentRecord, &c.Config, executor, BranchDispositionKeep, prerequisite); err != nil {
				return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonCleanup)
			}
		}
		if source.Target != nil && sourceEnvironment != nil {
			if _, _, err := retireOwnedEnvironmentWithClonePrerequisite(ctx, *sourceEnvironment, &c.Config, executor, BranchDispositionKeep, CheckoutDispositionRemove, clonePrerequisite); err != nil {
				return false, withLifecycleFailureReason(err, sessiontypes.LifecycleFailureReasonCleanup)
			}
		}
		stopped := source
		stopped.State = core.SessionStateStopped
		stopped.Target = nil
		if operation.Checkpoint != nil {
			checkpointCopy := *operation.Checkpoint
			stopped.Checkpoint = &checkpointCopy
		} else {
			stopped.Checkpoint = nil
		}
		stopped.LastError = nil
		stopped.UpdatedAt = now()
		var sourceEnvironmentID *string
		if sourceEnvironment != nil {
			sourceEnvironmentID = &sourceEnvironment.ID
		}
		if err := settleSupersededMoveSource(&stopped, sourceEnvironmentID, operation.OperationID, settlement); err != nil {
			return false, err
		}
		c.State.Sessions.Insert(sessionID, stopped)
	}
	// Source ownership and the Move's resolution became durable together.
	sessionruntime.ReleaseMoveQueueHold(sessionID)
	if retainedSource {
		return false, sessiontypes.LifecycleFailureReasonRetainedMoveSource
	}
	return true, nil
}

// Returns the planned conversion when this move turns a local checkout
// into an isolated workspace, so the caller can describe it without
// reading Git a second time.
func (c *Controller) validateMoveDestinationPaths(source *core.SessionRecord, targetID string, executor core.CommandExecutor) (rawToWorkspaceConversion, bool, error) {
	checkout, err := c.State.Checkout(source.ID)
	if err != nil {
		return rawToWorkspaceConversion{}, false, err
	}
	plan, err := client.ResumeCompatibilityWithCheckout(source, checkout, &c.Config, targetID)
	if err != nil {
		return rawToWorkspaceConversion{}, false, err
	}
	switch plan {
	case client.ResumePlanRawToWorkspace:
		conversion, err := planRawToWorkspaceForSession(source, checkout, &c.Config, executor)
		if err != nil {
			return rawToWorkspaceConversion{}, false, err
		}
		return conversion, true, nil
	case client.ResumePlanNeedsDaemonDecision:
		// The worker inventories a fresh Move on the recorded host.
		// Once captured, only the pinned mirror describes the checkout.
		if !client.MoveOwnsSSHCheckout(source) {
			return rawToWorkspaceConversion{}, false, remoteRawRecoveryRefusal(source, nil)
		}
	case client.ResumePlanWorkspaceToRaw:
		if _, err := c.planWorkspaceToRaw(source, targetID, false, executor); err != nil {
			return rawToWorkspaceConversion{}, false, err
		}
	case client.ResumePlanInPlace:
		if _, attached := checkout.(core.CheckoutAttached); attached {
			if path, ok := checkout.ProjectDirectory(); ok {
				if err := c.validateExistingProjectDirectory(source, targetID, path, executor); err != nil {
					return rawToWorkspaceConversion{}, false, err
				}
			}
		}
	}
	return rawToWorkspaceConversion{}, false, nil
}

func rawMoveInspectionFailure(source *core.SessionRecord, err error) error {
	// SSH and Git errors can include paths and arbitrary remote output.
	slog.Debug("Move could not inspect the attached checkout", "session_id", source.ID, "error", err)
	return core.RefusalPreconditionf("Could not inspect the checkout on %s. Check access to the host and its Git repository, then retry Move.", remoteRawHost(source))
}

// moveConfirmed is what a Move's confirmation shows: the work in flight, the
// queue the person chooses for, and the started work the Move carries
// whatever they choose (known once the source is captured).
type moveConfirmed struct {
	active      bool
	carried     []core.MaterializedQueuedPrompt
	queued      []core.MaterializedQueuedPrompt
	fingerprint string
}

func (c *Controller) moveConfirmation(selection *core.MoveSelection, conversion *core.RawConversionPreview) (moveConfirmed, error) {
	source := c.State.Sessions.GetShared(selection.SessionID)
	if source == nil {
		return moveConfirmed{}, errors.New("unknown move session")
	}
	active, queued, err := store.MovePendingWork(source.ID)
	if err != nil {
		return moveConfirmed{}, err
	}
	operation, err := store.LoadMoveOperation(source.ID)
	if err != nil {
		return moveConfirmed{}, err
	}
	useCapturedQueue := false
	if operation != nil && operation.QueueAdmissionIncomplete() {
		generation, err := store.LoadSuspendGeneration(source.ID)
		if err != nil {
			return moveConfirmed{}, err
		}
		// Without a capture the queue is the live one: the worker of an
		// in-place Move kept it behind its dispatch hold.
		useCapturedQueue = operation.SourceSnapshot != nil || operation.RestoreArtifact() != nil || generation != nil
	} else if operation != nil && !operation.InPlace && !operation.QueueAdmissionFinished {
		generation, err := store.LoadSuspendGeneration(source.ID)
		if err != nil {
			return moveConfirmed{}, err
		}
		retrySource := *source
		if generation != nil {
			retrySource.LifecycleGenerationPinned = true
		}
		if core.RetryMoveOperation(operation, &retrySource, selection) {
			retained := false
			if source.State == core.SessionStateParked && operation.RecoverySession != nil {
				retained = operation.CheckpointRetained() || generation != nil
			}
			willRecapture := core.CrossTargetMoveCapturesSource(source.State) && !retained && operation.DestinationTarget == nil
			if !willRecapture {
				useCapturedQueue = operation.SourceSnapshot != nil || operation.RestoreArtifact() != nil || generation != nil
			}
		}
	}
	var carried []core.MaterializedQueuedPrompt
	if useCapturedQueue {
		var capturedCarried, capturedQueued []core.CanonicalQueuedPrompt
		if snapshot := operation.SourceSnapshot; snapshot != nil {
			capturedCarried, capturedQueued = splitMoveHead(nil, snapshot.QueuedPrompts, operation.AcceptedPreparation)
		} else if retained := operation.RestoreArtifact(); retained != nil {
			verified, err := checkpoint.VerifyArchiveStreaming(retained.ArchivePath)
			if err != nil {
				return moveConfirmed{}, err
			}
			if !(verified.ArchiveSha256 == retained.Sha256 && verified.Manifest.Session.ID == source.ID) {
				return moveConfirmed{}, errors.New("retained move checkpoint verification failed")
			}
			capturedCarried, capturedQueued = splitMoveHead(nil, verified.CanonicalSession.QueuedPrompts, operation.AcceptedPreparation)
		} else {
			mirrorOp := operation
			if mirrorOp.RecoverySession == nil {
				copied := *operation
				recovery := *source
				copied.RecoverySession = &recovery
				mirrorOp = &copied
			}
			captured, err := c.moveMirrorQueue(mirrorOp)
			if err != nil {
				return moveConfirmed{}, err
			}
			capturedCarried, capturedQueued = captured.carried, captured.queuedPrompts
		}
		carried = transcript.MaterializedQueuedPromptsFromCanonical(capturedCarried)
		queued = transcript.MaterializedQueuedPromptsFromCanonical(capturedQueued)
		active = false
	}
	fingerprint, err := c.moveFingerprint(source, selection, queued, conversion)
	return moveConfirmed{active: active, carried: carried, queued: queued, fingerprint: fingerprint}, err
}

// A resize confirms the same source and destination as a Move, but leaves
// the queue alone. Changes to queued work cannot invalidate a resize.
func (c *Controller) moveFingerprint(source *core.SessionRecord, selection *core.MoveSelection, queued []core.MaterializedQueuedPrompt, conversion *core.RawConversionPreview) (string, error) {
	configurationFingerprint, err := c.moveConfigurationFingerprint(selection)
	if err != nil {
		return "", err
	}
	// Only what the destination is built from. The dirty counts move
	// with every keystroke of a live agent, and hashing them would
	// invalidate the confirmation the person is reading.
	var conversionIdentity any
	if conversion != nil {
		conversionIdentity = []any{conversion.FetchURL, conversion.PushURLs, conversion.Branch, conversion.Destination}
	}
	// `additional_mounts` is a `Vec` in Rust, which serializes an empty list
	// as `[]`. A record loaded from the store holds a nil slice where a
	// freshly built one holds an empty slice, so both must hash alike.
	additionalMounts := source.AdditionalMounts
	if additionalMounts == nil {
		additionalMounts = []core.AdditionalMount{}
	}
	return digest([]any{
		source.LastProfile,
		source.TargetTemplateID,
		source.Target,
		source.TargetRuntime,
		source.NativeSessionID,
		source.Subagents,
		source.ResourceAllocation,
		additionalMounts,
		selection,
		configurationFingerprint,
		queued,
		conversionIdentity,
	})
}

func (c *Controller) moveConfigurationFingerprint(selection *core.MoveSelection) (string, error) {
	if selection.ProfileID == nil {
		return "", errors.New("move profile is unresolved")
	}
	profile, ok := c.Config.Profiles[*selection.ProfileID]
	if !ok {
		return "", errors.New("move profile no longer exists")
	}
	if selection.TargetTemplateID == nil {
		return "", errors.New("move target is unresolved")
	}
	target, ok := c.Config.Targets[*selection.TargetTemplateID]
	if !ok {
		return "", errors.New("move target no longer exists")
	}
	// Only a digest crosses IPC or enters the move record. Configuration
	// may contain credential-bearing values and must never be copied there.
	source := c.State.Sessions.GetShared(selection.SessionID)
	if source == nil {
		return "", errors.New("unknown move session")
	}
	var sourceTarget any
	if template, ok := c.Config.Targets[source.TargetTemplateID]; ok {
		sourceTarget = template
	}
	var sourceProfile any
	if recorded, ok := c.Config.Profiles[source.LastProfile]; ok {
		sourceProfile = &recorded
	}
	return digest([]any{
		&profile,
		target,
		c.Config.Bundles,
		sourceTarget,
		sourceProfile,
	})
}

func (c *Controller) validateMoveDestinationConfiguration(ctx context.Context, selection *core.MoveSelection, sourceHarness core.HarnessKind, operational *core.RelayOperationalState) error {
	if selection.ProfileID == nil {
		return errors.New("move profile is unresolved")
	}
	profileID := *selection.ProfileID
	if _, ok := c.Config.Profiles[profileID]; !ok {
		return errors.New("move profile no longer exists")
	}
	source := c.State.Sessions.GetShared(selection.SessionID)
	if source == nil {
		return errors.New("unknown move session")
	}
	// A destination that cannot continue the native conversation starts a
	// fresh one on its own default model, so there is no model to keep.
	if profileID == source.LastProfile {
		return nil
	}
	continuity, err := c.Config.NativeContinuity(sourceHarness, source.LastProfile, profileID)
	if err != nil {
		return err
	}
	if !continuity {
		return nil
	}
	accepted := core.AcceptedSessionConfigFromConfiguration(operational.Config, operational.ConfigOptions)
	if accepted.Model == nil && accepted.Effort == nil {
		return nil
	}
	// A fresh probe prevents a stale local catalogue from approving a
	// move that the destination profile will immediately reset.
	var model *string
	if accepted.Model != nil {
		cloned := *accepted.Model
		model = &cloned
	}
	choices, err := profilecatalog.Discover(ctx, profileID, model, true)
	if err != nil {
		return fmt.Errorf("discover destination profile %s configuration: %w", core.RustDebugString(profileID), err)
	}
	return validatePreservedConfiguration(profileID, &accepted, &choices)
}
