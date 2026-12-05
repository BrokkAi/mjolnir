//! Pure decisions for durable relay dispatch.

use super::{
    ClaimedRelayCommand, NativeSessionUse, RelayCommand, RelayCommandOutcome, RelayDispatchState,
    RelayEvent, RelayObservation, RelaySnapshot,
};
use crate::event_outcome::OutcomeReason;
use std::borrow::Cow;

/// The retry's worker-owned barriers, evaluated at the same serialized cut.
pub enum RetryKind {
    Authentication {
        pending_checkpoint: bool,
    },
    Capacity {
        pending_close: bool,
        due_deadline_ms: i64,
    },
}

pub struct AutomaticSteerContext {
    pub enabled: bool,
    pub checkpoint_only: bool,
    pub held_claude_turn: bool,
    pub antigravity: bool,
    pub hook_turn_end: bool,
}

pub struct SteerValidation {
    pub command: RelayCommand,
    pub primary: Option<RelayCommand>,
    pub interrupt: Option<RelayCommand>,
}

/// Select the current active turn and queue head for the advertised action.
pub fn queued_turn_target(snapshot: &RelaySnapshot, steer: bool) -> Option<RelayCommand> {
    let active = snapshot.active_prompt.as_ref()?.command_id.clone();
    let queued = snapshot.queued_prompts.first()?.command_id.clone();
    Some(if steer {
        RelayCommand::Steer {
            active_prompt_id: active,
            queued_prompt_id: queued,
        }
    } else {
        RelayCommand::ApplyQueuedFor {
            active_prompt_id: active,
            queued_command_id: queued,
        }
    })
}

/// Whether an automatic retry may enter the queue at this instant.
fn may_retry_dispatch_now(
    snapshot: &RelaySnapshot,
    mut facts: crate::activity::ActivityFacts,
    kind: RetryKind,
    now_ms: i64,
) -> bool {
    if !super::SteeringOperation::allows_queued_command(snapshot.steering.as_ref(), None) {
        return false;
    }
    match kind {
        RetryKind::Authentication { pending_checkpoint } => {
            crate::activity::can_submit(&facts)
                && !crate::activity::driver_present_at(&facts, now_ms)
                && !pending_checkpoint
        }
        RetryKind::Capacity {
            pending_close,
            due_deadline_ms,
        } => {
            facts.capacity_retry_armed = false;
            snapshot
                .capacity_retry
                .as_ref()
                .is_some_and(|retry| !retry.submitted && retry.retry_at_ms == due_deadline_ms)
                && snapshot.assessment_questions.is_empty()
                && !snapshot.goal.budget_limited()
                && !snapshot
                    .goal
                    .snapshot
                    .as_ref()
                    .is_some_and(|g| g.status == "paused")
                && crate::activity::quiet_at(&facts, now_ms).is_yes()
                && !pending_close
        }
    }
}

/// An in-place move holds promotion of queued prompts and configuration.
pub fn queued_dispatch_held(snapshot: &RelaySnapshot) -> bool {
    snapshot.in_place_move_hold.is_some()
}

/// State for an individual serialized dispatch operation.
#[derive(Clone, Debug, PartialEq)]
pub struct DispatchMachine<'a> {
    committed: Option<Cow<'a, RelaySnapshot>>,
    pending: Option<PendingCommit>,
}

#[derive(Clone, Debug, PartialEq)]
enum PendingCommit {
    Claim(Vec<ClaimedRelayCommand>),
    Journal,
}

impl<'a> DispatchMachine<'a> {
    pub fn new(committed: RelaySnapshot) -> Self {
        Self {
            committed: Some(Cow::Owned(committed)),
            pending: None,
        }
    }
    fn snapshot(&self) -> &RelaySnapshot {
        self.committed.as_deref().expect("claim commit is pending")
    }

