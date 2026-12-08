// Port of mj-controller/src/controller/lifecycle.rs.

// Session close, force-stop, and permanent-destruction transitions.

package controller

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

type acceptedOrigins = map[string]core.AcceptedOrigin

type preflightCapture = struct {
	V0 *core.MoveKeep
	V1 *acceptedOrigins
}

// What destroying a session does with its managed worktree's git branch.
type BranchDisposition int

const (
	// Delete the branch with the rest of the session. Only for a branch
	// nobody has worked on, or when the user asks for it by name.
	BranchDispositionDelete BranchDisposition = iota
	// Leave the branch in the repository. The default for every destroy,
	// because the branch may hold work the user still wants.
	BranchDispositionKeep
	// Delete the branch only when every commit on it is reachable from some
	// other branch, local or remote-tracking, that is not a session branch.
	// Anything else keeps the branch, exactly as [`BranchDisposition::Keep`]
	// would. The archive job uses this so a branch whose work has landed
	// elsewhere does not pile up forever.
	BranchDispositionDeleteIfMerged
)

// What destroying a session does with its managed worktree's checkout.
type CheckoutDisposition int

const (
	// Remove the checkout whatever it holds. Every destroy a person asks for
	// takes this path, because the confirmation already covered the loss.
	CheckoutDispositionRemove CheckoutDisposition = iota
	// Leave the checkout, and its branch, in place when it has uncommitted
	// changes. Destruction Mjolnir decides on its own never discards work the
	// user has not seen.
	CheckoutDispositionKeepWhenDirty
)

// What a verified close does with the target the session was running in.
type SourceTargetDisposition int

const (
	// Verified checkpoint, sealed relay, then destroy the exact target.
	SourceTargetDispositionDestroy SourceTargetDisposition = iota
	// Verified checkpoint, sealed relay; keep the target and its worker
	// daemon alive for an in-place harness replacement.
	SourceTargetDispositionRetainForInPlaceSwap
)

// Work a close runs once the session is about to close: its checkpoint is
// verified and recorded, and its relay is not sealed yet. This is the
// close's point of no return. A daemon suspend commits its lifecycle here,
// so a cancel that arrives later is refused, and stops the session's
// sub-agents, so a close that fails at its checkpoint leaves them running.
// An explicit child close whose barrier cannot settle runs this before
// stopping its worker for checkpoint-only recovery.
// When this fails, the close does not proceed: the session returns to its
// previous state with its relay unsealed.
type BeforeClose = func(ctx context.Context) error

type finalCheckpointOutcome interface{ isFinalCheckpointOutcome() }

type finalCheckpointOutcomeCaptured struct {
	value finalCheckpoint
}

type finalCheckpointOutcomeLegacySealed struct {
	value bool
}

func (finalCheckpointOutcomeCaptured) isFinalCheckpointOutcome()     {}
func (finalCheckpointOutcomeLegacySealed) isFinalCheckpointOutcome() {}

type checkpointWorkerUpgradeFailure struct{}

// Rust: `Display::fmt`.
func (c *checkpointWorkerUpgradeFailure) Error() string {
	return "checkpoint worker upgrade failed"
}

// checkpointWorkerUpgradeContext is `error.context(CheckpointWorkerUpgradeFailure)`:
// the marker over the failure, which stays on the chain.
type checkpointWorkerUpgradeContext struct {
	source error
}

func (c *checkpointWorkerUpgradeContext) Error() string {
	return (&checkpointWorkerUpgradeFailure{}).Error() + ": " + c.source.Error()
}

func (c *checkpointWorkerUpgradeContext) Unwrap() []error {
	return []error{&checkpointWorkerUpgradeFailure{}, c.source}
}

func checkpointWorkerUpgradeError(errorArg error, checkpointing bool) error {
	if checkpointing {
		return core.RefusalPrecondition(
			"Cannot save a checkpoint because the worker could not be upgraded for live sync. Retry suspend with --without-checkpoint.",
		).Wrap(&checkpointWorkerUpgradeContext{source: errorArg})
	}
	return errorArg
}

// hasLifecycleFailureReason is Rust's
// `error.downcast_ref::<LifecycleFailureReason>() == Some(&reason)`.
func hasLifecycleFailureReason(errorArg error, reason sessiontypes.LifecycleFailureReason) bool {
	var found sessiontypes.LifecycleFailureReason
	return errors.As(errorArg, &found) && found == reason
}

// The first result is the failure to continue with and the third is the
// failure of the classification itself; exactly one of them is set.
func classifyPostStopError(errorArg error, shutdownOrCancelled bool, quotaUnrequested bool, probe func() (core.WorkerRunMode, bool, error)) (error, core.PostStopErrorDecision, error) {
	pending := hasLifecycleFailureReason(errorArg, sessiontypes.LifecycleFailureReasonSuspendPending)
	var upgradeMarker *checkpointWorkerUpgradeFailure
	upgrade := errors.As(errorArg, &upgradeMarker)
	deferred := CheckpointWasDeferred(errorArg)
	if core.PostStopError(
		shutdownOrCancelled,
		pending,
		upgrade,
		deferred,
		quotaUnrequested,
		core.PostStopWorkerModeUnchecked,
	) == core.PostStopErrorDecisionReturnError {
		return nil, 0, errorArg
	}
	var mode core.PostStopWorkerMode
	var probeError error
	worker, present, err := probe()
	switch {
	case err != nil:
		mode, probeError = core.PostStopWorkerModeProbeFailed, err
	case !present:
		mode = core.PostStopWorkerModeAbsent
	case worker == core.WorkerRunModeCheckpointOnly:
		mode = core.PostStopWorkerModeCheckpointOnly
	default:
		mode = core.PostStopWorkerModeHarness
	}
	decision := core.PostStopError(
		shutdownOrCancelled,
		pending,
		upgrade,
		deferred,
		quotaUnrequested,
		mode,
	)
	if decision == core.PostStopErrorDecisionProbeFailed {
		return nil, 0, fmt.Errorf("could not establish worker liveness after failed suspend stop: %s: %w", alternateErrorText(probeError), errorArg)
	}
	return errorArg, decision, nil
}

