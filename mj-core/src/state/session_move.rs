//! Durable intent for a verified stop followed by destination restoration.

use super::*;

/// Refusal for a resource allocation aimed at a bare target. Callers match on
/// it to add their own remedy (a flag, a checkbox).
pub const BARE_TARGET_FIXED_RESOURCES: &str = "bare targets have fixed host resources";

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum ResumeQueueDisposition {
    Start,
    Discard,
}

/// Route taken to move an archive (and optional `.mj/keep/` stream) between targets.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum TransferRoute {
    SameHost,
    DirectPush,
    DirectPull,
    DaemonStream,
}

impl TransferRoute {
    pub const fn is_direct(self) -> bool {
        matches!(self, Self::DirectPush | Self::DirectPull)
    }

    pub const fn is_pulled(self) -> bool {
        matches!(self, Self::DirectPull)
    }

    pub const fn label(self) -> &'static str {
        match self {
            Self::SameHost => "same-host pipe",
            Self::DirectPush => "direct push",
            Self::DirectPull => "direct pull",
            Self::DaemonStream => "daemon stream",
        }
    }
}

/// Read-only route preview for `--dry-run`. Never installs keys or AWS SG rules.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RoutePreview {
    SameHost,
    DirectOrDaemonStream,
}

impl RoutePreview {
    pub const fn label(self) -> &'static str {
        match self {
            Self::SameHost => "same-host pipe",
            Self::DirectOrDaemonStream => "direct host-to-host (or daemon stream fallback)",
        }
    }
}

/// Durable ownership record for an ephemeral Move SSH key / known_hosts stage.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct GrantedMoveKey {
    pub host: String,
    pub comment: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub private_key_path: Option<PathBuf>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub known_hosts_path: Option<PathBuf>,
    /// Remote `authorized_keys` file where the ephemeral public key was installed.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub authorized_keys_path: Option<PathBuf>,
    /// Host-side worker binary path used to run `worker authorized-keys remove`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worker_bin: Option<String>,
    /// Self-contained SSH target so deferred revocation works even after the
    /// Move retires its source or another Move runs on the same session.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ssh_target: Option<crate::targets::SshTarget>,
}

/// Durable ownership record for a shared EC2 security-group ingress grant used by a Move.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct GrantedEc2Rule {
    pub security_group_id: String,
    pub cidr_ip: String,
    pub port: u16,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MoveSelection {
    #[serde(default)]
    pub consent: crate::suspend_consent::SuspendConsent,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub skip_keep_paths: Vec<PathBuf>,
    #[serde(default)]
    pub clear_resource_allocation: bool,
    pub session_id: String,
    pub profile_id: Option<String>,
    pub target_template_id: Option<String>,
    pub additional_mounts: Option<Vec<AdditionalMount>>,
    pub resource_allocation: Option<SessionResourceAllocation>,
    /// Delegation policy for the destination. `None` keeps the session's own.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub subagents: Option<crate::subagent::SubagentPolicy>,
    /// Oracle choice for the destination; omitted retains the session value.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub oracle: Option<bool>,
    /// Destination oracle model override; omitted retains the session value.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub oracle_choice: Option<crate::config::SubagentChoice>,
}

/// What moving a local checkout into an isolated workspace will do, shown
/// before anything is stopped or provisioned.
///
/// Every field is read from the host checkout and its remote. The dirty counts
/// are deliberately not part of a move fingerprint: a running local session has
/// an agent editing files, so they change under the confirmation.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RawConversionPreview {
    /// The checkout that is snapshotted: a managed worktree, or the user's own
    /// directory when the session opened one directly.
    pub checkout: PathBuf,
    /// Where the checkout lands inside the target.
    pub destination: PathBuf,
    /// The branch the session continues on, or `None` for a detached head.
    pub branch: Option<String>,
    pub fetch_url: String,
    pub push_urls: Vec<String>,
    /// The branch the remote's `HEAD` names, which is what a fresh clone
    /// starts on before the session's own branch is restored.
    pub default_branch: String,
    /// Commits reachable from `HEAD` that are on no origin ref, and so have to
    /// travel in the conversion archive.
    pub unpushed_commits: u64,
    pub staged_files: u64,
    pub unstaged_files: u64,
    pub untracked_files: u64,
    pub untracked_bytes: u64,
    /// True when the session opened the user's own checkout, which stays on
    /// this machine untouched after the move.
    pub host_checkout_retained: bool,
    /// Description of a captured checkout when live counts cannot be known.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub capture_description: Option<String>,
}

impl RawConversionPreview {
    /// The one line every surface shows: what is cloned, where it lands, which
    /// branch the session continues on, and where `git push` goes.
    pub fn summary_line(&self) -> String {
        let push = if self.push_urls.is_empty() {
            self.fetch_url.clone()
        } else {
            self.push_urls.join(", ")
        };
        format!(
            "Clone {} (default branch {}) into {} on branch {}; push to {push}.",
            self.fetch_url,
            self.default_branch,
            self.destination.display(),
            self.branch.as_deref().unwrap_or("a detached head"),
        )
    }

    /// What a person needs to read before the checkout moves: which
    /// uncommitted work travels, which commits travel, and what stays behind.
    ///
    /// Every surface renders these in its own warning style, so the wording
    /// lives here rather than in each of the TUI, the CLI, and the browser.
    pub fn warning_lines(&self) -> Vec<String> {
        if let Some(description) = &self.capture_description {
            return vec![description.clone()];
        }
        let mut lines = Vec::new();
        let dirty = self.staged_files + self.unstaged_files + self.untracked_files;
        if dirty > 0 {
            lines.push(format!(
                "{} staged, {} unstaged, and {} untracked {} ({}) will be copied into the container. \
                 Ignored files such as build output, .env, and node_modules will not.",
                self.staged_files,
                self.unstaged_files,
                self.untracked_files,
                if dirty == 1 { "file" } else { "files" },
                format_conversion_bytes(self.untracked_bytes),
            ));
        }
        if self.unpushed_commits > 0 {
            let mut line = format!(
                "{} {} not on {} {} in the checkpoint.",
                self.unpushed_commits,
                if self.unpushed_commits == 1 {
                    "commit"
                } else {
                    "commits"
                },
                self.fetch_url,
                if self.unpushed_commits == 1 {
                    "travels"
                } else {
                    "travel"
                },
            );
            if self.unpushed_commits > 200 {
                line.push_str(" That is a large history; consider pushing first.");
            }
            lines.push(line);
        }
        if self.host_checkout_retained {
            lines.push(format!(
                "{} stays on this machine and will no longer track this session. \
                 Edits made in the container do not come back automatically; \
                 push the branch or move the session back.",
                self.checkout.display(),
            ));
        }
        lines
    }
}

/// Untracked size as a person reads it. Only KB and MB appear: a checkout's
/// untracked work is never usefully described in bytes, and anything above a
/// gigabyte is already a warning in megabytes.
fn format_conversion_bytes(bytes: u64) -> String {
    const KB: f64 = 1024.0;
    const MB: f64 = KB * 1024.0;
    let bytes = bytes as f64;
    if bytes < MB {
        format!("{:.1} KB", bytes / KB)
    } else {
        format!("{:.1} MB", bytes / MB)
    }
}

