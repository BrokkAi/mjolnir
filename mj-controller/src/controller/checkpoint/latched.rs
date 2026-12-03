use super::*;
use mj_core::targets::SshTrafficClass;

/// What a person is told when queued mailbox wakes are left out of a saved or
/// recovered queue: their messages are in the transcript, and the agent will
/// not receive them. `missed` is a past participle ("saved"), and `reason` a
/// whole clause.
pub(in crate::controller) fn lost_wakes_notice(count: usize, missed: &str, reason: &str) -> String {
    let (turns, their) = if count == 1 {
        ("turn", "Its")
    } else {
        ("turns", "Their")
    };
    format!(
        "{count} queued message {turns} could not be {missed}: {reason}. {their} messages stay in the transcript, but the agent will not receive them."
    )
}

async fn finish_memory_sync_before_capture(
    result: Result<()>,
    turn_protocol: bool,
    session_id: &str,
    fence: impl std::future::Future<Output = Result<()>>,
) -> Result<()> {
    if let Err(error) = result {
        if !turn_protocol {
            return Err(error.context("synchronize project memory for checkpoint"));
        }
        tracing::warn!(%session_id, error = format!("{error:#}"), "project-memory checkpoint sync failed");
        fence
            .await
            .context("project memory couldn't be fenced before capture")?;
    }
    Ok(())
}

impl Controller {
    #[allow(clippy::too_many_arguments)]
    pub(in crate::controller) async fn checkpoint_session_latched_for_operation_with_delivery(
        &self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        exclusivity: LatchExclusivity,
        export_policy: CheckpointExportPolicy,
        delivery: CheckpointDelivery,
        requested_operation_id: Option<&str>,
        held_relay: Option<ControllerRelayLease>,
        consent: &mj_core::suspend_consent::CaptureConsent,
    ) -> Result<LatchedCheckpoint> {
        self.checkpoint_session_latched_with_recovery_stage(
            admission,
            session_id,
            executor,
            manager,
            exclusivity,
            export_policy,
            delivery,
            exclusivity.holds_through_close(),
            requested_operation_id,
            held_relay,
            consent,
        )
        .await
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) async fn checkpoint_session_latched_with_recovery_stage(
        &self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        exclusivity: LatchExclusivity,
        export_policy: CheckpointExportPolicy,
        delivery: CheckpointDelivery,
        recovery_copy: bool,
        requested_operation_id: Option<&str>,
        held_relay: Option<ControllerRelayLease>,
        consent: &mj_core::suspend_consent::CaptureConsent,
    ) -> Result<LatchedCheckpoint> {
        let mut layout = self.session_export_layout(session_id, executor)?;
        if export_policy == CheckpointExportPolicy::OriginDelta {
            let origin_override = self
                .state
                .checkout(session_id)
                .ok()
                .and_then(|checkout| checkout.managed_worktree().cloned())
                .and_then(|worktree| {
                    crate::controller::lifecycle::origin_delta::managed_origin_override(&worktree)
                });
            for repository in &mut layout.repositories {
                repository.capture = CheckpointRepositoryCapture::OriginDelta;
                if repository.origin_override.is_none() {
                    repository.origin_override = origin_override.clone();
                }
            }
        } else if export_policy == CheckpointExportPolicy::HistoryOnly {
            let owner = self.state.workspace_owner(session_id).ok();
            let managed_worktree = self
                .state
                .checkout(session_id)
                .ok()
                .and_then(|checkout| checkout.managed_worktree().cloned());
            apply_history_only_policy(
                &mut layout.repositories,
                owner,
                &self.config,
                managed_worktree.as_ref(),
                executor,
            );
        } else if export_policy == CheckpointExportPolicy::SessionHandoff {
            for repository in &mut layout.repositories {
                repository.capture = CheckpointRepositoryCapture::MetadataOnly;
            }
        }
        // The layout-level future holds the whole capture protocol and is
        // very large in a debug build. Every wrapper above this one embeds
        // its callee's future, so an unboxed call here made each of the
        // wrappers that follow (up to the daemon action) carry a copy on the
        // thread stack; a direct `mj checkpoint` overflowed a 2 MiB Tokio
        // worker stack that way. Boxing it once here keeps them small.
        Box::pin(self.checkpoint_session_latched_with_layout_and_delivery(
            admission,
            session_id,
            executor,
            manager,
            exclusivity,
            export_policy,
            delivery,
            recovery_copy && export_policy != CheckpointExportPolicy::SessionHandoff,
            requested_operation_id,
            layout,
            held_relay,
            consent,
        ))
        .await
    }

