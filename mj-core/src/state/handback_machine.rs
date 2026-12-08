//! Pure decisions for child handback and settlement.

use crate::subagent::{SubagentHandback, report_answers};

/// Facts used when deciding whether the worker can report a finished turn.
#[derive(Debug, Clone, Copy)]
pub struct LocalTurnFacts {
    pub busy: bool,
    pub review_open: bool,
    pub unfinished: bool,
    pub handback_required: bool,
    pub has_handback: bool,
    pub resumed_message: bool,
    pub empty_mailbox_wake: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FinishSource {
    Handback,
    LastMessage,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LocalDeferReason {
    Busy,
    Review,
    Unfinished,
    HandbackRequired,
    ResumedMessage,
    EmptyWake,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum LocalFinish {
    Report { source: FinishSource },
    DeferToDaemon(LocalDeferReason),
}

/// The relay can report a turn only when its retained tracker identifies it.
pub fn tracked_local_turn_start(
    tracked_start: Option<u64>,
    expected_start: Option<u64>,
    belongs: bool,
) -> Option<u64> {
    tracked_start
        .filter(|start| belongs && expected_start.is_none_or(|expected| expected == *start))
}

pub fn local_finish_decision(facts: &LocalTurnFacts) -> LocalFinish {
    let reason = if facts.busy {
        Some(LocalDeferReason::Busy)
    } else if facts.review_open {
        Some(LocalDeferReason::Review)
    } else if facts.unfinished {
        Some(LocalDeferReason::Unfinished)
    } else if facts.handback_required && !facts.has_handback {
        Some(LocalDeferReason::HandbackRequired)
    } else if !facts.has_handback && facts.resumed_message {
        Some(LocalDeferReason::ResumedMessage)
    } else if !facts.has_handback && facts.empty_mailbox_wake {
        Some(LocalDeferReason::EmptyWake)
    } else {
        None
    };
    match reason {
        Some(reason) => LocalFinish::DeferToDaemon(reason),
        None => LocalFinish::Report {
            source: if facts.has_handback {
                FinishSource::Handback
            } else {
                FinishSource::LastMessage
            },
        },
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum HandbackAdmission {
    Record,
    AlreadyDelivered,
    ReviewOpen,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct LocalHandbackRecord {
    pub admission: HandbackAdmission,
    pub clear_quota: bool,
    pub withdraw: Vec<String>,
}

pub fn record_local_handback(
    journal: &crate::relay::RelaySnapshot,
    request: &SubagentHandback,
    review_open: bool,
) -> LocalHandbackRecord {
    let admission = if review_open {
        HandbackAdmission::ReviewOpen
    } else if journal
        .recorded_handbacks
        .iter()
        .any(|existing| report_answers(&existing.command_id, &request.command_id))
    {
        HandbackAdmission::AlreadyDelivered
    } else {
        HandbackAdmission::Record
    };
    let clear_quota = journal
        .continuation
        .quota_recovery
        .as_ref()
        .is_some_and(|recovery| {
            recovery.retry_at_ms.is_some() && request.answers(&recovery.completed_command_id)
        });
    let withdraw = if let Some(assessment) = journal.assessment.as_ref()
        && request.answers(&assessment.turn_id)
    {
        let move_retry = journal.in_place_move_hold.as_ref().map(|hold| {
            crate::continuation::GeneratedPrompt::QuotaRetry.command_id(&hold.operation_id)
        });
        journal
            .queued_prompts
            .iter()
            .filter(|queued| {
                crate::continuation::GeneratedPrompt::QuotaRetry.retry_ordinal(&queued.command_id)
                    == Some(assessment.completed_ordinal)
                    || move_retry.as_deref() == Some(queued.command_id.as_str())
            })
            .map(|queued| queued.command_id.clone())
            .collect()
    } else {
        Vec::new()
    };
    LocalHandbackRecord {
        admission,
        clear_quota,
        withdraw,
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PeerFinishState {
    Submitted,
    Accepted(u64),
    Deferred(PeerDeferral),
}
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PeerDeferral {
    NotAccepted,
    Unknown,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PeerOutcome {
    Accepted(u64),
    NotAccepted,
    LostAck,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PeerEffect {
    RecordReceipt(u64),
}

pub fn peer_finish_step(
    state: &PeerFinishState,
    outcome: PeerOutcome,
) -> (PeerFinishState, Vec<PeerEffect>) {
    if *state != PeerFinishState::Submitted {
        return (*state, Vec::new());
    }
    match outcome {
        PeerOutcome::Accepted(ordinal) => (
            PeerFinishState::Accepted(ordinal),
            vec![PeerEffect::RecordReceipt(ordinal)],
        ),
        PeerOutcome::NotAccepted => (
            PeerFinishState::Deferred(PeerDeferral::NotAccepted),
            Vec::new(),
        ),
        PeerOutcome::LostAck => (PeerFinishState::Deferred(PeerDeferral::Unknown), Vec::new()),
    }
}

/// Facts gathered at a single settlement decision point.
#[derive(Debug, Clone, Default)]
pub struct ChildFinishImage {
    pub noticed_turn: Option<u64>,
    pub completed_ordinal: u64,
    pub review_open: bool,
    pub orchestrator: bool,
    pub active_children: Option<bool>,
    pub handback_queued: bool,
    pub reminder_turn: bool,
    pub report_fact: Option<ReportFact>,
    pub parent_wait: Option<bool>,
    pub reported_finish: Option<crate::subagent::SubagentFinishIdentity>,
    pub reviewer: bool,
    pub folded: bool,
    pub newer: bool,
    pub plain_exists: bool,
    pub correction_exists: bool,
    pub confirmed_ordinal: Option<u64>,
    pub unanswered: bool,
    pub peer_possible: bool,
    pub plain_key: String,
    pub correction_key: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReportFact {
    Told,
    NotNews,
    Awaiting,
    NotFinished { newer_or_active: bool },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum WaitReason {
    Review,
    Children,
    Handback,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ChildEffect {
    Remind,
    HoldFollowUp,
    RecordReminderFailed,
    MarkNoticed,
    EnqueueReport,
    Wait(WaitReason),
    CheckChildren,
    CheckParentTurn,
    RetryPark,
    ParkAfterParentTurn,
    Park,
    Settled,
}

pub fn settle_child_step(image: &ChildFinishImage) -> Vec<ChildEffect> {
    if let Some(report) = image.report_fact {
        return vec![match report {
            ReportFact::NotNews => ChildEffect::Settled,
            ReportFact::Awaiting => ChildEffect::RetryPark,
            ReportFact::NotFinished {
                newer_or_active: true,
            } => ChildEffect::Settled,
            ReportFact::NotFinished {
                newer_or_active: false,
            } => ChildEffect::RetryPark,
            ReportFact::Told => match image.parent_wait {
                None => ChildEffect::CheckParentTurn,
                Some(true) => ChildEffect::ParkAfterParentTurn,
                Some(false) => ChildEffect::Park,
            },
        }];
    }
    if image
        .noticed_turn
        .is_some_and(|turn| turn > image.completed_ordinal)
    {
        return vec![ChildEffect::Settled];
    }
    if image.review_open {
        return vec![ChildEffect::Wait(WaitReason::Review)];
    }
    if image.orchestrator {
        match image.active_children {
            None => return vec![ChildEffect::CheckChildren],
            Some(true) => return vec![ChildEffect::Wait(WaitReason::Children)],
            Some(false) => {}
        }
    }
    if image.handback_queued {
        return vec![ChildEffect::Wait(WaitReason::Handback)];
    }
    if image.noticed_turn != Some(image.completed_ordinal) || image.reminder_turn {
        vec![
            ChildEffect::Remind,
            ChildEffect::MarkNoticed,
            ChildEffect::EnqueueReport,
        ]
    } else {
        vec![ChildEffect::EnqueueReport]
    }
}

pub fn newer_finish(
    reported: Option<&crate::subagent::SubagentFinishIdentity>,
    incoming: &crate::subagent::SubagentFinishIdentity,
) -> bool {
    reported
        .and_then(crate::subagent::SubagentFinishIdentity::completed_ordinal)
        .zip(incoming.completed_ordinal())
        .is_some_and(|(old, new)| old > new)
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SettlementSkip {
    Reviewer,
    AlreadyReported,
    Folded,
    Newer,
    AlreadyEnqueued,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SettlementPlan {
    Skip(SettlementSkip),
    InsertAccepted { ordinal: u64 },
    InsertPending { key: String },
}

pub fn settlement_plan(
    image: &ChildFinishImage,
    identity: &crate::subagent::SubagentFinishIdentity,
) -> SettlementPlan {
    if image.reviewer {
        return SettlementPlan::Skip(SettlementSkip::Reviewer);
    }
    if image.reported_finish.as_ref() == Some(identity) {
        return SettlementPlan::Skip(SettlementSkip::AlreadyReported);
    }
    if image.folded {
        return SettlementPlan::Skip(SettlementSkip::Folded);
    }
    if image.newer {
        return SettlementPlan::Skip(SettlementSkip::Newer);
    }
    if let Some(ordinal) = image.confirmed_ordinal
        && !image.unanswered
    {
        return if image.plain_exists {
            SettlementPlan::Skip(SettlementSkip::AlreadyEnqueued)
        } else {
            SettlementPlan::InsertAccepted { ordinal }
        };
    }
    if image.plain_exists || image.correction_exists {
        return SettlementPlan::Skip(SettlementSkip::AlreadyEnqueued);
    }
    let correction = image.unanswered && (image.confirmed_ordinal.is_some() || image.peer_possible);
    SettlementPlan::InsertPending {
        key: if correction {
            image.correction_key.clone()
        } else {
            image.plain_key.clone()
        },
    }
}

pub type DurableChildImage = ChildFinishImage;
pub fn recover(durable: &DurableChildImage) -> Vec<ChildEffect> {
    settle_child_step(durable)
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReminderAdmission {
    FollowUpSent,
    NotOwed,
    InspectReport,
}
pub fn reminder_admission(handback_tool: bool, in_flight: &[String]) -> ReminderAdmission {
    if handback_tool
        && in_flight
            .iter()
            .any(|id| crate::subagent::hold_follow_up_of(id).is_some())
    {
        ReminderAdmission::FollowUpSent
    } else if !handback_tool || !in_flight.is_empty() {
        ReminderAdmission::NotOwed
    } else {
        ReminderAdmission::InspectReport
    }
}

pub fn report_turn_ended(
    key: &str,
    accepted_ordinal: Option<u64>,
    parent: Option<&crate::state::ManagedSessionSnapshot>,
) -> bool {
    let (Some(accepted), Some(snapshot)) = (accepted_ordinal, parent) else {
        return false;
    };
    snapshot.operational.latest_ordinal >= accepted
        && !snapshot
            .operational
            .undelivered_mailbox_event_keys
            .iter()
            .any(|undelivered| undelivered == key)
        && matches!(
            snapshot.materialized.execution,
            crate::state::MaterializedExecutionState::Idle
        )
        && snapshot.materialized.active_turn.is_none()
        && snapshot.materialized.queued_prompts.is_empty()
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum FinishDisposition {
    NotFinished,
    Reported,
    Ready,
}
pub fn finish_disposition(
    identity_present: bool,
    reported: bool,
    handback_pending: bool,
) -> FinishDisposition {
    if handback_pending || !identity_present {
        FinishDisposition::NotFinished
    } else if reported {
        FinishDisposition::Reported
    } else {
        FinishDisposition::Ready
    }
}

#[cfg(test)]
mod bounded_journal;
#[cfg(test)]
mod fault_budget;
#[cfg(test)]
mod model;
#[cfg(test)]
mod orchestrator_model;
#[cfg(test)]
mod park_gate_model;
#[cfg(test)]
mod stale_notice_model;

#[cfg(test)]
mod projection_model;

/// A queued reviewer handback still belongs to the worker until executed.
pub fn reviewer_waits_for_handback(has_answer: bool, handback_queued: bool) -> bool {
    !has_answer && handback_queued
}

#[cfg(test)]
mod gate_model;

#[cfg(test)]
mod handback_gate_model;

/// Retain a settled turn while a parked child's observer is replaced.
pub fn forget_noticed(session_exists: bool) -> bool {
    !session_exists
}

pub fn dispatch_completion(
    noticed: Option<u64>,
    ordinal: u64,
    in_flight: bool,
    retry_holds: bool,
) -> bool {
    noticed != Some(ordinal) && !in_flight && !retry_holds
}

#[cfg(test)]
mod observer_model;

#[cfg(test)]
mod quota_model;

#[cfg(test)]
mod marker_model;

#[cfg(test)]
mod forward_model;
#[cfg(test)]
mod notice_model;

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ReminderDecision {
    Remind,
    Pending,
    Hold {
        recheck_at_ms: i64,
    },
    FollowUp {
        kind: crate::subagent::HoldFollowUpKind,
        running: Vec<String>,
    },
    NotOwed,
}

pub fn reminder_step(
    report: &crate::subagent::ReportState,
    now_ms: i64,
    turn_imminent_until_ms: Option<i64>,
) -> ReminderDecision {
    use crate::subagent::{HoldFollowUpKind, ReportState};
    match report {
        ReportState::Pending { remind: true } => ReminderDecision::Remind,
        ReportState::Pending { remind: false } => ReminderDecision::Pending,
        ReportState::Held {
            give_up_at_ms,
            follow_up: None,
            ..
        } => ReminderDecision::Hold {
            recheck_at_ms: *give_up_at_ms,
        },
        ReportState::Held {
            waiting_on,
            follow_up: Some(kind),
            ..
        } => {
            if *kind == HoldFollowUpKind::ProcessesExited
                && let Some(recheck_at_ms) = turn_imminent_until_ms
                && now_ms < recheck_at_ms
            {
                return ReminderDecision::Hold { recheck_at_ms };
            }
            ReminderDecision::FollowUp {
                kind: *kind,
                running: match kind {
                    HoldFollowUpKind::ProcessesExited => Vec::new(),
                    HoldFollowUpKind::GiveUp => waiting_on.clone(),
                },
            }
        }
        ReportState::Delivered(_) | ReportState::Fallback => ReminderDecision::NotOwed,
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ReminderSubmission {
    FollowUpSent,
    RecordReminder,
    Hold(i64),
    Retry,
    RetryFollowUp,
    RecordFailed,
}
pub fn reminder_submission(
    success: bool,
    follow_up: bool,
    unconfirmed: bool,
    refused: bool,
    imminent: Option<i64>,
) -> ReminderSubmission {
    if success {
        return if follow_up {
            ReminderSubmission::FollowUpSent
        } else {
            ReminderSubmission::RecordReminder
        };
    }
    if let Some(recheck) = imminent {
        return ReminderSubmission::Hold(recheck);
    }
    if unconfirmed {
        return ReminderSubmission::Retry;
    }
    if follow_up && !refused {
        return ReminderSubmission::RetryFollowUp;
    }
    ReminderSubmission::RecordFailed
}

#[cfg(test)]
mod coexist_model;

#[cfg(test)]
mod hold_model;

#[cfg(test)]
mod monotonic_model;

#[cfg(test)]
mod local_finish_model;

#[cfg(test)]
mod crash_model;
