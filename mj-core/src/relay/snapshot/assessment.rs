//! Assessment and frontier helpers.

use super::commands::{begin_delivered_message_turn, cancels_capacity_retry};
use super::mailbox::{record_delegated_mailbox_instructions, record_handback_mailbox_assignments};
use super::*;
use crate::attention::{
    AssessmentAttention, EntryMessage, NotificationKind, NotificationStackEntry,
};
use anyhow::{Result, anyhow, bail};

pub fn validate_relay_snapshot_frontiers(snapshot: &RelaySnapshot) -> Result<()> {
    if snapshot.acknowledged_through > snapshot.latest_ordinal {
        bail!("relay acknowledgement is ahead of the event frontier");
    }
    if snapshot.recovery_floor_ordinal > snapshot.latest_ordinal {
        bail!("relay recovery floor is ahead of the event frontier");
    }
    validate_relay_digest(&snapshot.latest_digest, "relay latest digest")?;
    validate_relay_digest(
        &snapshot.acknowledged_digest,
        "relay acknowledgement digest",
    )?;
    validate_relay_digest(
        &snapshot.recovery_floor_digest,
        "relay recovery floor digest",
    )?;
    if (snapshot.latest_ordinal == 0) != (snapshot.latest_digest == RELAY_EVENT_GENESIS_DIGEST) {
        bail!("relay latest frontier and genesis digest disagree");
    }
    if (snapshot.acknowledged_through == 0)
        != (snapshot.acknowledged_digest == RELAY_EVENT_GENESIS_DIGEST)
    {
        bail!("relay acknowledgement frontier and genesis digest disagree");
    }
    if (snapshot.recovery_floor_ordinal == 0)
        != (snapshot.recovery_floor_digest == RELAY_EVENT_GENESIS_DIGEST)
    {
        bail!("relay recovery floor and genesis digest disagree");
    }
    Ok(())
}

impl RelaySnapshot {
    pub fn advance_frontier(&mut self, ordinal: u64, digest: String) {
        self.latest_ordinal = ordinal;
        self.latest_digest = digest;
    }
}

pub(super) fn clear_notifications(snapshot: &mut RelaySnapshot, ordinal: u64) {
    snapshot.person_input_through = ordinal;
    snapshot.request = None;
    if !snapshot.notification_stack.entries.is_empty() {
        let stack = Arc::make_mut(&mut snapshot.notification_stack);
        stack.entries.clear();
        stack.revision = ordinal;
    }
}

pub(super) fn record_notification(
    snapshot: &mut RelaySnapshot,
    completed_ordinal: u64,
    completed_at_ms: i64,
    kind: NotificationKind,
    message: EntryMessage,
    ordinal: u64,
) {
    let entry = NotificationStackEntry {
        completed_at_ms,
        completed_ordinal,
        kind,
        message,
    };
    let search = snapshot
        .notification_stack
        .entries
        .binary_search_by_key(&completed_ordinal, |entry| entry.completed_ordinal);
    if let Ok(index) = search {
        let current = &snapshot.notification_stack.entries[index];
        if *current == entry || (current.kind == kind && entry.message == EntryMessage::Locating) {
            return;
        }
    }
    let stack = Arc::make_mut(&mut snapshot.notification_stack);
    match search {
        Ok(index) => stack.entries[index] = entry,
        Err(index) => stack.entries.insert(index, entry),
    }
    stack.revision = ordinal;
}

pub(super) fn settle_question_target(
    snapshot: &mut RelaySnapshot,
    completed_ordinal: u64,
    target: Option<&str>,
    ordinal: u64,
) {
    if completed_ordinal <= snapshot.person_input_through {
        return;
    }
    let entry = snapshot
        .notification_stack
        .entries
        .binary_search_by_key(&completed_ordinal, |entry| entry.completed_ordinal)
        .ok()
        .map(|index| &snapshot.notification_stack.entries[index]);
    if entry.is_some_and(|entry| {
        entry.kind != NotificationKind::NeedsInput || entry.message != EntryMessage::Locating
    }) {
        return;
    }
    if let Some(entry) = entry {
        record_notification(
            snapshot,
            completed_ordinal,
            entry.completed_at_ms,
            NotificationKind::NeedsInput,
            target.map_or(EntryMessage::None, |id| EntryMessage::Found(id.to_owned())),
            ordinal,
        );
    }
    if let Some(request) = snapshot
        .request
        .as_mut()
        .filter(|request| request.question.completed_ordinal == completed_ordinal)
    {
        request.question_message = target.map(str::to_owned);
    }
    if let Some(assessment) = snapshot
        .assessment
        .as_mut()
        .filter(|assessment| assessment.completed_ordinal == completed_ordinal)
    {
        Arc::make_mut(assessment).question_message = target.map(str::to_owned);
    }
}

