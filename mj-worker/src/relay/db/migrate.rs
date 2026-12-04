use super::super::*;
use super::legacy_journal::{sealed_relay_journal_metadata, visit_relay_journal_file};
use super::*;
use mj_core::relay::legacy_apply::apply_relay_event;

const RELAY_DB_DOWNGRADE_FENCE_VERSION: u32 = 1036;
const RELAY_DB_STAGING_FILE: &str = "relay.db.new";
const FENCE: &str = r#"{"format_version":1036,"session_id":"migrated-to-relay-db","execution":"idle","latest_ordinal":0,"latest_digest":"","acknowledged_through":0,"acknowledged_digest":"","recovery_floor_ordinal":0,"recovery_floor_digest":"","config_options":[],"available_commands":[],"config":{},"queued_prompts":[],"handled_commands":{},"dispatches":{}}"#;

#[derive(Clone, Copy, PartialEq, Eq)]
enum StateFile {
    Missing,
    Fence,
    Legacy,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum ImportSource {
    LegacyState,
    Seed,
    JournalOnly,
}

fn has_legacy_journal(root: &Path) -> Result<bool> {
    let dir = root.join(RELAY_JOURNAL_DIR);
    if !dir.exists() {
        return Ok(false);
    }
    for entry in fs::read_dir(&dir)? {
        let path = entry?.path();
        if path.is_file()
            && (path
                .file_name()
                .is_some_and(|name| name == RELAY_ACTIVE_SEGMENT)
                || path.extension().is_some_and(|extension| extension == "gz"))
        {
            return Ok(true);
        }
    }
    Ok(false)
}

fn is_corrupt_sqlite(error: &anyhow::Error) -> bool {
    error
        .chain()
        .filter_map(|e| e.downcast_ref::<rusqlite::Error>())
        .any(|e| {
            matches!(
                e.sqlite_error_code(),
                Some(rusqlite::ErrorCode::NotADatabase | rusqlite::ErrorCode::DatabaseCorrupt)
            )
        })
}

fn remove_file_if_present(path: &Path) -> Result<()> {
    match fs::remove_file(path) {
        Ok(()) => Ok(()),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(error) => Err(error.into()),
    }
}

fn remove_staging_files(root: &Path) -> Result<()> {
    for suffix in ["", "-wal", "-shm", "-journal"] {
        remove_file_if_present(&root.join(format!("{RELAY_DB_STAGING_FILE}{suffix}")))?;
    }
    Ok(())
}

fn source_digest(root: &Path, source: ImportSource) -> Result<String> {
    use sha2::{Digest, Sha256};
    use std::io::Read;
    fn hash_file(hash: &mut Sha256, path: &Path, include_length: bool) -> Result<()> {
        let mut file = fs::File::open(path)?;
        if include_length {
            hash.update(file.metadata()?.len().to_be_bytes());
        }
        let mut buffer = [0u8; 64 * 1024];
        loop {
            let count = file.read(&mut buffer)?;
            if count == 0 {
                break;
            }
            hash.update(&buffer[..count]);
        }
        Ok(())
    }
    let mut hash = Sha256::new();
    match source {
        ImportSource::LegacyState => {
            hash.update(b"state\0");
            hash_file(&mut hash, &root.join(RELAY_STATE_FILE), true)?;
        }
        ImportSource::Seed => {
            hash.update(b"seed\0");
            hash_file(&mut hash, &root.join(RESTORED_RELAY_SEED_FILE), true)?;
        }
        ImportSource::JournalOnly => {
            hash.update(b"journal\0");
        }
    }
    let dir = root.join(RELAY_JOURNAL_DIR);
    if dir.exists() {
        let mut paths = fs::read_dir(&dir)?
            .map(|e| e.map(|e| e.path()))
            .collect::<std::io::Result<Vec<_>>>()?;
        paths.sort();
        for path in paths {
            if path.is_file()
                && (path
                    .file_name()
                    .is_some_and(|name| name == RELAY_ACTIVE_SEGMENT)
                    || path.extension().is_some_and(|extension| extension == "gz"))
            {
                let name = path
                    .file_name()
                    .context("journal filename")?
                    .to_string_lossy();
                hash.update((name.len() as u64).to_be_bytes());
                hash.update(name.as_bytes());
                hash_file(&mut hash, &path, true)?;
            }
        }
    }
    Ok(hash
        .finalize()
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect())
}

pub(super) fn inspection_source_digest(root: &Path) -> Result<Option<String>> {
    let state_path = root.join(RELAY_STATE_FILE);
    let state = if state_path.exists() {
        let value: serde_json::Value = serde_json::from_slice(&fs::read(state_path)?)?;
        let version = value
            .get("format_version")
            .and_then(|v| v.as_u64())
            .context("missing relay state version")?;
        if version == u64::from(RELAY_DB_DOWNGRADE_FENCE_VERSION) {
            StateFile::Fence
        } else {
            StateFile::Legacy
        }
    } else {
        StateFile::Missing
    };
    let source = if state == StateFile::Legacy {
        Some(ImportSource::LegacyState)
    } else if root.join(RESTORED_RELAY_SEED_FILE).exists() {
        Some(ImportSource::Seed)
    } else if state == StateFile::Missing && has_legacy_journal(root)? {
        Some(ImportSource::JournalOnly)
    } else {
        None
    };
    source.map(|s| source_digest(root, s)).transpose()
}

fn scan_journal_files(root: &Path, needed_floor: u64) -> Result<Vec<(PathBuf, u64, u64)>> {
    let mut files: Vec<(PathBuf, u64, u64)> = Vec::new();
    let journal = root.join(RELAY_JOURNAL_DIR);
    if journal.exists() {
        let mut paths = fs::read_dir(&journal)?
            .map(|e| e.map(|e| e.path()))
            .collect::<std::io::Result<Vec<_>>>()?;
        paths.sort();
        for path in paths {
            if path.file_name().is_some_and(|n| n == RELAY_ACTIVE_SEGMENT) {
                let mut first = None;
                let mut last = None;
                visit_relay_journal_file(&path, |event, _| {
                    first.get_or_insert(event.ordinal);
                    last = Some(event.ordinal);
                    Ok(ControlFlow::Continue(()))
                })?;
                if let (Some(first), Some(last)) = (first, last)
                    && last > needed_floor
                {
                    files.push((path, first, last));
                }
            } else if path.extension().is_some_and(|n| n == "gz") {
                let span = sealed_relay_journal_metadata(&path)?;
                if span.file_last_ordinal > needed_floor {
                    files.push((path, span.file_first_ordinal, span.file_last_ordinal));
                }
            }
        }
    }
    Ok(files)
}

fn walk_journal_range(
    files: &[(PathBuf, u64, u64)],
    start_ordinal: u64,
    start_digest: &str,
    target_last: u64,
    mut on_event: impl FnMut(RelayEvent) -> Result<()>,
) -> Result<(u64, String)> {
    let mut ordinal = start_ordinal;
    let mut digest = start_digest.to_owned();
    while ordinal < target_last {
        let wanted = ordinal
            .checked_add(1)
            .context("relay event ordinal exhausted")?;
        let (path, first, end) = files
            .iter()
            .filter(|(_, first, end)| *first <= wanted && *end >= wanted)
            .max_by_key(|(path, _, end)| {
                (
                    *end,
                    usize::from(path.file_name().is_some_and(|n| n == RELAY_ACTIVE_SEGMENT)),
                )
            })
            .context("relay journal gap")?;
        let boundary = ordinal;
        let mut boundary_verified = *first == wanted;
        visit_relay_journal_file(path, |event, _| {
            if event.ordinal < boundary {
                return Ok(ControlFlow::Continue(()));
            }
            if event.ordinal == boundary {
                anyhow::ensure!(
                    event.digest == digest,
                    "overlapping journal boundary conflicts"
                );
                boundary_verified = true;
                return Ok(ControlFlow::Continue(()));
            }
            anyhow::ensure!(
                boundary_verified,
                "overlapping journal is missing its boundary"
            );
            validate_relay_event(ordinal, &digest, &event)?;
            ordinal = event.ordinal;
            digest.clone_from(&event.digest);
            on_event(event)?;
            if ordinal >= target_last {
                return Ok(ControlFlow::Break(()));
            }
            Ok(ControlFlow::Continue(()))
        })?;
        anyhow::ensure!(
            ordinal == (*end).min(target_last),
            "relay journal ended before its declared frontier"
        );
    }
    Ok((ordinal, digest))
}

fn read_legacy(
    root: &Path,
    session_id: &str,
    source: ImportSource,
    tx: &rusqlite::Transaction<'_>,
) -> Result<RelaySnapshot> {
    let mut snapshot = match source {
        ImportSource::LegacyState => {
            let mut snapshot: RelaySnapshot =
                serde_json::from_slice(&fs::read(root.join(RELAY_STATE_FILE))?)?;
            anyhow::ensure!(
                snapshot.format_version <= RELAY_STATE_VERSION,
                "relay state schema {} is newer than supported schema {RELAY_STATE_VERSION}",
                snapshot.format_version
            );
            anyhow::ensure!(
                snapshot.session_id == session_id,
                "relay state belongs to session {}, not {session_id}",
                snapshot.session_id
            );
            upgrade_legacy_snapshot(&mut snapshot);
            snapshot
        }
        ImportSource::Seed => snapshot_from_restored_seed(root, session_id.to_owned())?,
        ImportSource::JournalOnly => RelaySnapshot::new(session_id.to_owned()),
    };
    snapshot.compact_terminal_commands()?;
    validate_relay_snapshot_frontiers(&snapshot)?;
    let original_ordinal = snapshot.latest_ordinal;
    let upgrading_native =
        snapshot.native_session_id.is_some() && snapshot.native_use_evidence.is_none();
    let initial_missing_questions = native_history::missing_legacy_elicitations(&snapshot);
    let upgrading_questions = !initial_missing_questions.is_empty();
    let needed_floor = if upgrading_native || upgrading_questions {
        snapshot
            .acknowledged_through
            .min(snapshot.recovery_floor_ordinal)
    } else {
        snapshot.retained_through()
    };
    let files = scan_journal_files(root, needed_floor)?;
    let retained_through = snapshot.retained_through();
    let retained_digest = snapshot.retained_digest().to_owned();
    for (name, ordinal, digest) in [
        ("snapshot", snapshot.latest_ordinal, &snapshot.latest_digest),
        (
            "acknowledgement",
            snapshot.acknowledged_through,
            &snapshot.acknowledged_digest,
        ),
        (
            "recovery floor",
            snapshot.recovery_floor_ordinal,
            &snapshot.recovery_floor_digest,
        ),
    ] {
        if ordinal == retained_through && digest != &retained_digest {
            anyhow::bail!("relay {name} digest conflicts with retained frontier");
        }
    }
    let last = files
        .iter()
        .map(|(_, _, end)| *end)
        .max()
        .unwrap_or(retained_through)
        .max(retained_through);
    anyhow::ensure!(
        last >= original_ordinal,
        "snapshot frontier ahead of journal"
    );
    let mut recovered_questions = BTreeMap::new();
    // Phase A: pre-snapshot retained history (retained_through..=original_ordinal).
    // Sealed segments strictly at or before the intact snapshot may be damaged
    // without blocking startup; skip unreadable sealed segments so Attach can
    // resynchronize past the gap to newer readable history.
    let mut cursor = retained_through;
    let mut prev_valid: Option<(u64, String)> = Some((retained_through, retained_digest.clone()));
    while cursor < original_ordinal {
        let wanted = cursor
            .checked_add(1)
            .context("relay event ordinal exhausted")?;
        let (path, first, end) = files
            .iter()
            .filter(|(_, first, end)| *first <= wanted && *end >= wanted)
            .max_by_key(|(path, _, end)| {
                (
                    *end,
                    usize::from(path.file_name().is_some_and(|n| n == RELAY_ACTIVE_SEGMENT)),
                )
            })
            .context("relay journal gap")?;
        let is_sealed_historical = !path.file_name().is_some_and(|n| n == RELAY_ACTIVE_SEGMENT)
            && *end <= original_ordinal;
        let span_end = (*end).min(original_ordinal);
        let read_span = (|| -> Result<Vec<RelayEvent>> {
            let boundary = cursor;
            let mut boundary_verified = *first == wanted || prev_valid.is_none();
            let mut expected = prev_valid.clone();
            let mut collected = Vec::new();
            visit_relay_journal_file(path, |event, _| {
                if event.ordinal < boundary {
                    return Ok(ControlFlow::Continue(()));
                }
                if event.ordinal == boundary {
                    if let Some((_, expected_digest)) = &expected {
                        anyhow::ensure!(
                            event.digest == *expected_digest,
                            "overlapping journal boundary conflicts"
                        );
                    }
                    boundary_verified = true;
                    return Ok(ControlFlow::Continue(()));
                }
                if event.ordinal > original_ordinal {
                    return Ok(ControlFlow::Break(()));
                }
                anyhow::ensure!(
                    boundary_verified,
                    "overlapping journal is missing its boundary"
                );
                if let Some((prev_ord, prev_digest)) = &expected {
                    validate_relay_event(*prev_ord, prev_digest, &event)?;
                } else {
                    validate_relay_event_self(&event)?;
                }
                expected = Some((event.ordinal, event.digest.clone()));
                collected.push(event);
                if collected.last().is_some_and(|e| e.ordinal >= span_end) {
                    return Ok(ControlFlow::Break(()));
                }
                Ok(ControlFlow::Continue(()))
            })?;
            anyhow::ensure!(
                collected.last().map(|e| e.ordinal) == Some(span_end),
                "relay journal ended before its declared frontier"
            );
            Ok(collected)
        })();
        match read_span {
            Ok(events) => {
                for event in events {
                    if event.ordinal == original_ordinal {
                        anyhow::ensure!(
                            event.digest == snapshot.latest_digest,
                            "snapshot frontier digest conflicts"
                        );
                    }
                    if !initial_missing_questions.is_empty()
                        && let RelayObservation::ElicitationRequested { request } =
                            &event.observation
                        && initial_missing_questions.contains(&request.id)
                    {
                        recovered_questions.insert(request.id.clone(), request.clone());
                    }
                    tx.execute(
                        "INSERT OR IGNORE INTO outbox_events VALUES(?1,?2,?3,?4,?5,?6,?7)",
                        params![
                            event.ordinal,
                            event.format,
                            event.previous_digest,
                            event.digest,
                            event.recorded_at_ms,
                            event.command_id,
                            serde_json::to_vec(&event)?
                        ],
                    )?;
                    prev_valid = Some((event.ordinal, event.digest));
                }
            }
            Err(error) if is_sealed_historical => {
                tracing::warn!(
                    session_id = %snapshot.session_id,
                    path = %path.display(),
                    first = *first,
                    end = *end,
                    error = %format!("{error:#}"),
                    "skipping unreadable historical sealed relay segment during SQLite migration"
                );
                prev_valid = None;
            }
            Err(error) => return Err(error),
        }
        cursor = span_end;
    }
    // Phase B: unpersisted crash tail (> original_ordinal) must replay strictly.
    if last > original_ordinal {
        let latest_digest = snapshot.latest_digest.clone();
        walk_journal_range(&files, original_ordinal, &latest_digest, last, |event| {
            if !initial_missing_questions.is_empty()
                && let RelayObservation::ElicitationRequested { request } = &event.observation
                && initial_missing_questions.contains(&request.id)
            {
                recovered_questions.insert(request.id.clone(), request.clone());
            }
            if event.observation.stateful().is_some()
                || matches!(event.observation, RelayObservation::SessionUpdate { .. })
            {
                snapshot.idle_since_ms = None;
                snapshot.activity_was_idle = None;
            }
            apply_relay_event(&mut snapshot, &event)?;
            tx.execute(
                "INSERT INTO outbox_events VALUES(?1,?2,?3,?4,?5,?6,?7)",
                params![
                    event.ordinal,
                    event.format,
                    event.previous_digest,
                    event.digest,
                    event.recorded_at_ms,
                    event.command_id,
                    serde_json::to_vec(&event)?
                ],
            )?;
            Ok(())
        })?;
    }
    migrate_legacy_retry_assessment(&mut snapshot);
    // Recover pre-v28 native-use evidence and legacy pending questions before
    // cleanup removes the sealed journal segments they depend on.
    let needs_native_scan = snapshot.native_session_id.is_some()
        && snapshot.native_use_evidence.is_none()
        && !snapshot.native_session_used
        && !snapshot
            .native_session_opened_ordinal
            .is_some_and(|opened| opened > snapshot.recovery_floor_ordinal);
    let missing_questions = native_history::missing_legacy_elicitations(&snapshot);
    recovered_questions.retain(|id, _| missing_questions.contains(id));
    let still_missing_questions = missing_questions
        .iter()
        .any(|id| !recovered_questions.contains_key(id));
    if needs_native_scan || still_missing_questions {
        let start_ordinal = snapshot
            .acknowledged_through
            .min(snapshot.recovery_floor_ordinal);
        let start_digest = if start_ordinal == snapshot.acknowledged_through {
            snapshot.acknowledged_digest.clone()
        } else {
            snapshot.recovery_floor_digest.clone()
        };
        let mut evidence = native_history::NativeHistoryEvidence::default();
        let scan_result = walk_journal_range(
            &files,
            start_ordinal,
            &start_digest,
            snapshot.latest_ordinal,
            |event| {
                if still_missing_questions
                    && let RelayObservation::ElicitationRequested { request } = &event.observation
                    && missing_questions.contains(&request.id)
                {
                    recovered_questions
                        .entry(request.id.clone())
                        .or_insert_with(|| request.clone());
                }
                if needs_native_scan {
                    evidence.observe(event, &snapshot.dispatches);
                }
                Ok(())
            },
        );
        if needs_native_scan {
            native_history::apply_recovered_native_history_evidence(
                &mut snapshot,
                scan_result
                    .as_ref()
                    .map(|_| evidence)
                    .map_err(|e| anyhow!("{e:#}")),
            );
        }
        if !missing_questions.is_empty() {
            if let Err(error) = &scan_result {
                tracing::warn!(
                    session_id = %snapshot.session_id,
                    "could not read legacy pending question history; preserving recovered and unavailable IDs: {error:#}"
                );
            }
            native_history::apply_recovered_pending_elicitations(
                &mut snapshot,
                missing_questions,
                recovered_questions,
            );
        }
    } else {
        if !missing_questions.is_empty() {
            native_history::apply_recovered_pending_elicitations(
                &mut snapshot,
                missing_questions,
                recovered_questions,
            );
        }
        if snapshot.native_session_id.is_some() && snapshot.native_use_evidence.is_none() {
            native_history::apply_recovered_native_history_evidence(
                &mut snapshot,
                Ok(native_history::NativeHistoryEvidence::default()),
            );
        }
    }
    validate_relay_snapshot_frontiers(&snapshot)?;
    Ok(snapshot)
}

impl RelayDb {
    pub(crate) fn open_or_migrate(root: &Path, session_id: &str) -> Result<(Self, RelaySnapshot)> {
        let state_path = root.join(RELAY_STATE_FILE);
        let seed_path = root.join(RESTORED_RELAY_SEED_FILE);
        let db_path = root.join(RELAY_DB_FILE);
        let state = if state_path.exists() {
            let value: serde_json::Value = serde_json::from_slice(&fs::read(&state_path)?)?;
            let version = value
                .get("format_version")
                .and_then(|v| v.as_u64())
                .context("missing relay state version")?;
            if version == u64::from(RELAY_DB_DOWNGRADE_FENCE_VERSION) {
                StateFile::Fence
            } else {
                anyhow::ensure!(
                    version <= u64::from(RELAY_STATE_VERSION),
                    "relay state schema {version} is newer than supported schema {RELAY_STATE_VERSION}"
                );
                StateFile::Legacy
            }
        } else {
            StateFile::Missing
        };
        let seed = seed_path.exists();
        let source = if state == StateFile::Legacy {
            Some(ImportSource::LegacyState)
        } else if seed {
            Some(ImportSource::Seed)
        } else if state == StateFile::Missing && has_legacy_journal(root)? {
            Some(ImportSource::JournalOnly)
        } else {
            None
        };
        let may_recover_corrupt_db = source.is_some();
        let mut existing = if db_path.exists() {
            match schema::open_connection(root) {
                Ok(conn) => Some(conn),
                Err(error) if may_recover_corrupt_db && is_corrupt_sqlite(&error) => {
                    tracing::warn!(
                        session_id,
                        root = %root.display(),
                        "discarding corrupt partial relay database while recovery source exists: {error:#}"
                    );
                    None
                }
                Err(error) => return Err(error),
            }
        } else {
            None
        };
        let complete = if let Some(conn) = &existing {
            use rusqlite::OptionalExtension;
            // Check database schema version BEFORE reading schema-1-specific
            // columns so a newer database that alters `meta` is refused loudly
            // rather than misclassified as a corrupt partial import.
            let version_probe = (|| -> Result<Option<u32>, rusqlite::Error> {
                let user_version: u32 =
                    conn.query_row("PRAGMA user_version", [], |row| row.get(0))?;
                if user_version > 1 {
                    return Ok(Some(user_version));
                }
                let has_meta: bool = conn.query_row(
                    "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='meta')",
                    [],
                    |row| row.get(0),
                )?;
                if has_meta {
                    conn.query_row("SELECT schema_version FROM meta WHERE id=1", [], |row| {
                        row.get(0)
                    })
                    .optional()
                } else {
                    Ok(None)
                }
            })();
            let has_schema_v1_row = match version_probe {
                Ok(Some(version)) => {
                    anyhow::ensure!(version == 1, "unsupported relay database schema {version}");
                    true
                }
                Ok(None) => false,
                Err(error) => {
                    let wrapped = anyhow::Error::new(error);
                    if may_recover_corrupt_db && is_corrupt_sqlite(&wrapped) {
                        tracing::warn!(
                            session_id,
                            root = %root.display(),
                            "discarding corrupt partial relay database while recovery source exists: {wrapped:#}"
                        );
                        false
                    } else {
                        return Err(wrapped);
                    }
                }
            };
            if has_schema_v1_row {
                let probe = conn
                    .query_row(
                        "SELECT migration_state,import_source_digest FROM meta WHERE id=1",
                        [],
                        |row| Ok((row.get::<_, String>(0)?, row.get::<_, Option<String>>(1)?)),
                    )
                    .optional();
                match probe {
                    Ok(Some((state, digest))) => {
                        anyhow::ensure!(
                            state == "complete" || state == "in_progress",
                            "unknown relay database migration state {state}"
                        );
                        (state == "complete").then_some((state, digest))
                    }
                    Ok(None) => None,
                    Err(error) => {
                        let wrapped = anyhow::Error::new(error);
                        if may_recover_corrupt_db && is_corrupt_sqlite(&wrapped) {
                            tracing::warn!(
                                session_id,
                                root = %root.display(),
                                "discarding corrupt partial relay database while recovery source exists: {wrapped:#}"
                            );
                            None
                        } else {
                            return Err(wrapped);
                        }
                    }
                }
            } else {
                None
            }
        } else {
            None
        };
        let source_hash = source.map(|src| source_digest(root, src)).transpose()?;
        let keep = match (&complete, &source_hash) {
            (Some((_, stored)), Some(hash)) => stored.as_ref() == Some(hash),
            (Some(_), None) => true,
            _ => false,
        };
        if keep {
            let conn = existing
                .take()
                .context("existing relay database disappeared")?;
            let snapshot = diff::load_snapshot(&conn)?;
            anyhow::ensure!(
                snapshot.session_id == session_id,
                "relay state belongs to session {}, not {session_id}",
                snapshot.session_id
            );
            remove_staging_files(root)?;
            finish_cleanup(root, state, source)?;
            let db = RelayDb {
                root: root.to_owned(),
                conn,
                committed: Arc::new(snapshot.clone()),
                #[cfg(test)]
                fault: None,
            };
            return Ok((db, snapshot));
        }
        if source.is_none() && state == StateFile::Fence {
            anyhow::bail!(
                "relay database missing or incomplete with downgrade fence and no recovery source"
            );
        }
        // Build and validate the replacement database in a staging file first so
        // any invalid legacy state, seed error, or journal gap leaves an existing
        // committed relay.db intact.
        remove_staging_files(root)?;
        let staging_path = root.join(RELAY_DB_STAGING_FILE);
        let staged = (|| -> Result<RelaySnapshot> {
            let mut staging = schema::open_connection_at(&staging_path)?;
            let tx = staging.transaction_with_behavior(TransactionBehavior::Immediate)?;
            schema::create_schema(&tx)?;
            let mut snapshot = match source {
                Some(src) => read_legacy(root, session_id, src, &tx)?,
                None => RelaySnapshot::new(session_id.to_owned()),
            };
            ensure_store_id(&mut snapshot)?;
            tx.execute(
                "INSERT INTO meta VALUES(1,1,'in_progress',?1,?2,?3,?4,?5,?6,?7,?8,?9)",
                params![
                    source_hash,
                    snapshot.store_id,
                    snapshot.session_id,
                    snapshot.latest_ordinal,
                    snapshot.latest_digest,
                    snapshot.acknowledged_through,
                    snapshot.acknowledged_digest,
                    snapshot.recovery_floor_ordinal,
                    snapshot.recovery_floor_digest
                ],
            )?;
            diff::persist_snapshot_diff(&tx, None, &snapshot)?;
            tx.execute("UPDATE meta SET migration_state='complete' WHERE id=1", [])?;
            anyhow::ensure!(root.is_dir(), "worker root {} is missing", root.display());
            tx.commit()?;
            let (busy, _, _): (i64, i64, i64) =
                staging.query_row("PRAGMA wal_checkpoint(TRUNCATE)", [], |row| {
                    Ok((row.get(0)?, row.get(1)?, row.get(2)?))
                })?;
            anyhow::ensure!(busy == 0, "relay database checkpoint was blocked");
            drop(staging);
            for suffix in ["-wal", "-shm", "-journal"] {
                remove_file_if_present(&root.join(format!("{RELAY_DB_STAGING_FILE}{suffix}")))?;
            }
            fs::OpenOptions::new()
                .write(true)
                .open(&staging_path)?
                .sync_all()?;
            Ok(snapshot)
        })();
        let snapshot = match staged {
            Ok(snapshot) => snapshot,
            Err(error) => {
                let _ = remove_staging_files(root);
                return Err(error);
            }
        };
        drop(existing.take());
        for sidecar in [RELAY_DB_WAL_FILE, RELAY_DB_SHM_FILE, RELAY_DB_JOURNAL_FILE] {
            remove_file_if_present(&root.join(sidecar))?;
        }
        fs::rename(&staging_path, &db_path).with_context(|| {
            format!(
                "replace {} with {}",
                db_path.display(),
                staging_path.display()
            )
        })?;
        mj_core::config::sync_directory(root)?;
        let conn = schema::open_connection(root)?;
        finish_cleanup(root, state, source)?;
        let db = RelayDb {
            root: root.to_owned(),
            conn,
            committed: Arc::new(snapshot.clone()),
            #[cfg(test)]
            fault: None,
        };
        Ok((db, snapshot))
    }
}

fn finish_cleanup(root: &Path, state: StateFile, source: Option<ImportSource>) -> Result<()> {
    let seed = root.join(RESTORED_RELAY_SEED_FILE);
    if source == Some(ImportSource::LegacyState) && seed.exists() {
        fs::remove_file(&seed)?;
        mj_core::config::sync_directory(root)?;
    }
    if state != StateFile::Fence {
        mj_core::config::atomic_write_existing(&root.join(RELAY_STATE_FILE), FENCE.as_bytes())?;
    }
    if source == Some(ImportSource::Seed) && seed.exists() {
        fs::remove_file(seed)?;
        mj_core::config::sync_directory(root)?;
    }
    let journal = root.join(RELAY_JOURNAL_DIR);
    if journal.exists() {
        fs::remove_dir_all(journal)?;
    }
    mj_core::config::sync_directory(root)?;
    Ok(())
}
