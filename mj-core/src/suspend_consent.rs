//! Typed suspend/move consent and preflight contracts shared across the
//! checkpoint engine, daemon wire protocol, store, CLI, TUI, and web viewer.

/// Prefix marking fallback metadata identities for unreadable untracked files.
pub const UNREADABLE_IDENTITY_PREFIX: &str = "unreadable:";

/// Shared hint token for suspend refusals that explicit interrupt consent bypasses.
pub const INTERRUPT_REFUSAL_HINT: &str = "pass --interrupt";

pub fn is_interrupt_suspend_refusal(error: &str) -> bool {
    error.contains(INTERRUPT_REFUSAL_HINT)
}

use serde::{Deserialize, Serialize};
use std::fmt;
use std::path::PathBuf;

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct CheckoutKey {
    pub repository_id: String,
    pub checkout_path: PathBuf,
}

impl Default for CheckoutKey {
    fn default() -> Self {
        Self {
            repository_id: "workspace".into(),
            checkout_path: PathBuf::new(),
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(transparent)]
pub struct FileIdentity(String);

impl FileIdentity {
    pub fn new(hex: String) -> Self {
        Self(hex)
    }

    pub fn as_str(&self) -> &str {
        &self.0
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub enum UntrackedItem {
    Path {
        checkout: CheckoutKey,
        path: PathBuf,
        identity: FileIdentity,
    },
    NestedRepository {
        checkout: CheckoutKey,
        path: PathBuf,
        identity: FileIdentity,
    },
    Stash {
        checkout: CheckoutKey,
        commit: String,
        message: String,
    },
    KeepDirFile {
        checkout: CheckoutKey,
        path: PathBuf,
        identity: FileIdentity,
    },
}

impl UntrackedItem {
    pub fn has_unreadable_identity(&self) -> bool {
        match self {
            Self::Path { identity, .. }
            | Self::NestedRepository { identity, .. }
            | Self::KeepDirFile { identity, .. } => {
                identity.as_str().starts_with(UNREADABLE_IDENTITY_PREFIX)
            }
            Self::Stash { .. } => false,
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub enum UntrackedConsent {
    #[default]
    None,
    Any,
    Shown(Vec<UntrackedItem>),
}

impl UntrackedConsent {
    pub fn is_none(&self) -> bool {
        matches!(self, Self::None)
    }

    pub fn covers(&self, item: &UntrackedItem) -> bool {
        match self {
            Self::None => false,
            Self::Any => true,
            Self::Shown(items) => {
                !item.has_unreadable_identity() && items.iter().any(|shown| shown == item)
            }
        }
    }
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
pub enum GitOperationKind {
    Merge,
    Rebase,
    CherryPick,
    Revert,
    Am,
    Bisect,
}

impl fmt::Display for GitOperationKind {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::Merge => write!(f, "merge"),
            Self::Rebase => write!(f, "rebase"),
            Self::CherryPick => write!(f, "cherry-pick"),
            Self::Revert => write!(f, "revert"),
            Self::Am => write!(f, "am"),
            Self::Bisect => write!(f, "bisect"),
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct GitOperation {
    pub checkout: CheckoutKey,
    pub kind: GitOperationKind,
}

pub type ShownOperation = GitOperation;

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub enum OperationConsent {
    #[default]
    None,
    Any,
    Shown(Vec<ShownOperation>),
}

impl OperationConsent {
    pub fn is_none(&self) -> bool {
        matches!(self, Self::None)
    }

    pub fn covers(&self, operation: &ShownOperation) -> bool {
        match self {
            Self::None => false,
            Self::Any => true,
            Self::Shown(items) => items.iter().any(|shown| shown == operation),
        }
    }
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct CaptureConsent {
    #[serde(default)]
    pub untracked: UntrackedConsent,
    #[serde(default)]
    pub operations: OperationConsent,
    // Older workers ignore this field and keep requiring consent for these
    // files. They cannot silently discard them because of the new exemption.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub move_keep: Option<crate::session_keep::MoveKeep>,
}

/// Consent persisted on `sessions.closing_consent` when a suspend is accepted,
/// and sent over the daemon wire and HTTP API.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct SuspendConsent {
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub interrupt: bool,
    #[serde(default)]
    pub discard_untracked: UntrackedConsent,
    #[serde(default)]
    pub abort_operations: OperationConsent,
    #[serde(default)]
    pub without_checkpoint: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub confirm_no_checkpoint: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub history_only: bool,
}

impl SuspendConsent {
    pub fn validate(&self) -> anyhow::Result<()> {
        if self.without_checkpoint && self.history_only {
            return Err(crate::refusal::Refusal::precondition(
                "history-only and without-checkpoint suspend are mutually exclusive",
            )
            .into());
        }
        Ok(())
    }

    pub fn capture_consent(&self) -> CaptureConsent {
        CaptureConsent {
            move_keep: None,
            untracked: self.discard_untracked.clone(),
            operations: self.abort_operations.clone(),
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
pub struct UntrackedPath {
    pub checkout: CheckoutKey,
    pub path: PathBuf,
    pub bytes: u64,
    pub identity: FileIdentity,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct SuspendUntrackedStash {
    pub checkout: CheckoutKey,
    pub commit: String,
    pub message: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct KeepDirEntry {
    pub checkout: CheckoutKey,
    pub path: PathBuf,
    pub bytes: u64,
    pub identity: FileIdentity,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct SuspendBlocker {
    pub kind: String,
    pub paths: Vec<String>,
    pub remedy: String,
}

impl SuspendBlocker {
    /// Normalize either a current snake_case kind code or a legacy Rust Debug
    /// `SnapshotRefused` string emitted by an older remote worker.
    pub fn normalized_kind(&self) -> &str {
        let raw = self.kind.as_str();
        let prefix = raw
            .split(|c: char| !c.is_ascii_alphanumeric() && c != '_')
            .next()
            .unwrap_or(raw);
        match prefix {
            "Untracked" | "untracked" => "untracked",
            "OperationInProgress" | "operation_in_progress" => "operation_in_progress",
            "DirtySubmodule" | "dirty_submodule" => "dirty_submodule",
            "MissingManagedOrigin" | "missing_managed_origin" => "missing_managed_origin",
            "OriginRemovedByTeardown" | "origin_removed_by_teardown" => {
                "origin_removed_by_teardown"
            }
            "UnrepresentedGitState" | "unrepresented_git_state" => "unrepresented_git_state",
            "HiddenTrackedEdits" | "hidden_tracked_edits" => "hidden_tracked_edits",
            "IntentToAdd" | "intent_to_add" => "intent_to_add",
            "UntrackedSubmoduleRegistration" | "untracked_submodule_registration" => {
                "untracked_submodule_registration"
            }
            "TrackedKeepFiles" | "tracked_keep_files" => "tracked_keep_files",
            _ => raw,
        }
    }
    pub fn title(&self) -> &str {
        match self.normalized_kind() {
            "untracked" => "Untracked items",
            "operation_in_progress" => "Git operation in progress",
            "dirty_submodule" => "Dirty submodule",
            "missing_managed_origin" => "Missing Git origin",
            "origin_removed_by_teardown" => "Origin depends on clone",
            "unrepresented_git_state" => "External worktrees & Git state",
            "hidden_tracked_edits" => "Hidden tracked edits",
            "intent_to_add" => "Intent-to-add files",
            "untracked_submodule_registration" => "Untracked submodule registration",
            "tracked_keep_files" => "Tracked .mj/keep files",
            other => other,
        }
    }
    pub fn is_auto_fixable(&self) -> bool {
        matches!(
            self.normalized_kind(),
            "hidden_tracked_edits" | "unrepresented_git_state"
        )
    }
}
impl SuspendPreflight {
    pub fn has_auto_fixable_blockers(&self) -> bool {
        self.blockers.iter().any(SuspendBlocker::is_auto_fixable)
    }
}
/// Human-readable refusal for a direct `mj suspend` that still has blockers.
pub fn format_suspend_blockers(blockers: &[SuspendBlocker]) -> String {
    let mut text = String::from("Cannot suspend until these blockers are resolved:\n");
    for (index, blocker) in blockers.iter().enumerate() {
        text.push('\n');
        let number = index + 1;
        let title = blocker.title();
        match blocker.paths.len() {
            0 => text.push_str(&format!("{number}. {title}\n")),
            1 => text.push_str(&format!("{number}. {title} (1 item)\n")),
            count => text.push_str(&format!("{number}. {title} ({count} items)\n")),
        }
        for path in &blocker.paths {
            text.push_str(&format!("  - {path}\n"));
        }
        text.push_str(&format!("  Fix: {}\n", blocker.remedy));
    }
    text
}

pub fn format_blocker_cleanup_prompt(blockers: &[SuspendBlocker]) -> String {
    let mut text = String::from(
        "Inspect and resolve these suspend blockers. Preserve or push wanted work, then report when ready to suspend.\n",
    );
    for blocker in blockers {
        text.push_str(&format!("\n{}\n", blocker.title()));
        for path in &blocker.paths {
            text.push_str(&format!("- {path}\n"));
        }
        text.push_str(&format!("Fix: {}\n", blocker.remedy));
    }
    text
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ExistingCheckpointSummary {
    pub verified: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub created_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub age_seconds: Option<u64>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct DryRunEstimate {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub git_delta_bytes: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub git_delta_unavailable_reason: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub session_state_bytes: Option<u64>,
    pub keep_dir_bytes: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub transfer_route: Option<String>,
}

/// Target-side input for `mj-worker suspend-preflight --spec -`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct WorkerPreflightRepo {
    pub id: String,
    pub path: PathBuf,
    #[serde(default)]
    pub raw: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exclude_commits: Option<Vec<String>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub keep_dir: Option<PathBuf>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub origin_override: Option<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub accepted_origin_override: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct WorkerSuspendPreflightSpec {
    pub session_id: String,
    pub repositories: Vec<WorkerPreflightRepo>,
    #[serde(default)]
    pub dry_run: bool,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub include_origins: bool,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct WorkerSuspendPreflightResult {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub accepted_origins: Option<std::collections::BTreeMap<String, Option<String>>>,
    #[serde(default)]
    pub untracked: Vec<UntrackedPath>,
    #[serde(default)]
    pub nested_repositories: Vec<UntrackedPath>,
    #[serde(default)]
    pub untracked_stashes: Vec<SuspendUntrackedStash>,
    #[serde(default)]
    pub keep_dir_entries: Vec<KeepDirEntry>,
    #[serde(default)]
    pub keep_dir_bytes: u64,
    #[serde(default)]
    pub operations: Vec<ShownOperation>,
    #[serde(default)]
    pub raw: bool,
    #[serde(default)]
    pub blockers: Vec<SuspendBlocker>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dry_run: Option<DryRunEstimate>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct SuspendPreflight {
    #[serde(skip)]
    pub accepted_origins:
        Box<std::collections::BTreeMap<String, crate::relay::protocol::AcceptedOrigin>>,
    pub session_id: String,
    #[serde(default)]
    pub untracked: Vec<UntrackedPath>,
    #[serde(default)]
    pub nested_repositories: Vec<UntrackedPath>,
    #[serde(default)]
    pub untracked_stashes: Vec<SuspendUntrackedStash>,
    #[serde(default)]
    pub keep_dir_entries: Vec<KeepDirEntry>,
    #[serde(default)]
    pub keep_dir_bytes: u64,
    #[serde(default)]
    pub operations: Vec<ShownOperation>,
    #[serde(default)]
    pub raw: bool,
    #[serde(default)]
    pub interrupting: bool,
    #[serde(default)]
    pub children_not_handed_back: Vec<String>,
    #[serde(default, skip_serializing_if = "is_zero")]
    pub owning_children_to_suspend: usize,
    #[serde(default)]
    pub blockers: Vec<SuspendBlocker>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub existing_checkpoint: Option<ExistingCheckpointSummary>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub dry_run: Option<DryRunEstimate>,
}

fn is_zero(count: &usize) -> bool {
    *count == 0
}

pub fn owning_children_suspend_warning(count: usize) -> Option<String> {
    match count {
        0 => None,
        1 => Some("Suspending also suspends one child with its own environment and drops that child's untracked files.".into()),
        _ => Some(format!("Suspending also suspends {count} children with their own environments and drops their untracked files.")),
    }
}

impl SuspendPreflight {
    pub fn has_blockers(&self) -> bool {
        !self.blockers.is_empty()
    }

    pub fn has_unreadable_untracked(&self) -> bool {
        !self.raw
            && (self.untracked.iter().any(|entry| {
                entry
                    .identity
                    .as_str()
                    .starts_with(UNREADABLE_IDENTITY_PREFIX)
            }) || self.nested_repositories.iter().any(|entry| {
                entry
                    .identity
                    .as_str()
                    .starts_with(UNREADABLE_IDENTITY_PREFIX)
            }) || self.keep_dir_entries.iter().any(|entry| {
                entry
                    .identity
                    .as_str()
                    .starts_with(UNREADABLE_IDENTITY_PREFIX)
            }))
    }

    pub fn untracked_count(&self) -> usize {
        self.untracked.len()
            + self.nested_repositories.len()
            + self.untracked_stashes.len()
            + self.keep_dir_entries.len()
    }

    pub fn untracked_discard_count(&self) -> usize {
        // Raw preflight describes a single retained checkout.
        if self.raw { 0 } else { self.untracked_count() }
    }

    pub fn has_warnings(&self) -> bool {
        self.untracked_discard_count() > 0
            || !self.operations.is_empty()
            || self.interrupting
            || !self.children_not_handed_back.is_empty()
            || self.owning_children_to_suspend > 0
    }

    pub fn requires_confirmation(&self) -> bool {
        self.has_blockers() || self.has_warnings() || self.raw
    }

    pub fn shown_untracked_consent(&self) -> UntrackedConsent {
        let count = self.untracked_discard_count();
        if count == 0 {
            return UntrackedConsent::None;
        }
        let mut items = Vec::with_capacity(count);
        for entry in &self.untracked {
            items.push(UntrackedItem::Path {
                checkout: entry.checkout.clone(),
                path: entry.path.clone(),
                identity: entry.identity.clone(),
            });
        }
        for entry in &self.nested_repositories {
            items.push(UntrackedItem::NestedRepository {
                checkout: entry.checkout.clone(),
                path: entry.path.clone(),
                identity: entry.identity.clone(),
            });
        }
        for entry in &self.untracked_stashes {
            items.push(UntrackedItem::Stash {
                checkout: entry.checkout.clone(),
                commit: entry.commit.clone(),
                message: entry.message.clone(),
            });
        }
        for entry in &self.keep_dir_entries {
            items.push(UntrackedItem::KeepDirFile {
                checkout: entry.checkout.clone(),
                path: entry.path.clone(),
                identity: entry.identity.clone(),
            });
        }
        UntrackedConsent::Shown(items)
    }

    pub fn shown_operation_consent(&self) -> OperationConsent {
        if self.operations.is_empty() {
            OperationConsent::None
        } else {
            OperationConsent::Shown(self.operations.clone())
        }
    }

    pub fn shown_consent(&self) -> SuspendConsent {
        SuspendConsent {
            interrupt: self.interrupting,
            discard_untracked: self.shown_untracked_consent(),
            abort_operations: self.shown_operation_consent(),
            without_checkpoint: false,
            confirm_no_checkpoint: false,
            history_only: false,
        }
    }

    /// Displayable list of untracked items for UIs and CLI output.
    pub fn untracked_display_paths(&self) -> Vec<String> {
        let mut paths = Vec::with_capacity(self.untracked_count());
        for entry in &self.untracked {
            paths.push(entry.path.display().to_string());
        }
        for entry in &self.nested_repositories {
            paths.push(format!("{} (nested repository)", entry.path.display()));
        }
        for entry in &self.untracked_stashes {
            paths.push(format!(
                "stash {} ({})",
                &entry.commit[..entry.commit.len().min(8)],
                entry.message
            ));
        }
        for entry in &self.keep_dir_entries {
            paths.push(format!(".mj/keep/{}", entry.path.display()));
        }
        paths
    }
}

/// Report a sample of what the final checkpoint inventory discarded.
pub fn format_dropped_untracked(items: &[UntrackedItem]) -> String {
    // A summary samples paths; its count covers the entire inventory.
    let sample = items
        .iter()
        .take(5)
        .map(|item| match item {
            UntrackedItem::Path { path, .. } | UntrackedItem::NestedRepository { path, .. } => {
                format!("{:?}", path)
            }
            UntrackedItem::KeepDirFile { path, .. } => {
                format!("{:?}", std::path::Path::new(".mj/keep").join(path))
            }
            UntrackedItem::Stash { commit, .. } => {
                format!("stash {}", &commit[..commit.len().min(8)])
            }
        })
        .collect::<Vec<_>>()
        .join(", ");
    format!("{} ({sample})", items.len())
}

/// Format the canonical agent/CLI refusal message for untracked files.
pub fn format_untracked_refusal(count: usize, first_paths: &[String]) -> String {
    format!(
        "{} Ignored files are never kept.",
        format_move_untracked_refusal(count, first_paths)
    )
}

pub fn format_move_untracked_refusal(count: usize, first_paths: &[String]) -> String {
    let preview: Vec<&str> = first_paths.iter().take(5).map(String::as_str).collect();
    let suffix = if count > preview.len() { "…" } else { "" };
    format!(
        "{count} untracked files will not be kept: {}{suffix} `git add` (or commit) anything you want to keep, or pass `--discard-untracked`.",
        preview.join(", ")
    )
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WorkerResolveBlockersSpec {
    pub repositories: Vec<WorkerPreflightRepo>,
}
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MovedWorktreeSummary {
    pub from: String,
    pub to: String,
}
#[derive(Debug, Clone, Default, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WorkerResolveBlockersResult {
    pub cleared_hidden_paths: Vec<String>,
    pub moved_worktrees: Vec<MovedWorktreeSummary>,
    pub skipped_worktrees: Vec<String>,
}
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ResolveSuspendBlockersResponse {
    pub cleared_hidden_paths: Vec<String>,
    pub moved_worktrees: Vec<MovedWorktreeSummary>,
    pub skipped_worktrees: Vec<String>,
    pub preflight: SuspendPreflight,
}
impl ResolveSuspendBlockersResponse {
    pub fn summary(&self) -> String {
        let mut text = format!(
            "Cleared flags on {} paths; moved {} worktrees; skipped {} worktrees.",
            self.cleared_hidden_paths.len(),
            self.moved_worktrees.len(),
            self.skipped_worktrees.len()
        );
        if !self.moved_worktrees.is_empty() {
            let moves = self
                .moved_worktrees
                .iter()
                .map(|m| format!("{} -> {}", m.from, m.to))
                .collect::<Vec<_>>()
                .join(", ");
            text.push_str(&format!(" Moved: {moves}."));
        }
        if !self.skipped_worktrees.is_empty() {
            text.push_str(&format!(" Skipped: {}.", self.skipped_worktrees.join("; ")));
        }
        text
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn suspend_consent_interrupt_preflight_and_refusal_hint() {
        let mut preflight = super::SuspendPreflight::default();
        assert!(!preflight.shown_consent().interrupt);
        preflight.interrupting = true;
        assert!(preflight.shown_consent().interrupt);
        assert!(super::is_interrupt_suspend_refusal(
            "retry later or pass --interrupt"
        ));
        assert!(!super::is_interrupt_suspend_refusal("other failure"));
    }
    #[test]
    fn suspend_consent_interrupt_wire_compatibility() {
        let default = super::SuspendConsent::default();
        let json = serde_json::to_value(&default).unwrap();
        assert!(json.get("interrupt").is_none());
        let enabled = super::SuspendConsent {
            interrupt: true,
            ..default
        };
        let json = serde_json::to_string(&enabled).unwrap();
        assert_eq!(
            serde_json::from_str::<super::SuspendConsent>(&json).unwrap(),
            enabled
        );
    }
    use super::*;

    #[test]
    fn suspend_blocker_wire_schema_preserves_legacy_kinds_and_rejects_unknown_fields() {
        let legacy = r#"{"kind":"HiddenTrackedEdits([Scoped { value: \"linked/file\" }])","paths":["linked/file"],"remedy":"preserve work"}"#;
        let blocker: SuspendBlocker = serde_json::from_str(legacy).unwrap();
        assert_eq!(blocker.normalized_kind(), "hidden_tracked_edits");
        assert_eq!(blocker.title(), "Hidden tracked edits");
        assert!(blocker.is_auto_fixable());
        assert_eq!(
            serde_json::from_str::<SuspendBlocker>(&serde_json::to_string(&blocker).unwrap())
                .unwrap(),
            blocker
        );
        let unknown: SuspendBlocker = serde_json::from_str(
            r#"{"kind":"future_custom_blocker","paths":[],"remedy":"fix it"}"#,
        )
        .unwrap();
        assert_eq!(unknown.title(), "future_custom_blocker");
        assert!(!unknown.is_auto_fixable());
        let formatted = format_suspend_blockers(&[
            blocker,
            SuspendBlocker {
                kind: "missing_managed_origin".into(),
                paths: Vec::new(),
                remedy: "set an origin".into(),
            },
        ]);
        assert!(formatted.starts_with("Cannot suspend until these blockers are resolved:\n"));
        assert!(formatted.contains(
            "\n1. Hidden tracked edits (1 item)\n  - linked/file\n  Fix: preserve work\n"
        ));
        assert!(formatted.contains("\n2. Missing Git origin\n  Fix: set an origin\n"));
        assert!(!formatted.contains("(0 "));
        assert!(
            serde_json::from_str::<SuspendBlocker>(
                r#"{"kind":"hidden_tracked_edits","paths":[],"remedy":"","extra":true}"#
            )
            .is_err()
        );
    }
}

#[cfg(test)]
mod unreadable_consent_tests {
    use super::*;

    #[test]
    fn suspend_consent_detects_unreadable_preflight_entries() {
        for identity in ["readable", "unreadable:file"] {
            for kind in 0..3 {
                let mut p = SuspendPreflight::default();
                let path = UntrackedPath {
                    checkout: CheckoutKey::default(),
                    path: "file".into(),
                    bytes: 0,
                    identity: FileIdentity::new(identity.into()),
                };
                match kind {
                    0 => p.untracked.push(path),
                    1 => p.nested_repositories.push(path),
                    _ => p.keep_dir_entries.push(KeepDirEntry {
                        checkout: path.checkout,
                        path: path.path,
                        bytes: path.bytes,
                        identity: path.identity,
                    }),
                }
                assert_eq!(
                    p.has_unreadable_untracked(),
                    identity.starts_with("unreadable:")
                );
                p.raw = true;
                assert!(!p.has_unreadable_untracked());
            }
        }
    }

    // Hard-won: #1765: shown consent cannot authorize an unverifiable identity.
    #[test]
    fn suspend_consent_unreadable_identities_require_any() {
        for identity in ["unreadable:missing", "readable"] {
            let make = || {
                (
                    CheckoutKey::default(),
                    PathBuf::from("file"),
                    FileIdentity::new(identity.into()),
                )
            };
            let (checkout, path, identity_value) = make();
            let a = UntrackedItem::Path {
                checkout,
                path,
                identity: identity_value,
            };
            let (checkout, path, identity_value) = make();
            let b = UntrackedItem::NestedRepository {
                checkout,
                path,
                identity: identity_value,
            };
            let (checkout, path, identity_value) = make();
            let c = UntrackedItem::KeepDirFile {
                checkout,
                path,
                identity: identity_value,
            };
            for item in [a, b, c] {
                assert!(UntrackedConsent::Any.covers(&item));
                assert_eq!(
                    UntrackedConsent::Shown(vec![item.clone()]).covers(&item),
                    identity == "readable"
                );
            }
        }
    }
}
