//! Publishing Mjolnir's own checkpointed sessions into the user's SessionWiki
//! index, and the daemon-side job that keeps that index current.
//!
//! SessionWiki keeps one searchable index of AI coding sessions across every
//! tool a user runs. Mjolnir links it as a library and registers
//! [`MjolnirAdapter`] beside SessionWiki's built-in adapters, so a Mjolnir
//! session is searchable next to a Claude Code or Codex one. The adapter is a
//! "shared store" adapter: the indexer enumerates recorded sessions and asks
//! this adapter to parse transcripts whose stored activity has changed.

mod harness_tools;
pub mod history;
mod indexed_messages;
#[cfg(test)]
mod native_tests;
mod search_history;
mod search_query;
pub mod tags;
mod top_level;
mod transcript_grep;

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::{Duration, Instant};

use agent_client_protocol::v1::schema::ToolCall;
use anyhow::{Context, Result};
use chrono::{DateTime, Utc};

use mj_client::daemon::{
    SessionTextMatch, SessionTextMatchKind, WikiHitBlock, WikiHitTranscript, WikiIndexState,
    WikiRow, WikiSessionInfo, WikiSessionStatus, WikiStatus,
};
use mj_core::archive::CanonicalTranscriptBody;
use mj_core::config::{Config, HarnessKind};
use mj_core::state::{SessionRecord, State, TranscriptBody};
use mj_core::transcript::{
    TerminalOutputRecord, TerminalOutputs, TerminalRecord, ToolCallPresentation,
    materialized_chunks_text, materialized_content_text,
};
use mj_transcript::transcript::{
    materialized_tool_call_presentation, tool_output, tool_output_is_error,
};
use serde_json::{Value, json};
use sessionwiki::adapters::{Adapter, Discovered, Store};
use sessionwiki::model::{Message, Role, Session, ToolEvent, ToolSummary};

use crate::database::load_config_and_state;
use mj_store::managed_archive::managed_checkpoint_archive_name;

/// The tool name every Mjolnir instance publishes under. One name means one
/// search partition; reconciliation is scoped per instance instead (see
/// [`Adapter::reconcile_scope`]).
const TOOL: &str = "mjolnir";
#[cfg(test)]
const CONVERSATION_ROLES: &[Role] = &[Role::User, Role::Assistant];

/// The low token slot identifies the `Session` projection format. Raising it
/// makes rows indexed by older parse rules stale exactly once.
const SESSION_PARSE_FORMAT_VERSION: i64 = 3;
const CHANGE_TOKEN_SLOT_BITS: u32 = 10;

fn session_change_token(token: i64) -> i64 {
    token
        .saturating_mul(1_i64 << (CHANGE_TOKEN_SLOT_BITS * 2))
        .saturating_add(
            i64::from(mj_transcript::summary::SUMMARY_VERSION)
                .saturating_mul(1_i64 << CHANGE_TOKEN_SLOT_BITS),
        )
        .saturating_add(SESSION_PARSE_FORMAT_VERSION)
}

/// One checkpoint archive on disk, reduced to what indexing needs.
struct ArchiveFile {
    path: PathBuf,
    frontier: u64,
    /// Modification time in epoch seconds, SessionWiki's change token.
    token: i64,
}

/// What indexing needs from controller state: which sessions exist, which of
/// them are sub-agent children, and which have a stored conversation.
#[derive(Default)]
struct Sessions {
    records: mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
    ownership: top_level::Snapshot,
    /// Effective agent working directory derived through `State::checkout`.
    /// Errors are retained so a malformed bundle cannot silently index with
    /// an empty project.
    project_directories: BTreeMap<String, std::result::Result<Option<PathBuf>, String>>,
    /// Session id to change token, for sessions indexed from the projection.
    live: BTreeMap<String, i64>,
    activity_error: bool,
}

impl Sessions {
    fn of(state: &State, config: Option<&Config>) -> Self {
        let activity = live_tokens(state);
        let activity_error = activity.is_err();
        let live = activity.unwrap_or_else(|error| {
            tracing::warn!(%error, "could not read session activity for SessionWiki");
            BTreeMap::new()
        });
        let logged = crate::database::session_native_conversations().unwrap_or_else(|error| {
            tracing::warn!(%error, "could not read the native conversation log for SessionWiki");
            crate::database::NativeConversations::new()
        });
        Self {
            records: state.sessions.clone(),
            ownership: top_level::Snapshot::from_state(state, &logged),
            project_directories: project_directories_of(state, config),
            live,
            activity_error,
        }
    }
}

fn project_directories_of(
    state: &State,
    config: Option<&Config>,
) -> BTreeMap<String, std::result::Result<Option<PathBuf>, String>> {
    state
        .sessions
        .iter()
        .map(|(session_id, record)| {
            (
                session_id.clone(),
                indexed_project_directory(state, config, session_id, record)
                    .map_err(|error| format!("{error:#}")),
            )
        })
        .collect()
}

/// The project path SessionWiki should search for this session: the attached
/// or managed raw checkout, or the primary repository in a managed workspace.
pub fn indexed_project_directory(
    state: &State,
    config: Option<&Config>,
    session_id: &str,
    record: &SessionRecord,
) -> Result<Option<PathBuf>> {
    match state.checkout(session_id)?.effective() {
        mj_core::state::Checkout::Attached { path } => Ok(Some(path.to_path_buf())),
        mj_core::state::Checkout::ManagedWorktree {
            project_directory, ..
        } => Ok(project_directory.map(std::borrow::Cow::into_owned)),
        mj_core::state::Checkout::ManagedWorkspace => {
            let Some(config) = config else {
                return Ok(None);
            };
            let Some(bundle) = record.project_bundle(config) else {
                return Ok(None);
            };
            let primary = bundle
                .repositories
                .iter()
                .find(|repository| repository.id == bundle.primary_repo)
                .with_context(|| {
                    format!(
                        "session bundle has no primary repository {:?}",
                        bundle.primary_repo
                    )
                })?;
            let workspace_root = match record.target.as_ref() {
                Some(locator) => {
                    let backend = crate::targets::backend_locator(locator, record, config)
                        .context("resolve the session target for SessionWiki")?;
                    crate::targets::workspace_root(
                        &backend,
                        record.container_workspace.as_deref(),
                        &record.id,
                    )
                }
                None => mj_core::targets::container_workspace_root(
                    record.container_workspace.as_deref(),
                ),
            };
            Ok(Some(PathBuf::from(
                crate::targets::agent_working_directory_at(&workspace_root, &primary.destination),
            )))
        }
        mj_core::state::Checkout::Borrowed { .. } => {
            unreachable!("State::checkout resolves borrowed sessions")
        }
    }
}

/// Change tokens for sessions with stored transcripts, including stopped sessions.
/// The activity query reads only session headers and indexed existence checks.
fn live_tokens(state: &State) -> Result<BTreeMap<String, i64>> {
    let activity = crate::database::load_transcribed_session_activity()?;
    Ok(state
        .sessions
        .keys()
        .filter_map(|session_id| {
            let watermark = activity.get(session_id)?;
            Some((session_id.clone(), watermark.unwrap_or_default() / 1000))
        })
        .collect())
}

/// Mjolnir's sessions, as SessionWiki sees them.
pub struct MjolnirAdapter {
    sessions_dir: PathBuf,
    sessions: std::sync::Mutex<Sessions>,
    /// Re-read controller state when the indexer reaches this adapter.
    reload: bool,
    #[cfg(test)]
    database_path: Option<PathBuf>,
}

impl MjolnirAdapter {
    /// A fixed view of the given state, which is what a caller with a state in
    /// hand wants.
    pub fn from_state(state: &State) -> Self {
        Self {
            sessions_dir: mj_core::config::DataLayout::current().sessions_dir(),
            sessions: std::sync::Mutex::new(Sessions::of(state, None)),
            reload: false,
            #[cfg(test)]
            database_path: None,
        }
    }

    /// A fixed view that can resolve bundle-backed session directories from
    /// the configuration snapshot paired with the state.
    pub fn from_state_with_config(state: &State, config: &Config) -> Self {
        Self {
            sessions_dir: mj_core::config::DataLayout::current().sessions_dir(),
            sessions: std::sync::Mutex::new(Sessions::of(state, Some(config))),
            reload: false,
            #[cfg(test)]
            database_path: None,
        }
    }

    /// The same, but re-reading controller state when the indexer reaches this
    /// adapter.
    ///
    /// One sync pass walks every other tool's store first, which can take
    /// minutes on a large corpus. Without the reload, sessions that closed
    /// during that walk would be indexed with no record: no project, no start
    /// time, and the title guessed from the first prompt. Their checkpoints do
    /// not change afterwards, so nothing would ever correct them.
    pub fn reloading(state: &State) -> Self {
        Self {
            reload: true,
            ..Self::from_state(state)
        }
    }

    /// Mjolnir's own metadata for every session this adapter knows about, to
    /// be stored in the index beside the transcripts.
    ///
    /// Read from the adapter's own snapshot rather than from the controller
    /// state the sync loaded, because [`MjolnirAdapter::reloading`] replaces
    /// that snapshot when the indexer reaches this adapter. A session that
    /// closed during a long first pass is indexed from the reloaded state, so
    /// its metadata has to come from the same state that produced its row.
    pub fn indexed_tags(&self) -> BTreeMap<String, tags::MjTags> {
        let sessions = self
            .sessions
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        sessions
            .records
            .iter()
            .filter(|(id, _)| !sessions.ownership.owns_session(id))
            .map(|(session_id, record)| {
                (
                    session_id.clone(),
                    tags::MjTags {
                        target: Some(record.target_template_id.clone()).filter(|id| !id.is_empty()),
                        profile: Some(record.last_profile.clone()).filter(|id| !id.is_empty()),
                        harness: Some(record.harness_kind.id().to_owned()),
                    },
                )
            })
            .collect()
    }

    fn reload(&self) {
        if !self.reload {
            return;
        }
        match load_config_and_state() {
            Ok((config, state)) => {
                *self
                    .sessions
                    .lock()
                    .unwrap_or_else(std::sync::PoisonError::into_inner) =
                    Sessions::of(&state, Some(&config))
            }
            Err(error) => {
                tracing::warn!(%error, "could not refresh session records for SessionWiki")
            }
        }
    }

    /// The conversation of a stopped session, read from its newest checkpoint,
    /// with the title the checkpoint recorded.
    fn checkpointed_transcript(&self, session_id: &str) -> Result<IndexedTranscript> {
        let (newest, _) = self.newest_archives();
        let archive = newest
            .get(session_id)
            .with_context(|| format!("no checkpoint archive for session {session_id}"))?;
        let snapshot = mj_checkpoint::archive::verify_archive_streaming(&archive.path)
            .with_context(|| format!("read checkpoint {}", archive.path.display()))?
            .canonical_session;
        let mut index = TranscriptIndex::default();
        for item in &snapshot.transcript {
            index.observe_boundary(&item.stable_id, item.position);
            let text = match &item.body {
                CanonicalTranscriptBody::User { content } => user_message(content),
                CanonicalTranscriptBody::Agent { chunks, .. } => agent_message(chunks),
                CanonicalTranscriptBody::Message { event } => {
                    (Role::Tool, mj_core::mailbox::render_mailbox_event(event))
                }
                CanonicalTranscriptBody::Tool {
                    call,
                    presentation,
                    terminal_outputs,
                    terminal_refs,
                } => {
                    index.tool(
                        &item.stable_id,
                        item.position,
                        item.created_at_ms,
                        call,
                        presentation.as_ref(),
                        (terminal_outputs, terminal_refs),
                    );
                    continue;
                }
                CanonicalTranscriptBody::TerminalOutput { record, .. } => {
                    index.terminals.standalone(record);
                    continue;
                }
                // The transcript body is the reader's own text for these
                // events; reuse the flatteners every other surface uses.
                CanonicalTranscriptBody::Plan { .. }
                | CanonicalTranscriptBody::PlanProposal { .. }
                | CanonicalTranscriptBody::Thought { .. }
                | CanonicalTranscriptBody::System { .. } => {
                    let materialized =
                        mj_transcript::projection::materialized_transcript_item_from_canonical(
                            item,
                        );
                    (
                        if matches!(&item.body, CanonicalTranscriptBody::System { .. }) {
                            // Failure and recovery notices are not dialogue.
                            Role::Tool
                        } else {
                            Role::Assistant
                        },
                        mj_transcript::transcript::transcript_item_text(&materialized),
                    )
                }
            };
            index.plain(item.position, item.created_at_ms, text);
        }
        Ok(
            index.finish(snapshot.session.session_title, |records, call| {
                let terminals: Vec<_> = records.iter().map(TerminalOutputRecord::from).collect();
                fill_tool_output(call, &terminals)
            }),
        )
    }

    /// The conversation of a session, read from the daemon's own projection. It is the same conversation the checkpoint
    /// would hold, minus whatever has not happened yet.
    fn projected_transcript(&self, session_id: &str) -> Result<IndexedTranscript> {
        #[cfg(test)]
        let projection = match &self.database_path {
            Some(path) => crate::database::load_materialized_session_from(path, session_id),
            None => crate::database::load_materialized_session(session_id),
        };
        #[cfg(not(test))]
        let projection = crate::database::load_materialized_session(session_id);
        let projection = projection
            .with_context(|| format!("read the stored transcript of session {session_id}"))?
            .with_context(|| format!("no stored transcript for session {session_id}"))?;
        Ok(projected_transcript(&projection))
    }

    /// The stable key for one session: its checkpoint directory and id. The
    /// directory is per instance, which is what scopes reconciliation.
    fn key_for(&self, session_id: &str) -> String {
        format!("{}/{session_id}", self.sessions_dir.display())
    }

    /// The newest checkpoint of every session in the directory, by session id.
    ///
    /// `had_error` is true when the directory exists but could not be read in
    /// full; the indexer then skips deletion reconciliation rather than
    /// archiving every Mjolnir session off a partial listing.
    fn newest_archives(&self) -> (BTreeMap<String, ArchiveFile>, bool) {
        let mut newest: BTreeMap<String, ArchiveFile> = BTreeMap::new();
        let mut had_error = false;
        let entries = match std::fs::read_dir(&self.sessions_dir) {
            Ok(entries) => entries,
            Err(error) => {
                if self.sessions_dir.exists() {
                    tracing::debug!(
                        directory = %self.sessions_dir.display(),
                        %error,
                        "could not list the checkpoint directory for SessionWiki"
                    );
                    had_error = true;
                }
                return (newest, had_error);
            }
        };
        for entry in entries {
            let Ok(entry) = entry else {
                had_error = true;
                continue;
            };
            let Some((session_id, frontier)) = checkpoint_archive_session(&entry.file_name())
            else {
                continue;
            };
            let token = entry
                .metadata()
                .ok()
                .and_then(|metadata| metadata.modified().ok())
                .and_then(|modified| modified.duration_since(std::time::UNIX_EPOCH).ok())
                .map(|age| age.as_secs() as i64)
                .unwrap_or(0);
            let candidate = ArchiveFile {
                path: entry.path(),
                frontier,
                token,
            };
            match newest.get(&session_id) {
                Some(existing) if existing.frontier >= candidate.frontier => {}
                _ => {
                    newest.insert(session_id, candidate);
                }
            }
        }
        (newest, had_error)
    }
}

struct IndexedTranscript {
    messages: Vec<Message>,
    title: Option<String>,
}

/// The session a checkpoint file name belongs to, with its generation.
///
/// Managed checkpoints carry a frontier and a nonce; an imported archive is
/// named for its session alone and counts as generation zero.
fn checkpoint_archive_session(name: &std::ffi::OsStr) -> Option<(String, u64)> {
    if let Some(parsed) = managed_checkpoint_archive_name(name) {
        return Some((parsed.session_id, parsed.frontier));
    }
    let stem = name
        .to_str()
        .and_then(|name| name.strip_suffix(".hel.zip"))?;
    mj_core::config::validate_id("session", stem)
        .is_ok()
        .then(|| (stem.to_owned(), 0))
}

/// The newest full checkpoint for one session, if Mjolnir still has one.
/// Observe uses this after SessionWiki discovers a session whose operational
/// record has been removed but whose canonical archive has not.
pub fn newest_checkpoint_archive(session_id: &str) -> Result<Option<PathBuf>> {
    let directory = mj_core::config::DataLayout::current().sessions_dir();
    let entries = match std::fs::read_dir(&directory) {
        Ok(entries) => entries,
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(error) => {
            return Err(error)
                .with_context(|| format!("list checkpoint directory {}", directory.display()));
        }
    };
    let mut newest: Option<(u64, PathBuf)> = None;
    for entry in entries {
        let entry = entry.context("read a checkpoint directory entry")?;
        if !entry
            .file_type()
            .context("read a checkpoint entry type")?
            .is_file()
        {
            continue;
        }
        let Some((found, frontier)) = checkpoint_archive_session(&entry.file_name()) else {
            continue;
        };
        if found == session_id
            && newest
                .as_ref()
                .is_none_or(|(current, _)| frontier > *current)
        {
            newest = Some((frontier, entry.path()));
        }
    }
    Ok(newest.map(|(_, path)| path))
}

/// A running session's conversation and evidence, as SessionWiki stores them.
fn projected_transcript(projection: &mj_core::state::MaterializedSession) -> IndexedTranscript {
    let mut index = TranscriptIndex::default();
    for item in &projection.transcript {
        index.observe_boundary(&item.stable_id, item.position);
        let text = match &item.body {
            TranscriptBody::User { content } => user_message(content),
            TranscriptBody::Agent { chunks, .. } => agent_message(chunks),
            TranscriptBody::Message { event } => {
                (Role::Tool, mj_core::mailbox::render_mailbox_event(event))
            }
            TranscriptBody::Tool {
                call,
                presentation,
                terminal_outputs,
                terminal_refs,
            } => {
                index.tool(
                    &item.stable_id,
                    item.position,
                    item.created_at_ms,
                    &call.value(),
                    presentation.as_deref(),
                    (terminal_outputs, terminal_refs),
                );
                continue;
            }
            TranscriptBody::TerminalOutput { record, .. } => {
                index.terminals.standalone(record);
                continue;
            }
            TranscriptBody::Plan { .. }
            | TranscriptBody::PlanProposal { .. }
            | TranscriptBody::Thought { .. } => (
                Role::Assistant,
                mj_transcript::transcript::transcript_item_text(item),
            ),
            TranscriptBody::System { .. } => (
                // Failure and recovery notices are not dialogue.
                Role::Tool,
                mj_transcript::transcript::transcript_item_text(item),
            ),
        };
        index.plain(item.position, item.created_at_ms, text);
    }
    index.finish(projection.session_title.clone(), |records, call| {
        fill_tool_output(call, records)
    })
}

fn user_message(content: &[Value]) -> (Role, String) {
    (
        Role::User,
        mj_transcript::summary::user_text(materialized_content_text(content)),
    )
}

fn agent_message(chunks: &[Value]) -> (Role, String) {
    (Role::Assistant, materialized_chunks_text(chunks))
}

/// Visit each item once. Legacy tools with terminal links are resolved after
/// visiting the last item because standalone close-time output can follow
/// the call it belongs to. Modern summaries are complete at the tool row.
struct TranscriptIndex<'a, R> {
    messages: Vec<(u64, Message)>,
    context_start: u64,
    terminals: TerminalOutputs<'a, R>,
    legacy_tools: Vec<(usize, &'a str, ToolCall)>,
}

impl<R: TerminalRecord> Default for TranscriptIndex<'_, R> {
    fn default() -> Self {
        Self {
            messages: Vec::new(),
            context_start: 0,
            terminals: TerminalOutputs::default(),
            legacy_tools: Vec::new(),
        }
    }
}

impl<'a, R: TerminalRecord> TranscriptIndex<'a, R> {
    fn observe_boundary(&mut self, stable_id: &str, position: u64) {
        if mj_core::archive::is_context_boundary(stable_id) {
            self.context_start = self.context_start.max(position);
        }
    }

    fn plain(&mut self, position: u64, created_at_ms: i64, (role, text): (Role, String)) {
        if let Some(message) = message(role, text, created_at_ms) {
            self.messages.push((position, message));
        }
    }

    fn tool(
        &mut self,
        stable_id: &'a str,
        position: u64,
        created_at_ms: i64,
        value: &Value,
        presentation: Option<&ToolCallPresentation>,
        (terminal_outputs, terminal_refs): (&'a [R], &'a [String]),
    ) {
        let title = value
            .get("title")
            .and_then(Value::as_str)
            .filter(|title| !title.trim().is_empty());
        let status = value.get("status").and_then(Value::as_str);
        let settled = matches!(status, Some("completed" | "failed"));
        let compact = presentation.and_then(|p| {
            Some((
                p.output_line_count?,
                p.output_is_error?,
                &p.first_error_line,
            ))
        });
        let call = if title.is_none() || (settled && compact.is_none()) {
            serde_json::from_value::<ToolCall>(value.clone()).ok()
        } else {
            None
        };
        let description = title.map(str::to_owned).unwrap_or_else(|| {
            let summary = call.as_ref().map_or_else(
                || "[invalid tool call]".to_owned(),
                |call| materialized_tool_call_presentation(presentation, call).summary,
            );
            mj_core::activity::verdict::tool_title(&summary)
        });
        let mut summary = ToolSummary {
            name: value
                .get("kind")
                .and_then(Value::as_str)
                .unwrap_or("other")
                .to_owned(),
            args: json!({ "description": description }),
            output: None,
            lines: None,
            is_error: None,
        };
        if settled {
            if let Some((lines, is_error, first_error_line)) = compact {
                summary.output = first_error_line.clone();
                summary.lines = Some(lines as usize);
                summary.is_error = Some(is_error);
            } else if let Some(call) = call {
                if terminal_outputs.is_empty() && terminal_refs.is_empty() {
                    set_tool_output(&mut summary, fill_tool_output(&call, &[]));
                } else {
                    self.terminals
                        .tool(stable_id, terminal_outputs, terminal_refs);
                    self.legacy_tools
                        .push((self.messages.len(), stable_id, call));
                }
            } else {
                let outcome =
                    mj_transcript::summary::ToolOutcome::from_raw_output(value.get("rawOutput"));
                set_tool_output(
                    &mut summary,
                    (
                        String::new(),
                        status == Some("failed") || outcome.is_error(),
                    ),
                );
            }
        }
        self.messages.push((
            position,
            Message {
                role: Role::Tool,
                text: sessionwiki::tool_summary::render_summary(&summary),
                ts: DateTime::from_timestamp_millis(created_at_ms),
                tool: Some(ToolEvent::Summary(summary)),
                is_thought: false,
            },
        ));
    }

    fn finish(
        mut self,
        title: Option<String>,
        legacy_output: impl Fn(&[R], &ToolCall) -> (String, bool),
    ) -> IndexedTranscript {
        let in_context = |position| self.context_start == 0 || position > self.context_start;
        for (index, stable_id, call) in self.legacy_tools {
            let (position, message) = &mut self.messages[index];
            if in_context(*position)
                && let Some(ToolEvent::Summary(summary)) = &mut message.tool
            {
                set_tool_output(
                    summary,
                    legacy_output(&self.terminals.for_tool(stable_id), &call),
                );
                message.text = sessionwiki::tool_summary::render_summary(summary);
            }
        }
        IndexedTranscript {
            messages: self
                .messages
                .into_iter()
                .filter_map(|(position, message)| in_context(position).then_some(message))
                .collect(),
            title,
        }
    }
}

fn fill_tool_output(call: &ToolCall, terminals: &[TerminalOutputRecord]) -> (String, bool) {
    (
        tool_output(call, terminals),
        tool_output_is_error(call, terminals),
    )
}

fn set_tool_output(summary: &mut ToolSummary, (output, is_error): (String, bool)) {
    summary.lines = Some(output.lines().count());
    summary.is_error = Some(is_error);
    summary.output = Some(output);
}

/// One indexed message, or nothing when the item carried no text.
fn message(role: Role, text: String, created_at_ms: i64) -> Option<Message> {
    let text = text.trim().to_owned();
    (!text.is_empty()).then(|| Message {
        role,
        text,
        ts: DateTime::from_timestamp_millis(created_at_ms),
        tool: None,
        is_thought: false,
    })
}

fn parse_time(value: &str) -> Option<DateTime<Utc>> {
    DateTime::parse_from_rfc3339(value)
        .ok()
        .map(|time| time.with_timezone(&Utc))
}

impl Adapter for MjolnirAdapter {
    fn name(&self) -> &'static str {
        TOOL
    }

    fn root(&self) -> Option<PathBuf> {
        Some(self.sessions_dir.clone())
    }

    /// Unused: this is a shared-store adapter, so the indexer enumerates
    /// sessions through [`Adapter::store`] instead of walking files.
    fn discover(&self) -> Discovered {
        Discovered {
            files: Vec::new(),
            had_error: false,
        }
    }

    fn parse(&self, _path: &Path) -> Result<Session> {
        anyhow::bail!("Mjolnir sessions are parsed by key, not by file")
    }

    fn store(&self) -> Option<Store> {
        self.reload();
        let (newest, had_error) = self.newest_archives();
        let mut files = Vec::with_capacity(newest.len());
        let mut tokens: BTreeMap<String, i64> = BTreeMap::new();
        let sessions = self
            .sessions
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if sessions.activity_error {
            return Some(Store {
                keys: Vec::new(),
                files: Vec::new(),
                had_error: true,
            });
        }
        for (session_id, archive) in newest {
            if !sessions.records.contains_key(&session_id)
                || sessions.ownership.owns_session(&session_id)
            {
                continue;
            }
            tokens.insert(session_id, archive.token);
            files.push(archive.path);
        }
        // A stored projection is authoritative for both running and stopped
        // sessions; archives remain a source for older records without one.
        tokens.extend(
            sessions
                .live
                .iter()
                .filter(|(id, _)| {
                    sessions.records.contains_key(*id) && !sessions.ownership.owns_session(id)
                })
                .map(|(id, token)| (id.clone(), *token)),
        );
        // A rename changes the record and not the conversation, so the
        // record's own last update is part of the change token. Without it a
        // renamed session would keep its old title in the index for as long as
        // its transcript stood still.
        for (session_id, token) in tokens.iter_mut() {
            let updated = sessions
                .records
                .get(session_id)
                .and_then(|record| parse_time(&record.updated_at))
                .map(|updated| updated.timestamp());
            if let Some(updated) = updated {
                *token = (*token).max(updated);
            }
        }
        let keys = tokens
            .into_iter()
            .map(|(session_id, token)| (self.key_for(&session_id), session_change_token(token)))
            .collect();
        Some(Store {
            keys,
            files,
            had_error: had_error || sessions.activity_error,
        })
    }

    /// Every Mjolnir instance publishes under one tool name, so this instance
    /// speaks only for keys under its own checkpoint directory. Without the
    /// scope, two instances would archive each other's rows on every sync.
    fn reconcile_scope(&self) -> Option<String> {
        Some(format!("{}/", self.sessions_dir.display()))
    }

    fn parse_key(&self, key: &str) -> Result<Session> {
        let session_id = key.rsplit('/').next().unwrap_or_default();
        anyhow::ensure!(!session_id.is_empty(), "no session id in key {key:?}");
        let sessions = self
            .sessions
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        anyhow::ensure!(
            sessions.records.contains_key(session_id),
            "session record is missing"
        );
        anyhow::ensure!(
            !sessions.ownership.owns_session(session_id),
            "sub-agent sessions are not indexed"
        );
        let IndexedTranscript {
            messages,
            title: snapshot_title,
        } = if sessions.live.contains_key(session_id) {
            self.projected_transcript(session_id)?
        } else {
            self.checkpointed_transcript(session_id)?
        };
        let record = sessions.records.get(session_id);
        let project = match sessions.project_directories.get(session_id) {
            Some(Ok(Some(directory))) => directory.display().to_string(),
            Some(Ok(None)) => String::new(),
            Some(Err(error)) => {
                anyhow::bail!("resolve the session project directory: {error}")
            }
            None => record
                .and_then(|record| record.checkout().project_directory())
                .map(|directory| directory.display().to_string())
                .unwrap_or_default(),
        };

        // A manual name, harness title, or first-prompt provisional title, as
        // the session list shows it. Without one the index prefers the
        // transcript's title over the creation title.
        let title = record
            .filter(|record| record.has_given_name())
            .map(|record| record.listed_title().to_owned())
            .or_else(|| snapshot_title.clone())
            .unwrap_or_else(|| {
                messages
                    .iter()
                    .find(|message| message.role == Role::User)
                    .map(|message| message.text.chars().take(80).collect())
                    .unwrap_or_default()
            });

        Ok(Session {
            id: session_id.to_owned(),
            tool: TOOL,
            path: PathBuf::from(key),
            project,
            raw_cwd: None,
            operational_edited_paths: Vec::new(),
            compacted_prefix: false,
            started: record.and_then(|record| parse_time(&record.created_at)),
            ended: record.and_then(|record| parse_time(&record.updated_at)),
            title,
            subagent: sessions.ownership.owns_session(session_id),
            messages,
        })
    }
}

