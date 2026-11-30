//! One owner for "is the daemon collecting this session's requests?".
//!
//! The worker serves several long-lived relay connections owned by different
//! daemon actors: the session actor attaches and asks for history, and the
//! delegation queue observer polls the sub-agent queue and holds change waits.
//! Readiness and recovery probes attach and wait too, but they drain nothing.
//! Liveness therefore cannot be a per-connection property. This module keeps
//! the two facts that matter — which connection last drained the sub-agent
//! queue, and which one last drained history — in one mutex, together with the
//! durable return notice. Every refusal, withdrawal, and wake reads that one
//! state machine, so two callers can never disagree about the daemon.
use std::collections::BTreeSet;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::Duration;

use anyhow::{Context, Result};
use serde::{Deserialize, Serialize};
use tokio::sync::watch;
use tokio::time::Instant;

pub use mj_core::worker_launch::DAEMON_RETURN_NOTICE_FILE;

/// How long a daemon-only call keeps waiting before the worker tells the model
/// the daemon is not collecting requests.
///
/// Routine restarts on the live host spend 7.6 s to 29.1 s opening SQLite plus
/// 2 s to 3.5 s in recovery before the relay actors and their SSH connections
/// return (roughly 10–35 s), and the daemon's queue observer backs its
/// reconnect retries off up to `RECONNECT_BACKOFF_CEILING` (30 s). A 45-second
/// grace keeps those upgrades and their first reconnect transparent, while a
/// half-open SSH proxy — which stays connected for hours because
/// `ServerAliveInterval` only probes from the client — is detected within one
/// grace period, since a healthy observer completes a change wait at least
/// every 10 s.
pub const DAEMON_UNAVAILABLE_GRACE: Duration = Duration::from_secs(45);

/// The coalesced record of what the daemon was not collecting, written under
/// the presence mutex so arming and flushing cannot interleave across files.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DaemonReturnNotice {
    pub incident_id: String,
    pub armed_at_ms: i64,
    /// Daemon-only calls refused before they were queued or executed. They
    /// can be retried safely once the daemon collects requests again.
    #[serde(default)]
    pub blocked_tools: BTreeSet<String>,
    /// Calls the daemon claimed before it stopped collecting. They stayed
    /// queued, so their outcome is unknown and a mutating call must not be
    /// blindly retried.
    #[serde(default)]
    pub unknown_outcome_tools: BTreeSet<String>,
    #[serde(default)]
    pub needs_subagent_queue: bool,
    #[serde(default)]
    pub needs_history_queue: bool,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum LinkState {
    /// The connection that drained the queue last is still open.
    Active {
        connection_id: u64,
        last_contact: Instant,
    },
    /// No connection is draining the queue.
    Disconnected { since: Instant },
}

impl LinkState {
    fn disconnected(since: Instant) -> Self {
        Self::Disconnected { since }
    }

    fn active(connection_id: u64, at: Instant) -> Self {
        Self::Active {
            connection_id,
            last_contact: at,
        }
    }

    /// The last instant the link showed life; `now` minus this is its silence.
    fn last_contact(self) -> Instant {
        match self {
            Self::Active { last_contact, .. } => last_contact,
            Self::Disconnected { since } => since,
        }
    }

    fn unavailable_at(self, grace: Duration) -> bool {
        self.last_contact().elapsed() >= grace
    }

    /// A link is live only while its owning connection is still open and it
    /// has not gone silent for a whole grace period.
    fn live(self, grace: Duration) -> bool {
        matches!(self, Self::Active { .. }) && !self.unavailable_at(grace)
    }

    fn next_unavailable_at(self, grace: Duration) -> Instant {
        self.last_contact() + grace
    }

    fn silent_seconds(self) -> u64 {
        self.last_contact().elapsed().as_secs()
    }
}

struct PresenceInner {
    queue_link: LinkState,
    history_link: LinkState,
    armed_notice: Option<DaemonReturnNotice>,
    next_connection_id: u64,
}

