use super::*;
use mj_core::storage::{
    MaterializedMailboxDeliveryEvent as Delivery, ProjectedMailboxPath as Path,
};

fn accept_mailbox_event(
    mutation: &mut MaterializedSessionMutation,
    event: &mj_core::mailbox::MailboxEvent,
    ordinal: u64,
) {
    use mj_core::mailbox::{MailboxEventBody, Sender};
    let sender_session_id = match &event.body {
        MailboxEventBody::SessionMessage {
            from: Sender::Session { id, .. },
            ..
        } => Some(id.clone()),
        _ => None,
    };
    mutation.mailbox_deliveries.push(Delivery::Accepted {
        event_key: event.key.clone(),
        sender_session_id,
        from_parent: event.is_parent_message(),
        ordinal,
    });
}

/// Queue presentation shared by ordinary replay, current-state recovery and
/// archive restore. A mailbox wake keeps no payload here: its messages are
/// rows of their own, the rendered prompt can exceed a transcript turn's
/// budgets, and the worker's queue holds it. The command ID decides, because
/// a restored or replayed wake is a plain prompt under its wake ID.
pub fn queued_command_content(command_id: &str, command: &RelayCommand) -> Result<Vec<Value>> {
    if mj_core::continuation::carries_mailbox_wake(command_id) {
        return Ok(Vec::new());
    }
    if let RelayCommand::SetConfig { key, value } = command {
        return Ok(vec![serde_json::to_value(ContentBlock::Text(
            TextContent::new(config_command_text(key, value)),
        ))?]);
    }
    let prompt = command
        .prompt_blocks()
        .context("command is not a queued prompt")?;
    prompt
        .iter()
        .map(serde_json::to_value)
        .collect::<serde_json::Result<Vec<_>>>()
        .map_err(Into::into)
}

fn project_steered_prompt(
    current: &MaterializedSession,
    index: &ProjectionIndex,
    event: &RelayEvent,
    queue: &mut Vec<MaterializedQueuedPrompt>,
    queued_prompt_id: &str,
    mutation: &mut MaterializedSessionMutation,
) -> Result<()> {
    let Some(queue_index) = queue
        .iter()
        .position(|queued| queued.command_id == queued_prompt_id)
    else {
        bail!("steered prompt is missing from the materialized queue");
    };
    let entry = queue.remove(queue_index);
    if !entry.kind.is_prompt() {
        bail!("steered queue entry is not a prompt");
    }
    // The running turn becomes the steered prompt's turn, while the original
    // harness turn remains the one whose completion closes it.
    mutation.active_turn = Some(Some(MaterializedTurn {
        command_id: queued_prompt_id.to_owned(),
        accepted_ordinal: entry.accepted_ordinal,
        turn_start_position: event.ordinal,
        started_at_ms: event.recorded_at_ms,
        steered_into: current.active_turn.as_ref().map(|turn| {
            turn.steered_into
                .clone()
                .unwrap_or_else(|| turn.command_id.clone())
        }),
    }));
    close_streams(index, mutation, event.recorded_at_ms);
    upsert(
        mutation,
        TranscriptItem {
            stable_id: format!("user:{queued_prompt_id}"),
            position: event.ordinal,
            latest_content_event_ordinal: None,
            created_at_ms: event.recorded_at_ms,
            last_changed_at_ms: event.recorded_at_ms,
            body: TranscriptBody::User {
                content: entry.content,
            },
        },
    );
    Ok(())
}

