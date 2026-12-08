//! The daemon owns delegation; control surfaces only observe its effects.
use crate::daemon::RuntimeState;
use crate::server_runtime::api::ApiBackend;
use anyhow::{Context, Result};
use mj_controller::database::StoredDelegationResult;
use mj_controller::session_manager::{
    DelegationObservation, DelegationUpdates, SessionManagerControl,
};
use mj_core::subagent::SubagentToolAction;
use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::{Duration, Instant};
use tokio_util::sync::CancellationToken;
mod dispatch;
mod policy;
use dispatch::{Identity, Job, SubagentDispatch};
pub(crate) use policy::Services;

enum ChildCompletion {
    Settled,
    RetryPark,
    /// The child's own review is open, so its ended turn is not yet a missing
    /// handback. The verdict wakes the child; this checks again if the review
    /// ends without waking it (a cancel).
    AwaitingReview,
    /// The child is a orchestrator with live depth-2 workers or undelivered
    /// `SubagentFinished` mail; no handback reminder, no parent notice, no park.
    AwaitingChildren,
    /// The daemon began handing off before the completion could be admitted;
    /// the next daemon settles the child.
    Draining,
    /// The child ended its reminder turn waiting for processes it started: no
    /// report, no park. Judged again at `recheck_at_ms` (the give-up deadline,
    /// or sooner while a harness turn of the child's own may be about to
    /// open), or when the worker publishes a change.
    Held {
        recheck_at_ms: i64,
    },
    /// The reviewer's turn ended while its worker still holds a handback the
    /// daemon has not executed. The worker's queue owns that request, so the
    /// child is not yet missing a handback. Judged again when the handback
    /// executes or the child's next observation retires the request.
    AwaitingHandback,
    /// A hold follow-up was sent or is queued. Judged again at the child's
    /// next observation, which is how a follow-up the queue dropped is seen.
    FollowUpSent,
    /// The parent was told, but the child's processes are still running, so
    /// the park waits until the parent's turn that received the report ends.
    /// Judged again when the parent's observation changes.
    ParkAfterParentTurn {
        parent: String,
    },
}

/// How many observations each session has published, so a completion can tell
/// whether the sessions it judged have changed since.
#[derive(Clone, Default)]
struct ObservationVersions(BTreeMap<String, u64>);

impl ObservationVersions {
    fn bump(&mut self, session: &str) {
        *self.0.entry(session.to_owned()).or_default() += 1;
    }

    /// Whether the child, or its parent when given, published an observation
    /// after `judged` was taken.
    fn changed_since(&self, judged: &Self, child: &str, parent: Option<&String>) -> bool {
        let moved = |id: &str| self.0.get(id) != judged.0.get(id);
        moved(child) || parent.is_some_and(|parent| moved(parent))
    }
}

/// First wait after a child completion fails or finds the child busy.
const COMPLETION_RETRY_BASE: Duration = Duration::from_secs(1);
/// A completion that keeps failing is tried this rarely (#1456): reviewer
/// completion reaches the worker restart queue, which a flat 1 s retry kept full.
const COMPLETION_FAILURE_CAP: Duration = Duration::from_secs(300);
/// A busy child is polled more often: it is working, not failing.
const COMPLETION_BUSY_CAP: Duration = Duration::from_secs(30);

/// When one child outcome's completion may run again, and how it has been
/// going. Settling the child forgets it; a later outcome starts afresh.
struct CompletionRetry {
    ordinal: u64,
    /// When to try again; `None` waits for an observation that clears it.
    at: Option<Instant>,
    /// Any new observation of the child ends the wait.
    until_observed: bool,
    failures: u32,
    last_failure: Option<String>,
}

impl CompletionRetry {
    /// Schedules the next attempt after `previous`. `failure` is the error of
    /// an attempt that failed, or `None` when the child was only busy. Returns
    /// whether the failure is news (the first, or a different cause), so a
    /// persistent failure is warned about once rather than at every retry.
    fn schedule(
        previous: Option<Self>,
        ordinal: u64,
        now: Instant,
        failure: Option<String>,
    ) -> (Self, bool) {
        let (failures, last_failure) = previous
            .filter(|item| item.ordinal == ordinal)
            .map_or((0, None), |item| (item.failures, item.last_failure));
        let failures = failures.saturating_add(1);
        let (cap, report, last_failure) = match failure {
            Some(failure) => (
                COMPLETION_FAILURE_CAP,
                last_failure.as_ref() != Some(&failure),
                Some(failure),
            ),
            None => (COMPLETION_BUSY_CAP, false, last_failure),
        };
        let delay = mj_controller::backoff::backoff_delay(COMPLETION_RETRY_BASE, cap, failures);
        (
            Self {
                ordinal,
                at: Some(now + delay),
                until_observed: false,
                failures,
                last_failure,
            },
            report,
        )
    }

    /// A completion that is waiting on a fact, not failing: it runs again at
    /// `at`, or when an observation clears this entry.
    fn waiting(ordinal: u64, at: Option<Instant>) -> Self {
        Self {
            ordinal,
            at,
            until_observed: true,
            failures: 0,
            last_failure: None,
        }
    }

    fn holds(&self, ordinal: u64, now: Instant) -> bool {
        self.ordinal == ordinal && self.at.is_none_or(|at| at > now)
    }
}

#[derive(Clone, Debug)]
pub(crate) struct DelegationResult {
    pub(crate) result: mj_core::subagent::SubagentToolResult,
    pub(crate) persisted: bool,
}

impl From<StoredDelegationResult> for DelegationResult {
    fn from(stored: StoredDelegationResult) -> Self {
        Self {
            result: stored.result,
            persisted: true,
        }
    }
}

enum Completed {
    /// The result, and how its first delivery attempt ended (a
    /// real failure carries its cause).
    Executed(DelegationResult, std::result::Result<Delivery, String>),
    Delivered,
    /// The owner closed during a deferral; the entry stays with the daemon
    /// that is exiting.
    Stopped,
    Unaccepted,
    /// The worker no longer holds the request (it was withdrawn before the
    /// claim arrived), so nothing was executed and nothing is owed.
    Withdrawn,
    QuotaSources(Vec<mj_controller::quota::QuotaRefreshRequest>),
}

type QuotaSourceReader = Arc<
    dyn Fn(mj_controller::controller::Controller) -> Vec<mj_controller::quota::QuotaRefreshRequest>
        + Send
        + Sync,
>;

pub(crate) fn spawn(
    state: Arc<RuntimeState>,
    manager: SessionManagerControl,
    updates: DelegationUpdates,
    cancellation: CancellationToken,
) -> (Services, mj_core::runtime::JoinHandle<Result<()>>) {
    spawn_with_quota_source_reader(
        state,
        manager,
        updates,
        cancellation,
        Arc::new(|controller| crate::pollers::quota_refresh_profiles(&controller)),
    )
}

fn spawn_with_quota_source_reader(
    state: Arc<RuntimeState>,
    manager: SessionManagerControl,
    updates: DelegationUpdates,
    cancellation: CancellationToken,
    quota_source_reader: QuotaSourceReader,
) -> (Services, mj_core::runtime::JoinHandle<Result<()>>) {
    let policy = policy::Policy::new(
        state.clone(),
        &manager,
        &cancellation,
        quota_source_reader.clone(),
    );
    let services = policy.services.clone();
    let task = mj_core::runtime::spawn(run(state, updates, policy, cancellation));
    (services, task)
}

/// Refresh the power-ranking table at startup and once an hour.
///
/// The fetch is its own task so a five-second timeout cannot stall delegation.
/// Daemon tests do not call the public host unless `MJ_POWER_RANKING_URL` is set.
fn spawn_power_ranking_refresh(state: &Arc<RuntimeState>, cancellation: CancellationToken) {
    if cfg!(test) && std::env::var_os("MJ_POWER_RANKING_URL").is_none() {
        return;
    }
    let ranking = state.power_ranking.clone();
    mj_core::runtime::spawn(async move {
        let mut tick = tokio::time::interval(Duration::from_secs(60 * 60));
        tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        loop {
            tokio::select! {
                _ = cancellation.cancelled() => break,
                _ = tick.tick() => {
                    if let Err(error) = ranking.refresh(mj_core::clock::epoch_seconds()).await {
                        tracing::warn!(%error, "power-ranking refresh task failed");
                    }
                }
            }
        }
    });
}

fn spawn_quota_telemetry_refresh(
    state: &Arc<RuntimeState>,
    reports: Arc<std::sync::Mutex<BTreeMap<String, mj_controller::quota::QuotaReportPublication>>>,
    mut quotas_rx: tokio::sync::watch::Receiver<
        BTreeMap<String, mj_controller::quota::QuotaReportPublication>,
    >,
    cancellation: CancellationToken,
) {
    let state = state.clone();
    mj_core::runtime::spawn(async move {
        let mut poll_tick = tokio::time::interval(Duration::from_secs(10 * 60));
        poll_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        let mut category_tick = tokio::time::interval(Duration::from_secs(60 * 60));
        category_tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
        let mut quotas_closed = false;
        loop {
            let trigger_refresh = tokio::select! {
                _ = cancellation.cancelled() => break,
                _ = poll_tick.tick() => true,
                changed = quotas_rx.changed(), if !quotas_closed => {
                    if changed.is_err() {
                        quotas_closed = true;
                        continue;
                    }
                    true
                }
                _ = state.quota_reserve_refresh.notified() => true,
                _ = category_tick.tick() => {
                    let telemetry = state.quota_telemetry.clone();
                    let power_ranking = state.power_ranking.clone();
                    if let Ok(Err(error)) = mj_core::runtime::spawn_blocking(move || {
                        telemetry.refresh_category_stats_from_store()?;
                        telemetry.log_cell_cost_estimates(&power_ranking.snapshot());
                        Ok::<_, anyhow::Error>(())
                    })
                    .await
                    {
                        tracing::warn!(%error, "category burn observation refresh failed");
                    }
                    false
                }
            };
            if trigger_refresh {
                let (config, pinned_sessions) = {
                    let owner = state.owner();
                    let controller = owner.controller();
                    let mut pinned = BTreeMap::new();
                    for (id, record) in &controller.state.sessions {
                        // Active top-level and orchestrator sessions keep
                        // burning their current profile even after their role's
                        // configured provider changed.
                        if !matches!(
                            record.state,
                            mj_core::state::SessionState::Provisioning
                                | mj_core::state::SessionState::Running
                                | mj_core::state::SessionState::Disconnected
                                | mj_core::state::SessionState::Checkpointing
                        ) {
                            continue;
                        }
                        if controller
                            .state
                            .subagents
                            .get(id)
                            .is_some_and(|metadata| !metadata.orchestrator)
                        {
                            continue;
                        }
                        let model = owner
                            .sessions
                            .get(id)
                            .and_then(|view| view.operational.as_ref())
                            .and_then(|operational| {
                                mj_core::acp::EffectiveSessionConfig::from_operational(
                                    &operational.config,
                                    &operational.config_options,
                                )
                                .model
                            });
                        pinned.insert(id.clone(), (record.last_profile.clone(), model));
                    }
                    (controller.config.clone(), pinned)
                };
                let now = mj_core::clock::epoch_seconds() as i64;
                // Discovered capabilities are authoritative once the daemon's
                // catalogue has them; the global discovery cache only fills
                // profiles still pending there.
                let catalog = state.profile_catalog.get();
                let catalog_snapshot = catalog.as_ref().map(|catalog| catalog.snapshot());
                let fallback_models = mj_controller::profile_config::advertised_models();
                let mut advertised_models: BTreeMap<
                    String,
                    Vec<mj_core::acp::SessionConfigChoice>,
                > = BTreeMap::new();
                for (id, profile) in &config.profiles {
                    if !profile.enabled {
                        continue;
                    }
                    let discovered = catalog_snapshot.as_ref().and_then(|snapshot| match snapshot
                        .profiles
                        .get(&profile.capabilities_key(id))
                        .map(|entry| &entry.choices)
                    {
                        Some(mj_core::profile_capabilities::CapabilityState::Ready(choices)) => {
                            Some(choices.models.clone())
                        }
                        _ => None,
                    });
                    if let Some(models) = discovered.or_else(|| fallback_models.get(id).cloned()) {
                        advertised_models.insert(id.clone(), models);
                    }
                }
                // The effort lists each advertised launch value is known to
                // serve, from the same catalogue the subagent API consults. A
                // confirmed empty list means the model has no efforts; a
                // missing value means discovery has not answered yet.
                let mut advertised_efforts: BTreeMap<String, BTreeMap<String, Vec<String>>> =
                    BTreeMap::new();
                if let Some(catalog) = catalog {
                    for (id, models) in &advertised_models {
                        let efforts: BTreeMap<String, Vec<String>> = models
                            .iter()
                            .filter_map(|choice| {
                                let known = catalog.cached_model_efforts(id, &choice.value)?;
                                Some((
                                    choice.value.clone(),
                                    known.iter().map(|effort| effort.value.clone()).collect(),
                                ))
                            })
                            .collect();
                        if !efforts.is_empty() {
                            advertised_efforts.insert(id.clone(), efforts);
                        }
                    }
                }
                let (profiles, projection_reports, reserve_reports): (Vec<_>, Vec<_>, Vec<_>) = {
                    let reports = reports.lock().unwrap_or_else(|e| e.into_inner());
                    let profiles = reports
                        .iter()
                        .map(|(id, p)| (id.clone(), p.cache_identity.clone()))
                        .collect();
                    let projections = reports
                        .iter()
                        .filter_map(|(id, p)| {
                            policy::active_projection_report(id, p, &config)
                                .map(|r| (id.clone(), p.cache_identity.clone(), r))
                        })
                        .collect();
                    // Reserve planning keeps a schedulable `last_good` during
                    // a transient probe error and API-billed profiles with no
                    // windows, unlike the published projections.
                    let reserves = reports
                        .iter()
                        .filter_map(|(id, publication)| {
                            if publication.login_error.is_some() {
                                return None;
                            }
                            let report = mj_controller::profile_scheduler::scheduling_report(
                                publication,
                                now,
                            )?;
                            let mut surfaced = mj_controller::quota::surface_quota_report(report);
                            if let Ok(profile) = config.named_profile(id) {
                                surfaced.retain_antigravity_pools(&profile.antigravity_pools());
                            }
                            Some((id.clone(), publication.cache_identity.clone(), surfaced))
                        })
                        .collect();
                    (profiles, projections, reserves)
                };
                let telemetry = state.quota_telemetry.clone();
                let power_ranking = state.power_ranking.snapshot();
                match mj_core::runtime::spawn_blocking(move || {
                    telemetry.refresh_from_store(&profiles, now)?;
                    telemetry.refresh_projections_and_reserves(
                        &projection_reports,
                        now,
                        mj_controller::quota_telemetry::ReserveRefreshInputs {
                            config: &config,
                            advertised_models: &advertised_models,
                            advertised_efforts: &advertised_efforts,
                            power_ranking: &power_ranking,
                            pinned_sessions: &pinned_sessions,
                            reserve_reports: &reserve_reports,
                        },
                    )
                })
                .await
                {
                    Ok(Ok(())) => state.publish_quota_projections(),
                    Ok(Err(error)) => tracing::warn!(%error, "quota telemetry refresh failed"),
                    Err(error) => tracing::warn!(%error, "quota telemetry refresh task failed"),
                }
            }
        }
    });
}

