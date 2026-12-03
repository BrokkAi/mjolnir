//! Transcript conversion and presentation rules shared by terminal and web clients.
use agent_client_protocol::v1::schema::{Plan, ToolCall, ToolCallStatus};
use mj_core::config::ToolOutput;
use mj_core::elicitation::ElicitationRequest;
use mj_core::hex::lower_hex;
use mj_core::state::{MaterializedSession, TerminalOutputRecord, TranscriptBody, TranscriptItem};
use serde::Deserialize;
use sha2::{Digest, Sha256};
use std::collections::{BTreeMap, BTreeSet};
use std::hash::{Hash, Hasher};
use std::sync::Arc;

use crate::web::{BrowserDiffStat, BrowserTranscript, BrowserTranscriptEntry};
use mj_transcript::transcript::*;
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum TranscriptRenderMode {
    Rich,
    Raw,
}

impl TranscriptRenderMode {
    pub fn toggled(self) -> Self {
        match self {
            Self::Rich => Self::Raw,
            Self::Raw => Self::Rich,
        }
    }
}

/// Whether an entry renders on its own, renders nothing, or heads a collapsed
/// streak of completed tools and thoughts.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum EntryCollapse {
    None,
    /// A completed tool the user explicitly opened. It is a streak boundary
    /// and renders its provider title plus all available details in Rich mode.
    Expanded,
    /// Member of a collapsed run whose summary renders on the run head.
    Hidden,
    /// Detail the decluttered feed leaves out.
    Omitted,
    /// Head of a collapsed streak spanning `self..end` (end exclusive).
    Summary {
        end: usize,
        fingerprint: u64,
    },
}

pub const BROWSER_LINE_BYTES: usize = 4 * 1024;

/// A collapsed summary and the text revealed when the reader opens it.
#[derive(Debug, Clone, PartialEq, Eq, serde::Serialize)]
pub struct TranscriptDisclosure {
    pub summary: Vec<String>,
    pub body: Vec<String>,
}

/// Interpret system notices once for terminal and browser disclosures.
pub fn transcript_disclosures<'a>(
    role: ChatRole,
    lines: impl Iterator<Item = &'a str>,
) -> Vec<TranscriptDisclosure> {
    if role != ChatRole::System {
        return Vec::new();
    }
    let lines: Vec<_> = lines.collect();
    match lines.first().copied() {
        Some("Mailbox events:") => {
            let mut events: Vec<TranscriptDisclosure> = Vec::new();
            for line in &lines[1..] {
                // Event bullets have two spaces; report bodies have four.
                if let Some(header) = line.strip_prefix("  - ") {
                    events.push(TranscriptDisclosure {
                        summary: vec![header.to_owned()],
                        body: Vec::new(),
                    });
                } else if let Some(event) = events.last_mut() {
                    event
                        .body
                        .push(line.strip_prefix("    ").unwrap_or(line).to_owned());
                }
            }
            events
        }
        Some(
            "Before-push review override requested by the agent. The agent declined to fix these findings:",
        ) => {
            let mut findings: Vec<String> = Vec::new();
            let mut in_finding = false;
            let mut truncated = false;
            for line in &lines[1..] {
                if *line == "…[overrides truncated]…" {
                    truncated = true;
                    break;
                }
                if line.starts_with("Overridden synthesis (review ") {
                    break;
                }
                if let Some(finding) = line.strip_prefix("- Finding: ") {
                    findings.push(finding.to_owned());
                    in_finding = true;
                } else if line.starts_with("  Reason: ") {
                    in_finding = false;
                } else if in_finding && let Some(finding) = findings.last_mut() {
                    finding.push(' ');
                    finding.push_str(line);
                }
            }
            if findings.is_empty() {
                return Vec::new();
            }
            let mut summary = findings
                .iter()
                .map(|finding| {
                    format!(
                        "- {}",
                        finding.split_whitespace().collect::<Vec<_>>().join(" ")
                    )
                })
                .collect::<Vec<_>>();
            if truncated {
                summary.push("…[overrides truncated]…".into());
            }
            vec![TranscriptDisclosure {
                summary,
                body: lines.into_iter().map(str::to_owned).collect(),
            }]
        }
        _ => Vec::new(),
    }
}

/// The historical reader uses the canonical text interpretation on both
/// surfaces, without the live feed's presentation collapse or tail clipping.
#[derive(Debug, Clone, serde::Serialize)]
pub struct HistoryEntry {
    pub stable_id: String,
    /// Stored transcript position: the browser orders history by it and
    /// matches it against live rows, whose ids are these positions.
    pub position: u64,
    pub role: &'static str,
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub tool_detail_trimmed: bool,
    pub text: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub recorded_at_ms: Option<i64>,
}

pub fn history_entries(page: &mj_core::storage::TranscriptHistoryPage) -> Vec<HistoryEntry> {
    page.items
        .iter()
        .map(|item| HistoryEntry {
            stable_id: item.stable_id.clone(),
            position: item.position,
            role: mj_core::transcript::transcript_item_role(&item.body),
            tool_detail_trimmed: item.body.has_trimmed_detail(),
            text: match &item.body {
                TranscriptBody::Message { event } => mj_core::transcript::sanitize_terminal_text(
                    event.message_text().expect("message entry metadata"),
                ),
                _ => mj_transcript::transcript::transcript_item_text(item),
            },
            label: match &item.body {
                TranscriptBody::Message { event } => Some(event.message_label()),
                _ => None,
            },
            recorded_at_ms: matches!(&item.body, TranscriptBody::Message { .. })
                .then_some(item.created_at_ms),
        })
        .collect()
}

pub fn browser_transcript(
    source_entries: &[ChatEntry],
    latest_seq: u64,
    last_compaction_seq: u64,
    after_seq: Option<u64>,
) -> BrowserTranscript {
    let collapsed_restarts =
        collapsed_session_restart_states(source_entries, TranscriptRenderMode::Rich);
    // A disclosure needs the identity of a single stored tool. Keep these
    // rows outside the browser's synthetic groups.
    let detail_rows = source_entries
        .iter()
        .filter(|entry| entry.tool_detail_trimmed)
        .map(|entry| entry.start_seq)
        .collect();
    let collapse = entry_collapse_states(
        source_entries,
        TranscriptRenderMode::Rich,
        ToolOutput::Grouped,
        &detail_rows,
    );
    let restart_collapse_window_start = restart_collapse_window_start_seq(
        source_entries,
        &collapsed_restarts,
        TranscriptRenderMode::Rich,
    );
    browser_transcript_collapsed(
        source_entries,
        &collapse,
        latest_seq,
        last_compaction_seq,
        after_seq,
        restart_collapse_window_start,
    )
}

fn browser_transcript_collapsed(
    source_entries: &[ChatEntry],
    collapse: &[EntryCollapse],
    latest_seq: u64,
    last_compaction_seq: u64,
    after_seq: Option<u64>,
    restart_collapse_window_start: Option<u64>,
) -> BrowserTranscript {
    let mut entries = browser_projection_entries(source_entries, collapse, last_compaction_seq)
        .into_iter()
        .map(|entry| browser_entry(&entry))
        .collect::<Vec<_>>();
    entries.retain(|entry| !entry.lines.is_empty());
    // A collapse can remove an entry a viewer already received even when
    // older, unrelated entries remain in the window. Move the reset
    // boundary to the newest replacement marker so the append-only web
    // feed is rebuilt in that case; the server applies this same boundary
    // to cached projections when serving `after_seq` deltas.
    let window_start_seq = entries
        .iter()
        .map(|entry| entry.id)
        .min()
        .unwrap_or(latest_seq)
        .max(restart_collapse_window_start.unwrap_or_default());
    let reset = after_seq.is_some_and(|after| after < window_start_seq);
    if let Some(after) = after_seq.filter(|_| !reset) {
        entries.retain(|entry| entry.updated_seq > after);
    }
    BrowserTranscript {
        latest_seq,
        presentation_key: rich_presentation_key(source_entries, collapse, last_compaction_seq),
        window_start_seq,
        reset,
        entries: entries.into_iter().map(Arc::new).collect(),
    }
}

pub fn materialized_chat_entries(session: &MaterializedSession) -> Vec<ChatEntry> {
    materialized_chat_entries_with_diffstats(session, &BTreeMap::new())
}

pub fn materialized_chat_entries_with_diffstats(
    session: &MaterializedSession,
    diffstats: &BTreeMap<String, Vec<String>>,
) -> Vec<ChatEntry> {
    let mut entries = session
        .transcript
        .iter()
        .map(|item| {
            materialized_chat_entry_with_diffstats(
                item,
                session.applied_event_ordinal,
                diffstats.get(&item.stable_id),
            )
        })
        .collect::<Vec<_>>();
    apply_entry_list_rules(&mut entries, &session.pending_elicitations);
    entries
}

/// How many transcript items a freshly opened chat converts on the caller's
/// thread. Several screens of scrollback are ready in the first frame, and the
/// rest of the history is converted off the event loop; a long session has
/// thousands of items, and converting them all inline costs seconds.
pub const TAIL_SEED_ITEMS: usize = 256;

/// Entries for the transcript items in `items`, which is a prefix of a
/// session's transcript. Runs off the event loop, so it takes the items by
/// slice rather than the session.
/// List-wide rules run after the caller splices these into the visible tail.
pub fn materialized_prefix_entries(items: &[Arc<TranscriptItem>], frontier: u64) -> Vec<ChatEntry> {
    items
        .iter()
        .map(|item| materialized_chat_entry_with_diffstats(item, frontier, None))
        .collect()
}

