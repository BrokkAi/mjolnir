// Port of mj-session-runtime/src/session_manager/standalone.rs.

package sessionruntime

import (
	"context"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/mjimport"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// GuardianStage1VerdictKind says which verdict the stage 1 classifier gave.
type GuardianStage1VerdictKind int

const (
	GuardianStage1VerdictKindScored GuardianStage1VerdictKind = iota
	GuardianStage1VerdictKindEscalated
	GuardianStage1VerdictKindOverflow
	GuardianStage1VerdictKindUnavailable
)

// GuardianStage1Verdict is the stage 1 classifier's verdict: a kind with the
// data that kind carries.
type GuardianStage1Verdict struct {
	Kind GuardianStage1VerdictKind
	// UnsafeProb, Tokens and ElapsedMs are the Scored data; Tokens is also
	// the Overflow data.
	UnsafeProb float64
	Tokens     int
	ElapsedMs  uint64
	// Escalated is the Escalated data.
	Escalated core.WolfStage1SkipReason
	// Reason is the Unavailable data.
	Reason string
}

// GuardianStatsRecorder records one guardian review in the daemon's stats.
type GuardianStatsRecorder func(record core.GuardianReviewRecord)

// GuardianReadActor is the stage 1 classifier and stats recorder that a read
// syncs guardian work through (either may be absent).
type GuardianReadActor struct {
	Classifier GuardianStage1
	Recorder   GuardianStatsRecorder
}

// GuardianStage1 classifies a guardian review request before the utility
// model runs.
type GuardianStage1 interface {
	Classify(ctx context.Context, request *core.GuardianReviewRequest) GuardianStage1Verdict
}

// ackGCRetryInterval is how often an acknowledge retries worker journal GC
// after transient failures, even when the projection watermark has not
// changed (mj-worker relay/requests.rs).
const ackGCRetryInterval = 60 * time.Second

// nextConnectionGenerationCounter identifies one fresh relay connection in
// this process. A session actor publishes it with its view so the daemon can
// tell a genuine reconnect from a returned or re-synced connection.
var nextConnectionGenerationCounter uint64

func turnSettledInPage(events []core.RelayEvent, appliedOrdinal uint64) bool {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs turn_settled_in_page")
}

func nextConnectionGeneration() uint64 {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs next_connection_generation")
}

// StandaloneSession is a session actor's relay connection with the
// projection it applies. Exactly one goroutine owns it at a time: the actor,
// or the lease holder it was handed to. None of its fields is shared.
type StandaloneSession struct {
	lastAckSent *time.Time
	// connectionGeneration is strictly increasing per fresh connection; see
	// nextConnectionGeneration.
	connectionGeneration       uint64
	projectionGeneration       uint64
	Client                     *RelayClient
	Materialized               core.MaterializedSession
	Window                     core.ProjectionWindow
	Operational                core.SharedSnapshot[core.RelayOperationalState]
	LatestCredentialSyncSignal *core.CredentialSyncSignal
	ProjectMemory              *sessiontypes.ProjectMemorySyncTarget
	memorySyncTrigger          bool
	liveSyncTrigger            *string
	SubagentRequests           core.SharedSnapshot[[]core.SubagentToolRequest]
	SubagentCompletions        core.SharedSnapshot[[]core.SubagentCompletion]
	// SubagentPeerAccepted: requests a colocated target worker already
	// accepted, from the queue page.
	SubagentPeerAccepted     core.SharedSnapshot[map[string]struct{}]
	subagentQueue            *SubagentQueueObserver
	subagentQueueError       *string
	historyJobs              *JoinSet[core.HistoryResult]
	operatorPresenceRevision *uint64
	historyActive            map[string]AbortHandle
	guardianJobs             *JoinSet[core.GuardianReviewResult]
	guardianActive           map[string]struct{}
}

// ConnectionActivity is what wait_for_activity woke for: a sealed interface
// over ConnectionActivityRelayChanged and ConnectionActivityGuardianCompleted.
type ConnectionActivity interface{ isConnectionActivity() }

// ConnectionActivityRelayChanged: the worker reported a change.
type ConnectionActivityRelayChanged struct {
	Guardian bool
	Refs     bool
}

// ConnectionActivityGuardianCompleted: a guardian review finished (or its task
// failed, in which case Result.Err is set).
type ConnectionActivityGuardianCompleted struct {
	Result JoinResult[core.GuardianReviewResult]
}

func (ConnectionActivityRelayChanged) isConnectionActivity()      {}
func (ConnectionActivityGuardianCompleted) isConnectionActivity() {}

func (s *StandaloneSession) checkProjectionGeneration(durableGeneration uint64) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::check_projection_generation")
}

