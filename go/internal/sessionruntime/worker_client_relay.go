// Port of mj-session-runtime/src/worker_client/relay.rs.

package sessionruntime

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ProjectMemoryTurnSnapshotResult is the worker's turn Snapshot outcome,
// including an in-flight tool call: a sealed interface over
// ProjectMemoryTurnSnapshotBusy, ProjectMemoryTurnSnapshotInSync and
// ProjectMemoryTurnSnapshotTaken.
type ProjectMemoryTurnSnapshotResult interface{ isProjectMemoryTurnSnapshotResult() }

// ProjectMemoryTurnSnapshotBusy: the worker is busy; try later.
type ProjectMemoryTurnSnapshotBusy struct{}

// ProjectMemoryTurnSnapshotInSync: the replica is in sync with the baseline.
type ProjectMemoryTurnSnapshotInSync struct{}

// ProjectMemoryTurnSnapshotTaken: a snapshot of the replica.
type ProjectMemoryTurnSnapshotTaken struct {
	Base core.ProjectMemorySnapshot
	ID   string
	Tree core.ProjectMemorySnapshot
}

func (ProjectMemoryTurnSnapshotBusy) isProjectMemoryTurnSnapshotResult()   {}
func (ProjectMemoryTurnSnapshotInSync) isProjectMemoryTurnSnapshotResult() {}
func (ProjectMemoryTurnSnapshotTaken) isProjectMemoryTurnSnapshotResult()  {}

// memoryCancelled waits until cancel (nil: never) is done.
func memoryCancelled(ctx context.Context) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs memory_cancelled")
}

// projectMemoryTransfer owns a staged transfer until completion or an
// acknowledged abort. Closing it without completing invalidates the existing
// connection owner.
type projectMemoryTransfer struct {
	client *RelayClient
	id     uint64
}

func (t *projectMemoryTransfer) call(ctx context.Context, action core.ProjectMemoryTransferAction) (core.ProjectMemoryTransferResult, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs ProjectMemoryTransfer::call")
}

func (t *projectMemoryTransfer) abort(ctx context.Context, err error) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs ProjectMemoryTransfer::abort")
}

func (t *projectMemoryTransfer) complete() {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs ProjectMemoryTransfer::complete")
}

// close is Rust's Drop.
func (t *projectMemoryTransfer) close() {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs ProjectMemoryTransfer::drop")
}

// bulkConnectionError: a disposable proxy cannot prove that the worker or its
// Control transport died. Preserve typed protocol/application errors, but
// keep restart markers local.
func bulkConnectionError(err error) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs bulk_connection_error")
}

// withBulk runs operation on the bulk connection. Bulk failures belong to the
// disposable connection, never the Control owner.
func withBulk[T any](ctx context.Context, c *RelayClient, operation func(ctx context.Context, bulk *RelayClient) (T, error)) (T, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::with_bulk")
}

func (c *RelayClient) callBulk(ctx context.Context, request core.RelayRequest) (core.RelayResponsePayload, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::call_bulk")
}

func (c *RelayClient) CPUUsage(ctx context.Context) (*core.SessionCpuUsage, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::cpu_usage")
}

func (c *RelayClient) HistoryRequests(ctx context.Context) ([]core.HistoryRequest, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::history_requests")
}

func (c *RelayClient) CompleteHistoryRequest(ctx context.Context, result core.HistoryResult) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::complete_history_request")
}

func (c *RelayClient) GuardianRequests(ctx context.Context) ([]core.GuardianReviewRequest, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::guardian_requests")
}

func (c *RelayClient) CompleteGuardianRequest(ctx context.Context, result core.GuardianReviewResult) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::complete_guardian_request")
}

func (c *RelayClient) SessionID() string { return c.sessionID }

func (c *RelayClient) SupportsProjectMemorySync() bool {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::supports_project_memory_sync")
}

func (c *RelayClient) SupportsSlopcopLoginSync() bool {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::supports_slopcop_login_sync")
}

// SkillsArchiveFormat is the skills archive format this session's worker
// reads. A worker from before `RELAY_GZIP_SKILLS_PROTOCOL` reads only the
// uncompressed format.
func (c *RelayClient) SkillsArchiveFormat() core.SkillsArchiveFormat {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::skills_archive_format")
}

func (c *RelayClient) RelayVersion() string { return c.relayVersion }

// WorkerBuild is the content address of the executable serving this
// connection, or nil from a worker too old to report one. A controller reads
// nil as outdated: it predates the field, so it predates this controller.
func (c *RelayClient) WorkerBuild() *string { return c.workerBuild }

