//! Bounded model of a cancellation racing replacement of the Move row.
//! This checks one V1 slice; it is not the full Move model.
use super::*;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    selected: bool,
    replaced: bool,
    recovered: bool,
    touched_successor: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    Select,
    Replace,
    Recover,
}
struct CancelModel {
    mutant: bool,
}
fn operation(id: &str) -> crate::state::MoveOperation {
    let json = format!(
        r#"{{"operation_id":"{id}","selection":{{"session_id":"s","profile_id":"p","target_template_id":"t","additional_mounts":null,"resource_allocation":null}},"source_profile_id":"p","source_target_template_id":"t","source_target":null,"source_native_session_id":null,"source_additional_mounts":[],"source_resource_allocation":null,"destination_target":null,"destination_native_session_id":null,"destination_store_id":null,"configuration_fingerprint":"f","checkpoint":null,"recovery_session":null,"queue":"start","phase":"dispatch_released","queue_admission_started":true,"queue_admission_finished":false,"cancellation_requested":false,"created_at":"now","updated_at":"now","error":null,"in_place":true}}"#
    );
    serde_json::from_str(&json).unwrap()
}
impl Model for CancelModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            selected: false,
            replaced: false,
            recovered: false,
            touched_successor: false,
        }]
    }
    fn actions(&self, s: &State, a: &mut Vec<Action>) {
        if !s.selected {
            a.push(Action::Select);
        }
        if !s.replaced {
            a.push(Action::Replace);
        }
        if s.selected && !s.recovered {
            a.push(Action::Recover);
        }
    }
    fn next_state(&self, s: &State, a: Action) -> Option<State> {
        let mut n = s.clone();
        match a {
            Action::Select => {
                // The observed running operation is always the original one;
                // a row replacement may occur before the durable lookup.
                let durable = if s.replaced { "successor" } else { "original" };
                assert_eq!(
                    select_cancel_target(None, Some(Some("original")), Some(durable)),
                    CancelTarget::Operation("original")
                );
                n.selected = true;
            }
            Action::Replace => n.replaced = true,
            Action::Recover => {
                let op = operation(if s.replaced { "successor" } else { "original" });
                let decision = if self.mutant {
                    cancel_recovery(None, &op)
                } else {
                    cancel_recovery(Some("original"), &op)
                };
                n.touched_successor = s.replaced
                    && matches!(
                        decision,
                        CancelRecovery::CompleteDispatchRelease
                            | CancelRecovery::SettleWorkerReload
                    );
                n.recovered = true;
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![Property::always("cancel_stays_scoped", |_, s: &State| {
            !s.touched_successor
        })]
    }
}
#[test]
fn scoped_cancellation_model() {
    let model = CancelModel { mutant: false };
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
fn mismatched_cancel_identity_mutant() {
    let checker = CancelModel { mutant: true }.checker().spawn_bfs().join();
    println!("{:?}", checker.assert_any_discovery("cancel_stays_scoped"));
}
