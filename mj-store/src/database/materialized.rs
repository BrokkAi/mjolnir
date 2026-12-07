use super::*;

/// Load a session's whole projection, transcript and all.
///
/// Crate-private on purpose. The cost of this call is everything that has ever
/// happened in the conversation, and the callers that made that a visible
/// problem — the runtime poll and the resume reply — were both outside this
/// crate. What they wanted was [`load_materialized_projection_tail`]; what
/// they reached for was this, because it was public and its name did not say
/// otherwise. The remaining caller owns a live projection and genuinely needs
/// all of it.
pub fn load_materialized_session(session_id: &str) -> Result<Option<MaterializedSession>> {
    load_materialized_session_from(&database_path(), session_id)
}

#[derive(Debug)]
pub struct ProjectionSupersededError {
    pub session_id: String,
    pub expected_generation: u64,
    pub durable_generation: u64,
}

impl std::fmt::Display for ProjectionSupersededError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(
            f,
            "projection for {} was superseded (expected generation {}, durable generation {})",
            self.session_id, self.expected_generation, self.durable_generation
        )
    }
}
impl std::error::Error for ProjectionSupersededError {}

pub(super) fn generation_with(connection: &Connection, session_id: &str) -> Result<u64> {
    generation_if_present_with(connection, session_id)?
        .with_context(|| format!("missing projection for {session_id}"))
}

pub(super) fn generation_if_present_with(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<u64>> {
    Ok(connection
        .query_row(
            "SELECT projection_generation FROM materialized_sessions WHERE session_id=?1",
            [session_id],
            |row| row.get(0),
        )
        .optional()?)
}

fn check_generation(connection: &Connection, session_id: &str, expected: u64) -> Result<()> {
    let durable = generation_with(connection, session_id)?;
    if durable != expected {
        return Err(ProjectionSupersededError {
            session_id: session_id.to_owned(),
            expected_generation: expected,
            durable_generation: durable,
        }
        .into());
    }
    Ok(())
}

pub fn read_projection_generation(session_id: &str) -> Result<u64> {
    let mut reader = open_reader(&database_path())?;
    let tx = reader.transaction()?;
    generation_with(&tx, session_id)
}

pub fn read_projection_generation_if_present(session_id: &str) -> Result<Option<u64>> {
    let mut reader = open_reader(&database_path())?;
    let tx = reader.transaction()?;
    generation_if_present_with(&tx, session_id)
}

pub fn load_materialized_session_with_generation(
    session_id: &str,
) -> Result<Option<(MaterializedSession, u64)>> {
    let mut reader = open_reader(&database_path())?;
    let tx = reader.transaction()?;
    let Some(projection) = load_materialized_session_with(&tx, session_id)? else {
        return Ok(None);
    };
    Ok(Some((projection, generation_with(&tx, session_id)?)))
}

pub fn advance_projection_generation_if_frontier(
    session_id: &str,
    expected_ordinal: u64,
    expected_digest: &str,
    replace_queue: Option<&[MaterializedQueuedPrompt]>,
) -> Result<bool> {
    let session_id = session_id.to_owned();
    let expected_digest = expected_digest.to_owned();
    let replace_queue = replace_queue.map(<[_]>::to_vec);
    submit_database_write(
        "advance projection generation if frontier matches",
        move |connection| {
            let tx =
                connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
            let matched = advance_projection_generation_if_frontier_with(
                &tx,
                &session_id,
                expected_ordinal,
                &expected_digest,
                replace_queue.as_deref(),
            )?;
            tx.commit()?;
            Ok(matched)
        },
    )
}

pub(super) fn advance_projection_generation_if_frontier_with(
    tx: &Transaction<'_>,
    session_id: &str,
    expected_ordinal: u64,
    expected_digest: &str,
    replace_queue: Option<&[MaterializedQueuedPrompt]>,
) -> Result<bool> {
    let changed = tx.execute(
        "UPDATE materialized_sessions SET projection_generation = projection_generation + 1 WHERE session_id=?1 AND applied_event_ordinal=?2 AND applied_event_digest=?3",
        rusqlite::params![session_id, expected_ordinal, expected_digest],
    )?;
    if changed == 0 {
        return Ok(false);
    }
    if let Some(queued) = replace_queue {
        replace_materialized_queue(tx, session_id, queued)?;
    }
    Ok(true)
}

/// The worker-reported steering state at the projection frontier. Present only
/// when a projection page committed the state for that exact frontier; an
/// older or missing row leaves the caller to fall back to its recovery copy.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProjectedSteering {
    pub through_ordinal: u64,
    pub through_digest: String,
    pub steering: Option<mj_core::relay::SteeringOperation>,
}

pub fn load_session_steering(session_id: &str) -> Result<Option<ProjectedSteering>> {
    load_session_steering_from(&database_path(), session_id)
}

pub(super) fn load_session_steering_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<ProjectedSteering>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    read_session_steering(&connection, session_id)
}

fn read_session_steering(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<ProjectedSteering>> {
    let Some((through_ordinal, through_digest, steering_json)) = connection
        .query_row(
            "SELECT through_ordinal, through_digest, steering_json
             FROM session_steering WHERE session_id = ?1",
            [session_id],
            |row| {
                Ok((
                    row.get::<_, u64>(0)?,
                    row.get::<_, String>(1)?,
                    row.get::<_, String>(2)?,
                ))
            },
        )
        .optional()?
    else {
        return Ok(None);
    };
    // The sidecar is advisory: a value this build cannot read (a newer status,
    // or storage damage) leaves the state unknown so the caller falls back to
    // its recovery copy instead of failing the repair.
    let steering = match serde_json::from_str(&steering_json) {
        Ok(steering) => steering,
        Err(error) => {
            tracing::warn!(session_id, %error, "ignoring unreadable projected steering state");
            return Ok(None);
        }
    };
    Ok(Some(ProjectedSteering {
        through_ordinal,
        through_digest,
        steering,
    }))
}

/// Load only the projection fields needed by dashboard session summaries.
/// Transcript bodies for tools, plans, thoughts, and old messages stay in
/// SQLite, which keeps dashboard startup independent of transcript size.
pub fn load_materialized_session_summary(
    session_id: &str,
) -> Result<Option<MaterializedSessionSummary>> {
    load_materialized_session_summary_from(&database_path(), session_id)
}

/// Load durable activity for every materialized session so startup does not read transcripts.
pub fn load_materialized_activity()
-> Result<BTreeMap<String, (Option<i64>, MaterializedExecutionState)>> {
    load_materialized_activity_from(&database_path())
}

pub(super) fn load_materialized_activity_from(
    path: &Path,
) -> Result<BTreeMap<String, (Option<i64>, MaterializedExecutionState)>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let mut statement = connection.prepare(
        "SELECT session_id, last_activity_at_ms, execution_state, running_started_at_ms
         FROM materialized_sessions",
    )?;
    let rows = statement
        .query_map([], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, Option<i64>>(1)?,
                row.get::<_, String>(2)?,
                row.get::<_, Option<i64>>(3)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;

    rows.into_iter()
        .map(
            |(session_id, last_activity_at_ms, execution_state, running_started_at_ms)| {
                Ok((
                    session_id,
                    (
                        last_activity_at_ms,
                        parse_materialized_execution(&execution_state, running_started_at_ms)?,
                    ),
                ))
            },
        )
        .collect()
}

pub(super) fn load_materialized_session_summary_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<MaterializedSessionSummary>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let row = connection
        .query_row(
            "SELECT applied_event_ordinal, last_activity_at_ms, execution_state,
                    running_started_at_ms, session_title
             FROM materialized_sessions WHERE session_id = ?1",
            [session_id],
            |row| {
                Ok((
                    row.get::<_, u64>(0)?,
                    row.get::<_, Option<i64>>(1)?,
                    row.get::<_, String>(2)?,
                    row.get::<_, Option<i64>>(3)?,
                    row.get::<_, Option<String>>(4)?,
                ))
            },
        )
        .optional()?;
    let Some((
        applied_event_ordinal,
        last_activity_at_ms,
        execution,
        running_started_at_ms,
        session_title,
    )) = row
    else {
        return Ok(None);
    };

    #[cfg(test)]
    super::tests::after_materialized_frontier_read();
    // `/clear` starts a new conversation; the summary describes only that
    // conversation, never the one before the boundary.
    let conversation_start = last_materialized_context_boundary(&connection, session_id)?;
    let last_user_message = last_materialized_user_message(&connection, session_id)?
        .filter(|(position, _)| conversation_start.is_none_or(|start| *position > start));
    let last_agent_message = last_materialized_agent_message_in(
        &connection,
        session_id,
        conversation_start.unwrap_or(0),
        None,
        None,
    )?;
    let last_agent_message_follows_last_user =
        last_agent_message
            .as_ref()
            .is_some_and(|(agent_position, _)| {
                last_user_message
                    .as_ref()
                    .is_none_or(|(user_position, _)| agent_position > user_position)
            });
    let (agent_message_latest_content_ordinals, interruption_event_ordinals) =
        read_materialized_unread_ordinals(&connection, session_id)?;

    Ok(Some(MaterializedSessionSummary {
        session_id: session_id.to_owned(),
        applied_event_ordinal,
        last_activity_at_ms,
        execution: parse_materialized_execution(&execution, running_started_at_ms)?,
        session_title,
        last_agent_message: last_agent_message.map(|(_, message)| message),
        last_user_message: last_user_message.map(|(_, message)| message),
        last_agent_message_follows_last_user,
        agent_message_latest_content_ordinals,
        interruption_event_ordinals,
    }))
}

