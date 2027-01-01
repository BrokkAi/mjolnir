// Port of mj-controller/src/controller/move_session.rs: Move execution.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Rust: `Controller::execute_move`.
//
// `sourceRelay` is moved into this function, as in Rust: it is dropped when
// the Move ends, and the caller must not use it afterwards.
func (c *Controller) ExecuteMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, preparation *core.MovePreparation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, sourceRelay MoveSourceRelay, worker LifecycleWorker) error {
	defer sourceRelay.Drop()
	id := operation.Selection.SessionID
	if operation.InPlace && c.State.Sessions.Index(id).State == core.SessionStateParked {
		return c.executeParkedInPlaceMove(ctx, admission, operation, executor, worker)
	}
	retained := sourceRelay.owner()
	admissionID := operation.Selection.SessionID
	_, err := store.RunWithOwner(ctx, admission, admissionID, "execute move", executor, retained,
		func(ctx context.Context) (struct{}, error) {
			return struct{}{}, c.executeMoveOwned(ctx, admission, operation, preparation, executor, manager, &sourceRelay, worker)
		})
	return err
}

// The first pass can already have a checkpoint worker. A later preparation
// replaces it while retaining the Move's ability to request another pass.
func withMoveCheckpointWorker(ctx context.Context, id string, worker LifecycleWorker) context.Context {
	if worker.Prepared == nil {
		if worker.Request == nil {
			return ctx
		}
		if existing := CheckpointWorker(ctx, id); existing != nil {
			worker.Prepared = existing.Prepared
		}
	}
	return WithCheckpointLifecycleWorker(ctx, id, worker)
}

// The parked in-place Move: the destination is applied to the record, and
// the session's wake launches it.
func (c *Controller) executeParkedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, worker LifecycleWorker) error {
	id := operation.Selection.SessionID
	if operation.CancellationRequested {
		return core.OperationCancelled("Move cancelled")
	}
	previous := *c.State.Sessions.Index(id)
	nativeContinuity, err := c.moveNativeContinuity(operation)
	if err != nil {
		return err
	}
	profileID := operation.SourceProfileID
	if operation.Selection.ProfileID != nil {
		profileID = *operation.Selection.ProfileID
	}
	profile, err := c.Config.NamedProfile(profileID)
	if err != nil {
		return err
	}
	if previous.Target == nil {
		return errors.New("parked Move target missing")
	}
	backend, err := targets.BackendLocator(previous.Target, &previous, &c.Config)
	if err != nil {
		return err
	}
	if worker.Request != nil {
		return worker.Request
	}
	preparedWake := worker.Prepared
	if preparedWake == nil {
		return errors.New("parked Move requires a prepared worker")
	}
	if err := preparedWake.checkPlacement(backend, "parked session"); err != nil {
		return err
	}
	if executor.CancellationRequested() {
		return core.OperationCancelled("Move cancelled")
	}
	var handoff *string
	if !nativeContinuity {
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
		// Read the transcript in the container started during preparation.
		prepared, err := c.prepareInPlaceHandoff(ctx, id, &previous, &backend, &profile, true, executor)
		held := executor.EndResumableWork("commit parked Move destination")
		if err != nil {
			return err
		}
		if held != nil {
			return held
		}
		handoff = &prepared
	}
	var quotaContinuation *core.InitialWorkerCommand
	if operation.Queue == core.ResumeQueueDispositionStart && operation.QuotaStopReason != nil {
		commandID, command, err := quotaMoveContinuationCommand(operation)
		if err != nil {
			return err
		}
		quotaContinuation = &core.InitialWorkerCommand{
			CommandID: commandID,
			Command:   command,
			Optional:  false,
		}
	}
	var discardNativeSessionID *string
	if !nativeContinuity {
		discardNativeSessionID = cloneExecuteOptionalString(previous.NativeSessionID)
	}
	parkedMove := core.ParkedMoveLaunch{
		OperationID:            operation.OperationID,
		DiscardNativeSessionID: discardNativeSessionID,
		PromptContext:          handoff,
		DiscardQueuedPrompts:   operation.Queue == core.ResumeQueueDispositionDiscard,
		QuotaContinuation:      quotaContinuation,
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDestinationStarting})
	if err := store.SaveMoveOperation(operation); err != nil {
		return err
	}
	if err := c.applyInPlaceDestination(operation); err != nil {
		return err
	}
	destination := *c.State.Sessions.Index(id)
	c.State.Sessions.Insert(id, previous)
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	wake := c.UnparkSession(ctx, admission, id, &struct {
		V0 *core.SessionRecord
		V1 core.ParkedMoveLaunch
	}{V0: &destination, V1: parkedMove}, nil, executor, preparedWake, nil)
	held := executor.EndResumableWork("finish parked Move")
	if wake != nil {
		return wake
	}
	if held != nil {
		return held
	}
	worker.installed()
	return nil
}

// What `execute_move` runs once the session's worker permit is held (the
// body of its `run_with_owner` block).
func (c *Controller) executeMoveOwned(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, preparation *core.MovePreparation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, sourceRelay *MoveSourceRelay, worker LifecycleWorker) error {
	id := operation.Selection.SessionID
	var preparationCopy *core.MovePreparation
	if preparation != nil {
		copied := *preparation
		preparationCopy = &copied
	}
	preparation = preparationCopy
	if executor.CancellationRequested() {
		return core.OperationCancelled("move cancelled before source interruption")
	}
	// `DispatchReleased` already admitted the destination queue, so it
	// never enters the pre-admission block below. Retrying it must finish
	// the idempotent hold release instead of falling into the cross-target
	// source-suspend tail. The same holds for a failed one that captured
	// nothing: its queue is in the worker, not in an archive to replay.
	if operation.InPlace && (operation.Phase == core.MovePhaseDispatchReleased ||
		(operation.QueueAdmissionIncomplete() && !operation.CheckpointRetained())) {
		if !sourceRelay.isHeld() {
			lease, err := moveSourceRelayLease(ctx, admission, manager, id)
			if err != nil {
				return err
			}
			sourceRelay.Drop()
			*sourceRelay = lease
		}
		if sourceRelay.v0 == nil {
			return errors.New("in-place Move dispatch release requires a live worker connection")
		}
		conn := controllerRelayLeaseConnectionMut(&sourceRelay.v0)
		return c.finishInPlaceDispatchReleasedOnRelay(ctx, operation, conn)
	}
	if !operation.QueueAdmissionStarted {
		finished, err := c.executeMovePreAdmission(ctx, admission, operation, preparation, executor, manager, sourceRelay, worker)
		if err != nil {
			return err
		}
		if finished {
			// An in-place Move ends with its dispatch release; it has no
			// queue admission of its own to run.
			return nil
		}
	}
	RestoreMoveQueueHold(operation)
	if err := c.admitMoveQueue(ctx, operation, executor); err != nil {
		return err
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindQueueAdmitted})
	operation.UpdatedAt = now()
	return store.SaveMoveOperation(operation)
}

