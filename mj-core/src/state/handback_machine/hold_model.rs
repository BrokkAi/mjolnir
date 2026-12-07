//! A held child is re-evaluated after a daemon restart.
use super::*;
use crate::state::{MaterializedTurnOutcome, TurnOutcomeKind};
use crate::subagent::{Liveness, SubagentReport, report_state};
use crate::work_facts::WorkLiveness;
use stateright::{Checker, Model, Property};
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    alive: bool,
    expired: bool,
    crashed: bool,
    sent: bool,
    forgotten: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    ExitProcess,
    Expire,
    Crash,
    SendFollowUp,
}
struct HoldModel {
    forget_on_crash: bool,
}
impl Model for HoldModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            alive: true,
            expired: false,
            crashed: false,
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
        if !s.crashed {
            out.push(Action::Crash);
        }
        if !s.sent {
            out.push(Action::SendFollowUp);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::ExitProcess => n.alive = false,
            Action::Expire => n.expired = true,
            Action::Crash => {
                n.crashed = true;
                if self.forget_on_crash && !s.sent {
                    n.forgotten = true;
                }
            }
            Action::SendFollowUp => {
                if s.forgotten || !matches!(self.decision(s), ReminderDecision::FollowUp { .. }) {
                    return None;
                }
                n.sent = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![Property::always("held_child_settles", |m, s: &State| {
            !crate::model_check::is_terminal(m, s) || s.sent
        })]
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
            alive: u32::from(s.alive),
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
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!("{:?}", checker.assert_any_discovery("held_child_settles"));
}
