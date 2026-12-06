use super::*;

use mj_core::continuation::is_restart_continuation;
#[cfg(test)]
pub(super) use mj_core::continuation::restart_continuation_id;

pub(super) fn validate_identifier(value: &str, name: &str) -> Result<()> {
    if value.len() < 8
        || value.len() > 128
        || !value
            .chars()
            .all(|character| character.is_ascii_alphanumeric() || matches!(character, '-' | '_'))
    {
        bail!("invalid {name}");
    }
    Ok(())
}

/// Remove the accepted model and/or effort from durable configuration values.
/// A harness may record a selector under its own option id, which
/// `AcceptedSessionConfig::from_configuration` also reads, so both go.
fn retire_selector_values(
    values: &mut BTreeMap<String, String>,
    options: &[agent_client_protocol::v1::schema::SessionConfigOption],
    model: bool,
    effort: bool,
) -> bool {
    let mut changed = false;
    for (canonical, retire) in [("model", model), ("effort", effort)] {
        if !retire {
            continue;
        }
        changed |= values.remove(canonical).is_some();
        if let Some(option) = mj_core::acp::find_session_config_option(options, canonical) {
            changed |= values.remove(&option.id.to_string()).is_some();
        }
    }
    changed
}

impl DurableRelay {
    /// Claim destination ownership before recording its identity or changing input.
    pub fn begin_pending_parked_move(&mut self) -> Result<()> {
        let Some(parked) = self.pending_parked_move.as_ref() else {
            return Ok(());
        };
        let marker = format!("parked-move-started:{}", parked.operation_id);
        if self.snapshot.handled_commands.contains_key(&marker) {
            return Ok(());
        }
        let mut next = self.snapshot.clone();
        next.handled_commands
            .insert(marker, self.parked_move_receipt());
        self.commit_snapshot(next)
    }

    fn parked_move_receipt(&self) -> HandledRelayCommand {
        HandledRelayCommand {
            accepted_ordinal: self.snapshot.latest_ordinal,
            terminal_identity: None,
            terminal_ordinal: None,
            outcome: None,
            failure: None,
        }
    }

    /// Apply the durable Move prefix before runtime dispatch or control attachment.
    /// Each journal command tolerates a crash before the final snapshot marker.
    pub fn apply_parked_move_launch(
        &mut self,
        parked: &mj_core::worker_launch::ParkedMoveLaunch,
    ) -> Result<()> {
        let marker = format!("parked-move:{}", parked.operation_id);
        if self.snapshot.handled_commands.contains_key(&marker) {
            return Ok(());
        }
        if parked.discard_queued_prompts {
            self.submit_command_inner(
                &format!("parked-move-discard-{}", parked.operation_id),
                RelayCommand::ClearQueuedPrompts,
                false,
            )?
            .map_err(|error| anyhow!("apply parked Move queue discard: {}", error.message))?;
        }
        if let Some(continuation) = &parked.quota_continuation {
            self.submit_command_inner(
                &continuation.command_id,
                continuation.command.clone(),
                true,
            )?
            .map_err(|error| anyhow!("apply parked Move continuation: {}", error.message))?;
        }
        let mut next = self.snapshot.clone();
        // A Move that starts a fresh native conversation booted without the
        // accepted pair (`accepted_config_for_boot`). Retire it from the
        // journal with the Move, or the next worker start restores it (#1704).
        if parked.discard_native_session_id.is_some() {
            let options = next.config_options.clone();
            retire_selector_values(&mut next.config, &options, true, true);
        }
        if let Some(handoff) = &parked.prompt_context {
            anyhow::ensure!(
                !handoff.trim().is_empty(),
                "pending prompt context is empty"
            );
            anyhow::ensure!(
                next.active_prompt.is_none()
                    && next
                        .pending_prompt_context
                        .as_ref()
                        .is_none_or(|context| context.attached_command_id.is_none()),
                "cannot replace prompt context while its prompt is active"
            );
            match next.pending_prompt_context.as_mut() {
                Some(context) if context.text != *handoff => {
                    context.text.push_str("\n\n");
                    context.text.push_str(handoff);
                }
                Some(_) => {}
                None => {
                    next.pending_prompt_context = Some(PendingPromptContext {
                        text: handoff.clone(),
                        attached_command_id: None,
                    })
                }
            }
        }
        // Context and marker share this atomic snapshot: replay cannot append twice.
        // This receipt is a durable boot marker, not a dispatchable command.
        next.handled_commands
            .insert(marker, self.parked_move_receipt());
        self.commit_snapshot(next)
    }

    /// Make `launch` the launch the accepted model and effort belong to,
    /// retiring whatever it makes stale from the journal and from the
    /// runtime's shared view in one step. Another harness cannot restore this
    /// harness's model or effort, and a launch that names a new initial model
    /// supersedes the accepted model.
    ///
    /// Call with every committed launch: at worker start, after any committed
    /// reload has rolled forward, and when a reload commits in this process.
    /// The journal records the launch it last adopted, so a crash between a
    /// reload's commit and this call is settled by the next start (#1704).
    pub fn adopt_launch(
        &mut self,
        launch: &mj_core::worker_launch::WorkerLaunchConfig,
    ) -> Result<()> {
        // Whether this child was given the handback tool decides whether a
        // finished turn owes a report. It belongs to the accepted launch, so
        // record it even when nothing else about the launch changed.
        self.set_handback_tool(launch.handback_tool);
        let previous = self.snapshot.accepted_launch.clone();
        let (model, effort) = match &previous {
            // A journal from before the record: which launch accepted its
            // pair is unknown, so keep it and start recording.
            None => (false, false),
            Some(previous) if previous.harness != launch.harness => (true, true),
            Some(previous) => (
                launch.initial_model.is_some() && launch.initial_model != previous.initial_model,
                false,
            ),
        };
        let adopted = mj_core::relay::AcceptedLaunch {
            harness: launch.harness,
            initial_model: launch.initial_model.clone().or_else(|| {
                previous
                    .filter(|previous| previous.harness == launch.harness)
                    .and_then(|previous| previous.initial_model)
            }),
        };
        if self.snapshot.accepted_launch.as_ref() == Some(&adopted) {
            return Ok(());
        }
        let mut next = self.snapshot.clone();
        let options = next.config_options.clone();
        retire_selector_values(&mut next.config, &options, model, effort);
        next.accepted_launch = Some(adopted);
        self.commit_snapshot(next)?;
        let mut accepted = self
            .accepted_config
            .lock()
            .map_err(|_| anyhow!("accepted session configuration lock was poisoned"))?;
        if model {
            accepted.model = None;
        }
        if effort {
            accepted.effort = None;
        }
        Ok(())
    }

    /// The destination has opened; commit the Move before permitting any work.
    pub fn complete_pending_parked_move(&mut self) -> Result<()> {
        if let Some(parked) = self.pending_parked_move.clone() {
            self.begin_pending_parked_move()?;
            // Keep the pending envelope installed until its atomic commit succeeds.
            self.apply_parked_move_launch(&parked)?;
            self.pending_parked_move = None;
            self.promote_next_queued_command()?;
        }
        Ok(())
    }

    fn return_boundary_steer_after_turn_end(&mut self, active_prompt_id: &str) -> Result<()> {
        if self.steering_delivery_mode.uses_acp() {
            return Ok(());
        }
        let Some(steering) = self
            .snapshot
            .steering
            .as_ref()
            .filter(|steering| {
                steering.active_prompt_id == active_prompt_id && steering.is_settling()
            })
            .cloned()
        else {
            return Ok(());
        };
        let Some(dispatch) = self.snapshot.dispatches.get(&steering.command_id) else {
            bail!("boundary steer command disappeared before its turn ended");
        };
        if !matches!(
            &dispatch.command,
            RelayCommand::Steer {
                active_prompt_id: target,
                queued_prompt_id,
            } if target == &steering.active_prompt_id
                && queued_prompt_id == &steering.queued_prompt_id
        ) {
            bail!("boundary steer command changed before its turn ended");
        }
        if self
            .active_hook_lease
            .as_ref()
            .or(self.snapshot.mailbox_hook_lease.as_ref())
            .and_then(|lease| lease.steering.as_ref())
            .is_some_and(|leased| {
                leased.command_id == steering.command_id
                    && leased.active_prompt_id == steering.active_prompt_id
                    && leased.queued_prompt_id == steering.queued_prompt_id
            })
        {
            self.return_mailbox_hook_lease(MailboxHookLeaseReturnReason::TurnEnded)?;
        }
        let state = self.snapshot.dispatches[&steering.command_id].state;
        if state == RelayDispatchState::Queued {
            self.append_relay_event(
                Some(&steering.command_id),
                RelayObservation::CommandStarted {
                    command_id: steering.command_id.clone(),
                    started_at_ms: epoch_millis(),
                },
            )?;
        } else if state != RelayDispatchState::Pending {
            bail!("boundary steer command is not pending at its turn end");
        }
        self.append_relay_event(
            Some(&steering.command_id),
            RelayObservation::CommandCompleted {
                barrier_command_id: None,
                command: Some(RelayCommandKind::Steer),
                command_id: steering.command_id.clone(),
                outcome: RelayCommandOutcome::SteeringReturned {
                    queued_command_id: steering.queued_prompt_id,
                },
            },
        )?;
        Ok(())
    }

    fn cancellable_autonomous_turn(&self) -> Option<u64> {
        if self.snapshot.active_prompt.is_some()
            || !matches!(
                self.harness_turns,
                HarnessTurnPolicy::ClaudeAdapter | HarnessTurnPolicy::Antigravity
            )
        {
            return None;
        }
        self.snapshot
            .autonomous_harness_turn()
            .map(|turn| turn.first_ordinal)
    }

    fn goal_resume_in_flight(dispatch: &RelayDispatchRecord) -> bool {
        dispatch.state == RelayDispatchState::InFlight
            && matches!(
                dispatch.command,
                RelayCommand::GoalControl {
                    action: mj_core::goal::GoalControlAction::Resume,
                }
            )
    }

    pub(crate) fn owns_unprompted_interrupt(&self, target: &TurnInterruptTarget) -> bool {
        if self.snapshot.active_prompt.is_some() {
            return false;
        }
        match target {
            TurnInterruptTarget::Autonomous { start_ordinal } => {
                self.cancellable_autonomous_turn() == Some(*start_ordinal)
                    && self
                        .snapshot
                        .cancelling_harness_turn
                        .is_some_and(|stop| stop.first_ordinal == *start_ordinal && !stop.applied)
            }
            TurnInterruptTarget::GoalResume { command_id } => self
                .snapshot
                .dispatches
                .get(command_id)
                .is_some_and(Self::goal_resume_in_flight),
            _ => false,
        }
    }

    fn resolve_turn_interrupt_target(&self) -> Option<TurnInterruptTarget> {
        if self.checkpoint_only
            || self.snapshot.checkpoint_barrier.is_some()
            || self.snapshot.in_place_move_hold.is_some()
            || self.close_requested()
            || matches!(
                self.snapshot.execution,
                RelayExecutionState::Closing | RelayExecutionState::Closed
            )
            || self.turn_cancellation_pending()
            || self.snapshot.cancelling_harness_turn.is_some()
        {
            return None;
        }
        if let Some(active) = &self.snapshot.active_prompt {
            return Some(TurnInterruptTarget::ActivePrompt {
                command_id: active.command_id.clone(),
            });
        }
        if let Some(queued) = self
            .snapshot
            .queued_prompts
            .iter()
            .find(|queued| is_restart_continuation(&queued.command_id))
        {
            return Some(TurnInterruptTarget::QueuedRestart {
                command_id: queued.command_id.clone(),
            });
        }
        if let Some(start_ordinal) = self.cancellable_autonomous_turn() {
            return Some(TurnInterruptTarget::Autonomous { start_ordinal });
        }
        if let Some((command_id, _)) = self
            .snapshot
            .dispatches
            .iter()
            .find(|(_, dispatch)| Self::goal_resume_in_flight(dispatch))
        {
            return Some(TurnInterruptTarget::GoalResume {
                command_id: command_id.clone(),
            });
        }
        if let Some(retry) = self
            .snapshot
            .capacity_retry
            .as_ref()
            .filter(|retry| !retry.submitted)
        {
            return Some(TurnInterruptTarget::CapacityRetry {
                command_id: retry.command_id.clone(),
            });
        }
        self.snapshot
            .continuation
            .quota_recovery
            .as_ref()
            .filter(|recovery| !recovery.submitted)
            .map(|recovery| TurnInterruptTarget::QuotaRecovery {
                completed_command_id: recovery.completed_command_id.clone(),
            })
    }

    fn resolve_turn_interrupt_command(&self) -> Option<RelayCommand> {
        let target = self.resolve_turn_interrupt_target()?;
        if matches!(target, TurnInterruptTarget::ActivePrompt { .. }) && self.has_held_claude_turn()
        {
            // Claude has finished the prompt in ACP and started an autonomous turn.
            return Some(RelayCommand::CancelTurn);
        }
        Some(RelayCommand::CancelTurnTarget { target })
    }

    /// One serialized owner chooses the actions we publish and admit.
    pub(super) fn turn_controls(&self) -> TurnControls {
        let mut controls = TurnControls {
            status: TurnControlStatus::Unavailable,
            primary: None,
            interrupt: None,
            message: None,
        };
        let Some(interrupt) = self.resolve_turn_interrupt_command() else {
            if self.checkpoint_only || self.snapshot.checkpoint_barrier.is_some() {
                controls.message = Some("A checkpoint is in progress.".into());
            } else if self.turn_cancellation_pending()
                || self.snapshot.cancelling_harness_turn.is_some()
            {
                controls.status = TurnControlStatus::Pending;
                controls.message = Some("Interrupting…".into());
            } else if self
                .snapshot
                .steering
                .as_ref()
                .is_some_and(|s| s.uncertain_held_prompt().is_some())
            {
                controls.status = TurnControlStatus::Unconfirmed;
                controls.message = Some("Delivery unconfirmed".into());
            }
            return controls;
        };
        controls.interrupt = Some(interrupt.clone());
        if let Some(steering) = self.snapshot.steering.as_ref().filter(|s| s.holds_queue()) {
            controls.status = if steering.uncertain_held_prompt().is_some() {
                TurnControlStatus::Unconfirmed
            } else {
                TurnControlStatus::Pending
            };
            controls.message = Some(if controls.status == TurnControlStatus::Unconfirmed {
                "Delivery unconfirmed".into()
            } else {
                "Steering…".into()
            });
            return controls;
        }
        let Some(_) = self.snapshot.active_prompt.as_ref() else {
            controls.status = TurnControlStatus::Ready;
            controls.primary = Some(TurnControlAction {
                kind: TurnControlKind::Interrupt,
                command: interrupt,
            });
            return controls;
        };
        controls.status = TurnControlStatus::Ready;
        let mut primary = TurnControlAction {
            kind: TurnControlKind::Interrupt,
            command: interrupt,
        };
        if self.has_held_claude_turn() {
            controls.primary = Some(primary);
            return controls;
        }
        if let Some(head) = self.snapshot.queued_prompts.first() {
            let dispatch = self.snapshot.dispatches.get(&head.command_id);
            let can_steer = dispatch
                .filter(|dispatch| {
                    dispatch.state == RelayDispatchState::Queued
                        && self.mailbox_command_can_steer(&head.command_id, &dispatch.command)
                })
                .and_then(|dispatch| dispatch.command.prompt_blocks())
                .is_some_and(|prompt| {
                    !mj_core::acp::prompt_is_slash_command(&prompt)
                        && match self.steering_delivery_mode {
                            SteeringDeliveryMode::Acp | SteeringDeliveryMode::AcpWithMailbox => {
                                self.steering_supported != Some(false)
                            }
                            SteeringDeliveryMode::HookPostToolBatch => {
                                mj_core::acp::steering_text_context(&prompt).is_some()
                            }
                            SteeringDeliveryMode::HookTurnEnd => false,
                        }
                });
            primary = if can_steer {
                TurnControlAction {
                    kind: TurnControlKind::Steer,
                    command: mj_core::relay::dispatch_machine::queued_turn_target(
                        &self.snapshot,
                        true,
                    )
                    .expect("active prompt and queue head selected above"),
                }
            } else {
                controls.message = Some(match dispatch.map(|dispatch| &dispatch.command) {
                    Some(RelayCommand::SetConfig { .. }) => {
                        let settings = self
                            .snapshot
                            .queued_prompts
                            .iter()
                            .map_while(|queued| {
                                match &self.snapshot.dispatches.get(&queued.command_id)?.command {
                                    RelayCommand::SetConfig { key, value } => {
                                        Some(format!("{key}: {value}"))
                                    }
                                    _ => None,
                                }
                            })
                            .collect::<Vec<_>>()
                            .join(", ");
                        format!(
                            "Interrupts this turn to apply {settings} and queued input. Sub-agents continue."
                        )
                    }
                    _ => "Interrupts this turn to run queued input. Sub-agents continue.".into(),
                });
                TurnControlAction {
                    kind: TurnControlKind::ApplyQueued,
                    command: mj_core::relay::dispatch_machine::queued_turn_target(
                        &self.snapshot,
                        false,
                    )
                    .expect("active prompt and queue head selected above"),
                }
            };
        }
        controls.primary = Some(primary);
        controls
    }