// The part of the Move before queue admission has started: the source stop
// and capture, the in-place swap, or the cross-target restore. It reports
// true when the Move is finished, which is the case for an in-place swap
// (Rust returns `Ok(())` from `execute_move` there).
func (c *Controller) executeMovePreAdmission(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, preparation *core.MovePreparation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, sourceRelay *MoveSourceRelay, worker LifecycleWorker) (bool, error) {
	id := operation.Selection.SessionID
	if !operation.InPlace {
		ctx = withMoveCheckpointWorker(ctx, id, worker)
	}
	sourceSnapshotMissing, err := retainedMoveSnapshotIsMissing(operation, &c.Config, executor)
	if err != nil {
		return false, err
	}
	// A retry restores from the archive this record names. When the
	// file is gone, record that before touching the session, so the
	// failure publishes what is really retained and the session stays
	// in the state Destroy can act on.
	if !sourceSnapshotMissing && forgetMissingMoveArchives(operation) {
		operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(operation); err != nil {
			return false, err
		}
		return false, errors.New("the Move's checkpoint archive is missing; nothing is left to restore")
	}
	if operation.InPlace {
		if operation.SourceTarget == nil || !executeTargetsEqual(c.State.Sessions.Index(id).Target, operation.SourceTarget) {
			return false, errors.New("retained Move target is missing or changed; refusing to recreate the environment")
		}
	}
	if c.State.Sessions.Index(id).State == core.SessionStateError && operation.HoldsSourceEnvironment() {
		previous := operation.RecoverySession
		// A prior failed teardown retains its exact partial checkout.
		// Restore source identity only after that owner is stopped.
		cause := errors.New("clean up the partial Move destination before retry")
		sourceEnvironment, err := store.MoveSourceEnvironment(operation.OperationID)
		if err != nil {
			return false, err
		}
		failure, err := c.RollbackFailedResume(ctx, id, previous, sourceEnvironment, false, cause, false, func(notice l10n.Message) { core.NotifySessionNotice(executor, notice) })
		if err != nil {
			return false, err
		}
		switch c.State.Sessions.Index(id).State {
		case core.SessionStateStopped, core.SessionStateClosing, core.SessionStateParked:
		default:
			return false, errors.New(alternateErrorText(failure))
		}
	}
	if sourceSnapshotMissing {
		operation.SourceSnapshot = nil
		operation.Checkpoint = nil
		if operation.RecoverySession == nil {
			panic("retained source")
		}
		previous := *operation.RecoverySession
		if c.State.Sessions.Index(id).State == core.SessionStateClosing &&
			executeTargetsEqual(c.State.Sessions.Index(id).Target, previous.Target) {
			restarted, err := c.restartRetainedMoveSource(ctx, admission, operation, &previous, executor)
			if err != nil {
				return false, err
			}
			if restarted {
				return false, errors.New("The Move snapshot is missing. The source is running again; prepare a fresh Move to capture it.")
			}
		}
		return false, errors.New("The Move snapshot is missing; the source environment was retained.")
	}
	state := c.State.Sessions.Index(id).State
	if (state == core.SessionStateClosing || state == core.SessionStateDestroying) &&
		!(operation.RetainsSourceEnvironment() && operation.RecoverySession != nil) {
		if err := c.recoverMoveSourceStop(ctx, admission, operation, executor, manager); err != nil {
			return false, err
		}
		if !operation.RetainsSourceEnvironment() {
			operation.Checkpoint = cloneExecuteCheckpoint(c.State.Sessions.Index(id).Checkpoint)
		}
		if !operation.InPlace && operation.RetainsSourceEnvironment() &&
			c.State.Sessions.Index(id).State == core.SessionStateClosing {
			generation, err := store.LoadSuspendGeneration(id)
			if err != nil {
				return false, err
			}
			if generation == nil && !operation.CheckpointRetained() {
				previous := *c.State.Sessions.Index(id)
				restarted, err := c.restartRetainedMoveSource(ctx, admission, operation, &previous, executor)
				if err != nil {
					return false, err
				}
				if !restarted {
					recovery := previous
					operation.RecoverySession = &recovery
					message := "Move source sealed; environment retained for explicit retry"
					if operation.CancellationRequested || executor.CancellationRequested() {
						message = "Move was cancelled; source environment retained for explicit retry"
					}
					failure, err := c.retainFailedInPlaceMove(ctx, id, &previous, errors.New(message))
					if err != nil {
						return false, err
					}
					return false, failure
				}
			}
		}
	}
	if operation.InPlace {
		return true, c.executeInPlaceSwap(ctx, admission, operation, executor, manager, sourceRelay, worker)
	}
	return false, c.executeCrossTargetMove(ctx, admission, operation, preparation, executor, manager, sourceRelay)
}

