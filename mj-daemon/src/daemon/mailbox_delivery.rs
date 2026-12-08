//! Single daemon owner for durable mailbox delivery to relay workers.

use std::collections::{BTreeMap, HashMap};
use std::sync::{Mutex, OnceLock};
use std::time::Duration;

use anyhow::{Context, Result};
use tokio::sync::Notify;
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;

use crate::daemon::RuntimeState;
use mj_controller::mailbox_outbox::*;
use mj_controller::session_manager::SessionManagerControl;

const PENDING_BATCH_PER_SESSION: usize = 256;
const SESSION_CONCURRENCY: usize = 8;
const DELIVERY_TIMEOUT: Duration = Duration::from_secs(15);
const WORKER_SWEEP: Duration = Duration::from_secs(5);

/// The event each session's delivery last stopped at, and why. This only
/// keeps a held event from being logged on every sweep; a new daemon logs
/// each waiting event once more.
#[derive(Debug, Clone, PartialEq, Eq)]
struct WaitingNotice {
    event_key: String,
    reason: String,
}

fn waiting_notices() -> &'static Mutex<HashMap<String, WaitingNotice>> {
    static NOTICES: OnceLock<Mutex<HashMap<String, WaitingNotice>>> = OnceLock::new();
    NOTICES.get_or_init(Default::default)
}

fn waited_ms(created_at_ms: u64) -> i64 {
    mj_core::clock::epoch_millis().saturating_sub(i64::try_from(created_at_ms).unwrap_or(i64::MAX))
}

/// Log when a session's delivery starts waiting on an event or the reason
/// changes. The outbox retries every few seconds, so repeating an unchanged
/// reason would bury the log.
fn note_waiting(
    session_id: &str,
    event_key: &str,
    created_at_ms: u64,
    reason: &str,
    error: Option<&str>,
) {
    let notice = WaitingNotice {
        event_key: event_key.to_owned(),
        reason: reason.to_owned(),
    };
    let mut notices = waiting_notices()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    if notices.get(session_id) == Some(&notice) {
        return;
    }
    notices.insert(session_id.to_owned(), notice);
    drop(notices);
    let waited_ms = waited_ms(created_at_ms);
    match error {
        Some(error) => tracing::info!(
            %session_id,
            %event_key,
            %reason,
            %error,
            waited_ms,
            "mailbox event is waiting for delivery"
        ),
        None => tracing::info!(
            %session_id,
            %event_key,
            %reason,
            waited_ms,
            "mailbox event is waiting for delivery"
        ),
    }
}

/// Forget a session's waiting notice once its event leaves the outbox, and
/// say how long an event that had been logged as waiting was held.
fn note_settled(session_id: &str, event_key: &str, created_at_ms: u64, outcome: &str) {
    let mut notices = waiting_notices()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner());
    if notices
        .get(session_id)
        .is_none_or(|notice| notice.event_key != event_key)
    {
        return;
    }
    notices.remove(session_id);
    drop(notices);
    tracing::info!(
        %session_id,
        %event_key,
        %outcome,
        waited_ms = waited_ms(created_at_ms),
        "mailbox event stopped waiting"
    );
}

/// Drop notices for sessions with nothing left pending, such as after a
/// `/clear` discarded their events or the session was destroyed.
fn retain_waiting_notices<'a>(pending_sessions: impl IntoIterator<Item = &'a String>) {
    let pending: std::collections::HashSet<&String> = pending_sessions.into_iter().collect();
    waiting_notices()
        .lock()
        .unwrap_or_else(|poisoned| poisoned.into_inner())
        .retain(|session_id, _| pending.contains(session_id));
}

/// Retry durable events when they are enqueued and periodically after workers
/// attach. This service holds no upgrade admission: every accepted command has
/// a stable id and stays pending until the worker acknowledges it.
pub(crate) async fn run(
    state: std::sync::Arc<RuntimeState>,
    sessions: SessionManagerControl,
    stop: CancellationToken,
) -> Result<()> {
    let mut sweep = tokio::time::interval(WORKER_SWEEP);
    sweep.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
    let mut retries = HashMap::new();
    while let Some(maintenance) = next_wake(outbox_notify(), &mut sweep, &stop).await {
        if stop.is_cancelled() {
            return Ok(());
        }
        if maintenance && let Err(error) = reconcile_durable_state(&state, &stop).await {
            tracing::warn!(error = %format!("{error:#}"), "mailbox reconciliation failed; the next sweep will retry");
        }
        if let Err(error) = process_pending(
            state.clone(),
            sessions.clone(),
            stop.clone(),
            &mut retries,
            maintenance,
        )
        .await
        {
            tracing::warn!(error = %format!("{error:#}"), "mailbox outbox sweep failed; pending rows remain durable");
        }
    }
    Ok(())
}

/// Session publications wake delivery immediately. Historical repair belongs
/// only to the periodic sweep; streaming output must not accelerate it.
async fn next_wake(
    notify: &Notify,
    sweep: &mut tokio::time::Interval,
    stop: &CancellationToken,
) -> Option<bool> {
    tokio::select! {
        _ = stop.cancelled() => None,
        _ = notify.notified() => Some(false),
        _ = sweep.tick() => Some(true),
    }
}

