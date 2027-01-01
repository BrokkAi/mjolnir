// Port of mj-controller/src/controller/move_session.rs: Move results, unfenced and fenced in-place reconciliation.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func moveFinishPtr[T any](value T) *T { return &value }

// Rust drops a `ControllerRelayLease` that was never released: a managed
// lease drops its connection (which cancels any relay barrier it opened) and a
// standalone connection is retired.
func moveFinishDropRelayLease(lease controllerRelayLease) {
	switch lease := lease.(type) {
	case controllerRelayLeaseManaged:
		if lease.lease != nil {
			lease.lease.Close()
		}
	case controllerRelayLeaseStandalone:
		lease.value.Close()
	}
}

// Rust: the `worker liveness` match of an `alive`, `dead` or unknown answer.
func moveFinishLivenessAnswer(output core.CommandOutput) string {
	return strings.TrimSpace(core.LossyUTF8(output.Stdout))
}

func (c *Controller) moveKeepSelection(source *core.SessionRecord, selection *core.MoveSelection, executor core.CommandExecutor) (core.MoveKeepSpec, error) {
	if source.Target == nil {
		return core.MoveKeepSpec{}, errors.New("Move source target is missing")
	}
	backend, err := targets.BackendLocator(source.Target, source, &c.Config)
	if err != nil {
		return core.MoveKeepSpec{}, err
	}
	directory, err := c.moveSourceKeepDir(source, &backend, executor)
	if err != nil {
		return core.MoveKeepSpec{}, err
	}
	return core.MoveKeepSpec{Directory: directory, Skipped: selection.SkipKeepPaths}, nil
}

// FinishMoveResult has no context, so a prepared-destination cleanup it runs
// cannot find the caller's worker permit; a caller that holds one calls
// finishMoveResult with the context that carries it.
func (c *Controller) FinishMoveResult(operation *core.MoveOperation, result async.Result[struct{}], executor core.CommandExecutor) (core.MoveOutcome, error) {
	return c.finishMoveResult(context.Background(), operation, result, executor)
}

