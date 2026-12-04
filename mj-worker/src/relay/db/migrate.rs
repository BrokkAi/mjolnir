use super::super::*;
use super::*;

fn seed_snapshot(root: &Path, session_id: &str) -> Result<RelaySnapshot> {
    Ok({
        let mut snapshot = RelaySnapshot::new(session_id.to_owned());
        if let Some(restored) = read_restored_relay_seed(root)? {
            snapshot.assessment_context = None;
            if let Some(value) = &restored.assessment_state {
                let state = mj_core::assessment::Checkpoint::decode(value)?;
                snapshot.assessment_context = state.context.map(Arc::new);
                snapshot.assessment = state.assessment.map(std::sync::Arc::new);
                snapshot.continuation = state.continuation;
                snapshot.capacity_retry = state.capacity_retry;
                snapshot.turn_completion = state.turn_completion;
                if let Some(open) = state.open_request {
                    snapshot.request = open.request;
                    snapshot.person_input_through = open.person_input_through;
                } else {
                    seed_legacy_open_request(&mut snapshot);
                }
            }
            snapshot.latest_ordinal = restored.event_frontier;
            if let Some(stack) = restored.notification_stack {
                snapshot.notification_stack = Arc::new(stack);
                seed_missing_notification_time(&mut snapshot);
            } else {
                seed_legacy_notification_stack(&mut snapshot);
            }
            snapshot.latest_digest = restored.event_frontier_digest.clone();
            snapshot.acknowledged_through = restored.event_frontier;
            snapshot.acknowledged_digest = restored.event_frontier_digest.clone();
            snapshot.recovery_floor_ordinal = restored.event_frontier;
            snapshot.recovery_floor_digest = restored.event_frontier_digest;
            // The accepted model and effort the worker pins on its first
            // bridge start, exactly as it does after a restart.
            snapshot.config.extend(restored.accepted_config);
            // The cut has settled or recovered the old dispatch. Its
            // command attachment is local to that dispatch, not the seed.
            snapshot.pending_prompt_context =
                restored
                    .pending_prompt_context
                    .map(|text| PendingPromptContext {
                        text,
                        attached_command_id: None,
                    });
            snapshot.restored_native_session_unused = restored.native_session_unused;
            if let Some(evidence) = restored.native_use_evidence {
                snapshot.native_session_used = evidence.usage == NativeSessionUse::Used;
                snapshot.native_use_evidence = Some(evidence);
            } else {
                snapshot.record_native_use(if restored.native_session_unused {
                    NativeSessionUse::Unused
                } else {
                    NativeSessionUse::Unknown
                });
            }
            for queued in restored.queued_prompts {
                anyhow::ensure!(
                    mj_core::continuation::valid_command_id(&queued.command_id),
                    "invalid restored queued command ID"
                );
                if queued.content.is_empty() {
                    bail!("restored queued command {} is empty", queued.command_id);
                }
                if snapshot.handled_commands.contains_key(&queued.command_id) {
                    bail!(
                        "restored canonical session contains duplicate queued command {}",
                        queued.command_id
                    );
                }
                let command = match queued.kind {
                    CanonicalQueuedCommandKind::Prompt => RelayCommand::Prompt {
                        prompt: queued
                            .content
                            .into_iter()
                            .map(serde_json::from_value)
                            .collect::<serde_json::Result<Vec<ContentBlock>>>()
                            .with_context(|| {
                                format!(
                                    "decode ACP content for restored queued command {}",
                                    queued.command_id
                                )
                            })?,
                    },
                    CanonicalQueuedCommandKind::SetConfig { key, value } => {
                        RelayCommand::SetConfig { key, value }
                    }
                };
                snapshot.handled_commands.insert(
                    queued.command_id.clone(),
                    HandledRelayCommand {
                        terminal_identity: None,
                        accepted_ordinal: restored.event_frontier,
                        terminal_ordinal: None,
                        outcome: None,
                        failure: None,
                    },
                );
                snapshot.dispatches.insert(
                    queued.command_id.clone(),
                    RelayDispatchRecord {
                        command,
                        state: RelayDispatchState::Queued,
                    },
                );
                snapshot.queued_prompts.push(QueuedRelayPrompt {
                    command_id: queued.command_id,
                    created_at_ms: queued.queued_at_ms,
                });
            }
            snapshot.steering =
                restored
                    .uncertain_steering
                    .map(|s| mj_core::relay::SteeringOperation {
                        command_id: s.command_id,
                        active_prompt_id: s.active_prompt_id,
                        queued_prompt_id: s.queued_prompt_id,
                        status: mj_core::relay::SteeringStatus::Unconfirmed,
                        message: s.message,
                    });
            // The archived worker's mail, as the restore policy selected
            // it. A claimed context may name a prompt the controller
            // admits later under the same command ID; dispatch finds it
            // there before that prompt starts.
            if let Some(mailbox) = restored.mailbox {
                snapshot.pending_mailbox_events = mailbox.pending_events;
                snapshot.delivered_mailbox_event_keys = mailbox.delivered_event_keys;
                snapshot.mailbox_prompt_contexts = mailbox.prompt_contexts;
                snapshot.quota_interrupted_input = mailbox
                    .quota_input
                    .pending
                    .into_iter()
                    .map(serde_json::from_value)
                    .collect::<serde_json::Result<_>>()?;
                snapshot.frozen_prompt_contexts = mailbox.quota_input.frozen_prompt_contexts;
                snapshot.steered_prompt_contexts = mailbox
                    .quota_input
                    .steered
                    .into_iter()
                    .map(|(id, blocks)| {
                        Ok((
                            id,
                            blocks
                                .into_iter()
                                .map(serde_json::from_value)
                                .collect::<serde_json::Result<_>>()?,
                        ))
                    })
                    .collect::<serde_json::Result<_>>()?;
                snapshot.quota_prompt_contexts = mailbox
                    .quota_input
                    .claimed
                    .into_iter()
                    .map(|(id, blocks)| {
                        Ok((
                            id,
                            blocks
                                .into_iter()
                                .map(serde_json::from_value)
                                .collect::<serde_json::Result<_>>()?,
                        ))
                    })
                    .collect::<serde_json::Result<_>>()?;
            }
        }
        snapshot
    })
}

