// Port of mj-controller/src/controller/move_session.rs.

// One recoverable stop/restore operation, independent of its initiating viewer.

package controller

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Stop any surviving or sealed retained source worker. A person's cancel,
// daemon shutdown and the cleanup bound each end a command.
func stopRetainedSourceWorker(backend *core.TargetsTargetLocator, sessionID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs stop_retained_source_worker")
}

// The bound each retained-source stop and cleanup command had when these
// paths ran on their own 15-second executors (before #1678).
const moveSourceCleanupTimeout time.Duration = 15 * time.Second

// Completes once the operation is cancelled or the daemon stops it. The
// executor exposes both as flags set without a wake, so a short poll bounds
// how long an unbounded wait outlives them.
func moveSessionUntilInterrupted(ctx context.Context, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/move_session.rs until_interrupted")
}

// Wait out a committed in-place reload until the worker starts the
// replacement harness or reports a typed failure.
//
// The worker owns the outcome; the daemon sets no deadline of its own. It
// yields upgrade admission while it waits, so a handoff cancels this and the
// next daemon resumes the wait from the durable hold.
func waitForCommittedInPlaceReload(ctx context.Context, conn *sessionruntime.StandaloneSession, operationID string, executor core.CommandExecutor) (core.RelayOperationalState, error) {
	panic("unported: mj-controller/src/controller/move_session.rs wait_for_committed_in_place_reload")
}

type inPlaceReloadProgress int

const (
	inPlaceReloadProgressBeforeCommit inPlaceReloadProgress = iota
	inPlaceReloadProgressUnknown
	inPlaceReloadProgressStarted
	inPlaceReloadProgressFailedAfterCommit
)

func IsUnsealedCancelledMove(operation *core.MoveOperation) bool {
	panic("unported: mj-controller/src/controller/move_session.rs is_unsealed_cancelled_move")
}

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
	message    string
	awsProfile *string
}

// Static Move safety refusals that may be written to the worker's quota journal.
const QuotaMoveSafetyRefusal = "quota_move_safety"

type subagentMutationDrain interface{ isSubagentMutationDrain() }

type subagentMutationDrainDrained struct{}

type subagentMutationDrainUnsupportedWorkerProtocol struct {
	value uint32
}

func (subagentMutationDrainDrained) isSubagentMutationDrain()                   {}
func (subagentMutationDrainUnsupportedWorkerProtocol) isSubagentMutationDrain() {}

func moveCaptureAuthorization(operation *core.MoveOperation) core.CaptureAuthorization {
	panic("unported: mj-controller/src/controller/move_session.rs move_capture_authorization")
}

// Preserve a restored destination's readiness when close replaces Running
// with Closing. The caller saves this intent and the session in one transaction.
func MoveDestinationBeforeClose(session *core.SessionRecord) (core.MoveOperation, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs move_destination_before_close")
}

func RestoreMoveQueueHold(operation *core.MoveOperation) {
	panic("unported: mj-controller/src/controller/move_session.rs restore_move_queue_hold")
}

// Whether a refused `HoldInPlaceMoveDispatch` proves the worker holds no
// dispatch for this operation.
//
// Only the typed pre-commit refusals do. `Internal` is raised after
// `atomic_write_with_parent` renamed the snapshot, a transport failure can
// lose the reply to a committed hold, and a timeout cannot tell the two
// apart, so those keep the durable fence and let the same operation retry.
func holdRPCErrorProvesNotHeld(errorArg error) bool {
	panic("unported: mj-controller/src/controller/move_session.rs hold_rpc_error_proves_not_held")
}

// Reopen the worker's sub-agent queue after a Move. An older worker started
// without the queue answers `InvalidRequest`; it has no gate to reopen, so
// that answer means the repair is already complete.
func reopenSubagentAdmissionToleratingLegacy(ctx context.Context, conn *sessionruntime.StandaloneSession) error {
	panic("unported: mj-controller/src/controller/move_session.rs reopen_subagent_admission_tolerating_legacy")
}

// What a recovered, interrupted source stop tells the person.
//
// Recovery keeps the environment promised by an in-place move.
func interruptedSourceStopMessage(recovered string, inPlace bool) string {
	panic("unported: mj-controller/src/controller/move_session.rs interrupted_source_stop_message")
}

// Whether the persisted record shows a source that has finished stopping with
// a verified checkpoint to restore.
//
// Only `Stopped` proves the source stop finished. Resume also admits recovery
// states, but those do not establish that the source is already stopped.
func sourceStoppedWithVerifiedCheckpoint(record *core.SessionRecord) bool {
	panic("unported: mj-controller/src/controller/move_session.rs source_stopped_with_verified_checkpoint")
}

