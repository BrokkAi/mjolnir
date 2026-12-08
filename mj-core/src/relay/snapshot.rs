//! The deterministic relay state machine: commands, events, observations,
//! and the snapshot they fold into. Domain methods own state transitions;
//! `transition` classifies observations and applies stateful transitions.
//! The byte-budget and digest machinery keeps wire events verifiable and
//! within budget.
//! Nothing in this module touches the filesystem.

use std::collections::{BTreeMap, BTreeSet};
use std::sync::Arc;

use agent_client_protocol::schema::ProtocolVersion as AcpProtocolVersion;
use agent_client_protocol::v1::schema::{
    AgentCapabilities, AvailableCommand, ContentBlock, Implementation, SessionConfigOption,
    SessionModeState, SessionUpdate,
};
use serde::{Deserialize, Serialize};

use crate::activity::WorkerReplacement;
use crate::attention::NotificationStack;
use crate::config::HarnessKind;
use crate::elicitation::ElicitationRequest;
use crate::mailbox::{MailboxDeliveryPath, MailboxEvent};

use super::capacity::{CapacityRetry, RetryAssessment};

use super::{
    RELAY_EVENT_DIGEST_DOMAIN, RELAY_EVENT_DIGEST_DOMAIN_V2, RELAY_EVENT_GENESIS_DIGEST,
    RELAY_STATE_VERSION, RELAY_TRUNCATION_FLOOR,
};

// This file holds the command, event and snapshot types. The machinery that
// works on them is split by responsibility and re-exported here, so every
// path a caller already uses stays the same: `budget` holds the byte budgets
// and the truncation that keeps them, `digest` the event digest chain and its
// validation, and `transition` the stateful observation transitions.
pub(super) mod assessment;
mod budget;
mod commands;
mod digest;
mod mailbox;
mod session;
mod transition;
mod turn_control;

pub use assessment::*;
pub use budget::*;
pub use commands::*;
pub use digest::*;
pub use session::*;
pub use transition::*;
pub use turn_control::*;

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(
    tag = "type",
    content = "data",
    rename_all = "snake_case",
    deny_unknown_fields
)]
pub enum RelayCommand {
    SetReviewOpen {
        open: bool,
    },
    RecordLocalHandback {
        handback: crate::subagent::SubagentHandback,
    },
    RecordLocalFinish {
        receipt: crate::subagent::LocalFinishReceipt,
    },
    /// Durable installation of hidden context before the first prompt.
    InstallPromptContext {
        text: String,
    },
    /// Seed exact retained authorization history at the controller's verified frontier.
    SeedAssessmentContext {
        expected: RelayCursor,
        context: Box<crate::assessment::ContextHistory>,
    },
    /// Dismiss only the inferred question belonging to this completed turn.
    DismissQuestion {
        question: crate::assessment::InferredQuestion,
    },
    /// Clear the stack observed at this exact revision.
    ClearNotifications {
        revision: u64,
    },
    /// Reclaim Important entries covered by the daemon's durable read cursor.
    NotificationsRead {
        through: u64,
    },
    /// Start an empty native conversation, preserving the logical session.
    ClearContext,
    Prompt {
        prompt: Vec<ContentBlock>,
    },
    /// Legacy protocol-39 command, decoded and replayed without changing state.
    SetSubagentWait {
        active_prompt_id: String,
        waiting: bool,
    },
    /// Deliver the fixed reminder only while this completed turn is still current.
    HandbackReminder {
        completed_command_id: String,
        completed_ordinal: u64,
        /// Rendered lines for work processes the child left running. Empty
        /// gives the fixed text. Only sent to workers at protocol 67 or later:
        /// older workers reject unknown fields.
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        running: Vec<String>,
    },
    /// Prompt a child Mjolnir is holding for its own background work, only
    /// while this completed turn (the reminder turn) is still current.
    HoldFollowUp {
        completed_command_id: String,
        completed_ordinal: u64,
        kind: crate::subagent::HoldFollowUpKind,
        running: Vec<String>,
    },
    /// Add one event to the durable mailbox. Pending keys and recently
    /// delivered keys are deduplicated by the relay.
    DeliverMailboxEvent {
        event: MailboxEvent,
    },
    /// A worker-created prompt that carries mailbox events selected at an
    /// idle turn boundary. Queueing this command is the durable wake claim.
    MailboxWake {
        events: Vec<MailboxEvent>,
    },
    /// A fixed prompt admitted only against the exact classified state.
    ContinueAuthorizedWork {
        expected: RelayCursor,
        user_command_id: String,
        completed_command_id: String,
        attempt: u8,
    },
    SetQuotaRecovery {
        expected: RelayCursor,
        recovery: Option<Box<crate::continuation::QuotaRecovery>>,
    },
    ResumeAfterQuota {
        expected: RelayCursor,
        completed_command_id: String,
    },
    RunUserShell {
        command: String,
    },
    CancelUserShell {
        shell_command_id: String,
    },
    RemoveQueuedPrompt {
        queued_command_id: String,
    },
    ClearQueuedPrompts,
    SetConfig {
        key: String,
        value: String,
    },
    /// Restore the worker's saved execution policy after planning.
    RestoreExecutionMode,
    /// Native goal control delivered independently of the prompt queue.
    GoalControl {
        action: crate::goal::GoalControlAction,
    },
    /// Opaque ACP `session/set_mode` id. Hel uses it for harnesses whose plan
    /// mode is a session mode rather than an advertised slash command.
    SetSessionMode {
        mode_id: String,
    },
    /// Cancel the current turn without consuming a queued prompt. This is
    /// separate from [`RelayCommand::Cancel`], whose UI semantics may steer
    /// the next queued prompt into the running turn.
    CancelTurn,
    /// Steer exactly this queued prompt into exactly this running turn.
    Steer {
        active_prompt_id: String,
        queued_prompt_id: String,
    },
    /// Explicit cancellation cannot drift onto a subsequent turn.
    CancelTurnFor {
        active_prompt_id: String,
    },
    /// Interrupt exactly the worker-published target.
    CancelTurnTarget {
        target: TurnInterruptTarget,
    },
    /// Interrupt this turn only while the intended queued change is still first.
    ApplyQueuedFor {
        active_prompt_id: String,
        queued_command_id: String,
    },
    /// Release held input only after the user reviews uncertain delivery.
    ResolveSteering {
        steering_id: String,
    },
    Cancel,
    Close {
        barrier_command_id: String,
        expected: RelayCursor,
    },
    BeginCheckpoint {
        reason: Option<String>,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        preserves_uncertain_steering: bool,
    },
    CompleteCheckpoint {
        barrier_command_id: String,
    },
    /// Resume ACP dispatch for a barrier whose archive is exported but not yet
    /// installed on the controller. The archive-coverage marker stays put;
    /// current workers retain journal history through daemon acknowledgement.
    ReleaseCheckpoint {
        barrier_command_id: String,
    },
    /// Move the recovery floor to a cursor that an installed archive covers.
    /// Valid with or without an active barrier.
    AdvanceRecoveryFloor {
        through: RelayCursor,
    },
    /// Put a controller-authored line into the conversation. The agent never
    /// sees it: it explains something Hel did to the session, such as moving
    /// its checkout, to the person reading the transcript.
    RecordNotice {
        text: String,
    },
}

fn process_lines(running: &[String]) -> String {
    running
        .iter()
        .map(|line| format!("- {line}"))
        .collect::<Vec<_>>()
        .join("\n")
}

/// The hold's length for prompt text: "30 minutes", "1 minute".
fn hold_minutes() -> String {
    let minutes = crate::subagent::HOLD_GIVE_UP_MS / 60_000;
    format!("{minutes} minute{}", if minutes == 1 { "" } else { "s" })
}

/// The reminder prompt: fixed when nothing is running, otherwise it names the
/// processes and tells the child it may end its turn to wait for them.
pub fn handback_reminder_text(running: &[String]) -> String {
    if running.is_empty() {
        return crate::subagent::HANDBACK_REMINDER_TEXT.to_owned();
    }
    format!(
        "[handback reminder] Your turn ended without delivering a report, and commands you started are still running:\n{}\nIf your assigned task is finished, call the mj-agents handback tool now with your full report, then stop. If you are waiting for these commands to finish, you may end your turn: Mjolnir will prompt you when they have all exited, or after {}. Otherwise continue working, and hand back when the task is done.",
        process_lines(running),
        hold_minutes()
    )
}

/// The prompt Mjolnir sends a held child when its processes exit or the wait
/// reaches [`crate::subagent::HOLD_GIVE_UP_MS`].
pub fn hold_follow_up_text(kind: crate::subagent::HoldFollowUpKind, running: &[String]) -> String {
    match kind {
        crate::subagent::HoldFollowUpKind::ProcessesExited => "[background work finished] The commands you were waiting for have exited. Check their results, continue your assigned task, and call the mj-agents handback tool when it is done.".to_owned(),
        crate::subagent::HoldFollowUpKind::GiveUp => format!(
            "[background wait ended] You have waited {} and these commands are still running:\n{}\nCall the mj-agents handback tool now with what you have: what finished, what is still running, and what your parent needs to decide. Your parent can tell you to keep waiting; Mjolnir leaves these commands running until your parent's next turn ends.",
            hold_minutes(),
            process_lines(running)
        ),
    }
}