async fn run(
    state: Arc<RuntimeState>,
    mut updates: DelegationUpdates,
    mut policy: policy::Policy,
    cancellation: CancellationToken,
) -> Result<()> {
    let backend = policy.services.backend.clone();
    spawn_power_ranking_refresh(&state, cancellation.clone());
    spawn_quota_telemetry_refresh(
        &state,
        policy.reports.clone(),
        policy.quotas_tx.subscribe(),
        cancellation.clone(),
    );
    // Housekeeping for stores written by builds that kept acknowledged rows.
    if let Err(error) =
        mj_core::runtime::spawn_blocking(mj_controller::database::prune_acknowledged_delegations)
            .await?
    {
        tracing::warn!(%error, "could not prune acknowledged delegation records");
    }
    // Finished children whose reports are not yet in the mailbox are
    // rebuilt by the mailbox outbox, on its first sweep at startup and on
    // every sweep after it. It retries a parent whose delegation queue is
    // still connecting. A pass here would duplicate that work, and a failure
    // in it would stop this coordinator and so the daemon.
    let mut revisions = state.revisions();
    let mut dispatch = SubagentDispatch::default();
    let mut jobs = tokio::task::JoinSet::new();
    let mut identities = BTreeMap::<tokio::task::Id, Identity>::new();
    let mut observations = BTreeMap::<String, DelegationObservation>::new();
    let mut completions = tokio::task::JoinSet::new();
    // A request's durable execution, told before its delivery starts: a
    // reviewer's ended turn waits for the execution of its handback, never for
    // the delivery of the result.
    let (executed_tx, mut executed_rx) = tokio::sync::mpsc::unbounded_channel::<String>();
    // Each completion carries the observation versions it judged, so a change
    // that arrives while it runs is never lost behind the wait it ends in.
    let mut completion_ids = BTreeMap::<tokio::task::Id, (String, u64, ObservationVersions)>::new();
    let mut versions = ObservationVersions::default();
    let mut noticed = BTreeMap::<String, u64>::new();
    let mut retry = BTreeMap::<String, CompletionRetry>::new();
    // Children whose park waits for their parent's turn, by parent: the
    // parent's next observation ends the wait.
    let mut parked_behind = BTreeMap::<String, String>::new();
    let mut tick = tokio::time::interval(Duration::from_millis(250));
    tick.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);
    let mut quota_open = true;
    let mut refresh_open = true;
    loop {
        if let Some(config) = policy.start_quota_source_scan() {
            let controller = mj_controller::controller::Controller {
                config,
                state: Default::default(),
            };
            let reader = policy.quota_source_reader.clone();
            let task = jobs.spawn(async move {
                let requests = quota_source_scan(move || reader(controller)).await?;
                Ok(Completed::QuotaSources(requests))
            });
            policy.quota_source_task_started(task.id());
        }
        if !mj_controller::upgrade::is_draining() {
            for (id, job) in dispatch.ready(Instant::now()) {
                let backend = backend.clone();
                let runtime = state.clone();
                let parent = id.0.clone();
                let executed_tx = executed_tx.clone();
                let deferral = dispatch.deferral(&id);
                tracing::debug!(parent_session_id = %parent, request_id = %id.1, "delegation dispatch");
                let task = jobs.spawn(async move {
                    match job {
                        Job::Execute(request, peer_accepted) => {
                            // Claim at the single pending-to-executing
                            // transition, before any side effect (including a
                            // non-durable ListAgents). A withdrawn request is
                            // retired without executing; a claim that failed
                            // in transport stays retryable.
                            let mut peer_event_key = None;
                            let mut peer_evidence = mj_core::mailbox::delivery_machine::peer_evidence(peer_accepted, None);
                            match backend
                                .claim_subagent_requests(
                                    &parent,
                                    vec![request.request_id.clone()],
                                )
                                .await
                            {
                                Ok(mj_client::session::SubagentRequestClaim::Unsupported) => {}
                                Ok(mj_client::session::SubagentRequestClaim::Claimed {
                                    claimed,
                                    ..
                                }) if !claimed.iter().any(|id| id == &request.request_id) => {
                                    tracing::debug!(
                                        parent_session_id = %parent,
                                        request_id = %request.request_id,
                                        "delegation request was withdrawn before its claim; retiring"
                                    );
                                    return Ok(Completed::Withdrawn);
                                }
                                Ok(mj_client::session::SubagentRequestClaim::Claimed {
                                    peer_accepted_request_ids,
                                    peer_may_have_delivered_request_ids,
                                    mut peer_event_keys,
                                    ..
                                }) => {
                                    // The claim reply is authoritative and
                                    // atomic with the queue lock, closing the
                                    // gap between a possibly stale queue page
                                    // and this execution.
                                    peer_event_key = peer_event_keys.remove(&request.request_id);
                                    peer_evidence = mj_core::mailbox::delivery_machine::peer_evidence(peer_accepted, Some((peer_accepted_request_ids.contains(&request.request_id), peer_may_have_delivered_request_ids.as_ref().map(|ids| ids.contains(&request.request_id)))));
                                }
                                Err(error) => {
                                    // A busy relay connection is a refusal
                                    // that ends with the lifecycle operation,
                                    // not a failure.
                                    if mj_controller::session_manager::RelayJobDeferred::marks(&error) {
                                        tracing::debug!(
                                            parent_session_id = %parent,
                                            request_id = %request.request_id,
                                            %error,
                                            "delegation claim deferred; retrying"
                                        );
                                    } else {
                                        tracing::warn!(
                                            parent_session_id = %parent,
                                            request_id = %request.request_id,
                                            %error,
                                            "could not claim a delegation request; retrying"
                                        );
                                    }
                                    return Ok(Completed::Unaccepted);
                                }
                            }
                            let _admission = if matches!(
                                request.action,
                                SubagentToolAction::SendInput { .. }
                                    | SubagentToolAction::SendMessage { .. }
                                    | SubagentToolAction::Spawn { .. }
                                    | SubagentToolAction::SpawnOrchestrator { .. }
                                    | SubagentToolAction::RequestReview { .. }
                                    | SubagentToolAction::AskOracle { .. }
                                    | SubagentToolAction::OverrideReview { .. }
                                    | SubagentToolAction::SetReviewBaseline { .. }
                                    // Its lifecycle persists Closing before yielding
                                    // admission; the next daemon finishes the close.
                                    | SubagentToolAction::CloseAgent { .. }
                                    // A temporary copy is safe to repeat after handoff.
                                    | SubagentToolAction::Fetch { .. }
                                    // Hydration and registration are idempotent and safe to repeat after handoff.
                                    | SubagentToolAction::SubscribeGithub { .. }
                            ) {
                                None
                            } else {
                                let Ok(work) = mj_controller::upgrade::activity_unless_draining(
                                    "delegation execution",
                                ) else {
                                    return Ok(Completed::Unaccepted);
                                };
                                Some(work)
                            };
                            let result = backend
                                .execute_subagent_tool_durable_with_peer(
                                    parent.clone(),
                                    request,
                                    peer_evidence,
                                    peer_event_key,
                                )
                                .await?;
                            // The requester is the session whose ended turn may
                            // be waiting on this request.
                            let _ = executed_tx.send(parent.clone());
                            // Durable results can wait for the replacement daemon.
                            drop(_admission);
                            let delivered =
                                deliver_background(&runtime, &parent, result.clone(), &deferral)
                                    .await
                                    .map_err(|error| format!("{error:#}"));
                            Ok(Completed::Executed(result, delivered))
                        }
                        Job::Deliver(result) => {
                            match deliver_background(&runtime, &parent, result, &deferral).await? {
                                Delivery::Delivered => Ok(Completed::Delivered),
                                Delivery::Stopped => Ok(Completed::Stopped),
                            }
                        }
                    }
                });
                identities.insert(task.id(), id);
            }
            for (child, observation) in &observations {
                if completion_ids.len() >= 32 {
                    break;
                }
                let Some(outcome) = observation.outcome.as_ref() else {
                    continue;
                };
                if !mj_core::state::handback_machine::dispatch_completion(
                    noticed.get(child).copied(),
                    outcome.completed_ordinal,
                    completion_ids.values().any(|(id, _, _)| id == child),
                    retry.get(child).is_some_and(|retry| {
                        retry.holds(outcome.completed_ordinal, Instant::now())
                    }),
                ) {
                    continue;
                }
                let child_id = child.clone();
                let backend = backend.clone();
                let state = state.clone();
                let observation = observation.clone();
                let task = completions.spawn(async move {
                    complete_child(state, backend, child_id, observation).await
                });
                completion_ids.insert(
                    task.id(),
                    (child.clone(), outcome.completed_ordinal, versions.clone()),
                );
            }
        }
        tokio::select! {
            _ = cancellation.cancelled() => break,
            update = updates.recv() => {
                let Some((id, observation)) = update else { anyhow::bail!("delegation observation feed stopped") };
                // A change in the parent ends the wait of children whose park
                // follows its turn; a change in a held child's liveness ends
                // its wait for the give-up time.
                let waiting_on_it = parked_behind
                    .iter()
                    .filter(|(_, parent)| **parent == id)
                    .map(|(child, _)| child.clone())
                    .collect::<Vec<_>>();
                for child in waiting_on_it {
                    retry.remove(&child);
                }
                if retry.get(&id).is_some_and(|waiting| waiting.until_observed) {
                    retry.remove(&id);
                }
                versions.bump(&id);
                if let Some(observation) = observation {
                    policy.observe(&id, &observation);
                    dispatch.observe_with_peer(
                        &id,
                        &observation.requests,
                        &observation.peer_accepted,
                    );
                    observations.insert(id, observation);
                } else {
                    dispatch.retire(&id);
                    observations.remove(&id);
                    retry.remove(&id);
                    // A parked child loses its observer and gets a new one
                    // when `send_message` starts it again. That observer first
                    // reports the turn this loop already settled; forgetting
                    // it here parked the child again under the input that
                    // was starting it. Forget a session only once it is gone.
                    if mj_core::state::handback_machine::forget_noticed(state.session_record(&id).is_some()) {
                        noticed.remove(&id);
                    }
                }
            }
            Some(requester) = executed_rx.recv() => {
                // The execution is a version of what the requester's pending
                // completion judges: one still running sees it changed and
                // judges again, and one already waiting is woken.
                versions.bump(&requester);
                retry.remove(&requester);
            }
            completed = jobs.join_next_with_id(), if !jobs.is_empty() => {
                let Some(completed) = completed else { continue };
                let (task_id, result) = match completed {
                    Ok((id, result)) => (id, result),
                    Err(error) => (error.id(), Err(anyhow::Error::from(error))),
                };
                if policy.is_quota_source_task(task_id) {
                    match result {
                        Ok(Completed::QuotaSources(requests)) => {
                            policy.quota_sources_finished(task_id, Ok(requests));
                        }
                        Ok(_) => {
                            policy.quota_sources_finished(
                                task_id,
                                Err(anyhow::anyhow!("quota source scan returned the wrong result")),
                            );
                        }
                        Err(error) => policy.quota_sources_finished(task_id, Err(error)),
                    }
                    continue;
                }
                if let Some(id) = identities.remove(&task_id) {
                    match result {
                        Ok(Completed::Executed(result, delivered)) => {
                            tracing::debug!(parent_session_id = %id.0, request_id = %id.1,
                                delivered = matches!(delivered, Ok(Delivery::Delivered)),
                                is_error = result.result.is_error, "delegation execution completed");
                            dispatch.executed(&id, result);
                            match delivered {
                                Ok(Delivery::Delivered) => {
                                    dispatch.delivered(&id, true, None);
                                }
                                // The exiting daemon keeps the durable result for the next one.
                                Ok(Delivery::Stopped) => {}
                                Err(error) => {
                                    if dispatch.delivered(&id, false, Some(error.clone())) {
                                        tracing::warn!(parent_session_id = %id.0, request_id = %id.1, %error, "delegation delivery failed; retaining result for retry");
                                    } else {
                                        tracing::debug!(parent_session_id = %id.0, request_id = %id.1, %error, "delegation delivery failed; retaining result for retry");
                                    }
                                }
                            }
                        },
                        Ok(Completed::Delivered) => {
                            tracing::debug!(parent_session_id = %id.0, request_id = %id.1, "delegation result delivered");
                            dispatch.delivered(&id, true, None);
                        }
                        Ok(Completed::Stopped) => {
                            tracing::debug!(parent_session_id = %id.0, request_id = %id.1, "delegation delivery stopped by shutdown");
                        }
                        Ok(Completed::Unaccepted) => dispatch.unaccepted(&id),
                        Ok(Completed::Withdrawn) => dispatch.withdrawn(&id),
                        Ok(Completed::QuotaSources(_)) => {
                            tracing::error!("untracked quota source scan completion");
                        }
                        Err(error) => {
                            if dispatch.failed_task(&id, error.to_string()) {
                                tracing::warn!(parent_session_id = %id.0, request_id = %id.1, %error, "delegation task failed");
                            } else {
                                tracing::debug!(parent_session_id = %id.0, request_id = %id.1, %error, "delegation task failed");
                            }
                        }
                    }
                }
            }
            completed = completions.join_next_with_id(), if !completions.is_empty() => {
                let Some(completed) = completed else { continue };
                let (task_id, result) = match completed {
                    Ok((id, result)) => (id, result),
                    Err(error) => (error.id(), Err(anyhow::Error::from(error))),
                };
                if let Some((id, ordinal, judged)) = completion_ids.remove(&task_id) {
                    match result {
                        Ok(ChildCompletion::Settled) => { noticed.insert(id.clone(), ordinal); retry.remove(&id); parked_behind.remove(&id); }
                        Ok(
                            ChildCompletion::RetryPark
                            | ChildCompletion::AwaitingReview
                            | ChildCompletion::AwaitingChildren
                            | ChildCompletion::Draining,
                        ) => {
                            parked_behind.remove(&id);
                            let (next, _) = CompletionRetry::schedule(retry.remove(&id), ordinal, Instant::now(), None);
                            retry.insert(id, next);
                        }
                        // A wait ends at the next observation. One that arrived
                        // while this completion ran has already been seen, so
                        // the child is judged again at once instead of waiting.
                        Ok(ChildCompletion::AwaitingHandback | ChildCompletion::FollowUpSent | ChildCompletion::Held { .. }) if versions.changed_since(&judged, &id, None) => {}
                        Ok(ChildCompletion::ParkAfterParentTurn { ref parent }) if versions.changed_since(&judged, &id, Some(parent)) => {}
                        Ok(ChildCompletion::AwaitingHandback | ChildCompletion::FollowUpSent) => {
                            retry.insert(id, CompletionRetry::waiting(ordinal, None));
                        }
                        Ok(ChildCompletion::Held { recheck_at_ms }) => {
                            let remaining = u64::try_from(recheck_at_ms.saturating_sub(mj_core::clock::epoch_millis())).unwrap_or(0);
                            retry.insert(id, CompletionRetry::waiting(ordinal, Some(Instant::now() + Duration::from_millis(remaining))));
                        }
                        Ok(ChildCompletion::ParkAfterParentTurn { parent }) => {
                            parked_behind.insert(id.clone(), parent);
                            retry.insert(id, CompletionRetry::waiting(ordinal, None));
                        }
                        Err(error) => {
                            let failure = format!("{error:#}");
                            let (next, report) = CompletionRetry::schedule(retry.remove(&id), ordinal, Instant::now(), Some(failure.clone()));
                            if report {
                                if error.is::<crate::server_runtime::api::DelegationQueueConnecting>() {
                                    tracing::debug!(child_session_id = %id, "child completion deferred while delegation queue connects");
                                } else {
                                    tracing::warn!(child_session_id = %id, error = %failure, retry_in_seconds = next.at.map_or(0, |at| (at - Instant::now()).as_secs()), "delegation child completion failed; retrying with backoff");
                                }
                            }
                            retry.insert(id, next);
                        }
                    }
                }
            }
            changed = revisions.changed() => { changed.context("daemon revision feed stopped")?; policy.sync(false); }
            intent = policy.refresh_rx.recv(), if refresh_open => {
                match intent {
                    Some(intent) => policy.refresh(intent),
                    None => {
                        refresh_open = false;
                        tracing::error!("delegation quota refresh intent feed stopped");
                    }
                }
            },
            update = policy.quota_rx.recv(), if quota_open => match update {
                Some(update) => policy.quota(update),
                None => { quota_open = false; tracing::error!("delegation quota service stopped"); }
            },
            _ = tick.tick() => {
                policy.tick();
            },
        }
        // Coalesced receives can be immediately ready without Tokio's channel budget.
        tokio::task::yield_now().await;
    }
    jobs.abort_all();
    completions.abort_all();
    while let Some(result) = jobs.join_next().await {
        if let Err(error) = result
            && !error.is_cancelled()
        {
            tracing::error!(%error, "delegation task failed during shutdown");
        }
    }
    while let Some(result) = completions.join_next().await {
        if let Err(error) = result
            && !error.is_cancelled()
        {
            tracing::error!(%error, "delegation completion failed during shutdown");
        }
    }
    Ok(())
}

