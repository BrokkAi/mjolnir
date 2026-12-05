//! Session close, force-stop, and permanent-destruction transitions.

use std::path::PathBuf;
use std::time::Duration;

use anyhow::{Context, Result, bail, ensure};

use crate::session_manager::{SessionManagerControl, new_command_id, worker_connect_needs_restart};
use mj_core::state::{CheckpointMetadata, SessionRecord, SessionState};

use crate::targets::{self, CommandExecutor, ProcessExecutor, ProvisionStage, ProvisionStageGuard};
use mj_core::relay::{RelayCommand, RelayExecutionState};
use mj_core::worker_launch::WorkerRunMode;

use super::backend::backend_locator;
use super::checkpoint::{
    CheckpointExportPolicy, ControllerRelayLease, LatchExclusivity,
    adopt_restarted_checkpoint_relay, verify_installed_checkpoint_gate, wait_for_relay_closed,
};
use super::readiness::UnsealedSuspendRefusal;
use super::worker_restart::WorkerRestartLeftNoWorker;
use super::{Controller, now, persist_session_record_transition_or_restore};

pub(super) mod origin_delta;
mod subagent;
use origin_delta::OriginDeltaSuspend;

pub use mj_session_types::LifecycleFailureReason;

type AcceptedOrigins = std::collections::BTreeMap<String, mj_core::relay::protocol::AcceptedOrigin>;
type PreflightCapture<'a> = (
    Option<&'a mj_core::session_keep::MoveKeep>,
    Option<&'a AcceptedOrigins>,
);

/// What destroying a session does with its managed worktree's git branch.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum BranchDisposition {
    /// Delete the branch with the rest of the session. Only for a branch
    /// nobody has worked on, or when the user asks for it by name.
    Delete,
    /// Leave the branch in the repository. The default for every destroy,
    /// because the branch may hold work the user still wants.
    Keep,
    /// Delete the branch only when every commit on it is reachable from some
    /// other branch, local or remote-tracking, that is not a session branch.
    /// Anything else keeps the branch, exactly as [`BranchDisposition::Keep`]
    /// would. The archive job uses this so a branch whose work has landed
    /// elsewhere does not pile up forever.
    DeleteIfMerged,
}

/// What destroying a session does with its managed worktree's checkout.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CheckoutDisposition {
    /// Remove the checkout whatever it holds. Every destroy a person asks for
    /// takes this path, because the confirmation already covered the loss.
    Remove,
    /// Leave the checkout, and its branch, in place when it has uncommitted
    /// changes. Destruction Mjolnir decides on its own never discards work the
    /// user has not seen.
    KeepWhenDirty,
}

/// What a verified close does with the target the session was running in.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum SourceTargetDisposition {
    /// Verified checkpoint, sealed relay, then destroy the exact target.
    Destroy,
    /// Verified checkpoint, sealed relay; keep the target and its worker
    /// daemon alive for an in-place harness replacement.
    RetainForInPlaceSwap,
}

/// Work a close runs once the session is about to close: its checkpoint is
/// verified and recorded, and its relay is not sealed yet. This is the
/// close's point of no return. A daemon suspend commits its lifecycle here,
/// so a cancel that arrives later is refused, and stops the session's
/// sub-agents, so a close that fails at its checkpoint leaves them running.
/// An explicit child close whose barrier cannot settle runs this before
/// stopping its worker for checkpoint-only recovery.
/// When this fails, the close does not proceed: the session returns to its
/// previous state with its relay unsealed.
pub type BeforeClose = std::pin::Pin<Box<dyn std::future::Future<Output = Result<()>> + Send>>;

enum FinalCheckpointOutcome {
    Captured(FinalCheckpoint),
    LegacySealed(bool),
}

#[derive(Debug)]
struct CheckpointWorkerUpgradeFailure;

impl std::fmt::Display for CheckpointWorkerUpgradeFailure {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("checkpoint worker upgrade failed")
    }
}

impl std::error::Error for CheckpointWorkerUpgradeFailure {}

fn checkpoint_worker_upgrade_error(error: anyhow::Error, checkpointing: bool) -> anyhow::Error {
    if checkpointing {
        error.context(CheckpointWorkerUpgradeFailure).context(
            mj_core::refusal::Refusal::precondition(
                "Cannot save a checkpoint because the worker could not be upgraded for live sync. Retry suspend with --without-checkpoint.",
            ),
        )
    } else {
        error
    }
}

struct FinalCheckpoint {
    generation: i64,
    sync_exclusion: mj_core::recovery_gate::ProjectMemorySyncGuard,
}

async fn read_close_recovery_relay(
    manager: &SessionManagerControl,
    admission: &crate::recovery_gate::SessionAdmission,
    session_id: &str,
    phase: &mut &'static str,
) -> Result<(ControllerRelayLease, RelayExecutionState)> {
    *phase = "wait for session actor";
    let handle = manager
        .wait_for_session(session_id, Duration::from_secs(5))
        .await?;
    *phase = "lease worker connection";
    let lease = handle.lease_connection(admission).await?;
    let mut relay = ControllerRelayLease::Managed {
        handle,
        lease: Some(lease),
    };
    *phase = "read worker execution state";
    let execution = relay.connection_mut().sync().await?.operational.execution;
    Ok((relay, execution))
}

impl Controller {
    #[allow(clippy::too_many_arguments)]
    async fn prepare_checkpoint_stop(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        origin_delta: &mut Option<OriginDeltaSuspend>,
        previous: &SessionRecord,
        held_relay: &mut Option<ControllerRelayLease>,
        has_before_close: bool,
        harness_failure: Option<&mj_core::relay::WorkerHarnessStartupFailure>,
        owning_suspend: bool,
        mirror_suspend: bool,
        exclusivity: LatchExclusivity,
        relay_sealed: &mut bool,
    ) -> Result<Option<bool>> {
        let user_cancelled =
            || executor.cancellation_requested() && !executor.shutdown_interrupted();
        let cleanup = executor.shutdown_only();
        let record = self.state.sessions.get_mut(session_id).unwrap();
        // Persist the close intent before beginning its checkpoint. A process
        // exit anywhere below must leave enough state for the next controller
        // to retry the close, even when no checkpoint has been installed yet.
        apply_close_checkpoint_started(record, now());
        self.persist_session_transition_or_restore(
            session_id,
            previous,
            "persist closing state before checkpointing the session",
        )?;

        let restart_reason = |attempt: &OriginDeltaSuspend| -> Result<Option<String>> {
            if !user_cancelled() {
                attempt.restart_reason(executor)
            } else if owning_suspend {
                Self::record_suspend_cancellation(attempt, &cleanup).map(Some)
            } else {
                attempt.restart_reason(&cleanup)
            }
        };
        let mut restart = None;
        if let Some(attempt) = origin_delta.as_mut() {
            if mj_core::test_hooks::test_hooks_enabled() {
                mj_core::runtime::off_async_worker(|| {
                    mj_core::test_hooks::reach_test_hook("origin_delta_after_preflight")
                })?;
            }
            if attempt.request_recorded() {
                // The original worker owns the accepted stop. Wait for its
                // identity directly, including recording cancellation.
                attempt.wait_for_stop(executor).await?;
            } else {
                restart = restart_reason(attempt)?;
                if !owning_suspend && let Some(reason) = restart.take() {
                    drop(held_relay.take());
                    return Err(self
                        .restart_after_refused_origin_delta(
                            admission,
                            session_id,
                            executor,
                            manager,
                            attempt,
                            previous,
                            anyhow::anyhow!(reason),
                        )
                        .await);
                }
            }
            if !attempt.request_recorded() && restart.is_none() {
                if has_before_close {
                    executor.begin_resumable_work()?;
                    let children = executor.stop_borrowed_workers_before_quiesce().await;
                    executor.end_resumable_work("start managed clone quiescence")?;
                    if let Err(error) = children {
                        if attempt.already_quiescent() {
                            return Err(self
                                .restart_after_refused_origin_delta(
                                    admission, session_id, executor, manager, attempt, previous,
                                    error,
                                )
                                .await);
                        }
                        let record = self.state.sessions.get_mut(session_id).unwrap();
                        apply_close_checkpoint_failure(
                            record,
                            previous,
                            &error,
                            now(),
                            harness_failure,
                        );
                        return Err(self.persist_failed_checkpoint_state_or_restore(
                            session_id, previous, error,
                        ));
                    }
                }
                let live_stop = async {
                    if attempt.already_quiescent()
                        || attempt.live_worker_mode(executor)? != Some(WorkerRunMode::Harness)
                    {
                        return Ok(());
                    }
                    if mj_core::test_hooks::test_hooks_enabled() {
                        mj_core::runtime::off_async_worker(|| {
                            mj_core::test_hooks::reach_test_hook("origin_delta_before_live_stop")
                        })?;
                    }
                    let stopped = async {
                        let mut needs_upgrade = !attempt.worker_capable(executor)?;
                        if mirror_suspend && !needs_upgrade && let Some(manager) = manager {
                            if held_relay.is_none() {
                                let handle = manager.wait_for_session(session_id, Duration::from_secs(5)).await?;
                                let lease = handle.lease_connection(admission).await?;
                                *held_relay = Some(ControllerRelayLease::Managed { handle, lease: Some(lease) });
                            }
                            needs_upgrade = held_relay.as_mut().unwrap().connection_mut().protocol_version()
                                < mj_core::relay::RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL;
                        }
                        if needs_upgrade {
                            let upgrade = async {
                            // Compatibility upgrades only operate on live harness workers.
                            if let Some(relay) = held_relay.take() {
                                relay.release();
                            }
                            let manager = manager.context(
                                "older worker cannot be upgraded for origin-delta suspend without a session manager",
                            )?;
                            if let Some(pending) = crate::database::load_worker_restart(session_id)?
                                && self.state.sessions[session_id].target.as_deref() == Some(&pending.target)
                            {
                                // Reattach a live replacement without starting a harness
                                // if it has exited since the liveness observation.
                                let mut relay = attempt.start_worker(
                                    self, admission, session_id, executor, Some(manager),
                                    WorkerRunMode::Harness, true, false,
                                ).await?;
                                needs_upgrade = !attempt.worker_capable(executor)?
                                    || (mirror_suspend && relay.connection_mut().protocol_version()
                                        < mj_core::relay::RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL);
                                relay.release();
                            }
                            if needs_upgrade {
                                self.upgrade_session_worker_for_suspend(admission, session_id, executor, manager, exclusivity.close_purpose().is_none())
                                    .await?;
                                ensure!(
                                    attempt.worker_capable(executor)?,
                                    "upgraded worker did not advertise origin-delta suspend capability"
                                );
                            }
                            Ok::<(), anyhow::Error>(())
                            }.await;
                            upgrade.map_err(|error| if super::checkpoint::checkpoint_was_deferred(&error) { error } else { checkpoint_worker_upgrade_error(error, mirror_suspend) })?;
                        }
                        // Move already holds the source lease. Keep it through stop.
                        if held_relay.is_none() && let Some(manager) = manager {
                            let handle = manager.wait_for_session(session_id, Duration::from_secs(5)).await?;
                            let lease = handle.lease_connection(admission).await?;
                            *held_relay = Some(ControllerRelayLease::Managed {
                                handle,
                                lease: Some(lease),
                            });
                        }
                        if mirror_suspend && let Some(relay) = held_relay.as_mut()
                            && relay.connection_mut().protocol_version() < mj_core::relay::RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL
                        {
                            return Err(checkpoint_worker_upgrade_error(
                                anyhow::anyhow!("upgraded worker does not support final live sync"), true,
                            ));
                        }
                        if let Some(relay) = held_relay.as_mut() {
                            if exclusivity.close_purpose().is_some() {
                                super::checkpoint::begin_close_barrier(
                                    admission, relay, session_id, previous.harness_kind, exclusivity,
                                    super::checkpoint::CHECKPOINT_BARRIER_TIMEOUT, None,
                                ).await?;
                            } else if relay.sync_snapshot().await?.operational.execution == RelayExecutionState::Running {
                                relay.submit(new_command_id("suspend-interrupt")?, RelayCommand::CancelTurn).await?;
                            }
                        }
                        attempt.request_stop(executor)?;
                        attempt.wait_for_stop(executor).await
                    }.await;
                    match stopped {
                        Ok(()) => {},
                        Err(error) if executor.shutdown_interrupted()
                            || (owning_suspend && user_cancelled()) => return Err(error),
                        Err(error) => match attempt.live_worker_mode(executor) {
                            Ok(None | Some(WorkerRunMode::CheckpointOnly)) if error.is::<CheckpointWorkerUpgradeFailure>() => {
                                return Err(self.restart_after_refused_origin_delta(
                                    admission, session_id, executor, manager, attempt, previous, error,
                                ).await);
                            }
                            Ok(None | Some(WorkerRunMode::CheckpointOnly)) => {},
                            Ok(Some(WorkerRunMode::Harness)) => {
                                if error.downcast_ref::<LifecycleFailureReason>() == Some(&LifecycleFailureReason::SuspendPending) {
                                    return Err(error);
                                }
                                if let Err(cleanup) = attempt.clear_after_restart(executor) {
                                    tracing::warn!(session_id, %cleanup, "could not clear an unstarted suspend");
                                }
                                if super::checkpoint::checkpoint_was_deferred(&error) {
                                    if matches!(held_relay, Some(ControllerRelayLease::Managed { lease: None, .. })) {
                                        held_relay.take();
                                    }
                                    return Err(self.rollback_final_capture(
                                        admission, session_id, executor, manager, None, previous, held_relay, error,
                                    ).await);
                                }
                                let record = self.state.sessions.get_mut(session_id).unwrap();
                                apply_close_checkpoint_failure(record, previous, &error, now(), harness_failure);
                                return Err(self.persist_failed_checkpoint_state_or_restore(session_id, previous, error));
                            }
                            Err(probe_error) => return Err(error.context(format!(
                                "could not establish worker liveness after failed suspend stop: {probe_error:#}"
                            ))),
                        },
                    };
                    Ok(())
                }.await;
                if let Err(error) = live_stop {
                    if !owning_suspend || !user_cancelled() {
                        return Err(error);
                    }
                    restart = restart_reason(attempt)?;
                    // A failed observation may leave the original worker
                    // draining. Its next owner must reload REQUEST and wait.
                    if error.downcast_ref::<LifecycleFailureReason>()
                        == Some(&LifecycleFailureReason::SuspendPending)
                    {
                        return Err(error);
                    }
                }
            }
            // An owning cancelled Suspend records its restart instead of
            // reading it; anything else reads restart and receipt together.
            let receipt = if restart.is_none() && owning_suspend && user_cancelled() {
                restart = restart_reason(attempt)?;
                attempt.restart_and_receipt(&cleanup, false)?.1
            } else {
                let want_restart = restart.is_none();
                let (read, receipt) = if user_cancelled() {
                    attempt.restart_and_receipt(&cleanup, want_restart)?
                } else {
                    attempt.restart_and_receipt(executor, want_restart)?
                };
                if want_restart {
                    restart = read;
                }
                receipt
            };
            let refusal = receipt
                .and_then(|receipt| receipt.error)
                .map(|reason| anyhow::Error::from(mj_core::refusal::Refusal::precondition(reason)));
            // An owning Suspend always records its verified archive before
            // submitting Close. An older archive is possible, so when one is
            // present only the relay can decide whether rollback is safe.
            let rollback = if !owning_suspend || previous.checkpoint.is_none() {
                restart.take().map(anyhow::Error::msg).or(refusal)
            } else {
                refusal
            };
            if let Some(error) = rollback {
                drop(held_relay.take());
                return Err(self
                    .restart_after_refused_origin_delta(
                        admission, session_id, executor, manager, attempt, previous, error,
                    )
                    .await);
            }

            let observe_original =
                if restart.is_some() && !attempt.request_recorded() && !attempt.already_quiescent()
                {
                    let mode = if user_cancelled() {
                        attempt.live_worker_mode(&cleanup)
                    } else {
                        attempt.live_worker_mode(executor)
                    };
                    mode? == Some(WorkerRunMode::Harness)
                } else {
                    false
                };
            if !observe_original || held_relay.is_none() {
                drop(held_relay.take());
                let run_mode = if observe_original {
                    WorkerRunMode::Harness
                } else {
                    WorkerRunMode::CheckpointOnly
                };
                let capture_manager = if attempt.already_quiescent() && !mirror_suspend {
                    None
                } else {
                    manager
                };
                // `start_worker` brackets its own admission yields, on either
                // executor; bracketing it here would readmit twice.
                let relay = if user_cancelled() {
                    attempt
                        .start_worker(
                            self,
                            admission,
                            session_id,
                            &cleanup,
                            capture_manager,
                            run_mode,
                            observe_original,
                            false,
                        )
                        .await
                } else {
                    attempt
                        .start_worker(
                            self,
                            admission,
                            session_id,
                            executor,
                            capture_manager,
                            run_mode,
                            observe_original,
                            false,
                        )
                        .await
                };
                *held_relay = Some(match relay {
                    Ok(relay) => relay,
                    Err(error) if executor.shutdown_interrupted() => return Err(error),
                    Err(error) if error.is::<UnsealedSuspendRefusal>() => {
                        return Err(self
                            .restart_after_refused_origin_delta(
                                admission, session_id, executor, manager, attempt, previous, error,
                            )
                            .await);
                    }
                    Err(error) => {
                        if owning_suspend {
                            if user_cancelled() {
                                restart_reason(attempt)?;
                            }
                            if attempt.already_quiescent() && !user_cancelled() {
                                return Err(self
                                    .restart_after_refused_origin_delta(
                                        admission, session_id, executor, manager, attempt,
                                        previous, error,
                                    )
                                    .await);
                            }
                            return Err(error);
                        }
                        return Err(error.context(LifecycleFailureReason::SuspendPending));
                    }
                });
            }
        }

        if owning_suspend
            && let Some(attempt) = origin_delta.as_ref()
            && let Some(relay) = held_relay.as_mut()
        {
            let snapshot = relay.sync_snapshot().await;
            if restart.is_none() && user_cancelled() {
                restart = restart_reason(attempt)?;
            }
            let execution = snapshot?.operational.execution;
            if matches!(
                execution,
                RelayExecutionState::Closing | RelayExecutionState::Closed
            ) {
                *relay_sealed = true;
                if execution == RelayExecutionState::Closing {
                    wait_for_relay_closed(relay.connection_mut()).await?;
                }
                drop(held_relay.take());
                return self
                    .finish_observed_sealed_suspend(
                        session_id,
                        previous.checkpoint.as_deref(),
                        executor,
                    )
                    .map(Some);
            }
            if let Some(reason) = restart {
                drop(held_relay.take());
                return Err(self
                    .restart_after_refused_origin_delta(
                        admission,
                        session_id,
                        executor,
                        manager,
                        attempt,
                        previous,
                        anyhow::anyhow!(reason),
                    )
                    .await);
            }
        }

        Ok(None)
    }

    #[allow(clippy::too_many_arguments)]
    async fn rollback_final_capture(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        attempt: Option<&OriginDeltaSuspend>,
        previous: &SessionRecord,
        held_relay: &mut Option<ControllerRelayLease>,
        error: anyhow::Error,
    ) -> anyhow::Error {
        if let Some(mut relay) = held_relay.take()
            && let Err(cancel) = relay.cancel_abandoned_barrier(admission).await
        {
            tracing::warn!(session_id, %cancel, "could not release final checkpoint barrier");
        }
        if let Some(attempt) = attempt {
            return self
                .restart_after_refused_origin_delta(
                    admission, session_id, executor, manager, attempt, previous, error,
                )
                .await;
        }
        let current = self.state.sessions[session_id].clone();
        let record = self.state.sessions.get_mut(session_id).unwrap();
        if WorkerRestartLeftNoWorker::marks(&error) {
            apply_close_checkpoint_failure(record, previous, &error, now(), None);
        } else {
            record.state = state_after_unsealed_close(previous);
            if !super::checkpoint::checkpoint_was_deferred(&error) {
                record.last_error = Some(format!("{error:#}"));
            }
            record.updated_at = now();
        }
        match persist_session_record_transition_or_restore(
            &mut self.state,
            session_id,
            &current,
            "restore unsealed handoff",
            &crate::database::save_checkpoint_rollback,
        ) {
            Ok(()) => error,
            Err(rollback) => error.context(format!("restore retained session: {rollback:#}")),
        }
    }

