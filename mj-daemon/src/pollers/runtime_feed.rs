use super::*;
use mj_client::runtime_feed::{RuntimeMetadata, RuntimeProjection};
use mj_core::snapshot_map::SnapshotMap;

pub struct RemoteDashboardWorkerPoller {
    pub alerts:
        tokio::sync::mpsc::UnboundedReceiver<(u64, Vec<mj_client::runtime_feed::AlertEvent>)>,
    pub updates: SessionManagerUpdates,
    pub control: SessionManagerControl,
    pub shutdown: SessionManagerShutdown,
    pub state: tokio::sync::watch::Receiver<RuntimeStateUpdate>,
    pub subagent_parents: tokio::sync::watch::Sender<std::collections::BTreeSet<String>>,
    /// Reviews the daemon is running for this workspace's sessions.
    pub reviews: tokio::sync::watch::Receiver<Vec<crate::review_host::RuntimeReviewView>>,
    /// Background events the daemon wants reported once, oldest first.
    pub notices: tokio::sync::watch::Receiver<Vec<daemon::RuntimeNotice>>,
    /// Dashboard requests made on the person's behalf (`mj ui`), oldest first.
    pub ui_requests: tokio::sync::watch::Receiver<Vec<mj_client::ui_request::UiRequest>>,
    /// What the daemon knows about quota. The daemon is the only prober.
    pub quotas: tokio::sync::watch::Receiver<mj_client::quota::QuotaSnapshot>,
    pub profile_capabilities:
        tokio::sync::watch::Receiver<mj_core::profile_capabilities::ProfileCapabilitiesSnapshot>,
    pub config: tokio::sync::watch::Receiver<RuntimeLaunchConfig>,
    pub health: tokio::sync::watch::Receiver<RuntimeFeedHealth>,
}

/// Configuration and launch verdicts from the same capture.
#[derive(Debug, Clone, PartialEq)]
pub struct RuntimeLaunchConfig {
    pub config: mj_core::config::Config,
    pub availability:
        mj_core::snapshot_map::SharedSnapshot<mj_client::availability::RuntimeAvailability>,
}

impl From<&RuntimeMetadata> for RuntimeLaunchConfig {
    fn from(metadata: &RuntimeMetadata) -> Self {
        Self {
            config: metadata.installed_config(),
            availability: metadata.availability.clone(),
        }
    }
}

/// Records and lifecycle ownership must reach the surface in the same frame.
#[derive(Debug, Clone, Default, PartialEq)]
pub struct RuntimeStateUpdate {
    pub verdicts: SnapshotMap<String, mj_client::runtime_feed::SessionVerdict>,
    pub subagent_parents: std::collections::BTreeSet<String>,
    pub operator_presence: mj_core::state::OperatorPresence,
    pub session_cpu: SnapshotMap<String, mj_client::runtime_feed::SessionCpuView>,
    pub launch_preferences: mj_core::state::LaunchPreferences,
    pub native_agents: SnapshotMap<String, mj_core::native_agent::NativeAgentView>,
    pub workspace_names: std::collections::BTreeMap<String, String>,
    pub revision: u64,
    pub records: SnapshotMap<String, SessionRecord>,
    pub environment_owners: SnapshotMap<String, String>,
    /// Live worker views, including the controller-owned session config policy.
    pub sessions: SnapshotMap<String, mj_client::daemon::RuntimeSessionView>,
    pub lifecycles: Vec<daemon::RuntimeLifecycleView>,
    pub moves: SnapshotMap<String, mj_core::state::MoveOperation>,
    /// Parent/child relations for the sessions in `records`, so a surface can
    /// keep a daemon-created child out of the real workspace without a full
    /// state reload.
    pub subagents: SnapshotMap<String, SubagentMetadata>,
    /// Session creation history for project-list ordering and the legacy fallback; see
    /// [`mj_client::runtime_feed::LaunchRecency`].
    pub launch_recency: Vec<mj_client::runtime_feed::LaunchRecency>,
    pub notification_cards: Option<SnapshotMap<String, mj_client::runtime_feed::NotificationCard>>,
    pub unread_frontiers: SnapshotMap<String, u64>,
    pub notification_dismissals: SnapshotMap<String, mj_core::attention::NotificationDismissal>,
    pub form_holders: SnapshotMap<String, String>,
    pub session_attention: SnapshotMap<String, mj_core::attention::SessionAttention>,
    pub recent_launch: Option<mj_core::go::RecentLaunch>,
    pub container_upgrade_sessions: std::collections::BTreeSet<String>,
    pub failed_launch_retries: std::collections::BTreeSet<String>,
    pub host_capacities: Vec<mj_client::runtime_feed::RuntimeHostCapacity>,
    /// The daemon storage owner's verdict per target host.
    pub storage: Vec<mj_core::targets::storage::TargetStorageView>,
    /// The daemon's reservation-adjusted container headroom per deployment
    /// host. Terminal surfaces consume this instead of recalculating it.
    pub container_capacities: BTreeMap<String, mj_client::runtime_feed::RuntimeContainerCapacity>,
}