// ConnectionGeneration is the identity of this fresh connection. Every view
// published for it carries the same value until a new connection replaces it.
func (s *StandaloneSession) ConnectionGeneration() uint64 { return s.connectionGeneration }

func (s *StandaloneSession) CPUUsage(ctx context.Context) (*core.SessionCpuUsage, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::cpu_usage")
}

func (s *StandaloneSession) SetProjectMemoryTarget(target *sessiontypes.ProjectMemorySyncTarget) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::set_project_memory_target")
}

func ConnectStandaloneSession(ctx context.Context, target *sessiontypes.RelaySessionTarget) (*StandaloneSession, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::connect")
}

func connectStandaloneInner(ctx context.Context, target *sessiontypes.RelaySessionTarget, prepared *RelayClient, baseline *core.LiveSessionBaseline) (*StandaloneSession, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::connect_inner")
}

func CacheBaselineAttachments(ctx context.Context, relay *RelayClient, baseline *core.LiveSessionBaseline) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::cache_baseline_attachments")
}

func (s *StandaloneSession) cacheEventAttachments(ctx context.Context, events []core.RelayEvent) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::cache_event_attachments")
}

func PrepareAdoption(ctx context.Context, spec *core.CommandSpec, sessionID string) (*RelayClient, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::prepare_adoption")
}

// AdoptionNeedsCut probes only durable cursors; no history is acknowledged
// during preparation.
func AdoptionNeedsCut(ctx context.Context, relay *RelayClient, sessionID string) (bool, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::adoption_needs_cut")
}

func ConnectCommand(ctx context.Context, spec *core.CommandSpec, sessionID string) (*StandaloneSession, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::connect_command")
}

// ProtocolVersion is the protocol negotiated with the worker behind this
// connection. Lifecycle operations use it to avoid sending a newly introduced
// command to an older worker that cannot decode it.
func (s *StandaloneSession) ProtocolVersion() uint32 {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::protocol_version")
}

func (s *StandaloneSession) AttachmentPresent(ctx context.Context, reference *core.AttachmentRef) (bool, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::attachment_present")
}

func (s *StandaloneSession) EnsureFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::ensure_file_attachment")
}

// ReserveSuspendIdle reserves the idle worker for suspend: the accepted
// ordinal, or the busy reason (non-nil) that refused it.
func (s *StandaloneSession) ReserveSuspendIdle(ctx context.Context, commandID string) (ordinal uint64, busy core.SuspendBusyReason, err error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::reserve_suspend_idle")
}

func (s *StandaloneSession) ReserveIdle(ctx context.Context, commandID string) (bool, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::reserve_idle")
}

func (s *StandaloneSession) Detach(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::detach")
}

func (s *StandaloneSession) Sync(ctx context.Context) (core.ManagedSessionSnapshot, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::sync")
}

func (s *StandaloneSession) ReleaseInPlaceMoveDispatchChecked(ctx context.Context, operationID string, expectedStoreID string, expectedHarnessRestarted *bool) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::release_in_place_move_dispatch_checked")
}

// WaitsForChanges is whether this session's worker reports changes as they
// happen, so a quiet session need not be polled.
func (s *StandaloneSession) WaitsForChanges() bool {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::waits_for_changes")
}