/// Restore delivered parent authorization from the handback window saved by
/// workers that did not yet keep a dedicated Guardian projection.
pub fn seed_legacy_delegated_parent_instructions(snapshot: &mut RelaySnapshot) {
    use crate::continuation::GeneratedPrompt;
    use crate::guardian::{DelegatedParentInstruction, DelegatedParentInstructionKind};
    use crate::mailbox::HANDBACK_PARENT_MAILBOX_PREFIX;

    if !snapshot.delegated_parent_instructions.is_empty() {
        return;
    }
    let Some(context) = snapshot.handback_checks.context.clone() else {
        if snapshot.managed_subagent && snapshot.latest_prompt_accepted_ordinal.is_some() {
            snapshot.delegated_parent_instructions_omitted = true;
        }
        return;
    };

    // /clear reset the conversation, but kept lifetime handback assignments.
    // Only a retained receipt can prove that a legacy snapshot had a clear.
    let cleared_through = snapshot
        .handled_commands
        .values()
        .filter_map(|receipt| match receipt.outcome {
            Some(RelayCommandOutcome::ContextCleared { .. }) => receipt.terminal_ordinal,
            _ => None,
        })
        .max();

    snapshot.delegated_parent_instructions_omitted |= !context.authorization_complete;
    for message in context.messages {
        if message.role != "user" {
            continue;
        }
        let Some(raw_id) = message.id.strip_prefix("user:") else {
            continue;
        };
        let (id, kind) = if let Some(key) = raw_id.strip_prefix(HANDBACK_PARENT_MAILBOX_PREFIX) {
            if let Some(cleared) = cleared_through {
                match snapshot.delivered_mailbox_event_keys.get(key) {
                    Some(ordinal) if *ordinal > cleared => {}
                    Some(_) => continue,
                    None => {
                        snapshot.delegated_parent_instructions_omitted = true;
                        continue;
                    }
                }
            }
            (
                format!("parent-mailbox:{key}"),
                DelegatedParentInstructionKind::ParentMessage,
            )
        } else if cleared_through.is_none()
            && GeneratedPrompt::of(raw_id) == Some(GeneratedPrompt::SubagentSpawn)
        {
            (
                raw_id.to_owned(),
                DelegatedParentInstructionKind::SpawnBrief,
            )
        } else {
            continue;
        };
        // A head/tail trim did not change the legacy completeness flag, and
        // assistant eviction does not say whether a parent entry was lost.
        snapshot.delegated_parent_instructions_omitted |= message
            .text
            .contains(crate::assessment::TRIM_MIDDLE_MARKER_SUFFIX);
        record_delegated_parent_instruction(
            snapshot,
            DelegatedParentInstruction {
                id,
                kind,
                text: message.text,
            },
        );
    }
}

pub(in crate::relay) fn record_delegated_parent_instruction(
    snapshot: &mut RelaySnapshot,
    mut instruction: crate::guardian::DelegatedParentInstruction,
) {
    use crate::{assessment::MAX_MESSAGES, continuation::USER_BYTES};

    let instructions = &mut snapshot.delegated_parent_instructions;
    let omitted = &mut snapshot.delegated_parent_instructions_omitted;
    if instructions.iter().any(|input| input.id == instruction.id) {
        return;
    }
    let Some(text_budget) = USER_BYTES.checked_sub(instruction.id.len()) else {
        *omitted = true;
        return;
    };
    if instruction.text.len() > text_budget {
        instruction
            .text
            .truncate(instruction.text.floor_char_boundary(text_budget));
        *omitted = true;
    }
    instructions.push(instruction);
    let mut bytes = 0;
    let retained = instructions
        .iter()
        .rev()
        .take(MAX_MESSAGES)
        .take_while(|input| {
            bytes += input.id.len() + input.text.len();
            bytes <= USER_BYTES
        })
        .count();
    let removed = instructions.len() - retained;
    if removed > 0 {
        instructions.drain(..removed);
        *omitted = true;
    }
}

