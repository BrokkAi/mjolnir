//! Durable storage for the relay: the on-disk journal of sealed and active
//! segments, snapshot persistence, restart recovery, and the parts of
//! `DurableRelay` that make an event or a snapshot durable before it is
//! acknowledged to a caller.

/// Terminal command ids kept past journal acknowledgement so a retried
/// submit with a known id is answered from the ledger instead of re-run.
pub(crate) const RETAINED_TERMINAL_COMMANDS: usize = mj_core::relay::RELAY_RETRY_ID_RETENTION;

use std::collections::VecDeque;
use std::fs::{self, File, OpenOptions};
use std::io::{BufRead, Seek, SeekFrom, Write};
use std::ops::ControlFlow;
use std::path::{Path, PathBuf};

use agent_client_protocol::v1::schema::{SessionUpdate, ToolCallContent};
use anyhow::{Context, Result, anyhow, bail};
use flate2::Compression;
use flate2::read::GzDecoder;
use flate2::write::GzEncoder;

use mj_core::activity::ForegroundOwner;
use mj_core::clock::epoch_millis;

use super::snapshot::{
    RELAY_EVENT_FORMAT_V2, RelayCommand, RelayCommandOutcome, RelayDispatchState, RelayEvent,
    RelayObservation, RelaySnapshot, apply_relay_event, clamp_observation, ensure_byte_budget,
    ensure_serialized_budget, observation_changes_state, relay_event_digest, validate_relay_event,
    validate_relay_event_self,
};
use super::{
    DurableRelay, RELAY_ACTIVE_SEGMENT, RELAY_EVENT_BYTE_BUDGET, RELAY_EVENT_ENVELOPE_RESERVE,
    RELAY_HOT_EVENT_CAPACITY, RELAY_JOURNAL_DIR, RELAY_SEGMENT_BYTE_LIMIT,
    RELAY_SNAPSHOT_LAG_BYTE_LIMIT, RELAY_STATE_BYTE_BUDGET, RELAY_STATE_FILE, RestoredRelaySeed,
    restored_relay_seed_path,
};

fn nonempty_journal_file(path: &Path) -> Result<bool> {
    match fs::metadata(path) {
        Ok(metadata) => Ok(metadata.len() > 0),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(false),
        Err(error) => Err(error).with_context(|| format!("inspect {}", path.display())),
    }
}

/// Journal segments hold the full session transcript; create them owner-only
/// the way credentials and checkpoint archives are created.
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
    pub(crate) path: PathBuf,
    /// Physical first ordinal in `path`; it may precede `after_ordinal` when a
    /// crash left an overlapping active/sealed copy.
    pub(crate) file_first_ordinal: u64,
    /// Present when this process has read the segment. Sealed segment names
    /// carry their ordinal range, so startup does not need to decompress old
    /// transcript history merely to discover its layout.
    pub(crate) file_first_previous_digest: Option<String>,
    pub(crate) file_last_ordinal: u64,
    pub(crate) file_last_digest: Option<String>,
    /// This canonical span contributes only ordinals greater than this value.
    pub(crate) after_ordinal: u64,
}

/// The digest before a span, as cached by its first record. A v1 record
/// carries it in `previous_digest`; a v2 record carries none, so the boundary
/// digest must be read from the event itself when it is needed.
pub(crate) fn span_previous_digest(first: &RelayEvent) -> Option<String> {
    (!first.previous_digest.is_empty()).then(|| first.previous_digest.clone())
}

/// Persist the snapshot without ever recreating the worker root. Session
/// teardown deletes that directory while this daemon may still be alive, and a
/// recreated root holding only a snapshot cannot be reopened: its frontier
/// would run ahead of a journal that no longer exists.
pub(crate) fn persist_relay_snapshot(root: &Path, snapshot: &RelaySnapshot) -> Result<()> {
    let body = serde_json::to_vec(snapshot)?;
    mj_core::config::atomic_write_existing(&root.join(RELAY_STATE_FILE), &body)
}

