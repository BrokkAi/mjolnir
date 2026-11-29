//! Native Kimi background-task tracking.
//!
//! Kimi does not report its detached background work through ACP.  The durable
//! task lifecycle records in the native session's main wire stream are the
//! source of truth instead.  Both detached agents (`kind: "agent"`) and
//! detached shell processes (`kind: "process"`) are tracked.  This module
//! deliberately contains only file parsing and state tracking; the caller
//! decides where a snapshot is published.

use std::collections::{BTreeMap, BTreeSet};
use std::fs::{self, File, Metadata, OpenOptions};
use std::io::{Read, Seek, SeekFrom};
use std::path::{Path, PathBuf};
use std::time::SystemTime;

use anyhow::{Context, Result, bail, ensure};
use serde::{Deserialize, Serialize};
use serde_json::Value;

const SESSION_INDEX_FILE: &str = "session_index.jsonl";
const STATE_FILE: &str = "state.json";
const MAX_WIRE_LINE_BYTES: usize = 1024 * 1024;
const FILE_ID_SAMPLE_BYTES: usize = 4096;

const USAGE_RECORD: &str = "usage.record";
const TASK_STARTED: &str = "task.started";
const TASK_TERMINATED: &str = "task.terminated";
const LEGACY_TASK_STARTED: &str = "background.task.started";
const LEGACY_TASK_TERMINATED: &str = "background.task.terminated";

/// A detached Kimi agent or process which is active according to the durable
/// wire log.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct KimiBackgroundTask {
    #[serde(default)]
    pub is_agent: bool,
    pub task_id: String,
    pub description: String,
    pub started_at_ms: i64,
    pub parent_tool_call_id: Option<String>,
}

/// The materialized native task level and provider IDs observed in its event
/// history.  `provider_tool_ids` intentionally retains IDs after termination:
/// a relay may see the ACP tool call before it catches up with this stream.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct KimiTaskSnapshot {
    pub native_agents:
        BTreeMap<String, (KimiBackgroundTask, mj_core::native_agent::NativeAgentState)>,
    pub tasks: Vec<KimiBackgroundTask>,
    pub provider_tool_ids: BTreeSet<String>,
    /// Native task identities, retained after termination to reconcile late ACP queries.
    pub observed_task_ids: BTreeSet<String>,
}

impl KimiTaskSnapshot {
    pub fn is_empty(&self) -> bool {
        self.tasks.is_empty()
    }

    pub fn task(&self, task_id: &str) -> Option<&KimiBackgroundTask> {
        self.tasks.iter().find(|task| task.task_id == task_id)
    }
}

/// Result of an append catch-up.  A replacement or truncation invalidates the
/// incremental offset and previously materialized level; the caller should
/// invoke [`KimiWireFollower::rescan`] before accepting another update.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum KimiWireRefresh {
    Updated(KimiTaskSnapshot),
    RescanRequired,
}

/// Identity of one main-agent turn in Kimi's native journal.
///
/// Kimi writes a `turnId` on turns it starts itself, as a number or a string.
/// An earlier build wrote none on the prompt record, so the journal time that
/// opened the turn identifies those turns instead.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum KimiNativeTurnId {
    /// A numeric `turnId`.
    Number(u64),
    /// A `turnId` written as a string.
    Text(String),
}

/// One main-agent turn as the native journal states it.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct KimiNativeTurn {
    /// The `turnId` the opener carried, when it carried one.
    pub id: Option<KimiNativeTurnId>,
    /// The opening record's journal time in epoch milliseconds.  Also the
    /// identity when `id` is `None`.
    pub started_at_ms: i64,
    /// Whether Kimi journalled this turn's closing record.
    pub ended: bool,
    /// The closing record said `reason: "failed"`, even when no error parsed.
    pub failed: bool,
    /// The provider failure the closing record carried.
    pub diagnostic: Option<mj_core::diagnostic::TurnDiagnostic>,
    /// The opener was materialized by a complete scan (`open`/`rescan`)
    /// rather than parsed from an incremental append.
    pub baseline: bool,
    /// The opener was Kimi's own notification turn: `trigger: "notify"` or
    /// `origin.kind: "task"`.
    pub notification: bool,
    /// The native task this notification turn answers, when the opener names
    /// one: `origin.taskId`, else the task id in `origin.notificationId` or
    /// `promptId` shaped `task:<id>:<status>`.
    pub notification_task_id: Option<String>,
}

impl KimiNativeTurn {
    /// Whether two observations describe the same journalled turn.
    ///
    /// Equal `turnId`s identify the turn.  A turn Kimi opened without writing
    /// one is identified by the journal time of its opener.
    pub fn is_same_turn(&self, other: &Self) -> bool {
        match (&self.id, &other.id) {
            (Some(left), Some(right)) => left == right,
            _ => self.started_at_ms == other.started_at_ms,
        }
    }
}

/// Incrementally follows one Kimi main-agent wire stream.
#[derive(Debug)]
pub struct KimiWireFollower {
    wire_path: PathBuf,
    offset: u64,
    next_line_number: u64,
    partial: Vec<u8>,
    tracker: TaskTracker,
    turn_changes: Vec<KimiNativeTurn>,
    /// Full turns materialized by the most recent successful scan, including
    /// a turn that scan replaced.  Retained with the usage and diagnostic that
    /// `KimiNativeTurn` does not carry, so a caller can still read the final
    /// data of a turn after `current_turn()` has moved on to its successor.
    last_scan_turns: Vec<NativeTurn>,
    /// Native task terminations observed by incremental appends, waiting for
    /// the caller to drain them.
    task_terminations: Vec<String>,
    stamp: Option<FileStamp>,
}

impl KimiWireFollower {
    /// Construct an unopened follower.  The first [`refresh`](Self::refresh)
    /// performs an initial scan; [`open`](Self::open) is convenient when the
    /// caller wants that initial scan to be explicit.  A live trailing line
    /// without a newline is retained as partial input.
    pub fn new(wire_path: impl Into<PathBuf>) -> Self {
        Self {
            wire_path: wire_path.into(),
            offset: 0,
            next_line_number: 0,
            partial: Vec::new(),
            tracker: TaskTracker::default(),
            turn_changes: Vec::new(),
            last_scan_turns: Vec::new(),
            task_terminations: Vec::new(),
            stamp: None,
        }
    }

    /// Open and fully scan a wire stream into a follower.
    pub fn open(wire_path: impl Into<PathBuf>) -> Result<Self> {
        let mut follower = Self::new(wire_path);
        follower.rescan()?;
        Ok(follower)
    }

    pub fn wire_path(&self) -> &Path {
        &self.wire_path
    }

    /// Return the latest materialized level without touching the filesystem.
    pub fn snapshot(&self) -> KimiTaskSnapshot {
        self.tracker.snapshot()
    }

    /// The main-agent turn the latest scan reports.
    pub fn current_turn(&self) -> Option<KimiNativeTurn> {
        self.tracker.turn.as_ref().map(NativeTurn::view)
    }

    /// The newest prompt-owned turn at or after `started_at_ms` that the most
    /// recent successful scan materialized.
    ///
    /// Unlike [`current_turn`](Self::current_turn), this still finds a turn
    /// the scan replaced with a successor, which is how a prompt's own final
    /// state survives the notification turn that opened after it.  Kimi's own
    /// notification turns are never prompt-owned.
    pub fn last_scan_prompt_turn_since(&self, started_at_ms: i64) -> Option<KimiNativeTurn> {
        self.last_scan_turns
            .iter()
            .chain(self.tracker.turn.iter())
            .filter(|turn| turn.started_at_ms >= started_at_ms && !turn.notification)
            .max_by_key(|turn| turn.started_at_ms)
            .map(NativeTurn::view)
    }

    /// Token usage Kimi journalled for a turn the latest scan materialized.
    ///
    /// A still-current turn reports its accumulated usage; a turn a successor
    /// replaced reports the final usage retained by the scan that replaced it.
    pub fn turn_usage_for(&self, turn: &KimiNativeTurn) -> Option<mj_core::usage::TokenUsage> {
        let turn = self.scan_turn(turn)?;
        (!turn.usage.is_empty()).then(|| turn_token_usage(&turn.usage, turn.usage_unreadable))
    }

    /// The latest known state of one turn identity.
    ///
    /// When the turn is still current this is the current turn. Once a
    /// successor replaced it, this is the final state the last turn-changing
    /// scan retained, including a diagnostic the replacement scan carried and
    /// the retained view otherwise loses.
    pub fn turn_for(&self, turn: &KimiNativeTurn) -> Option<KimiNativeTurn> {
        self.scan_turn(turn).map(NativeTurn::view)
    }

    fn scan_turn(&self, identity: &KimiNativeTurn) -> Option<&NativeTurn> {
        self.tracker
            .turn
            .as_ref()
            .filter(|turn| turn.matches_view(identity))
            .or_else(|| {
                self.last_scan_turns
                    .iter()
                    .find(|turn| turn.matches_view(identity))
            })
    }

    /// Drain the main-agent turn changes materialized since the previous call.
    ///
    /// Oldest first, in journal order.  A replacement in one append batch
    /// reports the superseded turn with its final state followed by the turn
    /// that replaced it, so a relay can settle and restart in one locked step.
    /// A failed refresh reports nothing, and a scan that changed no turn state
    /// (usage-only appends included) reports nothing.
    pub fn take_turn_batch(&mut self) -> Vec<KimiNativeTurn> {
        std::mem::take(&mut self.turn_changes)
    }

    /// Drain native `task.terminated` ids observed by incremental appends
    /// since the previous call, in journal order.
    ///
    /// A complete scan (`open`/`rescan`) is history and reports nothing.  A
    /// task that starts and terminates between two polls is included even
    /// though no task-level snapshot ever contains it.  Duplicate ids are not
    /// repeated.
    pub fn take_task_terminations(&mut self) -> Vec<String> {
        std::mem::take(&mut self.task_terminations)
    }

    /// The current main-agent turn only; older failures cannot describe a new prompt.
    pub fn turn_diagnostic_since(
        &self,
        started_at_ms: i64,
    ) -> Option<mj_core::diagnostic::TurnDiagnostic> {
        self.turn_since(started_at_ms)
            .and_then(|turn| turn.diagnostic.clone())
    }

    /// The token consumption Kimi journalled for the current main-agent turn.
    ///
    /// Kimi's ACP server never puts a `usage` on its prompt response, so the
    /// durable wire records are the only place a turn's consumption is stated
    /// (#1064).  One `usage.record` is written per model request; the ones
    /// scoped to the turn are exactly what Kimi itself sums into its own
    /// "current turn" figure.  Session-scoped records (compaction, title
    /// generation) and work a detached background agent does in its own wire
    /// stream belong to no turn and are left out.
    pub fn turn_usage_since(&self, started_at_ms: i64) -> Option<mj_core::usage::TokenUsage> {
        let turn = self.turn_since(started_at_ms)?;
        (!turn.usage.is_empty()).then(|| turn_token_usage(&turn.usage, turn.usage_unreadable))
    }