type finalCheckpoint struct {
	generation    int64
	syncExclusion core.ProjectMemorySyncGuard
}

func readCloseRecoveryRelay(ctx context.Context, manager *sessionruntime.SessionManagerControl, admission *core.SessionAdmission, sessionID string, phase *string) (controllerRelayLease, core.RelayExecutionState, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs read_close_recovery_relay")
}

func (c *Controller) prepareCheckpointStop(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, originDelta *originDeltaSuspend, previous *core.SessionRecord, heldRelay controllerRelayLease, hasBeforeClose bool, harnessFailure *core.WorkerHarnessStartupFailure, owningSuspend bool, mirrorSuspend bool, exclusivity latchExclusivity, relaySealed *bool) (bool, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::prepare_checkpoint_stop")
}

func (c *Controller) rollbackFinalCapture(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, attempt *originDeltaSuspend, previous *core.SessionRecord, heldRelay controllerRelayLease, errorArg error) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::rollback_final_capture")
}

func (c *Controller) takeFinalCheckpoint(ctx context.Context, admission *core.SessionAdmission, sessionID string, operation string, repositories *[]core.SyncRepository, historyOnly bool, consent *core.SuspendConsent, moveKeep *core.MoveKeep, acceptedOrigins map[string]core.AcceptedOrigin, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, originDelta *originDeltaSuspend, previous *core.SessionRecord, heldRelay controllerRelayLease, beforeClose BeforeClose, harnessFailure *core.WorkerHarnessStartupFailure, owningSuspend bool, exclusivity latchExclusivity, relaySealed *bool) (finalCheckpointOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::take_final_checkpoint")
}

// Whether an interrupted suspend of this session is an accepted
// origin-delta suspend. Its worker owns the durable stop request, and the
// wait for its processes can last indefinitely, so startup recovery of
// it must not hold daemon handoff admission.
func (c *Controller) SuspendWaitIsWorkerOwned(sessionID string) bool {
	backend, _, err := c.workerPlacement(context.Background(), sessionID)
	if err != nil {
		return false
	}
	if backend.Kind == core.TargetsTargetLocatorLocalBare {
		attempt, err := originDeltaSuspendLoad(c, sessionID, core.ProcessExecutor{})
		return err == nil && attempt.accepted()
	}
	// Remote and container suspend waits are resumable from durable
	// Closing state and must never block daemon startup or hold handoff
	// admission on synchronous SSH/container I/O.
	checkout, err := c.State.Checkout(sessionID)
	if err != nil {
		return false
	}
	switch checkout := checkout.(type) {
	case core.CheckoutManagedWorktree:
		return checkout.Worktree.UsesOriginDeltaSuspend()
	case core.CheckoutManagedWorkspace, core.CheckoutAttached:
		owns, known := c.State.OwnsEnvironment(sessionID)
		return known && owns
	}
	return false
}

func (c *Controller) explicitSuspendExportPolicyWithExecutor(sessionID string, executor core.CommandExecutor) (checkpointExportPolicy, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::explicit_suspend_export_policy_with_executor")
}

// Preflight and remediation must inspect the same repository set.
func (c *Controller) suspendRepositorySpecs(sessionID string, executor core.CommandExecutor) ([]core.WorkerPreflightRepo, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_repository_specs")
}

func (c *Controller) ResolveSuspendBlockers(sessionID string, executor core.CommandExecutor) (core.ResolveSuspendBlockersResponse, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::resolve_suspend_blockers")
}

func (c *Controller) SuspendPreflight(sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool, executor core.CommandExecutor) (core.SuspendPreflight, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_preflight")
}

func (c *Controller) checkpointPreflight(sessionID string, dryRun bool, withoutCheckpoint bool, historyOnly bool, capture preflightCapture, executor core.CommandExecutor) (core.SuspendPreflight, []struct {
	V0 string
	V1 uint64
}, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::checkpoint_preflight")
}

func (c *Controller) PreflightOriginDeltaSuspension(sessionID string, consent *core.SuspendConsent, executor core.CommandExecutor) (map[string]core.AcceptedOrigin, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::preflight_origin_delta_suspension")
}

func (c *Controller) checkOriginDeltaPreflight(sessionID string, consent *core.SuspendConsent, moveKeep *core.MoveKeep, acceptedOrigins *map[string]core.AcceptedOrigin, executor core.CommandExecutor) (map[string]core.AcceptedOrigin, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::check_origin_delta_preflight")
}

func (c *Controller) RecordOriginDeltaSuspendAcceptance(sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::record_origin_delta_suspend_acceptance")
}

func (c *Controller) ClearOriginDeltaSuspendAcceptance(sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::clear_origin_delta_suspend_acceptance")
}