    /// The claim effect owns the staged image, so no snapshot borrow survives
    /// across the worker's commit. The detached machine only accepts its result.
    pub fn detach_claim(self) -> DispatchMachine<'static> {
        assert!(self.committed.is_none() && matches!(self.pending, Some(PendingCommit::Claim(_))));
        DispatchMachine {
            committed: None,
            pending: self.pending,
        }
    }

    pub fn borrowed(committed: &'a RelaySnapshot) -> Self {
        Self {
            committed: Some(Cow::Borrowed(committed)),
            pending: None,
        }
    }
}

pub enum DispatchEvent {
    Submit {
        command_id: String,
        command: RelayCommand,
    },
    ClaimReady(Vec<ClaimedRelayCommand>),
    RetryDue {
        facts: Box<crate::activity::ActivityFacts>,
        kind: RetryKind,
        now_ms: i64,
    },
    QueuedDispatchHold,
    SteeringQueueAllowed {
        command_id: Option<String>,
    },
    ValidateSteer(Box<SteerValidation>),
    ResolveSteer {
        steering_id: String,
    },
    AutomaticSteer(AutomaticSteerContext),
    AutomaticSteerCheckpoint(bool),
    AutomaticSteerClose(bool),
    SteeringTransition(super::SteeringEvent),
    FinalizeSteering,
    SelectClaims {
        maximum: usize,
        max_checkpoint_ordinal: Option<u64>,
        steering_uses_acp: bool,
    },
    Interrupt {
        command_id: String,
        reason: OutcomeReason,
        message: String,
    },
    ValidateCompletion {
        command_id: String,
    },
    Complete {
        command_id: String,
        outcome: RelayCommandOutcome,
    },
    Reject {
        command_id: String,
        reason: OutcomeReason,
        message: String,
    },
    RecoverCommand {
        command_id: String,
    },
    PreparedInterrupt(RelayEvent),
    Committed(bool),
    JournalCommitted(Option<Box<RelaySnapshot>>),
}

pub enum DispatchEffect {
    Reply(anyhow::Result<SubmitResult>),
    Interrupted(anyhow::Result<InterruptDecision>),
    CompletionValidation(anyhow::Result<()>),
    Outcome(anyhow::Result<RelayObservation>),
    Claimable(Vec<(u64, String)>),
    QueuedDispatchHeld(bool),
    SteeringQueueAllowed(bool),
    SteerValid(bool),
    SteerResolution(Result<(), &'static str>),
    AutomaticSteerAllowed(bool),
    AutomaticSteerNeedsCheckpoint,
    AutomaticSteerNeedsClose,
    SteeringState(Option<super::SteeringOperation>),
    FinalizeSteering(bool),
    RetryAllowed(bool),
    RecoveryCommands(Vec<String>),
    RecoveryCommand(RecoveryCommand),
    PersistJournal(RelayEvent),
    Persist(Box<RelaySnapshot>),
    SendToHarness(Vec<ClaimedRelayCommand>),
}

pub enum RecoveryCommand {
    RetryClose,
    Other,
}

/// Select in-flight work after relay-local and checkpoint recovery have finished.
pub fn recover<'a>(durable: Cow<'a, RelaySnapshot>) -> (DispatchMachine<'a>, Vec<DispatchEffect>) {
    let mut commands: Vec<_> = durable
        .dispatches
        .iter()
        .filter_map(|(id, dispatch)| {
            if dispatch.state != RelayDispatchState::InFlight {
                return None;
            }
            durable
                .handled_commands
                .get(id)
                .map(|handled| (handled.accepted_ordinal, id.clone()))
        })
        .collect();
    commands.sort();
    let commands = commands.into_iter().map(|(_, id)| id).collect();
    (
        DispatchMachine {
            committed: Some(durable),
            pending: None,
        },
        vec![DispatchEffect::RecoveryCommands(commands)],
    )
}

pub enum SubmitResult {
    New,
    Duplicate(u64),
    Conflict,
}

