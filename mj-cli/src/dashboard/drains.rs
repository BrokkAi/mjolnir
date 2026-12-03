use super::*;

/// Operation identity and the notice already reported belong to one observation.
pub(super) struct RemoteLifecycleObservation {
    operation_id: String,
    notice: Option<String>,
}

/// Returns whether this operation supersedes an observed one for the session.
fn observe_remote_lifecycle(
    operations: &mut BTreeMap<String, RemoteLifecycleObservation>,
    dashboard: &mut DashboardState,
    lifecycle: &crate::daemon::RuntimeLifecycleView,
) -> bool {
    let previous = operations.insert(
        lifecycle.session_id.clone(),
        RemoteLifecycleObservation {
            operation_id: lifecycle.operation_id.clone(),
            notice: lifecycle.notice.clone(),
        },
    );
    let supersedes = previous
        .as_ref()
        .is_some_and(|previous| previous.operation_id != lifecycle.operation_id);
    if let Some(notice) = &lifecycle.notice
        && (supersedes
            || previous
                .as_ref()
                .is_none_or(|previous| previous.notice.as_ref() != Some(notice)))
    {
        dashboard.set_notice(notice);
    }
    supersedes
}

enum LifecycleCompletion {
    Current(Option<Box<ActiveLifecycleOperation>>),
    Superseded,
}

fn take_lifecycle_completion(
    operations: &mut BTreeMap<String, ActiveLifecycleOperation>,
    update: &DashboardLifecycleUpdate,
) -> LifecycleCompletion {
    match operations.entry(update.session_id.clone()) {
        std::collections::btree_map::Entry::Occupied(entry)
            if Arc::ptr_eq(&entry.get().cancelled, &update.operation) =>
        {
            LifecycleCompletion::Current(Some(Box::new(entry.remove())))
        }
        std::collections::btree_map::Entry::Occupied(_) => LifecycleCompletion::Superseded,
        std::collections::btree_map::Entry::Vacant(_) => LifecycleCompletion::Current(None),
    }
}

impl DashboardContext {
    pub(crate) fn cancel_background_work(&mut self) {
        self.wiki_search_task = None;
        self.wiki_sync_task = None;
        self.sessions_sync_task = None;
        self.sessions_text_task = None;
        self.usage_report.cancel();
        self.cancel_chat_open();
        self.critical_operations.cancel_all();
        self.cancel_session_preflight();
        if let Some(active) = self.active_import.as_ref() {
            active.cancelled.store(true, Ordering::Release);
        }
    }

    /// Takes every message queued behind the one that woke the loop, feed by
    /// feed, in the order the UI depends on.
    /// Applies whatever the background feeds have queued, and reports whether
    /// any message arrived. The report is what lets a timer wakeup that had
    /// nothing of its own to show still draw the message that rode with it.
    pub(crate) fn drain_feeds(&mut self) -> bool {
        self.dashboard.begin_resume_rows_batch();
        self.cancel_stale_path_input();
        self.drain_quota_updates();
        self.drain_runtime_state();
        while let Some((high, events)) = self.runtime_alerts.next_ready() {
            self.dashboard.set_alert_events(high, events);
        }
        while let Some(health) = self.runtime_health.next_ready() {
            self.notices.set_persistent_failure(health.error());
        }
        self.drain_worker_updates();
        self.drain_runtime_reviews();
        self.drain_runtime_notices();
        self.drain_ui_requests();
        self.drain_runtime_config();
        while let Some(capabilities) = self.profile_capabilities.next_ready() {
            self.dashboard.set_profile_capabilities(capabilities);
        }
        self.drain_import_profiles();
        self.drain_import_tasks();
        self.drain_lifecycle_updates();
        for (session, id, terminal) in self.dashboard.move_prompt_origins() {
            self.startup_prompts.observe_move(&session, id, terminal);
        }
        self.reconcile_composer_ownership();
        self.startup_prompts.flush_held(
            &self.controller.state,
            &self.dashboard_io_tx,
            &self.critical_operations,
        );
        let composer_completed = self.collect_prepared_startup_prompts();
        self.startup_prompts.poll(&self.dashboard_io_tx);
        let pending_completed = self.drain_dashboard_io();
        self.dashboard.end_resume_rows_batch();
        self.load_resume_preview();
        // Collected rather than short-circuited: every feed's flag has to be
        // cleared for the next drain.
        [
            pending_completed,
            composer_completed,
            self.quota.take_delivered(),
            self.profile_capabilities.take_delivered(),
            self.worker.take_delivered(),
            self.runtime_state.take_delivered(),
            self.runtime_alerts.take_delivered(),
            self.runtime_health.take_delivered(),
            self.runtime_reviews.take_delivered(),
            self.runtime_notices.take_delivered(),
            self.runtime_ui_requests.take_delivered(),
            self.runtime_config.take_delivered(),
            self.lifecycle.take_delivered(),
            self.import_profiles.take_delivered(),
            self.import_tasks.take_delivered(),
            self.dashboard_io.take_delivered(),
        ]
        .into_iter()
        .any(|delivered| delivered)
    }

