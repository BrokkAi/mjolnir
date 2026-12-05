//! Bounded model of accepted ordinary prompts and Close commands.
//! Admission, checkpoint ownership and completion follow-ups are outside R1.
//! Assumption: a SQLite COMMIT reporting an fsync error after its WAL commit
//! frame became durable is not modeled. On a request-handler path the worker
//! continues with its pre-commit image if that happens; that ambiguity remains
//! an open risk.

use super::*;
use crate::relay::{
    HandledRelayCommand, InPlaceMoveHold, RelayCursor, RelayDispatchRecord, RelayExecutionState,
};
use agent_client_protocol::v1::schema::ContentBlock;
use stateright::{Checker, Model, Property};
use std::hash::{Hash, Hasher};

#[derive(Clone, Debug)]
enum Write {
    Claim {
        snapshot: RelaySnapshot,
        id: String,
    },
    Journal {
        snapshot: RelaySnapshot,
        id: String,
        interruption: bool,
    },
    CloseRecovery {
        snapshot: RelaySnapshot,
    },
}

#[derive(Clone, Debug, serde::Serialize)]
struct Receipt {
    command_id: String,
    continued_from: Option<String>,
    rendered: Vec<ContentBlock>,
}

#[derive(Clone, Debug)]
struct State {
    machine: DispatchMachine<'static>,
    with_close: bool,
    durable: RelaySnapshot,
    write: Option<Write>,
    send: Option<String>,
    received: Vec<Receipt>,
    original_input_count: u8,
    outcome_pending: Option<String>,
    recovery: bool,
    replies: [u8; 2], // 0: not offered, 1: lost, 2: received
    reply_valid: bool,
    crashes: u8,
    failures: u8,
    drops: u8,
    holds: u8,
    claimed_under_hold: bool,
    hold_seen: bool,
    crashed_inflight: bool,
    crashed_before_receipt: bool,
    completed: bool,
    lost_then_resent: bool,
}

