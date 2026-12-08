//! Command lifecycle helpers.

use super::assessment::clear_notifications;
use super::mailbox::{claim_wake_mailbox_events, retain_delivered_mailbox_event_keys};
use super::*;
use crate::attention::NotificationKind;
use anyhow::{Result, anyhow, bail};

/// Retain input after a usage limit or recognized authentication refusal.
pub(super) fn retains_prompt_input(outcome: &RelayCommandOutcome) -> bool {
    let RelayCommandOutcome::Prompt {
        stop_reason,
        diagnostic,
        ..
    } = outcome
    else {
        return false;
    };
    match crate::state::classify_prompt_completion(stop_reason) {
        crate::state::PromptCompletion::QuotaLimit => true,
        crate::state::PromptCompletion::Error => diagnostic
            .as_ref()
            .is_some_and(crate::credentials::turn_diagnostic_reports_auth_failure),
        _ => false,
    }
}

impl RelaySnapshot {
    pub(super) fn apply_steering_decision(&mut self, event: SteeringEvent) {
        use crate::relay::dispatch_machine::{
            DispatchEffect, DispatchEvent, DispatchMachine, step,
        };
        let mut machine = DispatchMachine::borrowed(self);
        let Some(DispatchEffect::SteeringState(steering)) =
            step(&mut machine, DispatchEvent::SteeringTransition(event)).pop()
        else {
            unreachable!("steering transition must return a state")
        };
        self.steering = steering;
    }

    /// Drop execution payloads only after every side effect of a terminal event.
    pub fn compact_terminal_commands(&mut self) -> Result<bool> {
        let mut changed = false;
        for (id, handled) in &mut self.handled_commands {
            if handled.terminal_ordinal.is_some()
                && let Some(dispatch) = self.dispatches.get(id)
            {
                if handled.terminal_identity.is_none() {
                    handled.terminal_identity = Some(TerminalRelayCommandIdentity::from_command(
                        &dispatch.command,
                    )?);
                }
                self.dispatches.remove(id);
                changed = true;
            }
        }
        Ok(changed)
    }
}

impl TerminalRelayCommandIdentity {
    pub(super) fn from_command(command: &RelayCommand) -> Result<Self> {
        Ok(Self {
            digest: relay_command_digest(command)?,
            mailbox_event_key: match command {
                RelayCommand::DeliverMailboxEvent { event } => Some(event.key.clone()),
                _ => None,
            },
            prompt: command.kind() == RelayCommandKind::Prompt,
            cancels_capacity_retry: cancels_capacity_retry(command),
            releases_history: releases_history(command),
        })
    }
}

/// Legacy archive completions also retry collection of an acknowledged prefix.
/// Their coverage marker no longer determines current journal retention.
pub fn releases_history(command: &RelayCommand) -> bool {
    matches!(
        command,
        RelayCommand::CompleteCheckpoint { .. } | RelayCommand::AdvanceRecoveryFloor { .. }
    )
}

/// Explicit user work and lifecycle admission supersede automated recovery.
pub(super) fn cancels_capacity_retry(command: &RelayCommand) -> bool {
    matches!(
        command,
        RelayCommand::Prompt { .. }
            | RelayCommand::Cancel
            | RelayCommand::CancelTurn
            | RelayCommand::CancelTurnTarget { .. }
            | RelayCommand::SetConfig { .. }
            | RelayCommand::RestoreExecutionMode
            | RelayCommand::GoalControl { .. }
            | RelayCommand::SetSessionMode { .. }
            | RelayCommand::Close { .. }
    )
}

impl RelaySnapshot {
    pub fn finalize_steering_and_cancelling(&mut self) {
        let snapshot = self;
        if snapshot.steering.is_some() {
            use crate::relay::dispatch_machine::{
                DispatchEffect, DispatchEvent, DispatchMachine, step,
            };
            let mut machine = DispatchMachine::borrowed(snapshot);
            let Some(DispatchEffect::FinalizeSteering(resolve)) =
                step(&mut machine, DispatchEvent::FinalizeSteering).pop()
            else {
                unreachable!("steering finalization must return a state")
            };
            if resolve && let Some(steering) = snapshot.steering.as_mut() {
                steering.status = SteeringStatus::Resolved;
            }
        }
        if snapshot.cancelling_prompt_id.as_ref().is_some_and(|id| {
            snapshot.active_prompt.as_ref().map(|p| &p.command_id) != Some(id)
                && !(crate::continuation::is_restart_continuation(id)
                    && snapshot.dispatches.values().any(|dispatch| {
                        (matches!(dispatch.command, RelayCommand::CancelTurn)
                            || matches!(&dispatch.command, RelayCommand::CancelTurnTarget {
                            target: TurnInterruptTarget::QueuedRestart { command_id }
                        } if command_id == id))
                            && matches!(
                                dispatch.state,
                                RelayDispatchState::Queued
                                    | RelayDispatchState::Pending
                                    | RelayDispatchState::InFlight
                            )
                    }))
        }) {
            snapshot.cancelling_prompt_id = None;
        }
        // The stop belongs to the autonomous turn it named; once that turn is gone
        // (settled, interrupted, or taken over by a prompt) nothing is left to stop.
        if snapshot.cancelling_harness_turn.is_some_and(|target| {
            snapshot
                .autonomous_harness_turn()
                .is_none_or(|turn| turn.first_ordinal != target.first_ordinal)
        }) {
            snapshot.cancelling_harness_turn = None;
        }
    }
}

pub(super) fn terminalize_removed_prompts(
    snapshot: &mut RelaySnapshot,
    removed_command_ids: &[String],
    terminal_ordinal: u64,
) -> Result<()> {
    let mut retained = Vec::new();
    let mut frozen_contexts = Vec::new();
    for command_id in removed_command_ids {
        let dispatch = snapshot
            .dispatches
            .get_mut(command_id)
            .ok_or_else(|| anyhow!("removed unknown queued command {command_id}"))?;
        if !dispatch.command.is_queue_entry() || dispatch.state != RelayDispatchState::Queued {
            bail!("removed command {command_id} is not a queued command");
        }
        dispatch.state = RelayDispatchState::Rejected;
        snapshot
            .handled_commands
            .get_mut(command_id)
            .ok_or_else(|| anyhow!("removed command {command_id} is not in the ledger"))?
            .terminal_ordinal = Some(terminal_ordinal);
        snapshot
            .handled_commands
            .get_mut(command_id)
            .expect("removed command ledger was just checked")
            .failure = Some("queued command was removed".into());
        // A removed entry never starts, so nothing else will release the
        // mailbox context it holds (a restart continuation inherits one).
        snapshot.mailbox_prompt_contexts.remove(command_id);
        if let Some(context) = snapshot.frozen_prompt_contexts.remove(command_id) {
            frozen_contexts.push(context);
        }
        retained.extend(
            snapshot
                .quota_prompt_contexts
                .remove(command_id)
                .unwrap_or_default(),
        );
        retained.extend(
            snapshot
                .steered_prompt_contexts
                .remove(command_id)
                .unwrap_or_default(),
        );
    }
    retained.append(&mut snapshot.quota_interrupted_input);
    snapshot.quota_interrupted_input = retained;
    for context in frozen_contexts.into_iter().rev() {
        prepend_pending_prompt_context(&mut snapshot.pending_prompt_context, context);
    }
    snapshot.queued_prompts.retain(|queued| {
        !removed_command_ids
            .iter()
            .any(|command_id| command_id == &queued.command_id)
    });
    Ok(())
}

pub(super) fn settle_handback_quota(
    snapshot: &mut RelaySnapshot,
    handback: &crate::subagent::SubagentHandback,
) {
    if crate::state::handback_machine::record_local_handback(snapshot, handback, false).clear_quota
        && let Some(recovery) = snapshot.continuation.quota_recovery.as_mut()
    {
        recovery.reset_at_ms = None;
        recovery.retry_at_ms = None;
    }
}