    /// Worker feeds may remain warm while one live composer belongs to standby.
    fn reconcile_composer_ownership(&mut self) {
        for (session_id, chat) in &mut self.chats {
            let parked = self
                .dashboard
                .transition_kind(session_id)
                .is_some_and(DashboardState::transition_accepts_prompts);
            let has_standby = self.dashboard.has_standby_composer(session_id);
            if parked
                && !has_standby
                && let Some(composer) = chat.take_live_composer()
            {
                self.dashboard.adopt_standby_composer(session_id, composer);
            } else if !parked
                && has_standby
                && chat.session_feed_open()
                && !self
                    .opening_chat_sessions
                    .values()
                    .any(|opening| opening == session_id)
                && let Some(composer) = self.dashboard.take_standby_composer(session_id)
            {
                chat.adopt_live_composer(composer);
                chat.keep_deferred_submission_as_draft();
            }
        }
        for (session_id, chat) in &mut self.chats {
            if chat.has_live_composer()
                && let Some((generation, id, succeeded)) =
                    self.startup_prompts.terminal_move(session_id)
            {
                chat.settle_deferred_move_origin(generation, id.as_deref(), succeeded);
            }
        }
        let mut sessions = self.dashboard.pane_session_ids();
        sessions.extend(self.dashboard.standby_session_ids());
        for session_id in sessions {
            if self.dashboard.has_standby_composer(&session_id)
                || self
                    .dashboard
                    .transition_kind(&session_id)
                    .is_some_and(|kind| kind == mj_core::state::SessionTransitionKind::Moving)
            {
                let origin = self.startup_prompts.move_origin(&session_id);
                self.dashboard.set_standby_move_origin(&session_id, origin);
                if let Some((generation, id, succeeded)) =
                    self.startup_prompts.terminal_move(&session_id)
                {
                    self.dashboard.settle_standby_move_origin(
                        &session_id,
                        generation,
                        id.as_deref(),
                        succeeded,
                    );
                }
            }
        }
    }

    pub(crate) fn collect_prepared_startup_prompts(&mut self) -> bool {
        let (mut changed, actions) = self.dashboard.drain_standby_composers();
        let bridges = &mut self.composer_daemon_requests;
        let updates = self.dashboard_io_tx.clone();
        let notices = self.notices.clone();
        changed |= self.dashboard.service_notification_composers(
            self.worker_commands_tx.client(),
            |session_id| {
                Some(super::drafts::chat_daemon_requests(
                    bridges,
                    session_id,
                    updates.clone(),
                    notices.clone(),
                ))
            },
        );
        for action in actions {
            if let DashboardAction::QueueStartupPrompt { session_id, prompt } = action {
                self.startup_prompts.enqueue(
                    io::NamedSession {
                        name: io::session_notice_name(&self.controller.state, &session_id),
                        id: session_id,
                    },
                    prompt,
                    None,
                    self.dashboard_io_tx.clone(),
                    self.critical_operations.clone(),
                );
            }
        }
        for (session_id, chat) in &mut self.chats {
            let mut prepared = chat.take_prepared_startup_prompts();
            if let Some(prompt) = chat.drain_composer() {
                prepared.push(prompt);
            }
            changed |= !prepared.is_empty();
            for prompt in prepared {
                self.startup_prompts.enqueue(
                    io::NamedSession {
                        name: io::session_notice_name(&self.controller.state, session_id),
                        id: session_id.clone(),
                    },
                    prompt,
                    None,
                    self.dashboard_io_tx.clone(),
                    self.critical_operations.clone(),
                );
            }
        }
        changed
    }

    /// Whether the once-a-second clock has anything new to put on screen.
    ///
    /// A notice is the only report several background failures get, and any
    /// task can write it through the shared slot without waking this loop, so
    /// the slot is compared with what the frame on screen was drawn from.
    pub(super) fn clock_tick_redraws(&mut self) -> bool {
        self.dashboard.tick_review_autoconfigure()
            || self.dashboard.clock_changed()
            || self.notices.generation() != self.drawn_notice_generation
            || self.visible_chat().is_some_and(|chat| chat.clock_changed())
    }