    /// Capture an explicitly supplied repository layout using the unchanged
    /// checkpoint protocol. The caller owns the resulting artifact.
    ///
    /// `held_relay` is a connection the caller already holds on this session,
    /// such as a Move's hold on its source; the checkpoint uses it instead of
    /// leasing another.
    #[allow(clippy::too_many_arguments)]
    pub(in crate::controller) async fn checkpoint_session_latched_with_layout_and_delivery(
        &self,
        admission: &crate::recovery_gate::SessionAdmission,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        manager: Option<&SessionManagerControl>,
        exclusivity: LatchExclusivity,
        export_policy: CheckpointExportPolicy,
        delivery: CheckpointDelivery,
        recovery_copy: bool,
        requested_operation_id: Option<&str>,
        layout: SessionExportLayout,
        held_relay: Option<ControllerRelayLease>,
        consent: &mj_core::suspend_consent::CaptureConsent,
    ) -> Result<LatchedCheckpoint> {
        let memory_slot = admission
            .gate_and_session()
            .0
            .project_memory_sync_slot(session_id);
        let _memory_capture = memory_slot.checkpoint().await;
        crate::worker_lifecycle::run_admitted(admission, session_id, async {
        let pending_legacy_queue = crate::database::load_move_operation(session_id)?.is_some_and(|operation| operation.queue_admission_started && !operation.queue_admission_finished);
        let session = self
            .state
            .sessions
            .get(session_id)
            .with_context(|| format!("unknown session {session_id}"))?
            .clone();
        let checkout = self.state.checkout(session_id)?;
        let session_owns_managed_checkout = checkout.managed_worktree().is_some();
        session.validate_configuration_in(&checkout, &self.config)?;
        if let Some(target) = session.target.as_ref() {
            crate::worker_lifecycle::require(session_id)?.verify_target(target)?;
        }
        let backend = layout.backend.clone();
        let profile = self
            .config
            .profiles
            .get(&session.last_profile)
            .context("session profile is missing")?;
        let reconnect = targets::reconnect_plan(&backend, session_id)?
            .commands
            .into_iter()
            .next()
            .context("reconnect plan is empty")?;
        let memory_relay = targets::project_memory_relay_command(&backend, session_id)?;
        let worker_root = targets::worker_root(&backend, session_id)?;
        let harness_home = target_profile_home(&backend, session_id, profile);
        let harness_home = if matches!(backend, targets::TargetLocator::LocalBare { .. }) {
            // A compatible old worker can still export checkpoints after the
            // daemon is replaced. Give it the source home from its own launch
            // file, rather than the upgraded controller's compatibility link.
            mj_checkpoint::checkpoint::checkpoint_harness_home(
                Path::new(&worker_root),
                Path::new(&harness_home),
            )?
            .to_string_lossy()
            .into_owned()
        } else if matches!(backend, targets::TargetLocator::SshHostBare { .. }) {
            let launch = crate::controller::lifecycle::origin_delta::read_wire::<serde_json::Value>(
                &backend, session_id, &worker_root, "launch.json", executor)?;
            if let Some(installed) = launch.as_ref().and_then(mj_core::worker_launch::installed_harness_home_from_json) {
                let installed = mj_core::target_path::text(&installed);
                let command = targets::command_on_locator(mj_core::targets::SshTrafficClass::Control,
                    &backend, session_id, vec!["sh".into(), "-c".into(),
                    r#"case "$2" in /*) home=$2 ;; '~') home=$HOME ;; '~/'*) home="$HOME/${2#\~/}" ;; *) home="$HOME/$2" ;; esac; a=$(cd -P "$1" && pwd -P) && b=$(cd -P "$home" && pwd -P) && [ "$a" = "$b" ] && printf %s "$home""#.into(),
                    "mj-check-home".into(), harness_home.clone(), installed.clone()], "verify remote checkpoint harness home")?;
                let output = super::super::execute_checked(executor, command)?;
                String::from_utf8(output.stdout).context("remote checkpoint harness home is not UTF-8")?
            } else { harness_home }
        } else {
            harness_home
        };
        let SessionExportLayout {
            workspace_root,
            primary_repository,
            repositories,
            ..
        } = layout;
        let target_path = |path: &str| match &backend {
            targets::TargetLocator::AwsEc2 { .. } | targets::TargetLocator::SshBare { .. }
                if !path.starts_with('/') =>
            {
                PathBuf::from(format!("~/{path}"))
            }
            _ => PathBuf::from(path),
        };
        // Packing can outlive the relay capture barrier. Another export must
        // never replace the archive whose digest this operation transfers.
        let super::leftovers::TargetCheckpointOperation {
            id: operation_id,
            stage: remote_stage,
            archive: remote_archive,
        } = super::leftovers::TargetCheckpointOperation::new(&worker_root)?;
        let checkpointed_at = now();
        let target_manifest = TargetManifest {
            template_id: session.target_template_id.clone(),
            target_kind: backend.kind_name().into(),
            details: Default::default(),
        };
        let bundle_manifest = BundleManifest {
            id: session.bundle_id.clone(),
            primary_repository,
        };
        let session_manifest = |native_session_id: &str| SessionManifest {
            id: session.id.clone(),
            title: session.title.clone(),
            harness_kind: session.harness_kind,
            profile_id: session.last_profile.clone(),
            native_session_id: native_session_id.to_owned(),
            created_at: session.created_at.clone(),
            checkpointed_at: checkpointed_at.clone(),
            hel_version: env!("CARGO_PKG_VERSION").into(),
            relay_version: env!("CARGO_PKG_VERSION").into(),
            adapter_version: "acp-v1".into(),
        };
        let releases_after_capture = exclusivity == LatchExclusivity::ReleaseAfterLatch;
        // The stage and the archive belong to this operation from the first
        // command that can write either one. This is declared before the relay
        // lease, so an exit drops the lease, and with it the barrier, before
        // it removes them.
        let own_target_files = || {
            TargetCheckpointFiles::new(
                executor,
                &backend,
                session_id,
                &remote_stage,
                &remote_archive,
            )
        };
        let report_directories = self.checkpoint_report_directories(session_id)?;
        let mut target_files = None;
        let mut prestaged_capture = None;
        if releases_after_capture
            && let Some(native_session_id) = session.native_session_id.as_deref()
        {
            target_files.get_or_insert_with(own_target_files);
            let prestage = CheckpointCaptureSpec {
                protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
                session: session_manifest(native_session_id),
                target: target_manifest.clone(),
                bundle: bundle_manifest.clone(),
                relay_root: target_path(&worker_root),
                harness_home: target_path(&harness_home),
                workspace_root: target_path(&workspace_root),
                repositories: repositories.clone(),
                report_directories: Some(report_directories.clone()),
                allow_empty_native: false,
                stage_path: target_path(&remote_stage),
                refresh_existing: false,
            };
            let prestage_started = Instant::now();
            let prestaged = {
                let _recovery_copy = recovery_copy
                    .then(|| ProvisionStageGuard::new(executor, ProvisionStage::RecoveryCopy));
                run_checkpoint_staging_command(
                    executor,
                    &backend,
                    session_id,
                    &prestage,
                    capture_stdin_command,
                    "prestage target checkpoint",
                    None,
                )
            };
            match prestaged {
                Ok(output) => match serde_json::from_slice::<CapturedCheckpoint>(&output.stdout) {
                    Ok(captured) => {
                        prestaged_capture = Some(captured.clone());
                        tracing::info!(
                            session_id,
                            prestage_ms = prestage_started.elapsed().as_millis() as u64,
                            native_bytes = captured.native_bytes,
                            repository_bytes = captured.repository_bytes,
                            reused_native = captured.reused_native,
                            "checkpoint target state prestaged while ACP dispatch remained active"
                        );
                    },
                    Err(error) => tracing::warn!(
                        session_id,
                        error = format!("{error:#}"),
                        "checkpoint prestage returned an invalid result; barrier capture will replace it"
                    ),
                },
                Err(error) => {
                    if executor.cancellation_requested() {
                        return Err(error.context("checkpoint prestage was cancelled"));
                    }
                    tracing::warn!(
                        session_id,
                        error = format!("{error:#}"),
                        "checkpoint prestage failed; barrier capture will collect a fresh generation"
                    );
                }
            }
        }
        let (mut relay, mut restarted_worker) = self
            .open_checkpoint_relay(admission,
                session_id,
                executor,
                manager,
                InstalledWorkerRestart {
                    backend: &backend,
                    worker_root: &worker_root,
                    reconnect: &reconnect,
                    launch: None,
                    prepared: false,
                    discard_queued_prompts: None,
                    staged_aws_profile: None,
                    swap_admission: None,
                    messages: &RESTART_FOR_CHECKPOINT,
                },
                // An automatic close is not worth restarting a worker for.
                match exclusivity {
                    LatchExclusivity::HoldThroughClose => true,
                    LatchExclusivity::HoldThroughIdleClose | LatchExclusivity::HoldThroughQuotaClose => false,
                    LatchExclusivity::ReleaseAfterLatch => {
                        session.harness_kind != HarnessKind::Kimi
                    }
                },
                held_relay,
            )
            .await?;
        if pending_legacy_queue && relay.connection_mut().protocol_version() < mj_core::relay::RELAY_COMMAND_RETENTION_PROTOCOL {
            // Older workers have no operation pins; retain their existing floor gate.
            bail!("move queue admission is incomplete; retry Move before checkpointing this destination");
        }
        if relay.connection_mut().protocol_version()
            < mj_core::relay::RELAY_CHECKPOINT_PROMPT_CONTEXT_PROTOCOL
        {
            let checkpoint_only = relay.sync_snapshot().await?.operational.checkpoint_only;
            if checkpoint_only {
                relay.release();
                let connection = self.upgrade_checkpoint_only_worker(
                    session_id, executor, &backend, &worker_root, &reconnect,
                ).await.context("upgrade the checkpoint-only worker without starting its harness")?;
                relay = adopt_restarted_checkpoint_relay(admission, session_id, manager, connection).await?;
                restarted_worker = true;
            } else if exclusivity != LatchExclusivity::HoldThroughClose {
                return Err(CheckpointDeferred::pending_context_worker_upgrade().into());
            } else {
                let manager = manager.context("the older worker cannot be upgraded for checkpoint without a session manager")?;
                relay.release();
                self.upgrade_session_worker_for_suspend(admission, session_id, executor, manager)
                    .await
                    .context("upgrade the worker before capturing pending prompt context")?;
                (relay, restarted_worker) = self.open_checkpoint_relay(
                admission,
                session_id,
                executor,
                Some(manager),
                InstalledWorkerRestart {
                    backend: &backend,
                    worker_root: &worker_root,
                    reconnect: &reconnect,
                    launch: None,
                    prepared: false,
                    discard_queued_prompts: None,
                    staged_aws_profile: None,
                    swap_admission: None,
                    messages: &RESTART_FOR_CHECKPOINT,
                },
                true,
                None,
                ).await?;
            }
        }
        if let Some(captured) = &prestaged_capture {
            record_checkpoint_report_notice(&mut relay, session_id, captured).await;
        }
        let quota_recovery = if exclusivity == LatchExclusivity::HoldThroughQuotaClose {
            let snapshot = relay.connection_mut().sync().await?;
            Some(super::super::move_session::quota_move_recovery(&snapshot.operational)?.clone())
        } else { None };
        let (barrier, barrier_command_id) = loop {
            let snapshot = relay.connection_mut().sync().await?;
            // Restored native identity is not current-process readiness.
            // Startup gets its own cancellable budget; its timeout must not
            // enter the wedged-checkpoint worker-restart path below.
            let checkpoint_only = snapshot.operational.checkpoint_only;
            if !checkpoint_only
                && let Err(error) = wait_for_native_session_in_stage(
                    relay.connection_mut(),
                    executor,
                    targets::ProvisionStage::Starting,
                    session.harness_kind,
                )
                .await
                {
                    if let Some(failure) =
                        error.downcast_ref::<crate::controller::HarnessPreparationFailure>()
                    {
                        self.persist_harness_preparation_failure(
                            session_id,
                            &failure.to_string(),
                            &session.updated_at,
                        )
                        .await?;
                    }
                    return Err(error);
            }
            if exclusivity == LatchExclusivity::HoldThroughClose {
                let snapshot = relay.connection_mut().sync().await?;
                if !checkpoint_only && snapshot.operational.capacity_retry.is_some() {
                    // An explicit stop/move cancels recovery before sealing the
                    // checkpoint. Routine recovery copies preserve its deadline.
                    relay
                        .connection_mut()
                        .submit(
                            new_command_id("cancel-capacity-retry")?,
                            RelayCommand::CancelTurn,
                        )
                        .await?;
                }
            }
            if let Some(purpose) = exclusivity.close_purpose() {
                // Ask the predicate the upgrade observer asked, again, before
                // opening a barrier: the session can start working after the
                // observation, and an automatic close must not wait behind
                // that work or interrupt it.
                let snapshot = relay.connection_mut().sync().await?;
                if !snapshot.operational.safe_to_move(session.harness_kind, purpose) {
                    relay.release();
                    return Err(CheckpointDeferred::harness_busy().into());
                }
            }
            if exclusivity == LatchExclusivity::ReleaseAfterLatch {
                let snapshot = relay.connection_mut().sync().await?;
                if let Some(wait) = snapshot
                    .operational
                    .routine_checkpoint_wait(session.harness_kind)
                {
                    // The same answer the recovery coordinator acted on, asked
                    // again because the session can start working after the
                    // observation. A routine checkpoint must not open a
                    // barrier just to abandon it, so this defers before
                    // BeginCheckpoint is submitted. Close deliberately does
                    // not use this path and may interrupt the work instead.
                    relay.release();
                    return Err(CheckpointDeferred::from(wait).into());
                }
            }
            let barrier_command_id = new_command_id("checkpoint")?;
            if let Some(operation_id) = requested_operation_id {
                crate::database::correlate_checkpoint_barrier(
                    session_id,
                    operation_id,
                    &barrier_command_id,
                )?;
            }
            let timeout = if restarted_worker {
                CHECKPOINT_BARRIER_TIMEOUT_AFTER_RESTART
            } else {
                CHECKPOINT_BARRIER_TIMEOUT
            };
            let result = {
                let connection = relay.connection_mut();
                let preserves_uncertain_steering = connection.protocol_version()
                    >= mj_core::relay::RELAY_CHECKPOINT_UNCERTAIN_STEERING_PROTOCOL;
                connection
                    .submit(
                        barrier_command_id.clone(),
                        RelayCommand::BeginCheckpoint {
                            reason: Some("controller archive checkpoint".into()),
                            preserves_uncertain_steering,
                        },
                    )
                    .await?;
                wait_for_checkpoint_barrier(
                    connection,
                    session_id,
                    &barrier_command_id,
                    timeout,
                    BarrierBusyPolicy::of(exclusivity),
                    session.harness_kind,
                )
                .await
            };
            match result {
                Ok(barrier) => break (barrier, barrier_command_id),
                Err(error) if !restarted_worker && exclusivity.close_purpose().is_none() =>
                {
                    let recovery = self.recover_checkpoint_barrier(
                        session_id,
                        executor,
                        &mut relay,
                        &backend,
                        &worker_root,
                        &reconnect,
                        BarrierRecovery::Checkpoint(exclusivity),
                        None,
                        error,
                    ).await?;
                    if let BarrierRecoveryOutcome::CloseRejected(error) = recovery {
                        return Err(error);
                    }
                    restarted_worker = true;
                }
                Err(error) => return Err(error),
            }
        };
        if let Some(purpose) = exclusivity.close_purpose() {
            // The barrier freezes new turns, but background commands and
            // agent terminals run on. Tearing the target down would end them,
            // so an automatic close lets go instead.
            let mut settled = barrier.operational.clone();
            settled.checkpoint_barrier = None;
            if !settled.safe_to_move(session.harness_kind, purpose) {
                relay.cancel_abandoned_barrier(admission).await?;
                return Err(CheckpointDeferred::harness_busy().into());
            }
        }
        if let Some(expected) = &quota_recovery
            && super::super::move_session::quota_move_recovery(&barrier.operational).ok() != Some(expected)
        {
            relay.cancel_abandoned_barrier(admission).await?;
            anyhow::bail!("quota Move recovery changed before source close");
        }
        let barrier_ready_at = Instant::now();
        // Reconcile once while the checkpoint barrier keeps the harness idle.
        let memory_sync_cancel = tokio_util::sync::CancellationToken::new();
        {
            let turn_protocol = relay.connection_mut().protocol_version()
                >= mj_core::relay::RELAY_PROJECT_MEMORY_TURN_SYNC_PROTOCOL;
            let sync_result = {
                let sync = relay.connection_mut().sync_project_memory(
                    &memory_relay,
                    &self.config,
                    memory_sync_cancel.clone(),
                );
                tokio::pin!(sync);
                let cancelled = async {
                    loop {
                        if executor.cancellation_requested() {
                            memory_sync_cancel.cancel();
                            return;
                        }
                        tokio::time::sleep(Duration::from_millis(25)).await;
                    }
                };
                tokio::select! {
                    biased;
                    // A canonical swap already started must finish and report its result.
                    () = cancelled => {
                        sync.await.context("synchronize project memory for checkpoint")?;
                        bail!("project-memory synchronization for checkpoint was cancelled");
                    },
                    result = &mut sync => result,
                }
            };
            finish_memory_sync_before_capture(sync_result, turn_protocol, session_id, async {
                let fence = relay.connection_mut().fence_project_memory(&memory_relay, memory_sync_cancel.clone());
                tokio::pin!(fence);
                tokio::select! {
                    biased;
                    () = async {
                        loop {
                            if executor.cancellation_requested() {
                                memory_sync_cancel.cancel();
                                return;
                            }
                            tokio::time::sleep(Duration::from_millis(25)).await;
                        }
                    } => anyhow::bail!("project-memory synchronization for checkpoint was cancelled"),
                    result = &mut fence => result,
                }
            }).await?;
        }
        let cursor = barrier
            .operational
            .checkpoint_ready
            .clone()
            .context("relay reported a checkpoint barrier without its ready cursor")?;
        // Read the complete, compacted projection at the barrier. A live
        // window may still hold full copies of rows spilled by startup backfill.
        let projection_id = barrier.materialized.session_id.clone();
        let materialized = mj_core::runtime::spawn_blocking(move || {
            if let Err(error) = crate::database::compact_materialized_transcript_all_through(
                &projection_id,
                cursor.ordinal,
            ) {
                tracing::warn!(session_id = %projection_id, error = %format!("{error:#}"),
                    "could not spill settled tool details before checkpoint");
            }
            crate::database::load_materialized_session(&projection_id)?
                .context("checkpoint durable projection disappeared")
        })
        .await
        .context("checkpoint history load task failed")??;
        let expected_ordinal = materialized.applied_event_ordinal;
        let expected_digest = materialized.applied_event_digest.clone();
        ensure!(
            expected_ordinal == barrier.operational.latest_ordinal,
            "checkpoint projection frontier {expected_ordinal} does not match relay frontier {}",
            barrier.operational.latest_ordinal
        );
        ensure!(
            expected_digest == barrier.operational.latest_digest,
            "checkpoint projection digest does not match the relay frontier digest"
        );
        ensure_exact_checkpoint_cut(&cursor, expected_ordinal, &expected_digest)?;
        let mut canonical_session = canonical_session_from_materialized_owned(materialized)?;
        canonical_session.uncertain_steering = barrier
            .operational
            .steering
            .as_ref()
            .filter(|steering| steering.uncertain_held_prompt().is_some())
            .map(mj_core::archive::CanonicalUncertainSteering::from);
        if barrier
            .operational
            .relay_protocol_version
            .is_some_and(|v| v >= mj_core::assessment::PROTOCOL)
        {
            canonical_session.assessment_state =
                Some(serde_json::to_value(mj_core::assessment::Checkpoint {
                    open_request: barrier.operational.relay_protocol_version
                        .filter(|v| *v >= mj_core::relay::RELAY_OPEN_REQUEST_PROTOCOL)
                        .map(|_| mj_core::assessment::CheckpointOpenRequest {
                            request: barrier.operational.open_request.clone(),
                            person_input_through: barrier.operational.person_input_through,
                        }),
                    version: 1,
                    context: barrier.operational.assessment_context.as_deref().cloned(),
                    assessment: barrier.operational.assessment.as_deref().cloned(),
                    continuation: barrier.operational.continuation.clone(),
                    capacity_retry: barrier.operational.capacity_retry.clone(),
                    turn_completion: barrier.operational.turn_completion.clone(),
                })?);
        }
        // An explicit empty stack prevents restore from seeding an already
        // cleared notification from the older assessment record.
        if barrier.operational.supports_notification_stack() {
            canonical_session.notification_stack =
                Some(barrier.operational.notification_stack.as_ref().clone());
        }
        // The worker owns accepted mail; the daemon already marked it accepted
        // and will not send it again. It also owns a queued mailbox wake's
        // prompt: the projection shows the wake's messages as rows of their own
        // and keeps no payload for it. Ask the worker for both while the latch
        // still holds the cut. At protocol 97 one paged read, bound to the cut,
        // returns the mailbox and every wake's prompt, so the wakes it returns
        // are the ones at the cut by construction. Older workers answer a wake
        // with `ReadQueuedCommand`, which is not bound to the cut, so the wakes
        // come first and the cut-bound mailbox read after them proves what they
        // read: it refuses once the relay has moved.
        let wakes: Vec<usize> = canonical_session
            .queued_prompts
            .iter()
            .enumerate()
            .filter(|(_, queued)| {
                queued.content.is_empty()
                    && mj_core::continuation::carries_mailbox_wake(&queued.command_id)
            })
            .map(|(index, _)| index)
            .collect();
        let worker_protocol = relay.connection_mut().protocol_version();
        if worker_protocol >= mj_core::relay::RELAY_CHECKPOINT_MAILBOX_PAGES_PROTOCOL {
            let mut read = relay
                .connection_mut()
                .read_checkpoint_mailbox_pages(barrier_command_id.clone(), cursor.clone())
                .await
                .context("read the worker's mail and queued wakes at the checkpoint cut")?;
            for &index in &wakes {
                let queued = &mut canonical_session.queued_prompts[index];
                queued.content = read
                    .wake_prompts
                    .remove(&queued.command_id)
                    .filter(|prompt| !prompt.is_empty())
                    .with_context(|| {
                        format!(
                            "the worker's queue holds no prompt for mailbox wake {}",
                            queued.command_id
                        )
                    })?;
            }
            canonical_session.mailbox = (!read.mailbox.is_empty()).then_some(read.mailbox);
        } else if worker_protocol >= mj_core::relay::RELAY_CHECKPOINT_MAILBOX_PROTOCOL {
            for &index in &wakes {
                let queued = &mut canonical_session.queued_prompts[index];
                let command = relay
                    .connection_mut()
                    .read_queued_command(queued.command_id.clone())
                    .await
                    .with_context(|| {
                        format!(
                            "read queued mailbox wake {} from the worker",
                            queued.command_id
                        )
                    })?;
                let prompt = command
                    .as_ref()
                    .and_then(RelayCommand::prompt_blocks)
                    .filter(|prompt| !prompt.is_empty())
                    .with_context(|| {
                        format!(
                            "the worker's queue holds no prompt for mailbox wake {}",
                            queued.command_id
                        )
                    })?;
                queued.content = prompt
                    .iter()
                    .map(serde_json::to_value)
                    .collect::<serde_json::Result<_>>()?;
            }
            let mut mailbox = relay
                .connection_mut()
                .read_checkpoint_mailbox(barrier_command_id.clone(), cursor.clone())
                .await
                .context("read the worker's mail at the checkpoint cut")?;
            if worker_protocol >= mj_core::relay::RELAY_CHECKPOINT_QUOTA_INPUT_PROTOCOL {
                mailbox.quota_input = relay
                    .connection_mut()
                    .read_checkpoint_quota_input(barrier_command_id.clone(), cursor.clone())
                    .await
                    .context("read the worker's quota-interrupted input at the checkpoint cut")?;
            }
            canonical_session.mailbox = (!mailbox.is_empty()).then_some(mailbox);
        } else {
            if !wakes.is_empty() && !barrier.operational.checkpoint_only {
                // This worker cannot give the checkpoint a wake's prompt, but
                // its harness starts the wake as soon as the barrier lets go.
                relay.cancel_abandoned_barrier(admission).await?;
                return Err(CheckpointDeferred::queued_mailbox_wake().into());
            }
            if !wakes.is_empty() {
                // A checkpoint-only worker never starts the wake, so waiting
                // would never end. Save the rest and say what was left out, as
                // for its undelivered mail.
                let dropped: Vec<String> = wakes
                    .iter()
                    .rev()
                    .map(|&index| canonical_session.queued_prompts.remove(index).command_id)
                    .collect();
                tracing::warn!(
                    session_id,
                    dropped = ?dropped,
                    "this worker predates checkpoint mail, so its queued mailbox wakes cannot be read at the cut and are not in the checkpoint"
                );
                executor.notify_notice(&lost_wakes_notice(
                    dropped.len(),
                    "saved",
                    "this session's worker is too old to save queued messages",
                ));
            }
            if !barrier.operational.undelivered_mailbox_event_keys.is_empty() {
                let keys = &barrier.operational.undelivered_mailbox_event_keys;
                tracing::warn!(
                    session_id,
                    undelivered = ?keys,
                    "this worker predates checkpoint mail; its accepted, undelivered messages are not in the checkpoint"
                );
                executor.notify_notice(&format!(
                    "{} accepted message{} not yet delivered to this session could not be saved, because its worker predates saving them. {} not arrive after resume.",
                    keys.len(),
                    if keys.len() == 1 { "" } else { "s" },
                    if keys.len() == 1 { "It will" } else { "They will" },
                ));
            }
        }
        {
            let (native_use_evidence, pending_prompt_context) = relay
                .connection_mut()
                .read_checkpoint_native_use(barrier_command_id.clone(), cursor.clone())
                .await
                .context("read the worker's native-session-use evidence and pending prompt context at the checkpoint cut")?;
            canonical_session.native_use_evidence = native_use_evidence;
            canonical_session.pending_prompt_context = pending_prompt_context;
        }
        let native_session_id = barrier
            .operational
            .native_session_id
            .clone()
            .or_else(|| session.native_session_id.clone())
            .context("harness did not report its native session ID")?;

        let relay_protocol = relay.connection_mut().protocol_version();
        // The latch holds: this projection sits exactly at the barrier's ready
        // cursor. Exporting and transferring the archive needs the barrier, not
        // the connection, so hand it back and let the dashboard keep syncing
        // and submitting while the slow phase runs.
        if exclusivity == LatchExclusivity::ReleaseAfterLatch {
            relay.end_latch();
        }

        // Reuse before exporting: verifying an installed archive costs far less
        // than exporting and transferring an identical one. A reused archive's
        // frontier trails the cursor its caller seals by the checkpoint's own
        // bookkeeping events, and only by those; resume rolls the controller's
        // projection back to the archived record.
        if export_policy == CheckpointExportPolicy::ReuseUnchangedArchive
            && delivery == CheckpointDelivery::DownloadToDaemon
            // Host worktree edits do not advance the relay frontier. Always
            // recapture before retiring one, including archives written by
            // older workers that only recorded its Git metadata.
            && !session_owns_managed_checkout
            && let Some(artifact) = reusable_installed_checkpoint(
                session_id,
                session.checkpoint.as_deref(),
                &native_session_id,
                cursor.ordinal,
                &canonical_session,
            )
        {
            return Ok(LatchedCheckpoint {
                _worker_owner: crate::worker_lifecycle::require(session_id)?,
                artifact,
                relay,
                barrier_command_id,
                cursor,
            });
        }

        // Close must keep ACP dispatch frozen until it seals the relay, so only
        // an ordinary checkpoint may hand dispatch back at the end of its
        // export. `completion` also records whether an error path still has a
        // barrier to cancel.
        let mut completion = CheckpointCompletion::HeldBarrier;

        let mut repositories = repositories;
        if export_policy == CheckpointExportPolicy::OriginDeltaRaw
            && relay_protocol >= mj_core::relay::RELAY_RAW_ORIGIN_DELTA_PROTOCOL
        {
            for repository in &mut repositories {
                if repository.capture == CheckpointRepositoryCapture::MetadataOnly {
                    repository.capture = CheckpointRepositoryCapture::OriginDeltaRaw;
                }
            }
        } else if export_policy == CheckpointExportPolicy::OriginDeltaCutoff
            && relay_protocol >= mj_core::relay::RELAY_CUTOFF_ORIGIN_DELTA_PROTOCOL
            && let Some(cutoff) = super::super::backend::session_history_cutoff(&session)?
        {
            let owner = self.state.workspace_owner(session_id)?;
            let cutoff_repository_id = owner
                .checkout
                .as_ref()
                .map(|checkout| checkout.repository_id.as_str());
            let mut exclude_commits = vec![cutoff.head];
            if let Some(base) = cutoff.base
                && !exclude_commits.contains(&base)
            {
                exclude_commits.push(base);
            }
            for repository in &mut repositories {
                if repository.capture == CheckpointRepositoryCapture::RemoteWorkspace
                    && cutoff_repository_id == Some(repository.id.as_str())
                {
                    repository.capture = CheckpointRepositoryCapture::OriginDeltaCutoff {
                        exclude_commits: exclude_commits.clone(),
                    };
                    repository.origin_override = None;
                }
            }
        }

        let exported: Result<CheckpointArtifact> = async {
            let target_files = target_files.get_or_insert_with(own_target_files);
            let spec = CheckpointExportSpec {
                consent: consent.clone(),
                protocol_version: CheckpointRepositoryCapture::export_protocol_version(&repositories),
                session: session_manifest(&native_session_id),
                target: target_manifest,
                bundle: bundle_manifest,
                relay_root: target_path(&worker_root),
                harness_home: target_path(&harness_home),
                workspace_root: target_path(&workspace_root),
                repositories,
                report_directories: Some(report_directories),
                canonical_session,
                output_path: target_path(&remote_archive),
            };
            // Only the single-shot export path measures itself here; the
            // capture/pack path already logs its own phases above.
            let mut export_ms: Option<u64> = None;
            let exported = if releases_after_capture {
                let capture_spec = CheckpointCaptureSpec {
                    protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
                    session: spec.session.clone(),
                    target: spec.target.clone(),
                    bundle: spec.bundle.clone(),
                    relay_root: spec.relay_root.clone(),
                    harness_home: spec.harness_home.clone(),
                    workspace_root: spec.workspace_root.clone(),
                    repositories: spec.repositories.clone(),
                    report_directories: spec.report_directories.clone(),
                    allow_empty_native: current_native_session_is_unused(
                        &spec.canonical_session,
                        Some(spec.session.native_session_id.as_str()),
                    ),
                    stage_path: target_path(&remote_stage),
                    refresh_existing: true,
                };
                let capture_started = Instant::now();
                let captured = {
                    let _recovery_copy = recovery_copy.then(|| {
                        ProvisionStageGuard::new(executor, ProvisionStage::RecoveryCopy)
                    });
                    run_checkpoint_staging_command(
                        executor,
                        &backend,
                        session_id,
                        &capture_spec,
                        capture_stdin_command,
                        "capture target checkpoint",
                        None,
                    )?
                };
                let captured: CapturedCheckpoint = serde_json::from_slice(&captured.stdout)
                    .context("decode captured checkpoint result")?;
                tracing::info!(
                    session_id,
                    capture_ms = capture_started.elapsed().as_millis() as u64,
                    barrier_held_ms = barrier_ready_at.elapsed().as_millis() as u64,
                    native_bytes = captured.native_bytes,
                    repository_bytes = captured.repository_bytes,
                    reused_native = captured.reused_native,
                    "checkpoint target state captured; releasing ACP dispatch"
                );
                completion = release_checkpoint_after_capture(
                    &mut relay,
                    session_id,
                    &barrier_command_id,
                    &cursor,
                    session.harness_kind,
                )
                .await?;
                record_checkpoint_report_notice(&mut relay, session_id, &captured).await;
                let pack_stage_path = target_path(&remote_stage);
                let pack_spec = CheckpointPackSpecRef {
                    protocol_version: CHECKPOINT_STAGING_PROTOCOL_VERSION,
                    relay_root: &spec.relay_root,
                    stage_path: &pack_stage_path,
                    canonical_session: &spec.canonical_session,
                    output_path: &spec.output_path,
                };
                let pack_started = Instant::now();
                let output = {
                    let _recovery_copy = recovery_copy.then(|| {
                        ProvisionStageGuard::new(executor, ProvisionStage::RecoveryCopy)
                    });
                    run_checkpoint_staging_command(
                        executor,
                        &backend,
                        session_id,
                        &pack_spec,
                        pack_stdin_command,
                        "pack target checkpoint",
                        None,
                    )?
                };
                tracing::info!(
                    session_id,
                    pack_ms = pack_started.elapsed().as_millis() as u64,
                    "checkpoint archive packaged after ACP dispatch resumed"
                );
                output
            } else {
                let export_started = Instant::now();
                let output = {
                    let _recovery_copy = recovery_copy.then(|| {
                        ProvisionStageGuard::new(executor, ProvisionStage::RecoveryCopy)
                    });
                    run_checkpoint_staging_command(
                        executor,
                        &backend,
                        session_id,
                        &spec,
                        export_stdin_command,
                        "export target checkpoint",
                        None,
                    )?
                };
                export_ms = Some(export_started.elapsed().as_millis() as u64);
                output
            };
            let target_checkpoint: mj_checkpoint::checkpoint::TargetCheckpoint =
                serde_json::from_slice(&exported.stdout)
                    .context("decode target checkpoint result")?;
            if let Some(export_ms) = export_ms {
                // A worker that predates the timings field reports nothing, so
                // the phase numbers read as zero; `timings_reported` says which.
                let timings = target_checkpoint.timings.unwrap_or_default();
                tracing::info!(
                    session_id,
                    export_ms,
                    timings_reported = target_checkpoint.timings.is_some(),
                    native_ms = timings.native_ms,
                    repositories_ms = timings.repositories_ms,
                    archive_ms = timings.archive_ms,
                    worker_total_ms = timings.total_ms,
                    "checkpoint archive exported on the target"
                );
            }
            if target_checkpoint.event_frontier != expected_ordinal {
                bail!(
                    "target checkpoint event frontier changed: expected {expected_ordinal}, found {}",
                    target_checkpoint.event_frontier
                );
            }
            if target_checkpoint.event_frontier_digest != expected_digest {
                bail!("target checkpoint event frontier digest changed");
            }

            let captured_queue = Some((
                spec.canonical_session.queued_prompts.clone(),
                spec.canonical_session.mailbox.clone(),
                spec.canonical_session.uncertain_steering.clone(),
            ));
            let exported_manifest = target_checkpoint.manifest.clone();

            if delivery == CheckpointDelivery::KeepOnSourceTarget {
                if completion == CheckpointCompletion::HeldBarrier {
                    relay
                        .sync_snapshot()
                        .await
                        .and_then(|snapshot| {
                            if releases_after_capture {
                                validate_automatic_checkpoint_barrier_snapshot(
                                    &snapshot,
                                    &barrier_command_id,
                                    &cursor,
                                    session.harness_kind,
                                )
                            } else {
                                validate_checkpoint_barrier_snapshot(
                                    &snapshot,
                                    &barrier_command_id,
                                    &cursor,
                                )
                            }
                        })
                        .context("checkpoint barrier changed while exporting source Move archive")?;
                }
                // Keep the archive on the source target so Move's transport
                // streams it directly to the destination without staging on
                // daemon disk.
                target_files.handed_off();
                return Ok(CheckpointArtifact {
                    metadata: CheckpointMetadata {
                        archive_path: target_checkpoint.path,
                        sha256: target_checkpoint.sha256,
                        created_at: checkpointed_at.clone(),
                        event_frontier: target_checkpoint.event_frontier,
                    },
                    native_session_id,
                    event_frontier_digest: expected_digest,
                    on_source_target: true,
                    manifest: exported_manifest,
                    captured_queue,
                });
            }

            // Checkpoint archives are immutable once controller metadata points
            // at them. A repeated checkpoint may have the same event frontier,
            // so a frontier-only name could overwrite the last known-good
            // archive before the metadata swap commits.
            let archive_id = new_command_id("archive")?;
            let destination = mj_core::config::DataLayout::current().sessions_dir().join(format!(
                "{session_id}-{}-{archive_id}.hel.zip",
                target_checkpoint.event_frontier
            ));
            let transfer = CheckpointTransfer {
                locator: &backend,
                session_id,
                operation_id: &operation_id,
                remote_archive: &remote_archive,
                destination: &destination,
                expected_sha256: &target_checkpoint.sha256,
                expected_event_frontier: target_checkpoint.event_frontier,
                expected_event_frontier_digest: &target_checkpoint.event_frontier_digest,
            };
            let metadata = {
                let _verifying = ProvisionStageGuard::new(executor, ProvisionStage::Verifying);
                let transfer_started = Instant::now();
                // Suspend on an SSH container host promotes the staged archive
                // into the host snapshot cache in place instead of uploading
                // the same bytes back, so the staging file outlives the
                // download under a durable row that Destroy and the expiry
                // sweep reclaim if this daemon stops first.
                let mut retained_staging = None;
                // The row is bookkeeping for crash recovery. If it cannot be
                // recorded, suspend still completes: the staging file is
                // removed at once and the host cache stays unpopulated.
                let staging_row = match transfer.host_staging_path() {
                    Some(staging_path) if exclusivity == LatchExclusivity::HoldThroughClose => {
                        let staging_path = staging_path?;
                        match super::record_host_staging_entry(
                            session_id,
                            &backend,
                            &operation_id,
                            &staging_path,
                        ) {
                            Ok(row_id) => Some(row_id),
                            Err(error) => {
                                tracing::warn!(
                                    session_id,
                                    error = %format!("{error:#}"),
                                    "could not record host staging row; suspend will not promote into the host snapshot cache"
                                );
                                None
                            }
                        }
                    }
                    _ => None,
                };
                let verified = if let Some(row_id) = staging_row {
                    match transfer.execute_retaining_host_staging(executor) {
                        Ok((verified, retained)) => {
                            retained_staging = retained.map(|retained| (retained, row_id));
                            verified
                        }
                        Err(error) => {
                            if crate::checkpoint_transfer::host_staging_may_remain(&error) {
                                // Removal failed: the row stays for Destroy and expiry.
                                super::notify_host_snapshot_cache_updated();
                            } else {
                                super::retire_host_staging_entry(row_id);
                            }
                            return Err(error);
                        }
                    }
                } else {
                    transfer.execute(executor)?
                };
                tracing::info!(
                    session_id,
                    transfer_and_checksum_ms = transfer_started.elapsed().as_millis() as u64,
                    "checkpoint archive transferred and checksum-verified"
                );
                let installed_archive = verified.archive_path().to_path_buf();
                let validate_transferred = || -> Result<()> {
                    ensure!(
                        verified.sha256() == target_checkpoint.sha256,
                        "target and controller checkpoint checksums differ"
                    );
                    ensure!(
                        verified.event_frontier_digest() == expected_digest,
                        "verified checkpoint event frontier digest changed"
                    );
                    Ok(())
                };
                // Every exit below that does not promote the retained staging
                // file removes it first.
                let release_staging = || {
                    if let Some((retained, row_id)) = &retained_staging {
                        super::release_host_staging(
                            &backend,
                            &retained.staging_path,
                            *row_id,
                            executor,
                        );
                    }
                };
                if let Err(error) = validate_transferred() {
                    release_staging();
                    return Err(remove_uninstalled_checkpoint(&installed_archive, error));
                }
                // A checkpoint that still holds its barrier proves workspace
                // consistency here instead. One that already released proved it
                // before releasing; the sha256 chain covers the transfer itself.
                if completion == CheckpointCompletion::HeldBarrier {
                    let revalidated = relay.sync_snapshot().await.and_then(|snapshot| {
                        if releases_after_capture {
                            validate_automatic_checkpoint_barrier_snapshot(
                                &snapshot,
                                &barrier_command_id,
                                &cursor,
                                session.harness_kind,
                            )
                        } else {
                            validate_checkpoint_barrier_snapshot(
                                &snapshot,
                                &barrier_command_id,
                                &cursor,
                            )
                        }
                    });
                    if let Err(error) = revalidated {
                        release_staging();
                        return Err(remove_uninstalled_checkpoint(
                            &installed_archive,
                            error.context(
                                "checkpoint barrier changed while transferring its archive",
                            ),
                        ));
                    }
                }
                // A bare SSH target's archive is already on the cache host:
                // promote it before the cleanup below removes it.
                let promotes_bare_archive = exclusivity == LatchExclusivity::HoldThroughClose
                    && matches!(
                        backend,
                        targets::TargetLocator::SshBare { .. }
                            | targets::TargetLocator::SshHostBare { .. }
                            | targets::TargetLocator::AwsEc2 { .. }
                    );
                if promotes_bare_archive {
                    super::promote_host_snapshot_cache_best_effort(
                        &super::HostCachePromotion {
                            session_id,
                            locator: &backend,
                            source_host_path: &remote_archive,
                            remove_source: false,
                            known_remote_home: None,
                            sha256: verified.sha256(),
                            staging_row_id: None,
                        },
                        executor,
                    );
                }
                if let Err(error) = transfer
                    .cleanup_plan(&verified)
                    .and_then(|plan| plan.execute(executor).map(|_| ()))
                {
                    release_staging();
                    return Err(remove_uninstalled_checkpoint(
                        &installed_archive,
                        error.context("clean target checkpoint staging"),
                    ));
                }
                // Packing removed the stage and the cleanup just removed the
                // archive, so nothing is left for the exit to remove.
                target_files.handed_off();
                // Best-effort atomic publish into host-owned snapshot cache
                // before the session's environment (e.g. container) is retired.
                if let Some((retained, row_id)) = &retained_staging {
                    super::promote_host_snapshot_cache_best_effort(
                        &super::HostCachePromotion {
                            session_id,
                            locator: &backend,
                            source_host_path: &retained.staging_path,
                            remove_source: true,
                            known_remote_home: retained.remote_home.as_deref(),
                            sha256: verified.sha256(),
                            staging_row_id: Some(*row_id),
                        },
                        executor,
                    );
                } else if exclusivity == LatchExclusivity::HoldThroughClose
                    && !promotes_bare_archive
                    && transfer.host_staging_path().is_none()
                {
                    super::publish_host_snapshot_cache_best_effort(
                        session_id,
                        &backend,
                        verified.archive_path(),
                        verified.sha256(),
                    );
                }
                CheckpointMetadata {
                    archive_path: verified.archive_path().to_path_buf(),
                    sha256: verified.sha256().to_string(),
                    created_at: checkpointed_at.clone(),
                    event_frontier: verified.event_frontier(),
                }
            };
            Ok(CheckpointArtifact {
                metadata,
                native_session_id,
                event_frontier_digest: expected_digest,
                on_source_target: false,
                manifest: exported_manifest,
                captured_queue,
            })
        }
        .await;

        let artifact = match exported {
            Ok(artifact) => artifact,
            Err(error) => {
                // The barrier freezes ACP dispatch until it ends. Nothing will
                // complete it now, and the connection that opened it is back
                // with the session actor, so cancel it instead of leaving the
                // harness frozen until that connection happens to drop. A
                // barrier released after the export is already gone.
                if completion == CheckpointCompletion::HeldBarrier
                    && let Err(cancel_error) = relay.cancel_abandoned_barrier(admission).await
                {
                    tracing::warn!(
                        session_id,
                        "failed checkpoint could not cancel its relay barrier: {cancel_error:#}"
                    );
                }
                return Err(error);
            }
        };
        Ok(LatchedCheckpoint {
            _worker_owner: crate::worker_lifecycle::require(session_id)?,
            artifact,
            relay,
            barrier_command_id,
            cursor,
        })

        }).await
    }
}

