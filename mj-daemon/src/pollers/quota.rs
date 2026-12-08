use super::*;

pub fn quota_refresh_profiles(controller: &Controller) -> Vec<QuotaRefreshRequest> {
    let cwd = std::env::current_dir().unwrap_or_else(|_| PathBuf::from("."));

    controller
        .config
        .enabled_profiles()
        .map(|(id, profile)| QuotaRefreshRequest::for_profile(id, profile, cwd.clone()))
        .collect()
}

/// The enabled profiles whose harness kind can need a managed quota harness
/// (not OpenCode and the rest), copied cheaply under the controller lock. Building
/// requests from them reads credential and provider files, so that happens off
/// the lock ([`quota_requests_from`]).
#[cfg(unix)]
pub fn enabled_quota_profiles(
    config: &mj_core::config::Config,
) -> Vec<(String, mj_core::config::HarnessProfile)> {
    config
        .enabled_profiles()
        .filter(|(_, profile)| {
            mj_controller::quota::kind_may_need_managed_quota_harness(profile.kind)
        })
        .map(|(id, profile)| (id.to_owned(), profile.clone()))
        .collect()
}

#[cfg(unix)]
fn quota_requests_from(
    profiles: Vec<(String, mj_core::config::HarnessProfile)>,
) -> Vec<QuotaRefreshRequest> {
    let cwd = std::env::current_dir().unwrap_or_else(|_| PathBuf::from("."));
    profiles
        .iter()
        .map(|(id, profile)| QuotaRefreshRequest::for_profile(id, profile, cwd.clone()))
        .filter(QuotaRefreshRequest::runs_host_harness)
        .collect()
}

/// Install, in the background, the pinned harnesses the quota checks would
/// otherwise install inline on their first run (#1595), so that wait is
/// usually over before a check needs it. It holds no handoff admission and
/// the next daemon prepares again, so it is safe to stop. Cancellation
/// reaches the installers, which stop their process groups and their archive
/// extraction (between entries) and release the cache lock and staging only
/// once their writers have stopped; this task awaits them. A failure is
/// logged and not retried; the next check that needs the harness installs it.
#[cfg(unix)]
pub fn spawn_quota_harness_prewarm(
    profiles: Vec<(String, mj_core::config::HarnessProfile)>,
    cancellation: tokio_util::sync::CancellationToken,
) -> mj_core::runtime::JoinHandle<()> {
    mj_core::runtime::spawn(async move {
        // Building requests reads credential and provider files, which a
        // stalled filesystem can hang. Shutdown must not wait for that, so the
        // read races cancellation. Abandoning it is safe: it only reads, and
        // deletes and publishes nothing.
        let read = mj_core::runtime::spawn_blocking(move || quota_requests_from(profiles));
        let requests = tokio::select! {
            () = cancellation.cancelled() => return,
            read = read => match read {
                Ok(requests) => requests,
                Err(error) => {
                    tracing::warn!(%error, "could not read quota profiles to prepare their harnesses");
                    return;
                }
            },
        };
        // The scope cancels its token when it ends, so it gets a child.
        let failures = mj_core::subprocess::with_preparation_cancellation(
            cancellation.child_token(),
            mj_controller::quota::prepare_managed(&requests),
        )
        .await;
        if cancellation.is_cancelled() {
            return;
        }
        for (harness, error) in failures {
            tracing::warn!(
                harness = harness.id(),
                error = %format!("{error:#}"),
                "could not prepare the pinned harness ahead of quota checks; the next check retries"
            );
        }
    })
}

/// The disabled Claude profiles whose sessions are live, from the credential
/// sync's published targets (the one owner of which sessions hold which
/// profile's copy). A session copy holds no refresh token, so the profile's
/// grant must stay renewed while any such session runs, enabled or not.
pub fn claude_grant_only_requests(
    config: &mj_core::config::Config,
    live_profile_ids: &std::collections::BTreeSet<String>,
) -> Vec<QuotaRefreshRequest> {
    let cwd = std::env::current_dir().unwrap_or_else(|_| PathBuf::from("."));

    config
        .profiles
        .iter()
        .filter(|(id, profile)| {
            !profile.enabled
                && mj_core::credentials::needs_grant_task(
                    profile.kind,
                    profile.enabled,
                    live_profile_ids.contains(*id),
                )
        })
        .map(|(id, profile)| QuotaRefreshRequest::for_profile(id, profile, cwd.clone()))
        .collect()
}

/// Reads a profile's stored report, the rebuildable copy the daemon keeps in
/// the store. Called on a blocking thread.
pub type QuotaCacheLoader =
    Arc<dyn Fn(&QuotaRefreshRequest) -> Option<mj_controller::quota::ProfileQuota> + Send + Sync>;

/// When a profile is next due for a probe, in epoch seconds: one interval
/// after its last report, or the refused check's own next check
/// (`ProfileQuota::next_check_at`) when that is later. A refused probe keeps
/// the last good reading and its age, so a short hold must not re-probe once
/// the old reading is past its interval. A profile with no report is due at once.
pub(super) fn next_probe_at(report: Option<&mj_controller::quota::ProfileQuota>) -> u64 {
    report.map_or(0, |report| {
        (report.refreshed_at_epoch_seconds + QUOTA_REFRESH_INTERVAL.as_secs())
            .max(report.next_check_at().unwrap_or(0))
    })
}

/// Whether a provider told this profile to wait, and the wait is not over.
pub(super) fn on_hold(report: Option<&mj_controller::quota::ProfileQuota>, now: u64) -> bool {
    report
        .and_then(|report| report.rate_limited_until_epoch_seconds)
        .is_some_and(|until| until > now)
}

