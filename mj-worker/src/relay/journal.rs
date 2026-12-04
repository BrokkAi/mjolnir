//! Durable storage for the relay: the on-disk journal of sealed and active
//! segments, snapshot persistence, restart recovery, and the parts of
//! `DurableRelay` that make an event or a snapshot durable before it is
//! acknowledged to a caller.

/// Terminal command ids kept past journal acknowledgement so a retried
/// submit with a known id is answered from the ledger instead of re-run.
pub(crate) const RETAINED_TERMINAL_COMMANDS: usize = mj_core::relay::RELAY_RETRY_ID_RETENTION;

use std::fs::{self, File, OpenOptions};
use std::io::BufRead;
#[cfg(test)]
use std::io::Write;
use std::ops::ControlFlow;
use std::path::Path;
#[cfg(test)]
use std::path::PathBuf;

use agent_client_protocol::v1::schema::{SessionUpdate, ToolCallContent};
use anyhow::{Context, Result, anyhow, bail};
#[cfg(test)]
use flate2::Compression;
use flate2::read::GzDecoder;
#[cfg(test)]
use flate2::write::GzEncoder;

use mj_core::activity::ForegroundOwner;
use mj_core::clock::epoch_millis;

#[cfg(test)]
use super::snapshot::validate_relay_event;
use super::snapshot::{
    RELAY_EVENT_FORMAT_V2, RelayCommand, RelayCommandOutcome, RelayDispatchState, RelayEvent,
    RelayObservation, RelaySnapshot, clamp_observation, ensure_byte_budget,
    ensure_serialized_budget, relay_event_digest, session_update_changes_state,
    validate_relay_digest, validate_relay_event_self,
};
use super::{
    DurableRelay, RELAY_EVENT_BYTE_BUDGET, RELAY_EVENT_ENVELOPE_RESERVE, RELAY_HOT_EVENT_CAPACITY,
    RELAY_STATE_BYTE_BUDGET, RestoredRelaySeed, db, restored_relay_seed_path,
};
#[cfg(test)]
use super::{RELAY_ACTIVE_SEGMENT, RELAY_JOURNAL_DIR, RELAY_STATE_FILE};

/// Journal segments hold the full session transcript; create them owner-only
/// the way credentials and checkpoint archives are created.
#[cfg(test)]
fn owner_only_create_options() -> OpenOptions {
    let options = OpenOptions::new();
    #[cfg(unix)]
    let options = {
        use std::os::unix::fs::OpenOptionsExt;
        let mut options = options;
        options.mode(0o600);
        options
    };
    options
}

#[derive(Debug, Clone)]
pub(crate) struct RelayJournalSpan {
    #[cfg(test)]
    pub(crate) path: PathBuf,
    /// Physical first ordinal in `path`; it may precede `after_ordinal` when a
    /// crash left an overlapping active/sealed copy.
    pub(crate) file_first_ordinal: u64,
    pub(crate) file_last_ordinal: u64,
}

/// Persist the snapshot without ever recreating the worker root. Session
/// teardown deletes that directory while this daemon may still be alive, and a
/// recreated root holding only a snapshot cannot be reopened: its frontier
/// would run ahead of a journal that no longer exists.
#[cfg(test)]
pub(crate) fn persist_relay_snapshot(root: &Path, snapshot: &RelaySnapshot) -> Result<()> {
    let body = serde_json::to_vec(snapshot)?;
    mj_core::config::atomic_write_existing(&root.join(RELAY_STATE_FILE), &body)
}

#[cfg(test)]
fn seal_active_relay_segment(journal: &Path, metadata: &mut RelayJournalSpan) -> Result<()> {
    let active = journal.join(RELAY_ACTIVE_SEGMENT);
    let sealed_name = format!(
        "segment-{:020}-{:020}.jsonl.gz",
        metadata.file_first_ordinal, metadata.file_last_ordinal
    );
    let temporary = journal.join(format!("{sealed_name}.new"));
    let destination = journal.join(sealed_name);
    let file = owner_only_create_options()
        .create(true)
        .truncate(true)
        .write(true)
        .open(&temporary)?;
    let mut encoder = GzEncoder::new(file, Compression::default());
    visit_relay_journal_file(&active, JournalReadMode::Strict, |event, _| {
        serde_json::to_writer(&mut encoder, &event)?;
        encoder.write_all(b"\n")?;
        Ok(ControlFlow::Continue(()))
    })?;
    let file = encoder.finish()?;
    file.sync_all()?;
    fs::rename(&temporary, &destination)?;
    // The sealed copy must be durable before the active segment is replaced.
    sync_directory(journal)?;

    let replacement = journal.join("active.jsonl.new");
    let file = owner_only_create_options()
        .create(true)
        .truncate(true)
        .write(true)
        .open(&replacement)?;
    file.sync_all()?;
    fs::rename(&replacement, active)?;
    // From this point the live active path is empty. Publish the sealed path
    // in memory before the final directory sync so even a reported sync error
    // cannot make a subsequent retry append against stale file metadata.
    metadata.path = destination;
    sync_directory(journal)
}

#[cfg(test)]
fn inspect_relay_journal_file(
    path: &Path,
    repair_partial_tail: bool,
) -> Result<Option<RelayJournalSpan>> {
    let mut first: Option<RelayEvent> = None;
    let mut previous: Option<RelayEvent> = None;
    let mode = if repair_partial_tail {
        JournalReadMode::RepairTail
    } else {
        JournalReadMode::Strict
    };
    visit_relay_journal_file(path, mode, |event, encoded_len| {
        ensure_byte_budget(encoded_len, RELAY_EVENT_BYTE_BUDGET, "relay event")?;
        if let Some(previous) = &previous {
            validate_relay_event(previous.ordinal, &previous.digest, &event)
                .with_context(|| format!("validate relay journal {}", path.display()))?;
        } else {
            validate_relay_event_self(&event)
                .with_context(|| format!("validate relay journal {}", path.display()))?;
            first = Some(event.clone());
        }
        previous = Some(event);
        Ok(ControlFlow::Continue(()))
    })?;
    Ok(first.zip(previous).map(|(first, last)| RelayJournalSpan {
        #[cfg(test)]
        path: path.to_owned(),
        file_first_ordinal: first.ordinal,
        file_last_ordinal: last.ordinal,
    }))
}

