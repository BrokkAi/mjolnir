use super::*;

/// Scoped to a load/publication: no cache retains deleted sessions.
#[derive(Default)]
pub(super) struct SessionInterns {
    projects: std::collections::HashMap<
        String,
        std::sync::Arc<mj_core::repository::ProjectBundleSnapshot>,
    >,
    runtimes:
        std::collections::HashMap<String, std::sync::Arc<mj_core::state::TargetRuntimeSettings>>,
}

impl SessionInterns {
    pub(super) fn from_state(state: &State) -> Result<Self> {
        let mut pool = Self::default();
        let mut projects = std::collections::HashSet::new();
        let mut runtimes = std::collections::HashSet::new();
        for record in state.sessions.values() {
            if let Some(value) = &record.project
                && projects.insert(std::sync::Arc::as_ptr(value))
            {
                pool.projects
                    .entry(serde_json::to_string(value)?)
                    .or_insert_with(|| value.clone());
            }
            if let Some(value) = &record.target_runtime
                && runtimes.insert(std::sync::Arc::as_ptr(value))
            {
                pool.runtimes
                    .entry(serde_json::to_string(value)?)
                    .or_insert_with(|| value.clone());
            }
        }
        Ok(pool)
    }

    /// A pool holding only one record's values. A refresh that leaves a
    /// session's project and runtime unchanged reuses that record's
    /// allocations without visiting any other session.
    pub(super) fn from_record(record: Option<&SessionRecord>) -> Result<Self> {
        let mut pool = Self::default();
        if let Some(record) = record {
            if let Some(value) = &record.project {
                pool.projects
                    .insert(serde_json::to_string(value)?, value.clone());
            }
            if let Some(value) = &record.target_runtime {
                pool.runtimes
                    .insert(serde_json::to_string(value)?, value.clone());
            }
        }
        Ok(pool)
    }

    /// Replace a record's values with equal ones already in this pool.
    pub(super) fn share(&mut self, record: &mut SessionRecord) -> Result<()> {
        if let Some(value) = &record.project {
            let shared = self
                .projects
                .entry(serde_json::to_string(value)?)
                .or_insert_with(|| value.clone())
                .clone();
            record.project = Some(shared);
        }
        if let Some(value) = &record.target_runtime {
            let shared = self
                .runtimes
                .entry(serde_json::to_string(value)?)
                .or_insert_with(|| value.clone())
                .clone();
            record.target_runtime = Some(shared);
        }
        Ok(())
    }
}

fn decode_shared<T: serde::de::DeserializeOwned>(
    row: &rusqlite::Row<'_>,
    column: usize,
    pool: &mut std::collections::HashMap<String, std::sync::Arc<T>>,
) -> rusqlite::Result<Option<std::sync::Arc<T>>> {
    let Some(json) = row.get::<_, Option<String>>(column)? else {
        return Ok(None);
    };
    if let Some(value) = pool.get(&json) {
        return Ok(Some(value.clone()));
    }
    let value = std::sync::Arc::new(serde_json::from_str::<T>(&json).map_err(|error| {
        rusqlite::Error::FromSqlConversionFailure(column, Type::Text, Box::new(error))
    })?);
    pool.insert(json, value.clone());
    Ok(Some(value))
}

/// The configuration and the committed session records, as every reader that
/// needs both loads them.
///
/// A configuration the person has to fix, such as an entry whose secret is
/// missing, is the reason a request fails, not an internal error, so that
/// failure carries a refusal.
pub fn load_config_and_state() -> Result<(mj_core::config::Config, State)> {
    let config = mj_core::config::Config::load().map_err(|error| {
        let refusal = mj_core::refusal::Refusal::precondition(format!("{error:#}"));
        error.context(refusal)
    })?;
    Ok((config, load_state()?))
}

pub fn load_state() -> Result<State> {
    if let Some(committed) = committed_state()? {
        return Ok(committed.state.clone());
    }
    load_state_from(&database_path())
}

pub fn load_state_from(path: &Path) -> Result<State> {
    let mut reader = open_reader(path)?;
    // Sessions and their relationships must come from the same WAL snapshot.
    // Otherwise a concurrent spawn can look orphaned despite intact foreign keys.
    let connection = reader.transaction()?;
    load_state_with(&connection, &sessions_root_for(path))
}

pub fn load_state_with(connection: &Connection, sessions_root: &Path) -> Result<State> {
    let mut state = State {
        operator_presence: connection.query_row(
            "SELECT away,revision FROM operator_away WHERE singleton=1",
            [],
            |row| {
                Ok(OperatorPresence {
                    away: row.get(0)?,
                    revision: row.get(1)?,
                })
            },
        )?,
        ..Default::default()
    };
    let mut owners = connection.prepare(super::environments::ENVIRONMENT_OWNER_QUERY)?;
    for row in owners.query_map([], |row| Ok((row.get(0)?, row.get(1)?)))? {
        let (session_id, owner_id) = row?;
        state.environment_owners.insert(session_id, owner_id);
    }
    let mut statement = connection
        .prepare("SELECT profile_id, policy FROM subagent_preference ORDER BY profile_id")?;
    let rows = statement.query_map([], |row| {
        let profile_id = row.get::<_, String>(0)?;
        let json = row.get::<_, String>(1)?;
        let policy = mj_core::subagent::parse_stored_policy(&json).map_err(|error| {
            rusqlite::Error::FromSqlConversionFailure(1, Type::Text, Box::new(error))
        })?;
        Ok((profile_id, policy))
    })?;
    for row in rows {
        let (profile_id, policy) = row?;
        state.last_subagent_policies.insert(profile_id, policy);
    }
    let mut statement = connection
        .prepare("SELECT profile_id, enabled FROM oracle_preference ORDER BY profile_id")?;
    let rows = statement.query_map([], |row| {
        Ok((row.get::<_, String>(0)?, row.get::<_, bool>(1)?))
    })?;
    for row in rows {
        let (profile_id, enabled) = row?;
        state.last_oracle_choices.insert(profile_id, enabled);
    }
    let mut statement = connection.prepare(&format!("{SESSION_QUERY} ORDER BY s.session_id"))?;
    let mut interns = SessionInterns::default();
    let rows = statement.query_map([], |row| decode_session(row, &mut interns))?;
    for row in rows {
        if let Some(session) = row? {
            state.sessions.insert(session.id.clone(), session);
        }
    }
    #[cfg(test)]
    super::tests::after_state_sessions_read();
    let mut statement = connection.prepare(
        "SELECT child_session_id, record_json FROM subagent_sessions ORDER BY child_session_id",
    )?;
    let rows = statement.query_map([], |row| {
        let child_id = row.get::<_, String>(0)?;
        let json = row.get::<_, String>(1)?;
        let record = serde_json::from_str::<SubagentRecord>(&json).map_err(|error| {
            rusqlite::Error::FromSqlConversionFailure(1, Type::Text, Box::new(error))
        })?;
        Ok((child_id, record))
    })?;
    for row in rows {
        let (child_id, record) = row?;
        // A relation whose child or parent is not among the sessions this load
        // returned describes nothing. Keeping it would fail the state check
        // below and make every later operation fail with it, which is how a
        // sub-agent spawn came to be refused with "sub-agent ... has no child
        // session" long after the child in question was gone (#1065). The load
        // already skips a session whose harness it cannot parse; a relation
        // that points at such a session is also omitted from memory.
        // Snapshot saves preserve relations whose endpoints were not loaded.
        let missing = if !state.sessions.contains_key(&child_id) {
            Some("child")
        } else if !state.sessions.contains_key(&record.parent_session_id) {
            Some("parent")
        } else {
            None
        };
        if let Some(missing) = missing {
            tracing::warn!(
                child_session_id = child_id,
                parent_session_id = record.parent_session_id,
                missing,
                "dropping a sub-agent relation whose session is not in this state"
            );
            continue;
        }
        state.subagents.insert(child_id, (&record).into());
    }
    load_targets(connection, &mut state)?;
    load_mounts(connection, &mut state)?;
    load_checkpoints(connection, &mut state, sessions_root)?;
    state.mount_history = read_mount_history(connection)?.into_iter().collect();
    let mut statement = connection
        .prepare("SELECT host, cpus, memory_bytes FROM host_container_sizes ORDER BY host")?;
    let rows = statement.query_map([], |row| {
        Ok((
            row.get::<_, String>(0)?,
            HostContainerSize {
                cpus: row.get::<_, i64>(1)? as u64,
                memory_bytes: row.get::<_, i64>(2)? as u64,
            },
        ))
    })?;
    for row in rows {
        let (host, size) = row?;
        state.container_sizes.insert(host, size);
    }
    state.validate()?;
    Ok(state)
}

/// The remembered mount sources and project directories by host key, newest
/// first, as `load_state` reads them. A dashboard reads this again when a
/// wizard opens, since sessions created after it started add to the history.
pub fn load_mount_history() -> Result<BTreeMap<String, Vec<PathBuf>>> {
    read_mount_history(&*open_reader(&database_path())?)
}

pub(super) fn read_mount_history(
    connection: &Connection,
) -> Result<BTreeMap<String, Vec<PathBuf>>> {
    let mut history = BTreeMap::<String, Vec<PathBuf>>::new();
    let mut statement =
        connection.prepare("SELECT host, source FROM mount_history ORDER BY host, ordinal")?;
    let rows = statement.query_map([], |row| {
        Ok((
            row.get::<_, String>(0)?,
            blob_to_path(row.get_ref(1)?.as_blob()?),
        ))
    })?;
    for row in rows {
        let (host, source) = row?;
        history.entry(host).or_default().push(source);
    }
    for location in super::projects::read_project_catalog_from(connection)?.locations {
        let paths = history
            .entry(format!("project:{}", location.host))
            .or_default();
        if !paths.contains(&location.checkout_root) {
            paths.push(location.checkout_root);
        }
    }
    Ok(history)
}

pub fn save_state(state: &State) -> Result<()> {
    let state = state.clone();
    submit_database_write("save_state", move |_| {
        save_state_to(&database_path(), &state)
    })
}