func (c *Controller) finishMoveResult(ctx context.Context, operation *core.MoveOperation, result async.Result[struct{}], executor core.CommandExecutor) (core.MoveOutcome, error) {
	interrupted := func() core.MoveOutcome {
		return outcome(operation.OperationID, &operation.Selection, "interrupted", nil, moveFinishPtr("Move will continue after the daemon upgrade"))
	}
	if !executor.HoldsUpgradeAdmission() {
		return interrupted(), nil
	}
	id := operation.Selection.SessionID
	if operation.IsParkedMoveStart() {
		var interruption *string
		if result.Err != nil {
			interruption = moveFinishPtr(alternateErrorText(result.Err))
		}
		boot, err := store.RecordParkedMoveAttempt(id, operation.OperationID, interruption)
		if err != nil {
			return core.MoveOutcome{}, err
		}
		if boot != nil {
			*operation = *boot.Move
			c.State.Sessions.Insert(id, *boot.Session)
			if operation.IsActive() {
				return outcome(operation.OperationID, &operation.Selection, "interrupted", operation.Error,
					moveFinishPtr("Move is awaiting destination worker readiness")), nil
			}
			return finishedMoveOutcome(operation, boot.Session, string(operation.Phase), operation.Error, nil), nil
		}
	}
	latest, err := store.LoadSessionRecord(id)
	if err != nil {
		return core.MoveOutcome{}, err
	}
	if latest == nil {
		return core.MoveOutcome{}, errors.New("Move session disappeared")
	}
	record := c.State.Sessions.GetMut(id)
	if record == nil {
		return core.MoveOutcome{}, errors.New("Move session missing from controller")
	}
	record.State = latest.State
	record.ResourceAllocation = latest.ResourceAllocation
	record.AdditionalMounts = latest.AdditionalMounts
	if result.Err != nil &&
		((!operation.InPlace &&
			(executor.ShutdownInterrupted() || !core.UpgradeGate().IsOpen())) ||
			(operation.InPlace &&
				(operation.Phase == core.MovePhaseCapturing || operation.Phase == core.MovePhaseDestinationStarting) &&
				(executor.ShutdownInterrupted() || !core.UpgradeGate().IsOpen()))) {
		// Handoff cancellation is not user cancellation. Leave the durable
		// phase active so the next daemon resumes the accepted Move.
		return interrupted(), nil
	}
	saved, err := store.LoadMoveOperation(operation.Selection.SessionID)
	if err != nil {
		return core.MoveOutcome{}, err
	}
	if saved != nil && saved.OperationID == operation.OperationID {
		operation.PreparedDestination = saved.PreparedDestination
		operation.CancellationRequested = operation.CancellationRequested || saved.CancellationRequested
	}
	if result.Err != nil &&
		operation.InPlace &&
		operation.InPlaceState.IsFenced() &&
		operation.Phase != core.MovePhaseDispatchReleased &&
		operation.Phase != core.MovePhaseFailed {
		message := alternateErrorText(result.Err)
		operation.UpdatedAt = now()
		recorded := message
		operation.Error = &recorded
		if err := c.saveInPlaceMoveOutcome(operation, core.NoInPlaceMoveNotice); err != nil {
			return core.MoveOutcome{}, err
		}
		return outcome(
			operation.OperationID,
			&operation.Selection,
			"interrupted",
			&message,
			moveFinishPtr("Move is awaiting its worker's reload outcome; retry to reconnect"),
		), nil
	}
	hasGeneration := false
	if result.Err != nil {
		generation, err := store.LoadSuspendGeneration(id)
		if err != nil {
			return core.MoveOutcome{}, err
		}
		hasGeneration = generation != nil
	}
	// A source whose directory is gone has nothing left to reconcile.
	var missing *missingMoveSource
	errors.As(result.Err, &missing)
	if result.Err != nil {
		awaiting := missing == nil && core.MoveAwaitsSourceStopReconciliation(
			operation.InPlace,
			operation.Phase,
			operation.QueueAdmissionStarted,
			latest.State,
			operation.RecoverySession != nil,
			operation.CheckpointRetained(),
			hasGeneration,
			operation.Error != nil,
		)
		if core.FailedSourceCutOutcomeOf(false, awaiting) == core.FailedSourceCutOutcomeAwaitStopReconciliation {
			operation.Phase = core.MovePhaseCapturing
			cancellationRequested := executor.CancellationRequested()
			operation.CancellationRequested = operation.CancellationRequested || cancellationRequested
			var message string
			if operation.Error != nil {
				message = *operation.Error
			} else {
				message = alternateErrorText(result.Err)
			}
			recorded := message
			operation.Error = &recorded
			operation.UpdatedAt = now()
			if err := store.SaveMoveOperation(operation); err != nil {
				return core.MoveOutcome{}, err
			}
			return outcome(
				operation.OperationID,
				&operation.Selection,
				"interrupted",
				&message,
				moveFinishPtr("Move source stop is still pending; recovery will reconcile when the source is reachable."),
			), nil
		}
	}
	settledReloadError := operation.InPlace &&
		operation.Phase == core.MovePhaseFailed &&
		c.State.Sessions.Index(operation.Selection.SessionID).State == core.SessionStateError &&
		!operation.InPlaceState.IsFenced()
	resultErr := result.Err
	if resultErr != nil &&
		!operation.QueueAdmissionStarted &&
		operation.PreparedDestination != nil &&
		operation.PreparedDestination.OwnsResource() {
		if err := executor.BeginResumableWork(); err != nil {
			return core.MoveOutcome{}, err
		}
		cleaned := c.CleanupPreparedMoveDestination(ctx, operation, executor)
		if err := executor.EndResumableWork("Move control transition"); err != nil {
			return core.MoveOutcome{}, err
		}
		if cleaned != nil {
			resultErr = fmt.Errorf("EC2 destination cleanup is pending and will retry automatically: %s: %w",
				alternateErrorText(cleaned), resultErr)
		}
	}
	sessionID := operation.Selection.SessionID
	var settledCancellation *string
	var settled *settledMoveCancellation
	if resultErr != nil && errors.As(resultErr, &settled) {
		settledCancellation = moveFinishPtr(settled.message)
	}
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return core.MoveOutcome{}, errors.New("Move outcome session is missing")
	}
	failClosingSource := core.OutcomeFailsClosingSource(
		operation,
		session.State,
		resultErr != nil,
		settledCancellation != nil,
	) || (missing != nil && session.State == core.SessionStateClosing)
	var lastError *string
	if session.LastError != nil {
		lastError = moveFinishPtr(*session.LastError)
	}
	lastFailure := session.LastFailureFact()
	var releasedHandoffs []string
	notice := core.NoInPlaceMoveNotice
	var status string
	var errorText, recovery *string
	if resultErr == nil {
		core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindCompleted})
		if lastFailure != nil && lastFailure.Kind == core.SessionFailureMove {
			lastError, lastFailure = nil, nil
		}
		status = "completed"
	} else if (errors.Is(resultErr, ErrQuotaMoveBusy) || errors.Is(resultErr, ErrLoginRecoveryMoveBusy) ||
		errors.Is(resultErr, ErrLoginRecoveryMoveSuperseded) || errors.Is(resultErr, ErrLoginRecoveryDestinationUnusable)) && !operation.CancellationRequested && !executor.CancellationRequested() {
		// Dispatch was released before reload. Retire this attempt without
		// answering the worker's quota stop (a login recovery Move has none),
		// including across daemon restart. A login recovery the worker no
		// longer owes is no failure of the Move either: the session keeps its
		// profile, and its next view ends the failover.
		core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindUnfencedCancellationSettled})
		operation.QuotaCompletedCommandID = nil
		status = QuotaMoveDeferred
	} else if settledCancellation != nil {
		core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindSettledCancellation})
		if lastFailure != nil && lastFailure.Kind == core.SessionFailureMove {
			lastError, lastFailure = nil, nil
		}
		status = "cancelled"
		errorText = moveFinishPtr(*settledCancellation)
	} else {
		var phase l10n.Message
		switch operation.Phase {
		case core.MovePhaseCapturing:
			phase = l10n.MsgC("move phase", "capturing the source snapshot")
		case core.MovePhaseTransferring:
			phase = l10n.MsgC("move phase", "transferring the snapshot")
		case core.MovePhaseRestoring:
			phase = l10n.MsgC("move phase", "restoring the destination")
		case core.MovePhaseDestinationStarting:
			phase = l10n.MsgC("move phase", "starting the destination worker")
		case core.MovePhaseDestinationOwns:
			phase = l10n.MsgC("move phase", "retiring the source")
		case core.MovePhaseSourceRetired:
			phase = l10n.MsgC("move phase", "admitting the destination queue")
		case core.MovePhaseQueueAdmitted:
			phase = l10n.MsgC("move phase", "settling the move")
		case core.MovePhaseDispatchReleased:
			phase = l10n.MsgC("move phase", "releasing in-place dispatch")
		case core.MovePhaseCompleted, core.MovePhaseFailed, core.MovePhaseCancelled:
			phase = l10n.MsgC("move phase", "recovering the move")
		}
		cancelled := !settledReloadError &&
			(executor.CancellationRequested() || operation.CancellationRequested)
		// `DispatchReleased` is post-commit for an in-place Move: keep
		// its durable phase when the worker is disconnected so later
		// recovery (and fresh worker attach) retries releasing the hold.
		wasActive := operation.IsActive()
		core.MoveMachineStep(operation, core.MoveMachineEventFailed(cancelled))
		// A late failure or cancellation can release the hold in
		// executeInPlaceSwap itself, without relay reconciliation.
		if wasActive && operation.InPlaceState.Kind == core.InPlaceMoveStateSettledOnDestination {
			notice = interruptedSwitchNotice(operation.Phase)
		}
		sourceLive := false
		if current := c.State.Sessions.GetShared(sessionID); current != nil {
			sourceLive = current.State == core.SessionStateRunning || current.State == core.SessionStateDisconnected
		}
		releasedHandoffs, _ = forgetUnsealedMoveArchives(operation, sourceLive)
		generation, err := store.LoadSuspendGeneration(sessionID)
		if err != nil {
			return core.MoveOutcome{}, err
		}
		// The published sentence leads with a refusal's own words, which
		// say how to proceed, as LifecycleFailureWords does for other
		// lifecycle operations; any other error stays in the daemon log. A
		// missing source's refusal already is the guidance, and a cancelled
		// Move was stopped by the person, not refused. The Move records the
		// refusal so a later rewrite of the sentence keeps it.
		operation.Refusal = nil
		if missing != nil {
			refusal, _ := core.RefusalOf(missing.refusal)
			operation.Refusal = &core.MoveRefusal{Sentence: refusal.Sentence(), IsRecovery: true}
		} else if refusal, refused := core.RefusalOf(resultErr); refused && !cancelled {
			operation.Refusal = &core.MoveRefusal{Sentence: refusal.Sentence()}
		}
		message, recoveryWords := reportFailedMove(operation, &c.State, generation != nil, &phase, cancelled)
		recoveryText := recoveryWords.English()
		errorMessage := alternateErrorText(resultErr)
		// The public error of a failed Move sends users to this operation
		// ID, and this line is where that ID meets the full diagnostic, so
		// it stays visible at the default level. A cancelled Move's lifecycle
		// line already carries both, so this one is detail. The lifecycle
		// line decides severity.
		level := slog.LevelInfo
		if cancelled {
			level = slog.LevelDebug
		}
		slog.Log(ctx, level, "session move did not finish",
			"session_id", sessionID,
			"reference", operation.OperationID,
			"phase", phase.English(),
			"cancelled", cancelled,
			"error", errorMessage,
		)
		if !settledReloadError {
			published := core.SessionRecord{}
			published.SetLastFailureWords(core.SessionFailureMove, message)
			lastError, lastFailure = published.LastError, published.LastFailureFact()
		}
		operation.Error = moveFinishPtr(errorMessage)
		if cancelled {
			status = "cancelled"
		} else {
			status = "failed"
		}
		errorText = moveFinishPtr(errorMessage)
		recovery = &recoveryText
	}
	operation.UpdatedAt = now()
	if core.CancelledMoveLeftSourceIntact(operation, latest.State, hasGeneration) {
		operation.QueueAdmissionFinished = true
	}
	failedClosingSource, err := store.SaveMoveOutcome(operation, lastError, lastFailure, failClosingSource, notice)
	if err != nil {
		return core.MoveOutcome{}, err
	}
	// Records left by a handoff here name a worker that is gone, and the
	// next stop replaces them.
	if missing != nil && failedClosingSource {
		if err := controllerClearSuspendRecords(missing.attempt, executor, core.NewShutdownOnly(executor)); err != nil && !executor.ShutdownInterrupted() {
			slog.Warn("could not clear worker suspend records", "session_id", sessionID, "failure", err)
		}
	}
	// The record no longer names these files, so nothing can restore them.
	for _, path := range releasedHandoffs {
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("could not remove the stale handoff of a Move that never sealed its source",
				"session_id", sessionID,
				"path", path,
				"error", err.Error(),
			)
		}
	}
	record = c.State.Sessions.GetMut(sessionID)
	if record == nil {
		return core.MoveOutcome{}, errors.New("Move outcome session")
	}
	record.LastError, record.LastFailure = lastError, lastFailure
	record.UpdatedAt = operation.UpdatedAt
	if failedClosingSource {
		record.State = core.SessionStateError
	}
	return finishedMoveOutcome(operation, record, status, errorText, recovery), nil
}

