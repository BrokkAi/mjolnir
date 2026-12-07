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
    Deferred,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PeerOutcome {
    Accepted(u64),
    Refused,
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
        PeerOutcome::Refused | PeerOutcome::LostAck => (PeerFinishState::Deferred, Vec::new()),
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
    RetryPark,
    ParkAfterParentTurn,
    Park,
    Settled,
}

pub fn settle_child_step(image: &ChildFinishImage) -> Vec<ChildEffect> {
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

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SettlementPlan {
    Skip,
    InsertAccepted { ordinal: u64 },
    InsertPending { key: String },
}

pub fn settlement_plan(
    image: &ChildFinishImage,
    identity: &crate::subagent::SubagentFinishIdentity,
) -> SettlementPlan {
    if image.reviewer
        || image.reported_finish.as_ref() == Some(identity)
        || image.folded
        || image.newer
    {
        return SettlementPlan::Skip;
    }
    if let Some(ordinal) = image.confirmed_ordinal
        && !image.unanswered
    {
        return if image.plain_exists {
            SettlementPlan::Skip
        } else {
            SettlementPlan::InsertAccepted { ordinal }
        };
    }
    if image.plain_exists || image.correction_exists {
        return SettlementPlan::Skip;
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

pub fn park_effect(wait_for_parent: bool) -> ChildEffect {
    if wait_for_parent {
        ChildEffect::ParkAfterParentTurn
    } else {
        ChildEffect::Park
    }
}

#[cfg(test)]
mod model;