// The recovery guidance for a failed Move whose source is already stopped with
// a verified checkpoint.
//
// Resume restores the retained checkpoint on the destination profile and
// target the Move selected.
func stoppedSourceRecovery(sessionID string, destinationProfile *string, destinationTarget *string) string {
	panic("unported: mj-controller/src/controller/move_session.rs stopped_source_recovery")
}

// The recovery guidance a failed or cancelled Move shows, from its persisted
// state.
//
// Report the checkpoint and source owned by this Move.
func failedMoveRecovery(operation *core.MoveOperation, state *core.StateState, hasGeneration bool) string {
	panic("unported: mj-controller/src/controller/move_session.rs failed_move_recovery")
}

// The guidance for a Move that holds its source environment but has lost the
// checkpoint a retry would restore. Neither a retry nor Resume can bring the
// conversation back, and Destroy removes the checkout, so the text says where
// the files are first.
func missingMoveCheckpointRecovery(state *core.StateState, sessionID string) string {
	panic("unported: mj-controller/src/controller/move_session.rs missing_move_checkpoint_recovery")
}

// The published message of a Move that did not finish. `phase` is where it
// stopped, when that is known.
func failedMoveMessage(phase *string, cancelled bool, recovery string, operationID string) string {
	panic("unported: mj-controller/src/controller/move_session.rs failed_move_message")
}

// Drop every archive reference whose file is gone from this Move record, and
// say whether anything changed.
//
// A Move that took a handoff restores only from it: its `checkpoint` is the
// source's older full checkpoint, and restoring that would silently lose the
// conversation since. So a missing handoff drops both references, and the
// record then says plainly that nothing is retained to restore.
func forgetMissingMoveArchives(operation *core.MoveOperation) bool {
	panic("unported: mj-controller/src/controller/move_session.rs forget_missing_move_archives")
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
	panic("unported: mj-controller/src/controller/move_session.rs forget_unsealed_move_archives")
}

// Record, at daemon startup, every Move whose archive is missing. An active
// Move is then recovered from the corrected record; a finished one gets its
// published guidance rewritten from it, since nothing else publishes it again.
func recordMissingMoveArchives(state *core.StateState, operations []core.MoveOperation) error {
	panic("unported: mj-controller/src/controller/move_session.rs record_missing_move_archives")
}

// Refresh recovery guidance when a durable background cleanup changes it.
func RecordFinishedMoveRecovery(state *core.StateState, operation *core.MoveOperation) error {
	panic("unported: mj-controller/src/controller/move_session.rs record_finished_move_recovery")
}

func moveCheckpointRetained(operation *core.MoveOperation) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs move_checkpoint_retained")
}

func retainedMoveSnapshotIsMissing(operation *core.MoveOperation, config *core.Config, executor core.CommandExecutor) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs retained_move_snapshot_is_missing")
}

// Why a retried sealed Move's selection is refused: each part that differs
// from the selection the Move was sealed with, and what to send to match it.
func sealedSelectionDifference(retained *core.MoveSelection, requested *core.MoveSelection) string {
	panic("unported: mj-controller/src/controller/move_session.rs sealed_selection_difference")
}

// Bind automatic Move confirmation to the turn that stopped for quota.
func QuotaMoveFingerprint(sessionID string, base string, operational *core.RelayOperationalState) (string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs quota_move_fingerprint")
}

func setChildQuotaMoveCommand(operation *core.MoveOperation, child bool, continuation core.QuotaMoveContinuation, ordinal *uint64, relayProtocolVersion *uint32) error {
	panic("unported: mj-controller/src/controller/move_session.rs set_child_quota_move_command")
}

// Observe preparation state without taking the worker's mutation permit.
// Confirmed execution leases and refreshes the source before interruption.
//
// A session without a relay actor has no worker to observe: a Move that is
// restoring it on its destination, or a worker that never came up, leaves
// the record `Disconnected` with no actor. That is the answer (`None`, an
// unavailable source), not something to wait for: preparing the retry of a
// Move that is still running must reach the Move that owns the session.
func RefreshMoveSource(ctx context.Context, manager *sessionruntime.SessionManagerControl, id string) (core.ManagedSessionSnapshot, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs refresh_move_source")
}

// A Move's hold on its source's relay connection, from the confirmation
// until the checkpoint that seals the source takes it over. While it is
// held, the session actor admits nothing to the relay, so the state the Move
// was confirmed against is the state it interrupts. Dropping it hands the
// connection back to the actor.
//
// Rust derives: Default
type MoveSourceRelay struct {
	v0 controllerRelayLease
	v1 *store.WorkerPermit
	v2 *core.SessionAdmission
}