/// Read the summary's ordinal facts without deserializing transcript bodies.
fn read_materialized_unread_ordinals(
    connection: &Connection,
    session_id: &str,
) -> Result<(Vec<u64>, Vec<u64>)> {
    let mut ordinal_statement = connection.prepare(
        "SELECT latest_content_event_ordinal
         FROM materialized_transcript_items
         WHERE session_id = ?1
           AND latest_content_event_ordinal IS NOT NULL
           AND EXISTS (
               SELECT 1 FROM json_each(
                   CASE
                       WHEN latest_content_event_ordinal IS NOT NULL
                           AND json_valid(body_json)
                       THEN body_json
                       ELSE '{}'
                   END,
                   '$.chunks'
               ) AS chunk
               WHERE json_extract(chunk.value, '$.content.type') IS NOT NULL
                 AND (
                     json_extract(chunk.value, '$.content.type') <> 'text'
                     OR trim(coalesce(json_extract(chunk.value, '$.content.text'), '')) <> ''
                 )
           )
         ORDER BY position, stable_id",
    )?;
    let agent_message_latest_content_ordinals = ordinal_statement
        .query_map([session_id], |row| row.get::<_, u64>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let restart_pattern = format!("{}*", mj_core::transcript::WORK_INTERRUPTED_ITEM_PREFIX);
    let mut restart_statement = connection.prepare(
        "SELECT position
         FROM materialized_transcript_items
         WHERE session_id = ?1 AND stable_id GLOB ?2
         ORDER BY position, stable_id",
    )?;
    let mut interruption_event_ordinals = restart_statement
        .query_map((session_id, restart_pattern), |row| row.get::<_, u64>(0))?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let outcome: Option<String> = connection.query_row(
        "SELECT last_turn_outcome_json FROM materialized_sessions WHERE session_id = ?1",
        [session_id],
        |row| row.get(0),
    )?;
    if let Some(ordinal) = outcome
        .map(|json| deserialize_turn_outcome(&json))
        .transpose()?
        .as_ref()
        .and_then(MaterializedTurnOutcome::interruption_ordinal)
    {
        interruption_event_ordinals.push(ordinal);
    }
    interruption_event_ordinals.sort_unstable();
    interruption_event_ordinals.dedup();

    Ok((
        agent_message_latest_content_ordinals,
        interruption_event_ordinals,
    ))
}

fn read_latest_unread_event_ordinal(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<u64>> {
    let (agent, interruptions) = read_materialized_unread_ordinals(connection, session_id)?;
    Ok(agent.into_iter().chain(interruptions).max())
}

/// The oldest visible user message, which is where a session's provisional
/// title comes from. It sits at the head of the transcript, so a projection
/// loaded as a tail cannot find it by scanning; this reads it directly.
pub(super) fn first_materialized_user_message(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<(u64, String)>> {
    materialized_user_message(connection, session_id, true)
}

pub(super) fn last_materialized_user_message(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<(u64, String)>> {
    materialized_user_message(connection, session_id, false)
}

pub(super) fn materialized_user_message(
    connection: &Connection,
    session_id: &str,
    oldest_first: bool,
) -> Result<Option<(u64, String)>> {
    let mut statement = connection.prepare(if oldest_first {
        "SELECT position, body_json
         FROM materialized_transcript_items
         WHERE session_id = ?1
           AND json_extract(
               CASE
                   WHEN stable_id GLOB 'user:*' OR stable_id GLOB 'user-*'
                   THEN body_json
                   ELSE '{}'
               END,
               '$.kind'
           ) = 'user'
         ORDER BY position, stable_id"
    } else {
        "SELECT position, body_json
         FROM materialized_transcript_items
         WHERE session_id = ?1
           AND json_extract(
               CASE
                   WHEN stable_id GLOB 'user:*' OR stable_id GLOB 'user-*'
                   THEN body_json
                   ELSE '{}'
               END,
               '$.kind'
           ) = 'user'
         ORDER BY position DESC, stable_id DESC"
    })?;
    let rows = statement.query_map([session_id], |row| {
        Ok((row.get::<_, u64>(0)?, row.get::<_, String>(1)?))
    })?;
    for row in rows {
        let (position, body_json) = row?;
        let body: TranscriptBody = serde_json::from_str(&body_json)
            .with_context(|| format!("parse materialized user message for session {session_id}"))?;
        let TranscriptBody::User { content } = body else {
            continue;
        };
        let text = mj_core::transcript::materialized_content_text(&content);
        if !text.trim().is_empty() {
            return Ok(Some((position, text)));
        }
    }
    Ok(None)
}

/// Where the newest `/clear` boundary sits, if the session has one.
pub(super) fn last_materialized_context_boundary(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<u64>> {
    Ok(connection.query_row(
        "SELECT MAX(position) FROM materialized_transcript_items
         WHERE session_id = ?1 AND stable_id GLOB ?2",
        params![
            session_id,
            format!("{}*", mj_core::archive::CONTEXT_BOUNDARY_PREFIX)
        ],
        |row| row.get::<_, Option<u64>>(0),
    )?)
}

/// SQL form of `TranscriptItem::is_turn_start`: a user prompt (a user item
/// that is not an elicitation reply) or a harness-started turn marker. Every
/// store query that finds turn boundaries uses this, so loaded windows agree
/// with `ProjectionWindow::trim`.
fn turn_start_sql() -> String {
    format!(
        "(stable_id GLOB '{}*' OR (stable_id NOT GLOB '{}*' AND item_kind='user'))",
        mj_core::transcript::HARNESS_TURN_ITEM_PREFIX,
        mj_core::transcript::ELICITATION_REPLY_ITEM_PREFIX,
    )
}

/// Where the newest turn began: a user message, or the marker for a turn the
/// harness started on its own. This is the recovery boundary; it reads a
/// position only, scanning back from the newest item.
pub(super) fn last_materialized_turn_start(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<u64>> {
    Ok(connection
        .query_row(
            &format!(
                "SELECT position FROM materialized_transcript_items
                 WHERE session_id = ?1 AND {}
                 ORDER BY position DESC, stable_id DESC
                 LIMIT 1",
                turn_start_sql()
            ),
            params![session_id],
            |row| row.get::<_, u64>(0),
        )
        .optional()?)
}

/// The newest nonempty agent message inside one turn, flattened to text.
///
/// The turn is a span, not a starting point. A harness can put an agent
/// message in the transcript after the turn it answered has ended — a resume
/// notice is one — and reading everything after the turn's start would return
/// that notice as the turn's answer.
pub(super) fn last_materialized_agent_message_within(
    connection: &Connection,
    session_id: &str,
    after_position: u64,
    through_position: u64,
) -> Result<Option<String>> {
    Ok(last_materialized_agent_message_in(
        connection,
        session_id,
        after_position,
        Some(through_position),
        None,
    )?
    .map(|(_, text)| text))
}

pub(super) fn last_materialized_agent_message_in(
    connection: &Connection,
    session_id: &str,
    after_position: u64,
    through_position: Option<u64>,
    through_ordinal: Option<u64>,
) -> Result<Option<(u64, String)>> {
    let Some(item) = last_materialized_agent_item_in(
        connection,
        session_id,
        after_position,
        through_position,
        through_ordinal,
    )?
    else {
        return Ok(None);
    };
    let position = item.position;
    let TranscriptBody::Agent { chunks, .. } = item.body else {
        return Ok(None);
    };
    let text = mj_core::transcript::materialized_chunks_text(&chunks);
    Ok((!text.trim().is_empty()).then_some((position, text)))
}

fn last_materialized_agent_item_in(
    connection: &Connection,
    session_id: &str,
    after_position: u64,
    through_position: Option<u64>,
    through_ordinal: Option<u64>,
) -> Result<Option<TranscriptItem>> {
    let row = connection
        .query_row(
            "SELECT stable_id, position, latest_content_event_ordinal, created_at_ms, last_changed_at_ms, body_json
             FROM materialized_transcript_items
             WHERE session_id = ?1
               AND position > ?2
               AND (?3 IS NULL OR position <= ?3)
               AND (?4 IS NULL OR latest_content_event_ordinal <= ?4)
               AND latest_content_event_ordinal IS NOT NULL
               AND EXISTS (
                   SELECT 1 FROM json_each(
                       CASE
                           WHEN latest_content_event_ordinal IS NOT NULL
                               AND json_valid(body_json)
                           THEN body_json
                           ELSE '{}'
                       END,
                       '$.chunks'
                   ) AS chunk
                   WHERE json_extract(chunk.value, '$.content.type') IS NOT NULL
                     AND (
                         json_extract(chunk.value, '$.content.type') <> 'text'
                         OR trim(coalesce(json_extract(chunk.value, '$.content.text'), '')) <> ''
                     )
               )
             ORDER BY position DESC, stable_id DESC
             LIMIT 1",
            params![
                session_id,
                after_position,
                through_position,
                through_ordinal
            ],
            |row| Ok((
                row.get::<_, String>(0)?,
                row.get::<_, u64>(1)?,
                row.get::<_, Option<u64>>(2)?,
                row.get::<_, i64>(3)?,
                row.get::<_, i64>(4)?,
                row.get::<_, String>(5)?,
            )),
        )
        .optional()?;
    row.map(
        |(
            stable_id,
            position,
            latest_content_event_ordinal,
            created_at_ms,
            last_changed_at_ms,
            body,
        )| {
            Ok(TranscriptItem {
                stable_id,
                position,
                latest_content_event_ordinal,
                created_at_ms,
                last_changed_at_ms,
                body: decode_transcript_body(&body, session_id)?,
            })
        },
    )
    .transpose()
}

/// Execution state, the running turn, and the last finished turn's outcome.
pub type MaterializedTurnState = (
    MaterializedExecutionState,
    Option<MaterializedTurn>,
    Option<MaterializedTurnOutcome>,
);

/// Where a session stands turn by turn: what is running now, and how the last
/// finished prompt ended. Returns `None` when the session has no projection
/// row. The API's wait loop reads this for sessions whose actor is gone.
pub fn load_materialized_turn_outcome(session_id: &str) -> Result<Option<MaterializedTurnState>> {
    load_materialized_turn_outcome_from(&database_path(), session_id)
}

pub type MaterializedTurnWithQueue = (
    MaterializedTurnState,
    Vec<String>,
    Option<mj_core::event_outcome::CommandResult>,
);

/// Read the turn and its queued continuations from the same committed projection.
pub fn load_materialized_turn_with_queue(
    session_id: &str,
) -> Result<Option<MaterializedTurnWithQueue>> {
    load_materialized_turn_with_queue_from(&database_path(), session_id)
}

pub(super) fn load_materialized_turn_with_queue_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<MaterializedTurnWithQueue>> {
    let mut reader = open_reader(path)?;
    let transaction = reader.transaction_with_behavior(rusqlite::TransactionBehavior::Deferred)?;
    let Some((state, result)) =
        read_materialized_turn_and_command_result(&transaction, session_id)?
    else {
        return Ok(None);
    };
    let queued_command_ids = read_materialized_queued_command_ids(&transaction, session_id)?;
    Ok(Some((state, queued_command_ids, result)))
}

/// Reconcile a replayed input after the worker has collected its command ledger.
/// Queued, active and historical turns are read from one projection transaction.
pub fn load_prompt_acceptance(session_id: &str, command_id: &str) -> Result<Option<u64>> {
    let mut reader = open_reader(&database_path())?;
    let connection = reader.transaction()?;
    prompt_acceptance_in(&connection, session_id, command_id)
}

/// What the projection says about a command, judged against a worker snapshot.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PromptReceipt {
    /// The projection has not applied events through the snapshot's ordinal, so
    /// it cannot say whether the command was accepted.
    Behind,
    /// The projection is caught up and has no record of the command.
    Absent,
    Accepted(u64),
}

/// [`load_prompt_acceptance`] for a caller that holds a live worker snapshot at
/// event ordinal `through`. The projection applies a page's turn rows and its
/// `applied_event_ordinal` in one transaction (`apply_projection_page`), so a
/// projection at or past `through` has every turn the snapshot has, and one
/// behind it may not. Both reads share one reader transaction.
pub fn load_prompt_receipt_through(
    session_id: &str,
    command_id: &str,
    through: u64,
) -> Result<PromptReceipt> {
    load_prompt_receipt_through_from(&database_path(), session_id, command_id, through)
}

/// The event ordinal the projection has applied, for a caller that waits for
/// it to reach a worker snapshot's ordinal. `None` when the session has no
/// projection row.
pub fn load_projection_applied_ordinal(session_id: &str) -> Result<Option<u64>> {
    let connection = open_reader(&database_path())?;
    Ok(connection
        .query_row(
            "SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1",
            [session_id],
            |row| row.get(0),
        )
        .optional()?)
}

fn load_prompt_receipt_through_from(
    path: &Path,
    session_id: &str,
    command_id: &str,
    through: u64,
) -> Result<PromptReceipt> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let applied: Option<u64> = connection
        .query_row(
            "SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1",
            [session_id],
            |row| row.get(0),
        )
        .optional()?;
    if applied.is_none_or(|applied| applied < through) {
        return Ok(PromptReceipt::Behind);
    }
    Ok(
        match prompt_acceptance_in(&connection, session_id, command_id)? {
            Some(ordinal) => PromptReceipt::Accepted(ordinal),
            None => PromptReceipt::Absent,
        },
    )
}

fn prompt_acceptance_in(
    connection: &Connection,
    session_id: &str,
    command_id: &str,
) -> Result<Option<u64>> {
    if let Some(fields) = read_materialized_session_fields(connection, session_id)? {
        if let Some(turn) = fields
            .active_turn
            .filter(|turn| turn.command_id == command_id)
        {
            return turn
                .accepted_ordinal
                .map(Some)
                .context("accepted prompt has no acceptance ordinal");
        }
        if let Some(turn) = fields
            .last_turn_outcome
            .filter(|turn| turn.command_id == command_id)
        {
            return turn
                .accepted_ordinal
                .map(Some)
                .context("completed prompt has no acceptance ordinal");
        }
    }
    let ordinal: Option<u64> = connection.query_row(
        "SELECT accepted_ordinal FROM materialized_queued_prompts WHERE session_id=?1 AND command_id=?2
         UNION ALL SELECT json_extract(body, '$.accepted_ordinal') FROM session_turn_usage
         WHERE session_id=?1 AND command_id=?2 LIMIT 1",
        params![session_id, command_id], |row| row.get(0),
    ).optional()?.flatten();
    if ordinal.is_some() {
        return Ok(ordinal);
    }
    let started: bool = connection.query_row(
        "SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id IN (?2, ?3))",
        params![session_id, format!("user:{command_id}"), format!("{}{command_id}", mj_core::archive::CONTEXT_BOUNDARY_PREFIX)], |row| row.get(0),
    )?;
    ensure!(
        !started,
        "input was delivered but its acceptance ordinal is unavailable; refusing to send it twice"
    );
    Ok(None)
}

/// The newest agent message whose content was complete at event ordinal
/// `through`: what a ReadThrough notification dismissal names. One query, so
/// the bound and the read are one decision and a newer reply cannot answer for
/// an older card.
pub fn load_materialized_agent_message_through(
    session_id: &str,
    through: u64,
) -> Result<Option<String>> {
    let connection = open_reader(&database_path())?;
    Ok(
        last_materialized_agent_message_in(&connection, session_id, 0, None, Some(through))?
            .map(|(_, text)| text),
    )
}

pub fn load_materialized_agent_item_through(
    session_id: &str,
    through: u64,
) -> Result<Option<TranscriptItem>> {
    let mut reader = open_reader(&database_path())?;
    let connection = reader.transaction()?;
    materialized_agent_item_through(&connection, session_id, through)
}

/// The newest agent message of the turn that completed at `through`, bounded
/// to that turn: a turn that left no text has none, never an earlier turn's.
/// Every reader of a notification entry without a message id asks this.
pub fn materialized_agent_item_through(
    connection: &Connection,
    session_id: &str,
    through: u64,
) -> Result<Option<TranscriptItem>> {
    let historical_start: Option<u64> = connection
        .query_row(
            "SELECT turn_start_position FROM session_turn_usage
             WHERE session_id = ?1 AND completed_ordinal = ?2",
            params![session_id, through],
            |row| row.get::<_, Option<u64>>(0),
        )
        .optional()?
        .flatten();
    let start = match historical_start {
        Some(start) => Some(start),
        // Restoring a canonical snapshot can supply a last outcome without
        // its historical usage row. Its completion must match exactly too.
        None => read_materialized_turn_state(connection, session_id)?
            .and_then(|(_, _, last)| last)
            .filter(|turn| turn.completed_ordinal == through)
            .and_then(|turn| turn.turn_start_position),
    };
    let Some(start) = start else {
        return Ok(None);
    };
    last_materialized_agent_item_in(connection, session_id, start, Some(through), Some(through))
}

/// Whether the stored projection holds a transcript item with this stable id.
/// A prompt's item appears when the prompt starts, so this tells a started
/// prompt from one that was only queued.
/// Exact primary-key lookup; the runtime tail need not contain this message.
pub fn load_materialized_transcript_item(
    session_id: &str,
    stable_id: &str,
) -> Result<Option<TranscriptItem>> {
    let connection = open_reader(&database_path())?;
    let row = connection.query_row(
        "SELECT position, latest_content_event_ordinal, created_at_ms, last_changed_at_ms, body_json
         FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2",
        params![session_id, stable_id],
        |row| Ok((row.get::<_, u64>(0)?, row.get::<_, Option<u64>>(1)?, row.get::<_, i64>(2)?, row.get::<_, i64>(3)?, row.get::<_, String>(4)?)),
    ).optional()?;
    row.map(
        |(position, latest_content_event_ordinal, created_at_ms, last_changed_at_ms, body)| {
            Ok(TranscriptItem {
                stable_id: stable_id.to_owned(),
                position,
                latest_content_event_ordinal,
                created_at_ms,
                last_changed_at_ms,
                body: decode_transcript_body(&body, session_id)?,
            })
        },
    )
    .transpose()
}

pub fn materialized_transcript_item_exists(session_id: &str, stable_id: &str) -> Result<bool> {
    let connection = open_reader(&database_path())?;
    Ok(connection.query_row(
        "SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2)",
        params![session_id, stable_id],
        |row| row.get(0),
    )?)
}

pub(super) fn load_materialized_turn_outcome_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<MaterializedTurnState>> {
    let connection = open_reader(path)?;
    read_materialized_turn_state(&connection, session_id)
}

/// Turn observation does not need configuration, forms, or transcript bodies.
pub(super) fn read_materialized_turn_state(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<MaterializedTurnState>> {
    let row = connection.query_row(
        "SELECT execution_state, running_started_at_ms, active_turn_json, last_turn_outcome_json
         FROM materialized_sessions WHERE session_id=?1",
        [session_id],
        |row| Ok((row.get::<_, String>(0)?, row.get::<_, Option<i64>>(1)?,
                  row.get::<_, Option<String>>(2)?, row.get::<_, Option<String>>(3)?)),
    ).optional()?;
    let Some((execution, started, active, last)) = row else {
        return Ok(None);
    };
    Ok(Some((
        parse_materialized_execution(&execution, started)?,
        active
            .as_deref()
            .map(serde_json::from_str)
            .transpose()
            .with_context(|| format!("parse active turn for session {session_id}"))?,
        last.as_deref()
            .map(deserialize_turn_outcome)
            .transpose()
            .with_context(|| format!("parse last turn outcome for session {session_id}"))?,
    )))
}

pub(super) fn read_materialized_turn_and_command_result(
    connection: &Connection,
    session_id: &str,
) -> Result<
    Option<(
        MaterializedTurnState,
        Option<mj_core::event_outcome::CommandResult>,
    )>,
> {
    let row = connection.query_row(
        "SELECT execution_state, running_started_at_ms, active_turn_json, last_turn_outcome_json, last_command_result_json
         FROM materialized_sessions WHERE session_id=?1",
        [session_id],
        |row| Ok((row.get::<_, String>(0)?, row.get::<_, Option<i64>>(1)?,
                  row.get::<_, Option<String>>(2)?, row.get::<_, Option<String>>(3)?, row.get::<_, Option<String>>(4)?)),
    ).optional()?;
    let Some((execution, started, active, last, command)) = row else {
        return Ok(None);
    };
    Ok(Some((
        (
            parse_materialized_execution(&execution, started)?,
            active
                .as_deref()
                .map(serde_json::from_str)
                .transpose()
                .with_context(|| format!("parse active turn for session {session_id}"))?,
            last.as_deref()
                .map(deserialize_turn_outcome)
                .transpose()
                .with_context(|| format!("parse last turn outcome for session {session_id}"))?,
        ),
        command.as_deref().map(serde_json::from_str).transpose()?,
    )))
}

/// The answer a session's last finished turn ended with.
///
/// This is what a finished child session reports back to the agent that
/// delegated to it, so it has to be that turn's own last agent message. The
/// session-wide last agent message is not the same thing: a harness records
/// messages of its own outside any turn, and a resume notice arriving after
/// the child finished would then stand in for the child's report.
///
/// `None` means the session has no projection row, or no finished turn whose
/// span is recorded, and the caller decides what to show instead.
pub fn load_materialized_finished_turn_message(session_id: &str) -> Result<Option<String>> {
    load_materialized_finished_turn_message_from(&database_path(), session_id)
}

/// Read report text within the turn bounds that decided completion,
/// even if the child has started another turn since that observation.
pub fn load_child_answer_messages(
    children: &[(String, Option<(u64, u64)>)],
) -> Result<BTreeMap<String, Option<String>>> {
    let mut reader = open_reader(&database_path())?;
    let connection = reader.transaction()?;
    children
        .iter()
        .map(|(id, span)| {
            let finished = span
                .map(|(start, end)| {
                    last_materialized_agent_message_within(&connection, id, start, end)
                })
                .transpose()?
                .flatten();
            Ok((id.clone(), finished))
        })
        .collect()
}

pub(super) fn load_materialized_finished_turn_message_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<String>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let Some(fields) = read_materialized_session_fields(&connection, session_id)? else {
        return Ok(None);
    };
    let Some(turn) = fields.last_turn_outcome else {
        return Ok(None);
    };
    let Some(start_position) = turn.turn_start_position else {
        return Ok(None);
    };
    last_materialized_agent_message_within(
        &connection,
        session_id,
        start_position,
        turn.completed_ordinal,
    )
}

/// Summarize the turn that ran from `turn_start_position` to
/// `turn_completed_position`.
///
/// Both bounds come from the turn's own record: a transcript item's position
/// and a completed turn's `completed_ordinal` are the same relay ordinal, so
/// the completion ordinal is the last position the turn can own. Anything the
/// session records afterwards belongs to no turn, or to the next one.
pub fn load_materialized_turn_summary(
    session_id: &str,
    turn_start_position: u64,
    turn_completed_position: u64,
) -> Result<TurnSummary> {
    load_materialized_turn_summary_from(
        &database_path(),
        session_id,
        turn_start_position,
        turn_completed_position,
    )
}

pub(super) fn load_materialized_turn_summary_from(
    path: &Path,
    session_id: &str,
    turn_start_position: u64,
    turn_completed_position: u64,
) -> Result<TurnSummary> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let turn_number = connection.query_row(
        "SELECT COUNT(*)
         FROM materialized_transcript_items
         WHERE session_id = ?1
           AND position <= ?3
           AND (
               stable_id GLOB ?2
               OR json_extract(
                   CASE
                       WHEN stable_id GLOB 'user:*' OR stable_id GLOB 'user-*'
                       THEN body_json
                       ELSE '{}'
                   END,
                   '$.kind'
               ) = 'user'
           )",
        params![
            session_id,
            format!("{}*", mj_core::transcript::HARNESS_TURN_ITEM_PREFIX),
            turn_start_position
        ],
        |row| row.get::<_, u64>(0),
    )?;
    let (turn_started_at_ms, last_changed_at_ms) = connection.query_row(
        "SELECT COALESCE(MIN(created_at_ms), 0), COALESCE(MAX(last_changed_at_ms), 0)
         FROM materialized_transcript_items
         WHERE session_id = ?1 AND position >= ?2 AND position <= ?3",
        params![session_id, turn_start_position, turn_completed_position],
        |row| Ok((row.get::<_, i64>(0)?, row.get::<_, i64>(1)?)),
    )?;
    let final_message = last_materialized_agent_message_within(
        &connection,
        session_id,
        turn_start_position,
        turn_completed_position,
    )?;
    let tool_calls = connection.query_row(
        "SELECT COUNT(*)
         FROM materialized_transcript_items
         WHERE session_id = ?1 AND position >= ?2 AND position <= ?3
           AND item_kind = 'tool'",
        params![session_id, turn_start_position, turn_completed_position],
        |row| row.get::<_, u64>(0),
    )?;
    Ok(TurnSummary {
        turn_number,
        turn_started_at_ms,
        last_changed_at_ms,
        final_message,
        tool_calls,
    })
}

pub fn load_materialized_transcript_filtered(
    session_id: &str,
    after_seq: u64,
    limit: usize,
    roles: Vec<mj_core::transcript::TranscriptRole>,
    finished_only: bool,
) -> Result<Option<TranscriptPage>> {
    load_materialized_transcript_filtered_from(
        &database_path(),
        session_id,
        after_seq,
        limit,
        roles,
        finished_only,
    )
}

/// Join parked output for presentation without changing stored bodies or page boundaries.
pub(super) fn hydrate_terminal_outputs(
    connection: &Connection,
    session_id: &str,
    items: &mut [Arc<TranscriptItem>],
) -> Result<()> {
    let held = mj_core::transcript::TerminalOutputs::of(items.iter().map(AsRef::as_ref));
    let ids = held
        .referenced_terminal_ids()
        .map(|id| format!("terminal:{id}"))
        .collect::<std::collections::BTreeSet<_>>();
    if ids.is_empty() {
        return Ok(());
    }
    let mut context = Vec::new();
    let mut statement = connection.prepare(
        "SELECT body_json FROM materialized_transcript_items WHERE session_id=?1 AND stable_id=?2",
    )?;
    for id in ids {
        let body: Option<String> = statement
            .query_row(params![session_id, id], |row| row.get(0))
            .optional()?;
        if let Some(body) = body {
            context.push(TranscriptItem {
                stable_id: id,
                position: 0,
                latest_content_event_ordinal: None,
                created_at_ms: 0,
                last_changed_at_ms: 0,
                body: decode_transcript_body(&body, session_id)?,
            });
        }
    }
    let outputs = mj_core::transcript::TerminalOutputs::of(
        items.iter().map(AsRef::as_ref).chain(context.iter()),
    );
    let joined = items
        .iter()
        .map(|item| outputs.for_tool(&item.stable_id).into_owned())
        .collect::<Vec<_>>();
    for (item, records) in items.iter_mut().zip(joined) {
        if matches!(item.body, TranscriptBody::Tool { .. }) {
            let TranscriptBody::Tool {
                terminal_outputs, ..
            } = &mut Arc::make_mut(item).body
            else {
                unreachable!()
            };
            *terminal_outputs = records;
        }
    }
    Ok(())
}

const FILTERED_TRANSCRIPT_MATCH: &str = "session_id = ?1 AND update_ordinal > ?2
    AND (json_array_length(?4) = 0 OR item_kind IN (SELECT value FROM json_each(?4)))
    AND (?5 = 0 OR (settled = 1 AND (?6 IS NULL OR update_ordinal < ?6)))";

fn filtered_transcript_page_sql() -> String {
    format!(
        "SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json
         FROM materialized_transcript_items
         WHERE {FILTERED_TRANSCRIPT_MATCH}
           AND update_ordinal <= (
               SELECT MAX(update_ordinal) FROM (
                   SELECT update_ordinal FROM materialized_transcript_items
                   WHERE {FILTERED_TRANSCRIPT_MATCH}
                   ORDER BY update_ordinal, position, stable_id LIMIT ?3
               )
           )
         ORDER BY update_ordinal, position, stable_id"
    )
}

pub(super) fn load_materialized_transcript_filtered_from(
    path: &Path,
    session_id: &str,
    after_seq: u64,
    limit: usize,
    roles: Vec<mj_core::transcript::TranscriptRole>,
    finished_only: bool,
) -> Result<Option<TranscriptPage>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let Some(fields) = read_materialized_session_fields(&connection, session_id)? else {
        return Ok(None);
    };
    let role_kinds: Vec<_> = if finished_only {
        vec!["agent"]
    } else {
        roles.iter().map(|role| role.storage_kind()).collect()
    };
    let role_kinds_json = serde_json::to_string(&role_kinds)?;
    let open_agent_seq = if finished_only {
        connection.query_row(
            "SELECT MIN(update_ordinal) FROM materialized_transcript_items
             WHERE session_id = ?1 AND update_ordinal > ?2 AND item_kind = 'agent' AND settled = 0",
            params![session_id, after_seq],
            |row| row.get::<_, Option<u64>>(0),
        )?
    } else {
        None
    };
    let page_sql = filtered_transcript_page_sql();
    let mut statement = connection.prepare(&page_sql)?;
    let rows = statement
        .query_map(
            params![
                session_id,
                after_seq,
                limit.clamp(1, 1000) as i64,
                role_kinds_json,
                i64::from(finished_only),
                open_agent_seq,
            ],
            |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, u64>(1)?,
                    row.get::<_, Option<u64>>(2)?,
                    row.get::<_, i64>(3)?,
                    row.get::<_, i64>(4)?,
                    row.get::<_, String>(5)?,
                ))
            },
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut items = rows
        .into_iter()
        .map(
            |(
                stable_id,
                position,
                latest_content_event_ordinal,
                created_at_ms,
                last_changed_at_ms,
                body_json,
            )| {
                Ok(Arc::new(TranscriptItem {
                    stable_id,
                    position,
                    latest_content_event_ordinal,
                    created_at_ms,
                    last_changed_at_ms,
                    body: decode_transcript_body(&body_json, session_id)?,
                }))
            },
        )
        .collect::<Result<Vec<_>>>()?;
    // A sequence is indivisible as a cursor. Preserve the historical stable-ID
    // order within each tie while reading both ranges in index order.
    items.sort_by(|a, b| (a.seq(), &a.stable_id).cmp(&(b.seq(), &b.stable_id)));
    let latest_seq = connection.query_row(
        "SELECT COALESCE(MAX(update_ordinal), 0)
         FROM materialized_transcript_items WHERE session_id = ?1",
        [session_id],
        |row| row.get::<_, u64>(0),
    )?;
    let last_seq = items.last().map_or(after_seq, |item| item.seq());
    let more: bool = connection.query_row(
        &format!(
            "SELECT EXISTS(SELECT 1 FROM materialized_transcript_items
                  WHERE {FILTERED_TRANSCRIPT_MATCH})"
        ),
        params![
            session_id,
            last_seq,
            rusqlite::types::Null,
            role_kinds_json,
            i64::from(finished_only),
            open_agent_seq
        ],
        |row| row.get(0),
    )?;
    let next_after_seq = if more {
        last_seq
    } else if finished_only {
        open_agent_seq.map_or_else(
            || latest_seq.max(after_seq),
            |open_seq| open_seq.saturating_sub(1).max(after_seq),
        )
    } else {
        latest_seq.max(after_seq)
    };
    if !roles.is_empty() && !roles.contains(&mj_core::transcript::TranscriptRole::Terminal) {
        hydrate_terminal_outputs(&connection, session_id, &mut items)?;
    }
    Ok(Some(TranscriptPage {
        next_after_seq,
        items,
        latest_seq,
        execution: fields.execution,
    }))
}

