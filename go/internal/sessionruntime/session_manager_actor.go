// Port of mj-session-runtime/src/session_manager/actor.rs.

package sessionruntime

import (
	"context"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const deferredSubmitCapacity = 32

// pendingFinalSync is a final live sync the actor accepted and has not run.
type pendingFinalSync struct {
	trigger      string
	repositories *[]core.SyncRepository
	historyOnly  bool
	reply        *OneshotSender[Result[FinalSyncReceipt]]
}

// syncTask is the task and cancellation of one background sync (Rust's
// `Option<JoinHandle>` and `Option<CancellationToken>` the actor holds side
// by side). The actor owns it; nil task means none runs.
type syncTask struct {
	task   *core.JoinHandle[struct{}]
	cancel context.CancelFunc
}

// lastSyncError is Rust's `Arc<Mutex<Option<String>>>`: the last live sync
// failure, written by the sync task and read by the actor.
type lastSyncError struct {
	mu    sync.Mutex
	value *string
}

func scheduleMemorySync(target *sessiontypes.RelaySessionTarget, connection *StandaloneSession, slot *core.ProjectMemorySyncSlot, task *syncTask, pending *bool) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs schedule_memory_sync")
}

// liveSyncWorker is the worker a live sync runs for: its target and its
// negotiated relay protocol, when known.
type liveSyncWorker struct {
	target   *sessiontypes.RelaySessionTarget
	protocol *uint32
}

// liveSyncRun is the work scheduleLiveSync starts once it holds the sync
// exclusion.
type liveSyncRun func(ctx context.Context, target sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string) error

func scheduleLiveSync(worker liveSyncWorker, slot *core.ProjectMemorySyncSlot, task *syncTask, pending **string, lastError *lastSyncError, run liveSyncRun) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs schedule_live_sync")
}

// TerminalForReconnect is whether a session's durable state means its relay
// actor should stop.
//
// `Closing` and `Destroying` are still in flight and their owners need the
// actor. The rest have ended: nothing will ever answer on this session's
// control socket again.
func TerminalForReconnect(state core.SessionState) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs terminal_for_reconnect")
}

// SessionHasEnded is whether a session's durable state means it has really
// ended, as opposed to passing through a state on the way to running again.
//
// This is TerminalForReconnect without `StartupCleanup`: provisioning enters
// that state before retrying a worker start that failed before it published
// its socket, and the retry can end in `Running`. The relay actor may stop on
// `StartupCleanup` (nothing answers on the socket meanwhile), but whoever
// waits on the session's outcome must not treat it as ended.
func SessionHasEnded(state core.SessionState) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs session_has_ended")
}

// durableOutcome is a session's durable state and stored cause.
type durableOutcome struct {
	State core.SessionState
	Cause *string
}

// durableSessionOutcome reads this session's durable state and stored cause,
// off the actor's task.
//
// Read only when the relay has already failed repeatedly, so the database
// work is rare, and on the blocking pool, because the actor's own task also
// serves this session's view.
//
// A record that is gone answers `Lost`: the controller discards the record of
// a session whose managed target no longer exists, and an actor that read
// that as "no answer yet" would reconnect forever. Only a store that could
// not be read leaves the question open.
func durableSessionOutcome(ctx context.Context, sessionID string) (durableOutcome, bool) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs durable_session_outcome")
}

// reachabilityWarnable classifies whether an unreachable session warrants a
// warning. Classification is observational: it must not reserve the session
// while the record is read, or prevent a foreground operation from starting.
func reachabilityWarnable(ctx context.Context, gate *core.RecoveryGate, sessionID string, integrity bool, outcome func(ctx context.Context) (durableOutcome, bool)) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs reachability_warnable")
}

// storageWaitDetail is what an unreachable session on a full disk says: the
// disk first, because that is what the user can fix, then the transport
// failure behind it.
func storageWaitDetail(problem string, err error) string {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs storage_wait_detail")
}

// captureHarnessFailure binds a reported failure to the durable lifecycle
// revision before applying it inside the actor loop. A later lifecycle write
// rejects the transition.
func captureHarnessFailure(ctx context.Context, target *sessiontypes.RelaySessionTarget, cause string) (*HarnessStartupFailure, error) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs capture_harness_failure")
}