    /// Hands the open chat whatever turn review the daemon is running for it.
    ///
    /// The chat draws the pane and sends the resolutions; it hosts nothing.
    /// A session with no review gets `None`, which closes the pane.
    pub(crate) fn drain_runtime_reviews(&mut self) {
        let mut latest = None;
        while let Some(reviews) = self.runtime_reviews.next_ready() {
            latest = Some(reviews);
        }
        let Some(reviews) = latest else {
            return;
        };
        self.runtime_review_views.clear();
        for review in reviews {
            self.runtime_review_views
                .entry(review.session_id.clone())
                .or_default()
                .push(review);
        }
        self.dashboard
            .set_session_reviews(self.runtime_review_views.values().flatten().cloned());
        self.apply_runtime_reviews_to_chats();
    }

    /// Report each background notice the daemon published since the last one
    /// this surface showed.
    pub(crate) fn drain_runtime_notices(&mut self) {
        let mut latest = None;
        while let Some(notices) = self.runtime_notices.next_ready() {
            latest = Some(notices);
        }
        let Some(notices) = latest else {
            return;
        };
        for notice in notices {
            if self
                .reported_notice_id
                .is_some_and(|reported| notice.id <= reported)
            {
                continue;
            }
            self.reported_notice_id = Some(notice.id);
            let text = self
                .dashboard
                .notice_naming_workspace(&notice.session_id, notice.text);
            self.dashboard.set_notice(text);
        }
    }

    /// Apply each dashboard request published since the last one applied.
    pub(crate) fn drain_ui_requests(&mut self) {
        let mut latest = None;
        while let Some(requests) = self.runtime_ui_requests.next_ready() {
            latest = Some(requests);
        }
        let Some(requests) = latest else {
            return;
        };
        for request in self.ui_request_cursor.take_new(&requests) {
            let action = self.dashboard.apply_ui_request(request.clone());
            if !matches!(action, DashboardAction::None) {
                self.ui_request_actions.push(action);
            }
        }
    }

    /// Applies the retained daemon projection to every warm chat. Absence is
    /// meaningful: it closes a review the previous projection held.
    pub(crate) fn apply_runtime_reviews_to_chats(&mut self) {
        for chat in self.chats.values_mut() {
            let reviews = self
                .runtime_review_views
                .get(chat.session_id())
                .cloned()
                .unwrap_or_default();
            chat.apply_review_views(reviews);
        }
    }

    /// The same for one conversation, for a chat that has just opened.
    pub(crate) fn apply_runtime_review_to_chat(&mut self, session_id: &str) {
        let Some(chat) = self.chats.get_mut(session_id) else {
            return;
        };
        let reviews = self
            .runtime_review_views
            .get(session_id)
            .cloned()
            .unwrap_or_default();
        chat.apply_review_views(reviews);
    }

    pub(crate) fn drain_quota_updates(&mut self) {
        let mut latest = None;
        while let Some(snapshot) = self.quota.next_ready() {
            latest = Some(snapshot);
        }
        let Some(snapshot) = latest else {
            return;
        };
        let cycles = snapshot.cycles;
        self.quota_cycles = cycles;
        self.dashboard.set_quota_snapshot(snapshot);
        if complete_manual_quota_refresh(&mut self.manual_quota_refresh_cycles, cycles) {
            self.dashboard
                .replace_notice_if(QUOTA_REFRESH_NOTICE, QUOTA_REFRESHED_NOTICE);
        }
    }

    pub(crate) fn drain_worker_updates(&mut self) {
        while let Some(update) = self.worker.next_ready() {
            let session_id = update.session_id.clone();
            if !self
                .controller
                .state
                .sessions
                .get(&session_id)
                .is_some_and(session_target_is_pollable)
            {
                continue;
            }
            let connected = update.view.connected;
            apply_worker_activity(
                &mut self.dashboard,
                &mut self.chats,
                &session_id,
                &update.view,
            );
            // Only unreachable relays drive the worker diagnostics flow.
            let connection_error = match update.view.error.as_ref() {
                Some(ViewError::Unreachable(detail)) => Some(detail.clone()),
                Some(ViewError::TargetMissing(_) | ViewError::ProjectionIntegrity(_)) | None => {
                    None
                }
            };
            if let Some(materialized) = apply_worker_poll_update(&mut self.dashboard, update) {
                let viewed_through_event_ordinal = self
                    .controller
                    .state
                    .sessions
                    .get(&session_id)
                    .map_or(0, |session| session.viewed_through_event_ordinal);
                self.request_materialized_projection(materialized, viewed_through_event_ordinal);
            }
            if let Some(episode_id) =
                self.worker_diagnoses
                    .observe(&session_id, connected, connection_error)
            {
                spawn_worker_diagnosis(
                    &self.controller,
                    session_id,
                    episode_id,
                    self.dashboard_io_tx.clone(),
                    self.critical_operations.clone(),
                );
            }
        }
    }