async fn reconcile_durable_state(state: &RuntimeState, stop: &CancellationToken) -> Result<()> {
    mj_core::runtime::spawn_blocking(mj_controller::database::reconcile_pending_subagent_questions)
        .await
        .context("child question reconciliation task failed")??;
    let pruned_stopped_children = mj_core::runtime::spawn_blocking(
        mj_controller::database::prune_pending_messages_for_stopped_children,
    )
    .await
    .context("stopped child message cleanup task failed")??;
    if pruned_stopped_children > 0 {
        tracing::info!(
            count = pruned_stopped_children,
            "removed pending mailbox messages for stopped children"
        );
    }
    let pruned_stale_questions =
        mj_core::runtime::spawn_blocking(mj_controller::database::prune_stale_subagent_questions)
            .await
            .context("stale child question cleanup task failed")??;
    if pruned_stale_questions > 0 {
        tracing::info!(
            count = pruned_stale_questions,
            "removed pending questions whose child can no longer receive an answer"
        );
    }
    // Lifecycle recovery can settle a finish after startup reconciliation.
    // Rebuild missing events from durable state on the same bounded sweep
    // that retries their delivery, including after a missed completion update.
    let parents = state.subagent_report_parent_ids();
    for parent in parents {
        if stop.is_cancelled() {
            return Ok(());
        }
        if let Err(error) = state.reconcile_parent_reports(&parent).await {
            if error.is::<crate::server_runtime::api::DelegationQueueConnecting>() {
                tracing::debug!(parent_session_id = %parent, "parent report reconciliation deferred while delegation queue connects");
            } else {
                tracing::warn!(parent_session_id = %parent, error = %format!("{error:#}"),
                    "parent report reconciliation failed; the next mailbox sweep will retry");
            }
        }
    }
    Ok(())
}

// A blocked event waits for the existing periodic worker sweep.
#[cfg(test)]
struct Retry {
    event_key: String,
}

#[cfg(test)]
impl Retry {
    fn ready(&self, blocked_present: bool, sweep: bool) -> bool {
        mj_core::mailbox::delivery_machine::retry_ready(blocked_present, sweep)
    }
}

async fn process_pending(
    state: std::sync::Arc<RuntimeState>,
    sessions: SessionManagerControl,
    stop: CancellationToken,
    retries: &mut HashMap<String, mj_core::mailbox::delivery_machine::RecipientDelivery>,
    sweep: bool,
) -> Result<()> {
    let entries = mj_core::runtime::spawn_blocking(|| {
        mj_controller::database::pending_mailbox_events(PENDING_BATCH_PER_SESSION)
    })
    .await
    .context("mailbox outbox read task failed")??;
    let mut by_session = BTreeMap::new();
    for entry in entries {
        by_session
            .entry(entry.target_session_id.clone())
            .or_insert_with(Vec::new)
            .push(entry);
    }
    retain_waiting_notices(by_session.keys());
    retries.retain(|id, _| by_session.contains_key(id));

    let mut work = by_session.into_iter();
    let mut active = JoinSet::new();
    loop {
        while active.len() < SESSION_CONCURRENCY {
            let Some((session_id, events)) = work.next() else {
                break;
            };
            use mj_core::mailbox::delivery_machine::{
                self, DeliveryEffect, DeliveryEvent, DeliveryRow,
            };
            let rows: Vec<_> = events
                .iter()
                .map(|event| DeliveryRow {
                    key: event.event_key.clone(),
                })
                .collect();
            let mut machine = retries
                .remove(&session_id)
                .unwrap_or_else(|| delivery_machine::recover(&session_id, &rows));
            delivery_machine::step(&mut machine, DeliveryEvent::Refresh(rows));
            if matches!(
                delivery_machine::step(&mut machine, DeliveryEvent::Pace { sweep }).as_slice(),
                [DeliveryEffect::Deferred]
            ) {
                retries.insert(session_id, machine);
                continue;
            }
            let state = state.clone();
            let sessions = sessions.clone();
            let stop = stop.clone();
            active.spawn(async move {
                let pending = deliver_session_events_with_machine(
                    state,
                    sessions,
                    stop,
                    session_id.clone(),
                    events,
                    &mut machine,
                )
                .await;
                (session_id, machine, pending)
            });
        }
        if active.is_empty() {
            break;
        }
        tokio::select! {
            _ = stop.cancelled() => {
                active.abort_all();
                while let Some(result) = active.join_next().await {
                    if let Err(error) = result && !error.is_cancelled() {
                        tracing::warn!(%error, "mailbox delivery task failed during shutdown");
                    }
                }
                return Ok(());
            }
            result = active.join_next() => {
                match result.context("mailbox delivery task disappeared")? {
                    Ok((session_id, machine, pending)) => {
                        if pending.is_some() { retries.insert(session_id, machine); }
                    }
                    Err(error) => tracing::warn!(%error, "mailbox delivery task panicked"),
                }
            }
        }
    }
    Ok(())
}

