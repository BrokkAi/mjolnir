//! Same-turn finish identities and overlapping reconciliation snapshots.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::subagent::{
    ReportState,
    status::{self, Progress, ReportView},
};
use stateright::{Checker, Model, Property};

#[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
enum Reply {
    OriginalCommit,
    FailedQuery,
    OriginalQuery,
    FailedCommit,
    Reconcile(bool),
    RecoveryQuery,
}
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    // Store and worker facts survive both crashes.
    plain_a: bool,
    marker_b: bool,
    unparked: bool,
    unanswered: bool,
    reconciled: bool,
    unanswered_told: bool,
    // The coordinator's workflow, captured projections, and in-flight replies
    // are volatile. Recovery rebuilds them from the surviving facts.
    daemon_up: bool,
    worker_up: bool,
    needs_recovery: bool,
    aborted: bool,
    phase: u8,
    captured_failed: bool,
    captured_original: bool,
    reply: Option<Reply>,
}
macro_rules! marker_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
marker_actions! {
    CrashDaemon => [DaemonCrash], RestartDaemon => [],
    CrashWorker => [WorkerCrash], RestartWorker => [],
    CommitOriginal => [MarkerOriginalCommit],
    CaptureFailedWake => [MarkerFailedQuery],
    Unpark => [], MessageBecomesUnanswered => [],
    CaptureOriginal => [MarkerOriginalQuery],
    CommitFailedWake => [MarkerFailedCommit],
    ReconcileOriginal => [MarkerReconcile],
    RecoveryRead => [MarkerRecoveryQuery],
    Reply => [], LoseReply => [],
}
struct MarkerModel;
fn identity(wake_failed: bool) -> crate::subagent::SubagentFinishIdentity {
    let progress = Progress {
        finished_span: Some((1, 7)),
        last_completed_ordinal: Some(7),
        report: &ReportState::Fallback,
        awaited_ordinal: None,
        answer: None,
        waiting_for_worker: false,
        failure: None,
        wake_error: wake_failed,
        report_view: ReportView::Unloaded,
    };
    status::finish_identity(
        if wake_failed { "failed" } else { "completed" },
        None,
        &progress,
    )
}
fn reply_fault(reply: Reply) -> Fault {
    match reply {
        Reply::OriginalCommit => Fault::MarkerOriginalCommit,
        Reply::FailedQuery => Fault::MarkerFailedQuery,
        Reply::OriginalQuery => Fault::MarkerOriginalQuery,
        Reply::FailedCommit => Fault::MarkerFailedCommit,
        Reply::Reconcile(_) => Fault::MarkerReconcile,
        Reply::RecoveryQuery => Fault::MarkerRecoveryQuery,
    }
}
impl MarkerModel {
    fn required_faults() -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
    fn recover_phase(s: &State) -> Option<u8> {
        let image = ChildFinishImage {
            completed_ordinal: 7,
            ..Default::default()
        };
        if !recover(&image).contains(&ChildEffect::EnqueueReport) {
            return None;
        }
        if !s.plain_a {
            Some(0)
        } else if !s.unparked {
            Some(1)
        } else if s.marker_b {
            Some(if s.captured_original { 6 } else { 4 })
        } else if !s.captured_failed {
            None
        } else if !s.unanswered {
            Some(3)
        } else if !s.captured_original {
            Some(4)
        } else {
            Some(5)
        }
    }
}
impl Model for MarkerModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Self::required_faults();
        vec![State {
            faults: FaultBudget::new(required, required),
            plain_a: false,
            marker_b: false,
            unparked: false,
            unanswered: false,
            reconciled: false,
            unanswered_told: false,
            daemon_up: true,
            worker_up: true,
            needs_recovery: false,
            aborted: false,
            phase: 0,
            captured_failed: false,
            captured_original: false,
            reply: None,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.reconciled || s.aborted {
            if !s.daemon_up {
                out.push(Action::RestartDaemon);
            }
            if !s.worker_up {
                out.push(Action::RestartWorker);
            }
            return;
        }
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
        if !s.daemon_up {
            return;
        }
        if let Some(reply) = s.reply {
            out.push(Action::Reply);
            if s.faults.available(reply_fault(reply)) {
                out.push(Action::LoseReply);
            }
            return;
        }
        if s.needs_recovery {
            out.push(Action::RecoveryRead);
            return;
        }
        match s.phase {
            0 => out.push(Action::CommitOriginal),
            1 if s.worker_up => out.push(Action::CaptureFailedWake),
            2 => out.push(Action::Unpark),
            3 => out.push(Action::MessageBecomesUnanswered),
            4 if s.worker_up => out.push(Action::CaptureOriginal),
            5 => out.push(Action::CommitFailedWake),
            6 => out.push(Action::ReconcileOriginal),
            _ => {}
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.needs_recovery = true;
                n.reply = None;
                n.captured_failed = false;
                n.captured_original = false;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::CommitOriginal => {
                let image = ChildFinishImage {
                    plain_key: "a".into(),
                    correction_key: "ac".into(),
                    ..Default::default()
                };
                if !matches!(
                    settlement_plan(&image, &identity(false)),
                    SettlementPlan::InsertPending { .. }
                ) {
                    return None;
                }
                n.plain_a = true;
                n.reply = Some(Reply::OriginalCommit);
            }
            Action::CaptureFailedWake => n.reply = Some(Reply::FailedQuery),
            Action::Unpark => {
                n.unparked = true;
                n.phase = 3;
            }
            Action::MessageBecomesUnanswered => {
                n.unanswered = true;
                n.phase = 4;
            }
            Action::CaptureOriginal => n.reply = Some(Reply::OriginalQuery),
            Action::CommitFailedWake => {
                let image = ChildFinishImage {
                    reported_finish: Some(identity(false)),
                    plain_key: "b".into(),
                    correction_key: "bc".into(),
                    ..Default::default()
                };
                if !matches!(
                    settlement_plan(&image, &identity(true)),
                    SettlementPlan::InsertPending { .. }
                ) {
                    return None;
                }
                n.marker_b = true;
                n.reply = Some(Reply::FailedCommit);
            }
            Action::ReconcileOriginal => {
                let image = ChildFinishImage {
                    reported_finish: Some(identity(true)),
                    plain_exists: s.plain_a,
                    unanswered: s.unanswered,
                    peer_possible: true,
                    plain_key: "a".into(),
                    correction_key: "ac".into(),
                    ..Default::default()
                };
                let told = matches!(
                    settlement_plan(&image, &identity(false)),
                    SettlementPlan::InsertPending { .. }
                );
                n.reply = Some(Reply::Reconcile(told));
            }
            Action::RecoveryRead => n.reply = Some(Reply::RecoveryQuery),
            Action::Reply => {
                n.reply = None;
                match s.reply? {
                    Reply::OriginalCommit => n.phase = 1,
                    Reply::FailedQuery => {
                        n.captured_failed = true;
                        n.phase = 2;
                    }
                    Reply::OriginalQuery => {
                        n.captured_original = true;
                        n.phase = if s.marker_b { 6 } else { 5 };
                    }
                    Reply::FailedCommit => n.phase = 6,
                    Reply::Reconcile(told) => {
                        n.reconciled = true;
                        n.unanswered_told = told;
                    }
                    Reply::RecoveryQuery => {
                        n.needs_recovery = false;
                        match Self::recover_phase(s) {
                            Some(phase) => n.phase = phase,
                            None => n.aborted = true,
                        }
                    }
                }
            }
            Action::LoseReply => {
                let reply = s.reply?;
                n.reply = None;
                n.faults.fire(reply_fault(reply));
                if matches!(
                    reply,
                    Reply::OriginalCommit | Reply::FailedCommit | Reply::Reconcile(_)
                ) {
                    n.needs_recovery = true;
                }
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![
            Property::always("unanswered_not_dropped", |_, s: &State| {
                !s.reconciled || s.unanswered_told
            }),
            Property::always("marker_differs_with_old_row", |_, s: &State| {
                !(s.plain_a && s.marker_b)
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
                    Fault::MarkerOriginalCommit => {
                        Property::sometimes("original_commit_reply_loss", |_, s: &State| {
                            s.faults.fired(Fault::MarkerOriginalCommit)
                        })
                    }
                    Fault::MarkerFailedQuery => {
                        Property::sometimes("failed_query_reply_loss", |_, s: &State| {
                            s.faults.fired(Fault::MarkerFailedQuery)
                        })
                    }
                    Fault::MarkerOriginalQuery => {
                        Property::sometimes("original_query_reply_loss", |_, s: &State| {
                            s.faults.fired(Fault::MarkerOriginalQuery)
                        })
                    }
                    Fault::MarkerFailedCommit => {
                        Property::sometimes("failed_commit_reply_loss", |_, s: &State| {
                            s.faults.fired(Fault::MarkerFailedCommit)
                        })
                    }
                    Fault::MarkerReconcile => {
                        Property::sometimes("reconcile_reply_loss", |_, s: &State| {
                            s.faults.fired(Fault::MarkerReconcile)
                        })
                    }
                    Fault::MarkerRecoveryQuery => {
                        Property::sometimes("recovery_query_reply_loss", |_, s: &State| {
                            s.faults.fired(Fault::MarkerRecoveryQuery)
                        })
                    }
                    _ => unreachable!("fault is not used in marker scenario"),
                });
            }
        }
        props
    }
}
// #1810: a conditional same-ordinal marker replacement can skip a stale correction.
#[test]
fn same_ordinal_marker_replacement_can_skip_a_stale_correction() {
    let started = std::time::Instant::now();
    let model = MarkerModel;
    crate::model_check::assert_acyclic(&model);
    let required: std::collections::BTreeSet<_> = model
        .properties()
        .into_iter()
        .filter(|property| property.expectation == stateright::Expectation::Sometimes)
        .map(|property| property.name)
        .chain(["marker_differs_with_old_row", "unanswered_not_dropped"])
        .collect();
    let checker = model
        .checker()
        .finish_when(stateright::HasDiscoveries::AllOf(required.clone()))
        .spawn_bfs()
        .join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    for property in required {
        println!("{:?}", checker.assert_any_discovery(property));
    }
}
