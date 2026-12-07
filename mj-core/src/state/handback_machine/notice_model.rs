//! Failed messages are identified independently of the child's finish.
use stateright::{Checker, Model, Property};
use std::collections::{BTreeMap, BTreeSet};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    failed: BTreeSet<u8>,
    reported: BTreeMap<String, u8>,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    Fail(u8),
    Report(u8),
}
struct NoticeModel {
    fold_by_child: bool,
}
impl Model for NoticeModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            failed: BTreeSet::new(),
            reported: BTreeMap::new(),
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        for request in 1..=2 {
            if !s.failed.contains(&request) {
                out.push(Action::Fail(request));
            } else if !s.reported.values().any(|value| *value == request) {
                out.push(Action::Report(request));
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Fail(id) => {
                n.failed.insert(id);
            }
            Action::Report(id) => {
                let key = self.key(id);
                if s.reported.contains_key(&key) {
                    return None;
                }
                n.reported.insert(key, id);
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![Property::always(
            "every_failed_request_is_reported",
            |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || s.failed
                        .iter()
                        .all(|id| s.reported.values().any(|reported| reported == id))
            },
        )]
    }
}
impl NoticeModel {
    fn key(&self, id: u8) -> String {
        let request = if self.fold_by_child {
            "same".to_owned()
        } else {
            id.to_string()
        };
        crate::subagent::failed_delivery_key("parent", "child", &request).unwrap()
    }
}
#[test]
fn failed_delivery_notices_survive_out_of_order_failures() {
    let started = std::time::Instant::now();
    let model = NoticeModel {
        fold_by_child: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
#[test]
fn failed_messages_share_child_marker_mutant() {
    let started = std::time::Instant::now();
    let checker = NoticeModel {
        fold_by_child: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("every_failed_request_is_reported")
    );
}