/// The shared daemon-presence state.
pub struct DaemonPresence {
    root: PathBuf,
    grace: Duration,
    inner: Mutex<PresenceInner>,
    /// Bumped on every state change so a waiter recomputes its deadline.
    changed: watch::Sender<u64>,
}

/// An open relay connection's registration in the presence state.
///
/// Dropping it is the one place a link can become disconnected, so a
/// connection that exits can never leave a stale `Active` behind.
pub struct ConnectionPresence {
    presence: Arc<DaemonPresence>,
    connection_id: u64,
}

impl ConnectionPresence {
    pub fn connection_id(&self) -> u64 {
        self.connection_id
    }
}

impl Drop for ConnectionPresence {
    fn drop(&mut self) {
        self.presence.connection_closed(self.connection_id);
    }
}

impl DaemonPresence {
    /// Open the presence for `root`, loading any notice left by an earlier
    /// process. A worker can be restarted (or replaced) during an outage, and
    /// the refused calls that armed the notice are still owed a wake.
    pub fn open(root: &Path) -> Self {
        Self::open_with_grace(root, DAEMON_UNAVAILABLE_GRACE)
    }

    pub fn open_with_grace(root: &Path, grace: Duration) -> Self {
        let path = root.join(DAEMON_RETURN_NOTICE_FILE);
        let armed_notice = match std::fs::read(&path) {
            Ok(body) => match serde_json::from_slice(&body) {
                Ok(notice) => Some(notice),
                Err(error) => {
                    tracing::warn!(
                        path = %path.display(),
                        %error,
                        "ignoring an unreadable daemon-return notice; a new outage will replace it"
                    );
                    None
                }
            },
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => None,
            Err(error) => {
                tracing::warn!(path = %path.display(), %error, "could not read daemon-return notice");
                None
            }
        };
        let started = Instant::now();
        Self {
            root: root.to_path_buf(),
            grace,
            inner: Mutex::new(PresenceInner {
                queue_link: LinkState::disconnected(started),
                history_link: LinkState::disconnected(started),
                armed_notice,
                next_connection_id: 1,
            }),
            changed: watch::channel(0_u64).0,
        }
    }

    /// Register an open connection. The caller keeps the returned guard for
    /// the connection's lifetime.
    pub fn connect(self: &Arc<Self>) -> ConnectionPresence {
        let connection_id = {
            let mut inner = self.lock();
            let id = inner.next_connection_id;
            inner.next_connection_id = id.wrapping_add(1);
            id
        };
        ConnectionPresence {
            presence: self.clone(),
            connection_id,
        }
    }