#[cfg(test)]
pub(crate) async fn deliver_session_events(
    state: std::sync::Arc<dyn crate::server_runtime::api::ExportRuntime>,
    sessions: SessionManagerControl,
    stop: CancellationToken,
    session_id: String,
    events: Vec<mj_controller::database::MailboxOutboxEntry>,
) -> Option<String> {
    use mj_core::mailbox::delivery_machine::{self, DeliveryRow};
    let rows: Vec<_> = events
        .iter()
        .map(|event| DeliveryRow {
            key: event.event_key.clone(),
        })
        .collect();
    let mut machine = delivery_machine::recover(&session_id, &rows);
    deliver_session_events_with_machine(state, sessions, stop, session_id, events, &mut machine)
        .await
}

async fn deliver_session_events_with_machine(
    state: std::sync::Arc<dyn crate::server_runtime::api::ExportRuntime>,
    sessions: SessionManagerControl,
    stop: CancellationToken,
    session_id: String,
    events: Vec<mj_controller::database::MailboxOutboxEntry>,
    machine: &mut mj_core::mailbox::delivery_machine::RecipientDelivery,
) -> Option<String> {
    use mj_core::mailbox::delivery_machine::{
        self, AttemptResult, DeliveryEffect, DeliveryEvent, RowEvent,
    };
    for entry in events {
        if stop.is_cancelled() {
            return None;
        }
        let attempt_id = match mj_core::relay::new_command_id("mailbox-attempt") {
            Ok(id) => id,
            Err(error) => {
                tracing::warn!(%session_id, event_key = %entry.event_key, %error, "could not create mailbox attempt identifier");
                return Some(entry.event_key);
            }
        };
        let DeliveryEffect::PersistRow {
            key: selected,
            event: RowEvent::BeginAttempt { command_id, .. },
        } = delivery_machine::step(
            machine,
            DeliveryEvent::Sweep {
                attempt_id: attempt_id.clone(),
            },
        )
        .pop()
        .expect("delivery machine must prepare the next row")
        else {
            unreachable!("delivery machine must prepare the next row")
        };
        debug_assert_eq!(selected, entry.event_key);
        let event = match serde_json::from_str::<mj_core::mailbox::MailboxEvent>(&entry.event_json)
        {
            Ok(event) => event,
            Err(error) => {
                tracing::error!(%session_id, event_key = %entry.event_key, %error, "mailbox outbox row contains an invalid event");
                delivery_machine::step(machine, DeliveryEvent::AttemptSkipped);
                continue;
            }
        };
        let created_at_ms = event.created_at_ms;
        match deliver_mailbox_event_with_machine(
            state.clone(),
            &sessions,
            &session_id,
            event,
            entry.unpark,
            machine,
            (&command_id, &attempt_id),
        )
        .await
        {
            Ok(SweepDelivery::Delivery(MailboxEventDelivery::Accepted(ordinal))) => {
                let DeliveryEffect::PersistRow {
                    key,
                    event:
                        RowEvent::Accepted {
                            command_id: mark_id,
                            ordinal,
                            attempt_id: receipt_attempt,
                        },
                } = delivery_machine::step(
                    machine,
                    DeliveryEvent::AttemptResult(AttemptResult::Accepted(ordinal)),
                )
                .pop()
                .expect("accepted row requires a receipt")
                else {
                    unreachable!("accepted row effect")
                };
                match mj_core::runtime::spawn_blocking(move || {
                    mj_controller::database::mark_mailbox_event_accepted_for_attempt(
                        &key,
                        &mark_id,
                        ordinal,
                        &receipt_attempt,
                    )
                })
                .await
                {
                    Ok(Ok(())) => {
                        delivery_machine::step(machine, DeliveryEvent::RowCommitted);
                        note_settled(&session_id, &entry.event_key, created_at_ms, "accepted");
                    }
                    Ok(Err(error)) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "mailbox command was accepted but its outbox acknowledgement was not recorded; it will retry with the same command id");
                        delivery_machine::step(machine, DeliveryEvent::RowCommitFailed);
                        return Some(entry.event_key);
                    }
                    Err(error) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "mailbox acknowledgement task failed; it will retry with the same command id");
                        delivery_machine::step(machine, DeliveryEvent::RowCommitFailed);
                        return Some(entry.event_key);
                    }
                }
            }
            Ok(SweepDelivery::Delivery(MailboxEventDelivery::Pending(reason))) => {
                note_waiting(&session_id, &entry.event_key, created_at_ms, &reason, None);
                let DeliveryEffect::Wait { key } = delivery_machine::step(
                    machine,
                    DeliveryEvent::AttemptResult(AttemptResult::Retry),
                )
                .pop()
                .expect("retry must wait") else {
                    unreachable!("retry effect")
                };
                return Some(key);
            }
            Ok(SweepDelivery::Delivery(MailboxEventDelivery::Discarded)) => {
                delivery_machine::step(
                    machine,
                    DeliveryEvent::AttemptResult(AttemptResult::Discarded),
                );
                tracing::debug!(%session_id, event_key = %entry.event_key, "mailbox event was discarded by /clear");
                note_settled(&session_id, &entry.event_key, created_at_ms, "discarded");
            }
            Ok(SweepDelivery::Closed(reason)) => {
                match commit_closed_refusal(machine, &session_id, &reason).await {
                    Ok(true) => {
                        note_settled(&session_id, &entry.event_key, created_at_ms, "settled")
                    }
                    Ok(false) => {
                        note_waiting(
                            &session_id,
                            &entry.event_key,
                            created_at_ms,
                            "recipient reopened; delivery will retry",
                            None,
                        );
                        return Some(entry.event_key);
                    }
                    Err(error) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "closed recipient settlement failed; delivery will retry");
                        return Some(entry.event_key);
                    }
                }
            }
            Ok(SweepDelivery::Delivery(MailboxEventDelivery::Failed(reason))) => {
                let DeliveryEffect::PersistRow {
                    key,
                    event:
                        RowEvent::Failed {
                            reason: persisted_reason,
                            attempt_id: failure_attempt,
                        },
                } = delivery_machine::step(
                    machine,
                    DeliveryEvent::AttemptResult(AttemptResult::Failed(reason.clone())),
                )
                .pop()
                .expect("failure must be persisted")
                else {
                    unreachable!("failure effect")
                };
                match mj_core::runtime::spawn_blocking(move || match failure_attempt {
                    Some(attempt) => {
                        mj_controller::database::mark_mailbox_event_failed_for_attempt(
                            &key,
                            &persisted_reason,
                            &attempt,
                        )
                    }
                    None => {
                        mj_controller::database::mark_mailbox_event_failed(&key, &persisted_reason)
                    }
                })
                .await
                {
                    Ok(Ok(())) => {
                        delivery_machine::step(machine, DeliveryEvent::RowCommitted);
                        tracing::warn!(
                            %session_id,
                            event_key = %entry.event_key,
                            %reason,
                            "mailbox delivery disposition was recorded"
                        );
                        note_settled(&session_id, &entry.event_key, created_at_ms, "settled");
                    }
                    Ok(Err(error)) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "failed to persist mailbox delivery failure; event remains pending");
                        delivery_machine::step(machine, DeliveryEvent::RowCommitFailed);
                        return Some(entry.event_key);
                    }
                    Err(error) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "mailbox failure persistence task failed; event remains pending");
                        delivery_machine::step(machine, DeliveryEvent::RowCommitFailed);
                        return Some(entry.event_key);
                    }
                }
            }
            Err(error) => {
                let error = format!("{error:#}");
                tracing::debug!(%session_id, event_key = %entry.event_key, %command_id, %error, "mailbox delivery is pending and will retry with the same command id");
                note_waiting(
                    &session_id,
                    &entry.event_key,
                    created_at_ms,
                    "the delivery attempt did not finish; it will retry with the same command id",
                    Some(&error),
                );
                let DeliveryEffect::Wait { key } = delivery_machine::step(
                    machine,
                    DeliveryEvent::AttemptResult(AttemptResult::Retry),
                )
                .pop()
                .expect("retry must wait") else {
                    unreachable!("retry effect")
                };
                return Some(key);
            }
        }
    }
    None
}