pub fn save_state_to(path: &Path, state: &State) -> Result<()> {
    state.validate()?;
    let mut connection = open(path)?;
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    let existing_contexts = existing_contexts(&tx)?;
    tx.execute(
        "DELETE FROM subagent_sessions
         WHERE child_session_id NOT IN (SELECT session_id FROM sessions)
            OR parent_session_id NOT IN (SELECT session_id FROM sessions)",
        [],
    )?;
    let existing_subagents = {
        let mut statement =
            tx.prepare("SELECT child_session_id, parent_session_id FROM subagent_sessions")?;
        statement
            .query_map([], |row| {
                Ok((row.get::<_, String>(0)?, row.get::<_, String>(1)?))
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?
    };
    for (child_id, parent_id) in existing_subagents {
        if state.sessions.contains_key(&child_id)
            && state.sessions.contains_key(&parent_id)
            && !state.subagents.contains_key(&child_id)
        {
            tx.execute(
                "DELETE FROM subagent_sessions WHERE child_session_id = ?1",
                [child_id],
            )?;
        }
    }
    // A report outlives nothing: it goes with its child's relation.
    tx.execute(
        "DELETE FROM subagent_handbacks
         WHERE child_session_id NOT IN (SELECT child_session_id FROM subagent_sessions)",
        [],
    )?;
    // A snapshot owns only the records it contains. Absence is not a deletion
    // request: unsupported or concurrently inserted sessions were never loaded.
    // Operational deletion goes through delete_session_from instead.
    tx.execute("DELETE FROM mount_history", [])?;
    tx.execute("DELETE FROM host_container_sizes", [])?;
    for session in state.sessions.values() {
        if let Some((existing_bundle, existing_workspace)) = existing_contexts.get(&session.id) {
            ensure!(
                existing_bundle
                    == &super::projects::session_project_id(&tx, &session.id, &session.bundle_id)?,
                "session {} was already associated with bundle {}, not {}",
                session.id,
                existing_bundle,
                session.bundle_id
            );
            ensure!(
                existing_workspace == &session.workspace_id,
                "session {} was already associated with workspace {}, not {}",
                session.id,
                existing_workspace,
                session.workspace_id
            );
        }
        insert_session(&tx, session, &sessions_root_for(path))?;
    }
    for subagent in state.subagents.values() {
        // State contains metadata only. New launches must be registered with
        // their complete intent; metadata saves preserve those stored fields.
        let stored_json: String = tx
            .query_row(
                "SELECT record_json FROM subagent_sessions WHERE child_session_id=?1",
                [&subagent.child_session_id],
                |row| row.get(0),
            )
            .with_context(|| {
                format!(
                    "sub-agent {} must be registered with its launch intent before saving metadata",
                    subagent.child_session_id
                )
            })?;
        let mut stored: SubagentRecord = serde_json::from_str(&stored_json)?;
        subagent.apply_to(&mut stored);
        super::usage::record_child_accounting(&tx, &stored, None)?;
        let record_json = serde_json::to_string(&stored)?;
        tx.execute(
            "INSERT INTO subagent_sessions(
                 child_session_id, parent_session_id, request_key, record_json
             ) VALUES (?1, ?2, ?3, ?4)
             ON CONFLICT(child_session_id) DO UPDATE SET
                 parent_session_id = excluded.parent_session_id,
                 request_key = excluded.request_key,
                 record_json = excluded.record_json",
            params![
                subagent.child_session_id,
                subagent.parent_session_id,
                subagent.kind.request_key(&subagent.request_key),
                record_json
            ],
        )?;
    }
    for (host, sources) in &state.mount_history {
        for (ordinal, source) in sources.iter().enumerate() {
            tx.execute(
                "INSERT INTO mount_history(host, source, ordinal) VALUES (?1, ?2, ?3)",
                params![host, path_to_blob(source), ordinal as i64],
            )?;
        }
    }
    for (host, size) in &state.container_sizes {
        write_host_container_size(&tx, host, *size)?;
    }
    tx.commit()?;
    Ok(())
}

pub(super) fn existing_contexts(
    tx: &Transaction<'_>,
) -> Result<BTreeMap<String, (String, String)>> {
    let mut statement =
        tx.prepare("SELECT session_id, bundle_id, workspace_id FROM session_contexts")?;
    let rows = statement.query_map([], |row| Ok((row.get(0)?, (row.get(1)?, row.get(2)?))))?;
    rows.collect::<rusqlite::Result<_>>().map_err(Into::into)
}

pub(super) fn session_exists(tx: &Transaction<'_>, session_id: &str) -> Result<bool> {
    Ok(tx
        .query_row(
            "SELECT 1 FROM sessions WHERE session_id = ?1",
            [session_id],
            |_| Ok(()),
        )
        .optional()?
        .is_some())
}

pub(super) fn write_materialized_session(
    tx: &Transaction<'_>,
    materialized: &MaterializedSession,
    preserve_queue: bool,
    advance_generation: bool,
) -> Result<()> {
    let previous_frontier: Option<(u64, String)> = tx
        .query_row(
            "SELECT applied_event_ordinal, applied_event_digest
             FROM materialized_sessions WHERE session_id = ?1",
            [&materialized.session_id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?;
    let (execution, running_started_at_ms) = materialized_execution_columns(materialized.execution);
    tx.execute(
        "INSERT INTO materialized_sessions(
             session_id, applied_event_ordinal, applied_event_digest, execution_state,
             running_started_at_ms, session_title, configuration_json, last_activity_at_ms,
             pending_elicitations_json, active_turn_json, last_turn_outcome_json,
             input_required_event_frontier
         ) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?2)
         ON CONFLICT(session_id) DO UPDATE SET
             projection_generation = materialized_sessions.projection_generation + ?12,
             input_required_event_frontier = max(materialized_sessions.input_required_event_frontier,
                 materialized_sessions.applied_event_ordinal, excluded.applied_event_ordinal),
             applied_event_ordinal = excluded.applied_event_ordinal,
             applied_event_digest = excluded.applied_event_digest,
             execution_state = excluded.execution_state,
             running_started_at_ms = excluded.running_started_at_ms,
             session_title = excluded.session_title,
             configuration_json = excluded.configuration_json,
             last_activity_at_ms = excluded.last_activity_at_ms,
             pending_elicitations_json = excluded.pending_elicitations_json,
             active_turn_json = excluded.active_turn_json,
             last_turn_outcome_json = excluded.last_turn_outcome_json",
        params![
            materialized.session_id,
            materialized.applied_event_ordinal,
            materialized.applied_event_digest,
            execution,
            running_started_at_ms,
            materialized.session_title,
            serde_json::to_string(&materialized.configuration)?,
            materialized.last_activity_at_ms,
            serde_json::to_string(&materialized.pending_elicitations)?,
            materialized
                .active_turn
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            materialized
                .last_turn_outcome
                .as_ref()
                .map(serialize_turn_outcome)
                .transpose()?,
            advance_generation,
        ],
    )?;
    // A full replacement invalidates the steering state projected with the old
    // rows; a later page writes the new frontier's state.
    tx.execute(
        "DELETE FROM session_steering WHERE session_id = ?1",
        [&materialized.session_id],
    )?;
    // Rewinding a projection to an older checkpoint invalidates command results
    // from the discarded suffix (accepted at/after the cut or completed after
    // the cut), while preserving results already completed at or before the
    // restored cut and leaving forward repairs intact. A different digest at
    // the same ordinal indicates a divergent history, so clear all results.
    if let Some((previous_ordinal, previous_digest)) = previous_frontier {
        if materialized.applied_event_ordinal < previous_ordinal {
            if let Ok(cut) = i64::try_from(materialized.applied_event_ordinal) {
                tx.execute(
                    "DELETE FROM session_command_results
                     WHERE session_id = ?1
                       AND (accepted_ordinal >= ?2 OR completed_ordinal > ?2)",
                    params![&materialized.session_id, cut],
                )?;
            }
        } else if materialized.applied_event_ordinal == previous_ordinal
            && materialized.applied_event_digest != previous_digest
        {
            tx.execute(
                "DELETE FROM session_command_results WHERE session_id = ?1",
                [&materialized.session_id],
            )?;
        }
    }
    // Repair and restore can reinstall the exact compact summary from an archive.
    // Keep that row unchanged so its already-persisted full detail remains reachable.
    let mut matched_spills = BTreeSet::new();
    let session_id = &materialized.session_id;
    let contains_spills: bool = tx.query_row(
        "SELECT EXISTS(SELECT 1 FROM materialized_transcript_items
         WHERE session_id = ?1 AND detail_offset IS NOT NULL)",
        [session_id],
        |row| row.get(0),
    )?;
    if contains_spills {
        let mut matches_spill = tx.prepare(
            "SELECT EXISTS(SELECT 1 FROM materialized_transcript_items
             WHERE session_id = ?1 AND stable_id = ?2 AND detail_offset IS NOT NULL
               AND position = ?3 AND latest_content_event_ordinal IS ?4
               AND created_at_ms = ?5 AND last_changed_at_ms = ?6 AND body_json = ?7)",
        )?;
        for item in materialized
            .transcript
            .iter()
            .filter(|item| item.body.detail_trimmed())
        {
            if matches_spill.query_row(
                params![
                    session_id,
                    item.stable_id,
                    item.position,
                    item.latest_content_event_ordinal,
                    item.created_at_ms,
                    item.last_changed_at_ms,
                    serde_json::to_string(&item.body)?
                ],
                |row| row.get::<_, bool>(0),
            )? {
                matched_spills.insert(item.stable_id.as_str());
            }
        }
    }
    tx.execute(
        "DELETE FROM materialized_transcript_items WHERE session_id = ?1
         AND stable_id NOT IN (SELECT value FROM json_each(?2))",
        params![session_id, serde_json::to_string(&matched_spills)?],
    )?;
    for item in &materialized.transcript {
        if !matched_spills.contains(item.stable_id.as_str()) {
            upsert_transcript_item(tx, session_id, item)?;
        }
    }
    if !preserve_queue {
        replace_materialized_queue(tx, &materialized.session_id, &materialized.queued_prompts)?;
    }
    Ok(())
}

