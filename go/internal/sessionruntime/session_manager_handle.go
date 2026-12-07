// Port of mj-session-runtime/src/session_manager/handle.rs.

package sessionruntime

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// FinalSyncReceipt is what a final live sync reports: the mirror generation it
// published, the worker's fields ordinal and when the publication happened.
// SyncExclusion is the project-memory sync slot the sync held; the receipt's
// holder releases it (Rust's Drop of the guard), so no turn sync or checkpoint
// capture runs between the sync and what the receipt gates.
type FinalSyncReceipt struct {
	SyncExclusion       *core.ProjectMemorySyncGuard
	Generation          int64
	WorkerFieldsOrdinal uint64
	PublishedAtMs       int64
}

// String is Rust's Debug.
func (r FinalSyncReceipt) String() string {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs FinalSyncReceipt::fmt")
}

// SessionManagerControl is the cloneable command side of a session manager.
// Copy it by value: every field is a shared handle.
type SessionManagerControl struct {
	SessionGate      *core.RecoveryGate
	CredentialWakes  *CredentialWakes
	HarnessFailure   *OnceLock[HarnessFailureHandler]
	GuardianStage1   *OnceLock[GuardianStage1]
	GuardianStats    *OnceLock[GuardianStatsRecorder]
	SyncRepositories *OnceLock[SyncRepositoryProvider]
	ModelPolicies    *WatchSender[map[string]SessionModelPolicy]
	SessionCPU       *WatchReceiver[SessionCpuTable]
	Commands         MpscSender[ManagerCommand]
	Launches         *core.Unbounded[StartingEvent]
}

// StartingSessionRegistration owns a pre-commit launch registration.
// Publication hands it to the durable state feed; every earlier exit releases
// it through the manager's channel.
type StartingSessionRegistration struct {
	// SessionID is nil once published or released.
	SessionID *string
	Launches  *core.Unbounded[StartingEvent]
}

func (r *StartingSessionRegistration) Publish() error {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs StartingSessionRegistration::publish")
}

// Close is Rust's Drop: it releases an unpublished registration.
func (r *StartingSessionRegistration) Close() {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs StartingSessionRegistration::drop")
}

// ManagedSessionHandle is a session actor's command side and latest view. It
// is copied freely; View is this handle's own receiver (clone it for another
// holder).
type ManagedSessionHandle struct {
	SessionID string
	Commands  MpscSender[ActorCommand]
	Releases  *core.Unbounded[ReturnedConnection]
	View      *WatchReceiver[client.ManagedSessionView]
}

// FinalLiveSync runs a final live sync of the session. A nil repositories
// resolves them through the provider; a non-nil one uses exactly the supplied
// list, including an empty list for native-only capture.
func (c SessionManagerControl) FinalLiveSync(ctx context.Context, sessionID string, trigger string, repositories *[]core.SyncRepository, historyOnly bool) (FinalSyncReceipt, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs SessionManagerControl::final_live_sync")
}

// HoldLiveSync excludes mirror work even when the session currently has no
// actor.
func (c SessionManagerControl) HoldLiveSync(ctx context.Context, sessionID string) (*core.ProjectMemorySyncGuard, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs SessionManagerControl::hold_live_sync")
}

func (c SessionManagerControl) InstallSyncRepositoryProvider(provider SyncRepositoryProvider) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs SessionManagerControl::install_sync_repository_provider")
}

func (c SessionManagerControl) InstallGuardianStatsRecorder(recorder GuardianStatsRecorder) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs SessionManagerControl::install_guardian_stats_recorder")
}

func (c SessionManagerControl) InstallGuardianStage1(classifier GuardianStage1) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs SessionManagerControl::install_guardian_stage1")
}

func (c SessionManagerControl) InstallHarnessFailureHandler(handler HarnessFailureHandler) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs SessionManagerControl::install_harness_failure_handler")
}

