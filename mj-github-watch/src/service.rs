use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::future::Future;
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use anyhow::{Context, Result, bail, ensure};
use chrono::{DateTime, SecondsFormat, Utc};
use futures::stream::{self, StreamExt};
use mj_core::config::GithubWatchConfig;
use mj_core::github_item::GithubItemKind;
use mj_core::github_rate_limit::github_rate_limit_retry_at;
use mj_core::mailbox::{MAILBOX_COMMENT_BODY_LIMIT, MailboxEventBody, MailboxPullRequestChange};
use mj_core::repository::RepositoryIdentity;
use mj_core::state::{SessionRecord, SessionState, State};
use mj_core::subagent::SubagentKind;
use mj_store::database;
use mj_transcript::github_actions::{GithubActionKind, extract_github_tool_actions};
use serde_json::Value;
use sha2::{Digest, Sha256};
use tokio_util::sync::CancellationToken;

use crate::query::{GithubItemState, GithubQuery, parse_github_query};

const ITEMS_PER_PAGE: usize = 100;
const MERGE_CLOSE_TOLERANCE_MS: i64 = 5_000;
const REPOSITORY_CONCURRENCY: usize = 4;
const API_TIMEOUT: Duration = Duration::from_secs(20);
const CONFIG_RECHECK_INTERVAL: Duration = Duration::from_secs(5);
const MIN_INTERVAL: Duration = Duration::from_secs(10);
const MAX_INTERVAL: Duration = Duration::from_secs(60 * 60);

#[derive(Clone)]
struct PollControl(Arc<dyn Fn() -> bool + Send + Sync>);

impl PollControl {
    fn new(enabled: impl Fn() -> bool + Send + Sync + 'static) -> Self {
        Self(Arc::new(enabled))
    }

    #[cfg(test)]
    fn always_enabled() -> Self {
        Self::new(|| true)
    }

    fn check_enabled(&self) -> Result<()> {
        if (self.0)() {
            Ok(())
        } else {
            Err(anyhow::Error::new(GithubEventsDisabled))
        }
    }
}

#[derive(Debug)]
struct GithubEventsDisabled;

impl std::fmt::Display for GithubEventsDisabled {
    fn fmt(&self, formatter: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        formatter.write_str("GitHub events disabled during poll")
    }
}

impl std::error::Error for GithubEventsDisabled {}

fn is_github_events_disabled(error: &anyhow::Error) -> bool {
    error.downcast_ref::<GithubEventsDisabled>().is_some()
}

/// The daemon capabilities used by the GitHub watch service.
pub trait GithubWatchHost: Send + Sync + 'static {
    fn github_watch_snapshot(&self) -> GithubWatchSnapshot;

    /// Check the live setting so disabling delivery stops an in-flight poll.
    fn github_events_enabled(&self) -> bool;

    fn github_token_for_session(
        &self,
        session_id: &str,
    ) -> impl Future<Output = Result<Option<String>>> + Send;

    fn github_token_for_repository(
        &self,
        owner: &str,
        repo: &str,
        session_id: &str,
    ) -> impl Future<Output = Result<Option<String>>> + Send;
}

/// A single runtime projection of watch settings and session state.
pub struct GithubWatchSnapshot {
    pub enabled: bool,
    pub config: GithubWatchConfig,
    pub state: State,
}

/// The issue or pull request registered for a session.
#[derive(Debug, serde::Serialize)]
pub struct GithubSubscribeResult {
    pub owner: String,
    pub repo: String,
    pub number: i64,
    pub kind: String,
    pub title: String,
    pub url: String,
    pub subscribed_at: String,
}

/// A query subscription as registered for a session.
#[derive(Debug, serde::Serialize)]
pub struct GithubQuerySubscribeResult {
    /// `ghq-<id>`; pass it to `gh_unsubscribe`.
    pub subscription_id: String,
    pub repository: String,
    /// The canonical query text, which is what the subscription stores.
    pub query: String,
    pub interpretation: String,
    /// `active`, or `pending` while the repository's history is read.
    pub status: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub note: Option<String>,
}

pub async fn subscribe_session(
    host: &Arc<impl GithubWatchHost>,
    session_id: &str,
    target: &str,
) -> Result<GithubSubscribeResult> {
    subscribe_session_at(host, session_id, target, None).await
}

pub async fn subscribe_session_at(
    host: &Arc<impl GithubWatchHost>,
    session_id: &str,
    target: &str,
    requested_at_ms: Option<i64>,
) -> Result<GithubSubscribeResult> {
    let snapshot = host.github_watch_snapshot();
    let session = checked_subscription_owner(&snapshot, session_id)?;
    let target = target.trim();
    let normalized = if !target.is_empty() && target.bytes().all(|b| b.is_ascii_digit()) {
        format!("#{target}")
    } else {
        target.to_owned()
    };
    let refs = mj_core::github_reference::github_references(&normalized);
    let valid_ref = refs.len() == 1 && refs[0].start == 0 && refs[0].number > 0 && {
        let suffix = &normalized[refs[0].text.len()..];
        suffix.is_empty()
            || (refs[0].text.to_ascii_lowercase().starts_with("https://")
                && matches!(suffix.as_bytes()[0], b'/' | b'?' | b'#')
                && !suffix.chars().any(char::is_whitespace))
    };
    ensure!(
        valid_ref,
        "expected one GitHub issue or pull request reference"
    );
    let reference = &refs[0];
    let number = i64::try_from(reference.number).context("GitHub item number is too large")?;
    let (owner, repo) = match (&reference.owner, &reference.repo) {
        (Some(owner), Some(repo)) => (owner.to_ascii_lowercase(), repo.to_ascii_lowercase()),
        _ => {
            let repos = session_github_repositories(session);
            ensure!(
                repos.len() == 1,
                "specify owner/repo#number or a full GitHub URL when the session does not have exactly one GitHub repository"
            );
            repos.into_iter().next().unwrap()
        }
    };
    let id = session_id.to_owned();
    let clear = blocking_db(move || database::load_session_clear_state(&id))
        .await?
        .context("session not found")?;
    // Capture before hydration (preferring the durable request timestamp so
    // daemon handoff replay keeps the original cutoff) so comments or state
    // changes arriving while hydration is in flight remain eligible.
    let requested_at = requested_at_ms
        .filter(|&ms| ms > 0)
        .and_then(|ms| DateTime::from_timestamp_millis(ms.div_euclid(1000) * 1000))
        .unwrap_or_else(Utc::now)
        .to_rfc3339_opts(SecondsFormat::Secs, true);
    let control_host = host.clone();
    let control = PollControl::new(move || control_host.github_events_enabled());
    let token = if session.no_github_credentials {
        None
    } else {
        host.github_token_for_session(&session.id).await?
    };
    let api =
        GithubApi::new_with_control(&snapshot.config.api_base, token.clone(), control.clone())?;
    let mut item = hydrate_item(&api, &owner, &repo, number).await;
    if token.is_some() && item.as_ref().is_err_and(is_access_denied) {
        let public_api = GithubApi::new_with_control(&snapshot.config.api_base, None, control)?;
        item = hydrate_item(&public_api, &owner, &repo, number).await;
    }
    let item = match item {
        Ok(item) => item,
        Err(error) if is_access_denied(&error) => bail!(
            "GitHub issue or pull request {owner}/{repo}#{number} was not found or is not accessible with this session's GitHub credentials"
        ),
        Err(error) => return Err(error),
    };
    let subscribed_at = if timestamp_millis(&requested_at) < timestamp_millis(&item.created_at) {
        item.created_at.clone()
    } else {
        requested_at
    };
    let result = GithubSubscribeResult {
        owner: owner.clone(),
        repo: repo.clone(),
        number,
        kind: item.kind.clone(),
        title: item.title.clone(),
        url: item.url.clone(),
        subscribed_at: subscribed_at.clone(),
    };
    let reg = registration(
        &owner,
        &repo,
        session,
        clear.clear_ordinal,
        item,
        database::GithubSubscriptionRole::Participant,
        subscribed_at,
        None,
    );
    ensure!(
        blocking_db(move || database::commit_github_watch_registration(reg)).await?,
        "session was cleared or closed before the subscription could be saved"
    );
    Ok(result)
}

/// The session a subscription may be registered for.
fn checked_subscription_owner<'a>(
    snapshot: &'a GithubWatchSnapshot,
    session_id: &str,
) -> Result<&'a SessionRecord> {
    ensure!(
        snapshot.enabled,
        "GitHub Watch is disabled in Mjolnir configuration."
    );
    let session = snapshot
        .state
        .sessions
        .get(session_id)
        .context("session not found")?;
    ensure!(
        session.state != SessionState::DestroyedWithDataLoss,
        "session was destroyed"
    );
    ensure!(
        !session.no_github_events,
        "session has --no-github-events enabled"
    );
    ensure!(
        is_subscription_owner(&snapshot.state, session),
        "subagents cannot own GitHub subscriptions"
    );
    Ok(session)
}

/// Subscribe a session to a GitHub search query. `query` is search text or a
/// github.com search URL; `follow` also follows each matching item's comments.
pub async fn subscribe_session_query_at(
    host: &Arc<impl GithubWatchHost>,
    session_id: &str,
    query: &str,
    follow: bool,
    requested_at_ms: Option<i64>,
) -> Result<GithubQuerySubscribeResult> {
    let snapshot = host.github_watch_snapshot();
    let session = checked_subscription_owner(&snapshot, session_id)?;
    let repos = session_github_repositories(session);
    let default_repo = (repos.len() == 1)
        .then(|| repos.iter().next())
        .flatten()
        .map(|(owner, repo)| (owner.as_str(), repo.as_str()));
    let query = parse_github_query(query, default_repo)?;
    let (owner, repo) = (query.owner().to_owned(), query.repo().to_owned());
    let id = session_id.to_owned();
    let clear = blocking_db(move || database::load_session_clear_state(&id))
        .await?
        .context("session not found")?;
    // Taken before the repository check, as for items, so a replayed request
    // keeps its cutoff.
    let created_at = requested_at_ms
        .filter(|&ms| ms > 0)
        .and_then(|ms| DateTime::from_timestamp_millis(ms.div_euclid(1000) * 1000))
        .unwrap_or_else(Utc::now)
        .to_rfc3339_opts(SecondsFormat::Secs, true);
    let control_host = host.clone();
    let control = PollControl::new(move || control_host.github_events_enabled());
    let token = if session.no_github_credentials {
        None
    } else {
        host.github_token_for_session(&session.id).await?
    };
    let api = GithubApi::new_with_control(&snapshot.config.api_base, token, control)?
        .with_public_fallback(&snapshot.config.api_base)?;
    // The feed the watcher will read, not the repository's metadata: a
    // credential can see a repository without being allowed to read its issues.
    let probe = api
        .get_json_or_public(
            &format!("repos/{owner}/{repo}/issues"),
            &[("state", "all".into()), ("per_page", "1".into())],
        )
        .await;
    match probe {
        Ok(_) => {}
        Err(error) if is_access_denied(&error) => bail!(
            "GitHub repository {owner}/{repo} was not found or is not accessible with this session's GitHub credentials"
        ),
        Err(error) => return Err(error),
    }
    let normalized = query.normalized();
    let subscribed = {
        let new = database::NewGithubQuerySubscription {
            session_id: session_id.to_owned(),
            owner: owner.clone(),
            repo: repo.clone(),
            follow,
            clear_ordinal: clear.clear_ordinal,
            created_at,
            query: normalized.clone(),
        };
        blocking_db(move || {
            database::insert_github_query_subscription(new, QueryMatcher::default())
        })
        .await?
    }
    .context("session was cleared or closed before the subscription could be saved")?;
    Ok(GithubQuerySubscribeResult {
        subscription_id: format!("ghq-{}", subscribed.id),
        repository: format!("{owner}/{repo}"),
        query: normalized,
        interpretation: query.interpretation(),
        status: if subscribed.active { "active" } else { "pending" },
        note: (!subscribed.active).then(|| {
            format!(
                "reading the existing issues and pull requests in {owner}/{repo}; notifications start when that finishes"
            )
        }),
    })
}

/// One session's query subscription, with the repository it watches.
#[derive(Debug, serde::Serialize)]
pub struct GithubQuerySubscriptionView {
    pub subscription_id: String,
    pub repository: String,
    pub query: String,
    pub interpretation: Option<String>,
    pub follow: bool,
    pub status: &'static str,
}

/// The session's query subscriptions, oldest first.
pub async fn list_session_queries(session_id: &str) -> Result<Vec<GithubQuerySubscriptionView>> {
    let id = session_id.to_owned();
    let subscriptions = blocking_db(move || database::list_github_query_subscriptions(&id)).await?;
    Ok(subscriptions
        .into_iter()
        .map(|(subscription, history_read)| GithubQuerySubscriptionView {
            subscription_id: format!("ghq-{}", subscription.id),
            repository: format!("{}/{}", subscription.owner, subscription.repo),
            interpretation: parse_github_query(&subscription.query, None)
                .ok()
                .map(|query| query.interpretation()),
            query: subscription.query,
            follow: subscription.follow,
            status: if history_read { "active" } else { "pending" },
        })
        .collect())
}

/// Cancel one of the session's query subscriptions. `subscription_id` is the
/// `ghq-<id>` that subscribing returned.
pub async fn unsubscribe_session_query(session_id: &str, subscription_id: &str) -> Result<()> {
    let id = subscription_id
        .trim()
        .strip_prefix("ghq-")
        .and_then(|id| id.parse::<i64>().ok())
        .context("expected a subscription id such as ghq-1; gh_subscriptions lists them")?;
    let session = session_id.to_owned();
    ensure!(
        blocking_db(move || database::delete_github_query_subscription(session, id)).await?,
        "this session has no GitHub query subscription {}",
        subscription_id.trim()
    );
    Ok(())
}

fn is_subscription_owner(state: &State, session: &SessionRecord) -> bool {
    session.state != SessionState::DestroyedWithDataLoss
        && !session.no_github_events
        && (!state.is_subagent_session(&session.id) || is_orchestrator_subagent(state, &session.id))
}

/// Cancellable periodic poller. Poll progress lives only in the database; a
/// replacement daemon can resume from the same repo cursors and event keys.
///
/// The one-time history reads of query subscriptions run in their own loop, so
/// a long backfill, rate-limit waits included, never delays the notifications
/// the poll loop delivers.
pub async fn run(host: Arc<impl GithubWatchHost>, stop: CancellationToken) -> Result<()> {
    let (polled, read) = tokio::join!(
        poll_loop(host.clone(), stop.clone()),
        history_loop(host, stop)
    );
    polled.and(read)
}

async fn poll_loop(host: Arc<impl GithubWatchHost>, stop: CancellationToken) -> Result<()> {
    let mut failures = HashMap::new();
    loop {
        let snapshot = host.github_watch_snapshot();
        let delay = if snapshot.enabled {
            Duration::from_secs(snapshot.config.interval_seconds).clamp(MIN_INTERVAL, MAX_INTERVAL)
        } else {
            failures.clear();
            CONFIG_RECHECK_INTERVAL
        };
        tokio::select! { _ = stop.cancelled() => return Ok(()), _ = tokio::time::sleep(delay) => {} }
        let snapshot = host.github_watch_snapshot();
        if !snapshot.enabled {
            failures.clear();
            continue;
        }
        let result = tokio::select! {
            _ = stop.cancelled() => return Ok(()),
            result = poll_cycle_with_backoff(host.clone(), snapshot, &stop, &mut failures) => result,
        };
        if let Err(error) = result
            && !is_github_events_disabled(&error)
        {
            tracing::warn!(error=%format!("{error:#}"), "GitHub poll failed; retrying");
        }
    }
}

async fn history_loop(host: Arc<impl GithubWatchHost>, stop: CancellationToken) -> Result<()> {
    let mut failures = HashMap::new();
    loop {
        let snapshot = host.github_watch_snapshot();
        let delay = if snapshot.enabled {
            Duration::from_secs(snapshot.config.interval_seconds).clamp(MIN_INTERVAL, MAX_INTERVAL)
        } else {
            failures.clear();
            CONFIG_RECHECK_INTERVAL
        };
        tokio::select! { _ = stop.cancelled() => return Ok(()), _ = tokio::time::sleep(delay) => {} }
        let snapshot = host.github_watch_snapshot();
        if !snapshot.enabled {
            failures.clear();
            continue;
        }
        let result = tokio::select! {
            _ = stop.cancelled() => return Ok(()),
            result = history_pass(host.clone(), snapshot, &stop, &mut failures) => result,
        };
        if let Err(error) = result
            && !is_github_events_disabled(&error)
        {
            tracing::warn!(error=%format!("{error:#}"), "GitHub history pass failed; retrying");
        }
    }
}

/// Read the history of every repository whose query subscription waits for it
/// and that a live session subscribed, resuming from the stored progress.
async fn history_pass(
    host: Arc<impl GithubWatchHost>,
    snapshot: GithubWatchSnapshot,
    stop: &CancellationToken,
    failures: &mut HashMap<(String, String), FeedFailure>,
) -> Result<()> {
    let GithubWatchSnapshot { config, state, .. } = snapshot;
    let mut sessions = BTreeMap::<(String, String), String>::new();
    for (owner, repo, session_id) in blocking_db(database::load_github_history_pending).await? {
        if state
            .sessions
            .get(&session_id)
            .is_some_and(|session| is_live_github_session(&state, session))
        {
            sessions.entry((owner, repo)).or_insert(session_id);
        }
    }
    failures.retain(|key, failure| sessions.contains_key(key) && failure.config == config);
    let control_host = host.clone();
    let control = PollControl::new(move || control_host.github_events_enabled());
    let eligible = sessions
        .into_iter()
        .filter(|(key, _)| {
            failures
                .get(key)
                .is_none_or(|failure| failure.deadline <= Instant::now())
        })
        .collect::<Vec<_>>();
    let results = stream::iter(eligible)
        .map(|((owner, repo), session)| {
            let host = host.clone();
            let control = control.clone();
            let config = config.clone();
            let stop = stop.clone();
            let previous = failures.get(&(owner.clone(), repo.clone())).cloned();
            async move {
                let result: Result<()> = async {
                    let token = host
                        .github_token_for_repository(&owner, &repo, &session)
                        .await?;
                    let api = GithubApi::new_with_control(&config.api_base, token, control)?
                        .with_public_fallback(&config.api_base)?;
                    read_repository_history(&owner, &repo, &api, &stop).await
                }
                .await;
                ((owner, repo), previous, result)
            }
        })
        .buffer_unordered(REPOSITORY_CONCURRENCY)
        .collect::<Vec<_>>()
        .await;
    for (key, previous, result) in results {
        match result {
            Ok(()) => {
                failures.remove(&key);
            }
            Err(e) if is_github_events_disabled(&e) => return Err(e),
            Err(e) => {
                let retry = back_off_feed(failures, &key, previous, &config);
                tracing::warn!(owner=%key.0, repo=%key.1, error=%format!("{e:#}"), retry_seconds=retry.as_secs(), "GitHub history read failed");
            }
        }
    }
    Ok(())
}

/// Record a failed read of `key` and return how long to leave it alone.
fn back_off_feed(
    failures: &mut HashMap<(String, String), FeedFailure>,
    key: &(String, String),
    previous: Option<FeedFailure>,
    config: &GithubWatchConfig,
) -> Duration {
    let count = previous.map_or(0, |f| f.count).saturating_add(1);
    // A quarter-hour ceiling limits post-recovery staleness while cutting
    // failing requests about 15x relative to the default polling interval.
    let delay = Duration::from_secs(config.interval_seconds)
        .clamp(MIN_INTERVAL, MAX_INTERVAL)
        .saturating_mul(count)
        .min(Duration::from_secs(15 * 60));
    failures.insert(
        key.clone(),
        FeedFailure {
            count,
            deadline: Instant::now() + delay,
            config: config.clone(),
        },
    );
    delay
}

#[cfg(test)]
async fn poll_cycle(
    host: Arc<impl GithubWatchHost>,
    snapshot: GithubWatchSnapshot,
    stop: &CancellationToken,
) -> Result<()> {
    poll_cycle_with_backoff(host, snapshot, stop, &mut HashMap::new()).await
}

#[derive(Clone)]
struct FeedFailure {
    count: u32,
    deadline: Instant,
    config: GithubWatchConfig,
}