const RELAY_DB_DOWNGRADE_FENCE_VERSION: u32 = 1036;
const FENCE: &str = r#"{"format_version":1036,"session_id":"migrated-to-relay-db","execution":"idle","latest_ordinal":0,"latest_digest":"","acknowledged_through":0,"acknowledged_digest":"","recovery_floor_ordinal":0,"recovery_floor_digest":"","config_options":[],"available_commands":[],"config":{},"queued_prompts":[],"handled_commands":{},"dispatches":{}}"#;

#[derive(Clone, Copy, PartialEq, Eq)]
enum StateFile {
    Missing,
    Fence,
    Legacy,
}

fn source_digest(root: &Path, seed: bool) -> Result<String> {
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
    if seed {
        hash_file(&mut hash, &root.join(RESTORED_RELAY_SEED_FILE), false)?;
    } else {
        hash_file(&mut hash, &root.join(RELAY_STATE_FILE), true)?;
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
    }
    Ok(hash
        .finalize()
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect())
}

fn read_legacy(
    root: &Path,
    session_id: &str,
    tx: &rusqlite::Transaction<'_>,
) -> Result<RelaySnapshot> {
    let mut snapshot: RelaySnapshot =
        serde_json::from_slice(&fs::read(root.join(RELAY_STATE_FILE))?)?;
    anyhow::ensure!(
        snapshot.session_id == session_id,
        "relay state belongs to session {}, not {session_id}",
        snapshot.session_id
    );
    validate_relay_snapshot_frontiers(&snapshot)?;
    let original_ordinal = snapshot.latest_ordinal;
    let mut files: Vec<(PathBuf, u64, u64)> = Vec::new();
    let journal = root.join(RELAY_JOURNAL_DIR);
    if journal.exists() {
        let mut paths = fs::read_dir(&journal)?
            .map(|e| e.map(|e| e.path()))
            .collect::<std::io::Result<Vec<_>>>()?;
        paths.sort();
        for path in paths {
            if path.file_name().is_some_and(|n| n == RELAY_ACTIVE_SEGMENT)
                || path.extension().is_some_and(|n| n == "gz")
            {
                let mut first = None;
                let mut last = None;
                visit_relay_journal_file(&path, JournalReadMode::Strict, |event, _| {
                    first.get_or_insert(event.ordinal);
                    last = Some(event.ordinal);
                    Ok(ControlFlow::Continue(()))
                })?;
                if let (Some(first), Some(last)) = (first, last) {
                    files.push((path, first, last));
                }
            }
        }
    }
    let mut ordinal = snapshot.retained_through();
    let mut digest = snapshot.retained_digest().to_owned();
    let last = files
        .iter()
        .map(|(_, _, end)| *end)
        .max()
        .unwrap_or(ordinal)
        .max(ordinal);
    while ordinal < last {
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
        visit_relay_journal_file(path, JournalReadMode::Strict, |event, _| {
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
            if event.ordinal == original_ordinal {
                anyhow::ensure!(
                    event.digest == snapshot.latest_digest,
                    "snapshot frontier digest conflicts"
                );
            }
            if event.ordinal > original_ordinal {
                if observation_changes_state(&event.observation)
                    || matches!(event.observation, RelayObservation::SessionUpdate { .. })
                {
                    snapshot.idle_since_ms = None;
                    snapshot.activity_was_idle = None;
                }
                apply_relay_event(&mut snapshot, &event)?;
            }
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
            Ok(ControlFlow::Continue(()))
        })?;
        anyhow::ensure!(
            ordinal == *end,
            "relay journal ended before its declared frontier"
        );
    }
    anyhow::ensure!(
        ordinal >= original_ordinal,
        "snapshot frontier ahead of journal"
    );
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
            Some(false)
        } else if seed {
            Some(true)
        } else {
            None
        };
        let may_reinitialize = source.is_some() || state == StateFile::Missing;
        let mut existing = if db_path.exists() {
            match schema::open_connection(root) {
                Ok(conn) => Some(conn),
                Err(error) if may_reinitialize => {
                    tracing::warn!(
                        session_id,
                        root = %root.display(),
                        "discarding unreadable partial relay database while recovery source exists: {error:#}"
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
            let probe = (|| -> Result<Option<(u32, String, Option<String>)>, rusqlite::Error> {
                let has_meta: bool = conn.query_row(
                    "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE type='table' AND name='meta')",
                    [],
                    |row| row.get(0),
                )?;
                if has_meta {
                    conn.query_row(
                        "SELECT schema_version,migration_state,import_source_digest FROM meta WHERE id=1",
                        [],
                        |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
                    )
                    .optional()
                } else {
                    Ok(None)
                }
            })();
            match probe {
                Ok(Some((version, state, digest))) => {
                    anyhow::ensure!(version == 1, "unsupported relay database schema {version}");
                    anyhow::ensure!(
                        state == "complete" || state == "in_progress",
                        "unknown relay database migration state {state}"
                    );
                    (state == "complete").then_some((state, digest))
                }
                Ok(None) => None,
                Err(error) if may_reinitialize => {
                    tracing::warn!(
                        session_id,
                        root = %root.display(),
                        "discarding corrupt partial relay database while recovery source exists: {error:#}"
                    );
                    None
                }
                Err(error) => return Err(error.into()),
            }
        } else {
            None
        };
        let source_hash = source.map(|seed| source_digest(root, seed)).transpose()?;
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
        drop(existing.take());
        for name in [
            RELAY_DB_FILE,
            RELAY_DB_WAL_FILE,
            RELAY_DB_SHM_FILE,
            RELAY_DB_JOURNAL_FILE,
        ] {
            let path = root.join(name);
            match fs::remove_file(path) {
                Ok(()) => {}
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
                Err(e) => return Err(e.into()),
            }
        }
        let mut conn = schema::open_connection(root)?;
        let tx = conn.transaction_with_behavior(TransactionBehavior::Immediate)?;
        schema::create_schema(&tx)?;
        let snapshot = match source {
            Some(false) => read_legacy(root, session_id, &tx)?,
            Some(true) => seed_snapshot(root, session_id)?,
            None => RelaySnapshot::new(session_id.to_owned()),
        };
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
            conn.query_row("PRAGMA wal_checkpoint(TRUNCATE)", [], |row| {
                Ok((row.get(0)?, row.get(1)?, row.get(2)?))
            })?;
        anyhow::ensure!(busy == 0, "relay database checkpoint was blocked");
        mj_core::config::sync_directory(root)?;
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
fn finish_cleanup(root: &Path, state: StateFile, source: Option<bool>) -> Result<()> {
    let seed = root.join(RESTORED_RELAY_SEED_FILE);
    if source == Some(false) && seed.exists() {
        fs::remove_file(&seed)?;
        mj_core::config::sync_directory(root)?;
    }
    if state != StateFile::Fence {
        mj_core::config::atomic_write_existing(&root.join(RELAY_STATE_FILE), FENCE.as_bytes())?;
    }
    if source == Some(true) && seed.exists() {
        fs::remove_file(seed)?;
    }
    let journal = root.join(RELAY_JOURNAL_DIR);
    if journal.exists() {
        fs::remove_dir_all(journal)?;
    }
    mj_core::config::sync_directory(root)?;
    Ok(())
}