/// The accepted delivery owns a new turn even after restore or cancellation.
/// It may recover from quota without granting new authorization or renewing
/// the ordinary nudge allowance.
pub(super) fn begin_delivered_message_turn(
    continuation: &mut crate::continuation::ContinuationState,
    command_id: &str,
) {
    if continuation.user_command_id.is_none() {
        continuation.user_command_id = Some(command_id.to_owned());
        continuation.suppressed = true;
    }
    continuation.completed_command_id = None;
    continuation.harness_turn = None;
    continuation.quota_suppressed = false;
    continuation.quota_recovery = None;
}

impl RelaySnapshot {
    pub fn apply_checkpoint_ready(
        &mut self,
        command_id: &str,
        through: u64,
        ordinal: u64,
        digest: &str,
    ) -> Result<()> {
        let snapshot = self;

        let Some(dispatch) = snapshot.dispatches.get(command_id) else {
            bail!("checkpoint ready for unknown command {command_id}");
        };
        if !matches!(dispatch.command, RelayCommand::BeginCheckpoint { .. }) {
            bail!("checkpoint ready for non-barrier command {command_id}");
        }
        if snapshot.checkpoint_barrier.as_deref() != Some(command_id) {
            bail!("checkpoint ready does not match the active barrier");
        }
        if through != ordinal {
            bail!("checkpoint ready frontier does not match its event ordinal");
        }
        snapshot.checkpoint_ready_through = Some(through);
        snapshot.checkpoint_ready_digest = Some(digest.to_owned());

        Ok(())
    }
}

impl RelaySnapshot {
    pub fn apply_harness_turn_started(&mut self, started_at_ms: i64, ordinal: u64) {
        let snapshot = &mut *self;

        // The agent moved on by itself, so a pending resume is moot. The
        // new turn gets its own check when it ends, which schedules again
        // if the quota still blocks it.
        if snapshot
            .continuation
            .quota_recovery
            .as_ref()
            .is_some_and(|r| !r.submitted)
        {
            snapshot.continuation.quota_recovery = None;
        }
        // Codex also reports native starts inside our own prompts; only a
        // start with no prompt in flight is a turn of the harness's own.
        snapshot.activity_turn_started_at_ms = Some(started_at_ms);
        snapshot.harness_turn = Some(StoredHarnessTurn {
            autonomous: snapshot.active_prompt.is_none(),
            started_at_ms,
            first_ordinal: ordinal,
        });
        snapshot.last_harness_turn_started_ordinal = Some(ordinal);
        if snapshot.execution == RelayExecutionState::Idle {
            snapshot.execution = RelayExecutionState::Running;
        }

        self.finalize_steering_and_cancelling();
        self.supersede_assessment_for_lifecycle();
    }
    pub fn apply_harness_turn_settled(
        &mut self,
        prompt_in_flight: bool,
        autonomous: Option<&SettledHarnessTurn>,
        ordinal: u64,
        recorded_at_ms: i64,
    ) {
        let snapshot = &mut *self;

        if let Some(turn) = autonomous {
            // The same rule as a prompted turn's outcome: whatever started
            // the turn, its end decides what the worker watches.
            snapshot.work_liveness = crate::work_facts::WorkLiveness::from_turn_facts(
                ordinal,
                turn.work_facts.as_deref(),
            );
            snapshot.harness_turn_work =
                turn.work_facts
                    .as_deref()
                    .map(|facts| crate::relay::HarnessTurnWork {
                        completed_ordinal: ordinal,
                        facts: facts.clone(),
                    });
            snapshot.turn_completion = Some(crate::activity::verdict::TurnCompletion {
                command_id: crate::continuation::harness_turn_id(turn.start_ordinal),
                completed_ordinal: ordinal,
                decision: crate::activity::verdict::Decision::KeepCurrent,
            });
        }
        let autonomous_turn = snapshot.autonomous_harness_turn();
        if let Some(turn) = autonomous_turn
            && !prompt_in_flight
        {
            snapshot.completed_reply_message = snapshot
                .assessment_context
                .as_ref()
                .and_then(|context| context.open_assistant_id.as_deref())
                .and_then(crate::activity::question_locator::transcript_stable_id);
            // Physical completion does not depend on a retained user command.
            // Missing authorization gates nudges, never provider assessment.
            snapshot.assessment = Some(std::sync::Arc::new(
                crate::assessment::TurnAssessment::pending(
                    crate::continuation::harness_turn_id(turn.first_ordinal),
                    ordinal,
                    recorded_at_ms,
                    crate::activity::verdict::CompletionEvidence::bounded(
                        "harness_turn_settled",
                        None,
                    ),
                ),
            ));
        }
        if let Some(turn) = autonomous_turn
            && !prompt_in_flight
            && snapshot.continuation.user_command_id.is_some()
        {
            let id = crate::continuation::harness_turn_id(turn.first_ordinal);
            snapshot.continuation.completed_command_id = Some(id.clone());
            snapshot.continuation.harness_turn = Some(crate::continuation::HarnessCompletion {
                id,
                start_position: turn.first_ordinal,
                settled_ordinal: ordinal,
                settled_at_ms: recorded_at_ms,
            });
        }
        snapshot.harness_turn = None;
        if snapshot.active_prompt.is_none() && snapshot.execution == RelayExecutionState::Running {
            snapshot.execution = RelayExecutionState::Idle;
        }

        self.finalize_steering_and_cancelling();
        if !prompt_in_flight {
            self.close_assistant_context();
        }
    }
    pub fn apply_session_restarted(&mut self) {
        let snapshot = &mut *self;

        snapshot.assessment_questions.clear();
        snapshot.pending_elicitations.clear();
        snapshot.goal.restart();
        if snapshot.harness_turn.take().is_some()
            && snapshot.active_prompt.is_none()
            && snapshot.execution == RelayExecutionState::Running
        {
            snapshot.execution = RelayExecutionState::Idle;
        }

        self.finalize_steering_and_cancelling();
        self.close_assistant_context();
    }
    pub fn apply_closing(&mut self) {
        let snapshot = &mut *self;

        snapshot.retry_assessment = None;
        snapshot.capacity_retry = None;
        snapshot.harness_turn = None;
        snapshot.execution = RelayExecutionState::Closing;

        self.finalize_steering_and_cancelling();
        self.supersede_assessment_for_lifecycle();
    }
    pub fn apply_closed(&mut self) {
        let snapshot = &mut *self;

        snapshot.retry_assessment = None;
        snapshot.capacity_retry = None;
        snapshot.activity_turn_started_at_ms = None;
        snapshot.harness_turn = None;
        snapshot.execution = RelayExecutionState::Closed;
        snapshot.active_prompt = None;

        self.finalize_steering_and_cancelling();
        self.supersede_assessment_for_lifecycle();
    }
}