// ManagedSessionLease is exclusive ownership of a session actor's existing
// relay connection.
//
// Lifecycle operations use this instead of opening a competing projection
// client. Dropping an unreleased lease (Close) drops the proxy connection,
// which in turn cancels any ordinary relay checkpoint barrier.
//
// Prompt submissions that arrive while the lease is active are not rejected.
// The actor queues them and forwards them in arrival order once the lease is
// released or dropped.
type ManagedSessionLease struct {
	SessionID  string
	LeaseID    *uint64
	Connection *StandaloneSession
	Releases   *core.Unbounded[ReturnedConnection]
}

// ConnectionMut is the leased connection.
func (l *ManagedSessionLease) ConnectionMut() *StandaloneSession {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionLease::connection_mut")
}

// ReplaceConnection swaps the leased proxy after the worker process behind it
// was replaced. The actor stays leased, so queued prompts cannot race the new
// latch.
func (l *ManagedSessionLease) ReplaceConnection(connection *StandaloneSession) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionLease::replace_connection")
}

// Release hands the connection back to its actor.
func (l *ManagedSessionLease) Release() {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionLease::release")
}

// Close is Rust's Drop: an unreleased lease drops its connection.
func (l *ManagedSessionLease) Close() {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionLease::drop")
}

// Clone is a copy of the handle with a receiver of its own (Rust's Clone):
// it has seen the view this handle has seen.
func (h *ManagedSessionHandle) Clone() *ManagedSessionHandle {
	return &ManagedSessionHandle{SessionID: h.SessionID, Commands: h.Commands, Releases: h.Releases, View: h.View.Clone()}
}

// Client narrows this controller-owned handle to the operations a control
// surface uses.
func (h *ManagedSessionHandle) Client() client.SessionHandle {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::client")
}

func (h *ManagedSessionHandle) ID() string { return h.SessionID }

func (h *ManagedSessionHandle) CurrentView() client.ManagedSessionView {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::view")
}

// IsStopped reports whether the per-session actor behind this handle has
// retired. The manager itself may still be alive with a replacement actor, so
// callers holding long-lived handles use this to reacquire the current one.
func (h *ManagedSessionHandle) IsStopped() bool {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::is_stopped")
}

func (h *ManagedSessionHandle) HasChanged() (bool, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::has_changed")
}

func (h *ManagedSessionHandle) Changed(ctx context.Context) (client.ManagedSessionView, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::changed")
}

func (h *ManagedSessionHandle) Submit(ctx context.Context, commandID string, command core.RelayCommand) (uint64, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::submit")
}

func (h *ManagedSessionHandle) EnqueueSubmit(ctx context.Context, commandID string, command core.RelayCommand) (PendingRelaySubmit, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::enqueue_submit")
}

// DeliverMailboxEvent: mailbox submissions share ordinary actor admission and
// command-ID retries, but expose terminal outbox disposition to their
// delivery owner.
func (h *ManagedSessionHandle) DeliverMailboxEvent(ctx context.Context, event core.MailboxEvent) (store.MailboxEventDelivery, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::deliver_mailbox_event")
}

func (h *ManagedSessionHandle) EnqueueSubmitInner(ctx context.Context, commandID string, command core.RelayCommand) (PendingRelaySubmit, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::enqueue_submit_inner")
}

func (h *ManagedSessionHandle) SyncNow(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::sync_now")
}

func (h *ManagedSessionHandle) RespondElicitation(ctx context.Context, elicitationID string, response core.ElicitationResponse) error {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::respond_elicitation")
}

func (h *ManagedSessionHandle) StopBackgroundTask(ctx context.Context, backgroundTaskID string) error {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::stop_background_task")
}

// InstallPromptContext installs background text the harness reads with the
// next real prompt. It creates no transcript turn, so the user never sees it.
func (h *ManagedSessionHandle) InstallPromptContext(ctx context.Context, text string) error {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::install_prompt_context")
}

// Reviewer drives the session's turn-review reviewer.
//
// The reviewer shares this session's relay connection, so its actions queue
// behind the session's own and are refused while a lifecycle operation holds
// the connection.
func (h *ManagedSessionHandle) Reviewer(ctx context.Context, action client.ReviewerAction) (client.ReviewerOutcome, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::reviewer")
}

func (h *ManagedSessionHandle) EnqueueSync(ctx context.Context) (PendingRelaySync, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::enqueue_sync")
}