pub(in crate::relay) fn sealed_relay_journal_metadata(path: &Path) -> Result<RelayJournalSpan> {
    let Some(name) = path.file_name().and_then(|name| name.to_str()) else {
        bail!("relay segment has a non-UTF-8 name: {}", path.display());
    };
    let Some(range) = name
        .strip_prefix("segment-")
        .and_then(|name| name.strip_suffix(".jsonl.gz"))
    else {
        bail!("invalid sealed relay segment name {}", path.display());
    };
    let Some((first, last)) = range.split_once('-') else {
        bail!("invalid sealed relay segment range {}", path.display());
    };
    let first = first
        .parse::<u64>()
        .with_context(|| format!("parse first ordinal from {}", path.display()))?;
    let last = last
        .parse::<u64>()
        .with_context(|| format!("parse last ordinal from {}", path.display()))?;
    if first == 0 || first > last {
        bail!("invalid sealed relay segment range {first}-{last}");
    }
    Ok(RelayJournalSpan {
        #[cfg(test)]
        path: path.to_owned(),
        file_first_ordinal: first,
        file_last_ordinal: last,
    })
}

pub(crate) fn visit_relay_journal_file(
    path: &Path,
    mode: JournalReadMode,
    mut visitor: impl FnMut(RelayEvent, usize) -> Result<ControlFlow<()>>,
) -> Result<Vec<RelayJournalGap>> {
    if !path.exists() {
        return Ok(Vec::new());
    }
    let compressed = path.extension().is_some_and(|extension| extension == "gz");
    if compressed {
        let file = File::open(path).with_context(|| format!("open {}", path.display()))?;
        let decoder = GzDecoder::new(file);
        let mut reader = std::io::BufReader::new(decoder);
        let scan = visit_relay_journal_reader(
            path,
            &mut reader,
            mode.without_tail_repair(),
            &mut visitor,
        )?;
        return Ok(scan.gaps);
    }

    let file = File::open(path).with_context(|| format!("open {}", path.display()))?;
    let mut reader = std::io::BufReader::new(file);
    let scan = visit_relay_journal_reader(path, &mut reader, mode, &mut visitor)?;
    drop(reader);
    if let Some(valid_len) = scan.truncate_to {
        let file = OpenOptions::new()
            .write(true)
            .open(path)
            .with_context(|| format!("open torn relay journal {}", path.display()))?;
        file.set_len(valid_len)?;
        file.sync_data()?;
        if let Some(parent) = path.parent() {
            sync_directory(parent)?;
        }
    }
    Ok(scan.gaps)
}

/// How a journal file is read when a record does not parse.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub(crate) enum JournalReadMode {
    /// Read-only and strict: an unparseable terminated record aborts the scan.
    /// A torn tail (no trailing newline) stops cleanly without touching the file.
    Strict,
    /// Startup repair of the live active segment: like `Strict`, but a torn tail
    /// is truncated to the last complete record.
    RepairTail,
    /// Recovery: an unparseable terminated record is skipped and recorded as a
    /// byte gap; the scan recovers every intact record either side of it. A torn
    /// tail stops cleanly (never truncates — recovery is read-only).
    Recover,
}

impl JournalReadMode {
    /// Tail repair is meaningless for a compressed sealed segment (its bytes are
    /// gzip-framed and immutable), so drop it there while keeping recovery.
    fn without_tail_repair(self) -> Self {
        match self {
            JournalReadMode::RepairTail => JournalReadMode::Strict,
            other => other,
        }
    }
}

/// A run of unrecoverable bytes skipped during `Recover` — one or more corrupt
/// records. The surrounding good records are recovered; the caller correlates
/// the byte range with ordinals from the events it did receive.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) struct RelayJournalGap {
    pub(crate) byte_offset: u64,
    pub(crate) byte_len: usize,
}

struct RelayJournalScan {
    truncate_to: Option<u64>,
    gaps: Vec<RelayJournalGap>,
}

fn visit_relay_journal_reader(
    path: &Path,
    reader: &mut impl BufRead,
    mode: JournalReadMode,
    visitor: &mut impl FnMut(RelayEvent, usize) -> Result<ControlFlow<()>>,
) -> Result<RelayJournalScan> {
    let mut line = Vec::new();
    let mut complete_bytes = 0_u64;
    let mut gaps = Vec::new();
    loop {
        let (consumed, terminated) = read_bounded_line(reader, &mut line, RELAY_EVENT_BYTE_BUDGET)
            .with_context(|| format!("read relay journal {}", path.display()))?;
        if consumed == 0 {
            return Ok(RelayJournalScan {
                truncate_to: None,
                gaps,
            });
        }
        if !terminated {
            // A line with no trailing newline is a partial or in-flight append,
            // never a committed event: `append_relay_event` writes each record
            // and its newline in a single call. Stop at the last complete
            // record instead of parsing the torn bytes (which fails with an
            // "EOF while parsing" error). Repair mode truncates the torn tail;
            // every other mode leaves the file untouched for the writer to
            // finish.
            return Ok(RelayJournalScan {
                truncate_to: (mode == JournalReadMode::RepairTail).then_some(complete_bytes),
                gaps,
            });
        }
        let record_offset = complete_bytes;
        complete_bytes = complete_bytes
            .checked_add(u64::try_from(consumed).context("relay journal length overflow")?)
            .ok_or_else(|| anyhow!("relay journal length overflow"))?;
        if line.is_empty() {
            continue;
        }
        let event = match serde_json::from_slice(&line) {
            Ok(event) => event,
            Err(error) => {
                // A terminated record that will not parse is unrecoverable. In
                // recovery, skip it so its corruption cannot poison the intact
                // records around it; otherwise fail as before.
                if mode == JournalReadMode::Recover {
                    tracing::warn!(
                        journal = %path.display(),
                        byte_offset = record_offset,
                        bytes = line.len(),
                        %error,
                        "skipping unparseable relay journal record during recovery",
                    );
                    gaps.push(RelayJournalGap {
                        byte_offset: record_offset,
                        byte_len: line.len(),
                    });
                    continue;
                }
                return Err(anyhow::Error::new(error)).with_context(|| {
                    format!(
                        "parse relay journal {} at byte offset {record_offset}",
                        path.display()
                    )
                });
            }
        };
        // A record that parses but whose bytes were altered fails to recompute
        // its own digest. In recovery that is corruption too — skip it so a
        // flipped byte cannot be served as a valid but wrong record, and so it
        // cannot poison its neighbours. Strict/RepairTail leave this to the
        // caller's own validation, as before.
        if mode == JournalReadMode::Recover
            && let Err(error) = validate_relay_event_self(&event)
        {
            tracing::warn!(
                journal = %path.display(),
                byte_offset = record_offset,
                bytes = line.len(),
                %error,
                "skipping relay journal record that failed self-validation during recovery",
            );
            gaps.push(RelayJournalGap {
                byte_offset: record_offset,
                byte_len: line.len(),
            });
            continue;
        }
        if visitor(event, line.len())?.is_break() {
            return Ok(RelayJournalScan {
                truncate_to: None,
                gaps,
            });
        }
    }
}

