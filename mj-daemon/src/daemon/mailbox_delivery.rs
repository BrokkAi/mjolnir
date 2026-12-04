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
            tracing::warn!(parent_session_id = %parent, error = %format!("{error:#}"),
                "parent report reconciliation failed; the next mailbox sweep will retry");
        }
    }
    Ok(())
}

// A failed head event is retried on the existing worker sweep cadence. A
// relevant target transition can make it deliverable sooner than that sweep.
#[derive(Clone, Debug, PartialEq, Eq)]
struct DeliveryTarget {
    state: Option<mj_core::state::SessionState>,
    connection: Option<(bool, u64, Option<u32>)>,
}

struct Retry {
    event_key: String,
    target: DeliveryTarget,
}

impl Retry {
    fn ready(&self, blocked_present: bool, target: &DeliveryTarget, sweep: bool) -> bool {
        !blocked_present || self.target != *target || sweep
    }
}

async fn delivery_target(
    state: &RuntimeState,
    sessions: &SessionManagerControl,
    id: &str,
) -> Result<DeliveryTarget> {
    let state = state.session_record(id).map(|record| record.state);
    let connection = sessions.find_session(id.to_owned()).await?.map(|handle| {
        let view = handle.view();
        (
            view.connected,
            view.connection_generation,
            published_worker_relay_protocol(&view),
        )
    });
    Ok(DeliveryTarget { state, connection })
}

async fn process_pending(
    state: std::sync::Arc<RuntimeState>,
    sessions: SessionManagerControl,
    stop: CancellationToken,
    retries: &mut HashMap<String, Retry>,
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
            let target = delivery_target(&state, &sessions, &session_id).await?;
            if retries.get(&session_id).is_some_and(|retry| {
                !retry.ready(
                    events
                        .iter()
                        .any(|event| event.event_key == retry.event_key),
                    &target,
                    sweep,
                )
            }) {
                continue;
            }
            let state = state.clone();
            let sessions = sessions.clone();
            let stop = stop.clone();
            active.spawn(async move {
                let pending =
                    deliver_session_events(state, sessions, stop, session_id.clone(), events).await;
                (session_id, target, pending)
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
                    Ok((session_id, target, pending)) => {
                        if let Some(event_key) = pending {
                            retries.insert(session_id, Retry { event_key, target });
                        } else {
                            retries.remove(&session_id);
                        }
                    }
                    Err(error) => tracing::warn!(%error, "mailbox delivery task panicked"),
                }
            }
        }
    }
    Ok(())
}

