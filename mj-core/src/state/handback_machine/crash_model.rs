//! The daemon and child worker lose volatile state independently.
use super::bounded_journal::Journal;
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::mailbox::delivery_machine::{OutboxRow, RowDecision, RowEvent, apply_row};
use crate::subagent::SubagentFinishIdentity;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    // Durable child journal, daemon store, and parent journal. The two maps
    // retain one identity, the bounded window for this single-turn scenario.
    handbacks: Journal,
    noticed: bool,
    marker: bool,
    notice_reply_pending: bool,
    settlement_reply_pending: bool,
    row: bool,
    outbox_pending: bool,
    outbox_reply: Option<u8>,
    attempt_written: bool,
    attempt_reply: bool,
    attempt_ready: bool,
    receipt_write: Option<u8>,
    receipt_reply: bool,
    outbox_wait_sweep: bool,
    peer_accepted: Option<u8>,
    outbox_accepted: Option<u8>,
    receipts: Journal,
    receipt_without_peer_reply: bool,
    row_accepted_ordinal: Option<u8>,
    parent_finished_through: u8,
    correction: bool,
    unanswered: bool,
    park_order_violation: bool,
    // Volatile coordinator and worker state.
    daemon_up: bool,
    daemon_observed: bool,
    query_reply: bool,
    worker_up: bool,
    open_turn: bool,
    retained_start: bool,
    restarted_open_turn: bool,
    evicted_open_turn: bool,
    untracked_local_report: bool,
    pending_local_finish: bool,
    peer_inflight: bool,
    peer_reply: Option<u8>,
    parked: bool,
    // Each crash may happen at most once, and witnesses name its window.
    daemon_notice_window: bool,
    worker_receipt_window: bool,
    worker_pending_window: bool,
}
macro_rules! crash_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
crash_actions! {
    Notice => [Notice],
    NoticeReply => [],
    LoseNoticeReply => [],
    SettlementReply => [],
    LoseSettlementReply => [],
    QueryWorker => [Query],
    QueryReply => [],
    LoseQueryReply => [],
    DaemonCrash => [DaemonCrash],
    RestartDaemon => [],
    PeerSend => [],
    ParentAccept => [Peer],
    PeerReply => [],
    LosePeerReply => [],
    RecordReceipt => [],
    WorkerCrash => [WorkerCrash],
    RestartWorker => [],
    FinishOpenTurn => [],
    Settle => [Settlement],
    BeginAttempt => [Attempt],
    AttemptReply => [],
    LoseAttemptReply => [],
    Deliver => [Outbox],
    DeliveryReply => [],
    CommitReceipt => [Receipt],
    ReceiptReply => [],
    LoseReceiptReply => [],
    OutboxSweep => [],
    LoseDeliveryReply => [],
    ParentEnd => [],
    Park => [],
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum CrashCase {
    CompletedPlain,
    CompletedCorrection,
    OpenRetained,
    OpenEvicted,
}
struct CrashModel {
    case: CrashCase,
    ignore_row_gate: bool,
    receipt_from_outbox: bool,
    forget_recovery: bool,
    keep_volatile: bool,
    ignore_tracker: bool,
}
impl CrashModel {
    fn required_faults(&self) -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
}
fn identity() -> SubagentFinishIdentity {
    SubagentFinishIdentity::Turn {
        start_position: 1,
        completed_ordinal: 1,
        state: "completed".into(),
    }
}
impl Model for CrashModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        [match self.case {
            CrashCase::CompletedPlain => (false, false, true),
            CrashCase::CompletedCorrection => (true, false, true),
            CrashCase::OpenRetained => (true, true, true),
            CrashCase::OpenEvicted => (true, true, false),
        }]
        .into_iter()
        .map(|(unanswered, open_turn, retained_start)| State {
            faults: FaultBudget::new(self.required_faults(), self.required_faults()),
            handbacks: {
                let mut journal = Journal::default();
                journal.insert(1, 1);
                journal
            },
            noticed: false,
            marker: false,
            notice_reply_pending: false,
            settlement_reply_pending: false,
            row: false,
            outbox_pending: false,
            outbox_reply: None,
            attempt_written: false,
            attempt_reply: false,
            attempt_ready: false,
            receipt_write: None,
            receipt_reply: false,
            outbox_wait_sweep: false,
            peer_accepted: None,
            outbox_accepted: None,
            receipts: Journal::default(),
            receipt_without_peer_reply: false,
            row_accepted_ordinal: None,
            parent_finished_through: 0,
            correction: false,
            unanswered,
            park_order_violation: false,
            daemon_up: true,
            daemon_observed: false,
            query_reply: false,
            worker_up: true,
            open_turn,
            retained_start,
            restarted_open_turn: false,
            evicted_open_turn: false,
            untracked_local_report: false,
            pending_local_finish: !open_turn,
            peer_inflight: false,
            peer_reply: None,
            parked: false,
            daemon_notice_window: false,
            worker_receipt_window: false,
            worker_pending_window: false,
        })
        .collect()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.daemon_up && s.daemon_observed && !s.open_turn {
            out.push(Action::Notice);
        }
        if s.daemon_up && s.notice_reply_pending {
            out.push(Action::NoticeReply);
            if s.faults.available(Fault::Notice) {
                out.push(Action::LoseNoticeReply);
            }
        }
        if s.daemon_up && s.settlement_reply_pending {
            out.push(Action::SettlementReply);
            if s.faults.available(Fault::Settlement) {
                out.push(Action::LoseSettlementReply);
            }
        }
        if s.daemon_up && !s.daemon_observed && s.worker_up && !s.query_reply {
            out.push(Action::QueryWorker);
        }
        if s.daemon_up && s.query_reply {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::Query) {
                out.push(Action::LoseQueryReply);
            }
        }
        if s.daemon_up && s.faults.available(Fault::DaemonCrash) && !s.parked {
            out.push(Action::DaemonCrash);
        }
        if !s.daemon_up {
            out.push(Action::RestartDaemon);
        }
        if s.worker_up && !s.parked && s.pending_local_finish {
            out.push(Action::PeerSend);
        }
        if s.peer_inflight && s.peer_accepted.is_none() {
            out.push(Action::ParentAccept);
        }
        if s.peer_inflight && s.peer_accepted.is_some() && s.peer_reply.is_none() {
            out.push(Action::PeerReply);
            if s.faults.available(Fault::Peer) {
                out.push(Action::LosePeerReply);
            }
        }
        if s.worker_up
            && !s.receipts.contains_key(&1)
            && (s.peer_reply.is_some() || (self.receipt_from_outbox && s.outbox_accepted.is_some()))
        {
            out.push(Action::RecordReceipt);
        }
        if s.worker_up && s.faults.available(Fault::WorkerCrash) && !s.parked {
            out.push(Action::WorkerCrash);
        }
        if !s.worker_up {
            out.push(Action::RestartWorker);
        }
        if s.worker_up && s.open_turn {
            out.push(Action::FinishOpenTurn);
        }
        if s.daemon_up && s.daemon_observed && !s.open_turn {
            out.push(Action::Settle);
        }
        if s.daemon_up
            && s.outbox_pending
            && s.outbox_reply.is_none()
            && !s.attempt_reply
            && !s.attempt_ready
            && s.receipt_write.is_none()
            && !s.outbox_wait_sweep
        {
            out.push(Action::BeginAttempt);
        }
        if s.daemon_up && s.attempt_reply {
            out.push(Action::AttemptReply);
            if s.faults.available(Fault::Attempt) {
                out.push(Action::LoseAttemptReply);
            }
        }
        if s.daemon_up && s.attempt_ready {
            out.push(Action::Deliver);
        }
        if s.daemon_up && s.outbox_reply.is_some() {
            out.push(Action::DeliveryReply);
            if s.faults.available(Fault::Outbox) {
                out.push(Action::LoseDeliveryReply);
            }
        }
        if s.daemon_up && s.receipt_write.is_some() {
            out.push(Action::CommitReceipt);
        }
        if s.daemon_up && s.receipt_reply {
            out.push(Action::ReceiptReply);
            if s.faults.available(Fault::Receipt) {
                out.push(Action::LoseReceiptReply);
            }
        }
        if s.daemon_up && s.outbox_wait_sweep {
            out.push(Action::OutboxSweep);
        }
        let newest = s
            .row_accepted_ordinal
            .unwrap_or(0)
            .max(s.peer_accepted.unwrap_or(0))
            .max(s.outbox_accepted.unwrap_or(0));
        if newest > s.parent_finished_through {
            out.push(Action::ParentEnd);
        }
        if s.daemon_up && s.worker_up && !s.peer_inflight && !s.parked {
            out.push(Action::Park);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Notice => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::MarkNoticed) {
                    return None;
                }
                n.noticed = true;
                n.notice_reply_pending = true;
            }
            Action::NoticeReply => n.notice_reply_pending = false,
            Action::LoseNoticeReply => {
                n.notice_reply_pending = false;
                n.faults.fire(Fault::Notice);
                n.daemon_observed = false;
            }
            Action::SettlementReply => n.settlement_reply_pending = false,
            Action::LoseSettlementReply => {
                n.settlement_reply_pending = false;
                n.faults.fire(Fault::Settlement);
                n.daemon_observed = false;
            }
            Action::QueryWorker => n.query_reply = true,
            Action::QueryReply => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    ..Default::default()
                };
                n.query_reply = false;
                n.daemon_observed = s.handbacks.contains_key(&1)
                    && recover(&image).contains(&ChildEffect::EnqueueReport)
                    && !(self.forget_recovery && s.faults.fired(Fault::DaemonCrash));
            }
            Action::LoseQueryReply => {
                n.query_reply = false;
                n.faults.fire(Fault::Query);
            }
            Action::DaemonCrash => {
                n.daemon_up = false;
                n.daemon_observed = false;
                n.outbox_reply = None;
                n.attempt_reply = false;
                n.attempt_ready = false;
                n.receipt_write = None;
                n.receipt_reply = false;
                n.outbox_wait_sweep = false;
                n.query_reply = false;
                n.notice_reply_pending = false;
                n.settlement_reply_pending = false;
                n.faults.fire(Fault::DaemonCrash);
                n.daemon_notice_window = s.noticed && !s.marker;
            }
            Action::RestartDaemon => {
                n.daemon_up = true;
            }
            Action::PeerSend => {
                n.pending_local_finish = false;
                n.peer_inflight = true;
            }
            Action::ParentAccept => {
                n.peer_accepted = Some(if !s.correction {
                    s.outbox_accepted.unwrap_or(1)
                } else {
                    1
                });
            }
            Action::PeerReply => n.peer_reply = s.peer_accepted,
            Action::LosePeerReply => {
                let (state, effects) =
                    peer_finish_step(&PeerFinishState::Submitted, PeerOutcome::LostAck);
                if state != PeerFinishState::Deferred(PeerDeferral::Unknown) || !effects.is_empty()
                {
                    return None;
                }
                n.peer_inflight = false;
                n.faults.fire(Fault::Peer);
            }
            Action::RecordReceipt => {
                let ordinal = s.peer_reply.or_else(|| {
                    self.receipt_from_outbox
                        .then_some(s.outbox_accepted)
                        .flatten()
                })?;
                let (_, effects) = peer_finish_step(
                    &PeerFinishState::Submitted,
                    PeerOutcome::Accepted(u64::from(ordinal)),
                );
                if !effects.contains(&PeerEffect::RecordReceipt(u64::from(ordinal))) {
                    return None;
                }
                n.receipt_without_peer_reply = s.peer_reply != Some(ordinal);
                n.receipts.insert(1, ordinal);
                n.peer_inflight = false;
            }
            Action::WorkerCrash => {
                n.worker_up = false;
                n.pending_local_finish = false;
                n.peer_inflight = false;
                if !self.keep_volatile {
                    n.peer_reply = None;
                }
                n.faults.fire(Fault::WorkerCrash);
                n.worker_receipt_window =
                    s.peer_inflight && s.peer_accepted.is_some() && !s.receipts.contains_key(&1);
                n.worker_pending_window = s.pending_local_finish;
            }
            Action::RestartWorker => {
                n.worker_up = true;
            }
            Action::FinishOpenTurn => {
                n.open_turn = false;
                n.restarted_open_turn = s.faults.fired(Fault::WorkerCrash);
                n.evicted_open_turn = s.faults.fired(Fault::WorkerCrash) && !s.retained_start;
                let retained = s.faults.available(Fault::WorkerCrash) || s.retained_start;
                let supplied = retained || self.ignore_tracker;
                let start = tracked_local_turn_start(supplied.then_some(1), Some(1), supplied);
                let facts = LocalTurnFacts {
                    busy: false,
                    review_open: false,
                    unfinished: false,
                    handback_required: true,
                    has_handback: s.handbacks.contains_key(&1),
                    resumed_message: false,
                    empty_mailbox_wake: false,
                };
                if start.is_some()
                    && matches!(local_finish_decision(&facts), LocalFinish::Report { .. })
                {
                    n.pending_local_finish = true;
                    n.untracked_local_report = !retained;
                }
            }
            Action::Settle => {
                let progress = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    ..Default::default()
                };
                if !settle_child_step(&progress).contains(&ChildEffect::EnqueueReport)
                    || settle_child_step(&progress).contains(&ChildEffect::Remind)
                {
                    return None;
                }
                let image = ChildFinishImage {
                    reported_finish: s.marker.then(identity),
                    confirmed_ordinal: s.receipts.get(&1).copied().map(u64::from),
                    unanswered: s.unanswered,
                    peer_possible: true,
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                match settlement_plan(&image, &identity()) {
                    SettlementPlan::InsertAccepted { ordinal } => {
                        let row = OutboxRow {
                            accepted: false,
                            failure: None,
                            accepted_command_id: None,
                            accepted_ordinal: None,
                            attempt_id: None,
                            attempt_command_id: None,
                            uncertain_reason: None,
                        };
                        if !matches!(
                            apply_row(
                                &row,
                                RowEvent::PeerAccepted {
                                    command_id: "plain".into(),
                                    ordinal
                                }
                            ),
                            RowDecision::Accepted { .. }
                        ) {
                            return None;
                        }
                        n.marker = true;
                        n.settlement_reply_pending = true;
                        n.row = true;
                        n.row_accepted_ordinal = Some(ordinal as u8);
                    }
                    SettlementPlan::InsertPending { key } => {
                        n.correction = key == "correction";
                        n.marker = true;
                        n.settlement_reply_pending = true;
                        n.row = true;
                        n.outbox_pending = true;
                    }
                    SettlementPlan::Skip(_) => return None,
                }
            }
            Action::BeginAttempt => {
                let command = if s.correction { "correction" } else { "plain" };
                let row = OutboxRow {
                    accepted: false,
                    failure: None,
                    accepted_command_id: None,
                    accepted_ordinal: None,
                    attempt_id: s.attempt_written.then(|| "attempt".into()),
                    attempt_command_id: s.attempt_written.then(|| command.into()),
                    uncertain_reason: None,
                };
                if !matches!(
                    apply_row(
                        &row,
                        RowEvent::BeginAttempt {
                            attempt_id: "attempt".into(),
                            command_id: command.into()
                        }
                    ),
                    RowDecision::BeginAttempt { .. }
                ) {
                    return None;
                }
                n.attempt_written = true;
                n.attempt_reply = true;
            }
            Action::AttemptReply => {
                n.attempt_reply = false;
                n.attempt_ready = true;
            }
            Action::LoseAttemptReply => {
                use crate::mailbox::delivery_machine::{
                    self as delivery, DeliveryEffect, DeliveryEvent, DeliveryRow,
                };
                let key = if s.correction { "correction" } else { "plain" };
                let mut machine = delivery::recover("parent", &[DeliveryRow { key: key.into() }]);
                delivery::step(
                    &mut machine,
                    DeliveryEvent::Sweep {
                        attempt_id: "attempt".into(),
                    },
                );
                if !delivery::step(&mut machine, DeliveryEvent::AttemptRecordFailed)
                    .iter()
                    .any(|effect| matches!(effect, DeliveryEffect::Wait { .. }))
                {
                    return None;
                }
                n.attempt_reply = false;
                n.outbox_wait_sweep = true;
                n.faults.fire(Fault::Attempt);
            }
            Action::Deliver => {
                let ordinal = if s.correction {
                    2
                } else {
                    s.peer_accepted.unwrap_or(2)
                };
                n.attempt_ready = false;
                n.outbox_accepted = Some(ordinal);
                n.outbox_reply = Some(ordinal);
            }
            Action::DeliveryReply => {
                n.receipt_write = s.outbox_reply;
                n.outbox_reply = None;
            }
            Action::CommitReceipt => {
                let ordinal = s.receipt_write?;
                let command = if s.correction { "correction" } else { "plain" };
                let row = OutboxRow {
                    accepted: false,
                    failure: None,
                    accepted_command_id: None,
                    accepted_ordinal: None,
                    attempt_id: s.attempt_written.then(|| "attempt".into()),
                    attempt_command_id: s.attempt_written.then(|| command.into()),
                    uncertain_reason: None,
                };
                if !matches!(
                    apply_row(
                        &row,
                        RowEvent::Accepted {
                            command_id: command.into(),
                            ordinal: ordinal.into(),
                            attempt_id: "attempt".into()
                        }
                    ),
                    RowDecision::Accepted { .. }
                ) {
                    return None;
                }
                n.outbox_pending = false;
                n.receipt_write = None;
                n.row_accepted_ordinal = Some(ordinal);
                n.receipt_reply = true;
            }
            Action::ReceiptReply => n.receipt_reply = false,
            Action::LoseReceiptReply => {
                n.receipt_reply = false;
                n.faults.fire(Fault::Receipt);
                n.daemon_observed = false;
            }
            Action::LoseDeliveryReply => {
                use crate::mailbox::delivery_machine::{
                    self as delivery, AttemptResult, DeliveryEffect, DeliveryEvent, DeliveryRow,
                };
                let key = if s.correction { "correction" } else { "plain" };
                let mut machine = delivery::recover("parent", &[DeliveryRow { key: key.into() }]);
                delivery::step(
                    &mut machine,
                    DeliveryEvent::Sweep {
                        attempt_id: "attempt".into(),
                    },
                );
                delivery::step(&mut machine, DeliveryEvent::AttemptRecorded);
                if !delivery::step(
                    &mut machine,
                    DeliveryEvent::AttemptResult(AttemptResult::Retry),
                )
                .iter()
                .any(|effect| matches!(effect, DeliveryEffect::Wait { .. }))
                {
                    return None;
                }
                n.outbox_reply = None;
                n.outbox_wait_sweep = true;
                n.faults.fire(Fault::Outbox);
            }
            Action::OutboxSweep => n.outbox_wait_sweep = false,
            Action::ParentEnd => {
                n.parent_finished_through = s
                    .row_accepted_ordinal
                    .unwrap_or(0)
                    .max(s.peer_accepted.unwrap_or(0))
                    .max(s.outbox_accepted.unwrap_or(0));
            }
            Action::Park => {
                let parent_wait = s
                    .row_accepted_ordinal
                    .is_none_or(|ordinal| s.parent_finished_through < ordinal);
                let image = ChildFinishImage {
                    report_fact: Some(if s.open_turn {
                        ReportFact::NotFinished {
                            newer_or_active: false,
                        }
                    } else if s.marker {
                        ReportFact::Told
                    } else {
                        ReportFact::Awaiting
                    }),
                    parent_wait: Some(parent_wait && !self.ignore_row_gate),
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::Park) {
                    return None;
                }
                n.park_order_violation = !s.marker || parent_wait;
                n.parked = true;
                n.pending_local_finish = false;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![
            Property::always("evicted_open_turn_defers", |_, s: &State| {
                !s.untracked_local_report
            }),
            Property::always("park_waits_for_authorizing_row", |_, s: &State| {
                !s.park_order_violation
            }),
            Property::always("marker_and_row_commit_together", |_, s: &State| {
                s.marker == s.row
            }),
            Property::always("receipt_requires_peer_reply", |_, s: &State| {
                !s.receipt_without_peer_reply
            }),
            Property::always("receipt_requires_parent_acceptance", |_, s: &State| {
                s.receipts
                    .get(&1)
                    .is_none_or(|ordinal| s.peer_accepted == Some(*ordinal))
            }),
            Property::always("crash_recovery_settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || (s.daemon_up
                        && s.worker_up
                        && s.parked
                        && s.marker
                        && s.row
                        && (s.peer_accepted.is_some() || s.outbox_accepted.is_some())
                        && !s.outbox_pending)
            }),
            Property::always("crashed_processes_drop_volatile_state", |_, s: &State| {
                (s.daemon_up || !s.daemon_observed)
                    && (s.worker_up
                        || (!s.pending_local_finish && !s.peer_inflight && s.peer_reply.is_none()))
            }),
            Property::sometimes("worker_pending_finish_crash_reachable", |_, s: &State| {
                s.worker_pending_window
            }),
            Property::sometimes("daemon_notice_crash_reachable", |_, s: &State| {
                s.daemon_notice_window
            }),
            Property::sometimes("worker_receipt_crash_reachable", |_, s: &State| {
                s.worker_receipt_window
            }),
            Property::sometimes("both_crashes_recover", |_, s: &State| {
                s.daemon_notice_window
                    && s.worker_receipt_window
                    && s.daemon_up
                    && s.worker_up
                    && s.parked
            }),
        ];
        if self.case == CrashCase::OpenRetained {
            properties.push(Property::sometimes(
                "retained_open_turn_restarts",
                |_, s: &State| s.restarted_open_turn && !s.evicted_open_turn,
            ));
        }
        if self.case == CrashCase::OpenEvicted {
            properties.push(Property::sometimes(
                "evicted_open_turn_restarts",
                |_, s: &State| s.restarted_open_turn && s.evicted_open_turn,
            ));
        }
        for action in Action::all() {
            for fault in action.required_faults() {
                properties.push(match fault {
                    Fault::DaemonCrash => {
                        Property::sometimes("daemon_crash_reachable", |_, s: &State| {
                            s.faults.fired(Fault::DaemonCrash)
                        })
                    }
                    Fault::WorkerCrash => {
                        Property::sometimes("worker_crash_reachable", |_, s: &State| {
                            s.faults.fired(Fault::WorkerCrash)
                        })
                    }
                    Fault::Query => {
                        Property::sometimes("query_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Query)
                        })
                    }
                    Fault::Peer => {
                        Property::sometimes("peer_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Peer)
                        })
                    }
                    Fault::Notice => {
                        Property::sometimes("notice_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Notice)
                        })
                    }
                    Fault::Settlement => {
                        Property::sometimes("settlement_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Settlement)
                        })
                    }
                    Fault::Attempt => {
                        Property::sometimes("attempt_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Attempt)
                        })
                    }
                    Fault::Receipt => Property::sometimes(
                        "receipt_commit_reply_loss_reachable",
                        |_, s: &State| s.faults.fired(Fault::Receipt),
                    ),
                    Fault::Outbox => {
                        Property::sometimes("outbox_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Outbox)
                        })
                    }
                    _ => unreachable!("fault is not used in crash scenario"),
                });
            }
        }
        properties
    }
}
fn check_crash_case(case: CrashCase) {
    let started = std::time::Instant::now();
    let model = CrashModel {
        case,
        ignore_row_gate: false,
        receipt_from_outbox: false,
        forget_recovery: false,
        keep_volatile: false,
        ignore_tracker: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    checker.assert_properties();
}
#[test]
fn completed_plain_crash_recovery() {
    check_crash_case(CrashCase::CompletedPlain);
}
#[test]
fn completed_correction_crash_recovery() {
    check_crash_case(CrashCase::CompletedCorrection);
}
#[test]
fn retained_open_turn_crash_recovery() {
    check_crash_case(CrashCase::OpenRetained);
}
#[test]
fn evicted_open_turn_crash_recovery() {
    check_crash_case(CrashCase::OpenEvicted);
}

#[test]
fn park_ignores_authorizing_row_turn_mutant() {
    let checker = CrashModel {
        case: CrashCase::CompletedCorrection,
        ignore_row_gate: true,
        receipt_from_outbox: false,
        forget_recovery: false,
        keep_volatile: false,
        ignore_tracker: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("park_waits_for_authorizing_row")
    );
}

#[test]
fn outbox_acceptance_is_used_as_peer_receipt_mutant() {
    let checker = CrashModel {
        case: CrashCase::CompletedPlain,
        ignore_row_gate: false,
        receipt_from_outbox: true,
        forget_recovery: false,
        keep_volatile: false,
        ignore_tracker: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("receipt_requires_peer_reply")
    );
}

#[test]
fn recovery_discards_rediscovered_work_mutant() {
    let model = CrashModel {
        case: CrashCase::CompletedPlain,
        ignore_row_gate: false,
        receipt_from_outbox: false,
        forget_recovery: true,
        keep_volatile: false,
        ignore_tracker: false,
    };
    assert!(
        crate::model_check::find_cycle(&model).is_some(),
        "lost recovery should livelock"
    );
    let checker = model.checker().spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
}

#[test]
fn worker_crash_keeps_volatile_state_mutant() {
    let checker = CrashModel {
        case: CrashCase::CompletedPlain,
        ignore_row_gate: false,
        receipt_from_outbox: false,
        forget_recovery: false,
        keep_volatile: true,
        ignore_tracker: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("crashed_processes_drop_volatile_state")
    );
}
#[test]
fn outbox_receipt_without_parent_peer_acceptance_mutant() {
    let checker = CrashModel {
        case: CrashCase::CompletedPlain,
        ignore_row_gate: false,
        receipt_from_outbox: true,
        forget_recovery: false,
        keep_volatile: false,
        ignore_tracker: false,
    }
    .checker()
    .spawn_bfs()
    .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("receipt_requires_parent_acceptance")
    );
}

#[test]
fn evicted_start_is_fabricated_mutant() {
    let checker = CrashModel {
        case: CrashCase::OpenEvicted,
        ignore_row_gate: false,
        receipt_from_outbox: false,
        forget_recovery: false,
        keep_volatile: false,
        ignore_tracker: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("evicted_open_turn_defers")
    );
}
