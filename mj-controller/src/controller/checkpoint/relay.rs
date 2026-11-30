use super::*;

impl Controller {
    /// `source_relay` is the connection a Move holds on its source. When it
    /// holds none yet, this leases one and keeps it for the caller.
    pub(in crate::controller) async fn prepare_move_source_checkpoint(
        &self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: &SessionManagerControl,
        operation: &mut mj_core::state::MoveOperation,
        source_relay: &mut crate::controller::move_session::MoveSourceRelay,
    ) -> Result<()> {
        let retained = source_relay.owner();
        crate::worker_lifecycle::run_with_owner(
            admission,
            session_id,
            "prepare move source checkpoint",
            executor,
            retained,
            async {
                let snapshot = if source_relay.is_held() {
                    source_relay.sync(session_id).await?
                } else {
                    *source_relay = crate::controller::move_session::MoveSourceRelay::lease(
                        admission, manager, session_id,
                    )
                    .await?;
                    source_relay.snapshot()
                };
                if snapshot
                    .as_ref()
                    .is_some_and(|snapshot| snapshot.operational.checkpoint_only)
                {
                    operation.source_checkpoint_only = true;
                    crate::database::save_move_operation(operation)?;
                    return Ok(());
                }
                if snapshot.as_ref().is_some_and(|snapshot| {
                    matches!(
                        snapshot.operational.execution,
                        RelayExecutionState::Closing | RelayExecutionState::Closed
                    )
                }) {
                    return Ok(());
                }
                if !operation.source_checkpoint_only
                    && snapshot
                        .as_ref()
                        .is_some_and(|snapshot| snapshot.operational.native_session_is_ready())
                {
                    return Ok(());
                }
                ensure!(
                    !executor.cancellation_requested() && !operation.cancellation_requested,
                    "Move cancelled before source recovery"
                );
                operation.source_checkpoint_only = true;
                crate::database::save_move_operation(operation)?;
                executor.notify_notice("Recovering source data without starting its old harness");
                let (backend, worker_root) = self.worker_placement(session_id)?;
                let reconnect = targets::reconnect_plan(&backend, session_id)?
                    .commands
                    .into_iter()
                    .next()
                    .context("reconnect plan is empty")?;
                let launch = self.current_worker_launch_config(session_id, &backend)?;
                let connection = self
                    .restart_worker_with_installed_binary(
                        session_id,
                        executor,
                        InstalledWorkerRestart {
                            backend: &backend,
                            worker_root: &worker_root,
                            reconnect: &reconnect,
                            launch: Some(&launch),
                            prepared: false,
                            discard_queued_prompts: None,
                            staged_aws_profile: None,
                            swap_admission: None,
                            messages: &RESTART_FOR_CHECKPOINT,
                        },
                    )
                    .await?;
                if source_relay.is_held() {
                    source_relay.replace_connection(connection);
                } else {
                    adopt_restarted_checkpoint_relay(
                        admission,
                        session_id,
                        Some(manager),
                        connection,
                    )
                    .await?
                    .release();
                }
                Ok(())
            },
        )
        .await
    }