func (c *RelayClient) ProtocolVersion() uint32 { return c.protocolVersion }

// KnownStateDigest is the digest of the operational state this connection
// last received.
func (c *RelayClient) KnownStateDigest() *string {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::known_state_digest")
}

func (c *RelayClient) LatestOrdinal() uint64 { return c.latestOrdinal }

func (c *RelayClient) LatestDigest() string { return c.latestDigest }

func (c *RelayClient) Attach(ctx context.Context, afterOrdinal uint64, afterDigest string) (client.RelayAttachment, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::attach")
}

func (c *RelayClient) attachRequest(afterOrdinal uint64, afterDigest string) core.RelayRequest {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::attach_request")
}

func (c *RelayClient) decodeAttachment(request core.RelayRequest, response core.RelayResponsePayload) (client.RelayAttachment, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::decode_attachment")
}

// BeginCatchUp starts a bounded catch-up by capturing the relay frontier
// before the caller applies anything. Callers persist FirstPage, request
// further pages with NextCatchUpPage, and may acknowledge the fixed frontier
// after all of those pages are durable.
func (c *RelayClient) BeginCatchUp(ctx context.Context, afterOrdinal uint64, afterDigest string) (RelayCatchUp, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::begin_catch_up")
}

func catchUpFromAttachment(afterOrdinal uint64, afterDigest string, first client.RelayAttachment) (RelayCatchUp, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::catch_up_from_attachment")
}

// NextCatchUpPage fetches the next bounded page without chasing events that
// arrived after frontier was captured. A response may contain such newer
// events; the returned page is clipped at the exact ordinal-and-digest
// frontier.
func (c *RelayClient) NextCatchUpPage(ctx context.Context, previous *core.RelayCursor, frontier *core.RelayCursor) (RelayEventPage, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::next_catch_up_page")
}

func (c *RelayClient) Acknowledge(ctx context.Context, throughOrdinal uint64, throughDigest string) (core.RelayCursor, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::acknowledge")
}

func (c *RelayClient) Status(ctx context.Context) (core.RelayOperationalState, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::status")
}

// CredentialState returns the fingerprint and freshness of this session's
// harness credentials without exposing the credential bytes.
func (c *RelayClient) CredentialState(ctx context.Context) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::credential_state")
}

func (c *RelayClient) AwsCredentialsState(ctx context.Context) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::aws_credentials_state")
}

func (c *RelayClient) InstallAwsCredentials(ctx context.Context, credentials *core.AwsCredentials) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::install_aws_credentials")
}

// AwsCredentialsScope is the scope the worker recorded beside the session's
// AWS credentials; nil when none. Needs a worker at relay protocol 55 or
// later.
func (c *RelayClient) AwsCredentialsScope(ctx context.Context) (*core.AwsCredentialScope, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::aws_credentials_scope")
}

// RemoveAwsCredentials deletes the session's AWS credentials. Needs a worker
// at relay protocol 55 or later.
func (c *RelayClient) RemoveAwsCredentials(ctx context.Context) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::remove_aws_credentials")
}

// ReadRetiredLoginsAfter reads this session's retired logins after the
// given id. Callers must keep these bytes out of durable relay observations,
// logs, and archives. The booleans are Rust's tuple (complete, deferred).
func (c *RelayClient) ReadRetiredLoginsAfter(ctx context.Context, after *string) (logins []core.RetiredLoginSnapshot, complete bool, deferred bool, err error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_retired_logins_after")
}

func (c *RelayClient) AckRetiredLogin(ctx context.Context, id string, fingerprint string) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::ack_retired_login")
}

func (c *RelayClient) ReadCredentials(ctx context.Context) ([]byte, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_credentials")
}

// InstallCredentials installs credentials into the harness home fixed by this
// session's launch config.
func (c *RelayClient) InstallCredentials(ctx context.Context, data []byte) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::install_credentials")
}

func (c *RelayClient) SlopcopLoginState(ctx context.Context) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::slopcop_login_state")
}

func (c *RelayClient) InstallSlopcopLogin(ctx context.Context, login *core.SlopcopLogin) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::install_slopcop_login")
}

func (c *RelayClient) RemoveSlopcopLogin(ctx context.Context) (core.CredentialSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::remove_slopcop_login")
}

func (c *RelayClient) GithubTokenState(ctx context.Context) (core.GithubTokenSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::github_token_state")
}

