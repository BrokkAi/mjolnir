use super::*;
use mj_core::activity::WorkerReplacement;

/// Derived worker facts, rebuilt on attachment. Records and configuration are
/// read afresh when retrying work after gate contention or a policy deadline.
pub(super) struct BackgroundPolicyState {
    quiet: bool,
    worker_build: Option<String>,
    /// Why the worker is not replaceable while the session is otherwise idle;
    /// empty otherwise. Kept to log a change once, not on every view.
    idle_replacement_blockers: Vec<&'static str>,
}

impl RuntimeState {
    pub(super) fn removed_host_observations(&self) -> Vec<(String, String)> {
        let owner = self.owner();
        let controller = owner.controller();
        controller
            .state
            .sessions
            .values()
            .filter(|session| {
                matches!(
                    session.state,
                    SessionState::Running | SessionState::Disconnected
                ) && !owner.lifecycle.get(&session.id).is_some_and(|active| {
                    active.is_running()
                        || (active.kind == LifecycleKind::UpgradeContainer
                            && active.restart_intent.is_some())
                }) && mj_controller::controller::environment::placement_no_longer_configured(
                    session.target.as_deref(),
                    &session.target_template_id,
                    session.machine_id.as_ref(),
                    &controller.config,
                )
            })
            .map(|session| (session.id.clone(), session.updated_at.clone()))
            .collect::<Vec<_>>()
    }
    fn observe_background_policy(
        &self,
        session: &SessionRecord,
        config: &mj_core::snapshot_map::SharedSnapshot<Config>,
        policy: &BackgroundPolicyState,
    ) {
        if policy.quiet {
            self.worker_upgrade_observer
                .observe(WorkerUpgradeObservation {
                    session: session.clone(),
                    config: config.clone(),
                    worker_build: policy.worker_build.clone(),
                    quiet: true,
                });
        }
    }

    /// Quiet workers need no new view to retry a skipped or delayed operation.
    /// This only queues observations; coordinators perform the actual I/O.
    pub(super) fn refresh_background_policies(&self) {
        let mut owner = self.owner();
        let records = owner.controller().state.sessions.clone();
        // The owner's shared snapshot: no copy of the configuration per refresh.
        let config = owner.config_snapshot.clone();
        owner.background_policies.retain(|session_id, policy| {
            let Some(session) = records
                .get(session_id)
                .filter(|session| session.state.has_live_worker())
            else {
                return false;
            };
            self.observe_background_policy(session, &config, policy);
            true
        });
    }

    pub async fn reload_controller(&self) -> Result<()> {
        // Serialize installs so an earlier phone publication cannot overwrite
        // a later completed lifecycle with the controller snapshot it loaded.
        let mut inactivity = self.config_mutation.lock().await;
        let ack = if self.committed.is_some() {
            let config = mj_core::runtime::spawn_blocking(Config::load)
                .await
                .context("daemon configuration reader panicked")??;
            self.configure_inactivity(&mut inactivity, config.advanced.auto_afk_minutes);
            let mut owner = self.owner();
            owner
                .install_config(config)
                .or_else(|| owner.role_sync_barrier())
        } else {
            let controller_loader = self.controller_loader;
            let controller = mj_core::runtime::spawn_blocking(controller_loader)
                .await
                .context("daemon controller loader panicked")??;
            self.configure_inactivity(&mut inactivity, controller.config.advanced.auto_afk_minutes);
            let mut owner = self.owner();
            owner
                .install_controller(controller)
                .or_else(|| owner.role_sync_barrier())
        };
        drop(inactivity);
        if let Some(ack) = ack {
            match ack.await {
                Ok(Ok(())) => {}
                Ok(Err(error)) => tracing::warn!(%error, "role assignment sync failed"),
                Err(_) => tracing::warn!("role assignment sync acknowledgement lost"),
            }
        }
        self.publish_revision();
        Ok(())
    }