pub(crate) async fn commit_closed_refusal(
    machine: &mut mj_core::mailbox::delivery_machine::RecipientDelivery,
    session_id: &str,
    reason: &str,
) -> Result<bool> {
    use mj_core::mailbox::delivery_machine::{
        self, AttemptResult, DeliveryEffect, DeliveryEvent, RowEvent,
    };
    let Some(DeliveryEffect::PersistRow {
        key,
        event: RowEvent::Failed { reason, .. },
    }) = delivery_machine::step(
        machine,
        DeliveryEvent::AttemptResult(AttemptResult::Failed(reason.to_owned())),
    )
    .pop()
    else {
        unreachable!("closed refusal must persist a row")
    };
    let session_id = session_id.to_owned();
    let settled = mj_core::runtime::spawn_blocking(move || {
        mj_controller::database::settle_mailbox_event_if_closed(&session_id, &key, &reason)
    })
    .await
    .context("closed mailbox settlement task failed")
    .and_then(|result| result);
    delivery_machine::step(
        machine,
        if matches!(settled, Ok(true)) {
            DeliveryEvent::RowCommitted
        } else {
            DeliveryEvent::RowCommitFailed
        },
    );
    settled
}

/// Submit one durable event through the existing session actor. Callers may
/// opt into unpark for deliberate parent-to-child messages; GitHub and the
/// public events API always pass `false`.
#[cfg(test)]
pub(crate) async fn deliver_mailbox_event(
    state: std::sync::Arc<dyn crate::server_runtime::api::ExportRuntime>,
    sessions: &SessionManagerControl,
    session_id: &str,
    event: mj_core::mailbox::MailboxEvent,
    unpark_parked: bool,
) -> Result<MailboxEventDelivery> {
    use mj_core::mailbox::delivery_machine::{self, DeliveryRow};
    let mut machine = delivery_machine::recover(
        session_id,
        &[DeliveryRow {
            key: event.key.clone(),
        }],
    );
    let attempt_id = mj_core::relay::new_command_id("mailbox-attempt")?;
    let delivery_machine::DeliveryEffect::PersistRow {
        event: delivery_machine::RowEvent::BeginAttempt { command_id, .. },
        ..
    } = delivery_machine::step(
        &mut machine,
        delivery_machine::DeliveryEvent::Sweep {
            attempt_id: attempt_id.clone(),
        },
    )
    .pop()
    .expect("test delivery must prepare")
    else {
        unreachable!("test delivery must prepare")
    };
    deliver_mailbox_event_with_machine(
        state,
        sessions,
        session_id,
        event,
        unpark_parked,
        &mut machine,
        (&command_id, &attempt_id),
    )
    .await
    .map(|result| match result {
        SweepDelivery::Delivery(delivery) => delivery,
        SweepDelivery::Closed(reason) => MailboxEventDelivery::Failed(reason),
    })
}