async fn quota_source_scan(
    read: impl FnOnce() -> Vec<mj_controller::quota::QuotaRefreshRequest> + Send + 'static,
) -> Result<Vec<mj_controller::quota::QuotaRefreshRequest>> {
    mj_core::runtime::spawn_blocking(read)
        .await
        .context("quota source scan blocking task failed")
}

async fn complete_child(
    state: Arc<RuntimeState>,
    backend: Arc<ApiBackend>,
    child_id: String,
    observation: DelegationObservation,
) -> Result<ChildCompletion> {
    let id = child_id.clone();
    let relation =
        mj_core::runtime::spawn_blocking(move || mj_controller::database::load_subagent(&id))
            .await??;
    let Some(relation) = relation else {
        return Ok(ChildCompletion::Settled);
    };
    // The worker may have recorded a handback without the daemon. Store it
    // before the review decision and the reminder logic read the report.
    let operational = state
        .session_manager
        .session(&child_id)
        .await
        .ok()
        .and_then(|handle| handle.view().snapshot)
        .map(|snapshot| (*snapshot.operational).clone());
    sync_child_handbacks_from_view(&child_id, operational.as_ref()).await?;
    let outcome = observation
        .outcome
        .clone()
        .context("child completion has no outcome")?;
    // The review host owns whether a session's review is open. Asked once,
    // before anything is decided about the ended turn, and before taking the
    // handoff admission: during startup the host defers the answer until its
    // interrupted-review sweep ends, and a handoff must not wait on reviews.
    let review_open = state.child_review(&child_id).await.holds();
    let handback_queued = handback_pending(&child_id, &observation).await?;
    let Ok(work) = mj_controller::upgrade::activity_unless_draining("delegation child completion")
    else {
        return Ok(ChildCompletion::Draining);
    };
    settle_child(
        &state,
        &backend,
        work,
        relation,
        ChildSeen {
            handback_queued,
            in_flight: observation.in_flight,
            liveness: observation.work_liveness,
            turn_imminent_until_ms: observation.turn_imminent_until_ms,
        },
        outcome,
        review_open,
    )
    .await
}

/// Persist the handbacks a child's worker recorded directly, before the
/// daemon judges a finished turn.
///
/// A plain borrowed child records its `handback` in its own relay journal and
/// only syncs through the daemon later. Judging the turn from SQLite first
/// would send a bogus `HandbackReminder`, or report the following turn while
/// an offline turn's handback was never stored. `record_subagent_handback`
/// keys each report by its carried turn and never lets a newer turn overwrite
/// an older one.
pub(crate) async fn sync_child_handbacks_from_view(
    child_id: &str,
    operational: Option<&mj_core::relay::RelayOperationalState>,
) -> Result<()> {
    let handbacks = operational
        .map(|operational| operational.recorded_handbacks.clone())
        .unwrap_or_default();
    if handbacks.is_empty() {
        return Ok(());
    }
    let child = child_id.to_owned();
    let synced = mj_core::runtime::spawn_blocking(move || {
        mj_controller::database::sync_subagent_handbacks(&child, &handbacks)
    })
    .await??;
    tracing::trace!(child_session_id = %child_id, synced, "synced worker-recorded handbacks");
    Ok(())
}

/// Whether `child_id`'s worker queue holds a handback the daemon has not
/// executed yet. The queue owns a handback until then, so neither the child's
/// completion nor its parent's report sweep may judge the ended turn first;
/// both ask here. A handback the daemon already executed is no longer the
/// queue's: its durable result says what happened (a rejected one recorded no
/// report), even while the worker still lists it until the result is
/// delivered.
pub(crate) async fn handback_pending(
    child_id: &str,
    observation: &DelegationObservation,
) -> Result<bool> {
    let child = child_id.to_owned();
    let queued = observation.queued_handbacks();
    mj_core::runtime::spawn_blocking(move || -> Result<bool> {
        for request in queued {
            match mj_controller::database::load_delegation(&child, &request)? {
                Some((_, Some(_))) => {}
                _ => return Ok(true),
            }
        }
        Ok(false)
    })
    .await?
}

/// What the worker published beside a child's ended turn.
struct ChildSeen {
    /// The worker's queue still holds a handback request from this child that
    /// has no completion yet: the request, not the turn, decides its report.
    handback_queued: bool,
    /// Commands queued or running on the child.
    in_flight: Vec<String>,
    /// Whether the processes the turn left running are still alive.
    liveness: Option<mj_core::work_facts::WorkLiveness>,
    /// When a harness turn of the child's own may be about to open. A held
    /// child's "processes exited" wake waits for it rather than racing it.
    turn_imminent_until_ms: Option<i64>,
}

async fn settle_child(
    state: &RuntimeState,
    backend: &ApiBackend,
    work: mj_controller::upgrade::Work,
    relation: mj_core::subagent::SubagentRecord,
    seen: ChildSeen,
    outcome: mj_core::state::MaterializedTurnOutcome,
    review_open: bool,
) -> Result<ChildCompletion> {
    let ChildSeen {
        handback_queued,
        in_flight,
        liveness,
        turn_imminent_until_ms,
    } = seen;
    let child_id = relation.child_session_id.clone();
    if relation.kind == mj_core::subagent::SubagentKind::Reviewer {
        let id = child_id.clone();
        let command_id = outcome.command_id.clone();
        let answer = mj_core::runtime::spawn_blocking(move || {
            mj_controller::database::load_subagent_report(&id)
        })
        .await??
        .handback
        .filter(|handback| handback.answers(&command_id))
        .map(|handback| handback.message);
        // The worker's queue owns a handback until the daemon has executed
        // it. A turn can end first, when the worker answered its caller after
        // its reply budget with the request still unexecuted (#1580), so a
        // turn end alone never decides that a reviewer did not hand back.
        if mj_core::state::handback_machine::reviewer_waits_for_handback(
            answer.is_some(),
            handback_queued,
        ) {
            return Ok(ChildCompletion::AwaitingHandback);
        }
        match answer {
            Some(answer) => {
                state
                    .review_host()
                    .reviewer_finished(relation.parent_session_id, child_id.clone(), Some(answer))
                    .await
            }
            None => {
                state
                    .review_host()
                    .reviewer_ended_without_handback(
                        relation.parent_session_id,
                        child_id.clone(),
                        format!(
                            "the reviewer's turn ended ({}) without a handback",
                            outcome.outcome
                        ),
                    )
                    .await
            }
        }
        .map_err(anyhow::Error::msg)?;
        // The review host owns reviewer closes and retries a failing one with
        // backoff; closing here as well resubmitted it every second (#1456).
        state.review_host().close_child(child_id);
        return Ok(ChildCompletion::Settled);
    }
    use mj_core::state::handback_machine::{
        ChildEffect, ChildFinishImage, ReportFact, WaitReason, recover, settle_child_step,
    };
    let mut image = ChildFinishImage {
        noticed_turn: relation.noticed_turn,
        completed_ordinal: outcome.completed_ordinal,
        review_open,
        orchestrator: relation.orchestrator,
        handback_queued,
        reminder_turn: mj_core::subagent::is_handback_reminder(&outcome.command_id),
        ..Default::default()
    };
    let mut effects = recover(&image);
    if effects.contains(&ChildEffect::CheckChildren) {
        let orchestrator_id = child_id.clone();
        let active = mj_core::runtime::spawn_blocking(move || {
            crate::server_runtime::api::orchestrator_active_children_sync(&orchestrator_id)
        })
        .await??;
        image.active_children = Some(!active.is_empty());
        effects = recover(&image);
    }
    if effects.contains(&ChildEffect::Settled) {
        return Ok(ChildCompletion::Settled);
    }
    if effects.contains(&ChildEffect::Wait(WaitReason::Review)) {
        return Ok(ChildCompletion::AwaitingReview);
    }
    if effects.contains(&ChildEffect::Wait(WaitReason::Children)) {
        return Ok(ChildCompletion::AwaitingChildren);
    }
    if effects.contains(&ChildEffect::Wait(WaitReason::Handback)) {
        return Ok(ChildCompletion::AwaitingHandback);
    }
    if effects.contains(&ChildEffect::Remind) {
        let nudge = backend
            .remind_subagent_to_hand_back(
                &child_id,
                relation.handback_tool,
                &outcome,
                &mj_core::subagent::Liveness::Known(liveness.clone()),
                &in_flight,
                turn_imminent_until_ms,
            )
            .await?;
        if nudge == crate::server_runtime::api::ReportNudge::FollowUpSent {
            return Ok(ChildCompletion::FollowUpSent);
        }
        if let crate::server_runtime::api::ReportNudge::Holding { recheck_at_ms } = nudge {
            return Ok(ChildCompletion::Held { recheck_at_ms });
        }
        let id = child_id.clone();
        mj_core::runtime::spawn_blocking(move || {
            mj_controller::database::mark_subagent_turn_noticed(&id, outcome.completed_ordinal)
        })
        .await??;
        if nudge == crate::server_runtime::api::ReportNudge::Pending {
            return Ok(ChildCompletion::Settled);
        }
    }
    // Reconciliation asks the review host about sibling children, which can
    // wait on the startup sweep: it runs outside the handoff admission, which
    // is taken again for the park.
    drop(work);
    // Park only once the parent has been told, or when this ending is not news.
    // The report and the marker that covers this ending are written together,
    // so the marker, read after the reconcile, says which it is. A finish that
    // is news but not yet covered is asked again: the readers' snapshot may not
    // have caught up with the observation (the session actor runs ahead of it).
    // The retry backs off and ends when the report is enqueued; no path parks a
    // child whose parent has not heard of it.
    image.report_fact = Some(
        match backend
            .reconcile_child_report(
                &relation.parent_session_id,
                &child_id,
                outcome.completed_ordinal,
            )
            .await?
        {
            crate::server_runtime::api::ChildReport::Told => ReportFact::Told,
            crate::server_runtime::api::ChildReport::NotNews(why) => {
                tracing::debug!(child_session_id = %child_id, why, "a child's ending is not news; it is not parked for it");
                ReportFact::NotNews
            }
            crate::server_runtime::api::ChildReport::NotFinished => {
                let child = child_id.clone();
                let (last, active) = mj_core::runtime::spawn_blocking(move || {
                    crate::server_runtime::api::load_child_turns(&child)
                })
                .await??;
                ReportFact::NotFinished {
                    newer_or_active: last > Some(outcome.completed_ordinal) || active,
                }
            }
            crate::server_runtime::api::ChildReport::Awaiting => ReportFact::Awaiting,
        },
    );
    let effects = settle_child_step(&image);
    if effects.contains(&ChildEffect::Settled) {
        return Ok(ChildCompletion::Settled);
    }
    if effects.contains(&ChildEffect::RetryPark) {
        return Ok(ChildCompletion::RetryPark);
    }
    // A told child waits for the receiving parent turn before its processes stop.
    image.parent_wait = Some(
        backend
            .park_waits_for_parent_turn(
                &relation.parent_session_id,
                &child_id,
                outcome.completed_ordinal,
                liveness.as_ref(),
            )
            .await?,
    );
    match settle_child_step(&image).as_slice() {
        [ChildEffect::ParkAfterParentTurn] => {
            return Ok(ChildCompletion::ParkAfterParentTurn {
                parent: relation.parent_session_id,
            });
        }
        [ChildEffect::Park] => {}
        effects => anyhow::bail!("unexpected child park decision: {effects:?}"),
    }
    let Ok(_work) = mj_controller::upgrade::activity_unless_draining("delegation child park")
    else {
        return Ok(ChildCompletion::Draining);
    };
    match backend.park_subagent(&child_id).await? {
        mj_controller::controller::ParkOutcome::Busy => Ok(ChildCompletion::RetryPark),
        mj_controller::controller::ParkOutcome::Parked
        | mj_controller::controller::ParkOutcome::NotRunning => Ok(ChildCompletion::Settled),
    }
}