pub(super) fn project_observation(
    current: &MaterializedSession,
    index: &ProjectionIndex,
    event: &RelayEvent,
    mutation: &mut MaterializedSessionMutation,
) -> Result<()> {
    match &event.observation {
        RelayObservation::SteeringUnconfirmed { .. } => {}
        RelayObservation::NativeAgent { .. } => {
            mutation.native_agent = Some(event.clone());
        }
        RelayObservation::AgentInitialized { .. } => {}
        RelayObservation::SessionOpened { resumed, .. } => {
            if !resumed {
                push_system(mutation, event, "harness session started");
            }
        }
        RelayObservation::SessionConfigured { config_options } => {
            let mut configuration = current.configuration.clone();
            configuration.values = configuration_values(config_options)?;
            configuration
                .values
                .remove(crate::handoff::HANDOFF_STATE_KEY);
            if let Some(state) = current
                .configuration
                .values
                .get(crate::handoff::HANDOFF_STATE_KEY)
            {
                configuration
                    .values
                    .insert(crate::handoff::HANDOFF_STATE_KEY.into(), state.clone());
            }
            mutation.configuration = Some(configuration);
        }
        RelayObservation::SessionModesConfigured { .. } => {}
        RelayObservation::SessionUpdate { update } => {
            project_session_update(current, index, event, update, mutation)?;
            if let Some(configuration) = mutation.configuration.as_mut() {
                configuration
                    .values
                    .remove(crate::handoff::HANDOFF_STATE_KEY);
                if let Some(state) = current
                    .configuration
                    .values
                    .get(crate::handoff::HANDOFF_STATE_KEY)
                {
                    configuration
                        .values
                        .insert(crate::handoff::HANDOFF_STATE_KEY.into(), state.clone());
                }
            }
        }
        RelayObservation::GuardianReviewed { .. } => {}
        RelayObservation::PermissionAutoApproved {
            option_id,
            option_name,
        } => push_system(
            mutation,
            event,
            format!("permission auto-approved: {option_name} ({option_id})"),
        ),
        RelayObservation::ElicitationRequested { request } => {
            let mut pending = current.pending_elicitations.clone();
            pending.retain(|existing| existing.id != request.id);
            pending.push(request.clone());
            mutation.pending_elicitations = Some(pending);
            // A plan decision also becomes a durable transcript item at the
            // point the harness proposed it, so the proposal renders inline
            // after the conversation that produced it and outlives both the
            // decision dialog and the session's process.
            if let Some(plan) = mj_core::acp::plan_review_proposal(request) {
                close_streams(index, mutation, event.recorded_at_ms);
                upsert(
                    mutation,
                    TranscriptItem {
                        stable_id: plan_proposal_item_id(event.ordinal),
                        position: event.ordinal,
                        latest_content_event_ordinal: None,
                        created_at_ms: event.recorded_at_ms,
                        last_changed_at_ms: event.recorded_at_ms,
                        body: TranscriptBody::PlanProposal {
                            proposal_id: request.id.clone(),
                            plan: plan.to_owned(),
                        },
                    },
                );
            }
        }
        RelayObservation::ElicitationResolved {
            elicitation_id,
            reply,
            action,
            ..
        } => {
            if action == mj_core::elicitation::OPERATOR_AWAY_ACTION {
                if let Some(request) = current
                    .pending_elicitations
                    .iter()
                    .find(|request| request.id == *elicitation_id)
                {
                    push_system(
                        mutation,
                        event,
                        format!(
                            "Not shown because you were away: {}",
                            mj_core::state::normalize_session_title(&request.message)
                                .unwrap_or_default()
                        ),
                    );
                }
            } else if let Some(reply) = reply {
                close_streams(index, mutation, event.recorded_at_ms);
                upsert(
                    mutation,
                    TranscriptItem {
                        stable_id: format!(
                            "{}{}",
                            mj_core::transcript::ELICITATION_REPLY_ITEM_PREFIX,
                            event.ordinal
                        ),
                        position: event.ordinal,
                        latest_content_event_ordinal: None,
                        created_at_ms: event.recorded_at_ms,
                        last_changed_at_ms: event.recorded_at_ms,
                        body: TranscriptBody::User {
                            content: vec![serde_json::to_value(ContentBlock::Text(
                                TextContent::new(reply.clone()),
                            ))?],
                        },
                    },
                );
            }
            let mut pending = current.pending_elicitations.clone();
            pending.retain(|request| request.id != *elicitation_id);
            mutation.pending_elicitations = Some(pending);
        }
        RelayObservation::ElicitationsCleared => {
            mutation.pending_elicitations = Some(Vec::new());
        }
        RelayObservation::CommandQueued {
            command_id,
            command,
            created_at_ms,
            ..
        } => match command {
            RelayCommand::InstallPromptContext { text } => {
                if let Some(state) = crate::handoff::parse_handoff(text) {
                    let mut configuration = current.configuration.clone();
                    configuration.values.insert(
                        crate::handoff::HANDOFF_STATE_KEY.into(),
                        serde_json::to_value(state)?,
                    );
                    mutation.configuration = Some(configuration);
                }
            }
            RelayCommand::ClearContext => {
                mutation.execution = Some(MaterializedExecutionState::Running {
                    started_at_ms: *created_at_ms,
                });
                // Keyed by command id, not by ordinal: the command's completion
                // reads this row's position as the acceptance ordinal that
                // answers a caller waiting on it.
                upsert(
                    mutation,
                    TranscriptItem {
                        stable_id: clear_context_queued_item_id(command_id),
                        position: event.ordinal,
                        latest_content_event_ordinal: None,
                        created_at_ms: *created_at_ms,
                        last_changed_at_ms: *created_at_ms,
                        body: TranscriptBody::System {
                            text: "Clearing context…".into(),
                        },
                    },
                );
            }
            // Every command that carries a prompt starts a user turn, so the
            // transcript shows what the harness was told. Mjolnir's own
            // prompts (a handback reminder, a quota resume) included.
            command if command.prompt_blocks().is_some() => {
                if let RelayCommand::ContinueAuthorizedWork { attempt, .. } = command {
                    push_system(
                        mutation,
                        event,
                        format!("Continuing requested work automatically · {attempt} of 3"),
                    );
                }
                if let RelayCommand::MailboxWake { events } = command {
                    for mailbox_event in events {
                        accept_mailbox_event(mutation, mailbox_event, event.ordinal);
                    }
                    mutation
                        .mailbox_deliveries
                        .push(Delivery::ClaimedByCommand {
                            event_keys: events.iter().map(|e| e.key.clone()).collect(),
                            carrier_command_id: mj_core::continuation::carried_command(command_id)
                                .to_owned(),
                            path: Path::Wake,
                            ordinal: event.ordinal,
                        });
                    delivered_messages(index, event, events, mutation);
                    delivered_external_events(index, event, events, mutation);
                }
                let content = queued_command_content(command_id, command)?;
                if current.session_title.is_none()
                    && !mj_core::continuation::carries_mailbox_wake(command_id)
                {
                    let prompt_text = crate::transcript::materialized_content_text(&content);
                    if let Some(title) = current
                        .resolved_title()
                        .or_else(|| provisional_session_title(&prompt_text))
                    {
                        mutation.session_title = Some(Some(title));
                    }
                }
                let mut queue = current.queued_prompts.clone();
                queue.retain(|queued| queued.command_id != *command_id);
                queue.push(MaterializedQueuedPrompt {
                    command_id: command_id.clone(),
                    kind: QueuedCommandKind::Prompt,
                    content,
                    queued_at_ms: *created_at_ms,
                    accepted_ordinal: Some(event.ordinal),
                });
                mutation.queued_prompts = Some(queue);
            }
            // A configuration change waits in the same queue as prompts and is
            // displayed as the composer text that produced it.
            RelayCommand::SetConfig { key, value } => {
                let mut queue = current.queued_prompts.clone();
                queue.retain(|queued| queued.command_id != *command_id);
                queue.push(MaterializedQueuedPrompt {
                    command_id: command_id.clone(),
                    kind: QueuedCommandKind::SetConfig {
                        key: key.clone(),
                        value: value.clone(),
                    },
                    content: queued_command_content(command_id, command)?,
                    queued_at_ms: *created_at_ms,
                    accepted_ordinal: Some(event.ordinal),
                });
                mutation.queued_prompts = Some(queue);
            }
            RelayCommand::RunUserShell { command } => upsert(
                mutation,
                TranscriptItem {
                    stable_id: user_shell_item_id(command_id),
                    position: event.ordinal,
                    latest_content_event_ordinal: None,
                    created_at_ms: *created_at_ms,
                    last_changed_at_ms: *created_at_ms,
                    body: TranscriptBody::System {
                        text: user_shell_text(command, "queued", "", "", false, false),
                    },
                },
            ),
            // A queued event is not yet something the agent has seen. It
            // appears in the transcript when a wake, prompt, or tool hook
            // delivers it, next to the work it caused.
            RelayCommand::DeliverMailboxEvent {
                event: mailbox_event,
            } => accept_mailbox_event(mutation, mailbox_event, event.ordinal),
            RelayCommand::RemoveQueuedPrompt { .. } | RelayCommand::ClearQueuedPrompts => {}
            RelayCommand::Close { .. } => {
                close_streams(index, mutation, event.recorded_at_ms);
                mutation.execution = Some(MaterializedExecutionState::Closing);
            }
            _ => {}
        },
        RelayObservation::CommandStarted {
            command_id,
            started_at_ms,
        } => {
            if let Some(queue_index) = current
                .queued_prompts
                .iter()
                .position(|queued| queued.command_id == *command_id)
            {
                let mut queue = current.queued_prompts.clone();
                let mut entry = queue.remove(queue_index);
                let slash = entry
                    .content
                    .first()
                    .and_then(|block| block.get("text"))
                    .and_then(Value::as_str)
                    .is_some_and(|text| {
                        mj_core::acp::prompt_is_slash_command(&[ContentBlock::from(
                            text.to_owned(),
                        )])
                    });
                if mj_core::continuation::is_restart_continuation(command_id) && !slash {
                    entry.content = vec![serde_json::to_value(ContentBlock::from(
                        mj_core::continuation::RESTART_RECOVERY_NOTE.to_owned(),
                    ))?];
                }
                let entry_accepted_ordinal = entry.accepted_ordinal;
                mutation.queued_prompts = Some(queue);
                // A configuration change applies between turns: it never
                // becomes a transcript turn and never starts the turn clock.
                if entry.kind.is_prompt() {
                    close_streams(index, mutation, event.recorded_at_ms);
                    upsert(
                        mutation,
                        TranscriptItem {
                            stable_id: if entry.content.is_empty() {
                                format!(
                                    "{}{command_id}",
                                    crate::transcript::HARNESS_TURN_ITEM_PREFIX
                                )
                            } else {
                                format!("user:{command_id}")
                            },
                            position: event.ordinal,
                            latest_content_event_ordinal: None,
                            created_at_ms: *started_at_ms,
                            last_changed_at_ms: *started_at_ms,
                            body: if entry.content.is_empty() {
                                TranscriptBody::System {
                                    text: crate::transcript::HARNESS_TURN_TEXT.to_owned(),
                                }
                            } else {
                                TranscriptBody::User {
                                    content: entry.content,
                                }
                            },
                        },
                    );
                    mutation.execution = Some(MaterializedExecutionState::Running {
                        started_at_ms: *started_at_ms,
                    });
                    mutation.active_turn = Some(Some(MaterializedTurn {
                        command_id: command_id.clone(),
                        accepted_ordinal: entry_accepted_ordinal,
                        turn_start_position: event.ordinal,
                        started_at_ms: *started_at_ms,
                        steered_into: None,
                    }));
                }
            }
            if let Some(existing) = index.get(&user_shell_item_id(command_id)) {
                let mut item = TranscriptItem::clone(existing);
                if let TranscriptBody::System { text } = &mut item.body {
                    *text = text.replacen("Shell · queued", "Shell · running", 1);
                }
                item.last_changed_at_ms = item.last_changed_at_ms.max(*started_at_ms);
                upsert(mutation, item);
            }
        }
        RelayObservation::CommandCompleted {
            command_id,
            outcome,
            ..
        } => {
            let mut queue = current.queued_prompts.clone();
            queue.retain(|queued| queued.command_id != *command_id);
            match outcome {
                mj_core::relay::RelayCommandOutcome::ContextCleared { .. } => {
                    let start = index.running_turn_start(current)
                        .unwrap_or_else(|| index.adopted_autonomous_start(current, event.ordinal));
                    settle_foreground_tools(index, mutation, Some(start), event);
                    mutation.clear_turn_outcome = true;
                    mutation.clear_mailbox = true;
                    close_streams(index, mutation, event.recorded_at_ms);
                    mutation.execution = Some(MaterializedExecutionState::Idle);
                    mutation.active_turn = Some(None);
                    mutation.pending_elicitations = Some(Vec::new());
                    let mut configuration = current.configuration.clone();
                    let goal = configuration.goal.take().unwrap_or_default();
                    configuration.goal = Some(Box::new(mj_core::goal::GoalState {
                        capability: goal.capability,
                        known: true,
                        ..Default::default()
                    }));
                    mutation.configuration = Some(configuration);
                    upsert(
                        mutation,
                        TranscriptItem {
                            stable_id: format!(
                                "{}{command_id}",
                                mj_core::archive::CONTEXT_BOUNDARY_PREFIX
                            ),
                            position: event.ordinal,
                            latest_content_event_ordinal: None,
                            created_at_ms: event.recorded_at_ms,
                            last_changed_at_ms: event.recorded_at_ms,
                            body: TranscriptBody::System {
                                text: "Context cleared — a new conversation starts here.".into(),
                            },
                        },
                    );
                }
                mj_core::relay::RelayCommandOutcome::Prompt {
                    stop_reason,
                    usage,
                    diagnostic,
                    work_facts,
                } => {
                    let native_running =
                        current.configuration.goal.as_deref().is_some_and(mj_core::goal::GoalState::running);
                    if !native_running {
                        let start = current.active_turn.as_ref()
                            .filter(|turn| turn.belongs_to(command_id))
                            .map(|turn| index.prompt_start(turn));
                        settle_foreground_tools(index, mutation, start, event);
                        close_streams(index, mutation, event.recorded_at_ms);
                        mutation.execution = Some(MaterializedExecutionState::Idle);
                    }
                    // A cancelled turn's reply stops mid-sentence; mark where
                    // it ended so it does not read as a finished reply.
                    if mj_core::state::classify_prompt_completion(stop_reason)
                        == mj_core::state::PromptCompletion::Cancelled
                    {
                        push_system_with_id(
                            mutation,
                            event,
                            format!(
                                "{}{command_id}",
                                mj_core::transcript::TURN_INTERRUPTED_ITEM_PREFIX
                            ),
                            mj_core::transcript::TURN_INTERRUPTED_TEXT,
                        );
                    }
                    let active = current
                        .active_turn
                        .as_ref()
                        .filter(|turn| turn.belongs_to(command_id));
                    mutation.last_turn_outcome = Some(MaterializedTurnOutcome {
                        answered_through: None,
                        diagnostic: diagnostic.clone(),
                        usage: usage.clone(),
                        command_id: command_id.clone(),
                        accepted_ordinal: active.and_then(|turn| turn.accepted_ordinal),
                        turn_start_position: active.map(|turn| turn.turn_start_position),
                        completed_ordinal: event.ordinal,
                        completed_at_ms: event.recorded_at_ms,
                        outcome: TurnOutcomeKind::Completed {
                            stop_reason: stop_reason.clone(),
                        },
                        work_facts: work_facts.as_deref().cloned(),
                    });
                    mutation.active_turn = Some(None);
                }
                mj_core::relay::RelayCommandOutcome::UserShell { result } => {
                    if let Some(existing) = index.get(&user_shell_item_id(command_id)) {
                        let mut item = TranscriptItem::clone(existing);
                        item.body = TranscriptBody::System {
                            text: user_shell_result_text(result),
                        };
                        item.last_changed_at_ms = item.last_changed_at_ms.max(event.recorded_at_ms);
                        upsert(mutation, item);
                    }
                }
                mj_core::relay::RelayCommandOutcome::Closed => {
                    settle_foreground_tools(index, mutation, index.running_turn_start(current), event);
                    close_streams(index, mutation, event.recorded_at_ms);
                    mutation.execution = Some(MaterializedExecutionState::Closed);
                }
                mj_core::relay::RelayCommandOutcome::QueueChanged {
                    removed_command_ids,
                } => queue.retain(|queued| {
                    !removed_command_ids
                        .iter()
                        .any(|command_id| command_id == &queued.command_id)
                }),
                mj_core::relay::RelayCommandOutcome::Steered { queued_command_id } => {
                    project_steered_prompt(
                        current,
                        index,
                        event,
                        &mut queue,
                        queued_command_id,
                        mutation,
                    )?;
                }
                mj_core::relay::RelayCommandOutcome::Configured => {
                    mutation.config_results.push((command_id.clone(), None));
                }
                mj_core::relay::RelayCommandOutcome::Cancelled => {}
                mj_core::relay::RelayCommandOutcome::GoalControlled
                | mj_core::relay::RelayCommandOutcome::SessionModeSet
                | mj_core::relay::RelayCommandOutcome::CheckpointCompleted
                | mj_core::relay::RelayCommandOutcome::CheckpointReleased
                | mj_core::relay::RelayCommandOutcome::RecoveryFloorAdvanced
                | mj_core::relay::RelayCommandOutcome::NoticeRecorded
                | mj_core::relay::RelayCommandOutcome::UserShellCancelled
                // The returned prompt keeps its queue entry.
                | mj_core::relay::RelayCommandOutcome::SteeringReturned { .. } => {}
            }
            if queue != current.queued_prompts {
                mutation.queued_prompts = Some(queue);
            }
        }
        RelayObservation::CommandRejected {
            command_id,
            command,
            message,
            reason,
        }
        | RelayObservation::CommandInterrupted {
            command_id,
            command,
            message,
            reason,
            ..
        } => {
            if *command == RelayCommandKind::ClearContext {
                mutation.execution = Some(MaterializedExecutionState::Idle);
            }
            if matches!(
                command,
                RelayCommandKind::SetConfig | RelayCommandKind::RestoreExecutionMode
            ) {
                mutation
                    .config_results
                    .push((command_id.clone(), Some(message.clone())));
            }
            let active = current
                .active_turn
                .as_ref()
                .filter(|turn| turn.belongs_to(command_id));
            let prompt_was_started =
                active.is_some() || index.get(&format!("user:{command_id}")).is_some();
            let queued_entry = current
                .queued_prompts
                .iter()
                .find(|queued| queued.command_id == *command_id)
                .cloned();
            let mut queue = current.queued_prompts.clone();
            queue.retain(|queued| queued.command_id != *command_id);
            let accepted_ordinal = active.and_then(|turn| turn.accepted_ordinal).or_else(|| {
                queued_entry
                    .as_ref()
                    .and_then(|entry| entry.accepted_ordinal)
            });
            if let RelayObservation::CommandInterrupted {
                continuation_id: Some(recovery_id),
                ..
            } = &event.observation
            {
                // Mailbox turns already have their own message rows. Reusing
                // their payload must not publish or acknowledge those again.
                let mut content = index
                    .get(&format!("user:{command_id}"))
                    .and_then(|item| match &item.body {
                        TranscriptBody::User { content } => Some(content.clone()),
                        _ => None,
                    })
                    .or_else(|| queued_entry.as_ref().map(|queued| queued.content.clone()))
                    .unwrap_or_default();
                if mj_core::continuation::is_restart_continuation(command_id)
                    && content
                        .first()
                        .and_then(|block| block.get("text"))
                        .and_then(Value::as_str)
                        == Some(mj_core::continuation::RESTART_RECOVERY_NOTE)
                {
                    content.remove(0);
                }
                queue.insert(
                    0,
                    MaterializedQueuedPrompt {
                        command_id: recovery_id.clone(),
                        kind: QueuedCommandKind::Prompt,
                        content,
                        queued_at_ms: event.recorded_at_ms,
                        accepted_ordinal: accepted_ordinal.or(Some(event.ordinal)),
                    },
                );
            }
            if queue != current.queued_prompts {
                mutation.queued_prompts = Some(queue);
            }
            // WorkerRestarted proves the bridge stopped; its last native
            // execution update cannot keep this interrupted prompt running.
            let bridge_stopped = matches!(
                event.observation,
                RelayObservation::CommandInterrupted {
                    reason: Some(mj_core::event_outcome::OutcomeReason::WorkerRestarted),
                    ..
                }
            );
            let start = active.map(|turn| index.prompt_start(turn));
            settle_foreground_tools(index, mutation, start, event);
            if (active.is_some() || (current.active_turn.is_none() && prompt_was_started))
                && (bridge_stopped
                    || !current
                        .configuration
                        .goal
                        .as_deref()
                        .is_some_and(mj_core::goal::GoalState::running))
            {
                close_streams(index, mutation, event.recorded_at_ms);
                mutation.execution = Some(MaterializedExecutionState::Idle);
            }
            if *command == RelayCommandKind::Prompt {
                // A prompt that never started has its acceptance ordinal on the
                // queue entry; one that started carries it on the active turn.
                let outcome_text = message.clone();
                mutation.last_turn_outcome = Some(MaterializedTurnOutcome {
                    work_facts: None,
                    answered_through: None,
                    diagnostic: None,
                    usage: None,
                    command_id: command_id.clone(),
                    accepted_ordinal,
                    turn_start_position: active.map(|turn| turn.turn_start_position),
                    completed_ordinal: event.ordinal,
                    completed_at_ms: event.recorded_at_ms,
                    outcome: if matches!(
                        event.observation,
                        RelayObservation::CommandRejected { .. }
                    ) {
                        TurnOutcomeKind::Rejected {
                            reason: *reason,
                            message: outcome_text,
                        }
                    } else {
                        TurnOutcomeKind::Interrupted {
                            reason: *reason,
                            message: outcome_text,
                        }
                    },
                });
                if active.is_some() {
                    mutation.active_turn = Some(None);
                }
            }
            if *command == RelayCommandKind::Close
                && current.execution == MaterializedExecutionState::Closing
            {
                mutation.execution = Some(MaterializedExecutionState::Idle);
            }
            if matches!(command, RelayCommandKind::RunUserShell) {
                if let Some(existing) = index.get(&user_shell_item_id(command_id)) {
                    let mut item = TranscriptItem::clone(existing);
                    if let TranscriptBody::System { text } = &mut item.body {
                        *text = format!(
                            "{}\nerror: {message}",
                            text.replacen("Shell · queued", "Shell · interrupted", 1)
                                .replacen("Shell · running", "Shell · interrupted", 1)
                        );
                    }
                    item.last_changed_at_ms = item.last_changed_at_ms.max(event.recorded_at_ms);
                    upsert(mutation, item);
                }
            } else if prompt_was_started
                && matches!(
                    event.observation,
                    RelayObservation::CommandInterrupted { .. }
                )
            {
                push_system_with_id(
                    mutation,
                    event,
                    format!(
                        "{}{}",
                        mj_core::transcript::WORK_INTERRUPTED_ITEM_PREFIX,
                        event.ordinal
                    ),
                    format!("Work interrupted: {message}"),
                );
            } else if !controller_coordination(*command)
                || reason.is_some_and(|reason| !reason.expected_cancellation())
            {
                // The command id is internal. The relay event keeps it for
                // diagnosis, and the log line below ties it to the notice.
                tracing::info!(%command_id, ?command, %message, "relay command did not complete");
                push_system(mutation, event, message.clone());
            }
            // Expected coordination cleanup stays in the journal and API.
            // Typed control failures remain visible to the person.
        }
        RelayObservation::ConfigurationUpdated { key, value } => {
            if key == crate::handoff::HANDOFF_STATE_KEY {
                tracing::warn!("harness attempted to change reserved handoff state key");
                return Ok(());
            }
            let mut configuration = current.configuration.clone();
            configuration
                .values
                .insert(key.clone(), Value::String(value.clone()));
            mutation.configuration = Some(configuration);
        }
        RelayObservation::CheckpointReady { .. } => {}
        RelayObservation::UserShellOutput {
            command_id,
            command,
            stdout,
            stderr,
            stdout_truncated,
            stderr_truncated,
        } => {
            if let Some(existing) = index.get(&user_shell_item_id(command_id)) {
                let mut item = TranscriptItem::clone(existing);
                item.body = TranscriptBody::System {
                    text: user_shell_text(
                        command,
                        "running",
                        stdout,
                        stderr,
                        *stdout_truncated,
                        *stderr_truncated,
                    ),
                };
                item.last_changed_at_ms = item.last_changed_at_ms.max(event.recorded_at_ms);
                upsert(mutation, item);
            }
        }
        // Terminal output can land before or after the tool call that names the
        // terminal, so both orderings have to end in the same place: attached to
        // every referencing tool item, or parked in a standalone item that the
        // tool call consumes when it arrives.
        RelayObservation::TerminalOutput {
            terminal_id,
            output,
            truncated,
            exit_code,
            signal,
        } => {
            let record = TerminalOutputRecord {
                terminal_id: terminal_id.clone(),
                output: output.clone().into(),
                truncated: *truncated,
                exit_code: *exit_code,
                signal: signal.clone(),
            };
            let raw_owner = uniquely_matching_raw_tool(index, &record);
            let referrers = index
                .terminal_referrers(terminal_id)
                .cloned()
                .collect::<Vec<_>>();
            let mut attached = false;
            for existing in &referrers {
                if raw_owner.as_ref().is_some_and(|owner| {
                    owner.stable_id != existing.stable_id
                        && fallback_tool_item(existing).unwrap_or(false)
                }) {
                    mutation.transcript.push(TranscriptMutation::Remove {
                        stable_id: existing.stable_id.clone(),
                    });
                    attached = true;
                    continue;
                }
                let mut item = TranscriptItem::clone(existing);
                let TranscriptBody::Tool {
                    terminal_outputs,
                    terminal_refs,
                    ..
                } = &mut item.body
                else {
                    unreachable!("matched a tool body above");
                };
                replace_or_push_terminal_record(terminal_outputs, record.clone());
                if !terminal_refs.contains(terminal_id) {
                    terminal_refs.push(terminal_id.clone());
                }
                finalize_fallback_terminal_tool(&mut item)?;
                item.last_changed_at_ms = item.last_changed_at_ms.max(event.recorded_at_ms);
                upsert(mutation, item);
                attached = true;
            }
            if let Some(existing) = raw_owner
                && !referrers
                    .iter()
                    .any(|referrer| referrer.stable_id == existing.stable_id)
            {
                let mut item = TranscriptItem::clone(&existing);
                let TranscriptBody::Tool {
                    terminal_outputs,
                    terminal_refs,
                    ..
                } = &mut item.body
                else {
                    unreachable!("matched a tool body above");
                };
                replace_or_push_terminal_record(terminal_outputs, record.clone());
                terminal_refs.push(terminal_id.clone());
                item.last_changed_at_ms = item.last_changed_at_ms.max(event.recorded_at_ms);
                upsert(mutation, item);
                attached = true;
            }
            if !attached {
                let stable_id = terminal_item_id(terminal_id);
                match index.get(&stable_id) {
                    Some(existing) => {
                        let mut item = TranscriptItem::clone(existing);
                        item.body = TranscriptBody::terminal_output(record);
                        item.last_changed_at_ms = item.last_changed_at_ms.max(event.recorded_at_ms);
                        upsert(mutation, item);
                    }
                    None => upsert(
                        mutation,
                        TranscriptItem {
                            stable_id,
                            position: event.ordinal,
                            latest_content_event_ordinal: None,
                            created_at_ms: event.recorded_at_ms,
                            last_changed_at_ms: event.recorded_at_ms,
                            body: TranscriptBody::terminal_output(record),
                        },
                    ),
                }
            }
        }
        RelayObservation::Warning { message } | RelayObservation::SessionFault { message, .. } => {
            push_system(mutation, event, format!("warning: {message}"));
        }
        RelayObservation::SessionRestarted => {
            mutation.pending_elicitations = Some(Vec::new());
            let mut configuration = current.configuration.clone();
            if let Some(goal) = configuration.goal.as_mut() {
                goal.restart();
                mutation.configuration = Some(configuration);
            }
            push_system_with_id(
                mutation,
                event,
                format!(
                    "{}{}",
                    crate::transcript::SESSION_RESTART_ITEM_PREFIX,
                    event.ordinal
                ),
                crate::transcript::SESSION_RESTART_TEXT,
            );
            if current.active_turn.is_none() {
                let start = index
                    .running_turn_start(current)
                    .or_else(|| {
                        index
                            .open_autonomous_turn_before(current, event.ordinal)
                            .map(|start| index.adopted_autonomous_start(current, start))
                    })
                    .unwrap_or_else(|| index.adopted_autonomous_start(current, event.ordinal));
                settle_foreground_tools(index, mutation, Some(start), event);
                // A crash can leave a stream open even after execution became idle.
                close_streams(index, mutation, event.recorded_at_ms);
            }
            // A restart during a turn the harness started on its own leaves
            // nothing that can finish it. Without this the session stays
            // Running with open streams, which canonical export refuses.
            if matches!(
                current.execution,
                MaterializedExecutionState::Running { .. }
            ) && current.active_turn.is_none()
            {
                push_system_with_id(
                    mutation,
                    event,
                    format!(
                        "{}{}",
                        mj_core::transcript::WORK_INTERRUPTED_ITEM_PREFIX,
                        event.ordinal
                    ),
                    "Work interrupted by session restart",
                );
                mutation.execution = Some(MaterializedExecutionState::Idle);
            }
        }
        RelayObservation::HarnessTurnStarted { .. } if current.active_turn.is_some() => {
            // Codex reports native execution starts for ordinary replies too.
            // The user turn already supplies the transcript boundary and clock.
        }
        RelayObservation::HarnessTurnStarted { started_at_ms } => {
            upsert(
                mutation,
                TranscriptItem {
                    stable_id: format!(
                        "{}{}",
                        crate::transcript::HARNESS_TURN_ITEM_PREFIX,
                        event.ordinal
                    ),
                    position: event.ordinal,
                    latest_content_event_ordinal: None,
                    created_at_ms: event.recorded_at_ms,
                    last_changed_at_ms: event.recorded_at_ms,
                    body: TranscriptBody::System {
                        text: crate::transcript::HARNESS_TURN_TEXT.to_owned(),
                    },
                },
            );
            mutation.execution = Some(MaterializedExecutionState::Running {
                started_at_ms: *started_at_ms,
            });
        }
        RelayObservation::HarnessTurnSettled {
            prompt_in_flight,
            autonomous,
            ..
        } => {
            // A prompt dispatched mid-turn is still running when the turn the
            // harness started on its own settles. The relay keeps the session
            // Running for it, and so does this: the prompt's own result closes
            // the streams and stops the clock.
            let autonomous_start = autonomous.as_ref().map(|turn| turn.start_ordinal);
            let range = if *prompt_in_flight {
                current.active_turn.as_ref().and_then(|prompt| {
                    let end = index.prompt_start(prompt);
                    autonomous_start
                        .or_else(|| index.open_autonomous_turn_before(current, end))
                        .filter(|start| *start < end)
                        .map(|start| (index.adopted_autonomous_start(current, start), end))
                })
            } else {
                autonomous_start
                    .map(|start| index.adopted_autonomous_start(current, start))
                    .or_else(|| index.running_turn_start(current))
                    .map(|start| (start, event.ordinal))
            };
            settle_foreground_tools_in_range(index, mutation, range, event);
            if !prompt_in_flight {
                if let Some(turn) = autonomous {
                    let start = turn.start_ordinal;
                    let command_id = mj_core::continuation::harness_turn_id(start);
                    // Since relay protocol 51, settles report cancellations. Repair replay
                    // of older journals records no Interrupted row or cancelled harness
                    // outcome (session_manager/standalone.rs repair_projection).
                    if mj_core::state::classify_prompt_completion(&turn.stop_reason)
                        == mj_core::state::PromptCompletion::Cancelled
                    {
                        let stable_id = format!(
                            "{}{command_id}",
                            mj_core::transcript::TURN_INTERRUPTED_ITEM_PREFIX
                        );
                        if index.get(&stable_id).is_none() {
                            push_system_with_id(
                                mutation,
                                event,
                                stable_id,
                                mj_core::transcript::TURN_INTERRUPTED_TEXT,
                            );
                        }
                    }
                    if !current
                        .last_turn_outcome
                        .as_ref()
                        .is_some_and(|turn| turn.command_id == command_id)
                    {
                        mutation.last_turn_outcome = Some(MaterializedTurnOutcome {
                            work_facts: turn.work_facts.as_deref().cloned(),
                            answered_through: None,
                            command_id,
                            accepted_ordinal: None,
                            turn_start_position: Some(start),
                            completed_ordinal: event.ordinal,
                            completed_at_ms: event.recorded_at_ms,
                            outcome: TurnOutcomeKind::Completed {
                                stop_reason: turn.stop_reason.clone(),
                            },
                            diagnostic: None,
                            usage: None,
                        });
                    }
                }
                close_streams(index, mutation, event.recorded_at_ms);
                mutation.execution = Some(MaterializedExecutionState::Idle);
            }
        }
        // Keyed on the command rather than the event ordinal, and skipped once
        // the line exists: a relay that re-records the same notice after a
        // persistence retry leaves exactly one line in the conversation.
        RelayObservation::Notice { message } => {
            let stable_id = match &event.command_id {
                Some(command_id) => format!("system:notice:{command_id}"),
                None => format!("system:{}", event.ordinal),
            };
            if index.get(&stable_id).is_none() {
                push_system_with_id(mutation, event, stable_id, message.clone());
            }
        }
        RelayObservation::MailboxEventsDelivered {
            events,
            event_keys,
            path,
            prompt_command_id,
            steering,
            ..
        } => {
            for mailbox_event in events {
                accept_mailbox_event(mutation, mailbox_event, event.ordinal);
            }
            match path {
                mj_core::mailbox::MailboxDeliveryPath::Prompt => {
                    if let Some(command_id) = prompt_command_id {
                        mutation
                            .mailbox_deliveries
                            .push(Delivery::ClaimedByCommand {
                                event_keys: event_keys.clone(),
                                carrier_command_id: mj_core::continuation::carried_command(
                                    command_id,
                                )
                                .to_owned(),
                                path: Path::Prompt,
                                ordinal: event.ordinal,
                            });
                    }
                }
                mj_core::mailbox::MailboxDeliveryPath::ToolHook => mutation
                    .mailbox_deliveries
                    .push(Delivery::ExplicitlyAcknowledged {
                        event_keys: event_keys.clone(),
                        path: if steering.is_some() {
                            Path::Steering
                        } else {
                            Path::ToolHook
                        },
                        ordinal: event.ordinal,
                    }),
                mj_core::mailbox::MailboxDeliveryPath::Wake => {}
            }
            delivered_messages(index, event, events, mutation);
            delivered_external_events(index, event, events, mutation);
            if let Some(steering) = steering {
                let mut queue = current.queued_prompts.clone();
                project_steered_prompt(
                    current,
                    index,
                    event,
                    &mut queue,
                    &steering.queued_prompt_id,
                    mutation,
                )?;
                mutation.queued_prompts = Some(queue);
            }
        }
        RelayObservation::MailboxHookLeaseCreated { .. }
        | RelayObservation::MailboxHookLeaseReturned { .. } => {}
        RelayObservation::Closing => {
            // The Closing state drops the autonomous turn clock. Retire its
            // open calls while the starting marker is still identifiable.
            settle_foreground_tools(index, mutation, index.running_turn_start(current), event);
            close_streams(index, mutation, event.recorded_at_ms);
            mutation.execution = Some(MaterializedExecutionState::Closing);
        }
        RelayObservation::Closed => {
            settle_foreground_tools(index, mutation, index.running_turn_start(current), event);
            close_streams(index, mutation, event.recorded_at_ms);
            mutation.execution = Some(MaterializedExecutionState::Closed);
        }
        RelayObservation::ManagedSubagentConfigured { .. }
        | RelayObservation::WorkLivenessChanged { .. }
        | RelayObservation::RetryAssessmentStarted { .. }
        | RelayObservation::HandbackCheckStarted { .. }
        | RelayObservation::QuestionTargetUpdated { .. }
        | RelayObservation::QuestionLocatorFinished { .. }
        | RelayObservation::TurnAssessmentUpdated { .. }
        | RelayObservation::RetryAssessmentResolved { .. } => {}
    }
    if let Some(outcome) = &mut mutation.last_turn_outcome {
        outcome.answered_through = answered_through(current, event, &outcome.command_id);
    }
    Ok(())
}