    /// Whether Kimi has written the end of the current main-agent turn.
    ///
    /// `None` when no journalled turn belongs to a prompt started at or after
    /// `started_at_ms`, so a caller can tell "not written yet" from "this wire
    /// stream does not journal turns at all".
    pub fn turn_settled_since(&self, started_at_ms: i64) -> Option<bool> {
        self.turn_since(started_at_ms).map(|turn| turn.ended)
    }

    fn turn_since(&self, started_at_ms: i64) -> Option<&NativeTurn> {
        self.tracker
            .turn
            .as_ref()
            .filter(|turn| turn.started_at_ms >= started_at_ms)
    }

    /// Read complete appended lines, retaining a trailing partial line.
    ///
    /// A malformed complete line is an error.  The follower commits no state
    /// from that refresh when parsing fails, so a caller can fail closed.
    pub fn refresh(&mut self) -> Result<KimiWireRefresh> {
        let current = file_stamp(&self.wire_path)?;
        if let Some(previous) = &self.stamp {
            if current.requires_rescan(previous, self.offset) {
                return Ok(KimiWireRefresh::RescanRequired);
            }
        } else {
            self.rescan()?;
            return Ok(KimiWireRefresh::Updated(self.snapshot()));
        }

        let mut file = open_wire_file(&self.wire_path)?;
        let opened = file_stamp_from_metadata(&self.wire_path, &file.metadata()?)?;
        if opened.requires_rescan(&current, self.offset)
            || opened.requires_rescan(self.stamp.as_ref().expect("stamp is set"), self.offset)
        {
            return Ok(KimiWireRefresh::RescanRequired);
        }
        file.seek(SeekFrom::Start(self.offset))
            .with_context(|| format!("seek Kimi wire stream {}", self.wire_path.display()))?;
        let mut appended = Vec::new();
        file.read_to_end(&mut appended)
            .with_context(|| format!("read Kimi wire stream {}", self.wire_path.display()))?;

        let mut candidate = self.tracker.clone();
        let mut candidate_partial = self.partial.clone();
        let mut candidate_line_number = self.next_line_number;
        let mut changes = TurnChanges {
            reported_ended: self
                .tracker
                .turn
                .as_ref()
                .filter(|turn| turn.ended)
                .cloned(),
            ..TurnChanges::default()
        };
        let mut fresh_terminations = Vec::new();
        parse_append(
            &mut candidate,
            &mut candidate_partial,
            &mut candidate_line_number,
            &appended,
            &self.wire_path,
            &mut changes,
            &mut fresh_terminations,
        )?;

        let offset = self
            .offset
            .checked_add(appended.len() as u64)
            .context("Kimi wire stream offset overflow")?;
        let updated_stamp = file_stamp(&self.wire_path)?;
        // The writer can append while the read is in progress.  Keeping the
        // current offset, rather than the metadata length, lets the next
        // refresh catch up with those bytes.
        self.tracker = candidate;
        self.partial = candidate_partial;
        self.next_line_number = candidate_line_number;
        self.offset = offset;
        self.stamp = Some(updated_stamp);
        finish_changes(&self.tracker, &mut changes);
        self.turn_changes
            .extend(changes.turns.iter().map(NativeTurn::view));
        for task_id in fresh_terminations {
            if !self.task_terminations.contains(&task_id) {
                self.task_terminations.push(task_id);
            }
        }
        // A scan that reports no turn change must not erase the final data of
        // the prompt turn the boundary scan just reported.
        if !changes.turns.is_empty() {
            self.last_scan_turns = changes.turns;
        }
        Ok(KimiWireRefresh::Updated(self.snapshot()))
    }

    /// Discard incremental state and parse the complete stream again.
    ///
    /// A complete scan cannot report history: when the stream still contains
    /// the turn this follower last observed, the scan reports that turn's final
    /// state and every later boundary, in order, because the relay may already
    /// attribute the observed turn and must see how it ended.  When continuity
    /// cannot be proven (the observed turn is gone, or the stream was truncated
    /// or replaced), the scan only baselines the current turn.
    pub fn rescan(&mut self) -> Result<KimiTaskSnapshot> {
        let bytes = fs::read(&self.wire_path).with_context(|| {
            format!(
                "read Kimi wire stream for full scan {}",
                self.wire_path.display()
            )
        })?;
        let previous = self.tracker.turn.clone();
        let mut tracker = TaskTracker::default();
        let mut partial = Vec::new();
        let mut line_count = 0;
        let mut changes = TurnChanges::default();
        parse_append(
            &mut tracker,
            &mut partial,
            &mut line_count,
            &bytes,
            &self.wire_path,
            &mut changes,
            &mut Vec::new(),
        )?;
        finish_changes(&tracker, &mut changes);
        let stamp = file_stamp(&self.wire_path)?;
        // Truncation or replacement breaks continuity even when an old
        // identity happens to be present: the stream is a different journal.
        let continuous = self
            .stamp
            .as_ref()
            .is_none_or(|previous_stamp| !stamp.requires_rescan(previous_stamp, self.offset));
        let reconciled = if continuous {
            reconcile_scan_turns(previous.as_ref(), &changes.turns)
        } else {
            None
        };
        let (retained, emitted) = match reconciled {
            Some(retained) => {
                // A turn already reported ended has no new boundary to
                // publish; only the boundaries after it do.
                let emitted = if previous.as_ref().is_some_and(|turn| turn.ended)
                    && retained.first().is_some_and(|turn| turn.ended)
                {
                    retained[1..].to_vec()
                } else {
                    retained.clone()
                };
                if let Some(current) = tracker.turn.as_mut()
                    && let Some(known) = retained.iter().find(|turn| turn.same_turn(current))
                {
                    current.baseline = known.baseline;
                }
                (retained, emitted)
            }
            None => {
                // No continuity: everything in this stream is history.
                if let Some(turn) = tracker.turn.as_mut() {
                    turn.baseline = true;
                }
                let current: Vec<NativeTurn> = tracker.turn.iter().cloned().collect();
                (current.clone(), current)
            }
        };
        self.tracker = tracker;
        self.next_line_number = line_count;
        self.partial = partial;
        self.offset = bytes.len() as u64;
        self.stamp = Some(stamp);
        self.turn_changes
            .extend(emitted.iter().map(NativeTurn::view));
        self.last_scan_turns = retained;
        Ok(self.snapshot())
    }
}

/// Complete a scan's turn history with the turn that is still current.
fn finish_changes(tracker: &TaskTracker, changes: &mut TurnChanges) {
    if changes.changed
        && let Some(turn) = tracker.turn.as_ref()
        && changes
            .turns
            .last()
            .is_none_or(|last| !last.same_turn(turn))
    {
        changes.turns.push(turn.clone());
    }
}

/// Turns a complete scan must report after the turn the follower last
/// observed, in journal order.
///
/// Returns `None` when continuity cannot be proven: the previous turn is absent
/// from the new stream, so the caller baselines the current turn instead of
/// replaying history.
fn reconcile_scan_turns(
    previous: Option<&NativeTurn>,
    history: &[NativeTurn],
) -> Option<Vec<NativeTurn>> {
    let previous = previous?;
    let index = history.iter().position(|turn| turn.same_turn(previous))?;
    let mut turns = history[index..].to_vec();
    if let Some(first) = turns.first_mut() {
        // The turn a relay may already attribute keeps the provenance it had
        // when this follower last observed it.
        first.baseline = previous.baseline;
    }
    // These boundaries happened after the last observation even though this
    // complete scan is the first thing to materialize them.
    for turn in turns.iter_mut().skip(1) {
        turn.baseline = false;
    }
    Some(turns)
}

/// Resolve the final index entry for `session_id`, then validate its native
/// directory and state identity before returning its canonical path.
pub fn resolve_session_dir(kimi_home: &Path, session_id: &str) -> Result<PathBuf> {
    ensure!(!session_id.is_empty(), "Kimi session id must not be empty");
    let canonical_home = fs::canonicalize(kimi_home).with_context(|| {
        format!(
            "canonicalize Kimi home while resolving session {session_id:?}: {}",
            kimi_home.display()
        )
    })?;
    ensure!(canonical_home.is_dir(), "Kimi home is not a directory");

    let index_path = canonical_home.join(SESSION_INDEX_FILE);
    let index = fs::read(&index_path)
        .with_context(|| format!("read Kimi session index {}", index_path.display()))?;
    let mut selected_session_dir = None;
    for (line_number, line) in complete_lines(&index, &index_path)? {
        if line.iter().all(u8::is_ascii_whitespace) {
            continue;
        }
        let entry: Value = serde_json::from_slice(line).with_context(|| {
            format!(
                "parse Kimi session index {} line {}",
                index_path.display(),
                line_number + 1
            )
        })?;
        let Some(entry) = entry.as_object() else {
            bail!(
                "Kimi session index {} line {} is not an object",
                index_path.display(),
                line_number + 1
            );
        };
        if entry.get("sessionId").and_then(Value::as_str) != Some(session_id) {
            continue;
        }
        let session_dir = entry
            .get("sessionDir")
            .and_then(Value::as_str)
            .with_context(|| {
                format!(
                    "Kimi session index {} line {} matching {session_id:?} lacks string sessionDir",
                    index_path.display(),
                    line_number + 1
                )
            })?;
        selected_session_dir = Some(PathBuf::from(session_dir));
    }

    let session_dir = selected_session_dir.with_context(|| {
        format!(
            "Kimi session index {} has no session {session_id:?}",
            index_path.display()
        )
    })?;
    ensure!(
        session_dir.is_absolute(),
        "Kimi session directory is not absolute: {}",
        session_dir.display()
    );
    let canonical_session = fs::canonicalize(&session_dir).with_context(|| {
        format!(
            "canonicalize Kimi session directory {}",
            session_dir.display()
        )
    })?;
    ensure!(
        canonical_session != canonical_home && canonical_session.starts_with(&canonical_home),
        "Kimi session directory escapes Kimi home: {}",
        canonical_session.display()
    );
    ensure!(
        canonical_session.is_dir(),
        "Kimi session directory is not a directory: {}",
        canonical_session.display()
    );

    let state_path = canonical_session.join(STATE_FILE);
    let canonical_state = fs::canonicalize(&state_path)
        .with_context(|| format!("canonicalize Kimi session state {}", state_path.display()))?;
    ensure!(
        canonical_state.starts_with(&canonical_session),
        "Kimi session state escapes session directory: {}",
        canonical_state.display()
    );
    let state: Value = serde_json::from_slice(
        &fs::read(&canonical_state)
            .with_context(|| format!("read Kimi session state {}", canonical_state.display()))?,
    )
    .with_context(|| format!("parse Kimi session state {}", canonical_state.display()))?;
    let state_id = state
        .get("id")
        .or_else(|| state.get("sessionId"))
        .and_then(Value::as_str)
        .with_context(|| {
            format!(
                "Kimi session state {} lacks string id",
                canonical_state.display()
            )
        })?;
    ensure!(
        state_id == session_id,
        "Kimi session state id {state_id:?} does not match requested session {session_id:?}"
    );
    Ok(canonical_session)
}