/// What a session looked like the last time a view was published for it.
///
/// The poller compares this before reading anything, so a session that has not
/// moved costs one comparison rather than a full transcript load. Nothing here
/// grows with the transcript: the projection is identified by its ordinal and
/// digest, and the operational state is bounded by the relay's own command and
/// configuration surface.
#[derive(Debug, Clone, PartialEq)]
pub(super) struct PublishedView {
    pub(super) attention: mj_core::attention::SessionAttention,
    pub(super) projection_ordinal: u64,
    pub(super) projection_digest: String,
    pub(super) operational:
        Option<mj_core::snapshot_map::SharedSnapshot<mj_core::relay::RelayOperationalState>>,
    pub(super) connected: bool,
    pub(super) error: Option<String>,
}

impl PublishedView {
    pub(super) fn of(runtime: &crate::daemon::RuntimeSessionView) -> Self {
        Self {
            attention: runtime.attention,
            projection_ordinal: runtime.projection_ordinal,
            projection_digest: runtime.projection_digest.clone(),
            operational: runtime.operational.clone(),
            connected: runtime.connected,
            error: runtime.error.as_ref().map(|error| format!("{error:?}")),
        }
    }

    pub(super) fn matches(&self, runtime: &crate::daemon::RuntimeSessionView) -> bool {
        *self == Self::of(runtime)
    }
}

pub(super) const PROJECTION_CONVERGENCE_RETRIES: u8 = 20;
pub(super) const PROJECTION_CONVERGENCE_RETRY_DELAY: Duration = Duration::from_millis(50);

#[derive(Debug, Clone, PartialEq, Eq)]
pub(super) struct ProjectionMismatch {
    pub(super) published_ordinal: u64,
    pub(super) published_digest: String,
    pub(super) durable_ordinal: u64,
    pub(super) durable_digest: String,
}

#[derive(Default)]
pub(super) struct ProjectionConvergence {
    pub(super) attempts: std::collections::BTreeMap<String, (ProjectionMismatch, u8)>,
}

impl ProjectionConvergence {
    pub(super) fn converged(&mut self, session_id: &str) {
        self.attempts.remove(session_id);
    }

    /// Give a lifecycle rollback and the daemon's cached relay view a bounded
    /// window to converge. Repeating the same mismatch eventually reports the
    /// integrity failure instead of hiding it indefinitely.
    pub(super) fn should_retry(&mut self, session_id: &str, mismatch: ProjectionMismatch) -> bool {
        let entry = self
            .attempts
            .entry(session_id.to_owned())
            .or_insert_with(|| (mismatch.clone(), 0));
        if entry.0 != mismatch {
            *entry = (mismatch, 0);
        }
        entry.1 = entry.1.saturating_add(1);
        entry.1 <= PROJECTION_CONVERGENCE_RETRIES
    }
}

/// Read-only updates shared by the dashboard and workspace preview. A snapshot
/// precedes its session views, so consumers can establish membership first.
pub enum RuntimeFeedUpdate {
    Snapshot(Box<RuntimeProjection>),
    Session {
        session_id: String,
        view: Box<ManagedSessionView>,
    },
    /// The daemon no longer runs an actor for this session, so it has no view.
    SessionRemoved(String),
    Error(String),
}

/// Dropping a subscription cancels even a pending daemon long poll. The task
/// owns no writer or relay connection; blocking projection reads are bounded.
pub struct RuntimeFeed {
    pub updates: tokio::sync::mpsc::Receiver<RuntimeFeedUpdate>,
    pub(super) task: mj_core::runtime::JoinHandle<()>,
}

impl Drop for RuntimeFeed {
    fn drop(&mut self) {
        self.task.abort();
    }
}

pub(super) type StoredProjection = Option<(MaterializedSession, mj_core::state::ProjectionWindow)>;

pub(super) static PROJECTION_READERS: std::sync::LazyLock<Arc<tokio::sync::Semaphore>> =
    std::sync::LazyLock::new(|| Arc::new(tokio::sync::Semaphore::new(4)));

/// A tail fetched at a cursor the daemon no longer holds. The feed takes a
/// new snapshot and fetches again; nothing about the session is wrong.
#[derive(Debug)]
pub(super) struct TailCursorExpired;

impl std::fmt::Display for TailCursorExpired {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("the daemon no longer holds this runtime cursor")
    }
}