/// Use the same bounded pass for turn completion, checkpoint retention, and backfill.
pub(super) const RETENTION_BATCH_ITEMS: usize = 32;

/// Smaller rows already cost little to keep inline.
pub(super) const RETENTION_BODY_FLOOR_BYTES: usize = 4 * 1024;

pub fn spill_and_trim_settled_tools_through(
    session_id: &str,
    frontier_ordinal: u64,
) -> Result<Vec<(String, TranscriptBody)>> {
    drain_tool_detail_batches(|after| {
        submit_tool_detail_batch(session_id, None, frontier_ordinal, after.cloned())
    })
    .map(|batch| spilled_bodies(batch.items))
}

pub fn spill_and_trim_settled_tools_through_from(
    path: &Path,
    session_id: &str,
    frontier_ordinal: u64,
) -> Result<Vec<(String, TranscriptBody)>> {
    let mut connection = open(path)?;
    drain_tool_detail_batches(|after| {
        spill_tool_detail_batch(
            &mut connection,
            tool_details::data_dir_from(path),
            session_id,
            None,
            frontier_ordinal,
            after,
            RETENTION_BATCH_ITEMS,
        )
    })
    .map(|batch| spilled_bodies(batch.items))
}

fn spilled_bodies(items: Vec<TranscriptItem>) -> Vec<(String, TranscriptBody)> {
    items
        .into_iter()
        .map(|item| (item.stable_id, item.body))
        .collect()
}

/// Return the durable identity and version with each changed body so actors
/// can reconcile the result with their own committed window.
pub fn spill_and_trim_settled_tools_versioned(
    session_id: &str,
    expected_generation: u64,
    frontier_ordinal: u64,
) -> Result<Vec<TranscriptItem>> {
    drain_tool_detail_batches(|after| {
        submit_tool_detail_batch(
            session_id,
            Some(expected_generation),
            frontier_ordinal,
            after.cloned(),
        )
    })
    .map(|batch| batch.items)
}

pub fn compact_materialized_transcript_through(
    session_id: &str,
    event_frontier: u64,
) -> Result<TranscriptRetention> {
    Ok(submit_tool_detail_batch(session_id, None, event_frontier, None)?.retention)
}

pub fn compact_materialized_transcript_all_through(
    session_id: &str,
    event_frontier: u64,
) -> Result<TranscriptRetention> {
    drain_tool_detail_batches(|after| {
        let mut batch = submit_tool_detail_batch(session_id, None, event_frontier, after.cloned())?;
        batch.items.clear();
        Ok(batch)
    })
    .map(|batch| batch.retention)
}

#[cfg(test)]
pub(super) fn compact_materialized_transcript_in(
    path: &Path,
    session_id: &str,
    event_frontier: u64,
) -> Result<TranscriptRetention> {
    Ok(spill_tool_detail_batch(
        &mut open(path)?,
        tool_details::data_dir_from(path),
        session_id,
        None,
        event_frontier,
        None,
        RETENTION_BATCH_ITEMS,
    )?
    .retention)
}

#[cfg(test)]
pub(super) fn compact_materialized_transcript_all_in(
    path: &Path,
    session_id: &str,
    event_frontier: u64,
    batch_size: usize,
) -> Result<TranscriptRetention> {
    let mut connection = open(path)?;
    drain_tool_detail_batches(|after| {
        spill_tool_detail_batch(
            &mut connection,
            tool_details::data_dir_from(path),
            session_id,
            None,
            event_frontier,
            after,
            batch_size,
        )
    })
    .map(|batch| batch.retention)
}

type ToolDetailCursor = (u64, String);

#[derive(Default)]
struct SpilledToolBatch {
    retention: TranscriptRetention,
    items: Vec<TranscriptItem>,
    next: Option<ToolDetailCursor>,
}

fn drain_tool_detail_batches(
    mut spill: impl FnMut(Option<&ToolDetailCursor>) -> Result<SpilledToolBatch>,
) -> Result<SpilledToolBatch> {
    let mut total = SpilledToolBatch::default();
    loop {
        let batch = spill(total.next.as_ref())?;
        total.retention.items += batch.retention.items;
        total.retention.bytes += batch.retention.bytes;
        total.items.extend(batch.items);
        total.next = batch.next;
        if total.next.is_none() {
            return Ok(total);
        }
    }
}

fn submit_tool_detail_batch(
    session_id: &str,
    expected_generation: Option<u64>,
    frontier_ordinal: u64,
    after: Option<ToolDetailCursor>,
) -> Result<SpilledToolBatch> {
    let session_id = session_id.to_owned();
    submit_database_write("spill_tool_details", move |connection| {
        spill_tool_detail_batch(
            connection,
            tool_details::data_dir_from(&database_path()),
            &session_id,
            expected_generation,
            frontier_ordinal,
            after.as_ref(),
            RETENTION_BATCH_ITEMS,
        )
    })
}

const SPILLABLE_TOOLS: &str = "settled = 1 AND detail_offset IS NULL
    AND item_kind IN ('tool', 'terminal_output')";

/// Find the next session with work at its durable frontier. A scan timeout or
/// shutdown needs no persisted cursor: committed rows are excluded on retry.
pub fn next_tool_detail_backfill_session(after: &str) -> Result<Option<(String, u64)>> {
    let connection = open_reader(&database_path())?;
    let sql = format!(
        "SELECT session_id, applied_event_ordinal FROM materialized_sessions AS s
         WHERE session_id > ?1 AND EXISTS (
             SELECT 1 FROM materialized_transcript_items AS i
             WHERE i.session_id = s.session_id AND {SPILLABLE_TOOLS} AND length(body_json) > ?2
         )
         ORDER BY session_id LIMIT 1"
    );
    Ok(connection
        .query_row(&sql, params![after, RETENTION_BODY_FLOOR_BYTES], |row| {
            Ok((row.get(0)?, row.get(1)?))
        })
        .optional()?)
}

/// Spill one maintenance batch, releasing the writer before scanning again.
pub fn backfill_tool_details_batch(
    session_id: &str,
    frontier: u64,
    after: Option<ToolDetailCursor>,
) -> Result<Option<ToolDetailCursor>> {
    Ok(submit_tool_detail_batch(session_id, None, frontier, after)?.next)
}

fn spill_tool_detail_batch(
    connection: &mut Connection,
    data_dir: &Path,
    session_id: &str,
    expected_generation: Option<u64>,
    frontier: u64,
    after: Option<&ToolDetailCursor>,
    batch_size: usize,
) -> Result<SpilledToolBatch> {
    // Hold the SQLite write reservation across selection and append even when
    // working against an explicit database without the daemon's writer queue.
    let transaction =
        connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    if let Some(expected) = expected_generation {
        check_generation(&transaction, session_id, expected)?;
    }
    let unsettled_tool: bool = transaction.query_row(
        "SELECT EXISTS(SELECT 1 FROM materialized_transcript_items
         WHERE session_id = ?1 AND settled = 0 AND item_kind = 'tool')",
        [session_id],
        |row| row.get(0),
    )?;
    // A still-open fallback terminal tool (`tool:hel-terminal:...`) may yet be
    // claimed on close by a completed provider tool whose rawOutput matches
    // (e.g. Kimi Bash). Defer spilling until that fallback terminal finishes.
    if unsettled_tool
        && transaction.query_row(
            "SELECT EXISTS(SELECT 1 FROM materialized_transcript_items
             WHERE session_id = ?1 AND settled = 0 AND item_kind = 'tool'
               AND stable_id LIKE 'tool:hel-terminal:%')",
            [session_id],
            |row| row.get::<_, bool>(0),
        )?
    {
        return Ok(SpilledToolBatch::default());
    }
    let mut candidates = {
        let (after_position, after_id) = after.map_or((0, ""), |(pos, id)| (*pos, id.as_str()));
        let mut query = transaction.prepare(&format!(
            "SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                    last_changed_at_ms, body_json
             FROM materialized_transcript_items
             WHERE session_id = ?1 AND position <= ?2 AND update_ordinal <= ?2
               AND {SPILLABLE_TOOLS} AND length(body_json) > ?3 AND (?4 = 0 OR item_kind = 'tool')
               AND (position, stable_id) > (?5, ?6)
             ORDER BY position, stable_id LIMIT ?7"
        ))?;
        query
            .query_map(
                params![
                    session_id,
                    frontier,
                    RETENTION_BODY_FLOOR_BYTES,
                    unsettled_tool,
                    after_position,
                    after_id,
                    batch_size + 1
                ],
                |row| {
                    Ok((
                        row.get::<_, String>(0)?,
                        row.get::<_, u64>(1)?,
                        row.get::<_, Option<u64>>(2)?,
                        row.get::<_, i64>(3)?,
                        row.get::<_, i64>(4)?,
                        row.get::<_, String>(5)?,
                    ))
                },
            )?
            .collect::<rusqlite::Result<Vec<_>>>()?
    };
    let mut batch = SpilledToolBatch::default();
    if candidates.len() > batch_size {
        candidates.pop();
        let last = &candidates[batch_size - 1];
        batch.next = Some((last.1, last.0.clone()));
        batch.retention.remaining = true;
    }
    let mut pending = Vec::new();
    for (
        stable_id,
        position,
        latest_content_event_ordinal,
        created_at_ms,
        last_changed_at_ms,
        body_json,
    ) in candidates
    {
        let mut body = match serde_json::from_str::<TranscriptBody>(&body_json) {
            Ok(body) => body,
            Err(error) => {
                tracing::warn!(%session_id, %stable_id, %error, "skipping unreadable transcript body");
                continue;
            }
        };
        if body.is_legacy_compacted_tool()
            || !mj_transcript::transcript::compact_transcript_body_for_retention(&mut body)
        {
            continue;
        }
        let compacted = serde_json::to_string(&body)
            .with_context(|| format!("serialize compacted transcript body {stable_id}"))?;
        if compacted.len() < body_json.len() {
            let item = TranscriptItem {
                stable_id,
                position,
                latest_content_event_ordinal,
                created_at_ms,
                last_changed_at_ms,
                body,
            };
            pending.push((item, body_json, compacted));
        }
    }
    let frames = tool_details::append_tool_details_batch(
        data_dir,
        session_id,
        pending
            .iter()
            .map(|(item, body, _)| (item.stable_id.as_str(), body.as_str())),
    )?;
    for ((item, body_json, compacted), (offset, len)) in pending.into_iter().zip(frames) {
        let changed = transaction.execute(
            "UPDATE materialized_transcript_items SET body_json = ?1, detail_offset = ?2, detail_len = ?3
             WHERE session_id = ?4 AND stable_id = ?5 AND last_changed_at_ms = ?6
               AND latest_content_event_ordinal IS ?7",
            params![compacted, offset, len, session_id, item.stable_id,
                    item.last_changed_at_ms, item.latest_content_event_ordinal],
        )?;
        if changed == 1 {
            batch.retention.items += 1;
            batch.retention.bytes += body_json.len() - compacted.len();
            batch.items.push(item);
        }
    }
    transaction.commit()?;
    Ok(batch)
}

/// Read the current detail by stable identity without paging the transcript.
pub fn load_tool_call_detail(
    session_id: &str,
    stable_id: &str,
) -> Result<Option<mj_core::transcript::ToolCallDetailResult>> {
    load_tool_call_detail_from(&database_path(), session_id, stable_id)
}

pub fn load_tool_call_detail_from(
    path: &Path,
    session_id: &str,
    stable_id: &str,
) -> Result<Option<mj_core::transcript::ToolCallDetailResult>> {
    use mj_core::transcript::ToolCallDetailResult;

    let connection = open_reader(path)?;
    let row = connection
        .query_row(
            "SELECT body_json, detail_offset, detail_len FROM materialized_transcript_items
             WHERE session_id = ?1 AND stable_id = ?2",
            params![session_id, stable_id],
            |row| Ok((row.get::<_, String>(0)?, row.get(1)?, row.get(2)?)),
        )
        .optional()?;
    let Some((json, offset, len)) = row else {
        return Ok(None);
    };
    let data_dir = tool_details::data_dir_from(path);
    let summary: TranscriptBody = serde_json::from_str(&json)?;
    let mut body = match (offset, len) {
        (Some(offset), Some(len)) => {
            match tool_details::read_tool_detail(data_dir, session_id, stable_id, offset, len) {
                Ok(body) => body,
                Err(error) => {
                    return Ok(Some(ToolCallDetailResult::Unavailable {
                        summary: Some(summary),
                        reason: format!("{error:#}"),
                    }));
                }
            }
        }
        (None, _) if !summary.has_trimmed_detail() => summary.clone(),
        _ => {
            return Ok(Some(ToolCallDetailResult::Unavailable {
                summary: Some(summary),
                reason: "full tool detail is not stored locally".into(),
            }));
        }
    };
    if let Err(reason) =
        hydrate_full_tool_terminal_outputs(&connection, data_dir, session_id, stable_id, &mut body)?
    {
        return Ok(Some(ToolCallDetailResult::Unavailable {
            summary: Some(summary),
            reason,
        }));
    }
    Ok(Some(ToolCallDetailResult::Full { body }))
}

