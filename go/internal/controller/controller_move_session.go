// Port of mj-controller/src/controller/move_session.rs.

// One recoverable stop/restore operation, independent of its initiating viewer.

package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// Stop any surviving or sealed retained source worker. A person's cancel,
// daemon shutdown and the cleanup bound each end a command.
func stopRetainedSourceWorker(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) error {
	plan, err := targets.StopWorkerPlan(backend, sessionID, "stop retained Move source worker before retry")
	if err == nil {
		_, err = plan.Execute(core.NewCleanupTimeout(executor, moveSourceCleanupTimeout), workerstaging.ControlWorker{})
	}
	if err != nil {
		return fmt.Errorf("stop retained worker before retry: %w", err)
	}
	return nil
}

// The bound each retained-source stop and cleanup command had when these
// paths ran on their own 15-second executors (before #1678).
const moveSourceCleanupTimeout time.Duration = 15 * time.Second

// Completes once the operation is cancelled or the daemon stops it. The
// executor exposes both as flags set without a wake, so a short poll bounds
// how long an unbounded wait outlives them.
//
// Rust's future is dropped by its caller to stop waiting; the Go caller
// ends ctx instead, and the wait returns without the interruption having
// happened.
func moveSessionUntilInterrupted(ctx context.Context, executor core.CommandExecutor) {
	for !(executor.CancellationRequested() || executor.ShutdownInterrupted()) {
		if sleepWithContext(ctx, 100*time.Millisecond) != nil {
			return
		}
	}
}

// Wait out a committed in-place reload until the worker starts the
// replacement harness or reports a typed failure.
//
// The worker owns the outcome; the daemon sets no deadline of its own. It
// yields upgrade admission while it waits, so a handoff cancels this and the
// next daemon resumes the wait from the durable hold.
func waitForCommittedInPlaceReload(ctx context.Context, conn *sessionruntime.StandaloneSession, operationID string, executor core.CommandExecutor) (core.RelayOperationalState, error) {
	committed := func(status *core.RelayOperationalState) bool {
		hold := status.InPlaceMoveHold
		return hold != nil && hold.OperationID == operationID &&
			hold.ReloadPhase != nil && hold.ReloadPhase.Phase == core.InPlaceReloadPhaseCommitted
	}
	status, err := conn.Client.Status(ctx)
	if err != nil {
		return core.RelayOperationalState{}, err
	}
	if !committed(&status) {
		return status, nil
	}
	if err := executor.BeginResumableWork(); err != nil {
		return core.RelayOperationalState{}, err
	}
	waited := func() error {
		for committed(&status) {
			if executor.CancellationRequested() {
				return core.OperationCancelled("in-place Move cancelled while its committed reload starts")
			}
			if executor.ShutdownInterrupted() {
				return errors.New("in-place Move interrupted by daemon shutdown while its committed reload starts")
			}
			// The poll and the status request both end at once when the Move
			// is cancelled or the daemon stops it.
			interrupted, stopWatching := executeMoveInterruptedChannel(ctx, executor)
			next, completed, err := sessionruntime.CallUntil(ctx, conn.Client, interrupted,
				func(ctx context.Context, client *sessionruntime.RelayClient) (core.RelayOperationalState, error) {
					if err := sleepWithContext(ctx, 500*time.Millisecond); err != nil {
						return core.RelayOperationalState{}, err
					}
					return client.Status(ctx)
				})
			stopWatching()
			if err != nil {
				return err
			}
			if !completed {
				return errors.New("in-place Move interrupted while its committed reload starts")
			}
			status = next
		}
		return nil
	}()
	resumed := executor.EndResumableWork("in-place Move committed reload")
	if waited != nil {
		return core.RelayOperationalState{}, waited
	}
	if resumed != nil {
		return core.RelayOperationalState{}, resumed
	}
	return status, nil
}

type inPlaceReloadProgress int

const (
	inPlaceReloadProgressBeforeCommit inPlaceReloadProgress = iota
	inPlaceReloadProgressUnknown
	inPlaceReloadProgressStarted
	inPlaceReloadProgressFailedAfterCommit
)

func IsUnsealedCancelledMove(operation *core.MoveOperation) bool {
	return operation.Phase == core.MovePhaseCancelled &&
		!operation.IsResolved() &&
		!operation.QueueAdmissionStarted &&
		operation.RecoverySession == nil
}