impl RelaySnapshot {
    pub fn apply_managed_subagent_configured(&mut self, managed: bool) {
        self.managed_subagent = managed;
    }
    pub fn apply_work_liveness_changed(&mut self, liveness: crate::work_facts::WorkLiveness) {
        if let Some(current) = self
            .work_liveness
            .as_mut()
            .filter(|current| current.completed_ordinal == liveness.completed_ordinal)
        {
            *current = liveness;
        }
    }
    pub fn apply_question_target_updated(
        &mut self,
        completed_ordinal: u64,
        message: &str,
        ordinal: u64,
    ) {
        settle_question_target(self, completed_ordinal, Some(message), ordinal);
    }
    pub fn apply_question_locator_finished(
        &mut self,
        completed_ordinal: u64,
        message: Option<&str>,
        ordinal: u64,
    ) {
        settle_question_target(self, completed_ordinal, message, ordinal);
    }
    pub fn apply_handback_check_started(&mut self, assignment_id: &str) {
        self.handback_checks
            .checked
            .insert(assignment_id.to_owned());
    }
}

impl RelaySnapshot {
    pub fn apply_turn_assessment_updated(
        &mut self,
        assessment: &crate::assessment::TurnAssessment,
        ordinal: u64,
        recorded_at_ms: i64,
    ) -> Result<()> {
        let snapshot = self;

        let current = snapshot
            .assessment
            .as_ref()
            .ok_or_else(|| anyhow!("assessment has no completed turn"))?;
        if current.turn_id != assessment.turn_id
            || current.completed_ordinal != assessment.completed_ordinal
            || !current.current()
        {
            bail!("assessment completion changed");
        }
        let completed_at_ms = current.completed_at_ms;
        if assessment.action == Some(crate::assessment::Action::RetryProvider)
            && assessment.status == crate::assessment::Status::Scheduled
        {
            let attempt = snapshot
                .capacity_retry
                .as_ref()
                .filter(|r| r.submitted)
                .map_or(1, |r| r.attempt.saturating_add(1));
            snapshot.capacity_retry = Some(CapacityRetry::new(
                attempt,
                assessment.completed_ordinal,
                recorded_at_ms,
            ));
        } else if assessment
            .action
            .is_some_and(|action| action != crate::assessment::Action::RetryProvider)
        {
            // Only consecutive provider refusals share a retry backoff.
            snapshot.capacity_retry = None;
        }
        if assessment.completed_ordinal > snapshot.person_input_through {
            if !snapshot.managed_subagent
                && let Some(question) = assessment.inferred_question()
            {
                let completed = question.completed_ordinal;
                if snapshot
                    .open_request()
                    .is_none_or(|request| request.question.completed_ordinal < completed)
                {
                    snapshot.request = Some(crate::assessment::OpenRequest {
                        question,
                        question_message: assessment
                            .question_message
                            .clone()
                            .or_else(|| snapshot.completed_reply_message.clone()),
                    });
                }
                let message = assessment
                    .question_message
                    .clone()
                    .map_or(EntryMessage::Locating, EntryMessage::Found);
                record_notification(
                    snapshot,
                    completed,
                    completed_at_ms,
                    NotificationKind::NeedsInput,
                    message,
                    ordinal,
                );
            } else {
                let completed = assessment.completed_ordinal;
                if snapshot.request.as_ref().is_some_and(|request| {
                    request.question.completed_ordinal == completed
                        && request.question.turn_id == assessment.turn_id
                }) {
                    snapshot.request = None;
                }
                if assessment.current()
                    && assessment.attention == Some(AssessmentAttention::Important)
                    && completed > snapshot.notifications_read_through
                {
                    let message = snapshot
                        .completed_reply_message
                        .clone()
                        .map_or(EntryMessage::None, EntryMessage::Found);
                    record_notification(
                        snapshot,
                        completed,
                        completed_at_ms,
                        NotificationKind::Important,
                        message,
                        ordinal,
                    );
                } else if let Ok(index) = snapshot
                    .notification_stack
                    .entries
                    .binary_search_by_key(&completed, |entry| entry.completed_ordinal)
                {
                    let stack = Arc::make_mut(&mut snapshot.notification_stack);
                    stack.entries.remove(index);
                    stack.revision = ordinal;
                }
            }
        }
        snapshot.retry_assessment = None;
        let mut assessment = assessment.clone();
        assessment.completed_at_ms = completed_at_ms;
        snapshot.assessment = Some(Arc::new(assessment));

        Ok(())
    }
    pub fn apply_steering_unconfirmed(&mut self, command_id: &str, message: &str) -> Result<()> {
        let snapshot = self;

        let steering = snapshot
            .steering
            .as_mut()
            .ok_or_else(|| anyhow!("unknown steering operation"))?;
        if steering.command_id != command_id {
            bail!("steering identity changed");
        }
        snapshot.apply_steering_decision(SteeringEvent::DeliveryUnconfirmed {
            command_id: command_id.to_owned(),
            message: message.to_owned(),
        });

        Ok(())
    }
}

