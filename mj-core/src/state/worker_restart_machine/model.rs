//! Bounded restart protocol: durable writes, process effects and reconnect.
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
    SkipProbe,
    PreFailure,
}
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
enum Worker {
    Old,
    Dead,
    New,
}
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
struct State {
    effect: Effect,
    phase: Option<Phase>,
    worker: Worker,
    move_owns: bool,
    wrong_build: bool,
    wrong_target: bool,
    failure: bool,
    identity_differs: bool,
    unused: bool,
    empty_build: bool,
    crash_used: bool,
    recovering: bool,
    attempted_other: bool,
    probe_return: Effect,
    mismatch: bool,
    mismatch_persist: bool,
    write_failed: bool,
    pre_failure: bool,
    failed_start: bool,
    settled: bool,
    accepted: bool,
    activated: bool,
    adopted: bool,
    unsafe_effect: bool,
    wrong_activation: bool,
    mismatch_retired: bool,
    pre_failure_pending: bool,
}
#[derive(Clone, Debug, PartialEq)]
enum Action {
    Apply,
    Crash,
    Recover,
    OtherCaller,
    Observe,
    Die,
    PreFailure,
    StartFailure,
    AmbiguousStartFailure,
    WriteFailure,
    PersistMismatch,
    Reconnect,
}
struct Restart(Mutant);
impl Model for Restart {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        (0..128)
            .map(|bits| {
                let move_owns = bits & 1 != 0;
                State {
                    effect: admission(move_owns, false),
                    phase: None,
                    worker: Worker::Old,
                    move_owns,
                    wrong_build: bits & 2 != 0,
                    wrong_target: bits & 4 != 0,
                    failure: bits & 8 != 0,
                    identity_differs: bits & 16 != 0,
                    unused: bits & 32 != 0,
                    empty_build: bits & 64 != 0,
                    crash_used: false,
                    recovering: false,
                    attempted_other: false,
                    probe_return: Effect::Wait,
                    mismatch: false,
                    mismatch_persist: false,
                    write_failed: false,
                    pre_failure: false,
                    failed_start: false,
                    settled: false,
                    accepted: false,
                    activated: false,
                    adopted: false,
                    unsafe_effect: false,
                    wrong_activation: false,
                    mismatch_retired: false,
                    pre_failure_pending: false,
                }
            })
            .collect()
    }
    fn actions(&self, s: &State, a: &mut Vec<Action>) {
        if s.settled {
            if s.mismatch_retired {
                a.push(Action::Reconnect);
            } else if s.worker == Worker::New && !s.failed_start {
                a.push(Action::Die);
            }
            return;
        }
        if s.recovering {
            a.push(Action::Recover);
            return;
        }
        if s.mismatch {
            if !s.mismatch_persist {
                a.push(Action::PersistMismatch);
                if !s.failed_start {
                    a.push(Action::Die);
                }
            }
            return;
        }
        if s.phase.is_some() && !s.crash_used {
            a.push(Action::Crash);
        }
        if s.phase.is_some() && s.worker != Worker::Dead && !s.failed_start {
            a.push(Action::Die);
        }
        if matches!(s.effect, Effect::AdvancePhase(_)) && !s.write_failed {
            a.push(Action::WriteFailure);
        }
        if s.phase.is_some()
            && !s.attempted_other
            && (s.crash_used
                || (s.phase == Some(Phase::AwaitingReadiness) && s.effect == Effect::Wait))
        {
            a.push(Action::OtherCaller);
        }
        if s.phase == Some(Phase::Prepared) && !s.pre_failure {
            a.push(Action::PreFailure);
        }
        if s.effect == Effect::StartWorker && !s.failed_start {
            a.push(Action::StartFailure);
            a.push(Action::AmbiguousStartFailure);
        }
        if s.effect == Effect::Wait && s.phase.is_some() {
            a.push(Action::Observe);
        } else {
            a.push(Action::Apply);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Apply => {
                let effect = if self.0 == Mutant::Move && s.effect == Effect::Refuse && s.move_owns
                {
                    Effect::WriteIntent
                } else {
                    s.effect
                };
                match effect {
                    Effect::Refuse => n.settled = true,
                    Effect::WriteIntent => {
                        n.phase = Some(Phase::Prepared);
                        n.accepted = true;
                        n.effect = launch(n.phase, true, false);
                    }
                    Effect::AdvancePhase(Phase::Swapping) => {
                        n.phase = Some(Phase::Swapping);
                        n.effect = if s.worker == Worker::Dead {
                            launch(n.phase, true, false)
                        } else {
                            pre_stop(true)
                        };
                    }
                    Effect::StopWorker => {
                        n.unsafe_effect |= s.move_owns
                            || (s.attempted_other && s.worker == Worker::New && !s.settled);
                        n.worker = Worker::Dead;
                        n.effect = launch(n.phase, true, false);
                    }
                    Effect::StartWorker => {
                        n.unsafe_effect |= s.move_owns || s.worker == Worker::New;
                        n.worker = Worker::New;
                        n.effect = worker_started();
                    }
                    Effect::AdvancePhase(Phase::AwaitingReadiness) => {
                        n.phase = Some(Phase::AwaitingReadiness);
                        n.effect = Effect::Wait;
                    }
                    Effect::RetireIntent => {
                        n.phase = None;
                        n.settled = true;
                        n.pre_failure_pending = false;
                    }
                    Effect::ActivateIntent => {
                        n.phase = None;
                        n.settled = true;
                        n.activated = true;
                    }
                    Effect::ProbeDeadAndSettle => {
                        if s.worker == Worker::Dead {
                            n.phase = None;
                            n.pre_failure_pending = false;
                            n.effect = launch(None, true, false);
                        } else {
                            n.effect = s.probe_return;
                        }
                    }
                    _ => return None,
                }
            }
            Action::Crash => {
                n.crash_used = true;
                n.pre_failure_pending = false;
                n.recovering = true;
                n.effect = Effect::Wait;
            }
            Action::Recover => {
                n.recovering = false;
                let liveness = if s.worker == Worker::Dead {
                    "dead"
                } else {
                    "alive"
                };
                match recovery(liveness, s.phase.is_some(), true) {
                    Recovery::Dead => {
                        n.phase = None;
                        n.effect = launch(None, true, false);
                    }
                    Recovery::Starting => {
                        n.effect = Effect::Wait;
                    }
                    _ => return None,
                }
            }
            Action::OtherCaller => {
                n.attempted_other = true;
                if self.0 == Mutant::SkipProbe && s.worker != Worker::Dead {
                    n.unsafe_effect = true;
                }
                n.probe_return = s.effect;
                n.effect = if self.0 == Mutant::SkipProbe {
                    Effect::StopWorker
                } else {
                    launch(s.phase, false, true)
                };
            }
            Action::PreFailure => {
                n.pre_failure = true;
                n.pre_failure_pending = true;
                n.effect = if self.0 == Mutant::PreFailure {
                    Effect::Wait
                } else {
                    pre_stop(false)
                };
            }
            Action::WriteFailure => {
                n.write_failed = true;
                if s.phase == Some(Phase::Prepared) {
                    n.pre_failure = true;
                    n.pre_failure_pending = true;
                    n.effect = pre_stop(false);
                } else {
                    n.recovering = true;
                    n.effect = Effect::Wait;
                }
            }
            Action::PersistMismatch => n.mismatch_persist = true,
            Action::AmbiguousStartFailure => {
                n.failed_start = true;
                n.worker = Worker::New;
                n.recovering = true;
                n.effect = Effect::Wait;
            }
            Action::StartFailure => {
                n.failed_start = true;
                n.recovering = true;
                n.effect = Effect::Wait;
            }
            Action::Die => {
                n.settled = false;
                n.pre_failure_pending = false;
                n.worker = Worker::Dead;
                n.mismatch = false;
                n.failed_start = true;
                n.recovering = true;
            }
            Action::Observe => {
                let desired = if s.empty_build { "" } else { "new" };
                let observed = if s.worker == Worker::Old || s.wrong_build {
                    "old"
                } else {
                    "new"
                };
                let out = step(
                    !s.wrong_target,
                    true,
                    s.failure,
                    s.phase,
                    desired,
                    Some(if self.0 == Mutant::Build {
                        "new"
                    } else {
                        observed
                    }),
                );
                match out {
                    Effect::Wait => {
                        n.wrong_target = false;
                    }
                    Effect::RetireIntent
                        if self.0 == Mutant::Prepared && s.phase == Some(Phase::Prepared) =>
                    {
                        n.settled = true;
                    }
                    Effect::RetireIntent => n.effect = Effect::RetireIntent,
                    Effect::ActivateIntent => {
                        n.wrong_activation |=
                            s.failure || s.wrong_target || (!s.empty_build && observed != "new");
                        let native = if !s.identity_differs {
                            Effect::Wait
                        } else if self.0 == Mutant::Identity {
                            Effect::AdoptNativeSession
                        } else {
                            native_identity(
                                Some("prior"),
                                "new",
                                if s.unused { Some("prior") } else { None },
                            )
                        };
                        match native {
                            Effect::RejectIdentityMismatch if self.0 == Mutant::RetireMismatch => {
                                n.mismatch_retired = true;
                                n.effect = Effect::RetireIntent;
                            }
                            Effect::RejectIdentityMismatch => {
                                n.mismatch = true;
                            }
                            Effect::AdoptNativeSession => {
                                n.adopted = true;
                                n.effect = Effect::ActivateIntent;
                            }
                            Effect::Wait => n.effect = Effect::ActivateIntent,
                            _ => unreachable!(),
                        }
                    }
                    _ => unreachable!("observation returned an unrelated effect"),
                }
            }
            Action::Reconnect => {
                n.adopted = true;
                n.mismatch_retired = false;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            // Only worker-replacement effects are in this protocol: no
            // checkpoint or environment teardown is emitted.
            Property::always("restart effects only", |_, s: &State| {
                matches!(
                    s.effect,
                    Effect::Refuse
                        | Effect::WriteIntent
                        | Effect::ProbeDeadAndSettle
                        | Effect::AdvancePhase(_)
                        | Effect::StopWorker
                        | Effect::StartWorker
                        | Effect::AdoptNativeSession
                        | Effect::ActivateIntent
                        | Effect::RetireIntent
                        | Effect::RejectIdentityMismatch
                        | Effect::Wait
                )
            }),
            Property::always("safe effects", |_, s: &State| !s.unsafe_effect),
            Property::always("build", |_, s: &State| !s.wrong_activation),
            Property::always("prepared", |_, s: &State| {
                !(s.settled && s.phase == Some(Phase::Prepared))
            }),
            Property::always("identity", |_, s: &State| {
                !s.adopted || !s.identity_differs || s.unused
            }),
            Property::always("pre failure", |_, s: &State| {
                !(s.pre_failure_pending && s.effect == Effect::Wait)
            }),
            Property::always("settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s) || s.settled || s.mismatch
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
        (Mutant::Move, "safe effects"),
        (Mutant::SkipProbe, "safe effects"),
        (Mutant::PreFailure, "pre failure"),
    ] {
        let checker = Restart(mutant).checker().spawn_bfs().join();
        println!("{mutant:?}: {:?}", checker.assert_any_discovery(property));
    }
}