/// Parse the complete main-agent wire stream.
#[cfg(test)]
pub fn full_scan(wire_path: &Path) -> Result<KimiTaskSnapshot> {
    let bytes = fs::read(wire_path)
        .with_context(|| format!("read Kimi wire stream {}", wire_path.display()))?;
    let (tracker, _) = parse_complete(&bytes, wire_path)?;
    Ok(tracker.snapshot())
}

#[derive(Debug, Clone, Default)]
struct TaskTracker {
    native_agents: BTreeMap<String, (KimiBackgroundTask, mj_core::native_agent::NativeAgentState)>,
    turn: Option<NativeTurn>,
    active: BTreeMap<String, KimiBackgroundTask>,
    provider_tool_ids: BTreeSet<String>,
    observed_task_ids: BTreeSet<String>,
}

#[derive(Debug, Clone)]
struct NativeTurn {
    /// The turn's `turnId`, when the record that opened it had one.
    id: Option<KimiNativeTurnId>,
    started_at_ms: i64,
    ended: bool,
    /// The closing record said `reason: "failed"`.
    failed: bool,
    diagnostic: Option<mj_core::diagnostic::TurnDiagnostic>,
    /// This turn's opener was materialized by a complete scan.
    baseline: bool,
    /// This turn's opener was Kimi's own notification turn.
    notification: bool,
    /// The native task a notification turn answers.
    notification_task_id: Option<String>,
    /// Turn-scoped consumption per model, as Kimi journalled it.
    usage: BTreeMap<String, NativeUsage>,
    /// A usage record this build cannot read; the turn total is then a floor,
    /// not a whole-turn report, and must not enter session totals.
    usage_unreadable: bool,
}

impl NativeTurn {
    fn view(&self) -> KimiNativeTurn {
        KimiNativeTurn {
            id: self.id.clone(),
            started_at_ms: self.started_at_ms,
            ended: self.ended,
            failed: self.failed,
            diagnostic: self.diagnostic.clone(),
            baseline: self.baseline,
            notification: self.notification,
            notification_task_id: self.notification_task_id.clone(),
        }
    }

    fn same_turn(&self, other: &Self) -> bool {
        match (&self.id, &other.id) {
            (Some(left), Some(right)) => left == right,
            _ => self.started_at_ms == other.started_at_ms,
        }
    }

    fn matches_view(&self, turn: &KimiNativeTurn) -> bool {
        match (&self.id, &turn.id) {
            (Some(left), Some(right)) => left == right,
            _ => self.started_at_ms == turn.started_at_ms,
        }
    }
}

/// One Kimi `usage.record` payload.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
struct NativeUsage {
    input_other: u64,
    output: u64,
    cache_read: u64,
    cache_creation: u64,
}

impl NativeUsage {
    fn add(&mut self, other: Self) {
        self.input_other = self.input_other.saturating_add(other.input_other);
        self.output = self.output.saturating_add(other.output);
        self.cache_read = self.cache_read.saturating_add(other.cache_read);
        self.cache_creation = self.cache_creation.saturating_add(other.cache_creation);
    }

    /// Kimi counts cache reads and cache writes outside `inputOther`; every
    /// other harness reports one input figure that contains them.
    fn token_usage(self) -> mj_core::usage::TokenUsage {
        let input = self
            .input_other
            .saturating_add(self.cache_read)
            .saturating_add(self.cache_creation);
        mj_core::usage::TokenUsage {
            provider_details: None,
            scope: mj_core::usage::UsageScope::Turn,
            total_tokens: input.saturating_add(self.output),
            input_tokens: input,
            output_tokens: self.output,
            // Kimi counts thinking inside its output tokens and reports no
            // separate figure.
            thought_tokens: None,
            cached_read_tokens: Some(self.cache_read),
            cached_write_tokens: Some(self.cache_creation),
        }
    }
}

fn turn_token_usage(
    by_model: &BTreeMap<String, NativeUsage>,
    unreadable: bool,
) -> mj_core::usage::TokenUsage {
    let mut total = NativeUsage::default();
    let mut model_usage = BTreeMap::new();
    for (model, usage) in by_model {
        total.add(*usage);
        model_usage.insert(model.clone(), usage.token_usage());
    }
    let mut usage = total.token_usage();
    if unreadable {
        usage.scope = mj_core::usage::UsageScope::Unspecified;
        for model in model_usage.values_mut() {
            model.scope = mj_core::usage::UsageScope::Unspecified;
        }
    }
    usage.provider_details = Some(Box::new(mj_core::usage::ProviderTurnUsage {
        model_usage,
        ..Default::default()
    }));
    usage
}

/// Read one `usage.record` payload, or `None` when this build cannot read it.
fn parse_usage_record(record: &Value) -> Option<(String, NativeUsage)> {
    let model = record.get("model")?.as_str()?.to_owned();
    let usage = record.get("usage")?.as_object()?;
    let mut counters = NativeUsage::default();
    for (field, counter) in [
        ("inputOther", &mut counters.input_other),
        ("output", &mut counters.output),
        ("inputCacheRead", &mut counters.cache_read),
        ("inputCacheCreation", &mut counters.cache_creation),
    ] {
        *counter = match usage.get(field) {
            None | Some(Value::Null) => 0,
            Some(value) => value.as_u64()?,
        };
    }
    Some((model, counters))
}

impl TaskTracker {
    fn snapshot(&self) -> KimiTaskSnapshot {
        KimiTaskSnapshot {
            native_agents: self.native_agents.clone(),
            tasks: self.active.values().cloned().collect(),
            provider_tool_ids: self.provider_tool_ids.clone(),
            observed_task_ids: self.observed_task_ids.clone(),
        }
    }

    fn apply(&mut self, event: TaskEvent) {
        if let Some(parent_tool_call_id) = event.parent_tool_call_id.as_ref() {
            self.provider_tool_ids.insert(parent_tool_call_id.clone());
        }
        match event.kind {
            TaskEventKind::Started(task) => {
                self.observed_task_ids.insert(task.task_id.clone());
                if task.is_agent {
                    self.native_agents.insert(
                        task.task_id.clone(),
                        (
                            task.clone(),
                            mj_core::native_agent::NativeAgentState::Running,
                        ),
                    );
                }
                self.active.insert(task.task_id.clone(), task);
            }
            TaskEventKind::Terminated { task_id, state } => {
                if let Some((_, agent_state)) = self.native_agents.get_mut(&task_id) {
                    *agent_state = state;
                }
                self.observed_task_ids.insert(task_id.clone());
                self.active.remove(&task_id);
            }
        }
    }
}

#[derive(Debug, Clone)]
struct TaskEvent {
    kind: TaskEventKind,
    parent_tool_call_id: Option<String>,
}

#[derive(Debug, Clone)]
enum TaskEventKind {
    Started(KimiBackgroundTask),
    Terminated {
        task_id: String,
        state: mj_core::native_agent::NativeAgentState,
    },
}

#[derive(Debug, Clone)]
struct FileStamp {
    len: u64,
    modified: Option<SystemTime>,
    prefix: Vec<u8>,
    #[cfg(unix)]
    device: u64,
    #[cfg(unix)]
    inode: u64,
}

impl FileStamp {
    fn requires_rescan(&self, previous: &Self, offset: u64) -> bool {
        if self.len < offset {
            return true;
        }
        #[cfg(unix)]
        if (self.device, self.inode) != (previous.device, previous.inode) {
            return true;
        }
        let common_prefix_len = self.prefix.len().min(previous.prefix.len());
        if self.prefix[..common_prefix_len] != previous.prefix[..common_prefix_len] {
            return true;
        }
        // On platforms without a file identity API, a same-length rewrite is
        // still detectable when its modification time changes.
        self.len == offset && self.modified != previous.modified
    }
}

fn open_wire_file(path: &Path) -> Result<File> {
    let metadata = fs::symlink_metadata(path)
        .with_context(|| format!("stat Kimi wire stream {}", path.display()))?;
    ensure_regular_file(&metadata, path, "Kimi wire stream")?;
    OpenOptions::new()
        .read(true)
        .open(path)
        .with_context(|| format!("open Kimi wire stream {}", path.display()))
}

fn ensure_regular_file(metadata: &Metadata, path: &Path, label: &str) -> Result<()> {
    ensure!(
        !metadata.file_type().is_symlink() && metadata.is_file(),
        "{label} is not a regular file: {}",
        path.display()
    );
    Ok(())
}

fn file_stamp(path: &Path) -> Result<FileStamp> {
    let metadata = fs::symlink_metadata(path)
        .with_context(|| format!("stat Kimi wire stream {}", path.display()))?;
    ensure_regular_file(&metadata, path, "Kimi wire stream")?;
    file_stamp_from_metadata(path, &metadata)
}

fn file_stamp_from_metadata(path: &Path, metadata: &Metadata) -> Result<FileStamp> {
    let mut file = File::open(path)
        .with_context(|| format!("open Kimi wire stream for fingerprint {}", path.display()))?;
    let mut prefix = vec![0; FILE_ID_SAMPLE_BYTES.min(metadata.len() as usize)];
    let mut read = 0;
    while read < prefix.len() {
        let count = file
            .read(&mut prefix[read..])
            .with_context(|| format!("read Kimi wire stream fingerprint {}", path.display()))?;
        if count == 0 {
            prefix.truncate(read);
            break;
        }
        read += count;
    }
    Ok(FileStamp {
        len: metadata.len(),
        modified: metadata.modified().ok(),
        prefix,
        #[cfg(unix)]
        device: std::os::unix::fs::MetadataExt::dev(metadata),
        #[cfg(unix)]
        inode: std::os::unix::fs::MetadataExt::ino(metadata),
    })
}

#[cfg(test)]
fn parse_complete(bytes: &[u8], path: &Path) -> Result<(TaskTracker, u64)> {
    let mut tracker = TaskTracker::default();
    let mut line_count = 0;
    for (line_number, line) in complete_lines(bytes, path)? {
        parse_line(
            &mut tracker,
            line,
            line_number,
            path,
            &mut TurnChanges::default(),
            &mut Vec::new(),
        )?;
        line_count = line_number + 1;
    }
    Ok((tracker, line_count))
}

fn complete_lines<'a>(bytes: &'a [u8], path: &Path) -> Result<Vec<(u64, &'a [u8])>> {
    let mut lines = Vec::new();
    let mut start = 0;
    let mut line_number = 0;
    for (index, byte) in bytes.iter().enumerate() {
        if *byte != b'\n' {
            continue;
        }
        let line = &bytes[start..index];
        ensure_line_size(line, path, line_number)?;
        lines.push((line_number, trim_cr(line)));
        line_number += 1;
        start = index + 1;
    }
    if start < bytes.len() {
        let line = &bytes[start..];
        ensure_line_size(line, path, line_number)?;
        lines.push((line_number, trim_cr(line)));
    }
    Ok(lines)
}

/// The main-agent turn changes one append materialized.
///
/// Kept as `NativeTurn` (rather than the public view) until the scan commits,
/// so a turn's final state is the one reported even when it ends later in the
/// same append.
#[derive(Debug, Default)]
struct TurnChanges {
    turns: Vec<NativeTurn>,
    changed: bool,
    /// The turn already reported as current ended by an earlier scan.
    reported_ended: Option<NativeTurn>,
}

