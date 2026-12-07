//! An observer is replaced when a parked child wakes for new input.
use super::*;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    noticed: Option<u64>,
    observer_live: bool,
    waking: bool,
    redispatched: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    LoseObserver,
    Wake,
    Redispatch,
}
struct ObserverModel {
    forget_on_loss: bool,
}
impl Model for ObserverModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            noticed: Some(1),
            observer_live: true,
            waking: false,
            redispatched: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.observer_live && !s.waking {
            out.push(Action::LoseObserver);
        }
        if !s.observer_live && !s.waking {
            out.push(Action::Wake);
        }
        if s.waking && !s.redispatched {
            out.push(Action::Redispatch);
        }
    }
    fn next_state(&self, s: &State, a: Action) -> Option<State> {
        let mut n = s.clone();
        match a {
            Action::LoseObserver => {
                n.observer_live = false;
                if self.forget_on_loss || forget_noticed(true) {
                    n.noticed = None;
                }
            }
            Action::Wake => {
                n.waking = true;
                n.observer_live = true;
            }
            Action::Redispatch => {
                if !dispatch_completion(s.noticed, 1, false, false) {
                    return None;
                }
                n.redispatched = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("settled_turn_not_redispatched", |_, s: &State| {
                !s.redispatched
            }),
            Property::always("waking_settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s) || s.waking
            }),
        ]
    }
}
#[test]
fn observer_replacement_properties() {
    let started = std::time::Instant::now();
    let model = ObserverModel {
        forget_on_loss: false,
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
fn observer_loss_forgets_settled_turn_mutant() {
    let started = std::time::Instant::now();
    let checker = ObserverModel {
        forget_on_loss: true,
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
    println!(
        "{:?}",
        checker.assert_any_discovery("settled_turn_not_redispatched")
    );
}