// A same-target Move: the harness is replaced inside the retained
// environment by a staged reload of the live worker, never by sealing the
// relay, taking a handoff archive or stopping the worker process tree.
func (c *Controller) executeInPlaceSwap(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, sourceRelay *MoveSourceRelay, worker LifecycleWorker) error {
	id := operation.Selection.SessionID
	// Same-target Move uses staged reload (Relay Protocol 91): never seal the relay, never take a handoff
	// archive, and never stop the worker process tree.
	if !sourceRelay.isHeld() {
		lease, err := moveSourceRelayLease(ctx, admission, manager, id)
		if err != nil {
			return err
		}
		sourceRelay.Drop()
		*sourceRelay = lease
	}
	if sourceRelay.v0 == nil {
		return errors.New("in-place Move requires a live worker connection")
	}
	protocolVersion := controllerRelayLeaseConnectionMut(&sourceRelay.v0).ProtocolVersion()
	// A Move that already holds the worker's dispatch hold may be
	// settling a reload an older worker already restarted. That
	// needs no staged reload, so the gate waits until the hold
	// shows a reload still has to be sent (below).
	if !operation.InPlaceState.IsFenced() && !operation.InPlaceState.HandoffComplete() {
		if err := EnsureWorkerSupportsInPlaceMove(id, c.State.Sessions.Index(id).HarnessKind, protocolVersion, idleMovePurpose(operation)); err != nil {
			return err
		}
	}
	destProfileID := operation.SourceProfileID
	if operation.Selection.ProfileID != nil {
		destProfileID = *operation.Selection.ProfileID
	}
	destProfile, err := c.Config.NamedProfile(destProfileID)
	if err != nil {
		return err
	}
	sourceHasRequestQueue := c.SourceHasRequestQueue(id)
	subagent, err := store.LoadSubagent(id)
	if err != nil {
		return err
	}
	source := c.State.Sessions.Index(id)
	destinationHasParentRole := moveDestinationHasParentRole(source, &operation.Selection, destProfile.Kind, subagent)
	// Check the live worker before interrupting the source. Older workers
	// exclude Oracle from the handback-only role even with an explicit grant.
	if protocolVersion < core.RelayChildOracleProtocol && !operation.InPlaceState.IsFenced() && !operation.InPlaceState.HandoffComplete() &&
		subagent != nil && subagent.HandbackTool && !destinationHasParentRole {
		destination := *source
		destination.HarnessKind = destProfile.Kind
		policy := moveSubagentPolicy(source, &operation.Selection)
		destination.Subagents = &policy
		if operation.Selection.OracleChoice != nil {
			destination.OracleChoice = operation.Selection.OracleChoice
		}
		if workerstaging.OracleLaunchEnabled(&destination, ownsEnvironmentKnown(&c.State, id), &c.Config.Subagents) {
			return fmt.Errorf("this worker cannot offer Oracle alongside handback without Workers. Let the idle worker update, then retry Move, or use Restart agent (%s) first", core.MjCommand("restart --session "+id))
		}
	}

	closedSubagentAdmission := false
	if !operation.InPlaceState.HandoffComplete() {
		core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindCaptureStarted})
		operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(operation); err != nil {
			return err
		}
		if sourceHasRequestQueue {
			// Capturing is durable: handoff cancels this wait and
			// the next daemon resumes it before holding dispatch.
			if err := executor.BeginResumableWork(); err != nil {
				return err
			}
			drained, drainErr := sourceRelay.drainSubagentMutations(ctx, id, executor)
			if err := executor.EndResumableWork("Move control transition"); err != nil {
				return err
			}
			if drainErr != nil {
				return drainErr
			}
			switch drained := drained.(type) {
			case subagentMutationDrainDrained:
				closedSubagentAdmission = true
			case subagentMutationDrainUnsupportedWorkerProtocol:
				return fmt.Errorf("in-place Move requires a worker that can drain sub-agent requests; source relay protocol is %d", drained.value)
			}
		}
		if shouldStopMoveSubagents(true, destinationHasParentRole) {
			current, err := store.LoadState()
			if err != nil {
				return err
			}
			stoppingChildren := len(current.ActiveBorrowers(id)) != 0
			var refusal string
			var refused bool
			switch {
			case stoppingChildren && operation.IsAutomaticSwitch():
				refusal, refused = "automatic Move would stop existing sub-agents", true
			case stoppingChildren && operation.AcceptedPreparation != nil && !operation.AcceptedPreparation.StopsSubagents:
				refusal, refused = "sub-agents appeared after preparation; prepare and confirm Move again before stopping them", true
			default:
				refusal, refused = rolelessMoveChildrenError(&current, id)
			}
			if refused {
				if closedSubagentAdmission {
					if err := sourceRelay.reopenSubagentMutations(ctx, id); err != nil {
						return fmt.Errorf("could not reopen sub-agent requests after refusing Move: %w", err)
					}
				}
				return fmt.Errorf("%s; close or finish those children before moving to this harness", refusal)
			}
			stopConfirmed := !operation.IsAutomaticSwitch() &&
				(operation.AcceptedPreparation == nil || operation.AcceptedPreparation.StopsSubagents)
			if stopConfirmed && stoppingChildren {
				if err := executor.StopBorrowedWorkersBeforeQuiesce(ctx); err != nil {
					if closedSubagentAdmission {
						if reopenErr := sourceRelay.reopenSubagentMutations(ctx, id); reopenErr != nil {
							return fmt.Errorf("could not reopen sub-agent requests after stopping children failed: %w", reopenErr)
						}
					}
					return err
				}
			}
		}
	}

	if sourceRelay.v0 == nil {
		return errors.New("in-place Move requires a live worker connection")
	}
	conn := controllerRelayLeaseConnectionMut(&sourceRelay.v0)
	if conn.Operational.Get().StoreID == nil {
		return errors.New("in-place Move worker does not expose a durable store_id")
	}
	liveStoreID := *conn.Operational.Get().StoreID
	hadPriorExpectedStoreID := operation.InPlaceState.IsFenced()
	var expectedStoreID string
	if recorded, ok := operation.InPlaceState.ExpectedStoreIDOf(); ok {
		if liveStoreID != recorded {
			unapplied := "discarding held pending commands"
			if operation.Queue == core.ResumeQueueDispositionStart {
				unapplied = "submitting continuation and resuming queue"
			}
			if closedSubagentAdmission {
				_ = conn.SetSubagentAdmission(ctx, true)
			}
			return fmt.Errorf("in-place Move could not safely apply its queue decision (%s): relay store changed from %s to %s", unapplied, recorded, liveStoreID)
		}
		expectedStoreID = recorded
	} else {
		core.MoveMachineStep(operation, core.MoveMachineEventFenceEstablished(liveStoreID))
		operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(operation); err != nil {
			return err
		}
		expectedStoreID = liveStoreID
	}
	heldIDs, err := conn.Client.HoldInPlaceMoveDispatch(ctx, operation.OperationID, expectedStoreID)
	if err != nil {
		// Only a typed pre-commit refusal proves the worker
		// holds nothing. An ambiguous error leaves the fence
		// and closed admission so this operation retries;
		// reopening admission there would let queued work run
		// behind a hold that is still installed.
		if holdRPCErrorProvesNotHeld(err) {
			var reopened error
			if closedSubagentAdmission {
				reopened = conn.SetSubagentAdmission(ctx, true)
			}
			if reopened != nil {
				slog.Warn("could not reopen subagent admission after failed Move hold", "session_id", id, "error", reopened)
			}
			if reopened == nil &&
				!hadPriorExpectedStoreID &&
				!operation.InPlaceState.HandoffComplete() &&
				!operation.InPlaceState.DestinationCommitted() {
				core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindFenceAborted})
				operation.UpdatedAt = now()
				if err := store.SaveMoveOperation(operation); err != nil {
					return err
				}
			}
		}
		return err
	}
	sourceSession := *c.State.Sessions.Index(id)
	var candidateID *string
	var liveNativeSessionID *string
	reloadProgress := inPlaceReloadProgressBeforeCommit
	if operation.InPlaceState.HandoffComplete() {
		reloadProgress = inPlaceReloadProgressStarted
	} else if hadPriorExpectedStoreID {
		reloadProgress = inPlaceReloadProgressUnknown
	}
	postHold := c.executeInPlacePostHold(ctx, operation, executor, conn, &inPlacePostHoldState{
		id:                      id,
		protocolVersion:         protocolVersion,
		destProfile:             &destProfile,
		closedSubagentAdmission: closedSubagentAdmission,
		expectedStoreID:         expectedStoreID,
		hadPriorExpectedStoreID: hadPriorExpectedStoreID,
		heldIDs:                 heldIDs,
		candidateID:             &candidateID,
		liveNativeSessionID:     &liveNativeSessionID,
		reloadProgress:          &reloadProgress,
		worker:                  worker,
	})
	if postHold != nil {
		// Preparation suspends this Move. The next pass resumes the same
		// durable hold, including its queue and closed sub-agent admission.
		if worker.Request != nil && errors.Is(postHold, worker.Request) {
			return postHold
		}
		if reloadProgress == inPlaceReloadProgressBeforeCommit || reloadProgress == inPlaceReloadProgressFailedAfterCommit ||
			(reloadProgress == inPlaceReloadProgressStarted && operation.InPlaceState.HandoffComplete()) {
			if reloadProgress == inPlaceReloadProgressBeforeCommit {
				if err := store.ClearPendingRetiredLogin(id, operation.OperationID); err != nil {
					return err
				}
				c.State.Sessions.Insert(id, sourceSession)
				if candidateID != nil {
					cleanup := func() error {
						if sourceSession.Target == nil {
							return errors.New("Move target missing")
						}
						backend, err := targets.BackendLocator(sourceSession.Target, &sourceSession, &c.Config)
						if err != nil {
							return err
						}
						root, err := core.WorkerRoot(&backend, id)
						if err != nil {
							return err
						}
						return workerstaging.RemoveReloadCandidate(executor, &backend, root, *candidateID)
					}()
					if cleanup != nil {
						slog.Warn("could not remove refused reload candidate", "session_id", id, "error", cleanup)
					}
				}
			}
			var expectedRestarted *bool
			switch reloadProgress {
			case inPlaceReloadProgressBeforeCommit:
				value := false
				expectedRestarted = &value
			case inPlaceReloadProgressStarted:
				value := true
				expectedRestarted = &value
			case inPlaceReloadProgressFailedAfterCommit:
			default:
				panic("internal error: entered unreachable code")
			}
			holdReleased := true
			if err := conn.Client.ReleaseInPlaceMoveDispatchChecked(ctx, operation.OperationID, expectedStoreID, expectedRestarted); err != nil {
				slog.Warn("could not release in-place Move hold after settlement", "session_id", id, "error", err)
				holdReleased = false
			}
			if closedSubagentAdmission {
				_ = conn.SetSubagentAdmission(ctx, true)
			}
			if reloadProgress == inPlaceReloadProgressFailedAfterCommit ||
				(holdReleased && (reloadProgress == inPlaceReloadProgressBeforeCommit ||
					(reloadProgress == inPlaceReloadProgressStarted && operation.InPlaceState.HandoffComplete()))) {
				core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindFenceAborted})
			}
			operation.UpdatedAt = now()
			if err := store.SaveMoveOperation(operation); err != nil {
				return err
			}
		}
		return postHold
	}
	pending, err := store.PendingRetiredLogins(id)
	if err != nil {
		return err
	}
	_, drainErr := sessionruntime.DrainRetiredLogins(ctx, conn.Client, sourceSession.HostOS(&c.Config), pending,
		func(profileID string) (*core.HarnessProfile, bool) {
			profile, ok := c.Config.Profiles[profileID]
			if !ok {
				return nil, false
			}
			return &profile, true
		},
		func(operationID string) error {
			return store.ClearPendingRetiredLogin(id, operationID)
		},
		func(operationID string) (bool, error) {
			if operationID == operation.OperationID {
				return true, nil
			}
			active, err := store.RetiredLoginMoveActive(id, operationID)
			if err != nil {
				return false, err
			}
			return !active, nil
		})
	if drainErr != nil {
		slog.Warn("Move retired login adoption will retry during credential sync", "session_id", id, "error", drainErr)
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDispatchReleaseCompleted})
	operation.UpdatedAt = now()
	if err := store.CompleteInPlaceMove(operation); err != nil {
		return err
	}
	for _, change := range operation.DeferredEnvironmentChanges {
		executor.NotifyNotice(DeferredEnvironmentChangeNotice(change))
	}
	return nil
}