    pub(crate) fn drain_runtime_state(&mut self) {
        let mut latest = None;
        while let Some(update) = self.runtime_state.next_ready() {
            latest = Some(update);
        }
        let Some(update) = latest else {
            return;
        };
        if update.subagent_parents != *self.runtime_subagent_parents.borrow() {
            return;
        }
        if matches!(
            self.dashboard.notice().as_deref(),
            Some("Loading sub-agents…" | "Loading reviewers…")
        ) {
            self.dashboard.clear_notice();
        }
        self.auto_afk.configure(
            self.controller.config.advanced.auto_afk_minutes > 0,
            update.operator_presence.away,
        );
        // The serialized runtime feed owns ordering through incarnation-scoped
        // cursors. A replacement daemon's revision can start below the old one.
        let removed_layouts = self
            .known_workspace_layouts
            .iter()
            .filter(|id| !update.workspace_names.contains_key(*id))
            .cloned()
            .collect::<Vec<_>>();
        for id in removed_layouts {
            // The legacy default is also hidden when merely empty, so its
            // explicit deletion response owns composer disposal.
            if id != mj_core::workspace::DEFAULT_WORKSPACE_ID {
                self.discard_workspace_composers(&id);
            }
            self.pane_size_persistence.forget(&id);
            self.layout_persistence.forget(&id);
            self.workspace_layouts.remove(&id);
            self.known_workspace_layouts.remove(&id);
        }
        let new_layouts = update
            .workspace_names
            .keys()
            .filter(|id| !self.known_workspace_layouts.contains(*id))
            .cloned()
            .collect::<Vec<_>>();
        if !new_layouts.is_empty() {
            self.known_workspace_layouts
                .extend(new_layouts.iter().cloned());
            io::spawn_workspace_pane_sizes_load(new_layouts.clone(), self.dashboard_io_tx.clone());
            io::spawn_workspace_layouts_load(new_layouts, self.dashboard_io_tx.clone());
        }
        let next_workspace = next_workspace(
            self.dashboard.active_workspace_id(),
            &mut self.pending_workspace_selection,
            &update.workspace_names,
        );
        self.dashboard.set_workspace_names(update.workspace_names);
        self.dashboard
            .set_operator_presence(update.operator_presence);
        self.dashboard.set_launch_recency(update.launch_recency);
        self.dashboard
            .set_session_attention(update.session_attention);
        self.dashboard.set_form_holders(update.form_holders);
        self.dashboard
            .set_notification_cards(update.notification_cards);
        self.dashboard.set_unread_frontiers(update.unread_frontiers);
        self.dashboard
            .set_notification_dismissals(update.notification_dismissals);
        self.dashboard.set_recent_launch(update.recent_launch);
        self.dashboard
            .set_container_upgrade_sessions(update.container_upgrade_sessions);
        self.dashboard
            .set_failed_launch_retries(update.failed_launch_retries);
        self.dashboard.set_host_capacities(update.host_capacities);
        self.dashboard.set_target_storage(update.storage);
        self.dashboard
            .set_container_capacities(update.container_capacities);
        self.select_workspace(next_workspace);
        self.dashboard.set_session_verdicts(update.verdicts);
        self.apply_runtime_records(
            update.records,
            update.sessions,
            update.subagents,
            update.environment_owners,
            update.launch_preferences,
        );
        self.dashboard
            .set_native_agent_snapshot(update.native_agents);
        self.dashboard.set_session_cpu(update.session_cpu);
        self.dashboard.set_move_snapshot(update.moves);
        self.apply_runtime_lifecycles(update.lifecycles);
        refresh_subagent_counts(&mut self.chats, &self.dashboard);
    }