    fn lock(&self) -> MutexGuard<'_, PresenceInner> {
        self.inner.lock().expect("daemon presence lock poisoned")
    }

    fn notify(&self) {
        self.changed.send_modify(|revision| {
            *revision = revision.wrapping_add(1);
        });
    }

    fn notice_path(&self) -> PathBuf {
        self.root.join(DAEMON_RETURN_NOTICE_FILE)
    }

    /// Every request on a connection refreshes history presence only when that
    /// same connection established it. Multi-page `Attach` replay after an
    /// outage keeps `mj-memory` from being refused; a readiness probe's
    /// `Attach` refreshes nothing.
    pub fn request_seen(&self, connection_id: u64) {
        let touched = {
            let mut inner = self.lock();
            match &mut inner.history_link {
                LinkState::Active {
                    connection_id: owner,
                    last_contact,
                } if *owner == connection_id => {
                    *last_contact = Instant::now();
                    true
                }
                _ => false,
            }
        };
        if touched {
            self.notify();
        }
    }

    /// Refresh queue presence when a change wait on the owning connection
    /// starts or finishes. A readiness probe's wait is ignored.
    pub fn queue_wait_seen(&self, connection_id: u64) {
        let touched = {
            let mut inner = self.lock();
            match &mut inner.queue_link {
                LinkState::Active {
                    connection_id: owner,
                    last_contact,
                } if *owner == connection_id => {
                    *last_contact = Instant::now();
                    true
                }
                _ => false,
            }
        };
        if touched {
            self.notify();
        }
    }

    /// Mark a connection as the queue owner as soon as it starts polling,
    /// before `feed.poll` takes the queue lock.
    ///
    /// A poll that is already reading the queue proves the daemon is
    /// collecting again, so a withdrawal decision serialized behind the queue
    /// lock must observe this connection instead of declaring the link lost.
    /// The notice is not flushed here: only a successful drain does that.
    pub fn queue_poll_started(&self, connection_id: u64) {
        {
            let mut inner = self.lock();
            inner.queue_link = LinkState::active(connection_id, Instant::now());
        }
        self.notify();
    }

    /// Record a successful queue drain. This — never `Attach` or
    /// `WaitForChange` — is what makes a connection the queue owner.
    pub fn queue_drained(self: &Arc<Self>, connection_id: u64) -> Option<DaemonReturnNotice> {
        let mut inner = self.lock();
        inner.queue_link = LinkState::active(connection_id, Instant::now());
        let flushed = self.take_ready_notice(&mut inner);
        drop(inner);
        self.notify();
        flushed
    }

    /// Record a successful history-queue drain. As with the queue, only a
    /// drain establishes presence.
    pub fn history_drained(self: &Arc<Self>, connection_id: u64) -> Option<DaemonReturnNotice> {
        let mut inner = self.lock();
        inner.history_link = LinkState::active(connection_id, Instant::now());
        let flushed = self.take_ready_notice(&mut inner);
        drop(inner);
        self.notify();
        flushed
    }

    fn connection_closed(&self, connection_id: u64) {
        let now = Instant::now();
        let mut changed = false;
        {
            let mut inner = self.lock();
            if let LinkState::Active {
                connection_id: owner,
                last_contact,
            } = inner.queue_link
                && owner == connection_id
            {
                inner.queue_link = LinkState::disconnected(self.since_close(now, last_contact));
                changed = true;
            }
            if let LinkState::Active {
                connection_id: owner,
                last_contact,
            } = inner.history_link
                && owner == connection_id
            {
                inner.history_link = LinkState::disconnected(self.since_close(now, last_contact));
                changed = true;
            }
        }
        if changed {
            self.notify();
        }
    }

    /// The instant a closing link was last heard from. A connection that was
    /// already silent for the whole grace keeps that silence (it is
    /// unavailable at once); a fresh one starts its grace at the close.
    fn since_close(&self, now: Instant, last_contact: Instant) -> Instant {
        if last_contact.elapsed() >= self.grace {
            last_contact
        } else {
            now
        }
    }

    pub fn is_queue_unavailable_now(&self) -> bool {
        self.lock().queue_link.unavailable_at(self.grace)
    }

    pub fn is_history_unavailable_now(&self) -> bool {
        self.lock().history_link.unavailable_at(self.grace)
    }

    /// How long the queue link has been silent, for the refusal payload.
    pub fn queue_unavailable_seconds(&self) -> u64 {
        self.lock().queue_link.silent_seconds()
    }

    pub fn history_unavailable_seconds(&self) -> u64 {
        self.lock().history_link.silent_seconds()
    }

    /// Resolve once the queue link has been unavailable for the whole grace
    /// period. Recomputes whenever any connection changes the state, so a
    /// reconnect during the wait postpones it instead of refusing later.
    pub async fn wait_until_queue_unavailable(&self) {
        self.wait_until(QueueOrHistory::Queue).await
    }

    pub async fn wait_until_history_unavailable(&self) {
        self.wait_until(QueueOrHistory::History).await
    }

    async fn wait_until(&self, link: QueueOrHistory) {
        let mut changed = self.changed.subscribe();
        loop {
            let deadline = {
                let inner = self.lock();
                let state = link.state(&inner);
                if state.unavailable_at(self.grace) {
                    return;
                }
                state.next_unavailable_at(self.grace)
            };
            tokio::select! {
                biased;
                _ = tokio::time::sleep_until(deadline) => {}
                changed = changed.changed() => {
                    if changed.is_err() {
                        return;
                    }
                }
            }
        }
    }

    /// Confirm the queue is unavailable and arm the return notice in the same
    /// lock acquisition. Returns the silence in seconds for the refusal.
    pub fn check_or_arm_queue_unavailable(&self, tool_name: &str) -> Option<u64> {
        self.check_or_arm(tool_name, QueueOrHistory::Queue)
    }

    pub fn check_or_arm_history_unavailable(&self, tool_name: &str) -> Option<u64> {
        self.check_or_arm(tool_name, QueueOrHistory::History)
    }

    fn check_or_arm(&self, tool_name: &str, link: QueueOrHistory) -> Option<u64> {
        let mut inner = self.lock();
        let state = link.state(&inner);
        if !state.unavailable_at(self.grace) {
            return None;
        }
        let seconds = state.silent_seconds();
        self.arm_locked(&mut inner, tool_name, link);
        drop(inner);
        self.notify();
        Some(seconds)
    }

    /// Record one refused tool in the active incident, or start a new incident.
    /// The notice is durable before the caller answers the model, so an
    /// unplanned worker restart during the outage still wakes it later.
    pub fn arm_blocked_tool(
        &self,
        tool_name: &str,
        needs_subagent_queue: bool,
        needs_history_queue: bool,
    ) {
        let mut inner = self.lock();
        self.arm_locked_with_needs(
            &mut inner,
            tool_name,
            NoticeToolKind::Blocked,
            needs_subagent_queue,
            needs_history_queue,
        );
        drop(inner);
        self.notify();
    }

    /// Record a call the daemon claimed before it stopped collecting. Its
    /// outcome is unknown, so the return wake must tell the agent to inspect
    /// state before retrying a mutation.
    pub fn arm_unknown_outcome_tool(&self, tool_name: &str) {
        let mut inner = self.lock();
        self.arm_locked_with_needs(
            &mut inner,
            tool_name,
            NoticeToolKind::UnknownOutcome,
            true,
            false,
        );
        drop(inner);
        self.notify();
    }

    fn arm_locked(&self, inner: &mut PresenceInner, tool_name: &str, link: QueueOrHistory) {
        self.arm_locked_with_needs(
            inner,
            tool_name,
            NoticeToolKind::Blocked,
            link == QueueOrHistory::Queue,
            link == QueueOrHistory::History,
        );
    }

    fn arm_locked_with_needs(
        &self,
        inner: &mut PresenceInner,
        tool_name: &str,
        kind: NoticeToolKind,
        needs_subagent_queue: bool,
        needs_history_queue: bool,
    ) {
        let notice = inner
            .armed_notice
            .get_or_insert_with(|| DaemonReturnNotice {
                incident_id: incident_id(),
                armed_at_ms: chrono::Utc::now().timestamp_millis(),
                blocked_tools: BTreeSet::new(),
                unknown_outcome_tools: BTreeSet::new(),
                needs_subagent_queue: false,
                needs_history_queue: false,
            });
        match kind {
            NoticeToolKind::Blocked => notice.blocked_tools.insert(tool_name.to_owned()),
            NoticeToolKind::UnknownOutcome => {
                notice.unknown_outcome_tools.insert(tool_name.to_owned())
            }
        };
        notice.needs_subagent_queue |= needs_subagent_queue;
        notice.needs_history_queue |= needs_history_queue;
        let notice = notice.clone();
        if let Err(error) = self.persist_notice(&notice) {
            tracing::warn!(%error, "could not write the daemon-return notice");
        }
    }

    fn persist_notice(&self, notice: &DaemonReturnNotice) -> Result<()> {
        let path = self.notice_path();
        let body = serde_json::to_vec_pretty(notice)?;
        mj_core::config::atomic_write(&path, &body)
            .with_context(|| format!("write daemon-return notice {}", path.display()))
    }

    /// Take the armed incident once every queue it depends on is live again.
    /// Taking it here means one connection owns the wake; the caller releases
    /// this lock before journaling it.
    fn take_ready_notice(&self, inner: &mut PresenceInner) -> Option<DaemonReturnNotice> {
        let notice = inner.armed_notice.as_ref()?;
        let ready = (!notice.needs_subagent_queue || inner.queue_link.live(self.grace))
            && (!notice.needs_history_queue || inner.history_link.live(self.grace));
        if ready {
            inner.armed_notice.take()
        } else {
            None
        }
    }

    /// Remove the notice file after the wake was delivered, unless a new
    /// incident was armed while it journaled. The newer incident's file must
    /// stay for its own flush.
    pub fn notice_flushed(&self) {
        let inner = self.lock();
        if inner.armed_notice.is_some() {
            return;
        }
        match std::fs::remove_file(self.notice_path()) {
            Ok(()) => {}
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => {}
            Err(error) => {
                tracing::warn!(%error, "could not remove the daemon-return notice");
            }
        }
        drop(inner);
    }

    /// Put back an incident whose wake could not be journaled. A newer incident
    /// that was armed meanwhile keeps its own place.
    pub fn restore_notice(&self, notice: DaemonReturnNotice) {
        let mut inner = self.lock();
        if inner.armed_notice.is_some() {
            return;
        }
        if let Err(error) = self.persist_notice(&notice) {
            tracing::warn!(%error, "could not rewrite the daemon-return notice");
        }
        inner.armed_notice = Some(notice);
    }
}