// The checker compares only this normalized view. Every ordinal is capped at
// 16: this model starts with two ordinals and permits at most one crash, one
// failed write and one completion per accepted command, so fewer than 16
// journal transitions can occur. Thus no in-bound ordering or difference is
// changed. Digests and timestamps are never inspected in these transitions.
fn normalized(value: &mut serde_json::Value, key: &str) {
    if key.contains("digest") || key.ends_with("_at_ms") || key.ends_with("_since_ms") {
        *value = serde_json::Value::Null;
    } else if (key.contains("ordinal") || key.ends_with("_through"))
        && let Some(n) = value.as_u64()
    {
        *value = serde_json::Value::from(n.min(16));
    }
    match value {
        serde_json::Value::Object(map) => {
            for (key, value) in map {
                normalized(value, key);
            }
        }
        serde_json::Value::Array(items) => {
            for value in items {
                normalized(value, key);
            }
        }
        _ => {}
    }
}
pub(super) fn image(snapshot: &RelaySnapshot) -> serde_json::Value {
    let mut value = serde_json::to_value(snapshot).unwrap();
    normalized(&mut value, "");
    value
}
impl State {
    fn key(&self) -> String {
        let pending = match &self.machine.pending {
            None => serde_json::Value::Null,
            Some(PendingCommit::Journal) => serde_json::json!(["journal"]),
            Some(PendingCommit::Claim(claims)) => serde_json::json!([
                "claim",
                claims.iter().map(|c| &c.command_id).collect::<Vec<_>>()
            ]),
        };
        let write = match &self.write {
            None => serde_json::Value::Null,
            Some(Write::Claim { snapshot, id }) => {
                serde_json::json!(["claim", image(snapshot), id])
            }
            Some(Write::Journal {
                snapshot,
                id,
                interruption,
            }) => serde_json::json!(["journal", image(snapshot), id, interruption]),
            Some(Write::CloseRecovery { snapshot }) => {
                serde_json::json!(["close", image(snapshot)])
            }
        };
        serde_json::json!([
            self.with_close,
            self.machine.committed.as_deref().map(image),
            image(&self.durable),
            pending,
            write,
            self.send,
            self.received,
            self.original_input_count,
            self.outcome_pending,
            self.recovery,
            self.replies,
            self.reply_valid,
            self.crashes,
            self.failures,
            self.drops,
            self.holds,
            self.claimed_under_hold,
            self.hold_seen,
            self.crashed_inflight,
            self.crashed_before_receipt,
            self.completed,
            self.lost_then_resent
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
    fn hash<H: Hasher>(&self, h: &mut H) {
        self.key().hash(h);
    }
}

#[derive(Clone, Debug, PartialEq)]
enum Action {
    Start(String),
    Claim(String),
    Commit,
    FailBefore,
    FailAfter,
    Receive,
    Complete,
    Fail,
    Interrupt,
    Crash,
    Recover,
    Reply(usize),
    LoseReply(usize),
    Resend(usize),
    SetHold,
    ClearHold,
    Livelock,
}
#[derive(Clone, Copy, Debug, PartialEq)]
enum Mutant {
    None,
    Native,
    Render,
    SameId,
    PreservedQueue,
    Livelock,
}
#[derive(Clone)]
struct RelayModel {
    mutant: Mutant,
    failures: u8,
    crashes: u8,
    drops: u8,
    holds: u8,
}

pub(super) fn prompt() -> RelayCommand {
    RelayCommand::Prompt {
        prompt: vec![ContentBlock::from("original")],
    }
}
fn close() -> RelayCommand {
    RelayCommand::Close {
        barrier_command_id: "barrier".into(),
        expected: RelayCursor {
            ordinal: 1,
            digest: "cut".into(),
        },
    }
}
pub(super) fn apply(snapshot: &mut RelaySnapshot, observation: &RelayObservation) {
    let ordinal = snapshot.latest_ordinal + 1;
    snapshot
        .apply_stateful_observation(observation.stateful().unwrap(), ordinal, 0, "digest")
        .unwrap();
    snapshot.advance_frontier(ordinal, "digest".into());
}
pub(super) fn add(snapshot: &mut RelaySnapshot, id: &str, command: RelayCommand, ordinal: u64) {
    snapshot.dispatches.insert(
        id.into(),
        RelayDispatchRecord {
            command: command.clone(),
            state: RelayDispatchState::Queued,
        },
    );
    snapshot.handled_commands.insert(
        id.into(),
        HandledRelayCommand {
            accepted_ordinal: ordinal,
            terminal_identity: None,
            terminal_ordinal: None,
            outcome: None,
            failure: None,
        },
    );
    if command.is_queue_entry() {
        snapshot
            .queued_prompts
            .push(super::super::QueuedRelayPrompt {
                command_id: id.into(),
                created_at_ms: 0,
            });
    }
}
fn fixture(with_close: bool, model: &RelayModel) -> State {
    let mut snapshot = RelaySnapshot::new("model".into());
    snapshot.native_session_id = Some("native".into());
    snapshot.record_native_use(NativeSessionUse::Unused);
    add(&mut snapshot, "prompt", prompt(), 1);
    if with_close {
        add(&mut snapshot, "close", close(), 2);
        snapshot.execution = RelayExecutionState::Closing;
    }
    snapshot.latest_ordinal = if with_close { 2 } else { 1 };
    State {
        machine: DispatchMachine::new(snapshot.clone()),
        with_close,
        durable: snapshot,
        write: None,
        send: None,
        received: Vec::new(),
        original_input_count: 0,
        outcome_pending: None,
        recovery: false,
        replies: [0, if with_close { 0 } else { 2 }],
        reply_valid: true,
        crashes: model.crashes,
        failures: model.failures,
        drops: model.drops,
        holds: model.holds,
        claimed_under_hold: false,
        hold_seen: false,
        crashed_inflight: false,
        crashed_before_receipt: false,
        completed: false,
        lost_then_resent: false,
    }
}
fn original(id: &str) -> &str {
    if crate::continuation::is_restart_continuation(id) {
        "prompt"
    } else {
        id
    }
}
fn pending_id(snapshot: &RelaySnapshot) -> Option<String> {
    let mut machine = DispatchMachine::borrowed(snapshot);
    match step(
        &mut machine,
        DispatchEvent::SelectClaims {
            maximum: 1,
            max_checkpoint_ordinal: Some(u64::MAX),
            steering_uses_acp: true,
        },
    )
    .pop()
    {
        Some(DispatchEffect::Claimable(ids)) => ids.first().map(|(_, id)| id.clone()),
        _ => unreachable!(),
    }
}
fn queued_id(snapshot: &RelaySnapshot) -> Option<String> {
    // Close acceptance seals the queue. Otherwise recovery gets queue priority.
    if snapshot.execution == RelayExecutionState::Closed {
        return None;
    }
    if snapshot
        .dispatches
        .get("close")
        .is_some_and(|d| d.state == RelayDispatchState::Queued)
    {
        return Some("close".into());
    }
    if snapshot.execution == RelayExecutionState::Closing {
        return None;
    }
    let mut machine = DispatchMachine::borrowed(snapshot);
    if matches!(
        step(&mut machine, DispatchEvent::QueuedDispatchHold).pop(),
        Some(DispatchEffect::QueuedDispatchHeld(true))
    ) {
        return None;
    }
    if matches!(
        step(
            &mut machine,
            DispatchEvent::SteeringQueueAllowed {
                command_id: snapshot
                    .queued_prompts
                    .first()
                    .map(|q| q.command_id.clone()),
            }
        )
        .pop(),
        Some(DispatchEffect::SteeringQueueAllowed(false))
    ) {
        return None;
    }
    snapshot
        .queued_prompts
        .first()
        .map(|q| q.command_id.clone())
}
fn stage_journal(s: &mut State, id: String, observation: RelayObservation, interruption: bool) {
    let mut next = s.machine.snapshot().clone();
    if interruption {
        let event = RelayEvent {
            format: super::super::RELAY_EVENT_FORMAT_V2,
            ordinal: next.latest_ordinal + 1,
            previous_digest: String::new(),
            digest: "digest".into(),
            recorded_at_ms: 0,
            command_id: Some(id.clone()),
            observation,
        };
        let Some(DispatchEffect::PersistJournal(event)) =
            step(&mut s.machine, DispatchEvent::PreparedInterrupt(event)).pop()
        else {
            panic!("interruption must persist")
        };
        apply(&mut next, &event.observation);
    } else {
        apply(&mut next, &observation);
    }
    s.write = Some(Write::Journal {
        snapshot: next,
        id,
        interruption,
    });
}
impl Model for RelayModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        vec![fixture(false, self), fixture(true, self)]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if self.mutant == Mutant::Livelock {
            out.push(Action::Livelock);
        }
        if s.crashes > 0 {
            out.push(Action::Crash);
        }
        if s.write.is_some() {
            out.push(Action::Commit);
            if s.failures > 0 {
                out.push(Action::FailBefore);
                out.push(Action::FailAfter);
            }
            return;
        }
        for n in 0..2 {
            if s.replies[n] == 0 {
                out.push(Action::Reply(n));
                if s.drops > 0 {
                    out.push(Action::LoseReply(n));
                }
            }
            if s.replies[n] == 1 {
                out.push(Action::Resend(n));
            }
        }
        if s.machine.snapshot().in_place_move_hold.is_some() {
            out.push(Action::ClearHold);
        } else if s.holds > 0
            && !s
                .machine
                .snapshot()
                .dispatches
                .values()
                .any(|d| d.state == RelayDispatchState::Pending && d.command.is_queue_entry())
        {
            out.push(Action::SetHold);
        }
        if s.recovery {
            out.push(Action::Recover);
            return;
        }
        if s.send.is_some() {
            out.push(Action::Receive);
            return;
        }
        if s.outcome_pending.is_some() {
            out.extend([Action::Complete, Action::Fail, Action::Interrupt]);
            return;
        }
        if let Some(id) = pending_id(s.machine.snapshot()) {
            out.push(Action::Claim(id));
        } else if let Some(id) = queued_id(s.machine.snapshot()) {
            out.push(Action::Start(id));
        }
    }
    fn next_state(&self, old: &State, action: Action) -> Option<State> {
        let mut s = old.clone();
        match action {
            Action::Livelock => {}
            Action::Reply(n) => s.replies[n] = 2,
            Action::LoseReply(n) => {
                s.replies[n] = 1;
                s.drops -= 1;
            }
            Action::Resend(n) => {
                let id = if n == 0 { "prompt" } else { "close" };
                let command = if n == 0 { prompt() } else { close() };
                let mut effects = step(
                    &mut s.machine,
                    DispatchEvent::Submit {
                        command_id: id.into(),
                        command,
                    },
                );
                s.reply_valid &= matches!(effects.pop(), Some(DispatchEffect::Reply(Ok(SubmitResult::Duplicate(ordinal)))) if ordinal == (n + 1) as u64);
                let mut effects = step(
                    &mut s.machine,
                    DispatchEvent::Submit {
                        command_id: id.into(),
                        command: RelayCommand::Cancel,
                    },
                );
                s.reply_valid &= matches!(
                    effects.pop(),
                    Some(DispatchEffect::Reply(Ok(SubmitResult::Conflict)))
                );
                s.replies[n] = 2;
                s.lost_then_resent = true;
            }
            Action::SetHold => {
                s.holds -= 1;
                s.hold_seen = true;
                s.durable = s.machine.snapshot().clone();
                s.durable.in_place_move_hold = Some(InPlaceMoveHold {
                    reload_phase: None,
                    operation_id: "move".into(),
                    captured_pending_command_ids: Vec::new(),
                    harness_restarted: false,
                });
                s.machine = DispatchMachine::new(s.durable.clone());
            }
            Action::ClearHold => {
                s.durable = s.machine.snapshot().clone();
                s.durable.in_place_move_hold = None;
                s.machine = DispatchMachine::new(s.durable.clone());
            }
            Action::Start(id) => {
                if id != "close" {
                    s.claimed_under_hold |= s.durable.in_place_move_hold.is_some();
                }
                let mut next = s.machine.snapshot().clone();
                apply(
                    &mut next,
                    &RelayObservation::CommandStarted {
                        command_id: id,
                        started_at_ms: 0,
                    },
                );
                s.durable = next.clone();
                s.machine = DispatchMachine::new(next);
            }
            Action::Claim(id) => {
                let dispatch = &s.machine.snapshot().dispatches[&id];
                if dispatch.command.is_queue_entry() {
                    s.claimed_under_hold |= s.machine.snapshot().in_place_move_hold.is_some();
                }
                let claim = ClaimedRelayCommand {
                    command_id: id.clone(),
                    accepted_ordinal: s.machine.snapshot().handled_commands[&id].accepted_ordinal,
                    command: dispatch.command.clone(),
                    hidden_prompt_context: None,
                    quota_interrupted_input: Vec::new(),
                    steering_prompt: None,
                };
                let Some(DispatchEffect::Persist(snapshot)) =
                    step(&mut s.machine, DispatchEvent::ClaimReady(vec![claim])).pop()
                else {
                    panic!("claim must persist")
                };
                s.write = Some(Write::Claim {
                    snapshot: *snapshot,
                    id,
                });
            }
            Action::Commit | Action::FailBefore | Action::FailAfter => {
                let success = matches!(action, Action::Commit);
                let wrote = success || matches!(action, Action::FailAfter);
                let recovery_failed = s.recovery && !success;
                if !success {
                    s.failures -= 1;
                }
                let write = s.write.take().unwrap();
                match write {
                    Write::Claim { mut snapshot, id } => {
                        if wrote {
                            if self.mutant == Mutant::Native && id != "close" {
                                snapshot.record_native_use(NativeSessionUse::Unused);
                            }
                            s.durable = snapshot;
                        }
                        let effects = step(&mut s.machine, DispatchEvent::Committed(success));
                        s.machine = DispatchMachine::new(s.durable.clone());
                        if success
                            && effects
                                .iter()
                                .any(|e| matches!(e, DispatchEffect::SendToHarness(_)))
                        {
                            s.send = Some(id);
                        }
                    }
                    Write::Journal {
                        mut snapshot,
                        id,
                        interruption,
                    } => {
                        if wrote {
                            if self.mutant == Mutant::PreservedQueue
                                && id == "close"
                                && snapshot.execution == RelayExecutionState::Closed
                            {
                                snapshot.dispatches.remove("prompt");
                                snapshot.handled_commands.remove("prompt");
                                snapshot.queued_prompts.retain(|p| p.command_id != "prompt");
                            }
                            s.durable = snapshot.clone();
                        }
                        if interruption {
                            step(
                                &mut s.machine,
                                DispatchEvent::JournalCommitted(
                                    success.then(|| Box::new(snapshot.clone())),
                                ),
                            );
                        } else if success {
                            s.machine = DispatchMachine::new(snapshot.clone());
                        }
                        if success {
                            if snapshot
                                .handled_commands
                                .get(&id)
                                .is_some_and(|h| h.outcome.is_some())
                            {
                                s.completed = true;
                            }
                            s.outcome_pending = None;
                            if s.recovery
                                && !snapshot
                                    .dispatches
                                    .values()
                                    .any(|d| d.state == RelayDispatchState::InFlight)
                            {
                                s.recovery = false;
                            }
                        }
                    }
                    Write::CloseRecovery { snapshot } => {
                        if wrote {
                            s.durable = snapshot.clone();
                        }
                        if success {
                            s.machine = DispatchMachine::new(snapshot);
                            s.recovery = false;
                        }
                    }
                }
                if !success {
                    // Recovery errors escape open_with_harness before the
                    // worker publishes its socket. Coordinator errors stop
                    // the live worker, except after it has become Closed.
                    s.machine = recover(Cow::Owned(s.durable.clone())).0;
                    s.send = None;
                    s.outcome_pending = None;
                    s.recovery =
                        recovery_failed || s.durable.execution != RelayExecutionState::Closed;
                }
            }
            Action::Receive => {
                let id = s.send.take().unwrap();
                let command = &s.machine.snapshot().dispatches[&id].command;
                let mut rendered = command
                    .prompt_blocks_for_command(&id)
                    .map(|blocks| blocks.into_owned())
                    .unwrap_or_default();
                if self.mutant == Mutant::Render
                    && crate::continuation::is_restart_continuation(&id)
                {
                    rendered.extend(command.prompt_blocks().unwrap().into_owned());
                }
                if rendered
                    .iter()
                    .any(|b| matches!(b, ContentBlock::Text(t) if t.text == "original"))
                {
                    s.original_input_count += 1;
                }
                s.received.push(Receipt {
                    continued_from: crate::continuation::is_restart_continuation(&id)
                        .then(|| "prompt".to_owned()),
                    command_id: id.clone(),
                    rendered,
                });
                s.outcome_pending = Some(id);
            }
            Action::Complete | Action::Fail | Action::Interrupt => {
                let id = s.outcome_pending.clone().unwrap();
                let observation = match action {
                    Action::Complete => {
                        let validation = step(
                            &mut s.machine,
                            DispatchEvent::ValidateCompletion {
                                command_id: id.clone(),
                            },
                        )
                        .pop();
                        if !matches!(
                            validation,
                            Some(DispatchEffect::CompletionValidation(Ok(())))
                        ) {
                            s.outcome_pending = None;
                            return Some(s);
                        }
                        let outcome = if id == "close" {
                            RelayCommandOutcome::Closed
                        } else {
                            RelayCommandOutcome::Prompt {
                                stop_reason: "end_turn".into(),
                                diagnostic: None,
                                usage: None,
                                work_facts: None,
                            }
                        };
                        match step(
                            &mut s.machine,
                            DispatchEvent::Complete {
                                command_id: id.clone(),
                                outcome,
                            },
                        )
                        .pop()
                        {
                            Some(DispatchEffect::Outcome(Ok(o))) => o,
                            _ => panic!("completion decision"),
                        }
                    }
                    Action::Fail => match step(
                        &mut s.machine,
                        DispatchEvent::Reject {
                            command_id: id.clone(),
                            reason: OutcomeReason::CommandFailed,
                            message: "failed".into(),
                        },
                    )
                    .pop()
                    {
                        Some(DispatchEffect::Outcome(Ok(o))) => o,
                        _ => panic!("rejection decision"),
                    },
                    Action::Interrupt => match step(
                        &mut s.machine,
                        DispatchEvent::Interrupt {
                            command_id: id.clone(),
                            reason: OutcomeReason::RuntimeStopped,
                            message: "interrupted".into(),
                        },
                    )
                    .pop()
                    {
                        Some(DispatchEffect::Interrupted(Ok(InterruptDecision::Record(o)))) => *o,
                        _ => panic!("interruption decision"),
                    },
                    _ => unreachable!(),
                };
                stage_journal(&mut s, id, observation, matches!(action, Action::Interrupt));
            }
            Action::Crash => {
                s.crashes -= 1;
                s.crashed_inflight |= s
                    .durable
                    .dispatches
                    .values()
                    .any(|d| d.state == RelayDispatchState::InFlight);
                s.crashed_before_receipt |= s.crashed_inflight && s.received.is_empty();
                s.machine = recover(Cow::Owned(s.durable.clone())).0;
                s.write = None;
                s.send = None;
                s.outcome_pending = None;
                s.recovery = true;
            }
            Action::Recover => {
                let (mut machine, mut effects) = recover(Cow::Owned(s.durable.clone()));
                let Some(DispatchEffect::RecoveryCommands(ids)) = effects.pop() else {
                    panic!("recovery list")
                };
                let Some(id) = ids.first().cloned() else {
                    s.machine = machine;
                    s.recovery = false;
                    return Some(s);
                };
                let Some(DispatchEffect::RecoveryCommand(disposition)) = step(
                    &mut machine,
                    DispatchEvent::RecoverCommand {
                        command_id: id.clone(),
                    },
                )
                .pop() else {
                    panic!("recovery decision")
                };
                s.machine = machine;
                if matches!(disposition, RecoveryCommand::RetryClose)
                    || self.mutant == Mutant::SameId
                {
                    let mut next = s.durable.clone();
                    next.dispatches.get_mut(&id).unwrap().state = RelayDispatchState::Pending;
                    s.write = Some(Write::CloseRecovery { snapshot: next });
                } else {
                    let observation = match step(
                        &mut s.machine,
                        DispatchEvent::Interrupt {
                            command_id: id.clone(),
                            reason: OutcomeReason::WorkerRestarted,
                            message: "worker restarted".into(),
                        },
                    )
                    .pop()
                    {
                        Some(DispatchEffect::Interrupted(Ok(InterruptDecision::Record(o)))) => *o,
                        _ => panic!("recovery interruption"),
                    };
                    stage_journal(&mut s, id, observation, true);
                }
            }
        }
        Some(s)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![
            Property::<Self>::always("original_input_rendered_once", |_, s| {
                s.original_input_count <= 1
            }),
            Property::<Self>::always("never_sent_twice", |_, s| {
                s.received
                    .iter()
                    .filter(|receipt| receipt.command_id != "close")
                    .all(|receipt| {
                        s.received
                            .iter()
                            .filter(|other| other.command_id == receipt.command_id)
                            .count()
                            <= 1
                    })
            }),
            Property::<Self>::always("send_implies_native_use_recorded", |_, s| {
                !s.received
                    .iter()
                    .any(|receipt| original(&receipt.command_id) == "prompt")
                    || s.durable
                        .native_use_evidence
                        .as_ref()
                        .is_some_and(|e| e.usage != NativeSessionUse::Unused)
            }),
            Property::<Self>::always("same_id_same_result", |_, s| s.reply_valid),
            Property::<Self>::always("no_claim_under_hold", |_, s| !s.claimed_under_hold),
            Property::<Self>::always("terminal_commands_settled", |model, s| {
                if !crate::model_check::is_terminal(model, s) {
                    return true;
                }
                let mut ids: Vec<&str> = vec!["prompt"];
                if s.with_close {
                    ids.push("close");
                }
                for id in s.machine.snapshot().handled_commands.keys() {
                    if !ids.contains(&id.as_str()) {
                        ids.push(id);
                    }
                }
                ids.into_iter().all(|id| {
                    if s.durable
                        .handled_commands
                        .get(id)
                        .is_some_and(|h| h.terminal_ordinal.is_some())
                    {
                        return true;
                    }
                    s.durable.execution == RelayExecutionState::Closed
                        && s.durable
                            .dispatches
                            .get(id)
                            .is_some_and(|d| d.state == RelayDispatchState::Queued)
                        && s.durable.queued_prompts.iter().any(|p| p.command_id == id)
                })
            }),
            Property::<Self>::sometimes("command_completed", |_, s| s.completed),
            Property::<Self>::sometimes("closed_with_preserved_queue", |_, s| {
                s.durable.execution == RelayExecutionState::Closed
                    && s.durable
                        .dispatches
                        .get("prompt")
                        .is_some_and(|d| d.state == RelayDispatchState::Queued)
                    && s.durable
                        .queued_prompts
                        .iter()
                        .any(|p| p.command_id == "prompt")
            }),
            Property::<Self>::sometimes("terminal_reached", |m, s| {
                crate::model_check::is_terminal(m, s)
            }),
        ];
        if self.crashes > 0 {
            properties.push(Property::<Self>::sometimes(
                "crash_with_inflight",
                |_, s| s.crashed_inflight,
            ));
            properties.push(Property::<Self>::sometimes(
                "crash_after_claim_before_receipt",
                |_, s| s.crashed_before_receipt,
            ));
        }
        if self.drops > 0 {
            properties.push(Property::<Self>::sometimes(
                "resend_after_lost_reply",
                |_, s| s.lost_then_resent,
            ));
        }
        if self.holds > 0 {
            properties.push(Property::<Self>::sometimes("move_hold_reached", |_, s| {
                s.hold_seen
            }));
        }
        properties
    }
}

fn model(mutant: Mutant) -> RelayModel {
    RelayModel {
        mutant,
        crashes: 1,
        failures: 0,
        drops: 1,
        holds: 0,
    }
}

#[test]
fn accepted_relay_commands_are_safe_and_settle() {
    let model = model(Mutant::None);
    crate::model_check::assert_acyclic(&model);
    model.checker().spawn_bfs().join().assert_properties();
}

#[test]
fn queued_commands_respect_move_hold() {
    let mut model = model(Mutant::None);
    model.crashes = 0;
    model.drops = 0;
    model.holds = 1;
    crate::model_check::assert_acyclic(&model);
    model.checker().spawn_bfs().join().assert_properties();
}

#[test]
#[ignore = "deeper fault configuration; run with --ignored"]
fn accepted_relay_commands_settle_with_commit_failures() {
    let mut model = model(Mutant::None);
    model.failures = 1;
    model.holds = 1;
    crate::model_check::assert_acyclic(&model);
    model.checker().spawn_bfs().join().assert_properties();
}

#[test]
fn historical_and_preserved_queue_mutants_are_caught() {
    for (mutant, property) in [
        (Mutant::Native, "send_implies_native_use_recorded"),
        (Mutant::Render, "original_input_rendered_once"),
        (Mutant::SameId, "never_sent_twice"),
        (Mutant::PreservedQueue, "terminal_commands_settled"),
    ] {
        let mut model = model(mutant);
        model.drops = 0;
        model.holds = 0;
        if matches!(mutant, Mutant::Native | Mutant::PreservedQueue) {
            model.crashes = 0;
        }
        let checker = model.checker().spawn_bfs().join();
        println!(
            "{mutant:?}: {:?}",
            checker.assert_any_discovery(property).into_actions()
        );
    }
}

#[test]
fn livelock_mutant_is_caught() {
    let mut model = model(Mutant::Livelock);
    model.crashes = 0;
    model.drops = 0;
    model.holds = 0;
    println!(
        "{}",
        crate::model_check::find_cycle(&model).expect("livelock must be caught")
    );
}