async fn poll_cycle_with_backoff(
    host: Arc<impl GithubWatchHost>,
    snapshot: GithubWatchSnapshot,
    stop: &CancellationToken,
    failures: &mut HashMap<(String, String), FeedFailure>,
) -> Result<()> {
    let GithubWatchSnapshot { config, state, .. } = snapshot;
    let mut repos = sessions_by_github_repo(&state);
    // A repository a live session subscribed a query to is read even when no
    // project of a live session covers it.
    for (owner, repo, session_id) in blocking_db(database::load_github_query_subscribers).await? {
        if let Some(session) = state
            .sessions
            .get(&session_id)
            .filter(|session| is_live_github_session(&state, session))
        {
            let sessions = repos.entry((owner, repo)).or_default();
            if !sessions.iter().any(|existing| existing.id == session.id) {
                sessions.push(session.clone());
            }
        }
    }
    let mut active_workers_by_owner: BTreeMap<String, Vec<String>> = BTreeMap::new();
    for actor in state.sessions.values() {
        if actor.state.has_live_worker()
            && let Some(owner) = resolve_subscription_owner(&state, &actor.id)
            && owner.id != actor.id
        {
            active_workers_by_owner
                .entry(owner.id)
                .or_default()
                .push(actor.id.clone());
        }
    }
    let active_workers_by_owner = Arc::new(active_workers_by_owner);
    let live_subscribers: BTreeSet<String> = state
        .sessions
        .values()
        .filter(|session| is_live_github_session(&state, session))
        .map(|session| session.id.clone())
        .chain(active_workers_by_owner.keys().cloned())
        .collect();
    let control_host = host.clone();
    let control = PollControl::new(move || control_host.github_events_enabled());
    // Each stage completes before the next so a tool can see the feed acquired above.
    failures.retain(|key, failure| repos.contains_key(key) && failure.config == config);
    let eligible = repos
        .clone()
        .into_iter()
        .filter(|(key, _)| {
            failures
                .get(key)
                .is_none_or(|failure| failure.deadline <= Instant::now())
        })
        .collect::<Vec<_>>();
    let results = stream::iter(eligible)
        .map(|((owner, repo), sessions)| {
            let host = host.clone();
            let control = control.clone();
            let config = config.clone();
            let stop = stop.clone();
            let previous = failures.get(&(owner.clone(), repo.clone())).cloned();
            async move {
                let result: Result<()> = async {
                    let token = host
                        .github_token_for_repository(&owner, &repo, &sessions[0].id)
                        .await?;
                    let api = GithubApi::new_with_control(&config.api_base, token, control)?
                        .with_public_fallback(&config.api_base)?;
                    let o = owner.clone();
                    let r = repo.clone();
                    let cursor = blocking_db(move || database::github_repo_cursor(&o, &r)).await?;
                    record_repository(&owner, &repo, &cursor, &api, &stop).await?;
                    if let Err(e) =
                        reconcile_repository(&owner, &repo, &api, &stop, Utc::now()).await
                    {
                        if is_github_events_disabled(&e) {
                            return Err(e);
                        }
                        tracing::warn!(error=%format!("{e:#}"), "GitHub reconciliation failed");
                    }
                    Ok(())
                }
                .await;
                ((owner, repo), previous, result)
            }
        })
        .buffer_unordered(REPOSITORY_CONCURRENCY)
        .collect::<Vec<_>>()
        .await;
    for (key, previous, result) in results {
        match result {
            Ok(()) => {
                failures.remove(&key);
            }
            Err(e) if is_github_events_disabled(&e) => return Err(e),
            Err(e) => {
                let delay = back_off_feed(failures, &key, previous, &config);
                tracing::warn!(owner=%key.0, repo=%key.1, error=%format!("{e:#}"), retry_seconds=delay.as_secs(), "GitHub feed failed");
            }
        }
    }
    for actor in state.sessions.values() {
        if stop.is_cancelled() {
            return Ok(());
        }
        if actor.state == SessionState::DestroyedWithDataLoss {
            continue;
        }
        let Some(owner) = resolve_subscription_owner(&state, &actor.id) else {
            continue;
        };
        if let Err(e) = scan_actor(&host, &config, control.clone(), actor, &owner).await {
            if is_github_events_disabled(&e) {
                return Err(e);
            }
            tracing::warn!(session=%actor.id,error=%format!("{e:#}"),"GitHub tool scan failed");
        }
    }
    let watched = blocking_db(database::load_github_watched_repositories).await?;
    let results = stream::iter(watched)
        .map(|(owner, repo)| {
            let host = host.clone();
            let control = control.clone();
            let config = config.clone();
            let repos = repos.clone();
            let stop = stop.clone();
            let active_workers_by_owner = active_workers_by_owner.clone();
            let live_subscribers = live_subscribers.clone();
            async move {
                let key = (owner.clone(), repo.clone());
                let session = if let Some(sessions) = repos.get(&key) {
                    sessions[0].id.clone()
                } else {
                    let o = owner.clone();
                    let r = repo.clone();
                    let subscribers =
                        blocking_db(move || database::load_github_watch_repo_sessions(&o, &r))
                            .await?;
                    // Stopped sessions keep their watches, but polling a
                    // repository with no live subscriber feeds events to
                    // nobody and burns the shared API quota. They catch up
                    // from their cursors when they are live again.
                    let Some(session) = subscribers
                        .into_iter()
                        .find(|session| live_subscribers.contains(session))
                    else {
                        return Ok(());
                    };
                    session
                };
                let token = host
                    .github_token_for_repository(&owner, &repo, &session)
                    .await?;
                let mut authenticated = token.is_some();
                let mut api = GithubApi::new_with_control(
                    &config.api_base,
                    token,
                    control.clone(),
                )?;
                if !repos.contains_key(&key) {
                    // A live session can watch an item in a repository that is
                    // not its project: hydrate those items so their timeline
                    // polls are re-armed after a read.
                    let o = owner.clone();
                    let r = repo.clone();
                    for watch in blocking_db(move || database::load_github_watches(&o, &r)).await? {
                        let mut hydrated = hydrate_item(&api, &owner, &repo, watch.number).await;
                        if authenticated && hydrated.as_ref().is_err_and(is_access_denied) {
                            let public_api = GithubApi::new_with_control(
                                &config.api_base,
                                None,
                                control.clone(),
                            )?;
                            let retry =
                                hydrate_item(&public_api, &owner, &repo, watch.number).await;
                            if retry.is_ok() {
                                api = public_api;
                                authenticated = false;
                            }
                            hydrated = retry;
                        }
                        if let Err(e) = hydrated {
                            if is_github_events_disabled(&e) {
                                return Err(e);
                            }
                            if !is_gone(&e) {
                                tracing::warn!(error=%format!("{e:#}"), number=watch.number, "GitHub watch refresh failed");
                            }
                        }
                    }
                }
                let public_api = authenticated
                    .then(|| GithubApi::new_with_control(&config.api_base, None, control))
                    .transpose()?;
                poll_repository_timelines_with_fallback(
                    &owner,
                    &repo,
                    &api,
                    public_api.as_ref(),
                    &stop,
                    active_workers_by_owner,
                )
                .await
            }
        })
        .buffer_unordered(REPOSITORY_CONCURRENCY)
        .collect::<Vec<Result<()>>>()
        .await;
    for result in results {
        if let Err(e) = result {
            if is_github_events_disabled(&e) {
                return Err(e);
            }
            tracing::warn!(error=%format!("{e:#}"),"GitHub timeline poll failed");
        }
    }
    Ok(())
}

fn is_orchestrator_subagent(state: &State, id: &str) -> bool {
    state
        .subagents
        .get(id)
        .is_some_and(|s| s.kind == SubagentKind::Worker && s.orchestrator)
}

fn resolve_subscription_owner(state: &State, actor: &str) -> Option<SessionRecord> {
    let mut id = actor;
    let mut visited = BTreeSet::new();
    loop {
        if !visited.insert(id.to_owned()) {
            return None;
        }
        if let Some(sub) = state.subagents.get(id) {
            if sub.kind != SubagentKind::Worker {
                return None;
            }
            if !sub.orchestrator {
                id = &sub.parent_session_id;
                continue;
            }
        } else if state.is_subagent_session(id) {
            return None;
        }
        return state
            .sessions
            .get(id)
            .filter(|s| is_subscription_owner(state, s))
            .cloned();
    }
}

fn is_access_denied(error: &anyhow::Error) -> bool {
    error
        .downcast_ref::<GithubHttpStatus>()
        .is_some_and(|s| matches!(s.status.as_u16(), 403 | 404 | 410))
}

fn is_gone(error: &anyhow::Error) -> bool {
    error
        .downcast_ref::<GithubHttpStatus>()
        .is_some_and(|s| matches!(s.status.as_u16(), 404 | 410))
}

async fn hydrate_item(
    api: &GithubApi,
    owner: &str,
    repo: &str,
    number: i64,
) -> Result<database::GithubSeenItem> {
    let value = api
        .get_json(&format!("repos/{owner}/{repo}/issues/{number}"), &[])
        .await?;
    let item = parse_github_item(&value).context("invalid GitHub item")?;
    let o = owner.to_owned();
    let r = repo.to_owned();
    let copy = item.clone();
    api.control.check_enabled()?;
    blocking_db(move || database::observe_github_seen_item(o, r, copy, QueryMatcher::default()))
        .await?;
    Ok(item)
}

async fn scan_actor(
    host: &Arc<impl GithubWatchHost>,
    config: &GithubWatchConfig,
    control: PollControl,
    actor: &SessionRecord,
    owner: &SessionRecord,
) -> Result<()> {
    let id = owner.id.clone();
    let Some(clear) = blocking_db(move || database::load_session_clear_state(&id)).await? else {
        return Ok(());
    };
    let id = actor.id.clone();
    let Some(batch) = blocking_db(move || database::load_github_session_tool_batch(&id)).await?
    else {
        return Ok(());
    };
    let actor_repos = session_github_repositories(actor);
    let owner_repos = session_github_repositories(owner);
    let default = if actor_repos.len() == 1 {
        actor_repos.iter().next()
    } else if owner_repos.len() == 1 {
        owner_repos.iter().next()
    } else {
        None
    };
    let mut apis: HashMap<(String, String), GithubApi> = HashMap::new();
    let mut deferred: Option<i64> = None;
    for tool in &batch.tools {
        if actor.id != owner.id
            && clear
                .clear_boundary_ms
                .is_some_and(|b| tool.created_at_ms < b)
        {
            continue;
        }
        let extracted = extract_github_tool_actions(
            &tool.call,
            &tool.terminal_outputs,
            default.map(|(o, r)| (o.as_str(), r.as_str())),
        );
        for action in extracted.actions {
            let o = action.owner.clone();
            let r = action.repo.clone();
            let n = action.number as i64;
            let seen = blocking_db(move || database::load_github_seen_item(&o, &r, n)).await?;
            let item = if let Some(item) = seen {
                item
            } else {
                let key = (action.owner.clone(), action.repo.clone());
                if !apis.contains_key(&key) {
                    apis.insert(
                        key.clone(),
                        make_repo_api(
                            host,
                            config,
                            control.clone(),
                            &action.owner,
                            &action.repo,
                            owner,
                        )
                        .await?,
                    );
                }
                let client = &apis[&key];
                match hydrate_item(client, &action.owner, &action.repo, n).await {
                    Ok(item) => item,
                    Err(e) if is_gone(&e) => {
                        tracing::warn!(error=%e, owner=%action.owner, repo=%action.repo, number=n, "GitHub item missing or inaccessible; check credential scope");
                        continue;
                    }
                    Err(e) if is_github_events_disabled(&e) => return Err(e),
                    Err(e) => {
                        tracing::warn!(error=%format!("{e:#}"),"GitHub item hydration deferred");
                        deferred =
                            Some(deferred.map_or(tool.update_ordinal - 1, |d| {
                                d.min(tool.update_ordinal - 1)
                            }));
                        break;
                    }
                }
            };
            let role = match action.kind {
                GithubActionKind::Create => database::GithubSubscriptionRole::Creator,
                GithubActionKind::Comment => database::GithubSubscriptionRole::Participant,
            };
            let subscribed_at = if role == database::GithubSubscriptionRole::Creator {
                item.created_at.clone()
            } else {
                DateTime::from_timestamp_millis(
                    tool.created_at_ms
                        .min(tool.last_changed_at_ms)
                        .div_euclid(1000)
                        * 1000,
                )
                .filter(|t| {
                    timestamp_millis(&item.created_at)
                        .is_none_or(|created| t.timestamp_millis() >= created)
                })
                .map(|t| t.to_rfc3339_opts(SecondsFormat::Secs, true))
                .unwrap_or_else(|| item.created_at.clone())
            };
            let reg = registration(
                &action.owner,
                &action.repo,
                owner,
                clear.clear_ordinal,
                item,
                role,
                subscribed_at,
                Some(database::GithubSelfAction {
                    tool_stable_id: tool.stable_id.clone(),
                    github_event_kind: action.github_event_kind,
                    github_event_id: action.github_event_id,
                    started_at_ms: tool.created_at_ms,
                    completed_at_ms: tool.last_changed_at_ms,
                }),
            );
            control.check_enabled()?;
            blocking_db(move || database::commit_github_watch_registration(reg)).await?;
        }
        for candidate in extracted.opaque_candidates {
            let o = candidate.owner.clone();
            let r = candidate.repo.clone();
            let n = candidate.number as i64;
            let seen = blocking_db(move || database::load_github_seen_item(&o, &r, n)).await?;
            let key = (candidate.owner.clone(), candidate.repo.clone());
            if !apis.contains_key(&key) {
                apis.insert(
                    key.clone(),
                    make_repo_api(
                        host,
                        config,
                        control.clone(),
                        &candidate.owner,
                        &candidate.repo,
                        owner,
                    )
                    .await?,
                );
            }
            let api = &apis[&key];
            let item = if let Some(item) = seen {
                item
            } else {
                match hydrate_item(api, &candidate.owner, &candidate.repo, n).await {
                    Ok(item) => item,
                    Err(e) if is_gone(&e) => {
                        tracing::debug!(error=%e, "opaque GitHub item missing");
                        continue;
                    }
                    Err(e) if is_github_events_disabled(&e) => return Err(e),
                    Err(e) => {
                        tracing::warn!(error=%format!("{e:#}"), "opaque GitHub item hydration deferred");
                        deferred =
                            Some(deferred.map_or(tool.update_ordinal - 1, |d| {
                                d.min(tool.update_ordinal - 1)
                            }));
                        continue;
                    }
                }
            };
            if !timestamp_millis(&item.created_at).is_some_and(|t| {
                t >= tool.created_at_ms.saturating_sub(1000)
                    && t <= tool.last_changed_at_ms.saturating_add(1000)
            }) {
                continue;
            }
            let login = api.credential_login().await?;
            if login
                .as_ref()
                .is_some_and(|l| !l.eq_ignore_ascii_case(&item.author))
            {
                continue;
            }
            let o = candidate.owner.clone();
            let r = candidate.repo.clone();
            if blocking_db(move || database::has_github_creator_subscription(&o, &r, n)).await? {
                continue;
            }
            let at = item.created_at.clone();
            let reg = registration(
                &candidate.owner,
                &candidate.repo,
                owner,
                clear.clear_ordinal,
                item,
                database::GithubSubscriptionRole::Creator,
                at,
                None,
            );
            control.check_enabled()?;
            blocking_db(move || database::commit_github_watch_registration(reg)).await?;
        }
    }
    let final_cursor = deferred.map_or(batch.next_cursor_ordinal, |d| {
        d.min(batch.next_cursor_ordinal)
    });
    let id = actor.id.clone();
    blocking_db(move || database::advance_github_tool_cursor(id, final_cursor, batch.clear_ordinal))
        .await
}

async fn make_repo_api(
    host: &Arc<impl GithubWatchHost>,
    config: &GithubWatchConfig,
    control: PollControl,
    owner: &str,
    repo: &str,
    session: &SessionRecord,
) -> Result<GithubApi> {
    let token = host
        .github_token_for_repository(owner, repo, &session.id)
        .await?;
    GithubApi::new_with_control(&config.api_base, token, control)
}

#[allow(clippy::too_many_arguments)]
fn registration(
    owner: &str,
    repo: &str,
    session: &SessionRecord,
    clear_ordinal: u64,
    item: database::GithubSeenItem,
    role: database::GithubSubscriptionRole,
    subscribed_at: String,
    self_action: Option<database::GithubSelfAction>,
) -> database::GithubWatchRegistration {
    database::GithubWatchRegistration {
        owner: owner.to_owned(),
        repo: repo.to_owned(),
        number: item.number,
        session_id: session.id.clone(),
        clear_ordinal,
        role,
        subscribed_at,
        kind: item.kind,
        title: item.title,
        url: item.url,
        created_at: item.created_at,
        self_action,
    }
}

fn is_live_github_session(state: &State, session: &SessionRecord) -> bool {
    // A session started with `--no-github-events` is never a delivery target.
    session.state.has_live_worker() && is_subscription_owner(state, session)
}

fn sessions_by_github_repo(state: &State) -> BTreeMap<(String, String), Vec<SessionRecord>> {
    let mut sessions_by_repo = BTreeMap::<(String, String), Vec<SessionRecord>>::new();
    for session in state.sessions.values() {
        if !is_live_github_session(state, session) {
            continue;
        }
        for repository in session_github_repositories(session) {
            sessions_by_repo
                .entry(repository)
                .or_default()
                .push(session.clone());
        }
    }
    sessions_by_repo
}

/// The GitHub repositories a session's project is checked out from.
fn session_github_repositories(session: &SessionRecord) -> BTreeSet<(String, String)> {
    let mut repositories = BTreeSet::new();
    for identity in session
        .project
        .iter()
        .flat_map(|project| project.identities.values())
    {
        if let RepositoryIdentity::Github(owner, repo) = identity {
            repositories.insert((owner.to_ascii_lowercase(), repo.to_ascii_lowercase()));
        }
    }
    repositories
}

async fn record_repository(
    owner: &str,
    repo: &str,
    cursor: &database::GithubRepoCursor,
    api: &GithubApi,
    stop: &CancellationToken,
) -> Result<()> {
    acquire_repository(owner, repo, &cursor.updated_at, FeedRange::Main, api, stop).await
}

/// The one-time read of a repository's whole history, which a query
/// subscription needs so that every item's earlier state is known. It resumes
/// from the page committed last, and its last page activates the repository's
/// pending subscriptions.
async fn read_repository_history(
    owner: &str,
    repo: &str,
    api: &GithubApi,
    stop: &CancellationToken,
) -> Result<()> {
    if stop.is_cancelled() {
        return Ok(());
    }
    api.control.check_enabled()?;
    let cursor = blocking_db({
        let owner = owner.to_owned();
        let repo = repo.to_owned();
        move || database::github_repo_cursor(&owner, &repo)
    })
    .await?;
    let Some((from, until)) = cursor.history_remaining() else {
        return Ok(());
    };
    acquire_repository(owner, repo, from, FeedRange::History(until), api, stop).await
}

/// Which part of a repository's feed a read covers, and so which cursor its
/// pages advance.
#[derive(Clone, Copy)]
enum FeedRange<'a> {
    /// From the main cursor to now.
    Main,
    /// A re-read of a range already read, up to this time.
    Reconciled(&'a str),
    /// The first read of everything up to this time.
    History(&'a str),
}

impl<'a> FeedRange<'a> {
    fn until(self) -> Option<&'a str> {
        match self {
            Self::Main => None,
            Self::Reconciled(until) | Self::History(until) => Some(until),
        }
    }

    /// `complete`: the read proved its whole range read, not merely reached
    /// its last timestamp.
    fn progress(self, through: String, complete: bool) -> database::GithubFeedProgress {
        match self {
            Self::Main => database::GithubFeedProgress::Main(through),
            Self::Reconciled(_) => database::GithubFeedProgress::Reconciled(through),
            Self::History(_) => database::GithubFeedProgress::History { through, complete },
        }
    }
}

async fn reconcile_repository(
    owner: &str,
    repo: &str,
    api: &GithubApi,
    stop: &CancellationToken,
    now: DateTime<Utc>,
) -> Result<()> {
    if stop.is_cancelled() {
        return Ok(());
    }
    api.control.check_enabled()?;
    // Read the writer's current coverage after main acquisition, not its old snapshot.
    let cursor = blocking_db({
        let owner = owner.to_owned();
        let repo = repo.to_owned();
        move || database::github_repo_cursor(&owner, &repo)
    })
    .await?;
    let mut until = (now - chrono::Duration::hours(1)).to_rfc3339();
    if timestamp_precedes(&cursor.updated_at, &until) {
        until = cursor.updated_at;
    }
    // Equality must replay the boundary: a crash may leave its tie unfinished.
    if timestamp_precedes(&until, &cursor.reconciled_through) {
        return Ok(());
    }
    let claimed = blocking_db({
        let owner = owner.to_owned();
        let repo = repo.to_owned();
        move || database::claim_github_reconciliation(owner, repo, now.timestamp_millis())
    })
    .await?;
    if !claimed {
        return Ok(());
    }
    // Re-read every main-feed range once its item timestamps are an hour old.
    // Page commits retain coverage across pauses, failed requests and crashes.
    // With offset pages, an item can be missed only if moves within its tied
    // second disturb both the main read and the later reconciliation read.
    acquire_repository(
        owner,
        repo,
        &cursor.reconciled_through,
        FeedRange::Reconciled(&until),
        api,
        stop,
    )
    .await
}

async fn acquire_repository(
    owner: &str,
    repo: &str,
    from: &str,
    range: FeedRange<'_>,
    api: &GithubApi,
    stop: &CancellationToken,
) -> Result<()> {
    let until = range.until();
    // GitHub's `since` is inclusive and offset pages are ordered by update
    // time. After a full page, every item older than its last timestamp has
    // been read, so the next read starts at that timestamp. Only a page that
    // holds nothing newer than `since` itself pages forward by offset, so
    // each request either advances `since` or reads deeper into one second.
    let mut newest = from.to_owned();
    let mut since = overlap_timestamp(&newest);
    let mut page = 1;
    loop {
        if stop.is_cancelled() {
            return Ok(());
        }
        let response = api
            .get_json_or_public(
                &format!("repos/{owner}/{repo}/issues"),
                &[
                    ("state", "all".into()),
                    ("sort", "updated".into()),
                    ("direction", "asc".into()),
                    ("since", since.clone()),
                    ("per_page", ITEMS_PER_PAGE.to_string()),
                    ("page", page.to_string()),
                ],
            )
            .await?;
        api.control.check_enabled()?;
        let values = response
            .as_array()
            .context("GitHub issues response is not an array")?;
        let mut reached_end = false;
        let mut last: Option<String> = None;
        let mut items = Vec::new();
        for value in values {
            if let Some(item) = parse_github_item(value) {
                if until.is_some_and(|end| timestamp_precedes(end, &item.updated_at)) {
                    reached_end = true;
                    continue;
                }
                if timestamp_precedes(&newest, &item.updated_at) {
                    newest = item.updated_at.clone();
                }
                if last
                    .as_ref()
                    .is_none_or(|last| timestamp_precedes(last, &item.updated_at))
                {
                    last = Some(item.updated_at.clone());
                }
                items.push(item);
            } else {
                tracing::warn!(%owner, %repo, "GitHub issues feed contains an invalid item; skipping it");
            }
        }
        let short_page = values.len() < ITEMS_PER_PAGE;
        let item_owner = owner.to_owned();
        let item_repo = repo.to_owned();
        // A short page or the first item beyond the bound proves this range
        // complete, including a gap with no items. Otherwise save the newest
        // timestamp; restarting from its overlap rereads its whole second.
        let completed_range = until.filter(|_| reached_end || short_page);
        let through = completed_range.unwrap_or(&newest).to_owned();
        let progress = range.progress(through, completed_range.is_some());
        blocking_db(move || {
            database::record_github_page(
                item_owner,
                item_repo,
                items,
                progress,
                QueryMatcher::default(),
            )
        })
        .await?;
        if completed_range.is_some() || short_page {
            break;
        }
        match last {
            Some(last) if timestamp_precedes(&since, &last) => {
                since = last;
                page = 1;
            }
            _ => page += 1,
        }
    }
    Ok(())
}