pub(crate) fn open_relay_journal(
    journal: &Path,
    retained_through: u64,
    retained_digest: &str,
    snapshot_ordinal: u64,
    snapshot: &mut RelaySnapshot,
) -> Result<(Vec<RelayJournalSpan>, VecDeque<RelayEvent>)> {
    let mut paths = Vec::new();
    if journal.exists() {
        for entry in fs::read_dir(journal)? {
            let path = entry?.path();
            if path
                .file_name()
                .is_some_and(|name| name == RELAY_ACTIVE_SEGMENT)
                || path.extension().is_some_and(|extension| extension == "gz")
            {
                paths.push(path);
            }
        }
    }
    paths.sort();
    let active = journal.join(RELAY_ACTIVE_SEGMENT);
    let mut files = Vec::new();
    for path in paths {
        let metadata = if path == active {
            inspect_relay_journal_file(&path, true)?
        } else {
            Some(sealed_relay_journal_metadata(&path)?)
        };
        if let Some(metadata) = metadata {
            files.push(metadata);
        }
    }

    let original_frontiers = [
        (
            "snapshot",
            snapshot.latest_ordinal,
            snapshot.latest_digest.clone(),
        ),
        (
            "acknowledgement",
            snapshot.acknowledged_through,
            snapshot.acknowledged_digest.clone(),
        ),
        (
            "recovery floor",
            snapshot.recovery_floor_ordinal,
            snapshot.recovery_floor_digest.clone(),
        ),
    ];
    for (name, ordinal, digest) in &original_frontiers {
        if *ordinal == retained_through && digest != retained_digest {
            bail!("relay {name} digest conflicts with retained frontier");
        }
    }

    let journal_latest = files
        .iter()
        .map(|file| file.file_last_ordinal)
        .max()
        .unwrap_or(retained_through)
        // A crash can leave old sealed files after the durable ACK and the
        // replacement active file were installed. They cannot lower the cut.
        .max(retained_through);
    let mut previous_ordinal = retained_through;
    let mut spans = Vec::new();

    while previous_ordinal < journal_latest {
        let next_ordinal = previous_ordinal
            .checked_add(1)
            .ok_or_else(|| anyhow!("relay event ordinal exhausted"))?;
        let Some(candidate) = files
            .iter()
            .filter(|file| {
                file.file_first_ordinal <= next_ordinal && file.file_last_ordinal > previous_ordinal
            })
            .max_by_key(|file| (file.file_last_ordinal, usize::from(file.path == active)))
            .cloned()
        else {
            bail!("relay journal has a gap after event {previous_ordinal}");
        };
        let contribution_after = previous_ordinal;
        previous_ordinal = candidate.file_last_ordinal;
        spans.push(RelayJournalSpan {
            after_ordinal: contribution_after,
            ..candidate
        });
    }

    if journal_latest < snapshot_ordinal {
        bail!(
            "relay snapshot frontier {} is ahead of retained journal {journal_latest}",
            snapshot_ordinal
        );
    }
    for (name, ordinal, _) in &original_frontiers {
        if *ordinal > retained_through && *ordinal > journal_latest {
            bail!("relay {name} event {ordinal} is not retained");
        }
    }

    // The durable snapshot already contains the current operational state.
    // Only a crash tail newer than that snapshot must be decompressed and
    // applied during startup; retained history is validated when a controller
    // actually requests it. This keeps worker readiness proportional to the
    // bounded snapshot lag instead of the lifetime transcript size.
    let mut hot_events = VecDeque::new();
    let mut recovered_ordinal = snapshot_ordinal;
    let mut recovered_digest = snapshot.latest_digest.clone();
    for span in &spans {
        if span.file_last_ordinal <= recovered_ordinal {
            continue;
        }
        let boundary = recovered_ordinal;
        let mut boundary_verified = span.file_first_ordinal == boundary.saturating_add(1);
        visit_relay_journal_file(&span.path, JournalReadMode::Strict, |event, _| {
            if event.ordinal < boundary {
                return Ok(ControlFlow::Continue(()));
            }
            if event.ordinal == boundary {
                if event.digest != recovered_digest {
                    bail!(
                        "overlapping relay journal {} conflicts at event {}",
                        span.path.display(),
                        event.ordinal
                    );
                }
                boundary_verified = true;
                return Ok(ControlFlow::Continue(()));
            }
            if !boundary_verified {
                bail!(
                    "overlapping relay journal {} does not contain boundary event {}",
                    span.path.display(),
                    boundary
                );
            }
            validate_relay_event(recovered_ordinal, &recovered_digest, &event)
                .context("validate relay journal recovery tail")?;
            // Replay lacks the process-local activity levels that accompanied
            // a state change. Preserve known idle history across warnings, but
            // do not manufacture a transition time after an interrupted save.
            if observation_changes_state(&event.observation)
                || matches!(event.observation, RelayObservation::SessionUpdate { .. })
            {
                snapshot.idle_since_ms = None;
                snapshot.activity_was_idle = None;
            }
            apply_relay_event(snapshot, &event)?;
            recovered_ordinal = event.ordinal;
            recovered_digest = event.digest.clone();
            if hot_events.len() == RELAY_HOT_EVENT_CAPACITY {
                hot_events.pop_front();
            }
            hot_events.push_back(event);
            Ok(ControlFlow::Continue(()))
        })?;
        if recovered_ordinal != span.file_last_ordinal {
            bail!(
                "relay journal {} ended at event {recovered_ordinal}, expected {}",
                span.path.display(),
                span.file_last_ordinal
            );
        }
    }
    if hot_events.len() < RELAY_HOT_EVENT_CAPACITY {
        let mut recent = VecDeque::new();
        for span in spans.iter().rev() {
            let mut segment_events = Vec::new();
            let mut previous: Option<RelayEvent> = None;
            visit_relay_journal_file(&span.path, JournalReadMode::Strict, |event, _| {
                // Validate each record by its own digest; between consecutive
                // records the v1 chain link is also enforced. The first record
                // read cold has no trusted predecessor, so it is validated on
                // its own digest alone (a v2 record carries no back-reference).
                if let Some(previous) = &previous {
                    validate_relay_event(previous.ordinal, &previous.digest, &event).with_context(
                        || format!("validate relay journal {}", span.path.display()),
                    )?;
                } else {
                    validate_relay_event_self(&event).with_context(|| {
                        format!("validate relay journal {}", span.path.display())
                    })?;
                }
                if event.ordinal > span.after_ordinal && event.ordinal <= snapshot.latest_ordinal {
                    segment_events.push(event.clone());
                }
                previous = Some(event);
                Ok(ControlFlow::Continue(()))
            })?;
            for event in segment_events.into_iter().rev() {
                recent.push_front(event);
                if recent.len() == RELAY_HOT_EVENT_CAPACITY {
                    break;
                }
            }
            if recent.len() == RELAY_HOT_EVENT_CAPACITY {
                break;
            }
        }
        hot_events = recent;
    }
    if snapshot.latest_ordinal > retained_through {
        let Some(latest) = hot_events.back() else {
            bail!(
                "relay journal is missing snapshot frontier event {}",
                snapshot.latest_ordinal
            );
        };
        if latest.ordinal != snapshot.latest_ordinal || latest.digest != snapshot.latest_digest {
            bail!(
                "relay snapshot digest conflicts with journal event {}",
                snapshot.latest_ordinal
            );
        }
    }

    // An active copy left behind by a crash may be fully covered by a sealed
    // span. Keep it as a zero-width canonical span when it reaches the current
    // frontier so future appends remain contiguous. Preserve a stale shorter
    // copy under an ignored name before replacing it: sealed filenames are
    // enough to assemble history lazily, but are not proof that deleting the
    // overlapping active data would be safe.
    if let Some(active_file) = files.iter().find(|file| file.path == active)
        && !spans.iter().any(|span| span.path == active)
    {
        if active_file.file_last_ordinal == previous_ordinal {
            spans.push(RelayJournalSpan {
                after_ordinal: previous_ordinal,
                ..active_file.clone()
            });
        } else if active_file.file_last_ordinal < previous_ordinal {
            archive_stale_active_relay_journal(journal, &active, active_file)?;
        }
    }
    Ok((spans, hot_events))
}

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
        path: path.to_owned(),
        file_first_ordinal: first.ordinal,
        file_first_previous_digest: span_previous_digest(&first),
        file_last_ordinal: last.ordinal,
        file_last_digest: Some(last.digest),
        after_ordinal: 0,
    }))
}

