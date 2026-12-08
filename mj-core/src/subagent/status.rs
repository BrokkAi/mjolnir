//! Pure child state and finish identity projections.
use super::{ReportState, SubagentFinishIdentity};
use crate::state::{
    MaterializedExecutionState, MaterializedSessionSummary, MaterializedTurnOutcome, SessionRecord,
    SessionState,
};

#[derive(Debug, Clone, Copy)]
pub enum Start<'a> {
    Pending,
    Submitted(u64),
    Failed(&'a str),
}

#[derive(Debug, Clone, Copy)]
pub enum ReportView<'a> {
    Unloaded,
    Absent,
    Present(Option<&'a str>),
}

pub struct Progress<'a> {
    pub finished_span: Option<(u64, u64)>,
    pub last_completed_ordinal: Option<u64>,
    pub report: &'a ReportState,
    pub awaited_ordinal: Option<u64>,
    pub answer: Option<&'a MaterializedTurnOutcome>,
    pub waiting_for_worker: bool,
    pub failure: Option<(&'static str, String)>,
    pub wake_error: bool,
    pub report_view: ReportView<'a>,
}

impl Progress<'_> {
    /// No recorded completion is distinct from an answered prompt. A newer
    /// accepted prompt also stays outstanding until its own outcome arrives.
    pub fn awaiting_prompt(&self, submitted: Option<u64>) -> bool {
        self.last_completed_ordinal.is_none()
            || self
                .awaited_ordinal
                .into_iter()
                .chain(submitted)
                .any(|ordinal| self.answer.is_none_or(|turn| !turn.answers(ordinal)))
    }
}

pub fn finish_identity(
    state: &str,
    output: Option<&str>,
    progress: &Progress<'_>,
) -> SubagentFinishIdentity {
    if !progress.wake_error
        && let Some((start_position, completed_ordinal)) = progress.finished_span
    {
        return SubagentFinishIdentity::Turn {
            start_position,
            completed_ordinal,
            state: state.to_owned(),
        };
    }
    SubagentFinishIdentity::Terminal {
        state: state.to_owned(),
        detail: output.map(str::to_owned),
        last_completed_ordinal: progress.last_completed_ordinal,
    }
}

/// An admitted close owns the child until it stops; an idle stored summary
/// alone cannot establish that its newest prompt was answered.
pub fn subagent_status(
    record: Option<&SessionRecord>,
    summary: Option<&MaterializedSessionSummary>,
    start: Option<Start<'_>>,
    finished_turn_message: Option<&str>,
    closing: bool,
    progress: &Progress<'_>,
) -> (String, Option<String>, bool) {
    if record.is_some_and(|record| record.state == SessionState::StartupCleanup) {
        return (
            "stopping".into(),
            record.and_then(|record| record.last_error.clone()),
            false,
        );
    }
    if closing && record.is_some_and(|record| record.state != SessionState::Stopped) {
        return ("stopping".into(), None, false);
    }
    if record.is_some_and(SessionRecord::is_cleanly_stopped) {
        return ("stopped".into(), None, true);
    }
    let recorded_cause = record
        .filter(|record| record.state == SessionState::Error)
        .and_then(|record| record.last_error.clone());
    if let Some(Start::Failed(message)) = start {
        return (
            "error".into(),
            Some(recorded_cause.unwrap_or_else(|| message.to_owned())),
            true,
        );
    }
    if record.is_some_and(|record| record.state == SessionState::Parked)
        && progress.wake_error
        && let Some((state, reason)) = progress.failure.clone()
    {
        return (state.into(), Some(reason), true);
    }
    let start_pending = matches!(start, Some(Start::Pending));
    let lifecycle = record.map(|record| record.state);
    let idle = |summary: &MaterializedSessionSummary| {
        lifecycle == Some(SessionState::Parked)
            || matches!(summary.execution, MaterializedExecutionState::Idle)
    };
    let submitted = match start {
        Some(Start::Submitted(turn_id)) => Some(turn_id),
        _ => None,
    };
    let awaiting_prompt = progress.awaiting_prompt(submitted);
    match lifecycle {
        Some(SessionState::Error) => ("error".into(), recorded_cause, true),
        Some(SessionState::Lost) => ("lost".into(), None, true),
        Some(SessionState::Stopped | SessionState::DestroyedWithDataLoss) | None => {
            ("stopped".into(), None, true)
        }
        Some(SessionState::Closing | SessionState::Destroying) => ("stopping".into(), None, false),
        Some(SessionState::Provisioning) if summary.is_none() || start_pending => {
            ("preparing".into(), None, false)
        }
        _ if start_pending => ("running".into(), None, false),
        _ => match summary {
            Some(summary)
                if idle(summary)
                    && (progress.waiting_for_worker
                        || awaiting_prompt
                        || matches!(
                            progress.report,
                            ReportState::Pending { .. } | ReportState::Held { .. }
                        )) =>
            {
                ("running".into(), summary.last_agent_message.clone(), false)
            }
            Some(summary) if idle(summary) => {
                if matches!(progress.report_view, ReportView::Present(_))
                    && let Some((state, reason)) = progress.failure.clone()
                {
                    (state.into(), Some(reason), true)
                } else if let ReportState::Delivered(message) = progress.report {
                    ("completed".into(), Some(message.clone()), true)
                } else if let Some((state, reason)) = progress.failure.clone() {
                    (state.into(), Some(reason), true)
                } else {
                    (
                        "completed".into(),
                        match progress.report_view {
                            ReportView::Present(view) => view.map(str::to_owned),
                            ReportView::Absent => None,
                            ReportView::Unloaded => finished_turn_message
                                .map(str::to_owned)
                                .or_else(|| summary.last_agent_message.clone()),
                        },
                        true,
                    )
                }
            }
            Some(summary) => ("running".into(), summary.last_agent_message.clone(), false),
            None => ("preparing".into(), None, false),
        },
    }
}

/// Failed deliveries describe messages and do not rewrite child state.
pub fn input_status(
    record: Option<&SessionRecord>,
    current: (String, Option<String>, bool),
    pending: bool,
) -> (String, Option<String>, bool) {
    if matches!(current.0.as_str(), "stopping" | "stopped")
        || !record.is_some_and(|record| record.state.can_receive_child_work())
    {
        return current;
    }
    if pending {
        return ("running".into(), None, false);
    }
    current
}