fn apply_history_only_policy(
    repositories: &mut [CheckpointRepositorySpec],
    owner: Option<&SessionRecord>,
    config: &mj_core::config::Config,
    managed_worktree: Option<&mj_core::state::ManagedWorktree>,
    executor: &impl CommandExecutor,
) {
    let bundle = owner.and_then(|owner| owner.project_bundle(config));
    let network_sources = owner
        .and_then(|owner| owner.project.as_deref())
        .map(|project| &project.network_sources);
    for repository in repositories {
        if repository.capture != CheckpointRepositoryCapture::PlainDirectory {
            repository.capture = CheckpointRepositoryCapture::MetadataOnly;
        }
        if repository.origin_override.is_none() {
            repository.origin_override = history_only_origin_override(
                &repository.id,
                owner,
                bundle,
                network_sources,
                managed_worktree,
                executor,
            );
        }
    }
}

fn history_only_origin_override(
    repository_id: &str,
    owner: Option<&SessionRecord>,
    bundle: Option<&mj_core::config::ProjectBundle>,
    network_sources: Option<
        &std::collections::BTreeMap<String, mj_core::remote_git::NetworkGitSource>,
    >,
    managed_worktree: Option<&mj_core::state::ManagedWorktree>,
    executor: &impl CommandExecutor,
) -> Option<String> {
    let accepted_project = owner.and_then(|owner| owner.project.as_deref());
    let primary_repository_id = bundle.map(|bundle| bundle.primary_repo.as_str());
    let accepted_source = |id: &str| {
        accepted_project
            .and_then(|project| project.network_sources.get(id))
            .map(|source| source.fetch_url.clone())
    };
    accepted_source(repository_id)
        .or_else(|| {
            primary_repository_id
                .filter(|primary| {
                    repository_id == super::HOST_CHECKOUT_REPOSITORY && *primary != repository_id
                })
                .and_then(accepted_source)
        })
        .or_else(|| {
            let source_id = if repository_id == super::HOST_CHECKOUT_REPOSITORY {
                primary_repository_id.unwrap_or(repository_id)
            } else {
                repository_id
            };
            let repository = bundle?
                .repositories
                .iter()
                .find(|repository| repository.id == source_id)?;
            network_sources
                .and_then(|sources| sources.get(source_id))
                .map(|source| source.fetch_url.clone())
                // `github_repositories` reports GitHub owner/name pairs for
                // credential scoping; resolve_repository is the helper that
                // returns the fetch URL this manifest must preserve.
                .or_else(|| {
                    mj_core::remote_git::resolve_repository(repository, executor)
                        .ok()
                        .map(|source| source.fetch_url)
                })
        })
        .or_else(|| {
            let is_primary = repository_id == super::HOST_CHECKOUT_REPOSITORY
                || primary_repository_id == Some(repository_id);
            is_primary
                .then_some(managed_worktree)
                .flatten()
                .and_then(crate::controller::lifecycle::origin_delta::managed_origin_override)
        })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::controller::test_support::{
        FIXTURE_FETCH_URL, checkout_with_network_remote, checkpoint_test_session, test_git,
    };
    use crate::targets::ProcessExecutor;
    use mj_core::config::{ProjectBundle, ProjectRepository};
    use mj_core::repository::ProjectBundleSnapshot;
    use mj_core::state::{ManagedCheckoutKind, ManagedWorktree, ManagedWorktreeTarget};
    use std::path::PathBuf;

    // Hard-won: 0d930fcd3: a failed checkpoint sync could capture while an earlier turn's delivery was still applying.
    #[tokio::test]
    async fn checkpoint_fences_every_turn_sync_failure_and_fails_if_fence_fails() {
        use std::sync::atomic::{AtomicBool, Ordering};
        let called = AtomicBool::new(false);
        // A prior turn may have lost a delivery reply even if this checkpoint
        // fails before it sends a delivery of its own.
        let early = Err(anyhow::anyhow!("snapshot failed before delivery"));
        finish_memory_sync_before_capture(early, true, "session", async {
            called.store(true, Ordering::SeqCst);
            Ok(())
        })
        .await
        .unwrap();
        assert!(called.load(Ordering::SeqCst));
        let failed = Err(anyhow::anyhow!("relay disconnected"));
        let error = finish_memory_sync_before_capture(failed, true, "session", async {
            anyhow::bail!("fence relay lost")
        })
        .await
        .unwrap_err();
        assert!(format!("{error:#}").contains("project memory couldn't be fenced before capture"));
        called.store(false, Ordering::SeqCst);
        finish_memory_sync_before_capture(Ok(()), true, "session", async {
            called.store(true, Ordering::SeqCst);
            Ok(())
        })
        .await
        .unwrap();
        assert!(!called.load(Ordering::SeqCst));
    }

    #[test]
    fn history_only_capture_preserves_managed_network_origin_provenance() {
        let (source, _remote_parent, _remote) = checkout_with_network_remote();
        let project_bundle = ProjectBundle {
            primary_repo: "source-id".into(),
            repositories: vec![ProjectRepository {
                id: "source-id".into(),
                github: None,
                local: Some(source.path().to_path_buf()),
                destination: PathBuf::from("project"),
                git_ref: None,
                mbx_namespace: None,
            }],
        };
        let project =
            crate::project_catalog::snapshot(&project_bundle, &ProcessExecutor, false).unwrap();
        let session_id = "0123456789abcdef0123456789abcdef";
        let root = tempfile::tempdir().unwrap();
        let worktree = ManagedWorktree {
            kind: ManagedCheckoutKind::Clone,
            source_project_directory: source.path().to_path_buf(),
            source_repository: source.path().to_path_buf(),
            worktree_root: root.path().join("managed-clone"),
            branch: format!("mj/{session_id}"),
            target: ManagedWorktreeTarget::Local,
            base_commit: Some(test_git(source.path(), &["rev-parse", "HEAD"])),
        };
        super::super::super::worktree::create_managed_worktree(
            &ProcessExecutor,
            &worktree,
            None,
            super::super::super::worktree::PrimaryCheckoutRequirement::Any,
        )
        .unwrap();
        test_git(&worktree.worktree_root, &["remote", "remove", "origin"]);

        let mut owner = checkpoint_test_session(session_id);
        owner.project = Some(
            ProjectBundleSnapshot {
                bundle: project_bundle,
                identities: project.identities.clone(),
                network_sources: project.network_sources.clone(),
                plain_directories: Default::default(),
            }
            .into(),
        );
        owner.managed_worktree = Some(Box::new(worktree.clone()));

        let mut repositories = vec![
            CheckpointRepositorySpec {
                id: super::super::HOST_CHECKOUT_REPOSITORY.into(),
                relative_destination: PathBuf::from("project"),
                capture: CheckpointRepositoryCapture::RemoteWorkspace,
                origin_override: None,
            },
            CheckpointRepositorySpec {
                id: "plain-project".into(),
                relative_destination: PathBuf::from("plain-project"),
                capture: CheckpointRepositoryCapture::PlainDirectory,
                origin_override: None,
            },
        ];
        apply_history_only_policy(
            &mut repositories,
            Some(&owner),
            &mj_core::config::Config::default(),
            Some(&worktree),
            &ProcessExecutor,
        );

        assert_eq!(
            repositories[0].capture,
            CheckpointRepositoryCapture::MetadataOnly
        );
        assert_eq!(
            repositories[0].origin_override.as_deref(),
            Some(FIXTURE_FETCH_URL)
        );
        assert_eq!(
            repositories[1].capture,
            CheckpointRepositoryCapture::PlainDirectory
        );
        // A secondary repository without a recorded or resolvable network source
        // must never inherit the primary managed clone's origin.
        let mut secondary_only = vec![CheckpointRepositorySpec {
            id: "secondary-repo".into(),
            relative_destination: PathBuf::from("secondary"),
            capture: CheckpointRepositoryCapture::RemoteWorkspace,
            origin_override: None,
        }];
        apply_history_only_policy(
            &mut secondary_only,
            Some(&owner),
            &mj_core::config::Config::default(),
            Some(&worktree),
            &ProcessExecutor,
        );
        assert_eq!(
            secondary_only[0].capture,
            CheckpointRepositoryCapture::MetadataOnly
        );
        assert_eq!(secondary_only[0].origin_override, None);
        let snapshot = mj_checkpoint::archive::collect_git_metadata_snapshot(
            &mj_checkpoint::archive::SystemGit,
            &worktree.worktree_root,
            &mj_checkpoint::archive::GitCollectionSpec {
                id: repositories[0].id.clone(),
                relative_destination: repositories[0].relative_destination.clone(),
                history: mj_checkpoint::archive::GitHistoryMode::NoBundle,
                origin_override: repositories[0].origin_override.clone(),
            },
        )
        .unwrap();
        assert!(snapshot.metadata.review_refs_metadata_only);
        assert_eq!(snapshot.metadata.origin, FIXTURE_FETCH_URL);

        let manifest = mj_checkpoint::archive::ArchiveManifest {
            schema_version: 1,
            format: "hel-checkpoint".into(),
            session: mj_checkpoint::archive::SessionManifest {
                id: session_id.into(),
                title: owner.title.clone(),
                harness_kind: owner.harness_kind,
                profile_id: owner.last_profile.clone(),
                native_session_id: "native".into(),
                created_at: owner.created_at.clone(),
                checkpointed_at: owner.updated_at.clone(),
                hel_version: "test".into(),
                relay_version: String::new(),
                adapter_version: String::new(),
            },
            target: mj_checkpoint::archive::TargetManifest {
                template_id: "local-bare".into(),
                target_kind: "local-bare".into(),
                details: Default::default(),
            },
            bundle: mj_checkpoint::archive::BundleManifest {
                id: owner.bundle_id.clone(),
                primary_repository: repositories[0].id.clone(),
            },
            repositories: vec![mj_core::archive::RepositoryManifest {
                metadata: snapshot.metadata,
                committed_bundle_path: String::new(),
                staged_patch_path: String::new(),
                unstaged_patch_path: String::new(),
                untracked_tar_path: String::new(),
                conflicted_worktree_tar_path: None,
                operation_state_tar_path: None,
                linked_worktrees: Vec::new(),
                origin_delta_pack_path: None,
            }],
            payloads: Vec::new(),
        };
        let accepted = crate::controller::network_git::bundle_from_manifest_for_session(
            &manifest,
            Some(&owner),
            Some(&mj_core::config::Config::default()),
        )
        .unwrap();
        assert_eq!(
            accepted.repositories[0].url.as_deref(),
            Some(FIXTURE_FETCH_URL)
        );
    }
}