use mj_core::relay::protocol::read_bounded_line;

pub(crate) fn read_restored_relay_seed(root: &Path) -> Result<Option<RestoredRelaySeed>> {
    let path = restored_relay_seed_path(root);
    if !path.exists() {
        return Ok(None);
    }
    let bytes = fs::read(&path).with_context(|| format!("read {}", path.display()))?;
    let seed: RestoredRelaySeed =
        serde_json::from_slice(&bytes).with_context(|| format!("parse {}", path.display()))?;
    seed.validate()
        .with_context(|| format!("validate {}", path.display()))?;
    Ok(Some(seed))
}

use mj_core::config::sync_directory;

impl DurableRelay {
    #[cfg(test)]
    fn retained_event_body_count(&self) -> usize {
        self.hot_events.len()
    }

    pub(crate) fn append_relay_event(
        &mut self,
        command_id: Option<&str>,
        observation: RelayObservation,
    ) -> Result<u64> {
        self.prepare_journal_append(command_id, &observation)?;
        self.append_relay_event_after_checkpoint_hold(command_id, observation)
    }

    pub(super) fn prepare_journal_append(
        &mut self,
        command_id: Option<&str>,
        observation: &RelayObservation,
    ) -> Result<()> {
        self.flush_pending_text_chunk()?;
        if let Some(failure) = &self.fatal_sync_error {
            bail!("relay writes disabled after sync failure: {failure}");
        }
        // If this event ends the hold, deferred writes must be recorded first.
        self.end_checkpoint_hold_for(command_id, observation)?;
        // Releasing a hold can replay a final buffered text chunk.
        self.flush_pending_text_chunk()
    }

    /// Budget failures here precede journal commit. A submit ends any hold
    /// separately so deferred writes cannot be mistaken for its own rejection.
    pub(super) fn append_relay_event_after_checkpoint_hold(
        &mut self,
        command_id: Option<&str>,
        observation: RelayObservation,
    ) -> Result<u64> {
        self.append_relay_event_inner(command_id, observation, false)
    }

    pub(super) fn append_hook_ack(
        &mut self,
        command_id: Option<&str>,
        observation: RelayObservation,
    ) -> Result<u64> {
        self.prepare_journal_append(command_id, &observation)?;
        self.append_relay_event_inner(command_id, observation, true)
    }

