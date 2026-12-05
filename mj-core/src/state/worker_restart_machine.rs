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

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Outcome {
    Wait,
    Retire,
    Activate,
}

/// The caller verifies identity before performing `Activate`.
pub fn step(
    target_matches: bool,
    ready: bool,
    failed: bool,
    phase: Option<Phase>,
    desired: &str,
    observed: Option<&str>,
) -> Outcome {
    if !target_matches || (!ready && !failed) {
        Outcome::Wait
    } else if !failed
        && phase != Some(Phase::Prepared)
        && (desired.is_empty() || observed == Some(desired))
    {
        Outcome::Activate
    } else {
        Outcome::Retire
    }
}

pub fn native_session_accepted(
    previous: &str,
    opened: &str,
    replaced_unused: Option<&str>,
) -> bool {
    opened == previous || replaced_unused == Some(previous)
}

pub fn admit_restart(move_owns_source: bool) -> bool {
    !move_owns_source
}

/// Another operation's boot, or an already-launched boot, must be proved dead.
pub fn requires_dead_probe(same_operation: bool, phase: Option<Phase>) -> bool {
    !same_operation || phase == Some(Phase::AwaitingReadiness)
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
