//! Durable mailbox event outbox. Delivery is owned by the controller service.

use super::*;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MailboxSubmissionState {
    Pending,
    Accepted(u64),
    Discarded,
    Failed(String),
    Uncertain(String),
}

#[derive(Debug, Clone)]
pub struct ActorSubmissionSnapshot {
    pub state: Option<SessionState>,
    pub close_kind: Option<mj_core::state::move_machine::CloseKind>,
    pub archived: bool,
    pub is_subagent: bool,
    pub resume_with_parent: bool,
    pub mailbox: Option<MailboxSubmissionState>,
}

pub fn actor_submission_check(
    session_id: &str,
    mailbox_event_key: Option<&str>,
) -> Result<ActorSubmissionSnapshot> {
    use mj_core::state::move_machine::CloseKind;
    let mut connection = open_reader(&database_path())?;
    let tx = connection.transaction()?;
    let session: Option<(String, Option<String>, bool)> = tx
        .query_row(
            "SELECT state, close_kind, archived FROM sessions WHERE session_id=?1",
            [session_id],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
        )
        .optional()?;
    let (state, close_kind, archived) = match session {
        Some((state, kind, archived)) => (
            Some(SessionState::from_stored(&state).context("invalid session state")?),
            kind.map(|s| CloseKind::from_stored(&s).context("invalid close kind"))
                .transpose()?,
            archived,
        ),
        None => (None, None, false),
    };
    let resume: Option<bool> = tx
        .query_row(
            "SELECT COALESCE(json_extract(record_json, '$.resume_with_parent'), 0) FROM subagent_sessions WHERE child_session_id=?1",
            [session_id],
            |row| row.get(0),
        )
        .optional()?;
    let mailbox = mailbox_event_key
        .map(|key| -> Result<_> {
            let (accepted, ordinal, failure, uncertainty) =
                mailbox_delivery_row_with(&tx, session_id, key)?
                    .ok_or(rusqlite::Error::QueryReturnedNoRows)
                    .with_context(|| {
                        format!("read mailbox delivery {key} for session {session_id}")
                    })?;
            Ok(match (failure, uncertainty, accepted) {
                (Some(reason), _, _) if reason == MAILBOX_CLEARED_REASON => {
                    MailboxSubmissionState::Discarded
                }
                (Some(reason), _, _) => MailboxSubmissionState::Failed(reason),
                (None, Some(reason), _) => MailboxSubmissionState::Uncertain(reason),
                (None, None, true) => MailboxSubmissionState::Accepted(
                    ordinal.context("accepted mailbox event has no relay ordinal")?,
                ),
                (None, None, false) => MailboxSubmissionState::Pending,
            })
        })
        .transpose()?;
    Ok(ActorSubmissionSnapshot {
        state,
        close_kind,
        archived,
        is_subagent: resume.is_some(),
        resume_with_parent: resume.unwrap_or(false),
        mailbox,
    })
}

/// Whether an event still needs delivery or its acceptance is uncertain.
pub fn session_has_undelivered_mailbox_events(session_id: &str) -> Result<bool> {
    let connection = open_reader(&database_path())?;
    session_has_undelivered_mailbox_events_with(&connection, session_id)
}

pub(super) fn session_has_undelivered_mailbox_events_with(
    connection: &Connection,
    session_id: &str,
) -> Result<bool> {
    Ok(connection.query_row(
        "SELECT EXISTS(SELECT 1 FROM mailbox_outbox o WHERE o.target_session_id = ?1 AND o.failure IS NULL AND (o.accepted_at IS NULL OR EXISTS (SELECT 1 FROM mailbox_delivery_attempts a WHERE a.event_key = o.event_key AND a.uncertain_reason IS NOT NULL)))",
        [session_id], |row| row.get(0),
    )?)
}

pub const MAILBOX_CLEARED_REASON: &str = mj_core::mailbox::delivery_machine::CLEARED_REASON;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum MailboxDeliveryState {
    Pending,
    Accepted(u64),
    Discarded,
    Failed(String),
}

/// Durable status is authoritative even for delivery batches fetched earlier.
pub fn mailbox_delivery_state(session_id: &str, event_key: &str) -> Result<MailboxDeliveryState> {
    let connection = open_reader(&database_path())?;
    mailbox_delivery_state_with(&connection, session_id, event_key)
}

fn mailbox_delivery_state_with(
    connection: &Connection,
    session_id: &str,
    event_key: &str,
) -> Result<MailboxDeliveryState> {
    Ok(mailbox_delivery_state_and_uncertainty_with(connection, session_id, event_key)?.0)
}

pub fn mailbox_delivery_state_and_uncertainty(
    session_id: &str,
    event_key: &str,
) -> Result<(MailboxDeliveryState, Option<String>)> {
    let connection = open_reader(&database_path())?;
    mailbox_delivery_state_and_uncertainty_with(&connection, session_id, event_key)
}

type MailboxDeliveryRow = (bool, Option<u64>, Option<String>, Option<String>);

fn mailbox_delivery_row_with(
    connection: &Connection,
    session_id: &str,
    event_key: &str,
) -> Result<Option<MailboxDeliveryRow>> {
    connection.query_row(
        "SELECT o.accepted_at IS NOT NULL, o.accepted_ordinal, COALESCE(o.failure, s.discarded_reason), a.uncertain_reason
         FROM mailbox_outbox o LEFT JOIN mailbox_delivery_state s ON s.session_id=o.target_session_id AND s.event_key=o.event_key
         LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key
         WHERE o.event_key=?1 AND o.target_session_id=?2",
        params![event_key, session_id], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)),
    ).optional().with_context(|| format!("read mailbox delivery {event_key} for session {session_id}"))
}

fn mailbox_delivery_state_and_uncertainty_with(
    connection: &Connection,
    session_id: &str,
    event_key: &str,
) -> Result<(MailboxDeliveryState, Option<String>)> {
    let row = mailbox_delivery_row_with(connection, session_id, event_key)?;
    let Some((accepted, ordinal, failure, uncertainty)) = row else {
        let (_, state, _) = recipient_disposition_with(connection, session_id)?;
        if matches!(state, None | Some(SessionState::DestroyedWithDataLoss)) {
            return Ok((
                MailboxDeliveryState::Pending,
                Some(mj_core::mailbox::DESTROYED_DELIVERY_UNCERTAINTY.into()),
            ));
        }
        return Err(rusqlite::Error::QueryReturnedNoRows).with_context(|| {
            format!("read mailbox delivery {event_key} for session {session_id}")
        });
    };
    let uncertainty =
        mj_core::mailbox::delivery_machine::settled_uncertainty(accepted, uncertainty.as_deref())
            .map(str::to_owned);
    let state = match failure {
        Some(reason) if reason == MAILBOX_CLEARED_REASON => MailboxDeliveryState::Discarded,
        Some(reason) => MailboxDeliveryState::Failed(reason),
        None if uncertainty.is_some() => MailboxDeliveryState::Pending,
        None if accepted => MailboxDeliveryState::Accepted(
            ordinal.context("accepted mailbox event has no relay ordinal")?,
        ),
        None => MailboxDeliveryState::Pending,
    };
    Ok((state, uncertainty))
}

/// The receipt survives projection rebuilds. Cleanup and its completion
/// frontier commit together, so historical replay cannot discard newer mail
/// or GitHub subscriptions.
pub(super) fn clear_mailbox_with(
    connection: &Connection,
    session_id: &str,
    ordinal: u64,
) -> Result<()> {
    let frontier: Option<u64> = connection
        .query_row(
            "SELECT through_ordinal FROM mailbox_reset_frontiers WHERE session_id=?1",
            [session_id],
            |row| row.get(0),
        )
        .optional()?;
    if mj_core::mailbox::delivery_machine::advance_clear_frontier(frontier, ordinal) {
        connection.execute(
            "INSERT INTO mailbox_reset_frontiers(session_id, through_ordinal) VALUES (?1, ?2)
         ON CONFLICT(session_id) DO UPDATE SET through_ordinal=excluded.through_ordinal",
            params![session_id, ordinal],
        )?;
        github_watch::clear_github_subscriptions_with(connection, session_id, ordinal)?;
        let projection = {
            let mut statement = connection.prepare("SELECT event_key, carrier_command_id IS NOT NULL, explicitly_acknowledged FROM mailbox_delivery_state WHERE session_id=?1 AND discarded_reason IS NULL")?;
            let rows = statement.query_map([session_id], |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    row.get::<_, bool>(1)?,
                    row.get::<_, bool>(2)?,
                ))
            })?;
            rows.collect::<rusqlite::Result<Vec<_>>>()?
        };
        let discard_keys: Vec<_> = projection
            .into_iter()
            .filter_map(|(key, carrier, acknowledged)| {
                mj_core::mailbox::delivery_machine::clear_discards(carrier, acknowledged)
                    .then_some(key)
            })
            .collect();
        if !discard_keys.is_empty() {
            connection.execute("UPDATE mailbox_delivery_state SET discarded_reason=?2 WHERE session_id=?1 AND event_key IN (SELECT value FROM json_each(?3))", params![session_id, MAILBOX_CLEARED_REASON, serde_json::to_string(&discard_keys)?])?;
        }
        let candidates = {
            let mut statement = connection.prepare("SELECT o.event_key, o.accepted_at IS NOT NULL, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.carrier_command_id IS NOT NULL, COALESCE(d.explicitly_acknowledged,0) FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key LEFT JOIN mailbox_delivery_state d ON d.session_id=o.target_session_id AND d.event_key=o.event_key WHERE o.target_session_id=?1 AND o.accepted_at IS NULL UNION ALL SELECT o.event_key, 1, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.carrier_command_id IS NOT NULL, COALESCE(d.explicitly_acknowledged,0) FROM mailbox_delivery_attempts a JOIN mailbox_outbox o ON o.event_key=a.event_key LEFT JOIN mailbox_delivery_state d ON d.session_id=o.target_session_id AND d.event_key=o.event_key WHERE o.target_session_id=?1 AND a.uncertain_reason IS NOT NULL AND o.accepted_at IS NOT NULL")?;
            let rows = statement.query_map([session_id], |row| {
                Ok((
                    row.get::<_, String>(0)?,
                    outbox_row(row, 1)?,
                    row.get::<_, bool>(8)?,
                    row.get::<_, bool>(9)?,
                ))
            })?;
            rows.collect::<rusqlite::Result<Vec<_>>>()?
        };
        for (key, row, carrier_present, explicitly_acknowledged) in candidates {
            write_row_decision(
                connection,
                &key,
                mj_core::mailbox::delivery_machine::apply_row(
                    &row,
                    mj_core::mailbox::delivery_machine::RowEvent::Clear {
                        carrier_present,
                        explicitly_acknowledged,
                    },
                ),
            )?;
        }
    }
    Ok(())
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct MailboxOutboxEntry {
    pub event_key: String,
    pub target_session_id: String,
    pub event_json: String,
    pub unpark: bool,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SubagentMailboxMessage {
    pub event_key: String,
    pub target_session_id: String,
    pub event_json: String,
    pub accepted: bool,
    pub failure: Option<String>,
    pub accepted_command_id: Option<String>,
    pub accepted_ordinal: Option<u64>,
}

/// What an enqueue did. The store ignores an event for a session that is
/// gone (schema revision 121), so the caller learns there is no one to
/// deliver to and decides whether that is an error for its sender.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Enqueued {
    Inserted,
    AlreadyQueued,
    TargetGone,
    /// Recorded in the same transaction, but permanently undeliverable.
    Failed(String),
}

impl Enqueued {
    pub fn inserted(self) -> bool {
        self == Self::Inserted
    }
}

/// Insert one event once. Reusing a key for a different target or payload is a
/// producer error; silently treating it as the original event could deliver
/// the wrong message to the wrong session.
pub fn enqueue_mailbox_event(
    event_key: &str,
    target_session_id: &str,
    event_json: &str,
    wake: bool,
    unpark: bool,
) -> Result<Enqueued> {
    enqueue_mailbox_event_from_route(event_key, target_session_id, event_json, wake, unpark, None)
}

pub fn enqueue_peer_mailbox_event(
    event_key: &str,
    target_session_id: &str,
    event_json: &str,
    wake: bool,
    unpark: bool,
    request_id: &str,
) -> Result<Enqueued> {
    enqueue_mailbox_event_from_route(
        event_key,
        target_session_id,
        event_json,
        wake,
        unpark,
        Some(request_id),
    )
}

fn enqueue_mailbox_event_from_route(
    event_key: &str,
    target_session_id: &str,
    event_json: &str,
    wake: bool,
    unpark: bool,
    peer_request_id: Option<&str>,
) -> Result<Enqueued> {
    let event_key = event_key.to_owned();
    let target_session_id = target_session_id.to_owned();
    let event_json = event_json.to_owned();
    let peer_request_id = peer_request_id.map(str::to_owned);
    let inserted = submit_database_write("enqueue_mailbox_event", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let result = enqueue_mailbox_event_with_attempt(
            &tx,
            &event_key,
            &target_session_id,
            &event_json,
            wake,
            unpark,
            peer_request_id.as_deref(),
        )?;
        tx.commit()?;
        Ok(result)
    })?;
    if matches!(&inserted, Enqueued::Inserted) {
        crate::mailbox_outbox::notify_mailbox_outbox_changed();
    }
    // The transaction must commit its failure receipt before returning the
    // known failure to the sender. Returning Err inside it would roll it back.
    match inserted {
        Enqueued::Failed(reason) => Err(anyhow::Error::new(
            mj_core::refusal::Refusal::precondition(reason),
        )),
        outcome => Ok(outcome),
    }
}

pub fn enqueue_mailbox_event_with(
    connection: &Connection,
    event_key: &str,
    target_session_id: &str,
    event_json: &str,
    wake: bool,
    unpark: bool,
) -> Result<Enqueued> {
    enqueue_mailbox_event_with_attempt(
        connection,
        event_key,
        target_session_id,
        event_json,
        wake,
        unpark,
        None,
    )
}

