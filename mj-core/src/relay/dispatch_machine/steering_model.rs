//! Steering and retry interleavings for one active prompt and one queued prompt.
//! The environment supplies an approved retry intent after the active outcome;
//! production `step` owns steer validation, hold resolution and retry gating.
//! It models a crash at any point, both durability outcomes and rollback of
//! the steer's interruption write, and a Move hold while uncertain. Failed
//! interruption writes occur after the active turn ends; steer admission and
//! claim commits succeed. Recovery interrupts all in-flight commands and runs
//! restart continuations to completion atomically. It does not compose these
//! with R1's lost replies, Close, or continuation faults, which the R1 model
//! checks separately. A combined model with multiple pending sends and outcomes
//! (an active prompt and an in-flight steer) remains a follow-up.
use super::model::{add, apply, image, prompt};
use super::*;
use crate::relay::{CapacityRetry, InPlaceMoveHold, SteeringEvent};
use agent_client_protocol::v1::schema::ContentBlock;
use stateright::{Checker, Model, Property};
use std::hash::{Hash, Hasher};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Retry {
    Authentication,
    Capacity,
}
#[derive(Clone, Debug)]
struct State {
    snapshot: RelaySnapshot,
    retry: Retry,
    admitted: bool,
    steer_claimed: bool,
    pending_write: Option<RelaySnapshot>,
    pending_event: Option<RelayEvent>,
    failure_left: bool,
    hold_left: bool,
    failed_write_recovered: bool,
    failed_write_kind: Option<&'static str>,
    uncertain_recovered: bool,
    hold_seen: bool,
    hold_cleared_uncertain: bool,
    retry_checked_after_recovery: bool,
    delivered: Option<bool>,
    active_done: bool,
    retry_tried: bool,
    retry_after_resolution: bool,
    blocked_retry: bool,
    retry_under_hold: bool,
    prompt_started_under_hold: bool,
    prompt_done: bool,
    crashed_promoted: bool,
    old_harness_completed: bool,
    resolved: bool,
    resent: bool,
    reply_valid: bool,
    crash_left: bool,
    receipts: Vec<String>,
    rendered: Vec<(String, Vec<ContentBlock>)>,
}
impl State {
    fn key(&self) -> String {
        serde_json::json!([
            image(&self.snapshot),
            format!("{:?}", self.retry),
            self.admitted,
            self.steer_claimed,
            self.pending_write.as_ref().map(image),
            self.pending_event
                .as_ref()
                .map(|event| format!("{:?}", event.observation)),
            self.failure_left,
            self.hold_left,
            self.failed_write_recovered,
            self.failed_write_kind,
            self.uncertain_recovered,
            self.hold_seen,
            self.hold_cleared_uncertain,
            self.retry_checked_after_recovery,
            self.delivered,
            self.active_done,
            self.retry_tried,
            self.retry_after_resolution,
            self.blocked_retry,
            self.retry_under_hold,
            self.prompt_started_under_hold,
            self.prompt_done,
            self.crashed_promoted,
            self.old_harness_completed,
            self.resolved,
            self.resent,
            self.reply_valid,
            self.crash_left,
            self.receipts,
            self.rendered
        ])
        .to_string()
    }
}
impl PartialEq for State {
    fn eq(&self, other: &Self) -> bool {
        self.key() == other.key()
    }
}
impl Eq for State {}
impl Hash for State {
    fn hash<H: Hasher>(&self, state: &mut H) {
        self.key().hash(state);
    }
}

#[derive(Clone, Debug, PartialEq)]
enum Action {
    AdmitSteer,
    ClaimSteer,
    Unknown(bool),
    CommitSteer,
    RolledBack,
    UnknownWritten,
    UnknownUnwritten,
    FinishActive,
    TryRetry,
    Resolve,
    Promote,
    FinishPrompt,
    FinishContinuation,
    Resend,
    Crash,
    SetHold,
    ClearHold,
}
#[derive(Clone)]
struct SteeringModel {
    old_gate: Option<Retry>,
    native_mutant: bool,
}

