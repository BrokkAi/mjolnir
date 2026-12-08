//! Wire protocol for the durable ACP relay: request/response envelopes,
//! error shapes, and newline-delimited JSON framing. This module is pure
//! serde plus byte-oriented framing; it has no filesystem or state-machine
//! concerns of its own.

use std::io::{BufRead, Write};
use std::path::PathBuf;

use anyhow::{Context, Result, anyhow, bail};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize, Serializer};

use crate::elicitation::ElicitationResponse;
use crate::project_memory::{
    ProjectMemoryManifest, ProjectMemorySnapshot, ReplicaReplaceOutcome, TreeVersion,
};

use super::snapshot::{RelayCommand, RelayEvent, RelayOperationalState};
use super::{
    MAX_FRAME_BYTES, RELAY_LEGACY_MAILBOX_PROTOCOL, RELAY_MIN_PROTOCOL_VERSION,
    RELAY_PROTOCOL_VERSION,
};

/// Mirror namespace for checkpoint NativeArtifact paths.
pub const LIVE_SYNC_NATIVE_PREFIX: &str = "native/";

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RelayVersionRange {
    pub min: u32,
    pub max: u32,
}

impl RelayVersionRange {
    pub const CURRENT: Self = Self {
        min: RELAY_MIN_PROTOCOL_VERSION,
        max: RELAY_PROTOCOL_VERSION,
    };

    pub const fn contains(self, version: u32) -> bool {
        self.min <= version && version <= self.max
    }

    pub fn negotiate(self, peer: Self) -> Option<u32> {
        let minimum = self.min.max(peer.min);
        let maximum = self.max.min(peer.max);
        (minimum <= maximum).then_some(maximum)
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum SyncType {
    AppendLog,
    CompressedAppendLog,
    WholeFile,
    SqlitePages,
}

/// A file already present in the daemon mirror. The inode detects replacement
/// even when the tail happens to be identical.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct KnownFile {
    pub path: String,
    pub sync_type: SyncType,
    pub inode: Option<String>,
    pub state: KnownFileState,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum KnownFileState {
    Append {
        len: u64,
        tail_sha256: String,
    },
    Whole {
        sha256: String,
    },
    Pages {
        page_size: u32,
        page_hashes: Vec<String>,
    },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SyncFile {
    pub path: String,
    pub sync_type: SyncType,
    pub inode: Option<String>,
    pub delta: SyncFileDelta,
}

/// A daemon-owned repository location and capture policy on the worker target.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SyncRepository {
    pub id: String,
    pub checkout: std::path::PathBuf,
    pub primary: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub managed: bool,
    pub origin_override: Option<String>,
    #[serde(default, skip_serializing_if = "AcceptedOrigin::is_not_accepted")]
    pub accepted_origin: AcceptedOrigin,
    pub cutoff: Option<Vec<String>>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", content = "url", rename_all = "snake_case")]
pub enum AcceptedOrigin {
    #[default]
    NotAccepted,
    Url(String),
    NoOrigin,
    PresentUrlUnknown,
}

impl AcceptedOrigin {
    fn is_not_accepted(&self) -> bool {
        matches!(self, Self::NotAccepted)
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RepositoryGitCapture {
    pub id: String,
    pub capture: GitCapture,
}

/// Outcome of capturing this worker's checkout. Failed captures inherit the
/// previously published Git part; an initial owned capture must succeed.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum GitCapture {
    Borrowed,
    Captured,
    Retained { checkout: PathBuf },
    Failed { error: String },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum SyncFileDelta {
    Unchanged,
    Append {
        from: u64,
        to: u64,
        range_sha256: String,
    },
    Whole {
        len: u64,
        sha256: String,
    },
    Pages {
        page_size: u32,
        page_count: u32,
        changed: Vec<u32>,
    },
}

/// Connection-only memory tree. Plain trees retain the pre-44 wire shape.
/// Compression and expansion must run on a blocking thread; expansion has no
/// size cap because both endpoints are trusted mj processes.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(untagged, deny_unknown_fields)]
pub enum ProjectMemoryWireTree {
    Plain(ProjectMemorySnapshot),
    Gzip { gzip: String },
}

impl ProjectMemoryWireTree {
    pub fn encode(tree: ProjectMemorySnapshot, protocol: u32) -> Result<Self> {
        if protocol < super::RELAY_COMPRESSED_PROJECT_MEMORY_PROTOCOL {
            return Ok(Self::Plain(tree));
        }
        use base64::Engine;
        let mut encoder = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::default());
        serde_json::to_writer(&mut encoder, &tree.files)
            .context("compress project memory files")?;
        let bytes = encoder.finish().context("finish project memory gzip")?;
        Ok(Self::Gzip {
            gzip: base64::engine::general_purpose::STANDARD.encode(bytes),
        })
    }

    pub fn decode(self) -> Result<ProjectMemorySnapshot> {
        match self {
            Self::Plain(tree) => Ok(tree),
            Self::Gzip { gzip } => {
                use base64::Engine;
                let bytes = base64::engine::general_purpose::STANDARD
                    .decode(gzip)
                    .context("decode project memory base64")?;
                let decoder = flate2::read::GzDecoder::new(bytes.as_slice());
                let files =
                    serde_json::from_reader(decoder).context("decompress project memory files")?;
                Ok(ProjectMemorySnapshot { files })
            }
        }
    }
}

/// The complete connection-only project-memory snapshot transferred in
/// protocol 59. Serializing this value once gives every page the same frozen
/// baseline and replica, even if either tree changes while pages are read.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ProjectMemoryWireSnapshot {
    pub baseline: ProjectMemoryWireTree,
    pub replica: ProjectMemoryWireTree,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ProjectMemoryTurnSnapshot {
    pub base: ProjectMemoryWireTree,
    pub id: String,
    pub tree: ProjectMemoryWireTree,
}

/// The manifests of a turn snapshot (protocol 111). `tree` is `None` when the
/// replica equals `base`, so a worker that made no edits sends one manifest.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ProjectMemoryTurnManifest {
    pub id: String,
    pub base: ProjectMemoryManifest,
    pub tree: Option<ProjectMemoryManifest>,
}

/// File contents keyed by their SHA-256 digest.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ProjectMemoryBlobBatch {
    pub blobs: std::collections::BTreeMap<String, String>,
}

/// The merged tree as a manifest, with only the contents the worker does not
/// already hold from its frozen snapshot.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ProjectMemoryDeliverDelta {
    pub manifest: ProjectMemoryManifest,
    pub blobs: std::collections::BTreeMap<String, String>,
}

/// Serialize `value` as gzip-compressed JSON bytes. Run on a blocking thread.
pub fn encode_gzip_json<T: Serialize>(value: &T) -> Result<Vec<u8>> {
    let mut encoder = flate2::write::GzEncoder::new(Vec::new(), flate2::Compression::fast());
    serde_json::to_writer(&mut encoder, value).context("compress project-memory transfer")?;
    encoder.finish().context("finish project-memory gzip")
}

/// Inverse of [`encode_gzip_json`]. Run on a blocking thread; expansion has no
/// size cap because both endpoints are trusted mj processes.
pub fn decode_gzip_json<T: DeserializeOwned>(bytes: &[u8]) -> Result<T> {
    serde_json::from_reader(flate2::read::GzDecoder::new(bytes))
        .context("decompress project-memory transfer")
}

impl ProjectMemoryWireSnapshot {
    pub fn encode(
        baseline: ProjectMemorySnapshot,
        replica: ProjectMemorySnapshot,
        protocol: u32,
    ) -> Result<Vec<u8>> {
        let snapshot = Self {
            baseline: ProjectMemoryWireTree::encode(baseline, protocol)?,
            replica: ProjectMemoryWireTree::encode(replica, protocol)?,
        };
        serde_json::to_vec(&snapshot).context("serialize project memory transfer snapshot")
    }