/// The projection alone decides which accepted prompts a completion answers:
/// every prompt accepted before it, unless one is still queued or running,
/// and never fewer than the previous outcome answered.
///
/// One number records this, so a prompt settled out of order (a queued prompt
/// rejected or removed while an earlier one still runs or waits) is answered
/// by its own outcome, and by later outcomes only once the prompts ahead of it
/// have ended. A wait for it can therefore end late, but never early.
///
/// While another turn runs, its own prompt is still owed and every earlier
/// prompt settled before it started, so the outcome adds nothing. The running
/// turn's ordinal is never read: steering replaces it with the steered
/// prompt's (#1450 review). The answer is always recorded, `0` meaning none,
/// so a reader never falls back to the outcome's own acceptance ordinal.
fn answered_through(
    current: &MaterializedSession,
    event: &RelayEvent,
    ending: &str,
) -> Option<u64> {
    let another_running = current
        .active_turn
        .as_ref()
        .is_some_and(|turn| !turn.belongs_to(ending));
    let own = if another_running {
        None
    } else {
        match current
            .queued_prompts
            .iter()
            // A queued configuration change answers no prompt and ends in no
            // turn outcome, so it never holds the answer back.
            .filter(|queued| queued.kind.is_prompt() && queued.command_id != ending)
            .filter_map(|prompt| prompt.accepted_ordinal)
            .min()
        {
            Some(first) => first.checked_sub(1).map(|cap| cap.min(event.ordinal)),
            None => Some(event.ordinal),
        }
    };
    Some(
        current
            .last_turn_outcome
            .as_ref()
            .and_then(|turn| turn.answered_ordinal())
            .max(own)
            .unwrap_or(0),
    )
}

