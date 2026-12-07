use super::*;
use crate::chat::{PromptPayload, TurnControlIntent};
use anyhow::Context;
use mj_core::relay::RelayCommand;

impl ActiveChat {
    /// Applies one terminal event and reports what it asked for.
    pub fn handle_event(&mut self, event: Event) -> ChatEventOutcome {
        self.handle_event_result(event)
            .action
            .unwrap_or(ChatEventOutcome::None)
    }

    /// Applies one terminal event, reporting whether the conversation consumed
    /// it and whatever action it asks the host to take.
    pub fn handle_event_result(&mut self, event: Event) -> EventResult<ChatEventOutcome> {
        self.select_elicitation_surface(super::super::ElicitationSurface::Conversation);
        self.handle_surface_event(event)
    }

    /// Handles an event while the host's keyboard focus is on the transcript.
    ///
    /// Only keys are interpreted here. Pointer input keeps its existing route,
    /// so a wheel or a click over the pane still scrolls or selects as before.
    pub fn handle_transcript_event_result(
        &mut self,
        event: Event,
    ) -> EventResult<ChatEventOutcome> {
        let Event::Key(key) = event else {
            return EventResult {
                consumed: false,
                action: None,
            };
        };
        let Some(action) = self.state.handle_transcript_key(key) else {
            return EventResult {
                consumed: false,
                action: None,
            };
        };
        let dispatched = self.dispatch(action);
        self.dispatch_earlier_history();
        self.dispatch_tool_details();
        let action = (!matches!(dispatched, ChatEventOutcome::None)).then_some(dispatched);
        EventResult {
            consumed: true,
            action,
        }
    }

    /// The host routes notification input through the same action dispatcher.
    pub fn handle_elicitation_event(&mut self, event: Event) -> EventResult<ChatEventOutcome> {
        // Geometry belongs to this dialog instance, so a newly arrived form
        // cannot consume keys against the previous form's card rectangle.
        if !self.elicitation_input_available_in(super::super::ElicitationSurface::Notification) {
            return EventResult {
                consumed: false,
                action: None,
            };
        }
        self.select_elicitation_surface(super::super::ElicitationSurface::Notification);
        self.handle_surface_event(event)
    }

    fn handle_surface_event(&mut self, event: Event) -> EventResult<ChatEventOutcome> {
        let action = match &event {
            Event::Key(key) => self.state.handle_key(*key),
            Event::Paste(pasted) => self.state.handle_terminal_paste(pasted),
            Event::Mouse(mouse) => self.state.handle_mouse(*mouse),
            // Resize and focus changes are handled by the host's geometry.
            _ => ChatAction::None,
        };
        let consumed = self.state.event_consumed(&event, &action);
        let dispatched = self.dispatch(action);
        self.dispatch_composer_requests();
        self.dispatch_earlier_history();
        self.dispatch_tool_details();
        let action = (!matches!(dispatched, ChatEventOutcome::None)).then_some(dispatched);
        EventResult {
            consumed: consumed || action.is_some(),
            action,
        }
    }

    /// Called only after the host's startup owner says this is a worker queue item.
    pub fn remove_worker_queued_prompt(
        &mut self,
        id: String,
        text: String,
        kind: mj_core::state::QueuedCommandKind,
    ) {
        let Some(command_id) = self.command_id("remove-prompt") else {
            self.state.fail_queued_prompt_removal(id, text, kind);
            return;
        };
        queue_chat_remote_operation(
            self.remote.operations(),
            ChatRemoteOperation::RemoveQueuedPrompt {
                command_id,
                id,
                text,
                kind,
            },
            &mut self.state,
        );
    }

