//! The core child projection against lagging stored turn facts and a live close.
use crate::state::{
    MaterializedExecutionState, MaterializedSessionSummary, MaterializedTurnOutcome, SessionRecord,
    TurnOutcomeKind,
};
use crate::subagent::status::{self, Progress, ReportView};
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct Image {
    newest: u64,
    answered: u64,
    closing: bool,
    queued: bool,
    failed_delivery: bool,
    reminder: bool,
    retry: bool,
    daemon_predicts_retry: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    Accept,
    Complete,
    Close,
    Queue,
    FailDelivery,
    Reminder,
    ArmRetry,
    PredictRetry,
}
#[derive(Clone, Copy, PartialEq, Eq)]
enum Mutant {
    None,
    IgnoreNewest,
    ForgetStartedPrompt,
    TreatUnknownAsEmpty,
    CloseDoesNotOwn,
    QueuedHidesClose,
    FailedMessageChangesChild,
    LoseReminderIdentity,
    IgnoreWorkerRetry,
    PredictWorkerRetry,
}
struct ProjectionModel {
    mutant: Mutant,
}
fn record() -> SessionRecord {
    serde_json::from_str(r#"{"id":"s","title":"session","harness_kind":"codex","last_profile":"p","bundle_id":"b","target_template_id":"t","state":"running","created_at":"now","updated_at":"now"}"#).unwrap()
}
fn summary() -> MaterializedSessionSummary {
    MaterializedSessionSummary {
        session_id: "s".into(),
        applied_event_ordinal: 1,
        last_activity_at_ms: None,
        execution: MaterializedExecutionState::Idle,
        session_title: None,
        last_agent_message: None,
        last_user_message: None,
        last_agent_message_follows_last_user: false,
        agent_message_latest_content_ordinals: Vec::new(),
        interruption_event_ordinals: Vec::new(),
    }
}
impl ProjectionModel {
    fn outcome(&self, s: &Image) -> Option<MaterializedTurnOutcome> {
        (s.answered > 0).then(|| MaterializedTurnOutcome {
            answered_through: (!s.reminder).then_some(s.answered),
            diagnostic: None,
            usage: None,
            command_id: if s.reminder && self.mutant != Mutant::LoseReminderIdentity {
                crate::subagent::handback_reminder_command_id(s.answered)
            } else {
                "turn".into()
            },
            accepted_ordinal: (!s.reminder).then_some(s.answered),
            turn_start_position: Some(1),
            completed_ordinal: s.answered + 1,
            completed_at_ms: 0,
            outcome: TurnOutcomeKind::Completed {
                stop_reason: "end_turn".into(),
            },
            work_facts: None,
        })
    }
    fn handed_back(&self, s: &Image) -> bool {
        let report = crate::subagent::SubagentReport {
            awaited_ordinal: (s.newest > 0).then_some(s.newest),
            ..Default::default()
        };
        crate::subagent::has_handed_back(
            false,
            &report,
            false,
            self.outcome(s).as_ref(),
            &crate::subagent::Liveness::Known(None),
            0,
        )
    }
    fn project(&self, s: &Image, failed: bool) -> (String, Option<String>, bool) {
        let record = record();
        let summary = summary();
        let answer = self.outcome(s);
        let last_completed = if s.answered > 0 || self.mutant == Mutant::TreatUnknownAsEmpty {
            Some(1)
        } else {
            None
        };
        let awaited = if s.newest == 0
            || self.mutant == Mutant::IgnoreNewest
            || (self.mutant == Mutant::ForgetStartedPrompt && s.newest == 2 && s.answered == 1)
        {
            None
        } else {
            Some(s.newest)
        };
        let report = crate::subagent::SubagentReport {
            awaited_ordinal: (s.newest > 0).then_some(s.newest),
            ..Default::default()
        };
        let liveness = crate::subagent::Liveness::Known(None);
        let report_state =
            crate::subagent::report_state(false, &report, answer.as_ref(), &liveness, &[], 0);
        let progress = Progress {
            finished_span: None,
            last_completed_ordinal: last_completed,
            report: &report_state,
            awaited_ordinal: awaited,
            answer: answer.as_ref(),
            waiting_for_worker: (s.retry && self.mutant != Mutant::IgnoreWorkerRetry)
                || (s.daemon_predicts_retry && self.mutant == Mutant::PredictWorkerRetry),
            failure: None,
            wake_error: false,
            report_view: ReportView::Unloaded,
        };
        let closing = s.closing && self.mutant != Mutant::CloseDoesNotOwn;
        let projected = status::subagent_status(
            Some(&record),
            Some(&summary),
            None,
            None,
            closing,
            &progress,
        );
        if failed && self.mutant == Mutant::FailedMessageChangesChild {
            return ("failed".into(), None, true);
        }
        if s.queued && self.mutant == Mutant::QueuedHidesClose {
            return ("running".into(), None, false);
        }
        status::input_status(Some(&record), projected, s.queued)
    }
}
impl Model for ProjectionModel {
    type State = Image;
    type Action = Action;
    fn init_states(&self) -> Vec<Image> {
        [0, 1]
            .into_iter()
            .map(|ordinal| Image {
                newest: ordinal,
                answered: ordinal,
                closing: false,
                queued: false,
                failed_delivery: false,
                reminder: false,
                retry: false,
                daemon_predicts_retry: false,
            })
            .collect()
    }
    fn actions(&self, s: &Image, out: &mut Vec<Action>) {
        if s.newest < 2 {
            out.push(Action::Accept);
        }
        if s.answered < s.newest {
            out.push(Action::Complete);
        }
        if !s.closing {
            out.push(Action::Close);
        }
        if !s.queued {
            out.push(Action::Queue);
        }
        if !s.failed_delivery {
            out.push(Action::FailDelivery);
        }
        if s.answered > 0 && !s.reminder {
            out.push(Action::Reminder);
        }
        if s.answered > 0 && !s.retry {
            out.push(Action::ArmRetry);
        }
        if !s.daemon_predicts_retry {
            out.push(Action::PredictRetry);
        }
    }
    fn next_state(&self, s: &Image, action: Action) -> Option<Image> {
        let mut n = s.clone();
        match action {
            Action::Accept => n.newest = 2,
            Action::Complete => n.answered = s.newest,
            Action::Close => n.closing = true,
            Action::Queue => n.queued = true,
            Action::FailDelivery => n.failed_delivery = true,
            Action::Reminder => n.reminder = true,
            Action::ArmRetry => n.retry = true,
            Action::PredictRetry => n.daemon_predicts_retry = true,
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::always("newest_prompt_owed", |m, s: &Image| {
                s.closing
                    || s.newest == 0
                    || s.answered >= s.newest
                    || !m.project(s, s.failed_delivery).2
            }),
            Property::always("unknown_is_not_empty", |m, s: &Image| {
                s.closing || s.newest != 0 || !m.project(s, s.failed_delivery).2
            }),
            Property::always("answered_turn_can_finish", |m, s: &Image| {
                s.closing
                    || s.queued
                    || s.retry
                    || s.answered == 0
                    || s.answered < s.newest
                    || m.project(s, s.failed_delivery).2
            }),
            Property::always("worker_retry_holds_completion", |m, s: &Image| {
                s.closing || !s.retry || !m.project(s, s.failed_delivery).2
            }),
            Property::always("status_and_handed_back_agree", |m, s: &Image| {
                s.closing || s.queued || s.retry || m.handed_back(s) == m.project(s, false).2
            }),
            Property::always("close_owns_child", |m, s: &Image| {
                !s.closing || m.project(s, s.failed_delivery).0 == "stopping"
            }),
            Property::always("failed_delivery_does_not_change_state", |m, s: &Image| {
                !s.failed_delivery || m.project(s, true) == m.project(s, false)
            }),
        ]
    }
}
// Reuse the same production projection when a process model supplies a lagging view.
pub(super) fn view_has_finished(newest: u64, answered: u64) -> bool {
    ProjectionModel {
        mutant: Mutant::None,
    }
    .project(
        &Image {
            newest,
            answered,
            closing: false,
            queued: false,
            failed_delivery: false,
            reminder: false,
            retry: false,
            daemon_predicts_retry: false,
        },
        false,
    )
    .2
}
#[test]
fn child_projection_properties() {
    let started = std::time::Instant::now();
    let model = ProjectionModel {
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
    println!(
        "{} states ({} unique)",
        checker.state_count(),
        checker.unique_state_count()
    );
    checker.assert_properties();
}
macro_rules! projection_mutant {
    ($name:ident, $mutant:ident, $property:literal) => {
        #[test]
        fn $name() {
            let started = std::time::Instant::now();
            let checker = ProjectionModel {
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
projection_mutant!(
    newest_accepted_prompt_is_ignored_mutant,
    IgnoreNewest,
    "newest_prompt_owed"
);
projection_mutant!(
    unstarted_child_is_treated_as_finished_mutant,
    TreatUnknownAsEmpty,
    "unknown_is_not_empty"
);
projection_mutant!(
    admitted_close_does_not_own_child_mutant,
    CloseDoesNotOwn,
    "close_owns_child"
);
projection_mutant!(
    queued_message_hides_closing_state_mutant,
    QueuedHidesClose,
    "close_owns_child"
);
projection_mutant!(
    failed_delivery_rewrites_child_state_mutant,
    FailedMessageChangesChild,
    "failed_delivery_does_not_change_state"
);

projection_mutant!(
    reminder_turn_loses_original_answer_mutant,
    LoseReminderIdentity,
    "answered_turn_can_finish"
);
projection_mutant!(
    worker_retry_is_ignored_mutant,
    IgnoreWorkerRetry,
    "worker_retry_holds_completion"
);
projection_mutant!(
    daemon_predicts_worker_retry_mutant,
    PredictWorkerRetry,
    "answered_turn_can_finish"
);

projection_mutant!(
    started_prompt_removed_from_outstanding_mutant,
    ForgetStartedPrompt,
    "newest_prompt_owed"
);

projection_mutant!(
    status_disagrees_when_newest_is_ignored_mutant,
    IgnoreNewest,
    "status_and_handed_back_agree"
);