fn transcript_storage_metadata(
    body: &TranscriptBody,
    position: u64,
    latest_content_event_ordinal: Option<u64>,
) -> (&'static str, bool, u64) {
    let settled = match body {
        TranscriptBody::Agent { streaming, .. } | TranscriptBody::Thought { streaming, .. } => {
            !streaming
        }
        TranscriptBody::Tool { call, .. } => !matches!(
            call.raw_status().unwrap_or("pending"),
            "pending" | "in_progress"
        ),
        _ => true,
    };
    (
        body.role().storage_kind(),
        settled,
        latest_content_event_ordinal.unwrap_or(position),
    )
}

pub(super) fn upsert_transcript_item(
    tx: &Transaction<'_>,
    session_id: &str,
    item: &TranscriptItem,
) -> Result<()> {
    let (item_kind, settled, update_ordinal) =
        transcript_storage_metadata(&item.body, item.position, item.latest_content_event_ordinal);
    let existing = tx
        .query_row(
            "SELECT position, latest_content_event_ordinal, created_at_ms, last_changed_at_ms
             FROM materialized_transcript_items
             WHERE session_id = ?1 AND stable_id = ?2",
            params![session_id, item.stable_id],
            |row| {
                Ok((
                    row.get::<_, u64>(0)?,
                    row.get::<_, Option<u64>>(1)?,
                    row.get::<_, i64>(2)?,
                    row.get::<_, i64>(3)?,
                ))
            },
        )
        .optional()?;
    if let Some((position, latest_content_event_ordinal, created_at_ms, last_changed_at_ms)) =
        existing
    {
        if position != item.position || created_at_ms != item.created_at_ms {
            return Err(ProjectionIntegrityError(format!(
                "transcript item {:?} changed immutable identity fields",
                item.stable_id
            ))
            .into());
        }
        if item.last_changed_at_ms < last_changed_at_ms {
            return Err(ProjectionIntegrityError(format!(
                "transcript item {:?} moved its changed timestamp backwards",
                item.stable_id
            ))
            .into());
        }
        if latest_content_event_ordinal.is_some_and(|existing| {
            item.latest_content_event_ordinal
                .is_none_or(|next| next < existing)
        }) {
            return Err(ProjectionIntegrityError(format!(
                "transcript item {:?} moved its latest content ordinal backwards",
                item.stable_id
            ))
            .into());
        }
        tx.execute(
            "UPDATE materialized_transcript_items
             SET latest_content_event_ordinal = ?3, last_changed_at_ms = ?4, body_json = ?5,
                 item_kind = ?6, settled = ?7, update_ordinal = ?8,
                 detail_offset = NULL, detail_len = NULL
             WHERE session_id = ?1 AND stable_id = ?2",
            params![
                session_id,
                item.stable_id,
                item.latest_content_event_ordinal,
                item.last_changed_at_ms,
                serde_json::to_string(&item.body)?,
                item_kind,
                settled,
                update_ordinal,
            ],
        )?;
    } else {
        tx.execute(
            "INSERT INTO materialized_transcript_items(
                 session_id, stable_id, position, latest_content_event_ordinal,
                 created_at_ms, last_changed_at_ms, body_json, item_kind, settled, update_ordinal
             ) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10)",
            params![
                session_id,
                item.stable_id,
                item.position,
                item.latest_content_event_ordinal,
                item.created_at_ms,
                item.last_changed_at_ms,
                serde_json::to_string(&item.body)?,
                item_kind,
                settled,
                update_ordinal,
            ],
        )?;
    }
    Ok(())
}

pub(super) fn replace_materialized_queue(
    tx: &Transaction<'_>,
    session_id: &str,
    queued_prompts: &[MaterializedQueuedPrompt],
) -> Result<()> {
    let mut command_ids = BTreeSet::new();
    for prompt in queued_prompts {
        if prompt.command_id.trim().is_empty() {
            bail!("materialized prompt queue has an empty command id");
        }
        if !command_ids.insert(prompt.command_id.as_str()) {
            bail!(
                "materialized prompt queue contains duplicate command {:?}",
                prompt.command_id
            );
        }
    }
    tx.execute(
        "DELETE FROM materialized_queued_prompts WHERE session_id = ?1",
        [session_id],
    )?;
    for (ordinal, prompt) in queued_prompts.iter().enumerate() {
        tx.execute(
            "INSERT INTO materialized_queued_prompts(
                 session_id, ordinal, command_id, kind_json, content_json, queued_at_ms,
                 accepted_ordinal
             ) VALUES (?1,?2,?3,?4,?5,?6,?7)",
            params![
                session_id,
                ordinal as i64,
                prompt.command_id,
                serde_json::to_string(&prompt.kind)?,
                serde_json::to_string(&prompt.content)?,
                prompt.queued_at_ms,
                prompt.accepted_ordinal,
            ],
        )?;
    }
    Ok(())
}

pub(super) fn materialized_execution_columns(
    execution: MaterializedExecutionState,
) -> (&'static str, Option<i64>) {
    match execution {
        MaterializedExecutionState::Idle => ("idle", None),
        MaterializedExecutionState::Running { started_at_ms } => ("running", Some(started_at_ms)),
        MaterializedExecutionState::Closing => ("closing", None),
        MaterializedExecutionState::Closed => ("closed", None),
    }
}

pub(super) fn parse_materialized_execution(
    execution: &str,
    running_started_at_ms: Option<i64>,
) -> Result<MaterializedExecutionState> {
    match (execution, running_started_at_ms) {
        ("idle", None) => Ok(MaterializedExecutionState::Idle),
        ("running", Some(started_at_ms)) => {
            Ok(MaterializedExecutionState::Running { started_at_ms })
        }
        ("closing", None) => Ok(MaterializedExecutionState::Closing),
        ("closed", None) => Ok(MaterializedExecutionState::Closed),
        _ => bail!("invalid materialized execution state {execution:?}"),
    }
}

/// Write every field of a session, including the ones other writers own.
/// Only a flow that authors the whole record — creation, import, resume, or
/// orphan adoption — may use this.
pub(super) fn insert_session(
    tx: &Transaction<'_>,
    session: &SessionRecord,
    sessions_root: &Path,
) -> Result<()> {
    insert_session_with_parent(tx, session, None, sessions_root)
}

pub(super) fn insert_session_with_parent(
    tx: &Transaction<'_>,
    session: &SessionRecord,
    parent: Option<&str>,
    sessions_root: &Path,
) -> Result<()> {
    let previous_error = super::events::previous_session_error(tx, &session.id)?;
    let canonical_bundle =
        super::projects::session_project_id(tx, &session.id, &session.bundle_id)?;
    tx.execute(
        "INSERT INTO session_contexts(session_id, bundle_id, created_at, workspace_id)
         VALUES (?1, ?2, ?3, ?4)
         ON CONFLICT(session_id) DO NOTHING",
        params![
            session.id,
            canonical_bundle,
            session.created_at,
            session.workspace_id
        ],
    )?;
    let (stored_bundle, stored_workspace): (String, String) = tx.query_row(
        "SELECT bundle_id, workspace_id FROM session_contexts WHERE session_id = ?1",
        [session.id.as_str()],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    ensure!(
        stored_bundle == canonical_bundle,
        "session {} belongs to bundle {}, not {}",
        session.id,
        stored_bundle,
        session.bundle_id
    );
    ensure!(
        stored_workspace == session.workspace_id,
        "session {} belongs to workspace {}, not {}",
        session.id,
        stored_workspace,
        session.workspace_id
    );
    tx.execute(
        "INSERT INTO sessions(
             session_id, title, harness_kind, last_profile, target_template_id, state,
             native_session_id, acp_session_title, session_title_override, updated_at,
             viewed_through_event_ordinal, last_error, resource_allocation,
             last_checkpoint_error, project_directory, managed_worktree,
             archived, draft_input, create_managed_worktree,
             subagents, container_workspace, build_cache_json, launch_base,
             target_runtime_json, launch_branch, publication_json, checkout_json, project_json,
             review_json, no_project_memory, no_mailbox, oracle, oracle_choice, no_github_credentials,
             notifications_ignored, staged_aws_profile
         ) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11,?12,?13,?14,?15,?16,?17,?18,?19,?20,?21,?22,?23,?24,?25,?26,?27,?28,?29,?30,?31,?32,?33,?34,?35,?36)
         ON CONFLICT(session_id) DO UPDATE SET
             title = excluded.title,
             harness_kind = excluded.harness_kind,
             last_profile = excluded.last_profile,
             target_template_id = excluded.target_template_id,
             state = excluded.state,
             native_session_id = excluded.native_session_id,
             acp_session_title = excluded.acp_session_title,
             session_title_override = excluded.session_title_override,
             updated_at = excluded.updated_at,
             viewed_through_event_ordinal = max(
                 sessions.viewed_through_event_ordinal,
                 excluded.viewed_through_event_ordinal
             ),
             last_error = excluded.last_error,
             resource_allocation = excluded.resource_allocation,
             last_checkpoint_error = excluded.last_checkpoint_error,
             project_directory = excluded.project_directory,
             managed_worktree = excluded.managed_worktree,
             archived = excluded.archived,
             create_managed_worktree = excluded.create_managed_worktree,
             subagents = excluded.subagents,
             container_workspace = excluded.container_workspace,
             build_cache_json = excluded.build_cache_json,
             launch_base = excluded.launch_base,
             target_runtime_json = excluded.target_runtime_json,
             launch_branch = excluded.launch_branch,
             publication_json = excluded.publication_json,
             checkout_json = excluded.checkout_json,
             project_json = coalesce(excluded.project_json, sessions.project_json),
             review_json = excluded.review_json,
             no_project_memory = excluded.no_project_memory,
             no_mailbox = excluded.no_mailbox,
             oracle = excluded.oracle,
             oracle_choice = excluded.oracle_choice,
             no_github_credentials = excluded.no_github_credentials,
             notifications_ignored = excluded.notifications_ignored,
             staged_aws_profile = excluded.staged_aws_profile",
        params![
            session.id,
            session.title,
            session.harness_kind.id(),
            session.last_profile,
            session.target_template_id,
            session.state.as_str(),
            session.native_session_id,
            session.acp_session_title,
            session.session_title_override,
            session.updated_at,
            session.viewed_through_event_ordinal,
            session.last_error,
            session
                .resource_allocation
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            session.last_checkpoint_error,
            session
                .project_directory
                .as_ref()
                .map(|path| path_to_blob(path)),
            session
                .managed_worktree
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            session.archived,
            session.draft_input,
            session.create_managed_worktree,
            session.subagents.as_ref().map(serde_json::to_string).transpose()?,
            session
                .container_workspace
                .as_ref()
                .map(|path| path.to_string_lossy().into_owned()),
            session
                .build_cache
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            session.launch_base,
            session.target_runtime.as_ref().map(serde_json::to_string).transpose()?,
            session.launch_branch,
            session.publication.as_ref().map(serde_json::to_string).transpose()?,
            session.checkout.as_ref().map(serde_json::to_string).transpose()?,
            session.project.as_ref().map(serde_json::to_string).transpose()?,
            session.review.as_ref().map(serde_json::to_string).transpose()?,
            session.no_project_memory,
            session.no_github_events,
            session.oracle,
            session.oracle_choice.as_ref().map(serde_json::to_string).transpose()?,
            session.no_github_credentials,
            session.notifications_ignored,
            session.staged_aws_profile,
        ],
    )?;
    tx.execute(
        "UPDATE session_contexts SET profile_id = ?2 WHERE session_id = ?1",
        params![session.id, session.last_profile],
    )?;
    tx.execute(
        "INSERT INTO materialized_sessions(session_id) VALUES (?1)
         ON CONFLICT(session_id) DO NOTHING",
        [session.id.as_str()],
    )?;
    replace_targets_with_parent(tx, session, parent)?;
    replace_mounts(tx, &session.id, &session.additional_mounts)?;
    replace_checkpoint(tx, session, sessions_root)?;
    super::events::record_session_fault_transition(tx, session, previous_error)?;
    super::session_create::settle_create_intent(tx, session)?;
    Ok(())
}

