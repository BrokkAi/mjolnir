//! Bounded composition of worker handback, peer receipt and daemon outbox.
use super::bounded_journal::Journal;
use super::*;
use crate::mailbox::delivery_machine::{OutboxRow, RowDecision, RowEvent, apply_row};
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    daemon_handback: Option<u8>,
    daemon_request_id: Option<u8>,
    handback_store_reply_pending: bool,
    daemon_handback_reply_pending: bool,
    local_request_id: Option<u8>,
    local_cached: bool,
    local_result_needs_cache: bool,
    local_reply_pending: bool,
    local_done: bool,
    daemon_report: Option<u8>,
    peer_report: Option<u8>,
    handbacks: Journal,
    receipts: Journal,
    ended: bool,
    daemon_up: bool,
    worker_up: bool,
    daemon_observed: bool,
    query_reply: bool,
    reminder_sent: bool,
    reminder_reply_pending: bool,
    reminder_record_pending: bool,
    reminder_store_reply_pending: bool,
    reminder_running: bool,
    reminder_resolved: bool,
    reminder_judged: bool,
    reminder_handback: bool,
    not_news: bool,
    peer_attempted: bool,
    peer_accepted: bool,
    peer_received: bool,
    receipt_write_succeeded: bool,
    parent_keys: Journal,
    parent_commands: Journal,
    peer_inflight: bool,
    deliveries: u8,
    evicted: bool,
    reconciled_after_eviction: bool,
    marked: bool,
    noticed: bool,
    notice_reply_pending: bool,
    settlement_reply_pending: bool,
    plain: bool,
    correction: bool,
    pending: bool,
    outbox_reply_pending: bool,
    outbox_wait_sweep: bool,
    attempt_written: bool,
    attempt_reply_pending: bool,
    attempt_ready: bool,
    receipt_write_pending: bool,
    receipt_reply_pending: bool,
    unanswered: bool,
    parent_turn_started: bool,
    parent_turn_ended: bool,
    parent_told_unanswered: bool,
    parked: bool,
    park_unsafe: bool,
    stale_loaded: bool,
    stale_written: bool,
}
// Destructuring is exhaustive: adding a state field requires updating its hash.
// Packing booleans avoids one hasher call per fault/phase during exploration.
impl std::hash::Hash for State {
    fn hash<H: std::hash::Hasher>(&self, hasher: &mut H) {
        let State {
            faults,
            daemon_handback,
            daemon_request_id,
            handback_store_reply_pending,
            daemon_handback_reply_pending,
            local_request_id,
            local_cached,
            local_result_needs_cache,
            local_reply_pending,
            local_done,
            daemon_report,
            peer_report,
            handbacks,
            receipts,
            ended,
            daemon_up,
            worker_up,
            daemon_observed,
            query_reply,
            reminder_sent,
            reminder_reply_pending,
            reminder_record_pending,
            reminder_store_reply_pending,
            reminder_running,
            reminder_resolved,
            reminder_judged,
            reminder_handback,
            not_news,
            peer_attempted,
            peer_accepted,
            peer_received,
            receipt_write_succeeded,
            parent_keys,
            parent_commands,
            peer_inflight,
            deliveries,
            evicted,
            reconciled_after_eviction,
            marked,
            noticed,
            notice_reply_pending,
            settlement_reply_pending,
            plain,
            correction,
            pending,
            outbox_reply_pending,
            outbox_wait_sweep,
            attempt_written,
            attempt_reply_pending,
            attempt_ready,
            receipt_write_pending,
            receipt_reply_pending,
            unanswered,
            parent_turn_started,
            parent_turn_ended,
            parent_told_unanswered,
            parked,
            park_unsafe,
            stale_loaded,
            stale_written,
        } = self;
        let flags = (*handback_store_reply_pending as u64)
            | ((*daemon_handback_reply_pending as u64) << 1)
            | ((*local_cached as u64) << 2)
            | ((*local_result_needs_cache as u64) << 3)
            | ((*local_reply_pending as u64) << 4)
            | ((*local_done as u64) << 5)
            | ((*ended as u64) << 6)
            | ((*daemon_up as u64) << 7)
            | ((*worker_up as u64) << 8)
            | ((*daemon_observed as u64) << 9)
            | ((*query_reply as u64) << 10)
            | ((*reminder_sent as u64) << 11)
            | ((*reminder_reply_pending as u64) << 12)
            | ((*reminder_record_pending as u64) << 13)
            | ((*reminder_store_reply_pending as u64) << 14)
            | ((*reminder_running as u64) << 15)
            | ((*reminder_resolved as u64) << 16)
            | ((*reminder_judged as u64) << 17)
            | ((*reminder_handback as u64) << 18)
            | ((*not_news as u64) << 19)
            | ((*peer_attempted as u64) << 20)
            | ((*peer_accepted as u64) << 21)
            | ((*peer_received as u64) << 22)
            | ((*receipt_write_succeeded as u64) << 23)
            | ((*peer_inflight as u64) << 24)
            | ((*evicted as u64) << 25)
            | ((*reconciled_after_eviction as u64) << 26)
            | ((*marked as u64) << 27)
            | ((*noticed as u64) << 28)
            | ((*notice_reply_pending as u64) << 29)
            | ((*settlement_reply_pending as u64) << 30)
            | ((*plain as u64) << 31)
            | ((*correction as u64) << 32)
            | ((*pending as u64) << 33)
            | ((*outbox_reply_pending as u64) << 34)
            | ((*outbox_wait_sweep as u64) << 35)
            | ((*attempt_written as u64) << 36)
            | ((*attempt_reply_pending as u64) << 37)
            | ((*attempt_ready as u64) << 38)
            | ((*receipt_write_pending as u64) << 39)
            | ((*receipt_reply_pending as u64) << 40)
            | ((*unanswered as u64) << 41)
            | ((*parent_turn_started as u64) << 42)
            | ((*parent_turn_ended as u64) << 43)
            | ((*parent_told_unanswered as u64) << 44)
            | ((*parked as u64) << 45)
            | ((*park_unsafe as u64) << 46)
            | ((*stale_loaded as u64) << 47)
            | ((*stale_written as u64) << 48);
        flags.hash(hasher);
        faults.hash(hasher);
        daemon_handback.hash(hasher);
        daemon_request_id.hash(hasher);
        local_request_id.hash(hasher);
        daemon_report.hash(hasher);
        peer_report.hash(hasher);
        handbacks.hash(hasher);
        receipts.hash(hasher);
        parent_keys.hash(hasher);
        parent_commands.hash(hasher);
        deliveries.hash(hasher);
    }
}