    fn validate_turn_control(&self, command: &RelayCommand) -> Result<(), String> {
        match command {
            RelayCommand::DismissQuestion { question } => {
                if self
                    .snapshot
                    .open_request()
                    .map(|request| &request.question)
                    != Some(question)
                    || self.snapshot.active_prompt.is_some()
                    || self.snapshot.harness_turn.is_some()
                    || !self.snapshot.queued_prompts.is_empty()
                    || !self.snapshot.assessment_questions.is_empty()
                {
                    return Err(mj_core::relay::public_refusal::QUESTION_INACTIVE.into());
                }
            }
            RelayCommand::BeginCheckpoint {
                preserves_uncertain_steering: false,
                ..
            } if self
                .snapshot
                .steering
                .as_ref()
                .and_then(|s| s.uncertain_held_prompt())
                .is_some() =>
            {
                return Err(mj_core::relay::public_refusal::UNCERTAIN_STEERING.into());
            }
            RelayCommand::CancelTurnTarget { target } => {
                let current = self.resolve_turn_interrupt_target();
                let promoted = matches!((target, current.as_ref()),
                    (TurnInterruptTarget::QueuedRestart { command_id },
                     Some(TurnInterruptTarget::ActivePrompt { command_id: active }))
                    if command_id == active && is_restart_continuation(command_id));
                let promoted = promoted
                    || matches!((target, current.as_ref()),
                    (TurnInterruptTarget::CapacityRetry { command_id },
                     Some(TurnInterruptTarget::ActivePrompt { command_id: active }))
                    if command_id == active && mj_core::relay::is_capacity_retry_command(command_id));

                let held_claude_turn =
                    matches!(current, Some(TurnInterruptTarget::ActivePrompt { .. }))
                        && self.has_held_claude_turn();
                if held_claude_turn || (current.as_ref() != Some(target) && !promoted) {
                    return Err(mj_core::relay::public_refusal::TURN_CHANGED.into());
                }
            }
            RelayCommand::CancelTurnFor { active_prompt_id } => {
                if self.has_held_claude_turn()
                    || !matches!(self.resolve_turn_interrupt_target(),
                        Some(TurnInterruptTarget::ActivePrompt { command_id }) if command_id == *active_prompt_id)
                {
                    return Err(mj_core::relay::public_refusal::TURN_CHANGED.into());
                }
            }
            RelayCommand::Steer { .. } | RelayCommand::ApplyQueuedFor { .. } => {
                use mj_core::relay::dispatch_machine::{
                    DispatchEffect, DispatchEvent, DispatchMachine, step,
                };
                let controls = self.turn_controls();
                let mut machine = DispatchMachine::borrowed(&self.snapshot);
                if matches!(
                    step(
                        &mut machine,
                        DispatchEvent::ValidateSteer(Box::new(
                            mj_core::relay::dispatch_machine::SteerValidation {
                                command: command.clone(),
                                primary: controls.primary.map(|action| action.command),
                                interrupt: controls.interrupt,
                            }
                        ))
                    )
                    .pop(),
                    Some(DispatchEffect::SteerValid(true))
                ) {
                    return Ok(());
                }
                return Err(mj_core::relay::public_refusal::TURN_CHANGED.into());
            }
            RelayCommand::Cancel | RelayCommand::CancelTurn if self.turn_cancellation_pending() => {
                return Err(mj_core::relay::public_refusal::CANCEL_PENDING.into());
            }
            RelayCommand::ResolveSteering { steering_id } => {
                use mj_core::relay::dispatch_machine::{
                    DispatchEffect, DispatchEvent, DispatchMachine, step,
                };
                let mut machine = DispatchMachine::borrowed(&self.snapshot);
                let Some(DispatchEffect::SteerResolution(result)) = step(
                    &mut machine,
                    DispatchEvent::ResolveSteer {
                        steering_id: steering_id.clone(),
                    },
                )
                .pop() else {
                    unreachable!("steering resolution must be decided")
                };
                result.map_err(str::to_owned)?;
            }
            RelayCommand::RemoveQueuedPrompt { queued_command_id }
                if self.snapshot.steering.as_ref().is_some_and(|s| {
                    &s.queued_prompt_id == queued_command_id && s.holds_queue()
                }) && self.snapshot.active_prompt.is_some() =>
            {
                return Err(mj_core::relay::public_refusal::WAIT_REMOVE_PROMPT.into());
            }
            RelayCommand::ClearQueuedPrompts
                if self
                    .snapshot
                    .steering
                    .as_ref()
                    .is_some_and(|s| s.holds_queue())
                    && self.snapshot.active_prompt.is_some() =>
            {
                return Err(mj_core::relay::public_refusal::WAIT_CLEAR_QUEUE.into());
            }
            _ => {}
        }
        Ok(())
    }

    /// Queue a message from Mjolnir for this worker's own agent through the
    /// same mailbox that carries peer and sub-agent messages: it arrives at the
    /// agent's next tool boundary or turn start and never starts a turn.
    /// `key` must be unique among this session's messages.
    pub fn deliver_agent_message(&mut self, source: &str, key: &str, text: String) -> Result<()> {
        self.deliver_agent_mailbox_event(source, key, text, false)
    }

    pub fn deliver_agent_wake(&mut self, source: &str, key: &str, text: String) -> Result<()> {
        self.deliver_agent_mailbox_event(source, key, text, true)
    }

    fn deliver_agent_mailbox_event(
        &mut self,
        source: &str,
        key: &str,
        text: String,
        wake: bool,
    ) -> Result<()> {
        let event = mj_core::mailbox::MailboxEvent {
            key: key.to_owned(),
            source: source.to_owned(),
            wake,
            created_at_ms: u64::try_from(epoch_millis()).unwrap_or_default(),
            body: mj_core::mailbox::MailboxEventBody::PlainText { text },
        };
        self.submit_command(
            &format!("mailbox-{key}"),
            RelayCommand::DeliverMailboxEvent { event },
        )?
        .map(|_| ())
        .map_err(|error| anyhow!("queue agent message {key}: {error:?}"))
    }

    pub(super) fn submit_command(
        &mut self,
        command_id: &str,
        command: RelayCommand,
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        self.submit_command_inner(command_id, command, false)
    }

    fn quiesced_rejection(&self) -> Option<RelayProtocolError> {
        self.is_quiesced().then(|| {
            relay_protocol_error(
                RelayErrorCode::InvalidState,
                "relay session is quiescing",
                false,
                None,
            )
        })
    }