// Results are durable and request-ID keyed. The dispatch phase owns one attempt
// until it settles, with backoff on failure. Handoff must not wait for actor
// queues or relay traffic: coordinator cancellation aborts these jobs and the
// next daemon rebuilds them from the worker queue and stored results.
async fn deliver_background(
    runtime: &RuntimeState,
    parent: &str,
    result: DelegationResult,
    deferral: &std::sync::atomic::AtomicBool,
) -> Result<Delivery> {
    let Some(admission) = admit_delivery(&runtime.session_gate, parent, deferral).await else {
        return Ok(Delivery::Stopped);
    };
    let handle = runtime.workspace_session_handle(parent).await?;
    deliver(&handle, &admission, result, async {
        if let Err(error) = runtime.reconcile_parent_reports(parent).await {
            tracing::warn!(
                parent_session_id = parent,
                error = format!("{error:#}"),
                "could not enqueue the parent's finished child reports after result delivery"
            );
        }
    })
    .await?;
    Ok(Delivery::Delivered)
}

/// How a delivery attempt ended when it did not fail.
enum Delivery {
    Delivered,
    /// The gate or the daemon closed while the delivery waited. The next
    /// daemon rebuilds the delivery from the durable result.
    Stopped,
}

/// A refusal is a deferral, not a failure: the delivery waits on the gate's
/// own publications for the holder to release the session (or for a drain to
/// lapse) and tries again. It holds no admission while it waits and blocks no
/// other session's delivery, which runs in its own task. `None` means the
/// owner closed. Failures are not handled here, so they keep their WARN and
/// backoff.
pub(crate) async fn admit_delivery(
    gate: &Arc<mj_controller::recovery_gate::RecoveryGate>,
    parent: &str,
    deferral: &std::sync::atomic::AtomicBool,
) -> Option<mj_controller::recovery_gate::RecoveryAttempt> {
    use mj_controller::recovery_gate::{BackgroundWork, RefusalCause};
    let kind = BackgroundWork::DelegationDelivery;
    let mut changed = gate.subscribe();
    let mut deferred_by = None;
    loop {
        let refusal = match gate.try_start(parent, kind) {
            Ok(admission) => {
                deferral.store(false, std::sync::atomic::Ordering::Release);
                return Some(admission);
            }
            Err(refusal) => refusal,
        };
        // While deferred, the attempt gives its dispatch slot to other sessions.
        deferral.store(true, std::sync::atomic::Ordering::Release);
        if deferred_by.as_ref() != Some(&refusal.holders) {
            tracing::debug!(parent_session_id = parent, holders = %refusal.holders.join(" and "), "delegation delivery deferred");
            deferred_by = Some(refusal.holders.clone());
        }
        let proceed = match refusal.cause {
            RefusalCause::Closed => false,
            RefusalCause::DaemonDraining => {
                mj_controller::upgrade::gate().wait_after_draining().await
            }
            RefusalCause::SessionHeld => {
                gate.wait_for_background_release(parent, kind, &mut changed)
                    .await
            }
        };
        if !proceed {
            return None;
        }
    }
}