/// Join authoritative standalone terminal rows referenced by a full tool detail,
/// resolving their `.mjtd` cold frames when spilled independently.
pub(super) fn hydrate_full_tool_terminal_outputs(
    connection: &Connection,
    data_dir: &Path,
    session_id: &str,
    stable_id: &str,
    body: &mut TranscriptBody,
) -> Result<std::result::Result<(), String>> {
    let TranscriptBody::Tool {
        terminal_outputs,
        terminal_refs,
        ..
    } = body
    else {
        return Ok(Ok(()));
    };
    let ids = terminal_refs
        .iter()
        .chain(terminal_outputs.iter().map(|record| &record.terminal_id))
        .map(|id| format!("terminal:{id}"))
        .collect::<std::collections::BTreeSet<_>>();
    if ids.is_empty() {
        return Ok(Ok(()));
    }
    let mut context = Vec::new();
    let mut statement = connection.prepare(
        "SELECT body_json, detail_offset, detail_len FROM materialized_transcript_items
         WHERE session_id = ?1 AND stable_id = ?2",
    )?;
    for id in ids {
        let row = statement
            .query_row(params![session_id, &id], |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, Option<u64>>(1)?,
                    row.get::<_, Option<u32>>(2)?,
                ))
            })
            .optional()?;
        let Some((json, offset, len)) = row else {
            continue;
        };
        let terminal_body = match (offset, len) {
            (Some(offset), Some(len)) => {
                match tool_details::read_tool_detail(data_dir, session_id, &id, offset, len) {
                    Ok(body) => body,
                    Err(error) => return Ok(Err(format!("{error:#}"))),
                }
            }
            _ => {
                let inline = decode_transcript_body(&json, session_id)?;
                if inline.has_trimmed_detail() {
                    return Ok(Err(
                        "full referenced terminal detail is not stored locally".into()
                    ));
                }
                inline
            }
        };
        context.push(TranscriptItem {
            stable_id: id,
            position: 0,
            latest_content_event_ordinal: None,
            created_at_ms: 0,
            last_changed_at_ms: 0,
            body: terminal_body,
        });
    }
    if context.is_empty() {
        return Ok(Ok(()));
    }
    let tool_item = TranscriptItem {
        stable_id: stable_id.to_owned(),
        position: 0,
        latest_content_event_ordinal: None,
        created_at_ms: 0,
        last_changed_at_ms: 0,
        body: body.clone(),
    };
    let outputs =
        mj_core::transcript::TerminalOutputs::of(std::iter::once(&tool_item).chain(context.iter()));
    let joined = outputs.for_tool(stable_id).into_owned();
    if let TranscriptBody::Tool {
        terminal_outputs, ..
    } = body
    {
        *terminal_outputs = joined;
    }
    Ok(Ok(()))
}

/// Read the spill associated with a specific projected revision. A newer
/// inline update or an already-trimmed legacy row has no matching detail.
pub fn read_stored_tool_detail(
    session_id: &str,
    item: &TranscriptItem,
) -> Result<Option<TranscriptBody>> {
    read_stored_tool_detail_from(&database_path(), session_id, item)
}

pub fn read_stored_tool_detail_from(
    path: &Path,
    session_id: &str,
    item: &TranscriptItem,
) -> Result<Option<TranscriptBody>> {
    let connection = open_reader(path)?;
    let pointer = connection
        .query_row(
            "SELECT detail_offset, detail_len FROM materialized_transcript_items
         WHERE session_id = ?1 AND stable_id = ?2 AND last_changed_at_ms = ?3
           AND latest_content_event_ordinal IS ?4 AND detail_offset IS NOT NULL",
            params![
                session_id,
                item.stable_id,
                item.last_changed_at_ms,
                item.latest_content_event_ordinal
            ],
            |row| Ok((row.get::<_, u64>(0)?, row.get::<_, u32>(1)?)),
        )
        .optional()?;
    pointer
        .map(|(offset, len)| {
            tool_details::read_tool_detail(
                tool_details::data_dir_from(path),
                session_id,
                &item.stable_id,
                offset,
                len,
            )
        })
        .transpose()
}

const ACTOR_UNSETTLED_ITEMS_SQL: &str =
    "SELECT position FROM materialized_transcript_items INDEXED BY materialized_transcript_unsettled
     WHERE session_id = ?1 AND position < ?2 AND settled = 0";

fn actor_unsettled_turns_sql() -> String {
    let turn_start = turn_start_sql();
    format!(
        "WITH unsettled AS ({ACTOR_UNSETTLED_ITEMS_SQL})
         SELECT COALESCE((
                    SELECT MAX(position) FROM materialized_transcript_items
                    WHERE session_id = ?1 AND position <= u.position AND {turn_start}
                ), 0),
                COALESCE((
                    SELECT MIN(position) FROM materialized_transcript_items
                    WHERE session_id = ?1 AND position > u.position AND {turn_start}
                ), ?2)
         FROM unsettled u"
    )
}

/// How many transcript items a polled projection carries.
///
/// Both the browser and TUI page older history inline from the store. Keep
/// twice the TUI's 256 seed entries for the initial window; the browser's
/// independent 1,000 rendered-line budget may clip this window further.
pub const PROJECTION_TAIL_ITEMS: usize = 512;

/// Load the same safe window the live projector maintains, without first
/// deserializing all of the conversation. Read metadata and bodies together.
pub fn load_materialized_actor_projection(
    session_id: &str,
) -> Result<Option<(MaterializedSession, ProjectionWindow)>> {
    load_materialized_actor_projection_from(&database_path(), session_id)
}

pub(super) fn load_materialized_actor_projection_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<(MaterializedSession, ProjectionWindow)>> {
    Ok(
        load_materialized_actor_projection_with_generation_from(path, session_id)?
            .map(|(projection, window, _)| (projection, window)),
    )
}

pub fn load_materialized_actor_projection_with_generation(
    session_id: &str,
) -> Result<Option<(MaterializedSession, ProjectionWindow, u64)>> {
    load_materialized_actor_projection_with_generation_from(&database_path(), session_id)
}

fn load_materialized_actor_projection_with_generation_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<(MaterializedSession, ProjectionWindow, u64)>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let Some(fields) = read_materialized_session_fields(&connection, session_id)? else {
        return Ok(None);
    };
    let generation = generation_with(&connection, session_id)?;
    let latest_turn = last_materialized_turn_start(&connection, session_id)?;
    let desired: Option<u64> = connection
        .query_row(
            "SELECT position FROM materialized_transcript_items WHERE session_id=?1
         ORDER BY position DESC, stable_id DESC LIMIT 1 OFFSET ?2",
            params![session_id, PROJECTION_TAIL_ITEMS - 1],
            |row| row.get(0),
        )
        .optional()?;
    let boundary = desired.unwrap_or(0).min(latest_turn.unwrap_or(0));
    let turn_start = turn_start_sql();
    let start: u64 = connection.query_row(
        &format!(
            "SELECT COALESCE(MAX(position),0) FROM materialized_transcript_items
             WHERE session_id=?1 AND position<=?2 AND {turn_start}"
        ),
        params![session_id, boundary],
        |row| row.get(0),
    )?;
    // Find old unsettled turns, then read only their distinct ranges.
    let ranges = connection
        .prepare(&actor_unsettled_turns_sql())?
        .query_map(params![session_id, start], |row| {
            Ok((row.get::<_, u64>(0)?, row.get::<_, u64>(1)?))
        })?
        .collect::<rusqlite::Result<BTreeSet<_>>>()?;
    let mut transcript = Vec::new();
    for (begin, end) in ranges {
        let before = mj_core::storage::TranscriptCursor {
            position: end,
            stable_id: String::new(),
        };
        transcript.extend(read_transcript_range(
            &connection,
            session_id,
            begin,
            Some(&before),
            None,
        )?);
    }
    transcript.extend(read_transcript_range(
        &connection,
        session_id,
        start,
        None,
        None,
    )?);
    let total: usize = connection.query_row(
        "SELECT COUNT(*) FROM materialized_transcript_items WHERE session_id=?1",
        [session_id],
        |row| row.get(0),
    )?;
    let omitted_items = total - transcript.len();
    let window = ProjectionWindow {
        latest_unread_event_ordinal: read_latest_unread_event_ordinal(&connection, session_id)?,
        omitted_items,
        provisional_title: first_materialized_user_message(&connection, session_id)?
            .and_then(|(_, text)| mj_core::state::provisional_session_title(&text)),
        latest_turn_start_position: latest_turn,
    };
    let materialized = MaterializedSession {
        session_id: session_id.to_owned(),
        applied_event_ordinal: fields.applied_event_ordinal,
        applied_event_digest: fields.applied_event_digest,
        last_activity_at_ms: fields.last_activity_at_ms,
        execution: fields.execution,
        session_title: fields.session_title,
        configuration: fields.configuration,
        transcript,
        queued_prompts: read_materialized_queued_prompts(&connection, session_id)?,
        pending_elicitations: fields.pending_elicitations,
        active_turn: fields.active_turn,
        last_turn_outcome: fields.last_turn_outcome,
        last_command_result: fields.last_command_result,
    };
    materialized.validate()?;
    Ok(Some((materialized, window, generation)))
}

pub fn load_transcript_history(
    session_id: &str,
    before: Option<&mj_core::storage::TranscriptCursor>,
    limit: usize,
) -> Result<Option<mj_core::storage::TranscriptHistoryPage>> {
    load_transcript_history_from(&database_path(), session_id, before, limit)
}

pub(super) fn load_transcript_history_from(
    path: &Path,
    session_id: &str,
    before: Option<&mj_core::storage::TranscriptCursor>,
    limit: usize,
) -> Result<Option<mj_core::storage::TranscriptHistoryPage>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let Some(fields) = read_materialized_session_fields(&connection, session_id)? else {
        return Ok(None);
    };
    let limit = limit.clamp(1, 256);
    let mut items = read_transcript_range(&connection, session_id, 0, before, Some(limit + 1))?;
    let has_more = items.len() > limit;
    if has_more {
        items.remove(0);
    }
    let before = has_more.then(|| mj_core::storage::TranscriptCursor::of(&items[0]));
    Ok(Some(mj_core::storage::TranscriptHistoryPage {
        items,
        before,
        frontier: fields.applied_event_ordinal,
    }))
}

fn read_transcript_range(
    connection: &Connection,
    session_id: &str,
    start: u64,
    before: Option<&mj_core::storage::TranscriptCursor>,
    limit: Option<usize>,
) -> Result<Vec<Arc<TranscriptItem>>> {
    let mut statement = connection.prepare(
        "SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json FROM materialized_transcript_items
         WHERE session_id=?1 AND position>=?2
           AND (position,stable_id)<(?3,?4)
         ORDER BY position DESC, stable_id DESC LIMIT ?5",
    )?;
    let rows = statement
        .query_map(
            params![
                session_id,
                start,
                before.map_or(i64::MAX as u64, |c| c.position),
                before.map_or("", |c| c.stable_id.as_str()),
                limit.map_or(-1, |limit| limit as i64)
            ],
            |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, u64>(1)?,
                    row.get::<_, Option<u64>>(2)?,
                    row.get::<_, i64>(3)?,
                    row.get::<_, i64>(4)?,
                    row.get::<_, String>(5)?,
                ))
            },
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut items = rows
        .into_iter()
        .map(
            |(
                stable_id,
                position,
                latest_content_event_ordinal,
                created_at_ms,
                last_changed_at_ms,
                body,
            )| {
                Ok(Arc::new(TranscriptItem {
                    stable_id,
                    position,
                    latest_content_event_ordinal,
                    created_at_ms,
                    last_changed_at_ms,
                    body: decode_transcript_body(&body, session_id)?,
                }))
            },
        )
        .collect::<Result<Vec<_>>>()?;
    items.reverse();
    Ok(items)
}

/// Rehydrate referenced historical tools and possible raw-result terminal matches
/// before deriving a delta.
/// A window is a cache, never evidence that a durable tool does not exist.
pub fn load_projection_references(
    projection: &MaterializedSession,
    events: &[mj_core::relay::RelayEvent],
) -> Result<Vec<Arc<TranscriptItem>>> {
    load_projection_references_from(&database_path(), projection, events)
}

pub(super) fn load_projection_references_from(
    path: &Path,
    projection: &MaterializedSession,
    events: &[mj_core::relay::RelayEvent],
) -> Result<Vec<Arc<TranscriptItem>>> {
    let mj_transcript::projection::HistoricalReferences { mut ids, .. } =
        mj_transcript::projection::historical_references(events)?;
    let retained = projection
        .transcript
        .iter()
        .map(|item| item.stable_id.as_str())
        .collect::<std::collections::HashSet<_>>();
    ids.retain(|id| !retained.contains(id.as_str()));
    if ids.is_empty() {
        return Ok(Vec::new());
    }
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    // Reconcile only explicit keys. Terminal owners are indexed in the live
    // projection; output for evicted owners stays parked until read or claimed.
    let parameters = vec![projection.session_id.clone(), serde_json::to_string(&ids)?];
    let mut statement = connection.prepare(
        "SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json FROM materialized_transcript_items
         WHERE session_id=?1 AND stable_id IN (SELECT value FROM json_each(?2))
         ORDER BY position,stable_id",
    )?;
    let rows = statement
        .query_map(rusqlite::params_from_iter(parameters), |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, u64>(1)?,
                row.get::<_, Option<u64>>(2)?,
                row.get::<_, i64>(3)?,
                row.get::<_, i64>(4)?,
                row.get::<_, String>(5)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    rows.into_iter()
        .map(
            |(
                stable_id,
                position,
                latest_content_event_ordinal,
                created_at_ms,
                last_changed_at_ms,
                body,
            )| {
                Ok(Arc::new(TranscriptItem {
                    stable_id,
                    position,
                    latest_content_event_ordinal,
                    created_at_ms,
                    last_changed_at_ms,
                    body: decode_transcript_body(&body, &projection.session_id)?,
                }))
            },
        )
        .collect()
}

/// Load a projection carrying only the end of its transcript.
///
/// The steady-state poll reloads a session's projection every time anything
/// about it moves. Loading the whole transcript to do that is work
/// proportional to everything that has ever happened in the conversation —
/// 635 MiB and 28,066 items on one measured session — for a view that shows
/// the last few hundred entries. This reads the window instead, plus the two
/// facts that live outside it, each with one indexed query. See
/// [`ProjectionWindow`].
pub fn load_materialized_projection_tail(
    session_id: &str,
    transcript_limit: usize,
) -> Result<Option<(MaterializedSession, ProjectionWindow)>> {
    load_materialized_projection_tail_from(&database_path(), session_id, transcript_limit)
}

pub(super) fn load_materialized_projection_tail_from(
    path: &Path,
    session_id: &str,
    transcript_limit: usize,
) -> Result<Option<(MaterializedSession, ProjectionWindow)>> {
    let mut reader = open_reader(path)?;
    // Frontier, mutable transcript bodies, and window metadata must describe
    // one WAL snapshot even if the daemon commits between these queries.
    let connection = reader.transaction()?;
    let Some(fields) = read_materialized_session_fields(&connection, session_id)? else {
        return Ok(None);
    };
    let transcript = read_materialized_transcript(&connection, session_id, Some(transcript_limit))?;
    let total_items = connection.query_row(
        "SELECT COUNT(*) FROM materialized_transcript_items WHERE session_id = ?1",
        [session_id],
        |row| row.get::<_, usize>(0),
    )?;
    let window = ProjectionWindow {
        latest_unread_event_ordinal: read_latest_unread_event_ordinal(&connection, session_id)?,
        omitted_items: total_items.saturating_sub(transcript.len()),
        provisional_title: first_materialized_user_message(&connection, session_id)?
            .and_then(|(_, text)| mj_core::state::provisional_session_title(&text)),
        latest_turn_start_position: last_materialized_turn_start(&connection, session_id)?,
    };
    let materialized = MaterializedSession {
        session_id: session_id.to_owned(),
        applied_event_ordinal: fields.applied_event_ordinal,
        applied_event_digest: fields.applied_event_digest,
        last_activity_at_ms: fields.last_activity_at_ms,
        execution: fields.execution,
        session_title: fields.session_title,
        configuration: fields.configuration,
        transcript,
        queued_prompts: read_materialized_queued_prompts(&connection, session_id)?,
        pending_elicitations: fields.pending_elicitations,
        active_turn: fields.active_turn,
        last_turn_outcome: fields.last_turn_outcome,
        last_command_result: fields.last_command_result,
    };
    materialized.validate()?;
    Ok(Some((materialized, window)))
}

/// Read only the projection's event frontier. Deciding whether a stored
/// projection already matches an archive costs one row this way, instead of
/// deserializing every transcript item to compare two integers.
pub fn materialized_event_frontier(session_id: &str) -> Result<Option<(u64, String)>> {
    materialized_event_frontier_from(&database_path(), session_id)
}

pub(super) fn materialized_event_frontier_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<(u64, String)>> {
    Ok(open_reader(path)?
        .query_row(
            "SELECT applied_event_ordinal, applied_event_digest
             FROM materialized_sessions WHERE session_id = ?1",
            [session_id],
            |row| Ok((row.get::<_, u64>(0)?, row.get::<_, String>(1)?)),
        )
        .optional()?)
}

/// Replace a session's durable prompt queue without touching its transcript or
/// event frontier. Resume uses this when it keeps the stored projection but
/// still has to drop the queue the archive carried.
pub fn replace_materialized_queued_prompts(
    session_id: &str,
    queued_prompts: &[MaterializedQueuedPrompt],
) -> Result<()> {
    let session_id = session_id.to_owned();
    let queued_prompts = queued_prompts.to_vec();
    submit_database_write("replace_materialized_queued_prompts", move |_| {
        replace_materialized_queued_prompts_in(&database_path(), &session_id, &queued_prompts)
    })
}

pub(super) fn replace_materialized_queued_prompts_in(
    path: &Path,
    session_id: &str,
    queued_prompts: &[MaterializedQueuedPrompt],
) -> Result<()> {
    let mut connection = open(path)?;
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    if !session_exists(&tx, session_id)? {
        bail!("unknown session {session_id}");
    }
    replace_materialized_queue(&tx, session_id, queued_prompts)?;
    tx.commit()?;
    Ok(())
}

/// The activity watermark of every session whose projection holds at least one
/// transcript item, by session id.
///
/// This is a change token, not a projection: session indexing needs to know
/// which live conversations have moved since it last looked, and loading each
/// one's transcript to find out would cost the whole corpus every sync.
pub fn load_transcribed_session_activity() -> Result<BTreeMap<String, Option<i64>>> {
    load_transcribed_session_activity_from(&database_path())
}

pub fn load_transcribed_session_activity_from(
    path: &Path,
) -> Result<BTreeMap<String, Option<i64>>> {
    let connection = open_reader(path)?;
    let mut statement = connection.prepare(
        "SELECT session_id, last_activity_at_ms
         FROM materialized_sessions s
         WHERE EXISTS (
             SELECT 1 FROM materialized_transcript_items i
             WHERE i.session_id = s.session_id
         )",
    )?;
    let rows = statement.query_map([], |row| {
        Ok((row.get::<_, String>(0)?, row.get::<_, Option<i64>>(1)?))
    })?;
    let mut activity = BTreeMap::new();
    for row in rows {
        let (session_id, last_activity_at_ms) = row?;
        activity.insert(session_id, last_activity_at_ms);
    }
    Ok(activity)
}

/// Load only the durable prompt queues without deserializing transcript rows.
/// Dashboard startup uses this path so work is proportional to queued prompts,
/// not to the complete retained conversation history.
pub fn load_materialized_queued_prompts() -> Result<BTreeMap<String, Vec<MaterializedQueuedPrompt>>>
{
    load_materialized_queued_prompts_from(&database_path())
}

pub(super) fn load_materialized_queued_prompts_from(
    path: &Path,
) -> Result<BTreeMap<String, Vec<MaterializedQueuedPrompt>>> {
    read_all_materialized_queued_prompts(path, |_, error| Err(error))
}

/// Seed independent browser queues at daemon startup. A malformed queue
/// stays in SQLite for recovery and does not hide the other sessions' queues.
pub fn load_materialized_queued_prompts_for_startup()
-> Result<BTreeMap<String, Vec<MaterializedQueuedPrompt>>> {
    read_all_materialized_queued_prompts(&database_path(), |session_id, error| {
        tracing::warn!(%session_id, %error, "could not seed the session's stored prompt queue");
        Ok(())
    })
}

pub(super) fn read_all_materialized_queued_prompts(
    path: &Path,
    mut invalid_queue: impl FnMut(&str, anyhow::Error) -> Result<()>,
) -> Result<BTreeMap<String, Vec<MaterializedQueuedPrompt>>> {
    let connection = open_reader(path)?;
    let mut statement = connection.prepare(
        "SELECT session_id, command_id, kind_json, content_json, queued_at_ms, accepted_ordinal
         FROM materialized_queued_prompts
         ORDER BY session_id, ordinal",
    )?;
    let mut rows = statement.query([])?;
    let mut queues = BTreeMap::<String, Vec<MaterializedQueuedPrompt>>::new();
    let mut invalid_session = None;
    while let Some(row) = rows.next()? {
        let session_id = row.get::<_, String>(0)?;
        if invalid_session.as_ref() == Some(&session_id) {
            continue;
        }
        let decode = || -> Result<MaterializedQueuedPrompt> {
            Ok(MaterializedQueuedPrompt {
                command_id: row.get(1)?,
                kind: serde_json::from_str(&row.get::<_, String>(2)?).with_context(|| {
                    format!("parse materialized queue entry kind for session {session_id}")
                })?,
                content: serde_json::from_str(&row.get::<_, String>(3)?).with_context(|| {
                    format!("parse materialized queued prompt for session {session_id}")
                })?,
                queued_at_ms: row.get(4)?,
                accepted_ordinal: row.get(5)?,
            })
        };
        match decode() {
            Ok(prompt) => queues.entry(session_id).or_default().push(prompt),
            Err(error) => {
                invalid_queue(&session_id, error)?;
                queues.remove(&session_id);
                invalid_session = Some(session_id);
            }
        }
    }
    Ok(queues)
}

pub fn load_materialized_session_from(
    path: &Path,
    session_id: &str,
) -> Result<Option<MaterializedSession>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    load_materialized_session_with(&connection, session_id)
}