// closeRefusedByUnsealedMove is whether a close of the Move's session is
// certain to be refused with LifecycleFailureReasonUnsealedMoveSource: the
// Move was cancelled across targets before it sealed a checkpoint. An
// archive written before sealing cannot authorize teardown, because even a
// Closed source might contain work newer than its checkpoint. An in-place
// Move is reconciled with its worker instead, so its outcome is not known
// without asking. SettleSupersededMoveForClose refuses by this predicate and
// the suspend preflight reports it.
func closeRefusedByUnsealedMove(operation *core.MoveOperation) bool {
	return IsUnsealedCancelledMove(operation) && !operation.InPlace
}

//sumtype:decl
type InPlaceMoveReconciliation interface{ isInPlaceMoveReconciliation() }

type InPlaceMoveReconciliationResolved struct {
	Message string
}

// The worker committed the reload, then its replacement harness failed to
// start. The session is settled on the destination in `Error`.
type InPlaceMoveReconciliationFailedAfterCommit struct {
	Message string
}

type InPlaceMoveReconciliationNeedsRepair struct {
	Value sessiontypes.LifecycleFailureReason
}

func (InPlaceMoveReconciliationResolved) isInPlaceMoveReconciliation()          {}
func (InPlaceMoveReconciliationFailedAfterCommit) isInPlaceMoveReconciliation() {}
func (InPlaceMoveReconciliationNeedsRepair) isInPlaceMoveReconciliation()       {}

type committedReloadFailure struct {
	message string
	aws     core.WorkerAWS
}

// Static Move safety refusals that may be written to the worker's quota journal.
const QuotaMoveSafetyRefusal = "quota_move_safety"

//sumtype:decl
type subagentMutationDrain interface{ isSubagentMutationDrain() }

type subagentMutationDrainDrained struct{}

type subagentMutationDrainUnsupportedWorkerProtocol struct {
	value uint32
}

func (subagentMutationDrainDrained) isSubagentMutationDrain()                   {}
func (subagentMutationDrainUnsupportedWorkerProtocol) isSubagentMutationDrain() {}

func moveCaptureAuthorization(operation *core.MoveOperation) core.CaptureAuthorization {
	return core.MoveMachineCaptureAuthorization(operation, nil)
}

// Preserve a restored destination's readiness when close replaces Running
// with Closing. The caller saves this intent and the session in one transaction.
func MoveDestinationBeforeClose(session *core.SessionRecord) (core.MoveOperation, bool, error) {
	if session.State != core.SessionStateRunning {
		return core.MoveOperation{}, false, nil
	}
	operation, err := store.LoadMoveOperation(session.ID)
	if err != nil {
		return core.MoveOperation{}, false, err
	}
	if operation == nil {
		return core.MoveOperation{}, false, nil
	}
	if operation.Phase != core.MovePhaseCancelled ||
		operation.IsResolved() ||
		operation.QueueAdmissionStarted ||
		operation.RecoverySession == nil {
		return core.MoveOperation{}, false, nil
	}
	core.MoveMachineStep(operation, core.MoveMachineEventDestinationIdentified(session))
	operation.UpdatedAt = now()
	return *operation, true, nil
}

func RestoreMoveQueueHold(operation *core.MoveOperation) {
	sessionruntime.SetMoveQueueHold(
		operation.Selection.SessionID,
		operation.QueueAdmissionIncomplete(),
	)
}

// Whether a refused `HoldInPlaceMoveDispatch` proves the worker holds no
// dispatch for this operation.
//
// Only the typed pre-commit refusals do. `Internal` is raised after
// `atomic_write_with_parent` renamed the snapshot, a transport failure can
// lose the reply to a committed hold, and a timeout cannot tell the two
// apart, so those keep the durable fence and let the same operation retry.
func holdRPCErrorProvesNotHeld(errorArg error) bool {
	var rejected *sessionruntime.RelayRejected
	if !errors.As(errorArg, &rejected) {
		return false
	}
	switch rejected.Err.Code {
	case core.RelayErrorCodeInvalidRequest,
		core.RelayErrorCodeInvalidState,
		core.RelayErrorCodeIncompatibleProtocol:
		return true
	default:
		return false
	}
}