// Checkpoint, ask the harness to close, and only then tear down the exact
// provisioned target. Checkpoint failure is deliberately non-destructive,
// except when the checkpoint's worker restart left no live worker: that
// records `Error` and keeps the target for a later resume or forced close.
func (c *Controller) SuspendSession(ctx context.Context, admission *core.SessionAdmission, sessionID string) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_session")
}

func (c *Controller) SuspendSessionControlled(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_session_controlled")
}

func (c *Controller) ensureSuspendTargetRunning(admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::ensure_suspend_target_running")
}

// Rust: `Controller::record_suspend_cancellation`.
func controllerRecordSuspendCancellation(attempt *originDeltaSuspend, executor core.CommandExecutor) (string, error) {
	reason, present, err := attempt.restartReason(executor)
	if err != nil {
		return "", err
	}
	if present {
		return reason, nil
	}
	text := "suspend was cancelled"
	if attempt.alreadyQuiescent() {
		text = "operation cancelled before parked capture"
	}
	if err := attempt.recordRestart(errors.New(text), executor); err != nil {
		return "", err
	}
	return text, nil
}

// Return whether the session's target worker is confirmed dead.
func (c *Controller) SuspendWorkerConfirmedDead(sessionID string, executor core.CommandExecutor) (bool, error) {
	backend, workerRoot, err := c.workerPlacement(context.Background(), sessionID)
	if err != nil {
		return false, err
	}
	liveness, err := workerstaging.ProbeWorkerLiveness(executor, &backend, sessionID, workerRoot)
	if err != nil {
		return false, err
	}
	return liveness.Status == 0 && strings.TrimSpace(core.LossyUTF8(liveness.Stdout)) == "dead", nil
}

func (c *Controller) SuspendSessionManagedControlled(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_session_managed_controlled")
}

func (c *Controller) SuspendSessionManagedControlledReserved(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement, heldReservation *SuspendRelayReservation) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_session_managed_controlled_reserved")
}

func (c *Controller) suspendSessionForMove(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, operation *core.MoveOperation, preparation *core.MovePreparation, disposition SourceTargetDisposition, sourceRelay MoveSourceRelay) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_session_for_move")
}

func (c *Controller) suspendSessionControlledWithManager(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, moveIntent *struct {
	V0 *core.MoveOperation
	V1 *core.MovePreparation
}, disposition SourceTargetDisposition, checkpointExportPolicy checkpointExportPolicy, consent *core.SuspendConsent, beforeClose BeforeClose, heldRelay controllerRelayLease, exclusivity latchExclusivity, harnessFailure *core.WorkerHarnessStartupFailure, settlement SuspendSettlement) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_session_controlled_with_manager")
}

// Stop the quiescent worker and record the session `Parked`. Admission
// is yielded around the stop, which can wait on a hung target, so a
// handoff does not wait for it; the readmission is required before the
// intent is retired or `Parked` is persisted, so a retired owner never
// writes after the handoff closed admission.
func (c *Controller) parkQuiescentSession(sessionID string, executor core.CommandExecutor, cleanup core.CommandExecutor, errorArg error) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::park_quiescent_session")
}

// Remove the stop's records from the target. The session's state is
// already persisted, and the remote removal can stall, so admission is
// yielded around it. A handoff that closed admission meanwhile leaves the
// next daemon to clear them; that is not a failure of this rollback.
// Rust: `Controller::clear_suspend_records`.
func controllerClearSuspendRecords(attempt *originDeltaSuspend, executor core.CommandExecutor, cleanup core.CommandExecutor) error {
	if err := executor.BeginResumableWork(); err != nil {
		return err
	}
	cleared := attempt.clearAfterRestart(cleanup)
	if executor.EndResumableWork("clear suspend records") != nil {
		return nil
	}
	return cleared
}

func (c *Controller) restartAfterRefusedOriginDelta(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, attempt *originDeltaSuspend, previous *core.SessionRecord, errorArg error) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::restart_after_refused_origin_delta")
}

// Restart a retained cross-target Move source in place after tearing down
// a failed or interrupted destination (before `DestinationOwns`).
//
// Returns `Ok(true)` when the source worker and agent were restarted and
// `SessionState::Running` was restored; `Ok(false)` when this session did
// not use `OriginDeltaSuspend` quiescence (e.g. a legacy sealed source).
func (c *Controller) restartRetainedMoveSource(ctx context.Context, admission *core.SessionAdmission, sessionID string, previous *core.SessionRecord, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::restart_retained_move_source")
}

// Resume the durable closing state after a controller restart. If the
// relay had accepted Close, wait for it and destroy through the exact
// installed checkpoint gate. If it had not, take a fresh checkpoint;
// the previously installed archive may have become stale after EOF
// released its barrier.
//
// The daemon also closes every live session this way, because it marks
// the record `Closing` before the close starts. So the fresh checkpoint's
// publication check uses `acknowledge_unpublished_work` as the caller
// sent it. A relay already sealed was checked by the close that sealed
// it, and that close can only go forward.
//
// A worker that died because its harness could not open the session is
// started again without the harness, and the close finishes from there.
// A close that then fails stops that worker, and a failed checkpoint
// leaves the session in `Error` rather than running on a worker that
// cannot run a turn (#1619).
func (c *Controller) RecoverInterruptedCloseManaged(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::recover_interrupted_close_managed")
}

