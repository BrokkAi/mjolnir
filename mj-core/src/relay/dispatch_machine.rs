//! Pure decisions for durable relay dispatch.

use super::{ClaimedRelayCommand, NativeSessionUse, RelayDispatchState, RelaySnapshot};

/// State for an individual serialized dispatch operation.
pub struct DispatchMachine {
    committed: RelaySnapshot,
    pending: Option<(RelaySnapshot, Vec<ClaimedRelayCommand>)>,
}

impl DispatchMachine {
    pub fn new(committed: RelaySnapshot) -> Self {
        Self {
            committed,
            pending: None,
        }
    }
}

pub enum DispatchEvent {
    ClaimReady(Vec<ClaimedRelayCommand>),
    Committed(bool),
}

pub enum DispatchEffect {
    Persist(RelaySnapshot),
    SendToHarness(Vec<ClaimedRelayCommand>),
}

pub fn step(machine: &mut DispatchMachine, event: DispatchEvent) -> Vec<DispatchEffect> {
    debug_assert!(machine.pending.is_none() || matches!(event, DispatchEvent::Committed(_)));
    match event {
        DispatchEvent::ClaimReady(claims) => {
            if claims.is_empty() {
                return Vec::new();
            }
            let mut next = machine.committed.clone();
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
                machine.committed = next;
                vec![DispatchEffect::SendToHarness(claims)]
            } else {
                Vec::new()
            }
        }
    }
}
