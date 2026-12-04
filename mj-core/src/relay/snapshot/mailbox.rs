//! Mailbox delivery helpers.

use super::assessment::record_delegated_parent_instruction;
use super::*;
use anyhow::{Result, anyhow, bail};

pub(super) fn claim_wake_mailbox_events(
    snapshot: &mut RelaySnapshot,
    events: &[crate::mailbox::MailboxEvent],
    ordinal: u64,
) -> Result<()> {
    if events.is_empty() || !events.iter().any(|event| event.wake) {
        bail!("mailbox wake must carry at least one waking event");
    }
    let unique_keys: std::collections::BTreeSet<_> =
        events.iter().map(|event| event.key.clone()).collect();
    if unique_keys.len() != events.len() {
        bail!("mailbox wake repeats an event key");
    }
    for event in events {
        if !snapshot
            .pending_mailbox_events
            .iter()
            .any(|pending| pending == event)
        {
            bail!("mailbox wake carries an event that is not pending");
        }
    }
    snapshot
        .pending_mailbox_events
        .retain(|event| !unique_keys.contains(&event.key));
    retain_delivered_mailbox_event_keys(snapshot, unique_keys, ordinal);
    Ok(())
}

pub(super) fn retain_delivered_mailbox_event_keys(
    snapshot: &mut RelaySnapshot,
    event_keys: impl IntoIterator<Item = String>,
    ordinal: u64,
) {
    for key in event_keys {
        snapshot.delivered_mailbox_event_keys.insert(key, ordinal);
    }
    while snapshot.delivered_mailbox_event_keys.len() > crate::relay::RELAY_RETRY_ID_RETENTION {
        let Some(oldest_key) = snapshot
            .delivered_mailbox_event_keys
            .iter()
            .min_by(|(left_key, left_ordinal), (right_key, right_ordinal)| {
                left_ordinal
                    .cmp(right_ordinal)
                    .then_with(|| left_key.cmp(right_key))
            })
            .map(|(key, _)| key.clone())
        else {
            break;
        };
        snapshot.delivered_mailbox_event_keys.remove(&oldest_key);
    }
}

pub(super) fn hook_steering_prompt(
    snapshot: &RelaySnapshot,
    steering: &MailboxHookSteering,
) -> Result<Vec<ContentBlock>> {
    let operation = snapshot
        .steering
        .as_ref()
        .ok_or_else(|| anyhow!("hook steer names no active steering operation"))?;
    if operation.command_id != steering.command_id
        || operation.active_prompt_id != steering.active_prompt_id
        || operation.queued_prompt_id != steering.queued_prompt_id
        || operation.status != SteeringStatus::Pending
        || snapshot
            .active_prompt
            .as_ref()
            .map(|prompt| &prompt.command_id)
            != Some(&steering.active_prompt_id)
    {
        bail!("hook steer no longer matches its active turn");
    }
    let dispatch = snapshot
        .dispatches
        .get(&steering.command_id)
        .ok_or_else(|| anyhow!("hook steer names an unknown command"))?;
    if dispatch.state != RelayDispatchState::Pending
        || !matches!(
            &dispatch.command,
            RelayCommand::Steer {
                active_prompt_id,
                queued_prompt_id,
            } if active_prompt_id == &steering.active_prompt_id
                && queued_prompt_id == &steering.queued_prompt_id
        )
    {
        bail!("hook steer command is not waiting at the tool boundary");
    }
    let Some(queued) = snapshot.queued_prompts.first() else {
        bail!("hook steer prompt is no longer queued");
    };
    if queued.command_id != steering.queued_prompt_id {
        bail!("hook steer prompt is not at the queue head");
    }
    let prompt = snapshot
        .dispatches
        .get(&queued.command_id)
        .and_then(|dispatch| dispatch.command.prompt_blocks())
        .ok_or_else(|| anyhow!("hook steer target is not a prompt"))?;
    if crate::acp::steering_text_context(&prompt).is_none() {
        bail!("hook steer prompt cannot be represented as text context");
    }
    Ok(prompt.into_owned())
}

pub(super) fn complete_hook_steering(
    snapshot: &mut RelaySnapshot,
    steering: &MailboxHookSteering,
    ordinal: u64,
) -> Result<()> {
    let prompt = hook_steering_prompt(snapshot, steering)?;
    snapshot
        .steered_prompt_contexts
        .entry(steering.active_prompt_id.clone())
        .or_default()
        .extend(prompt);
    let command = snapshot
        .dispatches
        .get_mut(&steering.command_id)
        .expect("validated hook steer command disappeared");
    command.state = RelayDispatchState::Completed;
    let handled = snapshot
        .handled_commands
        .get_mut(&steering.command_id)
        .ok_or_else(|| anyhow!("hook steer is not in the command ledger"))?;
    handled.terminal_ordinal = Some(ordinal);
    handled.outcome = Some(RelayCommandOutcome::Steered {
        queued_command_id: steering.queued_prompt_id.clone(),
    });
    let operation = snapshot
        .steering
        .as_mut()
        .expect("validated hook steering operation disappeared");
    operation.status = SteeringStatus::Applied;
    operation.message = None;

    let queued = snapshot.queued_prompts.remove(0);
    let target = snapshot
        .dispatches
        .get_mut(&queued.command_id)
        .ok_or_else(|| anyhow!("hook steered an unknown queued prompt"))?;
    target.state = RelayDispatchState::Completed;
    snapshot
        .handled_commands
        .get_mut(&queued.command_id)
        .ok_or_else(|| anyhow!("hook steered prompt is not in the ledger"))?
        .terminal_ordinal = Some(ordinal);
    if snapshot
        .pending_prompt_context
        .as_ref()
        .and_then(|context| context.attached_command_id.as_deref())
        == Some(steering.queued_prompt_id.as_str())
    {
        snapshot.pending_prompt_context = None;
    }
    snapshot.pending_user_shell_contexts.retain(|context| {
        context.attached_command_id.as_deref() != Some(steering.queued_prompt_id.as_str())
    });
    Ok(())
}