pub enum InterruptDecision {
    AlreadyTerminal(u64),
    Record(Box<RelayObservation>),
}

pub fn step(machine: &mut DispatchMachine<'_>, event: DispatchEvent) -> Vec<DispatchEffect> {
    debug_assert!(
        machine.pending.is_none()
            || matches!(
                event,
                DispatchEvent::Committed(_) | DispatchEvent::JournalCommitted(_)
            )
    );
    match event {
        DispatchEvent::RetryDue {
            facts,
            kind,
            now_ms,
        } => vec![DispatchEffect::RetryAllowed(may_retry_dispatch_now(
            machine.snapshot(),
            *facts,
            kind,
            now_ms,
        ))],
        DispatchEvent::Complete {
            command_id,
            outcome,
        } => {
            let dispatch = &machine.snapshot().dispatches[&command_id];
            let barrier_command_id = match &dispatch.command {
                RelayCommand::CompleteCheckpoint { barrier_command_id }
                | RelayCommand::ReleaseCheckpoint { barrier_command_id } => {
                    Some(barrier_command_id.clone())
                }
                _ => None,
            };
            vec![DispatchEffect::Outcome(Ok(
                RelayObservation::CommandCompleted {
                    barrier_command_id,
                    command: Some(dispatch.command.kind()),
                    command_id,
                    outcome,
                },
            ))]
        }
        DispatchEvent::Reject {
            command_id,
            reason,
            message,
        } => {
            let decision = machine
                .snapshot()
                .dispatches
                .get(&command_id)
                .ok_or_else(|| anyhow::anyhow!("unknown relay command {command_id}"))
                .map(|dispatch| RelayObservation::CommandRejected {
                    reason: Some(reason),
                    command_id,
                    command: dispatch.command.kind(),
                    message,
                });
            vec![DispatchEffect::Outcome(decision)]
        }
        DispatchEvent::QueuedDispatchHold => vec![DispatchEffect::QueuedDispatchHeld(
            queued_dispatch_held(machine.snapshot()),
        )],
        DispatchEvent::SteeringQueueAllowed { command_id } => {
            vec![DispatchEffect::SteeringQueueAllowed(
                super::SteeringOperation::allows_queued_command(
                    machine.snapshot().steering.as_ref(),
                    command_id.as_deref(),
                ),
            )]
        }
        DispatchEvent::ValidateSteer(validation) => {
            let SteerValidation {
                command,
                primary,
                interrupt,
            } = *validation;
            let current = match &command {
                RelayCommand::Steer { .. } => queued_turn_target(machine.snapshot(), true),
                RelayCommand::ApplyQueuedFor { .. } => {
                    queued_turn_target(machine.snapshot(), false)
                }
                _ => interrupt.clone(),
            };
            vec![DispatchEffect::SteerValid(
                current.as_ref() == Some(&command)
                    && (primary.as_ref() == Some(&command) || interrupt.as_ref() == Some(&command)),
            )]
        }
        DispatchEvent::ResolveSteer { steering_id } => {
            let snapshot = machine.snapshot();
            let result = match snapshot
                .steering
                .as_ref()
                .filter(|s| s.command_id == steering_id)
            {
                None => Err(super::public_refusal::STEERING_CHANGED),
                Some(steering)
                    if steering.uncertain_held_prompt().is_none()
                        || snapshot.active_prompt.is_some() =>
                {
                    Err(super::public_refusal::WAIT_ORIGINAL_TURN)
                }
                Some(_) => Ok(()),
            };
            vec![DispatchEffect::SteerResolution(result)]
        }
        DispatchEvent::AutomaticSteer(context) => {
            let snapshot = machine.snapshot();
            let allowed = context.enabled
                && !context.checkpoint_only
                && !context.held_claude_turn
                && !(context.antigravity && !snapshot.pending_elicitations.is_empty())
                && !context.hook_turn_end
                && snapshot.active_prompt.as_ref().is_some_and(|prompt| {
                    snapshot
                        .dispatches
                        .get(&prompt.command_id)
                        .is_some_and(|d| d.state == RelayDispatchState::InFlight)
                        && snapshot.cancelling_prompt_id.is_none()
                        && snapshot.checkpoint_barrier.is_none()
                        && !snapshot.steering.as_ref().is_some_and(|steering| {
                            steering.holds_queue()
                                || (steering.active_prompt_id == prompt.command_id
                                    && steering.status != super::SteeringStatus::Applied)
                        })
                });
            vec![if allowed {
                DispatchEffect::AutomaticSteerNeedsCheckpoint
            } else {
                DispatchEffect::AutomaticSteerAllowed(false)
            }]
        }
        DispatchEvent::AutomaticSteerCheckpoint(pending) => vec![if pending {
            DispatchEffect::AutomaticSteerAllowed(false)
        } else {
            DispatchEffect::AutomaticSteerNeedsClose
        }],
        DispatchEvent::AutomaticSteerClose(pending) => {
            vec![DispatchEffect::AutomaticSteerAllowed(!pending)]
        }
        DispatchEvent::SteeringTransition(transition) => {
            let mut steering = machine.snapshot().steering.clone();
            transition.apply(&mut steering);
            vec![DispatchEffect::SteeringState(steering)]
        }
        DispatchEvent::FinalizeSteering => {
            let snapshot = machine.snapshot();
            vec![DispatchEffect::FinalizeSteering(
                super::SteeringEvent::needs_finalization(
                    snapshot.steering.as_ref(),
                    snapshot
                        .queued_prompts
                        .iter()
                        .map(|q| q.command_id.as_str()),
                ),
            )]
        }
        DispatchEvent::ValidateCompletion { command_id } => {
            let decision = (|| {
                let dispatch = machine
                    .snapshot()
                    .dispatches
                    .get(&command_id)
                    .ok_or_else(|| anyhow::anyhow!("unknown relay command {command_id}"))?;
                anyhow::ensure!(
                    dispatch.state == RelayDispatchState::InFlight,
                    "relay command {command_id} is not in flight"
                );
                anyhow::ensure!(
                    !matches!(dispatch.command, RelayCommand::BeginCheckpoint { .. }),
                    "checkpoint barriers complete through record_checkpoint_ready"
                );
                Ok(())
            })();
            vec![DispatchEffect::CompletionValidation(decision)]
        }
        DispatchEvent::PreparedInterrupt(event) => {
            machine.pending = Some(PendingCommit::Journal);
            vec![DispatchEffect::PersistJournal(event)]
        }
        DispatchEvent::JournalCommitted(durable) => {
            assert!(matches!(
                machine.pending.take(),
                Some(PendingCommit::Journal)
            ));
            if let Some(durable) = durable {
                machine.committed = Some(Cow::Owned(*durable));
            }
            Vec::new()
        }
        DispatchEvent::RecoverCommand { command_id } => {
            let disposition = match machine.snapshot().dispatches[&command_id].command {
                RelayCommand::Close { .. } => RecoveryCommand::RetryClose,
                _ => RecoveryCommand::Other,
            };
            vec![DispatchEffect::RecoveryCommand(disposition)]
        }
        DispatchEvent::SelectClaims {
            maximum,
            max_checkpoint_ordinal,
            steering_uses_acp,
        } => {
            let snapshot = machine.snapshot();
            let barrier = snapshot.checkpoint_barrier.as_deref();
            let mut claimable: Vec<_> = snapshot
                .dispatches
                .iter()
                .filter_map(|(id, dispatch)| {
                    if dispatch.state != RelayDispatchState::Pending
                        || (!steering_uses_acp
                            && matches!(dispatch.command, RelayCommand::Steer { .. }))
                    {
                        return None;
                    }
                    let handled = snapshot.handled_commands.get(id)?;
                    match barrier {
                        Some(barrier_id) if id != barrier_id => None,
                        Some(_)
                            if !max_checkpoint_ordinal
                                .is_some_and(|limit| handled.accepted_ordinal <= limit) =>
                        {
                            None
                        }
                        _ => Some((handled.accepted_ordinal, id.clone())),
                    }
                })
                .collect();
            claimable.sort_by_key(|(ordinal, _)| *ordinal);
            claimable.truncate(maximum);
            vec![DispatchEffect::Claimable(claimable)]
        }
        DispatchEvent::Interrupt {
            command_id,
            reason,
            message,
        } => {
            let snapshot = machine.snapshot();
            let decision = (|| {
                if reason == OutcomeReason::WorkerRestarted
                    && let Some(terminal) = snapshot
                        .handled_commands
                        .get(&command_id)
                        .and_then(|handled| handled.terminal_ordinal)
                {
                    return Ok(InterruptDecision::AlreadyTerminal(terminal));
                }
                let dispatch = snapshot
                    .dispatches
                    .get(&command_id)
                    .ok_or_else(|| anyhow::anyhow!("unknown relay command {command_id}"))?;
                let command = dispatch.command.kind();
                let continuation_id = (reason == OutcomeReason::WorkerRestarted
                    && command == super::RelayCommandKind::Prompt
                    && dispatch.state == RelayDispatchState::InFlight
                    && snapshot.cancelling_prompt_id.as_deref() != Some(&command_id))
                .then(|| snapshot.restart_continuation_id(&command_id));
                Ok(InterruptDecision::Record(Box::new(
                    RelayObservation::CommandInterrupted {
                        continuation_id,
                        reason: Some(reason),
                        command_id,
                        command,
                        message,
                    },
                )))
            })();
            vec![DispatchEffect::Interrupted(decision)]
        }
        DispatchEvent::Submit {
            command_id,
            command,
        } => {
            let result = (|| {
                let Some(handled) = machine.snapshot().handled_commands.get(&command_id) else {
                    return Ok(SubmitResult::New);
                };
                let live = machine
                    .snapshot()
                    .dispatches
                    .get(&command_id)
                    .map(|d| &d.command);
                if handled.matches_command(live, &command)? {
                    Ok(SubmitResult::Duplicate(handled.accepted_ordinal))
                } else {
                    Ok(SubmitResult::Conflict)
                }
            })();
            vec![DispatchEffect::Reply(result)]
        }
        DispatchEvent::ClaimReady(claims) => {
            if claims.is_empty() {
                return Vec::new();
            }
            let mut next = machine
                .committed
                .take()
                .expect("claim requires a snapshot")
                .into_owned();
            let mut native_prompt = false;
            for claim in &claims {
                let dispatch = next
                    .dispatches
                    .get_mut(&claim.command_id)
                    .expect("claimable command disappeared");
                debug_assert_eq!(dispatch.state, RelayDispatchState::Pending);
                dispatch.state = RelayDispatchState::InFlight;
                native_prompt |= dispatch.command.prompt_blocks().is_some();
            }
            if native_prompt
                && next
                    .native_use_evidence
                    .as_ref()
                    .is_some_and(|evidence| evidence.usage == NativeSessionUse::Unused)
            {
                next.native_session_used = true;
                next.record_native_use(NativeSessionUse::Unknown);
            }
            machine.pending = Some(PendingCommit::Claim(claims));
            vec![DispatchEffect::Persist(Box::new(next))]
        }
        DispatchEvent::Committed(success) => {
            let Some(PendingCommit::Claim(claims)) = machine.pending.take() else {
                panic!("claim commit result without pending claim");
            };
            if success {
                vec![DispatchEffect::SendToHarness(claims)]
            } else {
                Vec::new()
            }
        }
    }
}

#[cfg(test)]
mod model;
#[cfg(test)]
mod steering_model;