func finishedMoveOutcome(operation *core.MoveOperation, record *core.SessionRecord, status string, errorText, recovery *string) core.MoveOutcome {
	// Every terminal result releases the process-local queue hold before
	// `MoveMutationGuard::drop` can turn it back into a pending hold.
	RestoreMoveQueueHold(operation)
	if !operation.IsActive() && len(operation.GrantedKeys) > 0 {
		SpawnMoveKeyCleanupBackground()
	}
	var publicError *string
	if message, ok := record.PublicError(); ok {
		publicError = &message
	}
	finished := outcome(operation.OperationID, &operation.Selection, status, errorText, recovery)
	// Carry the sentence published with the failed Move: a queued turn
	// starting on the retained worker may clear the session's last_error
	// before the daemon records the failure notice. Raw worker diagnostics,
	// such as a settled post-commit reload failure, are not published.
	finished.PublicError = publicError
	if publicError != nil {
		finished.PublicWords = record.LastErrorWords()
	}
	return finished
}

// Whether the session's worker exposes the durable sub-agent request
// queue, which every top-level session does.
func (c *Controller) SourceHasRequestQueue(id string) bool {
	session := c.State.Sessions.GetShared(id)
	if session == nil {
		return false
	}
	var policy core.SubagentPolicy
	if session.Subagents != nil {
		policy = *session.Subagents
	}
	var handbackTool *bool
	if child := c.State.Subagents.GetShared(id); child != nil {
		value := child.HandbackTool
		handbackTool = &value
	}
	return sessionruntime.WorkerSubagentQueueEnabled(&policy, session.HarnessKind, handbackTool, true)
}