    pub fn decode(bytes: &[u8]) -> Result<(ProjectMemorySnapshot, ProjectMemorySnapshot)> {
        let snapshot: Self =
            serde_json::from_slice(bytes).context("parse project memory transfer snapshot")?;
        Ok((snapshot.baseline.decode()?, snapshot.replica.decode()?))
    }
}

/// Actions carried by the protocol-59 connection-only project-memory transfer
/// method. `chunk` fields contain standard-base64 encoded serialized bytes.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(
    tag = "action",
    content = "params",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum ProjectMemoryTransferAction {
    BeginSnapshot,
    BeginTurnSnapshot {
        absorbed: Option<String>,
        head_version: TreeVersion,
    },
    /// Protocol 111: [`BeginTurnSnapshot`](Self::BeginTurnSnapshot) answered
    /// with a [`ProjectMemoryTurnManifest`] instead of both trees.
    BeginTurnManifest {
        absorbed: Option<String>,
        head_version: TreeVersion,
    },
    /// Protocol 111: contents of the frozen turn snapshot, by digest.
    ReadTurnBlobs {
        id: String,
        digests: Vec<String>,
    },
    ReadSnapshotPage {
        transfer_id: u64,
        offset: u64,
    },
    BeginUpload {
        kind: ProjectMemoryUploadKind,
        total_bytes: u64,
    },
    AppendUpload {
        transfer_id: u64,
        offset: u64,
        chunk: String,
    },
    CommitUpload {
        transfer_id: u64,
    },
    Abort {
        transfer_id: u64,
    },
}

/// Semantics applied when a complete project-memory upload is committed.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(
    tag = "kind",
    content = "params",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum ProjectMemoryUploadKind {
    InstallSnapshot,
    ReplaceTree {
        expected_replica: TreeVersion,
    },
    Deliver {
        id: String,
        version: TreeVersion,
    },
    /// Protocol 111: the upload is a [`ProjectMemoryDeliverDelta`].
    DeliverDelta {
        id: String,
        version: TreeVersion,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ProjectMemoryDeliveryOutcome {
    Delivered,
    Dirty,
    Stale,
    Busy,
}

/// Results returned by protocol-59 project-memory transfer actions.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(
    tag = "action",
    content = "data",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum ProjectMemoryTransferResult {
    InSync,
    Busy,
    SnapshotStarted {
        transfer_id: u64,
        total_bytes: u64,
    },
    SnapshotPage {
        transfer_id: u64,
        offset: u64,
        next_offset: u64,
        complete: bool,
        chunk: String,
    },
    UploadStarted {
        transfer_id: u64,
    },
    UploadProgress {
        transfer_id: u64,
        next_offset: u64,
    },
    Installed,
    Replaced {
        outcome: ReplicaReplaceOutcome,
    },
    Delivered {
        outcome: ProjectMemoryDeliveryOutcome,
    },
    Aborted {
        transfer_id: u64,
    },
}

/// Largest raw byte slice that fits in a protocol-59 append request, using
/// the exact serialized envelope overhead and base64 expansion.
pub fn project_memory_transfer_request_chunk_bytes(
    protocol_version: u32,
    request_id: &str,
) -> Result<usize> {
    let envelope = RelayRequestEnvelope {
        request_id: request_id.to_owned(),
        protocol_version,
        request: RelayRequest::ProjectMemoryTransfer {
            action: ProjectMemoryTransferAction::AppendUpload {
                transfer_id: u64::MAX,
                offset: u64::MAX,
                chunk: String::new(),
            },
        },
    };
    relay_transfer_chunk_capacity(&envelope)
}

/// Largest raw byte slice that fits in a protocol-59 snapshot-page response,
/// using the exact serialized envelope overhead and base64 expansion.
pub fn project_memory_transfer_response_chunk_bytes(
    protocol_version: u32,
    request_id: &str,
) -> Result<usize> {
    let envelope = RelayResponseEnvelope {
        request_id: request_id.to_owned(),
        protocol_version,
        body: RelayResponseBody::Ok {
            payload: RelayResponsePayload::ProjectMemoryTransfer {
                result: ProjectMemoryTransferResult::SnapshotPage {
                    transfer_id: u64::MAX,
                    offset: u64::MAX,
                    next_offset: u64::MAX,
                    complete: false,
                    chunk: String::new(),
                },
            },
        },
    };
    relay_transfer_chunk_capacity(&envelope)
}

pub fn relay_transfer_chunk_capacity(envelope: &impl Serialize) -> Result<usize> {
    // The base64 field is empty in the serialized template, so its encoded
    // length can be added without JSON escaping. Include the newline because
    // the worker's bounded reader counts it against the frame budget.
    let overhead = serde_json::to_vec(envelope)?.len().saturating_add(1);
    let remaining = MAX_FRAME_BYTES
        .checked_sub(overhead)
        .context("snapshot transfer envelope exceeds relay frame budget")?;
    let capacity = (remaining / 4) * 3;
    anyhow::ensure!(
        capacity > 0,
        "snapshot transfer envelope leaves no room for a chunk"
    );
    Ok(capacity)
}

/// Most digests a protocol-111 `ReadTurnBlobs` request can carry, from the
/// exact serialized envelope overhead and the frame budget. Each digest adds
/// 64 characters, two quotes and a comma.
pub fn project_memory_read_blobs_max_digests(
    protocol_version: u32,
    request_id: &str,
    handout_id: &str,
) -> Result<usize> {
    const DIGEST_BYTES: usize = 64 + 3;
    let envelope = RelayRequestEnvelope {
        request_id: request_id.to_owned(),
        protocol_version,
        request: RelayRequest::ProjectMemoryTransfer {
            action: ProjectMemoryTransferAction::ReadTurnBlobs {
                id: handout_id.to_owned(),
                digests: Vec::new(),
            },
        },
    };
    let overhead = serde_json::to_vec(&envelope)?.len().saturating_add(1);
    let max = MAX_FRAME_BYTES
        .checked_sub(overhead)
        .context("blob request envelope exceeds relay frame budget")?
        / DIGEST_BYTES;
    anyhow::ensure!(
        max >= 1,
        "blob request envelope leaves no room for a digest"
    );
    Ok(max)
}

/// A request on the new controller-to-relay boundary. ACP payloads remain ACP
/// payloads; only durability and queue-control operations are Hel-specific.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(
    tag = "method",
    content = "params",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum RelayRequest {
    RequestQuiesce {
        operation: String,
        checkout: std::path::PathBuf,
        child_sessions: Vec<String>,
        barrier_command_id: String,
        expected: super::RelayCursor,
    },
    PrepareSync {
        known: Vec<KnownFile>,
        repositories: Vec<SyncRepository>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        report_directories: Option<Vec<std::path::PathBuf>>,
    },
    ReadSyncRange {
        prepare_id: String,
        file: String,
        offset: u64,
        len: u64,
    },
    ReleaseSync {
        prepare_id: String,
    },
    SubmitPeerMailbox {
        command_id: String,
        event: crate::mailbox::MailboxEvent,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        after_event_keys: Vec<String>,
    },
    ClaimSubagentRequests {
        request_ids: Vec<String>,
    },
    Hello {
        controller_version: String,
        supported: RelayVersionRange,
    },
    /// Report an Antigravity native `Stop` hook firing to the owning worker.
    AntigravityStop {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        conversation_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        fully_idle: Option<bool>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        termination_reason: Option<String>,
    },
    Attach {
        after_ordinal: u64,
        after_digest: String,
        /// The digest of the operational state the controller holds, from
        /// [`RelayResponsePayload::Attached`]. Protocol 57.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        known_state_digest: Option<String>,
    },
    Acknowledge {
        through_ordinal: u64,
        through_digest: String,
    },
    Submit {
        command_id: String,
        command: RelayCommand,
    },
    /// Atomically hold queue dispatch for a same-target in-place Move, bound to
    /// `expected_store_id`, and return the pending command IDs captured when
    /// the hold was taken. Idempotent by `operation_id`. Protocol 81.
    HoldInPlaceMoveDispatch {
        operation_id: String,
        expected_store_id: String,
    },
    /// Idempotently discard held pending commands for an active in-place Move
    /// hold matching `operation_id` and `expected_store_id`. Protocol 81.
    DiscardHeldMoveCommands {
        operation_id: String,
        expected_store_id: String,
        command_ids: Vec<String>,
    },
    /// Submit a continuation command to the head (index 0) of the pending queue
    /// while `operation_id` holds dispatch on `expected_store_id`. Protocol 81.
    SubmitFront {
        operation_id: String,
        expected_store_id: String,
        command_id: String,
        command: RelayCommand,
    },
    /// Idempotently release an in-place Move dispatch hold for `operation_id`
    /// on `expected_store_id` and resume queue promotion. Protocol 81.
    ReleaseInPlaceMoveDispatch {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        expected_harness_restarted: Option<bool>,
        operation_id: String,
        expected_store_id: String,
    },
    /// Restart only the harness bridge process under a new launch configuration
    /// without stopping the worker daemon or its non-harness processes.
    /// Protocol 81.
    RestartHarnessInPlace {
        operation_id: String,
        expected_store_id: String,
        launch_config: Box<crate::worker_launch::WorkerLaunchConfig>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        candidate_id: Option<String>,
    },
    CommandRetentionStatus,
    /// Freeze a coherent current-state recovery cut on this connection.
    BeginLiveBaseline,
    ReadLiveBaselinePage {
        offset: u64,
    },
    AbortLiveBaseline,
    ReadQueuedCommand {
        command_id: String,
    },
    /// The mail the relay holds at the cut of a ready checkpoint barrier.
    /// Refused unless that barrier is ready at exactly `cut` and nothing has
    /// been journaled since, so the answer describes the archived cut.
    /// Protocol 75.
    ReadCheckpointMailbox {
        barrier_command_id: String,
        cut: super::snapshot::RelayCursor,
    },
    /// Page quota-interrupted input serialized as UTF-8 JSON at the checkpoint
    /// cut. Protocol 96; a controller at protocol 97 reads it, with the rest of
    /// the mailbox, through `ReadCheckpointMailboxPage`.
    ReadCheckpointQuotaInput {
        barrier_command_id: String,
        cut: super::snapshot::RelayCursor,
        offset: u64,
    },
    /// One page of a `CheckpointMailboxRead` serialized as UTF-8 JSON: the
    /// whole mailbox at the cut of a ready checkpoint barrier and the prompts
    /// of the mailbox wakes queued there. The relay serializes the cut once and
    /// serves every page from that text. Refused unless that barrier is ready
    /// at exactly `cut` and nothing has been journaled since.
    /// Protocol 97.
    ReadCheckpointMailboxPage {
        barrier_command_id: String,
        cut: super::snapshot::RelayCursor,
        offset: u64,
    },
    /// The worker-owned native-session-use evidence at the cut of a ready
    /// checkpoint barrier. Refused unless that barrier is ready at exactly
    /// `cut` and nothing has been journaled since.
    /// Protocol 80.
    ReadCheckpointNativeUse {
        barrier_command_id: String,
        cut: super::snapshot::RelayCursor,
        /// UTF-8 byte offset into pending context; absent starts at zero. Each
        /// page uses the same barrier and cut.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pending_context_offset: Option<u64>,
    },
    ReadPendingElicitation {
        elicitation_id: String,
    },
    /// Register operation-owned retry receipts before submitting any of its commands.
    UpdateCommandRetention {
        operation_id: Option<String>,
        command_ids: std::collections::BTreeSet<String>,
        /// Consume upgrade protection once; a late reconciliation cannot undo newer pins.
        reconcile_legacy: bool,
    },
    Status,
    /// Atomically lease pending mailbox events to a harness tool hook.
    DrainMailbox {
        hook_event: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        conversation_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        initial_num_steps: Option<i64>,
    },
    /// Confirm that a hook wrote and flushed the leased events to its output.
    AckMailbox {
        lease_id: String,
    },
    /// Atomically admit a checkpoint barrier only when no work would be lost.
    /// Uses the existing barrier journal and connection-disconnect cleanup.
    ReserveIdle {
        command_id: String,
    },
    ReserveSuspendIdle {
        command_id: String,
    },
    AttachmentPresent {
        reference: crate::attachment::AttachmentRef,
    },
    InstallAttachment {
        reference: crate::attachment::AttachmentRef,
        data: String,
    },
    ReadAttachment {
        reference: crate::attachment::AttachmentRef,
    },
    FileAttachmentPresent {
        reference: crate::attachment::FileAttachmentRef,
    },
    InstallFileAttachment {
        reference: crate::attachment::FileAttachmentRef,
        data: String,
    },
    ReadFileAttachment {
        reference: crate::attachment::FileAttachmentRef,
    },
    /// Add hidden background context attached to the next real prompt.
    /// This mutates only the relay-private snapshot and is never projected as
    /// conversation history.
    InstallPromptContext {
        text: String,
    },
    /// Read the session-private memory replica and the baseline it was seeded
    /// from. Connection-only: memory content never enters the relay journal.
    ProjectMemorySnapshot,
    /// Install a controller-reconciled tree into both the replica and its
    /// baseline for the next three-way synchronization.
    InstallProjectMemorySnapshot {
        snapshot: ProjectMemoryWireTree,
    },
    /// Replace the complete session replica and baseline only if the replica
    /// still matches the tree the controller read.
    ReplaceProjectMemoryTree {
        expected_replica: TreeVersion,
        tree: ProjectMemoryWireTree,
    },
    /// Transfer a frozen project-memory snapshot or a compare-and-replace tree
    /// over bounded connection-only pages. Protocol 59.
    ProjectMemoryTransfer {
        action: ProjectMemoryTransferAction,
    },
    /// Connection-only CPU measurement; never journaled.
    CpuUsage,
    /// Report non-secret metadata for this session's harness credentials.
    /// The runtime handles credential requests on the connection and never
    /// passes them through the durable relay.
    CredentialState,
    /// Read this session's harness credential file as base64. The payload is
    /// connection-only and must never enter relay state or observations.
    ReadCredentials,
    ReadRetiredLogins {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        after: Option<String>,
    },
    AckRetiredLogin {
        id: String,
        fingerprint: String,
    },
    /// Install a base64-encoded credential file into this session's harness
    /// home. The destination path is fixed by the worker launch config.
    InstallCredentials {
        data: String,
    },
    /// Report non-secret metadata for this session's synced skills trees.
    /// Handled on the connection like credential requests; the durable relay
    /// never sees them.
    SkillsState,
    /// Replace this session's synced skills trees with a base64-encoded
    /// `skills` archive. The destination directories are fixed by the
    /// worker launch config and the harness skills whitelist.
    InstallSkills {
        data: String,
    },
    /// Report whether this worker has a synchronized GitHub CLI token and its
    /// non-secret fingerprint. This request is connection-only.
    GithubTokenState,
    /// Install the controller's current GitHub CLI token into worker-private
    /// runtime storage. The token never enters durable relay state.
    InstallGithubToken {
        data: String,
    },
    /// Remove the worker's synchronized GitHub CLI token.
    RemoveGithubToken,
    /// AWS credentials stay on the control connection, outside the journal.
    AwsCredentialsState,
    InstallAwsCredentials {
        data: String,
        /// Which role and session Mjolnir issued these credentials for, kept
        /// beside the secret. Sent only to workers at protocol 55 or later.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        scope: Option<crate::aws_credentials::AwsCredentialScope>,
    },
    /// Delete the session's AWS credentials.
    RemoveAwsCredentials,
    /// The scope recorded beside the session's AWS credentials, if any, and
    /// the AWS profile the session was staged with.
    AwsCredentialsScope,
    /// The host's slopcop login, like the GitHub token, stays on the control
    /// connection, outside the journal.
    SlopcopLoginState,
    InstallSlopcopLogin {
        data: String,
    },
    RemoveSlopcopLogin,
    /// Resolve one in-flight form. Only its rendered, masked reply is journaled.
    RespondElicitation {
        elicitation_id: String,
        response: ElicitationResponse,
    },
    /// Stop one task from the current process-local background-work level.
    /// The opaque id must come from `RelayOperationalState.background_commands`.
    StopBackgroundTask {
        background_task_id: String,
    },
    /// Fetch controller work queued by the parent session's private MCP
    /// socket. Connection-only: request payloads do not enter chat history.
    SubagentRequests,
    /// Acknowledge the previous page and fetch bounded changes on this connection.
    PollSubagentQueue {
        acknowledged: Option<u64>,
    },
    /// Answer once the worker's latest event ordinal or operational state
    /// digest differs from these, or this connection's sub-agent queue has
    /// changes it has not polled, or after [`RELAY_CHANGE_WAIT_BOUND`] with
    /// none of them. Connection-only. Protocol 58.
    WaitForChange {
        after_ordinal: u64,
        state_digest: Option<String>,
    },
    /// Connection-only operator-away control; never journaled as a command.
    SetOperatorAway {
        away: bool,
        revision: u64,
    },
    /// Open or close worker-owned admission for requests that change child
    /// state. Closing is serialized with the private MCP queue's enqueue lock.
    SetSubagentAdmission {
        open: bool,
    },
    /// Connection-only history queries; never part of the durable transcript.
    HistoryQuery {
        query: crate::history::HistoryQuery,
    },
    HistoryRequests,
    CompleteHistoryRequest {
        result: crate::history::HistoryResult,
    },
    GuardianRequests,
    CompleteGuardianRequest {
        result: crate::guardian::GuardianReviewResult,
    },
    /// Acknowledge a completed MCP request and cache its bounded answer for
    /// subsequent tool calls and restart recovery.
    CompleteSubagentRequest {
        result: crate::subagent::SubagentToolResult,
    },
    /// Capture repository changes or advance their review baseline.
    Reviewer {
        /// Legacy routing field retained for older workers; capture uses no role.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        role: Option<String>,
        request: ReviewerRequest,
    },
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum CaptureScope {
    #[default]
    PushableCommits,
}

/// Worker-owned repository operations used by the review host.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "action", content = "params", rename_all = "snake_case")]
pub enum ReviewerRequest {
    /// Capture committed changes since the push review base. `scope` and
    /// `baselines` remain on the wire for older workers.
    CaptureDelta {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        repositories: Option<Vec<std::path::PathBuf>>,
        #[serde(default)]
        scope: CaptureScope,
        baselines: std::collections::BTreeMap<std::path::PathBuf, String>,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        default_base: bool,
    },
    /// Record `trees`, the `current_tree` ids of a reviewed capture, as the new
    /// review baselines, pinning each so a later `git gc` cannot collect it.
    RecordReviewed {
        trees: std::collections::BTreeMap<std::path::PathBuf, (String, String)>,
        #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
        stacked: std::collections::BTreeMap<std::path::PathBuf, String>,
    },
    /// Record `trees` as overridden: a push of that tree is allowed, but unlike
    /// `RecordReviewed` it does not become the base of the next push review.
    RecordOverridden {
        trees: std::collections::BTreeMap<std::path::PathBuf, (String, String)>,
        #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
        stacked: std::collections::BTreeMap<std::path::PathBuf, String>,
    },
    /// Make `commit` the base of the next push review of one repository. The
    /// worker resolves `path` like a scoped capture (the working directory when
    /// absent) and `commit` as any revision, and refuses unless the commit's
    /// tree was recorded as reviewed or overridden.
    SetReviewBase {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        path: Option<std::path::PathBuf>,
        commit: String,
    },
    /// Name the repository root each of `paths` selects, as a scoped capture
    /// resolves them (a relative path is read against the working directory),
    /// and change nothing: no ref is written and no capture is taken.
    ResolveRepositories { paths: Vec<std::path::PathBuf> },
}

/// What one repository contributed to a cumulative review delta.
#[derive(Debug, Clone, PartialEq, Eq, Default, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RepoDelta {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stacked: Option<String>,
    pub root: std::path::PathBuf,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_commit: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub head_commit: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub base_kind: Option<String>,
    /// The tree-ish `patch` is diffed from: the baseline, with every change
    /// the turn did not write already in it (see `merged_in`). `None` when
    /// there is no usable baseline and coverage starts at this capture.
    pub baseline_tree: Option<String>,
    /// The capture, which a completed review records as the next baseline: a
    /// Git tag naming the captured tree and the HEAD it was taken at, or a
    /// bare tree id from an earlier worker. Either is a tree-ish.
    pub current_tree: String,
    /// Unified diff, bounded worker-side; an empty patch means this repository
    /// has nothing to review.
    pub patch: String,
    /// Human-readable file and line totals, computed from the untruncated
    /// patch so bounding cannot make a change look smaller than it is.
    pub diffstat: String,
    pub changed_lines: usize,
    /// Lines added and removed in each changed file, from `git diff --numstat`
    /// between the baseline and the captured tree. Like `diffstat` it is
    /// computed from the whole change, so it lists every file even when
    /// `patch` was cut short. Empty when there is no usable baseline, and from
    /// a worker that predates it.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub files: Vec<FileLineChange>,
    /// Commits of other history the turn merged, pulled or switched to. Their
    /// changes are part of `baseline_tree`, so `patch` holds only the turn's
    /// own commits, how it resolved its merges, and its uncommitted edits.
    /// Empty from a worker that predates it.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub merged_in: Vec<String>,
    /// Why the worker could not tell the turn's commits from other history,
    /// so `patch` may hold changes the turn pulled, merged or switched to.
    /// `None` when it could, and from a worker that predates it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unattributed: Option<String>,
    /// Reason a push was recorded without review because Git cannot construct
    /// the merged review point. Older workers omit this field.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub push_review_warning: Option<String>,
}

/// One changed file's line counts in a review capture.
#[derive(Debug, Clone, PartialEq, Eq, Default, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FileLineChange {
    /// The file's path in the captured tree, relative to the repository root.
    pub path: String,
    /// The path it was renamed or copied from, when Git detected one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub old_path: Option<String>,
    pub insertions: usize,
    pub deletions: usize,
    /// Git reports no line counts for a binary file.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub binary: bool,
}

impl ReviewerRequest {
    pub const fn action_name(&self) -> &'static str {
        match self {
            Self::CaptureDelta { .. } => "reviewer_capture_delta",
            Self::RecordReviewed { .. } => "reviewer_record_reviewed",
            Self::RecordOverridden { .. } => "reviewer_record_overridden",
            Self::SetReviewBase { .. } => "reviewer_set_review_base",
            Self::ResolveRepositories { .. } => "reviewer_resolve_repositories",
        }
    }
}

impl RelayRequest {
    pub const fn method_name(&self) -> &'static str {
        match self {
            Self::RequestQuiesce { .. } => "request_quiesce",
            Self::SubmitPeerMailbox { .. } => "submit_peer_mailbox",
            Self::ClaimSubagentRequests { .. } => "claim_subagent_requests",
            Self::Hello { .. } => "hello",
            Self::AntigravityStop { .. } => "antigravity_stop",
            Self::Attach { .. } => "attach",
            Self::Acknowledge { .. } => "acknowledge",
            Self::Submit { .. } => "submit",
            Self::HoldInPlaceMoveDispatch { .. } => "hold_in_place_move_dispatch",
            Self::DiscardHeldMoveCommands { .. } => "discard_held_move_commands",
            Self::SubmitFront { .. } => "submit_front",
            Self::ReleaseInPlaceMoveDispatch { .. } => "release_in_place_move_dispatch",
            Self::RestartHarnessInPlace { .. } => "restart_harness_in_place",
            Self::ReadPendingElicitation { .. } => "read_pending_elicitation",
            Self::ReadQueuedCommand { .. } => "read_queued_command",
            Self::ReadCheckpointMailbox { .. } => "read_checkpoint_mailbox",
            Self::ReadCheckpointMailboxPage { .. } => "read_checkpoint_mailbox_page",
            Self::ReadCheckpointQuotaInput { .. } => "read_checkpoint_quota_input",
            Self::ReadCheckpointNativeUse { .. } => "read_checkpoint_native_use",
            Self::BeginLiveBaseline => "begin_live_baseline",
            Self::ReadLiveBaselinePage { .. } => "read_live_baseline_page",
            Self::AbortLiveBaseline => "abort_live_baseline",
            Self::CommandRetentionStatus => "command_retention_status",
            Self::UpdateCommandRetention { .. } => "update_command_retention",
            Self::Status => "status",
            Self::DrainMailbox { .. } => "drain_mailbox",
            Self::AckMailbox { .. } => "ack_mailbox",
            Self::ReserveIdle { .. } => "reserve_idle",
            Self::ReserveSuspendIdle { .. } => "reserve_suspend_idle",
            Self::InstallPromptContext { .. } => "install_prompt_context",
            Self::PrepareSync { .. } => "prepare_sync",
            Self::ReadSyncRange { .. } => "read_sync_range",
            Self::ReleaseSync { .. } => "release_sync",
            Self::ProjectMemorySnapshot => "project_memory_snapshot",
            Self::InstallProjectMemorySnapshot { .. } => "install_project_memory_snapshot",
            Self::ReplaceProjectMemoryTree { .. } => "replace_project_memory_tree",
            Self::ProjectMemoryTransfer { .. } => "project_memory_transfer",
            Self::AttachmentPresent { .. } => "attachment_present",
            Self::InstallAttachment { .. } => "install_attachment",
            Self::ReadAttachment { .. } => "read_attachment",
            Self::FileAttachmentPresent { .. } => "file_attachment_present",
            Self::InstallFileAttachment { .. } => "install_file_attachment",
            Self::ReadFileAttachment { .. } => "read_file_attachment",
            Self::CpuUsage => "cpu_usage",
            Self::CredentialState => "credential_state",
            Self::ReadCredentials => "read_credentials",
            Self::ReadRetiredLogins { .. } => "read_retired_logins",
            Self::AckRetiredLogin { .. } => "ack_retired_login",
            Self::InstallCredentials { .. } => "install_credentials",
            Self::SkillsState => "skills_state",
            Self::InstallSkills { .. } => "install_skills",
            Self::GithubTokenState => "github_token_state",
            Self::InstallGithubToken { .. } => "install_github_token",
            Self::RemoveGithubToken => "remove_github_token",
            Self::AwsCredentialsState => "aws_credentials_state",
            Self::InstallAwsCredentials { .. } => "install_aws_credentials",
            Self::RemoveAwsCredentials => "remove_aws_credentials",
            Self::AwsCredentialsScope => "aws_credentials_scope",
            Self::SlopcopLoginState => "slopcop_login_state",
            Self::InstallSlopcopLogin { .. } => "install_slopcop_login",
            Self::RemoveSlopcopLogin => "remove_slopcop_login",
            Self::RespondElicitation { .. } => "respond_elicitation",
            Self::StopBackgroundTask { .. } => "stop_background_task",
            Self::SubagentRequests => "subagent_requests",
            Self::PollSubagentQueue { .. } => "poll_subagent_queue",
            Self::WaitForChange { .. } => "wait_for_change",
            Self::SetSubagentAdmission { .. } => "set_subagent_admission",
            Self::SetOperatorAway { .. } => "set_operator_away",
            Self::HistoryQuery { .. } => "history_query",
            Self::HistoryRequests => "history_requests",
            Self::CompleteHistoryRequest { .. } => "complete_history_request",
            Self::GuardianRequests => "guardian_requests",
            Self::CompleteGuardianRequest { .. } => "complete_guardian_request",
            Self::CompleteSubagentRequest { .. } => "complete_subagent_request",
            Self::Reviewer { request, .. } => request.action_name(),
        }
    }

