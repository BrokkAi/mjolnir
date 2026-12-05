//! Bounded exploration of restart effects, crashes and observations.
use super::*;
use stateright::{Checker, Model, Property};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Mutant {
    None,
    Build,
    Prepared,
    Identity,
    RetireMismatch,
    Move,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Stage {
    Admit,
    Prepared,
    Swapping,
    Stopped,
    Booted,
    Mismatch,
    Settled,
    Refused,
}
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct State {
    stage: Stage,
    move_owns: bool,
    wrong_build: bool,
    wrong_target: bool,
    failed: bool,
    identity_differs: bool,
    unused: bool,
    crash: bool,
    death: bool,
    death_after_mismatch: bool,
    activated: bool,
    stopped: bool,
    native_changed: bool,
    intent: bool,
    mismatch_retired: bool,
    checkpoint: bool,
    journal: bool,
    files: bool,
    checkout: bool,
}
#[derive(Clone, Debug, PartialEq)]
enum Action {
    Admit,
    Advance,
    Stop,
    Start,
    Observe,
    Crash,
    Death,
    Reconnect,
}
struct Restart(Mutant);
impl Model for Restart {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let mut out = Vec::new();
        for bits in 0..128 {
            out.push(State {
                stage: Stage::Admit,
                move_owns: bits & 1 != 0,
                wrong_build: bits & 2 != 0,
                wrong_target: bits & 4 != 0,
                failed: bits & 8 != 0,
                identity_differs: bits & 16 != 0,
                unused: bits & 32 != 0,
                crash: false,
                death: false,
                death_after_mismatch: bits & 64 != 0,
                activated: false,
                stopped: false,
                native_changed: false,
                intent: false,
                mismatch_retired: false,
                checkpoint: false,
                journal: true,
                files: true,
                checkout: true,
            });
        }
        out
    }
    fn actions(&self, s: &State, a: &mut Vec<Action>) {
        match s.stage {
            Stage::Admit => a.push(Action::Admit),
            Stage::Prepared => {
                a.push(Action::Advance);
                if !s.crash {
                    a.push(Action::Crash);
                }
                if !s.death {
                    a.push(Action::Death);
                }
            }
            Stage::Swapping => {
                a.push(Action::Stop);
                if !s.crash {
                    a.push(Action::Crash);
                }
                if !s.death {
                    a.push(Action::Death);
                }
            }
            Stage::Stopped => {
                a.push(Action::Start);
                if !s.crash {
                    a.push(Action::Crash);
                }
            }
            Stage::Booted => {
                a.push(Action::Observe);
                if !s.crash {
                    a.push(Action::Crash);
                }
                if !s.death {
                    a.push(Action::Death);
                }
            }
            Stage::Mismatch => {
                if !s.death && s.death_after_mismatch {
                    a.push(Action::Death);
                }
            }
            Stage::Settled if s.mismatch_retired => a.push(Action::Reconnect),
            _ => (),
        }
    }
    fn next_state(&self, s: &State, a: Action) -> Option<State> {
        let mut n = s.clone();
        match a {
            Action::Admit => {
                if admit_restart(s.move_owns) || self.0 == Mutant::Move {
                    n.stage = Stage::Prepared;
                    n.intent = true;
                } else {
                    n.stage = Stage::Refused
                }
            }
            Action::Advance => {
                assert_eq!(Phase::Swapping.transition(), ("prepared", "swapping"));
                n.stage = Stage::Swapping;
            }
            Action::Stop => {
                n.stopped = true;
                n.stage = Stage::Stopped;
            }
            Action::Start => {
                assert_eq!(
                    Phase::AwaitingReadiness.transition(),
                    ("swapping", "awaiting_readiness")
                );
                n.stage = Stage::Booted;
            }
            Action::Crash => {
                n.crash = true;
                if matches!(s.stage, Stage::Prepared | Stage::Swapping | Stage::Booted) {
                    assert_eq!(recovery("alive", true, true), Recovery::Starting);
                }
                match s.stage {
                    Stage::Prepared => {
                        let out =
                            step(true, true, false, Some(Phase::Prepared), "new", Some("old"));
                        if out == Outcome::Retire && self.0 != Mutant::Prepared {
                            n.intent = false;
                            n.stage = Stage::Settled;
                        }
                    }
                    Stage::Swapping
                        if step(true, true, false, Some(Phase::Swapping), "new", Some("old"))
                            == Outcome::Retire =>
                    {
                        n.intent = false;
                        n.stage = Stage::Settled;
                    }
                    _ => (),
                }
            }
            Action::Death => {
                assert_eq!(recovery("dead", s.intent, true), Recovery::Dead);
                n.death = true;
                n.intent = false;
                n.stage = Stage::Settled;
            }
            Action::Observe => {
                let target = !s.wrong_target;
                let build = if s.wrong_build { "old" } else { "new" };
                let out = step(
                    target,
                    true,
                    s.failed,
                    Some(Phase::AwaitingReadiness),
                    "new",
                    Some(if self.0 == Mutant::Build {
                        "new"
                    } else {
                        build
                    }),
                );
                match out {
                    Outcome::Wait => {
                        n.stage = Stage::Booted;
                        n.wrong_target = false;
                    }
                    Outcome::Retire => {
                        n.intent = false;
                        n.stage = Stage::Settled;
                    }
                    Outcome::Activate => {
                        let accepted = !s.identity_differs
                            || native_session_accepted(
                                "prior",
                                "replacement",
                                if s.unused { Some("prior") } else { None },
                            )
                            || self.0 == Mutant::Identity;
                        if accepted {
                            n.activated = true;
                            n.native_changed = s.identity_differs;
                            n.intent = false;
                            n.stage = Stage::Settled;
                        } else if self.0 == Mutant::RetireMismatch {
                            n.intent = false;
                            n.mismatch_retired = true;
                            n.stage = Stage::Settled;
                        } else {
                            n.stage = Stage::Mismatch;
                        }
                    }
                }
            }
            Action::Reconnect => {
                n.native_changed = true;
                n.mismatch_retired = false;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            // The environment assumes these artifacts are preserved; this is
            // not a check of the production stop and launch effects.
            Property::always("preserves", |_, s: &State| {
                !s.checkpoint && s.journal && s.files && s.checkout
            }),
            Property::always("build", |_, s: &State| {
                !s.activated || (!s.wrong_build && !s.failed && !s.wrong_target)
            }),
            Property::always("prepared", |_, s: &State| {
                !(s.crash && s.stage == Stage::Prepared)
            }),
            Property::always("identity", |_, s: &State| {
                !s.native_changed || !s.identity_differs || s.unused
            }),
            Property::always("move", |_, s: &State| {
                !s.move_owns || !s.intent && !s.stopped
            }),
            Property::always("settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || matches!(s.stage, Stage::Settled | Stage::Refused | Stage::Mismatch)
            }),
        ]
    }
}
#[test]
fn worker_restart_machine_model() {
    let model = Restart(Mutant::None);
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    checker.assert_properties();
    println!(
        "states: {} total, {} unique",
        checker.state_count(),
        checker.unique_state_count()
    );
}
#[test]
fn worker_restart_machine_mutants() {
    for (mutant, property) in [
        (Mutant::Build, "build"),
        (Mutant::Prepared, "prepared"),
        (Mutant::Identity, "identity"),
        (Mutant::RetireMismatch, "identity"),
        (Mutant::Move, "move"),
    ] {
        let checker = Restart(mutant).checker().spawn_bfs().join();
        println!("{mutant:?}: {:?}", checker.assert_any_discovery(property));
    }
}
