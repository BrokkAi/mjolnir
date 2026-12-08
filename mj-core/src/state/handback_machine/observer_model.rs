//! An observer is replaced when a parked child wakes for new input.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    // The noticed turn and wake request are durable; observer and query are not.
    noticed: Option<u64>,
    waking: bool,
    daemon_up: bool,
    worker_up: bool,
    observer_live: bool,
    observed: bool,
    query_reply: bool,
    redispatched: bool,
}
macro_rules! observer_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
observer_actions! {
    CrashDaemon => [DaemonCrash], RestartDaemon => [],
    CrashWorker => [WorkerCrash], RestartWorker => [],
    LoseObserver => [], Wake => [],
    QueryWorker => [Query], QueryReply => [], LoseQueryReply => [],
    Redispatch => [],
}
struct ObserverModel {
    forget_on_loss: bool,
}
impl ObserverModel {
    fn required_faults() -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
}
impl Model for ObserverModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Self::required_faults();
        vec![State {
            faults: FaultBudget::new(required, required),
            noticed: Some(1),
            waking: false,
            daemon_up: true,
            worker_up: true,
            observer_live: true,
            observed: false,
            query_reply: false,
            redispatched: false,
        }]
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
        if s.daemon_up && s.observer_live && !s.waking {
            out.push(Action::LoseObserver);
        }
        if s.daemon_up && s.worker_up && !s.observer_live && !s.waking {
            out.push(Action::Wake);
        }
        if s.daemon_up && s.worker_up && s.waking && !s.observed && !s.query_reply {
            out.push(Action::QueryWorker);
        }
        if s.daemon_up && s.query_reply {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::Query) {
                out.push(Action::LoseQueryReply);
            }
        }
        if s.daemon_up && s.waking && s.observed && !s.redispatched {
            out.push(Action::Redispatch);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.observer_live = false;
                n.observed = false;
                n.query_reply = false;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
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
            Action::QueryWorker => n.query_reply = true,
            Action::QueryReply => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed,
                    ..Default::default()
                };
                if !recover(&image).contains(&ChildEffect::EnqueueReport) {
                    return None;
                }
                n.query_reply = false;
                n.observed = true;
                n.observer_live = true;
            }
            Action::LoseQueryReply => {
                n.query_reply = false;
                n.faults.fire(Fault::Query);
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
        let mut props = vec![
            Property::always("settled_turn_not_redispatched", |_, s: &State| {
                !s.redispatched
            }),
            Property::always("waking_settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || (s.waking && s.daemon_up && s.worker_up && s.observed)
            }),
        ];
        for action in Action::all() {
            for fault in action.required_faults() {
                props.push(match fault {
                    Fault::DaemonCrash => {
                        Property::sometimes("daemon_crash_reachable", |_, s: &State| {
                            s.faults.fired(Fault::DaemonCrash)
                        })
                    }
                    Fault::WorkerCrash => {
                        Property::sometimes("worker_crash_reachable", |_, s: &State| {
                            s.faults.fired(Fault::WorkerCrash)
                        })
                    }
                    Fault::Query => {
                        Property::sometimes("query_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Query)
                        })
                    }
                    _ => unreachable!("fault is not used by observer scenario"),
                });
            }
        }
        props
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
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    checker.assert_properties();
}
#[test]
fn observer_loss_forgets_settled_turn_mutant() {
    let checker = ObserverModel {
        forget_on_loss: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("settled_turn_not_redispatched")
    );
}