/// The Mjolnir adapter handed to the indexer while the sync keeps its own
/// handle on it.
///
/// The indexer takes `Box<dyn Adapter>` and consumes the list, but the sync has
/// to ask the same adapter for its final session snapshot once the walk is over
/// (see [`MjolnirAdapter::indexed_tags`]). Sharing the adapter is the only way
/// both can hold it.
struct SharedMjolnirAdapter(Arc<MjolnirAdapter>);

impl Adapter for SharedMjolnirAdapter {
    fn native_id(&self, key: &str) -> Option<String> {
        self.0.native_id(key)
    }

    fn name(&self) -> &'static str {
        self.0.name()
    }

    fn root(&self) -> Option<PathBuf> {
        self.0.root()
    }

    fn discover(&self) -> Discovered {
        self.0.discover()
    }

    fn parse(&self, path: &Path) -> Result<Session> {
        self.0.parse(path)
    }

    fn store(&self) -> Option<Store> {
        self.0.store()
    }

    fn parse_key(&self, key: &str) -> Result<Session> {
        self.0.parse_key(key)
    }

    fn modified_at(&self, key: &str) -> Option<DateTime<Utc>> {
        self.0.modified_at(key)
    }

    fn path_key_depth(&self) -> Option<usize> {
        self.0.path_key_depth()
    }

    fn reconcile_scope(&self) -> Option<String> {
        self.0.reconcile_scope()
    }
}

/// The daemon's SessionWiki sync job.
///
/// Triggers coalesce: a request while a sync is running marks a rerun instead
/// of queueing a second one, so a burst of closing sessions costs one extra
/// pass. Syncs are single-flight because SessionWiki holds a write transaction
/// per adapter batch, and two writers only produce a busy error.
#[derive(Clone)]
pub struct WikiIndexer {
    inner: Arc<Indexer>,
}

/// The complete externally observable generation state.
pub type WikiSyncState = mj_client::daemon::WikiSyncStatus;

struct Indexer {
    state: std::sync::Mutex<SyncState>,
    updates: tokio::sync::watch::Sender<WikiSyncState>,
    notify: tokio::sync::Notify,
    native_scan_cache: crate::import::NativeScanCache,
    completed: tokio::sync::watch::Sender<u64>,
}

struct SyncState {
    view: WikiSyncState,
    full_requested: bool,
    last_success: Option<i64>,
    counts: BTreeMap<(String, usize), usize>,
}

impl SyncState {
    fn finish_pass(
        &mut self,
        generation: u64,
        full: bool,
        started_epoch: i64,
        result: &Result<()>,
    ) -> mj_client::daemon::WikiSyncOutcome {
        let outcome = match result {
            Ok(()) => {
                self.last_success = Some(started_epoch);
                self.view.successful = generation;
                mj_client::daemon::WikiSyncOutcome::Succeeded
            }
            Err(error) => {
                // Preserve the demand, without requesting any retry. A queued
                // or later explicit request must cover the failed full pass.
                self.full_requested |= full;
                mj_client::daemon::WikiSyncOutcome::Failed(format!("{error:#}"))
            }
        };
        self.view.finished = generation;
        self.view.outcome = Some(outcome.clone());
        self.view.running = None;
        outcome
    }
}

impl Default for Indexer {
    fn default() -> Self {
        let view = WikiSyncState {
            epoch: mj_core::state::new_session_id().expect("generate SessionWiki indexer epoch"),
            ..Default::default()
        };
        Self {
            updates: tokio::sync::watch::channel(view.clone()).0,
            state: std::sync::Mutex::new(SyncState {
                view,
                full_requested: false,
                last_success: None,
                counts: BTreeMap::new(),
            }),
            notify: tokio::sync::Notify::new(),
            native_scan_cache: crate::import::NativeScanCache::default(),
            completed: tokio::sync::watch::channel(0).0,
        }
    }
}

impl WikiIndexer {
    pub fn spawn() -> Self {
        let inner = Arc::new(Indexer {
            native_scan_cache: crate::import::NativeScanCache::shared(),
            ..Indexer::default()
        });
        if let Ok(handle) = tokio::runtime::Handle::try_current() {
            let worker = Arc::clone(&inner);
            handle.spawn(async move { worker.run().await });
        }
        Self { inner }
    }

    /// Request the next pass. Requests during a pass coalesce into its successor.
    pub fn request_sync(&self, full: bool) -> u64 {
        let mut state = self.inner.lock();
        let target = self.inner.request(&mut state, full);
        self.inner.notify.notify_one();
        target
    }

    #[doc(hidden)]
    pub fn inert() -> Self {
        Self {
            inner: Arc::new(Indexer::default()),
        }
    }

    #[cfg(test)]
    pub fn sync_requested(&self) -> bool {
        let state = self.inner.lock();
        state.view.requested > state.view.started
    }

    pub fn state(&self) -> WikiSyncState {
        self.inner.lock().view.clone()
    }

    pub fn watch(&self) -> tokio::sync::watch::Receiver<WikiSyncState> {
        self.inner.updates.subscribe()
    }

    /// Wait for the next publication, or answer immediately for another epoch.
    pub async fn watch_after(&self, epoch: String, after: u64) -> Result<WikiSyncState> {
        let mut changes = self.watch();
        loop {
            let state = changes.borrow_and_update().clone();
            if state.epoch != epoch || state.version > after {
                return Ok(state);
            }
            changes
                .changed()
                .await
                .context("SessionWiki indexer stopped")?;
        }
    }

    /// A later successful pass also covers everything this request needed.
    pub async fn sync_now(&self, full: bool) -> Result<()> {
        let mut changes = self.watch();
        let target = self.request_sync(full);
        loop {
            let state = changes.borrow_and_update().clone();
            if state.finished >= target {
                if state.successful >= target {
                    return Ok(());
                }
                match state.outcome {
                    Some(mj_client::daemon::WikiSyncOutcome::Failed(error)) => anyhow::bail!(error),
                    _ => anyhow::bail!(
                        "SessionWiki generation {} finished without covering target {target}",
                        state.finished
                    ),
                }
            }
            changes
                .changed()
                .await
                .context("SessionWiki indexer stopped")?;
        }
    }

    pub fn status(&self) -> WikiStatus {
        WikiStatus {
            state: index_state(),
        }
    }

    pub fn changes(&self) -> tokio::sync::watch::Receiver<u64> {
        self.inner.completed.subscribe()
    }
}

impl Indexer {
    fn lock(&self) -> std::sync::MutexGuard<'_, SyncState> {
        self.state
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
    }

    /// All publications happen under the owner's lock, preserving transition order.
    fn publish(&self, state: &mut SyncState) {
        state.view.version += 1;
        self.updates.send_replace(state.view.clone());
    }

    fn request(&self, state: &mut SyncState, full: bool) -> u64 {
        let target = state.view.started + 1;
        if state.view.requested < target || (full && !state.full_requested) {
            state.view.requested = target;
            state.full_requested |= full;
            self.publish(state);
        }
        target
    }

    fn start_next_pass(&self) -> Option<(u64, bool, Option<i64>)> {
        let mut state = self.lock();
        if state.view.requested <= state.view.started {
            return None;
        }
        state.view.started += 1;
        state.counts.clear();
        state.view.running = Some(Default::default());
        let full = std::mem::take(&mut state.full_requested);
        let since = if full {
            None
        } else {
            state.last_success.map(|at| at - 60)
        };
        self.publish(&mut state);
        Some((state.view.started, full, since))
    }

    async fn run(self: Arc<Self>) {
        loop {
            self.notify.notified().await;
            while let Some((generation, full, since)) = self.start_next_pass() {
                let started = Instant::now();
                let started_epoch = Utc::now().timestamp();
                tracing::info!(generation, full, ?since, "SessionWiki sync started");
                let cache = self.native_scan_cache.clone();
                let owner = Arc::clone(&self);
                let result = run_abandonable(move || sync_blocking(since, &cache, &owner)).await;
                let mut state = self.lock();
                let outcome = state.finish_pass(generation, full, started_epoch, &result);
                if let mj_client::daemon::WikiSyncOutcome::Failed(error) = &outcome {
                    tracing::warn!(generation, %error, "SessionWiki sync failed");
                }
                let mjolnir_sessions: usize = state
                    .counts
                    .iter()
                    .filter(|((phase, _), _)| phase == "Mjolnir")
                    .map(|(_, done)| done)
                    .sum();
                let native_sessions: usize = state
                    .counts
                    .iter()
                    .filter(|((phase, _), _)| phase == "Native")
                    .map(|(_, done)| done)
                    .sum();
                tracing::info!(
                    generation,
                    duration_ms = started.elapsed().as_millis(),
                    mjolnir_sessions,
                    native_sessions,
                    ?outcome,
                    "SessionWiki sync finished"
                );
                self.publish(&mut state);
                self.completed.send_replace(generation);
            }
        }
    }

    fn progress(&self, phase: &str, progress: &sessionwiki::index::SyncProgress<'_>) {
        let next = mj_client::daemon::WikiSyncProgress {
            phase: phase.into(),
            tool: progress.tool.into(),
            adapter: progress.adapter,
            adapters: progress.adapters,
            done: progress.done,
            total: progress.total,
        };
        let mut state = self.lock();
        state
            .counts
            .insert((phase.into(), progress.adapter), progress.done);
        let visible = |p: &mj_client::daemon::WikiSyncProgress| {
            (
                p.phase.clone(),
                p.tool.clone(),
                p.adapter,
                p.adapters,
                p.total
                    .map(|total| p.done.saturating_mul(100).checked_div(total).unwrap_or(100)),
            )
        };
        if state.view.running.as_ref().map(visible) != Some(visible(&next)) {
            state.view.running = Some(next);
            self.publish(&mut state);
        }
    }
}

/// Run one sync pass on a thread of its own, outside daemon upgrade admission
/// and outside the runtime's blocking pool.
///
/// A pass walks every native session store and can take minutes. It is safe to
/// stop at any point: SessionWiki writes its index in SQLite transactions,
/// which roll back when the process exits, and every daemon syncs again when
/// it starts. So a daemon handoff must not wait for it. Holding admission made
/// the handoff wait for the whole pass, and the daemon process waits for its
/// blocking pool when it exits, so a pass there would hold up the exit
/// instead. On this thread the exiting process abandons the pass.
async fn run_abandonable<T: Send + 'static>(
    pass: impl FnOnce() -> Result<T> + Send + 'static,
) -> Result<T> {
    let (sender, receiver) = tokio::sync::oneshot::channel();
    std::thread::Builder::new()
        .name("sessionwiki-sync".to_owned())
        .spawn(move || {
            // The receiver is gone only when the caller was dropped; the
            // pass has nobody left to report to.
            let _ = sender.send(pass());
        })
        .context("start the SessionWiki sync thread")?;
    receiver
        .await
        .context("the SessionWiki sync thread stopped without an answer")?
}

/// Open the index for writing, with tool output kept as summaries.
///
/// Mjolnir keeps only SessionWiki's one-line tool summaries: full output
/// would greatly enlarge an index that holds every session on the machine and
/// is shared with the `sessionwiki` command. The mode is set
/// on every open rather than once, so an index whose setting is absent stays
/// on summaries if SessionWiki's default changes. Setting the mode starts its
/// own transaction, so it must run before any sync does.
///
/// Opening an index an older SessionWiki built rebuilds its cache. That is
/// said out loud: it costs a full pass, and an older `sessionwiki` command
/// still in use rebuilds it back the next time it runs.
fn open_for_sync() -> Result<rusqlite::Connection> {
    if let IndexVersion::Older(found) = index_version() {
        tracing::warn!(
            found,
            expected = sessionwiki::index::SCHEMA_VERSION,
            "an older SessionWiki wrote the session index; rebuilding it at this build's schema. \
             If a sessionwiki command did this, install the version the Mjolnir docs name \
             so the two stop rebuilding each other"
        );
    }
    let connection = sessionwiki::index::open().context("open the SessionWiki index")?;
    sessionwiki::index::set_tool_output_mode(
        &connection,
        sessionwiki::index::ToolOutputMode::Summary,
    )
    .context("keep tool output as summaries in the SessionWiki index")?;
    Ok(connection)
}

/// One synchronous sync pass. Refuses writes when this process must not touch
/// the index, so a refused run never records a success it did not have.
fn sync_blocking(
    since: Option<i64>,
    cache: &crate::import::NativeScanCache,
    owner: &Indexer,
) -> Result<()> {
    if let Some(reason) = index_write_refusal() {
        anyhow::bail!("{reason}");
    }
    // Isolated tests park a pass here to stand for one that takes minutes.
    mj_core::test_hooks::reach_test_hook("sessionwiki_sync_pass")?;
    let (config, state) =
        load_config_and_state().context("load controller state for the SessionWiki sync")?;
    // Mjolnir's own sessions go first: a cold index walks every other tool's
    // store for many minutes, and a just-closed session should not wait on it.
    // Cleanup and enumeration use one ownership snapshot. Native discovery
    // happens afterwards, so it cannot make this snapshot stale before use.
    let mjolnir = Arc::new(MjolnirAdapter::from_state_with_config(&state, &config));
    let owned: Vec<Box<dyn Adapter>> = vec![Box::new(SharedMjolnirAdapter(Arc::clone(&mjolnir)))];
    let ownership = mjolnir
        .sessions
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner)
        .ownership
        .clone();
    let mut connection = open_for_sync()?;
    migrate_tokenizer(&connection)?;
    // An incremental pass skips sessions older than `since` that the cache
    // does not hold, so it is only sound on the cache the last full pass
    // filled. Opening may itself have rebuilt the cache, and so may another
    // program at any time; the stamp read here, after opening, is what
    // decides.
    let marker = full_pass_marker();
    let generation = IndexStamp::of(&connection).context("read the SessionWiki index header")?;
    let since = since.filter(|_| full_pass_holds(&marker, generation));
    top_level::prune(&mut connection, &BTreeSet::new(), &ownership)?;
    sessionwiki::index::sync_with_progress(&mut connection, &owned, since, &mut |p| {
        owner.progress("Mjolnir", p)
    })
    .context("sync Mjolnir sessions into SessionWiki")?;
    let adapters = native_adapters(&config);
    owner.progress(
        "Native",
        &sessionwiki::index::SyncProgress {
            tool: "native sessions",
            adapter: 0,
            adapters: adapters.len(),
            done: 0,
            total: None,
        },
    );
    let (native, excluded) = top_level::prepare(adapters, cache);
    top_level::prune(&mut connection, &excluded, &ownership)?;
    sessionwiki::index::sync_with_progress(&mut connection, &native, since, &mut |p| {
        owner.progress("Native", p)
    })
    .context("sync native sessions into SessionWiki")?;
    top_level::prune(&mut connection, &excluded, &ownership)?;
    write_session_tags(&mut connection, &mjolnir.indexed_tags())
        .context("store Mjolnir's session metadata in the SessionWiki index")?;
    // A full pass has walked every store, so the index is complete enough for
    // a search to be trusted. The marker is what a later daemon reads instead
    // of walking the corpus again to find out. A cache rebuilt during the pass
    // lost what the pass wrote before the rebuild, so it is not recorded.
    if since.is_none()
        && IndexStamp::of(&connection).context("read the SessionWiki index header")? == generation
    {
        record_full_pass(&marker, generation);
    }
    Ok(())
}

/// Store each session's target, profile and harness in the index, in one
/// transaction.
///
/// Every session is written on every sync rather than only the changed ones:
/// the write is a delete and three inserts, which is nothing beside the
/// transcript indexing in the same pass, and it is what makes a Move or a
/// profile switch show up without tracking which records changed. It is also
/// what gives sessions indexed before this existed their metadata, with no
/// migration and no re-index.
fn write_session_tags(
    connection: &mut rusqlite::Connection,
    session_tags: &BTreeMap<String, tags::MjTags>,
) -> Result<()> {
    if session_tags.is_empty() {
        return Ok(());
    }
    let transaction = connection
        .transaction()
        .context("open a transaction for the session metadata")?;
    for (session_id, session) in session_tags {
        if session.is_empty() {
            continue;
        }
        tags::write(&transaction, session_id, session)?;
    }
    transaction
        .commit()
        .context("commit the session metadata")?;
    Ok(())
}

/// The non-Mjolnir adapters this install indexes.
///
/// Mjolnir's configured harness profiles decide which harness homes are
/// indexed, not the stock `~/.codex` and `~/.claude` locations. A user who
/// runs several profile homes expects every session Mjolnir can start to be
/// searchable, and a home no profile names is not Mjolnir's to walk. So the
/// stock adapters are replaced with one adapter per enabled profile home,
/// except OpenCode, which still uses its stock SQLite adapter. Adapters for
/// unsupported harnesses (aider, gemini, cline, ...) are dropped, so they can
/// neither trigger a home-directory walk nor add unrelated search results.
///
/// Kimi Code, Grok Build, Muse, DSH and Antigravity CLI use SessionWiki's public adapters
/// directly, one per enabled profile home.
///
/// Each per-home adapter reports a reconcile scope covering only its own root,
/// so a sync of one install never archives the rows of another.
fn native_adapters(config: &mj_core::config::Config) -> Vec<Box<dyn Adapter>> {
    // Two profiles may share one home, and two harnesses may share one home
    // path without sharing sessions. Both Muse adapters read the same native
    // session root, so they share one identity.
    let mut seen: BTreeSet<(HarnessKind, &Path)> = BTreeSet::new();
    let mut adapters: Vec<Box<dyn Adapter>> = Vec::new();
    for (_, profile) in config.enabled_profiles() {
        // A second adapter for the same home would only walk it twice.
        let identity = if profile.kind.is_muse() {
            HarnessKind::Muse
        } else {
            profile.kind
        };
        if !seen.insert((identity, profile.home.as_path())) {
            continue;
        }
        let home = profile.home.clone();
        match profile.kind {
            // Codex moves an archived thread's rollout to `archived_sessions`,
            // and may keep a thread only in its history database after the
            // rollout is gone. Each place needs its own adapter.
            HarnessKind::Codex => {
                adapters.push(Box::new(sessionwiki::adapters::Codex::in_home(
                    home.clone(),
                )));
                adapters.push(Box::new(sessionwiki::adapters::Codex::archived_in(
                    home.clone(),
                )));
                adapters.push(Box::new(sessionwiki::adapters::CodexHistory::in_home(home)));
            }
            HarnessKind::Claude => {
                adapters.push(Box::new(sessionwiki::adapters::ClaudeCode::in_home(home)));
            }
            HarnessKind::Kimi => {
                adapters.push(Box::new(sessionwiki::adapters::KimiCode::in_home(home)));
            }
            // Earlier mj Grok/Muse keys used the configured home spelling,
            // including symlinks. Keep those IDs and reconciliation scopes.
            HarnessKind::Grok => {
                adapters.push(Box::new(
                    sessionwiki::adapters::GrokBuild::in_home(home).keep_configured_paths(),
                ));
            }
            HarnessKind::Muse | HarnessKind::MuseNative => {
                // Share the import root, including native Windows separators.
                adapters.push(Box::new(
                    sessionwiki::adapters::Muse::in_sessions_root(
                        mj_checkpoint::native::muse_sessions_root(&home)
                            .expect("Muse always has a nested data directory"),
                    )
                    .keep_configured_paths(),
                ));
            }
            HarnessKind::Dsh => {
                adapters.push(Box::new(sessionwiki::adapters::Dsh::in_home(home)));
            }
            HarnessKind::OpenCode | HarnessKind::Mcode => {}
            HarnessKind::Antigravity => {
                adapters.push(Box::new(sessionwiki::adapters::Antigravity::cli_in_home(
                    home,
                )));
            }
        }
    }
    adapters.extend(sessionwiki::adapters::all().into_iter().filter(|adapter| {
        harness_tools::harness_for_tool(adapter.name()) == Some(HarnessKind::OpenCode)
    }));
    adapters
}

// ---------------------------------------------------------------------------
// Which index, and whether it may be touched
// ---------------------------------------------------------------------------

/// Whether this process may open the index at all.
///
/// Indexing is always on, so a process that never resolved where its index
/// belongs must not reach for one: it would walk the user's real session
/// stores and write the user's real index. Only Mjolnir's own startup resolves
/// it (see `mj_core::config::apply_instance_flag`), so this refuses every unit
/// test that builds a daemon runtime directly and every other embedder, unless
/// it names an index of its own with `SESSIONWIKI_DATA`.
fn index_is_isolated() -> bool {
    static SAID: AtomicBool = AtomicBool::new(false);
    if mj_core::config::session_index_is_resolved()
        || std::env::var_os(mj_core::config::SESSION_INDEX_ENV).is_some()
    {
        return true;
    }
    if !SAID.swap(true, Ordering::AcqRel) {
        tracing::debug!(
            "this process did not resolve a session index location; SessionWiki is not used"
        );
    }
    false
}

/// The two numbers in an index file's header that say what its cache is.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct IndexStamp {
    /// The schema SessionWiki built the cache at (`user_version`). Zero is an
    /// index SessionWiki has not finished creating.
    schema: i64,
    /// SQLite's schema cookie, which moves whenever a table is created or
    /// dropped. A cache rebuilt at the same schema keeps `schema` and moves
    /// this, so together they name one generation of the cache.
    cookie: i64,
}

impl IndexStamp {
    fn of(connection: &rusqlite::Connection) -> rusqlite::Result<Self> {
        Ok(Self {
            schema: connection.pragma_query_value(None, "user_version", |row| row.get(0))?,
            cookie: connection.pragma_query_value(None, "schema_version", |row| row.get(0))?,
        })
    }

    fn version(self) -> IndexVersion {
        match self.schema {
            0 => IndexVersion::Current,
            schema if schema < sessionwiki::index::SCHEMA_VERSION => IndexVersion::Older(schema),
            schema if schema > sessionwiki::index::SCHEMA_VERSION => IndexVersion::Newer(schema),
            _ => IndexVersion::Current,
        }
    }
}

/// How the cache on disk relates to the SessionWiki this build links.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum IndexVersion {
    /// This build's schema, or an index not yet stamped with one.
    Current,
    /// An older SessionWiki built it. This build cannot read it, and the next
    /// write brings the cache to this build's schema: the schema one behind
    /// upgrades in place, older ones are rebuilt. SessionWiki keeps the
    /// durable tables (tags, notes, summaries, archive) either way.
    Older(i64),
    /// A newer SessionWiki built it. Rebuilding it down would only make the
    /// newer program rebuild it back, so Mjolnir neither reads nor writes it.
    Newer(i64),
}

/// The stamp of the index file, or `None` when there is no file yet or its
/// header cannot be read. Opens nothing through SessionWiki, whose `open`
/// would rebuild the cache and whose `db_path` creates directories.
fn on_disk_stamp() -> Option<IndexStamp> {
    let path = sessionwiki::index::existing_db_path()?;
    let stamp = rusqlite::Connection::open_with_flags(
        &path,
        rusqlite::OpenFlags::SQLITE_OPEN_READ_ONLY | rusqlite::OpenFlags::SQLITE_OPEN_URI,
    )
    .and_then(|connection| IndexStamp::of(&connection));
    match stamp {
        Ok(stamp) => Some(stamp),
        Err(error) => {
            tracing::debug!(%error, path = %path.display(), "could not read the SessionWiki index header");
            None
        }
    }
}

fn index_version() -> IndexVersion {
    static SAID: AtomicBool = AtomicBool::new(false);
    let version = on_disk_stamp().map_or(IndexVersion::Current, IndexStamp::version);
    if let IndexVersion::Newer(found) = version
        && !SAID.swap(true, Ordering::AcqRel)
    {
        tracing::warn!(
            found,
            expected = sessionwiki::index::SCHEMA_VERSION,
            "a newer SessionWiki wrote the session index; Mjolnir leaves it alone until Mjolnir is upgraded"
        );
    }
    version
}

/// Whether this process may write the index. Only a newer index is refused:
/// writing an older one is what brings it to this build's schema.
fn index_is_writable() -> bool {
    index_write_refusal().is_none()
}

/// Open the index for reading, or `None` when this process has no index of
/// its own or the cache is at another schema. The schema is read on the
/// connection the caller then queries, not beside it; a rebuild that lands
/// after that read fails the query instead of answering from it.
/// [`index_state`] says which case it was.
fn readable_index() -> Result<Option<rusqlite::Connection>> {
    if !index_is_isolated() {
        return Ok(None);
    }
    let connection = open_readonly()?;
    let stamp = IndexStamp::of(&connection).context("read the SessionWiki index header")?;
    Ok((stamp.version() == IndexVersion::Current).then_some(connection))
}

/// Why [`readable_index`] answered `None`, in words an agent can act on.
fn unreadable_reason() -> &'static str {
    if !index_is_isolated() {
        return "session index location has not been configured";
    }
    match index_version() {
        IndexVersion::Newer(_) => {
            "a newer SessionWiki wrote the session index; upgrade Mjolnir to search it"
        }
        IndexVersion::Older(_) => {
            "the session index is being rebuilt for this SessionWiki version; retry in a few minutes"
        }
        IndexVersion::Current => "the session index changed while it was opened; retry",
    }
}

/// The file recording the cache generation the last complete full pass
/// indexed into. A cache rebuilt since, by this process or another program,
/// has another generation, so the marker no longer holds and the next pass is
/// a full one.
fn full_pass_marker() -> PathBuf {
    mj_core::config::DataLayout::current().sessionwiki_built()
}

fn marker_text(stamp: IndexStamp) -> String {
    format!("{} {}", stamp.schema, stamp.cookie)
}

fn full_pass_holds(marker: &Path, stamp: IndexStamp) -> bool {
    stamp.schema == sessionwiki::index::SCHEMA_VERSION
        && std::fs::read_to_string(marker).is_ok_and(|held| held.trim() == marker_text(stamp))
}

fn record_full_pass(marker: &Path, stamp: IndexStamp) {
    if full_pass_holds(marker, stamp) {
        return;
    }
    if let Err(error) = std::fs::write(marker, marker_text(stamp)) {
        tracing::warn!(%error, path = %marker.display(), "could not record the full SessionWiki pass");
    }
}

/// What a surface should say about this index right now.
pub fn index_state() -> WikiIndexState {
    if !index_is_isolated() {
        return WikiIndexState::Indexing;
    }
    let Some(stamp) = on_disk_stamp() else {
        return WikiIndexState::Indexing;
    };
    index_state_for(stamp)
}

fn index_state_for(stamp: IndexStamp) -> WikiIndexState {
    match stamp.version() {
        IndexVersion::Newer(_) => WikiIndexState::VersionMismatch,
        IndexVersion::Older(_) => WikiIndexState::Indexing,
        IndexVersion::Current if full_pass_holds(&full_pass_marker(), stamp) => {
            WikiIndexState::Ready
        }
        IndexVersion::Current => WikiIndexState::Indexing,
    }
}

// ---------------------------------------------------------------------------
// Indexing a session before it is destroyed
// ---------------------------------------------------------------------------

/// How long a destroy waits for a sync pass before it indexes the session on
/// its own. A first build can run for many minutes, and a destroy must not
/// wait for it.
pub const DESTROY_SYNC_WAIT: Duration = Duration::from_secs(20);

/// How often rows the index was too busy to take are offered again, and for
/// how long. A first build holds the index while it parses one tool's
/// sessions and frees it between tools.
const DEFERRED_WRITE_RETRY: Duration = Duration::from_secs(5);
const DEFERRED_WRITE_LIMIT: Duration = Duration::from_secs(60 * 60);