func (c *Controller) finishMoveResultWithSubagentRecovery(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, result async.Result[struct{}], executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
	// A parked wake never closed admission on a live source. Its destination
	// can already own a turn, or still be waiting for its actor to attach.
	if operation.IsParkedMoveStart() {
		return c.finishMoveResult(ctx, operation, result, executor)
	}
	finished, err := c.finishMoveResult(ctx, operation, result, executor)
	if err != nil {
		return core.MoveOutcome{}, err
	}
	if !operation.InPlace ||
		(operation.Phase != core.MovePhaseFailed && operation.Phase != core.MovePhaseCancelled) {
		return finished, nil
	}
	sessionID := operation.Selection.SessionID
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return finished, nil
	}
	if (session.State != core.SessionStateRunning && session.State != core.SessionStateDisconnected) ||
		!c.SourceHasRequestQueue(sessionID) {
		return finished, nil
	}

	// A failed reply is ambiguous: the worker may already have persisted
	// `open=true`. Retry through a fresh actor lease once so the retry uses
	// the next relay connection if the first one was abandoned.
	for attempt := 1; attempt <= 2; attempt++ {
		reopened, err := moveSourceRelaySetSubagentAdmissionViaManager(ctx, admission, manager, sessionID, true)
		if err == nil {
			if reopened && attempt > 1 {
				slog.Info("reopened sub-agent requests on a replacement relay connection",
					"session_id", sessionID)
			}
			break
		}
		slog.Warn("could not reopen sub-agent requests after the in-place Move left its source running",
			"session_id", sessionID,
			"attempt", attempt,
			"error", err.Error(),
		)
		if attempt == 1 {
			runtime.Gosched()
		}
	}
	return finished, nil
}

// Revoke any ephemeral direct-transfer SSH credentials (`authorized_keys`
// entries and staged private-key/`known_hosts` files) still recorded on
// `operation.granted_keys`, and persist the updated key list when entries
// are cleared.
func (c *Controller) CleanupMoveGrantedKeys(operation *core.MoveOperation, executor core.CommandExecutor, failures *core.FailureLog) {
	if len(operation.GrantedKeys) == 0 {
		return
	}
	id := operation.Selection.SessionID
	var sessionTarget core.TargetLocator
	if session := c.State.Sessions.GetShared(id); session != nil {
		sessionTarget = session.Target
	}
	var candidates []core.TargetLocator
	if operation.SourceTarget != nil {
		candidates = append(candidates, operation.SourceTarget)
	}
	if operation.DestinationTarget != nil {
		candidates = append(candidates, operation.DestinationTarget)
	}
	if sessionTarget != nil {
		candidates = append(candidates, sessionTarget)
	}
	var backendTargets []*core.TargetsTargetLocator
	for _, locator := range candidates {
		session := c.State.Sessions.GetShared(id)
		if session == nil {
			continue
		}
		backend, err := targets.BackendLocator(locator, session, &c.Config)
		if err != nil {
			continue
		}
		backendTargets = append(backendTargets, &backend)
	}
	c.cleanupMoveCredentials(operation, backendTargets, executor, failures)
}

