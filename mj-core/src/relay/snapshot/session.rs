//! Session observation helpers.

use super::assessment::clear_notifications;
use super::*;

pub fn session_update_changes_state(update: &SessionUpdate) -> bool {
    matches!(
        update,
        SessionUpdate::AvailableCommandsUpdate(_)
            | SessionUpdate::ConfigOptionUpdate(_)
            | SessionUpdate::CurrentModeUpdate(_)
            | SessionUpdate::SessionInfoUpdate(_)
            | SessionUpdate::AgentMessageChunk(_)
    )
}

pub(super) fn record_catalogue_mode(snapshot: &mut RelaySnapshot) {
    if let Some(mode) = crate::acp::surface::config_current_value(&snapshot.config_options, "mode")
    {
        snapshot.config.insert("mode".into(), mode);
    }
}

impl RelaySnapshot {
    pub fn apply_native_agent_event(
        &mut self,
        event: &crate::native_agent::NativeAgentEvent,
    ) -> bool {
        let snapshot = self;

        use crate::native_agent::{NativeAgent, NativeAgentEvent, NativeAgentState};
        match event {
            NativeAgentEvent::Availability { reports, complete } => {
                for agent in snapshot.native_agents.values_mut() {
                    agent.apply_availability(reports, *complete);
                }
            }
            NativeAgentEvent::Spawned {
                session_id,
                parent_session_id,
                name,
                task,
                capabilities,
            } => {
                snapshot
                    .native_agent_replay
                    .as_mut()
                    .unwrap_or(&mut snapshot.native_agents)
                    .insert(
                        session_id.clone(),
                        NativeAgent {
                            availability: Default::default(),
                            availability_reason: None,
                            stable_id: None,
                            owner_session_id: snapshot.session_id.clone(),
                            session_id: session_id.clone(),
                            parent_session_id: parent_session_id.clone(),
                            name: name.clone(),
                            task: task.clone(),
                            capabilities: capabilities.clone(),
                            state: NativeAgentState::Running,
                        },
                    );
            }
            NativeAgentEvent::State { session_id, state } => {
                if let Some(agent) = snapshot
                    .native_agent_replay
                    .as_mut()
                    .unwrap_or(&mut snapshot.native_agents)
                    .get_mut(session_id)
                {
                    agent.state = *state;
                }
            }
            NativeAgentEvent::ReplayBegin | NativeAgentEvent::Disconnected => {
                snapshot.native_agent_replay =
                    matches!(event, NativeAgentEvent::ReplayBegin).then(BTreeMap::new);
                for agent in snapshot.native_agents.values_mut() {
                    agent.invalidate_availability();
                    if agent.state == NativeAgentState::Running {
                        agent.state = NativeAgentState::Disconnected;
                    }
                }
            }
            NativeAgentEvent::ReplayCommit => {
                if let Some(mut replayed) = snapshot.native_agent_replay.take() {
                    for agent in replayed.values_mut() {
                        agent.finish_replay();
                    }
                    snapshot.native_agents.extend(replayed);
                }
            }
            NativeAgentEvent::Update { .. } => {}
        }

        !matches!(event, crate::native_agent::NativeAgentEvent::Update { .. })
    }
}

impl RelaySnapshot {
    pub fn apply_agent_initialized(
        &mut self,
        capabilities: &AgentCapabilities,
        agent_info: Option<&Implementation>,
        runtime: Option<&crate::harness_runtime::RuntimeIdentity>,
        ordinal: u64,
        recorded_at_ms: i64,
    ) {
        let snapshot = self;

        snapshot.agent_capabilities = Some(Box::new(capabilities.clone()));
        snapshot.agent_info = agent_info.cloned();
        snapshot.runtime = runtime.map(|identity| crate::harness_runtime::RuntimeReceipt {
            identity: identity.clone(),
            event_ordinal: ordinal,
            observed_at_ms: recorded_at_ms,
        });
    }
    pub fn apply_session_opened(
        &mut self,
        native_session_id: &str,
        native_continuity_lost: bool,
        resumed: bool,
        replaced_unused_native_session_id: Option<&str>,
        ordinal: u64,
    ) {
        let snapshot = self;

        // This bridge may have opened live forms before session/open
        // completed. Bridge exit/restart retires old responders, not open.
        snapshot.continuation.suppressed = true;
        if native_continuity_lost {
            snapshot.continuation.quota_recovery = None;
            snapshot.continuation.quota_suppressed = true;
            snapshot.continuation.withdrawn_ordinal = Some(ordinal);
        }
        // Read this before the id is overwritten. A same-id reopen with no
        // version-1 evidence still uses the legacy sticky flag.
        let same_id = snapshot.native_session_id.as_deref() == Some(native_session_id);
        snapshot.native_session_id = Some(native_session_id.to_owned());
        snapshot.native_session_opened_ordinal = Some(ordinal);
        snapshot.restored_native_session_unused = false;
        // A normal open clears the flag; only the fallback sets it.
        snapshot.native_continuity_lost = native_continuity_lost;
        snapshot.replaced_unused_native_session_id =
            replaced_unused_native_session_id.map(str::to_owned);
        // A resumed thread was not created here, so this journal cannot
        // show everything the thread contains. Replacing it would discard
        // native history. `native_session_used` resets on ContextCleared
        // and on a non-resumed open of a new native session id.
        let usage = if resumed {
            snapshot.native_session_used = true;
            NativeSessionUse::Used
        } else if let Some(evidence) = snapshot.native_use_evidence.as_ref().filter(|evidence| {
            evidence.version == 1 && evidence.native_session_id == native_session_id
        }) {
            evidence.usage
        } else if same_id && snapshot.native_session_used {
            // Legacy journals proved this same id was used before evidence
            // existed. Keep that protection.
            NativeSessionUse::Unknown
        } else {
            // session/new created an empty identity (cross-harness Move,
            // or the native_continuity_lost replacement).
            snapshot.native_session_used = false;
            NativeSessionUse::Unused
        };
        snapshot.record_native_use(usage);
    }
    pub fn apply_session_configured(&mut self, config_options: &[SessionConfigOption]) {
        let snapshot = self;

        snapshot.config_options = std::sync::Arc::new(config_options.to_vec());
        record_catalogue_mode(snapshot);
    }
    pub fn apply_session_modes_configured(&mut self, modes: Option<&SessionModeState>) {
        let snapshot = self;

        snapshot.modes = modes.cloned();
        if let Some(mode) =
            crate::acp::surface::config_current_value(&snapshot.config_options, "mode")
                .or_else(|| modes.map(|modes| modes.current_mode_id.to_string()))
        {
            // Initial negotiation prefers the ACP option over legacy modes,
            // as the live runtime does. Later CurrentModeUpdate is ordered.
            snapshot.config.insert("mode".into(), mode);
        }
    }
    pub fn apply_configuration_updated(&mut self, key: &str, value: &str) {
        let snapshot = self;

        snapshot.config.insert(key.to_owned(), value.to_owned());
        // Keep the accepted model/effort pair coherent however the change
        // arrived. A selector Hel applied for itself has no `SetConfig`
        // command to fold in afterwards, and a model change can retire
        // the effort the session had stored.
        crate::acp::AcceptedSessionConfig::record_completed(
            &mut snapshot.config,
            key,
            value,
            &snapshot.config_options,
        );
    }
}