// Reopen the worker's sub-agent queue after a Move. An older worker started
// without the queue answers `InvalidRequest`; it has no gate to reopen, so
// that answer means the repair is already complete.
func reopenSubagentAdmissionToleratingLegacy(ctx context.Context, conn *sessionruntime.StandaloneSession) error {
	err := conn.SetSubagentAdmission(ctx, true)
	var rejected *sessionruntime.RelayRejected
	if errors.As(err, &rejected) && rejected.Err.Code == core.RelayErrorCodeInvalidRequest {
		return nil
	}
	return err
}

// Whether the persisted record shows a source that has finished stopping with
// a verified checkpoint to restore.
//
// Only `Stopped` proves the source stop finished. Resume also admits recovery
// states, but those do not establish that the source is already stopped.
func sourceStoppedWithVerifiedCheckpoint(record *core.SessionRecord) bool {
	return record.State == core.SessionStateStopped && record.Checkpoint != nil
}

// The recovery guidance for a failed Move whose source is already stopped with
// a verified checkpoint.
//
// Resume restores the retained checkpoint on the destination profile and
// target the Move selected.
func stoppedSourceRecovery(sessionID string, destinationProfile *string, destinationTarget *string) l10n.Message {
	flag := func(name string, value *string) string {
		if value == nil || *value == "" {
			return ""
		}
		return fmt.Sprintf(" --%s %s", name, *value)
	}
	arguments := fmt.Sprintf("resume --session %s%s%s --queue start",
		sessionID,
		flag("profile", destinationProfile),
		flag("target", destinationTarget),
	)
	return l10n.Msg("Source is stopped with a verified checkpoint. Bring it back with `%s`.", core.MjCommand(arguments))
}

// reportFailedMove leads with the refusal when present. Keep the recovery
// guidance separate for MoveOutcome.Recovery because the quota notice
// publishes only refusals coded safe for the journal. Only the initial
// publication knows the phase where the Move stopped.
func reportFailedMove(operation *core.MoveOperation, state *core.StateState, hasGeneration bool, phase *l10n.Message, cancelled bool) (published, recovery l10n.Message) {
	var guidance l10n.Message
	if refusal := operation.Refusal; refusal != nil && refusal.IsRecovery {
		recovery = refusal.Sentence
		guidance = recovery
	} else {
		recovery = reportFailedMoveRecovery(operation, state, hasGeneration)
		guidance = recovery
		if refusal != nil {
			guidance = l10n.Msg("%s %s", refusal.Sentence, recovery)
		}
	}
	return failedMoveMessage(phase, cancelled, guidance, operation.OperationID), recovery
}

// The recovery guidance a failed or cancelled Move shows, from its persisted
// state.
//
// Report the checkpoint and source owned by this Move.
func reportFailedMoveRecovery(operation *core.MoveOperation, state *core.StateState, hasGeneration bool) l10n.Message {
	record := state.Sessions.GetShared(operation.Selection.SessionID)
	if destination := operation.PreparedDestination; destination != nil {
		if _, pending := destination.State.(core.PreparedDestinationStateCleanupPending); pending {
			if id, ok := destination.InstanceID(); ok {
				return l10n.Msg("Source and recovery data retained. Automatic EC2 cleanup is pending for %s; charges may continue until termination is confirmed.", id)
			}
			return l10n.Msg("Source and recovery data retained. Automatic EC2 cleanup is pending for the recorded launch token; charges may continue until termination is confirmed.")
		}
	}
	if operation.PreparedDestination != nil && record != nil &&
		(record.State == core.SessionStateRunning || record.State == core.SessionStateDisconnected) &&
		reflect.DeepEqual(record.Target, operation.SourceTarget) {
		return l10n.Msg("Source retained and still running. EC2 destination cleaned up; prepare Move again when ready.")
	}
	if operation.QueueAdmissionStarted {
		return l10n.Msg("Destination is live; retry queue admission on this same destination. Already accepted work may have effects.")
	}
	sourceLive := record != nil &&
		(record.State == core.SessionStateRunning || record.State == core.SessionStateDisconnected)
	if operation.HoldsSourceEnvironment() && !operation.CheckpointRetained() && !hasGeneration {
		return reportMissingMoveCheckpoint(operation)
	}
	if operation.InPlace && record != nil && record.Target != nil {
		switch {
		case sourceLive:
			return l10n.Msg("Source retained and still running. Retry Move when ready.")
		case record.State == core.SessionStateParked:
			return l10n.Msg("The sub-agent is still parked on its previous profile. Retry Move when ready.")
		case operation.AwaitsWorkerReload():
			return l10n.Msg("Environment retained. Retry Move on the same target; the checkout will not be recreated.")
		}
		return l10n.Msg("Environment retained. Resume the session before moving it again.")
	}
	if record != nil && sourceStoppedWithVerifiedCheckpoint(record) {
		return stoppedSourceRecovery(
			operation.Selection.SessionID,
			operation.Selection.ProfileID,
			operation.Selection.TargetTemplateID,
		)
	}
	return l10n.Msg("Source or partial destination is retained. Retry move after resolving the reported error.")
}