pub(super) fn record_handback_mailbox_assignments(
    snapshot: &mut RelaySnapshot,
    events: &[crate::mailbox::MailboxEvent],
) {
    for event in events {
        if let Some((id, text)) = event.handback_assignment() {
            snapshot.handback_checks.assignment_id = Some(id.clone());
            snapshot
                .handback_checks
                .context
                .get_or_insert_default()
                .handback_user(
                    &id,
                    &[ContentBlock::Text(
                        agent_client_protocol::v1::schema::TextContent::new(text),
                    )],
                );
        }
    }
}

pub(super) fn record_delegated_mailbox_instructions(
    snapshot: &mut RelaySnapshot,
    events: &[crate::mailbox::MailboxEvent],
) {
    use crate::guardian::{DelegatedParentInstruction, DelegatedParentInstructionKind};

    for event in events {
        if let crate::mailbox::MailboxEventBody::ParentMessage { text } = &event.body {
            record_delegated_parent_instruction(
                snapshot,
                DelegatedParentInstruction {
                    id: format!("parent-mailbox:{}", event.key),
                    kind: DelegatedParentInstructionKind::ParentMessage,
                    text: text.clone(),
                },
            );
        }
    }
}

impl RelaySnapshot {
    pub fn apply_mailbox_hook_lease_created(&mut self, lease: &MailboxHookLease) -> Result<()> {
        let snapshot = self;

        if snapshot.mailbox_hook_lease.is_some() {
            bail!("a mailbox hook lease is already active");
        }
        if lease.lease_id.trim().is_empty()
            || !matches!(lease.hook_event.as_str(), "PostToolUse" | "PostToolBatch")
            || (lease.events.is_empty() && lease.steering.is_none())
        {
            bail!("mailbox hook lease is missing its ID, event, or events");
        }
        if lease.steering.is_some() && lease.hook_event != "PostToolBatch" {
            bail!("hook steer requires the PostToolBatch boundary");
        }
        let unique_keys: std::collections::BTreeSet<_> = lease
            .events
            .iter()
            .map(|event| event.key.as_str())
            .collect();
        if unique_keys.len() != lease.events.len() {
            bail!("mailbox hook lease repeats an event key");
        }
        let pending = &snapshot.pending_mailbox_events;
        if *pending != lease.events
            && !(lease.hook_event == "PostToolUse"
                && pending
                    .iter()
                    .filter(|event| !event.is_parent_message())
                    .eq(&lease.events))
        {
            bail!("mailbox hook lease does not claim its pending partition in order");
        }
        if let Some(steering) = &lease.steering {
            hook_steering_prompt(snapshot, steering)?;
        }
        snapshot
            .pending_mailbox_events
            .retain(|event| !unique_keys.contains(event.key.as_str()));
        snapshot.mailbox_hook_lease = Some(lease.clone());

        Ok(())
    }
    pub fn apply_mailbox_hook_lease_returned(&mut self, lease_id: &str) -> Result<()> {
        let snapshot = self;

        let Some(lease) = snapshot.mailbox_hook_lease.take() else {
            bail!("mailbox hook lease return names no active lease");
        };
        if lease.lease_id != lease_id {
            snapshot.mailbox_hook_lease = Some(lease);
            bail!("mailbox hook lease return names a different lease");
        }
        let mut pending = lease.events;
        pending.append(&mut snapshot.pending_mailbox_events);
        snapshot.pending_mailbox_events = pending;

        Ok(())
    }
}