func (c *Controller) RecoverInterruptedCloseManagedReserved(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, consent *core.SuspendConsent, beforeClose BeforeClose, settlement SuspendSettlement, heldReservation *SuspendRelayReservation) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::recover_interrupted_close_managed_reserved")
}

// Stop the worker a close started without its harness, once the close
// has failed. Failing to stop it does not change the close's outcome; it
// is reported here.
func (c *Controller) stopWorkerStartedWithoutHarness(ctx context.Context, sessionID string, executor core.CommandExecutor) {
	stopped := func() error {
		backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
		if err != nil {
			return err
		}
		owner, err := store.Require(ctx, sessionID)
		if err != nil {
			return err
		}
		return workerstaging.StopWorker(owner, executor, &backend, workerRoot)
	}()
	if stopped != nil {
		slog.Warn("could not stop the worker a failed close started without its harness; "+
			"a Resume may attach to it instead of starting the harness",
			"session_id", sessionID, "error", alternateErrorText(stopped))
	}
}

// Start a closing session's worker again without its harness, so the
// close can ask its relay whether it was sealed and checkpoint it if not.
//
// The worker died because its harness could not open the session, and
// starting that harness again would only repeat the failure (#1619). A
// close needs only the relay journal and the files on the target, as a
// checkpoint whose restarted harness did not come back does (R4-3).
func (c *Controller) reopenClosingRelayWithoutHarness(ctx context.Context, admission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, failure *core.WorkerHarnessStartupFailure) (controllerRelayLease, error) {
	slog.Warn("the closing session's harness failed to open; finishing the close without it",
		"session_id", sessionID, "failure", failure.Error())
	executor.NotifyNotice(fmt.Sprintf("Saving the session without starting its harness, which failed to open: %s", failure.Error()))
	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	plan, err := targets.ReconnectPlan(&backend, sessionID)
	if err != nil {
		return nil, err
	}
	if len(plan.Commands) == 0 {
		return nil, errors.New("reconnect plan is empty")
	}
	reconnect := plan.Commands[0]
	connection, err := c.restartWorkerForCheckpointOnly(ctx, sessionID, executor, &backend, workerRoot, &reconnect)
	if err != nil {
		return nil, err
	}
	return adoptRestartedCheckpointRelay(ctx, admission, sessionID, manager, connection)
}

// A missing socket does not establish worker death or a safe checkpoint
// cut. Gather its own records and process state without changing either,
// and return them for the caller to judge.
func (c *Controller) diagnoseSuspensionWorker(ctx context.Context, sessionID string, phase string) *workerstaging.WorkerProbe {
	var probe *workerstaging.WorkerProbe
	backend, workerRoot, err := c.workerPlacement(ctx, sessionID)
	if err != nil {
		err = fmt.Errorf("resolve the retained suspension worker: %w", err)
	} else {
		// A diagnosis reports; it never installs or waits on the store.
		bounded := core.NewBoundedProcessExecutor(5 * time.Second)
		probe, err = workerstaging.DiagnoseWorkerReadOnly(&bounded, &backend, workerRoot)
	}
	if err != nil {
		slog.Warn("suspension failure worker diagnostic was unavailable; worker state remains unknown",
			"session_id", sessionID, "phase", phase, "error", alternateErrorText(err))
		return nil
	}
	step, _ := probe.Step()
	slog.Warn("suspension failure worker diagnostic",
		"session_id", sessionID, "phase", phase, "worker_pids", probe.Pids,
		"worker_startup_step", step, "worker_state", probe.String())
	return probe
}

// Record that an in-flight lifecycle state has no operation left to
// finish it, so the session stops waiting for one.
//
// The state is re-checked against the freshly loaded record, because the
// caller decided what to reconcile from a startup snapshot. Returns
// whether anything changed.
func (c *Controller) FailInterruptedLifecycle(sessionID string, cause string) (bool, error) {
	return c.failInterruptedLifecycleWith(sessionID, cause, store.SaveLifecycleSession)
}

func (c *Controller) failInterruptedLifecycleWith(sessionID string, cause string, persist func(*core.SessionRecord) error) (bool, error) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return false, nil
	}
	if _, interrupted := InterruptedLifecycleCause(current); !interrupted {
		return false, nil
	}
	previous := *current
	record := c.State.Sessions.GetMut(sessionID)
	record.State = core.SessionStateError
	record.UpdatedAt = now()
	record.LastError = &cause
	if err := persistSessionRecordTransitionOrRestore(
		&c.State,
		sessionID,
		&previous,
		"persist the failure of an interrupted lifecycle state",
		persist,
	); err != nil {
		return false, err
	}
	return true, nil
}

// Record that a live session's harness never became usable, so a driver
// can close it and provision a replacement instead of waiting on a
// session that will never take a prompt (#1090).
//
// Only a record that still looks exactly as the daemon observed it is
// failed: a lifecycle operation that started after the observation owns
// the session, and its own outcome must not be overwritten by this one.
// Returns whether anything changed.
func (c *Controller) FailUnreadySession(sessionID string, cause string, observedUpdatedAt string) (bool, error) {
	if record := c.State.Sessions.GetShared(sessionID); record != nil {
		cause = launchFailureText(&c.Config, record.LastProfile, cause, "use Restart agent in the existing session")
	}
	record, err := store.FailUnreadySession(sessionID, cause, core.SessionStateRunning, observedUpdatedAt)
	if err != nil {
		return false, fmt.Errorf("persist a session whose harness never became usable: %w", err)
	}
	if record == nil {
		return false, nil
	}
	c.State.Sessions.Insert(sessionID, *record)
	return true, nil
}