/// Which retry guidance a tool needs in the daemon-return wake.
#[derive(Clone, Copy, PartialEq, Eq)]
enum NoticeToolKind {
    /// Refused before the daemon could execute it; safe to retry.
    Blocked,
    /// Claimed before the daemon stopped; its outcome is unknown.
    UnknownOutcome,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum QueueOrHistory {
    Queue,
    History,
}

impl QueueOrHistory {
    fn state(self, inner: &PresenceInner) -> LinkState {
        match self {
            Self::Queue => inner.queue_link,
            Self::History => inner.history_link,
        }
    }
}

fn incident_id() -> String {
    // A notice must still be armable when the OS entropy source fails; the
    // incident only needs to be unique among this worker's own wakes.
    mj_core::state::new_session_id().unwrap_or_else(|_| {
        format!(
            "incident-{}-{}",
            std::process::id(),
            chrono::Utc::now().timestamp_millis()
        )
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::time::advance;

    fn test_presence(root: &Path, grace: Duration) -> Arc<DaemonPresence> {
        Arc::new(DaemonPresence::open_with_grace(root, grace))
    }

    #[tokio::test(start_paused = true)]
    async fn daemon_presence_keeps_a_thirty_second_restart_transparent() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let connection = presence.connect();
        assert!(presence.queue_drained(connection.connection_id()).is_none());
        assert!(!presence.is_queue_unavailable_now());
        drop(connection);

        // Opening SQLite plus recovery plus SSH connect takes 10–35 s.
        advance(Duration::from_secs(30)).await;
        assert!(!presence.is_queue_unavailable_now());
        assert!(
            presence
                .check_or_arm_queue_unavailable("spawn_worker")
                .is_none()
        );
        assert!(!root.path().join(DAEMON_RETURN_NOTICE_FILE).exists());

        let reconnected = presence.connect();
        assert!(
            presence
                .queue_drained(reconnected.connection_id())
                .is_none()
        );
        assert!(!presence.is_queue_unavailable_now());
    }

    #[tokio::test(start_paused = true)]
    async fn daemon_presence_reports_unavailable_after_the_grace_and_arms_one_incident() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let connection = presence.connect();
        presence.queue_drained(connection.connection_id());
        drop(connection);

        advance(DAEMON_UNAVAILABLE_GRACE).await;
        assert!(presence.is_queue_unavailable_now());
        assert_eq!(
            presence.check_or_arm_queue_unavailable("spawn_worker"),
            Some(45)
        );
        assert_eq!(
            presence.check_or_arm_queue_unavailable("list_agents"),
            Some(45)
        );
        let file = root.path().join(DAEMON_RETURN_NOTICE_FILE);
        let notice: DaemonReturnNotice =
            serde_json::from_slice(&std::fs::read(&file).unwrap()).unwrap();
        assert_eq!(
            notice.blocked_tools,
            BTreeSet::from(["spawn_worker".into(), "list_agents".into()])
        );
        assert!(notice.needs_subagent_queue);
        assert!(!notice.needs_history_queue);

        // A worker restarted during the outage still knows what it owes.
        drop(presence);
        let reopened = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let connection = reopened.connect();
        let flushed = reopened.queue_drained(connection.connection_id());
        assert_eq!(
            flushed.as_ref().map(|notice| notice.incident_id.as_str()),
            Some(notice.incident_id.as_str())
        );
        reopened.notice_flushed();
        assert!(!file.exists());
        assert!(reopened.queue_drained(connection.connection_id()).is_none());
    }

    #[tokio::test(start_paused = true)]
    async fn daemon_presence_detects_a_half_open_connection_without_an_exit() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let connection = presence.connect();
        presence.queue_drained(connection.connection_id());
        // An SSH proxy whose host lost power stays open with no traffic.
        advance(Duration::from_secs(44)).await;
        assert!(!presence.is_queue_unavailable_now());
        let waiter = mj_core::runtime::spawn({
            let presence = presence.clone();
            async move { presence.wait_until_queue_unavailable().await }
        });
        tokio::task::yield_now().await;
        assert!(!waiter.is_finished());
        advance(Duration::from_secs(1)).await;
        waiter.await.unwrap();
        assert!(presence.is_queue_unavailable_now());
        drop(connection);
    }

