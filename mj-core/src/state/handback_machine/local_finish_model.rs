//! All combinations of facts at the worker's local-finish boundary.
use super::*;
use stateright::{Checker, Model, Property};
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    mask: u8,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    Busy,
    Review,
    Unfinished,
    MissingHandback,
    Resumed,
    EmptyWake,
    WrongSource,
}
struct LocalModel {
    mutant: Mutant,
}
impl LocalModel {
    fn facts(&self, s: &State, mutate: bool) -> LocalTurnFacts {
        let bit = |n| s.mask & (1u8 << n) != 0u8;
        LocalTurnFacts {
            busy: bit(0) && (!mutate || self.mutant != Mutant::Busy),
            review_open: bit(1) && (!mutate || self.mutant != Mutant::Review),
            unfinished: bit(2) && (!mutate || self.mutant != Mutant::Unfinished),
            handback_required: bit(3) && (!mutate || self.mutant != Mutant::MissingHandback),
            has_handback: bit(4),
            resumed_message: bit(5) && (!mutate || self.mutant != Mutant::Resumed),
            empty_mailbox_wake: bit(6) && (!mutate || self.mutant != Mutant::EmptyWake),
        }
    }
    fn decision(&self, s: &State) -> LocalFinish {
        match local_finish_decision(&self.facts(s, true)) {
            LocalFinish::Report { source } if self.mutant == Mutant::WrongSource => {
                LocalFinish::Report {
                    source: if source == FinishSource::Handback {
                        FinishSource::LastMessage
                    } else {
                        FinishSource::Handback
                    },
                }
            }
            result => result,
        }
    }
}
impl Model for LocalModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        (0..128).map(|mask| State { mask }).collect()
    }
    fn actions(&self, _: &State, _: &mut Vec<Action>) {}
    fn next_state(&self, _: &State, action: Action) -> Option<State> {
        match action {}
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always(
                "daemon_owned_turn_is_not_reported_locally",
                |m, s: &State| {
                    let facts = m.facts(s, false);
                    let blocked = facts.busy
                        || facts.review_open
                        || facts.unfinished
                        || (facts.handback_required && !facts.has_handback)
                        || (!facts.has_handback
                            && (facts.resumed_message || facts.empty_mailbox_wake));
                    !blocked || matches!(m.decision(s), LocalFinish::DeferToDaemon(_))
                },
            ),
            Property::always("source_matches_handback", |m, s: &State| {
                match m.decision(s) {
                    LocalFinish::Report { source } => {
                        (source == FinishSource::Handback) == m.facts(s, false).has_handback
                    }
                    LocalFinish::DeferToDaemon(_) => true,
                }
            }),
            Property::sometimes("clean_turn_is_reportable", |m, s: &State| {
                matches!(m.decision(s), LocalFinish::Report { .. })
            }),
        ]
    }
}
#[test]
fn local_finish_uses_only_worker_owned_completed_turns() {
    let started = std::time::Instant::now();
    let model = LocalModel {
        mutant: Mutant::None,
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
macro_rules! local_mutant {
    ($name:ident, $mutant:ident) => {
        #[test]
        fn $name() {
            let started = std::time::Instant::now();
            let checker = LocalModel {
                mutant: Mutant::$mutant,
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
                checker.assert_any_discovery("daemon_owned_turn_is_not_reported_locally")
            );
        }
    };
}
local_mutant!(busy_turn_reports_locally_mutant, Busy);
local_mutant!(review_turn_reports_locally_mutant, Review);
local_mutant!(unfinished_turn_reports_locally_mutant, Unfinished);
local_mutant!(missing_handback_reports_locally_mutant, MissingHandback);
local_mutant!(resumed_suffix_reports_locally_mutant, Resumed);
local_mutant!(empty_wake_reports_locally_mutant, EmptyWake);

#[test]
fn wrong_finish_source_mutant() {
    let checker = LocalModel {
        mutant: Mutant::WrongSource,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("source_matches_handback")
    );
}