// Persist a worker-reported harness failure from an async lifecycle
// method that only has a shared controller reference. The revision check
// still belongs to the controller loaded from the current store.
func (c *Controller) persistHarnessPreparationFailure(ctx context.Context, sessionID string, cause string, observedUpdatedAt string) error {
	loaded, err := ControllerLoad()
	if err != nil {
		return err
	}
	_, err = loaded.FailUnreadySession(sessionID, cause, observedUpdatedAt)
	return err
}

// Publish a safe lifecycle failure even if a previous internal error exists.
// Detailed diagnostics belong in logs; the stored outcome must be visible
// on all control surfaces. Reports whether the session still exists.
func (c *Controller) RecordFailedClose(sessionID string, cause string, reason *sessiontypes.LifecycleFailureReason) (bool, error) {
	current := c.State.Sessions.GetShared(sessionID)
	if current == nil {
		return false, nil
	}
	// The supervisor logs the detailed failure. Always publish this safe
	// outcome, including when an older raw error was already recorded.
	record := *current
	record.LastError = &cause
	record.UpdatedAt = now()
	// The writer decides from the durable close owner in the same
	// transaction as failure publication; admission may have been refused.
	saved, err := store.SaveFailedClose(&record, reason != nil && *reason == sessiontypes.LifecycleFailureReasonSuspendPending)
	if err != nil {
		return false, fmt.Errorf("persist the reason a close did not finish: %w", err)
	}
	c.State.Sessions.Insert(sessionID, saved)
	return true, nil
}

// Forget only the public lifecycle failure observed at turn start. Raw
// errors and failures recorded after that observation are left alone.
func (c *Controller) ClearRecordedLifecycleFailure(sessionID string, recordedError string) (bool, error) {
	record := c.State.Sessions.GetShared(sessionID)
	if record == nil {
		return false, nil
	}
	if public, ok := record.PublicError(); !ok || public != recordedError {
		return false, nil
	}
	updatedAt := now()
	cleared, err := store.ClearRecordedLifecycleFailure(record, updatedAt)
	if err != nil {
		return false, err
	}
	if !cleared {
		return false, nil
	}
	mutable := c.State.Sessions.GetMut(sessionID)
	mutable.LastError = nil
	mutable.UpdatedAt = updatedAt
	return true, nil
}

// Close a session that has nothing to checkpoint.
// Suspend a session without taking a fresh checkpoint:
//  1. Verify any existing checkpoint first. If verified, keep it as the
//     Resume source; if missing or corrupt, clear it so it is never
//     presented as a Resume source.
//  2. Stop worker and environment with best-effort cleanup (completes with
//     warnings if the target is unreachable; respects cancellation).
//  3. Keep the session record, history, and verified checkpoint (if any),
//     preserving `target` if cleanup failed or was deferred, and settle as `Stopped`.
func (c *Controller) SuspendWithoutCheckpoint(sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor, guard *core.ProjectMemorySyncGuard) (SuspendWithoutCheckpointOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_without_checkpoint")
}

func (c *Controller) StopWithoutCheckpoint(sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor, settlement SuspendSettlement, syncExclusion *core.ProjectMemorySyncGuard) (SuspendWithoutCheckpointOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::stop_without_checkpoint")
}

func (c *Controller) EnsureWithoutCheckpointAllowed(sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor, syncExclusion *core.ProjectMemorySyncGuard) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::ensure_without_checkpoint_allowed")
}

func (c *Controller) verifyExistingCheckpointForWithoutCheckpoint(sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor) (*core.CheckpointMetadata, cloneRetirementPrerequisite, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::verify_existing_checkpoint_for_without_checkpoint")
}

func (c *Controller) suspendWithoutCheckpointWith(sessionID string, confirmNoCheckpoint bool, executor core.CommandExecutor, persist func(*core.SessionRecord) error) (SuspendWithoutCheckpointOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::suspend_without_checkpoint_with")
}

func (c *Controller) recordInterruptedClose(sessionID string, errorArg error) error {
	record := c.State.Sessions.GetMut(sessionID)
	if record == nil {
		panic("interrupted close session disappeared")
	}
	applyInterruptedCloseError(record, errorArg, now())
	return c.persistSessionState(sessionID)
}

// Execute cleanup only after the close state machine has installed a
// verified checkpoint on the record.
func (c *Controller) finishObservedSealedSuspend(sessionID string, verified *core.CheckpointMetadata, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::finish_observed_sealed_suspend")
}

func (c *Controller) destroyAfterVerifiedCheckpoint(sessionID string, verified *core.CheckpointMetadata, executor core.CommandExecutor, settlement SuspendSettlement) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_after_verified_checkpoint")
}

func (c *Controller) verifySuspendGeneration(sessionID string, generation int64, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::verify_suspend_generation")
}

// Finish an interrupted Move capture without reopening its source harness.
func (c *Controller) recoverMoveFinalCapture(ctx context.Context, admission *core.SessionAdmission, sessionID string, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::recover_move_final_capture")
}

func (c *Controller) destroyAfterVerifiedGeneration(sessionID string, generation int64, executor core.CommandExecutor, settlement SuspendSettlement, syncExclusion *core.ProjectMemorySyncGuard) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_after_verified_generation")
}

func (c *Controller) settleFinalGeneration(sessionID string, generation int64, executor core.CommandExecutor, settlement SuspendSettlement, syncExclusion *core.ProjectMemorySyncGuard) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::settle_final_generation")
}