/// How a session about to be destroyed, with its sub-agents, reached the
/// index.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum IndexedBeforeDestroy {
    /// The index already held every one of them as they are now, or none of
    /// them had a conversation to index.
    Current,
    /// A sync pass that began after the request finished in time.
    Synced,
    /// The sync pass did not finish in time, so their rows were written on
    /// their own.
    WrittenDirectly,
    /// The index was busy. Their rows were read before the destroy and are
    /// written in the background once the index is free.
    Deferred,
    /// This process may not write the index, and why.
    Unavailable(&'static str),
    /// Indexing failed, and why. The destroy goes ahead.
    Failed(String),
}

impl WikiIndexer {
    /// Put a top-level session into the index while its record and stored
    /// conversation still exist. Child cleanup never requires an index copy.
    ///
    /// Sessions enter the index only on a sync pass, and destroy deletes the
    /// record and the conversation, so a session created and destroyed
    /// between two passes was never findable (R2-11). This asks for an
    /// incremental pass and waits `wait` for it. A pass that does not finish
    /// in time, such as a first build, is left running, and the sessions are
    /// indexed on their own from the same rows the pass would write.
    pub async fn index_before_destroy(
        &self,
        session_id: &str,
        wait: Duration,
    ) -> IndexedBeforeDestroy {
        if let Some(reason) = unwritable_reason() {
            return IndexedBeforeDestroy::Unavailable(reason);
        }
        let root = session_id.to_owned();
        let pending = match mj_core::runtime::spawn_blocking(move || unindexed_session(&root)).await
        {
            Ok(Ok(pending)) => pending,
            Ok(Err(error)) => {
                return IndexedBeforeDestroy::Failed(format!(
                    "could not tell whether the index holds the session: {error:#}"
                ));
            }
            Err(error) => {
                return IndexedBeforeDestroy::Failed(format!(
                    "checking the index for the session stopped: {error}"
                ));
            }
        };
        if pending.is_empty() {
            return IndexedBeforeDestroy::Current;
        }
        let indexer = Self {
            inner: Arc::clone(&self.inner),
        };
        index_before_destroy_with(
            async move { indexer.sync_now(false).await },
            wait,
            move || capture_sessions(&pending),
            DEFERRED_WRITE_RETRY,
        )
        .await
    }
}

/// Why this process may not write the index, if it may not.
enum IndexWriteRefusal {
    NotIsolated,
    NewerSchema(i64),
}

impl IndexWriteRefusal {
    fn summary(&self) -> &'static str {
        match self {
            Self::NotIsolated => "this process did not resolve a SessionWiki index of its own",
            Self::NewerSchema(_) => "a newer SessionWiki wrote the SessionWiki index",
        }
    }
}

impl std::fmt::Display for IndexWriteRefusal {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            Self::NotIsolated => f.write_str(self.summary()),
            Self::NewerSchema(found) => write!(
                f,
                "a newer SessionWiki wrote index schema {found}; this build supports schema {}; upgrade Mjolnir to sync it",
                sessionwiki::index::SCHEMA_VERSION
            ),
        }
    }
}

fn index_write_refusal() -> Option<IndexWriteRefusal> {
    if !index_is_isolated() {
        return Some(IndexWriteRefusal::NotIsolated);
    }
    match index_version() {
        IndexVersion::Newer(found) => Some(IndexWriteRefusal::NewerSchema(found)),
        _ => None,
    }
}

fn unwritable_reason() -> Option<&'static str> {
    index_write_refusal().map(|reason| reason.summary())
}

/// The bounded wait and its fallback, with the sync pass and the reading of
/// the sessions passed in so a test can stand in for either.
async fn index_before_destroy_with<S, C>(
    sync: S,
    wait: Duration,
    capture: C,
    retry: Duration,
) -> IndexedBeforeDestroy
where
    S: std::future::Future<Output = Result<()>> + Send + 'static,
    C: FnOnce() -> Result<Vec<CapturedSession>> + Send + 'static,
{
    // A timed-out caller leaves its generation with the owner; the pass
    // finishes even when destroy proceeds with its captured session copy.
    match tokio::time::timeout(wait, mj_core::runtime::spawn(sync)).await {
        Ok(Ok(Ok(()))) => return IndexedBeforeDestroy::Synced,
        Ok(Ok(Err(error))) => tracing::warn!(
            error = %format!("{error:#}"),
            "the SessionWiki sync before a destroy failed; indexing the session on its own"
        ),
        Ok(Err(error)) => tracing::warn!(
            %error,
            "the SessionWiki sync before a destroy stopped; indexing the session on its own"
        ),
        Err(_) => tracing::info!(
            wait_seconds = wait.as_secs_f64(),
            "the SessionWiki sync did not finish in time; indexing the session on its own"
        ),
    }
    let captured = match mj_core::runtime::spawn_blocking(capture).await {
        Ok(Ok(captured)) => Arc::new(captured),
        Ok(Err(error)) => {
            return IndexedBeforeDestroy::Failed(format!(
                "could not read the session to index it: {error:#}"
            ));
        }
        Err(error) => {
            return IndexedBeforeDestroy::Failed(format!(
                "reading the session to index it stopped: {error}"
            ));
        }
    };
    if captured.is_empty() {
        return IndexedBeforeDestroy::Current;
    }
    let attempt = Arc::clone(&captured);
    match mj_core::runtime::spawn_blocking(move || write_captured(&attempt)).await {
        Ok(Ok(())) => IndexedBeforeDestroy::WrittenDirectly,
        Ok(Err(error)) if crate::database::is_busy_error(&error) => {
            write_captured_later(captured, retry);
            IndexedBeforeDestroy::Deferred
        }
        Ok(Err(error)) => IndexedBeforeDestroy::Failed(format!(
            "could not write the session into the index: {error:#}"
        )),
        Err(error) => IndexedBeforeDestroy::Failed(format!(
            "writing the session into the index stopped: {error}"
        )),
    }
}

/// A top-level session whose current conversation the index does not hold.
fn unindexed_session(root: &str) -> Result<Vec<String>> {
    let (config, state) =
        load_config_and_state().context("load controller state to index a destroyed session")?;
    if !state.sessions.contains_key(root) {
        return Ok(Vec::new());
    }
    unindexed(
        &MjolnirAdapter::from_state_with_config(&state, &config),
        &[root.to_owned()],
    )
}

/// Those of `session_ids` that have a conversation the index does not hold
/// as it is now: no row, an archived row, or a row with an older change
/// token than the adapter lists.
fn unindexed(adapter: &MjolnirAdapter, session_ids: &[String]) -> Result<Vec<String>> {
    let tokens: BTreeMap<String, i64> = adapter
        .store()
        .map(|store| store.keys.into_iter().collect())
        .unwrap_or_default();
    // No index yet holds nothing, and neither does an older cache: writing
    // these rows is what rebuilds it, so a row it holds now is about to go.
    let connection = readable_index().ok().flatten();
    let mut pending = Vec::new();
    for session_id in session_ids {
        let key = adapter.key_for(session_id);
        // Only a session with a stored or checkpointed conversation is listed.
        let Some(&token) = tokens.get(&key) else {
            continue;
        };
        let current = match &connection {
            Some(connection) => indexed_token(connection, &key)? == Some(token),
            None => false,
        };
        if !current {
            pending.push(session_id.clone());
        }
    }
    Ok(pending)
}

/// The change token the index holds for a live row. SessionWiki stores a
/// shared-store token in the `mtime` column.
fn indexed_token(connection: &rusqlite::Connection, key: &str) -> Result<Option<i64>> {
    use rusqlite::OptionalExtension;
    connection
        .query_row(
            "SELECT mtime FROM files WHERE path = ?1 AND archived_at IS NULL",
            [key],
            |row| row.get(0),
        )
        .optional()
        .context("read a session's change token from the SessionWiki index")
}

/// One session's index row and metadata, read while its record and
/// conversation still exist, so they can be written after both are gone.
struct CapturedSession {
    key: String,
    token: i64,
    session: Session,
    tags: tags::MjTags,
}

fn capture_sessions(session_ids: &[String]) -> Result<Vec<CapturedSession>> {
    let (config, state) =
        load_config_and_state().context("load controller state to index a destroyed session")?;
    capture_sessions_from(
        &MjolnirAdapter::from_state_with_config(&state, &config),
        session_ids,
    )
}

/// The rows a sync pass would write for these sessions, built by the same
/// adapter. A session with no conversation to index is left out.
fn capture_sessions_from(
    adapter: &MjolnirAdapter,
    session_ids: &[String],
) -> Result<Vec<CapturedSession>> {
    let tokens: BTreeMap<String, i64> = adapter
        .store()
        .map(|store| store.keys.into_iter().collect())
        .unwrap_or_default();
    let mut session_tags = adapter.indexed_tags();
    let mut captured = Vec::new();
    for session_id in session_ids {
        let key = adapter.key_for(session_id);
        let Some(&token) = tokens.get(&key) else {
            continue;
        };
        captured.push(CapturedSession {
            session: adapter.parse_key(&key)?,
            tags: session_tags.remove(session_id).unwrap_or_default(),
            key,
            token,
        });
    }
    Ok(captured)
}

/// Write captured rows through SessionWiki's own indexing, one session at a
/// time, and their metadata beside them.
fn write_captured(captured: &Arc<Vec<CapturedSession>>) -> Result<()> {
    anyhow::ensure!(
        index_is_writable(),
        "this process may not write the SessionWiki index"
    );
    let mut connection = open_for_sync()?;
    for index in 0..captured.len() {
        let adapter: Box<dyn Adapter> = Box::new(CapturedAdapter {
            captured: Arc::clone(captured),
            index,
        });
        sessionwiki::index::sync_with(&mut connection, &[adapter], None)
            .context("index a session before it is destroyed")?;
    }
    let session_tags = captured
        .iter()
        .map(|captured| (captured.session.id.clone(), captured.tags.clone()))
        .collect();
    write_session_tags(&mut connection, &session_tags)
        .context("store Mjolnir's session metadata in the SessionWiki index")
}

/// Offer rows the index was too busy to take until it takes them, or until
/// [`DEFERRED_WRITE_LIMIT`] passes. The rows live only in this task: a
/// daemon that stops before the index is free loses them, and the sessions
/// logged here are then not found by id.
fn write_captured_later(captured: Arc<Vec<CapturedSession>>, retry: Duration) {
    let sessions = captured
        .iter()
        .map(|captured| captured.session.id.clone())
        .collect::<Vec<_>>();
    tracing::info!(
        ?sessions,
        "the SessionWiki index is busy; indexing the destroyed sessions once it is free"
    );
    mj_core::runtime::spawn(async move {
        let started = Instant::now();
        loop {
            tokio::time::sleep(retry).await;
            let attempt = Arc::clone(&captured);
            let error =
                match mj_core::runtime::spawn_blocking(move || write_captured(&attempt)).await {
                    Ok(Ok(())) => {
                        tracing::info!(?sessions, "indexed the destroyed sessions");
                        return;
                    }
                    Ok(Err(error)) => error,
                    Err(error) => anyhow::Error::new(error),
                };
            if !crate::database::is_busy_error(&error) || started.elapsed() >= DEFERRED_WRITE_LIMIT
            {
                tracing::warn!(
                    ?sessions,
                    error = %format!("{error:#}"),
                    "gave up indexing destroyed sessions in SessionWiki"
                );
                return;
            }
        }
    });
}

/// One captured session, offered to SessionWiki as a shared store that
/// lists only it.
struct CapturedAdapter {
    captured: Arc<Vec<CapturedSession>>,
    index: usize,
}

impl CapturedAdapter {
    fn captured(&self) -> &CapturedSession {
        &self.captured[self.index]
    }
}

impl Adapter for CapturedAdapter {
    fn name(&self) -> &'static str {
        TOOL
    }

    fn root(&self) -> Option<PathBuf> {
        Path::new(&self.captured().key)
            .parent()
            .map(Path::to_path_buf)
    }

    fn discover(&self) -> Discovered {
        Discovered {
            files: Vec::new(),
            had_error: false,
        }
    }

    fn parse(&self, _path: &Path) -> Result<Session> {
        anyhow::bail!("Mjolnir sessions are parsed by key, not by file")
    }

    fn store(&self) -> Option<Store> {
        let captured = self.captured();
        Some(Store {
            keys: vec![(captured.key.clone(), captured.token)],
            files: Vec::new(),
            had_error: false,
        })
    }

    fn parse_key(&self, key: &str) -> Result<Session> {
        let captured = self.captured();
        anyhow::ensure!(key == captured.key, "no captured session for key {key:?}");
        Ok(copy_session(&captured.session))
    }

    /// A prefix no key starts with, since keys hold no NUL. This store lists
    /// one session, not every session of this instance, so reconciliation
    /// must not archive the rows it does not list.
    fn reconcile_scope(&self) -> Option<String> {
        Some(format!("{}\0", self.captured().key))
    }
}

/// A copy of an indexed session, for a write that may be retried.
/// SessionWiki's model does not implement `Clone`.
fn copy_session(session: &Session) -> Session {
    Session {
        id: session.id.clone(),
        tool: session.tool,
        path: session.path.clone(),
        project: session.project.clone(),
        raw_cwd: session.raw_cwd.clone(),
        operational_edited_paths: session.operational_edited_paths.clone(),
        compacted_prefix: session.compacted_prefix,
        started: session.started,
        ended: session.ended,
        title: session.title.clone(),
        subagent: session.subagent,
        messages: session
            .messages
            .iter()
            .map(|message| Message {
                role: message.role,
                text: message.text.clone(),
                ts: message.ts,
                tool: message.tool.clone(),
                is_thought: message.is_thought,
            })
            .collect(),
    }
}

// ---------------------------------------------------------------------------
// Queries and restore
// ---------------------------------------------------------------------------

/// The largest page a caller may ask a wiki query for.
pub const MAX_WIKI_LIMIT: usize = 200;
/// The page size a caller that names none gets.
pub const DEFAULT_WIKI_LIMIT: usize = 50;
/// Tokenizer installed by the background indexer for history and UI search.
pub(super) const TARGET_TOKENIZER: &str = "porter unicode61";

pub(super) fn is_trigram_tokenizer(spec: &str) -> bool {
    spec.split_whitespace()
        .next()
        .is_some_and(|word| word.eq_ignore_ascii_case("trigram"))
}

fn ensure_search_tokenizer(connection: &rusqlite::Connection) -> Result<()> {
    if is_trigram_tokenizer(&sessionwiki::index::tokenizer_spec(connection)?) {
        anyhow::bail!("session history index is migrating to porter unicode61; retry shortly");
    }
    Ok(())
}

/// Whether the index is still on the trigram tokenizer, so full-text queries
/// must wait. It opens and closes its own connection, holding no transaction.
/// An unreadable index answers `false`: the query that follows says why.
pub(super) fn tokenizer_is_migrating() -> Result<bool> {
    let Some(connection) = readable_index()? else {
        return Ok(false);
    };
    Ok(is_trigram_tokenizer(&sessionwiki::index::tokenizer_spec(
        &connection,
    )?))
}

fn migrate_tokenizer(connection: &rusqlite::Connection) -> Result<()> {
    let spec = sessionwiki::index::tokenizer_spec(connection)?;
    if is_trigram_tokenizer(&spec) {
        let started = std::time::Instant::now();
        tracing::info!("starting SessionWiki tokenizer migration");
        sessionwiki::index::set_tokenizer_spec(connection, TARGET_TOKENIZER)?;
        tracing::info!(elapsed = ?started.elapsed(), "completed SessionWiki tokenizer migration");
    } else if !spec
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ")
        .eq_ignore_ascii_case(TARGET_TOKENIZER)
    {
        static WARNED: std::sync::Once = std::sync::Once::new();
        WARNED.call_once(
            || tracing::warn!(tokenizer = %spec, "leaving custom SessionWiki tokenizer unchanged"),
        );
    }
    Ok(())
}
/// One page of the index, newest first or best match first.
///
/// `live` is the set of session ids this daemon still holds, which is what
/// decides whether a Mjolnir row names a session the user can simply resume.
/// Only top-level sessions are answered. `include_tool_matches` keeps tool-only
/// hits for agent history; the resume list requires conversational matches.
/// Runs SQLite work, so callers on the async runtime wrap it in
/// `spawn_blocking`.
pub fn query_rows(
    query: &str,
    limit: usize,
    live: &BTreeSet<String>,
    include_tool_matches: bool,
) -> Result<Vec<WikiRow>> {
    let limit = limit.clamp(1, MAX_WIKI_LIMIT);
    let Some(connection) = readable_index()? else {
        // Nothing to answer from: either this process has no index of its own
        // or the one on disk is at another version. The status beside the rows
        // says which.
        return Ok(Vec::new());
    };
    let ownership = top_level::current_snapshot()?;
    let cache = crate::import::NativeScanCache::shared();
    // Rows skipped as unclassifiable are logged by the visibility; the
    // listing itself has no place to carry notices.
    query_rows_from(
        &connection,
        query,
        limit,
        live,
        include_tool_matches,
        &mut top_level::QueryVisibility::new(&ownership, &cache),
    )
}

/// Session ids SessionWiki has indexed under Mjolnir's tool name. This is a
/// discovery supplement: the daemon's durable session table remains the
/// authority, while the index can reveal a checkpointed session that has not
/// been materialized into controller state in this daemon run.
pub fn mjolnir_session_ids() -> Result<BTreeSet<String>> {
    let Some(connection) = readable_index()? else {
        return Ok(BTreeSet::new());
    };
    let mut statement = connection
        .prepare("SELECT DISTINCT session_id FROM files WHERE tool = ?1")
        .context("prepare Mjolnir SessionWiki discovery")?;
    statement
        .query_map([TOOL], |row| row.get::<_, String>(0))
        .context("query Mjolnir SessionWiki discovery")?
        .collect::<rusqlite::Result<BTreeSet<_>>>()
        .context("read Mjolnir SessionWiki discovery")
}

fn query_rows_from(
    connection: &rusqlite::Connection,
    query: &str,
    limit: usize,
    live: &BTreeSet<String>,
    include_tool_matches: bool,
    visibility: &mut top_level::QueryVisibility<'_>,
) -> Result<Vec<WikiRow>> {
    let _snapshot = connection
        .is_autocommit()
        .then(|| connection.unchecked_transaction())
        .transpose()?;
    let limit = limit.clamp(1, MAX_WIKI_LIMIT);
    let query = query.trim();
    if query.is_empty() {
        let rows = sessionwiki::index::recent(connection, MAX_WIKI_LIMIT, None, None, None, true)
            .context("list recent SessionWiki sessions")?;
        let mut visible = Vec::with_capacity(limit);
        for row in rows {
            if visible.len() >= limit {
                break;
            }
            if visibility.is_child_lenient(&row) {
                continue;
            }
            visible.push(wiki_row(row, None, live));
        }
        let mut rows = visible;
        fill_session_tags(connection, &mut rows)?;
        return Ok(rows);
    }
    // Only a text search reads the FTS table; listing recent sessions must keep
    // working while the tokenizer migrates.
    ensure_search_tokenizer(connection)?;
    // SessionWiki filters conversational roles before its candidate cap and
    // session grouping. Native-child filtering still happens here, so
    // over-fetch to keep children ranked first from shortening a page.
    let search_limit = MAX_WIKI_LIMIT;
    // One representative message per session, best rank first. The snippet is
    // built later, only for the sessions that make the page, because building
    // it for every duplicate message in the ranked scan is the expensive part.
    let mut hits: Vec<(i64, sessionwiki::index::SessionRow)> = Vec::new();
    let mut match_expression = None;
    if let Some(fts) = search_query::compile_fts_match(&search_query::parse_query(query).groups) {
        let mut statement = connection.prepare(
            "SELECT m.id, f.session_id, f.tool, f.path, f.project, f.title, f.started, f.msg_count, f.kind, f.archived_at IS NOT NULL
             FROM msgs CROSS JOIN messages m ON m.id = msgs.rowid
             JOIN files f ON f.session_id = m.session_id
             WHERE msgs MATCH ?1 AND (?2 OR m.role IN ('user', 'assistant')) ORDER BY rank",
        )?;
        let candidates =
            statement.query_map(rusqlite::params![fts, include_tool_matches], |r| {
                Ok((
                    r.get::<_, i64>(0)?,
                    sessionwiki::index::SessionRow {
                        session_id: r.get(1)?,
                        tool: r.get(2)?,
                        path: r.get(3)?,
                        project: r.get(4)?,
                        title: r.get(5)?,
                        started: r.get(6)?,
                        msg_count: r.get(7)?,
                        kind: r.get(8)?,
                        archived: r.get(9)?,
                        last_active: None,
                        preview: None,
                        summary: None,
                        tags: None,
                        account: None,
                    },
                ))
            })?;
        let mut seen = BTreeSet::new();
        for candidate in candidates {
            let (message_id, row) = candidate?;
            if !seen.insert(row.session_id.clone()) {
                continue;
            }
            hits.push((message_id, row));
            if hits.len() >= search_limit {
                break;
            }
        }
        match_expression = Some(fts);
    }
    let mut rows = Vec::with_capacity(hits.len().min(limit));
    let mut found = BTreeSet::new();
    // A pasted session id names the session itself, so it ranks above the
    // sessions that merely mention that id in their messages.
    for row in id_like(connection, query)? {
        if rows.len() >= limit {
            break;
        }
        if visibility.is_child_lenient(&row) {
            continue;
        }
        found.insert(row.session_id.clone());
        rows.push(wiki_row(row, None, live));
    }
    if let Some(fts) = &match_expression {
        let mut snippet_of = connection.prepare(
            "SELECT snippet(msgs, 0, char(2), char(3), char(8230), 18) FROM msgs WHERE msgs.rowid = ?1 AND msgs MATCH ?2",
        )?;
        for (message_id, row) in hits {
            if rows.len() >= limit {
                break;
            }
            if found.contains(&row.session_id) || visibility.is_child_lenient(&row) {
                continue;
            }
            let snippet: String =
                snippet_of.query_row(rusqlite::params![message_id, fts], |r| r.get(0))?;
            let plain = snippet.replace(['\u{2}', '\u{3}'], "");
            let redacted = sessionwiki::redact::redact(&plain);
            let snippet = if redacted != plain {
                redacted.into_owned()
            } else {
                snippet
            };
            found.insert(row.session_id.clone());
            rows.push(wiki_row(row, Some(snippet), live));
        }
    }
    // SessionWiki searches message text alone, so a session known by a title
    // or a project that is never said out loud would be unfindable. Those
    // matches follow the full-text ones rather than displacing them.
    if rows.len() < limit {
        for row in named_like(connection, query)? {
            if rows.len() >= limit {
                break;
            }
            if found.contains(&row.session_id) || visibility.is_child_lenient(&row) {
                continue;
            }
            found.insert(row.session_id.clone());
            rows.push(wiki_row(row, None, live));
        }
    }
    fill_session_tags(connection, &mut rows)?;
    Ok(rows)
}

/// How many message rows one text search reads before it stops. A term common
/// enough to pass this can miss sessions whose only match ranks past it; the
/// person narrows the query, as with the resume dialog's own search.
const TEXT_SEARCH_MESSAGE_LIMIT: i64 = 20_000;

/// The live Mjolnir sessions whose user or agent messages contain every query
/// term, ignoring case; quotes group phrases. User matches take precedence over
/// agent matches. Tool messages never match. Runs SQLite work, so callers on the async
/// runtime wrap it in `spawn_blocking`.
pub fn session_text_matches(query: &str, live: &BTreeSet<String>) -> Result<Vec<SessionTextMatch>> {
    let query = query.trim();
    if query.is_empty() {
        return Ok(Vec::new());
    }
    let Some(connection) = readable_index()? else {
        return Ok(Vec::new());
    };
    let ownership = top_level::current_snapshot()?;
    text_matches_in(&connection, query, live, &ownership)
}