impl RelaySnapshot {
    pub fn apply_guardian_reviewed(&mut self, review: &crate::guardian::PriorGuardianReview) {
        let snapshot = self;

        let reviews = &mut snapshot.prior_guardian_reviews;
        if !review.review_id.as_ref().is_some_and(|id| {
            reviews
                .iter()
                .any(|entry| entry.review_id.as_ref() == Some(id))
        }) {
            reviews.push(review.clone());
            let excess = reviews
                .len()
                .saturating_sub(crate::guardian::MAX_PRIOR_GUARDIAN_REVIEWS);
            reviews.drain(..excess);
        }
    }
}

impl RelaySnapshot {
    pub fn apply_retry_assessment_started(
        &mut self,
        command_id: &str,
        evidence: &crate::activity::verdict::TurnEvidence,
        ordinal: u64,
    ) -> Result<()> {
        let snapshot = self;

        let handled = snapshot
            .handled_commands
            .get(command_id)
            .ok_or_else(|| anyhow!("retry assessment for unknown command {command_id}"))?;
        if !snapshot
            .dispatches
            .get(command_id)
            .is_some_and(|dispatch| dispatch.command.kind() == RelayCommandKind::Prompt)
            && !handled
                .terminal_identity
                .as_ref()
                .is_some_and(|identity| identity.prompt)
        {
            bail!("retry assessment requires a prompt command");
        }
        let superseded = snapshot.handled_commands.iter().any(|(id, other)| {
            other.accepted_ordinal > handled.accepted_ordinal
                && (snapshot
                    .dispatches
                    .get(id)
                    .is_some_and(|dispatch| cancels_capacity_retry(&dispatch.command))
                    || other
                        .terminal_identity
                        .as_ref()
                        .is_some_and(|identity| identity.cancels_capacity_retry))
        });
        if !superseded {
            snapshot.retry_assessment = Some(RetryAssessment {
                command_id: command_id.to_owned(),
                ordinal,
                evidence: evidence.clone(),
            });
        }

        Ok(())
    }
    pub fn apply_retry_assessment_resolved(
        &mut self,
        command_id: &str,
        assessment_ordinal: u64,
        retryable: bool,
        ordinal: u64,
        recorded_at_ms: i64,
    ) {
        let snapshot = self;

        if snapshot.retry_assessment.as_ref().is_some_and(|pending| {
            pending.command_id == command_id && pending.ordinal == assessment_ordinal
        }) {
            snapshot.retry_assessment = None;
            if retryable {
                let attempt = snapshot
                    .capacity_retry
                    .as_ref()
                    .filter(|retry| retry.command_id == command_id)
                    .map_or(1, |retry| retry.attempt.saturating_add(1));
                snapshot.capacity_retry =
                    Some(CapacityRetry::new(attempt, ordinal, recorded_at_ms));
            } else {
                snapshot.capacity_retry = None;
            }
        }
    }
}

impl RelaySnapshot {
    pub(super) fn supersede_assessment_for_lifecycle(&mut self) {
        let snapshot = self;

        if let Some(a) = &mut snapshot.assessment {
            let a = std::sync::Arc::make_mut(a);
            a.status = crate::assessment::Status::Superseded;
            a.reason = "turn_or_lifecycle_changed".into();
        }
        if snapshot
            .capacity_retry
            .as_ref()
            .is_none_or(|r| !r.submitted)
        {
            snapshot.capacity_retry = None;
        }
    }
    pub(super) fn close_assistant_context(&mut self) {
        if let Some(context) = &mut self.assessment_context {
            Arc::make_mut(context).open_assistant_id = None;
        }
    }
}