func applyWorkerRecoveryUpdate(workerRecovery *WatchReceiver[*sessiontypes.WorkerRecoveryPlan], target *sessiontypes.RelaySessionTarget, storageWait **string, lastRecoveryProbe *time.Time, schedule *syncSchedule, viewTx *WatchSender[client.ManagedSessionView], updates CoalescedUpdateSender) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs apply_worker_recovery_update")
}

// RunSessionActor runs one session's actor until it retires or ctx ends. The
// actor goroutine is the sole owner of the session's relay connection, its
// view, its sync schedule and its lease state: everything else reaches it
// through commands.
func RunSessionActor(ctx context.Context, target sessiontypes.RelaySessionTarget, commands *MpscReceiver[ActorCommand], releases *core.Unbounded[ReturnedConnection], retirement *WatchReceiver[bool], viewTx *WatchSender[client.ManagedSessionView], updates CoalescedUpdateSender, workerRecovery *WatchReceiver[*sessiontypes.WorkerRecoveryPlan]) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs run_session_actor")
}

func runSessionActorInner(ctx context.Context, target sessiontypes.RelaySessionTarget, commands *ActorCommandQueue, releases *core.Unbounded[ReturnedConnection], retirement *WatchReceiver[bool], viewTx *WatchSender[client.ManagedSessionView], updates CoalescedUpdateSender, workerRecovery *WatchReceiver[*sessiontypes.WorkerRecoveryPlan]) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs run_session_actor_inner")
}

// DeliverSubmit submits one relay command and publishes the resulting
// snapshot. Live and deferred submissions share this path so both report
// identical results.
func DeliverSubmit(ctx context.Context, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, submission DeferredSubmit, viewTx *WatchSender[client.ManagedSessionView], updates CoalescedUpdateSender, repairWaiting *core.RefusalCause) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs deliver_submit")
}

// NotSent: the submission failed before it was handed to the worker.
type NotSent struct{}

func (NotSent) Error() string {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs NotSent::fmt")
}

// mailboxAdmissionDeferred: mailbox admission declined before sending. The
// text is the reason the outbox logs while the event waits.
type mailboxAdmissionDeferred struct {
	reason string
}

func (e mailboxAdmissionDeferred) Error() string {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs MailboxAdmissionDeferred::fmt")
}

// SubmitFailureOf is what the submitter is told. A final rejection is the
// relay's own reason, such as "/clear requires an idle session…"; the relay
// version, operation, and error code stay in the log written above (I1-12).
//
// A relay refusal is a completed round trip, so the connection is healthy.
// Dropping it would discard whatever that connection owns on the worker,
// including a checkpoint barrier a controller is still holding.
func SubmitFailureOf(err error) SubmitFailure {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs submit_failure")
}

func clientSubmitFailure(err error) client.SubmitFailure {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs client_submit_failure")
}

// isNotNowRejection: the worker read the command and refused it because of
// its present state, saying the same command may succeed later.
func isNotNowRejection(err error) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs is_not_now_rejection")
}

func IsFinalRejection(err error) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs is_final_rejection")
}

func SubmitActorCommand(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, commandID string, command core.RelayCommand, repairWaiting *core.RefusalCause) (uint64, error) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs submit_actor_command")
}

// RunReviewerOperation performs one repository capture operation on an
// independent relay connection. cached holds the connection across calls;
// cancelled ends the operation.
func RunReviewerOperation(ctx context.Context, target sessiontypes.RelaySessionTarget, role *string, action client.ReviewerAction, reply *OneshotSender[Result[client.ReviewerOutcome]], cached *cachedRelayClient) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs run_reviewer_operation")
}

// cachedRelayClient is Rust's `Arc<tokio::sync::Mutex<Option<RelayClient>>>`:
// the reviewer's connection, locked for the length of one operation.
type cachedRelayClient struct {
	mu     sync.Mutex
	client *RelayClient
}