    /// Oldest protocol that understands this method or command payload. Form
    /// answers landed in protocol 2, hidden context in 3, project-memory sync
    /// in 4, user shell commands in 5, the reviewer sidecar in 6, the
    /// non-steering turn cancellation in 7, and project-memory replacement in
    /// protocol 31.
    pub fn minimum_protocol(&self) -> u32 {
        match self {
            Self::RequestQuiesce { .. } => super::RELAY_CUT_CHECKED_QUIESCE_PROTOCOL,
            Self::ReadRetiredLogins { .. } | Self::AckRetiredLogin { .. } => {
                super::RELAY_RETIRED_LOGIN_AND_CONTINUITY_PROTOCOL
            }
            Self::AntigravityStop { .. } => super::RELAY_ANTIGRAVITY_STOP_HOOK_PROTOCOL,
            Self::AwsCredentialsState | Self::InstallAwsCredentials { .. } => {
                super::RELAY_AWS_CREDENTIALS_PROTOCOL
            }
            Self::RemoveAwsCredentials | Self::AwsCredentialsScope => {
                super::RELAY_AWS_CREDENTIALS_REMOVAL_PROTOCOL
            }
            Self::SlopcopLoginState
            | Self::InstallSlopcopLogin { .. }
            | Self::RemoveSlopcopLogin => super::RELAY_SLOPCOP_LOGIN_PROTOCOL,
            Self::CpuUsage => super::RELAY_CPU_USAGE_PROTOCOL,
            Self::DrainMailbox { .. } | Self::AckMailbox { .. } => 33,
            Self::ReserveIdle { .. } => 21,
            Self::ReserveSuspendIdle { .. } => super::RELAY_ATOMIC_SUSPEND_PROTOCOL,
            Self::HistoryQuery { query } => query.protocol_requirement().0,
            Self::HistoryRequests | Self::CompleteHistoryRequest { .. } => 16,
            Self::GuardianRequests | Self::CompleteGuardianRequest { .. } => {
                super::RELAY_GUARDIAN_REVIEW_PROTOCOL
            }
            Self::AttachmentPresent { .. }
            | Self::InstallAttachment { .. }
            | Self::ReadAttachment { .. } => 8,
            Self::FileAttachmentPresent { .. }
            | Self::InstallFileAttachment { .. }
            | Self::ReadFileAttachment { .. } => super::RELAY_FILE_ATTACHMENT_PROTOCOL,
            Self::StopBackgroundTask { .. } => 9,
            Self::SubagentRequests | Self::CompleteSubagentRequest { .. } => 12,
            Self::SubmitPeerMailbox { .. } | Self::ClaimSubagentRequests { .. } => {
                super::RELAY_COLOCATED_P2P_PROTOCOL
            }
            Self::PollSubagentQueue { .. } => super::RELAY_SUBAGENT_FEED_PROTOCOL,
            Self::WaitForChange { .. } => super::RELAY_CHANGE_WAIT_PROTOCOL,
            Self::SetSubagentAdmission { .. } => 32,
            Self::SetOperatorAway { .. } => super::RELAY_OPERATOR_AWAY_PROTOCOL,
            Self::RespondElicitation { .. } => 2,
            Self::InstallPromptContext { .. } => 3,
            Self::PrepareSync { .. } | Self::ReadSyncRange { .. } | Self::ReleaseSync { .. } => {
                super::RELAY_LIVE_SYNC_PROTOCOL
            }
            Self::ProjectMemorySnapshot | Self::InstallProjectMemorySnapshot { .. } => 4,
            Self::ReplaceProjectMemoryTree { .. } => super::RELAY_PROJECT_MEMORY_REPLACE_PROTOCOL,
            Self::ProjectMemoryTransfer {
                action:
                    ProjectMemoryTransferAction::BeginTurnManifest { .. }
                    | ProjectMemoryTransferAction::ReadTurnBlobs { .. }
                    | ProjectMemoryTransferAction::BeginUpload {
                        kind: ProjectMemoryUploadKind::DeliverDelta { .. },
                        ..
                    },
            } => super::RELAY_PROJECT_MEMORY_DELTA_PROTOCOL,
            Self::ProjectMemoryTransfer {
                action:
                    ProjectMemoryTransferAction::BeginTurnSnapshot { .. }
                    | ProjectMemoryTransferAction::BeginUpload {
                        kind: ProjectMemoryUploadKind::Deliver { .. },
                        ..
                    },
            } => super::RELAY_PROJECT_MEMORY_TURN_SYNC_PROTOCOL,
            Self::ProjectMemoryTransfer { .. } => super::RELAY_PROJECT_MEMORY_TRANSFER_PROTOCOL,
            Self::BeginLiveBaseline
            | Self::ReadLiveBaselinePage { .. }
            | Self::AbortLiveBaseline => super::RELAY_LIVE_BASELINE_PROTOCOL,
            Self::ReadPendingElicitation { .. }
            | Self::ReadQueuedCommand { .. }
            | Self::CommandRetentionStatus
            | Self::UpdateCommandRetention { .. } => super::RELAY_COMMAND_RETENTION_PROTOCOL,
            Self::ReadCheckpointMailbox { .. } => super::RELAY_CHECKPOINT_MAILBOX_PROTOCOL,
            Self::ReadCheckpointQuotaInput { .. } => super::RELAY_CHECKPOINT_QUOTA_INPUT_PROTOCOL,
            Self::ReadCheckpointMailboxPage { .. } => {
                super::RELAY_CHECKPOINT_MAILBOX_PAGES_PROTOCOL
            }
            Self::ReadCheckpointNativeUse { .. } => super::RELAY_NATIVE_USE_EVIDENCE_PROTOCOL,
            Self::HoldInPlaceMoveDispatch { .. }
            | Self::DiscardHeldMoveCommands { .. }
            | Self::SubmitFront { .. }
            | Self::ReleaseInPlaceMoveDispatch { .. }
            | Self::RestartHarnessInPlace { .. } => super::RELAY_IN_PLACE_MOVE_PROTOCOL,
            Self::Submit { command, .. } => command.minimum_protocol(),
            Self::Reviewer {
                request:
                    ReviewerRequest::CaptureDelta {
                        default_base: true, ..
                    },
                ..
            } => super::RELAY_STACKED_REVIEW_PROTOCOL,
            Self::Reviewer {
                request:
                    ReviewerRequest::RecordReviewed { stacked, .. }
                    | ReviewerRequest::RecordOverridden { stacked, .. },
                ..
            } if !stacked.is_empty() => super::RELAY_STACKED_REVIEW_PROTOCOL,
            Self::Reviewer {
                request:
                    ReviewerRequest::CaptureDelta {
                        repositories: Some(_),
                        ..
                    },
                ..
            } => super::RELAY_WORKTREE_REVIEW_PROTOCOL,
            Self::Reviewer {
                request:
                    ReviewerRequest::RecordOverridden { .. } | ReviewerRequest::SetReviewBase { .. },
                ..
            } => super::RELAY_REVIEW_BASE_PROTOCOL,
            Self::Reviewer {
                request: ReviewerRequest::ResolveRepositories { .. },
                ..
            } => super::RELAY_CONCURRENT_REVIEW_PROTOCOL,
            Self::Reviewer {
                request:
                    ReviewerRequest::RecordReviewed { .. }
                    | ReviewerRequest::CaptureDelta {
                        scope: CaptureScope::PushableCommits,
                        ..
                    },
                ..
            } => super::RELAY_PUSH_REVIEW_PROTOCOL,

            _ => RELAY_MIN_PROTOCOL_VERSION,
        }
    }