/// The files one checkpoint operation writes in its worker root on the
/// target: the staged generation and the packed archive, both named by the
/// operation ID.
///
/// The operation owns them from the first command that can write one. The
/// pack step consumes the stage and a verified transfer removes the archive;
/// every other exit, a deferral included, removes both when this is dropped.
/// Without that, a prestage whose barrier deferred left a full copy of the
/// session's native state behind on every attempt.
///
/// A cancelled operation leaves them. The executor refuses new commands once
/// cancellation is requested, and on an SSH target the command it killed from
/// this side can outlive that and recreate a stage removed underneath it. The
/// daemon's startup sweep, [`super::sweep_local_checkpoint_leftovers`],
/// removes what a cancelled checkpoint left in a local worker root.
struct TargetCheckpointFiles<'a, E: CommandExecutor> {
    executor: &'a E,
    backend: &'a targets::TargetLocator,
    session_id: &'a str,
    paths: [String; 2],
    handed_off: bool,
}

impl<'a, E: CommandExecutor> TargetCheckpointFiles<'a, E> {
    fn new(
        executor: &'a E,
        backend: &'a targets::TargetLocator,
        session_id: &'a str,
        stage: &str,
        archive: &str,
    ) -> Self {
        Self {
            executor,
            backend,
            session_id,
            paths: [stage.to_owned(), archive.to_owned()],
            handed_off: false,
        }
    }