/// The daemon's quota poller, the only process that asks a provider.
///
/// Each profile has its own schedule. A profile whose stored report is younger
/// than [`QUOTA_REFRESH_INTERVAL`] is published as it is and probed when that
/// report ages out; anything else is probed now. A batch with `refresh` set
/// probes every profile.
pub fn spawn_quota_refresher(
    cache: QuotaCacheLoader,
) -> (
    tokio::sync::watch::Sender<QuotaRefreshBatch>,
    tokio::sync::mpsc::Receiver<QuotaUpdate>,
) {
    spawn_quota_refresher_with(cache, mj_controller::claude_usage::ClaudeLauncher::Managed)
}

/// [`spawn_quota_refresher`] with the program Claude grant renewals run.
pub(super) fn spawn_quota_refresher_with(
    cache: QuotaCacheLoader,
    launcher: mj_controller::claude_usage::ClaudeLauncher,
) -> (
    tokio::sync::watch::Sender<QuotaRefreshBatch>,
    tokio::sync::mpsc::Receiver<QuotaUpdate>,
) {
    let (profiles_tx, mut profiles_rx) = tokio::sync::watch::channel(QuotaRefreshBatch::default());
    let (updates_tx, updates_rx) = tokio::sync::mpsc::channel(32);
    // Grant renewal is its own task: a slow lock, harness preparation or
    // `claude auth login` must not hold up a probe, and a usage hold must
    // not hold up a renewal.
    spawn_claude_grant_refresher(
        profiles_tx.subscribe(),
        QUOTA_REFRESH_INTERVAL,
        GrantRenewal {
            launcher,
            gate: mj_controller::upgrade::gate().clone(),
        },
        Some(updates_tx.clone()),
    );
    mj_core::runtime::spawn(async move {
        let mut quotas = QuotaManager::default();
        let mut batch = QuotaRefreshBatch::default();
        // The cache identity each profile was last adopted under. A changed
        // identity is a changed profile, whose report no longer applies.
        let mut identities: std::collections::BTreeMap<String, String> = Default::default();
        // One-shot extras already probed, by profile and identity. They never
        // join the batch's schedule; a forced cycle re-probes them.
        let mut probed_extra: std::collections::BTreeMap<String, String> = Default::default();
        // The named forced probes this poller has answered, by profile. The
        // batch retains its requests, so comparing sequences instead of
        // clearing a flag survives the channel coalescing rapid publishes.
        let mut consumed_forced: std::collections::BTreeMap<String, u64> = Default::default();
        // Each profile's check is its own task, so a slow one holds up only
        // its own profile (#1595). This loop alone starts checks and applies
        // their results, and runs at most one check per profile.
        let mut checks = ProfileChecks::default();
        loop {
            let now = epoch_seconds();
            let wake = batch
                .profiles
                .iter()
                .filter(|request| !checks.runs(&request.profile_id))
                .map(|request| next_probe_at(quotas.report(&request.profile_id)))
                .min()
                .map(|due| Duration::from_secs(due.saturating_sub(now).max(5)));
            tokio::select! {
                _ = tokio::time::sleep(wake.unwrap_or_default()), if wake.is_some() => {}
                changed = profiles_rx.changed() => {
                    if changed.is_err() {
                        tracing::debug!("quota profile target feed closed; stopping quota refresher");
                        break;
                    }
                    batch = profiles_rx.borrow_and_update().clone();
                    if !adopt_profiles(&mut quotas, &mut identities, &batch, &cache, &updates_tx).await {
                        break;
                    }
                }
                Some(finished) = checks.tasks.join_next_with_id(), if !checks.tasks.is_empty() => {
                    if !checks.finish(finished, &mut quotas, &batch, &updates_tx).await {
                        break;
                    }
                }
            }
            let now = epoch_seconds();
            // Re-checks a refresh-all owes, now that their check has ended:
            // started for the cycle that asked, or settled when the profile
            // is on hold or gone.
            let owed = checks
                .owed
                .keys()
                .filter(|profile_id| !checks.runs(profile_id))
                .cloned()
                .collect::<Vec<_>>();
            let mut owed_starts = Vec::new();
            let mut owed_extra = Vec::new();
            for profile_id in owed {
                let Some(cycles) = checks.owed.remove(&profile_id) else {
                    continue;
                };
                // A profile on hold or gone settles what it owed.
                if on_hold(quotas.report(&profile_id), now) {
                    continue;
                }
                match batch
                    .profiles
                    .iter()
                    .find(|request| request.profile_id == profile_id)
                {
                    Some(request) => owed_starts.push((request.clone(), cycles)),
                    // A one-shot extra goes through the extras below.
                    None => owed_extra.push(profile_id),
                }
            }
            let starting_owed = |profile_id: &str| {
                owed_starts
                    .iter()
                    .any(|(request, _)| request.profile_id == profile_id)
            };
            let forced_pending = |request: &QuotaRefreshRequest| {
                batch
                    .forced_probes
                    .get(&request.profile_id)
                    .is_some_and(|sequence| {
                        consumed_forced.get(&request.profile_id) < Some(sequence)
                    })
            };
            let due = batch
                .profiles
                .iter()
                .filter(|request| {
                    let report = quotas.report(&request.profile_id);
                    // A hold outranks even an explicit refresh: probing an
                    // endpoint that just said 429 only extends the limit.
                    !checks.runs(&request.profile_id)
                        && !starting_owed(&request.profile_id)
                        && !on_hold(report, now)
                        && (batch.refresh
                            || forced_pending(request)
                            || next_probe_at(report) <= now)
                })
                .cloned()
                .collect::<Vec<_>>();
            let fresh_extra = batch
                .extra
                .iter()
                .filter(|request| {
                    !checks.runs(&request.profile_id)
                        && (batch.refresh
                            || forced_pending(request)
                            || owed_extra.contains(&request.profile_id)
                            || probed_extra.get(&request.profile_id)
                                != Some(&request.cache_identity()))
                })
                .filter(|request| !on_hold(quotas.report(&request.profile_id), now))
                .cloned()
                .collect::<Vec<_>>();
            // A batch that only changed the profile set and finds nothing due
            // is not a cycle. A requested refresh always is, so the person's
            // notice can end.
            if due.is_empty() && !batch.refresh && fresh_extra.is_empty() && owed_starts.is_empty()
            {
                if !checks.report_finished(&updates_tx).await {
                    break;
                }
                continue;
            }
            let generation = batch.generation;
            let forced = batch.refresh;
            batch.refresh = false;
            // A running check may predate the request that asks for a new
            // one, so that request waits for the check after it: a named
            // request stays unanswered, and a refresh-all owes the profile a
            // re-check, outside any cycle for a one-shot extra.
            for (profile_id, sequence) in &batch.forced_probes {
                if !checks.runs(profile_id) {
                    consumed_forced.insert(profile_id.clone(), *sequence);
                }
            }
            if forced {
                for request in &batch.extra {
                    if checks.runs(&request.profile_id) {
                        checks.owed.entry(request.profile_id.clone()).or_default();
                    }
                }
            }
            let owed_now = if forced {
                batch
                    .profiles
                    .iter()
                    .filter(|request| checks.runs(&request.profile_id))
                    .map(|request| request.profile_id.clone())
                    .collect()
            } else {
                Vec::new()
            };
            let cycle = !due.is_empty() || forced;
            if cycle || !owed_starts.is_empty() {
                let profile_ids = owed_starts
                    .iter()
                    .map(|(request, _)| request)
                    .chain(&due)
                    .map(|request| request.profile_id.clone())
                    .collect::<Vec<_>>();
                if updates_tx
                    .send(QuotaUpdate::Refreshing { profile_ids })
                    .await
                    .is_err()
                {
                    tracing::debug!("quota update consumer closed before refresh started");
                    break;
                }
            }
            for (request, cycles) in owed_starts {
                checks.start(&mut quotas, request, cycles);
            }
            if cycle {
                let number = checks.open_cycle(generation, owed_now);
                for request in due {
                    checks.start(&mut quotas, request, [number].into());
                }
            }
            for request in fresh_extra {
                // A changed identity is a different account: its cached
                // client and report belong to the old one.
                let identity = request.cache_identity();
                let previous = probed_extra.insert(request.profile_id.clone(), identity.clone());
                // A profile listed both ways is checked once, by its cycle.
                if checks.runs(&request.profile_id) {
                    continue;
                }
                if previous.is_some_and(|previous| previous != identity) {
                    quotas.forget(&request.profile_id).await;
                }
                // One-shot probes report individually; they are not a cycle.
                checks.start(&mut quotas, request, Default::default());
            }
            // Only after this round started what it owed: a check that just
            // finished may have released a request its cycle waits for.
            if !checks.report_finished(&updates_tx).await {
                break;
            }
        }
        // Stop the idle clients first: a hung check must not keep them alive.
        quotas.shutdown().await;
        checks.drain().await;
    });
    (profiles_tx, updates_rx)
}