    fn append_relay_event_inner(
        &mut self,
        command_id: Option<&str>,
        observation: RelayObservation,
        hook_ack: bool,
    ) -> Result<u64> {
        if !hook_ack && let Some(lease) = &self.active_hook_lease {
            let keys: std::collections::HashSet<&str> = match &observation {
                RelayObservation::MailboxEventsDelivered { event_keys, .. } => {
                    event_keys.iter().map(String::as_str).collect()
                }
                RelayObservation::CommandQueued {
                    command: RelayCommand::MailboxWake { events },
                    ..
                } => events.iter().map(|event| event.key.as_str()).collect(),
                _ => std::collections::HashSet::new(),
            };
            anyhow::ensure!(
                !lease
                    .events
                    .iter()
                    .any(|event| keys.contains(event.key.as_str())),
                "mailbox events are leased to a tool hook"
            );
            anyhow::ensure!(
                !(lease.steering.is_some()
                    && matches!(
                        &observation,
                        RelayObservation::MailboxEventsDelivered {
                            steering: Some(_),
                            ..
                        }
                    )),
                "steering is leased to a tool hook"
            );
        }
        validate_relay_digest(&self.snapshot.latest_digest, "relay latest digest")?;
        let ordinal = self
            .snapshot
            .latest_ordinal
            .checked_add(1)
            .ok_or_else(|| anyhow!("relay event ordinal exhausted"))?;
        // Clamp before digesting so the recorded digest covers what was
        // actually written, and so recording an observation cannot fail on
        // size alone.
        let observation = clamp_observation(
            observation,
            RELAY_EVENT_BYTE_BUDGET - RELAY_EVENT_ENVELOPE_RESERVE,
        )?;
        // v2: self-describing records carry no chain link, so a corrupt record
        // can never invalidate the events after it. The frontier is still
        // tracked by `latest_digest` for cursor validation; it just is not
        // folded into the next record's digest.
        let event = RelayEvent {
            format: RELAY_EVENT_FORMAT_V2,
            ordinal,
            previous_digest: String::new(),
            digest: String::new(),
            recorded_at_ms: epoch_millis(),
            command_id: command_id.map(str::to_owned),
            observation,
        };
        let event = RelayEvent {
            digest: relay_event_digest(&event)?,
            ..event
        };
        let encoded = serde_json::to_vec(&event).context("serialize relay event")?;
        ensure_byte_budget(encoded.len(), RELAY_EVENT_BYTE_BUDGET, "relay event")?;
        let frontier_only = matches!(
            &event.observation,
            RelayObservation::PermissionAutoApproved { .. }
                | RelayObservation::SessionFault { .. }
                | RelayObservation::Warning { .. }
                | RelayObservation::UserShellOutput { .. }
                | RelayObservation::TerminalOutput { .. }
                | RelayObservation::Notice { .. }
                | RelayObservation::NativeAgent {
                    event: mj_core::native_agent::NativeAgentEvent::Update { .. }
                }
        ) || matches!(&event.observation, RelayObservation::SessionUpdate { update } if !session_update_changes_state(update));
        let next_snapshot = if frontier_only {
            debug_assert!(!hook_ack);
            #[cfg(test)]
            if self.stage_snapshot_every_append {
                let start = std::time::Instant::now();
                ensure_serialized_budget(
                    &self.snapshot.operational_state(),
                    RELAY_STATE_BYTE_BUDGET,
                    "relay operational state",
                )?;
                self.timing.budget_serialize_us += start.elapsed().as_micros();
            }
            let previous_ordinal = self.snapshot.latest_ordinal;
            let previous_digest = self.snapshot.latest_digest.clone();
            self.snapshot
                .advance_frontier(event.ordinal, event.digest.clone());
            let start = std::time::Instant::now();
            self.commit_frontier_image(&event)?;
            self.timing.journal_sync_us += start.elapsed().as_micros();
            self.timing.journal_appends += 1;
            if let Err(error) =
                mj_core::test_hooks::reach_test_hook("journal_append_before_snapshot_publication")
            {
                self.snapshot
                    .advance_frontier(previous_ordinal, previous_digest);
                return Err(error);
            }
            None
        } else {
            let start = std::time::Instant::now();
            let mut next_snapshot = self.snapshot.clone();
            apply_live_observation(&mut next_snapshot, &event)?;
            next_snapshot.advance_frontier(event.ordinal, event.digest.clone());
            self.timing.stage_clone_us += start.elapsed().as_micros();
            let start = std::time::Instant::now();
            ensure_serialized_budget(
                &next_snapshot.operational_state(),
                RELAY_STATE_BYTE_BUDGET,
                "relay operational state",
            )?;
            self.timing.budget_serialize_us += start.elapsed().as_micros();
            let start = std::time::Instant::now();
            self.commit_image(&mut next_snapshot, std::slice::from_ref(&event))?;
            self.timing.journal_sync_us += start.elapsed().as_micros();
            self.timing.journal_appends += 1;
            if matches!(&event.observation, RelayObservation::SessionUpdate { update } if matches!(update.as_ref(), SessionUpdate::AgentMessageChunk(_)))
            {
                self.timing.agent_message_chunk_appends += 1;
            }
            mj_core::test_hooks::reach_test_hook("journal_append_before_snapshot_publication")?;
            Some(next_snapshot)
        };

        // A delivered steer terminalizes its queued prompt. Capture the summary
        // before publishing the snapshot that drops terminal execution bodies.
        let mut summary_prompt = None;
        if let Some(command_id) =
            mj_transcript::turn_context::delivered_prompt_command_id(&event.observation)
            && let Some(dispatch) = self.snapshot.dispatches.get(command_id)
            && let Some(prompt) = dispatch.command.prompt_blocks()
        {
            let prompt_text = prompt
                .iter()
                .filter_map(|block| match block {
                    agent_client_protocol::v1::schema::ContentBlock::Text(text) => {
                        Some(text.text.as_str())
                    }
                    _ => None,
                })
                .collect::<Vec<_>>()
                .join("\n");
            summary_prompt = Some(prompt_text);
        }
        let previous_native_session_id = self.snapshot.native_session_id.clone();
        let previous_assessment = self.snapshot.assessment.clone();
        if let Some(next_snapshot) = next_snapshot {
            self.retire_tools_at_boundary(&next_snapshot, &event.observation);
            self.snapshot = next_snapshot;
        }
        if hook_ack {
            self.active_hook_lease = None;
        }
        // The running turn's report span and last message follow the applied
        // event, so a completion transition can decide reportability in this
        // same lock.
        self.observe_local_turn(&event);
        // A journaled event moves the frontier, which ends every cut.
        self.checkpoint_mailbox_text = None;
        if let RelayObservation::SessionUpdate { update } = &event.observation {
            self.observe_committed_tools(update, event.recorded_at_ms);
        }
        if self.snapshot.native_session_id != previous_native_session_id {
            self.forget_antigravity_state();
        }
        if matches!(&event.observation, RelayObservation::CommandStarted { command_id, .. }
            if self.snapshot.active_prompt.as_ref().is_some_and(|prompt| &prompt.command_id == command_id))
        {
            self.antigravity_prompt_started();
        }
        if self.classifies_turns() && self.snapshot.assessment != previous_assessment {
            self.publish_assessment_diagnostic();
        }
        if matches!(
            event.observation,
            RelayObservation::HarnessTurnStarted { .. }
        ) && self.snapshot.autonomous_harness_turn().is_some()
        {
            self.turn_context.observe_autonomous_turn_start();
        }
        self.turn_context
            .observe_relay(&event.observation, summary_prompt.as_deref());
        let authorization_changed = match &event.observation {
            RelayObservation::CommandStarted { .. }
            | RelayObservation::ElicitationResolved { reply: Some(_), .. }
            | RelayObservation::ElicitationResolved {
                answers: Some(_), ..
            } => true,
            RelayObservation::CommandQueued { command, .. } => {
                matches!(command, RelayCommand::SeedAssessmentContext { .. })
            }
            RelayObservation::CommandCompleted { outcome, .. } => matches!(
                outcome,
                RelayCommandOutcome::Steered { .. }
                    | RelayCommandOutcome::Prompt { .. }
                    | RelayCommandOutcome::ContextCleared { .. }
            ),
            RelayObservation::SessionUpdate { update } => matches!(
                update.as_ref(),
                agent_client_protocol::v1::schema::SessionUpdate::AgentMessageChunk(_)
            ),
            RelayObservation::HarnessTurnSettled {
                prompt_in_flight: false,
                ..
            } => true,
            _ => false,
        };
        if matches!(
            &event.observation,
            RelayObservation::CommandStarted { .. }
                | RelayObservation::MailboxEventsDelivered { .. }
                | RelayObservation::CommandCompleted {
                    outcome: RelayCommandOutcome::Steered { .. }
                        | RelayCommandOutcome::ContextCleared { .. },
                    ..
                }
        ) {
            self.turn_context
                .set_delegated_parent_instructions(&self.snapshot);
        }
        if authorization_changed {
            self.turn_context
                .set_authorization_context(self.snapshot.authorization_context());
        }
        match &event.observation {
            RelayObservation::ElicitationResolved { .. } => self
                .turn_context
                .sync_trusted_user_inputs(self.snapshot.trusted_user_inputs()),
            RelayObservation::GuardianReviewed { .. } => self
                .turn_context
                .sync_prior_guardian_reviews(self.snapshot.prior_guardian_reviews()),
            RelayObservation::CommandCompleted {
                outcome: RelayCommandOutcome::ContextCleared { .. },
                ..
            } => {
                self.active_hook_lease = None;
                self.turn_context.clear_prior_guardian_reviews();
                self.turn_context.set_trusted_user_inputs(Vec::new());
            }
            _ => {}
        }
        if matches!(
            event.observation,
            RelayObservation::HarnessTurnStarted { .. }
                | RelayObservation::SessionRestarted
                | RelayObservation::AgentInitialized { .. }
        ) || matches!(
            self.snapshot.execution,
            mj_core::relay::RelayExecutionState::Closing
                | mj_core::relay::RelayExecutionState::Closed
        ) {
            self.turn_context.invalidate();
        }
        let idle_changed = self.refresh_idle_clock(event.recorded_at_ms);
        self.push_hot_event(event);
        if idle_changed {
            self.persist_snapshot()?;
        }
        self.settle_local_quota()?;
        self.suppress_child_assessment()?;
        self.service_live_baselines();
        Ok(ordinal)
    }

