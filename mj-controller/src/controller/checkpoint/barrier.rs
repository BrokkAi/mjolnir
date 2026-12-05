use super::*;

#[derive(Debug)]
pub struct SuspendActorUnavailable;
impl std::fmt::Display for SuspendActorUnavailable {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("session actor is unavailable")
    }
}
impl std::error::Error for SuspendActorUnavailable {}

/// An exclusive worker connection holding the suspend barrier. Dropping it
/// disconnects the lease and cancels any abandoned worker barrier.
pub struct SuspendRelayReservation {
    pub(in crate::controller) lease: ControllerRelayLease,
    pub(in crate::controller) barrier_command_id: String,
}

impl SuspendRelayReservation {
    pub async fn check_actor_idle(&mut self) -> Result<()> {
        if let ControllerRelayLease::Managed {
            handle,
            lease: Some(lease),
        } = &mut self.lease
        {
            let lease_id = lease
                .lease_id
                .context("suspend lease is no longer active")?;
            handle.check_suspend_lease_idle(lease_id).await?;
        }
        Ok(())
    }

    pub async fn commit_actor_closing(&mut self) -> Result<()> {
        if let ControllerRelayLease::Managed {
            handle,
            lease: Some(lease),
        } = &mut self.lease
        {
            let lease_id = lease
                .lease_id
                .context("suspend lease is no longer active")?;
            handle.commit_suspend_lease_closing(lease_id).await?;
        }
        Ok(())
    }

    pub async fn cancel(
        mut self,
        admission: &crate::recovery_gate::SessionAdmission,
    ) -> Result<()> {
        self.lease.cancel_abandoned_barrier(admission).await
    }
}

pub async fn reserve_suspend_idle(
    admission: &crate::recovery_gate::SessionAdmission,
    manager: &SessionManagerControl,
    session_id: &str,
    disconnected: bool,
) -> Result<SuspendRelayReservation> {
    let handle = if disconnected {
        manager.session(session_id.to_owned()).await
    } else {
        manager
            .wait_for_session(session_id, Duration::from_secs(5))
            .await
    }
    .map_err(|error| anyhow::Error::new(SuspendActorUnavailable).context(error))?;
    let mut lease = handle.lease_connection(admission).await?;
    if lease.connection_mut().protocol_version() < mj_core::relay::RELAY_ATOMIC_SUSPEND_PROTOCOL {
        lease.release();
        return Err(mj_core::refusal::Refusal::precondition("cannot suspend atomically: worker predates atomic suspend refusal; restart or upgrade the worker, or pass --interrupt").into());
    }
    let command_id = new_command_id("suspend-barrier")?;
    match lease
        .connection_mut()
        .reserve_suspend_idle(command_id.clone())
        .await
    {
        Ok(Ok(_)) => Ok(SuspendRelayReservation {
            lease: ControllerRelayLease::Managed {
                handle,
                lease: Some(lease),
            },
            barrier_command_id: command_id,
        }),
        Ok(Err(reason)) => {
            lease.release();
            Err(mj_core::refusal::Refusal::precondition(format!(
                "cannot suspend: {reason}; retry later or pass --interrupt"
            ))
            .into())
        }
        Err(error) => Err(error),
    }
}

pub(in crate::controller) async fn connect_checkpoint_relay(
    admission: &crate::recovery_gate::SessionAdmission,
    session_id: &str,
    manager: Option<&SessionManagerControl>,
    reconnect: &targets::CommandSpec,
    project_memory: Option<crate::session_manager::ProjectMemorySyncTarget>,
) -> Result<ControllerRelayLease> {
    if let Some(manager) = manager {
        let handle = manager
            .wait_for_session(session_id, Duration::from_secs(5))
            .await
            .map_err(|error| anyhow::Error::new(SuspendActorUnavailable).context(error))?;
        let mut lease = handle.lease_connection(admission).await?;
        lease
            .connection_mut()
            .set_project_memory_target(project_memory);
        Ok(ControllerRelayLease::Managed {
            handle,
            lease: Some(lease),
        })
    } else {
        let target = crate::session_manager::RelaySessionTarget {
            session_id: session_id.to_owned(),
            spec: reconnect.clone(),
            worker_recovery: None,
            project_memory,
        };
        Ok(ControllerRelayLease::Standalone(
            StandaloneSession::connect(&target).await?,
        ))
    }
}

