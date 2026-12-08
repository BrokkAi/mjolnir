//! Backend inputs are maintained independently of any control surface.
use super::*;
use crate::pollers::*;
use mj_controller::profile_catalog::ProfileCatalog;
use mj_controller::quota::{ProfileQuota, QuotaReportMap, QuotaReportPublication};
use mj_controller::worker_client::CredentialSyncCoordinator;
use mj_core::credentials::{
    CredentialSyncCause, CredentialSyncHandle, CredentialSyncReason, RejectedLogins,
};
use std::time::SystemTime;
use tokio::sync::{mpsc, watch};

#[derive(Clone)]
pub(crate) struct Services {
    pub backend: Arc<ApiBackend>,
    refresh: mpsc::UnboundedSender<crate::daemon::QuotaRefreshIntent>,
}
impl Services {
    pub(crate) fn refresh_quotas(&self) {
        let _ = self.refresh.send(crate::daemon::QuotaRefreshIntent::Force);
    }
}

pub(super) struct Policy {
    pub services: Services,
    state: Arc<RuntimeState>,
    pub quota_source_reader: super::QuotaSourceReader,
    catalog: Arc<ProfileCatalog>,
    pub(super) reports: Arc<std::sync::Mutex<QuotaReportMap>>,
    rejected: Arc<std::sync::Mutex<mj_core::credentials::RejectedLogins>>,
    pub(super) quotas_tx: watch::Sender<QuotaReportMap>,
    profiles_tx: watch::Sender<QuotaRefreshBatch>,
    pub quota_rx: mpsc::Receiver<QuotaUpdate>,
    pub refresh_rx: mpsc::UnboundedReceiver<crate::daemon::QuotaRefreshIntent>,
    batch: QuotaRefreshBatch,
    quota_sources: QuotaSourceScan,
    catalog_config: Option<mj_core::config::Config>,
    /// Profiles the poller is asking a provider about right now.
    probing: std::collections::BTreeSet<String>,
    /// Profiles with an immediate fault-triggered probe scheduled as
    /// `(batch_generation, failed_at_epoch_seconds)` so concurrent 429 bursts
    /// deduplicate, an already-in-flight pre-fault probe queues one follow-up,
    /// and a `Finished` from an earlier generation never clears a newer probe.
    pending_fault_probes: BTreeMap<String, (u64, u64)>,
    /// Poll cycles the poller has finished.
    cycles: u64,
    credentials: CredentialSyncCoordinator,
    signals: CredentialSyncSignalTracker,
    notices: CredentialSyncNotices,
    /// Sequence of the last named forced probe published in the batch.
    next_forced_probe: u64,
}

#[derive(Default)]
enum QuotaSourceScan {
    #[default]
    Idle,
    Queued(crate::daemon::QuotaRefreshIntent),
    Running {
        task: Option<tokio::task::Id>,
        config: Box<mj_core::config::Config>,
        intent: crate::daemon::QuotaRefreshIntent,
        successor: Option<crate::daemon::QuotaRefreshIntent>,
    },
}

impl QuotaSourceScan {
    fn request(&mut self, intent: crate::daemon::QuotaRefreshIntent) {
        match self {
            Self::Idle => *self = Self::Queued(intent),
            Self::Queued(pending) => *pending = coalesce_intent(pending.clone(), intent),
            Self::Running {
                intent: running,
                successor,
                ..
            } => {
                let pending = successor.take().unwrap_or_else(|| running.clone());
                *successor = Some(coalesce_intent(pending, intent));
            }
        }
    }

    fn start(
        &mut self,
        config: mj_core::config::Config,
    ) -> Option<crate::daemon::QuotaRefreshIntent> {
        let Self::Queued(intent) = self else {
            return None;
        };
        let intent = intent.clone();
        *self = Self::Running {
            task: None,
            config: Box::new(config),
            intent: intent.clone(),
            successor: None,
        };
        Some(intent)
    }

    fn task_started(&mut self, task: tokio::task::Id) {
        if let Self::Running { task: slot, .. } = self {
            *slot = Some(task);
        }
    }

    fn running(&self, task: tokio::task::Id) -> bool {
        matches!(self, Self::Running { task: Some(current), .. } if *current == task)
    }

    fn finish(
        &mut self,
        task: tokio::task::Id,
        current_config: &mj_core::config::Config,
    ) -> Option<(crate::daemon::QuotaRefreshIntent, bool)> {
        let Self::Running {
            task: Some(current_task),
            config,
            intent,
            successor,
        } = self
        else {
            return None;
        };
        if *current_task != task {
            return None;
        }
        let running_intent = intent.clone();
        let successor = successor.take();
        let stale = config.as_ref() != current_config;
        let rerun = stale || successor.is_some();
        let next_intent = if rerun {
            let followup = successor.unwrap_or_else(|| running_intent.clone());
            if stale {
                coalesce_intent(followup, running_intent)
            } else {
                followup
            }
        } else {
            running_intent
        };
        let next = next_intent.clone();
        *self = if rerun {
            Self::Queued(next_intent)
        } else {
            Self::Idle
        };
        Some((next, rerun))
    }
}

fn coalesce_intent(
    left: crate::daemon::QuotaRefreshIntent,
    right: crate::daemon::QuotaRefreshIntent,
) -> crate::daemon::QuotaRefreshIntent {
    if left == crate::daemon::QuotaRefreshIntent::Force
        || right == crate::daemon::QuotaRefreshIntent::Force
    {
        crate::daemon::QuotaRefreshIntent::Force
    } else {
        crate::daemon::QuotaRefreshIntent::ReconcileSources
    }
}
fn settle_fault_probes(
    pending: &mut BTreeMap<String, (u64, u64)>,
    probing: &std::collections::BTreeSet<String>,
    update: &QuotaUpdate,
) {
    match update {
        QuotaUpdate::Report(outcome) => {
            let id = &outcome.report.profile_id;
            if let Some(&(_, failed_at)) = pending.get(id)
                && (outcome.report.refreshed_at_epoch_seconds > failed_at
                    || outcome.report.rate_limited_until_epoch_seconds.is_some())
            {
                pending.remove(id);
            }
        }
        QuotaUpdate::Finished { generation } => pending
            .retain(|id, (scheduled_gen, _)| *scheduled_gen > *generation || probing.contains(id)),
        _ => {}
    }
}

fn schedule_fault_probes(
    batch: &mut QuotaRefreshBatch,
    pending: &mut BTreeMap<String, (u64, u64)>,
    next: &mut u64,
    reports: &QuotaReportMap,
    probes: BTreeMap<String, u64>,
    now: u64,
) -> bool {
    let mut scheduled = Vec::new();
    for (id, failed_at) in probes {
        if !batch.profiles.iter().any(|p| p.profile_id == id) || pending.contains_key(&id) {
            continue;
        }
        if let Some(publication) = reports.get(&id)
            && (publication.effective_report(&id).is_some_and(|r| {
                r.rate_limited_until_epoch_seconds
                    .is_some_and(|until| until > now)
            }) || publication
                .report
                .as_ref()
                .is_some_and(|r| r.error.is_none() && r.refreshed_at_epoch_seconds > failed_at))
        {
            continue;
        }
        *next += 1;
        batch.forced_probes.insert(id.clone(), *next);
        scheduled.push((id, failed_at));
    }
    if scheduled.is_empty() {
        return false;
    }
    batch.generation = batch.generation.saturating_add(1);
    for (id, failed_at) in scheduled {
        pending.insert(id, (batch.generation, failed_at));
    }
    true
}