pub(super) fn load_materialized_session_with(
    connection: &rusqlite::Transaction<'_>,
    session_id: &str,
) -> Result<Option<MaterializedSession>> {
    load_materialized_session_bounded(connection, session_id, None)
}

/// The projection with its transcript cut to the session's last `turns` user
/// turns. Rendering a session's recent turns then reads those turns rather
/// than everything that ever happened in it. A session with fewer turns is
/// loaded whole.
pub fn load_materialized_recent_turns(
    session_id: &str,
    turns: usize,
) -> Result<Option<MaterializedSession>> {
    load_materialized_recent_turns_from(&database_path(), session_id, turns)
}

pub fn load_materialized_recent_turns_from(
    path: &Path,
    session_id: &str,
    turns: usize,
) -> Result<Option<MaterializedSession>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let start = match turns.checked_sub(1) {
        None => None,
        Some(skip) => connection
            .query_row(
                "SELECT position, stable_id
                 FROM materialized_transcript_items
                 WHERE session_id = ?1
                   AND json_extract(
                       CASE
                           WHEN stable_id GLOB 'user:*' OR stable_id GLOB 'user-*'
                           THEN body_json
                           ELSE '{}'
                       END,
                       '$.kind'
                   ) = 'user'
                 ORDER BY position DESC, stable_id DESC
                 LIMIT 1 OFFSET ?2",
                params![session_id, skip as i64],
                |row| Ok((row.get::<_, u64>(0)?, row.get::<_, String>(1)?)),
            )
            .optional()?,
    };
    let limit = match (turns, start) {
        (0, _) => Some(0),
        (_, None) => None,
        // The transcript is ordered by position, then stable id, so the items
        // from the start onward are exactly the newest this many.
        (_, Some((position, stable_id))) => Some(connection.query_row(
            "SELECT COUNT(*)
             FROM materialized_transcript_items
             WHERE session_id = ?1
               AND (position > ?2 OR (position = ?2 AND stable_id >= ?3))",
            params![session_id, position as i64, stable_id],
            |row| row.get::<_, usize>(0),
        )?),
    };
    load_materialized_session_bounded(&connection, session_id, limit)
}

fn load_materialized_session_bounded(
    connection: &rusqlite::Transaction<'_>,
    session_id: &str,
    transcript_limit: Option<usize>,
) -> Result<Option<MaterializedSession>> {
    let Some(fields) = read_materialized_session_fields(connection, session_id)? else {
        return Ok(None);
    };
    let materialized = MaterializedSession {
        session_id: session_id.to_owned(),
        applied_event_ordinal: fields.applied_event_ordinal,
        applied_event_digest: fields.applied_event_digest,
        last_activity_at_ms: fields.last_activity_at_ms,
        execution: fields.execution,
        session_title: fields.session_title,
        configuration: fields.configuration,
        transcript: read_materialized_transcript(connection, session_id, transcript_limit)?,
        queued_prompts: read_materialized_queued_prompts(connection, session_id)?,
        pending_elicitations: fields.pending_elicitations,
        active_turn: fields.active_turn,
        last_turn_outcome: fields.last_turn_outcome,
        last_command_result: fields.last_command_result,
    };
    materialized.validate()?;
    Ok(Some(materialized))
}

/// Everything a projection holds apart from its transcript and its queue.
pub(super) struct MaterializedSessionFields {
    pub(super) applied_event_ordinal: u64,
    pub(super) applied_event_digest: String,
    pub(super) last_activity_at_ms: Option<i64>,
    pub(super) execution: MaterializedExecutionState,
    pub(super) session_title: Option<String>,
    pub(super) configuration: mj_core::state::SessionConfiguration,
    pub(super) pending_elicitations: Vec<mj_core::elicitation::ElicitationRequest>,
    pub(super) active_turn: Option<MaterializedTurn>,
    pub(super) last_turn_outcome: Option<MaterializedTurnOutcome>,
    pub(super) last_command_result: Option<mj_core::event_outcome::CommandResult>,
}

pub(super) fn read_materialized_session_fields(
    connection: &Connection,
    session_id: &str,
) -> Result<Option<MaterializedSessionFields>> {
    let row = connection
        .query_row(
            "SELECT applied_event_ordinal, applied_event_digest, last_activity_at_ms,
                    execution_state, running_started_at_ms, session_title, configuration_json,
                    pending_elicitations_json, active_turn_json, last_turn_outcome_json, last_command_result_json
             FROM materialized_sessions WHERE session_id = ?1",
            [session_id],
            |row| {
                Ok((
                    row.get::<_, u64>(0)?,
                    row.get::<_, String>(1)?,
                    row.get::<_, Option<i64>>(2)?,
                    row.get::<_, String>(3)?,
                    row.get::<_, Option<i64>>(4)?,
                    row.get::<_, Option<String>>(5)?,
                    row.get::<_, String>(6)?,
                    row.get::<_, String>(7)?,
                    row.get::<_, Option<String>>(8)?,
                    row.get::<_, Option<String>>(9)?,
                    row.get::<_, Option<String>>(10)?,
                ))
            },
        )
        .optional()?;
    let Some((
        applied_event_ordinal,
        applied_event_digest,
        last_activity_at_ms,
        execution,
        running_started_at_ms,
        session_title,
        configuration_json,
        pending_elicitations_json,
        active_turn_json,
        last_turn_outcome_json,
        last_command_result_json,
    )) = row
    else {
        return Ok(None);
    };
    #[cfg(test)]
    super::tests::after_materialized_frontier_read();
    let last_command_result = last_command_result_json
        .as_deref()
        .map(serde_json::from_str)
        .transpose()?;
    Ok(Some(MaterializedSessionFields {
        applied_event_ordinal,
        applied_event_digest,
        last_activity_at_ms,
        execution: parse_materialized_execution(&execution, running_started_at_ms)?,
        session_title,
        configuration: serde_json::from_str(&configuration_json).with_context(|| {
            format!("parse materialized configuration for session {session_id}")
        })?,
        pending_elicitations: serde_json::from_str(&pending_elicitations_json)
            .with_context(|| format!("parse pending elicitations for session {session_id}"))?,
        active_turn: active_turn_json
            .as_deref()
            .map(serde_json::from_str)
            .transpose()
            .with_context(|| format!("parse active turn for session {session_id}"))?,
        last_command_result,
        last_turn_outcome: last_turn_outcome_json
            .as_deref()
            .map(deserialize_turn_outcome)
            .transpose()
            .with_context(|| format!("parse last turn outcome for session {session_id}"))?,
    }))
}

/// Read a session's transcript, oldest first. `limit` reads only that many
/// items from the end, walking the `materialized_transcript_position` index
/// backwards so the read costs the rows it returns.
pub(super) fn read_materialized_transcript(
    connection: &Connection,
    session_id: &str,
    limit: Option<usize>,
) -> Result<Vec<Arc<TranscriptItem>>> {
    let mut statement = connection.prepare(match limit {
        Some(_) => {
            "SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                    last_changed_at_ms, body_json
             FROM materialized_transcript_items
             WHERE session_id = ?1
             ORDER BY position DESC, stable_id DESC
             LIMIT ?2"
        }
        None => {
            "SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                    last_changed_at_ms, body_json
             FROM materialized_transcript_items
             WHERE session_id = ?1
             ORDER BY position, stable_id"
        }
    })?;
    let read = |row: &rusqlite::Row<'_>| {
        Ok((
            row.get::<_, String>(0)?,
            row.get::<_, u64>(1)?,
            row.get::<_, Option<u64>>(2)?,
            row.get::<_, i64>(3)?,
            row.get::<_, i64>(4)?,
            row.get::<_, String>(5)?,
        ))
    };
    let rows = match limit {
        Some(limit) => statement
            .query_map(params![session_id, limit as i64], read)?
            .collect::<rusqlite::Result<Vec<_>>>()?,
        None => statement
            .query_map([session_id], read)?
            .collect::<rusqlite::Result<Vec<_>>>()?,
    };
    let mut transcript = rows
        .into_iter()
        .map(
            |(
                stable_id,
                position,
                latest_content_event_ordinal,
                created_at_ms,
                last_changed_at_ms,
                body_json,
            )| {
                Ok(Arc::new(TranscriptItem {
                    stable_id,
                    position,
                    latest_content_event_ordinal,
                    created_at_ms,
                    last_changed_at_ms,
                    body: decode_transcript_body(&body_json, session_id)?,
                }))
            },
        )
        .collect::<Result<Vec<_>>>()?;
    if limit.is_some() {
        // The bounded query walks the index backwards to bound what it reads;
        // every caller wants the transcript in the order it was written.
        transcript.reverse();
    }
    Ok(transcript)
}

pub(super) fn read_materialized_queued_command_ids(
    conn: &Connection,
    session_id: &str,
) -> Result<Vec<String>> {
    let mut statement = conn.prepare(
        "SELECT command_id FROM materialized_queued_prompts WHERE session_id = ?1 ORDER BY ordinal",
    )?;
    Ok(statement
        .query_map([session_id], |row| row.get(0))?
        .collect::<rusqlite::Result<_>>()?)
}

pub(super) fn read_materialized_queued_prompts(
    connection: &Connection,
    session_id: &str,
) -> Result<Vec<MaterializedQueuedPrompt>> {
    let mut statement = connection.prepare(
        "SELECT command_id, kind_json, content_json, queued_at_ms, accepted_ordinal
         FROM materialized_queued_prompts
         WHERE session_id = ?1
         ORDER BY ordinal",
    )?;
    let rows = statement
        .query_map([session_id], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, String>(1)?,
                row.get::<_, String>(2)?,
                row.get::<_, i64>(3)?,
                row.get::<_, Option<u64>>(4)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?;
    rows.into_iter()
        .map(
            |(command_id, kind_json, content_json, queued_at_ms, accepted_ordinal)| {
                Ok(MaterializedQueuedPrompt {
                    command_id,
                    kind: serde_json::from_str(&kind_json).with_context(|| {
                        format!("parse materialized queue entry kind for session {session_id}")
                    })?,
                    content: serde_json::from_str(&content_json).with_context(|| {
                        format!("parse materialized queued prompt for session {session_id}")
                    })?,
                    queued_at_ms,
                    accepted_ordinal,
                })
            },
        )
        .collect()
}

pub fn load_session_queued_prompts(session_id: &str) -> Result<Vec<MaterializedQueuedPrompt>> {
    let connection = open_reader(&database_path())?;
    read_materialized_queued_prompts(&connection, session_id)
}

/// Replace a complete projection, primarily when seeding a restored
/// checkpoint. Operational `SessionRecord` metadata and read receipts are not
/// modified.
pub fn save_materialized_session(materialized: &MaterializedSession) -> Result<()> {
    let materialized = materialized.clone();
    submit_database_write("save_materialized_session", move |_| {
        save_materialized_session_to(&database_path(), &materialized)
    })
}

/// Rebuild a Move destination's projection without taking ownership of its queue.
pub fn save_move_materialized_session(materialized: &MaterializedSession) -> Result<()> {
    let materialized = materialized.clone();
    submit_database_write("save Move projection", move |connection| {
        save_move_materialized_session_with(connection, &materialized)
    })
}

pub(super) fn save_move_materialized_session_with(
    connection: &mut Connection,
    materialized: &MaterializedSession,
) -> Result<()> {
    materialized.validate()?;
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    if !session_exists(&tx, &materialized.session_id)? {
        bail!("unknown session {}", materialized.session_id);
    }
    write_materialized_session(&tx, materialized, true, true)?;
    tx.commit()?;
    Ok(())
}

#[cfg(test)]
mod move_projection_tests {
    use super::*;

    #[test]
    fn projection_rebuild_preserves_move_owned_queue() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("store.sqlite");
        let session = super::super::tests::session("move-queue", "project");
        super::super::save_new_session_to(&path, &session, None, false, false).unwrap();
        let original = MaterializedQueuedPrompt {
            accepted_ordinal: Some(7),
            command_id: "queued".into(),
            kind: mj_core::state::QueuedCommandKind::Prompt,
            content: vec![serde_json::json!({"type":"text","text":"preserved"})],
            queued_at_ms: 12,
        };
        replace_materialized_queued_prompts_in(
            &path,
            "move-queue",
            std::slice::from_ref(&original),
        )
        .unwrap();
        let mut connection = open(&path).unwrap();
        let projection = MaterializedSession::empty("move-queue");
        save_move_materialized_session_with(&mut connection, &projection).unwrap();
        assert_eq!(
            read_materialized_queued_prompts(&connection, "move-queue").unwrap(),
            vec![original]
        );
    }
}

/// Repair only the projection whose exact cursor the caller observed. A
/// concurrent projector owns its committed history, even when repair rewinds.
pub fn repair_materialized_session_if_current(
    materialized: &MaterializedSession,
    expected_generation: u64,
    expected_ordinal: u64,
    expected_digest: &str,
) -> Result<bool> {
    let materialized = materialized.clone();
    let expected_digest = expected_digest.to_owned();
    submit_database_write("repair_materialized_session_if_current", move |_| {
        repair_materialized_session_if_current_to(
            &database_path(),
            &materialized,
            expected_generation,
            expected_ordinal,
            &expected_digest,
        )
    })
}

pub(super) fn repair_materialized_session_if_current_to(
    path: &Path,
    materialized: &MaterializedSession,
    expected_generation: u64,
    expected_ordinal: u64,
    expected_digest: &str,
) -> Result<bool> {
    materialized.validate()?;
    let mut connection = open(path)?;
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    check_generation(&tx, &materialized.session_id, expected_generation)?;
    let current = tx.query_row(
        "SELECT applied_event_ordinal, applied_event_digest FROM materialized_sessions WHERE session_id=?1",
        [&materialized.session_id],
        |row| Ok((row.get::<_, u64>(0)?, row.get::<_, String>(1)?)),
    ).optional()?.unwrap_or((0, mj_core::relay::RELAY_EVENT_GENESIS_DIGEST.into()));
    if current.0 != expected_ordinal || current.1 != expected_digest {
        return Ok(false);
    }
    // A connection may already owe an ACK for this durable frontier. That ACK
    // needs no database write, so even a successful CAS cannot authorize rewind.
    if materialized.applied_event_ordinal < current.0 {
        bail!(
            "refusing projection repair from durable frontier {}:{} to older frontier {}:{}; the durable projection is unchanged",
            current.0,
            current.1,
            materialized.applied_event_ordinal,
            materialized.applied_event_digest,
        );
    }
    if !session_exists(&tx, &materialized.session_id)? {
        bail!("unknown session {}", materialized.session_id);
    }
    write_materialized_session(&tx, materialized, false, false)?;
    tx.commit()?;
    Ok(true)
}

pub fn save_materialized_session_to(path: &Path, materialized: &MaterializedSession) -> Result<()> {
    materialized.validate()?;
    let mut connection = open(path)?;
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    if !session_exists(&tx, &materialized.session_id)? {
        bail!("unknown session {}", materialized.session_id);
    }
    write_materialized_session(&tx, materialized, false, true)?;
    tx.commit()?;
    Ok(())
}

/// Install one current-state cut only before any attachment establishes history.
/// The notice, live owner state, and both native replay phases commit together.
pub fn install_live_session_baseline(
    materialized: &MaterializedSession,
    baseline: mj_core::relay::LiveSessionBaseline,
    expected_generation: u64,
) -> Result<bool> {
    let materialized = materialized.clone();
    submit_database_write("install_live_session_baseline", move |_| {
        install_live_session_baseline_to(
            &database_path(),
            &materialized,
            &baseline,
            expected_generation,
        )
    })
}

pub(super) fn install_live_session_baseline_to(
    path: &Path,
    materialized: &MaterializedSession,
    baseline: &mj_core::relay::LiveSessionBaseline,
    expected_generation: u64,
) -> Result<bool> {
    let mut connection = open(path)?;
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    let installed =
        install_live_session_baseline_with(&tx, materialized, baseline, expected_generation)?;
    tx.commit()?;
    if installed && !materialized.pending_elicitations.is_empty() {
        crate::mailbox_outbox::notify_mailbox_outbox_changed();
    }
    Ok(installed)
}