fn enqueue_mailbox_event_with_attempt(
    connection: &Connection,
    event_key: &str,
    target_session_id: &str,
    event_json: &str,
    wake: bool,
    unpark: bool,
    peer_request_id: Option<&str>,
) -> Result<Enqueued> {
    let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(event_json)?;
    ensure!(
        event.key == event_key && event.wake == wake,
        "mailbox event JSON does not match its outbox key and wake value"
    );
    let exists: bool = connection.query_row(
        "SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)",
        [event_key],
        |row| row.get(0),
    )?;
    if peer_request_id.is_none()
        && !exists
        && matches!(
            event.body,
            mj_core::mailbox::MailboxEventBody::SessionMessage { .. }
                | mj_core::mailbox::MailboxEventBody::ParentMessage { .. }
        )
    {
        let (_, state, _) = recipient_disposition_with(connection, target_session_id)?;
        let moving = super::session_move::load_move_operation_with(connection, target_session_id)?
            .is_some_and(|op| op.is_active());
        if !moving {
            let reason = match (&event.body, state) {
                (
                    mj_core::mailbox::MailboxEventBody::SessionMessage { .. },
                    Some(SessionState::Closing),
                ) => Some(
                    "target session is Closing and cannot receive messages. Wait for cleanup to finish (check list_agents) before replacing it.",
                ),
                (
                    mj_core::mailbox::MailboxEventBody::SessionMessage { .. },
                    Some(SessionState::Stopped),
                ) => Some(
                    "target session is stopped (suspended); resume it before sending a message",
                ),
                (
                    mj_core::mailbox::MailboxEventBody::ParentMessage { .. },
                    Some(SessionState::Closing | SessionState::Stopped),
                ) => Some("child session is closing or stopped; queued message was not delivered"),
                (
                    _,
                    Some(
                        SessionState::Destroying
                        | SessionState::DestroyedWithDataLoss
                        | SessionState::Lost,
                    ),
                ) => Some("target session cannot receive messages"),
                (
                    mj_core::mailbox::MailboxEventBody::SessionMessage { .. },
                    Some(SessionState::Error | SessionState::StartupCleanup),
                ) => Some("target session is unavailable and cannot receive messages"),
                _ => None,
            };
            if let Some(reason) = reason {
                return Err(mj_core::refusal::Refusal::precondition(reason).into());
            }
        }
    }
    // The producer holds the writer transaction: a sender with an older
    // runtime view cannot enqueue pending work after the durable failure.
    let failure = if peer_request_id.is_none()
        && matches!(
            event.body,
            mj_core::mailbox::MailboxEventBody::ParentMessage { .. }
        ) {
        connection
            .query_row(
                "SELECT state, last_error, archived FROM sessions WHERE session_id=?1",
                [target_session_id],
                |row| {
                    Ok((
                        row.get::<_, String>(0)?,
                        row.get::<_, Option<String>>(1)?,
                        row.get::<_, bool>(2)?,
                    ))
                },
            )
            .optional()?
            .and_then(|(state, error, archived)| {
                mj_core::state::SessionState::from_stored(&state).and_then(|state| {
                    terminal_parent_message_failure(state, error.as_deref(), archived)
                })
            })
    } else {
        None
    };
    let now = Utc::now().to_rfc3339();
    connection.execute(
        "INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, unpark, created_at, accepted_at, failure)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8)
         ON CONFLICT(event_key) DO NOTHING",
        params![
            event_key,
            target_session_id,
            event_json,
            wake,
            unpark,
            now,
            failure.as_ref().map(|_| &now),
            failure,
        ],
    )?;
    let inserted = connection.changes() == 1;
    let Some(existing): Option<(String, String, bool, Option<String>)> = connection
        .query_row(
            "SELECT target_session_id, event_json, wake, failure FROM mailbox_outbox WHERE event_key=?1",
            [event_key],
            |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?, row.get(3)?)),
        )
        .optional()?
    else {
        return Ok(Enqueued::TargetGone);
    };
    let original: mj_core::mailbox::MailboxEvent = serde_json::from_str(&existing.1)?;
    if !mj_core::mailbox::delivery_machine::same_identity(
        &existing.0,
        &original,
        existing.2,
        target_session_id,
        &event,
        wake,
    ) {
        return Err(anyhow::Error::new(mj_core::refusal::Refusal::precondition(
            format!(
                "mailbox event key {event_key:?} already names a different session, body, or wake value"
            ),
        )));
    }
    let mut failure = existing.3;
    if peer_request_id.is_some()
        && reconcile_projected_receipt_with(connection, target_session_id, event_key)?
    {
        failure = read_outbox_row(connection, event_key)?.and_then(|row| row.failure);
    } else if let Some(request_id) = peer_request_id {
        if let Some(row) = read_outbox_row(connection, event_key)? {
            let legacy_failed = row
                .failure
                .as_deref()
                .is_some_and(|reason| reason != MAILBOX_CLEARED_REASON)
                && row.accepted_ordinal.is_none()
                && row.accepted_command_id.is_none()
                && row.attempt_id.is_none();
            if legacy_failed {
                connection.execute(
                    "UPDATE mailbox_outbox SET accepted_at=NULL, failure=NULL WHERE event_key=?1",
                    [event_key],
                )?;
                failure = None;
            }
            if legacy_failed || (!row.accepted && row.failure.is_none() && row.attempt_id.is_none())
            {
                begin_mailbox_attempt_with(
                    connection,
                    event_key,
                    &mj_core::mailbox::mailbox_command_id(event_key),
                    request_id,
                )?;
            }
        }
        settle_recipient_mailbox_with(
            connection,
            target_session_id,
            "recipient closed before delivery was confirmed",
            mj_core::mailbox::delivery_machine::UnattemptedDisposition::Keep,
        )?;
    }
    if let Some(reason) = failure.filter(|reason| reason != MAILBOX_CLEARED_REASON) {
        return Ok(Enqueued::Failed(reason));
    }
    // The durable row is authoritative on a retry. Timestamp, source, and
    // unpark metadata from a later request do not rewrite the first event.
    Ok(if inserted {
        Enqueued::Inserted
    } else {
        Enqueued::AlreadyQueued
    })
}

/// Select a bounded batch for each target so blocked targets cannot starve others.
pub fn pending_mailbox_events(limit: usize) -> Result<Vec<MailboxOutboxEntry>> {
    let connection = open_reader(&database_path())?;
    let mut statement = connection.prepare(
        "SELECT event_key, target_session_id, event_json, unpark
         FROM (
             SELECT event_key, target_session_id, event_json, unpark, created_at,
                    ROW_NUMBER() OVER (PARTITION BY target_session_id ORDER BY created_at, event_key) AS position
             FROM mailbox_outbox WHERE accepted_at IS NULL
         ) WHERE position <= ?1
         ORDER BY target_session_id, created_at, event_key",
    )?;
    statement
        .query_map([limit.min(i64::MAX as usize) as i64], |row| {
            Ok(MailboxOutboxEntry {
                event_key: row.get(0)?,
                target_session_id: row.get(1)?,
                event_json: row.get(2)?,
                unpark: row.get(3)?,
            })
        })?
        .map(|row| row.map_err(Into::into))
        .collect()
}

/// Re-offer post-cut receipts absent from the mailbox captured in the seed.
/// NULL ordinals predate mirrors; terminal failures must remain terminal.
pub fn reoffer_mirror_mailbox_events(
    session_id: &str,
    mailbox: &mj_core::archive::CanonicalMailbox,
    fields_ordinal: u64,
) -> Result<()> {
    let session_id = session_id.to_owned();
    let cut = mirror_mailbox_cut(mailbox, fields_ordinal)?;
    submit_database_write("re-offer mirror mailbox", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        reoffer_mirror_mailbox_events_in_tx(&tx, &session_id, &cut, true)?;
        tx.commit()?;
        Ok(())
    })
}

pub(super) struct MirrorMailboxCut {
    pub(super) retained: std::collections::HashSet<String>,
    pub(super) delivered: std::collections::BTreeMap<String, u64>,
    pub(super) fields_ordinal: i64,
}

pub(super) fn mirror_mailbox_cut(
    mailbox: &mj_core::archive::CanonicalMailbox,
    fields_ordinal: u64,
) -> Result<MirrorMailboxCut> {
    let ordinal =
        i64::try_from(fields_ordinal).context("mirror fields ordinal exceeds SQLite range")?;
    let retained = mailbox
        .pending_events
        .iter()
        .map(|event| event.key.clone())
        .chain(mailbox.delivered_event_keys.keys().cloned())
        .collect();
    Ok(MirrorMailboxCut {
        retained,
        delivered: mailbox.delivered_event_keys.clone(),
        fields_ordinal: ordinal,
    })
}

#[cfg(test)]
fn reoffer_mirror_mailbox_events_with(
    connection: &mut Connection,
    session_id: &str,
    retained: &std::collections::HashSet<String>,
    fields_ordinal: i64,
) -> Result<()> {
    let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
    let cut = MirrorMailboxCut {
        retained: retained.clone(),
        delivered: Default::default(),
        fields_ordinal,
    };
    reoffer_mirror_mailbox_events_in_tx(&tx, session_id, &cut, true)?;
    tx.commit()?;
    Ok(())
}

pub(super) fn reoffer_mirror_mailbox_events_in_tx(
    tx: &rusqlite::Transaction<'_>,
    session_id: &str,
    cut: &MirrorMailboxCut,
    advance_generation: bool,
) -> Result<()> {
    let fields_ordinal = cut.fields_ordinal;
    let retained = &cut.retained;
    if advance_generation {
        tx.execute(
            "INSERT INTO materialized_sessions(session_id, projection_generation) VALUES (?1, 1)
             ON CONFLICT(session_id) DO UPDATE SET projection_generation = projection_generation + 1",
            [session_id],
        )?;
    }
    let keys = {
        let mut statement = tx.prepare(
            "SELECT o.event_key, o.accepted_at IS NOT NULL, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.discarded_reason
             FROM mailbox_outbox AS o JOIN mailbox_delivery_attempts AS a ON a.event_key=o.event_key
             LEFT JOIN mailbox_delivery_state AS d ON d.session_id=o.target_session_id AND d.event_key=o.event_key
             WHERE o.target_session_id=?1 AND o.failure IS NULL AND o.accepted_at IS NULL
             UNION ALL
             SELECT o.event_key, 1, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.discarded_reason
             FROM mailbox_delivery_attempts AS a JOIN mailbox_outbox AS o ON o.event_key=a.event_key
             LEFT JOIN mailbox_delivery_state AS d ON d.session_id=o.target_session_id AND d.event_key=o.event_key
             WHERE o.target_session_id=?1 AND o.failure IS NULL AND o.accepted_at IS NOT NULL AND a.uncertain_reason IS NOT NULL
             UNION ALL
             SELECT o.event_key, 1, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason, d.discarded_reason
             FROM mailbox_outbox AS o LEFT JOIN mailbox_delivery_attempts AS a ON a.event_key=o.event_key
             LEFT JOIN mailbox_delivery_state AS d ON d.session_id=o.target_session_id AND d.event_key=o.event_key
             WHERE o.target_session_id=?1 AND o.failure IS NULL AND o.accepted_at IS NOT NULL AND o.accepted_ordinal>?2 AND a.uncertain_reason IS NULL",
        )?;
        let rows = statement.query_map(params![session_id, fields_ordinal], |row| {
            Ok((
                row.get::<_, String>(0)?,
                outbox_row(row, 1)?,
                row.get::<_, Option<String>>(8)?,
            ))
        })?;
        rows.collect::<rusqlite::Result<Vec<_>>>()?
    };
    for (key, row, discarded) in keys {
        write_row_decision(
            tx,
            &key,
            mj_core::mailbox::delivery_machine::apply_row(
                &row,
                mj_core::mailbox::delivery_machine::RowEvent::Restore {
                    cut_ordinal: fields_ordinal as u64,
                    retained: retained.contains(&key),
                    delivered: cut.delivered.get(&key).map(|&ordinal| {
                        let command_id =
                            mj_core::mailbox::delivery_machine::quota_prompt_id(session_id, &key)
                                .unwrap_or_else(|| mj_core::mailbox::mailbox_command_id(&key));
                        (command_id, ordinal)
                    }),
                    discarded: discarded.is_some(),
                },
            ),
        )?;
    }
    let rolled_back = {
        let mut statement = tx.prepare("SELECT event_key FROM mailbox_delivery_state WHERE session_id=?1 AND discarded_reason IS NULL AND accepted_ordinal>?2")?;
        let rows = statement.query_map(params![session_id, fields_ordinal], |row| {
            row.get::<_, String>(0)
        })?;
        rows.collect::<rusqlite::Result<Vec<_>>>()?
            .into_iter()
            .filter(|key| !retained.contains(key))
            .collect::<Vec<_>>()
    };
    if !rolled_back.is_empty() {
        tx.execute("DELETE FROM mailbox_delivery_state WHERE session_id=?1 AND event_key IN (SELECT value FROM json_each(?2))", params![session_id,serde_json::to_string(&rolled_back)?])?;
    }
    Ok(())
}

pub fn mailbox_event_exists(event_key: &str) -> Result<bool> {
    let connection = open_reader(&database_path())?;
    Ok(connection.query_row(
        "SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)",
        [event_key],
        |row| row.get(0),
    )?)
}

/// Recent parent messages addressed to this session's children, including
/// Child session IDs that have an undelivered `SubagentFinished` mailbox row
/// pending for `parent_session_id`.
pub fn pending_subagent_finished_children(
    parent_session_id: &str,
) -> Result<std::collections::BTreeSet<String>> {
    let connection = open_reader(&database_path())?;
    let mut statement = connection.prepare(
        "SELECT event_json
         FROM mailbox_outbox
         WHERE target_session_id = ?1
           AND accepted_at IS NULL
           AND failure IS NULL",
    )?;
    let mut pending = std::collections::BTreeSet::new();
    for row in statement.query_map([parent_session_id], |row| row.get::<_, String>(0))? {
        let json = row?;
        if let Ok(event) = serde_json::from_str::<mj_core::mailbox::MailboxEvent>(&json)
            && let mj_core::mailbox::MailboxEventBody::SubagentFinished { report } = event.body
        {
            pending.insert(report.child_session_id);
        }
    }
    Ok(pending)
}

/// whether the child's relay has accepted each waking event.
pub fn subagent_mailbox_messages(parent_session_id: &str) -> Result<Vec<SubagentMailboxMessage>> {
    let connection = open_reader(&database_path())?;
    let mut statement = connection.prepare(
        "SELECT mailbox_outbox.event_key, mailbox_outbox.target_session_id,
                mailbox_outbox.event_json,
                mailbox_outbox.accepted_at IS NOT NULL AND mailbox_outbox.failure IS NULL,
                mailbox_outbox.failure,
                mailbox_outbox.accepted_command_id, mailbox_outbox.accepted_ordinal
         FROM mailbox_outbox
         JOIN subagent_sessions
           ON subagent_sessions.child_session_id = mailbox_outbox.target_session_id
         WHERE subagent_sessions.parent_session_id = ?1
           AND mailbox_outbox.event_key LIKE 'subagent-message-%'
         ORDER BY mailbox_outbox.created_at DESC, mailbox_outbox.event_key DESC
         LIMIT 64",
    )?;
    statement
        .query_map([parent_session_id], |row| {
            Ok(SubagentMailboxMessage {
                event_key: row.get(0)?,
                target_session_id: row.get(1)?,
                event_json: row.get(2)?,
                accepted: row.get(3)?,
                failure: row.get(4)?,
                accepted_command_id: row.get(5)?,
                accepted_ordinal: row.get(6)?,
            })
        })?
        .map(|row| row.map_err(Into::into))
        .collect()
}

pub(super) fn recipient_disposition_with(
    connection: &Connection,
    session_id: &str,
) -> Result<(
    mj_core::state::move_machine::RecipientDisposition,
    Option<SessionState>,
    Option<String>,
)> {
    use mj_core::state::move_machine::{CloseKind, recipient_disposition};
    type RecipientRow = (String, Option<String>, bool, Option<String>, bool, bool);
    let record: Option<RecipientRow> = connection.query_row(
        "SELECT state,close_kind,archived,last_error,EXISTS(SELECT 1 FROM subagent_sessions WHERE child_session_id=sessions.session_id),COALESCE((SELECT json_extract(record_json,'$.resume_with_parent') FROM subagent_sessions WHERE child_session_id=sessions.session_id),0) FROM sessions WHERE session_id=?1",
        [session_id], |row| Ok((row.get(0)?,row.get(1)?,row.get(2)?,row.get(3)?,row.get(4)?,row.get(5)?))).optional()?;
    let Some((state, kind, archived, error, child, resume)) = record else {
        return Ok((
            recipient_disposition(None, None, None, false, false, false),
            None,
            None,
        ));
    };
    let state = SessionState::from_stored(&state).context("invalid recipient state")?;
    let kind = kind
        .map(|value| CloseKind::from_stored(&value).context("invalid stored close kind"))
        .transpose()?;
    Ok((
        recipient_disposition(Some(state), kind, None, archived, child, resume),
        Some(state),
        error,
    ))
}

pub(super) fn settle_recipient_mailbox_with(
    connection: &Connection,
    session_id: &str,
    reason: &str,
    unattempted: mj_core::mailbox::delivery_machine::UnattemptedDisposition,
) -> Result<usize> {
    use mj_core::mailbox::delivery_machine::RowDecision;
    let (disposition, state, error) = recipient_disposition_with(connection, session_id)?;
    if disposition != mj_core::state::move_machine::RecipientDisposition::ClosedForGood {
        return Ok(0);
    }
    let rows = {
        let mut query = connection.prepare("SELECT o.event_key,o.accepted_at IS NOT NULL,o.failure,o.accepted_command_id,o.accepted_ordinal,a.attempt_id,a.command_id,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.target_session_id=?1 AND o.accepted_at IS NULL AND o.failure IS NULL AND o.accepted_command_id IS NULL AND o.accepted_ordinal IS NULL AND a.uncertain_reason IS NULL AND (?4=0 OR a.attempt_id IS NOT NULL) AND (?2=0 OR a.attempt_id IS NOT NULL OR (o.unpark=1 AND o.event_key LIKE 'subagent-message-%')) AND (?3=0 OR a.attempt_id IS NOT NULL OR CASE WHEN json_valid(o.event_json) THEN COALESCE(json_extract(o.event_json,'$.body.type') IN ('parent_message','session_message'),0) ELSE 0 END)")?;
        let rows = query.query_map(
            params![
                session_id,
                matches!(
                    unattempted,
                    mj_core::mailbox::delivery_machine::UnattemptedDisposition::Prune
                ),
                matches!(
                    unattempted,
                    mj_core::mailbox::delivery_machine::UnattemptedDisposition::Fail
                ),
                matches!(
                    unattempted,
                    mj_core::mailbox::delivery_machine::UnattemptedDisposition::Keep
                )
            ],
            |row| Ok((row.get::<_, String>(0)?, outbox_row(row, 1)?)),
        )?;
        rows.collect::<rusqlite::Result<Vec<_>>>()?
    };
    let mut removed = 0;
    for (key, row) in rows {
        if reconcile_projected_receipt_with(connection, session_id, &key)? {
            continue;
        }
        let decision = settle_recipient_row(
            &row,
            disposition,
            state,
            error.as_deref(),
            unattempted,
            reason,
        );
        removed += usize::from(matches!(decision, RowDecision::Pruned));
        write_row_decision(connection, &key, decision)?;
    }
    Ok(removed)
}

