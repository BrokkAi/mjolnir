use super::*;

#[derive(Debug, Clone)]
pub struct CheckpointArtifact {
    pub metadata: CheckpointMetadata,
    pub native_session_id: String,
    /// Digest paired with `metadata.event_frontier` at the relay barrier.
    pub event_frontier_digest: String,
    /// True when `metadata.archive_path` lives on the source target for direct
    /// Move streaming rather than installed in daemon `sessions/`.
    pub on_source_target: bool,
    /// Archive manifest returned by the target worker at export time.
    pub manifest: Option<mj_core::archive::ArchiveManifest>,
    /// Queued prompts and pending mail captured at the barrier cut.
    pub captured_queue: Option<(
        Vec<mj_core::archive::CanonicalQueuedPrompt>,
        Option<mj_core::archive::CanonicalMailbox>,
        Option<mj_core::archive::CanonicalUncertainSteering>,
    )>,
}

/// The relay connection one lifecycle operation talks to.
///
/// A managed operation borrows the session actor's own connection instead of
/// opening a competing one. Exclusivity is only needed while a checkpoint
/// latches its projection at the barrier's ready cursor; `end_latch` hands the
/// connection back so the dashboard keeps syncing and submitting while the
/// archive exports and transfers.
pub(in crate::controller) enum ControllerRelayLease {
    Managed {
        handle: ManagedSessionHandle,
        lease: Option<ManagedSessionLease>,
    },
    Standalone(StandaloneSession),
}

/// Close the old cut before trusting stop records read after it.
pub(in crate::controller) async fn close_checkpoint_barrier(
    connection: &mut StandaloneSession,
    expected_barrier: Option<&str>,
) -> Result<(ManagedSessionSnapshot, bool)> {
    let mut snapshot = connection.sync().await?;
    let barrier = snapshot.operational.checkpoint_barrier.clone();
    let matching = barrier
        .as_deref()
        .filter(|id| expected_barrier.is_none_or(|expected| *id == expected));
    if let Some(id) = matching {
        connection
            .submit(
                new_command_id("abandon-cut")?,
                RelayCommand::ReleaseCheckpoint {
                    barrier_command_id: id.to_owned(),
                },
            )
            .await?;
        snapshot = connection.sync().await?;
        let closed = match expected_barrier {
            Some(expected) => snapshot.operational.checkpoint_barrier.as_deref() != Some(expected),
            None => snapshot.operational.checkpoint_barrier.is_none(),
        };
        return Ok((snapshot, closed));
    }
    Ok((snapshot, true))
}

impl ControllerRelayLease {
    /// The exclusively held connection. Only a latch phase, or an operation
    /// that deliberately holds its lease to the end, may use this.
    pub(in crate::controller) fn connection_mut(&mut self) -> &mut StandaloneSession {
        match self {
            Self::Managed { lease, .. } => lease
                .as_mut()
                .expect("checkpoint latch has already returned its connection")
                .connection_mut(),
            Self::Standalone(connection) => connection,
        }
    }

    pub async fn submit(&mut self, command_id: String, command: RelayCommand) -> Result<u64> {
        match self {
            Self::Managed {
                lease: Some(lease), ..
            } => lease.connection_mut().submit(command_id, command).await,
            Self::Managed { handle, .. } => handle.submit(command_id, command).await,
            Self::Standalone(connection) => connection.submit(command_id, command).await,
        }
    }

    pub(in crate::controller) async fn sync_snapshot(&mut self) -> Result<ManagedSessionSnapshot> {
        match self {
            Self::Managed {
                lease: Some(lease), ..
            } => lease.connection_mut().sync().await,
            Self::Managed { handle, .. } => {
                handle.sync_now().await?;
                handle
                    .view()
                    .snapshot
                    .context("managed session has no snapshot")
            }
            Self::Standalone(connection) => connection.sync().await,
        }
    }