/// Dispatch keeps per-request ownership while foreground Move yields to the
/// delivery it needs. Check the durable completion under that admission so
/// a cached retry after acknowledgement sends no duplicate completion RPC.
pub(crate) async fn deliver(
    handle: &mj_controller::session_manager::ManagedSessionHandle,
    admission: &mj_controller::recovery_gate::RecoveryAttempt,
    result: DelegationResult,
    reconcile_reports: impl std::future::Future<Output = ()> + Send,
) -> Result<()> {
    let DelegationResult { result, persisted } = result;
    let parent = handle.session_id().to_owned();
    let request_id = result.request_id.clone();
    let result = if persisted {
        let current = mj_core::runtime::spawn_blocking({
            let parent = parent.clone();
            let request_id = request_id.clone();
            move || mj_controller::database::load_delegation(&parent, &request_id)
        })
        .await??;
        let Some((_, stored)) = current else {
            return Ok(());
        };
        stored
            .context("delegation delivery has no durable result")?
            .result
    } else {
        result
    };
    let mut lease = handle.lease_connection(admission).await?;
    let delivered = tokio::select! {
        result = lease.connection_mut().complete_subagent_request(result) => result,
        () = mj_controller::recovery_gate::wait_until_cancelled(admission) => return Err(anyhow::anyhow!("delegation delivery preempted")),
    };
    lease.release();
    delivered?;
    if persisted {
        reconcile_reports.await;
        mj_core::runtime::spawn_blocking(move || {
            mj_controller::database::acknowledge_delegation(parent, request_id)
        })
        .await??;
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::server_runtime::api::ExportRuntime;
    use mj_client::session::BoxFuture;
    use mj_controller::controller::ParkOutcome;
    use mj_controller::controller::test_support::{IsolatedTest, test_name};
    use std::sync::atomic::{AtomicUsize, Ordering};

    fn record_mailbox_receipt(key: &str, command: &str, ordinal: u64) -> anyhow::Result<()> {
        anyhow::ensure!(mj_controller::database::begin_mailbox_attempt(
            key,
            command,
            "test-attempt"
        )?);
        mj_controller::database::mark_mailbox_event_accepted_for_attempt(
            key,
            command,
            ordinal,
            "test-attempt",
        )
    }

    #[test]
    fn a_claim_reply_can_commit_the_mailbox_route() {
        use mj_core::mailbox::delivery_machine::peer_evidence;
        assert!(peer_evidence(false, Some((true, None))).may_have_delivered);
        assert!(!peer_evidence(true, Some((false, Some(false)))).mailbox);
        assert!(!peer_evidence(true, Some((true, Some(false)))).may_have_delivered);
    }

    // Hard-won: #1487: native provider source reads blocked unrelated daemon events.
    #[cfg(unix)]
    #[tokio::test]
    async fn slow_quota_source_read_does_not_block_runtime_revision_handling() {
        const CHILD: &str = "MJ_TEST_QUOTA_SOURCE_DISPATCH";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "slow_quota_source_read_does_not_block_runtime_revision_handling",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "quota-source-dispatch-1487")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let manager = mj_controller::session_manager::spawn_session_manager().unwrap();
        let recovery = manager.control.session_gate.clone();
        let upgrades = crate::worker_upgrade::WorkerUpgradeCoordinator::spawn(
            manager.control.clone(),
            &recovery,
        );
        let source_home = tempfile::tempdir().unwrap();
        let mut initial_config = mj_core::config::Config::default();
        initial_config.profiles.insert(
            "claude".into(),
            mj_core::config::HarnessProfile::new(
                mj_core::config::HarnessKind::Claude,
                source_home.path().to_path_buf(),
            ),
        );
        let initial = mj_controller::controller::Controller {
            config: initial_config.clone(),
            state: Default::default(),
        };
        let state = Arc::new(crate::daemon::RuntimeState::new_with_controller_loader(
            manager.control.clone(),
            initial,
            recovery.clone(),
            upgrades.observer(),
            Vec::new(),
            || {
                Ok(mj_controller::controller::Controller {
                    config: mj_core::config::Config::default(),
                    state: Default::default(),
                })
            },
        ));
        let (feed, updates) = mj_controller::session_manager::delegation_channel();
        let (first_done_tx, first_done_rx) = tokio::sync::oneshot::channel();
        let (started_tx, started_rx) = tokio::sync::oneshot::channel();
        let (release_tx, release_rx) = std::sync::mpsc::channel();
        let first_done_tx = Arc::new(std::sync::Mutex::new(Some(first_done_tx)));
        let started_tx = Arc::new(std::sync::Mutex::new(Some(started_tx)));
        let release_rx = Arc::new(std::sync::Mutex::new(release_rx));
        let calls = Arc::new(AtomicUsize::new(0));
        let reader_calls = calls.clone();
        let reader_first_done = first_done_tx.clone();
        let reader_started = started_tx.clone();
        let reader_release = release_rx.clone();
        let reader = Arc::new(move |_controller| {
            let call = reader_calls.fetch_add(1, Ordering::SeqCst);
            if call == 1 {
                if let Some(started_tx) = reader_started
                    .lock()
                    .expect("started signal poisoned")
                    .take()
                {
                    let _ = started_tx.send(());
                }
                reader_release
                    .lock()
                    .expect("release receiver poisoned")
                    .recv_timeout(Duration::from_secs(10))
                    .expect("test releases the blocked source reader");
            }
            if call == 0
                && let Some(first_done_tx) = reader_first_done
                    .lock()
                    .expect("first completion signal poisoned")
                    .take()
            {
                let _ = first_done_tx.send(());
            }
            // This regression exercises dispatcher ownership, never providers
            // or platform credential stores.
            Vec::new()
        });
        let stop = CancellationToken::new();
        let (services, task) = spawn_with_quota_source_reader(
            state.clone(),
            manager.control.clone(),
            updates,
            stop.clone(),
            reader,
        );
        let _feed = feed;
        tokio::time::timeout(Duration::from_secs(5), first_done_rx)
            .await
            .expect("the production dispatcher should finish its initial source scan")
            .unwrap();
        assert!(matches!(
            services.backend.quota_report("claude", "old-identity"),
            Ok(crate::server_runtime::api::QuotaRead::Pending(_))
        ));
        tokio::time::timeout(Duration::from_secs(5), started_rx)
            .await
            .expect("source reconciliation should dispatch another source scan")
            .unwrap();

        let (config, catalog) = {
            let mut owner = state.owner();
            let mut config = owner.controller().config.clone();
            config.phone.enabled = !config.phone.enabled;
            owner.install_config(config.clone());
            let catalog = state
                .profile_catalog
                .get()
                .expect("Policy installs the profile catalog")
                .clone();
            (config, catalog)
        };
        state.publish_revision();
        let synced = tokio::time::timeout(Duration::from_secs(5), async {
            loop {
                if catalog.live().is_ok_and(|live| live == config) {
                    break;
                }
                tokio::time::sleep(Duration::from_millis(10)).await;
            }
        })
        .await;
        release_tx.send(()).unwrap();
        synced.expect("the delegation loop should sync config while source I/O is blocked");
        assert!(calls.load(Ordering::SeqCst) >= 1);

        stop.cancel();
        task.await.unwrap().unwrap();
    }

    struct BusyThenParked(AtomicUsize);
    impl ExportRuntime for BusyThenParked {
        fn session_record(&self, session_id: &str) -> Option<mj_core::state::SessionRecord> {
            matches!(session_id, "parent" | "child").then(|| {
                crate::daemon::tests::runtime_test_session(
                    session_id,
                    "workspace",
                    mj_core::state::SessionState::Running,
                )
            })
        }
        fn park_subagent(self: Arc<Self>, _: String) -> BoxFuture<'static, Result<ParkOutcome>> {
            Box::pin(async move {
                Ok(if self.0.fetch_add(1, Ordering::SeqCst) == 0 {
                    ParkOutcome::Busy
                } else {
                    ParkOutcome::Parked
                })
            })
        }
    }

    /// The session actor's view of the child: connected and idle after `turn`,
    /// which is what a delegation observation is made from.
    /// Waits for the review host's startup sweep. Until it ends the host
    /// cannot say whether a child's review is open, so every child is held.
    async fn review_host_ready(state: &RuntimeState) {
        while state.review_host().has_open_review("no-such-session").await
            == Err(crate::review_host::OpenReviewUnknown::NotReady)
        {
            tokio::time::sleep(std::time::Duration::from_millis(5)).await;
        }
    }

    async fn publish_idle_child(
        manager: &crate::daemon::tests::TestRemoteManager,
        turn: &mj_core::state::MaterializedTurnOutcome,
    ) {
        let mut view = crate::daemon::tests::ready_startup_view();
        view.snapshot
            .as_mut()
            .unwrap()
            .materialized
            .last_turn_outcome = Some(turn.clone());
        manager
            .publisher
            .publish("child".into(), view)
            .await
            .unwrap();
    }

    /// A child's stored last turn: what the readers' snapshot knows of it.
    fn store_finished_turn(
        child: &str,
        command_id: &str,
        completed_ordinal: u64,
    ) -> mj_core::state::MaterializedTurnOutcome {
        let turn = mj_core::state::MaterializedTurnOutcome {
            answered_through: None,
            diagnostic: None,
            usage: None,
            command_id: command_id.into(),
            accepted_ordinal: Some(1),
            turn_start_position: None,
            completed_ordinal,
            completed_at_ms: 1,
            outcome: mj_core::state::TurnOutcomeKind::Completed {
                stop_reason: "end_turn".into(),
            },
            work_facts: None,
        };
        let mut conversation = mj_core::state::MaterializedSession::empty(child);
        conversation.applied_event_ordinal = completed_ordinal;
        conversation.applied_event_digest = format!("{completed_ordinal:064x}");
        conversation.last_turn_outcome = Some(turn.clone());
        mj_controller::database::save_materialized_session(&conversation).unwrap();
        turn
    }

    // Hard-won: 5bb43721a: child completion wrote a redundant notice to the parent.
    #[tokio::test]
    async fn a_finished_child_retries_busy_parking_without_a_parent_notice() {
        const CHILD: &str = "MJ_TEST_DELEGATION_PARK_RETRY";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "a_finished_child_retries_busy_parking_without_a_parent_notice",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "delegation-1171-park")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let workspace = mj_controller::database::create_workspace("park retry").unwrap();
        let parent = crate::daemon::tests::runtime_test_session(
            "parent",
            &workspace.id,
            mj_core::state::SessionState::Running,
        );
        let child = crate::daemon::tests::runtime_test_session(
            "child",
            &workspace.id,
            mj_core::state::SessionState::Running,
        );
        mj_controller::database::save_session(&parent).unwrap();
        let relation = crate::daemon::tests::runtime_test_subagent("child", "parent");
        mj_controller::database::save_subagent_session(&child, &relation).unwrap();
        let manager = crate::daemon::tests::TestRemoteManager::for_session("child").await;
        let state = crate::daemon::tests::test_runtime_state_with_manager(&manager);
        let parks = Arc::new(BusyThenParked(AtomicUsize::new(0)));
        // The parent has no actor. Durable report enqueue must not need one
        // or prevent either park attempt.
        let backend = Arc::new(ApiBackend::new(
            state.session_manager.client(),
            Arc::new(|_| None),
            parks.clone(),
        ));
        state.install_report_backend(&backend);
        review_host_ready(&state).await;
        // The readers' snapshot holds the turn the observation reports.
        let turn = store_finished_turn("child", "turn", 10);
        publish_idle_child(&manager, &turn).await;
        let observation = DelegationObservation {
            requests: Default::default(),
            peer_accepted: Default::default(),
            completed: Vec::new(),
            in_flight: Vec::new(),
            credential_signal: None,
            work_liveness: None,
            undelivered_mailbox_event_keys: Vec::new(),
            turn_imminent_until_ms: None,
            outcome: Some(turn),
        };
        assert!(matches!(
            complete_child(
                state.clone(),
                backend.clone(),
                "child".into(),
                observation.clone()
            )
            .await
            .unwrap(),
            ChildCompletion::RetryPark
        ));
        assert!(matches!(
            complete_child(state.clone(), backend, "child".into(), observation)
                .await
                .unwrap(),
            ChildCompletion::Settled
        ));
        assert_eq!(parks.0.load(Ordering::SeqCst), 2);
        assert_eq!(
            mj_controller::database::load_subagent("child")
                .unwrap()
                .unwrap()
                .noticed_turn,
            Some(10)
        );
    }

    // Hard-won: #1580: a reviewer's turn ended while its worker still held the unexecuted handback, and the missing row failed the whole review group.
    #[tokio::test]
    async fn a_reviewer_whose_handback_is_still_queued_is_not_scored_as_missing_one() {
        const CHILD: &str = "MJ_TEST_DELEGATION_QUEUED_HANDBACK";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "a_reviewer_whose_handback_is_still_queued_is_not_scored_as_missing_one",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "delegation-queued-handback")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let workspace = mj_controller::database::create_workspace("queued handback").unwrap();
        let parent = crate::daemon::tests::runtime_test_session(
            "parent",
            &workspace.id,
            mj_core::state::SessionState::Running,
        );
        let child = crate::daemon::tests::runtime_test_session(
            "child",
            &workspace.id,
            mj_core::state::SessionState::Running,
        );
        mj_controller::database::save_session(&parent).unwrap();
        let mut relation = crate::daemon::tests::runtime_test_subagent("child", "parent");
        relation.kind = mj_core::subagent::SubagentKind::Reviewer;
        relation.handback_tool = true;
        mj_controller::database::save_subagent_session(&child, &relation).unwrap();
        let manager = crate::daemon::tests::TestRemoteManager::for_session("child").await;
        let state = crate::daemon::tests::test_runtime_state_with_manager(&manager);
        let backend = Arc::new(ApiBackend::new(
            state.session_manager.client(),
            Arc::new(|_| None),
            Arc::new(BusyThenParked(AtomicUsize::new(0))),
        ));
        state.install_report_backend(&backend);
        let outcome = store_finished_turn("child", "turn", 10);
        let stored = mj_controller::database::load_subagent("child")
            .unwrap()
            .unwrap();
        // The turn ended, the worker answered its caller after its reply
        // budget, and the daemon has not executed the handback it holds. The
        // review host is never asked: nothing says the reviewer failed.
        assert!(matches!(
            settle_child(
                &state,
                &backend,
                mj_controller::upgrade::activity_unless_draining("test completion").unwrap(),
                stored,
                ChildSeen {
                    handback_queued: true,
                    in_flight: Vec::new(),
                    liveness: None,
                    turn_imminent_until_ms: None,
                },
                outcome,
                false,
            )
            .await
            .unwrap(),
            ChildCompletion::AwaitingHandback
        ));
    }

    // A child that asked for review and ended its turn is waiting for the
    // verdict. The completion loop must not treat that as a missing handback:
    // no reminder, no notice, no park, until the review is gone.
    #[tokio::test]
    async fn a_child_with_an_open_review_is_not_reminded_noticed_or_parked() {
        const CHILD: &str = "MJ_TEST_DELEGATION_OPEN_REVIEW";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "a_child_with_an_open_review_is_not_reminded_noticed_or_parked",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "delegation-open-review")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let workspace = mj_controller::database::create_workspace("open review").unwrap();
        let parent = crate::daemon::tests::runtime_test_session(
            "parent",
            &workspace.id,
            mj_core::state::SessionState::Running,
        );
        let child = crate::daemon::tests::runtime_test_session(
            "child",
            &workspace.id,
            mj_core::state::SessionState::Running,
        );
        mj_controller::database::save_session(&parent).unwrap();
        let mut relation = crate::daemon::tests::runtime_test_subagent("child", "parent");
        relation.handback_tool = true;
        mj_controller::database::save_subagent_session(&child, &relation).unwrap();
        let manager = crate::daemon::tests::TestRemoteManager::for_session("child").await;
        let state = crate::daemon::tests::test_runtime_state_with_manager(&manager);
        let parks = Arc::new(BusyThenParked(AtomicUsize::new(1)));
        let backend = Arc::new(ApiBackend::new(
            state.session_manager.client(),
            Arc::new(|_| None),
            parks.clone(),
        ));
        state.install_report_backend(&backend);
        let outcome = store_finished_turn("child", "turn", 10);
        publish_idle_child(&manager, &outcome).await;
        let stored = mj_controller::database::load_subagent("child")
            .unwrap()
            .unwrap();
        let settle = |review_open, handback_queued| {
            settle_child(
                &state,
                &backend,
                mj_controller::upgrade::activity_unless_draining("test completion").unwrap(),
                stored.clone(),
                ChildSeen {
                    handback_queued,
                    in_flight: Vec::new(),
                    liveness: None,
                    turn_imminent_until_ms: None,
                },
                outcome.clone(),
                review_open,
            )
        };
        assert!(matches!(
            settle(true, false).await.unwrap(),
            ChildCompletion::AwaitingReview
        ));
        // A handback still in the queue, retried while the review host
        // restores reviews, decides the report; the ended turn does not.
        assert!(matches!(
            settle(false, true).await.unwrap(),
            ChildCompletion::AwaitingHandback
        ));
        assert_eq!(parks.0.load(Ordering::SeqCst), 1, "no park attempt");
        assert_eq!(
            mj_controller::database::load_subagent("child")
                .unwrap()
                .unwrap()
                .noticed_turn,
            None
        );
        let report = mj_controller::database::load_subagent_report("child").unwrap();
        assert!(report.reminder.is_none() && report.reminder_failed_for.is_none());
        // With the review gone, the same turn is judged as before: the child
        // handed back, so it is reported and parked.
        assert!(
            mj_controller::database::record_subagent_handback(
                "child",
                &mj_core::subagent::SubagentHandback {
                    command_id: "turn".into(),
                    message: "done".into(),
                    recorded_at_ms: 1,
                },
            )
            .unwrap()
        );
        assert!(matches!(
            settle(false, false).await.unwrap(),
            ChildCompletion::Settled
        ));
        assert_eq!(parks.0.load(Ordering::SeqCst), 2);
        assert_eq!(
            mj_controller::database::load_subagent("child")
                .unwrap()
                .unwrap()
                .noticed_turn,
            Some(10)
        );
    }

    // A completion is decided from the readers' snapshot, which refreshes after
    // the write that makes a turn durable returns, while the observation comes
    // from the session actor and can run ahead of it. Behind the observation the
    // snapshot says nothing yet: no report, no park, and the completion asks
    // again; once it has caught up the report is enqueued and only then is the
    // child parked, once.
    #[tokio::test]
    async fn a_child_is_not_parked_until_the_parent_has_its_report() {
        const CHILD: &str = "MJ_TEST_DELEGATION_PARK_AFTER_REPORT";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "a_child_is_not_parked_until_the_parent_has_its_report",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "delegation-park-after-report")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let workspace = mj_controller::database::create_workspace("park after report").unwrap();
        let parent = crate::daemon::tests::runtime_test_session(
            "parent",
            &workspace.id,
            mj_core::state::SessionState::Running,
        );
        let child = crate::daemon::tests::runtime_test_session(
            "child",
            &workspace.id,
            mj_core::state::SessionState::Running,
        );
        mj_controller::database::save_session(&parent).unwrap();
        mj_controller::database::save_subagent_session(
            &child,
            &crate::daemon::tests::runtime_test_subagent("child", "parent"),
        )
        .unwrap();
        let manager = crate::daemon::tests::TestRemoteManager::for_session("child").await;
        let state = crate::daemon::tests::test_runtime_state_with_manager(&manager);
        // Every park attempt succeeds, so a park can only be refused by the rule.
        let parks = Arc::new(BusyThenParked(AtomicUsize::new(1)));
        let backend = Arc::new(ApiBackend::new(
            state.session_manager.client(),
            Arc::new(|_| None),
            parks.clone(),
        ));
        state.install_report_backend(&backend);
        review_host_ready(&state).await;

        // The snapshot holds the child's earlier turn; the observation is the
        // turn after it.
        let earlier = store_finished_turn("child", "earlier-turn", 5);
        let newer = mj_core::state::MaterializedTurnOutcome {
            command_id: "turn".into(),
            completed_ordinal: 10,
            ..earlier
        };
        publish_idle_child(&manager, &newer).await;
        let observation = DelegationObservation {
            requests: Default::default(),
            peer_accepted: Default::default(),
            completed: Vec::new(),
            in_flight: Vec::new(),
            credential_signal: None,
            work_liveness: None,
            undelivered_mailbox_event_keys: Vec::new(),
            turn_imminent_until_ms: None,
            outcome: Some(newer),
        };
        let complete = || {
            complete_child(
                state.clone(),
                backend.clone(),
                "child".into(),
                observation.clone(),
            )
        };
        let told = || {
            mj_controller::database::pending_mailbox_events(10)
                .unwrap()
                .len()
        };
        assert!(matches!(
            complete().await.unwrap(),
            ChildCompletion::RetryPark
        ));
        assert_eq!(parks.0.load(Ordering::SeqCst), 1, "no park while behind");
        assert_eq!(told(), 0, "nothing is reported from a snapshot behind");

        // The snapshot catches up: the report is enqueued, and then the child is
        // parked.
        store_finished_turn("child", "turn", 10);
        assert!(matches!(
            complete().await.unwrap(),
            ChildCompletion::Settled
        ));
        assert_eq!(parks.0.load(Ordering::SeqCst), 2, "parked once, after");
        assert_eq!(told(), 1, "the parent has its report");
        let marker = mj_controller::database::load_subagent("child")
            .unwrap()
            .unwrap()
            .reported_finish
            .expect("the report's marker is written with it");
        assert!(marker.covers(10));
    }

    struct ParkedParents;
    impl ExportRuntime for ParkedParents {
        fn session_record(&self, session_id: &str) -> Option<mj_core::state::SessionRecord> {
            session_id.starts_with("parent").then(|| {
                crate::daemon::tests::runtime_test_session(
                    session_id,
                    "workspace",
                    mj_core::state::SessionState::Running,
                )
            })
        }
        fn park_subagent(self: Arc<Self>, _: String) -> BoxFuture<'static, Result<ParkOutcome>> {
            Box::pin(async { Ok(ParkOutcome::Parked) })
        }
    }

    // After a failed review-host startup recovery its open-review answer is an
    // error. Delegation decides what that means: the child settles as having
    // no open review, whatever its parent's review choice.
    #[tokio::test]
    async fn children_settle_when_the_review_host_failed_its_startup_recovery() {
        const CHILD: &str = "MJ_TEST_DELEGATION_REVIEW_HOST_FAILED";
        if std::env::var_os(CHILD).is_none() {
            let root = tempfile::tempdir().unwrap();
            IsolatedTest::new(test_name(
                module_path!(),
                "children_settle_when_the_review_host_failed_its_startup_recovery",
            ))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", "delegation-review-host-failed")
            .isolated_store(root.path())
            .run();
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let workspace = mj_controller::database::create_workspace("host failed").unwrap();
        let mut controller = mj_controller::controller::Controller {
            config: Default::default(),
            state: Default::default(),
        };
        for (parent_id, child_id, review) in [
            (
                "parent-off",
                "child-off",
                mj_core::config::SessionReview::Off,
            ),
            (
                "parent-push",
                "child-push",
                mj_core::config::SessionReview::Push {
                    reviewers: Some(vec![mj_core::config::SubagentChoice {
                        model: "review-model".into(),
                        effort: None,
                    }]),
                },
            ),
        ] {
            let mut parent = crate::daemon::tests::runtime_test_session(
                parent_id,
                &workspace.id,
                mj_core::state::SessionState::Running,
            );
            parent.review = Some(Box::new(review));
            let child = crate::daemon::tests::runtime_test_session(
                child_id,
                &workspace.id,
                mj_core::state::SessionState::Running,
            );
            mj_controller::database::save_session(&parent).unwrap();
            let relation = crate::daemon::tests::runtime_test_subagent(child_id, parent_id);
            mj_controller::database::save_subagent_session(&child, &relation).unwrap();
            controller.state.sessions.insert(parent_id.into(), parent);
            controller.state.sessions.insert(child_id.into(), child);
            controller
                .state
                .subagents
                .insert(child_id.into(), relation.into());
        }
        let state = crate::daemon::tests::test_runtime_state_with(controller);
        state
            .review_host()
            .fail_startup_recovery("the sweep could not read the store");
        assert!(
            state
                .review_host()
                .has_open_review("child-push")
                .await
                .is_err(),
            "the host answers with an error once its recovery failed"
        );
        let backend = Arc::new(ApiBackend::new(
            state.session_manager.client(),
            Arc::new(|_| None),
            Arc::new(ParkedParents),
        ));
        state.install_report_backend(&backend);
        for child in ["child-off", "child-push"] {
            let observation = DelegationObservation {
                requests: Default::default(),
                peer_accepted: Default::default(),
                completed: Vec::new(),
                in_flight: Vec::new(),
                credential_signal: None,
                work_liveness: None,
                undelivered_mailbox_event_keys: Vec::new(),
                turn_imminent_until_ms: None,
                outcome: Some(mj_core::state::MaterializedTurnOutcome {
                    work_facts: None,
                    answered_through: None,
                    diagnostic: None,
                    usage: None,
                    command_id: "turn".into(),
                    accepted_ordinal: Some(1),
                    turn_start_position: None,
                    completed_ordinal: 10,
                    completed_at_ms: 1,
                    outcome: mj_core::state::TurnOutcomeKind::Completed {
                        stop_reason: "end_turn".into(),
                    },
                }),
            };
            assert!(
                matches!(
                    complete_child(state.clone(), backend.clone(), child.into(), observation)
                        .await
                        .unwrap(),
                    ChildCompletion::Settled
                ),
                "{child} settles"
            );
        }
    }

    // Everything a held-child test needs: a running parent, a child that has
    // the handback tool, and a park that counts its attempts.
    struct HeldChild {
        manager: crate::daemon::tests::TestRemoteManager,
        state: Arc<RuntimeState>,
        backend: Arc<ApiBackend>,
        parks: Arc<ToggleParent>,
        _upgrades: crate::worker_upgrade::WorkerUpgradeCoordinator,
    }

    struct ToggleParent {
        running: std::sync::atomic::AtomicBool,
        parks: AtomicUsize,
    }
    impl ExportRuntime for ToggleParent {
        fn session_record(&self, session_id: &str) -> Option<mj_core::state::SessionRecord> {
            matches!(session_id, "parent" | "child").then(|| {
                crate::daemon::tests::runtime_test_session(
                    session_id,
                    "workspace",
                    if session_id == "parent" && !self.running.load(Ordering::SeqCst) {
                        mj_core::state::SessionState::Stopped
                    } else {
                        mj_core::state::SessionState::Running
                    },
                )
            })
        }
        fn park_subagent(self: Arc<Self>, _: String) -> BoxFuture<'static, Result<ParkOutcome>> {
            Box::pin(async move {
                self.parks.fetch_add(1, Ordering::SeqCst);
                Ok(ParkOutcome::Parked)
            })
        }
    }

    impl HeldChild {
        async fn new(name: &str) -> Self {
            Self::with_report_backend(name, true).await
        }

        async fn new_orchestrator(name: &str) -> Self {
            Self::with_report_backend_and_orchestrator(name, true, true).await
        }

        /// `report_backend` says whether to install the test's own report
        /// backend; a test that runs the delegation loop leaves it to the loop.
        async fn with_report_backend(name: &str, report_backend: bool) -> Self {
            Self::with_report_backend_and_orchestrator(name, report_backend, false).await
        }

        async fn with_report_backend_and_orchestrator(
            name: &str,
            report_backend: bool,
            orchestrator: bool,
        ) -> Self {
            let workspace = mj_controller::database::create_workspace(name).unwrap();
            let parent = crate::daemon::tests::runtime_test_session(
                "parent",
                &workspace.id,
                mj_core::state::SessionState::Running,
            );
            let child = crate::daemon::tests::runtime_test_session(
                "child",
                &workspace.id,
                mj_core::state::SessionState::Running,
            );
            mj_controller::database::save_session(&parent).unwrap();
            let mut relation = crate::daemon::tests::runtime_test_subagent("child", "parent");
            relation.handback_tool = true;
            relation.orchestrator = orchestrator;
            mj_controller::database::save_subagent_session(&child, &relation).unwrap();
            let manager =
                crate::daemon::tests::TestRemoteManager::for_sessions(&["child", "parent"]).await;
            // The live daemon keeps this coordinator for its lifetime. Dropping
            // it closes the shared gate and correctly defers every park.
            let (state, upgrades) =
                crate::daemon::tests::test_runtime_state_with_live_upgrade(&manager);
            assert!(!state.session_gate().is_closed());
            let parks = Arc::new(ToggleParent {
                running: true.into(),
                parks: AtomicUsize::new(0),
            });
            let backend = Arc::new(ApiBackend::new(
                state.session_manager.client(),
                Arc::new(|_| None),
                parks.clone(),
            ));
            if report_backend {
                state.install_report_backend(&backend);
            }
            Self {
                manager,
                state,
                backend,
                parks,
                _upgrades: upgrades,
            }
        }

        /// The child idle after `turn`, as its worker published it.
        async fn child_ended(&self, turn: &mj_core::state::MaterializedTurnOutcome) {
            self.child_ended_with(turn, Vec::new(), false).await;
        }

        /// The child idle after `turn` with the harness tracking `tasks`, and a
        /// prompt queued behind it when `queued`.
        async fn child_ended_with(
            &self,
            turn: &mj_core::state::MaterializedTurnOutcome,
            tasks: Vec<mj_core::relay::BackgroundCommand>,
            queued: bool,
        ) {
            self.child_ended_with_settle(turn, tasks, queued, None)
                .await;
        }

        /// [`Self::child_ended_with`] carrying the worker's own task-settle
        /// fact, so a harness turn of the child's own may be about to open.
        async fn child_ended_with_settle(
            &self,
            turn: &mj_core::state::MaterializedTurnOutcome,
            tasks: Vec<mj_core::relay::BackgroundCommand>,
            queued: bool,
            task_settled_at_ms: Option<i64>,
        ) {
            let mut view = crate::daemon::tests::ready_startup_view();
            let snapshot = view.snapshot.as_mut().unwrap();
            snapshot.materialized.last_turn_outcome = Some(turn.clone());
            if queued {
                snapshot.materialized.queued_prompts.push(
                    mj_core::state::MaterializedQueuedPrompt {
                        command_id: "next".into(),
                        kind: Default::default(),
                        content: Vec::new(),
                        queued_at_ms: 1,
                        accepted_ordinal: Some(turn.completed_ordinal + 1),
                    },
                );
            }
            // The journal position marks which publication the actor serves.
            let mut operational = (*snapshot.operational).clone();
            operational.background_commands = tasks;
            operational.task_settled_at_ms = task_settled_at_ms;
            operational.latest_ordinal = turn.completed_ordinal;
            snapshot.operational = operational.into();
            self.manager
                .publisher
                .publish("child".into(), view)
                .await
                .unwrap();
            let handle = self
                .state
                .session_manager
                .client()
                .session("child".to_owned())
                .await
                .unwrap();
            tokio::time::timeout(Duration::from_secs(5), async {
                while handle.view().snapshot.as_ref().is_none_or(|snapshot| {
                    snapshot.operational.latest_ordinal != turn.completed_ordinal
                }) {
                    tokio::time::sleep(Duration::from_millis(10)).await;
                }
            })
            .await
            .expect("the child's view is served");
        }

        /// What the delegation loop does with the child's ended turn, and the
        /// commands it sent the child's worker meanwhile.
        async fn settle(
            &mut self,
            liveness: Option<mj_core::work_facts::WorkLiveness>,
            outcome: &mj_core::state::MaterializedTurnOutcome,
        ) -> (
            ChildCompletion,
            Vec<(String, String, mj_core::relay::RelayCommand)>,
        ) {
            self.settle_imminent(liveness, outcome, None).await
        }

        /// [`Self::settle`] with the harness turn the worker may be about to
        /// open, as its observation reports it.
        async fn settle_imminent(
            &mut self,
            liveness: Option<mj_core::work_facts::WorkLiveness>,
            outcome: &mj_core::state::MaterializedTurnOutcome,
            turn_imminent_until_ms: Option<i64>,
        ) -> (
            ChildCompletion,
            Vec<(String, String, mj_core::relay::RelayCommand)>,
        ) {
            let (done, sent) = self
                .settle_failing(liveness, outcome, turn_imminent_until_ms, Vec::new())
                .await;
            (done.unwrap(), sent)
        }

        /// [`Self::settle`] with the worker failing the first submissions.
        async fn settle_failing(
            &mut self,
            liveness: Option<mj_core::work_facts::WorkLiveness>,
            outcome: &mj_core::state::MaterializedTurnOutcome,
            turn_imminent_until_ms: Option<i64>,
            failures: Vec<mj_client::session::SubmitFailure>,
        ) -> (
            Result<ChildCompletion>,
            Vec<(String, String, mj_core::relay::RelayCommand)>,
        ) {
            let stored = mj_controller::database::load_subagent("child")
                .unwrap()
                .unwrap();
            let (done, sent) = tokio::join!(
                settle_child(
                    &self.state,
                    &self.backend,
                    mj_controller::upgrade::activity_unless_draining("test completion").unwrap(),
                    stored,
                    ChildSeen {
                        handback_queued: false,
                        in_flight: Vec::new(),
                        liveness,
                        turn_imminent_until_ms,
                    },
                    outcome.clone(),
                    false,
                ),
                self.manager.answer_submissions(failures)
            );
            (done, sent)
        }

        /// The parent's view with the given facts, waited for until the
        /// actor serves it.
        async fn parent_view(
            &self,
            execution: mj_core::state::MaterializedExecutionState,
            latest_ordinal: u64,
            undelivered: Vec<String>,
        ) {
            let mut view = crate::daemon::tests::ready_startup_view();
            let snapshot = view.snapshot.as_mut().unwrap();
            snapshot.materialized.execution = execution;
            let mut operational = (*snapshot.operational).clone();
            operational.latest_ordinal = latest_ordinal;
            operational.undelivered_mailbox_event_keys = undelivered;
            snapshot.operational = operational.into();
            self.manager
                .publisher
                .publish("parent".into(), view)
                .await
                .unwrap();
            let handle = self
                .state
                .session_manager
                .client()
                .session("parent".to_owned())
                .await
                .unwrap();
            tokio::time::timeout(Duration::from_secs(5), async {
                while handle
                    .view()
                    .snapshot
                    .as_ref()
                    .is_none_or(|snapshot| snapshot.operational.latest_ordinal != latest_ordinal)
                {
                    tokio::time::sleep(Duration::from_millis(10)).await;
                }
            })
            .await
            .expect("the parent's view is served");
        }

        /// The park lifecycle, with the worker answering what it is asked. Past
        /// the task stop it fails (the test has no worker target), so only what
        /// reached the worker is observed; the outcome is returned.
        async fn park(&mut self) -> Result<ParkOutcome> {
            let state = self.state.clone();
            let (outcome, _) = tokio::join!(
                state.park_subagent("child".into()),
                self.manager.answer_submissions(Vec::new())
            );
            outcome
        }

        fn told(&self) -> usize {
            mj_controller::database::pending_mailbox_events(10)
                .unwrap()
                .len()
        }
    }

    fn turn_at(
        command_id: &str,
        completed_ordinal: u64,
        completed_at_ms: i64,
        work_facts: Option<mj_core::work_facts::WorkFacts>,
    ) -> mj_core::state::MaterializedTurnOutcome {
        let mut turn = store_finished_turn("child", command_id, completed_ordinal);
        turn.completed_at_ms = completed_at_ms;
        turn.work_facts = work_facts;
        // The readers' snapshot holds the same turn as the observation.
        let mut conversation = mj_core::state::MaterializedSession::empty("child");
        conversation.applied_event_ordinal = completed_ordinal;
        conversation.applied_event_digest = format!("{completed_ordinal:064x}");
        conversation.last_turn_outcome = Some(turn.clone());
        mj_controller::database::save_materialized_session(&conversation).unwrap();
        turn
    }

    fn liveness(completed_ordinal: u64, alive: u32) -> Option<mj_core::work_facts::WorkLiveness> {
        Some(mj_core::work_facts::WorkLiveness {
            completed_ordinal,
            alive,
            checked_at_ms: 0,
        })
    }

    fn one_running_process() -> mj_core::work_facts::WorkFacts {
        use mj_core::work_facts::*;
        WorkFacts {
            observed_at_ms: 0,
            processes: Observed::Known(ProcessFacts {
                running: 1,
                shown: vec![RunningProcess {
                    pid: 41,
                    elapsed_secs: 12,
                    command: "cargo test".into(),
                    detached: false,
                }],
                omitted: 0,
                identities: vec![ProcessIdentity {
                    pid: 41,
                    start: "s".into(),
                }],
                unattributed: 0,
            }),
            worktree: Observed::unavailable("not under test"),
        }
    }

    fn isolated(test: &str, instance: &str) -> bool {
        const CHILD: &str = "MJ_TEST_DELEGATION_HOLD";
        if std::env::var_os(CHILD).is_some() {
            return true;
        }
        let root = tempfile::tempdir().unwrap();
        IsolatedTest::new(test_name(module_path!(), test))
            .env(CHILD, "1")
            .env("MJ_INSTANCE", instance)
            .isolated_store(root.path())
            .run();
        false
    }

    // A child that ended its reminder turn waiting for its own processes is
    // neither reported nor parked. When they exit it is woken once; after the
    // give-up time it is asked once to hand back what it has, and only if that
    // turn also ends without a handback is its last message reported.
    #[tokio::test]
    async fn a_held_child_is_woken_once_and_given_up_on_only_after_its_deadline() {
        if !isolated(
            "a_held_child_is_woken_once_and_given_up_on_only_after_its_deadline",
            "delegation-held-child",
        ) {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::new("held child").await;
        let now = mj_core::clock::epoch_millis();
        let reminder = mj_core::subagent::handback_reminder_command_id(10);
        let turn = turn_at(&reminder, 20, now, Some(one_running_process()));
        held.child_ended(&turn).await;

        // Waiting: no report, no park, no prompt, and nothing marked. Judged
        // again from the same state, as a restarted loop would.
        for _ in 0..2 {
            let (done, sent) = held.settle(liveness(20, 2), &turn).await;
            assert!(
                matches!(done, ChildCompletion::Held { recheck_at_ms } if recheck_at_ms == now + mj_core::subagent::HOLD_GIVE_UP_MS)
            );
            assert!(sent.is_empty(), "{sent:?}");
        }
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 0);
        assert_eq!(held.told(), 0);
        assert_eq!(
            mj_controller::database::load_subagent("child")
                .unwrap()
                .unwrap()
                .noticed_turn,
            None
        );

        // The processes exited: one wake prompt, still no report or park.
        let (done, sent) = held.settle(liveness(20, 0), &turn).await;
        assert!(matches!(done, ChildCompletion::FollowUpSent));
        assert_eq!(
            sent,
            vec![(
                "child".to_owned(),
                "hold-wake-20".to_owned(),
                mj_core::relay::RelayCommand::HoldFollowUp {
                    completed_command_id: reminder.clone(),
                    completed_ordinal: 20,
                    kind: mj_core::subagent::HoldFollowUpKind::ProcessesExited,
                    running: Vec::new(),
                }
            )]
        );
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 0);
        assert_eq!(held.told(), 0);

        // The woken child ended its turn without a handback: it is reminded
        // under the reminder's own id, not woken again, and held afresh.
        let woken = turn_at("hold-wake-20", 30, now, None);
        held.child_ended(&woken).await;
        let (done, sent) = held.settle(None, &woken).await;
        assert!(matches!(done, ChildCompletion::Settled));
        assert_eq!(
            sent.iter()
                .map(|(_, id, _)| id.as_str())
                .collect::<Vec<_>>(),
            ["handback-reminder-30"]
        );

        // Past the deadline with processes still running: one give-up prompt
        // naming them.
        let stale = now - mj_core::subagent::HOLD_GIVE_UP_MS - 1_000;
        let reminder = mj_core::subagent::handback_reminder_command_id(30);
        let turn = turn_at(&reminder, 40, stale, Some(one_running_process()));
        held.child_ended(&turn).await;
        let (done, sent) = held.settle(liveness(40, 1), &turn).await;
        assert!(matches!(done, ChildCompletion::FollowUpSent));
        let [(_, id, command)] = sent.as_slice() else {
            panic!("exactly one give-up prompt: {sent:?}");
        };
        assert_eq!(id, "hold-give-up-40");
        assert!(matches!(
            command,
            mj_core::relay::RelayCommand::HoldFollowUp {
                kind: mj_core::subagent::HoldFollowUpKind::GiveUp,
                running,
                ..
            } if running.len() == 1 && running[0].contains("cargo test")
        ));
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 0);

        // The give-up turn ended without a handback: its last message is the
        // report, and the child is parked.
        let gave_up = turn_at("hold-give-up-40", 50, now, None);
        held.child_ended(&gave_up).await;
        let (done, sent) = held.settle(None, &gave_up).await;
        assert!(
            matches!(done, ChildCompletion::Settled),
            "{}",
            match done {
                ChildCompletion::RetryPark => "RetryPark",
                ChildCompletion::Held { .. } => "Held",
                ChildCompletion::FollowUpSent => "FollowUpSent",
                ChildCompletion::ParkAfterParentTurn { .. } => "ParkAfterParentTurn",
                ChildCompletion::AwaitingReview => "AwaitingReview",
                ChildCompletion::AwaitingChildren => "AwaitingChildren",
                ChildCompletion::AwaitingHandback => "AwaitingHandback",
                ChildCompletion::Draining => "Draining",
                ChildCompletion::Settled => "Settled",
            }
        );
        assert!(sent.is_empty(), "{sent:?}");
        assert_eq!(held.told(), 1, "the parent hears of it once");
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 1);
    }

    // A background task that settles while the child is idle means the harness
    // is about to start a turn of its own; Kimi answers the wake prompt with an
    // empty ACP EndTurn and runs its text only after that turn. The hold must
    // wait for the notification turn instead of racing it, and still wake the
    // child when no such turn ever opens.
    #[tokio::test]
    async fn a_held_child_waits_out_an_imminent_harness_turn_before_its_wake() {
        if !isolated(
            "a_held_child_waits_out_an_imminent_harness_turn_before_its_wake",
            "delegation-held-imminent",
        ) {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::new("held imminent child").await;
        let now = mj_core::clock::epoch_millis();
        let reminder = mj_core::subagent::handback_reminder_command_id(10);
        let turn = turn_at(&reminder, 20, now, Some(one_running_process()));
        held.child_ended(&turn).await;
        let reopen_at = now
            .saturating_add(mj_core::activity::IMMINENT_TURN_WINDOW_MS)
            .saturating_add(1);

        // The processes exited, but the worker says a settlement it answers
        // with a turn of its own is still recent. No prompt may race that turn.
        let (done, sent) = held
            .settle_imminent(liveness(20, 0), &turn, Some(reopen_at))
            .await;
        assert!(
            matches!(done, ChildCompletion::Held { recheck_at_ms } if recheck_at_ms == reopen_at),
            "the hold must be judged again when the turn window ends"
        );
        assert!(
            sent.is_empty(),
            "no prompt may race the notification turn: {sent:?}"
        );
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 0);
        assert_eq!(held.told(), 0);

        // No turn opened. Once the window is over the wake goes out as before.
        let (done, sent) = held.settle(liveness(20, 0), &turn).await;
        assert!(matches!(done, ChildCompletion::FollowUpSent));
        assert_eq!(
            sent.iter()
                .map(|(_, id, _)| id.as_str())
                .collect::<Vec<_>>(),
            ["hold-wake-20"]
        );
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 0);
        assert_eq!(held.told(), 0);
    }

    // The observation that decided a hold can predate the worker's task settle.
    // The send then goes out with no window in its observation; the worker
    // rechecks its own view, refuses it as "not now", and the daemon must defer
    // to the end of that window instead of ending the hold or retrying on the
    // failure timer.
    #[tokio::test]
    async fn a_stale_observation_wake_waits_for_the_workers_own_turn_window() {
        if !isolated(
            "a_stale_observation_wake_waits_for_the_workers_own_turn_window",
            "delegation-stale-observation",
        ) {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::new("stale observation child").await;
        let now = mj_core::clock::epoch_millis();
        let reminder = mj_core::subagent::handback_reminder_command_id(10);
        let turn = turn_at(&reminder, 20, now, Some(one_running_process()));
        // The worker has published the settle; the observation the daemon
        // decided from did not carry it.
        held.child_ended_with_settle(&turn, Vec::new(), false, Some(now))
            .await;
        let reopen_at = now
            .saturating_add(mj_core::activity::IMMINENT_TURN_WINDOW_MS)
            .saturating_add(1);

        let (done, sent) = held
            .settle_failing(liveness(20, 0), &turn, None, vec![failure(true, false)])
            .await;
        assert!(
            matches!(
                &done,
                Ok(ChildCompletion::Held { recheck_at_ms }) if *recheck_at_ms == reopen_at
            ),
            "a stale observation must defer to the worker's turn window"
        );
        assert_eq!(sent.len(), 1, "the wake was attempted once");
        assert_eq!(sent[0].1, "hold-wake-20");
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 0);
        assert_eq!(held.told(), 0);
    }

    fn failure(unconfirmed: bool, refused: bool) -> mj_client::session::SubmitFailure {
        mj_client::session::SubmitFailure {
            message: "the worker said no".into(),
            unconfirmed,
            refused,
        }
    }

    // A follow-up that did not reach the worker decided nothing: the child stays
    // held and the loop retries the same command, whether the worker could not
    // take it yet, the session was not reachable or the acknowledgement was
    // lost. Only the worker's own refusal of a completion that is no longer
    // current ends the hold.
    // Hard-won: review round 1: a failed HoldFollowUp stranded a held child as sent.
    #[tokio::test]
    async fn a_follow_up_that_did_not_arrive_is_retried_and_only_a_stale_refusal_settles() {
        if !isolated(
            "a_follow_up_that_did_not_arrive_is_retried_and_only_a_stale_refusal_settles",
            "delegation-follow-up-failure",
        ) {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::new("follow up failure").await;
        let now = mj_core::clock::epoch_millis();
        let reminder = mj_core::subagent::handback_reminder_command_id(10);
        let turn = turn_at(&reminder, 20, now, Some(one_running_process()));
        held.child_ended(&turn).await;

        // Not sent (a plain error), and a lost acknowledgement: both retried
        // with the same id, nothing marked, no report, no park.
        for failing in [failure(false, false), failure(true, false)] {
            let (done, sent) = held
                .settle_failing(liveness(20, 0), &turn, None, vec![failing])
                .await;
            assert!(done.is_err(), "the loop must retry with backoff");
            assert_eq!(sent.len(), 1);
            assert_eq!(sent[0].1, "hold-wake-20");
        }
        assert_eq!(
            mj_controller::database::load_subagent("child")
                .unwrap()
                .unwrap()
                .noticed_turn,
            None
        );
        assert_eq!(
            (held.told(), held.parks.parks.load(Ordering::SeqCst)),
            (0, 0)
        );

        // The retry succeeds once; the child is waiting on its follow-up and is
        // judged again at its next observation.
        let (done, sent) = held
            .settle_failing(liveness(20, 0), &turn, None, Vec::new())
            .await;
        assert!(matches!(done.unwrap(), ChildCompletion::FollowUpSent));
        assert_eq!(sent.len(), 1);
        assert_eq!(sent[0].1, "hold-wake-20");

        // The worker refuses it as stale: the child moved on, so its last
        // message is reported once and nothing is sent again.
        let (done, sent) = held
            .settle_failing(liveness(20, 0), &turn, None, vec![failure(false, true)])
            .await;
        assert!(matches!(done.unwrap(), ChildCompletion::Settled));
        assert_eq!(sent.len(), 1);
        assert_eq!(held.told(), 1);
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 1);
    }

    // A reader with no worker to ask cannot say a child is not waiting; it must
    // not count a held child as handed back.
    // Hard-won: review round 1: a detached held child read as handed back.
    #[tokio::test]
    async fn a_held_child_whose_worker_is_not_attached_has_not_handed_back() {
        if !isolated(
            "a_held_child_whose_worker_is_not_attached_has_not_handed_back",
            "delegation-detached-held-child",
        ) {
            return;
        }
        use mj_core::subagent::Liveness;
        let _writer = mj_controller::database::install_isolated_test_writer();
        let _held = HeldChild::new("detached held").await;
        let reminder = mj_core::subagent::handback_reminder_command_id(10);
        turn_at(&reminder, 20, mj_core::clock::epoch_millis(), None);
        assert!(
            !mj_controller::controller::subagent_has_handed_back("child", &Liveness::Unknown)
                .unwrap()
        );
        assert!(
            mj_controller::controller::subagent_has_handed_back("child", &Liveness::Known(None))
                .unwrap(),
            "a connected worker that publishes nothing keeps today's last-message report"
        );
    }

    // A park stops the processes the child started, so a told child with live
    // processes waits for the end of the parent turn that received its report,
    // and the parent's answer to it ends the park for good.
    #[tokio::test]
    async fn a_told_child_with_live_processes_is_parked_after_its_parents_turn() {
        if !isolated(
            "a_told_child_with_live_processes_is_parked_after_its_parents_turn",
            "delegation-park-after-parent-turn",
        ) {
            return;
        }
        use mj_core::state::MaterializedExecutionState::{Idle, Running};
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::new("park gate").await;
        let turn = turn_at("turn", 10, 1, None);
        held.child_ended(&turn).await;
        assert!(
            mj_controller::database::record_subagent_handback(
                "child",
                &mj_core::subagent::SubagentHandback {
                    command_id: "turn".into(),
                    message: "done".into(),
                    recorded_at_ms: 1,
                },
            )
            .unwrap()
        );
        let parked = |held: &HeldChild| held.parks.parks.load(Ordering::SeqCst);

        // The parent is still in the turn that will receive the report.
        held.parent_view(Running { started_at_ms: 1 }, 1, Vec::new())
            .await;
        let (done, _) = held.settle(liveness(10, 1), &turn).await;
        assert!(matches!(
            done,
            ChildCompletion::ParkAfterParentTurn { ref parent } if parent == "parent"
        ));
        assert_eq!((held.told(), parked(&held)), (1, 0));

        // The parent's worker accepted the report but has not handed it to
        // the agent: the idle parent is about to run the turn that gets it.
        let key = mj_controller::database::load_report_mail("parent", "child")
            .unwrap()
            .expect("the report is in the outbox")
            .key;
        record_mailbox_receipt(&key, "mailbox-command", 12).unwrap();
        held.parent_view(Idle, 12, vec![key.clone()]).await;
        let (done, _) = held.settle(liveness(10, 1), &turn).await;
        assert!(matches!(done, ChildCompletion::ParkAfterParentTurn { .. }));
        assert_eq!(parked(&held), 0);

        // Delivered, and the parent idle again: its turn has ended.
        held.parent_view(Idle, 13, Vec::new()).await;
        let (done, _) = held.settle(liveness(10, 1), &turn).await;
        assert!(matches!(done, ChildCompletion::Settled));
        assert_eq!(parked(&held), 1);
    }

    // The park refuses while the harness tracks a background command, so the
    // park's own serialized decision asks the child's worker to stop its tasks
    // first. It does so only for an idle child with no message of the parent
    // waiting in its outbox: a "continue" sent during the grace turn would
    // otherwise find its work killed.
    // Hard-won: review round 2 and 4: a told child with a harness background
    // command was never parked, and the stop must not race the parent's message.
    #[tokio::test]
    async fn the_park_stops_a_told_childs_background_tasks_unless_work_is_waiting() {
        if !isolated(
            "the_park_stops_a_told_childs_background_tasks_unless_work_is_waiting",
            "delegation-stop-background-tasks",
        ) {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::new("stop tasks").await;
        let turn = turn_at("turn", 10, 1, None);
        let task = |id: &str, can_stop| mj_core::relay::BackgroundCommand {
            id: id.into(),
            started_at_ms: 1,
            command: "sleep 1000".into(),
            can_stop,
        };
        let tasks = vec![task("task-1", true), task("task-2", false)];
        // A prompt is queued: the child has work, nothing is stopped.
        held.child_ended_with(&turn, tasks.clone(), true).await;
        let _ = held.park().await;
        assert!(held.manager.stopped_tasks.is_empty());

        // The parent's message is in the outbox: nothing is stopped and the
        // park is refused.
        held.child_ended_with(&turn, tasks.clone(), false).await;
        let event = mj_core::mailbox::MailboxEvent {
            key: "subagent-message-r1".into(),
            source: "mjolnir".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                text: "continue".into(),
            },
        };
        mj_controller::database::enqueue_mailbox_event(
            &event.key,
            "child",
            &serde_json::to_string(&event).unwrap(),
            true,
            false,
        )
        .unwrap();
        assert_eq!(held.park().await.unwrap(), ParkOutcome::Busy);
        assert!(held.manager.stopped_tasks.is_empty());
        record_mailbox_receipt(&event.key, "command", 3).unwrap();

        // Idle and nothing waiting: every task the worker can stop is stopped.
        let _ = held.park().await;
        assert_eq!(held.manager.stopped_tasks, ["task-1"]);
    }

    // A completion judges the observation it was started with. A change that
    // arrives while it runs, such as a queue dropping the follow-up it is
    // sending, has already been consumed by the time the child is put to wait,
    // so the child is judged again at once instead of waiting for another one.
    // Hard-won: review round 4: a change during a completion was lost behind its wait.
    #[tokio::test]
    async fn a_change_while_a_follow_up_is_being_sent_is_judged_without_waiting_for_another() {
        if !isolated(
            "a_change_while_a_follow_up_is_being_sent_is_judged_without_waiting_for_another",
            "delegation-lost-wakeup",
        ) {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::with_report_backend("lost wakeup", false).await;
        let now = mj_core::clock::epoch_millis();
        let reminder = mj_core::subagent::handback_reminder_command_id(10);
        let turn = turn_at(&reminder, 20, now, Some(one_running_process()));
        let (feed, updates) = mj_controller::session_manager::delegation_channel();
        let stop = CancellationToken::new();
        let (_services, task) = spawn_with_quota_source_reader(
            held.state.clone(),
            held.manager.control_for_test(),
            updates,
            stop.clone(),
            Arc::new(|_| Vec::new()),
        );
        let publisher = feed.register("child");
        let observe = |checked_at_ms| {
            let mut view = crate::daemon::tests::ready_startup_view();
            let snapshot = view.snapshot.as_mut().unwrap();
            snapshot.materialized.last_turn_outcome = Some(turn.clone());
            let mut operational = (*snapshot.operational).clone();
            operational.latest_ordinal = turn.completed_ordinal;
            operational.work_liveness = Some(mj_core::work_facts::WorkLiveness {
                completed_ordinal: 20,
                alive: 0,
                checked_at_ms,
            });
            snapshot.operational = operational.into();
            view
        };
        publisher.publish(&observe(1));
        let first = held.manager.next_submit().await;
        assert_eq!(first.1, "hold-wake-20");

        // While the first send is outstanding, the child is observed again.
        publisher.publish(&observe(2));
        tokio::time::sleep(Duration::from_millis(500)).await;
        first.2.send(Ok(99)).unwrap();

        let second = held.manager.next_submit().await;
        assert_eq!(second.1, "hold-wake-20");
        second.2.send(Ok(99)).unwrap();
        stop.cancel();
        task.await.unwrap().unwrap();
    }

    // Control: nothing alive, nothing to wait for; and a parent that is no
    // longer running cannot answer, so it holds nothing back.
    #[tokio::test]
    async fn a_child_without_live_processes_or_with_a_stopped_parent_is_parked_at_once() {
        if !isolated(
            "a_child_without_live_processes_or_with_a_stopped_parent_is_parked_at_once",
            "delegation-park-gate-open",
        ) {
            return;
        }
        use mj_core::state::MaterializedExecutionState::Running;
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::new("park gate open").await;
        let turn = turn_at("turn", 10, 1, None);
        held.child_ended(&turn).await;
        assert!(
            mj_controller::database::record_subagent_handback(
                "child",
                &mj_core::subagent::SubagentHandback {
                    command_id: "turn".into(),
                    message: "done".into(),
                    recorded_at_ms: 1,
                },
            )
            .unwrap()
        );
        held.parent_view(Running { started_at_ms: 1 }, 1, Vec::new())
            .await;
        let (done, _) = held.settle(liveness(10, 0), &turn).await;
        assert!(matches!(done, ChildCompletion::Settled));
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 1);

        held.parks.running.store(false, Ordering::SeqCst);
        let (done, _) = held.settle(liveness(10, 3), &turn).await;
        assert!(matches!(done, ChildCompletion::Settled));
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 2);
    }

    // The parent's answer to a report reaches the child's outbox before the
    // parent's turn ends. The park decision, serialized with the lifecycle,
    // sees it and leaves the worker running.
    #[tokio::test]
    async fn a_parent_message_in_the_outbox_prevents_the_park() {
        if !isolated(
            "a_parent_message_in_the_outbox_prevents_the_park",
            "delegation-park-outbox-message",
        ) {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let held = HeldChild::new("outbox message").await;
        let event = mj_core::mailbox::MailboxEvent {
            key: "subagent-message-r1".into(),
            source: "mjolnir".into(),
            wake: true,
            created_at_ms: 1,
            body: mj_core::mailbox::MailboxEventBody::ParentMessage {
                text: "continue".into(),
            },
        };
        mj_controller::database::enqueue_mailbox_event(
            &event.key,
            "child",
            &serde_json::to_string(&event).unwrap(),
            true,
            false,
        )
        .unwrap();
        assert_eq!(
            held.state.park_subagent("child".into()).await.unwrap(),
            ParkOutcome::Busy
        );
    }

    // Hard-won: #1574: a delivery refused by a holder re-polled every second and
    // warned each time instead of waiting for the holder's release.
    #[tokio::test(start_paused = true)]
    async fn a_delivery_refused_by_a_held_session_waits_for_its_release() {
        use mj_controller::recovery_gate::{BackgroundWork, RecoveryGate};
        let gate = Arc::new(RecoveryGate::default());
        let copy = gate
            .try_start("parent", BackgroundWork::WorkerReplacement)
            .unwrap();
        let other = gate
            .try_start("other", BackgroundWork::WorkerReplacement)
            .unwrap();
        let deferral = std::sync::atomic::AtomicBool::new(false);
        let mut waiting = Box::pin(admit_delivery(&gate, "parent", &deferral));
        assert!(futures::poll!(&mut waiting).is_pending());
        assert!(
            deferral.load(Ordering::Acquire),
            "a deferred wait frees its dispatch slot"
        );
        // Paused time: a retry timer would fire, a publication-driven wait does not.
        tokio::time::advance(Duration::from_secs(3600)).await;
        assert!(futures::poll!(&mut waiting).is_pending());
        // Another session's release is not this session's.
        drop(other);
        assert!(futures::poll!(&mut waiting).is_pending());
        drop(copy);
        assert!(futures::poll!(&mut waiting).is_ready());
        assert!(!deferral.load(Ordering::Acquire));
    }

    #[tokio::test]
    async fn orchestrator_awaits_live_depth_two_children_and_undelivered_mail() {
        if !isolated(
            "orchestrator_awaits_live_depth_two_children_and_undelivered_mail",
            "delegation-orchestrator-awaiting-children",
        ) {
            return;
        }
        let _writer = mj_controller::database::install_isolated_test_writer();
        let mut held = HeldChild::new_orchestrator("orchestrator").await;
        let sup_session = mj_controller::database::load_state()
            .unwrap()
            .sessions
            .remove("child")
            .unwrap();
        // Add a live depth-2 worker under the orchestrator.
        let mut d2_session = sup_session.clone();
        d2_session.id = "depth2-worker".into();
        d2_session.state = mj_core::state::SessionState::Running;
        let d2_record = mj_core::subagent::SubagentRecord {
            task_type: None,
            spawn_worktree: None,
            resume_with_parent: false,
            kind: mj_core::subagent::SubagentKind::Worker,
            reviewer_launch: None,
            child_session_id: "depth2-worker".into(),
            parent_session_id: "child".into(),
            task_name: "leaf-task".into(),
            profile_id: "codex".into(),
            model: None,
            effort: None,
            working_directory: std::path::PathBuf::new(),
            initial_prompt: "leaf".into(),
            request_key: "req-leaf".into(),
            created_at: "2026-11-21T00:00:00Z".into(),
            noticed_turn: None,
            reported_finish: None,
            handback_tool: true,
            orchestrator: false,
        };
        mj_controller::database::save_subagent_session(&d2_session, &d2_record).unwrap();
        held.state.owner().edit_sessions(|sessions| {
            sessions.insert(d2_session.id.clone(), d2_session.clone());
        });

        let now = mj_core::clock::epoch_millis();
        let turn = turn_at("sup-turn-1", 10, now, None);
        held.child_ended(&turn).await;

        // While depth-2 worker has_live_worker(), orchestrator yields AwaitingChildren:
        // no handback reminder, no parent notice, no park.
        let (done, sent) = held.settle(None, &turn).await;
        assert!(matches!(done, ChildCompletion::AwaitingChildren));
        assert!(sent.is_empty(), "{sent:?}");
        assert_eq!(held.told(), 0);
        assert_eq!(held.parks.parks.load(Ordering::SeqCst), 0);

        // Simulated daemon restart: re-evaluating from fresh SQLite still yields AwaitingChildren.
        let reloaded = mj_controller::database::load_state().unwrap();
        assert!(reloaded.sessions["depth2-worker"].state.has_live_worker());
        let (done_again, sent_again) = held.settle(None, &turn).await;
        assert!(matches!(done_again, ChildCompletion::AwaitingChildren));
        assert!(sent_again.is_empty(), "{sent_again:?}");

        // Park depth-2 worker, but leave an undelivered SubagentFinished mailbox row:
        // orchestrator still yields AwaitingChildren.
        d2_session.state = mj_core::state::SessionState::Parked;
        mj_controller::database::save_session(&d2_session).unwrap();
        held.state.owner().edit_sessions(|sessions| {
            sessions.get_mut("depth2-worker").unwrap().state = mj_core::state::SessionState::Parked;
        });
        let finished_event = mj_core::mailbox::MailboxEvent {
            key: "subagent-finished:depth2-worker:1".into(),
            source: "mjolnir".into(),
            wake: true,
            created_at_ms: now as u64,
            body: mj_core::mailbox::MailboxEventBody::SubagentFinished {
                report: Box::new(
                    serde_json::from_value(serde_json::json!({
                        "child_session_id": "depth2-worker",
                        "task_name": "leaf-task",
                        "state": "completed",
                        "finished": true,
                        "output": "leaf done",
                    }))
                    .unwrap(),
                ),
            },
        };
        mj_controller::database::enqueue_mailbox_event(
            &finished_event.key,
            "child",
            &serde_json::to_string(&finished_event).unwrap(),
            true,
            false,
        )
        .unwrap();
        let (done_mail, sent_mail) = held.settle(None, &turn).await;
        assert!(matches!(done_mail, ChildCompletion::AwaitingChildren));
        assert!(sent_mail.is_empty(), "{sent_mail:?}");
    }
}