#[cfg(test)]
async fn poll_repository_timelines(
    owner: &str,
    repo: &str,
    api: &GithubApi,
    stop: &CancellationToken,
    active_workers_by_owner: Arc<BTreeMap<String, Vec<String>>>,
) -> Result<()> {
    poll_repository_timelines_with_fallback(owner, repo, api, None, stop, active_workers_by_owner)
        .await
}

async fn poll_repository_timelines_with_fallback(
    owner: &str,
    repo: &str,
    api: &GithubApi,
    public_fallback: Option<&GithubApi>,
    stop: &CancellationToken,
    active_workers_by_owner: Arc<BTreeMap<String, Vec<String>>>,
) -> Result<()> {
    let watches = blocking_db({
        let owner = owner.to_owned();
        let repo = repo.to_owned();
        move || database::load_github_watches(&owner, &repo)
    })
    .await?;
    let mut active_api = api;
    let mut fallback = public_fallback;
    for watch in watches {
        if stop.is_cancelled() {
            break;
        }
        active_api.control.check_enabled()?;
        let Some(updated_at) = &watch.recorded_updated_at else {
            continue;
        };
        if timestamp_precedes(updated_at, &watch.processed_at) {
            continue;
        }
        let number = watch.number;
        let mut polled =
            poll_item_timeline(watch.clone(), active_api, active_workers_by_owner.clone()).await;
        if polled.as_ref().is_err_and(is_access_denied)
            && let Some(public_api) = fallback
        {
            let retry =
                poll_item_timeline(watch, public_api, active_workers_by_owner.clone()).await;
            if retry.is_ok() {
                active_api = public_api;
                fallback = None;
            }
            polled = retry;
        }
        if let Err(error) = polled {
            if is_github_events_disabled(&error) {
                return Err(error);
            }
            tracing::warn!(%owner, %repo, number, error=%format!("{error:#}"), "GitHub item timeline failed; will retry next poll");
        }
    }
    Ok(())
}

async fn poll_item_timeline(
    watch: database::GithubItemWatch,
    api: &GithubApi,
    active_workers_by_owner: Arc<BTreeMap<String, Vec<String>>>,
) -> Result<()> {
    let fetched = async {
        let (entries, processed_at) = api
            .array_pages_observed(
                &format!(
                    "repos/{}/{}/issues/{}/timeline",
                    watch.owner, watch.repo, watch.number
                ),
                &[],
            )
            .await?;
        // A merge that lands commits directly, as Merge Marshall does, leaves
        // only a closed entry in the timeline. Only the pull request itself
        // records that it merged, so read it when such a close appears.
        let merged_at = if watch.kind == "pull_request"
            && has_close_without_merge(&entries, &watch.timeline_at)
        {
            api.get_json(
                &format!(
                    "repos/{}/{}/pulls/{}",
                    watch.owner, watch.repo, watch.number
                ),
                &[],
            )
            .await?["merged_at"]
                .as_str()
                .map(str::to_owned)
        } else {
            None
        };
        let comments = if watch.kind == "pull_request" {
            // Use the stored cursor, before either source advances it.
            api.array_pages(
                &format!(
                    "repos/{}/{}/pulls/{}/comments",
                    watch.owner, watch.repo, watch.number
                ),
                &[("since", overlap_timestamp(&watch.review_comments_at))],
            )
            .await?
        } else {
            Vec::new()
        };
        Ok::<_, anyhow::Error>((entries, comments, merged_at, processed_at))
    }
    .await;
    let (entries, comments, merged_at, processed_at) = match fetched {
        Ok(values) => values,
        Err(error)
            if error
                .downcast_ref::<GithubHttpStatus>()
                .is_some_and(|status| matches!(status.status.as_u16(), 404 | 410)) =>
        {
            (
                Vec::new(),
                Vec::new(),
                None,
                error
                    .downcast_ref::<GithubHttpStatus>()
                    .context("missing GitHub HTTP status")?
                    .observed_at
                    .clone(),
            )
        }
        Err(error) => {
            return Err(error.context(format!(
                "GitHub activity {}/{}#{}",
                watch.owner, watch.repo, watch.number
            )));
        }
    };
    let mapped = map_item_activity(&watch, &entries, &comments, merged_at.as_deref())?;
    let mut login = None;
    if mapped.events.iter().any(|event| event.author.is_some()) {
        login = api.credential_login().await?;
    }
    api.control.check_enabled()?;
    blocking_db(move || {
        database::commit_github_timeline(
            watch,
            database::GithubItemProgress {
                timeline_at: mapped.cursor_at,
                timeline_id: mapped.cursor_id,
                review_comments_at: mapped.review_comments_at,
                review_comments_id: mapped.review_comments_id,
                processed_at,
            },
            mapped.events,
            login,
            (*active_workers_by_owner).clone(),
        )
    })
    .await
    .map(|_| ())
}

struct TimelineMapping {
    events: Vec<database::MappedGithubEvent>,
    cursor_at: String,
    cursor_id: i64,
    review_comments_at: String,
    review_comments_id: i64,
}

/// Each source owns its cursor. A later comment read cannot advance the
/// timeline past an event that appeared after the timeline read.
fn map_item_activity(
    watch: &database::GithubItemWatch,
    entries: &[Value],
    comments: &[Value],
    merged_at: Option<&str>,
) -> Result<TimelineMapping> {
    let mut mapped = map_timeline(watch, entries, Some(&watch.timeline_at), merged_at)?;
    // Apply the stored boundary to update time, replaying ties.
    // A newly published comment can have an older creation time.
    let comments_to_map = comments
        .iter()
        .filter(|comment| {
            comment["updated_at"]
                .as_str()
                .or_else(|| comment_creation_timestamp(comment))
                .is_some_and(|at| !timestamp_precedes(at, &watch.review_comments_at))
        })
        .collect::<Vec<_>>();
    let review_entries =
        [serde_json::json!({"event": "line-commented", "comments": comments_to_map})];
    let review_mapping = map_timeline(watch, &review_entries, None, None)?;
    mapped.events.extend(review_mapping.events);
    for comment in comments {
        let Some(timestamp) = comment["updated_at"]
            .as_str()
            .or_else(|| comment_creation_timestamp(comment))
        else {
            continue;
        };
        let Some(id) = comment["id"].as_i64() else {
            continue;
        };
        if timestamp_millis(timestamp).is_none() {
            bail!("invalid GitHub review comment timestamp");
        }
        if compare_watermark(
            timestamp,
            id as u64,
            &mapped.review_comments_at,
            mapped.review_comments_id as u64,
        )
        .is_gt()
        {
            mapped.review_comments_at = timestamp.to_owned();
            mapped.review_comments_id = id;
        }
    }
    Ok(mapped)
}

/// Whether the timeline has a close after the cursor with no merge before it
/// in the same open interval. Only such a close needs the pull request's
/// merge time to tell a merge from a close.
fn has_close_without_merge(entries: &[Value], since: &str) -> bool {
    let mut merged = false;
    for entry in entries {
        match entry["event"].as_str() {
            Some("merged") => merged = true,
            Some("reopened") => merged = false,
            Some("closed")
                if !merged
                    && comment_creation_timestamp(entry)
                        .is_some_and(|at| !timestamp_precedes(at, since)) =>
            {
                return true;
            }
            _ => {}
        }
    }
    false
}

/// GitHub records the merge time and the closing entry within a second or two
/// of each other.
fn same_moment(left: &str, right: &str) -> bool {
    match (timestamp_millis(left), timestamp_millis(right)) {
        (Some(left), Some(right)) => (left - right).abs() <= MERGE_CLOSE_TOLERANCE_MS,
        _ => false,
    }
}

/// Entry payloads supply actors, comment text, review state and event IDs.
/// Watch metadata supplies only the item's identity and display title.
fn map_timeline(
    watch: &database::GithubItemWatch,
    entries: &[Value],
    since: Option<&str>,
    merged_at: Option<&str>,
) -> Result<TimelineMapping> {
    let mut result = TimelineMapping {
        events: Vec::new(),
        cursor_at: watch.timeline_at.clone(),
        cursor_id: watch.timeline_id,
        review_comments_at: watch.review_comments_at.clone(),
        review_comments_id: watch.review_comments_id,
    };
    let mut merged = false;
    let repo = Some(format!("{}/{}", watch.owner, watch.repo));
    let item_kind = item_kind_from_watch(&watch.kind);
    for entry in entries {
        let event_type = entry["event"].as_str().unwrap_or_default();
        // GitHub emits closed after merged, sometimes in a later second.
        // A reopen starts a new lifecycle interval.
        if event_type == "merged" {
            merged = true;
        }
        if event_type == "reopened" {
            merged = false;
        }
        let values = if event_type == "line-commented" {
            entry["comments"]
                .as_array()
                .context("GitHub line-commented entry has no comments")?
                .iter()
                .collect::<Vec<_>>()
        } else {
            vec![entry]
        };
        for value in values {
            let Some(timestamp) = comment_creation_timestamp(value) else {
                continue;
            };
            let Some(id) = value["id"].as_i64() else {
                continue;
            };
            if timestamp_millis(timestamp).is_none() {
                bail!("invalid GitHub timeline timestamp");
            }
            if compare_watermark(
                timestamp,
                id as u64,
                &result.cursor_at,
                result.cursor_id as u64,
            )
            .is_gt()
            {
                result.cursor_at = timestamp.to_owned();
                result.cursor_id = id;
            }
            // IDs belong to different GitHub tables. Replay the boundary second
            // and let the outbox deduplicate, so a lower ID cannot hide an event.
            if since.is_some_and(|boundary| timestamp_precedes(timestamp, boundary)) {
                continue;
            }
            let author = value["user"]["login"]
                .as_str()
                .unwrap_or_default()
                .to_owned();
            let body = truncate_utf8(
                value["body"].as_str().unwrap_or_default(),
                MAILBOX_COMMENT_BODY_LIMIT,
            )
            .to_owned();
            let (suffix, body, filter_author, lifecycle) = match event_type {
                "commented" => (
                    "comment",
                    MailboxEventBody::GithubComment {
                        item_kind,
                        number: watch.number as u64,
                        title: watch.title.clone(),
                        author: author.clone(),
                        body,
                        repo: repo.clone(),
                        recipient: mj_core::mailbox::LifecycleRecipient::Creator,
                    },
                    Some(author.clone()),
                    false,
                ),
                "reviewed" => (
                    "review",
                    MailboxEventBody::GithubReview {
                        item_kind,
                        number: watch.number as u64,
                        title: watch.title.clone(),
                        author: author.clone(),
                        body,
                        review_state: value["state"].as_str().map(str::to_owned),
                        repo: repo.clone(),
                        recipient: mj_core::mailbox::LifecycleRecipient::Creator,
                    },
                    Some(author.clone()),
                    false,
                ),
                "line-commented" => (
                    "review-comment",
                    MailboxEventBody::GithubReviewComment {
                        item_kind,
                        number: watch.number as u64,
                        title: watch.title.clone(),
                        author: author.clone(),
                        body,
                        repo: repo.clone(),
                        recipient: mj_core::mailbox::LifecycleRecipient::Creator,
                    },
                    Some(author.clone()),
                    false,
                ),
                "merged" | "closed" | "reopened" if watch.kind == "pull_request" => {
                    if event_type == "closed" && merged {
                        continue;
                    }
                    let actor = value["actor"]["login"]
                        .as_str()
                        .unwrap_or_default()
                        .to_owned();
                    // Compare times so an earlier close, before a reopen and a
                    // later merge, still reads as a close.
                    let (suffix, change) = match event_type {
                        "merged" => ("merged", MailboxPullRequestChange::Merged),
                        "closed" if merged_at.is_some_and(|at| same_moment(at, timestamp)) => {
                            ("merged", MailboxPullRequestChange::Merged)
                        }
                        "closed" => ("closed", MailboxPullRequestChange::ClosedWithoutMerging),
                        _ => ("reopened", MailboxPullRequestChange::Reopened),
                    };
                    (
                        suffix,
                        MailboxEventBody::GithubPullRequestLifecycle {
                            change,
                            number: watch.number as u64,
                            title: watch.title.clone(),
                            actor: actor.clone(),
                            recipient: mj_core::mailbox::LifecycleRecipient::Creator,
                            repo: repo.clone(),
                        },
                        Some(actor),
                        true,
                    )
                }
                _ => continue,
            };
            result.events.push(database::MappedGithubEvent {
                key: format!(
                    "github:{}/{}#{}:{suffix}:{id}",
                    watch.owner, watch.repo, watch.number
                ),
                timestamp: timestamp.to_owned(),
                github_event_kind: match event_type {
                    "commented" => Some(mj_core::github_item::GithubEventKind::Comment),
                    "reviewed" => Some(mj_core::github_item::GithubEventKind::Review),
                    "line-commented" => Some(mj_core::github_item::GithubEventKind::ReviewComment),
                    _ => None,
                },
                github_id: Some(id),
                author: filter_author,
                body,
                lifecycle,
            });
        }
    }
    Ok(result)
}

fn parse_github_item(value: &Value) -> Option<database::GithubSeenItem> {
    Some(database::GithubSeenItem {
        number: value["number"].as_i64()?,
        kind: if value.get("pull_request").is_some() {
            "pull_request"
        } else {
            "issue"
        }
        .to_owned(),
        title: value["title"].as_str().unwrap_or_default().to_owned(),
        body: value["body"].as_str().unwrap_or_default().to_owned(),
        author: value["user"]["login"]
            .as_str()
            .unwrap_or_default()
            .to_owned(),
        url: value["html_url"].as_str().unwrap_or_default().to_owned(),
        created_at: value["created_at"].as_str()?.to_owned(),
        updated_at: value["updated_at"].as_str()?.to_owned(),
        facets: value["state"]
            .as_str()
            .map(|state| database::GithubItemFacets {
                open: state == "open",
                labels: names(&value["labels"], "name"),
                assignees: names(&value["assignees"], "login"),
            }),
    })
}

/// The `field` of each object in a JSON array; a bare string is its own name.
fn names(array: &Value, field: &str) -> Vec<String> {
    array
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(|entry| entry.as_str().or_else(|| entry[field].as_str()))
        .map(str::to_owned)
        .collect()
}

/// Evaluates stored queries inside the write transaction that records an item.
/// Each subscription's text is parsed once. One that no longer parses is
/// reported and skipped, never deleted.
#[derive(Default)]
struct QueryMatcher {
    parsed: HashMap<i64, Option<GithubQuery>>,
}

impl database::GithubQueryMatcher for QueryMatcher {
    fn matches(
        &mut self,
        subscription: &database::GithubQuerySubscription,
        item: &database::GithubSeenItem,
    ) -> Option<bool> {
        let query = self.parsed.entry(subscription.id).or_insert_with(|| {
            parse_github_query(&subscription.query, None)
                .inspect_err(|error| {
                    tracing::warn!(
                        subscription = subscription.id,
                        error = %format!("{error:#}"),
                        "stored GitHub query no longer parses; skipping it"
                    );
                })
                .ok()
        });
        Some(query.as_ref()?.matches(&item_state(item)?))
    }
}

/// An item as a query sees it; `None` for an item stored without its facets.
fn item_state(item: &database::GithubSeenItem) -> Option<GithubItemState> {
    let facets = item.facets.as_ref()?;
    Some(GithubItemState {
        kind: item_kind_from_watch(&item.kind),
        open: facets.open,
        author: item.author.clone(),
        labels: facets.labels.clone(),
        assignees: facets.assignees.clone(),
        title: item.title.clone(),
        body: item.body.clone(),
    })
}

fn item_kind_from_watch(kind: &str) -> GithubItemKind {
    match kind {
        "pull_request" => GithubItemKind::PullRequest,
        _ => GithubItemKind::Issue,
    }
}

fn compare_watermark(a_at: &str, a_id: u64, b_at: &str, b_id: u64) -> std::cmp::Ordering {
    match (
        DateTime::parse_from_rfc3339(a_at),
        DateTime::parse_from_rfc3339(b_at),
    ) {
        (Ok(a), Ok(b)) => a.cmp(&b).then_with(|| a_id.cmp(&b_id)),
        _ => a_at.cmp(b_at).then_with(|| a_id.cmp(&b_id)),
    }
}

fn comment_creation_timestamp(comment: &Value) -> Option<&str> {
    comment["created_at"]
        .as_str()
        .or_else(|| comment["submitted_at"].as_str())
        .or_else(|| comment["updated_at"].as_str())
}

fn timestamp_millis(timestamp: &str) -> Option<i64> {
    DateTime::parse_from_rfc3339(timestamp)
        .ok()
        .map(|timestamp| timestamp.timestamp_millis())
}

fn timestamp_precedes(timestamp: &str, boundary: &str) -> bool {
    match (
        DateTime::parse_from_rfc3339(timestamp),
        DateTime::parse_from_rfc3339(boundary),
    ) {
        (Ok(timestamp), Ok(boundary)) => timestamp < boundary,
        _ => timestamp < boundary,
    }
}

fn overlap_timestamp(timestamp: &str) -> String {
    DateTime::parse_from_rfc3339(timestamp)
        .map(|timestamp| {
            (timestamp - chrono::Duration::seconds(1)).to_rfc3339_opts(SecondsFormat::Millis, true)
        })
        .unwrap_or_else(|_| timestamp.to_owned())
}

fn truncate_utf8(text: &str, max_bytes: usize) -> &str {
    if text.len() <= max_bytes {
        return text;
    }
    let mut end = max_bytes;
    while !text.is_char_boundary(end) {
        end -= 1;
    }
    &text[..end]
}

async fn blocking_db<T: Send + 'static>(
    work: impl FnOnce() -> Result<T> + Send + 'static,
) -> Result<T> {
    mj_core::runtime::spawn_blocking(work)
        .await
        .context("GitHub watch database task failed")?
}

#[derive(Default)]
struct GithubCredentialState {
    rate_limit_until: tokio::sync::Mutex<Option<tokio::time::Instant>>,
    login: tokio::sync::Mutex<GithubLoginCache>,
}

#[derive(Default)]
struct GithubLoginCache {
    success: Option<String>,
    retry_at: Option<tokio::time::Instant>,
    consecutive_failures: u8,
}

fn credential_state(token: Option<&str>) -> Arc<GithubCredentialState> {
    static CREDENTIALS: OnceLock<Mutex<HashMap<[u8; 32], Arc<GithubCredentialState>>>> =
        OnceLock::new();
    let key = credential_key(token);
    let mut credentials = CREDENTIALS
        .get_or_init(Default::default)
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);
    credentials
        .entry(key)
        .or_insert_with(|| Arc::new(GithubCredentialState::default()))
        .clone()
}

fn credential_key(token: Option<&str>) -> [u8; 32] {
    let mut digest = Sha256::new();
    match token {
        Some(token) => {
            digest.update(b"token\0");
            digest.update(token.as_bytes());
        }
        None => digest.update(b"anonymous"),
    }
    digest.finalize().into()
}

fn is_loopback_host(host: &str) -> bool {
    let host = host.strip_suffix('.').unwrap_or(host);
    host.eq_ignore_ascii_case("localhost")
        || host
            .parse::<std::net::IpAddr>()
            .is_ok_and(|address| address.is_loopback())
}

struct GithubApi {
    base: String,
    client: reqwest::Client,
    credential: Arc<GithubCredentialState>,
    control: PollControl,
    /// Whether requests carry a credential.
    authenticated: bool,
    /// Anonymous access for data the credential cannot read but anyone can.
    public: Option<Box<GithubApi>>,
    /// Set once the credential was denied and the anonymous read succeeded, so
    /// the rest of this API's reads skip the request that is known to fail.
    public_only: std::sync::atomic::AtomicBool,
}

impl GithubApi {
    #[cfg(test)]
    fn new(base: &str, token: Option<String>) -> Result<Self> {
        Self::new_with_control(base, token, PollControl::always_enabled())
    }

    fn new_with_control(base: &str, token: Option<String>, control: PollControl) -> Result<Self> {
        let parsed = url::Url::parse(base).context("parse GitHub API base URL")?;
        let host = parsed
            .host_str()
            .context("GitHub API base URL has no host")?;
        ensure!(
            parsed.scheme() == "https" || (parsed.scheme() == "http" && is_loopback_host(host)),
            "GitHub API base URL must use HTTPS except for loopback HTTP hosts"
        );
        let credential = credential_state(token.as_deref());
        let authenticated = token.is_some();
        let mut headers = reqwest::header::HeaderMap::new();
        headers.insert(
            reqwest::header::ACCEPT,
            reqwest::header::HeaderValue::from_static("application/vnd.github+json"),
        );
        mj_targets::signing_key::install_rustls_crypto_provider();
        let origin = parsed.origin();
        let allowed_host = host.eq_ignore_ascii_case("api.github.com") || is_loopback_host(host);
        let mut builder = reqwest::Client::builder()
            .default_headers(headers)
            .timeout(API_TIMEOUT)
            .redirect(reqwest::redirect::Policy::custom(move |attempt| {
                if allowed_host
                    && attempt.url().origin() == origin
                    && attempt
                        .previous()
                        .first()
                        .is_some_and(|url| url.path().starts_with("/repos/"))
                {
                    if attempt.previous().contains(attempt.url()) {
                        attempt.error("GitHub redirect loop")
                    } else {
                        attempt.follow()
                    }
                } else {
                    let message = format!("refused GitHub redirect to {}", attempt.url());
                    attempt.error(message)
                }
            }))
            .user_agent(concat!("mjolnir/", env!("CARGO_PKG_VERSION")));
        if let Some(token) = token {
            builder = builder.default_headers({
                let mut headers = reqwest::header::HeaderMap::new();
                headers.insert(
                    reqwest::header::ACCEPT,
                    reqwest::header::HeaderValue::from_static("application/vnd.github+json"),
                );
                headers.insert(
                    reqwest::header::AUTHORIZATION,
                    reqwest::header::HeaderValue::from_str(&format!("Bearer {token}"))
                        .context("invalid GitHub credential header")?,
                );
                headers
            });
        }
        Ok(Self {
            base: base.trim_end_matches('/').to_owned(),
            client: builder.build()?,
            credential,
            control,
            authenticated,
            public: None,
            public_only: std::sync::atomic::AtomicBool::new(false),
        })
    }