pub(in crate::controller) async fn adopt_restarted_checkpoint_relay(
    admission: &crate::recovery_gate::SessionAdmission,
    session_id: &str,
    manager: Option<&SessionManagerControl>,
    connection: StandaloneSession,
) -> Result<ControllerRelayLease> {
    let Some(manager) = manager else {
        return Ok(ControllerRelayLease::Standalone(connection));
    };
    let handle = manager
        .wait_for_session(session_id, Duration::from_secs(5))
        .await?;
    match handle.lease_connection(admission).await {
        Ok(mut lease) => {
            lease.replace_connection(connection);
            Ok(ControllerRelayLease::Managed {
                handle,
                lease: Some(lease),
            })
        }
        Err(error) => {
            tracing::warn!(
                session_id,
                "session actor could not lease after worker restart; using the restarted proxy: {error:#}"
            );
            Ok(ControllerRelayLease::Standalone(connection))
        }
    }
}

/// What waiting for a barrier does while the session is working.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(in crate::controller) enum BarrierBusyPolicy {
    DeferQuotaMove,
    /// Request non-steering cancellation and wait for the turn to settle.
    /// Close may interrupt work, but only an unresponsive or incompatible
    /// worker needs restart recovery.
    InterruptWhileRunning,
}

impl BarrierBusyPolicy {
    pub(super) fn of(exclusivity: LatchExclusivity) -> Self {
        match exclusivity {
            LatchExclusivity::Quota => Self::DeferQuotaMove,
            LatchExclusivity::Interrupt => Self::InterruptWhileRunning,
        }
    }
}

/// Open the close barrier and check the same idle predicate on both sides.
pub(in crate::controller) async fn begin_close_barrier(
    admission: &crate::recovery_gate::SessionAdmission,
    relay: &mut ControllerRelayLease,
    session_id: &str,
    harness: HarnessKind,
    exclusivity: LatchExclusivity,
    timeout: Duration,
    operation_id: Option<&str>,
) -> Result<(ManagedSessionSnapshot, String)> {
    let mut quota_recovery = None;
    if let Some(purpose) = exclusivity.close_purpose() {
        let snapshot = relay.connection_mut().sync().await?;
        if !snapshot.operational.safe_to_move(harness, purpose) {
            relay.end_latch();
            return Err(CheckpointDeferred::harness_busy().into());
        }
        if exclusivity == LatchExclusivity::Quota {
            quota_recovery = Some(quota_move_recovery(&snapshot.operational)?.clone());
        }
    }
    let command_id = new_command_id("checkpoint")?;
    if let Some(operation_id) = operation_id {
        crate::database::correlate_checkpoint_barrier(session_id, operation_id, &command_id)?;
    }
    let connection = relay.connection_mut();
    let preserves_uncertain_steering = connection.protocol_version()
        >= mj_core::relay::RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL;
    connection
        .submit(
            command_id.clone(),
            RelayCommand::BeginCheckpoint {
                reason: Some("controller checkpoint".into()),
                preserves_uncertain_steering,
            },
        )
        .await?;
    let snapshot = wait_for_checkpoint_barrier(
        connection,
        session_id,
        &command_id,
        timeout,
        BarrierBusyPolicy::of(exclusivity),
        harness,
    )
    .await?;
    if let Some(purpose) = exclusivity.close_purpose() {
        let mut operational = snapshot.operational.clone();
        operational.checkpoint_barrier = None;
        if !operational.safe_to_move(harness, purpose) {
            return Err(CheckpointDeferred::harness_busy().into());
        }
    }
    if let Some(expected) = &quota_recovery
        && let Err(error) = validate_quota_move_recovery(expected, &snapshot.operational)
    {
        relay.cancel_abandoned_barrier(admission).await?;
        return Err(error);
    }
    Ok((snapshot, command_id))
}