/// The least a profile's renewal task waits after a check. A grant whose
/// login is already due again after a renewal would otherwise renew in a
/// loop. This is a back-off, not a limit: the due time otherwise decides.
const CLAUDE_GRANT_MINIMUM_WAIT: Duration = Duration::from_secs(5);

/// What a grant renewal runs, and the handoff gate it takes admission from.
#[derive(Clone)]
pub(super) struct GrantRenewal {
    pub(super) launcher: mj_controller::claude_usage::ClaudeLauncher,
    pub(super) gate: Arc<mj_controller::upgrade::Gate>,
}

/// Keep every Claude profile's grant renewed (#1490): the daemon is the only
/// refresher, because session copies hold no refresh token. This task is the
/// one owner of that decision. It follows the same batches as the quota
/// poller (`profiles` and `grants`) and runs one task per profile request, so
/// a slow renewal never delays another profile's. `recheck` is how long a task
/// sleeps at most, so a login file replaced behind its back is seen within one
/// interval. Task failures are logged.
pub(super) fn spawn_claude_grant_refresher(
    mut batches: tokio::sync::watch::Receiver<QuotaRefreshBatch>,
    recheck: Duration,
    renewal: GrantRenewal,
    updates: Option<tokio::sync::mpsc::Sender<QuotaUpdate>>,
) {
    mj_core::runtime::spawn(async move {
        let mut tasks = tokio::task::JoinSet::new();
        let mut running: std::collections::BTreeMap<tokio::task::Id, QuotaRefreshRequest> =
            Default::default();
        loop {
            let batch = batches.borrow_and_update().clone();
            for request in batch.profiles.iter().chain(&batch.grants) {
                if running.values().any(|running| running == request) {
                    continue;
                }
                let handle = tasks.spawn(renew_claude_grant_when_due(
                    request.clone(),
                    batches.clone(),
                    recheck,
                    renewal.clone(),
                    updates.clone(),
                ));
                running.insert(handle.id(), request.clone());
            }
            tokio::select! {
                changed = batches.changed() => {
                    if changed.is_err() {
                        break;
                    }
                }
                Some(joined) = tasks.join_next_with_id(), if !tasks.is_empty() => {
                    match joined {
                        // The task saw its request leave or change.
                        Ok((id, ())) => {
                            running.remove(&id);
                        }
                        // A panicked task stays listed, so it is not restarted
                        // in a loop; its request changing replaces it.
                        Err(error) => tracing::error!(
                            %error,
                            "a Claude grant renewal task failed; it is not restarted until its profile changes"
                        ),
                    }
                }
            }
        }
        // The feed closed: let renewals in flight finish rather than cut a
        // refresh-token exchange short.
        while let Some(joined) = tasks.join_next().await {
            if let Err(error) = joined {
                tracing::error!(%error, "a Claude grant renewal task failed");
            }
        }
    });
}