// RunOnConnection runs job on this session actor's own relay connection. The
// job is refused, never dropped, when the actor cannot run it.
func (h *ManagedSessionHandle) RunOnConnection(ctx context.Context, job RelayConnectionJob) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::run_on_connection")
}

// ClaimSubagentRequests durably claims queued sub-agent requests on this
// session's own relay connection before any of them is executed.
//
// A worker older than the claim protocol answers `Unsupported`, and the
// caller executes as before. A transport failure is an error: the caller must
// keep the request retryable rather than treat it as withdrawn.
func (h *ManagedSessionHandle) ClaimSubagentRequests(ctx context.Context, requestIDs []string) (client.SubagentRequestClaim, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::claim_subagent_requests")
}

// InstallGithubToken replaces the worker's token on its actor-owned relay
// connection. This keeps export from opening a second connection while a turn
// is active.
func (h *ManagedSessionHandle) InstallGithubToken(ctx context.Context, token string) error {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::install_github_token")
}

func (h *ManagedSessionHandle) LeaseConnection(ctx context.Context, admission core.HoldsSession) (*ManagedSessionLease, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::lease_connection")
}

// LeaseIdleConnection reserves a worker's control channel only once it is
// safe to replace; nil when the worker is not idle.
func (h *ManagedSessionHandle) LeaseIdleConnection(ctx context.Context, harness core.HarnessKind, replacement core.WorkerReplacement, admission core.HoldsSession) (*ManagedSessionLease, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::lease_idle_connection")
}

func (h *ManagedSessionHandle) LeaseConnectionForIdleSuspend(ctx context.Context, admission core.HoldsSession, commandID string) (*ManagedSessionLease, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::lease_connection_for_idle_suspend")
}

func (h *ManagedSessionHandle) leaseConnectionFor(ctx context.Context, mode LeaseMode, admission core.HoldsSession) (*ManagedSessionLease, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ManagedSessionHandle::lease_connection_for")
}

// claimSubagentRequestsJob is the relay job behind ClaimSubagentRequests.
type claimSubagentRequestsJob struct {
	requestIDs []string
	reply      *OneshotSender[Result[client.SubagentRequestClaim]]
}

func (j *claimSubagentRequestsJob) Run(ctx context.Context, relay *RelayClient) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ClaimSubagentRequestsJob::run")
}

func (j *claimSubagentRequestsJob) Refuse(err error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs ClaimSubagentRequestsJob::refuse")
}

// WakeWhenUsable is the trait's default: false.
func (j *claimSubagentRequestsJob) WakeWhenUsable() bool { return false }

// installGithubTokenJob is the relay job behind InstallGithubToken.
type installGithubTokenJob struct {
	token string
	reply *OneshotSender[error]
}

func (j *installGithubTokenJob) Run(ctx context.Context, relay *RelayClient) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs InstallGithubTokenJob::run")
}

func (j *installGithubTokenJob) Refuse(err error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs InstallGithubTokenJob::refuse")
}

// WakeWhenUsable is the trait's default: false.
func (j *installGithubTokenJob) WakeWhenUsable() bool { return false }

// SessionNotIdle is the error of a lease that needed an idle session.
type SessionNotIdle struct{}

func (SessionNotIdle) Error() string {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs SessionNotIdle::fmt")
}

// PendingRelaySubmit is a submit the actor has accepted for queueing: its
// relay ordinal arrives on Response.
type PendingRelaySubmit struct {
	Response *OneshotReceiver[SubmitReply]
}

func (p PendingRelaySubmit) Wait(ctx context.Context) (uint64, error) {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs PendingRelaySubmit::wait")
}

// PendingRelaySync is a sync the actor has accepted for queueing.
type PendingRelaySync struct {
	Response *OneshotReceiver[error]
}

func (p PendingRelaySync) Wait(ctx context.Context) error {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs PendingRelaySync::wait")
}

// SubmitRefusalCode is in-process refusal detail; the client failure's wire
// representation is unchanged.
type SubmitRefusalCode struct {
	Code core.RelayErrorCode
}

func (e SubmitRefusalCode) Error() string {
	panic("unported: mj-session-runtime/src/session_manager/handle.rs SubmitRefusalCode::fmt")
}
