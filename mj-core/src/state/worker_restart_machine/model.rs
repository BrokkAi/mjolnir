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
    SameOpControllerSkipProbe,
    SameOpStagingDoubleStart,
    ForeignTarget,
    PrematureReady,
    StartBeforeAwaitingReadiness,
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
    ready: bool,
    incomplete_seen: bool,
    premature_settlement: bool,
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
    other_attempted: bool,
    same_retry_used: bool,
    probe_return: Effect,
    mismatch: bool,
    mismatch_persist: bool,
    write_failed: bool,
    pre_failure: bool,
    failed_start: bool,
    ambiguous_start: bool,
    duplicate_after_ambiguous: bool,
    settled: bool,
    accepted: bool,
    activated: bool,
    activated_from_prepared: bool,
    stop_after_pre_failure: bool,
    adopted: bool,
    unsafe_effect: bool,
    wrong_activation: bool,
    wrong_target_effect: bool,
    wrong_target_retirement: bool,
    mismatch_retired: bool,
    pre_failure_pending: bool,
}
#[derive(Clone, Debug, PartialEq)]
enum Action {
    Apply,
    Crash,
    Recover,
    OtherCaller,
    SameOpControllerRetry,
    SameOpStagingRetry,
    Observe,
    WorkerReady,
    WorkerFailed,
    Die,
    PreFailure,
    StartFailure,
    AmbiguousStartFailure,
    WriteFailure,
    PersistMismatch,
    Reconnect,
}
struct Restart(Mutant);

impl Restart {
    /// A successful launch gate records AwaitingReadiness before spawning.
    fn launch_effect(&self, phase: Option<Phase>, same: bool, probe_launched: bool) -> Effect {
        let effect = launch(phase, same, probe_launched);
        if effect == Effect::StartWorker && self.0 != Mutant::StartBeforeAwaitingReadiness {
            before_start_worker()
        } else {
            effect
        }
    }
}