pub const EC2_MOVE_PREPARATION_NOTICE: &str =
    "The EC2 instance will be created and checked after you confirm Move.";

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum DestinationChecks {
    #[default]
    Checked,
    AfterProvisioning,
}

/// The launch request is immutable for an attempt, including its client token.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct PreparedMoveDestination {
    pub launch_args: Vec<String>,
    pub runtime: TargetRuntimeSettings,
    pub state: PreparedDestinationState,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "phase", rename_all = "snake_case", deny_unknown_fields)]
pub enum PreparedDestinationState {
    LaunchPending,
    Created { instance_id: String },
    Checked { target: TargetLocator },
    Adopted { target: TargetLocator },
    CleanupPending { instance_id: Option<String> },
    Released,
}

impl PreparedMoveDestination {
    pub fn target(&self) -> Option<&TargetLocator> {
        match &self.state {
            PreparedDestinationState::Checked { target }
            | PreparedDestinationState::Adopted { target } => Some(target),
            _ => None,
        }
    }

    pub fn instance_id(&self) -> Option<&str> {
        match &self.state {
            PreparedDestinationState::Created { instance_id }
            | PreparedDestinationState::CleanupPending {
                instance_id: Some(instance_id),
            } => Some(instance_id),
            _ => match self.target() {
                Some(TargetLocator::AwsEc2 { instance_id, .. }) => Some(instance_id),
                _ => None,
            },
        }
    }

