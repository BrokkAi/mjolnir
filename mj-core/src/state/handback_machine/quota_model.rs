//! Handback recording and quota retry withdrawal share one journal transition.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::activity::verdict::CompletionEvidence;
use crate::assessment::TurnAssessment;
use crate::continuation::{GeneratedPrompt, QuotaRecovery};
use crate::relay::{QueuedRelayPrompt, RelaySnapshot};
use crate::subagent::SubagentHandback;
use stateright::{Checker, Model, Property};
use std::sync::Arc;

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    recorded: bool,
    record_count: u8,
    caller_done: bool,
    cached_result: bool,
    result_needs_cache: bool,
    handback_reply: bool,
    daemon_up: bool,
    worker_up: bool,
    daemon_ready: bool,
    query_reply: Option<bool>,
    turn_ended: bool,
    retry_queued: bool,
    deadline_armed: bool,
}
macro_rules! quota_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
quota_actions! {
    Handback => [LocalHandback],
    CacheResult => [],
    HandbackReply => [],
    LoseHandbackReply => [],
    CrashDaemon => [DaemonCrash],
    RestartDaemon => [],
    CrashWorker => [WorkerCrash],
    RestartWorker => [],
    EndTurn => [],
    QueryWorker => [Query],
    QueryReply => [],
    LoseQueryReply => [],
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    LeaveQueuedRetry,
    LeaveRetryDeadline,
    ChangeRetryIdentity,
}
struct QuotaModel {
    mutant: Mutant,
}
impl Model for QuotaModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit());
        vec![State {
            faults: FaultBudget::new(required, required),
            recorded: false,
            record_count: 0,
            caller_done: false,
            cached_result: false,
            result_needs_cache: false,
            handback_reply: false,
            daemon_up: true,
            worker_up: true,
            daemon_ready: false,
            query_reply: None,
            turn_ended: false,
            retry_queued: true,
            deadline_armed: true,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.worker_up && !s.caller_done && !s.handback_reply && !s.result_needs_cache {
            out.push(Action::Handback);
        }
        if s.worker_up && s.result_needs_cache {
            out.push(Action::CacheResult);
        }
        if s.worker_up && s.handback_reply {
            out.push(Action::HandbackReply);
            if s.faults.available(Fault::LocalHandback) {
                out.push(Action::LoseHandbackReply);
            }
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
        if s.worker_up && s.recorded && !s.turn_ended {
            out.push(Action::EndTurn);
        }
        if s.daemon_up && s.worker_up && s.turn_ended && !s.daemon_ready && s.query_reply.is_none()
        {
            out.push(Action::QueryWorker);
        }
        if s.daemon_up && s.query_reply.is_some() {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::Query) {
                out.push(Action::LoseQueryReply);
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.daemon_ready = false;
                n.query_reply = None;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.handback_reply = false;
                n.result_needs_cache = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::EndTurn => n.turn_ended = true,
            Action::QueryWorker => n.query_reply = Some(s.recorded),
            Action::QueryReply => {
                let image = ChildFinishImage {
                    completed_ordinal: 7,
                    ..Default::default()
                };
                if !recover(&image).contains(&ChildEffect::EnqueueReport) {
                    return None;
                }
                let handback = s.query_reply?.then(|| SubagentHandback {
                    command_id: "turn".into(),
                    message: "done".into(),
                    recorded_at_ms: 0,
                });
                let report = crate::subagent::SubagentReport {
                    handback,
                    ..Default::default()
                };
                let turn = crate::state::MaterializedTurnOutcome {
                    answered_through: None,
                    diagnostic: None,
                    usage: None,
                    command_id: "turn".into(),
                    accepted_ordinal: Some(1),
                    turn_start_position: Some(1),
                    completed_ordinal: 7,
                    completed_at_ms: 0,
                    outcome: crate::state::TurnOutcomeKind::Completed {
                        stop_reason: "end_turn".into(),
                    },
                    work_facts: None,
                };
                if !matches!(
                    crate::subagent::report_state(
                        true,
                        &report,
                        Some(&turn),
                        &crate::subagent::Liveness::Known(None),
                        &[],
                        0
                    ),
                    crate::subagent::ReportState::Delivered(_)
                ) {
                    return None;
                }
                n.query_reply = None;
                n.daemon_ready = true;
            }
            Action::LoseQueryReply => {
                n.query_reply = None;
                n.faults.fire(Fault::Query);
            }
            Action::CacheResult => {
                n.result_needs_cache = false;
                n.cached_result = true;
                n.handback_reply = true;
            }
            Action::HandbackReply => {
                n.handback_reply = false;
                n.caller_done = true;
            }
            Action::LoseHandbackReply => {
                n.handback_reply = false;
                n.faults.fire(Fault::LocalHandback);
            }
            Action::Handback => {
                if s.cached_result && self.mutant != Mutant::ChangeRetryIdentity {
                    n.handback_reply = true;
                    return Some(n);
                }
                let mut snapshot = RelaySnapshot::new("child".into());
                snapshot.assessment = Some(Arc::new(TurnAssessment::pending(
                    "turn".into(),
                    7,
                    0,
                    CompletionEvidence {
                        stop_reason: "QuotaLimit".into(),
                        diagnostic: None,
                    },
                )));
                snapshot.continuation.quota_recovery = Some(QuotaRecovery {
                    user_command_id: "turn".into(),
                    completed_command_id: "turn".into(),
                    profile_id: "p".into(),
                    reset_at_ms: Some(2),
                    retry_at_ms: s.deadline_armed.then_some(1),
                    notice: String::new(),
                    submitted: false,
                });
                if s.retry_queued {
                    snapshot.queued_prompts.push(QueuedRelayPrompt {
                        command_id: GeneratedPrompt::QuotaRetry.command_id(7),
                        created_at_ms: 0,
                    });
                }
                if s.recorded {
                    snapshot.recorded_handbacks.push(SubagentHandback {
                        command_id: "turn".into(),
                        message: "done".into(),
                        recorded_at_ms: 0,
                    });
                }
                let handback = SubagentHandback {
                    command_id: if s.recorded && self.mutant == Mutant::ChangeRetryIdentity {
                        "other".into()
                    } else {
                        "turn".into()
                    },
                    message: "done".into(),
                    recorded_at_ms: 0,
                };
                let decision = record_local_handback(&snapshot, &handback, false);
                if decision.admission == HandbackAdmission::Record {
                    n.recorded = true;
                    n.record_count += 1;
                }
                n.result_needs_cache = true;
                if decision.clear_quota && self.mutant != Mutant::LeaveRetryDeadline {
                    n.deadline_armed = false;
                }
                if !decision.withdraw.is_empty() && self.mutant != Mutant::LeaveQueuedRetry {
                    n.retry_queued = false;
                }
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![
            Property::always("handback_withdraws_quota_retry", |_, s: &State| {
                !s.recorded || (!s.retry_queued && !s.deadline_armed)
            }),
            Property::always("one_handback_per_turn", |_, s: &State| s.record_count <= 1),
            Property::always("quota_settles", |m, s: &State| {
                s.recorded && s.caller_done && s.daemon_up && s.worker_up && s.daemon_ready
                    || !crate::model_check::is_terminal(m, s)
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
                    Fault::LocalHandback => {
                        Property::sometimes("handback_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::LocalHandback)
                        })
                    }
                    _ => unreachable!("fault is not used in quota scenario"),
                });
            }
        }
        props
    }
}
#[test]
fn handback_quota_settlement_properties() {
    let started = std::time::Instant::now();
    let model = QuotaModel {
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
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
macro_rules! quota_mutant {
    ($name:ident, $mutant:ident) => {
        #[test]
        fn $name() {
            let started = std::time::Instant::now();
            let checker = QuotaModel {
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
            println!(
                "{:?}",
                checker.assert_any_discovery("handback_withdraws_quota_retry")
            );
        }
    };
}
quota_mutant!(handback_keeps_queued_quota_retry_mutant, LeaveQueuedRetry);
quota_mutant!(handback_keeps_quota_deadline_mutant, LeaveRetryDeadline);

#[test]
fn retry_uses_a_new_turn_identity_mutant() {
    let checker = QuotaModel {
        mutant: Mutant::ChangeRetryIdentity,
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
    checker.assert_any_discovery("one_handback_per_turn");
}