/// The row that lists one delivery's external events, such as GitHub activity.
/// It is keyed on the delivery's first external event, as a message row is
/// keyed on its event, so a replayed delivery finds the row it already made.
/// The relay claims each event key for exactly one wake, prompt, or hook
/// delivery (`claim_wake_mailbox_events` and the delivered-key check in
/// mj-core's relay apply), so no two deliveries share a row identity.
/// `None` when the delivery carried only messages, or carried no bodies
/// because an older worker recorded it.
pub(super) fn external_events_item_id(events: &[mj_core::mailbox::MailboxEvent]) -> Option<String> {
    events
        .iter()
        .find(|event| event.message_text().is_none())
        .map(|event| {
            format!(
                "{}{}",
                mj_core::transcript::MAILBOX_EVENTS_ITEM_PREFIX,
                event.key
            )
        })
}

/// A replayed delivery leaves the rows it made where they are, whether they
/// are in the projection already or earlier in this mutation.
fn delivery_row_exists(
    index: &ProjectionIndex,
    mutation: &MaterializedSessionMutation,
    stable_id: &str,
) -> bool {
    index.get(stable_id).is_some()
        || mutation.transcript.iter().any(|change| {
            matches!(change, TranscriptMutation::Upsert(item) if item.stable_id == stable_id)
        })
}

