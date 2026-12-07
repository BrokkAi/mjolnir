//! The daemon and child worker lose volatile state independently.
use super::*;
use crate::mailbox::delivery_machine::{OutboxRow, RowDecision, RowEvent, apply_row};
use crate::subagent::SubagentFinishIdentity;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    // Durable child journal, daemon store, and parent journal.
    handback: bool,
    noticed: bool,
    marker: bool,
    row: bool,
    outbox_pending: bool,
    parent_accepted: bool,
    receipt: bool,
    // Volatile coordinator and worker state.
    daemon_up: bool,
    daemon_observed: bool,
    worker_up: bool,
    pending_local_finish: bool,
    peer_inflight: bool,
    parent_turn_ended: bool,
    parked: bool,
    // Each crash may happen at most once, and witnesses name its window.
    daemon_crashed: bool,
    worker_crashed: bool,
    daemon_notice_window: bool,
    worker_receipt_window: bool,
    worker_pending_window: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    Notice,
    DaemonCrash,
    RestartDaemon,
    PeerSend,
    ParentAccept,
    RecordReceipt,
    WorkerCrash,
    RestartWorker,
    Settle,
    Deliver,
    ParentEnd,
    Park,
}
struct CrashModel;
fn identity() -> SubagentFinishIdentity {
    SubagentFinishIdentity::Turn {
        start_position: 1,
        completed_ordinal: 1,
        state: "completed".into(),
    }
}
impl Model for CrashModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            handback: true,
            noticed: false,
            marker: false,
            row: false,
            outbox_pending: false,
            parent_accepted: false,
            receipt: false,
            daemon_up: true,
            daemon_observed: true,
            worker_up: true,
            pending_local_finish: true,
            peer_inflight: false,
            parent_turn_ended: false,
            parked: false,
            daemon_crashed: false,
            worker_crashed: false,
            daemon_notice_window: false,
            worker_receipt_window: false,
            worker_pending_window: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.daemon_up && s.daemon_observed && !s.noticed {
            out.push(Action::Notice);
        }
        if s.daemon_up && !s.daemon_crashed && !s.parked {
            out.push(Action::DaemonCrash);
        }
        if !s.daemon_up {
            out.push(Action::RestartDaemon);
        }
        if s.worker_up && !s.parked && s.pending_local_finish {
            out.push(Action::PeerSend);
        }
        if s.peer_inflight && !s.parent_accepted {
            out.push(Action::ParentAccept);
        }
        if s.peer_inflight && s.parent_accepted && !s.receipt {
            out.push(Action::RecordReceipt);
        }
        if s.worker_up && !s.worker_crashed && !s.parked {
            out.push(Action::WorkerCrash);
        }
        if !s.worker_up {
            out.push(Action::RestartWorker);
        }
        if s.daemon_up && s.daemon_observed && s.noticed && !s.marker {
            out.push(Action::Settle);
        }
        if s.outbox_pending {
            out.push(Action::Deliver);
        }
        if s.parent_accepted && !s.parent_turn_ended {
            out.push(Action::ParentEnd);
        }
        if s.daemon_up
            && s.worker_up
            && s.marker
            && s.parent_turn_ended
            && !s.peer_inflight
            && !s.parked
        {
            out.push(Action::Park);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Notice => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::MarkNoticed) {
                    return None;
                }
                n.noticed = true;
            }
            Action::DaemonCrash => {
                n.daemon_up = false;
                n.daemon_observed = false;
                n.daemon_crashed = true;
                n.daemon_notice_window = s.noticed && !s.marker;
            }
            Action::RestartDaemon => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    ..Default::default()
                };
                n.daemon_up = true;
                n.daemon_observed = s.worker_up
                    && s.handback
                    && recover(&image).contains(&ChildEffect::EnqueueReport);
            }
            Action::PeerSend => {
                n.pending_local_finish = false;
                n.peer_inflight = true;
            }
            Action::ParentAccept => {
                n.parent_accepted = true;
            }
            Action::RecordReceipt => {
                let (_, effects) =
                    peer_finish_step(&PeerFinishState::Submitted, PeerOutcome::Accepted(1));
                if !effects.contains(&PeerEffect::RecordReceipt(1)) {
                    return None;
                }
                n.receipt = true;
                n.peer_inflight = false;
            }
            Action::WorkerCrash => {
                n.worker_up = false;
                n.pending_local_finish = false;
                n.peer_inflight = false;
                n.worker_crashed = true;
                n.worker_receipt_window = s.peer_inflight && s.parent_accepted && !s.receipt;
                n.worker_pending_window = s.pending_local_finish;
            }
            Action::RestartWorker => {
                n.worker_up = true;
                if s.daemon_up && !s.daemon_observed {
                    let image = ChildFinishImage {
                        completed_ordinal: 1,
                        noticed_turn: s.noticed.then_some(1),
                        ..Default::default()
                    };
                    n.daemon_observed =
                        s.handback && recover(&image).contains(&ChildEffect::EnqueueReport);
                }
            }
            Action::Settle => {
                let image = ChildFinishImage {
                    confirmed_ordinal: s.receipt.then_some(1),
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                match settlement_plan(&image, &identity()) {
                    SettlementPlan::InsertAccepted { ordinal } => {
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
                                RowEvent::PeerAccepted {
                                    command_id: "plain".into(),
                                    ordinal
                                }
                            ),
                            RowDecision::Accepted { .. }
                        ) {
                            return None;
                        }
                        n.marker = true;
                        n.row = true;
                    }
                    SettlementPlan::InsertPending { .. } => {
                        n.marker = true;
                        n.row = true;
                        n.outbox_pending = true;
                    }
                    SettlementPlan::Skip(_) => return None,
                }
            }
            Action::Deliver => {
                n.outbox_pending = false;
                n.parent_accepted = true;
            }
            Action::ParentEnd => n.parent_turn_ended = true,
            Action::Park => {
                n.parked = true;
                n.pending_local_finish = false;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("marker_and_row_commit_together", |_, s: &State| {
                s.marker == s.row
            }),
            Property::always("receipt_requires_parent_acceptance", |_, s: &State| {
                !s.receipt || s.parent_accepted
            }),
            Property::always("crash_recovery_settles", |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || (s.daemon_up
                        && s.worker_up
                        && s.parked
                        && s.marker
                        && s.row
                        && s.parent_accepted
                        && !s.outbox_pending)
            }),
            Property::always("crashed_processes_drop_volatile_state", |_, s: &State| {
                (s.daemon_up || !s.daemon_observed)
                    && (s.worker_up || (!s.pending_local_finish && !s.peer_inflight))
            }),
            Property::sometimes("worker_pending_finish_crash_reachable", |_, s: &State| {
                s.worker_pending_window
            }),
            Property::sometimes("daemon_notice_crash_reachable", |_, s: &State| {
                s.daemon_notice_window
            }),
            Property::sometimes("worker_receipt_crash_reachable", |_, s: &State| {
                s.worker_receipt_window
            }),
            Property::sometimes("both_crashes_recover", |_, s: &State| {
                s.daemon_notice_window
                    && s.worker_receipt_window
                    && s.daemon_up
                    && s.worker_up
                    && s.parked
            }),
        ]
    }
}
#[test]
fn daemon_and_worker_crashes_recover_from_durable_state() {
    let started = std::time::Instant::now();
    let model = CrashModel;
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