fn text_matches_in(
    connection: &rusqlite::Connection,
    query: &str,
    live: &BTreeSet<String>,
    ownership: &top_level::Snapshot,
) -> Result<Vec<SessionTextMatch>> {
    ensure_search_tokenizer(connection)?;
    let Some(fulltext) = search_query::compile_fts_match(&search_query::parse_query(query).groups)
    else {
        return Ok(Vec::new());
    };
    let sql = "SELECT f.session_id, f.path, m.role, f.kind
         FROM msgs CROSS JOIN messages m ON m.id = msgs.rowid
         JOIN files f ON f.session_id = m.session_id
         WHERE msgs MATCH ?1 AND f.tool = ?2 AND m.role IN ('user', 'assistant') LIMIT ?3";
    let args = vec![
        rusqlite::types::Value::Text(fulltext),
        TOOL.to_owned().into(),
        TEXT_SEARCH_MESSAGE_LIMIT.into(),
    ];
    let mut statement = connection.prepare(sql)?;
    let rows = statement
        .query_map(rusqlite::params_from_iter(args), |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, String>(1)?,
                row.get::<_, String>(2)?,
                row.get::<_, String>(3)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()
        .context("search the indexed messages")?;
    let mut found = BTreeMap::<String, SessionTextMatchKind>::new();
    for (session_id, path, role, kind) in rows {
        if !live.contains(&session_id)
            || ownership.owns_indexed_child(&session_id, &path, TOOL, &kind)
        {
            continue;
        }
        let kind = if role == "user" {
            SessionTextMatchKind::User
        } else {
            SessionTextMatchKind::Agent
        };
        let entry = found.entry(session_id.clone()).or_insert(kind);
        *entry = (*entry).min(kind);
    }
    Ok(found
        .into_iter()
        .map(|(session_id, kind)| SessionTextMatch { session_id, kind })
        .collect())
}

/// Fill in the target, profile and harness of every Mjolnir row on this page
/// from the index's own tags, in one query.
///
/// Only Mjolnir writes those tags, so a row from another tool keeps `None` and
/// is not even asked about.
fn fill_session_tags(connection: &rusqlite::Connection, rows: &mut [WikiRow]) -> Result<()> {
    let ids: Vec<&str> = rows
        .iter()
        .filter(|row| row.tool == TOOL)
        .map(|row| row.id.as_str())
        .collect();
    let found = tags::read(connection, &ids).context("read the indexed session metadata")?;
    for row in rows.iter_mut().filter(|row| row.tool == TOOL) {
        let Some(session) = found.get(&row.id) else {
            continue;
        };
        row.target = session.target.clone();
        row.profile = session.profile.clone();
        row.harness = session.harness.clone();
    }
    Ok(())
}

/// How far back a title or project match looks. Those columns have no index of
/// their own, so this is a scan of the most recent sessions rather than of the
/// whole corpus. Fetch only metadata here: the regular recent-session query
/// also loads a preview, summary and tags for every row, none of which title
/// matching needs.
const NAME_SCAN_LIMIT: usize = 2_000;

/// Indexed sessions whose id starts with the query, when the query reads as a
/// pasted id: hexadecimal digits and dashes only (dashes for a harness's own
/// UUID), and at least as long as the id prefix Mjolnir shows. The length
/// keeps short hex words such as "face" or "added" from reading as ids.
/// SessionWiki's `resolve` matches Mjolnir and other tools' short ids as well
/// as Codex and Claude native ids.
fn id_like(
    connection: &rusqlite::Connection,
    query: &str,
) -> Result<Vec<sessionwiki::index::SessionRow>> {
    let hex_digits = query.chars().filter(char::is_ascii_hexdigit).count();
    let only_id_characters = query
        .chars()
        .all(|character| character.is_ascii_hexdigit() || character == '-');
    if !only_id_characters || hex_digits < mj_core::state::SHORT_ID_LEN {
        return Ok(Vec::new());
    }
    sessionwiki::index::resolve(connection, query).context("look up a pasted session id")
}

/// Indexed sessions whose title or project contains the query, ignoring case.
fn named_like(
    connection: &rusqlite::Connection,
    query: &str,
) -> Result<Vec<sessionwiki::index::SessionRow>> {
    let needle = query.to_lowercase();
    let sql = format!(
        "SELECT session_id, tool, path, project, title, started, msg_count, kind,
                archived_at IS NOT NULL
         FROM files ORDER BY started DESC LIMIT {NAME_SCAN_LIMIT}"
    );
    let mut statement = connection
        .prepare(&sql)
        .context("prepare recent SessionWiki metadata scan")?;
    let rows = statement
        .query_map([], |row| {
            Ok(sessionwiki::index::SessionRow {
                last_active: None,
                session_id: row.get(0)?,
                tool: row.get(1)?,
                path: row.get(2)?,
                project: row.get(3)?,
                title: row.get(4)?,
                started: row.get(5)?,
                msg_count: row.get(6)?,
                kind: row.get(7)?,
                preview: None,
                summary: None,
                tags: None,
                archived: row.get(8)?,
                account: None,
            })
        })
        .context("list recent SessionWiki metadata")?
        .collect::<rusqlite::Result<Vec<_>>>()
        .context("read recent SessionWiki metadata")?;
    Ok(rows
        .into_iter()
        .filter(|row| {
            row.title.to_lowercase().contains(&needle)
                || row.project.to_lowercase().contains(&needle)
        })
        .collect())
}

/// The sub-agent whose ownership view includes `native_session_id`, read from
/// the store: each record's native identity plus every identity its row has
/// been overwritten from. `None` when a top-level session owns it or no
/// Mjolnir session does. This is the classification every wiki listing applies
/// to a standalone transcript, asked without an index.
pub fn child_session_owning_native_conversation(native_session_id: &str) -> Result<Option<String>> {
    let ownership = top_level::current_snapshot()?;
    Ok(ownership
        .exact_child_pointer(native_session_id)
        .map(|pointer| pointer.child_session_id.clone()))
}

/// The briefing for one indexed session, or `None` when the id names none.
pub fn brief(id: &str, max_chars: usize) -> Result<Option<String>> {
    let Some(connection) = readable_index()? else {
        return Ok(None);
    };
    let ownership = top_level::current_snapshot()?;
    let cache = crate::import::NativeScanCache::shared();
    let Some(row) = visible_row_by_id(&connection, id, &ownership, &cache)? else {
        return Ok(None);
    };
    let session = sessionwiki::index::session_from_index(&connection, &row)
        .context("read an indexed session")?;
    Ok(Some(sessionwiki::commands::brief_markdown(
        &session, max_chars, true,
    )))
}

/// The passages of one indexed session that match `query`, or `None` when the
/// id names no indexed session.
///
/// Every matching message is returned with `context_messages` neighbours on
/// each side; overlapping groups are merged and each group's first block says
/// how many messages were skipped before it. Each block's text is capped at
/// `per_message_chars` characters, keeping the window around its first match.
pub fn transcript_hits(
    id: &str,
    query: &str,
    context_messages: usize,
    per_message_chars: usize,
) -> Result<Option<WikiHitTranscript>> {
    let Some(connection) = readable_index()? else {
        return Ok(None);
    };
    let ownership = top_level::current_snapshot()?;
    let cache = crate::import::NativeScanCache::shared();
    let Some(row) = visible_row_by_id(&connection, id, &ownership, &cache)? else {
        return Ok(None);
    };
    Ok(Some(fts_hit_transcript(
        &connection,
        &row.session_id,
        query,
        context_messages,
        per_message_chars,
    )?))
}

fn fts_hit_transcript(
    connection: &rusqlite::Connection,
    id: &str,
    query: &str,
    context: usize,
    chars: usize,
) -> Result<WikiHitTranscript> {
    let _snapshot = connection
        .is_autocommit()
        .then(|| connection.unchecked_transaction())
        .transpose()?;
    ensure_search_tokenizer(connection)?;
    let messages = indexed_messages::load(connection, id)?;
    let indices: std::collections::HashMap<_, _> = messages.iter().map(|m| (m.id, m.i)).collect();
    let mut spans = BTreeMap::new();
    if let Some(fts) = search_query::compile_fts_match(&search_query::parse_query(query).groups)
        .filter(|_| !messages.is_empty())
    {
        let (low, high): (Option<i64>, Option<i64>) = connection.query_row(
            "SELECT MIN(id), MAX(id) FROM messages WHERE session_id = ?1",
            [id],
            |r| Ok((r.get(0)?, r.get(1)?)),
        )?;
        let Some(low) = low else {
            return Ok(WikiHitTranscript {
                blocks: Vec::new(),
                omitted_after: messages.len(),
            });
        };
        let mut stmt = connection.prepare("SELECT m.id, highlight(msgs, 0, char(2), char(3)) FROM msgs CROSS JOIN messages m ON m.id = msgs.rowid WHERE msgs MATCH ?1 AND msgs.rowid BETWEEN ?2 AND ?3 AND m.session_id = ?4 AND m.role IN ('user', 'assistant')")?;
        let rows = stmt.query_map(rusqlite::params![fts, low, high, id], |r| {
            Ok((r.get::<_, i64>(0)?, r.get::<_, String>(1)?))
        })?;
        for row in rows {
            let (mid, marked) = row?;
            let i = indices[&mid];
            // Redact before removing highlight markers so offsets always refer to served text.
            let marked = sessionwiki::redact::redact(&marked);
            let mut text = String::new();
            let mut start = None;
            let mut ranges = Vec::new();
            for c in marked.chars() {
                match c {
                    '\u{2}' => start = Some(text.len()),
                    '\u{3}' => {
                        if let Some(begin) = start.take() {
                            ranges.push((begin, text.len()));
                        }
                    }
                    _ => text.push(c),
                }
            }
            // Markers can interfere with credential recognition. Never serve or map a different redaction.
            if messages.get(i).is_some_and(|m| m.text == text) {
                spans.insert(i, ranges);
            } else {
                spans.insert(i, Vec::new());
            }
        }
    }
    let mut blocks = Vec::new();
    let mut previous = None;
    for message in &messages {
        if spans
            .range(message.i.saturating_sub(context)..=message.i.saturating_add(context))
            .next()
            .is_none()
        {
            continue;
        }
        let ranges = spans.get(&message.i).map_or(&[][..], Vec::as_slice);
        let (text, hits, truncated) = transcript_grep::excerpt(&message.text, ranges, chars);
        blocks.push(WikiHitBlock {
            role: message.role.to_owned(),
            text,
            hits,
            truncated,
            omitted_before: previous.map_or(message.i, |p| message.i - p - 1),
        });
        previous = Some(message.i);
    }
    Ok(WikiHitTranscript {
        blocks,
        omitted_after: previous.map_or(messages.len(), |p| messages.len() - p - 1),
    })
}

/// The matching passages of one loaded session, converted to the daemon
/// response shape. Pure, so the conversion can be tested without an index.
///
/// Tool output never anchors a passage: it is machine chatter the reader did
/// not write, a hit buried in it would open the preview on a wall of command
/// output, and the preview collapses tool runs anyway. Tool messages still
/// appear as context around a real match.
#[cfg(test)]
fn hit_transcript(
    session: &Session,
    query: &str,
    context_messages: usize,
    per_message_chars: usize,
) -> WikiHitTranscript {
    let found = transcript_grep::grep_session(
        session,
        query,
        &transcript_grep::GrepOpts {
            context_messages,
            chars: per_message_chars,
            max_matches: None,
            anchor_roles: vec![Role::User, Role::Assistant],
        },
    );
    WikiHitTranscript {
        blocks: found
            .hits
            .into_iter()
            .map(|hit| WikiHitBlock {
                role: role_name(hit.role).to_owned(),
                text: hit.text,
                hits: hit.matches,
                omitted_before: hit.omitted_before,
                truncated: hit.truncated,
            })
            .collect(),
        omitted_after: found.omitted_after,
    }
}

#[cfg(test)]
fn role_name(role: Role) -> &'static str {
    match role {
        Role::User => "user",
        Role::Assistant => "assistant",
        Role::Tool => "tool",
    }
}

/// What a restore needs from the index: the transcript as a snapshot the
/// compaction pipeline accepts, plus the title and project of the session it
/// came from.
pub struct ArchivedSession {
    pub title: String,
    /// The project directory the session ran in, when the row names one that
    /// still exists.
    pub project_directory: Option<PathBuf>,
    pub snapshot: mj_core::archive::CanonicalSessionSnapshot,
}

/// Load one indexed session for restore, or `None` when the id names none.
pub fn archived_session(id: &str) -> Result<Option<ArchivedSession>> {
    let Some(connection) = readable_index()? else {
        return Ok(None);
    };
    let ownership = top_level::current_snapshot()?;
    let cache = crate::import::NativeScanCache::shared();
    let Some(row) = visible_row_by_id(&connection, id, &ownership, &cache)? else {
        return Ok(None);
    };
    archived_session_from_row(&connection, &row).map(Some)
}

fn archived_session_from_row(
    connection: &rusqlite::Connection,
    row: &sessionwiki::index::SessionRow,
) -> Result<ArchivedSession> {
    let session = sessionwiki::index::session_from_index(connection, row)
        .context("read an indexed session")?;
    let snapshot = snapshot_of(&session)?;
    Ok(ArchivedSession {
        title: session.title.clone(),
        project_directory: project_directory_of(&session.project),
        snapshot,
    })
}

// ---------------------------------------------------------------------------
// The archive job
// ---------------------------------------------------------------------------

/// The stopped sessions that `archive_after_days = older_than_days` has caught,
/// children before their parents.
///
/// A session qualifies when its record is `Stopped`, its last update is at
/// least that many days old, and every sub-agent child it still has is being
/// archived in the same pass. The child rule is what keeps the pass from
/// destroying a session it did not choose: archiving a parent tears its
/// children down with it, so a child that is still running, or stopped but not
/// yet old enough, holds its parent back until the next pass.
///
/// Pure over controller state, so the rule can be tested without a daemon.
pub fn sessions_ready_to_archive(
    sessions: &mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
    subagents: &mj_core::snapshot_map::SnapshotMap<String, mj_core::subagent::SubagentMetadata>,
    now: DateTime<Utc>,
    older_than_days: u32,
) -> Vec<String> {
    let state = mj_core::state::State {
        sessions: sessions.clone(),
        subagents: subagents.clone(),
        ..mj_core::state::State::default()
    };
    sessions_ready_to_archive_from_state(&state, now, older_than_days)
}

fn checkpoint_may_be_origin_delta(checkpoint: &mj_core::state::CheckpointMetadata) -> bool {
    match mj_checkpoint::archive::checkpoint_archive_uses_origin_delta(&checkpoint.archive_path) {
        Ok(uses_origin_delta) => uses_origin_delta,
        // Fail closed when an archive file exists on disk and cannot be read;
        // return false only if confirmed absent so synthetic unit tests with
        // non-existent paths continue to work.
        Err(_) => checkpoint.archive_path.try_exists().unwrap_or(true),
    }
}

pub fn archive_protects_owned_sessions(
    state: &mj_core::state::State,
    session_id: &str,
) -> Result<bool> {
    if state.owns_environment(session_id).is_none() {
        return Ok(true);
    }
    if state.owns_environment(session_id) == Some(true)
        && mj_store::database::load_subagent(session_id)?
            .is_some_and(|child| child.resume_with_parent)
    {
        return Ok(true);
    }
    let peers = mj_store::database::bound_environment_member_ids(session_id)?;
    // Any child outside this environment is not deleted by the parent's archive
    // teardown, so its `subagent_sessions.parent_session_id` FK still requires
    // the parent row to remain intact until that child is removed first.
    Ok(mj_store::database::list_subagents(session_id)?
        .into_iter()
        .any(|child| !peers.contains(&child.child_session_id)))
}

/// Apply the archive job's ownership protections to the age-based candidates.
fn eligible_sessions_to_archive_from_state(
    state: &mj_core::state::State,
    now: DateTime<Utc>,
    older_than_days: u32,
) -> Result<Vec<String>> {
    let mut eligible = Vec::new();
    for id in sessions_ready_to_archive_from_state(state, now, older_than_days) {
        if !archive_protects_owned_sessions(state, &id)? {
            eligible.push(id);
        }
    }
    Ok(eligible)
}

pub struct ArchiveSelection {
    pub ready: Vec<String>,
    pub borrowed_children: BTreeSet<String>,
    pub unindexed: Vec<String>,
}

/// Select the sessions the archive job may remove, including its history-index gate.
pub fn select_sessions_to_archive_from_state(
    state: &mj_core::state::State,
    now: DateTime<Utc>,
    older_than_days: u32,
) -> Result<ArchiveSelection> {
    let candidates = eligible_sessions_to_archive_from_state(state, now, older_than_days)?;
    select_sessions_to_archive_with(state, candidates, indexed_with_messages)
}

fn select_sessions_to_archive_with(
    state: &mj_core::state::State,
    candidates: Vec<String>,
    check_indexed: impl FnOnce(&[String]) -> Result<BTreeSet<String>>,
) -> Result<ArchiveSelection> {
    let borrowed_children: BTreeSet<String> = candidates
        .iter()
        .filter(|id| state.owns_environment(id) == Some(false))
        .cloned()
        .collect();
    let top_level: Vec<String> = candidates
        .iter()
        .filter(|id| !borrowed_children.contains(*id))
        .cloned()
        .collect();
    let indexed = if top_level.is_empty() {
        BTreeSet::new()
    } else {
        check_indexed(&top_level)?
    };
    let mut ready = Vec::new();
    let mut unindexed = Vec::new();
    for id in candidates {
        if borrowed_children.contains(&id) || indexed.contains(&id) {
            ready.push(id);
        } else {
            unindexed.push(id);
        }
    }
    Ok(ArchiveSelection {
        ready,
        borrowed_children,
        unindexed,
    })
}

pub fn sessions_ready_to_archive_from_state(
    state: &mj_core::state::State,
    now: DateTime<Utc>,
    older_than_days: u32,
) -> Vec<String> {
    let sessions = &state.sessions;
    let subagents = &state.subagents;
    let cutoff = now - chrono::Duration::days(i64::from(older_than_days));
    let aged = |session_id: &String| {
        sessions.get(session_id).is_some_and(|record| {
            let checkout = state.checkout(session_id).ok();
            let is_managed_worktree = checkout.as_ref().is_some_and(|checkout| {
                matches!(
                    checkout.effective(),
                    mj_core::state::Checkout::ManagedWorktree { worktree, .. }
                        if worktree.kind == mj_core::state::ManagedCheckoutKind::Worktree
                )
            });
            let is_legacy_managed_worktree = is_managed_worktree
                && !record
                    .checkpoint
                    .as_deref()
                    .is_some_and(checkpoint_may_be_origin_delta);
            // Preserve the historical child rule: its copied raw path counted
            // as a raw checkout, even when the parent owns a managed clone.
            let has_raw_path = checkout.as_ref().is_some_and(|checkout| {
                checkout.project_directory().is_some()
                    && matches!(
                        checkout,
                        mj_core::state::Checkout::Attached { .. }
                            | mj_core::state::Checkout::Borrowed { .. }
                    )
            });
            record.state == mj_core::state::SessionState::Stopped
                && parse_time(&record.updated_at).is_some_and(|updated| updated <= cutoff)
                && (is_legacy_managed_worktree
                    || has_raw_path
                    || record
                        .checkpoint
                        .as_ref()
                        .zip(record.publication.as_ref())
                        .is_some_and(|(checkpoint, publication)| {
                            publication.checkpoint_sha256 == checkpoint.sha256
                                && publication.state == mj_core::state::PublicationState::Published
                                && !publication.dirty
                                && !publication.stashed
                        }))
        })
    };
    let selected: BTreeSet<String> = sessions
        .keys()
        .filter(|session_id| aged(session_id))
        .filter(|session_id| {
            subagents
                .values()
                .filter(|child| &&child.parent_session_id == session_id)
                // A child whose record is already gone holds nothing open.
                .filter(|child| sessions.contains_key(&child.child_session_id))
                .all(|child| aged(&child.child_session_id))
        })
        .cloned()
        .collect();
    let mut ordered: Vec<String> = selected.iter().cloned().collect();
    ordered.sort_by_key(|session_id| std::cmp::Reverse(ancestor_depth(session_id, subagents)));
    ordered
}

/// How many sub-agent parents a session has above it. Deeper sessions are
/// archived first so a parent never tears down a child the pass still has to
/// visit.
fn ancestor_depth(
    session_id: &str,
    subagents: &mj_core::snapshot_map::SnapshotMap<String, mj_core::subagent::SubagentMetadata>,
) -> usize {
    let mut depth = 0;
    let mut current = session_id;
    // Bounded by the map: a cycle cannot outlive one pass over every entry.
    while let Some(parent) = subagents
        .get(current)
        .map(|child| child.parent_session_id.as_str())
    {
        depth += 1;
        if depth > subagents.len() {
            break;
        }
        current = parent;
    }
    depth
}

/// How much disk Mjolnir's own copies of sessions use, and how much an
/// `archive_after_days` value would free. "Mjolnir's own copy" is the
/// checkpoint archive plus the session's image attachments; the conversation
/// itself lives in the SessionWiki index and is not counted, because archiving
/// keeps it. The type lives in `mj-core` so the terminal UI can name it too.
pub use mj_core::state::ArchiveSpacePreview;

/// The space every session uses now and, when `older_than_days` is set, the
/// space archiving after that many days would reclaim.
///
/// The reclaim figure uses the archive job's exact selection rule, including
/// ownership protection and the history-index check for sessions that own
/// their environment. Borrowed-environment children are exempt from that check.
///
/// Walks the filesystem, so callers on the async runtime must run it in a
/// blocking task.
pub fn archive_space_preview(
    older_than_days: Option<u32>,
    eligible: impl FnOnce(
        &mj_core::config::Config,
        &mj_core::state::State,
        DateTime<Utc>,
        u32,
    ) -> Result<Vec<String>>,
) -> Result<ArchiveSpacePreview> {
    let (config, state) =
        load_config_and_state().context("load the session records to size their storage")?;
    archive_space_over_state_with(
        &mj_core::config::DataLayout::current().sessions_dir(),
        &state,
        Utc::now(),
        older_than_days,
        |state, now, days| eligible(&config, state, now, days),
    )
}

/// Size archives using a State view so borrowed checkout owners remain visible.
#[cfg(test)]
fn archive_space_over_state(
    sessions_root: &Path,
    state: &mj_core::state::State,
    now: DateTime<Utc>,
    older_than_days: Option<u32>,
) -> Result<ArchiveSpacePreview> {
    archive_space_over_state_with(
        sessions_root,
        state,
        now,
        older_than_days,
        |state, now, days| {
            select_sessions_to_archive_from_state(state, now, days).map(|selection| selection.ready)
        },
    )
}

fn archive_space_over_state_with(
    sessions_root: &Path,
    state: &mj_core::state::State,
    now: DateTime<Utc>,
    older_than_days: Option<u32>,
    eligible: impl FnOnce(&mj_core::state::State, DateTime<Utc>, u32) -> Result<Vec<String>>,
) -> Result<ArchiveSpacePreview> {
    let sessions = &state.sessions;
    let mut preview = ArchiveSpacePreview {
        sessions: sessions.len(),
        bytes: sessions
            .iter()
            .map(|(session_id, record)| session_bytes(sessions_root, session_id, record))
            .sum(),
        reclaimable_sessions: 0,
        reclaimable_bytes: 0,
    };
    if let Some(days) = older_than_days {
        let aged = eligible(state, now, days)?;
        preview.reclaimable_sessions = aged.len();
        preview.reclaimable_bytes = aged
            .iter()
            .filter_map(|session_id| {
                sessions
                    .get(session_id)
                    .map(|record| session_bytes(sessions_root, session_id, record))
            })
            .sum();
    }
    Ok(preview)
}

/// The sizing itself, over given records and a sessions directory.
#[cfg(test)]
fn archive_space_over(
    sessions_root: &Path,
    sessions: &mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
    subagents: &mj_core::snapshot_map::SnapshotMap<String, mj_core::subagent::SubagentMetadata>,
    now: DateTime<Utc>,
    older_than_days: Option<u32>,
) -> ArchiveSpacePreview {
    let state = mj_core::state::State {
        sessions: sessions.clone(),
        subagents: subagents.clone(),
        environment_owners: sessions.keys().map(|id| (id.clone(), id.clone())).collect(),
        ..mj_core::state::State::default()
    };
    archive_space_over_state_with(
        sessions_root,
        &state,
        now,
        older_than_days,
        |state, now, days| {
            let candidates = sessions_ready_to_archive_from_state(state, now, days);
            select_sessions_to_archive_with(state, candidates, |top_level| {
                Ok(top_level.iter().cloned().collect())
            })
            .map(|selection| selection.ready)
        },
    )
    .unwrap()
}

/// What archiving one session would free: its checkpoint archive and its
/// attachments. Anything already missing counts as zero.
fn session_bytes(sessions_root: &Path, session_id: &str, record: &SessionRecord) -> u64 {
    let checkpoint = record
        .checkpoint
        .as_ref()
        .and_then(|checkpoint| std::fs::metadata(&checkpoint.archive_path).ok())
        .filter(|metadata| metadata.is_file())
        .map(|metadata| metadata.len())
        .unwrap_or(0);
    let attachments = sessions_root
        .join(session_id)
        .join(mj_core::attachment::ATTACHMENT_DIR);
    let attachments = crate::import::claude::directory_size(&attachments).unwrap_or(0);
    checkpoint.saturating_add(attachments)
}

/// Which of `session_ids` the index holds under this instance's own key, with
/// at least one message and not already archived.
///
/// This is the gate the archive job will not cross: Mjolnir only deletes its
/// own copy of a conversation SessionWiki has actually stored. Runs SQLite
/// work, so callers on the async runtime wrap it in `spawn_blocking`.
pub fn indexed_with_messages(session_ids: &[String]) -> Result<BTreeSet<String>> {
    let Some(connection) = readable_index()? else {
        // An index this daemon cannot read holds nothing it may act on, and
        // the archive job deletes data, so it must find nothing here.
        return Ok(BTreeSet::new());
    };
    let sessions_dir = mj_core::config::DataLayout::current().sessions_dir();
    let mut indexed = BTreeSet::new();
    for session_id in session_ids {
        let key = format!("{}/{session_id}", sessions_dir.display());
        let rows = sessionwiki::index::resolve(&connection, session_id)
            .context("look up a stopped session in the SessionWiki index")?;
        if rows
            .iter()
            .any(|row| row.tool == TOOL && row.path == key && row.msg_count > 0 && !row.archived)
        {
            indexed.insert(session_id.clone());
        }
    }
    Ok(indexed)
}

fn open_readonly() -> Result<rusqlite::Connection> {
    sessionwiki::index::open_readonly().context("open the SessionWiki index")
}

/// The one row an id names exactly. `resolve` matches prefixes, which is right
/// for a person typing and wrong for a client passing an id back.
fn row_by_id(
    connection: &rusqlite::Connection,
    id: &str,
) -> Result<Option<sessionwiki::index::SessionRow>> {
    Ok(sessionwiki::index::resolve(connection, id)
        .context("look up an indexed session")?
        .into_iter()
        .find(|row| row.session_id == id))
}

/// Explicit IDs obey the same visibility rule as search results: a child
/// found by standalone SessionWiki sync is hidden as though it were absent.
fn visible_row_by_id(
    connection: &rusqlite::Connection,
    id: &str,
    ownership: &top_level::Snapshot,
    cache: &crate::import::NativeScanCache,
) -> Result<Option<sessionwiki::index::SessionRow>> {
    let Some(row) = row_by_id(connection, id)? else {
        return Ok(None);
    };
    if top_level::is_child(&row, ownership, cache)? {
        Ok(None)
    } else {
        Ok(Some(row))
    }
}

fn wiki_row(
    row: sessionwiki::index::SessionRow,
    snippet: Option<String>,
    live: &BTreeSet<String>,
) -> WikiRow {
    // Only this daemon's own sessions can be live here, and only under the key
    // shape the adapter writes: the checkpoint directory and the session id.
    let hel_session_id = (row.tool == TOOL)
        .then(|| row.path.rsplit('/').next().unwrap_or_default().to_owned())
        .filter(|session_id| live.contains(session_id));
    let native_id = sessionwiki::index::native_id_of(&row.path);
    WikiRow {
        id: row.session_id,
        tool: row.tool,
        project: row.project,
        title: row.title,
        started: row.started,
        msgs: row.msg_count,
        preview: row.preview,
        archived: row.archived,
        native_id,
        snippet,
        hel_session_id,
        // Filled in by `fill_session_tags` from the index's own tags; the row
        // itself does not carry them.
        target: None,
        profile: None,
        harness: None,
    }
}

/// The project a restored session should open.
///
/// A Mjolnir session runs in a managed worktree under the repository it was
/// started from, and that worktree is gone once the session is archived. The
/// repository above it is what the user still has, so a worktree path is
/// reduced to it. Any other path is used as it stands, and a path that no
/// longer exists is left for the caller to replace.
fn project_directory_of(project: &str) -> Option<PathBuf> {
    if project.trim().is_empty() {
        return None;
    }
    let path = PathBuf::from(project);
    let repository = path
        .ancestors()
        .find(|ancestor| ancestor.file_name().is_some_and(|name| name == ".mj"))
        .and_then(std::path::Path::parent)
        .map(std::path::Path::to_path_buf)
        .unwrap_or(path);
    repository.is_dir().then_some(repository)
}

/// Rebuild an indexed transcript as a canonical snapshot.
///
/// The snapshot is only ever read by the compaction pipeline, which wants
/// turns: a user message opens a turn and assistant and tool items attach to
/// it. Messages before the first user message therefore have nowhere to go and
/// are dropped, and a session with no user message at all cannot be restored.
fn snapshot_of(
    session: &sessionwiki::model::Session,
) -> Result<mj_core::archive::CanonicalSessionSnapshot> {
    use mj_core::archive::{
        CanonicalExecutionState, CanonicalSessionSnapshot, CanonicalSessionState,
        CanonicalTranscriptBody, CanonicalTranscriptItem,
    };

    let started_ms = session
        .started
        .map(|time| time.timestamp_millis())
        .unwrap_or_default();
    let mut transcript: Vec<CanonicalTranscriptItem> = Vec::new();
    for message in &session.messages {
        let text = message.text.trim();
        if text.is_empty() {
            continue;
        }
        // Compaction attaches assistant and tool items to the open turn, so an
        // item before the first user message would be dropped anyway.
        if transcript.is_empty() && message.role != Role::User {
            continue;
        }
        let position = transcript.len() as u64 + 1;
        let body = match message.role {
            Role::User => CanonicalTranscriptBody::User {
                content: vec![serde_json::json!({"type": "text", "text": text})],
            },
            Role::Assistant => CanonicalTranscriptBody::Agent {
                chunks: vec![serde_json::json!({
                    "content": {"type": "text", "text": text}
                })],
                streaming: false,
            },
            // New indexes retain the shared projection; legacy rows contain only a title.
            Role::Tool => {
                let (call, terminal_outputs) = mj_transcript::summary::indexed_tool_call(
                    text,
                    &format!("wiki-tool-{position}"),
                );
                CanonicalTranscriptBody::Tool {
                    call,
                    terminal_outputs,
                    terminal_refs: Vec::new(),
                    presentation: None,
                }
            }
        };
        let created_at_ms = message
            .ts
            .map(|time| time.timestamp_millis())
            .unwrap_or(started_ms);
        transcript.push(CanonicalTranscriptItem {
            stable_id: format!("wiki-{position}"),
            position,
            // The validator wants an ordinal on agent messages and on nothing
            // else; one event per item makes the item's own position right.
            latest_content_event_ordinal: matches!(body, CanonicalTranscriptBody::Agent { .. })
                .then_some(position),
            created_at_ms,
            last_changed_at_ms: created_at_ms,
            body,
        });
    }
    anyhow::ensure!(
        !transcript.is_empty(),
        "the archived session has no prompt to restore from"
    );

    let event_frontier = transcript.len() as u64;
    let last_activity_at_ms = transcript.last().map(|item| item.last_changed_at_ms);
    Ok(CanonicalSessionSnapshot {
        uncertain_steering: None,
        command_ledger: None,
        assessment_state: None,
        notification_stack: None,
        native_use_evidence: None,
        pending_prompt_context: None,
        event_frontier,
        // Not a relay frontier, so there is no recorded digest to carry. It has
        // to be a well-formed non-genesis digest, and deriving it from the
        // session makes two restores of one session agree.
        event_frontier_digest: {
            use sha2::Digest;
            mj_core::hex::lower_hex(sha2::Sha256::digest(
                format!("sessionwiki:{}", session.id).as_bytes(),
            ))
        },
        session: CanonicalSessionState {
            execution: CanonicalExecutionState::Idle,
            last_activity_at_ms,
            session_title: Some(session.title.clone()).filter(|title| !title.trim().is_empty()),
            configuration: Default::default(),
        },
        transcript,
        queued_prompts: Vec::new(),
        mailbox: None,
    })
}

// ---------------------------------------------------------------------------
// Continuing an indexed session
// ---------------------------------------------------------------------------