    pub fn supported_at(&self, protocol_version: u32) -> bool {
        RelayVersionRange::CURRENT.contains(protocol_version)
            && protocol_version >= self.minimum_protocol()
    }
}

/// The worker-side protocol rule, applied once where requests arrive: a relay
/// serves only [`RELAY_PROTOCOL_VERSION`]. `Hello` is exempt because it is how
/// the two sides discover each other's versions.
pub fn relay_protocol_rejection(envelope: &RelayRequestEnvelope) -> Option<RelayResponseBody> {
    (!matches!(envelope.request, RelayRequest::Hello { .. })
        && envelope.protocol_version != RELAY_PROTOCOL_VERSION)
        .then(|| incompatible_request_protocol(envelope.protocol_version))
}

pub fn incompatible_request_protocol(protocol_version: u32) -> RelayResponseBody {
    relay_error(
        RelayErrorCode::IncompatibleProtocol,
        format!(
            "request uses protocol {protocol_version}, relay supports protocol {RELAY_PROTOCOL_VERSION}"
        ),
        false,
        None,
    )
}

#[derive(Debug, Clone, PartialEq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RelayRequestEnvelope {
    pub request_id: String,
    pub protocol_version: u32,
    pub request: RelayRequest,
}

impl Serialize for RelayRequestEnvelope {
    fn serialize<S>(&self, serializer: S) -> std::result::Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        let mut request = serde_json::to_value(&self.request).map_err(serde::ser::Error::custom)?;
        if self.protocol_version < super::RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL
            && request["method"] == "prepare_sync"
            && let Some(params) = request["params"].as_object_mut()
        {
            params.remove("report_directories");
            if let Some(repositories) = params
                .get_mut("repositories")
                .and_then(serde_json::Value::as_array_mut)
            {
                for repository in repositories {
                    if let Some(repository) = repository.as_object_mut() {
                        repository.remove("accepted_origin");
                    }
                }
            }
        }
        if self.protocol_version < super::RELAY_MANAGED_WORKTREE_SYNC_PROTOCOL
            && request["method"] == "prepare_sync"
            && let Some(repositories) = request["params"]["repositories"].as_array_mut()
        {
            for repository in repositories {
                if let Some(repository) = repository.as_object_mut() {
                    repository.remove("managed");
                }
            }
        }
        if self.protocol_version == RELAY_LEGACY_MAILBOX_PROTOCOL {
            rewrite_protocol_33_mailbox_commands(&mut request)
                .map_err(serde::ser::Error::custom)?;
        }
        #[derive(Serialize)]
        struct Envelope<'a> {
            request_id: &'a str,
            protocol_version: u32,
            request: serde_json::Value,
        }
        Envelope {
            request_id: &self.request_id,
            protocol_version: self.protocol_version,
            request,
        }
        .serialize(serializer)
    }
}