    pub fn owns_resource(&self) -> bool {
        !matches!(self.state, PreparedDestinationState::Released)
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MovePreparation {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub container_upgrade: Option<Box<super::ContainerUpgradePreview>>,
    #[serde(default)]
    pub destination_checks: DestinationChecks,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub route_preview: Option<RoutePreview>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub suspend_preflight: Option<Box<crate::suspend_consent::SuspendPreflight>>,
    /// Skipped `.mj/keep/` paths and their sizes in bytes, for `--dry-run` and dialogs.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub skip_keep_sizes: Vec<(PathBuf, u64)>,
    #[serde(default)]
    pub source_unavailable: bool,
    /// The selected recovery copy for a source confirmed gone.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_recovery: Option<MoveRecoveryNotice>,
    /// The destination is the source target: only the harness is replaced;
    /// the container or worker root and the workspace are kept.
    #[serde(default)]
    pub in_place: bool,
    /// Move stops the parent's live sub-agents before it closes the source.
    /// An in-place Move keeps them running when the destination harness has
    /// the mj-agents parent tools and the source worker can drain sub-agent
    /// requests.
    #[serde(default)]
    pub stops_subagents: bool,
    /// Present only when this move converts a local checkout into an isolated
    /// workspace. Boxed because this preparation travels inside several
    /// request enums whose other variants are far smaller.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub conversion: Option<Box<RawConversionPreview>>,
    pub selection: MoveSelection,
    /// The selection's size is the destination's default, which a clear
    /// request resolved to. The sealed Move owns this fact so that retrying
    /// the same command compares against what this Move decided rather than
    /// against host state other sessions keep changing.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub sized_by_destination_default: bool,
    pub source_profile_id: String,
    pub source_target_template_id: String,
    /// The destination cannot continue the native conversation, because its
    /// harness or model service differs (see `Config::native_continuity`), so
    /// the transcript is handed over as compacted text. Stored move records
    /// keep this name.
    pub cross_harness: bool,
    pub active: bool,
    pub queued_commands: Vec<MaterializedQueuedPrompt>,
    /// Queue choice already locked by an earlier retry whose queue admission
    /// started. Callers may omit `--queue` on retry and inherit this choice.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub locked_queue: Option<ResumeQueueDisposition>,
    pub fingerprint: String,
    pub operation_id: String,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MoveRecoveryNotice {
    pub created_at: String,
    pub live_checkpoint: bool,
}

impl MovePreparation {
    /// Explain how to recover a session whose source host is gone.
    pub fn recovery_hint(&self) -> Option<String> {
        let recovery = self.source_recovery.as_ref()?;
        let kind = if recovery.live_checkpoint {
            "live checkpoint"
        } else {
            "checkpoint archive"
        };
        let destination = match self.selection.target_template_id.as_deref() {
            Some(target) if target != self.source_target_template_id => format!(
                "Run `mj resume --session {} --target {target}`.",
                self.selection.session_id
            ),
            _ => format!(
                "Run `mj resume --session {} --target <target>` with a target other than {}.",
                self.selection.session_id, self.source_target_template_id
            ),
        };
        Some(format!(
            "Source host is gone. Resume will restore from the {kind} taken at {}; later work is not included. {destination}",
            recovery.created_at
        ))
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MoveSessionRequest {
    pub preparation: MovePreparation,
    pub queue: Option<ResumeQueueDisposition>,
    pub acknowledge_interruption: bool,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MoveOutcome {
    pub operation_id: String,
    pub session_id: String,
    pub profile_id: String,
    pub target_template_id: String,
    pub outcome: String,
    pub error: Option<String>,
    /// The public sentence for a failed Move, captured when the Move finished
    /// so a later queued turn clearing the session's `last_error` cannot erase
    /// the notice. In-process only: older clients reject unknown fields, so
    /// this must not join the wire shape.
    #[serde(skip)]
    pub public_error: Option<String>,
    pub recovery: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MovePhase {
    Capturing,
    Transferring,
    Restoring,
    DestinationStarting,
    DestinationOwns,
    SourceRetired,
    QueueAdmitted,
    DispatchReleased,
    Completed,
    Failed,
    Cancelled,
}

impl MovePhase {
    /// Whether this phase represents a Move still being executed.
    pub const fn is_active(self) -> bool {
        matches!(
            self,
            Self::Capturing
                | Self::Transferring
                | Self::Restoring
                | Self::DestinationStarting
                | Self::DestinationOwns
                | Self::SourceRetired
                | Self::QueueAdmitted
                | Self::DispatchReleased
        )
    }

    /// True once the cross-target Move has crossed its commit point and the
    /// destination durably owns the session.
    pub const fn destination_owns(self) -> bool {
        matches!(
            self,
            Self::DestinationOwns | Self::SourceRetired | Self::QueueAdmitted
        )
    }
}

/// Pre-148 `MovePhase` variants kept solely for startup recovery of in-flight
/// legacy `MoveOperation` records across an upgrade.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum LegacyMovePhase {
    Preparing,
    ClosingSource,
    ResumingDestination,
    StartingQueue,
    Completed,
    Failed,
    Cancelled,
}

impl LegacyMovePhase {
    pub const fn is_active(self) -> bool {
        matches!(
            self,
            Self::Preparing | Self::ClosingSource | Self::ResumingDestination | Self::StartingQueue
        )
    }
}

/// Pre-149 `MoveSelection` fields preserved when converting a retryable legacy
/// Move across an upgrade (ignores removed legacy fields such as `workspace`).
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct LegacyMoveSelection {
    pub session_id: String,
    pub profile_id: Option<String>,
    pub target_template_id: Option<String>,
    pub additional_mounts: Option<Vec<AdditionalMount>>,
    pub resource_allocation: Option<SessionResourceAllocation>,
    pub clear_resource_allocation: bool,
    pub subagents: Option<crate::subagent::SubagentPolicy>,
    pub oracle: Option<bool>,
    pub oracle_choice: Option<crate::config::SubagentChoice>,
}

/// Pre-149 `MoveOperation` shape decoded only during startup recovery so an
/// upgraded daemon can roll back source-owned legacy moves, finish forward
/// destination-owned legacy moves, or preserve retryable failed/cancelled moves.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct LegacyMoveOperation {
    #[serde(default)]
    pub selection: Option<LegacyMoveSelection>,
    #[serde(default)]
    pub quota_stop_reason: Option<String>,
    #[serde(default)]
    pub quota_continuation: Option<QuotaMoveContinuation>,
    #[serde(default)]
    pub prepared_destination: Option<PreparedMoveDestination>,
    #[serde(default)]
    pub acknowledge_interruption: bool,
    #[serde(default)]
    pub handoff: Option<CheckpointMetadata>,
    #[serde(default)]
    pub source_checkpoint_only: bool,
    #[serde(default)]
    pub in_place: bool,
    pub operation_id: String,
    pub source_profile_id: String,
    pub source_target_template_id: String,
    pub source_target: Option<TargetLocator>,
    pub source_native_session_id: Option<String>,
    #[serde(default)]
    pub inherited_resource_allocation: Option<SessionResourceAllocation>,
    #[serde(default)]
    pub inherited_additional_mounts: Vec<AdditionalMount>,
    #[serde(default)]
    pub source_additional_mounts: Vec<AdditionalMount>,
    #[serde(default)]
    pub source_resource_allocation: Option<SessionResourceAllocation>,
    pub destination_target: Option<TargetLocator>,
    pub destination_native_session_id: Option<String>,
    pub destination_store_id: Option<String>,
    #[serde(default)]
    pub configuration_fingerprint: String,
    #[serde(default)]
    pub checkpoint: Option<CheckpointMetadata>,
    #[serde(default)]
    pub recovery_session: Option<SessionRecord>,
    pub queue: ResumeQueueDisposition,
    pub phase: LegacyMovePhase,
    #[serde(default)]
    pub queue_admission_started: bool,
    #[serde(default)]
    pub queue_admission_finished: bool,
    #[serde(default)]
    pub cancellation_requested: bool,
    pub created_at: String,
    pub updated_at: String,
    #[serde(default)]
    pub error: Option<String>,
}

impl LegacyMoveOperation {
    /// Every checkpoint archive this legacy Move still references for retry or recovery.
    pub fn retained_archives(&self) -> Vec<&CheckpointMetadata> {
        if self.is_resolved() {
            return Vec::new();
        }
        let mut archives = Vec::new();
        if let Some(handoff) = self.handoff.as_ref() {
            archives.push(handoff);
        }
        if let Some(checkpoint) = self.checkpoint.as_ref()
            && !archives
                .iter()
                .any(|existing| existing.archive_path == checkpoint.archive_path)
        {
            archives.push(checkpoint);
        }
        archives
    }

    /// Whether this legacy Move has no remaining work, retryable archive, or
    /// prepared destination and can safely be deleted on upgrade.
    pub fn is_resolved(&self) -> bool {
        match self.phase {
            LegacyMovePhase::Completed => true,
            LegacyMovePhase::Failed | LegacyMovePhase::Cancelled => {
                !self.queue_admission_started
                    && self.handoff.is_none()
                    && self.checkpoint.is_none()
                    && self.prepared_destination.is_none()
            }
            _ => false,
        }
    }

    /// Whether startup recovery must actively roll back or finish forward this legacy Move.
    pub fn needs_recovery(&self) -> bool {
        self.phase.is_active() || (self.queue_admission_started && !self.queue_admission_finished)
    }

    /// Convert a retryable inactive (`Failed` / `Cancelled`) legacy Move into a
    /// current `MoveOperation` so retry state and archive retention survive upgrade.
    pub fn into_retryable_move_operation(&self, session_id: &str) -> MoveOperation {
        let sel = self.selection.as_ref();
        MoveOperation {
            accepted_origins: Default::default(),
            quota_stop_reason: self.quota_stop_reason.clone(),
            quota_completed_command_id: None,
            quota_continuation: self.quota_continuation,
            prepared_destination: self.prepared_destination.clone(),
            accepted_preparation: None,
            acknowledge_interruption: self.acknowledge_interruption,
            transfer_route: None,
            consent: Default::default(),
            skip_keep_paths: Vec::new(),
            granted_keys: Vec::new(),
            granted_ec2_rules: Vec::new(),
            in_place_continuation_command_id: None,
            in_place_state: InPlaceMoveState::Unfenced,
            deferred_environment_changes: Vec::new(),
            source_snapshot: None,
            source_checkpoint_only: self.source_checkpoint_only,
            in_place: self.in_place,
            operation_id: self.operation_id.clone(),
            selection: MoveSelection {
                consent: Default::default(),
                skip_keep_paths: Vec::new(),
                clear_resource_allocation: sel.is_some_and(|s| s.clear_resource_allocation),
                session_id: sel
                    .map(|s| s.session_id.as_str())
                    .filter(|s| !s.is_empty())
                    .unwrap_or(session_id)
                    .to_owned(),
                profile_id: sel.and_then(|s| s.profile_id.clone()),
                target_template_id: sel.and_then(|s| s.target_template_id.clone()),
                additional_mounts: sel.and_then(|s| s.additional_mounts.clone()),
                resource_allocation: sel.and_then(|s| s.resource_allocation.clone()),
                subagents: sel.and_then(|s| s.subagents.clone()),
                oracle: sel.and_then(|s| s.oracle),
                oracle_choice: sel.and_then(|s| s.oracle_choice.clone()),
            },
            source_profile_id: self.source_profile_id.clone(),
            source_target_template_id: self.source_target_template_id.clone(),
            source_target: self.source_target.clone(),
            source_native_session_id: self.source_native_session_id.clone(),
            inherited_resource_allocation: self.inherited_resource_allocation.clone(),
            inherited_additional_mounts: self.inherited_additional_mounts.clone(),
            source_additional_mounts: self.source_additional_mounts.clone(),
            source_resource_allocation: self.source_resource_allocation.clone(),
            destination_target: self.destination_target.clone(),
            destination_native_session_id: self.destination_native_session_id.clone(),
            destination_store_id: self.destination_store_id.clone(),
            configuration_fingerprint: self.configuration_fingerprint.clone(),
            checkpoint: self.handoff.clone().or_else(|| self.checkpoint.clone()),
            recovery_session: self.recovery_session.clone(),
            queue: self.queue,
            phase: match self.phase {
                LegacyMovePhase::Cancelled => MovePhase::Cancelled,
                _ => MovePhase::Failed,
            },
            queue_admission_started: self.queue_admission_started,
            queue_admission_finished: self.queue_admission_finished,
            cancellation_requested: self.cancellation_requested,
            created_at: self.created_at.clone(),
            updated_at: self.updated_at.clone(),
            error: self.error.clone(),
        }
    }
}

/// Result of decoding a stored `MoveOperation` JSON row.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum StoredMoveOperation {
    Current(Box<MoveOperation>),
    Legacy(Box<LegacyMoveOperation>),
}

impl StoredMoveOperation {
    pub fn decode_json(json: &str) -> anyhow::Result<Self> {
        match serde_json::from_str::<MoveOperation>(json) {
            Ok(op) => Ok(Self::Current(Box::new(op))),
            Err(current_err) => match serde_json::from_str::<LegacyMoveOperation>(json) {
                Ok(legacy) => Ok(Self::Legacy(Box::new(legacy))),
                Err(_) => Err(current_err.into()),
            },
        }
    }

    pub fn operation_id(&self) -> &str {
        match self {
            Self::Current(op) => &op.operation_id,
            Self::Legacy(op) => &op.operation_id,
        }
    }

    pub fn is_active(&self) -> bool {
        match self {
            Self::Current(op) => op.is_active(),
            Self::Legacy(op) => op.phase.is_active(),
        }
    }
}

/// The continuation chosen once on the destination before queue admission.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum QuotaMoveContinuation {
    Prompt,
    ResumeGoal,
}

/// Durable metadata for a cross-target Move archive that remains on the source
/// target and streams directly to the destination (never installed on the
/// daemon as `session.checkpoint`).
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MoveSourceSnapshot {
    /// Archive path on the source target.
    pub archive_path: PathBuf,
    /// Verified SHA-256 digest of the source-target archive.
    pub sha256: String,
    /// Archive manifest returned by the source worker at export time.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub manifest: Option<crate::archive::ArchiveManifest>,
    /// Queued prompts captured at the source barrier for post-commit admission.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub queued_prompts: Vec<crate::archive::CanonicalQueuedPrompt>,
    /// Pending worker mail captured at the source barrier for post-commit admission.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mailbox: Option<crate::archive::CanonicalMailbox>,
    /// Uncertain steering captured at the same barrier as the queue.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub uncertain_steering: Option<crate::archive::CanonicalUncertainSteering>,
}

/// The single durable state of an in-place Move's worker dispatch hold,
/// destination commit, and cross-harness transcript handoff.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub enum InPlaceMoveState {
    /// No worker dispatch hold is owned, and the destination harness has not
    /// completed an in-place reload.
    #[default]
    Unfenced,
    /// Worker dispatch hold is owned on `expected_store_id`; destination
    /// reload has not yet been observed as committed.
    HoldingDispatch {
        expected_store_id: String,
        held_command_ids: Vec<String>,
    },
    /// The destination launch committed on disk and was applied to the session
    /// record, while a cross-harness transcript handoff is still owed on the
    /// live relay before dispatch may resume.
    DestinationCommitted {
        expected_store_id: String,
        held_command_ids: Vec<String>,
    },
    /// The destination harness started and any required cross-harness
    /// transcript handoff is installed; the dispatch hold is still owned until
    /// queue actions and hold release finish.
    HandoffComplete {
        expected_store_id: String,
        held_command_ids: Vec<String>,
    },
    /// The dispatch hold has been released after the destination harness
    /// started and any required transcript handoff completed.
    SettledOnDestination,
}

impl InPlaceMoveState {
    pub fn expected_store_id(&self) -> Option<&str> {
        match self {
            Self::HoldingDispatch {
                expected_store_id, ..
            }
            | Self::DestinationCommitted {
                expected_store_id, ..
            }
            | Self::HandoffComplete {
                expected_store_id, ..
            } => Some(expected_store_id),
            Self::Unfenced | Self::SettledOnDestination => None,
        }
    }

    pub fn is_fenced(&self) -> bool {
        self.expected_store_id().is_some()
    }

    pub fn held_command_ids(&self) -> &[String] {
        match self {
            Self::HoldingDispatch {
                held_command_ids, ..
            }
            | Self::DestinationCommitted {
                held_command_ids, ..
            }
            | Self::HandoffComplete {
                held_command_ids, ..
            } => held_command_ids,
            Self::Unfenced | Self::SettledOnDestination => &[],
        }
    }

    pub fn destination_committed(&self) -> bool {
        matches!(
            self,
            Self::DestinationCommitted { .. }
                | Self::HandoffComplete { .. }
                | Self::SettledOnDestination
        )
    }

    pub fn handoff_complete(&self) -> bool {
        matches!(
            self,
            Self::HandoffComplete { .. } | Self::SettledOnDestination
        )
    }

    pub fn fences_credentials(&self) -> bool {
        matches!(
            self,
            Self::HoldingDispatch { .. } | Self::DestinationCommitted { .. }
        )
    }

    /// Take the dispatch hold for `store_id`, or move it to the new store while
    /// preserving the current stage and captured command IDs.
    pub fn fence_dispatch(&mut self, store_id: String) {
        match self {
            Self::Unfenced => {
                *self = Self::HoldingDispatch {
                    expected_store_id: store_id,
                    held_command_ids: Vec::new(),
                };
            }
            Self::SettledOnDestination => {
                *self = Self::HandoffComplete {
                    expected_store_id: store_id,
                    held_command_ids: Vec::new(),
                };
            }
            Self::HoldingDispatch {
                expected_store_id, ..
            }
            | Self::DestinationCommitted {
                expected_store_id, ..
            }
            | Self::HandoffComplete {
                expected_store_id, ..
            } => *expected_store_id = store_id,
        }
    }

    /// Record the command IDs captured by the worker's hold, only when none are
    /// recorded yet.
    pub fn record_held_command_ids(&mut self, ids: Vec<String>) {
        let held = match self {
            Self::HoldingDispatch {
                held_command_ids, ..
            }
            | Self::DestinationCommitted {
                held_command_ids, ..
            }
            | Self::HandoffComplete {
                held_command_ids, ..
            } => held_command_ids,
            Self::Unfenced | Self::SettledOnDestination => return,
        };
        if held.is_empty() && !ids.is_empty() {
            *held = ids;
        }
    }

    /// Record that the destination launch committed on disk. Monotonic: a
    /// state that is already committed never moves backwards.
    pub fn mark_destination_committed(&mut self) {
        let previous = std::mem::take(self);
        match previous {
            Self::HoldingDispatch {
                expected_store_id,
                held_command_ids,
            } => {
                *self = Self::DestinationCommitted {
                    expected_store_id,
                    held_command_ids,
                };
            }
            Self::Unfenced => {
                debug_assert!(
                    false,
                    "mark_destination_committed requires a fenced in-place Move"
                );
            }
            Self::DestinationCommitted { .. }
            | Self::HandoffComplete { .. }
            | Self::SettledOnDestination => *self = previous,
        }
    }

    /// Record that the destination harness started and any required
    /// cross-harness transcript handoff is installed.
    pub fn mark_handoff_complete(&mut self) {
        let previous = std::mem::take(self);
        match previous {
            Self::HoldingDispatch {
                expected_store_id,
                held_command_ids,
            }
            | Self::DestinationCommitted {
                expected_store_id,
                held_command_ids,
            } => {
                *self = Self::HandoffComplete {
                    expected_store_id,
                    held_command_ids,
                };
            }
            Self::Unfenced => *self = Self::SettledOnDestination,
            Self::HandoffComplete { .. } | Self::SettledOnDestination => *self = previous,
        }
    }

    /// Release the dispatch hold after the destination started. Releasing
    /// while a cross-harness handoff is still owed is a programming error.
    pub fn release_fence(&mut self) {
        let previous = std::mem::take(self);
        match previous {
            Self::HoldingDispatch { .. } => *self = Self::Unfenced,
            Self::HandoffComplete { .. } => *self = Self::SettledOnDestination,
            Self::DestinationCommitted { .. } => {
                debug_assert!(
                    false,
                    "cannot release in-place Move fence while cross-harness transcript handoff is still owed"
                );
                *self = Self::Unfenced;
            }
            Self::Unfenced | Self::SettledOnDestination => *self = previous,
        }
    }

    /// Abandon the fence because the destination reload failed or the whole
    /// environment was replaced by a full restore.
    pub fn abort_fence(&mut self) {
        let previous = std::mem::take(self);
        match previous {
            Self::HandoffComplete { .. } => *self = Self::SettledOnDestination,
            Self::HoldingDispatch { .. } | Self::DestinationCommitted { .. } | Self::Unfenced => {
                *self = Self::Unfenced
            }
            Self::SettledOnDestination => *self = Self::SettledOnDestination,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
#[serde(try_from = "MoveOperationWire")]
pub struct MoveOperation {
    #[serde(default)]
    pub accepted_origins:
        std::collections::BTreeMap<String, crate::relay::protocol::AcceptedOrigin>,
    /// Daemon-owned continuation after an automatic quota profile switch.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub quota_stop_reason: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub quota_completed_command_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub quota_continuation: Option<QuotaMoveContinuation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub prepared_destination: Option<PreparedMoveDestination>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub accepted_preparation: Option<Box<MovePreparation>>,
    #[serde(default)]
    pub acknowledge_interruption: bool,
    /// Route chosen for cross-target archive + `.mj/keep/` transfer.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub transfer_route: Option<TransferRoute>,
    /// Typed suspend consent captured for this Move.
    #[serde(default)]
    pub consent: crate::suspend_consent::SuspendConsent,
    /// Relative `.mj/keep/` paths excluded from transfer.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub skip_keep_paths: Vec<PathBuf>,
    /// Ephemeral SSH keys / known_hosts files owned by this Move (persisted before install).
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub granted_keys: Vec<GrantedMoveKey>,
    /// Shared EC2 security-group ingress rules used by this Move (persisted before install).
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub granted_ec2_rules: Vec<GrantedEc2Rule>,
    /// In-place Move: operation-derived command ID for `SubmitFront` continuation.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub in_place_continuation_command_id: Option<String>,
    /// In-place Move: the single durable owner of the dispatch hold, the
    /// destination commit, and the cross-harness transcript handoff. The flat
    /// `in_place_*` JSON fields are preserved by the wire conversion.
    pub in_place_state: InPlaceMoveState,
    /// Environment changes deferred until the session's environment is next recreated.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub deferred_environment_changes: Vec<String>,
    /// Source-target Move snapshot streamed directly to the destination without
    /// staging on daemon disk or overwriting `session.checkpoint`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub source_snapshot: Option<Box<MoveSourceSnapshot>>,
    /// Keep the source harness stopped across recovery until destination restoration.
    #[serde(default)]
    pub source_checkpoint_only: bool,
    /// The destination is the source target: only the harness is replaced;
    /// the container or worker root and the workspace are kept.
    #[serde(default)]
    pub in_place: bool,
    pub operation_id: String,
    pub selection: MoveSelection,
    pub source_profile_id: String,
    pub source_target_template_id: String,
    pub source_target: Option<TargetLocator>,
    pub source_native_session_id: Option<String>,
    /// Frozen request inherited by the destination when selection says keep.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub inherited_resource_allocation: Option<SessionResourceAllocation>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub inherited_additional_mounts: Vec<AdditionalMount>,
    /// Applied source settings, used only for source recovery.
    pub source_additional_mounts: Vec<AdditionalMount>,
    pub source_resource_allocation: Option<SessionResourceAllocation>,
    pub destination_target: Option<TargetLocator>,
    pub destination_native_session_id: Option<String>,
    pub destination_store_id: Option<String>,
    pub configuration_fingerprint: String,
    pub checkpoint: Option<CheckpointMetadata>,
    /// Stopped identity retained across partially written resume conversions.
    pub recovery_session: Option<SessionRecord>,
    pub queue: ResumeQueueDisposition,
    pub phase: MovePhase,
    /// A durable boundary: once set, never restore or replay on another relay.
    pub queue_admission_started: bool,
    pub queue_admission_finished: bool,
    pub cancellation_requested: bool,
    pub created_at: String,
    pub updated_at: String,
    pub error: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct MoveOperationWire {
    #[serde(default)]
    accepted_origins: std::collections::BTreeMap<String, crate::relay::protocol::AcceptedOrigin>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    quota_stop_reason: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    quota_completed_command_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    quota_continuation: Option<QuotaMoveContinuation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    prepared_destination: Option<PreparedMoveDestination>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    accepted_preparation: Option<Box<MovePreparation>>,
    #[serde(default)]
    acknowledge_interruption: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    transfer_route: Option<TransferRoute>,
    #[serde(default)]
    consent: crate::suspend_consent::SuspendConsent,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    skip_keep_paths: Vec<PathBuf>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    granted_keys: Vec<GrantedMoveKey>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    granted_ec2_rules: Vec<GrantedEc2Rule>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    in_place_continuation_command_id: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    deferred_environment_changes: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    source_snapshot: Option<Box<MoveSourceSnapshot>>,
    #[serde(default)]
    source_checkpoint_only: bool,
    #[serde(default)]
    in_place: bool,
    operation_id: String,
    selection: MoveSelection,
    source_profile_id: String,
    source_target_template_id: String,
    source_target: Option<TargetLocator>,
    source_native_session_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    inherited_resource_allocation: Option<SessionResourceAllocation>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    inherited_additional_mounts: Vec<AdditionalMount>,
    source_additional_mounts: Vec<AdditionalMount>,
    source_resource_allocation: Option<SessionResourceAllocation>,
    destination_target: Option<TargetLocator>,
    destination_native_session_id: Option<String>,
    destination_store_id: Option<String>,
    configuration_fingerprint: String,
    checkpoint: Option<CheckpointMetadata>,
    recovery_session: Option<SessionRecord>,
    queue: ResumeQueueDisposition,
    phase: MovePhase,
    queue_admission_started: bool,
    queue_admission_finished: bool,
    cancellation_requested: bool,
    created_at: String,
    updated_at: String,
    error: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    in_place_expected_store_id: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    in_place_held_command_ids: Vec<String>,
    #[serde(default)]
    in_place_harness_restarted: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    in_place_destination_committed: bool,
}

#[derive(Serialize)]
struct MoveOperationSerialize<'a> {
    #[serde(skip_serializing_if = "std::collections::BTreeMap::is_empty")]
    accepted_origins:
        &'a std::collections::BTreeMap<String, crate::relay::protocol::AcceptedOrigin>,
    #[serde(skip_serializing_if = "Option::is_none")]
    quota_stop_reason: &'a Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    quota_completed_command_id: &'a Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    quota_continuation: &'a Option<QuotaMoveContinuation>,
    #[serde(skip_serializing_if = "Option::is_none")]
    prepared_destination: &'a Option<PreparedMoveDestination>,
    #[serde(skip_serializing_if = "Option::is_none")]
    accepted_preparation: &'a Option<Box<MovePreparation>>,
    acknowledge_interruption: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    transfer_route: &'a Option<TransferRoute>,
    consent: &'a crate::suspend_consent::SuspendConsent,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    skip_keep_paths: &'a Vec<PathBuf>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    granted_keys: &'a Vec<GrantedMoveKey>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    granted_ec2_rules: &'a Vec<GrantedEc2Rule>,
    #[serde(skip_serializing_if = "Option::is_none")]
    in_place_continuation_command_id: &'a Option<String>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    deferred_environment_changes: &'a Vec<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    source_snapshot: &'a Option<Box<MoveSourceSnapshot>>,
    source_checkpoint_only: bool,
    in_place: bool,
    operation_id: &'a String,
    selection: &'a MoveSelection,
    source_profile_id: &'a String,
    source_target_template_id: &'a String,
    source_target: &'a Option<TargetLocator>,
    source_native_session_id: &'a Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    inherited_resource_allocation: &'a Option<SessionResourceAllocation>,
    #[serde(skip_serializing_if = "Vec::is_empty")]
    inherited_additional_mounts: &'a Vec<AdditionalMount>,
    source_additional_mounts: &'a Vec<AdditionalMount>,
    source_resource_allocation: &'a Option<SessionResourceAllocation>,
    destination_target: &'a Option<TargetLocator>,
    destination_native_session_id: &'a Option<String>,
    destination_store_id: &'a Option<String>,
    configuration_fingerprint: &'a String,
    checkpoint: &'a Option<CheckpointMetadata>,
    recovery_session: &'a Option<SessionRecord>,
    queue: &'a ResumeQueueDisposition,
    phase: &'a MovePhase,
    queue_admission_started: bool,
    queue_admission_finished: bool,
    cancellation_requested: bool,
    created_at: &'a String,
    updated_at: &'a String,
    error: &'a Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    in_place_expected_store_id: Option<&'a str>,
    #[serde(skip_serializing_if = "slice_is_empty")]
    in_place_held_command_ids: &'a [String],
    in_place_harness_restarted: bool,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    in_place_destination_committed: bool,
}

fn slice_is_empty<T>(values: &&[T]) -> bool {
    values.is_empty()
}

impl<'a> From<&'a MoveOperation> for MoveOperationSerialize<'a> {
    fn from(op: &'a MoveOperation) -> Self {
        Self {
            accepted_origins: &op.accepted_origins,
            quota_stop_reason: &op.quota_stop_reason,
            quota_completed_command_id: &op.quota_completed_command_id,
            quota_continuation: &op.quota_continuation,
            prepared_destination: &op.prepared_destination,
            accepted_preparation: &op.accepted_preparation,
            acknowledge_interruption: op.acknowledge_interruption,
            transfer_route: &op.transfer_route,
            consent: &op.consent,
            skip_keep_paths: &op.skip_keep_paths,
            granted_keys: &op.granted_keys,
            granted_ec2_rules: &op.granted_ec2_rules,
            in_place_continuation_command_id: &op.in_place_continuation_command_id,
            deferred_environment_changes: &op.deferred_environment_changes,
            source_snapshot: &op.source_snapshot,
            source_checkpoint_only: op.source_checkpoint_only,
            in_place: op.in_place,
            operation_id: &op.operation_id,
            selection: &op.selection,
            source_profile_id: &op.source_profile_id,
            source_target_template_id: &op.source_target_template_id,
            source_target: &op.source_target,
            source_native_session_id: &op.source_native_session_id,
            inherited_resource_allocation: &op.inherited_resource_allocation,
            inherited_additional_mounts: &op.inherited_additional_mounts,
            source_additional_mounts: &op.source_additional_mounts,
            source_resource_allocation: &op.source_resource_allocation,
            destination_target: &op.destination_target,
            destination_native_session_id: &op.destination_native_session_id,
            destination_store_id: &op.destination_store_id,
            configuration_fingerprint: &op.configuration_fingerprint,
            checkpoint: &op.checkpoint,
            recovery_session: &op.recovery_session,
            queue: &op.queue,
            phase: &op.phase,
            queue_admission_started: op.queue_admission_started,
            queue_admission_finished: op.queue_admission_finished,
            cancellation_requested: op.cancellation_requested,
            created_at: &op.created_at,
            updated_at: &op.updated_at,
            error: &op.error,
            in_place_expected_store_id: op.in_place_state.expected_store_id(),
            in_place_held_command_ids: op.in_place_state.held_command_ids(),
            in_place_harness_restarted: op.in_place_state.handoff_complete(),
            in_place_destination_committed: matches!(
                op.in_place_state,
                InPlaceMoveState::DestinationCommitted { .. }
            ),
        }
    }
}

impl Serialize for MoveOperation {
    fn serialize<S: serde::Serializer>(
        &self,
        serializer: S,
    ) -> std::result::Result<S::Ok, S::Error> {
        MoveOperationSerialize::from(self).serialize(serializer)
    }
}

impl TryFrom<MoveOperationWire> for MoveOperation {
    type Error = String;

    fn try_from(wire: MoveOperationWire) -> std::result::Result<Self, Self::Error> {
        let in_place_state = match (
            wire.in_place_expected_store_id,
            wire.in_place_harness_restarted,
            wire.in_place_destination_committed,
        ) {
            (Some(expected_store_id), true, _) => InPlaceMoveState::HandoffComplete {
                expected_store_id,
                held_command_ids: wire.in_place_held_command_ids,
            },
            (Some(expected_store_id), false, true) => InPlaceMoveState::DestinationCommitted {
                expected_store_id,
                held_command_ids: wire.in_place_held_command_ids,
            },
            (Some(expected_store_id), false, false) => InPlaceMoveState::HoldingDispatch {
                expected_store_id,
                held_command_ids: wire.in_place_held_command_ids,
            },
            (None, true, _) => InPlaceMoveState::SettledOnDestination,
            (None, false, false) => InPlaceMoveState::Unfenced,
            (None, false, true) => {
                return Err("invalid MoveOperation: in_place_destination_committed requires in_place_expected_store_id".into());
            }
        };
        Ok(MoveOperation {
            accepted_origins: wire.accepted_origins,
            quota_stop_reason: wire.quota_stop_reason,
            quota_completed_command_id: wire.quota_completed_command_id,
            quota_continuation: wire.quota_continuation,
            prepared_destination: wire.prepared_destination,
            accepted_preparation: wire.accepted_preparation,
            acknowledge_interruption: wire.acknowledge_interruption,
            transfer_route: wire.transfer_route,
            consent: wire.consent,
            skip_keep_paths: wire.skip_keep_paths,
            granted_keys: wire.granted_keys,
            granted_ec2_rules: wire.granted_ec2_rules,
            in_place_state,
            in_place_continuation_command_id: wire.in_place_continuation_command_id,
            deferred_environment_changes: wire.deferred_environment_changes,
            source_snapshot: wire.source_snapshot,
            source_checkpoint_only: wire.source_checkpoint_only,
            in_place: wire.in_place,
            operation_id: wire.operation_id,
            selection: wire.selection,
            source_profile_id: wire.source_profile_id,
            source_target_template_id: wire.source_target_template_id,
            source_target: wire.source_target,
            source_native_session_id: wire.source_native_session_id,
            inherited_resource_allocation: wire.inherited_resource_allocation,
            inherited_additional_mounts: wire.inherited_additional_mounts,
            source_additional_mounts: wire.source_additional_mounts,
            source_resource_allocation: wire.source_resource_allocation,
            destination_target: wire.destination_target,
            destination_native_session_id: wire.destination_native_session_id,
            destination_store_id: wire.destination_store_id,
            configuration_fingerprint: wire.configuration_fingerprint,
            checkpoint: wire.checkpoint,
            recovery_session: wire.recovery_session,
            queue: wire.queue,
            phase: wire.phase,
            queue_admission_started: wire.queue_admission_started,
            queue_admission_finished: wire.queue_admission_finished,
            cancellation_requested: wire.cancellation_requested,
            created_at: wire.created_at,
            updated_at: wire.updated_at,
            error: wire.error,
        })
    }
}

impl MoveOperation {
    /// Every command a retained Move queue can resubmit, including quota continuation.
    pub fn queue_command_ids(
        &self,
        canonical: &crate::archive::CanonicalSessionSnapshot,
    ) -> std::collections::BTreeSet<String> {
        self.queue_command_ids_from_prompts(&canonical.queued_prompts)
    }

    pub fn queue_command_ids_from_prompts(
        &self,
        queued_prompts: &[crate::archive::CanonicalQueuedPrompt],
    ) -> std::collections::BTreeSet<String> {
        let mut ids = queued_prompts
            .iter()
            .map(|queued| queued.command_id.clone())
            .collect::<std::collections::BTreeSet<_>>();
        if self.quota_stop_reason.is_some() {
            ids.insert(
                crate::continuation::GeneratedPrompt::QuotaRetry.command_id(&self.operation_id),
            );
        }
        ids
    }

    /// Capture the two independently owned facts at acceptance of each attempt.
    pub fn capture_container_settings(&mut self, source: &SessionRecord) {
        let applied = super::applied_container_settings(source);
        self.source_resource_allocation = applied.resource_allocation.cloned();
        self.source_additional_mounts = applied.additional_mounts.to_vec();
        self.inherited_resource_allocation = if self.selection.resource_allocation.is_none()
            && !self.selection.clear_resource_allocation
        {
            source.resource_allocation.clone()
        } else {
            None
        };
        self.inherited_additional_mounts = if self.selection.additional_mounts.is_none() {
            source.additional_mounts.clone()
        } else {
            Vec::new()
        };
    }

    /// Explicit Resume resolves a cancelled Move by finishing its queue
    /// without ever admitting it. Its archives are then historical, just as
    /// for a completed Move, and cannot make a later Move a retry.
    pub fn is_resolved(&self) -> bool {
        self.phase == MovePhase::Completed
            || (self.phase == MovePhase::Cancelled
                && !self.queue_admission_started
                && self.queue_admission_finished)
    }

    /// Whether this Move retains its source environment before destination
    /// ownership commits. Both in-place Moves (which never recreate the target)
    /// and cross-target Moves before `DestinationOwns` keep the source intact so
    /// any pre-commit interruption or failure rolls back to the source instead
    /// of tearing it down before a destination exists.
    pub fn retains_source_environment(&self) -> bool {
        self.in_place || (!self.phase.destination_owns() && !self.queue_admission_started)
    }

    pub fn restore_artifact(&self) -> Option<&CheckpointMetadata> {
        self.checkpoint.as_ref()
    }

    pub fn retains_checkpoint(&self) -> bool {
        (!self.is_resolved() && self.phase != MovePhase::Cancelled)
            || (self.queue_admission_started && !self.queue_admission_finished)
    }

    /// Every checkpoint archive this Move keeps on disk. The startup archive
    /// sweep and the superseded-checkpoint prune both ask this one question, so
    /// neither can delete an archive the Move still restores from.
    pub fn retained_archives(&self) -> impl Iterator<Item = &CheckpointMetadata> {
        self.retains_checkpoint()
            .then_some(self.checkpoint.as_ref())
            .into_iter()
            .flatten()
    }

    /// Whether an unfinished Move still has the checkpoint a retry restores.
    ///
    /// The Move record owns this fact. When its archive is found missing, the
    /// reference is removed from the record, so the recovery guidance, the API
    /// and the retry admission all read the loss from here.
    pub fn checkpoint_retained(&self) -> bool {
        !self.is_resolved() && (self.restore_artifact().is_some() || self.source_snapshot.is_some())
    }

    /// Whether this in-place Move owns its worker's dispatch hold and so owns
    /// the retry too.
    ///
    /// An in-place Move transfers no archive: the worker holds the state a
    /// retry resumes, behind `in_place_expected_store_id` and the hold named
    /// by `operation_id`. The worker may already have committed or started the
    /// reload this Move asked for while the daemon lost the reply, so the next
    /// attempt must be this Move again (same `operation_id`), never a new one
    /// that the worker's hold would refuse and that would overwrite the
    /// record the fence lives in.
    ///
    /// The store fence is cleared only once the session record matches what
    /// the worker holds (or the hold is released), so a `Failed` or
    /// `Cancelled` Move that still carries it is awaited just as an active one.
    pub fn awaits_worker_reload(&self) -> bool {
        self.in_place && !self.is_resolved() && self.in_place_state.is_fenced()
    }

    /// Whether a cross-harness destination handoff still gates credential
    /// synchronization for this in-place Move.
    pub fn fences_in_place_credentials(&self) -> bool {
        self.in_place && self.in_place_state.fences_credentials()
    }

    /// Whether a retry of this Move has something to resume: a checkpoint, or
    /// the worker-held reload of an in-place Move.
    pub fn retry_retained(&self) -> bool {
        self.checkpoint_retained() || self.awaits_worker_reload()
    }

    /// Whether the sealed selection of this Move, rather than the request,
    /// decides a retry's defaults.
    pub fn holds_retry_state(&self) -> bool {
        self.holds_source_environment() || self.awaits_worker_reload()
    }

    /// Whether a surface should offer to retry this failed or cancelled Move:
    /// it still has its checkpoint, or queued work already began on the
    /// destination and only this Move may finish admitting it.
    pub fn offers_retry(&self) -> bool {
        matches!(self.phase, MovePhase::Failed | MovePhase::Cancelled)
            && (self.retry_retained()
                || (self.queue_admission_started && !self.queue_admission_finished))
    }

    /// Whether this unfinished Move holds the source environment (the target,
    /// its worker root and the checkout) for an explicit retry. While it does,
    /// Resume would recreate what the Move promised to keep, so only a retried
    /// Move or Destroy may act on the session.
    pub fn holds_source_environment(&self) -> bool {
        self.retains_source_environment() && !self.is_resolved() && self.recovery_session.is_some()
    }

    pub fn is_active(&self) -> bool {
        self.phase.is_active()
    }
}

#[cfg(test)]
mod in_place_state_tests {
    use super::*;

    fn wire(
        store: Option<&str>,
        held: &[&str],
        harness_restarted: bool,
        destination_committed: bool,
    ) -> String {
        let store = store.map_or_else(|| "null".to_owned(), |store| format!("\"{store}\""));
        let held = held
            .iter()
            .map(|id| format!("\"{id}\""))
            .collect::<Vec<_>>()
            .join(",");
        format!(
            r#"{{"operation_id":"op","selection":{{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null}},"source_profile_id":"p","source_target_template_id":"t","source_target":null,"source_native_session_id":null,"source_additional_mounts":[],"source_resource_allocation":null,"destination_target":null,"destination_native_session_id":null,"destination_store_id":null,"configuration_fingerprint":"f","checkpoint":null,"recovery_session":null,"queue":"start","phase":"capturing","queue_admission_started":false,"queue_admission_finished":false,"cancellation_requested":false,"created_at":"now","updated_at":"now","error":null,"in_place":true,"in_place_expected_store_id":{store},"in_place_held_command_ids":[{held}],"in_place_harness_restarted":{harness_restarted},"in_place_destination_committed":{destination_committed}}}"#
        )
    }

    fn decode(json: &str) -> MoveOperation {
        serde_json::from_str(json).unwrap()
    }

    #[test]
    fn wire_round_trips_every_state() {
        for (state, store, held, restarted, committed) in [
            (InPlaceMoveState::Unfenced, None, &[][..], false, false),
            (
                InPlaceMoveState::HoldingDispatch {
                    expected_store_id: "store".into(),
                    held_command_ids: vec!["held".into()],
                },
                Some("store"),
                &["held"][..],
                false,
                false,
            ),
            (
                InPlaceMoveState::DestinationCommitted {
                    expected_store_id: "store".into(),
                    held_command_ids: vec!["held".into()],
                },
                Some("store"),
                &["held"][..],
                false,
                true,
            ),
            (
                InPlaceMoveState::HandoffComplete {
                    expected_store_id: "store".into(),
                    held_command_ids: vec!["held".into()],
                },
                Some("store"),
                &["held"][..],
                true,
                false,
            ),
            (
                InPlaceMoveState::SettledOnDestination,
                None,
                &[][..],
                true,
                false,
            ),
        ] {
            let operation = decode(&wire(store, held, restarted, committed));
            assert_eq!(operation.in_place_state, state, "{state:?}");
            let encoded = serde_json::to_value(&operation).unwrap();
            assert_eq!(
                encoded["in_place_expected_store_id"].as_str(),
                store,
                "{state:?}"
            );
            assert_eq!(
                encoded["in_place_held_command_ids"]
                    .as_array()
                    .map(Vec::len)
                    .unwrap_or(0),
                held.len(),
                "{state:?}"
            );
            assert_eq!(
                encoded["in_place_harness_restarted"].as_bool(),
                Some(restarted),
                "{state:?}"
            );
            assert_eq!(
                encoded
                    .get("in_place_destination_committed")
                    .and_then(|value| value.as_bool()),
                committed.then_some(true),
                "{state:?}"
            );
            let reparsed = decode(&serde_json::to_string(&operation).unwrap());
            assert_eq!(reparsed, operation);
        }
    }

    #[test]
    fn wire_rejects_committed_without_a_store() {
        let error = serde_json::from_str::<MoveOperation>(&wire(None, &[], false, true))
            .unwrap_err()
            .to_string();
        assert!(
            error.contains("in_place_destination_committed requires in_place_expected_store_id"),
            "{error}"
        );
    }

    #[test]
    fn stored_move_operation_still_falls_back_to_legacy_handoff_rows() {
        let legacy = r#"{"operation_id":"op","source_profile_id":"p","source_target_template_id":"t","source_target":null,"source_native_session_id":null,"destination_target":null,"destination_native_session_id":null,"destination_store_id":null,"queue":"start","phase":"failed","created_at":"now","updated_at":"now","handoff":null}"#;
        match StoredMoveOperation::decode_json(legacy).unwrap() {
            StoredMoveOperation::Legacy(operation) => assert_eq!(operation.operation_id, "op"),
            StoredMoveOperation::Current(_) => panic!("legacy handoff row decoded as current"),
        }
        match StoredMoveOperation::decode_json(&wire(None, &[], false, false)).unwrap() {
            StoredMoveOperation::Current(operation) => {
                assert_eq!(operation.in_place_state, InPlaceMoveState::Unfenced);
            }
            StoredMoveOperation::Legacy(_) => panic!("current row decoded as legacy"),
        }
    }

    #[test]
    fn transitions_own_the_hold_commit_and_handoff_stages() {
        let mut state = InPlaceMoveState::Unfenced;
        assert_eq!(state.expected_store_id(), None);
        assert!(!state.is_fenced());
        assert!(!state.destination_committed());
        assert!(!state.handoff_complete());
        assert!(!state.fences_credentials());

        state.fence_dispatch("store-a".into());
        assert_eq!(
            state,
            InPlaceMoveState::HoldingDispatch {
                expected_store_id: "store-a".into(),
                held_command_ids: Vec::new(),
            }
        );
        assert!(state.is_fenced());
        assert!(state.fences_credentials());
        state.record_held_command_ids(vec!["one".into()]);
        state.record_held_command_ids(vec!["two".into()]);
        assert_eq!(state.held_command_ids(), ["one"]);

        state.fence_dispatch("store-b".into());
        let InPlaceMoveState::HoldingDispatch {
            expected_store_id,
            held_command_ids,
        } = &state
        else {
            panic!("re-fencing must keep the stage");
        };
        assert_eq!(expected_store_id, "store-b");
        assert_eq!(held_command_ids, &["one".to_owned()]);

        state.mark_destination_committed();
        assert!(matches!(
            state,
            InPlaceMoveState::DestinationCommitted {
                expected_store_id: _,
                held_command_ids: _,
            }
        ));
        assert!(state.destination_committed());
        assert!(!state.handoff_complete());
        assert!(state.fences_credentials());
        // Monotonic.
        state.mark_destination_committed();
        assert!(matches!(
            state,
            InPlaceMoveState::DestinationCommitted { .. }
        ));

        state.mark_handoff_complete();
        assert!(matches!(state, InPlaceMoveState::HandoffComplete { .. }));
        assert!(state.handoff_complete());
        assert!(!state.fences_credentials());
        assert_eq!(state.held_command_ids(), ["one"]);

        state.mark_handoff_complete();
        assert!(matches!(state, InPlaceMoveState::HandoffComplete { .. }));
        state.release_fence();
        assert_eq!(state, InPlaceMoveState::SettledOnDestination);
        state.release_fence();
        assert_eq!(state, InPlaceMoveState::SettledOnDestination);

        // Unfenced -> HandoffComplete when switching from a settled state.
        state.fence_dispatch("store-c".into());
        assert!(matches!(state, InPlaceMoveState::HandoffComplete { .. }));
        state.abort_fence();
        assert_eq!(state, InPlaceMoveState::SettledOnDestination);

        // A fresh hold aborts back to unfenced; a held handoff stays settled.
        let mut state = InPlaceMoveState::Unfenced;
        state.fence_dispatch("store".into());
        state.abort_fence();
        assert_eq!(state, InPlaceMoveState::Unfenced);
        state.fence_dispatch("store".into());
        state.mark_handoff_complete();
        state.abort_fence();
        assert_eq!(state, InPlaceMoveState::SettledOnDestination);

        // Parked in-place Moves may complete the handoff without a hold.
        let mut state = InPlaceMoveState::Unfenced;
        state.mark_handoff_complete();
        assert_eq!(state, InPlaceMoveState::SettledOnDestination);
        assert!(state.destination_committed());

        // Releasing a hold without a destination start is the abort path.
        let mut state = InPlaceMoveState::Unfenced;
        state.fence_dispatch("store".into());
        state.release_fence();
        assert_eq!(state, InPlaceMoveState::Unfenced);
    }
}