// waitForActivity waits for relay observations or a completed review without
// borrowing the control client.
func (s *StandaloneSession) waitForActivity(ctx context.Context) ConnectionActivity {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::wait_for_activity")
}

// StartObserving: only the actor starts replication, after control sync
// succeeds. Lifecycle connections never acquire their own background dialer.
func (s *StandaloneSession) StartObserving(ctx context.Context, target *sessiontypes.RelaySessionTarget) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::start_observing")
}

// StopObserving joins cancellation before granting the lifecycle lease: its
// owner may stop or replace the worker as soon as it receives the connection.
func (s *StandaloneSession) StopObserving(ctx context.Context) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::stop_observing")
}

// FollowsClosely is whether the actor should follow this worker at the fast
// cadence.
//
// True while the worker owns work whose events stream in, while it classifies
// a turn that just ended (`mj prompt` returns on that verdict and automatic
// continuation acts on it, and it lands a moment after the turn goes quiet),
// or while a history search this connection runs still has a result to
// deliver on its next sync. A classification that is still pending well after
// its turn ended is left to the slow sweep, so no worker state can hold the
// fast cadence forever.
func (s *StandaloneSession) FollowsClosely() bool {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::follows_closely")
}

func (s *StandaloneSession) SyncInPlace(ctx context.Context) (bool, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::sync_in_place")
}

// syncReadsResult is what syncReads read: whether the state changed, and the
// CPU usage reply when it was asked for.
type syncReadsResult struct {
	Changed  bool
	CPUReply *Result[*core.SessionCpuUsage]
}

func (s *StandaloneSession) syncReads(ctx context.Context, actor *GuardianReadActor, cpu bool) (syncReadsResult, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::sync_reads")
}

// flushHistory polls only bounded messages here. Disk searches run
// independently of this actor, and the owned JoinSet cancels them when the
// connection is retired.
func (s *StandaloneSession) flushHistory(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::flush_history")
}

func (s *StandaloneSession) applyHistory(ctx context.Context, pending []core.HistoryRequest) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::apply_history")
}

func (s *StandaloneSession) cancelGuardianJobs() {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::cancel_guardian_jobs")
}

func (s *StandaloneSession) applyGuardian(ctx context.Context, requests []core.GuardianReviewRequest, classifier GuardianStage1, recorder GuardianStatsRecorder) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::apply_guardian")
}

func (s *StandaloneSession) deliverGuardianReview(ctx context.Context, result JoinResult[core.GuardianReviewResult]) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::deliver_guardian_review")
}

// CatchUpFixedFrontier applies relay pages through the exact frontier
// captured by the first response, then acknowledges that frontier once. Every
// projection page is independently durable; delaying the relay's GC watermark
// avoids one snapshot fsync per transport-sized page without risking
// redelivery.
func (s *StandaloneSession) CatchUpFixedFrontier(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::catch_up_fixed_frontier")
}

func (s *StandaloneSession) applyCatchUp(ctx context.Context, catchUp RelayCatchUp) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::apply_catch_up")
}

func (s *StandaloneSession) RepairProjection(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::repair_projection")
}

func (s *StandaloneSession) installRepairedProjection(ctx context.Context, replacement core.MaterializedSession) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::install_repaired_projection")
}

// OperationalState is the relay state as of the last sync, without copying
// the projection.
func (s *StandaloneSession) OperationalState() *core.RelayOperationalState {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::operational")
}

func (s *StandaloneSession) Snapshot() core.ManagedSessionSnapshot {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::snapshot")
}

func (s *StandaloneSession) CompleteSubagentRequest(ctx context.Context, result core.SubagentToolResult) (bool, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::complete_subagent_request")
}

func (s *StandaloneSession) SetSubagentAdmission(ctx context.Context, open bool) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::set_subagent_admission")
}