use super::fault_budget::{Fault, FaultBudget};

fn fault_property(fault: Fault) -> Property<HandbackModel> {
    match fault {
        Fault::DaemonCrash => Property::sometimes("daemon_crash_reachable", |_, s: &State| {
            s.faults.fired(Fault::DaemonCrash)
        }),
        Fault::WorkerCrash => Property::sometimes("worker_crash_reachable", |_, s: &State| {
            s.faults.fired(Fault::WorkerCrash)
        }),
        Fault::Query => Property::sometimes("query_reply_loss_reachable", |_, s: &State| {
            s.faults.fired(Fault::Query)
        }),
        Fault::Peer => Property::sometimes("peer_reply_loss_reachable", |_, s: &State| {
            s.faults.fired(Fault::Peer)
        }),
        Fault::Reminder => Property::sometimes("reminder_reply_loss_reachable", |_, s: &State| {
            s.faults.fired(Fault::Reminder)
        }),
        Fault::ReminderStore => {
            Property::sometimes("reminder_store_reply_loss_reachable", |_, s: &State| {
                s.faults.fired(Fault::ReminderStore)
            })
        }
        Fault::Notice => Property::sometimes("notice_reply_loss_reachable", |_, s: &State| {
            s.faults.fired(Fault::Notice)
        }),
        Fault::Settlement => {
            Property::sometimes("settlement_reply_loss_reachable", |_, s: &State| {
                s.faults.fired(Fault::Settlement)
            })
        }
        Fault::Attempt => Property::sometimes("attempt_reply_loss_reachable", |_, s: &State| {
            s.faults.fired(Fault::Attempt)
        }),
        Fault::Outbox => Property::sometimes("outbox_reply_loss_reachable", |_, s: &State| {
            s.faults.fired(Fault::Outbox)
        }),
        Fault::Receipt => {
            Property::sometimes("receipt_commit_reply_loss_reachable", |_, s: &State| {
                s.faults.fired(Fault::Receipt)
            })
        }
        Fault::HandbackStore => {
            Property::sometimes("handback_store_reply_loss_reachable", |_, s: &State| {
                s.faults.fired(Fault::HandbackStore)
            })
        }
        Fault::HandbackReply => {
            Property::sometimes("daemon_handback_reply_loss_reachable", |_, s: &State| {
                s.faults.fired(Fault::HandbackReply)
            })
        }
        Fault::LocalHandback => {
            Property::sometimes("local_handback_reply_loss_reachable", |_, s: &State| {
                s.faults.fired(Fault::LocalHandback)
            })
        }
        _ => unreachable!("this scenario does not use that request"),
    }
}
// Every action must declare its fault requirements, including an empty list
// for local events. The same declaration enumerates the scenario's actions.
macro_rules! actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Action] { &[$(Action::$action),*] }
            fn required_faults(&self) -> &'static [Fault] {
                match self { $(Self::$action => &[$(Fault::$fault),*]),* }
            }
        }
    };
}
actions! {
    DaemonCrash => [DaemonCrash],
    RestartDaemon => [],
    WorkerCrash => [WorkerCrash],
    RestartWorker => [],
    QueryWorker => [Query],
    QueryReply => [],
    LoseQueryReply => [],
    Notice => [Reminder, Notice],
    DaemonHandback => [HandbackStore],
    HandbackStoreReply => [HandbackReply],
    LoseHandbackStoreReply => [],
    DaemonHandbackReply => [],
    LoseDaemonHandbackReply => [],
    LocalHandback => [LocalHandback],
    CacheLocalResult => [],
    LocalHandbackReply => [],
    LoseLocalHandbackReply => [],
    End => [],
    ReminderReply => [],
    RecordReminder => [ReminderStore],
    ReminderStoreReply => [],
    LoseReminderStoreReply => [],
    NoticeReply => [],
    LoseNoticeReply => [],
    SettlementReply => [],
    LoseSettlementReply => [],
    LoseReminderReply => [],
    ReminderHandback => [],
    ReminderFallback => [],
    NotNews => [],
    PeerBegin => [],
    PeerAccept => [Peer],
    PeerReply => [],
    PeerLostAck => [],
    PeerLostBeforeAccept => [],
    PeerRefusal => [],
    Reconcile => [Settlement],
    BeginDeliveryAttempt => [Attempt],
    AttemptReply => [],
    LoseAttemptReply => [],
    Deliver => [Outbox],
    DeliveryReply => [],
    CommitDeliveryReceipt => [Receipt],
    ReceiptReply => [],
    LoseReceiptReply => [],
    LoseDeliveryReply => [],
    OutboxSweep => [],
    Evict => [],
    ParentEnd => [],
    CancelParentTurn => [],
    Park => [],
    LoadStaleNotice => [],
    StaleNoticeWrite => [],
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    SplitTransaction,
    StaleNotice,
    NoPeerAdmission,
    CollapseCorrectionKeys,
    CountDiscardedAdvice,
    CancelDropsAccepted,
    DropReceipt,
    ParkPending,
    IgnoreParentWait,
    ReminderStalls,
    ReceiptWithoutAcceptance,
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Scenario {
    Peer,
    Reminder,
    CrossRoute,
    Full,
}
struct HandbackModel {
    scenario: Scenario,
    unanswered: bool,
    parent_closes: bool,
    eviction: bool,
    inspect_defects: bool,
    mutant: Mutant,
}
impl HandbackModel {
    fn allows_peer(&self) -> bool {
        self.scenario != Scenario::Reminder
    }
    fn allows_reminder(&self) -> bool {
        matches!(self.scenario, Scenario::Reminder | Scenario::Full)
    }
    fn allows_local_handback(&self) -> bool {
        matches!(self.scenario, Scenario::CrossRoute | Scenario::Full)
    }
    fn required_faults(&self) -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .filter(|fault| match fault {
                Fault::Peer => self.allows_peer(),
                Fault::Reminder | Fault::ReminderStore => self.allows_reminder(),
                Fault::LocalHandback | Fault::HandbackStore | Fault::HandbackReply => {
                    self.allows_local_handback()
                }
                _ => true,
            })
            .fold(0, |mask, fault| mask | fault.bit())
    }
}