fn validate_quota_move_recovery(
    expected: &mj_core::continuation::QuotaRecovery,
    operational: &mj_core::relay::RelayOperationalState,
) -> Result<()> {
    ensure!(
        quota_move_recovery(operational).ok() == Some(expected),
        "quota Move recovery changed before source close"
    );
    Ok(())
}

fn quota_move_recovery(
    operational: &mj_core::relay::RelayOperationalState,
) -> Result<&mj_core::continuation::QuotaRecovery> {
    let continuation = &operational.continuation;
    let recovery = continuation
        .quota_recovery
        .as_ref()
        .context("quota Move recovery was superseded")?;
    ensure!(
        !continuation.quota_suppressed
            && !recovery.submitted
            && continuation.user_command_id.as_deref() == Some(recovery.user_command_id.as_str())
            && continuation.completed_command_id.as_deref()
                == Some(recovery.completed_command_id.as_str()),
        "quota Move recovery was superseded"
    );
    Ok(recovery)
}

#[cfg(test)]
mod quota_tests {
    use super::*;

    #[test]
    fn quota_recovery_must_still_identify_the_same_turn_after_the_barrier() {
        let root = tempfile::tempdir().unwrap();
        let relay = mj_worker::relay::DurableRelay::open(root.path(), "quota-cut", "test").unwrap();
        let mut operational = relay.operational_state();
        operational.continuation.user_command_id = Some("prompt".into());
        operational.continuation.completed_command_id = Some("turn".into());
        let expected = mj_core::continuation::QuotaRecovery {
            user_command_id: "prompt".into(),
            completed_command_id: "turn".into(),
            profile_id: "profile".into(),
            reset_at_ms: None,
            retry_at_ms: None,
            notice: "retry".into(),
            submitted: false,
        };
        operational.continuation.quota_recovery = Some(expected.clone());
        validate_quota_move_recovery(&expected, &operational).unwrap();
        operational
            .continuation
            .quota_recovery
            .as_mut()
            .unwrap()
            .profile_id = "new-profile".into();
        assert!(validate_quota_move_recovery(&expected, &operational).is_err());
        operational.continuation.quota_recovery = Some(expected.clone());
        operational.continuation.quota_suppressed = true;
        assert!(validate_quota_move_recovery(&expected, &operational).is_err());
    }
}

pub(in crate::controller) async fn wait_for_checkpoint_barrier(
    relay: &mut StandaloneSession,
    session_id: &str,
    command_id: &str,
    timeout: Duration,
    busy: BarrierBusyPolicy,
    harness: HarnessKind,
) -> Result<ManagedSessionSnapshot> {
    let deadline = tokio::time::Instant::now() + timeout;
    let mut cancel_submitted = false;
    let mut cancel_deadline = None;
    let mut cancel_started_at: Option<Instant> = None;
    loop {
        let snapshot = relay.sync().await?;
        if busy == BarrierBusyPolicy::DeferQuotaMove {
            let mut operational = snapshot.operational.clone();
            operational.checkpoint_barrier = None;
            if !operational.safe_to_move(harness, mj_core::activity::MovePurpose::QuotaRetry) {
                return Err(CheckpointDeferred::harness_busy().into());
            }
        }
        if checkpoint_barrier_is_ready(&snapshot, command_id) {
            if let Some(started_at) = cancel_started_at {
                tracing::info!(
                    session_id,
                    barrier_command_id = command_id,
                    cancellation_ms = started_at.elapsed().as_millis() as u64,
                    "active turn cancellation settled before checkpoint barrier"
                );
            }
            return Ok(snapshot);
        }
        // A turn the execution flag has not caught up with still has to be
        // cancelled, so this asks the shared state rather than the flag.
        if busy == BarrierBusyPolicy::InterruptWhileRunning
            && snapshot.operational.activity_state().is_working()
            && !cancel_submitted
        {
            let cancel_command_id = new_command_id("checkpoint-cancel-turn")?;
            match relay
                .submit(cancel_command_id, RelayCommand::CancelTurn)
                .await
            {
                Ok(_) => {
                    cancel_submitted = true;
                    cancel_started_at = Some(Instant::now());
                    cancel_deadline = Some(tokio::time::Instant::now() + CHECKPOINT_CANCEL_TIMEOUT);
                    tracing::info!(
                        session_id,
                        barrier_command_id = command_id,
                        "requested active turn cancellation before checkpoint barrier"
                    );
                }
                Err(error) if checkpoint_cancel_turn_needs_worker_restart(&error) => {
                    return Err(error.context(
                        CheckpointBarrierUnreachable::cancel_turn_unavailable(
                            command_id,
                            relay.protocol_version(),
                        ),
                    ));
                }
                Err(error) if worker_connect_needs_restart(&error) => {
                    return Err(error.context(
                        CheckpointBarrierUnreachable::cancel_turn_unreachable(command_id),
                    ));
                }
                Err(error) => {
                    // The turn can finish between the status sync and this
                    // submit. If the barrier won that race, continue from its
                    // durable ready state; otherwise preserve the rejection.
                    if let Ok(snapshot) = relay.sync().await
                        && checkpoint_barrier_is_ready(&snapshot, command_id)
                    {
                        tracing::info!(
                            session_id,
                            barrier_command_id = command_id,
                            "active turn settled while submitting checkpoint cancellation"
                        );
                        return Ok(snapshot);
                    }
                    return Err(error.context("cancel active ACP turn before checkpoint barrier"));
                }
            }
            continue;
        }
        let out_of_time = tokio::time::Instant::now() >= cancel_deadline.unwrap_or(deadline);
        if let Some(error) = checkpoint_barrier_wait_ended(
            &snapshot,
            command_id,
            busy,
            harness,
            out_of_time,
            cancel_submitted,
        ) {
            return Err(error);
        }
        tokio::time::sleep(std::time::Duration::from_millis(100)).await;
    }
}