    pub(crate) fn apply_runtime_lifecycles(
        &mut self,
        lifecycles: Vec<crate::daemon::RuntimeLifecycleView>,
    ) {
        let active = lifecycles
            .iter()
            .map(|lifecycle| lifecycle.session_id.clone())
            .collect::<BTreeSet<_>>();
        for session_id in self
            .remote_lifecycle_operations
            .keys()
            .filter(|session_id| !active.contains(*session_id))
            .cloned()
            .collect::<Vec<_>>()
        {
            let move_active = self.dashboard.move_operation_active(&session_id);
            if !self.lifecycle_operations.contains_key(&session_id) && !move_active {
                self.dashboard.finish_session_operation(&session_id);
            }
            self.remote_lifecycle_operations.remove(&session_id);
        }
        for lifecycle in lifecycles {
            if let Some(id) = &lifecycle.move_operation_id {
                self.startup_prompts
                    .observe_move(&lifecycle.session_id, id.clone(), None);
            }
            let kind = lifecycle_kind(lifecycle.kind);
            mark_active_chat_retiring_for_remote_lifecycle(
                self.chats.get_mut(&lifecycle.session_id),
                &lifecycle.session_id,
                kind,
            );
            // Keep the daemon identity even while a local action is waiting
            // for its callback. The callback is keyed only by session id, so
            // this lets it distinguish an authoritative newer operation.
            let supersedes = observe_remote_lifecycle(
                &mut self.remote_lifecycle_operations,
                &mut self.dashboard,
                &lifecycle,
            );
            if !self
                .lifecycle_operations
                .contains_key(&lifecycle.session_id)
            {
                if supersedes {
                    // A new daemon operation for the same session supersedes
                    // the old overlay even when both snapshots use the same
                    // lifecycle kind.
                    self.dashboard
                        .finish_session_operation(&lifecycle.session_id);
                }
                apply_lifecycle_display(&mut self.dashboard, &lifecycle);
            } else {
                self.dashboard.set_session_operation_identity(
                    &lifecycle.session_id,
                    Some(lifecycle.operation_id.clone()),
                    lifecycle.cancellable,
                );
                self.dashboard.replace_session_operation_stages(
                    &lifecycle.session_id,
                    lifecycle.active_stages,
                );
                if let Some((profile_id, target_id)) = lifecycle.resume_destination {
                    self.dashboard.set_resume_destination(
                        &lifecycle.session_id,
                        profile_id,
                        target_id,
                    );
                }
            }
        }
    }

    /// Hands the open conversation the surface's current view of the config
    /// and its own session record. The chat snapshots both when it opens, so
    /// without this a long-lived chat would keep offering reviewer profiles
    /// that a config reload has since renamed or removed.
    pub(crate) fn refresh_chat_context(&mut self) {
        let Self {
            chats,
            controller,
            dashboard,
            runtime_sessions,
            ..
        } = self;
        refresh_open_chats(chats, controller, dashboard, runtime_sessions);
    }

    pub(crate) fn drain_runtime_config(&mut self) {
        let mut latest = None;
        while let Some(config) = self.runtime_config.next_ready() {
            latest = Some(config);
        }
        let Some(mj_daemon::pollers::RuntimeLaunchConfig {
            config,
            availability,
        }) = latest
        else {
            return;
        };
        self.dashboard
            .set_runtime_config(config.clone(), availability);
        self.auto_afk
            .set_enabled(config.advanced.auto_afk_minutes > 0);
        // The chat's copy of `[review]` follows the daemon's, so `/review
        // status` and the composer's armed indicator report what is actually
        // running rather than what this process last read from disk.
        for chat in self.chats.values_mut() {
            chat.set_review_config(config.review.clone());
        }
        if config == self.controller.config {
            return;
        }
        // A save from any surface reaches every terminal here, so this is
        // where a changed `[daemon]` setting is carried out.
        let daemon_changed = config.daemon != self.controller.config.daemon;
        self.controller.config = config.clone();
        self.refresh_chat_context();
        if daemon_changed {
            super::actions::spawn_daemon_placement(self);
        }
        // A profile added or changed here is probed once by the daemon, which
        // reloads the same configuration; this process asks no provider.
        // Config and session records have one owner: the runtime feed.
        // Reloading a Controller from disk here could roll back a newer feed.
    }