/// Show external events where the agent received them: just before the turn
/// a wake started, before the prompt they were attached to, or between the
/// tool calls a hook delivered them after. Messages get rows of their own in
/// `delivered_messages`; this row lists everything else in the delivery.
fn delivered_external_events(
    index: &ProjectionIndex,
    delivery: &RelayEvent,
    events: &[mj_core::mailbox::MailboxEvent],
    mutation: &mut MaterializedSessionMutation,
) {
    let Some(stable_id) = external_events_item_id(events) else {
        return;
    };
    if delivery_row_exists(index, mutation, &stable_id) {
        return;
    }
    let lines = events
        .iter()
        .filter(|event| {
            event.message_text().is_none()
                && !matches!(
                    event.body,
                    mj_core::mailbox::MailboxEventBody::OperatorAway { .. }
                )
        })
        .map(|event| {
            let description = mj_core::mailbox::describe_mailbox_event(event);
            // A child report is the parent's only record of the child's
            // result, so show the report the agent received, not a summary.
            match (&event.body, description.body) {
                (mj_core::mailbox::MailboxEventBody::SubagentFinished { .. }, Some(report)) => {
                    let report = report.lines().collect::<Vec<_>>().join("\n    ");
                    format!("{}\n    {report}", description.transcript_line)
                }
                _ => description.transcript_line,
            }
        })
        .collect::<Vec<_>>();
    if lines.is_empty() {
        return;
    }
    close_streams(index, mutation, delivery.recorded_at_ms);
    push_system_with_id(
        mutation,
        delivery,
        stable_id,
        format!("Mailbox events:\n  - {}", lines.join("\n  - ")),
    );
}