/// Update the columns a lifecycle transition owns, plus the target locator
/// that provisioning and teardown maintain with them. The row must exist:
/// a transition never resurrects a session another writer deleted.
pub(super) fn update_lifecycle_fields(tx: &Transaction<'_>, session: &SessionRecord) -> Result<()> {
    let previous_error = super::events::previous_session_error(tx, &session.id)?;
    // Destructured exhaustively and without `..` on purpose. This statement is
    // the only thing standing between a new `SessionRecord` field and a value
    // that is set in memory, read back as its default, and never missed until
    // somebody inspects the database. A new field breaks this binding, and
    // whoever adds it decides then whether a lifecycle transition owns it.
    // Fields bound to `_` have explicit writers, such as container settings.
    let SessionRecord {
        oracle_choice,
        target_runtime,
        id,
        title,
        harness_kind,
        last_profile,
        staged_aws_profile,
        target_template_id,
        state,
        updated_at,
        viewed_through_event_ordinal,
        last_error,
        dismissed_failure: _,
        failure_generation: _,
        resource_allocation: _,
        last_checkpoint_error,
        project_directory,
        managed_worktree,
        build_cache,
        workspace_id: _,
        bundle_id: _,
        project,
        create_managed_worktree: _,
        launch_base: _,
        launch_branch: _,
        checkout: _,
        publication: _,
        // Chosen once, when the session is created.
        review: _,
        no_project_memory: _,
        no_github_events: _,
        no_github_credentials: _,
        notifications_ignored: _,
        // A Move can change it along with the profile the session runs on.
        subagents: _,
        oracle,
        additional_mounts: _,
        container_workspace: _,
        archived: _,
        // Written by `replace_targets` below rather than by this statement.
        target: _,
        // Written by `replace_targets` with the placement.
        machine_id: _,
        native_session_id: _,
        acp_session_title: _,
        session_title_override: _,
        created_at: _,
        draft_input: _,
        // Written by `replace_checkpoint`.
        checkpoint: _,
        published_mirror_at_ms: _,
        lifecycle_generation_pinned: _,
    } = session;
    let changed = tx.execute(
        // The detach ordinal only ever moves forward, so a transition that
        // started before a detach receipt cannot rewind it.
        "UPDATE sessions
         SET title = ?2,
             harness_kind = ?3,
             last_profile = ?4,
             target_template_id = ?5,
             state = ?6,
             updated_at = ?7,
             viewed_through_event_ordinal = max(viewed_through_event_ordinal, ?8),
             last_error = ?9,
             last_checkpoint_error = ?10,
             project_directory = ?11,
             managed_worktree = ?12,
             build_cache_json = ?13,
             target_runtime_json = ?14,
             subagents = ?15,
             project_json = coalesce(?16,project_json),
             oracle = ?17,
             oracle_choice = ?18,
             staged_aws_profile = ?19,
             closing_consent = CASE WHEN ?6 = 'closing' THEN closing_consent ELSE NULL END
         WHERE session_id = ?1",
        params![
            id,
            title,
            harness_kind.id(),
            last_profile,
            target_template_id,
            state.as_str(),
            updated_at,
            viewed_through_event_ordinal,
            last_error,
            last_checkpoint_error,
            project_directory.as_ref().map(|path| path_to_blob(path)),
            managed_worktree
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            // Resolved while a session is provisioned and assigned to the
            // record right before this write, so the lifecycle path owns it.
            build_cache
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            target_runtime
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            session
                .subagents
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            project.as_ref().map(serde_json::to_string).transpose()?,
            oracle,
            oracle_choice
                .as_ref()
                .map(serde_json::to_string)
                .transpose()?,
            staged_aws_profile,
        ],
    )?;
    if changed != 1 {
        bail!("unknown session {id}");
    }
    tx.execute(
        "UPDATE session_contexts SET profile_id = ?2 WHERE session_id = ?1",
        params![id, last_profile],
    )?;
    super::events::record_session_fault_transition(tx, session, previous_error)?;
    super::session_create::settle_create_intent(tx, session)?;
    replace_targets(tx, session)
}

pub(super) fn replace_targets(tx: &Transaction<'_>, session: &SessionRecord) -> Result<()> {
    replace_targets_with_parent(tx, session, None)
}

fn replace_targets_with_parent(
    tx: &Transaction<'_>,
    session: &SessionRecord,
    parent: Option<&str>,
) -> Result<()> {
    super::environments::capture_session_environment(tx, session, parent)?;
    tx.execute(
        "DELETE FROM session_targets WHERE session_id = ?1",
        [session.id.as_str()],
    )?;
    if let Some(target) = &session.target {
        insert_target(tx, &session.id, target, session.machine_id.as_ref())?;
    }
    Ok(())
}

/// The managed archive directory for the store at `db_path`: the `sessions/`
/// directory beside the database file, derived from the path the store was
/// opened with, as `tool_details.rs` derives its root. SQLite's own
/// `Connection::path` is absolute and normalized, so it never matches the
/// lexical `sessions_dir()` that writers store when the data directory is
/// relative or reached through a symlink.
pub(super) fn sessions_root_for(db_path: &Path) -> PathBuf {
    super::tool_details::data_dir_from(db_path).join("sessions")
}

/// The root for the process's configured store, for callers that run on the
/// daemon's writer or reader, which are opened at `database_path()`.
pub(super) fn configured_sessions_root() -> PathBuf {
    sessions_root_for(&database_path())
}

/// Store a direct child of `sessions_root` as its bare file name so the store
/// resolves it under whatever directory it now lives in. Other paths stay
/// absolute. Writers store the raw `sessions_dir()` join, so stripping the
/// prefix lexically is exact.
pub(super) fn encode_checkpoint_archive_path(path: &Path, sessions_root: &Path) -> PathBuf {
    match (path.parent(), path.file_name()) {
        (Some(parent), Some(name)) if parent == sessions_root => PathBuf::from(name),
        _ => path.to_path_buf(),
    }
}

/// Inverse of `encode_checkpoint_archive_path`. A bare file name joins onto
/// `sessions_root`. Every other value, absolute or not, is returned as stored
/// (the pre-revision-160 behavior): a legacy value must never fail the whole
/// state load, and resume rejects a non-absolute archive for that one session.
pub(super) fn decode_checkpoint_archive_path(stored: &Path, sessions_root: &Path) -> PathBuf {
    let mut components = stored.components();
    match (components.next(), components.next()) {
        (Some(std::path::Component::Normal(name)), None) => sessions_root.join(name),
        _ => stored.to_path_buf(),
    }
}

/// Encode a path for a `session_checkpoints` row.
pub(super) fn checkpoint_archive_blob(path: &Path, sessions_root: &Path) -> Vec<u8> {
    path_to_blob(&encode_checkpoint_archive_path(path, sessions_root))
}