fn settle_recipient_row(
    row: &mj_core::mailbox::delivery_machine::OutboxRow,
    disposition: mj_core::state::move_machine::RecipientDisposition,
    state: Option<SessionState>,
    error: Option<&str>,
    unattempted: mj_core::mailbox::delivery_machine::UnattemptedDisposition,
    reason: &str,
) -> mj_core::mailbox::delivery_machine::RowDecision {
    let reason = if row.attempt_id.is_some() {
        if matches!(
            state,
            Some(SessionState::Error | SessionState::StartupCleanup)
        ) {
            error
                .map(|error| format!("child startup failed: {error}"))
                .unwrap_or_else(|| "recipient closed before delivery was confirmed".to_owned())
        } else {
            "recipient closed before delivery was confirmed".to_owned()
        }
    } else {
        reason.to_owned()
    };
    mj_core::mailbox::delivery_machine::settle_for_recipient(row, disposition, unattempted, reason)
}

/// Settle one sweep refusal only if the recipient is still permanently closed.
pub fn settle_mailbox_event_if_closed(
    session_id: &str,
    event_key: &str,
    reason: &str,
) -> Result<bool> {
    let (session_id, event_key, reason) = (
        session_id.to_owned(),
        event_key.to_owned(),
        reason.to_owned(),
    );
    submit_database_write("settle mailbox event if closed", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let (disposition, state, error) = recipient_disposition_with(&tx, &session_id)?;
        if disposition != mj_core::state::move_machine::RecipientDisposition::ClosedForGood {
            tx.commit()?;
            return Ok(false);
        }
        if !reconcile_projected_receipt_with(&tx, &session_id, &event_key)? {
            let row = tx.query_row("SELECT o.accepted_at IS NOT NULL,o.failure,o.accepted_command_id,o.accepted_ordinal,a.attempt_id,a.command_id,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?1 AND o.target_session_id=?2", params![event_key, session_id], |row| outbox_row(row, 0)).optional()?;
            if let Some(row) = row {
                let decision = settle_recipient_row(
                    &row,
                    disposition,
                    state,
                    error.as_deref(),
                    mj_core::mailbox::delivery_machine::UnattemptedDisposition::Fail,
                    &reason,
                );
                write_row_decision(&tx, &event_key, decision)?;
            }
        }
        tx.commit()?;
        Ok(true)
    })
}

pub(super) fn terminal_parent_message_failure(
    state: SessionState,
    error: Option<&str>,
    archived: bool,
) -> Option<String> {
    (archived && matches!(state, SessionState::Error | SessionState::StartupCleanup)).then(|| {
        match error {
            Some(error) => format!("child startup failed: {error}"),
            None => {
                "child startup failed and was archived; queued parent message was not delivered"
                    .into()
            }
        }
    })
}

#[cfg(test)]
fn settle_failed_parent_messages_with(
    connection: &Connection,
    session: &SessionRecord,
) -> Result<()> {
    settle_recipient_mailbox_with(
        connection,
        &session.id,
        &terminal_parent_message_failure(session.state, session.last_error.as_deref(), true)
            .unwrap_or_else(|| {
                "child startup failed and was archived; queued message was not delivered".into()
            }),
        mj_core::mailbox::delivery_machine::UnattemptedDisposition::Fail,
    )?;
    Ok(())
}

fn outbox_row(
    row: &rusqlite::Row<'_>,
    offset: usize,
) -> rusqlite::Result<mj_core::mailbox::delivery_machine::OutboxRow> {
    Ok(mj_core::mailbox::delivery_machine::OutboxRow {
        accepted: row.get(offset)?,
        failure: row.get(offset + 1)?,
        accepted_command_id: row.get(offset + 2)?,
        accepted_ordinal: row.get(offset + 3)?,
        attempt_id: row.get(offset + 4)?,
        attempt_command_id: row.get(offset + 5)?,
        uncertain_reason: row.get(offset + 6)?,
    })
}

/// Permanently stop retrying a mailbox event that the published worker
/// protocol cannot represent. `accepted_at` also makes protocol-75 daemons
/// skip the row; newer readers distinguish this marker through `failure`.
pub fn mark_mailbox_event_failed(event_key: &str, failure: &str) -> Result<()> {
    let event_key = event_key.to_owned();
    let failure = failure.to_owned();
    submit_database_write("mark_mailbox_event_failed", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        apply_row_event(
            &tx,
            &event_key,
            mj_core::mailbox::delivery_machine::RowEvent::Failed {
                reason: failure,
                attempt_id: None,
            },
        )?;
        tx.commit()?;
        Ok(())
    })
}

pub fn mark_mailbox_event_failed_for_attempt(
    event_key: &str,
    failure: &str,
    attempt_id: &str,
) -> Result<()> {
    let (event_key, failure, attempt_id) = (
        event_key.to_owned(),
        failure.to_owned(),
        attempt_id.to_owned(),
    );
    submit_database_write("mark_mailbox_event_failed_for_attempt", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        apply_row_event(
            &tx,
            &event_key,
            mj_core::mailbox::delivery_machine::RowEvent::Failed {
                reason: failure,
                attempt_id: Some(attempt_id),
            },
        )?;
        tx.commit()?;
        Ok(())
    })
}

pub fn begin_mailbox_attempt(event_key: &str, command_id: &str, attempt_id: &str) -> Result<bool> {
    let (event_key, command_id, attempt_id) = (
        event_key.to_owned(),
        command_id.to_owned(),
        attempt_id.to_owned(),
    );
    submit_database_write("begin_mailbox_attempt", move |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let target: Option<String> = tx
            .query_row(
                "SELECT target_session_id FROM mailbox_outbox WHERE event_key=?1",
                [&event_key],
                |row| row.get(0),
            )
            .optional()?;
        let Some(target) = target else {
            return Ok(false);
        };
        if recipient_disposition_with(&tx, &target)?.0
            == mj_core::state::move_machine::RecipientDisposition::ClosedForGood
        {
            settle_recipient_mailbox_with(
                &tx,
                &target,
                "recipient closed before delivery was confirmed",
                mj_core::mailbox::delivery_machine::UnattemptedDisposition::Fail,
            )?;
            tx.commit()?;
            return Ok(false);
        }
        let started = begin_mailbox_attempt_with(&tx, &event_key, &command_id, &attempt_id)?;
        tx.commit()?;
        Ok(started)
    })
}

fn begin_mailbox_attempt_with(
    connection: &Connection,
    event_key: &str,
    command_id: &str,
    attempt_id: &str,
) -> Result<bool> {
    let Some(row) = read_outbox_row(connection, event_key)? else {
        return Ok(false);
    };
    let decision = mj_core::mailbox::delivery_machine::apply_row(
        &row,
        mj_core::mailbox::delivery_machine::RowEvent::BeginAttempt {
            attempt_id: attempt_id.to_owned(),
            command_id: command_id.to_owned(),
        },
    );
    let started = matches!(
        decision,
        mj_core::mailbox::delivery_machine::RowDecision::BeginAttempt { .. }
    );
    write_row_decision(connection, event_key, decision)?;
    Ok(started)
}

pub fn mark_mailbox_event_accepted_for_attempt(
    event_key: &str,
    command_id: &str,
    ordinal: u64,
    attempt_id: &str,
) -> Result<()> {
    let (event_key, command_id, attempt_id) = (
        event_key.to_owned(),
        command_id.to_owned(),
        attempt_id.to_owned(),
    );
    submit_database_write(
        "mark_mailbox_event_accepted_for_attempt",
        move |connection| {
            let tx =
                connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
            apply_row_event(
                &tx,
                &event_key,
                mj_core::mailbox::delivery_machine::RowEvent::Accepted {
                    command_id,
                    ordinal,
                    attempt_id,
                },
            )?;
            tx.commit()?;
            Ok(())
        },
    )
}

fn apply_row_event(
    connection: &Connection,
    key: &str,
    event: mj_core::mailbox::delivery_machine::RowEvent,
) -> Result<()> {
    use mj_core::mailbox::delivery_machine::apply_row;
    let row = read_outbox_row(connection, key)?;
    let Some(row) = row else {
        return Ok(());
    };
    write_row_decision(connection, key, apply_row(&row, event))
}

fn read_outbox_row(
    connection: &Connection,
    key: &str,
) -> Result<Option<mj_core::mailbox::delivery_machine::OutboxRow>> {
    Ok(connection.query_row(
        "SELECT o.accepted_at IS NOT NULL, o.failure, o.accepted_command_id, o.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?1",
        [key],
        |r| outbox_row(r, 0),
    ).optional()?)
}

pub(super) fn reconcile_projected_receipt_with(
    connection: &Connection,
    session_id: &str,
    event_key: &str,
) -> Result<bool> {
    use mj_core::mailbox::delivery_machine::{RowDecision, quota_prompt_id};
    let projection: Option<(Option<i64>, Option<String>)> = connection.query_row(
        "SELECT accepted_ordinal,discarded_reason FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2",
        params![session_id, event_key], |row| Ok((row.get(0)?, row.get(1)?)),
    ).optional()?;
    let Some((accepted, discarded)) = projection else {
        return Ok(false);
    };
    let outbox = connection.query_row(
        "SELECT o.accepted_at IS NOT NULL,o.failure,o.accepted_command_id,o.accepted_ordinal,a.attempt_id,a.command_id,a.uncertain_reason FROM mailbox_outbox o LEFT JOIN mailbox_delivery_attempts a ON a.event_key=o.event_key WHERE o.event_key=?1 AND o.target_session_id=?2",
        params![event_key,session_id], |row| outbox_row(row, 0),
    ).optional()?;
    let Some(row) = outbox else { return Ok(false) };
    if discarded.is_some() {
        if !row.accepted
            || row.uncertain_reason.is_some()
            || (row
                .failure
                .as_deref()
                .is_some_and(|reason| reason != MAILBOX_CLEARED_REASON)
                && row.accepted_ordinal.is_none()
                && row.accepted_command_id.is_none())
        {
            write_row_decision(connection, event_key, RowDecision::Discarded)?;
        }
        return Ok(true);
    }
    if let Some(ordinal) = accepted.and_then(|value| u64::try_from(value).ok()) {
        if row.accepted_ordinal.is_none()
            && row.accepted_command_id.is_none()
            && row.failure.as_deref() != Some(MAILBOX_CLEARED_REASON)
        {
            let command_id = row.attempt_command_id.unwrap_or_else(|| {
                quota_prompt_id(session_id, event_key)
                    .unwrap_or_else(|| mj_core::mailbox::mailbox_command_id(event_key))
            });
            write_row_decision(
                connection,
                event_key,
                RowDecision::Accepted {
                    command_id,
                    ordinal,
                },
            )?;
        }
        return Ok(true);
    }
    Ok(false)
}

fn write_row_decision(
    connection: &Connection,
    key: &str,
    decision: mj_core::mailbox::delivery_machine::RowDecision,
) -> Result<()> {
    use mj_core::mailbox::delivery_machine::RowDecision;
    match decision {
        RowDecision::Unchanged => {}
        RowDecision::Pruned => {
            connection.execute("DELETE FROM mailbox_outbox WHERE event_key=?1", [key])?;
        }
        RowDecision::Accepted {
            command_id,
            ordinal,
        } => {
            connection.execute(
            "UPDATE mailbox_outbox SET accepted_at=?2, accepted_command_id=?3, accepted_ordinal=?4, failure=NULL WHERE event_key=?1",
            params![key, Utc::now().to_rfc3339(), command_id, ordinal.min(i64::MAX as u64) as i64],
        )?;
            connection.execute(
                "DELETE FROM mailbox_delivery_attempts WHERE event_key=?1",
                [key],
            )?;
        }
        RowDecision::Failed { reason } => {
            connection.execute(
                "UPDATE mailbox_outbox SET accepted_at=?2, failure=?3 WHERE event_key=?1",
                params![key, Utc::now().to_rfc3339(), reason],
            )?;
        }
        RowDecision::Discarded => {
            connection.execute(
                "UPDATE mailbox_outbox SET accepted_at=?2, failure=?3 WHERE event_key=?1",
                params![key, Utc::now().to_rfc3339(), MAILBOX_CLEARED_REASON],
            )?;
            connection.execute(
                "DELETE FROM mailbox_delivery_attempts WHERE event_key=?1",
                [key],
            )?;
        }
        RowDecision::Reoffer => {
            connection.execute("UPDATE mailbox_outbox SET accepted_at=NULL, accepted_command_id=NULL, accepted_ordinal=NULL WHERE event_key=?1", [key])?;
            connection.execute(
                "DELETE FROM mailbox_delivery_attempts WHERE event_key=?1",
                [key],
            )?;
        }
        RowDecision::BeginAttempt {
            attempt_id,
            command_id,
        } => {
            connection.execute("INSERT INTO mailbox_delivery_attempts(event_key,attempt_id,command_id,uncertain_reason) VALUES (?1,?2,?3,NULL) ON CONFLICT(event_key) DO UPDATE SET attempt_id=excluded.attempt_id,command_id=excluded.command_id,uncertain_reason=NULL", params![key,attempt_id,command_id])?;
        }
        RowDecision::Uncertain { reason } => {
            connection.execute(
                "UPDATE mailbox_outbox SET accepted_at=?2 WHERE event_key=?1",
                params![key, Utc::now().to_rfc3339()],
            )?;
            connection.execute(
                "UPDATE mailbox_delivery_attempts SET uncertain_reason=?2 WHERE event_key=?1",
                params![key, reason],
            )?;
        }
    }
    Ok(())
}

/// A stopped child cannot receive parent messages and cannot be resumed by
/// `send_message`. Remove only unaccepted parent-message rows; keep accepted
/// delivery history and events addressed to stopped primary sessions.
pub fn prune_pending_messages_for_stopped_children() -> Result<usize> {
    submit_database_write(
        "prune pending messages for stopped children",
        |connection| {
            let tx =
                connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
            let removed = prune_stopped_children_with(&tx)?;
            tx.commit()?;
            Ok(removed)
        },
    )
}

fn prune_stopped_children_with(tx: &Connection) -> Result<usize> {
    let ids = {
        let mut query = tx.prepare("SELECT DISTINCT target_session_id FROM mailbox_outbox WHERE accepted_at IS NULL AND unpark=1 AND event_key LIKE 'subagent-message-%' AND target_session_id IN (SELECT session_id FROM sessions WHERE state='stopped')")?;
        let rows = query.query_map([], |row| row.get::<_, String>(0))?;
        rows.collect::<rusqlite::Result<Vec<_>>>()?
    };
    let mut removed = 0;
    for id in ids {
        removed += settle_recipient_mailbox_with(
            tx,
            &id,
            "recipient stopped before delivery was confirmed",
            mj_core::mailbox::delivery_machine::UnattemptedDisposition::Prune,
        )?;
    }
    Ok(removed)
}

/// A question forwarded to a parent invites a `send_message` answer. When the
/// asking child can no longer receive one, the pending invitation can only
/// fail; remove it. Accepted history stays.
pub fn prune_stale_subagent_questions() -> Result<usize> {
    submit_database_write("prune stale subagent questions", |connection| {
        let tx = connection.transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)?;
        let removed = prune_stale_subagent_questions_with(&tx)?;
        tx.commit()?;
        Ok(removed)
    })
}