func (c *Controller) DestroyAfterVerifiedCheckpointWith(sessionID string, verified *core.CheckpointMetadata, executor core.CommandExecutor, persist func(*core.SessionRecord) error) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_after_verified_checkpoint_with")
}

func (c *Controller) destroyAfterVerifiedSourceWith(sessionID string, verified verifiedSuspendSource, executor core.CommandExecutor, persist func(*core.SessionRecord) error) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_after_verified_source_with")
}

// Finish storage cleanup for a stopped Podman target retained by the
// quiescence transition. The locator stays durable until every command
// succeeds, making daemon restart and explicit retry idempotent.
func (c *Controller) DeferredCleanupFailureUnchanged(sessionID string) bool {
	session := c.State.Sessions.GetShared(sessionID)
	if session == nil {
		return false
	}
	if session.LastError == nil || !strings.HasPrefix(*session.LastError, "deferred target cleanup failed:") {
		return false
	}
	failure := *session.LastError
	if session.Target == nil {
		return false
	}
	backend, err := targets.BackendLocator(session.Target, session, &c.Config)
	if err != nil {
		return false
	}
	if strings.Contains(failure, "retained a non-Podman target after stopping") {
		plan, err := targets.QuiescePlan(&backend, sessionID)
		return err == nil && plan == nil
	}
	if !strings.Contains(failure, "Identity file") {
		return false
	}
	switch backend.Kind {
	case core.TargetsTargetLocatorAwsEc2,
		core.TargetsTargetLocatorSshHostBare,
		core.TargetsTargetLocatorSshBare,
		core.TargetsTargetLocatorSshPodman,
		core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer,
		core.TargetsTargetLocatorSshNitro:
	default:
		return false
	}
	for _, path := range core.SSHIdentityFiles(backend.SSH) {
		if !strings.Contains(failure, path) {
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

func (c *Controller) CleanupStoppedTarget(sessionID string, executor core.CommandExecutor, syncExclusion *core.ProjectMemorySyncGuard) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::cleanup_stopped_target")
}

// Deferred cleanup can restart from the stopped locator. Only the final
// session-record write needs daemon admission.
func (c *Controller) CleanupStoppedTargetResumable(sessionID string, executor core.CommandExecutor, syncExclusion *core.ProjectMemorySyncGuard) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::cleanup_stopped_target_resumable")
}

func (c *Controller) cleanupStoppedTargetWith(sessionID string, executor core.CommandExecutor, persist func(*core.SessionRecord) error) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::cleanup_stopped_target_with")
}

// Tear down whatever target the session holds and settle its record in
// `Stopped`.
func (c *Controller) stopTargetAndSettle(sessionID string, session *core.SessionRecord, executor core.CommandExecutor, clonePrerequisite cloneRetirementPrerequisite, persist func(*core.SessionRecord) error) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::stop_target_and_settle")
}

// Permanently destroy an inactive session and every artifact Hel owns for it.
// External cleanup happens before the durable record is dropped so failures
// remain visible and retryable.
func (c *Controller) DestroySessionControlled(sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_session_controlled")
}

// The same, with a say in what happens to the managed worktree's branch.
//
// A session that is already `Stopped` has had its checkout removed by
// [`super::worktree::retire_managed_worktree`], so usually only the branch is left for
// [`super::worktree::cleanup_managed_worktree`] to take. With [`BranchDisposition::Keep`]
// the record, the checkpoint, and the attachments go and the branch
// stays, which is what a destroy does unless the user asks otherwise.
func (c *Controller) DestroySessionControlledWith(sessionID string, executor core.CommandExecutor, branch BranchDisposition) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_session_controlled_with")
}

// The same, with a say in whether a checkout holding uncommitted changes
// survives the destruction.
//
// Answers with the checkout path that was kept, so the caller can name it
// where the person will see it.
func (c *Controller) DestroySessionControlledWithCheckout(sessionID string, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition) (string, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_session_controlled_with_checkout")
}

func (c *Controller) DestroySessionControlledWithCheckoutAndLoss(sessionID string, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, loss *ConfirmedTargetLoss) (string, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_session_controlled_with_checkout_and_loss")
}

func (c *Controller) destroyStoppedSessionSteps(sessionID string, executor core.CommandExecutor, branch BranchDisposition, checkout CheckoutDisposition, loss *ConfirmedTargetLoss) (string, bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_stopped_session_steps")
}

// Permanently destroy a session from any state, without checkpointing
// and without requiring a recovery archive.
//
// Unlike [`Controller::destroy_session_controlled`], this accepts active
// states: it tears the live target down with the same close plan a
// verified close uses, so the owning process group dies before any files
// go. External cleanup is attempted before dropping the durable record;
// failures become warnings. Removing the recovery archive makes the
// destruction irreversible. The managed
// checkout is removed only after target teardown succeeds; its branch
// goes only when `branch` says so.
func (c *Controller) ForceDestroySession(sessionID string, executor core.CommandExecutor, branch BranchDisposition) (DestroyOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::force_destroy_session")
}

func (c *Controller) ForceDestroySessionWithLoss(sessionID string, executor core.CommandExecutor, branch BranchDisposition, loss *ConfirmedTargetLoss) (DestroyOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::force_destroy_session_with_loss")
}