    /// Swap the proxy after the worker process behind it was restarted.
    pub(in crate::controller) fn replace_connection(&mut self, connection: StandaloneSession) {
        match self {
            Self::Managed {
                lease: Some(lease), ..
            } => lease.replace_connection(connection),
            Self::Standalone(existing) => *existing = connection,
            Self::Managed { lease: None, .. } => {
                *self = Self::Standalone(connection);
            }
        }
    }

    /// Return the connection to its session actor now that the projection is
    /// latched. Releasing keeps the connection alive, so the relay barrier it
    /// opened stays open. Idempotent.
    pub(in crate::controller) fn end_latch(&mut self) {
        if let Self::Managed { lease, .. } = self
            && let Some(lease) = lease.take()
        {
            lease.release();
        }
    }

    /// Abandon a checkpoint barrier this controller can no longer complete.
    ///
    /// A relay barrier belongs to the connection that opened it and only a
    /// disconnect cancels it (`cancel_checkpoint_barrier_on_disconnect`).
    /// Completing it instead would advance the relay's recovery floor past
    /// history that no verified checkpoint covers, so reclaim the connection
    /// and drop it: the worker cancels the barrier and resumes dispatch.
    pub(in crate::controller) async fn cancel_abandoned_barrier(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
    ) -> Result<()> {
        let Self::Managed { handle, lease } = self else {
            // A standalone connection is dropped with this value, which the
            // worker sees as the same disconnect.
            return Ok(());
        };
        match lease.take() {
            Some(lease) => drop(lease),
            None => {
                drop(handle.lease_connection(admission).await?);
            }
        }
        Ok(())
    }

    /// Confirm that a timed-out cut can no longer admit a stop request.
    pub(in crate::controller) async fn confirm_barrier_closed(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        barrier_command_id: &str,
    ) -> Result<bool> {
        if !matches!(self, Self::Managed { .. }) {
            return Ok(false);
        }
        self.cancel_abandoned_barrier(admission).await?;
        let Self::Managed { handle, lease } = self else {
            unreachable!("managed lease checked above")
        };
        let mut fresh = handle.lease_connection(admission).await?;
        let result = close_checkpoint_barrier(fresh.connection_mut(), Some(barrier_command_id))
            .await
            .map(|(_, closed)| closed);
        if result.is_ok() {
            *lease = Some(fresh);
        }
        result
    }

    pub(in crate::controller) fn release(self) {
        if let Self::Managed {
            lease: Some(lease), ..
        } = self
        {
            lease.release();
        }
    }
}

/// Whether a checkpoint keeps its exclusive connection after latching.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(in crate::controller) enum LatchExclusivity {
    /// Close seals the relay at the exact latched cursor, so nothing else may
    /// reach the relay between the barrier and its Close command.
    Interrupt,
    /// A quota Move preserves the active goal but defers for all new work.
    Quota,
}

impl LatchExclusivity {
    pub(in crate::controller) fn close_purpose(self) -> Option<mj_core::activity::MovePurpose> {
        match self {
            Self::Quota => Some(mj_core::activity::MovePurpose::QuotaRetry),
            _ => None,
        }
    }
}

/// Whether a latched checkpoint must export a fresh archive.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(in crate::controller) enum CheckpointExportPolicy {
    /// Save conversation and repository identity without workspace Git state.
    HistoryOnly,
    /// Explicit suspend of an independent managed clone.
    OriginDelta,
    /// Explicit suspend of a raw Git checkout.
    OriginDeltaRaw,
    /// Explicit suspend of a history-cutoff session.
    OriginDeltaCutoff,
    /// Export session state and repository metadata; the lifecycle intent owns
    /// this handoff separately from the full recovery checkpoint.
    SessionHandoff,
    /// Keep the installed archive when the latched projection holds the same
    /// session content. Relay bookkeeping (the checkpoint commands themselves)
    /// always moves the event frontier, so only content can decide this.
    ReuseUnchangedArchive,
}