fn rewrite_protocol_33_mailbox_commands(request: &mut serde_json::Value) -> serde_json::Result<()> {
    let command = match request["method"].as_str() {
        Some("submit") => Some(&mut request["params"]["command"]),
        Some("reviewer") if request["params"]["request"]["action"] == "submit" => {
            Some(&mut request["params"]["request"]["params"]["command"])
        }
        _ => None,
    };
    if let Some(command) = command {
        let command_type = command["type"].as_str().map(str::to_owned);
        match command_type.as_deref() {
            Some("deliver_mailbox_event") => {
                rewrite_protocol_33_event(&mut command["data"]["event"])?;
            }
            Some("mailbox_wake") => {
                if let Some(events) = command["data"]["events"].as_array_mut() {
                    for event in events {
                        rewrite_protocol_33_event(event)?;
                    }
                }
            }
            _ => {}
        }
    }
    Ok(())
}

fn rewrite_protocol_33_event(value: &mut serde_json::Value) -> serde_json::Result<()> {
    let event: crate::mailbox::MailboxEvent = serde_json::from_value(value.clone())?;
    *value = serde_json::to_value(event.legacy_representation())?;
    Ok(())
}

/// How long a worker holds [`RelayRequest::WaitForChange`] when nothing
/// changes. It matches the controller's 10 s worker CPU reading, so a quiet
/// session's waiting connection is proven alive as often as its main one.
pub const RELAY_CHANGE_WAIT_BOUND: std::time::Duration = std::time::Duration::from_secs(10);

#[derive(Debug, Clone, PartialEq, Serialize)]
pub struct RelayResponseEnvelope {
    pub request_id: String,
    pub protocol_version: u32,
    #[serde(flatten)]
    pub body: RelayResponseBody,
}

/// Decodes the flattened wire form directly. A derived `flatten` with an
/// internally tagged body makes serde buffer the whole response, the relay
/// state and every event, into a generic tree and then decode that tree again.
/// The daemon decodes a response from every live worker several times a
/// second, so the copy was most of its relay cost. Here `payload` can only
/// belong to `Ok` and `error` only to `Error`, so each decodes straight into
/// its type in whatever order the fields arrive; `result` must agree.
impl<'de> Deserialize<'de> for RelayResponseEnvelope {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        use serde::de::{Error, IgnoredAny, MapAccess, Visitor};

        #[derive(Deserialize, PartialEq)]
        #[serde(rename_all = "snake_case")]
        enum Outcome {
            Ok,
            Error,
        }

        #[derive(Deserialize)]
        #[serde(field_identifier, rename_all = "snake_case")]
        enum Field {
            RequestId,
            ProtocolVersion,
            Result,
            Payload,
            Error,
            #[serde(other)]
            Other,
        }

        struct EnvelopeVisitor;

        impl<'de> Visitor<'de> for EnvelopeVisitor {
            type Value = RelayResponseEnvelope;

            fn expecting(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                formatter.write_str("a relay response")
            }

            fn visit_map<A: MapAccess<'de>>(self, mut map: A) -> Result<Self::Value, A::Error> {
                let mut request_id = None;
                let mut protocol_version = None;
                let mut result = None;
                let mut body = None;
                while let Some(key) = map.next_key::<Field>()? {
                    match key {
                        Field::RequestId => request_id = Some(map.next_value()?),
                        Field::ProtocolVersion => protocol_version = Some(map.next_value()?),
                        Field::Result => result = Some(map.next_value::<Outcome>()?),
                        Field::Payload | Field::Error if body.is_some() => {
                            return Err(A::Error::custom(
                                "relay response has more than one payload or error",
                            ));
                        }
                        Field::Payload => {
                            body = Some(RelayResponseBody::Ok {
                                payload: map.next_value()?,
                            });
                        }
                        Field::Error => {
                            body = Some(RelayResponseBody::Error {
                                error: map.next_value()?,
                            });
                        }
                        Field::Other => {
                            map.next_value::<IgnoredAny>()?;
                        }
                    }
                }
                let body = body.ok_or_else(|| A::Error::missing_field("payload"))?;
                let decoded = match &body {
                    RelayResponseBody::Ok { .. } => Outcome::Ok,
                    RelayResponseBody::Error { .. } => Outcome::Error,
                };
                if result.ok_or_else(|| A::Error::missing_field("result"))? != decoded {
                    return Err(A::Error::custom(
                        "relay response result does not match its body",
                    ));
                }
                Ok(RelayResponseEnvelope {
                    request_id: request_id.ok_or_else(|| A::Error::missing_field("request_id"))?,
                    protocol_version: protocol_version
                        .ok_or_else(|| A::Error::missing_field("protocol_version"))?,
                    body,
                })
            }
        }

        deserializer.deserialize_map(EnvelopeVisitor)
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "result", rename_all = "snake_case")]
// This is a short-lived wire DTO. Boxing every successful response would add
// an allocation without reducing retained relay state.
#[allow(clippy::large_enum_variant)]
pub enum RelayResponseBody {
    Ok { payload: RelayResponsePayload },
    Error { error: RelayProtocolError },
}

/// Everything a checkpoint reads from a worker's mailbox at one cut: the
/// mailbox and the prompts of the queued mailbox wakes. Pages of its JSON text
/// travel in `CheckpointMailboxPage` responses.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CheckpointMailboxRead {
    pub mailbox: crate::archive::CanonicalMailbox,
    /// The prompt blocks of each queued mailbox wake, by command ID.
    pub wake_prompts: std::collections::BTreeMap<String, Vec<serde_json::Value>>,
}

/// Worker-owned restore fields read atomically with the relay ordinal.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SyncWorkerFields {
    pub ordinal: u64,
    pub assessment_state: Option<serde_json::Value>,
    pub notification_stack: Option<crate::attention::NotificationStack>,
    pub mailbox: CheckpointMailboxRead,
    pub native_use_evidence: Option<super::NativeSessionUseEvidence>,
    pub pending_prompt_context: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", content = "data", rename_all = "snake_case")]
