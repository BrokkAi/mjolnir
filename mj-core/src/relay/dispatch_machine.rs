//! Pure decisions for durable relay dispatch.

use super::{
    ClaimedRelayCommand, NativeSessionUse, RelayCommand, RelayDispatchState, RelaySnapshot,
};
use std::borrow::Cow;

/// State for an individual serialized dispatch operation.
pub struct DispatchMachine<'a> {
    committed: Cow<'a, RelaySnapshot>,
    pending: Option<(RelaySnapshot, Vec<ClaimedRelayCommand>)>,
}

impl<'a> DispatchMachine<'a> {
    pub fn new(committed: RelaySnapshot) -> Self {
        Self {
            committed: Cow::Owned(committed),
            pending: None,
        }
    }
    pub fn borrowed(committed: &'a RelaySnapshot) -> Self {
        Self {
            committed: Cow::Borrowed(committed),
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
    SelectClaims {
        maximum: usize,
        max_checkpoint_ordinal: Option<u64>,
        steering_uses_acp: bool,
    },
    RestartContinuation {
        command_id: String,
    },
    Committed(bool),
}

pub enum DispatchEffect {
    Reply(anyhow::Result<SubmitResult>),
    Continuation(Option<String>),
    Claimable(Vec<(u64, String)>),
    Persist(RelaySnapshot),
    SendToHarness(Vec<ClaimedRelayCommand>),
}

pub enum SubmitResult {
    New,
    Duplicate(u64),
    Conflict,
}

pub fn step(machine: &mut DispatchMachine<'_>, event: DispatchEvent) -> Vec<DispatchEffect> {
    debug_assert!(machine.pending.is_none() || matches!(event, DispatchEvent::Committed(_)));
    match event {
        DispatchEvent::SelectClaims {
            maximum,
            max_checkpoint_ordinal,
            steering_uses_acp,
        } => {
            let snapshot = &machine.committed;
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
        DispatchEvent::RestartContinuation { command_id } => {
            let snapshot = &machine.committed;
            let dispatch = &snapshot.dispatches[&command_id];
            let continuation = (dispatch.command.kind() == super::RelayCommandKind::Prompt
                && dispatch.state == RelayDispatchState::InFlight
                && snapshot.cancelling_prompt_id.as_deref() != Some(&command_id))
            .then(|| snapshot.restart_continuation_id(&command_id));
            vec![DispatchEffect::Continuation(continuation)]
        }
        DispatchEvent::Submit {
            command_id,
            command,
        } => {
            let result = (|| {
                let Some(handled) = machine.committed.handled_commands.get(&command_id) else {
                    return Ok(SubmitResult::New);
                };
                let live = machine
                    .committed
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
            let mut next = machine.committed.as_ref().clone();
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
            machine.pending = Some((next.clone(), claims));
            vec![DispatchEffect::Persist(next)]
        }
        DispatchEvent::Committed(success) => {
            let (next, claims) = machine
                .pending
                .take()
                .expect("commit result without pending commit");
            if success {
                machine.committed = Cow::Owned(next);
                vec![DispatchEffect::SendToHarness(claims)]
            } else {
                Vec::new()
            }
        }
    }
}