/// Rebuilds the entry list, keeping the entries whose transcript item did not
/// change. An unchanged item is the same `Arc` as in the previous projection,
/// so pointer identity settles reuse without reading a single field. The
/// field comparison is the fallback for items that were rebuilt with equal
/// content, which is what a restore from the canonical log produces.
///
/// `skip` is the number of leading transcript items that are not converted
/// yet, so `previous` lines up with `session.transcript[skip..]`. It is zero
/// for a complete projection.
pub fn materialized_chat_entries_reusing(
    session: &MaterializedSession,
    skip: usize,
    previous: Vec<ChatEntry>,
) -> Vec<ChatEntry> {
    let mut previous = previous.into_iter().peekable();
    let mut entries = session
        .transcript
        .iter()
        .skip(skip)
        .map(|item| {
            // A bounded canonical tail slides forward as messages arrive.
            // Align by durable position so appending one message does not
            // reparse every unchanged tool body in the window.
            while previous
                .peek()
                .is_some_and(|entry| entry.start_seq < item.position)
            {
                previous.next();
            }
            if previous
                .peek()
                .is_none_or(|entry| entry.start_seq != item.position)
            {
                return materialized_chat_entry_with_diffstats(
                    item,
                    session.applied_event_ordinal,
                    None,
                );
            }
            let Some(mut entry) = previous.next() else {
                return materialized_chat_entry_with_diffstats(
                    item,
                    session.applied_event_ordinal,
                    None,
                );
            };
            if entry.source.is(item) {
                entry.seq = item_update_ordinal(item, session.applied_event_ordinal);
                return entry;
            }
            if entry_matches_transcript_item(&entry, item) {
                entry.seq = item_update_ordinal(item, session.applied_event_ordinal);
                entry.stable_id = Some(item.stable_id.clone());
                entry.tool_detail_trimmed = item.body.has_trimmed_detail();
                entry.source = TranscriptSource(Some(item.clone()));
                return entry;
            }
            materialized_chat_entry_with_diffstats(item, session.applied_event_ordinal, None)
        })
        .collect::<Vec<_>>();
    apply_entry_list_rules(&mut entries, &session.pending_elicitations);
    entries
}

/// Update list-wide presentation after a build or splice, including reused
/// rows. The session's pending requests own which permissions are open.
pub fn apply_entry_list_rules(entries: &mut [ChatEntry], pending: &[ElicitationRequest]) {
    let open = pending
        .iter()
        .filter_map(|request| request.tool_permission.as_ref()?.tool_call_id.as_deref())
        .map(mj_transcript::tool_item_id)
        .collect::<BTreeSet<_>>();
    for entry in entries.iter_mut() {
        entry.awaiting_approval = !open.is_empty()
            && entry.role == ChatRole::Tool
            && match &entry.source.0 {
                Some(item) => open.contains(&item.stable_id),
                // Direct ACP replay keeps the raw call ID for tool updates.
                None => entry
                    .tool_call_id
                    .as_deref()
                    .is_some_and(|id| open.contains(&mj_transcript::tool_item_id(id))),
            };
    }

    suppress_duplicate_standalone_terminal_output(entries);
    mark_tools_ended_after_interrupt(entries);
    hide_explained_harness_turn_markers(entries);
}

/// Keep an "Agent continued on its own" marker out of the decluttered feed when
/// a neighbouring row already shows what started the turn: the mail a wake
/// delivered just before its own marker, or the context compaction that is
/// the turn's first row. Mail a hook delivered during an earlier turn does
/// not explain the next one. Raw mode still shows every marker. The rule runs on every
/// build and splice, so a marker hides once its compaction row arrives.
fn hide_explained_harness_turn_markers(entries: &mut [ChatEntry]) {
    fn item(entry: Option<&ChatEntry>) -> Option<&TranscriptItem> {
        entry.and_then(|entry| entry.source.0.as_deref())
    }
    for index in 0..entries.len() {
        if !item(entries.get(index)).is_some_and(TranscriptItem::is_harness_turn_marker) {
            continue;
        }
        let after_mail = entries[index]
            .source
            .0
            .as_deref()
            .is_some_and(TranscriptItem::is_mailbox_wake_marker)
            && index
                .checked_sub(1)
                .and_then(|previous| item(entries.get(previous)))
                .is_some_and(TranscriptItem::is_mailbox_delivery);
        let before_compaction =
            item(entries.get(index + 1)).is_some_and(TranscriptItem::is_context_compaction);
        entries[index].raw_only = after_mail || before_compaction;
    }
}

/// Marks each completed tool call whose turn was interrupted while it still
/// ran. Codex keeps a command going after an interrupt ends the turn and
/// reports it completed when it ends on its own, which read as the
/// interrupted turn's finished work (R10-1). A tool belongs to the turn that
/// the next prompt ends; it ended after the interruption when its item last
/// changed after that turn's "Interrupted" marker was recorded.
pub fn mark_tools_ended_after_interrupt(entries: &mut [ChatEntry]) {
    let mut interrupted_at = None;
    for entry in entries.iter_mut().rev() {
        let Some(item) = entry.source.0.as_ref() else {
            entry.ended_after_interrupt = false;
            continue;
        };
        match &item.body {
            TranscriptBody::User { .. } => interrupted_at = None,
            TranscriptBody::System { .. }
                if item.stable_id.starts_with(HARNESS_TURN_ITEM_PREFIX) =>
            {
                interrupted_at = None;
            }
            TranscriptBody::System { .. }
                if item.stable_id.starts_with(TURN_INTERRUPTED_ITEM_PREFIX) =>
            {
                interrupted_at = Some(item.created_at_ms);
            }
            _ => {}
        }
        entry.ended_after_interrupt = entry.role == ChatRole::Tool
            && entry.tool_status == Some(ToolStatus::Completed)
            && interrupted_at.is_some_and(|at| item.last_changed_at_ms > at);
    }
}

/// Hide a legacy standalone result from Rich surfaces when a completed tool
/// already carries the exact same raw result. New projections attach and
/// remove this duplicate at the source; this pass keeps transcripts projected
/// by an older Hel release equally quiet after an upgrade.
pub fn suppress_duplicate_standalone_terminal_output(entries: &mut [ChatEntry]) {
    if !entries.iter().any(|entry| {
        entry
            .source
            .0
            .as_ref()
            .is_some_and(|item| matches!(&item.body, TranscriptBody::TerminalOutput { .. }))
    }) {
        return;
    }
    let tools = entries
        .iter()
        .filter_map(|entry| entry.source.0.as_ref())
        .filter(|item| matches!(&item.body, TranscriptBody::Tool { .. }))
        .cloned()
        .collect::<Vec<_>>();
    for entry in entries {
        let Some(item) = entry.source.0.as_ref() else {
            continue;
        };
        let TranscriptBody::TerminalOutput { record, .. } = &item.body else {
            continue;
        };
        let digest = record.raw_result_digest();
        entry.raw_only = record.exited_cleanly()
            || tools.iter().any(|tool| {
                let TranscriptBody::Tool { call, .. } = &tool.body else {
                    unreachable!("filtered to tool transcript items above");
                };
                call.matches_raw_result(record, &digest)
            });
    }
}

pub fn entry_matches_transcript_item(entry: &ChatEntry, item: &TranscriptItem) -> bool {
    entry
        .source
        .0
        .as_ref()
        .is_none_or(|source| source.as_ref() == item)
        && entry.start_seq == item.position
        && entry.recorded_at_ms == Some(item.created_at_ms)
        && entry.revision == u64::try_from(item.last_changed_at_ms).unwrap_or_default()
        && entry.role == entry_role(item)
        && match &item.body {
            TranscriptBody::Agent { .. } | TranscriptBody::Thought { .. } => {
                entry.message_id.as_deref() == Some(item.stable_id.as_str())
            }
            TranscriptBody::Tool { .. } => {
                entry.tool_call_id.as_deref() == Some(item.stable_id.as_str())
            }
            _ => true,
        }
}

/// The role one transcript item renders under.
///
/// The matcher and the builder both read it, so an entry is reused only when
/// it would be rebuilt the same way.
pub fn entry_role(item: &TranscriptItem) -> ChatRole {
    match &item.body {
        // A prompt Hel generated for a review is a control-origin record.
        // Rendering it as the user's would put words in their mouth, so it
        // reads as Hel's own line instead.
        TranscriptBody::User { content } => {
            if mj_core::continuation::is_control_origin_prompt(&materialized_content_text(content))
            {
                ChatRole::System
            } else {
                ChatRole::User
            }
        }
        TranscriptBody::Message { .. } => ChatRole::Message,
        TranscriptBody::Agent { .. } => ChatRole::Agent,
        TranscriptBody::Thought { .. } => ChatRole::Thought,
        TranscriptBody::Tool { .. } => ChatRole::Tool,
        TranscriptBody::Plan { .. } => ChatRole::Plan,
        TranscriptBody::PlanProposal { .. } => ChatRole::PlanProposal,
        TranscriptBody::System { .. } | TranscriptBody::TerminalOutput { .. } => ChatRole::System,
    }
}

pub fn materialized_chat_entry(item: &Arc<TranscriptItem>, frontier: u64) -> ChatEntry {
    materialized_chat_entry_with_diffstats(item, frontier, None)
}