pub enum RelayResponsePayload {
    QuiesceAccepted,
    SyncPrepared {
        prepare_id: String,
        files: Vec<SyncFile>,
        worker_fields_ordinal: u64,
        git: Vec<RepositoryGitCapture>,
    },
    SyncRange {
        data: String,
    },
    SyncReleased,
    PeerMailboxAccepted {
        command_id: String,
        ordinal: u64,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        mailbox_delivery: Option<crate::mailbox::MailboxDeliveryMode>,
    },
    SubagentRequestsClaimed {
        claimed: Vec<String>,
        /// Claimed IDs already committed to the peer mailbox route, returned
        /// atomically with the claim so the daemon never needs a stale queue
        /// snapshot to choose the route.
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        peer_accepted_request_ids: Vec<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        peer_may_have_delivered_request_ids: Option<Vec<String>>,
        #[serde(default, skip_serializing_if = "std::collections::BTreeMap::is_empty")]
        peer_event_keys: std::collections::BTreeMap<String, String>,
    },
    AntigravityStopObserved,
    CommandRetentionUpdated,
    CommandRetentionState {
        legacy_pending: bool,
        operation_ids: std::collections::BTreeSet<String>,
    },
    /// `None` means work won the race; no barrier or other mutation occurred.
    IdleReservation {
        ordinal: Option<u64>,
    },
    SuspendReservation {
        ordinal: Option<u64>,
        refused: Option<SuspendBusyReason>,
    },
    Hello {
        negotiated: u32,
        relay_version: String,
        session_id: String,
        /// Worker-input compatibility identity of the worker that answered.
        /// Absent from a worker built before the field existed, which counts
        /// as outdated.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        worker_build: Option<String>,
    },
    Attached {
        state: RelayOperationalState,
        events: Vec<RelayEvent>,
        through_ordinal: u64,
        through_digest: String,
        /// [`super::relay_state_digest`] of `state`, for a controller that
        /// negotiated protocol 57 to name in its next attach.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        state_digest: Option<String>,
    },
    /// The answer to [`RelayRequest::WaitForChange`]: the worker's latest event
    /// ordinal and state digest now, and whether the sub-agent or guardian
    /// queue has changes to poll. An unchanged frontier with no queue changes
    /// means the wait ran out.
    ChangeObserved {
        latest_ordinal: u64,
        state_digest: String,
        subagent_queue_changed: bool,
        #[serde(default, skip_serializing_if = "crate::transcript::is_false")]
        guardian_queue_changed: bool,
        /// Connection-only, coalesced ref-change notification (protocol 104).
        #[serde(default, skip_serializing_if = "crate::transcript::is_false")]
        git_refs_changed: bool,
    },
    /// An attach whose `known_state_digest` still matches: the state is the
    /// one the controller holds, so only the events are sent. Protocol 57.
    AttachedWithKnownState {
        events: Vec<RelayEvent>,
        through_ordinal: u64,
        through_digest: String,
    },
    Acknowledged {
        through_ordinal: u64,
        through_digest: String,
    },
    Accepted {
        command_id: String,
        ordinal: u64,
    },
    InPlaceMoveDispatchHeld {
        captured_pending_command_ids: Vec<String>,
    },
    HeldMoveCommandsDiscarded,
    InPlaceMoveDispatchReleased,
    HarnessRestartedInPlace,
    Status(RelayOperationalState),
    LiveBaselineWaiting {
        blockers: Vec<String>,
    },
    LiveBaselineStarted {
        total_bytes: u64,
    },
    LiveBaselinePage {
        page: super::FrozenSnapshotPage,
    },
    LiveBaselineAborted,
    QueuedCommand {
        command: Option<RelayCommand>,
        accepted_ordinal: Option<u64>,
    },
    CheckpointMailbox {
        mailbox: crate::archive::CanonicalMailbox,
    },
    CheckpointQuotaInput {
        page: String,
        next_offset: Option<u64>,
    },
    CheckpointMailboxPage {
        page: String,
        /// Absolute UTF-8 byte offset of the next page, at a character
        /// boundary and strictly greater than the requested offset; absent
        /// when complete.
        next_offset: Option<u64>,
    },
    CheckpointNativeUse {
        native_use_evidence: Option<super::snapshot::NativeSessionUseEvidence>,
        /// A UTF-8 page, present at protocol 95 when context is pending at the cut.
        /// An empty string remains distinct from absent context.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pending_prompt_context: Option<String>,
        /// Absolute UTF-8 byte offset of the next page, at a character boundary
        /// and strictly greater than the requested offset; absent when complete.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        next_context_offset: Option<u64>,
    },
    PendingElicitation {
        request: Option<crate::elicitation::ElicitationRequest>,
    },
    MailboxDrained {
        /// Present when mailbox events or a Claude boundary steer are leased.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        lease_id: Option<String>,
        text: Option<String>,
        /// Number of context items leased to the hook.
        count: usize,
        /// Per-event identities and rendering for durable harness inboxes.
        /// Additive response data; older hook clients still use `text`.
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        contexts: Vec<MailboxHookContext>,
    },
    MailboxAcknowledged {
        acknowledged: bool,
    },
    AttachmentPresent {
        present: bool,
    },
    AttachmentInstalled,
    AttachmentData {
        data: String,
    },
    PromptContextInstalled,
    ProjectMemorySnapshot {
        baseline: ProjectMemoryWireTree,
        replica: ProjectMemoryWireTree,
    },
    ProjectMemorySnapshotInstalled,
    ProjectMemoryTreeReplaced {
        outcome: ReplicaReplaceOutcome,
    },
    ProjectMemoryTransfer {
        result: ProjectMemoryTransferResult,
    },
    /// Fingerprint and freshness of a session's harness credentials. Neither
    /// value is secret.
    CpuUsage {
        usage: Option<crate::cpu_usage::SessionCpuUsage>,
    },
    CredentialState {
        present: bool,
        fingerprint: String,
        freshness_epoch_ms: Option<i64>,
    },
    /// The scope recorded beside a session's AWS credentials, and the AWS
    /// profile the session was staged with (the section name in its AWS
    /// configuration, which survives the credentials being withdrawn). Not
    /// secret.
    AwsCredentialsScope {
        scope: Option<crate::aws_credentials::AwsCredentialScope>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        profile: Option<String>,
    },
    /// Base64 of a session's credential file. Sent only on the connection
    /// socket, never recorded.
    Credentials {
        data: String,
    },
    RetiredLogins {
        logins: Vec<crate::credentials::RetiredLoginSnapshot>,
        #[serde(default)]
        has_more: bool,
        #[serde(default)]
        deferred: bool,
    },
    RetiredLoginAcknowledged,
    /// Fingerprint of a session's synced skills trees. Not secret.
    SkillsState {
        present: bool,
        fingerprint: String,
    },
    /// Presence and fingerprint of the worker-private GitHub CLI token.
    GithubTokenState {
        present: bool,
        fingerprint: String,
    },
    ElicitationResolved {
        elicitation_id: String,
    },
    BackgroundTaskStopRequested {
        background_task_id: String,
    },
    SubagentRequests {
        requests: Vec<crate::subagent::SubagentToolRequest>,
        results: Vec<crate::subagent::SubagentToolResult>,
    },
    SubagentQueue {
        page: crate::subagent::SubagentQueuePage,
    },
    SubagentAdmissionChanged {
        open: bool,
    },
    SubagentRequestCompleted,
    /// Newer peers report whether the result reached a live tool caller. The
    /// original unit response remains valid and is treated as delivered.
    SubagentRequestCompletedWithDelivery {
        delivered_to_waiter: bool,
    },
    HistoryRequests {
        requests: Vec<crate::history::HistoryRequest>,
    },
    GuardianRequests {
        requests: Vec<crate::guardian::GuardianReviewRequest>,
    },
    HistoryResult {
        result: crate::history::HistoryResult,
    },
    HistoryRequestCompleted,
    GuardianRequestCompleted,
    /// What every workspace repository changed since the stored baselines.
    ReviewDelta {
        repositories: Vec<RepoDelta>,
    },
    /// The review baselines now name the trees the controller sent.
    /// Acknowledges `RecordReviewed` and `RecordOverridden`.
    ReviewBaselineAdvanced,
    /// The repository, commit and tree `SetReviewBase` made the review base.
    ReviewBaseSet {
        root: std::path::PathBuf,
        commit: String,
        tree: String,
        #[serde(default = "review_base_changed_default")]
        changed: bool,
    },
    /// The repository roots `ResolveRepositories` selected, in request order
    /// with duplicates removed.
    ReviewRepositories {
        roots: Vec<std::path::PathBuf>,
    },
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct MailboxHookContext {
    pub key: String,
    pub text: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RelayProtocolError {
    pub code: RelayErrorCode,
    pub message: String,
    pub retryable: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub detail: Option<RelayErrorDetail>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RelayErrorCode {
    IncompatibleProtocol,
    InvalidRequest,
    InvalidState,
    Desynchronized,
    Internal,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum RelayErrorDetail {
    ReloadInProgress {
        operation_id: String,
    },
    ReloadFailedAfterCommit {
        operation_id: String,
    },
    Desynchronized {
        requested_after: u64,
        requested_digest: String,
        earliest_available: u64,
        earliest_digest: String,
        latest: u64,
        latest_digest: String,
    },
    StoreMismatch {
        expected_store_id: String,
        actual_store_id: Option<String>,
    },
}

pub fn relay_protocol_error(
    code: RelayErrorCode,
    message: impl Into<String>,
    retryable: bool,
    detail: Option<RelayErrorDetail>,
) -> RelayProtocolError {
    RelayProtocolError {
        code,
        message: message.into(),
        retryable,
        detail,
    }
}

pub fn relay_error(
    code: RelayErrorCode,
    message: impl Into<String>,
    retryable: bool,
    detail: Option<RelayErrorDetail>,
) -> RelayResponseBody {
    RelayResponseBody::Error {
        error: relay_protocol_error(code, message, retryable, detail),
    }
}

pub fn unsupported_relay_method_response(
    request_id: String,
    protocol_version: u32,
    method: String,
) -> RelayResponseEnvelope {
    RelayResponseEnvelope {
        request_id,
        protocol_version,
        body: relay_error(
            RelayErrorCode::InvalidRequest,
            format!("relay does not support method {method:?}"),
            false,
            None,
        ),
    }
}

pub fn invalid_relay_request_response(
    request_id: String,
    protocol_version: u32,
    message: String,
) -> RelayResponseEnvelope {
    RelayResponseEnvelope {
        request_id,
        protocol_version,
        body: relay_error(RelayErrorCode::InvalidRequest, message, false, None),
    }
}

pub fn read_relay_frame(reader: &mut impl BufRead) -> Result<Option<RelayRequestEnvelope>> {
    let mut bytes = Vec::new();
    let (read, _) = read_bounded_line(reader, &mut bytes, MAX_FRAME_BYTES)
        .context("read relay protocol frame")?;
    if read == 0 {
        return Ok(None);
    }
    if bytes.last() == Some(&b'\r') {
        bytes.pop();
    }
    if bytes.is_empty() {
        bail!("empty relay protocol frame");
    }
    serde_json::from_slice(&bytes)
        .context("parse relay protocol request")
        .map(Some)
}

pub fn write_relay_frame(writer: &mut impl Write, response: &RelayResponseEnvelope) -> Result<()> {
    serde_json::to_writer(&mut *writer, response)?;
    writer.write_all(b"\n")?;
    writer.flush()?;
    Ok(())
}

pub fn read_bounded_line(
    reader: &mut impl BufRead,
    line: &mut Vec<u8>,
    maximum_bytes: usize,
) -> Result<(usize, bool)> {
    line.clear();
    let mut consumed_total = 0_usize;
    loop {
        let available = reader.fill_buf()?;
        if available.is_empty() {
            return Ok((consumed_total, false));
        }
        let newline = available.iter().position(|byte| *byte == b'\n');
        let content_bytes = newline.unwrap_or(available.len());
        let next_len = line
            .len()
            .checked_add(content_bytes)
            .ok_or_else(|| anyhow!("relay journal line length overflow"))?;
        super::snapshot::ensure_byte_budget(next_len, maximum_bytes, "relay journal event")?;
        line.extend_from_slice(&available[..content_bytes]);
        let consumed = content_bytes + usize::from(newline.is_some());
        reader.consume(consumed);
        consumed_total = consumed_total
            .checked_add(consumed)
            .ok_or_else(|| anyhow!("relay journal length overflow"))?;
        if newline.is_some() {
            return Ok((consumed_total, true));
        }
    }
}

fn review_base_changed_default() -> bool {
    true
}

#[cfg(test)]
mod project_memory_wire_tests {
    #[test]
    fn prepare_sync_report_directories_are_backward_compatible() {
        use super::*;
        let old =
            serde_json::json!({"method":"prepare_sync", "params":{"known":[], "repositories":[]}});
        let decoded: RelayRequest = serde_json::from_value(old.clone()).unwrap();
        assert!(matches!(
            &decoded,
            RelayRequest::PrepareSync {
                report_directories: None,
                ..
            }
        ));
        assert_eq!(serde_json::to_value(&decoded).unwrap(), old);
        let unmanaged = SyncRepository {
            id: "raw".into(),
            checkout: "/raw".into(),
            primary: false,
            managed: false,
            origin_override: None,
            accepted_origin: Default::default(),
            cutoff: None,
        };
        let wire = serde_json::to_value(&unmanaged).unwrap();
        assert!(wire.get("managed").is_none());
        assert_eq!(
            serde_json::from_value::<SyncRepository>(wire).unwrap(),
            unmanaged
        );
        let managed = SyncRepository {
            managed: true,
            ..unmanaged
        };
        let wire = serde_json::to_value(&managed).unwrap();
        assert_eq!(wire["managed"], true);
        assert_eq!(
            serde_json::from_value::<SyncRepository>(wire).unwrap(),
            managed
        );
        let current = RelayRequest::PrepareSync {
            known: vec![],
            repositories: vec![SyncRepository {
                id: "repo".into(),
                checkout: "/repo".into(),
                primary: true,
                managed: false,
                origin_override: None,
                accepted_origin: AcceptedOrigin::NoOrigin,
                cutoff: None,
            }],
            report_directories: Some(vec!["/reports/child".into()]),
        };
        let wire = serde_json::to_value(&current).unwrap();
        assert_eq!(wire["params"]["report_directories"][0], "/reports/child");
        assert_eq!(
            serde_json::from_value::<RelayRequest>(wire).unwrap(),
            current
        );
        let legacy = RelayRequestEnvelope {
            request_id: "old-worker".into(),
            protocol_version: crate::relay::RELAY_LIVE_SYNC_PROTOCOL,
            request: current,
        };
        let wire = serde_json::to_value(legacy).unwrap();
        assert!(
            wire["request"]["params"]
                .get("report_directories")
                .is_none()
        );
        assert!(
            wire["request"]["params"]["repositories"][0]
                .get("accepted_origin")
                .is_none()
        );
    }

    #[test]
    fn managed_sync_repository_is_versioned() {
        use super::*;
        for version in [
            super::super::RELAY_MANAGED_WORKTREE_SYNC_PROTOCOL - 1,
            super::super::RELAY_MANAGED_WORKTREE_SYNC_PROTOCOL,
        ] {
            let envelope = RelayRequestEnvelope {
                request_id: "test".into(),
                protocol_version: version,
                request: RelayRequest::PrepareSync {
                    known: vec![],
                    repositories: vec![SyncRepository {
                        id: "repo".into(),
                        checkout: "/repo".into(),
                        primary: true,
                        managed: true,
                        origin_override: None,
                        accepted_origin: Default::default(),
                        cutoff: None,
                    }],
                    report_directories: None,
                },
            };
            let wire = serde_json::to_value(envelope).unwrap();
            assert_eq!(
                wire["request"]["params"]["repositories"][0]
                    .get("managed")
                    .is_some(),
                version >= super::super::RELAY_MANAGED_WORKTREE_SYNC_PROTOCOL
            );
        }
    }

    #[test]
    fn live_sync_protocol_requires_new_worker() {
        use super::*;
        for request in [
            RelayRequest::PrepareSync {
                known: vec![],
                repositories: vec![SyncRepository {
                    id: "secondary".into(),
                    checkout: "/workspace/secondary".into(),
                    primary: false,
                    managed: false,
                    origin_override: Some("https://example.test/repo".into()),
                    accepted_origin: Default::default(),
                    cutoff: Some(vec!["abc".into()]),
                }],
                report_directories: None,
            },
            RelayRequest::ReadSyncRange {
                prepare_id: "p".into(),
                file: "f".into(),
                offset: 0,
                len: 1,
            },
            RelayRequest::ReleaseSync {
                prepare_id: "p".into(),
            },
        ] {
            assert_eq!(
                request.minimum_protocol(),
                crate::relay::RELAY_LIVE_SYNC_PROTOCOL
            );
            assert!(!request.supported_at(crate::relay::RELAY_LIVE_SYNC_PROTOCOL - 1));
            assert!(request.supported_at(crate::relay::RELAY_LIVE_SYNC_PROTOCOL));
            let encoded = serde_json::to_vec(&request).unwrap();
            assert_eq!(
                serde_json::from_slice::<RelayRequest>(&encoded).unwrap(),
                request
            );
        }
    }

    #[test]
    fn quiescence_request_requires_protocol_107() {
        use super::*;
        let request = RelayRequest::RequestQuiesce {
            operation: "operation".into(),
            checkout: "/checkout".into(),
            child_sessions: vec!["child".into()],
            barrier_command_id: "barrier".into(),
            expected: crate::relay::RelayCursor {
                ordinal: 7,
                digest: "digest".into(),
            },
        };
        assert!(!request.supported_at(106));
        assert!(request.supported_at(107));
        let encoded = serde_json::to_vec(&request).unwrap();
        assert_eq!(
            serde_json::from_slice::<RelayRequest>(&encoded).unwrap(),
            request
        );
    }

    #[test]
    fn multi_repo_live_protocol_response_roundtrip() {
        let answer = RelayResponsePayload::SyncPrepared {
            prepare_id: "p".into(),
            files: vec![],
            worker_fields_ordinal: 7,
            git: vec![
                RepositoryGitCapture {
                    id: "a".into(),
                    capture: GitCapture::Captured,
                },
                RepositoryGitCapture {
                    id: "b".into(),
                    capture: GitCapture::Failed {
                        error: "failure".into(),
                    },
                },
            ],
        };
        let encoded = serde_json::to_vec(&answer).unwrap();
        assert_eq!(
            serde_json::from_slice::<RelayResponsePayload>(&encoded).unwrap(),
            answer
        );
    }

    use super::*;

    #[test]
    fn memory_wire_preserves_legacy_bytes_and_rejects_corrupt_compression() {
        let legacy = r#"{"files":{"/MEMORY.md":"notes\n"}}"#;
        let plain: ProjectMemoryWireTree = serde_json::from_str(legacy).unwrap();
        assert_eq!(serde_json::to_string(&plain).unwrap(), legacy);
        let tree = plain.decode().unwrap();
        let compressed = ProjectMemoryWireTree::encode(tree.clone(), 44).unwrap();
        let encoded = serde_json::to_vec(&compressed).unwrap();
        let decoded: ProjectMemoryWireTree = serde_json::from_slice(&encoded).unwrap();
        assert_eq!(decoded.decode().unwrap(), tree);
        assert!(
            ProjectMemoryWireTree::Gzip {
                gzip: "invalid base64".into()
            }
            .decode()
            .is_err()
        );
        assert!(
            ProjectMemoryWireTree::Gzip {
                gzip: "e30=".into()
            }
            .decode()
            .is_err()
        );
        let ProjectMemoryWireTree::Gzip { mut gzip } = compressed else {
            panic!("expected gzip")
        };
        gzip.truncate(gzip.len() / 2);
        assert!(ProjectMemoryWireTree::Gzip { gzip }.decode().is_err());
    }
}

#[cfg(test)]
mod response_wire_tests {
    use super::*;

    #[test]
    fn atomic_suspend_wire_and_protocol_version() {
        let request = RelayRequest::ReserveSuspendIdle {
            command_id: "c".into(),
        };
        assert_eq!(request.method_name(), "reserve_suspend_idle");
        assert_eq!(
            request.minimum_protocol(),
            super::super::RELAY_ATOMIC_SUSPEND_PROTOCOL
        );
        let encoded = serde_json::to_vec(&request).unwrap();
        assert!(
            matches!(serde_json::from_slice::<RelayRequest>(&encoded).unwrap(), RelayRequest::ReserveSuspendIdle { command_id } if command_id == "c")
        );
        let payload = RelayResponsePayload::SuspendReservation {
            ordinal: None,
            refused: Some(SuspendBusyReason::LiveMonitor {
                count: 1,
                description: Some("monitor".into()),
            }),
        };
        let encoded = serde_json::to_vec(&payload).unwrap();
        assert!(matches!(
            serde_json::from_slice::<RelayResponsePayload>(&encoded).unwrap(),
            RelayResponsePayload::SuspendReservation {
                refused: Some(SuspendBusyReason::LiveMonitor { count: 1, .. }),
                ..
            }
        ));
    }

    /// The worker writes `result` before `payload`; another encoder may not.
    /// Both orders decode the same, an unknown field is ignored as the derived
    /// decoder ignored it, and a `result` that contradicts the body is refused.
    #[test]
    fn a_relay_response_decodes_in_any_field_order() {
        let ok = RelayResponseEnvelope {
            request_id: "r".into(),
            protocol_version: 7,
            body: RelayResponseBody::Ok {
                payload: RelayResponsePayload::IdleReservation { ordinal: Some(3) },
            },
        };
        let error = unsupported_relay_method_response("r".into(), 7, "nope".into());
        for expected in [ok, error] {
            let written = serde_json::to_value(&expected).unwrap();
            let mut reversed = serde_json::Map::new();
            reversed.insert("added_later".into(), serde_json::json!({"x": 1}));
            for (key, value) in written.as_object().unwrap().iter().rev() {
                reversed.insert(key.clone(), value.clone());
            }
            let reversed = serde_json::to_string(&reversed).unwrap();
            let body = reversed.find("\"payload\"").or(reversed.find("\"error\""));
            assert!(body < reversed.find("\"result\""), "{reversed}");
            for text in [serde_json::to_string(&expected).unwrap(), reversed] {
                let decoded: RelayResponseEnvelope = serde_json::from_str(&text).unwrap();
                assert_eq!(decoded, expected, "{text}");
            }
        }
        let contradiction = r#"{"request_id":"r","protocol_version":7,"result":"error","payload":{"type":"idle_reservation","data":{"ordinal":null}}}"#;
        assert!(serde_json::from_str::<RelayResponseEnvelope>(contradiction).is_err());
    }
}

/// An optional `detail` replaces the variant's fixed text when displayed, so it
/// must read on its own as the reason. Only workers that predate it send `None`.
#[derive(Serialize, Deserialize, Debug, Clone, PartialEq, Eq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum SuspendBusyReason {
    LiveMonitor {
        count: usize,
        description: Option<String>,
    },
    BackgroundTask {
        detail: String,
    },
    UnknownBackgroundWork {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        detail: Option<String>,
    },
    RunningOrStartingTurn {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        detail: Option<String>,
    },
    QueuedPrompts {
        count: usize,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        detail: Option<String>,
    },
    UndeliveredMailbox {
        count: usize,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        detail: Option<String>,
    },
    ReviewInProgress {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        detail: Option<String>,
    },
    ActiveCheckpointBarrier {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        detail: Option<String>,
    },
}
impl std::fmt::Display for SuspendBusyReason {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::LiveMonitor { count, description } => write!(
                f,
                "{count} live monitor(s){}",
                description
                    .as_ref()
                    .map(|d| format!(": {d}"))
                    .unwrap_or_default()
            ),
            Self::BackgroundTask { detail } => write!(f, "background work: {detail}"),
            Self::UnknownBackgroundWork { detail: None } => {
                write!(f, "background work inventory is unknown")
            }
            Self::UnknownBackgroundWork {
                detail: Some(detail),
            } => f.write_str(detail),
            Self::RunningOrStartingTurn { detail: None } => {
                write!(f, "a turn is running or starting")
            }
            Self::RunningOrStartingTurn {
                detail: Some(detail),
            } => f.write_str(detail),
            Self::QueuedPrompts {
                detail: Some(detail),
                ..
            }
            | Self::UndeliveredMailbox {
                detail: Some(detail),
                ..
            }
            | Self::ReviewInProgress {
                detail: Some(detail),
            }
            | Self::ActiveCheckpointBarrier {
                detail: Some(detail),
            } => f.write_str(detail),
            Self::QueuedPrompts {
                count,
                detail: None,
            } => write!(f, "{count} queued prompt(s)"),
            Self::UndeliveredMailbox {
                count,
                detail: None,
            } => write!(f, "{count} undelivered mailbox event(s)"),
            Self::ReviewInProgress { detail: None } => write!(f, "a review is in progress"),
            Self::ActiveCheckpointBarrier { detail: None } => {
                write!(f, "a checkpoint barrier is active")
            }
        }
    }
}

#[cfg(test)]
mod stacked_review_protocol_tests {
    use super::*;

