//! Transient history requests. No history payload is written to worker state.
use std::collections::BTreeMap;
use std::sync::{Arc, Mutex};
use std::time::Instant;

use anyhow::{Context, Result, ensure};
use mj_core::history::*;
use tokio::sync::oneshot;

struct Pending {
    request: HistoryRequest,
    expires: Instant,
    reply: oneshot::Sender<HistoryResult>,
}

#[derive(Clone)]
pub(super) struct HistoryEndpoint {
    pending: Arc<Mutex<BTreeMap<String, Pending>>>,
    permits: Arc<tokio::sync::Semaphore>,
    /// Set by the worker startup once daemon connections are tracked. Tests
    /// that drive history directly leave it absent.
    presence: Option<Arc<super::daemon_presence::DaemonPresence>>,
}

impl Default for HistoryEndpoint {
    fn default() -> Self {
        Self {
            pending: Default::default(),
            permits: Arc::new(tokio::sync::Semaphore::new(MAX_PENDING)),
            presence: None,
        }
    }
}

impl HistoryEndpoint {
    pub(super) fn set_presence(&mut self, presence: Arc<super::daemon_presence::DaemonPresence>) {
        self.presence = Some(presence);
    }
}

impl HistoryEndpoint {
    #[cfg(test)]
    pub fn requests(&self) -> Vec<HistoryRequest> {
        self.requests_for_protocol(mj_core::relay::RELAY_PROTOCOL_VERSION)
    }