/// One profile's renewal loop. Each wake reads the login file again through
/// [`mj_controller::quota::refresh_claude_grant`], remembering its previous due
/// time to detect a login changed by another process. It ends when the profile
/// leaves the batch or is configured differently.
pub(super) async fn renew_claude_grant_when_due(
    request: QuotaRefreshRequest,
    mut batches: tokio::sync::watch::Receiver<QuotaRefreshBatch>,
    recheck: Duration,
    renewal: GrantRenewal,
    updates: Option<tokio::sync::mpsc::Sender<QuotaUpdate>>,
) {
    let mut previous_due_at_ms = None;
    // Whether the last check was a refusal, so the end of one is announced.
    let mut was_refused = false;
    loop {
        let (current, rejected_logins) = {
            let batch = batches.borrow_and_update();
            let current = batch
                .profiles
                .iter()
                .chain(&batch.grants)
                .find(|candidate| candidate.profile_id == request.profile_id)
                .cloned();
            (
                current,
                batch
                    .rejected_logins
                    .get(&request.profile_id)
                    .cloned()
                    .unwrap_or_default(),
            )
        };
        if current.as_ref() != Some(&request) {
            return;
        }
        let now_ms = mj_core::clock::epoch_millis();
        let check = mj_controller::quota::refresh_claude_grant(
            &request,
            now_ms,
            &renewal.launcher,
            &renewal.gate,
            &rejected_logins,
        )
        .await;
        // The refusal itself is recorded by the slot's renewal owner; this only
        // tells the person, and tells them no more once the login changed.
        let is_refused = matches!(
            check,
            mj_controller::quota::ClaudeGrantCheck::Refused { .. }
        );
        // A failed or deferred check says nothing about the refusal.
        let settled = !matches!(
            check,
            mj_controller::quota::ClaudeGrantCheck::Failed
                | mj_controller::quota::ClaudeGrantCheck::Deferred
        );
        let refusal_news = is_refused || (was_refused && settled);
        if settled {
            was_refused = is_refused;
        }
        let due_at_ms = match check {
            mj_controller::quota::ClaudeGrantCheck::Waiting { due_at_ms }
            | mj_controller::quota::ClaudeGrantCheck::Renewed { due_at_ms } => due_at_ms,
            _ => None,
        };
        let login_changed = due_at_ms
            .zip(previous_due_at_ms)
            .is_some_and(|(current, previous)| current != previous);
        if due_at_ms.is_some() {
            previous_due_at_ms = due_at_ms;
        }
        if let Some(updates) = &updates
            && !matches!(
                check,
                mj_controller::quota::ClaudeGrantCheck::NotApplicable
                    | mj_controller::quota::ClaudeGrantCheck::Deferred
            )
            && (!rejected_logins.is_empty()
                || login_changed
                || refusal_news
                || matches!(
                    check,
                    mj_controller::quota::ClaudeGrantCheck::Renewed { .. }
                ))
            && updates
                .send(QuotaUpdate::ClaudeGrant {
                    request: request.clone(),
                    check,
                    login_changed,
                    rejected_logins: rejected_logins.clone(),
                })
                .await
                .is_err()
        {
            return;
        }
        // Applicability follows from the request, so only a changed batch can
        // alter it. No login or refresh token yet, no readable expiry, a
        // deferral or a failed renewal: look again after one interval.
        let state = match check {
            mj_controller::quota::ClaudeGrantCheck::NotApplicable => {
                mj_core::credentials::RenewalState::NotApplicable
            }
            mj_controller::quota::ClaudeGrantCheck::Waiting {
                due_at_ms: Some(at_ms),
            }
            | mj_controller::quota::ClaudeGrantCheck::Renewed {
                due_at_ms: Some(at_ms),
            } => mj_core::credentials::RenewalState::Due { at_ms },
            _ => mj_core::credentials::RenewalState::Unscheduled,
        };
        // The check may have waited for a lock and run an exchange: the wait
        // is measured from now, not from when the check began.
        let wait = mj_core::credentials::renewal_wake(
            state,
            mj_core::clock::epoch_millis(),
            recheck,
            CLAUDE_GRANT_MINIMUM_WAIT,
        );
        let sleep = async {
            match wait {
                Some(wait) => tokio::time::sleep(wait).await,
                None => std::future::pending().await,
            }
        };
        tokio::select! {
            _ = sleep => {}
            changed = batches.changed() => {
                if changed.is_err() {
                    return;
                }
            }
        }
    }
}

/// Bring the manager in line with a new batch: drop profiles that left or
/// changed, and adopt the stored report of each new one when it is still
/// current. Reports whether the consumer is still listening.
async fn adopt_profiles(
    quotas: &mut QuotaManager,
    identities: &mut std::collections::BTreeMap<String, String>,
    batch: &QuotaRefreshBatch,
    cache: &QuotaCacheLoader,
    updates: &tokio::sync::mpsc::Sender<QuotaUpdate>,
) -> bool {
    let keep = batch
        .profiles
        .iter()
        .chain(&batch.extra)
        .map(|request| request.profile_id.clone())
        .collect::<std::collections::BTreeSet<_>>();
    identities.retain(|id, _| keep.contains(id));
    quotas.retain_profiles(&keep).await;
    for request in &batch.profiles {
        let identity = request.cache_identity();
        if identities.get(&request.profile_id) == Some(&identity) {
            continue;
        }
        identities.insert(request.profile_id.clone(), identity.clone());
        quotas.forget(&request.profile_id).await;
        let load = cache.clone();
        let for_request = request.clone();
        let stored = match mj_core::runtime::spawn_blocking(move || load(&for_request)).await {
            Ok(stored) => stored,
            Err(error) => {
                tracing::warn!(%error, "stored quota read task failed");
                None
            }
        };
        let Some(stored) = stored.filter(|report| {
            report.error.is_none() && next_probe_at(Some(report)) > epoch_seconds()
        }) else {
            continue;
        };
        tracing::debug!(
            profile_id = %request.profile_id,
            refreshed_at = stored.refreshed_at_epoch_seconds,
            "using the stored quota report; the next probe waits for it to age"
        );
        quotas.seed(stored.clone());
        let outcome = QuotaRefreshOutcome {
            cache_identity: identity,
            report: stored,
            credentials_changed: false,
        };
        if updates.send(QuotaUpdate::Report(outcome)).await.is_err() {
            return false;
        }
    }
    true
}