impl Policy {
    pub fn new(
        state: Arc<RuntimeState>,
        manager: &mj_controller::session_manager::SessionManagerControl,
        stop: &CancellationToken,
        quota_source_reader: super::QuotaSourceReader,
    ) -> Self {
        let catalog = ProfileCatalog::new_with_config_path(
            stop.child_token(),
            mj_core::config::config_path(),
        );
        let weak_state = Arc::downgrade(&state);
        catalog.set_publisher(Arc::new(move || {
            if let Some(state) = weak_state.upgrade() {
                state.publish_revision();
                // Newly discovered models change which roles and pools a
                // reserve can protect; recompute instead of waiting for the
                // ten-minute poll.
                state.quota_reserve_refresh.notify_one();
            }
        }));
        let weak_state = Arc::downgrade(&state);
        catalog.set_notice(Arc::new(move |message| {
            if let Some(state) = weak_state.upgrade() {
                state.push_notice("", message);
            }
        }));
        assert!(
            state.profile_catalog.set(catalog.clone()).is_ok(),
            "daemon catalogue installed once"
        );
        let reports = Arc::new(std::sync::Mutex::new(QuotaReportMap::new()));
        let (quotas_tx, quotas) = watch::channel(QuotaReportMap::new());
        let (refresh, refresh_rx) = mpsc::unbounded_channel();
        let fault_refresh = refresh.clone();
        mj_controller::profile_health::shared()
            .lock()
            .expect("profile health poisoned")
            .register_fault_observer(Arc::new(
                move |profile_id, _fault, failed_at_epoch_seconds| {
                    fault_refresh
                        .send(crate::daemon::QuotaRefreshIntent::ProbeOnFault {
                            profile_id: profile_id.to_owned(),
                            failed_at_epoch_seconds,
                        })
                        .is_ok()
                },
            ));
        catalog.set_quota_reports(reports.clone());
        let rejected = state.rejected_logins.clone();
        let runtime = state.clone();
        let backend = Arc::new(
            ApiBackend::new(
                manager.client(),
                Arc::new(move |id| runtime.session_state(id)),
                state.clone(),
            )
            .with_profile_catalog(catalog.clone())
            .with_quota_reports(reports.clone())
            .with_quota_publications(quotas.clone())
            .with_quota_refresh(refresh.clone())
            .with_rejected_logins(rejected.clone()),
        );
        state.install_report_backend(&backend);
        // A surface's Refresh reaches this poller through the daemon.
        state.attach_quota_refresh(refresh.clone());
        // The stored report is a rebuildable cache: a failed read only costs a probe.
        let (profiles_tx, quota_rx) = spawn_quota_refresher(Arc::new(|request| {
            mj_controller::database::load_quota_cache(&request.cache_identity())
                .inspect_err(
                    |error| tracing::warn!(%error, "could not read the stored quota report"),
                )
                .ok()
                .flatten()
        }));
        let credentials = CredentialSyncCoordinator::spawn_guarded(
            manager.clone(),
            state.clone(),
            rejected.clone(),
        );
        let mut policy = Self {
            services: Services { backend, refresh },
            state,
            quota_source_reader,
            catalog,
            reports,
            rejected,
            quotas_tx,
            profiles_tx,
            quota_rx,
            refresh_rx,
            batch: QuotaRefreshBatch::default(),
            quota_sources: QuotaSourceScan::default(),
            catalog_config: None,
            probing: Default::default(),
            pending_fault_probes: Default::default(),
            cycles: 0,
            credentials,
            signals: CredentialSyncSignalTracker::default(),
            notices: CredentialSyncNotices::default(),
            next_forced_probe: 0,
        };
        policy.sync(false);
        policy
    }
    pub fn sync(&mut self, force: bool) {
        let controller = {
            let owner = self.state.owner();
            if !force && self.catalog_config.as_ref() == Some(&owner.controller().config) {
                return;
            }
            mj_controller::controller::Controller {
                config: owner.controller().config.clone(),
                state: Default::default(),
            }
        };
        self.catalog.sync(&controller.config);
        self.catalog_config = Some(controller.config.clone());
        self.quota_sources.request(if force {
            crate::daemon::QuotaRefreshIntent::Force
        } else {
            crate::daemon::QuotaRefreshIntent::ReconcileSources
        });
    }

    /// Consume all queued requests together; Force dominates source-only
    /// reconciliation while retaining the original manual-refresh behavior.
    /// One-off probes always keep their requests: each names a profile the
    /// asker wants read now.
    pub fn refresh(&mut self, first: crate::daemon::QuotaRefreshIntent) {
        let mut intents = vec![first];
        while let Ok(intent) = self.refresh_rx.try_recv() {
            intents.push(intent);
        }
        let mut force = false;
        let mut reconcile = false;
        let mut probes = Vec::new();
        let mut fault_probes = BTreeMap::<String, u64>::new();
        for intent in intents {
            match intent {
                crate::daemon::QuotaRefreshIntent::Force => force = true,
                crate::daemon::QuotaRefreshIntent::ReconcileSources => reconcile = true,
                crate::daemon::QuotaRefreshIntent::ProbeOnFault {
                    profile_id,
                    failed_at_epoch_seconds,
                } => {
                    fault_probes
                        .entry(profile_id)
                        .and_modify(|at| *at = (*at).max(failed_at_epoch_seconds))
                        .or_insert(failed_at_epoch_seconds);
                }
                crate::daemon::QuotaRefreshIntent::ProbeProfiles { requests, forced } => {
                    probes.extend(requests.into_iter().map(|request| (request, forced)))
                }
            }
        }
        if force {
            self.sync(true);
        } else if reconcile {
            self.quota_sources
                .request(crate::daemon::QuotaRefreshIntent::ReconcileSources);
        }
        self.probe_on_fault(fault_probes);
        if !probes.is_empty() {
            self.probe_profiles(probes);
        }
    }

    fn probe_on_fault(&mut self, probes: BTreeMap<String, u64>) {
        let reports = self.reports.lock().expect("quota reports poisoned");
        if schedule_fault_probes(
            &mut self.batch,
            &mut self.pending_fault_probes,
            &mut self.next_forced_probe,
            &reports,
            probes,
            mj_core::clock::epoch_seconds(),
        ) {
            self.profiles_tx.send_replace(self.batch.clone());
        }
    }

    /// One-off probes: a plain one names a profile the asker wants read once
    /// (a `mj quota --with-disabled` read of a disabled profile), and its
    /// publication stays until the profile's identity changes. A forced one is
    /// a person asking to refresh that row now: it probes even a fresh
    /// in-batch report, and re-probes an extra it already answered.
    fn probe_profiles(&mut self, requests: Vec<(mj_controller::quota::QuotaRefreshRequest, bool)>) {
        for (request, force) in requests {
            if force {
                // A new sequence per request, retained in the batch: the
                // poller answers every sequence it has not seen, however many
                // publishes the watch channel coalesced in between.
                self.next_forced_probe += 1;
                self.batch
                    .forced_probes
                    .insert(request.profile_id.clone(), self.next_forced_probe);
            }
            if self
                .batch
                .profiles
                .iter()
                .any(|current| current.profile_id == request.profile_id)
            {
                continue;
            }
            match self
                .batch
                .extra
                .iter_mut()
                .find(|current| current.profile_id == request.profile_id)
            {
                Some(current) => *current = request,
                None => self.batch.extra.push(request),
            }
        }
        self.batch.generation = self.batch.generation.saturating_add(1);
        self.profiles_tx.send_replace(self.batch.clone());
        self.reconcile_publications(&self.batch.profiles.clone());
    }

    pub fn start_quota_source_scan(&mut self) -> Option<mj_core::config::Config> {
        let config = self.state.owner().controller().config.clone();
        self.quota_sources.start(config.clone())?;
        Some(config)
    }

    pub fn quota_source_task_started(&mut self, task: tokio::task::Id) {
        self.quota_sources.task_started(task);
    }

    pub fn is_quota_source_task(&self, task: tokio::task::Id) -> bool {
        self.quota_sources.running(task)
    }