func (m *MoveSourceRelay) owner() (store.WorkerPermit, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::owner")
}

// Take the source's connection from its session actor, which syncs it
// before handing it over. Holds nothing when the source's worker cannot
// be reached; the Move then recovers it without its harness. Leasing
// preserves typed transport failures, unlike the UI's string-valued sync.
// Rust: `MoveSourceRelay::lease`.
func moveSourceRelayLease(ctx context.Context, admission *core.SessionAdmission, manager *sessionruntime.SessionManagerControl, id string) (MoveSourceRelay, error) {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::lease")
}

// Rust: `MoveSourceRelay::set_subagent_admission_via_manager`.
func moveSourceRelaySetSubagentAdmissionViaManager(ctx context.Context, admission *core.SessionAdmission, manager *sessionruntime.SessionManagerControl, id string, open bool) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::set_subagent_admission_via_manager")
}

// The source's state as of its last sync, or `None` when it is unreachable.
func (m *MoveSourceRelay) snapshot() (core.ManagedSessionSnapshot, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::snapshot")
}

// Sync the held connection again. A source whose transport died since it
// was leased is let go and reported unreachable.
func (m *MoveSourceRelay) sync(ctx context.Context, id string) (core.ManagedSessionSnapshot, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::sync")
}

// Close mutation admission at the worker, let its actor continue polling
// accepted requests until they finish, then take the relay back for the
// checkpoint. The worker queue lock is the admission/drain boundary.
func (m *MoveSourceRelay) drainSubagentMutations(ctx context.Context, id string, executor core.CommandExecutor) (subagentMutationDrain, error) {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::drain_subagent_mutations")
}

func (m *MoveSourceRelay) reopenSubagentMutations(ctx context.Context, id string) error {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::reopen_subagent_mutations")
}

func (m *MoveSourceRelay) openSubagentMutations(ctx context.Context) error {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::open_subagent_mutations")
}

func (m *MoveSourceRelay) reopenSubagentMutationsWithRetry(ctx context.Context, id string) error {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::reopen_subagent_mutations_with_retry")
}

func (m *MoveSourceRelay) reacquireManagedConnection(ctx context.Context) error {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::reacquire_managed_connection")
}

func (m *MoveSourceRelay) releaseManagedConnection() {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::release_managed_connection")
}

func (m *MoveSourceRelay) isHeld() bool {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::is_held")
}

// Hand the connection to the checkpoint that seals the source.
func (m *MoveSourceRelay) take() controllerRelayLease {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::take")
}

// Keep holding the source across a worker restart, on the new worker's
// connection.
func (m *MoveSourceRelay) replaceConnection(connection sessionruntime.StandaloneSession) {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::replace_connection")
}

// Rust: `Drop::drop`.
func (m *MoveSourceRelay) Drop() {
	panic("unported: mj-controller/src/controller/move_session.rs MoveSourceRelay::drop")
}

func digest(value any) (string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs digest")
}

type movePhaseTimer struct {
	sessionID string
	phase     string
	started   time.Time
}

// Rust: `MovePhaseTimer::new`.
func newMovePhaseTimer(sessionID string, phase string) movePhaseTimer {
	panic("unported: mj-controller/src/controller/move_session.rs MovePhaseTimer::new")
}

// Rust: `Drop::drop`.
func (m *movePhaseTimer) Drop() {
	panic("unported: mj-controller/src/controller/move_session.rs MovePhaseTimer::drop")
}

// Confirmation is an inspector, not transport for attachment bytes: every
// surface that shows a move preparation sees a placeholder for each queued
// image. Replay always reads the verified archive after destination readiness.
func ReplaceQueuedImagesWithPlaceholders(queuedCommands []core.MaterializedQueuedPrompt) {
	panic("unported: mj-controller/src/controller/move_session.rs replace_queued_images_with_placeholders")
}

func (c *Controller) moveNativeContinuity(operation *core.MoveOperation) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_native_continuity")
}

func (c *Controller) applyInPlaceDestination(operation *core.MoveOperation) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::apply_in_place_destination")
}

func (c *Controller) settleInPlaceReloadFailure(operation *core.MoveOperation, failure committedReloadFailure) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::settle_in_place_reload_failure")
}

func (c *Controller) committedInPlaceLaunch(operation *core.MoveOperation, executor core.CommandExecutor) (core.WorkerLaunchConfig, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::committed_in_place_launch")
}

func (c *Controller) committedInPlaceFailure(operation *core.MoveOperation, executor core.CommandExecutor) (committedReloadFailure, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::committed_in_place_failure")
}

// Close takes over only after the Move owner has actually stopped. A
// placement published during cloning is not a destination worker.
func (c *Controller) CleanupRetainedMoveSource(sessionID string, operationID string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::cleanup_retained_move_source")
}