/// The latest relay ordinal at which this item's rendered form can have
/// changed. It is the entry's update cursor, so a remote viewer polling with
/// `after_seq` receives an entry again only when the projection says the entry
/// moved: stamping every entry with the frontier retransmits the whole window
/// on every event.
///
/// Overshooting is safe and undershooting is not, so an item whose changes the
/// projection records no ordinal for keeps the frontier. Those are the bodies
/// the projection edits in place — thoughts, tool calls, plans, and loose
/// terminal output — and they stay conservative until the projection records a
/// change ordinal for them the way it already does for agent messages.
pub fn item_update_ordinal(item: &TranscriptItem, frontier: u64) -> u64 {
    let latest = match &item.body {
        // Created once and never revisited, so the creating event is exact.
        TranscriptBody::Message { .. }
        | TranscriptBody::User { .. }
        | TranscriptBody::System { .. }
        | TranscriptBody::PlanProposal { .. } => item.position,
        // Every appended chunk records the ordinal that appended it. Closing
        // the stream is the only other edit and nothing rendered reads it.
        TranscriptBody::Agent { .. } => item.latest_content_event_ordinal.unwrap_or(frontier),
        TranscriptBody::Thought { .. }
        | TranscriptBody::Tool { .. }
        | TranscriptBody::Plan { .. }
        | TranscriptBody::TerminalOutput { .. } => frontier,
    };
    latest.max(item.position)
}

pub fn materialized_chat_entry_with_diffstats(
    item: &Arc<TranscriptItem>,
    frontier: u64,
    exact_diffstats: Option<&Vec<String>>,
) -> ChatEntry {
    materialized_chat_entry_with_outputs(
        item,
        &TerminalOutputs::of([item.as_ref()]),
        frontier,
        exact_diffstats,
    )
}

fn decode_tool_call(
    item: &TranscriptItem,
    call: &mj_core::transcript::OpaqueToolCall,
) -> Option<ToolCall> {
    call.decode()
        .map_err(|error| {
            tracing::warn!(stable_id = %item.stable_id, %error,
            "could not decode a stored tool call; rendering it as invalid");
        })
        .ok()
}

fn tool_raw_only(call: &ToolCall, outputs: &[TerminalOutputRecord]) -> bool {
    mj_core::acp::is_fallback_terminal_tool_call(call)
        && !outputs.is_empty()
        && outputs.iter().all(TerminalOutputRecord::exited_cleanly)
}

pub fn materialized_chat_entry_with_outputs(
    item: &Arc<TranscriptItem>,
    outputs: &TerminalOutputs<'_>,
    frontier: u64,
    exact_diffstats: Option<&Vec<String>>,
) -> ChatEntry {
    let mut entry = match &item.body {
        TranscriptBody::User { content } => ChatEntry::plain(
            item.position,
            entry_role(item),
            materialized_content_text(content),
        ),
        TranscriptBody::Message { event } => ChatEntry::received_message(item.position, event),
        TranscriptBody::Agent { chunks, .. } => ChatEntry::plain(
            item.position,
            ChatRole::Agent,
            materialized_chunks_text(chunks),
        ),
        TranscriptBody::Thought { chunks, .. } => ChatEntry::plain(
            item.position,
            ChatRole::Thought,
            materialized_chunks_text(chunks),
        ),
        TranscriptBody::Tool {
            call, presentation, ..
        } => {
            let terminal_outputs = outputs.for_tool(&item.stable_id);
            let call = decode_tool_call(item, call);
            let mut entry = ChatEntry::tool(
                item.position,
                call.as_ref()
                    .map_or("[invalid tool call]", |call| call.title.as_str()),
                Some(item.stable_id.clone()),
                call.as_ref()
                    .map_or(ToolStatus::Pending, |call| tool_status(&call.status)),
            );
            if let Some(call) = call {
                let mut presentation =
                    materialized_tool_call_presentation(presentation.as_deref(), &call);
                // Inline chat still shows the full command while the raw call
                // is available. The materialized row stores only its label.
                if presentation.source.is_empty() {
                    presentation.source = tool_call_presentation(&call).source;
                }
                entry.tool_summary = Some(presentation.summary.clone());
                entry.tool_presentation = Some(presentation);
                entry.tool_input = call.raw_input.clone();
                entry.tool_error = tool_error_detail(call.raw_output.as_ref());
                let fallback_terminal = mj_core::acp::is_fallback_terminal_tool_call(&call);
                entry.tool_content = tool_content_details(
                    &call.content,
                    &terminal_outputs,
                    call.raw_output.as_ref(),
                    tool_status(&call.status),
                );
                entry.tool_diffstats = exact_diffstats
                    .cloned()
                    .unwrap_or_else(|| tool_diff_paths(&call.content));
                entry.tool_locations = tool_location_details(&call.locations);
                // Successful fallback calls replace the successful standalone
                // terminal blocks Rich already omitted. Raw mode still keeps
                // every command, while failures remain visible everywhere.
                entry.raw_only = tool_raw_only(&call, &terminal_outputs);
                if fallback_terminal && call.status == ToolCallStatus::Failed {
                    let details = std::mem::take(&mut entry.tool_content);
                    if !details.is_empty() {
                        entry.text.push('\n');
                        entry.text.push_str(&details.join("\n"));
                        // Raw keeps the provider title plus its captured
                        // output in `text`. Rich/browser need the same
                        // failed-call detail while reading the compact
                        // presentation field, so append it only to this
                        // display value; the cached parser metadata remains
                        // the clean command summary above.
                        if let Some(summary) = &mut entry.tool_summary {
                            summary.push('\n');
                            summary.push_str(&details.join("\n"));
                        }
                    }
                }
            }
            entry
        }
        TranscriptBody::TerminalOutput {
            record,
            first_error_line,
            ..
        } => {
            let detail = terminal_output_detail(record);
            let text = match first_error_line {
                Some(error) => format!("{error}\n{detail}"),
                None => detail,
            };
            let mut entry = ChatEntry::plain(
                item.position,
                ChatRole::System,
                sanitize_terminal_text(&text),
            );
            // Output no tool call refers to is a whole block per command. A
            // command that ended cleanly says nothing the decluttered feed
            // needs, so only the raw transcript carries it; anything abnormal
            // stays visible everywhere.
            entry.raw_only = record.exited_cleanly();
            entry
        }
        TranscriptBody::Plan { plan } => ChatEntry::plan(
            item.position,
            Plan::deserialize(plan)
                .map(|plan| plan.entries)
                .unwrap_or_else(|error| {
                    tracing::warn!(
                        stable_id = %item.stable_id,
                        %error,
                        "could not decode a stored plan; rendering it empty"
                    );
                    Vec::new()
                })
                .into_iter()
                .map(|line| PlanLine {
                    text: sanitize_terminal_text(&line.content),
                    status: plan_status(&line.status),
                })
                .collect(),
        ),
        TranscriptBody::PlanProposal { plan, .. } => {
            ChatEntry::plain(item.position, ChatRole::PlanProposal, plan)
        }
        TranscriptBody::System { text } => ChatEntry::plain(item.position, ChatRole::System, text),
    };
    entry.seq = item_update_ordinal(item, frontier);
    entry.recorded_at_ms = Some(item.created_at_ms);
    entry.revision = u64::try_from(item.last_changed_at_ms).unwrap_or_default();
    // A finished call is not updated again, so its last change is its end.
    if entry.role == ChatRole::Tool
        && matches!(
            entry.tool_status,
            Some(ToolStatus::Completed | ToolStatus::Failed)
        )
    {
        entry.tool_ended_at_ms = Some(item.last_changed_at_ms);
    }
    if matches!(
        &item.body,
        TranscriptBody::Agent { .. } | TranscriptBody::Thought { .. }
    ) {
        entry.message_id = Some(item.stable_id.clone());
    }
    entry.stable_id = Some(item.stable_id.clone());
    entry.tool_detail_trimmed = item.body.has_trimmed_detail();
    entry.source = TranscriptSource(Some(item.clone()));
    entry
}

/// Render a reloaded body with the same identity and timestamps as its row.
pub fn tool_detail_chat_entry(
    original: &Arc<TranscriptItem>,
    frontier: u64,
    body: TranscriptBody,
) -> ChatEntry {
    let item = Arc::new(TranscriptItem {
        body,
        ..original.as_ref().clone()
    });
    let diffstats = materialized_tool_diffstats(&item);
    materialized_chat_entry_with_diffstats(&item, frontier, diffstats.as_ref())
}

pub fn tool_detail_patches(
    call: &mj_core::transcript::OpaqueToolCall,
) -> Vec<mj_core::diff::DiffPatch> {
    use agent_client_protocol::v1::schema::ToolCallContent;

    call.decode()
        .map(|decoded| {
            decoded
                .content
                .iter()
                .filter_map(|part| match part {
                    ToolCallContent::Diff(diff) => Some(mj_core::diff::patch_of(diff)),
                    _ => None,
                })
                .collect()
        })
        .unwrap_or_default()
}

pub fn user_label(entry: &ChatEntry) -> &'static str {
    if entry
        .source
        .0
        .as_ref()
        .is_some_and(|item| item.stable_id.starts_with("user:quota-retry-"))
    {
        return "Automatic · quota recovery";
    }
    if entry
        .source
        .0
        .as_ref()
        .and_then(|item| item.stable_id.strip_prefix("user:"))
        .is_some_and(mj_core::relay::is_capacity_retry_command)
    {
        "Automatic · server retry"
    } else {
        "You"
    }
}

