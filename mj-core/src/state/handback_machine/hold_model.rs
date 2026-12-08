//! A held child is re-evaluated after a daemon restart.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::state::{MaterializedTurnOutcome, TurnOutcomeKind};
use crate::subagent::{Liveness, SubagentReport, report_state};
use crate::work_facts::WorkLiveness;
use stateright::{Checker, Model, Property};
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    alive: bool,
    expired: bool,
    faults: FaultBudget,
    daemon_up: bool,
    worker_up: bool,
    observed: bool,
    observed_alive: bool,
    query_alive: bool,
    query_reply: bool,
    accepted: bool,
    followup_reply: bool,
    sent: bool,
    forgotten: bool,
}
macro_rules! hold_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
hold_actions! {
    ExitProcess => [], Expire => [], Crash => [DaemonCrash], RestartDaemon => [],
    WorkerCrash => [WorkerCrash], RestartWorker => [], Query => [Query], Recheck => [],
    QueryReply => [], LoseQueryReply => [], SendFollowUp => [FollowUp], FollowUpReply => [], LoseFollowUpReply => [],
}

struct HoldModel {
    forget_on_crash: bool,
}
impl Model for HoldModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit());
        vec![State {
            faults: FaultBudget::new(required, required),
            alive: true,
            expired: false,
            daemon_up: true,
            worker_up: true,
            observed: false,
            observed_alive: false,
            query_alive: false,
            query_reply: false,
            accepted: false,
            followup_reply: false,
            sent: false,
            forgotten: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.alive {
            out.push(Action::ExitProcess);
        }
        if !s.expired {
            out.push(Action::Expire);
        }
        if s.daemon_up && s.faults.available(Fault::DaemonCrash) {
            out.push(Action::Crash);
        }
        if !s.daemon_up {
            out.push(Action::RestartDaemon);
        }
        if s.worker_up && s.faults.available(Fault::WorkerCrash) {
            out.push(Action::WorkerCrash);
        }
        if !s.worker_up {
            out.push(Action::RestartWorker);
        }
        if s.daemon_up && s.worker_up && !s.observed && !s.query_reply {
            out.push(Action::Query);
        }
        if s.daemon_up
            && s.worker_up
            && s.observed
            && !s.sent
            && !s.followup_reply
            && s.alive != s.observed_alive
        {
            out.push(Action::Recheck);
        }
        if s.daemon_up && s.query_reply {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::Query) {
                out.push(Action::LoseQueryReply);
            }
        }
        if s.daemon_up && s.worker_up && s.observed && !s.sent && !s.followup_reply {
            out.push(Action::SendFollowUp);
        }
        if s.daemon_up && s.followup_reply {
            out.push(Action::FollowUpReply);
            if s.faults.available(Fault::FollowUp) {
                out.push(Action::LoseFollowUpReply);
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::ExitProcess => n.alive = false,
            Action::Expire => n.expired = true,
            Action::Crash => {
                n.faults.fire(Fault::DaemonCrash);
                n.daemon_up = false;
                n.observed = false;
                n.query_reply = false;
                n.followup_reply = false;
                if self.forget_on_crash && !s.sent {
                    n.forgotten = true;
                }
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::WorkerCrash => {
                n.faults.fire(Fault::WorkerCrash);
                n.worker_up = false;
            }
            Action::RestartWorker => n.worker_up = true,
            Action::Query => {
                n.query_reply = true;
                n.query_alive = s.alive;
            }
            Action::Recheck => n.observed = false,
            Action::QueryReply => {
                n.query_reply = false;
                let image = ChildFinishImage {
                    completed_ordinal: 2,
                    ..Default::default()
                };
                if !recover(&image).contains(&ChildEffect::EnqueueReport) || s.forgotten {
                    return None;
                }
                n.observed = true;
                n.observed_alive = s.query_alive;
                if s.accepted {
                    let id = crate::subagent::hold_follow_up_command_id(
                        crate::subagent::HoldFollowUpKind::ProcessesExited,
                        2,
                    );
                    if reminder_admission(true, &[id]) == ReminderAdmission::FollowUpSent {
                        n.sent = true;
                    }
                }
            }
            Action::LoseQueryReply => {
                n.query_reply = false;
                n.faults.fire(Fault::Query);
            }
            Action::SendFollowUp => {
                if s.forgotten || !matches!(self.decision(s), ReminderDecision::FollowUp { .. }) {
                    return None;
                }
                n.accepted = true;
                n.followup_reply = true;
            }
            Action::FollowUpReply => {
                if reminder_submission(true, true, false, false, None)
                    != ReminderSubmission::FollowUpSent
                {
                    return None;
                }
                n.followup_reply = false;
                n.sent = true;
            }
            Action::LoseFollowUpReply => {
                if reminder_submission(false, true, true, false, None) != ReminderSubmission::Retry
                {
                    return None;
                }
                n.followup_reply = false;
                n.faults.fire(Fault::FollowUp);
                n.observed = false;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![Property::always("held_child_settles", |m, s: &State| {
            s.sent || !crate::model_check::is_terminal(m, s)
        })];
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
                    Fault::FollowUp => {
                        Property::sometimes("followup_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::FollowUp)
                        })
                    }
                    _ => unreachable!("fault is not used in held-child scenario"),
                });
            }
        }
        properties
    }
}
impl HoldModel {
    fn decision(&self, s: &State) -> ReminderDecision {
        let turn = MaterializedTurnOutcome {
            answered_through: None,
            diagnostic: None,
            usage: None,
            command_id: crate::subagent::handback_reminder_command_id(1),
            accepted_ordinal: None,
            turn_start_position: Some(1),
            completed_ordinal: 2,
            completed_at_ms: 0,
            outcome: TurnOutcomeKind::Completed {
                stop_reason: "end_turn".into(),
            },
            work_facts: None,
        };
        let now = if s.expired {
            crate::subagent::HOLD_GIVE_UP_MS
        } else {
            0
        };
        let liveness = Liveness::Known(Some(WorkLiveness {
            completed_ordinal: 2,
            alive: u32::from(s.observed_alive),
            checked_at_ms: now as u64,
        }));
        let state = report_state(
            true,
            &SubagentReport::default(),
            Some(&turn),
            &liveness,
            &[],
            now,
        );
        reminder_step(&state, now, None)
    }
}
#[test]
fn held_child_is_recovered_after_daemon_crash() {
    let started = std::time::Instant::now();
    let model = HoldModel {
        forget_on_crash: false,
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
#[test]
fn daemon_restart_forgets_held_child_mutant() {
    let started = std::time::Instant::now();
    let checker = HoldModel {
        forget_on_crash: true,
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
    println!("{:?}", checker.assert_any_discovery("held_child_settles"));
}