// What the in-place swap's post-hold block reads and writes beyond the
// operation (the variables its Rust `async` block captures).
type inPlacePostHoldState struct {
	id                      string
	protocolVersion         uint32
	destProfile             *core.HarnessProfile
	closedSubagentAdmission bool
	expectedStoreID         string
	hadPriorExpectedStoreID bool
	heldIDs                 []string
	candidateID             **string
	liveNativeSessionID     **string
	reloadProgress          *inPlaceReloadProgress
	// worker is the Move's lifecycle preparation, asked for the Windows
	// helper once the worker reports its reload status.
	worker LifecycleWorker
	// The target helpers, empty until prepared or when none is needed.
	inPlaceStagingHelpers
}

// The in-place swap once the worker holds dispatch: settle a committed
// reload, stage and send the reload, install the cross-harness handoff,
// apply the queue decision and release the hold. Rust: the `post_hold`
// block of `execute_move`.
func (c *Controller) executeInPlacePostHold(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor, conn *sessionruntime.StandaloneSession, state *inPlacePostHoldState) error {
	id := state.id
	if len(operation.InPlaceState.HeldCommandIDs()) == 0 && len(state.heldIDs) != 0 {
		operation.InPlaceState.RecordHeldCommandIDs(state.heldIDs)
		operation.UpdatedAt = now()
		if err := store.SaveMoveOperation(operation); err != nil {
			return err
		}
	}
	if executor.CancellationRequested() {
		return core.OperationCancelled("in-place Move cancelled after holding dispatch")
	}
	if executor.ShutdownInterrupted() {
		return errors.New("in-place Move interrupted by daemon shutdown after holding dispatch")
	}
	if state.hadPriorExpectedStoreID && !operation.InPlaceState.HandoffComplete() {
		// A committed reload is starting its harness. The worker
		// owns that outcome and answers it with `Started`, a
		// typed failure, or its exit, so wait for the state
		// change instead of failing a retry the worker is about
		// to settle.
		status, err := waitForCommittedInPlaceReload(ctx, conn, operation.OperationID, executor)
		if err != nil {
			return err
		}
		*state.liveNativeSessionID = cloneExecuteOptionalString(status.NativeSessionID)
		if hold := status.InPlaceMoveHold; hold != nil && hold.OperationID == operation.OperationID {
			switch {
			case hold.ReloadPhase != nil && hold.ReloadPhase.Phase == core.InPlaceReloadPhaseStarted:
				*state.reloadProgress = inPlaceReloadProgressStarted
			case hold.ReloadPhase != nil && hold.ReloadPhase.Phase == core.InPlaceReloadPhaseFailedAfterCommit:
				message := hold.ReloadPhase.Message
				if err := c.settleRecoveredReloadFailure(operation, executor, message); err != nil {
					return state.worker.moveLaunchReadError(err)
				}
				*state.reloadProgress = inPlaceReloadProgressFailedAfterCommit
				return errors.New(message)
			case hold.ReloadPhase != nil && hold.ReloadPhase.Phase == core.InPlaceReloadPhaseCommitted:
				return errors.New("in-place harness reload is still starting; retry to reconnect")
			case hold.HarnessRestarted:
				*state.reloadProgress = inPlaceReloadProgressStarted
			default:
				*state.reloadProgress = inPlaceReloadProgressBeforeCommit
			}
		} else if operation.InPlaceState.DestinationCommitted() {
			*state.reloadProgress = inPlaceReloadProgressStarted
		} else {
			return errors.New("in-place Move worker lost its reload hold; keeping credential synchronization fenced")
		}
	}
	if !operation.InPlaceState.HandoffComplete() {
		if *state.reloadProgress != inPlaceReloadProgressStarted {
			helpers, err := c.inPlaceStagingHelpers(id, state.destProfile, state.worker)
			if err != nil {
				return err
			}
			state.inPlaceStagingHelpers = helpers
			sourceHarness := state.destProfile.Kind
			if session := c.State.Sessions.GetShared(id); session != nil {
				sourceHarness = session.HarnessKind
			}
			if err := EnsureWorkerSupportsInPlaceMove(id, sourceHarness, state.protocolVersion, idleMovePurpose(operation)); err != nil {
				return err
			}
			operational, err := conn.Client.Status(ctx)
			if err != nil {
				return err
			}
			if operation.QuotaStopReason != nil {
				if operational.QuotaMoveWorkInFlight() {
					return ErrQuotaMoveBusy
				}
				if !core.QuotaRecoveryIsCurrent(&operational) || operation.QuotaCompletedCommandID == nil ||
					operational.Continuation.CompletedCommandID == nil || *operation.QuotaCompletedCommandID != *operational.Continuation.CompletedCommandID {
					return errQuotaMoveSuperseded
				}
				if !operational.SafeToMove(sourceHarness, core.MovePurposeQuotaRetry) {
					return errors.New("automatic quota Move aborted because the session is working")
				}
			} else if operation.LoginRecovery != nil {
				if err := checkLoginRecoveryMove(operation.LoginRecovery, &operational); err != nil {
					return err
				}
				if !operational.SafeToMove(sourceHarness, core.MovePurposeLoginRecovery) {
					return ErrLoginRecoveryMoveBusy
				}
			} else if !operation.AcknowledgeInterruption {
				if !(operational.SafeToMove(sourceHarness, core.MovePurposeManual) && !inPlaceRestartBlockedByWork(&operational)) {
					return errors.New("active work started after preparation; confirm Move again with interruption acknowledgement")
				}
			} else if inPlaceRestartBlockedByWork(&operational) {
				if err := executor.BeginResumableWork(); err != nil {
					return err
				}
				quiesceErr := c.executeInPlaceQuiesce(ctx, executor, conn, &operational)
				if resumeErr := executor.EndResumableWork("stage in-place Move profile"); resumeErr != nil {
					if quiesceErr != nil {
						return quiesceErr
					}
					return resumeErr
				}
				if quiesceErr != nil {
					return quiesceErr
				}
			}
			*state.liveNativeSessionID = cloneExecuteOptionalString(operational.NativeSessionID)
		}
		previousSessionRef := c.State.Sessions.GetShared(id)
		if previousSessionRef == nil {
			return errors.New("move session missing")
		}
		previousSession := *previousSessionRef
		if previousSession.Target == nil {
			return errors.New("in-place Move session has no target locator")
		}
		sourceBackend, err := targets.BackendLocator(previousSession.Target, &previousSession, &c.Config)
		if err != nil {
			return err
		}
		sourceWorkerRoot, err := core.WorkerRoot(&sourceBackend, id)
		if err != nil {
			return err
		}
		nativeContinuity, err := c.moveNativeContinuity(operation)
		if err != nil {
			return err
		}
		var utilityHandoff *string
		// A fresh Move that only yielded for preparation has not read the
		// source's native summary yet. A committed reload has left the source.
		includeNativePrior := !state.hadPriorExpectedStoreID ||
			(state.worker.FreshMove && *state.reloadProgress == inPlaceReloadProgressBeforeCommit)
		if !nativeContinuity {
			handoff, err := c.prepareInPlaceHandoff(ctx, id, &previousSession, &sourceBackend, state.destProfile, includeNativePrior, executor)
			if err != nil {
				return err
			}
			utilityHandoff = &handoff
		}
		var launch core.WorkerLaunchConfig
		var found bool
		if *state.reloadProgress == inPlaceReloadProgressStarted {
			launch, found, err = c.committedInPlaceLaunch(operation, executor)
			if err != nil {
				return state.worker.moveLaunchReadError(err)
			}
		}
		if err := c.applyInPlaceDestination(operation); err != nil {
			return err
		}
		if nativeContinuity && *state.liveNativeSessionID != nil {
			c.State.Sessions.IndexMut(id).NativeSessionID = *state.liveNativeSessionID
		}
		if *state.reloadProgress == inPlaceReloadProgressStarted {
			if found {
				launch.WorkerAWS(sourceBackend.HostOS()).Apply(c.State.Sessions.IndexMut(id))
			}
		} else {
			if err := c.executeInPlaceReload(ctx, operation, executor, conn, state, &previousSession, &sourceBackend, sourceWorkerRoot); err != nil {
				return err
			}
		}
		if err := c.adoptInPlaceDestination(operation, &previousSession, nativeContinuity); err != nil {
			return err
		}
		if utilityHandoff != nil {
			if err := installInPlaceHandoff(ctx, operation, conn, *utilityHandoff); err != nil {
				return err
			}
		}
	}
	switch operation.Queue {
	case core.ResumeQueueDispositionDiscard:
		if len(operation.InPlaceState.HeldCommandIDs()) != 0 {
			if err := conn.Client.DiscardHeldMoveCommands(ctx, operation.OperationID, state.expectedStoreID, slices.Clone(operation.InPlaceState.HeldCommandIDs())); err != nil {
				return err
			}
		}
	case core.ResumeQueueDispositionStart:
		if operation.QuotaStopReason != nil {
			commandID, command, err := quotaMoveContinuationCommand(operation)
			if err != nil {
				return err
			}
			if err := conn.Client.SubmitFront(ctx, operation.OperationID, state.expectedStoreID, commandID, command); err != nil {
				if !isSupersededChildQuotaContinuation(c.State.Subagents.ContainsKey(id), err) {
					return err
				}
				slog.Info("worker rejected superseded child quota continuation", "session_id", id, "error", err)
			}
		}
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDispatchReleaseStarted})
	operation.UpdatedAt = now()
	if err := store.CommitInPlaceDispatchReleased(operation); err != nil {
		return err
	}
	if err := conn.Client.ReleaseInPlaceMoveDispatch(ctx, operation.OperationID, state.expectedStoreID); err != nil {
		return err
	}
	if state.closedSubagentAdmission {
		if err := conn.SetSubagentAdmission(ctx, true); err != nil {
			return err
		}
	}
	return nil
}