    #[allow(clippy::too_many_arguments)]
    async fn take_final_checkpoint(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        operation: &'static str,
        repositories: Option<Vec<mj_core::relay::SyncRepository>>,
        history_only: bool,
        consent: &mj_core::suspend_consent::SuspendConsent,
        move_keep: Option<&mj_core::session_keep::MoveKeep>,
        accepted_origins: &std::collections::BTreeMap<
            String,
            mj_core::relay::protocol::AcceptedOrigin,
        >,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        origin_delta: &mut Option<OriginDeltaSuspend>,
        previous: &SessionRecord,
        held_relay: &mut Option<ControllerRelayLease>,
        before_close: Option<BeforeClose>,
        harness_failure: Option<&mj_core::relay::WorkerHarnessStartupFailure>,
        owning_suspend: bool,
        handoff: bool,
        exclusivity: LatchExclusivity,
        relay_sealed: &mut bool,
    ) -> Result<FinalCheckpointOutcome> {
        let mut handoff_cut = None;
        if handoff {
            let mut phase = "wait for session actor";
            let record = self.state.sessions.get_mut(session_id).unwrap();
            apply_close_checkpoint_started(record, now());
            self.persist_session_transition_or_restore(
                session_id,
                previous,
                "persist closing state before checkpointing the session",
            )?;
            let Some(manager) = manager else {
                let error = anyhow::anyhow!("final handoff sync requires a session manager");
                return Err(self
                    .rollback_final_capture(
                        admission, session_id, executor, None, None, previous, held_relay, error,
                    )
                    .await);
            };
            if held_relay.is_none() {
                match read_close_recovery_relay(manager, admission, session_id, &mut phase).await {
                    Ok((relay, _)) => *held_relay = Some(relay),
                    Err(error) => {
                        return Err(self
                            .rollback_final_capture(
                                admission,
                                session_id,
                                executor,
                                Some(manager),
                                None,
                                previous,
                                held_relay,
                                error,
                            )
                            .await);
                    }
                }
            }
            if held_relay.as_mut().is_some_and(|relay| {
                relay.connection_mut().protocol_version()
                    < mj_core::relay::RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL
            }) {
                if let Some(relay) = held_relay.take() {
                    relay.release();
                }
                if let Err(error) = self
                    .upgrade_session_worker_for_suspend(
                        admission,
                        session_id,
                        executor,
                        manager,
                        exclusivity.close_purpose().is_none(),
                    )
                    .await
                {
                    let error = if super::checkpoint::checkpoint_was_deferred(&error) {
                        error
                    } else {
                        checkpoint_worker_upgrade_error(error, true)
                    };
                    return Err(self
                        .rollback_final_capture(
                            admission,
                            session_id,
                            executor,
                            Some(manager),
                            None,
                            previous,
                            held_relay,
                            error,
                        )
                        .await);
                }
                match read_close_recovery_relay(manager, admission, session_id, &mut phase).await {
                    Ok((relay, _)) => *held_relay = Some(relay),
                    Err(error) => {
                        return Err(self
                            .rollback_final_capture(
                                admission,
                                session_id,
                                executor,
                                Some(manager),
                                None,
                                previous,
                                held_relay,
                                error,
                            )
                            .await);
                    }
                }
            }
            let relay = held_relay.as_mut().context("handoff has no relay")?;
            if relay.connection_mut().protocol_version()
                < mj_core::relay::RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL
            {
                let error = checkpoint_worker_upgrade_error(
                    anyhow::anyhow!("upgraded worker does not support final live sync"),
                    true,
                );
                return Err(self
                    .rollback_final_capture(
                        admission,
                        session_id,
                        executor,
                        Some(manager),
                        None,
                        previous,
                        held_relay,
                        error,
                    )
                    .await);
            }
            let (snapshot, command_id) = match super::checkpoint::begin_close_barrier(
                admission,
                relay,
                session_id,
                previous.harness_kind,
                exclusivity,
                super::checkpoint::CHECKPOINT_BARRIER_TIMEOUT,
                None,
            )
            .await
            {
                Ok(cut) => cut,
                Err(error) => {
                    if matches!(
                        held_relay,
                        Some(ControllerRelayLease::Managed { lease: None, .. })
                    ) {
                        held_relay.take();
                    }
                    return Err(self
                        .rollback_final_capture(
                            admission,
                            session_id,
                            executor,
                            Some(manager),
                            None,
                            previous,
                            held_relay,
                            error,
                        )
                        .await);
                }
            };
            handoff_cut = Some((
                command_id,
                snapshot
                    .operational
                    .checkpoint_ready
                    .clone()
                    .context("handoff barrier has no ready cursor")?,
            ));
        } else if let Some(result) = self
            .prepare_checkpoint_stop(
                admission,
                session_id,
                executor,
                manager,
                origin_delta,
                previous,
                held_relay,
                before_close.is_some(),
                harness_failure,
                owning_suspend,
                true,
                exclusivity,
                relay_sealed,
            )
            .await?
        {
            return Ok(FinalCheckpointOutcome::LegacySealed(result));
        }
        let attempt = origin_delta.as_ref();
        ensure!(
            handoff || attempt.is_some(),
            "final suspend sync requires quiescence"
        );
        if !handoff
            && let Err(error) = self.check_origin_delta_preflight(
                session_id,
                consent,
                move_keep,
                Some(accepted_origins),
                executor,
            )
        {
            return Err(self
                .rollback_final_capture(
                    admission, session_id, executor, manager, attempt, previous, held_relay, error,
                )
                .await);
        }
        let Some(manager) = manager else {
            let error = anyhow::anyhow!("final suspend sync requires a session manager");
            return Err(self
                .rollback_final_capture(
                    admission, session_id, executor, None, attempt, previous, held_relay, error,
                )
                .await
                .context(LifecycleFailureReason::Checkpoint));
        };
        // A standalone capture relay was not registered with the actor and
        // therefore cannot serve its final sync.
        if matches!(held_relay, Some(ControllerRelayLease::Standalone(_))) {
            drop(held_relay.take());
            let error = anyhow::anyhow!(
                "final suspend worker could not be registered with its session actor"
            );
            return Err(self
                .rollback_final_capture(
                    admission,
                    session_id,
                    executor,
                    Some(manager),
                    attempt,
                    previous,
                    held_relay,
                    error,
                )
                .await
                .context(LifecycleFailureReason::Checkpoint));
        }
        // Recovery may reattach an older checkpoint-only worker. Replace it
        // with the current build before asking the actor for its final sync.
        if held_relay.as_mut().is_some_and(|relay| {
            relay.connection_mut().protocol_version()
                < mj_core::relay::RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL
        }) {
            if let Some(relay) = held_relay.take() {
                relay.release();
            }
            let replacement = attempt
                .context("final checkpoint has no quiescence owner")?
                .start_worker(
                    self,
                    admission,
                    session_id,
                    executor,
                    Some(manager),
                    WorkerRunMode::CheckpointOnly,
                    false,
                    true,
                )
                .await;
            let mut relay = match replacement {
                Ok(relay) => relay,
                Err(error) => {
                    let error = checkpoint_worker_upgrade_error(error, true);
                    return Err(self
                        .rollback_final_capture(
                            admission,
                            session_id,
                            executor,
                            Some(manager),
                            attempt,
                            previous,
                            held_relay,
                            error,
                        )
                        .await
                        .context(LifecycleFailureReason::Checkpoint));
                }
            };
            if relay.connection_mut().protocol_version()
                < mj_core::relay::RELAY_SYNC_REPORT_DIRECTORIES_PROTOCOL
            {
                relay.release();
                let error = checkpoint_worker_upgrade_error(
                    anyhow::anyhow!("upgraded worker does not support final live sync"),
                    true,
                );
                return Err(self
                    .rollback_final_capture(
                        admission,
                        session_id,
                        executor,
                        Some(manager),
                        attempt,
                        previous,
                        held_relay,
                        error,
                    )
                    .await
                    .context(LifecycleFailureReason::Checkpoint));
            }
            *held_relay = Some(relay);
        }
        // The actor needs its relay connection to project through the final frontier.
        if handoff {
            held_relay
                .as_mut()
                .context("handoff has no relay")?
                .end_latch();
        } else if let Some(relay) = held_relay.take() {
            relay.release();
        }
        let repositories = (|| -> Result<_> {
            if repositories.is_none() {
                let mut repositories = self.live_sync_repositories(session_id, executor)?;
                let legacy = if accepted_origins.is_empty() {
                    Some(self.suspend_repository_specs(session_id, executor)?)
                } else {
                    None
                };
                for repository in &mut repositories {
                    repository.accepted_origin = if let Some(specs) = &legacy {
                        let spec = specs.iter().find(|spec| spec.id == repository.id).context(
                            "checkpoint repository is missing from the legacy inventory",
                        )?;
                        if spec.raw || spec.exclude_commits.is_some() {
                            mj_core::relay::protocol::AcceptedOrigin::NotAccepted
                        } else {
                            mj_core::relay::protocol::AcceptedOrigin::PresentUrlUnknown
                        }
                    } else {
                        accepted_origins
                            .get(&repository.id)
                            .cloned()
                            .context("accepted origin is missing for a checkpoint repository")?
                    };
                }
                Ok(Some(repositories))
            } else {
                Ok(repositories)
            }
        })();
        let repositories = match repositories {
            Ok(repositories) => repositories,
            Err(error) => {
                return Err(self
                    .rollback_final_capture(
                        admission,
                        session_id,
                        executor,
                        Some(manager),
                        attempt,
                        previous,
                        held_relay,
                        error,
                    )
                    .await);
            }
        };
        if let Err(error) = executor.begin_resumable_work() {
            return Err(self
                .rollback_final_capture(
                    admission,
                    session_id,
                    executor,
                    Some(manager),
                    attempt,
                    previous,
                    held_relay,
                    error,
                )
                .await);
        }
        let sync = manager
            .final_live_sync(session_id, operation, repositories, history_only)
            .await;
        if let Err(error) = executor.end_resumable_work("record final suspend sync") {
            return Err(self
                .rollback_final_capture(
                    admission,
                    session_id,
                    executor,
                    Some(manager),
                    attempt,
                    previous,
                    held_relay,
                    error,
                )
                .await);
        }
        let receipt = match sync {
            Ok(receipt) => receipt,
            Err(error) => {
                return Err(self
                    .rollback_final_capture(
                        admission,
                        session_id,
                        executor,
                        Some(manager),
                        attempt,
                        previous,
                        held_relay,
                        error.context("final suspend live sync failed"),
                    )
                    .await
                    .context(LifecycleFailureReason::Checkpoint));
            }
        };
        let sync_exclusion = match manager.hold_live_sync(session_id).await {
            Ok(guard) => guard,
            Err(error) => {
                return Err(self
                    .rollback_final_capture(
                        admission,
                        session_id,
                        executor,
                        Some(manager),
                        attempt,
                        previous,
                        held_relay,
                        error,
                    )
                    .await);
            }
        };
        if let Err(error) =
            crate::database::record_suspend_generation(session_id, receipt.generation, history_only)
        {
            return Err(self
                .rollback_final_capture(
                    admission,
                    session_id,
                    executor,
                    Some(manager),
                    attempt,
                    previous,
                    held_relay,
                    error,
                )
                .await
                .context(LifecycleFailureReason::Checkpoint));
        }
        match self.verify_suspend_generation(session_id, receipt.generation, executor, handoff) {
            Ok(()) => (),
            Err(error) => {
                return Err(self
                    .rollback_final_capture(
                        admission,
                        session_id,
                        executor,
                        Some(manager),
                        attempt,
                        previous,
                        held_relay,
                        error,
                    )
                    .await
                    .context(LifecycleFailureReason::Checkpoint));
            }
        };
        mj_core::test_hooks::reach_test_hook("live_suspend_published_intent")?;
        mj_core::test_hooks::reach_test_hook("live_suspend_cancel_after_publication")?;
        if let Some(before_close) = before_close
            && let Err(error) = before_close.await
        {
            return Err(self
                .rollback_final_capture(
                    admission,
                    session_id,
                    executor,
                    Some(manager),
                    attempt,
                    previous,
                    held_relay,
                    error,
                )
                .await);
        }
        // A handoff seals the held cut; quiesced operations stop their worker.
        if let Some((barrier_command_id, expected)) = handoff_cut {
            let reacquire = match held_relay.as_mut().context("handoff relay is missing")? {
                ControllerRelayLease::Managed { handle, lease } => {
                    match handle.lease_connection(admission).await {
                        Ok(connection) => {
                            *lease = Some(connection);
                            Ok(())
                        }
                        Err(error) => Err(error),
                    }
                }
                ControllerRelayLease::Standalone(_) => Ok(()),
            };
            if let Err(error) = reacquire {
                return Err(self
                    .rollback_final_capture(
                        admission,
                        session_id,
                        executor,
                        Some(manager),
                        attempt,
                        previous,
                        held_relay,
                        error,
                    )
                    .await);
            }
            let relay = held_relay.as_mut().context("handoff relay is missing")?;
            *relay_sealed = true;
            let closed = relay
                .connection_mut()
                .submit(
                    new_command_id("close")?,
                    RelayCommand::Close {
                        barrier_command_id: barrier_command_id.clone(),
                        expected,
                    },
                )
                .await;
            if let Err(error) = closed {
                if !close_was_refused(&error) {
                    self.record_interrupted_close(session_id, &error)?;
                    return Err(error.context(LifecycleFailureReason::SuspendPending));
                }
                *relay_sealed = false;
                let error = if exclusivity.close_purpose().is_some() {
                    anyhow::Error::from(super::checkpoint::CheckpointDeferred::harness_busy())
                } else {
                    error
                };
                return Err(self
                    .rollback_final_capture(
                        admission,
                        session_id,
                        executor,
                        Some(manager),
                        attempt,
                        previous,
                        held_relay,
                        error,
                    )
                    .await);
            }
            if let Err(error) = relay
                .connection_mut()
                .submit(
                    new_command_id("checkpoint-complete")?,
                    RelayCommand::CompleteCheckpoint { barrier_command_id },
                )
                .await
            {
                self.record_interrupted_close(session_id, &error)?;
                return Err(error.context("release verified close checkpoint"));
            }
            if let Err(error) = wait_for_relay_closed(relay.connection_mut()).await {
                self.record_interrupted_close(session_id, &error)?;
                return Err(error);
            }
            if let Some(relay) = held_relay.take() {
                relay.release();
            }
            let record = self.state.sessions.get_mut(session_id).unwrap();
            record.last_error = None;
            record.last_checkpoint_error = None;
            record.updated_at = now();
            self.persist_session_state(session_id)?;
        } else {
            *relay_sealed = true;
            let (backend, root) = self.worker_placement(session_id)?;
            let owner = crate::worker_lifecycle::require(session_id)?;
            executor.begin_resumable_work()?;
            let stopped = mj_core::runtime::off_async_worker(|| {
                super::worker_binary::stop_worker(&owner, executor, &backend, &root)
            });
            executor.end_resumable_work("record final suspend worker stop")?;
            if let Err(error) = stopped {
                self.record_interrupted_close(session_id, &error)?;
                return Err(error.context(LifecycleFailureReason::SuspendPending));
            }
        }
        mj_core::test_hooks::reach_test_hook("live_suspend_worker_stopped")?;
        Ok(FinalCheckpointOutcome::Captured(FinalCheckpoint {
            generation: receipt.generation,
            sync_exclusion,
        }))
    }

    /// Whether an interrupted suspend of this session is an accepted
    /// origin-delta suspend. Its worker owns the durable stop request, and the
    /// wait for its processes can last indefinitely, so startup recovery of
    /// it must not hold daemon handoff admission.
    pub fn suspend_wait_is_worker_owned(&self, session_id: &str) -> bool {
        let Ok((backend, _)) = self.worker_placement(session_id) else {
            return false;
        };
        if matches!(backend, targets::TargetLocator::LocalBare { .. }) {
            return OriginDeltaSuspend::load(self, session_id, &ProcessExecutor)
                .is_ok_and(|attempt| attempt.accepted());
        }
        // Remote and container suspend waits are resumable from durable
        // Closing state and must never block daemon startup or hold handoff
        // admission on synchronous SSH/container I/O.
        let Ok(checkout) = self.state.checkout(session_id) else {
            return false;
        };
        match checkout {
            mj_core::state::Checkout::ManagedWorktree { worktree, .. } => {
                worktree.uses_origin_delta_suspend()
            }
            mj_core::state::Checkout::ManagedWorkspace
            | mj_core::state::Checkout::Attached { .. } => {
                self.state.owns_environment(session_id) == Some(true)
            }
            _ => false,
        }
    }

    #[cfg(test)]
    fn explicit_suspend_export_policy(&self, session_id: &str) -> Result<CheckpointExportPolicy> {
        self.explicit_suspend_export_policy_with_executor(session_id, &ProcessExecutor)
    }