pub fn browser_entry(entry: &ChatEntry) -> BrowserTranscriptEntry {
    let (role, label) = match entry.role {
        ChatRole::User => ("user", user_label(entry).to_owned()),
        ChatRole::Message => (
            "message",
            entry
                .incoming_message
                .as_ref()
                .expect("message entry metadata")
                .message_label(),
        ),
        ChatRole::Agent => ("agent", "Agent".to_owned()),
        ChatRole::Thought => ("thought", "Thinking".to_owned()),
        ChatRole::Tool => ("tool", format!("Tool · {}", tool_state_name(entry))),
        ChatRole::Plan => ("plan", "Plan".to_owned()),
        ChatRole::PlanProposal => ("plan-proposal", "Proposed plan".to_owned()),
        ChatRole::System => ("system", "Mjolnir".to_owned()),
    };
    let source = if entry.role == ChatRole::Plan {
        entry
            .plan
            .iter()
            .map(|line| {
                let marker = match line.status {
                    PlanStatus::Pending => "○",
                    PlanStatus::Running => "●",
                    PlanStatus::Completed => "✓",
                };
                format!("{marker} {}", line.text)
            })
            .collect::<Vec<_>>()
    } else if entry.role == ChatRole::Tool {
        // The remote viewer mirrors the TUI's Rich feed: the parser-derived
        // summary plus any diffstat, not the full Raw detail. Summaries are
        // present while a call is pending too, so the title never changes
        // shape merely because the call completed.
        std::iter::once(
            entry
                .tool_summary
                .as_deref()
                .unwrap_or(&entry.text)
                .to_owned(),
        )
        .chain(entry.tool_diffstats.clone())
        .collect()
    } else {
        entry.text.lines().map(str::to_owned).collect()
    };
    // Expanded notices retain the stored text, including long review paragraphs.
    let disclosures = transcript_disclosures(entry.role, source.iter().map(String::as_str));
    BrowserTranscriptEntry {
        command_id: entry.source.0.as_ref().and_then(|item| {
            item.stable_id
                .strip_prefix("user:")
                .or_else(|| item.stable_id.strip_prefix("shell:"))
                .map(str::to_owned)
        }),
        stable_id: match entry.role {
            ChatRole::Message => entry.message_id.clone(),
            ChatRole::Tool => entry.stable_id.clone(),
            _ if entry
                .source
                .0
                .as_ref()
                .is_some_and(|item| matches!(item.body, TranscriptBody::TerminalOutput { .. })) =>
            {
                entry.stable_id.clone()
            }
            _ => None,
        },
        tool_detail_trimmed: entry.tool_detail_trimmed,
        id: entry.start_seq,
        updated_seq: entry.seq,
        role,
        label,
        recorded_at_ms: entry.recorded_at_ms,
        tool_ended_at_ms: entry.tool_ended_at_ms,
        disclosures,
        generated: entry.role == ChatRole::User && !entry.is_user_authored(),
        lines: source
            .into_iter()
            .map(|line| {
                if entry.role == ChatRole::Message {
                    line
                } else {
                    truncate_browser_line(&line)
                }
            })
            .collect(),
        glyph: entry_glyph(entry),
        tone: entry_tone(entry),
        tool_status: (entry.role == ChatRole::Tool).then(|| tool_state_name(entry)),
        diffstats: entry
            .tool_diffstats
            .iter()
            .filter_map(|line| parse_diffstat(line))
            .collect(),
    }
}

/// Build the rows the browser receives from the same collapse decisions the
/// Rich terminal renderer uses. A synthetic row is a normal `ChatEntry` so it
/// can share labels, timestamps, tool state, and the update cursor with the
/// rest of the projection.
pub fn browser_projection_entries(
    entries: &[ChatEntry],
    collapse: &[EntryCollapse],
    last_compaction_seq: u64,
) -> Vec<ChatEntry> {
    let mut projected = Vec::new();
    let mut index = 0;
    while index < entries.len() {
        match collapse[index] {
            EntryCollapse::None => {
                let entry = &entries[index];
                if entry.start_seq > last_compaction_seq && !entry.raw_only {
                    projected.push(entry.clone());
                }
                index += 1;
            }
            EntryCollapse::Expanded => {
                let entry = &entries[index];
                if entry.start_seq > last_compaction_seq && !entry.raw_only {
                    projected.push(entry.clone());
                }
                index += 1;
            }
            EntryCollapse::Omitted | EntryCollapse::Hidden => index += 1,
            EntryCollapse::Summary { end, .. } => {
                let members = entries[index..end]
                    .iter()
                    .filter(|entry| entry.start_seq > last_compaction_seq && !entry.raw_only)
                    .collect::<Vec<_>>();
                projected.extend(collapsed_streak_entry_refs(&members));
                index = end;
            }
        }
    }
    projected
}

/// The stable topology signature for Rich's collapsed tool groups. Ordinary
/// appends and content revisions deliberately do not participate: they can
/// use the normal append/update cursor. A changed group membership produces a
/// new key, which tells an append-only browser to rebuild its DOM.
pub fn rich_presentation_key(
    entries: &[ChatEntry],
    collapse: &[EntryCollapse],
    last_compaction_seq: u64,
) -> String {
    let mut digest = Sha256::new();
    digest.update(b"rich-presentation-v2");
    let mut index = 0;
    while index < entries.len() {
        match collapse[index] {
            EntryCollapse::Summary { end, .. } => {
                // Include the complete visible membership of the synthetic
                // row, including an omitted/raw-only member. That member is
                // structurally transparent to the browser rows, but its
                // insertion can change which durable entries are represented
                // by a collapsed run.
                if entries[index..end]
                    .iter()
                    .any(|entry| entry.start_seq > last_compaction_seq)
                {
                    digest.update(b"S");
                    for entry in &entries[index..end] {
                        if entry.start_seq <= last_compaction_seq {
                            continue;
                        }
                        digest.update(if entry.raw_only { b"O" } else { b"M" });
                        digest.update(role_tag(entry.role));
                        digest.update(entry.start_seq.to_le_bytes());
                    }
                }
                index = end;
            }
            EntryCollapse::Hidden => {
                if entries[index].start_seq <= last_compaction_seq {
                    index += 1;
                    continue;
                }
                digest.update(b"H");
                digest.update(role_tag(entries[index].role));
                digest.update(entries[index].start_seq.to_le_bytes());
                index += 1;
            }
            EntryCollapse::Omitted => {
                if entries[index].start_seq <= last_compaction_seq {
                    index += 1;
                    continue;
                }
                digest.update(b"O");
                digest.update(role_tag(entries[index].role));
                digest.update(entries[index].start_seq.to_le_bytes());
                index += 1;
            }
            EntryCollapse::None | EntryCollapse::Expanded => index += 1,
        }
    }
    lower_hex(digest.finalize())
}

pub fn role_tag(role: ChatRole) -> &'static [u8] {
    match role {
        ChatRole::User => b"user",
        ChatRole::Message => b"message",
        ChatRole::Agent => b"agent",
        ChatRole::Thought => b"thought",
        ChatRole::Tool => b"tool",
        ChatRole::Plan => b"plan",
        ChatRole::PlanProposal => b"plan-proposal",
        ChatRole::System => b"system",
    }
}

/// The semantic colour name for one entry.
///
/// A tool takes its tone from its state, because a failed tool call is the one
/// thing in a transcript a person most needs to find.
pub fn entry_tone(entry: &ChatEntry) -> &'static str {
    match entry.role {
        ChatRole::User => "user",
        ChatRole::Message => "message",
        ChatRole::Agent => "agent",
        ChatRole::Thought => "thinking",
        ChatRole::Tool if entry.ended_after_interrupt => "system",
        ChatRole::Tool if entry.awaiting_approval => "approval",
        ChatRole::Tool => match entry.tool_status.unwrap_or(ToolStatus::Pending) {
            ToolStatus::Pending | ToolStatus::Running => "running",
            ToolStatus::Completed => "done",
            ToolStatus::Failed => "failed",
        },
        ChatRole::Plan => "plan",
        ChatRole::PlanProposal => "plan-proposal",
        ChatRole::System => "system",
    }
}

/// Read back what `format_diffstat` wrote.
///
/// It emits the path, two spaces, `+{insertions}`, a space, and `-{deletions}`
/// using a Unicode MINUS SIGN. Parsing it here rather than in the browser
/// keeps one definition of the format beside the code that produces it, and
/// means a line that does not match is dropped rather than mangled.
pub fn parse_diffstat(line: &str) -> Option<BrowserDiffStat> {
    let (path, counts) = line.rsplit_once("  ")?;
    let (added, removed) = counts.split_once(' ')?;
    Some(BrowserDiffStat {
        path: path.trim().to_owned(),
        insertions: added.strip_prefix('+')?.parse().ok()?,
        deletions: removed
            .strip_prefix('\u{2212}')
            .or_else(|| removed.strip_prefix('-'))?
            .parse()
            .ok()?,
    })
}

pub fn truncate_browser_line(line: &str) -> String {
    if line.len() <= BROWSER_LINE_BYTES {
        return line.to_owned();
    }
    const SUFFIX: &str = "… [truncated]";
    let mut end = BROWSER_LINE_BYTES - SUFFIX.len();
    while !line.is_char_boundary(end) {
        end -= 1;
    }
    format!("{}{SUFFIX}", &line[..end])
}

pub const TOOL_AWAITING_APPROVAL: &str = "waiting for approval";

pub const fn tool_status_name(status: ToolStatus) -> &'static str {
    match status {
        ToolStatus::Pending | ToolStatus::Running => "running",
        ToolStatus::Completed => "done",
        ToolStatus::Failed => "failed",
    }
}

/// The state a tool row names for a call that ended after its turn was
/// interrupted.
pub const TOOL_ENDED_AFTER_INTERRUPT: &str = "ended after interrupt";

/// The state a tool row names: its call's status, except for a call that
/// ended after its turn was interrupted.
pub fn tool_state_name(entry: &ChatEntry) -> &'static str {
    if entry.ended_after_interrupt {
        TOOL_ENDED_AFTER_INTERRUPT
    } else if entry.awaiting_approval {
        TOOL_AWAITING_APPROVAL
    } else {
        tool_status_name(entry.tool_status.unwrap_or(ToolStatus::Pending))
    }
}

pub fn is_completed_tool(entry: &ChatEntry) -> bool {
    entry.role == ChatRole::Tool && entry.tool_status == Some(ToolStatus::Completed)
}