// Wait for the active work that blocks an in-place restart to stop, after
// asking its turn to cancel. Rust: the `quiesce_result` block.
func (c *Controller) executeInPlaceQuiesce(ctx context.Context, executor core.CommandExecutor, conn *sessionruntime.StandaloneSession, operational *core.RelayOperationalState) error {
	deadline := time.Now().Add(checkpointCancelTimeout)
	cancelSubmitted := false
	for {
		if !inPlaceRestartBlockedByWork(operational) {
			return nil
		}
		if executor.CancellationRequested() {
			return core.OperationCancelled("in-place Move cancelled while waiting for active work to stop")
		}
		if executor.ShutdownInterrupted() {
			return errors.New("in-place Move interrupted by daemon shutdown while waiting for active work to stop")
		}
		if !cancelSubmitted && inPlaceRestartHasCancellableTurn(operational) {
			cancelID, err := core.NewCommandID("in-place-move-cancel")
			if err != nil {
				return err
			}
			if _, err := conn.Client.Submit(ctx, cancelID, core.RelayCommandCancelTurn{}); err != nil {
				fresh, statusErr := conn.Client.Status(ctx)
				if statusErr != nil {
					return statusErr
				}
				if !inPlaceRestartBlockedByWork(&fresh) {
					return nil
				}
				return fmt.Errorf("cancel active turn before in-place Move: %w", err)
			}
			cancelSubmitted = true
		}
		if !time.Now().Before(deadline) {
			return errors.New("active work did not stop in time for in-place Move; retry once it settles")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		status, err := conn.Client.Status(ctx)
		if err != nil {
			return err
		}
		*operational = status
	}
}

// Both kinds of Move carry the accepted interruption decision through to
// the worker. An automatic retry never has permission to interrupt.
func idleMovePurpose(operation *core.MoveOperation) core.MovePurpose {
	if operation.LoginRecovery != nil {
		return core.MovePurposeLoginRecovery
	}
	if operation.QuotaStopReason != nil {
		return core.MovePurposeQuotaRetry
	}
	if !operation.AcknowledgeInterruption {
		return core.MovePurposeManual
	}
	return ""
}

// Stage the replacement profile as a reload candidate, ask the worker to
// restart its harness in place, and settle the outcome. Rust: the `else`
// branch of `if reload_progress == Started` in the `post_hold` block.
func (c *Controller) executeInPlaceReload(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor, conn *sessionruntime.StandaloneSession, state *inPlacePostHoldState, previousSession *core.SessionRecord, sourceBackend *core.TargetsTargetLocator, sourceWorkerRoot string) error {
	id := state.id
	candidate, err := core.NewCommandID("reload-candidate")
	if err != nil {
		return err
	}
	*state.candidateID = &candidate
	// Use the exact candidate. Rebuilding here could resolve different
	// target references from those the worker is about to consume.
	launchConfig, staged, err := c.stageWorkerFilesFor(ctx, id, sourceBackend, sourceWorkerRoot, executor,
		workerstaging.WorkerFilePreparation{
			Kind:            workerstaging.WorkerFilePreparationStageCandidate,
			OperationID:     operation.OperationID,
			ExpectedStoreID: state.expectedStoreID,
			CandidateID:     candidate,
			WorkerProtocol:  state.protocolVersion,
			// Prepared before the session permit, as a refresh's is.
			WindowsMemorySeedRunner: state.memorySeed,
			CatalogWorker:           state.catalogWorker,
		}, workerstaging.LaunchHistoryStored{}, nil)
	if err != nil {
		c.State.Sessions.Insert(id, *previousSession)
		return err
	}
	// The destination login may have changed since preparation. Check the
	// copy the worker would install before asking it to commit the reload.
	if login := operation.LoginRecovery; login != nil && state.destProfile.Kind.CopiesOmitRefreshToken() {
		storedAuth := accounts.UsesStoredLogin(c.State.Sessions.Index(id).LastProfile, state.destProfile, staged.Site)
		token, signedIn := staged.Login.(core.LoginFingerprintAccessToken)
		if err := CheckRecoveryLogin(storedAuth, token.Value, signedIn, login.RejectedLogin, staged.LoginExpiresAtMs, core.EpochMillis()); err != nil {
			c.State.Sessions.Insert(id, *previousSession)
			return fmt.Errorf("%w: %w", ErrLoginRecoveryDestinationUnusable, err)
		}
	}
	aws := launchConfig.WorkerAWS(sourceBackend.HostOS())
	aws.StagedAwsProfile = staged.AwsProfile
	// The worker answers only once the replacement harness
	// has opened its session, or has failed to, so the
	// controller sets no deadline of its own: the worker
	// owns startup expiry and its failure or exit ends
	// this wait. Yield admission meanwhile; the hold, the
	// expected store and the worker's reload phase let the
	// next daemon resume an interrupted wait.
	if _, ok := core.CopiedLoginRelativePath(previousSession.HarnessKind); ok {
		if err := store.RecordPendingRetiredLogin(id, &core.PendingRetiredLogin{
			OperationID:     operation.OperationID,
			SourceProfileID: operation.SourceProfileID,
			HarnessKind:     previousSession.HarnessKind,
			StoreID:         state.expectedStoreID,
		}); err != nil {
			c.State.Sessions.Insert(id, *previousSession)
			return err
		}
	}
	if err := executor.BeginResumableWork(); err != nil {
		c.State.Sessions.Insert(id, *previousSession)
		return err
	}
	reload := core.RelayRequestRestartHarnessInPlace{
		OperationID: operation.OperationID, ExpectedStoreID: state.expectedStoreID,
		LaunchConfig: *launchConfig, CandidateID: &candidate, IdleFor: idleMovePurpose(operation),
		// The worker checks that it still owes the failed turn's retry in
		// the decision that checks it is idle.
		LoginRecovery: operation.LoginRecovery,
	}
	interrupted, stopWatching := executeMoveInterruptedChannel(ctx, executor)
	_, completed, restartErr := sessionruntime.CallUntil(ctx, conn.Client, interrupted,
		func(ctx context.Context, client *sessionruntime.RelayClient) (struct{}, error) {
			return struct{}{}, client.RestartHarnessInPlace(ctx, reload)
		})
	stopWatching()
	resumed := executor.EndResumableWork("in-place Move reload")
	if restartErr == nil && !completed {
		// Cancelled or stopped for shutdown while the worker was still
		// answering. The worker went on without the daemon: its hold,
		// reload phase and our fence stay durable, and the next attempt
		// asks the hold what happened.
		*state.reloadProgress = inPlaceReloadProgressUnknown
		c.State.Sessions.Insert(id, *previousSession)
		return errors.New("in-place Move interrupted while its harness reload was in flight; the worker keeps its hold and a retry resumes it")
	}
	if restartErr == nil {
		aws.Apply(c.State.Sessions.IndexMut(id))
		*state.reloadProgress = inPlaceReloadProgressStarted
		return resumed
	}
	if resumed != nil {
		// Admission is gone: a handoff has closed it and a
		// successor may already be recovering these rows.
		// Settle nothing and release nothing; the durable
		// fence and the worker's hold let it decide.
		slog.Warn("in-place reload failed after daemon admission closed; leaving settlement to the next daemon", "session_id", id, "error", restartErr)
		*state.reloadProgress = inPlaceReloadProgressUnknown
		c.State.Sessions.Insert(id, *previousSession)
		return resumed
	}
	var rejected *sessionruntime.RelayRejected
	isRejected := errors.As(restartErr, &rejected)
	var committedFailure *string
	if isRejected {
		if detail, ok := rejected.Err.Detail.(core.RelayErrorDetailReloadFailedAfterCommit); ok && detail.OperationID == operation.OperationID {
			message := rejected.Err.Message
			committedFailure = &message
		}
	}
	loginSuperseded := false
	if isRejected {
		if detail, ok := rejected.Err.Detail.(core.RelayErrorDetailLoginRecoverySuperseded); ok && detail.OperationID == operation.OperationID {
			loginSuperseded = true
		}
	}
	reloadInProgress := false
	if isRejected {
		if detail, ok := rejected.Err.Detail.(core.RelayErrorDetailReloadInProgress); ok && detail.OperationID == operation.OperationID {
			reloadInProgress = true
		}
	}
	switch {
	case committedFailure != nil:
		// A failed database write cannot turn a worker commit
		// into a pre-commit refusal or lift its store fence.
		*state.reloadProgress = inPlaceReloadProgressUnknown

		if err := c.settleInPlaceReloadFailure(operation, committedReloadFailure{message: *committedFailure, aws: aws}); err != nil {
			return err
		}
		*state.reloadProgress = inPlaceReloadProgressFailedAfterCommit
	case isRejected && rejected.Err.Code == core.RelayErrorCodeInvalidState && (rejected.Err.Detail == nil || loginSuperseded):
		*state.reloadProgress = inPlaceReloadProgressBeforeCommit
		c.State.Sessions.Insert(id, *previousSession)
		// The worker refused before it committed: the session keeps its
		// profile, and the Move ends as superseded.
		if loginSuperseded {
			return ErrLoginRecoveryMoveSuperseded
		}
		// Only a retryable pre-commit refusal leaves the same quota
		// assessment waiting for work. Committed reloads have typed details.
		if operation.QuotaStopReason != nil && rejected.Err.Retryable {
			return ErrQuotaMoveBusy
		}
		if operation.LoginRecovery != nil && rejected.Err.Retryable {
			return ErrLoginRecoveryMoveBusy
		}
	case reloadInProgress:
		*state.reloadProgress = inPlaceReloadProgressUnknown
		c.State.Sessions.Insert(id, *previousSession)
	default:
		*state.reloadProgress = inPlaceReloadProgressUnknown
		failure, found, probeErr := c.committedInPlaceFailure(operation, executor)
		switch {
		case probeErr != nil:
			slog.Warn("could not prove the in-place reload outcome", "session_id", id, "probe_error", probeErr)
			c.State.Sessions.Insert(id, *previousSession)
		case found:
			if err := c.settleInPlaceReloadFailure(operation, failure); err != nil {
				return err
			}
			*state.reloadProgress = inPlaceReloadProgressFailedAfterCommit
		default:
			c.State.Sessions.Insert(id, *previousSession)
		}
	}
	return restartErr
}

// A cross-target Move: stop the source, capture it, restore it on the
// destination, and commit `DestinationOwns`.
func (c *Controller) executeCrossTargetMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, preparation *core.MovePreparation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, sourceRelay *MoveSourceRelay) error {
	id := operation.Selection.SessionID
	capturedNow := false
	state := c.State.Sessions.Index(id).State
	retained := false
	if state == core.SessionStateParked && operation.RecoverySession != nil {
		var err error
		retained, err = moveCheckpointRetained(operation)
		if err != nil {
			return err
		}
	}
	if core.CrossTargetMoveCapturesSource(state) && !retained &&
		operation.DestinationTarget == nil {
		// An interrupting Move can recover the source with a checkpoint-only
		// worker immediately. For an idle Move the parent must accept its
		// stop first, so the shared checkpoint path stops the borrowers.
		if idleMovePurpose(operation) == "" {
			if err := executor.BeginResumableWork(); err != nil {
				return err
			}
			stoppedChildren := executor.StopBorrowedWorkersBeforeQuiesce(ctx)
			if err := executor.EndResumableWork("start Move source capture"); err != nil {
				return err
			}
			if stoppedChildren != nil {
				return stoppedChildren
			}
		}
		if executor.CancellationRequested() {
			return core.OperationCancelled("Move cancelled before source interruption")
		}
		executor.NotifyNotice(l10n.Msg("Stopping source"))
		err := func() error {
			timing := newMovePhaseTimer(id, "checkpoint and source stop")
			defer timing.Drop()
			core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindCaptureStarted})
			operation.UpdatedAt = now()
			if err := store.SaveMoveOperation(operation); err != nil {
				return err
			}
			// Cross-target Move keeps the source environment intact until
			// AFTER `DestinationOwns` commits, so any failure before
			// destination readiness can tear down the destination and
			// restart the source agent in place.
			disposition := SourceTargetDispositionRetainForInPlaceSwap
			taken := *sourceRelay
			*sourceRelay = MoveSourceRelay{}
			_, err := c.suspendSessionForMove(ctx, admission, id, executor, manager, operation, disposition, taken)
			return err
		}()
		if err != nil {
			return err
		}
		capturedNow = true
	}
	// Past the source stop, nothing else needs the source's connection.
	sourceRelay.Drop()
	*sourceRelay = MoveSourceRelay{}
	generation, err := store.LoadSuspendGeneration(id)
	if err != nil {
		return err
	}
	hasGeneration := generation != nil
	if !hasGeneration && operation.SourceSnapshot == nil &&
		(capturedNow || !operation.RetainsSourceEnvironment()) {
		if operation.Checkpoint == nil {
			operation.Checkpoint = cloneExecuteCheckpoint(c.State.Sessions.Index(id).Checkpoint)
		}
	}
	if !(hasGeneration || operation.CheckpointRetained()) {
		return errors.New("move has no verified snapshot")
	}
	if hasGeneration {
		if err := c.validateMoveGeneration(ctx, operation, preparation, manager, executor); err != nil {
			if operation.RecoverySession != nil {
				previous := *operation.RecoverySession
				if _, restartErr := c.restartRetainedMoveSource(ctx, admission, operation, &previous, executor); restartErr != nil {
					return restartErr
				}
			}
			return err
		}
	}
	if operation.RecoverySession == nil {
		recovery := *c.State.Sessions.Index(id)
		operation.RecoverySession = &recovery
	}
	if executor.CancellationRequested() {
		return core.OperationCancelled("move cancelled after source capture; snapshot and source environment retained")
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindCapturePublished})
	operation.UpdatedAt = now()
	if err := store.SaveMoveOperation(operation); err != nil {
		return err
	}
	machineFingerprint := executor.ReserveMoveDestination()
	executor.NotifyNotice(l10n.Msg("Preparing destination"))
	// Provision from this attempt's admitted choices, not settings
	// edited while the source was checkpointing or rolling back.
	session := c.State.Sessions.IndexMut(id)
	settings := operation.DestinationContainerSettings()
	session.ResourceAllocation = settings.ResourceAllocation
	session.AdditionalMounts = settings.AdditionalMounts
	// The destination worker reads its delegation policy from the
	// record at launch. `recovery_session` above keeps the old one
	// for a rollback.
	if operation.Selection.Subagents != nil || operation.Selection.OracleChoice != nil {
		session := c.State.Sessions.IndexMut(id)
		if policy := operation.Selection.Subagents; policy != nil {
			cloned := *policy
			session.Subagents = &cloned
		}
		if choice := operation.Selection.OracleChoice; choice != nil {
			cloned := *choice
			session.OracleChoice = &cloned
		}
		if err := store.SaveResumedSession(session, nil); err != nil {
			return err
		}
	}
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	_, restoreErr := c.resumeSessionForCrossTargetMove(ctx, operation, machineFingerprint, executor)
	if err := executor.EndResumableWork("commit Move destination ownership"); err != nil {
		return err
	}
	if restoreErr != nil {
		// Before DestinationOwns, the source still owns the session.
		// Tear down any prepared destination too, and ONLY restart the
		// source agent in place once destination teardown is confirmed
		// so two workers can never run concurrently.
		if err := executor.BeginResumableWork(); err != nil {
			return err
		}
		cleanupResult := c.CleanupPreparedMoveDestination(ctx, operation, executor)
		if err := executor.EndResumableWork("record Move rollback outcome"); err != nil {
			return err
		}
		preparedCleaned := true
		if cleanupResult != nil {
			slog.Warn("prepared destination cleanup failed after cross-target Move error; keeping source stopped",
				"session_id", id,
				"operation_id", operation.OperationID,
				"error", cleanupResult)
			preparedCleaned = false
		}
		if operation.RecoverySession != nil {
			previous := *operation.RecoverySession
			destinationTeardownConfirmed := core.DestinationTeardownConfirmed(preparedCleaned, c.State.Sessions.GetShared(id), &previous)
			if destinationTeardownConfirmed {
				_, restartErr := c.restartRetainedMoveSource(ctx, admission, operation, &previous, executor)
				if restartErr != nil {
					slog.Warn("could not restart source agent in place after failed cross-target Move",
						"session_id", id,
						"operation_id", operation.OperationID,
						"error", restartErr)
				}
			} else {
				slog.Warn("skipping source restart because destination teardown was not confirmed",
					"session_id", id,
					"operation_id", operation.OperationID)
			}
		}
		return restoreErr
	}
	destination := *c.State.Sessions.Index(id)
	core.MoveMachineStep(operation, core.MoveMachineEventDestinationIdentified(&destination))
	// Single-transaction commit point: DestinationOwns + session placement.
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDestinationReady})
	operation.UpdatedAt = now()
	if err := c.commitMoveDestinationOwns(operation, &destination, operation.RecoverySession); err != nil {
		return err
	}

	// Retire the source environment ONLY AFTER DestinationOwns has committed.
	return c.retireMoveSourceIfNeeded(ctx, operation, executor)
}