pub(super) fn install_live_session_baseline_with(
    tx: &Transaction<'_>,
    materialized: &MaterializedSession,
    baseline: &mj_core::relay::LiveSessionBaseline,
    expected_generation: u64,
) -> Result<bool> {
    let durable = generation_if_present_with(tx, &materialized.session_id)?.unwrap_or(0);
    if durable != expected_generation {
        return Err(ProjectionSupersededError {
            session_id: materialized.session_id.clone(),
            expected_generation,
            durable_generation: durable,
        }
        .into());
    }
    materialized.validate()?;
    ensure!(
        materialized.session_id == baseline.state.session_id
            && materialized.applied_event_ordinal == baseline.state.latest_ordinal
            && materialized.applied_event_digest == baseline.state.latest_digest,
        "live baseline projection does not match its worker cut"
    );
    if !session_exists(tx, &materialized.session_id)? {
        bail!("unknown session {}", materialized.session_id);
    }
    let frontier: Option<u64> = tx
        .query_row(
            "SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1",
            [&materialized.session_id],
            |row| row.get(0),
        )
        .optional()?;
    if frontier.is_some_and(|ordinal| ordinal > 0) {
        return Ok(false);
    }
    let cursor = mj_core::relay::RelayCursor {
        ordinal: baseline.state.latest_ordinal,
        digest: baseline.state.latest_digest.clone(),
    };
    native_agents::seed_adopted_native_agents(
        tx,
        &materialized.session_id,
        &baseline.state.native_agents,
        &cursor,
        0,
    )?;
    if let Some(staged) = &baseline.native_agent_replay {
        tx.execute(
            "INSERT OR IGNORE INTO native_agent_replay(owner) VALUES (?1)",
            [&materialized.session_id],
        )?;
        native_agents::seed_adopted_native_agents(
            tx,
            &materialized.session_id,
            staged,
            &cursor,
            1,
        )?;
    }
    write_materialized_session(tx, materialized, false, false)?;
    // The baseline carries the worker's full operational state at this cut, so
    // its steering is known even when no steering event was projected yet.
    tx.execute(
        "INSERT INTO session_steering(session_id, through_ordinal, through_digest, steering_json)
         VALUES (?1, ?2, ?3, ?4)
         ON CONFLICT(session_id) DO UPDATE SET
             through_ordinal = excluded.through_ordinal,
             through_digest = excluded.through_digest,
             steering_json = excluded.steering_json",
        params![
            materialized.session_id,
            baseline.state.latest_ordinal,
            baseline.state.latest_digest,
            serde_json::to_string(&baseline.state.steering)?,
        ],
    )?;
    let turn_id = materialized
        .active_turn
        .as_ref()
        .and_then(|turn| turn.accepted_ordinal);
    for request in &materialized.pending_elicitations {
        events::insert_api_event(
            tx,
            &materialized.session_id,
            materialized
                .last_activity_at_ms
                .unwrap_or_else(mj_core::clock::epoch_millis),
            &ApiEventData::InputRequired {
                request: Some(request.clone()),
                turn_id,
            },
        )?;
    }
    Ok(true)
}

/// One relay page being applied inside a single write transaction. The relay
/// retains everything past the last acknowledgement, so a page that fails
/// part-way rolls back to the previous durable frontier and is simply
/// redelivered. Only a committed page may be acknowledged.
pub struct ProjectionPage<'a> {
    pub(super) session_id: &'a str,
    pub(super) transaction: Transaction<'a>,
    pub(super) applied_ordinal: u64,
    pub(super) applied_digest: String,
    /// Survives a projection reset so historical forms never become new mail.
    input_required_event_frontier: u64,
    operator_away_event_frontier: u64,
    pub(super) dirty: bool,
    pub(super) pending: MaterializedSessionMutation,
    pub(super) pending_transcript: BTreeMap<String, PendingTranscriptMutation>,
    pub(super) pending_turns: Vec<MaterializedTurnOutcome>,
    /// Configuration changes are coalesced for the session, but selection is
    /// captured at each turn start before later events can overwrite it.
    usage_configuration: mj_core::state::SessionConfiguration,
    pub(super) pending_events: Vec<(i64, ApiEventData)>,
    /// The worker-owned steering state at this page's committed frontier, and
    /// the queue the fold uses to resolve a hold whose prompt is gone. Until a
    /// page has observed a steering lifecycle, the projection does not know
    /// the state and must not claim it.
    steering: Option<mj_core::relay::SteeringOperation>,
    steering_known: bool,
    /// False once an event has been applied without its steering transition.
    steering_observed: bool,
    queued_command_ids: Vec<String>,
}

pub(super) struct PendingTranscriptMutation {
    pub(super) final_mutation: TranscriptMutation,
    pub(super) remove_before_upsert: bool,
}

impl ProjectionPage<'_> {
    /// Apply the projection effects of the next relay event to the open page.
    /// The event must continue the chain the page has reached so far, which is
    /// the persisted frontier plus every event already applied to this page.
    pub fn apply(
        &mut self,
        event_ordinal: u64,
        previous_event_digest: &str,
        event_digest: &str,
        mutation: &MaterializedSessionMutation,
    ) -> Result<ProjectionApplyOutcome> {
        if event_ordinal == 0 {
            bail!("relay event ordinal must be positive");
        }
        // A v2 event carries no chain link (empty previous digest). Its
        // continuity to the projection frontier is proven by ordinal
        // contiguity plus the attach cursor the controller validated against
        // the worker, not by an in-record back-reference; divergence is caught
        // there, before any event is applied.
        let chained = !previous_event_digest.is_empty();
        if chained {
            validate_relay_event_digest(previous_event_digest, "previous relay event digest")?;
        }
        validate_relay_event_frontier(event_ordinal, event_digest, "relay event frontier")?;
        let session_id = self.session_id;
        let applied = self.applied_ordinal;
        if event_ordinal < applied {
            return Ok(ProjectionApplyOutcome::AlreadyApplied);
        }
        if event_ordinal == applied {
            if event_digest != self.applied_digest {
                bail!(
                    "relay event digest mismatch for session {session_id} at ordinal {event_ordinal}: projection has {}, received {event_digest}",
                    self.applied_digest
                );
            }
            return Ok(ProjectionApplyOutcome::AlreadyApplied);
        }
        let expected = applied
            .checked_add(1)
            .context("materialized event ordinal overflow")?;
        if event_ordinal != expected {
            bail!(
                "relay event gap for session {session_id}: expected ordinal {expected}, received {event_ordinal}"
            );
        }
        if chained && previous_event_digest != self.applied_digest {
            bail!(
                "relay event chain diverged for session {session_id} before ordinal {event_ordinal}: projection has {}, event follows {previous_event_digest}",
                self.applied_digest
            );
        }

        for delivery in &mutation.mailbox_deliveries {
            use mj_core::storage::MaterializedMailboxDeliveryEvent as Delivery;
            let now = mutation.last_activity_at_ms.unwrap_or(0);
            match delivery {
                Delivery::Accepted {
                    event_key,
                    sender_session_id,
                    from_parent,
                    ordinal,
                } => {
                    self.transaction.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,sender_session_id,from_parent,accepted_ordinal,updated_at_ms) VALUES (?1,?2,?3,?4,?5,?6) ON CONFLICT(session_id,event_key) DO UPDATE SET sender_session_id=COALESCE(mailbox_delivery_state.sender_session_id,excluded.sender_session_id), from_parent=MAX(mailbox_delivery_state.from_parent,excluded.from_parent), accepted_ordinal=COALESCE(mailbox_delivery_state.accepted_ordinal,excluded.accepted_ordinal), updated_at_ms=excluded.updated_at_ms", params![session_id,event_key,sender_session_id,from_parent,ordinal,now])?;
                }
                Delivery::ClaimedByCommand {
                    event_keys,
                    carrier_command_id,
                    path,
                    ordinal,
                } => {
                    for key in event_keys {
                        self.transaction.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,delivery_path,carrier_command_id,claimed_ordinal,updated_at_ms) VALUES (?1,?2,?3,?4,?5,?6) ON CONFLICT(session_id,event_key) DO UPDATE SET delivery_path=excluded.delivery_path, carrier_command_id=excluded.carrier_command_id, claimed_ordinal=excluded.claimed_ordinal, discarded_reason=NULL, updated_at_ms=excluded.updated_at_ms", params![session_id,key,mailbox_path(*path),carrier_command_id,ordinal,now])?;
                    }
                }
                Delivery::ExplicitlyAcknowledged {
                    event_keys,
                    path,
                    ordinal,
                } => {
                    for key in event_keys {
                        self.transaction.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,delivery_path,explicitly_acknowledged,claimed_ordinal,updated_at_ms) VALUES (?1,?2,?3,1,?4,?5) ON CONFLICT(session_id,event_key) DO UPDATE SET delivery_path=excluded.delivery_path, explicitly_acknowledged=1, claimed_ordinal=excluded.claimed_ordinal, discarded_reason=NULL, updated_at_ms=excluded.updated_at_ms", params![session_id,key,mailbox_path(*path),ordinal,now])?;
                    }
                }
            }
        }
        if let Some(event) = &mutation.native_agent {
            native_agents::apply_native_agent_event(&self.transaction, session_id, event)?;
        }
        if mutation.clear_mailbox {
            mailbox::clear_mailbox_with(&self.transaction, session_id, event_ordinal)?;
        }
        if let Some(activity_at_ms) = mutation.last_activity_at_ms {
            self.pending.last_activity_at_ms = Some(
                self.pending
                    .last_activity_at_ms
                    .map_or(activity_at_ms, |existing| existing.max(activity_at_ms)),
            );
        }
        if let Some(execution) = mutation.execution {
            self.pending.execution = Some(execution);
        }
        if let Some(title) = &mutation.session_title {
            if title.as_ref().is_some_and(|title| title.trim().is_empty()) {
                bail!("materialized session title cannot be empty");
            }
            self.pending.session_title = Some(title.clone());
        }
        if let Some(configuration) = &mutation.configuration {
            self.usage_configuration = configuration.clone();
            self.pending.configuration = Some(configuration.clone());
        }
        for item_mutation in &mutation.transcript {
            match item_mutation {
                TranscriptMutation::Upsert(item) => {
                    item.validate(event_ordinal)?;
                    let stable_id = item.stable_id.clone();
                    let entry = self.pending_transcript.entry(stable_id).or_insert_with(|| {
                        PendingTranscriptMutation {
                            final_mutation: TranscriptMutation::Upsert(item.clone()),
                            remove_before_upsert: false,
                        }
                    });
                    entry.remove_before_upsert |=
                        matches!(&entry.final_mutation, TranscriptMutation::Remove { .. });
                    entry.final_mutation = TranscriptMutation::Upsert(item.clone());
                }
                TranscriptMutation::Remove { stable_id } => {
                    if stable_id.trim().is_empty() {
                        bail!("cannot remove a transcript item with an empty stable id");
                    }
                    let removed = TranscriptMutation::Remove {
                        stable_id: stable_id.clone(),
                    };
                    self.pending_transcript
                        .entry(stable_id.clone())
                        .and_modify(|entry| entry.final_mutation = removed.clone())
                        .or_insert(PendingTranscriptMutation {
                            final_mutation: removed,
                            remove_before_upsert: false,
                        });
                }
            }
        }
        if let Some(queued_prompts) = &mutation.queued_prompts {
            self.queued_command_ids = queued_prompts
                .iter()
                .map(|queued| queued.command_id.clone())
                .collect();
            self.pending.queued_prompts = Some(queued_prompts.clone());
        }
        if let Some(pending_elicitations) = &mutation.pending_elicitations {
            self.pending.pending_elicitations = Some(pending_elicitations.clone());
        }
        self.pending
            .config_results
            .extend(mutation.config_results.clone());
        if let Some(active_turn) = &mutation.active_turn {
            if let Some(turn) = active_turn
                && turn.steered_into.is_none()
            {
                super::usage::record_turn_selection_at(
                    &self.transaction,
                    session_id,
                    &turn.command_id,
                    &self.usage_configuration,
                    Some(turn.started_at_ms),
                )?;
            }
            self.pending.active_turn = Some(active_turn.clone());
        }
        if mutation.clear_turn_outcome {
            self.pending.clear_turn_outcome = true;
            self.pending.last_turn_outcome = None;
        }
        if let Some(last_turn_outcome) = &mutation.last_turn_outcome {
            self.pending_turns.push(last_turn_outcome.clone());
            self.pending.last_turn_outcome = Some(last_turn_outcome.clone());
        }
        if let Some(result) = &mutation.last_command_result {
            self.pending.last_command_result = Some(result.clone());
        }
        if let Some(cost) = &mutation.provider_cost {
            self.pending.provider_cost = Some(cost.clone());
        }
        self.pending_events.extend(
            mutation
                .api_events
                .iter()
                .filter(|event| {
                    (!matches!(event, ApiEventData::InputRequired { .. })
                        || event_ordinal > self.input_required_event_frontier)
                        && (!matches!(event, ApiEventData::InputResolved { .. })
                            || event_ordinal > self.operator_away_event_frontier)
                })
                .cloned()
                .map(|event| (mutation.last_activity_at_ms.unwrap_or(0), event)),
        );
        self.applied_ordinal = event_ordinal;
        event_digest.clone_into(&mut self.applied_digest);
        // The caller must follow with apply_steering before the page flushes,
        // or the sidecar stays at its previous frontier.
        self.steering_observed = false;
        self.dirty = true;
        Ok(ProjectionApplyOutcome::Applied)
    }

    /// Fold one event's steering transition into the page. Call after
    /// [`Self::apply`] so a queue removal in the same event resolves a hold.
    pub fn apply_steering(&mut self, transition: Option<&mj_core::relay::SteeringEvent>) {
        self.steering_observed = true;
        if let Some(transition) = transition {
            // An unconfirmed delivery or interrupted steer names an operation
            // this projection never saw queued (its state predates the
            // projection); without the operation there is no held prompt to
            // record, so the state stays unknown. Every other transition is an
            // outcome whose result the projection can state.
            if self.steering_known
                || !matches!(
                    transition,
                    mj_core::relay::SteeringEvent::DeliveryUnconfirmed { .. }
                        | mj_core::relay::SteeringEvent::Interrupted { .. }
                )
            {
                self.steering_known = true;
            }
            transition.clone().apply(&mut self.steering);
        }
        mj_core::relay::SteeringEvent::finalize(&mut self.steering, &self.queued_command_ids);
    }

    /// Publish a session title with the same SQLite commit as its relay page.
    /// A checkpoint can retire the actor immediately after this commit.
    pub fn set_resolved_title(&self, title: Option<&str>) -> Result<()> {
        self.transaction.execute(
            "UPDATE sessions SET acp_session_title = ?2
             WHERE session_id = ?1 AND acp_session_title IS NOT ?2",
            params![self.session_id, title],
        )?;
        Ok(())
    }

    /// Persist the coalesced final state of this page. Intermediate event
    /// frontiers are useful only for chain validation: a page commits or rolls
    /// back as a unit, so writing them individually adds no recovery value.
    pub fn flush(&mut self) -> Result<()> {
        if !self.dirty {
            return Ok(());
        }
        let tx = &self.transaction;
        let session_id = self.session_id;
        if let Some(execution) = self.pending.execution {
            let (state, started_at_ms) = materialized_execution_columns(execution);
            tx.execute(
                "UPDATE materialized_sessions
                 SET execution_state = ?2, running_started_at_ms = ?3
                 WHERE session_id = ?1",
                params![session_id, state, started_at_ms],
            )?;
        }
        if let Some(title) = &self.pending.session_title {
            tx.execute(
                "UPDATE materialized_sessions SET session_title = ?2 WHERE session_id = ?1",
                params![session_id, title],
            )?;
        }
        if let Some(configuration) = &self.pending.configuration {
            tx.execute(
                "UPDATE materialized_sessions SET configuration_json = ?2 WHERE session_id = ?1",
                params![session_id, serde_json::to_string(configuration)?],
            )?;
        }
        for pending in self.pending_transcript.values() {
            match &pending.final_mutation {
                TranscriptMutation::Upsert(item) => {
                    // A remove followed by an upsert deliberately starts a new
                    // item identity. Preserve that boundary even though other
                    // repeated updates are coalesced to one write.
                    if pending.remove_before_upsert {
                        tx.execute(
                            "DELETE FROM materialized_transcript_items
                             WHERE session_id = ?1 AND stable_id = ?2",
                            params![session_id, item.stable_id],
                        )?;
                    }
                    upsert_transcript_item(tx, session_id, item)?;
                }
                TranscriptMutation::Remove { stable_id } => {
                    tx.execute(
                        "DELETE FROM materialized_transcript_items
                         WHERE session_id = ?1 AND stable_id = ?2",
                        params![session_id, stable_id],
                    )?;
                }
            }
        }
        if let Some(queued_prompts) = &self.pending.queued_prompts {
            replace_materialized_queue(tx, session_id, queued_prompts)?;
        }
        if let Some(pending_elicitations) = &self.pending.pending_elicitations {
            tx.execute(
                "UPDATE materialized_sessions
                 SET pending_elicitations_json = ?2 WHERE session_id = ?1",
                params![session_id, serde_json::to_string(pending_elicitations)?],
            )?;
        }
        for (recorded_at_ms, event) in &self.pending_events {
            events::insert_api_event(tx, session_id, *recorded_at_ms, event)?;
        }
        for turn in &self.pending_turns {
            tx.execute("INSERT OR REPLACE INTO session_turn_usage(session_id, command_id, completed_ordinal, turn_start_position, body) VALUES (?1, ?2, ?3, ?4, ?5)", params![session_id, turn.command_id, turn.completed_ordinal, turn.turn_start_position, serialize_turn_outcome(turn)?])?;
        }
        if let Some(cost) = &self.pending.provider_cost {
            tx.execute(
                "INSERT OR REPLACE INTO session_provider_cost(session_id, body) VALUES (?1, ?2)",
                params![session_id, serde_json::to_string(cost)?],
            )?;
        }
        for (command_id, error) in &self.pending.config_results {
            tx.execute("INSERT OR REPLACE INTO api_config_results(session_id, command_id, error) VALUES (?1, ?2, ?3)", params![session_id, command_id, error])?;
        }
        if let Some(active_turn) = &self.pending.active_turn {
            tx.execute(
                "UPDATE materialized_sessions SET active_turn_json = ?2 WHERE session_id = ?1",
                params![
                    session_id,
                    active_turn
                        .as_ref()
                        .map(serde_json::to_string)
                        .transpose()?
                ],
            )?;
        }
        if self.pending.clear_turn_outcome {
            self.transaction.execute("UPDATE materialized_sessions SET last_turn_outcome_json = NULL WHERE session_id = ?1", [session_id])?;
        }
        if let Some(last_turn_outcome) = &self.pending.last_turn_outcome {
            tx.execute(
                "UPDATE materialized_sessions
                 SET last_turn_outcome_json = ?2 WHERE session_id = ?1",
                params![session_id, serialize_turn_outcome(last_turn_outcome)?],
            )?;
        }
        if let Some(result) = &self.pending.last_command_result {
            tx.execute("UPDATE materialized_sessions SET last_command_result_json = ?2 WHERE session_id = ?1", params![session_id, serde_json::to_string(result)?])?;
        }
        if self.steering_known && self.steering_observed {
            tx.execute(
                "INSERT INTO session_steering(session_id, through_ordinal, through_digest, steering_json)
                 VALUES (?1, ?2, ?3, ?4)
                 ON CONFLICT(session_id) DO UPDATE SET
                     through_ordinal = excluded.through_ordinal,
                     through_digest = excluded.through_digest,
                     steering_json = excluded.steering_json",
                params![
                    session_id,
                    self.applied_ordinal,
                    self.applied_digest,
                    serde_json::to_string(&self.steering)?,
                ],
            )?;
        }
        tx.execute(
            "UPDATE materialized_sessions
             SET last_activity_at_ms = CASE
                     WHEN ?2 IS NULL THEN last_activity_at_ms
                     WHEN last_activity_at_ms IS NULL OR last_activity_at_ms < ?2 THEN ?2
                     ELSE last_activity_at_ms
                 END,
                 applied_event_ordinal = ?3,
                 applied_event_digest = ?4,
                 input_required_event_frontier = max(input_required_event_frontier, ?3),
                 operator_away_event_frontier = max(operator_away_event_frontier, ?3)
             WHERE session_id = ?1",
            params![
                session_id,
                self.pending.last_activity_at_ms,
                self.applied_ordinal,
                self.applied_digest,
            ],
        )?;
        Ok(())
    }
}