func (c *Controller) SettleSupersededMoveForClose(ctx context.Context, sessionAdmission *core.SessionAdmission, sessionID string, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, beforeClose BeforeClose, settlement SuspendSettlement) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::settle_superseded_move_for_close")
}

// Returns the planned conversion when this move turns a local checkout
// into an isolated workspace, so the caller can describe it without
// reading Git a second time.
func (c *Controller) validateMoveDestinationPaths(source *core.SessionRecord, targetID string, executor core.CommandExecutor) (rawToWorkspaceConversion, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_destination_paths")
}

func (c *Controller) moveConfirmation(selection *core.MoveSelection, conversion *core.RawConversionPreview) (bool, []core.MaterializedQueuedPrompt, string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_confirmation")
}

func (c *Controller) moveConfigurationFingerprint(selection *core.MoveSelection) (string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_configuration_fingerprint")
}

func (c *Controller) validateMoveDestinationConfiguration(ctx context.Context, selection *core.MoveSelection, sourceHarness core.HarnessKind, operational *core.RelayOperationalState) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_destination_configuration")
}

func (c *Controller) PrepareMoveSessionControlled(ctx context.Context, catalog *profilecatalog.ProfileCatalog, selection core.MoveSelection, executor core.CommandExecutor) (core.MovePreparation, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::prepare_move_session_controlled")
}

// Publish acceptance only after the existing Move intent is committed.
func (c *Controller) MoveSessionManagedControlledWithAdmission(ctx context.Context, admission *core.SessionAdmission, catalog *profilecatalog.ProfileCatalog, request core.MoveSessionRequest, quotaMove *struct {
	V0 string
	V1 core.QuotaMoveContinuation
}, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, onAccepted func()) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_session_managed_controlled_with_admission")
}

func (c *Controller) moveKeepSelection(source *core.SessionRecord, selection *core.MoveSelection, executor core.CommandExecutor) (core.MoveKeep, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_keep_selection")
}

func (c *Controller) FinishMoveResult(operation *core.MoveOperation, result sessionruntime.Result[struct{}], executor core.CommandExecutor) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::finish_move_result")
}

// Whether the session's worker exposes the durable sub-agent request
// queue, which every top-level session does.
func (c *Controller) SourceHasRequestQueue(id string) bool {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::source_has_request_queue")
}

func (c *Controller) finishMoveResultWithSubagentRecovery(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, result sessionruntime.Result[struct{}], executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::finish_move_result_with_subagent_recovery")
}

// Revoke any ephemeral direct-transfer SSH credentials (`authorized_keys`
// entries and staged private-key/`known_hosts` files) still recorded on
// `operation.granted_keys`, and persist the updated key list when entries
// are cleared.
func (c *Controller) CleanupMoveGrantedKeys(operation *core.MoveOperation, executor core.CommandExecutor) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::cleanup_move_granted_keys")
}

func (c *Controller) reopenUnfencedMoveAdmission(ctx context.Context, admission *core.SessionAdmission, id string, state core.SessionState, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::reopen_unfenced_move_admission")
}

func (c *Controller) saveInPlaceMoveOutcome(operation *core.MoveOperation) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::save_in_place_move_outcome")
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
	panic("unported: mj-controller/src/controller/move_session.rs Controller::finish_in_place_dispatch_released_on_relay")
}

func (c *Controller) ReconcileCancelledInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, allowCheckpointOnlyReopen bool) (InPlaceMoveReconciliation, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::reconcile_cancelled_in_place_move")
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
	panic("unported: mj-controller/src/controller/move_session.rs Controller::reconcile_in_place_move_on_relay")
}

func (c *Controller) RecoverMoveManagedControlled(ctx context.Context, admission *core.SessionAdmission, operation core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) (core.MoveOutcome, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::recover_move_managed_controlled")
}

// Finish an in-place Move whose daemon stopped after the source was
// sealed: right after the seal, before the swap, or during it. First give
// the record the shape a failed attempt leaves (`Error`, source identity,
// worker stopped, environment retained), then run the same restore the
// manual retry runs from that shape. A failure of this attempt ends the
// Move as `Failed`, where Destroy and a manual retry still work, and a
// `Failed` Move is not recovered again, so each interruption gets one
// automatic attempt.
func (c *Controller) retryInterruptedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, previous *core.SessionRecord, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::retry_interrupted_in_place_move")
}

func (c *Controller) recoverMoveSourceStop(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::recover_move_source_stop")
}