    #[test]
    fn stacked_review_fields_gate_protocol_and_round_trip() {
        let capture = |default_base, repositories| RelayRequest::Reviewer {
            role: None,
            request: ReviewerRequest::CaptureDelta {
                repositories,
                scope: CaptureScope::PushableCommits,
                baselines: Default::default(),
                default_base,
            },
        };
        assert_eq!(capture(false, None).minimum_protocol(), 43);
        assert_eq!(capture(false, Some(vec![])).minimum_protocol(), 49);
        assert_eq!(capture(true, None).minimum_protocol(), 108);
        for (overridden, expected) in [(false, 43), (true, 52)] {
            for stacked in [
                Default::default(),
                std::collections::BTreeMap::from([(
                    std::path::PathBuf::from("/repo"),
                    "a".repeat(40),
                )]),
            ] {
                let request = if overridden {
                    ReviewerRequest::RecordOverridden {
                        trees: Default::default(),
                        stacked: stacked.clone(),
                    }
                } else {
                    ReviewerRequest::RecordReviewed {
                        trees: Default::default(),
                        stacked: stacked.clone(),
                    }
                };
                let request = RelayRequest::Reviewer {
                    role: None,
                    request,
                };
                assert_eq!(
                    request.minimum_protocol(),
                    if stacked.is_empty() { expected } else { 108 }
                );
            }
        }
        let mut delta = RepoDelta::default();
        assert!(
            serde_json::to_value(&delta)
                .unwrap()
                .get("stacked")
                .is_none()
        );
        delta.stacked = Some("a".repeat(40));
        assert_eq!(
            serde_json::from_value::<RepoDelta>(serde_json::to_value(&delta).unwrap()).unwrap(),
            delta
        );
    }