/// Apply one relay page in a single transaction. `fill` feeds the page's
/// events through [`ProjectionPage::apply`]; the projection changes and the
/// event frontier commit together only when `fill` succeeds, so callers may
/// acknowledge the page's last ordinal to the relay after this returns.
pub fn apply_projection_page<T>(
    session_id: &str,
    expected_generation: u64,
    fill: impl FnOnce(&mut ProjectionPage<'_>) -> Result<T> + Send + 'static,
) -> Result<T>
where
    T: Send + 'static,
{
    let session_id = session_id.to_owned();
    submit_database_write("apply_projection_page", move |connection| {
        apply_projection_page_with(connection, &session_id, expected_generation, fill)
    })
}

#[cfg(test)]
pub(super) fn apply_projection_page_to<T>(
    path: &Path,
    session_id: &str,
    expected_generation: u64,
    fill: impl FnOnce(&mut ProjectionPage<'_>) -> Result<T>,
) -> Result<T> {
    let mut connection = open(path)?;
    apply_projection_page_with(&mut connection, session_id, expected_generation, fill)
}

pub(super) fn apply_projection_page_with<T>(
    connection: &mut Connection,
    session_id: &str,
    expected_generation: u64,
    fill: impl FnOnce(&mut ProjectionPage<'_>) -> Result<T>,
) -> Result<T> {
    let transaction =
        connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    let mut page = load_projection_page(transaction, session_id, expected_generation)?;
    // Dropping the page on failure rolls the whole transaction back, leaving
    // the projection at the frontier the relay last saw acknowledged.
    let filled = fill(&mut page)?;
    page.flush()?;
    commit_projection_page(page)?;
    Ok(filled)
}

fn commit_projection_page(page: ProjectionPage<'_>) -> Result<()> {
    let questions = page.pending_events.iter().any(|(_, event)| {
        matches!(
            event,
            ApiEventData::InputRequired {
                request: Some(_),
                ..
            } | ApiEventData::InputResolved { .. }
        )
    });
    page.transaction.commit()?;
    if questions {
        crate::mailbox_outbox::notify_mailbox_outbox_changed();
    }
    Ok(())
}

fn load_projection_page<'a>(
    transaction: Transaction<'a>,
    session_id: &'a str,
    expected_generation: u64,
) -> Result<ProjectionPage<'a>> {
    check_generation(&transaction, session_id, expected_generation)?;
    let (applied_ordinal, applied_digest, input_required_event_frontier, operator_away_event_frontier) = transaction
        .query_row(
            "SELECT applied_event_ordinal, applied_event_digest, input_required_event_frontier, operator_away_event_frontier
             FROM materialized_sessions WHERE session_id = ?1",
            [session_id],
            |row| {
                Ok((
                    row.get::<_, u64>(0)?,
                    row.get::<_, String>(1)?,
                    row.get::<_, u64>(2)?,
                    row.get::<_, u64>(3)?,
                ))
            },
        )
        .optional()?
        .with_context(|| format!("unknown session {session_id}"))?;
    validate_relay_event_frontier(
        applied_ordinal,
        &applied_digest,
        "persisted relay event frontier",
    )?;
    let usage_configuration = read_materialized_session_fields(&transaction, session_id)?
        .context("projection session disappeared")?
        .configuration;
    let stored_steering = read_session_steering(&transaction, session_id)?;
    let steering_known = stored_steering.as_ref().is_some_and(|steering| {
        steering.through_ordinal == applied_ordinal && steering.through_digest == applied_digest
    });
    let steering = if steering_known {
        stored_steering.and_then(|steering| steering.steering)
    } else {
        None
    };
    let queued_command_ids = read_materialized_queued_prompts(&transaction, session_id)?
        .into_iter()
        .map(|queued| queued.command_id)
        .collect();
    Ok(ProjectionPage {
        session_id,
        transaction,
        applied_ordinal,
        applied_digest,
        input_required_event_frontier,
        operator_away_event_frontier,
        dirty: false,
        pending: MaterializedSessionMutation::default(),
        pending_transcript: BTreeMap::new(),
        pending_turns: Vec::new(),
        usage_configuration,
        pending_events: Vec::new(),
        steering,
        steering_known,
        steering_observed: true,
        queued_command_ids,
    })
}

/// Apply exactly one relay event, as a page of one.
pub fn apply_projection_event(
    session_id: &str,
    expected_generation: u64,
    event_ordinal: u64,
    previous_event_digest: &str,
    event_digest: &str,
    mutation: &MaterializedSessionMutation,
) -> Result<ProjectionApplyOutcome> {
    let session_id = session_id.to_owned();
    let previous_event_digest = previous_event_digest.to_owned();
    let event_digest = event_digest.to_owned();
    let mutation = mutation.clone();
    submit_database_write("apply_projection_event", move |connection| {
        apply_projection_page_with(connection, &session_id, expected_generation, |page| {
            page.apply(
                event_ordinal,
                &previous_event_digest,
                &event_digest,
                &mutation,
            )
        })
    })
}

#[cfg(test)]
pub(super) fn apply_projection_event_to(
    path: &Path,
    session_id: &str,
    expected_generation: u64,
    event_ordinal: u64,
    previous_event_digest: &str,
    event_digest: &str,
    mutation: &MaterializedSessionMutation,
) -> Result<ProjectionApplyOutcome> {
    apply_projection_page_to(path, session_id, expected_generation, |page| {
        page.apply(event_ordinal, previous_event_digest, event_digest, mutation)
    })
}

/// Advance the persisted detach/read receipt monotonically. A receipt cannot
/// acknowledge an event the controller projection has not durably applied.
pub fn advance_viewed_through_event_ordinal(session_id: &str, through: u64) -> Result<u64> {
    let session_id = session_id.to_owned();
    submit_database_write("advance_viewed_through_event_ordinal", move |_| {
        advance_viewed_through_event_ordinal_to(&database_path(), &session_id, through)
    })
}

pub(super) fn advance_viewed_through_event_ordinal_to(
    path: &Path,
    session_id: &str,
    through: u64,
) -> Result<u64> {
    let mut connection = open(path)?;
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    let applied = tx
        .query_row(
            "SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id = ?1",
            [session_id],
            |row| row.get::<_, u64>(0),
        )
        .optional()?
        .with_context(|| format!("unknown session {session_id}"))?;
    if through > applied {
        bail!(
            "cannot acknowledge event ordinal {through} for session {session_id}; projection is at {applied}"
        );
    }
    tx.execute(
        "UPDATE sessions
         SET viewed_through_event_ordinal = max(viewed_through_event_ordinal, ?2)
         WHERE session_id = ?1",
        params![session_id, through],
    )?;
    let receipt = tx.query_row(
        "SELECT viewed_through_event_ordinal FROM sessions WHERE session_id = ?1",
        [session_id],
        |row| row.get::<_, u64>(0),
    )?;
    tx.commit()?;
    Ok(receipt)
}

/// Decode a stored transcript body, merging runs of streamed text chunks.
///
/// Rows written before streamed text was merged on the way in hold one chunk
/// per token, which costs far more memory decoded than the text it carries.
/// Collapsing them here shrinks long sessions without rewriting stored JSON.
fn decode_transcript_body(body_json: &str, session_id: &str) -> Result<TranscriptBody> {
    let mut body: TranscriptBody = serde_json::from_str(body_json)
        .with_context(|| format!("parse materialized transcript body for session {session_id}"))?;
    match &mut body {
        TranscriptBody::Agent { chunks, .. } | TranscriptBody::Thought { chunks, .. } => {
            mj_core::transcript::coalesce_content_chunks(chunks);
        }
        _ => {}
    }
    Ok(body)
}

/// Read complete authorization and recent replies in one consistent snapshot.
/// Runs on the continuation service's blocking pool, never a render/event loop.
pub fn load_continuation_evidence(
    session_id: &str,
    ordinal: u64,
    digest: &str,
) -> Result<mj_core::continuation::ContinuationEvidence> {
    load_continuation_evidence_from(&database_path(), session_id, ordinal, digest)
}

pub(super) fn load_continuation_evidence_from(
    path: &Path,
    session_id: &str,
    ordinal: u64,
    digest: &str,
) -> Result<mj_core::continuation::ContinuationEvidence> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let fields = read_materialized_session_fields(&connection, session_id)?
        .context("continuation projection is missing")?;
    anyhow::ensure!(
        fields.applied_event_ordinal == ordinal && fields.applied_event_digest == digest,
        "continuation projection changed"
    );
    let mut statement = connection.prepare(
        "SELECT stable_id, position, latest_content_event_ordinal, created_at_ms,
                last_changed_at_ms, body_json
         FROM materialized_transcript_items WHERE session_id = ?1
         AND (json_extract(body_json, '$.kind') IN ('user', 'agent')
              OR stable_id LIKE 'context-cleared:%')
         ORDER BY position DESC, stable_id DESC",
    )?;
    let rows = statement.query_map([session_id], |row| {
        Ok((
            row.get::<_, String>(0)?,
            row.get::<_, u64>(1)?,
            row.get::<_, Option<u64>>(2)?,
            row.get::<_, i64>(3)?,
            row.get::<_, i64>(4)?,
            row.get::<_, String>(5)?,
        ))
    })?;
    mj_transcript::authorization::evidence_from_items(rows.map(|row| {
        let (
            stable_id,
            position,
            latest_content_event_ordinal,
            created_at_ms,
            last_changed_at_ms,
            body_json,
        ) = row?;
        // Refuse exceptionally large source messages rather than clip consent.
        anyhow::ensure!(
            body_json.len() <= 1024 * 1024,
            "continuation source message exceeds budget"
        );
        Ok(Arc::new(TranscriptItem {
            stable_id,
            position,
            latest_content_event_ordinal,
            created_at_ms,
            last_changed_at_ms,
            body: decode_transcript_body(&body_json, session_id)?,
        }))
    }))
}

#[cfg(test)]
mod query_plan_tests {
    use super::*;

    #[test]
    fn a_projection_behind_the_snapshot_cannot_vouch_for_a_brief() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let id = "receipt";
        save_session_to(&path, &test_session(id, "project")).unwrap();
        save_materialized_session_to(&path, &MaterializedSession::empty(id)).unwrap();
        let connection = open(&path).unwrap();
        // The brief finished at ordinal 7; the projection applied through 5.
        connection
            .execute(
                "INSERT INTO session_turn_usage(session_id, command_id, completed_ordinal, body)
                 VALUES (?1, 'brief', 9, '{\"accepted_ordinal\":7}')",
                [id],
            )
            .unwrap();
        let apply_through = |ordinal: u64| {
            connection
                .execute(
                    "UPDATE materialized_sessions SET applied_event_ordinal = ?2 WHERE session_id = ?1",
                    params![id, ordinal],
                )
                .unwrap();
        };
        let receipt = |command: &str, through: u64| {
            load_prompt_receipt_through_from(&path, id, command, through).unwrap()
        };

        apply_through(5);
        assert_eq!(receipt("brief", 12), PromptReceipt::Behind);
        assert_eq!(receipt("other", 12), PromptReceipt::Behind);

        apply_through(12);
        assert_eq!(receipt("brief", 12), PromptReceipt::Accepted(7));
        assert_eq!(receipt("other", 12), PromptReceipt::Absent);
        assert_eq!(receipt("brief", 3), PromptReceipt::Accepted(7));
    }

    #[test]
    fn last_command_result_round_trips_and_rewind_clears_it() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let id = "command-result";
        save_session_to(&path, &test_session(id, "project")).unwrap();
        let mut initial = MaterializedSession::empty(id);
        save_materialized_session_to(&path, &initial).unwrap();
        let mut result = mj_core::event_outcome::CommandResult::worker(
            "clear",
            mj_core::relay::RelayCommandKind::ClearContext,
            mj_core::event_outcome::CommandResultKind::Succeeded,
            None,
            None,
        );
        result.accepted_ordinal = Some(1);
        let mutation = MaterializedSessionMutation {
            last_command_result: Some(result.clone()),
            ..Default::default()
        };
        apply_projection_page_test(&path, id, |page| {
            page.apply(
                1,
                mj_core::relay::RELAY_EVENT_GENESIS_DIGEST,
                &"1".repeat(64),
                &mutation,
            )?;
            page.apply_steering(None);
            Ok(())
        })
        .unwrap();
        let saved = load_materialized_session_from(&path, id).unwrap().unwrap();
        assert_eq!(saved.last_command_result, Some(result));
        initial.last_command_result = None;
        save_materialized_session_to(&path, &initial).unwrap();
        assert_eq!(
            load_materialized_session_from(&path, id)
                .unwrap()
                .unwrap()
                .last_command_result,
            None
        );
    }

    #[test]
    fn transcript_page_and_old_unsettled_scan_use_metadata_indexes() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("mj.sqlite3");
        let connection = open(&path).unwrap();
        let explain = |sql: &str, arguments: &[&dyn rusqlite::ToSql]| {
            connection
                .prepare(&format!("EXPLAIN QUERY PLAN {sql}"))
                .unwrap()
                .query_map(arguments, |row| row.get::<_, String>(3))
                .unwrap()
                .collect::<rusqlite::Result<Vec<_>>>()
                .unwrap()
                .join("\n")
        };
        let page = explain(
            &filtered_transcript_page_sql(),
            &[&"session", &0, &10, &"[]", &1, &20],
        );
        assert!(
            page.contains("materialized_transcript_update_ordinal"),
            "{page}"
        );
        assert!(!page.contains("TEMP B-TREE"), "{page}");
        let open = explain(ACTOR_UNSETTLED_ITEMS_SQL, &[&"session", &20]);
        assert!(open.contains("materialized_transcript_unsettled"), "{open}");
        assert!(
            !open.contains("SCAN") && !open.contains("TEMP B-TREE"),
            "{open}"
        );
        let ranges = explain(&actor_unsettled_turns_sql(), &[&"session", &20]);
        assert!(
            ranges.contains("materialized_transcript_unsettled"),
            "{ranges}"
        );
        assert!(!ranges.contains("TEMP B-TREE"), "{ranges}");
    }
}

#[cfg(test)]
mod tool_detail_tests {
    use super::*;
    use mj_core::transcript::{TerminalOutputRecord, ToolCallDetailResult};

    #[test]
    fn load_tool_call_detail_reads_inline_spills_and_reports_missing_or_corrupt_frames() {
        let directory = tempfile::tempdir().unwrap();
        let path = directory.path().join("hel.sqlite3");
        let session_id = "session-detail";
        let stable_id = "terminal:parked";
        save_session_to(&path, &test_session(session_id, "project")).unwrap();
        let full = TranscriptBody::terminal_output(TerminalOutputRecord {
            terminal_id: "parked".into(),
            output: "captured output\n".repeat(8192).into(),
            truncated: false,
            exit_code: Some(1),
            signal: None,
        });
        let mut projection = MaterializedSession::empty(session_id);
        projection.applied_event_ordinal = 1;
        projection.applied_event_digest = "a".repeat(64);
        projection.transcript.push(Arc::new(TranscriptItem {
            stable_id: stable_id.into(),
            position: 1,
            latest_content_event_ordinal: None,
            created_at_ms: 100,
            last_changed_at_ms: 100,
            body: full.clone(),
        }));
        save_materialized_session_to(&path, &projection).unwrap();
        let lookup = || load_tool_call_detail_from(&path, session_id, stable_id).unwrap();
        assert!(
            load_tool_call_detail_from(&path, session_id, "missing")
                .unwrap()
                .is_none()
        );
        assert_eq!(
            lookup(),
            Some(ToolCallDetailResult::Full { body: full.clone() })
        );

        let spilled = spill_and_trim_settled_tools_through_from(&path, session_id, 1).unwrap();
        let [(id, summary)] = spilled.as_slice() else {
            panic!("expected one spill")
        };
        assert_eq!(id, stable_id);
        assert!(summary.detail_trimmed());
        assert_eq!(lookup(), Some(ToolCallDetailResult::Full { body: full }));
        let frame_path = directory.path().join("tool-details/session-detail.mjtd");
        std::fs::write(&frame_path, b"corrupt spill").unwrap();
        let unavailable = lookup();
        assert!(
            matches!(unavailable, Some(ToolCallDetailResult::Unavailable { summary: Some(body), .. }) if body == *summary)
        );
        std::fs::remove_file(frame_path).unwrap();
        assert!(
            matches!(lookup(), Some(ToolCallDetailResult::Unavailable { summary: Some(body), reason }) if body == *summary && reason.contains(".mjtd"))
        );
    }
}