impl RelaySnapshot {
    pub fn apply_command_started(&mut self, command_id: &str, started_at_ms: i64) -> Result<()> {
        let snapshot = &mut *self;

        let dispatch = snapshot
            .dispatches
            .get_mut(command_id)
            .ok_or_else(|| anyhow!("started unknown relay command {command_id}"))?;
        dispatch.state = RelayDispatchState::Pending;
        let eligible = dispatch.command.accepts_prompt_context();
        if eligible {
            if !snapshot.quota_interrupted_input.is_empty() {
                snapshot
                    .quota_prompt_contexts
                    .entry(command_id.to_owned())
                    .or_default()
                    .append(&mut snapshot.quota_interrupted_input);
            }
            let mut frozen = Vec::new();
            if snapshot
                .pending_prompt_context
                .as_ref()
                .is_some_and(|context| {
                    context.attached_command_id.is_none()
                        || context.attached_command_id.as_deref() == Some(command_id)
                })
            {
                frozen.push(
                    snapshot
                        .pending_prompt_context
                        .take()
                        .expect("checked context")
                        .text,
                );
            }
            let accepted = snapshot
                .handled_commands
                .get(command_id)
                .ok_or_else(|| anyhow!("started unaccepted relay command {command_id}"))?
                .accepted_ordinal;
            snapshot.pending_user_shell_contexts.retain(|context| {
                if context.accepted_ordinal < accepted
                    && (context.attached_command_id.is_none()
                        || context.attached_command_id.as_deref() == Some(command_id))
                {
                    frozen.push(context.text.clone());
                    false
                } else {
                    true
                }
            });
            if !frozen.is_empty() {
                let context = snapshot
                    .frozen_prompt_contexts
                    .entry(command_id.to_owned())
                    .or_default();
                if !context.is_empty() {
                    context.push_str("\n\n");
                }
                context.push_str(&frozen.join("\n\n"));
            }
        }
        match &dispatch.command {
            RelayCommand::Prompt { .. }
            | RelayCommand::HandbackReminder { .. }
            | RelayCommand::HoldFollowUp { .. }
            | RelayCommand::MailboxWake { .. }
            | RelayCommand::ContinueAuthorizedWork { .. }
            | RelayCommand::ResumeAfterQuota { .. } => {
                let index = snapshot
                    .queued_prompts
                    .iter()
                    .position(|queued| queued.command_id == command_id)
                    .ok_or_else(|| anyhow!("started prompt {command_id} was not queued"))?;
                let queued = snapshot.queued_prompts.remove(index);
                snapshot.execution = RelayExecutionState::Running;
                // New input supersedes the finished turn the liveness
                // describes once it runs, not while it is only queued: a
                // queued prompt that is dropped leaves the child held.
                snapshot.work_liveness = None;
                snapshot.activity_turn_started_at_ms = Some(started_at_ms);
                snapshot.active_prompt = Some(ActiveRelayPrompt {
                    command_id: queued.command_id,
                    created_at_ms: queued.created_at_ms,
                    started_at_ms,
                });
            }
            // A configuration change leaves the queue when it starts, but
            // the ACP session stays idle: it applies between turns.
            RelayCommand::SetConfig { .. } => {
                let index = snapshot
                    .queued_prompts
                    .iter()
                    .position(|queued| queued.command_id == command_id)
                    .ok_or_else(|| {
                        anyhow!("started configuration change {command_id} was not queued")
                    })?;
                snapshot.queued_prompts.remove(index);
            }
            RelayCommand::Close { .. } => snapshot.execution = RelayExecutionState::Closing,
            RelayCommand::RunUserShell { .. } => {
                let shell = snapshot
                    .active_user_shells
                    .get_mut(command_id)
                    .ok_or_else(|| anyhow!("started unknown user shell {command_id}"))?;
                shell.started_at_ms = Some(started_at_ms);
            }
            RelayCommand::BeginCheckpoint { .. } => {
                if snapshot.checkpoint_barrier.is_some() {
                    bail!("checkpoint barrier started while another barrier was active");
                }
                snapshot.checkpoint_barrier = Some(command_id.to_owned());
                snapshot.checkpoint_ready_through = None;
                snapshot.checkpoint_ready_digest = None;
            }
            _ => {}
        }

        self.finalize_steering_and_cancelling();
        self.apply_command_started_context(command_id);
        self.compact_terminal_commands()?;
        Ok(())
    }
}