    pub fn quota_sources_finished(
        &mut self,
        task: tokio::task::Id,
        result: Result<Vec<mj_controller::quota::QuotaRefreshRequest>>,
    ) {
        if let Err(error) = &result {
            tracing::warn!(%error, "quota source scan task failed");
        }
        let current_config = self.state.owner().controller().config.clone();
        let Some((intent, obsolete)) = self.quota_sources.finish(task, &current_config) else {
            return;
        };
        if obsolete {
            tracing::debug!(
                "discarding obsolete quota source scan and reconciling current sources"
            );
            return;
        }
        if let Ok(requests) = result {
            self.apply_source_scan(intent, requests);
        }
    }

    fn apply_source_scan(
        &mut self,
        intent: crate::daemon::QuotaRefreshIntent,
        requests: Vec<mj_controller::quota::QuotaRefreshRequest>,
    ) {
        if intent == crate::daemon::QuotaRefreshIntent::Force {
            self.batch.generation = self.batch.generation.saturating_add(1);
            self.batch.profiles = requests;
            self.batch.refresh = true;
            self.profiles_tx.send_replace(self.batch.clone());
            self.batch.refresh = false;
        } else {
            replace_source_requests(&mut self.batch, &self.profiles_tx, requests.clone());
        }
        self.reconcile_publications(&self.batch.profiles.clone());
    }

    fn reconcile_publications(&mut self, requests: &[mj_controller::quota::QuotaRefreshRequest]) {
        let desired = requests
            .iter()
            .chain(&self.batch.grants)
            .chain(&self.batch.extra)
            .map(|request| (request.profile_id.clone(), request.cache_identity()))
            .collect::<BTreeMap<_, _>>();
        let changed = {
            let mut reports = self.reports.lock().expect("quota reports poisoned");
            let changed = reconcile_quota_publications(&mut reports, &desired);
            // A restart can fail its first probe before the poller republishes
            // the stored reading. Seed the last good report now, including one
            // that is already old enough to probe again.
            if mj_controller::database::database_writer_installed() {
                for id in &changed {
                    let Some(publication) = reports.get_mut(id) else {
                        continue;
                    };
                    if publication.last_good.is_some() {
                        continue;
                    }
                    match mj_controller::database::load_quota_cache(&publication.cache_identity) {
                        Ok(Some(cached)) if cached.error.is_none() => {
                            publication.last_good = Some(cached);
                        }
                        Ok(_) => {}
                        Err(error) => tracing::warn!(
                            profile_id = %id,
                            %error,
                            "could not seed the last good quota reading"
                        ),
                    }
                }
            }
            // ReconcileSources must wake readers even when the source reverted
            // to an identity whose report is still reusable.
            self.quotas_tx.send_replace(reports.clone());
            changed
        };
        for id in &changed {
            self.pending_fault_probes.remove(id);
        }
        self.pending_fault_probes
            .retain(|id, _| desired.contains_key(id));
        if !changed.is_empty() {
            let mut health = mj_controller::profile_health::shared()
                .lock()
                .expect("profile health poisoned");
            for id in changed {
                health.forget_quota(&id);
            }
        }
        self.probing.retain(|id| desired.contains_key(id));
        self.publish_quotas();
    }

    /// Tell every attached surface what the daemon knows about quota.
    fn publish_quotas(&self) {
        let reports = self.reports.lock().expect("quota reports poisoned").clone();
        // The installed profile decides which Antigravity pools people see.
        let owner = self.state.owner();
        let config = &owner.controller().config;
        let surfaced = surface_quota_reports(&reports, config);
        let stamps = active_projection_stamps(&reports, config);
        drop(owner);
        self.state.publish_quotas_with_stamps(
            mj_client::quota::QuotaSnapshot {
                reports: surfaced,
                // Filled under `RuntimeState::quota` lock inside `publish_quotas_with_stamps`.
                quota_projections: Vec::new(),
                preferred_profiles: std::collections::BTreeSet::new(),
                probing: self.probing.clone(),
                cycles: self.cycles,
                reserve_solver_error: None,
            },
            stamps,
        );
    }
    pub fn observe(&mut self, id: &str, observation: &DelegationObservation) {
        let Some(session) = self.state.session_record(id) else {
            return;
        };
        schedule_observed_credential_syncs(
            &mut self.signals,
            &self.credentials.handle(),
            &self.rejected,
            id,
            &session.last_profile,
            observation,
        );
        if session.harness_kind == mj_core::config::HarnessKind::Claude
            && let Some(diagnostic) = observation
                .outcome
                .as_ref()
                .and_then(|outcome| outcome.diagnostic.as_ref())
            && mj_core::credentials::turn_diagnostic_reports_auth_failure(diagnostic)
            && let Some(fingerprint) = &diagnostic.login_fingerprint
            && self
                .batch
                .rejected_logins
                .entry(session.last_profile.clone())
                .or_default()
                .insert(fingerprint.clone())
        {
            // Use the failed turn's token identity, not the copy a later sync
            // happened to find. Another daemon may already have replaced it.
            self.profiles_tx.send_replace(self.batch.clone());
        }
    }
    pub fn quota(&mut self, update: QuotaUpdate) {
        let mut check_preferred_expiry: Option<String> = None;
        match update {
            QuotaUpdate::ClaudeGrant {
                request,
                check,
                refusal,
                login_changed,
                rejected_logins,
            } => {
                // A result belongs to the exact configured request and refusal
                // it started with. A newer failure must win over this completion.
                if !self
                    .batch
                    .profiles
                    .iter()
                    .chain(&self.batch.grants)
                    .any(|current| current == &request)
                    || self
                        .batch
                        .rejected_logins
                        .get(&request.profile_id)
                        .cloned()
                        .unwrap_or_default()
                        != rejected_logins
                {
                    return;
                }
                let notice = {
                    let mut reports = self.reports.lock().expect("quota reports poisoned");
                    let changed = reports
                        .get_mut(&request.profile_id)
                        .is_some_and(|publication| {
                            publication.observe_claude_grant(
                                &request.profile_id,
                                check,
                                refusal,
                                !rejected_logins.is_empty(),
                            )
                        });
                    let notice = changed
                        .then(|| reports[&request.profile_id].login_error.clone())
                        .flatten();
                    if changed {
                        self.quotas_tx.send_replace(reports.clone());
                    }
                    notice
                };
                if let Some(error) = notice {
                    self.state
                        .push_notice("", format!("Profile {}: {error}", request.profile_id));
                }
                if claude_grant_requires_sync(check, login_changed, !rejected_logins.is_empty()) {
                    self.credentials
                        .handle()
                        .sync_profile_now(&request.profile_id, None);
                    if self
                        .batch
                        .rejected_logins
                        .remove(&request.profile_id)
                        .is_some()
                    {
                        self.profiles_tx.send_replace(self.batch.clone());
                    }
                }
            }
            QuotaUpdate::Refreshing { profile_ids } => self.probing.extend(profile_ids),
            QuotaUpdate::Report(outcome) => {
                let profile_id = outcome.report.profile_id.clone();
                // Every check the poller starts ends in a report, so a report
                // ends the probing mark, accepted or not.
                self.probing.remove(&profile_id);
                // A login the check rotated is in the profile's home whether
                // or not its reading still applies.
                if outcome.credentials_changed {
                    self.credentials
                        .handle()
                        .sync_profile_now(&profile_id, None);
                }
                let accepted = {
                    let mut reports = self.reports.lock().expect("quota reports poisoned");
                    let accepted = publish_quota_outcome(&mut reports, &outcome);
                    if accepted {
                        self.quotas_tx.send_replace(reports.clone());
                    }
                    accepted
                };
                if !accepted {
                    tracing::debug!(
                        profile_id,
                        "discarding quota result for an obsolete profile identity"
                    );
                } else {
                    settle_fault_probes(
                        &mut self.pending_fault_probes,
                        &self.probing,
                        &QuotaUpdate::Report(outcome.clone()),
                    );
                    if outcome.report.error.is_none() {
                        if self.state.quota_telemetry.is_preferred(&profile_id) {
                            check_preferred_expiry = Some(profile_id.clone());
                        }

                        // A usage-priced profile has no allowance to run out of.
                        let windows = if outcome.report.is_usage_priced() {
                            Vec::new()
                        } else {
                            outcome.report.windows.clone()
                        };
                        mj_controller::profile_health::shared()
                            .lock()
                            .expect("profile health poisoned")
                            .observe_quota(&profile_id, &windows, SystemTime::now());
                    }
                }
            }
            // Reports end probing, so a finished cycle only counts (#1595).
            QuotaUpdate::Finished { generation } => {
                settle_fault_probes(
                    &mut self.pending_fault_probes,
                    &self.probing,
                    &QuotaUpdate::Finished { generation },
                );
                self.cycles += 1;
            }
        }
        self.publish_quotas();
        if let Some(profile_id) = check_preferred_expiry
            && self.state.surfaced_weekly_at_floor(&profile_id)
        {
            if mj_controller::database::database_writer_installed()
                && tokio::runtime::Handle::try_current().is_ok()
            {
                let state = self.state.clone();
                mj_core::runtime::spawn_blocking(move || {
                    if let Err(error) = state.expire_preferred_profile_sync(&profile_id) {
                        tracing::warn!(profile_id = %profile_id, %error, "could not expire preferred quota profile");
                    }
                });
            } else if let Err(error) = self.state.expire_preferred_profile_sync(&profile_id) {
                tracing::warn!(profile_id = %profile_id, %error, "could not expire preferred quota profile");
            }
        }
    }
    /// Keep the poller told which disabled Claude profiles still have live
    /// session copies, read from the published credential sync targets.
    fn sync_grant_only_profiles(&mut self) {
        let live = self
            .state
            .credential_targets
            .borrow()
            .iter()
            .filter(|target| target.harness == mj_core::config::HarnessKind::Claude)
            .map(|target| target.profile_id.clone())
            .collect::<std::collections::BTreeSet<_>>();
        if live.is_empty() && self.batch.grants.is_empty() {
            return;
        }
        let grants = {
            let owner = self.state.owner();
            crate::pollers::claude_grant_only_requests(&owner.controller().config, &live)
        };
        if grants != self.batch.grants {
            self.batch.grants = grants;
            self.profiles_tx.send_replace(self.batch.clone());
            self.reconcile_publications(&self.batch.profiles.clone());
        }
    }
    pub fn tick(&mut self) {
        self.sync_grant_only_profiles();
        schedule_due_credential_syncs(
            &mut self.signals,
            &self.credentials.handle(),
            &self.rejected,
            Instant::now(),
        );
        let sessions = self.state.session_records();
        self.rejected
            .lock()
            .expect("rejected logins poisoned")
            .retain_failures(|id| {
                sessions.get(id).is_some_and(|record| {
                    record.state != mj_core::state::SessionState::DestroyedWithDataLoss
                })
            });
        while let Some(result) = self.credentials.try_result() {
            log_credential_sync_actions(&result);
            if result.credential_sessions() > 0
                && self.batch.rejected_logins.contains_key(&result.profile_id)
            {
                // A manual login or another daemon's renewal reached a copy.
                // Recheck now so a resolved refusal is not shown for an interval.
                self.profiles_tx.send_replace(self.batch.clone());
            }
            let profile = self
                .state
                .owner()
                .controller()
                .config
                .profiles
                .get(&result.profile_id)
                .cloned();
            let verdict = self
                .rejected
                .lock()
                .expect("rejected logins poisoned")
                .conclude(&result, profile.as_ref());
            let notice = self.notices.leveled_notice(
                &result,
                &self.state.owner().controller().state,
                verdict.as_ref(),
            );
            if let Some(notice) = notice {
                if notice.routine {
                    tracing::info!(notice = %notice.text, "credential synchronization notice");
                } else {
                    tracing::warn!(notice = %notice.text, "credential synchronization notice");
                }
                self.state.push_notice("", notice.text);
            }
        }
    }
}