// Keep the translation of older stored Move guidance that named the checkout.
var _ = l10n.Msg("The Move's checkpoint archive is missing, so the Move cannot be retried and Resume cannot restore the session. The environment and checkout in %s are retained; copy out anything you need, then destroy the session.", "")

// Destroy removes the entire managed worktree, even if the session ran
// below its root. A bundle workspace has no checkout path in the record.
func retainedMoveCheckoutRoot(operation *core.MoveOperation) string {
	if operation.RecoverySession == nil {
		return ""
	}
	checkout := operation.RecoverySession.RecordCheckout()
	if worktree := checkout.ManagedWorktree(); worktree != nil {
		return worktree.WorktreeRoot
	}
	path, _ := checkout.ProjectDirectory()
	return path
}

// Log the location when publishing recovery guidance or refusing a retry.
// An earlier daemon may already have cleared the archive without logging it.
func reportMissingMoveCheckpoint(operation *core.MoveOperation) l10n.Message {
	if root := retainedMoveCheckoutRoot(operation); root != "" {
		slog.Warn("Move cannot be restored; copy out any needed files before destroying the session",
			"session_id", operation.Selection.SessionID, "reference", operation.OperationID, "checkout", root)
		return l10n.Msg("The Move's checkpoint archive is missing, so the Move cannot be retried and Resume cannot restore the session. The environment and checkout are retained. Check the daemon log for the checkout location and copy out anything you need before destroying the session.")
	}
	return l10n.Msg("The Move's checkpoint archive is missing, so the Move cannot be retried and Resume cannot restore the session. The environment and checkout are retained; copy out anything you need, then destroy the session.")
}

// The published message of a Move that did not finish, in pieces. `phase` is
// where it stopped, when that is known.
func failedMoveMessage(phase *l10n.Message, cancelled bool, recovery l10n.Message, operationID string) l10n.Message {
	prefix := core.SessionFailureMove.PrefixWords()
	switch {
	case phase != nil && cancelled:
		return l10n.Msg("%s while %s (cancelled). %s The daemon log records the reason under reference %s", prefix, *phase, recovery, operationID)
	case phase != nil:
		return l10n.Msg("%s while %s. %s The daemon log records the reason under reference %s", prefix, *phase, recovery, operationID)
	case cancelled:
		return l10n.Msg("%s (cancelled). %s The daemon log records the reason under reference %s", prefix, recovery, operationID)
	default:
		return l10n.Msg("%s. %s The daemon log records the reason under reference %s", prefix, recovery, operationID)
	}
}

// Drop every archive reference whose file is gone from this Move record, and
// say whether anything changed.
//
// A Move that took a handoff restores only from it: its `checkpoint` is the
// source's older full checkpoint, and restoring that would silently lose the
// conversation since. So a missing handoff drops both references, and the
// record then says plainly that nothing is retained to restore.
func forgetMissingMoveArchives(operation *core.MoveOperation) bool {
	missing := func(checkpoint *core.CheckpointMetadata) bool {
		if checkpoint == nil {
			return false
		}
		_, err := os.Lstat(checkpoint.ArchivePath)
		return err != nil && errors.Is(err, fs.ErrNotExist)
	}
	if !missing(operation.Checkpoint) {
		return false
	}
	lost := operation.Checkpoint
	operation.Checkpoint = nil
	slog.Warn("a Move's checkpoint archive is missing; recording that the Move cannot restore it",
		"session_id", operation.Selection.SessionID,
		"reference", operation.OperationID,
		"path", lost.ArchivePath)
	return true
}

