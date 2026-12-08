//! A correction and an accepted plain receipt may coexist after another
//! same-ordinal finish replaces the latest marker.
use super::bounded_journal::Journal;
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::subagent::SubagentFinishIdentity;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    // Durable rows, marker, parent acceptance, and worker receipt.
    correction: bool,
    plain: bool,
    plain_accepted: bool,
    later_row: bool,
    marker: Option<u8>,
    peer_accepted: Journal,
    receipts: Journal,
    unanswered: bool,
    // Volatile process state and request/reply slots.
    daemon_up: bool,
    worker_up: bool,
    peer_attempted: bool,
    peer_inflight: bool,
    peer_reply: bool,
    query_reply: Option<(u8, bool)>,
    observed_revision: Option<u8>,
    observed_receipt: bool,
    worker_revision: u8,
    a_reply: bool,
    b_reply: bool,
}
macro_rules! coexist_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
coexist_actions! {
    CrashDaemon => [DaemonCrash], RestartDaemon => [],
    CrashWorker => [WorkerCrash], RestartWorker => [],
    QueryWorker => [Query], QueryReply => [], LoseQueryReply => [],
    PeerSend => [], PeerAccept => [Peer], PeerReply => [], LosePeerReply => [], RecordReceipt => [],
    ReconcileA => [CoexistA], AReply => [], LoseAReply => [],
    ReconcileB => [CoexistB], BReply => [], LoseBReply => [],
}
struct CoexistModel {
    fake_receipt: bool,
}
fn turn(state: &str) -> SubagentFinishIdentity {
    SubagentFinishIdentity::Turn {
        start_position: 1,
        completed_ordinal: 7,
        state: state.into(),
    }
}
impl CoexistModel {
    fn required_faults() -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
    fn marker(s: &State) -> Option<SubagentFinishIdentity> {
        s.marker
            .map(|marker| turn(if marker == 1 { "completed" } else { "failed" }))
    }
}
impl Model for CoexistModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Self::required_faults();
        [false, true]
            .into_iter()
            .map(|unanswered| State {
                faults: FaultBudget::new(required, required),
                correction: false,
                plain: false,
                plain_accepted: false,
                later_row: false,
                marker: None,
                peer_accepted: Journal::default(),
                receipts: Journal::default(),
                unanswered,
                daemon_up: true,
                worker_up: true,
                peer_attempted: false,
                peer_inflight: false,
                peer_reply: false,
                query_reply: None,
                observed_revision: None,
                observed_receipt: false,
                worker_revision: 0,
                a_reply: false,
                b_reply: false,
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
        if s.daemon_up
            && s.worker_up
            && s.query_reply.is_none()
            && s.observed_revision != Some(s.worker_revision)
        {
            out.push(Action::QueryWorker);
        }
        if s.daemon_up && s.query_reply.is_some() {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::Query) {
                out.push(Action::LoseQueryReply);
            }
        }
        if s.worker_up && !s.peer_attempted {
            out.push(Action::PeerSend);
        }
        if s.worker_up && s.peer_inflight && !s.peer_accepted.contains_key(&1) {
            out.push(Action::PeerAccept);
        }
        if s.worker_up && s.peer_inflight && s.peer_accepted.contains_key(&1) && !s.peer_reply {
            out.push(Action::PeerReply);
            if s.faults.available(Fault::Peer) {
                out.push(Action::LosePeerReply);
            }
        }
        if s.worker_up && s.peer_reply {
            out.push(Action::RecordReceipt);
        }
        if s.daemon_up && s.observed_revision.is_some() && !s.a_reply {
            out.push(Action::ReconcileA);
        }
        if s.daemon_up && s.observed_revision.is_some() && !s.b_reply {
            out.push(Action::ReconcileB);
        }
        if s.daemon_up && s.a_reply {
            out.push(Action::AReply);
            if s.faults.available(Fault::CoexistA) {
                out.push(Action::LoseAReply);
            }
        }
        if s.daemon_up && s.b_reply {
            out.push(Action::BReply);
            if s.faults.available(Fault::CoexistB) {
                out.push(Action::LoseBReply);
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.query_reply = None;
                n.observed_revision = None;
                n.observed_receipt = false;
                n.a_reply = false;
                n.b_reply = false;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.peer_inflight = false;
                n.peer_reply = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::QueryWorker => {
                n.query_reply = Some((s.worker_revision, s.receipts.contains_key(&1)))
            }
            Action::QueryReply => {
                let (revision, receipt) = s.query_reply?;
                let image = ChildFinishImage {
                    completed_ordinal: 7,
                    ..Default::default()
                };
                if !recover(&image).contains(&ChildEffect::EnqueueReport) {
                    return None;
                }
                n.query_reply = None;
                n.observed_revision = Some(revision);
                n.observed_receipt = receipt || self.fake_receipt;
            }
            Action::LoseQueryReply => {
                n.query_reply = None;
                n.faults.fire(Fault::Query);
            }
            Action::PeerSend => {
                n.peer_attempted = true;
                n.peer_inflight = true;
            }
            Action::PeerAccept => n.peer_accepted.insert(1, 1),
            Action::PeerReply => n.peer_reply = true,
            Action::LosePeerReply => {
                let (_, effects) =
                    peer_finish_step(&PeerFinishState::Submitted, PeerOutcome::LostAck);
                if !effects.is_empty() {
                    return None;
                }
                n.peer_inflight = false;
                n.faults.fire(Fault::Peer);
            }
            Action::RecordReceipt => {
                let (_, effects) =
                    peer_finish_step(&PeerFinishState::Submitted, PeerOutcome::Accepted(1));
                if !effects.contains(&PeerEffect::RecordReceipt(1)) {
                    return None;
                }
                n.receipts.insert(1, 1);
                n.worker_revision = 1;
                n.peer_inflight = false;
                n.peer_reply = false;
            }
            Action::ReconcileA => {
                let image = ChildFinishImage {
                    reported_finish: Self::marker(s),
                    plain_exists: s.plain,
                    correction_exists: s.correction,
                    confirmed_ordinal: s.observed_receipt.then_some(1),
                    unanswered: s.unanswered && !s.correction,
                    peer_possible: true,
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                match settlement_plan(&image, &turn("completed")) {
                    SettlementPlan::InsertAccepted { .. } => {
                        n.plain = true;
                        n.plain_accepted = true;
                    }
                    SettlementPlan::InsertPending { key } if key == "correction" => {
                        n.correction = true
                    }
                    SettlementPlan::InsertPending { .. } => n.plain = true,
                    SettlementPlan::Skip(_) => return None,
                }
                n.marker = Some(1);
                n.a_reply = true;
            }
            Action::AReply => n.a_reply = false,
            Action::LoseAReply => {
                n.a_reply = false;
                n.observed_revision = None;
                n.faults.fire(Fault::CoexistA);
            }
            Action::ReconcileB => {
                let image = ChildFinishImage {
                    reported_finish: Self::marker(s),
                    plain_exists: s.later_row,
                    plain_key: "later".into(),
                    correction_key: "later-correction".into(),
                    ..Default::default()
                };
                if !matches!(
                    settlement_plan(&image, &turn("failed")),
                    SettlementPlan::InsertPending { .. }
                ) {
                    return None;
                }
                n.later_row = true;
                n.marker = Some(2);
                n.b_reply = true;
            }
            Action::BReply => n.b_reply = false,
            Action::LoseBReply => {
                n.b_reply = false;
                n.observed_revision = None;
                n.faults.fire(Fault::CoexistB);
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![
            Property::always("both_keys_require_peer_and_unanswered", |_, s: &State| {
                !(s.plain && s.correction) || (s.peer_accepted.contains_key(&1) && s.unanswered)
            }),
            Property::sometimes("both_keys_reachable", |_, s: &State| {
                s.plain && s.correction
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
                    Fault::Peer => {
                        Property::sometimes("peer_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::Peer)
                        })
                    }
                    Fault::CoexistA => Property::sometimes(
                        "original_commit_reply_loss_reachable",
                        |_, s: &State| s.faults.fired(Fault::CoexistA),
                    ),
                    Fault::CoexistB => {
                        Property::sometimes("later_commit_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::CoexistB)
                        })
                    }
                    _ => unreachable!("fault is not used in coexist scenario"),
                });
            }
        }
        props
    }
}
#[test]
fn correction_and_confirmed_peer_receipt_can_coexist() {
    let started = std::time::Instant::now();
    let model = CoexistModel {
        fake_receipt: false,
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
fn fabricated_receipt_allows_two_rows_mutant() {
    let checker = CoexistModel { fake_receipt: true }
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
        checker.assert_any_discovery("both_keys_require_peer_and_unanswered")
    );
}
