//! Concurrent handbacks, carried turn identity, and harness-started turns.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::relay::RelaySnapshot;
use crate::subagent::SubagentHandback;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    daemon_up: bool,
    worker_up: bool,
    first_reply: bool,
    second_reply: bool,
    first_ack: bool,
    second_ack: bool,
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
    CrashDaemon,
    RestartDaemon,
    CrashWorker,
    RestartWorker,
    FirstReply,
    LoseFirstReply,
    SecondReply,
    LoseSecondReply,
    StartFirst,
    FinishFirst,
    StartSecond,
    FinishSecond,
}
impl Action {
    fn all() -> &'static [Self] {
        use Action::*;
        &[
            CrashDaemon,
            RestartDaemon,
            CrashWorker,
            RestartWorker,
            FirstReply,
            LoseFirstReply,
            SecondReply,
            LoseSecondReply,
            StartFirst,
            FinishFirst,
            StartSecond,
            FinishSecond,
        ]
    }
    fn required_faults(&self) -> &'static [Fault] {
        match self {
            Self::CrashDaemon => &[Fault::DaemonCrash],
            Self::CrashWorker => &[Fault::WorkerCrash],
            Self::StartFirst => &[Fault::FirstHandback],
            Self::StartSecond => &[Fault::SecondHandback],
            _ => &[],
        }
    }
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
        let required = Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |m, f| m | f.bit());
        [false, true]
            .into_iter()
            .flat_map(|harness| [false, true].map(move |accepted| (harness, accepted)))
            .map(|(harness, accepted)| State {
                faults: FaultBudget::new(required, required),
                daemon_up: true,
                worker_up: true,
                first_reply: accepted,
                second_reply: false,
                first_ack: false,
                second_ack: false,
                harness,
                first_started: false,
                first_finished: accepted,
                second_started: false,
                second_finished: false,
                first_origin_refused: false,
                second_published_early: false,
                messages: u8::from(accepted),
            })
            .collect()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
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
        if s.daemon_up && s.worker_up && !s.first_ack && !s.first_started && !s.first_reply {
            out.push(Action::StartFirst);
        }
        if s.worker_up && s.first_started {
            out.push(Action::FinishFirst);
        }
        if s.daemon_up && s.worker_up && !s.second_ack && !s.second_started && !s.second_reply {
            out.push(Action::StartSecond);
        }
        if s.worker_up && s.second_started {
            out.push(Action::FinishSecond);
        }
        if s.daemon_up && s.first_reply {
            out.push(Action::FirstReply);
            if s.faults.available(Fault::FirstHandback) {
                out.push(Action::LoseFirstReply);
            }
        }
        if s.daemon_up && s.second_reply {
            out.push(Action::SecondReply);
            if s.faults.available(Fault::SecondHandback) {
                out.push(Action::LoseSecondReply);
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.first_reply = false;
                n.second_reply = false;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.first_started = false;
                n.second_started = false;
                n.first_reply = false;
                n.second_reply = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::FirstReply => {
                n.first_reply = false;
                n.first_ack = true;
            }
            Action::SecondReply => {
                n.second_reply = false;
                n.second_ack = true;
            }
            Action::LoseFirstReply => {
                n.first_reply = false;
                n.faults.fire(Fault::FirstHandback);
            }
            Action::LoseSecondReply => {
                n.second_reply = false;
                n.faults.fire(Fault::SecondHandback);
            }
            // Endpoint owns one Tokio mutex per child; the mutant keys by request.
            Action::StartFirst => {
                if s.second_started && self.mutant != Mutant::PerRequestGate {
                    return None;
                }
                n.first_started = true;
            }
            Action::StartSecond => {
                if !s.first_started && !s.first_finished
                    || (s.first_started && self.mutant != Mutant::PerRequestGate)
                {
                    return None;
                }
                n.second_started = true;
            }
            Action::FinishFirst => {
                if self.mutant == Mutant::FinishStalls {
                    return None;
                }
                n.first_finished = true;
                n.first_started = false;
                n.first_reply = true;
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
                n.second_started = false;
                n.second_reply = true;
                if s.first_started {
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
        let mut props = vec![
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
        ];
        for a in Action::all() {
            for f in a.required_faults() {
                props.push(match f {
                    Fault::DaemonCrash => Property::sometimes("daemon_crash", |_, s: &State| {
                        s.faults.fired(Fault::DaemonCrash)
                    }),
                    Fault::WorkerCrash => Property::sometimes("worker_crash", |_, s: &State| {
                        s.faults.fired(Fault::WorkerCrash)
                    }),
                    Fault::FirstHandback => {
                        Property::sometimes("first_reply_lost", |_, s: &State| {
                            s.faults.fired(Fault::FirstHandback)
                        })
                    }
                    Fault::SecondHandback => {
                        Property::sometimes("second_reply_lost", |_, s: &State| {
                            s.faults.fired(Fault::SecondHandback)
                        })
                    }
                    _ => unreachable!(),
                });
            }
        }
        props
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
            let model = HandbackGateModel {
                mutant: Mutant::$mutant,
            };
            let mut names = std::collections::BTreeSet::from([$property]);
            for p in model.properties() {
                if p.expectation == stateright::Expectation::Sometimes {
                    names.insert(p.name);
                }
            }
            let checker = model
                .checker()
                .finish_when(stateright::HasDiscoveries::AllOf(names.clone()))
                .spawn_bfs()
                .join();
            println!(
                "model_metrics states={} unique={} elapsed={:?}",
                checker.state_count(),
                checker.unique_state_count(),
                started.elapsed()
            );
            for name in names {
                println!("{:?}", checker.assert_any_discovery(name));
            }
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