// Release the restore archives of a Move that ended without ever sealing its
// source, once that source is live again.
//
// The Move recorded its handoff before asking the worker to seal. When the
// seal then failed or was refused, the source went on running and journalling,
// so the archive no longer describes it. Keeping the reference would make the
// next Move a "retry" of that archive. The Move writes `recovery_session`
// only once the source is sealed, so its absence marks a Move that never got
// that far. A source that is not live is another case: it was sealed or
// stopped, and the archive is what its retry restores.
//
// Returns `None` when nothing changed. Otherwise the Move-owned handoff files
// to delete once the record is saved. The Move's `checkpoint` belongs to the
// session record and is only dropped from the Move.
func forgetUnsealedMoveArchives(operation *core.MoveOperation, sourceLive bool) ([]string, bool) {
	if !sourceLive ||
		!(operation.Phase == core.MovePhaseFailed || operation.Phase == core.MovePhaseCancelled) ||
		operation.IsResolved() ||
		operation.QueueAdmissionStarted ||
		operation.RecoverySession != nil ||
		(operation.Checkpoint == nil && operation.SourceSnapshot == nil) {
		return nil, false
	}
	slog.Info("a Move ended before sealing its source, which is running again; releasing its stale restore archive",
		"session_id", operation.Selection.SessionID,
		"reference", operation.OperationID)
	operation.Checkpoint = nil
	operation.SourceSnapshot = nil
	return []string{}, true
}

// Drop, at daemon startup, the sealed source that releases up to 3.5.0
// recorded for the in-place Move of a parked sub-agent. That Move has no
// archive, so the record made every retry and Resume refuse. The published
// guidance of a finished Move told the person to destroy the session. A row
// with an archive is older: its source really was sealed, and the record is
// what keeps forgetUnsealedMoveArchives from releasing that archive.
//
// Releases up to 3.15.0 also left queue admission open when a reload failed
// after the hold was released, which blocked the Resume that repairs the
// session. Settle those rows as that failure settles now. While the session is
// live, its worker can still finish the queue, so the retry stays offered.
func releaseInPlaceMoveSources(state *core.StateState, operations []core.MoveOperation) error {
	for i := range operations {
		operation := &operations[i]
		record := state.Sessions.GetShared(operation.Selection.SessionID)
		workerLive := record != nil && (record.State == core.SessionStateRunning || record.State == core.SessionStateDisconnected)
		if operation.InPlace && operation.Phase == core.MovePhaseFailed && !operation.InPlaceState.IsFenced() &&
			operation.QueueAdmissionIncomplete() && !operation.CheckpointRetained() && !workerLive {
			operation.RecoverySession = nil
			core.MoveMachineStep(operation, core.MoveMachineEvent{Kind: core.MoveMachineEventKindReloadFailedAfterCommit})
			notice := core.NoInPlaceMoveNotice
			if record != nil && record.LastProfile == moveDestinationProfile(operation) {
				notice = core.InPlaceMoveReloadFailed
			}
			if err := recordFinishedMoveRecovery(state, operation, notice); err != nil {
				return err
			}
			continue
		}
		if !operation.InPlace || operation.RecoverySession == nil || operation.IsResolved() ||
			operation.CheckpointRetained() {
			continue
		}
		operation.RecoverySession = nil
		if err := RecordFinishedMoveRecovery(state, operation); err != nil {
			return err
		}
	}
	return nil
}

// Record, at daemon startup, every Move whose archive is missing. An active
// Move is then recovered from the corrected record; a finished one gets its
// published guidance rewritten from it, since nothing else publishes it again.
func recordMissingMoveArchives(state *core.StateState, operations []core.MoveOperation) error {
	for i := range operations {
		operation := operations[i]
		if !operation.RetainsCheckpoint() || !forgetMissingMoveArchives(&operation) {
			continue
		}
		record := state.Sessions.GetShared(operation.Selection.SessionID)
		if operation.IsActive() || record == nil || record.FailureKind() != core.SessionFailureMove {
			if err := store.SaveMoveOperation(&operation); err != nil {
				return err
			}
			continue
		}
		if err := RecordFinishedMoveRecovery(state, &operation); err != nil {
			return err
		}
	}
	return nil
}

// Settle a finished Move after a durable background cleanup, and refresh the
// recovery guidance the cleanup changes.
func RecordFinishedMoveRecovery(state *core.StateState, operation *core.MoveOperation) error {
	return recordFinishedMoveRecovery(state, operation, core.NoInPlaceMoveNotice)
}