#[derive(Debug)]
enum SweepDelivery {
    Delivery(MailboxEventDelivery),
    Closed(String),
}

impl From<MailboxEventDelivery> for SweepDelivery {
    fn from(delivery: MailboxEventDelivery) -> Self {
        Self::Delivery(delivery)
    }
}

async fn deliver_mailbox_event_with_machine(
    state: std::sync::Arc<dyn crate::server_runtime::api::ExportRuntime>,
    sessions: &SessionManagerControl,
    session_id: &str,
    mut event: mj_core::mailbox::MailboxEvent,
    unpark_parked: bool,
    machine: &mut mj_core::mailbox::delivery_machine::RecipientDelivery,
    (command_id, attempt_id): (&str, &str),
) -> Result<SweepDelivery> {
    let moving = if matches!(
        event.body,
        mj_core::mailbox::MailboxEventBody::SessionMessage { .. }
            | mj_core::mailbox::MailboxEventBody::ParentMessage { .. }
    ) {
        let target_id = session_id.to_owned();
        mj_core::runtime::spawn_blocking(move || {
            Ok::<_, anyhow::Error>(
                mj_controller::database::load_move_operation(&target_id)?
                    .is_some_and(|operation| operation.is_active()),
            )
        })
        .await
        .context("move status check task failed")??
    } else {
        false
    };
    use mj_core::mailbox::delivery_machine::{self, DeliveryEffect, DeliveryEvent};
    // Classified after the Move lookup, in one owner read, so a park that
    // finished meanwhile is not mistaken for a running child.
    let Some((record, life)) = state.child_park_snapshot(session_id) else {
        return Ok(pending("the daemon has no record of the session").into());
    };
    let observation = DeliveryEvent::RecipientObserved {
        moving,
        parked: life.wants_wake(),
        unpark: unpark_parked,
    };
    let (record, wake) = match delivery_machine::step(machine, observation).as_slice() {
        [DeliveryEffect::HoldMoving] => return Ok(pending("the session is moving").into()),
        [DeliveryEffect::HoldParked] => return Ok(pending("the session is parked").into()),
        [DeliveryEffect::Unpark] => {
            let wake = std::sync::Arc::clone(&state)
                .unpark_subagent(session_id.to_owned())
                .await;
            let Some(record) = state.session_record(session_id) else {
                return Ok(pending("the daemon has no record of the session").into());
            };
            (record, wake)
        }
        [DeliveryEffect::Proceed] => (record, Ok(())),
        _ => unreachable!("recipient observation has one effect"),
    };
    let target_id = session_id.to_owned();
    let snapshot = mj_core::runtime::spawn_blocking(move || {
        mj_controller::database::actor_submission_check(&target_id, None)
    })
    .await
    .context("recipient disposition check task failed")??;
    let disposition = if snapshot.state.is_some() {
        mj_core::state::move_machine::recipient_disposition(
            snapshot.state,
            snapshot.close_kind,
            None,
            snapshot.archived,
            snapshot.is_subagent,
            snapshot.resume_with_parent,
        )
    } else {
        mj_core::state::move_machine::recipient_disposition(
            Some(record.state),
            None,
            None,
            record.archived,
            false,
            false,
        )
    };
    let effective_state = snapshot.state.unwrap_or(record.state);
    let detail = if matches!(
        effective_state,
        mj_core::state::SessionState::Error | mj_core::state::SessionState::StartupCleanup
    ) {
        let cause = record
            .last_error
            .clone()
            .unwrap_or_else(|| "Child startup failed".to_owned());
        if matches!(
            event.body,
            mj_core::mailbox::MailboxEventBody::ParentMessage { .. }
        ) {
            format!(
                "{cause}. {}",
                mj_core::subagent::FAILED_CHILD_CLOSE_GUIDANCE
            )
        } else {
            cause
        }
    } else {
        "recipient closed before delivery was confirmed".to_owned()
    };
    let readiness = delivery_machine::step(
        machine,
        DeliveryEvent::RecipientReady {
            state: effective_state,
            disposition,
            refuse_closed: unpark_parked
                || matches!(
                    event.body,
                    mj_core::mailbox::MailboxEventBody::ParentMessage { .. }
                        | mj_core::mailbox::MailboxEventBody::SessionMessage { .. }
                ),
            failure: detail,
        },
    );
    if let [DeliveryEffect::Refuse(reason)] = readiness.as_slice() {
        return Ok(SweepDelivery::Closed(reason.clone()));
    }
    wake?;
    match readiness.as_slice() {
        [DeliveryEffect::Hold(reason)] => {
            return Ok(MailboxEventDelivery::Pending(reason.clone()).into());
        }
        [DeliveryEffect::Proceed] => {}
        _ => unreachable!("recipient readiness has one effect"),
    }

    let Some(handle) = sessions.find_session(session_id.to_owned()).await? else {
        return Ok(pending("the session manager does not hold the session").into());
    };
    let view = handle.view();
    let protocol = published_worker_relay_protocol(&view);
    let protocol_error = match &event.body {
        mj_core::mailbox::MailboxEventBody::ParentMessage { .. } => {
            trusted_parent_message_protocol_error(protocol)
        }
        mj_core::mailbox::MailboxEventBody::SessionMessage { .. } => {
            session_message_protocol_error(protocol)
        }
        _ => None,
    };
    let quota_command = delivery_machine::quota_prompt_id(session_id, &event.key);
    let observed = DeliveryEvent::WorkerObserved {
        connected: view.connected,
        protocol,
        protocol_error: protocol_error.map(str::to_owned),
        quota: quota_command.is_some(),
    };
    match delivery_machine::step(machine, observed).as_slice() {
        [DeliveryEffect::Refuse(reason)] => {
            return Ok(MailboxEventDelivery::Failed(reason.clone()).into());
        }
        [DeliveryEffect::Hold(reason)] => {
            return Ok(MailboxEventDelivery::Pending(reason.clone()).into());
        }
        [DeliveryEffect::Proceed] => {}
        _ => unreachable!("worker observation has one effect"),
    }
    let (key, command, token) = (
        event.key.clone(),
        command_id.to_owned(),
        attempt_id.to_owned(),
    );
    let started = mj_core::runtime::spawn_blocking(move || {
        mj_controller::database::begin_mailbox_attempt(&key, &command, &token)
    })
    .await
    .context("mailbox attempt task failed")??;
    if !started {
        return Ok(MailboxEventDelivery::Discarded.into());
    }
    let [DeliveryEffect::Submit { .. }] =
        delivery_machine::step(machine, DeliveryEvent::AttemptRecorded).as_slice()
    else {
        unreachable!("recorded attempt must submit")
    };
    if let Some(command_id) = quota_command {
        let result = tokio::time::timeout(
            DELIVERY_TIMEOUT,
            handle.submit(
                command_id,
                mj_core::relay::RelayCommand::Prompt {
                    prompt: mj_core::continuation::prompt_blocks(),
                },
            ),
        )
        .await
        .context("quota continuation acknowledgement timed out")?;
        return match result {
            Ok(ordinal) => Ok(MailboxEventDelivery::Accepted(ordinal).into()),
            Err(error)
                if error
                    .downcast_ref::<mj_controller::session_manager::SubmitRefusalCode>()
                    .is_some_and(|code| {
                        code.0 == mj_core::relay::RelayErrorCode::InvalidRequest
                    }) =>
            {
                Ok(MailboxEventDelivery::Failed(
                    "The child's quota stop was superseded by newer work.".into(),
                )
                .into())
            }
            Err(error) => Err(error),
        };
    }
    prepare_review_or_report(&mut event, protocol.expect("worker protocol was checked"));
    match tokio::time::timeout(DELIVERY_TIMEOUT, handle.deliver_mailbox_event(event)).await {
        Ok(result) => result.map(Into::into),
        Err(_) => anyhow::bail!("mailbox command acknowledgement timed out"),
    }
}