fn claude_grant_requires_sync(
    check: mj_controller::quota::ClaudeGrantCheck,
    login_changed: bool,
    has_rejected_logins: bool,
) -> bool {
    matches!(
        check,
        mj_controller::quota::ClaudeGrantCheck::Renewed { .. }
    ) || login_changed
        || (has_rejected_logins
            && matches!(
                check,
                mj_controller::quota::ClaudeGrantCheck::Waiting { due_at_ms: Some(_) }
            ))
}

fn schedule_observed_credential_syncs(
    signals: &mut CredentialSyncSignalTracker,
    credentials: &CredentialSyncHandle,
    rejected: &std::sync::Mutex<RejectedLogins>,
    id: &str,
    profile: &str,
    observation: &DelegationObservation,
) {
    let completed = observation
        .outcome
        .as_ref()
        .map(|turn| turn.completed_ordinal);
    if let Some(completed) = completed {
        rejected
            .lock()
            .expect("rejected logins poisoned")
            .supersede(id, completed);
    }
    // A later signal can advance the signal tracker's ordinal past this turn.
    // The completed turn still owns a decision before it can be reported.
    if let Some(cause) = observation
        .outcome
        .as_ref()
        .and_then(|turn| CredentialSyncCause::for_failed_turn(id, turn))
    {
        let mut rejected = rejected.lock().expect("rejected logins poisoned");
        if !rejected.was_accepted(id, cause.ordinal)
            && credentials.sync_profile_now(profile, Some(cause.clone()))
        {
            rejected.accept(profile, &cause);
        }
    }
    if let Some(signal) = observation
        .credential_signal
        .as_ref()
        .filter(|signal| completed.is_none_or(|completed| completed <= signal.ordinal))
    {
        let auth = signal.reason == CredentialSyncReason::AuthenticationFailure;
        if !auth
            || !rejected
                .lock()
                .expect("rejected logins poisoned")
                .was_accepted(id, signal.ordinal)
        {
            signals.observe(id, profile, signal.clone());
            if auth {
                schedule_due_credential_syncs(signals, credentials, rejected, Instant::now());
            }
        }
    }
}

fn replace_source_requests(
    batch: &mut QuotaRefreshBatch,
    profiles: &watch::Sender<QuotaRefreshBatch>,
    requests: Vec<mj_controller::quota::QuotaRefreshRequest>,
) -> bool {
    if requests == batch.profiles {
        return false;
    }
    batch.generation = batch.generation.saturating_add(1);
    batch.profiles = requests;
    batch.refresh = false;
    profiles.send_replace(batch.clone());
    true
}

fn publish_quota_outcome(
    reports: &mut QuotaReportMap,
    outcome: &mj_controller::quota::QuotaRefreshOutcome,
) -> bool {
    let Some(publication) = reports.get_mut(&outcome.report.profile_id) else {
        return false;
    };
    if publication.cache_identity != outcome.cache_identity {
        return false;
    }
    publication.report = Some(outcome.report.clone());
    if outcome.report.error.is_none() {
        publication.last_good = Some(outcome.report.clone());
    }
    true
}

fn reconcile_quota_publications(
    reports: &mut QuotaReportMap,
    desired: &BTreeMap<String, String>,
) -> Vec<String> {
    let mut changed = reports
        .keys()
        .filter(|id| !desired.contains_key(*id))
        .cloned()
        .collect::<Vec<_>>();
    reports.retain(|id, _| desired.contains_key(id));
    for (id, identity) in desired {
        if reports
            .get(id)
            .is_none_or(|old| old.cache_identity != *identity)
        {
            reports.insert(
                id.clone(),
                QuotaReportPublication {
                    login_error: None,
                    cache_identity: identity.clone(),
                    last_good: None,
                    report: None,
                },
            );
            changed.push(id.clone());
        }
    }
    changed
}