    /// Let [`GithubApi::get_json_or_public`] retry anonymously. Nothing to add
    /// when this API is anonymous already.
    fn with_public_fallback(mut self, base: &str) -> Result<Self> {
        if self.authenticated {
            self.public = Some(Box::new(Self::new_with_control(
                base,
                None,
                self.control.clone(),
            )?));
        }
        Ok(self)
    }

    /// Read with the credential first and, when it is denied, anonymously: the
    /// one rule for whether data can be read.
    async fn get_json_or_public(&self, path: &str, query: &[(&str, String)]) -> Result<Value> {
        use std::sync::atomic::Ordering;
        let Some(public) = &self.public else {
            return self.get_json(path, query).await;
        };
        if self.public_only.load(Ordering::Relaxed) {
            return public.get_json(path, query).await;
        }
        let first = self.get_json(path, query).await;
        if first.as_ref().is_err_and(is_access_denied) {
            let retry = public.get_json(path, query).await;
            if retry.is_ok() {
                self.public_only.store(true, Ordering::Relaxed);
            }
            return retry;
        }
        first
    }

    async fn array_pages(&self, path: &str, query: &[(&str, String)]) -> Result<Vec<Value>> {
        Ok(self.array_pages_observed(path, query).await?.0)
    }

    async fn array_pages_observed(
        &self,
        path: &str,
        query: &[(&str, String)],
    ) -> Result<(Vec<Value>, String)> {
        let mut observed_at = None;
        let mut values = Vec::new();
        for page in 1.. {
            let mut page_query = query.to_vec();
            page_query.push(("per_page", ITEMS_PER_PAGE.to_string()));
            page_query.push(("page", page.to_string()));
            let response = self
                .get(
                    self.client
                        .get(format!("{}/{path}", self.base))
                        .query(&page_query),
                )
                .await?;
            ensure!(
                !response.not_modified,
                "unexpected 304 response for paged GitHub request"
            );
            if observed_at.is_none() {
                observed_at = Some(response.observed_at);
            }
            let page_values = response
                .value
                .as_array()
                .context("GitHub response is not an array")?;
            let count = page_values.len();
            values.extend(page_values.iter().cloned());
            if count < ITEMS_PER_PAGE {
                break;
            }
        }
        Ok((
            values,
            observed_at.context("GitHub paging did not fetch a page")?,
        ))
    }

    async fn get_json(&self, path: &str, query: &[(&str, String)]) -> Result<Value> {
        let request = self
            .client
            .get(format!("{}/{path}", self.base))
            .query(query);
        let response = self.get(request).await?;
        ensure!(
            !response.not_modified,
            "unexpected 304 for GitHub resource {path}"
        );
        Ok(response.value)
    }

    async fn credential_login(&self) -> Result<Option<String>> {
        self.control.check_enabled()?;
        let mut cache = self.credential.login.lock().await;
        if let Some(login) = &cache.success {
            return Ok(Some(login.clone()));
        }
        if cache
            .retry_at
            .is_some_and(|retry_at| retry_at > tokio::time::Instant::now())
        {
            return Ok(None);
        }
        let user = self.get_json("user", &[]).await;
        self.control.check_enabled()?;
        let lookup = user.and_then(|user| {
            user["login"]
                .as_str()
                .filter(|login| !login.is_empty())
                .map(str::to_owned)
                .context("GitHub credential response has no login")
        });
        match lookup {
            Ok(login) => {
                cache.success = Some(login.clone());
                cache.retry_at = None;
                cache.consecutive_failures = 0;
                Ok(Some(login))
            }
            Err(error) if is_github_events_disabled(&error) => Err(error),
            Err(error) => {
                cache.consecutive_failures = cache.consecutive_failures.saturating_add(1);
                let exponent = u32::from(cache.consecutive_failures.saturating_sub(1).min(8));
                let retry_delay =
                    Duration::from_secs(1_u64 << exponent).min(Duration::from_secs(5 * 60));
                cache.retry_at = Some(tokio::time::Instant::now() + retry_delay);
                tracing::debug!(
                    error = %format!("{error:#}"),
                    retry_seconds = retry_delay.as_secs(),
                    "GitHub credential login is unknown; lookup will retry after backoff"
                );
                Ok(None)
            }
        }
    }

    async fn get(&self, request: reqwest::RequestBuilder) -> Result<GithubResponse> {
        self.control.check_enabled()?;
        self.wait_for_rate_limit().await?;
        self.control.check_enabled()?;
        let request = request.build().context("build GitHub REST API request")?;
        let original = request.url().clone();
        let response = self
            .client
            .execute(request)
            .await
            .context("request GitHub REST API")?;
        self.record_rate_limit(&response).await;
        let destination = response.url().clone();
        let observed_at = response
            .headers()
            .get(reqwest::header::DATE)
            .and_then(|value| value.to_str().ok())
            .and_then(|date| DateTime::parse_from_rfc2822(date).ok())
            .map(|date| date.with_timezone(&Utc))
            .unwrap_or_else(Utc::now);
        // Date may follow the response snapshot, and local clocks may be ahead.
        let observed_at = (observed_at - chrono::Duration::seconds(30))
            .to_rfc3339_opts(SecondsFormat::Secs, true);
        let status = response.status();
        if status == reqwest::StatusCode::NOT_MODIFIED {
            return Ok(GithubResponse {
                value: Value::Null,
                not_modified: true,
                observed_at,
            });
        }
        if !status.is_success() {
            return Err(anyhow::Error::new(GithubHttpStatus {
                status,
                observed_at,
            }));
        }
        let response = response
            .error_for_status()
            .context("GitHub REST API request failed")?;
        ensure!(
            response
                .content_length()
                .is_none_or(|length| length <= 8 * 1024 * 1024),
            "GitHub REST API response is larger than 8 MiB"
        );
        let bytes = response
            .bytes()
            .await
            .context("read GitHub REST API response")?;
        ensure!(
            bytes.len() <= 8 * 1024 * 1024,
            "GitHub REST API response is larger than 8 MiB"
        );
        let value = serde_json::from_slice(&bytes).context("decode GitHub REST API response")?;
        if destination != original {
            report_repository_redirect(&original, &destination, &value);
        }
        Ok(GithubResponse {
            value,
            not_modified: false,
            observed_at,
        })
    }

    async fn wait_for_rate_limit(&self) -> Result<()> {
        loop {
            self.control.check_enabled()?;
            let deadline = *self.credential.rate_limit_until.lock().await;
            let Some(deadline) = deadline else {
                return Ok(());
            };
            tokio::select! {
                _ = tokio::time::sleep_until(deadline) => {},
                _ = tokio::time::sleep(CONFIG_RECHECK_INTERVAL) => continue,
            }
            let now = tokio::time::Instant::now();
            let mut shared_deadline = self.credential.rate_limit_until.lock().await;
            if shared_deadline.is_some_and(|current| current <= now) {
                *shared_deadline = None;
            }
        }
    }

    async fn record_rate_limit(&self, response: &reqwest::Response) {
        let now = Utc::now();
        if let Some(retry_at) =
            github_rate_limit_retry_at(response.status(), response.headers(), now)
        {
            let delay = (retry_at - now).to_std().unwrap_or_default();
            let next = tokio::time::Instant::now() + delay;
            let mut deadline = self.credential.rate_limit_until.lock().await;
            if deadline.is_none_or(|current| current < next) {
                *deadline = Some(next);
            }
            tracing::warn!(
                retry_seconds = delay.as_secs(),
                "GitHub API rate limit reached; polling will back off"
            );
        }
    }
}

fn repository_redirect_identity(
    original: &url::Url,
    destination: &url::Url,
    value: &Value,
) -> Option<(String, String, String)> {
    let old: Vec<_> = original.path_segments()?.collect();
    let new: Vec<_> = destination.path_segments()?.collect();
    if old.len() < 3
        || old[0] != "repos"
        || new.len() < 2
        || new[0] != "repositories"
        || new[1].is_empty()
        || !new[1].bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    let item = value
        .as_array()
        .and_then(|items| items.first())
        .unwrap_or(value);
    let name = item["repository"]["full_name"]
        .as_str()
        .map(str::to_owned)
        .or_else(|| {
            let url = url::Url::parse(item["repository_url"].as_str()?).ok()?;
            if url.scheme() != "https" || url.host_str()? != "api.github.com" {
                return None;
            }
            let path: Vec<_> = url.path_segments()?.collect();
            if path.len() == 3 && path[0] == "repos" {
                Some(format!("{}/{}", path[1], path[2]))
            } else {
                None
            }
        })
        .unwrap_or_else(|| format!("repository ID {}", new[1]));
    Some((format!("{}/{}", old[1], old[2]), new[1].to_owned(), name))
}

fn report_repository_redirect(original: &url::Url, destination: &url::Url, value: &Value) {
    static REPORTED: OnceLock<Mutex<BTreeSet<(String, String)>>> = OnceLock::new();
    if let Some((old, id, canonical)) = repository_redirect_identity(original, destination, value)
        && REPORTED
            .get_or_init(Default::default)
            .lock()
            .unwrap()
            .insert((old.clone(), id))
    {
        tracing::warn!(%old, %canonical, "GitHub repository renamed; update its remote");
    }
}

#[derive(Debug)]
struct GithubHttpStatus {
    status: reqwest::StatusCode,
    observed_at: String,
}
impl std::fmt::Display for GithubHttpStatus {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        write!(f, "GitHub REST API returned {}", self.status)
    }
}
impl std::error::Error for GithubHttpStatus {}

struct GithubResponse {
    observed_at: String,
    value: Value,
    not_modified: bool,
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::extract::{Path, Query, State};
    use axum::http::{HeaderMap, HeaderValue, StatusCode, header};
    use axum::response::{IntoResponse, Response};
    use axum::routing::get;
    use axum::{Json, Router};
    use mj_core::mailbox::GithubQueryChange;
    use serde_json::json;
    use std::sync::atomic::{AtomicUsize, Ordering};
    #[derive(Clone)]
    struct RateLimitServer {
        accepted: Arc<AtomicUsize>,
    }
    const CHILD: &str = "MJ_GITHUB_WATCH_INTEGRATION_CHILD";

    fn run_isolated_child(test: &str) -> bool {
        if std::env::var_os(CHILD).is_some() {
            return true;
        }
        let root = tempfile::tempdir().unwrap();
        use mj_targets::test_isolation::{IsolatedTest, test_name};
        IsolatedTest::new(test_name(module_path!(), test))
            .env(CHILD, "1")
            .isolated_store(root.path())
            .run();
        false
    }

    #[derive(Clone, Default)]
    struct FakeGithub {
        data: Arc<tokio::sync::Mutex<FakeGithubData>>,
    }

    #[derive(Default)]
    struct FakeGithubData {
        items: Vec<Value>,
        timelines: BTreeMap<u64, Vec<Value>>,
        review_comments: BTreeMap<u64, Vec<Value>>,
        comment_queries: Vec<(u64, String)>,
        fail: BTreeSet<u64>,
        gone: BTreeSet<u64>,
        feed_queries: Vec<HashMap<String, String>>,
        timeline_requests: Vec<u64>,
        item_requests: Vec<u64>,
        observed_at: Option<String>,
        move_after_feed: Option<(usize, usize, String)>,
        timeline_after_read: Option<(u64, Value)>,
        bulk_moves_after_feed: Vec<(usize, Vec<usize>, String)>,
        fail_feed_request: Option<usize>,
        /// Answer 404 to requests that carry a credential, as GitHub does for a
        /// public repository when the token lacks access.
        reject_credentials: bool,
        /// Holds every history-range feed request until it has a permit.
        history_gate: Option<Arc<tokio::sync::Semaphore>>,
        held_history_requests: usize,
        pulls: BTreeMap<u64, Value>,
        pull_requests: Vec<u64>,
    }

    async fn fake_issues(
        State(fake): State<FakeGithub>,
        Query(query): Query<HashMap<String, String>>,
        headers: HeaderMap,
    ) -> Response {
        let gate = {
            let mut data = fake.data.lock().await;
            let history = query
                .get("since")
                .is_some_and(|since| since.as_str() < "2008");
            let gate = data.history_gate.clone().filter(|_| history);
            if gate.is_some() {
                data.held_history_requests += 1;
            }
            gate
        };
        if let Some(gate) = gate {
            gate.acquire().await.unwrap().forget();
        }
        let mut data = fake.data.lock().await;
        if data.reject_credentials && headers.contains_key(header::AUTHORIZATION) {
            return StatusCode::NOT_FOUND.into_response();
        }
        // A request without `since` is the registration probe, not a feed read.
        if !query.contains_key("since") {
            return Json(Vec::<Value>::new()).into_response();
        }
        data.feed_queries.push(query.clone());
        if data.fail_feed_request == Some(data.feed_queries.len()) {
            return StatusCode::SERVICE_UNAVAILABLE.into_response();
        }
        assert_eq!(query["state"], "all");
        assert_eq!(query["sort"], "updated");
        assert_eq!(query["direction"], "asc");
        let page: usize = query["page"].parse().unwrap();
        // GitHub returns no items for a `since` anywhere on 1970-01-01.
        let since_epoch_day = query["since"].starts_with("1970-01-01");
        let mut items = data
            .items
            .iter()
            .filter(|_| !since_epoch_day)
            // GitHub's `since` includes items updated at exactly that time.
            .filter(|item| {
                !timestamp_precedes(item["updated_at"].as_str().unwrap(), &query["since"])
            })
            .cloned()
            .collect::<Vec<_>>();
        items.sort_by_key(|item| item["updated_at"].as_str().unwrap().to_owned());
        let values = items
            .into_iter()
            .skip((page - 1) * ITEMS_PER_PAGE)
            .take(ITEMS_PER_PAGE)
            .collect::<Vec<_>>();
        if data
            .move_after_feed
            .as_ref()
            .is_some_and(|(request, _, _)| *request == data.feed_queries.len())
        {
            let (_, index, updated_at) = data.move_after_feed.take().unwrap();
            data.items[index]["updated_at"] = json!(updated_at);
        }
        let request = data.feed_queries.len();
        let moves = std::mem::take(&mut data.bulk_moves_after_feed);
        for (after, indices, updated_at) in moves {
            if after == request {
                for index in indices {
                    data.items[index]["updated_at"] = json!(updated_at);
                }
            } else {
                data.bulk_moves_after_feed
                    .push((after, indices, updated_at));
            }
        }
        Json(values).into_response()
    }

    async fn fake_item(
        State(fake): State<FakeGithub>,
        Path((_, _, number)): Path<(String, String, u64)>,
    ) -> Response {
        let mut data = fake.data.lock().await;
        data.item_requests.push(number);
        if data.fail.contains(&number) {
            return StatusCode::SERVICE_UNAVAILABLE.into_response();
        }
        data.items
            .iter()
            .find(|item| item["number"].as_u64() == Some(number))
            .cloned()
            .map_or_else(
                || StatusCode::NOT_FOUND.into_response(),
                |item| Json(item).into_response(),
            )
    }

    async fn fake_timeline(
        State(fake): State<FakeGithub>,
        Path((_, _, number)): Path<(String, String, u64)>,
        Query(query): Query<HashMap<String, String>>,
    ) -> Response {
        let mut data = fake.data.lock().await;
        data.timeline_requests.push(number);
        if data.fail.contains(&number) {
            return StatusCode::SERVICE_UNAVAILABLE.into_response();
        }
        if data.gone.contains(&number) {
            return StatusCode::GONE.into_response();
        }
        let page: usize = query["page"].parse().unwrap();
        let values = data
            .timelines
            .get(&number)
            .cloned()
            .unwrap_or_default()
            .into_iter()
            .skip((page - 1) * ITEMS_PER_PAGE)
            .take(ITEMS_PER_PAGE)
            .collect::<Vec<_>>();
        let mut response = Json(values).into_response();
        if let Some(at) = &data.observed_at {
            let date = DateTime::parse_from_rfc3339(at)
                .unwrap()
                .format("%a, %d %b %Y %H:%M:%S GMT")
                .to_string();
            response
                .headers_mut()
                .insert(header::DATE, HeaderValue::from_str(&date).unwrap());
        }
        // Make a new event visible only after taking this response snapshot.
        if let Some((target, event)) = data.timeline_after_read.take() {
            data.timelines.entry(target).or_default().push(event);
        }
        response
    }

    async fn fake_pull(
        State(fake): State<FakeGithub>,
        Path((_, _, number)): Path<(String, String, u64)>,
    ) -> Response {
        let mut data = fake.data.lock().await;
        data.pull_requests.push(number);
        match data.pulls.get(&number) {
            Some(pull) => Json(pull.clone()).into_response(),
            None => StatusCode::NOT_FOUND.into_response(),
        }
    }

    async fn fake_review_comments(
        State(fake): State<FakeGithub>,
        Path((_, _, number)): Path<(String, String, u64)>,
        Query(query): Query<HashMap<String, String>>,
    ) -> Response {
        let mut data = fake.data.lock().await;
        data.comment_queries.push((number, query["since"].clone()));
        let page: usize = query["page"].parse().unwrap();
        let comments = data
            .review_comments
            .get(&number)
            .cloned()
            .unwrap_or_default()
            .into_iter()
            .filter(|comment| {
                timestamp_precedes(&query["since"], comment["updated_at"].as_str().unwrap())
            })
            .skip((page - 1) * ITEMS_PER_PAGE)
            .take(ITEMS_PER_PAGE)
            .collect::<Vec<_>>();
        Json(comments).into_response()
    }