func (c *RelayClient) InstallGithubToken(ctx context.Context, token string) (core.GithubTokenSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::install_github_token")
}

func (c *RelayClient) RemoveGithubToken(ctx context.Context) (core.GithubTokenSnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::remove_github_token")
}

// SkillsState returns the fingerprint of this session's synced skills trees
// without transferring the tree itself.
func (c *RelayClient) SkillsState(ctx context.Context) (core.SkillsSyncState, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::skills_state")
}

// InstallPromptContext installs background text that only the target harness
// sees, prepended to the next real prompt without creating a synthetic
// transcript turn.
func (c *RelayClient) InstallPromptContext(ctx context.Context, text string) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::install_prompt_context")
}

func (c *RelayClient) callLegacyProjectMemory(ctx context.Context, request core.RelayRequest) (core.RelayResponsePayload, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::call_legacy_project_memory")
}

// ProjectMemorySnapshot downloads the worker's replica and its baseline.
func (c *RelayClient) ProjectMemorySnapshot(ctx context.Context) (replica core.ProjectMemorySnapshot, baseline core.ProjectMemorySnapshot, err error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::project_memory_snapshot")
}

func (c *RelayClient) beginMemoryTransfer(ctx context.Context, action core.ProjectMemoryTransferAction) (core.ProjectMemoryTransferResult, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::begin_memory_transfer")
}

func (c *RelayClient) downloadProjectMemory(ctx context.Context) (core.ProjectMemorySnapshot, core.ProjectMemorySnapshot, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::download_project_memory")
}

func (c *RelayClient) ProjectMemoryTurnSnapshot(ctx context.Context, absorbed *string, headVersion core.TreeVersion) (ProjectMemoryTurnSnapshotResult, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::project_memory_turn_snapshot")
}

// FenceProjectMemorySnapshot: a successful Snapshot fences an earlier
// uncertain delivery under the worker's memory I/O semaphore. The new handout
// needs no page download.
func (c *RelayClient) FenceProjectMemorySnapshot(ctx context.Context, absorbed *string, headVersion core.TreeVersion) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::fence_project_memory_snapshot")
}

func (c *RelayClient) downloadMemoryPages(ctx context.Context, started core.ProjectMemoryTransferResult) ([]byte, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::download_memory_pages")
}

func (c *RelayClient) uploadProjectMemory(ctx context.Context, kind core.ProjectMemoryUploadKind, tree core.ProjectMemorySnapshot) (core.ProjectMemoryTransferResult, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::upload_project_memory")
}

func (c *RelayClient) DeliverProjectMemory(ctx context.Context, id string, tree core.ProjectMemorySnapshot, version core.TreeVersion) (core.ProjectMemoryDeliveryOutcome, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::deliver_project_memory")
}

func (c *RelayClient) InstallProjectMemorySnapshot(ctx context.Context, snapshot core.ProjectMemorySnapshot) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::install_project_memory_snapshot")
}

// SupportsProjectMemoryReplace is whether the worker can replace its whole
// memory tree, deletions included.
func (c *RelayClient) SupportsProjectMemoryReplace() bool {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::supports_project_memory_replace")
}

// ReplaceProjectMemoryTree replaces the worker's replica and baseline with
// tree, only if the replica still has expectedReplica.
func (c *RelayClient) ReplaceProjectMemoryTree(ctx context.Context, expectedReplica core.TreeVersion, tree core.ProjectMemorySnapshot) (core.ReplicaReplaceOutcome, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::replace_project_memory_tree")
}

// InstallSkills replaces this session's synced skills trees with an encoded
// `core.SkillsArchive`. The destination directories are fixed by the
// session's launch config and the harness skills whitelist.
func (c *RelayClient) InstallSkills(ctx context.Context, archiveBytes []byte) (core.SkillsSyncState, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::install_skills")
}

func (c *RelayClient) AttachmentPresent(ctx context.Context, reference *core.AttachmentRef) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::attachment_present")
}

// EnsureAttachment copies a verified controller blob to this session before
// admitting its reference.
func (c *RelayClient) EnsureAttachment(ctx context.Context, reference *core.AttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::ensure_attachment")
}

func (c *RelayClient) uploadAttachment(ctx context.Context, reference *core.AttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::upload_attachment")
}

// CacheAttachment recovers the local copy needed for queue editing and
// resubmission.
func (c *RelayClient) CacheAttachment(ctx context.Context, reference *core.AttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::cache_attachment")
}

func (c *RelayClient) downloadAttachment(ctx context.Context, reference *core.AttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::download_attachment")
}