impl RelaySnapshot {
    pub fn apply_command_queued(
        &mut self,
        command_id: &str,
        command: &RelayCommand,
        created_at_ms: i64,
        insert_at_front: bool,
        ordinal: u64,
        _recorded_at_ms: i64,
    ) -> Result<()> {
        let snapshot = &mut *self;

        snapshot
            .validate_notification_command(command)
            .map_err(anyhow::Error::msg)?;
        if command.prompt_blocks().is_some() {
            snapshot.latest_prompt_accepted_ordinal = Some(ordinal);
        }
        match command {
            RelayCommand::SetReviewOpen { open } => snapshot.review_open = *open,
            RelayCommand::RecordLocalHandback { handback } => {
                if crate::state::handback_machine::record_local_handback(snapshot, handback, false)
                    .admission
                    == crate::state::handback_machine::HandbackAdmission::Record
                {
                    snapshot.recorded_handbacks.push(handback.clone());
                    if snapshot.recorded_handbacks.len() > 32 {
                        snapshot.recorded_handbacks.remove(0);
                    }
                }
            }
            RelayCommand::RecordLocalFinish { receipt } => {
                if !snapshot
                    .locally_reported_finishes
                    .iter()
                    .any(|old| old.completed_ordinal == receipt.completed_ordinal)
                {
                    snapshot.locally_reported_finishes.push(receipt.clone());
                    if snapshot.locally_reported_finishes.len() > 32 {
                        snapshot.locally_reported_finishes.remove(0);
                    }
                }
            }
            RelayCommand::DeliverMailboxEvent { event } => {
                if event.key.trim().is_empty()
                    || event.source.trim().is_empty()
                    || !event.has_renderable_content()
                {
                    bail!("mailbox event key, source, and content are required");
                }
                if snapshot
                    .pending_mailbox_events
                    .iter()
                    .any(|pending| pending.key == event.key)
                    || snapshot
                        .delivered_mailbox_event_keys
                        .contains_key(&event.key)
                {
                    bail!("mailbox event key was queued more than once");
                }
                snapshot.pending_mailbox_events.push(event.clone());
            }
            RelayCommand::MailboxWake { events } => {
                claim_wake_mailbox_events(snapshot, events, ordinal)?;
            }
            RelayCommand::Steer {
                active_prompt_id,
                queued_prompt_id,
            } => {
                snapshot.apply_steering_decision(SteeringEvent::Queued(SteeringOperation {
                    command_id: command_id.to_owned(),
                    active_prompt_id: active_prompt_id.clone(),
                    queued_prompt_id: queued_prompt_id.clone(),
                    status: SteeringStatus::Pending,
                    message: None,
                }));
            }
            RelayCommand::CancelTurnFor { active_prompt_id }
            | RelayCommand::ApplyQueuedFor {
                active_prompt_id, ..
            } => snapshot.cancelling_prompt_id = Some(active_prompt_id.clone()),
            RelayCommand::CancelTurnTarget { target } => match target {
                TurnInterruptTarget::ActivePrompt { command_id }
                | TurnInterruptTarget::QueuedRestart { command_id } => {
                    snapshot.cancelling_prompt_id = Some(command_id.to_owned());
                }
                TurnInterruptTarget::CapacityRetry { command_id } => {
                    if snapshot
                        .active_prompt
                        .as_ref()
                        .is_some_and(|prompt| prompt.command_id == *command_id)
                    {
                        snapshot.cancelling_prompt_id = Some(command_id.to_owned());
                    }
                }
                TurnInterruptTarget::GoalResume { .. }
                | TurnInterruptTarget::QuotaRecovery { .. } => {}
                TurnInterruptTarget::Autonomous { start_ordinal } => {
                    if snapshot
                        .cancelling_harness_turn
                        .is_none_or(|stop| stop.first_ordinal != *start_ordinal)
                    {
                        snapshot.cancelling_harness_turn = Some(HarnessTurnCancel {
                            first_ordinal: *start_ordinal,
                            applied: false,
                        });
                    }
                }
            },
            RelayCommand::Cancel | RelayCommand::CancelTurn => {
                snapshot.cancelling_prompt_id = snapshot
                    .active_prompt
                    .as_ref()
                    .map(|prompt| prompt.command_id.to_owned())
                    .or_else(|| {
                        matches!(command, RelayCommand::CancelTurn)
                            .then(|| {
                                snapshot
                                    .queued_prompts
                                    .iter()
                                    .find(|queued| {
                                        crate::continuation::is_restart_continuation(
                                            &queued.command_id,
                                        )
                                    })
                                    .map(|queued| queued.command_id.to_owned())
                            })
                            .flatten()
                    });
                if matches!(command, RelayCommand::Cancel)
                    && let Some(receiver) = &snapshot.cancelling_prompt_id
                {
                    snapshot
                        .cancel_steer_receivers
                        .insert(command_id.to_owned(), receiver.clone());
                }
                // Without a prompt or queued recovery target, the stop
                // is aimed at the harness's own turn. A second stop of the same turn never
                // downgrades an acknowledged first one.
                if snapshot.cancelling_prompt_id.is_none()
                    && let Some(turn) = snapshot.autonomous_harness_turn()
                    && snapshot
                        .cancelling_harness_turn
                        .is_none_or(|target| target.first_ordinal != turn.first_ordinal)
                {
                    snapshot.cancelling_harness_turn = Some(HarnessTurnCancel {
                        first_ordinal: turn.first_ordinal,
                        applied: false,
                    });
                }
            }
            _ => {}
        }
        match command {
            // Legacy protocol-39 journals still replay this command.
            RelayCommand::SetSubagentWait { .. } => {}
            RelayCommand::Prompt { prompt }
                if crate::continuation::is_user_authored_message(
                    Some(command_id),
                    &prompt
                        .iter()
                        .filter_map(|b| {
                            if let ContentBlock::Text(t) = b {
                                Some(t.text.as_str())
                            } else {
                                None
                            }
                        })
                        .collect::<Vec<_>>()
                        .join("\n"),
                ) =>
            {
                clear_notifications(snapshot, ordinal);
                let context = crate::acp::context_command(prompt).is_some();
                snapshot.continuation = crate::continuation::ContinuationState {
                    user_command_id: Some(command_id.to_owned()),
                    suppressed: context,
                    quota_suppressed: context,
                    withdrawn_ordinal: if context {
                        Some(ordinal)
                    } else {
                        snapshot.continuation.withdrawn_ordinal
                    },
                    ..Default::default()
                };
            }
            RelayCommand::ContinueAuthorizedWork { attempt, .. } => {
                snapshot.continuation.attempts = *attempt;
                snapshot.continuation.completed_command_id = None;
                snapshot.continuation.harness_turn = None;
            }
            // Another session's message delivered as a turn, by a mailbox
            // wake or, for workers without mailbox delivery, as a prompt. A
            // wake is known by its ID, as the projection knows it: restored
            // from a checkpoint it is a plain prompt under that ID.
            RelayCommand::MailboxWake { .. } | RelayCommand::Prompt { .. }
                if crate::continuation::carries_mailbox_wake(command_id)
                    || crate::continuation::GeneratedPrompt::of(command_id)
                        == Some(crate::continuation::GeneratedPrompt::SessionMessageTurn) =>
            {
                begin_delivered_message_turn(&mut snapshot.continuation, command_id);
            }
            RelayCommand::InstallPromptContext { text } => {
                match snapshot.pending_prompt_context.as_mut() {
                    Some(context) if context.text != *text => {
                        context.text.push_str("\n\n");
                        context.text.push_str(text);
                    }
                    Some(_) => {}
                    None => {
                        snapshot.pending_prompt_context = Some(PendingPromptContext {
                            text: text.clone(),
                            attached_command_id: None,
                        })
                    }
                }
            }
            RelayCommand::DismissQuestion { question } => {
                if snapshot.open_request().map(|request| &request.question) != Some(question) {
                    bail!("dismissed question no longer matches the open request");
                }
                clear_notifications(snapshot, ordinal);
                if let Some(context) = &mut snapshot.assessment_context {
                    Arc::make_mut(context).set_aside_replies(false);
                }
            }
            RelayCommand::ClearNotifications { .. } => {
                if snapshot.open_request().is_some()
                    && let Some(context) = &mut snapshot.assessment_context
                {
                    Arc::make_mut(context).set_aside_replies(false);
                }
                clear_notifications(snapshot, ordinal);
            }
            RelayCommand::NotificationsRead { through } => {
                if *through > snapshot.notifications_read_through {
                    snapshot.notifications_read_through = *through;
                    if snapshot.notification_stack.entries.iter().any(|entry| {
                        entry.kind == NotificationKind::Important
                            && entry.completed_ordinal <= *through
                    }) {
                        let stack = Arc::make_mut(&mut snapshot.notification_stack);
                        stack.entries.retain(|entry| {
                            entry.kind != NotificationKind::Important
                                || entry.completed_ordinal > *through
                        });
                        stack.revision = ordinal;
                    }
                }
            }
            RelayCommand::SeedAssessmentContext { context, .. } => {
                snapshot.assessment_context = Some(Arc::new((**context).clone()));
                if let Some(a) = snapshot.assessment.as_mut().filter(|a| {
                    a.current()
                        && !matches!(
                            a.action,
                            Some(
                                crate::assessment::Action::RetryProvider
                                    | crate::assessment::Action::RecoverQuota
                            )
                        )
                }) {
                    let a = Arc::make_mut(a);
                    a.classify_again(ordinal);
                    a.failures = 0;
                    a.retry_at_ms = None;
                    a.reason = "authorization_evidence_changed".into();
                }
            }
            RelayCommand::SetQuotaRecovery { recovery, .. } => {
                snapshot.continuation.quota_recovery = recovery.as_deref().cloned();
            }
            RelayCommand::ResumeAfterQuota { .. }
            | RelayCommand::GoalControl {
                action: crate::goal::GoalControlAction::Resume,
            } if matches!(command, RelayCommand::ResumeAfterQuota { .. })
                || crate::continuation::is_quota_goal_resume(command_id) =>
            {
                if let Some(recovery) = &mut snapshot.continuation.quota_recovery {
                    recovery.submitted = true;
                }
                snapshot.continuation.completed_command_id = None;
                snapshot.continuation.harness_turn = None;
                snapshot.continuation.suppressed = false;
            }
            RelayCommand::Cancel
            | RelayCommand::CancelTurn
            | RelayCommand::CancelTurnFor { .. }
            | RelayCommand::CancelTurnTarget { .. }
            | RelayCommand::ApplyQueuedFor { .. }
            | RelayCommand::ClearContext
            | RelayCommand::GoalControl { .. }
            | RelayCommand::RestoreExecutionMode
            | RelayCommand::SetSessionMode { .. } => {
                snapshot.continuation.suppressed = true;
                snapshot.continuation.quota_suppressed = true;
                snapshot.continuation.withdrawn_ordinal = Some(ordinal);
            }
            _ => {}
        }
        // A quota goal resume is automatic work, not the user taking over.
        let user_control = !crate::continuation::is_quota_goal_resume(command_id);
        // A checkpoint barrier is Mjolnir's own housekeeping (a routine
        // copy, a worker replacement, a file write), not the user taking
        // over, so it leaves a scheduled recovery alone (F18).
        if (cancels_capacity_retry(command) && user_control)
            || matches!(
                command,
                RelayCommand::CancelTurnFor { .. }
                    | RelayCommand::ApplyQueuedFor { .. }
                    | RelayCommand::ClearContext
            )
        {
            snapshot.continuation.quota_recovery = None;
            if !matches!(command, RelayCommand::Prompt { .. }) {
                snapshot.continuation.quota_suppressed = true;
                snapshot.continuation.withdrawn_ordinal = Some(ordinal);
            }
        }
        if cancels_capacity_retry(command)
            || matches!(
                command,
                RelayCommand::CancelTurnFor { .. }
                    | RelayCommand::ApplyQueuedFor { .. }
                    | RelayCommand::ClearContext
            )
        {
            // A checkpoint barrier is housekeeping, so it leaves a pending
            // retry assessment alone, as it leaves a quota recovery (F24).
            snapshot.retry_assessment = None;
        }
        if cancels_capacity_retry(command) {
            if let Some(retry) = snapshot.capacity_retry.as_mut()
                && retry.command_id == command_id
                && matches!(command, RelayCommand::Prompt { .. })
            {
                retry.submitted = true;
            } else {
                snapshot.capacity_retry = None;
            }
        }
        snapshot.handled_commands.insert(
            command_id.to_owned(),
            HandledRelayCommand {
                terminal_identity: None,
                accepted_ordinal: ordinal,
                terminal_ordinal: None,
                outcome: None,
                failure: None,
            },
        );
        snapshot.dispatches.insert(
            command_id.to_owned(),
            RelayDispatchRecord {
                command: command.clone(),
                state: RelayDispatchState::Queued,
            },
        );
        // Prompts and configuration changes share one FIFO queue so they
        // reach the agent in the order the user submitted them.
        if command.is_queue_entry() {
            let entry = QueuedRelayPrompt {
                command_id: command_id.to_owned(),
                created_at_ms,
            };
            if insert_at_front {
                snapshot.queued_prompts.insert(0, entry);
            } else {
                snapshot.queued_prompts.push(entry);
            }
        }
        if let RelayCommand::RunUserShell { command } = command {
            snapshot.active_user_shells.insert(
                command_id.to_owned(),
                ActiveUserShell {
                    command_id: command_id.to_owned(),
                    command: command.clone(),
                    created_at_ms,
                    started_at_ms: None,
                },
            );
        }
        if matches!(command, RelayCommand::ClearContext) {
            snapshot.activity_turn_started_at_ms = Some(created_at_ms);
            snapshot.execution = RelayExecutionState::Running;
        }
        if matches!(command, RelayCommand::Close { .. }) {
            snapshot.execution = RelayExecutionState::Closing;
        }

        self.finalize_steering_and_cancelling();
        self.apply_command_queued_assessment(command_id, command);
        self.compact_terminal_commands()?;
        Ok(())
    }
}

