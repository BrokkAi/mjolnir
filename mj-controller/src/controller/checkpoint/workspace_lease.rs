use super::*;
use mj_core::activity::{IdleContext, WorkerReplacement};

// Preserve the existing upgrade handshake deadline for both connection owners.
const IDLE_WORKER_RESERVATION_TIMEOUT: Duration = Duration::from_secs(30);

/// An idle workspace operation holds the managed connection and a worker
/// barrier. Dropping this value disconnects and cancels the barrier; releasing
/// it resumes dispatch without claiming that an archive covers the journal.
pub struct IdleWorkspaceLease {
    pub(super) lease: ManagedSessionLease,
    pub(super) command_id: String,
    pub(super) harness: HarnessKind,
    replacement: WorkerReplacement,
    ready_cursor: RelayCursor,
    _worker_owner: crate::worker_lifecycle::WorkerPermit,
}

impl IdleWorkspaceLease {
    /// Reserve an idle worker without taking a busy turn's control channel.
    pub async fn acquire_for_upgrade(
        admission: &crate::recovery_gate::SessionAdmission,
        handle: &ManagedSessionHandle,
        harness: HarnessKind,
    ) -> Result<Option<Self>> {
        Self::acquire_for_replacement(
            admission,
            handle,
            harness,
            WorkerReplacement::AutomaticUpgrade,
        )
        .await
    }

    pub(in crate::controller) async fn acquire_for_replacement(
        admission: &crate::recovery_gate::SessionAdmission,
        handle: &ManagedSessionHandle,
        harness: HarnessKind,
        replacement: WorkerReplacement,
    ) -> Result<Option<Self>> {
        let worker_owner =
            crate::worker_lifecycle::WorkerPermit::acquire(handle.session_id(), admission)?;
        tokio::time::timeout(IDLE_WORKER_RESERVATION_TIMEOUT, async {
            let Some(mut lease) = handle
                .lease_idle_connection(harness, replacement, admission)
                .await?
            else {
                return Ok(None);
            };
            let Some((command_id, ready_cursor)) =
                Self::reserve_connection_for_upgrade(lease.connection_mut(), harness, replacement)
                    .await?
            else {
                // A legacy bootstrap may already hold BeginCheckpoint.
                // Disconnect on deferral so the worker cancels that barrier.
                return Ok(None);
            };
            Ok(Some(Self {
                lease,
                command_id,
                harness,
                replacement,
                ready_cursor,
                _worker_owner: worker_owner,
            }))
        })
        .await
        .context("idle worker reservation timed out; worker was left running")?
    }

