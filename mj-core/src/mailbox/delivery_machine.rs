//! Pure decisions for durable mailbox delivery.

/// The columns which determine whether an outbox row can change disposition.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct OutboxRow {
    pub accepted: bool,
    pub failure: Option<String>,
    pub accepted_command_id: Option<String>,
    pub accepted_ordinal: Option<u64>,
    pub attempt_id: Option<String>,
    pub attempt_command_id: Option<String>,
    pub uncertain_reason: Option<String>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum RowEvent {
    Accepted {
        command_id: String,
        ordinal: u64,
        attempt_id: String,
    },
    BeginAttempt {
        attempt_id: String,
        command_id: String,
    },
    Failed {
        reason: String,
        attempt_id: Option<String>,
    },
    StartupCleanup {
        reason: String,
        parent_message: bool,
    },
    Restore {
        cut_ordinal: u64,
        retained: bool,
        discarded: bool,
    },
    Clear {
        carrier_present: bool,
        explicitly_acknowledged: bool,
    },
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum RowDecision {
    Unchanged,
    Accepted {
        command_id: String,
        ordinal: u64,
    },
    Failed {
        reason: String,
    },
    Discarded,
    Reoffer,
    BeginAttempt {
        attempt_id: String,
        command_id: String,
    },
    Uncertain {
        reason: String,
    },
}

pub const CLEARED_REASON: &str = "Discarded by /clear";

/// Both the projection and outbox preserve mail already consumed by a worker.
pub fn clear_discards(carrier_present: bool, explicitly_acknowledged: bool) -> bool {
    !carrier_present && !explicitly_acknowledged
}

pub fn settled_uncertainty(accepted: bool, reason: Option<&str>) -> Option<&str> {
    accepted.then_some(reason).flatten()
}

pub fn advance_clear_frontier(current: Option<u64>, ordinal: u64) -> bool {
    current.is_none_or(|current| current < ordinal)
}

pub fn same_identity(
    target: &str,
    original: &super::MailboxEvent,
    stored_wake: bool,
    requested_target: &str,
    requested: &super::MailboxEvent,
    requested_wake: bool,
) -> bool {
    target == requested_target
        && original.key == requested.key
        && original.body == requested.body
        && original.wake == requested.wake
        && stored_wake == requested_wake
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Admission {
    Allowed,
    Destroyed,
    Stopped,
    Unavailable,
}

pub fn admit(
    state: crate::state::SessionState,
    own_child: bool,
    managed_child: bool,
    moving: bool,
) -> Admission {
    use crate::state::SessionState;
    if state == SessionState::DestroyedWithDataLoss {
        Admission::Destroyed
    } else if own_child {
        Admission::Allowed
    } else if state == SessionState::Stopped && !moving {
        Admission::Stopped
    } else if matches!(
        state,
        SessionState::Destroying
            | SessionState::StartupCleanup
            | SessionState::Lost
            | SessionState::Error
    ) || (state == SessionState::Closing && !moving)
        || (state == SessionState::Parked && !managed_child)
    {
        Admission::Unavailable
    } else {
        Admission::Allowed
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DeliveryRow {
    pub key: String,
}

/// Volatile per-recipient work. The store remains the owner of row disposition.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct RecipientDelivery {
    session: String,
    pending: std::collections::VecDeque<DeliveryRow>,
    phase: DeliveryPhase,
    blocked: Option<String>,
    attempt_id: Option<String>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum DeliveryPhase {
    Ready,
    Preparing,
    Offered,
    Persisting,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum AttemptResult {
    Accepted(u64),
    Failed(String),
    Discarded,
    Retry,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum DeliveryEvent {
    Sweep {
        attempt_id: String,
    },
    AttemptRecorded,
    AttemptRecordFailed,
    AttemptSkipped,
    Refresh(Vec<DeliveryRow>),
    Pace {
        sweep: bool,
    },
    RecipientObserved {
        moving: bool,
        parked: bool,
        unpark: bool,
    },
    WorkerObserved {
        connected: bool,
        protocol: Option<u32>,
        protocol_error: Option<String>,
        quota: bool,
    },
    RecipientReady {
        state: crate::state::SessionState,
        unpark: bool,
        failure: String,
    },
    AttemptResult(AttemptResult),
    RowCommitted,
    RowCommitFailed,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum DeliveryEffect {
    Submit { key: String, command_id: String },
    PersistRow { key: String, event: RowEvent },
    Wait { key: String },
    HoldMoving,
    HoldParked,
    Unpark,
    Proceed,
    Ready,
    Deferred,
    Hold(String),
    Refuse(String),
}

pub fn recover(session: &str, rows: &[DeliveryRow]) -> RecipientDelivery {
    RecipientDelivery {
        session: session.to_owned(),
        pending: rows.iter().cloned().collect(),
        phase: DeliveryPhase::Ready,
        blocked: None,
        attempt_id: None,
    }
}

pub fn quota_prompt_id(session: &str, key: &str) -> Option<String> {
    key.strip_prefix(&format!("quota-retry-{session}-"))
        .and_then(|ordinal| ordinal.parse::<u64>().ok())
        .map(|ordinal| crate::continuation::GeneratedPrompt::QuotaRetry.command_id(ordinal))
}

fn command_id(session: &str, key: &str) -> String {
    quota_prompt_id(session, key).unwrap_or_else(|| super::mailbox_command_id(key))
}

pub fn step(state: &mut RecipientDelivery, event: DeliveryEvent) -> Vec<DeliveryEffect> {
    if let DeliveryEvent::Refresh(rows) = event {
        debug_assert_eq!(state.phase, DeliveryPhase::Ready);
        state.pending = rows.into_iter().collect();
        return Vec::new();
    }
    if let DeliveryEvent::Pace { sweep } = event {
        let blocked_present = state
            .blocked
            .as_ref()
            .is_some_and(|key| state.pending.iter().any(|row| &row.key == key));
        return vec![if retry_ready(blocked_present, sweep) {
            DeliveryEffect::Ready
        } else {
            DeliveryEffect::Deferred
        }];
    }
    let Some(row) = state.pending.front() else {
        return Vec::new();
    };
    let key = row.key.clone();
    match event {
        DeliveryEvent::RecipientReady {
            state: crate::state::SessionState::Error,
            unpark: true,
            failure,
        } => vec![DeliveryEffect::Refuse(failure)],
        DeliveryEvent::RecipientReady { state, .. } if !state.has_live_worker() => {
            vec![DeliveryEffect::Hold(format!(
                "the session has no live worker (state {state:?})"
            ))]
        }
        DeliveryEvent::RecipientReady { .. } => vec![DeliveryEffect::Proceed],
        DeliveryEvent::WorkerObserved {
            protocol_error: Some(reason),
            ..
        } => vec![DeliveryEffect::Refuse(reason)],
        DeliveryEvent::WorkerObserved {
            connected: false, ..
        } => vec![DeliveryEffect::Hold("the worker is not connected".into())],
        DeliveryEvent::WorkerObserved { quota: true, .. } => vec![DeliveryEffect::Proceed],
        DeliveryEvent::WorkerObserved { protocol: None, .. } => vec![DeliveryEffect::Hold(
            "the worker has not published its relay protocol".into(),
        )],
        DeliveryEvent::WorkerObserved {
            protocol: Some(version),
            ..
        } if version < crate::relay::RELAY_LEGACY_MAILBOX_PROTOCOL => vec![DeliveryEffect::Hold(
            format!("worker relay protocol {version} cannot receive mailbox events"),
        )],
        DeliveryEvent::WorkerObserved { .. } => vec![DeliveryEffect::Proceed],
        DeliveryEvent::RecipientObserved { moving: true, .. } => vec![DeliveryEffect::HoldMoving],
        DeliveryEvent::RecipientObserved {
            parked: true,
            unpark: false,
            ..
        } => vec![DeliveryEffect::HoldParked],
        DeliveryEvent::RecipientObserved {
            parked: true,
            unpark: true,
            ..
        } => vec![DeliveryEffect::Unpark],
        DeliveryEvent::RecipientObserved { .. } => vec![DeliveryEffect::Proceed],
        DeliveryEvent::Sweep { attempt_id } if state.phase == DeliveryPhase::Ready => {
            state.phase = DeliveryPhase::Preparing;
            state.attempt_id = Some(attempt_id.clone());
            vec![DeliveryEffect::PersistRow {
                key: key.clone(),
                event: RowEvent::BeginAttempt {
                    attempt_id,
                    command_id: command_id(&state.session, &key),
                },
            }]
        }
        DeliveryEvent::AttemptRecorded if state.phase == DeliveryPhase::Preparing => {
            state.phase = DeliveryPhase::Offered;
            vec![DeliveryEffect::Submit {
                command_id: command_id(&state.session, &key),
                key,
            }]
        }
        DeliveryEvent::AttemptRecordFailed if state.phase == DeliveryPhase::Preparing => {
            state.phase = DeliveryPhase::Ready;
            state.blocked = Some(key.clone());
            state.attempt_id = None;
            vec![DeliveryEffect::Wait { key }]
        }
        DeliveryEvent::AttemptSkipped if state.phase == DeliveryPhase::Preparing => {
            state.phase = DeliveryPhase::Ready;
            state.attempt_id = None;
            state.pending.pop_front();
            Vec::new()
        }
        DeliveryEvent::AttemptResult(AttemptResult::Accepted(ordinal))
            if state.phase == DeliveryPhase::Offered =>
        {
            state.phase = DeliveryPhase::Persisting;
            vec![DeliveryEffect::PersistRow {
                event: RowEvent::Accepted {
                    command_id: command_id(&state.session, &key),
                    ordinal,
                    attempt_id: state
                        .attempt_id
                        .clone()
                        .expect("offered delivery has an attempt"),
                },
                key,
            }]
        }
        DeliveryEvent::AttemptResult(AttemptResult::Failed(reason))
            if matches!(
                state.phase,
                DeliveryPhase::Offered | DeliveryPhase::Preparing
            ) =>
        {
            let attempt_id = (state.phase == DeliveryPhase::Offered)
                .then(|| state.attempt_id.clone())
                .flatten();
            state.phase = DeliveryPhase::Persisting;
            vec![DeliveryEffect::PersistRow {
                key,
                event: RowEvent::Failed { reason, attempt_id },
            }]
        }
        DeliveryEvent::AttemptResult(AttemptResult::Discarded)
            if matches!(
                state.phase,
                DeliveryPhase::Offered | DeliveryPhase::Preparing
            ) =>
        {
            state.phase = DeliveryPhase::Ready;
            state.blocked = None;
            state.attempt_id = None;
            state.pending.pop_front();
            Vec::new()
        }
        DeliveryEvent::RowCommitted if state.phase == DeliveryPhase::Persisting => {
            state.phase = DeliveryPhase::Ready;
            state.blocked = None;
            state.attempt_id = None;
            state.pending.pop_front();
            Vec::new()
        }
        DeliveryEvent::RowCommitFailed if state.phase == DeliveryPhase::Persisting => {
            state.phase = DeliveryPhase::Ready;
            state.blocked = Some(key.clone());
            vec![DeliveryEffect::Wait { key }]
        }
        DeliveryEvent::AttemptResult(AttemptResult::Retry)
            if matches!(
                state.phase,
                DeliveryPhase::Offered | DeliveryPhase::Preparing
            ) =>
        {
            state.phase = DeliveryPhase::Ready;
            state.blocked = Some(key.clone());
            vec![DeliveryEffect::Wait { key }]
        }
        _ => Vec::new(),
    }
}

pub fn retry_ready(blocked_present: bool, sweep: bool) -> bool {
    !blocked_present || sweep
}

/// Decide against the row read under the store writer's transaction.
pub fn apply_row(row: &OutboxRow, event: RowEvent) -> RowDecision {
    match event {
        RowEvent::Accepted {
            command_id,
            ordinal,
            attempt_id,
        } if row.attempt_id.as_deref() == Some(attempt_id.as_str())
            && row.attempt_command_id.as_deref() == Some(command_id.as_str())
            && row.accepted_command_id.is_none()
            && row.accepted_ordinal.is_none()
            && (!row.accepted
                || row.uncertain_reason.is_some()
                || row.failure.as_deref().is_some_and(|f| f != CLEARED_REASON)) =>
        {
            RowDecision::Accepted {
                command_id,
                ordinal,
            }
        }
        RowEvent::BeginAttempt {
            attempt_id,
            command_id,
        } if !row.accepted && row.failure.is_none() => RowDecision::BeginAttempt {
            attempt_id,
            command_id,
        },
        RowEvent::Failed { reason, attempt_id }
            if attempt_id == row.attempt_id && !row.accepted && row.failure.is_none() =>
        {
            RowDecision::Failed { reason }
        }
        RowEvent::Failed {
            reason,
            attempt_id: None,
        } if row.attempt_id.is_some() && !row.accepted && row.failure.is_none() => {
            RowDecision::Uncertain { reason }
        }
        RowEvent::StartupCleanup {
            reason,
            parent_message: true,
        } if !row.accepted
            && row.failure.is_none()
            && row.accepted_command_id.is_none()
            && row.accepted_ordinal.is_none() =>
        {
            if row.attempt_id.is_some() {
                RowDecision::Uncertain { reason }
            } else {
                RowDecision::Failed { reason }
            }
        }
        RowEvent::Clear {
            carrier_present,
            explicitly_acknowledged,
        } if clear_discards(carrier_present, explicitly_acknowledged)
            && (!row.accepted || row.uncertain_reason.is_some()) =>
        {
            RowDecision::Discarded
        }
        RowEvent::Restore {
            cut_ordinal,
            retained: false,
            discarded: false,
        } if row.failure.is_none()
            && ((row.attempt_id.is_some()
                && (!row.accepted || row.uncertain_reason.is_some()))
                || (row.accepted
                    && row
                        .accepted_ordinal
                        .is_some_and(|ordinal| ordinal > cut_ordinal))) =>
        {
            RowDecision::Reoffer
        }
        _ => RowDecision::Unchanged,
    }
}

#[cfg(test)]
mod review_decision_model {
    use super::*;
    use stateright::{Checker, Model, Property};

    #[derive(Clone, Debug, Hash, PartialEq, Eq)]
    struct State {
        worker_answered: bool,
        worker_previously_accepted: bool,
        worker_retry_checked: bool,
        worker_acknowledged_duplicate: bool,
        carrier: bool,
        acknowledged: bool,
        refusal_done: bool,
        refusal_is_failed: bool,
        refusal_is_uncertain: bool,
        clear_done: bool,
        outbox_discarded: bool,
        projection_discarded: bool,
    }
    #[derive(Clone, Debug, PartialEq)]
    enum Action {
        RetryWorker,
        Refuse,
        Clear,
    }
    struct ModelCheck {
        refuse_as_uncertain: bool,
        discard_consumed: bool,
    }
    fn row(uncertain: bool) -> OutboxRow {
        OutboxRow {
            accepted: uncertain,
            failure: None,
            accepted_command_id: None,
            accepted_ordinal: None,
            attempt_id: Some("attempt".into()),
            attempt_command_id: Some("command".into()),
            uncertain_reason: uncertain.then(|| "unknown".into()),
        }
    }
    impl Model for ModelCheck {
        type State = State;
        type Action = Action;
        fn init_states(&self) -> Vec<State> {
            let mut states = Vec::new();
            for worker_answered in [false, true] {
                for worker_previously_accepted in [false, true] {
                    for carrier in [false, true] {
                        for acknowledged in [false, true] {
                            states.push(State {
                                worker_answered,
                                worker_previously_accepted,
                                worker_retry_checked: false,
                                worker_acknowledged_duplicate: false,
                                carrier,
                                acknowledged,
                                refusal_done: false,
                                refusal_is_failed: false,
                                refusal_is_uncertain: false,
                                clear_done: false,
                                outbox_discarded: false,
                                projection_discarded: false,
                            });
                        }
                    }
                }
            }
            states
        }
        fn actions(&self, s: &State, actions: &mut Vec<Action>) {
            if s.worker_answered && !s.worker_retry_checked {
                actions.push(Action::RetryWorker);
            }
            if !s.refusal_done
                && (!s.worker_answered
                    || (s.worker_retry_checked && !s.worker_acknowledged_duplicate))
            {
                actions.push(Action::Refuse);
            }
            if !s.clear_done {
                actions.push(Action::Clear);
            }
        }
        fn next_state(&self, state: &State, action: Action) -> Option<State> {
            let mut next = state.clone();
            match action {
                Action::RetryWorker => {
                    // Abstract worker admission: retained keys are acknowledged before validation.
                    next.worker_retry_checked = true;
                    next.worker_acknowledged_duplicate = state.worker_previously_accepted;
                }
                Action::Refuse => {
                    next.refusal_done = true;
                    let decision = apply_row(
                        &row(false),
                        RowEvent::Failed {
                            reason: "refused".into(),
                            attempt_id: state.worker_answered.then(|| "attempt".into()),
                        },
                    );
                    next.refusal_is_failed = matches!(decision, RowDecision::Failed { .. });
                    next.refusal_is_uncertain = matches!(decision, RowDecision::Uncertain { .. });
                    if self.refuse_as_uncertain && state.worker_answered {
                        next.refusal_is_failed = false;
                        next.refusal_is_uncertain = true;
                    }
                }
                Action::Clear => {
                    next.clear_done = true;
                    next.projection_discarded = clear_discards(state.carrier, state.acknowledged);
                    next.outbox_discarded = matches!(
                        apply_row(
                            &row(true),
                            RowEvent::Clear {
                                carrier_present: state.carrier && !self.discard_consumed,
                                explicitly_acknowledged: state.acknowledged
                                    && !self.discard_consumed,
                            }
                        ),
                        RowDecision::Discarded
                    );
                }
            }
            Some(next)
        }
        fn properties(&self) -> Vec<Property<Self>> {
            vec![
                Property::always("answered_refusal_is_definite", |_, s: &State| {
                    !s.refusal_done
                        || if s.worker_answered {
                            s.refusal_is_failed && !s.refusal_is_uncertain
                        } else {
                            s.refusal_is_uncertain && !s.refusal_is_failed
                        }
                }),
                Property::always(
                    "accepted_key_is_deduplicated_before_refusal",
                    |_, s: &State| {
                        !s.worker_retry_checked
                            || !s.worker_previously_accepted
                            || (s.worker_acknowledged_duplicate && !s.refusal_done)
                    },
                ),
                Property::always("consumed_mail_is_not_discarded", |_, s: &State| {
                    !s.clear_done
                        || (s.outbox_discarded == s.projection_discarded
                            && (!(s.carrier || s.acknowledged) || !s.outbox_discarded))
                }),
            ]
        }
    }
    #[test]
    fn review_properties() {
        let model = ModelCheck {
            refuse_as_uncertain: false,
            discard_consumed: false,
        };
        crate::model_check::assert_acyclic(&model);
        model.checker().spawn_bfs().join().assert_properties();
    }
    #[test]
    fn answered_refusal_uncertain_mutant_is_caught() {
        let checker = ModelCheck {
            refuse_as_uncertain: true,
            discard_consumed: false,
        }
        .checker()
        .spawn_bfs()
        .join();
        println!(
            "{:?}",
            checker.assert_any_discovery("answered_refusal_is_definite")
        );
    }
    #[test]
    fn discarded_consumed_mutant_is_caught() {
        let checker = ModelCheck {
            refuse_as_uncertain: false,
            discard_consumed: true,
        }
        .checker()
        .spawn_bfs()
        .join();
        println!(
            "{:?}",
            checker.assert_any_discovery("consumed_mail_is_not_discarded")
        );
    }
}

#[cfg(test)]
mod restore_order_probe {
    use super::*;
    use stateright::{Checker, Model, Property};

    #[derive(Clone, Debug, Hash, PartialEq, Eq)]
    struct State {
        restored: bool,
        receipt_written: bool,
        row_accepted: bool,
        attempt_present: bool,
    }
    #[derive(Clone, Debug, PartialEq)]
    enum Action {
        Restore,
        Receipt,
    }
    struct Probe {
        bypass_fence: bool,
    }
    impl Model for Probe {
        type State = State;
        type Action = Action;
        fn init_states(&self) -> Vec<State> {
            // Worker accepted the message after the cut, with receipt in flight.
            vec![State {
                restored: false,
                receipt_written: false,
                row_accepted: false,
                attempt_present: true,
            }]
        }
        fn actions(&self, s: &State, actions: &mut Vec<Action>) {
            if !s.restored {
                actions.push(Action::Restore);
            }
            if !s.receipt_written {
                actions.push(Action::Receipt);
            }
        }
        fn next_state(&self, s: &State, action: Action) -> Option<State> {
            let mut next = s.clone();
            let row = OutboxRow {
                accepted: s.row_accepted,
                failure: None,
                accepted_command_id: s.row_accepted.then(|| "command".to_owned()),
                accepted_ordinal: s.row_accepted.then_some(2),
                attempt_id: s.attempt_present.then(|| "old".into()),
                attempt_command_id: s.attempt_present.then(|| "command".into()),
                uncertain_reason: None,
            };
            match action {
                Action::Restore => {
                    next.restored = true;
                    if apply_row(
                        &row,
                        RowEvent::Restore {
                            cut_ordinal: 1,
                            retained: false,
                            discarded: false,
                        },
                    ) == RowDecision::Reoffer
                    {
                        next.row_accepted = false;
                        next.attempt_present = false;
                    }
                }
                Action::Receipt => {
                    next.receipt_written = true;
                    let mut row = row;
                    if self.bypass_fence && !s.attempt_present {
                        row.attempt_id = Some("old".into());
                        row.attempt_command_id = Some("command".into());
                    }
                    if matches!(
                        apply_row(
                            &row,
                            RowEvent::Accepted {
                                command_id: "command".into(),
                                ordinal: 2,
                                attempt_id: "old".into(),
                            }
                        ),
                        RowDecision::Accepted { .. }
                    ) {
                        next.row_accepted = true;
                        next.attempt_present = false;
                    }
                }
            }
            Some(next)
        }
        fn properties(&self) -> Vec<Property<Self>> {
            vec![Property::always(
                "restore_reoffers_mail_after_cut",
                |_: &Self, s: &State| !s.restored || !s.receipt_written || !s.row_accepted,
            )]
        }
    }
    #[test]
    fn restore_reoffer_fences_late_receipt() {
        Probe {
            bypass_fence: false,
        }
        .checker()
        .spawn_bfs()
        .join()
        .assert_properties();
    }
    #[test]
    fn unfenced_restore_receipt_mutant_is_caught() {
        let checker = Probe { bypass_fence: true }.checker().spawn_bfs().join();
        println!(
            "{:?}",
            checker.assert_any_discovery("restore_reoffers_mail_after_cut")
        );
    }

    #[derive(Clone, Debug, Hash, PartialEq, Eq)]
    struct SettledState {
        restored: bool,
        retained: bool,
        offered_again: bool,
    }
    struct SettledProbe;
    impl Model for SettledProbe {
        type State = SettledState;
        type Action = Action;
        fn init_states(&self) -> Vec<SettledState> {
            vec![false, true]
                .into_iter()
                .map(|retained| SettledState {
                    restored: false,
                    retained,
                    offered_again: false,
                })
                .collect()
        }
        fn actions(&self, state: &SettledState, actions: &mut Vec<Action>) {
            if !state.restored {
                actions.push(Action::Restore);
            }
        }
        fn next_state(&self, state: &SettledState, action: Action) -> Option<SettledState> {
            if !matches!(action, Action::Restore) {
                return None;
            }
            let row = OutboxRow {
                accepted: true,
                failure: None,
                accepted_command_id: Some("command".into()),
                accepted_ordinal: Some(2),
                attempt_id: None,
                attempt_command_id: None,
                uncertain_reason: None,
            };
            Some(SettledState {
                restored: true,
                retained: state.retained,
                offered_again: apply_row(
                    &row,
                    RowEvent::Restore {
                        cut_ordinal: 1,
                        retained: state.retained,
                        discarded: false,
                    },
                ) == RowDecision::Reoffer,
            })
        }
        fn properties(&self) -> Vec<Property<Self>> {
            vec![Property::always(
                "restore_reoffers_mail_after_cut",
                |_: &Self, s: &SettledState| !s.restored || s.offered_again != s.retained,
            )]
        }
    }
    #[test]
    fn restore_reoffers_only_receipts_absent_from_cut() {
        SettledProbe
            .checker()
            .spawn_bfs()
            .join()
            .assert_properties();
    }
}

#[cfg(test)]
mod sender_failure_probe {
    use super::*;
    use stateright::{Checker, Model, Property};

    #[derive(Clone, Debug, Hash, PartialEq, Eq)]
    struct State {
        cleanup: bool,
        failed: bool,
        sender_read: bool,
        told_failed: bool,
        uncertain: bool,
    }
    #[derive(Clone, Debug, PartialEq)]
    enum Action {
        Cleanup,
        SenderRead,
    }
    struct Probe {
        drop_attempt: bool,
    }
    impl Model for Probe {
        type State = State;
        type Action = Action;
        fn init_states(&self) -> Vec<State> {
            // The worker has accepted; the daemon has not committed its receipt.
            vec![State {
                cleanup: false,
                failed: false,
                sender_read: false,
                told_failed: false,
                uncertain: false,
            }]
        }
        fn actions(&self, s: &State, actions: &mut Vec<Action>) {
            if !s.cleanup {
                actions.push(Action::Cleanup);
            }
            if !s.sender_read {
                actions.push(Action::SenderRead);
            }
        }
        fn next_state(&self, s: &State, action: Action) -> Option<State> {
            let mut next = s.clone();
            match action {
                Action::Cleanup => {
                    next.cleanup = true;
                    let row = OutboxRow {
                        accepted: false,
                        failure: None,
                        accepted_command_id: None,
                        accepted_ordinal: None,
                        attempt_id: (!self.drop_attempt).then(|| "attempt".into()),
                        attempt_command_id: (!self.drop_attempt).then(|| "command".into()),
                        uncertain_reason: None,
                    };
                    let decision = apply_row(
                        &row,
                        RowEvent::StartupCleanup {
                            reason: "startup failed".into(),
                            parent_message: true,
                        },
                    );
                    next.failed = matches!(decision, RowDecision::Failed { .. });
                    next.uncertain = matches!(decision, RowDecision::Uncertain { .. });
                }
                Action::SenderRead => {
                    next.sender_read = true;
                    next.told_failed = s.failed;
                }
            }
            Some(next)
        }
        fn properties(&self) -> Vec<Property<Self>> {
            vec![
                Property::always(
                    "sender_never_told_failed_after_acceptance",
                    |_: &Self, s: &State| !s.told_failed,
                ),
                Property::sometimes("cleanup_reports_uncertain", |_: &Self, s: &State| {
                    s.uncertain
                }),
            ]
        }
    }
    #[test]
    fn sender_is_not_told_failed_after_acceptance() {
        Probe {
            drop_attempt: false,
        }
        .checker()
        .spawn_bfs()
        .join()
        .assert_properties();
    }
    #[test]
    fn cleanup_ignoring_attempt_mutant_is_caught() {
        let checker = Probe { drop_attempt: true }.checker().spawn_bfs().join();
        println!(
            "{:?}",
            checker.assert_any_discovery("sender_never_told_failed_after_acceptance")
        );
    }
}

#[cfg(test)]
mod attempt_race_model {
    use super::*;
    use stateright::{Checker, Model, Property};
    use std::hash::{Hash, Hasher};

    #[derive(Clone, Copy, Debug, PartialEq, Eq)]
    enum Phase {
        Idle,
        Prepared,
        Sent,
        Crashed,
        Uncertain,
        Settled,
    }
    #[derive(Clone, Debug, PartialEq, Eq)]
    struct State {
        machine: RecipientDelivery,
        row: OutboxRow,
        phase: Phase,
        first_started: bool,
        old_reply_pending: bool,
        old_reply_rejected: bool,
        old_reply_observed: bool,
        crash_available: bool,
        crashed_before_submit: bool,
        uncertainty_seen: bool,
        worker_accepted: bool,
        retry_deduplicated: bool,
    }
    // All IDs are the two canonical ranks `old` and `new`; there are no
    // timestamps or unbounded counters in this model.
    impl Hash for State {
        fn hash<H: Hasher>(&self, h: &mut H) {
            format!("{self:?}").hash(h);
        }
    }
    #[derive(Clone, Debug, PartialEq)]
    enum Action {
        Begin,
        Submit,
        Crash,
        Restart,
        Cleanup,
        Restore,
        OldReceipt,
        Receipt,
    }
    struct Race;
    impl Model for Race {
        type State = State;
        type Action = Action;
        fn init_states(&self) -> Vec<State> {
            let base = State {
                machine: recover(
                    "child",
                    &[DeliveryRow {
                        key: "message".into(),
                    }],
                ),
                row: OutboxRow {
                    accepted: false,
                    failure: None,
                    accepted_command_id: None,
                    accepted_ordinal: None,
                    attempt_id: None,
                    attempt_command_id: None,
                    uncertain_reason: None,
                },
                phase: Phase::Idle,
                first_started: false,
                old_reply_pending: false,
                old_reply_rejected: false,
                old_reply_observed: false,
                crash_available: true,
                crashed_before_submit: false,
                uncertainty_seen: false,
                worker_accepted: false,
                retry_deduplicated: false,
            };
            // A response to an earlier accepted delivery is still in flight.
            let mut retry = base.clone();
            retry.first_started = true;
            retry.old_reply_pending = true;
            retry.worker_accepted = true;
            retry.crash_available = false;
            retry.row.attempt_id = Some("old".into());
            retry.row.attempt_command_id = Some(command_id("child", "message"));
            vec![base, retry]
        }
        fn actions(&self, s: &State, out: &mut Vec<Action>) {
            match s.phase {
                Phase::Idle => out.push(Action::Begin),
                Phase::Prepared => {
                    out.push(Action::Submit);
                    if s.crash_available {
                        out.push(Action::Crash);
                    }
                }
                Phase::Sent => out.push(Action::Receipt),
                Phase::Crashed => out.extend([Action::Cleanup, Action::Restart]),
                Phase::Uncertain => out.push(Action::Restore),
                Phase::Settled => {}
            }
            if s.old_reply_pending
                && s.first_started
                && matches!(s.phase, Phase::Prepared | Phase::Sent | Phase::Settled)
            {
                out.push(Action::OldReceipt);
            }
        }
        fn next_state(&self, s: &State, action: Action) -> Option<State> {
            let mut n = s.clone();
            match action {
                Action::Begin => {
                    let id = if n.first_started { "new" } else { "old" };
                    let DeliveryEffect::PersistRow { event, .. } = step(
                        &mut n.machine,
                        DeliveryEvent::Sweep {
                            attempt_id: id.into(),
                        },
                    )
                    .pop()?
                    else {
                        return None;
                    };
                    let RowDecision::BeginAttempt {
                        attempt_id,
                        command_id,
                    } = apply_row(&n.row, event)
                    else {
                        return None;
                    };
                    n.row.attempt_id = Some(attempt_id);
                    n.row.attempt_command_id = Some(command_id);
                    n.first_started = true;
                    n.phase = Phase::Prepared;
                }
                Action::Submit => {
                    let [DeliveryEffect::Submit { .. }] =
                        step(&mut n.machine, DeliveryEvent::AttemptRecorded).as_slice()
                    else {
                        return None;
                    };
                    n.phase = Phase::Sent;
                    n.crash_available = false;
                    n.retry_deduplicated |= n.worker_accepted;
                    n.worker_accepted = true;
                }
                Action::Crash => {
                    n.crash_available = false;
                    n.crashed_before_submit = true;
                    n.machine = recover(
                        "child",
                        &[DeliveryRow {
                            key: "message".into(),
                        }],
                    );
                    n.phase = Phase::Crashed;
                }
                Action::Cleanup => {
                    let RowDecision::Uncertain { reason } = apply_row(
                        &n.row,
                        RowEvent::StartupCleanup {
                            reason: "startup failed".into(),
                            parent_message: true,
                        },
                    ) else {
                        return None;
                    };
                    n.row.accepted = true;
                    n.row.uncertain_reason = Some(reason);
                    n.uncertainty_seen = true;
                    n.phase = Phase::Uncertain;
                }
                Action::Restart => n.phase = Phase::Idle,
                Action::Restore => {
                    if apply_row(
                        &n.row,
                        RowEvent::Restore {
                            cut_ordinal: 0,
                            retained: false,
                            discarded: false,
                        },
                    ) != RowDecision::Reoffer
                    {
                        return None;
                    }
                    n.row.accepted = false;
                    n.row.attempt_id = None;
                    n.row.attempt_command_id = None;
                    n.row.uncertain_reason = None;
                    n.phase = Phase::Idle;
                }
                Action::OldReceipt => {
                    n.old_reply_pending = false;
                    n.old_reply_observed = true;
                    let event = RowEvent::Accepted {
                        command_id: command_id("child", "message"),
                        ordinal: 1,
                        attempt_id: "old".into(),
                    };
                    n.old_reply_rejected = apply_row(&n.row, event) == RowDecision::Unchanged;
                }
                Action::Receipt => {
                    let DeliveryEffect::PersistRow { event, .. } = step(
                        &mut n.machine,
                        DeliveryEvent::AttemptResult(AttemptResult::Accepted(1)),
                    )
                    .pop()?
                    else {
                        return None;
                    };
                    let RowDecision::Accepted {
                        command_id,
                        ordinal,
                    } = apply_row(&n.row, event)
                    else {
                        return None;
                    };
                    n.row.accepted = true;
                    n.row.accepted_command_id = Some(command_id);
                    n.row.accepted_ordinal = Some(ordinal);
                    n.row.attempt_id = None;
                    n.row.attempt_command_id = None;
                    step(&mut n.machine, DeliveryEvent::RowCommitted);
                    n.phase = Phase::Settled;
                }
            }
            Some(n)
        }
        fn properties(&self) -> Vec<Property<Self>> {
            vec![
                Property::always("terminal_mail_settled", |m: &Self, s: &State| {
                    !crate::model_check::is_terminal(m, s) || s.phase == Phase::Settled
                }),
                Property::always(
                    "old_receipt_cannot_accept_new_attempt",
                    |_: &Self, s: &State| !s.old_reply_observed || s.old_reply_rejected,
                ),
                Property::always(
                    "sender_never_sees_uncertain_while_delivering",
                    |_: &Self, s: &State| {
                        !matches!(
                            s.phase,
                            Phase::Idle | Phase::Prepared | Phase::Sent | Phase::Crashed
                        ) || settled_uncertainty(s.row.accepted, s.row.uncertain_reason.as_deref())
                            .is_none()
                    },
                ),
                Property::sometimes(
                    "crash_before_submit_uncertain_then_settled",
                    |_: &Self, s: &State| {
                        s.crashed_before_submit && s.uncertainty_seen && s.phase == Phase::Settled
                    },
                ),
                Property::sometimes(
                    "old_receipt_rejected_retry_settles",
                    |_: &Self, s: &State| {
                        s.old_reply_rejected && s.retry_deduplicated && s.phase == Phase::Settled
                    },
                ),
                Property::sometimes(
                    "crash_before_submit_retries_and_accepts",
                    |_: &Self, s: &State| {
                        s.crashed_before_submit && !s.uncertainty_seen && s.phase == Phase::Settled
                    },
                ),
            ]
        }
    }
    #[test]
    fn crash_before_submit_and_overlapping_retry_settle() {
        let model = Race;
        crate::model_check::assert_acyclic(&model);
        model.checker().spawn_bfs().join().assert_properties();
    }
}

#[cfg(test)]
mod model {
    use super::*;
    use stateright::{Checker, Model, Property};
    use std::hash::{Hash, Hasher};

    #[test]
    fn candidate_filters_never_exclude_a_row_transition() {
        for accepted in [false, true] {
            for failure in [
                None,
                Some(CLEARED_REASON.to_owned()),
                Some("failure".to_owned()),
            ] {
                for command in [None, Some("command".to_owned())] {
                    for ordinal in [None, Some(0), Some(1), Some(2)] {
                        for attempt in [false, true] {
                            for uncertain in [false, true] {
                                if uncertain && !attempt {
                                    continue;
                                }
                                let row = OutboxRow {
                                    accepted,
                                    failure: failure.clone(),
                                    accepted_command_id: command.clone(),
                                    accepted_ordinal: ordinal,
                                    attempt_id: attempt.then(|| "attempt".into()),
                                    attempt_command_id: attempt.then(|| "command".into()),
                                    uncertain_reason: uncertain.then(|| "uncertain".into()),
                                };
                                if accepted && !uncertain {
                                    assert_eq!(
                                        apply_row(
                                            &row,
                                            RowEvent::Clear {
                                                carrier_present: false,
                                                explicitly_acknowledged: false
                                            }
                                        ),
                                        RowDecision::Unchanged,
                                        "{row:?}"
                                    );
                                }
                                for parent in [false, true] {
                                    if accepted
                                        || failure.is_some()
                                        || command.is_some()
                                        || ordinal.is_some()
                                        || !parent
                                    {
                                        assert_eq!(
                                            apply_row(
                                                &row,
                                                RowEvent::StartupCleanup {
                                                    reason: "failure".into(),
                                                    parent_message: parent
                                                }
                                            ),
                                            RowDecision::Unchanged,
                                            "{row:?}, parent={parent}"
                                        );
                                    }
                                }
                                for retained in [false, true] {
                                    for discarded in [false, true] {
                                        if failure.is_some()
                                            || (!accepted && !attempt)
                                            || (accepted
                                                && !uncertain
                                                && ordinal.is_none_or(|value| value <= 1))
                                        {
                                            assert_eq!(
                                                apply_row(
                                                    &row,
                                                    RowEvent::Restore {
                                                        cut_ordinal: 1,
                                                        retained,
                                                        discarded
                                                    }
                                                ),
                                                RowDecision::Unchanged,
                                                "{row:?}, retained={retained}, discarded={discarded}"
                                            );
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
    }

    #[derive(Clone, Debug, PartialEq, Eq)]
    enum Phase {
        Idle,
        Sent,
        Answered,
        Persisting,
    }
    #[derive(Clone, Debug, PartialEq, Eq)]
    enum Life {
        Running,
        Parked { unpark: bool },
        Suspended,
        Destroyed,
    }
    #[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
    enum MovingEffect {
        Hold,
        Other,
        Empty,
    }

    #[derive(Clone, Debug, PartialEq, Eq)]
    struct State {
        machine: RecipientDelivery,
        row: OutboxRow,
        phase: Phase,
        worker_accepted: bool,
        receipt: bool,
        receipt_processed: bool,
        cleared: bool,
        discarded: bool,
        moving: bool,
        move_available: bool,
        moving_attempt_available: bool,
        moving_offer_held: bool,
        moving_effect: Option<MovingEffect>,
        cleanup_available: bool,
        clear_available: bool,
        crash_available: bool,
        loss_available: bool,
        first_attempt: Option<String>,
        id_changed: bool,
        sent_while_moving: bool,
        crashed_mid_attempt: bool,
        cleared_pending: bool,
        offered_after_clear: bool,
        identity_available: bool,
        identity_rebound: bool,
        admission_checked: bool,
        moving_refused: bool,
        newer_exists: bool,
        newer_discarded: bool,
        replay_available: bool,
        newer_settled: bool,
        pace_checked: bool,
        pace_bypassed: bool,
        retry_blocked: bool,
        worker_checked: bool,
        unavailable_submitted: bool,
        life: Life,
        life_available: bool,
        reply_lost: bool,
        pending_receipt: Option<RowEvent>,
        write_failure_available: bool,
        write_failed: bool,
        write_failure_bad: bool,
        reoffered_after_write_failure: bool,
    }
    // All ordinals are the single receipt ordinal. Only the first command ID
    // and whether a subsequent ID differs matter to the checked property.
    impl Hash for State {
        fn hash<H: Hasher>(&self, h: &mut H) {
            self.machine.session.hash(h);
            self.machine.pending.len().hash(h);
            for row in &self.machine.pending {
                row.key.hash(h);
            }
            std::mem::discriminant(&self.machine.phase).hash(h);
            self.machine.blocked.hash(h);
            self.machine.attempt_id.hash(h);
            self.row.accepted.hash(h);
            self.row.failure.hash(h);
            self.row.accepted_command_id.hash(h);
            self.row.accepted_ordinal.hash(h);
            self.row.attempt_id.hash(h);
            self.row.attempt_command_id.hash(h);
            self.row.uncertain_reason.hash(h);
            std::mem::discriminant(&self.phase).hash(h);
            self.first_attempt.hash(h);
            self.moving_effect.hash(h);
            self.pending_receipt.is_some().hash(h);
            std::mem::discriminant(&self.life).hash(h);
            if let Life::Parked { unpark } = self.life {
                unpark.hash(h);
            }
            [
                self.worker_accepted,
                self.receipt,
                self.receipt_processed,
                self.cleared,
                self.discarded,
                self.moving,
                self.move_available,
                self.moving_attempt_available,
                self.moving_offer_held,
                self.cleanup_available,
                self.clear_available,
                self.crash_available,
                self.loss_available,
                self.id_changed,
                self.sent_while_moving,
                self.crashed_mid_attempt,
                self.cleared_pending,
                self.offered_after_clear,
                self.identity_available,
                self.identity_rebound,
                self.admission_checked,
                self.moving_refused,
                self.newer_exists,
                self.newer_discarded,
                self.replay_available,
                self.newer_settled,
                self.pace_checked,
                self.pace_bypassed,
                self.retry_blocked,
                self.worker_checked,
                self.unavailable_submitted,
                self.life_available,
                self.reply_lost,
                self.write_failure_available,
                self.write_failed,
                self.write_failure_bad,
                self.reoffered_after_write_failure,
            ]
            .hash(h);
        }
    }

    #[derive(Clone, Debug, PartialEq, Eq)]
    enum Action {
        Offer,
        Accept,
        Receipt,
        CommitReceipt,
        FailReceiptWrite,
        Cleanup,
        Clear,
        Move,
        Unmove,
        Crash,
        LoseReply,
        RetryTick,
        Rebind,
        CheckMovingAdmission,
        EnqueueNewer,
        ReplayClear,
        AcceptNewer,
        NotifyWhileBlocked,
        CheckUnavailableWorker,
        Park,
        ParkWithoutWake,
        Suspend,
        Resume,
        Destroy,
        RetryableRefusal,
    }
    #[derive(Clone, Copy, Debug, PartialEq, Eq)]
    enum Mutant {
        None,
        CleanupBlocksReceipt,
        RefuseMoving,
        ProceedWhileMoving,
        UnparkWhileMoving,
        EmptyWhileMoving,
        ReceiptRevivesClear,
        ReplayClearsNewer,
        ClearLeavesPending,
        ReceiptWriteStuck,
        Livelock,
    }
    struct MailModel(Mutant);

    impl Model for MailModel {
        type State = State;
        type Action = Action;
        fn init_states(&self) -> Vec<State> {
            vec![State {
                machine: recover(
                    "child",
                    &[DeliveryRow {
                        key: "message".into(),
                    }],
                ),
                row: OutboxRow {
                    accepted: false,
                    failure: None,
                    accepted_command_id: None,
                    accepted_ordinal: None,
                    attempt_id: None,
                    attempt_command_id: None,
                    uncertain_reason: None,
                },
                phase: Phase::Idle,
                worker_accepted: false,
                receipt: false,
                receipt_processed: false,
                cleared: false,
                discarded: false,
                moving: false,
                move_available: true,
                moving_attempt_available: true,
                moving_offer_held: false,
                moving_effect: None,
                cleanup_available: true,
                clear_available: true,
                crash_available: true,
                loss_available: true,
                first_attempt: None,
                id_changed: false,
                sent_while_moving: false,
                crashed_mid_attempt: false,
                cleared_pending: false,
                offered_after_clear: false,
                identity_available: true,
                identity_rebound: false,
                admission_checked: false,
                moving_refused: false,
                newer_exists: false,
                newer_discarded: false,
                replay_available: true,
                newer_settled: false,
                pace_checked: false,
                pace_bypassed: false,
                retry_blocked: false,
                worker_checked: false,
                unavailable_submitted: false,
                life: Life::Running,
                life_available: true,
                reply_lost: false,
                pending_receipt: None,
                write_failure_available: true,
                write_failed: false,
                write_failure_bad: false,
                reoffered_after_write_failure: false,
            }]
        }
        fn actions(&self, s: &State, out: &mut Vec<Action>) {
            if s.identity_available {
                out.push(Action::Rebind);
                return;
            }
            if !s.worker_checked {
                out.push(Action::CheckUnavailableWorker);
                return;
            }
            if s.moving && !s.admission_checked {
                out.push(Action::CheckMovingAdmission);
            }
            if s.cleared && !s.newer_exists {
                out.push(Action::EnqueueNewer);
            }
            if s.newer_exists && s.replay_available {
                out.push(Action::ReplayClear);
            }
            if s.newer_exists && !s.newer_settled {
                out.push(Action::AcceptNewer);
            }
            if s.retry_blocked && !s.pace_checked {
                out.push(Action::NotifyWhileBlocked);
            }
            if s.life_available
                && s.phase == Phase::Idle
                && s.life == Life::Running
                && !s.row.accepted
            {
                out.extend([
                    Action::Park,
                    Action::ParkWithoutWake,
                    Action::Suspend,
                    Action::Destroy,
                ]);
            }
            if matches!(s.life, Life::Parked { unpark: true } | Life::Suspended) {
                out.push(Action::Resume);
            }
            if self.0 == Mutant::Livelock && s.phase == Phase::Idle && !s.row.accepted {
                out.push(Action::RetryTick);
            }
            if s.phase == Phase::Idle
                && !s.row.accepted
                && s.row.failure.is_none()
                && (!s.moving || s.moving_attempt_available)
                && s.life == Life::Running
            {
                out.push(Action::Offer);
            }
            if s.phase == Phase::Sent {
                out.push(Action::Accept);
                if s.loss_available {
                    out.push(Action::RetryableRefusal);
                }
            }
            if s.phase == Phase::Answered {
                out.push(Action::Receipt);
            }
            if s.phase == Phase::Persisting {
                out.push(Action::CommitReceipt);
                if s.write_failure_available {
                    out.push(Action::FailReceiptWrite);
                }
            }
            if s.cleanup_available {
                out.push(Action::Cleanup);
            }
            if s.clear_available {
                out.push(Action::Clear);
            }
            if s.move_available && !s.moving {
                out.push(Action::Move);
            }
            if s.moving {
                out.push(Action::Unmove);
            }
            if s.crash_available {
                out.push(Action::Crash);
            }
            if s.loss_available && s.phase == Phase::Answered {
                out.push(Action::LoseReply);
            }
        }
        fn next_state(&self, s: &State, action: Action) -> Option<State> {
            let mut n = s.clone();
            match action {
                Action::Offer => {
                    n.retry_blocked = false;
                    let pace = step(&mut n.machine, DeliveryEvent::Pace { sweep: true });
                    if !matches!(pace.as_slice(), [DeliveryEffect::Ready]) {
                        return None;
                    }
                    let token = format!(
                        "attempt-{}-{}-{}",
                        n.crash_available, n.loss_available, n.write_failure_available
                    );
                    let DeliveryEffect::PersistRow { event: begin, .. } =
                        step(&mut n.machine, DeliveryEvent::Sweep { attempt_id: token }).pop()?
                    else {
                        return None;
                    };
                    let mut effect = step(
                        &mut n.machine,
                        DeliveryEvent::RecipientObserved {
                            moving: n.moving,
                            parked: false,
                            unpark: false,
                        },
                    );
                    if n.moving {
                        n.moving_attempt_available = false;
                        effect = match self.0 {
                            Mutant::ProceedWhileMoving => vec![DeliveryEffect::Proceed],
                            Mutant::UnparkWhileMoving => vec![DeliveryEffect::Unpark],
                            Mutant::EmptyWhileMoving => Vec::new(),
                            _ => effect,
                        };
                        n.moving_effect = Some(match effect.as_slice() {
                            [DeliveryEffect::HoldMoving] => MovingEffect::Hold,
                            [] => MovingEffect::Empty,
                            _ => MovingEffect::Other,
                        });
                    }
                    let proceed = matches!(effect.as_slice(), [DeliveryEffect::Proceed]);
                    if !proceed {
                        n.moving_offer_held |=
                            n.moving && matches!(effect.as_slice(), [DeliveryEffect::HoldMoving]);
                        step(
                            &mut n.machine,
                            DeliveryEvent::AttemptResult(AttemptResult::Retry),
                        );
                        n.retry_blocked = true;
                        return Some(n);
                    }
                    let RowDecision::BeginAttempt {
                        attempt_id,
                        command_id: stored_command,
                    } = apply_row(&n.row, begin)
                    else {
                        return None;
                    };
                    n.row.attempt_id = Some(attempt_id);
                    n.row.attempt_command_id = Some(stored_command);
                    let DeliveryEffect::Submit { command_id, .. } =
                        step(&mut n.machine, DeliveryEvent::AttemptRecorded).pop()?
                    else {
                        return None;
                    };
                    n.offered_after_clear |= n.cleared_pending;
                    n.reoffered_after_write_failure |= n.write_failed;
                    if let Some(first) = &n.first_attempt {
                        n.id_changed |= first != &command_id;
                    } else {
                        n.first_attempt = Some(command_id);
                    }
                    n.sent_while_moving |= n.moving;
                    n.phase = Phase::Sent;
                }
                Action::Accept => {
                    n.worker_accepted = true;
                    n.phase = Phase::Answered;
                }
                Action::Receipt => {
                    let DeliveryEffect::PersistRow { event, .. } = step(
                        &mut n.machine,
                        DeliveryEvent::AttemptResult(AttemptResult::Accepted(1)),
                    )
                    .pop()?
                    else {
                        return None;
                    };
                    n.pending_receipt = Some(event);
                    n.phase = Phase::Persisting;
                }
                Action::CommitReceipt => {
                    n.receipt_processed = true;
                    let event = n.pending_receipt.take()?;
                    let decision = if self.0 == Mutant::CleanupBlocksReceipt
                        && (n.row.failure.is_some() || n.row.uncertain_reason.is_some())
                    {
                        RowDecision::Unchanged
                    } else if self.0 == Mutant::ReceiptRevivesClear
                        && n.row.failure.as_deref() == Some(CLEARED_REASON)
                    {
                        RowDecision::Accepted {
                            command_id: "mutant".into(),
                            ordinal: 1,
                        }
                    } else {
                        apply_row(&n.row, event)
                    };
                    if let RowDecision::Accepted {
                        command_id,
                        ordinal,
                    } = decision
                    {
                        n.row.accepted = true;
                        n.row.failure = None;
                        n.row.accepted_command_id = Some(command_id);
                        n.row.accepted_ordinal = Some(ordinal);
                        n.row.attempt_id = None;
                        n.row.attempt_command_id = None;
                        n.row.uncertain_reason = None;
                        n.receipt = true;
                    }
                    step(&mut n.machine, DeliveryEvent::RowCommitted);
                    n.phase = Phase::Idle;
                }
                Action::FailReceiptWrite => {
                    n.write_failure_available = false;
                    n.loss_available = false;
                    n.write_failed = true;
                    n.pending_receipt = None;
                    let effects = if self.0 == Mutant::ReceiptWriteStuck {
                        Vec::new()
                    } else {
                        step(&mut n.machine, DeliveryEvent::RowCommitFailed)
                    };
                    n.write_failure_bad = n.machine.phase != DeliveryPhase::Ready
                        || !matches!(effects.as_slice(), [DeliveryEffect::Wait { .. }]);
                    n.phase = Phase::Idle;
                }
                Action::Cleanup => {
                    n.cleanup_available = false;
                    match apply_row(
                        &n.row,
                        RowEvent::StartupCleanup {
                            reason: "cleanup".into(),
                            parent_message: true,
                        },
                    ) {
                        RowDecision::Failed { reason } => {
                            n.row.accepted = true;
                            n.row.failure = Some(reason);
                        }
                        RowDecision::Uncertain { reason } => {
                            n.row.accepted = true;
                            n.row.uncertain_reason = Some(reason);
                        }
                        _ => {}
                    }
                }
                Action::Clear => {
                    n.clear_available = false;
                    n.cleared = true;
                    n.cleared_pending = !n.row.accepted || n.row.uncertain_reason.is_some();
                    if self.0 != Mutant::ClearLeavesPending
                        && apply_row(
                            &n.row,
                            RowEvent::Clear {
                                carrier_present: false,
                                explicitly_acknowledged: false,
                            },
                        ) == RowDecision::Discarded
                    {
                        n.row.accepted = true;
                        n.row.failure = Some(CLEARED_REASON.into());
                        n.row.attempt_id = None;
                        n.row.attempt_command_id = None;
                        n.row.uncertain_reason = None;
                        n.discarded = true;
                    }
                }
                Action::Move => {
                    n.move_available = false;
                    n.moving = true;
                }
                Action::Unmove => n.moving = false,
                Action::Crash => {
                    n.retry_blocked = false;
                    n.crashed_mid_attempt = n.phase != Phase::Idle;
                    n.crash_available = false;
                    n.phase = Phase::Idle;
                    n.pending_receipt = None;
                    let rows = if n.row.accepted {
                        Vec::new()
                    } else {
                        vec![DeliveryRow {
                            key: "message".into(),
                        }]
                    };
                    n.machine = recover("child", &rows);
                }
                Action::LoseReply => {
                    n.loss_available = false;
                    n.write_failure_available = false;
                    n.reply_lost = true;
                    n.phase = Phase::Idle;
                    step(
                        &mut n.machine,
                        DeliveryEvent::AttemptResult(AttemptResult::Retry),
                    );
                    n.retry_blocked = true;
                }
                Action::RetryTick => {}
                Action::Rebind => {
                    n.identity_available = false;
                    let first = super::super::MailboxEvent {
                        key: "message".into(),
                        source: "sender".into(),
                        wake: true,
                        created_at_ms: 0,
                        body: super::super::MailboxEventBody::PlainText {
                            text: "first".into(),
                        },
                    };
                    let second = super::super::MailboxEvent {
                        body: super::super::MailboxEventBody::PlainText {
                            text: "different".into(),
                        },
                        ..first.clone()
                    };
                    n.identity_rebound =
                        same_identity("child", &first, true, "child", &second, true)
                            || same_identity("child", &first, true, "other", &first, true);
                }
                Action::CheckMovingAdmission => {
                    n.admission_checked = true;
                    let moving = self.0 != Mutant::RefuseMoving;
                    n.moving_refused =
                        admit(crate::state::SessionState::Closing, false, false, moving)
                            != Admission::Allowed;
                }
                Action::NotifyWhileBlocked => {
                    n.pace_checked = true;
                    n.pace_bypassed = !matches!(
                        step(&mut n.machine, DeliveryEvent::Pace { sweep: false }).as_slice(),
                        [DeliveryEffect::Deferred]
                    );
                }
                Action::CheckUnavailableWorker => {
                    n.worker_checked = true;
                    n.unavailable_submitted = !matches!(
                        step(
                            &mut n.machine,
                            DeliveryEvent::WorkerObserved {
                                connected: false,
                                protocol: None,
                                protocol_error: None,
                                quota: false
                            }
                        )
                        .as_slice(),
                        [DeliveryEffect::Hold(_)]
                    );
                }
                Action::Park | Action::ParkWithoutWake => {
                    n.life_available = false;
                    let unpark = action == Action::Park;
                    let effect = step(
                        &mut n.machine,
                        DeliveryEvent::RecipientObserved {
                            moving: false,
                            parked: true,
                            unpark,
                        },
                    );
                    let correct = if unpark {
                        matches!(effect.as_slice(), [DeliveryEffect::Unpark])
                    } else {
                        matches!(effect.as_slice(), [DeliveryEffect::HoldParked])
                    };
                    n.unavailable_submitted |= !correct;
                    n.life = Life::Parked { unpark };
                }
                Action::Suspend => {
                    n.life_available = false;
                    let effect = step(
                        &mut n.machine,
                        DeliveryEvent::RecipientReady {
                            state: crate::state::SessionState::Stopped,
                            unpark: false,
                            failure: String::new(),
                        },
                    );
                    n.unavailable_submitted |=
                        !matches!(effect.as_slice(), [DeliveryEffect::Hold(_)]);
                    n.life = Life::Suspended;
                }
                Action::Destroy => {
                    n.life_available = false;
                    let effect = step(
                        &mut n.machine,
                        DeliveryEvent::RecipientReady {
                            state: crate::state::SessionState::DestroyedWithDataLoss,
                            unpark: false,
                            failure: String::new(),
                        },
                    );
                    n.unavailable_submitted |=
                        !matches!(effect.as_slice(), [DeliveryEffect::Hold(_)]);
                    n.life = Life::Destroyed;
                }
                Action::RetryableRefusal => {
                    n.loss_available = false;
                    n.write_failure_available = false;
                    n.phase = Phase::Idle;
                    step(
                        &mut n.machine,
                        DeliveryEvent::AttemptResult(AttemptResult::Retry),
                    );
                    n.retry_blocked = true;
                }
                Action::Resume => n.life = Life::Running,
                Action::EnqueueNewer => n.newer_exists = true,
                Action::ReplayClear => {
                    n.replay_available = false;
                    if !n.newer_settled
                        && (self.0 == Mutant::ReplayClearsNewer
                            || advance_clear_frontier(Some(1), 1))
                    {
                        let row = OutboxRow {
                            accepted: false,
                            failure: None,
                            accepted_command_id: None,
                            accepted_ordinal: None,
                            attempt_id: None,
                            attempt_command_id: None,
                            uncertain_reason: None,
                        };
                        n.newer_discarded = apply_row(
                            &row,
                            RowEvent::Clear {
                                carrier_present: false,
                                explicitly_acknowledged: false,
                            },
                        ) == RowDecision::Discarded;
                    }
                }
                Action::AcceptNewer => {
                    let mut machine = recover(
                        "child",
                        &[DeliveryRow {
                            key: "newer".into(),
                        }],
                    );
                    let DeliveryEffect::PersistRow { event: begin, .. } = step(
                        &mut machine,
                        DeliveryEvent::Sweep {
                            attempt_id: "newer-attempt".into(),
                        },
                    )
                    .pop()?
                    else {
                        return None;
                    };
                    let mut row = OutboxRow {
                        accepted: false,
                        failure: None,
                        accepted_command_id: None,
                        accepted_ordinal: None,
                        attempt_id: None,
                        attempt_command_id: None,
                        uncertain_reason: None,
                    };
                    let RowDecision::BeginAttempt {
                        attempt_id,
                        command_id,
                    } = apply_row(&row, begin)
                    else {
                        return None;
                    };
                    row.attempt_id = Some(attempt_id);
                    row.attempt_command_id = Some(command_id);
                    let DeliveryEffect::Submit { .. } =
                        step(&mut machine, DeliveryEvent::AttemptRecorded).pop()?
                    else {
                        return None;
                    };
                    let DeliveryEffect::PersistRow { event, .. } = step(
                        &mut machine,
                        DeliveryEvent::AttemptResult(AttemptResult::Accepted(1)),
                    )
                    .pop()?
                    else {
                        return None;
                    };
                    n.newer_settled =
                        matches!(apply_row(&row, event), RowDecision::Accepted { .. });
                }
            }
            Some(n)
        }
        fn properties(&self) -> Vec<Property<Self>> {
            vec![
                Property::always("stable_command_id", |_: &Self, s: &State| !s.id_changed),
                Property::always("key_binds_one_body", |_: &Self, s: &State| {
                    !s.identity_rebound
                }),
                Property::always("receipt_wins_over_cleanup", |_: &Self, s: &State| {
                    !s.receipt_processed
                        || s.cleared
                        || (s.row.accepted
                            && s.row.failure.is_none()
                            && s.row.accepted_ordinal == Some(1))
                }),
                Property::always("moving_recipient_holds_mail", |_: &Self, s: &State| {
                    !s.sent_while_moving && !s.moving_refused
                }),
                Property::always("moving_offer_returns_hold", |_: &Self, s: &State| {
                    s.moving_effect
                        .is_none_or(|effect| effect == MovingEffect::Hold)
                }),
                Property::always("blocked_retry_waits_for_sweep", |_: &Self, s: &State| {
                    !s.pace_bypassed
                }),
                Property::always(
                    "failed_receipt_write_remains_retryable",
                    |_: &Self, s: &State| !s.write_failure_bad,
                ),
                Property::always("disconnected_worker_holds_mail", |_: &Self, s: &State| {
                    !s.unavailable_submitted
                }),
                Property::always("clear_discards_only_older_mail", |_: &Self, s: &State| {
                    (!s.cleared_pending
                        || (s.row.failure.as_deref() == Some(CLEARED_REASON)
                            && !s.offered_after_clear))
                        && !s.newer_discarded
                }),
                Property::always("terminal_mail_settled", |m: &Self, s: &State| {
                    !crate::model_check::is_terminal(m, s)
                        || ((s.row.accepted || s.moving || s.life != Life::Running)
                            && (!s.newer_exists || s.newer_settled))
                }),
                Property::sometimes("daemon_crash_mid_attempt", |_: &Self, s: &State| {
                    s.crashed_mid_attempt
                }),
                Property::sometimes("acceptance_reply_lost", |_: &Self, s: &State| s.reply_lost),
                Property::sometimes("clear_with_pending", |_: &Self, s: &State| {
                    s.cleared_pending
                }),
                Property::sometimes("moving_offer_held", |_: &Self, s: &State| {
                    s.moving_offer_held
                }),
                Property::sometimes("receipt_write_failure_reoffered", |_: &Self, s: &State| {
                    s.reoffered_after_write_failure
                }),
                Property::sometimes("terminal_state_reached", |m: &Self, s: &State| {
                    crate::model_check::is_terminal(m, s)
                }),
            ]
        }
    }

    #[test]
    fn mailbox_properties() {
        let model = MailModel(Mutant::None);
        crate::model_check::assert_acyclic(&model);
        model.checker().spawn_bfs().join().assert_properties();
    }

    fn assert_mutant(mutant: Mutant, property: &'static str) {
        let checker = MailModel(mutant).checker().spawn_bfs().join();
        let path: Vec<_> = checker.assert_any_discovery(property).into();
        let actions: Vec<_> = path.into_iter().filter_map(|(_, action)| action).collect();
        println!("{mutant:?}: {actions:?}");
    }

    // Hard-won: b0a5dd7c0: final cleanup masked an accepted worker message.
    #[test]
    fn cleanup_receipt_mutant_is_caught() {
        assert_mutant(Mutant::CleanupBlocksReceipt, "receipt_wins_over_cleanup");
    }
    // Hard-won: #1341: send_message refused a moving session as Closing.
    #[test]
    fn moving_admission_mutant_is_caught() {
        assert_mutant(Mutant::RefuseMoving, "moving_recipient_holds_mail");
    }
    #[test]
    fn moving_delivery_guard_mutant_is_caught() {
        assert_mutant(Mutant::ProceedWhileMoving, "moving_recipient_holds_mail");
    }
    #[test]
    fn moving_guard_unpark_mutant_is_caught() {
        assert_mutant(Mutant::UnparkWhileMoving, "moving_offer_returns_hold");
    }
    #[test]
    fn moving_guard_empty_mutant_is_caught() {
        assert_mutant(Mutant::EmptyWhileMoving, "moving_offer_returns_hold");
    }
    // Hard-won: 2b74434f9: a late receipt revived mail discarded by clear.
    #[test]
    fn late_receipt_after_clear_mutant_is_caught() {
        assert_mutant(
            Mutant::ReceiptRevivesClear,
            "clear_discards_only_older_mail",
        );
    }
    // Hard-won: 2b74434f9: a replayed clear discarded newer queued mail.
    #[test]
    fn clear_replay_mutant_is_caught() {
        assert_mutant(Mutant::ReplayClearsNewer, "clear_discards_only_older_mail");
    }

    #[test]
    fn clear_leaves_pending_mutant_is_caught() {
        assert_mutant(Mutant::ClearLeavesPending, "clear_discards_only_older_mail");
    }

    #[test]
    fn failed_receipt_write_stuck_mutant_is_caught() {
        assert_mutant(
            Mutant::ReceiptWriteStuck,
            "failed_receipt_write_remains_retryable",
        );
    }

    #[test]
    fn livelock_mutant_is_caught() {
        let cycle = crate::model_check::find_cycle(&MailModel(Mutant::Livelock))
            .expect("retry loop must be detected");
        println!("{cycle}");
    }
}
