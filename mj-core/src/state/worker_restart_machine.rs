//! Decisions for durable worker replacement. Effects and ownership stay with callers.

#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Phase {
    Prepared,
    Swapping,
    AwaitingReadiness,
}

impl Phase {
    pub fn transition(self) -> (&'static str, &'static str) {
        match self {
            Self::Prepared => ("prepared", "prepared"),
            Self::Swapping => ("prepared", "swapping"),
            Self::AwaitingReadiness => ("swapping", "awaiting_readiness"),
        }
    }
}

/// Readiness facts shared by live replacement and reconnect observation.
pub fn snapshot_readiness(operational: &crate::relay::RelayOperationalState) -> (bool, bool) {
    let failed = operational.harness_preparation_failed();
    let ready = operational.native_session_is_ready()
        || operational.checkpoint_only
        || operational.execution == crate::relay::RelayExecutionState::Closed;
    (ready, failed)
}

/// A snapshot can settle an intent only on its target and after boot resolves.
pub fn is_observable(target_matches: bool, ready: bool, failed: bool) -> bool {
    target_matches && (ready || failed)
}

/// The caller verifies identity before performing `Activate`.
pub fn step(
    target_matches: bool,
    ready: bool,
    failed: bool,
    phase: Option<Phase>,
    desired: &str,
    observed: Option<&str>,
) -> Effect {
    if !is_observable(target_matches, ready, failed) {
        Effect::Wait
    } else if !failed
        && phase != Some(Phase::Prepared)
        && (desired.is_empty() || observed == Some(desired))
    {
        Effect::ActivateIntent
    } else {
        Effect::RetireIntent
    }
}

pub fn native_session_accepted(
    previous: &str,
    opened: &str,
    replaced_unused: Option<&str>,
) -> bool {
    opened == previous || replaced_unused == Some(previous)
}

/// Protocol effects are performed by the caller after the ownership check.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum Effect {
    Refuse,
    WriteIntent,
    ProbeDeadAndSettle,
    AdvancePhase(Phase),
    StopWorker,
    StartWorker,
    AdoptNativeSession,
    ActivateIntent,
    RetireIntent,
    RejectIdentityMismatch,
    Wait,
}

/// A new intent must not replace a Move or an already-owned worker boot.
pub fn admission(move_owns_source: bool, existing_intent: bool) -> Effect {
    if move_owns_source || existing_intent {
        Effect::Refuse
    } else {
        Effect::WriteIntent
    }
}

/// Decide the next durable launch action from the current intent image.
/// The controller may probe an already launched boot; the launch helper
/// itself refuses to launch the same operation twice.
pub fn launch(phase: Option<Phase>, same_operation: bool, probe_same_launched: bool) -> Effect {
    match phase {
        None => Effect::WriteIntent,
        Some(_) if !same_operation => Effect::ProbeDeadAndSettle,
        Some(Phase::Prepared) => Effect::AdvancePhase(Phase::Swapping),
        Some(Phase::Swapping) => Effect::StartWorker,
        Some(Phase::AwaitingReadiness) if probe_same_launched => Effect::ProbeDeadAndSettle,
        Some(Phase::AwaitingReadiness) => Effect::Refuse,
    }
}

/// Fence the detached launch before it can leave a live worker behind.
pub fn before_start_worker() -> Effect {
    Effect::AdvancePhase(Phase::AwaitingReadiness)
}

/// A failed preparation cannot authorize stopping the incumbent.
pub fn pre_stop(prepared: bool) -> Effect {
    if prepared {
        Effect::StopWorker
    } else {
        Effect::RetireIntent
    }
}

pub fn native_identity(
    previous: Option<&str>,
    opened: &str,
    replaced_unused: Option<&str>,
) -> Effect {
    match previous {
        Some(id) if !native_session_accepted(id, opened, replaced_unused) => {
            Effect::RejectIdentityMismatch
        }
        Some(id) if id == opened => Effect::Wait,
        _ => Effect::AdoptNativeSession,
    }
}

/// Recovery acts on a live pending boot only after it has been proved dead.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Recovery {
    Starting,
    Alive,
    RestartUnresponsive,
    Dead,
    Unknown,
}

pub fn recovery(liveness: &str, pending: bool, restart_unresponsive: bool) -> Recovery {
    match liveness {
        "alive" if pending => Recovery::Starting,
        "starting" => Recovery::Starting,
        "alive" if !restart_unresponsive => Recovery::Alive,
        "alive" => Recovery::RestartUnresponsive,
        "dead" => Recovery::Dead,
        _ => Recovery::Unknown,
    }
}

#[cfg(test)]
mod model;