/// Cache identity of the entry and its list-derived presentation.
pub fn entry_render_fingerprint(entry: &ChatEntry) -> u64 {
    let mut hasher = std::collections::hash_map::DefaultHasher::new();
    (
        entry.start_seq,
        entry.revision,
        entry.raw_only,
        entry.leading_omitted,
        entry.tool_detail_trimmed,
        entry.ended_after_interrupt,
        entry.awaiting_approval,
    )
        .hash(&mut hasher);
    hasher.finish()
}

pub fn collapse_revision_fingerprint(entries: &[ChatEntry]) -> u64 {
    entries.iter().fold(0u64, |accumulated, entry| {
        accumulated
            .wrapping_mul(31)
            .wrapping_add(entry_render_fingerprint(entry))
    })
}

/// Mark all but the newest restart in each run of restart markers. Entries
/// omitted from the selected feed do not interrupt a run, because they cannot
/// be visible between the markers. Raw mode has no omitted entries, while
/// Rich omits clean terminal output. The returned positions let browser and
/// TUI presentation use the same adjacency rule without mutating the durable
/// transcript or its cursors.
pub fn collapsed_session_restart_states(
    entries: &[ChatEntry],
    mode: TranscriptRenderMode,
) -> Vec<bool> {
    let mut hidden = vec![false; entries.len()];
    let mut latest_restart = None;
    for (index, entry) in entries.iter().enumerate() {
        if mode == TranscriptRenderMode::Rich && entry.raw_only {
            continue;
        }
        if entry.is_session_restart() {
            if let Some(previous) = latest_restart {
                hidden[previous] = true;
            }
            latest_restart = Some(index);
        } else {
            latest_restart = None;
        }
    }
    hidden
}

/// The conservative reset boundary for a browser feed whose previous restart
/// marker may have been removed by a later projection. The wire shape only
/// carries one `window_start_seq`, so use the newest replacement marker across
/// all collapsed runs. This can resend a little history, but it guarantees a
/// client never retains a hidden entry in its append-only DOM.
pub fn restart_collapse_window_start_seq(
    entries: &[ChatEntry],
    collapsed_restarts: &[bool],
    mode: TranscriptRenderMode,
) -> Option<u64> {
    let mut latest_restart = None;
    let mut boundary = None;
    for (index, entry) in entries.iter().enumerate() {
        if mode == TranscriptRenderMode::Rich && entry.raw_only {
            continue;
        }
        if entry.is_session_restart() {
            if latest_restart.is_some_and(|previous| collapsed_restarts[previous]) {
                boundary = Some(boundary.map_or(entry.seq, |current: u64| current.max(entry.seq)));
            }
            latest_restart = Some(index);
        } else {
            latest_restart = None;
        }
    }
    boundary
}

/// What every entry renders as, which is the one place the decluttered feed is
/// decided. In rich mode a maximal streak of completed tools and thoughts
/// renders its newest thought followed by one synthetic tool summary. Earlier
/// thoughts are hidden. Multiple thoughts, multiple completed tools, or a
/// thought following a completed tool use the summary layout. A singleton tool
/// uses its parser-derived summary in place, including while it is pending,
/// running, or failed. Every other entry, including an active or failed tool,
/// breaks the streak. A tool the reader opened renders expanded whatever its
/// status, so a running call's full invocation can be read before it ends.
/// A `raw_only` entry renders nothing at all and is transparent to a streak
/// rather than breaking it, since nothing of it is on screen to separate the
/// surrounding entries. Raw mode does not tool-collapse or omit entries, but
/// it still coalesces adjacent restart markers as a presentation rule.
/// `ToolOutput::Inline` keeps the Rich omissions but forms no streaks: every
/// tool and thought renders on its own.
pub fn entry_collapse_states(
    entries: &[ChatEntry],
    mode: TranscriptRenderMode,
    tools: ToolOutput,
    expanded_tool_calls: &BTreeSet<u64>,
) -> Vec<EntryCollapse> {
    let mut states = vec![EntryCollapse::None; entries.len()];
    if mode == TranscriptRenderMode::Rich {
        for (index, entry) in entries.iter().enumerate() {
            if entry.raw_only {
                states[index] = EntryCollapse::Omitted;
            } else if (entry.role == ChatRole::Tool || entry.tool_detail_trimmed)
                && expanded_tool_calls.contains(&entry.start_seq)
            {
                states[index] = EntryCollapse::Expanded;
            }
        }
    }
    if mode != TranscriptRenderMode::Rich {
        for (index, hidden) in collapsed_session_restart_states(entries, mode)
            .into_iter()
            .enumerate()
        {
            if hidden {
                states[index] = EntryCollapse::Hidden;
            }
        }
        return states;
    }
    // Interrupted tools and tools awaiting approval keep their own rows.
    let streak_member = |index: usize| {
        tools == ToolOutput::Grouped
            && (entries[index].role == ChatRole::Thought
                || (is_completed_tool(&entries[index])
                    && !entries[index].ended_after_interrupt
                    && !entries[index].awaiting_approval
                    && !expanded_tool_calls.contains(&entries[index].start_seq)))
    };
    let mut start = 0;
    while start < entries.len() {
        if !streak_member(start) {
            start += 1;
            continue;
        }
        // `end` stops at the last visible member, so an omitted entry the
        // streak reached across is only inside it when another member follows.
        let mut end = start + 1;
        let mut cursor = start + 1;
        while cursor < entries.len() {
            if streak_member(cursor) {
                cursor += 1;
                end = cursor;
            } else if entries[cursor].raw_only {
                cursor += 1;
            } else {
                break;
            }
        }
        let members = &entries[start..end];
        let thoughts = members
            .iter()
            .filter(|entry| entry.role == ChatRole::Thought)
            .count();
        let tools = members
            .iter()
            .filter(|entry| is_completed_tool(entry))
            .count();
        let tool_precedes_thought = members
            .iter()
            .find(|entry| !entry.raw_only)
            .is_some_and(|entry| entry.role == ChatRole::Tool)
            && thoughts > 0;
        if thoughts > 1 || tools > 1 || tool_precedes_thought {
            // A member's update does not bump the head's revision, so fold the
            // streak's revisions into the head's state: its cached rows then
            // drop whenever any member changes.
            let fingerprint = collapse_revision_fingerprint(members);
            states[start] = EntryCollapse::Summary { end, fingerprint };
            // Omitted members render nothing either way, so one state covers
            // everything the head speaks for.
            states[start + 1..end].fill(EntryCollapse::Hidden);
        }
        start = end;
    }
    // Apply restart coalescing last: unlike tool streaks, restart markers are
    // never streak members, but keeping this pass last makes that invariant
    // explicit if more Rich collapse rules are added later.
    for (index, hidden) in collapsed_session_restart_states(entries, mode)
        .into_iter()
        .enumerate()
    {
        if hidden {
            states[index] = EntryCollapse::Hidden;
        }
    }
    states
}

/// The single cell that stands in for a streak of completed tools: each
/// member's compact summary in order. Non-tool entries contribute none.
pub fn collapsed_tool_entry(members: &[ChatEntry]) -> ChatEntry {
    collapsed_tool_entry_refs(&members.iter().collect::<Vec<_>>())
}

fn collapsed_tool_entry_refs(members: &[&ChatEntry]) -> ChatEntry {
    let tools = members
        .iter()
        .filter(|member| is_completed_tool(member))
        .collect::<Vec<_>>();
    let summaries = tools
        .iter()
        .map(|member| member.tool_summary.as_deref().unwrap_or(&member.text))
        .collect::<Vec<_>>()
        .join(", ");
    let first = tools[0];
    let mut summary = ChatEntry::tool(
        first.start_seq,
        summaries.clone(),
        None,
        ToolStatus::Completed,
    );
    summary.seq = members
        .iter()
        .map(|member| member.seq)
        .max()
        .unwrap_or(first.seq);
    summary.revision = members
        .iter()
        .map(|member| member.revision)
        .max()
        .unwrap_or(first.revision);
    summary.recorded_at_ms = tools.iter().rev().find_map(|member| member.recorded_at_ms);
    summary.tool_summary = Some(summaries);
    summary
}

/// Materialize the Rich order for a collapsed streak: newest thought first,
/// followed by the synthetic tool row. This is shared by the terminal and
/// browser projections so an interleaved thought cannot disappear on one
/// surface or move behind the tool summary on the other.
pub fn collapsed_streak_entries(members: &[ChatEntry]) -> Vec<ChatEntry> {
    collapsed_streak_entry_refs(&members.iter().collect::<Vec<_>>())
}

fn collapsed_streak_entry_refs(members: &[&ChatEntry]) -> Vec<ChatEntry> {
    let mut projected = Vec::new();
    if let Some(thought) = members
        .iter()
        .rev()
        .find(|member| member.role == ChatRole::Thought)
    {
        projected.push((**thought).clone());
    }
    let tools = members
        .iter()
        .filter(|member| is_completed_tool(member))
        .collect::<Vec<_>>();
    if tools.len() >= 2 {
        projected.push(collapsed_tool_entry_refs(members));
    } else {
        projected.extend(tools.into_iter().map(|tool| (**tool).clone()));
    }
    projected
}

/// The mark the browser projection sends for one entry. The browser always has
/// UTF-8, so these stay Unicode; a terminal reads its marks from the symbol set
/// in force instead (`mj_chat`'s `role_glyph`), because a Linux console or a
/// locale without UTF-8 draws mojibake for them.
pub fn entry_glyph(entry: &ChatEntry) -> &'static str {
    match entry.role {
        ChatRole::User => "❯",
        ChatRole::Message => "←",
        ChatRole::Agent => "●",
        ChatRole::Thought => "○",
        ChatRole::Plan => "◇",
        ChatRole::PlanProposal => "◈",
        ChatRole::System => "─",
        ChatRole::Tool if entry.ended_after_interrupt => "■",
        ChatRole::Tool if entry.awaiting_approval => "?",
        ChatRole::Tool => match entry.tool_status.unwrap_or(ToolStatus::Pending) {
            ToolStatus::Pending | ToolStatus::Running => "●",
            ToolStatus::Completed => "✓",
            ToolStatus::Failed => "×",
        },
    }
}