/// What continuing one indexed session means.
///
/// An agent that found a session with SessionWiki should not have to know
/// whose session it was, so the branch lives here and `mj resume --wiki` takes
/// it on the agent's behalf.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum WikiContinuation {
    /// A Mjolnir session this daemon still has a record of: resume it.
    Resume { session_id: String },
    /// A Mjolnir session whose record the archive job destroyed: start a new
    /// session seeded with a compacted hand-off.
    Restore { wiki_id: String },
    /// Another tool's session: import it, then resume what the import made.
    Import {
        harness: HarnessKind,
        native_session_id: String,
    },
}

/// How to continue the indexed session a row describes.
///
/// Pure over the row so the branch can be tested without an index:
/// `path` is the row's stored path and `has_record` says whether controller
/// state still holds a session with this id.
pub fn wiki_continuation(
    wiki_id: &str,
    tool: &str,
    path: &Path,
    has_record: bool,
) -> Result<WikiContinuation> {
    if tool == TOOL {
        // `MjolnirAdapter::parse_key` names the session by its own Mjolnir id,
        // so a Mjolnir row's SessionWiki id is the session id.
        return Ok(match has_record {
            true => WikiContinuation::Resume {
                session_id: wiki_id.to_owned(),
            },
            false => WikiContinuation::Restore {
                wiki_id: wiki_id.to_owned(),
            },
        });
    }
    let harness = harness_tools::harness_for_tool(tool)
        .with_context(|| format!("Mjolnir cannot continue a {tool} session"))?;
    if let Some(reason) = crate::import::native_source_import_issue(harness, path) {
        anyhow::bail!("{reason}");
    }
    let native_session_id = crate::import::native_session_id_from_path(harness, path)
        .with_context(|| {
            format!(
                "no {tool} session id in the indexed path {}",
                path.display()
            )
        })?;
    Ok(WikiContinuation::Import {
        harness,
        native_session_id,
    })
}

/// What one indexed session is, as far as continuing it is concerned.
///
/// Read through [`wiki_session`]; the daemon serves it for `mj resume --wiki`
/// and for `mj sessions --session` when the id names no Mjolnir session.
pub fn wiki_session(
    wiki_id: &str,
    known_sessions: &BTreeSet<String>,
) -> Result<Option<WikiSessionInfo>> {
    let Some(connection) = readable_index()? else {
        return Ok(None);
    };
    let ownership = top_level::current_snapshot()?;
    let cache = crate::import::NativeScanCache::shared();
    wiki_session_from(&connection, wiki_id, known_sessions, &ownership, &cache)
}

fn wiki_session_from(
    connection: &rusqlite::Connection,
    wiki_id: &str,
    known_sessions: &BTreeSet<String>,
    ownership: &top_level::Snapshot,
    cache: &crate::import::NativeScanCache,
) -> Result<Option<WikiSessionInfo>> {
    let Some(row) = visible_row_by_id(connection, wiki_id, ownership, cache)? else {
        return Ok(None);
    };
    let is_mjolnir = row.tool == TOOL;
    let mjolnir_session_id = is_mjolnir.then(|| row.session_id.clone());
    let has_record = mjolnir_session_id
        .as_deref()
        .is_some_and(|session_id| known_sessions.contains(session_id));
    let status = match (is_mjolnir, has_record) {
        (false, _) => WikiSessionStatus::Native,
        (true, true) => WikiSessionStatus::Mine,
        (true, false) => WikiSessionStatus::Archived,
    };
    let tags = match is_mjolnir {
        true => tags::read(connection, &[row.session_id.as_str()])
            .context("read the indexed session metadata")?
            .remove(&row.session_id)
            .unwrap_or_default(),
        false => tags::MjTags::default(),
    };
    // Only an archived row is continued by restoring its transcript, and a
    // restore needs a prompt to open the first turn.
    let nothing_to_restore = status == WikiSessionStatus::Archived
        && !has_prompt(
            &sessionwiki::index::session_from_index(connection, &row)
                .context("read an indexed session")?,
        );
    let harness = tags
        .harness
        .as_deref()
        .and_then(|id| id.parse::<HarnessKind>().ok())
        .or_else(|| {
            (!is_mjolnir)
                .then(|| harness_tools::harness_for_tool(&row.tool))
                .flatten()
        });
    Ok(Some(WikiSessionInfo {
        wiki_id: row.session_id,
        tool: row.tool,
        path: PathBuf::from(row.path),
        status,
        mjolnir_session_id,
        profile_id: tags.profile,
        target_template_id: tags.target,
        harness,
        title: row.title,
        project: row.project,
        nothing_to_restore,
    }))
}

/// Whether an indexed transcript holds a prompt, which is what
/// [`snapshot_of`] needs to open a turn.
fn has_prompt(session: &sessionwiki::model::Session) -> bool {
    session
        .messages
        .iter()
        .any(|message| message.role == Role::User && !message.text.trim().is_empty())
}

#[cfg(test)]
mod tests {
    use std::collections::BTreeMap;
    use std::path::Path;

    /// The dispatch `mj resume --wiki` takes, over rows built by hand: the
    /// branch has to be right without an index behind it.
    mod continuation {
        use super::super::{WikiContinuation, wiki_continuation};
        use mj_core::config::HarnessKind;
        use std::path::Path;

        #[test]
        fn a_claude_code_row_is_imported_with_the_uuid_from_its_path() {
            let path = Path::new(
                "/home/user/.claude/projects/-home-user-app/7f3a1c20-0b11-4a55-9e0d-2c8a5d6f1b44.jsonl",
            );
            assert_eq!(
                wiki_continuation("abc123", "claude-code", path, false).unwrap(),
                WikiContinuation::Import {
                    harness: HarnessKind::Claude,
                    native_session_id: "7f3a1c20-0b11-4a55-9e0d-2c8a5d6f1b44".to_owned(),
                }
            );
        }

        /// A Codex rollout's file name is a timestamp and the thread UUID, so
        /// the stem alone is not the id `mj import codex --session` takes.
        #[test]
        fn a_codex_row_preserves_literal_source_and_archived_rollout_ids() {
            let directory = tempfile::tempdir().unwrap();
            let id = "7F3A1C20-0B11-4A55-9E0D-2C8A5D6F1B44";
            let path = directory
                .path()
                .join(format!("rollout-2026-09-18T09-15-00-{id}.jsonl"));
            let from_id = |id: &str| WikiContinuation::Import {
                harness: HarnessKind::Codex,
                native_session_id: id.to_owned(),
            };
            for path in [&path, &path.with_extension("jsonl.zst")] {
                assert_eq!(
                    wiki_continuation("abc123", "codex", path, false).unwrap(),
                    from_id(id)
                );
            }
            std::fs::write(
                &path,
                r#"{"type":"session_meta","payload":{"id":"Literal-ID","session_id":"parent"}}"#,
            )
            .unwrap();
            assert_eq!(
                wiki_continuation("abc123", "codex", &path, false).unwrap(),
                from_id("Literal-ID")
            );
        }

        #[test]
        fn searchable_native_rows_without_an_importable_source_cannot_continue() {
            for (tool, path, reason) in [
                (
                    "antigravity",
                    "/home/.gemini/antigravity/brain/ID",
                    "Antigravity IDE",
                ),
                ("dsh", "/home/.dsh/sessions/project/ID", "DSH CLI store"),
                (
                    "opencode",
                    "/home/opencode/storage/session/project/ID.json",
                    "migrating",
                ),
            ] {
                let error = wiki_continuation("abc123", tool, Path::new(path), false).unwrap_err();
                assert!(error.to_string().contains(reason), "{error}");
            }
            let path = Path::new(
                "/home/user/.codex/thread_history_1.sqlite\u{1f}7F3A1C20-0B11-4A55-9E0D-2C8A5D6F1B44",
            );
            let error = wiki_continuation("abc123", "codex", path, false).unwrap_err();
            assert!(
                error
                    .to_string()
                    .contains("only import Codex sessions with a rollout log")
            );
        }
    }

    use mj_checkpoint::archive::{
        ArchiveInput, BundleManifest, CanonicalExecutionState, CanonicalSessionSnapshot,
        CanonicalSessionState, CanonicalTranscriptBody, CanonicalTranscriptItem, SessionManifest,
        TargetManifest, write_archive_atomic,
    };

    use super::*;

    fn wiki_session_for_test(
        wiki_id: &str,
        known_sessions: &BTreeSet<String>,
    ) -> Result<Option<WikiSessionInfo>> {
        let connection = open_readonly()?;
        wiki_session_from(
            &connection,
            wiki_id,
            known_sessions,
            &top_level::Snapshot::default(),
            &crate::import::NativeScanCache::new(),
        )
    }

    fn query_rows_for_test(
        query: &str,
        limit: usize,
        include_tool_matches: bool,
    ) -> Result<Vec<WikiRow>> {
        query_rows_with_snapshot_for_test(
            query,
            limit,
            include_tool_matches,
            &top_level::Snapshot::default(),
        )
    }

    fn query_rows_with_snapshot_for_test(
        query: &str,
        limit: usize,
        include_tool_matches: bool,
        ownership: &top_level::Snapshot,
    ) -> Result<Vec<WikiRow>> {
        let connection = open_readonly()?;
        query_rows_from(
            &connection,
            query,
            limit,
            &BTreeSet::new(),
            include_tool_matches,
            &mut top_level::QueryVisibility::new(ownership, &crate::import::NativeScanCache::new()),
        )
    }