// `source_relay` is the source connection the Move confirmed against,
// held until the checkpoint that seals the source takes it over.
func (c *Controller) prepareInPlaceHandoff(ctx context.Context, id string, previousSession *core.SessionRecord, sourceBackend *core.TargetsTargetLocator, destProfile *core.HarnessProfile, includeNativePrior bool, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::prepare_in_place_handoff")
}

func (c *Controller) finishParkedInPlaceMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::finish_parked_in_place_move")
}

func (c *Controller) ExecuteMove(ctx context.Context, admission *core.SessionAdmission, operation *core.MoveOperation, preparation *core.MovePreparation, executor core.CommandExecutor, manager *sessionruntime.SessionManagerControl, sourceRelay MoveSourceRelay) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::execute_move")
}

// Retire the source environment for a Move that has crossed `DestinationOwns`,
// persisting `MovePhase::SourceRetired` once done. Idempotent across recovery.
func (c *Controller) retireMoveSourceIfNeeded(operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::retire_move_source_if_needed")
}

// Recover a pre-149 `LegacyMoveOperation` BEFORE deleting its durable row:
//   - `MoveOwnership::Source`: tear down any prepared destination environment,
//     recover any `Closing`/`Destroying` source session (reopening only when
//     the worker is live, otherwise marking `Error`/`Stopped`), and return a
//     rerun notice.
//   - `MoveOwnership::Destination`: retire any remaining source environment,
//     complete pending queue admission when `!queue_admission_finished`, and
//     return a finish-forward notice.
func (c *Controller) RecoverLegacyMoveOperation(ctx context.Context, sessionID string, legacy *core.LegacyMoveOperation, executor core.CommandExecutor) (string, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::recover_legacy_move_operation")
}

func (c *Controller) admitMoveQueue(ctx context.Context, operation *core.MoveOperation, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::admit_move_queue")
}

func (c *Controller) moveMirrorQueue(operation *core.MoveOperation) ([]core.CanonicalQueuedPrompt, *core.CanonicalMailbox, error) {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::move_mirror_queue")
}

// A captured Move still clones the recorded origin before unpacking the
// transfer. Check it while the source barrier can still be released.
func (c *Controller) validateMoveBundleSources(operation *core.MoveOperation, manifest *core.ArchiveManifest, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_bundle_sources")
}

func (c *Controller) validateMoveGeneration(ctx context.Context, operation *core.MoveOperation, preparation *core.MovePreparation, manager *sessionruntime.SessionManagerControl, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_generation")
}

func (c *Controller) validateMoveCheckpoint(operation *core.MoveOperation, preparation *core.MovePreparation, githubToken *string, executor core.CommandExecutor) error {
	panic("unported: mj-controller/src/controller/move_session.rs Controller::validate_move_checkpoint")
}

// Stream a cross-target Move archive and optional `.mj/keep/<session-id>/`
// directory (excluding `operation.selection.skip_keep_paths`) straight from
// `source` to `destination` via `transport::transfer_move_stream_with_direct`
// (`SameHost` -> `DirectPush` -> `DirectPull` -> `DaemonStream`), persisting
// `operation.transfer_route`, reporting the chosen route (plus keep bytes on
// `DaemonStream`), and cleaning up ephemeral key files on every exit path.
type emptyMoveSections[E core.CommandExecutor] struct {
	executor           E
	sourceCleanup      core.CommandSpec
	destinationCleanup core.CommandSpec
}

// Rust: `Drop::drop`.
func (e *emptyMoveSections[E]) Drop() {
	panic("unported: mj-controller/src/controller/move_session.rs EmptyMoveSections::drop")
}

func transferMoveSnapshotToDestination(operation *core.MoveOperation, source *core.TargetsTargetLocator, sourceWorkerRoot string, destination *core.TargetsTargetLocator, destinationWorkerRoot string, destinationArchive string, sourceKeepDir *string, destinationKeepDir *string, executor core.CommandExecutor) (TransferReceipt, error) {
	panic("unported: mj-controller/src/controller/move_session.rs transfer_move_snapshot_to_destination")
}

// Forget the keys this attempt recorded (those from `attempt_keys_start`) when
// the transfer's own cleanup reports it removed them all, which it also does
// after a failed transfer. Running the recovery cleanup over them would only
// repeat its SSH calls. Keys carried over from earlier attempts stay.
func dropCredentialsRemovedByTransfer(grantedKeys *[]core.GrantedMoveKey, attemptKeysStart int, peer *DirectPeerConfig) bool {
	panic("unported: mj-controller/src/controller/move_session.rs drop_credentials_removed_by_transfer")
}

func formatTransferBytes(bytesArg uint64) string {
	panic("unported: mj-controller/src/controller/move_session.rs format_transfer_bytes")
}

