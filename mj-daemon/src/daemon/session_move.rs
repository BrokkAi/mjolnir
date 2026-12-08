//! Daemon-owned move admission, supervision, and restart reconciliation.

use super::*;
use mj_core::state::{MoveOperation, MovePhase};

pub(super) struct SourceStopRecoveryState {
    operation_id: String,
    generation: u64,
    failures: u32,
    in_flight: bool,
}

/// If the caller disappears while admission is pending, leave a timer owning
/// the durable intent rather than leaving an in-flight marker behind.
struct SourceStopAdmissionGuard {
    state: Arc<RuntimeState>,
    session_id: String,
    operation_id: String,
    armed: bool,
}

impl Drop for SourceStopAdmissionGuard {
    fn drop(&mut self) {
        if !self.armed {
            return;
        }
        let retry = {
            let mut entries = self
                .state
                .source_stop_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            if let Some(entry) = entries
                .get_mut(&self.session_id)
                .filter(|entry| entry.operation_id == self.operation_id && entry.in_flight)
            {
                entry.in_flight = false;
                entry.failures = entry.failures.saturating_add(1);
                true
            } else {
                false
            }
        };
        if retry {
            self.state
                .arm_source_stop_recovery(&self.session_id, &self.operation_id, false);
        }
    }
}

fn unsettled_source_stop(id: &str, operation_id: &str) -> Result<Option<MoveOperation>> {
    Ok(current_unsettled_source_stop(id)?
        .filter(|operation| operation.operation_id == operation_id))
}

fn current_unsettled_source_stop(id: &str) -> Result<Option<MoveOperation>> {
    let Some(operation) = mj_controller::database::load_move_operation(id)? else {
        return Ok(None);
    };
    let Some(session) = mj_controller::database::read_durable_session_record(id)? else {
        return Ok(None);
    };
    if mj_controller::database::move_has_close_request(id, &operation.operation_id)?
        || !mj_core::state::source_cut_machine::move_awaits_source_stop_reconciliation(
            operation.in_place,
            operation.phase,
            operation.queue_admission_started,
            session.state,
            operation.recovery_session.is_some(),
            operation.checkpoint_retained(),
            mj_controller::database::load_suspend_generation(id)?.is_some(),
        )
    {
        return Ok(None);
    }
    Ok(Some(operation))
}

/// What a daemon-side lifecycle cancel did.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(crate) enum CancelLifecycleOutcome {
    /// A running lifecycle was asked to cancel.
    CancelledActive,
    /// No lifecycle ran; a dormant fenced in-place Move now recovers.
    StartedDormantCancel,
    /// A dormant `DispatchReleased` Move is completing rather than cancelling.
    CompletingDispatchReleased,
    /// There was nothing this daemon could cancel or recover.
    NotRunning,
}

/// One fenced in-place Move's automatic recovery attempts in this daemon.
#[derive(Clone, Debug)]
pub(super) struct FencedMoveRecoveryState {
    operation_id: String,
    phase: MovePhase,
    cancellation_requested: bool,
    /// The fresh connection that last consumed an automatic attempt.
    last_admitted_generation: Option<u64>,
    /// The connection whose automatic attempt is running right now.
    in_flight_generation: Option<u64>,
    /// The newest fresh connection that arrived during the backoff.
    pending_generation: Option<u64>,
    /// Whether a timer is waiting to retry `pending_generation` at the
    /// deadline. Only one timer is armed per entry.
    wakeup_armed: bool,
    consecutive_failures: u32,
    next_allowed_at: Option<tokio::time::Instant>,
}

impl FencedMoveRecoveryState {
    fn new(operation: &MoveOperation) -> Self {
        Self {
            operation_id: operation.operation_id.clone(),
            phase: operation.phase,
            cancellation_requested: operation.cancellation_requested,
            last_admitted_generation: None,
            in_flight_generation: None,
            pending_generation: None,
            wakeup_armed: false,
            consecutive_failures: 0,
            next_allowed_at: None,
        }
    }
}

/// Clears the in-flight marker on every exit path, including a refused
/// admission, so a refusal never burns the connection's automatic attempt.
struct FencedMoveRecoveryInFlight {
    state: Arc<RuntimeState>,
    session_id: String,
    operation_id: String,
    generation: u64,
}

impl Drop for FencedMoveRecoveryInFlight {
    fn drop(&mut self) {
        let mut entries = self
            .state
            .fenced_move_recovery
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        if let Some(entry) = entries
            .get_mut(&self.session_id)
            .filter(|entry| entry.operation_id == self.operation_id)
            && entry.in_flight_generation == Some(self.generation)
        {
            entry.in_flight_generation = None;
        }
    }
}

pub(super) struct MoveRecoveryOwners {
    pub(super) moves: BTreeSet<String>,
    pub(super) closes: BTreeSet<String>,
}

pub(super) fn public_quota_failure(error: &anyhow::Error, reference: &str) -> String {
    // General configuration refusals can contain parser source lines. Only
    // the Move safety check's explicit code certifies journal-safe text.
    Refusal::of(error)
        .filter(|refusal| {
            refusal.code()
                == Some(mj_controller::controller::move_session::QUOTA_MOVE_SAFETY_REFUSAL)
        })
        .map(|refusal| refusal.message().to_owned())
        .unwrap_or_else(|| format!("details are in the daemon log under reference {reference}"))
}

fn validate_prepared_move_environment(prepared: bool, durable: bool) -> Result<()> {
    ensure!(
        prepared == durable,
        "the Move's environment decision changed after preparation; prepare and confirm the Move again"
    );
    Ok(())
}

impl RuntimeState {
    async fn reserve_container_capacity_for_move(
        self: &Arc<Self>,
        request: &MoveSessionRequest,
    ) -> Result<Option<capacity::ContainerCapacityLease>> {
        let selection = &request.preparation.selection;
        let (target_id, allocation, source, in_place) = {
            let owner = self.owner();
            let controller = owner.controller();
            let source = controller
                .state
                .sessions
                .get(&selection.session_id)
                .with_context(|| format!("unknown session {:?}", selection.session_id))?;
            let target_id = selection
                .target_template_id
                .as_deref()
                .unwrap_or(&source.target_template_id)
                .to_owned();
            let previous = owner
                .committed()
                .and_then(|committed| committed.moves.get(&source.id));
            let in_place = mj_controller::controller::move_session::move_in_place_for_record(
                source,
                selection,
                &controller.config.targets,
                previous,
            )
            .map_err(|error| anyhow::Error::new(Refusal::precondition(error.to_string())))?;
            let allocation = if selection.clear_resource_allocation {
                None
            } else {
                selection
                    .resource_allocation
                    .clone()
                    .or_else(|| source.resource_allocation.clone())
            };
            let source_commitment = if mj_core::state::session_owns_container(source) {
                self.capacity_feed()
                    .and_then(|feed| feed.target_for(&source.target_template_id))
                    .filter(|target| {
                        target.kind == mj_controller::targets::DeploymentCapacityKind::Host
                    })
                    .map(|target| capacity::ContainerCapacityCommitment {
                        target_ids: target.target_ids,
                        allocation: mj_core::state::counted_container_allocation(source).cloned(),
                    })
            } else {
                None
            };
            (target_id, allocation, source_commitment, in_place)
        };
        validate_prepared_move_environment(request.preparation.in_place, in_place)
            .map_err(|error| anyhow::Error::new(Refusal::precondition(error.to_string())))?;
        // An in-place Move replaces only the harness in the existing
        // environment, so it creates no additional container commitment.
        if in_place {
            return Ok(None);
        }
        self.admit_container_launch(
            &target_id,
            allocation,
            Some(&selection.session_id),
            BTreeSet::from([selection.session_id.clone()]),
            source,
        )
        .await
        .map(capacity::ContainerAdmission::into_lease)
    }

    pub async fn prepare_move_session(
        self: &Arc<Self>,
        selection: MoveSelection,
    ) -> Result<MovePreparation> {
        self.prepare_move_session_for(selection, None).await
    }

    async fn prepare_move_session_for(
        self: &Arc<Self>,
        selection: MoveSelection,
        quota: Option<&mj_core::continuation::QuotaRecovery>,
    ) -> Result<MovePreparation> {
        let (source_harness, source_active, source_has_request_queue, source_remote_recovery) = {
            let controller_owner = self.owner();
            let controller = controller_owner.controller();
            let source = controller
                .state
                .sessions
                .get(&selection.session_id)
                .context("Move session is missing")?;
            (
                source.harness_kind,
                matches!(
                    source.state,
                    SessionState::Running | SessionState::Disconnected
                ),
                controller.source_has_request_queue(&source.id),
                (source.state == SessionState::Error
                    || matches!(
                        source.state,
                        SessionState::Running | SessionState::Disconnected
                    ))
                    && mj_controller::controller::environment::recorded_placement_is_remote(
                        source.target.as_deref(),
                    ),
            )
        };
        let loss = if source_remote_recovery {
            let session_id = selection.session_id.clone();
            let source =
                blocking(move || mj_controller::database::read_durable_session_record(&session_id))
                    .await?
                    .context("Move session is missing")?;
            self.inspect_disconnected_target(&source, None).await?
        } else {
            None
        };
        if let Some(loss) = loss {
            return blocking(move || {
                let controller = Controller::load()?;
                let source = controller
                    .state
                    .sessions
                    .get(&selection.session_id)
                    .context("Move session is missing")?;
                ensure!(
                    loss.still_matches(source, &controller.config),
                    "source placement changed; prepare Move again"
                );
                let notice = mj_controller::controller::resume::move_recovery_source(
                    &controller,
                    &selection.session_id,
                )?
                .notice;
                Ok(MovePreparation {
                    container_upgrade: None,
                    destination_checks: Default::default(),
                    route_preview: None,
                    suspend_preflight: None,
                    skip_keep_sizes: Vec::new(),
                    source_unavailable: true,
                    source_recovery: Some(notice),
                    in_place: false,
                    stops_subagents: false,
                    conversion: None,
                    source_profile_id: source.last_profile.clone(),
                    source_target_template_id: source.target_template_id.clone(),
                    selection,
                    sized_by_destination_default: false,
                    cross_harness: false,
                    active: false,
                    queued_commands: Vec::new(),
                    locked_queue: None,
                    fingerprint: String::new(),
                    operation_id: String::new(),
                })
            })
            .await;
        }
        let snapshot = if source_active {
            mj_controller::controller::move_session::refresh_move_source(
                &self.session_manager,
                &selection.session_id,
            )
            .await?
        } else {
            None
        };
        let catalog = self
            .profile_catalog
            .get()
            .expect("catalog installed before serving")
            .clone();
        let mut preparation = blocking(move || {
            let controller = Controller::load()?;
            mj_core::runtime::block_on(controller.prepare_move_session_controlled(
                &catalog,
                selection,
                &ProcessExecutor,
            ))
        })
        .await??;
        if preparation.container_upgrade.is_some() {
            return Ok(preparation);
        }
        preparation.source_unavailable = source_active
            && snapshot
                .as_ref()
                .is_none_or(|snapshot| !snapshot.operational.native_session_is_ready());
        preparation.active |= preparation.source_unavailable;
        if let Some(snapshot) = snapshot {
            // Old workers cannot freeze the child set, so their stop hook
            // requires a warning even when no child is recorded yet.
            preparation.stops_subagents |= source_has_request_queue
                && snapshot
                    .operational
                    .relay_protocol_version
                    .is_some_and(|version| {
                        !mj_controller::controller::move_session::worker_drains_subagent_requests(
                            version,
                        )
                    });
            let mut operational = snapshot.operational;
            operational.queued_prompts.clear();
            operational.checkpoint_barrier = None;
            let purpose = if quota.is_some() && preparation.in_place && !preparation.cross_harness {
                mj_core::activity::MovePurpose::QuotaRetry
            } else {
                mj_core::activity::MovePurpose::Manual
            };
            preparation.active |= !operational.safe_to_move(source_harness, purpose);
            if let Some(quota) = quota
                && purpose == mj_core::activity::MovePurpose::QuotaRetry
            {
                ensure!(
                    preparation.source_profile_id == quota.profile_id
                        && operational.continuation.user_command_id.as_ref()
                            == Some(&quota.user_command_id)
                        && operational.continuation.completed_command_id.as_ref()
                            == Some(&quota.completed_command_id),
                    "quota Move source frontier changed during preparation"
                );
                preparation.fingerprint =
                    mj_controller::controller::move_session::quota_move_fingerprint(
                        &preparation.selection.session_id,
                        &preparation.fingerprint,
                        &operational,
                    )?;
            }
        }
        Ok(preparation)
    }

    pub(crate) async fn prepare_quota_move(
        self: &Arc<Self>,
        session_id: &str,
        profile_id: &str,
        quota: &mj_core::continuation::QuotaRecovery,
    ) -> Result<MoveSessionRequest> {
        let preparation = self
            .prepare_move_session_for(
                MoveSelection {
                    oracle: None,
                    oracle_choice: None,
                    session_id: session_id.to_owned(),
                    profile_id: Some(profile_id.to_owned()),
                    target_template_id: None,
                    consent: Default::default(),
                    skip_keep_paths: Vec::new(),
                    clear_resource_allocation: false,
                    additional_mounts: None,
                    resource_allocation: None,
                    subagents: None,
                },
                Some(quota),
            )
            .await?;
        let blockers: Vec<_> = [
            (!preparation.in_place, "the environment would change"),
            (
                preparation.cross_harness,
                "the native conversation cannot be kept",
            ),
            (
                preparation.active,
                "the session has active work or its worker is unavailable",
            ),
            (
                preparation.stops_subagents,
                "the Move cannot guarantee that sub-agents stay running",
            ),
            (
                preparation.conversion.is_some(),
                "the workspace requires conversion",
            ),
        ]
        .into_iter()
        .filter_map(|(blocked, reason)| blocked.then_some(reason))
        .collect();
        if !blockers.is_empty() {
            return Err(Refusal::precondition(format!(
                "Cannot switch profiles automatically: {}",
                blockers.join("; ")
            ))
            .with_code(mj_controller::controller::move_session::QUOTA_MOVE_SAFETY_REFUSAL)
            .into());
        }
        Ok(MoveSessionRequest {
            preparation,
            queue: Some(mj_core::state::ResumeQueueDisposition::Start),
            acknowledge_interruption: false,
        })
    }

    pub(crate) async fn start_quota_move(
        self: &Arc<Self>,
        request: MoveSessionRequest,
        reason: String,
        continuation: mj_core::state::QuotaMoveContinuation,
        admission: mj_controller::upgrade::Work,
    ) -> Result<MoveOutcome> {
        let started = self
            .admit_move_session(request, None, Some((reason, continuation)))
            .await?;
        drop(admission);
        let channel = started.result.clone();
        let result = Self::wait_lifecycle_result(started.result).await;
        self.remove_completed_lifecycle(&channel);
        match result? {
            DaemonLifecycleResult::Move(outcome) => Ok(outcome),
            DaemonLifecycleResult::Done => bail!("quota Move was cancelled before it started"),
            _ => bail!("quota Move returned an unrelated lifecycle result"),
        }
    }

    /// Reserve lifecycle ownership before a web request is acknowledged.
    pub(crate) async fn start_move_session(
        self: &Arc<Self>,
        request: MoveSessionRequest,
        control: LifecycleControl,
    ) -> Result<StartedLifecycle> {
        self.admit_move_session(request, Some(control), None).await
    }