impl TurnChanges {
    fn push(&mut self, turn: &NativeTurn) {
        if self.turns.last().is_none_or(|last| !last.same_turn(turn)) {
            self.turns.push(turn.clone());
        }
    }

    fn was_reported_ended(&self, turn: &NativeTurn) -> bool {
        self.reported_ended
            .as_ref()
            .is_some_and(|reported| reported.same_turn(turn))
    }
}

fn parse_append(
    tracker: &mut TaskTracker,
    partial: &mut Vec<u8>,
    next_line_number: &mut u64,
    appended: &[u8],
    path: &Path,
    changes: &mut TurnChanges,
    task_terminations: &mut Vec<String>,
) -> Result<()> {
    partial.extend_from_slice(appended);
    let mut start = 0;
    let mut line_number = *next_line_number;
    for (index, byte) in partial.iter().enumerate() {
        if *byte != b'\n' {
            continue;
        }
        let line = &partial[start..index];
        ensure_line_size(line, path, line_number)?;
        let line = trim_cr(line);
        parse_line(tracker, line, line_number, path, changes, task_terminations)?;
        line_number += 1;
        start = index + 1;
    }
    if start == 0 {
        ensure_line_size(partial, path, line_number)?;
    } else {
        let tail = partial[start..].to_vec();
        ensure_line_size(&tail, path, line_number)?;
        *partial = tail;
    }
    *next_line_number = line_number;
    Ok(())
}

fn ensure_line_size(line: &[u8], path: &Path, line_number: u64) -> Result<()> {
    ensure!(
        line.len() <= MAX_WIRE_LINE_BYTES,
        "Kimi wire stream {} line {} exceeds {} bytes",
        path.display(),
        line_number + 1,
        MAX_WIRE_LINE_BYTES
    );
    Ok(())
}

fn trim_cr(line: &[u8]) -> &[u8] {
    line.strip_suffix(b"\r").unwrap_or(line)
}

fn native_turn_id(value: &Value) -> Option<KimiNativeTurnId> {
    match value {
        Value::Number(number) => number.as_u64().map(KimiNativeTurnId::Number),
        Value::String(text) => Some(KimiNativeTurnId::Text(text.clone())),
        _ => None,
    }
}

/// Kimi marks a turn it started for a task notification instead of a prompt.
fn is_notification_turn(record: &Value) -> bool {
    record.get("trigger").and_then(Value::as_str) == Some("notify")
        || record
            .get("origin")
            .and_then(|origin| origin.get("kind"))
            .and_then(Value::as_str)
            == Some("task")
}

/// The native task a notification turn answers.
fn notification_task_id(record: &Value) -> Option<String> {
    if !is_notification_turn(record) {
        return None;
    }
    let origin = record.get("origin");
    let task_id = origin
        .and_then(|origin| origin.get("taskId"))
        .and_then(Value::as_str)
        .filter(|task_id| !task_id.is_empty())
        .or_else(|| {
            origin
                .and_then(|origin| origin.get("notificationId"))
                .and_then(Value::as_str)
                .and_then(task_id_from_notification)
        })
        .or_else(|| {
            record
                .get("promptId")
                .and_then(Value::as_str)
                .and_then(task_id_from_notification)
        })?;
    Some(task_id.to_owned())
}

/// `task:<id>:<status>` -> `<id>`.
fn task_id_from_notification(text: &str) -> Option<&str> {
    let rest = text.strip_prefix("task:")?;
    let (task_id, status) = rest.rsplit_once(':')?;
    (!task_id.is_empty() && !status.is_empty()).then_some(task_id)
}

fn parse_line(
    tracker: &mut TaskTracker,
    line: &[u8],
    line_number: u64,
    path: &Path,
    changes: &mut TurnChanges,
    task_terminations: &mut Vec<String>,
) -> Result<()> {
    if line.iter().all(u8::is_ascii_whitespace) {
        return Ok(());
    }
    let record: Value = serde_json::from_slice(line).with_context(|| {
        format!(
            "parse Kimi wire stream {} line {}",
            path.display(),
            line_number + 1
        )
    })?;
    let Some(event_type) = record.get("type").and_then(Value::as_str) else {
        return Ok(());
    };
    // Kimi Code 2.0.2 opens a main-agent turn in its journal with
    // `turn.prompt`: its `turn.started` event is observable only and never
    // written to `wire.jsonl` (#1132). `turn.started` is still read in case a
    // build journals it.
    if matches!(event_type, "turn.prompt" | "turn.started" | "turn.ended") {
        // The main agent's records say `agentId: "main"`; an earlier Kimi
        // wrote no `agentId` into the main agent's own stream at all.
        if record
            .get("agentId")
            .is_some_and(|agent| agent.as_str() != Some("main"))
        {
            return Ok(());
        }
        // An earlier Kimi wrote no `turnId` on the prompt record either.
        let id = record.get("turnId").and_then(native_turn_id);
        let notification = is_notification_turn(&record);
        let task_id = notification_task_id(&record);
        if event_type != "turn.ended" {
            // A second opener of the turn already open adds nothing, but a
            // later record may carry the notification origin the first one
            // lacked.  The turn stays current, so the scan's end reports its
            // final state.
            if id.is_some()
                && tracker
                    .turn
                    .as_ref()
                    .is_some_and(|turn| !turn.ended && turn.id == id)
            {
                if let Some(turn) = tracker.turn.as_mut() {
                    if notification && !turn.notification {
                        turn.notification = true;
                        changes.changed = true;
                    }
                    if turn.notification_task_id.is_none()
                        && let Some(task_id) = task_id.as_ref()
                    {
                        turn.notification_task_id = Some(task_id.clone());
                        changes.changed = true;
                    }
                }
                return Ok(());
            }
            changes.changed = true;
            // An opener always invalidates the preceding failure, even if
            // malformed.  Retain an ended or replaced predecessor for this
            // scan so a relay can settle it before starting its successor.  A
            // turn already reported as current ended by an earlier scan is not
            // repeated.
            if let Some(previous) = tracker.turn.as_ref()
                && !changes.was_reported_ended(previous)
            {
                changes.push(previous);
            }
            tracker.turn = record
                .get("time")
                .and_then(Value::as_i64)
                .map(|time| NativeTurn {
                    id,
                    started_at_ms: time,
                    ended: false,
                    failed: false,
                    diagnostic: None,
                    baseline: false,
                    notification,
                    notification_task_id: task_id,
                    usage: BTreeMap::new(),
                    usage_unreadable: false,
                });
        } else if let Some(turn) = tracker
            .turn
            .as_mut()
            .filter(|turn| turn.id.is_none() || id.is_none() || turn.id == id)
            && !turn.ended
        {
            turn.ended = true;
            turn.failed = record.get("reason").and_then(Value::as_str) == Some("failed");
            turn.diagnostic = if turn.failed {
                record
                    .get("error")
                    .and_then(mj_core::diagnostic::TurnDiagnostic::from_provider)
            } else {
                None
            };
            changes.changed = true;
            changes.push(turn);
        }
        return Ok(());
    }
    if event_type == USAGE_RECORD {
        // The main agent's own stream; a record written for another agent, or
        // one Kimi scoped to the session rather than the turn, is not this
        // turn's consumption.
        if record
            .get("agentId")
            .and_then(Value::as_str)
            .is_some_and(|agent_id| agent_id != "main")
            || record.get("usageScope").and_then(Value::as_str) != Some("turn")
        {
            return Ok(());
        }
        // A malformed counter must not fail the follower: background-task
        // tracking blocks worker replacement, and losing that over an
        // accounting field would be a worse outcome than an unreadable total.
        if let Some(turn) = tracker.turn.as_mut().filter(|turn| !turn.ended) {
            match parse_usage_record(&record) {
                Some((model, usage)) => turn.usage.entry(model).or_default().add(usage),
                None => turn.usage_unreadable = true,
            }
        }
        return Ok(());
    }
    let Some(event_kind) = task_event_kind(event_type) else {
        return Ok(());
    };
    let event = parse_task_event(&record, event_kind).with_context(|| {
        format!(
            "parse Kimi task lifecycle record in {} line {}",
            path.display(),
            line_number + 1
        )
    })?;
    if let Some(event) = event {
        // A task can start and terminate between two scans, so its id never
        // appears in a task-level snapshot.  The termination record itself is
        // then the only evidence the caller gets.
        if let TaskEventKind::Terminated { task_id, .. } = &event.kind {
            task_terminations.push(task_id.clone());
        }
        tracker.apply(event);
    }
    Ok(())
}

#[derive(Debug, Clone, Copy)]
enum TaskEventType {
    Started,
    Terminated,
}

fn task_event_kind(event_type: &str) -> Option<TaskEventType> {
    match event_type {
        TASK_STARTED | LEGACY_TASK_STARTED => Some(TaskEventType::Started),
        TASK_TERMINATED | LEGACY_TASK_TERMINATED => Some(TaskEventType::Terminated),
        _ => None,
    }
}

fn parse_task_event(record: &Value, event_kind: TaskEventType) -> Result<Option<TaskEvent>> {
    if let Some(agent_id) = record.get("agentId") {
        let agent_id = agent_id
            .as_str()
            .context("lifecycle record agentId is not a string")?;
        if agent_id != "main" {
            return Ok(None);
        }
    }
    let info = record
        .get("info")
        .and_then(Value::as_object)
        .context("lifecycle record lacks object info")?;
    if let Some(info_agent_id) = info.get("agentId") {
        info_agent_id
            .as_str()
            .context("lifecycle record info.agentId is not a string")?;
    } else if record.get("agentId").is_none() {
        bail!("lifecycle record lacks agentId");
    }

    // Kimi journals detached agents and detached shell processes the same
    // way; both are background work a turn is no longer waiting on.
    if let Some(kind) = info.get("kind") {
        let kind = kind
            .as_str()
            .context("lifecycle record kind is not a string")?;
        if kind != "agent" && kind != "process" {
            return Ok(None);
        }
    } else if matches!(event_kind, TaskEventType::Started) {
        bail!("task lifecycle record lacks kind");
    }
    if let Some(detached) = info.get("detached") {
        let detached = detached
            .as_bool()
            .context("lifecycle record detached is not a boolean")?;
        if !detached {
            return Ok(None);
        }
    } else if matches!(event_kind, TaskEventType::Started) {
        bail!("task lifecycle record lacks detached");
    }

    let task_id = info
        .get("taskId")
        .and_then(Value::as_str)
        .filter(|task_id| !task_id.is_empty())
        .context("task lifecycle record lacks non-empty taskId")?
        .to_owned();
    let parent_tool_call_id = optional_string(info, "parentToolCallId")?;
    match event_kind {
        TaskEventType::Started => {
            let description = info
                .get("description")
                .and_then(Value::as_str)
                .context("task start record lacks string description")?
                .to_owned();
            let started_at_ms = info
                .get("startedAt")
                .and_then(Value::as_i64)
                .context("task start record lacks integer startedAt")?;
            if let Some(status) = info.get("status") {
                status
                    .as_str()
                    .context("task lifecycle record status is not a string")?;
            }
            Ok(Some(TaskEvent {
                kind: TaskEventKind::Started(KimiBackgroundTask {
                    is_agent: info.get("kind").and_then(Value::as_str) == Some("agent"),
                    task_id,
                    description,
                    started_at_ms,
                    parent_tool_call_id: parent_tool_call_id.clone(),
                }),
                parent_tool_call_id,
            }))
        }
        TaskEventType::Terminated => {
            if let Some(status) = info.get("status") {
                status
                    .as_str()
                    .context("task lifecycle record status is not a string")?;
            }
            Ok(Some(TaskEvent {
                kind: TaskEventKind::Terminated {
                    task_id,
                    state: match info.get("status").and_then(Value::as_str) {
                        Some("completed" | "done") => {
                            mj_core::native_agent::NativeAgentState::Completed
                        }
                        Some("failed" | "error") => mj_core::native_agent::NativeAgentState::Failed,
                        Some("cancelled" | "canceled" | "stopped") => {
                            mj_core::native_agent::NativeAgentState::Cancelled
                        }
                        _ => mj_core::native_agent::NativeAgentState::Disconnected,
                    },
                },
                parent_tool_call_id,
            }))
        }
    }
}