/// The quota checks the poller has started, and the cycles waiting on them.
///
/// Which cycles wait for which profile lives only on the checks: a cycle is
/// finished once no running or owed check names it.
#[derive(Default)]
struct ProfileChecks {
    tasks: tokio::task::JoinSet<mj_controller::quota::ProbeResult>,
    /// Each running check, by profile: the map holds one per profile.
    running: std::collections::BTreeMap<String, RunningCheck>,
    /// Profiles a refresh-all asked for while their check ran, which may
    /// predate the request: the cycles that wait for the check after it,
    /// none for a one-shot extra.
    owed: std::collections::BTreeMap<String, std::collections::BTreeSet<u64>>,
    /// Cycles not reported finished yet, oldest first: each by its own
    /// number (several can share a batch generation) and its generation.
    open: std::collections::VecDeque<(u64, u64)>,
    next_cycle: u64,
}

struct RunningCheck {
    task: tokio::task::Id,
    request: QuotaRefreshRequest,
    /// The cycles this check answers, by number.
    cycles: std::collections::BTreeSet<u64>,
}

impl ProfileChecks {
    fn runs(&self, profile_id: &str) -> bool {
        self.running.contains_key(profile_id)
    }

    /// Start a check for a profile with none running, answering `cycles`.
    fn start(
        &mut self,
        quotas: &mut QuotaManager,
        request: QuotaRefreshRequest,
        cycles: std::collections::BTreeSet<u64>,
    ) {
        let std::collections::btree_map::Entry::Vacant(slot) =
            self.running.entry(request.profile_id.clone())
        else {
            // Callers start only profiles with no check running.
            debug_assert!(false, "a second quota check for {}", request.profile_id);
            tracing::error!(profile_id = %request.profile_id, "refusing a second concurrent quota check");
            return;
        };
        let task = self.tasks.spawn(quotas.start_probe(request.clone())).id();
        slot.insert(RunningCheck {
            task,
            request,
            cycles,
        });
    }

    /// Open a cycle for `generation` that waits on `owed`: running checks it
    /// repeats once they end. Returns its number, which its own checks name.
    fn open_cycle(&mut self, generation: u64, owed: Vec<String>) -> u64 {
        let cycle = self.next_cycle;
        self.next_cycle += 1;
        for profile_id in owed {
            self.owed.entry(profile_id).or_default().insert(cycle);
        }
        self.open.push_back((cycle, generation));
        cycle
    }

    /// Apply one finished check. Every check ends in a report, recorded only
    /// for a profile whose identity is still the one checked, so the
    /// consumer's probing set follows reports alone. Reports whether the
    /// consumer is still listening.
    async fn finish(
        &mut self,
        joined: Result<
            (tokio::task::Id, mj_controller::quota::ProbeResult),
            tokio::task::JoinError,
        >,
        quotas: &mut QuotaManager,
        batch: &QuotaRefreshBatch,
        updates: &tokio::sync::mpsc::Sender<QuotaUpdate>,
    ) -> bool {
        let (task, result) = match joined {
            Ok((task, result)) => (task, Ok(result)),
            Err(error) => {
                tracing::warn!(%error, "quota refresh task failed");
                let message = format!("the quota check failed: {error}");
                (error.id(), Err(message))
            }
        };
        // A handful of profiles: a scan is the simplest lookup.
        let Some(profile_id) = self
            .running
            .iter()
            .find(|(_, check)| check.task == task)
            .map(|(profile_id, _)| profile_id.clone())
        else {
            // Every started task is in `running` until it is joined here.
            debug_assert!(false, "a quota check finished that was never started");
            tracing::error!("a quota check finished that the poller never started");
            if let Ok(result) = result {
                drop(result.discard().await);
            }
            return true;
        };
        let RunningCheck { request, .. } = self
            .running
            .remove(&profile_id)
            .expect("the check was found running above");
        // A profile that changed or left while its check ran gets nothing
        // recorded from it; its current identity is checked once this ends.
        let current = batch.profiles.iter().chain(&batch.extra).any(|current| {
            current.profile_id == profile_id && current.cache_identity() == request.cache_identity()
        });
        let outcome = match (result, current) {
            (Ok(result), true) => quotas.finish_probe(result),
            (Ok(result), false) => {
                tracing::debug!(%profile_id, "a quota check finished for a changed profile");
                result.discard().await
            }
            (Err(message), true) => quotas.fail_probe(&request, &message),
            (Err(message), false) => mj_controller::quota::failed_check(&request, &message),
        };
        if updates.send(QuotaUpdate::Report(outcome)).await.is_err() {
            tracing::debug!("quota update consumer closed while reporting a profile");
            return false;
        }
        true
    }

    /// Report the open cycles that no running or owed check names any more,
    /// in the order they opened, as the serial poller did: a cycle that opened
    /// after a refresh's cannot end its notice first. Reports whether the
    /// consumer is still listening.
    async fn report_finished(&mut self, updates: &tokio::sync::mpsc::Sender<QuotaUpdate>) -> bool {
        while let Some(&(cycle, generation)) = self.open.front() {
            let waits = self
                .running
                .values()
                .any(|check| check.cycles.contains(&cycle))
                || self.owed.values().any(|cycles| cycles.contains(&cycle));
            if waits {
                break;
            }
            self.open.pop_front();
            if updates
                .send(QuotaUpdate::Finished { generation })
                .await
                .is_err()
            {
                tracing::debug!(
                    generation,
                    "quota update consumer closed before refresh completed"
                );
                return false;
            }
        }
        true
    }