impl RelaySnapshot {
    pub fn apply_session_update(
        &mut self,
        update: &SessionUpdate,
        ordinal: u64,
    ) -> anyhow::Result<bool> {
        let snapshot = self;
        match update {
            SessionUpdate::SessionInfoUpdate(_) => {
                snapshot.goal.apply(update)?;
            }
            SessionUpdate::AvailableCommandsUpdate(update) => {
                snapshot.available_commands =
                    std::sync::Arc::new(update.available_commands.clone());
            }
            SessionUpdate::ConfigOptionUpdate(update) => {
                snapshot.config_options = std::sync::Arc::new(update.config_options.clone());
                record_catalogue_mode(snapshot);
            }
            SessionUpdate::CurrentModeUpdate(update) => {
                if let Some(modes) = snapshot.modes.as_mut() {
                    modes.current_mode_id = update.current_mode_id.clone();
                }
                snapshot
                    .config
                    .insert("mode".to_owned(), update.current_mode_id.to_string());
            }
            _ => {}
        }

        if let SessionUpdate::AgentMessageChunk(chunk) = update
            && let ContentBlock::Text(text) = &chunk.content
            && let Some(context) = &mut snapshot.assessment_context
        {
            Arc::make_mut(context).assistant(
                chunk.message_id.as_ref().map(|id| id.0.as_ref()),
                ordinal,
                &text.text,
            );
        }

        Ok(session_update_changes_state(update))
    }
}

impl RelaySnapshot {
    pub fn apply_elicitation_requested(&mut self, request: &ElicitationRequest) {
        self.finalize_steering_and_cancelling();
        let snapshot = self;

        snapshot.assessment_questions.insert(request.id.clone());
        snapshot
            .pending_elicitations
            .insert(request.id.clone(), Some(request.clone()));
    }
    pub fn apply_elicitation_resolved(
        &mut self,
        elicitation_id: &str,
        action: &str,
        reply: Option<&str>,
        answers: Option<&[crate::guardian::TrustedUserAnswerField]>,
        permission_decision: Option<crate::guardian::ManualPermissionDecision>,
        ordinal: u64,
    ) {
        self.finalize_steering_and_cancelling();
        let snapshot = self;

        let pending = snapshot.assessment_questions.remove(elicitation_id);
        if pending
            && action == "cancel"
            && elicitation_id.starts_with(crate::elicitation::TOOL_PERMISSION_ID_PREFIX)
        {
            // Permission Cancel and relay Cancel stop the same accepted
            // prompt. Restart recovery reads this single durable fact.
            snapshot.cancelling_prompt_id = snapshot
                .active_prompt
                .as_ref()
                .map(|prompt| prompt.command_id.clone());
        }
        let pending_request = snapshot
            .pending_elicitations
            .remove(elicitation_id)
            .flatten();
        use crate::guardian::TrustedUserInput;
        if let Some(input) = TrustedUserInput::from_elicitation(
            // Legacy bridges could reuse IDs. The ordinal distinguishes their answers.
            format!("elicitation:{}:{elicitation_id}", ordinal),
            elicitation_id,
            pending_request.as_ref(),
            action,
            permission_decision,
            reply,
            answers,
        ) {
            let inputs = &mut snapshot.trusted_user_inputs;
            inputs.push(input);
            let retained = TrustedUserInput::retained_count(inputs.iter());
            inputs.drain(..inputs.len() - retained);
        }
        if reply.is_some() {
            clear_notifications(snapshot, ordinal);
            if let Some(context) = &mut snapshot.assessment_context {
                Arc::make_mut(context).set_aside_replies(true);
            }
        }
    }
    pub fn apply_elicitations_cleared(&mut self) {
        self.finalize_steering_and_cancelling();
        let snapshot = self;

        snapshot.assessment_questions.clear();
        snapshot.pending_elicitations.clear();
    }
}