fn pending(reason: &str) -> MailboxEventDelivery {
    MailboxEventDelivery::Pending(reason.to_owned())
}

fn prepare_review_or_report(event: &mut mj_core::mailbox::MailboxEvent, protocol: u32) {
    let render = match event.body {
        // Active workers can predate this daemon without a protocol change.
        // Render here so their final result includes this daemon's closeout;
        // keep the structured durable row and its retry identity unchanged.
        mj_core::mailbox::MailboxEventBody::ReviewVerdict { .. } => true,
        _ => protocol < event.body.minimum_relay_protocol(),
    };
    if render {
        event.body = mj_core::mailbox::MailboxEventBody::PlainText {
            text: mj_core::mailbox::render_mailbox_event(event),
        };
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    // Hard-won: #1740: publication bursts retried one unavailable worker hundreds of times.
    #[tokio::test(start_paused = true)]
    async fn publication_burst_paces_blocked_delivery_without_delaying_other_targets() {
        let notify = Notify::new();
        let stop = CancellationToken::new();
        let mut sweep = tokio::time::interval(WORKER_SWEEP);
        sweep.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        assert_eq!(next_wake(&notify, &mut sweep, &stop).await, Some(true));
        tokio::time::advance(Duration::from_millis(100)).await;
        notify.notify_one();
        assert_eq!(next_wake(&notify, &mut sweep, &stop).await, Some(false));
        let retry = Retry {
            event_key: "event".into(),
        };
        let mut attempts = 1; // First delivery fails.
        for _ in 0..100 {
            tokio::time::advance(Duration::from_millis(40)).await;
            notify.notify_one();
            let tick = next_wake(&notify, &mut sweep, &stop).await.unwrap();
            if retry.ready(true, tick) {
                attempts += 1;
            }
            // A new event on another session has no retry entry and is ready.
            let healthy: Option<&Retry> = None;
            assert!(healthy.is_none_or(|r| r.ready(true, tick)));
        }
        assert_eq!(attempts, 1);
        tokio::time::advance(Duration::from_millis(900)).await;
        let tick = next_wake(&notify, &mut sweep, &stop).await.unwrap();
        assert!(tick && retry.ready(true, tick));
        attempts += 1; // Worker still unavailable.
        // An earlier malformed row cannot hide the blocked event.
        let keys = ["malformed", "event"];
        assert!(!retry.ready(keys.contains(&retry.event_key.as_str()), false));
        assert!(retry.ready(false, false));
        // Reconnection or a move release wakes delivery but does not bypass
        // the retry cadence. The next tick delivers the same event.
        notify.notify_one();
        let tick = next_wake(&notify, &mut sweep, &stop).await.unwrap();
        assert!(!tick && !retry.ready(true, tick));
        tokio::time::advance(WORKER_SWEEP).await;
        let tick = next_wake(&notify, &mut sweep, &stop).await.unwrap();
        assert!(tick && retry.ready(true, tick));
        attempts += 1;
        assert_eq!(attempts, 3);
    }

    // Hard-won: f499e3945: every streamed view reran global mailbox reconciliation.
    #[tokio::test(start_paused = true)]
    async fn delivery_wakes_do_not_run_or_postpone_periodic_reconciliation() {
        let notify = Notify::new();
        let stop = CancellationToken::new();
        let mut sweep = tokio::time::interval(WORKER_SWEEP);
        sweep.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        assert_eq!(next_wake(&notify, &mut sweep, &stop).await, Some(true));

        for _ in 0..100 {
            tokio::time::advance(Duration::from_millis(40)).await;
            notify.notify_one();
            assert_eq!(next_wake(&notify, &mut sweep, &stop).await, Some(false));
        }
        // A delivery at the deadline must neither reset nor starve maintenance.
        tokio::time::advance(Duration::from_secs(1)).await;
        notify.notify_one();
        let first = next_wake(&notify, &mut sweep, &stop).await;
        let second = next_wake(&notify, &mut sweep, &stop).await;
        assert!(matches!(
            (first, second),
            (Some(true), Some(false)) | (Some(false), Some(true))
        ));

        // Slow maintenance coalesces missed sweeps instead of replaying them.
        tokio::time::advance(WORKER_SWEEP * 4).await;
        assert_eq!(next_wake(&notify, &mut sweep, &stop).await, Some(true));
        notify.notify_one();
        assert_eq!(next_wake(&notify, &mut sweep, &stop).await, Some(false));
        stop.cancel();
        assert_eq!(next_wake(&notify, &mut sweep, &stop).await, None);
    }

    // Hard-won: fdc559be0: older workers rendered final verdicts without the daemon's closeout.
    #[test]
    fn review_verdict_reaches_existing_workers_with_the_daemon_closeout() {
        let event = mj_core::mailbox::MailboxEvent {
            key: "review-1".into(),
            source: "review".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::ReviewVerdict {
                review_id: "review-1".into(),
                repository: "/repo".into(),
                base_commit: "aaaaaaa1".into(),
                head_commit: "bbbbbbb2".into(),
                tree: "ccccccc3".into(),
                verdict: mj_core::review::verdict::ReviewVerdict::Clean,
            },
        };
        for protocol in [33, 42, 43, mj_core::relay::RELAY_PROTOCOL_VERSION] {
            let mut delivered = event.clone();
            super::prepare_review_or_report(&mut delivered, protocol);
            let wire = serde_json::to_value(&delivered).unwrap();
            assert_eq!(wire["body"]["type"], "plain_text");
            assert_eq!(
                wire["body"]["text"],
                "Review clean for commits aaaaaaa..bbbbbbb in /repo. Tree ccccccc is recorded as reviewed.\nReview finished; this is the final result. No reviewers are still running."
            );
            assert_eq!(
                serde_json::from_value::<mj_core::mailbox::MailboxEvent>(wire).unwrap(),
                delivered
            );
        }
    }
    #[test]
    fn interested_lifecycle_downgrades_only_for_protocol_64_workers() {
        let event = mj_core::mailbox::MailboxEvent {
            key: "github:acme/repo#1:merged:session-1".into(),
            source: "github".into(),
            wake: false,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::GithubPullRequestLifecycle {
                change: mj_core::mailbox::MailboxPullRequestChange::Merged,
                number: 1,
                title: "A feature".into(),
                actor: "alice".into(),
                recipient: mj_core::mailbox::LifecycleRecipient::Interested,
                repo: Some("acme/repo".into()),
            },
        };
        let mut old_worker = event.clone();
        super::prepare_review_or_report(&mut old_worker, 64);
        let mj_core::mailbox::MailboxEventBody::PlainText { text } = old_worker.body else {
            panic!("protocol 64 worker should receive a rendered plain-text event");
        };
        assert_eq!(text, "PR acme/repo#1 \"A feature\" was merged by alice.");

        let mut current_worker = event.clone();
        super::prepare_review_or_report(&mut current_worker, 65);
        assert_eq!(current_worker, event);
    }

    // Hard-won: 60adf13fe: a worker before protocol 54 headed a report about a failed message to a running child "finished".
    #[test]
    fn a_child_report_that_is_not_a_finish_reaches_older_workers_as_text() {
        let report: mj_core::mailbox::SubagentFinishedReport =
            serde_json::from_value(serde_json::json!({
                "child_session_id": "child-1",
                "task_name": "Run suites",
                "state": "running",
                "finished": false,
                "message_deliveries": [{
                    "request_id": "message-1",
                    "status": "failed",
                    "error": "child was not ready for queued message within 30 minutes"
                }],
                "output": null,
                "report_dir": null
            }))
            .unwrap();
        let event = mj_core::mailbox::MailboxEvent {
            key: "report-1".into(),
            source: "mjolnir".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::SubagentFinished {
                report: Box::new(report),
            },
        };
        for protocol in [53, 54] {
            let mut delivered = event.clone();
            super::prepare_review_or_report(&mut delivered, protocol);
            let wire = serde_json::to_value(&delivered).unwrap();
            if protocol < 54 {
                assert_eq!(wire["body"]["type"], "plain_text");
                let text = wire["body"]["text"].as_str().unwrap();
                assert!(text.contains("was not delivered"), "{text}");
                assert!(!text.contains("finished"), "{text}");
            } else {
                assert_eq!(delivered, event);
            }
        }
    }

    #[test]
    fn a_github_query_match_reaches_older_workers_as_escaped_text() {
        let event = mj_core::mailbox::MailboxEvent {
            key: "github-query:1:acme/widgets#7:2026-12-07T10:00:00Z:session".into(),
            source: "github".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::GithubQueryMatch {
                subscription_id: "ghq-1".into(),
                query: "repo:acme/widgets is:issue label:bug".into(),
                item_kind: mj_core::github_item::GithubItemKind::Issue,
                number: 7,
                title: "Crash in <widget>".into(),
                author: "alice".into(),
                body: "It crashes.".into(),
                change: mj_core::mailbox::GithubQueryChange::New,
                repo: None,
            },
        };
        let current = mj_core::relay::RELAY_GITHUB_QUERY_MATCH_PROTOCOL;
        for protocol in [current - 1, current] {
            let mut delivered = event.clone();
            super::prepare_review_or_report(&mut delivered, protocol);
            if protocol < current {
                let wire = serde_json::to_value(&delivered).unwrap();
                assert_eq!(wire["body"]["type"], "plain_text");
                let text = wire["body"]["text"].as_str().unwrap();
                assert!(
                    text.contains(
                        "New issue #7 matches your GitHub query ghq-1: \"Crash in ‹widget›\""
                    ) && text.contains("Opened by alice.")
                        && text.contains("gh_unsubscribe(\"ghq-1\")"),
                    "{text}"
                );
            } else {
                assert_eq!(delivered, event);
            }
        }
    }

    #[test]
    fn a_report_with_observed_facts_reaches_older_workers_as_text_with_the_same_facts() {
        let mut report: mj_core::mailbox::SubagentFinishedReport =
            serde_json::from_value(serde_json::json!({
                "child_session_id": "child-1",
                "task_name": "Run suites",
                "state": "completed",
                "finished": true,
                "output": "Done.",
                "report_dir": null
            }))
            .unwrap();
        report.facts = Some(mj_core::work_facts::WorkFacts {
            observed_at_ms: 1,
            processes: mj_core::work_facts::Observed::Known(mj_core::work_facts::ProcessFacts {
                unattributed: 0,
                running: 1,
                shown: vec![mj_core::work_facts::RunningProcess {
                    pid: 41301,
                    elapsed_secs: 250,
                    command: "sleep 600".into(),
                    detached: true,
                }],
                omitted: 0,
                identities: vec![mj_core::work_facts::ProcessIdentity {
                    pid: 41301,
                    start: "boot:1".into(),
                }],
            }),
            worktree: mj_core::work_facts::Observed::unavailable("not a Git repository"),
        });
        let event = mj_core::mailbox::MailboxEvent {
            key: "report-1".into(),
            source: "mjolnir".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::SubagentFinished {
                report: Box::new(report),
            },
        };
        let current = mj_core::relay::RELAY_FINISH_FACTS_PROTOCOL;
        for protocol in [current - 1, current] {
            let mut delivered = event.clone();
            super::prepare_review_or_report(&mut delivered, protocol);
            let wire = serde_json::to_value(&delivered).unwrap();
            if protocol < current {
                // An older worker cannot read `facts`, so it receives what the
                // daemon rendered, observed lines included.
                assert_eq!(wire["body"]["type"], "plain_text");
                let text = wire["body"]["text"].as_str().unwrap();
                assert!(
                    text.contains("pid 41301, up 4m10s, detached from the harness: sleep 600"),
                    "{text}"
                );
                assert!(
                    text.contains("Working tree: unavailable (not a Git repository)"),
                    "{text}"
                );
            } else {
                assert_eq!(delivered, event);
            }
        }
    }
}