func (c *Controller) cleanupMoveCredentials(operation *core.MoveOperation, candidates []*core.TargetsTargetLocator, executor core.CommandExecutor, failures *core.FailureLog) {
	id := operation.Selection.SessionID
	remaining := cleanupInterruptedMoveCredentials(operation.OperationID, operation.GrantedKeys, candidates, executor, failures, &c.Config)
	if len(remaining) != len(operation.GrantedKeys) {
		timestamp := now()
		if err := c.retireMoveGrants(id, operation.GrantedKeys, remaining, timestamp, !operation.IsActive()); err != nil {
			// The keys are still recorded, so they still count as remaining.
			// Revoking a key again is harmless.
			slog.Log(context.Background(), failures.Level(err), "could not record revoked Move SSH grants; keeping them for the next cleanup", "session_id", id, "error", err)
			return
		}
		operation.GrantedKeys = remaining
		operation.UpdatedAt = timestamp
	}
}

// Report only grants this transaction actually retired. Another cleanup
// can win the race, or a newer Move can have carried the grants forward.
func (c *Controller) retireMoveGrants(id string, granted, remaining []core.GrantedMoveKey, timestamp string, finishedOnly bool) error {
	var retired []core.GrantedMoveKey
	for _, key := range granted {
		if !slices.ContainsFunc(remaining, func(kept core.GrantedMoveKey) bool { return reflect.DeepEqual(kept, key) }) {
			retired = append(retired, key)
		}
	}
	deleted, err := store.RemoveRevokedMoveGrantedKeys(id, retired, timestamp, finishedOnly)
	if err != nil {
		return err
	}
	for _, key := range deleted {
		if removedSSHMachine(key.SSHTarget, (*core.MachineID)(key.MachineID), &c.Config) {
			warnRemovedHost(l10n.Msg("SSH machine %s was removed. The Move key %s may still be in authorized_keys.", *key.MachineID, key.Comment))
		}
	}
	return nil
}

func (c *Controller) reopenUnfencedMoveAdmission(ctx context.Context, admission *core.SessionAdmission, id string, state core.SessionState, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	var relay controllerRelayLease
	if state == core.SessionStateRunning || state == core.SessionStateDisconnected || state == core.SessionStateCheckpointing {
		source, err := moveSourceRelayLease(ctx, admission, manager, id)
		if err != nil {
			slog.Warn("cannot lease unfenced Move relay", "session_id", id, "error", err.Error())
		} else {
			relay = source.take()
			source.Drop()
		}
	} else {
		handle, err := manager.FindSession(ctx, id)
		if err != nil {
			return err
		}
		if handle != nil {
			lease, err := handle.LeaseConnection(ctx, admission)
			if err != nil {
				slog.Warn("cannot lease unfenced Move relay", "session_id", id, "error", err.Error())
			} else {
				relay = controllerRelayLeaseManaged{handle: *handle, lease: lease}
			}
		}
	}
	if relay != nil {
		conn := controllerRelayLeaseConnectionMut(&relay)
		if status, err := conn.Client.Status(ctx); err == nil {
			if !status.CheckpointOnly &&
				core.RelayRequestSupportedAt(core.RelayRequestSetSubagentAdmission{Open: true}, conn.ProtocolVersion()) {
				if err := conn.SetSubagentAdmission(ctx, true); err != nil {
					moveFinishDropRelayLease(relay)
					return err
				}
			}
			controllerRelayLeaseRelease(relay)
			return nil
		}
	}
	if relay != nil {
		moveFinishDropRelayLease(relay)
	}
	backend, workerRoot, err := c.workerPlacement(ctx, id)
	if err != nil {
		return err
	}
	liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, id, workerRoot)
	if err != nil {
		return err
	}
	if liveness.Status != 0 {
		return errors.New("worker liveness probe failed")
	}
	switch answer := moveFinishLivenessAnswer(liveness); answer {
	case "dead":
		return nil
	case "alive":
		owner, err := store.WorkerPermitAcquire(ctx, id, admission)
		if err != nil {
			return err
		}
		defer owner.Release()
		plan, err := targets.ReconnectPlan(&backend, id)
		if err != nil {
			return err
		}
		if len(plan.Commands) == 0 {
			return errors.New("reconnect plan is empty")
		}
		reconnect := plan.Commands[0]
		scoped := owner.Scope(ctx)
		conn, err := sessionruntime.ConnectCommand(scoped, &reconnect, id)
		if err != nil {
			return err
		}
		defer conn.Close()
		status, err := conn.Client.Status(scoped)
		if err != nil {
			return err
		}
		if !status.CheckpointOnly &&
			core.RelayRequestSupportedAt(core.RelayRequestSetSubagentAdmission{Open: true}, conn.ProtocolVersion()) {
			if err := conn.SetSubagentAdmission(scoped, true); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown worker liveness: %s", answer)
	}
}