func recordFinishedMoveRecovery(state *core.StateState, operation *core.MoveOperation, notice core.InPlaceMoveNotice) error {
	record := state.Sessions.GetShared(operation.Selection.SessionID)
	operation.UpdatedAt = now()
	generation, err := store.LoadSuspendGeneration(operation.Selection.SessionID)
	if err != nil {
		return err
	}
	if record != nil && core.CancelledMoveLeftSourceIntact(operation, record.State, generation != nil) {
		operation.QueueAdmissionFinished = true
	}
	if !operation.IsActive() &&
		record != nil && record.FailureKind() == core.SessionFailureMove {
		message, _ := reportFailedMove(operation, state, generation != nil, nil, operation.Phase == core.MovePhaseCancelled)
		published := core.SessionRecord{}
		published.SetLastFailureWords(core.SessionFailureMove, message)
		_, err = store.SaveMoveOutcome(operation, published.LastError, published.LastFailureFact(), false, notice)
		return err
	}
	return store.SaveMoveOperationWithNotice(operation, notice)
}

func moveCheckpointRetained(operation *core.MoveOperation) (bool, error) {
	if operation.CheckpointRetained() {
		return true, nil
	}
	generation, err := store.LoadSuspendGeneration(operation.Selection.SessionID)
	if err != nil {
		return false, err
	}
	return generation != nil, nil
}

func retainedMoveSnapshotIsMissing(operation *core.MoveOperation, config *core.Config, executor core.CommandExecutor) (bool, error) {
	if !core.FailedMoveHasOnlyItsSource(operation) {
		return false, nil
	}
	snapshot := operation.SourceSnapshot
	if snapshot == nil {
		return false, nil
	}
	source := operation.RecoverySession
	if source == nil {
		panic("retained source")
	}
	if source.Target == nil {
		return false, errors.New("Move source has no target")
	}
	target := source.Target
	if _, local := target.(core.TargetLocatorLocalBare); local {
		_, err := os.Stat(snapshot.ArchivePath)
		switch {
		case err == nil:
			return false, nil
		case errors.Is(err, fs.ErrNotExist):
			return true, nil
		}
		return false, fmt.Errorf("check the retained Move snapshot: %w", err)
	}
	backend, err := targets.BackendLocator(target, source, config)
	if err != nil {
		return false, err
	}
	// The marker comes from the target shell; a transport or engine
	// failure cannot be interpreted as proof that an archive is gone.
	command, err := core.CommandOnLocator(
		core.SshTrafficClassControl,
		&backend,
		source.ID,
		[]string{
			"sh",
			"-c",
			"if [ -f \"$1\" ]; then printf 'present\\n'; else printf 'missing\\n'; fi",
			"mj-move-snapshot",
			snapshot.ArchivePath,
		},
		"check the retained Move snapshot",
	)
	if err != nil {
		return false, err
	}
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	if output.Status == 0 {
		switch string(output.Stdout) {
		case "present\n":
			return false, nil
		case "missing\n":
			return true, nil
		}
	}
	return false, fmt.Errorf("could not check the retained Move snapshot: %s", strings.TrimSpace(core.LossyUTF8(output.Stderr)))
}

// Why a retried sealed Move's selection is refused: each part that differs
// from the selection the Move was sealed with, and what to send to match it.
func sealedSelectionDifference(retained *core.MoveSelection, requested *core.MoveSelection) string {
	var parts []string
	sameOption := func(left *string, right *string) bool {
		if left == nil || right == nil {
			return left == nil && right == nil
		}
		return *left == *right
	}
	for _, field := range []struct {
		name      string
		flag      string
		retained  *string
		requested *string
	}{
		{"profile", "--profile", retained.ProfileID, requested.ProfileID},
		{"target", "--target", retained.TargetTemplateID, requested.TargetTemplateID},
	} {
		if !sameOption(field.retained, field.requested) {
			value := ""
			if field.retained != nil {
				value = *field.retained
			}
			parts = append(parts, fmt.Sprintf("%s (sealed with %s; pass %s %s)", field.name, value, field.flag, value))
		}
	}
	if !stringSlicesEqual(retained.SkipKeepPaths, requested.SkipKeepPaths) {
		if len(retained.SkipKeepPaths) == 0 {
			parts = append(parts, "skipped .mj/keep/ paths (the Move was sealed skipping none)")
		} else {
			parts = append(parts, fmt.Sprintf("skipped .mj/keep/ paths (the Move was sealed skipping exactly %s)",
				strings.Join(retained.SkipKeepPaths, ", ")))
		}
	}
	if !moveOptionalMountsEqual(retained.AdditionalMounts, requested.AdditionalMounts) {
		parts = append(parts, "attached directories (send the ones the Move was sealed with)")
	}
	if !reflect.DeepEqual(retained.ResourceAllocation, requested.ResourceAllocation) ||
		retained.ClearResourceAllocation != requested.ClearResourceAllocation {
		parts = append(parts, "resource allocation (send the one the Move was sealed with)")
	}
	if !prepareOptionalPolicyEqual(retained.Subagents, requested.Subagents) {
		parts = append(parts, "sub-agent policy (send the one the Move was sealed with)")
	}
	if !prepareChoiceEqual(retained.OracleChoice, requested.OracleChoice) {
		parts = append(parts, "oracle choice (send the one the Move was sealed with)")
	}
	if retained.SessionID != requested.SessionID || len(parts) == 0 {
		parts = append(parts, "the session")
	}
	return fmt.Sprintf("a sealed Move must be retried with the selection it was sealed with; this request differs in its %s",
		strings.Join(parts, "; "))
}