    fn retire_tools_at_boundary(&mut self, next: &RelaySnapshot, observation: &RelayObservation) {
        if matches!(
            observation,
            RelayObservation::SessionRestarted
                | RelayObservation::Closing
                | RelayObservation::Closed
                | RelayObservation::CommandCompleted {
                    outcome: RelayCommandOutcome::Closed,
                    ..
                }
        ) {
            self.forget_harness_processes();
            return;
        }
        if let Some(prompt) = &self.snapshot.active_prompt
            && next
                .active_prompt
                .as_ref()
                .is_none_or(|active| active.command_id != prompt.command_id)
        {
            let owner = ForegroundOwner::Prompt(prompt.command_id.clone());
            if next.goal.running() && next.execution == mj_core::relay::RelayExecutionState::Running
            {
                let continuing_owner = next.harness_turn.map_or(ForegroundOwner::Unowned, |turn| {
                    ForegroundOwner::HarnessTurn(turn.first_ordinal)
                });
                self.foreground_tools
                    .transfer_owner(&owner, continuing_owner);
            } else {
                self.foreground_tools.retire_owner(&owner);
            }
        }
        let previous_turn = self.snapshot.harness_turn;
        let next_turn = next.harness_turn;
        if previous_turn != next_turn {
            if let Some(turn) = previous_turn {
                self.foreground_tools
                    .retire_owner(&ForegroundOwner::HarnessTurn(turn.first_ordinal));
            }
            if let Some(turn) = next_turn
                && next.active_prompt.is_none()
            {
                self.foreground_tools.transfer_owner(
                    &ForegroundOwner::Unowned,
                    ForegroundOwner::HarnessTurn(turn.first_ordinal),
                );
            }
        }
        let markerless_goal_ended = self.snapshot.goal.running()
            && !next.goal.running()
            && next.active_prompt.is_none()
            && next_turn.is_none();
        if markerless_goal_ended
            || matches!(
                observation,
                RelayObservation::CommandCompleted {
                    outcome: RelayCommandOutcome::ContextCleared { .. },
                    ..
                }
            )
        {
            // No remaining turn can retire markerless calls after this boundary.
            self.foreground_tools
                .retire_owner(&ForegroundOwner::Unowned);
        }
    }

    fn observe_committed_tools(&mut self, update: &SessionUpdate, recorded_at_ms: i64) {
        if matches!(
            update,
            SessionUpdate::ToolCall(_) | SessionUpdate::ToolCallUpdate(_)
        ) && !matches!(
            self.snapshot.execution,
            mj_core::relay::RelayExecutionState::Closing
                | mj_core::relay::RelayExecutionState::Closed
        ) {
            let terminal = match update {
                SessionUpdate::ToolCall(call)
                    if crate::acp::is_fallback_terminal_tool_call(call) =>
                {
                    call.content.iter().find_map(|content| match content {
                        ToolCallContent::Terminal(terminal) => {
                            Some(terminal.terminal_id.to_string())
                        }
                        _ => None,
                    })
                }
                _ => None,
            };
            let owner = if let Some(terminal) = terminal {
                ForegroundOwner::HostedTerminal(terminal)
            } else if let Some(prompt) = &self.snapshot.active_prompt {
                ForegroundOwner::Prompt(prompt.command_id.clone())
            } else if let Some(turn) = self.snapshot.harness_turn {
                ForegroundOwner::HarnessTurn(turn.first_ordinal)
            } else {
                ForegroundOwner::Unowned
            };
            self.foreground_tools.observe_for_owner(
                update,
                self.step_clock.started_at_ms().unwrap_or(recorded_at_ms),
                owner,
            );
        }
        if self.background_work == super::BackgroundWorkPolicy::KimiTasks {
            self.track_agent_terminal_tool_call(update);
            self.track_kimi_background_agent(update);
        }
    }

    fn prune_for_commit(working: &mut RelaySnapshot, through: Option<u64>) -> Vec<String> {
        let ids = through.map_or_else(Vec::new, |through| {
            Self::prunable_command_ids(working, through)
        });
        for command_id in &ids {
            working.handled_commands.remove(command_id);
            working.dispatches.remove(command_id);
        }
        ids
    }