// Nested in `format_transfer_bytes` in Rust.
const formatTransferBytesKib float64 = 1024.0

// Nested in `format_transfer_bytes` in Rust.
const formatTransferBytesMib float64 = formatTransferBytesKib * 1024.0

// Probe verified peer SSH host keys and paths over the daemon's already-trusted
// SSH connections to build a `DirectPeerConfig` for `DirectPush` / `DirectPull`.
// Returns `None` when either endpoint is local, is a Docker or Apple container
// target, or lacks a runnable host-side worker binary for `authorized-keys`,
// falling back cleanly to framed `DaemonStream`.
//
// EC2 instances are identified only through `ec2_lookup` (the local `mj ec2`
// records); nothing on a remote host is asked who it is. Two instances in one
// VPC and region talk over private IPs, otherwise over public IPs, and each
// side's security group gets the grant its peer needs.
func tryBuildDirectPeerConfig(operationID string, source *core.TargetsTargetLocator, sourceWorkerRoot string, destination *core.TargetsTargetLocator, destinationWorkerRoot string, keep KeepTransferOptions, executor core.CommandExecutor, ec2 Ec2SecurityGroupClient, ec2Lookup func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool)) (DirectPeerConfig, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs try_build_direct_peer_config")
}

func sshHostOf(ssh *core.SshTarget) string {
	panic("unported: mj-controller/src/controller/move_session.rs ssh_host_of")
}

// An EC2 endpoint's identity from local records and its network placement.
type ec2Endpoint struct {
	instance core.Ec2InstanceRef
	network  Ec2InstanceNetwork
}

func (e *ec2Endpoint) securityGroup() (string, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs Ec2Endpoint::security_group")
}

func (e *ec2Endpoint) grant(peerIP string) (Ec2GrantTarget, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs Ec2Endpoint::grant")
}

// `None` when the locator is not a recorded EC2 instance or AWS cannot
// describe it; that endpoint then simply gets no security-group grant.
func resolveEC2Endpoint(locator *core.TargetsTargetLocator, lookup func(*core.TargetsTargetLocator) (core.Ec2InstanceRef, bool), ec2 Ec2SecurityGroupClient) (ec2Endpoint, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs resolve_ec2_endpoint")
}

// Addresses and security-group grants a direct Move uses between two hosts.
//
// Rust derives: Debug, Default
type directEc2Route struct {
	// Address of the source as the destination sees it (`authorized_keys` `from=`).
	sourceAddress      *string
	destinationAddress *string
	// Host the other side's SSH connects to when it replaces the configured one.
	sourceSSHAddress      *string
	destinationSSHAddress *string
	destinationGrant      *Ec2GrantTarget
	sourceGrant           *Ec2GrantTarget
}

func planDirectEC2Route(sourceHost string, destinationHost string, source *ec2Endpoint, destination *ec2Endpoint) directEc2Route {
	panic("unported: mj-controller/src/controller/move_session.rs plan_direct_ec2_route")
}

// How the host-side worker binary (the one that edits `authorized_keys`) is
// found. A bare or EC2 host runs the session's own `{worker_root}/hel`; a
// container host has no such binary on the host, so the probe looks for one
// that runs there.
type hostWorker interface{ isHostWorker() }

type hostWorkerKnown struct {
	value string
}

type hostWorkerFindOnPodmanHost struct{}

type hostWorkerFindOnNitroHost struct{}

func (hostWorkerKnown) isHostWorker()            {}
func (hostWorkerFindOnPodmanHost) isHostWorker() {}
func (hostWorkerFindOnNitroHost) isHostWorker()  {}

func directSSHEndpoint(locator *core.TargetsTargetLocator, workerRoot string) (*core.SshTarget, hostWorker, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs direct_ssh_endpoint")
}

type sshHostProbe struct {
	home          string
	hostKey       string
	hostWorkerBin string
}

// One SSH round trip: the login home, the trusted SSH host key and, for
// container hosts, a host worker binary that runs here and knows
// `authorized-keys`. `None` when any of them is missing.
func probeSSHHostIdentity(hostLocator *core.TargetsTargetLocator, hostWorker hostWorker, executor core.CommandExecutor) (sshHostProbe, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs probe_ssh_host_identity")
}

func legacyShimMoveOperation(sessionID string, legacy *core.LegacyMoveOperation, session *core.SessionRecord) core.MoveOperation {
	panic("unported: mj-controller/src/controller/move_session.rs legacy_shim_move_operation")
}

func validatePreservedConfiguration(profileID string, accepted *core.AcceptedSessionConfig, choices *core.ProfileConfig) error {
	panic("unported: mj-controller/src/controller/move_session.rs validate_preserved_configuration")
}