    pub(super) fn dispatch_tool_details(&mut self) {
        use mj_core::transcript::ToolCallDetailResult;

        let generation = self.state.tool_detail_generation;
        for entry in self.state.pending_tool_detail_requests.drain(..) {
            let (Some(stable_id), Some(revision)) =
                (entry.stable_id.clone(), entry_tool_detail_revision(&entry))
            else {
                continue;
            };
            let session = self.session.clone();
            let updates = self.chat_io_tx.clone();
            mj_core::runtime::spawn(async move {
                let result = async {
                    match session.tool_call_detail(stable_id.clone()).await? {
                        Some(ToolCallDetailResult::Full { body }) => {
                            mj_core::runtime::spawn_blocking(move || {
                                let original =
                                    entry.source.0.as_ref().expect("materialized tool row");
                                let mut full = mj_client::transcript::tool_detail_chat_entry(
                                    original, entry.seq, body,
                                );
                                full.ended_after_interrupt = entry.ended_after_interrupt;
                                full.awaiting_approval = entry.awaiting_approval;
                                Box::new(full)
                            })
                            .await
                            .context("render tool call detail")
                        }
                        Some(ToolCallDetailResult::Unavailable { reason, .. }) => {
                            Err(anyhow::anyhow!(reason))
                        }
                        None => Err(anyhow::anyhow!(
                            "the transcript item is no longer available"
                        )),
                    }
                }
                .await
                .map_err(|error| format!("{error:#}"));
                if let Err(error) = updates.send(ChatIoUpdate::ToolCallDetail {
                    generation,
                    stable_id,
                    revision,
                    result,
                }) {
                    tracing::debug!(%error, "chat closed while loading tool details");
                }
            });
        }
    }

    fn dispatch_earlier_history(&mut self) {
        let Some(reader) = self.state.earlier.as_mut() else {
            if let Some(task) = self.earlier_task.take() {
                task.abort();
            }
            return;
        };
        if !reader.requested || reader.loading {
            return;
        }
        reader.requested = false;
        reader.loading = true;
        reader.error = None;
        let before = reader.before.clone();
        let generation = reader.generation;
        let session = self.session.clone();
        let updates = self.chat_io_tx.clone();
        self.earlier_task = Some(mj_core::runtime::spawn(async move {
            let result = async {
                let page = session.transcript_history(before).await?;
                mj_core::runtime::spawn_blocking(move || {
                    let mut lines = Vec::new();
                    for entry in mj_client::transcript::history_entries(&page) {
                        lines.push(Line::styled(entry.role.to_owned(), theme::title(true)));
                        lines.extend(entry.text.lines().map(|line| {
                            Line::raw(crate::chat::rendering::sanitize_terminal_text(line))
                        }));
                        lines.push(Line::raw(""));
                    }
                    (page.before, lines)
                })
                .await
                .context("history rendering task failed")
            }
            .await
            .map_err(|error: anyhow::Error| format!("{error:#}"));
            if let Err(error) = updates.send(ChatIoUpdate::EarlierMessages { generation, result }) {
                tracing::debug!(%error, "earlier history reader closed");
            }
        }));
    }

    /// A command ID for one remote operation. `None` means the system random
    /// source failed, which leaves the command unsent rather than closing the
    /// view the user is reading.
    pub(crate) fn command_id(&mut self, prefix: &str) -> Option<String> {
        match new_command_id(prefix) {
            Ok(command_id) => Some(command_id),
            Err(error) => {
                self.state
                    .set_notice(format!("Could not identify the command: {error:#}"));
                None
            }
        }
    }