impl std::error::Error for TailCursorExpired {}

pub(super) fn spawn_runtime_feed_with<P, PF, L, LF, S>(
    workspace_id: String,
    poll: P,
    load: L,
) -> RuntimeFeed
where
    P: Fn(String, u64) -> PF + Send + 'static,
    PF: Future<Output = Result<S>> + Send,
    S: Into<RuntimeProjection> + Send + 'static,
    L: Fn(String) -> LF + Clone + Send + 'static,
    LF: Future<Output = Result<StoredProjection>> + Send + 'static,
{
    let (tx, updates) = tokio::sync::mpsc::channel(32);
    let task = mj_core::runtime::spawn(async move {
        let result = run_runtime_feed(workspace_id, poll, load, &tx).await;
        if let Err(error) = result {
            let message = format!("Runtime feed stopped: {error:#}");
            tracing::error!(%message);
            let _ = tx.send(RuntimeFeedUpdate::Error(message)).await;
        }
    });
    RuntimeFeed { updates, task }
}

/// A stopped daemon is a state the person can act on, not an I/O error.
fn refresh_failure_notice(error: &anyhow::Error) -> String {
    if daemon::daemon_not_running(error).is_some() {
        "Mjolnir daemon is stopped; sessions refresh when it starts again.".to_owned()
    } else {
        format!("Could not refresh sessions: {error:#}")
    }
}

pub(super) async fn run_runtime_feed<P, PF, L, LF, S>(
    workspace_id: String,
    poll: P,
    load: L,
    tx: &tokio::sync::mpsc::Sender<RuntimeFeedUpdate>,
) -> Result<()>
where
    P: Fn(String, u64) -> PF,
    PF: Future<Output = Result<S>>,
    S: Into<RuntimeProjection>,
    L: Fn(String) -> LF + Clone + Send + 'static,
    LF: Future<Output = Result<StoredProjection>> + Send + 'static,
{
    let mut revision = 0;
    let mut convergence = ProjectionConvergence::default();
    let mut published = std::collections::BTreeMap::<String, PublishedView>::new();
    let mut previous_sessions = SnapshotMap::new();
    let mut previous_transcripts = SnapshotMap::new();
    let mut pending_ids = std::collections::BTreeSet::new();
    loop {
        let mut snapshot = match poll(workspace_id.clone(), revision).await {
            Ok(snapshot) => snapshot.into(),
            Err(error) => {
                if tx
                    .send(RuntimeFeedUpdate::Error(refresh_failure_notice(&error)))
                    .await
                    .is_err()
                {
                    return Ok(());
                }
                tokio::time::sleep(Duration::from_millis(250)).await;
                continue;
            }
        };
        let snapshot_revision = snapshot.revision;
        let sessions = std::mem::take(&mut snapshot.sessions);
        let mut removed = Vec::new();
        for (id, runtime) in previous_sessions.changes(&sessions) {
            match runtime {
                Some(runtime) if !published.get(id).is_some_and(|last| last.matches(runtime)) => {
                    pending_ids.insert(id.clone());
                }
                None => {
                    published.remove(id);
                    pending_ids.remove(id);
                    convergence.attempts.remove(id);
                    removed.push(id.clone());
                }
                Some(_) => {}
            }
        }
        previous_sessions = sessions.clone();
        // A tail can change without its session's ordinal moving: a relay
        // actor reloaded from the store reports compacted content this way.
        for (id, tail) in previous_transcripts.changes(&snapshot.transcripts) {
            if tail.is_some() && sessions.contains_key(id) {
                published.remove(id);
                pending_ids.insert(id.clone());
            }
        }
        previous_transcripts = snapshot.transcripts.clone();
        // The snapshot keeps its live views: the dashboard reads each
        // session's policy-owned settings from them.
        snapshot.sessions = sessions.clone();
        if tx
            .send(RuntimeFeedUpdate::Snapshot(Box::new(snapshot)))
            .await
            .is_err()
        {
            return Ok(());
        }
        // Forgetting a view here is announced, so a consumer never keeps a
        // copy this loop will not send again.
        for session_id in removed {
            if tx
                .send(RuntimeFeedUpdate::SessionRemoved(session_id))
                .await
                .is_err()
            {
                return Ok(());
            }
        }
        let mut pending = pending_ids
            .iter()
            .filter_map(|id| sessions.get(id).cloned())
            .collect::<std::collections::VecDeque<_>>();
        let mut tasks = tokio::task::JoinSet::new();
        let mut retry = false;
        while !pending.is_empty() || !tasks.is_empty() {
            // Independent session reads overlap, without flooding SQLite or
            // leaving an unbounded number of blocking reads after cancellation.
            while tasks.len() < 4 {
                let Some(runtime) = pending.pop_front() else {
                    break;
                };
                let load = load.clone();
                tasks.spawn(async move {
                    let stored = if runtime.operational.is_some() {
                        load(runtime.session_id.clone()).await
                    } else {
                        Ok(None)
                    };
                    (runtime, stored)
                });
            }
            let Some(result) = tasks.join_next().await else {
                break;
            };
            let (runtime, stored) = result.context("join runtime projection reader")?;
            let session_id = runtime.session_id.clone();
            let fingerprint = PublishedView::of(&runtime);
            let expects_projection = runtime.operational.is_some();
            let Some(view) = runtime_projection_view(runtime, stored, &mut convergence) else {
                retry = true;
                continue;
            };
            if view.snapshot.is_some() || !expects_projection {
                published.insert(session_id.clone(), fingerprint);
                pending_ids.remove(&session_id);
            } else {
                published.remove(&session_id);
            }
            if tx
                .send(RuntimeFeedUpdate::Session {
                    session_id,
                    view: Box::new(view),
                })
                .await
                .is_err()
            {
                return Ok(());
            }
        }
        if retry {
            tokio::time::sleep(PROJECTION_CONVERGENCE_RETRY_DELAY).await;
        } else {
            revision = revision.max(snapshot_revision);
        }
    }
}