impl RelaySnapshot {
    pub(super) fn apply_command_started_context(&mut self, command_id: &str) {
        if self
            .dispatches
            .get(command_id)
            .is_some_and(|dispatch| dispatch.command.kind() == RelayCommandKind::Prompt)
        {
            self.assessment_questions
                .retain(|id| !id.starts_with(crate::elicitation::TOOL_PERMISSION_ID_PREFIX));
        }
        self.apply_delivered_command_context(command_id, true);
    }
    pub(super) fn apply_delivered_command_context(&mut self, id: &str, command_started: bool) {
        let snapshot = self;
        let delivered = Some(id);
        if let Some(id) = delivered
            && !crate::continuation::is_restart_continuation(id)
            && let Some(RelayCommand::MailboxWake { events }) =
                snapshot.dispatches.get(id).map(|d| &d.command)
        {
            let events = events.clone();
            record_handback_mailbox_assignments(snapshot, &events);
            record_delegated_mailbox_instructions(snapshot, &events);
        }
        if let Some(id) = delivered
            && let Some(prompt) = snapshot
                .dispatches
                .get(id)
                .and_then(|d| d.command.prompt_blocks())
        {
            use crate::continuation::GeneratedPrompt;
            // The initial assignment can be queued before the worker records
            // that it is managed. Establish its quota frontier on dispatch.
            if snapshot.managed_subagent
                && (GeneratedPrompt::is_subagent_assignment(id)
                    || GeneratedPrompt::of(id) == Some(GeneratedPrompt::QuotaRetry))
            {
                begin_delivered_message_turn(&mut snapshot.continuation, id);
            }
            if GeneratedPrompt::is_subagent_assignment(id) {
                snapshot.handback_checks.assignment_id = Some(id.to_owned());
                snapshot.handback_checks.context.get_or_insert_default();
            }
            if let Some(context) = &mut snapshot.handback_checks.context {
                context.handback_user(id, &prompt);
            }
            if command_started
                && GeneratedPrompt::of(id) == Some(GeneratedPrompt::SubagentSpawn)
                && matches!(snapshot.dispatches[id].command, RelayCommand::Prompt { .. })
            {
                let text = prompt
                    .iter()
                    .filter_map(|block| match block {
                        ContentBlock::Text(text) => Some(text.text.as_str()),
                        _ => None,
                    })
                    .collect::<Vec<_>>()
                    .join("\n");
                record_delegated_parent_instruction(
                    snapshot,
                    crate::guardian::DelegatedParentInstruction {
                        id: id.to_owned(),
                        kind: crate::guardian::DelegatedParentInstructionKind::SpawnBrief,
                        text,
                    },
                );
            }
        }
        if let Some(id) = delivered
            && let Some(prompt) = snapshot
                .dispatches
                .get(id)
                .filter(|d| {
                    !matches!(
                        d.command,
                        RelayCommand::HandbackReminder { .. } | RelayCommand::HoldFollowUp { .. }
                    )
                })
                .and_then(|d| d.command.prompt_blocks())
            && let Some(context) = &mut snapshot.assessment_context
        {
            Arc::make_mut(context).user(id, &prompt);
        }
    }
}

impl RelaySnapshot {
    pub(super) fn apply_command_queued_assessment(
        &mut self,
        command_id: &str,
        command: &RelayCommand,
    ) {
        let snapshot = self;

        let automatic = matches!(
            command,
            RelayCommand::HandbackReminder { .. }
                | RelayCommand::HoldFollowUp { .. }
                | RelayCommand::MailboxWake { .. }
        ) || crate::continuation::is_generated_prompt(command_id)
            || crate::continuation::is_quota_goal_resume(command_id);
        if let Some(a) = &mut snapshot.assessment {
            let a = std::sync::Arc::make_mut(a);
            if let RelayCommand::SetQuotaRecovery { recovery, .. } = command {
                if a.current() && a.action == Some(crate::assessment::Action::RecoverQuota) {
                    a.status = if recovery.as_ref().is_some_and(|r| r.retry_at_ms.is_some()) {
                        crate::assessment::Status::Scheduled
                    } else {
                        crate::assessment::Status::Assessed
                    };
                    a.reason = match recovery {
                        Some(r) if r.retry_at_ms.is_some() => "quota_retry_scheduled",
                        Some(_) => "quota_deadline_unavailable",
                        None => "quota_recovery_cleared",
                    }
                    .into();
                }
            } else if automatic
                && (command.prompt_blocks().is_some()
                    || crate::continuation::is_quota_goal_resume(command_id))
            {
                a.status = crate::assessment::Status::Consumed;
                a.reason = "automatic_action_admitted".into();
            } else if cancels_capacity_retry(command)
                || matches!(
                    command,
                    RelayCommand::ClearContext
                        | RelayCommand::CancelTurnFor { .. }
                        | RelayCommand::ApplyQueuedFor { .. }
                )
            {
                a.status = crate::assessment::Status::Superseded;
                a.reason = "user_or_lifecycle_action".into();
            }
        }
    }
}