    /// Let every running check end, so a login it is rotating is written
    /// before its client stops.
    async fn drain(&mut self) {
        while let Some(joined) = self.tasks.join_next().await {
            match joined {
                Ok(result) => drop(result.discard().await),
                Err(error) => tracing::warn!(%error, "quota refresh task failed"),
            }
        }
    }
}

/// What the daemon wants to tell the user about a background image download.
///
/// The refresher logs every detail; these are the few moments worth a notice
/// in the dashboard, because the person's first session waits on them.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ImageRefreshReport {
    /// A download has just begun.
    Started { host: String, image: String },
    /// A download finished and left the host with the image.
    Pulled { host: String, image: String },
    /// A download failed. Reported once per distinct error, not once an hour.
    Failed {
        host: String,
        image: String,
        error: String,
    },
}

/// Download every configured container image the host lacks, and keep the
/// ones that track a moving tag current, away from any session launch.
///
/// The first pass runs shortly after the daemon starts, which is what spares
/// the person's first session a multi-gigabyte download. Config is read on
/// every tick rather than once, so a config reload changes what gets
/// downloaded without a daemon restart. Hosts refresh concurrently; each host
/// runs its own commands in order.
///
/// `report` is how the daemon speaks: it is called from the blocking download
/// threads as well as from this task, so it must be cheap and must not block.
pub fn spawn_image_refresher(
    config: impl Fn() -> mj_core::config::Config + Send + 'static,
    report: impl Fn(ImageRefreshReport) + Send + Sync + 'static,
    apple_container_settled: tokio_util::sync::CancellationToken,
    cancellation: tokio_util::sync::CancellationToken,
) -> mj_core::runtime::JoinHandle<()> {
    let report: Arc<dyn Fn(ImageRefreshReport) + Send + Sync> = Arc::new(report);
    mj_core::runtime::spawn(async move {
        let mut interval = tokio::time::interval_at(
            tokio::time::Instant::now() + IMAGE_REFRESH_DELAY,
            IMAGE_REFRESH_INTERVAL,
        );
        // A refresh slower than the interval collapses the ticks it missed
        // instead of stacking a second pull behind the first.
        interval.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        // The last error reported for each host and image. An unreachable
        // host must not produce the same notice every hour.
        let mut last_failures: BTreeMap<String, String> = BTreeMap::new();
        loop {
            tokio::select! {
                // Quitting wins over a tick that came due during a long
                // refresh, so shutdown never starts one more pull.
                biased;
                _ = cancellation.cancelled() => return,
                _ = interval.tick() => {
                    refresh_images(
                        config(),
                        &report,
                        &mut last_failures,
                        &apple_container_settled,
                        &cancellation,
                    )
                    .await;
                }
            }
        }
    })
}

/// The key that identifies one host's copy of one image, for failure
/// suppression.
fn refresh_key(host: &str, image: &str) -> String {
    format!("{host}|{image}")
}

/// Report a failed download once, and stay quiet while it keeps failing the
/// same way.
///
/// A host that is simply offline fails identically every hour, and a notice
/// an hour would be noise. A different error is new information, and so is a
/// failure after a success, which is why success clears the record.
pub(super) fn record_refresh_result(
    last_failures: &mut BTreeMap<String, String>,
    host: &str,
    image: &str,
    error: Option<String>,
    report: &dyn Fn(ImageRefreshReport),
) {
    let key = refresh_key(host, image);
    let Some(error) = error else {
        last_failures.remove(&key);
        return;
    };
    if last_failures.get(&key) == Some(&error) {
        return;
    }
    last_failures.insert(key, error.clone());
    report(ImageRefreshReport::Failed {
        host: host.to_owned(),
        image: image.to_owned(),
        error,
    });
}

/// Whether a local image host's engine can be run at all.
///
/// Only local hosts are checked: a remote host's engine lives on the other
/// side of ssh, and a failure there is real news about that host.
pub(super) fn local_engine_installed(host: &ImageHost, path: Option<&std::ffi::OsStr>) -> bool {
    match host {
        ImageHost::LocalPodman | ImageHost::LocalDocker | ImageHost::AppleContainer => {
            mj_controller::targets::program_on_path(host.engine(), path)
        }
        ImageHost::SshPodman(_)
        | ImageHost::SshDocker(_)
        | ImageHost::SshAppleContainer(_)
        | ImageHost::SshNitro(_) => true,
    }
}

/// Whether a host's engine is up, so a background refresh may use it.
///
/// A refresh is a chore, not a launch: it only observes Apple's service and
/// never starts one the user stopped. The next launch preflight starts it
/// when a session needs it.
pub(super) fn host_is_running(host: &ImageHost, executor: &impl CommandExecutor) -> Result<bool> {
    match host {
        ImageHost::AppleContainer => {
            use mj_controller::targets::{AppleContainerStatus, apple_container_runtime_status};
            match apple_container_runtime_status(None, executor)? {
                AppleContainerStatus::Running => Ok(true),
                AppleContainerStatus::Stopped { .. } => Ok(false),
                AppleContainerStatus::Broken { status, detail } => {
                    anyhow::bail!("Apple container status failed with status {status}: {detail}")
                }
            }
        }
        _ => Ok(true),
    }
}