    #[test]
    fn legacy_push_findings_default_to_no_stacked_roots() {
        let record: crate::storage::PushFindingsRecord = serde_json::from_value(
            serde_json::json!({"review_id":"old", "trees":{}, "synthesis":"findings"}),
        )
        .unwrap();
        assert!(record.stacked.is_empty());
        assert!(record.base_commits.is_empty());
        assert!(
            serde_json::to_value(&record)
                .unwrap()
                .get("base_commits")
                .is_none()
        );
        assert!(
            serde_json::to_value(record)
                .unwrap()
                .get("stacked")
                .is_none()
        );
    }
}

#[cfg(test)]
mod project_memory_delta_tests {
    use super::*;

    #[test]
    fn delta_transfer_requests_need_protocol_111_and_blob_requests_fill_exactly_one_frame() {
        use super::super::{
            RELAY_PROJECT_MEMORY_DELTA_PROTOCOL as DELTA, RELAY_PROJECT_MEMORY_TURN_SYNC_PROTOCOL,
        };
        let transfer = |action| RelayRequest::ProjectMemoryTransfer { action };
        let version = TreeVersion("v".into());
        for delta in [
            transfer(ProjectMemoryTransferAction::BeginTurnManifest {
                absorbed: None,
                head_version: version.clone(),
            }),
            transfer(ProjectMemoryTransferAction::ReadTurnBlobs {
                id: "h".into(),
                digests: Vec::new(),
            }),
            transfer(ProjectMemoryTransferAction::BeginUpload {
                kind: ProjectMemoryUploadKind::DeliverDelta {
                    id: "h".into(),
                    version: version.clone(),
                },
                total_bytes: 0,
            }),
        ] {
            assert_eq!(delta.minimum_protocol(), DELTA);
            assert!(!delta.supported_at(DELTA - 1));
            assert!(delta.supported_at(DELTA));
        }
        // The whole-tree turn sync older workers speak keeps its version.
        for legacy in [
            transfer(ProjectMemoryTransferAction::BeginTurnSnapshot {
                absorbed: None,
                head_version: version.clone(),
            }),
            transfer(ProjectMemoryTransferAction::BeginUpload {
                kind: ProjectMemoryUploadKind::Deliver {
                    id: "h".into(),
                    version,
                },
                total_bytes: 0,
            }),
        ] {
            assert_eq!(
                legacy.minimum_protocol(),
                RELAY_PROJECT_MEMORY_TURN_SYNC_PROTOCOL
            );
        }

        let (request_id, handout) = ("relay-0123456789abcdef-18446744073709551615", "handout-1");
        let most = project_memory_read_blobs_max_digests(DELTA, request_id, handout).unwrap();
        assert!(most > 1000, "{most}");
        let frame_with = |count: usize| {
            let digest = "f".repeat(64);
            let envelope = RelayRequestEnvelope {
                request_id: request_id.into(),
                protocol_version: DELTA,
                request: transfer(ProjectMemoryTransferAction::ReadTurnBlobs {
                    id: handout.into(),
                    digests: vec![digest; count],
                }),
            };
            serde_json::to_vec(&envelope).unwrap().len() + 1
        };
        assert!(frame_with(most) <= MAX_FRAME_BYTES);
        assert!(frame_with(most + 1) > MAX_FRAME_BYTES);
    }

    #[test]
    fn gzip_json_roundtrips_past_a_pipe_buffer_and_rejects_truncation() {
        let batch = ProjectMemoryBlobBatch {
            blobs: (0..64)
                .map(|index| {
                    let content = format!("memory note {index}\n").repeat(500);
                    (
                        crate::project_memory::file_content_digest(&content),
                        content,
                    )
                })
                .collect(),
        };
        assert!(serde_json::to_vec(&batch).unwrap().len() > 64 * 1024);
        let bytes = encode_gzip_json(&batch).unwrap();
        assert!(bytes.len() < serde_json::to_vec(&batch).unwrap().len() / 4);
        assert_eq!(
            decode_gzip_json::<ProjectMemoryBlobBatch>(&bytes).unwrap(),
            batch
        );
        decode_gzip_json::<ProjectMemoryBlobBatch>(&bytes[..bytes.len() - 20])
            .expect_err("a truncated stream must not decode");
        decode_gzip_json::<ProjectMemoryDeliverDelta>(&bytes)
            .expect_err("a different shape must not decode");
    }
}

#[cfg(test)]
mod suspend_busy_reason_tests {
    use super::*;

    /// The enum as a worker that predates `detail` shipped it.
    #[derive(Deserialize, Debug, PartialEq)]
    #[serde(tag = "kind", rename_all = "snake_case")]
    enum OldSuspendBusyReason {
        RunningOrStartingTurn,
        UnknownBackgroundWork,
        QueuedPrompts { count: usize },
        UndeliveredMailbox { count: usize },
        ReviewInProgress,
        ActiveCheckpointBarrier,
    }

    #[test]
    fn busy_reason_details_are_compatible_both_ways() {
        let old: SuspendBusyReason =
            serde_json::from_str(r#"{"kind":"running_or_starting_turn"}"#).unwrap();
        assert_eq!(
            old,
            SuspendBusyReason::RunningOrStartingTurn { detail: None }
        );
        assert_eq!(
            serde_json::to_string(&old).unwrap(),
            r#"{"kind":"running_or_starting_turn"}"#
        );
        let new = SuspendBusyReason::RunningOrStartingTurn {
            detail: Some("tool call in flight".into()),
        };
        let text = serde_json::to_string(&new).unwrap();
        assert_eq!(
            serde_json::from_str::<OldSuspendBusyReason>(&text).unwrap(),
            OldSuspendBusyReason::RunningOrStartingTurn
        );
        assert_eq!(
            serde_json::from_str::<SuspendBusyReason>(&text).unwrap(),
            new
        );
        assert_eq!(new.to_string(), "tool call in flight");
        assert_eq!(old.to_string(), "a turn is running or starting");

        let old: SuspendBusyReason =
            serde_json::from_str(r#"{"kind":"unknown_background_work"}"#).unwrap();
        assert_eq!(
            old,
            SuspendBusyReason::UnknownBackgroundWork { detail: None }
        );
        assert_eq!(
            serde_json::to_string(&old).unwrap(),
            r#"{"kind":"unknown_background_work"}"#
        );
        assert_eq!(old.to_string(), "background work inventory is unknown");
        let new = SuspendBusyReason::UnknownBackgroundWork {
            detail: Some("goal state not reported".into()),
        };
        let text = serde_json::to_string(&new).unwrap();
        assert_eq!(
            serde_json::from_str::<OldSuspendBusyReason>(&text).unwrap(),
            OldSuspendBusyReason::UnknownBackgroundWork
        );
        assert_eq!(
            serde_json::from_str::<SuspendBusyReason>(&text).unwrap(),
            new
        );
        assert_eq!(new.to_string(), "goal state not reported");

        for (json, old_reason, new, fixed) in [
            (
                r#"{"kind":"queued_prompts","count":2}"#,
                OldSuspendBusyReason::QueuedPrompts { count: 2 },
                SuspendBusyReason::QueuedPrompts {
                    count: 2,
                    detail: Some("two prompts waiting".into()),
                },
                "2 queued prompt(s)",
            ),
            (
                r#"{"kind":"undelivered_mailbox","count":2}"#,
                OldSuspendBusyReason::UndeliveredMailbox { count: 2 },
                SuspendBusyReason::UndeliveredMailbox {
                    count: 2,
                    detail: Some("two events waiting".into()),
                },
                "2 undelivered mailbox event(s)",
            ),
            (
                r#"{"kind":"review_in_progress"}"#,
                OldSuspendBusyReason::ReviewInProgress,
                SuspendBusyReason::ReviewInProgress {
                    detail: Some("review running".into()),
                },
                "a review is in progress",
            ),
            (
                r#"{"kind":"active_checkpoint_barrier"}"#,
                OldSuspendBusyReason::ActiveCheckpointBarrier,
                SuspendBusyReason::ActiveCheckpointBarrier {
                    detail: Some("reservation cancelled".into()),
                },
                "a checkpoint barrier is active",
            ),
        ] {
            let old: SuspendBusyReason = serde_json::from_str(json).unwrap();
            assert_eq!(serde_json::to_string(&old).unwrap(), json);
            assert_eq!(old.to_string(), fixed);
            let text = serde_json::to_string(&new).unwrap();
            assert_eq!(
                serde_json::from_str::<OldSuspendBusyReason>(&text).unwrap(),
                old_reason
            );
            assert_eq!(
                serde_json::from_str::<SuspendBusyReason>(&text).unwrap(),
                new
            );
            assert_ne!(new.to_string(), fixed);
        }
    }
}