impl RelaySnapshot {
    pub(super) fn apply_prompt_completion_assessment(
        &mut self,
        command_id: &str,
        stop_reason: &str,
        diagnostic: Option<&crate::diagnostic::TurnDiagnostic>,
        ordinal: u64,
        recorded_at_ms: i64,
    ) {
        use crate::activity::verdict::CompletionEvidence;
        use crate::assessment::{Status, TurnAssessment};
        let snapshot = self;

        snapshot.completed_reply_message = snapshot
            .assessment_context
            .as_ref()
            .and_then(|context| context.open_assistant_id.as_deref())
            .and_then(crate::activity::question_locator::transcript_stable_id);
        let mut a = TurnAssessment::pending(
            command_id.to_owned(),
            ordinal,
            recorded_at_ms,
            CompletionEvidence::bounded(stop_reason, diagnostic),
        );
        if matches!(
            crate::state::classify_prompt_completion(stop_reason),
            crate::state::PromptCompletion::Cancelled
                | crate::state::PromptCompletion::InputRequired
        ) {
            a.status = Status::Superseded;
            a.reason = "explicit_handoff_or_cancellation".into();
        }
        if !snapshot.managed_subagent
            && crate::state::classify_prompt_completion(stop_reason)
                == crate::state::PromptCompletion::InputRequired
        {
            snapshot.request = Some(crate::assessment::OpenRequest {
                question: crate::assessment::InferredQuestion {
                    turn_id: command_id.to_owned(),
                    completed_ordinal: ordinal,
                },
                question_message: snapshot.completed_reply_message.clone(),
            });
            let message = snapshot
                .completed_reply_message
                .clone()
                .map_or(EntryMessage::None, EntryMessage::Found);
            record_notification(
                snapshot,
                ordinal,
                recorded_at_ms,
                NotificationKind::NeedsInput,
                message,
                ordinal,
            );
        }
        snapshot.assessment = Some(std::sync::Arc::new(a));
        if !snapshot.goal.running()
            && let Some(context) = &mut snapshot.assessment_context
        {
            Arc::make_mut(context).open_assistant_id = None;
        }
    }
    pub(super) fn apply_context_cleared_assessment(&mut self, ordinal: u64) {
        let snapshot = self;

        snapshot.assessment_context = Some(Default::default());
        snapshot.trusted_user_inputs.clear();
        snapshot.delegated_parent_instructions.clear();
        snapshot.delegated_parent_instructions_omitted = false;
        snapshot.prior_guardian_reviews.clear();
        snapshot.assessment = None;
        // The conversation that held any open request is gone, so fence it
        // like person input; a fresh conversation inherits no question.
        clear_notifications(snapshot, ordinal);
        snapshot.completed_reply_message = None;
    }
}

#[cfg(test)]
mod work_liveness_tests {
    use super::*;
    use crate::subagent::HoldFollowUpKind;
    use crate::work_facts::WorkLiveness;

    fn apply(snapshot: &mut RelaySnapshot, observation: RelayObservation) {
        let mut event = RelayEvent {
            format: RELAY_EVENT_FORMAT_V2,
            ordinal: snapshot.latest_ordinal + 1,
            previous_digest: String::new(),
            digest: String::new(),
            recorded_at_ms: 1,
            command_id: None,
            observation,
        };
        event.digest = relay_event_digest(&event).unwrap();
        crate::relay::legacy_apply::apply_relay_event(snapshot, &event).unwrap();
    }

    fn liveness(completed_ordinal: u64, alive: u32) -> WorkLiveness {
        WorkLiveness {
            completed_ordinal,
            alive,
            checked_at_ms: 9,
        }
    }