// commitMoveDestinationOwns hands the session to the destination and removes
// the saved settings that the destination cannot use. They are still stored:
// nothing changes them while the Move owns the session. A Move that an earlier
// release accepted has already lost them; its line is then worded from
// accepted, which is nil when that release has recorded the line itself.
// Where the destination runs decides: its target may have been removed from the
// configuration or changed since it started.
func (c *Controller) commitMoveDestinationOwns(operation *core.MoveOperation, destination *core.SessionRecord, accepted *core.SessionRecord) error {
	stored, err := store.LoadSessionRecord(destination.ID)
	if err != nil {
		return err
	}
	bare := core.TargetLocatorIsBare(destination.Target)
	dropped := c.moveDestinationNotice(bare, stored)
	if dropped == nil {
		dropped = c.moveDestinationNotice(bare, accepted)
	}
	if err := store.CommitMoveDestinationOwns(operation, destination, dropped); err != nil {
		return err
	}
	if record := c.State.Sessions.GetMut(destination.ID); record != nil && dropped != nil {
		settings := operation.DestinationContainerSettings()
		record.ResourceAllocation = settings.ResourceAllocation
		record.AdditionalMounts = settings.AdditionalMounts
	}
	return nil
}

// A channel that closes once a person cancels the Move or the daemon stops
// it (Rust: `until_interrupted(executor)` as the interruption of
// `call_until`), and the function that ends the watch.
func executeMoveInterruptedChannel(ctx context.Context, executor core.CommandExecutor) (<-chan struct{}, func()) {
	watchCtx, cancel := context.WithCancel(ctx)
	interrupted := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		moveSessionUntilInterrupted(watchCtx, executor)
		if watchCtx.Err() == nil {
			close(interrupted)
		}
	}()
	return interrupted, func() {
		cancel()
		<-finished
	}
}

// Rust compares `Option<Box<TargetLocator>>` and `Option<TargetLocator>` with
// `==`; a record with no target never equals one with a target.
func executeTargetsEqual(a core.TargetLocator, b core.TargetLocator) bool {
	return reflect.DeepEqual(a, b)
}

func cloneExecuteOptionalString(value *string) *string {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func cloneExecuteCheckpoint(checkpoint *core.CheckpointMetadata) *core.CheckpointMetadata {
	if checkpoint == nil {
		return nil
	}
	cloned := *checkpoint
	return &cloned
}