    /// Both files were consumed where the checkpoint meant them to be.
    fn handed_off(&mut self) {
        self.handed_off = true;
    }
}

impl<E: CommandExecutor> Drop for TargetCheckpointFiles<'_, E> {
    fn drop(&mut self) {
        if self.handed_off {
            return;
        }
        let session_id = self.session_id;
        if self.executor.cancellation_requested() {
            // A cancel is something the daemon or the user asked for, not a
            // failure of the checkpoint.
            tracing::info!(
                session_id,
                paths = ?self.paths,
                reason = "cancelled by a session operation (close, suspend, destroy, move or upgrade)",
                "cancelled checkpoint left its files on the target; daemon start removes them from a local worker root"
            );
            return;
        }
        let mut args = vec!["rm".to_owned(), "-rf".to_owned(), "--".to_owned()];
        args.extend(self.paths.iter().cloned());
        let command = targets::locator_command(SshTrafficClass::Control, self.backend, args)
            .purpose("remove unused target checkpoint files");
        match self.executor.execute(&command) {
            Ok(output) if output.status == 0 => {}
            Ok(output) => tracing::warn!(
                session_id,
                paths = ?self.paths,
                status = output.status,
                stderr = %String::from_utf8_lossy(&output.stderr),
                "could not remove an unused checkpoint's files from the target"
            ),
            Err(error) => tracing::warn!(
                session_id,
                paths = ?self.paths,
                error = format!("{error:#}"),
                "could not remove an unused checkpoint's files from the target"
            ),
        }
    }
}