impl RelayCommand {
    /// Effective prompt. Ordinary restart continuations send only the recovery note.
    pub fn prompt_blocks_for_command(
        &self,
        command_id: &str,
    ) -> Option<std::borrow::Cow<'_, [ContentBlock]>> {
        let prompt = self.prompt_blocks()?;
        if crate::continuation::is_restart_continuation(command_id)
            && !crate::acp::prompt_is_slash_command(&prompt)
        {
            Some(std::borrow::Cow::Owned(vec![ContentBlock::from(
                crate::continuation::RESTART_RECOVERY_NOTE.to_owned(),
            )]))
        } else {
            Some(prompt)
        }
    }

    pub fn prompt_blocks(&self) -> Option<std::borrow::Cow<'_, [ContentBlock]>> {
        match self {
            Self::Prompt { prompt } => Some(std::borrow::Cow::Borrowed(prompt)),
            Self::HandbackReminder { running, .. } => {
                Some(std::borrow::Cow::Owned(vec![ContentBlock::from(
                    handback_reminder_text(running),
                )]))
            }
            Self::HoldFollowUp { kind, running, .. } => {
                Some(std::borrow::Cow::Owned(vec![ContentBlock::from(
                    hold_follow_up_text(*kind, running),
                )]))
            }
            Self::MailboxWake { events } => {
                Some(std::borrow::Cow::Owned(vec![ContentBlock::from(
                    crate::mailbox::render_mailbox_events(events),
                )]))
            }
            Self::ContinueAuthorizedWork { .. } | Self::ResumeAfterQuota { .. } => {
                Some(std::borrow::Cow::Owned(crate::continuation::prompt_blocks()))
            }
            _ => None,
        }
    }

    /// Whether a prompt may receive hidden mailbox and quota context.
    pub fn accepts_prompt_context(&self) -> bool {
        self.prompt_blocks().is_some_and(|prompt| {
            !crate::acp::prompt_requests_compaction(&prompt)
                && !crate::acp::prompt_is_slash_command(&prompt)
                && crate::acp::context_command(&prompt).is_none()
        })
    }

    pub fn minimum_protocol(&self) -> u32 {
        match self {
            Self::BeginCheckpoint {
                preserves_uncertain_steering: true,
                ..
            } => super::RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL,
            Self::SetReviewOpen { .. }
            | Self::RecordLocalHandback { .. }
            | Self::RecordLocalFinish { .. } => super::RELAY_COLOCATED_P2P_PROTOCOL,
            Self::DismissQuestion { .. } => super::RELAY_DISMISS_QUESTION_PROTOCOL,
            Self::ClearNotifications { .. } | Self::NotificationsRead { .. } => {
                super::RELAY_NOTIFICATION_STACK_PROTOCOL
            }
            Self::CancelTurnTarget { .. } => super::RELAY_CANCEL_TURN_TARGET_PROTOCOL,
            Self::ApplyQueuedFor { .. } => super::RELAY_TURN_CONTROLS_PROTOCOL,
            Self::SetSubagentWait { .. } => super::RELAY_SUBAGENT_WAIT_PROTOCOL,
            Self::DeliverMailboxEvent { event } => event.body.minimum_relay_protocol(),
            Self::MailboxWake { events } => events
                .iter()
                .map(|event| event.body.minimum_relay_protocol())
                .max()
                .unwrap_or(super::RELAY_LEGACY_MAILBOX_PROTOCOL),
            Self::RestoreExecutionMode => 28,
            Self::HoldFollowUp { .. } => super::RELAY_WORK_LIVENESS_PROTOCOL,
            Self::HandbackReminder { running, .. } if !running.is_empty() => {
                super::RELAY_WORK_LIVENESS_PROTOCOL
            }
            Self::HandbackReminder { .. } | Self::InstallPromptContext { .. } => 26,
            Self::SeedAssessmentContext { .. } => crate::assessment::PROTOCOL,
            Self::SetQuotaRecovery { .. } | Self::ResumeAfterQuota { .. } => 20,
            Self::ContinueAuthorizedWork { .. } => 18,
            Self::Steer { .. } | Self::CancelTurnFor { .. } | Self::ResolveSteering { .. } => 17,
            Self::ClearContext => 15,
            Self::RunUserShell { .. } | Self::CancelUserShell { .. } => 5,
            Self::GoalControl { .. } => 11,
            Self::CancelTurn => 7,
            Self::Prompt { prompt } if crate::attachment::has_file_references(prompt) => {
                super::RELAY_FILE_ATTACHMENT_PROTOCOL
            }
            Self::Prompt { prompt }
                if matches!(
                    crate::acp::context_command(prompt),
                    Some((crate::acp::ContextCommand::Clear, _))
                ) =>
            {
                15
            }
            Self::Prompt { prompt } if crate::attachment::has_references(prompt) => 8,
            _ => super::RELAY_MIN_PROTOCOL_VERSION,
        }
    }

    /// Whether this command waits its turn in the durable command queue.
    pub fn is_queue_entry(&self) -> bool {
        matches!(
            self,
            Self::Prompt { .. }
                | Self::HandbackReminder { .. }
                | Self::HoldFollowUp { .. }
                | Self::MailboxWake { .. }
                | Self::ContinueAuthorizedWork { .. }
                | Self::ResumeAfterQuota { .. }
                | Self::SetConfig { .. }
        )
    }

    pub fn is_relay_local(&self) -> bool {
        matches!(
            self,
            Self::SetReviewOpen { .. }
                | Self::RecordLocalHandback { .. }
                | Self::RecordLocalFinish { .. }
                | Self::ResolveSteering { .. }
                | Self::SetSubagentWait { .. }
                | Self::RemoveQueuedPrompt { .. }
                | Self::ClearQueuedPrompts
                | Self::CompleteCheckpoint { .. }
                | Self::ReleaseCheckpoint { .. }
                | Self::AdvanceRecoveryFloor { .. }
                | Self::RecordNotice { .. }
                | Self::SetQuotaRecovery { .. }
                | Self::SeedAssessmentContext { .. }
                | Self::DismissQuestion { .. }
                | Self::ClearNotifications { .. }
                | Self::NotificationsRead { .. }
                | Self::InstallPromptContext { .. }
                | Self::DeliverMailboxEvent { .. }
        )
    }

    pub fn is_effectful_acp(&self) -> bool {
        matches!(
            self,
            Self::ClearContext
                | Self::Prompt { .. }
                | Self::HandbackReminder { .. }
                | Self::HoldFollowUp { .. }
                | Self::MailboxWake { .. }
                | Self::ContinueAuthorizedWork { .. }
                | Self::ResumeAfterQuota { .. }
                | Self::SetConfig { .. }
                | Self::RestoreExecutionMode
                | Self::GoalControl { .. }
                | Self::SetSessionMode { .. }
                | Self::CancelTurn
                | Self::Steer { .. }
                | Self::CancelTurnFor { .. }
                | Self::CancelTurnTarget { .. }
                | Self::ApplyQueuedFor { .. }
                | Self::Cancel
                | Self::Close { .. }
        )
    }

    pub fn is_effectful_user_shell(&self) -> bool {
        matches!(
            self,
            Self::RunUserShell { .. } | Self::CancelUserShell { .. }
        )
    }

    pub const fn kind(&self) -> RelayCommandKind {
        match self {
            Self::ClearContext => RelayCommandKind::ClearContext,
            Self::Prompt { .. }
            | Self::HandbackReminder { .. }
            | Self::HoldFollowUp { .. }
            | Self::MailboxWake { .. }
            | Self::ContinueAuthorizedWork { .. }
            | Self::ResumeAfterQuota { .. } => RelayCommandKind::Prompt,
            Self::RunUserShell { .. } => RelayCommandKind::RunUserShell,
            Self::CancelUserShell { .. } => RelayCommandKind::CancelUserShell,
            Self::RemoveQueuedPrompt { .. } => RelayCommandKind::RemoveQueuedPrompt,
            Self::ClearQueuedPrompts => RelayCommandKind::ClearQueuedPrompts,
            Self::SetConfig { .. } => RelayCommandKind::SetConfig,
            Self::RestoreExecutionMode => RelayCommandKind::RestoreExecutionMode,
            Self::GoalControl { .. } => RelayCommandKind::GoalControl,
            Self::SetSessionMode { .. } => RelayCommandKind::SetSessionMode,
            Self::CancelTurn => RelayCommandKind::CancelTurn,
            Self::Steer { .. } => RelayCommandKind::Steer,
            Self::CancelTurnFor { .. } | Self::CancelTurnTarget { .. } => {
                RelayCommandKind::CancelTurn
            }
            Self::ApplyQueuedFor { .. } => RelayCommandKind::CancelTurn,
            Self::ResolveSteering { .. } => RelayCommandKind::ResolveSteering,
            Self::Cancel => RelayCommandKind::Cancel,
            Self::Close { .. } => RelayCommandKind::Close,
            Self::BeginCheckpoint { .. } => RelayCommandKind::BeginCheckpoint,
            Self::CompleteCheckpoint { .. } => RelayCommandKind::CompleteCheckpoint,
            Self::ReleaseCheckpoint { .. } => RelayCommandKind::ReleaseCheckpoint,
            Self::AdvanceRecoveryFloor { .. } => RelayCommandKind::AdvanceRecoveryFloor,
            Self::SetReviewOpen { .. }
            | Self::RecordLocalHandback { .. }
            | Self::RecordLocalFinish { .. }
            | Self::RecordNotice { .. }
            | Self::SetSubagentWait { .. }
            | Self::SetQuotaRecovery { .. }
            | Self::SeedAssessmentContext { .. }
            | Self::DismissQuestion { .. }
            | Self::ClearNotifications { .. }
            | Self::NotificationsRead { .. }
            | Self::InstallPromptContext { .. }
            | Self::DeliverMailboxEvent { .. } => RelayCommandKind::RecordNotice,
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RelayCommandKind {
    Steer,
    ResolveSteering,
    ClearContext,
    Prompt,
    RunUserShell,
    CancelUserShell,
    RemoveQueuedPrompt,
    ClearQueuedPrompts,
    SetConfig,
    RestoreExecutionMode,
    GoalControl,
    SetSessionMode,
    CancelTurn,
    Cancel,
    Close,
    BeginCheckpoint,
    CompleteCheckpoint,
    ReleaseCheckpoint,
    AdvanceRecoveryFloor,
    RecordNotice,
}

impl RelayCommandKind {
    pub fn as_str(self) -> &'static str {
        match self {
            Self::Steer => "steer",
            Self::ResolveSteering => "resolve_steering",
            Self::ClearContext => "clear_context",
            Self::Prompt => "prompt",
            Self::RunUserShell => "run_user_shell",
            Self::CancelUserShell => "cancel_user_shell",
            Self::RemoveQueuedPrompt => "remove_queued_prompt",
            Self::ClearQueuedPrompts => "clear_queued_prompts",
            Self::SetConfig => "set_config",
            Self::RestoreExecutionMode => "restore_execution_mode",
            Self::GoalControl => "goal_control",
            Self::SetSessionMode => "set_session_mode",
            Self::CancelTurn => "cancel_turn",
            Self::Cancel => "cancel",
            Self::Close => "close",
            Self::BeginCheckpoint => "begin_checkpoint",
            Self::CompleteCheckpoint => "complete_checkpoint",
            Self::ReleaseCheckpoint => "release_checkpoint",
            Self::AdvanceRecoveryFloor => "advance_recovery_floor",
            Self::RecordNotice => "record_notice",
        }
    }
}

/// Durable delivery state, independent of transport acceptance.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum SteeringStatus {
    Pending,
    Unconfirmed,
    Failed,
    Applied,
    Resolved,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SteeringOperation {
    pub command_id: String,
    pub active_prompt_id: String,
    pub queued_prompt_id: String,
    pub status: SteeringStatus,
    pub message: Option<String>,
}

impl SteeringOperation {
    pub fn is_settling(&self) -> bool {
        self.status == SteeringStatus::Pending
    }

    pub fn uncertain_held_prompt(&self) -> Option<&str> {
        (self.status == SteeringStatus::Unconfirmed).then_some(self.queued_prompt_id.as_str())
    }

    /// Restart continuations recover an interrupted turn even while steering holds the queue.
    pub fn allows_queued_command(steering: Option<&Self>, command_id: Option<&str>) -> bool {
        !steering.is_some_and(Self::holds_queue)
            || command_id.is_some_and(crate::continuation::is_restart_continuation)
    }

    pub fn queued_work_count<'a>(
        steering: Option<&Self>,
        command_ids: impl Iterator<Item = &'a str>,
    ) -> usize {
        command_ids
            .filter(|id| Self::allows_queued_command(steering, Some(id)))
            .count()
    }

    pub fn holds_queue(&self) -> bool {
        self.is_settling() || self.uncertain_held_prompt().is_some()
    }
}

/// The steering transition one relay event carries, if any.
///
/// The daemon's durable projection follows the worker-owned steering state so
/// a dead worker's hold is known at the projection's frontier. This is the
/// minimal shape a projection page needs: the full relay event, including a
/// prompt payload, is never retained for it. The worker's snapshot applies the
/// same events through its stateful transition path, and a differential test
/// keeps the two transitions in step.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SteeringEvent {
    Queued(SteeringOperation),
    Applied { command_id: String },
    Returned { command_id: String },
    ResolveCompleted,
    Failed { command_id: String, message: String },
    Interrupted { command_id: String, message: String },
    DeliveryUnconfirmed { command_id: String, message: String },
}

impl SteeringEvent {
    #[must_use]
    pub fn of(event: &RelayEvent) -> Option<Self> {
        match &event.observation {
            RelayObservation::CommandQueued {
                command_id,
                command:
                    RelayCommand::Steer {
                        active_prompt_id,
                        queued_prompt_id,
                    },
                ..
            } => Some(Self::Queued(SteeringOperation {
                command_id: command_id.clone(),
                active_prompt_id: active_prompt_id.clone(),
                queued_prompt_id: queued_prompt_id.clone(),
                status: SteeringStatus::Pending,
                message: None,
            })),
            RelayObservation::CommandCompleted {
                command_id,
                command: Some(RelayCommandKind::Steer),
                outcome: RelayCommandOutcome::Steered { .. },
                ..
            } => Some(Self::Applied {
                command_id: command_id.clone(),
            }),
            RelayObservation::CommandCompleted {
                command_id,
                command: Some(RelayCommandKind::Steer),
                outcome: RelayCommandOutcome::SteeringReturned { .. },
                ..
            } => Some(Self::Returned {
                command_id: command_id.clone(),
            }),
            RelayObservation::CommandCompleted {
                command: Some(RelayCommandKind::ResolveSteering),
                outcome: RelayCommandOutcome::NoticeRecorded,
                ..
            } => Some(Self::ResolveCompleted),
            RelayObservation::CommandRejected {
                command_id,
                command: RelayCommandKind::Steer,
                message,
                ..
            } => Some(Self::Failed {
                command_id: command_id.clone(),
                message: message.clone(),
            }),
            RelayObservation::CommandInterrupted {
                command_id,
                command: RelayCommandKind::Steer,
                message,
                ..
            } => Some(Self::Interrupted {
                command_id: command_id.clone(),
                message: message.clone(),
            }),
            RelayObservation::SteeringUnconfirmed {
                command_id,
                message,
            } => Some(Self::DeliveryUnconfirmed {
                command_id: command_id.clone(),
                message: message.clone(),
            }),
            // A hook lease can deliver the steer itself; the worker marks the
            // operation applied and removes the held prompt in the same cut.
            RelayObservation::MailboxEventsDelivered {
                steering: Some(steering),
                ..
            } => Some(Self::Applied {
                command_id: steering.command_id.clone(),
            }),
            _ => None,
        }
    }

