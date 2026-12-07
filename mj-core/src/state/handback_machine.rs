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
pub enum LocalFinish {
    Report { source: FinishSource },
    DeferToDaemon,
}

pub fn local_finish_decision(facts: &LocalTurnFacts) -> LocalFinish {
    if facts.busy
        || facts.review_open
        || facts.unfinished
        || (facts.handback_required && !facts.has_handback)
        || (!facts.has_handback && (facts.resumed_message || facts.empty_mailbox_wake))
    {
        LocalFinish::DeferToDaemon
    } else {
        LocalFinish::Report {
            source: if facts.has_handback {
                FinishSource::Handback
            } else {
                FinishSource::LastMessage
            },
        }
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
