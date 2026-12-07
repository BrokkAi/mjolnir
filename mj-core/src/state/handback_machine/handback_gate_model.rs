//! Concurrent handbacks, carried turn identity, and harness-started turns.
use super::*;
use crate::relay::RelaySnapshot;
use crate::subagent::SubagentHandback;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    harness: bool,
    first_started: bool,
    first_finished: bool,
    second_started: bool,
    second_finished: bool,
    first_origin_refused: bool,
    second_published_early: bool,
    messages: u8,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    StartFirst,
    FinishFirst,
    StartSecond,
    FinishSecond,
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    PerRequestGate,
    RawCommandId,
    NoHarnessOrigin,
    FinishStalls,
}
struct HandbackGateModel {
    mutant: Mutant,
}
fn root(harness: bool) -> String {
    if harness {
        crate::continuation::harness_turn_id(7)
    } else {
        "turn".into()
    }
}
fn request(command_id: String) -> SubagentHandback {
    SubagentHandback {
        command_id,
        message: "answer".into(),
        recorded_at_ms: 0,
    }
}
impl Model for HandbackGateModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        [false, true]
            .into_iter()
            .map(|harness| State {
                harness,
                first_started: false,
                first_finished: false,
                second_started: false,
                second_finished: false,
                first_origin_refused: false,
                second_published_early: false,
                messages: 0,
            })
            .collect()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if !s.first_started {
            out.push(Action::StartFirst);
        }
        if s.first_started && !s.first_finished {
            out.push(Action::FinishFirst);
        }
        if s.first_started
            && !s.second_started
            && (s.first_finished || self.mutant == Mutant::PerRequestGate)
        {
            out.push(Action::StartSecond);
        }
        if s.second_started && !s.second_finished {
            out.push(Action::FinishSecond);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::StartFirst => n.first_started = true,
            Action::StartSecond => n.second_started = true,
            Action::FinishFirst => {
                if self.mutant == Mutant::FinishStalls {
                    return None;
                }
                n.first_finished = true;
                if s.harness && self.mutant == Mutant::NoHarnessOrigin {
                    n.first_origin_refused = true;
                } else {
                    let mut journal = RelaySnapshot::new("child".into());
                    if s.messages != 0 {
                        journal.recorded_handbacks.push(request(root(s.harness)));
                    }
                    if record_local_handback(&journal, &request(root(s.harness)), false).admission
                        == HandbackAdmission::Record
                    {
                        n.messages += 1;
                    }
                }
            }
            Action::FinishSecond => {
                n.second_finished = true;
                if !s.first_finished {
                    n.second_published_early = true;
                }
                let base = root(s.harness);
                let continued = crate::continuation::restart_continuation_id(&base);
                let mut journal = RelaySnapshot::new("child".into());
                if s.messages != 0 {
                    journal.recorded_handbacks.push(request(base));
                }
                let next = request(continued);
                let admission = if self.mutant == Mutant::RawCommandId {
                    if journal
                        .recorded_handbacks
                        .iter()
                        .any(|old| old.command_id == next.command_id)
                    {
                        HandbackAdmission::AlreadyDelivered
                    } else {
                        HandbackAdmission::Record
                    }
                } else {
                    record_local_handback(&journal, &next, false).admission
                };
                if admission == HandbackAdmission::Record {
                    n.messages += 1;
                }
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("one_inflight_handback", |_, s: &State| {
                !s.second_published_early
            }),
            Property::always("one_text_per_carried_turn", |_, s: &State| s.messages <= 1),
            Property::always("harness_turn_is_a_turn", |_, s: &State| {
                !s.first_origin_refused
            }),
            Property::always("handbacks_settle", |m, s: &State| {
                !crate::model_check::is_terminal(m, s) || (s.first_finished && s.second_finished)
            }),
        ]
    }
}
#[test]
fn handback_gate_properties() {
    let started = std::time::Instant::now();
    let model = HandbackGateModel {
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
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
macro_rules! handback_mutant {
    ($name:ident, $mutant:ident, $property:literal) => {
        #[test]
        fn $name() {
            let started = std::time::Instant::now();
            let checker = HandbackGateModel {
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
            println!("{:?}", checker.assert_any_discovery($property));
        }
    };
}
handback_mutant!(
    handbacks_use_per_request_gates_mutant,
    PerRequestGate,
    "one_inflight_handback"
);
handback_mutant!(
    restart_continuation_uses_raw_id_mutant,
    RawCommandId,
    "one_text_per_carried_turn"
);
handback_mutant!(
    harness_started_turn_has_no_origin_mutant,
    NoHarnessOrigin,
    "harness_turn_is_a_turn"
);

handback_mutant!(
    handback_finish_stalls_mutant,
    FinishStalls,
    "handbacks_settle"
);