// Rust `Vec<_> ==`: a nil and an empty list are the same list.
func stringSlicesEqual(left []string, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

// Rust `Option<Vec<AdditionalMount>> ==`.
func moveOptionalMountsEqual(left *[]core.AdditionalMount, right *[]core.AdditionalMount) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if len(*left) != len(*right) {
		return false
	}
	for i := range *left {
		if (*left)[i] != (*right)[i] {
			return false
		}
	}
	return true
}

// A busy source leaves the quota assessment open. Before acceptance this
// is a preparation error. The lifecycle reports it as a deferred outcome.
var ErrQuotaMoveBusy = errors.New("waiting for active work before automatic Move")
var errQuotaMoveSuperseded = errors.New("quota Move assessment was superseded")

const QuotaMoveDeferred = "deferred"

// Bind automatic Move confirmation to the turn that stopped for quota.
func QuotaMoveFingerprint(sessionID string, harness core.HarnessKind, base string, operational *core.RelayOperationalState) (string, error) {
	var protocol uint32
	if operational.RelayProtocolVersion != nil {
		protocol = *operational.RelayProtocolVersion
	}
	if err := EnsureWorkerSupportsInPlaceMove(sessionID, harness, protocol, core.MovePurposeQuotaRetry); err != nil {
		return "", core.RefusalPrecondition(err.Error()).WithCode(QuotaMoveSafetyRefusal)
	}
	if !core.QuotaRecoveryIsCurrent(operational) {
		return "", errQuotaMoveSuperseded
	}
	if operational.QuotaMoveWorkInFlight() {
		return "", ErrQuotaMoveBusy
	}
	return digest([]any{
		base,
		operational.Continuation.UserCommandID,
		operational.Continuation.CompletedCommandID,
	})
}

// A login recovery Move carries the worker's own authentication retry to the
// new login, so it holds only while the worker still owes that retry for the
// turn the Move was prepared for.
var (
	ErrLoginRecoveryMoveSuperseded      = errors.New("login recovery Move was superseded: the worker no longer owes an authentication retry for the failed turn")
	ErrLoginRecoveryDestinationUnusable = errors.New("login recovery Move destination is unusable")
	ErrLoginRecoveryMoveBusy            = errors.New("automatic login recovery Move aborted because the session is working")
)

// checkLoginRecoveryMove compares the binding with what the worker publishes
// now. AuthenticationRetryIntent is the rejected login hash of the failed
// turn the worker still owes a retry for; the worker clears it when anything
// newer is accepted or started, so it alone proves the turn is still the last.
// TurnCompletion is that turn's completion identity, the ordinal the daemon
// recorded as binding.CompletedOrdinal.
func checkLoginRecoveryMove(binding *core.MoveLoginRecovery, operational *core.RelayOperationalState) error {
	if !binding.OwedBy(operational) {
		return ErrLoginRecoveryMoveSuperseded
	}
	return nil
}

// LoginRecoveryMoveFingerprint binds an automatic expired-login Move to the
// failed turn it recovers. A source that is not safe to move for this purpose
// (work in flight, a foreign checkpoint barrier, unknown native readiness or
// background inventory) is ErrLoginRecoveryMoveBusy: the same predicate the
// Move's execution applies and the failover reads from the view.
func LoginRecoveryMoveFingerprint(sessionID string, base string, binding *core.MoveLoginRecovery, harness core.HarnessKind, operational *core.RelayOperationalState) (string, error) {
	var protocol uint32
	if operational.RelayProtocolVersion != nil {
		protocol = *operational.RelayProtocolVersion
	}
	if err := EnsureWorkerSupportsInPlaceMove(sessionID, harness, protocol, core.MovePurposeLoginRecovery); err != nil {
		return "", core.RefusalPrecondition(err.Error()).WithCode(QuotaMoveSafetyRefusal)
	}
	if err := checkLoginRecoveryMove(binding, operational); err != nil {
		return "", err
	}
	if !operational.SafeToMove(harness, core.MovePurposeLoginRecovery) {
		return "", ErrLoginRecoveryMoveBusy
	}
	return digest([]any{base, binding})
}