impl RelaySnapshot {
    pub fn apply_command_completed(
        &mut self,
        command_id: &str,
        observed_kind: Option<RelayCommandKind>,
        observed_barrier: Option<&str>,
        outcome: &RelayCommandOutcome,
        ordinal: u64,
        recorded_at_ms: i64,
    ) -> Result<()> {
        let snapshot = &mut *self;

        let command = snapshot
            .dispatches
            .get(command_id)
            .ok_or_else(|| anyhow!("completed unknown relay command {command_id}"))?
            .command
            .clone();
        if observed_kind.is_some_and(|kind| kind != command.kind()) {
            bail!("completed command {command_id} has the wrong command identity");
        }
        if let Some(observed_barrier) = observed_barrier {
            match &command {
                RelayCommand::CompleteCheckpoint { barrier_command_id }
                | RelayCommand::ReleaseCheckpoint { barrier_command_id }
                    if barrier_command_id == observed_barrier => {}
                _ => bail!("completed command {command_id} has the wrong checkpoint identity"),
            }
        }
        snapshot
            .dispatches
            .get_mut(command_id)
            .expect("dispatch disappeared")
            .state = RelayDispatchState::Completed;
        snapshot
            .handled_commands
            .get_mut(command_id)
            .ok_or_else(|| anyhow!("completed command {command_id} is not in the ledger"))?
            .terminal_ordinal = Some(ordinal);
        snapshot
            .handled_commands
            .get_mut(command_id)
            .expect("completed command ledger was just checked")
            .outcome = Some(outcome.clone());
        if let RelayCommandOutcome::Prompt {
            stop_reason,
            work_facts,
            ..
        } = outcome
        {
            snapshot.work_liveness =
                crate::work_facts::WorkLiveness::from_turn_facts(ordinal, work_facts.as_deref());
            // Always `KeepCurrent`; see `TurnCompletion` for why the field
            // is still written.
            snapshot.turn_completion = Some(crate::activity::verdict::TurnCompletion {
                command_id: command_id.to_owned(),
                completed_ordinal: ordinal,
                decision: crate::activity::verdict::Decision::KeepCurrent,
            });
            snapshot.continuation.completed_command_id = snapshot
                .continuation
                .user_command_id
                .as_ref()
                .map(|_| command_id.to_owned());
            snapshot.continuation.harness_turn = None;
            if crate::state::classify_prompt_completion(stop_reason)
                != crate::state::PromptCompletion::Finished
            {
                snapshot.continuation.suppressed = true;
            }
            if snapshot
                .retry_assessment
                .as_ref()
                .is_none_or(|assessment| assessment.command_id != command_id)
                && snapshot
                    .capacity_retry
                    .as_ref()
                    .is_none_or(|r| r.command_id != command_id)
            {
                snapshot.capacity_retry = None;
            }
        }
        if retains_prompt_input(outcome) && command.prompt_blocks().is_some() {
            let mut input = snapshot
                .quota_prompt_contexts
                .remove(command_id)
                .unwrap_or_default();
            let mut hidden = Vec::new();
            if let Some(context) = snapshot.mailbox_prompt_contexts.get(command_id) {
                hidden.push(context.clone());
            }
            if let Some(context) = snapshot.frozen_prompt_contexts.get(command_id) {
                hidden.push(context.clone());
            }
            if let Some(context) = snapshot.pending_prompt_context.as_ref()
                && context.attached_command_id.as_deref() == Some(command_id)
            {
                hidden.push(context.text.clone());
            }
            hidden.extend(
                snapshot
                    .pending_user_shell_contexts
                    .iter()
                    .filter(|context| context.attached_command_id.as_deref() == Some(command_id))
                    .map(|context| context.text.clone()),
            );
            if !hidden.is_empty() {
                use agent_client_protocol::v1::schema::{
                    EmbeddedResource, EmbeddedResourceResource, TextResourceContents,
                };
                input.push(ContentBlock::Resource(EmbeddedResource::new(
                    EmbeddedResourceResource::TextResourceContents(TextResourceContents::new(
                        hidden.join("\n\n"),
                        crate::relay::HIDDEN_PROMPT_CONTEXT_URI,
                    )),
                )));
            }
            let generated_retry = matches!(
                command,
                RelayCommand::ResumeAfterQuota { .. } | RelayCommand::ContinueAuthorizedWork { .. }
            ) || crate::continuation::GeneratedPrompt::of(
                crate::continuation::carried_command(command_id),
            )
            .is_some_and(|generated| {
                matches!(
                    generated,
                    crate::continuation::GeneratedPrompt::QuotaRetry
                        | crate::continuation::GeneratedPrompt::AuthenticationRetry
                )
            });
            // Restart continuations dispatch only a note; retain the carried payload.
            if !generated_retry && let Some(blocks) = command.prompt_blocks() {
                input.extend(blocks.iter().cloned());
            }
            if let Some(steered) = snapshot.steered_prompt_contexts.remove(command_id) {
                input.extend(steered);
            }
            snapshot.quota_interrupted_input.extend(input);
        } else {
            snapshot.quota_prompt_contexts.remove(command_id);
            snapshot.steered_prompt_contexts.remove(command_id);
        }
        snapshot.frozen_prompt_contexts.remove(command_id);
        let cancel_receiver = snapshot.cancel_steer_receivers.remove(command_id);
        match (command, outcome) {
            (
                RelayCommand::Prompt { .. }
                | RelayCommand::HandbackReminder { .. }
                | RelayCommand::HoldFollowUp { .. }
                | RelayCommand::MailboxWake { .. }
                | RelayCommand::ContinueAuthorizedWork { .. }
                | RelayCommand::ResumeAfterQuota { .. },
                RelayCommandOutcome::Prompt { .. },
            ) => {
                if snapshot
                    .active_prompt
                    .as_ref()
                    .map(|active| active.command_id.as_str())
                    == Some(command_id)
                {
                    snapshot.active_prompt = None;
                    if snapshot.cancelling_prompt_id.as_deref() == Some(command_id) {
                        snapshot.cancelling_prompt_id = None;
                    }
                }
                // ACP completion must not settle a later native goal turn.
                if !snapshot.goal.running() {
                    snapshot.harness_turn = None;
                }
                if snapshot.execution == RelayExecutionState::Running && !snapshot.goal.running() {
                    snapshot.execution = RelayExecutionState::Idle;
                }
                if snapshot
                    .pending_prompt_context
                    .as_ref()
                    .and_then(|context| context.attached_command_id.as_deref())
                    == Some(command_id)
                {
                    snapshot.pending_prompt_context = None;
                }
                snapshot
                    .pending_user_shell_contexts
                    .retain(|context| context.attached_command_id.as_deref() != Some(command_id));
                snapshot.mailbox_prompt_contexts.remove(command_id);
            }
            (RelayCommand::RunUserShell { .. }, RelayCommandOutcome::UserShell { result }) => {
                snapshot.active_user_shells.remove(command_id);
                let accepted_ordinal = snapshot
                    .handled_commands
                    .get(command_id)
                    .ok_or_else(|| anyhow!("completed user shell is not in the ledger"))?
                    .accepted_ordinal;
                snapshot
                    .pending_user_shell_contexts
                    .push(PendingUserShellContext {
                        shell_command_id: command_id.to_owned(),
                        accepted_ordinal,
                        text: result.prompt_context(),
                        attached_command_id: None,
                    });
            }
            (RelayCommand::CancelUserShell { .. }, RelayCommandOutcome::UserShellCancelled) => {}
            (
                RelayCommand::RemoveQueuedPrompt { queued_command_id },
                RelayCommandOutcome::QueueChanged {
                    removed_command_ids,
                },
            ) => {
                let expected = snapshot
                    .queued_prompts
                    .iter()
                    .any(|queued| queued.command_id == queued_command_id)
                    .then_some(vec![queued_command_id]);
                if expected.as_deref() != Some(removed_command_ids.as_slice()) {
                    bail!("removed queue outcome does not match the durable queue");
                }
                terminalize_removed_prompts(snapshot, removed_command_ids, ordinal)?;
            }
            (
                RelayCommand::ClearQueuedPrompts,
                RelayCommandOutcome::QueueChanged {
                    removed_command_ids,
                },
            ) => {
                let expected: Vec<String> = snapshot
                    .queued_prompts
                    .iter()
                    .map(|queued| queued.command_id.to_owned())
                    .collect();
                if expected != *removed_command_ids {
                    bail!("cleared queue outcome does not match the durable queue");
                }
                terminalize_removed_prompts(snapshot, removed_command_ids, ordinal)?;
            }
            (RelayCommand::SetConfig { key, value }, RelayCommandOutcome::Configured) => {
                snapshot.config.insert(key.clone(), value.clone());
                crate::acp::AcceptedSessionConfig::record_completed(
                    &mut snapshot.config,
                    &key,
                    &value,
                    &snapshot.config_options,
                );
            }
            (RelayCommand::SetSessionMode { mode_id }, RelayCommandOutcome::SessionModeSet) => {
                snapshot.config.insert("mode".to_owned(), mode_id);
            }
            (RelayCommand::RestoreExecutionMode, RelayCommandOutcome::Configured) => {}
            (
                RelayCommand::SeedAssessmentContext { .. }
                | RelayCommand::DismissQuestion { .. }
                | RelayCommand::ClearNotifications { .. }
                | RelayCommand::NotificationsRead { .. }
                | RelayCommand::InstallPromptContext { .. },
                RelayCommandOutcome::NoticeRecorded,
            ) => {}
            (RelayCommand::GoalControl { .. }, RelayCommandOutcome::GoalControlled) => {}
            (RelayCommand::Cancel | RelayCommand::CancelTurn, RelayCommandOutcome::Cancelled) => {
                if let Some(target) = snapshot.cancelling_harness_turn.as_mut() {
                    target.applied = true;
                }
            }
            (RelayCommand::CancelTurnTarget { target }, RelayCommandOutcome::Cancelled) => {
                if let TurnInterruptTarget::Autonomous { start_ordinal } = target
                    && let Some(stop) = &mut snapshot.cancelling_harness_turn
                    && stop.first_ordinal == start_ordinal
                {
                    stop.applied = true;
                }
            }
            // A cancel acknowledgement does not end its originating
            // prompt, and must never retarget cancellation to a later one.
            (
                RelayCommand::CancelTurnFor { .. } | RelayCommand::ApplyQueuedFor { .. },
                RelayCommandOutcome::Cancelled,
            ) => {}
            (
                RelayCommand::ResolveSteering { steering_id },
                RelayCommandOutcome::NoticeRecorded,
            ) => {
                if let Some(steering) = snapshot.steering.as_mut() {
                    if steering.command_id != steering_id {
                        bail!("steering identity changed");
                    }
                    snapshot.apply_steering_decision(SteeringEvent::ResolveCompleted);
                }
            }
            (
                control @ (RelayCommand::Cancel | RelayCommand::Steer { .. }),
                RelayCommandOutcome::Steered { queued_command_id },
            ) => {
                if snapshot.steering.is_some() {
                    snapshot.apply_steering_decision(SteeringEvent::Applied {
                        command_id: command_id.to_owned(),
                    });
                }
                let queued = snapshot
                    .queued_prompts
                    .first()
                    .ok_or_else(|| anyhow!("steered prompt is no longer queued"))?;
                if queued.command_id != *queued_command_id {
                    bail!("steered prompt is not the queued prompt head");
                }
                let target = snapshot
                    .dispatches
                    .get_mut(queued_command_id)
                    .ok_or_else(|| anyhow!("steered unknown queued prompt"))?;
                if target.state != RelayDispatchState::Queued
                    || target.command.prompt_blocks().is_none()
                {
                    bail!("steered target is not a queued prompt");
                }
                let steered = target
                    .command
                    .prompt_blocks()
                    .expect("validated prompt")
                    .into_owned();
                let receiver = match &control {
                    RelayCommand::Steer {
                        active_prompt_id, ..
                    } => Some(active_prompt_id.clone()),
                    RelayCommand::Cancel => cancel_receiver,
                    _ => unreachable!(),
                };
                target.state = RelayDispatchState::Completed;
                if let Some(receiver) = receiver {
                    if snapshot.dispatches.contains_key(&receiver) {
                        snapshot
                            .steered_prompt_contexts
                            .entry(receiver)
                            .or_default()
                            .extend(steered);
                    } else if snapshot
                        .handled_commands
                        .get(&receiver)
                        .and_then(|handled| handled.outcome.as_ref())
                        .is_some_and(retains_prompt_input)
                    {
                        // The acknowledgement can follow the refused turn.
                        snapshot.quota_interrupted_input.extend(steered);
                    }
                }
                snapshot
                    .handled_commands
                    .get_mut(queued_command_id)
                    .ok_or_else(|| anyhow!("steered prompt is not in the ledger"))?
                    .terminal_ordinal = Some(ordinal);
                snapshot.queued_prompts.remove(0);
                if snapshot
                    .pending_prompt_context
                    .as_ref()
                    .and_then(|context| context.attached_command_id.as_deref())
                    == Some(queued_command_id)
                {
                    snapshot.pending_prompt_context = None;
                }
                snapshot.pending_user_shell_contexts.retain(|context| {
                    context.attached_command_id.as_deref() != Some(queued_command_id)
                });
                if matches!(control, RelayCommand::Cancel) {
                    snapshot.cancelling_prompt_id = None;
                }
            }
            (
                control @ (RelayCommand::Cancel | RelayCommand::Steer { .. }),
                RelayCommandOutcome::SteeringReturned { .. },
            ) => {
                if matches!(control, RelayCommand::Cancel) {
                    snapshot.cancelling_prompt_id = None;
                }
                // The turn it targeted had already ended, so nothing was
                // delivered and there is nothing for the user to decide:
                // the prompt runs next from the queue.
                if snapshot.steering.is_some() {
                    snapshot.apply_steering_decision(SteeringEvent::Returned {
                        command_id: command_id.to_owned(),
                    });
                }
            }
            (RelayCommand::Close { .. }, RelayCommandOutcome::Closed) => {
                snapshot.execution = RelayExecutionState::Closed;
                snapshot.active_prompt = None;
            }
            (
                RelayCommand::CompleteCheckpoint { barrier_command_id },
                RelayCommandOutcome::CheckpointCompleted,
            ) => {
                if snapshot.checkpoint_barrier.as_deref() != Some(&barrier_command_id) {
                    bail!("checkpoint completion does not match the active barrier");
                }
                let ready_through = snapshot
                    .checkpoint_ready_through
                    .ok_or_else(|| anyhow!("checkpoint barrier was not ready"))?;
                let ready_digest = snapshot
                    .checkpoint_ready_digest
                    .clone()
                    .ok_or_else(|| anyhow!("checkpoint barrier ready digest is missing"))?;
                snapshot.recovery_floor_ordinal = ready_through;
                snapshot.recovery_floor_digest = ready_digest;
                snapshot.checkpoint_barrier = None;
                snapshot.checkpoint_ready_through = None;
                snapshot.checkpoint_ready_digest = None;
                if let Some(barrier) = snapshot.dispatches.get_mut(&barrier_command_id) {
                    barrier.state = RelayDispatchState::Completed;
                }
                if let Some(barrier) = snapshot.handled_commands.get_mut(&barrier_command_id) {
                    barrier.terminal_ordinal = Some(ordinal);
                }
            }
            (
                RelayCommand::ReleaseCheckpoint { barrier_command_id },
                RelayCommandOutcome::CheckpointReleased,
            ) => {
                if snapshot.checkpoint_barrier.as_deref() != Some(&barrier_command_id) {
                    bail!("checkpoint release does not match the active barrier");
                }
                if snapshot.checkpoint_ready_through.is_none() {
                    bail!("checkpoint barrier was not ready");
                }
                // Dispatch resumes, but the recovery floor stays where the
                // last installed archive left it: nothing yet proves this
                // archive reached the controller's disk.
                snapshot.checkpoint_barrier = None;
                snapshot.checkpoint_ready_through = None;
                snapshot.checkpoint_ready_digest = None;
                if let Some(barrier) = snapshot.dispatches.get_mut(&barrier_command_id) {
                    barrier.state = RelayDispatchState::Completed;
                }
                if let Some(barrier) = snapshot.handled_commands.get_mut(&barrier_command_id) {
                    barrier.terminal_ordinal = Some(ordinal);
                }
            }
            (
                RelayCommand::AdvanceRecoveryFloor { through },
                RelayCommandOutcome::RecoveryFloorAdvanced,
            ) => {
                if through.ordinal < snapshot.recovery_floor_ordinal {
                    bail!("recovery floor cannot move back");
                }
                snapshot.recovery_floor_ordinal = through.ordinal;
                snapshot.recovery_floor_digest = through.digest;
            }
            (
                RelayCommand::ClearContext,
                RelayCommandOutcome::ContextCleared {
                    native_session_id,
                    memory,
                },
            ) => {
                snapshot.continuation.suppressed = true;
                snapshot.native_session_id = Some(native_session_id.clone());
                snapshot.native_session_opened_ordinal = Some(ordinal);
                snapshot.native_session_used = false;
                snapshot.record_native_use(NativeSessionUse::Unused);
                snapshot.native_continuity_lost = false;
                snapshot.replaced_unused_native_session_id = None;
                snapshot.pending_prompt_context = memory
                    .as_ref()
                    .filter(|text| !text.trim().is_empty())
                    .map(|text| PendingPromptContext {
                        text: text.clone(),
                        attached_command_id: None,
                    });
                snapshot.pending_user_shell_contexts.clear();
                let discarded_keys = snapshot
                    .pending_mailbox_events
                    .drain(..)
                    .chain(
                        snapshot
                            .mailbox_hook_lease
                            .take()
                            .into_iter()
                            .flat_map(|lease| lease.events),
                    )
                    .map(|event| event.key)
                    .collect::<Vec<_>>();
                retain_delivered_mailbox_event_keys(snapshot, discarded_keys, ordinal);
                snapshot.mailbox_prompt_contexts.clear();
                snapshot.frozen_prompt_contexts.clear();
                snapshot.quota_interrupted_input.clear();
                snapshot.quota_prompt_contexts.clear();
                snapshot.steered_prompt_contexts.clear();
                snapshot.cancel_steer_receivers.clear();
                snapshot.activity_turn_started_at_ms = None;
                snapshot.harness_turn = None;
                snapshot.capacity_retry = None;
                snapshot.native_agents.clear();
                snapshot.goal = crate::goal::GoalState {
                    capability: snapshot.goal.capability.clone(),
                    known: true,
                    ..Default::default()
                };
                snapshot.execution = RelayExecutionState::Idle;
            }
            (
                RelayCommand::RecordLocalHandback { handback },
                RelayCommandOutcome::NoticeRecorded,
            ) => {
                settle_handback_quota(snapshot, &handback);
            }
            (
                RelayCommand::RecordLocalHandback { handback },
                RelayCommandOutcome::QueueChanged {
                    removed_command_ids,
                },
            ) => {
                terminalize_removed_prompts(snapshot, removed_command_ids, ordinal)?;
                settle_handback_quota(snapshot, &handback);
            }
            (
                RelayCommand::SetReviewOpen { .. }
                | RelayCommand::RecordLocalFinish { .. }
                | RelayCommand::RecordNotice { .. }
                | RelayCommand::SetQuotaRecovery { .. }
                | RelayCommand::SetSubagentWait { .. },
                RelayCommandOutcome::NoticeRecorded,
            ) => {}
            (RelayCommand::DeliverMailboxEvent { .. }, RelayCommandOutcome::NoticeRecorded) => {}
            (RelayCommand::BeginCheckpoint { .. }, _) => {
                bail!("checkpoint barriers complete through checkpoint-ready")
            }
            (command, outcome) => {
                bail!(
                    "relay command {:?} has incompatible completion outcome {outcome:?}",
                    command.kind()
                )
            }
        }

        self.finalize_steering_and_cancelling();
        match outcome {
            RelayCommandOutcome::Steered { queued_command_id } => {
                self.apply_delivered_command_context(queued_command_id, false)
            }
            RelayCommandOutcome::Prompt {
                stop_reason,
                diagnostic,
                ..
            } => self.apply_prompt_completion_assessment(
                command_id,
                stop_reason,
                diagnostic.as_ref(),
                ordinal,
                recorded_at_ms,
            ),
            RelayCommandOutcome::ContextCleared { .. } => {
                self.apply_context_cleared_assessment(ordinal)
            }
            _ => {}
        }
        self.compact_terminal_commands()?;
        if matches!(
            outcome,
            RelayCommandOutcome::Prompt { .. } | RelayCommandOutcome::Steered { .. }
        ) {
            self.native_session_used = true;
            self.record_native_use(NativeSessionUse::Used);
        }
        Ok(())
    }
}