    /// Definitive missing-target evidence belongs to the daemon, including
    /// when no terminal is attached. Generic connection failures stay transient.
    pub(super) fn missing_target_record(
        &self,
        session_id: &str,
        view: &ManagedSessionView,
    ) -> Option<(String, String)> {
        let Some(ViewError::TargetMissing(detail)) = &view.error else {
            return None;
        };
        if view.connected {
            return None;
        }
        let controller_owner = self.owner();
        if controller_owner
            .lifecycle
            .get(session_id)
            .is_some_and(|active| {
                active.is_running()
                    || (active.kind == LifecycleKind::UpgradeContainer
                        && active.restart_intent.is_some())
            })
        {
            return None;
        }
        let controller = controller_owner.controller();
        let session = controller.state.sessions.get(session_id)?;
        if !matches!(
            session.state,
            SessionState::Running | SessionState::Disconnected
        ) {
            return None;
        }
        Some((detail.clone(), session.updated_at.clone()))
    }

    pub(super) async fn persist_missing_target(
        self: &Arc<Self>,
        session_id: &str,
        detail: String,
        observed_updated_at: String,
    ) {
        self.persist_missing_target_inner(session_id, detail, observed_updated_at, false)
            .await;
    }

    pub(super) async fn persist_removed_host(
        self: &Arc<Self>,
        session_id: &str,
        detail: String,
        observed_updated_at: String,
    ) {
        self.persist_missing_target_inner(session_id, detail, observed_updated_at, true)
            .await;
    }

    async fn persist_missing_target_inner(
        self: &Arc<Self>,
        session_id: &str,
        detail: String,
        observed_updated_at: String,
        check_removed: bool,
    ) {
        let admission = if check_removed {
            let Ok(admission) = self.session_gate.try_enter_foreground(
                session_id,
                "removed host observation",
                mj_controller::recovery_gate::LifecycleOrigin::Automatic,
            ) else {
                return;
            };
            match self.loss_affected_worker_is_attached(session_id).await {
                Ok(true) => return,
                Err(error) => {
                    tracing::warn!(%session_id, %error, "could not inspect worker attachment");
                    return;
                }
                Ok(false) => {}
            }
            Some(admission)
        } else {
            None
        };
        let mut failure_reported = false;
        let (changed, committed_at, loss) = loop {
            // This timestamp is the optimistic revision of this exact write.
            let updated_at = chrono::Utc::now().to_rfc3339_opts(chrono::SecondsFormat::Nanos, true);
            let result = blocking({
                let session_id = session_id.to_owned();
                let detail = detail.clone();
                let observed_updated_at = observed_updated_at.clone();
                let updated_at = updated_at.clone();
                move || {
                    let (loss, _guard) = if check_removed {
                        let (config, guard) = Config::load_locked()?;
                        let session =
                            mj_controller::database::read_durable_session_record(&session_id)?;
                        let Some(loss) = session.as_ref().and_then(|session| {
                            mj_controller::controller::environment::removed_placement_loss(
                                session, &config,
                            )
                        }) else {
                            return Ok((None, None));
                        };
                        (Some(loss), Some(guard))
                    } else {
                        (None, None)
                    };
                    let changed = mj_controller::database::mark_session_target_missing_if_current(
                        &session_id,
                        &detail,
                        &updated_at,
                        &observed_updated_at,
                    )?;
                    Ok((changed, loss))
                }
            })
            .await;
            match result {
                Ok((changed, loss)) => break (changed, updated_at, loss),
                Err(error) => {
                    if check_removed {
                        tracing::warn!(%session_id, %error, "removed-host observation deferred until configuration refresh");
                        return;
                    }
                    self.report_missing_target_retry(session_id, &error, &mut failure_reported);
                    tokio::time::sleep(Duration::from_secs(10)).await;
                }
            }
        };
        drop(admission);
        // Keep the committed outcome through reload retries. Rewriting would
        // now return None and lose the one-time notice or Lost cleanup.
        loop {
            match self.reload_controller().await {
                Ok(()) => break,
                Err(error) => {
                    self.report_missing_target_retry(session_id, &error, &mut failure_reported);
                    tokio::time::sleep(Duration::from_secs(10)).await;
                }
            }
        }
        let still_current = {
            let owner = self.owner();
            owner
                .controller()
                .state
                .sessions
                .get(session_id)
                .is_some_and(|session| {
                    Some(session.state) == changed && session.updated_at == committed_at
                })
        };
        if let Some(state) = changed.filter(|_| still_current) {
            // A lost session has no checkpoint and no target, so its record
            // offers nothing but Destroy. Report it once and discard it
            // instead of leaving a tombstone behind.
            if state == SessionState::Lost {
                self.discard_lost_session_with_loss(session_id.to_owned(), loss)
                    .await;
            } else {
                self.push_notice(session_id, detail);
            }
        }
    }