    async fn start_fake_github(fake: FakeGithub) -> (GithubApi, mj_core::runtime::JoinHandle<()>) {
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        let app = Router::new()
            .route("/repos/{owner}/{repo}/issues", get(fake_issues))
            .route("/repos/{owner}/{repo}/issues/{number}", get(fake_item))
            .route(
                "/repos/{owner}/{repo}/issues/{number}/timeline",
                get(fake_timeline),
            )
            .route(
                "/repos/{owner}/{repo}/pulls/{number}/comments",
                get(fake_review_comments),
            )
            .route("/repos/{owner}/{repo}/pulls/{number}", get(fake_pull))
            .route(
                "/user",
                get(|| async { Json(json!({"login":"watcher-bot"})) }),
            )
            .with_state(fake);
        let server =
            mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });
        (GithubApi::new(&base, Some(base.clone())).unwrap(), server)
    }

    struct CountingCredentialHost(AtomicUsize);
    impl GithubWatchHost for CountingCredentialHost {
        fn github_watch_snapshot(&self) -> GithubWatchSnapshot {
            unreachable!()
        }
        fn github_events_enabled(&self) -> bool {
            true
        }
        async fn github_token_for_session(&self, _: &str) -> Result<Option<String>> {
            Ok(None)
        }
        async fn github_token_for_repository(
            &self,
            _: &str,
            _: &str,
            _: &str,
        ) -> Result<Option<String>> {
            self.0.fetch_add(1, Ordering::SeqCst);
            Ok(Some("test-token".into()))
        }
    }

    // Hard-won: #1741: renamed repository feeds failed on every poll.
    #[tokio::test]
    async fn redirected_feed_preserves_key_refuses_other_origin_and_backs_off() {
        if !run_isolated_child("redirected_feed_preserves_key_refuses_other_origin_and_backs_off") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let stolen = Arc::new(AtomicUsize::new(0));
        let other_listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let other_url = format!("http://{}/stolen", other_listener.local_addr().unwrap());
        let counter = stolen.clone();
        let other = Router::new().route(
            "/stolen",
            get(move || {
                let counter = counter.clone();
                async move {
                    counter.fetch_add(1, Ordering::SeqCst);
                    Json(json!([]))
                }
            }),
        );
        let other_server =
            mj_core::runtime::spawn(
                async move { axum::serve(other_listener, other).await.unwrap() },
            );
        let failures = Arc::new(AtomicUsize::new(0));
        let failure_count = failures.clone();
        let metadata_requests = Arc::new(AtomicUsize::new(0));
        let metadata_count = metadata_requests.clone();
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        let redirect_url = other_url.clone();
        let app = Router::new()
            .route(
                "/repos/acme/old/issues",
                get(|| async {
                    (
                        StatusCode::MOVED_PERMANENTLY,
                        [(header::LOCATION, "/repositories/123/issues")],
                    )
                }),
            )
            .route(
                "/repositories/123/issues",
                get(|| async {
                    let mut item = github_item(42, 42, "renamed", Utc::now().to_rfc3339(), false);
                    item["repository"]["full_name"] = json!("acme/new");
                    Json(json!([item]))
                }),
            )
            .route(
                "/repositories/123",
                get(move || {
                    let count = metadata_count.clone();
                    async move {
                        count.fetch_add(1, Ordering::SeqCst);
                        Json(json!({"full_name":"acme/new"}))
                    }
                }),
            )
            .route(
                "/repos/acme/cross/issues",
                get(move || {
                    let url = redirect_url.clone();
                    async move { (StatusCode::MOVED_PERMANENTLY, [(header::LOCATION, url)]) }
                }),
            )
            .route(
                "/repos/acme/fail/issues",
                get(move || {
                    let count = failure_count.clone();
                    async move {
                        count.fetch_add(1, Ordering::SeqCst);
                        StatusCode::SERVICE_UNAVAILABLE
                    }
                }),
            );
        let server =
            mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });
        let api = GithubApi::new(&base, Some("secret".into())).unwrap();
        let cursor = database::github_repo_cursor("acme", "old").unwrap();
        record_repository("acme", "old", &cursor, &api, &CancellationToken::new())
            .await
            .unwrap();
        assert_eq!(
            database::load_github_seen_items("acme", "old")
                .unwrap()
                .len(),
            1
        );
        assert!(
            database::load_github_seen_items("acme", "new")
                .unwrap()
                .is_empty()
        );
        let error = api
            .get_json("repos/acme/cross/issues", &[])
            .await
            .unwrap_err();
        assert!(format!("{error:#}").contains("refused GitHub redirect"));
        assert_eq!(stolen.load(Ordering::SeqCst), 0);
        assert_eq!(metadata_requests.load(Ordering::SeqCst), 0);
        let original = url::Url::parse(&format!("{base}/repos/acme/old/issues")).unwrap();
        let destination = url::Url::parse(&format!("{base}/repositories/123/issues")).unwrap();
        let identity = repository_redirect_identity(
            &original,
            &destination,
            &json!([{"repository":{"full_name":"acme/new"}}]),
        )
        .unwrap();
        assert_eq!(identity.2, "acme/new");
        assert_eq!(
            repository_redirect_identity(&original, &destination, &json!([]))
                .unwrap()
                .2,
            "repository ID 123"
        );
        let mut session = database::test_session("backoff", "project");
        session.state = SessionState::Running;
        with_project_repo(&mut session, "acme", "fail");
        database::save_session(&session).unwrap();
        let mut state = mj_core::state::State::default();
        state.sessions.insert(session.id.clone(), session);
        let config = GithubWatchConfig {
            api_base: base,
            ..Default::default()
        };
        let host = Arc::new(CountingCredentialHost(AtomicUsize::new(0)));
        let mut retries = HashMap::new();
        for _ in 0..2 {
            poll_cycle_with_backoff(
                host.clone(),
                GithubWatchSnapshot {
                    enabled: true,
                    config: config.clone(),
                    state: state.clone(),
                },
                &CancellationToken::new(),
                &mut retries,
            )
            .await
            .unwrap();
        }
        assert_eq!(failures.load(Ordering::SeqCst), 1);
        assert_eq!(host.0.load(Ordering::SeqCst), 1);
        let key = ("acme".to_string(), "fail".to_string());
        retries.get_mut(&key).unwrap().deadline = Instant::now();
        poll_cycle_with_backoff(
            host.clone(),
            GithubWatchSnapshot {
                enabled: true,
                config: config.clone(),
                state: state.clone(),
            },
            &CancellationToken::new(),
            &mut retries,
        )
        .await
        .unwrap();
        assert_eq!(retries[&key].count, 2);
        assert!(retries[&key].deadline.duration_since(Instant::now()) > Duration::from_secs(119));
        retries.get_mut(&key).unwrap().count = 100;
        retries.get_mut(&key).unwrap().deadline = Instant::now();
        poll_cycle_with_backoff(
            host.clone(),
            GithubWatchSnapshot {
                enabled: true,
                config: config.clone(),
                state: state.clone(),
            },
            &CancellationToken::new(),
            &mut retries,
        )
        .await
        .unwrap();
        assert!(
            retries[&key].deadline.duration_since(Instant::now()) <= Duration::from_secs(15 * 60)
        );
        assert!(retries[&key].deadline.duration_since(Instant::now()) > Duration::from_secs(899));
        let changed = GithubWatchConfig {
            interval_seconds: config.interval_seconds + 1,
            ..config
        };
        poll_cycle_with_backoff(
            host.clone(),
            GithubWatchSnapshot {
                enabled: true,
                config: changed,
                state,
            },
            &CancellationToken::new(),
            &mut retries,
        )
        .await
        .unwrap();
        assert_eq!(failures.load(Ordering::SeqCst), 4);
        assert_eq!(retries[&key].count, 1);
        server.abort();
        other_server.abort();
    }

    #[tokio::test]
    async fn watcher_keyset_recording_keeps_items_moving_between_pages() {
        if !run_isolated_child("watcher_keyset_recording_keeps_items_moving_between_pages") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let cursor = database::github_repo_cursor("acme", "repo").unwrap();
        let start = DateTime::parse_from_rfc3339(&cursor.updated_at).unwrap();
        let fake = FakeGithub::default();
        {
            let mut data = fake.data.lock().await;
            data.items = (1..=201)
                .map(|n| {
                    github_item(
                        n,
                        n,
                        "synthetic",
                        (start + chrono::Duration::seconds(n as i64)).to_rfc3339(),
                        false,
                    )
                })
                .collect();
            data.move_after_feed =
                Some((1, 0, (start + chrono::Duration::seconds(300)).to_rfc3339()));
        }
        let (api, server) = start_fake_github(fake.clone()).await;
        record_repository("acme", "repo", &cursor, &api, &CancellationToken::new())
            .await
            .unwrap();
        let seen = database::load_github_seen_items("acme", "repo").unwrap();
        assert_eq!(seen.len(), 201);
        assert!(
            seen.iter().any(|item| item.number == 101),
            "the moving item's neighbor must not be skipped"
        );
        assert!(
            fake.data
                .lock()
                .await
                .feed_queries
                .iter()
                .all(|query| query["page"] == "1")
        );
        server.abort();
        assert!(server.await.unwrap_err().is_cancelled());
    }

    // Hard-won: 5f5e74082: an inclusive `since` refetched a full page straddling two seconds and stopped.
    #[tokio::test]
    async fn watcher_pages_past_a_full_page_that_straddles_two_seconds() {
        if !run_isolated_child("watcher_pages_past_a_full_page_that_straddles_two_seconds") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let cursor = database::github_repo_cursor("acme", "repo").unwrap();
        let start = DateTime::from_timestamp(
            DateTime::parse_from_rfc3339(&cursor.updated_at)
                .unwrap()
                .timestamp()
                + 1,
            0,
        )
        .unwrap();
        let at = |seconds| {
            (start + chrono::Duration::seconds(seconds)).to_rfc3339_opts(SecondsFormat::Secs, true)
        };
        let fake = FakeGithub::default();
        {
            let mut data = fake.data.lock().await;
            data.items = (1..=200)
                .map(|n| {
                    let mut item = github_item(n, n, "synthetic", at(1), false);
                    item["updated_at"] = json!(if n <= 50 { at(1) } else { at(2) });
                    item
                })
                .collect();
        }
        let (api, server) = start_fake_github(fake.clone()).await;
        record_repository("acme", "repo", &cursor, &api, &CancellationToken::new())
            .await
            .unwrap();
        assert_eq!(
            database::load_github_seen_items("acme", "repo")
                .unwrap()
                .len(),
            200
        );
        assert_eq!(fake.data.lock().await.feed_queries.len(), 3);
        server.abort();
        assert!(server.await.unwrap_err().is_cancelled());
    }

    #[derive(Clone, Copy)]
    enum ReconciliationRecovery {
        OldBacklog,
        LongPause,
        FailedPass,
    }

    async fn check_reconciliation_checkpoint_recovery(scenario: ReconciliationRecovery) {
        let _writer = database::install_isolated_test_writer();
        database::save_session(&database::test_session("creator", "project")).unwrap();
        let now = DateTime::from_timestamp(Utc::now().timestamp(), 0).unwrap();
        let origin = now - chrono::Duration::hours(4);
        let at = |seconds| {
            (origin + chrono::Duration::seconds(seconds)).to_rfc3339_opts(SecondsFormat::Secs, true)
        };
        let (tied_at, moved_at, mut read_at, prefix_count) = match scenario {
            ReconciliationRecovery::OldBacklog => (at(3600), at(14400), now, 0),
            ReconciliationRecovery::LongPause => {
                (at(1), at(2), origin + chrono::Duration::seconds(10802), 0)
            }
            ReconciliationRecovery::FailedPass => {
                (at(5400), at(5401), origin + chrono::Duration::hours(3), 100)
            }
        };
        database::github_repo_cursor("acme", "repo").unwrap();
        database::seed_github_repo_start("acme", "repo", &at(0)).unwrap();
        let cursor = database::github_repo_cursor("acme", "repo").unwrap();
        let item =
            parse_github_item(&github_item(201, 201, "synthetic", tied_at.clone(), false)).unwrap();
        let creator = database::test_session("creator", "project");
        let watch = registration(
            "acme",
            "repo",
            &creator,
            0,
            item,
            database::GithubSubscriptionRole::Creator,
            tied_at.clone(),
            None,
        );
        database::commit_github_watch_registration(watch).unwrap();
        let fake = FakeGithub::default();
        {
            let mut data = fake.data.lock().await;
            // Distinct prefix times let the failing pass commit a useful checkpoint
            // before the timestamp tie containing the skipped item.
            data.items = (0..prefix_count)
                .map(|n| {
                    github_item(
                        1000 + n as u64,
                        1000 + n as u64,
                        "prefix",
                        at(3600 + n as i64),
                        false,
                    )
                })
                .collect();
            data.items
                .extend((1..=401).map(|n| github_item(n, n, "synthetic", tied_at.clone(), false)));
            // Moves land after the tie's second and fourth offset pages. Without a
            // prefix, the first request jumps to the tie and the second rereads it.
            let request_offset = if prefix_count == 0 { 1 } else { 2 };
            data.bulk_moves_after_feed = vec![
                (2 + request_offset, vec![prefix_count], moved_at.clone()),
                (
                    4 + request_offset,
                    (prefix_count + 1..prefix_count + 101).collect(),
                    moved_at.clone(),
                ),
            ];
            data.observed_at = Some((read_at + chrono::Duration::seconds(30)).to_rfc3339());
            data.timelines.insert(201, vec![json!({"event":"commented","id":201,"created_at":tied_at,"user":{"login":"other"},"body":"recovered activity"})]);
        }
        let (api, server) = start_fake_github(fake.clone()).await;
        let stop = CancellationToken::new();
        record_repository("acme", "repo", &cursor, &api, &stop)
            .await
            .unwrap();
        let seen = database::load_github_seen_items("acme", "repo").unwrap();
        assert_eq!(seen.len(), prefix_count + 400);
        assert!(!seen.iter().any(|item| item.number == 201));
        poll_repository_timelines("acme", "repo", &api, &stop, Arc::new(BTreeMap::new()))
            .await
            .unwrap();
        assert!(fake.data.lock().await.timeline_requests.is_empty());
        let main_cursor = database::github_repo_cursor("acme", "repo").unwrap();
        assert_eq!(main_cursor.updated_at, moved_at);
        assert_eq!(main_cursor.reconciled_through, at(0));
        if matches!(scenario, ReconciliationRecovery::FailedPass) {
            let requests = fake.data.lock().await.feed_queries.len();
            fake.data.lock().await.fail_feed_request = Some(requests + 2);
            let error = reconcile_repository("acme", "repo", &api, &stop, read_at)
                .await
                .unwrap_err();
            assert!(format!("{error:#}").contains("503"), "{error:#}");
            let interrupted = database::github_repo_cursor("acme", "repo").unwrap();
            assert_eq!(interrupted.updated_at, moved_at);
            assert_eq!(interrupted.reconciled_through, at(3699));
            assert!(
                !database::load_github_seen_items("acme", "repo")
                    .unwrap()
                    .iter()
                    .any(|item| item.number == 201)
            );
            let requests = fake.data.lock().await.feed_queries.len();
            fake.data.lock().await.fail_feed_request = None;
            reconcile_repository(
                "acme",
                "repo",
                &api,
                &stop,
                read_at + chrono::Duration::seconds(3599),
            )
            .await
            .unwrap();
            assert_eq!(fake.data.lock().await.feed_queries.len(), requests);
            assert_eq!(
                database::github_repo_cursor("acme", "repo")
                    .unwrap()
                    .reconciled_through,
                interrupted.reconciled_through
            );
            read_at += chrono::Duration::hours(1);
            reconcile_repository("acme", "repo", &api, &stop, read_at)
                .await
                .unwrap();
            assert_eq!(
                fake.data.lock().await.feed_queries[requests]["since"],
                overlap_timestamp(&interrupted.reconciled_through)
            );
        } else {
            // A new reader and a much later clock model catch-up or process restart.
            reconcile_repository("acme", "repo", &api, &stop, read_at)
                .await
                .unwrap();
        }
        let seen = database::load_github_seen_items("acme", "repo").unwrap();
        assert_eq!(seen.len(), prefix_count + 401);
        assert!(seen.iter().any(|item| item.number == 201));
        let reconciled = database::github_repo_cursor("acme", "repo").unwrap();
        assert_eq!(reconciled.updated_at, moved_at);
        let expected_through = match scenario {
            ReconciliationRecovery::OldBacklog => at(10800),
            _ => moved_at,
        };
        assert_eq!(
            timestamp_millis(&reconciled.reconciled_through),
            timestamp_millis(&expected_through)
        );
        assert!(!timestamp_precedes(
            &(read_at - chrono::Duration::hours(1)).to_rfc3339(),
            &reconciled.reconciled_through
        ));
        poll_repository_timelines("acme", "repo", &api, &stop, Arc::new(BTreeMap::new()))
            .await
            .unwrap();
        let events = database::pending_mailbox_events(100).unwrap();
        assert_eq!(events.len(), 1);
        assert!(events[0].event_key.contains("#201:comment:201"));
        if matches!(scenario, ReconciliationRecovery::FailedPass) {
            // A full tied page can commit exactly the upper bound before its
            // remaining offset pages fail. Equality must not abandon that tie.
            let requests = fake.data.lock().await.feed_queries.len();
            fake.data.lock().await.fail_feed_request = Some(requests + 2);
            read_at += chrono::Duration::hours(1);
            reconcile_repository("acme", "repo", &api, &stop, read_at)
                .await
                .unwrap_err();
            let partial_tie = database::github_repo_cursor("acme", "repo").unwrap();
            assert_eq!(partial_tie.reconciled_through, partial_tie.updated_at);
            let requests = fake.data.lock().await.feed_queries.len();
            fake.data.lock().await.fail_feed_request = None;
            read_at += chrono::Duration::hours(1);
            reconcile_repository("acme", "repo", &api, &stop, read_at)
                .await
                .unwrap();
            let data = fake.data.lock().await;
            assert!(data.feed_queries.len() >= requests + 2);
            assert_eq!(
                data.feed_queries[requests]["since"],
                overlap_timestamp(&partial_tie.reconciled_through)
            );
        }
        server.abort();
        assert!(server.await.unwrap_err().is_cancelled());
    }

    // Hard-won: review f2c1683: a catch-up tie was already older than the trailing window.
    #[tokio::test]
    async fn watcher_reconciliation_recovers_skips_in_three_hour_old_backlog() {
        if run_isolated_child("watcher_reconciliation_recovers_skips_in_three_hour_old_backlog") {
            check_reconciliation_checkpoint_recovery(ReconciliationRecovery::OldBacklog).await;
        }
    }

    // Hard-won: review f2c1683: a skipped item aged out while the repository was paused.
    #[tokio::test]
    async fn watcher_reconciliation_recovers_skips_after_a_three_hour_pause() {
        if run_isolated_child("watcher_reconciliation_recovers_skips_after_a_three_hour_pause") {
            check_reconciliation_checkpoint_recovery(ReconciliationRecovery::LongPause).await;
        }
    }

    // Hard-won: review f2c1683: a failed pass lost the next hour's recovery opportunity.
    #[tokio::test]
    async fn watcher_reconciliation_resumes_failed_pass_from_durable_checkpoint() {
        if run_isolated_child("watcher_reconciliation_resumes_failed_pass_from_durable_checkpoint")
        {
            check_reconciliation_checkpoint_recovery(ReconciliationRecovery::FailedPass).await;
        }
    }

    fn github_item(
        id: u64,
        number: u64,
        title: &str,
        created_at: String,
        pull_request: bool,
    ) -> Value {
        let mut item = json!({
            "id": id,
            "number": number,
            "title": title,
            "repository": {"full_name": "acme/repo"},
            "body": "item body",
            "user": {"login": "author"},
            "html_url": format!("https://github.com/acme/repo/issues/{number}"),
            "created_at": created_at,
            "updated_at": created_at
        });
        if pull_request {
            item["pull_request"] = json!({"url": "https://api.github.com/repos/acme/repo/pulls/3"});
            item["html_url"] = json!(format!("https://github.com/acme/repo/pull/{number}"));
        }
        item
    }

    struct SubscribeHost {
        state: mj_core::state::State,
        config: GithubWatchConfig,
        enabled: bool,
    }
    impl GithubWatchHost for SubscribeHost {
        fn github_watch_snapshot(&self) -> GithubWatchSnapshot {
            GithubWatchSnapshot {
                enabled: self.enabled,
                config: self.config.clone(),
                state: self.state.clone(),
            }
        }
        fn github_events_enabled(&self) -> bool {
            self.enabled
        }
        async fn github_token_for_session(&self, _: &str) -> Result<Option<String>> {
            Ok(Some("test-token".into()))
        }
        async fn github_token_for_repository(
            &self,
            _: &str,
            _: &str,
            _: &str,
        ) -> Result<Option<String>> {
            Ok(Some("test-token".into()))
        }
    }

    #[tokio::test]
    async fn subscribe_hydrates_and_registers_without_demoting_creator() {
        if !run_isolated_child("subscribe_hydrates_and_registers_without_demoting_creator") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let mut session = database::test_session("subscribe", "project");
        with_project_repo(&mut session, "acme", "repo");
        database::save_session(&session).unwrap();
        let fake = FakeGithub::default();
        fake.data.lock().await.items.push(github_item(
            42,
            42,
            "PR",
            "2020-01-01T00:00:00Z".into(),
            true,
        ));
        fake.data.lock().await.items.push(github_item(
            43,
            43,
            "Issue",
            "2020-01-01T00:00:00Z".into(),
            false,
        ));
        let (api, server) = start_fake_github(fake.clone()).await;
        let mut state = mj_core::state::State::default();
        state.sessions.insert(session.id.clone(), session.clone());
        let config = GithubWatchConfig {
            api_base: api.base.clone(),
            ..Default::default()
        };
        let host = Arc::new(SubscribeHost {
            state: state.clone(),
            config: config.clone(),
            enabled: true,
        });
        for target in [
            "https://github.com/Acme/Repo/pull/42",
            "https://github.com/Acme/Repo/pull/42/files",
            "https://github.com/Acme/Repo/pull/42#issuecomment-99",
            "https://github.com/Acme/Repo/pull/42/",
            "Acme/Repo#42",
            "#42",
            "42",
        ] {
            let result = subscribe_session(&host, &session.id, target).await.unwrap();
            assert_eq!(
                (
                    &result.owner[..],
                    &result.repo[..],
                    result.number,
                    &result.kind[..]
                ),
                ("acme", "repo", 42, "pull_request")
            );
            assert!(result.subscribed_at.as_str() >= "2020-01-01T00:00:00Z");
        }
        assert!(
            subscribe_session(
                &host,
                &session.id,
                "https://github.com/Acme/Repo/pull/42 extra"
            )
            .await
            .is_err()
        );
        assert_eq!(
            subscribe_session(&host, &session.id, "acme/repo#43")
                .await
                .unwrap()
                .kind,
            "issue"
        );
        let watches = database::load_github_watches("acme", "repo").unwrap();
        assert!(watches[0].recorded_updated_at.is_some());
        let subs = database::load_github_watch_subscriptions("acme", "repo", 42).unwrap();
        assert_eq!(subs[0].role, database::GithubSubscriptionRole::Participant);
        {
            let mut data = fake.data.lock().await;
            data.timelines.insert(42, vec![
                json!({"event":"commented","id":1,"created_at":"2020-01-02T00:00:00Z","user":{"login":"other"},"body":"old"}),
                json!({"event":"commented","id":2,"created_at":"2090-01-01T00:00:00Z","user":{"login":"other"},"body":"new"}),
                json!({"event":"closed","id":3,"created_at":"2090-01-01T00:00:01Z","actor":{"login":"other"}}),
            ]);
            data.pulls
                .insert(42, json!({"merged_at":"2090-01-01T00:00:01Z"}));
            data.observed_at = Some("2090-01-01T00:00:02Z".into());
        }
        let mut seen = database::load_github_seen_item("acme", "repo", 42)
            .unwrap()
            .unwrap();
        seen.updated_at = "2090-01-01T00:00:01Z".into();
        database::upsert_github_seen_item("acme".into(), "repo".into(), seen).unwrap();
        poll_repository_timelines(
            "acme",
            "repo",
            &api,
            &CancellationToken::new(),
            Arc::new(BTreeMap::new()),
        )
        .await
        .unwrap();
        let events = database::pending_mailbox_events(100).unwrap();
        assert_eq!(events.len(), 2);
        assert!(
            events
                .iter()
                .any(|event| event.event_key.contains("comment:2"))
        );
        assert!(
            events
                .iter()
                .any(|event| event.event_json.contains("merged"))
        );
        assert!(
            !events
                .iter()
                .any(|event| event.event_key.contains("comment:1"))
        );
        let clear = database::load_session_clear_state(&session.id)
            .unwrap()
            .unwrap();
        let item = database::load_github_seen_item("acme", "repo", 42)
            .unwrap()
            .unwrap();
        let reg = registration(
            "acme",
            "repo",
            &session,
            clear.clear_ordinal,
            item,
            database::GithubSubscriptionRole::Creator,
            "2020-01-01T00:00:00Z".into(),
            None,
        );
        assert!(database::commit_github_watch_registration(reg).unwrap());
        subscribe_session(&host, &session.id, "#42").await.unwrap();
        assert_eq!(
            database::load_github_watch_subscriptions("acme", "repo", 42).unwrap()[0].role,
            database::GithubSubscriptionRole::Creator
        );
        assert!(
            subscribe_session(&host, &session.id, "garbage #42 extra")
                .await
                .is_err()
        );
        assert!(
            subscribe_session(&host, &session.id, "acme/repo#999")
                .await
                .unwrap_err()
                .to_string()
                .contains("not found or is not accessible")
        );
        assert!(
            database::load_github_watch_subscriptions("acme", "repo", 999)
                .unwrap()
                .is_empty()
        );
        let mut ambiguous_state = state.clone();
        ambiguous_state
            .sessions
            .get_mut(&session.id)
            .unwrap()
            .project = None;
        let ambiguous = Arc::new(SubscribeHost {
            state: ambiguous_state,
            config: config.clone(),
            enabled: true,
        });
        assert!(
            subscribe_session(&ambiguous, &session.id, "#42")
                .await
                .unwrap_err()
                .to_string()
                .contains("owner/repo#number")
        );
        assert!(
            subscribe_session(&host, &session.id, "acme/repo#42 acme/repo#43")
                .await
                .is_err()
        );
        let mut child_state = state.clone();
        child_state.subagents.insert(session.id.clone(), serde_json::from_value(json!({"kind":"worker", "child_session_id":session.id, "parent_session_id":"parent", "task_name":"task", "profile_id":"profile", "working_directory":"", "request_key":"key", "created_at":"2020-01-01T00:00:00Z"})).unwrap());
        let child = Arc::new(SubscribeHost {
            state: child_state,
            config: config.clone(),
            enabled: true,
        });
        assert!(
            subscribe_session(&child, &session.id, "42")
                .await
                .unwrap_err()
                .to_string()
                .contains("subagents")
        );
        let disabled = Arc::new(SubscribeHost {
            state: state.clone(),
            config: config.clone(),
            enabled: false,
        });
        assert!(
            subscribe_session(&disabled, &session.id, "42")
                .await
                .is_err()
        );
        state
            .sessions
            .get_mut(&session.id)
            .unwrap()
            .no_github_events = true;
        let opted_out = Arc::new(SubscribeHost {
            state,
            config,
            enabled: true,
        });
        assert!(
            subscribe_session(&opted_out, &session.id, "42")
                .await
                .is_err()
        );
        server.abort();
    }

    struct SessionCredentialHost {
        state: mj_core::state::State,
        config: GithubWatchConfig,
        session_token: Option<String>,
        session_calls: Arc<AtomicUsize>,
    }
    impl GithubWatchHost for SessionCredentialHost {
        fn github_watch_snapshot(&self) -> GithubWatchSnapshot {
            GithubWatchSnapshot {
                enabled: true,
                config: self.config.clone(),
                state: self.state.clone(),
            }
        }
        fn github_events_enabled(&self) -> bool {
            true
        }
        async fn github_token_for_session(&self, _: &str) -> Result<Option<String>> {
            self.session_calls.fetch_add(1, Ordering::SeqCst);
            Ok(self.session_token.clone())
        }
        async fn github_token_for_repository(
            &self,
            _: &str,
            _: &str,
            _: &str,
        ) -> Result<Option<String>> {
            Ok(Some("repo-secret".into()))
        }
    }

    #[tokio::test]
    async fn subscribe_uses_session_credentials_and_falls_back_only_for_public_items() {
        if !run_isolated_child(
            "subscribe_uses_session_credentials_and_falls_back_only_for_public_items",
        ) {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let requests = Arc::new(tokio::sync::Mutex::new(
            Vec::<(String, Option<String>)>::new(),
        ));
        let seen = requests.clone();
        let updated_at = Arc::new(tokio::sync::Mutex::new("2020-01-01T00:00:00Z".to_owned()));
        let item_updated = updated_at.clone();
        let app = Router::new()
            .route(
                "/repos/{owner}/{repo}/issues/{number}",
                get(
                    move |Path((_, repo, number)): Path<(String, String, u64)>,
                          headers: HeaderMap| {
                        let seen = seen.clone();
                        let item_updated = item_updated.clone();
                        async move {
                            let auth = headers
                                .get(header::AUTHORIZATION)
                                .and_then(|value| value.to_str().ok())
                                .map(str::to_owned);
                            seen.lock().await.push((repo.clone(), auth.clone()));
                            let updated = item_updated.lock().await.clone();
                            match (repo.as_str(), auth.as_deref()) {
                                ("private", Some("Bearer repo-secret")) | ("public", None) => {
                                    let mut item = github_item(
                                        number,
                                        number,
                                        "visible",
                                        "2020-01-01T00:00:00Z".into(),
                                        false,
                                    );
                                    item["updated_at"] = json!(updated);
                                    Json(item).into_response()
                                }
                                ("public", Some(_)) => StatusCode::FORBIDDEN.into_response(),
                                _ => StatusCode::NOT_FOUND.into_response(),
                            }
                        }
                    },
                ),
            )
            .route(
                "/repos/{owner}/{repo}/issues/{number}/timeline",
                get(
                    move |Path((_, repo, _)): Path<(String, String, u64)>, headers: HeaderMap| async move {
                        let auth = headers.get(header::AUTHORIZATION);
                        match (repo.as_str(), auth) {
                            ("public", None) => Json(json!([{
                                "event": "commented",
                                "id": 777,
                                "actor": {"login": "bob"},
                                "body": "public follow-up",
                                "created_at": "2099-01-01T00:00:00Z",
                                "html_url": "https://github.com/acme/public/issues/12#issuecomment-777"
                            }]))
                            .into_response(),
                            ("public", Some(_)) => StatusCode::FORBIDDEN.into_response(),
                            _ => StatusCode::NOT_FOUND.into_response(),
                        }
                    },
                ),
            );
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        let server =
            mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });
        for (id, disabled) in [("no-credentials", true), ("scoped-token", false)] {
            let mut session = database::test_session(id, "project");
            session.no_github_credentials = disabled;
            database::save_session(&session).unwrap();
            let mut state = mj_core::state::State::default();
            state.sessions.insert(id.into(), session);
            let calls = Arc::new(AtomicUsize::new(0));
            let host = Arc::new(SessionCredentialHost {
                state,
                config: GithubWatchConfig {
                    api_base: base.clone(),
                    ..Default::default()
                },
                session_token: Some("wrong-scope".into()),
                session_calls: calls.clone(),
            });
            let error = subscribe_session(&host, id, "acme/private#11")
                .await
                .unwrap_err();
            assert!(
                error.to_string().contains(
                    "not found or is not accessible with this session's GitHub credentials"
                )
            );
            assert!(
                database::load_github_watch_subscriptions("acme", "private", 11)
                    .unwrap()
                    .is_empty()
            );
            assert_eq!(
                subscribe_session(&host, id, "acme/public#12")
                    .await
                    .unwrap()
                    .number,
                12
            );
            assert_eq!(calls.load(Ordering::SeqCst), if disabled { 0 } else { 2 });
        }
        let requests = requests.lock().await;
        assert!(
            !requests
                .iter()
                .any(|(_, token)| token.as_deref() == Some("Bearer repo-secret"))
        );
        assert!(
            requests
                .iter()
                .any(|(repo, token)| repo == "public" && token.is_none())
        );
        assert!(requests.iter().any(
            |(repo, token)| repo == "public" && token.as_deref() == Some("Bearer wrong-scope")
        ));
        drop(requests);
        // Subsequent watch polling uses repository credentials; when that token
        // is rejected on a public repo, polling must fall back anonymously so
        // notifications still arrive.
        *updated_at.lock().await = "2099-01-01T00:00:00Z".into();
        let mut poll_state = mj_core::state::State::default();
        let mut live = database::test_session("scoped-token", "project");
        live.state = SessionState::Running;
        poll_state.sessions.insert(live.id.clone(), live);
        let poll_host = Arc::new(SessionCredentialHost {
            state: poll_state.clone(),
            config: GithubWatchConfig {
                api_base: base.clone(),
                ..Default::default()
            },
            session_token: Some("wrong-scope".into()),
            session_calls: Arc::new(AtomicUsize::new(0)),
        });
        poll_cycle(
            poll_host.clone(),
            poll_host.github_watch_snapshot(),
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        let outbox = database::pending_mailbox_events(100).unwrap();
        assert!(outbox.iter().any(|entry| {
            entry.target_session_id == "scoped-token" && entry.event_key.contains("777")
        }));
        // Durable request timestamps are preserved across daemon handoff replay.
        let replayed = subscribe_session_at(
            &poll_host,
            "scoped-token",
            "acme/public#12",
            Some(1_700_000_000_999),
        )
        .await
        .unwrap();
        assert_eq!(replayed.subscribed_at, "2023-11-14T22:13:20Z");
        server.abort();
    }

    struct TestHost;
    impl GithubWatchHost for TestHost {
        fn github_watch_snapshot(&self) -> GithubWatchSnapshot {
            GithubWatchSnapshot {
                enabled: true,
                config: GithubWatchConfig::default(),
                state: mj_core::state::State::default(),
            }
        }
        fn github_events_enabled(&self) -> bool {
            true
        }
        async fn github_token_for_session(&self, _: &str) -> Result<Option<String>> {
            Ok(Some("test-token".into()))
        }
        async fn github_token_for_repository(
            &self,
            _: &str,
            _: &str,
            _: &str,
        ) -> Result<Option<String>> {
            Ok(Some("test-token".into()))
        }
    }

    #[derive(Default)]
    struct ScopedHost(std::sync::Mutex<Vec<(String, String)>>);
    impl GithubWatchHost for ScopedHost {
        fn github_watch_snapshot(&self) -> GithubWatchSnapshot {
            TestHost.github_watch_snapshot()
        }
        fn github_events_enabled(&self) -> bool {
            true
        }
        async fn github_token_for_session(&self, _: &str) -> Result<Option<String>> {
            Ok(Some("test-token".into()))
        }
        async fn github_token_for_repository(
            &self,
            owner: &str,
            repo: &str,
            _: &str,
        ) -> Result<Option<String>> {
            self.0.lock().unwrap().push((owner.into(), repo.into()));
            Ok(Some(
                if (owner, repo) == ("acme", "backend") {
                    "test-token"
                } else {
                    "wrong-token"
                }
                .into(),
            ))
        }
    }

    fn save_tool(session_id: &str, command: &str, output: &str, status: &str) {
        save_tool_at(session_id, command, output, status, 1_767_225_601_000);
    }

    fn save_tool_at(
        session_id: &str,
        command: &str,
        output: &str,
        status: &str,
        completed_at: i64,
    ) {
        use mj_core::state::{
            MaterializedExecutionState, MaterializedSession, TranscriptBody, TranscriptItem,
        };
        let tool = TranscriptItem {
            stable_id: "tool:1".into(), position: 1, latest_content_event_ordinal: None,
            created_at_ms: 1_767_225_600_000, last_changed_at_ms: completed_at,
            body: TranscriptBody::Tool {
                call: json!({"toolCallId":"call-1", "title":"Run command", "kind":"execute", "status":status, "rawInput":{"command":command}}).into(),
                terminal_outputs: vec![mj_core::transcript::TerminalOutputRecord { terminal_id: "call-1".into(), output: output.into(), truncated: false, exit_code: Some(0), signal: None }],
                terminal_refs: vec![], presentation: None,
            },
        };
        database::save_materialized_session(&MaterializedSession {
            session_id: session_id.into(),
            applied_event_ordinal: 1,
            applied_event_digest: "1".repeat(64),
            last_activity_at_ms: Some(tool.last_changed_at_ms),
            execution: MaterializedExecutionState::Idle,
            session_title: None,
            configuration: Default::default(),
            transcript: vec![Arc::new(tool)],
            queued_prompts: vec![],
            pending_elicitations: vec![],
            active_turn: None,
            last_turn_outcome: None,
            last_command_result: None,
        })
        .unwrap();
    }

    #[tokio::test]
    async fn worker_actions_register_owner_on_existing_and_created_items() {
        if !run_isolated_child("worker_actions_register_owner_on_existing_and_created_items") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let owner = database::test_session("owner", "project");
        database::save_session(&owner).unwrap();
        let host = Arc::new(TestHost);
        for (actor_id, command, number, role, has_output) in [
            (
                "worker-pr-create",
                "gh pr create -R acme/repo",
                10,
                database::GithubSubscriptionRole::Creator,
                true,
            ),
            (
                "worker-issue-comment",
                "gh issue comment 11 -R acme/repo --body hello",
                11,
                database::GithubSubscriptionRole::Participant,
                true,
            ),
            (
                "worker-issue-create",
                "gh issue create -R acme/repo",
                12,
                database::GithubSubscriptionRole::Creator,
                true,
            ),
            (
                "worker-api-create",
                "gh api repos/acme/repo/issues -f title=hello",
                13,
                database::GithubSubscriptionRole::Creator,
                true,
            ),
            (
                "worker-review",
                "gh pr review 14 -R acme/repo --approve",
                14,
                database::GithubSubscriptionRole::Participant,
                false,
            ),
            (
                "worker-api-comment",
                "gh api repos/acme/repo/issues/15/comments -f body=hello",
                15,
                database::GithubSubscriptionRole::Participant,
                false,
            ),
            (
                "worker-pr-comment",
                "gh pr comment 16 -R acme/repo --body hello",
                16,
                database::GithubSubscriptionRole::Participant,
                false,
            ),
        ] {
            let actor = database::test_session(actor_id, "project");
            database::save_session(&actor).unwrap();
            let pull_request = command.starts_with("gh pr ");
            let path = if pull_request { "pull" } else { "issues" };
            let url = format!("https://github.com/acme/repo/{path}/{number}");
            save_tool(
                actor_id,
                command,
                if has_output { &url } else { "" },
                "completed",
            );
            let item = parse_github_item(&github_item(
                number,
                number,
                "item",
                "2025-12-01T00:00:00Z".into(),
                pull_request,
            ))
            .unwrap();
            database::upsert_github_seen_item("acme".into(), "repo".into(), item).unwrap();
            scan_actor(
                &host,
                &GithubWatchConfig::default(),
                PollControl::always_enabled(),
                &actor,
                &owner,
            )
            .await
            .unwrap();
            let subscribers =
                database::load_github_watch_subscriptions("acme", "repo", number as i64).unwrap();
            assert_eq!(subscribers.len(), 1);
            assert_eq!(subscribers[0].session_id, "owner");
            assert_eq!(subscribers[0].role, role);
        }
    }

    #[tokio::test]
    async fn opaque_script_output_registers_matching_feed_creation() {
        if !run_isolated_child("opaque_script_output_registers_matching_feed_creation") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let session = database::test_session("opaque-create", "project");
        database::save_session(&session).unwrap();
        save_tool(
            &session.id,
            "python open.py",
            "https://github.com/acme/repo/issues/20",
            "completed",
        );
        let mut item = parse_github_item(&github_item(
            20,
            20,
            "item",
            "2026-01-01T00:00:00Z".into(),
            false,
        ))
        .unwrap();
        item.author = "watcher-bot".into();
        let fake = FakeGithub::default();
        let mut response = github_item(20, 20, "item", "2026-01-01T00:00:00Z".into(), false);
        response["user"]["login"] = json!(item.author);
        fake.data.lock().await.items.push(response);
        let (api, server) = start_fake_github(fake.clone()).await;
        let config = GithubWatchConfig {
            api_base: api.base.clone(),
            ..Default::default()
        };
        scan_actor(
            &Arc::new(TestHost),
            &config,
            PollControl::always_enabled(),
            &session,
            &session,
        )
        .await
        .unwrap();
        let subscriptions = database::load_github_watch_subscriptions("acme", "repo", 20).unwrap();
        assert_eq!(subscriptions.len(), 1);
        assert_eq!(
            subscriptions[0].role,
            database::GithubSubscriptionRole::Creator
        );
        assert_eq!(fake.data.lock().await.item_requests, vec![20]);
        let bogus = database::test_session("opaque-bogus", "project");
        database::save_session(&bogus).unwrap();
        save_tool(
            &bogus.id,
            "python open.py",
            "https://github.com/acme/repo/issues/999",
            "completed",
        );
        scan_actor(
            &Arc::new(TestHost),
            &config,
            PollControl::always_enabled(),
            &bogus,
            &bogus,
        )
        .await
        .unwrap();
        assert!(
            database::load_github_session_tool_batch(&bogus.id)
                .unwrap()
                .is_none()
        );
        server.abort();
    }

    #[tokio::test]
    async fn unsettled_tool_is_retried_after_it_settles() {
        if !run_isolated_child("unsettled_tool_is_retried_after_it_settles") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let session = database::test_session("settling", "project");
        database::save_session(&session).unwrap();
        let item = parse_github_item(&github_item(
            10,
            10,
            "item",
            "2025-12-01T00:00:00Z".into(),
            true,
        ))
        .unwrap();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item).unwrap();
        let command = "gh pr create -R acme/repo";
        let url = "https://github.com/acme/repo/pull/10";
        let host = Arc::new(TestHost);
        save_tool(&session.id, command, url, "in_progress");
        scan_actor(
            &host,
            &GithubWatchConfig::default(),
            PollControl::always_enabled(),
            &session,
            &session,
        )
        .await
        .unwrap();
        assert!(
            database::load_github_watch_subscriptions("acme", "repo", 10)
                .unwrap()
                .is_empty()
        );
        save_tool(&session.id, command, url, "completed");
        scan_actor(
            &host,
            &GithubWatchConfig::default(),
            PollControl::always_enabled(),
            &session,
            &session,
        )
        .await
        .unwrap();
        assert_eq!(
            database::load_github_watch_subscriptions("acme", "repo", 10)
                .unwrap()
                .len(),
            1
        );
    }

    // Hard-won: a worker's unsettled tool can post before its owner is notified.
    #[tokio::test]
    async fn unsettled_worker_defers_only_possible_echo_until_next_poll() {
        if !run_isolated_child("unsettled_worker_defers_only_possible_echo_until_next_poll") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let owner = database::test_session("owner", "project");
        let mut worker = database::test_session("worker", "project");
        worker.state = SessionState::Running;
        database::save_session(&owner).unwrap();
        database::save_session(&worker).unwrap();
        let mut item = parse_github_item(&github_item(
            10,
            10,
            "item",
            "2025-12-01T00:00:00Z".into(),
            true,
        ))
        .unwrap();
        item.updated_at = "2026-01-01T00:00:03Z".into();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item.clone()).unwrap();
        database::commit_github_watch_registration(registration(
            "acme",
            "repo",
            &owner,
            0,
            item.clone(),
            database::GithubSubscriptionRole::Creator,
            item.created_at.clone(),
            None,
        ))
        .unwrap();
        let command = "gh pr comment 10 -R acme/repo --body hello";
        save_tool(&worker.id, command, "", "in_progress");
        let fake = FakeGithub::default();
        {
            let mut data = fake.data.lock().await;
            data.timelines.insert(10, vec![
                json!({"event":"commented", "id":555, "created_at":"2026-01-01T00:00:02Z", "user":{"login":"watcher-bot"}, "body":"own"}),
                json!({"event":"commented", "id":556, "created_at":"2026-01-01T00:00:03Z", "user":{"login":"alice"}, "body":"reply"}),
            ]);
        }
        let (api, server) = start_fake_github(fake).await;
        let config = GithubWatchConfig {
            api_base: api.base.clone(),
            ..Default::default()
        };
        let mut state = mj_core::state::State::default();
        state.sessions.insert(owner.id.clone(), owner.clone());
        state.sessions.insert(worker.id.clone(), worker.clone());
        state.subagents.insert(
            worker.id.clone(),
            serde_json::from_value(json!({
                "kind":"worker", "child_session_id":worker.id, "parent_session_id":owner.id,
                "task_name":"task", "profile_id":"profile", "working_directory":"/tmp",
                "request_key":"worker", "created_at":"2026-01-01T00:00:00Z", "supervisor":false
            }))
            .unwrap(),
        );
        let snapshot = GithubWatchSnapshot {
            enabled: true,
            config,
            state,
        };
        let before = database::load_github_watches("acme", "repo")
            .unwrap()
            .remove(0);
        poll_cycle(
            Arc::new(TestHost),
            GithubWatchSnapshot {
                enabled: true,
                config: snapshot.config.clone(),
                state: snapshot.state.clone(),
            },
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        let rows = database::pending_mailbox_events(100).unwrap();
        assert_eq!(rows.len(), 1);
        assert!(rows[0].event_key.contains("comment:556"));
        let after = database::load_github_watches("acme", "repo")
            .unwrap()
            .remove(0);
        assert_eq!(after.timeline_at, before.timeline_at);
        assert_eq!(after.processed_at, before.processed_at);
        save_tool_at(
            &worker.id,
            command,
            "https://github.com/acme/repo/pull/10#issuecomment-555",
            "completed",
            1_767_225_604_000,
        );
        poll_cycle(Arc::new(TestHost), snapshot, &CancellationToken::new())
            .await
            .unwrap();
        let rows = database::pending_mailbox_events(100).unwrap();
        assert_eq!(rows.len(), 1);
        assert!(rows[0].event_key.contains("comment:556"));
        let after = database::load_github_watches("acme", "repo")
            .unwrap()
            .remove(0);
        assert_ne!(after.timeline_at, before.timeline_at);
        server.abort();
    }

    fn with_project_repo(session: &mut SessionRecord, owner: &str, repo: &str) {
        use mj_core::config::ProjectBundle;
        use mj_core::repository::ProjectBundleSnapshot;
        session.project = Some(Arc::new(ProjectBundleSnapshot {
            bundle: ProjectBundle {
                primary_repo: "primary".into(),
                repositories: vec![mj_core::config::ProjectRepository {
                    id: "primary".into(),
                    github: Some(format!("{owner}/{repo}")),
                    destination: "primary".into(),
                    ..Default::default()
                }],
            },
            identities: BTreeMap::from([(
                "primary".into(),
                RepositoryIdentity::Github(owner.into(), repo.into()),
            )]),
            network_sources: BTreeMap::new(),
            plain_directories: BTreeSet::new(),
        }));
    }

    #[tokio::test]
    async fn stopped_session_watches_are_not_polled() {
        if !run_isolated_child("stopped_session_watches_are_not_polled") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let mut session = database::test_session("stopped", "project");
        with_project_repo(&mut session, "acme", "stopped");
        database::save_session(&session).unwrap();
        let item = parse_github_item(&github_item(
            42,
            42,
            "stopped issue",
            "2026-01-01T00:00:00Z".into(),
            false,
        ))
        .unwrap();
        database::upsert_github_seen_item("acme".into(), "stopped".into(), item.clone()).unwrap();
        database::commit_github_watch_registration(registration(
            "acme",
            "stopped",
            &session,
            0,
            item.clone(),
            database::GithubSubscriptionRole::Creator,
            item.created_at.clone(),
            None,
        ))
        .unwrap();
        let fake = FakeGithub::default();
        let (api, server) = start_fake_github(fake.clone()).await;
        let config = GithubWatchConfig {
            api_base: api.base.clone(),
            ..GithubWatchConfig::default()
        };
        let mut state = mj_core::state::State::default();
        state.sessions.insert(session.id.clone(), session);
        poll_cycle(
            Arc::new(TestHost),
            GithubWatchSnapshot {
                enabled: true,
                config,
                state,
            },
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        let data = fake.data.lock().await;
        assert!(
            data.item_requests.is_empty(),
            "polled stopped-session items: {:?}",
            data.item_requests
        );
        assert!(
            data.timeline_requests.is_empty(),
            "polled stopped-session timelines: {:?}",
            data.timeline_requests
        );
        assert!(
            data.feed_queries.is_empty(),
            "polled stopped-session feed: {:?}",
            data.feed_queries
        );
        drop(data);
        server.abort();
    }

    #[tokio::test]
    async fn cross_repo_comment_hydrates_only_the_item_and_delivers_replies() {
        if !run_isolated_child("cross_repo_comment_hydrates_only_the_item_and_delivers_replies") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let mut session = database::test_session("cross-repo", "project");
        session.state = SessionState::Running;
        database::save_session(&session).unwrap();
        save_tool(
            &session.id,
            "gh issue comment 77 -R acme/backend --body hello",
            "",
            "completed",
        );
        let fake = FakeGithub::default();
        {
            let mut data = fake.data.lock().await;
            let mut item = github_item(77, 77, "old issue", "2025-01-01T00:00:00Z".into(), false);
            item["updated_at"] = json!("2026-01-02T00:00:00Z");
            data.items.push(item);
            data.timelines.insert(77, vec![json!({"event":"commented", "id":88, "created_at":"2026-01-02T00:00:00Z", "user":{"login":"other"}, "body":"reply"})]);
        }
        let (api, server) = start_fake_github(fake.clone()).await;
        let config = GithubWatchConfig {
            api_base: api.base.clone(),
            ..GithubWatchConfig::default()
        };
        let host = Arc::new(ScopedHost::default());
        scan_actor(
            &host,
            &config,
            PollControl::always_enabled(),
            &session,
            &session,
        )
        .await
        .unwrap();
        let mut state = mj_core::state::State::default();
        state.sessions.insert(session.id.clone(), session);
        poll_cycle(
            host.clone(),
            GithubWatchSnapshot {
                enabled: true,
                config,
                state,
            },
            &CancellationToken::new(),
        )
        .await
        .unwrap();
        let data = fake.data.lock().await;
        assert_eq!(data.item_requests, vec![77, 77]);
        assert!(data.feed_queries.is_empty());
        assert_eq!(data.timeline_requests, vec![77]);
        drop(data);
        assert_eq!(database::pending_mailbox_events(100).unwrap().len(), 1);
        let calls = host.0.lock().unwrap();
        assert!(
            calls
                .iter()
                .filter(|(o, r)| o == "acme" && r == "backend")
                .count()
                >= 2
        );
        server.abort();
    }

    #[tokio::test]
    async fn subscriber_receives_other_owners_exact_action_during_own_turn() {
        if !run_isolated_child("subscriber_receives_other_owners_exact_action_during_own_turn") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let a = database::test_session("creator-a", "project");
        let b = database::test_session("participant-b", "project");
        let worker = database::test_session("worker-a", "project");
        for session in [&a, &b, &worker] {
            database::save_session(session).unwrap();
        }
        let mut item = parse_github_item(&github_item(
            10,
            10,
            "item",
            "2025-12-01T00:00:00Z".into(),
            true,
        ))
        .unwrap();
        item.updated_at = "2026-01-01T00:00:02Z".into();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item.clone()).unwrap();
        database::commit_github_watch_registration(registration(
            "acme",
            "repo",
            &a,
            0,
            item.clone(),
            database::GithubSubscriptionRole::Creator,
            item.created_at.clone(),
            None,
        ))
        .unwrap();
        let host = Arc::new(TestHost);
        save_tool(
            &b.id,
            "gh pr comment 10 -R acme/repo --body hello",
            "https://github.com/acme/repo/pull/10#issuecomment-300",
            "completed",
        );
        scan_actor(
            &host,
            &GithubWatchConfig::default(),
            PollControl::always_enabled(),
            &b,
            &b,
        )
        .await
        .unwrap();
        save_tool(
            &worker.id,
            "gh pr comment 10 -R acme/repo --body hello",
            "https://github.com/acme/repo/pull/10#issuecomment-301",
            "completed",
        );
        scan_actor(
            &host,
            &GithubWatchConfig::default(),
            PollControl::always_enabled(),
            &worker,
            &a,
        )
        .await
        .unwrap();
        database::seed_github_test_turns(&b.id, 1, 2, 1_767_225_600_000).unwrap();
        let fake = FakeGithub::default();
        {
            let mut data = fake.data.lock().await;
            data.timelines.insert(10, vec![
                json!({"event":"commented", "id":100, "created_at":"2025-12-31T23:59:59Z", "user":{"login":"other"}, "body":"history"}),
                json!({"event":"commented", "id":301, "created_at":"2026-01-01T00:00:01Z", "user":{"login":"watcher-bot"}, "body":"a's comment"})
            ]);
        }
        let (api, server) = start_fake_github(fake.clone()).await;
        poll_repository_timelines(
            "acme",
            "repo",
            &api,
            &CancellationToken::new(),
            Arc::new(BTreeMap::new()),
        )
        .await
        .unwrap();
        let rows = database::pending_mailbox_events(100).unwrap();
        assert!(
            !rows
                .iter()
                .any(|r| r.target_session_id == a.id && r.event_key.contains("comment:301"))
        );
        assert!(
            !rows
                .iter()
                .any(|r| r.target_session_id == b.id && r.event_key.contains("comment:100"))
        );
        let row = rows
            .iter()
            .find(|r| r.target_session_id == b.id && r.event_key.contains("comment:301"))
            .unwrap();
        let event: mj_core::mailbox::MailboxEvent = serde_json::from_str(&row.event_json).unwrap();
        assert!(event.wake);
        assert!(matches!(
            event.body,
            MailboxEventBody::GithubComment {
                recipient: mj_core::mailbox::LifecycleRecipient::Interested,
                ..
            }
        ));
        assert_eq!(fake.data.lock().await.comment_queries.len(), 1);
        server.abort();
    }

    // Hard-won: review round 1: replies and same-ID reviews must survive a long comment tool.
    #[tokio::test]
    async fn long_comment_keeps_reply_and_same_id_review() {
        if !run_isolated_child("long_comment_keeps_reply_and_same_id_review") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let session = database::test_session("long-comment", "project");
        database::save_session(&session).unwrap();
        let mut item = parse_github_item(&github_item(
            10,
            10,
            "PR",
            "2025-01-01T00:00:00Z".into(),
            true,
        ))
        .unwrap();
        item.updated_at = "2026-01-01T00:00:10Z".into();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item).unwrap();
        save_tool_at(
            &session.id,
            "gh pr comment 10 -R acme/repo --body hello",
            "https://github.com/acme/repo/pull/10#issuecomment-42",
            "completed",
            1_767_225_630_000,
        );
        scan_actor(
            &Arc::new(TestHost),
            &GithubWatchConfig::default(),
            PollControl::always_enabled(),
            &session,
            &session,
        )
        .await
        .unwrap();
        let fake = FakeGithub::default();
        fake.data.lock().await.timelines.insert(10, vec![
            json!({"event":"commented", "id":42, "created_at":"2026-01-01T00:00:01Z", "user":{"login":"watcher-bot"}, "body":"own"}),
            json!({"event":"commented", "id":43, "created_at":"2026-01-01T00:00:10Z", "user":{"login":"other"}, "body":"reply"}),
            json!({"event":"reviewed", "id":42, "submitted_at":"2026-01-01T00:00:10Z", "user":{"login":"watcher-bot"}, "body":"review", "state":"APPROVED"}),
        ]);
        let (api, server) = start_fake_github(fake).await;
        poll_repository_timelines(
            "acme",
            "repo",
            &api,
            &CancellationToken::new(),
            Arc::new(BTreeMap::new()),
        )
        .await
        .unwrap();
        let rows = database::pending_mailbox_events(100).unwrap();
        assert!(!rows.iter().any(|r| r.event_key.contains("comment:42")));
        assert!(rows.iter().any(|r| r.event_key.contains("comment:43")));
        assert!(rows.iter().any(|r| r.event_key.contains("review:42")));
        server.abort();
    }

    #[tokio::test]
    async fn clear_fences_inflight_registration_and_old_worker_action() {
        use mj_core::state::{TranscriptBody, TranscriptItem};
        use mj_core::storage::{MaterializedSessionMutation, TranscriptMutation};
        if !run_isolated_child("clear_fences_inflight_registration_and_old_worker_action") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let owner = database::test_session("cleared-owner", "project");
        let worker = database::test_session("old-worker", "project");
        database::save_session(&owner).unwrap();
        database::save_session(&worker).unwrap();
        save_tool_at(
            &worker.id,
            "gh issue comment 10 -R acme/repo --body old",
            "https://github.com/acme/repo/issues/10#issuecomment-1",
            "completed",
            1_767_225_630_000,
        );
        let item = parse_github_item(&github_item(
            10,
            10,
            "item",
            "2025-01-01T00:00:00Z".into(),
            false,
        ))
        .unwrap();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item.clone()).unwrap();
        let stale = registration(
            "acme",
            "repo",
            &owner,
            0,
            item.clone(),
            database::GithubSubscriptionRole::Creator,
            item.created_at.clone(),
            None,
        );
        let clear = MaterializedSessionMutation {
            clear_mailbox: true,
            transcript: vec![TranscriptMutation::Upsert(TranscriptItem {
                stable_id: format!("{}clear", mj_core::archive::CONTEXT_BOUNDARY_PREFIX),
                position: 1,
                latest_content_event_ordinal: None,
                created_at_ms: 1_767_225_602_000,
                last_changed_at_ms: 1_767_225_602_000,
                body: TranscriptBody::System {
                    text: "clear".into(),
                },
            })],
            ..Default::default()
        };
        database::apply_projection_event(
            &owner.id,
            database::read_projection_generation(&owner.id).unwrap(),
            1,
            "",
            &"1".repeat(64),
            &clear,
        )
        .unwrap();
        assert!(!database::commit_github_watch_registration(stale).unwrap());
        scan_actor(
            &Arc::new(TestHost),
            &GithubWatchConfig::default(),
            PollControl::always_enabled(),
            &worker,
            &owner,
        )
        .await
        .unwrap();
        assert!(
            database::load_github_watch_subscriptions("acme", "repo", 10)
                .unwrap()
                .is_empty()
        );
    }

    #[tokio::test]
    async fn transient_hydration_failure_keeps_tool_cursor_for_retry() {
        if !run_isolated_child("transient_hydration_failure_keeps_tool_cursor_for_retry") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let session = database::test_session("hydrate-retry", "project");
        database::save_session(&session).unwrap();
        save_tool(
            &session.id,
            "gh issue comment 77 -R acme/repo --body hi",
            "",
            "completed",
        );
        let fake = FakeGithub::default();
        {
            let mut data = fake.data.lock().await;
            data.fail.insert(77);
            data.items.push(github_item(
                77,
                77,
                "old",
                "2025-01-01T00:00:00Z".into(),
                false,
            ));
        }
        let (api, server) = start_fake_github(fake.clone()).await;
        let config = GithubWatchConfig {
            api_base: api.base.clone(),
            ..Default::default()
        };
        let host = Arc::new(TestHost);
        scan_actor(
            &host,
            &config,
            PollControl::always_enabled(),
            &session,
            &session,
        )
        .await
        .unwrap();
        assert!(
            database::load_github_session_tool_batch(&session.id)
                .unwrap()
                .is_some()
        );
        fake.data.lock().await.fail.remove(&77);
        scan_actor(
            &host,
            &config,
            PollControl::always_enabled(),
            &session,
            &session,
        )
        .await
        .unwrap();
        assert_eq!(
            database::load_github_watch_subscriptions("acme", "repo", 77)
                .unwrap()
                .len(),
            1
        );
        server.abort();
    }

    #[tokio::test]
    async fn missing_item_does_not_wedge_scan_and_gone_timeline_does_not_fail() {
        if !run_isolated_child("missing_item_does_not_wedge_scan_and_gone_timeline_does_not_fail") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let session = database::test_session("gone-item", "project");
        database::save_session(&session).unwrap();
        save_tool(
            &session.id,
            "gh issue comment 77 -R acme/repo --body hi",
            "",
            "completed",
        );
        let fake = FakeGithub::default();
        let (api, server) = start_fake_github(fake.clone()).await;
        let config = GithubWatchConfig {
            api_base: api.base.clone(),
            ..Default::default()
        };
        scan_actor(
            &Arc::new(TestHost),
            &config,
            PollControl::always_enabled(),
            &session,
            &session,
        )
        .await
        .unwrap();
        assert!(
            database::load_github_session_tool_batch(&session.id)
                .unwrap()
                .is_none()
        );
        assert!(
            database::load_github_watch_subscriptions("acme", "repo", 77)
                .unwrap()
                .is_empty()
        );
        let mut item = parse_github_item(&github_item(
            78,
            78,
            "gone",
            "2026-01-01T00:00:00Z".into(),
            false,
        ))
        .unwrap();
        item.updated_at = "2026-01-02T00:00:00Z".into();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item.clone()).unwrap();
        database::commit_github_watch_registration(registration(
            "acme",
            "repo",
            &session,
            0,
            item.clone(),
            database::GithubSubscriptionRole::Creator,
            item.created_at.clone(),
            None,
        ))
        .unwrap();
        fake.data.lock().await.gone.insert(78);
        poll_repository_timelines(
            "acme",
            "repo",
            &api,
            &CancellationToken::new(),
            Arc::new(BTreeMap::new()),
        )
        .await
        .unwrap();
        assert!(database::pending_mailbox_events(100).unwrap().is_empty());
        server.abort();
    }

    #[tokio::test]
    async fn disabled_poll_does_not_commit_scanned_tool() {
        if !run_isolated_child("disabled_poll_does_not_commit_scanned_tool") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let session = database::test_session("disabled", "project");
        database::save_session(&session).unwrap();
        save_tool(
            &session.id,
            "gh issue comment 10 -R acme/repo --body hi",
            "",
            "completed",
        );
        let item = parse_github_item(&github_item(
            10,
            10,
            "issue",
            "2025-01-01T00:00:00Z".into(),
            false,
        ))
        .unwrap();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item).unwrap();
        let error = scan_actor(
            &Arc::new(TestHost),
            &GithubWatchConfig::default(),
            PollControl::new(|| false),
            &session,
            &session,
        )
        .await
        .unwrap_err();
        assert!(is_github_events_disabled(&error));
        assert!(
            database::load_github_watch_subscriptions("acme", "repo", 10)
                .unwrap()
                .is_empty()
        );
        assert!(
            database::load_github_session_tool_batch(&session.id)
                .unwrap()
                .is_some()
        );
    }

    // Hard-won: b4476dc76: same-account actions during a session turn were echoed to the actor.
    #[tokio::test]
    async fn own_activity_without_exact_action_uses_turn_window() {
        if !run_isolated_child("own_activity_without_exact_action_uses_turn_window") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let owner = database::test_session("turn-owner", "project");
        database::save_session(&owner).unwrap();
        let mut item = parse_github_item(&github_item(
            10,
            10,
            "issue",
            "2025-01-01T00:00:00Z".into(),
            false,
        ))
        .unwrap();
        item.updated_at = "2026-01-01T00:00:02Z".into();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item.clone()).unwrap();
        database::commit_github_watch_registration(registration(
            "acme",
            "repo",
            &owner,
            0,
            item.clone(),
            database::GithubSubscriptionRole::Creator,
            item.created_at.clone(),
            None,
        ))
        .unwrap();
        database::seed_github_test_turns(&owner.id, 1, 2, 1_767_225_600_000).unwrap();
        let fake = FakeGithub::default();
        fake.data.lock().await.timelines.insert(10,vec![json!({"event":"commented","id":301,"created_at":"2026-01-01T00:00:01Z","user":{"login":"watcher-bot"},"body":"own"})]);
        let (api, server) = start_fake_github(fake).await;
        poll_repository_timelines(
            "acme",
            "repo",
            &api,
            &CancellationToken::new(),
            Arc::new(BTreeMap::new()),
        )
        .await
        .unwrap();
        assert!(database::pending_mailbox_events(100).unwrap().is_empty());
        server.abort();
    }

    // Hard-won: 5f5e74082: a merged pull request could appear only as a close in its timeline.
    #[tokio::test]
    async fn close_at_merge_time_is_reported_as_merge() {
        if !run_isolated_child("close_at_merge_time_is_reported_as_merge") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let owner = database::test_session("merge-owner", "project");
        database::save_session(&owner).unwrap();
        let mut item = parse_github_item(&github_item(
            10,
            10,
            "pull",
            "2026-01-01T00:00:00Z".into(),
            true,
        ))
        .unwrap();
        item.updated_at = "2026-01-01T00:00:10Z".into();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item.clone()).unwrap();
        database::commit_github_watch_registration(registration(
            "acme",
            "repo",
            &owner,
            0,
            item.clone(),
            database::GithubSubscriptionRole::Creator,
            item.created_at.clone(),
            None,
        ))
        .unwrap();
        let fake = FakeGithub::default();
        {
            let mut data = fake.data.lock().await;
            data.timelines.insert(10,vec![json!({"event":"closed","id":31,"created_at":"2026-01-01T00:00:05Z","actor":{"login":"merger"}})]);
            data.pulls
                .insert(10, json!({"merged_at":"2026-01-01T00:00:05Z"}));
        }
        let (api, server) = start_fake_github(fake.clone()).await;
        poll_repository_timelines(
            "acme",
            "repo",
            &api,
            &CancellationToken::new(),
            Arc::new(BTreeMap::new()),
        )
        .await
        .unwrap();
        let rows = database::pending_mailbox_events(100).unwrap();
        let event: mj_core::mailbox::MailboxEvent =
            serde_json::from_str(&rows[0].event_json).unwrap();
        assert!(matches!(
            event.body,
            MailboxEventBody::GithubPullRequestLifecycle {
                change: MailboxPullRequestChange::Merged,
                ..
            }
        ));
        assert_eq!(fake.data.lock().await.pull_requests, vec![10]);
        server.abort();
    }

    // Hard-won: review f2c1683: later review-comment reads must not advance the timeline cursor.
    #[test]
    fn timeline_sources_keep_independent_cursors_and_event_ids() {
        let at = "2026-01-01T00:00:00Z";
        let watch = database::GithubItemWatch {
            owner: "acme".into(),
            repo: "repo".into(),
            number: 10,
            kind: "pull_request".into(),
            title: "title".into(),
            url: "url".into(),
            created_at: at.into(),
            timeline_at: at.into(),
            timeline_id: 0,
            review_comments_at: at.into(),
            review_comments_id: 0,
            processed_at: at.into(),
            recorded_updated_at: None,
        };
        let events = [
            json!({"event":"commented", "id":7, "created_at":"2026-01-01T00:00:01Z", "user":{"login":"a"}, "body":"hello"}),
        ];
        let comments = [
            json!({"id":9, "created_at":"2026-01-01T00:00:02Z", "updated_at":"2026-01-01T00:00:02Z", "user":{"login":"b"}, "body":"review"}),
        ];
        let mapped = map_item_activity(&watch, &events, &comments, None).unwrap();
        assert_eq!(mapped.cursor_id, 7);
        assert_eq!(mapped.review_comments_id, 9);
        assert_eq!(
            mapped
                .events
                .iter()
                .map(|e| e.github_id)
                .collect::<Vec<_>>(),
            vec![Some(7), Some(9)]
        );
    }

    #[test]
    fn ownership_follows_worker_ancestry_and_rejects_cycles_and_reviewers() {
        use mj_core::subagent::SubagentMetadata;
        fn child(id: &str, parent: &str, kind: &str, orchestrator: bool) -> SubagentMetadata {
            serde_json::from_value(json!({
                "kind": kind, "child_session_id": id, "parent_session_id": parent,
                "task_name": "task", "profile_id": "profile", "working_directory": "/tmp",
                "request_key": id, "created_at": "2026-01-01T00:00:00Z", "supervisor": orchestrator
            }))
            .unwrap()
        }
        let mut state = mj_core::state::State::default();
        for id in ["root", "orchestrator", "worker", "reviewer", "oracle"] {
            state
                .sessions
                .insert(id.into(), database::test_session(id, "project"));
        }
        state.subagents.insert(
            "orchestrator".into(),
            child("orchestrator", "root", "worker", true),
        );
        state.subagents.insert(
            "worker".into(),
            child("worker", "orchestrator", "worker", false),
        );
        state.subagents.insert(
            "reviewer".into(),
            child("reviewer", "root", "reviewer", false),
        );
        assert_eq!(
            resolve_subscription_owner(&state, "worker").unwrap().id,
            "orchestrator"
        );
        state
            .subagents
            .insert("oracle".into(), child("oracle", "root", "oracle", false));
        assert_eq!(
            resolve_subscription_owner(&state, "root").unwrap().id,
            "root"
        );
        assert_eq!(
            resolve_subscription_owner(&state, "orchestrator")
                .unwrap()
                .id,
            "orchestrator"
        );
        assert!(resolve_subscription_owner(&state, "reviewer").is_none());
        assert!(resolve_subscription_owner(&state, "oracle").is_none());
        state.subagents.get_mut("worker").unwrap().parent_session_id = "root".into();
        assert_eq!(
            resolve_subscription_owner(&state, "worker").unwrap().id,
            "root"
        );
        state.subagents.get_mut("worker").unwrap().parent_session_id = "orchestrator".into();
        state
            .sessions
            .get_mut("orchestrator")
            .unwrap()
            .no_github_events = true;
        assert!(resolve_subscription_owner(&state, "worker").is_none());
        state.subagents.get_mut("worker").unwrap().parent_session_id = "worker".into();
        assert!(resolve_subscription_owner(&state, "worker").is_none());
    }

    #[tokio::test]
    async fn github_rate_limit_deadline_is_shared_after_failed_requests() {
        let state = RateLimitServer {
            accepted: Arc::new(AtomicUsize::new(0)),
        };
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let base = format!("http://{}", listener.local_addr().unwrap());
        let app = Router::new()
            .route("/retry-after", get(rate_limited_retry_after))
            .route("/reset", get(rate_limited_reset))
            .route("/ok", get(rate_limit_ok))
            .with_state(state.clone());
        let server =
            mj_core::runtime::spawn(async move { axum::serve(listener, app).await.unwrap() });

        for (path, token) in [
            ("retry-after", "watch-rate-retry-after-test-token"),
            ("reset", "watch-rate-reset-test-token"),
        ] {
            let limited_api = GithubApi::new(&base, Some(token.into())).unwrap();
            assert!(limited_api.get_json(path, &[]).await.is_err());
            let second_repository_api = GithubApi::new(&base, Some(token.into())).unwrap();
            let blocked = tokio::time::timeout(
                Duration::from_millis(150),
                second_repository_api.get_json("ok", &[]),
            )
            .await;
            assert!(
                blocked.is_err(),
                "the credential deadline must block requests"
            );
            assert_eq!(state.accepted.load(Ordering::SeqCst), 0);
            tokio::time::timeout(
                Duration::from_secs(3),
                second_repository_api.get_json("ok", &[]),
            )
            .await
            .expect("rate-limit deadline expires")
            .unwrap();
            assert_eq!(state.accepted.load(Ordering::SeqCst), 1);
            state.accepted.store(0, Ordering::SeqCst);
        }

        server.abort();
        assert!(server.await.unwrap_err().is_cancelled());
    }

    #[test]
    fn github_api_base_allows_plain_http_only_for_loopback_hosts() {
        assert!(GithubApi::new("http://example.com", Some("secret".into())).is_err());
        assert!(GithubApi::new("http://127.0.0.1:1234", None).is_ok());
        assert!(GithubApi::new("http://localhost:1234", None).is_ok());
        assert!(GithubApi::new("https://api.github.com", None).is_ok());
    }

    async fn rate_limited_retry_after() -> Response {
        (
            StatusCode::TOO_MANY_REQUESTS,
            [
                (header::RETRY_AFTER, "1"),
                (
                    header::HeaderName::from_static("x-ratelimit-remaining"),
                    "0",
                ),
            ],
        )
            .into_response()
    }

    async fn rate_limited_reset() -> Response {
        let mut headers = HeaderMap::new();
        headers.insert(
            "x-ratelimit-reset",
            HeaderValue::from_str(&(Utc::now().timestamp() + 2).to_string()).unwrap(),
        );
        headers.insert("x-ratelimit-remaining", HeaderValue::from_static("0"));
        (StatusCode::FORBIDDEN, headers).into_response()
    }

    const HISTORY_AT: &str = "2025-06-01T00:00:00Z";

    fn query_item(
        number: u64,
        state: &str,
        labels: &[&str],
        created_at: &str,
        updated_at: &str,
        pull_request: bool,
    ) -> Value {
        let mut item = github_item(
            number,
            number,
            &format!("Item {number}"),
            created_at.into(),
            pull_request,
        );
        item["updated_at"] = json!(updated_at);
        item["state"] = json!(state);
        item["labels"] = json!(
            labels
                .iter()
                .map(|name| json!({"name": name}))
                .collect::<Vec<_>>()
        );
        item["assignees"] = json!([]);
        item
    }

    /// A live session in `acme/repo` whose feed cursor starts after the
    /// existing items, so they are history and later ones are main-feed reads.
    struct QueryFixture {
        fake: FakeGithub,
        api: GithubApi,
        host: Arc<SubscribeHost>,
        session_id: String,
        server: mj_core::runtime::JoinHandle<()>,
    }

    impl QueryFixture {
        async fn start(session_id: &str) -> Self {
            let mut session = database::test_session(session_id, "project");
            session.state = SessionState::Running;
            with_project_repo(&mut session, "acme", "repo");
            database::save_session(&session).unwrap();
            database::github_repo_cursor("acme", "repo").unwrap();
            database::seed_github_repo_start("acme", "repo", "2026-01-01T00:00:00Z").unwrap();
            let fake = FakeGithub::default();
            let (api, server) = start_fake_github(fake.clone()).await;
            let mut state = mj_core::state::State::default();
            state.sessions.insert(session.id.clone(), session.clone());
            let host = Arc::new(SubscribeHost {
                state,
                config: GithubWatchConfig {
                    api_base: api.base.clone(),
                    ..Default::default()
                },
                enabled: true,
            });
            Self {
                fake,
                api,
                host,
                session_id: session.id,
                server,
            }
        }

        async fn add(&self, item: Value) {
            self.fake.data.lock().await.items.push(item);
        }

        async fn update(&self, number: u64, change: impl FnOnce(&mut Value)) {
            let mut data = self.fake.data.lock().await;
            let item = data
                .items
                .iter_mut()
                .find(|item| item["number"].as_u64() == Some(number))
                .unwrap();
            change(item);
        }

        async fn subscribe(&self, query: &str, follow: bool) -> GithubQuerySubscribeResult {
            subscribe_session_query_at(&self.host, &self.session_id, query, follow, None)
                .await
                .unwrap()
        }

        /// One poll cycle, then one history pass, as the two loops would run.
        async fn poll(&self) {
            self.poll_only().await;
            history_pass(
                self.host.clone(),
                self.host.github_watch_snapshot(),
                &CancellationToken::new(),
                &mut HashMap::new(),
            )
            .await
            .unwrap();
        }

        async fn poll_only(&self) {
            poll_cycle(
                self.host.clone(),
                self.host.github_watch_snapshot(),
                &CancellationToken::new(),
            )
            .await
            .unwrap();
        }

        /// The query matches queued for the session, oldest first.
        fn matches(&self) -> Vec<(String, MailboxEventBody)> {
            let mut events = database::pending_mailbox_events(100)
                .unwrap()
                .into_iter()
                .filter(|entry| {
                    entry.target_session_id == self.session_id
                        && entry.event_key.starts_with("github-query:")
                })
                .map(|entry| {
                    let event: mj_core::mailbox::MailboxEvent =
                        serde_json::from_str(&entry.event_json).unwrap();
                    (entry.event_key, event.body)
                })
                .collect::<Vec<_>>();
            events.sort_by(|a, b| a.0.cmp(&b.0));
            events
        }
    }

    fn matched(body: &MailboxEventBody) -> (u64, GithubQueryChange) {
        match body {
            MailboxEventBody::GithubQueryMatch { number, change, .. } => (*number, *change),
            other => panic!("not a query match: {other:?}"),
        }
    }

    #[tokio::test]
    async fn query_subscription_reads_history_then_reports_new_matches_once() {
        if !run_isolated_child("query_subscription_reads_history_then_reports_new_matches_once") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-history").await;
        fixture
            .add(query_item(
                1,
                "open",
                &["bug"],
                HISTORY_AT,
                HISTORY_AT,
                false,
            ))
            .await;
        fixture
            .add(query_item(
                2,
                "open",
                &["docs"],
                HISTORY_AT,
                HISTORY_AT,
                false,
            ))
            .await;
        fixture
            .add(query_item(
                3,
                "open",
                &["bug"],
                HISTORY_AT,
                HISTORY_AT,
                true,
            ))
            .await;
        let result = fixture.subscribe("is:issue label:bug", false).await;
        assert_eq!(result.subscription_id, "ghq-1");
        assert_eq!(result.status, "pending");
        assert_eq!(
            result.interpretation,
            "issues in acme/repo with label \"bug\""
        );
        assert_eq!(
            list_session_queries(&fixture.session_id).await.unwrap()[0].status,
            "pending"
        );
        // Created after subscribing, before the history read finished.
        let new = "2090-01-01T00:00:00Z";
        fixture
            .add(query_item(6, "open", &["bug"], new, new, false))
            .await;
        fixture.poll().await;
        assert_eq!(
            list_session_queries(&fixture.session_id).await.unwrap()[0].status,
            "active"
        );
        let events = fixture.matches();
        assert_eq!(
            events
                .iter()
                .map(|(_, body)| matched(body))
                .collect::<Vec<_>>(),
            [(6, GithubQueryChange::New)],
            "existing matches stay silent; the item created while pending is reported as new"
        );
        let new = "2090-01-01T00:00:01Z";
        fixture
            .add(query_item(4, "open", &["bug"], new, new, false))
            .await;
        fixture
            .add(query_item(5, "open", &["docs"], new, new, false))
            .await;
        fixture
            .add(query_item(7, "open", &["bug"], new, new, true))
            .await;
        fixture.poll().await;
        fixture.poll().await;
        let events = fixture.matches();
        assert_eq!(
            events
                .iter()
                .map(|(_, body)| matched(body))
                .collect::<Vec<_>>(),
            [(4, GithubQueryChange::New), (6, GithubQueryChange::New)]
        );
        let MailboxEventBody::GithubQueryMatch {
            subscription_id,
            query,
            repo,
            title,
            ..
        } = &events[0].1
        else {
            unreachable!()
        };
        assert_eq!(
            (
                subscription_id.as_str(),
                query.as_str(),
                repo.as_deref(),
                title.as_str()
            ),
            (
                "ghq-1",
                "repo:acme/repo is:issue label:bug",
                Some("acme/repo"),
                "Item 4"
            )
        );
        fixture.server.abort();
    }

    #[tokio::test]
    async fn query_subscription_reports_each_entry_into_the_result_set() {
        if !run_isolated_child("query_subscription_reports_each_entry_into_the_result_set") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-enter").await;
        fixture
            .add(query_item(10, "open", &[], HISTORY_AT, HISTORY_AT, false))
            .await;
        fixture.subscribe("is:issue is:open label:bug", false).await;
        fixture.poll().await;
        assert!(fixture.matches().is_empty());
        let steps: [(&str, &[&str], &str, usize); 4] = [
            ("open", &["bug"], "2090-01-01T00:00:01Z", 1),
            // A comment moves only `updated_at`.
            ("open", &["bug"], "2090-01-01T00:00:02Z", 1),
            ("closed", &["bug"], "2090-01-01T00:00:03Z", 1),
            ("open", &["bug"], "2090-01-01T00:00:04Z", 2),
        ];
        for (state, labels, updated_at, expected) in steps {
            fixture
                .update(10, |item| {
                    *item = query_item(10, state, labels, HISTORY_AT, updated_at, false);
                })
                .await;
            fixture.poll().await;
            assert_eq!(
                fixture.matches().len(),
                expected,
                "after {state} at {updated_at}"
            );
        }
        assert_eq!(
            fixture
                .matches()
                .iter()
                .map(|(_, body)| matched(body))
                .collect::<Vec<_>>(),
            [
                (10, GithubQueryChange::Entered),
                (10, GithubQueryChange::Entered)
            ]
        );
        // Re-reading the unchanged item through reconciliation reports nothing more.
        let before = fixture.fake.data.lock().await.feed_queries.len();
        reconcile_repository(
            "acme",
            "repo",
            &fixture.api,
            &CancellationToken::new(),
            "2090-01-02T00:00:00Z".parse().unwrap(),
        )
        .await
        .unwrap();
        assert!(fixture.fake.data.lock().await.feed_queries.len() > before);
        assert_eq!(fixture.matches().len(), 2);
        fixture.server.abort();
    }

    #[tokio::test]
    async fn pending_subscription_reports_items_that_start_to_match_during_the_history_read() {
        if !run_isolated_child(
            "pending_subscription_reports_items_that_start_to_match_during_the_history_read",
        ) {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-pending").await;
        // An item whose earlier state is stored, and one whose is not.
        let known = query_item(1, "open", &[], HISTORY_AT, HISTORY_AT, false);
        database::upsert_github_seen_item(
            "acme".into(),
            "repo".into(),
            parse_github_item(&known).unwrap(),
        )
        .unwrap();
        fixture
            .add(query_item(
                1,
                "open",
                &["bug"],
                HISTORY_AT,
                "2090-01-01T00:00:01Z",
                false,
            ))
            .await;
        fixture
            .add(query_item(
                2,
                "open",
                &["bug"],
                HISTORY_AT,
                HISTORY_AT,
                false,
            ))
            .await;
        fixture
            .add(query_item(
                3,
                "open",
                &["bug"],
                HISTORY_AT,
                "2090-01-01T00:00:02Z",
                false,
            ))
            .await;
        let result = fixture.subscribe("is:issue label:bug", false).await;
        assert_eq!(result.status, "pending");
        fixture.poll().await;
        assert_eq!(
            fixture
                .matches()
                .iter()
                .map(|(_, body)| matched(body))
                .collect::<Vec<_>>(),
            [
                (1, GithubQueryChange::Entered),
                (3, GithubQueryChange::Unconfirmed)
            ],
            "entered when the earlier state was known, unconfirmed when not; the untouched match stays silent"
        );
        assert_eq!(
            list_session_queries(&fixture.session_id).await.unwrap()[0].status,
            "active"
        );
        fixture.server.abort();
    }

    #[tokio::test]
    async fn subscribing_reports_matches_committed_between_the_cutoff_and_the_insert() {
        if !run_isolated_child(
            "subscribing_reports_matches_committed_between_the_cutoff_and_the_insert",
        ) {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-cutoff").await;
        let cutoff = "2090-01-01T00:00:00Z";
        for item in [
            query_item(
                1,
                "open",
                &["bug"],
                "2090-01-01T00:00:05Z",
                "2090-01-01T00:00:05Z",
                false,
            ),
            query_item(
                2,
                "open",
                &["bug"],
                HISTORY_AT,
                "2090-01-01T00:00:06Z",
                false,
            ),
            query_item(3, "open", &["bug"], HISTORY_AT, HISTORY_AT, false),
            query_item(
                4,
                "open",
                &["docs"],
                "2090-01-01T00:00:07Z",
                "2090-01-01T00:00:07Z",
                false,
            ),
        ] {
            database::upsert_github_seen_item(
                "acme".into(),
                "repo".into(),
                parse_github_item(&item).unwrap(),
            )
            .unwrap();
        }
        let requested_at_ms = DateTime::parse_from_rfc3339(cutoff)
            .unwrap()
            .timestamp_millis();
        let subscribe = || {
            subscribe_session_query_at(
                &fixture.host,
                &fixture.session_id,
                "is:issue label:bug",
                false,
                Some(requested_at_ms),
            )
        };
        let first = subscribe().await.unwrap();
        let reported = |fixture: &QueryFixture| {
            fixture
                .matches()
                .iter()
                .map(|(_, body)| matched(body))
                .collect::<Vec<_>>()
        };
        assert_eq!(
            reported(&fixture),
            [
                (1, GithubQueryChange::New),
                (2, GithubQueryChange::Unconfirmed)
            ],
            "only matches updated since the cutoff, created before it or not"
        );
        // The same request again finds the subscription and scans nothing.
        assert_eq!(
            subscribe().await.unwrap().subscription_id,
            first.subscription_id
        );
        assert_eq!(reported(&fixture).len(), 2);
        fixture.server.abort();
    }

    #[tokio::test]
    async fn history_is_complete_only_after_its_range_is_read_through_ties_at_the_end() {
        if !run_isolated_child(
            "history_is_complete_only_after_its_range_is_read_through_ties_at_the_end",
        ) {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-ties").await;
        // More items than a page, all updated at the second the history ends.
        let until = "2026-01-01T00:00:00Z";
        for number in 1..=(ITEMS_PER_PAGE as u64 + 1) {
            fixture
                .add(query_item(number, "open", &[], HISTORY_AT, until, false))
                .await;
        }
        assert_eq!(fixture.subscribe("is:issue", false).await.status, "pending");
        // The second request fails: the first page ended exactly at `until`.
        fixture.fake.data.lock().await.fail_feed_request = Some(2);
        let stop = CancellationToken::new();
        read_repository_history("acme", "repo", &fixture.api, &stop)
            .await
            .unwrap_err();
        let cursor = database::github_repo_cursor("acme", "repo").unwrap();
        assert_eq!(cursor.history_through.as_deref(), Some(until));
        assert_eq!(cursor.history_until.as_deref(), Some(until));
        assert!(!cursor.history_complete, "tied items may remain");
        assert_eq!(cursor.history_remaining(), Some((until, until)));
        assert_eq!(
            list_session_queries(&fixture.session_id).await.unwrap()[0].status,
            "pending"
        );
        read_repository_history("acme", "repo", &fixture.api, &stop)
            .await
            .unwrap();
        assert!(
            database::github_repo_cursor("acme", "repo")
                .unwrap()
                .history_complete
        );
        assert_eq!(
            database::load_github_seen_items("acme", "repo")
                .unwrap()
                .len(),
            ITEMS_PER_PAGE + 1,
            "the tied item beyond the first page is read"
        );
        assert_eq!(
            list_session_queries(&fixture.session_id).await.unwrap()[0].status,
            "active"
        );
        fixture.server.abort();
    }

    #[tokio::test]
    async fn public_repository_is_read_anonymously_when_the_credential_is_denied() {
        if !run_isolated_child(
            "public_repository_is_read_anonymously_when_the_credential_is_denied",
        ) {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-public").await;
        fixture.fake.data.lock().await.reject_credentials = true;
        fixture
            .add(query_item(
                1,
                "open",
                &["bug"],
                HISTORY_AT,
                HISTORY_AT,
                false,
            ))
            .await;
        // The registration probe and every feed read fall back to anonymous.
        let result = fixture.subscribe("is:issue label:bug", false).await;
        assert_eq!(result.status, "pending");
        let at = "2090-01-01T00:00:00Z";
        fixture
            .add(query_item(2, "open", &["bug"], at, at, false))
            .await;
        fixture.poll().await;
        assert_eq!(
            list_session_queries(&fixture.session_id).await.unwrap()[0].status,
            "active",
            "the history read finished through the anonymous fallback"
        );
        assert_eq!(
            fixture
                .matches()
                .iter()
                .map(|(_, body)| matched(body))
                .collect::<Vec<_>>(),
            [(2, GithubQueryChange::New)]
        );
        fixture.server.abort();
    }

    #[tokio::test]
    async fn a_held_up_history_read_does_not_delay_timeline_notifications() {
        if !run_isolated_child("a_held_up_history_read_does_not_delay_timeline_notifications") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-held").await;
        // Another watched item with a comment waiting.
        let updated = "2090-01-01T00:00:05Z";
        let watched = query_item(50, "open", &[], HISTORY_AT, updated, false);
        let item = parse_github_item(&watched).unwrap();
        database::upsert_github_seen_item("acme".into(), "repo".into(), item.clone()).unwrap();
        let session = fixture.host.state.sessions[&fixture.session_id].clone();
        database::commit_github_watch_registration(registration(
            "acme",
            "repo",
            &session,
            0,
            item.clone(),
            database::GithubSubscriptionRole::Participant,
            item.created_at.clone(),
            None,
        ))
        .unwrap();
        fixture.add(watched).await;
        fixture.fake.data.lock().await.timelines.insert(
            50,
            vec![json!({"event":"commented","id":7,"created_at":updated,"user":{"login":"other"},"body":"hello"})],
        );
        fixture.subscribe("is:issue", false).await;
        let gate = Arc::new(tokio::sync::Semaphore::new(0));
        fixture.fake.data.lock().await.history_gate = Some(gate.clone());
        let history = {
            let host = fixture.host.clone();
            mj_core::runtime::spawn(async move {
                history_pass(
                    host.clone(),
                    host.github_watch_snapshot(),
                    &CancellationToken::new(),
                    &mut HashMap::new(),
                )
                .await
            })
        };
        while fixture.fake.data.lock().await.held_history_requests == 0 {
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        // The history read is held up in the middle of its first request.
        tokio::time::timeout(Duration::from_secs(10), fixture.poll_only())
            .await
            .expect("a poll cycle does not wait for the history read");
        assert!(
            database::pending_mailbox_events(100)
                .unwrap()
                .iter()
                .any(|entry| {
                    entry.target_session_id == fixture.session_id
                        && entry.event_key.starts_with("github:acme/repo#50:comment:7")
                }),
            "the timeline event was delivered while history was held"
        );
        assert!(!history.is_finished());
        gate.add_permits(100);
        history.await.unwrap().unwrap();
        assert!(
            database::github_repo_cursor("acme", "repo")
                .unwrap()
                .history_complete
        );
        fixture.server.abort();
    }

    #[tokio::test]
    async fn query_subscription_with_follow_delivers_comments_on_the_match() {
        if !run_isolated_child("query_subscription_with_follow_delivers_comments_on_the_match") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-follow").await;
        fixture.subscribe("is:issue label:bug", true).await;
        fixture.poll().await;
        let at = "2090-01-01T00:00:00Z";
        fixture
            .add(query_item(20, "open", &["bug"], at, at, false))
            .await;
        fixture.poll().await;
        assert_eq!(fixture.matches().len(), 1);
        let subscribers = database::load_github_watch_subscriptions("acme", "repo", 20).unwrap();
        assert_eq!(subscribers.len(), 1);
        assert_eq!(subscribers[0].session_id, fixture.session_id);
        assert_eq!(
            subscribers[0].role,
            database::GithubSubscriptionRole::Participant
        );
        let later = "2090-01-01T00:00:10Z";
        fixture
            .update(20, |item| item["updated_at"] = json!(later))
            .await;
        fixture.fake.data.lock().await.timelines.insert(
            20,
            vec![json!({"event":"commented","id":5,"created_at":later,"user":{"login":"other"},"body":"me too"})],
        );
        fixture.poll().await;
        assert!(
            database::pending_mailbox_events(100)
                .unwrap()
                .iter()
                .any(|entry| {
                    entry.target_session_id == fixture.session_id
                        && entry.event_key.starts_with("github:acme/repo#20:comment:5")
                }),
            "the comment on the followed match is delivered"
        );
        fixture.server.abort();
    }

    #[tokio::test]
    async fn unsubscribing_stops_query_matches_and_only_the_owner_can() {
        if !run_isolated_child("unsubscribing_stops_query_matches_and_only_the_owner_can") {
            return;
        }
        let _writer = database::install_isolated_test_writer();
        let fixture = QueryFixture::start("query-cancel").await;
        let first = fixture.subscribe("is:issue label:bug", false).await;
        fixture.poll().await;
        // Asking again, as a replay after a daemon handoff does, finds the same one.
        let again = fixture.subscribe("is:issue label:bug", false).await;
        assert_eq!(again.subscription_id, first.subscription_id);
        assert_eq!(
            list_session_queries(&fixture.session_id)
                .await
                .unwrap()
                .len(),
            1
        );
        assert!(
            unsubscribe_session_query("someone-else", &first.subscription_id)
                .await
                .is_err()
        );
        assert!(
            unsubscribe_session_query(&fixture.session_id, "ghq-99")
                .await
                .is_err()
        );
        assert!(
            unsubscribe_session_query(&fixture.session_id, "7")
                .await
                .is_err()
        );
        assert_eq!(
            list_session_queries(&fixture.session_id)
                .await
                .unwrap()
                .len(),
            1
        );
        unsubscribe_session_query(&fixture.session_id, &first.subscription_id)
            .await
            .unwrap();
        assert!(
            list_session_queries(&fixture.session_id)
                .await
                .unwrap()
                .is_empty()
        );
        let at = "2090-01-01T00:00:00Z";
        fixture
            .add(query_item(30, "open", &["bug"], at, at, false))
            .await;
        fixture.poll().await;
        assert!(fixture.matches().is_empty());
        // The id of a cancelled subscription is not reused.
        let second = fixture.subscribe("is:issue", false).await;
        assert_eq!(second.subscription_id, "ghq-2");
        fixture.server.abort();
    }

    async fn rate_limit_ok(State(state): State<RateLimitServer>) -> Json<Value> {
        state.accepted.fetch_add(1, Ordering::SeqCst);
        Json(json!({"ok": true}))
    }
}