func interruptedSwitchNotice(phase core.MovePhase) core.InPlaceMoveNotice {
	switch phase {
	case core.MovePhaseCancelled:
		return core.InPlaceMoveCancelledAfterSwitch
	case core.MovePhaseFailed:
		return core.InPlaceMoveFailedAfterSwitch
	default:
		// DispatchReleased still awaits recovery.
		return core.NoInPlaceMoveNotice
	}
}

func (c *Controller) saveInPlaceMoveOutcome(operation *core.MoveOperation, notice core.InPlaceMoveNotice) error {
	id := operation.Selection.SessionID
	session := c.State.Sessions.GetShared(id)
	failClosingSource := !operation.QueueAdmissionStarted &&
		session != nil &&
		session.State == core.SessionStateClosing
	var lastError *string
	var lastFailure *core.KindedSessionFailure
	if session != nil && session.LastError != nil {
		lastError = moveFinishPtr(*session.LastError)
		lastFailure = session.LastFailureFact()
	}
	failedClosingSource, err := store.SaveMoveOutcome(operation, lastError, lastFailure, failClosingSource, notice)
	if err != nil {
		return err
	}
	// A finished queue admission owns no process-local hold, whichever
	// path settled it; `MoveMutationGuard::drop` must not revive it.
	RestoreMoveQueueHold(operation)
	if failedClosingSource {
		if session := c.State.Sessions.GetMut(id); session != nil {
			session.State = core.SessionStateError
			session.UpdatedAt = operation.UpdatedAt
		}
	}
	return nil
}

// Rust: the `drain_retired_logins` call that follows a release of the hold. A
// failed drain is logged and retried during credential sync; failing to read
// the pending logins fails the caller.
func (c *Controller) drainMoveRetiredLogins(ctx context.Context, id string, operation *core.MoveOperation, conn *sessionruntime.StandaloneSession) error {
	pending, err := store.PendingRetiredLogins(id)
	if err != nil {
		return err
	}
	_, err = sessionruntime.DrainRetiredLogins(
		ctx,
		conn.Client,
		c.State.Sessions.Index(id).HostOS(&c.Config),
		pending,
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
		},
	)
	if err != nil {
		slog.Warn("Move retired login adoption will retry during credential sync",
			"session_id", id, "error", err.Error())
	}
	return nil
}

// Release a committed in-place dispatch hold and finish the Move.
//
// At `DispatchReleased` the worker already applied the destination. A
// retry or recovery may find either side of the crash boundary: the
// release may or may not have happened. The release is idempotent against
// the store that recorded the fence. A recreated relay store proves the
// old hold is gone but may still carry this operation's hold; then it is
// released against the live store. Otherwise there is nothing to release.
func (c *Controller) finishInPlaceDispatchReleasedOnRelay(ctx context.Context, operation *core.MoveOperation, conn *sessionruntime.StandaloneSession) error {
	id := operation.Selection.SessionID
	status, err := conn.Client.Status(ctx)
	if err != nil {
		return err
	}
	var expectedStoreID *string
	if expected, ok := operation.InPlaceState.ExpectedStoreIDOf(); ok {
		expectedStoreID = &expected
	}
	releaseStoreID := core.DispatchReleaseStore(expectedStoreID, status.StoreID, status.InPlaceMoveHold, operation.OperationID)
	if releaseStoreID != nil {
		if err := conn.Client.ReleaseInPlaceMoveDispatch(ctx, operation.OperationID, *releaseStoreID); err != nil {
			return err
		}
	}
	if c.SourceHasRequestQueue(id) &&
		!status.CheckpointOnly &&
		core.RelayRequestSupportedAt(core.RelayRequestSetSubagentAdmission{Open: true}, conn.ProtocolVersion()) {
		if err := reopenSubagentAdmissionToleratingLegacy(ctx, conn); err != nil {
			slog.Warn("could not reopen sub-agent requests after in-place Move dispatch release",
				"session_id", id, "error", err.Error())
		}
	}
	if err := c.drainMoveRetiredLogins(ctx, id, operation, conn); err != nil {
		return err
	}
	core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindDispatchReleaseCompleted})
	operation.UpdatedAt = now()
	if err := store.CompleteInPlaceMove(operation); err != nil {
		return err
	}
	RestoreMoveQueueHold(operation)
	return nil
}