pub fn materialized_browser_transcript(session: &MaterializedSession) -> BrowserTranscript {
    browser_transcript(
        &materialized_chat_entries(session),
        session.applied_event_ordinal,
        0,
        None,
    )
}

/// Reuse unchanged typed entries while recomputing collapse topology and cursors.
/// Owned by one session's supervised background projection task.
#[derive(Default)]
pub struct BrowserTranscriptProjector {
    entries: Vec<ChatEntry>,
    /// The entries this projector last published, by id.
    published: BTreeMap<String, Arc<BrowserTranscriptEntry>>,
}

/// A browser tool row renders its summary and diffstats only. The Raw-view
/// detail below is read by the terminal renderer, which converts its own
/// entries, so the browser projector does not keep it.
fn release_raw_view_detail(entries: &mut [ChatEntry]) {
    for entry in entries
        .iter_mut()
        .filter(|entry| entry.role == ChatRole::Tool)
    {
        entry.tool_content = Vec::new();
        entry.tool_input = None;
        entry.tool_error = None;
        entry.tool_locations = Vec::new();
    }
}

impl BrowserTranscriptProjector {
    /// Projects `session` for the browser, with an exact update cursor on
    /// every entry.
    ///
    /// An entry that looks exactly as it did in the previous projection keeps
    /// the cursor it was published with, so a browser polling with `after_seq`
    /// is not sent it again. A changed entry gets the new frontier. This holds
    /// for every item kind and for changes the item itself does not record:
    /// a tool call marked ended by a later interrupt, or changes to collapse
    /// groups as the window slides.
    pub fn project(&mut self, session: &MaterializedSession) -> BrowserTranscript {
        self.entries =
            materialized_chat_entries_reusing(session, 0, std::mem::take(&mut self.entries));
        release_raw_view_detail(&mut self.entries);
        let mut transcript =
            browser_transcript(&self.entries, session.applied_event_ordinal, 0, None);
        let first = self.published.is_empty();
        for entry in &mut transcript.entries {
            // Freshly rendered rows have one owner until publication below.
            let entry = Arc::get_mut(entry).expect("unpublished browser row");
            match self.published.get(&entry.identity()) {
                Some(previous) if same_rendering(previous, entry) => {
                    entry.updated_seq = previous.updated_seq;
                }
                Some(_) => entry.updated_seq = transcript.latest_seq,
                None if !first => entry.updated_seq = entry.updated_seq.max(transcript.latest_seq),
                None => {}
            }
        }
        self.published = transcript
            .entries
            .iter()
            .map(|entry| (entry.identity(), entry.clone()))
            .collect();
        transcript
    }
}