fn identity() -> crate::subagent::SubagentFinishIdentity {
    crate::subagent::SubagentFinishIdentity::Turn {
        start_position: 1,
        completed_ordinal: 1,
        state: "completed".into(),
    }
}
fn report_state_for(s: &State) -> crate::subagent::ReportState {
    use crate::state::{MaterializedTurnOutcome, TurnOutcomeKind};
    use crate::subagent::{HandbackReminder, Liveness, SubagentHandback, SubagentReport};
    let reminder_id = crate::subagent::handback_reminder_command_id(1);
    let turn_id = if s.reminder_resolved {
        reminder_id.as_str()
    } else {
        "turn"
    };
    let handback = if s.reminder_resolved {
        s.reminder_handback.then_some(1)
    } else {
        s.daemon_handback.or_else(|| s.handbacks.get(&1).copied())
    };
    let report = SubagentReport {
        handback: handback.map(|text| SubagentHandback {
            command_id: turn_id.into(),
            message: text.to_string(),
            recorded_at_ms: 0,
        }),
        reminder: s.reminder_sent.then(|| HandbackReminder {
            command_id: reminder_id.clone(),
            for_command_id: "turn".into(),
            sent_at_ms: 0,
        }),
        ..Default::default()
    };
    let turn = MaterializedTurnOutcome {
        answered_through: None,
        diagnostic: None,
        usage: None,
        command_id: turn_id.into(),
        accepted_ordinal: Some(1),
        turn_start_position: Some(1),
        completed_ordinal: 1,
        completed_at_ms: 0,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "end_turn".into(),
        },
        work_facts: None,
    };
    let in_flight = if s.reminder_running {
        vec![reminder_id.as_str()]
    } else {
        Vec::new()
    };
    crate::subagent::report_state(
        true,
        &report,
        Some(&turn),
        &Liveness::Known(None),
        &in_flight,
        0,
    )
}
impl Model for HandbackModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let mut states: Vec<State> = (if self.scenario == Scenario::Full {
            vec![false, true]
        } else {
            vec![self.unanswered]
        })
        .into_iter()
        .map(|unanswered| State {
            faults: FaultBudget::new(self.required_faults(), self.required_faults()),
            daemon_handback: None,
            daemon_request_id: None,
            handback_store_reply_pending: false,
            daemon_handback_reply_pending: false,
            local_request_id: None,
            local_cached: false,
            local_result_needs_cache: false,
            local_reply_pending: false,
            local_done: !self.allows_local_handback(),
            daemon_report: None,
            peer_report: None,
            handbacks: if self.scenario == Scenario::Peer {
                let mut journal = Journal::default();
                journal.insert(1, 2);
                journal
            } else {
                Journal::default()
            },
            receipts: Journal::default(),
            ended: false,
            daemon_up: true,
            worker_up: true,
            daemon_observed: true,
            query_reply: false,
            reminder_sent: false,
            reminder_reply_pending: false,
            reminder_record_pending: false,
            reminder_store_reply_pending: false,
            reminder_running: false,
            reminder_resolved: false,
            reminder_judged: false,
            reminder_handback: false,
            not_news: false,
            peer_attempted: false,
            peer_accepted: false,
            peer_received: false,
            receipt_write_succeeded: false,
            parent_keys: Journal::default(),
            parent_commands: Journal::default(),
            peer_inflight: false,
            deliveries: 0,
            evicted: false,
            reconciled_after_eviction: false,
            marked: false,
            noticed: false,
            notice_reply_pending: false,
            settlement_reply_pending: false,
            plain: false,
            correction: false,
            pending: false,
            outbox_reply_pending: false,
            outbox_wait_sweep: false,
            attempt_written: false,
            attempt_reply_pending: false,
            attempt_ready: false,
            receipt_write_pending: false,
            receipt_reply_pending: false,
            unanswered,
            parent_turn_started: false,
            parent_turn_ended: false,
            parent_told_unanswered: false,
            parked: false,
            park_unsafe: false,
            stale_loaded: false,
            stale_written: false,
        })
        .collect();
        if self.mutant == Mutant::SplitTransaction {
            // A row committed before the faulty writer was installed still
            // has a delivery attempt and acknowledgement in this scenario.
            let mut existing = states[0].clone();
            existing.ended = true;
            existing.noticed = true;
            existing.marked = true;
            existing.correction = true;
            existing.pending = true;
            existing.settlement_reply_pending = true;
            states.push(existing);
        }
        if self.mutant == Mutant::ReminderStalls {
            // Work already reminded before the faulty receiver was installed.
            let mut completed = states[0].clone();
            completed.ended = true;
            completed.reminder_sent = true;
            completed.reminder_resolved = true;
            states.push(completed);
        }
        states
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        // A closed parent ends this scenario; no delivery remains owed.
        if s.not_news {
            return;
        }
        if s.daemon_up && s.faults.available(Fault::DaemonCrash) && !s.parked {
            out.push(Action::DaemonCrash);
        }
        if !s.daemon_up {
            out.push(Action::RestartDaemon);
        }
        if s.worker_up && s.faults.available(Fault::WorkerCrash) && !s.parked {
            out.push(Action::WorkerCrash);
        }
        if !s.worker_up {
            out.push(Action::RestartWorker);
        }
        if s.daemon_up && s.worker_up && !s.daemon_observed && !s.query_reply {
            out.push(Action::QueryWorker);
        }
        if s.daemon_up && s.query_reply {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::Query) {
                out.push(Action::LoseQueryReply);
            }
        }
        if !s.ended {
            // Most scenarios use one route. The cross-route defect scenario
            // includes the additional daemon handback actor.
            if self.allows_local_handback()
                && s.daemon_up
                && s.worker_up
                && s.daemon_handback.is_none()
            {
                out.push(Action::DaemonHandback);
            }
            if self.allows_local_handback()
                && (self.scenario != Scenario::CrossRoute
                    || (s.daemon_handback.is_some()
                        && !s.handback_store_reply_pending
                        && !s.daemon_handback_reply_pending))
                && s.worker_up
                && !s.local_done
                && !s.local_reply_pending
                && !s.local_result_needs_cache
            {
                out.push(Action::LocalHandback);
            }
        }
        if s.worker_up && s.local_result_needs_cache {
            out.push(Action::CacheLocalResult);
        }
        if s.worker_up && s.local_reply_pending {
            out.push(Action::LocalHandbackReply);
            if s.faults.available(Fault::LocalHandback) {
                out.push(Action::LoseLocalHandbackReply);
            }
        }
        if s.daemon_up && s.worker_up && s.handback_store_reply_pending {
            out.push(Action::HandbackStoreReply);
            if s.faults.available(Fault::HandbackStore) {
                out.push(Action::LoseHandbackStoreReply);
            }
        }
        if s.worker_up && s.daemon_handback_reply_pending {
            out.push(Action::DaemonHandbackReply);
            if s.faults.available(Fault::HandbackReply) {
                out.push(Action::LoseDaemonHandbackReply);
            }
        }
        if !s.ended
            && (self.scenario != Scenario::CrossRoute
                || (s.daemon_handback.is_some() && !s.handbacks.is_empty()))
        {
            out.push(Action::End);
        }
        if s.daemon_up && s.reminder_reply_pending {
            out.push(Action::ReminderReply);
            if s.faults.available(Fault::Reminder) {
                out.push(Action::LoseReminderReply);
            }
        }
        if s.daemon_up && s.reminder_record_pending {
            out.push(Action::RecordReminder);
        }
        if s.daemon_up && s.reminder_store_reply_pending {
            out.push(Action::ReminderStoreReply);
            if s.faults.available(Fault::ReminderStore) {
                out.push(Action::LoseReminderStoreReply);
            }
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
        if s.worker_up && s.reminder_running {
            out.push(Action::ReminderHandback);
            out.push(Action::ReminderFallback);
        }
        if self.parent_closes && s.ended && !s.not_news {
            out.push(Action::NotNews);
        }
        if self.allows_peer()
            && s.worker_up
            && s.ended
            && !s.parked
            && !s.peer_attempted
            && !s.reminder_running
            && !s.not_news
        {
            out.push(Action::PeerBegin);
        }
        if s.worker_up && s.peer_inflight {
            if s.peer_received {
                out.push(Action::PeerReply);
                if s.faults.available(Fault::Peer) {
                    out.push(Action::PeerLostAck);
                }
            } else {
                out.push(Action::PeerAccept);
                out.push(Action::PeerLostBeforeAccept);
                out.push(Action::PeerRefusal);
            }
        }
        if s.daemon_up && s.daemon_observed && s.ended && !s.reminder_reply_pending && !s.not_news {
            out.push(Action::Notice);
        }
        if s.daemon_up
            && s.daemon_observed
            && s.ended
            && !s.reminder_running
            && !s.notice_reply_pending
            && !s.settlement_reply_pending
            && !s.not_news
        {
            out.push(Action::Reconcile);
        }
        if s.daemon_up
            && s.pending
            && !s.outbox_reply_pending
            && !s.outbox_wait_sweep
            && !s.attempt_reply_pending
            && !s.attempt_ready
            && !s.receipt_write_pending
        {
            out.push(Action::BeginDeliveryAttempt);
        }
        if s.daemon_up && s.attempt_reply_pending {
            out.push(Action::AttemptReply);
            if s.faults.available(Fault::Attempt) {
                out.push(Action::LoseAttemptReply);
            }
        }
        if s.daemon_up && s.attempt_ready {
            out.push(Action::Deliver);
        }
        if s.daemon_up && s.receipt_write_pending {
            out.push(Action::CommitDeliveryReceipt);
        }
        if s.daemon_up && s.receipt_reply_pending {
            out.push(Action::ReceiptReply);
            if s.faults.available(Fault::Receipt) {
                out.push(Action::LoseReceiptReply);
            }
        }
        if s.daemon_up && s.outbox_reply_pending {
            out.push(Action::DeliveryReply);
            if s.faults.available(Fault::Outbox) {
                out.push(Action::LoseDeliveryReply);
            }
        }
        if s.daemon_up && s.outbox_wait_sweep {
            out.push(Action::OutboxSweep);
        }
        if self.eviction
            && s.faults.fired(Fault::Peer)
            && s.parent_turn_ended
            && !s.evicted
            && s.parent_keys.contains_key(&1)
        {
            out.push(Action::Evict);
        }
        if s.parent_turn_started && !s.parent_turn_ended {
            out.push(Action::ParentEnd);
            out.push(Action::CancelParentTurn);
        }
        if s.daemon_up
            && s.worker_up
            && !s.parked
            && (!s.peer_inflight || self.mutant == Mutant::NoPeerAdmission)
        {
            out.push(Action::Park);
        }
        if self.mutant == Mutant::StaleNotice && s.noticed && !s.marked && !s.stale_loaded {
            out.push(Action::LoadStaleNotice);
        }
        if self.mutant == Mutant::StaleNotice && s.marked && s.stale_loaded && !s.stale_written {
            out.push(Action::StaleNoticeWrite);
        }
    }
    fn next_state(&self, s: &State, a: Action) -> Option<State> {
        let mut n = s.clone();
        match a {
            Action::DaemonCrash => {
                n.daemon_up = false;
                n.faults.fire(Fault::DaemonCrash);
                n.daemon_observed = false;
                n.query_reply = false;
                n.reminder_reply_pending = false;
                n.outbox_reply_pending = false;
                n.outbox_wait_sweep = false;
                n.attempt_reply_pending = false;
                n.attempt_ready = false;
                n.receipt_write_pending = false;
                n.receipt_reply_pending = false;
                n.reminder_record_pending = false;
                n.reminder_store_reply_pending = false;
                n.notice_reply_pending = false;
                n.settlement_reply_pending = false;
                n.handback_store_reply_pending = false;
                n.daemon_handback_reply_pending = false;
                n.reminder_judged = false;
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::WorkerCrash => {
                n.worker_up = false;
                n.faults.fire(Fault::WorkerCrash);
                n.peer_inflight = false;
                n.local_result_needs_cache = false;
                n.local_reply_pending = false;
                n.handback_store_reply_pending = false;
                n.daemon_handback_reply_pending = false;
                if s.ended {
                    n.peer_attempted = true;
                }
            }
            Action::RestartWorker => n.worker_up = true,
            Action::QueryWorker => n.query_reply = true,
            Action::QueryReply => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    ..Default::default()
                };
                if !recover(&image).contains(&ChildEffect::EnqueueReport) {
                    return None;
                }
                n.query_reply = false;
                n.daemon_observed = true;
            }
            Action::LoseQueryReply => {
                n.query_reply = false;
                n.faults.fire(Fault::Query);
            }
            Action::Notice => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    review_open: false,
                    handback_queued: false,
                    reminder_turn: s.reminder_resolved && !s.reminder_judged,
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::Remind) {
                    return None;
                }
                let reminder_id = crate::subagent::handback_reminder_command_id(1);
                let inflight = if s.reminder_running {
                    vec![reminder_id]
                } else {
                    Vec::new()
                };
                if reminder_admission(true, &inflight) == ReminderAdmission::NotOwed {
                    if s.noticed {
                        return None;
                    }
                    n.noticed = true;
                    n.notice_reply_pending = true;
                    return Some(n);
                }
                match reminder_step(&report_state_for(s), 0, None) {
                    ReminderDecision::Remind => {
                        assert!(
                            s.faults.applicable(Fault::Reminder),
                            "scenario unexpectedly sent a reminder"
                        );
                        n.reminder_reply_pending = true;
                        if self.mutant != Mutant::ReminderStalls {
                            n.reminder_running = true;
                        }
                    }
                    ReminderDecision::NotOwed => {
                        n.noticed = true;
                        n.notice_reply_pending = true;
                        if s.reminder_resolved {
                            n.reminder_judged = true;
                        }
                    }
                    _ => return None,
                }
            }
            Action::DaemonHandback => {
                n.daemon_handback = Some(1);
                n.daemon_request_id = Some(1);
                n.handback_store_reply_pending = true;
            }
            Action::HandbackStoreReply => {
                n.handback_store_reply_pending = false;
                n.daemon_handback_reply_pending = true;
            }
            Action::LoseHandbackStoreReply => {
                n.handback_store_reply_pending = false;
                n.faults.fire(Fault::HandbackStore);
            }
            Action::DaemonHandbackReply => n.daemon_handback_reply_pending = false,
            Action::LoseDaemonHandbackReply => {
                n.daemon_handback_reply_pending = false;
                n.faults.fire(Fault::HandbackReply);
            }
            Action::CacheLocalResult => {
                n.local_result_needs_cache = false;
                n.local_cached = true;
                n.local_reply_pending = true;
            }
            Action::LocalHandbackReply => {
                n.local_reply_pending = false;
                n.local_done = true;
            }
            Action::LoseLocalHandbackReply => {
                n.local_reply_pending = false;
                n.faults.fire(Fault::LocalHandback);
            }
            Action::LocalHandback => {
                if s.local_cached {
                    n.local_reply_pending = true;
                    return Some(n);
                }
                // Request 2 is a new ID, so request 1's daemon binding does not
                // force this attempt onto the daemon route.
                if s.daemon_request_id == Some(2) {
                    return None;
                }
                n.local_request_id = Some(2);
                let mut journal = crate::relay::RelaySnapshot::new("child".into());
                for text in s.handbacks.values() {
                    journal
                        .recorded_handbacks
                        .push(crate::subagent::SubagentHandback {
                            command_id: "turn".into(),
                            message: text.to_string(),
                            recorded_at_ms: 0,
                        });
                }
                let request = crate::subagent::SubagentHandback {
                    command_id: "turn".into(),
                    message: "2".into(),
                    recorded_at_ms: 0,
                };
                if record_local_handback(&journal, &request, false).admission
                    == HandbackAdmission::Record
                {
                    n.handbacks.insert(1, 2);
                }
                n.local_result_needs_cache = true;
            }
            Action::End => n.ended = true,
            Action::ReminderReply => {
                if reminder_submission(true, false, false, false, None)
                    != ReminderSubmission::RecordReminder
                {
                    return None;
                }
                n.reminder_reply_pending = false;
                n.reminder_record_pending = true;
            }
            Action::RecordReminder => {
                n.reminder_record_pending = false;
                n.reminder_sent = true;
                n.reminder_store_reply_pending = true;
            }
            Action::ReminderStoreReply => n.reminder_store_reply_pending = false,
            Action::LoseReminderStoreReply => {
                n.reminder_store_reply_pending = false;
                n.faults.fire(Fault::ReminderStore);
                n.daemon_observed = false;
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
            Action::LoseReminderReply => {
                if reminder_submission(false, false, true, false, None) != ReminderSubmission::Retry
                {
                    return None;
                }
                n.reminder_reply_pending = false;
                n.faults.fire(Fault::Reminder);
            }
            Action::ReminderHandback => {
                n.reminder_running = false;
                n.reminder_resolved = true;
                n.reminder_handback = true;
                n.daemon_handback = Some(1);
            }
            Action::ReminderFallback => {
                n.reminder_running = false;
                n.reminder_resolved = true;
            }
            Action::NotNews => {
                let image = ChildFinishImage {
                    report_fact: Some(ReportFact::NotNews),
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::Settled) {
                    return None;
                }
                // A closed parent terminates the scenario. Earlier states
                // already checked all safety properties, so its remaining
                // durable details do not affect any successor.
                n = self.init_states().pop().expect("one initial scenario");
                n.ended = true;
                n.not_news = true;
            }
            Action::PeerBegin => {
                let facts = LocalTurnFacts {
                    busy: false,
                    review_open: false,
                    unfinished: false,
                    handback_required: true,
                    has_handback: !s.handbacks.is_empty(),
                    resumed_message: false,
                    empty_mailbox_wake: false,
                };
                if !matches!(local_finish_decision(&facts), LocalFinish::Report { .. }) {
                    return None;
                }
                n.peer_attempted = true;
                n.peer_inflight = true;
            }
            Action::PeerLostBeforeAccept | Action::PeerRefusal => {
                n.peer_inflight = false;
                let outcome = if a == Action::PeerRefusal {
                    PeerOutcome::NotAccepted
                } else {
                    PeerOutcome::LostAck
                };
                let (_, effects) = peer_finish_step(&PeerFinishState::Submitted, outcome);
                assert!(effects.is_empty());
            }
            Action::PeerAccept => {
                n.peer_received = true;
                n.peer_accepted = self.mutant != Mutant::ReceiptWithoutAcceptance;
                n.peer_report = s.handbacks.get(&1).copied();
                if !n.parent_keys.contains_key(&1) {
                    n.parent_keys.insert(1, 1);
                    n.parent_commands.insert(1, 1);
                    n.parent_turn_started = true;
                    n.parent_turn_ended = false;
                    n.deliveries += 1;
                }
            }
            Action::PeerLostAck => {
                n.peer_inflight = false;
                let (state, effects) =
                    peer_finish_step(&PeerFinishState::Submitted, PeerOutcome::LostAck);
                assert_eq!(state, PeerFinishState::Deferred(PeerDeferral::Unknown));
                assert!(effects.is_empty());
                n.faults.fire(Fault::Peer);
            }
            Action::PeerReply => {
                n.peer_inflight = false;
                let (_, effects) =
                    peer_finish_step(&PeerFinishState::Submitted, PeerOutcome::Accepted(1));
                n.receipt_write_succeeded = true;
                if effects.contains(&PeerEffect::RecordReceipt(1))
                    && self.mutant != Mutant::DropReceipt
                {
                    n.receipts.insert(1, 1);
                }
            }
            Action::Reconcile => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    review_open: false,
                    handback_queued: false,
                    reminder_turn: s.reminder_resolved && !s.reminder_judged,
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::EnqueueReport)
                    || settle_child_step(&image).contains(&ChildEffect::Remind)
                {
                    return None;
                }
                n.reconciled_after_eviction = s.evicted;
                if self.mutant == Mutant::SplitTransaction && !s.marked {
                    n.marked = true;
                    n.settlement_reply_pending = true;
                    return Some(n);
                }
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    reported_finish: s.marked.then(identity),
                    confirmed_ordinal: s.receipts.get(&1).map(|x| u64::from(*x)),
                    unanswered: s.unanswered && self.mutant != Mutant::CountDiscardedAdvice,
                    peer_possible: true,
                    plain_exists: s.plain,
                    correction_exists: s.correction,
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                if settle_child_step(&image).contains(&ChildEffect::MarkNoticed) {
                    n.noticed = true;
                }
                match settlement_plan(&image, &identity()) {
                    SettlementPlan::Skip(_) => return None,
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
                        if matches!(
                            apply_row(
                                &row,
                                RowEvent::PeerAccepted {
                                    command_id: "plain".into(),
                                    ordinal
                                }
                            ),
                            RowDecision::Accepted { .. }
                        ) {
                            n.plain = true;
                            n.marked = true;
                            n.settlement_reply_pending = true;
                        }
                    }
                    SettlementPlan::InsertPending { key } => {
                        let key = if self.mutant == Mutant::CollapseCorrectionKeys {
                            "plain"
                        } else {
                            key.as_str()
                        };
                        n.plain = key == "plain";
                        n.correction = key == "correction";
                        n.pending = true;
                        n.marked = true;
                        n.settlement_reply_pending = true;
                        n.daemon_report =
                            s.daemon_handback.or_else(|| s.handbacks.get(&1).copied());
                    }
                }
            }
            Action::BeginDeliveryAttempt => {
                let row = OutboxRow {
                    accepted: false,
                    failure: None,
                    accepted_command_id: None,
                    accepted_ordinal: None,
                    attempt_id: s.attempt_written.then(|| "attempt".into()),
                    attempt_command_id: s.attempt_written.then(|| "command".into()),
                    uncertain_reason: None,
                };
                if !matches!(
                    apply_row(
                        &row,
                        RowEvent::BeginAttempt {
                            attempt_id: "attempt".into(),
                            command_id: "command".into()
                        }
                    ),
                    RowDecision::BeginAttempt { .. }
                ) {
                    return None;
                }
                n.attempt_written = true;
                n.attempt_reply_pending = true;
            }
            Action::AttemptReply => {
                n.attempt_reply_pending = false;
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
                n.attempt_reply_pending = false;
                n.faults.fire(Fault::Attempt);
                n.outbox_wait_sweep = true;
            }
            Action::Deliver => {
                n.attempt_ready = false;
                n.outbox_reply_pending = true;
                let key = if s.correction { 2 } else { 1 };
                if !n.parent_keys.contains_key(&key) && !n.parent_commands.contains_key(&key) {
                    n.parent_keys.insert(key, 1);
                    n.parent_commands.insert(key, 1);
                    n.parent_turn_started = true;
                    n.parent_turn_ended = false;
                    if s.unanswered && self.mutant != Mutant::CountDiscardedAdvice {
                        n.parent_told_unanswered = true;
                    }
                    if key == 1 {
                        n.deliveries += 1;
                    }
                }
            }
            Action::DeliveryReply => {
                n.outbox_reply_pending = false;
                n.receipt_write_pending = true;
            }
            Action::CommitDeliveryReceipt => {
                let row = OutboxRow {
                    accepted: false,
                    failure: None,
                    accepted_command_id: None,
                    accepted_ordinal: None,
                    attempt_id: s.attempt_written.then(|| "attempt".into()),
                    attempt_command_id: s.attempt_written.then(|| "command".into()),
                    uncertain_reason: None,
                };
                if !matches!(
                    apply_row(
                        &row,
                        RowEvent::Accepted {
                            attempt_id: "attempt".into(),
                            command_id: "command".into(),
                            ordinal: 1
                        }
                    ),
                    RowDecision::Accepted { .. }
                ) {
                    return None;
                }
                n.receipt_write_pending = false;
                n.receipt_reply_pending = true;
                n.pending = false;
            }
            Action::ReceiptReply => n.receipt_reply_pending = false,
            Action::LoseReceiptReply => {
                n.receipt_reply_pending = false;
                n.faults.fire(Fault::Receipt);
                n.daemon_observed = false;
            }
            Action::LoseDeliveryReply => {
                use crate::mailbox::delivery_machine::{
                    self as delivery, AttemptResult, DeliveryEffect, DeliveryEvent, DeliveryRow,
                };
                let key = if s.correction { "correction" } else { "plain" };
                let mut delivery = delivery::recover("parent", &[DeliveryRow { key: key.into() }]);
                delivery::step(
                    &mut delivery,
                    DeliveryEvent::Sweep {
                        attempt_id: "attempt".into(),
                    },
                );
                delivery::step(&mut delivery, DeliveryEvent::AttemptRecorded);
                if !delivery::step(
                    &mut delivery,
                    DeliveryEvent::AttemptResult(AttemptResult::Retry),
                )
                .iter()
                .any(|effect| matches!(effect, DeliveryEffect::Wait { .. }))
                {
                    return None;
                }
                n.outbox_reply_pending = false;
                n.faults.fire(Fault::Outbox);
                n.outbox_wait_sweep = true;
            }
            Action::OutboxSweep => n.outbox_wait_sweep = false,
            Action::Evict => {
                // Abstract the 512 newer mailbox deliveries and terminal
                // commands that evict both bounded retry windows.
                n.parent_keys.remove(&1);
                n.parent_commands.remove(&1);
                n.evicted = true;
            }
            Action::ParentEnd => n.parent_turn_ended = true,
            Action::CancelParentTurn => {
                n.parent_turn_ended = true;
                if self.mutant == Mutant::CancelDropsAccepted {
                    n.parent_keys.clear();
                    n.parent_commands.clear();
                }
            }
            Action::Park => {
                let report = if s.not_news {
                    ReportFact::NotNews
                } else if !s.ended {
                    ReportFact::NotFinished {
                        newer_or_active: false,
                    }
                } else if !s.marked {
                    ReportFact::Awaiting
                } else {
                    ReportFact::Told
                };
                let parent_wait = !super::park_gate_model::parent_ended(
                    !s.pending,
                    s.parent_turn_started,
                    !s.parent_turn_started,
                    s.parent_turn_ended,
                    !s.parent_turn_ended,
                    false,
                );
                let image = ChildFinishImage {
                    report_fact: Some(
                        if self.mutant == Mutant::ParkPending && report == ReportFact::Awaiting {
                            ReportFact::Told
                        } else {
                            report
                        },
                    ),
                    parent_wait: Some(parent_wait && self.mutant != Mutant::IgnoreParentWait),
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::Park) {
                    return None;
                }
                n.park_unsafe = !s.marked || !s.parent_turn_started || !s.parent_turn_ended;
                n.parked = true;
            }
            Action::LoadStaleNotice => n.stale_loaded = true,
            Action::StaleNoticeWrite => {
                n.marked = false;
                n.stale_written = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![
            Property::always("marker_and_row", |_, s: &State| {
                s.marked == (s.plain || s.correction)
            }),
            Property::always("park_after_report", |_, s: &State| !s.park_unsafe),
            Property::always("park_respects_peer_admission", |_, s: &State| {
                !s.parked || !s.peer_inflight
            }),
            Property::always(
                "accepted_peer_mail_survives_parent_cancellation",
                |_, s: &State| {
                    !s.peer_accepted
                        || s.evicted
                        || s.parent_keys.contains_key(&1)
                        || s.parent_commands.contains_key(&1)
                },
            ),
            Property::always("successful_peer_receipt_is_journaled", |_, s: &State| {
                !s.receipt_write_succeeded || s.receipts.contains_key(&1)
            }),
            Property::always("receipt_after_acceptance", |_, s: &State| {
                s.receipts.is_empty() || s.peer_accepted
            }),
            Property::always("terminal_settled", |m, s: &State| {
                s.not_news
                    || (s.parked
                        && s.marked
                        && !s.pending
                        && s.parent_turn_started
                        && (!s.unanswered || s.parent_told_unanswered))
                    || !crate::model_check::is_terminal(m, s)
            }),
        ];
        if self.allows_reminder() {
            props.push(Property::sometimes(
                "reminder_handback_reachable",
                |_, s: &State| s.reminder_handback && s.parked,
            ));
            props.push(Property::sometimes(
                "reminder_fallback_reachable",
                |_, s: &State| s.reminder_resolved && !s.reminder_handback && s.parked,
            ));
        }
        let required = self.required_faults();
        for action in Action::all() {
            for fault in action.required_faults() {
                if required & fault.bit() != 0
                    && !props
                        .iter()
                        .any(|property| property.name == fault_property(*fault).name)
                {
                    props.push(fault_property(*fault));
                }
            }
        }
        if self.parent_closes {
            props.push(Property::sometimes("not_news_reachable", |_, s: &State| {
                s.not_news
            }));
        }
        if !self.eviction {
            props.push(Property::always(
                "delivered_once_while_retained",
                |_, s: &State| s.deliveries <= 1,
            ));
        }
        if self.inspect_defects {
            props.push(Property::always("one_handback_text", |_, s: &State| {
                s.daemon_report.is_none()
                    || s.peer_report.is_none()
                    || s.daemon_report == s.peer_report
            }));
            props.push(Property::always("delivered_once", |_, s: &State| {
                !s.faults.fired(Fault::Peer) || !s.reconciled_after_eviction || s.deliveries <= 1
            }));
        }
        props
    }
}
#[test]
fn settlement_properties() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::None,
    };
    crate::model_check::assert_acyclic(&model);
    println!("cycle_elapsed={:?}", started.elapsed());
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