    pub(crate) fn apply_runtime_records(
        &mut self,
        records: mj_core::snapshot_map::SnapshotMap<String, SessionRecord>,
        runtime_sessions: mj_core::snapshot_map::SnapshotMap<
            String,
            mj_client::daemon::RuntimeSessionView,
        >,
        subagents: mj_core::snapshot_map::SnapshotMap<String, SubagentMetadata>,
        environment_owners: mj_core::snapshot_map::SnapshotMap<String, String>,
        launch_preferences: mj_core::state::LaunchPreferences,
    ) {
        let mut sessions = records;
        read_receipts::preserve_read_positions(&mut sessions, &self.controller.state.sessions);
        // Live views change on nearly every feed update; chats read only their
        // own session's policy keys, and ignore an unchanged list.
        self.runtime_sessions = runtime_sessions;
        for chat in self.chats.values_mut() {
            apply_policy_config_key(chat, &self.runtime_sessions);
        }
        let Self {
            chats, dashboard, ..
        } = self;
        for chat in chats.values_mut() {
            let feed_expected = sessions
                .get(chat.session_id())
                .is_some_and(session_target_is_pollable);
            // A session that is no longer pollable, or that any surface has
            // asked to stop or destroy, is being retired on purpose: its feed
            // will close and the chat must not chase a replacement actor.
            let retiring = !feed_expected
                || matches!(
                    dashboard.session_operation_kind(chat.session_id()),
                    Some(
                        SessionOperationKind::Suspending
                            | SessionOperationKind::Destroying
                            | SessionOperationKind::Stopping
                            | SessionOperationKind::Moving,
                    )
                )
                || dashboard
                    .transition_failure_kind(chat.session_id())
                    .is_some();
            chat.set_session_retiring(retiring);
            // Order matters: an expected feed clears the retiring flag.
            chat.set_session_feed_expected(feed_expected);
        }
        let preferences_changed = self
            .controller
            .state
            .apply_launch_preferences(launch_preferences);
        if !preferences_changed
            && self.controller.state.sessions == sessions
            && self.controller.state.subagents == subagents
            && self.controller.state.environment_owners == environment_owners
        {
            return;
        }
        let mut retired_ids = Vec::new();
        for (id, record) in self.controller.state.sessions.changes(&sessions) {
            if !record.is_some_and(session_target_is_pollable) {
                retired_ids.push(id.clone());
            }
            match (record, self.controller.state.sessions.get(id)) {
                (None, Some(last)) if self.chats.contains_key(id) => {
                    self.departed_records.insert(id.clone(), last.clone());
                }
                _ => {
                    self.departed_records.remove(id);
                }
            }
        }
        let chats = &self.chats;
        self.departed_records.retain(|id, _| chats.contains_key(id));
        self.controller.state.sessions = sessions;
        self.controller.state.subagents = subagents;
        self.controller.state.environment_owners = environment_owners;
        self.dashboard.set_state(self.controller.state.clone());
        for id in retired_ids {
            self.worker_diagnoses.observe(&id, true, None);
        }
        self.finish_sessions_stopped_by_suspend();
        self.reconcile_question_drafts();
        self.refresh_chat_context();
        self.controller_changed = true;
    }

    pub(crate) fn drain_import_profiles(&mut self) {
        let mut updates = std::collections::BTreeMap::new();
        while let Some((discovery_id, profile)) = self.import_profiles.next_ready() {
            updates.insert((discovery_id, profile.profile_id.clone()), profile);
        }
        let mut grouped = std::collections::BTreeMap::<_, Vec<_>>::new();
        for ((discovery_id, _), profile) in updates {
            grouped.entry(discovery_id).or_default().push(profile);
        }
        for (discovery_id, profiles) in grouped {
            self.dashboard.apply_resume_profiles(discovery_id, profiles);
        }
    }

    pub(crate) fn drain_import_tasks(&mut self) {
        while let Some(update) = self.import_tasks.next_ready() {
            match update {
                DashboardImportUpdate::Uploading { task_id } => {
                    if self
                        .active_import
                        .as_ref()
                        .is_some_and(|active| active.task_id == task_id)
                    {
                        self.dashboard.show_import_upload();
                    }
                }
                DashboardImportUpdate::Registering { task_id } => {
                    if self
                        .active_import
                        .as_ref()
                        .is_some_and(|active| active.task_id == task_id)
                    {
                        self.dashboard.show_import_registration();
                    }
                }
                DashboardImportUpdate::Progress {
                    task_id,
                    step,
                    total,
                    message,
                } => {
                    if self
                        .active_import
                        .as_ref()
                        .is_some_and(|active| active.task_id == task_id)
                    {
                        self.dashboard.update_import_progress(step, total, message);
                    }
                }
                DashboardImportUpdate::Finished {
                    task_id,
                    pending,
                    result,
                } => {
                    if self
                        .active_import
                        .as_ref()
                        .is_none_or(|active| active.task_id != task_id)
                    {
                        continue;
                    }
                    self.active_import = None;
                    match *result {
                        Ok(DashboardImportTaskResult::NeedsBundle(prompt)) => {
                            self.pending_import = Some(pending);
                            self.dashboard.show_import_bundle_confirmation(
                                prompt.dirty_git_roots,
                                prompt.omitted_non_git_dirs,
                                prompt.scratch_git_roots,
                                prompt.managed_worktree,
                                prompt.recorded_root,
                            );
                        }
                        Ok(DashboardImportTaskResult::Imported(imported)) => {
                            self.dashboard.finish_import();
                            self.dashboard.set_notice("Saving imported session…");
                            io::spawn_imported_session_apply(
                                *imported,
                                pending,
                                self.dashboard_io_tx.clone(),
                                self.critical_operations.clone(),
                            );
                        }
                        Ok(DashboardImportTaskResult::Cancelled) => {
                            self.dashboard.finish_import();
                            self.dashboard
                                .set_notice("Import cancelled; no Mjolnir files were changed.");
                        }
                        Err(error) => {
                            self.dashboard.finish_import();
                            tracing::error!(error = %format!("{error:#}"), "Session import failed");
                            self.dashboard.show_import_failure(format!("{error:#}"));
                        }
                    }
                }
            }
        }
    }