/// Why one sync of a barrier that is not ready yet ends the wait, or `None` to
/// keep waiting.
///
/// The deadline means "wedged": it restarts the worker only after a close has
/// already requested cancellation and the turn still has not settled. A
/// checkpoint that can try again later defers as soon as it sees work. "Work"
/// is the shared predicate, not the bare execution flag: a stale projection
/// can report `Idle` while a harness turn or a foreground tool is still live,
/// and treating that as wedged would restart the worker under it.
pub(super) fn checkpoint_barrier_wait_ended(
    snapshot: &ManagedSessionSnapshot,
    command_id: &str,
    busy: BarrierBusyPolicy,
    harness: HarnessKind,
    out_of_time: bool,
    cancel_submitted: bool,
) -> Option<anyhow::Error> {
    if snapshot.operational.execution == RelayExecutionState::Closed {
        return Some(CheckpointBarrierUnreachable::runtime_stopped().into());
    }
    if busy == BarrierBusyPolicy::DeferQuotaMove {
        let mut operational = snapshot.operational.clone();
        operational.checkpoint_barrier = None;
        if !operational.safe_to_move(harness, mj_core::activity::MovePurpose::QuotaRetry) {
            return Some(CheckpointDeferred::harness_busy().into());
        }
        return out_of_time.then(|| CheckpointBarrierUnreachable::not_admitted(command_id).into());
    }
    // Close already asked to interrupt the active turn, so only a turn that
    // never settles after cancellation reaches the restart path.
    if snapshot.operational.activity_state().is_working() {
        return (out_of_time && cancel_submitted)
            .then(|| CheckpointBarrierUnreachable::cancel_timed_out(command_id).into());
    }
    out_of_time.then(|| CheckpointBarrierUnreachable::not_admitted(command_id).into())
}

/// The ACP runtime never admitted a checkpoint barrier: it stopped first, or it
/// never reached the barrier before the deadline.
///
/// [`wait_for_checkpoint_barrier`] is the only producer, and the retry decision
/// downcasts for this marker rather than reading the message, so rewording a
/// diagnostic cannot silently disable the restart-and-retry path.
#[derive(Debug)]
pub(super) struct CheckpointBarrierUnreachable(pub(super) String);

impl CheckpointBarrierUnreachable {
    pub(super) fn runtime_stopped() -> Self {
        Self("ACP runtime stopped before reaching the checkpoint barrier".to_owned())
    }