#[test]
fn settlement_properties_after_reminder() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Reminder,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::None,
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
#[ignore = "explores retention eviction interleavings"]
fn settlement_properties_with_retention_eviction() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: false,
        parent_closes: false,
        eviction: true,
        inspect_defects: false,
        mutant: Mutant::None,
    };
    crate::model_check::assert_acyclic(&model);
    println!("cycle_elapsed={:?}", started.elapsed());
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

// Defect tests need a counterexample and every applicable fault witness;
// they do not need to exhaust properties already checked by the base models.
fn defect_discoveries(model: &HandbackModel, defect: &'static str) -> stateright::HasDiscoveries {
    let required = model.required_faults();
    let mut names = std::collections::BTreeSet::from([defect]);
    for action in Action::all() {
        for fault in action.required_faults() {
            if required & fault.bit() != 0 {
                names.insert(fault_property(*fault).name);
            }
        }
    }
    stateright::HasDiscoveries::AllOf(names)
}

fn assert_fault_witnesses(checker: &impl Checker<HandbackModel>) {
    let required = checker.model().required_faults();
    for action in Action::all() {
        for fault in action.required_faults() {
            if required & fault.bit() != 0 {
                checker.assert_any_discovery(fault_property(*fault).name);
            }
        }
    }
}

// Known defect: #1808: daemon and local handbacks can produce different reports for one turn.
#[test]
fn known_defect_daemon_then_local_retry_can_use_two_reports() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::CrossRoute,
        unanswered: false,
        parent_closes: false,
        eviction: false,
        inspect_defects: true,
        mutant: Mutant::None,
    };
    let finish = defect_discoveries(&model, "one_handback_text");
    let checker = model
        .checker()
        .threads(2)
        .finish_when(finish)
        .spawn_bfs()
        .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!("{:?}", checker.assert_any_discovery("one_handback_text"));
    assert_fault_witnesses(&checker);
}