func DriveReviewer(ctx context.Context, relay *RelayClient, role *string, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs drive_reviewer")
}

// syncSchedule is when the actor next syncs its relay connection.
//
// The tick sets the deadline from the outcome of its sync (and a returned
// lease restarts it); every other event may only bring it forward through
// noLaterThan. A fixed interval cannot express "slow while quiet", which is
// why this replaced one. The actor owns it.
type syncSchedule struct {
	deadline time.Time
}

func syncScheduleImmediately() syncSchedule {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs SyncSchedule::immediately")
}

func (s *syncSchedule) after(delay time.Duration) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs SyncSchedule::after")
}

func (s *syncSchedule) noLaterThan(delay time.Duration) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs SyncSchedule::no_later_than")
}

// syncDelay is how long until the next sync of this connection.
//
// While the worker has work under way, its events stream in and the actor
// follows them closely; daemon-side work such as history queries is also
// delivered on these syncs. A quiet worker changes only on the daemon's own
// commands, which bring the sync forward, or on events of its own (a harness
// exit). A worker that answers change waits (protocol 58) reports those as
// they happen, so its quiet sessions sync only as often as the worker's CPU is
// read; an older worker is swept on the quiet cadence. Without the distinction
// an idle daemon made four relay round trips per session every 150 ms, over
// SSH for remote sessions (T-5). A missing connection reconnects at the fast
// cadence; the tick's failure handling owns any backoff.
func syncDelay(connection *StandaloneSession) time.Duration {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs sync_delay")
}

func SyncActorConnection(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession) (*core.ManagedSessionSnapshot, error) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs sync_actor_connection")
}

func syncActorConnectionWithRepair(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, repairWaiting *core.RefusalCause) (*core.ManagedSessionSnapshot, error) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs sync_actor_connection_with_repair")
}

func syncActorConnectionReads(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection **StandaloneSession, actor *GuardianReadActor, cpu bool, cpuReply *Result[*core.SessionCpuUsage], deferredRepair *core.RefusalCause) (*core.ManagedSessionSnapshot, error) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs sync_actor_connection_reads")
}

// admissionRepairOutcome is what one attempt to repair a worker's Move-owned
// sub-agent admission did: Done, or GateBusy.
type admissionRepairOutcome struct {
	// GateBusy is set when a lifecycle or the upgrade gate owns the worker
	// now. The actor waits for that owner to finish and retries instead of
	// dropping the connection.
	GateBusy *core.RefusalCause
	// WorkerMutated is set by Done.
	WorkerMutated bool
}

func reopenSubagentAdmissionAfterMove(ctx context.Context, gate *core.RecoveryGate, target *sessiontypes.RelaySessionTarget, connection *StandaloneSession, readinessOwner *store.WorkerPermit) (admissionRepairOutcome, error) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs reopen_subagent_admission_after_move")
}

func observeWorkerReadiness(ctx context.Context, target *sessiontypes.RelaySessionTarget, snapshot *core.ManagedSessionSnapshot, observation *store.WorkerPermit) error {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs observe_worker_readiness")
}

// ViewIsUnchanged is cheap equivalence for published views.
//
// The materialized projection is a function of the relay event chain, so its
// transcript can only differ when the applied event frontier differs. Every
// sync tick would otherwise walk the whole conversation to prove nothing
// changed. The remaining scalars are compared directly because they are small
// and bound the projection's non-transcript state.
func ViewIsUnchanged(current *client.ManagedSessionView, next *client.ManagedSessionView) bool {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs view_is_unchanged")
}

func PublishView(sessionID string, view client.ManagedSessionView, watch *WatchSender[client.ManagedSessionView], updates CoalescedUpdateSender) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs publish_view")
}

// LoadProjection reads a stored projection without blocking the runtime. The
// SQLite read and the transcript deserialization behind it are synchronous
// and grow with the conversation, so a long session must not stall a worker
// goroutine that other actors share.
func LoadProjection(ctx context.Context, sessionID string) (core.MaterializedSession, core.ProjectionWindow, uint64, error) {
	panic("unported: mj-session-runtime/src/session_manager/actor.rs load_projection")
}