    /// Pending requests a controller speaking `protocol_version` can parse.
    /// A controller older than a request's feature would fail to deserialize the
    /// whole `HistoryRequests` reply or answer with a misleading error, so such
    /// requests are failed here and never listed.
    pub fn requests_for_protocol(&self, protocol_version: u32) -> Vec<HistoryRequest> {
        let mut pending = self.pending.lock().expect("history queue lock poisoned");
        pending.retain(|_, entry| entry.expires > Instant::now() && !entry.reply.is_closed());
        let unsupported: Vec<(String, u32, &'static str)> = pending
            .iter()
            .filter_map(|(id, entry)| {
                let (required, feature) = entry.request.query.protocol_requirement();
                (protocol_version < required).then(|| (id.clone(), required, feature))
            })
            .collect();
        for (id, required, feature) in unsupported {
            if let Some(entry) = pending.remove(&id) {
                let mut message = format!(
                    "{feature} requires controller relay protocol {required} (connected controller uses {protocol_version}); upgrade or restart the daemon"
                );
                if required == mj_core::relay::RELAY_READ_SESSION_V2_PROTOCOL {
                    message.push_str(
                        ", or retry without tail, before, max_message_chars, role=\"dialogue\", or \"self\"",
                    );
                }
                if entry
                    .reply
                    .send(HistoryResult::failed(id, message))
                    .is_err()
                {
                    tracing::debug!("history caller disconnected before its response");
                }
            }
        }
        pending
            .values()
            .map(|entry| entry.request.clone())
            .collect()
    }

    pub fn complete(&self, result: HistoryResult) {
        if let Some(entry) = self
            .pending
            .lock()
            .expect("history queue lock poisoned")
            .remove(&result.request_id)
            && entry.reply.send(result).is_err()
        {
            tracing::debug!("history caller disconnected before its response");
        }
    }

    pub async fn query(&self, query: HistoryQuery) -> Result<HistoryResult> {
        query.validate()?;
        let tool = query.tool_name();
        // Answer in 0 ms once the daemon has been silent for the grace
        // period; the durable return notice wakes the model after reconnect.
        if let Some(presence) = &self.presence
            && let Some(seconds) = presence.check_or_arm_history_unavailable(tool)
        {
            return Err(mj_core::history::HistoryDaemonUnavailable::new(tool, seconds).into());
        }
        let _permit = self
            .permits
            .try_acquire()
            .context("too many pending history queries; retry shortly")?;
        let id = mj_core::state::new_session_id()?;
        let deadline = tokio::time::Instant::now() + QUERY_TIMEOUT;
        let (reply, received) = oneshot::channel();
        {
            let mut pending = self.pending.lock().expect("history queue lock poisoned");
            pending.retain(|_, entry| entry.expires > Instant::now() && !entry.reply.is_closed());
            ensure!(
                pending.len() < MAX_PENDING,
                "too many pending history queries; retry shortly"
            );
            pending.insert(
                id.clone(),
                Pending {
                    request: HistoryRequest {
                        request_id: id.clone(),
                        query,
                    },
                    expires: deadline.into_std(),
                    reply,
                },
            );
        }
        struct Cleanup(HistoryEndpoint, String);
        impl Drop for Cleanup {
            fn drop(&mut self) {
                self.0
                    .pending
                    .lock()
                    .expect("history queue lock poisoned")
                    .remove(&self.1);
            }
        }
        let _cleanup = Cleanup(self.clone(), id);
        let timed_out =
            || anyhow::anyhow!("history query timed out; controller may be disconnected");
        match &self.presence {
            Some(presence) => {
                tokio::pin!(received);
                loop {
                    tokio::select! {
                        biased;
                        result = tokio::time::timeout_at(deadline, &mut received) => {
                            break result
                                .with_context(timed_out)?
                                .context("history response channel closed");
                        }
                        _ = presence.wait_until_history_unavailable() => {
                            // A reconnect during the wait keeps the query
                            // pending; only a link still silent may refuse.
                            if !presence.is_history_unavailable_now() {
                                continue;
                            }
                            // Dropping the pending query on return releases
                            // its capacity; a read has no side effect to undo.
                            let seconds = presence.history_unavailable_seconds();
                            presence.arm_blocked_tool(tool, false, true);
                            return Err(
                                mj_core::history::HistoryDaemonUnavailable::new(tool, seconds)
                                    .into(),
                            );
                        }
                    }
                }
            }
            None => tokio::time::timeout_at(deadline, received)
                .await
                .with_context(timed_out)?
                .context("history response channel closed"),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[tokio::test(start_paused = true)]
    async fn disconnected_controller_queries_expire_and_release_capacity() {
        let endpoint = HistoryEndpoint::default();
        let mut tasks = Vec::new();
        for _ in 0..MAX_PENDING {
            let endpoint = endpoint.clone();
            tasks.push(mj_core::runtime::spawn(async move {
                endpoint
                    .query(HistoryQuery::GetSessionBrief {
                        session_id: "session".into(),
                        max_chars: 16_000,
                    })
                    .await
            }));
        }
        while endpoint.requests().len() != MAX_PENDING {
            tokio::task::yield_now().await;
        }
        assert!(
            endpoint
                .query(HistoryQuery::GetSessionBrief {
                    session_id: "session".into(),
                    max_chars: 16_000,
                },)
                .await
                .unwrap_err()
                .to_string()
                .contains("too many")
        );
        tokio::time::advance(QUERY_TIMEOUT + std::time::Duration::from_secs(1)).await;
        for task in tasks {
            assert!(
                task.await
                    .unwrap()
                    .unwrap_err()
                    .to_string()
                    .contains("timed out")
            );
        }
        assert!(endpoint.requests().is_empty());
        assert_eq!(endpoint.permits.available_permits(), MAX_PENDING);
    }
    #[tokio::test]
    async fn history_replies_are_delivered_and_cancelled_requests_do_not_accumulate() {
        let endpoint = HistoryEndpoint::default();
        let request = HistoryQuery::SearchSessions {
            query: "needle".into(),
            limit: 20,
        };
        let cloned = endpoint.clone();
        let pending = mj_core::runtime::spawn(async move { cloned.query(request).await });
        let requests = loop {
            let requests = endpoint.requests();
            if !requests.is_empty() {
                break requests;
            }
            tokio::task::yield_now().await;
        };
        endpoint.complete(HistoryResult {
            request_id: requests[0].request_id.clone(),
            value: serde_json::json!({"text":"x".repeat(100_000)}),
            is_error: false,
        });
        assert_eq!(
            pending.await.unwrap().unwrap().value["text"]
                .as_str()
                .unwrap()
                .len(),
            100_000
        );
        assert!(endpoint.requests().is_empty());
        let cloned = endpoint.clone();
        let pending = mj_core::runtime::spawn(async move {
            cloned
                .query(HistoryQuery::GetSessionBrief {
                    session_id: "session".into(),
                    max_chars: 16_000,
                })
                .await
        });
        while endpoint.requests().is_empty() {
            tokio::task::yield_now().await;
        }
        pending.abort();
        assert!(pending.await.unwrap_err().is_cancelled());
        assert!(endpoint.requests().is_empty());
    }

    #[tokio::test]
    async fn older_controllers_get_search_history_failed_and_still_poll_legacy_requests() {
        let endpoint = HistoryEndpoint::default();
        let search = {
            let endpoint = endpoint.clone();
            mj_core::runtime::spawn(async move {
                endpoint
                    .query(HistoryQuery::SearchHistory {
                        query: "needle".into(),
                        session_ids: None,
                        session_id: None,
                        role: None,
                        order: None,
                        limit: 20,
                        context_messages: 0,
                        max_chars: 16_000,
                        cursor: None,
                    })
                    .await
            })
        };
        let legacy = {
            let endpoint = endpoint.clone();
            mj_core::runtime::spawn(async move {
                endpoint
                    .query(HistoryQuery::SearchSessions {
                        query: "needle".into(),
                        limit: 20,
                    })
                    .await
            })
        };
        while endpoint.requests().len() != 2 {
            tokio::task::yield_now().await;
        }
        let older = mj_core::relay::RELAY_SEARCH_HISTORY_PROTOCOL - 1;
        let listed = endpoint.requests_for_protocol(older);
        assert_eq!(listed.len(), 1);
        assert!(matches!(
            listed[0].query,
            HistoryQuery::SearchSessions { .. }
        ));
        // The reply serializes with only variants an older controller knows.
        let wire = serde_json::to_string(&listed).unwrap();
        assert!(!wire.contains("search_history"));
        let failed = search.await.unwrap().unwrap();
        assert!(failed.is_error);
        let error = failed.value["error"].as_str().unwrap();
        assert!(
            error.contains("requires controller relay protocol 92"),
            "{error}"
        );
        assert!(error.contains("connected controller uses 91"), "{error}");
        assert!(!legacy.is_finished());
        endpoint.complete(HistoryResult {
            request_id: listed[0].request_id.clone(),
            value: serde_json::json!({"ok": true}),
            is_error: false,
        });
        assert!(!legacy.await.unwrap().unwrap().is_error);
        assert!(endpoint.requests().is_empty());
    }

    #[tokio::test]
    async fn protocol_92_controllers_get_plain_reads_but_fail_protocol_94_reads_with_a_retry_hint()
    {
        let endpoint = HistoryEndpoint::default();
        let read = |tail: bool| {
            let endpoint = endpoint.clone();
            mj_core::runtime::spawn(async move {
                endpoint
                    .query(HistoryQuery::ReadSession {
                        session_id: "session".into(),
                        start: 0,
                        offset: 0,
                        role: None,
                        limit: 20,
                        max_chars: 16_000,
                        tail,
                        before: None,
                        max_message_chars: None,
                    })
                    .await
            })
        };
        let plain = read(false);
        let tailed = read(true);
        while endpoint.requests().len() != 2 {
            tokio::task::yield_now().await;
        }
        let listed = endpoint.requests_for_protocol(mj_core::relay::RELAY_SEARCH_HISTORY_PROTOCOL);
        assert_eq!(listed.len(), 1);
        // Plain reads serialize without the protocol-94 keys an older controller rejects.
        let wire = serde_json::to_string(&listed).unwrap();
        assert!(
            !wire.contains("tail") && !wire.contains("max_message_chars"),
            "{wire}"
        );
        let failed = tailed.await.unwrap().unwrap();
        assert!(failed.is_error);
        let error = failed.value["error"].as_str().unwrap();
        assert!(
            error.contains("requires controller relay protocol 94"),
            "{error}"
        );
        assert!(error.contains("connected controller uses 92"), "{error}");
        assert!(
            error.contains("retry without tail, before, max_message_chars"),
            "{error}"
        );
        assert!(!plain.is_finished());
        endpoint.complete(HistoryResult {
            request_id: listed[0].request_id.clone(),
            value: serde_json::json!({"ok": true}),
            is_error: false,
        });
        assert!(!plain.await.unwrap().unwrap().is_error);
    }

    /// Once the daemon has been silent for the whole grace, `mj-memory`
    /// answers in 0 ms with a typed refusal and records the return notice.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_refuses_an_unavailable_history_query_immediately() {
        use crate::worker_runtime::daemon_presence::{DAEMON_RETURN_NOTICE_FILE, DaemonPresence};
        use mj_core::history::HistoryDaemonUnavailable;

        let directory = tempfile::tempdir().unwrap();
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            std::time::Duration::from_secs(45),
        ));
        let mut endpoint = HistoryEndpoint::default();
        endpoint.set_presence(presence);
        tokio::time::advance(std::time::Duration::from_secs(45)).await;

        let started = tokio::time::Instant::now();
        let error = endpoint
            .query(HistoryQuery::SearchHistory {
                query: "needle".into(),
                session_ids: None,
                session_id: None,
                role: None,
                order: None,
                limit: 20,
                context_messages: 0,
                max_chars: 16_000,
                cursor: None,
            })
            .await
            .unwrap_err();
        assert_eq!(started.elapsed(), std::time::Duration::ZERO);
        let unavailable = error
            .downcast_ref::<HistoryDaemonUnavailable>()
            .expect("a daemon outage is a typed history refusal");
        assert_eq!(unavailable.tool, "search_history");
        assert!(unavailable.daemon_disconnected_seconds >= 45);
        let value = unavailable.value();
        assert_eq!(value["status"], "daemon_unavailable");
        assert_eq!(value["accepted"], false);
        assert_eq!(value["will_notify_on_return"], true);
        assert!(endpoint.requests().is_empty());
        assert_eq!(endpoint.permits.available_permits(), MAX_PENDING);
        assert!(directory.path().join(DAEMON_RETURN_NOTICE_FILE).exists());
    }