    pub(crate) fn drain_lifecycle_updates(&mut self) {
        while let Some(update) = self.lifecycle.next_ready() {
            self.controller_changed = true;
            let session_id = update.session_id.clone();
            let operation = match take_lifecycle_completion(&mut self.lifecycle_operations, &update)
            {
                LifecycleCompletion::Current(operation) => operation.map(|operation| *operation),
                LifecycleCompletion::Superseded => {
                    if let Err(error) = &update.result {
                        tracing::warn!(%session_id, %error, "superseded lifecycle operation failed");
                    }
                    continue;
                }
            };
            // Local operation identity cannot retire a different daemon
            // operation. If a newer daemon operation is already present in the coherent runtime
            // snapshot, retain its overlay; the next snapshot that removes
            // that operation will settle it. This prevents an old local
            // callback from hiding an authoritative newer operation.
            if !self.remote_lifecycle_operations.contains_key(&session_id)
                && !self.dashboard.move_operation_active(&session_id)
            {
                self.dashboard.finish_session_operation(&session_id);
            }
            spawn_lifecycle_reload(
                LifecycleReload { update, operation },
                self.dashboard_io_tx.clone(),
            );
        }
    }

    pub(crate) fn drain_dashboard_io(&mut self) -> bool {
        if let Some(generation) = self.dashboard.take_guardian_stats_request() {
            super::io::spawn_guardian_stats(generation, self.dashboard_io_tx.clone());
        }
        let mut completed = false;
        for pending in std::mem::take(&mut self.pending_runtime_updates) {
            if !pending
                .update
                .awaiting_runtime(&self.controller.config, &self.controller.state)
            {
                completed = true;
                self.apply_dashboard_io_update(pending.update);
            } else if std::time::Instant::now() >= pending.deadline {
                completed = true;
                self.apply_dashboard_io_update(pending.update.runtime_wait_expired());
            } else {
                self.pending_runtime_updates.push(pending);
            }
        }
        while let Some(update) = self.dashboard_io.next_ready() {
            self.controller_changed = true;
            self.apply_dashboard_io_update(update);
        }
        completed
    }
}

/// Hands every open conversation the controller's current config and its own
/// session record, so its header names the session the way the Sessions row
/// does (`listed_title`) and its other context matches the dashboard's.
pub(crate) fn refresh_open_chats(
    chats: &mut BTreeMap<String, mj_chat::chat::ActiveChat>,
    controller: &Controller,
    dashboard: &DashboardState,
    runtime_sessions: &mj_core::snapshot_map::SnapshotMap<
        String,
        mj_client::daemon::RuntimeSessionView,
    >,
) {
    for chat in chats.values_mut() {
        apply_policy_config_key(chat, runtime_sessions);
        let record = controller.state.sessions.get(chat.session_id());
        chat.refresh_context(
            &controller.config,
            record,
            record.map(|session| controller.state.project_identity_session(session)),
        );
        if dashboard.go_mode().is_some() {
            chat.set_display_title(dashboard.go_conversation_title(chat.session_id()));
        }
    }
    refresh_subagent_counts(chats, dashboard);
}

pub(crate) fn apply_policy_config_key(
    chat: &mut mj_chat::chat::ActiveChat,
    sessions: &mj_core::snapshot_map::SnapshotMap<String, mj_client::daemon::RuntimeSessionView>,
) {
    let keys = sessions
        .get(chat.session_id())
        .map_or(&[][..], |view| view.policy_config_keys.as_slice());
    chat.set_policy_config_keys(keys);
}

/// Hands every open conversation the dashboard's count of its sub-agents and
/// of how many are working, which the composer footer displays.
///
/// The working count changes whenever a child's worker reports different
/// activity, which is not a change to any record, so it is refreshed from the
/// worker updates as well as with the records (I2-7).
pub(crate) fn refresh_subagent_counts(
    chats: &mut BTreeMap<String, mj_chat::chat::ActiveChat>,
    dashboard: &DashboardState,
) {
    for chat in chats.values_mut() {
        let session_id = chat.session_id().to_owned();
        chat.set_subagent_count(dashboard.subagent_count_for(&session_id));
        chat.set_reviewer_counts(dashboard.reviewer_counts_for(&session_id));
        chat.set_subagent_working_count(dashboard.working_subagent_count_for(&session_id));
    }
}

/// The tab to show after a feed frame: a workspace the user just created once
/// the frame carries it, else the active tab while it exists, else the first.
fn next_workspace(
    active: Option<&str>,
    pending: &mut Option<String>,
    names: &BTreeMap<String, String>,
) -> Option<String> {
    if let Some(created) = pending.take_if(|id| names.contains_key(id)) {
        return Some(created);
    }
    active
        .filter(|id| names.contains_key(*id))
        .map(str::to_owned)
        .or_else(|| names.keys().next().cloned())
}