fn steer() -> RelayCommand {
    RelayCommand::Steer {
        active_prompt_id: "active".into(),
        queued_prompt_id: "prompt".into(),
    }
}
fn machine(snapshot: &RelaySnapshot) -> DispatchMachine<'_> {
    DispatchMachine::borrowed(snapshot)
}
fn steering_held(snapshot: &RelaySnapshot) -> bool {
    snapshot
        .steering
        .as_ref()
        .is_some_and(|s| s.uncertain_held_prompt().is_some())
}
fn may_promote(snapshot: &RelaySnapshot, command_id: &str) -> bool {
    matches!(
        step(&mut machine(snapshot), DispatchEvent::QueuedDispatchHold).pop(),
        Some(DispatchEffect::QueuedDispatchHeld(false))
    ) && matches!(
        step(
            &mut machine(snapshot),
            DispatchEvent::SteeringQueueAllowed {
                command_id: Some(command_id.into())
            }
        )
        .pop(),
        Some(DispatchEffect::SteeringQueueAllowed(true))
    )
}
fn facts(snapshot: &RelaySnapshot) -> crate::activity::ActivityFacts {
    crate::activity::ActivityFacts {
        execution: snapshot.execution,
        prompt_started_at_ms: snapshot.active_prompt.as_ref().map(|p| p.started_at_ms),
        queued_commands: crate::relay::SteeringOperation::queued_work_count(
            snapshot.steering.as_ref(),
            snapshot
                .queued_prompts
                .iter()
                .map(|q| q.command_id.as_str()),
        ),
        capacity_retry_armed: snapshot
            .capacity_retry
            .as_ref()
            .is_some_and(|r| !r.submitted),
        ..Default::default()
    }
}
fn retry_allowed(snapshot: &RelaySnapshot, retry: Retry, old_gate: Option<Retry>) -> bool {
    let facts = facts(snapshot);
    // The historical bug asks the same production step with the hold omitted
    // while retaining the old queued-work count computed from the held image.
    let mut projected = snapshot.clone();
    if old_gate == Some(retry) {
        projected.steering = None;
    }
    let kind = match retry {
        Retry::Authentication => RetryKind::Authentication {
            pending_checkpoint: false,
        },
        Retry::Capacity => RetryKind::Capacity {
            pending_close: false,
            due_deadline_ms: 60_000,
        },
    };
    matches!(
        step(
            &mut machine(&projected),
            DispatchEvent::RetryDue {
                facts: Box::new(facts),
                kind,
                now_ms: 60_000
            }
        )
        .pop(),
        Some(DispatchEffect::RetryAllowed(true))
    )
}
fn complete(snapshot: &mut RelaySnapshot, id: &str) {
    let outcome = RelayCommandOutcome::Prompt {
        stop_reason: "end_turn".into(),
        diagnostic: None,
        usage: None,
        work_facts: None,
    };
    let Some(DispatchEffect::Outcome(Ok(observation))) = step(
        &mut machine(snapshot),
        DispatchEvent::Complete {
            command_id: id.into(),
            outcome,
        },
    )
    .pop() else {
        panic!("completion decision")
    };
    apply(snapshot, &observation);
}

fn recover_all(snapshot: &mut RelaySnapshot) {
    let (_, mut effects) = recover(Cow::Owned(snapshot.clone()));
    let Some(DispatchEffect::RecoveryCommands(ids)) = effects.pop() else {
        panic!("recovery commands")
    };
    for id in ids {
        let mut m = machine(snapshot);
        assert!(matches!(
            step(
                &mut m,
                DispatchEvent::RecoverCommand {
                    command_id: id.clone()
                }
            )
            .pop(),
            Some(DispatchEffect::RecoveryCommand(RecoveryCommand::Other))
        ));
        let Some(DispatchEffect::Interrupted(Ok(InterruptDecision::Record(observation)))) = step(
            &mut m,
            DispatchEvent::Interrupt {
                command_id: id.clone(),
                reason: OutcomeReason::WorkerRestarted,
                message: "worker restarted".into(),
            },
        )
        .pop() else {
            panic!("restart interruption")
        };
        let event = RelayEvent {
            format: super::super::RELAY_EVENT_FORMAT_V2,
            ordinal: snapshot.latest_ordinal + 1,
            previous_digest: String::new(),
            digest: "digest".into(),
            recorded_at_ms: 0,
            command_id: Some(id),
            observation: *observation,
        };
        assert!(matches!(
            step(&mut m, DispatchEvent::PreparedInterrupt(event.clone())).pop(),
            Some(DispatchEffect::PersistJournal(_))
        ));
        let mut next = snapshot.clone();
        apply(&mut next, &event.observation);
        step(
            &mut m,
            DispatchEvent::JournalCommitted(Some(Box::new(next.clone()))),
        );
        *snapshot = next;
    }
}
fn claim_and_receive(s: &mut State, id: &str, native_mutant: bool) {
    let command = s.snapshot.dispatches[id].command.clone();
    let claim = ClaimedRelayCommand {
        command_id: id.into(),
        accepted_ordinal: s.snapshot.handled_commands[id].accepted_ordinal,
        command: command.clone(),
        hidden_prompt_context: None,
        quota_interrupted_input: vec![],
        steering_prompt: None,
    };
    let mut m = machine(&s.snapshot);
    let Some(DispatchEffect::Persist(next)) =
        step(&mut m, DispatchEvent::ClaimReady(vec![claim])).pop()
    else {
        panic!("prompt claim")
    };
    let mut next = *next;
    if native_mutant {
        next.native_session_used = false;
        next.record_native_use(NativeSessionUse::Unused);
    }
    let mut pending = m.detach_claim();
    let Some(DispatchEffect::SendToHarness(claims)) =
        step(&mut pending, DispatchEvent::Committed(true)).pop()
    else {
        panic!("claim commit")
    };
    s.snapshot = next;
    for claim in claims {
        s.receipts.push(claim.command_id.clone());
        if id != "prompt" {
            s.rendered.push((
                id.into(),
                command.prompt_blocks_for_command(id).unwrap().into_owned(),
            ));
        }
    }
}