/// One host's turn in a refresh tick. Answers `None` when there is nothing to
/// record: the host is stopped, or the daemon is leaving.
pub(super) fn refresh_one_host(
    refresh: ImageRefresh,
    executor: &impl CommandExecutor,
    report: &dyn Fn(ImageRefreshReport),
) -> Option<(String, String, Option<String>)> {
    let host = refresh.host.label();
    // `None` means the host's engine is stopped: nothing to refresh.
    let outcome = host_is_running(&refresh.host, executor).and_then(|running| {
        if !running {
            return Ok(None);
        }
        refresh_prepared_host_image(&refresh, executor, report).map(Some)
    });
    let error = match outcome {
        Ok(Some(_)) => None,
        Ok(None) => {
            tracing::debug!(
                host,
                image = refresh.image,
                "the container engine is not running; skipping the image refresh"
            );
            return None;
        }
        Err(error) if executor.cancellation_requested() => {
            // The daemon is leaving. That is not a fault of the host,
            // and it is not news for the user either.
            tracing::debug!(
                host,
                image = refresh.image,
                error = format!("{error:#}"),
                "container image refresh cancelled"
            );
            return None;
        }
        Err(error) => {
            tracing::warn!(
                host,
                image = refresh.image,
                error = format!("{error:#}"),
                "could not refresh a container image"
            );
            Some(format!("{error:#}"))
        }
    };
    Some((host, refresh.image, error))
}

/// Finish the host's pull batch before reconciling the Nitro tag store.
pub(super) fn refresh_host_images(
    host: &ImageHost,
    plan: mj_controller::targets::ImageRefreshPlan,
    executor: &impl CommandExecutor,
    report: &dyn Fn(ImageRefreshReport),
) -> Vec<(String, String, Option<String>)> {
    let results: Vec<_> = plan
        .pulls
        .into_iter()
        .take_while(|_| !executor.cancellation_requested())
        .filter_map(|refresh| refresh_one_host(refresh, executor, report))
        .collect();
    if matches!(host, ImageHost::SshNitro(_)) && !executor.cancellation_requested() {
        let mut args = vec![host.engine().into(), "maintain".into()];
        // Configuration owns the keep set, even when a pull fails. Removing
        // obsolete tags can free the space a failed pull needs to succeed.
        for image in plan.keep_images {
            args.extend(["--keep-image".into(), image]);
        }
        if let Some(budget) = plan.mbx_cache_budget {
            args.push(format!("--mbx-cache-budget={budget}"));
        }
        let command = host.command(args, "reconcile Nitro sandbox images".into());
        if let Err(error) = run_refresh_command(&command, executor)
            && !executor.cancellation_requested()
        {
            tracing::warn!(
                host = host.label(),
                error = format!("{error:#}"),
                "could not reconcile Nitro sandbox images"
            );
        }
    }
    results
}

pub(super) async fn refresh_images(
    config: mj_core::config::Config,
    report: &Arc<dyn Fn(ImageRefreshReport) + Send + Sync>,
    last_failures: &mut BTreeMap<String, String>,
    apple_container_settled: &tokio_util::sync::CancellationToken,
    cancellation: &tokio_util::sync::CancellationToken,
) {
    // Pulls are restartable preparation. Shutdown cancels their subprocesses;
    // the next daemon discovers any image still missing or out of date.
    let cancelled = Arc::new(AtomicBool::new(false));
    let mut hosts = tokio::task::JoinSet::new();
    let mut groups: Vec<(ImageHost, Vec<String>)> = Vec::new();
    for (id, target) in &config.targets {
        let Some((host, _)) = target.image_host() else {
            continue;
        };
        if let Some((_, targets)) = groups.iter_mut().find(|(existing, _)| *existing == host) {
            targets.push(id.clone());
        } else {
            groups.push((host, vec![id.clone()]));
        }
    }
    let config = Arc::new(config);
    for (host, targets) in groups {
        // The default configuration may name engines that are not installed.
        if !local_engine_installed(&host, std::env::var_os("PATH").as_deref()) {
            tracing::debug!(
                host = host.label(),
                "container engine is not installed; skipping the image refresh"
            );
            continue;
        }
        let executor = CancellableProcessExecutor::new(cancelled.clone());
        let report = report.clone();
        let config = config.clone();
        hosts.spawn(refresh_host_after_startup(
            matches!(host, ImageHost::AppleContainer),
            apple_container_settled.clone(),
            cancellation.clone(),
            move || {
                let result = plan_host_refresh(&config, &host, &targets, &executor);
                match result {
                    Ok(plan) => refresh_host_images(&host, plan, &executor, &*report),
                    Err(error) if !executor.cancellation_requested() => {
                        tracing::warn!(
                            host = host.label(),
                            error = format!("{error:#}"),
                            "could not prepare the host image refresh"
                        );
                        targets
                            .iter()
                            .map(|target| {
                                let image = config.targets[target]
                                    .container()
                                    .expect("a container target")
                                    .image
                                    .clone();
                                (host.label(), image, Some(format!("{error:#}")))
                            })
                            .collect()
                    }
                    Err(_) => Vec::new(),
                }
            },
        ));
    }
    let mut cancelling = false;
    loop {
        tokio::select! {
            biased;
            _ = cancellation.cancelled(), if !cancelling => {
                cancelling = true;
                cancelled.store(true, Ordering::Release);
            }
            joined = hosts.join_next() => match joined {
                None => return,
                Some(Ok(None)) => {}
                Some(Ok(Some(results))) => {
                    for (host, image, error) in results {
                        record_refresh_result(last_failures, &host, &image, error, &**report);
                    }
                }
                Some(Err(error)) => {
                    tracing::warn!(%error, "container image refresh task failed");
                }
            },
        }
    }
}

fn plan_host_refresh(
    config: &mj_core::config::Config,
    host: &ImageHost,
    target_ids: &[String],
    executor: &impl CommandExecutor,
) -> Result<mj_controller::targets::ImageRefreshPlan> {
    let mut native_platform = None;
    if let ImageHost::SshNitro(ssh) = host {
        if let Some(target) = target_ids
            .iter()
            .map(|id| &config.targets[id])
            .find(|target| {
                target
                    .container()
                    .is_some_and(|container| container.platform.is_none())
            })
        {
            native_platform = Some(mj_controller::targets::session_image_platform(
                target, executor,
            )?);
        }
        mj_controller::controller::ensure_microvm_engine(ssh, executor)?;
    }
    Ok(mj_controller::targets::image_refresh_plan(
        config,
        target_ids.iter().map(String::as_str),
        native_platform.as_deref(),
    ))
}

