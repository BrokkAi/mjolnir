//! Single owner of relay observation classification and transition routing.
//!
//! Both the live worker commit path and legacy replay call
//! [`RelayObservation::stateful`] and [`RelaySnapshot::apply_stateful_observation`]
//! so frontier-only fast paths and replay can never disagree on which
//! observations mutate durable state or which domain method handles them.

use anyhow::Result;

use super::*;

/// Proof token witnessing that a [`RelayObservation`] mutates durable snapshot
/// payload beyond the event frontier.
#[derive(Debug, Clone, Copy)]
pub struct StatefulObservation<'a>(&'a RelayObservation);

impl RelayObservation {
    /// Classify whether this observation moves durable relay state beyond the
    /// event frontier (`latest_ordinal` / `latest_digest`).
    ///
    /// Assistant text also updates bounded authorization evidence. Other
    /// transcript observations only advance the frontier and return `None`.
    pub fn stateful(&self) -> Option<StatefulObservation<'_>> {
        let mutates_state = match self {
            RelayObservation::QuestionTargetUpdated { .. }
            | RelayObservation::QuestionLocatorFinished { .. }
            | RelayObservation::ManagedSubagentConfigured { .. }
            | RelayObservation::WorkLivenessChanged { .. }
            | RelayObservation::HandbackCheckStarted { .. }
            | RelayObservation::TurnAssessmentUpdated { .. }
            | RelayObservation::SteeringUnconfirmed { .. }
            | RelayObservation::AgentInitialized { .. }
            | RelayObservation::SessionOpened { .. }
            | RelayObservation::SessionConfigured { .. }
            | RelayObservation::SessionModesConfigured { .. }
            | RelayObservation::CommandQueued { .. }
            | RelayObservation::CommandStarted { .. }
            | RelayObservation::CommandCompleted { .. }
            | RelayObservation::RetryAssessmentStarted { .. }
            | RelayObservation::RetryAssessmentResolved { .. }
            | RelayObservation::CommandRejected { .. }
            | RelayObservation::CommandInterrupted { .. }
            | RelayObservation::MailboxHookLeaseCreated { .. }
            | RelayObservation::MailboxHookLeaseReturned { .. }
            | RelayObservation::MailboxEventsDelivered { .. }
            | RelayObservation::ConfigurationUpdated { .. }
            | RelayObservation::CheckpointReady { .. }
            // A restart ends any turn the harness started on its own, so it now
            // moves durable state instead of only the frontier.
            | RelayObservation::SessionRestarted
            | RelayObservation::HarnessTurnStarted { .. }
            | RelayObservation::HarnessTurnSettled { .. }
            | RelayObservation::GuardianReviewed { .. }
            | RelayObservation::ElicitationRequested { .. }
            | RelayObservation::ElicitationResolved { .. }
            | RelayObservation::ElicitationsCleared
            | RelayObservation::Closing
            | RelayObservation::Closed => true,
            RelayObservation::SessionUpdate { update } => session_update_changes_state(update),
            RelayObservation::NativeAgent { event } => {
                !matches!(event, crate::native_agent::NativeAgentEvent::Update { .. })
            }
            RelayObservation::PermissionAutoApproved { .. }
            | RelayObservation::SessionFault { .. }
            | RelayObservation::Warning { .. }
            | RelayObservation::UserShellOutput { .. }
            | RelayObservation::TerminalOutput { .. }
            | RelayObservation::Notice { .. } => false,
        };
        mutates_state.then_some(StatefulObservation(self))
    }
}

/// Whether applying this observation moves durable relay state beyond the
/// event frontier.
pub fn observation_changes_state(observation: &RelayObservation) -> bool {
    observation.stateful().is_some()
}