    fn finish_image_commit(
        &mut self,
        result: std::result::Result<u64, db::RelayCommitError>,
        through: Option<u64>,
        acknowledged_through: u64,
        acknowledged_digest: String,
        restore_on_fatal: bool,
    ) -> Result<()> {
        match result {
            Ok(_) => {
                self.durable_acknowledged_through = acknowledged_through;
                self.acknowledgement_gc_pending = false;
                if let Some(through) = through {
                    self.hot_events.retain(|event| event.ordinal > through);
                }
                Ok(())
            }
            Err(error) => {
                if matches!(error, db::RelayCommitError::WriteRolledBack(_)) || restore_on_fatal {
                    self.snapshot = (*self.db.committed_snapshot()).clone();
                    if acknowledged_through > self.snapshot.acknowledged_through {
                        self.snapshot.acknowledged_through = acknowledged_through;
                        self.snapshot.acknowledged_digest = acknowledged_digest;
                    }
                }
                match error {
                    db::RelayCommitError::WriteRolledBack(error) => Err(error),
                    db::RelayCommitError::FsyncFatal(error) => {
                        self.fatal_sync_error = Some(format!("{error:#}"));
                        Err(error)
                    }
                }
            }
        }
    }

    fn commit_image(&mut self, working: &mut RelaySnapshot, events: &[RelayEvent]) -> Result<()> {
        if let Some(failure) = &self.fatal_sync_error {
            bail!("relay writes disabled after sync failure: {failure}");
        }
        let through = (self.acknowledgement_gc_pending
            || working.acknowledged_through > self.durable_acknowledged_through)
            .then(|| working.retained_through());
        Self::prune_for_commit(working, through);
        let result = self.db.commit_batch(working, events, through);
        self.finish_image_commit(
            result,
            through,
            self.snapshot.acknowledged_through,
            self.snapshot.acknowledged_digest.clone(),
            false,
        )?;
        self.durable_acknowledged_through = working.acknowledged_through;
        Ok(())
    }

    fn commit_frontier_image(&mut self, event: &RelayEvent) -> Result<()> {
        if let Some(failure) = &self.fatal_sync_error {
            bail!("relay writes disabled after sync failure: {failure}");
        }
        let through = (self.acknowledgement_gc_pending
            || self.snapshot.acknowledged_through > self.durable_acknowledged_through)
            .then(|| self.snapshot.retained_through());
        let pruned = Self::prune_for_commit(&mut self.snapshot, through);
        let acknowledged_through = self.snapshot.acknowledged_through;
        let acknowledged_digest = self.snapshot.acknowledged_digest.clone();
        let result = self
            .db
            .commit_frontier_event(&self.snapshot, event, &pruned, through);
        self.finish_image_commit(
            result,
            through,
            acknowledged_through,
            acknowledged_digest,
            true,
        )
    }

    pub(crate) fn persist_snapshot(&mut self) -> Result<()> {
        let next = self.snapshot.clone();
        self.commit_snapshot(next)
    }

    pub(crate) fn commit_snapshot(&mut self, mut next_snapshot: RelaySnapshot) -> Result<()> {
        let cut_changed = self.snapshot.checkpoint_ready_through.is_some()
            && (self
                .snapshot
                .pending_prompt_context
                .as_ref()
                .map(|c| &c.text)
                != next_snapshot
                    .pending_prompt_context
                    .as_ref()
                    .map(|c| &c.text)
                || self.snapshot.native_use_evidence != next_snapshot.native_use_evidence);
        let start = std::time::Instant::now();
        let result = self.commit_image(&mut next_snapshot, &[]);
        self.timing.snapshot_persist_us += start.elapsed().as_micros();
        result?;
        self.timing.snapshot_persists += 1;
        self.snapshot = next_snapshot;
        self.checkpoint_mailbox_text = None;
        if cut_changed {
            self.spoil_checkpoint_cut()?;
        }
        Ok(())
    }

    fn push_hot_event(&mut self, event: RelayEvent) {
        if self.hot_events.len() == RELAY_HOT_EVENT_CAPACITY {
            self.hot_events.pop_front();
        }
        self.hot_events.push_back(event);
    }

    pub(super) fn finish_acknowledgement_gc(&mut self) -> Result<()> {
        if self.acknowledgement_gc_pending {
            self.acknowledgement_gc_pending = false;
            if let Err(error) = self.garbage_collect_relay_history() {
                self.acknowledgement_gc_pending = true;
                return Err(error);
            }
        }
        Ok(())
    }

    pub(crate) fn garbage_collect_relay_history(&mut self) -> Result<()> {
        if !Self::prunable_command_ids(&self.snapshot, self.snapshot.retained_through()).is_empty()
        {
            self.acknowledgement_gc_pending = true;
        }
        if self.acknowledgement_gc_pending || *self.db.committed_snapshot() != self.snapshot {
            self.persist_snapshot()?;
        }
        Ok(())
    }

    /// Ledger entries whose command is terminal at or below `through`, except
    /// for the newest `RETAINED_TERMINAL_COMMANDS` and owner-pinned receipts.
    ///
    /// Their events are no longer retained, but a controller that lost the
    /// reply to a submit may still retry it with the same command id after
    /// acknowledging past its completion. Keeping a bounded tail of terminal
    /// ids lets that retry be answered with the original acceptance instead
    /// of running the command twice.
    fn prunable_command_ids(snapshot: &RelaySnapshot, through: u64) -> Vec<String> {
        // Protect legacy receipts in place until the daemon attributes them;
        // copying their IDs could overflow an already full persisted snapshot.
        if snapshot.legacy_command_retention {
            return Vec::new();
        }
        let pinned: std::collections::BTreeSet<&String> =
            snapshot.command_retention.values().flatten().collect();
        let mut terminal: Vec<(u64, &String)> = snapshot
            .handled_commands
            .iter()
            .filter_map(|(command_id, handled)| {
                if pinned.contains(command_id) {
                    return None;
                }
                handled
                    .terminal_ordinal
                    .filter(|terminal| *terminal <= through)
                    .map(|terminal| (terminal, command_id))
            })
            .collect();
        terminal.sort_unstable_by(|a, b| b.0.cmp(&a.0).then_with(|| b.1.cmp(a.1)));
        terminal
            .into_iter()
            .skip(RETAINED_TERMINAL_COMMANDS)
            // Work tracking and login recovery still own the latest turn's
            // receipt even when controls have pushed it beyond the retry tail.
            .filter(|(_, command_id)| {
                snapshot
                    .turn_completion
                    .as_ref()
                    .is_none_or(|turn| &turn.command_id != *command_id)
                    // Startup still consumes these receipts after /clear resets
                    // native-use evidence; selector failures are consumed too.
                    && !snapshot.initial_command_ids.contains(*command_id)
            })
            .map(|(_, command_id)| command_id.clone())
            .collect()
    }