    #[tokio::test(start_paused = true)]
    async fn daemon_presence_ignores_readiness_probes_and_keeps_history_alive_across_pages() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let history = presence.connect();
        presence.history_drained(history.connection_id());
        let probe = presence.connect();
        presence.request_seen(probe.connection_id());
        presence.queue_wait_seen(probe.connection_id());
        assert!(!presence.is_queue_unavailable_now());
        assert!(!presence.is_history_unavailable_now());

        // A multi-page Attach replay sends no HistoryRequests, but every
        // request on the history connection keeps mj-memory available.
        for _ in 0..4 {
            advance(Duration::from_secs(30)).await;
            presence.request_seen(history.connection_id());
            assert!(!presence.is_history_unavailable_now());
        }
        assert!(
            presence
                .check_or_arm_history_unavailable("search_history")
                .is_none()
        );
        advance(DAEMON_UNAVAILABLE_GRACE).await;
        assert!(presence.is_history_unavailable_now());
        assert_eq!(
            presence.check_or_arm_history_unavailable("search_history"),
            Some(45)
        );
    }

    #[tokio::test(start_paused = true)]
    async fn daemon_presence_flushes_one_coalesced_notice_after_every_required_queue_resumes() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let connection = presence.connect();
        drop(connection);
        advance(DAEMON_UNAVAILABLE_GRACE).await;
        presence.arm_blocked_tool("spawn_worker", true, false);
        presence.arm_blocked_tool("search_history", false, true);
        let file = root.path().join(DAEMON_RETURN_NOTICE_FILE);
        assert!(file.exists());

        let queue = presence.connect();
        assert!(presence.queue_drained(queue.connection_id()).is_none());
        assert!(file.exists(), "history is still not collecting");
        let history = presence.connect();
        let flushed = presence
            .history_drained(history.connection_id())
            .expect("both required queues are live");
        assert_eq!(
            flushed.blocked_tools,
            BTreeSet::from(["spawn_worker".into(), "search_history".into()])
        );
        presence.notice_flushed();
        assert!(!file.exists());
    }

    #[tokio::test(start_paused = true)]
    async fn daemon_presence_keeps_a_notice_armed_during_a_concurrent_flush() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let connection = presence.connect();
        drop(connection);
        advance(DAEMON_UNAVAILABLE_GRACE).await;
        presence.arm_blocked_tool("spawn_worker", true, false);
        let queue = presence.connect();
        let flushed = presence
            .queue_drained(queue.connection_id())
            .expect("queue resumed");

        // A fresh outage starts a new incident while the first wake journals.
        advance(DAEMON_UNAVAILABLE_GRACE).await;
        presence.arm_blocked_tool("list_agents", true, false);
        presence.notice_flushed();
        let file = root.path().join(DAEMON_RETURN_NOTICE_FILE);
        assert!(file.exists(), "the newer incident keeps its notice");
        let notice: DaemonReturnNotice =
            serde_json::from_slice(&std::fs::read(&file).unwrap()).unwrap();
        assert_ne!(notice.incident_id, flushed.incident_id);
        assert_eq!(notice.blocked_tools, BTreeSet::from(["list_agents".into()]));
    }

    #[tokio::test(start_paused = true)]
    async fn daemon_presence_separates_blocked_from_unknown_outcome_tools() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        presence.arm_blocked_tool("spawn_worker", true, false);
        presence.arm_unknown_outcome_tool("send_message");
        let file = root.path().join(DAEMON_RETURN_NOTICE_FILE);
        let notice: DaemonReturnNotice =
            serde_json::from_slice(&std::fs::read(&file).unwrap()).unwrap();
        assert_eq!(
            notice.blocked_tools,
            BTreeSet::from(["spawn_worker".into()]),
            "an unclaimed refusal is retryable"
        );
        assert_eq!(
            notice.unknown_outcome_tools,
            BTreeSet::from(["send_message".into()]),
            "a claimed call is not safe to blind-retry"
        );
        assert!(notice.needs_subagent_queue);
        assert!(!notice.needs_history_queue);
    }

    /// A half-open connection that closes only after its silence already
    /// outlived the grace must stay unavailable at once; a fresh connection
    /// still starts a full grace period when it closes.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_keeps_a_stale_connections_silence_when_it_closes() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let stale = presence.connect();
        presence.queue_drained(stale.connection_id());
        presence.history_drained(stale.connection_id());
        tokio::time::advance(DAEMON_UNAVAILABLE_GRACE).await;
        assert!(presence.is_queue_unavailable_now());
        assert!(presence.is_history_unavailable_now());

        // EOF finally arrives after the whole grace: it must not restart the
        // clock, or a dead SSH proxy would hide for another 45 s.
        drop(stale);
        assert!(presence.is_queue_unavailable_now());
        assert!(presence.is_history_unavailable_now());
        assert!(
            presence
                .check_or_arm_queue_unavailable("spawn_worker")
                .is_some()
        );

        let fresh = presence.connect();
        presence.queue_drained(fresh.connection_id());
        drop(fresh);
        tokio::time::advance(DAEMON_UNAVAILABLE_GRACE - Duration::from_secs(1)).await;
        assert!(
            !presence.is_queue_unavailable_now(),
            "a fresh close keeps the full grace"
        );
        tokio::time::advance(Duration::from_secs(1)).await;
        assert!(presence.is_queue_unavailable_now());
    }

    #[tokio::test(start_paused = true)]
    async fn daemon_presence_restores_a_notice_whose_wake_failed() {
        let root = tempfile::tempdir().unwrap();
        let presence = test_presence(root.path(), DAEMON_UNAVAILABLE_GRACE);
        let connection = presence.connect();
        drop(connection);
        advance(DAEMON_UNAVAILABLE_GRACE).await;
        presence.arm_blocked_tool("spawn_worker", true, false);
        let queue = presence.connect();
        let flushed = presence
            .queue_drained(queue.connection_id())
            .expect("queue resumed");
        presence.restore_notice(flushed.clone());
        let file = root.path().join(DAEMON_RETURN_NOTICE_FILE);
        let notice: DaemonReturnNotice =
            serde_json::from_slice(&std::fs::read(&file).unwrap()).unwrap();
        assert_eq!(notice.incident_id, flushed.incident_id);

        // A later drain takes the restored incident again.
        let next = presence
            .queue_drained(queue.connection_id())
            .expect("a later drain flushes the restored incident");
        assert_eq!(next.incident_id, flushed.incident_id);
    }
}