func setChildQuotaMoveCommand(operation *core.MoveOperation, child bool, continuation core.QuotaMoveContinuation, ordinal *uint64, relayProtocolVersion *uint32) error {
	if child &&
		continuation == core.QuotaMoveContinuationPrompt &&
		relayProtocolVersion != nil && *relayProtocolVersion >= core.RelayHeldQuotaRetryProtocol &&
		operation.InPlaceContinuationCommandID == nil {
		if ordinal == nil {
			return errors.New("quota Move completed turn unavailable")
		}
		commandID := core.GeneratedPromptQuotaRetry.CommandID(*ordinal)
		operation.InPlaceContinuationCommandID = &commandID
	}
	return nil
}

// Hex SHA-256 of the JSON a value serializes to, as `serde_json::to_vec` writes it.
func digest(value any) (string, error) {
	encoded, err := core.SerdeJSON(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return core.LowerHex(sum[:]), nil
}

type movePhaseTimer struct {
	sessionID string
	phase     string
	started   time.Time
}

// Rust: `MovePhaseTimer::new`.
func newMovePhaseTimer(sessionID string, phase string) movePhaseTimer {
	return movePhaseTimer{sessionID: sessionID, phase: phase, started: time.Now()}
}

// Rust: `Drop::drop`.
func (m *movePhaseTimer) Drop() {
	slog.Info("move phase finished",
		"session_id", m.sessionID,
		"phase", m.phase,
		"elapsed_ms", uint64(time.Since(m.started).Milliseconds()))
}

// Confirmation is an inspector, not transport for attachment bytes: every
// surface that shows a move preparation sees a placeholder for each queued
// image. Replay always reads the verified archive after destination readiness.
func ReplaceQueuedImagesWithPlaceholders(queuedCommands []core.MaterializedQueuedPrompt) {
	for i := range queuedCommands {
		content := queuedCommands[i].Content
		for j := range content {
			// A block is a decoded object or, from a capture, still raw JSON.
			block, ok := content[j].(map[string]any)
			if raw, isRaw := content[j].(json.RawMessage); isRaw {
				ok = json.Unmarshal(raw, &block) == nil && block != nil
			}
			if !ok {
				continue
			}
			if kind, _ := block["type"].(string); kind != "image" {
				continue
			}
			raw, present := block["mimeType"]
			if !present {
				raw, present = block["mime_type"]
			}
			mime := "image"
			if text, isText := raw.(string); present && isText {
				mime = text
			}
			content[j] = map[string]any{"type": "text", "text": fmt.Sprintf("[Image attachment: %s]", mime)}
		}
	}
}

// CheckRecoveryLogin checks both the proposed and the staged login of a harness
// whose copies omit the refresh token (Claude, Codex ChatGPT).
// It guarantees the worker submits the retry with a distinct, unexpired stored
// login (expiresAtMs nil is an expiry the login does not name, which is
// allowed). Whether the provider accepts that login is the provider's answer:
// a refusal is a new failed turn, which the failover handles.
func CheckRecoveryLogin(storedAuth bool, fingerprint string, signedIn bool, rejected string, expiresAtMs *int64, nowMs int64) error {
	refuse := func(reason string) error {
		return core.RefusalPreconditionf("Cannot switch profiles automatically: %s", reason).
			WithCode(QuotaMoveSafetyRefusal)
	}
	if !storedAuth {
		return refuse("the profile does not sign in with its own login")
	}
	switch {
	case !signedIn:
		return refuse("the profile is not signed in with a login that can run the retry")
	case fingerprint == rejected:
		return refuse("the profile holds the refused login")
	case expiresAtMs != nil && *expiresAtMs <= nowMs:
		// The copy has no refresh token and nothing renews it before staging,
		// so an expired login cannot run the retry.
		return refuse("the profile's login has expired")
	}
	return nil
}