    async fn admit_move_session(
        self: &Arc<Self>,
        request: MoveSessionRequest,
        control: Option<LifecycleControl>,
        quota_move: Option<(String, mj_core::state::QuotaMoveContinuation)>,
    ) -> Result<StartedLifecycle> {
        let selection = request.preparation.selection.clone();
        let operation_id = request.preparation.operation_id.clone();
        let in_place = request.preparation.in_place;
        // Preparation resolves inherited settings. Compare those settings,
        // never just the verb or a freshly generated preparation identifier.
        let key = serde_json::to_string(&(
            &selection,
            request.queue,
            request.acknowledge_interruption,
            &quota_move,
        ))?;
        let session_id = selection.session_id.clone();
        let (accepted, acceptance) = tokio::sync::watch::channel(None);
        let result = self
            .admit_prepared_lifecycle(
                session_id.clone(),
                LifecycleKind::Move,
                super::lifecycle::LifecycleStart {
                    origin: if quota_move.is_some() {
                        super::lifecycle::LifecycleOrigin::Automatic
                    } else {
                        super::lifecycle::LifecycleOrigin::Person
                    },
                    resume_workspace_id: None,
                    request_key: Some(key),
                    control,
                    phase: LifecyclePhase::Executing,
                    move_operation_id: Some(operation_id.clone()),
                    deferrable_admission: None,
                    holds_through_drain: false,
                },
                Some(acceptance),
                move |state, session_id, control, session_admission| async move {
                    let result = async {
                        let source_id = session_id.clone();
                        let source = blocking(move || {
                            mj_controller::database::read_durable_session_record(&source_id)
                        })
                        .await?
                        .context("Move session is missing")?;
                        let loss = if quota_move.is_none()
                            && matches!(
                                source.state,
                                SessionState::Running
                                    | SessionState::Disconnected
                                    | SessionState::Error
                            )
                            && mj_controller::controller::environment::recorded_placement_is_remote(
                                source.target.as_deref(),
                            ) {
                            state
                                .inspect_disconnected_target(&source, Some(&control))
                                .await?
                        } else {
                            None
                        };
                        if loss.is_some() {
                            let selection = request.preparation.selection.clone();
                            let hint = state
                                .prepare_move_session(selection)
                                .await?
                                .recovery_hint()
                                .context("source placement changed; prepare Move again")?;
                            anyhow::bail!("{hint}");
                        }
                        let _capacity_lease =
                            state.reserve_container_capacity_for_move(&request).await?;
                        let catalog = state
                            .profile_catalog
                            .get()
                            .expect("catalog installed before serving")
                            .clone();
                        let outcome = state
                            .clone()
                            .run_move_controller_work(
                                session_id.clone(),
                                control,
                                |mut controller, executor, manager| async move {
                                    controller
                                        .move_session_managed_controlled_with_admission(
                                            &session_admission,
                                            &catalog,
                                            request,
                                            quota_move,
                                            &executor,
                                            &manager,
                                            move || {
                                                accepted.send_replace(Some(Ok(())));
                                            },
                                        )
                                        .await
                                },
                            )
                            .await?;
                        Ok(outcome)
                    }
                    .await;
                    if result.is_err() {
                        state
                            .tell_live_parent_about_stopped_subagents(&session_id)
                            .await;
                    }
                    if let Ok(outcome) = &result
                        && outcome.outcome == "interrupted"
                        && !in_place
                    {
                        state.arm_source_stop_recovery(&session_id, &outcome.operation_id, true);
                    }
                    result.map(DaemonLifecycleResult::Move)
                },
            )
            .await?;
        self.set_lifecycle_resume_destination(
            &session_id,
            selection.profile_id.clone().unwrap_or_default(),
            selection.target_template_id.clone().unwrap_or_default(),
        );
        Ok(result)
    }

    pub async fn move_session(
        self: &Arc<Self>,
        request: MoveSessionRequest,
    ) -> Result<MoveOutcome> {
        let selection = request.preparation.selection.clone();
        let operation_id = request.preparation.operation_id.clone();
        let session_id = selection.session_id.clone();
        let mut result = self.admit_move_session(request, None, None).await?;
        let channel = result.result.clone();
        // Resource/preparation refusals still precede acceptance on the
        // legacy wait-for-outcome surface, just as on the receipt API.
        if let Err(error) = result.confirm_acceptance().await {
            self.remove_completed_lifecycle(&channel);
            return Err(error);
        }
        let result = Self::wait_lifecycle_result(result.result).await;
        self.remove_completed_lifecycle(&channel);
        match result {
            Ok(DaemonLifecycleResult::Move(outcome)) => Ok(outcome),
            Ok(_) => bail!("move returned an unrelated lifecycle result"),
            Err(error) => Ok(MoveOutcome {
                operation_id, session_id, profile_id: selection.profile_id.unwrap_or_default(),
                target_template_id: selection.target_template_id.unwrap_or_default(), outcome: "failed".into(),
                error: Some(format!("{error:#}")), public_error: None,
                recovery: Some("Inspect session status and prepare Move again; any verified checkpoint is retained.".into()),
            }),
        }
    }

    pub(super) async fn recover_moves(
        self: &Arc<Self>,
        operations: Vec<MoveOperation>,
        close_operations: &BTreeSet<String>,
        retired_sessions: &BTreeSet<String>,
    ) -> Result<MoveRecoveryOwners> {
        let mut owned = BTreeSet::new();
        let mut closes = BTreeSet::new();
        // At daemon startup (before live Move admission opens), no direct
        // transfer from a previous daemon process is still running, including
        // for any Move that crashed mid-Transferring. Passing an empty active
        // set prunes every dead pre-crash user immediately so live-safe
        // background reconciliation revokes their EC2 ingress rules while
        // preserving any new Moves admitted after startup.
        mj_controller::controller::move_session::recovery::spawn_ec2_grant_reconcile_background(
            BTreeSet::new(),
        );
        // Schedule non-admitted background revocation for any ephemeral Move
        // credentials left on non-active moves without blocking startup on SSH.
        if operations
            .iter()
            .any(|op| !op.is_active() && !op.granted_keys.is_empty())
        {
            mj_controller::controller::move_session::recovery::spawn_move_key_cleanup_background();
        }
        // Recover any pre-149 LegacyMoveOperation rows across an upgrade:
        // - Fully resolved legacy moves are deleted immediately (local SQLite).
        // - Retryable inactive (Failed/Cancelled) moves retaining a handoff,
        //   checkpoint, or prepared destination are converted to current
        //   MoveOperation rows locally so retryability and archive retention survive.
        // - Active or unfinished-queue moves are admitted as supervised
        //   background lifecycle tasks (holds_through_drain: false) so remote
        //   cleanup, worker probes, and relay connections never block startup.
        if let Ok(legacy_ops) = mj_controller::database::load_legacy_move_operations() {
            for (session_id, legacy_op) in legacy_ops {
                if retired_sessions.contains(&session_id) {
                    continue;
                }
                if legacy_op.is_resolved() {
                    let _ = mj_controller::database::delete_move_operation(&session_id);
                    continue;
                }
                if !legacy_op.needs_recovery() {
                    let converted = legacy_op.into_retryable_move_operation(&session_id);
                    if let Err(error) = mj_controller::database::save_move_operation(&converted) {
                        tracing::warn!(
                            session_id = %session_id,
                            operation_id = %legacy_op.operation_id,
                            error = %error,
                            "could not migrate retryable legacy Move row; preserving legacy row"
                        );
                    }
                    continue;
                }
                let op_id = legacy_op.operation_id.clone();
                let key = format!("legacy-recovery:{op_id}");
                let id_for_task = session_id.clone();
                let op_for_task = legacy_op.clone();
                let result = self
                    .admit_lifecycle(
                        session_id.clone(),
                        LifecycleKind::Move,
                        super::lifecycle::LifecycleStart {
                            origin: super::lifecycle::LifecycleOrigin::Automatic,
                            resume_workspace_id: None,
                            request_key: Some(key),
                            control: None,
                            phase: LifecyclePhase::Executing,
                            move_operation_id: Some(op_id.clone()),
                            deferrable_admission: None,
                            holds_through_drain: false,
                        },
                        move |state, session_id, control, _session_admission| async move {
                            let notice_state = state.clone();
                            let outcome = state
                                .run_move_controller_work(
                                    session_id.clone(),
                                    control,
                                    |mut controller, executor, _manager| async move {
                                        let notice = controller
                                            .recover_legacy_move_operation(
                                                &id_for_task,
                                                &op_for_task,
                                                &executor,
                                            )
                                            .await?;
                                        let _ = mj_controller::database::delete_move_operation(
                                            &id_for_task,
                                        );
                                        Ok(mj_core::state::MoveOutcome {
                                            operation_id: op_for_task.operation_id,
                                            session_id: id_for_task,
                                            profile_id: op_for_task.source_profile_id,
                                            target_template_id: op_for_task
                                                .source_target_template_id,
                                            outcome: "completed".into(),
                                            error: None,
                                            public_error: None,
                                            recovery: Some(notice),
                                        })
                                    },
                                )
                                .await?;
                            if let Some(notice) = outcome.recovery.clone() {
                                notice_state.push_notice(&session_id, notice);
                            }
                            Ok(DaemonLifecycleResult::Move(outcome))
                        },
                    )
                    .await?;
                owned.insert(session_id.clone());
                let state = self.clone();
                mj_core::runtime::spawn(async move {
                    let channel = result.clone();
                    if let Err(error) = Self::wait_lifecycle_result(result).await {
                        state.push_notice(
                            &session_id,
                            format!("Legacy Move {op_id} recovery failed: {error:#}"),
                        );
                    }
                    state.remove_completed_lifecycle(&channel);
                });
            }
        }
        for operation in &operations {
            mj_controller::controller::move_session::restore_move_queue_hold(operation);
        }
        for operation in operations {
            // Historical records cannot own a later lifecycle or revive an
            // intent preserved by an older daemon after terminal publication.
            if operation.is_resolved() {
                continue;
            }
            let state = self
                .owner()
                .controller()
                .state
                .sessions
                .get(&operation.selection.session_id)
                .map(|session| session.state);
            let owner = mj_controller::database::move_recovery_owner(
                state,
                close_operations.contains(&operation.operation_id),
            );
            // Cancellation alone grants no teardown authority.
            if owner == Some(mj_controller::database::MoveRecoveryOwner::Close) {
                closes.insert(operation.selection.session_id.clone());
                continue;
            }
            // Inactive fenced rows (`Failed`/`Cancelled` with a store fence)
            // are still the Move controller's to settle; a retry cannot create
            // a fresh operation while the worker's hold names this one.
            if !operation.is_active() && !operation.awaits_worker_reload() && owner.is_none() {
                continue;
            }
            let id = operation.selection.session_id.clone();
            let in_place = operation.in_place;
            let key = format!("recovery:{}", operation.operation_id);
            let phase = if operation.recovery_session.is_some() {
                LifecyclePhase::MovingDestination
            } else {
                LifecyclePhase::Executing
            };
            let result = self
                .admit_lifecycle(
                    id.clone(),
                    LifecycleKind::Move,
                    super::lifecycle::LifecycleStart {
                        origin: super::lifecycle::LifecycleOrigin::Automatic,
                        resume_workspace_id: None,
                        request_key: Some(key),
                        control: None,
                        phase,
                        move_operation_id: Some(operation.operation_id.clone()),
                        deferrable_admission: None,
                        holds_through_drain: false,
                    },
                    move |state, session_id, control, session_admission| async move {
                        state
                            .run_move_controller_work(
                                session_id,
                                control,
                                |mut controller, executor, manager| async move {
                                    controller
                                        .recover_move_managed_controlled(
                                            &session_admission,
                                            operation,
                                            &executor,
                                            &manager,
                                        )
                                        .await
                                },
                            )
                            .await
                            .map(DaemonLifecycleResult::Move)
                    },
                )
                .await?;
            owned.insert(id.clone());
            let state = self.clone();
            mj_core::runtime::spawn(async move {
                let channel = result.clone();
                match Self::wait_lifecycle_result(result).await {
                    Ok(DaemonLifecycleResult::Move(outcome))
                        if outcome.outcome == "interrupted" && !in_place =>
                    {
                        state.arm_source_stop_recovery(&id, &outcome.operation_id, true);
                    }
                    Ok(DaemonLifecycleResult::Move(outcome))
                        if !matches!(outcome.outcome.as_str(), "completed" | "interrupted") =>
                    {
                        state.push_notice(
                            &id,
                            outcome
                                .error
                                .unwrap_or_else(|| "Move recovery needs attention".into()),
                        );
                    }
                    Err(error) => {
                        state.push_notice(&id, format!("Move recovery failed: {error:#}"))
                    }
                    _ => {}
                }
                state.remove_completed_lifecycle(&channel);
            });
        }
        Ok(MoveRecoveryOwners {
            moves: owned,
            closes,
        })
    }

    /// A settled or replaced row needs no stale recovery work.
    fn unchanged_move_outcome(session_id: &str, operation_id: &str) -> MoveOutcome {
        MoveOutcome {
            operation_id: operation_id.to_owned(),
            session_id: session_id.to_owned(),
            profile_id: String::new(),
            target_template_id: String::new(),
            outcome: "unchanged".into(),
            error: None,
            public_error: None,
            recovery: None,
        }
    }

    /// Whether a row still names a worker-side in-place hold that only the
    /// Move controller can settle.
    fn fenced_in_place_move_needs_recovery(operation: &MoveOperation) -> bool {
        operation.awaits_worker_reload()
            || (operation.in_place && operation.phase == MovePhase::DispatchReleased)
    }