    fn report_missing_target_retry(
        &self,
        session_id: &str,
        error: &anyhow::Error,
        reported: &mut bool,
    ) {
        tracing::warn!(%session_id, %error, "could not persist missing worker target; retrying");
        if !*reported {
            self.push_notice(
                session_id,
                format!("Could not record missing session target: {error:#}; retrying"),
            );
            *reported = true;
        }
    }

    /// Capture durable/lifecycle ownership for reported harness failures.
    /// Current workers decide expiry; only old protocols use the actor clock.
    pub(super) fn harness_failure_record(&self, id: &str) -> Option<String> {
        let owner = self.owner();
        if owner
            .lifecycle
            .get(id)
            .is_some_and(|active| active.is_running())
            || owner.close_requested.contains(id)
        {
            return None;
        }
        let record = owner.controller().state.sessions.get(id)?;
        (record.state == SessionState::Running).then(|| record.updated_at.clone())
    }

    /// Fail one session whose harness never became usable, so it stops looking
    /// like a session a driver can wait for.
    pub(super) async fn fail_unready_session(
        &self,
        session_id: String,
        failure: mj_controller::session_manager::HarnessStartupFailure,
    ) -> Result<bool> {
        let _activity = mj_controller::upgrade::activity_unless_draining("harness failure record")?;
        if self.harness_failure_record(&session_id).as_deref()
            != Some(failure.observed_updated_at.as_str())
        {
            return Ok(false);
        }
        let cause = failure.cause();
        let observed_updated_at = failure.observed_updated_at.clone();
        tracing::warn!(%session_id, "{cause}");
        let applied = blocking({
            let session_id = session_id.clone();
            let activity = _activity.clone();
            move || {
                let _activity = activity;
                let mut controller = Controller::load()?;
                if !controller.fail_unready_session(&session_id, &cause, &observed_updated_at)? {
                    return Ok::<_, anyhow::Error>(None);
                }
                Ok(controller.state.sessions[&session_id].last_error.clone())
            }
        })
        .await;
        let Some(cause) = applied? else {
            return Ok(false);
        };
        if let Err(error) = self.reload_controller().await {
            tracing::warn!(%session_id, error = format!("{error:#}"), "could not reload state after failing an unready session");
        }
        self.push_notice(&session_id, cause);
        self.publish_revision();
        Ok(true)
    }