impl Model for SteeringModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        [Retry::Authentication, Retry::Capacity]
            .into_iter()
            .map(|retry| {
                let mut snapshot = RelaySnapshot::new("steering-model".into());
                snapshot.native_session_id = Some("native".into());
                snapshot.record_native_use(NativeSessionUse::Unused);
                add(&mut snapshot, "active", prompt(), 1);
                add(&mut snapshot, "prompt", prompt(), 2);
                snapshot.latest_ordinal = 2;
                apply(
                    &mut snapshot,
                    &RelayObservation::CommandStarted {
                        command_id: "active".into(),
                        started_at_ms: 0,
                    },
                );
                let mut m = machine(&snapshot);
                let claim = ClaimedRelayCommand {
                    command_id: "active".into(),
                    accepted_ordinal: 1,
                    command: prompt(),
                    hidden_prompt_context: None,
                    quota_interrupted_input: vec![],
                    steering_prompt: None,
                };
                let Some(DispatchEffect::Persist(next)) =
                    step(&mut m, DispatchEvent::ClaimReady(vec![claim])).pop()
                else {
                    panic!("active prompt claim")
                };
                let mut pending = m.detach_claim();
                assert!(matches!(
                    step(&mut pending, DispatchEvent::Committed(true)).pop(),
                    Some(DispatchEffect::SendToHarness(_))
                ));
                snapshot = *next;
                if self.native_mutant {
                    snapshot.native_session_used = false;
                    snapshot.record_native_use(NativeSessionUse::Unused);
                }
                State {
                    snapshot,
                    retry,
                    admitted: false,
                    steer_claimed: false,
                    pending_write: None,
                    pending_event: None,
                    failure_left: true,
                    hold_left: true,
                    failed_write_recovered: false,
                    failed_write_kind: None,
                    uncertain_recovered: false,
                    hold_seen: false,
                    hold_cleared_uncertain: false,
                    retry_checked_after_recovery: false,
                    delivered: None,
                    active_done: false,
                    retry_tried: false,
                    retry_after_resolution: false,
                    blocked_retry: false,
                    retry_under_hold: false,
                    prompt_started_under_hold: false,
                    prompt_done: false,
                    crashed_promoted: false,
                    old_harness_completed: false,
                    resolved: false,
                    resent: false,
                    reply_valid: true,
                    crash_left: true,
                    receipts: vec!["active".into()],
                    rendered: vec![(
                        "active".into(),
                        prompt()
                            .prompt_blocks_for_command("active")
                            .unwrap()
                            .into_owned(),
                    )],
                }
            })
            .collect()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.pending_write.is_some() {
            out.push(Action::CommitSteer);
            if s.crash_left {
                out.push(Action::Crash);
            }
            if s.failure_left && s.active_done {
                out.extend([
                    Action::RolledBack,
                    Action::UnknownWritten,
                    Action::UnknownUnwritten,
                ]);
            }
            return;
        }
        if !s.admitted
            && s.snapshot
                .active_prompt
                .as_ref()
                .is_some_and(|p| p.command_id == "active")
        {
            out.push(Action::AdmitSteer);
        }
        if s.admitted
            && !s.steer_claimed
            && s.snapshot
                .dispatches
                .get("steer")
                .is_some_and(|d| d.state == RelayDispatchState::Queued)
        {
            out.push(Action::ClaimSteer);
        }
        if s.steer_claimed
            && s.snapshot
                .dispatches
                .get("steer")
                .is_some_and(|d| d.state == RelayDispatchState::InFlight)
        {
            out.extend([Action::Unknown(false), Action::Unknown(true)]);
        }
        if s.steer_claimed
            && !s.active_done
            && s.snapshot
                .dispatches
                .get("active")
                .is_some_and(|d| d.state == RelayDispatchState::InFlight)
        {
            out.push(Action::FinishActive);
        }
        if s.active_done && !s.retry_tried {
            out.push(Action::TryRetry);
        }
        if s.active_done && steering_held(&s.snapshot) && !s.resolved {
            out.push(Action::Resolve);
        }
        if s.active_done
            && !s.prompt_done
            && s.snapshot.active_prompt.is_none()
            && may_promote(&s.snapshot, "prompt")
            && s.snapshot
                .queued_prompts
                .first()
                .is_some_and(|q| q.command_id == "prompt")
        {
            out.push(Action::Promote);
        }
        if s.snapshot
            .active_prompt
            .as_ref()
            .is_some_and(|p| p.command_id == "prompt")
            && !s.prompt_done
        {
            out.push(Action::FinishPrompt);
        }
        if s.snapshot.active_prompt.is_none()
            && s.snapshot.queued_prompts.first().is_some_and(|q| {
                crate::continuation::is_restart_continuation(&q.command_id)
                    && may_promote(&s.snapshot, &q.command_id)
            })
        {
            out.push(Action::FinishContinuation);
        }
        // R1 explores lost replies at all stages; this scenario checks the
        // same-ID retry after settlement and a crash to avoid redundant paths.
        if !s.resent && s.prompt_done && !s.crash_left {
            out.push(Action::Resend);
        }
        if s.crash_left {
            out.push(Action::Crash);
        }
        if steering_held(&s.snapshot) && s.hold_left && s.snapshot.in_place_move_hold.is_none() {
            out.push(Action::SetHold);
        }
        if s.snapshot.in_place_move_hold.is_some() {
            out.push(Action::ClearHold);
        }
    }
    fn next_state(&self, old: &State, action: Action) -> Option<State> {
        let mut s = old.clone();
        match action {
            Action::AdmitSteer => {
                let command =
                    queued_turn_target(&s.snapshot, true).expect("active turn and queue head");
                let automatic = step(
                    &mut machine(&s.snapshot),
                    DispatchEvent::AutomaticSteer(AutomaticSteerContext {
                        enabled: true,
                        checkpoint_only: false,
                        held_claude_turn: false,
                        antigravity: false,
                        hook_turn_end: false,
                    }),
                )
                .pop();
                assert!(matches!(
                    automatic,
                    Some(DispatchEffect::AutomaticSteerNeedsCheckpoint)
                ));
                assert!(matches!(
                    step(
                        &mut machine(&s.snapshot),
                        DispatchEvent::AutomaticSteerCheckpoint(false)
                    )
                    .pop(),
                    Some(DispatchEffect::AutomaticSteerNeedsClose)
                ));
                assert!(matches!(
                    step(
                        &mut machine(&s.snapshot),
                        DispatchEvent::AutomaticSteerClose(false)
                    )
                    .pop(),
                    Some(DispatchEffect::AutomaticSteerAllowed(true))
                ));
                let effect = step(
                    &mut machine(&s.snapshot),
                    DispatchEvent::ValidateSteer(Box::new(SteerValidation {
                        command: command.clone(),
                        primary: queued_turn_target(&s.snapshot, true),
                        interrupt: None,
                    })),
                )
                .pop();
                assert!(matches!(effect, Some(DispatchEffect::SteerValid(true))));
                let stale_target = RelayCommand::Steer {
                    active_prompt_id: "other".into(),
                    queued_prompt_id: "prompt".into(),
                };
                assert!(matches!(
                    step(
                        &mut machine(&s.snapshot),
                        DispatchEvent::ValidateSteer(Box::new(SteerValidation {
                            command: stale_target,
                            primary: queued_turn_target(&s.snapshot, true),
                            interrupt: None,
                        }))
                    )
                    .pop(),
                    Some(DispatchEffect::SteerValid(false))
                ));
                apply(
                    &mut s.snapshot,
                    &RelayObservation::CommandQueued {
                        command_id: "steer".into(),
                        command,
                        created_at_ms: 0,
                        insert_at_front: false,
                    },
                );
                s.admitted = true;
            }
            Action::ClaimSteer => {
                apply(
                    &mut s.snapshot,
                    &RelayObservation::CommandStarted {
                        command_id: "steer".into(),
                        started_at_ms: 0,
                    },
                );
                let mut m = machine(&s.snapshot);
                let claim = ClaimedRelayCommand {
                    command_id: "steer".into(),
                    accepted_ordinal: s.snapshot.handled_commands["steer"].accepted_ordinal,
                    command: steer(),
                    hidden_prompt_context: None,
                    quota_interrupted_input: vec![],
                    steering_prompt: None,
                };
                let Some(DispatchEffect::Persist(next)) =
                    step(&mut m, DispatchEvent::ClaimReady(vec![claim])).pop()
                else {
                    panic!("steer claim")
                };
                let mut pending = m.detach_claim();
                assert!(matches!(
                    step(&mut pending, DispatchEvent::Committed(true)).pop(),
                    Some(DispatchEffect::SendToHarness(_))
                ));
                s.snapshot = *next;
                s.steer_claimed = true;
            }
            Action::Unknown(delivered) => {
                if delivered {
                    s.receipts.push("steer".into());
                }
                let Some(DispatchEffect::Interrupted(Ok(InterruptDecision::Record(observation)))) =
                    step(
                        &mut machine(&s.snapshot),
                        DispatchEvent::Interrupt {
                            command_id: "steer".into(),
                            reason: OutcomeReason::RuntimeFailure,
                            message: "unknown delivery".into(),
                        },
                    )
                    .pop()
                else {
                    panic!("steer interruption")
                };
                let event = RelayEvent {
                    format: super::super::RELAY_EVENT_FORMAT_V2,
                    ordinal: s.snapshot.latest_ordinal + 1,
                    previous_digest: String::new(),
                    digest: "digest".into(),
                    recorded_at_ms: 0,
                    command_id: Some("steer".into()),
                    observation: *observation,
                };
                let Some(DispatchEffect::PersistJournal(event)) = step(
                    &mut machine(&s.snapshot),
                    DispatchEvent::PreparedInterrupt(event),
                )
                .pop() else {
                    panic!("steer interruption persistence")
                };
                let mut next = s.snapshot.clone();
                apply(&mut next, &event.observation);
                s.pending_event = Some(event);
                s.pending_write = Some(next);
                s.delivered = Some(delivered);
            }
            Action::CommitSteer => {
                let next = s.pending_write.take().unwrap();
                let event = s.pending_event.take().unwrap();
                let mut m = DispatchMachine::new(s.snapshot.clone());
                step(&mut m, DispatchEvent::PreparedInterrupt(event));
                step(
                    &mut m,
                    DispatchEvent::JournalCommitted(Some(Box::new(next))),
                );
                s.snapshot = m.snapshot().clone();
            }
            Action::RolledBack | Action::UnknownWritten | Action::UnknownUnwritten => {
                let next = s.pending_write.take().unwrap();
                let event = s.pending_event.take().unwrap();
                let mut m = DispatchMachine::new(s.snapshot.clone());
                step(&mut m, DispatchEvent::PreparedInterrupt(event));
                step(&mut m, DispatchEvent::JournalCommitted(None));
                s.failure_left = false;
                s.failed_write_kind = Some(match action {
                    Action::RolledBack => "rolled_back",
                    Action::UnknownWritten => "unknown_written",
                    Action::UnknownUnwritten => "unknown_unwritten",
                    _ => unreachable!(),
                });
                if matches!(action, Action::UnknownWritten) {
                    s.snapshot = next;
                }
                recover_all(&mut s.snapshot);
                s.failed_write_recovered = true;
            }
            Action::FinishActive => {
                complete(&mut s.snapshot, "active");
                if s.retry == Retry::Capacity {
                    s.snapshot.capacity_retry = Some(CapacityRetry::new(1, 1, 0));
                }
                s.active_done = true;
            }
            Action::TryRetry => {
                let allowed = retry_allowed(&s.snapshot, s.retry, self.old_gate);
                s.retry_under_hold |= allowed && steering_held(&s.snapshot);
                s.blocked_retry |= !allowed && steering_held(&s.snapshot);
                s.retry_checked_after_recovery |= !allowed
                    && steering_held(&s.snapshot)
                    && (s.uncertain_recovered || s.failed_write_recovered);
                s.retry_after_resolution |= allowed && s.resolved;
                s.retry_tried = true;
            }
            Action::Resolve => {
                let Some(DispatchEffect::SteerResolution(Ok(()))) = step(
                    &mut machine(&s.snapshot),
                    DispatchEvent::ResolveSteer {
                        steering_id: "steer".into(),
                    },
                )
                .pop() else {
                    panic!("resolve")
                };
                let Some(DispatchEffect::SteeringState(steering)) = step(
                    &mut machine(&s.snapshot),
                    DispatchEvent::SteeringTransition(SteeringEvent::ResolveCompleted),
                )
                .pop() else {
                    panic!("transition")
                };
                s.snapshot.steering = steering;
                s.resolved = true;
            }
            Action::Promote => {
                s.prompt_started_under_hold |=
                    steering_held(&s.snapshot) || s.snapshot.in_place_move_hold.is_some();
                s.rendered.push((
                    "prompt".into(),
                    s.snapshot.dispatches["prompt"]
                        .command
                        .prompt_blocks_for_command("prompt")
                        .unwrap()
                        .into_owned(),
                ));
                apply(
                    &mut s.snapshot,
                    &RelayObservation::CommandStarted {
                        command_id: "prompt".into(),
                        started_at_ms: 0,
                    },
                );
                claim_and_receive(&mut s, "prompt", self.native_mutant);
            }
            Action::FinishPrompt => {
                s.old_harness_completed |= s.crashed_promoted;
                complete(&mut s.snapshot, "prompt");
                s.prompt_done = true;
            }
            Action::FinishContinuation => {
                let id = s.snapshot.queued_prompts[0].command_id.clone();
                apply(
                    &mut s.snapshot,
                    &RelayObservation::CommandStarted {
                        command_id: id.clone(),
                        started_at_ms: 0,
                    },
                );
                claim_and_receive(&mut s, &id, self.native_mutant);
                complete(&mut s.snapshot, &id);
            }
            Action::Resend => {
                let expected = s.snapshot.handled_commands["prompt"].accepted_ordinal;
                let effect = step(
                    &mut machine(&s.snapshot),
                    DispatchEvent::Submit {
                        command_id: "prompt".into(),
                        command: prompt(),
                    },
                )
                .pop();
                s.reply_valid &= matches!(effect, Some(DispatchEffect::Reply(Ok(SubmitResult::Duplicate(n)))) if n == expected);
                let conflict = step(
                    &mut machine(&s.snapshot),
                    DispatchEvent::Submit {
                        command_id: "prompt".into(),
                        command: RelayCommand::Cancel,
                    },
                )
                .pop();
                s.reply_valid &= matches!(
                    conflict,
                    Some(DispatchEffect::Reply(Ok(SubmitResult::Conflict)))
                );
                s.resent = true;
            }
            Action::Crash => {
                s.pending_write = None;
                s.pending_event = None;
                s.crashed_promoted |= s
                    .snapshot
                    .active_prompt
                    .as_ref()
                    .is_some_and(|p| p.command_id == "prompt");
                recover_all(&mut s.snapshot);
                s.active_done |= s
                    .snapshot
                    .handled_commands
                    .get("active")
                    .is_some_and(|h| h.terminal_ordinal.is_some());
                s.prompt_done |= s
                    .snapshot
                    .handled_commands
                    .get("prompt")
                    .is_some_and(|h| h.terminal_ordinal.is_some());
                s.crash_left = false;
                s.uncertain_recovered = steering_held(&s.snapshot);
            }
            Action::SetHold => {
                s.hold_left = false;
                s.hold_seen = true;
                s.snapshot.in_place_move_hold = Some(InPlaceMoveHold {
                    reload_phase: None,
                    operation_id: "move".into(),
                    captured_pending_command_ids: vec![],
                    harness_restarted: false,
                });
            }
            Action::ClearHold => {
                s.hold_cleared_uncertain |= steering_held(&s.snapshot);
                s.snapshot.in_place_move_hold = None;
            }
        }
        Some(s)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::<Self>::always("held_prompt_not_sent_before_resolution", |_, s| {
                !s.prompt_started_under_hold
                    && (!steering_held(&s.snapshot) || !may_promote(&s.snapshot, "prompt"))
            }),
            Property::<Self>::always("no_claim_under_hold", |_, s| !s.prompt_started_under_hold),
            Property::<Self>::always("retry_respects_hold", |_, s| !s.retry_under_hold),
            Property::<Self>::always("same_id_same_result", |_, s| s.reply_valid),
            Property::<Self>::always("original_input_rendered_once", |_, s| {
                ["active", "prompt"].into_iter().all(|id| {
                    s.rendered
                        .iter()
                        .filter(|(receipt, blocks)| receipt == id && !blocks.is_empty())
                        .count()
                        <= 1
                })
            }),
            Property::<Self>::always("terminal_commands_settled", |model, s| {
                !crate::model_check::is_terminal(model, s)
                    || s.snapshot
                        .handled_commands
                        .values()
                        .all(|h| h.terminal_ordinal.is_some())
            }),
            Property::<Self>::always("never_sent_twice", |_, s| {
                let mut ids = s.receipts.clone();
                ids.sort();
                ids.dedup();
                ids.len() == s.receipts.len()
            }),
            // R1 checks every send; this scenario checks the same invariant
            // once steering has reached its claim, including promoted sends.
            Property::<Self>::always("send_implies_native_use_recorded", |_, s| {
                !s.steer_claimed
                    || s.snapshot
                        .native_use_evidence
                        .as_ref()
                        .is_some_and(|e| e.usage != NativeSessionUse::Unused)
            }),
            Property::<Self>::always("crashed_prompt_not_completed_by_old_harness", |_, s| {
                !s.old_harness_completed
            }),
            Property::<Self>::sometimes("crashed_promoted_prompt", |_, s| {
                s.crashed_promoted && s.prompt_done
            }),
            Property::<Self>::sometimes("unknown_received", |_, s| s.delivered == Some(true)),
            Property::<Self>::sometimes("unknown_not_received", |_, s| s.delivered == Some(false)),
            Property::<Self>::sometimes("hold_blocks_retry", |_, s| s.blocked_retry),
            Property::<Self>::sometimes("capacity_hold_blocks_retry", |_, s| {
                s.retry == Retry::Capacity && s.blocked_retry
            }),
            Property::<Self>::sometimes("authentication_hold_blocks_retry", |_, s| {
                s.retry == Retry::Authentication && s.blocked_retry
            }),
            Property::<Self>::sometimes("retry_after_resolution", |_, s| s.retry_after_resolution),
            Property::<Self>::sometimes("resolved_prompt_finishes", |_, s| {
                s.resolved && s.prompt_done
            }),
            Property::<Self>::sometimes("uncertain_recovered", |_, s| s.uncertain_recovered),
            Property::<Self>::sometimes("steer_write_failure_recovered", |_, s| {
                s.failed_write_recovered
            }),
            Property::<Self>::sometimes("rolled_back_recovered", |_, s| {
                s.failed_write_kind == Some("rolled_back")
            }),
            Property::<Self>::sometimes("unknown_written_recovered", |_, s| {
                s.failed_write_kind == Some("unknown_written")
            }),
            Property::<Self>::sometimes("unknown_unwritten_recovered", |_, s| {
                s.failed_write_kind == Some("unknown_unwritten")
            }),
            Property::<Self>::sometimes("move_hold_during_uncertain_steer", |_, s| s.hold_seen),
            Property::<Self>::sometimes("move_hold_cleared_while_uncertain", |_, s| {
                s.hold_cleared_uncertain
            }),
            Property::<Self>::sometimes("retry_blocked_after_recovery", |_, s| {
                s.retry_checked_after_recovery
            }),
        ]
    }
}