func (c *Controller) ReconcileCancelledInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, allowCheckpointOnlyReopen bool) (InPlaceMoveReconciliation, error) {
	id := operation.Selection.SessionID
	repair := func() InPlaceMoveReconciliation {
		return InPlaceMoveReconciliationNeedsRepair{Value: sessiontypes.LifecycleFailureReasonUnsealedMoveSource}
	}
	if !operation.InPlaceState.IsFenced() {
		if operation.InPlaceState.DestinationCommitted() {
			return repair(), nil
		}
		if _, found, err := c.committedInPlaceLaunch(operation, executor); err != nil || found {
			return repair(), nil
		}
		if state, ok := core.UnfencedCancelReopenState(c.SourceHasRequestQueue(id), c.State.Sessions.GetShared(id)); ok {
			if err := c.reopenUnfencedMoveAdmission(ctx, admission, id, state, executor, manager); err != nil {
				slog.Warn("cannot reopen admission for cancelled unfenced Move",
					"session_id", id, "error", err.Error())
				return repair(), nil
			}
		}
		if err := store.ClearPendingRetiredLogin(id, operation.OperationID); err != nil {
			return nil, err
		}
		core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindUnfencedCancellationSettled})
		operation.UpdatedAt = now()
		message := "in-place Move was cancelled before holding dispatch or committing a launch"
		recorded := message
		operation.Error = &recorded
		if err := c.saveInPlaceMoveOutcome(operation, core.NoInPlaceMoveNotice); err != nil {
			return nil, err
		}
		return InPlaceMoveReconciliationResolved{Message: message}, nil
	}
	result, err := func() (InPlaceMoveReconciliation, error) {
		relay, err := moveSourceRelayLease(ctx, admission, manager, id)
		if err != nil {
			if !allowCheckpointOnlyReopen {
				return nil, err
			}
			slog.Warn("could not lease relay for cancelled Move", "session_id", id, "error", err.Error())
			permit, err := store.WorkerPermitAcquire(ctx, id, admission)
			if err != nil {
				return nil, err
			}
			held := admission.Clone()
			relay = MoveSourceRelay{v0: nil, v1: permit, v2: &held}
		}
		defer relay.Drop()
		if relay.v0 != nil {
			connection := controllerRelayLeaseConnectionMut(&relay.v0)
			if _, err := connection.Client.Status(ctx); err != nil {
				slog.Warn("cancelled Move relay status unavailable", "session_id", id, "error", err.Error())
				moveFinishDropRelayLease(relay.v0)
				relay.v0 = nil
			}
		}
		reopenedCheckpointOnly := relay.v0 == nil
		if reopenedCheckpointOnly {
			if !allowCheckpointOnlyReopen {
				return nil, errors.New("in-place Move cancellation requires a live worker")
			}
			backend, workerRoot, err := c.workerPlacement(ctx, id)
			if err != nil {
				return nil, err
			}
			liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, id, workerRoot)
			if err != nil {
				return nil, err
			}
			if !(liveness.Status == 0 && moveFinishLivenessAnswer(liveness) == "dead") {
				return nil, errors.New("worker is not confirmed dead")
			}
			plan, err := targets.ReconnectPlan(&backend, id)
			if err != nil {
				return nil, err
			}
			if len(plan.Commands) == 0 {
				return nil, errors.New("reconnect plan is empty")
			}
			reconnect := plan.Commands[0]
			layout, err := workerstaging.SettledWorkerRootLayout(executor, &backend, workerRoot, "")
			if err != nil {
				return nil, err
			}
			_, pending, err := pendingMoveReload(&backend, id, workerRoot, layout, executor)
			if err != nil {
				return nil, err
			}
			if pending {
				return nil, errors.New("cannot reopen dead Move worker in checkpoint-only mode while a reload is pending roll-forward")
			}
			recordedLaunch, found, err := readWire[core.WorkerLaunchConfig](&backend, id, workerRoot, layout.Settings, executor)
			if err != nil {
				return nil, err
			}
			var installed *core.WorkerLaunchConfig
			if found {
				installed = &recordedLaunch
			}
			owner := relay.v1
			if owner == nil {
				return nil, errors.New("missing worker ownership")
			}
			connection, err := c.restartWorkerForCheckpointOnlyWithLaunch(owner.Scope(ctx), id, executor, &backend, workerRoot, &reconnect, installed)
			if err != nil {
				return nil, err
			}
			adopted, err := adoptRestartedCheckpointRelay(ctx, admission, id, manager, connection)
			if err != nil {
				return nil, err
			}
			relay.v0 = adopted
		}
		if relay.v0 == nil {
			return nil, errors.New("missing relay")
		}
		conn := controllerRelayLeaseConnectionMut(&relay.v0)
		return c.reconcileInPlaceMoveOnRelay(ctx, operation, conn, executor, core.MovePhaseCancelled)
	}()
	if err != nil {
		slog.Warn("could not reconcile cancelled in-place Move", "session_id", id, "error", err.Error())
		return repair(), nil
	}
	return result, nil
}