    pub(super) async fn publish_session(
        self: &Arc<Self>,
        session_id: String,
        view: ManagedSessionView,
    ) -> Result<()> {
        let connected = view.connected;
        let has_snapshot = view.snapshot.is_some();
        tracing::debug!(
            %session_id,
            connected,
            has_snapshot,
            "daemon received a session view"
        );
        let (recovered_failure, legacy_worker_notice) = {
            let mut owner = self.owner();
            let controller = owner.controller();
            if !controller.state.sessions.contains_key(&session_id)
                || !owner.runs_relay_actor(&session_id)
            {
                return Ok(());
            }
            // All prompt sources and harness-initiated turns reach this
            // projection publication. Compare start positions with the last
            // observed frontier, not activity: a running turn predating the
            // failure cannot retire it, nor can its completion. The window
            // retains starts even when a whole turn coalesces into one update.
            // The first attachment establishes a baseline; replay is not a
            // newly observed turn start.
            let recovered_failure = view.snapshot.as_ref().and_then(|snapshot| {
                let previous = owner.sessions.get(&session_id)?;
                previous.operational.as_ref()?;
                let start = snapshot.window.latest_turn_start_position?;
                let record = controller.state.sessions.get(&session_id)?;
                let error = record.public_error()?;
                (start > previous.projection_ordinal).then(|| error.to_owned())
            });
            let mut legacy_worker_notice = None;
            if view.connected
                && let Some(snapshot) = view.snapshot.as_ref()
                && let Some(session) = controller.state.sessions.get(&session_id)
                && session.state.has_live_worker()
            {
                let quiet = snapshot.operational.quiet();
                if !quiet.is_yes() {
                    tracing::debug!(
                        session_id = %session_id,
                        reason = quiet.reason(),
                        "session is not quiet; upgrade, checkpoint and move wait"
                    );
                }
                let facts = snapshot.operational.facts();
                let legacy = |known| {
                    mj_core::activity::legacy_antigravity_worker(session.harness_kind, known)
                };
                if !snapshot.operational.harness_preparation_failed()
                    && legacy(facts.background_work_known)
                    && !owner
                        .sessions
                        .get(&session_id)
                        .and_then(|view| view.operational.as_deref())
                        .is_some_and(|previous| legacy(previous.background_work_known))
                {
                    let recovery = if controller.state.is_subagent_session(&session_id) {
                        "Once its work is done, its parent can close it and spawn a new sub-agent on the current build.".to_owned()
                    } else {
                        format!(
                            "Once its work is done, use Suspend and then Resume in the session actions, or run `mj suspend --session {session_id}` followed by `mj resume --session {session_id}`."
                        )
                    };
                    legacy_worker_notice = Some(format!(
                        "This legacy Antigravity worker cannot track native background tasks. Automatic upgrades leave it running on this build. {recovery}"
                    ));
                }
                let replacement = WorkerReplacement::AutomaticUpgrade;
                let upgrade_quiet = snapshot
                    .operational
                    .safe_to_replace_for(session.harness_kind, replacement);
                // A busy session is not replaced, and that needs no comment.
                // An idle one that is still not replaceable would otherwise
                // be skipped without a trace (B-5).
                let idle_replacement_blockers =
                    if mj_core::activity::can_submit(&facts) && !upgrade_quiet {
                        mj_core::activity::replacement_blockers(
                            &facts,
                            session.harness_kind,
                            replacement,
                        )
                    } else {
                        Vec::new()
                    };
                if !idle_replacement_blockers.is_empty()
                    && owner
                        .background_policies
                        .get(&session_id)
                        .is_none_or(|previous| {
                            previous.idle_replacement_blockers != idle_replacement_blockers
                        })
                {
                    tracing::info!(
                        %session_id,
                        harness = ?session.harness_kind,
                        worker_build = ?snapshot.worker_build,
                        reasons = ?idle_replacement_blockers,
                        "an idle worker is not replaced"
                    );
                }
                let policy = BackgroundPolicyState {
                    idle_replacement_blockers,
                    quiet: upgrade_quiet,
                    worker_build: snapshot.worker_build.clone(),
                };
                let config = owner.config_snapshot.clone();
                self.observe_background_policy(session, &config, &policy);
                owner.background_policies.insert(session_id.clone(), policy);
            } else {
                owner.background_policies.remove(&session_id);
            }
            owner.publish_view(session_id.clone(), view);
            let profile_id = &owner.controller().state.sessions[&session_id].last_profile;
            let published = owner
                .sessions
                .get(&session_id)
                .filter(|view| view.connected);
            let operational = published.and_then(|view| view.operational.as_ref());
            let fingerprint = operational.and_then(|state| state.held_login_fingerprint.as_deref());
            let retry_intent =
                operational.and_then(|state| state.authentication_retry_intent.as_deref());
            let publication = published.zip(operational).map(|(view, _)| {
                mj_core::credentials::WorkerPublication::new(
                    fingerprint,
                    retry_intent,
                    view.projection_ordinal,
                )
            });
            // The runtime owner serializes view publication and retirement.
            // The registry serializes this observation with delivery starts.
            self.rejected_logins
                .lock()
                .expect("rejected logins poisoned")
                .observe_worker(profile_id, &session_id, publication);
            (recovered_failure, legacy_worker_notice)
        };
        if let Some(notice) = legacy_worker_notice {
            self.push_public_notice(&session_id, notice);
        }
        if let Some(recorded_error) = recovered_failure {
            let state = self.clone();
            match mj_controller::upgrade::activity("lifecycle failure clear") {
                Ok(upgrade_task) => {
                    mj_core::runtime::spawn(async move {
                        let _upgrade_task = upgrade_task;
                        state
                            .clear_recorded_lifecycle_failure(&session_id, &recorded_error)
                            .await;
                    });
                }
                Err(error) => tracing::warn!(
                    %session_id,
                    %error,
                    "could not admit lifecycle failure clear"
                ),
            }
        }
        reach_test_hook("relay_projection_before_revision_publication").await?;
        self.publish_revision();
        Ok(())
    }
}

