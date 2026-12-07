//! A child owns its conversation and worker, while its parent owns the workspace.

use super::*;
use crate::controller::checkpoint::{
    BarrierBusyPolicy, BarrierRecoveryOutcome, CHECKPOINT_BARRIER_TIMEOUT,
    CHECKPOINT_BARRIER_TIMEOUT_AFTER_RESTART, ControllerRelayLease,
    adopt_restarted_checkpoint_relay, connect_checkpoint_relay, wait_for_checkpoint_barrier,
};
use crate::controller::worker_binary::{WorkerRecovery, worker_recovery};

impl Controller {
    /// Persist the child's final relay events before removing its private
    /// worker state. No repository or native-session archive is needed: a
    /// closed child is not resumed independently of its parent.
    pub async fn suspend_subagent_controlled(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        before_close: Option<BeforeClose>,
    ) -> Result<bool> {
        self.suspend_subagent_controlled_reserved(
            admission,
            session_id,
            executor,
            manager,
            before_close,
            None,
            mj_core::state::move_machine::CloseKind::Suspend,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)] // The reservation follows the existing lifecycle capabilities.
    pub async fn suspend_subagent_controlled_reserved(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        mut before_close: Option<BeforeClose>,
        held_reservation: Option<super::super::checkpoint::SuspendRelayReservation>,
        close_kind: mj_core::state::move_machine::CloseKind,
    ) -> Result<bool> {
        let close = crate::worker_lifecycle::run_admitted(admission, session_id, async {
            crate::worker_lifecycle::require(session_id)?.verify_cached_target(&self.state)?;
            ensure!(
                self.state.subagents.contains_key(session_id),
                "session {session_id} is not a sub-agent"
            );
            let previous = self
                .state
                .sessions
                .get(session_id)
                .with_context(|| format!("unknown session {session_id}"))?
                .clone();
            let live = previous.target.is_some()
                && matches!(
                    previous.state,
                    SessionState::Running
                        | SessionState::Disconnected
                        | SessionState::Checkpointing
                        | SessionState::Closing
                        | SessionState::Error
                );
            let (held_relay, mut pre_held_barrier_id) = match held_reservation {
                Some(reservation) => (
                    Some(reservation.lease),
                    Some(reservation.barrier_command_id),
                ),
                None => (None, None),
            };
            let mut relay = if live {
                let record = self.state.sessions.get_mut(session_id).unwrap();
                apply_close_checkpoint_started(record, now());
                if let Err(error) =
                    crate::database::save_lifecycle_session_with_close_kind(record, close_kind)
                {
                    return Err(self.restore_prior_session_after_persistence_failure(
                        session_id,
                        &previous,
                        error.context(
                            "persist child close intent before synchronizing its conversation",
                        ),
                    ));
                }
                // Closing retains the target and journal, and startup resumes
                // it. None of the worker waits below should hold up replacing
                // the daemon, even when the relay never answers.
                executor.begin_resumable_work()?;
                let backend =
                    backend_locator(previous.target.as_ref().unwrap(), &previous, &self.config)?;
                let reconnect = targets::reconnect_plan(&backend, session_id)?
                    .commands
                    .into_iter()
                    .next()
                    .context("reconnect plan is empty")?;
                // A reachable relay always has its conversation synchronized,
                // whatever its root looks like. Only a worker proven dead is
                // judged by its root.
                let connected = if let Some(relay) = held_relay {
                    Ok(relay)
                } else {
                    connect_checkpoint_relay(admission, session_id, manager, &reconnect, None).await
                };
                match connected {
                    Ok(relay) => Some(relay),
                    Err(error)
                        if crate::session_manager::worker_connect_needs_restart(&error)
                            || error
                                .downcast_ref::<super::super::checkpoint::SuspendActorUnavailable>()
                                .is_some() =>
                    {
                        let (backend, worker_root) = self.worker_placement(session_id)?;
                        let liveness = super::super::worker_binary::probe_worker_liveness(
                            executor,
                            &backend,
                            session_id,
                            &worker_root,
                        )?;
                        ensure!(
                            liveness.status == 0
                                && String::from_utf8_lossy(&liveness.stdout).trim() == "dead",
                            "child relay is unreachable, but its worker is not confirmed dead; preserving its private journal: {error:#}"
                        );
                        // A Create cancelled before its worker reached its
                        // durable relay leaves no worker root, or a root without
                        // relay state. There is no journal to synchronize, and a
                        // checkpoint-only worker would refuse the root, so go
                        // straight to cleanup. When the probe cannot tell, keep
                        // the recovery path.
                        if worker_recovery(executor, &backend, session_id, &worker_root)
                            == WorkerRecovery::NothingToRecover
                        {
                            tracing::info!(
                                session_id,
                                target = ?previous.target,
                                worker_root,
                                "closing a sub-agent whose dead worker left no relay state, without checkpoint recovery"
                            );
                            None
                        } else {
                            let connection = self
                                .restart_worker_for_checkpoint_only(
                                    session_id,
                                    executor,
                                    &backend,
                                    &worker_root,
                                    &reconnect,
                                )
                                .await
                                .context(
                                    "recover dead child worker without starting its harness",
                                )?;
                            Some(
                                adopt_restarted_checkpoint_relay(
                                    admission, session_id, manager, connection,
                                )
                                .await?,
                            )
                        }
                    }
                    Err(error) => return Err(error),
                }
            } else {
                None
            };
            let mut barrier = None;
            if let Some(relay) = &mut relay {
                let snapshot = relay.connection_mut().sync().await?;
                if !matches!(
                    snapshot.operational.execution,
                    RelayExecutionState::Closing | RelayExecutionState::Closed
                ) {
                    let mut restarted_worker = false;
                    let (command_id, ready) = loop {
                        let snapshot = relay.connection_mut().sync().await?;
                        let command_id = if let Some(existing) = snapshot
                            .operational
                            .checkpoint_barrier
                            .clone()
                            .or_else(|| pre_held_barrier_id.take())
                        {
                            existing
                        } else {
                            let id = new_command_id("child-close-barrier")?;
                            relay
                                .connection_mut()
                                .submit(
                                    id.clone(),
                                    RelayCommand::BeginCheckpoint {
                                        reason: Some(
                                            "close sub-agent without archiving its parent's workspace"
                                                .into(),
                                        ),
                                        preserves_uncertain_steering: false,
                                    },
                                )
                                .await?;
                            id
                        };
                        let ready = wait_for_checkpoint_barrier(
                            relay.connection_mut(),
                            session_id,
                            &command_id,
                            if restarted_worker {
                                CHECKPOINT_BARRIER_TIMEOUT_AFTER_RESTART
                            } else {
                                CHECKPOINT_BARRIER_TIMEOUT
                            },
                            BarrierBusyPolicy::InterruptWhileRunning,
                            previous.harness_kind,
                        )
                        .await;
                        match ready {
                            Ok(ready) => break (command_id, ready),
                            Err(error) if !restarted_worker => {
                                let (backend, worker_root) = self.worker_placement(session_id)?;
                                let reconnect = targets::reconnect_plan(&backend, session_id)?
                                    .commands
                                    .into_iter()
                                    .next()
                                    .context("reconnect plan is empty")?;
                                let recovery = self
                                    .recover_checkpoint_barrier(
                                        session_id,
                                        executor,
                                        relay,
                                        &backend,
                                        &worker_root,
                                        &reconnect,
                                        before_close.take(),
                                        error,
                                    )
                                    .await?;
                                if let BarrierRecoveryOutcome::CloseRejected(error) = recovery {
                                    self.restore_child_after_uncommitted_close(
                                        admission, session_id, &previous, relay,
                                    )
                                    .await?;
                                    return Err(error);
                                }
                                restarted_worker = true;
                            }
                            Err(error) => return Err(error),
                        }
                    };
                    let cursor = ready
                        .operational
                        .checkpoint_ready
                        .clone()
                        .context("sub-agent close barrier has no ready cursor")?;
                    barrier = Some((command_id, cursor));
                }
            }
            if let Some(before_close) = before_close
                && let Err(error) = before_close.await
            {
                if barrier.is_some()
                    && let Some(relay) = &mut relay
                {
                    self.restore_child_after_uncommitted_close(
                        admission, session_id, &previous, relay,
                    )
                    .await?;
                }
                return Err(error);
            }
            if let Some(relay) = &mut relay {
                if let Some((command_id, cursor)) = barrier {
                    relay
                        .connection_mut()
                        .submit(
                            new_command_id("child-close")?,
                            RelayCommand::Close {
                                barrier_command_id: command_id,
                                expected: cursor,
                            },
                        )
                        .await?;
                }
                // A retry can find an accepted Close whose barrier was not
                // released before the previous controller disappeared.
                let snapshot = relay.connection_mut().sync().await?;
                if let Some(barrier_command_id) = snapshot.operational.checkpoint_barrier.clone() {
                    relay
                        .connection_mut()
                        .submit(
                            new_command_id("child-close-complete")?,
                            RelayCommand::CompleteCheckpoint { barrier_command_id },
                        )
                        .await?;
                }
                wait_for_relay_closed(relay.connection_mut()).await?;
            }
            // Destroying means the final conversation is durable. Recovery
            // can finish cleanup even if the worker or its files are gone.
            let before_teardown = self.state.sessions[session_id].clone();
            let record = self.state.sessions.get_mut(session_id).unwrap();
            record.state = SessionState::Destroying;
            record.updated_at = now();
            if let Err(error) =
                crate::database::save_lifecycle_session_with_close_kind(record, close_kind)
            {
                return Err(self.restore_prior_session_after_persistence_failure(
                    session_id,
                    &before_teardown,
                    error.context(
                        "persist child teardown after synchronizing its final conversation",
                    ),
                ));
            }
            let session = self.state.sessions[session_id].clone();
            let outcome = self.stop_target_and_settle(
                session_id,
                &session,
                executor,
                crate::controller::worktree::CloneRetirementPrerequisite::None,
                &crate::database::save_lifecycle_session,
            );
            if let Some(relay) = relay {
                relay.release();
            }
            outcome
        });
        tokio::pin!(close);
        loop {
            tokio::select! {
                result = &mut close => return result,
                () = tokio::time::sleep(super::super::readiness::CANCELLATION_POLL_INTERVAL) => {
                    ensure!(
                        !executor.shutdown_interrupted(),
                        "sub-agent close interrupted for daemon handoff; its journal and close intent are retained"
                    );
                }
            }
        }
    }

    async fn restore_child_after_uncommitted_close(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        previous: &SessionRecord,
        relay: &mut ControllerRelayLease,
    ) -> Result<()> {
        relay
            .cancel_abandoned_barrier(admission)
            .await
            .context("release the barrier of a sub-agent whose close did not commit")?;
        let closing = self.state.sessions[session_id].clone();
        let record = self.state.sessions.get_mut(session_id).unwrap();
        record.state = state_after_unsealed_close(previous);
        record.updated_at = now();
        self.persist_session_transition_or_restore(
            session_id,
            &closing,
            "restore a sub-agent whose close did not commit",
        )
    }
}