    /// Reach the session worker for a checkpoint, restarting it when the proxy
    /// cannot complete hello. A previous Stop can leave the daemon dead; failing
    /// that first connect without a bounce never gets to the barrier retry.
    #[allow(clippy::too_many_arguments)] // Session ownership is an explicit capability.
    pub(super) async fn open_checkpoint_relay(
        &self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        target: InstalledWorkerRestart<'_>,
        restart_if_unreachable: bool,
        held_relay: Option<ControllerRelayLease>,
    ) -> Result<(ControllerRelayLease, bool)> {
        let project_memory = match self.project_memory_sync_target(session_id) {
            Ok(target) => target,
            Err(error) => {
                tracing::warn!(
                    session_id,
                    error = format!("{error:#}"),
                    "project memory will not be synchronized during checkpoint reconnect"
                );
                None
            }
        };
        let connected = match held_relay {
            Some(mut relay) => {
                relay
                    .connection_mut()
                    .set_project_memory_target(project_memory.clone());
                match relay.connection_mut().sync().await {
                    Ok(_) => Ok(relay),
                    Err(error) => {
                        // Let go of the dead connection before the restart
                        // below leases the session again.
                        drop(relay);
                        Err(error)
                    }
                }
            }
            None => {
                connect_checkpoint_relay(
                    admission,
                    session_id,
                    manager,
                    target.reconnect,
                    project_memory.clone(),
                )
                .await
            }
        };
        match connected {
            Ok(relay) => Ok((relay, false)),
            Err(error) if worker_connect_needs_restart(&error) && restart_if_unreachable => {
                tracing::warn!(
                    session_id,
                    "checkpoint could not reach the worker; restarting it: {error:#}"
                );
                let mut connection = self
                    .restart_worker_for_checkpoint(
                        session_id,
                        executor,
                        target.backend,
                        target.worker_root,
                        target.reconnect,
                    )
                    .await?;
                connection.set_project_memory_target(project_memory);
                let relay =
                    adopt_restarted_checkpoint_relay(admission, session_id, manager, connection)
                        .await?;
                Ok((relay, true))
            }
            Err(error) if worker_connect_needs_restart(&error) => {
                Err(error.context(CheckpointDeferred::background_work()))
            }
            Err(error) => Err(error).context("connect to the session worker for checkpoint"),
        }
    }

    /// Kill a worker whose ACP turn will not finish, install the current
    /// binary, and reconnect. Restart recovery interrupts the in-flight prompt
    /// so a later BeginCheckpoint can be admitted.
    /// Start the worker again without its harness, so a checkpoint can be
    /// taken from the relay journal and the files on the target when the
    /// harness does not come back (R4-3). The same mode a Move uses to
    /// recover a source whose harness cannot start.
    pub(in crate::controller) async fn restart_worker_for_checkpoint_only(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        backend: &targets::TargetLocator,
        worker_root: &str,
        reconnect: &targets::CommandSpec,
    ) -> Result<StandaloneSession> {
        self.restart_worker_for_checkpoint_only_with_launch(
            session_id,
            executor,
            backend,
            worker_root,
            reconnect,
            None,
        )
        .await
    }

    pub(in crate::controller) async fn restart_worker_for_checkpoint_only_with_launch(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        backend: &targets::TargetLocator,
        worker_root: &str,
        reconnect: &targets::CommandSpec,
        base_launch: Option<mj_core::worker_launch::WorkerLaunchConfig>,
    ) -> Result<StandaloneSession> {
        let mut launch = match base_launch {
            Some(launch) => launch,
            None => self.current_worker_launch_config(session_id, backend)?,
        };
        launch.run_mode = mj_core::worker_launch::WorkerRunMode::CheckpointOnly;
        self.restart_worker_with_installed_binary(
            session_id,
            executor,
            InstalledWorkerRestart {
                backend,
                worker_root,
                reconnect,
                launch: Some(&launch),
                prepared: false,
                discard_queued_prompts: None,
                staged_aws_profile: None,
                swap_admission: None,
                messages: &RESTART_FOR_CHECKPOINT,
            },
        )
        .await
    }

    pub(super) async fn restart_worker_for_checkpoint(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        backend: &targets::TargetLocator,
        worker_root: &str,
        reconnect: &targets::CommandSpec,
    ) -> Result<StandaloneSession> {
        self.restart_worker_with_installed_binary(
            session_id,
            executor,
            InstalledWorkerRestart {
                backend,
                worker_root,
                reconnect,
                launch: None,
                prepared: false,
                discard_queued_prompts: None,
                staged_aws_profile: None,
                swap_admission: None,
                messages: &RESTART_FOR_CHECKPOINT,
            },
        )
        .await
    }
}