// SubmitAccepted hands one command to the relay and returns the ordinal it
// accepted it at, without catching the local projection up to it.
//
// Callers that need the projection current call Sync after. Keeping the two
// apart matters on the prompt path: the catch-up is the expensive half, and a
// caller waiting to hear that the relay took the command should not wait for
// it. It also stops a failed catch-up from looking like a failed submission
// to a caller that would retry.
func (s *StandaloneSession) SubmitAccepted(ctx context.Context, commandID string, command core.RelayCommand) (uint64, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::submit_accepted")
}

func (s *StandaloneSession) UpdateCommandRetention(ctx context.Context, operationID *string, commandIDs map[string]struct{}, reconcileLegacy bool) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::update_command_retention")
}

// ReadCheckpointMailbox is the mail the worker holds at a ready checkpoint
// barrier's cut.
func (s *StandaloneSession) ReadCheckpointMailbox(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CanonicalMailbox, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::read_checkpoint_mailbox")
}

// ReadCheckpointMailboxPages is the whole mailbox and the queued mailbox
// wakes' prompts at a ready checkpoint barrier's cut (protocol 97).
func (s *StandaloneSession) ReadCheckpointMailboxPages(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CheckpointMailboxRead, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::read_checkpoint_mailbox_pages")
}

func (s *StandaloneSession) ReadCheckpointQuotaInput(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CanonicalQuotaInput, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::read_checkpoint_quota_input")
}

// ReadQueuedCommand is the command the worker's relay holds for a queued
// entry; nil when none. Not tied to a checkpoint cut; a caller that needs one
// proves it with a cut-bound read.
func (s *StandaloneSession) ReadQueuedCommand(ctx context.Context, commandID string) (core.RelayCommand, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::read_queued_command")
}

// ReadCheckpointNativeUse is the worker-owned native-session-use evidence at
// a ready checkpoint barrier's cut, with its source note.
func (s *StandaloneSession) ReadCheckpointNativeUse(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (*core.NativeSessionUseEvidence, *string, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::read_checkpoint_native_use")
}

func (s *StandaloneSession) Submit(ctx context.Context, commandID string, command core.RelayCommand) (uint64, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::submit")
}

func (s *StandaloneSession) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::respond_elicitation")
}

func (s *StandaloneSession) StopBackgroundTask(ctx context.Context, backgroundTaskID string) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::stop_background_task")
}

// InstallPromptContext persists relay-private context for the next real
// prompt through the journaled command stream, then catches the projection up
// to its receipt.
func (s *StandaloneSession) InstallPromptContext(ctx context.Context, text string) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::install_prompt_context")
}

// ApplyEventPage applies one relay transport page in bounded durable chunks.
// A transport page can contain thousands of events, but SQLite has one global
// writer; regularly releasing it lets other session actors keep their views
// current. The relay GC watermark advances only after the complete page.
func (s *StandaloneSession) ApplyEventPage(ctx context.Context, page RelayEventPage) (core.RelayCursor, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::apply_event_page")
}

// SyncProjectMemory reconciles this worker's project-memory replica at an
// explicit durable boundary. Normal relay attachment and polling must never
// perform this filesystem work: a degraded target could otherwise turn
// reconnects into an unbounded queue of timed-out snapshot writes.
//
// The whole transaction runs on its own relay connection, opened from
// memoryRelay (the bulk lane, see `targets.ProjectMemoryRelayCommand`), and
// closed when the transaction ends. Paged snapshots are owned by their
// connection, so one connection carries all of it, and its frames of up to 8
// MiB never queue ahead of other sessions' relay RPCs on the shared control
// connection. The checkpoint barrier stays on this session's own connection.
// A failure to open the connection is reported, not retried over the control
// connection. ctx carries the cancellation.
func (s *StandaloneSession) SyncProjectMemory(ctx context.Context, memoryRelay *core.CommandSpec, config *core.Config) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::sync_project_memory")
}

