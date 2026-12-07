//! Forwarding a child's question follows the child's durable lifecycle.
use crate::state::SessionState;
use stateright::{Checker, Model, Property};
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    stopped: bool,
    question_waiting: bool,
    forwarded_after_stop: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    Stop,
    Forward,
}
struct ForwardModel {
    ignore_state: bool,
}
impl Model for ForwardModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            stopped: false,
            question_waiting: true,
            forwarded_after_stop: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if !s.stopped {
            out.push(Action::Stop);
        }
        if s.question_waiting {
            out.push(Action::Forward);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Stop => n.stopped = true,
            Action::Forward => {
                let life = if s.stopped {
                    SessionState::Stopped
                } else {
                    SessionState::Running
                };
                if !self.ignore_state && !life.can_receive_child_work() {
                    return None;
                }
                n.question_waiting = false;
                n.forwarded_after_stop = s.stopped;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![Property::always(
            "no_forward_to_stopped_child",
            |_, s: &State| !s.forwarded_after_stop,
        )]
    }
}
#[test]
fn stopped_child_does_not_receive_forwarded_questions() {
    let started = std::time::Instant::now();
    let model = ForwardModel {
        ignore_state: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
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
fn stopped_child_receives_forwarded_question_mutant() {
    let started = std::time::Instant::now();
    let checker = ForwardModel { ignore_state: true }
        .checker()
        .spawn_bfs()
        .join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("no_forward_to_stopped_child")
    );
}