fn optional_string(object: &serde_json::Map<String, Value>, field: &str) -> Result<Option<String>> {
    match object.get(field) {
        None | Some(Value::Null) => Ok(None),
        Some(value) => Ok(Some(
            value
                .as_str()
                .with_context(|| format!("lifecycle record {field} is not a string"))?
                .to_owned(),
        )),
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;
    use std::path::Path;
    use std::thread;
    use std::time::Duration;

    use serde_json::json;
    use tempfile::TempDir;

    fn session_fixture() -> (TempDir, String, PathBuf) {
        let temp = tempfile::tempdir().unwrap();
        let session_id = "session-test".to_owned();
        let session_dir = temp.path().join("sessions/workspace").join(&session_id);
        fs::create_dir_all(session_dir.join("agents/main")).unwrap();
        fs::write(
            session_dir.join(STATE_FILE),
            json!({"version": 2, "id": session_id}).to_string(),
        )
        .unwrap();
        (temp, session_id, session_dir)
    }

    fn write_index(home: &Path, rows: &[Value]) {
        let contents = rows
            .iter()
            .map(Value::to_string)
            .collect::<Vec<_>>()
            .join("\n");
        fs::write(home.join(SESSION_INDEX_FILE), contents).unwrap();
    }

    fn lifecycle(
        event_type: &str,
        task_id: &str,
        parent_tool_call_id: Option<&str>,
        detached: bool,
        kind: &str,
    ) -> Value {
        let mut info = json!({
            "taskId": task_id,
            "description": "background work",
            "status": if event_type.ends_with("started") { "running" } else { "completed" },
            "detached": detached,
            "startedAt": 1234,
            "endedAt": null,
            "kind": kind,
            "agentId": "main"
        });
        if let Some(parent_tool_call_id) = parent_tool_call_id {
            info["parentToolCallId"] = Value::String(parent_tool_call_id.to_owned());
        }
        json!({"type": event_type, "agentId": "main", "info": info})
    }

    fn append_jsonl(path: &Path, records: &[Value]) {
        let mut bytes = records
            .iter()
            .map(|record| record.to_string())
            .collect::<Vec<_>>()
            .join("\n")
            .into_bytes();
        bytes.push(b'\n');
        fs::write(path, bytes).unwrap();
    }

    fn append_records(path: &Path, records: &[Value]) {
        use std::io::Write;
        let mut file = OpenOptions::new()
            .create(true)
            .append(true)
            .open(path)
            .unwrap();
        for record in records {
            writeln!(file, "{record}").unwrap();
        }
    }

    /// Records captured from a real Kimi session wire stream.
    // Hard-won: 59191cd: Kimi usage stayed empty because the bridge emits turn usage in journal records.
    #[test]
    fn turn_usage_sums_the_turn_scoped_records_kimi_journalled() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.started","agentId":"main","turnId":0,"time":1787697600000i64}),
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":12504,"output":416,"inputCacheRead":11264,"inputCacheCreation":0},"usageScope":"turn","time":1787697646392i64}),
                // A second model request in the same turn.
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":717,"output":25,"inputCacheRead":23552,"inputCacheCreation":128},"usageScope":"turn","time":1787697675995i64}),
                // Out-of-turn work Kimi does for itself is not this turn's spend.
                json!({"type":"usage.record","model":"kimi-code/k2","usage":{"inputOther":900,"output":50,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"session","time":1787697675996i64}),
                json!({"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed"}),
            ],
        );
        let follower = KimiWireFollower::open(&path).unwrap();
        assert_eq!(follower.turn_settled_since(1787697600000), Some(true));
        let usage = follower.turn_usage_since(1787697600000).unwrap();
        assert_eq!(usage.scope, mj_core::usage::UsageScope::Turn);
        assert_eq!(usage.input_tokens, 12504 + 717 + 11264 + 23552 + 128);
        assert_eq!(usage.output_tokens, 416 + 25);
        assert_eq!(usage.cached_read_tokens, Some(11264 + 23552));
        assert_eq!(usage.cached_write_tokens, Some(128));
        assert_eq!(usage.thought_tokens, None);
        assert_eq!(usage.total_tokens, usage.input_tokens + usage.output_tokens);
        let details = usage.provider_details.as_ref().unwrap();
        assert_eq!(
            details.model_usage.keys().collect::<Vec<_>>(),
            vec!["kimi-code/k3"]
        );
        assert_eq!(
            details.model_usage["kimi-code/k3"].output_tokens,
            usage.output_tokens
        );
        // A prompt that started after this turn did not spend these tokens.
        assert!(follower.turn_usage_since(1787697700000).is_none());
    }

    #[test]
    fn a_new_turn_starts_its_own_usage_and_an_unreadable_record_is_not_counted_as_whole() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.started","agentId":"main","turnId":0,"time":100}),
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":5,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":110}),
                json!({"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed"}),
                json!({"type":"turn.started","agentId":"main","turnId":1,"time":200}),
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":7,"output":3,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":210}),
            ],
        );
        let mut follower = KimiWireFollower::open(&path).unwrap();
        assert_eq!(follower.turn_settled_since(200), Some(false));
        let usage = follower.turn_usage_since(200).unwrap();
        assert_eq!((usage.input_tokens, usage.output_tokens), (7, 3));
        assert_eq!(usage.scope, mj_core::usage::UsageScope::Turn);

        // A counter this build cannot read leaves a floor, never a total a
        // session sum would trust.
        let mut file = OpenOptions::new().append(true).open(&path).unwrap();
        use std::io::Write;
        writeln!(
            file,
            "{}",
            json!({"type":"usage.record","model":"kimi-code/k3","usage":{"output":"lots"},"usageScope":"turn","time":220})
        )
        .unwrap();
        follower.refresh().unwrap();
        let usage = follower.turn_usage_since(200).unwrap();
        assert_eq!((usage.input_tokens, usage.output_tokens), (7, 3));
        assert_eq!(usage.scope, mj_core::usage::UsageScope::Unspecified);
    }

    #[test]
    fn diagnostics_follow_only_the_current_matching_main_turn() {
        let append_jsonl = |path: &Path, records: &[Value]| {
            use std::io::Write;
            let mut file = OpenOptions::new()
                .create(true)
                .append(true)
                .open(path)
                .unwrap();
            for record in records {
                writeln!(file, "{record}").unwrap();
            }
        };
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        let failure = json!({"type":"turn.ended", "agentId":"main", "turnId":1,"reason":"failed", "error":{
            "message":"Five-hour usage limit exceeded. Resets at 23:00 UTC.", "code":"provider.auth_error", "details":{"statusCode":403}
        }});
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.started","agentId":"main","turnId":1,"time":100}),
                failure.clone(),
            ],
        );
        let mut follower = KimiWireFollower::open(&path).unwrap();
        let diagnostic = follower.turn_diagnostic_since(90).unwrap();
        assert!(diagnostic.is_usage_limit());
        assert_eq!(diagnostic.http_status, Some(403));
        assert!(follower.turn_diagnostic_since(101).is_none());
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.started","agentId":"main","turnId":2,"time":200}),
                failure.clone(),
                json!({"type":"turn.ended","agentId":"child","turnId":2,"reason":"failed","error":{"message":"quota exhausted"}}),
            ],
        );
        follower.refresh().unwrap();
        assert!(follower.turn_diagnostic_since(190).is_none());
        let mut next = failure;
        next["turnId"] = json!(2);
        // An incomplete JSONL append must not produce a diagnostic.
        let bytes = serde_json::to_vec(&next).unwrap();
        let mut file = OpenOptions::new().append(true).open(&path).unwrap();
        use std::io::Write;
        file.write_all(&bytes).unwrap();
        follower.refresh().unwrap();
        assert!(follower.turn_diagnostic_since(190).is_none());
        file.write_all(b"\n").unwrap();
        follower.refresh().unwrap();
        assert!(follower.turn_diagnostic_since(190).is_some());
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.started","agentId":"main","turnId":3,"time":300}),
                json!({"type":"turn.ended","agentId":"main","turnId":3,"reason":"completed"}),
            ],
        );
        follower.refresh().unwrap();
        assert!(follower.turn_diagnostic_since(290).is_none());
    }

    /// #1132: Kimi Code 2.0.2 journals no `turn.started`; that event is
    /// observable only and never reaches `wire.jsonl`. The durable record that
    /// opens a main-agent turn is `turn.prompt`. These are the records of a
    /// turn whose stored OAuth token was refused, in the order Kimi writes
    /// them (keys and shapes from a real session wire stream and the issue).
    // Hard-won: 8d4f80a: Kimi login failures were misreported as unanswered prompts, prompting futile resends.
    #[test]
    fn a_turn_opened_by_its_prompt_record_carries_the_native_failure() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        append_jsonl(
            &path,
            &[
                json!({"type":"agent.turn.started","turnId":0,"queueItemId":"q","time":1000,"kind":"event"}),
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_1","turnId":0,"time":1001}),
                json!({"type":"agent.turn.ended","turnId":0,"outcome":"failed","errorMessage":"OAuthUnauthorizedError: Stored token for \"kimi-code\" was rejected; re-login required.","time":1003,"kind":"event"}),
                json!({"type":"turn.ended","agentId":"main","turnId":0,"reason":"failed","error":{"code":"internal","message":"Stored token for \"kimi-code\" was rejected; re-login required.","name":"OAuthUnauthorizedError","retryable":false},"durationMs":3,"time":1004}),
                json!({"type":"prompt.completed","agentId":"main","promptId":"msg_1","reason":"failed","time":1005}),
            ],
        );
        let follower = KimiWireFollower::open(&path).unwrap();
        assert_eq!(follower.turn_settled_since(1000), Some(true));
        let diagnostic = follower
            .turn_diagnostic_since(1000)
            .expect("the refused login is the turn's failure");
        assert_eq!(
            diagnostic.message,
            "Stored token for \"kimi-code\" was rejected; re-login required."
        );
        assert!(mj_core::credentials::turn_diagnostic_reports_auth_failure(
            &diagnostic
        ));
        assert!(follower.turn_diagnostic_since(1002).is_none());

        // An earlier Kimi wrote neither `agentId` nor, on the prompt, a
        // `turnId` (a real wire stream from 2026-09-05).
        let older = temp.path().join("older.jsonl");
        append_jsonl(
            &older,
            &[
                json!({"type":"turn.prompt","input":[],"origin":{"kind":"user"},"time":2000}),
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":2,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":2001}),
                json!({"type":"turn.ended","turnId":1,"reason":"completed","durationMs":1,"time":2002}),
            ],
        );
        let follower = KimiWireFollower::open(&older).unwrap();
        assert_eq!(follower.turn_settled_since(2000), Some(true));
        assert_eq!(follower.turn_usage_since(2000).unwrap().output_tokens, 2);

        // A child agent's records in the main stream are not the main turn's.
        let child = temp.path().join("child.jsonl");
        append_jsonl(
            &child,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":4,"time":3000}),
                json!({"type":"turn.prompt","agentId":"agent-2","input":[],"origin":{"kind":"user"},"turnId":0,"time":3001}),
                json!({"type":"turn.ended","agentId":"agent-2","turnId":0,"reason":"failed","error":{"message":"quota exhausted"}}),
            ],
        );
        let follower = KimiWireFollower::open(&child).unwrap();
        assert_eq!(follower.turn_settled_since(3000), Some(false));
        assert!(follower.turn_diagnostic_since(3000).is_none());
    }

    /// The record order #1705 reports: the prompt's turn ends, its prompt
    /// completes, and Kimi's own notification turn opens and later ends.
    #[test]
    fn current_turn_reports_the_issue_turn_sequence_and_its_notification_successor() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_0","turnId":0,"time":1000}),
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":5,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1001}),
                json!({"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","durationMs":2,"time":1002}),
                json!({"type":"prompt.completed","agentId":"main","promptId":"msg_0","reason":"completed","time":1003}),
            ],
        );
        let mut follower = KimiWireFollower::open(&path).unwrap();
        let turn = follower.current_turn().expect("the prompt turn");
        assert_eq!(turn.id, Some(KimiNativeTurnId::Number(0)));
        assert_eq!(turn.started_at_ms, 1000);
        assert!(turn.ended);
        assert!(!turn.failed);
        assert_eq!(turn.diagnostic, None);
        assert!(turn.baseline, "a complete scan materialized this turn");
        assert!(!turn.notification);
        assert_eq!(turn.notification_task_id, None);
        assert_eq!(
            follower.turn_usage_since(1000).unwrap().output_tokens,
            5,
            "usage attribution is unchanged"
        );
        let update = follower.take_turn_batch();
        assert_eq!(
            update,
            vec![turn.clone()],
            "the baseline scan reports its turn"
        );

        // The notification opener carries the origin that tells the relay this
        // turn is Kimi's own, not one of Mjolnir's prompts.
        append_records(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-r5ae","status":"completed","notificationId":"task:bash-r5ae:completed"},"trigger":"notify","promptId":"task:bash-r5ae:completed","turnId":1,"time":1019}),
            ],
        );
        follower.refresh().unwrap();
        let turn = follower.current_turn().expect("the notification turn");
        assert_eq!(turn.id, Some(KimiNativeTurnId::Number(1)));
        assert_eq!(turn.started_at_ms, 1019);
        assert!(!turn.ended);
        assert!(turn.notification);
        assert_eq!(turn.notification_task_id.as_deref(), Some("bash-r5ae"));
        assert!(!turn.baseline, "an incremental append opened this turn");
        assert!(follower.turn_usage_since(1019).is_none());
        assert_eq!(follower.take_turn_batch(), vec![turn.clone()]);

        append_records(
            &path,
            &[
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":7,"output":3,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1030}),
                json!({"type":"turn.ended","agentId":"main","turnId":1,"reason":"failed","error":{"message":"quota exhausted"},"time":1031}),
                json!({"type":"prompt.completed","agentId":"main","promptId":"task:bash-r5ae:completed","reason":"failed","time":1032}),
            ],
        );
        follower.refresh().unwrap();
        let turn = follower.current_turn().unwrap();
        assert_eq!(turn.id, Some(KimiNativeTurnId::Number(1)));
        assert!(turn.ended);
        assert!(turn.failed);
        assert_eq!(turn.diagnostic.clone().unwrap().message, "quota exhausted");
        assert_eq!(follower.turn_usage_since(1019).unwrap().output_tokens, 3);
        assert_eq!(follower.take_turn_batch(), vec![turn]);

        // `failed` stays true even when the closing record carries no error
        // this build can parse.
        append_records(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":2,"time":1040}),
                json!({"type":"turn.ended","agentId":"main","turnId":2,"reason":"failed","time":1041}),
            ],
        );
        follower.refresh().unwrap();
        let turn = follower.current_turn().unwrap();
        assert_eq!(turn.id, Some(KimiNativeTurnId::Number(2)));
        assert!(turn.ended);
        assert!(turn.failed);
        assert_eq!(turn.diagnostic, None);
        assert_eq!(turn.notification_task_id, None);
        assert_eq!(follower.take_turn_batch(), vec![turn]);
    }

    /// One append can close a notification turn and open the wake prompt it
    /// deferred.  Both must be reported together so a relay can settle the old
    /// turn and start the new one under one lock hold, before the queue is
    /// promoted.
    #[test]
    fn batch_keeps_the_ended_turn_before_its_deferred_wake_successor() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        fs::write(&path, "").unwrap();
        let mut follower = KimiWireFollower::open(&path).unwrap();
        assert!(follower.current_turn().is_none());
        assert!(follower.take_turn_batch().is_empty());
        append_records(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-681xsupq","status":"completed","notificationId":"task:bash-681xsupq:completed"},"trigger":"notify","promptId":"task:bash-681xsupq:completed","turnId":1,"time":1000}),
            ],
        );
        follower.refresh().unwrap();
        assert_eq!(follower.take_turn_batch().len(), 1);

        append_records(
            &path,
            &[
                json!({"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed","durationMs":8025,"time":1005}),
                json!({"type":"prompt.completed","agentId":"main","promptId":"task:bash-681xsupq:completed","reason":"completed","time":1006}),
                // The wake prompt Kimi deferred, now running as an ordinary
                // user turn.
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"trigger":"normal","promptId":"msg_wake","turnId":2,"time":1007}),
            ],
        );
        follower.refresh().unwrap();
        let batch = follower.take_turn_batch();
        assert_eq!(
            batch.len(),
            2,
            "the replaced turn is preserved before its successor"
        );
        let settled = &batch[0];
        assert_eq!(settled.id, Some(KimiNativeTurnId::Number(1)));
        assert_eq!(settled.started_at_ms, 1000);
        assert!(settled.ended);
        assert!(!settled.failed);
        assert_eq!(settled.diagnostic, None);
        assert!(settled.notification);
        assert!(!settled.baseline);
        let current = &batch[1];
        assert_eq!(current.id, Some(KimiNativeTurnId::Number(2)));
        assert_eq!(current.started_at_ms, 1007);
        assert!(!current.ended);
        assert!(!current.notification);
        assert!(!settled.is_same_turn(current));
        assert_eq!(follower.current_turn().unwrap(), *current);

        // A poll with no new records reports no change.
        follower.refresh().unwrap();
        assert!(follower.take_turn_batch().is_empty());
        assert_eq!(
            follower.current_turn().unwrap().id,
            Some(KimiNativeTurnId::Number(2))
        );

        // A second settle-then-start batch behaves the same way.
        append_records(
            &path,
            &[
                json!({"type":"turn.ended","agentId":"main","turnId":2,"reason":"completed","time":1010}),
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":3,"time":1011}),
            ],
        );
        follower.refresh().unwrap();
        let batch = follower.take_turn_batch();
        assert_eq!(batch.len(), 2);
        assert_eq!(batch[0].id, Some(KimiNativeTurnId::Number(2)));
        assert!(batch[0].ended);
        assert_eq!(batch[1].id, Some(KimiNativeTurnId::Number(3)));
        assert!(!batch[1].ended);
    }

    /// The boundary scan can end a prompt's turn and open its successor in
    /// the same append. The successor replaces `current_turn()`, so the
    /// prompt's final usage and diagnostic must be readable from the scan that
    /// materialized them.
    #[test]
    fn retained_scan_reports_the_replaced_prompt_turns_final_usage_and_diagnostic() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        fs::write(&path, "").unwrap();
        let mut follower = KimiWireFollower::open(&path).unwrap();
        append_records(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"promptId":"msg_prompt","turnId":1,"time":1000}),
            ],
        );
        follower.refresh().unwrap();
        assert_eq!(follower.take_turn_batch().len(), 1);
        let open = follower.current_turn().unwrap();
        assert!(!open.ended);
        assert!(follower.turn_usage_for(&open).is_none());

        // Usage records alone do not change the turn identity or the retained
        // scan, but the still-current turn has accumulated them.
        append_records(
            &path,
            &[
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":2,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1001}),
            ],
        );
        follower.refresh().unwrap();
        assert!(follower.take_turn_batch().is_empty());
        let usage = follower
            .turn_usage_for(&open)
            .expect("the current turn carries its accumulated usage");
        assert_eq!((usage.input_tokens, usage.output_tokens), (10, 2));

        // One append: the prompt's turn ends, then Kimi's notification turn
        // opens. `current_turn()` moves to the notification turn before the
        // monitor can read the prompt turn again.
        append_records(
            &path,
            &[
                json!({"type":"turn.ended","agentId":"main","turnId":1,"reason":"failed","error":{"message":"prompt provider failure"},"time":1002}),
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-1","status":"completed","notificationId":"task:bash-1:completed"},"promptId":"task:bash-1:completed","turnId":2,"trigger":"notify","time":1003}),
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":700,"output":70,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1004}),
            ],
        );
        follower.refresh().unwrap();
        assert_eq!(follower.take_turn_batch().len(), 2);
        let current = follower.current_turn().unwrap();
        assert_eq!(current.id, Some(KimiNativeTurnId::Number(2)));
        assert!(current.notification);

        let issued = follower
            .last_scan_prompt_turn_since(1000)
            .expect("the prompt-owned turn from the boundary scan");
        assert_eq!(issued.id, Some(KimiNativeTurnId::Number(1)));
        assert!(issued.ended);
        assert!(issued.failed);
        assert_eq!(
            issued
                .diagnostic
                .as_ref()
                .map(|diagnostic| diagnostic.message.as_str()),
            Some("prompt provider failure")
        );
        assert_eq!(
            follower.turn_for(&issued),
            Some(issued.clone()),
            "the retained final view is the tracked identity's latest state"
        );
        assert_eq!(follower.turn_for(&current), Some(current.clone()));
        let usage = follower.turn_usage_for(&issued).unwrap();
        assert_eq!((usage.input_tokens, usage.output_tokens), (10, 2));
        assert_eq!(usage.scope, mj_core::usage::UsageScope::Turn);
        // The successor's own usage is not the prompt's.
        let successor_usage = follower.turn_usage_for(&current).unwrap();
        assert_eq!(
            (successor_usage.input_tokens, successor_usage.output_tokens),
            (700, 70)
        );

        // A scan with no turn change keeps the boundary scan's final data.
        follower.refresh().unwrap();
        assert!(follower.take_turn_batch().is_empty());
        assert_eq!(
            follower
                .last_scan_prompt_turn_since(1000)
                .and_then(|turn| turn.diagnostic)
                .map(|diagnostic| diagnostic.message),
            Some("prompt provider failure".to_owned())
        );
        let usage = follower.turn_usage_for(&issued).unwrap();
        assert_eq!(usage.output_tokens, 2);
    }

    /// A turn that opens and closes between two polls is still reported, and
    /// stays current until a newer opener replaces it so a consumer can settle
    /// it exactly once.
    #[test]
    fn turn_opened_and_closed_between_polls_is_reported_until_replaced() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        fs::write(&path, "").unwrap();
        let mut follower = KimiWireFollower::open(&path).unwrap();
        append_records(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","turnId":7,"time":2000}),
                json!({"type":"turn.ended","agentId":"main","turnId":7,"reason":"completed","time":2001}),
            ],
        );
        follower.refresh().unwrap();
        let turn = follower.current_turn().expect("the between-polls turn");
        assert_eq!(turn.id, Some(KimiNativeTurnId::Number(7)));
        assert!(turn.ended);
        assert!(!turn.baseline);
        assert_eq!(follower.take_turn_batch(), vec![turn.clone()]);

        follower.refresh().unwrap();
        let again = follower.current_turn().unwrap();
        assert_eq!(again.id, Some(KimiNativeTurnId::Number(7)));
        assert!(again.ended, "the ended turn stays current across polls");
        assert!(follower.take_turn_batch().is_empty());

        // The ended turn was already reported, so its later replacement does
        // not settle it a second time.
        append_records(
            &path,
            &[json!({"type":"turn.prompt","agentId":"main","turnId":8,"time":2010})],
        );
        follower.refresh().unwrap();
        let batch = follower.take_turn_batch();
        assert_eq!(batch.len(), 1);
        assert_eq!(batch[0].id, Some(KimiNativeTurnId::Number(8)));
        assert!(!batch[0].ended);
        assert_eq!(
            follower.current_turn().unwrap().id,
            Some(KimiNativeTurnId::Number(8))
        );
    }

    #[test]
    fn baseline_marks_scan_history_and_preserves_a_live_turn_across_rescan() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","turnId":0,"time":100}),
                json!({"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","time":101}),
            ],
        );
        let mut follower = KimiWireFollower::open(&path).unwrap();
        assert!(follower.current_turn().unwrap().baseline);
        assert_eq!(follower.take_turn_batch().len(), 1);

        append_records(
            &path,
            &[json!({"type":"turn.prompt","agentId":"main","turnId":1,"time":200})],
        );
        follower.refresh().unwrap();
        assert!(!follower.current_turn().unwrap().baseline);
        assert_eq!(follower.take_turn_batch().len(), 1);

        // A rescan preserves the live provenance of a turn it has seen open.
        follower.rescan().unwrap();
        assert!(!follower.current_turn().unwrap().baseline);
        assert_eq!(follower.take_turn_batch().len(), 1);

        append_records(
            &path,
            &[
                json!({"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed","time":201}),
                json!({"type":"turn.prompt","agentId":"main","turnId":2,"time":202}),
            ],
        );
        follower.refresh().unwrap();
        let batch = follower.take_turn_batch();
        assert_eq!(batch.len(), 2);
        assert_eq!(batch[0].id, Some(KimiNativeTurnId::Number(1)));
        assert!(batch[0].ended);
        assert_eq!(batch[1].id, Some(KimiNativeTurnId::Number(2)));
        assert!(!batch[1].baseline);

        // A different turn materialized by a complete scan is history again.
        append_jsonl(
            &path,
            &[json!({"type":"turn.prompt","agentId":"main","turnId":9,"time":300})],
        );
        follower.rescan().unwrap();
        let turn = follower.current_turn().unwrap();
        assert_eq!(turn.id, Some(KimiNativeTurnId::Number(9)));
        assert!(turn.baseline);
        let batch = follower.take_turn_batch();
        assert_eq!(batch.len(), 1);
        assert!(batch[0].baseline);
    }

    /// A complete scan after a transient read failure still proves how the
    /// turn a relay already attributes ended, and reports every boundary that
    /// happened while the follower was catching up.
    #[test]
    fn rescan_reports_the_observed_failed_turn_and_its_later_boundaries_in_order() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        fs::write(&path, "").unwrap();
        let mut follower = KimiWireFollower::open(&path).unwrap();
        append_records(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":0,"time":1000}),
            ],
        );
        follower.refresh().unwrap();
        assert!(!follower.current_turn().unwrap().baseline);
        assert_eq!(follower.take_turn_batch().len(), 1);

        // The follower cannot read incrementally; the journal advances before
        // a complete scan recovers it.
        append_records(
            &path,
            &[
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":5,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":1001}),
                json!({"type":"turn.ended","agentId":"main","turnId":0,"reason":"failed","error":{"message":"quota exhausted"},"time":1002}),
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"turnId":1,"time":1003}),
                json!({"type":"turn.ended","agentId":"main","turnId":1,"reason":"completed","time":1004}),
            ],
        );
        follower.rescan().unwrap();
        let batch = follower.take_turn_batch();
        assert_eq!(batch.len(), 2, "the observed turn and its successor");
        let failed = &batch[0];
        assert_eq!(failed.id, Some(KimiNativeTurnId::Number(0)));
        assert!(failed.ended && failed.failed);
        assert_eq!(
            failed.diagnostic.as_ref().unwrap().message,
            "quota exhausted"
        );
        assert!(
            !failed.baseline,
            "the relay already observed this turn live"
        );
        let successor = &batch[1];
        assert_eq!(successor.id, Some(KimiNativeTurnId::Number(1)));
        assert!(successor.ended && !successor.failed);
        assert!(!successor.baseline, "a later boundary is not history");
        assert_eq!(follower.current_turn().unwrap(), *successor);

        // The retained scan still serves the observed turn's final usage and
        // diagnostic after `current_turn` moved on.
        let known = follower.turn_for(failed).unwrap();
        assert!(known.ended && known.failed);
        assert_eq!(
            known.diagnostic.as_ref().unwrap().message,
            "quota exhausted"
        );
        assert_eq!(follower.turn_usage_for(failed).unwrap().output_tokens, 5);

        // A second scan proves the same final state and replays nothing.
        follower.rescan().unwrap();
        assert!(follower.take_turn_batch().is_empty());
    }

    /// A truncated stream that happens to contain the observed identity is not
    /// continuity: replaying it could publish a rewritten history, so only the
    /// current turn is baselined.
    #[test]
    fn rescan_with_a_truncated_stream_baselines_instead_of_replaying() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        fs::write(&path, "").unwrap();
        let mut follower = KimiWireFollower::open(&path).unwrap();
        append_records(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","turnId":0,"time":1000}),
                json!({"type":"unknown","padding":"x".repeat(256)}),
            ],
        );
        follower.refresh().unwrap();
        assert!(!follower.current_turn().unwrap().baseline);
        assert_eq!(follower.take_turn_batch().len(), 1);

        // The same observed identity, but the stream is now shorter than the
        // offset this follower committed: a rewrite, not an append.
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.prompt","agentId":"main","turnId":0,"time":1000}),
                json!({"type":"turn.ended","agentId":"main","turnId":0,"reason":"completed","time":1001}),
            ],
        );
        follower.rescan().unwrap();
        let batch = follower.take_turn_batch();
        assert_eq!(batch.len(), 1);
        assert_eq!(batch[0].id, Some(KimiNativeTurnId::Number(0)));
        assert!(batch[0].ended);
        assert!(batch[0].baseline, "a truncated stream is history");
    }

    #[test]
    fn a_turn_without_a_turn_id_uses_its_opener_time_as_identity() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.prompt","input":[],"origin":{"kind":"user"},"time":2000}),
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":2,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":2001}),
                json!({"type":"turn.ended","turnId":1,"reason":"completed","durationMs":1,"time":2002}),
            ],
        );
        let mut follower = KimiWireFollower::open(&path).unwrap();
        let first = follower.current_turn().unwrap();
        assert_eq!(
            first.id, None,
            "the closing record's id is not the opener's"
        );
        assert_eq!(first.started_at_ms, 2000);
        assert!(first.ended);
        assert!(first.baseline);
        assert_eq!(follower.take_turn_batch(), vec![first.clone()]);

        append_records(
            &path,
            &[json!({"type":"turn.prompt","input":[],"origin":{"kind":"user"},"time":3000})],
        );
        follower.refresh().unwrap();
        let second = follower.current_turn().unwrap();
        assert_eq!(second.id, None);
        assert_eq!(second.started_at_ms, 3000);
        assert!(!first.is_same_turn(&second));
        assert_eq!(follower.take_turn_batch(), vec![second]);
    }

    #[test]
    fn repeated_string_turn_id_keeps_the_turn_and_merges_the_notification() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.started","agentId":"main","turnId":"turn-a","time":100}),
                json!({"type":"usage.record","model":"kimi-code/k3","usage":{"inputOther":10,"output":5,"inputCacheRead":0,"inputCacheCreation":0},"usageScope":"turn","time":101}),
                // A later opener for the same turn adds the notification
                // origin the first record did not carry.
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-r5ae"},"trigger":"notify","promptId":"task:bash-r5ae:completed","turnId":"turn-a","time":102}),
            ],
        );
        let mut follower = KimiWireFollower::open(&path).unwrap();
        let turn = follower.current_turn().unwrap();
        assert_eq!(turn.id, Some(KimiNativeTurnId::Text("turn-a".to_owned())));
        assert_eq!(
            turn.started_at_ms, 100,
            "the repeated opener does not restart it"
        );
        assert!(!turn.ended);
        assert!(turn.notification);
        assert_eq!(turn.notification_task_id.as_deref(), Some("bash-r5ae"));
        assert_eq!(follower.turn_usage_since(100).unwrap().output_tokens, 5);
        assert_eq!(follower.take_turn_batch(), vec![turn]);
    }

    #[test]
    fn notification_task_identity_merges_and_falls_back_to_the_notification_id() {
        let temp = tempfile::tempdir().unwrap();
        let path = temp.path().join("wire.jsonl");
        append_jsonl(
            &path,
            &[
                json!({"type":"turn.started","agentId":"main","turnId":"turn-n","time":100}),
                // No `origin.taskId`; the notification id states the task.
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","notificationId":"task:agent-7:completed"},"trigger":"notify","promptId":"task:agent-7:completed","turnId":"turn-n","time":101}),
            ],
        );
        let follower = KimiWireFollower::open(&path).unwrap();
        let turn = follower.current_turn().unwrap();
        assert!(turn.notification);
        assert_eq!(turn.notification_task_id.as_deref(), Some("agent-7"));

        // The prompt id is the last fallback when the opener has no origin
        // task identity at all.
        let fallback = temp.path().join("fallback.jsonl");
        append_jsonl(
            &fallback,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task"},"trigger":"notify","promptId":"task:bash-9:completed","turnId":9,"time":200}),
            ],
        );
        let follower = KimiWireFollower::open(&fallback).unwrap();
        assert_eq!(
            follower
                .current_turn()
                .unwrap()
                .notification_task_id
                .as_deref(),
            Some("bash-9")
        );

        // A non-notification turn never gets a task identity, even with a
        // task-shaped prompt id.
        let user = temp.path().join("user.jsonl");
        append_jsonl(
            &user,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"user"},"trigger":"normal","promptId":"task:fake:completed","turnId":10,"time":300}),
            ],
        );
        let follower = KimiWireFollower::open(&user).unwrap();
        assert_eq!(follower.current_turn().unwrap().notification_task_id, None);
    }

    #[test]
    fn resolve_uses_last_matching_index_row_and_validates_state() {
        let (temp, session_id, session_dir) = session_fixture();
        let second = temp.path().join("sessions/other").join(&session_id);
        fs::create_dir_all(&second).unwrap();
        fs::write(
            second.join(STATE_FILE),
            json!({"id": session_id}).to_string(),
        )
        .unwrap();
        write_index(
            temp.path(),
            &[
                json!({"sessionId": session_id, "sessionDir": session_dir}),
                json!({"sessionId": session_id, "sessionDir": second}),
            ],
        );
        assert_eq!(
            resolve_session_dir(temp.path(), &session_id).unwrap(),
            second.canonicalize().unwrap()
        );
    }

    #[test]
    fn resolve_rejects_session_path_outside_home() {
        let (temp, session_id, _) = session_fixture();
        let outside = tempfile::tempdir().unwrap();
        let outside_session = outside.path().join("session");
        fs::create_dir_all(&outside_session).unwrap();
        fs::write(
            outside_session.join(STATE_FILE),
            json!({"id": session_id}).to_string(),
        )
        .unwrap();
        write_index(
            temp.path(),
            &[json!({"sessionId": session_id, "sessionDir": outside_session})],
        );
        let error = resolve_session_dir(temp.path(), &session_id)
            .unwrap_err()
            .to_string();
        assert!(error.contains("escapes Kimi home"), "{error}");
    }

    #[test]
    fn resolve_rejects_state_id_mismatch() {
        let (temp, session_id, session_dir) = session_fixture();
        fs::write(
            session_dir.join(STATE_FILE),
            json!({"id": "other"}).to_string(),
        )
        .unwrap();
        write_index(
            temp.path(),
            &[json!({"sessionId": session_id, "sessionDir": session_dir})],
        );
        let error = resolve_session_dir(temp.path(), &session_id)
            .unwrap_err()
            .to_string();
        assert!(error.contains("does not match"), "{error}");
    }

    #[test]
    fn duplicate_starts_are_idempotent_and_terminal_status_is_ignored() {
        let temp = tempfile::tempdir().unwrap();
        let wire = temp.path().join("wire.jsonl");
        let start = lifecycle(TASK_STARTED, "same", None, true, "agent");
        let mut terminate = lifecycle(TASK_TERMINATED, "same", None, true, "agent");
        terminate["info"]["status"] = json!("aborted");
        append_jsonl(&wire, &[start.clone(), start, terminate]);
        assert!(full_scan(&wire).unwrap().tasks.is_empty());
    }

    // Hard-won: 492a4bd: Kimi background shells were invisible and could not be stopped while the turn ran.
    #[test]
    fn detached_process_task_is_tracked_until_it_terminates() {
        let temp = tempfile::tempdir().unwrap();
        let wire = temp.path().join("wire.jsonl");
        // Kimi's process records carry no info.agentId and may omit timeoutMs.
        let mut start = lifecycle(
            TASK_STARTED,
            "bash-r5ae",
            Some("tool_bash"),
            true,
            "process",
        );
        start["info"].as_object_mut().unwrap().remove("agentId");
        let mut terminate = lifecycle(
            TASK_TERMINATED,
            "bash-r5ae",
            Some("tool_bash"),
            true,
            "process",
        );
        terminate["info"].as_object_mut().unwrap().remove("agentId");
        append_jsonl(&wire, &[start.clone()]);

        let snapshot = full_scan(&wire).unwrap();
        assert_eq!(
            snapshot
                .tasks
                .iter()
                .map(|task| task.task_id.as_str())
                .collect::<Vec<_>>(),
            ["bash-r5ae"]
        );
        assert_eq!(
            snapshot.task("bash-r5ae").unwrap().parent_tool_call_id,
            Some("tool_bash".to_owned())
        );

        append_jsonl(&wire, &[start, terminate]);
        assert!(full_scan(&wire).unwrap().tasks.is_empty());
    }

    /// A task can start and terminate between two polls: no task-level
    /// snapshot ever contains it, so the termination record itself must reach
    /// the caller for the delayed notification turn that answers it.
    #[test]
    fn a_task_that_starts_and_terminates_between_polls_is_emitted_for_its_notification() {
        let temp = tempfile::tempdir().unwrap();
        let wire = temp.path().join("wire.jsonl");
        fs::write(&wire, "").unwrap();
        let mut follower = KimiWireFollower::open(&wire).unwrap();
        assert!(follower.take_task_terminations().is_empty());

        // Both records land in one append, so the active task level is empty
        // before and after: the usual set difference cannot see the
        // termination.
        append_records(
            &wire,
            &[
                lifecycle(TASK_STARTED, "bash-one-scan", None, true, "process"),
                lifecycle(TASK_TERMINATED, "bash-one-scan", None, true, "process"),
            ],
        );
        follower.refresh().unwrap();
        assert!(follower.snapshot().tasks.is_empty());
        assert_eq!(
            follower.take_task_terminations(),
            ["bash-one-scan".to_owned()]
        );

        // The notification turn arrives in a later scan and names the same
        // task, which is how the relay matches it to the held termination.
        append_records(
            &wire,
            &[
                json!({"type":"turn.prompt","agentId":"main","input":[],"origin":{"kind":"task","taskId":"bash-one-scan","status":"completed","notificationId":"task:bash-one-scan:completed"},"trigger":"notify","promptId":"task:bash-one-scan:completed","turnId":1,"time":1000}),
            ],
        );
        follower.refresh().unwrap();
        assert!(follower.take_task_terminations().is_empty());
        let turn = follower.current_turn().unwrap();
        assert!(turn.notification);
        assert_eq!(turn.notification_task_id.as_deref(), Some("bash-one-scan"));
        assert_eq!(follower.take_turn_batch(), vec![turn]);

        // A complete scan is history: it must not re-emit the termination.
        follower.rescan().unwrap();
        assert!(follower.take_task_terminations().is_empty());

        // An append-only termination after a rescan is still fresh.  Detached
        // agents are reported the same way as processes.
        append_records(
            &wire,
            &[
                lifecycle(TASK_STARTED, "bash-after-rescan", None, true, "agent"),
                lifecycle(TASK_TERMINATED, "bash-after-rescan", None, true, "agent"),
            ],
        );
        follower.refresh().unwrap();
        assert_eq!(
            follower.take_task_terminations(),
            ["bash-after-rescan".to_owned()]
        );
        assert!(follower.take_task_terminations().is_empty());
    }

    #[test]
    fn legacy_termination_alias_removes_task() {
        let temp = tempfile::tempdir().unwrap();
        let wire = temp.path().join("wire.jsonl");
        append_jsonl(
            &wire,
            &[
                lifecycle(LEGACY_TASK_STARTED, "legacy", None, true, "agent"),
                lifecycle(LEGACY_TASK_TERMINATED, "legacy", None, true, "agent"),
            ],
        );

        assert!(full_scan(&wire).unwrap().tasks.is_empty());
    }

    #[test]
    fn follower_retains_partial_line_until_completion() {
        let temp = tempfile::tempdir().unwrap();
        let wire = temp.path().join("wire.jsonl");
        let line = lifecycle(TASK_STARTED, "partial", None, true, "agent").to_string();
        fs::write(&wire, &line[..line.len() / 2]).unwrap();
        let mut follower = KimiWireFollower::open(&wire).unwrap();
        assert!(follower.snapshot().tasks.is_empty());
        let mut file = OpenOptions::new().append(true).open(&wire).unwrap();
        use std::io::Write;
        file.write_all(&line.as_bytes()[line.len() / 2..]).unwrap();
        file.write_all(b"\n").unwrap();
        assert!(matches!(
            follower.refresh().unwrap(),
            KimiWireRefresh::Updated(_)
        ));
        assert_eq!(follower.snapshot().tasks[0].task_id, "partial");

        // A partial task line can begin exactly after bytes consumed from an
        // unrelated complete record; keep this offset case with the same
        // partial-line completion invariant.
        let equal_wire = temp.path().join("equal-tail.jsonl");
        let complete = b"{\"type\":\"unknown\"}\n";
        let partial = lifecycle(TASK_STARTED, "equal-tail", None, true, "agent").to_string();
        assert!(partial.len() >= complete.len());
        let mut prefix = complete.to_vec();
        prefix.extend_from_slice(&partial.as_bytes()[..complete.len()]);
        fs::write(&equal_wire, prefix).unwrap();
        let mut follower = KimiWireFollower::open(&equal_wire).unwrap();
        assert!(follower.snapshot().tasks.is_empty());
        let mut file = OpenOptions::new().append(true).open(&equal_wire).unwrap();
        file.write_all(&partial.as_bytes()[complete.len()..])
            .unwrap();
        file.write_all(b"\n").unwrap();
        follower.refresh().unwrap();
        assert_eq!(follower.snapshot().tasks[0].task_id, "equal-tail");
    }

    #[test]
    fn malformed_relevant_line_fails_closed() {
        let temp = tempfile::tempdir().unwrap();
        let wire = temp.path().join("wire.jsonl");
        fs::write(&wire, b"{\"type\":\"task.started\",\"agentId\":\"main\"}\n").unwrap();
        let error = full_scan(&wire).unwrap_err().to_string();
        assert!(error.contains("task lifecycle"), "{error}");
    }

    #[test]
    fn follower_detects_truncation_and_replacement() {
        let temp = tempfile::tempdir().unwrap();
        let wire = temp.path().join("wire.jsonl");
        append_jsonl(&wire, &[json!({"type":"unknown"})]);
        let mut follower = KimiWireFollower::open(&wire).unwrap();
        fs::write(&wire, b"{}\n").unwrap();
        // Ensure filesystems with coarse timestamp granularity still expose
        // the replacement through the Unix inode identity or prefix sample.
        thread::sleep(Duration::from_millis(2));
        assert!(matches!(
            follower.refresh().unwrap(),
            KimiWireRefresh::RescanRequired
        ));
    }
}