/// The local Apple container refresh waits for daemon startup's start of the
/// service to finish. Every other host starts at once.
pub(super) async fn refresh_host_after_startup<T: Send + 'static>(
    waits_for_apple: bool,
    apple_container_settled: tokio_util::sync::CancellationToken,
    cancellation: tokio_util::sync::CancellationToken,
    run: impl FnOnce() -> T + Send + 'static,
) -> Option<T> {
    if waits_for_apple {
        tokio::select! {
            biased;
            _ = cancellation.cancelled() => return None,
            _ = apple_container_settled.cancelled() => {}
        }
    }
    // ProcessExecutor is synchronous, and a pull is long: it belongs on a
    // blocking thread, never on the runtime.
    match mj_core::runtime::spawn_blocking(run).await {
        Ok(result) => Some(result),
        Err(error) => {
            tracing::warn!(%error, "container image refresh task failed");
            None
        }
    }
}

/// What one host's refresh of one image did.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum ImageRefreshOutcome {
    /// The host already had the image and this target only wants it present,
    /// so nothing was downloaded.
    Present,
    /// A pull ran and the host's copy did not change.
    Unchanged,
    /// A pull ran and left the host with a different image.
    Pulled { id: String },
}

/// Pull one image on one host, then drop whatever that unlinked.
///
/// The image id before and after says whether the pull actually changed
/// anything, which is the only part worth an `info` line. An image that is
/// only downloaded when absent skips the pull, and the prune with it, as soon
/// as the host reports a copy.
///
/// `report` is told when a download actually starts and when one leaves the
/// host with a new image, so the user hears about the wait they are in rather
/// than about every hourly check. The same gate covers background refreshes,
/// explicit preloads, and session launches, including other mj processes.
///
/// A Nitro host's engine is the worker binary. Explicit preloads install it
/// here, while the poller installs it once for the whole host.
pub fn refresh_host_image(
    refresh: &ImageRefresh,
    executor: &impl CommandExecutor,
    report: &dyn Fn(ImageRefreshReport),
) -> Result<ImageRefreshOutcome> {
    if let ImageHost::SshNitro(ssh) = &refresh.host {
        mj_controller::controller::ensure_microvm_engine(ssh, executor)?;
    }
    refresh_prepared_host_image(refresh, executor, report)
}

pub fn refresh_prepared_host_image(
    refresh: &ImageRefresh,
    executor: &impl CommandExecutor,
    report: &dyn Fn(ImageRefreshReport),
) -> Result<ImageRefreshOutcome> {
    let lock = mj_controller::image_pull_gate::image_pull_mutex(&refresh.host, &refresh.image);
    let _guard = mj_controller::image_pull_gate::hold_image_pull(
        &lock,
        || executor.cancellation_requested(),
        || {},
    )?;
    let host = refresh.host.label();
    let cached = image_id(&refresh.image_id, executor);
    if refresh.when == RefreshWhen::WhenAbsent && cached.is_some() {
        tracing::debug!(
            host,
            image = refresh.image,
            "the host already has this container image"
        );
        return Ok(ImageRefreshOutcome::Present);
    }
    // Only a host with no copy is about to download for real. An hourly
    // refresh of a moving tag usually finds nothing newer, and announcing it
    // every hour would be noise.
    if cached.is_none() {
        report(ImageRefreshReport::Started {
            host: host.clone(),
            image: refresh.image.clone(),
        });
    }
    run_refresh_command(&refresh.pull, executor)?;
    let pulled = image_id(&refresh.image_id, executor);
    let outcome = if pulled.is_some() && (cached.is_none() || pulled != cached) {
        let id = pulled.unwrap_or_default();
        tracing::info!(
            host,
            image = refresh.image,
            id,
            "pulled a newer container image"
        );
        report(ImageRefreshReport::Pulled {
            host,
            image: refresh.image.clone(),
        });
        ImageRefreshOutcome::Pulled { id }
    } else {
        tracing::debug!(
            host,
            image = refresh.image,
            "container image is already current"
        );
        ImageRefreshOutcome::Unchanged
    };
    if cached.is_some() && !matches!(refresh.host, ImageHost::SshNitro(_)) {
        run_refresh_command(&refresh.prune, executor)?;
    }
    Ok(outcome)
}

/// The host's id for an image, or `None` when it has no copy of it yet. A
/// missing image is the ordinary first-pull case, not a fault.
pub(super) fn image_id(command: &CommandSpec, executor: &impl CommandExecutor) -> Option<String> {
    let output = executor.execute(command).ok()?;
    if output.status != 0 {
        return None;
    }
    let id = String::from_utf8_lossy(&output.stdout).trim().to_owned();
    (!id.is_empty()).then_some(id)
}

pub(super) fn run_refresh_command(
    command: &CommandSpec,
    executor: &impl CommandExecutor,
) -> Result<()> {
    let output = executor.execute(command)?;
    if output.status != 0 {
        bail!(
            "{} failed with status {}: {}",
            command.purpose,
            output.status,
            String::from_utf8_lossy(&output.stderr).trim()
        );
    }
    Ok(())
}

/// Whether a refresh the person asked for is over. `pending_cycles` is the
/// daemon's finished-cycle count at the moment of the request, and
/// `finished_cycles` is its count now. A cycle that began before the request
/// can end first and complete the notice early; the report itself is what the
/// row shows, so that is harmless.
pub fn complete_manual_quota_refresh(
    pending_cycles: &mut Option<u64>,
    finished_cycles: u64,
) -> bool {
    if !pending_cycles.is_some_and(|pending| finished_cycles > pending) {
        return false;
    }
    *pending_cycles = None;
    true
}
