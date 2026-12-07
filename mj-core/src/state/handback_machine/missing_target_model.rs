//! Ownership assumption for missing-target state. The TUI writer was removed;
//! there is no production TUI transition to call from this core model.
use stateright::{Checker, Model, Property};
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    target_missing: bool,
    writer: Option<u8>,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    ObserveMissing,
    DaemonWrites,
    TuiWrites,
}
struct MissingTargetModel {
    tui_writer: bool,
}
impl Model for MissingTargetModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            target_missing: false,
            writer: None,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if !s.target_missing {
            out.push(Action::ObserveMissing);
        }
        if s.target_missing && s.writer.is_none() {
            out.push(Action::DaemonWrites);
            if self.tui_writer {
                out.push(Action::TuiWrites);
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::ObserveMissing => n.target_missing = true,
            Action::DaemonWrites => n.writer = Some(1),
            Action::TuiWrites => n.writer = Some(2),
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![Property::always(
            "daemon_owns_missing_target",
            |_, s: &State| s.writer != Some(2),
        )]
    }
}
#[test]
fn daemon_owns_missing_target_transition() {
    let started = std::time::Instant::now();
    let model = MissingTargetModel { tui_writer: false };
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
fn tui_writes_missing_target_mutant() {
    let started = std::time::Instant::now();
    let checker = MissingTargetModel { tui_writer: true }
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
        checker.assert_any_discovery("daemon_owns_missing_target")
    );
}