fn delivered_messages(
    index: &ProjectionIndex,
    delivery: &RelayEvent,
    events: &[mj_core::mailbox::MailboxEvent],
    mutation: &mut MaterializedSessionMutation,
) {
    let mut messages = events
        .iter()
        .filter(|event| event.message_text().is_some())
        .collect::<Vec<_>>();
    // Equal-position rows use stable identity order in the durable reader.
    // Keep the live batch in that same order across detach and restoration.
    messages.sort_by(|left, right| left.key.cmp(&right.key));
    for event in messages {
        let stable_id = mj_core::transcript::message_item_id(&event.key);
        if delivery_row_exists(index, mutation, &stable_id) {
            continue;
        }
        close_streams(index, mutation, delivery.recorded_at_ms);
        upsert(
            mutation,
            TranscriptItem {
                stable_id,
                position: delivery.ordinal,
                latest_content_event_ordinal: None,
                created_at_ms: delivery.recorded_at_ms,
                last_changed_at_ms: delivery.recorded_at_ms,
                body: TranscriptBody::Message {
                    event: Box::new(event.clone()),
                },
            },
        );
    }
}

pub(super) fn user_shell_item_id(command_id: &str) -> String {
    format!("shell:{command_id}")
}

/// Stable id of the transcript row that records a queued `/clear`. Unlike the
/// generic system rows, it is keyed by command id, so the command's own
/// completion can read back the acceptance ordinal the row's position carries
/// without a full transcript walk.
pub(super) fn clear_context_queued_item_id(command_id: &str) -> String {
    format!("clear-queued:{command_id}")
}