fn sealed_relay_journal_metadata(path: &Path) -> Result<RelayJournalSpan> {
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
        path: path.to_owned(),
        file_first_ordinal: first,
        file_first_previous_digest: None,
        file_last_ordinal: last,
        file_last_digest: None,
        after_ordinal: 0,
    })
}

#[cfg(test)]
thread_local! {
    /// Per-thread override of the seal threshold so tests build multi-segment
    /// journals from a handful of small records instead of megabytes.
    static SEAL_BYTE_LIMIT_OVERRIDE: std::cell::Cell<Option<u64>> =
        const { std::cell::Cell::new(None) };
}

/// Set (or clear) the active-segment seal threshold for the current test thread.
#[cfg(test)]
pub(crate) fn set_seal_byte_limit_override(limit: Option<u64>) {
    SEAL_BYTE_LIMIT_OVERRIDE.with(|cell| cell.set(limit));
}

fn relay_segment_byte_limit() -> u64 {
    #[cfg(test)]
    if let Some(limit) = SEAL_BYTE_LIMIT_OVERRIDE.with(std::cell::Cell::get) {
        return limit;
    }
    RELAY_SEGMENT_BYTE_LIMIT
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

fn archive_stale_active_relay_journal(
    journal: &Path,
    active: &Path,
    metadata: &RelayJournalSpan,
) -> Result<()> {
    let archived = journal.join(format!(
        "stale-active-{:020}-{:020}.jsonl",
        metadata.file_first_ordinal, metadata.file_last_ordinal
    ));
    if archived.exists() {
        bail!(
            "cannot preserve stale relay journal {} because {} already exists",
            active.display(),
            archived.display()
        );
    }
    fs::rename(active, &archived).with_context(|| {
        format!(
            "preserve stale relay journal {} as {}",
            active.display(),
            archived.display()
        )
    })?;
    sync_directory(journal)?;

    let replacement = journal.join("active.jsonl.new");
    let file = owner_only_create_options()
        .create(true)
        .truncate(true)
        .write(true)
        .open(&replacement)?;
    file.sync_all()?;
    fs::rename(&replacement, active)?;
    sync_directory(journal)
}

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

#[cfg(test)]
#[derive(Clone, Copy)]
pub(super) enum JournalAppendFault {
    PartialWrite { fail_rollback: bool },
    DirectorySync,
}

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
        if let Some(failure) = &self.journal_append_failure {
            bail!("relay journal appends disabled after failed rollback: {failure}");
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
        // The same bytes are measured against the event budget and written to
        // the journal, so the encoding is done once.
        let mut encoded = serde_json::to_vec(&event).context("serialize relay event")?;
        ensure_byte_budget(encoded.len(), RELAY_EVENT_BYTE_BUDGET, "relay event")?;
        encoded.push(b'\n');
        // A transcript observation leaves everything but the frontier alone, so
        // only a state-moving event stages the snapshot and checks its wire
        // projection.
        let stage_snapshot = self.stages_snapshot(&event.observation);
        let staged = if stage_snapshot {
            let start = std::time::Instant::now();
            let mut next_snapshot = self.snapshot.clone();
            apply_relay_event(&mut next_snapshot, &event)?;
            self.timing.stage_clone_us += start.elapsed().as_micros();
            let start = std::time::Instant::now();
            ensure_serialized_budget(
                &next_snapshot.operational_state(),
                RELAY_STATE_BYTE_BUDGET,
                "relay operational state",
            )?;
            self.timing.budget_serialize_us += start.elapsed().as_micros();
            Some(next_snapshot)
        } else {
            None
        };
        self.seal_active_segment_if_needed()?;
        let journal = self.root.join(RELAY_JOURNAL_DIR);
        let path = journal.join(RELAY_ACTIVE_SEGMENT);
        let start = std::time::Instant::now();
        let committed = self.commit_journal_append(&journal, &path, ordinal, &encoded);
        self.timing.journal_sync_us += start.elapsed().as_micros();
        committed?;
        self.timing.journal_appends += 1;
        if matches!(&event.observation, RelayObservation::SessionUpdate { update } if matches!(update.as_ref(), SessionUpdate::AgentMessageChunk(_)))
        {
            self.timing.agent_message_chunk_appends += 1;
        }
        mj_core::test_hooks::reach_test_hook("journal_append_before_snapshot_publication")?;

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
        match staged {
            Some(next_snapshot) => {
                self.retire_tools_at_boundary(&next_snapshot, &event.observation);
                self.snapshot = next_snapshot;
            }
            // Applying is still what moves the frontier, so a misclassified
            // observation cannot silently lose its state change. It cannot
            // fail here either: this event was digested from this exact
            // frontier, which `relay_event_digest` already validated.
            None => apply_relay_event(&mut self.snapshot, &event)?,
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
        self.mark_drain_gate_dirty();
        self.record_journal_append(&path, &event);
        self.push_hot_event(event);
        self.unpersisted_journal_bytes =
            self.unpersisted_journal_bytes.saturating_add(encoded.len());
        // Recovery replays journal events past the snapshot frontier, so a
        // streamed observation does not need its own snapshot write. Persisting
        // on every state move and once per bounded run of transcript bytes
        // keeps that replay short without paying two fsyncs per chunk.
        // Whole-message Jev evidence is reconstructed by journal replay. Its
        // bounded growth is checked above, but streaming still checkpoints at
        // the existing byte cadence rather than rewriting a snapshot per token.
        let evidence_chunk = matches!(&self.hot_events.back().expect("just appended").observation,
            RelayObservation::SessionUpdate { update } if matches!(update.as_ref(), agent_client_protocol::v1::schema::SessionUpdate::AgentMessageChunk(_)));
        if (stage_snapshot && !evidence_chunk)
            || idle_changed
            || self.unpersisted_journal_bytes >= RELAY_SNAPSHOT_LAG_BYTE_LIMIT
        {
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

    fn commit_journal_append(
        &mut self,
        journal: &Path,
        path: &Path,
        ordinal: u64,
        encoded: &[u8],
    ) -> Result<()> {
        let append_context = || format!("append relay event {ordinal} to {}", path.display());
        // The relay is the sole writer. Seek on a writable handle so the same
        // handle can truncate on Windows, where append mode forbids it.
        let mut file = owner_only_create_options()
            .create(true)
            .truncate(false)
            .write(true)
            .open(path)
            .context("open active segment")
            .with_context(append_context)?;
        let original_len = file
            .seek(SeekFrom::End(0))
            .context("seek to active segment end")
            .with_context(append_context)?;
        #[cfg(test)]
        let fault = self.journal_append_fault.take();
        #[cfg(test)]
        let disk_full = || {
            #[cfg(unix)]
            {
                std::io::Error::from_raw_os_error(libc::ENOSPC)
            }
            #[cfg(not(unix))]
            {
                std::io::Error::from(std::io::ErrorKind::StorageFull)
            }
        };
        let commit = (|| -> Result<()> {
            #[cfg(test)]
            if matches!(fault, Some(JournalAppendFault::PartialWrite { .. })) {
                file.write_all(&encoded[..encoded.len() / 2])
                    .context("write record prefix")?;
                return Err(disk_full()).context("write record");
            }
            file.write_all(encoded).context("write record")?;
            file.sync_data().context("sync record")?;
            // An empty segment may be newly created or left by a failed first
            // append. Its first successful append must sync the directory.
            if original_len == 0 {
                #[cfg(test)]
                if matches!(fault, Some(JournalAppendFault::DirectorySync)) {
                    return Err(disk_full()).context("sync journal directory");
                }
                sync_directory(journal)?;
            }
            Ok(())
        })();
        if let Err(error) = commit {
            let rollback = (|| -> Result<()> {
                #[cfg(test)]
                if matches!(
                    fault,
                    Some(JournalAppendFault::PartialWrite {
                        fail_rollback: true
                    })
                ) {
                    return Err(std::io::Error::from(std::io::ErrorKind::PermissionDenied))
                        .context("truncate active segment");
                }
                file.set_len(original_len)
                    .context("truncate active segment")?;
                file.sync_data().context("sync truncated segment")?;
                Ok(())
            })();
            let mut error = error.context(append_context());
            if let Err(rollback_error) = rollback {
                error = error.context(format!(
                    "rollback failed at length {original_len}: {rollback_error:#}"
                ));
                self.journal_append_failure = Some(format!("{error:#}"));
            }
            return Err(error);
        }
        Ok(())
    }

    /// Whether appending this observation has to stage and persist a snapshot.
    fn stages_snapshot(&self, observation: &RelayObservation) -> bool {
        #[cfg(test)]
        if self.stage_snapshot_every_append {
            return true;
        }
        observation_changes_state(observation)
    }

    pub(crate) fn persist_snapshot(&mut self) -> Result<()> {
        let start = std::time::Instant::now();
        let result = persist_relay_snapshot(&self.root, &self.snapshot);
        self.timing.snapshot_persist_us += start.elapsed().as_micros();
        result?;
        self.timing.snapshot_persists += 1;
        self.unpersisted_journal_bytes = 0;
        let previous = self.durable_acknowledged_through;
        self.durable_acknowledged_through = self.snapshot.acknowledged_through;
        if self.durable_acknowledged_through > previous {
            self.acknowledgement_gc_pending = true;
        }
        if let Err(error) = self.finish_acknowledgement_gc() {
            tracing::warn!(
                session_id = %self.snapshot.session_id,
                "deferred relay acknowledgement cleanup failed after snapshot persist; will retry: {error:#}"
            );
        }
        Ok(())
    }

    /// Adopt a staged snapshot only once it is durable. Every write of
    /// `relay-state.json` goes through here or [`Self::persist_snapshot`], so
    /// `unpersisted_journal_bytes == 0` means the file matches memory.
    pub(crate) fn commit_snapshot(&mut self, next_snapshot: RelaySnapshot) -> Result<()> {
        // These checkpoint fields can change without a journal event. A
        // partially read cut must not combine their old and new values.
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
        let result = persist_relay_snapshot(&self.root, &next_snapshot);
        self.timing.snapshot_persist_us += start.elapsed().as_micros();
        result?;
        self.timing.snapshot_persists += 1;
        self.snapshot = next_snapshot;
        self.mark_drain_gate_dirty();
        let previous = self.durable_acknowledged_through;
        self.durable_acknowledged_through = self.snapshot.acknowledged_through;
        self.checkpoint_mailbox_text = None;
        self.unpersisted_journal_bytes = 0;
        if cut_changed {
            self.spoil_checkpoint_cut()?;
        }
        if self.durable_acknowledged_through > previous {
            self.acknowledgement_gc_pending = true;
        }
        if let Err(error) = self.finish_acknowledgement_gc() {
            tracing::warn!(
                session_id = %self.snapshot.session_id,
                "deferred relay acknowledgement cleanup failed after snapshot persist; will retry: {error:#}"
            );
        }
        Ok(())
    }

    fn seal_active_segment_if_needed(&mut self) -> Result<()> {
        let journal = self.root.join(RELAY_JOURNAL_DIR);
        let active = journal.join(RELAY_ACTIVE_SEGMENT);
        if !active.exists() || active.metadata()?.len() < relay_segment_byte_limit() {
            return Ok(());
        }
        let Some(index) = self
            .journal_spans
            .iter()
            .position(|span| span.path == active)
        else {
            bail!("active relay segment has data but no journal metadata");
        };
        // Sealing moves the active segment's events into a new file, so any
        // replay plan already captured stops describing the journal here.
        self.invalidate_replay_plans();
        seal_active_relay_segment(&journal, &mut self.journal_spans[index])?;
        self.timing.segment_seals += 1;
        Ok(())
    }

    fn record_journal_append(&mut self, active: &Path, event: &RelayEvent) {
        if let Some(span) = self
            .journal_spans
            .last_mut()
            .filter(|span| span.path == active)
        {
            debug_assert_eq!(span.file_last_ordinal + 1, event.ordinal);
            span.file_last_ordinal = event.ordinal;
            span.file_last_digest = Some(event.digest.clone());
            return;
        }
        self.journal_spans.push(RelayJournalSpan {
            path: active.to_owned(),
            file_first_ordinal: event.ordinal,
            file_first_previous_digest: span_previous_digest(event),
            file_last_ordinal: event.ordinal,
            file_last_digest: Some(event.digest.clone()),
            after_ordinal: event.ordinal - 1,
        });
    }

    fn push_hot_event(&mut self, event: RelayEvent) {
        if self.hot_events.len() == RELAY_HOT_EVENT_CAPACITY {
            self.hot_events.pop_front();
        }
        self.hot_events.push_back(event);
    }

    /// Announce that the journal's files no longer match any replay plan a
    /// reader captured earlier. Callers reading a page off the relay lock
    /// compare the generation to tell a stale plan from a real desync.
    fn invalidate_replay_plans(&mut self) {
        self.journal_generation = self.journal_generation.wrapping_add(1);
    }

    fn collect_acknowledged_journal_files(
        &mut self,
        through: u64,
        include_redundant: bool,
    ) -> Result<()> {
        // Keep the boundary segment until its last event is acknowledged.
        // Segments rotate at RELAY_SEGMENT_BYTE_LIMIT; never copy a live suffix
        // whose size grows independently while the controller replays.
        let journal = self.root.join(RELAY_JOURNAL_DIR);
        let active = journal.join(RELAY_ACTIVE_SEGMENT);
        let mut paths: std::collections::BTreeSet<_> = self
            .journal_spans
            .iter()
            .take_while(|span| span.file_last_ordinal <= through)
            .map(|span| span.path.clone())
            .collect();
        if include_redundant && journal.exists() {
            // Startup or a failed cleanup can leave redundant physical copies.
            // Their names suffice; acknowledged files need no decompression.
            for entry in fs::read_dir(&journal)? {
                let path = entry?.path();
                if path.extension().is_some_and(|extension| extension == "gz")
                    && sealed_relay_journal_metadata(&path)?.file_last_ordinal <= through
                {
                    paths.insert(path);
                }
            }
            if !self.journal_spans.iter().any(|span| span.path == active)
                && nonempty_journal_file(&active)?
            {
                paths.insert(active.clone());
            }
        }
        if paths.is_empty() {
            return Ok(());
        }
        self.invalidate_replay_plans();
        let mut removed = std::collections::BTreeSet::new();
        let result = (|| -> Result<()> {
            for path in paths {
                if path == active {
                    let replacement = journal.join("active.jsonl.new");
                    let file = owner_only_create_options()
                        .create(true)
                        .truncate(true)
                        .write(true)
                        .open(&replacement)?;
                    file.sync_all()?;
                    fs::rename(replacement, &active)?;
                } else {
                    fs::remove_file(&path)?;
                }
                removed.insert(path);
            }
            Ok(())
        })();
        // Even partial failure must leave memory naming only existing canonical
        // files. No other reader can observe this decision until the owner unlocks.
        self.journal_spans
            .retain(|span| !removed.contains(&span.path));
        result?;
        sync_directory(&journal)
    }

    fn has_collectable_journal_files(&self, through: u64) -> Result<bool> {
        if self
            .journal_spans
            .first()
            .is_some_and(|span| span.file_last_ordinal <= through)
        {
            return Ok(true);
        }
        if !self.journal_cleanup_pending {
            return Ok(false);
        }
        let journal = self.root.join(RELAY_JOURNAL_DIR);
        if journal.exists() {
            for entry in fs::read_dir(&journal)? {
                let path = entry?.path();
                if path.extension().is_some_and(|extension| extension == "gz")
                    && sealed_relay_journal_metadata(&path)?.file_last_ordinal <= through
                {
                    return Ok(true);
                }
            }
            let active = journal.join(RELAY_ACTIVE_SEGMENT);
            if !self.journal_spans.iter().any(|span| span.path == active)
                && nonempty_journal_file(&active)?
            {
                return Ok(true);
            }
        }
        Ok(false)
    }

    fn has_redundant_journal_files(&self) -> Result<bool> {
        let journal = self.root.join(RELAY_JOURNAL_DIR);
        if !journal.exists() {
            return Ok(false);
        }
        let canonical: std::collections::BTreeSet<_> =
            self.journal_spans.iter().map(|span| &span.path).collect();
        for entry in fs::read_dir(journal)? {
            let path = entry?.path();
            if path.extension().is_some_and(|extension| extension == "gz")
                && !canonical.contains(&path)
            {
                return Ok(true);
            }
        }
        Ok(false)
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
        let through = self
            .snapshot
            .retained_through()
            .min(self.durable_acknowledged_through);
        let journal_floor = self
            .journal_spans
            .first()
            .map_or(self.snapshot.latest_ordinal, |span| span.after_ordinal);
        let advances_floor = through > journal_floor;
        let collects_journal = self.has_collectable_journal_files(through)?;
        let include_redundant = self.journal_cleanup_pending;

        // The retained frontier this collection acts on has to be durable
        // before the journal loses the events below it: recovery reads that
        // frontier from the snapshot and replays forward from there.
        if (advances_floor || collects_journal) && self.unpersisted_journal_bytes > 0 {
            self.persist_snapshot()?;
        }
        if advances_floor {
            // A prepared replay must not serve the prefix after its logical
            // collection, even while a boundary file still contains those bytes.
            self.invalidate_replay_plans();
        }
        // Durable ACK authorizes unlinking fully covered files. A crash can
        // leave redundant acknowledged bytes, never discard unacknowledged work.
        if collects_journal {
            self.journal_cleanup_pending = true;
            self.collect_acknowledged_journal_files(through, include_redundant)?;
        }
        if let Some(first) = self.journal_spans.first_mut()
            && first.file_last_ordinal > through
        {
            first.after_ordinal = first.after_ordinal.max(through);
        }
        // A legacy rewrite can leave noncanonical sealed copies whose end
        // is still above this ACK. Keep considering them as later ACKs advance.
        self.journal_cleanup_pending = include_redundant && self.has_redundant_journal_files()?;
        // The pruned ledger reaches memory only after its own durable write
        // succeeds, so a transient failure cannot forget command IDs while the
        // daemon keeps serving retries. A catch-up ACK usually prunes nothing
        // and collects no files, and its own persist already made this snapshot
        // durable; writing it again would cost two more fsyncs for a file that
        // would not change.
        let prunable = Self::prunable_command_ids(&self.snapshot, through);
        if !prunable.is_empty() || self.unpersisted_journal_bytes > 0 {
            let mut next_snapshot = self.snapshot.clone();
            for command_id in prunable {
                next_snapshot.handled_commands.remove(&command_id);
                next_snapshot.dispatches.remove(&command_id);
            }
            self.commit_snapshot(next_snapshot)?;
        }
        self.hot_events.retain(|event| event.ordinal > through);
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
            // persisted (see the `CommandInterrupted` arm of `apply_relay_event`).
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