impl RuntimeState {
    /// Persist before publishing; the mutex orders concurrent operator toggles.
    pub async fn set_operator_away(&self, away: bool) -> Result<()> {
        let mut inactivity = self.config_mutation.lock().await;
        let ids = self.persist_operator_away(away).await?;
        inactivity.reset();
        self.inactivity_changed.notify_one();
        drop(inactivity);
        self.deliver_operator_away(ids).await;
        Ok(())
    }

    // Caller holds the inactivity/config coordinator through commit.
    pub(super) async fn persist_operator_away(&self, away: bool) -> Result<Vec<String>> {
        let auto_afk_window = self.with_config(|config| {
            Duration::from_secs(u64::from(config.advanced.auto_afk_minutes) * 60)
        });
        let changed = mj_core::runtime::spawn_blocking(move || {
            mj_controller::database::set_operator_away(away, auto_afk_window)
        })
        .await
        .context("operator away database writer panicked")??;
        if !changed {
            return Ok(Vec::new());
        }
        // The committed owner is refreshed on access; bootstrap tests have no
        // committed feed and install the freshly loaded controller instead.
        if self.committed.is_none() {
            let load = self.controller_loader;
            let controller = mj_core::runtime::spawn_blocking(load).await??;
            self.owner().install_controller(controller);
        }
        self.publish_revision();
        let ids = self
            .owner()
            .sessions
            .iter()
            .filter(|(_, view)| {
                view.connected
                    && view
                        .operational
                        .as_ref()
                        .and_then(|state| state.relay_protocol_version)
                        .is_some_and(|version| {
                            version >= mj_core::relay::RELAY_OPERATOR_AWAY_PROTOCOL
                        })
            })
            .map(|(id, _)| id.clone())
            .collect::<Vec<_>>();
        Ok(ids)
    }

    pub(super) async fn deliver_operator_away(&self, ids: Vec<String>) {
        let mut deliveries = tokio::task::JoinSet::new();
        for id in ids {
            let manager = self.session_manager.clone();
            deliveries.spawn(async move {
                let delivered = tokio::time::timeout(Duration::from_secs(3), async {
                    if let Some(handle) = manager.find_session(id.clone()).await? {
                        handle.sync_now().await?;
                    }
                    Ok::<_, anyhow::Error>(())
                }).await;
                if !matches!(delivered, Ok(Ok(()))) {
                    tracing::warn!(session_id=%id, result=?delivered, "could not synchronize operator away setting; reconnect will retry");
                }
            });
        }
        while let Some(result) = deliveries.join_next().await {
            if let Err(error) = result {
                tracing::warn!(%error, "operator away delivery task failed");
            }
        }
    }
}

pub(super) fn sync_role_assignments(config: &Config) {
    let snapshot = mj_core::config::RoleAssignmentSnapshot::from_config(config);
    if let Err(error) = mj_controller::database::sync_role_assignment_snapshot(
        &snapshot,
        mj_core::clock::epoch_millis() as i64,
    ) {
        tracing::warn!(%error, "could not persist role assignments");
    }
}