pub(super) fn prune_stale_subagent_questions_with(connection: &Connection) -> Result<usize> {
    let rows = connection
            .prepare(
                "SELECT mailbox_outbox.event_key, sessions.state, mailbox_outbox.accepted_at IS NOT NULL, mailbox_outbox.failure, mailbox_outbox.accepted_command_id, mailbox_outbox.accepted_ordinal, a.attempt_id, a.command_id, a.uncertain_reason
                 FROM mailbox_outbox
                 LEFT JOIN mailbox_delivery_attempts a ON a.event_key=mailbox_outbox.event_key
                 LEFT JOIN sessions
                   ON sessions.session_id = json_extract(mailbox_outbox.event_json, '$.body.from.id')
                 WHERE mailbox_outbox.accepted_at IS NULL
                   AND mailbox_outbox.event_key LIKE 'subagent-question-%'",
            )?
            .query_map([], |row| {
                Ok((row.get::<_, String>(0)?, row.get::<_, Option<String>>(1)?, outbox_row(row, 2)?))
            })?
            .collect::<rusqlite::Result<Vec<_>>>()?;
    let mut removed = 0;
    for (key, state, row) in rows {
        // A child row that is gone entirely can receive nothing either.
        let receivable = state
            .as_deref()
            .and_then(mj_core::state::SessionState::from_stored)
            .is_some_and(mj_core::state::SessionState::can_receive_child_work);
        if receivable {
            continue;
        }
        let decision = mj_core::mailbox::delivery_machine::apply_row(
            &row,
            mj_core::mailbox::delivery_machine::RowEvent::Prune {
                reason: "question recipient can no longer receive a reply".into(),
            },
        );
        removed += usize::from(matches!(
            decision,
            mj_core::mailbox::delivery_machine::RowDecision::Pruned
        ));
        write_row_decision(connection, &key, decision)?;
    }
    Ok(removed)
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_core::relay::{
        RelayCommandKind, RelayCommandOutcome, RelayEvent, RelayObservation, relay_event_digest,
    };

    #[test]
    fn mailbox_closed_settlement_rechecks_recipient_and_preserves_attempt_uncertainty() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::state::move_machine::CloseKind;
        const CHILD: &str = "MJ_TEST_CLOSED_MAILBOX_SETTLEMENT";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mailbox_closed_settlement_rechecks_recipient_and_preserves_attempt_uncertainty",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for mode in ["running", "provisioning", "closed", "attempted"] {
            let mut session = super::super::tests::session(mode, "project");
            session.state = SessionState::Running;
            save_session(&session).unwrap();
            let event = mj_core::mailbox::MailboxEvent {
                key: format!("session-message-{mode}"),
                source: "session_message".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                    from: mj_core::mailbox::Sender::Session {
                        id: "sender".into(),
                        title: "sender".into(),
                    },
                    text: "hello".into(),
                },
            };
            enqueue_mailbox_event(
                &event.key,
                mode,
                &serde_json::to_string(&event).unwrap(),
                true,
                false,
            )
            .unwrap();
            session.state = SessionState::Stopped;
            save_closed_session_with_close_kind(&session, CloseKind::Close).unwrap();
            if mode == "attempted" {
                let connection = open(&database_path()).unwrap();
                assert!(
                    begin_mailbox_attempt_with(&connection, &event.key, "command", "peer").unwrap()
                );
            }
            if mode == "running" || mode == "provisioning" {
                session.state = if mode == "running" {
                    SessionState::Running
                } else {
                    SessionState::Provisioning
                };
                save_resumed_session(&session, None).unwrap();
            }
            let settled =
                settle_mailbox_event_if_closed(mode, &event.key, "closed for good").unwrap();
            let (state, uncertainty) =
                mailbox_delivery_state_and_uncertainty(mode, &event.key).unwrap();
            match mode {
                "running" | "provisioning" => {
                    assert!(!settled);
                    assert_eq!(state, MailboxDeliveryState::Pending);
                    assert!(uncertainty.is_none());
                }
                "closed" => {
                    assert!(settled);
                    assert_eq!(
                        state,
                        MailboxDeliveryState::Failed("closed for good".into())
                    );
                }
                _ => {
                    assert!(settled);
                    assert_eq!(state, MailboxDeliveryState::Pending);
                    assert!(uncertainty.is_some());
                }
            }
            if mode == "closed" {
                assert!(settle_mailbox_event_if_closed(mode, "missing", "closed").unwrap());
            }
        }
    }

    #[test]
    fn mailbox_projected_peer_receipts_converge_in_both_orders() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::state::move_machine::CloseKind;
        use mj_core::storage::{MaterializedMailboxDeliveryEvent, MaterializedSessionMutation};
        const CHILD: &str = "MJ_TEST_PROJECTED_PEER_RECEIPT_ORDER";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mailbox_projected_peer_receipts_converge_in_both_orders",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for order in ["project-first", "discard-first", "catchup-first"] {
            let mut session = super::super::tests::session(order, "project");
            session.state = SessionState::Running;
            save_session(&session).unwrap();
            let event = mj_core::mailbox::MailboxEvent {
                key: format!("subagent-message-{order}"),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            };
            let project = || {
                let mutation = MaterializedSessionMutation {
                    mailbox_deliveries: vec![MaterializedMailboxDeliveryEvent::Accepted {
                        event_key: event.key.clone(),
                        sender_session_id: Some("parent".into()),
                        from_parent: true,
                        ordinal: 17,
                    }],
                    ..Default::default()
                };
                apply_projection_event_test(
                    &database_path(),
                    order,
                    1,
                    mj_core::relay::RELAY_EVENT_GENESIS_DIGEST,
                    &super::super::test_fixtures::event_digest(1),
                    &mutation,
                )
                .unwrap();
            };
            if order == "project-first" {
                project();
            }
            if order == "discard-first" {
                open(&database_path()).unwrap().execute("INSERT INTO mailbox_delivery_state(session_id,event_key,discarded_reason,updated_at_ms) VALUES (?1,?2,?3,1)", params![order,event.key,MAILBOX_CLEARED_REASON]).unwrap();
            }
            if order == "catchup-first" {
                enqueue_peer_mailbox_event(
                    &event.key,
                    order,
                    &serde_json::to_string(&event).unwrap(),
                    true,
                    true,
                    "peer",
                )
                .unwrap();
            }
            session.state = SessionState::Stopped;
            save_closed_session_with_close_kind(&session, CloseKind::Close).unwrap();
            if order == "catchup-first" {
                assert!(
                    mailbox_delivery_state_and_uncertainty(order, &event.key)
                        .unwrap()
                        .1
                        .is_some()
                );
                project();
            } else {
                enqueue_peer_mailbox_event(
                    &event.key,
                    order,
                    &serde_json::to_string(&event).unwrap(),
                    true,
                    true,
                    "peer",
                )
                .unwrap();
            }
            let actual = mailbox_delivery_state_and_uncertainty(order, &event.key).unwrap();
            let expected = if order == "discard-first" {
                MailboxDeliveryState::Discarded
            } else {
                MailboxDeliveryState::Accepted(17)
            };
            assert_eq!(actual, (expected, None), "{order}");
            assert!(pending_mailbox_events(10).unwrap().is_empty());
            let attempts: i64 = open(&database_path())
                .unwrap()
                .query_row(
                    "SELECT COUNT(*) FROM mailbox_delivery_attempts WHERE event_key=?1",
                    [&event.key],
                    |row| row.get(0),
                )
                .unwrap();
            assert_eq!(attempts, 0, "{order}");
        }
    }

    #[test]
    fn mirror_restore_reconciles_uncertain_mail_from_the_cut() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::state::move_machine::CloseKind;
        const CHILD: &str = "MJ_TEST_MIRROR_UNCERTAIN_MAIL";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mirror_restore_reconciles_uncertain_mail_from_the_cut",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for mode in ["delivered", "pending", "absent"] {
            let mut session = super::super::tests::session(mode, "project");
            session.state = SessionState::Running;
            save_session(&session).unwrap();
            let event = mj_core::mailbox::MailboxEvent {
                key: format!("session-message-{mode}"),
                source: "session".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                    from: mj_core::mailbox::Sender::Session {
                        id: "sender".into(),
                        title: "sender".into(),
                    },
                    text: "hello".into(),
                },
            };
            enqueue_peer_mailbox_event(
                &event.key,
                mode,
                &serde_json::to_string(&event).unwrap(),
                true,
                false,
                mode,
            )
            .unwrap();
            session.state = SessionState::Stopped;
            save_closed_session_with_close_kind(&session, CloseKind::Close).unwrap();
            assert!(
                mailbox_delivery_state_and_uncertainty(mode, &event.key)
                    .unwrap()
                    .1
                    .is_some()
            );
            let mut mailbox = mj_core::archive::CanonicalMailbox::default();
            match mode {
                "delivered" => {
                    mailbox.delivered_event_keys.insert(event.key.clone(), 19);
                }
                "pending" => mailbox.pending_events.push(event.clone()),
                _ => (),
            }
            reoffer_mirror_mailbox_events(mode, &mailbox, 20).unwrap();
            let row = read_outbox_row(&open(&database_path()).unwrap(), &event.key)
                .unwrap()
                .unwrap();
            assert!(row.attempt_id.is_none());
            assert!(row.uncertain_reason.is_none());
            if mode == "delivered" {
                assert_eq!(
                    mailbox_delivery_state_and_uncertainty(mode, &event.key).unwrap(),
                    (MailboxDeliveryState::Accepted(19), None)
                );
                assert!(!session_has_undelivered_mailbox_events(mode).unwrap());
            } else {
                assert!(!row.accepted);
                assert!(session_has_undelivered_mailbox_events(mode).unwrap());
            }
        }
    }

    #[test]
    fn mailbox_closure_reconciles_legacy_projected_receipts() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::mailbox::delivery_machine::UnattemptedDisposition;
        use mj_core::state::move_machine::CloseKind;
        const CHILD: &str = "MJ_TEST_LEGACY_PROJECTED_CLOSURE";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mailbox_closure_reconciles_legacy_projected_receipts",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for method in ["close", "fail", "prune", "single"] {
            for attempted in [false, true] {
                let id = format!("{method}-{attempted}");
                let mut session = super::super::tests::session(&id, "project");
                session.state = SessionState::Running;
                save_session(&session).unwrap();
                let event = mj_core::mailbox::MailboxEvent {
                    key: format!("subagent-message-{id}"),
                    source: "parent".into(),
                    wake: true,
                    created_at_ms: 1,
                    body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                        text: "hello".into(),
                    },
                };
                let json = serde_json::to_string(&event).unwrap();
                enqueue_mailbox_event(&event.key, &id, &json, true, true).unwrap();
                if attempted {
                    assert!(begin_mailbox_attempt(&event.key, "command", "attempt").unwrap());
                }
                let connection = open(&database_path()).unwrap();
                connection.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES (?1,?2,17,1)", params![id,event.key]).unwrap();
                if method == "close" {
                    session.state = SessionState::Stopped;
                    save_closed_session_with_close_kind(&session, CloseKind::Close).unwrap();
                    if !attempted {
                        assert!(settle_mailbox_event_if_closed(&id, &event.key, "closed").unwrap());
                    }
                } else {
                    connection.execute("UPDATE sessions SET state='stopped', close_kind='close' WHERE session_id=?1", [&id]).unwrap();
                    match method {
                        "single" => assert!(
                            settle_mailbox_event_if_closed(&id, &event.key, "closed").unwrap()
                        ),
                        _ => {
                            settle_recipient_mailbox_with(
                                &connection,
                                &id,
                                "closed",
                                if method == "fail" {
                                    UnattemptedDisposition::Fail
                                } else {
                                    UnattemptedDisposition::Prune
                                },
                            )
                            .unwrap();
                        }
                    }
                }
                assert_eq!(
                    mailbox_delivery_state_and_uncertainty(&id, &event.key).unwrap(),
                    (MailboxDeliveryState::Accepted(17), None),
                    "{id}"
                );
                let row = read_outbox_row(&connection, &event.key).unwrap().unwrap();
                assert_eq!(row.accepted_ordinal, Some(17));
                assert!(row.attempt_id.is_none());
            }
        }
    }

    #[test]
    fn mailbox_peer_catchup_repairs_legacy_failed_receipts() {
        use crate::test_isolation::{IsolatedTest, test_name};
        const CHILD: &str = "MJ_TEST_LEGACY_PEER_FAILURE";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mailbox_peer_catchup_repairs_legacy_failed_receipts",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        let mut parent = super::super::tests::session("parent", "project");
        parent.state = SessionState::Running;
        save_session(&parent).unwrap();
        for mode in ["archived", "running", "cleared", "projected-discard"] {
            let mut session = super::super::tests::session(mode, "project");
            session.state = SessionState::Running;
            let relation = super::super::tests::test_subagent("parent", mode);
            save_subagent_session(&session, &relation).unwrap();
            let event = mj_core::mailbox::MailboxEvent {
                key: format!("subagent-message-{mode}"),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            };
            let json = serde_json::to_string(&event).unwrap();
            enqueue_mailbox_event(&event.key, mode, &json, true, true).unwrap();
            if mode == "archived" {
                session.state = SessionState::Error;
                session.last_error = Some("boom".into());
                save_startup_cleanup_outcome(&session, true).unwrap();
            } else {
                let reason = if mode == "cleared" {
                    MAILBOX_CLEARED_REASON
                } else {
                    "child startup failed: boom"
                };
                open(&database_path()).unwrap().execute(
                    "UPDATE mailbox_outbox SET accepted_at='legacy', failure=?2 WHERE event_key=?1",
                    params![event.key, reason],
                ).unwrap();
            }
            if mode == "projected-discard" {
                open(&database_path()).unwrap().execute(
                    "INSERT INTO mailbox_delivery_state(session_id,event_key,discarded_reason,updated_at_ms) VALUES (?1,?2,?3,1)",
                    params![mode, event.key, MAILBOX_CLEARED_REASON],
                ).unwrap();
            }
            assert_eq!(
                enqueue_peer_mailbox_event(&event.key, mode, &json, true, true, mode).unwrap(),
                Enqueued::AlreadyQueued
            );
            let connection = open(&database_path()).unwrap();
            let row = read_outbox_row(&connection, &event.key).unwrap().unwrap();
            if mode == "cleared" || mode == "projected-discard" {
                assert_eq!(row.failure.as_deref(), Some(MAILBOX_CLEARED_REASON));
                assert!(row.attempt_id.is_none());
                assert_eq!(
                    mailbox_delivery_state(mode, &event.key).unwrap(),
                    MailboxDeliveryState::Discarded
                );
            } else {
                assert!(row.failure.is_none());
                assert_eq!(row.attempt_id.as_deref(), Some(mode));
                assert_eq!(
                    row.uncertain_reason.as_deref(),
                    (mode == "archived").then_some("child startup failed: boom")
                );
                assert_eq!(row.accepted, mode == "archived");
            }
        }
    }

    #[test]
    fn mailbox_startup_failure_receipt_preserves_cause_in_both_orders() {
        use crate::test_isolation::{IsolatedTest, test_name};
        const CHILD: &str = "MJ_TEST_STARTUP_FAILURE_RECEIPT_ORDER";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mailbox_startup_failure_receipt_preserves_cause_in_both_orders",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for state in [SessionState::Error, SessionState::StartupCleanup] {
            for cleanup_first in [false, true] {
                let id = format!("child-{state:?}-{cleanup_first}");
                let mut session = super::super::tests::session(&id, "project");
                session.state = SessionState::Provisioning;
                save_session(&session).unwrap();
                let event = mj_core::mailbox::MailboxEvent {
                    key: format!("subagent-message-{id}"),
                    source: "parent".into(),
                    wake: true,
                    created_at_ms: 1,
                    body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                        text: "hello".into(),
                    },
                };
                let json = serde_json::to_string(&event).unwrap();
                let enqueue = || enqueue_mailbox_event(&event.key, &id, &json, true, true);
                if !cleanup_first {
                    assert_eq!(enqueue().unwrap(), Enqueued::Inserted);
                }
                session.state = state;
                session.last_error = Some("checkout missing".into());
                save_startup_cleanup_outcome(&session, true).unwrap();
                if cleanup_first {
                    assert!(
                        enqueue()
                            .unwrap_err()
                            .to_string()
                            .contains("child startup failed: checkout missing")
                    );
                }
                assert_eq!(
                    mailbox_delivery_state(&id, &event.key).unwrap(),
                    MailboxDeliveryState::Failed("child startup failed: checkout missing".into())
                );
            }
        }
    }

    #[test]
    fn mailbox_attempt_admission_serializes_with_permanent_close() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::state::move_machine::CloseKind;
        const CHILD: &str = "MJ_TEST_MAILBOX_ATTEMPT_CLOSE_ORDER";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mailbox_attempt_admission_serializes_with_permanent_close",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for attempt_first in [false, true] {
            let id = if attempt_first {
                "attempt-first"
            } else {
                "close-first"
            };
            let mut session = super::super::tests::session(id, "project");
            session.state = SessionState::Running;
            save_session(&session).unwrap();
            let event = mj_core::mailbox::MailboxEvent {
                key: format!("session-message-{id}"),
                source: "session_message".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                    from: mj_core::mailbox::Sender::Session {
                        id: "sender".into(),
                        title: "sender".into(),
                    },
                    text: "hello".into(),
                },
            };
            enqueue_mailbox_event(
                &event.key,
                id,
                &serde_json::to_string(&event).unwrap(),
                true,
                false,
            )
            .unwrap();
            if attempt_first {
                assert!(begin_mailbox_attempt(&event.key, "command", "attempt").unwrap());
            }
            session.state = SessionState::Stopped;
            save_closed_session_with_close_kind(&session, CloseKind::Close).unwrap();
            if !attempt_first {
                assert!(!begin_mailbox_attempt(&event.key, "command", "attempt").unwrap());
            }
            let (state, uncertain) =
                mailbox_delivery_state_and_uncertainty(id, &event.key).unwrap();
            if attempt_first {
                assert_eq!(state, MailboxDeliveryState::Pending);
                assert!(uncertain.is_some());
            } else {
                assert!(matches!(state, MailboxDeliveryState::Failed(_)));
                assert!(uncertain.is_none());
                let connection = open(&database_path()).unwrap();
                let count: i64 = connection
                    .query_row(
                        "SELECT COUNT(*) FROM mailbox_delivery_attempts WHERE event_key=?1",
                        [&event.key],
                        |row| row.get(0),
                    )
                    .unwrap();
                assert_eq!(count, 0);
            }
        }
    }

    #[test]
    fn mailbox_peer_replay_and_close_intent_transactions() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::state::move_machine::CloseKind;
        const CHILD: &str = "MJ_TEST_PEER_CLOSE_INTENTS";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mailbox_peer_replay_and_close_intent_transactions",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "peer-close-intents")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        let mut parent = super::super::tests::session("parent", "project");
        parent.state = SessionState::Running;
        save_session(&parent).unwrap();
        let create = |id: &str| {
            let mut session = super::super::tests::session(id, "project");
            session.state = SessionState::Running;
            let relation = super::super::tests::test_subagent("parent", id);
            save_subagent_session(&session, &relation).unwrap();
            let event = mj_core::mailbox::MailboxEvent {
                key: format!("subagent-message-{id}"),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            };
            let json = serde_json::to_string(&event).unwrap();
            assert_eq!(
                enqueue_peer_mailbox_event(&event.key, id, &json, true, true, id).unwrap(),
                Enqueued::Inserted
            );
            (session, event, json)
        };
        let (session, event, json) = create("receipt");
        let command = mj_core::mailbox::mailbox_command_id(&event.key);
        mark_mailbox_event_accepted_for_attempt(&event.key, &command, 42, "receipt").unwrap();
        assert_eq!(
            enqueue_peer_mailbox_event(&event.key, &session.id, &json, true, true, "receipt")
                .unwrap(),
            Enqueued::AlreadyQueued
        );
        let connection = open(&database_path()).unwrap();
        let count: i64 = connection
            .query_row(
                "SELECT COUNT(*) FROM mailbox_delivery_attempts WHERE event_key=?1",
                [&event.key],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(count, 0);
        assert_eq!(
            mailbox_delivery_state(&session.id, &event.key).unwrap(),
            MailboxDeliveryState::Accepted(42)
        );
        for mode in [
            "intent",
            "permanent",
            "lifecycle",
            "promote",
            "closed",
            "suspended",
        ] {
            let (mut session, event, _) = create(mode);
            session.state = SessionState::Closing;
            match mode {
                "intent" => save_suspension_intent_with_origins(
                    &session,
                    None,
                    None,
                    Default::default(),
                    false,
                    Some(false),
                    CloseKind::Close,
                )
                .unwrap(),
                "permanent" => {
                    save_lifecycle_session(&session).unwrap();
                    record_permanent_child_close_intent(&session.id).unwrap();
                }
                _ => save_lifecycle_session(&session).unwrap(),
            }
            let snapshot = actor_submission_check(&session.id, Some(&event.key)).unwrap();
            assert_eq!(snapshot.state, Some(SessionState::Closing), "{mode}");
            assert_eq!(snapshot.close_kind, None, "{mode}");
            let (state, uncertainty) =
                mailbox_delivery_state_and_uncertainty(&session.id, &event.key).unwrap();
            assert_eq!(state, MailboxDeliveryState::Pending, "{mode}");
            assert!(uncertainty.is_none(), "{mode}");

            session.state = if mode == "suspended" {
                SessionState::Stopped
            } else {
                SessionState::Destroying
            };
            match mode {
                "promote" => {
                    save_lifecycle_session_with_close_kind(&session, CloseKind::Suspend).unwrap();
                    assert!(
                        mailbox_delivery_state_and_uncertainty(&session.id, &event.key)
                            .unwrap()
                            .1
                            .is_none()
                    );
                    promote_durable_close_kind(&session.id).unwrap();
                }
                "closed" => {
                    save_closed_session_with_close_kind(&session, CloseKind::Close).unwrap()
                }
                "suspended" => {
                    save_suspended_session_with_close_kind(&session, CloseKind::Close).unwrap()
                }
                _ => save_lifecycle_session_with_close_kind(&session, CloseKind::Close).unwrap(),
            }
            let (state, uncertainty) =
                mailbox_delivery_state_and_uncertainty(&session.id, &event.key).unwrap();
            assert_eq!(state, MailboxDeliveryState::Pending, "{mode}");
            assert!(uncertainty.is_some(), "{mode}");
        }
        let (mut parked, event, _) = create("parked-borrower");
        parked.state = SessionState::Parked;
        save_lifecycle_session(&parked).unwrap();
        let committed = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
        let observed = committed.clone();
        save_suspension_intent_with_origins_with_commit(
            &parked,
            None,
            None,
            Default::default(),
            false,
            Some(false),
            CloseKind::Close,
            move || {
                observed.store(true, std::sync::atomic::Ordering::SeqCst);
                Ok(())
            },
        )
        .unwrap();
        assert!(committed.load(std::sync::atomic::Ordering::SeqCst));
        let snapshot = actor_submission_check(&parked.id, Some(&event.key)).unwrap();
        assert_eq!(snapshot.state, Some(SessionState::Destroying));
        assert_eq!(snapshot.close_kind, Some(CloseKind::Close));
        assert!(
            mailbox_delivery_state_and_uncertainty(&parked.id, &event.key)
                .unwrap()
                .1
                .is_some()
        );

        let (mut failed, event, _) = create("archive-error");
        failed.state = SessionState::Error;
        save_lifecycle_session(&failed).unwrap();
        set_session_archived(&failed.id, true).unwrap();
        let (state, uncertainty) =
            mailbox_delivery_state_and_uncertainty(&failed.id, &event.key).unwrap();
        assert_eq!(state, MailboxDeliveryState::Pending);
        assert!(uncertainty.is_some());

        let (mut suspended, event, _) = create("archive-suspended");
        suspended.state = SessionState::Stopped;
        set_subagent_resume_with_parent(&suspended.id, true).unwrap();
        save_suspended_session_with_close_kind(&suspended, CloseKind::Suspend).unwrap();
        set_session_archived(&suspended.id, true).unwrap();
        let (state, uncertainty) =
            mailbox_delivery_state_and_uncertainty(&suspended.id, &event.key).unwrap();
        assert_eq!(state, MailboxDeliveryState::Pending);
        assert!(uncertainty.is_none());

        let (missing, event, _) = create("target-missing");
        connection
            .execute(
                "DELETE FROM session_checkpoints WHERE session_id=?1",
                [&missing.id],
            )
            .unwrap();
        assert_eq!(
            mark_session_target_missing(&missing.id, "target lost", "2026-01-01T00:00:00Z")
                .unwrap(),
            Some(SessionState::Lost)
        );
        assert!(
            mailbox_delivery_state_and_uncertainty(&missing.id, &event.key)
                .unwrap()
                .1
                .is_some()
        );

        let (unready, event, _) = create("archived-unready");
        set_session_archived(&unready.id, true).unwrap();
        assert!(
            fail_unready_session(
                &unready.id,
                "worker failed",
                SessionState::Running,
                &unready.updated_at
            )
            .unwrap()
            .is_some()
        );
        assert!(
            mailbox_delivery_state_and_uncertainty(&unready.id, &event.key)
                .unwrap()
                .1
                .is_some()
        );

        let (mut legacy, event, _) = create("legacy-child");
        legacy.state = SessionState::Stopped;
        set_subagent_resume_with_parent(&legacy.id, true).unwrap();
        save_lifecycle_session(&legacy).unwrap();
        assert!(
            mailbox_delivery_state_and_uncertainty(&legacy.id, &event.key)
                .unwrap()
                .1
                .is_none()
        );
        set_subagent_resume_with_parent(&legacy.id, false).unwrap();
        assert!(
            mailbox_delivery_state_and_uncertainty(&legacy.id, &event.key)
                .unwrap()
                .1
                .is_some()
        );
    }

    #[test]
    fn mailbox_settlement_handles_attempted_non_messages_in_fail_and_prune_modes() {
        use mj_core::mailbox::delivery_machine::UnattemptedDisposition;
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let mut session = super::super::tests::session("settlement", "project");
        session.state = SessionState::Running;
        save_session_to(&path, &session).unwrap();
        let connection = open(&path).unwrap();
        for (mode, state, kind, archived) in [
            (UnattemptedDisposition::Fail, "error", None, true),
            (
                UnattemptedDisposition::Prune,
                "stopped",
                Some("close"),
                false,
            ),
        ] {
            connection.execute("UPDATE sessions SET state='running',close_kind=NULL,archived=0 WHERE session_id=?1", [&session.id]).unwrap();
            let attempted = format!("attempted-{mode:?}");
            let pending = format!("pending-{mode:?}");
            enqueue(&connection, &session.id, &attempted);
            enqueue(&connection, &session.id, &pending);
            assert!(
                begin_mailbox_attempt_with(&connection, &attempted, "command", "attempt").unwrap()
            );
            let original = read_outbox_row(&connection, &pending).unwrap().unwrap();
            connection
                .execute(
                    "UPDATE sessions SET state=?2,close_kind=?3,archived=?4 WHERE session_id=?1",
                    params![session.id, state, kind, archived],
                )
                .unwrap();
            settle_recipient_mailbox_with(&connection, &session.id, "closed", mode).unwrap();
            let attempted_row = read_outbox_row(&connection, &attempted).unwrap().unwrap();
            assert!(attempted_row.uncertain_reason.is_some(), "{mode:?}");
            assert!(attempted_row.failure.is_none(), "{mode:?}");
            assert_eq!(
                read_outbox_row(&connection, &pending).unwrap().unwrap(),
                original,
                "{mode:?}"
            );
        }
    }

    #[test]
    fn mailbox_settlement_preserves_history_and_resumable_rows() {
        use mj_core::mailbox::delivery_machine::UnattemptedDisposition;
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let mut session = super::super::tests::session("settlement", "project");
        session.state = SessionState::Running;
        save_session_to(&path, &session).unwrap();
        let connection = open(&path).unwrap();
        for key in ["accepted", "uncertain", "pending", "attempted"] {
            enqueue(&connection, &session.id, key);
        }
        record_test_receipt(&connection, "accepted", "command", 3).unwrap();
        begin_mailbox_attempt_with(&connection, "uncertain", "command", "old").unwrap();
        write_row_decision(
            &connection,
            "uncertain",
            mj_core::mailbox::delivery_machine::RowDecision::Uncertain {
                reason: "original".into(),
            },
        )
        .unwrap();
        begin_mailbox_attempt_with(&connection, "attempted", "command", "attempt").unwrap();
        let before: Vec<_> = ["accepted", "uncertain", "pending", "attempted"]
            .iter()
            .map(|key| read_outbox_row(&connection, key).unwrap().unwrap())
            .collect();
        assert_eq!(
            settle_recipient_mailbox_with(
                &connection,
                &session.id,
                "closed",
                UnattemptedDisposition::Keep
            )
            .unwrap(),
            0
        );
        connection
            .execute(
                "UPDATE sessions SET state='stopped',close_kind='suspend' WHERE session_id=?1",
                [&session.id],
            )
            .unwrap();
        assert_eq!(
            settle_recipient_mailbox_with(
                &connection,
                &session.id,
                "closed",
                UnattemptedDisposition::Keep
            )
            .unwrap(),
            0
        );
        let after: Vec<_> = ["accepted", "uncertain", "pending", "attempted"]
            .iter()
            .map(|key| read_outbox_row(&connection, key).unwrap().unwrap())
            .collect();
        assert_eq!(before, after);
        connection
            .execute(
                "UPDATE sessions SET close_kind='close' WHERE session_id=?1",
                [&session.id],
            )
            .unwrap();
        settle_recipient_mailbox_with(
            &connection,
            &session.id,
            "closed",
            UnattemptedDisposition::Keep,
        )
        .unwrap();
        assert_eq!(
            read_outbox_row(&connection, "accepted").unwrap().unwrap(),
            before[0]
        );
        assert_eq!(
            read_outbox_row(&connection, "uncertain").unwrap().unwrap(),
            before[1]
        );
        assert_eq!(
            read_outbox_row(&connection, "pending").unwrap().unwrap(),
            before[2]
        );
        assert!(
            read_outbox_row(&connection, "attempted")
                .unwrap()
                .unwrap()
                .uncertain_reason
                .is_some()
        );
    }

    // Hard-won: #1765: uncertain accepted mail must prevent suspend.
    #[test]
    fn mailbox_suspend_admission_tracks_pending_and_uncertain_rows() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        save_session_to(&path, &super::super::tests::session("session", "project")).unwrap();
        let connection = open(&path).unwrap();
        let pending =
            || session_has_undelivered_mailbox_events_with(&connection, "session").unwrap();
        assert!(!pending());
        connection.execute("INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, unpark, created_at) VALUES ('event', 'session', '{}', 1, 0, 'now')", []).unwrap();
        assert!(pending());
        connection
            .execute(
                "UPDATE mailbox_outbox SET failure='failed' WHERE event_key='event'",
                [],
            )
            .unwrap();
        assert!(!pending());
        connection
            .execute(
                "UPDATE mailbox_outbox SET failure=NULL, accepted_at='now' WHERE event_key='event'",
                [],
            )
            .unwrap();
        assert!(!pending());
        connection.execute("INSERT INTO mailbox_delivery_attempts(event_key, attempt_id, command_id, uncertain_reason) VALUES ('event', 'attempt', 'command', 'unknown')", []).unwrap();
        assert!(pending());
        assert!(!session_has_undelivered_mailbox_events_with(&connection, "other").unwrap());
    }

    #[test]
    fn permanent_child_close_survives_parent_suspend_intent() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::state::move_machine::CloseKind;
        const CHILD: &str = "MJ_TEST_PERMANENT_CHILD_SUSPEND";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "permanent_child_close_survives_parent_suspend_intent",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        save_session(&super::super::tests::session("parent", "project")).unwrap();
        let mut child = super::super::tests::session("child", "project");
        child.state = SessionState::Closing;
        save_session(&child).unwrap();
        let connection = open(&database_path()).unwrap();
        let mut relation = super::super::tests::test_subagent("parent", "child");
        relation.resume_with_parent = true;
        connection.execute("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','key',?1)", [serde_json::to_string(&relation).unwrap()]).unwrap();
        for state in [SessionState::Destroying] {
            child.state = state;
            save_lifecycle_session_with_close_kind(&child, CloseKind::Close).unwrap();
            assert!(
                !actor_submission_check("child", None)
                    .unwrap()
                    .resume_with_parent
            );
            for resume in [Some(true), None] {
                save_suspension_intent_with_origins(
                    &child,
                    None,
                    None,
                    Default::default(),
                    false,
                    resume,
                    CloseKind::Suspend,
                )
                .unwrap();
                let snapshot = actor_submission_check("child", None).unwrap();
                assert_eq!(snapshot.close_kind, Some(CloseKind::Close));
                assert!(!snapshot.resume_with_parent);
            }
        }
    }

    // Hard-won: #1765: suspend intent and queued work must serialize in SQLite.
    #[test]
    fn suspend_intent_atomically_checks_mailbox_and_startup() {
        use crate::test_isolation::{IsolatedTest, test_name};
        const CHILD: &str = "MJ_TEST_ATOMIC_SUSPEND_QUEUES";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "suspend_intent_atomically_checks_mailbox_and_startup",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "atomic-suspend-queues")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        let mut session = super::super::tests::session("target", "project");
        session.state = SessionState::Running;
        save_session(&session).unwrap();
        assert!(promote_durable_close_kind("target").is_err());
        let parent = super::super::tests::session("parent", "project");
        save_session(&parent).unwrap();
        let connection = open(&database_path()).unwrap();
        let mut relation = super::super::tests::test_subagent("parent", "target");
        relation.resume_with_parent = true;
        connection.execute("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('target','parent','key',?1)", [serde_json::to_string(&relation).unwrap()]).unwrap();
        let resume = || {
            connection.query_row("SELECT json_extract(record_json, '$.resume_with_parent') FROM subagent_sessions WHERE child_session_id='target'", [], |row| row.get::<_, Option<bool>>(0)).unwrap().unwrap_or(false)
        };
        let mut closing = session.clone();
        closing.state = SessionState::Closing;
        let save = |required| {
            save_suspension_intent_with_origins(
                &closing,
                None,
                None,
                Default::default(),
                required,
                Some(false),
                mj_core::state::move_machine::CloseKind::Close,
            )
        };
        connection.execute("INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('event','target','{}',1,0,'now')", []).unwrap();
        assert!(save(true).is_err());
        assert_eq!(
            load_session_state("target").unwrap().unwrap(),
            SessionState::Running
        );
        assert!(resume());
        connection
            .execute("DELETE FROM mailbox_outbox", [])
            .unwrap();
        connection.execute("INSERT INTO startup_steps(session_id,command_id,step_json,phase,group_id) VALUES ('target','cmd','{}','pending','group')", []).unwrap();
        assert!(save(true).is_err());
        assert_eq!(
            load_session_state("target").unwrap().unwrap(),
            SessionState::Running
        );
        assert!(resume());
        connection.execute("DELETE FROM startup_steps", []).unwrap();
        save(true).unwrap();
        assert!(!resume());
        assert_eq!(
            load_session_state("target").unwrap().unwrap(),
            SessionState::Closing
        );
        set_subagent_resume_with_parent("target", true).unwrap();
        // Durable intent begins with the post-commit Destroying transition.
        let mut destroying = session.clone();
        destroying.state = SessionState::Destroying;
        save_lifecycle_session_with_close_kind(
            &destroying,
            mj_core::state::move_machine::CloseKind::Suspend,
        )
        .unwrap();
        let kind: Option<String> = connection
            .query_row(
                "SELECT close_kind FROM sessions WHERE session_id='target'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(kind.as_deref(), Some("suspend"));
        // Even if SuspendPending cleared resume_with_parent before recovery settled
        // the child, save_closed_session preserves the persisted durable Suspend.
        set_subagent_resume_with_parent("target", false).unwrap();
        let mut suspended = session.clone();
        suspended.state = SessionState::Stopped;
        save_closed_session(&suspended).unwrap();
        let kind: Option<String> = connection
            .query_row(
                "SELECT close_kind FROM sessions WHERE session_id='target'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(kind.as_deref(), Some("suspend"));
        set_subagent_resume_with_parent("target", true).unwrap();
        promote_durable_close_kind("target").unwrap();
        assert!(!resume());
        let mut stopped = session.clone();
        stopped.state = SessionState::Stopped;
        save_suspended_session(&stopped).unwrap();
        let kind: Option<String> = connection
            .query_row(
                "SELECT close_kind FROM sessions WHERE session_id='target'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(kind.as_deref(), Some("close"));
        save_checkpoint_rollback(&session).unwrap();
        let kind: Option<String> = connection
            .query_row(
                "SELECT close_kind FROM sessions WHERE session_id='target'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(kind, None);
    }

    #[test]
    fn owning_close_kind_is_persisted_only_after_commit() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::state::move_machine::CloseKind;
        const CHILD: &str = "MJ_TEST_OWNING_CLOSE_KIND_SETTLEMENT";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "owning_close_kind_is_persisted_only_after_commit",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for (id, kind) in [("suspend", CloseKind::Suspend), ("close", CloseKind::Close)] {
            let mut session = super::super::tests::session(id, "project");
            session.state = SessionState::Error;
            session.target = Some(Box::new(mj_core::state::TargetLocator::LocalBare {
                worker_root: std::path::PathBuf::from(format!("/worker/{id}")),
            }));
            save_session(&session).unwrap();
            session.state = SessionState::Closing;
            save_lifecycle_session(&session).unwrap();
            assert_eq!(actor_submission_check(id, None).unwrap().close_kind, None);
            session.state = SessionState::Destroying;
            save_closed_session_with_close_kind(&session, kind).unwrap();
            assert_eq!(
                actor_submission_check(id, None).unwrap().close_kind,
                Some(kind)
            );
            session.state = SessionState::Stopped;
            save_closed_session_with_close_kind(&session, kind).unwrap();
            assert_eq!(
                actor_submission_check(id, None).unwrap().close_kind,
                Some(kind)
            );
        }
    }

    #[test]
    fn parked_borrower_mailbox_refusal_precedes_close_commit() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use std::sync::{
            Arc,
            atomic::{AtomicBool, Ordering},
        };
        const CHILD: &str = "MJ_TEST_PARKED_MAIL_BEFORE_COMMIT";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "parked_borrower_mailbox_refusal_precedes_close_commit",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        save_session(&super::super::tests::session("parent", "project")).unwrap();
        let mut child = super::super::tests::session("child", "project");
        child.state = SessionState::Parked;
        save_session(&child).unwrap();
        let connection = open(&database_path()).unwrap();
        connection.execute("UPDATE environment_bindings SET environment_id=(SELECT environment_id FROM environment_bindings WHERE session_id='parent') WHERE session_id='child'", []).unwrap();
        connection.execute("INSERT INTO mailbox_outbox(event_key,target_session_id,event_json,wake,unpark,created_at) VALUES ('pending','child','{}',1,0,'now')", []).unwrap();
        let committed = Arc::new(AtomicBool::new(false));
        let flag = committed.clone();
        let result = save_suspension_intent_with_origins_with_commit(
            &child,
            None,
            None,
            Default::default(),
            true,
            None,
            mj_core::state::move_machine::CloseKind::Close,
            move || {
                flag.store(true, Ordering::SeqCst);
                Ok(())
            },
        );
        assert!(result.is_err());
        assert!(!committed.load(Ordering::SeqCst));
        let snapshot = actor_submission_check("child", None).unwrap();
        assert_eq!(snapshot.state, Some(SessionState::Parked));
        assert_eq!(snapshot.close_kind, None);
    }

    // Hard-won: #1765: closing and mailbox admission must share the writer transaction.
    #[test]
    fn mailbox_closing_refuses_new_messages_but_preserves_retries() {
        use mj_core::mailbox::{MailboxEvent, MailboxEventBody, Sender};
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let mut session = super::super::tests::session("target", "project");
        session.state = SessionState::Running;
        save_session_to(&path, &session).unwrap();
        let connection = open(&path).unwrap();
        let message = |key: &str, body| MailboxEvent {
            key: key.into(),
            source: "sender".into(),
            wake: true,
            created_at_ms: 1,
            body,
        };
        let body = || MailboxEventBody::SessionMessage {
            from: Sender::Session {
                id: "sender".into(),
                title: "sender".into(),
            },
            text: "hello".into(),
        };
        let enqueue = |event: &MailboxEvent| {
            enqueue_mailbox_event_with(
                &connection,
                &event.key,
                &session.id,
                &serde_json::to_string(event).unwrap(),
                true,
                false,
            )
        };
        let first = message("first", body());
        assert_eq!(enqueue(&first).unwrap(), Enqueued::Inserted);
        connection
            .execute(
                "UPDATE sessions SET state='closing' WHERE session_id='target'",
                [],
            )
            .unwrap();
        assert_eq!(enqueue(&first).unwrap(), Enqueued::AlreadyQueued);
        for event in [
            message("new", body()),
            message(
                "parent",
                MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            ),
        ] {
            assert!(enqueue(&event).is_err());
            let exists: bool = connection
                .query_row(
                    "SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1)",
                    [&event.key],
                    |row| row.get(0),
                )
                .unwrap();
            assert!(!exists);
        }
        let notification = message(
            "notification",
            MailboxEventBody::OperatorAway {
                request: "away".into(),
            },
        );
        assert_eq!(enqueue(&notification).unwrap(), Enqueued::Inserted);
        let operation = super::super::session_move::tests::operation(&session);
        super::super::session_move::save_move_operation_with(&connection, &operation).unwrap();
        assert_eq!(
            enqueue(&message("during-move", body())).unwrap(),
            Enqueued::Inserted
        );
    }

    #[test]
    fn stopped_child_pruning_preserves_outstanding_attempt_for_receipt() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let mut session = super::super::tests::session("child", "project");
        session.state = SessionState::Running;
        save_session_to(&path, &session).unwrap();
        let mut connection = open(&path).unwrap();
        for key in ["subagent-message-pending", "subagent-message-attempt"] {
            let event = mj_core::mailbox::MailboxEvent {
                key: key.into(),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            };
            enqueue_mailbox_event_with(
                &connection,
                key,
                &session.id,
                &serde_json::to_string(&event).unwrap(),
                true,
                true,
            )
            .unwrap();
        }
        assert!(
            begin_mailbox_attempt_with(
                &connection,
                "subagent-message-attempt",
                "command",
                "attempt"
            )
            .unwrap()
        );
        connection
            .execute(
                "UPDATE sessions SET state='stopped',close_kind='close' WHERE session_id=?1",
                [&session.id],
            )
            .unwrap();
        let tx = connection
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .unwrap();
        assert_eq!(prune_stopped_children_with(&tx).unwrap(), 1);
        assert!(
            read_outbox_row(&tx, "subagent-message-pending")
                .unwrap()
                .is_none()
        );
        assert!(
            mailbox_delivery_state_and_uncertainty_with(
                &tx,
                &session.id,
                "subagent-message-attempt"
            )
            .unwrap()
            .1
            .is_some()
        );
        apply_row_event(
            &tx,
            "subagent-message-attempt",
            mj_core::mailbox::delivery_machine::RowEvent::Accepted {
                command_id: "command".into(),
                ordinal: 1,
                attempt_id: "attempt".into(),
            },
        )
        .unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&tx, &session.id, "subagent-message-attempt").unwrap(),
            MailboxDeliveryState::Accepted(1)
        );
        tx.commit().unwrap();
    }

    #[test]
    fn peer_catchup_and_recipient_transition_commute() {
        use mj_core::mailbox::delivery_machine::UnattemptedDisposition;
        for (state, kind, archived, uncertain, child) in [
            ("stopped", "suspend", false, false, false),
            ("stopped", "suspend", false, false, true),
            ("stopped", "close", false, true, true),
            ("destroying", "close", false, true, false),
            ("error", "close", true, true, false),
        ] {
            let mut first_row = None;
            for transition_first in [false, true] {
                let root = tempfile::tempdir().unwrap();
                let path = root.path().join("store.sqlite3");
                let mut session = super::super::tests::session("child", "project");
                session.state = SessionState::Running;
                save_session_to(&path, &session).unwrap();
                if child {
                    let parent = super::super::tests::session("parent", "project");
                    save_session_to(&path, &parent).unwrap();
                }
                let mut connection = open(&path).unwrap();
                if child {
                    connection.execute("INSERT INTO subagent_sessions(child_session_id,parent_session_id,request_key,record_json) VALUES ('child','parent','request','{\"resume_with_parent\":true}')", []).unwrap();
                }
                let event = mj_core::mailbox::MailboxEvent {
                    key: "subagent-message-peer".into(),
                    source: "parent".into(),
                    wake: true,
                    created_at_ms: 1,
                    body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                        text: "hello".into(),
                    },
                };
                let tx = connection
                    .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
                    .unwrap();
                let transition = |tx: &Connection| {
                    tx.execute("UPDATE sessions SET state=?2,close_kind=?3,archived=?4 WHERE session_id=?1", params![session.id,state,kind,archived]).unwrap();
                    settle_recipient_mailbox_with(
                        tx,
                        &session.id,
                        "closed",
                        UnattemptedDisposition::Keep,
                    )
                    .unwrap();
                };
                if transition_first {
                    transition(&tx);
                }
                assert_eq!(
                    enqueue_mailbox_event_with_attempt(
                        &tx,
                        &event.key,
                        &session.id,
                        &serde_json::to_string(&event).unwrap(),
                        true,
                        true,
                        Some("peer-request")
                    )
                    .unwrap(),
                    Enqueued::Inserted
                );
                if !transition_first {
                    transition(&tx);
                }
                if !uncertain {
                    assert_eq!(prune_stopped_children_with(&tx).unwrap(), 0);
                }
                let row = read_outbox_row(&tx, &event.key).unwrap().unwrap();
                assert_eq!(row.attempt_id.as_deref(), Some("peer-request"));
                assert_eq!(
                    row.uncertain_reason.is_some(),
                    uncertain,
                    "{state} {kind}, transition first={transition_first}"
                );
                assert!(row.failure.is_none());
                if let Some(first) = &first_row {
                    assert_eq!(&row, first);
                } else {
                    first_row = Some(row);
                }
                tx.commit().unwrap();
            }
        }
    }

    fn record_test_receipt(
        connection: &Connection,
        key: &str,
        command: &str,
        ordinal: u64,
    ) -> Result<()> {
        begin_mailbox_attempt_with(connection, key, command, "test-attempt")?;
        apply_row_event(
            connection,
            key,
            mj_core::mailbox::delivery_machine::RowEvent::Accepted {
                command_id: command.to_owned(),
                ordinal,
                attempt_id: "test-attempt".into(),
            },
        )
    }

    // Hard-won: b0a5dd7c0: final startup cleanup could mask an already accepted worker message while its receipt write waited.
    #[test]
    fn worker_receipt_wins_startup_archive_in_either_transaction_order() {
        for archive_first in [true, false] {
            let root = tempfile::tempdir().unwrap();
            let path = root.path().join("store.sqlite3");
            let mut session = super::super::tests::session("child", "project");
            session.state = SessionState::Provisioning;
            save_session_to(&path, &session).unwrap();
            let mut connection = open(&path).unwrap();
            let event = mj_core::mailbox::MailboxEvent {
                key: "subagent-message-accepted".into(),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "consumed by worker before cleanup".into(),
                },
            };
            enqueue_mailbox_event_with(
                &connection,
                &event.key,
                &session.id,
                &serde_json::to_string(&event).unwrap(),
                true,
                true,
            )
            .unwrap();
            assert!(
                begin_mailbox_attempt_with(
                    &connection,
                    &event.key,
                    "worker-receipt",
                    "test-attempt"
                )
                .unwrap()
            );
            // The relay has accepted ordinal 42. Its daemon acknowledgement and
            // the non-retry cleanup transaction can reach the writer in either order.
            if !archive_first {
                record_test_receipt(&connection, &event.key, "worker-receipt", 42).unwrap();
            }
            let tx = connection
                .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
                .unwrap();
            tx.execute("UPDATE sessions SET state='error',archived=1,last_error='startup cancelled' WHERE session_id=?1", [&session.id]).unwrap();
            settle_failed_parent_messages_with(&tx, &session).unwrap();
            tx.commit().unwrap();
            if archive_first {
                assert!(matches!(
                    mailbox_delivery_state_with(&connection, &session.id, &event.key).unwrap(),
                    MailboxDeliveryState::Pending
                ));
                record_test_receipt(&connection, &event.key, "worker-receipt", 42).unwrap();
            }
            assert_eq!(
                mailbox_delivery_state_with(&connection, &session.id, &event.key).unwrap(),
                MailboxDeliveryState::Accepted(42),
                "archive first: {archive_first}"
            );
            // Neither repeated cleanup nor a later receipt rewrites a recorded receipt.
            settle_failed_parent_messages_with(&connection, &session).unwrap();
            record_test_receipt(&connection, &event.key, "later-receipt", 99).unwrap();
            let receipt: (Option<String>, Option<u64>, Option<String>) = connection.query_row("SELECT accepted_command_id,accepted_ordinal,failure FROM mailbox_outbox WHERE event_key=?1", [&event.key], |row| Ok((row.get(0)?,row.get(1)?,row.get(2)?))).unwrap();
            assert_eq!(receipt, (Some("worker-receipt".into()), Some(42), None));
        }
    }

    #[test]
    fn startup_cleanup_skips_invalid_rows_and_settles_valid_parent_mail() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let mut session = super::super::tests::session("child", "project");
        session.state = SessionState::Running;
        save_session_to(&path, &session).unwrap();
        let mut connection = open(&path).unwrap();
        for key in ["settled-invalid", "pending-invalid", "valid"] {
            let event = mj_core::mailbox::MailboxEvent {
                key: key.into(),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            };
            enqueue_mailbox_event_with(
                &connection,
                key,
                &session.id,
                &serde_json::to_string(&event).unwrap(),
                true,
                true,
            )
            .unwrap();
        }
        record_test_receipt(&connection, "settled-invalid", "receipt", 1).unwrap();
        connection.execute("UPDATE mailbox_outbox SET event_json='not json' WHERE event_key IN ('settled-invalid','pending-invalid')", []).unwrap();
        let tx = connection
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .unwrap();
        tx.execute("UPDATE sessions SET state='error',archived=1,last_error='startup cancelled' WHERE session_id=?1", [&session.id]).unwrap();
        settle_failed_parent_messages_with(&tx, &session).unwrap();
        tx.commit().unwrap();
        assert!(matches!(
            mailbox_delivery_state_with(&connection, &session.id, "valid").unwrap(),
            MailboxDeliveryState::Failed(_)
        ));
        assert_eq!(
            mailbox_delivery_state_with(&connection, &session.id, "pending-invalid").unwrap(),
            MailboxDeliveryState::Pending
        );
        assert_eq!(
            mailbox_delivery_state_with(&connection, &session.id, "settled-invalid").unwrap(),
            MailboxDeliveryState::Accepted(1)
        );
    }

    #[test]
    fn outstanding_attempt_is_uncertain_and_restore_fences_its_late_receipt() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let mut session = super::super::tests::session("child", "project");
        session.state = SessionState::Running;
        save_session_to(&path, &session).unwrap();
        let mut connection = open(&path).unwrap();
        let event = mj_core::mailbox::MailboxEvent {
            key: "parent-message".into(),
            source: "parent".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                text: "hello".into(),
            },
        };
        enqueue_mailbox_event_with(
            &connection,
            &event.key,
            &session.id,
            &serde_json::to_string(&event).unwrap(),
            true,
            true,
        )
        .unwrap();
        let tx = connection
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .unwrap();
        assert!(begin_mailbox_attempt_with(&tx, &event.key, "command", "old").unwrap());
        tx.commit().unwrap();
        let tx = connection
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .unwrap();
        tx.execute("UPDATE sessions SET state='error',archived=1,last_error='startup cancelled' WHERE session_id=?1", [&session.id]).unwrap();
        settle_failed_parent_messages_with(&tx, &session).unwrap();
        tx.commit().unwrap();
        let (state, uncertainty) =
            mailbox_delivery_state_and_uncertainty_with(&connection, &session.id, &event.key)
                .unwrap();
        assert_eq!(state, MailboxDeliveryState::Pending);
        assert!(uncertainty.unwrap().contains("startup cancelled"));
        reoffer_mirror_mailbox_events_with(&mut connection, &session.id, &Default::default(), 0)
            .unwrap();
        apply_row_event(
            &connection,
            &event.key,
            mj_core::mailbox::delivery_machine::RowEvent::Accepted {
                command_id: "command".into(),
                ordinal: 1,
                attempt_id: "old".into(),
            },
        )
        .unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&connection, &session.id, &event.key).unwrap(),
            MailboxDeliveryState::Pending
        );
        let tx = connection
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .unwrap();
        assert!(begin_mailbox_attempt_with(&tx, &event.key, "command", "new").unwrap());
        apply_row_event(
            &tx,
            &event.key,
            mj_core::mailbox::delivery_machine::RowEvent::Accepted {
                command_id: "command".into(),
                ordinal: 1,
                attempt_id: "old".into(),
            },
        )
        .unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&tx, &session.id, &event.key).unwrap(),
            MailboxDeliveryState::Pending
        );
        apply_row_event(
            &tx,
            &event.key,
            mj_core::mailbox::delivery_machine::RowEvent::Accepted {
                command_id: "command".into(),
                ordinal: 1,
                attempt_id: "new".into(),
            },
        )
        .unwrap();
        tx.commit().unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&connection, &session.id, &event.key).unwrap(),
            MailboxDeliveryState::Accepted(1)
        );
    }

    #[test]
    fn final_refusal_distinguishes_worker_answer_from_daemon_finality() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let session = super::super::tests::session("child", "project");
        save_session_to(&path, &session).unwrap();
        let mut connection = open(&path).unwrap();
        for (key, refusal_attempt) in [("before-submit", None), ("after-submit", Some("attempt"))] {
            enqueue(&connection, &session.id, key);
            let tx = connection
                .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
                .unwrap();
            assert!(begin_mailbox_attempt_with(&tx, key, "command", "attempt").unwrap());
            assert_eq!(
                mailbox_delivery_state_and_uncertainty_with(&tx, &session.id, key).unwrap(),
                (MailboxDeliveryState::Pending, None)
            );
            apply_row_event(
                &tx,
                key,
                mj_core::mailbox::delivery_machine::RowEvent::Failed {
                    reason: "worker refused".into(),
                    attempt_id: refusal_attempt.map(str::to_owned),
                },
            )
            .unwrap();
            let (state, reason) =
                mailbox_delivery_state_and_uncertainty_with(&tx, &session.id, key).unwrap();
            if refusal_attempt.is_some() {
                assert_eq!(state, MailboxDeliveryState::Failed("worker refused".into()));
                assert_eq!(reason, None);
            } else {
                assert_eq!(state, MailboxDeliveryState::Pending);
                assert_eq!(reason.as_deref(), Some("worker refused"));
                apply_row_event(
                    &tx,
                    key,
                    mj_core::mailbox::delivery_machine::RowEvent::Accepted {
                        command_id: "command".into(),
                        ordinal: 1,
                        attempt_id: "attempt".into(),
                    },
                )
                .unwrap();
                assert_eq!(
                    mailbox_delivery_state_with(&tx, &session.id, key).unwrap(),
                    MailboxDeliveryState::Accepted(1)
                );
            }
            tx.commit().unwrap();
            if refusal_attempt.is_some() {
                reoffer_mirror_mailbox_events_with(
                    &mut connection,
                    &session.id,
                    &Default::default(),
                    0,
                )
                .unwrap();
                assert_eq!(
                    mailbox_delivery_state_with(&connection, &session.id, key).unwrap(),
                    MailboxDeliveryState::Failed("worker refused".into())
                );
            }
        }
    }

    #[test]
    fn clear_discards_uncertain_mail_and_rejects_late_receipt() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let session = super::super::tests::session("child", "project");
        save_session_to(&path, &session).unwrap();
        let mut connection = open(&path).unwrap();
        enqueue(&connection, &session.id, "uncertain");
        let tx = connection
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .unwrap();
        assert!(begin_mailbox_attempt_with(&tx, "uncertain", "command", "attempt").unwrap());
        apply_row_event(
            &tx,
            "uncertain",
            mj_core::mailbox::delivery_machine::RowEvent::Failed {
                reason: "worker refused".into(),
                attempt_id: None,
            },
        )
        .unwrap();
        assert!(
            mailbox_delivery_state_and_uncertainty_with(&tx, &session.id, "uncertain")
                .unwrap()
                .1
                .is_some()
        );
        clear_mailbox_with(&tx, &session.id, 1).unwrap();
        apply_row_event(
            &tx,
            "uncertain",
            mj_core::mailbox::delivery_machine::RowEvent::Accepted {
                command_id: "command".into(),
                ordinal: 1,
                attempt_id: "attempt".into(),
            },
        )
        .unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&tx, &session.id, "uncertain").unwrap(),
            MailboxDeliveryState::Discarded
        );
        tx.commit().unwrap();
    }

    #[test]
    fn clear_preserves_uncertain_mail_consumed_in_projection() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let session = super::super::tests::session("child", "project");
        save_session_to(&path, &session).unwrap();
        let mut connection = open(&path).unwrap();
        for (key, carrier, acknowledged) in [
            ("carrier", Some("carrier-command"), false),
            ("ack", None, true),
            ("pending", None, false),
        ] {
            enqueue(&connection, &session.id, key);
            assert!(begin_mailbox_attempt_with(&connection, key, "command", "attempt").unwrap());
            apply_row_event(
                &connection,
                key,
                mj_core::mailbox::delivery_machine::RowEvent::Failed {
                    reason: "unavailable".into(),
                    attempt_id: None,
                },
            )
            .unwrap();
            connection.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,carrier_command_id,explicitly_acknowledged,updated_at_ms) VALUES (?1,?2,?3,?4,1)", params![session.id, key, carrier, acknowledged]).unwrap();
        }
        let tx = connection
            .transaction_with_behavior(rusqlite::TransactionBehavior::Immediate)
            .unwrap();
        clear_mailbox_with(&tx, &session.id, 1).unwrap();
        tx.commit().unwrap();
        for key in ["carrier", "ack"] {
            let (state, reason) =
                mailbox_delivery_state_and_uncertainty_with(&connection, &session.id, key).unwrap();
            assert_eq!(state, MailboxDeliveryState::Pending);
            assert_eq!(reason.as_deref(), Some("unavailable"));
            let discarded: Option<String> = connection.query_row("SELECT discarded_reason FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2", params![session.id, key], |r| r.get(0)).unwrap();
            assert_eq!(discarded, None);
        }
        assert_eq!(
            mailbox_delivery_state_with(&connection, &session.id, "pending").unwrap(),
            MailboxDeliveryState::Discarded
        );
    }

    #[test]
    fn mailbox_attempt_migration_fences_previous_revision_and_preserves_rows() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let session = super::super::tests::session("child", "project");
        save_session_to(&path, &session).unwrap();
        let connection = open(&path).unwrap();
        enqueue(&connection, &session.id, "existing");
        super::super::schema::restore_pre185_materialized_sessions(&connection);
        connection.execute_batch(&format!("DROP TABLE mailbox_delivery_attempts; DELETE FROM schema_migrations WHERE version >= {MAILBOX_ATTEMPT_REVISION}; UPDATE schema_compatibility SET minimum_compatible_version={HISTORY_ONLY_INTENT_REVISION} WHERE singleton=1; PRAGMA user_version={HISTORY_ONLY_INTENT_REVISION};")).unwrap();
        drop(connection);
        let migrated = open(&path).unwrap();
        let schema = super::super::schema::read_schema_state(&migrated).unwrap();
        assert!(schema.revision >= MAILBOX_ATTEMPT_REVISION);
        assert!(schema.minimum_compatible >= Some(MAILBOX_ATTEMPT_REVISION));
        assert!(
            schema
                .ensure_supported_by(HISTORY_ONLY_INTENT_REVISION)
                .is_err()
        );
        assert_eq!(
            mailbox_delivery_state_with(&migrated, &session.id, "existing").unwrap(),
            MailboxDeliveryState::Pending
        );
    }

    fn enqueue(connection: &Connection, session: &str, key: &str) {
        let event = mj_core::mailbox::MailboxEvent {
            key: key.into(),
            source: "test".into(),
            wake: false,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::PlainText { text: key.into() },
        };
        enqueue_mailbox_event_with(
            connection,
            key,
            session,
            &serde_json::to_string(&event).unwrap(),
            false,
            false,
        )
        .unwrap();
    }

    #[test]
    fn mirror_restore_projection_and_mailbox_commit_or_rollback_together() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::archive::CanonicalMailbox;
        use mj_core::state::MaterializedSession;
        use mj_core::storage::MaterializedSessionMutation;
        const CHILD: &str = "MJ_TEST_ATOMIC_MIRROR_PROJECTION_MAILBOX";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mirror_restore_projection_and_mailbox_commit_or_rollback_together",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for mode in ["matching", "replace", "replace-absent"] {
            let mut session = super::super::tests::session(mode, "project");
            session.state = SessionState::Running;
            save_session(&session).unwrap();
            let connection = open(&database_path()).unwrap();
            if mode == "replace-absent" {
                connection
                    .execute(
                        "DELETE FROM materialized_sessions WHERE session_id=?1",
                        [mode],
                    )
                    .unwrap();
            } else {
                save_materialized_session(&MaterializedSession::empty(mode)).unwrap();
            }
            let old_generation = read_projection_generation_if_present(mode)
                .unwrap()
                .unwrap_or(0);
            let event = mj_core::mailbox::MailboxEvent {
                key: format!("subagent-message-{mode}"),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            };
            enqueue_peer_mailbox_event(
                &event.key,
                mode,
                &serde_json::to_string(&event).unwrap(),
                true,
                true,
                "peer",
            )
            .unwrap();
            mark_mailbox_event_accepted_for_attempt(
                &event.key,
                &mj_core::mailbox::mailbox_command_id(&event.key),
                26,
                "peer",
            )
            .unwrap();
            connection.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES (?1,?2,26,1)", params![mode,event.key]).unwrap();
            let mailbox = CanonicalMailbox::default();
            let mut projection = MaterializedSession::empty(mode);
            if mode != "matching" {
                projection.applied_event_ordinal = 2;
                projection.applied_event_digest = super::super::test_fixtures::event_digest(2);
            }
            let restore = || -> Result<bool> {
                if mode == "matching" {
                    advance_projection_generation_if_frontier_with_mirror(
                        mode,
                        0,
                        mj_core::relay::RELAY_EVENT_GENESIS_DIGEST,
                        None,
                        Some((&mailbox, 20)),
                    )
                } else {
                    save_restored_materialized_session(&projection, false, Some((&mailbox, 20)))?;
                    Ok(true)
                }
            };
            if mode == "matching" {
                assert!(
                    !advance_projection_generation_if_frontier_with_mirror(
                        mode,
                        99,
                        &super::super::test_fixtures::event_digest(99),
                        None,
                        Some((&mailbox, 20)),
                    )
                    .unwrap()
                );
                assert_eq!(read_projection_generation(mode).unwrap(), old_generation);
                assert_eq!(
                    mailbox_delivery_state(mode, &event.key).unwrap(),
                    MailboxDeliveryState::Accepted(26)
                );
            }
            connection.execute_batch("CREATE TRIGGER test_fail_mail_restore BEFORE DELETE ON mailbox_delivery_state BEGIN SELECT RAISE(ABORT,'injected restore failure'); END").unwrap();
            assert!(restore().is_err());
            assert_eq!(
                read_projection_generation_if_present(mode)
                    .unwrap()
                    .unwrap_or(0),
                old_generation
            );
            assert_eq!(
                mailbox_delivery_state(mode, &event.key).unwrap(),
                MailboxDeliveryState::Accepted(26)
            );
            let receipt: bool = connection.query_row("SELECT EXISTS(SELECT 1 FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2)", params![mode,event.key], |row| row.get(0)).unwrap();
            assert!(receipt);
            connection
                .execute_batch("DROP TRIGGER test_fail_mail_restore")
                .unwrap();
            assert!(restore().unwrap());
            assert_eq!(
                read_projection_generation(mode).unwrap(),
                old_generation + 1
            );
            assert_eq!(
                load_materialized_session(mode)
                    .unwrap()
                    .unwrap()
                    .applied_event_ordinal,
                if mode == "matching" { 0 } else { 2 },
            );
            assert_eq!(
                mailbox_delivery_state(mode, &event.key).unwrap(),
                MailboxDeliveryState::Pending
            );
            let receipt: bool = connection.query_row("SELECT EXISTS(SELECT 1 FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2)", params![mode,event.key], |row| row.get(0)).unwrap();
            assert!(!receipt);
            let error = apply_projection_event(
                mode,
                old_generation,
                1,
                mj_core::relay::RELAY_EVENT_GENESIS_DIGEST,
                &super::super::test_fixtures::event_digest(1),
                &MaterializedSessionMutation::default(),
            )
            .unwrap_err();
            assert!(error.is::<ProjectionSupersededError>(), "{error:#}");
        }
    }

    #[test]
    fn mirror_restore_fences_old_projection_before_reoffering_peer_mail() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::storage::{MaterializedMailboxDeliveryEvent, MaterializedSessionMutation};
        const CHILD: &str = "MJ_TEST_MIRROR_MAIL_PROJECTION_FENCE";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mirror_restore_fences_old_projection_before_reoffering_peer_mail",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        for existing in [false, true] {
            let id = if existing {
                "existing-generation"
            } else {
                "absent-generation"
            };
            let mut session = super::super::tests::session(id, "project");
            session.state = SessionState::Running;
            save_session(&session).unwrap();
            let mut connection = open(&database_path()).unwrap();
            connection
                .execute(
                    "DELETE FROM materialized_sessions WHERE session_id=?1",
                    [id],
                )
                .unwrap();
            if existing {
                connection.execute("INSERT INTO materialized_sessions(session_id,projection_generation) VALUES (?1,4)", [id]).unwrap();
            }
            let stale = read_projection_generation_if_present(id)
                .unwrap()
                .unwrap_or(0);
            assert_eq!(stale, if existing { 4 } else { 0 });
            let event = mj_core::mailbox::MailboxEvent {
                key: format!("subagent-message-{id}"),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            };
            enqueue_peer_mailbox_event(
                &event.key,
                id,
                &serde_json::to_string(&event).unwrap(),
                true,
                true,
                "peer-attempt",
            )
            .unwrap();
            let command = mj_core::mailbox::mailbox_command_id(&event.key);
            mark_mailbox_event_accepted_for_attempt(&event.key, &command, 26, "peer-attempt")
                .unwrap();
            reoffer_mirror_mailbox_events_with(&mut connection, id, &Default::default(), 20)
                .unwrap();
            assert_eq!(read_projection_generation(id).unwrap(), stale + 1);
            assert_eq!(
                mailbox_delivery_state_and_uncertainty(id, &event.key).unwrap(),
                (MailboxDeliveryState::Pending, None)
            );
            let mutation = MaterializedSessionMutation {
                mailbox_deliveries: vec![MaterializedMailboxDeliveryEvent::Accepted {
                    event_key: event.key.clone(),
                    sender_session_id: None,
                    from_parent: true,
                    ordinal: 26,
                }],
                ..Default::default()
            };
            let error = apply_projection_event(
                id,
                stale,
                1,
                mj_core::relay::RELAY_EVENT_GENESIS_DIGEST,
                &super::super::test_fixtures::event_digest(1),
                &mutation,
            )
            .unwrap_err();
            assert!(error.is::<ProjectionSupersededError>(), "{error:#}");
            assert_eq!(
                mailbox_delivery_state_and_uncertainty(id, &event.key).unwrap(),
                (MailboxDeliveryState::Pending, None)
            );
            let stale_receipt: bool = connection.query_row("SELECT EXISTS(SELECT 1 FROM mailbox_delivery_state WHERE session_id=?1 AND event_key=?2)", params![id,event.key], |row| row.get(0)).unwrap();
            assert!(!stale_receipt);
        }
    }

    #[test]
    fn mirror_restore_removes_unretained_post_cut_projected_receipts_before_peer_catchup() {
        use crate::test_isolation::{IsolatedTest, test_name};
        use mj_core::storage::{MaterializedMailboxDeliveryEvent, MaterializedSessionMutation};
        const CHILD: &str = "MJ_TEST_MIRROR_PROJECTED_RECEIPT_CUT";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "mirror_restore_removes_unretained_post_cut_projected_receipts_before_peer_catchup",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = install_isolated_test_writer();
        let mut session = super::super::tests::session("recipient", "project");
        session.state = SessionState::Running;
        save_session(&session).unwrap();
        let entries = [
            ("pre-cut", 10),
            ("post-cut-retained", 25),
            ("post-cut-lost", 26),
            ("post-cut-discarded", 27),
        ];
        let mutation = MaterializedSessionMutation {
            mailbox_deliveries: entries
                .iter()
                .map(
                    |(key, ordinal)| MaterializedMailboxDeliveryEvent::Accepted {
                        event_key: (*key).into(),
                        sender_session_id: None,
                        from_parent: true,
                        ordinal: *ordinal,
                    },
                )
                .collect(),
            ..Default::default()
        };
        apply_projection_event_test(
            &database_path(),
            &session.id,
            1,
            mj_core::relay::RELAY_EVENT_GENESIS_DIGEST,
            &super::super::test_fixtures::event_digest(1),
            &mutation,
        )
        .unwrap();
        let mut connection = open(&database_path()).unwrap();
        connection.execute("UPDATE mailbox_delivery_state SET discarded_reason=?2 WHERE session_id=?1 AND event_key='post-cut-discarded'", params![session.id, MAILBOX_CLEARED_REASON]).unwrap();
        let retained = ["post-cut-retained".to_owned()].into_iter().collect();
        reoffer_mirror_mailbox_events_with(&mut connection, &session.id, &retained, 20).unwrap();
        let preserved: Vec<String> = connection.prepare("SELECT event_key FROM mailbox_delivery_state WHERE session_id=?1 ORDER BY event_key").unwrap().query_map([&session.id], |row| row.get(0)).unwrap().collect::<rusqlite::Result<_>>().unwrap();
        assert_eq!(
            preserved,
            ["post-cut-discarded", "post-cut-retained", "pre-cut"]
        );
        for (key, _) in entries {
            let event = mj_core::mailbox::MailboxEvent {
                key: key.into(),
                source: "parent".into(),
                wake: true,
                created_at_ms: 1,
                body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                    text: "hello".into(),
                },
            };
            enqueue_peer_mailbox_event(
                key,
                &session.id,
                &serde_json::to_string(&event).unwrap(),
                true,
                true,
                "peer",
            )
            .unwrap();
        }
        for (key, expected) in [
            ("pre-cut", MailboxDeliveryState::Accepted(10)),
            ("post-cut-retained", MailboxDeliveryState::Accepted(25)),
            ("post-cut-lost", MailboxDeliveryState::Pending),
            ("post-cut-discarded", MailboxDeliveryState::Discarded),
        ] {
            assert_eq!(
                mailbox_delivery_state_and_uncertainty(&session.id, key).unwrap(),
                (expected, None),
                "{key}"
            );
        }
        let pending = pending_mailbox_events(10).unwrap();
        assert_eq!(pending.len(), 1);
        assert_eq!(pending[0].event_key, "post-cut-lost");
    }

    #[test]
    fn mirror_restore_reoffers_only_receipts_absent_from_seed() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("store.sqlite3");
        let session = super::super::tests::session("child", "project");
        save_session_to(&path, &session).unwrap();
        let mut connection = open(&path).unwrap();
        for key in [
            "pending-in-seed",
            "delivered-in-seed",
            "after-seed",
            "aged-out-before-seed",
            "legacy-null-ordinal",
            "discarded",
            "failed",
        ] {
            enqueue(&connection, &session.id, key);
            record_test_receipt(&connection, key, "receipt", 42).unwrap();
        }
        connection
            .execute(
                "UPDATE mailbox_outbox SET failure='terminal' WHERE event_key='failed'",
                [],
            )
            .unwrap();
        connection.execute("UPDATE mailbox_outbox SET accepted_ordinal=10 WHERE event_key='aged-out-before-seed'", []).unwrap();
        connection.execute("UPDATE mailbox_outbox SET accepted_ordinal=NULL WHERE event_key='legacy-null-ordinal'", []).unwrap();
        connection.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,updated_at_ms,discarded_reason) VALUES (?1,'discarded',1,?2)", params![session.id, MAILBOX_CLEARED_REASON]).unwrap();
        let retained = ["pending-in-seed".to_owned(), "delivered-in-seed".to_owned()]
            .into_iter()
            .collect();
        reoffer_mirror_mailbox_events_with(&mut connection, &session.id, &retained, 20).unwrap();
        for (key, expected) in [
            ("pending-in-seed", true),
            ("delivered-in-seed", true),
            ("after-seed", false),
            ("aged-out-before-seed", true),
            ("discarded", true),
            ("failed", true),
        ] {
            let receipt: (Option<String>, Option<String>, Option<u64>) = connection.query_row(
                "SELECT accepted_at, accepted_command_id, accepted_ordinal FROM mailbox_outbox WHERE event_key=?1",
                [key], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)),
            ).unwrap();
            assert_eq!(receipt.0.is_some(), expected, "{key}");
            assert_eq!(receipt.1.is_some(), expected, "{key}");
            assert_eq!(receipt.2.is_some(), expected, "{key}");
        }
        let (accepted, ordinal): (Option<String>, Option<i64>) = connection.query_row(
            "SELECT accepted_at, accepted_ordinal FROM mailbox_outbox WHERE event_key='legacy-null-ordinal'",
            [], |row| Ok((row.get(0)?, row.get(1)?)),
        ).unwrap();
        assert!(accepted.is_some());
        assert!(ordinal.is_none());
        record_test_receipt(&connection, "after-seed", "new-receipt", 43).unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&connection, &session.id, "after-seed").unwrap(),
            MailboxDeliveryState::Accepted(43)
        );
    }

    fn enqueue_question(connection: &Connection, parent: &str, child: &str, key: &str) {
        let event = mj_core::mailbox::MailboxEvent {
            key: key.into(),
            source: "session_message".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::SessionMessage {
                from: mj_core::mailbox::Sender::Session {
                    id: child.into(),
                    title: child.into(),
                },
                text: format!(
                    "Your sub-agent asked this question: pick one. Answer with send_message to session_id {child}."
                ),
            },
        };
        enqueue_mailbox_event_with(
            connection,
            key,
            parent,
            &serde_json::to_string(&event).unwrap(),
            true,
            true,
        )
        .unwrap();
    }

    // Hard-won: #1345: a forwarded question outlived the child that could
    // receive its answer; delivery then invited a send_message that failed.
    /// Pending questions from children that stopped, closed, or vanished are
    /// pruned; a live child's question and accepted delivery history stay.
    #[test]
    fn stale_child_questions_are_pruned_but_live_and_accepted_ones_stay() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("mj.sqlite3");
        let mut parent = super::super::tests::session("parent", "project");
        parent.state = SessionState::Running;
        save_session_to(&path, &parent).unwrap();
        for (child, state) in [
            ("running-child", SessionState::Running),
            ("stopped-child", SessionState::Stopped),
            ("gone-child", SessionState::Running),
        ] {
            let mut record = super::super::tests::session(child, "project");
            record.state = state;
            save_session_to(&path, &record).unwrap();
        }
        let connection = open(&path).unwrap();
        enqueue_question(
            &connection,
            "parent",
            "running-child",
            "subagent-question-running-child-1",
        );
        enqueue_question(
            &connection,
            "parent",
            "stopped-child",
            "subagent-question-stopped-child-1",
        );
        enqueue_question(
            &connection,
            "parent",
            "gone-child",
            "subagent-question-gone-child-1",
        );
        enqueue_question(
            &connection,
            "parent",
            "stopped-child",
            "subagent-question-stopped-child-2",
        );
        enqueue_question(
            &connection,
            "parent",
            "stopped-child",
            "subagent-question-stopped-child-attempt",
        );
        assert!(
            begin_mailbox_attempt_with(
                &connection,
                "subagent-question-stopped-child-attempt",
                "command",
                "attempt"
            )
            .unwrap()
        );
        // Accepted delivery history is not pruned.
        connection
            .execute(
                "UPDATE mailbox_outbox SET accepted_at='now' WHERE event_key='subagent-question-stopped-child-2'",
                [],
            )
            .unwrap();
        // The child row disappearing entirely is terminal too. The deletion
        // trigger removes rows addressed TO it; questions FROM it remain.
        connection
            .execute("DELETE FROM sessions WHERE session_id='gone-child'", [])
            .unwrap();
        assert_eq!(prune_stale_subagent_questions_with(&connection).unwrap(), 2);
        let remaining = |pattern: &str| {
            connection
                .query_row(
                    "SELECT count(*) FROM mailbox_outbox WHERE event_key LIKE ?1",
                    [pattern],
                    |row| row.get::<_, u64>(0),
                )
                .unwrap()
        };
        assert_eq!(remaining("subagent-question-running-child-%"), 1);
        assert_eq!(remaining("subagent-question-stopped-child-%"), 2);
        assert!(
            mailbox_delivery_state_and_uncertainty_with(
                &connection,
                "parent",
                "subagent-question-stopped-child-attempt"
            )
            .unwrap()
            .1
            .is_some()
        );
        assert_eq!(remaining("subagent-question-gone-child-%"), 0);
    }

    fn complete_clear(path: &Path, fail: bool) -> Result<()> {
        let session = load_materialized_session_from(path, "cleared")?.unwrap();
        let command_id = format!("clear-{}", session.applied_event_ordinal + 1);
        let mut event = RelayEvent {
            format: mj_core::relay::RELAY_EVENT_FORMAT_V1,
            ordinal: session.applied_event_ordinal + 1,
            previous_digest: session.applied_event_digest.clone(),
            digest: String::new(),
            recorded_at_ms: 10,
            command_id: Some(command_id.clone()),
            observation: RelayObservation::CommandCompleted {
                command_id,
                command: Some(RelayCommandKind::ClearContext),
                barrier_command_id: None,
                outcome: RelayCommandOutcome::ContextCleared {
                    native_session_id: "fresh".into(),
                    memory: None,
                },
            },
        };
        event.digest = relay_event_digest(&event)?;
        let mutation = mj_transcript::projection::project_relay_event(&session, &event)?.mutation;
        apply_projection_page_test(path, "cleared", |page| {
            page.apply(
                event.ordinal,
                &event.previous_digest,
                &event.digest,
                &mutation,
            )?;
            if fail {
                bail!("injected clear rollback");
            }
            Ok(())
        })
    }

    // Hard-won: session cleanup: deleted and destroyed sessions must not retain subscriptions.
    #[test]
    fn rows_of_a_gone_session_cannot_outlive_it() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("mj.sqlite3");
        for id in ["deleted", "destroyed", "kept"] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        let connection = open(&path).unwrap();
        for (number, session) in ["deleted", "destroyed", "kept"].into_iter().enumerate() {
            enqueue(&connection, session, &format!("message-{session}"));
            connection.execute("INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at) VALUES ('a','b',?1,'issue','t','u','c')", [number as i64]).unwrap();
            connection
                .execute(
                    "INSERT INTO github_watch_subscriptions VALUES ('a','b',?1,?2,'creator','c')",
                    params![number as i64, session],
                )
                .unwrap();
        }
        connection
            .execute("DELETE FROM sessions WHERE session_id='deleted'", [])
            .unwrap();
        connection
            .execute(
                "UPDATE sessions SET state='destroyed-with-data-loss' WHERE session_id='destroyed'",
                [],
            )
            .unwrap();
        for gone in ["deleted", "destroyed", "never-existed"] {
            let (state, reason) =
                mailbox_delivery_state_and_uncertainty_with(&connection, gone, "missing").unwrap();
            assert_eq!(state, MailboxDeliveryState::Pending);
            assert_eq!(
                reason.as_deref(),
                Some(mj_core::mailbox::DESTROYED_DELIVERY_UNCERTAINTY)
            );
            let count:i64=connection.query_row("SELECT (SELECT count(*) FROM mailbox_outbox WHERE target_session_id=?1)+(SELECT count(*) FROM github_watch_subscriptions WHERE session_id=?1)",[gone],|r|r.get(0)).unwrap();
            assert_eq!(count, 0);
            assert_eq!(connection.execute("INSERT INTO github_watch_subscriptions VALUES ('a','b',5,?1,'participant','c')",[gone]).unwrap(),0);
        }
        assert!(
            mailbox_delivery_state_and_uncertainty_with(&connection, "kept", "missing").is_err()
        );
        assert_eq!(
            connection
                .query_row("SELECT count(*) FROM github_watch_items", [], |r| r
                    .get::<_, i64>(0))
                .unwrap(),
            1
        );
    }

    #[test]
    fn clear_github_subscriptions_commits_with_projection_and_replay_preserves_newer_interest() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("mj.sqlite3");
        for id in ["cleared", "other"] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        let c = open(&path).unwrap();
        c.execute_batch("INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at) VALUES ('a','b',1,'issue','t','u','c'),('a','b',2,'issue','t','u','c'); INSERT INTO github_watch_subscriptions VALUES ('a','b',1,'cleared','creator','c'),('a','b',2,'cleared','participant','c'),('a','b',2,'other','creator','c'); INSERT INTO github_query_subscriptions(session_id,owner,repo,follow,clear_ordinal,created_at,query) VALUES ('cleared','a','b',0,0,'c','q'),('other','a','b',0,0,'c','q');").unwrap();
        assert!(complete_clear(&path, true).is_err());
        assert_eq!(
            c.query_row("SELECT count(*) FROM github_watch_subscriptions", [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            3
        );
        complete_clear(&path, false).unwrap();
        assert_eq!(
            c.query_row("SELECT count(*) FROM github_watch_items", [], |r| r
                .get::<_, i64>(0))
                .unwrap(),
            1
        );
        assert_eq!(
            c.query_row(
                "SELECT count(*) FROM github_watch_subscriptions WHERE session_id='cleared'",
                [],
                |r| r.get::<_, i64>(0)
            )
            .unwrap(),
            0
        );
        let query_subscribers = |session: &str| -> Vec<String> {
            let mut statement = c
                .prepare("SELECT session_id FROM github_query_subscriptions WHERE session_id=?1")
                .unwrap();
            statement
                .query_map([session], |r| r.get(0))
                .unwrap()
                .collect::<rusqlite::Result<_>>()
                .unwrap()
        };
        assert!(query_subscribers("cleared").is_empty());
        assert_eq!(query_subscribers("other"), ["other"]);
        c.execute(
            "INSERT INTO github_watch_subscriptions VALUES ('a','b',2,'cleared','participant','c')",
            [],
        )
        .unwrap();
        save_materialized_session_to(&path, &MaterializedSession::empty("cleared")).unwrap();
        complete_clear(&path, false).unwrap();
        assert_eq!(
            c.query_row(
                "SELECT count(*) FROM github_watch_subscriptions WHERE session_id='cleared'",
                [],
                |r| r.get::<_, i64>(0)
            )
            .unwrap(),
            1
        );
    }

    // Hard-won: 2b74434f9: queued daemon events survived /clear and historical resets could discard newer mail.
    #[test]
    fn clear_mailbox_commits_with_projection_and_replay_preserves_newer_events() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("mj.sqlite3");
        for id in ["cleared", "other"] {
            save_session_to(&path, &super::super::tests::session(id, "project")).unwrap();
        }
        let connection = open(&path).unwrap();
        enqueue(&connection, "cleared", "before");
        assert!(
            begin_mailbox_attempt_with(&connection, "before", "late-ack", "test-attempt").unwrap()
        );
        enqueue(&connection, "cleared", "during");
        enqueue(&connection, "cleared", "accepted-before-clear");
        record_test_receipt(&connection, "accepted-before-clear", "delivery", 1).unwrap();
        connection.execute("INSERT INTO mailbox_delivery_state(session_id,event_key,accepted_ordinal,updated_at_ms) VALUES ('cleared','accepted-before-clear',1,1)", []).unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&connection, "cleared", "accepted-before-clear").unwrap(),
            MailboxDeliveryState::Accepted(1)
        );
        enqueue(&connection, "other", "other-message");
        assert!(complete_clear(&path, true).is_err());
        assert_eq!(
            mailbox_delivery_state_with(&connection, "cleared", "before").unwrap(),
            MailboxDeliveryState::Pending
        );
        complete_clear(&path, false).unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&connection, "cleared", "accepted-before-clear").unwrap(),
            MailboxDeliveryState::Discarded
        );
        let failure: Option<String> = connection
            .query_row(
                "SELECT failure FROM mailbox_outbox WHERE event_key='accepted-before-clear'",
                [],
                |row| row.get(0),
            )
            .unwrap();
        assert_eq!(failure, None);
        for key in ["before", "during"] {
            assert_eq!(
                mailbox_delivery_state_with(&connection, "cleared", key).unwrap(),
                MailboxDeliveryState::Discarded
            );
        }
        // A late acknowledgement cannot overwrite the terminal discard.
        record_test_receipt(&connection, "before", "late-ack", 99).unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&connection, "cleared", "before").unwrap(),
            MailboxDeliveryState::Discarded
        );
        enqueue(&connection, "cleared", "after");
        drop(connection);
        save_materialized_session_to(&path, &MaterializedSession::empty("cleared")).unwrap();
        complete_clear(&path, false).unwrap();
        let connection = open(&path).unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&connection, "cleared", "after").unwrap(),
            MailboxDeliveryState::Pending
        );
        assert_eq!(
            mailbox_delivery_state_with(&connection, "other", "other-message").unwrap(),
            MailboxDeliveryState::Pending
        );
        complete_clear(&path, false).unwrap();
        assert_eq!(
            mailbox_delivery_state_with(&connection, "cleared", "after").unwrap(),
            MailboxDeliveryState::Discarded
        );
        enqueue(&connection, "cleared", "before");
        assert_eq!(
            mailbox_delivery_state_with(&connection, "cleared", "before").unwrap(),
            MailboxDeliveryState::Discarded
        );
    }
}