    pub(crate) fn recover_nonterminal_commands(&mut self) -> Result<()> {
        let mut relay_local: Vec<(u64, String)> = self
            .snapshot
            .dispatches
            .iter()
            .filter(|(id, dispatch)| {
                (dispatch.command.is_relay_local() || self.is_relay_local_interrupt(id))
                    && !matches!(
                        dispatch.state,
                        RelayDispatchState::Completed
                            | RelayDispatchState::Rejected
                            | RelayDispatchState::Interrupted
                    )
            })
            .filter_map(|(command_id, _)| {
                self.snapshot
                    .handled_commands
                    .get(command_id)
                    .map(|handled| (handled.accepted_ordinal, command_id.clone()))
            })
            .collect();
        relay_local.sort();
        for (_, command_id) in relay_local {
            self.finish_relay_local_command(&command_id)?;
        }

        // Checkpoint barriers are controller-owned coordination commands. A
        // restarted relay has no owner that can complete them, regardless of
        // whether they were merely accepted, started, or already ready.
        let mut ownerless_barriers: Vec<(u64, String)> = self
            .snapshot
            .dispatches
            .iter()
            .filter(|(_, dispatch)| {
                matches!(dispatch.command, RelayCommand::BeginCheckpoint { .. })
                    && !matches!(
                        dispatch.state,
                        RelayDispatchState::Completed
                            | RelayDispatchState::Rejected
                            | RelayDispatchState::Interrupted
                    )
            })
            .filter_map(|(command_id, _)| {
                self.snapshot
                    .handled_commands
                    .get(command_id)
                    .map(|handled| (handled.accepted_ordinal, command_id.clone()))
            })
            .collect();
        ownerless_barriers.sort();
        for (_, command_id) in ownerless_barriers {
            // The transcript does not show this; the log and the journal do.
            tracing::info!(
                %command_id,
                "relay restarted without the controller that owned the checkpoint barrier"
            );
            self.record_command_interrupted(
                &command_id,
                mj_core::event_outcome::OutcomeReason::OwnerLostOnRestart,
                "relay restarted without the controller that owned the checkpoint barrier",
            )?;
        }

        let mut in_flight: Vec<(u64, String)> = self
            .snapshot
            .dispatches
            .iter()
            .filter(|(_, dispatch)| dispatch.state == RelayDispatchState::InFlight)
            .filter_map(|(command_id, _)| {
                self.snapshot
                    .handled_commands
                    .get(command_id)
                    .map(|handled| (handled.accepted_ordinal, command_id.clone()))
            })
            .collect();
        in_flight.sort();
        let mut restored_close = false;
        for (_, command_id) in in_flight {
            if matches!(
                self.snapshot.dispatches[&command_id].command,
                RelayCommand::Close { .. }
            ) {
                // Closing an already-closed session is idempotent. Preserve
                // the durable close intent across a relay process restart.
                self.snapshot
                    .dispatches
                    .get_mut(&command_id)
                    .expect("in-flight close disappeared")
                    .state = RelayDispatchState::Pending;
                restored_close = true;
                continue;
            }
            if let RelayCommand::RunUserShell { command } =
                self.snapshot.dispatches[&command_id].command.clone()
            {
                self.record_command_completed(
                    &command_id,
                    RelayCommandOutcome::UserShell {
                        result: crate::relay::UserShellResult {
                            command,
                            stdout: String::new(),
                            stderr: String::new(),
                            stdout_truncated: false,
                            stderr_truncated: false,
                            exit_code: None,
                            signal: None,
                            duration_ms: 0,
                            status: crate::relay::UserShellStatus::Interrupted,
                            error: Some(
                                "worker restarted while the shell command was running; it was not replayed"
                                    .to_owned(),
                            ),
                        },
                    },
                )?;
                continue;
            }
            // Applying this interruption records that an in-flight prompt may
            // have reached ACP before the runtime's use notification was
            // persisted (see the interrupted-command transition).
            self.record_command_interrupted(
                &command_id,
                mj_core::event_outcome::OutcomeReason::WorkerRestarted,
                "worker restarted while the ACP command was in flight; it was not replayed",
            )?;
        }
        if restored_close {
            self.persist_snapshot()?;
        }
        Ok(())
    }
}

#[cfg(test)]
#[path = "journal_chaos.rs"]
mod chaos;

#[cfg(test)]
mod tests;