func moveSubagentPolicy(source *core.SessionRecord, selection *core.MoveSelection) core.SubagentPolicy {
	panic("unported: mj-controller/src/controller/move_session.rs move_subagent_policy")
}

// Whether a Move would leave a running session exactly as it is: the same
// profile, the same environment, and the same delegation policy. The worker
// reads its delegation policy at launch, so a policy change alone still needs
// the restart a Move performs.
func moveChangesNothing(source *core.SessionRecord, selection *core.MoveSelection) bool {
	panic("unported: mj-controller/src/controller/move_session.rs move_changes_nothing")
}

func moveKeepsProfileAndPolicy(source *core.SessionRecord, selection *core.MoveSelection) bool {
	panic("unported: mj-controller/src/controller/move_session.rs move_keeps_profile_and_policy")
}

func quotaMoveContinuationCommand(operation *core.MoveOperation) (string, core.RelayCommand, error) {
	panic("unported: mj-controller/src/controller/move_session.rs quota_move_continuation_command")
}

func isSupersededChildQuotaContinuation(child bool, errorArg error) bool {
	panic("unported: mj-controller/src/controller/move_session.rs is_superseded_child_quota_continuation")
}

func moveDestinationHasParentRole(source *core.SessionRecord, selection *core.MoveSelection, harness core.HarnessKind, subagent *core.SubagentRecord) bool {
	panic("unported: mj-controller/src/controller/move_session.rs move_destination_has_parent_role")
}

func moveChildren(state *core.StateState, parentSessionID string) []core.InPlaceSubagent {
	panic("unported: mj-controller/src/controller/move_session.rs move_children")
}

func rolelessMoveChildrenError(state *core.StateState, parentSessionID string) (string, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs roleless_move_children_error")
}

func shouldStopMoveSubagents(inPlace bool, destinationHasParentRole bool) bool {
	panic("unported: mj-controller/src/controller/move_session.rs should_stop_move_subagents")
}

// Whether a source worker at this relay protocol can close sub-agent
// admission, which an in-place Move needs to keep the parent's children.
func WorkerDrainsSubagentRequests(protocolVersion uint32) bool {
	panic("unported: mj-controller/src/controller/move_session.rs worker_drains_subagent_requests")
}

func subagentMutationsPending(requests []core.SubagentToolRequest, durableEffectPending bool) bool {
	panic("unported: mj-controller/src/controller/move_session.rs subagent_mutations_pending")
}

// Whether this move replaces only the harness inside the source target.
//
// That is a fact about the environments alone: the same target template (or
// another one that names the same bare machine), the same attached mounts and
// the same resource allocation. A previous Move's retry state never decides
// it, only what a retry restores. A sub-agent never owns its own target.
//
// A live source takes this decision fresh. A source that is not live can only
// continue an in-place Move that sealed it and still holds its restore
// archive; if the environment no longer matches what that Move kept, the
// Move is refused, never turned into a transfer of the checkout.
func MoveInPlaceForRecord(source *core.SessionRecord, selection *core.MoveSelection, targetsArg map[string]core.TargetTemplate, previous *core.MoveOperation) (bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs move_in_place_for_record")
}

// Why the source's environment cannot be kept for this destination, if it
// cannot. The decision and its logs read this one answer.
func moveEnvironmentObstacle(source *core.SessionRecord, selection *core.MoveSelection, targetsArg map[string]core.TargetTemplate) (string, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs move_environment_obstacle")
}

// What about the requested destination differs from the source's environment,
// if anything. The one place that pairs the comparison with the bare-target
// sharing rule.
func moveEnvironmentChangeFor(source *core.SessionRecord, selection *core.MoveSelection, targetsArg map[string]core.TargetTemplate) (string, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs move_environment_change_for")
}

// Whether two target templates are bare targets on the same machine, so the
// session's worker root and workspace are already where the destination wants
// them. Two local bare targets qualify, and so do two SSH bare targets with
// the same connection; only the template the session names changes.
func bareTargetsShareEnvironment(targetsArg map[string]core.TargetTemplate, sourceID string, destinationID string) bool {
	panic("unported: mj-controller/src/controller/move_session.rs bare_targets_share_environment")
}

// A cancelled in-place Move was already settled by reconciliation. The
// recovery lifecycle must publish it as a finished cancellation, not run the
// Move-failure bookkeeping that would overwrite the settled outcome.
type settledMoveCancellation struct {
	message string
}

// Rust: `Display::fmt`.
func (s *settledMoveCancellation) Error() string {
	panic("unported: mj-controller/src/controller/move_session.rs SettledMoveCancellation::fmt")
}