/// Whether two published entries render the same, whatever cursor they carry.
fn same_rendering(previous: &BrowserTranscriptEntry, next: &BrowserTranscriptEntry) -> bool {
    let BrowserTranscriptEntry {
        command_id,
        id,
        stable_id,
        updated_seq: _,
        role,
        label,
        recorded_at_ms,
        tool_ended_at_ms,
        generated,
        lines,
        disclosures,
        glyph,
        tone,
        tool_status,
        tool_detail_trimmed,
        diffstats,
    } = next;
    previous.stable_id == *stable_id
        && previous.command_id == *command_id
        && previous.id == *id
        && previous.role == *role
        && previous.label == *label
        && previous.recorded_at_ms == *recorded_at_ms
        && previous.tool_ended_at_ms == *tool_ended_at_ms
        && previous.generated == *generated
        && previous.lines == *lines
        && previous.disclosures == *disclosures
        && previous.glyph == *glyph
        && previous.tone == *tone
        && previous.tool_status == *tool_status
        && previous.tool_detail_trimmed == *tool_detail_trimmed
        && previous.diffstats == *diffstats
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn golden_mailbox_browser_transcript() {
        // Use the actual delivery projection's golden text as browser input.
        let delivery =
            include_str!("../../mj-transcript/tests/golden/mailbox-delivery-transcript.txt");
        let batch = delivery
            .split_once("20: Mailbox events:\n")
            .unwrap()
            .1
            .split_once("\n21: ")
            .unwrap()
            .0;
        let entry = ChatEntry::plain(
            2,
            ChatRole::System,
            format!(
                "Mailbox events:\n{batch}\n  - Child task Check parser finished: failed\n    支持 Unicode and <script>literal text</script>.\n    - A report bullet stays in this event."
            ),
        );
        let notice = ChatEntry::plain(
            3,
            ChatRole::System,
            include_str!("../tests/fixtures/review-override-notice.txt"),
        );
        let long_notice = ChatEntry::plain(
            4,
            ChatRole::System,
            format!(
                "Before-push review override requested by the agent. The agent declined to fix these findings:\n- Finding: [P2] Keep long review context\n  Reason: This finding is outside scope.\nOverridden synthesis (review long-review):\n{}\n{}END_OF_LONG_REVIEW\nRepositories:\n/workspace/mjolnir: abc123..def456",
                "Review detail. ".repeat(400),
                "Additional review detail.\n".repeat(30),
            ),
        );
        let browser = browser_transcript(&[entry, notice, long_notice], 4, 0, None);
        mj_core::golden::assert_golden(
            env!("CARGO_MANIFEST_DIR"),
            "mailbox-browser-transcript",
            &serde_json::to_string_pretty(&browser).unwrap(),
        );
    }

    /// Turns the harness starts on its own, from relay events through the
    /// projection to the browser feed. A marker is left out where a neighbouring row already
    /// shows what started the turn (the mail its wake delivered, or a
    /// compaction as its first row), and kept where nothing else does, even
    /// right after mail a hook delivered in the previous turn. Stored rows keep
    /// every marker, because each one is a turn boundary.
    #[test]
    fn golden_harness_turn_markers_browser_transcript() {
        use mj_core::relay::{
            RelayCommand, RelayCommandOutcome, RelayEvent, RelayObservation, SettledHarnessTurn,
        };
        use mj_transcript::projection::{apply_committed_projection_event, project_relay_event};

        fn apply(session: &mut MaterializedSession, observation: RelayObservation) -> u64 {
            let mut event = RelayEvent {
                format: mj_core::relay::RELAY_EVENT_FORMAT_V1,
                ordinal: session.applied_event_ordinal + 1,
                previous_digest: session.applied_event_digest.clone(),
                digest: String::new(),
                recorded_at_ms: 0,
                command_id: None,
                observation,
            };
            event.recorded_at_ms = i64::try_from(event.ordinal).unwrap() * 100;
            event.digest = mj_core::relay::relay_event_digest(&event).unwrap();
            let projected = project_relay_event(session, &event).unwrap();
            apply_committed_projection_event(session, &event, projected.mutation).unwrap();
            event.ordinal
        }
        let agent = |text: &str| RelayObservation::SessionUpdate {
            update: Box::new(
                serde_json::from_value(json!({
                    "sessionUpdate": "agent_message_chunk",
                    "content": {"type": "text", "text": text}
                }))
                .unwrap(),
            ),
        };
        let settle = |start_ordinal| RelayObservation::HarnessTurnSettled {
            autonomous: Some(SettledHarnessTurn {
                start_ordinal,
                stop_reason: "end_turn".into(),
                work_facts: None,
            }),
            origin: None,
            prompt_in_flight: false,
        };
        let started = || RelayObservation::HarnessTurnStarted { started_at_ms: 0 };

        let mut session = MaterializedSession::empty("harness-turns");
        // Mail wakes the agent: the message row shows why the turn started.
        let message = mj_core::mailbox::MailboxEvent {
            key: "session-message-review".into(),
            source: "session_message".into(),
            wake: true,
            created_at_ms: 50,
            body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                from: mj_core::mailbox::Sender::Session {
                    id: "review-session".into(),
                    title: "Reviewer".into(),
                },
                text: "Review clean.".into(),
            },
        };
        apply(
            &mut session,
            RelayObservation::CommandQueued {
                command_id: "mailbox-wake-review".into(),
                command: RelayCommand::MailboxWake {
                    events: vec![message],
                },
                created_at_ms: 100,
                insert_at_front: false,
            },
        );
        apply(
            &mut session,
            RelayObservation::CommandStarted {
                command_id: "mailbox-wake-review".into(),
                started_at_ms: 200,
            },
        );
        apply(&mut session, agent("Pushing the reviewed commit."));
        apply(
            &mut session,
            RelayObservation::CommandCompleted {
                barrier_command_id: None,
                command: None,
                command_id: "mailbox-wake-review".into(),
                outcome: RelayCommandOutcome::Prompt {
                    work_facts: None,
                    diagnostic: None,
                    stop_reason: "end_turn".into(),
                    usage: None,
                },
            },
        );
        // A compaction is the whole turn, and its row says so.
        let compaction = apply(&mut session, started());
        apply(
            &mut session,
            RelayObservation::SessionUpdate {
                update: Box::new(serde_json::from_value(json!({
                    "sessionUpdate": "tool_call",
                    "toolCallId": "compaction-1",
                    "title": "Compact conversation",
                    "kind": "think",
                    "status": "completed",
                    "_meta": {"jetbrains": {"air": {"version": 1, "contextCompaction": {"version": 1}}}}
                })).unwrap()),
            },
        );
        // A hook delivers mail during that turn. It does not explain the
        // next turn.
        let hooked = mj_core::mailbox::MailboxEvent {
            key: "session-message-builder".into(),
            source: "session_message".into(),
            wake: false,
            created_at_ms: 950,
            body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                from: mj_core::mailbox::Sender::Session {
                    id: "build-session".into(),
                    title: "Builder".into(),
                },
                text: "Build started.".into(),
            },
        };
        apply(
            &mut session,
            RelayObservation::MailboxEventsDelivered {
                event_keys: vec![hooked.key.clone()],
                path: mj_core::mailbox::MailboxDeliveryPath::ToolHook,
                prompt_command_id: None,
                hook_event: Some("PostToolUse".into()),
                events: vec![hooked],
                lease_id: Some("hook-lease".into()),
                steering: None,
            },
        );
        apply(&mut session, settle(compaction));
        // Nothing else shows why this turn started, so its marker stays.
        let unexplained = apply(&mut session, started());
        apply(&mut session, agent("Checking the build again."));
        apply(&mut session, settle(unexplained));

        let stored = session
            .transcript
            .iter()
            .map(|item| {
                format!(
                    "{}: {}",
                    item.stable_id,
                    mj_transcript::transcript::transcript_item_text(item)
                )
            })
            .collect::<Vec<_>>();
        let mut projector = BrowserTranscriptProjector::default();
        let browser = assert_projection(&mut projector, &session);
        mj_core::golden::assert_golden(
            env!("CARGO_MANIFEST_DIR"),
            "harness-turn-markers-browser-transcript",
            &serde_json::to_string_pretty(&json!({"stored": stored, "browser": browser})).unwrap(),
        );
    }

    #[test]
    fn golden_delivered_message_browser_history() {
        let mut session = MaterializedSession::empty("recipient");
        session.applied_event_ordinal = 10;
        for (key, sender, text) in [
            (
                "first",
                "Reviewer",
                "One finding.\nThe complete **second line**.",
            ),
            ("second", "Builder", "Build passed.\n支持 Unicode."),
        ] {
            session.transcript.push(Arc::new(TranscriptItem {
                stable_id: mj_core::transcript::message_item_id(key),
                position: 10,
                latest_content_event_ordinal: None,
                created_at_ms: 1_000,
                last_changed_at_ms: 1_000,
                body: TranscriptBody::Message {
                    event: Box::new(mj_core::mailbox::MailboxEvent {
                        key: key.into(),
                        source: "session_message".into(),
                        wake: false,
                        created_at_ms: 900,
                        body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                            from: mj_core::mailbox::Sender::Session {
                                id: format!("{key}-sender"),
                                title: sender.into(),
                            },
                            text: text.into(),
                        },
                    }),
                },
            }));
        }
        for (position, id) in [(11, "tool-ask"), (12, "tool-queued")] {
            let mut tool = item(
                position,
                TranscriptBody::Tool {
                    call: json!({"toolCallId":id, "title":"cargo test", "status":"pending", "kind":"execute"}).into(),
                    terminal_outputs: Vec::new(),
                    terminal_refs: Vec::new(),
                    presentation: None,
                },
            );
            Arc::make_mut(&mut tool).stable_id = mj_transcript::tool_item_id(id);
            session.transcript.push(tool);
        }
        let mut permission = ElicitationRequest::from_acp_params(
            "tool-permission-0",
            json!({
                "mode": "form", "sessionId": "recipient", "message": "Run it?",
                "requestedSchema": {"type":"object", "required":["choice"], "properties":{
                    "choice":{"type":"string", "oneOf":[{"const":"approved", "title":"Yes"}]}}}
            }),
        )
        .unwrap();
        permission.tool_permission = Some(mj_core::elicitation::ToolPermissionForm {
            skip: true,
            tool_call_id: Some("tool-ask".into()),
        });
        session.pending_elicitations = vec![permission.clone()];
        session.applied_event_ordinal = 12;
        let mut projector = BrowserTranscriptProjector::default();
        let browser = assert_projection(&mut projector, &session);
        session.applied_event_ordinal = 13;
        let unchanged = assert_projection(&mut projector, &session);
        assert_eq!(
            unchanged.entries, browser.entries,
            "a batch has independent publication cursors"
        );
        let page = mj_core::storage::TranscriptHistoryPage {
            items: session.transcript.clone(),
            before: None,
            frontier: session.applied_event_ordinal,
        };
        let history = history_entries(&page);
        mj_core::golden::assert_golden(
            env!("CARGO_MANIFEST_DIR"),
            "delivered-message-browser-history",
            &serde_json::to_string_pretty(&json!({"live": browser, "earlier": history})).unwrap(),
        );
        session.pending_elicitations.clear();
        let closed = assert_projection(&mut projector, &session);
        session.pending_elicitations.push(permission.clone());
        session.applied_event_ordinal = 14;
        let opened = assert_projection(&mut projector, &session);
        assert_eq!(opened.entries[2].tool_status, Some(TOOL_AWAITING_APPROVAL));
        assert_eq!(opened.entries[2].updated_seq, 14);
        assert_eq!(opened.entries[3], closed.entries[3]);

        // A completed call can still have an open request. Warm publication
        // must split and rejoin the completed group without an item revision.
        for tool in session.transcript.iter_mut().skip(2) {
            let TranscriptBody::Tool { call, .. } = &mut Arc::make_mut(tool).body else {
                unreachable!()
            };
            let mut value = call.value();
            value["status"] = json!("completed");
            *call = value.into();
        }
        session.pending_elicitations.clear();
        let grouped = assert_projection(&mut projector, &session);
        session.pending_elicitations.push(permission);
        let opened = assert_projection(&mut projector, &session);
        assert_ne!(opened.presentation_key, grouped.presentation_key);
        assert!(
            opened
                .entries
                .iter()
                .any(|entry| entry.tool_status == Some(TOOL_AWAITING_APPROVAL))
        );
        session.pending_elicitations.clear();
        let closed = assert_projection(&mut projector, &session);
        assert_eq!(closed.presentation_key, grouped.presentation_key);
        assert_eq!(closed.entries, grouped.entries);

        // Full message content also survives the live browser's ordinary
        // tool-output byte/line budgets.
        let TranscriptBody::Message { event } = &mut Arc::make_mut(&mut session.transcript[0]).body
        else {
            unreachable!()
        };
        let large = "支持 Unicode and a complete line.\n".repeat(2_500);
        event.body = mj_core::mailbox::MailboxEventBody::ParentMessage {
            text: large.clone(),
        };
        let browser = projector.project(&session);
        assert_eq!(browser.entries[0].lines.join("\n") + "\n", large);
    }

    fn item(position: u64, body: TranscriptBody) -> Arc<TranscriptItem> {
        Arc::new(TranscriptItem {
            stable_id: format!("item-{position}"),
            position,
            latest_content_event_ordinal: None,
            created_at_ms: 1,
            last_changed_at_ms: 1,
            body,
        })
    }

    #[test]
    fn standalone_terminal_output_sanitizes_ansi_and_osc_in_error_and_output() {
        let mut session = MaterializedSession::empty("terminal-controls");
        session.applied_event_ordinal = 1;
        session.transcript.push(item(
            1,
            TranscriptBody::TerminalOutput {
                record: TerminalOutputRecord {
                    terminal_id: "terminal-controls".into(),
                    output: "\x1b[33mcompiler output\x1b[0m\x1b]0;output title\x1b\\".into(),
                    truncated: false,
                    exit_code: Some(101),
                    signal: None,
                },
                output_line_count: Some(1),
                first_error_line: Some("\x1b]0;error title\x07\x1b[31mcompile error\x1b[0m".into()),
                detail_trimmed: false,
            },
        ));
        let entries = materialized_chat_entries(&session);
        assert_eq!(
            entries[0].text,
            "compile error\ncompiler output\nexited 101"
        );
    }

    #[test]
    fn a_finished_tool_call_ends_at_its_last_change() {
        let tool = |status: &str| {
            let mut item = item(
                2,
                TranscriptBody::Tool {
                    call: json!({"toolCallId":"tool-2", "title":"cargo test", "status":status, "kind":"execute"}).into(),
                    terminal_outputs: Vec::new(),
                    terminal_refs: Vec::new(),
                    presentation: None,
                },
            );
            let item_mut = Arc::make_mut(&mut item);
            item_mut.created_at_ms = 1_000;
            item_mut.last_changed_at_ms = 91_000;
            browser_entry(&materialized_chat_entry(&item, 2))
        };

        for status in ["completed", "failed"] {
            let entry = tool(status);
            assert_eq!(entry.recorded_at_ms, Some(1_000));
            assert_eq!(entry.tool_ended_at_ms, Some(91_000), "{status}");
        }
        assert_eq!(tool("in_progress").tool_ended_at_ms, None);
    }

    // The viewer's "put back in composer" reads this flag instead of repeating
    // the id rules.
    // Hard-won: 8b08e8bc1: handback reminders and peer-session messages counted as user authorization
    #[test]
    fn browser_marks_prompts_mjolnir_submitted_as_generated() {
        let user = |stable_id: &str| {
            let mut item = item(
                2,
                TranscriptBody::User {
                    content: vec![json!({"type":"text", "text":"Please also update the docs"})],
                },
            );
            Arc::make_mut(&mut item).stable_id = stable_id.into();
            browser_entry(&materialized_chat_entry(&item, 2))
        };
        assert!(!user("user:prompt-1").generated);
        assert!(user("user:handback-reminder-5").generated);
        assert!(user("user:hold-wake-5").generated);
        assert!(user("user:hold-give-up-5").generated);
        assert!(user("user:session-message-turn-r1").generated);
    }

    fn assert_projection(
        projector: &mut BrowserTranscriptProjector,
        session: &MaterializedSession,
    ) -> BrowserTranscript {
        let cached = projector.project(session);
        // Everything but the update cursors matches a fresh projection; the
        // cursors are what the projector carries between projections.
        let without_cursors = |transcript: &BrowserTranscript| {
            let mut value = serde_json::to_value(transcript).unwrap();
            for entry in value["entries"].as_array_mut().unwrap() {
                entry.as_object_mut().unwrap().remove("updated_seq");
            }
            value
        };
        assert_eq!(
            without_cursors(&cached),
            without_cursors(&materialized_browser_transcript(session))
        );
        cached
    }

    #[test]
    fn browser_publication_shares_large_rows_without_changing_cursors() {
        let mut session = MaterializedSession::empty("shared-publication");
        for position in 1..=8_000 {
            session.transcript.push(item(
                position,
                TranscriptBody::User {
                    content: vec![json!({"type": "text", "text": format!(
                        "Message {position}: {}", "realistic transcript text and Unicode 支持. ".repeat(40)
                    )})],
                },
            ));
        }
        session.applied_event_ordinal = 8_000;
        let mut projector = BrowserTranscriptProjector::default();
        let first = projector.project(&session);
        assert_eq!(
            serde_json::to_vec(&first).unwrap(),
            serde_json::to_vec(&materialized_browser_transcript(&session)).unwrap(),
        );
        // The conversations map clones the returned transcript. Its rows and
        // the projector's cursor baseline must still have the same allocation.
        let conversation = first.clone();
        for entry in &conversation.entries {
            assert!(Arc::ptr_eq(entry, &projector.published[&entry.identity()]));
        }
        let line_bytes: usize = first
            .entries
            .iter()
            .flat_map(|entry| &entry.lines)
            .map(String::len)
            .sum();
        eprintln!(
            "shared publication measurement: {} source items, {} published rows, {line_bytes} line bytes; old two copies = {} line bytes, shared = {line_bytes}",
            session.transcript.len(),
            first.entries.len(),
            line_bytes * 2
        );

        session.applied_event_ordinal += 1;
        Arc::make_mut(session.transcript.last_mut().unwrap()).body = TranscriptBody::User {
            content: vec![json!({"type": "text", "text": "changed newest item"})],
        };
        let second = projector.project(&session);
        for entry in &second.entries {
            assert!(Arc::ptr_eq(entry, &projector.published[&entry.identity()]));
            if entry.id == 8_000 {
                assert_eq!(entry.updated_seq, 8_001);
            } else {
                let previous = first.entries.iter().find(|old| old.id == entry.id).unwrap();
                assert_eq!(entry.updated_seq, previous.updated_seq);
            }
        }
        // Later publication cannot mutate the previous conversation snapshot.
        assert_eq!(conversation, first);
    }

    /// A browser polling with `after_seq` is sent an entry again only when
    /// that entry changed, for every item kind: here a tool call and a thought
    /// that did not change stay behind while a new message is sent.
    // Hard-won: 8891aa9adda7: browser polls resent unchanged thought, tool, plan, and terminal entries every time
    #[test]
    fn a_browser_is_sent_only_the_entries_that_changed() {
        let mut session = MaterializedSession::empty("exact-cursors");
        let mut projector = BrowserTranscriptProjector::default();
        session.transcript.push(item(
            1,
            TranscriptBody::User {
                content: vec![json!({"type":"text", "text":"first"})],
            },
        ));
        session.transcript.push(item(2, TranscriptBody::Tool {
            call: json!({"toolCallId":"tool-2", "title":"Read file", "status":"completed", "kind":"read"}).into(),
            terminal_outputs: Vec::new(), terminal_refs: Vec::new(), presentation: None,
        }));
        session.transcript.push(item(
            3,
            TranscriptBody::Thought {
                chunks: vec![json!({"content": {"type": "text", "text": "pondering"}})],
                streaming: false,
            },
        ));
        session.applied_event_ordinal = 3;
        let first = assert_projection(&mut projector, &session);

        session.transcript.push(item(
            4,
            TranscriptBody::User {
                content: vec![json!({"type":"text", "text":"next"})],
            },
        ));
        session.applied_event_ordinal = 4;
        let second = assert_projection(&mut projector, &session);
        let sent = second
            .entries
            .iter()
            .filter(|entry| entry.updated_seq > first.latest_seq)
            .map(|entry| entry.id)
            .collect::<Vec<_>>();
        assert_eq!(sent, [4], "only the new message is sent again");

        // The tool call completing again with new output is a change.
        let TranscriptBody::Tool { call, .. } = &mut Arc::make_mut(&mut session.transcript[1]).body
        else {
            unreachable!()
        };
        call.edit(|value| value["status"] = json!("failed"));
        session.applied_event_ordinal = 5;
        let third = assert_projection(&mut projector, &session);
        let sent = third
            .entries
            .iter()
            .filter(|entry| entry.updated_seq > second.latest_seq)
            .map(|entry| entry.id)
            .collect::<Vec<_>>();
        assert_eq!(sent, [2], "the changed tool call is sent again");
    }

    // Hard-won: e13ed5c7c: parked records rebuilt unchanged entries and disappeared across prefix and tail
    #[test]
    fn parked_output_preserves_entry_reuse_across_prefix_and_tail() {
        let mut session = MaterializedSession::empty("parked-tail");
        session.transcript.push(item(1, TranscriptBody::Tool {
            call: json!({"toolCallId":"owner", "title":"Execute", "status":"completed", "kind":"execute"}).into(),
            terminal_outputs: Vec::new(), terminal_refs: vec!["parked".into()], presentation: None,
        }));
        for position in 2..=300 {
            session.transcript.push(item(
                position,
                TranscriptBody::User {
                    content: vec![json!({"type":"text", "text":format!("message {position}")})],
                },
            ));
        }
        session.transcript.push(item(
            301,
            TranscriptBody::terminal_output(TerminalOutputRecord {
                terminal_id: "parked".into(),
                output: "unique parked output".into(),
                truncated: false,
                exit_code: Some(0),
                signal: None,
            }),
        ));
        session.applied_event_ordinal = 301;
        let previous = materialized_chat_entries(&session);
        let pointer = previous[1].text.as_ptr();
        let reused = materialized_chat_entries_reusing(&session, 0, previous);
        assert_eq!(reused[1].text.as_ptr(), pointer);
        let split = session.transcript.len() - TAIL_SEED_ITEMS;
        let mut entries = materialized_prefix_entries(&session.transcript[..split], 301);
        entries.extend(materialized_chat_entries_reusing(
            &session,
            split,
            Vec::new(),
        ));
        assert_eq!(
            entries
                .iter()
                .map(|e| e.text.matches("unique parked output").count()
                    + e.tool_content
                        .iter()
                        .map(|t| t.matches("unique parked output").count())
                        .sum::<usize>())
                .sum::<usize>(),
            1
        );
    }

    #[test]
    fn advancing_transcript_window_preserves_computed_tool_diffstats() {
        let mut session = MaterializedSession::empty("sliding-tail");
        for position in 1..=3 {
            session.transcript.push(item(position, TranscriptBody::Tool {
                call: json!({"toolCallId": format!("tool-{position}"), "title": "Edit file", "status": "completed", "kind": "edit"}).into(),
                terminal_outputs: Vec::new(), terminal_refs: Vec::new(), presentation: None,
            }));
        }
        session.applied_event_ordinal = 3;
        let diffstats = BTreeMap::from([("item-2".to_owned(), vec!["file.rs  +7 −2".to_owned()])]);
        let previous = materialized_chat_entries_with_diffstats(&session, &diffstats);
        session.transcript.remove(0);
        session.transcript.push(item(
            4,
            TranscriptBody::User {
                content: vec![json!({"type": "text", "text": "continue"})],
            },
        ));
        session.applied_event_ordinal = 4;
        let reused = materialized_chat_entries_reusing(&session, 0, previous);
        assert_eq!(reused[0].tool_diffstats, diffstats["item-2"]);
        assert_eq!(reused.len(), 3);
        assert_eq!(reused[2].start_seq, 4);
    }

    #[test]
    fn incremental_browser_projection_preserves_updates_collapse_and_history_replacement() {
        let mut session = MaterializedSession::empty("cache-test");
        let mut projector = BrowserTranscriptProjector::default();
        session.transcript.push(item(
            1,
            TranscriptBody::User {
                content: vec![json!({"type":"text", "text":"first"})],
            },
        ));
        for position in 2..=3 {
            session.transcript.push(item(position, TranscriptBody::Tool {
                call: json!({"toolCallId":format!("tool-{position}"), "title":"Read file", "status":"in_progress", "kind":"read", "content":[{"type":"content", "content":{"type":"text", "text":"x".repeat(80_000)}}]}).into(),
                terminal_outputs: Vec::new(), terminal_refs: Vec::new(), presentation: None,
            }));
        }
        session.applied_event_ordinal = 3;
        assert_projection(&mut projector, &session);
        // Same-millisecond updates still change content and collapse topology.
        for entry in &mut session.transcript[1..] {
            let TranscriptBody::Tool { call, .. } = &mut Arc::make_mut(entry).body else {
                unreachable!()
            };
            call.edit(|value| value["status"] = json!("completed"));
        }
        session.applied_event_ordinal = 4;
        assert_projection(&mut projector, &session);
        session.transcript.push(item(
            5,
            TranscriptBody::User {
                content: vec![json!({"type":"text", "text":"next"})],
            },
        ));
        session.applied_event_ordinal = 5;
        let projected = assert_projection(&mut projector, &session);
        assert!(
            projected
                .entries
                .iter()
                .any(|entry| entry.lines.iter().any(|line| line == "next"))
        );
        // Integrity repair can replace content without changing timestamps or IDs.
        Arc::make_mut(&mut session.transcript[0]).body = TranscriptBody::User {
            content: vec![json!({"type":"text", "text":"repaired"})],
        };
        assert_projection(&mut projector, &session);
        session.transcript.truncate(1);
        session.applied_event_ordinal = 1;
        assert_projection(&mut projector, &session);
    }
}
