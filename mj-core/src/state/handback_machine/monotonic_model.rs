//! Stale turn observations against serialized settlement writes.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::subagent::SubagentFinishIdentity;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    // Store records and the worker's latest turn survive either crash.
    noticed: u8,
    reported: u8,
    worker_latest: u8,
    // Pending writers and query/store replies are daemon-owned volatile state.
    daemon_up: bool,
    worker_up: bool,
    observed: bool,
    needs_recovery: bool,
    query_reply: Option<u8>,
    mark_pending: [bool; 2],
    enqueue_pending: [bool; 2],
    mark_reply: Option<u8>,
    enqueue_reply: Option<u8>,
    notice_regressed: bool,
    report_regressed: bool,
}
macro_rules! monotonic_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
monotonic_actions! {
    CrashDaemon => [DaemonCrash], RestartDaemon => [],
    CrashWorker => [WorkerCrash], RestartWorker => [],
    QueryWorker => [Query], QueryReply => [], LoseQueryReply => [],
    MarkOld => [NoticeOld], MarkNew => [NoticeNew], MarkReply => [], LoseMarkReply => [],
    EnqueueOld => [SettlementOld], EnqueueNew => [SettlementNew], EnqueueReply => [], LoseEnqueueReply => [],
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    IgnoreNewerNotice,
    IgnoreNewerReport,
    DropRecovery,
}
struct MonotonicModel {
    mutant: Mutant,
}
fn identity(ordinal: u8) -> SubagentFinishIdentity {
    SubagentFinishIdentity::Turn {
        start_position: u64::from(ordinal),
        completed_ordinal: u64::from(ordinal),
        state: "completed".into(),
    }
}
fn notice_fault(ordinal: u8) -> Fault {
    if ordinal == 1 {
        Fault::NoticeOld
    } else {
        Fault::NoticeNew
    }
}
fn settlement_fault(ordinal: u8) -> Fault {
    if ordinal == 1 {
        Fault::SettlementOld
    } else {
        Fault::SettlementNew
    }
}
impl MonotonicModel {
    fn required_faults() -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
}
impl Model for MonotonicModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Self::required_faults();
        vec![State {
            faults: FaultBudget::new(required, required),
            noticed: 0,
            reported: 0,
            worker_latest: 2,
            daemon_up: true,
            worker_up: true,
            observed: true,
            needs_recovery: false,
            query_reply: None,
            mark_pending: [true; 2],
            enqueue_pending: [true; 2],
            mark_reply: None,
            enqueue_reply: None,
            notice_regressed: false,
            report_regressed: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.daemon_up && s.faults.available(Fault::DaemonCrash) {
            out.push(Action::CrashDaemon);
        }
        if !s.daemon_up {
            out.push(Action::RestartDaemon);
        }
        if s.worker_up && s.faults.available(Fault::WorkerCrash) {
            out.push(Action::CrashWorker);
        }
        if !s.worker_up {
            out.push(Action::RestartWorker);
        }
        if s.daemon_up && s.worker_up && !s.observed && s.query_reply.is_none() {
            out.push(Action::QueryWorker);
        }
        if s.daemon_up && s.query_reply.is_some() {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::Query) {
                out.push(Action::LoseQueryReply);
            }
        }
        if s.daemon_up && s.observed && s.mark_reply.is_none() {
            if s.mark_pending[0] {
                out.push(Action::MarkOld);
            }
            if s.mark_pending[1] {
                out.push(Action::MarkNew);
            }
        }
        if s.daemon_up && s.mark_reply.is_some() {
            out.push(Action::MarkReply);
            if s.faults.available(notice_fault(s.mark_reply.unwrap())) {
                out.push(Action::LoseMarkReply);
            }
        }
        if s.daemon_up && s.observed && s.enqueue_reply.is_none() {
            if s.enqueue_pending[0] {
                out.push(Action::EnqueueOld);
            }
            if s.enqueue_pending[1] {
                out.push(Action::EnqueueNew);
            }
        }
        if s.daemon_up && s.enqueue_reply.is_some() {
            out.push(Action::EnqueueReply);
            if s.faults
                .available(settlement_fault(s.enqueue_reply.unwrap()))
            {
                out.push(Action::LoseEnqueueReply);
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.observed = false;
                n.needs_recovery = true;
                n.query_reply = None;
                n.mark_pending = [false; 2];
                n.enqueue_pending = [false; 2];
                n.mark_reply = None;
                n.enqueue_reply = None;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::QueryWorker => n.query_reply = Some(s.worker_latest),
            Action::QueryReply => {
                let ordinal = s.query_reply?;
                let image = ChildFinishImage {
                    completed_ordinal: ordinal.into(),
                    noticed_turn: (s.noticed > 0).then_some(s.noticed.into()),
                    ..Default::default()
                };
                let effects = recover(&image);
                n.query_reply = None;
                n.observed = true;
                if self.mutant != Mutant::DropRecovery {
                    n.mark_pending[usize::from(ordinal - 1)] =
                        effects.contains(&ChildEffect::MarkNoticed);
                    n.enqueue_pending[usize::from(ordinal - 1)] =
                        effects.contains(&ChildEffect::EnqueueReport);
                    n.needs_recovery = false;
                }
            }
            Action::LoseQueryReply => {
                n.query_reply = None;
                n.faults.fire(Fault::Query);
            }
            Action::MarkOld | Action::MarkNew => {
                let ordinal = if action == Action::MarkOld { 1 } else { 2 };
                n.mark_pending[usize::from(ordinal - 1)] = false;
                let image = ChildFinishImage {
                    noticed_turn: (s.noticed > 0).then_some(s.noticed.into()),
                    completed_ordinal: ordinal.into(),
                    ..Default::default()
                };
                if self.mutant == Mutant::IgnoreNewerNotice
                    || settle_child_step(&image).contains(&ChildEffect::MarkNoticed)
                {
                    n.notice_regressed |= ordinal < s.noticed;
                    n.noticed = ordinal;
                }
                n.mark_reply = Some(ordinal);
            }
            Action::MarkReply => n.mark_reply = None,
            Action::LoseMarkReply => {
                let ordinal = s.mark_reply?;
                n.mark_reply = None;
                n.mark_pending[usize::from(ordinal - 1)] = true;
                n.faults.fire(notice_fault(ordinal));
            }
            Action::EnqueueOld | Action::EnqueueNew => {
                let ordinal = if action == Action::EnqueueOld { 1 } else { 2 };
                n.enqueue_pending[usize::from(ordinal - 1)] = false;
                let image = ChildFinishImage {
                    reported_finish: (s.reported > 0).then(|| identity(s.reported)),
                    newer: newer_finish(
                        (s.reported > 0).then(|| identity(s.reported)).as_ref(),
                        &identity(ordinal),
                    ) && self.mutant != Mutant::IgnoreNewerReport,
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                if !matches!(
                    settlement_plan(&image, &identity(ordinal)),
                    SettlementPlan::Skip(_)
                ) {
                    n.report_regressed |= ordinal < s.reported;
                    n.reported = ordinal;
                }
                n.enqueue_reply = Some(ordinal);
            }
            Action::EnqueueReply => n.enqueue_reply = None,
            Action::LoseEnqueueReply => {
                let ordinal = s.enqueue_reply?;
                n.enqueue_reply = None;
                n.enqueue_pending[usize::from(ordinal - 1)] = true;
                n.faults.fire(settlement_fault(ordinal));
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![
            Property::always("noticed_turn_never_decreases", |_, s: &State| {
                !s.notice_regressed
            }),
            Property::always("reported_finish_never_decreases", |_, s: &State| {
                !s.report_regressed
            }),
            Property::always("writes_settle", |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || (!s.needs_recovery
                        && s.mark_pending == [false; 2]
                        && s.enqueue_pending == [false; 2])
            }),
        ];
        for action in Action::all() {
            for fault in action.required_faults() {
                props.push(match fault {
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
                    Fault::NoticeOld => {
                        Property::sometimes("old_notice_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::NoticeOld)
                        })
                    }
                    Fault::NoticeNew => {
                        Property::sometimes("new_notice_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::NoticeNew)
                        })
                    }
                    Fault::SettlementOld => Property::sometimes(
                        "old_settlement_reply_loss_reachable",
                        |_, s: &State| s.faults.fired(Fault::SettlementOld),
                    ),
                    Fault::SettlementNew => Property::sometimes(
                        "new_settlement_reply_loss_reachable",
                        |_, s: &State| s.faults.fired(Fault::SettlementNew),
                    ),
                    _ => unreachable!("fault is not used by monotonic scenario"),
                });
            }
        }
        props
    }
}
#[test]
fn stale_turn_writes_do_not_regress_progress() {
    let started = std::time::Instant::now();
    let model = MonotonicModel {
        mutant: Mutant::None,
    };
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
macro_rules! monotonic_mutant {
    ($name:ident, $mutant:ident, $property:literal) => {
        #[test]
        fn $name() {
            let started = std::time::Instant::now();
            let checker = MonotonicModel {
                mutant: Mutant::$mutant,
            }
            .checker()
            .spawn_bfs()
            .join();
            crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
            println!(
                "model_metrics states={} unique={} elapsed={:?}",
                checker.state_count(),
                checker.unique_state_count(),
                started.elapsed()
            );
            println!("{:?}", checker.assert_any_discovery($property));
        }
    };
}
monotonic_mutant!(
    older_notice_replaces_newer_mutant,
    IgnoreNewerNotice,
    "noticed_turn_never_decreases"
);
monotonic_mutant!(
    older_report_replaces_newer_mutant,
    IgnoreNewerReport,
    "reported_finish_never_decreases"
);
monotonic_mutant!(
    recovery_drops_latest_write_mutant,
    DropRecovery,
    "writes_settle"
);