/// What people see of each report. An Antigravity profile shows only the
/// pools the installed profile uses; the stored report keeps every pool for
/// selection and quota recovery.
/// Active surfaced report eligible for burn-rate projection. Shared by
/// telemetry refresh and `Policy::publish_quotas` so forecast stamps and
/// Antigravity pool filters always match the exact reading displayed beside them.
pub(super) fn active_projection_report(
    id: &str,
    publication: &mj_controller::quota::QuotaReportPublication,
    config: &mj_core::config::Config,
) -> Option<ProfileQuota> {
    let report = publication.effective_report(id)?;
    if report.windows.is_empty()
        || (report.error.is_some() && report.rate_limited_until_epoch_seconds.is_none())
    {
        return None;
    }
    let mut surfaced = mj_controller::quota::surface_quota_report(&report);
    if let Ok(profile) = config.named_profile(id) {
        surfaced.retain_antigravity_pools(&profile.antigravity_pools());
    }
    (!surfaced.windows.is_empty()).then_some(surfaced)
}

fn active_projection_stamps(
    reports: &QuotaReportMap,
    config: &mj_core::config::Config,
) -> BTreeMap<String, (String, u64)> {
    reports
        .iter()
        .filter_map(|(id, publication)| {
            let active = active_projection_report(id, publication, config)?;
            Some((
                id.clone(),
                (
                    publication.cache_identity.clone(),
                    active.refreshed_at_epoch_seconds,
                ),
            ))
        })
        .collect()
}

