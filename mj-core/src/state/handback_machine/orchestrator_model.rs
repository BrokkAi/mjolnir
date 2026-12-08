//! The daemon asks about descendants before settling an orchestrator.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    daemon: bool,
    worker: bool,
    active: bool,
    reply: Option<bool>,
    observed: Option<bool>,
    finished: bool,
    unsafe_effect: bool,
    deferred_active: bool,
    retried_query: bool,
    report_after_descendants: bool,
    park_decided: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    CrashDaemon,
    RestartDaemon,
    CrashWorker,
    RestartWorker,
    Query,
    Reply,
    LoseReply,
    DescendantsSettle,
    Evaluate,
    DecidePark,
}
impl Action {
    fn all() -> &'static [Self] {
        use Action::*;
        &[
            CrashDaemon,
            RestartDaemon,
            CrashWorker,
            RestartWorker,
            Query,
            Reply,
            LoseReply,
            DescendantsSettle,
            Evaluate,
            DecidePark,
        ]
    }
    fn faults(&self) -> &'static [Fault] {
        match self {
            Self::CrashDaemon => &[Fault::DaemonCrash],
            Self::CrashWorker => &[Fault::WorkerCrash],
            Self::Query => &[Fault::Query],
            _ => &[],
        }
    }
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    SkipLookup,
    IgnoreActive,
    Stall,
}
struct Orchestrator {
    mutant: Mutant,
}
impl Model for Orchestrator {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Action::all()
            .iter()
            .flat_map(Action::faults)
            .fold(0, |a, f| a | f.bit());
        vec![State {
            faults: FaultBudget::new(required, required),
            daemon: true,
            worker: true,
            active: true,
            reply: None,
            observed: None,
            finished: false,
            unsafe_effect: false,
            deferred_active: false,
            retried_query: false,
            report_after_descendants: false,
            park_decided: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        use Action::*;
        if s.daemon && s.faults.available(Fault::DaemonCrash) {
            out.push(CrashDaemon)
        }
        if !s.daemon {
            out.push(RestartDaemon)
        }
        if s.worker && s.faults.available(Fault::WorkerCrash) {
            out.push(CrashWorker)
        }
        if !s.worker {
            out.push(RestartWorker)
        }
        if s.daemon && s.reply.is_none() && s.observed.is_none() && !s.finished {
            out.push(Query)
        }
        if s.daemon && s.reply.is_some() {
            out.push(Reply);
            if s.faults.available(Fault::Query) {
                out.push(LoseReply)
            }
        }
        if s.active {
            out.push(DescendantsSettle)
        }
        if s.daemon && !s.finished {
            out.push(Evaluate)
        }
        if s.daemon && s.finished && !s.park_decided {
            out.push(DecidePark);
        }
    }
    fn next_state(&self, s: &State, a: Action) -> Option<State> {
        use Action::*;
        let mut n = s.clone();
        match a {
            CrashDaemon => {
                n.daemon = false;
                n.reply = None;
                n.observed = None;
                n.finished = false;
                n.faults.fire(Fault::DaemonCrash)
            }
            RestartDaemon => {
                n.daemon = true;
                let image = ChildFinishImage {
                    orchestrator: true,
                    active_children: None,
                    ..Default::default()
                };
                debug_assert!(recover(&image).contains(&ChildEffect::CheckChildren));
            }
            CrashWorker => {
                n.worker = false;
                n.faults.fire(Fault::WorkerCrash)
            }
            RestartWorker => n.worker = true,
            Query => {
                n.reply = Some(s.active);
                n.retried_query |= s.faults.fired(Fault::Query);
            }
            Reply => {
                n.observed = s.reply;
                n.reply = None
            }
            LoseReply => {
                n.reply = None;
                n.faults.fire(Fault::Query)
            }
            DescendantsSettle => {
                n.active = false;
                n.observed = None
            }
            DecidePark => {
                let image = ChildFinishImage {
                    report_fact: Some(ReportFact::Told),
                    parent_wait: Some(false),
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::Park) {
                    return None;
                }
                n.park_decided = true;
                n.unsafe_effect |= s.active;
            }
            Evaluate => {
                let active = match (self.mutant, s.observed) {
                    (Mutant::SkipLookup, None) => Some(false),
                    (Mutant::IgnoreActive, Some(true)) => Some(false),
                    (_, v) => v,
                };
                let image = ChildFinishImage {
                    orchestrator: true,
                    active_children: active,
                    ..Default::default()
                };
                let effects = settle_child_step(&image);
                let acts = effects.iter().any(|e| {
                    matches!(
                        e,
                        ChildEffect::Remind | ChildEffect::EnqueueReport | ChildEffect::Park
                    )
                });
                if acts && self.mutant == Mutant::Stall {
                    return None;
                }
                if acts {
                    n.finished = true;
                    n.report_after_descendants |= !s.active;
                    n.unsafe_effect = s.active;
                } else if s.active
                    && effects.contains(&ChildEffect::Wait(WaitReason::Children))
                    && !s.deferred_active
                {
                    n.deferred_active = true;
                } else if s.observed == Some(true) && !s.active {
                    n.observed = None;
                } else {
                    return None;
                }
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![
            Property::sometimes("deferred_active", |_, s: &State| s.deferred_active),
            Property::sometimes("report_after_descendants", |_, s: &State| {
                s.report_after_descendants
            }),
            Property::sometimes("lost_query_retried", |_, s: &State| s.retried_query),
            Property::sometimes("park_after_descendants", |_, s: &State| {
                s.park_decided && !s.active
            }),
            Property::always("descendants_hold_settlement", |_, s: &State| {
                !s.unsafe_effect
            }),
            Property::always("settled_after_descendants", |m, s: &State| {
                !crate::model_check::is_terminal(m, s) || s.finished
            }),
        ];
        for action in Action::all() {
            for fault in action.faults() {
                properties.push(match fault {
                    Fault::DaemonCrash => Property::sometimes("daemon_crash", |_, s: &State| {
                        s.faults.fired(Fault::DaemonCrash)
                    }),
                    Fault::WorkerCrash => Property::sometimes("worker_crash", |_, s: &State| {
                        s.faults.fired(Fault::WorkerCrash)
                    }),
                    Fault::Query => Property::sometimes("query_reply_loss", |_, s: &State| {
                        s.faults.fired(Fault::Query)
                    }),
                    _ => unreachable!("add a witness for each action fault"),
                });
            }
        }
        properties
    }
}
#[test]
fn orchestrator_waits_for_descendants() {
    let now = std::time::Instant::now();
    let m = Orchestrator {
        mutant: Mutant::None,
    };
    crate::model_check::assert_acyclic(&m);
    let c = m.checker().spawn_bfs().join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        c.state_count(),
        c.unique_state_count(),
        now.elapsed()
    );
    c.assert_properties();
}
fn caught(mutant: Mutant) {
    let c = Orchestrator { mutant }.checker().spawn_bfs().join();
    for p in c.model().properties() {
        if p.expectation == stateright::Expectation::Sometimes
            && matches!(p.name, "daemon_crash" | "worker_crash" | "query_reply_loss")
        {
            c.assert_any_discovery(p.name);
        }
    }
    c.assert_any_discovery("descendants_hold_settlement");
}
#[test]
fn skipping_descendant_lookup_mutant() {
    caught(Mutant::SkipLookup)
}
#[test]
fn ignoring_active_descendants_mutant() {
    caught(Mutant::IgnoreActive)
}

#[test]
fn settlement_stalls_after_descendants_mutant() {
    let c = Orchestrator {
        mutant: Mutant::Stall,
    }
    .checker()
    .spawn_bfs()
    .join();
    for p in c.model().properties() {
        if p.expectation == stateright::Expectation::Sometimes
            && matches!(p.name, "daemon_crash" | "worker_crash" | "query_reply_loss")
        {
            c.assert_any_discovery(p.name);
        }
    }
    c.assert_any_discovery("settled_after_descendants");
}