#[test]
fn steering_and_both_retries_respect_uncertain_hold() {
    let model = SteeringModel {
        old_gate: None,
        native_mutant: false,
    };
    crate::model_check::assert_acyclic(&model);
    model.checker().spawn_bfs().join().assert_properties();
}

#[test]
fn native_use_omission_mutant_is_caught_during_steering() {
    let checker = SteeringModel {
        old_gate: None,
        native_mutant: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    println!(
        "steering native-use omission: {:?}",
        checker
            .assert_any_discovery("send_implies_native_use_recorded")
            .into_actions()
    );
}

#[test]
fn old_retry_queue_count_mutants_are_caught() {
    for retry in [Retry::Authentication, Retry::Capacity] {
        let model = SteeringModel {
            old_gate: Some(retry),
            native_mutant: false,
        };
        let checker = model.checker().spawn_bfs().join();
        println!(
            "old {retry:?} retry gate: {:?}",
            checker
                .assert_any_discovery("retry_respects_hold")
                .into_actions()
        );
    }
}

// Target selection is checked separately with independently changing active
// and queued IDs. The surrounding lifecycle is abstracted; selection and
// admission themselves call the production machine.
#[derive(Clone, Debug)]
struct TargetState {
    snapshot: RelaySnapshot,
    advertised: Option<RelayCommand>,
    original: RelayCommand,
    active_changed: bool,
    queue_changed: bool,
    advertised_once: bool,
    refreshed: bool,
    admitted: bool,
    bad_advertisement: bool,
    bad_admission: bool,
    stale_rejected: bool,
}
impl PartialEq for TargetState {
    fn eq(&self, other: &Self) -> bool {
        self.key() == other.key()
    }
}
impl Eq for TargetState {}
impl Hash for TargetState {
    fn hash<H: Hasher>(&self, h: &mut H) {
        self.key().hash(h);
    }
}
impl TargetState {
    fn key(&self) -> String {
        serde_json::json!([
            image(&self.snapshot),
            self.advertised,
            self.original,
            self.active_changed,
            self.queue_changed,
            self.advertised_once,
            self.refreshed,
            self.admitted,
            self.bad_advertisement,
            self.bad_admission,
            self.stale_rejected
        ])
        .to_string()
    }
}
#[derive(Clone, Debug, PartialEq)]
enum TargetAction {
    Advertise,
    ChangeActive,
    ChangeQueue,
    Admit,
}
#[derive(Clone)]
struct TargetModel {
    stale_mutant: Option<bool>,
}
fn expected_target(snapshot: &RelaySnapshot) -> RelayCommand {
    RelayCommand::Steer {
        active_prompt_id: snapshot.active_prompt.as_ref().unwrap().command_id.clone(),
        queued_prompt_id: snapshot.queued_prompts.first().unwrap().command_id.clone(),
    }
}
impl Model for TargetModel {
    type State = TargetState;
    type Action = TargetAction;
    fn init_states(&self) -> Vec<TargetState> {
        let snapshot = SteeringModel {
            old_gate: None,
            native_mutant: false,
        }
        .init_states()
        .remove(0)
        .snapshot;
        let original = queued_turn_target(&snapshot, true).unwrap();
        vec![TargetState {
            snapshot,
            advertised: None,
            original,
            active_changed: false,
            queue_changed: false,
            advertised_once: false,
            refreshed: false,
            admitted: false,
            bad_advertisement: false,
            bad_admission: false,
            stale_rejected: false,
        }]
    }
    fn actions(&self, s: &TargetState, out: &mut Vec<TargetAction>) {
        if s.admitted {
            return;
        }
        if !s.advertised_once || (!s.refreshed && (s.active_changed || s.queue_changed)) {
            out.push(TargetAction::Advertise);
        }
        if s.advertised_once && !s.active_changed {
            out.push(TargetAction::ChangeActive);
        }
        if s.advertised_once && !s.queue_changed {
            out.push(TargetAction::ChangeQueue);
        }
        if s.advertised.is_some() && !s.admitted {
            out.push(TargetAction::Admit);
        }
    }
    fn next_state(&self, old: &TargetState, action: TargetAction) -> Option<TargetState> {
        let mut s = old.clone();
        match action {
            TargetAction::Advertise => {
                let current = queued_turn_target(&s.snapshot, true).unwrap();
                let mut advertised = current.clone();
                if let (
                    Some(stale_active),
                    true,
                    RelayCommand::Steer {
                        active_prompt_id,
                        queued_prompt_id,
                    },
                    RelayCommand::Steer {
                        active_prompt_id: original_active,
                        queued_prompt_id: original_queued,
                    },
                ) = (
                    self.stale_mutant,
                    s.advertised_once,
                    &mut advertised,
                    &s.original,
                ) {
                    if stale_active {
                        *active_prompt_id = original_active.clone();
                    } else {
                        *queued_prompt_id = original_queued.clone();
                    }
                }
                s.bad_advertisement |= advertised != expected_target(&s.snapshot);
                s.refreshed |= s.advertised_once;
                s.advertised_once = true;
                s.advertised = Some(advertised);
            }
            TargetAction::ChangeActive => {
                s.snapshot.active_prompt.as_mut().unwrap().command_id = "next-active".into();
                s.active_changed = true;
            }
            TargetAction::ChangeQueue => {
                s.snapshot.queued_prompts.first_mut().unwrap().command_id = "next-queued".into();
                s.queue_changed = true;
            }
            TargetAction::Admit => {
                let command = s.advertised.clone().unwrap();
                let current = queued_turn_target(&s.snapshot, true);
                let valid = matches!(
                    step(
                        &mut machine(&s.snapshot),
                        DispatchEvent::ValidateSteer(Box::new(SteerValidation {
                            command: command.clone(),
                            primary: current.clone(),
                            interrupt: None
                        }))
                    )
                    .pop(),
                    Some(DispatchEffect::SteerValid(true))
                );
                s.bad_admission |= valid != (expected_target(&s.snapshot) == command);
                s.stale_rejected |= !valid && (s.active_changed || s.queue_changed);
                s.admitted = true;
            }
        }
        Some(s)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        vec![
            Property::<Self>::always("advertises_current_target", |_, s| !s.bad_advertisement),
            Property::<Self>::always("admission_rechecks_target", |_, s| !s.bad_admission),
            Property::<Self>::sometimes("stale_active_and_queue_rejected", |_, s| {
                s.stale_rejected && s.active_changed && s.queue_changed
            }),
        ]
    }
}
#[test]
fn target_advertisement_and_admission_follow_changing_ids() {
    TargetModel { stale_mutant: None }
        .checker()
        .spawn_bfs()
        .join()
        .assert_properties();
}
#[test]
fn stale_target_advertisement_mutant_is_caught() {
    for stale_active in [true, false] {
        let checker = TargetModel {
            stale_mutant: Some(stale_active),
        }
        .checker()
        .spawn_bfs()
        .join();
        println!(
            "stale {} advertisement: {:?}",
            if stale_active { "active" } else { "queue" },
            checker
                .assert_any_discovery("advertises_current_target")
                .into_actions()
        );
    }
}