fn surface_quota_reports(
    reports: &QuotaReportMap,
    config: &mj_core::config::Config,
) -> BTreeMap<String, ProfileQuota> {
    reports
        .iter()
        .filter_map(|(id, publication)| {
            publication.effective_report(id).map(|report| {
                let mut surfaced = mj_controller::quota::surface_quota_report(&report);
                if let Ok(profile) = config.named_profile(id) {
                    surfaced.retain_antigravity_pools(&profile.antigravity_pools());
                }
                (id.clone(), surfaced)
            })
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    // Hard-won: 53cccd856: a later auth warning replaced the failed turn's reconciliation
    #[tokio::test]
    async fn preferred_profile_expiry_is_level_triggered_by_clean_current_weekly_reports() {
        if crate::daemon::tests::isolate_runtime_feed_test(
            module_path!(),
            "preferred_profile_expiry_is_level_triggered_by_clean_current_weekly_reports",
        ) {
            return;
        }
        // No database writer: exercise the synchronous publication branch.
        assert!(!mj_controller::database::database_writer_installed());
        let state = crate::daemon::tests::test_runtime_state();
        let stop = CancellationToken::new();
        let mut policy = Policy::new(
            state.clone(),
            &state.session_manager,
            &stop,
            Arc::new(|_| Vec::new()),
        );
        policy.reports.lock().unwrap().insert(
            "codex".into(),
            QuotaReportPublication {
                cache_identity: "account".into(),
                login_error: None,
                report: None,
                last_good: None,
            },
        );
        let now = mj_core::clock::epoch_seconds();
        let report = ProfileQuota {
            profile_id: "codex".into(),
            harness: mj_core::config::HarnessKind::Codex,
            windows: vec![mj_controller::quota::QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(1),
                duration_seconds: Some(604_800),
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: Some(i64::try_from(now).unwrap() + 604_800),
            }],
            account_identity_hash: None,
            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: now,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        };
        let mut replica = mj_client::runtime_feed::RuntimeReplica::default();
        replica
            .apply(state.runtime_changes(None, false).await.unwrap())
            .unwrap();
        // Re-pin at the floor: the next identical reading still expires it.
        for remaining in [1, 1, 0] {
            state.set_preferred_profile_sync("codex", true).unwrap();
            let mut report = report.clone();
            report.windows[0].remaining_percent = Some(remaining);
            policy.quota(QuotaUpdate::Report(
                mj_controller::quota::QuotaRefreshOutcome {
                    cache_identity: "account".into(),
                    report,
                    credentials_changed: false,
                },
            ));
            assert!(!state.quota_telemetry.is_preferred("codex"));
            replica
                .apply(
                    state
                        .runtime_changes(replica.cursor.clone(), false)
                        .await
                        .unwrap(),
                )
                .unwrap();
            assert!(
                replica
                    .projection
                    .metadata
                    .quotas
                    .preferred_profiles
                    .is_empty()
            );
        }
        for (error, reset, identity) in [
            (
                Some("probe failed".to_owned()),
                i64::try_from(now).unwrap() + 604_800,
                "account",
            ),
            (None, i64::try_from(now).unwrap() - 1, "account"),
            (
                None,
                i64::try_from(now).unwrap() + 604_800,
                "obsolete-account",
            ),
        ] {
            state.set_preferred_profile_sync("codex", true).unwrap();
            let mut report = report.clone();
            report.error = error;
            report.windows[0].resets_at_epoch_seconds = Some(reset);
            policy.quota(QuotaUpdate::Report(
                mj_controller::quota::QuotaRefreshOutcome {
                    cache_identity: identity.into(),
                    report,
                    credentials_changed: false,
                },
            ));
            assert!(state.quota_telemetry.is_preferred("codex"));
            replica
                .apply(
                    state
                        .runtime_changes(replica.cursor.clone(), false)
                        .await
                        .unwrap(),
                )
                .unwrap();
            assert!(
                replica
                    .projection
                    .metadata
                    .quotas
                    .preferred_profiles
                    .contains("codex")
            );
        }
        // A delayed expiry running after a restored clean report must not clear
        // the preference.
        let mut restored = report.clone();
        restored.windows[0].remaining_percent = Some(80);
        policy.quota(QuotaUpdate::Report(
            mj_controller::quota::QuotaRefreshOutcome {
                cache_identity: "account".into(),
                report: restored,
                credentials_changed: false,
            },
        ));
        assert!(!state.expire_preferred_profile_sync("codex").unwrap());
        assert!(state.quota_telemetry.is_preferred("codex"));

        // Antigravity expiry checks only the profile's configured weekly pools.
        {
            let mut owner = state.owner();
            let mut config = owner.controller().config.clone();
            let mut agy = mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Antigravity,
                std::path::PathBuf::from("/tmp/agy-test"),
            );
            agy.third_party_models = true;
            config.profiles.insert("agy-both".into(), agy);
            let mut agy_gemini = mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Antigravity,
                std::path::PathBuf::from("/tmp/agy-gemini-test"),
            );
            agy_gemini.third_party_models = false;
            config.profiles.insert("agy-gemini".into(), agy_gemini);
            owner.install_config(config);
        }
        for (id, identity) in [
            ("agy-both", "agy-both-acct"),
            ("agy-gemini", "agy-gem-acct"),
        ] {
            policy.reports.lock().unwrap().insert(
                id.into(),
                QuotaReportPublication {
                    cache_identity: identity.into(),
                    login_error: None,
                    report: None,
                    last_good: None,
                },
            );
            state.set_preferred_profile_sync(id, true).unwrap();
        }
        let agy_report = |profile_id: &str, gemini: u8, claude: u8| ProfileQuota {
            profile_id: profile_id.into(),
            harness: mj_core::config::HarnessKind::Antigravity,
            windows: vec![
                mj_controller::quota::QuotaWindow {
                    label: "Week".into(),
                    remaining_percent: Some(gemini),
                    duration_seconds: Some(604_800),
                    model_scope: Some("gemini,!argon".into()),
                    used: None,
                    limit: None,
                    resets: None,
                    resets_at_epoch_seconds: Some(i64::try_from(now).unwrap() + 604_800),
                },
                mj_controller::quota::QuotaWindow {
                    label: "Week".into(),
                    remaining_percent: Some(claude),
                    duration_seconds: Some(604_800),
                    model_scope: Some("claude,gpt".into()),
                    used: None,
                    limit: None,
                    resets: None,
                    resets_at_epoch_seconds: Some(i64::try_from(now).unwrap() + 604_800),
                },
            ],
            account_identity_hash: None,
            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: now,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        };
        // With `third_party_models = false`, the unused Claude pool is filtered
        // out of surfaced reports, so exhausting Gemini expires `agy-gemini`
        // even while Claude still has 80%.
        policy.quota(QuotaUpdate::Report(
            mj_controller::quota::QuotaRefreshOutcome {
                cache_identity: "agy-gem-acct".into(),
                report: agy_report("agy-gemini", 1, 80),
                credentials_changed: false,
            },
        ));
        assert!(!state.quota_telemetry.is_preferred("agy-gemini"));
        // With `third_party_models = true`, both pools are configured, so
        // exhausting Gemini alone keeps `agy-both` preferred until Claude also
        // reaches the floor.
        policy.quota(QuotaUpdate::Report(
            mj_controller::quota::QuotaRefreshOutcome {
                cache_identity: "agy-both-acct".into(),
                report: agy_report("agy-both", 1, 80),
                credentials_changed: false,
            },
        ));
        assert!(state.quota_telemetry.is_preferred("agy-both"));
        policy.quota(QuotaUpdate::Report(
            mj_controller::quota::QuotaRefreshOutcome {
                cache_identity: "agy-both-acct".into(),
                report: agy_report("agy-both", 1, 1),
                credentials_changed: false,
            },
        ));
        assert!(!state.quota_telemetry.is_preferred("agy-both"));
        stop.cancel();
    }

    #[test]
    fn a_later_auth_warning_does_not_displace_the_failed_turns_reconciliation() {
        use mj_core::config::{HarnessKind, HarnessProfile};
        use mj_core::credentials::{
            CredentialSnapshot, CredentialSyncOutcome, CredentialSyncResult, CredentialSyncSignal,
            LoginFailureVerdict, LoginFingerprint,
        };
        use mj_core::state::{MaterializedTurnOutcome, TurnOutcomeKind};

        let turn = MaterializedTurnOutcome {
            answered_through: None,
            diagnostic: Some(mj_core::diagnostic::TurnDiagnostic {
                code: Some(agent_client_protocol::ErrorCode::AUTH_REQUIRED.to_string()),
                http_status: None,
                message: "Authentication required".into(),
                reset_at: None,
                retry_after_seconds: None,
                login_fingerprint: Some("failed-token".into()),
            }),
            usage: None,
            command_id: "task".into(),
            accepted_ordinal: Some(7),
            turn_start_position: Some(8),
            completed_ordinal: 10,
            completed_at_ms: 0,
            outcome: TurnOutcomeKind::Completed {
                stop_reason: "error".into(),
            },
            work_facts: None,
        };
        let cause = CredentialSyncCause::for_failed_turn("child", &turn).unwrap();
        let current = LoginFingerprint::AccessToken("failed-token".into());
        let home = tempfile::tempdir().unwrap();
        let profile = HarnessProfile::new(HarnessKind::Claude, home.path().to_path_buf());
        for warning_seen_first in [false, true] {
            let (targets, _) = watch::channel(Vec::new());
            let (triggers, mut queued) = mpsc::unbounded_channel();
            let credentials = CredentialSyncHandle {
                targets: Arc::new(targets),
                triggers,
            };
            let rejected = std::sync::Mutex::new(RejectedLogins::default());
            let mut tracker = CredentialSyncSignalTracker::default();
            let mut snapshot = DelegationObservation {
                requests: Default::default(),
                peer_accepted: Default::default(),
                completed: Vec::new(),
                outcome: None,
                in_flight: Vec::new(),
                credential_signal: Some(CredentialSyncSignal {
                    ordinal: 11,
                    reason: CredentialSyncReason::AuthenticationFailure,
                    login_fingerprint: None,
                }),
                work_liveness: None,
                undelivered_mailbox_event_keys: Vec::new(),
                turn_imminent_until_ms: None,
            };
            if warning_seen_first {
                schedule_observed_credential_syncs(
                    &mut tracker,
                    &credentials,
                    &rejected,
                    "child",
                    "helper",
                    &snapshot,
                );
            }
            // The projection publishes only ordinal 11 as its latest signal,
            // even when the same page also completes turn 10.
            snapshot.outcome = Some(turn.clone());
            schedule_observed_credential_syncs(
                &mut tracker,
                &credentials,
                &rejected,
                "child",
                "helper",
                &snapshot,
            );
            let mut registry = rejected.lock().unwrap();
            assert_eq!(
                registry.failure_verdict("helper", &cause, Some(&current), false),
                LoginFailureVerdict::Deciding
            );
            let first = queued.try_recv().unwrap();
            let second = queued.try_recv().unwrap();
            let (warning, completed) = if warning_seen_first {
                (first, second)
            } else {
                (second, first)
            };
            assert_eq!(warning.cause.unwrap().ordinal, 11);
            assert_eq!(completed.cause.as_ref(), Some(&cause));
            registry.observe(
                &CredentialSyncResult {
                    profile_id: completed.profile_id,
                    trigger: completed.cause,
                    failure: None,
                    partial: false,
                    outcomes: vec![CredentialSyncOutcome {
                        session_id: cause.session_id.clone(),
                        unchanged_login: Some(CredentialSnapshot::of(
                            HarnessKind::Claude,
                            b"fixture",
                        )),
                        current_access_token: cause.login_fingerprint.clone(),
                        outcome: Ok(Vec::new()),
                        step_failures: Vec::new(),
                    }],
                },
                &profile,
            );
            assert_eq!(
                registry.failure_verdict("helper", &cause, Some(&current), false),
                LoginFailureVerdict::Refused
            );
            drop(registry);

            snapshot.credential_signal = Some(CredentialSyncSignal {
                ordinal: cause.ordinal,
                reason: cause.reason,
                login_fingerprint: cause.login_fingerprint.clone(),
            });
            schedule_observed_credential_syncs(
                &mut tracker,
                &credentials,
                &rejected,
                "child",
                "helper",
                &snapshot,
            );
            assert!(
                queued.try_recv().is_err(),
                "reobserving the turn must not reconcile it again"
            );
        }
    }

    // Hard-won: #1487: an older native-source scan could publish over edited profile inputs.
    #[tokio::test]
    async fn obsolete_quota_source_scan_is_discarded_and_force_carries_forward() {
        let old = mj_core::config::Config::default();
        let mut current = old.clone();
        current.profiles.insert(
            "edited".into(),
            mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                std::path::PathBuf::from("quota-source-edited"),
            ),
        );

        let mut scan = QuotaSourceScan::default();
        scan.request(crate::daemon::QuotaRefreshIntent::ReconcileSources);
        assert_eq!(
            scan.start(old.clone()),
            Some(crate::daemon::QuotaRefreshIntent::ReconcileSources)
        );
        let task = mj_core::runtime::spawn(async {});
        let task_id = task.id();
        task.await.unwrap();
        scan.task_started(task_id);
        scan.request(crate::daemon::QuotaRefreshIntent::Force);

        let (intent, obsolete) = scan.finish(task_id, &current).unwrap();
        assert!(
            obsolete,
            "the old scan must not be applied to edited config"
        );
        assert_eq!(intent, crate::daemon::QuotaRefreshIntent::Force);
        assert_eq!(
            scan.start(current),
            Some(crate::daemon::QuotaRefreshIntent::Force)
        );
    }

    #[tokio::test]
    async fn queued_force_dominates_source_reconciliation() {
        let config = mj_core::config::Config::default();
        let mut scan = QuotaSourceScan::default();
        scan.request(crate::daemon::QuotaRefreshIntent::Force);
        assert_eq!(
            scan.start(config.clone()),
            Some(crate::daemon::QuotaRefreshIntent::Force)
        );
        let task = mj_core::runtime::spawn(async {});
        let task_id = task.id();
        task.await.unwrap();
        scan.task_started(task_id);
        scan.request(crate::daemon::QuotaRefreshIntent::ReconcileSources);
        let (intent, obsolete) = scan.finish(task_id, &config).unwrap();
        assert!(obsolete);
        assert_eq!(intent, crate::daemon::QuotaRefreshIntent::Force);
        assert_eq!(
            scan.start(config),
            Some(crate::daemon::QuotaRefreshIntent::Force)
        );
    }

    // Hard-won: #1487: native source edits were missed when Mjolnir config was unchanged.
    #[test]
    fn native_codex_provider_edit_republishes_only_changed_source_requests() {
        let home = tempfile::tempdir().unwrap();
        let native_config = home.path().join("config.toml");
        let write_provider = |env_key: &str| {
            std::fs::write(
                &native_config,
                format!(
                    "model_provider = \"custom\"\n\
                     [model_providers.custom]\n\
                     base_url = \"https://api.invalid/v1\"\n\
                     env_key = \"{env_key}\"\n\
                     wire_api = \"responses\"\n"
                ),
            )
            .unwrap();
        };
        write_provider("ZAI_API_KEY");
        let codex = mj_core::config::HarnessProfile {
            environment: [
                ("ZAI_API_KEY".into(), "first-provider-key".into()),
                ("ZAI_API_KEY_TWO".into(), "second-provider-key".into()),
            ]
            .into_iter()
            .collect(),
            ..mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Codex,
                home.path().to_path_buf(),
            )
        };
        let other_home = tempfile::tempdir().unwrap();
        let claude = mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Claude,
            other_home.path().to_path_buf(),
        );
        let mut controller = mj_controller::controller::Controller {
            config: mj_core::config::Config {
                profiles: BTreeMap::from([("codex".into(), codex), ("claude".into(), claude)]),
                ..Default::default()
            },
            state: Default::default(),
        };
        let before = quota_refresh_profiles(&controller);
        let (profiles_tx, profiles_rx) = watch::channel(QuotaRefreshBatch::default());
        let mut batch = QuotaRefreshBatch {
            profiles: before.clone(),
            ..Default::default()
        };

        write_provider("ZAI_API_KEY_TWO");
        let after = quota_refresh_profiles(&controller);
        assert!(replace_source_requests(
            &mut batch,
            &profiles_tx,
            after.clone()
        ));

        let published = profiles_rx.borrow().clone();
        assert!(!published.refresh, "source reconciliation is not Force");
        assert_ne!(
            before
                .iter()
                .find(|request| request.profile_id == "codex")
                .unwrap()
                .cache_identity(),
            after
                .iter()
                .find(|request| request.profile_id == "codex")
                .unwrap()
                .cache_identity(),
        );
        assert_eq!(
            before
                .iter()
                .find(|request| request.profile_id == "claude")
                .unwrap(),
            after
                .iter()
                .find(|request| request.profile_id == "claude")
                .unwrap(),
        );

        let first_generation = published.generation;
        assert!(!replace_source_requests(
            &mut batch,
            &profiles_tx,
            after.clone()
        ));
        assert_eq!(profiles_rx.borrow().generation, first_generation);

        let added_home = tempfile::tempdir().unwrap();
        controller.config.profiles.insert(
            "added".into(),
            mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Claude,
                added_home.path().to_path_buf(),
            ),
        );
        let grown = quota_refresh_profiles(&controller);
        assert!(replace_source_requests(
            &mut batch,
            &profiles_tx,
            grown.clone()
        ));
        assert_eq!(
            profiles_rx
                .borrow()
                .profiles
                .iter()
                .map(|request| request.profile_id.as_str())
                .collect::<Vec<_>>(),
            ["added", "claude", "codex"]
        );
    }

    // Hard-won: #1487: an old quota result repopulated an edited profile's slot.
    #[test]
    fn quota_result_from_old_profile_identity_cannot_repopulate_edited_slot() {
        let mut reports = BTreeMap::from([(
            "codex".to_owned(),
            QuotaReportPublication {
                login_error: None,
                cache_identity: "old-profile".into(),
                last_good: None,
                report: Some(ProfileQuota {
                    account_identity_hash: None,

                    profile_id: "codex".into(),
                    harness: mj_core::config::HarnessKind::Codex,
                    windows: Vec::new(),
                    paid_credits: None,
                    monthly_price_usd: None,
                    banked_resets: None,
                    extra: None,
                    error: None,
                    refreshed_at_epoch_seconds: 0,
                    rate_limited_until_epoch_seconds: None,
                    next_check_at_epoch_seconds: None,
                }),
            },
        )]);
        let outcome = mj_controller::quota::QuotaRefreshOutcome {
            cache_identity: "old-profile".into(),
            report: ProfileQuota {
                account_identity_hash: None,

                profile_id: "codex".into(),
                harness: mj_core::config::HarnessKind::Codex,
                windows: Vec::new(),
                paid_credits: None,
                monthly_price_usd: None,
                banked_resets: None,
                extra: None,
                error: Some("old request failed".into()),
                refreshed_at_epoch_seconds: 1,
                rate_limited_until_epoch_seconds: None,
                next_check_at_epoch_seconds: None,
            },
            credentials_changed: false,
        };
        reconcile_quota_publications(
            &mut reports,
            &BTreeMap::from([("codex".into(), "edited-profile".into())]),
        );
        assert!(!publish_quota_outcome(&mut reports, &outcome));
        assert!(reports["codex"].report.is_none());
        assert!(reports["codex"].last_good.is_none());
    }

    #[test]
    fn fault_probe_deduplicates_and_respects_holds_and_fresh_reports() {
        let mut controller = mj_controller::controller::Controller {
            config: Default::default(),
            state: Default::default(),
        };
        controller.config.profiles.insert(
            "claude".into(),
            mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Claude,
                "/tmp/probe-test",
            ),
        );
        let mut batch = QuotaRefreshBatch {
            profiles: quota_refresh_profiles(&controller),
            ..Default::default()
        };
        let mut pending = Default::default();
        let mut next = 0;
        let mut reports = QuotaReportMap::new();
        for _ in 0..10 {
            schedule_fault_probes(
                &mut batch,
                &mut pending,
                &mut next,
                &reports,
                BTreeMap::from([("claude".into(), 10), ("unsupported".into(), 10)]),
                20,
            );
        }
        assert_eq!(next, 1);
        assert_eq!(batch.forced_probes.len(), 1);
        pending.clear();
        let report = ProfileQuota {
            account_identity_hash: None,

            profile_id: "claude".into(),
            harness: mj_core::config::HarnessKind::Claude,
            windows: vec![],
            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            extra: None,
            error: Some("hold".into()),
            refreshed_at_epoch_seconds: 1,
            rate_limited_until_epoch_seconds: Some(30),
            next_check_at_epoch_seconds: None,
        };
        reports.insert(
            "claude".into(),
            QuotaReportPublication {
                login_error: None,
                cache_identity: String::new(),
                last_good: None,
                report: Some(report),
            },
        );
        let probe = || BTreeMap::from([("claude".into(), 10)]);
        assert!(!schedule_fault_probes(
            &mut batch,
            &mut pending,
            &mut next,
            &reports,
            probe(),
            20
        ));
        let report = reports.get_mut("claude").unwrap().report.as_mut().unwrap();
        report.rate_limited_until_epoch_seconds = None;
        report.error = None;
        // Strictly newer report (> failed_at) suppresses a redundant probe.
        report.refreshed_at_epoch_seconds = 11;
        assert!(!schedule_fault_probes(
            &mut batch,
            &mut pending,
            &mut next,
            &reports,
            probe(),
            20
        ));
        // Same-second failure (refreshed_at == failed_at) still queues a follow-up probe.
        assert!(schedule_fault_probes(
            &mut batch,
            &mut pending,
            &mut next,
            &reports,
            BTreeMap::from([("claude".into(), 11)]),
            20
        ));
        assert_eq!(next, 2);
    }

    #[test]
    fn fault_probe_completion_releases_only_settled_profiles() {
        let mut pending = BTreeMap::from([
            ("a".to_owned(), (1, 10)),
            ("b".to_owned(), (1, 10)),
            ("c".to_owned(), (2, 10)),
        ]);
        let probing = ["b".to_owned()].into_iter().collect();
        let report = |refreshed_at| ProfileQuota {
            account_identity_hash: None,

            profile_id: "b".into(),
            harness: mj_core::config::HarnessKind::Claude,
            windows: vec![],
            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: refreshed_at,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        };
        let outcome = |refreshed_at| mj_controller::quota::QuotaRefreshOutcome {
            cache_identity: String::new(),
            report: report(refreshed_at),
            credentials_changed: false,
        };
        // Finished(generation 1) settles `a`, keeps active `b`, and keeps newer-generation `c`.
        settle_fault_probes(
            &mut pending,
            &probing,
            &QuotaUpdate::Finished { generation: 1 },
        );
        assert_eq!(
            pending,
            BTreeMap::from([("b".to_owned(), (1, 10)), ("c".to_owned(), (2, 10))])
        );
        // An in-flight pre-fault report (refreshed_at <= failed_at) must not clear `b`.
        settle_fault_probes(&mut pending, &probing, &QuotaUpdate::Report(outcome(10)));
        assert!(pending.contains_key("b"));
        // Post-fault report (refreshed_at > failed_at) clears `b`.
        settle_fault_probes(&mut pending, &probing, &QuotaUpdate::Report(outcome(11)));
        assert_eq!(pending, BTreeMap::from([("c".to_owned(), (2, 10))]));
        settle_fault_probes(
            &mut pending,
            &probing,
            &QuotaUpdate::Finished { generation: 2 },
        );
        assert!(pending.is_empty());
    }

    #[test]
    fn failed_probe_keeps_the_last_good_reading() {
        let good = ProfileQuota {
            account_identity_hash: None,

            profile_id: "claude".into(),
            harness: mj_core::config::HarnessKind::Claude,
            windows: vec![mj_controller::quota::QuotaWindow {
                label: "5-hour".into(),
                remaining_percent: Some(0),
                duration_seconds: Some(18_000),
                model_scope: None,
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: Some(9_000),
            }],
            paid_credits: None,
            monthly_price_usd: Some(200),
            banked_resets: None,
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: 10,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        };
        let mut reports = BTreeMap::from([(
            "claude".to_owned(),
            QuotaReportPublication {
                login_error: None,
                cache_identity: "claude-account".into(),
                last_good: None,
                report: None,
            },
        )]);
        let success = mj_controller::quota::QuotaRefreshOutcome {
            cache_identity: "claude-account".into(),
            report: good.clone(),
            credentials_changed: false,
        };
        assert!(publish_quota_outcome(&mut reports, &success));
        assert_eq!(reports["claude"].last_good.as_ref(), Some(&good));
        let failure = mj_controller::quota::QuotaRefreshOutcome {
            cache_identity: "claude-account".into(),
            report: ProfileQuota {
                windows: Vec::new(),
                error: Some("connection reset by peer".into()),
                refreshed_at_epoch_seconds: 20,
                ..good.clone()
            },
            credentials_changed: false,
        };
        assert!(publish_quota_outcome(&mut reports, &failure));
        assert_eq!(
            reports["claude"]
                .report
                .as_ref()
                .and_then(|report| report.error.as_deref()),
            Some("connection reset by peer")
        );
        assert_eq!(reports["claude"].last_good.as_ref(), Some(&good));
        assert_eq!(
            reports["claude"]
                .effective_report("claude")
                .and_then(|report| report.error),
            Some("connection reset by peer".into())
        );
    }

    #[test]
    fn published_quota_snapshot_keeps_claude_fable_and_hides_other_scopes() {
        let report = ProfileQuota {
            account_identity_hash: None,

            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            profile_id: "claude".into(),
            harness: mj_core::config::HarnessKind::Claude,
            windows: vec![
                mj_controller::quota::QuotaWindow {
                    label: "Week".into(),
                    remaining_percent: Some(70),
                    duration_seconds: Some(604_800),
                    model_scope: None,
                    used: None,
                    limit: None,
                    resets: None,
                    resets_at_epoch_seconds: Some(2_000),
                },
                mj_controller::quota::QuotaWindow {
                    label: "Week (Fable)".into(),
                    remaining_percent: Some(17),
                    duration_seconds: Some(604_800),
                    model_scope: Some("fable".into()),
                    used: None,
                    limit: None,
                    resets: None,
                    resets_at_epoch_seconds: Some(1_500),
                },
                mj_controller::quota::QuotaWindow {
                    label: "Week (Other)".into(),
                    remaining_percent: Some(8),
                    duration_seconds: Some(604_800),
                    model_scope: Some("other-model".into()),
                    used: None,
                    limit: None,
                    resets: None,
                    resets_at_epoch_seconds: None,
                },
            ],
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: 1_000,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        };
        let codex = ProfileQuota {
            profile_id: "codex".into(),
            harness: mj_core::config::HarnessKind::Codex,
            windows: vec![mj_controller::quota::QuotaWindow {
                label: "Week (Scoped)".into(),
                remaining_percent: Some(9),
                duration_seconds: Some(604_800),
                model_scope: Some("fable".into()),
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: None,
            }],
            ..report.clone()
        };
        // An Antigravity profile with its third-party pool turned off: the
        // stored report keeps every pool, people see only Gemini and Argon.
        let pool_window =
            |pool: mj_core::config::AntigravityQuotaPool| mj_controller::quota::QuotaWindow {
                label: "Week".into(),
                remaining_percent: Some(50),
                duration_seconds: Some(604_800),
                model_scope: Some(pool.model_scope().into()),
                used: None,
                limit: None,
                resets: None,
                resets_at_epoch_seconds: None,
            };
        let gemini = ProfileQuota {
            profile_id: "gemini".into(),
            harness: mj_core::config::HarnessKind::Antigravity,
            windows: mj_core::config::AntigravityQuotaPool::ALL
                .map(pool_window)
                .to_vec(),
            ..report.clone()
        };
        let reports = BTreeMap::from([
            ("claude".to_owned(), report.clone()),
            ("codex".to_owned(), codex.clone()),
            ("gemini".to_owned(), gemini.clone()),
        ]);
        let mut config = mj_core::config::Config::default();
        let mut gemini_profile = mj_core::config::HarnessProfile::new(
            mj_core::config::HarnessKind::Antigravity,
            "/profiles/gemini",
        );
        gemini_profile.third_party_models = false;
        config.profiles.insert("gemini".into(), gemini_profile);
        let publications = reports
            .iter()
            .map(|(id, report)| {
                (
                    id.clone(),
                    QuotaReportPublication {
                        login_error: None,
                        cache_identity: "test-identity".into(),
                        last_good: None,
                        report: Some(report.clone()),
                    },
                )
            })
            .collect::<QuotaReportMap>();
        let snapshot = mj_client::quota::QuotaSnapshot {
            reports: surface_quota_reports(&publications, &config),
            ..Default::default()
        };
        let serialized = serde_json::to_vec(&snapshot).expect("serialize published snapshot");
        let snapshot: mj_client::quota::QuotaSnapshot =
            serde_json::from_slice(&serialized).expect("read published snapshot");

        assert_eq!(reports["claude"].windows.len(), 3);
        assert_eq!(reports["codex"].windows.len(), 1);
        assert_eq!(snapshot.reports["claude"].windows.len(), 2);
        assert_eq!(snapshot.reports["claude"].windows[0].label, "Week");
        assert_eq!(snapshot.reports["claude"].windows[1].label, "Week (Fable)");
        assert_eq!(
            snapshot.reports["claude"].windows[1].remaining_percent,
            Some(17)
        );
        assert_eq!(snapshot.reports["codex"].windows.len(), 0);
        assert_eq!(
            publications["gemini"]
                .report
                .as_ref()
                .unwrap()
                .windows
                .len(),
            3
        );
        assert_eq!(
            snapshot.reports["gemini"].windows,
            [
                pool_window(mj_core::config::AntigravityQuotaPool::Gemini),
                pool_window(mj_core::config::AntigravityQuotaPool::Argon)
            ]
        );
    }
}