func outcome(operationID string, selection *core.MoveSelection, status string, errorArg *string, recovery *string) core.MoveOutcome {
	panic("unported: mj-controller/src/controller/move_session.rs outcome")
}

func moveRequestedAllocation(source *core.SessionRecord, selection *core.MoveSelection) core.SessionResourceAllocation {
	panic("unported: mj-controller/src/controller/move_session.rs move_requested_allocation")
}

// The size a Move gives a destination that has none of its own: the host's
// remembered size, configured target size or baseline. Capacity admission
// checks the result against current host totals.
func moveDefaultAllocation(state *core.StateState, target core.TargetTemplate) core.SessionResourceAllocation {
	panic("unported: mj-controller/src/controller/move_session.rs move_default_allocation")
}

// Decide a Move's environment and, when it provisions, the size it will
// provision with.
//
// One function makes both decisions so the sealed selection is always the
// selection the decision was made from: execution re-prepares that selection
// and capacity admission re-decides `in_place` from it, and a Move whose
// sealed selection decided something else would be refused as having changed
// its mind (#1585).
//
// A profile-only Move of a container that records no size changes nothing
// about the environment, so it stays in place and is not given a size here.
// Inventing one would turn it into a rebuild, and the automatic quota switch,
// which only ever sends a profile-only selection, refuses a Move that changes
// the environment.
//
// Returns whether the environment is kept, and whether the applied size is
// the destination's default.
func resolveMoveSizeForEnvironment(source *core.SessionRecord, selection *core.MoveSelection, state *core.StateState, targetsArg map[string]core.TargetTemplate, target core.TargetTemplate, previous *core.MoveOperation) (bool, bool, error) {
	panic("unported: mj-controller/src/controller/move_session.rs resolve_move_size_for_environment")
}

// What a Move applies where its selection names no size, or where it clears
// the inherited one: the inherited size, or the destination's default.
// Returns whether the applied size is that default.
//
// A destination without a default -- a fixed host -- has none to give, so
// there the request keeps its own meaning, and the clear request is what
// allows a sized session onto that host at all. Where a default exists the
// sealed selection names the size that will be applied, so no later reader
// has to work it out from the source record again.
//
// The caller decides when this applies: never to a retained Move, whose
// sealed selection is its own record of what was decided and is re-prepared
// and compared by execution.
func resolveMoveDestinationSize(source *core.SessionRecord, selection *core.MoveSelection, state *core.StateState, target core.TargetTemplate) bool {
	panic("unported: mj-controller/src/controller/move_session.rs resolve_move_destination_size")
}

// Whether the destination's size is the default this Move resolved.
//
// A preparation resolves it for a request that names none. A retry reaches
// preparation with the sealed size already in its selection, so it cannot
// resolve anything; the sealed Move's own record is what keeps the fact that
// this size came from clearing, and with it the match between the repeated
// command and the Move it retries (#1585).
func moveSizeIsDestinationDefault(resolvedNow bool, previous *core.MoveOperation) bool {
	panic("unported: mj-controller/src/controller/move_session.rs move_size_is_destination_default")
}

// Reconcile a retry's resource selection with the one its Move was sealed
// with.
//
// A request that omits the size keeps the sealed one, so a surface without
// the flag can retry a Move another surface sealed. A request that repeats a
// clear instruction is the same request as one whose sealed Move holds the
// size that instruction resolved to, because preparation replaces it with
// that size (#1585). The sealed Move owns that fact, so the comparison does
// not consult the host's remembered size, which other sessions change.
// Anything else keeps its own value and is then refused as a different
// selection.
func reconcileRetryResourceSelection(sealed *core.MoveSelection, sealedByDefault bool, request *core.MoveSelection) {
	panic("unported: mj-controller/src/controller/move_session.rs reconcile_retry_resource_selection")
}

func moveRequestedMounts(source *core.SessionRecord, selection *core.MoveSelection) []core.AdditionalMount {
	panic("unported: mj-controller/src/controller/move_session.rs move_requested_mounts")
}

// One decision shared by no-op detection and environment retention. A
// different target template counts as a change unless `same_environment` says
// the two name the same bare machine.
func moveEnvironmentChange(source *core.SessionRecord, selection *core.MoveSelection, sameEnvironment bool) (string, bool) {
	panic("unported: mj-controller/src/controller/move_session.rs move_environment_change")
}

func inPlaceRestartHasCancellableTurn(operational *core.RelayOperationalState) bool {
	panic("unported: mj-controller/src/controller/move_session.rs in_place_restart_has_cancellable_turn")
}

func inPlaceRestartBlockedByWork(operational *core.RelayOperationalState) bool {
	panic("unported: mj-controller/src/controller/move_session.rs in_place_restart_blocked_by_work")
}