func (c *Controller) destroyRetiredHarnessSession(sessionID string, executor core.CommandExecutor, branch BranchDisposition) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_retired_harness_session")
}

func (c *Controller) stopRetiredBorrower(retired *store.RetiredHarnessSession, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::stop_retired_borrower")
}

func (c *Controller) revokeRetiredMoveCredentials(retired *store.RetiredHarnessSession, environments []store.EnvironmentRecord, operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::revoke_retired_move_credentials")
}

func (c *Controller) forceDestroySessionWith(sessionID string, executor core.CommandExecutor, branch BranchDisposition, deleteArg func(string) error) (DestroyOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::force_destroy_session_with")
}

// Automatic child stopping must prove teardown before forgetting its worker.
func (c *Controller) StopSubagent(sessionID string, executor core.CommandExecutor) (DestroyOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::stop_subagent")
}

func (c *Controller) destroySessionWithCleanup(sessionID string, executor core.CommandExecutor, branch BranchDisposition, deleteArg func(string) error, cleanup destroyCleanup, loss *ConfirmedTargetLoss) (DestroyOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::destroy_session_with_cleanup")
}

// A destroy that stopped partway leaves a record whose worker it may have
// stopped already. The destroy is the decision, so the record stops being
// a live session: `Error` is not polled, so the daemon does not keep
// reconnecting a relay proxy to the worker it stopped (I2-9). The target
// stays recorded, and the next destroy finishes the removal.
func (c *Controller) settleFailedDestroy(sessionID string) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::settle_failed_destroy")
}

func (c *Controller) forceDestroySessionSteps(sessionID string, executor core.CommandExecutor, branch BranchDisposition, deleteArg func(string) error, cleanup destroyCleanup, loss *ConfirmedTargetLoss) (DestroyOutcome, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::force_destroy_session_steps")
}

func (c *Controller) removeRawLaunchRecord(session *core.SessionRecord, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs Controller::remove_raw_launch_record")
}

func verifyPublishedSuspendMirror(sessionID string, record *core.SessionRecord, config *core.Config, mirror *store.SessionMirrorRecord, historyOnly bool, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/lifecycle.rs verify_published_suspend_mirror")
}

type verifiedSuspendSource interface{ isVerifiedSuspendSource() }

type verifiedSuspendSourceArchive struct {
	value *core.CheckpointMetadata
}

type verifiedSuspendSourceMirror struct {
	value int64
}

func (verifiedSuspendSourceArchive) isVerifiedSuspendSource() {}
func (verifiedSuspendSourceMirror) isVerifiedSuspendSource()  {}

// Rust derives: Debug, Clone, Default, PartialEq, Eq
type SuspendWithoutCheckpointOutcome struct {
	Deferred bool
	Warnings []string
}

// Rust derives: Debug, Default
type DestroyOutcome struct {
	// Safe messages for attached surfaces; diagnostics stay in daemon logs.
	Warnings []string
}

type destroyCleanup int

const (
	destroyCleanupRequired destroyCleanup = iota
	destroyCleanupBestEffort
)

func (d *DestroyOutcome) cleanup(result error, session *core.SessionRecord, resource string, policy destroyCleanup, executor core.CommandExecutor) (bool, error) {
	if result == nil {
		return true, nil
	}
	if policy == destroyCleanupRequired || executor.CancellationRequested() {
		return false, result
	}
	slog.Warn("Destroy is proceeding after cleanup failed; target resources may remain",
		"session_id", session.ID, "target_id", session.TargetTemplateID, "resource", resource, "error", alternateErrorText(result))
	d.Warnings = append(d.Warnings, fmt.Sprintf("Cleanup of the %s on target %s failed during Destroy for session %s. Resources may remain; details are in the daemon logs.", resource, session.TargetTemplateID, session.ID))
	return false, nil
}

// The durable disposition of a session stopped by the close machinery.
type SuspendSettlement int

const (
	SuspendSettlementSuspend SuspendSettlement = iota
	SuspendSettlementPermanentClose
	SuspendSettlementTemporaryStop
)

// Rust: `SuspendSettlement::is_suspend_like`.
func (s SuspendSettlement) isSuspendLike() bool {
	return s == SuspendSettlementSuspend || s == SuspendSettlementPermanentClose
}

// GAP: Rust records the close kind (`close_kind()`: `Close` for
// `PermanentClose`, `Suspend` otherwise) through
// `save_suspended_session_with_close_kind`, which the Go store lacks (it has
// no `close_kind` column, `core.CloseKind` or `SessionState` projection of
// it). Until it lands, the kind-less writers below run and the kind is not
// persisted.
func (s SuspendSettlement) withoutCheckpoint(record *core.SessionRecord) error {
	switch s {
	case SuspendSettlementSuspend, SuspendSettlementPermanentClose:
		return store.SaveSuspendedSession(record)
	}
	return store.SaveLifecycleSession(record)
}

// GAP: see `withoutCheckpoint`; Rust uses `save_closed_session_with_close_kind`.
func (s SuspendSettlement) withCheckpoint(record *core.SessionRecord) error {
	switch s {
	case SuspendSettlementSuspend, SuspendSettlementPermanentClose:
		return store.SaveClosedSession(record)
	}
	return store.SaveTemporaryClose(record)
}