    fn arm_source_stop_recovery(
        self: &Arc<Self>,
        session_id: &str,
        operation_id: &str,
        replace: bool,
    ) {
        let (generation, delay) = {
            let mut entries = self
                .source_stop_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            if !replace && !entries.contains_key(session_id) {
                return;
            }
            let entry =
                entries
                    .entry(session_id.to_owned())
                    .or_insert_with(|| SourceStopRecoveryState {
                        operation_id: operation_id.to_owned(),
                        generation: 0,
                        failures: 0,
                        in_flight: false,
                    });
            if entry.operation_id != operation_id {
                if !replace {
                    return;
                }
                *entry = SourceStopRecoveryState {
                    operation_id: operation_id.to_owned(),
                    generation: 0,
                    failures: 0,
                    in_flight: false,
                };
            }
            if entry.in_flight {
                return;
            }
            entry.generation += 1;
            (
                entry.generation,
                mj_controller::session_manager::reconnect_delay(entry.failures),
            )
        };
        let state = self.clone();
        let id = session_id.to_owned();
        let operation = operation_id.to_owned();
        mj_core::runtime::spawn(async move {
            tokio::time::sleep(delay).await;
            if !mj_controller::upgrade::gate().wait_after_draining().await {
                return;
            }
            let current = state
                .source_stop_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
                .get(&id)
                .is_some_and(|entry| {
                    entry.operation_id == operation
                        && entry.generation == generation
                        && !entry.in_flight
                });
            if current && let Err(error) = state.recover_source_stop(&id, &operation, false).await {
                tracing::debug!(session_id=%id, %error, "Move source stop recovery was not admitted");
                if let Some(entry) = state
                    .source_stop_recovery
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner)
                    .get_mut(&id)
                    .filter(|entry| entry.operation_id == operation)
                {
                    entry.failures = entry.failures.saturating_add(1);
                }
                state.arm_source_stop_recovery(&id, &operation, false);
            }
        });
    }

    async fn recover_source_stop(
        self: &Arc<Self>,
        session_id: &str,
        operation_id: &str,
        force: bool,
    ) -> Result<bool> {
        let id = session_id.to_owned();
        let current = blocking(move || current_unsettled_source_stop(&id)).await?;
        if let Some(newer) = &current
            && newer.operation_id != operation_id
        {
            if force {
                bail!("Move {operation_id} is no longer current for session {session_id}");
            }
            let owns_entry = {
                let mut entries = self
                    .source_stop_recovery
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner);
                if entries
                    .get(session_id)
                    .is_some_and(|entry| entry.operation_id == operation_id)
                {
                    entries.remove(session_id);
                    true
                } else {
                    false
                }
            };
            if owns_entry {
                self.arm_source_stop_recovery(session_id, &newer.operation_id, true);
            }
            return Ok(false);
        }
        if current.is_none() {
            let mut entries = self
                .source_stop_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            if entries
                .get(session_id)
                .is_some_and(|e| e.operation_id == operation_id)
            {
                entries.remove(session_id);
            }
            return Ok(false);
        }
        {
            let mut entries = self
                .source_stop_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            let entry =
                entries
                    .entry(session_id.to_owned())
                    .or_insert_with(|| SourceStopRecoveryState {
                        operation_id: operation_id.to_owned(),
                        generation: 0,
                        failures: 0,
                        in_flight: false,
                    });
            if entry.operation_id != operation_id {
                if !force {
                    return Ok(false);
                }
                *entry = SourceStopRecoveryState {
                    operation_id: operation_id.to_owned(),
                    generation: 0,
                    failures: 0,
                    in_flight: false,
                };
            }
            if entry.in_flight {
                return Ok(force);
            }
            entry.in_flight = true;
            entry.generation += 1;
        }
        let mut admission_guard = SourceStopAdmissionGuard {
            state: self.clone(),
            session_id: session_id.to_owned(),
            operation_id: operation_id.to_owned(),
            armed: true,
        };
        let expected = operation_id.to_owned();
        let admitted = self
            .admit_lifecycle(
                session_id.to_owned(),
                LifecycleKind::Move,
                super::lifecycle::LifecycleStart {
                    origin: super::lifecycle::LifecycleOrigin::Automatic,
                    resume_workspace_id: None,
                    request_key: None,
                    control: None,
                    phase: LifecyclePhase::Executing,
                    move_operation_id: Some(expected.clone()),
                    deferrable_admission: Some("Move source stop recovery"),
                    holds_through_drain: false,
                },
                move |state, session_id, control, admission| async move {
                    let id = session_id.clone();
                    state
                        .run_move_controller_work(
                            session_id,
                            control,
                            move |mut controller, executor, manager| async move {
                                let Some(current) = unsettled_source_stop(&id, &expected)? else {
                                    return Ok(RuntimeState::unchanged_move_outcome(
                                        &id, &expected,
                                    ));
                                };
                                controller
                                    .recover_move_managed_controlled(
                                        &admission, current, &executor, &manager,
                                    )
                                    .await
                            },
                        )
                        .await
                        .map(DaemonLifecycleResult::Move)
                },
            )
            .await;
        admission_guard.armed = false;
        let watch = match admitted {
            Ok(watch) => watch,
            Err(error) => {
                if let Some(entry) = self
                    .source_stop_recovery
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner)
                    .get_mut(session_id)
                    .filter(|e| e.operation_id == operation_id)
                {
                    entry.in_flight = false;
                    entry.failures = entry.failures.saturating_add(1);
                }
                self.arm_source_stop_recovery(session_id, operation_id, false);
                if force {
                    return Err(error.context("Move source stop recovery was not admitted"));
                }
                return Ok(false);
            }
        };
        let state = self.clone();
        let id = session_id.to_owned();
        let op = operation_id.to_owned();
        mj_core::runtime::spawn(async move {
            let channel = watch.clone();
            let outcome = Self::wait_lifecycle_result(watch).await;
            state.remove_completed_lifecycle(&channel);
            if let Ok(DaemonLifecycleResult::Move(outcome)) = &outcome
                && !matches!(
                    outcome.outcome.as_str(),
                    "completed" | "cancelled" | "interrupted" | "unchanged"
                )
            {
                state.push_notice(
                    &id,
                    outcome
                        .error
                        .clone()
                        .unwrap_or_else(|| "Move recovery needs attention".into()),
                );
            }
            let query_id = id.clone();
            let query_op = op.clone();
            let pending = blocking(move || unsettled_source_stop(&query_id, &query_op)).await;
            let retry = match pending {
                Ok(Some(_)) => true,
                Ok(None) => false,
                Err(error) => {
                    tracing::warn!(session_id=%id, %error, "could not inspect Move recovery");
                    true
                }
            };
            {
                let mut entries = state
                    .source_stop_recovery
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner);
                if let Some(entry) = entries.get_mut(&id).filter(|e| e.operation_id == op) {
                    if retry {
                        entry.in_flight = false;
                        entry.failures = entry.failures.saturating_add(1);
                    } else {
                        entries.remove(&id);
                    }
                } else {
                    return;
                }
            }
            if retry {
                state.arm_source_stop_recovery(&id, &op, false);
            }
        });
        Ok(true)
    }

    fn clear_fenced_move_recovery(&self, session_id: &str) {
        self.clear_fenced_move_recovery_for(session_id, None);
    }

    /// Clear recovery state only while it still belongs to `operation_id`, so
    /// a stale caller never discards a newer Move's attempt or backoff.
    fn clear_fenced_move_recovery_for(&self, session_id: &str, operation_id: Option<&str>) {
        let mut entries = self
            .fenced_move_recovery
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        if operation_id.is_none_or(|operation_id| {
            entries
                .get(session_id)
                .is_some_and(|entry| entry.operation_id == operation_id)
        }) {
            entries.remove(session_id);
        }
    }

    /// Record a finished automatic recovery attempt for `operation_id`.
    ///
    /// A completion can arrive after a newer Move replaced the session's row
    /// and installed its own attempt state. Only the Move the attempt started
    /// for owns that state, so a stale completion leaves the newer Move's
    /// entry, attempt count, and backoff untouched.
    fn finish_fenced_move_recovery(
        &self,
        session_id: &str,
        operation_id: &str,
        completed: bool,
        still_fenced: bool,
    ) {
        let mut entries = self
            .fenced_move_recovery
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        if !entries
            .get(session_id)
            .is_some_and(|entry| entry.operation_id == operation_id)
        {
            return;
        }
        if completed || !still_fenced {
            entries.remove(session_id);
            return;
        }
        if let Some(entry) = entries.get_mut(session_id) {
            entry.consecutive_failures = entry.consecutive_failures.saturating_add(1);
            entry.next_allowed_at = Some(
                tokio::time::Instant::now()
                    + mj_controller::session_manager::reconnect_delay(entry.consecutive_failures),
            );
        }
    }

    /// Whether a fresh connection still needs this daemon to spawn recovery.
    ///
    /// The update feed calls this synchronously before spawning work, so a
    /// connection that already consumed its attempt, has an attempt in flight,
    /// or is waiting out the backoff never schedules a task or touches SQLite.
    /// It records nothing; only an admitted lifecycle does.
    pub(super) fn has_fenced_in_place_move(
        &self,
        session_id: &str,
        connection_generation: u64,
    ) -> bool {
        let (operation_id, phase, cancellation_requested) = {
            let owner = self.owner();
            let Some(operation) = owner
                .committed()
                .and_then(|committed| committed.moves.get(session_id))
            else {
                return false;
            };
            if !Self::fenced_in_place_move_needs_recovery(operation) {
                return false;
            }
            // A running lifecycle already owns this fence.
            if owner
                .lifecycle
                .get(session_id)
                .is_some_and(|active| active.is_running())
            {
                return false;
            }
            (
                operation.operation_id.clone(),
                operation.phase,
                operation.cancellation_requested,
            )
        };
        let entries = self
            .fenced_move_recovery
            .lock()
            .unwrap_or_else(PoisonError::into_inner);
        let Some(entry) = entries.get(session_id) else {
            return true;
        };
        if entry.operation_id != operation_id
            || entry.phase != phase
            || entry.cancellation_requested != cancellation_requested
        {
            // `maybe_recover` resets the entry for this state and retries.
            return true;
        }
        if entry.last_admitted_generation == Some(connection_generation)
            || entry.in_flight_generation == Some(connection_generation)
        {
            return false;
        }
        // A backoff deadline or a reopened admission gate already owns this
        // connection's retry. Its wakeup reads the newest pending generation,
        // so a second attempt here would only race it.
        !(entry.pending_generation == Some(connection_generation) && entry.wakeup_armed)
    }

    /// Drive controller reconciliation for a fenced in-place Move no lifecycle
    /// owns.
    ///
    /// An automatic attempt is admitted at most once per fresh worker
    /// connection, and consecutive failures back off like an actor reconnect.
    /// The attempt is recorded only after `admit_lifecycle` accepts it, so a
    /// refused admission never burns the connection's attempt. `force` is a
    /// person's explicit dormant cancel: it skips both limits.
    /// Returns whether a recovery lifecycle was admitted. A `force` refusal is
    /// an error so the caller can report that nothing ran.
    pub(super) async fn maybe_recover_fenced_in_place_move(
        self: &Arc<Self>,
        session_id: &str,
        connection_generation: Option<u64>,
        force: bool,
        expected_operation_id: Option<&str>,
    ) -> Result<bool> {
        let committed_operation = self
            .owner()
            .committed()
            .map(|committed| committed.moves.get(session_id).cloned());
        let operation = match committed_operation {
            Some(operation) => operation,
            None => {
                let id = session_id.to_owned();
                match blocking(move || mj_controller::database::load_move_operation(&id)).await {
                    Ok(operation) => operation,
                    Err(error) => {
                        tracing::warn!(session_id, %error, "could not read the Move of a fenced in-place recovery");
                        return Ok(false);
                    }
                }
            }
        };
        if let Some(expected) = expected_operation_id
            && operation
                .as_ref()
                .map(|operation| operation.operation_id.as_str())
                != Some(expected)
        {
            // The row is no longer the Move this caller decided on. Leave the
            // newer Move's recovery state (and the row itself) untouched.
            if force {
                bail!("Move {expected} is no longer current for session {session_id}");
            }
            return Ok(false);
        }
        let Some(operation) = operation.filter(Self::fenced_in_place_move_needs_recovery) else {
            self.clear_fenced_move_recovery_for(session_id, expected_operation_id);
            return Ok(false);
        };
        let operation_id = operation.operation_id.clone();
        let generation = connection_generation.filter(|generation| *generation != 0);
        // Coalesce before any SQLite lookup. The feed's synchronous check
        // filters most updates; this guard also covers callers that re-enter
        // while an attempt is in flight.
        {
            let mut entries = self
                .fenced_move_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            let entry = entries
                .entry(session_id.to_owned())
                .or_insert_with(|| FencedMoveRecoveryState::new(&operation));
            if entry.operation_id != operation.operation_id
                || entry.phase != operation.phase
                || entry.cancellation_requested != operation.cancellation_requested
            {
                *entry = FencedMoveRecoveryState::new(&operation);
            }
            if !force {
                let Some(generation) = generation else {
                    // Only a fresh, connected worker view may trigger this.
                    return Ok(false);
                };
                if entry.last_admitted_generation == Some(generation) {
                    return Ok(false);
                }
                if entry.in_flight_generation == Some(generation) {
                    return Ok(false);
                }
                if let Some(deadline) = entry
                    .next_allowed_at
                    .filter(|at| tokio::time::Instant::now() < *at)
                {
                    // Remember the fresh connection and wake at the deadline
                    // ourselves: a quiet relay may publish no further update.
                    if entry.pending_generation == Some(generation) && entry.wakeup_armed {
                        return Ok(false);
                    }
                    entry.pending_generation = Some(generation);
                    if !entry.wakeup_armed {
                        entry.wakeup_armed = true;
                        self.arm_fenced_move_wakeup(session_id, &operation_id, deadline);
                    }
                    return Ok(false);
                }
                entry.pending_generation = None;
                entry.in_flight_generation = Some(generation);
            }
        }
        let _in_flight = (!force).then(|| FencedMoveRecoveryInFlight {
            state: self.clone(),
            session_id: session_id.to_owned(),
            operation_id: operation_id.clone(),
            generation: generation.expect("automatic attempts carry a generation"),
        });
        let close_requested = {
            let close_session = session_id.to_owned();
            let close_operation = operation_id.clone();
            match blocking(move || {
                mj_controller::database::move_has_close_request(&close_session, &close_operation)
            })
            .await
            {
                Ok(close_requested) => close_requested,
                Err(error) => {
                    tracing::warn!(session_id, %error, "could not read the close intent of a fenced in-place Move");
                    return Ok(false);
                }
            }
        };
        if close_requested {
            // A close owns the teardown; no Move recovery may be admitted.
            return Ok(false);
        }
        let phase = if operation.recovery_session.is_some() {
            LifecyclePhase::MovingDestination
        } else {
            LifecyclePhase::Executing
        };
        let recovery_operation_id = operation_id.clone();
        let result = self
            .admit_lifecycle(
                session_id.to_owned(),
                LifecycleKind::Move,
                super::lifecycle::LifecycleStart {
                    origin: super::lifecycle::LifecycleOrigin::Automatic,
                    resume_workspace_id: None,
                    request_key: None,
                    control: None,
                    phase,
                    move_operation_id: Some(operation_id.clone()),
                    deferrable_admission: Some("in-place Move recovery"),
                    holds_through_drain: false,
                },
                move |state, session_id, control, session_admission| async move {
                    let reload_session_id = session_id.clone();
                    let reload_operation_id = recovery_operation_id;
                    state
                        .run_move_controller_work(
                            session_id,
                            control,
                            move |mut controller, executor, manager| async move {
                                // The row can change between admission and
                                // execution (a person's cancel or another
                                // settlement). Never run stale work.
                                let Some(current) = mj_controller::database::load_move_operation(
                                    &reload_session_id,
                                )?
                                else {
                                    return Ok(RuntimeState::unchanged_move_outcome(
                                        &reload_session_id,
                                        &reload_operation_id,
                                    ));
                                };
                                if current.operation_id != reload_operation_id
                                    || !RuntimeState::fenced_in_place_move_needs_recovery(&current)
                                {
                                    return Ok(RuntimeState::unchanged_move_outcome(
                                        &reload_session_id,
                                        &reload_operation_id,
                                    ));
                                }
                                controller
                                    .recover_move_managed_controlled(
                                        &session_admission,
                                        current,
                                        &executor,
                                        &manager,
                                    )
                                    .await
                            },
                        )
                        .await
                        .map(DaemonLifecycleResult::Move)
                },
            )
            .await;
        let watch = match result {
            Ok(watch) => watch,
            Err(error) => {
                // A person's dormant cancel must report that no recovery
                // started. An automatic attempt is simply not recorded, so
                // the connection stays eligible and nothing is burned.
                if force {
                    return Err(error.context("in-place Move recovery was not admitted"));
                }
                if let Some(generation) = generation
                    && super::actions::is_upgrade_handoff_refusal(&error)
                {
                    // The drain refuses this attempt and reopens on its own
                    // schedule. A quiet relay publishes no update that would
                    // retry it, so wait for the gate itself.
                    self.arm_fenced_move_admission_wakeup(session_id, &operation_id, generation);
                    return Ok(false);
                }
                tracing::debug!(session_id, %error, "in-place Move recovery was not admitted");
                return Ok(false);
            }
        };
        {
            let mut entries = self
                .fenced_move_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            if let Some(entry) = entries
                .get_mut(session_id)
                .filter(|entry| entry.operation_id == operation_id)
            {
                entry.last_admitted_generation = generation;
                entry.pending_generation = None;
            }
        }
        let finished_state = self.clone();
        let finished_id = session_id.to_owned();
        mj_core::runtime::spawn(async move {
            let channel = watch.clone();
            let outcome = Self::wait_lifecycle_result(watch).await;
            let committed_fenced = finished_state.owner().committed().map(|committed| {
                committed
                    .moves
                    .get(&finished_id)
                    .is_some_and(Self::fenced_in_place_move_needs_recovery)
            });
            // An offline/test runtime may have no committed feed; ask the
            // durable row instead of assuming the fence is gone.
            let still_fenced = match committed_fenced {
                Some(fenced) => fenced,
                None => {
                    let id = finished_id.clone();
                    match blocking(move || mj_controller::database::load_move_operation(&id)).await
                    {
                        Ok(operation) => operation
                            .as_ref()
                            .is_some_and(Self::fenced_in_place_move_needs_recovery),
                        Err(error) => {
                            tracing::warn!(
                                session_id = %finished_id,
                                %error,
                                "could not re-read the fenced Move after recovery"
                            );
                            true
                        }
                    }
                }
            };
            let completed = matches!(
                &outcome,
                Ok(DaemonLifecycleResult::Move(outcome)) if outcome.outcome == "completed"
            );
            finished_state.finish_fenced_move_recovery(
                &finished_id,
                &operation_id,
                completed,
                still_fenced,
            );
            if let Ok(DaemonLifecycleResult::Move(outcome)) = &outcome
                && !matches!(
                    outcome.outcome.as_str(),
                    "completed" | "cancelled" | "interrupted" | "unchanged"
                )
            {
                finished_state.push_notice(
                    &finished_id,
                    outcome
                        .error
                        .clone()
                        .unwrap_or_else(|| "Move recovery needs attention".into()),
                );
            }
            finished_state.remove_completed_lifecycle(&channel);
        });
        Ok(true)
    }

    /// Retry an automatic attempt at the end of the backoff. The timer keeps
    /// the newest fresh connection; if several arrive, only one timer runs and
    /// it uses the latest one.
    fn arm_fenced_move_wakeup(
        self: &Arc<Self>,
        session_id: &str,
        operation_id: &str,
        deadline: tokio::time::Instant,
    ) {
        let state = self.clone();
        let session_id = session_id.to_owned();
        let operation_id = operation_id.to_owned();
        mj_core::runtime::spawn(async move {
            tokio::time::sleep_until(deadline).await;
            let pending = {
                let mut entries = state
                    .fenced_move_recovery
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner);
                let Some(entry) = entries
                    .get_mut(&session_id)
                    .filter(|entry| entry.operation_id == operation_id)
                else {
                    return;
                };
                // A cleared or reset entry belongs to a newer attempt; its own
                // timer owns that wakeup.
                if !entry.wakeup_armed {
                    return;
                }
                entry.wakeup_armed = false;
                match entry.pending_generation.take() {
                    Some(generation) if Some(generation) != entry.last_admitted_generation => {
                        Some(generation)
                    }
                    _ => None,
                }
            };
            if let Some(generation) = pending
                && let Err(error) = state
                    .maybe_recover_fenced_in_place_move(&session_id, Some(generation), false, None)
                    .await
            {
                tracing::debug!(
                    %session_id,
                    %error,
                    "in-place Move recovery was not admitted at the end of its backoff"
                );
            }
        });
    }

    /// Retry a recovery attempt that a draining handoff refused, once the
    /// gate reopens admission.
    ///
    /// The refusal consumes nothing, but a quiet relay publishes no further
    /// view update, so the remembered connection must be retried here. The
    /// gate owns the only event this retry waits for.
    fn arm_fenced_move_admission_wakeup(
        self: &Arc<Self>,
        session_id: &str,
        operation_id: &str,
        generation: u64,
    ) {
        {
            let mut entries = self
                .fenced_move_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            let Some(entry) = entries
                .get_mut(session_id)
                .filter(|entry| entry.operation_id == operation_id)
            else {
                return;
            };
            entry.pending_generation = Some(generation);
            if entry.wakeup_armed {
                // The armed wakeup reads the newest pending generation itself.
                return;
            }
            entry.wakeup_armed = true;
        }
        let state = self.clone();
        let session_id = session_id.to_owned();
        let operation_id = operation_id.to_owned();
        mj_core::runtime::spawn(async move {
            if !mj_controller::upgrade::gate().wait_after_draining().await {
                // The daemon is stopping; no next attempt can run here.
                return;
            }
            let pending = {
                let mut entries = state
                    .fenced_move_recovery
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner);
                let Some(entry) = entries
                    .get_mut(&session_id)
                    .filter(|entry| entry.operation_id == operation_id)
                else {
                    return;
                };
                if !entry.wakeup_armed {
                    return;
                }
                entry.wakeup_armed = false;
                entry.pending_generation.take()
            };
            if let Some(generation) = pending
                && let Err(error) = state
                    .maybe_recover_fenced_in_place_move(
                        &session_id,
                        Some(generation),
                        false,
                        Some(&operation_id),
                    )
                    .await
            {
                tracing::debug!(
                    %session_id,
                    %error,
                    "in-place Move recovery was not admitted after admission reopened"
                );
            }
        });
    }

    /// Cancel the running lifecycle, or, when none runs, recover a dormant
    /// fenced in-place Move so its controller can settle the fence.
    pub(crate) async fn cancel_lifecycle_or_dormant_move(
        self: &Arc<Self>,
        session_id: &str,
    ) -> Result<CancelLifecycleOutcome> {
        // One decision names the target before anything durable is written.
        // A running non-Move lifecycle owns the session, so cancel it alone:
        // marking a dormant Move would make a later recovery cancel a Move
        // nobody asked to cancel.
        let active = {
            let owner = self.owner();
            owner
                .lifecycle
                .get(session_id)
                .filter(|active| active.is_running())
                .map(|active| active.kind)
        };
        if let Some(kind) = active
            && kind != LifecycleKind::Move
        {
            return if self.cancel_lifecycle_if_active(session_id).await? {
                Ok(CancelLifecycleOutcome::CancelledActive)
            } else {
                Ok(CancelLifecycleOutcome::NotRunning)
            };
        }
        // The durable flag comes first, so a concurrently admitted lifecycle
        // observes the cancel request and a dormant Move records it before the
        // recovery lifecycle starts.
        let id = session_id.to_owned();
        blocking(move || mj_controller::database::request_move_cancellation(&id))
            .await
            .context("record Move cancellation request")?;
        if self.cancel_lifecycle_if_active(session_id).await? {
            return Ok(CancelLifecycleOutcome::CancelledActive);
        }
        let id = session_id.to_owned();
        let operation = blocking(move || mj_controller::database::load_move_operation(&id))
            .await
            .context("load Move for dormant cancellation")?;
        let Some(operation) = operation else {
            return Ok(CancelLifecycleOutcome::NotRunning);
        };
        let close_requested = {
            let close_session = session_id.to_owned();
            let close_operation = operation.operation_id.clone();
            blocking(move || {
                mj_controller::database::move_has_close_request(&close_session, &close_operation)
            })
            .await
            .unwrap_or(false)
        };
        if close_requested {
            return Ok(CancelLifecycleOutcome::NotRunning);
        }
        if !operation.in_place
            && self
                .recover_source_stop(session_id, &operation.operation_id, true)
                .await?
        {
            return Ok(CancelLifecycleOutcome::StartedDormantCancel);
        }
        if operation.in_place && operation.phase == MovePhase::DispatchReleased {
            self.clear_fenced_move_recovery(session_id);
            if !self
                .maybe_recover_fenced_in_place_move(session_id, None, true, None)
                .await?
            {
                // The row settled between the read and admission; nothing is
                // left to cancel or complete.
                return Ok(CancelLifecycleOutcome::NotRunning);
            }
            self.push_notice(
                session_id,
                "The in-place Move already released dispatch and is finishing; it is completing rather than cancelling.",
            );
            return Ok(CancelLifecycleOutcome::CompletingDispatchReleased);
        }
        if operation.awaits_worker_reload() {
            self.clear_fenced_move_recovery(session_id);
            if !self
                .maybe_recover_fenced_in_place_move(session_id, None, true, None)
                .await?
            {
                return Ok(CancelLifecycleOutcome::NotRunning);
            }
            return Ok(CancelLifecycleOutcome::StartedDormantCancel);
        }
        Ok(CancelLifecycleOutcome::NotRunning)
    }

    /// Cancel only the Move that `expected_operation_id` names, leaving every
    /// unrelated lifecycle running.
    ///
    /// `mj move --cancel` and the dashboard's dormant-Move button use this, so
    /// a stale dialog or a session whose Move already ended can never cancel a
    /// Resume, Restart, or Suspend that took its place.
    pub(crate) async fn cancel_move_lifecycle(
        self: &Arc<Self>,
        session_id: &str,
        expected_operation_id: Option<&str>,
    ) -> Result<CancelLifecycleOutcome> {
        // Refuse before any durable write when another lifecycle owns the
        // session, or when the running Move is not the one the caller names.
        let running = {
            let owner = self.owner();
            owner
                .lifecycle
                .get(session_id)
                .filter(|active| active.is_running())
                .map(|active| (active.kind, active.move_operation_id.clone()))
        };
        if let Some((kind, move_operation_id)) = &running {
            if *kind != LifecycleKind::Move {
                bail!(
                    "another lifecycle operation is already running for session {session_id}; it was left running"
                );
            }
            if let Some(expected) = expected_operation_id
                && move_operation_id.as_deref() != Some(expected)
            {
                bail!(
                    "Move {expected} is no longer the running Move for session {session_id}; its newer operation was left running"
                );
            }
        }
        let id = session_id.to_owned();
        let operation = blocking(move || mj_controller::database::load_move_operation(&id))
            .await
            .context("load Move for cancellation")?;
        // A running Move that already names the expected operation may not
        // have persisted its row yet; `request_lifecycle_cancel` and the
        // post-write re-read decide that case. Only a dormant session can
        // prove the stored row is stale here.
        use mj_core::state::move_machine::{CancelTarget, select_cancel_target};
        let target_operation_id = match select_cancel_target(
            expected_operation_id,
            running.as_ref().map(|(_, id)| id.as_deref()),
            operation
                .as_ref()
                .map(|operation| operation.operation_id.as_str()),
        ) {
            CancelTarget::Stale => {
                let expected = expected_operation_id.expect("stale target has an expected ID");
                bail!("Move {expected} is no longer current for session {session_id}");
            }
            CancelTarget::NotRunning => return Ok(CancelLifecycleOutcome::NotRunning),
            CancelTarget::RunningWithoutId => None,
            CancelTarget::Operation(id) => Some(id.to_owned()),
        };
        if let Some(target) = &target_operation_id {
            let close_session = session_id.to_owned();
            let close_operation = target.clone();
            let close_requested = blocking(move || {
                mj_controller::database::move_has_close_request(&close_session, &close_operation)
            })
            .await
            .context("read Move close intent")?;
            if close_requested {
                return Ok(CancelLifecycleOutcome::NotRunning);
            }
            let session = session_id.to_owned();
            let operation_id = target.clone();
            blocking(move || {
                mj_controller::database::request_move_cancellation_for_operation(
                    &session,
                    &operation_id,
                )
            })
            .await
            .context("record Move cancellation request")?;
        }
        if let Some((restart, intent_id, pending)) = self.request_lifecycle_cancel(
            session_id,
            Some(LifecycleKind::Move),
            target_operation_id.as_deref(),
        )? {
            if restart {
                self.persist_restart_cancellation(session_id, intent_id, pending)
                    .await?;
            }
            return Ok(CancelLifecycleOutcome::CancelledActive);
        }
        // Re-read so a row replaced during the checks above is left alone.
        let id = session_id.to_owned();
        let operation = blocking(move || mj_controller::database::load_move_operation(&id))
            .await
            .context("reload Move before recovery")?;
        let Some(operation) = operation else {
            return Ok(CancelLifecycleOutcome::NotRunning);
        };
        use mj_core::state::move_machine::{CancelRecovery, cancel_recovery};
        let recovery = cancel_recovery(target_operation_id.as_deref(), &operation);
        if recovery == CancelRecovery::Stale {
            let target = target_operation_id
                .as_deref()
                .expect("stale recovery has a target");
            bail!("Move {target} is no longer current for session {session_id}");
        }
        if !operation.is_resolved()
            && !operation.in_place
            && self
                .recover_source_stop(session_id, &operation.operation_id, true)
                .await?
        {
            return Ok(CancelLifecycleOutcome::StartedDormantCancel);
        }
        if recovery == CancelRecovery::NotRunning {
            return Ok(CancelLifecycleOutcome::NotRunning);
        }
        if recovery == CancelRecovery::CompleteDispatchRelease {
            self.clear_fenced_move_recovery_for(session_id, Some(&operation.operation_id));
            if !self
                .maybe_recover_fenced_in_place_move(
                    session_id,
                    None,
                    true,
                    Some(&operation.operation_id),
                )
                .await?
            {
                return Ok(CancelLifecycleOutcome::NotRunning);
            }
            self.push_notice(
                session_id,
                "The in-place Move already released dispatch and is finishing; it is completing rather than cancelling.",
            );
            return Ok(CancelLifecycleOutcome::CompletingDispatchReleased);
        }
        if recovery == CancelRecovery::SettleWorkerReload {
            self.clear_fenced_move_recovery_for(session_id, Some(&operation.operation_id));
            if !self
                .maybe_recover_fenced_in_place_move(
                    session_id,
                    None,
                    true,
                    Some(&operation.operation_id),
                )
                .await?
            {
                return Ok(CancelLifecycleOutcome::NotRunning);
            }
            return Ok(CancelLifecycleOutcome::StartedDormantCancel);
        }
        Ok(CancelLifecycleOutcome::NotRunning)
    }

    pub(super) async fn resume_move_destination_cleanups(self: &Arc<Self>, immediately: bool) {
        let ids = {
            let owner = self.owner();
            owner
                .committed()
                .into_iter()
                .flat_map(|committed| committed.moves.values())
                .filter(|op| {
                    op.prepared_destination.as_ref().is_some_and(|d| {
                        matches!(
                            d.state,
                            mj_core::state::PreparedDestinationState::CleanupPending { .. }
                        )
                    })
                })
                .filter(|op| {
                    !owner
                        .lifecycle
                        .get(&op.selection.session_id)
                        .is_some_and(|active| active.is_running())
                })
                .filter(|op| {
                    immediately
                        || chrono::DateTime::parse_from_rfc3339(&op.updated_at)
                            .map(|at| {
                                (chrono::Utc::now() - at.with_timezone(&chrono::Utc)).num_seconds()
                                    >= 30
                            })
                            .unwrap_or(true)
                })
                .map(|op| op.selection.session_id.clone())
                .collect::<Vec<_>>()
        };
        for id in ids {
            let result = self
                .start_automatic_lifecycle(
                    id.clone(),
                    LifecycleKind::Cleanup,
                    |state, id, control, _session_admission| async move {
                        state
                        .run_move_controller_work(
                            id.clone(),
                            control,
                            move |controller, executor, _manager| async move {
                                let mut operation = mj_controller::database::load_move_operation(&id)?
                                    .context("Move cleanup intent missing")?;
                                executor.begin_resumable_work()?;
                                let result = controller
                                    .cleanup_prepared_move_destination(&mut operation, &executor);
                                operation.updated_at = chrono::Utc::now().to_rfc3339();
                                if result.is_ok() {
                                    mj_controller::controller::move_session::record_finished_move_recovery(
                                        &controller.state,
                                        &mut operation,
                                    )?;
                                } else {
                                    mj_controller::database::save_move_operation(&operation)?;
                                }
                                executor.end_resumable_work("Move control transition")?;
                                result?;
                                Ok(MoveOutcome {
                                    operation_id: operation.operation_id,
                                    session_id: id,
                                    profile_id: operation.selection.profile_id.unwrap_or_default(),
                                    target_template_id: operation
                                        .selection
                                        .target_template_id
                                        .unwrap_or_default(),
                                    outcome: "cleaned_up".into(),
                                    error: None,
                                    public_error: None,
                                    recovery: None,
                                })
                            },
                        )
                        .await
                        .map(DaemonLifecycleResult::Move)
                    },
                )
                .await;
            match result {
                Ok(result) => {
                    let state = self.clone();
                    mj_core::runtime::spawn(async move {
                        let channel = result.clone();
                        if let Err(error) = Self::wait_lifecycle_result(result).await {
                            tracing::warn!(session_id=%id, %error, "EC2 Move destination cleanup remains pending; retry in 30s");
                            state.push_notice(
                                &id,
                                format!(
                                    "EC2 destination cleanup will retry automatically: {error:#}"
                                ),
                            );
                        }
                        state.remove_completed_lifecycle(&channel);
                    });
                }
                Err(error) => {
                    tracing::warn!(session_id=%id, %error, "EC2 Move destination cleanup could not start")
                }
            }
        }
    }

    /// The controller half of every Move lifecycle, started or recovered.
    ///
    /// It takes no upgrade admission of its own; the lifecycle's hold is the
    /// only one. That is what lets the slow path work as intended: it
    /// releases the lifecycle's hold around each resumable workspace copy
    /// (`begin_resumable_work`), so a handoff does not wait for a copy,
    /// the closing daemon cancels it, and the next daemon resumes the Move
    /// from its durable phase. An in-place Move also releases the hold while
    /// draining durable delegation requests before sealing the source.
    ///
    /// Controller work includes synchronous target operations, so it is built
    /// and awaited on a blocking-pool thread instead of an async worker.
    pub(super) async fn run_move_controller_work<W, Fut>(
        self: Arc<Self>,
        session_id: String,
        control: LifecycleControl,
        work: W,
    ) -> Result<MoveOutcome>
    where
        W: FnOnce(
                Controller,
                DaemonStageReportingExecutor<CancellableProcessExecutor>,
                SessionManagerControl,
            ) -> Fut
            + Send
            + 'static,
        Fut: std::future::Future<Output = Result<MoveOutcome>>,
    {
        mj_core::runtime::spawn_blocking(move || {
            let loading = std::time::Instant::now();
            let controller = (self.controller_loader)()?;
            tracing::info!(
                %session_id,
                phase = "load controller state",
                elapsed_ms = loading.elapsed().as_millis() as u64,
                "move phase finished"
            );
            let manager = self.session_manager.clone();
            let executor = DaemonStageReportingExecutor::new(control.executor(), self, session_id);
            let result = mj_core::runtime::block_on(Box::pin(work(controller, executor, manager)));
            mj_controller::mailbox_outbox::notify_mailbox_outbox_changed();
            result?
        })
        .await
        .context("Move controller task failed")?
    }
}