#[cfg(test)]
mod tests {
    use super::*;

    // Hard-won: #1388: unrelated runtime updates repeatedly restored retained lifecycle warnings.
    #[test]
    fn lifecycle_notices_are_reported_once_per_observed_transition() {
        let mut dashboard = DashboardState::new(
            Config::default(),
            mj_core::state::State::default(),
            BTreeMap::new(),
        );
        let notices = mj_chat::chat::Notices::default();
        dashboard.share_notices(notices.clone());
        let mut operations = BTreeMap::new();
        let mut lifecycle = crate::daemon::RuntimeLifecycleView {
            operation_id: "first".into(),
            move_operation_id: None,
            cancellable: true,
            session_id: "session".into(),
            kind: crate::daemon::RuntimeLifecycleKind::Create,
            started_at_epoch_seconds: 1,
            active_stages: Vec::new(),
            resume_destination: None,
            notice: Some("Clone cache preparation failed".into()),
        };
        observe_remote_lifecycle(&mut operations, &mut dashboard, &lifecycle);
        assert_eq!(dashboard.notice(), lifecycle.notice);
        dashboard.set_notice("A later background notice");
        for _ in 0..20 {
            observe_remote_lifecycle(&mut operations, &mut dashboard, &lifecycle);
        }
        assert_eq!(
            dashboard.notice().as_deref(),
            Some("A later background notice")
        );
        dashboard.clear_notice();
        observe_remote_lifecycle(&mut operations, &mut dashboard, &lifecycle);
        assert!(
            dashboard.notice().is_none(),
            "dismissed warnings must stay dismissed"
        );
        assert_eq!(notices.history().len(), 2);

        lifecycle.notice = Some("Clone-cache cleanup was skipped".into());
        observe_remote_lifecycle(&mut operations, &mut dashboard, &lifecycle);
        assert_eq!(dashboard.notice(), lifecycle.notice);
        dashboard.clear_notice();
        lifecycle.operation_id = "second".into();
        assert!(observe_remote_lifecycle(
            &mut operations,
            &mut dashboard,
            &lifecycle
        ));
        assert_eq!(dashboard.notice(), lifecycle.notice);
        dashboard.clear_notice();
        lifecycle.notice = None;
        observe_remote_lifecycle(&mut operations, &mut dashboard, &lifecycle);
        lifecycle.notice = Some("Clone cache preparation failed".into());
        observe_remote_lifecycle(&mut operations, &mut dashboard, &lifecycle);
        assert_eq!(dashboard.notice(), lifecycle.notice);
    }

    #[test]
    fn a_created_workspace_opens_with_the_feed_frame_that_adds_it() {
        let names = |ids: &[&str]| {
            ids.iter()
                .map(|id| ((*id).to_owned(), (*id).to_owned()))
                .collect::<BTreeMap<_, _>>()
        };
        let mut pending = Some("created".to_owned());
        assert_eq!(
            next_workspace(Some("work"), &mut pending, &names(&["home", "work"])),
            Some("work".into()),
            "a frame from before the create keeps the current tab"
        );
        assert_eq!(pending.as_deref(), Some("created"));
        assert_eq!(
            next_workspace(Some("work"), &mut pending, &names(&["created", "work"])),
            Some("created".into())
        );
        assert_eq!(pending, None);
        assert_eq!(
            next_workspace(Some("gone"), &mut pending, &names(&["home", "work"])),
            Some("home".into()),
            "a deleted active tab falls back to the first workspace"
        );
    }

    #[test]
    fn delayed_lifecycle_callback_cannot_remove_a_newer_operation() {
        let old = Arc::new(AtomicBool::new(false));
        let current = Arc::new(AtomicBool::new(false));
        let mut operations = BTreeMap::from([(
            "session".into(),
            ActiveLifecycleOperation {
                retirement: None,
                cancelled: current.clone(),
                kind: SessionOperationKind::Resuming,
                retry_launch: None,
                notice_name: "session".into(),
            },
        )]);
        let mut update = DashboardLifecycleUpdate {
            session_id: "session".into(),
            operation: old,
            result: Ok(crate::pollers::LifecycleSuccess::Closed),
        };
        assert!(matches!(
            take_lifecycle_completion(&mut operations, &update),
            LifecycleCompletion::Superseded
        ));
        assert!(Arc::ptr_eq(&operations["session"].cancelled, &current));
        update.operation = current;
        assert!(matches!(
            take_lifecycle_completion(&mut operations, &update),
            LifecycleCompletion::Current(Some(_))
        ));
        assert!(operations.is_empty());
    }
}
