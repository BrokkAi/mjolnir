//! Bounded composition of worker handback, peer receipt and daemon outbox.
use super::*;
use crate::mailbox::delivery_machine::{OutboxRow, RowDecision, RowEvent, apply_row};
use stateright::{Checker, Model, Property};
use std::collections::BTreeMap;

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    daemon_handback: Option<u8>,
    review_open: bool,
    queued: bool,
    daemon_report: Option<u8>,
    peer_report: Option<u8>,
    handbacks: BTreeMap<u8, u8>,
    receipts: BTreeMap<u8, u8>,
    ended: bool,
    peer_attempted: bool,
    peer_accepted: bool,
    ack_lost: bool,
    parent_keys: BTreeMap<u8, u8>,
    deliveries: u8,
    evicted: bool,
    reconciled_after_eviction: bool,
    marked: bool,
    noticed: bool,
    plain: bool,
    correction: bool,
    pending: bool,
    unanswered: bool,
    parent_turn_started: bool,
    parent_turn_ended: bool,
    parent_told_unanswered: bool,
    parked: bool,
    crashed: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    CloseReview,
    ResolveQueue,
    Notice,
    DaemonHandback,
    LocalHandback,
    End,
    PeerAccept,
    PeerLostAck,
    Reconcile,
    Deliver,
    Evict,
    ParentEnd,
    Park,
    Crash,
}
struct HandbackModel {
    eviction: bool,
    inspect_defects: bool,
}
fn identity() -> crate::subagent::SubagentFinishIdentity {
    crate::subagent::SubagentFinishIdentity::Turn {
        start_position: 1,
        completed_ordinal: 1,
        state: "completed".into(),
    }
}
impl Model for HandbackModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        [false, true]
            .into_iter()
            .flat_map(|unanswered| {
                [false, true]
                    .into_iter()
                    .map(move |review_open| (unanswered, review_open))
            })
            .map(|(unanswered, review_open)| State {
                daemon_handback: None,
                review_open,
                queued: true,
                daemon_report: None,
                peer_report: None,
                handbacks: BTreeMap::new(),
                receipts: BTreeMap::new(),
                ended: false,
                peer_attempted: false,
                peer_accepted: false,
                ack_lost: false,
                parent_keys: BTreeMap::new(),
                deliveries: 0,
                evicted: false,
                reconciled_after_eviction: false,
                marked: false,
                noticed: false,
                plain: false,
                correction: false,
                pending: false,
                unanswered,
                parent_turn_started: false,
                parent_turn_ended: false,
                parent_told_unanswered: false,
                parked: false,
                crashed: false,
            })
            .collect()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.review_open {
            out.push(Action::CloseReview);
        }
        if s.queued {
            out.push(Action::ResolveQueue);
        }
        if !s.ended && !s.review_open && !s.queued {
            if s.daemon_handback.is_none() {
                out.push(Action::DaemonHandback);
            }
            if s.handbacks.is_empty() {
                out.push(Action::LocalHandback);
            }
            if s.daemon_handback.is_some() || !s.handbacks.is_empty() {
                out.push(Action::End);
            }
        }
        if s.ended && !s.parked && !s.peer_attempted && !s.handbacks.is_empty() {
            out.push(Action::PeerAccept);
            out.push(Action::PeerLostAck);
        }
        if s.ended && !s.review_open && !s.queued && !s.noticed {
            out.push(Action::Notice);
        }
        if s.ended && s.noticed && !s.marked {
            out.push(Action::Reconcile);
        }
        if s.pending {
            out.push(Action::Deliver);
        }
        if self.eviction
            && s.ack_lost
            && s.parent_turn_ended
            && !s.evicted
            && s.parent_keys.contains_key(&1)
        {
            out.push(Action::Evict);
        }
        if s.parent_turn_started && !s.parent_turn_ended {
            out.push(Action::ParentEnd);
        }
        if s.marked
            && !s.pending
            && s.parent_turn_ended
            && !s.parked
            && (s.handbacks.is_empty() || s.peer_attempted)
        {
            out.push(Action::Park);
        }
        if s.ended && !s.crashed {
            out.push(Action::Crash);
        }
    }
    fn next_state(&self, s: &State, a: Action) -> Option<State> {
        let mut n = s.clone();
        match a {
            Action::CloseReview => n.review_open = false,
            Action::ResolveQueue => n.queued = false,
            Action::Notice => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: None,
                    review_open: s.review_open,
                    handback_queued: s.queued,
                    ..Default::default()
                };
                if settle_child_step(&image).contains(&ChildEffect::MarkNoticed) {
                    n.noticed = true;
                }
            }
            Action::DaemonHandback => n.daemon_handback = Some(1),
            Action::LocalHandback => {
                let mut journal = crate::relay::RelaySnapshot::new("child".into());
                for text in s.handbacks.values() {
                    journal
                        .recorded_handbacks
                        .push(crate::subagent::SubagentHandback {
                            command_id: "turn".into(),
                            message: text.to_string(),
                            recorded_at_ms: 0,
                        });
                }
                let request = crate::subagent::SubagentHandback {
                    command_id: "turn".into(),
                    message: "2".into(),
                    recorded_at_ms: 0,
                };
                if record_local_handback(&journal, &request, false).admission
                    == HandbackAdmission::Record
                {
                    n.handbacks.insert(1, 2);
                }
            }
            Action::End => n.ended = true,
            Action::PeerAccept | Action::PeerLostAck => {
                n.peer_attempted = true;
                n.peer_accepted = true;
                n.peer_report = s.handbacks.get(&1).copied();
                if !n.parent_keys.contains_key(&1) {
                    n.parent_keys.insert(1, 1);
                    n.parent_turn_started = true;
                    n.parent_turn_ended = false;
                    n.deliveries += 1;
                }
                if a == Action::PeerLostAck {
                    n.ack_lost = true;
                } else {
                    let (_, effects) =
                        peer_finish_step(&PeerFinishState::Submitted, PeerOutcome::Accepted(1));
                    if effects.contains(&PeerEffect::RecordReceipt(1)) {
                        n.receipts.insert(1, 1);
                    }
                }
            }
            Action::Reconcile => {
                n.reconciled_after_eviction = s.evicted;
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    confirmed_ordinal: s.receipts.get(&1).map(|x| u64::from(*x)),
                    unanswered: s.unanswered,
                    peer_possible: true,
                    plain_exists: s.plain,
                    correction_exists: s.correction,
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                if settle_child_step(&image).contains(&ChildEffect::MarkNoticed) {
                    n.noticed = true;
                }
                match settlement_plan(&image, &identity()) {
                    SettlementPlan::Skip => {}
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
                        if matches!(
                            apply_row(
                                &row,
                                RowEvent::PeerAccepted {
                                    command_id: "plain".into(),
                                    ordinal
                                }
                            ),
                            RowDecision::Accepted { .. }
                        ) {
                            n.plain = true;
                            n.marked = true;
                        }
                    }
                    SettlementPlan::InsertPending { key } => {
                        n.plain = key == "plain";
                        n.correction = key == "correction";
                        n.pending = true;
                        n.marked = true;
                        n.daemon_report =
                            s.daemon_handback.or_else(|| s.handbacks.get(&1).copied());
                    }
                }
            }
            Action::Deliver => {
                n.pending = false;
                let key = if s.correction { 2 } else { 1 };
                if !n.parent_keys.contains_key(&key) {
                    n.parent_keys.insert(key, 1);
                    n.parent_turn_started = true;
                    n.parent_turn_ended = false;
                    if s.unanswered {
                        n.parent_told_unanswered = true;
                    }
                    if key == 1 {
                        n.deliveries += 1;
                    }
                }
            }
            Action::Evict => {
                n.parent_keys.remove(&1);
                n.evicted = true;
            }
            Action::ParentEnd => n.parent_turn_ended = true,
            Action::Park => {
                if park_effect(false) == ChildEffect::Park {
                    n.parked = true;
                }
            }
            Action::Crash => n.crashed = true,
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![
            Property::always("marker_and_row", |_, s: &State| {
                s.marked == (s.plain || s.correction)
            }),
            Property::always("park_after_report", |_, s: &State| {
                !s.parked || (s.marked && s.parent_turn_ended)
            }),
            Property::always("receipt_after_acceptance", |_, s: &State| {
                s.receipts.is_empty() || s.peer_accepted
            }),
            Property::always("terminal_settled", |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || (s.parked && s.marked && (!s.unanswered || s.parent_told_unanswered))
            }),
        ];
        if self.inspect_defects {
            props.push(Property::always("one_handback_text", |_, s: &State| {
                s.daemon_report.is_none()
                    || s.peer_report.is_none()
                    || s.daemon_report == s.peer_report
            }));
            props.push(Property::always("delivered_once", |_, s: &State| {
                !s.reconciled_after_eviction || s.deliveries <= 1
            }));
        }
        props
    }
}
#[test]
fn settlement_properties() {
    let model = HandbackModel {
        eviction: false,
        inspect_defects: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

#[test]
#[ignore = "explores retention eviction interleavings"]
fn settlement_properties_with_retention_eviction() {
    let model = HandbackModel {
        eviction: true,
        inspect_defects: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}