impl RelaySnapshot {
    pub fn apply_command_rejected(
        &mut self,
        command_id: &str,
        command: RelayCommandKind,
        message: &str,
        ordinal: u64,
    ) -> Result<()> {
        self.apply_command_terminated(
            command_id,
            command,
            message,
            RelayDispatchState::Rejected,
            None,
            None,
            ordinal,
            0,
        )
    }
    #[allow(
        clippy::too_many_arguments,
        reason = "The transition carries the journal fields and timing"
    )]
    pub fn apply_command_interrupted(
        &mut self,
        command_id: &str,
        command: RelayCommandKind,
        message: &str,
        reason: Option<crate::event_outcome::OutcomeReason>,
        continuation_id: Option<&str>,
        ordinal: u64,
        recorded_at_ms: i64,
    ) -> Result<()> {
        self.apply_command_terminated(
            command_id,
            command,
            message,
            RelayDispatchState::Interrupted,
            reason,
            continuation_id,
            ordinal,
            recorded_at_ms,
        )
    }
    #[allow(
        clippy::too_many_arguments,
        reason = "The transition carries the journal fields and timing"
    )]
    fn apply_command_terminated(
        &mut self,
        command_id: &str,
        observed_command: RelayCommandKind,
        message: &str,
        state: RelayDispatchState,
        reason: Option<crate::event_outcome::OutcomeReason>,
        continuation_id: Option<&str>,
        ordinal: u64,
        recorded_at_ms: i64,
    ) -> Result<()> {
        let snapshot = &mut *self;

        if snapshot
            .retry_assessment
            .as_ref()
            .is_some_and(|pending| pending.command_id == command_id)
        {
            snapshot.retry_assessment = None;
        }
        let dispatch = snapshot
            .dispatches
            .get(command_id)
            .ok_or_else(|| anyhow!("terminated unknown relay command {command_id}"))?;
        let command = dispatch.command.clone();
        // A prompt in flight when the worker restarted may have reached
        // the harness before its use was recorded. The interruption itself
        // records that evidence, so no separate snapshot write can be lost
        // to a crash or grow a full snapshot before this event shrinks it.
        let may_have_reached_agent = state == RelayDispatchState::Interrupted
            && reason == Some(crate::event_outcome::OutcomeReason::WorkerRestarted)
            && dispatch.prompt_may_have_reached_agent();
        if command.kind() != observed_command {
            bail!("terminated command {command_id} has the wrong command identity");
        }
        if snapshot.steering.is_some() {
            snapshot.apply_steering_decision(if state == RelayDispatchState::Rejected {
                SteeringEvent::Failed {
                    command_id: command_id.to_owned(),
                    message: message.to_owned(),
                }
            } else {
                SteeringEvent::Interrupted {
                    command_id: command_id.to_owned(),
                    message: message.to_owned(),
                }
            });
        }
        if let RelayCommand::CancelTurnFor { active_prompt_id }
        | RelayCommand::ApplyQueuedFor {
            active_prompt_id, ..
        } = &command
            && snapshot.cancelling_prompt_id.as_ref() == Some(active_prompt_id)
        {
            snapshot.cancelling_prompt_id = None;
        }
        if let RelayCommand::CancelTurnTarget { target } = &command {
            match target {
                TurnInterruptTarget::ActivePrompt { command_id }
                | TurnInterruptTarget::QueuedRestart { command_id }
                | TurnInterruptTarget::CapacityRetry { command_id } => {
                    if snapshot.cancelling_prompt_id.as_deref() == Some(command_id) {
                        snapshot.cancelling_prompt_id = None;
                    }
                }
                TurnInterruptTarget::GoalResume { .. }
                | TurnInterruptTarget::QuotaRecovery { .. } => {}
                TurnInterruptTarget::Autonomous { start_ordinal } => {
                    if snapshot
                        .cancelling_harness_turn
                        .is_some_and(|stop| stop.first_ordinal == *start_ordinal && !stop.applied)
                    {
                        snapshot.cancelling_harness_turn = None;
                    }
                }
            }
        }
        if matches!(command, RelayCommand::Cancel | RelayCommand::CancelTurn) {
            snapshot.cancelling_prompt_id = None;
            // A refused stop leaves the turn running. Admission refuses a
            // second stop while one is pending, so an acknowledged stop
            // is the only one this can meet.
            if snapshot
                .cancelling_harness_turn
                .is_some_and(|target| !target.applied)
            {
                snapshot.cancelling_harness_turn = None;
            }
        }
        snapshot
            .dispatches
            .get_mut(command_id)
            .expect("dispatch disappeared")
            .state = state;
        if may_have_reached_agent {
            snapshot.native_session_used = true;
            snapshot.record_native_use(NativeSessionUse::Used);
        }
        snapshot
            .handled_commands
            .get_mut(command_id)
            .ok_or_else(|| anyhow!("terminated command {command_id} is not in the ledger"))?
            .terminal_ordinal = Some(ordinal);
        snapshot
            .handled_commands
            .get_mut(command_id)
            .expect("terminated command ledger was just checked")
            .failure = Some(message.to_owned());
        snapshot
            .queued_prompts
            .retain(|queued| queued.command_id != command_id);
        snapshot.cancel_steer_receivers.remove(command_id);
        let mailbox_context = snapshot.mailbox_prompt_contexts.remove(command_id);
        let quota_context = snapshot.quota_prompt_contexts.remove(command_id);
        let steered_context = snapshot.steered_prompt_contexts.remove(command_id);
        let frozen_context = snapshot.frozen_prompt_contexts.remove(command_id);
        snapshot.active_user_shells.remove(command_id);
        if let RelayCommand::RunUserShell { command } = &command {
            let accepted_ordinal = snapshot
                .handled_commands
                .get(command_id)
                .expect("terminated shell command disappeared from the ledger")
                .accepted_ordinal;
            let result = UserShellResult {
                command: command.clone(),
                stdout: String::new(),
                stderr: String::new(),
                stdout_truncated: false,
                stderr_truncated: false,
                exit_code: None,
                signal: None,
                duration_ms: 0,
                status: if state == RelayDispatchState::Rejected {
                    UserShellStatus::Failed
                } else {
                    UserShellStatus::Interrupted
                },
                error: Some(message.to_owned()),
            };
            snapshot
                .pending_user_shell_contexts
                .push(PendingUserShellContext {
                    shell_command_id: command_id.to_owned(),
                    accepted_ordinal,
                    text: result.prompt_context(),
                    attached_command_id: None,
                });
        }
        if snapshot
            .active_prompt
            .as_ref()
            .map(|active| active.command_id.as_str())
            == Some(command_id)
        {
            snapshot.active_prompt = None;
            if !snapshot.goal.running() {
                snapshot.harness_turn = None;
                snapshot.execution = RelayExecutionState::Idle;
            }
        }
        if snapshot
            .pending_prompt_context
            .as_ref()
            .and_then(|context| context.attached_command_id.as_deref())
            == Some(command_id)
        {
            snapshot
                .pending_prompt_context
                .as_mut()
                .expect("pending prompt context disappeared")
                .attached_command_id = None;
        }
        for context in &mut snapshot.pending_user_shell_contexts {
            if context.attached_command_id.as_deref() == Some(command_id) {
                context.attached_command_id = None;
            }
        }
        if matches!(command, RelayCommand::BeginCheckpoint { .. })
            && snapshot.checkpoint_barrier.as_deref() == Some(command_id)
        {
            snapshot.checkpoint_barrier = None;
            snapshot.checkpoint_ready_through = None;
            snapshot.checkpoint_ready_digest = None;
        }
        if matches!(command, RelayCommand::ClearContext) {
            snapshot.activity_turn_started_at_ms = None;
            snapshot.execution = RelayExecutionState::Idle;
        }
        if matches!(command, RelayCommand::Close { .. })
            && snapshot.execution == RelayExecutionState::Closing
        {
            snapshot.execution = RelayExecutionState::Idle;
        }
        if let Some(recovery_id) = continuation_id {
            if reason != Some(crate::event_outcome::OutcomeReason::WorkerRestarted)
                || observed_command != RelayCommandKind::Prompt
                || recovery_id != snapshot.restart_continuation_id(command_id)
                || snapshot.handled_commands.contains_key(recovery_id)
            {
                bail!("invalid interrupted prompt recovery {recovery_id}");
            }
            let accepted_ordinal = snapshot.handled_commands[command_id].accepted_ordinal;
            // Release the old dispatch before installing its replacement.
            // No journal prefix or snapshot can contain two accepted turns.
            snapshot.compact_terminal_commands()?;
            if command.prompt_blocks().is_none() {
                bail!("recovery command is not a prompt");
            }
            snapshot.handled_commands.insert(
                recovery_id.to_owned(),
                HandledRelayCommand {
                    terminal_identity: None,
                    accepted_ordinal,
                    terminal_ordinal: None,
                    outcome: None,
                    failure: None,
                },
            );
            snapshot.dispatches.insert(
                recovery_id.to_owned(),
                RelayDispatchRecord {
                    command,
                    state: RelayDispatchState::Queued,
                },
            );
            snapshot.queued_prompts.insert(
                0,
                QueuedRelayPrompt {
                    command_id: recovery_id.to_owned(),
                    created_at_ms: recorded_at_ms,
                },
            );
            if let Some(context) = mailbox_context {
                snapshot
                    .mailbox_prompt_contexts
                    .insert(recovery_id.to_owned(), context);
            }
            if let Some(context) = frozen_context {
                snapshot
                    .frozen_prompt_contexts
                    .insert(recovery_id.to_owned(), context);
            }
            if let Some(context) = quota_context {
                snapshot
                    .quota_prompt_contexts
                    .insert(recovery_id.to_owned(), context);
            }
            if let Some(context) = steered_context {
                snapshot
                    .steered_prompt_contexts
                    .insert(recovery_id.to_owned(), context);
            }
            // This is the same accepted turn, not a fresh mailbox claim.
            // Keep its acceptance and the actual latest input unchanged:
            // input already queued after this turn still supersedes it.
            // A stale retry intent must not also resume it.
            snapshot.capacity_retry = None;
            snapshot.retry_assessment = None;
            snapshot.continuation.quota_recovery = None;
        } else {
            let mut retained = quota_context.unwrap_or_default();
            retained.extend(steered_context.unwrap_or_default());
            retained.append(&mut snapshot.quota_interrupted_input);
            snapshot.quota_interrupted_input = retained;
            if let Some(context) = frozen_context {
                prepend_pending_prompt_context(&mut snapshot.pending_prompt_context, context);
            }
        }

        self.finalize_steering_and_cancelling();
        self.compact_terminal_commands()?;
        Ok(())
    }
}