impl RelaySnapshot {
    /// Apply a classified stateful observation to this snapshot.
    ///
    /// Callers advance the event frontier separately via [`Self::advance_frontier`].
    pub fn apply_stateful_observation(
        &mut self,
        stateful: StatefulObservation<'_>,
        ordinal: u64,
        recorded_at_ms: i64,
        digest: &str,
    ) -> Result<()> {
        match stateful.0 {
            RelayObservation::ManagedSubagentConfigured { managed } => {
                self.apply_managed_subagent_configured(*managed)
            }
            RelayObservation::WorkLivenessChanged { liveness } => {
                self.apply_work_liveness_changed(liveness.clone())
            }
            RelayObservation::QuestionTargetUpdated {
                question,
                question_message,
            } => self.apply_question_target_updated(
                question.completed_ordinal,
                question_message,
                ordinal,
            ),
            RelayObservation::QuestionLocatorFinished {
                completed_ordinal,
                question_message,
            } => self.apply_question_locator_finished(
                *completed_ordinal,
                question_message.as_deref(),
                ordinal,
            ),
            RelayObservation::HandbackCheckStarted { assignment_id } => {
                self.apply_handback_check_started(assignment_id)
            }
            RelayObservation::TurnAssessmentUpdated { assessment } => {
                self.apply_turn_assessment_updated(assessment, ordinal, recorded_at_ms)?
            }
            RelayObservation::SteeringUnconfirmed {
                command_id,
                message,
            } => self.apply_steering_unconfirmed(command_id, message)?,
            RelayObservation::AgentInitialized {
                capabilities,
                agent_info,
                runtime,
                ..
            } => self.apply_agent_initialized(
                capabilities,
                agent_info.as_ref(),
                runtime.as_ref(),
                ordinal,
                recorded_at_ms,
            ),
            RelayObservation::SessionOpened {
                native_session_id,
                native_continuity_lost,
                resumed,
                replaced_unused_native_session_id,
            } => self.apply_session_opened(
                native_session_id,
                *native_continuity_lost,
                *resumed,
                replaced_unused_native_session_id.as_deref(),
                ordinal,
            ),
            RelayObservation::SessionConfigured { config_options } => {
                self.apply_session_configured(config_options)
            }
            RelayObservation::SessionModesConfigured { modes } => {
                self.apply_session_modes_configured(modes.as_ref())
            }
            RelayObservation::CommandQueued {
                command_id,
                command,
                created_at_ms,
                insert_at_front,
            } => self.apply_command_queued(
                command_id,
                command,
                *created_at_ms,
                *insert_at_front,
                ordinal,
                recorded_at_ms,
            )?,
            RelayObservation::CommandStarted {
                command_id,
                started_at_ms,
            } => self.apply_command_started(command_id, *started_at_ms)?,
            RelayObservation::CommandCompleted {
                command_id,
                outcome,
                command: observed_kind,
                barrier_command_id: observed_barrier,
            } => self.apply_command_completed(
                command_id,
                *observed_kind,
                observed_barrier.as_deref(),
                outcome,
                ordinal,
                recorded_at_ms,
            )?,
            RelayObservation::RetryAssessmentStarted {
                command_id,
                evidence,
            } => self.apply_retry_assessment_started(command_id, evidence, ordinal)?,
            RelayObservation::RetryAssessmentResolved {
                command_id,
                assessment_ordinal,
                retryable,
            } => self.apply_retry_assessment_resolved(
                command_id,
                *assessment_ordinal,
                *retryable,
                ordinal,
                recorded_at_ms,
            ),
            RelayObservation::CommandRejected {
                command_id,
                command,
                message,
                ..
            } => self.apply_command_rejected(command_id, *command, message, ordinal)?,
            RelayObservation::CommandInterrupted {
                command_id,
                command,
                message,
                reason,
                continuation_id,
            } => self.apply_command_interrupted(
                command_id,
                *command,
                message,
                *reason,
                continuation_id.as_deref(),
                ordinal,
                recorded_at_ms,
            )?,
            RelayObservation::ConfigurationUpdated { key, value } => {
                self.apply_configuration_updated(key, value)
            }
            RelayObservation::CheckpointReady {
                command_id,
                through,
            } => self.apply_checkpoint_ready(command_id, *through, ordinal, digest)?,
            RelayObservation::HarnessTurnStarted { started_at_ms } => {
                self.apply_harness_turn_started(*started_at_ms, ordinal)
            }
            RelayObservation::HarnessTurnSettled {
                prompt_in_flight,
                autonomous,
                ..
            } => self.apply_harness_turn_settled(
                *prompt_in_flight,
                autonomous.as_ref(),
                ordinal,
                recorded_at_ms,
            ),
            RelayObservation::SessionRestarted => self.apply_session_restarted(),
            RelayObservation::Closing => self.apply_closing(),
            RelayObservation::Closed => self.apply_closed(),
            RelayObservation::SessionUpdate { update } => {
                let changed = self.apply_session_update(update, ordinal)?;
                debug_assert!(changed, "stateful SessionUpdate must mutate snapshot state");
            }
            RelayObservation::NativeAgent { event } => {
                let changed = self.apply_native_agent_event(event);
                debug_assert!(
                    changed,
                    "stateful NativeAgent event must mutate snapshot state"
                );
            }
            RelayObservation::GuardianReviewed { review } => self.apply_guardian_reviewed(review),
            RelayObservation::ElicitationRequested { request } => {
                self.apply_elicitation_requested(request)
            }
            RelayObservation::ElicitationResolved {
                elicitation_id,
                action,
                reply,
                answers,
                permission_decision,
            } => self.apply_elicitation_resolved(
                elicitation_id,
                action,
                reply.as_deref(),
                answers.as_deref(),
                *permission_decision,
                ordinal,
            ),
            RelayObservation::ElicitationsCleared => self.apply_elicitations_cleared(),
            RelayObservation::MailboxHookLeaseCreated { lease } => {
                self.apply_mailbox_hook_lease_created(lease)?
            }
            RelayObservation::MailboxHookLeaseReturned { lease_id, .. } => {
                self.apply_mailbox_hook_lease_returned(lease_id)?
            }
            RelayObservation::MailboxEventsDelivered {
                event_keys,
                path,
                prompt_command_id,
                hook_event,
                events,
                lease_id,
                steering,
            } => self.apply_mailbox_events_delivered(
                event_keys,
                path,
                prompt_command_id.as_deref(),
                hook_event.as_deref(),
                events,
                lease_id.as_deref(),
                steering.as_ref(),
                ordinal,
            )?,
            RelayObservation::PermissionAutoApproved { .. }
            | RelayObservation::SessionFault { .. }
            | RelayObservation::Warning { .. }
            | RelayObservation::UserShellOutput { .. }
            | RelayObservation::TerminalOutput { .. }
            | RelayObservation::Notice { .. } => {
                unreachable!("frontier-only observation cannot construct StatefulObservation");
            }
        }
        Ok(())
    }
}