    fn verify_expected_store_id(&self, expected_store_id: &str) -> Option<RelayProtocolError> {
        if expected_store_id.trim().is_empty() {
            return Some(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "expected_store_id is required",
                false,
                None,
            ));
        }
        if self.snapshot.store_id.as_deref() != Some(expected_store_id) {
            return Some(relay_protocol_error(
                RelayErrorCode::InvalidState,
                format!(
                    "relay store_id mismatch: expected {expected_store_id}, actual {}",
                    self.snapshot.store_id.as_deref().unwrap_or("<none>")
                ),
                false,
                Some(RelayErrorDetail::StoreMismatch {
                    expected_store_id: expected_store_id.to_owned(),
                    actual_store_id: self.snapshot.store_id.clone(),
                }),
            ));
        }
        None
    }

    pub(super) fn hold_in_place_move_dispatch(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        if operation_id.trim().is_empty() {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "operation_id is required",
                false,
                None,
            )));
        }
        if let Some(error) = self.verify_expected_store_id(expected_store_id) {
            return Ok(Err(error));
        }
        if let Some(existing) = &self.snapshot.in_place_move_hold {
            if existing.operation_id == operation_id {
                return Ok(Ok(RelayResponsePayload::InPlaceMoveDispatchHeld {
                    captured_pending_command_ids: existing.captured_pending_command_ids.clone(),
                }));
            }
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                format!(
                    "dispatch is already held by in-place move operation {}",
                    existing.operation_id
                ),
                false,
                None,
            )));
        }
        if let Some(error) = self.quiesced_rejection() {
            return Ok(Err(error));
        }
        let captured_pending_command_ids: Vec<String> = self
            .snapshot
            .queued_prompts
            .iter()
            .map(|queued| queued.command_id.clone())
            .collect();
        self.snapshot.in_place_move_hold = Some(mj_core::relay::InPlaceMoveHold {
            reload_phase: None,
            operation_id: operation_id.to_owned(),
            captured_pending_command_ids: captured_pending_command_ids.clone(),
            harness_restarted: false,
        });
        self.persist_snapshot()?;
        Ok(Ok(RelayResponsePayload::InPlaceMoveDispatchHeld {
            captured_pending_command_ids,
        }))
    }

    pub(super) fn discard_held_move_commands(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        command_ids: &[String],
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        if let Some(error) = self.quiesced_rejection() {
            return Ok(Err(error));
        }
        if let Some(error) = self.verify_expected_store_id(expected_store_id) {
            return Ok(Err(error));
        }
        if self.in_place_harness_restart_in_flight.is_some() {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "cannot discard held commands while an in-place harness restart is in progress",
                true,
                None,
            )));
        }
        let captured = match &self.snapshot.in_place_move_hold {
            Some(hold) if hold.operation_id == operation_id => {
                hold.captured_pending_command_ids.clone()
            }
            Some(hold) => {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    format!(
                        "dispatch is held by a different in-place move operation {}",
                        hold.operation_id
                    ),
                    false,
                    None,
                )));
            }
            None => {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "no active in-place move dispatch hold",
                    false,
                    None,
                )));
            }
        };
        for command_id in command_ids {
            if !captured.iter().any(|id| id == command_id) {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidRequest,
                    format!(
                        "command {command_id} was not captured by in-place move hold {operation_id}"
                    ),
                    false,
                    None,
                )));
            }
        }
        for command_id in command_ids {
            if self
                .snapshot
                .queued_prompts
                .iter()
                .any(|queued| queued.command_id == *command_id)
            {
                self.record_command_rejected(
                    command_id,
                    mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                    "Discarded by in-place move",
                )?;
            }
        }
        Ok(Ok(RelayResponsePayload::HeldMoveCommandsDiscarded))
    }

    pub(super) fn submit_front_command(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        command_id: &str,
        command: RelayCommand,
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        if let Some(error) = self.verify_expected_store_id(expected_store_id) {
            return Ok(Err(error));
        }
        if self.in_place_harness_restart_in_flight.is_some() {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "cannot submit to front while an in-place harness restart is in progress",
                true,
                None,
            )));
        }
        match &self.snapshot.in_place_move_hold {
            Some(hold) if hold.operation_id == operation_id => {}
            Some(hold) => {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    format!(
                        "SubmitFront rejected: dispatch is held by a different in-place move operation {}",
                        hold.operation_id
                    ),
                    false,
                    None,
                )));
            }
            None => {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "SubmitFront requires an active in-place move dispatch hold",
                    false,
                    None,
                )));
            }
        }
        self.submit_command_inner(command_id, command, true)
    }

    pub(super) fn release_in_place_move_dispatch(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        expected_harness_restarted: Option<bool>,
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        if let Some(error) = self.quiesced_rejection() {
            return Ok(Err(error));
        }
        if let Some(error) = self.verify_expected_store_id(expected_store_id) {
            return Ok(Err(error));
        }
        if self.in_place_harness_restart_in_flight.is_some() {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "cannot release in-place move dispatch hold while an in-place harness restart is in progress",
                true,
                Some(RelayErrorDetail::ReloadInProgress {
                    operation_id: operation_id.to_owned(),
                }),
            )));
        }
        match &self.snapshot.in_place_move_hold {
            Some(hold) if hold.operation_id == operation_id => {
                use mj_core::relay::InPlaceReloadPhase;
                if matches!(hold.reload_phase, Some(InPlaceReloadPhase::Committed)) {
                    return Ok(Err(relay_protocol_error(
                        RelayErrorCode::InvalidState,
                        "cannot release in-place move dispatch hold while a committed harness reload is starting",
                        true,
                        Some(RelayErrorDetail::ReloadInProgress {
                            operation_id: operation_id.to_owned(),
                        }),
                    )));
                }
                if let Some(expected) = expected_harness_restarted {
                    if !expected
                        && let Some(InPlaceReloadPhase::FailedAfterCommit { message }) =
                            &hold.reload_phase
                    {
                        return Ok(Err(relay_protocol_error(
                            RelayErrorCode::Internal,
                            message.clone(),
                            false,
                            Some(RelayErrorDetail::ReloadFailedAfterCommit {
                                operation_id: operation_id.to_owned(),
                            }),
                        )));
                    }
                    let actual_restarted = hold.harness_restarted
                        || matches!(hold.reload_phase, Some(InPlaceReloadPhase::Started));
                    if actual_restarted != expected {
                        return Ok(Err(relay_protocol_error(
                            RelayErrorCode::InvalidState,
                            "in-place move harness reload state changed before releasing dispatch hold",
                            true,
                            None,
                        )));
                    }
                }
                self.snapshot.in_place_move_hold = None;
                self.persist_snapshot()?;
                self.promote_next_queued_command()?;
                Ok(Ok(RelayResponsePayload::InPlaceMoveDispatchReleased))
            }
            Some(hold) => Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                format!(
                    "dispatch is held by a different in-place move operation {}",
                    hold.operation_id
                ),
                false,
                None,
            ))),
            None => Ok(Ok(RelayResponsePayload::InPlaceMoveDispatchReleased)),
        }
    }

    pub(crate) fn admit_in_place_harness_restart(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
    ) -> std::result::Result<InPlaceHarnessRestartDecision, Box<RelayProtocolError>> {
        if let Some(error) = self.verify_expected_store_id(expected_store_id) {
            return Err(Box::new(error));
        }
        let Some(hold) = &self.snapshot.in_place_move_hold else {
            return Err(Box::new(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "RestartHarnessInPlace requires an active in-place move dispatch hold",
                false,
                None,
            )));
        };
        if hold.operation_id != operation_id {
            return Err(Box::new(relay_protocol_error(
                RelayErrorCode::InvalidState,
                format!(
                    "RestartHarnessInPlace rejected: dispatch is held by a different in-place move operation {}",
                    hold.operation_id
                ),
                false,
                None,
            )));
        }
        use mj_core::relay::InPlaceReloadPhase;
        match &hold.reload_phase {
            Some(InPlaceReloadPhase::Started) => {
                return Ok(InPlaceHarnessRestartDecision::AlreadyRestarted);
            }
            Some(InPlaceReloadPhase::Committed) => {
                return Err(Box::new(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "in-place harness reload already committed and is starting",
                    true,
                    Some(RelayErrorDetail::ReloadInProgress {
                        operation_id: operation_id.to_owned(),
                    }),
                )));
            }
            Some(InPlaceReloadPhase::FailedAfterCommit { message }) => {
                return Err(Box::new(relay_protocol_error(
                    RelayErrorCode::Internal,
                    message.clone(),
                    false,
                    Some(RelayErrorDetail::ReloadFailedAfterCommit {
                        operation_id: operation_id.to_owned(),
                    }),
                )));
            }
            None => (),
        }
        if self.in_place_harness_restart_in_flight.is_some() {
            return Err(Box::new(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "an in-place harness restart is already in progress",
                true,
                Some(RelayErrorDetail::ReloadInProgress {
                    operation_id: operation_id.to_owned(),
                }),
            )));
        }
        if hold.harness_restarted {
            return Ok(InPlaceHarnessRestartDecision::AlreadyRestarted);
        }
        if let Some(error) = self.quiesced_rejection() {
            return Err(Box::new(error));
        }
        if self.turn_in_progress() || self.effectful_command_in_progress() {
            return Err(Box::new(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "cannot restart harness in place while a turn or effectful command is in progress",
                true,
                None,
            )));
        }
        self.in_place_harness_restart_in_flight = Some(operation_id.to_owned());
        Ok(InPlaceHarnessRestartDecision::Proceed)
    }

    #[cfg(unix)]
    pub(crate) fn cancel_in_place_harness_restart(&mut self, operation_id: &str) {
        if self.in_place_harness_restart_in_flight.as_deref() == Some(operation_id) {
            self.in_place_harness_restart_in_flight = None;
        }
    }

    pub(crate) fn mark_in_place_harness_restarted(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
    ) -> Result<()> {
        anyhow::ensure!(
            self.snapshot.store_id.as_deref() == Some(expected_store_id),
            "relay store_id changed before completing in-place harness restart for {operation_id}"
        );
        anyhow::ensure!(
            self.in_place_harness_restart_in_flight.as_deref() == Some(operation_id),
            "in-place harness restart for {operation_id} is no longer in flight"
        );
        let Some(hold) = self.snapshot.in_place_move_hold.as_mut() else {
            bail!(
                "in-place move dispatch hold disappeared before completing harness restart for {operation_id}"
            );
        };
        anyhow::ensure!(
            hold.operation_id == operation_id,
            "in-place move dispatch hold owner changed to {} before completing harness restart for {operation_id}",
            hold.operation_id
        );
        hold.harness_restarted = true;
        hold.reload_phase = Some(mj_core::relay::InPlaceReloadPhase::Started);
        self.persist_snapshot()?;
        self.in_place_harness_restart_in_flight = None;
        Ok(())
    }

    #[cfg(unix)]
    pub(crate) fn reconcile_committed_reload(&mut self, operation_id: &str) -> Result<()> {
        if let Some(hold) = self.snapshot.in_place_move_hold.as_mut()
            && hold.operation_id == operation_id
            && hold.reload_phase.is_none()
            && !hold.harness_restarted
        {
            hold.reload_phase = Some(mj_core::relay::InPlaceReloadPhase::Committed);
            self.persist_snapshot()?;
        }
        Ok(())
    }

    #[cfg(unix)]
    pub(crate) fn finish_committed_reload(&mut self) -> Result<()> {
        if let Some((operation, store)) = self.committed_reload_operation() {
            self.set_reload_phase(
                &operation,
                &store,
                mj_core::relay::InPlaceReloadPhase::Started,
            )?;
        }
        Ok(())
    }

    #[cfg(unix)]
    pub(crate) fn committed_reload_operation(&self) -> Option<(String, String)> {
        let hold = self.snapshot.in_place_move_hold.as_ref()?;
        matches!(
            hold.reload_phase,
            Some(mj_core::relay::InPlaceReloadPhase::Committed)
        )
        .then(|| {
            (
                hold.operation_id.clone(),
                self.snapshot.store_id.clone().expect("held store"),
            )
        })
    }

    #[cfg(unix)]
    pub(crate) fn failed_after_commit_reload_message(&self) -> Option<String> {
        match &self.snapshot.in_place_move_hold.as_ref()?.reload_phase {
            Some(mj_core::relay::InPlaceReloadPhase::FailedAfterCommit { message }) => {
                Some(message.clone())
            }
            _ => None,
        }
    }

    pub(crate) fn mark_in_place_harness_committed(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
    ) -> Result<()> {
        self.set_reload_phase(
            operation_id,
            expected_store_id,
            mj_core::relay::InPlaceReloadPhase::Committed,
        )
    }

    pub(crate) fn mark_in_place_harness_failed_after_commit(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        message: String,
    ) -> Result<()> {
        self.set_reload_phase(
            operation_id,
            expected_store_id,
            mj_core::relay::InPlaceReloadPhase::FailedAfterCommit { message },
        )
    }

    fn set_reload_phase(
        &mut self,
        operation_id: &str,
        expected_store_id: &str,
        phase: mj_core::relay::InPlaceReloadPhase,
    ) -> Result<()> {
        anyhow::ensure!(
            self.snapshot.store_id.as_deref() == Some(expected_store_id),
            "reload store identity changed"
        );
        let hold = self
            .snapshot
            .in_place_move_hold
            .as_mut()
            .context("reload hold disappeared")?;
        anyhow::ensure!(
            hold.operation_id == operation_id,
            "reload hold owner changed"
        );
        if matches!(phase, mj_core::relay::InPlaceReloadPhase::Started) {
            hold.harness_restarted = true;
        }
        hold.reload_phase = Some(phase);
        self.persist_snapshot()
    }

    pub fn submit_peer_mailbox(
        &mut self,
        command_id: &str,
        event: mj_core::mailbox::MailboxEvent,
        after_event_keys: &[String],
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        // An idempotent retry (for example after a lost ACK) of an already
        // accepted command or mailbox key must return Accepted even if the
        // target subsequently entered a barrier, hold, or closing state.
        let already_accepted = self.snapshot.handled_commands.contains_key(command_id)
            || self
                .snapshot
                .pending_mailbox_events
                .iter()
                .any(|existing| existing.key == event.key)
            || self
                .snapshot
                .delivered_mailbox_event_keys
                .contains_key(&event.key)
            || self
                .snapshot
                .mailbox_hook_lease
                .iter()
                .flat_map(|lease| &lease.events)
                .any(|existing| existing.key == event.key);
        if !already_accepted {
            if self.is_quiesced()
                || self.checkpoint_only
                || !matches!(
                    self.snapshot.execution,
                    RelayExecutionState::Idle | RelayExecutionState::Running
                )
                || self.pending_close_barrier_id().is_some()
                || self.snapshot.clear_context_in_progress()
            {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "worker cannot receive peer mailbox events",
                    false,
                    None,
                )));
            }
            if self.snapshot.checkpoint_barrier.is_some()
                || self.snapshot.in_place_move_hold.is_some()
                || after_event_keys.iter().any(|key| {
                    !self
                        .snapshot
                        .pending_mailbox_events
                        .iter()
                        .any(|event| &event.key == key)
                        && !self.snapshot.delivered_mailbox_event_keys.contains_key(key)
                        && !self
                            .snapshot
                            .mailbox_hook_lease
                            .iter()
                            .flat_map(|lease| &lease.events)
                            .any(|event| &event.key == key)
                        && !self
                            .snapshot
                            .handled_commands
                            .contains_key(&mj_core::mailbox::mailbox_command_id(key))
                })
            {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "worker is held or an earlier mailbox event has not arrived",
                    true,
                    None,
                )));
            }
            if event.body.minimum_relay_protocol() > RELAY_PROTOCOL_VERSION {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidRequest,
                    "mailbox event requires a newer relay protocol",
                    false,
                    None,
                )));
            }
        }
        match self.submit_command_inner(
            command_id,
            RelayCommand::DeliverMailboxEvent { event },
            false,
        )? {
            Ok(RelayResponsePayload::Accepted { ordinal, .. }) => {
                Ok(Ok(RelayResponsePayload::PeerMailboxAccepted {
                    command_id: command_id.to_owned(),
                    ordinal,
                    mailbox_delivery: self.operational_state().mailbox_delivery,
                }))
            }
            Ok(other) => anyhow::bail!("unexpected mailbox submit response: {other:?}"),
            Err(error) => Ok(Err(error)),
        }
    }

    fn submit_command_inner(
        &mut self,
        command_id: &str,
        command: RelayCommand,
        insert_at_front: bool,
    ) -> Result<std::result::Result<RelayResponsePayload, RelayProtocolError>> {
        // Normalize context commands for identity without rejecting a retry:
        // its original acceptance predates today's validation rules.
        let (normalized, invalid_context) = if let RelayCommand::Prompt { prompt } = &command {
            if let Some((maintenance, args)) = mj_core::acp::context_command(prompt) {
                let invalid = prompt.len() != 1
                    || (maintenance == mj_core::acp::ContextCommand::Clear && !args.is_empty())
                    || (maintenance == mj_core::acp::ContextCommand::Compact
                        && !args.is_empty()
                        && self.verdict_harness == Some(mj_core::config::HarnessKind::Codex));
                let normalized = if maintenance == mj_core::acp::ContextCommand::Clear {
                    RelayCommand::ClearContext
                } else {
                    RelayCommand::Prompt {
                        prompt: vec![agent_client_protocol::v1::schema::ContentBlock::from(
                            if args.is_empty() {
                                "/compact".to_owned()
                            } else {
                                format!("/compact {args}")
                            },
                        )],
                    }
                };
                ((!invalid).then_some(normalized), invalid)
            } else {
                (None, false)
            }
        } else {
            (None, false)
        };
        use mj_core::relay::dispatch_machine::{
            DispatchEffect, DispatchEvent, DispatchMachine, SubmitResult, step,
        };
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let mut effects = step(
            &mut machine,
            DispatchEvent::Submit {
                command_id: command_id.to_owned(),
                command: normalized.as_ref().unwrap_or(&command).clone(),
            },
        );
        let Some(DispatchEffect::Reply(result)) = effects.pop() else {
            unreachable!("submit decision must reply");
        };
        match result? {
            SubmitResult::Conflict => {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidRequest,
                    "command ID was already used for a different command",
                    false,
                    None,
                )));
            }
            SubmitResult::Duplicate(accepted_ordinal) => {
                // Resume relay-local work if a previous commit reported an error.
                if !self.is_quiesced()
                    && (normalized.as_ref().unwrap_or(&command).is_relay_local()
                        || self.is_relay_local_interrupt(command_id))
                {
                    self.finish_relay_local_command(command_id)?;
                }
                return Ok(Ok(RelayResponsePayload::Accepted {
                    command_id: command_id.to_owned(),
                    ordinal: accepted_ordinal,
                }));
            }
            SubmitResult::New => {}
        }
        if let RelayCommand::DeliverMailboxEvent { event } = &command
            && (self
                .snapshot
                .pending_mailbox_events
                .iter()
                .any(|pending| pending.key == event.key)
                || self
                    .snapshot
                    .delivered_mailbox_event_keys
                    .contains_key(&event.key)
                || self
                    .snapshot
                    .mailbox_hook_lease
                    .as_ref()
                    .is_some_and(|lease| lease.events.iter().any(|leased| leased.key == event.key)))
        {
            // A producer may retry after losing the ACK, or independently
            // submit the same event under a fresh command ID. Pending events
            // are always deduplicated; delivered keys cover the retry window.
            return Ok(Ok(RelayResponsePayload::Accepted {
                command_id: command_id.to_owned(),
                ordinal: self.snapshot.latest_ordinal,
            }));
        }
        if let Some(error) = self.quiesced_rejection() {
            return Ok(Err(error));
        }
        if let Err(error) =
            ensure_serialized_budget(&command, RELAY_COMMAND_BYTE_BUDGET, "relay command")
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                error.to_string(),
                false,
                None,
            )));
        }
        if !mj_core::continuation::valid_command_id(command_id) {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "invalid command ID",
                false,
                None,
            )));
        }
        // A wake is known by its ID wherever its type is gone: restored from a
        // checkpoint or replayed, it is a plain prompt under its wake ID. So a
        // wake needs that ID, and that ID names only a wake or such a prompt.
        let wake_id = mj_core::continuation::carries_mailbox_wake(command_id);
        let misnamed = match &command {
            RelayCommand::MailboxWake { .. } => !wake_id,
            RelayCommand::Prompt { .. } => false,
            _ => wake_id,
        };
        if misnamed {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "a mailbox-wake command ID names only a mailbox wake or the prompt it was saved as",
                false,
                None,
            )));
        }
        if invalid_context {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "This context command does not support these arguments or attachments",
                false,
                None,
            )));
        }
        let command = normalized.unwrap_or(command);
        if self.snapshot.clear_context_in_progress() {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "Context is being cleared; wait for the new conversation",
                false,
                None,
            )));
        }
        if let RelayCommand::InstallPromptContext { text } = &command
            && (text.trim().is_empty()
                || self.snapshot.active_prompt.is_some()
                || self
                    .snapshot
                    .pending_prompt_context
                    .as_ref()
                    .is_some_and(|context| context.attached_command_id.is_some()))
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "cannot install empty prompt context or replace context attached to an active prompt",
                false,
                None,
            )));
        }
        if matches!(command, RelayCommand::ClearContext) {
            if !self.supports_clear_context() {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "This harness does not support /clear",
                    false,
                    None,
                )));
            }
            if self.snapshot.native_session_id.is_none()
                || self.snapshot.execution != RelayExecutionState::Idle
                || self.unfinished_dispatch()
                || !self.snapshot.queued_prompts.is_empty()
                || self.snapshot.goal.running()
                || self.snapshot.goal.active()
                || self.snapshot.goal.pending_resume.is_some()
                || self.snapshot.goal.decision.is_some()
                || self.snapshot.harness_turn.is_some()
                || !self.snapshot.active_user_shells.is_empty()
                || !self.background_commands().is_empty()
                || self.native_agent_count() > 0
                || self.snapshot.checkpoint_barrier.is_some()
                || self.snapshot.capacity_retry.is_some()
            {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "/clear requires an idle session with no queued or background work; finish or cancel that work first",
                    false,
                    None,
                )));
            }
        }
        if let RelayCommand::Prompt { prompt } = &command {
            let verified = (|| -> Result<()> {
                let store = mj_core::attachment::AttachmentStore::worker(&self.root);
                for reference in mj_core::attachment::references(prompt)? {
                    store.read(&reference)?;
                }
                for reference in mj_core::attachment::file_references(prompt)? {
                    store.read_file(&reference)?;
                }
                Ok(())
            })();
            if let Err(error) = verified {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidRequest,
                    error.to_string(),
                    false,
                    None,
                )));
            }
        }
        let pending_close_barrier = self.pending_close_barrier_id().map(str::to_owned);
        let completes_pending_close = pending_close_barrier.as_deref().is_some_and(|barrier| {
            matches!(
                &command,
                RelayCommand::CompleteCheckpoint { barrier_command_id }
                    if barrier_command_id == barrier
            )
        });
        if pending_close_barrier.is_some() && !completes_pending_close {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "relay session is sealed for close",
                false,
                None,
            )));
        }
        if matches!(
            self.snapshot.execution,
            RelayExecutionState::Closing | RelayExecutionState::Closed
        ) && !completes_pending_close
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "relay session is closing",
                false,
                None,
            )));
        }
        if let RelayCommand::Prompt { prompt } = &command
            && prompt.is_empty()
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "prompt is empty",
                false,
                None,
            )));
        }
        if let RelayCommand::RunUserShell { command } = &command
            && command.trim().is_empty()
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "shell command is empty",
                false,
                None,
            )));
        }
        if let RelayCommand::CancelUserShell { shell_command_id } = &command
            && !self
                .snapshot
                .active_user_shells
                .contains_key(shell_command_id)
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "there is no active shell command with that ID",
                false,
                None,
            )));
        }
        if let RelayCommand::SetConfig { key, value } = &command
            && (key.trim().is_empty() || value.trim().is_empty())
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "configuration key and value are required",
                false,
                None,
            )));
        }
        if let RelayCommand::RecordNotice { text } = &command
            && text.trim().is_empty()
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "notice text is required",
                false,
                None,
            )));
        }
        if let RelayCommand::DeliverMailboxEvent { event } = &command
            && (event.key.trim().is_empty()
                || event.key.len() > 1024
                || event.source.trim().is_empty()
                || !event.has_renderable_content())
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "mailbox event key, source, and content are required",
                false,
                None,
            )));
        }
        if let RelayCommand::DeliverMailboxEvent { event } = &command {
            let mut pending = self.snapshot.pending_mailbox_events.clone();
            if let Some(lease) = &self.snapshot.mailbox_hook_lease {
                pending.extend(lease.events.iter().cloned());
            }
            pending.push(event.clone());
            if ensure_serialized_budget(
                &pending,
                RELAY_MAILBOX_BYTE_BUDGET,
                "pending mailbox events",
            )
            .is_err()
            {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidRequest,
                    "session mailbox is full; deliver pending events before adding another",
                    false,
                    None,
                )));
            }
        }
        if let RelayCommand::MailboxWake { events } = &command {
            let partition = self
                .is_codex()
                .then(|| {
                    events
                        .first()
                        .map(mj_core::mailbox::MailboxEvent::is_parent_message)
                })
                .flatten();
            if !events.iter().any(|event| event.wake)
                || !self.pending_mailbox_partition(partition).eq(events)
            {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "mailbox wake must carry all pending events of its partition, including a waking event",
                    false,
                    None,
                )));
            }
        }
        // A late cancellation must not advance the checkpoint cursor or leave
        // a cancellation queued for a future turn after the barrier releases.
        if matches!(
            command,
            RelayCommand::CancelTurn | RelayCommand::GoalControl { .. }
        ) && self.snapshot.checkpoint_barrier.is_some()
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "the checkpoint barrier is already admitted",
                false,
                None,
            )));
        }
        // Mail changes what the agent sees, so it cannot slide into a cut that
        // is already being captured. The daemon's durable outbox owns the
        // event and retries this same command after the barrier ends, or after
        // a close resumes the session: the cut stays exactly what the barrier
        // made, and the agent still receives the message once. This is the one
        // serialized decision point for mailbox delivery and checkpoint cuts;
        // a checkpoint's own project-memory notice is enqueued while its
        // barrier is admitted and must be deferred by this refusal.
        if matches!(command, RelayCommand::DeliverMailboxEvent { .. })
            && (self.snapshot.checkpoint_barrier.is_some() || self.pending_checkpoint_barrier())
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "the checkpoint barrier is already admitted; deliver mailbox events after it",
                true,
                None,
            )));
        }
        if let Err(message) = self
            .snapshot
            .validate_notification_command(&command)
            .map_err(str::to_owned)
            .and_then(|()| self.validate_turn_control(&command))
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                message,
                false,
                None,
            )));
        }
        // Claude and Antigravity can cancel a cycle they started on their own.
        // Codex native goals have their own controls. An in-flight native
        // resume is also cancellable without a prompt.
        let cancellable_harness_turn = matches!(
            self.harness_turns,
            HarnessTurnPolicy::ClaudeAdapter | HarnessTurnPolicy::Antigravity
        ) && self.snapshot.harness_turn.is_some();
        if let RelayCommand::Cancel = command
            && self
                .snapshot
                .continuation
                .quota_recovery
                .as_ref()
                .is_none_or(|r| r.submitted)
            && self.snapshot.active_prompt.is_none()
            && !self
                .snapshot
                .dispatches
                .values()
                .any(Self::goal_resume_in_flight)
            && !cancellable_harness_turn
            && self
                .snapshot
                .capacity_retry
                .as_ref()
                .is_none_or(|r| r.submitted)
        {
            let message = if self.snapshot.harness_turn.is_some() {
                "the agent is working on its own after a background task; there is no prompt to cancel"
            } else {
                "there is no active prompt to cancel"
            };
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                message,
                false,
                None,
            )));
        }
        if let RelayCommand::RemoveQueuedPrompt { queued_command_id } = &command
            && !self
                .snapshot
                .queued_prompts
                .iter()
                .any(|queued| queued.command_id == *queued_command_id)
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidRequest,
                "unknown queued prompt",
                false,
                None,
            )));
        }
        if let RelayCommand::CompleteCheckpoint { barrier_command_id }
        | RelayCommand::ReleaseCheckpoint { barrier_command_id } = &command
            && (self.snapshot.checkpoint_barrier.as_deref() != Some(barrier_command_id)
                || self.snapshot.checkpoint_ready_through.is_none())
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "checkpoint barrier is not active",
                false,
                None,
            )));
        }
        if matches!(
            &command,
            RelayCommand::AdvanceRecoveryFloor { .. }
                | RelayCommand::Close { .. }
                | RelayCommand::SetQuotaRecovery { .. }
                | RelayCommand::ResumeAfterQuota { .. }
                | RelayCommand::SeedAssessmentContext { .. }
        ) {
            self.flush_pending_text_chunk()?;
        }
        if let RelayCommand::AdvanceRecoveryFloor { through } = &command
            && let Some(message) = self.recovery_floor_rejection(through)?
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                message,
                false,
                None,
            )));
        }
        if let RelayCommand::Close {
            barrier_command_id,
            expected,
        } = &command
            && let Some(message) = self.close_cut_refusal(barrier_command_id, expected)
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                message,
                false,
                None,
            )));
        }

        if self.checkpoint_only
            && !command.is_relay_local()
            && !matches!(
                command,
                RelayCommand::BeginCheckpoint { .. } | RelayCommand::Close { .. }
            )
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "session is being preserved for Move; resume it to run commands",
                false,
                None,
            )));
        }
        if self.snapshot.managed_subagent && matches!(command, RelayCommand::Prompt { .. }) {
            let producer = mj_core::continuation::GeneratedPrompt::QuotaRetry;
            let ordinal_retry = producer.retry_ordinal(command_id);
            let active_move_retry = insert_at_front
                && self
                    .snapshot
                    .in_place_move_hold
                    .as_ref()
                    .is_some_and(|hold| producer.command_id(&hold.operation_id) == command_id);
            let continuation = &self.snapshot.continuation;
            let ordinal_invalid = ordinal_retry.is_some_and(|ordinal| {
                !self.snapshot.assessment.as_ref().is_some_and(|assessment| {
                    assessment.completed_ordinal == ordinal
                        && !self.turn_handed_back(&assessment.turn_id)
                        && continuation.user_command_id.as_ref().is_some_and(|user| {
                            self.quota_recovery_admissible_with_queue(
                                user,
                                &assessment.turn_id,
                                insert_at_front && self.snapshot.in_place_move_hold.is_some(),
                            )
                        })
                })
            });
            let move_handed_back = active_move_retry
                && (self
                    .snapshot
                    .assessment
                    .as_ref()
                    .is_some_and(|assessment| self.turn_handed_back(&assessment.turn_id))
                    || continuation
                        .completed_command_id
                        .as_deref()
                        .is_some_and(|completed| self.turn_handed_back(completed)));
            if ordinal_invalid || move_handed_back {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidRequest,
                    "the child quota continuation no longer matches its completed turn",
                    false,
                    None,
                )));
            }
        }
        if let RelayCommand::SetQuotaRecovery { expected, recovery } = &command {
            let valid = expected.ordinal == self.snapshot.latest_ordinal
                && expected.digest == self.snapshot.latest_digest
                && recovery.as_ref().is_none_or(|r| {
                    self.quota_recovery_admissible(&r.user_command_id, &r.completed_command_id)
                        && (r.retry_at_ms.is_none()
                            || !self.turn_handed_back(&r.completed_command_id))
                        && !r.submitted
                        && r.notice.len() <= 4096
                        && !r.profile_id.is_empty()
                        && match (r.reset_at_ms, r.retry_at_ms) {
                            (Some(reset), Some(retry)) => reset.checked_add(60_000) == Some(retry),
                            (None, None) => true,
                            _ => false,
                        }
                });
            if !valid {
                tracing::info!(command_id, expected_ordinal = expected.ordinal, expected_digest = %expected.digest, actual_ordinal = self.snapshot.latest_ordinal, actual_digest = %self.snapshot.latest_digest, "quota recovery evidence is stale");
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "quota recovery evidence is stale",
                    false,
                    None,
                )));
            }
        }
        if let RelayCommand::GoalControl { action } = &command
            && mj_core::continuation::is_quota_goal_resume(command_id)
        {
            let valid = *action == mj_core::goal::GoalControlAction::Resume
                && self.snapshot.goal.resumable_after_quota()
                && mj_core::activity::can_submit(&self.activity_facts())
                && self
                    .snapshot
                    .continuation
                    .quota_recovery
                    .as_ref()
                    .is_some_and(|r| {
                        !r.submitted
                            && !self.turn_handed_back(&r.completed_command_id)
                            && r.retry_at_ms
                                .is_some_and(|deadline| deadline <= epoch_millis())
                            && self.quota_recovery_admissible(
                                &r.user_command_id,
                                &r.completed_command_id,
                            )
                    });
            if !valid {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "quota goal resume is not due or its goal changed",
                    false,
                    None,
                )));
            }
        }
        if let RelayCommand::ResumeAfterQuota {
            expected,
            completed_command_id,
        } = &command
        {
            let valid = expected.ordinal == self.snapshot.latest_ordinal
                && expected.digest == self.snapshot.latest_digest
                && self
                    .snapshot
                    .continuation
                    .quota_recovery
                    .as_ref()
                    .is_some_and(|r| {
                        !r.submitted
                            && !self.turn_handed_back(completed_command_id)
                            && r.completed_command_id == *completed_command_id
                            && r.retry_at_ms
                                .is_some_and(|deadline| deadline <= epoch_millis())
                            && mj_core::activity::can_submit(&self.activity_facts())
                            && self
                                .quota_recovery_admissible(&r.user_command_id, completed_command_id)
                    });
            if !valid {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "quota recovery is not due or its evidence changed",
                    false,
                    None,
                )));
            }
        }
        if let RelayCommand::HandbackReminder {
            completed_command_id,
            completed_ordinal,
            ..
        }
        | RelayCommand::HoldFollowUp {
            completed_command_id,
            completed_ordinal,
            ..
        } = &command
        {
            let current = self.snapshot.turn_completion.as_ref().is_some_and(|turn| {
                turn.command_id == *completed_command_id
                    && turn.completed_ordinal == *completed_ordinal
            });
            if !current
                || self
                    .snapshot
                    .latest_prompt_accepted_ordinal
                    .is_some_and(|ordinal| ordinal >= *completed_ordinal)
                || self
                    .snapshot
                    .last_harness_turn_started_ordinal
                    .is_some_and(|ordinal| ordinal > *completed_ordinal)
                || self
                    .snapshot
                    .native_session_opened_ordinal
                    .is_some_and(|ordinal| ordinal > *completed_ordinal)
                || self.snapshot.active_prompt.is_some()
                || !self.snapshot.queued_prompts.is_empty()
            {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "handback reminder or hold follow-up completion is stale or the worker has accepted newer input",
                    false,
                    None,
                )));
            }
            // The completion is still current. A processes-exited wake also
            // waits while the harness may be about to start a turn of its own:
            // admitting it now would either be deferred behind that turn or,
            // once the turn exists, make this completion permanently stale.
            // Together with the ordinary availability blockers this is
            // retryable, so the daemon keeps the hold and retries the same id.
            let facts = self.activity_facts();
            let imminent_turn =
                matches!(
                    &command,
                    RelayCommand::HoldFollowUp {
                        kind: mj_core::subagent::HoldFollowUpKind::ProcessesExited,
                        ..
                    }
                ) && mj_core::activity::turn_imminent(&facts, mj_core::clock::epoch_millis());
            if imminent_turn
                || !mj_core::activity::can_submit(&facts)
                || self.pending_close_barrier_id().is_some()
            {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "the worker cannot take a prompt right now",
                    true,
                    None,
                )));
            }
        }
        // Legacy: automatic continuation was removed (#1532). Journals still
        // replay the command, but a live one is never accepted.
        if matches!(&command, RelayCommand::ContinueAuthorizedWork { .. }) {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "automatic continuation is no longer supported",
                false,
                None,
            )));
        }
        if let RelayCommand::SeedAssessmentContext { expected, context } = &command
            && (expected.ordinal != self.snapshot.latest_ordinal
                || expected.digest != self.snapshot.latest_digest
                || context.evidence().validate().is_err())
        {
            return Ok(Err(relay_protocol_error(
                RelayErrorCode::InvalidState,
                "assessment context frontier changed or evidence is invalid",
                false,
                None,
            )));
        }
        let created_at_ms = epoch_millis();
        let observation = RelayObservation::CommandQueued {
            command_id: command_id.to_owned(),
            command: command.clone(),
            created_at_ms,
            insert_at_front,
        };
        self.prepare_journal_append(Some(command_id), &observation)?;
        let accepted_ordinal = match self
            .append_relay_event_after_checkpoint_hold(Some(command_id), observation)
        {
            Ok(ordinal) => ordinal,
            Err(error) if error.is::<RelayBudgetExceeded>() => {
                return Ok(Err(relay_protocol_error(
                    RelayErrorCode::InvalidState,
                    "The session queue is full. Wait for queued prompts to run or remove queued input, then try again.",
                    false,
                    None,
                )));
            }
            Err(error) => return Err(error),
        };

        if command.is_relay_local() || self.is_relay_local_interrupt(command_id) {
            self.finish_relay_local_command(command_id)?;
        }
        self.promote_next_queued_command()?;
        Ok(Ok(RelayResponsePayload::Accepted {
            command_id: command_id.to_owned(),
            ordinal: accepted_ordinal,
        }))
    }

    /// Why a recovery floor move must be refused, or `None` when it is valid.
    ///
    /// Journal garbage collection retains history through this ordinal, so a
    /// cursor off this relay's own event chain would discard events that no
    /// installed archive covers. The floor therefore only moves forward, only
    /// within the durable frontier, and only to a matching digest.
    fn recovery_floor_rejection(&self, through: &RelayCursor) -> Result<Option<String>> {
        if through.ordinal > self.snapshot.latest_ordinal {
            return Ok(Some(format!(
                "recovery floor {} is ahead of the relay frontier {}",
                through.ordinal, self.snapshot.latest_ordinal
            )));
        }
        if through.ordinal < self.snapshot.recovery_floor_ordinal {
            return Ok(Some(format!(
                "recovery floor {} is behind the current floor {}",
                through.ordinal, self.snapshot.recovery_floor_ordinal
            )));
        }
        if validate_relay_digest(&through.digest, "recovery floor digest").is_err() {
            return Ok(Some("recovery floor digest is malformed".to_owned()));
        }
        let Some(expected) = self.digest_at(through.ordinal)? else {
            return Ok(Some(format!(
                "relay digest is unavailable at event {}",
                through.ordinal
            )));
        };
        if through.digest != expected {
            return Ok(Some(format!(
                "recovery floor digest does not match the relay event chain at event {}",
                through.ordinal
            )));
        }
        Ok(None)
    }

    // The durable target survives until the control completes, including
    // a restart after the queued prompt was already terminalized.
    fn is_queued_recovery_cancel(&self, command_id: &str) -> bool {
        self.snapshot.active_prompt.is_none()
            && self
                .snapshot
                .cancelling_prompt_id
                .as_deref()
                .is_some_and(is_restart_continuation)
            && self
                .snapshot
                .dispatches
                .get(command_id)
                .is_some_and(|dispatch| match &dispatch.command {
                    RelayCommand::CancelTurn => true,
                    RelayCommand::CancelTurnTarget {
                        target: TurnInterruptTarget::QueuedRestart { command_id },
                    } => self.snapshot.cancelling_prompt_id.as_ref() == Some(command_id),
                    _ => false,
                })
    }

    pub(super) fn is_relay_local_interrupt(&self, command_id: &str) -> bool {
        self.is_queued_recovery_cancel(command_id)
            || self
                .snapshot
                .dispatches
                .get(command_id)
                .is_some_and(|dispatch| match &dispatch.command {
                    RelayCommand::CancelTurnTarget {
                        target: TurnInterruptTarget::CapacityRetry { command_id },
                    } => {
                        // An armed retry has no accepted prompt receipt. If it
                        // promoted before cancellation, its dispatch is owned by ACP.
                        !self.snapshot.handled_commands.contains_key(command_id)
                    }
                    RelayCommand::CancelTurnTarget {
                        target: TurnInterruptTarget::QuotaRecovery { .. },
                    } => true,
                    _ => false,
                })
    }

    /// Finish a relay-local command from its durable dispatch record. This is
    /// deliberately restartable: every intermediate mutation is an event, so
    /// reopening the relay can resume after any append without duplicating or
    /// skipping the remaining queue transition.
    pub(super) fn finish_relay_local_command(&mut self, command_id: &str) -> Result<()> {
        if let Some(handled) = self.snapshot.handled_commands.get(command_id)
            && handled.terminal_ordinal.is_some()
        {
            if handled.outcome.is_some()
                && handled
                    .terminal_identity
                    .as_ref()
                    .is_some_and(|identity| identity.releases_history)
            {
                self.garbage_collect_relay_history()?;
            }
            return Ok(());
        }
        if self.is_queued_recovery_cancel(command_id) {
            let target = self
                .snapshot
                .cancelling_prompt_id
                .clone()
                .expect("cancel target exists");
            if self.snapshot.handled_commands[&target]
                .terminal_ordinal
                .is_none()
            {
                self.record_command_interrupted(
                    &target,
                    mj_core::event_outcome::OutcomeReason::RequestedCancellation,
                    "User cancelled queued restart recovery",
                )?;
            }
        }
        if self.is_relay_local_interrupt(command_id) {
            self.append_relay_event(
                Some(command_id),
                RelayObservation::CommandCompleted {
                    command_id: command_id.to_owned(),
                    command: Some(RelayCommandKind::CancelTurn),
                    barrier_command_id: None,
                    outcome: RelayCommandOutcome::Cancelled,
                },
            )?;
            return Ok(());
        }
        let dispatch = self
            .snapshot
            .dispatches
            .get(command_id)
            .with_context(|| format!("unknown relay-local command {command_id}"))?;
        if !dispatch.command.is_relay_local() {
            bail!("command {command_id} is not relay-local");
        }
        let command = dispatch.command.clone();
        let state = dispatch.state;
        // Recorded before the command starts, and unguarded by dispatch state:
        // a retry that repeats this append is harmless because the projection
        // keys the transcript line on this command, not on the event ordinal.
        if let Some(message) = match &command {
            RelayCommand::RecordNotice { text } => Some(text.clone()),
            RelayCommand::SetQuotaRecovery {
                recovery: Some(recovery),
                ..
            } => Some(recovery.notice.clone()),
            _ => None,
        } {
            self.append_relay_event(Some(command_id), RelayObservation::Notice { message })?;
        }
        if state == RelayDispatchState::Queued {
            self.append_relay_event(
                Some(command_id),
                RelayObservation::CommandStarted {
                    command_id: command_id.to_owned(),
                    started_at_ms: epoch_millis(),
                },
            )?;
        }

        let removed_command_ids = match &command {
            RelayCommand::RecordLocalHandback { handback } => {
                if let Some(assessment) = self.snapshot.assessment.as_ref()
                    && handback.answers(&assessment.turn_id)
                {
                    let move_retry = self.snapshot.in_place_move_hold.as_ref().map(|hold| {
                        mj_core::continuation::GeneratedPrompt::QuotaRetry
                            .command_id(&hold.operation_id)
                    });
                    self.snapshot
                        .queued_prompts
                        .iter()
                        .filter(|queued| {
                            mj_core::continuation::GeneratedPrompt::QuotaRetry
                                .retry_ordinal(&queued.command_id)
                                == Some(assessment.completed_ordinal)
                                || move_retry.as_deref() == Some(queued.command_id.as_str())
                        })
                        .map(|queued| queued.command_id.clone())
                        .collect()
                } else {
                    Vec::new()
                }
            }
            RelayCommand::RemoveQueuedPrompt { queued_command_id } => {
                if self
                    .snapshot
                    .queued_prompts
                    .iter()
                    .any(|queued| queued.command_id == *queued_command_id)
                {
                    vec![queued_command_id.clone()]
                } else {
                    Vec::new()
                }
            }
            RelayCommand::ClearQueuedPrompts => self
                .snapshot
                .queued_prompts
                .iter()
                .map(|queued| queued.command_id.clone())
                .collect(),
            _ => Vec::new(),
        };
        let outcome = match &command {
            RelayCommand::CompleteCheckpoint { .. } => RelayCommandOutcome::CheckpointCompleted,
            RelayCommand::ReleaseCheckpoint { .. } => RelayCommandOutcome::CheckpointReleased,
            RelayCommand::AdvanceRecoveryFloor { .. } => RelayCommandOutcome::RecoveryFloorAdvanced,
            RelayCommand::RecordLocalHandback { .. } if !removed_command_ids.is_empty() => {
                RelayCommandOutcome::QueueChanged {
                    removed_command_ids,
                }
            }
            RelayCommand::SetReviewOpen { .. }
            | RelayCommand::RecordLocalHandback { .. }
            | RelayCommand::RecordLocalFinish { .. }
            | RelayCommand::RecordNotice { .. }
            | RelayCommand::SetSubagentWait { .. }
            | RelayCommand::SetQuotaRecovery { .. }
            | RelayCommand::SeedAssessmentContext { .. }
            | RelayCommand::DismissQuestion { .. }
            | RelayCommand::ClearNotifications { .. }
            | RelayCommand::NotificationsRead { .. }
            | RelayCommand::InstallPromptContext { .. }
            | RelayCommand::DeliverMailboxEvent { .. }
            | RelayCommand::ResolveSteering { .. } => RelayCommandOutcome::NoticeRecorded,
            _ => RelayCommandOutcome::QueueChanged {
                removed_command_ids,
            },
        };
        self.append_relay_event(
            Some(command_id),
            RelayObservation::CommandCompleted {
                barrier_command_id: match &self.snapshot.dispatches[command_id].command {
                    RelayCommand::CompleteCheckpoint { barrier_command_id }
                    | RelayCommand::ReleaseCheckpoint { barrier_command_id } => {
                        Some(barrier_command_id.clone())
                    }
                    _ => None,
                },
                command: Some(self.snapshot.dispatches[command_id].command.kind()),
                command_id: command_id.to_owned(),
                outcome,
            },
        )?;
        if releases_history(&command) {
            self.garbage_collect_relay_history()?;
        }
        Ok(())
    }

    /// Durably claim commands before they are handed to the live ACP driver.
    /// A checkpoint barrier is admitted only after every previously-started
    /// ACP effect is terminal. Once admitted, it is the sole claimable command
    /// and all ACP dispatch remains frozen until that exact barrier completes.
    pub fn claim_pending_commands(
        &mut self,
        acp_session_configured: bool,
    ) -> Result<Vec<ClaimedRelayCommand>> {
        self.claim_pending_commands_up_to(acp_session_configured, usize::MAX)
    }

    /// Claim no more work than the caller already holds transport permits for.
    /// The dispatcher reserves one ACP command permit per claimed command
    /// before calling, so every claim can be handed over without waiting even
    /// when other senders share that channel. Bounding the durable in-flight
    /// batch that way is what keeps command backpressure from parking the
    /// coordinator that must keep draining ACP's bounded event channel.
    pub fn claim_pending_commands_up_to(
        &mut self,
        acp_session_configured: bool,
        maximum: usize,
    ) -> Result<Vec<ClaimedRelayCommand>> {
        self.claim_pending_commands_with_checkpoint_limit(
            acp_session_configured,
            maximum,
            Some(u64::MAX),
        )
    }

    /// Claim up to `maximum` ready ACP commands, admitting or claiming a
    /// `BeginCheckpoint` barrier only when its `accepted_ordinal` is at or
    /// below `max_checkpoint_ordinal`. Callers pass a relay ordinal observed
    /// before draining or confirming emptiness of the runtime event queue, so a
    /// checkpoint submitted after newer runtime events arrived cannot seal a
    /// cut ahead of those events.
    pub fn claim_pending_commands_with_checkpoint_limit(
        &mut self,
        acp_session_configured: bool,
        maximum: usize,
        max_checkpoint_ordinal: Option<u64>,
    ) -> Result<Vec<ClaimedRelayCommand>> {
        if self.checkpoint_only || !acp_session_configured || maximum == 0 {
            return Ok(Vec::new());
        }
        self.expire_mailbox_hook_lease_at(epoch_millis())?;
        // Reject controls whose targets settled between admission and dispatch.
        let stale: Vec<_> = self
            .snapshot
            .dispatches
            .iter()
            .filter_map(|(id, d)| {
                if !matches!(
                    d.state,
                    RelayDispatchState::Queued | RelayDispatchState::Pending
                ) {
                    return None;
                }
                if let RelayCommand::CancelTurnTarget { target } = &d.command {
                    let matches = match target {
                        TurnInterruptTarget::ActivePrompt { command_id }
                        | TurnInterruptTarget::QueuedRestart { command_id }
                        | TurnInterruptTarget::CapacityRetry { command_id } => {
                            self.snapshot.active_prompt.as_ref().is_some_and(|active| &active.command_id == command_id)
                        }
                        _ => self.owns_unprompted_interrupt(target),
                    };
                    return (!matches).then_some(id.clone());
                }
                let target = match &d.command {
                    RelayCommand::Steer {
                        active_prompt_id, ..
                    }
                    | RelayCommand::CancelTurnFor { active_prompt_id }
                    | RelayCommand::ApplyQueuedFor {
                        active_prompt_id, ..
                    } => active_prompt_id,
                    _ => return None,
                };
                let queue_changed = matches!(&d.command,
                    RelayCommand::ApplyQueuedFor { queued_command_id, .. }
                    if self.snapshot.queued_prompts.first().map(|q| &q.command_id) != Some(queued_command_id)
                );
                (queue_changed || self.snapshot.active_prompt.as_ref().map(|p| &p.command_id) != Some(target))
                    .then_some(id.clone())
            })
            .collect();
        for id in stale {
            self.record_command_rejected(
                &id,
                mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                mj_core::relay::public_refusal::TURN_CHANGED_BEFORE_DELIVERY,
            )?;
        }
        // Mailbox and user input share the same serialized steering decision.
        // Claim the events into the durable queue before dispatch, so a hook,
        // retry, restart or idle wake cannot also deliver them.
        if (self.acp_can_steer_mailbox_wake()
            && self.snapshot.mailbox_hook_lease.is_none()
            && self.active_hook_lease.is_none())
            || (self.snapshot.in_place_move_hold.is_none()
                && self.codex_parent_steering()
                && self.snapshot.queued_prompts.is_empty()
                && self.automatic_steer_active_prompt())
        {
            self.enqueue_mailbox_wake(self.is_codex().then_some(true))?;
        }
        self.submit_automatic_steer()?;
        self.promote_next_queued_command()?;
        if self
            .snapshot
            .steering
            .as_ref()
            .is_some_and(|s| s.uncertain_held_prompt().is_some())
        {
            let incompatible: Vec<_> = self
                .snapshot
                .dispatches
                .iter()
                .filter_map(|(id, dispatch)| {
                    (dispatch.state == RelayDispatchState::Queued
                        && matches!(
                            dispatch.command,
                            RelayCommand::BeginCheckpoint {
                                preserves_uncertain_steering: false,
                                ..
                            }
                        ))
                    .then_some(id.clone())
                })
                .collect();
            for barrier_id in incompatible {
                self.record_command_rejected(
                    &barrier_id,
                    mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                    mj_core::relay::public_refusal::UNCERTAIN_STEERING,
                )?;
            }
        }
        if self.snapshot.checkpoint_barrier.is_none() {
            if let Some((barrier_id, barrier_ordinal)) = self.next_queued_checkpoint() {
                let mut earlier_controls = self.queued_controls_before(barrier_ordinal);
                if !earlier_controls.is_empty() {
                    earlier_controls.truncate(maximum);
                    self.start_queued_controls(earlier_controls)?;
                // Checkpoint admission and command promotion use the same
                // relay-owned turn-boundary predicate.
                } else if max_checkpoint_ordinal.is_some_and(|limit| barrier_ordinal <= limit)
                    && !self.effectful_command_in_progress()
                    && !self
                        .snapshot
                        .steering
                        .as_ref()
                        .is_some_and(|s| s.is_settling())
                    && !self.turn_in_progress()
                {
                    self.append_relay_event(
                        Some(&barrier_id),
                        RelayObservation::CommandStarted {
                            command_id: barrier_id.clone(),
                            started_at_ms: epoch_millis(),
                        },
                    )?;
                }
            } else {
                let mut controls = self.queued_controls_before(u64::MAX);
                controls.truncate(maximum);
                self.start_queued_controls(controls)?;
            }
        }

        use mj_core::relay::dispatch_machine::{
            DispatchEffect, DispatchEvent, DispatchMachine, step,
        };
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let mut effects = step(
            &mut machine,
            DispatchEvent::SelectClaims {
                maximum,
                max_checkpoint_ordinal,
                steering_uses_acp: self.steering_delivery_mode.uses_acp(),
            },
        );
        let Some(DispatchEffect::Claimable(claimable)) = effects.pop() else {
            unreachable!("claim selection must return candidates");
        };
        if let Some((_, command_id)) = claimable.iter().find(|(_, command_id)| {
            self.snapshot
                .dispatches
                .get(command_id)
                .is_some_and(|dispatch| {
                    mailbox_prompt_eligible(&dispatch.command)
                        && !(self.is_codex()
                            && mj_core::continuation::carries_mailbox_wake(command_id))
                })
        }) && !self
            .snapshot
            .mailbox_prompt_contexts
            .contains_key(command_id)
        {
            let events: Vec<_> = self
                .pending_mailbox_partition(self.is_codex().then_some(false))
                .cloned()
                .collect();
            if !events.is_empty() {
                let event_keys = events.iter().map(|event| event.key.clone()).collect();
                self.append_relay_event(
                    None,
                    RelayObservation::MailboxEventsDelivered {
                        event_keys,
                        path: mj_core::mailbox::MailboxDeliveryPath::Prompt,
                        prompt_command_id: Some(command_id.clone()),
                        hook_event: None,
                        events,
                        lease_id: None,
                        steering: None,
                    },
                )?;
            }
        }
        let mut claimed = Vec::with_capacity(claimable.len());
        let next_snapshot = &self.snapshot;
        for (accepted_ordinal, command_id) in claimable {
            let steering_prompt = (self.steering_delivery_mode.uses_acp()
                && matches!(
                    next_snapshot.dispatches[&command_id].command,
                    RelayCommand::Cancel | RelayCommand::Steer { .. }
                ))
            .then(|| next_snapshot.queued_prompts.first())
            .flatten()
            .and_then(|queued| {
                let command = &next_snapshot.dispatches.get(&queued.command_id)?.command;
                if !self.mailbox_command_can_steer(&queued.command_id, command) {
                    return None;
                }
                let prompt = command.prompt_blocks()?;
                Some(ClaimedSteeringPrompt {
                    attachment_root: None,
                    queued_command_id: queued.command_id.clone(),
                    prompt: prompt.into_owned(),
                })
            });
            let dispatch = next_snapshot
                .dispatches
                .get(&command_id)
                .expect("claimable command disappeared");
            let hidden_prompt_context = mailbox_prompt_eligible(&dispatch.command)
                .then(|| {
                    let mut contexts = Vec::new();
                    if let Some(context) = next_snapshot.mailbox_prompt_contexts.get(&command_id) {
                        contexts.push(context.clone());
                    }
                    if let Some(context) = next_snapshot.frozen_prompt_contexts.get(&command_id) {
                        contexts.push(context.clone());
                    }
                    (!contexts.is_empty()).then(|| contexts.join("\n\n"))
                })
                .flatten();
            claimed.push(ClaimedRelayCommand {
                command_id: command_id.clone(),
                accepted_ordinal,
                command: dispatch.command.clone(),
                hidden_prompt_context,
                quota_interrupted_input: next_snapshot
                    .quota_prompt_contexts
                    .get(&command_id)
                    .cloned()
                    .unwrap_or_default(),
                steering_prompt,
            });
        }
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let effects = step(&mut machine, DispatchEvent::ClaimReady(claimed));
        if effects.is_empty() {
            return Ok(Vec::new());
        }
        let mut machine = machine.detach_claim();
        for effect in effects {
            if let DispatchEffect::Persist(next) = effect {
                let result = self.commit_snapshot(*next);
                let effects = step(&mut machine, DispatchEvent::Committed(result.is_ok()));
                result?;
                for effect in effects {
                    if let DispatchEffect::SendToHarness(claimed) = effect {
                        return Ok(claimed);
                    }
                }
            }
        }
        Ok(Vec::new())
    }

    /// Steer the head of the queue into the running prompt without being
    /// asked. It goes through admission like an Escape steer, so the journal
    /// and every client see the same steering operation.
    fn submit_automatic_steer(&mut self) -> Result<()> {
        if self.pending_parked_move.is_some()
            || self.live_baseline_pending()
            || self.snapshot.in_place_move_hold.is_some()
        {
            return Ok(());
        }

        let Some((active_prompt_id, queued_prompt_id)) = self.automatic_steer_target() else {
            return Ok(());
        };
        let mut random = [0u8; 16];
        getrandom::fill(&mut random)
            .map_err(|error| anyhow!("generate automatic steer id: {error}"))?;
        let command_id = format!("auto-steer-{}", mj_core::hex::lower_hex(random));
        if let Err(error) = self.submit_command(
            &command_id,
            RelayCommand::Steer {
                active_prompt_id,
                queued_prompt_id,
            },
        )? {
            // Admission saw something the target check did not; the prompt
            // simply stays queued, as it would without automatic steering.
            tracing::debug!(?error, "automatic steer was not admitted");
        }
        Ok(())
    }

    /// The running prompt and the queued prompt to steer into it, when the
    /// bridge advertises steering and nothing is waiting for the running turn
    /// to end. The bridge queues the steer to its next safe boundary.
    fn automatic_steer_target(&self) -> Option<(String, String)> {
        if !self.automatic_steer_active_prompt() {
            return None;
        }
        match self.turn_controls().primary?.command {
            RelayCommand::Steer {
                active_prompt_id,
                queued_prompt_id,
            } => Some((active_prompt_id, queued_prompt_id)),
            _ => None,
        }
    }

    pub(super) fn acp_can_steer_mailbox_wake(&self) -> bool {
        self.steering_delivery_mode == SteeringDeliveryMode::AcpWithMailbox
            && self.snapshot.in_place_move_hold.is_none()
            && self.snapshot.queued_prompts.is_empty()
            && self.automatic_steer_active_prompt()
    }

    fn automatic_steer_active_prompt(&self) -> bool {
        use mj_core::relay::dispatch_machine::{
            AutomaticSteerContext, DispatchEffect, DispatchEvent, DispatchMachine, step,
        };
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let cheap = step(
            &mut machine,
            DispatchEvent::AutomaticSteer(AutomaticSteerContext {
                enabled: self.automatic_steering,
                checkpoint_only: self.checkpoint_only,
                held_claude_turn: self.has_held_claude_turn(),
                antigravity: self.harness_turns == HarnessTurnPolicy::Antigravity
                    || self.verdict_harness == Some(mj_core::config::HarnessKind::Antigravity),
                hook_turn_end: self.steering_delivery_mode == SteeringDeliveryMode::HookTurnEnd,
            }),
        )
        .pop();
        if !matches!(cheap, Some(DispatchEffect::AutomaticSteerNeedsCheckpoint)) {
            return false;
        }
        let checkpoint = step(
            &mut machine,
            DispatchEvent::AutomaticSteerCheckpoint(self.next_queued_checkpoint().is_some()),
        )
        .pop();
        if !matches!(checkpoint, Some(DispatchEffect::AutomaticSteerNeedsClose)) {
            return false;
        }
        matches!(
            step(
                &mut machine,
                DispatchEvent::AutomaticSteerClose(self.pending_close_barrier_id().is_some(),)
            )
            .pop(),
            Some(DispatchEffect::AutomaticSteerAllowed(true))
        )
    }

    /// Advance only lifecycle commands after the old owning process was stopped.
    /// No ACP channel or harness readiness is involved in this mode.
    pub fn dispatch_checkpoint_only(&mut self) -> Result<()> {
        anyhow::ensure!(
            self.checkpoint_only,
            "worker is not in checkpoint-only mode"
        );
        self.dispatch_relay_local_lifecycle()
    }

    /// Advance checkpoint and close commands while harness preparation owns no
    /// ACP process. Pending prompts and other ACP commands stay queued.
    pub fn dispatch_preparation_lifecycle(&mut self) -> Result<()> {
        anyhow::ensure!(
            !self.checkpoint_only,
            "checkpoint-only workers use dispatch_checkpoint_only"
        );
        self.dispatch_relay_local_lifecycle()
    }

    fn dispatch_relay_local_lifecycle(&mut self) -> Result<()> {
        let mut commands: Vec<_> = self
            .snapshot
            .dispatches
            .iter()
            .filter(|(_, dispatch)| {
                matches!(
                    dispatch.command,
                    RelayCommand::BeginCheckpoint { .. } | RelayCommand::Close { .. }
                )
            })
            .filter(|(_, dispatch)| {
                matches!(
                    dispatch.state,
                    RelayDispatchState::Queued | RelayDispatchState::Pending
                )
            })
            .map(|(id, _)| {
                (
                    self.snapshot.handled_commands[id].accepted_ordinal,
                    id.clone(),
                )
            })
            .collect();
        commands.sort();
        for (_, id) in commands {
            let command = self.snapshot.dispatches[&id].command.clone();
            if matches!(command, RelayCommand::BeginCheckpoint { .. })
                && self
                    .snapshot
                    .steering
                    .as_ref()
                    .is_some_and(|s| s.is_settling())
            {
                continue;
            }
            if matches!(
                command,
                RelayCommand::BeginCheckpoint {
                    preserves_uncertain_steering: false,
                    ..
                }
            ) && self
                .snapshot
                .steering
                .as_ref()
                .is_some_and(|s| s.uncertain_held_prompt().is_some())
            {
                self.record_command_rejected(
                    &id,
                    mj_core::event_outcome::OutcomeReason::AdmissionRejected,
                    mj_core::relay::public_refusal::UNCERTAIN_STEERING,
                )?;
                continue;
            }
            // Close is sealed by acceptance but executes only after the controller
            // releases its verified barrier, just like the ordinary coordinator.
            if self.snapshot.checkpoint_barrier.is_some() {
                continue;
            }
            if self.snapshot.dispatches[&id].state == RelayDispatchState::Queued {
                self.append_relay_event(
                    Some(&id),
                    RelayObservation::CommandStarted {
                        command_id: id.clone(),
                        started_at_ms: epoch_millis(),
                    },
                )?;
            }
            let mut next = self.snapshot.clone();
            next.dispatches
                .get_mut(&id)
                .expect("lifecycle command")
                .state = RelayDispatchState::InFlight;
            self.commit_snapshot(next)?;
            match command {
                RelayCommand::BeginCheckpoint { .. } => {
                    self.record_checkpoint_ready(&id)?;
                }
                RelayCommand::Close { .. } => {
                    self.record_command_completed(&id, RelayCommandOutcome::Closed)?;
                }
                _ => unreachable!(),
            }
        }
        Ok(())
    }

    /// Claim user shell work independently of ACP turns. Run commands honor
    /// the caller's concurrency limit; cancellation controls bypass it so a
    /// full shell pool can always be stopped.
    pub fn claim_pending_user_shell_commands_up_to(
        &mut self,
        maximum_runs: usize,
    ) -> Result<Vec<ClaimedRelayCommand>> {
        let maximum_runs =
            if self.live_baseline_pending() || self.snapshot.in_place_move_hold.is_some() {
                0
            } else {
                maximum_runs
            };
        if self.checkpoint_only || self.snapshot.checkpoint_barrier.is_some() {
            return Ok(Vec::new());
        }
        let barrier_ordinal = self
            .next_queued_checkpoint()
            .map_or(u64::MAX, |(_, ordinal)| ordinal);
        let mut cancels = Vec::new();
        let cancelled_shells: std::collections::BTreeSet<String> = self
            .snapshot
            .dispatches
            .values()
            .filter(|dispatch| dispatch.state == RelayDispatchState::Queued)
            .filter_map(|dispatch| match &dispatch.command {
                RelayCommand::CancelUserShell { shell_command_id } => {
                    Some(shell_command_id.clone())
                }
                _ => None,
            })
            .collect();
        let mut runs = Vec::new();
        for (command_id, dispatch) in &self.snapshot.dispatches {
            if dispatch.state != RelayDispatchState::Queued {
                continue;
            }
            let Some(handled) = self.snapshot.handled_commands.get(command_id) else {
                continue;
            };
            match dispatch.command {
                RelayCommand::CancelUserShell { .. } => {
                    cancels.push((handled.accepted_ordinal, command_id.clone()));
                }
                RelayCommand::RunUserShell { .. }
                    if handled.accepted_ordinal < barrier_ordinal
                        && !cancelled_shells.contains(command_id) =>
                {
                    runs.push((handled.accepted_ordinal, command_id.clone()));
                }
                _ => {}
            }
        }
        cancels.sort();
        runs.sort();
        runs.truncate(maximum_runs);
        let mut selected = cancels;
        selected.extend(runs);
        selected.sort();
        for (_, command_id) in &selected {
            self.append_relay_event(
                Some(command_id),
                RelayObservation::CommandStarted {
                    command_id: command_id.clone(),
                    started_at_ms: epoch_millis(),
                },
            )?;
        }
        let mut next_snapshot = self.snapshot.clone();
        let mut claimed = Vec::with_capacity(selected.len());
        for (accepted_ordinal, command_id) in selected {
            let dispatch = next_snapshot
                .dispatches
                .get_mut(&command_id)
                .expect("claimed shell command disappeared");
            dispatch.state = RelayDispatchState::InFlight;
            claimed.push(ClaimedRelayCommand {
                command_id,
                accepted_ordinal,
                command: dispatch.command.clone(),
                hidden_prompt_context: None,
                quota_interrupted_input: Vec::new(),
                steering_prompt: None,
            });
        }
        if !claimed.is_empty() {
            self.commit_snapshot(next_snapshot)?;
        }
        Ok(claimed)
    }

    fn start_queued_controls(&mut self, command_ids: Vec<String>) -> Result<()> {
        for command_id in command_ids {
            self.append_relay_event(
                Some(&command_id),
                RelayObservation::CommandStarted {
                    command_id: command_id.clone(),
                    started_at_ms: epoch_millis(),
                },
            )?;
        }
        Ok(())
    }

    fn queued_controls_before(&self, before_ordinal: u64) -> Vec<String> {
        let active_prompt_ordinal = self.snapshot.active_prompt.as_ref().and_then(|active| {
            self.snapshot
                .handled_commands
                .get(&active.command_id)
                .map(|handled| handled.accepted_ordinal)
        });
        let mut controls: Vec<(u64, String)> = self
            .snapshot
            .dispatches
            .iter()
            .filter_map(|(command_id, dispatch)| {
                if dispatch.state != RelayDispatchState::Queued
                    || !dispatch.command.is_effectful_acp()
                    || dispatch.command.is_queue_entry()
                {
                    return None;
                }
                let accepted = self
                    .snapshot
                    .handled_commands
                    .get(command_id)?
                    .accepted_ordinal;
                // Preserve controls accepted before the active prompt (they
                // must reach ACP first), but keep later controls queued until
                // that prompt finishes. The legacy Cancel control deliberately
                // bypasses a running prompt and may carry steering; CancelTurn
                // bypasses a pending checkpoint as well, but never steers.
                if active_prompt_ordinal.is_some_and(|prompt| accepted > prompt)
                    && !matches!(
                        dispatch.command,
                        RelayCommand::Cancel
                            | RelayCommand::Steer { .. }
                            | RelayCommand::CancelTurnFor { .. }
                            | RelayCommand::CancelTurnTarget { .. }
                            | RelayCommand::ApplyQueuedFor { .. }
                            | RelayCommand::CancelTurn
                            | RelayCommand::GoalControl { .. }
                    )
                {
                    return None;
                }
                let running_turn = self.turn_in_progress();
                // ACP rejects session configuration requests while its prompt
                // loop is running. Keep these queued until that turn ends;
                // GoalControl and turn controls have dedicated live-turn
                // handlers, and user shells run outside the ACP command loop.
                if running_turn
                    && matches!(
                        dispatch.command,
                        RelayCommand::ClearContext
                            | RelayCommand::RestoreExecutionMode
                            | RelayCommand::SetSessionMode { .. }
                    )
                {
                    return None;
                }
                if accepted < before_ordinal
                    || (running_turn
                        && matches!(
                            dispatch.command,
                            RelayCommand::CancelTurn | RelayCommand::CancelTurnTarget { .. }
                        ))
                    || matches!(dispatch.command, RelayCommand::GoalControl { .. })
                {
                    Some((accepted, command_id.clone()))
                } else {
                    None
                }
            })
            .collect();
        controls.sort_by_key(|(ordinal, _)| *ordinal);
        controls
            .into_iter()
            .map(|(_, command_id)| command_id)
            .collect()
    }

    fn effectful_command_in_progress(&self) -> bool {
        self.snapshot.dispatches.values().any(|dispatch| {
            (dispatch.command.is_effectful_acp() || dispatch.command.is_effectful_user_shell())
                && matches!(
                    dispatch.state,
                    RelayDispatchState::Pending | RelayDispatchState::InFlight
                )
        })
    }

    fn next_queued_checkpoint(&self) -> Option<(String, u64)> {
        self.snapshot
            .dispatches
            .iter()
            .filter(|(_, dispatch)| {
                dispatch.state == RelayDispatchState::Queued
                    && matches!(dispatch.command, RelayCommand::BeginCheckpoint { .. })
            })
            .filter_map(|(command_id, _)| {
                self.snapshot
                    .handled_commands
                    .get(command_id)
                    .map(|handled| (command_id.clone(), handled.accepted_ordinal))
            })
            .min_by_key(|(_, accepted)| *accepted)
    }

    fn turn_handed_back(&self, completed: &str) -> bool {
        self.snapshot
            .recorded_handbacks
            .iter()
            .any(|handback| handback.answers(completed))
    }

    /// Whether a quota recovery for this completion may be recorded. A turn,
    /// background work, a goal or plan mode does not prevent that, since none
    /// gets past the limit; resuming also needs `can_submit`.
    fn quota_recovery_admissible(&self, user: &str, completed: &str) -> bool {
        self.quota_recovery_admissible_with_queue(user, completed, false)
    }

    fn quota_recovery_admissible_with_queue(
        &self,
        user: &str,
        completed: &str,
        allow_queued: bool,
    ) -> bool {
        let c = &self.snapshot.continuation;
        !c.quota_suppressed
            && self.snapshot.assessment.as_ref().is_none_or(|a| {
                a.current() && a.action == Some(mj_core::assessment::Action::RecoverQuota)
            })
            && self.snapshot.assessment_questions.is_empty()
            && !self.snapshot.goal.budget_limited()
            && c.user_command_id.as_deref() == Some(user)
            && c.completed_command_id.as_deref() == Some(completed)
            && (allow_queued || self.snapshot.queued_prompts.is_empty())
            && self.pending_close_barrier_id().is_none()
    }

    /// One owner decides whether the interrupted turn still belongs to us.
    /// The completion and its login evidence are durable; a newer prompt,
    /// cancellation or another driver always wins over credential recovery.
    ///
    /// This is the durable intent: what the session still owes, whether or not
    /// it can submit this instant. Every term here either waits on a person
    /// or on a later decision about the work (so a child holding it must not
    /// look busy), or means the session is ending. Terms that clear by
    /// themselves belong to [`Self::may_retry_dispatch_now`].
    #[cfg_attr(not(unix), allow(dead_code))] // The worker control runtime is Unix-only.
    pub(crate) fn authentication_retry_intent(&self) -> Option<(u64, &str)> {
        // Waits on a person (assessment questions, a paused or budget-limited
        // goal) or ends the session (close barrier): withdrawn, not delayed.
        if self.verdict_harness != Some(mj_core::config::HarnessKind::Claude)
            || !self.snapshot.assessment_questions.is_empty()
            || self.snapshot.goal.budget_limited()
            || self
                .snapshot
                .goal
                .snapshot
                .as_ref()
                .is_some_and(|g| g.status == "paused")
            || self.pending_close_barrier_id().is_some()
        {
            return None;
        }
        let completed = &self.snapshot.turn_completion.as_ref()?.command_id;
        let receipt = self.snapshot.handled_commands.get(completed)?;
        let ordinal = receipt.terminal_ordinal?;
        // Continuation withdrawn at or after the failed prompt's acceptance (a
        // cancellation, a control command, a context command) ends recovery.
        // One before it, such as a spawn's model configure, does not.
        if self
            .snapshot
            .continuation
            .withdrawn_ordinal
            .is_some_and(|withdrawn| withdrawn >= receipt.accepted_ordinal)
            || self
                .snapshot
                .latest_prompt_accepted_ordinal
                .is_some_and(|input| input > receipt.accepted_ordinal)
            || self
                .snapshot
                .last_harness_turn_started_ordinal
                .is_some_and(|start| start > ordinal)
        {
            return None;
        }
        let RelayCommandOutcome::Prompt {
            diagnostic: Some(diagnostic),
            ..
        } = receipt.outcome.as_ref()?
        else {
            return None;
        };
        mj_core::credentials::turn_diagnostic_reports_auth_failure(diagnostic)
            .then_some((ordinal, diagnostic.login_fingerprint.as_deref()?))
    }

    /// The submit gate: whether a prompt could start now. Every term clears by
    /// itself (a checkpoint barrier ends, a tool or command finishes, a
    /// driver such as an active goal or running background work stops), so
    /// none of them withdraws the intent; they only delay the submit.
    #[cfg_attr(not(unix), allow(dead_code))] // The worker control runtime is Unix-only.
    fn may_retry_dispatch_now(
        &self,
        kind: mj_core::relay::dispatch_machine::RetryKind,
        now_ms: i64,
    ) -> bool {
        use mj_core::relay::dispatch_machine::{
            DispatchEffect, DispatchEvent, DispatchMachine, step,
        };
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        matches!(
            step(
                &mut machine,
                DispatchEvent::RetryDue {
                    facts: Box::new(self.activity_facts()),
                    kind,
                    now_ms,
                }
            )
            .pop(),
            Some(DispatchEffect::RetryAllowed(true))
        )
    }

    #[cfg_attr(not(unix), allow(dead_code))] // The worker control runtime is Unix-only.
    pub(crate) fn submit_authentication_retry(
        &mut self,
        expected: u64,
        login: &str,
    ) -> Result<bool> {
        let Some((ordinal, rejected)) = self.authentication_retry_intent() else {
            return Ok(false);
        };
        if ordinal != expected
            || rejected == login
            || !self.may_retry_dispatch_now(
                mj_core::relay::dispatch_machine::RetryKind::Authentication {
                    pending_checkpoint: self.pending_checkpoint_barrier(),
                },
                epoch_millis(),
            )
        {
            return Ok(false);
        }
        let id = mj_core::continuation::GeneratedPrompt::AuthenticationRetry.command_id(ordinal);
        self.submit_command(
            &id,
            RelayCommand::Prompt {
                prompt: mj_core::continuation::prompt_blocks(),
            },
        )?
        .map_err(|error| anyhow!("submit authentication recovery: {error:?}"))?;
        self.append_relay_event(Some(&id), RelayObservation::Notice {
            message: "Claude's login changed after an authentication failure. Automatically continuing the interrupted work.".into(),
        })?;
        Ok(true)
    }

    pub fn capacity_retry_deadline(&self) -> Option<i64> {
        self.snapshot
            .capacity_retry
            .as_ref()
            .filter(|r| !r.submitted)
            .map(|r| r.retry_at_ms)
    }

    /// The fired monotonic timer names the persisted deadline; `now_ms` is the
    /// actual wall time used to judge activity, even after a clock adjustment.
    pub fn submit_due_capacity_retry(&mut self, due_deadline_ms: i64, now_ms: i64) -> Result<bool> {
        if !self.may_retry_dispatch_now(
            mj_core::relay::dispatch_machine::RetryKind::Capacity {
                pending_close: self.pending_close_barrier_id().is_some(),
                due_deadline_ms,
            },
            now_ms,
        ) {
            return Ok(false);
        }
        let id = self
            .snapshot
            .capacity_retry
            .as_ref()
            .expect("allowed retry exists")
            .command_id
            .clone();
        let prompt = vec![ContentBlock::Text(
            agent_client_protocol::v1::schema::TextContent::new("Continue"),
        )];
        self.submit_command(&id, RelayCommand::Prompt { prompt })?
            .map_err(|error| anyhow!("submit capacity retry: {error:?}"))?;
        Ok(true)
    }

    pub fn record_command_completed(
        &mut self,
        command_id: &str,
        outcome: RelayCommandOutcome,
    ) -> Result<u64> {
        use mj_core::relay::dispatch_machine::{
            DispatchEffect, DispatchEvent, DispatchMachine, step,
        };
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let mut effects = step(
            &mut machine,
            DispatchEvent::ValidateCompletion {
                command_id: command_id.to_owned(),
            },
        );
        let Some(DispatchEffect::CompletionValidation(validation)) = effects.pop() else {
            unreachable!("completion must be validated");
        };
        validation?;
        // Reportability is decided with the completion's own facts, after the
        // promotion below. Keep them before the outcome moves into the journal.
        let prompt_finish = match &outcome {
            RelayCommandOutcome::Prompt {
                stop_reason,
                diagnostic,
                work_facts,
                ..
            } => Some((
                stop_reason.clone(),
                diagnostic.clone(),
                work_facts.as_deref().cloned(),
            )),
            _ => None,
        };
        let classifier_handoff = matches!(&outcome, RelayCommandOutcome::Prompt { stop_reason, .. }
            if matches!(stop_reason.as_str(),
                mj_core::acp::AWAITING_INPUT_STOP_REASON
                    | mj_core::acp::INFERRED_FINISHED_STOP_REASON));
        let finishes_turn = matches!(outcome, RelayCommandOutcome::Prompt { .. });
        // Report confirmed changes in the conversation on every surface.
        // The command identity makes retries of this append project only once.
        let notice = self
            .snapshot
            .dispatches
            .get(command_id)
            .and_then(|dispatch| match (&dispatch.command, &outcome) {
                (RelayCommand::SetConfig { key, value }, RelayCommandOutcome::Configured) => {
                    Some(format!("{key} set to {value}"))
                }
                (RelayCommand::RestoreExecutionMode, RelayCommandOutcome::Configured) => {
                    Some("Execution policy restored".to_owned())
                }
                (RelayCommand::SetSessionMode { mode_id }, RelayCommandOutcome::SessionModeSet) => {
                    Some(format!("Session mode: {mode_id}"))
                }
                (RelayCommand::GoalControl { action }, RelayCommandOutcome::GoalControlled) => {
                    Some(format!("Goal: {}", action.as_str()))
                }
                _ => None,
            });
        if let Some(message) = notice {
            self.append_relay_event(Some(command_id), RelayObservation::Notice { message })?;
        }
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let mut effects = step(
            &mut machine,
            DispatchEvent::Complete {
                command_id: command_id.to_owned(),
                outcome,
            },
        );
        let Some(DispatchEffect::Outcome(observation)) = effects.pop() else {
            unreachable!("completion must produce an observation")
        };
        let ordinal = self.append_relay_event(Some(command_id), observation?)?;
        if finishes_turn && !self.snapshot.goal.running() {
            self.persist_activity_transition()?;
        }
        if classifier_handoff {
            // The running classifier ended the tracked turn. Keep independently
            // tracked children and their controls while making the session ready.
            self.apply_replied_decision(
                self.turn_context.generation(),
                mj_core::activity::verdict::Decision::InferIdle,
                mj_core::clock::epoch_millis(),
            )?;
        }
        if finishes_turn {
            self.return_boundary_steer_after_turn_end(command_id)?;
            self.promote_held_harness_turn()?;
        }
        self.apply_held_kimi_turns()?;
        self.promote_next_queued_command()?;
        // Strictly after promotion: a turn promoted into the queue means this
        // one is not reportable, because the daemon judges the newer one.
        self.pending_local_finish = match prompt_finish {
            Some((stop_reason, diagnostic, work_facts)) => self.prompt_local_finish(
                command_id,
                &stop_reason,
                diagnostic.as_ref(),
                work_facts,
                ordinal,
            ),
            None => None,
        };
        Ok(ordinal)
    }

    pub fn record_command_rejected(
        &mut self,
        command_id: &str,
        reason: mj_core::event_outcome::OutcomeReason,
        message: impl Into<String>,
    ) -> Result<u64> {
        use mj_core::relay::dispatch_machine::{
            DispatchEffect, DispatchEvent, DispatchMachine, step,
        };
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let mut effects = step(
            &mut machine,
            DispatchEvent::Reject {
                command_id: command_id.to_owned(),
                reason,
                message: message.into(),
            },
        );
        let Some(DispatchEffect::Outcome(observation)) = effects.pop() else {
            unreachable!("rejection must produce an observation")
        };
        let observation = observation?;
        let command = self.snapshot.dispatches[command_id].command.kind();
        let ordinal = self.append_relay_event(Some(command_id), observation)?;
        self.ensure_initial_commands_succeeded()?;
        if command == RelayCommandKind::Prompt {
            self.persist_activity_transition()?;
            self.return_boundary_steer_after_turn_end(command_id)?;
            self.promote_held_harness_turn()?;
        }
        self.settle_held_writes()?;
        self.apply_held_kimi_turns()?;
        self.promote_next_queued_command()?;
        Ok(ordinal)
    }

    pub fn record_command_interrupted(
        &mut self,
        command_id: &str,
        reason: mj_core::event_outcome::OutcomeReason,
        message: impl Into<String>,
    ) -> Result<u64> {
        use mj_core::relay::dispatch_machine::{
            DispatchEffect, DispatchEvent, DispatchMachine, InterruptDecision, step,
        };
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let mut effects = step(
            &mut machine,
            DispatchEvent::Interrupt {
                command_id: command_id.to_owned(),
                reason,
                message: message.into(),
            },
        );
        let Some(DispatchEffect::Interrupted(decision)) = effects.pop() else {
            unreachable!("interruption must return a decision");
        };
        let observation = match decision? {
            InterruptDecision::AlreadyTerminal(ordinal) => return Ok(ordinal),
            InterruptDecision::Record(observation) => *observation,
        };
        let command = self.snapshot.dispatches[command_id].command.kind();
        let commit = (|| {
            self.prepare_journal_append(Some(command_id), &observation)?;
            let event = self.prepare_relay_event(Some(command_id), observation.clone(), false)?;
            let mut machine = DispatchMachine::new(self.snapshot.clone());
            let mut effects = step(&mut machine, DispatchEvent::PreparedInterrupt(event));
            let Some(DispatchEffect::PersistJournal(event)) = effects.pop() else {
                unreachable!("prepared interruption must be persisted");
            };
            let result = self.commit_prepared_relay_event(event, false);
            let durable = result
                .as_ref()
                .ok()
                .map(|_| Box::new(self.snapshot.clone()));
            step(&mut machine, DispatchEvent::JournalCommitted(durable));
            result
        })();
        let ordinal = match commit {
            Ok(ordinal) => ordinal,
            Err(error)
                if error.downcast_ref::<RelayBudgetExceeded>().is_some()
                    && self.snapshot.dispatches.contains_key(command_id)
                    && matches!(
                        &observation,
                        RelayObservation::CommandInterrupted {
                            continuation_id: Some(_),
                            ..
                        }
                    ) =>
            {
                // Staging rejected the larger receipt before any journal
                // write. Terminalizing the original releases its payload.
                let RelayObservation::CommandInterrupted {
                    continuation_id: _,
                    reason,
                    command_id: interrupted,
                    command,
                    message,
                } = observation
                else {
                    unreachable!()
                };
                let ordinal = self.append_relay_event(
                    Some(command_id),
                    RelayObservation::CommandInterrupted {
                        continuation_id: None,
                        reason,
                        command_id: interrupted,
                        command,
                        message,
                    },
                )?;
                self.record_observation(RelayObservation::Warning {
                        message: "The turn could not be resumed automatically because the session's queue is full. Remove queued input or continue the task manually.".to_owned(),
                    })?;
                ordinal
            }
            Err(error) => return Err(error),
        };
        self.ensure_initial_commands_succeeded()?;
        if command == RelayCommandKind::Prompt {
            self.persist_activity_transition()?;
            self.return_boundary_steer_after_turn_end(command_id)?;
            self.promote_held_harness_turn()?;
        }
        self.settle_held_writes()?;
        self.apply_held_kimi_turns()?;
        if reason != mj_core::event_outcome::OutcomeReason::WorkerRestarted || self.is_acp_ready() {
            self.promote_next_queued_command()?;
        }
        Ok(ordinal)
    }

    pub fn record_checkpoint_ready(&mut self, command_id: &str) -> Result<u64> {
        self.require_in_flight(command_id)?;
        if self.snapshot.checkpoint_barrier.as_deref() != Some(command_id) {
            bail!("checkpoint barrier {command_id} is not active");
        }
        if self.snapshot.checkpoint_ready_through.is_some() {
            bail!("checkpoint barrier {command_id} is already ready");
        }
        if !matches!(
            self.snapshot.dispatches[command_id].command,
            RelayCommand::BeginCheckpoint { .. }
        ) {
            bail!("command {command_id} is not a checkpoint barrier");
        }
        let through = self
            .snapshot
            .latest_ordinal
            .checked_add(1)
            .ok_or_else(|| anyhow!("relay event ordinal exhausted"))?;
        self.baseline_background_work_at_cut();
        self.append_relay_event(
            Some(command_id),
            RelayObservation::CheckpointReady {
                command_id: command_id.to_owned(),
                through,
            },
        )
    }

    /// Release checkpoint barriers owned by a controller connection that
    /// disappeared. The runtime calls this when that connection drops so an
    /// offline prompt queue can never remain paused indefinitely.
    pub fn cancel_checkpoint_barrier_on_disconnect(
        &mut self,
        command_id: &str,
    ) -> Result<Option<u64>> {
        if self.is_quiesced() {
            return Ok(None);
        }
        let Some(dispatch) = self.snapshot.dispatches.get(command_id) else {
            return Ok(None);
        };
        if !matches!(dispatch.command, RelayCommand::BeginCheckpoint { .. })
            || !matches!(
                dispatch.state,
                RelayDispatchState::Queued
                    | RelayDispatchState::Pending
                    | RelayDispatchState::InFlight
            )
        {
            return Ok(None);
        }
        let ordinal = self.append_relay_event(
            Some(command_id),
            RelayObservation::CommandInterrupted {
                continuation_id: None,
                reason: Some(mj_core::event_outcome::OutcomeReason::ControllerDisconnected),
                command_id: command_id.to_owned(),
                command: RelayCommandKind::BeginCheckpoint,
                message: "checkpoint barrier cancelled because its controller disconnected"
                    .to_owned(),
            },
        )?;
        self.settle_held_writes()?;
        self.promote_next_queued_command()?;
        Ok(Some(ordinal))
    }

    fn require_in_flight(&self, command_id: &str) -> Result<()> {
        let Some(dispatch) = self.snapshot.dispatches.get(command_id) else {
            bail!("unknown relay command {command_id}");
        };
        if dispatch.state != RelayDispatchState::InFlight {
            bail!("relay command {command_id} is not in flight");
        }
        Ok(())
    }

    fn close_requested(&self) -> bool {
        self.pending_close_barrier_id().is_some()
    }

    /// Whether an accepted Close is waiting to run. The relay is sealed at its
    /// checkpoint cut from the moment it accepts one.
    pub fn close_pending(&self) -> bool {
        self.close_requested()
    }

    /// Whether an accepted Close has sealed the relay, so no harness may
    /// start for it. The one predicate both sides of the preparation handoff
    /// read under the relay lock: the request handler, to cancel preparation,
    /// and the bridge start, to refuse publishing Started.
    pub fn sealed_by_close(&self) -> bool {
        matches!(
            self.snapshot.execution,
            RelayExecutionState::Closing | RelayExecutionState::Closed
        )
    }

    /// Whether a cancellation is accepted but not yet delivered to the harness,
    /// or a Close is accepted and not finished. Work the worker does for its own
    /// purposes, such as observing a finished turn, ends when this is true, so
    /// that the command is not held behind it. A cancellation already delivered
    /// is not held by anything, and is how a cancelled turn ends.
    pub fn undelivered_cancellation_or_close_pending(&self) -> bool {
        self.close_requested()
            || self.snapshot.dispatches.values().any(|dispatch| {
                matches!(
                    dispatch.command,
                    RelayCommand::Cancel
                        | RelayCommand::CancelTurn
                        | RelayCommand::CancelTurnFor { .. }
                        | RelayCommand::CancelTurnTarget { .. }
                        | RelayCommand::ApplyQueuedFor { .. }
                ) && matches!(
                    dispatch.state,
                    RelayDispatchState::Queued | RelayDispatchState::Pending
                )
            })
    }

    fn pending_close_barrier_id(&self) -> Option<&str> {
        self.snapshot.dispatches.values().find_map(|dispatch| {
            if matches!(
                dispatch.state,
                RelayDispatchState::Completed
                    | RelayDispatchState::Rejected
                    | RelayDispatchState::Interrupted
            ) {
                return None;
            }
            match &dispatch.command {
                RelayCommand::Close {
                    barrier_command_id, ..
                } => Some(barrier_command_id.as_str()),
                _ => None,
            }
        })
    }

    /// Start the head of the durable command queue once the relay is idle.
    /// Entries run one at a time; restart recovery precedes previously queued input.
    pub(super) fn promote_next_queued_command(&mut self) -> Result<Option<u64>> {
        use mj_core::relay::dispatch_machine::{
            DispatchEffect, DispatchEvent, DispatchMachine, step,
        };
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let mut effects = step(&mut machine, DispatchEvent::QueuedDispatchHold);
        let Some(DispatchEffect::QueuedDispatchHeld(held)) = effects.pop() else {
            unreachable!("queue hold decision must return a result");
        };
        if self.pending_parked_move.is_some() || self.live_baseline_pending() || held {
            return Ok(None);
        }
        let recovery = self
            .snapshot
            .queued_prompts
            .iter()
            .find(|queued| is_restart_continuation(&queued.command_id))
            .cloned();
        let mut machine = DispatchMachine::borrowed(&self.snapshot);
        let steering_allows_queue = matches!(
            step(
                &mut machine,
                DispatchEvent::SteeringQueueAllowed {
                    command_id: recovery.as_ref().map(|queued| queued.command_id.clone()),
                }
            )
            .pop(),
            Some(DispatchEffect::SteeringQueueAllowed(true))
        );
        // Keep turn-starting entries and configuration queue entries in this
        // durable FIFO during a live turn. Claude's adapter queues mid-cycle
        // prompts internally and cancel may discard them; ACP rejects
        // configuration changes while its prompt loop is running.
        if self.checkpoint_only
            || (recovery.is_some() && !self.is_acp_ready())
            || self.turn_in_progress()
            // A cancel can outlive its prompt result. Drain it before a
            // replacement turn starts, so it cannot reach the newer turn.
            || self.turn_cancellation_pending()
            // Uncertain steering still holds its input, but must not block
            // recovery of the interrupted turn. We never redeliver that input.
            || !steering_allows_queue
            || self.configuration_dispatch_in_progress()
            || self.snapshot.checkpoint_barrier.is_some()
            || matches!(
                self.snapshot.execution,
                RelayExecutionState::Closing | RelayExecutionState::Closed
            )
            || (recovery.is_none() && self.pending_checkpoint_barrier())
            || self.close_requested()
        {
            return Ok(None);
        }
        self.expire_mailbox_hook_lease_at(epoch_millis())?;
        // Interruption atomically transfers the payload to the recovery
        // queue entry, preserving priority across process restarts.
        let Some(queued) = recovery.or_else(|| self.snapshot.queued_prompts.first().cloned())
        else {
            if self.mailbox_wake_is_allowed() {
                let parent_only = if self.is_codex() {
                    self.unleased_pending_mailbox_events()
                        .find(|event| event.wake)
                        .map(|event| event.is_parent_message())
                } else {
                    None
                };
                self.enqueue_mailbox_wake(parent_only)?;
                return self.promote_next_queued_command();
            }
            return Ok(None);
        };
        let queued_ordinal = self
            .snapshot
            .handled_commands
            .get(&queued.command_id)
            .map_or(u64::MAX, |handled| handled.accepted_ordinal);
        if self.snapshot.active_user_shells.keys().any(|command_id| {
            self.snapshot
                .handled_commands
                .get(command_id)
                .is_some_and(|handled| handled.accepted_ordinal < queued_ordinal)
        }) {
            return Ok(None);
        }
        let ordinal = self.append_relay_event(
            Some(&queued.command_id),
            RelayObservation::CommandStarted {
                command_id: queued.command_id.clone(),
                started_at_ms: epoch_millis(),
            },
        )?;
        Ok(Some(ordinal))
    }

    fn mailbox_wake_is_allowed(&self) -> bool {
        self.active_hook_lease.is_none()
            && self.snapshot.mailbox_hook_lease.is_none()
            && self
                .unleased_pending_mailbox_events()
                .any(|event| event.wake)
            && mj_core::activity::can_submit(&self.activity_facts())
            && !self.turn_cancellation_pending()
    }

    pub(super) fn turn_cancellation_pending(&self) -> bool {
        self.snapshot.cancelling_prompt_id.is_some()
            || self.snapshot.dispatches.values().any(|dispatch| {
                matches!(
                    dispatch.command,
                    RelayCommand::Cancel
                        | RelayCommand::CancelTurn
                        | RelayCommand::CancelTurnFor { .. }
                        | RelayCommand::CancelTurnTarget { .. }
                        | RelayCommand::ApplyQueuedFor { .. }
                ) && matches!(
                    dispatch.state,
                    RelayDispatchState::Queued
                        | RelayDispatchState::Pending
                        | RelayDispatchState::InFlight
                )
            })
    }

    fn is_codex(&self) -> bool {
        self.verdict_harness == Some(mj_core::config::HarnessKind::Codex)
    }

    pub(super) fn codex_parent_steering(&self) -> bool {
        self.is_codex()
            && self.mailbox_delivery_mode
                == Some(mj_core::mailbox::MailboxDeliveryMode::ToolBoundary)
            && self.steering_supported == Some(true)
    }

    fn mailbox_command_can_steer(&self, id: &str, command: &RelayCommand) -> bool {
        if !self.is_codex() || !mj_core::continuation::carries_mailbox_wake(id) {
            return true;
        }
        self.codex_parent_steering()
            && matches!(command, RelayCommand::MailboxWake { events }
                if events.iter().all(mj_core::mailbox::MailboxEvent::is_parent_message))
    }

    pub(super) fn unleased_pending_mailbox_events(
        &self,
    ) -> impl Iterator<Item = &mj_core::mailbox::MailboxEvent> {
        let leased_keys: std::collections::HashSet<&str> = self
            .active_hook_lease
            .iter()
            .chain(self.snapshot.mailbox_hook_lease.iter())
            .flat_map(|lease| &lease.events)
            .map(|leased| leased.key.as_str())
            .collect();
        self.snapshot
            .pending_mailbox_events
            .iter()
            .filter(move |event| !leased_keys.contains(event.key.as_str()))
    }

    pub(super) fn pending_mailbox_partition(
        &self,
        parent_partition: Option<bool>,
    ) -> impl Iterator<Item = &mj_core::mailbox::MailboxEvent> {
        self.unleased_pending_mailbox_events().filter(move |event| {
            parent_partition.is_none_or(|parent| event.is_parent_message() == parent)
        })
    }

    fn enqueue_mailbox_wake(&mut self, parent_partition: Option<bool>) -> Result<()> {
        let events: Vec<_> = self
            .pending_mailbox_partition(parent_partition)
            .cloned()
            .collect();
        if !events.iter().any(|event| event.wake) {
            return Ok(());
        }
        let mut random = [0u8; 16];
        getrandom::fill(&mut random)
            .map_err(|error| anyhow!("generate mailbox wake ID: {error}"))?;
        let command_id = mj_core::continuation::GeneratedPrompt::MailboxWake
            .command_id(mj_core::hex::lower_hex(random));
        self.append_relay_event(
            Some(&command_id),
            RelayObservation::CommandQueued {
                command_id: command_id.clone(),
                command: RelayCommand::MailboxWake { events },
                created_at_ms: epoch_millis(),
                insert_at_front: false,
            },
        )?;
        Ok(())
    }

    pub(super) fn pending_hook_steering(
        &self,
        hook_event: &str,
    ) -> Option<(MailboxHookSteering, String)> {
        if hook_event != "PostToolBatch"
            || self.steering_delivery_mode != SteeringDeliveryMode::HookPostToolBatch
        {
            return None;
        }
        let operation = self
            .snapshot
            .steering
            .as_ref()
            .filter(|steering| steering.is_settling())?;
        // A turn being interrupted discards its input; the prompt runs next.
        if self.turn_cancellation_pending() {
            return None;
        }
        if self.snapshot.active_prompt.as_ref()?.command_id != operation.active_prompt_id {
            return None;
        }
        let dispatch = self.snapshot.dispatches.get(&operation.command_id)?;
        if dispatch.state != RelayDispatchState::Pending
            || !matches!(
                &dispatch.command,
                RelayCommand::Steer {
                    active_prompt_id,
                    queued_prompt_id,
                } if active_prompt_id == &operation.active_prompt_id
                    && queued_prompt_id == &operation.queued_prompt_id
            )
        {
            return None;
        }
        let queued = self.snapshot.queued_prompts.first()?;
        if queued.command_id != operation.queued_prompt_id {
            return None;
        }
        let prompt = self
            .snapshot
            .dispatches
            .get(&queued.command_id)?
            .command
            .prompt_blocks()?;
        let text = mj_core::acp::steering_text_context(&prompt)?.to_owned();
        Some((
            MailboxHookSteering {
                command_id: operation.command_id.clone(),
                active_prompt_id: operation.active_prompt_id.clone(),
                queued_prompt_id: operation.queued_prompt_id.clone(),
            },
            text,
        ))
    }

    /// Atomically lease pending mailbox events and eligible Claude steers to
    /// one harness hook.
    ///
    /// A `PostToolUse` drain (Codex) carries a payload only when the worker
    /// resolved the session's provider as accepting tool-boundary delivery;
    /// see `MailboxDeliveryMode::for_codex_provider`. Otherwise it answers
    /// empty and leaves events for turn-boundary delivery (wake turns and
    /// prompt context), so an unresolved or unsafe provider never receives a
    /// developer message between a tool call and its output (#1277).
    /// `PostToolBatch` drains are unaffected.
    pub fn drain_mailbox(
        &mut self,
        hook_event: &str,
        conversation_id: Option<&str>,
    ) -> Result<RelayResponsePayload> {
        self.drain_mailbox_with_initial_steps(hook_event, conversation_id, None)
    }

    pub(super) fn drain_mailbox_with_initial_steps(
        &mut self,
        hook_event: &str,
        conversation_id: Option<&str>,
        initial_num_steps: Option<i64>,
    ) -> Result<RelayResponsePayload> {
        anyhow::ensure!(!self.is_quiesced(), "relay session is quiescing");
        anyhow::ensure!(
            matches!(hook_event, "PostToolUse" | "PostToolBatch"),
            "unsupported mailbox hook event"
        );
        if !super::view::drain_needs_lock(&self.drain_gate_snapshot(), hook_event, conversation_id)
        {
            return Ok(RelayResponsePayload::MailboxDrained {
                lease_id: None,
                text: None,
                count: 0,
                contexts: Vec::new(),
            });
        }
        if let (Some(incoming), Some(expected)) = (
            conversation_id.filter(|id| !id.is_empty()),
            self.snapshot.native_session_id.as_deref(),
        ) && incoming != expected
        {
            return Ok(RelayResponsePayload::MailboxDrained {
                lease_id: None,
                text: None,
                count: 0,
                contexts: Vec::new(),
            });
        }
        if self.harness_turns == HarnessTurnPolicy::Antigravity && hook_event == "PostToolBatch" {
            self.antigravity_pre_invocation(conversation_id, initial_num_steps)?;
        }
        if self.acp_can_steer_mailbox_wake()
            && self
                .unleased_pending_mailbox_events()
                .any(|event| event.wake)
        {
            return Ok(RelayResponsePayload::MailboxDrained {
                lease_id: None,
                text: None,
                count: 0,
                contexts: Vec::new(),
            });
        }
        if hook_event == "PostToolUse"
            && self.mailbox_delivery_mode
                != Some(mj_core::mailbox::MailboxDeliveryMode::ToolBoundary)
        {
            return Ok(RelayResponsePayload::MailboxDrained {
                lease_id: None,
                text: None,
                count: 0,
                contexts: Vec::new(),
            });
        }
        if self.has_live_checkpoint_cut() || self.sealed_by_close() {
            return Ok(RelayResponsePayload::MailboxDrained {
                lease_id: None,
                text: None,
                count: 0,
                contexts: Vec::new(),
            });
        }
        self.expire_mailbox_hook_lease_at(epoch_millis())?;
        if self.active_hook_lease.is_some() || self.snapshot.mailbox_hook_lease.is_some() {
            return Ok(RelayResponsePayload::MailboxDrained {
                lease_id: None,
                text: None,
                count: 0,
                contexts: Vec::new(),
            });
        }
        let reserve_parent = hook_event == "PostToolUse" && self.codex_parent_steering();
        let events: Vec<_> = self
            .pending_mailbox_partition(reserve_parent.then_some(false))
            .cloned()
            .collect();
        let hook_steering = self.pending_hook_steering(hook_event);
        if events.is_empty() && hook_steering.is_none() {
            return Ok(RelayResponsePayload::MailboxDrained {
                lease_id: None,
                text: None,
                count: 0,
                contexts: Vec::new(),
            });
        }
        let mut random = [0u8; 16];
        getrandom::fill(&mut random)
            .map_err(|error| anyhow!("generate mailbox hook lease ID: {error}"))?;
        let lease = mj_core::relay::MailboxHookLease {
            lease_id: format!("mailbox-hook-{}", mj_core::hex::lower_hex(random)),
            events: events.clone(),
            hook_event: hook_event.to_owned(),
            expires_at_ms: epoch_millis()
                .saturating_add(mj_core::mailbox::MAILBOX_HOOK_LEASE_TIMEOUT_MS),
            steering: hook_steering.as_ref().map(|(steering, _)| steering.clone()),
        };
        let mut contexts = Vec::with_capacity(2);
        if !events.is_empty() {
            contexts.push(mj_core::mailbox::render_mailbox_events(&events));
        }
        if let Some((_, text)) = &hook_steering {
            contexts.push(format!(
                "<user_message_sent_while_working>\n{text}\n</user_message_sent_while_working>"
            ));
        }
        let text = contexts.join("\n\n");
        let count = events.len() + usize::from(hook_steering.is_some());
        self.active_hook_lease = Some(lease.clone());
        Ok(RelayResponsePayload::MailboxDrained {
            lease_id: Some(lease.lease_id),
            text: Some(text),
            count,
            contexts: events
                .iter()
                .map(|event| mj_core::relay::MailboxHookContext {
                    key: event.key.clone(),
                    text: mj_core::mailbox::render_mailbox_events(std::slice::from_ref(event)),
                })
                .collect(),
        })
    }

    pub(super) fn ack_mailbox(&mut self, lease_id: &str) -> Result<RelayResponsePayload> {
        anyhow::ensure!(!self.is_quiesced(), "relay session is quiescing");
        let Some(lease) = self.active_hook_lease.as_ref() else {
            return Ok(RelayResponsePayload::MailboxAcknowledged {
                acknowledged: false,
            });
        };
        if lease.lease_id != lease_id {
            return Ok(RelayResponsePayload::MailboxAcknowledged {
                acknowledged: false,
            });
        }
        let events = lease.events.clone();
        let event_keys: Vec<_> = events.iter().map(|event| event.key.clone()).collect();
        let hook_event = lease.hook_event.clone();
        let steering = lease.steering.clone();
        let command_id = steering
            .as_ref()
            .map(|steering| steering.command_id.clone());
        self.append_hook_ack(
            command_id.as_deref(),
            RelayObservation::MailboxEventsDelivered {
                event_keys,
                path: mj_core::mailbox::MailboxDeliveryPath::ToolHook,
                prompt_command_id: None,
                hook_event: Some(hook_event),
                events,
                lease_id: None,
                steering,
            },
        )?;
        Ok(RelayResponsePayload::MailboxAcknowledged { acknowledged: true })
    }

    fn expire_mailbox_hook_lease_at(&mut self, now_ms: i64) -> Result<()> {
        if self
            .active_hook_lease
            .as_ref()
            .or(self.snapshot.mailbox_hook_lease.as_ref())
            .is_some_and(|lease| lease.expires_at_ms <= now_ms)
        {
            self.return_mailbox_hook_lease(mj_core::relay::MailboxHookLeaseReturnReason::Timeout)?;
        }
        Ok(())
    }

    pub fn mailbox_hook_lease_deadline(&self) -> Option<i64> {
        self.active_hook_lease
            .as_ref()
            .or(self.snapshot.mailbox_hook_lease.as_ref())
            .map(|lease| lease.expires_at_ms)
    }

    /// Return an expired hook lease and immediately reconsider the idle wake.
    pub fn expire_mailbox_hook_lease_and_promote(&mut self, now_ms: i64) -> Result<bool> {
        if self
            .mailbox_hook_lease_deadline()
            .is_none_or(|deadline| deadline > now_ms)
        {
            return Ok(false);
        }
        self.expire_mailbox_hook_lease_at(now_ms)?;
        self.promote_next_queued_command()?;
        Ok(true)
    }

    pub(super) fn return_mailbox_hook_lease(
        &mut self,
        reason: mj_core::relay::MailboxHookLeaseReturnReason,
    ) -> Result<()> {
        self.active_hook_lease = None;
        let Some(lease_id) = self
            .snapshot
            .mailbox_hook_lease
            .as_ref()
            .map(|lease| lease.lease_id.clone())
        else {
            return Ok(());
        };
        self.append_relay_event(
            None,
            RelayObservation::MailboxHookLeaseReturned { lease_id, reason },
        )?;
        Ok(())
    }

    /// A promoted configuration change leaves execution idle while it reaches
    /// ACP, so the queue needs its own guard to stay sequential. Completion,
    /// rejection, and interruption all promote the next entry.
    /// Whether any dispatch is still waiting or running. Terminal records stay
    /// in the ledger until the daemon acknowledges their events, so they are
    /// history, not work.
    fn unfinished_dispatch(&self) -> bool {
        self.snapshot.dispatches.values().any(|dispatch| {
            matches!(
                dispatch.state,
                RelayDispatchState::Queued
                    | RelayDispatchState::Pending
                    | RelayDispatchState::InFlight
            )
        })
    }

    pub(super) fn configuration_dispatch_in_progress(&self) -> bool {
        self.snapshot.dispatches.values().any(|dispatch| {
            matches!(
                dispatch.command,
                RelayCommand::SetConfig { .. }
                    | RelayCommand::SetSessionMode { .. }
                    | RelayCommand::RestoreExecutionMode
            ) && matches!(
                dispatch.state,
                RelayDispatchState::Pending | RelayDispatchState::InFlight
            )
        })
    }

    pub(super) fn pending_checkpoint_barrier(&self) -> bool {
        self.pending_checkpoint_barrier_other_than(None)
    }

    pub(super) fn pending_checkpoint_barrier_other_than(&self, command_id: Option<&str>) -> bool {
        self.snapshot.dispatches.iter().any(|(id, dispatch)| {
            command_id != Some(id.as_str())
                && matches!(dispatch.command, RelayCommand::BeginCheckpoint { .. })
                && matches!(
                    dispatch.state,
                    RelayDispatchState::Queued
                        | RelayDispatchState::Pending
                        | RelayDispatchState::InFlight
                )
        })
    }
}

fn mailbox_prompt_eligible(command: &RelayCommand) -> bool {
    command.accepts_prompt_context()
}