    /// The same atomic idle/barrier handshake for managed and recovery connections.
    pub(in crate::controller) async fn reserve_connection_for_upgrade(
        connection: &mut StandaloneSession,
        harness: HarnessKind,
        replacement: WorkerReplacement,
    ) -> Result<Option<(String, RelayCursor)>> {
        tokio::time::timeout(IDLE_WORKER_RESERVATION_TIMEOUT, async {
            let context = IdleContext::new(harness, replacement);
            if !connection
                .operational()
                .idle_for(&context, mj_core::clock::epoch_millis())
                .is_idle()
            {
                return Ok(None);
            }
            let command_id = new_command_id("worker-upgrade")?;
            let protocol = connection.protocol_version();
            let operational = connection.operational();
            let preparation_failed = operational.harness_preparation_failed();
            let legacy_goal = (21..mj_core::relay::RELAY_IDLE_GOAL_INTENT_PROTOCOL)
                .contains(&protocol)
                && operational.facts().goal_active;
            if !preparation_failed && protocol >= 21 && !legacy_goal {
                if !connection.reserve_idle(command_id.clone()).await? {
                    return Ok(None);
                }
            } else {
                // Old ReserveIdle predicates refuse a saved goal even when no
                // work is running. Bootstrap with observed idle and a dispatch
                // barrier, not an atomic idle reservation. Failed preparation
                // also uses this path. Recheck work and the cut before swapping.
                connection
                    .submit(
                        command_id.clone(),
                        RelayCommand::BeginCheckpoint {
                            reason: Some("idle worker replacement".into()),
                            preserves_uncertain_steering: protocol
                                >= mj_core::relay::RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL,
                        },
                    )
                    .await?;
            }
            loop {
                let snapshot = connection.sync().await?;
                let ready = checkpoint_barrier_is_ready(&snapshot, &command_id);
                let ready_cursor = if ready {
                    let cursor = snapshot
                        .operational
                        .checkpoint_ready
                        .clone()
                        .context("idle worker barrier lacks its ready cursor")?;
                    if let Err(error) =
                        validate_checkpoint_barrier_snapshot(&snapshot, &command_id, &cursor)
                    {
                        if error.is::<CheckpointDeferred>() {
                            return Ok(None);
                        }
                        return Err(error);
                    }
                    Some(cursor)
                } else {
                    None
                };
                if !snapshot
                    .operational
                    .idle_for(&context.holding_barrier(), mj_core::clock::epoch_millis())
                    .is_idle()
                {
                    // Dropping the connection releases the barrier even if its
                    // acknowledgement was lost. No worker is stopped.
                    return Ok(None);
                }
                if let Some(ready_cursor) = ready_cursor {
                    // An accepted BeginCheckpoint has the same identity as
                    // ReserveIdle's barrier. Confirm it without the old goal
                    // predicate, while still checking private reviewer work.
                    // The pending/active barrier prevents new reviewer admission.
                    if legacy_goal
                        && !preparation_failed
                        && !connection.reserve_idle(command_id.clone()).await?
                    {
                        // Disconnect so the worker cancels the accepted barrier.
                        return Ok(None);
                    }
                    return Ok(Some((command_id, ready_cursor)));
                }
                tokio::time::sleep(Duration::from_millis(25)).await;
            }
        })
        .await
        .context("idle worker reservation timed out; worker was left running")?
    }

    pub(in crate::controller) fn protocol_version(&mut self) -> u32 {
        self.lease.connection_mut().protocol_version()
    }

    pub(in crate::controller) async fn verify_for_upgrade(&mut self) -> Result<bool> {
        Ok(self.reserved_snapshot().await?.is_some())
    }

    pub(in crate::controller) async fn reserved_snapshot(
        &mut self,
    ) -> Result<Option<ManagedSessionSnapshot>> {
        Self::verify_reserved_snapshot(
            self.lease.connection_mut(),
            self.harness,
            self.replacement,
            &self.command_id,
            &self.ready_cursor,
        )
        .await
    }

    pub(in crate::controller) async fn verify_reserved_connection(
        connection: &mut StandaloneSession,
        harness: HarnessKind,
        replacement: WorkerReplacement,
        command_id: &str,
        ready_cursor: &RelayCursor,
    ) -> Result<bool> {
        Ok(Self::verify_reserved_snapshot(
            connection,
            harness,
            replacement,
            command_id,
            ready_cursor,
        )
        .await?
        .is_some())
    }

    async fn verify_reserved_snapshot(
        connection: &mut StandaloneSession,
        harness: HarnessKind,
        replacement: WorkerReplacement,
        command_id: &str,
        ready_cursor: &RelayCursor,
    ) -> Result<Option<ManagedSessionSnapshot>> {
        let mut snapshot = connection.sync().await?;
        if !checkpoint_barrier_is_ready(&snapshot, command_id)
            || snapshot.operational.checkpoint_ready.as_ref() != Some(ready_cursor)
        {
            return Ok(None);
        }
        if let Err(error) =
            validate_checkpoint_barrier_snapshot(&snapshot, command_id, ready_cursor)
        {
            if error.is::<CheckpointDeferred>() {
                return Ok(None);
            }
            return Err(error);
        }
        let idle = snapshot
            .operational
            .idle_for(
                &IdleContext::new(harness, replacement).holding_barrier(),
                mj_core::clock::epoch_millis(),
            )
            .is_idle();
        // The caller reads the worker's facts, not the barrier that holds them.
        snapshot.operational.checkpoint_barrier = None;
        Ok(idle.then_some(snapshot))
    }

    pub(in crate::controller) fn finish_replacement(mut self, connection: StandaloneSession) {
        self.lease.replace_connection(connection);
        self.lease.release();
    }