impl Model for Restart {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        (0..128)
            // Move refusal has no other inputs. Unused identity matters only
            // when it changed; a failed boot refuses regardless of build or ID.
            .filter(|bits| {
                (bits & 1 == 0 || *bits == 1)
                    && !(bits & 16 == 0 && bits & 32 != 0)
                    && !(bits & 8 != 0 && bits & (2 | 16 | 32 | 64) != 0)
            })
            .map(|bits| {
                let move_owns = bits & 1 != 0;
                State {
                    effect: admission(move_owns, false),
                    phase: None,
                    worker: Worker::Old,
                    ready: true,
                    incomplete_seen: false,
                    premature_settlement: false,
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
                    other_attempted: false,
                    same_retry_used: false,
                    probe_return: Effect::Wait,
                    mismatch: false,
                    mismatch_persist: false,
                    write_failed: false,
                    pre_failure: false,
                    failed_start: false,
                    ambiguous_start: false,
                    duplicate_after_ambiguous: false,
                    settled: false,
                    accepted: false,
                    activated: false,
                    activated_from_prepared: false,
                    stop_after_pre_failure: false,
                    adopted: false,
                    unsafe_effect: false,
                    wrong_activation: false,
                    wrong_target_effect: false,
                    wrong_target_retirement: false,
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
            && !s.other_attempted
            && s.effect != Effect::ProbeDeadAndSettle
            && (s.crash_used
                || (s.phase == Some(Phase::AwaitingReadiness) && s.effect == Effect::Wait))
        {
            a.push(Action::OtherCaller);
        }
        if matches!(s.phase, Some(Phase::Swapping | Phase::AwaitingReadiness))
            && s.effect == Effect::Wait
            && !s.same_retry_used
        {
            a.push(Action::SameOpControllerRetry);
            a.push(Action::SameOpStagingRetry);
        }
        if s.phase == Some(Phase::Prepared) && !s.pre_failure {
            a.push(Action::PreFailure);
        }
        if s.effect == Effect::StartWorker && !s.failed_start {
            a.push(Action::StartFailure);
            a.push(Action::AmbiguousStartFailure);
        }
        if s.worker == Worker::New && !s.ready && !s.failure {
            a.push(Action::WorkerReady);
            if s.effect == Effect::Wait {
                a.push(Action::WorkerFailed);
            }
        }
        if s.effect == Effect::Wait && s.phase.is_some() {
            if s.ready || s.failure || !s.incomplete_seen {
                a.push(Action::Observe);
            }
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
                            self.launch_effect(n.phase, true, false)
                        } else {
                            pre_stop(true)
                        };
                    }
                    Effect::StopWorker => {
                        n.unsafe_effect |= s.move_owns
                            || (s.attempted_other && s.worker != Worker::Dead && !s.settled);
                        n.stop_after_pre_failure |= s.pre_failure_pending;
                        n.worker = Worker::Dead;
                        n.ambiguous_start = false;
                        n.effect = self.launch_effect(n.phase, true, false);
                    }
                    Effect::StartWorker => {
                        n.duplicate_after_ambiguous |= s.worker == Worker::New && s.ambiguous_start;
                        n.unsafe_effect |= s.move_owns || s.worker == Worker::New;
                        n.worker = Worker::New;
                        n.failure = false;
                        n.ready = false;
                        n.incomplete_seen = false;
                        n.effect = if s.phase == Some(Phase::Swapping) {
                            before_start_worker()
                        } else {
                            Effect::Wait
                        };
                    }
                    Effect::AdvancePhase(Phase::AwaitingReadiness) => {
                        n.phase = Some(Phase::AwaitingReadiness);
                        n.effect = if s.worker == Worker::New {
                            Effect::Wait
                        } else {
                            Effect::StartWorker
                        };
                    }
                    Effect::RetireIntent => {
                        n.phase = None;
                        n.settled = true;
                        n.pre_failure_pending = false;
                    }
                    Effect::ActivateIntent => {
                        n.activated_from_prepared |= s.phase == Some(Phase::Prepared);
                        n.phase = None;
                        n.settled = true;
                        n.activated = true;
                    }
                    Effect::ProbeDeadAndSettle => {
                        n.attempted_other = false;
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
                n.attempted_other = false;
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
                        n.effect = launch(s.phase, false, false);
                    }
                    Recovery::Starting => {
                        n.effect = Effect::Wait;
                    }
                    _ => return None,
                }
            }
            Action::OtherCaller => {
                n.attempted_other = true;
                n.other_attempted = true;
                n.probe_return = s.effect;
                n.effect = if self.0 == Mutant::SkipProbe {
                    Effect::StopWorker
                } else {
                    launch(s.phase, false, true)
                };
            }
            Action::SameOpControllerRetry => {
                n.same_retry_used = true;
                n.attempted_other = true;
                n.probe_return = s.effect;
                n.effect = if self.0 == Mutant::SameOpControllerSkipProbe {
                    Effect::StopWorker
                } else {
                    self.launch_effect(s.phase, true, true)
                };
            }
            Action::SameOpStagingRetry => {
                n.same_retry_used = true;
                let decision = if self.0 == Mutant::SameOpStagingDoubleStart {
                    Effect::StartWorker
                } else {
                    self.launch_effect(s.phase, true, false)
                };
                // Refusal returns to the existing worker without settling it.
                if decision != Effect::Refuse {
                    n.effect = decision;
                }
            }
            Action::PreFailure => {
                n.pre_failure = true;
                n.pre_failure_pending = true;
                n.effect = if self.0 == Mutant::PreFailure {
                    Effect::StopWorker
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
                n.ambiguous_start = true;
                n.worker = Worker::New;
                n.failure = false;
                n.ready = false;
                n.incomplete_seen = false;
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
                n.attempted_other = false;
                n.pre_failure_pending = false;
                n.worker = Worker::Dead;
                n.ambiguous_start = false;
                n.ready = false;
                n.mismatch = false;
                n.failed_start = true;
                n.recovering = true;
            }
            Action::WorkerReady => n.ready = true,
            Action::WorkerFailed => n.failure = true,
            Action::Observe => {
                let desired = if s.empty_build { "" } else { "new" };
                let observed = if s.worker == Worker::Old || s.wrong_build {
                    "old"
                } else {
                    "new"
                };
                let out = step(
                    !s.wrong_target || self.0 == Mutant::ForeignTarget,
                    s.ready || self.0 == Mutant::PrematureReady,
                    s.failure,
                    if self.0 == Mutant::Prepared && s.phase == Some(Phase::Prepared) {
                        Some(Phase::Swapping)
                    } else {
                        s.phase
                    },
                    desired,
                    Some(if self.0 == Mutant::Build {
                        "new"
                    } else {
                        observed
                    }),
                );
                if !s.ready && !s.failure {
                    n.incomplete_seen = true;
                    n.premature_settlement |= out != Effect::Wait;
                }
                n.wrong_target_effect |=
                    s.wrong_target && matches!(out, Effect::ActivateIntent | Effect::RetireIntent);
                n.wrong_target_retirement |= s.wrong_target
                    && out == Effect::RetireIntent
                    && (s.failure || (!s.empty_build && observed != "new"));
                match out {
                    Effect::Wait => {
                        n.wrong_target = false;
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
        let properties = vec![
            Property::always("incomplete readiness", |_, s: &State| {
                !s.premature_settlement
            }),
            Property::always("safe effects", |_, s: &State| !s.unsafe_effect),
            Property::always("ambiguous start", |_, s: &State| {
                !s.duplicate_after_ambiguous
            }),
            Property::always("build", |_, s: &State| !s.wrong_activation),
            Property::always("foreign target", |_, s: &State| !s.wrong_target_effect),
            Property::always("foreign target retirement", |_, s: &State| {
                !s.wrong_target_retirement
            }),
            Property::always("prepared", |_, s: &State| !s.activated_from_prepared),
            Property::always("identity", |_, s: &State| {
                !s.adopted || !s.identity_differs || s.unused
            }),
            Property::always("pre failure", |_, s: &State| !s.stop_after_pre_failure),
            Property::always("settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s) || s.settled || s.mismatch
            }),
        ];
        let wanted: &[&str] = match self.0 {
            Mutant::None => return properties,
            Mutant::Build => &["build"],
            Mutant::Prepared => &["prepared"],
            Mutant::Identity | Mutant::RetireMismatch => &["identity"],
            Mutant::Move
            | Mutant::SkipProbe
            | Mutant::SameOpControllerSkipProbe
            | Mutant::SameOpStagingDoubleStart => &["safe effects"],
            Mutant::PreFailure => &["pre failure"],
            Mutant::ForeignTarget => &["foreign target", "foreign target retirement"],
            Mutant::PrematureReady => &["incomplete readiness"],
            Mutant::StartBeforeAwaitingReadiness => &["safe effects", "ambiguous start"],
        };
        properties
            .into_iter()
            .filter(|property| wanted.contains(&property.name))
            .collect()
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
        (Mutant::SameOpControllerSkipProbe, "safe effects"),
        (Mutant::SameOpStagingDoubleStart, "safe effects"),
        (Mutant::ForeignTarget, "foreign target"),
        (Mutant::PrematureReady, "incomplete readiness"),
        (Mutant::StartBeforeAwaitingReadiness, "safe effects"),
    ] {
        let checker = Restart(mutant).checker().spawn_bfs().join();
        println!("{mutant:?}: {:?}", checker.assert_any_discovery(property));
        if mutant == Mutant::StartBeforeAwaitingReadiness {
            println!(
                "ambiguous start: {:?}",
                checker.assert_any_discovery("ambiguous start")
            );
        }
        if mutant == Mutant::ForeignTarget {
            println!(
                "foreign target retirement: {:?}",
                checker.assert_any_discovery("foreign target retirement")
            );
        }
    }
}