    #[test]
    fn listing_sessions_works_while_the_tokenizer_migrates_but_searching_asks_to_retry() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        tags::testing::index_row(&connection, "listed", TOOL);
        sessionwiki::index::set_tokenizer_spec(&connection, "trigram").unwrap();
        let snapshot = top_level::Snapshot::default();
        let cache = crate::import::NativeScanCache::new();
        let mut visibility = top_level::QueryVisibility::new(&snapshot, &cache);
        let rows =
            query_rows_from(&connection, "", 10, &BTreeSet::new(), true, &mut visibility).unwrap();
        assert_eq!(rows.len(), 1);
        let error = query_rows_from(
            &connection,
            "listed",
            10,
            &BTreeSet::new(),
            true,
            &mut visibility,
        )
        .unwrap_err();
        assert!(error.to_string().contains("retry shortly"), "{error:#}");
    }

    fn item(position: u64, body: CanonicalTranscriptBody) -> CanonicalTranscriptItem {
        // Only an agent message carries a content ordinal; the snapshot
        // validator rejects one on any other item and demands one here.
        let streamed = matches!(body, CanonicalTranscriptBody::Agent { .. });
        CanonicalTranscriptItem {
            stable_id: format!("item-{position}"),
            position,
            latest_content_event_ordinal: streamed.then_some(position),
            created_at_ms: 1_700_000_000_000 + i64::try_from(position).unwrap(),
            last_changed_at_ms: 1_700_000_000_000 + i64::try_from(position).unwrap(),
            body,
        }
    }

    /// A managed checkpoint with one prompt, one reply, one tool call, and one
    /// thought, which is every transcript shape the adapter decides about.
    fn write_archive(directory: &Path, session_id: &str, frontier: u64) {
        let path = directory.join(format!(
            "{session_id}-{frontier}-archive-{}.hel.zip",
            "0".repeat(32)
        ));
        write_archive_atomic(
            &path,
            &ArchiveInput {
                session: SessionManifest {
                    id: session_id.into(),
                    title: "indexed session".into(),
                    harness_kind: mj_core::config::HarnessKind::Codex,
                    profile_id: "codex".into(),
                    native_session_id: "native-session".into(),
                    created_at: "2026-09-01T00:00:00Z".into(),
                    checkpointed_at: "2026-09-01T01:00:00Z".into(),
                    hel_version: "test".into(),
                    relay_version: "test".into(),
                    adapter_version: "test".into(),
                },
                target: TargetManifest {
                    template_id: "local".into(),
                    target_kind: "local-bare".into(),
                    details: BTreeMap::new(),
                },
                bundle: BundleManifest {
                    id: "project".into(),
                    primary_repository: "project".into(),
                },
                canonical_session: CanonicalSessionSnapshot {
                    uncertain_steering: None,
                    command_ledger: None,
                    assessment_state: None,
                    notification_stack: None,
                    native_use_evidence: None,
                    pending_prompt_context: None,
                    event_frontier: 7,
                    event_frontier_digest: "a".repeat(64),
                    session: CanonicalSessionState {
                        execution: CanonicalExecutionState::Idle,
                        last_activity_at_ms: Some(1_700_000_000_007),
                        session_title: Some("snapshot title".into()),
                        configuration: Default::default(),
                    },
                    transcript: vec![
                        item(
                            1,
                            CanonicalTranscriptBody::User {
                                content: vec![serde_json::json!({
                                    "type": "text",
                                    "text": "index this session"
                                })],
                            },
                        ),
                        item(
                            2,
                            CanonicalTranscriptBody::Thought {
                                chunks: vec![serde_json::json!({
                                    "content": {"type": "text", "text": "pondering"}
                                })],
                                streaming: false,
                            },
                        ),
                        item(
                            3,
                            CanonicalTranscriptBody::Tool {
                                call: serde_json::json!({
                                    "toolCallId": "call-1",
                                    "title": "Edit config.toml",
                                    "kind": "edit",
                                    "status": "completed",
                                    "locations": [{"path": "/old/container/config.toml"}]
                                }),
                                terminal_outputs: Vec::new(),
                                terminal_refs: Vec::new(),
                                presentation: None,
                            },
                        ),
                        item(
                            4,
                            CanonicalTranscriptBody::Agent {
                                chunks: vec![serde_json::json!({
                                    "content": {"type": "text", "text": "done"}
                                })],
                                streaming: false,
                            },
                        ),
                        item(
                            5,
                            CanonicalTranscriptBody::Plan {
                                plan: serde_json::json!({"entries": [{
                                    "content": "zephyr plan step",
                                    "priority": "high",
                                    "status": "in_progress"
                                }]}),
                            },
                        ),
                        item(
                            6,
                            CanonicalTranscriptBody::PlanProposal {
                                proposal_id: "proposal-1".into(),
                                plan: "Approve zephyr plan".into(),
                            },
                        ),
                        item(
                            7,
                            CanonicalTranscriptBody::System {
                                text: "zephyr history unavailable".into(),
                            },
                        ),
                    ],
                    queued_prompts: Vec::new(),
                    mailbox: None,
                },
                native_artifacts: Vec::new(),
                repositories: Vec::new(),
            },
        )
        .unwrap();
    }

    fn adapter(directory: &Path, session_id: &str) -> MjolnirAdapter {
        adapter_with_live(directory, session_id, BTreeMap::new())
    }

    fn adapter_with_live(
        directory: &Path,
        session_id: &str,
        live: BTreeMap<String, i64>,
    ) -> MjolnirAdapter {
        let record = SessionRecord {
            project: None,
            id: session_id.into(),
            ..record_template()
        };
        let mut records: mj_core::snapshot_map::SnapshotMap<String, SessionRecord> =
            [(session_id.to_owned(), record)].into_iter().collect();
        for id in live.keys() {
            records.insert(
                id.clone(),
                SessionRecord {
                    id: id.clone(),
                    ..record_template()
                },
            );
        }
        MjolnirAdapter {
            sessions_dir: directory.to_path_buf(),
            sessions: std::sync::Mutex::new(Sessions {
                records,
                ownership: top_level::Snapshot::default(),
                project_directories: [(
                    session_id.to_owned(),
                    Ok(Some(PathBuf::from("/home/dev/project"))),
                )]
                .into_iter()
                .collect(),
                live,
                activity_error: false,
            }),
            reload: false,
            #[cfg(test)]
            database_path: None,
        }
    }

    fn adapter_for_state(directory: &Path, state: &State, config: &Config) -> MjolnirAdapter {
        let sessions = Sessions {
            records: state.sessions.clone(),
            ownership: top_level::Snapshot::from_state(
                state,
                &crate::database::NativeConversations::new(),
            ),
            project_directories: project_directories_of(state, Some(config)),
            live: BTreeMap::new(),
            activity_error: false,
        };
        MjolnirAdapter {
            sessions_dir: directory.to_path_buf(),
            sessions: std::sync::Mutex::new(sessions),
            reload: false,
            #[cfg(test)]
            database_path: None,
        }
    }

    fn sync_adapter(connection: &mut rusqlite::Connection, source: &Arc<MjolnirAdapter>) {
        let adapter: Box<dyn Adapter> = Box::new(SharedMjolnirAdapter(Arc::clone(source)));
        sessionwiki::index::sync_with(connection, &[adapter], None).unwrap();
    }

    fn indexed_project(connection: &rusqlite::Connection, session_id: &str) -> String {
        connection
            .query_row(
                "SELECT project FROM files WHERE session_id = ?1",
                [session_id],
                |row| row.get(0),
            )
            .unwrap()
    }

    fn indexed_mtime(connection: &rusqlite::Connection, session_id: &str) -> i64 {
        connection
            .query_row(
                "SELECT mtime FROM files WHERE session_id = ?1",
                [session_id],
                |row| row.get(0),
            )
            .unwrap()
    }

    fn bundle_config() -> Config {
        let mut config = Config::default();
        config.bundles.insert(
            "project".into(),
            mj_core::config::ProjectBundle {
                primary_repo: "bifrost".into(),
                repositories: vec![mj_core::config::ProjectRepository {
                    id: "bifrost".into(),
                    github: Some("BrokkAi/bifrost".into()),
                    local: None,
                    destination: PathBuf::from("bifrost"),
                    git_ref: None,
                    mbx_namespace: None,
                }],
            },
        );
        config
    }

    fn bundle_record(session_id: &str) -> SessionRecord {
        SessionRecord {
            id: session_id.into(),
            project_directory: None,
            container_workspace: Some(PathBuf::from(format!("/workspace/{session_id}"))),
            target: Some(Box::new(mj_core::state::TargetLocator::LocalPodman {
                container_id: "test-container".into(),
                workspace_storage: Default::default(),
                borrowed_from: None,
            })),
            ..record_template()
        }
    }

    fn state_with_record(session_id: &str, record: SessionRecord) -> State {
        State {
            sessions: [(session_id.to_owned(), record)].into_iter().collect(),
            environment_owners: [(session_id.to_owned(), session_id.to_owned())]
                .into_iter()
                .collect(),
            ..State::default()
        }
    }

    fn record_template() -> SessionRecord {
        SessionRecord {
            published_mirror_at_ms: None,
            lifecycle_generation_pinned: false,
            oracle_choice: None,
            oracle: true,
            notifications_ignored: false,
            project: None,
            target_runtime: None,
            machine_id: None,
            launch_base: None,
            launch_branch: None,
            checkout: None,
            publication: None,
            build_cache: None,
            container_workspace: None,
            subagents: None,
            create_managed_worktree: None,
            workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
            archived: false,
            id: "0123456789abcdef0123456789abcdef".into(),
            title: "indexed session".into(),
            harness_kind: mj_core::config::HarnessKind::Codex,
            last_profile: "codex".into(),
            staged_aws_profile: None,
            bundle_id: "project".into(),
            project_directory: Some(PathBuf::from("/home/dev/project")),
            managed_worktree: None,
            review: None,
            no_project_memory: false,
            no_github_events: false,
            no_github_credentials: false,
            target_template_id: "local-bare".into(),
            resource_allocation: None,
            additional_mounts: Vec::new(),
            state: mj_core::state::SessionState::Stopped,
            target: None,
            native_session_id: Some("native-session".into()),
            acp_session_title: Some("the harness title".into()),
            session_title_override: None,
            created_at: "2026-09-01T00:00:00Z".into(),
            updated_at: "2026-09-01T01:00:00Z".into(),
            viewed_through_event_ordinal: 0,
            draft_input: String::new(),
            last_error: None,
            dismissed_failure: None,
            failure_generation: 0,
            last_checkpoint_error: None,
            checkpoint: None,
        }
    }

    #[test]
    fn children_have_no_store_keys_metadata_or_pre_destroy_work() {
        let _held = tags::testing::lock();
        let (_index, _connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let parent = "0123456789abcdef0123456789abcdef";
        let child = "fedcba9876543210fedcba9876543210";
        write_archive(directory.path(), parent, 1);
        write_archive(directory.path(), child, 1);
        let source = adapter_with_live(
            directory.path(),
            parent,
            BTreeMap::from([
                (parent.to_owned(), 1_900_000_000),
                (child.to_owned(), 1_900_000_001),
            ]),
        );
        {
            let mut sessions = source.sessions.lock().unwrap();
            sessions.ownership = top_level::Snapshot::for_test(BTreeSet::from([child.to_owned()]));
            sessions.records.insert(
                child.to_owned(),
                SessionRecord {
                    id: child.into(),
                    ..record_template()
                },
            );
        }
        let store = source.store().unwrap();
        assert_eq!(store.keys.len(), 1);
        assert_eq!(store.keys[0].0, source.key_for(parent));
        assert_eq!(store.files.len(), 1);
        assert_eq!(
            source.indexed_tags().keys().cloned().collect::<Vec<_>>(),
            [parent]
        );
        assert_eq!(
            unindexed(&source, &[parent.to_owned(), child.to_owned()]).unwrap(),
            [parent]
        );
        assert!(
            source
                .parse_key(&source.key_for(child))
                .unwrap_err()
                .to_string()
                .contains("sub-agent")
        );
        // Stopped children are excluded as well, even when their checkpoint remains.
        source.sessions.lock().unwrap().live.clear();
        assert_eq!(source.store().unwrap().keys.len(), 1);
    }

    #[test]
    fn the_newest_checkpoint_of_each_session_is_one_indexed_key() {
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        write_archive(directory.path(), session_id, 1);
        write_archive(directory.path(), session_id, 7);
        let adapter = adapter(directory.path(), session_id);

        let store = adapter.store().expect("the adapter is a shared store");
        let key = format!("{}/{session_id}", directory.path().display());
        assert_eq!(
            store
                .keys
                .iter()
                .map(|(key, _)| key.as_str())
                .collect::<Vec<_>>(),
            vec![key.as_str()]
        );
        assert!(!store.had_error);
        assert_eq!(store.files.len(), 1);
        assert!(
            store.files[0]
                .file_name()
                .unwrap()
                .to_str()
                .unwrap()
                .contains("-7-archive-"),
            "the newest checkpoint is the one indexed: {:?}",
            store.files[0]
        );
        assert_eq!(
            adapter.reconcile_scope(),
            Some(format!("{}/", directory.path().display()))
        );

        let session = sessionwiki::adapters::parse_session_key(&adapter, &key).unwrap();
        assert_eq!(session.id, session_id);
        assert_eq!(session.tool, "mjolnir");
        assert_eq!(session.path, PathBuf::from(&key));
        assert_eq!(session.project, "/home/dev/project");
        assert_eq!(session.title, "the harness title");
        assert!(!session.subagent);
        assert_eq!(
            session.messages.iter().map(|m| m.role).collect::<Vec<_>>(),
            vec![
                Role::User,
                Role::Assistant,
                Role::Tool,
                Role::Assistant,
                Role::Assistant,
                Role::Assistant,
                Role::Tool
            ]
        );
        assert_eq!(session.messages[0].text, "index this session");
        assert_eq!(session.messages[1].text, "pondering");
        assert_eq!(
            session.messages[2].text,
            "→ edit(Edit config.toml) ⇒ ok · 0 lines"
        );
        assert_eq!(session.messages[3].text, "done");
        assert_eq!(session.messages[4].text, "[running] zephyr plan step");
        assert_eq!(session.messages[5].text, "Approve zephyr plan");
        assert_eq!(session.messages[6].text, "zephyr history unavailable");
    }

    #[test]
    fn stopped_mirror_and_legacy_transcripts_are_discovered_and_rendered() {
        let _held = tags::testing::lock();
        let directory = tempfile::tempdir().unwrap();
        let mirror = "cdef0123456789abcdef0123456789ab";
        let legacy = "abcdef0123456789abcdef0123456789";
        let mirror_record = SessionRecord {
            id: mirror.into(),
            published_mirror_at_ms: Some(1_700_000_000_000),
            lifecycle_generation_pinned: false,
            ..record_template()
        };
        let legacy_record = SessionRecord {
            id: legacy.into(),
            ..record_template()
        };
        let database = directory.path().join("wiki-test.sqlite3");
        crate::database::save_session_to(&database, &mirror_record).unwrap();
        let mut projection = mj_core::state::MaterializedSession::empty(mirror);
        projection.last_activity_at_ms = Some(1_900_000_000_000);
        projection.applied_event_ordinal = 1;
        projection.applied_event_digest = "a".repeat(64);
        projection
            .transcript
            .push(Arc::new(mj_core::state::TranscriptItem {
                stable_id: "mirror-prompt".into(),
                position: 1,
                latest_content_event_ordinal: None,
                created_at_ms: 1000,
                last_changed_at_ms: 1000,
                body: TranscriptBody::User {
                    content: vec![json!({"type":"text","text":"mirror conversation"})],
                },
            }));
        crate::database::save_materialized_session_to(&database, &projection).unwrap();
        write_archive(directory.path(), legacy, 1);
        let state = State {
            sessions: [
                (mirror.to_owned(), mirror_record),
                (legacy.to_owned(), legacy_record),
            ]
            .into_iter()
            .collect(),
            environment_owners: [
                (mirror.to_owned(), mirror.to_owned()),
                (legacy.to_owned(), legacy.to_owned()),
            ]
            .into_iter()
            .collect(),
            ..State::default()
        };
        let activity = crate::database::load_transcribed_session_activity_from(&database).unwrap();
        let sessions = Sessions {
            records: state.sessions.clone(),
            ownership: top_level::Snapshot::from_state(
                &state,
                &crate::database::NativeConversations::new(),
            ),
            project_directories: project_directories_of(&state, None),
            live: activity
                .into_iter()
                .map(|(id, time)| (id, time.unwrap_or_default() / 1000))
                .collect(),
            activity_error: false,
        };
        let source = MjolnirAdapter {
            sessions_dir: directory.path().into(),
            sessions: std::sync::Mutex::new(sessions),
            reload: false,
            database_path: Some(database),
        };
        let store = source.store().unwrap();
        assert!(
            store
                .keys
                .iter()
                .any(|(key, _)| key == &source.key_for(mirror))
        );
        assert!(
            store
                .keys
                .iter()
                .any(|(key, _)| key == &source.key_for(legacy))
        );
        let mirror_session = source.parse_key(&source.key_for(mirror)).unwrap();
        assert_eq!(mirror_session.messages[0].text, "mirror conversation");
        let legacy_session = source.parse_key(&source.key_for(legacy)).unwrap();
        assert_eq!(legacy_session.messages[0].text, "index this session");
    }

    #[test]
    fn tool_retention_preserves_wiki_summary_and_compacts_raw_details() {
        use agent_client_protocol::v1::schema::SessionUpdate;
        use mj_core::relay::{RelayEvent, RelayObservation, relay_event_digest};
        use mj_core::state::{MaterializedSession, TranscriptItem};
        use mj_transcript::projection::{apply_committed_projection_event, project_relay_event};
        use mj_transcript::transcript::compact_tool_call_for_retention;

        fn relay(session: &mut MaterializedSession, observation: RelayObservation) {
            let mut event = RelayEvent {
                format: mj_core::relay::RELAY_EVENT_FORMAT_V1,
                ordinal: session.applied_event_ordinal + 1,
                previous_digest: session.applied_event_digest.clone(),
                digest: String::new(),
                recorded_at_ms: 1234,
                command_id: None,
                observation,
            };
            event.digest = relay_event_digest(&event).unwrap();
            let mutation = project_relay_event(session, &event).unwrap().mutation;
            apply_committed_projection_event(session, &event, mutation).unwrap();
        }

        for (status, terminal_exit, raw_exit, lines) in [
            ("failed", None, None, 3),
            ("completed", Some(101), None, 6),
            ("completed", None, Some(101), 3),
        ] {
            let mut projection = MaterializedSession::empty("retained-tool");
            let mut content = vec![
                json!({"type":"content","content":{"type":"text","text":
                    format!("  \n  error[E0063]: missing field  \n{}", "x".repeat(96 * 1024))}}),
                json!({"type":"diff","path":"src\\new.rs","newText":"new line\n"}),
                json!({"type":"diff","path":"src/unchanged.rs","newText":"",
                "_meta":{(mj_core::diff::DIFF_PATCH_META_KEY):{
                    "text":"", "insertions":0, "deletions":0, "truncated":true
                }}}),
            ];
            if terminal_exit.is_some() {
                content.push(json!({"type":"terminal","terminalId":"term-1"}));
            }
            let call = json!({
                "toolCallId": "call-9",
                "title": "cargo test",
                "kind": "execute",
                "status": "in_progress",
                "content": content,
                "rawInput": {"command": format!("cargo test {}", "x".repeat(96 * 1024))},
                "rawOutput": {"exit_code": raw_exit, "diagnostics": "x".repeat(96 * 1024)},
                "_meta": {"extra": "large payload"},
            });
            relay(
                &mut projection,
                RelayObservation::SessionUpdate {
                    update: Box::new(SessionUpdate::ToolCall(
                        serde_json::from_value(call).unwrap(),
                    )),
                },
            );
            let TranscriptBody::Tool {
                presentation: Some(pending),
                ..
            } = &projection.transcript[0].body
            else {
                panic!("missing pending presentation")
            };
            assert!(!pending.source.is_empty());
            assert_eq!(pending.output_line_count, None);

            relay(&mut projection, RelayObservation::SessionUpdate {
                update: Box::new(serde_json::from_value(json!({
                    "sessionUpdate": "tool_call_update", "toolCallId": "call-9", "status": status,
                })).unwrap()),
            });
            if terminal_exit.is_some() {
                let old = projected_transcript(&projection);
                assert!(old.messages[0].text.contains(" ⇒ ok · "));
                relay(
                    &mut projection,
                    RelayObservation::TerminalOutput {
                        terminal_id: "term-1".into(),
                        output: "stdout\nstderr".into(),
                        truncated: false,
                        exit_code: terminal_exit,
                        signal: None,
                    },
                );
            }
            let TranscriptBody::Tool {
                presentation: Some(settled),
                ..
            } = &projection.transcript[0].body
            else {
                panic!("missing settled presentation")
            };
            assert!(settled.source.is_empty());
            assert_eq!(settled.output_line_count, Some(lines));
            assert_eq!(settled.output_is_error, Some(true));

            let before = projected_transcript(&projection);
            assert_eq!(
                before.messages[0].text,
                format!(
                    "→ execute(cargo test) ⇒ error · {lines} lines — error[E0063]: missing field"
                ),
            );
            // Verify the old raw fallback produces the same result and
            // compacting a legacy row fills in the missing metadata.
            let modern = TranscriptItem::clone(&projection.transcript[0]);
            let mut legacy = modern.clone();
            let TranscriptBody::Tool { presentation, .. } = &mut legacy.body else {
                unreachable!()
            };
            *presentation = None;
            projection.transcript[0] = Arc::new(legacy.clone());
            let raw = projected_transcript(&projection);
            assert_eq!(raw.messages[0].text, before.messages[0].text);

            for mut item in [modern, legacy] {
                assert!(compact_tool_call_for_retention(&mut item.body));
                assert!(!compact_tool_call_for_retention(&mut item.body));
                let compact_json = serde_json::to_vec(&item.body).unwrap();
                assert!(compact_json.len() < 1024, "{} bytes", compact_json.len());
                item.body = serde_json::from_slice(&compact_json).unwrap();
                let TranscriptBody::Tool {
                    presentation: Some(trimmed),
                    ..
                } = &item.body
                else {
                    panic!("missing compacted presentation")
                };
                assert!(trimmed.source.is_empty() && trimmed.detail_trimmed);
                projection.transcript[0] = Arc::new(item);
                let after = projected_transcript(&projection);
                assert_eq!(after.messages[0].text, before.messages[0].text);
            }
        }
    }

    #[test]
    fn projected_transcript_indexes_plan_thoughts_and_system_notices() {
        use mj_core::state::{MaterializedSession, TranscriptItem};

        let mut projection = MaterializedSession::empty("transcript-events");
        for (position, body) in [
            (
                1,
                TranscriptBody::User {
                    content: vec![json!({"type":"text","text":"plan the work"})],
                },
            ),
            (
                2,
                TranscriptBody::Thought {
                    chunks: vec![json!({
                        "content": {"type": "text", "text": "consider zephyr"}
                    })],
                    streaming: false,
                },
            ),
            (
                3,
                TranscriptBody::Plan {
                    plan: json!({"entries": [{
                        "content": "zephyr plan step",
                        "priority": "high",
                        "status": "in_progress"
                    }]}),
                },
            ),
            (
                4,
                TranscriptBody::PlanProposal {
                    proposal_id: "proposal-1".into(),
                    plan: "Approve zephyr plan".into(),
                },
            ),
            (
                5,
                TranscriptBody::System {
                    text: "zephyr history unavailable".into(),
                },
            ),
        ] {
            projection.transcript.push(Arc::new(TranscriptItem {
                stable_id: format!("item-{position}"),
                position,
                latest_content_event_ordinal: None,
                created_at_ms: i64::try_from(position).unwrap() * 1000,
                last_changed_at_ms: i64::try_from(position).unwrap() * 1000,
                body,
            }));
        }

        let transcript = projected_transcript(&projection);

        let messages: Vec<_> = transcript
            .messages
            .iter()
            .map(|message| (message.role, message.text.as_str()))
            .collect();
        assert_eq!(
            messages,
            [
                (Role::User, "plan the work"),
                (Role::Assistant, "consider zephyr"),
                (Role::Assistant, "[running] zephyr plan step"),
                (Role::Assistant, "Approve zephyr plan"),
                (Role::Tool, "zephyr history unavailable"),
            ]
        );
    }

    #[test]
    fn opening_for_sync_keeps_tool_output_as_summaries() {
        use sessionwiki::index::{ToolOutputMode, set_tool_output_mode, tool_output_mode};
        let _held = tags::testing::lock();
        let (_index_dir, connection) = tags::testing::isolated_index();
        set_tool_output_mode(&connection, ToolOutputMode::Full).unwrap();
        drop(connection);

        let connection = open_for_sync().unwrap();

        assert_eq!(
            tool_output_mode(&connection).unwrap(),
            ToolOutputMode::Summary
        );
    }

    /// An older `sessionwiki` command rebuilt the shared index at its own
    /// schema after Mjolnir's last full pass, through SessionWiki's real
    /// rebuild.
    // Hard-won: 4ce2f9a78: an index an older SessionWiki wrote was refused for good, and nothing else rebuilt it.
    // Hard-won: acd65766f: a coalesced later incremental success hid a failed full pass.
    #[tokio::test]
    async fn a_failed_full_sync_carries_coverage_into_its_requested_successor() {
        let wiki = WikiIndexer::inert();
        wiki.inner.lock().last_success = Some(1_700_000_000);
        let mut waiter = Box::pin(wiki.sync_now(true));
        assert!(
            std::future::poll_fn(|cx| std::task::Poll::Ready(
                std::future::Future::poll(waiter.as_mut(), cx).is_pending()
            ))
            .await
        );
        let (first, full, since) = wiki.inner.start_next_pass().unwrap();
        assert!(full);
        assert_eq!(since, None);
        let next = wiki.request_sync(false);
        {
            let mut state = wiki.inner.lock();
            state.finish_pass(
                first,
                full,
                1_700_000_001,
                &Err(anyhow::anyhow!("full pass failed")),
            );
            wiki.inner.publish(&mut state);
        }
        // Do not poll the waiter between publications: its watch coalesces them.
        let (second, full, since) = wiki.inner.start_next_pass().unwrap();
        assert_eq!(second, next);
        assert!(
            full,
            "the queued ordinary request must cover the failed full pass"
        );
        assert_eq!(
            since, None,
            "a valid prior full pass must not narrow this retry"
        );
        {
            let mut state = wiki.inner.lock();
            state.finish_pass(second, full, 1_700_000_002, &Ok(()));
            wiki.inner.publish(&mut state);
        }
        waiter.await.unwrap();
        assert!(
            wiki.inner.start_next_pass().is_none(),
            "failure did not schedule a hidden generation"
        );
        // With no successor request, a failure remains terminal and does not run.
        let third = wiki.request_sync(true);
        let (_, full, _) = wiki.inner.start_next_pass().unwrap();
        {
            let mut state = wiki.inner.lock();
            state.finish_pass(
                third,
                full,
                1_700_000_003,
                &Err(anyhow::anyhow!("still unavailable")),
            );
            wiki.inner.publish(&mut state);
        }
        assert!(wiki.inner.start_next_pass().is_none());
        let fourth = wiki.request_sync(false);
        let (generation, full, since) = wiki.inner.start_next_pass().unwrap();
        assert_eq!(generation, fourth);
        assert!(full);
        assert_eq!(since, None);
    }

    #[test]
    fn an_index_an_older_sessionwiki_wrote_is_upgraded_or_rebuilt_and_needs_a_full_pass() {
        use sessionwiki::index::SCHEMA_VERSION;
        let _held = tags::testing::lock();
        let (_index_dir, mut connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        write_archive(directory.path(), session_id, 1);
        let source = Arc::new(adapter(directory.path(), session_id));
        let marker = directory.path().join("sessionwiki-built");
        sync_adapter(&mut connection, &source);
        let filled = IndexStamp::of(&connection).unwrap();
        record_full_pass(&marker, filled);
        sync_adapter(&mut connection, &source);
        assert_eq!(
            IndexStamp::of(&connection).unwrap(),
            filled,
            "a pass must not move the generation incremental passes are judged by"
        );
        assert!(full_pass_holds(&marker, filled));

        // One schema behind upgrades in place and keeps the indexed rows; two
        // behind is rebuilt and loses them. Both need a full pass afterwards.
        let mut connection = connection;
        for (behind, keeps_rows) in [(1, true), (2, false)] {
            let older = SCHEMA_VERSION - behind;
            if behind == 1 {
                // A real schema-9 index still holds the provenance tables the
                // in-place upgrade drops; dropping them moves the schema cookie.
                connection
                    .execute_batch(
                        "CREATE TABLE touched(session_id TEXT NOT NULL, path TEXT NOT NULL);
                         CREATE TABLE edits(session_id TEXT NOT NULL, path TEXT NOT NULL);",
                    )
                    .unwrap();
            }
            connection
                .pragma_update(None, "user_version", older)
                .unwrap();
            drop(connection);
            assert_eq!(index_version(), IndexVersion::Older(older));
            assert_eq!(index_state(), WikiIndexState::Indexing);
            assert!(readable_index().unwrap().is_none());
            assert_eq!(
                unindexed(&source, &[session_id.to_owned()]).unwrap(),
                [session_id],
                "a row in a cache the next write may drop does not count as indexed"
            );
            assert!(index_is_writable());

            connection = open_for_sync().unwrap();
            let upgraded = IndexStamp::of(&connection).unwrap();
            assert_eq!(upgraded.schema, SCHEMA_VERSION);
            assert!(
                !full_pass_holds(&marker, upgraded),
                "an upgraded cache must get a full pass (schema {older} -> {SCHEMA_VERSION})"
            );
            assert_eq!(
                wiki_session_for_test(session_id, &BTreeSet::new())
                    .unwrap()
                    .is_some(),
                keeps_rows,
                "schema {older} -> {SCHEMA_VERSION}"
            );
        }

        // A newer index is the one case left alone.
        connection
            .pragma_update(None, "user_version", SCHEMA_VERSION + 1)
            .unwrap();
        drop(connection);
        assert_eq!(index_state(), WikiIndexState::VersionMismatch);
        assert!(!index_is_writable());
        let refusal = index_write_refusal().unwrap().to_string();
        assert!(
            refusal.contains(&format!("index schema {}", SCHEMA_VERSION + 1)),
            "{refusal}"
        );
        assert!(
            refusal.contains(&format!("supports schema {SCHEMA_VERSION}")),
            "{refusal}"
        );
        assert!(readable_index().unwrap().is_none());
    }

    // Hard-won: a0eaab301: the documented install stayed at schema-8 sessionwiki 0.33.1, which rebuilt the daemon's schema-9 index down.
    #[test]
    fn the_documented_sessionwiki_install_is_the_linked_version() {
        const LOCK: &str = include_str!("../../Cargo.lock");
        const DOCS: &str = include_str!("../../docs/src/content/docs/sessions.md");
        const CRATE: &str = "brokk-sessionwiki";
        let linked = LOCK
            .split("[[package]]\n")
            .find_map(|package| package.strip_prefix(&format!("name = \"{CRATE}\"\nversion = \"")))
            .and_then(|rest| rest.split('"').next())
            .expect("Cargo.lock resolves the SessionWiki crate");
        for line in [
            format!("This build links the `{CRATE}` crate, version {linked}."),
            format!("cargo install --locked {CRATE}@{linked}\n"),
        ] {
            assert!(DOCS.contains(&line), "sessions.md must say {line:?}");
        }
    }

    #[test]
    fn a_bundle_session_is_indexed_and_searchable_by_its_primary_repository_and_id() {
        let _held = tags::testing::lock();
        let (_index_dir, mut connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        write_archive(directory.path(), session_id, 1);
        let state = state_with_record(session_id, bundle_record(session_id));
        let source = Arc::new(adapter_for_state(
            directory.path(),
            &state,
            &bundle_config(),
        ));

        sync_adapter(&mut connection, &source);

        assert_eq!(
            indexed_project(&connection, session_id),
            format!("/workspace/{session_id}/bifrost")
        );
        assert!(
            query_rows_for_test("bifrost", 10, false)
                .unwrap()
                .iter()
                .any(|row| row.id == session_id),
            "the indexed bundle session is found by its repository name"
        );
        let pasted = session_id[..mj_core::state::SHORT_ID_LEN].to_uppercase();
        assert_eq!(
            query_rows_for_test(&pasted, 10, false)
                .unwrap()
                .first()
                .map(|row| row.id.as_str()),
            Some(session_id),
            "a pasted session id prefix finds the session first"
        );
    }

    #[test]
    fn history_search_finds_plan_thought_and_system_events() {
        let _held = tags::testing::lock();
        let (_index_dir, mut connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        write_archive(directory.path(), session_id, 1);
        sync_adapter(
            &mut connection,
            &Arc::new(adapter(directory.path(), session_id)),
        );

        let finds = |query: &str, include_tool_matches: bool| {
            query_rows_for_test(query, 10, include_tool_matches)
                .expect("query the index")
                .iter()
                .any(|row| row.id == session_id)
        };
        // Plans, plan proposals, and thoughts are assistant content.
        for query in ["pondering", "zephyr plan step", "Approve zephyr"] {
            assert!(
                finds(query, false),
                "conversational search misses {query:?}"
            );
        }
        // System notices are not dialogue, and the default search still finds them.
        assert!(!finds("history unavailable", false));
        assert!(finds("history unavailable", true));
    }

    #[test]
    fn a_raw_local_session_keeps_its_directory_when_indexed() {
        let _held = tags::testing::lock();
        let (_index_dir, mut connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "fedcba9876543210fedcba9876543210";
        let project_directory = PathBuf::from("/home/jonathan/Projects/bifrost");
        write_archive(directory.path(), session_id, 1);
        let record = SessionRecord {
            id: session_id.into(),
            project_directory: Some(project_directory.clone()),
            ..record_template()
        };
        let state = state_with_record(session_id, record);
        let source = Arc::new(adapter_for_state(
            directory.path(),
            &state,
            &Config::default(),
        ));

        sync_adapter(&mut connection, &source);

        assert_eq!(
            indexed_project(&connection, session_id),
            project_directory.display().to_string()
        );
    }

    #[test]
    fn a_row_from_the_previous_parse_format_is_reparsed_once() {
        let _held = tags::testing::lock();
        let (_index_dir, mut connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        write_archive(directory.path(), session_id, 1);
        let mut record = bundle_record(session_id);
        record.updated_at = "2099-01-01T00:00:00Z".into();
        // The token a build with parse format 2 wrote for the same timestamp.
        // Pinning it here makes a revert of SESSION_PARSE_FORMAT_VERSION stop
        // the reparse this test expects.
        const PREVIOUS_PARSE_FORMAT_VERSION: i64 = 2;
        let previous_token = parse_time(&record.updated_at)
            .unwrap()
            .timestamp()
            .saturating_mul(1_i64 << (CHANGE_TOKEN_SLOT_BITS * 2))
            .saturating_add(
                i64::from(mj_transcript::summary::SUMMARY_VERSION) << CHANGE_TOKEN_SLOT_BITS,
            )
            .saturating_add(PREVIOUS_PARSE_FORMAT_VERSION);
        let state = state_with_record(session_id, record);
        let source = Arc::new(adapter_for_state(
            directory.path(),
            &state,
            &bundle_config(),
        ));
        let key = source.key_for(session_id);
        tags::testing::index_row(&connection, session_id, TOOL);
        connection
            .execute(
                "UPDATE files SET path = ?1, project = '', mtime = ?2 WHERE session_id = ?3",
                rusqlite::params![key, previous_token, session_id],
            )
            .unwrap();

        sync_adapter(&mut connection, &source);

        let parsed_token = indexed_mtime(&connection, session_id);
        assert_eq!(
            indexed_project(&connection, session_id),
            format!("/workspace/{session_id}/bifrost")
        );
        assert_eq!(
            parsed_token,
            source
                .store()
                .unwrap()
                .keys
                .into_iter()
                .find(|(path, _)| path == &key)
                .unwrap()
                .1
        );

        // If the unchanged second sync calls parse_key again, it will fail.
        source
            .sessions
            .lock()
            .unwrap()
            .project_directories
            .insert(session_id.into(), Err("unexpected second parse".into()));
        sync_adapter(&mut connection, &source);

        assert_eq!(indexed_mtime(&connection, session_id), parsed_token);
        assert_eq!(
            indexed_project(&connection, session_id),
            format!("/workspace/{session_id}/bifrost")
        );
    }

    /// A running session is listed under the same key as a stopped one, with
    /// its own change token, so it is searchable before it is ever closed and
    /// reconciliation never archives it. When it stops, the key stays and the
    /// checkpoint becomes its source.
    #[test]
    fn a_running_session_is_listed_with_its_own_change_token() {
        let directory = tempfile::tempdir().unwrap();
        let running = "0123456789abcdef0123456789abcdef";
        let never_checkpointed = "fedcba9876543210fedcba9876543210";
        write_archive(directory.path(), running, 3);
        let live = adapter_with_live(
            directory.path(),
            running,
            BTreeMap::from([
                (running.to_owned(), 1_900_000_000),
                (never_checkpointed.to_owned(), 1_900_000_001),
            ]),
        );

        let store = live.store().expect("the adapter is a shared store");
        let key_of = |session_id: &str| format!("{}/{session_id}", directory.path().display());
        assert_eq!(
            store.keys,
            vec![
                (key_of(running), session_change_token(1_900_000_000)),
                (
                    key_of(never_checkpointed),
                    session_change_token(1_900_000_001)
                ),
            ],
            "a live session's own token replaces the checkpoint's"
        );

        // Once it stops it leaves the live set, and the checkpoint's own
        // modification time is the token again.
        let stopped = adapter(directory.path(), running);
        let keys = stopped.store().expect("a shared store").keys;
        assert_eq!(keys.len(), 1);
        assert_eq!(keys[0].0, key_of(running));
        assert_ne!(keys[0].1, 1_900_000_000);
        assert_eq!(
            stopped.parse_key(&key_of(running)).unwrap().title,
            "the harness title",
            "a stopped session is parsed from its checkpoint"
        );
    }

    /// Renaming a session leaves its conversation untouched, so only the
    /// record's own last update can tell the index the title moved.
    #[test]
    fn a_rename_moves_a_session_change_token() {
        let _held = tags::testing::lock();
        let (_index, mut connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        write_archive(directory.path(), session_id, 1);
        let adapter = adapter(directory.path(), session_id);
        let before = adapter.store().expect("a shared store").keys[0].1;

        {
            let mut sessions = adapter.sessions.lock().unwrap();
            let record = sessions.records.get_mut(session_id).unwrap();
            record.session_title_override = Some("the new name".into());
            record.updated_at = "2099-01-01T00:00:00Z".into();
        }
        let after = adapter.store().expect("a shared store").keys[0].1;
        assert!(
            after > before,
            "a renamed session is re-indexed: {before} then {after}"
        );
        assert_eq!(
            adapter
                .parse_key(&format!("{}/{session_id}", directory.path().display()))
                .unwrap()
                .title,
            "the new name"
        );

        // Cross the durable index boundary, then discard both the source
        // record and checkpoint, as destruction after archiving does.
        sync_adapter(&mut connection, &Arc::new(adapter));
        std::fs::remove_dir_all(directory.path()).unwrap();
        let row = row_by_id(&connection, session_id).unwrap().unwrap();
        let archived = archived_session_from_row(&connection, &row).unwrap();
        assert_eq!(archived.title, "the new name");
        assert_eq!(
            archived.snapshot.session.session_title.as_deref(),
            Some("the new name")
        );
    }

    fn indexed(messages: Vec<(Role, &str)>) -> sessionwiki::model::Session {
        Session {
            id: "0123456789abcdef0123456789abcdef".into(),
            tool: "mjolnir",
            path: PathBuf::from("/sessions/0123456789abcdef0123456789abcdef"),
            project: "/home/dev/project".into(),
            raw_cwd: None,
            operational_edited_paths: Vec::new(),
            compacted_prefix: false,
            started: DateTime::from_timestamp_millis(1_700_000_000_000),
            ended: None,
            title: "the archived session".into(),
            subagent: false,
            messages: messages
                .into_iter()
                .map(|(role, text)| Message {
                    role,
                    text: text.to_owned(),
                    ts: None,
                    tool: None,
                    is_thought: false,
                })
                .collect(),
        }
    }

    #[test]
    fn golden_wiki_resume_preview_search() {
        use std::fmt::Write as _;

        fn response(out: &mut String, label: &str, transcript: &WikiHitTranscript) {
            writeln!(
                out,
                "=== {label} ({} preview blocks) ===",
                transcript.blocks.len()
            )
            .unwrap();
            writeln!(out, "{}", serde_json::to_string_pretty(transcript).unwrap()).unwrap();
        }

        let mut out = String::new();
        let case_insensitive = indexed(vec![
            (Role::User, "Make the Tests green"),
            (Role::Assistant, "the tests are green now"),
        ]);
        response(
            &mut out,
            "case-insensitive query with user and assistant hits",
            &hit_transcript(&case_insensitive, "TESTS", 0, 4_000),
        );

        let tool_only_and_assistant = indexed(vec![
            (Role::User, "make it build"),
            (Role::Tool, "cargo build --needle"),
            (Role::Assistant, "it builds"),
        ]);
        response(
            &mut out,
            "query found only in tool output",
            &hit_transcript(&tool_only_and_assistant, "needle", 1, 4_000),
        );
        response(
            &mut out,
            "tool context beside an assistant hit",
            &hit_transcript(&tool_only_and_assistant, "builds", 1, 4_000),
        );

        mj_core::golden::assert_golden(
            env!("CARGO_MANIFEST_DIR"),
            "wiki-resume-preview-search",
            &out,
        );
    }

    /// Context messages come back around each hit, with the gap between two
    /// groups counted rather than silently closed.
    #[test]
    fn transcript_hits_keeps_context_and_marks_omissions() {
        let session = indexed(vec![
            (Role::User, "zero"),
            (Role::Assistant, "one needle one"),
            (Role::Tool, "two"),
            (Role::User, "three"),
            (Role::Assistant, "four"),
            (Role::Tool, "five"),
            (Role::User, "six needle six"),
            (Role::Assistant, "seven"),
            (Role::User, "eight"),
        ]);

        let found = hit_transcript(&session, "needle", 1, 4_000);

        let shown: Vec<(&str, &str, usize)> = found
            .blocks
            .iter()
            .map(|block| {
                (
                    block.role.as_str(),
                    block.text.as_str(),
                    block.omitted_before,
                )
            })
            .collect();
        assert_eq!(
            shown,
            vec![
                ("user", "zero", 0),
                ("assistant", "one needle one", 0),
                ("tool", "two", 0),
                ("tool", "five", 2),
                ("user", "six needle six", 0),
                ("assistant", "seven", 0),
            ]
        );
        assert_eq!(found.omitted_after, 1, "the last message is not shown");
        assert!(found.blocks[0].hits.is_empty(), "context has no hits");
    }

    /// A long message is cut down to the caller's budget around its first hit,
    /// not from the start, so the match is always in what comes back.
    #[test]
    fn transcript_hits_window_keeps_the_first_hit() {
        let filler = "x".repeat(4_000);
        let session = indexed(vec![(Role::User, &format!("{filler} needle {filler}"))]);

        let found = hit_transcript(&session, "needle", 0, 100);

        let block = &found.blocks[0];
        assert!(block.truncated);
        assert_eq!(block.text.chars().count(), 100);
        assert_eq!(block.hits.len(), 1, "the windowed text keeps its hit");
        let (start, end) = block.hits[0];
        assert_eq!(&block.text[start..end], "needle");
        assert!(
            start >= 20,
            "the window keeps lead-in before the hit, got {start}"
        );
    }

    /// Compaction attaches assistant and tool items to the open turn, so an
    /// index that starts mid-conversation must not produce a snapshot whose
    /// first item has no turn to join.
    #[test]
    fn messages_before_the_first_prompt_are_dropped() {
        let snapshot = snapshot_of(&indexed(vec![
            (Role::Assistant, "still working"),
            (Role::User, "carry on"),
        ]))
        .unwrap();
        assert_eq!(snapshot.transcript.len(), 1);
        assert_eq!(snapshot.transcript[0].position, 1);
        snapshot.validate().unwrap();

        let error = snapshot_of(&indexed(vec![(Role::Assistant, "nobody asked")])).unwrap_err();
        assert!(
            error.to_string().contains("no prompt"),
            "a session with no prompt cannot be restored: {error}"
        );
        // `mj sessions --session` offers a restore by the same rule.
        assert!(!has_prompt(&indexed(vec![(
            Role::Assistant,
            "nobody asked"
        )])));
        assert!(has_prompt(&indexed(vec![(Role::User, "carry on")])));
    }

    fn record(
        session_id: &str,
        state: mj_core::state::SessionState,
        updated_at: &str,
    ) -> SessionRecord {
        SessionRecord {
            project: None,
            id: session_id.into(),
            state,
            updated_at: updated_at.into(),
            ..record_template()
        }
    }

    fn child(child_session_id: &str, parent_session_id: &str) -> mj_core::subagent::SubagentRecord {
        mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: child_session_id.into(),
            parent_session_id: parent_session_id.into(),
            task_name: "task".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            working_directory: PathBuf::new(),
            initial_prompt: "do the thing".into(),
            request_key: "key".into(),
            created_at: "2026-09-01T00:00:00Z".into(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: false,
            orchestrator: false,
        }
    }

    fn ready(
        sessions: Vec<SessionRecord>,
        children: Vec<mj_core::subagent::SubagentRecord>,
    ) -> Vec<String> {
        let now = parse_time("2026-09-10T00:00:00Z").unwrap();
        let mut state = State::default();
        for record in sessions {
            state
                .environment_owners
                .insert(record.id.clone(), record.id.clone());
            state.sessions.insert(record.id.clone(), record);
        }
        for child in children {
            state.environment_owners.insert(
                child.child_session_id.clone(),
                child.parent_session_id.clone(),
            );
            state
                .subagents
                .insert(child.child_session_id.clone(), child.into());
        }
        sessions_ready_to_archive_from_state(&state, now, 3)
    }

    #[test]
    fn aged_clone_requires_clean_published_evidence_for_its_current_checkpoint() {
        let id = "0123456789abcdef0123456789abcdef";
        let root = PathBuf::from(format!("/srv/project/.mj/clones/{id}"));
        let mut session = record(
            id,
            mj_core::state::SessionState::Stopped,
            "2026-09-01T00:00:00Z",
        );
        session.project_directory = Some(root.clone());
        session.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
            kind: mj_core::state::ManagedCheckoutKind::Clone,
            source_project_directory: "/srv/project".into(),
            source_repository: "/srv/project".into(),
            worktree_root: root,
            branch: "feature".into(),
            target: mj_core::state::ManagedWorktreeTarget::Local,
            base_commit: Some("1".repeat(40)),
        }));
        session.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
            archive_path: "sessions/checkpoint.hel.zip".into(),
            sha256: "a".repeat(64),
            created_at: "2026-09-01T00:00:00Z".into(),
            event_frontier: 0,
        }));
        assert!(ready(vec![session.clone()], vec![]).is_empty());
        session.publication = Some(Box::new(mj_core::state::PublicationAssessment {
            checkpoint_sha256: "a".repeat(64),
            state: mj_core::state::PublicationState::Published,
            dirty: false,
            stashed: false,
            saved_commits: vec!["2".repeat(40)],
            destinations: vec!["https://example.test/repository.git".into()],
            checked_at: "2026-09-01T01:00:00Z".into(),
            reason: Some("feature branch was pushed but not merged".into()),
        }));
        assert_eq!(ready(vec![session.clone()], vec![]), vec![id]);
        session.publication.as_mut().unwrap().stashed = true;
        assert!(ready(vec![session.clone()], vec![]).is_empty());
        session.publication.as_mut().unwrap().stashed = false;
        session.publication.as_mut().unwrap().checkpoint_sha256 = "b".repeat(64);
        assert!(ready(vec![session], vec![]).is_empty());
    }

    #[test]
    fn aged_worktree_with_origin_delta_or_unreadable_archive_requires_clean_published_evidence() {
        let temp = tempfile::tempdir().unwrap();
        let make_archive = |name: &str, origin_delta: bool| -> PathBuf {
            let path = temp.path().join(name);
            let mut metadata = mj_checkpoint::archive::RepositoryMetadata {
                id: "workspace".into(),
                relative_destination: PathBuf::from("workspace"),
                checkout_subdirectory: None,
                origin: "https://example.test/repository.git".into(),
                push_urls: Vec::new(),
                remote_workspace: false,
                plain_directory: false,
                base_commit: "1".repeat(40),
                head_commit: "2".repeat(40),
                branch: Some("mj/test".into()),
                review_refs_metadata_only: false,
                review_baseline_ref: None,
                saved_refs: Default::default(),
                stash_stack: Vec::new(),
                git_operation: None,
                origin_delta: None,
            };
            if origin_delta {
                metadata.origin_delta =
                    Some(Box::new(mj_core::archive::WorkspaceSnapshotMetadata {
                        origin_url: Some("https://example.test/repository.git".into()),
                        object_format: "sha1".into(),
                        notices: Vec::new(),
                        head: mj_core::archive::SnapshotHead::Branch {
                            name: "mj/test".into(),
                            commit: "2".repeat(40),
                        },
                        refs: BTreeMap::new(),
                        branch_tracking: BTreeMap::new(),
                        stash: Vec::new(),
                        working_state: None,
                        working_state_skipped: false,
                        has_uncommitted_state: false,
                        worktrees: Vec::new(),
                        initialized_submodules: Vec::new(),
                        index_gitlinks: Vec::new(),
                        remote_refs_stale: false,
                        prerequisites: Vec::new(),
                        history_cutoff: false,
                    }));
            }
            let input = ArchiveInput {
                session: SessionManifest {
                    id: "0123456789abcdef0123456789abcdef".into(),
                    title: "aged worktree".into(),
                    harness_kind: mj_core::config::HarnessKind::Codex,
                    profile_id: "codex".into(),
                    native_session_id: "native-session".into(),
                    created_at: "2026-09-01T00:00:00Z".into(),
                    checkpointed_at: "2026-09-01T01:00:00Z".into(),
                    hel_version: "test".into(),
                    relay_version: "test".into(),
                    adapter_version: "test".into(),
                },
                target: TargetManifest {
                    template_id: "local".into(),
                    target_kind: "local-bare".into(),
                    details: BTreeMap::new(),
                },
                bundle: BundleManifest {
                    id: "project".into(),
                    primary_repository: "workspace".into(),
                },
                canonical_session: CanonicalSessionSnapshot {
                    uncertain_steering: None,
                    command_ledger: None,
                    assessment_state: None,
                    notification_stack: None,
                    native_use_evidence: None,
                    pending_prompt_context: None,
                    event_frontier: 0,
                    event_frontier_digest: "0".repeat(64),
                    session: CanonicalSessionState {
                        execution: CanonicalExecutionState::Idle,
                        last_activity_at_ms: None,
                        session_title: None,
                        configuration: Default::default(),
                    },
                    transcript: Vec::new(),
                    queued_prompts: Vec::new(),
                    mailbox: Default::default(),
                },
                native_artifacts: Vec::new(),
                repositories: vec![mj_checkpoint::archive::RepositorySnapshot {
                    metadata,
                    origin_delta_pack: None,
                    committed_bundle: Vec::new(),
                    staged_patch: Vec::new(),
                    unstaged_patch: Vec::new(),
                    untracked_tar: Vec::new(),
                    operation_payloads: None,
                    linked_worktrees: Vec::new(),
                }],
            };
            write_archive_atomic(&path, &input).unwrap();
            path
        };

        let origin_delta_path = make_archive("origin-delta.hel.zip", true);
        let legacy_path = make_archive("legacy.hel.zip", false);
        let corrupt_path = temp.path().join("corrupt.hel.zip");
        std::fs::write(&corrupt_path, b"not a valid zip archive").unwrap();

        let make_worktree_session = |id: &str, archive_path: PathBuf| -> SessionRecord {
            let root = PathBuf::from(format!("/srv/project/.mj/worktrees/{id}"));
            let mut session = record(
                id,
                mj_core::state::SessionState::Stopped,
                "2026-09-01T00:00:00Z",
            );
            session.project_directory = Some(root.clone());
            session.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
                kind: mj_core::state::ManagedCheckoutKind::Worktree,
                source_project_directory: "/srv/project".into(),
                source_repository: "/srv/project".into(),
                worktree_root: root,
                branch: format!("mj/{id}"),
                target: mj_core::state::ManagedWorktreeTarget::Local,
                base_commit: Some("1".repeat(40)),
            }));
            session.checkpoint = Some(Box::new(mj_core::state::CheckpointMetadata {
                archive_path,
                sha256: "a".repeat(64),
                created_at: "2026-09-01T00:00:00Z".into(),
                event_frontier: 0,
            }));
            session
        };

        let origin_delta_id = "0123456789abcdef0123456789abcde1";
        let mut origin_delta_session = make_worktree_session(origin_delta_id, origin_delta_path);
        assert!(
            ready(vec![origin_delta_session.clone()], vec![]).is_empty(),
            "aged worktree with OriginDelta archive must not be archived without Published evidence"
        );
        origin_delta_session.publication = Some(Box::new(mj_core::state::PublicationAssessment {
            checkpoint_sha256: "a".repeat(64),
            state: mj_core::state::PublicationState::Published,
            dirty: false,
            stashed: false,
            saved_commits: vec!["2".repeat(40)],
            destinations: vec!["https://example.test/repository.git".into()],
            checked_at: "2026-09-01T01:00:00Z".into(),
            reason: None,
        }));
        assert_eq!(
            ready(vec![origin_delta_session], vec![]),
            vec![origin_delta_id]
        );

        let corrupt_id = "0123456789abcdef0123456789abcde2";
        let corrupt_session = make_worktree_session(corrupt_id, corrupt_path);
        assert!(
            ready(vec![corrupt_session], vec![]).is_empty(),
            "unreadable existing archive must fail closed and block age-only archival"
        );

        let legacy_id = "0123456789abcdef0123456789abcde3";
        let legacy_session = make_worktree_session(legacy_id, legacy_path);
        assert_eq!(
            ready(vec![legacy_session], vec![]),
            vec![legacy_id],
            "legacy worktree archive remains eligible under the age-only rule"
        );
    }

    /// A session whose checkpoint archive and attachments sit under `root`.
    fn sized_session(
        root: &Path,
        session_id: &str,
        updated_at: &str,
        checkpoint_bytes: usize,
        attachment_bytes: &[usize],
    ) -> SessionRecord {
        let archive_path = root.join(format!("{session_id}.hel.zip"));
        std::fs::write(&archive_path, vec![b'c'; checkpoint_bytes]).unwrap();
        if !attachment_bytes.is_empty() {
            let attachments = root
                .join(session_id)
                .join(mj_core::attachment::ATTACHMENT_DIR);
            std::fs::create_dir_all(&attachments).unwrap();
            for (index, size) in attachment_bytes.iter().enumerate() {
                std::fs::write(attachments.join(format!("{index}.png")), vec![b'a'; *size])
                    .unwrap();
            }
        }
        SessionRecord {
            project: None,
            checkpoint: Some(Box::new(mj_core::state::CheckpointMetadata {
                archive_path,
                sha256: "0".repeat(64),
                created_at: updated_at.into(),
                event_frontier: 1,
            })),
            ..record(
                session_id,
                mj_core::state::SessionState::Stopped,
                updated_at,
            )
        }
    }

    #[test]
    fn the_space_preview_sizes_every_session_and_only_the_aged_ones_as_reclaimable() {
        let directory = tempfile::tempdir().unwrap();
        let root = directory.path();
        let sessions: mj_core::snapshot_map::SnapshotMap<String, SessionRecord> = [
            sized_session(root, "old-stopped", "2026-09-01T00:00:00Z", 1000, &[10, 20]),
            sized_session(root, "just-stopped", "2026-09-09T00:00:00Z", 500, &[]),
            // A record whose checkpoint file is already gone counts as zero
            // rather than failing the whole estimate.
            SessionRecord {
                project: None,
                checkpoint: Some(Box::new(mj_core::state::CheckpointMetadata {
                    archive_path: root.join("missing.hel.zip"),
                    sha256: "0".repeat(64),
                    created_at: "2026-09-01T00:00:00Z".into(),
                    event_frontier: 1,
                })),
                ..record(
                    "lost-checkpoint",
                    mj_core::state::SessionState::Stopped,
                    "2026-09-01T00:00:00Z",
                )
            },
        ]
        .into_iter()
        .map(|record| (record.id.clone(), record))
        .collect();
        let now = parse_time("2026-09-10T00:00:00Z").unwrap();

        let all = archive_space_over(root, &sessions, &Default::default(), now, None);
        assert_eq!(all.sessions, 3);
        assert_eq!(all.bytes, 1530);
        assert_eq!(all.reclaimable_sessions, 0);
        assert_eq!(all.reclaimable_bytes, 0);

        let aged = archive_space_over(root, &sessions, &Default::default(), now, Some(3));
        assert_eq!(aged.bytes, 1530);
        assert_eq!(
            (aged.reclaimable_sessions, aged.reclaimable_bytes),
            (2, 1030),
            "only the sessions the job would archive count, attachments included"
        );
    }

    #[test]
    fn preview_excludes_sessions_with_unknown_environment_ownership() {
        let directory = tempfile::tempdir().unwrap();
        let record = sized_session(
            directory.path(),
            "protected",
            "2026-09-01T00:00:00Z",
            1000,
            &[10],
        );
        let state = mj_core::state::State {
            sessions: [(record.id.clone(), record)].into_iter().collect(),
            ..Default::default()
        };
        let preview = archive_space_over_state(
            directory.path(),
            &state,
            parse_time("2026-09-10T00:00:00Z").unwrap(),
            Some(3),
        )
        .unwrap();
        assert_eq!((preview.sessions, preview.bytes), (1, 1010));
        assert_eq!(
            (preview.reclaimable_sessions, preview.reclaimable_bytes),
            (0, 0)
        );
    }

    fn preview_with_indexed_sessions(
        root: &Path,
        state: &State,
        now: DateTime<Utc>,
        indexed: BTreeSet<String>,
    ) -> (ArchiveSpacePreview, ArchiveSelection) {
        let selector = |state: &State, now, days| {
            let candidates = sessions_ready_to_archive_from_state(state, now, days);
            select_sessions_to_archive_with(state, candidates, |top_level| {
                Ok(top_level
                    .iter()
                    .filter(|id| indexed.contains(*id))
                    .cloned()
                    .collect())
            })
        };
        let selection = selector(state, now, 3).unwrap();
        let preview =
            archive_space_over_state_with(root, state, now, Some(3), |state, now, _days| {
                let candidates = sessions_ready_to_archive_from_state(state, now, 3);
                select_sessions_to_archive_with(state, candidates, |top_level| {
                    Ok(top_level
                        .iter()
                        .filter(|id| indexed.contains(*id))
                        .cloned()
                        .collect())
                })
                .map(|selection| selection.ready)
            })
            .unwrap();
        (preview, selection)
    }

    fn archiveable_sized_session(root: &Path, id: &str) -> SessionRecord {
        let mut session = sized_session(root, id, "2026-09-01T00:00:00Z", 100, &[]);
        session.publication = Some(Box::new(mj_core::state::PublicationAssessment {
            checkpoint_sha256: "0".repeat(64),
            state: mj_core::state::PublicationState::Published,
            dirty: false,
            stashed: false,
            saved_commits: Vec::new(),
            destinations: Vec::new(),
            checked_at: "2026-09-01T00:00:00Z".into(),
            reason: None,
        }));
        session
    }

    #[test]
    fn preview_keeps_unindexed_top_level_session_and_reports_it() {
        let directory = tempfile::tempdir().unwrap();
        let id = "old-unindexed";
        let session = archiveable_sized_session(directory.path(), id);
        let mut state = State::default();
        state.environment_owners.insert(id.into(), id.into());
        state.sessions.insert(id.into(), session);

        let (preview, selection) = preview_with_indexed_sessions(
            directory.path(),
            &state,
            parse_time("2026-09-10T00:00:00Z").unwrap(),
            BTreeSet::new(),
        );

        assert_eq!(selection.ready, Vec::<String>::new());
        assert_eq!(selection.unindexed, vec![id]);
        assert_eq!((preview.sessions, preview.bytes), (1, 100));
        assert_eq!(
            (preview.reclaimable_sessions, preview.reclaimable_bytes),
            (0, 0)
        );
    }

    #[test]
    fn preview_reclaims_indexed_top_level_session() {
        let directory = tempfile::tempdir().unwrap();
        let id = "old-indexed";
        let session = archiveable_sized_session(directory.path(), id);
        let mut state = State::default();
        state.environment_owners.insert(id.into(), id.into());
        state.sessions.insert(id.into(), session);

        let (preview, selection) = preview_with_indexed_sessions(
            directory.path(),
            &state,
            parse_time("2026-09-10T00:00:00Z").unwrap(),
            [id.to_owned()].into_iter().collect(),
        );

        assert_eq!(selection.ready, vec![id]);
        assert!(selection.unindexed.is_empty());
        assert_eq!(
            (preview.reclaimable_sessions, preview.reclaimable_bytes),
            (1, 100)
        );
    }

    #[test]
    fn preview_reclaims_borrowed_child_without_history_index_entry() {
        let directory = tempfile::tempdir().unwrap();
        let id = "old-borrowed-child";
        let session = archiveable_sized_session(directory.path(), id);
        let mut state = State::default();
        state.environment_owners.insert(id.into(), "parent".into());
        state.sessions.insert(id.into(), session);

        let (preview, selection) = preview_with_indexed_sessions(
            directory.path(),
            &state,
            parse_time("2026-09-10T00:00:00Z").unwrap(),
            BTreeSet::new(),
        );

        assert_eq!(selection.ready, vec![id]);
        assert_eq!(
            selection.borrowed_children,
            [id.to_owned()].into_iter().collect()
        );
        assert!(selection.unindexed.is_empty());
        assert_eq!(
            (preview.reclaimable_sessions, preview.reclaimable_bytes),
            (1, 100)
        );
    }

    #[test]
    fn only_stopped_sessions_past_the_cut_off_are_archived() {
        use mj_core::state::SessionState;
        let selected = ready(
            vec![
                record("old-stopped", SessionState::Stopped, "2026-09-01T00:00:00Z"),
                record(
                    "just-stopped",
                    SessionState::Stopped,
                    "2026-09-09T00:00:00Z",
                ),
                record("old-running", SessionState::Running, "2026-09-01T00:00:00Z"),
                record("old-error", SessionState::Error, "2026-09-01T00:00:00Z"),
                record("unparsable", SessionState::Stopped, "not a time"),
                // Exactly the cut-off counts as old enough.
                record("at-the-edge", SessionState::Stopped, "2026-09-07T00:00:00Z"),
            ],
            Vec::new(),
        );
        assert_eq!(selected, vec!["at-the-edge", "old-stopped"]);
    }

    #[test]
    fn a_child_the_pass_is_not_archiving_holds_its_parent_back() {
        use mj_core::state::SessionState;
        let selected = ready(
            vec![
                record("parent", SessionState::Stopped, "2026-09-01T00:00:00Z"),
                record(
                    "running-child",
                    SessionState::Running,
                    "2026-09-01T00:00:00Z",
                ),
            ],
            vec![child("running-child", "parent")],
        );
        assert!(selected.is_empty(), "the parent must wait: {selected:?}");

        let selected = ready(
            vec![
                record("parent", SessionState::Stopped, "2026-09-01T00:00:00Z"),
                record("young-child", SessionState::Stopped, "2026-09-09T00:00:00Z"),
            ],
            vec![child("young-child", "parent")],
        );
        assert!(selected.is_empty(), "the parent must wait: {selected:?}");

        // A child whose record is already gone holds nothing open.
        let selected = ready(
            vec![record(
                "parent",
                SessionState::Stopped,
                "2026-09-01T00:00:00Z",
            )],
            vec![child("departed-child", "parent")],
        );
        assert_eq!(selected, vec!["parent"]);
    }

    #[test]
    fn children_are_archived_before_their_parents() {
        use mj_core::state::SessionState;
        let selected = ready(
            vec![
                record("parent", SessionState::Stopped, "2026-09-01T00:00:00Z"),
                record("child", SessionState::Stopped, "2026-09-01T00:00:00Z"),
                record("grandchild", SessionState::Stopped, "2026-09-01T00:00:00Z"),
            ],
            vec![child("child", "parent"), child("grandchild", "child")],
        );
        assert_eq!(selected, vec!["grandchild", "child", "parent"]);
    }

    /// A Mjolnir row carries the target, profile and harness the sync stored
    /// in the index; a row from another tool carries none, because only
    /// Mjolnir writes those tags.
    #[test]
    fn query_rows_returns_the_indexed_target_profile_and_harness() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        tags::testing::index_row(&connection, "mj-session", TOOL);
        tags::testing::index_row(&connection, "codex-session", "codex");
        tags::write(
            &connection,
            "mj-session",
            &tags::MjTags {
                target: Some("Prod-Box".into()),
                profile: Some("codex-Main".into()),
                harness: Some("codex".into()),
            },
        )
        .expect("write the session metadata");

        let rows = query_rows_for_test("", 10, false).expect("query the index");
        let mjolnir = rows
            .iter()
            .find(|row| row.id == "mj-session")
            .expect("the Mjolnir row is returned");
        assert_eq!(mjolnir.target.as_deref(), Some("Prod-Box"));
        assert_eq!(mjolnir.profile.as_deref(), Some("codex-Main"));
        assert_eq!(mjolnir.harness.as_deref(), Some("codex"));

        let codex = rows
            .iter()
            .find(|row| row.id == "codex-session")
            .expect("the Codex row is returned");
        assert_eq!(codex.target, None);
        assert_eq!(codex.profile, None);
        assert_eq!(codex.harness, None);
    }

    #[test]
    fn standalone_indexed_children_are_hidden_from_every_history_listing() {
        let _held = tags::testing::lock();
        let (_directory, mut connection) = tags::testing::isolated_index();
        let home = tempfile::tempdir().unwrap();
        // Joined part by part: the index stores the native spelling discovery
        // produces, and a lookup by path compares that text.
        let project = home.path().join("projects").join("project");
        std::fs::create_dir_all(&project).unwrap();
        let paths = [
            project.join("00000000-0000-4000-8000-000000000001.jsonl"),
            project.join("00000000-0000-4000-8000-000000000002.jsonl"),
            project.join("00000000-0000-4000-8000-000000000003.jsonl"),
            project.join("00000000-0000-4000-8000-000000000004.jsonl"),
        ];
        let transcript = |timestamp: &str, content: &str, sidechain: bool| {
            format!(
                "{{\"type\":\"user\",\"cwd\":\"/src/project\",\"entrypoint\":\"cli\",\"timestamp\":\"{timestamp}\",\"isSidechain\":{sidechain},\"message\":{{\"role\":\"user\",\"content\":\"{content}\"}}}}\n"
            )
        };
        for (index, path) in paths.iter().enumerate() {
            let is_child = index >= 2;
            let content = if is_child {
                "quokka quokka quokka quokka quokka quokka"
            } else {
                "quokka parent conversation"
            };
            let timestamp = match index {
                0 => "2026-10-04T00:00:00Z",
                1 => "2026-10-03T00:00:00Z",
                _ => "2026-10-05T00:00:00Z",
            };
            std::fs::write(path, transcript(timestamp, content, index == 3)).unwrap();
        }

        // This is a standalone SessionWiki sync: it sees no Mjolnir ownership
        // relation and stores both child transcripts as ordinary main rows.
        let adapter = Box::new(sessionwiki::adapters::ClaudeCode::in_home(
            home.path().to_owned(),
        ));
        sessionwiki::index::sync_with(&mut connection, &[adapter], None).unwrap();
        for path in &paths[2..] {
            let kind: String = connection
                .query_row(
                    "SELECT kind FROM files WHERE path = ?1",
                    [path.to_string_lossy()],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(kind, "main", "the standalone sync misclassified {path:?}");
        }

        let mj_child_id = "mj-child-session";
        let native_mj_child_id = "00000000-0000-4000-8000-000000000003";
        let mut state = mj_core::state::State::default();
        let mut child_record = crate::database::test_session(mj_child_id, "test-project");
        child_record.native_session_id = Some(native_mj_child_id.to_owned());
        state.sessions.insert(mj_child_id.to_owned(), child_record);
        state.subagents.insert(
            mj_child_id.to_owned(),
            mj_core::subagent::SubagentRecord {
                task_type: None,
                spawn_worktree: None,
                resume_with_parent: false,
                kind: mj_core::subagent::SubagentKind::Worker,
                reviewer_launch: None,
                child_session_id: mj_child_id.to_owned(),
                parent_session_id: "mj-parent-session".to_owned(),
                task_name: "child".to_owned(),
                profile_id: "codex".to_owned(),
                model: None,
                effort: None,
                working_directory: PathBuf::from("/src/project"),
                initial_prompt: "child task".to_owned(),
                request_key: "test-child".to_owned(),
                created_at: "2026-10-05T00:00:00Z".to_owned(),
                noticed_turn: None,
                reported_finish: None,
                handback_tool: false,
                orchestrator: false,
            }
            .into(),
        );
        let ownership =
            top_level::Snapshot::from_state(&state, &crate::database::NativeConversations::new());
        let ids_for_paths: Vec<String> = paths
            .iter()
            .map(|path| {
                connection
                    .query_row(
                        "SELECT session_id FROM files WHERE path = ?1",
                        [path.to_string_lossy()],
                        |row| row.get(0),
                    )
                    .unwrap()
            })
            .collect();
        connection
            .execute(
                "UPDATE files SET title = 'standalone-only-name' WHERE session_id = ?1",
                [&ids_for_paths[2]],
            )
            .unwrap();

        let child_native_ids = BTreeSet::from([
            "00000000-0000-4000-8000-000000000003".to_owned(),
            "00000000-0000-4000-8000-000000000004".to_owned(),
        ]);
        let raw_hits = sessionwiki::index::search(&connection, "quokka", 10, None, None).unwrap();
        let first_search_ids: BTreeSet<_> = raw_hits
            .iter()
            .take(2)
            .filter_map(|hit| sessionwiki::index::native_id_of(&hit.row.path))
            .collect();
        assert_eq!(first_search_ids, child_native_ids);
        let raw_recent =
            sessionwiki::index::recent(&connection, 2, None, None, None, true).unwrap();
        let first_recent_ids: BTreeSet<_> = raw_recent
            .iter()
            .filter_map(|row| sessionwiki::index::native_id_of(&row.path))
            .collect();
        assert_eq!(first_recent_ids, child_native_ids);
        let resume = query_rows_with_snapshot_for_test("quokka", 2, false, &ownership).unwrap();
        let mut resume_ids: Vec<_> = resume.into_iter().map(|row| row.id).collect();
        resume_ids.sort();
        let mut parent_ids = ids_for_paths[..2].to_vec();
        parent_ids.sort();
        assert_eq!(resume_ids, parent_ids);

        let recent = query_rows_with_snapshot_for_test("", 2, false, &ownership).unwrap();
        let mut recent_ids: Vec<_> = recent.into_iter().map(|row| row.id).collect();
        recent_ids.sort();
        assert_eq!(recent_ids, parent_ids);
        assert!(
            query_rows_with_snapshot_for_test("standalone-only-name", 10, false, &ownership,)
                .unwrap()
                .is_empty()
        );
        // A pasted native id finds a top-level session and hides a child, as
        // every other way of naming a child does.
        let by_id = |id: &str| -> Vec<String> {
            query_rows_with_snapshot_for_test(id, 10, false, &ownership)
                .unwrap()
                .into_iter()
                .map(|row| row.id)
                .collect()
        };
        assert_eq!(
            by_id("00000000-0000-4000-8000-000000000001"),
            [ids_for_paths[0].clone()]
        );
        for child in &child_native_ids {
            assert!(by_id(child).is_empty(), "child {child} must stay hidden");
        }

        let search_sessions = mj_core::history::HistoryRequest {
            request_id: "test-search".into(),
            query: mj_core::history::HistoryQuery::SearchSessions {
                query: "quokka".into(),
                limit: 2,
            },
        };
        let history = history::query_in_with(
            &connection,
            &search_sessions,
            &ownership,
            &crate::import::NativeScanCache::new(),
        )
        .unwrap();
        let mut history_ids: Vec<String> = history["sessions"]
            .as_array()
            .unwrap()
            .iter()
            .map(|row| row["id"].as_str().unwrap().to_owned())
            .collect();
        history_ids.sort();
        assert_eq!(history_ids, parent_ids);

        let child_brief = history::query_in_with(
            &connection,
            &mj_core::history::HistoryRequest {
                request_id: "test-child-brief".into(),
                query: mj_core::history::HistoryQuery::GetSessionBrief {
                    session_id: ids_for_paths[2].clone(),
                    max_chars: 200,
                },
            },
            &ownership,
            &crate::import::NativeScanCache::new(),
        );
        assert!(child_brief.unwrap_err().to_string().contains("not found"));

        // The child ran `/clear`: its record names the conversation from
        // before, and its row was overwritten with the one it is in now, so
        // the conversation log holds both. The record alone would leave the
        // second transcript to be listed as its own.
        let cleared_native_id = "00000000-0000-4000-8000-000000000005";
        let cleared_path = project.join(format!("{cleared_native_id}.jsonl"));
        std::fs::write(
            &cleared_path,
            transcript("2026-10-02T00:00:00Z", "quokka after the clear", false),
        )
        .unwrap();
        sessionwiki::index::sync_with(
            &mut connection,
            &[Box::new(sessionwiki::adapters::ClaudeCode::in_home(
                home.path().to_owned(),
            ))],
            None,
        )
        .unwrap();
        let by_id_with = |ownership: &top_level::Snapshot, id: &str| -> Vec<String> {
            query_rows_with_snapshot_for_test(id, 10, false, ownership)
                .unwrap()
                .into_iter()
                .map(|row| row.id)
                .collect()
        };
        assert_eq!(
            by_id_with(&ownership, cleared_native_id).len(),
            1,
            "the record alone does not own the conversation after the clear"
        );
        let cleared = top_level::Snapshot::from_state(
            &state,
            &crate::database::NativeConversations::from([(
                mj_child_id.to_owned(),
                BTreeMap::from([(
                    (
                        mj_core::config::HarnessKind::Claude,
                        cleared_native_id.to_owned(),
                    ),
                    0,
                )]),
            )]),
        );
        assert!(
            by_id_with(&cleared, cleared_native_id).is_empty(),
            "the conversation the child's row was overwritten with is the child's too"
        );
        // The union keeps the conversation the record names.
        assert!(by_id_with(&cleared, "00000000-0000-4000-8000-000000000003").is_empty());

        // One native id has one owner. The child logged this conversation and
        // cleared away from it, and a top-level session has since imported it,
        // so its row names it now: the lookup resolves to the session that
        // holds it, and the transcript is not hidden as the child's.
        let mut importing_state = state.clone();
        let mut importing_record =
            crate::database::test_session("mj-importing-session", "test-project");
        importing_record.native_session_id = Some(cleared_native_id.to_owned());
        importing_state
            .sessions
            .insert(importing_record.id.clone(), importing_record);
        let imported = top_level::Snapshot::from_state(
            &importing_state,
            &crate::database::NativeConversations::from([(
                mj_child_id.to_owned(),
                BTreeMap::from([(
                    (
                        mj_core::config::HarnessKind::Claude,
                        cleared_native_id.to_owned(),
                    ),
                    0,
                )]),
            )]),
        );
        assert_eq!(
            imported.exact_native_session_id(cleared_native_id),
            Some("mj-importing-session"),
            "a row that names the conversation now beats another session's logged claim"
        );
        assert!(
            !imported.owns_indexed_child(
                cleared_native_id,
                &cleared_path.to_string_lossy(),
                "claude",
                "main",
            ),
            "the imported conversation is no longer the child's"
        );
        assert_eq!(
            by_id_with(&imported, cleared_native_id).len(),
            1,
            "the imported conversation is listed as a top-level session's own"
        );
        // A clear starts the agent over; it does not give the conversation
        // away. An identity only the log names still resolves to the session
        // that was in it.
        let logged_only = "00000000-0000-4000-8000-000000000006";
        let kept = top_level::Snapshot::from_state(
            &importing_state,
            &crate::database::NativeConversations::from([
                (
                    mj_child_id.to_owned(),
                    BTreeMap::from([(
                        (
                            mj_core::config::HarnessKind::Claude,
                            cleared_native_id.to_owned(),
                        ),
                        0,
                    )]),
                ),
                (
                    "mj-importing-session".to_owned(),
                    BTreeMap::from([(
                        (mj_core::config::HarnessKind::Claude, logged_only.to_owned()),
                        0,
                    )]),
                ),
            ]),
        );
        assert_eq!(
            kept.exact_native_session_id(logged_only),
            Some("mj-importing-session"),
            "an identity only the log names still belongs to the session that was in it"
        );

        // With no session holding it now, the session that most recently
        // stopped holding it owns it: the child released this conversation
        // before the importing session did, so the importing session's later
        // release wins even though the child's id sorts first.
        let mut released_state = importing_state.clone();
        released_state
            .sessions
            .get_mut("mj-importing-session")
            .expect("the importing session is in the state")
            .native_session_id = None;
        let latest = top_level::Snapshot::from_state(
            &released_state,
            &crate::database::NativeConversations::from([
                (
                    mj_child_id.to_owned(),
                    BTreeMap::from([(
                        (
                            mj_core::config::HarnessKind::Claude,
                            cleared_native_id.to_owned(),
                        ),
                        1,
                    )]),
                ),
                (
                    "mj-importing-session".to_owned(),
                    BTreeMap::from([(
                        (
                            mj_core::config::HarnessKind::Claude,
                            cleared_native_id.to_owned(),
                        ),
                        2,
                    )]),
                ),
            ]),
        );
        assert_eq!(
            latest.exact_native_session_id(cleared_native_id),
            Some("mj-importing-session"),
            "the session that released the conversation last owns it"
        );
        assert!(
            !latest.owns_indexed_child(
                cleared_native_id,
                &cleared_path.to_string_lossy(),
                "claude",
                "main",
            ),
            "the conversation the importing session released is not the child's"
        );
        assert_eq!(
            by_id_with(&latest, cleared_native_id).len(),
            1,
            "the conversation stays listed as the importing session's own"
        );
    }

    #[test]
    fn every_query_path_excludes_sub_agents_including_agent_history() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        for (session_id, kind) in [("main-session", "main"), ("sub-session", "sub")] {
            tags::testing::index_row(&connection, session_id, "claude");
            connection
                .execute(
                    "UPDATE files SET kind = ?2 WHERE session_id = ?1",
                    rusqlite::params![session_id, kind],
                )
                .expect("set the session kind");
            connection
                .execute(
                    "INSERT INTO messages(session_id, role, text)
                     VALUES (?1, 'user', 'fix the bridge derivation zq')",
                    [session_id],
                )
                .expect("insert a message");
            connection
                .execute(
                    "INSERT INTO msgs(rowid, text) VALUES (?1, 'fix the bridge derivation zq')",
                    [connection.last_insert_rowid()],
                )
                .expect("index the message");
        }
        let ids = |query: &str, include_tool_matches: bool| {
            let mut ids: Vec<String> = query_rows_for_test(query, 10, include_tool_matches)
                .expect("query the index")
                .into_iter()
                .map(|row| row.id)
                .collect();
            ids.sort();
            ids
        };

        // The recent list, full-text search, short-query scan, and title match.
        for query in ["", "bridge derivation", "zq", "an indexed session"] {
            assert_eq!(ids(query, false), ["main-session"], "query {query:?}");
            assert_eq!(ids(query, true), ["main-session"], "query {query:?}");
        }
        let history = history::query_in_with(
            &connection,
            &mj_core::history::HistoryRequest {
                request_id: "test-search-history".into(),
                query: mj_core::history::HistoryQuery::SearchHistory {
                    query: "bridge derivation".into(),
                    session_ids: None,
                    session_id: None,
                    role: None,
                    order: None,
                    limit: 10,
                    context_messages: 0,
                    max_chars: 16_000,
                    cursor: None,
                },
            },
            &top_level::Snapshot::default(),
            &crate::import::NativeScanCache::new(),
        )
        .expect("search indexed history");
        assert_eq!(history["sessions"].as_array().unwrap().len(), 1);
        assert_eq!(history["sessions"][0]["session_id"], "main-session");
    }

    /// I1-5: a phrase only a sub-agent wrote reaches its parent's index as
    /// tool text (Claude Code records the Task prompt and the sub-agent's
    /// answer as the parent's tool call and tool result). The resume search
    /// matched the parent on it while the preview, which never anchors on
    /// tool output, said "no hits". A match counts only where the preview can
    /// show it.
    // Hard-won: e53bc221: A child-only transcript phrase must not make the parent match when its preview has no hits.
    #[test]
    fn a_phrase_only_in_a_sub_agents_transcript_does_not_match_its_parent() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        let message = |session_id: &str, role: &str, text: &str| {
            connection
                .execute(
                    "INSERT INTO messages(session_id, role, text) VALUES (?1, ?2, ?3)",
                    rusqlite::params![session_id, role, text],
                )
                .expect("insert a message");
            connection
                .execute(
                    "INSERT INTO msgs(rowid, text) VALUES (?1, ?2)",
                    rusqlite::params![connection.last_insert_rowid(), text],
                )
                .expect("index the message");
        };
        for (session_id, kind) in [("parent", "main"), ("child", "sub")] {
            tags::testing::index_row(&connection, session_id, "claude");
            connection
                .execute(
                    "UPDATE files SET kind = ?2 WHERE session_id = ?1",
                    rusqlite::params![session_id, kind],
                )
                .expect("set the session kind");
        }
        message("parent", "user", "look into the relay journal");
        message("parent", "tool", "Task {\"prompt\":\"read the journal\"}");
        message("parent", "tool", "the journal uses a quokka checksum");
        message(
            "parent",
            "assistant",
            "The journal is fine; the parent zebra ends here.",
        );
        message("child", "user", "read the journal");
        message("child", "assistant", "the journal uses a quokka checksum");

        let ids = |query: &str, include_tool_matches: bool| {
            let mut ids: Vec<String> = query_rows_for_test(query, 10, include_tool_matches)
                .expect("query the index")
                .into_iter()
                .map(|row| row.id)
                .collect();
            ids.sort();
            ids
        };
        assert!(
            ids("quokka", false).is_empty(),
            "{:?}",
            ids("quokka", false)
        );
        // Agent history keeps the parent's tool text, but never child rows.
        assert_eq!(ids("quokka", true), ["parent"]);
        assert_eq!(ids("parent zebra", false), ["parent"]);

        let history = history::query_in_with(
            &connection,
            &mj_core::history::HistoryRequest {
                request_id: "test-tool-search".into(),
                query: mj_core::history::HistoryQuery::SearchSessions {
                    query: "quokka".into(),
                    limit: 10,
                },
            },
            &top_level::Snapshot::default(),
            &crate::import::NativeScanCache::new(),
        )
        .expect("search indexed history");
        assert_eq!(history["sessions"][0]["id"], "parent");
    }

    // Hard-won: e53bc221: Short-query fallback must not restore the tool-only false match fixed in trigram search.
    #[test]
    fn short_query_scan_also_ignores_tool_only_matches() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        tags::testing::index_row(&connection, "parent", "claude");
        connection
            .execute(
                "INSERT INTO messages(session_id, role, text) VALUES ('parent', 'tool', 'qx')",
                [],
            )
            .expect("insert a message");
        assert!(
            query_rows_for_test("qx", 10, false)
                .expect("query the index")
                .is_empty()
        );
    }

    #[test]
    fn resume_search_uses_conversational_hits_and_ands_terms_in_one_message() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        let insert_message = |session_id: &str, role: &str, text: &str| {
            connection
                .execute(
                    "INSERT INTO messages(session_id, role, text) VALUES (?1, ?2, ?3)",
                    rusqlite::params![session_id, role, text],
                )
                .expect("insert a message");
            connection
                .execute(
                    "INSERT INTO msgs(rowid, text) VALUES (?1, ?2)",
                    rusqlite::params![connection.last_insert_rowid(), text],
                )
                .expect("index a message");
        };

        tags::testing::index_row(&connection, "mixed", "claude");
        insert_message("mixed", "tool", &"amber manta tool output ".repeat(20));
        insert_message(
            "mixed",
            "user",
            "amber and manta appear in this conversation",
        );
        tags::testing::index_row(&connection, "same-message", "claude");
        insert_message("same-message", "assistant", "amber appears before manta");
        tags::testing::index_row(&connection, "split-messages", "claude");
        insert_message("split-messages", "user", "amber appears here");
        insert_message("split-messages", "assistant", "manta appears there");

        let rows =
            query_rows_for_test("amber manta", 10, false).expect("search conversational messages");
        let ids: BTreeSet<_> = rows.iter().map(|row| row.id.as_str()).collect();
        assert_eq!(ids, BTreeSet::from(["mixed", "same-message"]));
        let mixed = rows.iter().find(|row| row.id == "mixed").unwrap();
        let snippet = mixed.snippet.as_deref().expect("role-filtered snippet");
        assert!(
            snippet.contains(" and ") && snippet.contains("appe"),
            "{snippet:?}"
        );
        assert!(!snippet.contains("tool output"), "{snippet:?}");
    }

    #[test]
    fn resume_search_preserves_short_nfc_and_cjk_queries() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        let insert_message = |session_id: &str, role: &str, text: &str| {
            connection
                .execute(
                    "INSERT INTO messages(session_id, role, text) VALUES (?1, ?2, ?3)",
                    rusqlite::params![session_id, role, text],
                )
                .expect("insert a message");
            connection
                .execute(
                    "INSERT INTO msgs(rowid, text) VALUES (?1, ?2)",
                    rusqlite::params![connection.last_insert_rowid(), text],
                )
                .expect("index a message");
        };
        for (id, text) in [
            ("short-query", "The short token qx appears here"),
            ("nfc-query", "The café is open"),
            ("cjk-query", "東京の会話を検索する"),
        ] {
            tags::testing::index_row(&connection, id, "codex");
            insert_message(id, "assistant", text);
        }

        for (query, expected) in [
            ("qx", "short-query"),
            ("cafe\u{301}", "nfc-query"),
            ("東京*", "cjk-query"),
        ] {
            let rows = query_rows_for_test(query, 10, false)
                .unwrap_or_else(|error| panic!("search {query:?}: {error:#}"));
            assert_eq!(
                rows.iter().map(|row| row.id.as_str()).collect::<Vec<_>>(),
                [expected],
                "query {query:?}"
            );
        }
    }

    #[test]
    fn role_filter_keeps_a_full_page_after_more_than_200_tool_only_hits() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        let insert_message = |session_id: &str, role: &str, text: &str| {
            connection
                .execute(
                    "INSERT INTO messages(session_id, role, text) VALUES (?1, ?2, ?3)",
                    rusqlite::params![session_id, role, text],
                )
                .expect("insert a message");
            connection
                .execute(
                    "INSERT INTO msgs(rowid, text) VALUES (?1, ?2)",
                    rusqlite::params![connection.last_insert_rowid(), text],
                )
                .expect("index a message");
        };

        let query = "quokka kalimba";
        let tool_text = format!("{} tool output", "quokka kalimba ".repeat(16));
        for index in 0..250 {
            let id = format!("tool-only-{index:03}");
            tags::testing::index_row(&connection, &id, "claude");
            insert_message(&id, "tool", &tool_text);
        }
        for index in 0..200 {
            let id = format!("conversation-{index:03}");
            tags::testing::index_row(&connection, &id, "claude");
            insert_message(
                &id,
                "user",
                "quokka kalimba appears once in this conversation",
            );
        }

        let unfiltered = sessionwiki::index::search(&connection, query, 200, None, None)
            .expect("search all indexed roles");
        assert_eq!(unfiltered.len(), 200);
        assert!(
            unfiltered
                .iter()
                .all(|hit| hit.row.session_id.starts_with("tool-only-")),
            "tool-only hits must outrank conversational hits in the fixture"
        );

        let rows =
            query_rows_for_test(query, 200, false).expect("search a full conversational page");
        assert_eq!(rows.len(), 200);
        assert!(rows.iter().all(|row| row.id.starts_with("conversation-")));
    }

    #[test]
    fn full_text_search_fills_its_result_limit_after_skipping_sub_agents() {
        let _held = tags::testing::lock();
        let (_directory, connection) = tags::testing::isolated_index();
        for (id, kind, text) in [
            ("sub", "sub", "restic restic restic restic"),
            ("main", "main", "restic cleanup"),
        ] {
            tags::testing::index_row(&connection, id, "codex");
            connection
                .execute(
                    "UPDATE files SET kind = ?2 WHERE session_id = ?1",
                    rusqlite::params![id, kind],
                )
                .unwrap();
            connection
                .execute(
                    "INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', ?2)",
                    rusqlite::params![id, text],
                )
                .unwrap();
            connection
                .execute(
                    "INSERT INTO msgs(rowid, text) VALUES (?1, ?2)",
                    rusqlite::params![connection.last_insert_rowid(), text],
                )
                .unwrap();
        }

        let rows = query_rows_for_test("restic", 1, false).unwrap();
        assert_eq!(
            rows.iter().map(|row| row.id.as_str()).collect::<Vec<_>>(),
            ["main"]
        );
    }

    /// A runtime of the test's own, so a test can hold the index lock without
    /// holding it across an await.
    fn block_on<F: std::future::Future>(future: F) -> F::Output {
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(future)
    }

    /// R2-11's fallback. A destroy that outwaits a running sync pass, such as
    /// a first build, indexes the session on its own from the rows the pass
    /// would write, and does not wait for the pass. The session is then found
    /// by its id with no record left, as after the destroy.
    // Hard-won: ab7d7f49: A session destroyed between sync passes must remain searchable by its ID.
    #[test]
    fn a_destroy_indexes_the_session_itself_when_the_sync_outlasts_the_wait() {
        let _held = tags::testing::lock();
        let (_index_dir, _connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        write_archive(directory.path(), session_id, 1);
        let source = adapter(directory.path(), session_id);

        let started = Instant::now();
        let outcome = block_on(index_before_destroy_with(
            std::future::pending::<Result<()>>(),
            Duration::from_millis(200),
            move || capture_sessions_from(&source, &[session_id.to_owned()]),
            Duration::from_millis(50),
        ));

        assert_eq!(outcome, IndexedBeforeDestroy::WrittenDirectly);
        assert!(
            started.elapsed() < Duration::from_secs(10),
            "the destroy must not wait for the pass: {:?}",
            started.elapsed()
        );
        let found = wiki_session_for_test(session_id, &BTreeSet::new())
            .unwrap()
            .expect("the session is found by its id");
        assert_eq!(found.status, WikiSessionStatus::Archived);
        assert_eq!(found.tool, TOOL);
        assert_eq!(
            found.path,
            PathBuf::from(format!("{}/{session_id}", directory.path().display()))
        );
        assert_eq!(found.title, "the harness title");
        assert_eq!(
            found.harness,
            Some(HarnessKind::Codex),
            "the session's metadata is written beside its row"
        );
        assert!(!found.nothing_to_restore);
    }

    /// While another writer holds the index, as a first build does while it
    /// parses one tool's sessions, the destroy goes ahead and the rows it read
    /// are written once the index is free.
    // Hard-won: ab7d7f49: A busy SessionWiki writer must not make a destroyed session disappear from search.
    #[test]
    fn a_busy_index_takes_the_destroyed_session_once_it_is_free() {
        let _held = tags::testing::lock();
        let (_index_dir, writer) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        write_archive(directory.path(), session_id, 1);
        let source = adapter(directory.path(), session_id);

        block_on(async {
            writer.execute_batch("BEGIN IMMEDIATE").unwrap();
            let outcome = index_before_destroy_with(
                std::future::pending::<Result<()>>(),
                Duration::from_millis(50),
                move || capture_sessions_from(&source, &[session_id.to_owned()]),
                Duration::from_millis(50),
            )
            .await;
            assert_eq!(outcome, IndexedBeforeDestroy::Deferred);
            assert!(
                wiki_session_for_test(session_id, &BTreeSet::new())
                    .unwrap()
                    .is_none(),
                "nothing is written while the other writer holds the index"
            );

            writer.execute_batch("COMMIT").unwrap();
            let deadline = Instant::now() + Duration::from_secs(30);
            while wiki_session_for_test(session_id, &BTreeSet::new())
                .unwrap()
                .is_none()
            {
                assert!(
                    Instant::now() < deadline,
                    "the deferred row never reached the index"
                );
                tokio::time::sleep(Duration::from_millis(50)).await;
            }
        });
    }

    /// A destroy of a session the index already holds as it is now runs no
    /// sync pass, so destroying a workspace or a parent with sub-agents costs
    /// one pass at most. The token compared is the one SessionWiki stored.
    #[test]
    fn a_session_the_index_holds_as_it_is_now_needs_no_indexing() {
        let _held = tags::testing::lock();
        let (_index_dir, _connection) = tags::testing::isolated_index();
        let directory = tempfile::tempdir().unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        let never_prompted = "fedcba9876543210fedcba9876543210";
        write_archive(directory.path(), session_id, 1);
        let source = adapter(directory.path(), session_id);
        let ids = [session_id.to_owned(), never_prompted.to_owned()];

        assert_eq!(
            unindexed(&source, &ids).unwrap(),
            [session_id],
            "a session with no conversation has nothing to index"
        );
        let captured = Arc::new(capture_sessions_from(&source, &ids).unwrap());
        write_captured(&captured).unwrap();
        assert!(unindexed(&source, &ids).unwrap().is_empty());

        // A rename moves the change token, so the row is stale again.
        source
            .sessions
            .lock()
            .unwrap()
            .records
            .get_mut(session_id)
            .unwrap()
            .updated_at = "2099-01-01T00:00:00Z".into();
        assert_eq!(unindexed(&source, &ids).unwrap(), [session_id]);
    }

    // Hard-won: #1259: the stock Aider adapter walks $HOME at startup looking for history files.
    #[test]
    fn adapters_cover_every_supported_harness_and_no_unsupported_tool() {
        use mj_core::config::HarnessProfile;
        let directory = tempfile::tempdir().unwrap();
        let mut config = Config::default();
        for (index, kind) in HarnessKind::ALL.into_iter().enumerate() {
            let home = directory.path().join(format!("home-{index}"));
            std::fs::create_dir_all(&home).unwrap();
            config.profiles.insert(
                format!("profile-{index}"),
                HarnessProfile {
                    enabled: true,
                    environment: Default::default(),
                    context_window_bytes: None,
                    models: Default::default(),
                    legacy_subagents: Default::default(),
                    guardian_review_model: None,
                    codex_profile: None,
                    legacy_muse_auto_review: None,
                    load_balancing_may_consume_credits: false,
                    claude_permission_mode: None,
                    mjolnir_guardian: true,
                    aws: None,
                    ..mj_core::config::HarnessProfile::new(kind, home)
                },
            );
        }
        let mut names: Vec<&str> = native_adapters(&config)
            .iter()
            .map(|adapter| adapter.name())
            .collect();
        names.sort_unstable();
        assert_eq!(
            names,
            [
                "antigravity",
                "claude-code",
                "codex",
                "codex",
                "codex",
                "dsh",
                "grok-build",
                "kimi-code",
                "muse",
                "muse",
                "opencode"
            ],
            "all stores of supported harnesses, none for tools Mjolnir cannot run"
        );
        // Both adapters read one native session root, so profiles that name
        // the same home produce one store rather than two.
        let muse_home = config.profiles["profile-4"].home.clone();
        config.profiles.get_mut("profile-5").unwrap().home = muse_home;
        let muse_adapters = native_adapters(&config)
            .iter()
            .filter(|adapter| adapter.name() == "muse")
            .count();
        assert_eq!(muse_adapters, 1);
    }

    /// Text search against SessionWiki's real schema and query implementation.
    mod text_search {
        use super::super::{SessionTextMatch, SessionTextMatchKind, text_matches_in};
        use std::collections::BTreeSet;

        // Caller holds the shared index lock for the returned directory's lifetime.
        fn index(
            sessions: &[(&str, &[(&str, &str)])],
        ) -> (tempfile::TempDir, rusqlite::Connection) {
            let (directory, connection) = super::super::tags::testing::isolated_index();
            for (id, messages) in sessions {
                super::super::tags::testing::index_row(&connection, id, "mjolnir");
                for (role, text) in *messages {
                    connection
                        .execute(
                            "INSERT INTO messages(session_id, role, text) VALUES (?1, ?2, ?3)",
                            rusqlite::params![id, role, text],
                        )
                        .unwrap();
                    let rowid = connection.last_insert_rowid();
                    connection
                        .execute(
                            "INSERT INTO msgs(rowid, text) VALUES (?1, ?2)",
                            rusqlite::params![rowid, text],
                        )
                        .unwrap();
                }
            }
            (directory, connection)
        }

        fn live(ids: &[&str]) -> BTreeSet<String> {
            ids.iter().map(|id| (*id).to_owned()).collect()
        }

        fn matches(kinds: &[(&str, SessionTextMatchKind)]) -> Vec<SessionTextMatch> {
            kinds
                .iter()
                .map(|(id, kind)| SessionTextMatch {
                    session_id: (*id).to_owned(),
                    kind: *kind,
                })
                .collect()
        }

        // Hard-won: 84c6e0274: Live search treated phrase delimiters as literal quote characters.
        #[test]
        fn golden_sessions_filter_search() {
            use std::fmt::Write as _;

            let _held = super::super::tags::testing::lock();
            let (_directory, connection) = index(&[
                ("said-by-user", &[("user", "please fix the Zebra crossing")]),
                ("said-by-agent", &[("assistant", "the zebra is fixed")]),
                (
                    "only-in-tool",
                    &[("tool", "zebra stack trace"), ("user", "hello")],
                ),
                (
                    "both",
                    &[("assistant", "a ZEBRA appears"), ("user", "a zebra please")],
                ),
                ("gone", &[("user", "zebra")]),
                (
                    "billing",
                    &[("assistant", "October 1–31, USD before credits: café 東京")],
                ),
                (
                    "scattered",
                    &[("user", "credits arrive after the USD before taxes")],
                ),
                ("split", &[("user", "USD before"), ("assistant", "credits")]),
                (
                    "quoted",
                    &[("user", "a literal \"quoted phrase\"; caféine")],
                ),
                ("short", &[("assistant", r"qx qy % _ \")]),
                ("phrase-only-in-tool", &[("tool", "USD before credits")]),
            ]);
            let initial_live = live(&["said-by-user", "said-by-agent", "only-in-tool", "both"]);
            let found = text_matches_in(
                &connection,
                "zebra",
                &initial_live,
                &super::super::top_level::Snapshot::default(),
            )
            .unwrap();
            assert_eq!(
                found,
                matches(&[
                    ("both", SessionTextMatchKind::User),
                    ("said-by-agent", SessionTextMatchKind::Agent),
                    ("said-by-user", SessionTextMatchKind::User),
                ])
            );
            let mut rendered = format!(
                "=== controller text search response ({} matches) ===\n{}\n",
                found.len(),
                serde_json::to_string_pretty(&found).unwrap()
            );
            let live = live(&[
                "billing",
                "scattered",
                "split",
                "quoted",
                "short",
                "phrase-only-in-tool",
            ]);
            let sessions: std::collections::BTreeMap<_, _> =
                sessionwiki::index::recent(&connection, 100, None, None, None, true)
                    .unwrap()
                    .into_iter()
                    .filter(|row| live.contains(&row.session_id))
                    .map(|row| {
                        let session =
                            sessionwiki::index::session_from_index(&connection, &row).unwrap();
                        (row.session_id, session)
                    })
                    .collect();
            for query in [
                "\"usd before credits\"",
                "usd before credits",
                "october \"usd before credits\"",
                "\"usd before credits",
                "\"\"\"quoted phrase\"\"\"",
                "\"qx\" \"qy\"",
                "qx %_",
                "\"%\"",
                "\"_\"",
                "\"\\\"",
                "\"cafe\u{301}\"",
                "\"東京\"",
                "café caf",
                "\"\"",
                "\" \"",
            ] {
                let found = text_matches_in(
                    &connection,
                    query,
                    &live,
                    &super::super::top_level::Snapshot::default(),
                )
                .unwrap();
                // The independently shipped index and our previews must agree
                // on the same query, including escapes and short/CJK terms.
                let indexed = sessionwiki::index::search_with_roles(
                    &connection,
                    query,
                    100,
                    Some("mjolnir"),
                    None,
                    Some(super::super::CONVERSATION_ROLES),
                )
                .unwrap();
                let indexed_ids: BTreeSet<_> = indexed
                    .iter()
                    .filter(|hit| live.contains(&hit.row.session_id))
                    .map(|hit| hit.row.session_id.as_str())
                    .collect();
                assert_eq!(
                    found
                        .iter()
                        .map(|hit| hit.session_id.as_str())
                        .collect::<BTreeSet<_>>(),
                    indexed_ids,
                    "index disagreement for {query:?}"
                );
                writeln!(rendered, "=== query {query:?} ===").unwrap();
                writeln!(
                    rendered,
                    "{}",
                    serde_json::to_string_pretty(&found).unwrap()
                )
                .unwrap();
                for id in sessions.keys() {
                    let preview =
                        super::super::fts_hit_transcript(&connection, id, query, 0, 4_000).unwrap();
                    assert_eq!(
                        !preview.blocks.is_empty(),
                        indexed_ids.contains(id.as_str()),
                        "preview disagreement for {query:?} in {id}"
                    );
                    if !preview.blocks.is_empty() {
                        writeln!(rendered, "preview {id}:").unwrap();
                        writeln!(
                            rendered,
                            "{}",
                            serde_json::to_string_pretty(&preview).unwrap()
                        )
                        .unwrap();
                    }
                }
            }
            mj_core::golden::assert_golden(
                env!("CARGO_MANIFEST_DIR"),
                "sessions-filter-search",
                &rendered,
            );
        }

        #[test]
        fn short_tokens_match_with_explicit_prefixes() {
            let _held = super::super::tags::testing::lock();
            let (_directory, connection) = index(&[
                ("a", &[("user", "go to the zoo P2 v2")]),
                ("b", &[("assistant", "zoo")]),
                ("c", &[("tool", "zoo")]),
            ]);
            assert_eq!(
                text_matches_in(
                    &connection,
                    "zo*",
                    &live(&["a", "b", "c"]),
                    &super::super::top_level::Snapshot::default(),
                )
                .unwrap(),
                matches(&[
                    ("a", SessionTextMatchKind::User),
                    ("b", SessionTextMatchKind::Agent),
                ])
            );
            for query in ["P2", "v2"] {
                assert_eq!(
                    text_matches_in(
                        &connection,
                        query,
                        &live(&["a"]),
                        &super::super::top_level::Snapshot::default()
                    )
                    .unwrap(),
                    matches(&[("a", SessionTextMatchKind::User)])
                );
            }
            // Punctuation is handled by the native tokenizer.
            assert_eq!(
                text_matches_in(
                    &connection,
                    "%z",
                    &live(&["a"]),
                    &super::super::top_level::Snapshot::default(),
                )
                .unwrap(),
                Vec::new()
            );
        }
    }
}