// Known defect: #1809: a lost peer acknowledgement can outlive both dedup windows.
#[test]
fn known_defect_lost_ack_after_retention_can_deliver_twice() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: false,
        parent_closes: false,
        eviction: true,
        inspect_defects: true,
        mutant: Mutant::None,
    };
    let finish = defect_discoveries(&model, "delivered_once");
    let checker = model
        .checker()
        .threads(2)
        .finish_when(finish)
        .spawn_bfs()
        .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!("{:?}", checker.assert_any_discovery("delivered_once"));
    assert_fault_witnesses(&checker);
}

#[test]
fn split_marker_and_outbox_transactions_mutant() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::SplitTransaction,
    };
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!("{:?}", checker.assert_any_discovery("marker_and_row"));
}

#[test]
#[ignore = "the full settlement graph is covered by a narrower stale-writer scenario"]
fn noticed_writer_reads_outside_serialized_transaction_mutant() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::StaleNotice,
    };
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!("{:?}", checker.assert_any_discovery("marker_and_row"));
}

#[test]
fn local_finish_releases_admission_before_receipt_mutant() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::NoPeerAdmission,
    };
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("park_respects_peer_admission")
    );
}

#[test]
fn correction_reuses_plain_key_mutant() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::CollapseCorrectionKeys,
    };
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!("{:?}", checker.assert_any_discovery("terminal_settled"));
}
#[test]
fn discarded_report_counts_as_prior_advice_mutant() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::CountDiscardedAdvice,
    };
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!("{:?}", checker.assert_any_discovery("terminal_settled"));
}