func (c *RelayClient) FileAttachmentPresent(ctx context.Context, reference *core.FileAttachmentRef) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::file_attachment_present")
}

// EnsureFileAttachment copies a verified controller blob to this session
// before admitting its reference.
func (c *RelayClient) EnsureFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::ensure_file_attachment")
}

func (c *RelayClient) uploadFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::upload_file_attachment")
}

// CacheFileAttachment recovers the local copy needed for queue editing and
// resubmission.
func (c *RelayClient) CacheFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::cache_file_attachment")
}

func (c *RelayClient) downloadFileAttachment(ctx context.Context, reference *core.FileAttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::download_file_attachment")
}

// CacheAttachments is best-effort recovery caching for editing and
// resubmitting externally queued prompts. A Bulk failure must never block
// session adoption or event projection while Control is healthy. Stop the
// batch on a dead proxy; report permanent per-blob failures and continue with
// the remaining blobs.
func (c *RelayClient) CacheAttachments(ctx context.Context, images []core.AttachmentRef, files []core.FileAttachmentRef) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::cache_attachments")
}

func (c *RelayClient) requireFileAttachmentProtocol() error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::require_file_attachment_protocol")
}

// AttachmentPresence queries presence in reference order before any upload
// mutates the worker.
func (c *RelayClient) AttachmentPresence(ctx context.Context, images []core.AttachmentRef, files []core.FileAttachmentRef) (imagesPresent []bool, filesPresent []bool, err error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::attachment_presence")
}

func (c *RelayClient) Submit(ctx context.Context, commandID string, command core.RelayCommand) (uint64, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::submit")
}

// ReadQueuedCommand is the command the relay holds for a queued entry (nil
// when none) and the ordinal it was accepted at.
func (c *RelayClient) ReadQueuedCommand(ctx context.Context, commandID string) (core.RelayCommand, *uint64, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_queued_command")
}

func (c *RelayClient) ReadCheckpointMailbox(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CanonicalMailbox, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_checkpoint_mailbox")
}

// ReadCheckpointMailboxPages is the whole mailbox at the cut and the prompts
// of its queued mailbox wakes, in one cut-bound read. The worker serializes
// the cut once and serves its pages; the read fails if the relay moves past
// the cut.
func (c *RelayClient) ReadCheckpointMailboxPages(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CheckpointMailboxRead, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_checkpoint_mailbox_pages")
}

func (c *RelayClient) ReadCheckpointQuotaInput(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (core.CanonicalQuotaInput, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_checkpoint_quota_input")
}

func (c *RelayClient) ReadCheckpointNativeUse(ctx context.Context, barrierCommandID string, cut core.RelayCursor) (*core.NativeSessionUseEvidence, *string, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_checkpoint_native_use")
}

func (c *RelayClient) ReadPendingElicitation(ctx context.Context, elicitationID string) (*core.ElicitationRequest, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_pending_elicitation")
}

func (c *RelayClient) SetAdoptionWaitProgress(progress *WatchSender[*[]string]) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::set_adoption_wait_progress")
}

func (c *RelayClient) LiveSessionBaseline(ctx context.Context) (core.LiveSessionBaseline, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::live_session_baseline")
}

func (c *RelayClient) readLiveSessionBaseline(ctx context.Context) (core.LiveSessionBaseline, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::read_live_session_baseline")
}

// CommandRetentionStatus is a worker's command-retention state: whether it
// holds the retention intent and the command ids it retains (Rust's
// `(bool, BTreeSet<String>)`).
type CommandRetentionStatus struct {
	Active     bool
	CommandIDs map[string]struct{}
}

// CommandRetentionStatus is nil when the worker predates retention.
func (c *RelayClient) CommandRetentionStatus(ctx context.Context) (*CommandRetentionStatus, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::command_retention_status")
}

func (c *RelayClient) UpdateCommandRetention(ctx context.Context, operationID *string, commandIDs map[string]struct{}, reconcileLegacy bool) error {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::update_command_retention")
}

// ReserveSuspendIdle reserves the idle worker for suspend: the accepted
// ordinal, or the busy reason (non-nil) that refused it.
func (c *RelayClient) ReserveSuspendIdle(ctx context.Context, commandID string) (ordinal uint64, busy core.SuspendBusyReason, err error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::reserve_suspend_idle")
}

func (c *RelayClient) ReserveIdle(ctx context.Context, commandID string) (bool, error) {
	panic("unported: mj-session-runtime/src/worker_client/relay.rs RelayClient::reserve_idle")
}