/// Migration 160: rewrite managed absolute archive paths to bare file names.
/// The table holds one small row per suspended session. Rows outside
/// `sessions/` are left alone.
///
/// Writers stored the lexical `sessions_dir()` join, but the store may now be
/// opened through another spelling of the same directory (a symlink, `..`).
/// A row that misses the lexical match is also compared by canonical parent
/// directory, so it is not left absolute while the revision advances. A parent
/// that cannot be canonicalized leaves the row unchanged.
pub(super) fn relativize_checkpoint_archive_paths(
    connection: &Connection,
    sessions_root: &Path,
) -> Result<()> {
    let rows = connection
        .prepare("SELECT session_id, archive_path FROM session_checkpoints")?
        .query_map([], |row| {
            Ok((
                row.get::<_, String>(0)?,
                blob_to_path(row.get_ref(1)?.as_blob()?),
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let canonical_root = std::fs::canonicalize(sessions_root).ok();
    // Rows share a parent, so each distinct parent is canonicalized once.
    let mut managed_parents = std::collections::HashMap::<PathBuf, bool>::new();
    for (session_id, stored) in rows {
        let mut encoded = encode_checkpoint_archive_path(&stored, sessions_root);
        if encoded == stored
            && stored.is_absolute()
            && let (Some(root), Some(parent), Some(name)) =
                (&canonical_root, stored.parent(), stored.file_name())
        {
            let managed = *managed_parents
                .entry(parent.to_path_buf())
                .or_insert_with(|| std::fs::canonicalize(parent).is_ok_and(|real| real == *root));
            if managed {
                encoded = PathBuf::from(name);
            }
        }
        if encoded != stored {
            connection.execute(
                "UPDATE session_checkpoints SET archive_path = ?2 WHERE session_id = ?1",
                params![session_id, path_to_blob(&encoded)],
            )?;
        }
    }
    Ok(())
}

pub(super) fn replace_checkpoint(
    tx: &Transaction<'_>,
    session: &SessionRecord,
    sessions_root: &Path,
) -> Result<()> {
    tx.execute(
        "DELETE FROM session_checkpoints WHERE session_id = ?1",
        [session.id.as_str()],
    )?;
    if let Some(checkpoint) = &session.checkpoint {
        tx.execute(
            "INSERT INTO session_checkpoints(session_id, archive_path, sha256, created_at, event_frontier)
             VALUES (?1, ?2, ?3, ?4, ?5)",
            params![
                session.id,
                checkpoint_archive_blob(&checkpoint.archive_path, sessions_root),
                checkpoint.sha256,
                checkpoint.created_at,
                checkpoint.event_frontier,
            ],
        )?;
    }
    Ok(())
}

pub(super) struct StoredTargetValues<'a> {
    pub kind: &'static str,
    pub host: Option<&'a str>,
    pub resource: Option<&'a str>,
    pub address: Option<&'a str>,
    pub workspace: Option<Vec<u8>>,
    pub worker_id: Option<&'a str>,
    pub workspace_storage: Option<String>,
    pub borrowed_from: Option<&'a str>,
    pub data_root: Option<Vec<u8>>,
}

pub(super) fn stored_target_values(target: &TargetLocator) -> Result<StoredTargetValues<'_>> {
    let (kind, host, resource, address, workspace, worker_id, workspace_storage, borrowed_from) =
        match target {
            TargetLocator::LocalBare { worker_root } => (
                "local-bare",
                None,
                None,
                None,
                Some(path_to_blob(worker_root)),
                None,
                None,
                None,
            ),
            TargetLocator::LocalPodman {
                container_id,
                workspace_storage,
                borrowed_from,
            } => (
                "local-podman",
                None,
                Some(container_id.as_str()),
                None,
                None,
                None,
                Some(serde_json::to_string(workspace_storage)?),
                borrowed_from.as_deref(),
            ),
            TargetLocator::LocalDocker {
                container_id,
                borrowed_from,
            } => (
                "local-docker",
                None,
                Some(container_id.as_str()),
                None,
                None,
                None,
                None,
                borrowed_from.as_deref(),
            ),
            TargetLocator::SshAppleContainer {
                host,
                container_id,
                borrowed_from,
            } => (
                "ssh-apple-container",
                Some(host.as_str()),
                Some(container_id.as_str()),
                None,
                None,
                None,
                None,
                borrowed_from.as_deref(),
            ),
            TargetLocator::SshNitro {
                host,
                container_id,
                borrowed_from,
            } => (
                "ssh-nitro",
                Some(host.as_str()),
                Some(container_id.as_str()),
                None,
                None,
                None,
                None,
                borrowed_from.as_deref(),
            ),
            TargetLocator::SshDocker {
                host,
                container_id,
                borrowed_from,
            } => (
                "ssh-docker",
                Some(host.as_str()),
                Some(container_id.as_str()),
                None,
                None,
                None,
                None,
                borrowed_from.as_deref(),
            ),
            TargetLocator::AppleContainer {
                container_id,
                borrowed_from,
            } => (
                "apple-container",
                None,
                Some(container_id.as_str()),
                None,
                None,
                None,
                None,
                borrowed_from.as_deref(),
            ),
            TargetLocator::AwsEc2 {
                instance_id,
                address,
            } => (
                "aws-ec2",
                None,
                Some(instance_id.as_str()),
                address.as_deref(),
                None,
                None,
                None,
                None,
            ),
            TargetLocator::SshHostBare { host, .. } => (
                "ssh-host-bare",
                Some(host.as_str()),
                None,
                None,
                None,
                None,
                None,
                None,
            ),
            TargetLocator::SshBare {
                host,
                workspace,
                worker_id,
            } => (
                "ssh-bare",
                Some(host.as_str()),
                None,
                None,
                Some(path_to_blob(workspace)),
                worker_id.as_deref(),
                None,
                None,
            ),
            TargetLocator::SshPodman {
                host,
                container_id,
                workspace_storage,
                borrowed_from,
            } => (
                "ssh-podman",
                Some(host.as_str()),
                Some(container_id.as_str()),
                None,
                None,
                None,
                Some(serde_json::to_string(workspace_storage)?),
                borrowed_from.as_deref(),
            ),
        };
    Ok(StoredTargetValues {
        kind,
        host,
        resource,
        address,
        workspace,
        worker_id,
        workspace_storage,
        borrowed_from,
        data_root: match target {
            TargetLocator::SshHostBare { data_root, .. } => Some(path_to_blob(data_root)),
            _ => None,
        },
    })
}

pub(super) fn validate_target_for_store(target: &TargetLocator, session_id: &str) -> Result<()> {
    let fields = stored_target_values(target)?;
    if let Some(host) = fields.host {
        anyhow::ensure!(
            !host.trim().is_empty() && !host.starts_with('-'),
            "empty or invalid target host for session {session_id}"
        );
    }
    if let Some(resource) = fields.resource {
        anyhow::ensure!(
            !resource.trim().is_empty(),
            "empty target resource for session {session_id}"
        );
    }
    if let Some(workspace) = fields.workspace.as_ref() {
        anyhow::ensure!(
            !workspace.is_empty(),
            "empty target workspace for session {session_id}"
        );
    }
    if let TargetLocator::SshHostBare { data_root, .. } = target {
        mj_core::target_path::validate_host_bare(data_root, session_id)?;
    }
    Ok(())
}

pub(super) fn insert_target(
    tx: &Transaction<'_>,
    session_id: &str,
    target: &TargetLocator,
    machine_id: Option<&MachineId>,
) -> Result<()> {
    validate_target_for_store(target, session_id)?;
    let StoredTargetValues {
        kind,
        host,
        resource,
        address,
        workspace,
        worker_id,
        workspace_storage,
        borrowed_from,
        data_root,
    } = stored_target_values(target)?;
    tx.execute(
        "INSERT INTO session_targets(session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from, machine_id, data_root)
         VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9,?10,?11)",
        params![
            session_id,
            kind,
            host,
            resource,
            address,
            workspace,
            worker_id,
            workspace_storage,
            borrowed_from,
            machine_id.map(MachineId::as_str),
            data_root
        ],
    )?;
    Ok(())
}

pub(super) fn load_targets(connection: &Connection, state: &mut State) -> Result<()> {
    load_targets_selected(connection, state, None)
}

fn load_targets_selected(
    connection: &Connection,
    state: &mut State,
    id: Option<&str>,
) -> Result<()> {
    for (session_id, target) in read_targets(connection, id)? {
        if let Some(session) = state.sessions.get_mut(&session_id) {
            session.target = Some(Box::new(target));
        }
    }
    for (session_id, machine_id) in read_target_machines(connection, id)? {
        if let Some(session) = state.sessions.get_mut(&session_id) {
            session.machine_id = Some(machine_id);
        }
    }
    Ok(())
}

/// The machine each placement records. Separate from [`read_targets`], which
/// revision 122's backfill also runs, before the column exists. A placement
/// with no machine recorded is absent from the result.
fn read_target_machines(
    connection: &Connection,
    id: Option<&str>,
) -> Result<BTreeMap<String, MachineId>> {
    let predicate = if id.is_some() {
        " AND session_id=?1"
    } else {
        ""
    };
    let mut statement = connection.prepare(&format!(
        "SELECT session_id, machine_id FROM session_targets WHERE machine_id IS NOT NULL{predicate}"
    ))?;
    let arguments: Vec<&dyn rusqlite::ToSql> = id
        .as_ref()
        .map(|id| vec![id as &dyn rusqlite::ToSql])
        .unwrap_or_default();
    let rows = statement.query_map(arguments.as_slice(), |row| {
        let session_id: String = row.get(0)?;
        let machine_id: String = row.get(1)?;
        let machine_id = MachineId::new(machine_id).map_err(|error| {
            rusqlite::Error::FromSqlConversionFailure(1, Type::Text, error.into())
        })?;
        Ok((session_id, machine_id))
    })?;
    rows.collect::<rusqlite::Result<_>>().map_err(Into::into)
}

pub(super) fn read_targets(
    connection: &Connection,
    id: Option<&str>,
) -> Result<BTreeMap<String, TargetLocator>> {
    let predicate = if id.is_some() {
        " WHERE session_id=?1"
    } else {
        ""
    };
    let extra =
        if super::legacy_schema::table_has_column(connection, "session_targets", "data_root")? {
            "data_root"
        } else {
            "NULL"
        };
    let mut statement = connection.prepare(&format!("SELECT session_id, kind, host, resource_id, address, workspace, worker_id, workspace_storage, borrowed_from, {extra}
         FROM session_targets{predicate}"))?;
    let arguments: Vec<&dyn rusqlite::ToSql> = id
        .as_ref()
        .map(|id| vec![id as &dyn rusqlite::ToSql])
        .unwrap_or_default();
    let rows = statement.query_map(arguments.as_slice(), |row| {
        let id: String = row.get(0)?;
        Ok((id.clone(), decode_target(row, 1, &id)?))
    })?;
    rows.collect::<rusqlite::Result<_>>().map_err(Into::into)
}

/// The optional machine id in column `index`.
pub(super) fn decode_machine(
    row: &rusqlite::Row<'_>,
    index: usize,
) -> rusqlite::Result<Option<MachineId>> {
    row.get::<_, Option<String>>(index)?
        .map(|text| {
            MachineId::new(text).map_err(|error| {
                rusqlite::Error::FromSqlConversionFailure(index, Type::Text, error.into())
            })
        })
        .transpose()
}

pub(super) fn decode_target(
    row: &rusqlite::Row<'_>,
    start: usize,
    session_id: &str,
) -> rusqlite::Result<TargetLocator> {
    decode_target_inner(row, start, session_id).map_err(|error| {
        rusqlite::Error::FromSqlConversionFailure(
            start,
            Type::Text,
            Box::new(std::io::Error::new(
                std::io::ErrorKind::InvalidData,
                format!("invalid target for session {session_id:?}: {error}"),
            )),
        )
    })
}

fn decode_target_inner(
    row: &rusqlite::Row<'_>,
    start: usize,
    session_id: &str,
) -> rusqlite::Result<TargetLocator> {
    let kind: String = row.get(start)?;
    let host: Option<String> = row.get(start + 1)?;
    let resource: Option<String> = row.get(start + 2)?;
    let address: Option<String> = row.get(start + 3)?;
    let workspace = row.get_ref(start + 4)?.blob_or_null()?.map(blob_to_path);
    let worker_id: Option<String> = row.get(start + 5)?;
    let storage_text = row.get::<_, Option<String>>(start + 6)?;
    let workspace_storage = storage_text
        .clone()
        .map(|serialized| {
            serde_json::from_str(&serialized).map_err(|error| {
                rusqlite::Error::FromSqlConversionFailure(start + 6, Type::Text, Box::new(error))
            })
        })
        .transpose()?
        .unwrap_or_default();
    let borrowed_from: Option<String> = row.get(start + 7)?;
    let data_root = row.get_ref(start + 8)?.blob_or_null()?.map(blob_to_path);
    let invalid = || {
        rusqlite::Error::FromSqlConversionFailure(
            start,
            Type::Text,
            Box::new(std::io::Error::new(
                std::io::ErrorKind::InvalidData,
                format!("invalid target columns for session {session_id:?}, kind {kind}"),
            )),
        )
    };
    let host_present = host.is_some();
    let resource_present = resource.is_some();
    let workspace_present = workspace.is_some();
    let base_valid = match kind.as_str() {
        "local-bare" => {
            !host_present
                && !resource_present
                && address.is_none()
                && workspace_present
                && worker_id.is_none()
                && storage_text.is_none()
                && borrowed_from.is_none()
        }
        "local-podman" => {
            !host_present
                && resource_present
                && address.is_none()
                && !workspace_present
                && worker_id.is_none()
        }
        "local-docker" | "apple-container" => {
            !host_present
                && resource_present
                && address.is_none()
                && !workspace_present
                && worker_id.is_none()
                && storage_text.is_none()
        }
        "aws-ec2" => {
            !host_present
                && resource_present
                && !workspace_present
                && worker_id.is_none()
                && storage_text.is_none()
                && borrowed_from.is_none()
        }
        "ssh-bare" => {
            host_present
                && !resource_present
                && address.is_none()
                && workspace_present
                && storage_text.is_none()
                && borrowed_from.is_none()
        }
        "ssh-host-bare" => {
            host_present
                && !resource_present
                && address.is_none()
                && !workspace_present
                && worker_id.is_none()
                && storage_text.is_none()
                && borrowed_from.is_none()
        }
        "ssh-podman" => {
            host_present
                && resource_present
                && address.is_none()
                && !workspace_present
                && worker_id.is_none()
        }
        "ssh-docker" | "ssh-apple-container" | "ssh-nitro" => {
            host_present
                && resource_present
                && address.is_none()
                && !workspace_present
                && worker_id.is_none()
                && storage_text.is_none()
        }
        _ => false,
    };
    let extra_valid = if kind == "ssh-host-bare" {
        data_root
            .as_ref()
            .is_some_and(|root| mj_core::target_path::validate_host_bare(root, session_id).is_ok())
    } else {
        data_root.is_none()
    };
    if !base_valid || !extra_valid {
        return Err(invalid());
    }
    let target = match kind.as_str() {
        "local-bare" => TargetLocator::LocalBare {
            worker_root: workspace.ok_or_else(invalid)?,
        },
        "local-podman" => TargetLocator::LocalPodman {
            borrowed_from,
            container_id: resource.ok_or_else(invalid)?,
            workspace_storage,
        },
        "local-docker" => TargetLocator::LocalDocker {
            borrowed_from,
            container_id: resource.ok_or_else(invalid)?,
        },
        "apple-container" => TargetLocator::AppleContainer {
            borrowed_from,
            container_id: resource.ok_or_else(invalid)?,
        },
        "aws-ec2" => TargetLocator::AwsEc2 {
            instance_id: resource.ok_or_else(invalid)?,
            address,
        },
        "ssh-host-bare" => TargetLocator::SshHostBare {
            host: host.ok_or_else(invalid)?,
            data_root: data_root.ok_or_else(invalid)?,
        },
        "ssh-bare" => TargetLocator::SshBare {
            host: host.ok_or_else(invalid)?,
            workspace: workspace.ok_or_else(invalid)?,
            worker_id,
        },
        "ssh-docker" => TargetLocator::SshDocker {
            borrowed_from,
            host: host.ok_or_else(invalid)?,
            container_id: resource.ok_or_else(invalid)?,
        },
        "ssh-apple-container" => TargetLocator::SshAppleContainer {
            borrowed_from,
            host: host.ok_or_else(invalid)?,
            container_id: resource.ok_or_else(invalid)?,
        },
        "ssh-nitro" => TargetLocator::SshNitro {
            borrowed_from,
            host: host.ok_or_else(invalid)?,
            container_id: resource.ok_or_else(invalid)?,
        },
        "ssh-podman" => TargetLocator::SshPodman {
            borrowed_from,
            host: host.ok_or_else(invalid)?,
            container_id: resource.ok_or_else(invalid)?,
            workspace_storage,
        },
        _ => return Err(invalid()),
    };
    Ok(target)
}

/// Rewrite a session's attached directories.
///
/// `session_mounts.read_only` keeps the meaning older builds understand, so
/// read-write mounts are stored there as not read-only and recorded again in
/// `session_mount_access`. Older builds rewrite `session_mounts` without
/// touching that table, which is what keeps the read-write choice.
pub(super) fn replace_mounts(
    tx: &rusqlite::Transaction<'_>,
    session_id: &str,
    mounts: &[AdditionalMount],
) -> Result<()> {
    tx.execute(
        "DELETE FROM session_mounts WHERE session_id = ?1",
        [session_id],
    )?;
    tx.execute(
        "DELETE FROM session_mount_access WHERE session_id = ?1",
        [session_id],
    )?;
    for (ordinal, mount) in mounts.iter().enumerate() {
        tx.execute(
            "INSERT INTO session_mounts(session_id, ordinal, source, destination, read_only)
             VALUES (?1, ?2, ?3, ?4, ?5)",
            params![
                session_id,
                ordinal as i64,
                path_to_blob(&mount.source),
                path_to_blob(&mount.destination),
                mount.access == MountAccess::Ro
            ],
        )?;
        if mount.access == MountAccess::Rw {
            tx.execute(
                "INSERT INTO session_mount_access(session_id, source, destination, access)
                 VALUES (?1, ?2, ?3, 'rw')",
                params![
                    session_id,
                    path_to_blob(&mount.source),
                    path_to_blob(&mount.destination)
                ],
            )?;
        }
    }
    Ok(())
}

pub(super) fn load_mounts(connection: &Connection, state: &mut State) -> Result<()> {
    load_mounts_selected(connection, state, None)
}

fn load_mounts_selected(
    connection: &Connection,
    state: &mut State,
    id: Option<&str>,
) -> Result<()> {
    let predicate = if id.is_some() {
        " WHERE m.session_id=?1"
    } else {
        ""
    };
    let mut statement = connection.prepare(&format!(
        "SELECT m.session_id, m.source, m.destination, m.read_only, a.access IS NOT NULL
         FROM session_mounts m
         LEFT JOIN session_mount_access a
             ON a.session_id = m.session_id
             AND a.source = m.source
             AND a.destination = m.destination
         {predicate} ORDER BY m.session_id, m.ordinal"
    ))?;
    let arguments: Vec<&dyn rusqlite::ToSql> = id
        .as_ref()
        .map(|id| vec![id as &dyn rusqlite::ToSql])
        .unwrap_or_default();
    let rows = statement.query_map(arguments.as_slice(), |row| {
        // An older build that made the mount read-only left the access row
        // behind; its later choice wins.
        let access = match (row.get::<_, bool>(3)?, row.get::<_, bool>(4)?) {
            (true, _) => MountAccess::Ro,
            (false, true) => MountAccess::Rw,
            (false, false) => MountAccess::Cow,
        };
        Ok((
            row.get::<_, String>(0)?,
            AdditionalMount {
                source: blob_to_path(row.get_ref(1)?.as_blob()?),
                destination: blob_to_path(row.get_ref(2)?.as_blob()?),
                access,
            },
        ))
    })?;
    for row in rows {
        let (session_id, mount) = row?;
        if let Some(session) = state.sessions.get_mut(&session_id) {
            session.additional_mounts.push(mount);
        }
    }
    Ok(())
}

pub(super) fn load_checkpoints(
    connection: &Connection,
    state: &mut State,
    sessions_root: &Path,
) -> Result<()> {
    load_checkpoints_selected(connection, state, None, sessions_root)
}

fn load_checkpoints_selected(
    connection: &Connection,
    state: &mut State,
    id: Option<&str>,
    sessions_root: &Path,
) -> Result<()> {
    let checkpoints = read_checkpoints(connection, id, sessions_root)?;
    for (session_id, checkpoint) in checkpoints {
        if let Some(session) = state.sessions.get_mut(&session_id) {
            session.checkpoint = Some(Box::new(checkpoint));
        }
    }
    Ok(())
}

pub fn load_session_checkpoints() -> Result<Vec<(String, CheckpointMetadata)>> {
    let connection = open_reader(&database_path())?;
    read_checkpoints(&connection, None, &configured_sessions_root())
}

pub fn load_session_checkpoint(id: &str) -> Result<Option<CheckpointMetadata>> {
    let connection = open_reader(&database_path())?;
    Ok(
        read_checkpoints(&connection, Some(id), &configured_sessions_root())?
            .pop()
            .map(|(_, checkpoint)| checkpoint),
    )
}

fn read_checkpoints(
    connection: &Connection,
    id: Option<&str>,
    sessions_root: &Path,
) -> Result<Vec<(String, CheckpointMetadata)>> {
    let predicate = if id.is_some() {
        " WHERE session_id=?1"
    } else {
        ""
    };
    let mut statement = connection.prepare(&format!("SELECT session_id, archive_path, sha256, created_at, event_frontier FROM session_checkpoints{predicate}"))?;
    let arguments: Vec<&dyn rusqlite::ToSql> = id
        .as_ref()
        .map(|id| vec![id as &dyn rusqlite::ToSql])
        .unwrap_or_default();
    let rows = statement.query_map(arguments.as_slice(), |row| {
        Ok((
            row.get::<_, String>(0)?,
            CheckpointMetadata {
                archive_path: decode_checkpoint_archive_path(
                    &blob_to_path(row.get_ref(1)?.as_blob()?),
                    sessions_root,
                ),
                sha256: row.get(2)?,
                created_at: row.get(3)?,
                event_frontier: row.get(4)?,
            },
        ))
    })?;
    Ok(rows.collect::<rusqlite::Result<_>>()?)
}

/// Fill a missing snapshot without overwriting a concurrent writer. A deleted
/// or retargeted session returns `None`; its stale controller copy can be dropped
/// by reload instead of preventing every subsequent reload.
pub fn backfill_target_runtime(
    session_id: &str,
    target_template_id: &str,
    runtime: &mj_core::state::TargetRuntimeSettings,
) -> Result<Option<std::sync::Arc<mj_core::state::TargetRuntimeSettings>>> {
    let session_id = session_id.to_owned();
    let target_template_id = target_template_id.to_owned();
    let runtime = serde_json::to_string(runtime)?;
    submit_database_write("backfill_target_runtime", move |_| {
        let mut connection = open(&database_path())?;
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        tx.execute("UPDATE sessions SET target_runtime_json = ?2 WHERE session_id = ?1 AND target_template_id = ?3 AND target_runtime_json IS NULL",
            params![session_id, runtime, target_template_id])?;
        // Concurrent backfills must all use the winning durable value.
        let stored: Option<String> = tx.query_row("SELECT target_runtime_json FROM sessions WHERE session_id = ?1 AND target_template_id = ?2",
            params![session_id, target_template_id], |row| row.get(0)).optional()?;
        let runtime = stored.as_deref().map(serde_json::from_str).transpose()?;
        tx.commit()?;
        Ok(runtime)
    })
}

/// Target kinds that run on this computer, so on the machine `local`
/// whatever the configuration says.
const LOCAL_TARGET_KINDS: &str = "'local-bare','local-podman','local-docker','apple-container'";
/// Target kinds on another host, whose machine only the target template names.
const REMOTE_TARGET_KINDS: &str = "'ssh-bare','ssh-host-bare','ssh-podman','ssh-docker','ssh-apple-container','ssh-nitro','aws-ec2'";

/// Fill the machine on stored placements that have none, and return the
/// session placements filled so the caller can update its copies.
///
/// A local placement is on `local` by its kind. An SSH placement takes the
/// machine of its target template, from `templates`, only
/// when that machine is where the placement itself says it runs
/// ([`machine_hosts_placement`]): a template repointed to another host since
/// the placement was made would otherwise hand the placement the wrong
/// machine. A placement whose template is gone, or whose template no longer
/// names its host, stays `NULL`: nothing else records which machine it ran
/// on, and a guess could send sessions to the wrong host. Only rows still
/// `NULL` change, so a concurrent writer's value is kept. Legacy EC2
/// placements always stay `NULL` (see [`machine_hosts_placement`]).
pub fn backfill_machine_ids(
    templates: &BTreeMap<String, (MachineId, Machine)>,
) -> Result<BTreeMap<String, MachineId>> {
    let templates = templates.clone();
    submit_database_write("backfill_machine_ids", move |_| {
        let mut connection = open(&database_path())?;
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let candidate =
            |template_id: &str,
             host: Option<&str>,
             runtime_json: Option<&str>|
             -> Result<Option<MachineId>> {
                let Some((machine_id, machine)) = templates.get(template_id) else {
                    return Ok(None);
                };
                let runtime: Option<mj_core::state::TargetRuntimeSettings> = runtime_json
                    .map(serde_json::from_str)
                    .transpose()
                    .context("read placement access settings for its machine")?;
                Ok(machine_hosts_placement(machine, host, runtime.as_ref())
                    .then(|| machine_id.clone()))
            };
        let mut filled = BTreeMap::new();
        {
            let mut local = tx.prepare(&format!(
                "SELECT session_id FROM session_targets WHERE machine_id IS NULL AND kind IN ({LOCAL_TARGET_KINDS})"
            ))?;
            for session_id in local.query_map([], |row| row.get::<_, String>(0))? {
                filled.insert(session_id?, MachineId::local());
            }
            let mut remote = tx.prepare(&format!(
                "SELECT t.session_id, s.target_template_id, t.host, s.target_runtime_json
                 FROM session_targets t JOIN sessions s USING(session_id)
                 WHERE t.machine_id IS NULL AND t.kind IN ({REMOTE_TARGET_KINDS})"
            ))?;
            let rows = remote
                .query_map([], |row| {
                    Ok((
                        row.get::<_, String>(0)?,
                        row.get::<_, String>(1)?,
                        row.get::<_, Option<String>>(2)?,
                        row.get::<_, Option<String>>(3)?,
                    ))
                })?
                .collect::<rusqlite::Result<Vec<_>>>()?;
            for (session_id, template_id, host, runtime) in rows {
                if let Some(machine_id) =
                    candidate(&template_id, host.as_deref(), runtime.as_deref())?
                {
                    filled.insert(session_id, machine_id);
                }
            }
        }
        for (session_id, machine_id) in &filled {
            tx.execute(
                "UPDATE session_targets SET machine_id = ?2 WHERE session_id = ?1 AND machine_id IS NULL",
                params![session_id, machine_id.as_str()],
            )?;
        }
        tx.execute(
            &format!("UPDATE environment_workers SET machine_id = 'local' WHERE machine_id IS NULL AND kind IN ({LOCAL_TARGET_KINDS})"),
            [],
        )?;
        let workers = {
            let mut statement = tx.prepare(&format!(
                "SELECT lease_id, target_template_id, host, runtime_json FROM environment_workers
                 WHERE machine_id IS NULL AND kind IN ({REMOTE_TARGET_KINDS})"
            ))?;
            statement
                .query_map([], |row| {
                    Ok((
                        row.get::<_, String>(0)?,
                        row.get::<_, String>(1)?,
                        row.get::<_, Option<String>>(2)?,
                        row.get::<_, Option<String>>(3)?,
                    ))
                })?
                .collect::<rusqlite::Result<Vec<_>>>()?
        };
        for (lease_id, template_id, host, runtime) in workers {
            if let Some(machine_id) = candidate(&template_id, host.as_deref(), runtime.as_deref())?
            {
                tx.execute(
                    "UPDATE environment_workers SET machine_id = ?2 WHERE lease_id = ?1 AND machine_id IS NULL",
                    params![lease_id, machine_id.as_str()],
                )?;
            }
        }
        tx.commit()?;
        Ok(filled)
    })
}

const SESSION_QUERY: &str =
    "SELECT s.session_id, s.title, s.harness_kind, s.last_profile, c.bundle_id,
                s.target_template_id, s.state, s.native_session_id, s.acp_session_title,
                s.session_title_override, c.created_at, s.updated_at,
                s.viewed_through_event_ordinal, s.last_error, s.resource_allocation,
                s.last_checkpoint_error, s.project_directory, s.managed_worktree,
                s.draft_input, s.archived
                , c.workspace_id, s.create_managed_worktree, s.subagents,
                s.container_workspace, s.build_cache_json, s.launch_base, s.target_runtime_json,
                s.launch_branch, s.publication_json, s.checkout_json, s.project_json,
                s.review_json, s.no_project_memory, s.no_mailbox, s.oracle, s.oracle_choice,
                s.no_github_credentials, s.notifications_ignored, s.dismissed_failure_json, s.failure_generation,
                s.staged_aws_profile, (SELECT m.published_at FROM session_mirrors m WHERE m.session_id=s.session_id) AS published_mirror_at,
                EXISTS(SELECT 1 FROM session_suspend_generations g WHERE g.session_id=s.session_id AND g.generation>0) AS lifecycle_generation_pinned
         FROM sessions s JOIN session_contexts c USING(session_id)";

fn decode_session(
    row: &rusqlite::Row<'_>,
    interns: &mut SessionInterns,
) -> rusqlite::Result<Option<SessionRecord>> {
    // A harness Mjolnir no longer supports can still own rows an earlier
    // release wrote. Retired sessions are visible through their separate
    // store projection and have no typed runtime record.
    let harness_text: String = row.get(2)?;
    let Ok(harness_kind) = harness_text.parse() else {
        return Ok(None);
    };
    Ok(Some(SessionRecord {
        oracle_choice: row
            .get::<_, Option<String>>(35)?
            .map(|json| {
                serde_json::from_str(&json).map_err(|error| {
                    rusqlite::Error::FromSqlConversionFailure(35, Type::Text, Box::new(error))
                })
            })
            .transpose()?,
        lifecycle_generation_pinned: row.get("lifecycle_generation_pinned")?,
        oracle: row.get(34)?,
        project: decode_shared(row, 30, &mut interns.projects)?,
        target_runtime: decode_shared(row, 26, &mut interns.runtimes)?,
        machine_id: None,
        harness_kind,
        create_managed_worktree: row.get(21)?,
        launch_base: row.get(25)?,
        launch_branch: row.get(27)?,
        checkout: row
            .get::<_, Option<String>>(29)?
            .map(|json| {
                serde_json::from_str(&json).map_err(|error| {
                    rusqlite::Error::FromSqlConversionFailure(29, Type::Text, Box::new(error))
                })
            })
            .transpose()?,
        publication: row
            .get::<_, Option<String>>(28)?
            .map(|json| {
                serde_json::from_str(&json).map_err(|error| {
                    rusqlite::Error::FromSqlConversionFailure(28, Type::Text, Box::new(error))
                })
            })
            .transpose()?,
        subagents: row
            .get::<_, Option<String>>(22)?
            .map(|json| {
                mj_core::subagent::parse_stored_policy(&json).map_err(|error| {
                    rusqlite::Error::FromSqlConversionFailure(22, Type::Text, Box::new(error))
                })
            })
            .transpose()?,
        container_workspace: row.get::<_, Option<String>>(23)?.map(PathBuf::from),
        build_cache: row
            .get::<_, Option<String>>(24)?
            .as_deref()
            .and_then(|text| match serde_json::from_str(text) {
                Ok(build_cache) => Some(build_cache),
                Err(error) => {
                    tracing::warn!(%error, "session build cache record is unreadable");
                    None
                }
            }),
        workspace_id: row.get(20)?,
        archived: row.get(19)?,
        id: row.get(0)?,
        title: row.get(1)?,
        last_profile: row.get(3)?,
        staged_aws_profile: row.get("staged_aws_profile")?,
        bundle_id: row.get(4)?,
        project_directory: row.get_ref(16)?.blob_or_null()?.map(blob_to_path),
        managed_worktree: row
            .get::<_, Option<String>>(17)?
            .map(|json| serde_json::from_str::<ManagedWorktree>(&json))
            .transpose()
            .map_err(|error| {
                rusqlite::Error::FromSqlConversionFailure(
                    17,
                    rusqlite::types::Type::Text,
                    Box::new(error),
                )
            })?
            .map(Box::new),
        // An unreadable choice, such as a mode a newer release wrote, falls
        // back to `[review]` rather than hiding the session.
        review: row
            .get::<_, Option<String>>(31)?
            .as_deref()
            .and_then(|text| match serde_json::from_str(text) {
                Ok(review) => Some(review),
                Err(error) => {
                    tracing::warn!(%error, "session review choice is unreadable");
                    None
                }
            }),
        no_project_memory: row.get(32)?,
        // Keep the shipped no_mailbox column for the GitHub target opt-out.
        no_github_events: row.get(33)?,
        no_github_credentials: row.get(36)?,
        notifications_ignored: row.get(37)?,
        target_template_id: row.get(5)?,
        resource_allocation: row
            .get::<_, Option<String>>(14)?
            .map(|json| serde_json::from_str::<SessionResourceAllocation>(&json))
            .transpose()
            .map_err(|error| {
                rusqlite::Error::FromSqlConversionFailure(
                    14,
                    rusqlite::types::Type::Text,
                    Box::new(error),
                )
            })?,
        additional_mounts: Vec::new(),
        state: stored_session_state(&row.get::<_, String>(6)?),
        target: None,
        native_session_id: row.get(7)?,
        acp_session_title: row
            .get::<_, Option<String>>(8)?
            .as_deref()
            .and_then(mj_core::state::normalize_session_title),
        session_title_override: row.get(9)?,
        created_at: row.get(10)?,
        updated_at: row.get(11)?,
        viewed_through_event_ordinal: row.get::<_, u64>(12)?,
        draft_input: row.get(18)?,
        last_error: row.get(13)?,
        failure_generation: row.get(39)?,
        dismissed_failure: row
            .get::<_, Option<String>>(38)?
            .map(|json| serde_json::from_str(&json))
            .transpose()
            .map_err(|error| {
                rusqlite::Error::FromSqlConversionFailure(
                    38,
                    rusqlite::types::Type::Text,
                    Box::new(error),
                )
            })?,
        last_checkpoint_error: row.get(15)?,
        checkpoint: None,
        published_mirror_at_ms: row
            .get::<_, Option<String>>("published_mirror_at")?
            .map(|time| {
                chrono::DateTime::parse_from_rfc3339(&time)
                    .map(|time| time.timestamp_millis())
                    .map_err(|error| {
                        rusqlite::Error::FromSqlConversionFailure(
                            0,
                            rusqlite::types::Type::Text,
                            Box::new(error),
                        )
                    })
            })
            .transpose()?,
    }))
}

/// Read one complete record with indexed queries from the caller's WAL snapshot.
pub fn load_session_record(id: &str) -> Result<Option<SessionRecord>> {
    if let Some(committed) = committed_state()? {
        return Ok(committed.state.sessions.get(id).cloned());
    }
    read_durable_session_record(id)
}

/// Recovery checks storage under target ownership before touching a process.
/// This bounded read also detects a broken store even without a pending write.
pub fn read_durable_session_record(id: &str) -> Result<Option<SessionRecord>> {
    let mut connection = open_reader(&database_path())?;
    let snapshot = connection.transaction()?;
    load_session_with(&snapshot, id, &configured_sessions_root())
}

pub(super) fn load_session_with(
    connection: &Connection,
    id: &str,
    sessions_root: &Path,
) -> Result<Option<SessionRecord>> {
    load_session_interned_with(
        connection,
        id,
        &mut SessionInterns::default(),
        sessions_root,
    )
}

pub(super) fn load_session_interned_with(
    connection: &Connection,
    id: &str,
    interns: &mut SessionInterns,
    sessions_root: &Path,
) -> Result<Option<SessionRecord>> {
    let record = connection
        .query_row(
            &format!("{SESSION_QUERY} WHERE s.session_id=?1"),
            [id],
            |row| decode_session(row, interns),
        )
        .optional()?
        .flatten();
    let Some(record) = record else {
        return Ok(None);
    };
    let mut state = State::default();
    state.sessions.insert(id.to_owned(), record);
    load_targets_selected(connection, &mut state, Some(id))?;
    load_mounts_selected(connection, &mut state, Some(id))?;
    load_checkpoints_selected(connection, &mut state, Some(id), sessions_root)?;
    state.validate()?;
    Ok(state.sessions.remove(id))
}

/// Read the daemon-owned setting without loading all session records.
pub fn load_operator_presence() -> Result<OperatorPresence> {
    if let Some(committed) = committed_state()? {
        return Ok(committed.state.operator_presence);
    }
    open_reader(&database_path())?
        .query_row(
            "SELECT away,revision FROM operator_away WHERE singleton=1",
            [],
            |row| {
                Ok(OperatorPresence {
                    away: row.get(0)?,
                    revision: row.get(1)?,
                })
            },
        )
        .map_err(Into::into)
}

/// The shared database writer owns transition and no-op decisions.
pub fn set_operator_away(away: bool, auto_afk_window: std::time::Duration) -> Result<bool> {
    let changed = submit_database_write("operator away setting", move |connection| {
        super::operator_away::set_with(connection, away, auto_afk_window)
    })?;
    if changed {
        crate::mailbox_outbox::notify_mailbox_outbox_changed();
    }
    Ok(changed)
}

/// Persist the last negotiated worker protocol so AFK-off remains correct
/// before the daemon has reattached every worker after a restart.
pub fn record_operator_away_worker_protocol(
    session: String,
    expected_generation: u64,
    protocol: u32,
) -> Result<()> {
    submit_database_write("operator away worker protocol", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let durable = super::materialized::generation_if_present_with(&tx, &session)?.unwrap_or(0);
        if durable != expected_generation {
            return Err(super::materialized::ProjectionSupersededError {
                session_id: session,
                expected_generation,
                durable_generation: durable,
            }
            .into());
        }
        tx.execute("INSERT INTO operator_away_workers(session_id,protocol) VALUES(?1,?2) ON CONFLICT(session_id) DO UPDATE SET protocol=excluded.protocol WHERE protocol != excluded.protocol", params![session,protocol])?;
        tx.commit()?;
        Ok(())
    })
}

/// Only explicit dialog choices change next-creation requests.
pub(super) fn update_container_requests(
    tx: &Transaction<'_>,
    session_id: &str,
    allocation: Option<Option<&SessionResourceAllocation>>,
    mounts: Option<&[AdditionalMount]>,
) -> Result<()> {
    if let Some(allocation) = allocation {
        tx.execute(
            "UPDATE sessions SET resource_allocation=?2 WHERE session_id=?1",
            params![
                session_id,
                allocation.map(serde_json::to_string).transpose()?
            ],
        )?;
    }
    if let Some(mounts) = mounts {
        replace_mounts(tx, session_id, mounts)?;
    }
    Ok(())
}

#[cfg(test)]
mod targeted_read_tests {
    use super::*;

    #[test]
    fn single_session_read_includes_related_rows_and_ignores_unrelated_invalid_records() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("controller.sqlite");
        let expected = super::super::tests::session("selected", "project");
        save_session_to(&path, &expected).unwrap();
        save_session_to(&path, &super::super::tests::session("unrelated", "project")).unwrap();
        let connection = open(&path).unwrap();
        // A corrupt unrelated value makes a full-state read fail. A point read
        // must not decode it or any of its related rows.
        connection
            .execute(
                "UPDATE sessions SET resource_allocation = '[]' WHERE session_id = 'unrelated'",
                [],
            )
            .unwrap();
        assert!(load_state_from(&path).is_err());
        let mut reader = open_reader(&path).unwrap();
        let snapshot = reader.transaction().unwrap();
        assert_eq!(
            load_session_with(
                &snapshot,
                "selected",
                &crate::database::state_io::configured_sessions_root()
            )
            .unwrap(),
            Some(expected)
        );
        assert_eq!(
            load_session_with(
                &snapshot,
                "missing",
                &crate::database::state_io::configured_sessions_root()
            )
            .unwrap(),
            None
        );
    }
}