    #[test]
    fn a_recount_for_an_older_turn_is_dropped_and_a_snapshot_round_trips() {
        let mut snapshot = RelaySnapshot::new("liveness".into());
        snapshot.work_liveness = Some(liveness(7, 3));
        apply(
            &mut snapshot,
            RelayObservation::WorkLivenessChanged {
                liveness: liveness(5, 0),
            },
        );
        assert_eq!(snapshot.work_liveness, Some(liveness(7, 3)));
        apply(
            &mut snapshot,
            RelayObservation::WorkLivenessChanged {
                liveness: liveness(7, 1),
            },
        );
        assert_eq!(snapshot.work_liveness, Some(liveness(7, 1)));
        let restored: RelaySnapshot =
            serde_json::from_slice(&serde_json::to_vec(&snapshot).unwrap()).unwrap();
        assert_eq!(restored.work_liveness, snapshot.work_liveness);

        // A snapshot written before protocol 67 has no field and no liveness.
        let mut legacy = serde_json::to_value(RelaySnapshot::new("old".into())).unwrap();
        assert!(
            legacy
                .as_object_mut()
                .unwrap()
                .remove("work_liveness")
                .is_none()
        );
        let restored: RelaySnapshot = serde_json::from_value(legacy).unwrap();
        assert_eq!(restored.work_liveness, None);
    }

    #[test]
    fn hold_follow_up_replays_as_a_guarded_prompt_and_clears_liveness_when_it_starts() {
        let mut snapshot = RelaySnapshot::new("follow-up".into());
        snapshot.work_liveness = Some(liveness(7, 2));
        let command = RelayCommand::HoldFollowUp {
            completed_command_id: "handback-reminder-6".into(),
            completed_ordinal: 7,
            kind: HoldFollowUpKind::GiveUp,
            running: vec!["pid 4 sleep 1000".into()],
        };
        // The journal stores the command with its kind in snake_case.
        let json = serde_json::to_value(&command).unwrap();
        assert_eq!(json["data"]["kind"], "give_up");
        assert_eq!(
            serde_json::from_value::<RelayCommand>(json).unwrap(),
            command
        );
        assert_eq!(
            command.minimum_protocol(),
            crate::relay::RELAY_WORK_LIVENESS_PROTOCOL
        );
        let text = &command.prompt_blocks().unwrap()[0];
        let text = serde_json::to_string(text).unwrap();
        assert!(text.contains("[background wait ended] You have waited 30 minutes"));
        assert!(text.contains("- pid 4 sleep 1000"));
        apply(
            &mut snapshot,
            RelayObservation::CommandQueued {
                command_id: "hold-give-up-7".into(),
                command,
                created_at_ms: 1,
                insert_at_front: false,
            },
        );
        assert_eq!(
            snapshot.latest_prompt_accepted_ordinal,
            Some(snapshot.latest_ordinal)
        );
        // Queued is not running: a follow-up the queue drops leaves the child
        // held. Only its start supersedes the turn the liveness describes.
        assert_eq!(snapshot.work_liveness, Some(liveness(7, 2)));
        apply(
            &mut snapshot,
            RelayObservation::CommandStarted {
                command_id: "hold-give-up-7".into(),
                started_at_ms: 2,
            },
        );
        assert_eq!(snapshot.work_liveness, None);
    }

    // Protocol-66 workers decode `RelayCommand` with `deny_unknown_fields`, so
    // a reminder carrying `running` is rejected by them. The daemon therefore
    // fills `running` only for workers at protocol 67 or later, which
    // `minimum_protocol` enforces.
    #[test]
    fn a_reminder_with_processes_needs_protocol_67_and_without_them_stays_old() {
        let plain = RelayCommand::HandbackReminder {
            completed_command_id: "t".into(),
            completed_ordinal: 1,
            running: Vec::new(),
        };
        assert_eq!(plain.minimum_protocol(), 26);
        assert!(!serde_json::to_string(&plain).unwrap().contains("running"));
        let named = RelayCommand::HandbackReminder {
            completed_command_id: "t".into(),
            completed_ordinal: 1,
            running: vec!["pid 1 sleep".into()],
        };
        assert_eq!(
            named.minimum_protocol(),
            crate::relay::RELAY_WORK_LIVENESS_PROTOCOL
        );
    }
}