fn apply_live_observation(snapshot: &mut RelaySnapshot, event: &RelayEvent) -> Result<()> {
    match &event.observation {
        RelayObservation::ManagedSubagentConfigured { managed } => {
            snapshot.apply_managed_subagent_configured(*managed)
        }
        RelayObservation::WorkLivenessChanged { liveness } => {
            snapshot.apply_work_liveness_changed(liveness.clone())
        }
        RelayObservation::QuestionTargetUpdated {
            question,
            question_message,
        } => snapshot.apply_question_target_updated(
            question.completed_ordinal,
            question_message,
            event.ordinal,
        ),
        RelayObservation::QuestionLocatorFinished {
            completed_ordinal,
            question_message,
        } => snapshot.apply_question_locator_finished(
            *completed_ordinal,
            question_message.as_deref(),
            event.ordinal,
        ),
        RelayObservation::HandbackCheckStarted { assignment_id } => {
            snapshot.apply_handback_check_started(assignment_id)
        }
        RelayObservation::TurnAssessmentUpdated { assessment } => snapshot
            .apply_turn_assessment_updated(assessment, event.ordinal, event.recorded_at_ms)?,
        RelayObservation::SteeringUnconfirmed {
            command_id,
            message,
        } => snapshot.apply_steering_unconfirmed(command_id, message)?,
        RelayObservation::AgentInitialized {
            capabilities,
            agent_info,
            runtime,
            ..
        } => snapshot.apply_agent_initialized(
            capabilities,
            agent_info.as_ref(),
            runtime.as_ref(),
            event.ordinal,
            event.recorded_at_ms,
        ),
        RelayObservation::SessionOpened {
            native_session_id,
            native_continuity_lost,
            resumed,
            replaced_unused_native_session_id,
        } => snapshot.apply_session_opened(
            native_session_id,
            *native_continuity_lost,
            *resumed,
            replaced_unused_native_session_id.as_deref(),
            event.ordinal,
        ),
        RelayObservation::SessionConfigured { config_options } => {
            snapshot.apply_session_configured(config_options)
        }
        RelayObservation::SessionModesConfigured { modes } => {
            snapshot.apply_session_modes_configured(modes.as_ref())
        }
        RelayObservation::CommandQueued {
            command_id,
            command,
            created_at_ms,
            insert_at_front,
        } => snapshot.apply_command_queued(
            command_id,
            command,
            *created_at_ms,
            *insert_at_front,
            event.ordinal,
            event.recorded_at_ms,
        )?,
        RelayObservation::CommandStarted {
            command_id,
            started_at_ms,
        } => snapshot.apply_command_started(command_id, *started_at_ms)?,
        RelayObservation::CommandCompleted {
            command_id,
            outcome,
            command: observed_kind,
            barrier_command_id: observed_barrier,
        } => snapshot.apply_command_completed(
            command_id,
            *observed_kind,
            observed_barrier.as_deref(),
            outcome,
            event.ordinal,
            event.recorded_at_ms,
        )?,
        RelayObservation::RetryAssessmentStarted {
            command_id,
            evidence,
        } => snapshot.apply_retry_assessment_started(command_id, evidence, event.ordinal)?,
        RelayObservation::RetryAssessmentResolved {
            command_id,
            assessment_ordinal,
            retryable,
        } => snapshot.apply_retry_assessment_resolved(
            command_id,
            *assessment_ordinal,
            *retryable,
            event.ordinal,
            event.recorded_at_ms,
        ),
        RelayObservation::CommandRejected {
            command_id,
            command,
            message,
            ..
        } => snapshot.apply_command_rejected(command_id, *command, message, event.ordinal)?,
        RelayObservation::CommandInterrupted {
            command_id,
            command,
            message,
            reason,
            continuation_id,
        } => snapshot.apply_command_interrupted(
            command_id,
            *command,
            message,
            *reason,
            continuation_id.as_deref(),
            event.ordinal,
            event.recorded_at_ms,
        )?,
        RelayObservation::ConfigurationUpdated { key, value } => {
            snapshot.apply_configuration_updated(key, value)
        }
        RelayObservation::CheckpointReady {
            command_id,
            through,
        } => snapshot.apply_checkpoint_ready(command_id, *through, event.ordinal, &event.digest)?,
        RelayObservation::HarnessTurnStarted { started_at_ms } => {
            snapshot.apply_harness_turn_started(*started_at_ms, event.ordinal)
        }
        RelayObservation::HarnessTurnSettled {
            prompt_in_flight,
            autonomous,
            ..
        } => snapshot.apply_harness_turn_settled(
            *prompt_in_flight,
            autonomous.as_ref(),
            event.ordinal,
            event.recorded_at_ms,
        ),
        RelayObservation::SessionRestarted => snapshot.apply_session_restarted(),
        RelayObservation::Closing => snapshot.apply_closing(),
        RelayObservation::Closed => snapshot.apply_closed(),
        RelayObservation::SessionUpdate { update } => {
            snapshot.apply_session_update(update, event.ordinal)?;
        }
        RelayObservation::NativeAgent { event } => {
            snapshot.apply_native_agent_event(event);
        }
        RelayObservation::GuardianReviewed { review } => snapshot.apply_guardian_reviewed(review),
        RelayObservation::PermissionAutoApproved { .. }
        | RelayObservation::SessionFault { .. }
        | RelayObservation::Warning { .. }
        | RelayObservation::UserShellOutput { .. }
        | RelayObservation::TerminalOutput { .. }
        | RelayObservation::Notice { .. } => {}
        RelayObservation::ElicitationRequested { request } => {
            snapshot.apply_elicitation_requested(request)
        }
        RelayObservation::ElicitationResolved {
            elicitation_id,
            action,
            reply,
            answers,
            permission_decision,
        } => snapshot.apply_elicitation_resolved(
            elicitation_id,
            action,
            reply.as_deref(),
            answers.as_deref(),
            *permission_decision,
            event.ordinal,
        ),
        RelayObservation::ElicitationsCleared => snapshot.apply_elicitations_cleared(),
        RelayObservation::MailboxHookLeaseCreated { lease } => {
            snapshot.apply_mailbox_hook_lease_created(lease)?
        }
        RelayObservation::MailboxHookLeaseReturned { lease_id, .. } => {
            snapshot.apply_mailbox_hook_lease_returned(lease_id)?
        }
        RelayObservation::MailboxEventsDelivered {
            event_keys,
            path,
            prompt_command_id,
            hook_event,
            events,
            lease_id,
            steering,
        } => snapshot.apply_mailbox_events_delivered(
            event_keys,
            path,
            prompt_command_id.as_deref(),
            hook_event.as_deref(),
            events,
            lease_id.as_deref(),
            steering.as_ref(),
            event.ordinal,
        )?,
    }
    Ok(())
}