#[test]
fn cancelled_parent_turn_discards_accepted_report_mutant() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::CancelDropsAccepted,
    };
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("accepted_peer_mail_survives_parent_cancellation")
    );
}

#[test]
fn successful_peer_acceptance_drops_receipt_mutant() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::DropReceipt,
    };
    let checker = model.checker().threads(2).spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("successful_peer_receipt_is_journaled")
    );
}

#[test]
fn pending_report_is_treated_as_told_mutant() {
    let checker = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::ParkPending,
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
    println!("{:?}", checker.assert_any_discovery("park_after_report"));
}
#[test]
fn park_ignores_parent_wait_mutant() {
    let checker = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::IgnoreParentWait,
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
    println!("{:?}", checker.assert_any_discovery("park_after_report"));
}

#[test]
fn reminder_that_makes_no_progress_mutant() {
    let checker = HandbackModel {
        scenario: Scenario::Reminder,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::ReminderStalls,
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
    println!("{:?}", checker.assert_any_discovery("terminal_settled"));
}

#[test]
fn peer_reports_acceptance_without_parent_accepting_mutant() {
    let checker = HandbackModel {
        scenario: Scenario::Peer,
        unanswered: true,
        parent_closes: false,
        eviction: false,
        inspect_defects: false,
        mutant: Mutant::ReceiptWithoutAcceptance,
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
        checker.assert_any_discovery("receipt_after_acceptance")
    );
}

#[test]
#[ignore = "explores the complete handback composition"]
fn settlement_properties_full_composition() {
    let started = std::time::Instant::now();
    let model = HandbackModel {
        scenario: Scenario::Full,
        unanswered: true,
        parent_closes: true,
        eviction: true,
        inspect_defects: false,
        mutant: Mutant::None,
    };
    crate::model_check::assert_acyclic(&model);
    println!("cycle_elapsed={:?}", started.elapsed());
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

// This narrower scenario begins after the durable parent record has gone. It
// has no peer, reminder, outbox, or store request: the only decision is how
// the coordinator settles the supplied NotNews fact.
mod parent_gone {
    use super::*;

    #[derive(Clone, Debug, Hash, PartialEq, Eq)]
    struct Image {
        faults: FaultBudget,
        daemon_up: bool,
        worker_up: bool,
        settled: bool,
    }

    macro_rules! closure_actions {
        ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
            #[derive(Clone, Debug, PartialEq, Eq)]
            enum CloseAction { $($action),* }
            impl CloseAction {
                fn all() -> &'static [Self] { &[$(Self::$action),*] }
                fn required_faults(&self) -> &'static [Fault] {
                    match self { $(Self::$action => &[$(Fault::$fault),*]),* }
                }
            }
        };
    }
    closure_actions! {
        CrashDaemon => [DaemonCrash],
        RestartDaemon => [],
        CrashWorker => [WorkerCrash],
        RestartWorker => [],
        Observe => [],
    }

    struct ParentGone {
        wrong_fact: bool,
    }
    impl ParentGone {
        fn required_faults() -> u64 {
            CloseAction::all()
                .iter()
                .flat_map(CloseAction::required_faults)
                .fold(0, |mask, fault| mask | fault.bit())
        }
        fn image(&self) -> ChildFinishImage {
            ChildFinishImage {
                report_fact: Some(if self.wrong_fact {
                    ReportFact::Awaiting
                } else {
                    ReportFact::NotNews
                }),
                ..Default::default()
            }
        }
    }
    impl Model for ParentGone {
        type State = Image;
        type Action = CloseAction;
        fn init_states(&self) -> Vec<Image> {
            let required = Self::required_faults();
            vec![Image {
                faults: FaultBudget::new(required, required),
                daemon_up: true,
                worker_up: true,
                settled: false,
            }]
        }
        fn actions(&self, s: &Image, out: &mut Vec<CloseAction>) {
            if s.daemon_up && s.faults.available(Fault::DaemonCrash) {
                out.push(CloseAction::CrashDaemon);
            }
            if !s.daemon_up {
                out.push(CloseAction::RestartDaemon);
            }
            if s.worker_up && s.faults.available(Fault::WorkerCrash) {
                out.push(CloseAction::CrashWorker);
            }
            if !s.worker_up {
                out.push(CloseAction::RestartWorker);
            }
            if s.daemon_up && !s.settled {
                out.push(CloseAction::Observe);
            }
        }
        fn next_state(&self, s: &Image, action: CloseAction) -> Option<Image> {
            let mut n = s.clone();
            match action {
                CloseAction::CrashDaemon => {
                    n.daemon_up = false;
                    n.settled = false;
                    n.faults.fire(Fault::DaemonCrash);
                }
                CloseAction::RestartDaemon => {
                    n.daemon_up = true;
                    n.settled = recover(&self.image()).contains(&ChildEffect::Settled);
                }
                CloseAction::CrashWorker => {
                    n.worker_up = false;
                    n.faults.fire(Fault::WorkerCrash);
                }
                CloseAction::RestartWorker => n.worker_up = true,
                CloseAction::Observe => {
                    if !settle_child_step(&self.image()).contains(&ChildEffect::Settled) {
                        return None;
                    }
                    n.settled = true;
                }
            }
            Some(n)
        }
        fn properties(&self) -> Vec<Property<Self>> {
            let mut properties = vec![
                Property::always("parent_gone_settles", |m, s: &Image| {
                    s.settled && s.daemon_up && s.worker_up
                        || !crate::model_check::is_terminal(m, s)
                }),
                Property::sometimes("not_news_reachable", |_, s: &Image| s.settled),
            ];
            for action in CloseAction::all() {
                for fault in action.required_faults() {
                    let property = match fault {
                        Fault::DaemonCrash => {
                            Property::sometimes("daemon_crash_reachable", |_, s: &Image| {
                                s.faults.fired(Fault::DaemonCrash)
                            })
                        }
                        Fault::WorkerCrash => {
                            Property::sometimes("worker_crash_reachable", |_, s: &Image| {
                                s.faults.fired(Fault::WorkerCrash)
                            })
                        }
                        _ => unreachable!("closure scenario uses no requests"),
                    };
                    properties.push(property);
                }
            }
            properties
        }
    }
    #[test]
    fn parent_gone_settles_across_restarts() {
        let started = std::time::Instant::now();
        let model = ParentGone { wrong_fact: false };
        crate::model_check::assert_acyclic(&model);
        let checker = model.checker().spawn_bfs().join();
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
    fn parent_gone_is_treated_as_awaiting_mutant() {
        let checker = ParentGone { wrong_fact: true }.checker().spawn_bfs().join();
        crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
        println!(
            "model_metrics states={} unique={}",
            checker.state_count(),
            checker.unique_state_count()
        );
        checker.assert_any_discovery("parent_gone_settles");
    }
}