impl RelaySnapshot {
    #[allow(
        clippy::too_many_arguments,
        reason = "Delivery validation needs the recorded claim fields"
    )]
    pub fn apply_mailbox_events_delivered(
        &mut self,
        event_keys: &[String],
        path: &MailboxDeliveryPath,
        prompt_command_id: Option<&str>,
        hook_event: Option<&str>,
        events: &[MailboxEvent],
        lease_id: Option<&str>,
        steering: Option<&MailboxHookSteering>,
        ordinal: u64,
    ) -> Result<()> {
        let snapshot = &mut *self;

        if event_keys.is_empty() && steering.is_none() {
            bail!("mailbox delivery claim has no event keys");
        }
        let unique_keys: std::collections::BTreeSet<_> = event_keys.iter().cloned().collect();
        if unique_keys.len() != event_keys.len() {
            bail!("mailbox delivery claim repeats an event key");
        }
        let claimed = match (path, prompt_command_id, hook_event, lease_id) {
            (MailboxDeliveryPath::Prompt, Some(command_id), None, None) => {
                if steering.is_some() {
                    bail!("prompt mailbox claim cannot complete a steer");
                }
                let mut claimed = Vec::with_capacity(event_keys.len());
                for key in event_keys {
                    let Some(mailbox_event) = snapshot
                        .pending_mailbox_events
                        .iter()
                        .find(|mailbox_event| mailbox_event.key == *key)
                    else {
                        bail!("prompt mailbox claim names an event that is not pending");
                    };
                    claimed.push(mailbox_event.clone());
                }
                let Some(dispatch) = snapshot.dispatches.get(command_id) else {
                    bail!("prompt mailbox claim names an unknown command");
                };
                if dispatch.state != RelayDispatchState::Pending {
                    bail!("prompt mailbox claim names a command that is not pending");
                }
                let Some(prompt) = dispatch.command.prompt_blocks() else {
                    bail!("prompt mailbox claim names a non-prompt command");
                };
                if crate::acp::prompt_requests_compaction(&prompt)
                    || crate::acp::prompt_is_slash_command(&prompt)
                    || crate::acp::context_command(&prompt).is_some()
                {
                    bail!("prompt mailbox claim names a context command");
                }
                if snapshot.mailbox_prompt_contexts.contains_key(command_id) {
                    bail!("prompt already owns a mailbox delivery claim");
                }
                snapshot.mailbox_prompt_contexts.insert(
                    command_id.to_owned(),
                    crate::mailbox::render_mailbox_events(&claimed),
                );
                claimed
            }
            (MailboxDeliveryPath::Prompt, _, _, _) => {
                bail!("prompt mailbox claim has no command ID");
            }
            (
                MailboxDeliveryPath::ToolHook,
                None,
                Some("PostToolUse" | "PostToolBatch"),
                Some(lease_id),
            ) => {
                let Some(lease) = snapshot.mailbox_hook_lease.as_ref() else {
                    bail!("tool-hook acknowledgement names no active lease");
                };
                if lease.lease_id != lease_id
                    || lease.hook_event != hook_event.unwrap_or_default()
                    || lease.steering.as_ref() != steering
                    || lease
                        .events
                        .iter()
                        .map(|event| &event.key)
                        .ne(event_keys.iter())
                {
                    bail!("tool-hook acknowledgement does not match its active lease");
                }
                if event_keys.is_empty() && lease.steering.is_none() {
                    bail!("tool-hook acknowledgement has no leased delivery");
                }
                lease.events.clone()
            }
            // Older revision-16 journal entries claimed hook delivery
            // directly from pending. Keep them readable when upgrading.
            (MailboxDeliveryPath::ToolHook, None, Some("PostToolUse" | "PostToolBatch"), None) => {
                let mut claimed = Vec::with_capacity(event_keys.len());
                for key in event_keys {
                    let Some(mailbox_event) = snapshot
                        .pending_mailbox_events
                        .iter()
                        .find(|mailbox_event| mailbox_event.key == *key)
                    else {
                        bail!("legacy mailbox delivery claim names an event that is not pending");
                    };
                    claimed.push(mailbox_event.clone());
                }
                claimed
            }
            (MailboxDeliveryPath::ToolHook, _, _, _) => {
                bail!("tool-hook mailbox claim has invalid hook metadata");
            }
            (MailboxDeliveryPath::Wake, _, _, _) => {
                bail!("wake mailbox claims are recorded by MailboxWake commands");
            }
        };
        if !events.is_empty() && events != claimed.as_slice() {
            bail!("mailbox delivery event details do not match the claimed events");
        }
        if lease_id.is_some() && events != claimed.as_slice() {
            bail!("leased hook delivery is missing its event details");
        }
        record_handback_mailbox_assignments(snapshot, &claimed);
        // Prompt attachment is claimed only after CommandStarted, when
        // the worker is about to send the owning prompt to the harness.
        record_delegated_mailbox_instructions(snapshot, &claimed);
        if path == &MailboxDeliveryPath::ToolHook && lease_id.is_some() {
            snapshot.mailbox_hook_lease = None;
        } else {
            snapshot
                .pending_mailbox_events
                .retain(|mailbox_event| !unique_keys.contains(&mailbox_event.key));
        }
        retain_delivered_mailbox_event_keys(snapshot, event_keys.iter().cloned(), ordinal);
        if let Some(steering) = steering {
            complete_hook_steering(snapshot, steering, ordinal)?;
        }

        self.finalize_steering_and_cancelling();
        if let Some(steering) = steering {
            self.apply_delivered_command_context(&steering.queued_prompt_id, false);
        }
        self.compact_terminal_commands()?;
        Ok(())
    }
}