pub(crate) async fn deliver_session_events(
    state: std::sync::Arc<dyn crate::server_runtime::api::ExportRuntime>,
    sessions: SessionManagerControl,
    stop: CancellationToken,
    session_id: String,
    events: Vec<mj_controller::database::MailboxOutboxEntry>,
) -> Option<String> {
    for entry in events {
        if stop.is_cancelled() {
            return None;
        }
        let event = match serde_json::from_str::<mj_core::mailbox::MailboxEvent>(&entry.event_json)
        {
            Ok(event) => event,
            Err(error) => {
                tracing::error!(%session_id, event_key = %entry.event_key, %error, "mailbox outbox row contains an invalid event");
                continue;
            }
        };
        let command_id = quota_prompt_id(&session_id, &entry.event_key)
            .unwrap_or_else(|| mailbox_command_id(&entry.event_key));
        let created_at_ms = event.created_at_ms;
        match deliver_mailbox_event(state.clone(), &sessions, &session_id, event, entry.unpark)
            .await
        {
            Ok(MailboxEventDelivery::Accepted(ordinal)) => {
                let key = entry.event_key.clone();
                let mark_id = command_id.clone();
                match mj_core::runtime::spawn_blocking(move || {
                    mj_controller::database::mark_mailbox_event_accepted(&key, &mark_id, ordinal)
                })
                .await
                {
                    Ok(Ok(())) => {
                        note_settled(&session_id, &entry.event_key, created_at_ms, "accepted");
                    }
                    Ok(Err(error)) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "mailbox command was accepted but its outbox acknowledgement was not recorded; it will retry with the same command id");
                        return Some(entry.event_key);
                    }
                    Err(error) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "mailbox acknowledgement task failed; it will retry with the same command id");
                        return Some(entry.event_key);
                    }
                }
            }
            Ok(MailboxEventDelivery::Pending(reason)) => {
                note_waiting(&session_id, &entry.event_key, created_at_ms, &reason, None);
                return Some(entry.event_key);
            }
            Ok(MailboxEventDelivery::Discarded) => {
                tracing::debug!(%session_id, event_key = %entry.event_key, "mailbox event was discarded by /clear");
                note_settled(&session_id, &entry.event_key, created_at_ms, "discarded");
            }
            Ok(MailboxEventDelivery::Failed(reason)) => {
                let key = entry.event_key.clone();
                let persisted_reason = reason.clone();
                match mj_core::runtime::spawn_blocking(move || {
                    mj_controller::database::mark_mailbox_event_failed(&key, &persisted_reason)
                })
                .await
                {
                    Ok(Ok(())) => {
                        tracing::warn!(
                            %session_id,
                            event_key = %entry.event_key,
                            %reason,
                            "mailbox event cannot be delivered to this worker and was marked failed"
                        );
                        note_settled(&session_id, &entry.event_key, created_at_ms, "failed");
                    }
                    Ok(Err(error)) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "failed to persist mailbox delivery failure; event remains pending");
                        return Some(entry.event_key);
                    }
                    Err(error) => {
                        tracing::warn!(%session_id, event_key = %entry.event_key, %error, "mailbox failure persistence task failed; event remains pending");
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
                return Some(entry.event_key);
            }
        }
    }
    None
}

fn quota_prompt_id(session: &str, key: &str) -> Option<String> {
    let ordinal = key
        .strip_prefix(&format!("quota-retry-{session}-"))?
        .parse::<u64>()
        .ok()?;
    Some(mj_core::continuation::GeneratedPrompt::QuotaRetry.command_id(ordinal))
}

