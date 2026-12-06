//! Pure decisions for the daemon launch protocol.

/// The store-lock and admission observations made by a daemon at startup.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum DaemonFence {
    /// Another daemon owns the store.
    StoreBusy,
    /// This launch no longer holds admission.
    LaunchEnded,
    /// This launch still holds admission and the store was acquired.
    Admitted,
}

/// What the daemon does at the store-lock fence.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum DaemonDecision {
    /// Exit with the existing store-owned status, 75.
    ExitStoreOwned,
    /// Exit with the superseded-launch status, 76.
    ExitSuperseded,
    /// Continue starting the daemon while holding the store lock.
    Start,
}

/// Decide whether a daemon may start after its store-lock attempt.
pub fn daemon_at_fence(observation: DaemonFence) -> DaemonDecision {
    match observation {
        DaemonFence::StoreBusy => DaemonDecision::ExitStoreOwned,
        DaemonFence::LaunchEnded => DaemonDecision::ExitSuperseded,
        DaemonFence::Admitted => DaemonDecision::Start,
    }
}

/// What a waiter sees when it opens its launch's waiter file.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum WaiterStart {
    /// The launch's file has already been removed.
    Missing,
    /// The waiter obtained its launch's lock.
    Acquired,
    /// Another waiter already holds this launch's lock.
    Occupied,
}

/// The waiter's next step.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum WaiterDecision {
    /// Spawn the daemon and wait for it.
    Spawn,
    /// Exit without spawning or recording an exit.
    Exit,
    /// Record an abnormal daemon exit and then exit.
    RecordExit,
}

/// Decide whether a waiter should spawn its daemon.
pub fn waiter_at_start(observation: WaiterStart) -> WaiterDecision {
    match observation {
        WaiterStart::Acquired => WaiterDecision::Spawn,
        WaiterStart::Missing | WaiterStart::Occupied => WaiterDecision::Exit,
    }
}

/// Decide whether the waiter's daemon exit should be recorded.
pub fn waiter_at_exit(exit_code: Option<i32>) -> WaiterDecision {
    match exit_code {
        Some(0 | 75 | 76) => WaiterDecision::Exit,
        _ => WaiterDecision::RecordExit,
    }
}

/// The service manager's answer to a launch attempt.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum ServiceOutcome {
    /// The manager confirmed it accepted the unit.
    Accepted,
    /// The manager confirmed it did not accept the unit.
    Rejected,
    /// The manager's acceptance could not be determined.
    Unknown,
}

/// The launch client's next action after the service manager's answer.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum LaunchDecision {
    /// Observe the service waiter and wait for readiness.
    WaitForService,
    /// Start a detached waiter for this launch.
    StartDetached,
}

/// Decide how to proceed after a service launch attempt.
pub fn launch_after_service(outcome: ServiceOutcome) -> LaunchDecision {
    match outcome {
        ServiceOutcome::Accepted | ServiceOutcome::Unknown => LaunchDecision::WaitForService,
        ServiceOutcome::Rejected => LaunchDecision::StartDetached,
    }
}

/// What the client observes while holding the startup lock.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum PreflightObservation {
    /// A daemon answered the readiness probe.
    Ready,
    /// The store is owned by a daemon that may still be starting.
    StoreBusy,
    /// The store is free while the client holds the daemon fence.
    StoreFree,
}

/// The client's next step after preflight.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum PreflightDecision {
    /// Use the ready daemon.
    UseReady,
    /// Wait for readiness or for the store to become free.
    Wait,
    /// Release the probe locks and create a new launch.
    Launch,
}

/// Decide whether to use, wait for, or start a daemon.
pub fn launch_preflight(observation: PreflightObservation) -> PreflightDecision {
    match observation {
        PreflightObservation::Ready => PreflightDecision::UseReady,
        PreflightObservation::StoreBusy => PreflightDecision::Wait,
        PreflightObservation::StoreFree => PreflightDecision::Launch,
    }
}

/// An observation made while waiting for a daemon to become ready.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Readiness {
    /// The daemon answered the readiness probe.
    Ready,
    /// The waiter being observed has exited and no other owner may start.
    WaiterExited,
    /// The readiness deadline expired.
    DeadlineExpired,
    /// The daemon has not answered and its owner may still start it.
    Pending,
}