    pub async fn acquire(
        admission: &crate::recovery_gate::SessionAdmission,
        handle: &ManagedSessionHandle,
        harness: HarnessKind,
    ) -> Result<Self> {
        let worker_owner =
            crate::worker_lifecycle::WorkerPermit::acquire(handle.session_id(), admission)?;
        tokio::time::timeout(Duration::from_secs(30), async {
            let mut lease = handle.lease_connection(admission).await?;
            let snapshot = lease.connection_mut().sync().await?;
            ensure!(
                snapshot
                    .operational
                    .idle_for(
                        &IdleContext::new(harness, WorkerReplacement::Other),
                        mj_core::clock::epoch_millis(),
                    )
                    .is_idle(),
                "session must be live and idle with no queued or background work"
            );
            let command_id = new_command_id("workspace-write")?;
            let preserves_uncertain_steering = lease.connection_mut().protocol_version()
                >= mj_core::relay::RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL;
            lease
                .connection_mut()
                .submit(
                    command_id.clone(),
                    RelayCommand::BeginCheckpoint {
                        reason: Some("API workspace file write".into()),
                        preserves_uncertain_steering,
                    },
                )
                .await?;
            loop {
                let snapshot = lease.connection_mut().sync().await?;
                if checkpoint_barrier_is_ready(&snapshot, &command_id) {
                    let ready_cursor = snapshot
                        .operational
                        .checkpoint_ready
                        .clone()
                        .context("file write barrier lacks its ready cursor")?;
                    let mut operation = Self {
                        lease,
                        command_id,
                        harness,
                        replacement: WorkerReplacement::Other,
                        ready_cursor,
                        _worker_owner: worker_owner,
                    };
                    operation.verify().await?;
                    return Ok(operation);
                }
                // The bare flag misses a turn or a tool the projection has
                // not caught up with. The lease already holds the barrier, so
                // ask whether anything *else* is running.
                ensure!(
                    !mj_core::activity::has_work_in_flight_at(
                        &snapshot.operational.facts(),
                        mj_core::clock::epoch_millis()
                    ),
                    "session started work before the file barrier was ready"
                );
                tokio::time::sleep(Duration::from_millis(25)).await;
            }
        })
        .await
        .context("session did not become available for a file write within 30 seconds")?
    }

    pub async fn verify(&mut self) -> Result<()> {
        let snapshot = self.lease.connection_mut().sync().await?;
        validate_checkpoint_barrier_snapshot(&snapshot, &self.command_id, &self.ready_cursor)?;
        // Commands may queue behind this barrier, but cannot begin until it
        // releases. Their arrival does not invalidate an in-progress write.
        let context = IdleContext::new(self.harness, WorkerReplacement::Other)
            .holding_barrier()
            .tolerating_queued_prompts();
        ensure!(
            snapshot
                .operational
                .idle_for(&context, mj_core::clock::epoch_millis())
                .is_idle(),
            "session is no longer idle for the file write"
        );
        Ok(())
    }

    pub async fn release(mut self) -> Result<()> {
        tokio::time::timeout(Duration::from_secs(30), async {
            self.lease
                .connection_mut()
                .submit(
                    new_command_id("workspace-release")?,
                    RelayCommand::ReleaseCheckpoint {
                        barrier_command_id: self.command_id.clone(),
                    },
                )
                .await?;
            loop {
                let snapshot = self.lease.connection_mut().sync().await?;
                if snapshot.operational.checkpoint_barrier.as_deref() != Some(&self.command_id) {
                    return Ok::<_, anyhow::Error>(());
                }
                tokio::time::sleep(Duration::from_millis(25)).await;
            }
        })
        .await
        .context("release file write barrier timed out")??;
        self.lease.release();
        Ok(())
    }
}

pub(super) fn checkpoint_barrier_is_ready(
    snapshot: &ManagedSessionSnapshot,
    command_id: &str,
) -> bool {
    snapshot.operational.checkpoint_barrier.as_deref() == Some(command_id)
        && snapshot.operational.checkpoint_ready.is_some()
}
