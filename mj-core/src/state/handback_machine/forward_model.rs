//! Forwarding a child's question follows the child's durable lifecycle.
use super::fault_budget::{Fault, FaultBudget};
use crate::mailbox::delivery_machine::{OutboxRow, RowDecision, RowEvent, apply_row};
use crate::state::SessionState;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    // The stopped record, pending question, and outbox row survive crashes.
    stopped: bool,
    question_waiting: bool,
    row_pending: bool,
    pruned: bool,
    forwarded_after_stop: bool,
    daemon_up: bool,
    worker_up: bool,
    observed: bool,
    due: bool,
    query_reply: Option<(bool, bool)>,
    forward_reply: bool,
    stop_reply: bool,
    prune_reply: bool,
}
macro_rules! forward_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
forward_actions! {
    CrashDaemon => [DaemonCrash], RestartDaemon => [],
    CrashWorker => [WorkerCrash], RestartWorker => [],
    QueryStore => [SnapshotRead], QueryReply => [], LoseQueryReply => [],
    Stop => [StopWrite], StopReply => [], LoseStopReply => [],
    Forward => [ForwardWrite], ForwardReply => [], LoseForwardReply => [],
    Prune => [PruneWrite], PruneReply => [], LosePruneReply => [],
}
struct ForwardModel {
    ignore_state: bool,
    ignore_prune: bool,
}
impl ForwardModel {
    fn required_faults() -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
    fn lifecycle(stopped: bool) -> SessionState {
        if stopped {
            SessionState::Stopped
        } else {
            SessionState::Running
        }
    }
}
impl Model for ForwardModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Self::required_faults();
        let initial = State {
            faults: FaultBudget::new(required, required),
            stopped: false,
            question_waiting: true,
            row_pending: false,
            pruned: false,
            forwarded_after_stop: false,
            daemon_up: true,
            worker_up: true,
            observed: false,
            due: false,
            query_reply: None,
            forward_reply: false,
            stop_reply: false,
            prune_reply: false,
        };
        let mut prior_prune = initial.clone();
        prior_prune.stopped = true;
        prior_prune.question_waiting = false;
        prior_prune.pruned = true;
        prior_prune.prune_reply = true;
        vec![initial, prior_prune]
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
        if s.daemon_up && !s.observed && s.query_reply.is_none() {
            out.push(Action::QueryStore);
        }
        if s.daemon_up && s.query_reply.is_some() {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::SnapshotRead) {
                out.push(Action::LoseQueryReply);
            }
        }
        if s.daemon_up && !s.stopped && !s.stop_reply {
            out.push(Action::Stop);
        }
        if s.daemon_up && s.stop_reply {
            out.push(Action::StopReply);
            if s.faults.available(Fault::StopWrite) {
                out.push(Action::LoseStopReply);
            }
        }
        if s.daemon_up && s.observed && s.due && !s.forward_reply {
            out.push(Action::Forward);
        }
        if s.daemon_up && s.forward_reply {
            out.push(Action::ForwardReply);
            if s.faults.available(Fault::ForwardWrite) {
                out.push(Action::LoseForwardReply);
            }
        }
        if s.daemon_up && s.row_pending && !s.prune_reply {
            out.push(Action::Prune);
        }
        if s.daemon_up && s.prune_reply {
            out.push(Action::PruneReply);
            if s.faults.available(Fault::PruneWrite) {
                out.push(Action::LosePruneReply);
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.observed = false;
                n.due = false;
                n.query_reply = None;
                n.forward_reply = false;
                n.stop_reply = false;
                n.prune_reply = false;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::QueryStore => n.query_reply = Some((s.stopped, s.question_waiting)),
            Action::QueryReply => {
                let (stopped, question) = s.query_reply?;
                n.query_reply = None;
                n.observed = true;
                // Startup reconciliation reads the durable question and uses
                // the same lifecycle predicate as the store writer.
                n.due = question && Self::lifecycle(stopped).can_receive_child_work();
            }
            Action::LoseQueryReply => {
                n.query_reply = None;
                n.faults.fire(Fault::SnapshotRead);
            }
            Action::Stop => {
                n.stopped = true;
                n.stop_reply = true;
            }
            Action::StopReply => n.stop_reply = false,
            Action::LoseStopReply => {
                n.stop_reply = false;
                n.observed = false;
                n.due = false;
                n.faults.fire(Fault::StopWrite);
            }
            Action::Forward => {
                let receivable = Self::lifecycle(s.stopped).can_receive_child_work();
                if (receivable || self.ignore_state) && !s.row_pending && !s.pruned {
                    n.row_pending = true;
                    n.forwarded_after_stop = s.stopped;
                }
                n.due = false;
                n.forward_reply = true;
            }
            Action::ForwardReply => n.forward_reply = false,
            Action::LoseForwardReply => {
                n.forward_reply = false;
                n.observed = false;
                n.faults.fire(Fault::ForwardWrite);
            }
            Action::Prune => {
                if Self::lifecycle(s.stopped).can_receive_child_work() || self.ignore_prune {
                    return None;
                }
                let row = OutboxRow {
                    accepted: false,
                    failure: None,
                    accepted_command_id: None,
                    accepted_ordinal: None,
                    attempt_id: None,
                    attempt_command_id: None,
                    uncertain_reason: None,
                };
                if !matches!(
                    apply_row(
                        &row,
                        RowEvent::Prune {
                            reason: "child cannot receive work".into()
                        }
                    ),
                    RowDecision::Pruned
                ) {
                    return None;
                }
                n.row_pending = false;
                n.pruned = true;
                n.prune_reply = true;
            }
            Action::PruneReply => n.prune_reply = false,
            Action::LosePruneReply => {
                n.prune_reply = false;
                n.faults.fire(Fault::PruneWrite);
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![
            Property::always("no_forward_to_stopped_child", |_, s: &State| {
                !s.forwarded_after_stop
            }),
            Property::always("stopped_child_question_is_pruned", |m, s: &State| {
                !s.stopped || !s.row_pending || !crate::model_check::is_terminal(m, s)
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
                    Fault::SnapshotRead => {
                        Property::sometimes("query_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::SnapshotRead)
                        })
                    }
                    Fault::StopWrite => {
                        Property::sometimes("stop_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::StopWrite)
                        })
                    }
                    Fault::ForwardWrite => {
                        Property::sometimes("forward_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::ForwardWrite)
                        })
                    }
                    Fault::PruneWrite => {
                        Property::sometimes("prune_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::PruneWrite)
                        })
                    }
                    _ => unreachable!("fault is not used by forward scenario"),
                });
            }
        }
        props
    }
}
#[test]
fn stopped_child_does_not_receive_forwarded_questions() {
    let started = std::time::Instant::now();
    let model = ForwardModel {
        ignore_state: false,
        ignore_prune: false,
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
fn stopped_child_receives_forwarded_question_mutant() {
    let checker = ForwardModel {
        ignore_state: true,
        ignore_prune: false,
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
    checker.assert_any_discovery("no_forward_to_stopped_child");
}
#[test]
fn stale_question_is_not_pruned_mutant() {
    let checker = ForwardModel {
        ignore_state: false,
        ignore_prune: true,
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
    checker.assert_any_discovery("stopped_child_question_is_pruned");
}