/// Explicit child close ends the harness permanently; other checkpoints retain
/// their existing restart and checkpoint-only recovery policy.
#[derive(Clone, Copy)]
pub(in crate::controller) enum BarrierRecovery {
    Checkpoint(LatchExclusivity),
    ChildClose,
}

/// A rejected close leaves the original worker untouched. Restart errors are
/// separate: they may have already stopped it and must retain recovery intent.
pub(in crate::controller) enum BarrierRecoveryOutcome {
    Restarted,
    CloseRejected(anyhow::Error),
}

impl Controller {
    #[allow(clippy::too_many_arguments)]
    pub(in crate::controller) async fn recover_checkpoint_barrier(
        &self,
        session_id: &str,
        executor: &(impl CommandExecutor + Sync),
        relay: &mut ControllerRelayLease,
        backend: &targets::TargetLocator,
        worker_root: &str,
        reconnect: &targets::CommandSpec,
        recovery: BarrierRecovery,
        before_escalating: Option<super::super::lifecycle::BeforeClose>,
        error: anyhow::Error,
    ) -> Result<BarrierRecoveryOutcome> {
        if !checkpoint_barrier_needs_worker_restart(&error) {
            return Err(error);
        }
        if matches!(
            recovery,
            BarrierRecovery::Checkpoint(LatchExclusivity::ReleaseAfterLatch)
        ) {
            let harness = self.state.sessions[session_id].harness_kind;
            if matches!(harness, HarnessKind::Kimi | HarnessKind::Codex) {
                let safe_to_restart = relay
                    .connection_mut()
                    .sync()
                    .await
                    .is_ok_and(|snapshot| snapshot.operational.safe_to_replace(harness));
                if !safe_to_restart {
                    return Err(error.context(CheckpointDeferred::background_work()));
                }
            }
        }
        // Commit the explicit stop before replacing a live harness with a
        // checkpoint-only worker. An aborted close must never need rollback.
        if let Some(before_escalating) = before_escalating
            && let Err(error) = before_escalating.await
        {
            return Ok(BarrierRecoveryOutcome::CloseRejected(error));
        }
        tracing::warn!(
            session_id,
            "checkpoint requires a worker restart; restarting and retrying: {error:#}"
        );
        let connection = match recovery {
            BarrierRecovery::ChildClose => {
                executor.notify_notice(
                    "Stopping the unresponsive worker and saving the session without starting its harness",
                );
                self.restart_worker_for_checkpoint_only(
                    session_id,
                    executor,
                    backend,
                    worker_root,
                    reconnect,
                )
                .await?
            }
            BarrierRecovery::Checkpoint(exclusivity) => {
                match self
                    .restart_worker_for_checkpoint(
                        session_id,
                        executor,
                        backend,
                        worker_root,
                        reconnect,
                    )
                    .await
                {
                    Ok(connection) => connection,
                    Err(restart)
                        if restart_falls_back_to_checkpoint_only(exclusivity, &restart) =>
                    {
                        tracing::warn!(
                            session_id,
                            "the worker restarted for the checkpoint did not come back; checkpointing its durable state without starting the harness: {restart:#}"
                        );
                        executor.notify_notice(
                            "Saving the session without starting its harness, which did not come back",
                        );
                        self.restart_worker_for_checkpoint_only(
                            session_id,
                            executor,
                            backend,
                            worker_root,
                            reconnect,
                        )
                        .await
                        .map_err(|fallback| {
                            fallback.context(format!(
                                "the worker restart for the checkpoint failed first: {restart:#}"
                            ))
                        })?
                    }
                    Err(restart) => return Err(restart),
                }
            }
        };
        relay.replace_connection(connection);
        Ok(BarrierRecoveryOutcome::Restarted)
    }
}