// Settle one fenced in-place Move against its connected relay.
//
// The live store is authoritative. A recorded fence that names another
// store proves the hold was discarded with that store; the committed
// launch on disk then decides whether the destination was applied. A
// `FailedAfterCommit` reload settles the session on the destination and
// releases the hold unchecked. `terminal_phase` is the phase the settled
// row records (`Cancelled` for a person's cancel, `Failed` when recovery
// only needs to clear the fence).
func (c *Controller) reconcileInPlaceMoveOnRelay(ctx context.Context, operation *core.MoveOperation, conn *sessionruntime.StandaloneSession, executor core.CommandExecutor, terminalPhase core.MovePhase) (InPlaceMoveReconciliation, error) {
	id := operation.Selection.SessionID
	expectedStoreID, fenced := operation.InPlaceState.ExpectedStoreIDOf()
	if !fenced {
		return nil, errors.New("in-place Move reconciliation requires a store fence")
	}
	status, err := waitForCommittedInPlaceReload(ctx, conn, operation.OperationID, executor)
	if err != nil {
		return nil, err
	}
	release := core.HoldReleaseStoreOf(operation.OperationID, expectedStoreID, status.StoreID, status.InPlaceMoveHold)
	if release.Foreign {
		return nil, errors.New("in-place Move hold belongs to another operation")
	}
	releaseStoreID := release.Store
	hold := status.InPlaceMoveHold
	reconciliation := core.ReloadReconciliationOf(operation, hold)
	if reconciliation.Kind == core.ReloadReconciliationFailedAfterCommit {
		if err := c.settleRecoveredReloadFailure(operation, executor, reconciliation.Message); err != nil {
			return nil, err
		}
		RestoreMoveQueueHold(operation)
		if releaseStoreID != nil {
			if err := conn.Client.ReleaseInPlaceMoveDispatchChecked(ctx, operation.OperationID, *releaseStoreID, nil); err != nil {
				return nil, err
			}
		}
		if core.ReconciliationReopensChildAdmission(c.SourceHasRequestQueue(id), status.CheckpointOnly) {
			if err := reopenSubagentAdmissionToleratingLegacy(ctx, conn); err != nil {
				return nil, err
			}
		}
		return InPlaceMoveReconciliationFailedAfterCommit{Message: reconciliation.Message}, nil
	}
	var started bool
	switch reconciliation.Kind {
	case core.ReloadReconciliationStarting:
		return nil, errors.New("in-place harness reload is still starting; retry to reconnect")
	case core.ReloadReconciliationStarted:
		started = true
	case core.ReloadReconciliationInspectLaunch:
		_, found, err := c.committedInPlaceLaunch(operation, executor)
		if err != nil {
			return nil, err
		}
		started = found
	case core.ReloadReconciliationNotStarted:
		started = false
	default:
		panic("unreachable reload reconciliation")
	}
	reopenAdmission := core.ReconciliationReopensChildAdmission(c.SourceHasRequestQueue(id), status.CheckpointOnly)
	if started {
		nativeContinuity, err := c.moveNativeContinuity(operation)
		if err != nil {
			return nil, err
		}
		launch, found, err := c.committedInPlaceLaunch(operation, executor)
		if err != nil {
			return nil, err
		}
		previous := *c.State.Sessions.Index(id)
		if err := c.applyInPlaceDestination(operation); err != nil {
			return nil, err
		}
		if found {
			session := c.State.Sessions.IndexMut(id)
			launch.WorkerAWS(session.HostOS(&c.Config)).Apply(session)
		}
		if err := c.adoptInPlaceDestination(operation, &previous, nativeContinuity); err != nil {
			return nil, err
		}
		if !operation.InPlaceState.HandoffComplete() {
			materialized, err := store.LoadMaterializedSession(id)
			if err != nil {
				return nil, err
			}
			if materialized == nil {
				return nil, errors.New("in-place Move session projection is missing")
			}
			snapshot, err := transcript.CanonicalSessionFromMaterializedOwned(*materialized)
			if err != nil {
				return nil, err
			}
			profile, err := c.Config.NamedProfile(moveDestinationProfile(operation))
			if err != nil {
				return nil, err
			}
			budget := mjimport.ProfileHandoffBytes(&profile)
			handoff := mjimport.RenderRecentSnapshot(&snapshot, budget)
			if err := installInPlaceHandoff(ctx, operation, conn, handoff); err != nil {
				return nil, err
			}
		}
	}
	// Cancellation preserves existing queued work. No new continuation is
	// admitted and no queued prompt is discarded.
	if !started {
		if err := store.ClearPendingRetiredLogin(id, operation.OperationID); err != nil {
			return nil, err
		}
	}
	if releaseStoreID != nil {
		startedValue := started
		if err := conn.Client.ReleaseInPlaceMoveDispatchChecked(ctx, operation.OperationID, *releaseStoreID, &startedValue); err != nil {
			return nil, err
		}
	}
	if reopenAdmission {
		if err := reopenSubagentAdmissionToleratingLegacy(ctx, conn); err != nil {
			return nil, err
		}
	}
	if started {
		if err := c.drainMoveRetiredLogins(ctx, id, operation, conn); err != nil {
			return nil, err
		}
	}
	// Leave the caller's fence intact until the outcome and notice commit.
	settled := *operation
	core.MoveMachineStep(&settled, core.MoveMachineEventFencedOutcomeSettled(terminalPhase))
	settled.UpdatedAt = now()
	notice := core.NoInPlaceMoveNotice
	if started {
		notice = interruptedSwitchNotice(terminalPhase)
	}
	if err := c.saveInPlaceMoveOutcome(&settled, notice); err != nil {
		return nil, err
	}
	*operation = settled
	var message string
	switch {
	case terminalPhase == core.MovePhaseCancelled && started:
		message = "in-place Move was cancelled after switching to destination profile; destination retained"
	case terminalPhase == core.MovePhaseCancelled:
		message = "in-place Move was cancelled; dispatch hold released"
	case started:
		message = "in-place Move failed after switching to destination profile; destination retained"
	default:
		message = "in-place Move failed; dispatch hold released"
	}
	return InPlaceMoveReconciliationResolved{Message: message}, nil
}