    /// A query inserted before the outage waits through a routine 30-second
    /// restart and is dropped, without a side effect, once the grace passes.
    #[tokio::test(start_paused = true)]
    async fn daemon_presence_drops_a_pending_history_query_at_the_grace() {
        use crate::worker_runtime::daemon_presence::{DAEMON_RETURN_NOTICE_FILE, DaemonPresence};
        use mj_core::history::HistoryDaemonUnavailable;

        let directory = tempfile::tempdir().unwrap();
        let presence = Arc::new(DaemonPresence::open_with_grace(
            directory.path(),
            std::time::Duration::from_secs(45),
        ));
        let mut endpoint = HistoryEndpoint::default();
        endpoint.set_presence(presence);
        let cloned = endpoint.clone();
        let pending = mj_core::runtime::spawn(async move {
            cloned
                .query(HistoryQuery::GetSessionBrief {
                    session_id: "session".into(),
                    max_chars: 16_000,
                })
                .await
        });
        while endpoint.requests().is_empty() {
            tokio::task::yield_now().await;
        }
        tokio::time::advance(std::time::Duration::from_secs(30)).await;
        assert!(
            !pending.is_finished(),
            "a routine restart must not drop the query"
        );
        tokio::time::advance(std::time::Duration::from_secs(15)).await;
        let error = pending.await.unwrap().unwrap_err();
        let unavailable = error
            .downcast_ref::<HistoryDaemonUnavailable>()
            .expect("the outage ends the query with a typed refusal");
        assert_eq!(unavailable.tool, "get_session_brief");
        assert!(unavailable.daemon_disconnected_seconds >= 45);
        assert!(endpoint.requests().is_empty());
        assert_eq!(endpoint.permits.available_permits(), MAX_PENDING);
        assert!(directory.path().join(DAEMON_RETURN_NOTICE_FILE).exists());
    }
}