    fn explicit_suspend_export_policy_with_executor(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<CheckpointExportPolicy> {
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        let owns_environment = self
            .state
            .owns_environment(session_id)
            .context("session has no environment binding")?;
        let checkout = self.state.checkout(session_id)?;
        if owns_environment
            && checkout.project_directory().is_none()
            && super::backend::session_history_cutoff(session)?.is_some()
        {
            return Ok(CheckpointExportPolicy::OriginDeltaCutoff);
        }
        let origin_delta = match checkout {
            mj_core::state::Checkout::ManagedWorktree { worktree, .. }
                if worktree.uses_origin_delta_suspend() =>
            {
                OriginDeltaSuspend::applies(self, session_id, executor)?
            }
            mj_core::state::Checkout::ManagedWorkspace
                if owns_environment && session.target.is_some() =>
            {
                OriginDeltaSuspend::applies(self, session_id, executor)?
            }
            _ => false,
        };
        if origin_delta {
            Ok(CheckpointExportPolicy::OriginDelta)
        } else if matches!(checkout, mj_core::state::Checkout::Attached { .. })
            && !session
                .project
                .as_ref()
                .is_some_and(|project| project.primary_is_plain_directory())
        {
            Ok(CheckpointExportPolicy::OriginDeltaRaw)
        } else {
            Ok(CheckpointExportPolicy::ReuseUnchangedArchive)
        }
    }

    /// Preflight and remediation must inspect the same repository set.
    fn suspend_repository_specs(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<Vec<mj_core::suspend_consent::WorkerPreflightRepo>> {
        let session = self
            .state
            .sessions
            .get(session_id)
            .context("unknown session")?;
        let checkout = self.state.checkout(session_id)?;
        let export_policy =
            self.explicit_suspend_export_policy_with_executor(session_id, executor)?;
        let repo_specs = match export_policy {
            CheckpointExportPolicy::OriginDelta => match checkout {
                mj_core::state::Checkout::ManagedWorktree { worktree, .. } => {
                    vec![mj_core::suspend_consent::WorkerPreflightRepo {
                        accepted_origin_override: false,
                        id: super::checkpoint::HOST_CHECKOUT_REPOSITORY.to_owned(),
                        path: worktree.worktree_root.clone(),
                        raw: false,
                        exclude_commits: None,
                        keep_dir: Some(mj_checkpoint::checkpoint::checkout_keep_dir(
                            &worktree.worktree_root,
                        )),
                        origin_override: origin_delta::managed_origin_override(worktree),
                    }]
                }
                mj_core::state::Checkout::ManagedWorkspace => {
                    let bundle = session
                        .project_bundle(&self.config)
                        .context("session bundle is missing")?;
                    let (backend, _) = self.worker_placement(session_id)?;
                    let workspace_root =
                        PathBuf::from(crate::controller::network_git::workspace_root(
                            &backend,
                            session.container_workspace.as_deref(),
                            &session.id,
                        ));
                    bundle
                        .repositories
                        .iter()
                        .map(|repository| -> Result<_> {
                            let path = workspace_root.join(&repository.destination);
                            Ok(mj_core::suspend_consent::WorkerPreflightRepo {
                                accepted_origin_override: false,
                                id: repository.id.clone(),
                                keep_dir: Some(mj_checkpoint::checkpoint::checkout_keep_dir(&path)),
                                path,
                                raw: false,
                                exclude_commits: None,
                                origin_override: None,
                            })
                        })
                        .collect::<Result<Vec<_>>>()?
                }
                _ => Vec::new(),
            },
            CheckpointExportPolicy::OriginDeltaCutoff => {
                let cutoff = super::backend::session_history_cutoff(session)?;
                let mut exclude_commits = Vec::new();
                if let Some(cutoff) = cutoff {
                    exclude_commits.push(cutoff.head);
                    if let Some(base) = cutoff.base
                        && !exclude_commits.contains(&base)
                    {
                        exclude_commits.push(base);
                    }
                }
                match checkout {
                    mj_core::state::Checkout::ManagedWorktree { worktree, .. } => {
                        let path = worktree.worktree_root.clone();
                        vec![mj_core::suspend_consent::WorkerPreflightRepo {
                            accepted_origin_override: false,
                            id: super::checkpoint::HOST_CHECKOUT_REPOSITORY.to_owned(),
                            keep_dir: Some(mj_checkpoint::checkpoint::checkout_keep_dir(&path)),
                            path,
                            raw: false,
                            exclude_commits: Some(exclude_commits),
                            origin_override: None,
                        }]
                    }
                    mj_core::state::Checkout::Attached { path } => {
                        let path = path.to_path_buf();
                        vec![mj_core::suspend_consent::WorkerPreflightRepo {
                            accepted_origin_override: false,
                            id: super::checkpoint::HOST_CHECKOUT_REPOSITORY.to_owned(),
                            keep_dir: Some(mj_checkpoint::checkpoint::checkout_keep_dir(&path)),
                            path,
                            raw: false,
                            exclude_commits: Some(exclude_commits),
                            origin_override: None,
                        }]
                    }
                    mj_core::state::Checkout::ManagedWorkspace => {
                        if let Some(bundle) = session.project_bundle(&self.config) {
                            let (backend, _) = self.worker_placement(session_id)?;
                            let workspace_root =
                                PathBuf::from(crate::controller::network_git::workspace_root(
                                    &backend,
                                    session.container_workspace.as_deref(),
                                    &session.id,
                                ));
                            bundle
                                .repositories
                                .iter()
                                .map(|repository| -> Result<_> {
                                    let path = workspace_root.join(&repository.destination);
                                    Ok(mj_core::suspend_consent::WorkerPreflightRepo {
                                        accepted_origin_override: false,
                                        id: repository.id.clone(),
                                        keep_dir: Some(
                                            mj_checkpoint::checkpoint::checkout_keep_dir(&path),
                                        ),
                                        path,
                                        raw: false,
                                        exclude_commits: Some(exclude_commits.clone()),
                                        origin_override: None,
                                    })
                                })
                                .collect::<Result<Vec<_>>>()?
                        } else {
                            let fallback_id = session
                                .checkout
                                .as_ref()
                                .map(|exact| exact.repository_id.clone())
                                .unwrap_or_else(|| "workspace".to_owned());
                            session
                                .target
                                .as_deref()
                                .and_then(|locator| {
                                    backend_locator(locator, session, &self.config).ok().map(
                                        |backend| {
                                            PathBuf::from(targets::workspace_root(
                                                &backend, None, session_id,
                                            ))
                                        },
                                    )
                                })
                                .into_iter()
                                .map(|path| -> Result<_> {
                                    Ok(mj_core::suspend_consent::WorkerPreflightRepo {
                                        accepted_origin_override: false,
                                        id: fallback_id.clone(),
                                        keep_dir: Some(
                                            mj_checkpoint::checkpoint::checkout_keep_dir(&path),
                                        ),
                                        path,
                                        raw: false,
                                        exclude_commits: Some(exclude_commits.clone()),
                                        origin_override: None,
                                    })
                                })
                                .collect::<Result<Vec<_>>>()?
                        }
                    }
                    mj_core::state::Checkout::Borrowed { .. } => Vec::new(),
                }
            }
            CheckpointExportPolicy::OriginDeltaRaw => checkout
                .project_directory()
                .into_iter()
                .map(|dir| mj_core::suspend_consent::WorkerPreflightRepo {
                    accepted_origin_override: false,
                    id: super::checkpoint::HOST_CHECKOUT_REPOSITORY.to_owned(),
                    path: dir.to_path_buf(),
                    raw: true,
                    exclude_commits: None,
                    keep_dir: None,
                    origin_override: None,
                })
                .collect(),
            _ => Vec::new(),
        };

        Ok(repo_specs)
    }

    pub fn resolve_suspend_blockers(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<mj_core::suspend_consent::ResolveSuspendBlockersResponse> {
        let repositories = self.suspend_repository_specs(session_id, executor)?;
        let spec = mj_core::suspend_consent::WorkerResolveBlockersSpec { repositories };
        let session = self
            .state
            .sessions
            .get(session_id)
            .context("unknown session")?;
        let result = if let Some(locator) = session
            .target
            .as_deref()
            .filter(|locator| !matches!(locator, mj_core::state::TargetLocator::LocalBare { .. }))
        {
            let backend = backend_locator(locator, session, &self.config)?;
            let bytes = serde_json::to_vec(&spec)?;
            mj_core::runtime::off_async_worker(
                || -> Result<mj_core::suspend_consent::WorkerResolveBlockersResult> {
                    let command =
                        crate::checkpoint_transfer::resolve_suspend_blockers_stdin_command(
                            &backend, session_id,
                        )?;
                    let mut output =
                        executor.execute_with_stdin(&command, &mut std::io::Cursor::new(&bytes))?;
                    if output.status != 0
                        && String::from_utf8_lossy(&output.stderr)
                            .contains("unrecognized subcommand 'resolve-suspend-blockers'")
                    {
                        let worker =
                            super::worker_binary::WorkerInstall::for_target(&backend, executor)?;
                        let staging = super::worker_binary::stage_worker_binary_for_upgrade(
                            executor, &backend, session_id, &worker,
                        )?;
                        let command = crate::checkpoint_transfer::resolve_suspend_blockers_stdin_command_with_binary(&backend, session_id, &staging)?;
                        output = executor
                            .execute_with_stdin(&command, &mut std::io::Cursor::new(&bytes))?;
                    }
                    ensure!(
                        output.status == 0,
                        "resolve suspend blockers failed: {}",
                        String::from_utf8_lossy(&output.stderr)
                    );
                    serde_json::from_slice(&output.stdout)
                        .context("decode resolve suspend blockers result")
                },
            )?
        } else {
            let git = super::worktree::ExecutorGit::local(executor);
            mj_core::runtime::off_async_worker(|| {
                mj_checkpoint::snapshot::resolve_worker_suspend_blockers(&git, &spec)
            })?
        };
        Ok(mj_core::suspend_consent::ResolveSuspendBlockersResponse {
            cleared_hidden_paths: result.cleared_hidden_paths,
            moved_worktrees: result.moved_worktrees,
            skipped_worktrees: result.skipped_worktrees,
            preflight: self.suspend_preflight(session_id, false, false, false, executor)?,
        })
    }

    pub fn suspend_preflight(
        &self,
        session_id: &str,
        dry_run: bool,
        without_checkpoint: bool,
        history_only: bool,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<mj_core::suspend_consent::SuspendPreflight> {
        self.checkpoint_preflight(
            session_id,
            dry_run,
            without_checkpoint,
            history_only,
            (None, None),
            executor,
        )
        .map(|(preflight, _)| preflight)
    }

    pub(super) fn checkpoint_preflight(
        &self,
        session_id: &str,
        dry_run: bool,
        without_checkpoint: bool,
        history_only: bool,
        capture: PreflightCapture<'_>,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<(
        mj_core::suspend_consent::SuspendPreflight,
        Vec<(PathBuf, u64)>,
    )> {
        let (move_keep, accepted_origins) = capture;
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?
            .clone();
        let existing_checkpoint = session.checkpoint.as_deref().map(|checkpoint| {
            let verified = verify_installed_checkpoint_gate(session_id, checkpoint).is_ok();
            let age_seconds = chrono::DateTime::parse_from_rfc3339(&checkpoint.created_at)
                .ok()
                .map(|created| {
                    chrono::Utc::now()
                        .signed_duration_since(created.with_timezone(&chrono::Utc))
                        .num_seconds()
                        .max(0) as u64
                });
            mj_core::suspend_consent::ExistingCheckpointSummary {
                verified,
                created_at: Some(checkpoint.created_at.clone()),
                age_seconds,
            }
        });

        let mut preflight = mj_core::suspend_consent::SuspendPreflight {
            session_id: session_id.to_owned(),
            owning_children_to_suspend: self.state.suspendable_owned_child_ids(session_id).len(),
            existing_checkpoint,
            ..Default::default()
        };

        if without_checkpoint || history_only {
            return Ok((preflight, Vec::new()));
        }

        let is_remote_target = session.target.as_deref().is_some_and(|locator| {
            !matches!(locator, mj_core::state::TargetLocator::LocalBare { .. })
        });
        let mut repo_specs = self.suspend_repository_specs(session_id, executor)?;
        if let Some(origins) = accepted_origins {
            for repo in &mut repo_specs {
                if let Some(mj_core::relay::protocol::AcceptedOrigin::Url(url)) =
                    origins.get(&repo.id)
                {
                    repo.origin_override = Some(url.clone());
                    repo.accepted_origin_override = true;
                }
            }
        }

        if !repo_specs.is_empty() {
            if is_remote_target {
                let locator = session
                    .target
                    .as_deref()
                    .context("remote target locator missing")?;
                let backend = backend_locator(locator, &session, &self.config)?;
                let root = targets::worker_root(&backend, session_id)?;
                let build_probe = targets::command_on_locator(
                    targets::SshTrafficClass::Control,
                    &backend,
                    session_id,
                    vec![format!("{root}/hel"), "worker".into(), "build-id".into()],
                    "identify worker preflight protocol",
                )?;
                // An exact current build has protocol 105. Unknown builds keep
                // receiving the old preflight shape, which they can parse.
                let include_origins = executor.execute(&build_probe).is_ok_and(|output| {
                    output.status == 0
                        && String::from_utf8_lossy(&output.stdout).trim()
                            == mj_core::worker_build::worker_build_id()
                });
                let mut worker_repositories = repo_specs.clone();
                if !include_origins {
                    for repo in &mut worker_repositories {
                        repo.accepted_origin_override = false;
                    }
                }
                let worker_spec = mj_core::suspend_consent::WorkerSuspendPreflightSpec {
                    session_id: session_id.to_owned(),
                    repositories: worker_repositories,
                    dry_run,
                    include_origins,
                };
                let spec_bytes = serde_json::to_vec(&worker_spec)?;
                let worker_result: mj_core::suspend_consent::WorkerSuspendPreflightResult =
                    mj_core::runtime::off_async_worker(|| -> Result<_> {
                        let command = crate::checkpoint_transfer::suspend_preflight_stdin_command(
                            &backend, session_id,
                        )?;
                        let mut reader = std::io::Cursor::new(&spec_bytes);
                        let mut output = executor.execute_with_stdin(&command, &mut reader)?;
                        if output.status != 0 {
                            let stderr = String::from_utf8_lossy(&output.stderr);
                            if stderr.contains("unrecognized subcommand")
                                && stderr.contains("suspend-preflight")
                            {
                                // Pre-upgrade SSH/container workers lack `suspend-preflight`.
                                // Stage the current worker binary beside `{root}/hel` without
                                // disturbing the running worker, run preflight once, and let
                                // `PreparedWorkerBinary`'s drop guard remove the temporary copy.
                                let worker = super::worker_binary::WorkerInstall::for_target(
                                    &backend, executor,
                                )
                                .context("resolve current worker binary for suspend preflight")?;
                                let staging =
                                    super::worker_binary::stage_worker_binary_for_upgrade(
                                        executor, &backend, session_id, &worker,
                                    )
                                    .context("stage current worker binary for suspend preflight")?;
                                let staged_command = crate::checkpoint_transfer::suspend_preflight_stdin_command_with_binary(
                                    &backend,
                                    session_id,
                                    &staging,
                                )?;
                                let mut retry_reader = std::io::Cursor::new(&spec_bytes);
                                output = executor
                                    .execute_with_stdin(&staged_command, &mut retry_reader)?;
                            }
                        }
                        if output.status != 0 {
                            let stderr = String::from_utf8_lossy(&output.stderr);
                            bail!(
                                "target suspend-preflight failed (status {}): {}",
                                output.status,
                                stderr.trim()
                            );
                        }
                        serde_json::from_slice(&output.stdout)
                            .context("decode target suspend-preflight result")
                    })?;
                preflight.untracked = worker_result.untracked;
                for repo in &repo_specs {
                    let accepted = match worker_result
                        .accepted_origins
                        .as_ref()
                        .and_then(|origins| origins.get(&repo.id))
                    {
                        Some(Some(origin)) => {
                            mj_core::relay::protocol::AcceptedOrigin::Url(origin.clone())
                        }
                        Some(None) => mj_core::relay::protocol::AcceptedOrigin::NoOrigin,
                        // Before 105 the inventory omitted origins. Passing a managed
                        // inventory proves an origin was present; raw is retained and
                        // cutoff capture uses explicit commits instead of a remote.
                        None if repo.raw || repo.exclude_commits.is_some() => {
                            mj_core::relay::protocol::AcceptedOrigin::NotAccepted
                        }
                        None => mj_core::relay::protocol::AcceptedOrigin::PresentUrlUnknown,
                    };
                    preflight.accepted_origins.insert(repo.id.clone(), accepted);
                }
                preflight.nested_repositories = worker_result.nested_repositories;
                preflight.untracked_stashes = worker_result.untracked_stashes;
                preflight.keep_dir_entries = worker_result.keep_dir_entries;
                preflight.keep_dir_bytes = worker_result.keep_dir_bytes;
                preflight.operations = worker_result.operations;
                preflight.raw = worker_result.raw;
                preflight.blockers = worker_result
                    .blockers
                    .into_iter()
                    .map(|mut blocker| {
                        blocker.kind = blocker.normalized_kind().to_owned();
                        blocker
                    })
                    .collect();
                preflight.dry_run = worker_result.dry_run;
            } else {
                let git = super::worktree::ExecutorGit::local(executor);
                let mut git_delta_total: Option<u64> = if dry_run { Some(0) } else { None };
                let mut git_delta_unavailable: Option<String> = None;
                let mut total_keep_bytes: u64 = 0;

                mj_core::runtime::off_async_worker(|| -> Result<_> {
                    for repo in &repo_specs {
                        let mut input = if repo.raw {
                            mj_checkpoint::checkpoint::raw_snapshot_input(
                                &repo.id,
                                &repo.path,
                                None,
                                None,
                                PathBuf::new(),
                            )
                        } else if let Some(exclude_commits) = &repo.exclude_commits {
                            mj_checkpoint::checkpoint::cutoff_snapshot_input(
                                &repo.id,
                                &repo.path,
                                Some(session_id),
                                exclude_commits.clone(),
                                PathBuf::new(),
                            )?
                        } else {
                            mj_checkpoint::checkpoint::managed_clone_snapshot_input(
                                &repo.id,
                                &repo.path,
                                Some(session_id),
                                PathBuf::new(),
                                repo.origin_override.clone(),
                            )?
                        };
                        input.keep_dir = repo.keep_dir.clone();
                        let inventories =
                            mj_checkpoint::snapshot::session_inventory_with_accepted_origin(
                                &git,
                                std::slice::from_ref(&input),
                                repo.accepted_origin_override,
                            )?;
                        let (_, inventory) = inventories
                            .into_iter()
                            .next()
                            .context("session inventory returned no repository")?;
                        let accepted = match inventory.observed_origin.as_ref() {
                            Some(origin) => {
                                mj_core::relay::protocol::AcceptedOrigin::Url(origin.clone())
                            }
                            None => mj_core::relay::protocol::AcceptedOrigin::NoOrigin,
                        };
                        preflight.accepted_origins.insert(repo.id.clone(), accepted);
                        if let Some(keep_dir) = &input.keep_dir {
                            let (keep_entries, keep_bytes) =
                                mj_checkpoint::snapshot::scan_keep_dir(
                                    &inventory.checkout,
                                    keep_dir,
                                )?;
                            preflight.keep_dir_entries.extend(keep_entries);
                            total_keep_bytes = total_keep_bytes.saturating_add(keep_bytes);
                        }
                        if dry_run && git_delta_unavailable.is_none() {
                            if let Some(op) = &inventory.operation {
                                git_delta_total = None;
                                git_delta_unavailable = Some(format!(
                                    "Git size estimate unavailable during {}",
                                    op.kind
                                ));
                            } else {
                                match mj_checkpoint::snapshot::estimate_repository_delta(
                                    &git, &input,
                                ) {
                                    Ok(est) => {
                                        if let (Some(acc), Some(bytes)) =
                                            (git_delta_total, est.total_bytes)
                                        {
                                            git_delta_total = Some(acc.saturating_add(bytes));
                                        } else {
                                            git_delta_total = None;
                                        }
                                    }
                                    Err(err) => {
                                        git_delta_total = None;
                                        git_delta_unavailable =
                                            Some(format!("Git size estimate unavailable: {err}"));
                                    }
                                }
                            }
                        }

                        preflight.untracked.extend(inventory.untracked);
                        preflight
                            .nested_repositories
                            .extend(inventory.nested_repositories);
                        preflight.untracked_stashes.extend(
                            inventory.untracked_stashes.into_iter().map(|s| {
                                mj_core::suspend_consent::SuspendUntrackedStash {
                                    checkout: s.checkout,
                                    commit: s.value.commit,
                                    message: s.value.message,
                                }
                            }),
                        );
                        if let Some(op) = inventory.operation {
                            preflight.operations.push(op);
                        }
                        preflight.raw |= inventory.raw;
                        preflight
                            .blockers
                            .extend(inventory.blockers.into_iter().map(|b| {
                                mj_core::suspend_consent::SuspendBlocker {
                                    kind: b.kind.kind_code().to_owned(),
                                    paths: b
                                        .paths
                                        .into_iter()
                                        .map(|p| {
                                            if p.value.is_relative()
                                                && !p.checkout.checkout_path.as_os_str().is_empty()
                                            {
                                                p.checkout
                                                    .checkout_path
                                                    .join(&p.value)
                                                    .display()
                                                    .to_string()
                                            } else {
                                                p.value.display().to_string()
                                            }
                                        })
                                        .collect(),
                                    remedy: b.remedy,
                                }
                            }));
                    }
                    Ok(())
                })?;

                preflight.keep_dir_bytes = total_keep_bytes;
                if dry_run {
                    preflight.dry_run = Some(mj_core::suspend_consent::DryRunEstimate {
                        git_delta_bytes: git_delta_total,
                        git_delta_unavailable_reason: git_delta_unavailable,
                        session_state_bytes: None,
                        keep_dir_bytes: total_keep_bytes,
                        transfer_route: None,
                    });
                }
            }
        } else if dry_run {
            preflight.dry_run = Some(mj_core::suspend_consent::DryRunEstimate {
                git_delta_bytes: None,
                git_delta_unavailable_reason: None,
                session_state_bytes: None,
                keep_dir_bytes: 0,
                transfer_route: None,
            });
        }

        let mut skip_keep_sizes = Vec::new();
        if let Some(keep) = move_keep {
            skip_keep_sizes.extend(
                keep.skipped_paths()
                    .iter()
                    .cloned()
                    .map(|path| (path, 0_u64)),
            );
            let keep_roots = repo_specs
                .iter()
                .filter_map(|repo| Some((repo.id.as_str(), repo.keep_dir.as_deref()?)))
                .collect::<std::collections::BTreeMap<_, _>>();
            preflight.keep_dir_entries.retain(|entry| {
                let Some(root) = keep_roots.get(entry.checkout.repository_id.as_str()) else {
                    return true;
                };
                if let Some(relative) = keep.relative_path(root, &entry.path) {
                    for (skip, bytes) in &mut skip_keep_sizes {
                        if relative.starts_with(skip) {
                            *bytes = bytes.saturating_add(entry.bytes);
                        }
                    }
                }
                !keep.carries(root, &entry.path)
            });
            preflight.keep_dir_bytes = preflight
                .keep_dir_entries
                .iter()
                .map(|entry| entry.bytes)
                .sum();
            if let Some(estimate) = &mut preflight.dry_run {
                estimate.keep_dir_bytes = preflight.keep_dir_bytes;
            }
        }
        Ok((preflight, skip_keep_sizes))
    }

    pub fn preflight_origin_delta_suspension(
        &self,
        session_id: &str,
        consent: &mj_core::suspend_consent::SuspendConsent,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<std::collections::BTreeMap<String, mj_core::relay::protocol::AcceptedOrigin>> {
        self.check_origin_delta_preflight(session_id, consent, None, None, executor)
    }

    fn check_origin_delta_preflight(
        &self,
        session_id: &str,
        consent: &mj_core::suspend_consent::SuspendConsent,
        move_keep: Option<&mj_core::session_keep::MoveKeep>,
        accepted_origins: Option<
            &std::collections::BTreeMap<String, mj_core::relay::protocol::AcceptedOrigin>,
        >,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<std::collections::BTreeMap<String, mj_core::relay::protocol::AcceptedOrigin>> {
        if consent.without_checkpoint || consent.history_only {
            return Ok(Default::default());
        }
        if !matches!(
            self.explicit_suspend_export_policy_with_executor(session_id, executor)?,
            CheckpointExportPolicy::OriginDelta | CheckpointExportPolicy::OriginDeltaCutoff
        ) {
            return Ok(*self
                .checkpoint_preflight(
                    session_id,
                    false,
                    false,
                    false,
                    (move_keep, accepted_origins),
                    executor,
                )?
                .0
                .accepted_origins);
        }
        let (preflight, _) = self.checkpoint_preflight(
            session_id,
            false,
            false,
            false,
            (move_keep, accepted_origins),
            executor,
        )?;
        if preflight.has_blockers() {
            return Err(mj_core::refusal::Refusal::precondition(
                mj_core::suspend_consent::format_suspend_blockers(&preflight.blockers),
            )
            .into());
        }
        for op in &preflight.operations {
            if !consent.abort_operations.covers(op) {
                return Err(mj_core::refusal::Refusal::precondition(format!(
                    "in-progress {} requires `--abort-operation` consent before suspending",
                    op.kind
                ))
                .into());
            }
        }
        let mut uncovered_paths = Vec::new();
        for item in match preflight.shown_untracked_consent() {
            mj_core::suspend_consent::UntrackedConsent::Shown(items) => items,
            _ => Vec::new(),
        } {
            if !consent.discard_untracked.covers(&item) {
                let display = match &item {
                    mj_core::suspend_consent::UntrackedItem::Path { path, .. }
                    | mj_core::suspend_consent::UntrackedItem::NestedRepository { path, .. } => {
                        path.display().to_string()
                    }
                    mj_core::suspend_consent::UntrackedItem::KeepDirFile { path, .. } => {
                        format!(".mj/keep/{}", path.display())
                    }
                    mj_core::suspend_consent::UntrackedItem::Stash {
                        commit, message, ..
                    } => {
                        format!("stash {} ({message})", &commit[..commit.len().min(8)])
                    }
                };
                uncovered_paths.push(display);
            }
        }
        if !uncovered_paths.is_empty() {
            let format_refusal = if move_keep.is_some() {
                mj_core::suspend_consent::format_move_untracked_refusal
            } else {
                mj_core::suspend_consent::format_untracked_refusal
            };
            return Err(mj_core::refusal::Refusal::precondition(format_refusal(
                uncovered_paths.len(),
                &uncovered_paths,
            ))
            .into());
        }
        Ok(*preflight.accepted_origins)
    }

    pub fn record_origin_delta_suspend_acceptance(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        let parked = self
            .state
            .sessions
            .get(session_id)
            .context("unknown session")?
            .state
            == SessionState::Parked;
        if parked
            || matches!(
                self.explicit_suspend_export_policy_with_executor(session_id, executor)?,
                CheckpointExportPolicy::OriginDelta | CheckpointExportPolicy::OriginDeltaCutoff
            )
        {
            OriginDeltaSuspend::load(self, session_id, executor)?.accept(executor, parked)?;
        }
        Ok(())
    }

    pub fn clear_origin_delta_suspend_acceptance(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        let (backend, _) = self.worker_placement(session_id)?;
        origin_delta::clear_suspend_records_at_target(&backend, session_id, executor)
    }

    /// Checkpoint, ask the harness to close, and only then tear down the exact
    /// provisioned target. Checkpoint failure is deliberately non-destructive,
    /// except when the checkpoint's worker restart left no live worker: that
    /// records `Error` and keeps the target for a later resume or forced close.
    pub async fn suspend_session(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
    ) -> Result<()> {
        self.suspend_session_controlled(admission, session_id, &ProcessExecutor)
            .await
    }

    pub async fn suspend_session_controlled(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        if !self
            .state
            .owns_environment(session_id)
            .context("session has no environment binding")?
        {
            return self
                .suspend_subagent_controlled(admission, session_id, executor, None, None)
                .await
                .map(|_| ());
        }
        let export_policy =
            self.explicit_suspend_export_policy_with_executor(session_id, executor)?;
        let default_consent = mj_core::suspend_consent::SuspendConsent::default();
        if self
            .suspend_session_controlled_with_manager(
                admission,
                session_id,
                executor,
                None,
                None,
                SourceTargetDisposition::Destroy,
                export_policy,
                &default_consent,
                None,
                None,
                LatchExclusivity::Interrupt,
                None,
                SuspendSettlement::Suspend,
            )
            .await?
        {
            let (gate, _) = admission.gate_and_session();
            let sync_exclusion = gate.project_memory_sync_slot(session_id).checkpoint().await;
            self.cleanup_stopped_target(session_id, executor, &sync_exclusion)?;
        }
        Ok(())
    }

    fn ensure_suspend_target_running(
        &self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        let record = self
            .state
            .sessions
            .get(session_id)
            .context("unknown session")?;
        let Some(target) = &record.target else {
            return Ok(());
        };
        let recover = || {
            let backend = backend_locator(target, record, &self.config)?;
            let Some(plan) = targets::target_recovery_plan(&backend, session_id)? else {
                return Ok(None);
            };
            let owner = crate::worker_lifecycle::WorkerPermit::acquire(session_id, admission)?;
            owner.verify_cached_target(&self.state)?;
            executor.begin_resumable_work()?;
            let result = mj_core::runtime::off_async_worker(|| {
                targets::ensure_recovery_target_running(executor, Some(&plan))
            });
            let result = match result {
                Err(error)
                    if record.state == SessionState::Closing
                        && executor.cancellation_requested()
                        && !executor.shutdown_interrupted() =>
                {
                    // The current suspend can settle cancellation once it can
                    // read the target's records. Keep target recovery resumable.
                    mj_core::runtime::off_async_worker(|| {
                        targets::ensure_recovery_target_running(
                            &executor.shutdown_only(),
                            Some(&plan),
                        )
                    })
                    .with_context(|| {
                        format!("recover suspend target after interrupted probe: {error:#}")
                    })
                }
                result => result,
            };
            executor.end_resumable_work("continue suspend on retained target")?;
            result.map(Some)
        };
        let recovered = if record.state == SessionState::Closing {
            recover().context(LifecycleFailureReason::SuspendPending)?
        } else {
            recover()?
        };
        if recovered == Some(targets::TargetRecoveryOutcome::Missing) {
            return Err(mj_core::refusal::Refusal::precondition(
                "The retained suspend target is missing. Resume the session to recover its runtime.",
            ).into());
        }
        Ok(())
    }

    fn record_suspend_cancellation(
        attempt: &OriginDeltaSuspend,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<String> {
        if let Some(reason) = attempt.restart_reason(executor)? {
            return Ok(reason);
        }
        let reason = if attempt.already_quiescent() {
            "operation cancelled before parked capture"
        } else {
            "suspend was cancelled"
        };
        attempt.record_restart(&anyhow::anyhow!(reason), executor)?;
        Ok(reason.to_owned())
    }

    #[allow(clippy::too_many_arguments)] // Session ownership is an explicit capability.
    pub async fn suspend_session_managed_controlled(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: &SessionManagerControl,
        consent: &mj_core::suspend_consent::SuspendConsent,
        before_close: Option<BeforeClose>,
        settlement: SuspendSettlement,
    ) -> Result<bool> {
        consent.validate()?;
        if consent.without_checkpoint {
            return crate::worker_lifecycle::run_admitted(admission, session_id, async {
                {
                    let _sync_exclusion = manager.hold_live_sync(session_id).await?;
                    self.verify_existing_checkpoint_for_without_checkpoint(
                        session_id,
                        consent.confirm_no_checkpoint,
                        executor,
                    )?;
                }
                if let Some(before_close) = before_close
                    && let Err(error) = before_close.await
                {
                    if executor.cancellation_requested() {
                        return Err(error);
                    }
                    let warning = format!(
                        "Stopping sub-agents before suspend without checkpoint failed for session {session_id}: {error:#}. Continuing best-effort teardown."
                    );
                    tracing::warn!(session_id, warning, "suspend without checkpoint warning");
                    executor.notify_notice(&warning);
                }
                let _sync_exclusion = manager.hold_live_sync(session_id).await?;
                let outcome = self.suspend_without_checkpoint_with(
                    session_id,
                    consent.confirm_no_checkpoint,
                    executor,
                    |record| settlement.without_checkpoint(record),
                )?;
                for warning in &outcome.warnings {
                    tracing::warn!(session_id, warning, "suspend without checkpoint warning");
                    executor.notify_notice(warning);
                }
                Ok(outcome.deferred)
            })
            .await;
        }
        if settlement == SuspendSettlement::Suspend {
            self.ensure_suspend_target_running(admission, session_id, executor)?;
        }
        let export_policy = if consent.history_only {
            CheckpointExportPolicy::HistoryOnly
        } else {
            self.explicit_suspend_export_policy_with_executor(session_id, executor)?
        };
        self.suspend_session_controlled_with_manager(
            admission,
            session_id,
            executor,
            Some(manager),
            None,
            SourceTargetDisposition::Destroy,
            export_policy,
            consent,
            before_close,
            None,
            LatchExclusivity::Interrupt,
            None,
            settlement,
        )
        .await
    }

    /// Seal a session handoff while retaining the existing target and full
    /// recovery checkpoint. Restart keeps the profile and destination.
    ///
    /// An `automatic` Restart, which nobody asked for, never interrupts work:
    /// a session that is working makes it fail with a deferral instead (see
    /// [`super::checkpoint::checkpoint_was_deferred`]) and stays running.
    pub async fn suspend_session_for_restart(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: &SessionManagerControl,
        before_close: Option<BeforeClose>,
        automatic: bool,
    ) -> Result<()> {
        self.suspend_session_controlled_with_manager(
            admission,
            session_id,
            executor,
            Some(manager),
            None,
            SourceTargetDisposition::RetainForInPlaceSwap,
            if automatic {
                CheckpointExportPolicy::Always
            } else {
                CheckpointExportPolicy::SessionHandoff
            },
            &mj_core::suspend_consent::SuspendConsent::default(),
            before_close,
            None,
            if automatic {
                LatchExclusivity::Idle
            } else {
                LatchExclusivity::Interrupt
            },
            None,
            SuspendSettlement::TemporaryStop,
        )
        .await?;
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) async fn suspend_session_for_move(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: &SessionManagerControl,
        operation: &mut mj_core::state::MoveOperation,
        preparation: Option<&mj_core::state::MovePreparation>,
        disposition: SourceTargetDisposition,
        mut source_relay: super::move_session::MoveSourceRelay,
    ) -> Result<bool> {
        let retained = source_relay.owner();
        crate::worker_lifecycle::run_with_owner(
            admission,
            session_id,
            "suspend session for move",
            executor,
            retained,
            async {
                self.prepare_move_source_checkpoint(
                    admission,
                    session_id,
                    executor,
                    manager,
                    operation,
                    &mut source_relay,
                )
                .await?;
                let export_policy = if operation.in_place
                    && disposition == SourceTargetDisposition::RetainForInPlaceSwap
                {
                    CheckpointExportPolicy::SessionHandoff
                } else if !operation.in_place {
                    // Cross-target Move captures with the same OriginDelta
                    // quiescence and policy as suspend, keeping the archive on
                    // the source target for direct streaming to destination.
                    self.explicit_suspend_export_policy_with_executor(session_id, executor)?
                } else {
                    CheckpointExportPolicy::ReuseUnchangedArchive
                };
                let exclusivity = if operation.quota_stop_reason.is_some() {
                    LatchExclusivity::Quota
                } else {
                    LatchExclusivity::Interrupt
                };
                let consent = operation.selection.consent.clone();
                self.suspend_session_controlled_with_manager(
                    admission,
                    session_id,
                    executor,
                    Some(manager),
                    Some((operation, preparation)),
                    disposition,
                    export_policy,
                    &consent,
                    None,
                    source_relay.take(),
                    exclusivity,
                    None,
                    SuspendSettlement::TemporaryStop,
                )
                .await
            },
        )
        .await
    }

    #[allow(clippy::too_many_arguments)]
    async fn suspend_session_controlled_with_manager(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        mut move_intent: Option<(
            &mut mj_core::state::MoveOperation,
            Option<&mj_core::state::MovePreparation>,
        )>,
        disposition: SourceTargetDisposition,
        checkpoint_export_policy: CheckpointExportPolicy,
        consent: &mj_core::suspend_consent::SuspendConsent,
        before_close: Option<BeforeClose>,
        mut held_relay: Option<super::checkpoint::ControllerRelayLease>,
        exclusivity: LatchExclusivity,
        harness_failure: Option<&mj_core::relay::WorkerHarnessStartupFailure>,
        settlement: SuspendSettlement,
    ) -> Result<bool> {
        let owning_suspend = settlement == SuspendSettlement::Suspend
            && move_intent.is_none()
            && disposition == SourceTargetDisposition::Destroy;
        let restart_handoff =
            move_intent.is_none() && disposition == SourceTargetDisposition::RetainForInPlaceSwap;
        let plain_directory = owning_suspend
            && self
                .state
                .sessions
                .get(session_id)
                .and_then(|session| session.project.as_ref())
                .is_some_and(|project| project.primary_is_plain_directory());
        let result = crate::worker_lifecycle::run_admitted(admission, session_id, async {
            crate::worker_lifecycle::require(session_id)?.verify_cached_target(&self.state)?;
            let previous = self
                .state
                .sessions
                .get(session_id)
                .with_context(|| format!("unknown session {session_id}"))?
                .clone();
            let is_origin_delta = !restart_handoff;
            let user_cancelled =
                || executor.cancellation_requested() && !executor.shutdown_interrupted();
            // After a person cancels, the stop's records and worker still need
            // their cleanup, but daemon shutdown must still be able to end it.
            let cleanup = executor.shutdown_only();
            let yield_origin_delta_preflight = move_intent.is_some() && is_origin_delta;
            if yield_origin_delta_preflight {
                executor.begin_resumable_work()?;
            }
            let load_origin_delta = || {
                if user_cancelled() {
                    OriginDeltaSuspend::load(self, session_id, &cleanup)
                } else {
                    OriginDeltaSuspend::load(self, session_id, executor)
                }
            };
            let origin_delta = if is_origin_delta {
                load_origin_delta().map(Some)
            } else if previous.state == SessionState::Closing && before_close.is_some() {
                load_origin_delta().map(|attempt| attempt.already_quiescent().then_some(attempt))
            } else {
                Ok(None)
            };
            let preflight_result = (|| -> Result<_> {
                let mut capture_consent = consent.capture_consent();
                if is_origin_delta
                    && let Some((operation, _)) = move_intent.as_ref()
                    && !operation.in_place
                {
                    capture_consent.move_keep = Some(self.move_keep_selection(
                        &previous,
                        &operation.selection,
                        executor,
                    )?);
                }
                if let Ok(Some(attempt)) = &origin_delta
                    && (!attempt.accepted()
                        || (before_close.is_none() && !attempt.request_recorded()))
                {
                    let accepted_origins = if let Some((operation, _)) = move_intent.as_ref() {
                        operation.accepted_origins.clone()
                    } else {
                        crate::database::load_closing_accepted_origins(session_id)?
                    };
                    self.check_origin_delta_preflight(
                        session_id,
                        consent,
                        capture_consent.move_keep.as_ref(),
                        (!accepted_origins.is_empty()).then_some(&accepted_origins),
                        executor,
                    )?;
                }
                Ok(capture_consent)
            })();
            if yield_origin_delta_preflight {
                executor.end_resumable_work("persist Move source stop")?;
            }
            let mut origin_delta = origin_delta?;
            if !owning_suspend
                && let Some(attempt) = origin_delta
                    .as_ref()
                    .filter(|attempt| attempt.already_quiescent())
                && user_cancelled()
            {
                return Err(self
                    .restart_after_refused_origin_delta(
                        admission,
                        session_id,
                        executor,
                        manager,
                        attempt,
                        &previous,
                        anyhow::anyhow!("operation cancelled before parked capture"),
                    )
                    .await);
            }
            let legacy_closing_intent = previous.state == SessionState::Closing
                && origin_delta
                    .as_ref()
                    .is_some_and(|attempt| !attempt.accepted());
            let capture_consent = match preflight_result {
                Ok(consent) => consent,
                Err(error) => {
                    if let Some(attempt) =
                        origin_delta.as_ref().filter(|attempt| attempt.accepted())
                    {
                        // The stop request may still be draining the old worker.
                        // Keep its durable intent until recovery has settled it.
                        if attempt.request_recorded()
                            && !attempt.already_quiescent()
                            && let Err(wait_error) = attempt.wait_for_stop(executor).await
                        {
                            return Err(
                                error.context(format!("wait for accepted suspend: {wait_error:#}"))
                            );
                        }
                        drop(held_relay.take());
                        return Err(self
                            .restart_after_refused_origin_delta(
                                admission, session_id, executor, manager, attempt, &previous, error,
                            )
                            .await);
                    }
                    let error = if legacy_closing_intent {
                        mj_core::refusal::Refusal::precondition(format!(
                            "suspend requested before the upgrade needs consent: {error:#}"
                        ))
                        .into()
                    } else {
                        error
                    };
                    if previous.state == SessionState::Closing {
                        let record = self.state.sessions.get_mut(session_id).unwrap();
                        apply_close_checkpoint_failure(
                            record,
                            &previous,
                            &error,
                            now(),
                            harness_failure,
                        );
                        return Err(self.persist_failed_checkpoint_state_or_restore(
                            session_id, &previous, error,
                        ));
                    }
                    return Err(error);
                }
            };
            if let Some(attempt) = origin_delta.as_mut()
                && !attempt.accepted()
            {
                attempt.accept(executor, previous.state == SessionState::Parked)?;
            }
            let mut relay_sealed = false;
            let accepted_origins = if let Some((operation, _)) = move_intent.as_ref() {
                operation.accepted_origins.clone()
            } else {
                crate::database::load_closing_accepted_origins(session_id)?
            };
            let close = async {
                let checkpoint = match self
                    .take_final_checkpoint(
                        admission,
                        session_id,
                        if restart_handoff {
                            "restart"
                        } else if move_intent.is_some() {
                            "move"
                        } else {
                            "suspend"
                        },
                        (plain_directory
                            || checkpoint_export_policy == CheckpointExportPolicy::HistoryOnly)
                            .then(Vec::new),
                        checkpoint_export_policy == CheckpointExportPolicy::HistoryOnly,
                        consent,
                        capture_consent.move_keep.as_ref(),
                        &accepted_origins,
                        executor,
                        manager,
                        &mut origin_delta,
                        &previous,
                        &mut held_relay,
                        before_close,
                        harness_failure,
                        owning_suspend,
                        restart_handoff,
                        exclusivity,
                        &mut relay_sealed,
                    )
                    .await?
                {
                    FinalCheckpointOutcome::Captured(checkpoint) => checkpoint,
                    FinalCheckpointOutcome::LegacySealed(result) => return Ok(result),
                };
                if let Some((operation, _)) = move_intent.as_mut() {
                    let saved = {
                        let mut sealed = previous.clone();
                        sealed.state = SessionState::Closing;
                        operation.recovery_session = Some(sealed);
                        operation.checkpoint = None;
                        operation.source_snapshot = None;
                        operation.updated_at = now();
                        crate::database::save_move_operation(operation)
                    };
                    if let Err(error) = saved {
                        let attempt = origin_delta
                            .as_ref()
                            .context("Move final sync requires quiescence")?;
                        return Err(self
                            .restart_after_refused_origin_delta(
                                admission, session_id, executor, manager, attempt, &previous, error,
                            )
                            .await);
                    }
                    return Ok(false);
                }
                let result = self.settle_final_generation(
                    session_id,
                    checkpoint.generation,
                    executor,
                    settlement,
                    disposition,
                    &checkpoint.sync_exclusion,
                );
                match result {
                    Err(error)
                        if !restart_handoff
                            && self.state.sessions[session_id].state == SessionState::Closing =>
                    {
                        let attempt = origin_delta
                            .as_ref()
                            .context("final suspend sync requires quiescence")?;
                        let error = self
                            .restart_after_refused_origin_delta(
                                admission, session_id, executor, manager, attempt, &previous, error,
                            )
                            .await;
                        if self.state.sessions[session_id].state == SessionState::Closing {
                            self.record_interrupted_close(session_id, &error)?;
                        }
                        Err(error.context(LifecycleFailureReason::Cleanup))
                    }
                    result => result.context(LifecycleFailureReason::Cleanup),
                }
            }
            .await;
            match close {
                Err(error)
                    if !owning_suspend
                        && !relay_sealed
                        && error.downcast_ref::<LifecycleFailureReason>()
                            != Some(&LifecycleFailureReason::SuspendPending)
                        && self.state.sessions[session_id].state == SessionState::Closing =>
                {
                    if let Some(attempt) = origin_delta
                        .as_ref()
                        .filter(|attempt| attempt.already_quiescent())
                    {
                        Err(self
                            .restart_after_refused_origin_delta(
                                admission, session_id, executor, manager, attempt, &previous, error,
                            )
                            .await)
                    } else {
                        Err(error)
                    }
                }
                close => close,
            }
        })
        .await;

        // Explicit rollbacks settle Closing themselves. If an owning Suspend
        // cannot prove settlement, its next retry still owns that intent.
        match result {
            Err(error)
                if owning_suspend
                    && self
                        .state
                        .sessions
                        .get(session_id)
                        .is_some_and(|session| session.state == SessionState::Closing)
                    && error.downcast_ref::<LifecycleFailureReason>()
                        != Some(&LifecycleFailureReason::SuspendPending) =>
            {
                Err(error.context(LifecycleFailureReason::SuspendPending))
            }
            result => result,
        }
    }

    /// Stop the quiescent worker and record the session `Parked`. Admission
    /// is yielded around the stop, which can wait on a hung target, so a
    /// handoff does not wait for it; the readmission is required before the
    /// intent is retired or `Parked` is persisted, so a retired owner never
    /// writes after the handoff closed admission.
    fn park_quiescent_session(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        cleanup: &(impl CommandExecutor + Sync),
        error: &anyhow::Error,
    ) -> Result<()> {
        let (backend, root) = self.worker_placement(session_id)?;
        let owner = crate::worker_lifecycle::require(session_id)?;
        executor.begin_resumable_work()?;
        let stopped = mj_core::runtime::off_async_worker(|| {
            super::worker_binary::stop_worker(&owner, cleanup, &backend, &root)
        });
        executor.end_resumable_work("restore parked session")?;
        stopped?;
        retire_worker_restart_intent(session_id)?;
        let previous = self.state.sessions[session_id].clone();
        let record = self
            .state
            .sessions
            .get_mut(session_id)
            .context("session disappeared during suspend")?;
        record.state = SessionState::Parked;
        record.last_checkpoint_error = Some(format!("{error:#}"));
        record.updated_at = now();
        persist_session_record_transition_or_restore(
            &mut self.state,
            session_id,
            &previous,
            "restore parked session",
            &crate::database::save_checkpoint_rollback,
        )
    }

    /// Remove the stop's records from the target. The session's state is
    /// already persisted, and the remote removal can stall, so admission is
    /// yielded around it. A handoff that closed admission meanwhile leaves the
    /// next daemon to clear them; that is not a failure of this rollback.
    fn clear_suspend_records(
        attempt: &OriginDeltaSuspend,
        executor: &(impl CommandExecutor + Sync),
        cleanup: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        executor.begin_resumable_work()?;
        let cleared = mj_core::runtime::off_async_worker(|| attempt.clear_after_restart(cleanup));
        if executor
            .end_resumable_work("clear suspend records")
            .is_err()
        {
            return Ok(());
        }
        cleared
    }

    #[allow(clippy::too_many_arguments)]
    async fn restart_after_refused_origin_delta(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        attempt: &OriginDeltaSuspend,
        previous: &SessionRecord,
        error: anyhow::Error,
    ) -> anyhow::Error {
        if executor.shutdown_interrupted() {
            return error;
        }
        let cleanup = executor.shutdown_only();
        if attempt.already_quiescent() {
            // Bounded like the failed-launch cleanup it replaces, and ending
            // for daemon shutdown.
            let parked_cleanup =
                cleanup.with_cleanup_timeout(super::FAILED_STARTUP_CLEANUP_TIMEOUT);
            let parked = self
                .park_quiescent_session(session_id, executor, &parked_cleanup, &error)
                .and_then(|()| Self::clear_suspend_records(attempt, executor, &parked_cleanup));
            return match parked {
                Ok(()) => error,
                Err(_) if executor.shutdown_interrupted() => error,
                Err(rollback) => error.context(format!("restore parked session: {rollback:#}")),
            };
        }
        let recovered = async {
            let cancelled = executor.cancellation_requested() && !executor.shutdown_interrupted();
            if cancelled {
                attempt.record_restart(&error, &cleanup)?;
            } else {
                attempt.record_restart(&error, executor)?;
            }
            executor.notify_notice("Restarting the agent in the retained checkout");
            if cancelled {
                // Cancellation ends the suspend. The retained checkout still
                // needs its agent back after quiescence finished.
                // `start_worker` brackets its own admission yields.
                attempt
                    .start_worker(
                        self,
                        admission,
                        session_id,
                        &cleanup,
                        manager,
                        WorkerRunMode::Harness,
                        false,
                        false,
                    )
                    .await?
                    .release();
            } else {
                attempt
                    .start_worker(
                        self,
                        admission,
                        session_id,
                        executor,
                        manager,
                        WorkerRunMode::Harness,
                        false,
                        false,
                    )
                    .await?
                    .release();
            }
            let closing = self.state.sessions[session_id].clone();
            let record = self
                .state
                .sessions
                .get_mut(session_id)
                .context("session disappeared during suspend")?;
            record.state = state_after_unsealed_close(previous);
            record.last_checkpoint_error = Some(format!("{error:#}"));
            record.updated_at = now();
            persist_session_record_transition_or_restore(
                &mut self.state,
                session_id,
                &closing,
                "restore retained session",
                &crate::database::save_checkpoint_rollback,
            )?;
            let cleared = if cancelled {
                Self::clear_suspend_records(attempt, executor, &cleanup)
            } else {
                Self::clear_suspend_records(attempt, executor, executor)
            };
            if let Err(failure) = cleared {
                // A shutdown that stopped this cleanup leaves the records for
                // the next daemon; it is not a failure to warn about.
                if executor.shutdown_interrupted() {
                    return Err(failure);
                }
                tracing::warn!(session_id, %failure, "could not clear worker suspend records");
            }
            anyhow::Ok(())
        }
        .await;
        match recovered {
            Ok(()) => error,
            Err(_) if executor.shutdown_interrupted() => error,
            Err(restart) => error.context(format!("restart the retained session: {restart:#}")),
        }
    }

    /// Restart a retained cross-target Move source in place after tearing down
    /// a failed or interrupted destination (before `DestinationOwns`).
    ///
    /// Returns `Ok(true)` when the source worker and agent were restarted and
    /// `SessionState::Running` was restored; `Ok(false)` when this session did
    /// not use `OriginDeltaSuspend` quiescence (e.g. a legacy sealed source).
    pub(super) async fn restart_retained_move_source(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        previous: &SessionRecord,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<bool> {
        let Some(record) = self.state.sessions.get(session_id) else {
            return Ok(false);
        };
        if record.target.is_none() || !OriginDeltaSuspend::applies(self, session_id, executor)? {
            return Ok(false);
        }
        let attempt = OriginDeltaSuspend::load(self, session_id, executor)?;
        executor.notify_notice("Restarting the source agent in place after failed Move");
        // The Move owns the source placement until rollback is published.
        // The session manager intentionally excludes that placement while
        // Move owns it. Prove worker readiness on the owner's connection.
        let relay = attempt
            .start_worker(
                self,
                admission,
                session_id,
                executor,
                None,
                WorkerRunMode::Harness,
                false,
                false,
            )
            .await?;
        let record = self
            .state
            .sessions
            .get_mut(session_id)
            .context("session disappeared while restarting Move source")?;
        record.state = state_after_unsealed_close(previous);
        record.updated_at = now();
        crate::database::save_checkpoint_rollback(&self.state.sessions[session_id])?;
        relay.release();
        if let Err(cleanup) = attempt.clear_after_restart(executor) {
            tracing::warn!(
                session_id,
                %cleanup,
                "could not clear worker suspend records after restarting Move source"
            );
        }
        Ok(true)
    }

    /// Resume the durable closing state after a controller restart. If the
    /// relay had accepted Close, wait for it and destroy through the exact
    /// installed checkpoint gate. If it had not, take a fresh checkpoint;
    /// the previously installed archive may have become stale after EOF
    /// released its barrier.
    ///
    /// The daemon also closes every live session this way, because it marks
    /// the record `Closing` before the close starts. So the fresh checkpoint's
    /// publication check uses `acknowledge_unpublished_work` as the caller
    /// sent it. A relay already sealed was checked by the close that sealed
    /// it, and that close can only go forward.
    ///
    /// A worker that died because its harness could not open the session is
    /// started again without the harness, and the close finishes from there.
    /// A close that then fails stops that worker, and a failed checkpoint
    /// leaves the session in `Error` rather than running on a worker that
    /// cannot run a turn (#1619).
    #[allow(clippy::too_many_arguments)] // Session ownership is an explicit capability.
    pub async fn recover_interrupted_close_managed(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: &SessionManagerControl,
        consent: &mj_core::suspend_consent::SuspendConsent,
        before_close: Option<BeforeClose>,
        settlement: SuspendSettlement,
        disposition: SourceTargetDisposition,
    ) -> Result<bool> {
        consent.validate()?;
        if consent.without_checkpoint {
            return crate::worker_lifecycle::run_admitted(admission, session_id, async {
                {
                    let _sync_exclusion = manager.hold_live_sync(session_id).await?;
                    self.verify_existing_checkpoint_for_without_checkpoint(
                        session_id,
                        consent.confirm_no_checkpoint,
                        executor,
                    )?;
                }
                if let Some(before_close) = before_close
                    && let Err(error) = before_close.await
                {
                    if executor.cancellation_requested() {
                        return Err(error);
                    }
                    let warning = format!(
                        "Stopping sub-agents before suspend without checkpoint failed for session {session_id}: {error:#}. Continuing best-effort teardown."
                    );
                    tracing::warn!(session_id, warning, "suspend without checkpoint warning");
                    executor.notify_notice(&warning);
                }
                let _sync_exclusion = manager.hold_live_sync(session_id).await?;
                let outcome = self.suspend_without_checkpoint_with(
                    session_id,
                    consent.confirm_no_checkpoint,
                    executor,
                    |record| settlement.without_checkpoint(record),
                )?;
                for warning in &outcome.warnings {
                    tracing::warn!(session_id, warning, "suspend without checkpoint warning");
                    executor.notify_notice(warning);
                }
                Ok(outcome.deferred)
            })
            .await;
        }
        crate::worker_lifecycle::run_admitted(admission, session_id, async {
        let (state, verified) = {
            let session = self
                .state
                .sessions
                .get(session_id)
                .with_context(|| format!("unknown session {session_id}"))?;
            ensure!(
                matches!(
                    session.state,
                    SessionState::Closing | SessionState::Destroying
                ),
                "session {session_id} has no interrupted close to recover"
            );
            (session.state, session.checkpoint.clone())
        };
        if let Some(intent) = crate::database::load_suspend_generation(session_id)? {
            let crate::database::SuspendGeneration::Published { mut generation, history_only } = intent;
            let sync_exclusion = manager.hold_live_sync(session_id).await?;
            if state == SessionState::Closing && self.state.sessions[session_id].target.is_some() {
                let attempt = OriginDeltaSuspend::load(self, session_id, executor)?;
                if let Some(reason) = attempt.restart_reason(executor)? {
                    let previous = self.state.sessions[session_id].clone();
                    let error = self.restart_after_refused_origin_delta(
                        admission, session_id, executor, Some(manager), &attempt, &previous,
                        anyhow::anyhow!(reason),
                    ).await;
                    return Err(if self.state.sessions[session_id].state == SessionState::Closing {
                        error.context(LifecycleFailureReason::SuspendPending)
                    } else {
                        error
                    });
                }
            }
            if disposition == SourceTargetDisposition::RetainForInPlaceSwap {
                let mut phase = "wait for session actor";
                let (mut relay, execution) = read_close_recovery_relay(manager, admission, session_id, &mut phase)
                    .await.context("read worker close state while recovering Restart")
                    .context(LifecycleFailureReason::WorkerContact)?;
                match execution {
                    RelayExecutionState::Closed => relay.release(),
                    RelayExecutionState::Closing => {
                        wait_for_relay_closed(relay.connection_mut()).await?;
                        relay.release();
                    }
                    RelayExecutionState::Idle | RelayExecutionState::Running => {
                        let previous = self.state.sessions[session_id].clone();
                        let mut held_relay = Some(relay);
                        let error = self.rollback_final_capture(
                            admission, session_id, executor, Some(manager), None, &previous,
                            &mut held_relay, anyhow::anyhow!("Restart was interrupted before its checkpoint was sealed; source retained"),
                        ).await;
                        if self.state.sessions[session_id].state == SessionState::Running
                            && crate::database::load_suspend_generation(session_id)?.is_none()
                        {
                            return Ok(false);
                        }
                        return Err(error);
                    }
                }
            }
            let current = crate::database::load_published_generation(session_id)?;
            let early_error = if state == SessionState::Destroying {
                let recovery_message = || {
                    let archive = self.state.sessions[session_id].checkpoint.as_deref()
                        .filter(|archive| verify_installed_checkpoint_gate(session_id, archive).is_ok());
                    match archive {
                        Some(archive) => format!("cleanup cannot verify the live checkpoint; a checkpoint archive from {} still exists; mj destroy will remove the session", archive.created_at),
                        None => "cleanup cannot verify the live checkpoint; no verified checkpoint archive exists; use mj destroy to remove the session".to_owned(),
                    }
                };
                let mirror = current.with_context(recovery_message)?;
                ensure!(mirror.generation >= generation, "{}", recovery_message());
                verify_published_suspend_mirror(
                    session_id,
                    &self.state.sessions[session_id],
                    &self.config,
                    &mirror,
                    history_only,
                    executor,
                    false,
                )
                .with_context(recovery_message)?;
                if mirror.generation > generation {
                    generation = mirror.generation;
                    crate::database::record_suspend_generation(session_id, generation, history_only)?;
                }
                None
            } else {
                match current.as_ref() {
                    Some(mirror) if mirror.generation == generation => verify_published_suspend_mirror(
                        session_id, &self.state.sessions[session_id], &self.config, mirror, history_only, executor, disposition == SourceTargetDisposition::RetainForInPlaceSwap,
                    )
                    .err()
                    .map(|error| anyhow::anyhow!("suspend recovery copy failed verification: {error:#}")),
                    _ => Some(anyhow::anyhow!("suspend recovery copy changed before teardown")),
                }
            };
            let result = if let Some(error) = early_error {
                Err(error)
            } else {
                if let Some(before_close) = before_close {
                    before_close.await?;
                }
                self.settle_final_generation(
                    session_id, generation, executor, settlement, disposition, &sync_exclusion,
                )
            };
            return match result {
                Err(error) if state == SessionState::Closing && self.state.sessions[session_id].state == SessionState::Closing => {
                    let previous = self.state.sessions[session_id].clone();
                    let attempt = OriginDeltaSuspend::load(self, session_id, executor)?;
                    let worker_still_running = !attempt.request_recorded()
                        && !attempt.already_quiescent()
                        && attempt.live_worker_mode(executor)? == Some(WorkerRunMode::Harness);
                    if worker_still_running {
                        if history_only {
                            attempt.start_worker(
                                self, admission, session_id, executor, Some(manager),
                                WorkerRunMode::Harness, true, false,
                            ).await?.release();
                        }
                        if attempt.accepted() {
                            attempt.clear_after_restart(executor)
                                .context("clear unstarted suspend acceptance")?;
                        }
                        let record = self.state.sessions.get_mut(session_id).unwrap();
                        apply_close_checkpoint_failure(record, &previous, &error, now(), None);
                        return Err(self.persist_failed_checkpoint_state_or_restore(session_id, &previous, error));
                    }
                    let error = self.restart_after_refused_origin_delta(
                        admission, session_id, executor, Some(manager), &attempt, &previous, error,
                    ).await;
                    Err(error.context(if self.state.sessions[session_id].state == SessionState::Closing {
                        LifecycleFailureReason::SuspendPending
                    } else {
                        LifecycleFailureReason::Cleanup
                    }))
                }
                result => result.context(LifecycleFailureReason::Cleanup),
            };
        }
        if state == SessionState::Destroying {
            let verified = verified.context("destroying session has no verified checkpoint")?;
            if let Some(before_close) = before_close {
                before_close.await?;
            }
            return self
                .destroy_after_verified_checkpoint(session_id, &verified, executor, settlement)
                .context(LifecycleFailureReason::Cleanup);
        }
        ensure!(
            state == SessionState::Closing,
            "session {session_id} has no relay close to recover"
        );
        if settlement == SuspendSettlement::Suspend {
            self.ensure_suspend_target_running(admission, session_id, executor)?;
        }
        let cancelled = executor.cancellation_requested() && !executor.shutdown_interrupted();
        let cleanup = executor.shutdown_only();
        let has_before_close = before_close.is_some();
        let prepare = || {
            let policy = if consent.history_only {
                Some(CheckpointExportPolicy::HistoryOnly)
            } else if has_before_close {
                Some(if cancelled {
                    self.explicit_suspend_export_policy_with_executor(session_id, &cleanup)?
                } else {
                    self.explicit_suspend_export_policy_with_executor(session_id, executor)?
                })
            } else {
                None
            };
            // Only a durable quiescence acceptance proves this close used the
            // final-sync route. Older Closing intents may have sealed their
            // relay without one and must first ask that relay for its state.
            let resume_origin = policy.is_some()
                && self.state.sessions[session_id].target.is_some()
                && {
                    let attempt = if cancelled {
                        OriginDeltaSuspend::load(self, session_id, &cleanup)?
                    } else {
                        OriginDeltaSuspend::load(self, session_id, executor)?
                    };
                    attempt.already_quiescent() || attempt.accepted()
                };
            anyhow::Ok((policy, resume_origin))
        };
        let (policy, resume_origin) = if settlement == SuspendSettlement::Suspend {
            prepare().context(LifecycleFailureReason::SuspendPending)?
        } else {
            prepare()?
        };
        if let Some(policy) = policy && resume_origin {
            return self.suspend_session_controlled_with_manager(
                admission, session_id, executor, Some(manager), None,
                SourceTargetDisposition::Destroy, policy, consent, before_close, None,
                LatchExclusivity::Interrupt, None, settlement,
            ).await;
        }
        let started = std::time::Instant::now();
        let mut phase = "wait for session actor";
        tracing::info!(
            session_id,
            ?state,
            checkpoint_frontier = ?verified.as_ref().map(|checkpoint| checkpoint.event_frontier),
            "recovering suspension: asking the worker whether its relay was sealed"
        );
        let connection = read_close_recovery_relay(manager, admission, session_id, &mut phase).await;
        let (mut relay, execution, harness_failure) = match connection {
            Ok((relay, execution)) => (relay, execution, None),
            Err(error) => {
                tracing::warn!(
                    session_id,
                    phase,
                    elapsed_ms = started.elapsed().as_millis() as u64,
                    error = format!("{error:#}"),
                    "suspension could not query its worker"
                );
                let probe = self.diagnose_suspension_worker(session_id, phase).await;
                // Only a worker proved dead, whose own exit record says its
                // harness could not open the session, is started again here.
                // Anything else keeps its target and checkpoint untouched.
                let failure = probe
                    .filter(|probe| probe.pids.is_empty() && worker_connect_needs_restart(&error))
                    .and_then(|probe| probe.exit)
                    .and_then(|exit| exit.harness_failed_to_open().cloned());
                let Some(failure) = failure else {
                    return Err(error.context(format!("{phase} while recovering suspension"))
                        .context(LifecycleFailureReason::WorkerContact));
                };
                let (relay, execution) = async {
                    let mut relay = self
                        .reopen_closing_relay_without_harness(
                            admission, session_id, executor, manager, &failure,
                        )
                        .await?;
                    let execution = relay.connection_mut().sync().await?.operational.execution;
                    anyhow::Ok((relay, execution))
                }
                .await
                .with_context(|| {
                    format!("start the worker without its harness, which failed to open: {failure}")
                })
                .context(LifecycleFailureReason::WorkerContact)?;
                (relay, execution, Some(failure))
            }
        };
        tracing::info!(
            session_id,
            ?execution,
            elapsed_ms = started.elapsed().as_millis() as u64,
            "suspension recovery read the worker's execution state"
        );
        let closed = async {
            // Legacy sealed-intent compatibility branch (removable only once
            // the upgrade floor guarantees no older daemon could have left a
            // sealed legacy Closing intent; also serves crashes after seal on
            // the current release): wait out Closing and complete teardown from
            // the already-installed verified checkpoint without any new export.
            match execution {
                RelayExecutionState::Closed => {}
                RelayExecutionState::Closing => {
                    let _closing = ProvisionStageGuard::new(executor, ProvisionStage::Closing);
                    let wait = wait_for_relay_closed(relay.connection_mut()).await;
                    if settlement == SuspendSettlement::Suspend {
                        wait.context(LifecycleFailureReason::SuspendPending)?;
                    } else {
                        wait?;
                    }
                }
                RelayExecutionState::Idle | RelayExecutionState::Running => {
                    relay.release();
                    return self
                        .suspend_session_controlled_with_manager(admission,
                            session_id,
                            executor,
                            Some(manager),
                            None,
                            SourceTargetDisposition::Destroy,
                            match policy {
                                Some(policy) => policy,
                                None if consent.history_only => CheckpointExportPolicy::HistoryOnly,
                                None => self.explicit_suspend_export_policy_with_executor(session_id, executor)?,
                            },
                            consent,
                            before_close,
                            None,
                            LatchExclusivity::Interrupt,
                            harness_failure.as_ref(),
                        settlement,
)
                        .await;
                }
            }
            relay.release();
            if settlement == SuspendSettlement::Suspend {
                return self.finish_observed_sealed_suspend(session_id, verified.as_deref(), executor);
            }
            let verified = verified.context("closed relay has no verified checkpoint")?;
            // The relay is sealed already, so this close can only go forward.
            if let Some(before_close) = before_close {
                before_close.await?;
            }
            self.destroy_after_verified_checkpoint(session_id, &verified, executor, settlement)
                .context(LifecycleFailureReason::Cleanup)
        }
        .await;
        if closed.is_err() && harness_failure.is_some() {
            // The worker started without its harness existed only to finish
            // this close. Left running, a Resume would adopt it instead of
            // starting the harness again, and a running record would point at
            // a worker that cannot run a turn.
            self.stop_worker_started_without_harness(session_id, executor);
        }
        closed

        }).await
    }

    /// Stop the worker a close started without its harness, once the close
    /// has failed. Failing to stop it does not change the close's outcome; it
    /// is reported here.
    fn stop_worker_started_without_harness(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) {
        let stopped = (|| {
            let (backend, worker_root) = self.worker_placement(session_id)?;
            let owner = crate::worker_lifecycle::require(session_id)?;
            super::worker_binary::stop_worker(&owner, executor, &backend, &worker_root)
        })();
        if let Err(error) = stopped {
            tracing::warn!(
                session_id,
                error = format!("{error:#}"),
                "could not stop the worker a failed close started without its harness; \
                 a Resume may attach to it instead of starting the harness"
            );
        }
    }

    /// Start a closing session's worker again without its harness, so the
    /// close can ask its relay whether it was sealed and checkpoint it if not.
    ///
    /// The worker died because its harness could not open the session, and
    /// starting that harness again would only repeat the failure (#1619). A
    /// close needs only the relay journal and the files on the target, as a
    /// checkpoint whose restarted harness did not come back does (R4-3).
    async fn reopen_closing_relay_without_harness(
        &self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: &SessionManagerControl,
        failure: &mj_core::relay::WorkerHarnessStartupFailure,
    ) -> Result<ControllerRelayLease> {
        tracing::warn!(
            session_id,
            %failure,
            "the closing session's harness failed to open; finishing the close without it"
        );
        executor.notify_notice(&format!(
            "Saving the session without starting its harness, which failed to open: {failure}"
        ));
        let (backend, worker_root) = self.worker_placement(session_id)?;
        let reconnect = targets::reconnect_plan(&backend, session_id)?
            .commands
            .into_iter()
            .next()
            .context("reconnect plan is empty")?;
        let connection = self
            .restart_worker_for_checkpoint_only(
                session_id,
                executor,
                &backend,
                &worker_root,
                &reconnect,
            )
            .await?;
        adopt_restarted_checkpoint_relay(admission, session_id, Some(manager), connection).await
    }

    /// A missing socket does not establish worker death or a safe checkpoint
    /// cut. Gather its own records and process state without changing either,
    /// and return them for the caller to judge.
    async fn diagnose_suspension_worker(
        &self,
        session_id: &str,
        phase: &str,
    ) -> Option<super::worker_binary::WorkerProbe> {
        let placement = self.worker_placement(session_id);
        let probe = match placement {
            Ok((backend, worker_root)) => mj_core::runtime::spawn_blocking(move || {
                // A diagnosis reports; it never installs or waits on the store.
                super::worker_binary::diagnose_worker_read_only(
                    &targets::BoundedProcessExecutor::new(Duration::from_secs(5)),
                    &backend,
                    &worker_root,
                )
            })
            .await
            .context("join the suspension worker diagnostic probe")
            .and_then(std::convert::identity),
            Err(error) => Err(error.context("resolve the retained suspension worker")),
        };
        match probe {
            Ok(probe) => {
                tracing::warn!(
                    session_id,
                    phase,
                    worker_pids = ?probe.pids,
                    worker_startup_step = ?probe.step(),
                    worker_state = %probe,
                    "suspension failure worker diagnostic"
                );
                Some(probe)
            }
            Err(error) => {
                tracing::warn!(
                    session_id,
                    phase,
                    error = format!("{error:#}"),
                    "suspension failure worker diagnostic was unavailable; worker state remains unknown"
                );
                None
            }
        }
    }

    /// Record that an in-flight lifecycle state has no operation left to
    /// finish it, so the session stops waiting for one.
    ///
    /// The state is re-checked against the freshly loaded record, because the
    /// caller decided what to reconcile from a startup snapshot. Returns
    /// whether anything changed.
    pub fn fail_interrupted_lifecycle(&mut self, session_id: &str, cause: &str) -> Result<bool> {
        self.fail_interrupted_lifecycle_with(
            session_id,
            cause,
            crate::database::save_lifecycle_session,
        )
    }

    fn fail_interrupted_lifecycle_with(
        &mut self,
        session_id: &str,
        cause: &str,
        persist: impl Fn(&SessionRecord) -> Result<()>,
    ) -> Result<bool> {
        let Some(record) = self.state.sessions.get_mut(session_id) else {
            return Ok(false);
        };
        if crate::controller::interrupted_lifecycle_cause(record).is_none() {
            return Ok(false);
        }
        let previous = record.clone();
        record.state = SessionState::Error;
        record.updated_at = now();
        record.last_error = Some(cause.to_owned());
        persist_session_record_transition_or_restore(
            &mut self.state,
            session_id,
            &previous,
            "persist the failure of an interrupted lifecycle state",
            &persist,
        )?;
        Ok(true)
    }

    /// Record that a live session's harness never became usable, so a driver
    /// can close it and provision a replacement instead of waiting on a
    /// session that will never take a prompt (#1090).
    ///
    /// Only a record that still looks exactly as the daemon observed it is
    /// failed: a lifecycle operation that started after the observation owns
    /// the session, and its own outcome must not be overwritten by this one.
    /// Returns whether anything changed.
    pub fn fail_unready_session(
        &mut self,
        session_id: &str,
        cause: &str,
        observed_updated_at: &str,
    ) -> Result<bool> {
        let cause = match self.state.sessions.get(session_id) {
            Some(record) => super::provisioning::launch_failure_text(
                &self.config,
                &record.last_profile,
                cause,
                "use Restart agent in the existing session",
            ),
            None => cause.to_owned(),
        };
        let Some(record) = crate::database::fail_unready_session(
            session_id,
            &cause,
            SessionState::Running,
            observed_updated_at,
        )
        .context("persist a session whose harness never became usable")?
        else {
            return Ok(false);
        };
        self.state.sessions.insert(session_id.to_owned(), record);
        Ok(true)
    }

    /// Persist a worker-reported harness failure from an async lifecycle
    /// method that only has a shared controller reference. The revision check
    /// still belongs to the controller loaded from the current store.
    pub(crate) async fn persist_harness_preparation_failure(
        &self,
        session_id: &str,
        cause: &str,
        observed_updated_at: &str,
    ) -> Result<()> {
        let session_id = session_id.to_owned();
        let cause = cause.to_owned();
        let observed_updated_at = observed_updated_at.to_owned();
        mj_core::runtime::spawn_blocking(move || {
            let mut controller = Controller::load()?;
            controller.fail_unready_session(&session_id, &cause, &observed_updated_at)
        })
        .await
        .context("record harness preparation failure task panicked")??;
        Ok(())
    }

    /// Publish a safe lifecycle failure even if a previous internal error exists.
    /// Detailed diagnostics belong in logs; the stored outcome must be visible
    /// on all control surfaces. Reports whether the session still exists.
    pub fn record_failed_close(
        &mut self,
        session_id: &str,
        cause: &str,
        reason: Option<LifecycleFailureReason>,
    ) -> Result<bool> {
        let Some(record) = self.state.sessions.get(session_id) else {
            return Ok(false);
        };
        // The supervisor logs the detailed failure. Always publish this safe
        // outcome, including when an older raw error was already recorded.
        let mut record = record.clone();
        record.last_error = Some(cause.to_owned());
        record.updated_at = now();
        // The writer decides from the durable close owner in the same
        // transaction as failure publication; admission may have been refused.
        let saved = crate::database::save_failed_close(
            &record,
            reason == Some(LifecycleFailureReason::SuspendPending),
        )
        .context("persist the reason a close did not finish")?;
        self.state.sessions.insert(session_id.to_owned(), saved);
        Ok(true)
    }

    /// Forget only the public lifecycle failure observed at turn start. Raw
    /// errors and failures recorded after that observation are left alone.
    pub fn clear_recorded_lifecycle_failure(
        &mut self,
        session_id: &str,
        recorded_error: &str,
    ) -> Result<bool> {
        let Some(record) = self.state.sessions.get(session_id) else {
            return Ok(false);
        };
        if record.public_error() != Some(recorded_error) {
            return Ok(false);
        }
        let updated_at = now();
        if !crate::database::clear_recorded_lifecycle_failure(record, &updated_at)? {
            return Ok(false);
        }
        let record = self.state.sessions.get_mut(session_id).unwrap();
        record.last_error = None;
        record.updated_at = updated_at;
        Ok(true)
    }

    /// Close a session that has nothing to checkpoint.
    /// Suspend a session without taking a fresh checkpoint:
    /// 1. Verify any existing checkpoint first. If verified, keep it as the
    ///    Resume source; if missing or corrupt, clear it so it is never
    ///    presented as a Resume source.
    /// 2. Stop worker and environment with best-effort cleanup (completes with
    ///    warnings if the target is unreachable; respects cancellation).
    /// 3. Keep the session record, history, and verified checkpoint (if any),
    ///    preserving `target` if cleanup failed or was deferred, and settle as `Stopped`.
    pub fn suspend_without_checkpoint(
        &mut self,
        session_id: &str,
        confirm_no_checkpoint: bool,
        executor: &(impl CommandExecutor + Sync),
        guard: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<SuspendWithoutCheckpointOutcome> {
        self.stop_without_checkpoint(
            session_id,
            confirm_no_checkpoint,
            executor,
            SuspendSettlement::Suspend,
            guard,
        )
    }

    pub fn stop_without_checkpoint(
        &mut self,
        session_id: &str,
        confirm_no_checkpoint: bool,
        executor: &(impl CommandExecutor + Sync),
        settlement: SuspendSettlement,
        _sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<SuspendWithoutCheckpointOutcome> {
        self.suspend_without_checkpoint_with(
            session_id,
            confirm_no_checkpoint,
            executor,
            |record| settlement.without_checkpoint(record),
        )
    }

    pub fn ensure_without_checkpoint_allowed(
        &self,
        session_id: &str,
        confirm_no_checkpoint: bool,
        executor: &(impl CommandExecutor + Sync),
        _sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<()> {
        self.verify_existing_checkpoint_for_without_checkpoint(
            session_id,
            confirm_no_checkpoint,
            executor,
        )
        .map(|_| ())
    }

    fn verify_existing_checkpoint_for_without_checkpoint(
        &self,
        session_id: &str,
        confirm_no_checkpoint: bool,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<(
        Option<mj_core::state::CheckpointMetadata>,
        super::worktree::CloneRetirementPrerequisite,
    )> {
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        ensure!(
            session.state.is_active(),
            "session {session_id} is already inactive"
        );
        let _verifying = ProvisionStageGuard::new(executor, ProvisionStage::Verifying);
        let selection = super::resume::select_restore_source(
            session,
            &self.config,
            super::resume::RestoreScope::FullRestore,
            None,
        )?;
        let complete = selection.missing_repositories.is_empty();
        let has_verified_source =
            complete && !matches!(selection.source, super::resume::RestoreSource::None);
        let (verified_checkpoint, clone_prerequisite) = match selection.source {
            super::resume::RestoreSource::Mirror(_) => (
                session.checkpoint.as_deref().cloned(),
                super::worktree::CloneRetirementPrerequisite::None,
            ),
            super::resume::RestoreSource::LegacyArchive(checkpoint) => {
                let prereq = if complete {
                    super::worktree::clone_retirement_prerequisite_for_checkpoint(&checkpoint)
                } else {
                    super::worktree::CloneRetirementPrerequisite::None
                };
                (Some(checkpoint), prereq)
            }
            super::resume::RestoreSource::None => {
                (None, super::worktree::CloneRetirementPrerequisite::None)
            }
        };
        if !has_verified_source && !confirm_no_checkpoint {
            return Err(mj_core::refusal::Refusal::precondition(
                "No verified checkpoint exists for this session; suspending without a checkpoint cannot be resumed. Confirm explicitly (CLI: pass --yes) to proceed.",
            )
            .into());
        }
        Ok((verified_checkpoint, clone_prerequisite))
    }

    fn suspend_without_checkpoint_with(
        &mut self,
        session_id: &str,
        confirm_no_checkpoint: bool,
        executor: &(impl CommandExecutor + Sync),
        persist: impl Fn(&SessionRecord) -> Result<()>,
    ) -> Result<SuspendWithoutCheckpointOutcome> {
        let (verified_checkpoint, clone_prerequisite) = self
            .verify_existing_checkpoint_for_without_checkpoint(
                session_id,
                confirm_no_checkpoint,
                executor,
            )?;
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?
            .clone();
        crate::worker_lifecycle::run_blocking(
            session_id,
            "suspend without checkpoint",
            executor,
            || {
                let owns_environment = self
                    .state
                    .owns_environment(session_id)
                    .context("session has no environment binding")?;
                let (deferred, cleanup_failed, warnings) = match teardown_stopping_session(
                    &session,
                    &self.config,
                    executor,
                    owns_environment,
                    clone_prerequisite,
                ) {
                    Ok(deferred) => (deferred, false, Vec::new()),
                    Err(error) if executor.cancellation_requested() => return Err(error),
                    Err(error) => {
                        tracing::warn!(session_id, target_id = %session.target_template_id, error = %format!("{error:#}"),
                            "best-effort target cleanup failed during suspend without checkpoint");
                        (
                            false,
                            true,
                            vec![format!(
                                "Cleanup of the environment on target {} failed during suspend without checkpoint for session {session_id}. Resources may remain; details are in the daemon logs.",
                                session.target_template_id
                            )],
                        )
                    }
                };
                let record = self.state.sessions.get_mut(session_id).unwrap();
                record.state = SessionState::Stopped;
                record.checkpoint = verified_checkpoint.map(Box::new);
                if !deferred && !cleanup_failed {
                    record.target = None;
                }
                record.updated_at = now();
                record.last_error = None;
                record.last_checkpoint_error = None;
                persist_session_record_transition_or_restore(
                    &mut self.state,
                    session_id,
                    &session,
                    "persist stopped state after suspend without checkpoint",
                    &persist,
                )?;
                Ok(SuspendWithoutCheckpointOutcome { deferred, warnings })
            },
        )
    }

    fn record_interrupted_close(&mut self, session_id: &str, error: &anyhow::Error) -> Result<()> {
        let record = self.state.sessions.get_mut(session_id).unwrap();
        apply_interrupted_close_error(record, error, &now());
        self.persist_session_state(session_id)
    }

    /// Execute cleanup only after the close state machine has installed a
    /// verified checkpoint on the record.
    fn finish_observed_sealed_suspend(
        &mut self,
        session_id: &str,
        verified: Option<&CheckpointMetadata>,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<bool> {
        // Close was accepted only after before_close had completed. Replaying
        // that callback cannot change the seal's authority to finish cleanup.
        let finish = verified
            .context("sealed relay has no verified checkpoint")
            .and_then(|verified| {
                if executor.cancellation_requested() && !executor.shutdown_interrupted() {
                    self.destroy_after_verified_checkpoint(
                        session_id,
                        verified,
                        &executor.shutdown_only(),
                        SuspendSettlement::Suspend,
                    )
                } else {
                    self.destroy_after_verified_checkpoint(
                        session_id,
                        verified,
                        executor,
                        SuspendSettlement::Suspend,
                    )
                }
            });
        finish.with_context(|| {
            if self.state.sessions[session_id].state == SessionState::Closing {
                LifecycleFailureReason::SuspendPending
            } else {
                LifecycleFailureReason::Cleanup
            }
        })
    }

    fn destroy_after_verified_checkpoint(
        &mut self,
        session_id: &str,
        verified: &CheckpointMetadata,
        executor: &(impl CommandExecutor + Sync),
        settlement: SuspendSettlement,
    ) -> Result<bool> {
        self.destroy_after_verified_checkpoint_with(session_id, verified, executor, |record| {
            settlement.with_checkpoint(record)
        })
    }

    pub(super) fn verify_suspend_generation(
        &self,
        session_id: &str,
        generation: i64,
        executor: &(impl CommandExecutor + Sync),
        native_only: bool,
    ) -> Result<()> {
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?;
        let Some(crate::database::SuspendGeneration::Published {
            generation: recorded,
            history_only,
        }) = crate::database::load_suspend_generation(session_id)?
        else {
            bail!("refusing to destroy session {session_id}: suspend generation intent is missing");
        };
        let mirror = crate::database::load_published_generation(session_id)?
            .filter(|mirror| mirror.generation == generation && recorded == generation)
            .context(
                "refusing to destroy session: suspend generation is stale or no longer published",
            )?;
        verify_published_suspend_mirror(
            session_id,
            session,
            &self.config,
            &mirror,
            history_only,
            executor,
            native_only,
        )
        .context("suspend mirror failed verification before teardown")?;
        Ok(())
    }

    /// Finish an interrupted Move capture without reopening its source harness.
    pub(super) async fn recover_move_final_capture(
        &mut self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        operation: &mut mj_core::state::MoveOperation,
        executor: &(impl CommandExecutor + Sync),
        manager: &SessionManagerControl,
    ) -> Result<()> {
        let crate::database::SuspendGeneration::Published { generation, .. } =
            crate::database::load_suspend_generation(session_id)?
                .context("Move generation intent is missing")?;
        let attempt = OriginDeltaSuspend::load(self, session_id, executor)?;
        if let Some(reason) = attempt.restart_reason(executor)? {
            let previous = self.state.sessions[session_id].clone();
            return Err(self
                .restart_after_refused_origin_delta(
                    admission,
                    session_id,
                    executor,
                    Some(manager),
                    &attempt,
                    &previous,
                    anyhow::anyhow!(reason),
                )
                .await);
        }
        self.verify_suspend_generation(session_id, generation, executor, false)?;
        ensure!(
            attempt.already_quiescent()
                || (attempt.request_recorded() && attempt.receipt(executor)?.is_some()),
            "Move source quiescence cannot be verified; retaining the source"
        );
        let (backend, root) = self.worker_placement(session_id)?;
        let owner = crate::worker_lifecycle::require(session_id)?;
        executor.begin_resumable_work()?;
        let stopped = mj_core::runtime::off_async_worker(|| {
            super::worker_binary::stop_worker(&owner, executor, &backend, &root)
        });
        executor.end_resumable_work("record recovered Move worker stop")?;
        stopped?;
        let mut source = self.state.sessions[session_id].clone();
        source.state = SessionState::Closing;
        operation.recovery_session = Some(source);
        operation.checkpoint = None;
        operation.source_snapshot = None;
        operation.updated_at = now();
        crate::database::save_move_operation(operation)
    }

    fn destroy_after_verified_generation(
        &mut self,
        session_id: &str,
        generation: i64,
        executor: &(impl CommandExecutor + Sync),
        settlement: SuspendSettlement,
        _sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<bool> {
        self.destroy_after_verified_source_with(
            session_id,
            VerifiedSuspendSource::Mirror(generation),
            executor,
            |record| settlement.with_checkpoint(record),
        )
    }

    fn settle_final_generation(
        &mut self,
        session_id: &str,
        generation: i64,
        executor: &(impl CommandExecutor + Sync),
        settlement: SuspendSettlement,
        disposition: SourceTargetDisposition,
        sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<bool> {
        match disposition {
            SourceTargetDisposition::Destroy => self.destroy_after_verified_generation(
                session_id,
                generation,
                executor,
                settlement,
                sync_exclusion,
            ),
            SourceTargetDisposition::RetainForInPlaceSwap => {
                self.verify_suspend_generation(session_id, generation, executor, true)?;
                Ok(false)
            }
        }
    }

    pub fn destroy_after_verified_checkpoint_with(
        &mut self,
        session_id: &str,
        verified: &CheckpointMetadata,
        executor: &(impl CommandExecutor + Sync),
        persist: impl Fn(&SessionRecord) -> Result<()>,
    ) -> Result<bool> {
        self.destroy_after_verified_source_with(
            session_id,
            VerifiedSuspendSource::Archive(verified),
            executor,
            persist,
        )
    }

    fn destroy_after_verified_source_with(
        &mut self,
        session_id: &str,
        verified: VerifiedSuspendSource<'_>,
        executor: &(impl CommandExecutor + Sync),
        persist: impl Fn(&SessionRecord) -> Result<()>,
    ) -> Result<bool> {
        crate::worker_lifecycle::run_blocking(
            session_id,
            "destroy after verified checkpoint with",
            executor,
            || {
                let session = self
                    .state
                    .sessions
                    .get(session_id)
                    .with_context(|| format!("unknown session {session_id}"))?
                    .clone();
                ensure!(
                    matches!(
                        session.state,
                        SessionState::Closing | SessionState::Destroying
                    ),
                    "refusing to destroy session {session_id}: it is not closing or destroying"
                );
                match verified {
                    VerifiedSuspendSource::Archive(checkpoint) => ensure!(
                        session.checkpoint.as_deref() == Some(checkpoint),
                        "refusing to destroy session {session_id}: verified checkpoint gate is stale"
                    ),
                    VerifiedSuspendSource::Mirror(generation) => {
                        self.verify_suspend_generation(session_id, generation, executor, false)?;
                    }
                }
                if session.state == SessionState::Closing {
                    let record = self.state.sessions.get_mut(session_id).unwrap();
                    record.state = SessionState::Destroying;
                    record.updated_at = now();
                    record.last_error = None;
                    persist_session_record_transition_or_restore(
                        &mut self.state,
                        session_id,
                        &session,
                        "persist destroying state before target cleanup",
                        &persist,
                    )?;
                }

                let destroying = self
                    .state
                    .sessions
                    .get(session_id)
                    .expect("destroying session disappeared")
                    .clone();
                {
                    let _verifying = ProvisionStageGuard::new(executor, ProvisionStage::Verifying);
                    if let VerifiedSuspendSource::Archive(checkpoint) = verified {
                        verify_installed_checkpoint_gate(session_id, checkpoint)?;
                    }
                }
                let owns_environment = self
                    .state
                    .owns_environment(session_id)
                    .context("session has no environment binding")?;
                let deferred = teardown_stopping_session(
                    &destroying,
                    &self.config,
                    executor,
                    owns_environment,
                    match verified {
                        VerifiedSuspendSource::Archive(checkpoint) => {
                            super::worktree::clone_retirement_prerequisite_for_checkpoint(
                                checkpoint,
                            )
                        }
                        VerifiedSuspendSource::Mirror(ref generation) => {
                            tracing::debug!(
                                generation = *generation,
                                "tearing down verified suspend generation"
                            );
                            super::worktree::CloneRetirementPrerequisite::None
                        }
                    },
                )?;
                let record = self.state.sessions.get_mut(session_id).unwrap();
                record.state = SessionState::Stopped;
                if !deferred {
                    record.target = None;
                }
                record.updated_at = now();
                record.last_error = None;
                persist_session_record_transition_or_restore(
                    &mut self.state,
                    session_id,
                    &destroying,
                    "persist stopped state after target cleanup",
                    &persist,
                )?;
                if matches!(verified, VerifiedSuspendSource::Mirror(_)) {
                    mj_core::test_hooks::reach_test_hook("live_suspend_seal_committed")?;
                }
                Ok(deferred)
            },
        )
    }

    /// Finish storage cleanup for a stopped Podman target retained by the
    /// quiescence transition. The locator stays durable until every command
    /// succeeds, making daemon restart and explicit retry idempotent.
    pub fn deferred_cleanup_failure_unchanged(&self, session_id: &str) -> bool {
        let Some(session) = self.state.sessions.get(session_id) else {
            return false;
        };
        let Some(error) = session
            .last_error
            .as_deref()
            .filter(|error| error.starts_with("deferred target cleanup failed:"))
        else {
            return false;
        };
        let Some(locator) = session.target.as_ref() else {
            return false;
        };
        let Ok(backend) = backend_locator(locator, session, &self.config) else {
            return false;
        };
        if error.contains("retained a non-Podman target after stopping") {
            return matches!(targets::quiesce_plan(&backend, session_id), Ok(None));
        }
        if !error.contains("Identity file") {
            return false;
        }
        let ssh = match &backend {
            mj_core::targets::TargetLocator::AwsEc2 { ssh, .. }
            | mj_core::targets::TargetLocator::SshHostBare { ssh, .. }
            | mj_core::targets::TargetLocator::SshBare { ssh, .. }
            | mj_core::targets::TargetLocator::SshPodman { ssh, .. }
            | mj_core::targets::TargetLocator::SshDocker { ssh, .. }
            | mj_core::targets::TargetLocator::SshAppleContainer { ssh, .. }
            | mj_core::targets::TargetLocator::SshNitro { ssh, .. } => ssh,
            _ => return false,
        };
        mj_core::ec2_records::ssh_identity_files(ssh)
            .iter()
            .any(|path| {
                error.contains(path.to_string_lossy().as_ref())
                    && matches!(path.try_exists(), Ok(false))
            })
    }

    pub fn cleanup_stopped_target(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        _sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<()> {
        self.cleanup_stopped_target_with(
            session_id,
            executor,
            crate::database::save_lifecycle_session,
        )
    }

    /// Deferred cleanup can restart from the stopped locator. Only the final
    /// session-record write needs daemon admission.
    pub fn cleanup_stopped_target_resumable(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        _sync_exclusion: &mj_core::recovery_gate::ProjectMemorySyncGuard,
    ) -> Result<()> {
        self.cleanup_stopped_target_with(session_id, executor, |record| {
            executor.end_resumable_work("settle deferred cleanup")?;
            ensure!(
                !executor.shutdown_interrupted(),
                "deferred cleanup interrupted"
            );
            crate::database::save_lifecycle_session(record)
        })
    }

    fn cleanup_stopped_target_with(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        persist: impl Fn(&SessionRecord) -> Result<()>,
    ) -> Result<()> {
        crate::worker_lifecycle::run_blocking(
            session_id,
            "cleanup stopped target with",
            executor,
            || {
                let previous = self
                    .state
                    .sessions
                    .get(session_id)
                    .with_context(|| format!("unknown session {session_id}"))?
                    .clone();
                ensure!(
                    previous.state == SessionState::Stopped,
                    "refusing deferred cleanup for active session {session_id}"
                );
                let Some(locator) = previous.target.as_ref() else {
                    return Ok(());
                };
                let cleanup = || -> Result<()> {
                    let backend = backend_locator(locator, &previous, &self.config)?;
                    ensure!(
                        targets::quiesce_plan(&backend, session_id)?.is_some(),
                        "session {session_id} retained a non-Podman target after stopping"
                    );
                    ensure!(
                        self.state.owns_environment(session_id) == Some(true),
                        "only an environment owner can retire a deferred target"
                    );
                    let selection = super::resume::select_restore_source(
                        &previous,
                        &self.config,
                        super::resume::RestoreScope::FullRestore,
                        None,
                    )?;
                    ensure!(
                        selection.missing_repositories.is_empty(),
                        "deferred target cleanup kept the checkout: recovery copy is missing repositories: {}",
                        selection.missing_repositories.join(", ")
                    );
                    let clone_prerequisite = match selection.source {
                        super::resume::RestoreSource::LegacyArchive(checkpoint) => {
                            super::worktree::clone_retirement_prerequisite_for_checkpoint(
                                &checkpoint,
                            )
                        }
                        super::resume::RestoreSource::Mirror(_) => {
                            super::worktree::CloneRetirementPrerequisite::None
                        }
                        super::resume::RestoreSource::None => {
                            anyhow::bail!(
                                "deferred target cleanup kept the checkout: no verified recovery copy exists"
                            )
                        }
                    };
                    super::environment::retire_session_environment_with_clone_prerequisite(
                        &previous,
                        &self.config,
                        executor,
                        BranchDisposition::Keep,
                        clone_prerequisite,
                    )
                };
                if let Err(error) = cleanup() {
                    let record = self.state.sessions.get_mut(session_id).unwrap();
                    record.updated_at = now();
                    let detail = format!("{error:#}");
                    let remedy = if detail.contains("Identity file") {
                        " Restore the SSH identity before retrying cleanup."
                    } else if detail.contains("retained a non-Podman target after stopping") {
                        " Review the retained target placement before retrying cleanup."
                    } else {
                        ""
                    };
                    record.last_error =
                        Some(format!("deferred target cleanup failed: {detail}{remedy}"));
                    let persisted = persist_session_record_transition_or_restore(
                        &mut self.state,
                        session_id,
                        &previous,
                        "persist deferred target cleanup failure",
                        &persist,
                    );
                    return match persisted {
                Ok(()) => Err(error),
                Err(persist_error) => Err(error.context(format!(
                    "also failed to persist deferred target cleanup failure: {persist_error:#}"
                ))),
            };
                }
                let record = self.state.sessions.get_mut(session_id).unwrap();
                record.target = None;
                record.updated_at = now();
                record.last_error = None;
                persist_session_record_transition_or_restore(
                    &mut self.state,
                    session_id,
                    &previous,
                    "persist completion of deferred Podman target cleanup",
                    &persist,
                )
            },
        )
    }

    /// Tear down whatever target the session holds and settle its record in
    /// `Stopped`.
    fn stop_target_and_settle(
        &mut self,
        session_id: &str,
        session: &SessionRecord,
        executor: &(impl CommandExecutor + Sync),
        clone_prerequisite: super::worktree::CloneRetirementPrerequisite,
        persist: &impl Fn(&SessionRecord) -> Result<()>,
    ) -> Result<bool> {
        crate::worker_lifecycle::run_blocking(
            session_id,
            "stop target and settle",
            executor,
            || {
                let owns_environment = self
                    .state
                    .owns_environment(session_id)
                    .context("session has no environment binding")?;
                let deferred = teardown_stopping_session(
                    session,
                    &self.config,
                    executor,
                    owns_environment,
                    clone_prerequisite,
                )?;
                let record = self.state.sessions.get_mut(session_id).unwrap();
                record.state = SessionState::Stopped;
                if !deferred {
                    record.target = None;
                }
                record.updated_at = now();
                record.last_error = None;
                record.last_checkpoint_error = None;
                persist_session_record_transition_or_restore(
                    &mut self.state,
                    session_id,
                    session,
                    "persist stopped state after tearing down the current target",
                    persist,
                )?;
                Ok(deferred)
            },
        )
    }

    /// Permanently destroy an inactive session and every artifact Hel owns for it.
    /// External cleanup happens before the durable record is dropped so failures
    /// remain visible and retryable.
    pub fn destroy_session_controlled(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        self.destroy_session_controlled_with(session_id, executor, BranchDisposition::Keep)
    }

    /// The same, with a say in what happens to the managed worktree's branch.
    ///
    /// A session that is already `Stopped` has had its checkout removed by
    /// [`super::worktree::retire_managed_worktree`], so usually only the branch is left for
    /// [`super::worktree::cleanup_managed_worktree`] to take. With [`BranchDisposition::Keep`]
    /// the record, the checkpoint, and the attachments go and the branch
    /// stays, which is what a destroy does unless the user asks otherwise.
    pub fn destroy_session_controlled_with(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
    ) -> Result<()> {
        self.destroy_session_controlled_with_checkout(
            session_id,
            executor,
            branch,
            CheckoutDisposition::Remove,
        )
        .map(|_| ())
    }

    /// The same, with a say in whether a checkout holding uncommitted changes
    /// survives the destruction.
    ///
    /// Answers with the checkout path that was kept, so the caller can name it
    /// where the person will see it.
    pub fn destroy_session_controlled_with_checkout(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
        checkout: CheckoutDisposition,
    ) -> Result<Option<PathBuf>> {
        self.destroy_session_controlled_with_checkout_and_loss(
            session_id, executor, branch, checkout, None,
        )
    }

    pub fn destroy_session_controlled_with_checkout_and_loss(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
        checkout: CheckoutDisposition,
        loss: Option<&super::environment::ConfirmedTargetLoss>,
    ) -> Result<Option<PathBuf>> {
        crate::worker_lifecycle::run_blocking(
            session_id,
            "destroy stopped session",
            executor,
            || self.destroy_stopped_session_steps(session_id, executor, branch, checkout, loss),
        )
    }

    fn destroy_stopped_session_steps(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
        checkout: CheckoutDisposition,
        loss: Option<&super::environment::ConfirmedTargetLoss>,
    ) -> Result<Option<PathBuf>> {
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?
            .clone();
        if session.state.is_active() {
            bail!("refusing to destroy active session {session_id}");
        }
        if let Some(mut operation) = crate::database::load_move_operation(session_id)? {
            self.cleanup_prepared_move_destination(&mut operation, executor)?;
            super::move_session::recovery::cleanup_local_move_key_files(&operation.granted_keys);
        }
        let retained_checkout = if !self
            .state
            .owns_environment(session_id)
            .context("session has no environment binding")?
        {
            super::environment::stop_borrower(session_id, &self.config, executor)?;
            None
        } else {
            super::environment::retire_inactive_environments(
                &session,
                &self.config,
                executor,
                branch,
                checkout,
                loss,
            )?
        };
        if let Err(error) = self.remove_raw_launch_record(&session, executor) {
            tracing::warn!(
                session_id = %session.id,
                target_id = %session.target_template_id,
                error = format!("{error:#}"),
                "Failed to remove raw launch record during stopped session destroy; continuing"
            );
        }
        super::checkpoint::remove_session_checkpoint_archives(
            &mj_core::config::DataLayout::current().sessions_dir(),
            session_id,
            session.checkpoint.as_deref(),
        )?;
        remove_session_mirror_data(session_id)?;
        mj_core::attachment::AttachmentStore::controller(session_id)?
            .remove_session_data()
            .context("remove session image attachments")?;
        crate::database::delete_session(session_id)
            .context("destroy stopped session in database")?;
        self.state.subagents.remove(session_id);
        self.state.destroy_stopped_session(session_id)?;
        Ok(retained_checkout)
    }

    /// Permanently destroy a session from any state, without checkpointing
    /// and without requiring a recovery archive.
    ///
    /// Unlike [`Controller::destroy_session_controlled`], this accepts active
    /// states: it tears the live target down with the same close plan a
    /// verified close uses, so the owning process group dies before any files
    /// go. External cleanup is attempted before dropping the durable record;
    /// failures become warnings. Removing the recovery archive makes the
    /// destruction irreversible. The managed
    /// checkout is removed only after target teardown succeeds; its branch
    /// goes only when `branch` says so.
    pub fn force_destroy_session(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
    ) -> Result<DestroyOutcome> {
        if !self.state.sessions.contains_key(session_id)
            && crate::database::load_retired_harness_session(session_id)?.is_some()
        {
            self.destroy_retired_harness_session(session_id, executor, branch)?;
            return Ok(DestroyOutcome::default());
        }
        self.force_destroy_session_with(
            session_id,
            executor,
            branch,
            crate::database::delete_session,
        )
    }

    pub fn force_destroy_session_with_loss(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
        loss: Option<&super::environment::ConfirmedTargetLoss>,
    ) -> Result<DestroyOutcome> {
        if loss.is_none() {
            return self.force_destroy_session(session_id, executor, branch);
        }
        self.destroy_session_with_cleanup(
            session_id,
            executor,
            branch,
            crate::database::delete_session,
            DestroyCleanup::BestEffort,
            loss,
        )
    }

    fn destroy_retired_harness_session(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
    ) -> Result<()> {
        use crate::worker_lifecycle::{WorkerPermit, require, run_blocking};
        run_blocking(
            session_id,
            "destroy retired-harness session",
            executor,
            || {
                let order = crate::database::retired_harness_destroy_order(session_id)?;
                let owner = require(session_id)?;
                let (gate, _) = owner.admission().gate_and_session();
                for id in order {
                    let permit = if id == session_id {
                        owner.clone()
                    } else {
                        let admission = futures::executor::block_on(gate.enter_foreground(
                            &id,
                            "destroy retired-harness descendant",
                            crate::recovery_gate::LifecycleOrigin::Person,
                            &std::sync::atomic::AtomicBool::new(false),
                            executor,
                        ))?;
                        WorkerPermit::acquire(&id, &admission)?
                    };
                    let _sync_exclusion = hold_live_sync_on_blocking_thread(&permit)?;
                    permit
                        .scope_blocking(|| -> Result<()> {
                            let Some(retired) = crate::database::load_retired_harness_session(&id)? else {
                                return Ok(());
                            };
                            let environments = crate::database::worker_environments(&id)?;
                            let mut operation = crate::database::load_move_operation(&id)?;
                            self.revoke_retired_move_credentials(&retired, &environments, operation.as_ref(), executor)?;
                            for environment in environments {
                                if environment.owner_session_id == id
                                    && environment.phase
                                        != crate::database::EnvironmentPhase::Reclaimed
                                {
                                    super::environment::retire_owned_environment(
                                        environment,
                                        &self.config,
                                        executor,
                                        if id == session_id { branch } else { BranchDisposition::Keep },
                                        CheckoutDisposition::Remove,
                                    )?;
                                }
                            }
                            super::environment::stop_borrower(&id, &self.config, executor)?;
                            if let Some(operation) = &mut operation {
                                operation.granted_keys.clear();
                                self.cleanup_prepared_move_destination(operation, executor)?;
                            }
                            finish_retired_session_destroy(&id)
                        })
                        .with_context(|| {
                            mj_core::refusal::Refusal::precondition(format!(
                                "Cleanup of retired-harness session {id} is incomplete. Retry with `mj destroy --session {session_id}`."
                            ))
                        })?;
                }
                Ok(())
            },
        )
    }

    fn stop_retired_borrower(
        &self,
        retired: &crate::database::RetiredHarnessSession,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        let id = &retired.session_id;
        crate::worker_lifecycle::run_blocking(id, "stop retired sub-agent", executor, || {
            let owner = crate::worker_lifecycle::require(id)?;
            let _sync_exclusion = hold_live_sync_on_blocking_thread(&owner)?;
            let environments = crate::database::worker_environments(id)?;
            super::environment::stop_workers_in_environments(
                id,
                &self.config,
                executor,
                environments
                    .iter()
                    .filter(|environment| environment.owner_session_id != *id),
            )?;
            if crate::database::retain_stopped_retired_borrower(id)? {
                return Ok(());
            }
            let operation = crate::database::load_move_operation(id)?;
            self.revoke_retired_move_credentials(
                retired,
                &environments,
                operation.as_ref(),
                executor,
            )?;
            finish_retired_session_destroy(id)
        })
    }

    fn revoke_retired_move_credentials(
        &self,
        retired: &crate::database::RetiredHarnessSession,
        environments: &[crate::database::EnvironmentRecord],
        operation: Option<&mj_core::state::MoveOperation>,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        let id = &retired.session_id;
        let Some((operation_id, granted_keys)) = crate::database::load_move_granted_keys(id)?
        else {
            return Ok(());
        };
        if granted_keys.is_empty() {
            return Ok(());
        }

        let resolve = |target, template, machine, runtime| {
            super::backend::recorded_backend_locator(target, id, template, machine, runtime, &self.config)
                .inspect_err(|error| {
                    tracing::debug!(session_id = id, %error, "could not resolve a candidate Move credential host");
                })
                .ok()
        };
        let mut candidates: Vec<_> = environments
            .iter()
            .filter_map(|environment| {
                let placement = &environment.placement;
                resolve(
                    placement.target.as_ref()?,
                    &placement.target_template_id,
                    placement.machine_id.as_ref(),
                    placement.runtime.as_ref(),
                )
            })
            .collect();
        if let Some(operation) = operation {
            if let Some(source) = &operation.source_target {
                candidates.extend(resolve(
                    source,
                    &operation.source_target_template_id,
                    operation
                        .recovery_session
                        .as_ref()
                        .and_then(|session| session.machine_id.as_ref()),
                    operation
                        .recovery_session
                        .as_ref()
                        .and_then(|session| session.target_runtime.as_deref()),
                ));
            }
            let prepared = operation.prepared_destination.as_ref();
            if let Some(destination) = operation
                .destination_target
                .as_ref()
                .or_else(|| prepared.and_then(|destination| destination.target()))
            {
                candidates.extend(resolve(
                    destination,
                    operation
                        .selection
                        .target_template_id
                        .as_deref()
                        .unwrap_or(&retired.target_template_id),
                    None,
                    prepared.map(|destination| &destination.runtime),
                ));
            }
        }
        let refs = candidates.iter().collect::<Vec<_>>();
        let remaining = super::move_session::transport::cleanup_interrupted_move_credentials(
            &operation_id,
            &granted_keys,
            &refs,
            executor,
        );
        let revoked = granted_keys
            .into_iter()
            .filter(|key| !remaining.contains(key))
            .collect::<Vec<_>>();
        // Commit successful revocations before retiring hosts. A later teardown
        // retry may no longer be able to reach them.
        crate::database::remove_revoked_move_granted_keys(id, &revoked, &now())?;
        ensure!(
            remaining.is_empty(),
            "could not revoke all temporary Move SSH credentials for session {id}"
        );
        Ok(())
    }

    fn force_destroy_session_with(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
        delete: impl Fn(&str) -> Result<()>,
    ) -> Result<DestroyOutcome> {
        self.destroy_session_with_cleanup(
            session_id,
            executor,
            branch,
            delete,
            DestroyCleanup::BestEffort,
            None,
        )
    }

    /// Automatic child stopping must prove teardown before forgetting its worker.
    pub fn stop_subagent(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<DestroyOutcome> {
        if !self.state.sessions.contains_key(session_id)
            && let Some(retired) = crate::database::load_retired_harness_session(session_id)?
        {
            self.stop_retired_borrower(&retired, executor)?;
            return Ok(DestroyOutcome::default());
        }
        self.destroy_session_with_cleanup(
            session_id,
            executor,
            BranchDisposition::Keep,
            crate::database::delete_session,
            DestroyCleanup::Required,
            None,
        )
    }

    fn destroy_session_with_cleanup(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
        delete: impl Fn(&str) -> Result<()>,
        cleanup: DestroyCleanup,
        loss: Option<&super::environment::ConfirmedTargetLoss>,
    ) -> Result<DestroyOutcome> {
        let result =
            self.force_destroy_session_steps(session_id, executor, branch, delete, cleanup, loss);
        if result.is_err() {
            self.settle_failed_destroy(session_id);
        }
        result
    }

    /// A destroy that stopped partway leaves a record whose worker it may have
    /// stopped already. The destroy is the decision, so the record stops being
    /// a live session: `Error` is not polled, so the daemon does not keep
    /// reconnecting a relay proxy to the worker it stopped (I2-9). The target
    /// stays recorded, and the next destroy finishes the removal.
    fn settle_failed_destroy(&mut self, session_id: &str) {
        let Some(record) = self.state.sessions.get(session_id) else {
            return;
        };
        if !record.state.is_active() || record.state == SessionState::Error {
            return;
        }
        let previous = record.clone();
        let record = self.state.sessions.get_mut(session_id).unwrap();
        record.state = SessionState::Error;
        record.updated_at = now();
        if let Err(error) = persist_session_record_transition_or_restore(
            &mut self.state,
            session_id,
            &previous,
            "persist the failed destroy",
            &crate::database::save_lifecycle_session,
        ) {
            tracing::warn!(
                session_id,
                error = format!("{error:#}"),
                "could not record a failed destroy"
            );
        }
    }

    fn force_destroy_session_steps(
        &mut self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        branch: BranchDisposition,
        delete: impl Fn(&str) -> Result<()>,
        cleanup: DestroyCleanup,
        loss: Option<&super::environment::ConfirmedTargetLoss>,
    ) -> Result<DestroyOutcome> {
        crate::worker_lifecycle::run_blocking(
            session_id,
            "force destroy session steps",
            executor,
            || {
                let owner = crate::worker_lifecycle::require(session_id)?;
                let _sync_exclusion = hold_live_sync_on_blocking_thread(&owner)?;
                owner.verify_cached_target(&self.state)?;
                let session = self
                    .state
                    .sessions
                    .get(session_id)
                    .with_context(|| format!("unknown session {session_id}"))?
                    .clone();
                // Reachable workers may still hold the last refreshed source grant.
                let placement_gone =
                    loss.is_some_and(|loss| loss.still_matches(&session, &self.config));
                let retired = (|| -> Result<()> {
                    if placement_gone {
                        return Ok(());
                    }
                    let pending = crate::database::pending_retired_logins(session_id)?;
                    if pending.is_empty() {
                        return Ok(());
                    }
                    let spec = self.reconnect_command(session_id)?;
                    mj_core::runtime::block_on(async {
                        let mut client =
                            crate::worker_client::RelayClient::connect(&spec, session_id).await?;
                        let result = crate::worker_client::drain_retired_logins(
                            &mut client,
                            pending,
                            |id| self.config.profiles.get(id).cloned(),
                            |op| crate::database::clear_pending_retired_login(session_id, op),
                            |op| Ok(!crate::database::retired_login_move_active(session_id, op)?),
                        )
                        .await;
                        let detached = client.detach().await;
                        result.1.and(detached)
                    })?
                })();
                if let Err(error) = retired {
                    tracing::warn!(session_id, %error, "could not adopt retired logins before destroy");
                }
                let mut outcome = DestroyOutcome::default();
                if let Some(mut operation) = crate::database::load_move_operation(session_id)? {
                    outcome.cleanup(
                        self.cleanup_prepared_move_destination(&mut operation, executor),
                        &session,
                        "prepared Move destination",
                        cleanup,
                        executor,
                    )?;
                    super::move_session::recovery::cleanup_local_move_key_files(
                        &operation.granted_keys,
                    );
                }
                outcome.cleanup(
                    if !self
                        .state
                        .owns_environment(session_id)
                        .context("session has no environment binding")?
                    {
                        super::environment::stop_borrower(session_id, &self.config, executor)
                    } else {
                        if loss.is_some() {
                            super::environment::retire_inactive_environments(
                                &session,
                                &self.config,
                                executor,
                                branch,
                                CheckoutDisposition::Remove,
                                loss,
                            )
                            .map(|_| ())
                        } else {
                            super::environment::destroy_session_environments(
                                &session,
                                &self.config,
                                executor,
                                branch,
                            )
                        }
                    },
                    &session,
                    "session environment",
                    cleanup,
                    executor,
                )?;
                outcome.cleanup(
                    self.remove_raw_launch_record(&session, executor),
                    &session,
                    "raw launch record",
                    cleanup,
                    executor,
                )?;
                retire_worker_restart_intent(session_id)?;
                super::checkpoint::remove_session_checkpoint_archives(
                    &mj_core::config::DataLayout::current().sessions_dir(),
                    session_id,
                    session.checkpoint.as_deref(),
                )?;
                match super::checkpoint::cleanup_session_host_snapshot_cache(session_id, executor) {
                    Ok(warnings) => outcome.warnings.extend(warnings),
                    Err(error) => {
                        tracing::warn!(
                            session_id,
                            error = %format!("{error:#}"),
                            "could not list host snapshot cache entries during Destroy"
                        );
                    }
                }
                remove_session_mirror_data(session_id)?;
                mj_core::attachment::AttachmentStore::controller(session_id)?
                    .remove_session_data()
                    .context("remove session image attachments")?;
                delete(session_id).context("force destroy session in database")?;
                self.state.subagents.remove(session_id);
                self.state.destroy_session_force(session_id)?;
                Ok(outcome)
            },
        )
    }

    fn remove_raw_launch_record(
        &self,
        session: &SessionRecord,
        executor: &(impl CommandExecutor + Sync),
    ) -> Result<()> {
        if self.state.subagents.contains_key(&session.id)
            || session.managed_worktree.is_some()
            || session
                .project
                .as_ref()
                .is_some_and(|project| project.primary_is_plain_directory())
        {
            return Ok(());
        }
        let Some(project_directory) = session.project_directory.as_deref() else {
            return Ok(());
        };
        let Some(template) = self.config.targets.get(&session.target_template_id) else {
            return Ok(());
        };
        match template {
            mj_core::config::TargetTemplate::LocalBare => {
                if !project_directory.is_dir() {
                    return Ok(());
                }
                if mj_core::repository::resolve_local_directory(project_directory, executor)
                    .is_ok_and(|resolved| resolved.plain_directory)
                {
                    return Ok(());
                }
                let git = super::worktree::ExecutorGit::local(executor);
                mj_checkpoint::snapshot::remove_launch_record(&git, project_directory, &session.id)
            }
            mj_core::config::TargetTemplate::SshBare { ssh, .. } => {
                ensure!(
                    !session.id.is_empty()
                        && session
                            .id
                            .chars()
                            .all(|c| c.is_ascii_alphanumeric() || c == '-'),
                    "invalid session id {:?} for remote raw launch record removal",
                    session.id
                );
                let script = concat!(
                    "dir=$1; id=$2; ",
                    "[ -d \"$dir\" ] || exit 0; ",
                    "common=$(git -C \"$dir\" rev-parse --git-common-dir 2>/dev/null) || exit 0; ",
                    "case \"$common\" in /*) ;; *) common=\"$dir/$common\" ;; esac; ",
                    "rm -f \"$common/mj/sessions/$id/launch\"; ",
                    "rmdir \"$common/mj/sessions/$id\" 2>/dev/null || true",
                );
                let spec = targets::ssh_command_owned(
                    targets::SshTrafficClass::Control,
                    &targets::SshTarget::from(ssh),
                    vec![
                        "sh".into(),
                        "-c".into(),
                        script.into(),
                        "mj-remove-launch".into(),
                        project_directory.to_string_lossy().into_owned(),
                        session.id.clone(),
                    ],
                );
                let output = executor
                    .execute(&spec)
                    .context("remove remote raw launch record")?;
                if output.status != 0 {
                    bail!(
                        "remote raw launch record removal failed: {}",
                        String::from_utf8_lossy(&output.stderr).trim()
                    );
                }
                Ok(())
            }
            _ => Ok(()),
        }
    }
}

fn verify_published_suspend_mirror(
    session_id: &str,
    record: &mj_core::state::SessionRecord,
    config: &mj_core::config::Config,
    mirror: &crate::database::SessionMirrorRecord,
    history_only: bool,
    executor: &impl CommandExecutor,
    native_only: bool,
) -> Result<()> {
    let verified = if native_only {
        super::resume::verify_published_mirror_scope(
            session_id,
            mirror,
            super::resume::RestoreScope::NativeOnly,
        )?
        .0
    } else {
        super::resume::verify_published_mirror(session_id, mirror)?
    };
    let manifest = verified.manifest();
    ensure!(
        manifest.history_only == history_only,
        "mirror history-only intent does not match suspend"
    );
    if history_only {
        ensure!(
            manifest.repositories_covered.is_empty()
                && manifest.git_ordinals.is_empty()
                && manifest.retained_checkouts.is_empty()
                && manifest.git_ordinal.is_none()
                && manifest
                    .files
                    .iter()
                    .all(|file| !file.path.starts_with("git/")),
            "history-only mirror contains Git"
        );
    }
    let directory = mj_core::config::DataLayout::current().session_mirror_build_dir(session_id, "");
    let fields = super::resume::mirror_canonical::read_mirror_worker_fields(&directory, manifest)?;
    let projection = crate::database::load_materialized_session(session_id)?
        .context("mirror session projection is missing")?;
    ensure!(
        projection.applied_event_ordinal >= fields.ordinal,
        "mirror projection does not cover worker fields"
    );
    if native_only {
        return Ok(());
    }
    let worktree = record.managed_worktree.as_deref();
    let destination = config
        .targets
        .get(&record.target_template_id)
        .and_then(|target| super::worktree::managed_worktree_target(target).ok());
    let owner_checkout = record
        .project_directory
        .as_deref()
        .or_else(|| worktree.map(|w| w.worktree_root.as_path()));
    super::resume::validate_mirror_git_preflight(
        &directory,
        manifest,
        worktree,
        destination.as_ref(),
        destination.as_ref().zip(owner_checkout),
        &record.target_template_id,
        executor,
    )?;
    if !history_only {
        ensure!(
            super::resume::mirror_missing_repositories(record, config, mirror)?.is_empty(),
            "mirror is missing repositories"
        );
    }
    Ok(())
}

enum VerifiedSuspendSource<'a> {
    Archive(&'a CheckpointMetadata),
    Mirror(i64),
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct SuspendWithoutCheckpointOutcome {
    pub deferred: bool,
    pub warnings: Vec<String>,
}

#[derive(Debug, Default)]
pub struct DestroyOutcome {
    /// Safe messages for attached surfaces; diagnostics stay in daemon logs.
    pub warnings: Vec<String>,
}

#[derive(Clone, Copy)]
enum DestroyCleanup {
    Required,
    BestEffort,
}

impl DestroyOutcome {
    fn cleanup(
        &mut self,
        result: Result<()>,
        session: &SessionRecord,
        resource: &str,
        policy: DestroyCleanup,
        executor: &impl CommandExecutor,
    ) -> Result<bool> {
        match result {
            Ok(()) => Ok(true),
            Err(error) => {
                if matches!(policy, DestroyCleanup::Required) || executor.cancellation_requested() {
                    return Err(error);
                }
                tracing::warn!(session_id = %session.id, target_id = %session.target_template_id, resource, error = format!("{error:#}"), "Destroy is proceeding after cleanup failed; target resources may remain");
                self.warnings.push(format!("Cleanup of the {resource} on target {} failed during Destroy for session {}. Resources may remain; details are in the daemon logs.", session.target_template_id, session.id));
                Ok(false)
            }
        }
    }
}

/// The durable disposition of a session stopped by the close machinery.
#[derive(Clone, Copy, PartialEq, Eq)]
pub enum SuspendSettlement {
    Suspend,
    TemporaryStop,
}

impl SuspendSettlement {
    fn without_checkpoint(self, record: &SessionRecord) -> Result<()> {
        match self {
            Self::Suspend => crate::database::save_suspended_session(record),
            Self::TemporaryStop => crate::database::save_lifecycle_session(record),
        }
    }

    fn with_checkpoint(self, record: &SessionRecord) -> Result<()> {
        match self {
            Self::Suspend => crate::database::save_closed_session(record),
            Self::TemporaryStop => crate::database::save_temporary_close(record),
        }
    }
}

/// Whether an owning session has no workspace to archive. A record still
/// `Provisioning` has never had a worker connected, so there is no relay to
/// latch and no harness state to capture. A record mid-close or already
/// failed, with no target locator left, has no target to read a workspace
/// from at all. Every other state may hold work and must take the graceful
/// close's checkpoint.
pub fn has_nothing_to_checkpoint(session: &SessionRecord) -> bool {
    match session.state {
        SessionState::Provisioning | SessionState::StartupCleanup => true,
        SessionState::Parked
        | SessionState::Closing
        | SessionState::Destroying
        | SessionState::Error
        | SessionState::Lost => session.target.is_none(),
        SessionState::Running
        | SessionState::Disconnected
        | SessionState::Checkpointing
        | SessionState::Stopped
        | SessionState::DestroyedWithDataLoss => false,
    }
}

fn hold_live_sync_on_blocking_thread(
    owner: &crate::worker_lifecycle::WorkerPermit,
) -> Result<mj_core::recovery_gate::ProjectMemorySyncGuard> {
    let (gate, session_id) = owner.admission().gate_and_session();
    let slot = gate.project_memory_sync_slot(session_id);
    // Force-destroy runs on the daemon's blocking pool, after lifecycle
    // admission. Synchronous controller fixtures may run without a runtime.
    Ok(match tokio::runtime::Handle::try_current() {
        Ok(handle) => handle.block_on(slot.checkpoint()),
        Err(_) => futures::executor::block_on(slot.checkpoint()),
    })
}

fn remove_session_mirror_data(session_id: &str) -> Result<()> {
    let path = mj_core::config::DataLayout::current().session_mirror_build_dir(session_id, "");
    match std::fs::remove_dir_all(&path) {
        Ok(()) => Ok(()),
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(error) => {
            Err(error).with_context(|| format!("remove session mirror {}", path.display()))
        }
    }
}

fn finish_retired_session_destroy(session_id: &str) -> Result<()> {
    let checkpoint = crate::database::load_session_checkpoint(session_id)?;
    super::checkpoint::remove_session_checkpoint_archives(
        &mj_core::config::DataLayout::current().sessions_dir(),
        session_id,
        checkpoint.as_ref(),
    )?;
    remove_session_mirror_data(session_id)?;
    mj_core::attachment::AttachmentStore::controller(session_id)?
        .remove_session_data()
        .context("remove retired-harness session image attachments")?;
    crate::database::delete_retired_harness_session(session_id)?;
    Ok(())
}

/// Stop access to a placed environment and report whether retirement was deferred.
fn teardown_stopping_session(
    session: &SessionRecord,
    config: &mj_core::config::Config,
    executor: &(impl CommandExecutor + Sync),
    owns_environment: bool,
    clone_prerequisite: super::worktree::CloneRetirementPrerequisite,
) -> Result<bool> {
    if !owns_environment {
        super::environment::stop_borrower(&session.id, config, executor)?;
        retire_worker_restart_intent(&session.id)?;
        return Ok(false);
    }
    let Some(locator) = &session.target else {
        return Ok(false);
    };
    let backend = backend_locator(locator, session, config)?;
    if targets::quiesce_plan(&backend, &session.id)?.is_some() {
        super::environment::quiesce_session_environment(session, config, executor)?;
        return Ok(true);
    }
    super::environment::retire_session_environment_with_clone_prerequisite(
        session,
        config,
        executor,
        BranchDisposition::Keep,
        clone_prerequisite,
    )?;
    Ok(false)
}

/// Exact teardown proved there is no process left whose boot must be
/// preserved. Retire the intent before publishing a different placement. A
/// sub-agent's teardown removes only its own worker and private state, which
/// is all its intent covers.
fn retire_worker_restart_intent(session_id: &str) -> Result<()> {
    if let Some(intent) = crate::database::load_worker_restart(session_id)? {
        crate::database::finish_worker_restart(session_id, &intent.operation_id)?;
    }
    Ok(())
}

fn apply_close_checkpoint_started(record: &mut SessionRecord, updated_at: String) {
    record.state = SessionState::Closing;
    record.updated_at = updated_at;
    record.last_checkpoint_error = None;
}

/// Record a close whose checkpoint failed.
///
/// An ordinary failure is non-destructive: the session returns to the state it
/// had. A restart that left no live worker cannot return to Running, because
/// nothing is listening there any more; it records `Error` so the session stops
/// being polled, and keeps its target for a later resume or forced close.
/// Neither can a close running on a worker started without its harness, which
/// failed to open (`harness_failure`): nothing there can run a turn.
fn apply_close_checkpoint_failure(
    record: &mut SessionRecord,
    previous: &SessionRecord,
    error: &anyhow::Error,
    updated_at: String,
    harness_failure: Option<&mj_core::relay::WorkerHarnessStartupFailure>,
) {
    if let Some(failure) = harness_failure {
        record.state = SessionState::Error;
        record.last_error = Some(format!(
            "the harness failed to open the session ({failure}), and the close could not save \
             the session without it; resume to retry the harness, or explicitly destroy it \
             with mj destroy: {error:#}"
        ));
    } else if WorkerRestartLeftNoWorker::marks(error) {
        record.state = SessionState::Error;
        record.last_error = Some(format!(
            "close failed and left the session without a live worker; retry the close, \
             resume from its checkpoint, or explicitly destroy it with mj destroy: {error:#}"
        ));
    } else {
        record.state = state_after_unsealed_close(previous);
    }
    record.last_checkpoint_error = Some(format!("{error:#}"));
    record.updated_at = updated_at;
}

/// The state a session goes back to when its close stops before sealing the
/// relay. `Closing` there is only the intent of this close, or of one
/// interrupted before it sealed the relay, and the relay is still open, so the
/// session is running.
/// Whether the worker answered a Close with a definite refusal. A validation
/// rejection means the relay never accepted the command; a lost or retryable
/// answer does not say that, so it is not a refusal.
fn close_was_refused(error: &anyhow::Error) -> bool {
    error.chain().any(|cause| {
        cause
            .downcast_ref::<crate::worker_client::RelayRejected>()
            .is_some_and(|rejected| !rejected.is_retryable())
    })
}

fn state_after_unsealed_close(previous: &SessionRecord) -> SessionState {
    if previous.state == SessionState::Closing {
        SessionState::Running
    } else {
        previous.state
    }
}

fn apply_interrupted_close_error(
    record: &mut SessionRecord,
    error: &anyhow::Error,
    updated_at: &str,
) {
    let destroying = record.state == SessionState::Destroying;
    if !destroying {
        record.state = SessionState::Closing;
    }
    record.updated_at = updated_at.to_owned();
    record.last_error = Some(if destroying {
        format!("target cleanup is safely retryable from its verified checkpoint: {error:#}")
    } else {
        format!("close is safely resumable from its verified checkpoint: {error:#}")
    });
}

#[cfg(test)]
mod tests;
// Shared with mj-daemon's tests through the `test-support` feature.
#[doc(hidden)]
pub mod test_fixtures;