    pub(super) fn not_admitted(command_id: &str) -> Self {
        Self(format!(
            "ACP relay did not reach checkpoint barrier {command_id}"
        ))
    }

    pub(super) fn cancel_timed_out(command_id: &str) -> Self {
        Self(format!(
            "active ACP turn did not settle after cancellation before checkpoint barrier {command_id}"
        ))
    }

    pub(super) fn cancel_turn_unavailable(command_id: &str, protocol_version: u32) -> Self {
        Self(format!(
            "worker protocol {protocol_version} cannot cancel the active ACP turn before checkpoint barrier {command_id} (requires protocol {})",
            RelayCommand::CancelTurn.minimum_protocol(),
        ))
    }

    pub(super) fn cancel_turn_unreachable(command_id: &str) -> Self {
        Self(format!(
            "worker transport became unavailable while cancelling the active ACP turn before checkpoint barrier {command_id}"
        ))
    }
}

impl std::fmt::Display for CheckpointBarrierUnreachable {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.0)
    }
}

impl std::error::Error for CheckpointBarrierUnreachable {}

pub(super) fn checkpoint_barrier_needs_worker_restart(error: &anyhow::Error) -> bool {
    error
        .downcast_ref::<CheckpointBarrierUnreachable>()
        .is_some()
}

/// A worker that cannot decode `CancelTurn` needs to be replaced before the
/// close can retry the checkpoint with cancellation available. The relay client
/// refuses the command for an older worker with the same code the worker uses.
pub(super) fn checkpoint_cancel_turn_needs_worker_restart(error: &anyhow::Error) -> bool {
    error.chain().any(|cause| {
        let Some(rejected) = cause.downcast_ref::<RelayRejected>() else {
            return false;
        };
        rejected.0.code == mj_core::relay::RelayErrorCode::IncompatibleProtocol
    })
}

/// The session was working, so this checkpoint did not run. Nothing is wrong
/// with the session, the target, or the last archive.
///
/// A busy session is the normal state of a session someone is using, including
/// one working through a turn the harness started on its own after a
/// background command. Treating that as a checkpoint failure would restart the
/// worker, record a failure against the session, and back the next attempt off
/// for hours. Callers that can try again later defer instead; the same work is
/// copied at the next idle observation.
#[derive(Debug)]
pub struct CheckpointDeferred(String);

impl CheckpointDeferred {
    pub fn harness_busy() -> Self {
        Self("the agent is working; try again when it is idle".to_owned())
    }

    /// An automatic close keeps sub-agents, and the container it would
    /// recreate still holds one.
    pub fn sub_agents_in_container() -> Self {
        Self(
            "a sub-agent still has its worker in this container; try again once it has stopped"
                .to_owned(),
        )
    }

    pub(super) fn harness_turn_during_capture() -> Self {
        Self(
            "the agent started a turn of its own while target state was captured, so this checkpoint was deferred"
                .to_owned(),
        )
    }
}

impl From<mj_core::activity::CheckpointWait> for CheckpointDeferred {
    fn from(wait: mj_core::activity::CheckpointWait) -> Self {
        match wait {
            mj_core::activity::CheckpointWait::SteeringSettling => {
                Self("steering delivery is still settling".to_owned())
            }
            mj_core::activity::CheckpointWait::ProviderWork(reason) => Self(reason.to_owned()),
            mj_core::activity::CheckpointWait::WorkInFlight => Self::harness_busy(),
        }
    }
}

impl std::fmt::Display for CheckpointDeferred {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str(&self.0)
    }
}

impl std::error::Error for CheckpointDeferred {}

/// Whether a failed checkpoint only means the session was busy.
///
/// The marker is carried by the error, not by its text. It may be the root
/// error or attached with `context`, and callers wrap checkpoint errors in
/// further context. `anyhow`'s own downcast walks every context layer;
/// `chain()` does not expose a context value, so it must not be used here.
pub fn checkpoint_was_deferred(error: &anyhow::Error) -> bool {
    error.downcast_ref::<CheckpointDeferred>().is_some()
}