pub(super) fn runtime_projection_view(
    runtime: daemon::RuntimeSessionView,
    stored: Result<StoredProjection>,
    convergence: &mut ProjectionConvergence,
) -> Option<ManagedSessionView> {
    let Some(operational) = runtime.operational else {
        return Some(ManagedSessionView {
            attention: runtime.attention,
            snapshot: None,
            connected: runtime.connected,
            connection_generation: 0,
            error: runtime.error,
        });
    };
    let detail = match stored {
        Ok(Some((materialized, window)))
            if materialized.applied_event_ordinal > runtime.projection_ordinal
                || (materialized.applied_event_ordinal == runtime.projection_ordinal
                    && materialized.applied_event_digest == runtime.projection_digest) =>
        {
            convergence.converged(&runtime.session_id);
            return Some(ManagedSessionView {
                attention: runtime.attention,
                snapshot: Some(ManagedSessionSnapshot {
                    materialized,
                    window,
                    operational,
                    latest_credential_sync_signal: runtime.latest_credential_sync_signal,
                    worker_build: None,
                    subagent_requests: Default::default(),
                    subagent_completions: Default::default(),
                    subagent_peer_accepted_requests: Default::default(),
                    subagent_queue_error: None,
                }),
                connected: runtime.connected,
                connection_generation: 0,
                error: runtime.error,
            });
        }
        Ok(Some((materialized, _))) => {
            let mismatch = ProjectionMismatch {
                published_ordinal: runtime.projection_ordinal,
                published_digest: runtime.projection_digest,
                durable_ordinal: materialized.applied_event_ordinal,
                durable_digest: materialized.applied_event_digest.clone(),
            };
            if convergence.should_retry(&runtime.session_id, mismatch) {
                return None;
            }
            if materialized.applied_event_ordinal < runtime.projection_ordinal {
                format!(
                    "daemon published projection {} but SQLite contains only {} after a bounded convergence retry",
                    runtime.projection_ordinal, materialized.applied_event_ordinal
                )
            } else {
                format!(
                    "daemon and SQLite projection digests differ at ordinal {} after a bounded convergence retry",
                    runtime.projection_ordinal
                )
            }
        }
        Ok(None) => "daemon published a session with no transcript tail".into(),
        Err(error) if error.is::<TailCursorExpired>() => return None,
        Err(error) => format!("load daemon-owned projection: {error:#}"),
    };
    Some(ManagedSessionView {
        attention: runtime.attention,
        snapshot: None,
        connected: false,
        connection_generation: 0,
        error: Some(ViewError::ProjectionIntegrity(detail)),
    })
}

#[cfg(test)]
mod refresh_notice_tests {
    use super::*;

    // Hard-won: 372572b0: a normal stopped-daemon missing daemon.json was reported as a runtime file error.
    #[test]
    fn a_stopped_daemon_is_reported_as_stopped_not_as_a_file_error() {
        let stopped = anyhow::Error::new(daemon::DaemonNotRunning {
            metadata_path: "/data/daemon.json".into(),
        });
        assert_eq!(
            refresh_failure_notice(&stopped),
            "Mjolnir daemon is stopped; sessions refresh when it starts again."
        );
        assert_eq!(
            refresh_failure_notice(&anyhow::anyhow!("unexpected end of file")),
            "Could not refresh sessions: unexpected end of file"
        );
    }
}