    pub(crate) fn dispatch(&mut self, action: ChatAction) -> ChatEventOutcome {
        match action {
            ChatAction::None => return ChatEventOutcome::None,
            ChatAction::OpenSubagents => return ChatEventOutcome::OpenSubagents,
            ChatAction::OpenReviewers => return ChatEventOutcome::OpenReviewers,
            ChatAction::DismissSubmission { command_id } => {
                self.state.dismiss_submission(&command_id);
            }
            ChatAction::ResendSubmission { command_id } => {
                if self
                    .state
                    .prepare_receipt_retry(&command_id, self.session.session_id())
                {
                    return ChatEventOutcome::Handled;
                }
                if let Some(operation) = self.state.resend_submission(&command_id) {
                    queue_chat_remote_operation(
                        self.remote.operations(),
                        operation,
                        &mut self.state,
                    );
                }
            }
            ChatAction::Prompt(text) => {
                let images = std::mem::take(&mut self.state.submitting_images);
                let files = std::mem::take(&mut self.state.submitting_files);
                if !images.is_empty() && !self.state.prompt_images_supported {
                    restore_unsent_prompt(
                        &mut self.state,
                        PromptPayload {
                            text,
                            images,
                            files,
                        },
                    );
                    self.state
                        .set_notice(super::super::input_state::IMAGE_CAPABILITY_NOTICE);
                    return ChatEventOutcome::Handled;
                }
                let Some(command_id) = self.command_id("prompt") else {
                    restore_unsent_prompt(
                        &mut self.state,
                        PromptPayload {
                            text,
                            images,
                            files,
                        },
                    );
                    return ChatEventOutcome::Handled;
                };

                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::Prompt {
                        command_id,
                        text,
                        images,
                        files,
                    },
                    &mut self.state,
                );
            }
            action @ (ChatAction::Attach { .. } | ChatAction::AttachPaste { .. }) => {
                self.state.dispatch_composer_action(action);
            }
            ChatAction::RunShell(command) => {
                let Some(command_id) = self.command_id("shell") else {
                    restore_unsent_input(&mut self.state, &format!("!{command}"));
                    return ChatEventOutcome::Handled;
                };

                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::RunShell {
                        command_id,
                        command,
                    },
                    &mut self.state,
                );
            }
            ChatAction::RemoveQueuedPrompt { id, text, kind } => {
                return ChatEventOutcome::RecallQueuedPrompt {
                    session_id: self.session_id().to_owned(),
                    id,
                    text,
                    kind,
                };
            }
            ChatAction::StopBackgroundTask { id } => {
                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::StopBackgroundTask { id },
                    &mut self.state,
                );
            }
            ChatAction::GoalControl { action } => {
                let Some(command_id) = self.command_id("goal-control") else {
                    restore_unsent_input(&mut self.state, &format!("/goal {}", action.as_str()));
                    return ChatEventOutcome::Handled;
                };

                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::GoalControl { command_id, action },
                    &mut self.state,
                );
            }
            ChatAction::SetConfig { key, value } => {
                let Some(command_id) = self.command_id("set-config") else {
                    restore_unsent_input(&mut self.state, &config_command_text(&key, &value));
                    return ChatEventOutcome::Handled;
                };

                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::SetConfig {
                        command_id,
                        key,
                        value,
                    },
                    &mut self.state,
                );
            }
            ChatAction::PlanCommand {
                original,
                control,
                requested_active,
                prompt,
            } => {
                let Some(command_id) = self.command_id("plan-mode") else {
                    self.state.plan_command_pending = false;
                    self.state.finish_plan_mode_change(!requested_active);
                    restore_unsent_input(&mut self.state, &original);
                    return ChatEventOutcome::Handled;
                };
                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::PlanCommand {
                        command_id,
                        original,
                        control,
                        requested_active,
                        prompt,
                    },
                    &mut self.state,
                );
            }
            ChatAction::TurnControl(command) => {
                let Some(command_id) = self.command_id("turn-control") else {
                    return ChatEventOutcome::Handled;
                };
                self.state.turn_control_submitting = true;
                match &command {
                    RelayCommand::CancelTurnTarget { target } => {
                        self.state.turn_control_awaiting_state =
                            Some((command_id.clone(), Some(target.clone())));
                    }
                    RelayCommand::CancelTurnFor { active_prompt_id }
                    | RelayCommand::ApplyQueuedFor {
                        active_prompt_id, ..
                    } => {
                        self.state.turn_control_target = Some(active_prompt_id.clone());
                        self.state.turn_control_awaiting_state = Some((command_id.clone(), None));
                    }
                    _ => {}
                }
                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::Cancel {
                        command_id,
                        intent: TurnControlIntent::Cancel,
                        cancel_agent: true,
                        command: Some(command),
                        shell_command_ids: Vec::new(),
                    },
                    &mut self.state,
                );
            }
            ChatAction::Cancel => {
                let Some(command_id) = self.command_id("cancel") else {
                    return ChatEventOutcome::Handled;
                };
                let intent = self.state.turn_control_intent();
                let command = self.state.escape_command();
                if command.is_none() && self.state.active_user_shell_ids().is_empty() {
                    return ChatEventOutcome::Handled;
                }
                let cancel_agent = command.is_some()
                    && (self.state.turn_controls.is_some()
                        || self.state.prompt_in_flight()
                        || self.state.harness_turn_stoppable()
                        || self.state.session_activity.capacity_retry.is_some()
                        || self.state.session_activity.quota_recovery.is_some());
                self.state.turn_control_submitting = true;
                self.state.turn_control_error = None;
                self.state.turn_control_target = self.state.active_prompt_id.clone();
                self.state.turn_control_awaiting_state = match &command {
                    Some(RelayCommand::CancelTurnTarget { target }) => {
                        Some((command_id.clone(), Some(target.clone())))
                    }
                    _ => self
                        .state
                        .active_prompt_id
                        .as_ref()
                        .map(|_| (command_id.clone(), None)),
                };

                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::Cancel {
                        command_id,
                        intent,
                        command,
                        cancel_agent,
                        shell_command_ids: self.state.active_user_shell_ids(),
                    },
                    &mut self.state,
                );
            }
            ChatAction::StartTurnReview => self.request_turn_review(),
            ChatAction::TurnReview(intent) => self.run_turn_review(intent),
            ChatAction::RespondReviewerElicitation { draft, response } => {
                self.answer_reviewer(
                    draft.reviewer_role.clone(),
                    draft.request().id.clone(),
                    response,
                    Some(draft),
                );
            }
            ChatAction::RespondElicitation { request, response } => {
                let plan_followup = self.state.plan_review_followup(&request, &response);

                queue_chat_remote_operation(
                    self.remote.operations(),
                    ChatRemoteOperation::RespondElicitation {
                        request,
                        response,
                        plan_followup,
                    },
                    &mut self.state,
                );
            }
            ChatAction::OpenLink(url) => {
                self.state
                    .set_notice(format!("Opening {url} in the browser…"));
                let updates = self.chat_io_tx.clone();
                let launch_url = url.clone();
                // The launcher can wait on the browser process. A plain
                // thread, unlike a Tokio blocking task, cannot hold runtime
                // shutdown open while it waits.
                let spawned = std::thread::Builder::new()
                    .name("mj-chat-browser".to_owned())
                    .spawn(move || {
                        if let Err(error) = webbrowser::open(&launch_url) {
                            let failed = ChatIoUpdate::LinkOpenFailed {
                                url: launch_url,
                                error: error.to_string(),
                            };
                            if let Err(error) = updates.send(failed) {
                                tracing::debug!(%error, "chat closed before a link failure arrived");
                            }
                        }
                    });
                if let Err(error) = spawned {
                    self.state
                        .set_notice(format!("Could not open {url}: {error}"));
                }
            }
            ChatAction::CopyLink(url) => {
                let notice =
                    format!("Copied {url} · only http and https links open in the browser");
                return ChatEventOutcome::CopyText { text: url, notice };
            }
            ChatAction::PasteFromClipboard => {
                self.state
                    .dispatch_composer_action(ChatAction::PasteFromClipboard);
            }

            ChatAction::ToggleVoice => {
                if let Some(cancel) = self.voice_cancel.as_ref() {
                    let (command, notice) = if self.voice_finishing {
                        (crate::speech::VoiceCommand::Cancel, "Cancelling dictation…")
                    } else {
                        self.voice_finishing = true;
                        (
                            crate::speech::VoiceCommand::Finish,
                            "Finishing dictation… click the microphone again to cancel",
                        )
                    };
                    if let Err(error) = cancel.send(command) {
                        self.state
                            .set_notice(format!("Dictation worker stopped: {error}"));
                    } else {
                        self.state.set_notice(notice);
                    }
                } else if self.state.voice_available {
                    let (cancel_tx, cancel_rx) = std::sync::mpsc::channel();
                    self.voice_cancel = Some(cancel_tx);
                    self.voice_finishing = false;
                    self.state.voice_active = true;
                    self.state
                        .set_notice("Starting microphone… click it again to transcribe");
                    spawn_dictation(
                        self.context
                            .as_ref()
                            .map(|context| context.session.last_profile.clone())
                            .unwrap_or_default(),
                        self.voice_updates_tx.clone(),
                        cancel_rx,
                    );
                }
            }
            // Moving the keyboard to another pane is not leaving the
            // conversation: it stays on screen, so nothing is detached and
            // dictation keeps running.
            ChatAction::CycleFocus { reverse } => {
                return ChatEventOutcome::CycleFocus { reverse };
            }
            ChatAction::QuitDetach => return self.detach(),
        }
        ChatEventOutcome::Handled
    }

    /// Switches the transcript between rendered Markdown and raw source.
    ///
    /// The key that runs this belongs to the host's command registry, so the
    /// host calls it directly rather than through a composer key.
    pub fn toggle_transcript_rendering(&mut self) {
        self.state.toggle_render_mode();
    }

    /// Interrupts the running turn, exactly as Esc in the composer does.
    /// Returns `false` when there is no turn to interrupt, or an interrupt
    /// is already on its way, so the host can say so.
    ///
    /// The command that runs this belongs to the host's registry, so it
    /// answers from the palette and from a pane as well as from the composer.
    pub fn interrupt_turn(&mut self) -> bool {
        if self.state.turn_control_pending() || !self.state.turn_interruptible() {
            return false;
        }
        let action = self.state.interrupt_action();
        if action == ChatAction::None && !self.state.turn_control_dialog_open {
            return false;
        }
        let _ = self.dispatch(action);
        true
    }

    /// Starts, finishes or cancels dictation, exactly as clicking the
    /// microphone does. Nothing happens while dictation is unavailable and no
    /// recording is running; then the answer is why, for the host to put in
    /// its shared notices as it does for every chord that cannot run, so the
    /// reason is kept in Recent messages rather than cut at the edge of this
    /// conversation's own status line (launch finding R5-6).
    pub fn toggle_dictation(&mut self) -> Option<String> {
        let action = self.state.dictation_toggle_action();
        if action == ChatAction::None {
            let reason = self.dictation_unavailable_notice();
            tracing::info!(
                session_id = %self.session_id(),
                %reason,
                "dictation key pressed while dictation is unavailable"
            );
            return Some(reason);
        }
        // Dictation never asks the host to leave the conversation, so there
        // is no outcome to forward.
        let _ = self.dispatch(action);
        None
    }

    /// Leaves the conversation: stops any dictation and reports how far the
    /// transcript has been read, which the host turns into the session's read
    /// receipt and its saved draft.
    ///
    /// The detach key is a host binding, so the host catches it before the
    /// composer sees the key and calls this directly; `/detach` reaches it
    /// through [`ChatAction::QuitDetach`]. Both paths must do the same
    /// bookkeeping.
    pub fn detach(&mut self) -> ChatEventOutcome {
        self.cancel_dictation();
        ChatEventOutcome::QuitDetach {
            last_seen_event_ordinal: detach_chat(&mut self.state),
        }
    }
}
