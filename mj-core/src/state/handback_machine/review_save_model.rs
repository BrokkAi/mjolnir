//! Review-host save boundary: the host is outside core, so its retained end
//! and standing retry are represented as environment effects here.
use stateright::{Checker, Model, Property};
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    ended: bool,
    saving: bool,
    retry: bool,
    settled: bool,
    failed_once: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    EndReviewer,
    BeginSave,
    SaveFails,
    RetryStanding,
}
struct ReviewSaveModel {
    drop_end: bool,
}
impl Model for ReviewSaveModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            ended: false,
            saving: false,
            retry: false,
            settled: false,
            failed_once: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if !s.ended {
            out.push(Action::EndReviewer);
        }
        if s.ended && !s.saving && !s.failed_once {
            out.push(Action::BeginSave);
        }
        if s.saving {
            out.push(Action::SaveFails);
        }
        if s.retry && !s.settled {
            out.push(Action::RetryStanding);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::EndReviewer => n.ended = true,
            Action::BeginSave => n.saving = true,
            Action::SaveFails => {
                n.saving = false;
                n.failed_once = true;
                n.retry = !self.drop_end;
            }
            Action::RetryStanding => {
                n.retry = false;
                n.settled = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![Property::always(
            "reviewer_end_survives_failed_save",
            |m, s: &State| !crate::model_check::is_terminal(m, s) || s.settled,
        )]
    }
}
#[test]
fn reviewer_end_survives_failed_save() {
    let started = std::time::Instant::now();
    let model = ReviewSaveModel { drop_end: false };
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
fn failed_save_drops_reviewer_end_mutant() {
    let started = std::time::Instant::now();
    let checker = ReviewSaveModel { drop_end: true }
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
        checker.assert_any_discovery("reviewer_end_survives_failed_save")
    );
}
