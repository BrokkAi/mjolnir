//! A correction and a confirmed plain receipt can coexist after another
//! same-ordinal finish temporarily replaces the latest marker.
use super::*;
use crate::subagent::SubagentFinishIdentity;
use stateright::{Checker, Model, Property};
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    correction: bool,
    later_marker: bool,
    plain: bool,
    peer_accepted: bool,
    unanswered: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    Correction,
    LaterMarker,
    PeerAccept,
    SettleReceipt,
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
impl Model for CoexistModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        [false, true]
            .into_iter()
            .map(|unanswered| State {
                correction: false,
                later_marker: false,
                plain: false,
                peer_accepted: false,
                unanswered,
            })
            .collect()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if !s.correction {
            out.push(Action::Correction);
        }
        if !s.later_marker {
            out.push(Action::LaterMarker);
        }
        if !s.peer_accepted {
            out.push(Action::PeerAccept);
        }
        if s.later_marker && !s.plain {
            out.push(Action::SettleReceipt);
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Correction => {
                let image = ChildFinishImage {
                    unanswered: s.unanswered,
                    peer_possible: true,
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                if !matches!(settlement_plan(&image, &turn("completed")), SettlementPlan::InsertPending { key } if key == "correction")
                {
                    return None;
                }
                n.correction = true;
            }
            Action::LaterMarker => n.later_marker = true,
            Action::PeerAccept => n.peer_accepted = true,
            Action::SettleReceipt => {
                let image = ChildFinishImage {
                    reported_finish: Some(turn("failed")),
                    correction_exists: s.correction,
                    confirmed_ordinal: (s.peer_accepted || self.fake_receipt).then_some(1),
                    unanswered: false,
                    ..Default::default()
                };
                if !matches!(
                    settlement_plan(&image, &turn("completed")),
                    SettlementPlan::InsertAccepted { .. }
                ) {
                    return None;
                }
                n.plain = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("both_keys_require_peer_and_unanswered", |_, s: &State| {
                !(s.plain && s.correction) || (s.peer_accepted && s.unanswered)
            }),
            Property::sometimes("both_keys_reachable", |_, s: &State| {
                s.plain && s.correction
            }),
        ]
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