// FenceProjectMemory waits behind any admitted delivery and retires its
// absorbed handout.
func (s *StandaloneSession) FenceProjectMemory(ctx context.Context, memoryRelay *core.CommandSpec) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::fence_project_memory")
}

func (s *StandaloneSession) syncProjectMemoryOn(ctx context.Context, relay *RelayClient, target *sessiontypes.ProjectMemorySyncTarget, config *core.Config) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs StandaloneSession::sync_project_memory_on")
}

// SyncTurnProjectMemory synchronizes on the bulk connection. Once a commit or
// delivery starts, wait for it to finish even if a checkpoint preempts the
// surrounding sync. Returns false when cancelled or when a tool prevented the
// Snapshot.
func SyncTurnProjectMemory(ctx context.Context, relay *RelayClient, target *sessiontypes.ProjectMemorySyncTarget, sessionID string, config *core.Config) (bool, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs sync_turn_project_memory")
}

func installProjectMemoryAndNotify(ctx context.Context, worker ProjectMemoryWorker, sessionID string, baseline *core.ProjectMemorySnapshot, replica *core.ProjectMemorySnapshot, sync CanonicalSync) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs install_project_memory_and_notify")
}

func enqueueProjectMemoryNotice(ctx context.Context, sessionID string, notice ReplicaChangeNotice) error {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs enqueue_project_memory_notice")
}

func RelayDesynchronized(err error) bool {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs relay_desynchronized")
}

func ProjectionIntegrityFailure(err error) bool {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs projection_integrity_failure")
}

func executeGuardianReview(ctx context.Context, request core.GuardianReviewRequest, classifier GuardianStage1, recorder GuardianStatsRecorder) core.GuardianReviewResult {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs execute_guardian_review")
}

// guardianReviewProgress is how far one guardian review got.
type guardianReviewProgress struct {
	stage1Status    core.GuardianStage1Status
	stage1ElapsedMs *uint64
	reachedStage2   bool
}

// guardianReviewFields are the per-request fields every guardian record
// carries.
type guardianReviewFields struct {
	sessionID string
	requestID string
	harness   core.HarnessKind
	recorder  GuardianStatsRecorder
	status    core.GuardianStage1Status
	latency   *uint64
}

func recordGuardianTimeout(recorder GuardianStatsRecorder, sessionID string, requestID string, harness core.HarnessKind, progress *guardianReviewProgress) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs record_guardian_timeout")
}

// daemonFailure is a guardian failure with the config location (line and
// column) it came from, when one is known.
type daemonFailure struct {
	kind           core.DaemonGuardianFailure
	configLocation *[2]int
}

func newDaemonFailure(kind core.DaemonGuardianFailure) daemonFailure {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs DaemonFailure::new")
}

// guardianProgressSlot is Rust's `Arc<std::sync::Mutex<Option<GuardianReviewProgress>>>`.
type guardianProgressSlot struct {
	mu    sync.Mutex
	value *guardianReviewProgress
}

func runGuardianReview(ctx context.Context, request *core.GuardianReviewRequest, classifier GuardianStage1, recorder GuardianStatsRecorder, progress *guardianProgressSlot) (core.GuardianReviewOutcome, *daemonFailure) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs run_guardian_review")
}

func finishGuardianUtility(utility mjimport.GuardianUtilityOutcome, fields guardianReviewFields, stage1Score *float64) (core.GuardianReviewOutcome, *daemonFailure) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs finish_guardian_utility")
}

// temporarilyHydratedItems maps an item's stable id to the compact and the
// hydrated copies of a transcript item.
type temporarilyHydratedItems map[string][2]*core.TranscriptItem

// hydrateReferencedToolDetails supplies full inputs only to mutations that
// can depend on them. Restore the compact copy after projection if no
// observation actually changed the item.
func hydrateReferencedToolDetails(projection *core.MaterializedSession, events []core.RelayEvent) (temporarilyHydratedItems, error) {
	panic("unported: mj-session-runtime/src/session_manager/standalone.rs hydrate_referenced_tool_details")
}