/// Stable id of the captured plan proposal created by the relay event at
/// `ordinal`. The ordinal keys it because the harness-side review id restarts
/// with every harness process, while the ordinal is durable and replay-stable.
pub fn plan_proposal_item_id(ordinal: u64) -> String {
    format!("plan-proposal:{ordinal}")
}

pub(super) fn user_shell_text(
    command: &str,
    status: &str,
    stdout: &str,
    stderr: &str,
    stdout_truncated: bool,
    stderr_truncated: bool,
) -> String {
    let mut text = format!("Shell · {status}\n$ {command}");
    if !stdout.is_empty() {
        text.push_str("\n\nstdout:\n");
        text.push_str(stdout);
        if stdout_truncated {
            text.push_str("\n[output continues; final tail will be shown on completion]");
        }
    }
    if !stderr.is_empty() {
        text.push_str("\n\nstderr:\n");
        text.push_str(stderr);
        if stderr_truncated {
            text.push_str("\n[output continues; final tail will be shown on completion]");
        }
    }
    text
}

pub(super) fn user_shell_result_text(result: &mj_core::relay::UserShellResult) -> String {
    let status = match result.status {
        mj_core::relay::UserShellStatus::Exited => match result.exit_code {
            Some(0) => "done".to_owned(),
            Some(code) => format!("failed (exit {code})"),
            None => "finished".to_owned(),
        },
        mj_core::relay::UserShellStatus::Signaled => format!(
            "signaled ({})",
            result.signal.as_deref().unwrap_or("unknown signal")
        ),
        mj_core::relay::UserShellStatus::TimedOut => "timed out".to_owned(),
        mj_core::relay::UserShellStatus::Cancelled => "cancelled".to_owned(),
        mj_core::relay::UserShellStatus::Interrupted => "interrupted".to_owned(),
        mj_core::relay::UserShellStatus::Failed => "failed".to_owned(),
    };
    let mut text = user_shell_text(
        &result.command,
        &format!("{status} · {} ms", result.duration_ms),
        &result.stdout,
        &result.stderr,
        result.stdout_truncated,
        result.stderr_truncated,
    );
    if let Some(error) = &result.error {
        text.push_str("\n\nerror: ");
        text.push_str(error);
    }
    text
}

/// Commands the daemon issues to the worker for its own bookkeeping, never
/// on the person's behalf.
fn controller_coordination(command: RelayCommandKind) -> bool {
    matches!(
        command,
        RelayCommandKind::BeginCheckpoint
            | RelayCommandKind::CompleteCheckpoint
            | RelayCommandKind::ReleaseCheckpoint
            | RelayCommandKind::AdvanceRecoveryFloor
    )
}