/// What the client does with a readiness observation.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum ReadinessDecision {
    /// Report a ready daemon.
    Ready,
    /// Report failure.
    Failed,
    /// Keep observing.
    Wait,
}

/// Decide the next step of a readiness wait.
pub fn launch_readiness(observation: Readiness) -> ReadinessDecision {
    match observation {
        Readiness::Ready => ReadinessDecision::Ready,
        Readiness::WaiterExited | Readiness::DeadlineExpired => ReadinessDecision::Failed,
        Readiness::Pending => ReadinessDecision::Wait,
    }
}

/// The daemon's response to a graceful stop request.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopRequest {
    /// The daemon accepted the request and is draining.
    Accepted,
    /// The request failed and the caller asked for forced recovery.
    FailedForce,
    /// The request failed without forced recovery.
    FailedGraceful,
}

/// What stop does after its graceful request.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopRequestDecision {
    /// Wait for the daemon to release the store.
    Drain,
    /// Signal the daemon.
    Force,
    /// Report that the graceful request failed.
    Fail,
}

/// Decide how to proceed after requesting a graceful stop.
pub fn stop_after_request(observation: StopRequest) -> StopRequestDecision {
    match observation {
        StopRequest::Accepted => StopRequestDecision::Drain,
        StopRequest::FailedForce => StopRequestDecision::Force,
        StopRequest::FailedGraceful => StopRequestDecision::Fail,
    }
}

/// What stop observes after unlinking stale admission files.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopProbeObservation {
    /// A daemon has published metadata and can be contacted.
    MetadataAvailable,
    /// The fenced store probe found an owner.
    StoreBusy,
    /// The fenced store probe found no owner.
    StoreFree,
    /// The store is free but its last managed owner has an exit waiter.
    StoreFreeWithOwner,
    /// The bounded wait expired while a daemon still owns the store.
    StoreBusyTimedOut,
}

/// What stop does after checking metadata or probing the store.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopProbeDecision {
    /// Ask the daemon for its launch and stop it.
    ContactDaemon,
    /// Wait for metadata or for the store to become free.
    Wait,
    /// Wait for the last store owner's exit waiter.
    WaitForWaiter,
    /// Report that no daemon is present.
    ReportAbsent,
    /// Report that a daemon is still holding the store.
    ReportStillRunning,
}

/// Decide how to proceed after the absent-daemon probe.
pub fn stop_after_probe(observation: StopProbeObservation) -> StopProbeDecision {
    match observation {
        StopProbeObservation::MetadataAvailable => StopProbeDecision::ContactDaemon,
        StopProbeObservation::StoreBusy => StopProbeDecision::Wait,
        StopProbeObservation::StoreFree => StopProbeDecision::ReportAbsent,
        StopProbeObservation::StoreFreeWithOwner => StopProbeDecision::WaitForWaiter,
        StopProbeObservation::StoreBusyTimedOut => StopProbeDecision::ReportStillRunning,
    }
}

/// What stop observes after signaling the daemon and checking for its exit.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopObservation {
    /// The daemon is still alive after the forced signal.
    StillRunning,
    /// The daemon exited, but never answered the launch request.
    ExitedWithoutLaunch,
    /// The daemon exited and the identified waiter is still alive.
    ExitedWaiterAlive,
    /// The daemon exited and the identified waiter is gone.
    ExitedWaiterGone,
}

/// The next stop action or result.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum StopDecision {
    /// Report that the daemon is still running.
    ReportStillRunning,
    /// Report that the daemon stopped, with an unconfirmed waiter notice.
    ReportStoppedUnconfirmed,
    /// Wait for the identified launch's waiter.
    WaitForWaiter,
    /// Report that both daemon and waiter have exited.
    ReportStopped,
}

/// Decide what stop can report after it checks daemon liveness.
pub fn stop_after_signal(observation: StopObservation) -> StopDecision {
    match observation {
        StopObservation::StillRunning => StopDecision::ReportStillRunning,
        StopObservation::ExitedWithoutLaunch => StopDecision::ReportStoppedUnconfirmed,
        StopObservation::ExitedWaiterAlive => StopDecision::WaitForWaiter,
        StopObservation::ExitedWaiterGone => StopDecision::ReportStopped,
    }
}

#[cfg(test)]
mod model;