    /// Fold the transition into the projected operation.
    pub fn apply(self, current: &mut Option<SteeringOperation>) {
        match self {
            Self::Queued(operation) => *current = Some(operation),
            Self::Applied { command_id } => {
                if let Some(steering) = current
                    .as_mut()
                    .filter(|steering| steering.command_id == command_id)
                {
                    steering.status = SteeringStatus::Applied;
                    steering.message = None;
                }
            }
            Self::Returned { command_id } => {
                if let Some(steering) = current
                    .as_mut()
                    .filter(|steering| steering.command_id == command_id)
                {
                    steering.status = SteeringStatus::Resolved;
                    steering.message = None;
                }
            }
            Self::ResolveCompleted => {
                // The worker keeps the last message on an explicit resolution;
                // it only clears it when the steer was applied or returned.
                if let Some(steering) = current.as_mut() {
                    steering.status = SteeringStatus::Resolved;
                }
            }
            Self::Failed {
                command_id,
                message,
            } => {
                if let Some(steering) = current
                    .as_mut()
                    .filter(|steering| steering.command_id == command_id)
                {
                    steering.status = SteeringStatus::Failed;
                    steering.message = Some(message);
                }
            }
            Self::Interrupted {
                command_id,
                message,
            } => {
                if let Some(steering) = current
                    .as_mut()
                    .filter(|steering| steering.command_id == command_id)
                {
                    steering.status = SteeringStatus::Unconfirmed;
                    steering.message = Some(message);
                }
            }
            Self::DeliveryUnconfirmed {
                command_id,
                message,
            } => {
                if let Some(steering) = current
                    .as_mut()
                    .filter(|steering| steering.command_id == command_id && steering.holds_queue())
                {
                    steering.status = SteeringStatus::Unconfirmed;
                    steering.message = Some(message);
                }
            }
        }
    }

    /// Resolve a hold whose queued prompt no longer exists, as the worker's
    /// snapshot does after commands that change the queue.
    pub fn finalize(current: &mut Option<SteeringOperation>, queued_prompts: &[String]) {
        Self::finalize_with(current, queued_prompts.iter().map(String::as_str));
    }

    pub(crate) fn finalize_with<'a>(
        current: &mut Option<SteeringOperation>,
        queued_prompts: impl Iterator<Item = &'a str>,
    ) {
        if Self::needs_finalization(current.as_ref(), queued_prompts) {
            current
                .as_mut()
                .expect("finalization requires steering")
                .status = SteeringStatus::Resolved;
        }
    }

    pub(crate) fn needs_finalization<'a>(
        current: Option<&SteeringOperation>,
        mut queued_prompts: impl Iterator<Item = &'a str>,
    ) -> bool {
        current.is_some_and(|steering| {
            (steering.holds_queue() || steering.status == SteeringStatus::Failed)
                && !queued_prompts.any(|id| id == steering.queued_prompt_id)
        })
    }
}

/// Payload-free queue identity exposed in attach/status responses.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct QueuedRelayPrompt {
    pub command_id: String,
    pub created_at_ms: i64,
}

/// Payload-free active prompt identity exposed in attach/status responses.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActiveRelayPrompt {
    pub command_id: String,
    pub created_at_ms: i64,
    pub started_at_ms: i64,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActiveUserShell {
    pub command_id: String,
    pub command: String,
    pub created_at_ms: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub started_at_ms: Option<i64>,
}

/// A terminal the ACP agent asked Hel to run on its behalf.
///
/// Unlike a transcript tool call, this is live operational state: it exists
/// only while the child process is alive and lets clients show truthful
/// activity when an agent fails to publish the matching ACP tool update.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ActiveAgentTerminal {
    pub terminal_id: String,
    pub command: String,
    pub started_at_ms: i64,
}

/// A command the agent left running with nothing waiting on it.
///
/// Harnesses produce these differently: Hel-hosted terminals that outlive
/// their tool card, provider-owned task levels, and Codex exec cards whose
/// result carries no exit code. The relay reduces them to this one shape so
/// every surface renders them the same way.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct BackgroundCommand {
    /// Process-local identity. Clients must treat this as opaque and return it
    /// unchanged when requesting a stop.
    #[serde(default)]
    pub id: String,
    pub started_at_ms: i64,
    pub command: String,
    /// Whether the current worker can stop this task without ending its turn.
    #[serde(default)]
    pub can_stop: bool,
}

impl BackgroundCommand {
    const ANTIGRAVITY_PREFIX: &'static str = "antigravity:";

    pub fn antigravity(id: &str, started_at_ms: i64, command: String) -> Self {
        Self {
            id: format!("{}{id}", Self::ANTIGRAVITY_PREFIX),
            started_at_ms,
            command,
            can_stop: false,
        }
    }

    /// The existing relay inventory distinguishes native tasks from hosted
    /// terminals by ID, including in snapshots from older tracking workers.
    pub fn oldest_antigravity_task_start(commands: &[Self]) -> Option<i64> {
        commands
            .iter()
            .filter(|command| command.id.starts_with(Self::ANTIGRAVITY_PREFIX))
            .map(|command| command.started_at_ms)
            .min()
    }
}

/// The process owner behind one stoppable background-command id.
///
/// This never crosses the relay wire. The worker resolves the opaque public id
/// against its current live state before handing the target to the ACP bridge.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum BackgroundTaskStopTarget {
    NativeAgent { session_id: String },
    HostedTerminal { terminal_id: String },
    AirAsyncTask { session_id: String, task_id: String },
}

/// A turn the harness started on its own, with no prompt in flight.
///
/// Claude Code re-invokes itself when a background task it started finishes.
/// The adapter streams that work through ordinary `session/update`
/// notifications and settles it with a `usage_update` carrying an origin
/// marker, so the relay models it as a turn rather than as idle chatter.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
pub struct HarnessTurn {
    pub started_at_ms: i64,
}