// Whether an owning session has no workspace to archive. A record still
// `Provisioning` has never had a worker connected, so there is no relay to
// latch and no harness state to capture. A record mid-close or already
// failed, with no target locator left, has no target to read a workspace
// from at all. Every other state may hold work and must take the graceful
// close's checkpoint.
func HasNothingToCheckpoint(session *core.SessionRecord) bool {
	switch session.State {
	case core.SessionStateProvisioning, core.SessionStateStartupCleanup:
		return true
	case core.SessionStateParked,
		core.SessionStateClosing,
		core.SessionStateDestroying,
		core.SessionStateError,
		core.SessionStateLost:
		return session.Target == nil
	}
	return false
}

// The slot is taken on the caller's goroutine, which blocks until the
// checkpoint holder before it lets go (Rust blocks on a runtime handle or
// a futures executor); ctx ends the wait.
func holdLiveSyncOnBlockingThread(ctx context.Context, owner *store.WorkerPermit) (*core.ProjectMemorySyncGuard, error) {
	admission := owner.Admission()
	gate, sessionID := admission.GateAndSession()
	slot := gate.ProjectMemorySyncSlot(sessionID)
	return slot.Checkpoint(ctx)
}

func removeSessionMirrorData(sessionID string) error {
	path := core.CurrentDataLayout().SessionMirrorBuildDir(sessionID, "")
	if err := os.RemoveAll(path); err != nil {
		return fmt.Errorf("remove session mirror %s: %w", path, err)
	}
	return nil
}

func finishRetiredSessionDestroy(sessionID string) error {
	checkpoint, err := store.LoadSessionCheckpoint(sessionID)
	if err != nil {
		return err
	}
	if err := removeSessionCheckpointArchives(core.CurrentDataLayout().SessionsDir(), sessionID, checkpoint); err != nil {
		return err
	}
	if err := removeSessionMirrorData(sessionID); err != nil {
		return err
	}
	attachments, err := core.AttachmentStoreController(sessionID)
	if err != nil {
		return err
	}
	if err := attachments.RemoveSessionData(); err != nil {
		return fmt.Errorf("remove retired-harness session image attachments: %w", err)
	}
	if _, err := store.DeleteRetiredHarnessSession(sessionID); err != nil {
		return err
	}
	return nil
}

// Stop access to a placed environment and report whether retirement was deferred.
func teardownStoppingSession(session *core.SessionRecord, config *core.Config, executor core.CommandExecutor, ownsEnvironment bool, clonePrerequisite cloneRetirementPrerequisite) (bool, error) {
	panic("unported: mj-controller/src/controller/lifecycle.rs teardown_stopping_session")
}

// Exact teardown proved there is no process left whose boot must be
// preserved. Retire the intent before publishing a different placement. A
// sub-agent's teardown removes only its own worker and private state, which
// is all its intent covers.
func retireWorkerRestartIntent(ctx context.Context, sessionID string) error {
	intent, err := store.LoadWorkerRestart(sessionID)
	if err != nil {
		return err
	}
	if intent != nil {
		return store.FinishWorkerRestart(ctx, sessionID, intent.OperationID)
	}
	return nil
}

func applyCloseCheckpointStarted(record *core.SessionRecord, updatedAt string) {
	record.State = core.SessionStateClosing
	record.UpdatedAt = updatedAt
	record.LastCheckpointError = nil
}

// Record a close whose checkpoint failed.
//
// An ordinary failure is non-destructive: the session returns to the state it
// had. A restart that left no live worker cannot return to Running, because
// nothing is listening there any more; it records `Error` so the session stops
// being polled, and keeps its target for a later resume or forced close.
// Neither can a close running on a worker started without its harness, which
// failed to open (`harness_failure`): nothing there can run a turn.
func applyCloseCheckpointFailure(record *core.SessionRecord, previous *core.SessionRecord, errorArg error, updatedAt string, harnessFailure *core.WorkerHarnessStartupFailure) {
	detail := alternateErrorText(errorArg)
	if harnessFailure != nil {
		record.State = core.SessionStateError
		text := fmt.Sprintf("the harness failed to open the session (%s), and the close could not save "+
			"the session without it; resume to retry the harness, or explicitly destroy it "+
			"with mj destroy: %s", harnessFailure.Error(), detail)
		record.LastError = &text
	} else if WorkerRestartLeftNoWorkerMarks(errorArg) {
		record.State = core.SessionStateError
		text := fmt.Sprintf("close failed and left the session without a live worker; retry the close, "+
			"resume from its checkpoint, or explicitly destroy it with mj destroy: %s", detail)
		record.LastError = &text
	} else {
		record.State = stateAfterUnsealedClose(previous)
	}
	record.LastCheckpointError = &detail
	record.UpdatedAt = updatedAt
}

// The state a session goes back to when its close stops before sealing the
// relay. `Closing` there is only the intent of this close, or of one
// interrupted before it sealed the relay, and the relay is still open, so the
// session is running.
func stateAfterUnsealedClose(previous *core.SessionRecord) core.SessionState {
	if previous.State == core.SessionStateClosing {
		return core.SessionStateRunning
	}
	return previous.State
}

func applyInterruptedCloseError(record *core.SessionRecord, errorArg error, updatedAt string) {
	destroying := record.State == core.SessionStateDestroying
	if !destroying {
		record.State = core.SessionStateClosing
	}
	record.UpdatedAt = updatedAt
	var text string
	if destroying {
		text = "target cleanup is safely retryable from its verified checkpoint: " + alternateErrorText(errorArg)
	} else {
		text = "close is safely resumable from its verified checkpoint: " + alternateErrorText(errorArg)
	}
	record.LastError = &text
}
