//! Stale turn observations against serialized settlement writes.
use super::*;
use crate::subagent::SubagentFinishIdentity;
use stateright::{Checker, Model, Property};
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    noticed: u8,
    reported: u8,
    mark_pending: [bool; 2],
    enqueue_pending: [bool; 2],
    notice_regressed: bool,
    report_regressed: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    Mark(u8),
    Enqueue(u8),
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    IgnoreNewerNotice,
    IgnoreNewerReport,
}
struct MonotonicModel {
    mutant: Mutant,
}
fn identity(ordinal: u8) -> SubagentFinishIdentity {
    SubagentFinishIdentity::Turn {
        start_position: u64::from(ordinal),
        completed_ordinal: u64::from(ordinal),
        state: "completed".into(),
    }
}
impl Model for MonotonicModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            noticed: 0,
            reported: 0,
            mark_pending: [true; 2],
            enqueue_pending: [true; 2],
            notice_regressed: false,
            report_regressed: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        for ordinal in 1..=2 {
            if s.mark_pending[usize::from(ordinal - 1)] {
                out.push(Action::Mark(ordinal));
            }
            if s.enqueue_pending[usize::from(ordinal - 1)] {
                out.push(Action::Enqueue(ordinal));
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::Mark(ordinal) => {
                n.mark_pending[usize::from(ordinal - 1)] = false;
                let image = ChildFinishImage {
                    noticed_turn: (s.noticed > 0).then_some(u64::from(s.noticed)),
                    completed_ordinal: u64::from(ordinal),
                    ..Default::default()
                };
                if self.mutant == Mutant::IgnoreNewerNotice
                    || settle_child_step(&image).contains(&ChildEffect::MarkNoticed)
                {
                    n.notice_regressed |= ordinal < s.noticed;
                    n.noticed = ordinal;
                }
            }
            Action::Enqueue(ordinal) => {
                n.enqueue_pending[usize::from(ordinal - 1)] = false;
                let image = ChildFinishImage {
                    reported_finish: (s.reported > 0).then(|| identity(s.reported)),
                    newer: newer_finish(
                        (s.reported > 0).then(|| identity(s.reported)).as_ref(),
                        &identity(ordinal),
                    ) && self.mutant != Mutant::IgnoreNewerReport,
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                if !matches!(
                    settlement_plan(&image, &identity(ordinal)),
                    SettlementPlan::Skip(_)
                ) {
                    n.report_regressed |= ordinal < s.reported;
                    n.reported = ordinal;
                }
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("noticed_turn_never_decreases", |_, s: &State| {
                !s.notice_regressed
            }),
            Property::always("reported_finish_never_decreases", |_, s: &State| {
                !s.report_regressed
            }),
            Property::always("writes_settle", |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || (s.mark_pending == [false; 2] && s.enqueue_pending == [false; 2])
            }),
        ]
    }
}
#[test]
fn stale_turn_writes_do_not_regress_progress() {
    let started = std::time::Instant::now();
    let model = MonotonicModel {
        mutant: Mutant::None,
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
macro_rules! monotonic_mutant {
    ($name:ident, $mutant:ident, $property:literal) => {
        #[test]
        fn $name() {
            let started = std::time::Instant::now();
            let checker = MonotonicModel {
                mutant: Mutant::$mutant,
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
            println!("{:?}", checker.assert_any_discovery($property));
        }
    };
}
monotonic_mutant!(
    older_notice_replaces_newer_mutant,
    IgnoreNewerNotice,
    "noticed_turn_never_decreases"
);
monotonic_mutant!(
    older_report_replaces_newer_mutant,
    IgnoreNewerReport,
    "reported_finish_never_decreases"
);