/// Submit one durable event through the existing session actor. Callers may
/// opt into unpark for deliberate parent-to-child messages; GitHub and the
/// public events API always pass `false`.
pub(crate) async fn deliver_mailbox_event(
    state: std::sync::Arc<dyn crate::server_runtime::api::ExportRuntime>,
    sessions: &SessionManagerControl,
    session_id: &str,
    mut event: mj_core::mailbox::MailboxEvent,
    unpark_parked: bool,
) -> Result<MailboxEventDelivery> {
    let Some(record) = state.session_record(session_id) else {
        return Ok(pending("the daemon has no record of the session"));
    };
    if matches!(
        event.body,
        mj_core::mailbox::MailboxEventBody::SessionMessage { .. }
            | mj_core::mailbox::MailboxEventBody::ParentMessage { .. }
    ) {
        let target_id = session_id.to_owned();
        let moving = mj_core::runtime::spawn_blocking(move || {
            Ok::<_, anyhow::Error>(
                mj_controller::database::load_move_operation(&target_id)?
                    .is_some_and(|operation| operation.is_active()),
            )
        })
        .await
        .context("move status check task failed")??;
        if moving {
            return Ok(pending("the session is moving"));
        }
    }
    let (record, wake) = if record.state == mj_core::state::SessionState::Parked {
        if !unpark_parked {
            return Ok(pending("the session is parked"));
        }
        let wake = std::sync::Arc::clone(&state)
            .unpark_subagent(session_id.to_owned())
            .await;
        let Some(record) = state.session_record(session_id) else {
            return Ok(pending("the daemon has no record of the session"));
        };
        (record, wake)
    } else {
        (record, Ok(()))
    };
    if unpark_parked && record.state == mj_core::state::SessionState::Error {
        let cause = record
            .last_error
            .unwrap_or_else(|| "Child startup failed".to_owned());
        let detail = if matches!(
            event.body,
            mj_core::mailbox::MailboxEventBody::ParentMessage { .. }
        ) {
            format!(
                "{cause}. {}",
                mj_core::subagent::FAILED_CHILD_CLOSE_GUIDANCE
            )
        } else {
            cause
        };
        return Ok(MailboxEventDelivery::Failed(detail));
    }
    wake?;
    if !record.state.has_live_worker() {
        return Ok(MailboxEventDelivery::Pending(format!(
            "the session has no live worker (state {:?})",
            record.state
        )));
    }

    let Some(handle) = sessions.find_session(session_id.to_owned()).await? else {
        return Ok(pending("the session manager does not hold the session"));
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
    if let Some(reason) = protocol_error {
        return Ok(MailboxEventDelivery::Failed(reason.to_owned()));
    }
    if !view.connected {
        return Ok(pending("the worker is not connected"));
    }
    if let Some(command_id) = quota_prompt_id(session_id, &event.key) {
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
            Ok(ordinal) => Ok(MailboxEventDelivery::Accepted(ordinal)),
            Err(error)
                if error
                    .downcast_ref::<mj_controller::session_manager::SubmitRefusalCode>()
                    .is_some_and(|code| {
                        code.0 == mj_core::relay::RelayErrorCode::InvalidRequest
                    }) =>
            {
                Ok(MailboxEventDelivery::Failed(
                    "The child's quota stop was superseded by newer work.".into(),
                ))
            }
            Err(error) => Err(error),
        };
    }
    match protocol {
        None => return Ok(pending("the worker has not published its relay protocol")),
        Some(version) if version < mj_core::relay::RELAY_LEGACY_MAILBOX_PROTOCOL => {
            return Ok(MailboxEventDelivery::Pending(format!(
                "worker relay protocol {version} cannot receive mailbox events"
            )));
        }
        Some(_) => {}
    }
    prepare_review_or_report(&mut event, protocol.expect("worker protocol was checked"));
    match tokio::time::timeout(DELIVERY_TIMEOUT, handle.deliver_mailbox_event(event)).await {
        Ok(result) => result,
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
    async fn publication_burst_paces_failed_delivery_and_reconnect_retries_immediately() {
        let notify = Notify::new();
        let stop = CancellationToken::new();
        let mut sweep = tokio::time::interval(WORKER_SWEEP);
        sweep.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Delay);
        assert_eq!(next_wake(&notify, &mut sweep, &stop).await, Some(true));
        let target = DeliveryTarget {
            state: Some(mj_core::state::SessionState::Running),
            connection: Some((true, 1, Some(65))),
        };
        // A newly enqueued event fails just after the first periodic sweep.
        tokio::time::advance(Duration::from_millis(100)).await;
        notify.notify_one();
        assert_eq!(next_wake(&notify, &mut sweep, &stop).await, Some(false));
        let retry = Retry {
            event_key: "event".into(),
            target: target.clone(),
        };
        let mut attempts = 1;
        for _ in 0..100 {
            tokio::time::advance(Duration::from_millis(40)).await;
            notify.notify_one();
            let tick = next_wake(&notify, &mut sweep, &stop).await.unwrap();
            if retry.ready(true, &target, tick) {
                attempts += 1;
            }
        }
        assert_eq!(attempts, 1);
        // The next periodic tick retries, even though five seconds have not
        // elapsed since the failure; notifications never move that tick.
        tokio::time::advance(Duration::from_millis(900)).await;
        let tick = next_wake(&notify, &mut sweep, &stop).await.unwrap();
        assert!(tick);
        assert!(retry.ready(true, &target, tick));
        // An earlier malformed row does not hide the blocked event from the
        // membership check and therefore cannot accelerate its retry.
        let keys = ["malformed", "event"];
        assert!(!retry.ready(keys.contains(&retry.event_key.as_str()), &target, false));
        assert!(retry.ready(false, &target, false));
        let reconnected = DeliveryTarget {
            connection: Some((true, 2, Some(65))),
            ..target.clone()
        };
        notify.notify_one();
        let tick = next_wake(&notify, &mut sweep, &stop).await.unwrap();
        assert!(!tick);
        assert!(retry.ready(true, &reconnected, tick));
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