#[cfg(all(test, unix))]
mod admission_tests {
    use super::*;
    use mj_controller::controller::test_support::{IsolatedTest, test_name};

    const BOUND: Duration = Duration::from_secs(5);

    fn metadata() -> DaemonMetadata {
        DaemonMetadata {
            protocol_version: PROTOCOL_VERSION,
            pid: 1,
            address: SocketAddr::from((Ipv4Addr::LOCALHOST, 0)),
            token: "right-token".into(),
            started_at: "now".into(),
            build_version: "test".into(),
            instance_id: String::new(),
            placement: DaemonPlacement::Host,
        }
    }

    fn outcome(status: &str) -> MoveOutcome {
        MoveOutcome {
            operation_id: "move-operation".into(),
            session_id: "moving-session".into(),
            profile_id: String::new(),
            target_template_id: String::new(),
            outcome: status.into(),
            error: None,
            public_error: None,
            recovery: None,
        }
    }

    // Hard-won: 03034132f: a client-controlled in-place flag could skip capacity admission.
    #[test]
    fn forged_move_environment_decision_is_refused() {
        assert!(validate_prepared_move_environment(true, false).is_err());
        assert!(validate_prepared_move_environment(false, true).is_err());
        assert!(validate_prepared_move_environment(true, true).is_ok());
        assert!(validate_prepared_move_environment(false, false).is_ok());
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn missing_remote_container_move_preparation_uses_unavailable_source_path() {
        const CHILD: &str = "MJ_TEST_MISSING_CONTAINER_MOVE";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            let bin = root.path().join("bin");
            std::fs::create_dir(&bin).unwrap();
            mj_core::test_hooks::install_fake_command(
                &bin,
                "ssh",
                "case \" $* \" in *' -O check '*|*' ControlMaster=yes '*) exit 0 ;; esac\nexit 1\n",
            );
            let path = std::env::join_paths(
                std::iter::once(bin)
                    .chain(std::env::split_paths(&std::env::var_os("PATH").unwrap())),
            )
            .unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "missing_remote_container_move_preparation_uses_unavailable_source_path",
            ))
            .env(CHILD, "1")
            .env("PATH", path)
            .isolated_store(root.path())
            .run();
            return;
        }
        use mj_core::config::{Config, HarnessKind, HarnessProfile, SshConnection, TargetTemplate};
        use mj_core::state::TargetLocator;
        let _writer = mj_controller::database::install_isolated_test_writer();
        let root = mj_core::config::DataLayout::current().root().to_path_buf();
        let repository = mj_controller::controller::test_support::committed_repository();
        let mut config = Config::default();
        for id in ["codex", "other"] {
            let home = root.join(id);
            std::fs::create_dir_all(&home).unwrap();
            config
                .profiles
                .insert(id.into(), HarnessProfile::new(HarnessKind::Codex, home));
        }
        config.targets.insert(
            "remote".into(),
            TargetTemplate::SshPodman {
                ssh: SshConnection {
                    host: "builder.test".into(),
                    user: None,
                    identity_file: None,
                    extra_args: vec![],
                    os: Default::default(),
                },
                container: serde_json::from_value(serde_json::json!({})).unwrap(),
            },
        );
        config
            .targets
            .insert("local".into(), TargetTemplate::LocalBare);
        config.bundles.insert(
            "project".into(),
            mj_controller::controller::test_support::local_bundle(repository.path()),
        );
        config.save().unwrap();
        let mut session = super::super::tests::runtime_test_session(
            "0123456789abcdef0123456789abcdef",
            mj_core::workspace::DEFAULT_WORKSPACE_ID,
            SessionState::Running,
        );
        session.target_template_id = "remote".into();
        session.target = Some(Box::new(TargetLocator::SshPodman {
            host: "builder.test".into(),
            container_id: mj_core::targets::resource_name(&session.id).unwrap(),
            workspace_storage: Default::default(),
            borrowed_from: None,
        }));
        mj_controller::database::save_session(&session).unwrap();
        let remote = mj_controller::session_manager::spawn_remote_session_manager().unwrap();
        let recovery = remote.control.session_gate.clone();
        let mut upgrades = crate::worker_upgrade::WorkerUpgradeCoordinator::spawn(
            remote.control.clone(),
            &recovery,
        );
        let state = Arc::new(RuntimeState::new_with_controller_loader(
            remote.control.clone(),
            Controller::load().unwrap(),
            recovery,
            upgrades.observer(),
            Vec::new(),
            Controller::load,
        ));
        let catalog = mj_controller::profile_catalog::ProfileCatalog::new(CancellationToken::new());
        assert!(state.profile_catalog.set(catalog).is_ok());
        let selection = MoveSelection {
            session_id: session.id.clone(),
            profile_id: Some("other".into()),
            target_template_id: Some("local".into()),
            oracle: Some(false),
            oracle_choice: None,
            subagents: Some(mj_core::subagent::SubagentPolicy::None),
            consent: Default::default(),
            skip_keep_paths: Vec::new(),
            clear_resource_allocation: true,
            additional_mounts: None,
            resource_allocation: None,
        };
        let prepared = state.prepare_move_session(selection).await.unwrap();
        assert!(prepared.source_unavailable);
        assert!(prepared.active);
        assert!(prepared.source_recovery.is_none());
        upgrades.shutdown().await.unwrap();
    }

    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn gone_source_move_gives_resume_hint_without_transition() {
        const CHILD: &str = "MJ_RECOVERY_MOVE_ADMISSION_TEST";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "gone_source_move_gives_resume_hint_without_transition",
            ))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
            return;
        }
        use mj_core::config::{Config, HarnessKind, HarnessProfile, TargetTemplate};
        use mj_core::state::{MaterializedQueuedPrompt, SessionResourceAllocation, TargetLocator};
        let _writer = mj_controller::database::install_isolated_test_writer();
        let root = mj_core::config::DataLayout::current().root().to_path_buf();
        let repository = mj_controller::controller::test_support::committed_repository();
        let mut config = Config::default();
        for id in ["codex", "other"] {
            let home = root.join(id);
            std::fs::create_dir_all(&home).unwrap();
            config
                .profiles
                .insert(id.into(), HarnessProfile::new(HarnessKind::Codex, home));
        }
        config
            .targets
            .insert("local".into(), TargetTemplate::LocalBare);
        config.bundles.insert(
            "project".into(),
            mj_controller::controller::test_support::local_bundle(&root.join("missing-repository")),
        );
        config.save().unwrap();
        let mut session = super::super::tests::runtime_test_session(
            "recovery-move",
            mj_core::workspace::DEFAULT_WORKSPACE_ID,
            SessionState::Running,
        );
        session.project_directory = Some(repository.path().to_path_buf());
        session.machine_id = Some(mj_core::config::MachineId::new("removed").unwrap());
        session.target_template_id = "removed".into();
        session.target = Some(Box::new(TargetLocator::SshBare {
            host: "removed.example.test".into(),
            workspace: "/missing/recovery-move".into(),
            worker_id: None,
        }));
        session.resource_allocation = Some(SessionResourceAllocation::Container {
            cpus: 2,
            memory_bytes: 4 * 1024 * 1024 * 1024,
        });
        mj_controller::database::save_session(&session).unwrap();
        let fields = mj_core::relay::SyncWorkerFields {
            ordinal: 0,
            assessment_state: None,
            notification_stack: None,
            mailbox: mj_core::relay::CheckpointMailboxRead {
                mailbox: Default::default(),
                wake_prompts: Default::default(),
            },
            native_use_evidence: None,
            pending_prompt_context: None,
        };
        let bytes = serde_json::to_vec(&fields).unwrap();
        let dir = mj_core::config::DataLayout::current().session_mirror_build_dir(&session.id, "");
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("fields.json"), &bytes).unwrap();
        let manifest = mj_checkpoint::mirror::Manifest {
            files: vec![mj_checkpoint::mirror::ManifestFile {
                path: "fields.json".into(),
                sync_type: mj_core::relay::SyncType::WholeFile,
                inode: None,
                storage: "fields.json".into(),
                len: bytes.len() as u64,
                sha256: Some({
                    use sha2::Digest;
                    mj_core::hex::lower_hex(sha2::Sha256::digest(&bytes))
                }),
                chunk_hashes: vec![],
                tail_sha256: None,
                page_size: None,
                page_hashes: vec![],
                patches: vec![],
            }],
            repositories_covered: vec!["project".into()],
            primary_repository: None,
            worker_fields_ordinal: 0,
            trigger: "test".into(),
            git: mj_core::relay::GitCapture::Borrowed,
            git_ordinal: None,
            git_ordinals: Default::default(),
            retained_checkouts: Default::default(),
            git_capture_times: None,
            history_only: false,
            git_notices: Vec::new(),
        };
        mj_controller::database::publish_generation(
            &session.id,
            1,
            0,
            "missing",
            &serde_json::to_string(&manifest).unwrap(),
            false,
        )
        .unwrap();
        mj_controller::database::replace_materialized_queued_prompts(
            &session.id,
            &[MaterializedQueuedPrompt {
                accepted_ordinal: None,
                command_id: "queued".into(),
                kind: Default::default(),
                content: vec![serde_json::json!({"type":"text", "text":"work"})],
                queued_at_ms: 1,
            }],
        )
        .unwrap();
        let remote = mj_controller::session_manager::spawn_remote_session_manager().unwrap();
        let recovery = remote.control.session_gate.clone();
        let upgrades = crate::worker_upgrade::WorkerUpgradeCoordinator::spawn(
            remote.control.clone(),
            &recovery,
        );
        let state = Arc::new(RuntimeState::new_with_controller_loader(
            remote.control.clone(),
            Controller::load().unwrap(),
            recovery,
            upgrades.observer(),
            Vec::new(),
            Controller::load,
        ));
        let catalog = mj_controller::profile_catalog::ProfileCatalog::new(CancellationToken::new());
        assert!(state.profile_catalog.set(catalog).is_ok());
        let selection = MoveSelection {
            session_id: session.id.clone(),
            profile_id: Some("other".into()),
            target_template_id: Some("local".into()),
            oracle: Some(false),
            oracle_choice: None,
            subagents: Some(mj_core::subagent::SubagentPolicy::None),
            consent: Default::default(),
            skip_keep_paths: Vec::new(),
            clear_resource_allocation: true,
            additional_mounts: None,
            resource_allocation: None,
        };
        let prepared = state.prepare_move_session(selection.clone()).await.unwrap();
        let hint = prepared.recovery_hint().unwrap();
        let mut profile_only = prepared.clone();
        profile_only.selection.target_template_id = None;
        let profile_hint = profile_only.recovery_hint().unwrap();
        assert!(profile_hint.contains("--target <target>"), "{profile_hint}");
        assert!(
            profile_hint.contains(&format!(
                "other than {}",
                profile_only.source_target_template_id
            )),
            "{profile_hint}"
        );
        assert!(hint.contains("live checkpoint"), "{hint}");
        assert!(
            hint.contains("mj resume --session recovery-move --target local"),
            "{hint}"
        );
        let error = state
            .move_session(MoveSessionRequest {
                preparation: prepared,
                queue: None,
                acknowledge_interruption: false,
            })
            .await
            .unwrap_err();
        assert!(format!("{error:#}").contains(&hint));
        let retained = mj_controller::database::read_durable_session_record(&session.id)
            .unwrap()
            .unwrap();
        assert_eq!(retained.state, SessionState::Running);
        assert!(
            mj_controller::database::load_move_operation(&session.id)
                .unwrap()
                .is_none()
        );
        let archive_dir = root.join("archive");
        std::fs::create_dir_all(&archive_dir).unwrap();
        let mut archive = mj_controller::controller::test_support::write_checkpoint_gate_archive(
            &archive_dir,
            &session.id,
            0,
        );
        archive.created_at = "9999-01-01T00:00:00Z".into();
        let mut source = mj_controller::database::read_durable_session_record(&session.id)
            .unwrap()
            .unwrap();
        source.checkpoint = Some(Box::new(archive));
        mj_controller::database::save_session(&source).unwrap();
        let prepared = state.prepare_move_session(selection).await.unwrap();
        assert!(!prepared.source_recovery.as_ref().unwrap().live_checkpoint);
        assert!(
            prepared.queued_commands.is_empty(),
            "legacy archive queue must replace current queued work"
        );
        let operation = mj_core::state::MoveOperation {
            accepted_origins: Default::default(),
            quota_stop_reason: None,
            quota_completed_command_id: None,
            quota_continuation: None,
            prepared_destination: None,
            accepted_preparation: None,
            acknowledge_interruption: false,
            transfer_route: None,
            consent: Default::default(),
            skip_keep_paths: Vec::new(),
            granted_keys: Vec::new(),
            granted_ec2_rules: Vec::new(),
            in_place_continuation_command_id: None,
            in_place_state: mj_core::state::InPlaceMoveState::Unfenced,
            deferred_environment_changes: Vec::new(),
            source_snapshot: None,
            source_checkpoint_only: false,
            in_place: true,
            operation_id: "lost-move".into(),
            selection: prepared.selection.clone(),
            source_profile_id: source.last_profile.clone(),
            source_target_template_id: source.target_template_id.clone(),
            source_target: source.target.clone().map(|target| *target),
            source_native_session_id: None,
            inherited_resource_allocation: None,
            inherited_additional_mounts: Vec::new(),
            source_additional_mounts: Vec::new(),
            source_resource_allocation: None,
            destination_target: None,
            destination_native_session_id: None,
            destination_store_id: None,
            configuration_fingerprint: String::new(),
            checkpoint: source.checkpoint.as_deref().cloned(),
            recovery_session: Some(source.clone()),
            queue: mj_core::state::ResumeQueueDisposition::Discard,
            phase: mj_core::state::MovePhase::Failed,
            queue_admission_started: false,
            queue_admission_finished: false,
            cancellation_requested: false,
            created_at: source.created_at.clone(),
            updated_at: source.updated_at.clone(),
            error: None,
        };
        mj_controller::database::save_move_operation(&operation).unwrap();
        assert!(operation.holds_source_environment());
        // The missing repository can make provisioning fail, but Resume must
        // get past the retained Move guard and release the dead worker fence.
        let result = state
            .resume_session(mj_client::daemon::ResumeSessionRequest {
                session_id: session.id.clone(),
                workspace_id: session.workspace_id.clone(),
                profile_id: "other".into(),
                target_template_id: "local".into(),
                additional_mounts: None,
                resource_allocation: None,
                discard_queue: false,
                repository_preflight: None,
            })
            .await;
        let resolved = mj_controller::database::load_move_operation(&session.id)
            .unwrap()
            .unwrap();
        assert!(
            !resolved.holds_source_environment(),
            "Resume did not settle Move: {result:?}"
        );
    }

    /// A command that records its process id and waits for `release`.
    fn held_command(directory: &Path, purpose: &str) -> CommandSpec {
        CommandSpec::new(
            "sh",
            [
                "-c".to_owned(),
                format!(
                    "echo $$ > '{0}/pid.part' && mv '{0}/pid.part' '{0}/pid' && while [ ! -e '{0}/release' ]; do sleep 0.05; done",
                    directory.display()
                ),
            ],
        )
        .purpose(purpose)
    }

    /// Releases a held command when a test ends, so a failing assertion does
    /// not leave the runtime waiting for it forever.
    struct ReleaseOnDrop(PathBuf);

    impl Drop for ReleaseOnDrop {
        fn drop(&mut self) {
            let _ = std::fs::write(&self.0, b"");
        }
    }

    async fn wait_for_file(path: &Path) {
        let deadline = std::time::Instant::now() + BOUND;
        while !path.exists() {
            assert!(
                std::time::Instant::now() < deadline,
                "{} never appeared",
                path.display()
            );
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    }

    fn process_is_running(pid: i32) -> bool {
        // SAFETY: signal 0 only checks that the process exists.
        unsafe { libc::kill(pid, 0) == 0 }
    }

    async fn handoff(state: &Arc<RuntimeState>) -> DaemonReply {
        super::super::actions::handle_action(
            DaemonAction::PrepareUpgrade,
            &metadata(),
            state,
            &CancellationToken::new(),
        )
        .await
        .unwrap()
    }

    /// A slow-path Move holds no handoff admission while it copies a
    /// workspace: a handoff completes without waiting for the copy, the stop
    /// that follows kills the copy, and the Move reports that it was
    /// interrupted for the next daemon to resume, as `finish_move_result`
    /// does for a Move with a workspace transfer.
    // Hard-won: 571e8aa0: a handoff waited through a resumable Move copy because duplicate admission stayed held.
    // Hard-won: 5ca468627: reading the pid before its write finished hung panic cleanup.
    // Hard-won: #1562: finishing resumable work during draining was recorded as failure.
    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn a_handoff_does_not_wait_for_a_slow_path_move_copy() {
        const NAME: &str = "a_handoff_does_not_wait_for_a_slow_path_move_copy";
        const CHILD: &str = "MJ_TEST_SLOW_MOVE_HANDOFF";
        if std::env::var_os(CHILD).is_none() {
            for mode in ["copy", "draining-lapse", "draining-close"] {
                let root = tempfile::tempdir().unwrap();
                IsolatedTest::new(test_name(module_path!(), NAME))
                    .env(CHILD, mode)
                    .env("MJ_INSTANCE", "slow-move-handoff")
                    .isolated_store(root.path())
                    .run();
            }
            return;
        }
        let mode = std::env::var(CHILD).unwrap();
        let copy_finished = Arc::new(tokio::sync::Notify::new());
        let finished = copy_finished.clone();
        let directory = tempfile::tempdir().unwrap();
        let _release = ReleaseOnDrop(directory.path().join("release"));
        let copy = held_command(directory.path(), "copy Move workspace");
        let state = super::super::tests::test_runtime_state();
        let result = state
            .start_automatic_lifecycle(
                "moving-session".into(),
                LifecycleKind::Move,
                move |state, session_id, control, _session_admission| async move {
                    state
                        .run_move_controller_work(
                            session_id,
                            control,
                            |_, executor, _| async move {
                                executor.begin_resumable_work()?;
                                let copied = executor.execute(&copy);
                                finished.notify_one();
                                let resumed =
                                    executor.end_resumable_work("Move control transition");
                                if copied.is_ok() && resumed.is_ok() {
                                    return Ok(outcome("completed"));
                                }
                                ensure!(
                                    !mj_controller::upgrade::gate().is_open(),
                                    "the copy stopped without a handoff"
                                );
                                Ok(outcome("interrupted"))
                            },
                        )
                        .await
                        .map(DaemonLifecycleResult::Move)
                },
            )
            .await
            .unwrap();
        wait_for_file(&directory.path().join("pid")).await;
        let pid: i32 = std::fs::read_to_string(directory.path().join("pid"))
            .unwrap()
            .trim()
            .parse()
            .unwrap();

        let labels = mj_controller::upgrade::active_labels();
        assert!(
            !labels
                .iter()
                .any(|label| label == "session lifecycle" || label == "database operation"),
            "the copy holds handoff admission: {labels:?}"
        );
        if mode != "copy" {
            let other = mj_controller::upgrade::activity("other bounded control").unwrap();
            assert!(matches!(handoff(&state).await, DaemonReply::UpgradePending));
            assert!(mj_controller::upgrade::gate().is_open());
            std::fs::write(directory.path().join("release"), b"").unwrap();
            tokio::time::timeout(BOUND, copy_finished.notified())
                .await
                .unwrap();
            tokio::time::timeout(
                BOUND,
                mj_controller::upgrade::gate().wait_for_resumable_waiter_for_test(),
            )
            .await
            .unwrap();
            assert!(
                result.borrow().is_none(),
                "drain refusal must not complete the Move as failure"
            );
            assert_eq!(
                mj_controller::upgrade::active_labels(),
                vec!["other bounded control"]
            );
            if mode == "draining-lapse" {
                mj_controller::upgrade::gate().expire_drain_for_test();
                drop(other);
                match tokio::time::timeout(BOUND, RuntimeState::wait_lifecycle_result(result))
                    .await
                    .unwrap()
                    .unwrap()
                {
                    DaemonLifecycleResult::Move(outcome) => {
                        assert_eq!(outcome.outcome, "completed")
                    }
                    _ => panic!("Move must finish normally after drain lapse"),
                }
                assert!(mj_controller::upgrade::gate().is_open());
            } else {
                drop(other);
                assert!(matches!(handoff(&state).await, DaemonReply::Done));
                match tokio::time::timeout(BOUND, RuntimeState::wait_lifecycle_result(result))
                    .await
                    .unwrap()
                    .unwrap()
                {
                    DaemonLifecycleResult::Move(outcome) => {
                        assert_eq!(outcome.outcome, "interrupted")
                    }
                    _ => panic!("closed gate must hand the durable Move to the next daemon"),
                }
            }
            assert!(
                !process_is_running(pid),
                "the completed copy cannot outlive the test"
            );
            return;
        }
        let deadline = std::time::Instant::now() + BOUND;
        while !matches!(handoff(&state).await, DaemonReply::Done) {
            assert!(
                std::time::Instant::now() < deadline,
                "the handoff waited for the copy: {:?}",
                mj_controller::upgrade::active_labels()
            );
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        assert!(
            process_is_running(pid),
            "the handoff itself cancels nothing"
        );

        // The closing daemon cancels the lifecycles it leaves behind.
        let stopping = std::time::Instant::now();
        state.cancel_and_wait_lifecycles().await.unwrap();
        assert!(stopping.elapsed() < BOUND);
        match RuntimeState::wait_lifecycle_result(result).await.unwrap() {
            DaemonLifecycleResult::Move(outcome) => assert_eq!(outcome.outcome, "interrupted"),
            _ => panic!("a Move lifecycle returns a Move outcome"),
        }
        let deadline = std::time::Instant::now() + BOUND;
        while process_is_running(pid) {
            assert!(
                std::time::Instant::now() < deadline,
                "the cancelled copy kept running"
            );
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        assert!(!directory.path().join("release").exists());
    }

    /// An in-place Move copies nothing and keeps its admission for its whole
    /// run, so a handoff waits for it and then proceeds.
    #[tokio::test(flavor = "multi_thread", worker_threads = 2)]
    async fn a_handoff_waits_for_a_fast_path_move() {
        const NAME: &str = "a_handoff_waits_for_a_fast_path_move";
        const CHILD: &str = "MJ_TEST_FAST_MOVE_HANDOFF";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(module_path!(), NAME))
                .env(CHILD, "1")
                .env("MJ_INSTANCE", "fast-move-handoff")
                .isolated_store(root.path())
                .run();
            return;
        }
        let directory = tempfile::tempdir().unwrap();
        let _release = ReleaseOnDrop(directory.path().join("release"));
        let swap = held_command(directory.path(), "swap the harness in place");
        let state = super::super::tests::test_runtime_state();
        let result = state
            .start_automatic_lifecycle(
                "moving-session".into(),
                LifecycleKind::Move,
                move |state, session_id, control, _session_admission| async move {
                    state
                        .run_move_controller_work(
                            session_id,
                            control,
                            |_, executor, _| async move {
                                executor.execute(&swap)?;
                                Ok(outcome("completed"))
                            },
                        )
                        .await
                        .map(DaemonLifecycleResult::Move)
                },
            )
            .await
            .unwrap();
        wait_for_file(&directory.path().join("pid")).await;
        assert!(
            mj_controller::upgrade::active_labels()
                .iter()
                .any(|label| label == "session lifecycle")
        );
        assert!(matches!(handoff(&state).await, DaemonReply::UpgradePending));
        std::fs::write(directory.path().join("release"), b"").unwrap();
        match RuntimeState::wait_lifecycle_result(result).await.unwrap() {
            DaemonLifecycleResult::Move(outcome) => assert_eq!(outcome.outcome, "completed"),
            _ => panic!("a Move lifecycle returns a Move outcome"),
        }
        let deadline = std::time::Instant::now() + BOUND;
        loop {
            if matches!(handoff(&state).await, DaemonReply::Done) {
                break;
            }
            assert!(
                std::time::Instant::now() < deadline,
                "the finished Move still holds the handoff"
            );
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    }

    // Hard-won: #1639: committed LifecycleControl::interrupt() set the flag without waking shutdown_stopped().
    #[tokio::test]
    async fn committed_lifecycle_interrupt_wakes_shutdown_stopped() {
        let control = Arc::new(super::super::LifecycleControl::default());
        assert!(control.grant_commit());
        let waiter = {
            let control = control.clone();
            mj_core::runtime::spawn(async move {
                control.shutdown_stopped().await;
            })
        };
        tokio::task::yield_now().await;
        control.interrupt();
        assert!(control.stopped_for_shutdown());
        tokio::time::timeout(BOUND, waiter)
            .await
            .expect("interrupt() must wake shutdown_stopped() for committed lifecycles")
            .unwrap();
    }
}

#[cfg(all(test, unix))]
impl RuntimeState {
    pub(crate) fn move_test_runtime(
        controller: Controller,
        manager: SessionManagerControl,
    ) -> Arc<RuntimeState> {
        let recovery = manager.session_gate.clone();
        let upgrades =
            crate::worker_upgrade::WorkerUpgradeCoordinator::spawn(manager.clone(), &recovery);
        let state = Arc::new(RuntimeState::new_with_controller_loader(
            manager,
            controller,
            recovery.clone(),
            upgrades.observer(),
            Vec::new(),
            Controller::load,
        ));
        state.profile_catalog.get_or_init(|| {
            mj_controller::profile_catalog::ProfileCatalog::new(
                tokio_util::sync::CancellationToken::new(),
            )
        });
        state
    }
}

#[cfg(all(test, unix))]
mod fenced_recovery_tests {
    use super::*;
    use mj_controller::controller::move_session::test_fixtures::{
        IN_PLACE_DESTINATION_PROFILE, in_place_fixture, in_place_operation,
    };
    use mj_controller::controller::test_support::{IsolatedTest, test_name};
    use mj_core::config::{Config, HarnessKind};
    use mj_core::state::{MovePhase, State};
    use mj_core::test_hooks::latch_relay::LATCH_RELAY_SESSION;

    const CHILD: &str = "MJ_FENCED_RECOVERY_CHILD";

    fn isolated(name: &str) -> bool {
        if std::env::var_os(CHILD).is_some() {
            return true;
        }
        let directory = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), name))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "fenced-recovery-test")
            .isolated_store(directory.path())
            .run();
        false
    }

    /// A runtime whose recovery lifecycles fail immediately, so a test can
    /// observe admission and backoff without a worker.
    fn failing_runtime() -> (
        Arc<RuntimeState>,
        crate::worker_upgrade::WorkerUpgradeCoordinator,
        mj_controller::session_manager::SessionManagerChannels,
    ) {
        let channels = mj_controller::session_manager::spawn_session_manager().unwrap();
        let recovery = channels.control.session_gate.clone();
        let upgrades = crate::worker_upgrade::WorkerUpgradeCoordinator::spawn(
            channels.control.clone(),
            &recovery,
        );
        let mut state = RuntimeState::new_with_controller_loader(
            channels.control.clone(),
            Controller {
                config: Config::default(),
                state: State::default(),
            },
            recovery,
            upgrades.observer(),
            Vec::new(),
            || Err(anyhow!("injected controller load failure")),
        );
        state.committed = Some(mj_controller::database::subscribe_committed_state().unwrap());
        (Arc::new(state), upgrades, channels)
    }

    fn save_fenced_move(
        phase: MovePhase,
        queue_admission_started: bool,
    ) -> mj_core::state::MoveOperation {
        let fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let session = fixture.controller.state.sessions[LATCH_RELAY_SESSION].clone();
        mj_controller::database::save_session(&session).unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = phase;
        operation.queue_admission_started = queue_admission_started;
        operation.in_place_state.fence_dispatch("store-1".into());
        mj_controller::database::save_move_operation(&operation).unwrap();
        operation
    }

    #[test]
    fn source_stop_recovery_ignores_historical_moves_and_retained_snapshots() {
        if !isolated("source_stop_recovery_ignores_historical_moves_and_retained_snapshots") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let mut session = fixture.controller.state.sessions[LATCH_RELAY_SESSION].clone();
        session.state = SessionState::Closing;
        mj_controller::database::save_session(&session).unwrap();
        let mut operation =
            mj_controller::controller::move_session::test_fixtures::source_recovery_operation(
                &session,
            );
        for phase in [MovePhase::Failed, MovePhase::Cancelled] {
            operation.phase = phase;
            operation.queue_admission_finished = phase == MovePhase::Cancelled;
            mj_controller::database::save_move_operation(&operation).unwrap();
            assert!(
                current_unsettled_source_stop(LATCH_RELAY_SESSION)
                    .unwrap()
                    .is_none()
            );
        }
        operation.phase = MovePhase::Capturing;
        operation.queue_admission_finished = false;
        mj_controller::database::save_move_operation(&operation).unwrap();
        assert!(
            current_unsettled_source_stop(LATCH_RELAY_SESSION)
                .unwrap()
                .is_some()
        );
        operation.source_snapshot = Some(Box::new(mj_core::state::MoveSourceSnapshot {
            archive_path: std::path::PathBuf::from("legacy-snapshot"),
            sha256: "a".repeat(64),
            manifest: None,
            queued_prompts: Vec::new(),
            mailbox: None,
            uncertain_steering: None,
        }));
        mj_controller::database::save_move_operation(&operation).unwrap();
        assert!(
            current_unsettled_source_stop(LATCH_RELAY_SESSION)
                .unwrap()
                .is_none()
        );
    }

    #[tokio::test]
    async fn source_stop_recovery_dropped_admission_rearms() {
        if !isolated("source_stop_recovery_dropped_admission_rearms") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let (state, _upgrades, channels) = failing_runtime();
        state.source_stop_recovery.lock().unwrap().insert(
            LATCH_RELAY_SESSION.into(),
            SourceStopRecoveryState {
                operation_id: "move".into(),
                generation: 1,
                failures: 0,
                in_flight: true,
            },
        );
        drop(SourceStopAdmissionGuard {
            state: state.clone(),
            session_id: LATCH_RELAY_SESSION.into(),
            operation_id: "move".into(),
            armed: true,
        });
        {
            let entries = state.source_stop_recovery.lock().unwrap();
            let entry = entries.get(LATCH_RELAY_SESSION).unwrap();
            assert!(!entry.in_flight);
            assert_eq!(entry.failures, 1);
            assert_eq!(entry.generation, 2);
        }
        state
            .source_stop_recovery
            .lock()
            .unwrap()
            .remove(LATCH_RELAY_SESSION);
        channels.shutdown.shutdown().await.unwrap();
    }

    #[tokio::test]
    async fn source_stop_recovery_stale_timer_preserves_new_move() {
        if !isolated("source_stop_recovery_stale_timer_preserves_new_move") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let mut session = fixture.controller.state.sessions[LATCH_RELAY_SESSION].clone();
        session.state = SessionState::Closing;
        mj_controller::database::save_session(&session).unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.operation_id = "move-new".into();
        operation.in_place = false;
        operation.phase = MovePhase::Capturing;
        operation.recovery_session = None;
        operation.checkpoint = None;
        operation.queue_admission_started = false;
        mj_controller::database::save_move_operation(&operation).unwrap();
        let (state, _upgrades, channels) = failing_runtime();
        state.arm_source_stop_recovery(LATCH_RELAY_SESSION, "move-old", true);
        assert!(
            !state
                .recover_source_stop(LATCH_RELAY_SESSION, "move-old", false)
                .await
                .unwrap()
        );
        assert_eq!(
            state
                .source_stop_recovery
                .lock()
                .unwrap()
                .get(LATCH_RELAY_SESSION)
                .unwrap()
                .operation_id,
            "move-new"
        );
        state
            .source_stop_recovery
            .lock()
            .unwrap()
            .remove(LATCH_RELAY_SESSION);
        channels.shutdown.shutdown().await.unwrap();
    }

    #[tokio::test]
    async fn source_stop_recovery_retries_and_dormant_cancel_wakes_it() {
        if !isolated("source_stop_recovery_retries_and_dormant_cancel_wakes_it") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let mut session = fixture.controller.state.sessions[LATCH_RELAY_SESSION].clone();
        session.state = SessionState::Closing;
        mj_controller::database::save_session(&session).unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.in_place = false;
        operation.phase = MovePhase::Capturing;
        operation.error = Some("unreachable source".into());
        operation.recovery_session = None;
        operation.checkpoint = None;
        operation.queue_admission_started = false;
        mj_controller::database::save_move_operation(&operation).unwrap();
        let (state, _upgrades, channels) = failing_runtime();
        mj_controller::upgrade::gate().begin_draining();
        state.arm_source_stop_recovery(LATCH_RELAY_SESSION, &operation.operation_id, true);
        tokio::time::sleep(
            mj_controller::session_manager::reconnect_delay(0) + Duration::from_millis(50),
        )
        .await;
        assert!(
            state
                .source_stop_recovery
                .lock()
                .unwrap()
                .get(LATCH_RELAY_SESSION)
                .is_some_and(|entry| entry.failures == 0 && !entry.in_flight)
        );
        mj_controller::upgrade::gate().expire_drain_for_test();
        tokio::time::timeout(Duration::from_secs(15), async {
            loop {
                let failed = state
                    .source_stop_recovery
                    .lock()
                    .unwrap()
                    .get(LATCH_RELAY_SESSION)
                    .is_some_and(|entry| entry.failures > 0 && !entry.in_flight);
                if failed {
                    break;
                }
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await
        .unwrap();
        assert!(matches!(
            state
                .cancel_move_lifecycle(LATCH_RELAY_SESSION, Some(&operation.operation_id))
                .await
                .unwrap(),
            CancelLifecycleOutcome::StartedDormantCancel
        ));
        assert!(
            mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                .unwrap()
                .unwrap()
                .cancellation_requested
        );
        channels.shutdown.shutdown().await.unwrap();
    }

    #[tokio::test]
    async fn source_stop_recovery_restores_running_without_daemon_restart() {
        use mj_controller::controller::checkpoint::stand_in::close_cut_controller_with;
        use mj_controller::controller::move_session::test_fixtures::source_recovery_operation;
        use mj_core::worker_suspend as wire;
        const MODE: &str = "MJ_SOURCE_STOP_RECOVERY_MODE";
        const NAME: &str = "source_stop_recovery_restores_running_without_daemon_restart";
        if std::env::var_os(MODE).is_none() {
            for mode in ["automatic", "cancel"] {
                let directory = tempfile::tempdir().unwrap();
                IsolatedTest::new(test_name(module_path!(), NAME))
                    .env(MODE, mode)
                    .env("MJ_INSTANCE", "source-stop-recovery-test")
                    .env(
                        "MJ_TEST_LATCH_RELAY_MAX_PROTOCOL",
                        mj_core::relay::RELAY_PROTOCOL_VERSION.to_string(),
                    )
                    .isolated_store(directory.path())
                    .run();
            }
            return;
        }
        let mode = std::env::var(MODE).unwrap();
        let _writer = mj_controller::database::install_isolated_test_writer();
        let (mut controller, channels, _handle) =
            close_cut_controller_with(SessionState::Closing, false).await;
        let id = LATCH_RELAY_SESSION;
        let root = mj_core::config::DataLayout::current()
            .root()
            .join("workers")
            .join(id);
        let checkout = root.join("origin").join(".mj/clones").join(id);
        std::fs::create_dir_all(&checkout).unwrap();
        let session = controller.state.sessions.get_mut(id).unwrap();
        session.project_directory = Some(checkout.clone());
        session.managed_worktree = Some(Box::new(mj_core::state::ManagedWorktree {
            source_repository: root.join("origin"),
            source_project_directory: root.join("origin"),
            worktree_root: checkout,
            branch: "main".into(),
            base_commit: None,
            kind: mj_core::state::ManagedCheckoutKind::Clone,
            target: mj_core::state::ManagedWorktreeTarget::Local,
        }));
        mj_controller::database::save_lifecycle_session(session).unwrap();
        let mut operation = source_recovery_operation(session);
        operation.error = Some("source temporarily unreachable".into());
        mj_controller::database::save_move_operation(&operation).unwrap();
        wire::write(&root, wire::ACCEPTED, &"suspend-operation".to_owned()).unwrap();
        controller.config.save().unwrap();
        let state = RuntimeState::move_test_runtime(controller, channels.control.clone());
        state.arm_source_stop_recovery(id, &operation.operation_id, true);
        if mode == "cancel" {
            assert!(matches!(
                state.cancel_lifecycle_or_dormant_move(id).await.unwrap(),
                CancelLifecycleOutcome::StartedDormantCancel
            ));
        }
        tokio::time::timeout(Duration::from_secs(20), async {
            loop {
                let op = mj_controller::database::load_move_operation(id)
                    .unwrap()
                    .unwrap();
                let session = mj_controller::database::read_durable_session_record(id)
                    .unwrap()
                    .unwrap();
                if session.state == SessionState::Running && !op.is_active() {
                    assert_eq!(
                        op.phase,
                        if mode == "cancel" {
                            MovePhase::Cancelled
                        } else {
                            MovePhase::Failed
                        }
                    );
                    if mode == "cancel" {
                        assert!(op.is_resolved());
                    }
                    assert!(!root.join(wire::ACCEPTED).exists());
                    break;
                }
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
        })
        .await
        .expect("live daemon must reconcile source stop");
        channels.shutdown.shutdown().await.unwrap();
    }

    fn entry(
        state: &RuntimeState,
        session_id: &str,
    ) -> Option<(Option<u64>, u32, Option<tokio::time::Instant>)> {
        state
            .fenced_move_recovery
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .get(session_id)
            .map(|entry| {
                (
                    entry.last_admitted_generation,
                    entry.consecutive_failures,
                    entry.next_allowed_at,
                )
            })
    }

    async fn wait_for_failures(state: &RuntimeState, session_id: &str, count: u32) {
        let deadline = std::time::Instant::now() + Duration::from_secs(5);
        loop {
            let (_, failures, _) = entry(state, session_id).unwrap_or((None, 0, None));
            if failures >= count {
                return;
            }
            assert!(
                std::time::Instant::now() < deadline,
                "recovery never recorded {count} failed attempts"
            );
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
    }

    /// One automatic attempt per fresh connection. The same generation does
    /// not retry (a returned lease republishes the same connection), a new
    /// generation does, and consecutive failures back off.
    #[test]
    fn fenced_move_recovery_dedups_per_connection_and_backs_off() {
        if !isolated("fenced_move_recovery_dedups_per_connection_and_backs_off") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        save_fenced_move(MovePhase::Failed, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            assert!(
                state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(7), false, None)
                    .await
                    .unwrap()
            );
            assert_eq!(
                entry(&state, LATCH_RELAY_SESSION).unwrap().0,
                Some(7),
                "an admitted attempt records the fresh connection"
            );
            wait_for_failures(&state, LATCH_RELAY_SESSION, 1).await;
            let (_, _, next_allowed_at) = entry(&state, LATCH_RELAY_SESSION).unwrap();
            assert!(next_allowed_at.is_some(), "a failed attempt backs off");

            // The returned-lease view republishes the same connection.
            assert!(
                !state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(7), false, None)
                    .await
                    .unwrap()
            );
            tokio::time::sleep(Duration::from_millis(50)).await;
            let (_, failures, _) = entry(&state, LATCH_RELAY_SESSION).unwrap();
            assert_eq!(failures, 1, "one connection consumes one attempt");

            // A reconnect during the backoff does not bypass it.
            assert!(
                !state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(8), false, None)
                    .await
                    .unwrap()
            );
            tokio::time::sleep(Duration::from_millis(50)).await;
            let (_, failures, _) = entry(&state, LATCH_RELAY_SESSION).unwrap();
            assert_eq!(failures, 1, "backoff spans reconnects");

            // After the backoff a fresh connection retries once, either from
            // the explicit call or from the wakeup it armed.
            let (_, _, next_allowed_at) = entry(&state, LATCH_RELAY_SESSION).unwrap();
            tokio::time::sleep_until(next_allowed_at.unwrap() + Duration::from_millis(10)).await;
            let _ = state
                .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(8), false, None)
                .await;
            wait_for_failures(&state, LATCH_RELAY_SESSION, 2).await;
            assert_eq!(
                entry(&state, LATCH_RELAY_SESSION).unwrap().0,
                Some(8),
                "the retry records the connection that consumed it"
            );
        });
    }

    /// A refused admission (another lifecycle owns the session) must not
    /// consume the connection's one automatic attempt.
    #[test]
    fn refused_recovery_admission_does_not_burn_the_connection() {
        if !isolated("refused_recovery_admission_does_not_burn_the_connection") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        save_fenced_move(MovePhase::Failed, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            let release = Arc::new(tokio::sync::Notify::new());
            let held = release.clone();
            let watch = state
                .admit_lifecycle(
                    LATCH_RELAY_SESSION.to_owned(),
                    LifecycleKind::Move,
                    super::super::lifecycle::LifecycleStart {
                        origin: super::super::lifecycle::LifecycleOrigin::Automatic,
                        resume_workspace_id: None,
                        request_key: Some("held-test-lifecycle".into()),
                        control: None,
                        phase: LifecyclePhase::Executing,
                        move_operation_id: Some("another-operation".into()),
                        deferrable_admission: None,
                        holds_through_drain: false,
                    },
                    move |_state, _session, _control, _admission| async move {
                        held.notified().await;
                        Ok(DaemonLifecycleResult::Done)
                    },
                )
                .await
                .unwrap();
            assert!(
                !state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(9), false, None)
                    .await
                    .unwrap()
            );
            assert_eq!(
                entry(&state, LATCH_RELAY_SESSION).and_then(|entry| entry.0),
                None,
                "a refused admission records no connection"
            );
            release.notify_one();
            let channel = watch.clone();
            let _ = RuntimeState::wait_lifecycle_result(watch).await;
            state.remove_completed_lifecycle(&channel);

            assert!(
                state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(9), false, None)
                    .await
                    .unwrap()
            );
            assert_eq!(
                entry(&state, LATCH_RELAY_SESSION).unwrap().0,
                Some(9),
                "the same connection is still eligible after the refusal"
            );
            wait_for_failures(&state, LATCH_RELAY_SESSION, 1).await;
        });
    }

    /// A handoff that refuses a recovery attempt must not strand the fence.
    /// The refused connection is remembered and retried when admission
    /// reopens, without waiting for another relay view update.
    #[test]
    fn draining_refusal_retries_recovery_when_the_gate_reopens() {
        if !isolated("draining_refusal_retries_recovery_when_the_gate_reopens") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        save_fenced_move(MovePhase::Failed, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            mj_controller::upgrade::gate().begin_draining();
            assert!(
                !state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(11), false, None)
                    .await
                    .unwrap(),
                "a draining gate refuses the automatic attempt"
            );
            {
                let entries = state
                    .fenced_move_recovery
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner);
                let entry = entries.get(LATCH_RELAY_SESSION).unwrap();
                assert_eq!(
                    entry.last_admitted_generation, None,
                    "a refused attempt is never recorded as consumed"
                );
                assert_eq!(
                    entry.pending_generation,
                    Some(11),
                    "the refused connection is remembered"
                );
                assert!(entry.wakeup_armed, "the reopened gate must wake it");
            }
            mj_controller::upgrade::gate().expire_drain_for_test();
            // No further view update arrives; only the armed wakeup retries.
            wait_for_failures(&state, LATCH_RELAY_SESSION, 1).await;
            assert_eq!(
                entry(&state, LATCH_RELAY_SESSION).unwrap().0,
                Some(11),
                "the wakeup retries the same eligible connection"
            );
        });
    }

    /// A person's dormant cancel must report a refused forced recovery
    /// instead of claiming that the Move is being cancelled.
    #[test]
    fn dormant_cancel_reports_a_refused_forced_recovery() {
        if !isolated("dormant_cancel_reports_a_refused_forced_recovery") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        save_fenced_move(MovePhase::Restoring, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        // A draining handoff refuses deferrable admission immediately.
        mj_controller::upgrade::gate().begin_draining();
        let error = runtime
            .block_on(async {
                state
                    .cancel_lifecycle_or_dormant_move(LATCH_RELAY_SESSION)
                    .await
            })
            .unwrap_err();
        assert!(
            format!("{error:#}").contains("handoff"),
            "a refused forced recovery must be reported: {error:#}"
        );
        assert!(
            state
                .owner()
                .lifecycle
                .get(LATCH_RELAY_SESSION)
                .is_none_or(|active| !active.is_running()),
            "nothing ran after the refused admission"
        );
    }

    /// Daemon startup admits an inactive fenced row so its controller can
    /// settle the fence. It used to skip every `Failed`/`Cancelled` row.
    #[test]
    fn startup_recovery_admits_an_inactive_fenced_move() {
        if !isolated("startup_recovery_admits_an_inactive_fenced_move") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let operation = save_fenced_move(MovePhase::Failed, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            let owners = state
                .recover_moves(vec![operation], &BTreeSet::new(), &BTreeSet::new())
                .await
                .unwrap();
            assert!(
                owners.moves.contains(LATCH_RELAY_SESSION),
                "an inactive fenced Move is still the controller's to settle"
            );
        });
    }

    /// An explicit dormant cancel starts controller recovery. A
    /// `DispatchReleased` row finishes rather than cancelling, and says so.
    #[test]
    fn dormant_cancel_starts_recovery_and_reports_dispatch_completion() {
        if !isolated("dormant_cancel_starts_recovery_and_reports_dispatch_completion") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let operation = save_fenced_move(MovePhase::Restoring, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            assert_eq!(
                state
                    .cancel_lifecycle_or_dormant_move(LATCH_RELAY_SESSION)
                    .await
                    .unwrap(),
                CancelLifecycleOutcome::StartedDormantCancel
            );
            let mut saved = mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                .unwrap()
                .unwrap();
            for _ in 0..100 {
                if saved.cancellation_requested {
                    break;
                }
                tokio::time::sleep(Duration::from_millis(10)).await;
                saved = mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
            }
            assert!(
                saved.cancellation_requested,
                "the dormant cancel records its durable intent first"
            );
            wait_for_failures(&state, LATCH_RELAY_SESSION, 1).await;

            // A completed dispatch release means the Move is finishing.
            let mut released = saved;
            released.phase = MovePhase::DispatchReleased;
            released.queue_admission_started = true;
            mj_controller::database::save_move_operation(&released).unwrap();
            state.clear_fenced_move_recovery(LATCH_RELAY_SESSION);
            assert_eq!(
                state
                    .cancel_lifecycle_or_dormant_move(LATCH_RELAY_SESSION)
                    .await
                    .unwrap(),
                CancelLifecycleOutcome::CompletingDispatchReleased
            );
            let notices = state
                .notices
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
                .iter()
                .map(|notice| notice.notice.text.clone())
                .collect::<Vec<_>>();
            assert!(
                notices
                    .iter()
                    .any(|text| text.contains("completing rather than cancelling")),
                "{notices:?}"
            );
            wait_for_failures(&state, LATCH_RELAY_SESSION, 1).await;
        });
        // Nothing owns a session with no Move row.
        mj_controller::database::delete_move_operation(LATCH_RELAY_SESSION).unwrap();
        tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap()
            .block_on(async {
                assert_eq!(
                    state
                        .cancel_lifecycle_or_dormant_move(LATCH_RELAY_SESSION)
                        .await
                        .unwrap(),
                    CancelLifecycleOutcome::NotRunning
                );
            });
        let _ = operation;
    }

    /// A recovery completion that arrives after a newer Move replaced the
    /// session must not clear the newer Move's attempt state.
    #[test]
    fn stale_recovery_completion_leaves_a_newer_moves_state_alone() {
        if !isolated("stale_recovery_completion_leaves_a_newer_moves_state_alone") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let operation = save_fenced_move(MovePhase::Failed, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        // A newer Move installed its own attempt and backoff after the row
        // this completion belongs to was replaced.
        let mut newer = operation.clone();
        newer.operation_id = "move-newer".into();
        newer.phase = MovePhase::Completed;
        {
            let mut entries = state
                .fenced_move_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            let mut entry = FencedMoveRecoveryState::new(&newer);
            entry.consecutive_failures = 2;
            entry.next_allowed_at = Some(tokio::time::Instant::now() + Duration::from_secs(30));
            entries.insert(LATCH_RELAY_SESSION.to_owned(), entry);
        }
        state.finish_fenced_move_recovery(
            LATCH_RELAY_SESSION,
            &operation.operation_id,
            false,
            false,
        );
        {
            let entries = state
                .fenced_move_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner);
            let entry = entries
                .get(LATCH_RELAY_SESSION)
                .expect("a stale completion leaves the newer Move's state");
            assert_eq!(entry.operation_id, "move-newer");
            assert_eq!(
                entry.consecutive_failures, 2,
                "a stale completion does not bump the newer Move's failures"
            );
            assert!(
                entry.next_allowed_at.is_some(),
                "a stale completion does not clear the newer Move's backoff"
            );
        }
        // The owning Move's completion still clears its own state.
        state.finish_fenced_move_recovery(LATCH_RELAY_SESSION, "move-newer", true, false);
        assert!(
            state
                .fenced_move_recovery
                .lock()
                .unwrap_or_else(PoisonError::into_inner)
                .get(LATCH_RELAY_SESSION)
                .is_none()
        );
    }

    /// A generic cancel of a running Resume must not mark a dormant fenced
    /// Move for cancellation; that side effect would make the next recovery
    /// cancel a Move nobody asked to cancel.
    #[test]
    fn cancelling_a_resume_leaves_a_dormant_move_uncancelled() {
        if !isolated("cancelling_a_resume_leaves_a_dormant_move_uncancelled") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        save_fenced_move(MovePhase::Failed, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            let release = Arc::new(tokio::sync::Notify::new());
            let held = release.clone();
            let watch = state
                .admit_lifecycle(
                    LATCH_RELAY_SESSION.to_owned(),
                    LifecycleKind::Resume,
                    super::super::lifecycle::LifecycleStart {
                        origin: super::super::lifecycle::LifecycleOrigin::Automatic,
                        resume_workspace_id: None,
                        request_key: Some("held-resume-cancel".into()),
                        control: None,
                        phase: LifecyclePhase::Executing,
                        move_operation_id: None,
                        deferrable_admission: None,
                        holds_through_drain: false,
                    },
                    move |_state, _session, _control, _admission| async move {
                        held.notified().await;
                        Ok(DaemonLifecycleResult::Done)
                    },
                )
                .await
                .unwrap();
            assert_eq!(
                state
                    .cancel_lifecycle_or_dormant_move(LATCH_RELAY_SESSION)
                    .await
                    .unwrap(),
                CancelLifecycleOutcome::CancelledActive
            );
            assert!(
                !mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap()
                    .cancellation_requested,
                "the dormant Move is not this cancel's target"
            );
            release.notify_one();
            let channel = watch.clone();
            let _ = RuntimeState::wait_lifecycle_result(watch).await;
            state.remove_completed_lifecycle(&channel);
        });
    }

    fn recovery_state(
        state: &RuntimeState,
        session_id: &str,
    ) -> Option<super::FencedMoveRecoveryState> {
        state
            .fenced_move_recovery
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .get(session_id)
            .cloned()
    }

    /// `mj move --cancel` must not cancel a Resume that owns the session just
    /// because the caller asked for a Move.
    #[test]
    fn move_cancel_leaves_an_unrelated_lifecycle_running() {
        if !isolated("move_cancel_leaves_an_unrelated_lifecycle_running") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            let release = Arc::new(tokio::sync::Notify::new());
            let held = release.clone();
            let watch = state
                .admit_lifecycle(
                    LATCH_RELAY_SESSION.to_owned(),
                    LifecycleKind::Resume,
                    super::super::lifecycle::LifecycleStart {
                        origin: super::super::lifecycle::LifecycleOrigin::Automatic,
                        resume_workspace_id: None,
                        request_key: Some("held-resume".into()),
                        control: None,
                        phase: LifecyclePhase::Executing,
                        move_operation_id: None,
                        deferrable_admission: None,
                        holds_through_drain: false,
                    },
                    move |_state, _session, _control, _admission| async move {
                        held.notified().await;
                        Ok(DaemonLifecycleResult::Done)
                    },
                )
                .await
                .unwrap();
            let error = state
                .cancel_move_lifecycle(LATCH_RELAY_SESSION, None)
                .await
                .unwrap_err();
            assert!(
                format!("{error:#}").contains("another lifecycle operation"),
                "{error:#}"
            );
            {
                let owner = state.owner();
                let active = owner
                    .lifecycle
                    .get(LATCH_RELAY_SESSION)
                    .expect("the Resume stays registered");
                assert!(active.is_running());
                assert!(!active.control.cancel_accepted());
            }
            assert!(
                mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .is_none(),
                "an unrelated lifecycle leaves no Move row behind"
            );
            release.notify_one();
            let channel = watch.clone();
            let _ = RuntimeState::wait_lifecycle_result(watch).await;
            state.remove_completed_lifecycle(&channel);
        });
    }

    /// A stale operation id must not cancel the newer running Move.
    #[test]
    fn move_cancel_refuses_a_stale_running_move() {
        if !isolated("move_cancel_refuses_a_stale_running_move") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut operation = save_fenced_move(MovePhase::Failed, false);
        operation.operation_id = "move-new".into();
        mj_controller::database::save_move_operation(&operation).unwrap();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            let release = Arc::new(tokio::sync::Notify::new());
            let held = release.clone();
            let watch = state
                .admit_lifecycle(
                    LATCH_RELAY_SESSION.to_owned(),
                    LifecycleKind::Move,
                    super::super::lifecycle::LifecycleStart {
                        origin: super::super::lifecycle::LifecycleOrigin::Automatic,
                        resume_workspace_id: None,
                        request_key: Some("held-new-move".into()),
                        control: None,
                        phase: LifecyclePhase::Executing,
                        move_operation_id: Some("move-new".into()),
                        deferrable_admission: None,
                        holds_through_drain: false,
                    },
                    move |_state, _session, _control, _admission| async move {
                        held.notified().await;
                        Ok(DaemonLifecycleResult::Done)
                    },
                )
                .await
                .unwrap();
            let error = state
                .cancel_move_lifecycle(LATCH_RELAY_SESSION, Some("move-old"))
                .await
                .unwrap_err();
            assert!(
                format!("{error:#}").contains("no longer the running Move"),
                "{error:#}"
            );
            {
                let owner = state.owner();
                let active = owner
                    .lifecycle
                    .get(LATCH_RELAY_SESSION)
                    .expect("the newer Move stays registered");
                assert!(active.is_running());
                assert!(!active.control.cancel_accepted());
            }
            let saved = mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                .unwrap()
                .unwrap();
            assert_eq!(saved.operation_id, "move-new");
            assert!(!saved.cancellation_requested);
            release.notify_one();
            let channel = watch.clone();
            let _ = RuntimeState::wait_lifecycle_result(watch).await;
            state.remove_completed_lifecycle(&channel);
        });
    }

    /// A stale operation id must not touch the newer dormant Move either.
    #[test]
    fn move_cancel_refuses_a_stale_dormant_move() {
        if !isolated("move_cancel_refuses_a_stale_dormant_move") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut operation = save_fenced_move(MovePhase::Failed, false);
        operation.operation_id = "move-new".into();
        mj_controller::database::save_move_operation(&operation).unwrap();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            let error = state
                .cancel_move_lifecycle(LATCH_RELAY_SESSION, Some("move-old"))
                .await
                .unwrap_err();
            assert!(
                format!("{error:#}").contains("no longer current"),
                "{error:#}"
            );
            let saved = mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                .unwrap()
                .unwrap();
            assert_eq!(saved.operation_id, "move-new");
            assert!(!saved.cancellation_requested);
            assert!(
                state
                    .owner()
                    .lifecycle
                    .get(LATCH_RELAY_SESSION)
                    .is_none_or(|active| !active.is_running()),
                "a stale cancel starts no recovery lifecycle"
            );
            assert!(
                recovery_state(&state, LATCH_RELAY_SESSION).is_none(),
                "a stale cancel records no recovery attempt"
            );

            // The current operation is the one that may be cancelled.
            assert_eq!(
                state
                    .cancel_move_lifecycle(LATCH_RELAY_SESSION, Some("move-new"))
                    .await
                    .unwrap(),
                CancelLifecycleOutcome::StartedDormantCancel
            );
            wait_for_failures(&state, LATCH_RELAY_SESSION, 1).await;
        });
    }

    /// A fresh connection that arrives during the backoff must not be lost: a
    /// timer wakes recovery at the deadline even if the relay stays quiet.
    #[test]
    fn fenced_recovery_wakes_at_the_backoff_deadline() {
        if !isolated("fenced_recovery_wakes_at_the_backoff_deadline") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        save_fenced_move(MovePhase::Failed, false);
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            assert!(
                state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(1), false, None)
                    .await
                    .unwrap()
            );
            wait_for_failures(&state, LATCH_RELAY_SESSION, 1).await;
            assert!(
                entry(&state, LATCH_RELAY_SESSION).unwrap().2.is_some(),
                "the failed attempt backed off"
            );

            // A fresh connection arrives inside the backoff. It is remembered,
            // one timer is armed, and the feed's synchronous check coalesces
            // further updates for the same connection.
            assert!(
                !state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(2), false, None)
                    .await
                    .unwrap()
            );
            let recovery = recovery_state(&state, LATCH_RELAY_SESSION).unwrap();
            assert_eq!(recovery.pending_generation, Some(2));
            assert!(recovery.wakeup_armed);
            assert!(
                !state.has_fenced_in_place_move(LATCH_RELAY_SESSION, 2),
                "a deferred connection schedules no further task"
            );
            assert!(
                !state
                    .maybe_recover_fenced_in_place_move(LATCH_RELAY_SESSION, Some(2), false, None)
                    .await
                    .unwrap()
            );
            assert!(
                recovery_state(&state, LATCH_RELAY_SESSION)
                    .unwrap()
                    .wakeup_armed,
                "a duplicate update does not arm a second timer"
            );

            // No further daemon update: the armed timer retries at the
            // deadline and the Move recovery lifecycle runs.
            wait_for_failures(&state, LATCH_RELAY_SESSION, 2).await;
            assert_eq!(
                entry(&state, LATCH_RELAY_SESSION).unwrap().0,
                Some(2),
                "the pending connection consumed the automatic retry"
            );
        });
    }

    /// A forced recovery pinned to an old Move must not touch or admit a
    /// newer fenced Move that took its place.
    #[test]
    fn forced_recovery_refuses_a_stale_move_operation() {
        if !isolated("forced_recovery_refuses_a_stale_move_operation") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut operation = save_fenced_move(MovePhase::Failed, false);
        operation.operation_id = "move-new".into();
        mj_controller::database::save_move_operation(&operation).unwrap();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            {
                let mut entries = state
                    .fenced_move_recovery
                    .lock()
                    .unwrap_or_else(PoisonError::into_inner);
                let mut entry = super::FencedMoveRecoveryState::new(&operation);
                entry.last_admitted_generation = Some(9);
                entries.insert(LATCH_RELAY_SESSION.to_owned(), entry);
            }
            let error = state
                .maybe_recover_fenced_in_place_move(
                    LATCH_RELAY_SESSION,
                    None,
                    true,
                    Some("move-old"),
                )
                .await
                .unwrap_err();
            assert!(
                format!("{error:#}").contains("no longer current"),
                "{error:#}"
            );
            let preserved = recovery_state(&state, LATCH_RELAY_SESSION)
                .expect("the newer Move keeps its recovery state");
            assert_eq!(preserved.operation_id, "move-new");
            assert_eq!(preserved.last_admitted_generation, Some(9));
            assert!(
                state
                    .owner()
                    .lifecycle
                    .get(LATCH_RELAY_SESSION)
                    .is_none_or(|active| !active.is_running()),
                "a stale forced recovery admits nothing"
            );
            let saved = mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                .unwrap()
                .unwrap();
            assert_eq!(saved.operation_id, "move-new");
            assert!(!saved.cancellation_requested);
        });
    }

    /// An omitted-ID cancel is bound to the Move it decided on. A running Move
    /// that replaced the stored row must not be the one it cancels.
    #[test]
    fn cancel_move_without_an_id_binds_to_the_move_it_saw() {
        if !isolated("cancel_move_without_an_id_binds_to_the_move_it_saw") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut stored = save_fenced_move(MovePhase::Failed, false);
        stored.operation_id = "move-old".into();
        mj_controller::database::save_move_operation(&stored).unwrap();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        let (state, _upgrades, _channels) = runtime.block_on(async { failing_runtime() });
        runtime.block_on(async {
            let release = Arc::new(tokio::sync::Notify::new());
            let held = release.clone();
            let watch = state
                .admit_lifecycle(
                    LATCH_RELAY_SESSION.to_owned(),
                    LifecycleKind::Move,
                    super::super::lifecycle::LifecycleStart {
                        origin: super::super::lifecycle::LifecycleOrigin::Automatic,
                        resume_workspace_id: None,
                        request_key: Some("held-move-b".into()),
                        control: None,
                        phase: LifecyclePhase::Executing,
                        move_operation_id: Some("move-new".into()),
                        deferrable_admission: None,
                        holds_through_drain: false,
                    },
                    move |_state, _session, _control, _admission| async move {
                        held.notified().await;
                        Ok(DaemonLifecycleResult::Done)
                    },
                )
                .await
                .unwrap();
            // An omitted ID binds to the running Move, not the older stored row.
            assert_eq!(
                state
                    .cancel_move_lifecycle(LATCH_RELAY_SESSION, None)
                    .await
                    .unwrap(),
                CancelLifecycleOutcome::CancelledActive
            );
            {
                let owner = state.owner();
                let active = owner
                    .lifecycle
                    .get(LATCH_RELAY_SESSION)
                    .expect("the newer Move stays registered");
                assert!(active.is_running());
                assert!(active.control.cancel_accepted());
            }
            assert!(
                !mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap()
                    .cancellation_requested,
                "the omitted-ID cancel must not touch the older stored Move"
            );
            release.notify_one();
            let channel = watch.clone();
            let _ = RuntimeState::wait_lifecycle_result(watch).await;
            state.remove_completed_lifecycle(&channel);
        });

        // A pinned dormant cancel refuses a replacement stored row.
        let mut replacement = save_fenced_move(MovePhase::Failed, false);
        replacement.operation_id = "move-new".into();
        mj_controller::database::save_move_operation(&replacement).unwrap();
        runtime.block_on(async {
            let error = state
                .cancel_move_lifecycle(LATCH_RELAY_SESSION, Some("move-old"))
                .await
                .unwrap_err();
            assert!(
                format!("{error:#}").contains("no longer current"),
                "{error:#}"
            );
            assert!(
                !mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap()
                    .cancellation_requested,
                "a pinned cancel must not mark the replacement"
            );
        });

        // A pinned running cancel refuses a Move that took the session over.
        let mut stored = save_fenced_move(MovePhase::Failed, false);
        stored.operation_id = "move-old".into();
        mj_controller::database::save_move_operation(&stored).unwrap();
        runtime.block_on(async {
            let release = Arc::new(tokio::sync::Notify::new());
            let held = release.clone();
            let watch = state
                .admit_lifecycle(
                    LATCH_RELAY_SESSION.to_owned(),
                    LifecycleKind::Move,
                    super::super::lifecycle::LifecycleStart {
                        origin: super::super::lifecycle::LifecycleOrigin::Automatic,
                        resume_workspace_id: None,
                        request_key: Some("held-move-c".into()),
                        control: None,
                        phase: LifecyclePhase::Executing,
                        move_operation_id: Some("move-new".into()),
                        deferrable_admission: None,
                        holds_through_drain: false,
                    },
                    move |_state, _session, _control, _admission| async move {
                        held.notified().await;
                        Ok(DaemonLifecycleResult::Done)
                    },
                )
                .await
                .unwrap();
            let error = state
                .cancel_move_lifecycle(LATCH_RELAY_SESSION, Some("move-old"))
                .await
                .unwrap_err();
            assert!(
                format!("{error:#}").contains("no longer the running Move"),
                "{error:#}"
            );
            {
                let owner = state.owner();
                let active = owner
                    .lifecycle
                    .get(LATCH_RELAY_SESSION)
                    .expect("the replacement Move stays registered");
                assert!(active.is_running());
                assert!(!active.control.cancel_accepted());
            }
            release.notify_one();
            let channel = watch.clone();
            let _ = RuntimeState::wait_lifecycle_result(watch).await;
            state.remove_completed_lifecycle(&channel);
        });

        mj_controller::database::delete_move_operation(LATCH_RELAY_SESSION).unwrap();
        runtime.block_on(async {
            assert_eq!(
                state
                    .cancel_move_lifecycle(LATCH_RELAY_SESSION, None)
                    .await
                    .unwrap(),
                CancelLifecycleOutcome::NotRunning,
                "nothing was running or stored, so nothing may be cancelled"
            );
        });
    }

    /// A dormant fenced `Failed` in-place Move still owns the worker's hold:
    /// cancelling it must record the request, run recovery, and settle the row
    /// as `Cancelled` without a Move failure error.
    #[test]
    fn dormant_fenced_failed_move_cancel_settles_cancelled() {
        if !isolated("dormant_fenced_failed_move_cancel_settles_cancelled") {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let fixture = in_place_fixture(HarnessKind::Claude, HarnessKind::Claude);
        let relay_root = mj_worker::stand_in_relay::seed_source_relay(&fixture.worker_root);
        let store_id =
            mj_worker::relay::DurableRelay::open(&relay_root, LATCH_RELAY_SESSION, "1.0.0")
                .unwrap()
                .operational_state()
                .store_id
                .unwrap();
        let mut operation = in_place_operation(&fixture.controller, IN_PLACE_DESTINATION_PROFILE);
        operation.phase = MovePhase::Failed;
        operation.in_place_state.fence_dispatch(store_id);
        operation.queue_admission_started = false;
        mj_controller::database::save_move_operation(&operation).unwrap();
        let runtime = tokio::runtime::Builder::new_current_thread()
            .enable_all()
            .build()
            .unwrap();
        runtime.block_on(async {
            let channels = mj_controller::session_manager::spawn_session_manager().unwrap();
            let mut target = mj_controller::controller::checkpoint::stand_in::latch_relay_target(
                &relay_root,
                None,
                mj_controller::controller::checkpoint::stand_in::ReleaseSupport::Supported,
                false,
            );
            target.spec.env.insert(
                mj_core::test_hooks::latch_relay::LATCH_RELAY_MAX_PROTOCOL.into(),
                mj_core::relay::RELAY_PROTOCOL_VERSION.to_string(),
            );
            channels.targets.send(vec![target]).unwrap();
            channels
                .control
                .wait_for_session(LATCH_RELAY_SESSION, std::time::Duration::from_secs(10))
                .await
                .unwrap();
            let recovery = channels.control.session_gate.clone();
            let upgrades = crate::worker_upgrade::WorkerUpgradeCoordinator::spawn(
                channels.control.clone(),
                &recovery,
            );
            let mut state = RuntimeState::new_with_controller_loader(
                channels.control.clone(),
                Controller::load().unwrap(),
                recovery,
                upgrades.observer(),
                Vec::new(),
                Controller::load,
            );
            state.committed = Some(mj_controller::database::subscribe_committed_state().unwrap());
            let state = Arc::new(state);
            assert_eq!(
                state
                    .cancel_move_lifecycle(LATCH_RELAY_SESSION, None)
                    .await
                    .unwrap(),
                CancelLifecycleOutcome::StartedDormantCancel
            );
            let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(10);
            loop {
                let saved = mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                    .unwrap()
                    .unwrap();
                if saved.is_resolved() {
                    break;
                }
                assert!(
                    tokio::time::Instant::now() < deadline,
                    "dormant cancel did not settle: {saved:?}"
                );
                tokio::time::sleep(std::time::Duration::from_millis(25)).await;
            }
            let settled = mj_controller::database::load_move_operation(LATCH_RELAY_SESSION)
                .unwrap()
                .unwrap();
            assert_eq!(settled.phase, MovePhase::Cancelled);
            assert!(settled.cancellation_requested);
            // A successful cancellation may record its cancellation notice,
            // but never the Move's failure.
            assert!(
                settled
                    .error
                    .as_deref()
                    .is_none_or(|error| !error.starts_with(mj_core::state::MOVE_FAILURE_PREFIX)),
                "{:?}",
                settled.error
            );
            assert!(!settled.in_place_state.is_fenced());
            let session = mj_controller::database::load_session_record(LATCH_RELAY_SESSION)
                .unwrap()
                .unwrap();
            // A successful cancellation may publish a cancellation notice, but
            // it must not leave the Move's failure on the session.
            assert!(
                session
                    .last_error
                    .as_deref()
                    .is_none_or(|error| !error.starts_with(mj_core::state::MOVE_FAILURE_PREFIX)),
                "{:?}",
                session.last_error
            );
            channels.shutdown.shutdown().await.unwrap();
        });
    }
}
