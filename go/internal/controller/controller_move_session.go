// Port of mj-controller/src/controller/move_session.rs.

// One recoverable stop/restore operation, independent of its initiating viewer.

package controller

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