fn mailbox_path(path: mj_core::storage::ProjectedMailboxPath) -> &'static str {
    use mj_core::storage::ProjectedMailboxPath::*;
    match path {
        Wake => "wake",
        Prompt => "prompt",
        ToolHook => "tool_hook",
        Steering => "steering",
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProjectedMailboxDelivery {
    pub event_key: String,
    pub created_at_ms: Option<u64>,
    pub sender_session_id: Option<String>,
    pub from_parent: bool,
    pub delivery_path: Option<mj_core::storage::ProjectedMailboxPath>,
    pub status: mj_core::storage::ProjectedMailboxStatus,
    pub carrier_command_id: Option<String>,
    pub accepted_ordinal: Option<u64>,
    pub reason: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ChildReportView {
    pub turn: MaterializedTurnOutcome,
    pub command_id: String,
    pub outcome: mj_core::state::TurnOutcomeKind,
    pub turn_start_position: u64,
    pub completed_ordinal: u64,
    pub final_message: Option<String>,
    pub handback: Option<mj_core::subagent::SubagentHandback>,
}

fn projected_turns(conn: &Connection, session_id: &str) -> Result<Vec<MaterializedTurnOutcome>> {
    let mut statement = conn.prepare(
        "SELECT body FROM session_turn_usage WHERE session_id=?1 ORDER BY completed_ordinal DESC",
    )?;
    let mut turns = statement
        .query_map([session_id], |row| row.get::<_, String>(0))?
        .map(|row| deserialize_turn_outcome(&row?))
        .collect::<Result<Vec<_>>>()?;
    // A restored or seeded projection may contain its latest turn without a
    // usage row. Its own latest turn precedes retained historical usage.
    let latest: Option<String> = conn
        .query_row(
            "SELECT last_turn_outcome_json FROM materialized_sessions WHERE session_id=?1",
            [session_id],
            |row| row.get(0),
        )
        .optional()?
        .flatten();
    if let Some(latest) = latest {
        let latest = deserialize_turn_outcome(&latest)?;
        turns.retain(|turn| turn.command_id != latest.command_id);
        turns.insert(0, latest);
    }
    Ok(turns)
}

fn turn_handbacks(
    conn: &Connection,
    session_id: &str,
) -> Result<BTreeMap<String, mj_core::subagent::SubagentHandback>> {
    let mut statement = conn.prepare("SELECT root_command_id,message,recorded_at_ms FROM subagent_turn_handbacks WHERE session_id=?1")?;
    let mut reports: BTreeMap<String, mj_core::subagent::SubagentHandback> = statement
        .query_map([session_id], |row| {
            let command_id: String = row.get(0)?;
            Ok((
                command_id.clone(),
                mj_core::subagent::SubagentHandback {
                    command_id,
                    message: row.get(1)?,
                    recorded_at_ms: row.get(2)?,
                },
            ))
        })?
        .collect::<rusqlite::Result<_>>()?;
    let old: Option<(String, String, i64)> = conn.query_row("SELECT handback_command_id,handback_message,handback_recorded_at_ms FROM subagent_handbacks WHERE child_session_id=?1 AND handback_command_id IS NOT NULL AND handback_message IS NOT NULL AND handback_recorded_at_ms IS NOT NULL", [session_id], |row| Ok((row.get(0)?,row.get(1)?,row.get(2)?))).optional()?;
    if let Some((command_id, message, recorded_at_ms)) = old {
        reports
            .entry(mj_core::continuation::carried_command(&command_id).to_owned())
            .or_insert(mj_core::subagent::SubagentHandback {
                command_id,
                message,
                recorded_at_ms,
            });
    }
    Ok(reports)
}

/// Read the delivery facts and their current turn outcomes in one store snapshot.
pub fn load_projected_mailbox_deliveries(
    conn: &Connection,
    session_id: &str,
) -> Result<Vec<ProjectedMailboxDelivery>> {
    let turns = projected_turns(conn, session_id)?;
    let reports = turn_handbacks(conn, session_id)?;
    load_projected_mailbox_deliveries_from_parts(conn, session_id, &turns, &reports)
}

fn load_projected_mailbox_deliveries_from_parts(
    conn: &Connection,
    session_id: &str,
    turns: &[MaterializedTurnOutcome],
    reports: &BTreeMap<String, mj_core::subagent::SubagentHandback>,
) -> Result<Vec<ProjectedMailboxDelivery>> {
    use mj_core::event_outcome::TurnResultKind;
    use mj_core::storage::{ProjectedMailboxPath as Path, ProjectedMailboxStatus as Status};
    let active: Option<String> = conn
        .query_row(
            "SELECT active_turn_json FROM materialized_sessions WHERE session_id=?1",
            [session_id],
            |row| row.get(0),
        )
        .optional()?
        .flatten();
    let active = active
        .as_deref()
        .map(serde_json::from_str::<MaterializedTurn>)
        .transpose()?;
    let active_root = active
        .as_ref()
        .map(|turn| mj_core::continuation::carried_command(&turn.command_id));
    let queued = read_materialized_queued_command_ids(conn, session_id)?;
    let queued_roots: HashSet<&str> = queued
        .iter()
        .map(|id| mj_core::continuation::carried_command(id))
        .collect();
    // `turns` is newest-first. Index each root once: the first entry is the
    // turn the parent sees, and a later (older) entry says whether an
    // interrupted or cancelled attempt preceded it.
    let mut turns_by_root: HashMap<&str, (&MaterializedTurnOutcome, bool)> = HashMap::new();
    for turn in turns {
        let root = mj_core::continuation::carried_command(&turn.command_id);
        match turns_by_root.entry(root) {
            std::collections::hash_map::Entry::Vacant(entry) => {
                entry.insert((turn, false));
            }
            std::collections::hash_map::Entry::Occupied(mut entry) => {
                if matches!(
                    turn.result().kind,
                    TurnResultKind::Interrupted | TurnResultKind::Cancelled
                ) {
                    entry.get_mut().1 = true;
                }
            }
        }
    }
    let mut statement = conn.prepare("SELECT event_key,sender_session_id,from_parent,delivery_path,carrier_command_id,explicitly_acknowledged,accepted_ordinal,discarded_reason FROM mailbox_delivery_state WHERE session_id=?1 ORDER BY event_key")?;
    let rows = statement.query_map([session_id], |row| {
        Ok((
            row.get::<_, String>(0)?,
            row.get::<_, Option<String>>(1)?,
            row.get::<_, bool>(2)?,
            row.get::<_, Option<String>>(3)?,
            row.get::<_, Option<String>>(4)?,
            row.get::<_, bool>(5)?,
            row.get::<_, Option<u64>>(6)?,
            row.get::<_, Option<String>>(7)?,
        ))
    })?;
    let mut deliveries = BTreeMap::new();
    for row in rows {
        let (
            event_key,
            sender_session_id,
            from_parent,
            path,
            carrier,
            ack,
            accepted_ordinal,
            discarded,
        ) = row?;
        let delivery_path = match path.as_deref() {
            None => None,
            Some("wake") => Some(Path::Wake),
            Some("prompt") => Some(Path::Prompt),
            Some("tool_hook") => Some(Path::ToolHook),
            Some("steering") => Some(Path::Steering),
            Some(other) => bail!("unknown mailbox delivery path {other}"),
        };
        let mut reason = None;
        let status = if ack {
            Status::Acknowledged
        } else if let Some(root) = carrier.as_deref() {
            if reports.contains_key(root) {
                Status::Acknowledged
            } else if active_root == Some(root) || queued_roots.contains(root) {
                Status::Sent
            } else if let Some((turn, earlier_interrupted_or_cancelled)) =
                turns_by_root.get(root).copied()
            {
                if matches!(&turn.outcome, mj_core::state::TurnOutcomeKind::Completed { stop_reason } if stop_reason == mj_core::acp::PROMPT_UNANSWERED_STOP_REASON)
                {
                    // An empty recovery cannot say what the interrupted attempt saw.
                    let interrupted =
                        mj_core::continuation::is_restart_continuation(&turn.command_id)
                            && earlier_interrupted_or_cancelled;
                    if interrupted {
                        Status::Unknown
                    } else {
                        Status::Unanswered
                    }
                } else {
                    let result = turn.result();
                    match result.kind {
                        TurnResultKind::Completed => Status::Acknowledged,
                        TurnResultKind::Failed | TurnResultKind::Rejected => {
                            reason = result.message;
                            Status::Failed
                        }
                        TurnResultKind::Cancelled
                        | TurnResultKind::Interrupted
                        | TurnResultKind::InputRequired => Status::Unknown,
                    }
                }
            } else {
                Status::Sent
            }
        } else if let Some(discarded) = discarded {
            reason = Some(discarded);
            Status::Failed
        } else if accepted_ordinal.is_some() {
            Status::Accepted
        } else {
            Status::Unknown
        };
        deliveries.insert(
            event_key.clone(),
            ProjectedMailboxDelivery {
                event_key,
                created_at_ms: None,
                sender_session_id,
                from_parent,
                delivery_path,
                status,
                carrier_command_id: carrier,
                accepted_ordinal,
                reason,
            },
        );
    }
    let mut outbox = conn.prepare("SELECT event_key,event_json,accepted_at IS NOT NULL,failure,accepted_ordinal FROM mailbox_outbox WHERE target_session_id=?1 ORDER BY event_key")?;
    let rows = outbox.query_map([session_id], |row| {
        Ok((
            row.get::<_, String>(0)?,
            row.get::<_, String>(1)?,
            row.get::<_, bool>(2)?,
            row.get::<_, Option<String>>(3)?,
            row.get::<_, Option<u64>>(4)?,
        ))
    })?;
    for row in rows {
        let (event_key, json, accepted, failure, accepted_ordinal) = row?;
        let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(&json)?;
        let sender_session_id = match &event.body {
            mj_core::mailbox::MailboxEventBody::SessionMessage {
                from: mj_core::mailbox::Sender::Session { id, .. },
                ..
            } => Some(id.clone()),
            _ => None,
        };
        if let Some(existing) = deliveries.get_mut(&event_key) {
            existing.created_at_ms = Some(event.created_at_ms);
            if existing.sender_session_id.is_none() {
                existing.sender_session_id = sender_session_id;
            }
            existing.from_parent |= event.is_parent_message();
            if existing.accepted_ordinal.is_none()
                && existing.carrier_command_id.is_none()
                && existing.status == Status::Unknown
            {
                existing.status = if failure.is_some() {
                    Status::Failed
                } else if accepted {
                    Status::Unknown
                } else {
                    Status::Queued
                };
                existing.reason = failure.clone();
            }
            if existing.accepted_ordinal.is_none() {
                existing.accepted_ordinal = accepted_ordinal;
            }
            continue;
        }
        let status = if failure.is_some() {
            Status::Failed
        } else if accepted {
            Status::Unknown
        } else {
            Status::Queued
        };
        deliveries.insert(
            event_key.clone(),
            ProjectedMailboxDelivery {
                event_key,
                created_at_ms: Some(event.created_at_ms),
                sender_session_id,
                from_parent: event.is_parent_message(),
                delivery_path: None,
                status,
                carrier_command_id: None,
                accepted_ordinal,
                reason: failure,
            },
        );
    }
    Ok(deliveries.into_values().collect())
}

pub fn projected_mailbox_deliveries(session_id: &str) -> Result<Vec<ProjectedMailboxDelivery>> {
    projected_mailbox_deliveries_from(&database_path(), session_id)
}

pub fn projected_mailbox_deliveries_from(
    path: &Path,
    session_id: &str,
) -> Result<Vec<ProjectedMailboxDelivery>> {
    let mut reader = open_reader(path)?;
    let tx = reader.transaction()?;
    load_projected_mailbox_deliveries(&tx, session_id)
}

/// Select the latest substantive child turn, including pre-sidecar wakes.
pub fn load_child_report_view(
    conn: &Connection,
    session_id: &str,
) -> Result<Option<ChildReportView>> {
    let reports = turn_handbacks(conn, session_id)?;
    let turns = projected_turns(conn, session_id)?;
    load_child_report_view_from_parts(conn, session_id, &turns, &reports)
}

fn load_child_report_view_from_parts(
    conn: &Connection,
    session_id: &str,
    turns: &[MaterializedTurnOutcome],
    reports: &BTreeMap<String, mj_core::subagent::SubagentHandback>,
) -> Result<Option<ChildReportView>> {
    use mj_core::event_outcome::TurnResultKind;
    for turn in turns {
        let root = mj_core::continuation::carried_command(&turn.command_id);
        let handback = reports.get(root).cloned();
        let start = turn
            .turn_start_position
            .or(turn.accepted_ordinal)
            .unwrap_or(turn.completed_ordinal);
        if mj_core::continuation::carries_mailbox_wake(&turn.command_id) && handback.is_none() {
            if matches!(&turn.outcome, mj_core::state::TurnOutcomeKind::Completed { stop_reason } if stop_reason == mj_core::acp::PROMPT_UNANSWERED_STOP_REASON)
            {
                continue;
            }
            if matches!(
                turn.outcome.result().kind,
                TurnResultKind::Interrupted | TurnResultKind::Cancelled
            ) {
                let output: bool = conn.query_row("SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND position>?2 AND position<=?3 AND item_kind IN ('agent','thought','tool'))", params![session_id,start,turn.completed_ordinal], |row| row.get(0))?;
                if !output {
                    continue;
                }
            }
        }
        let final_message = match &handback {
            Some(handback) => Some(handback.message.clone()),
            None => last_materialized_agent_message_within(
                conn,
                session_id,
                start,
                turn.completed_ordinal,
            )?,
        };
        return Ok(Some(ChildReportView {
            turn: turn.clone(),
            command_id: turn.command_id.clone(),
            outcome: turn.outcome.clone(),
            turn_start_position: start,
            completed_ordinal: turn.completed_ordinal,
            final_message,
            handback,
        }));
    }
    Ok(None)
}

pub fn child_report_view(session_id: &str) -> Result<Option<ChildReportView>> {
    child_report_view_from(&database_path(), session_id)
}

pub fn child_report_view_from(path: &Path, session_id: &str) -> Result<Option<ChildReportView>> {
    let mut reader = open_reader(path)?;
    let tx = reader.transaction()?;
    load_child_report_view(&tx, session_id)
}

/// One child's turn, report, and mailbox facts, all read from one snapshot.
#[derive(Clone, Debug)]
pub struct ChildProgressSnapshot {
    /// `None` when the session has no materialized projection row.
    pub turn_state: Option<MaterializedTurnState>,
    pub subagent: Option<mj_core::subagent::SubagentRecord>,
    pub report: mj_core::subagent::SubagentReport,
    pub session: Option<SessionRecord>,
    pub report_view: Option<ChildReportView>,
    pub mailbox_deliveries: Vec<ProjectedMailboxDelivery>,
}

/// Read every child's turn, progress, report, and delivery facts from one
/// snapshot, so a turn completing between two reads cannot pair an older
/// finish identity with a newer report.
pub fn load_child_progress_snapshots(
    ids: &[String],
) -> Result<BTreeMap<String, ChildProgressSnapshot>> {
    load_child_progress_snapshots_from(&database_path(), ids)
}

pub(super) fn load_child_progress_snapshots_from(
    path: &Path,
    ids: &[String],
) -> Result<BTreeMap<String, ChildProgressSnapshot>> {
    let mut reader = open_reader(path)?;
    let connection = reader.transaction()?;
    let sessions_root = super::state_io::configured_sessions_root();
    ids.iter()
        .map(|id| {
            let turn_state = read_materialized_turn_state(&connection, id)?;
            let subagent = super::sessions::load_subagent_with(&connection, id)?;
            let report =
                super::sessions::load_subagent_report_with(&connection, id)?.unwrap_or_default();
            let session = super::state_io::load_session_with(&connection, id, &sessions_root)?;
            let turns = projected_turns(&connection, id)?;
            let handbacks = turn_handbacks(&connection, id)?;
            let report_view =
                load_child_report_view_from_parts(&connection, id, &turns, &handbacks)?;
            let mailbox_deliveries =
                load_projected_mailbox_deliveries_from_parts(&connection, id, &turns, &handbacks)?;
            Ok((
                id.clone(),
                ChildProgressSnapshot {
                    turn_state,
                    subagent,
                    report,
                    session,
                    report_view,
                    mailbox_deliveries,
                },
            ))
        })
        .collect()
}

#[cfg(test)]
pub(super) fn apply_projection_page_test<T>(
    path: &Path,
    session_id: &str,
    fill: impl FnOnce(&mut ProjectionPage<'_>) -> Result<T>,
) -> Result<T> {
    let generation = generation_with(&open(path)?, session_id)?;
    apply_projection_page_to(path, session_id, generation, fill)
}
#[cfg(test)]
pub(super) fn apply_projection_page_with_test<T>(
    connection: &mut Connection,
    session_id: &str,
    fill: impl FnOnce(&mut ProjectionPage<'_>) -> Result<T>,
) -> Result<T> {
    let generation = generation_with(connection, session_id)?;
    apply_projection_page_with(connection, session_id, generation, fill)
}
#[cfg(test)]
pub(super) fn apply_projection_event_test(
    path: &Path,
    session_id: &str,
    ordinal: u64,
    previous: &str,
    digest: &str,
    mutation: &MaterializedSessionMutation,
) -> Result<ProjectionApplyOutcome> {
    let generation = generation_with(&open(path)?, session_id)?;
    apply_projection_event_to(
        path, session_id, generation, ordinal, previous, digest, mutation,
    )
}
#[cfg(test)]
pub(super) fn install_live_session_baseline_test(
    path: &Path,
    materialized: &MaterializedSession,
    baseline: &mj_core::relay::LiveSessionBaseline,
) -> Result<bool> {
    let generation = generation_with(&open(path)?, &materialized.session_id)?;
    install_live_session_baseline_to(path, materialized, baseline, generation)
}
#[cfg(test)]
pub(super) fn repair_materialized_session_if_current_test(
    path: &Path,
    materialized: &MaterializedSession,
    ordinal: u64,
    digest: &str,
) -> Result<bool> {
    let generation = generation_with(&open(path)?, &materialized.session_id)?;
    repair_materialized_session_if_current_to(path, materialized, generation, ordinal, digest)
}
