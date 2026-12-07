//! Same-turn finish identities and overlapping reconciliation snapshots.
use super::*;
use crate::subagent::{
    ReportState,
    status::{self, Progress, ReportView},
};
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    phase: u8,
    plain_a: bool,
    marker_b: bool,
    unanswered_told: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    CommitOriginal,
    CaptureFailedWake,
    Unpark,
    MessageBecomesUnanswered,
    CaptureOriginal,
    CommitFailedWake,
    ReconcileOriginal,
}
struct MarkerModel;
fn identity(wake_failed: bool) -> crate::subagent::SubagentFinishIdentity {
    let progress = Progress {
        finished_span: Some((1, 7)),
        last_completed_ordinal: Some(7),
        report: &ReportState::Fallback,
        awaited_ordinal: None,
        answer: None,
        waiting_for_worker: false,
        failure: None,
        wake_error: wake_failed,
        report_view: ReportView::Unloaded,
    };
    status::finish_identity(
        if wake_failed { "failed" } else { "completed" },
        None,
        &progress,
    )
}
impl Model for MarkerModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![State {
            phase: 0,
            plain_a: false,
            marker_b: false,
            unanswered_told: false,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        match s.phase {
            0 => out.push(Action::CommitOriginal),
            1 => out.push(Action::CaptureFailedWake),
            2 => out.push(Action::Unpark),
            3 => out.push(Action::MessageBecomesUnanswered),
            4 => out.push(Action::CaptureOriginal),
            5 => out.push(Action::CommitFailedWake),
            6 => out.push(Action::ReconcileOriginal),
            _ => {}
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        n.phase += 1;
        match action {
            Action::CommitOriginal => {
                let image = ChildFinishImage {
                    plain_key: "a".into(),
                    correction_key: "ac".into(),
                    ..Default::default()
                };
                n.plain_a = matches!(
                    settlement_plan(&image, &identity(false)),
                    SettlementPlan::InsertPending { .. }
                );
            }
            Action::CommitFailedWake => {
                let image = ChildFinishImage {
                    reported_finish: Some(identity(false)),
                    plain_key: "b".into(),
                    correction_key: "bc".into(),
                    ..Default::default()
                };
                n.marker_b = matches!(
                    settlement_plan(&image, &identity(true)),
                    SettlementPlan::InsertPending { .. }
                );
            }
            Action::ReconcileOriginal => {
                let image = ChildFinishImage {
                    reported_finish: Some(identity(true)),
                    plain_exists: s.plain_a,
                    unanswered: true,
                    peer_possible: true,
                    plain_key: "a".into(),
                    correction_key: "ac".into(),
                    ..Default::default()
                };
                n.unanswered_told = matches!(
                    settlement_plan(&image, &identity(false)),
                    SettlementPlan::InsertPending { .. }
                );
            }
            Action::CaptureFailedWake
            | Action::Unpark
            | Action::MessageBecomesUnanswered
            | Action::CaptureOriginal => {}
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("unanswered_not_dropped", |_, s: &State| {
                s.phase < 7 || s.unanswered_told
            }),
            Property::always("marker_differs_with_old_row", |_, s: &State| {
                !(s.plain_a && s.marker_b)
            }),
        ]
    }
}
// #1810: a conditional same-ordinal marker replacement can skip a stale correction.
#[test]
fn same_ordinal_marker_replacement_can_skip_a_stale_correction() {
    let started = std::time::Instant::now();
    let model = MarkerModel;
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("marker_differs_with_old_row")
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("unanswered_not_dropped")
    );
}