#[cfg(test)]
mod cancel_log_tests {
    use super::*;

    struct CancelledExecutor;

    impl CommandExecutor for CancelledExecutor {
        fn pause_deadline(&self) -> mj_core::targets::DeadlinePause {
            mj_core::targets::DeadlinePause::none()
        }

        fn cancellation_requested_without_deadline(&self) -> bool {
            self.cancellation_requested()
        }

        fn execute_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute(command)
        }

        fn execute_with_stdin_without_deadline(
            &self,
            command: &mj_core::targets::CommandSpec,
            input: &mut (dyn std::io::Read + Send),
        ) -> anyhow::Result<mj_core::targets::CommandOutput> {
            self.execute_with_stdin(command, input)
        }

        fn cancellation_requested(&self) -> bool {
            true
        }

        fn execute(&self, _command: &CommandSpec) -> Result<CommandOutput> {
            unreachable!("a cancelled checkpoint removes nothing")
        }
    }

    /// A checkpoint the daemon cancelled is not a failure: it logs at info
    /// with the reason, never at warn (RVD-1).
    // Hard-won: 8a851833009b: expected suspend cancellation was logged as duplicate warnings
    #[test]
    fn a_cancelled_checkpoint_leaves_an_info_line_not_a_warning() {
        let log = crate::test_log::CapturedLog::default();
        let _guard = tracing::subscriber::set_default(log.clone());
        let backend = targets::TargetLocator::LocalBare {
            worker_root: "/tmp/worker".into(),
        };
        drop(TargetCheckpointFiles::new(
            &CancelledExecutor,
            &backend,
            "session-1",
            "/tmp/stage",
            "/tmp/archive",
        ));
        assert!(
            log.at_or_above(tracing::Level::WARN).is_empty(),
            "{:?}",
            log.events()
        );
        let info = log.at(tracing::Level::INFO);
        assert_eq!(info.len(), 1, "{info:?}");
        assert!(
            info[0].contains("cancelled by a session operation"),
            "{info:?}"
        );
    }
}