/// How far the current worker process has got in preparing its harness.
///
/// The worker serves its relay before this work starts, so a client can tell
/// a worker that is still preparing from one that is not answering. The
/// worker is the only owner of this fact; it belongs to one worker process
/// and is never carried across a restart.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "state", rename_all = "snake_case")]
pub enum HarnessPreparation {
    /// Preparation is running `step` (a `worker-startup.json` step name),
    /// which began at `since_ms`.
    Preparing { step: String, since_ms: i64 },
    /// The harness bridge was started. `acp_ready` then reports whether its
    /// session is open.
    Started,
    /// Preparation stopped at `step`, and that worker kept serving its relay.
    /// Only older workers report this. A current worker whose harness cannot
    /// start exits, and its exit record carries a
    /// [`crate::relay::WorkerHarnessStartupFailure`] instead. Daemons still
    /// read it from older workers.
    Failed {
        step: String,
        error: String,
        at_ms: i64,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum UserShellStatus {
    Exited,
    Signaled,
    TimedOut,
    Cancelled,
    Interrupted,
    Failed,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct UserShellResult {
    pub command: String,
    pub stdout: String,
    pub stderr: String,
    #[serde(default)]
    pub stdout_truncated: bool,
    #[serde(default)]
    pub stderr_truncated: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub exit_code: Option<i32>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub signal: Option<String>,
    pub duration_ms: u64,
    pub status: UserShellStatus,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub error: Option<String>,
}

impl UserShellResult {
    pub fn prompt_context(&self) -> String {
        fn escaped(text: &str) -> String {
            text.replace('&', "&amp;")
                .replace('<', "&lt;")
                .replace('>', "&gt;")
        }

        let status = match self.status {
            UserShellStatus::Exited => "exited",
            UserShellStatus::Signaled => "signaled",
            UserShellStatus::TimedOut => "timed_out",
            UserShellStatus::Cancelled => "cancelled",
            UserShellStatus::Interrupted => "interrupted",
            UserShellStatus::Failed => "failed",
        };
        let mut result = format!("status: {status}\nduration_ms: {}", self.duration_ms);
        if let Some(exit_code) = self.exit_code {
            result.push_str(&format!("\nexit_code: {exit_code}"));
        }
        if let Some(signal) = &self.signal {
            result.push_str(&format!("\nsignal: {}", escaped(signal)));
        }
        if let Some(error) = &self.error {
            result.push_str(&format!("\nerror: {}", escaped(error)));
        }
        if !self.stdout.is_empty() {
            result.push_str(&format!("\nstdout:\n{}", escaped(&self.stdout)));
        }
        if !self.stderr.is_empty() {
            result.push_str(&format!("\nstderr:\n{}", escaped(&self.stderr)));
        }
        format!(
            "<user_shell_command>\n<command>{}</command>\n<result>{result}</result>\n</user_shell_command>",
            escaped(&self.command)
        )
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RelayExecutionState {
    Idle,
    Running,
    Closing,
    Closed,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RelayCursor {
    pub ordinal: u64,
    pub digest: String,
}

/// Durable dispatch hold taken by a same-target in-place Move, bound to the
/// relay's `store_id`. While present, queued prompts and config entries are not
/// promoted or claimed.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct InPlaceMoveHold {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reload_phase: Option<InPlaceReloadPhase>,
    pub operation_id: String,
    pub captured_pending_command_ids: Vec<String>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub harness_restarted: bool,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RelayOperationalState {
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub review_open: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recorded_handbacks: Vec<crate::subagent::SubagentHandback>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub locally_reported_finishes: Vec<crate::subagent::LocalFinishReceipt>,

    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub in_place_move_hold: Option<InPlaceMoveHold>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub assessment: Option<Arc<crate::assessment::TurnAssessment>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub open_request: Option<crate::assessment::OpenRequest>,
    #[serde(default)]
    pub notification_stack: Arc<NotificationStack>,
    #[serde(default)]
    pub notifications_read_through: u64,
    /// Retained for checkpoint export; attention reads `open_request`.
    #[serde(default)]
    pub person_input_through: u64,
    /// Whether the latest finished turn's work processes are still alive.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub work_liveness: Option<crate::work_facts::WorkLiveness>,
    /// Keys of mailbox events the worker accepted but has not yet handed to the
    /// agent: pending ones and those leased to a hook. The full delivered-key
    /// map stays in the snapshot; this list is short.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub undelivered_mailbox_event_keys: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub assessment_context: Option<Arc<crate::assessment::ContextHistory>>,
    /// The latest prompt's completion identity; see `TurnCompletion`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_completion: Option<crate::activity::verdict::TurnCompletion>,
    #[serde(default)]
    pub continuation: crate::continuation::ContinuationState,
    /// Negotiated connection protocol, supplied by the controller after hello.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub relay_protocol_version: Option<u32>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub native_agents: Vec<crate::native_agent::NativeAgent>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub steering: Option<SteeringOperation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cancelling_prompt_id: Option<String>,
    #[serde(default)]
    pub clear_context: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub clear_context_started_at_ms: Option<i64>,
    #[serde(default)]
    pub native_agent_count: usize,
    /// Process-local inference; a restarted worker must forget it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expected_continuation: Option<i64>,
    /// Process-local Jev inference, never recovered as proof of idle.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub inferred_idle_since_ms: Option<i64>,
    /// When a background task the harness will follow up on settled, while no
    /// turn has opened since. See `ActivityFacts::task_settled_at_ms`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub task_settled_at_ms: Option<i64>,
    /// Process-local Jev judgment of the leftover background processes.
    /// See `ActivityFacts::background_needed`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub background_needed: Option<bool>,
    #[serde(default)]
    pub goal: crate::goal::GoalState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub capacity_retry: Option<CapacityRetry>,
    #[serde(default)]
    pub retry_assessment_pending: bool,
    /// Retired at protocol 70: workers no longer set it, and no reader asks
    /// it. It stays so that an older daemon still decodes the snapshot.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub authentication_retry_waiting: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub jev_rate_limit: Option<crate::jev::RateLimitKind>,
    /// Worker-published: the access-token hash of the failed turn this
    /// worker still owes a retry for. Present while the durable intent holds
    /// (the turn failed authentication, nothing newer was accepted or
    /// started, nobody withdrew or paused the work), even while a checkpoint
    /// or other transient state delays the submit. Absent from older workers.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub authentication_retry_intent: Option<String>,
    /// Identity observed in the session's credential store. Claude reports
    /// its access-token hash; other harnesses report the credential file hash.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub held_login_fingerprint: Option<String>,
    pub session_id: String,
    /// Start of the latest turn, retained until its background work settles.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub activity_turn_started_at_ms: Option<i64>,
    /// Durable identity of this relay store, replaced by a fresh restore.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub store_id: Option<String>,
    /// Start of the current observed idle period; older workers leave it unknown.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub idle_since_ms: Option<i64>,
    pub execution: RelayExecutionState,
    pub latest_ordinal: u64,
    pub latest_digest: String,
    pub acknowledged_through: u64,
    pub acknowledged_digest: String,
    /// Highest verified checkpoint frontier. Events newer than this remain in
    /// the relay journal even after acknowledgement.
    pub recovery_floor_ordinal: u64,
    pub recovery_floor_digest: String,
    pub native_session_id: Option<String>,
    /// Whether this native session replaced one that could not be reloaded.
    /// Only harnesses whose checkpoints carry no native session files fall
    /// back this way, so the transcript is the only surviving context. It
    /// stays set for the life of the native session and clears when a normal
    /// open records a new native id.
    #[serde(default)]
    pub native_continuity_lost: bool,
    /// The native session the current one replaced because it was never used
    /// (`RelayObservation::SessionOpened::replaced_unused_native_session_id`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub replaced_unused_native_session_id: Option<String>,
    /// Whether the current worker process has finished opening its ACP
    /// session. Older workers omit this field and are treated as ready.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub acp_ready: Option<bool>,
    /// Where this worker process is in preparing its harness. Older workers
    /// omit it; they accept connections only after preparation finishes.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub harness_preparation: Option<HarnessPreparation>,
    /// This process serves recovered state without running a harness.
    #[serde(default)]
    pub checkpoint_only: bool,
    pub agent_capabilities: Option<Box<AgentCapabilities>>,
    pub agent_info: Option<Implementation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub runtime: Option<crate::harness_runtime::RuntimeReceipt>,
    /// Older workers do not report the optional ACP steering extension.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub steering_supported: Option<bool>,
    /// When a message to this working session is delivered, as the worker
    /// enforces it. Absent from older workers and from harnesses whose
    /// delivery the worker has not classified; absence never means tool
    /// boundary.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mailbox_delivery: Option<crate::mailbox::MailboxDeliveryMode>,
    /// Actions decided by the worker against its ordered command queue.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_controls: Option<TurnControls>,
    pub config_options: Arc<Vec<SessionConfigOption>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub modes: Option<SessionModeState>,
    pub available_commands: Arc<Vec<AvailableCommand>>,
    pub config: BTreeMap<String, String>,
    pub active_prompt: Option<ActiveRelayPrompt>,
    pub queued_prompts: Vec<QueuedRelayPrompt>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_user_shells: Vec<ActiveUserShell>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub active_agent_terminals: Vec<ActiveAgentTerminal>,
    pub checkpoint_barrier: Option<String>,
    pub checkpoint_ready: Option<RelayCursor>,
    /// When anything at all last arrived over ACP. This is the liveness
    /// signal — a bridge that has gone quiet — not the step clock: a
    /// streaming message refreshes it many times a second.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_acp_activity_at_ms: Option<i64>,
    /// When the step the agent is on began, in epoch milliseconds, while a
    /// step is in flight. A worker too old to report it leaves this empty and
    /// the step clock falls back to the turn it belongs to.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub current_step_started_at_ms: Option<i64>,
    /// When the newest tool call still reporting pending or in-progress
    /// started its current status. Unlike the general step clock, this is
    /// positive evidence of foreground work even when the harness exposes no
    /// turn boundary of its own.
    ///
    /// Kept for a daemon too old to read `tools_in_flight`, and derived from
    /// it; new code reads `tools_in_flight`, which also carries the age of the
    /// oldest call, which is what bounds a turn.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub foreground_tool_started_at_ms: Option<i64>,
    /// Every tool call the agent has open, oldest first. A harness that marks
    /// no turn of its own is visible only this way, and a turn blocked in a
    /// long tool call is proved to be working by it.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub tools_in_flight: Vec<crate::activity::InFlightToolCall>,
    /// The worker's own answer to what this session is doing.
    ///
    /// Published so no consumer re-derives one. A daemon reading an older
    /// worker that does not send it classifies [`Self::facts`] with the same
    /// `mj-core` function the worker used, so the answer is identical either
    /// way; there is no second implementation.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub activity: Option<crate::activity::ActivityState>,
    /// The turn the harness started on its own, while it is open.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub harness_turn: Option<HarnessTurn>,
    /// Ordinal of the newest `harness_turn_started` event, whether or not that
    /// turn is still open. It only moves forward, so a checkpoint can compare
    /// it against the cursor it captured.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_harness_turn_started_ordinal: Option<u64>,
    /// Commands the agent left running while nothing waits on them, oldest
    /// first. Live operational state, like `active_agent_terminals`: it is
    /// derived from what the relay can see now, not from the journal.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub background_commands: Vec<BackgroundCommand>,
    /// Whether this worker's provider task inventory is synchronized. Kimi
    /// and Antigravity workers report it when they support native task tracking.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub background_work_known: Option<bool>,
}

impl RelayOperationalState {
    /// Interpret the worker-owned journal boundary using its negotiated policy.
    /// Older workers collected only through both ACK and recovery floor.
    pub fn retained_event_ordinal(&self) -> u64 {
        retained_event_ordinal(
            self.relay_protocol_version
                .unwrap_or(super::RELAY_PROTOCOL_VERSION),
            self.acknowledged_through,
            self.recovery_floor_ordinal,
        )
    }

    pub fn supports_notification_stack(&self) -> bool {
        self.relay_protocol_version
            .is_some_and(|version| version >= super::RELAY_NOTIFICATION_STACK_PROTOCOL)
    }

    /// Whether this worker owns a persistent open request.
    pub fn supports_open_request(&self) -> bool {
        self.relay_protocol_version
            .is_some_and(|version| version >= super::RELAY_OPEN_REQUEST_PROTOCOL)
    }

    /// The original question target, with compatibility for pre-64 workers.
    pub fn question_message(&self) -> Option<&str> {
        if self.supports_open_request() {
            self.open_request
                .as_ref()
                .and_then(|request| request.question_message.as_deref())
        } else {
            self.assessment
                .as_deref()
                .filter(|assessment| assessment.inferred_question().is_some())
                .and_then(|assessment| assessment.question_message.as_deref())
        }
    }

    /// Reuse unchanged payloads after decoding a new worker response.
    pub fn share_unchanged_fields(&mut self, previous: &Self) {
        if self.assessment == previous.assessment {
            self.assessment = previous.assessment.clone();
        }
        if self.assessment_context == previous.assessment_context {
            self.assessment_context = previous.assessment_context.clone();
        }
        if self.available_commands == previous.available_commands {
            self.available_commands = previous.available_commands.clone();
        }
        if self.config_options == previous.config_options {
            self.config_options = previous.config_options.clone();
        }
    }

    /// Missing initialization advertises no support for image prompts.
    #[must_use]
    pub fn accepts_prompt_images(&self) -> bool {
        self.agent_capabilities
            .as_ref()
            .is_some_and(|capabilities| capabilities.prompt_capabilities.image)
    }

    /// Targeted turn control was introduced with relay protocol 17.
    #[must_use]
    pub fn publishes_interrupt_targets(&self) -> bool {
        self.relay_protocol_version
            .is_some_and(|version| version >= super::RELAY_CANCEL_TURN_TARGET_PROTOCOL)
    }

    pub fn supports_targeted_turn_control(&self) -> bool {
        self.relay_protocol_version.is_some_and(|version| {
            version
                >= RelayCommand::CancelTurnFor {
                    active_prompt_id: String::new(),
                }
                .minimum_protocol()
        })
    }

    /// Whether this worker has a usable native ACP session.
    ///
    /// Workers predating `acp_ready` are treated as ready for compatibility;
    /// a current worker that explicitly reports not ready is authoritative.
    #[must_use]
    pub fn native_session_is_ready(&self) -> bool {
        !self.checkpoint_only
            && self.execution != RelayExecutionState::Closed
            && self.native_session_id.is_some()
            && self.acp_ready.unwrap_or(true)
    }

    /// Everything that bears on whether this session is working, in the shape
    /// `mj_core::activity` decides with.
    ///
    /// This is the only translation from a relay snapshot into an activity
    /// decision. Every predicate below goes through it, so none of them can
    /// read a different subset of the facts than another.
    #[must_use]
    pub fn facts(&self) -> crate::activity::ActivityFacts {
        crate::activity::ActivityFacts {
            execution: self.execution,
            prompt_started_at_ms: self
                .active_prompt
                .as_ref()
                .map(|prompt| prompt.started_at_ms)
                .or(self.clear_context_started_at_ms),
            harness_turn_started_at_ms: self.harness_turn.map(|turn| turn.started_at_ms),
            turn_started_at_ms: self.activity_turn_started_at_ms,
            queued_commands: SteeringOperation::queued_work_count(
                self.steering.as_ref(),
                self.queued_prompts
                    .iter()
                    .map(|queued| queued.command_id.as_str()),
            ),
            steering_settling: self
                .steering
                .as_ref()
                .is_some_and(SteeringOperation::is_settling),
            // A worker too old to list its open tool calls still reports the
            // newest one's start, and that is enough to know a tool is
            // running. Reading only the list would quietly lose the fact and
            // call a working session idle.
            tools_in_flight: if self.tools_in_flight.is_empty() {
                self.foreground_tool_started_at_ms
                    .or_else(|| {
                        // A step in flight under a running turn is foreground
                        // work even when the harness has named no tool call
                        // for it. It has always counted as such; naming it
                        // here keeps that in one place.
                        (self.execution == RelayExecutionState::Running)
                            .then_some(self.current_step_started_at_ms)
                            .flatten()
                            .filter(|started_at_ms| *started_at_ms >= 0)
                    })
                    .map(|started_at_ms| crate::activity::InFlightToolCall {
                        tool_call_id: String::new(),
                        title: None,
                        status: agent_client_protocol::v1::schema::ToolCallStatus::InProgress,
                        started_at_ms,
                    })
                    .into_iter()
                    .collect()
            } else {
                self.tools_in_flight.clone()
            },
            background_started_at_ms: self
                .background_commands
                .iter()
                .map(|command| command.started_at_ms)
                .chain(
                    self.active_user_shells
                        .iter()
                        .filter_map(|shell| shell.started_at_ms),
                )
                .min(),
            background_commands: self.background_commands.len() + self.native_agent_count,
            antigravity_task_started_at_ms: BackgroundCommand::oldest_antigravity_task_start(
                &self.background_commands,
            ),
            expected_continuation: self.expected_continuation,
            inferred_idle_since_ms: self.inferred_idle_since_ms,
            active_user_shells: self.active_user_shells.len(),
            active_agent_terminals: self.active_agent_terminals.len(),
            goal_active: self.goal.active(),
            goal_running: self.goal.running(),
            goal_pending_resume: self.goal.pending_resume.is_some(),
            goal_decision: self.goal.decision.is_some(),
            goal_synchronized: self.goal.synchronized(),
            background_work_known: self.background_work_known,
            acp_ready: self.acp_ready,
            checkpoint_only: self.checkpoint_only,
            checkpoint_barrier: self.checkpoint_barrier.is_some(),
            capacity_retry_armed: self
                .capacity_retry
                .as_ref()
                .is_some_and(|retry| !retry.submitted),
            last_acp_activity_at_ms: self.last_acp_activity_at_ms,
            current_step_started_at_ms: self.current_step_started_at_ms,
            task_settled_at_ms: self.task_settled_at_ms,
            background_needed: self.background_needed,
            idle_since_ms: self.idle_since_ms,
        }
    }

    /// What this session is doing. Older workers can publish an inferred idle
    /// state even while their authoritative native inventory reports a task,
    /// so a reported task takes the classification of the same facts. The
    /// daemon's quota check, published over the worker's state, still shows.
    #[must_use]
    pub fn activity_state(&self) -> crate::activity::ActivityState {
        self.activity
            .clone()
            .filter(|published| {
                matches!(published, crate::activity::ActivityState::CheckingQuota)
                    || BackgroundCommand::oldest_antigravity_task_start(&self.background_commands)
                        .is_none()
            })
            .unwrap_or_else(|| crate::activity::classify(&self.facts()))
    }

    #[must_use]
    pub fn is_computing(&self, waiting_for_input: bool) -> bool {
        self.activity_state().is_computing(
            waiting_for_input,
            !self.background_commands.is_empty() || !self.active_user_shells.is_empty(),
        )
    }

    #[must_use]
    pub fn has_running_turn_or_retry(&self) -> bool {
        self.running_turn_or_retry().is_some()
    }

    /// The first fact that makes a turn or a retry of one count as running.
    #[must_use]
    pub fn running_turn_or_retry(&self) -> Option<&'static str> {
        [
            (self.active_prompt.is_some(), "a prompt is active"),
            (self.harness_turn.is_some(), "the harness is in a turn"),
            (self.goal.running(), "a goal is running"),
            (
                self.capacity_retry
                    .as_ref()
                    .is_some_and(|retry| !retry.submitted),
                "a capacity retry is armed",
            ),
            (
                self.continuation
                    .quota_recovery
                    .as_ref()
                    .is_some_and(|retry| !retry.submitted),
                "a quota recovery is armed",
            ),
        ]
        .into_iter()
        .find_map(|(fired, name)| fired.then_some(name))
    }

    /// Whether nothing the worker owns would be destroyed by killing it now.
    ///
    /// Stopping a worker tears down the ACP bridge with it, so any operation
    /// that replaces a worker in place has to wait for this. A held checkpoint
    /// barrier is itself a reason to wait; [`Self::has_work_in_flight`] is the
    /// same predicate without it, for a caller that holds the barrier and is
    /// asking whether anything else is running.
    #[must_use]
    pub fn is_quiet(&self) -> bool {
        crate::activity::is_quiet(&self.facts())
    }

    /// Whether the session still owns foreground or background work.
    #[must_use]
    pub fn has_work_in_flight(&self) -> bool {
        crate::activity::has_work_in_flight(&self.facts())
    }

    /// Whether a controller may replace this worker without losing work.
    #[must_use]
    pub fn safe_to_replace(&self, harness: HarnessKind) -> bool {
        self.safe_to_replace_for(harness, WorkerReplacement::Other)
    }

    /// [`Self::idle_for`] at the current time, for a caller with no instant of
    /// its own.
    #[must_use]
    pub fn safe_to_replace_for(
        &self,
        harness: HarnessKind,
        replacement: WorkerReplacement,
    ) -> bool {
        self.idle_for(
            &crate::activity::IdleContext::new(harness, replacement),
            crate::clock::epoch_millis(),
        )
        .is_idle()
    }

    /// The idle verdict for this snapshot at the caller's instant. This is the
    /// only place the snapshot's terminal-preparation-failure state enters the
    /// verdict, so `context.preparation_failed` is set here, not by callers.
    #[must_use]
    pub fn idle_for(
        &self,
        context: &crate::activity::IdleContext,
        now_ms: i64,
    ) -> crate::activity::IdleVerdict {
        let mut context = *context;
        context.preparation_failed = self.harness_preparation_failed();
        crate::activity::idle_for(&self.facts(), &context, now_ms)
    }

    /// Move's purpose-specific interruption decision.
    #[must_use]
    pub fn safe_to_move(
        &self,
        harness: HarnessKind,
        purpose: crate::activity::MovePurpose,
    ) -> bool {
        if purpose == crate::activity::MovePurpose::Manual {
            return self.safe_to_replace(harness);
        }
        crate::activity::safe_to_move(&self.facts(), harness, purpose)
    }

    /// Terminal startup failure; this worker cannot retry preparation in place.
    /// Only an older worker, still serving after the failure, reports it.
    #[must_use]
    pub fn harness_preparation_failed(&self) -> bool {
        matches!(
            self.harness_preparation,
            Some(HarnessPreparation::Failed { .. })
        )
    }

    /// Why the session is or is not quiet right now, for a log line.
    #[must_use]
    pub fn quiet(&self) -> crate::activity::Quiet {
        crate::activity::quiet_at(&self.facts(), crate::clock::epoch_millis())
    }

    /// Whether a routine checkpoint may admit a barrier without risking
    /// provider-owned goal or background work. Unknown native state fails closed.
    #[must_use]
    pub fn safe_for_checkpoint(&self, harness: HarnessKind) -> bool {
        self.checkpoint_background_blocker(harness).is_none()
    }

    /// The same provider-owned work prerequisite used by checkpoint admission.
    pub fn checkpoint_background_blocker(&self, harness: HarnessKind) -> Option<&'static str> {
        crate::activity::checkpoint_blocker(&self.facts(), harness)
    }

    /// Whether a routine checkpoint may start now, or why it has to wait.
    /// See [`crate::activity::routine_checkpoint_wait`].
    #[must_use]
    pub fn routine_checkpoint_wait(
        &self,
        harness: HarnessKind,
    ) -> Option<crate::activity::CheckpointWait> {
        crate::activity::routine_checkpoint_wait(&self.facts(), harness)
    }
}

/// On-disk record format for a relay event.
/// - `1` (chained): folds `previous_digest` into the digest, forming a hash
///   chain. This is the legacy format; a record with no `format` key on disk is
///   read as v1.
/// - `2` (self-describing): carries no `previous_digest`; the digest depends
///   only on the record's own content, so a corrupt record cannot invalidate
///   its neighbours.
pub const RELAY_EVENT_FORMAT_V1: u8 = 1;
pub const RELAY_EVENT_FORMAT_V2: u8 = 2;

fn default_relay_event_format() -> u8 {
    RELAY_EVENT_FORMAT_V1
}

fn is_relay_event_format_v1(format: &u8) -> bool {
    *format == RELAY_EVENT_FORMAT_V1
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RelayEvent {
    /// Record format. Skipped on the wire when v1 so existing v1 journals
    /// round-trip byte-for-byte and old records (no `format` key) read as v1.
    #[serde(
        default = "default_relay_event_format",
        skip_serializing_if = "is_relay_event_format_v1"
    )]
    pub format: u8,
    pub ordinal: u64,
    /// Predecessor digest, forming the v1 chain. Absent (empty) for v2 records.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub previous_digest: String,
    pub digest: String,
    pub recorded_at_ms: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub command_id: Option<String>,
    pub observation: RelayObservation,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MailboxHookLeaseReturnReason {
    Timeout,
    WorkerRestart,
    TurnEnded,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MailboxHookLease {
    pub lease_id: String,
    pub events: Vec<MailboxEvent>,
    pub hook_event: String,
    pub expires_at_ms: i64,
    /// A queued user prompt delivered as context at this tool boundary.
    /// The queue remains the authoritative source for the prompt text.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub steering: Option<MailboxHookSteering>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct MailboxHookSteering {
    pub command_id: String,
    pub active_prompt_id: String,
    pub queued_prompt_id: String,
}

// Protocol 71 peers hash the pre-systemPrompt AgentInitialized wire shape.
// Negotiation uses the original capabilities; only this journal view omits it.
fn serialize_initialized_capabilities<S: serde::Serializer>(
    capabilities: &AgentCapabilities,
    serializer: S,
) -> std::result::Result<S::Ok, S::Error> {
    let mut compatible = capabilities.clone();
    compatible.session_capabilities.system_prompt = None;
    compatible.serialize(serializer)
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", content = "data", rename_all = "snake_case")]
pub enum RelayObservation {
    QuestionTargetUpdated {
        question: crate::assessment::InferredQuestion,
        question_message: String,
    },
    QuestionLocatorFinished {
        completed_ordinal: u64,
        question_message: Option<String>,
    },
    ManagedSubagentConfigured {
        managed: bool,
    },
    /// The worker's recount of how many of a finished turn's work processes
    /// are alive. Dropped when it names a turn other than the current one.
    WorkLivenessChanged {
        liveness: crate::work_facts::WorkLiveness,
    },
    HandbackCheckStarted {
        assignment_id: String,
    },
    TurnAssessmentUpdated {
        assessment: Box<crate::assessment::TurnAssessment>,
    },
    SteeringUnconfirmed {
        command_id: String,
        message: String,
    },
    NativeAgent {
        event: crate::native_agent::NativeAgentEvent,
    },
    AgentInitialized {
        protocol_version: AcpProtocolVersion,
        #[serde(serialize_with = "serialize_initialized_capabilities")]
        capabilities: Box<AgentCapabilities>,
        agent_info: Option<Implementation>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        runtime: Option<crate::harness_runtime::RuntimeIdentity>,
    },
    SessionOpened {
        native_session_id: String,
        resumed: bool,
        /// This session was opened fresh because the recorded native session
        /// could not be reloaded. Older journals omit it, and `false` is never
        /// written: the event digest covers this encoding, so emitting the
        /// field for existing events would invalidate every journal on disk.
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        native_continuity_lost: bool,
        /// The native session this one replaced because the harness had no
        /// record of it and this session never used it, so nothing was lost.
        /// A resume that expected the replaced session accepts the new one on
        /// this evidence alone. Absent on every other open, which keeps the
        /// digests of existing records valid.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        replaced_unused_native_session_id: Option<String>,
    },
    SessionConfigured {
        config_options: Vec<SessionConfigOption>,
    },
    SessionModesConfigured {
        modes: Option<SessionModeState>,
    },
    SessionUpdate {
        update: Box<SessionUpdate>,
    },
    PermissionAutoApproved {
        option_id: String,
        option_name: String,
    },
    ElicitationRequested {
        request: ElicitationRequest,
    },
    GuardianReviewed {
        review: crate::guardian::PriorGuardianReview,
    },
    ElicitationResolved {
        elicitation_id: String,
        action: String,
        /// Rendered user reply, with secret fields masked before recording.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reply: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        answers: Option<Vec<crate::guardian::TrustedUserAnswerField>>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        permission_decision: Option<crate::guardian::ManualPermissionDecision>,
    },
    ElicitationsCleared,
    CommandQueued {
        command_id: String,
        command: RelayCommand,
        created_at_ms: i64,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        insert_at_front: bool,
    },
    CommandStarted {
        command_id: String,
        started_at_ms: i64,
    },
    CommandCompleted {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        barrier_command_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        command: Option<RelayCommandKind>,
        command_id: String,
        outcome: RelayCommandOutcome,
    },
    RetryAssessmentStarted {
        command_id: String,
        evidence: Box<crate::activity::verdict::TurnEvidence>,
    },
    RetryAssessmentResolved {
        command_id: String,
        assessment_ordinal: u64,
        retryable: bool,
    },
    CommandRejected {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reason: Option<crate::event_outcome::OutcomeReason>,
        command_id: String,
        command: RelayCommandKind,
        message: String,
    },
    CommandInterrupted {
        /// Atomically transfer the interrupted prompt's payload to recovery.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        continuation_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        reason: Option<crate::event_outcome::OutcomeReason>,
        command_id: String,
        command: RelayCommandKind,
        message: String,
    },
    UserShellOutput {
        command_id: String,
        command: String,
        stdout: String,
        stderr: String,
        stdout_truncated: bool,
        stderr_truncated: bool,
    },
    ConfigurationUpdated {
        key: String,
        value: String,
    },
    CheckpointReady {
        command_id: String,
        through: u64,
    },
    SessionFault {
        reason: crate::event_outcome::OutcomeReason,
        message: String,
    },
    Warning {
        message: String,
    },
    /// The target-side session control plane was replaced. This is a typed
    /// transcript event so clients can surface it as unread attention without
    /// interpreting arbitrary system text.
    SessionRestarted,
    /// What a client-run terminal produced, journaled once when its child was
    /// reaped. The agent already read the full output over `terminal/output`;
    /// this copy is tail-capped for the person reading the transcript.
    TerminalOutput {
        terminal_id: String,
        output: String,
        truncated: bool,
        exit_code: Option<u32>,
        signal: Option<String>,
    },
    /// A controller-authored conversation line. Unlike a warning it reports
    /// something Hel did on purpose, so it reaches the transcript unadorned.
    Notice {
        message: String,
    },
    /// A hook has temporarily claimed these events. They become delivered
    /// only when the hook acknowledges its flushed stdout response.
    MailboxHookLeaseCreated {
        lease: MailboxHookLease,
    },
    /// Return an unacknowledged hook lease to the head of the pending queue.
    MailboxHookLeaseReturned {
        lease_id: String,
        reason: MailboxHookLeaseReturnReason,
    },
    /// Events were acknowledged by a tool hook or attached to one queued
    /// prompt. MailboxWake's CommandQueued event records the wake path itself.
    MailboxEventsDelivered {
        event_keys: Vec<String>,
        path: MailboxDeliveryPath,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        prompt_command_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        hook_event: Option<String>,
        /// Event content for a useful user-facing delivery notice. Empty on
        /// older journal records, whose summaries remain count-only.
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        events: Vec<MailboxEvent>,
        /// Present for hook delivery acknowledged against a durable lease.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        lease_id: Option<String>,
        /// A steer prompt delivered by the same acknowledged hook lease.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        steering: Option<MailboxHookSteering>,
    },
    /// The harness began working. Claude records this on an autonomous turn
    /// announcement or output without a prompt; Codex records native execution starts,
    /// including ordinary replies. Only starts outside a user turn add an
    /// autonomous-turn transcript marker.
    HarnessTurnStarted {
        started_at_ms: i64,
    },
    /// The harness reached a turn boundary on its own. `origin` is the
    /// adapter's reported origin kind, kept for diagnostics.
    HarnessTurnSettled {
        /// Present only for an autonomous turn; absent in older journals to preserve digests.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        autonomous: Option<SettledHarnessTurn>,
        origin: Option<String>,
        /// Whether a prompt of ours was still running when the turn settled.
        /// The relay keeps `Running` for it; the projection cannot see
        /// `active_prompt`, so the event carries the answer.
        #[serde(default)]
        prompt_in_flight: bool,
    },
    Closing,
    Closed,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", content = "data", rename_all = "snake_case")]
pub enum RelayCommandOutcome {
    ContextCleared {
        native_session_id: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        memory: Option<String>,
    },
    Prompt {
        stop_reason: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        diagnostic: Option<crate::diagnostic::TurnDiagnostic>,

        #[serde(default, skip_serializing_if = "Option::is_none")]
        usage: Option<crate::usage::TokenUsage>,
        /// What the worker observed of a sub-agent's processes and working tree
        /// when the turn ended, captured before this outcome is published, so
        /// the facts and the outcome are one record and replay carries them.
        /// Absent for a session that is not a sub-agent and from older workers.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        work_facts: Option<Box<crate::work_facts::WorkFacts>>,
    },
    UserShell {
        result: UserShellResult,
    },
    UserShellCancelled,
    Configured,
    GoalControlled,
    SessionModeSet,
    Cancelled,
    Steered {
        queued_command_id: String,
    },
    /// The harness had no running turn to take the steered prompt and handed
    /// it back. The prompt keeps its place at the head of the queue.
    SteeringReturned {
        queued_command_id: String,
    },
    Closed,
    QueueChanged {
        removed_command_ids: Vec<String>,
    },
    CheckpointCompleted,
    CheckpointReleased,
    RecoveryFloorAdvanced,
    NoticeRecorded,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ClaimedSteeringPrompt {
    /// Runtime-only store location; never sent or persisted.
    #[serde(skip)]
    pub attachment_root: Option<std::path::PathBuf>,
    pub queued_command_id: String,
    pub prompt: Vec<ContentBlock>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ClaimedRelayCommand {
    pub command_id: String,
    pub accepted_ordinal: u64,
    pub command: RelayCommand,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub hidden_prompt_context: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub quota_interrupted_input: Vec<ContentBlock>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub steering_prompt: Option<ClaimedSteeringPrompt>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PendingPromptContext {
    pub text: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub attached_command_id: Option<String>,
}

/// Return interrupted prompt context ahead of context that arrived later.
pub fn prepend_pending_prompt_context(pending: &mut Option<PendingPromptContext>, context: String) {
    match pending {
        Some(pending) => pending.text = format!("{context}\n\n{}", pending.text),
        None => {
            *pending = Some(PendingPromptContext {
                text: context,
                attached_command_id: None,
            })
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct PendingUserShellContext {
    pub shell_command_id: String,
    pub accepted_ordinal: u64,
    pub text: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub attached_command_id: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum RelayDispatchState {
    Queued,
    Pending,
    InFlight,
    Completed,
    Rejected,
    Interrupted,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct RelayDispatchRecord {
    pub command: RelayCommand,
    pub state: RelayDispatchState,
}

impl RelayDispatchRecord {
    /// Whether this prompt may already have reached the harness, so the
    /// native session may hold its history.
    pub fn prompt_may_have_reached_agent(&self) -> bool {
        self.command.prompt_blocks().is_some()
            && !matches!(
                self.state,
                RelayDispatchState::Queued | RelayDispatchState::Pending
            )
    }
}

/// The durable half of an open harness-initiated turn.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct StoredHarnessTurn {
    /// Whether no Mjolnir prompt was in flight when this turn began.
    #[serde(default)]
    pub autonomous: bool,
    pub started_at_ms: i64,
    /// Ordinal of the `harness_turn_started` event that opened this turn.
    pub first_ordinal: u64,
}

/// A stop aimed at one open autonomous harness turn, named by the ordinal that
/// opened it. The journal's `Cancel`/`CancelTurn` events own it.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HarnessTurnCancel {
    pub first_ordinal: u64,
    /// The runtime acknowledged a stop of this turn.
    pub applied: bool,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(try_from = "StoredCommandReceipt")]
pub struct HandledRelayCommand {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub terminal_identity: Option<TerminalRelayCommandIdentity>,
    pub accepted_ordinal: u64,
    pub terminal_ordinal: Option<u64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub outcome: Option<RelayCommandOutcome>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub failure: Option<String>,
}

#[derive(Deserialize)]
struct StoredCommandReceipt {
    // Before revision 30, a receipt kept a copy of the command.
    command: Option<RelayCommand>,
    terminal_identity: Option<TerminalRelayCommandIdentity>,
    accepted_ordinal: u64,
    terminal_ordinal: Option<u64>,
    outcome: Option<RelayCommandOutcome>,
    failure: Option<String>,
}

impl TryFrom<StoredCommandReceipt> for HandledRelayCommand {
    type Error = anyhow::Error;

    fn try_from(stored: StoredCommandReceipt) -> anyhow::Result<Self> {
        let mut terminal_identity = stored.terminal_identity;
        if terminal_identity.is_none()
            && stored.terminal_ordinal.is_some()
            && let Some(command) = &stored.command
        {
            terminal_identity = Some(TerminalRelayCommandIdentity::from_command(command)?);
        }
        Ok(Self {
            terminal_identity,
            accepted_ordinal: stored.accepted_ordinal,
            terminal_ordinal: stored.terminal_ordinal,
            outcome: stored.outcome,
            failure: stored.failure,
        })
    }
}

/// The information a terminal receipt needs after its execution payload is gone.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct TerminalRelayCommandIdentity {
    pub digest: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mailbox_event_key: Option<String>,
    pub prompt: bool,
    pub cancels_capacity_retry: bool,
    pub releases_history: bool,
}

impl HandledRelayCommand {
    /// Mailbox keys preserve event identity across plain-text/structured retries.
    pub fn matches_command(
        &self,
        live_command: Option<&RelayCommand>,
        command: &RelayCommand,
    ) -> anyhow::Result<bool> {
        if let Some(original) = live_command {
            return Ok(original == command
                || matches!((original, command),
                (RelayCommand::DeliverMailboxEvent { event: original },
                 RelayCommand::DeliverMailboxEvent { event: retry }) if original.key == retry.key));
        }
        let Some(identity) = &self.terminal_identity else {
            return Ok(false);
        };
        if let RelayCommand::DeliverMailboxEvent { event } = command
            && identity.mailbox_event_key.as_ref() == Some(&event.key)
        {
            return Ok(true);
        }
        Ok(identity.digest == relay_command_digest(command)?)
    }
}

fn relay_command_digest(command: &RelayCommand) -> anyhow::Result<String> {
    use sha2::{Digest, Sha256};
    // Object insertion order is not part of command equality, including ACP
    // extension metadata and builds that enable serde_json's preserve_order.
    let mut value = serde_json::to_value(command)?;
    value.sort_all_objects();
    Ok(crate::hex::lower_hex(Sha256::digest(serde_json::to_vec(
        &value,
    )?)))
}

/// Worker-owned assignment identity and evidence, replayed from delivery events.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct HandbackChecks {
    pub assignment_id: Option<String>,
    pub checked: std::collections::BTreeSet<String>,
    /// Instructions only, allocated on the first delivered parent assignment.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub context: Option<crate::assessment::ContextHistory>,
}

/// Durable native-history proof, independent of the journal's retained prefix.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct NativeSessionUseEvidence {
    pub version: u32,
    pub native_session_id: String,
    pub opened_ordinal: Option<u64>,
    pub usage: NativeSessionUse,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum NativeSessionUse {
    Unknown,
    Unused,
    Used,
}

/// See [`RelaySnapshot::accepted_launch`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AcceptedLaunch {
    pub harness: HarnessKind,
    /// The last initial model a launch named. A launch that names none keeps
    /// this value, so a sub-agent whose spawn model was applied does not lose
    /// its accepted model when later launches omit it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub initial_model: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RelaySnapshot {
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub review_open: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recorded_handbacks: Vec<crate::subagent::SubagentHandback>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub locally_reported_finishes: Vec<crate::subagent::LocalFinishReceipt>,

    /// Final reply of the latest completed turn, retained for its late assessment.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub completed_reply_message: Option<String>,
    #[serde(default)]
    pub managed_subagent: bool,
    /// Whether the work processes the latest finished turn left running are
    /// still alive. Owned by the worker (see [`crate::work_facts::WorkLiveness`]).
    /// Set when a turn completes with live process identities, cleared when
    /// the next prompt is accepted.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub work_liveness: Option<crate::work_facts::WorkLiveness>,
    /// Facts of the latest autonomous harness turn of a managed child.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub harness_turn_work: Option<HarnessTurnWork>,
    #[serde(default)]
    pub handback_checks: HandbackChecks,
    /// Survives queue removal and receipt GC, fencing reminders for older turns.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub latest_prompt_accepted_ordinal: Option<u64>,
    #[serde(default)]
    pub assessment_questions: std::collections::BTreeSet<String>,
    /// Worker-owned form bodies survive acknowledgement-based journal GC.
    /// A null body preserves an open legacy ID whose event was already pruned.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub pending_elicitations: BTreeMap<String, Option<ElicitationRequest>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub assessment: Option<Arc<crate::assessment::TurnAssessment>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    /// Latest input-requiring completion that the person has yet to address.
    pub request: Option<crate::assessment::OpenRequest>,
    #[serde(default)]
    pub notification_stack: Arc<NotificationStack>,
    /// Acknowledged completions stay pruned even if their assessments arrive later.
    #[serde(default)]
    pub notifications_read_through: u64,
    #[serde(default)]
    /// Journal ordinal of the latest person input; only snapshot apply advances it.
    pub person_input_through: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub assessment_context: Option<Arc<crate::assessment::ContextHistory>>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub trusted_user_inputs: Vec<crate::guardian::TrustedUserInput>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub delegated_parent_instructions: Vec<crate::guardian::DelegatedParentInstruction>,
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub delegated_parent_instructions_omitted: bool,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub prior_guardian_reviews: Vec<crate::guardian::PriorGuardianReview>,
    /// The latest prompt's completion identity; see `TurnCompletion`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub turn_completion: Option<crate::activity::verdict::TurnCompletion>,
    #[serde(default)]
    pub continuation: crate::continuation::ContinuationState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub steering: Option<SteeringOperation>,
    /// Receiver of each accepted legacy Cancel, retained until that command settles.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub cancel_steer_receivers: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cancelling_prompt_id: Option<String>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub native_agents: BTreeMap<String, crate::native_agent::NativeAgent>,
    #[serde(default)]
    pub native_agent_replay: Option<BTreeMap<String, crate::native_agent::NativeAgent>>,
    #[serde(default)]
    pub goal: crate::goal::GoalState,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub capacity_retry: Option<CapacityRetry>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub retry_assessment: Option<RetryAssessment>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub activity_turn_started_at_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub store_id: Option<String>,
    pub format_version: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub idle_since_ms: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub activity_was_idle: Option<bool>,
    pub session_id: String,
    pub execution: RelayExecutionState,
    pub latest_ordinal: u64,
    pub latest_digest: String,
    pub acknowledged_through: u64,
    pub acknowledged_digest: String,
    pub recovery_floor_ordinal: u64,
    pub recovery_floor_digest: String,
    pub native_session_id: Option<String>,
    /// Persisted alongside the native id so a controller that reconnects
    /// after the fallback still sees that continuity was lost.
    #[serde(default)]
    pub native_continuity_lost: bool,
    /// The native session `native_session_id` replaced because it was never
    /// used. Cleared by the next open or clear. Written only while set, so an
    /// older worker still reads every other snapshot.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub replaced_unused_native_session_id: Option<String>,
    /// The native thread behind `native_session_id` has been used: a prompt
    /// was transmitted to it, Claude Code reported a model cycle's result, it
    /// was resumed rather than created here, or its identity arrived from
    /// outside this journal. Codex writes a thread's rollout only at its first user
    /// message, so an unused thread can be missing on disk and safely
    /// replaced; a used one cannot. Older snapshots omit the field and read as
    /// `false`. It resets on `ContextCleared` and on a non-resumed
    /// `SessionOpened` that records a new native session id. It is omitted
    /// while false so an older worker keeps reading the snapshots of sessions
    /// that never used their thread.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub native_session_used: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub native_use_evidence: Option<NativeSessionUseEvidence>,
    /// Accepted command receipts retained until their durable operation finishes.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub command_retention: BTreeMap<String, BTreeSet<String>>,
    /// Accepted startup identities, including migrated pins without receipt bodies.
    /// Seeding consults this lifetime set even after context clear.
    #[serde(default, skip_serializing_if = "BTreeSet::is_empty")]
    pub initial_command_ids: BTreeSet<String>,
    /// Upgrade protection until the daemon reconciles the outstanding Move.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub legacy_command_retention: bool,
    /// Ordinal of the `SessionOpened` that recorded `native_session_id`. It
    /// places the current native session relative to `recovery_floor_ordinal`:
    /// a session opened above the floor has everything about it recorded in
    /// the events this snapshot still describes, so a released archive below
    /// the floor cannot hide history belonging to it. Older snapshots omit the
    /// field and read as `None`, which is treated as unknown, and it is
    /// written only once a session has been opened, so an older worker keeps
    /// reading the snapshots of sessions that never opened one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub native_session_opened_ordinal: Option<u64>,
    /// This relay was restored from a checkpoint whose conversation shows the
    /// native session it continues never received a prompt
    /// (`RestoredRelaySeed::native_session_unused`). The identity arrives with
    /// the launch configuration rather than from this journal, and this is the
    /// evidence that it is unused. The first `SessionOpened` clears it, since
    /// that opening then places the session against the recovery floor. Written
    /// only while true, so an older worker still reads every other snapshot.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    pub restored_native_session_unused: bool,
    pub agent_capabilities: Option<Box<AgentCapabilities>>,
    pub agent_info: Option<Implementation>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub runtime: Option<crate::harness_runtime::RuntimeReceipt>,
    pub config_options: Arc<Vec<SessionConfigOption>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub modes: Option<SessionModeState>,
    pub available_commands: Arc<Vec<AvailableCommand>>,
    pub config: BTreeMap<String, String>,
    /// The launch the accepted model and effort in `config` belong to. A
    /// launch on another harness, or one naming another initial model,
    /// retires them before they are restored (#1704). `None` in a journal
    /// written before the field existed.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub accepted_launch: Option<AcceptedLaunch>,
    pub active_prompt: Option<ActiveRelayPrompt>,
    pub queued_prompts: Vec<QueuedRelayPrompt>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub pending_prompt_context: Option<PendingPromptContext>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub pending_user_shell_contexts: Vec<PendingUserShellContext>,
    /// Events waiting for a hook, prompt, or idle wake to claim them.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub pending_mailbox_events: Vec<MailboxEvent>,
    /// Events exposed to a hook whose output has not yet been acknowledged.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub mailbox_hook_lease: Option<MailboxHookLease>,
    /// Recently delivered event keys and their journal ordinals. Pending keys
    /// remain represented by `pending_mailbox_events` until delivery.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub delivered_mailbox_event_keys: BTreeMap<String, u64>,
    /// Mailbox context already claimed for a prompt that has not yet reached
    /// a terminal dispatch state. This closes the journal/snapshot crash gap.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub mailbox_prompt_contexts: BTreeMap<String, String>,
    /// Input owned by quota-stopped turns, awaiting the next eligible prompt.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub quota_interrupted_input: Vec<ContentBlock>,
    /// Retained input claimed by a started prompt, until it completes.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub quota_prompt_contexts: BTreeMap<String, Vec<ContentBlock>>,
    /// Inputs confirmed injected into each still-owned turn, in injection order.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub steered_prompt_contexts: BTreeMap<String, Vec<ContentBlock>>,
    /// Prompt and shell context frozen at turn start.
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub frozen_prompt_contexts: BTreeMap<String, String>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub active_user_shells: BTreeMap<String, ActiveUserShell>,
    /// Ignored. Protocol 26 workers persisted a Move seal here; the field
    /// stays so their stores still open after an upgrade.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub command_ledger_seal: Option<String>,
    pub checkpoint_barrier: Option<String>,
    pub checkpoint_ready_through: Option<u64>,
    pub checkpoint_ready_digest: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub harness_turn: Option<StoredHarnessTurn>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_harness_turn_started_ordinal: Option<u64>,
    /// The stop aimed at the open autonomous harness turn, while that turn is
    /// open. Set when a `Cancel` or `CancelTurn` is accepted with no prompt of
    /// ours running, so every settle the stop causes finds it however the
    /// harness's result and the acknowledgement race. Never serialized once
    /// the turn settles.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cancelling_harness_turn: Option<HarnessTurnCancel>,
    /// Ignored. Protocol 26 workers persisted durable command receipts here;
    /// the field stays so their stores still open after an upgrade.
    #[serde(default, skip_serializing_if = "BTreeSet::is_empty")]
    pub retained_command_receipts: BTreeSet<String>,
    /// Ignored, kept for the same reason as `retained_command_receipts`.
    #[serde(default, skip_serializing_if = "BTreeSet::is_empty")]
    pub cancelled_command_admissions: BTreeSet<String>,
    pub handled_commands: BTreeMap<String, HandledRelayCommand>,
    pub dispatches: BTreeMap<String, RelayDispatchRecord>,
    /// Active same-target in-place Move dispatch hold, bound to this relay's `store_id`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub in_place_move_hold: Option<InPlaceMoveHold>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct SettledHarnessTurn {
    pub start_ordinal: u64,
    pub stop_reason: String,
    /// What a managed child's worker observed when this turn ended, as for a
    /// prompt's outcome. Absent for other sessions and in older journals,
    /// which keeps their digests.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub work_facts: Option<Box<crate::work_facts::WorkFacts>>,
}

/// The facts a managed child's worker observed when its latest autonomous
/// harness turn ended. A prompted turn's facts live in its handled command;
/// this is the same record for a turn no prompt of ours started, so the
/// worker's liveness watcher can recount its processes.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct HarnessTurnWork {
    /// The settle event's ordinal: the `completed_ordinal` of the turn.
    pub completed_ordinal: u64,
    pub facts: crate::work_facts::WorkFacts,
}

impl RelaySnapshot {
    /// The stored assessment history as readers must see it: without the
    /// user messages that today's rules attribute to Mjolnir. The history is
    /// stored as written so journal digests stay valid; every reader that
    /// hands it to Jev or the question locator goes through here.
    pub fn authorization_context(&self) -> Option<crate::assessment::ContextHistory> {
        self.assessment_context
            .as_deref()
            .map(crate::assessment::ContextHistory::reader_view)
    }

    pub fn trusted_user_inputs(&self) -> Vec<crate::guardian::TrustedUserInput> {
        self.trusted_user_inputs.clone()
    }

    pub fn prior_guardian_reviews(&self) -> Vec<crate::guardian::PriorGuardianReview> {
        self.prior_guardian_reviews.clone()
    }

    /// The open turn that began without a prompt.
    pub fn autonomous_harness_turn(&self) -> Option<StoredHarnessTurn> {
        self.harness_turn.filter(|turn| turn.autonomous)
    }
    pub fn new(session_id: String) -> Self {
        Self {
            review_open: false,
            recorded_handbacks: Vec::new(),
            locally_reported_finishes: Vec::new(),
            in_place_move_hold: None,
            handback_checks: Default::default(),
            assessment_questions: Default::default(),
            pending_elicitations: Default::default(),
            completed_reply_message: None,
            managed_subagent: false,
            work_liveness: None,
            harness_turn_work: None,
            assessment: None,
            request: None,
            notification_stack: Arc::default(),
            notifications_read_through: 0,
            person_input_through: 0,
            assessment_context: Some(Default::default()),
            trusted_user_inputs: Vec::new(),
            delegated_parent_instructions: Vec::new(),
            delegated_parent_instructions_omitted: false,
            accepted_launch: None,
            prior_guardian_reviews: Vec::new(),
            latest_prompt_accepted_ordinal: None,
            turn_completion: None,
            continuation: Default::default(),
            steering: None,
            cancel_steer_receivers: BTreeMap::new(),
            cancelling_prompt_id: None,
            native_agents: BTreeMap::new(),
            native_agent_replay: None,
            goal: Default::default(),
            capacity_retry: None,
            retry_assessment: None,
            activity_turn_started_at_ms: None,
            store_id: None,
            format_version: RELAY_STATE_VERSION,
            idle_since_ms: None,
            activity_was_idle: None,
            session_id,
            execution: RelayExecutionState::Idle,
            latest_ordinal: 0,
            latest_digest: RELAY_EVENT_GENESIS_DIGEST.to_owned(),
            acknowledged_through: 0,
            acknowledged_digest: RELAY_EVENT_GENESIS_DIGEST.to_owned(),
            recovery_floor_ordinal: 0,
            recovery_floor_digest: RELAY_EVENT_GENESIS_DIGEST.to_owned(),
            native_session_id: None,
            native_continuity_lost: false,
            replaced_unused_native_session_id: None,
            native_session_used: false,
            native_use_evidence: None,
            command_retention: BTreeMap::new(),
            initial_command_ids: BTreeSet::new(),
            legacy_command_retention: false,
            native_session_opened_ordinal: None,
            restored_native_session_unused: false,
            agent_capabilities: None,
            agent_info: None,
            runtime: None,
            config_options: Arc::default(),
            modes: None,
            available_commands: Arc::default(),
            config: BTreeMap::new(),
            active_prompt: None,
            queued_prompts: Vec::new(),
            pending_prompt_context: None,
            pending_user_shell_contexts: Vec::new(),
            pending_mailbox_events: Vec::new(),
            mailbox_hook_lease: None,
            delivered_mailbox_event_keys: BTreeMap::new(),
            mailbox_prompt_contexts: BTreeMap::new(),
            quota_interrupted_input: Vec::new(),
            quota_prompt_contexts: BTreeMap::new(),
            steered_prompt_contexts: BTreeMap::new(),
            frozen_prompt_contexts: BTreeMap::new(),
            active_user_shells: BTreeMap::new(),
            command_ledger_seal: None,
            checkpoint_barrier: None,
            checkpoint_ready_through: None,
            checkpoint_ready_digest: None,
            harness_turn: None,
            last_harness_turn_started_ordinal: None,
            cancelling_harness_turn: None,
            retained_command_receipts: BTreeSet::new(),
            cancelled_command_admissions: BTreeSet::new(),
            handled_commands: BTreeMap::new(),
            dispatches: BTreeMap::new(),
        }
    }

    /// Whether a `/clear` is still waiting or running. Terminal records stay
    /// in the ledger until the daemon acknowledges their events, so they are
    /// history, not work: a completed, rejected or interrupted clear must not
    /// hold later work back.
    pub fn clear_context_in_progress(&self) -> bool {
        self.dispatches.values().any(|dispatch| {
            matches!(dispatch.command, RelayCommand::ClearContext)
                && matches!(
                    dispatch.state,
                    RelayDispatchState::Queued
                        | RelayDispatchState::Pending
                        | RelayDispatchState::InFlight
                )
        })
    }

    /// When the in-progress `/clear` began, which activity treats as a turn.
    pub fn clear_context_started_at_ms(&self) -> Option<i64> {
        self.clear_context_in_progress()
            .then_some(self.activity_turn_started_at_ms)
            .flatten()
    }

    /// Semantic input is derived from the request and the person's durable frontier.
    pub fn open_request(&self) -> Option<&crate::assessment::OpenRequest> {
        self.request.as_ref().filter(|request| {
            !self.managed_subagent && request.question.completed_ordinal > self.person_input_through
        })
    }

    /// Used at command admission and during journal replay.
    pub fn validate_notification_command(
        &self,
        command: &RelayCommand,
    ) -> Result<(), &'static str> {
        match command {
            RelayCommand::ClearNotifications { .. } | RelayCommand::NotificationsRead { .. }
                if self.checkpoint_barrier.is_some() =>
            {
                Err("The session is checkpointing")
            }
            RelayCommand::ClearNotifications { revision }
                if self.notification_stack.revision != *revision
                    || self.notification_stack.entries.is_empty() =>
            {
                Err("The notification stack changed")
            }
            RelayCommand::NotificationsRead { through } if *through > self.latest_ordinal => {
                Err("The read cursor is ahead of the relay")
            }
            _ => Ok(()),
        }
    }

    /// Choose recovery identity from this ledger so occupied generations cannot
    /// reject a restart transfer. Replay sees the same ledger and choice.
    pub fn restart_continuation_id(&self, command_id: &str) -> String {
        let mut id = crate::continuation::restart_continuation_id(command_id);
        while self.handled_commands.contains_key(&id) {
            id = crate::continuation::restart_continuation_id(&id);
        }
        id
    }

    pub fn operational_state(&self) -> RelayOperationalState {
        RelayOperationalState {
            review_open: self.review_open,
            recorded_handbacks: self.recorded_handbacks.clone(),
            locally_reported_finishes: self.locally_reported_finishes.clone(),
            in_place_move_hold: self.in_place_move_hold.clone(),
            assessment: self.assessment.clone(),
            open_request: self.open_request().cloned(),
            notification_stack: self.notification_stack.clone(),
            notifications_read_through: self.notifications_read_through,
            person_input_through: self.person_input_through,
            work_liveness: self.work_liveness.clone(),
            undelivered_mailbox_event_keys: self
                .pending_mailbox_events
                .iter()
                .chain(
                    self.mailbox_hook_lease
                        .iter()
                        .flat_map(|lease| &lease.events),
                )
                .map(|event| event.key.clone())
                .collect(),
            assessment_context: self.assessment_context.clone(),
            turn_completion: self.turn_completion.clone(),
            continuation: self.continuation.clone(),
            relay_protocol_version: None,
            native_agents: self.native_agents.values().cloned().collect(),
            steering: self.steering.clone(),
            cancelling_prompt_id: self.cancelling_prompt_id.clone(),
            clear_context: false,
            clear_context_started_at_ms: self.clear_context_started_at_ms(),
            native_agent_count: self
                .native_agents
                .values()
                .filter(|agent| agent.state == crate::native_agent::NativeAgentState::Running)
                .count(),
            expected_continuation: None,
            inferred_idle_since_ms: None,
            task_settled_at_ms: None,
            background_needed: None,
            goal: self.goal.clone(),
            capacity_retry: self.capacity_retry.clone().filter(|r| !r.submitted),
            retry_assessment_pending: self.assessment.as_ref().is_some_and(|a| {
                matches!(
                    a.status,
                    crate::assessment::Status::Pending | crate::assessment::Status::Failed
                )
            }) || self.retry_assessment.is_some(),
            authentication_retry_waiting: None,
            jev_rate_limit: None,
            held_login_fingerprint: None,
            authentication_retry_intent: None,
            activity_turn_started_at_ms: self.activity_turn_started_at_ms,
            store_id: self.store_id.clone(),
            session_id: self.session_id.clone(),
            idle_since_ms: self.idle_since_ms,
            execution: self.execution,
            latest_ordinal: self.latest_ordinal,
            latest_digest: self.latest_digest.clone(),
            acknowledged_through: self.acknowledged_through,
            acknowledged_digest: self.acknowledged_digest.clone(),
            recovery_floor_ordinal: self.recovery_floor_ordinal,
            recovery_floor_digest: self.recovery_floor_digest.clone(),
            native_session_id: self.native_session_id.clone(),
            native_continuity_lost: self.native_continuity_lost,
            replaced_unused_native_session_id: self.replaced_unused_native_session_id.clone(),
            // Readiness belongs to the current worker process, so durable
            // snapshots must never carry it across a restart.
            checkpoint_only: false,
            acp_ready: None,
            harness_preparation: None,
            agent_capabilities: self.agent_capabilities.clone(),
            agent_info: self.agent_info.clone(),
            runtime: self.runtime.clone(),
            // Steering support belongs to the connected harness, like readiness.
            steering_supported: None,
            mailbox_delivery: None,
            turn_controls: None,
            config_options: self.config_options.clone(),
            modes: self.modes.clone(),
            available_commands: self.available_commands.clone(),
            config: self.config.clone(),
            active_prompt: self.active_prompt.clone(),
            queued_prompts: self.queued_prompts.clone(),
            active_user_shells: self.active_user_shells.values().cloned().collect(),
            active_agent_terminals: Vec::new(),
            checkpoint_barrier: self.checkpoint_barrier.clone(),
            checkpoint_ready: self
                .checkpoint_ready_through
                .zip(self.checkpoint_ready_digest.as_ref())
                .map(|(ordinal, digest)| RelayCursor {
                    ordinal,
                    digest: digest.clone(),
                }),
            last_acp_activity_at_ms: None,
            current_step_started_at_ms: None,
            foreground_tool_started_at_ms: None,
            // Live process facts, like the ones below: only
            // `DurableRelay::operational_state` can see them, and a tool call
            // a dead harness had open is not inherited by its replacement.
            tools_in_flight: Vec::new(),
            activity: None,
            harness_turn: self.harness_turn.map(|turn| HarnessTurn {
                started_at_ms: turn.started_at_ms,
            }),
            last_harness_turn_started_ordinal: self.last_harness_turn_started_ordinal,
            // Filled in by `DurableRelay::operational_state`, which is the
            // only place that can see live processes.
            background_commands: Vec::new(),
            // Provider task knowledge belongs to the current worker process.
            background_work_known: None,
        }
    }

    pub fn retained_through(&self) -> u64 {
        retained_event_ordinal(
            super::RELAY_PROTOCOL_VERSION,
            self.acknowledged_through,
            self.recovery_floor_ordinal,
        )
    }

    pub fn retained_digest(&self) -> &str {
        &self.acknowledged_digest
    }

    pub fn record_native_use(&mut self, usage: NativeSessionUse) {
        if let Some(id) = &self.native_session_id {
            self.native_use_evidence = Some(NativeSessionUseEvidence {
                version: 1,
                native_session_id: id.clone(),
                opened_ordinal: self.native_session_opened_ordinal,
                usage,
            });
        }
    }
}

fn retained_event_ordinal(protocol: u32, acknowledged: u64, recovery_floor: u64) -> u64 {
    if protocol < super::RELAY_COMMAND_RETENTION_PROTOCOL {
        acknowledged.min(recovery_floor)
    } else {
        acknowledged
    }
}

#[cfg(test)]
mod native_continuity_encoding_tests {
    use super::*;

    /// A `session_opened` record written before the flag existed, copied from
    /// a live journal. Its digest covers the encoding without the field, so
    /// the field must stay absent when it is false or every existing journal
    /// fails validation on the next worker start.
    const RECORDED_BEFORE_THE_FLAG: &str = r#"{"format":2,"ordinal":493425,"digest":"28c6574464b1361ad00dedd7cb04dac0c617948e290936082f1fd354334b262e","recorded_at_ms":1789421283703,"observation":{"type":"session_opened","data":{"native_session_id":"fe6031fb-9af5-49ca-a587-5a816de61f86","resumed":false}}}"#;

    // Hard-won: 370520bc: Adding a false field changed live journal digests and made workers refuse old journals.
    #[test]
    fn a_session_opened_record_without_the_flag_still_verifies() {
        let event: RelayEvent = serde_json::from_str(RECORDED_BEFORE_THE_FLAG).unwrap();
        validate_relay_event_self(&event).expect("the stored digest must still match");
        let encoded = serde_json::to_string(&event.observation).unwrap();
        assert!(
            !encoded.contains("native_continuity_lost"),
            "false must not be written: {encoded}"
        );
    }

    /// Written by the build that emitted the flag as false, copied from a
    /// live journal. Its digest covers that encoding.
    const RECORDED_BY_THE_FLAGGING_BUILD: &str = r#"{"format":2,"ordinal":188,"digest":"83a8ded900c35360e8998e6b7710902475145370bdaa88ce1fa186cb5d108636","recorded_at_ms":1789436362441,"observation":{"type":"session_opened","data":{"native_session_id":"020bb831-ec40-49ac-bbcb-a702135deb5d","resumed":true,"native_continuity_lost":false}}}"#;

    // Hard-won: 131fa849: Three live journals contained digests over the intermediate false-field encoding.
    #[test]
    fn a_record_that_wrote_the_flag_as_false_still_verifies() {
        let event: RelayEvent = serde_json::from_str(RECORDED_BY_THE_FLAGGING_BUILD).unwrap();
        validate_relay_event_self(&event).expect("the legacy encoding must still verify");
        let mut tampered = event;
        tampered.recorded_at_ms += 1;
        assert!(validate_relay_event_self(&tampered).is_err());
    }

    /// The replaced session is written only when there is one, so every
    /// record written before the field existed keeps its digest.
    // Hard-won: 2f8ec62e: Never-prompted Claude and Codex sessions could not resume after the harness opened a fresh native session.
    #[test]
    fn a_replaced_unused_session_is_written_only_when_there_is_one() {
        let replacing = RelayObservation::SessionOpened {
            native_session_id: "fresh".into(),
            resumed: false,
            native_continuity_lost: false,
            replaced_unused_native_session_id: Some("never-prompted".into()),
        };
        let encoded = serde_json::to_string(&replacing).unwrap();
        assert!(encoded.contains("\"replaced_unused_native_session_id\":\"never-prompted\""));
        assert_eq!(
            serde_json::from_str::<RelayObservation>(&encoded).unwrap(),
            replacing
        );
        let event: RelayEvent = serde_json::from_str(RECORDED_BEFORE_THE_FLAG).unwrap();
        assert!(
            !serde_json::to_string(&event.observation)
                .unwrap()
                .contains("replaced_unused_native_session_id")
        );
    }
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "phase", rename_all = "snake_case")]
pub enum InPlaceReloadPhase {
    Committed,
    Started,
    FailedAfterCommit { message: String },
}
