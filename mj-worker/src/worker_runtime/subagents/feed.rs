//! Per-connection replication. The durable queue remains the only work owner.
use super::*;

#[derive(Default)]
pub(in crate::worker_runtime) struct SubagentFeed {
    known: BTreeMap<String, SubagentQueueChange>,
    pending: Option<SubagentQueuePage>,
    sequence: u64,
    pending_generation: Option<u64>,
    known_generation: Option<u64>,
}

impl SubagentFeed {
    /// Whether the queue holds a generation this connection has not been
    /// given in full.
    pub fn has_unpolled(&self, endpoint: &SubagentEndpoint) -> bool {
        let generation = endpoint
            .state
            .lock()
            .expect("sub-agent queue lock poisoned")
            .generation;
        self.known_generation != Some(generation)
    }

    pub fn poll(
        &mut self,
        endpoint: Option<&SubagentEndpoint>,
        acknowledged: Option<u64>,
    ) -> Result<SubagentQueuePage> {
        if let Some(page) = &self.pending {
            if acknowledged != Some(page.sequence) {
                return Ok(page.clone());
            }
            let receipts = page
                .changes
                .iter()
                .filter_map(|change| match change {
                    SubagentQueueChange::Completed(receipt) => Some(receipt.request_id.clone()),
                    _ => None,
                })
                .collect::<Vec<_>>();
            if let Some(endpoint) = endpoint {
                endpoint.acknowledge_replies(&receipts, false)?;
            }
            for change in &page.changes {
                match change {
                    SubagentQueueChange::Retired { request_id } => {
                        self.known.remove(request_id);
                    }
                    _ => {
                        self.known
                            .insert(change.request_id().to_owned(), change.clone());
                    }
                }
            }
            if !page.has_more {
                self.known_generation = self.pending_generation;
            }
            self.pending = None;
        }
        let mut current = BTreeMap::new();
        let mut peer_accepted_request_ids = Vec::new();
        self.pending_generation = None;
        if let Some(endpoint) = endpoint {
            let mut state = endpoint
                .state
                .lock()
                .expect("sub-agent queue lock poisoned");
            state.collections.count += 1;
            state.collections.last = Some(Instant::now());
            self.pending_generation = Some(state.generation);
            // A peer-routed request keeps its mailbox route until the daemon
            // completes it, so publish it with every page, including an
            // unchanged one: generation bumped when it was accepted, and the
            // daemon may reconnect only after that page was acknowledged.
            // A brand-new in-flight peer send is hidden until its guard
            // settles, so the daemon cannot claim it with a stale route.
            peer_accepted_request_ids = state
                .peer_accepted_requests
                .union(&state.peer_mailbox_routed_requests)
                .filter(|id| {
                    state.requests.contains_key(*id)
                        && (!state.peer_send_in_flight.contains(*id)
                            || self.known.contains_key(*id))
                })
                .cloned()
                .collect();
            if self.known_generation == Some(state.generation) {
                let page = SubagentQueuePage {
                    sequence: self.sequence + 1,
                    changes: Vec::new(),
                    has_more: false,
                    peer_accepted_request_ids,
                };
                self.sequence = page.sequence;
                self.pending = Some(page.clone());
                return Ok(page);
            }
            for request in state.requests.values() {
                if state.peer_send_in_flight.contains(&request.request_id)
                    && !self.known.contains_key(&request.request_id)
                {
                    // Hide a brand-new peer submission until its durable route
                    // commitment settles; the guard's generation bump
                    // republishes it.
                    continue;
                }
                current.insert(
                    request.request_id.clone(),
                    SubagentQueueChange::Request(request.clone()),
                );
            }
            for receipt in state.completions.values() {
                current.insert(
                    receipt.request_id.clone(),
                    SubagentQueueChange::Completed(receipt.clone()),
                );
            }
        }
        let changes = current
            .iter()
            .filter(|(id, value)| self.known.get(*id) != Some(*value))
            .map(|(_, change)| change.clone())
            .chain(
                self.known
                    .keys()
                    .filter(|id| !current.contains_key(*id))
                    .map(|id| SubagentQueueChange::Retired {
                        request_id: id.clone(),
                    }),
            );
        let mut page = SubagentQueuePage {
            sequence: self.sequence + 1,
            changes: Vec::new(),
            has_more: false,
            peer_accepted_request_ids,
        };
        let mut bytes = 1024;
        for change in changes {
            let size = serde_json::to_vec(&change)?.len() + 1;
            anyhow::ensure!(
                size + 1024 <= mj_core::relay::RELAY_REPLAY_BYTE_BUDGET,
                "sub-agent queue entry exceeds the page budget"
            );
            if bytes + size > mj_core::relay::RELAY_REPLAY_BYTE_BUDGET {
                page.has_more = true;
                break;
            }
            bytes += size;
            page.changes.push(change);
        }
        self.sequence = page.sequence;
        self.pending = Some(page.clone());
        Ok(page)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_core::subagent::SubagentToolAction;

    #[test]
    fn queue_changes_are_byte_bounded_and_completion_during_paging_is_not_lost() {
        let directory = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        for i in 0..12 {
            endpoint
                .enqueue(SubagentToolRequest {
                    originating_command_id: None,
                    request_id: format!("request-{i:02}"),
                    created_at_ms: i,
                    action: SubagentToolAction::SendMessage {
                        child_session_id: "child".into(),
                        message: "λ".repeat(450_000),
                    },
                })
                .unwrap();
        }
        // Preparation can expose no endpoint before opening a persisted queue.
        // Its initial generation must not be mistaken for an observed empty one.
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        let mut feed = SubagentFeed::default();
        let preparing = feed.poll(None, None).unwrap();
        let first = feed
            .poll(Some(&endpoint), Some(preparing.sequence))
            .unwrap();
        assert!(first.has_more);
        assert_eq!(first, feed.poll(Some(&endpoint), None).unwrap());
        let first_id = first.changes[0].request_id().to_owned();
        endpoint
            .complete(SubagentToolResult {
                request_id: first_id.clone(),
                completed_at_ms: 20,
                is_error: false,
                message: "completed while its request page was in flight".into(),
            })
            .unwrap();
        let mut seen = BTreeMap::new();
        let mut page = first;
        loop {
            assert!(
                serde_json::to_vec(&page).unwrap().len() < mj_core::relay::RELAY_REPLAY_BYTE_BUDGET
            );
            for change in &page.changes {
                seen.insert(change.request_id().to_owned(), change.clone());
            }
            let more = page.has_more;
            page = feed.poll(Some(&endpoint), Some(page.sequence)).unwrap();
            if !more {
                break;
            }
        }
        assert_eq!(seen.len(), 12);
        assert!(matches!(seen[&first_id], SubagentQueueChange::Completed(_)));
        assert!(page.changes.is_empty());
    }

    /// A brand-new in-flight peer send is hidden from the daemon until its
    /// guard settles; the guard's generation bump republishes it together with
    /// the committed mailbox route.
    #[tokio::test]
    async fn an_in_flight_peer_send_is_hidden_then_published_on_release() {
        let directory = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        endpoint
            .enqueue(SubagentToolRequest {
                originating_command_id: None,
                request_id: "peer-send".into(),
                created_at_ms: 1,
                action: SubagentToolAction::SendMessage {
                    child_session_id: "child".into(),
                    message: "keep going".into(),
                },
            })
            .unwrap();
        let mut generations = endpoint.generations();
        {
            let mut state = endpoint.state.lock().unwrap();
            state.peer_send_in_flight.insert("peer-send".into());
            state
                .peer_mailbox_routed_requests
                .insert("peer-send".into());
        }
        let guard = endpoint.peer_send_guard("peer-send");
        let mut feed = SubagentFeed::default();
        let hidden = feed.poll(Some(&endpoint), None).unwrap();
        assert!(
            hidden
                .changes
                .iter()
                .all(|change| change.request_id() != "peer-send"),
            "an unsettled peer submission must stay invisible"
        );
        assert!(hidden.peer_accepted_request_ids.is_empty());

        drop(guard);
        tokio::time::timeout(Duration::from_secs(1), generations.changed())
            .await
            .expect("the guard drop wakes the generation watch")
            .expect("the generation watch stays open");
        let published = feed.poll(Some(&endpoint), Some(hidden.sequence)).unwrap();
        assert!(
            published
                .changes
                .iter()
                .any(|change| change.request_id() == "peer-send")
        );
        assert_eq!(
            published.peer_accepted_request_ids,
            vec!["peer-send".to_owned()],
            "the durable mailbox route is published with the request"
        );
    }

    /// Every page, including an unchanged one, carries the peer-accepted
    /// request IDs still queued for the daemon's catch-up.
    #[test]
    fn peer_accepted_requests_are_published_with_queued_requests() {
        let directory = tempfile::tempdir().unwrap();
        let endpoint = SubagentEndpoint::open(directory.path()).unwrap();
        for id in ["accepted", "plain"] {
            endpoint
                .enqueue(SubagentToolRequest {
                    originating_command_id: None,
                    request_id: id.into(),
                    created_at_ms: 1,
                    action: SubagentToolAction::ListAgents,
                })
                .unwrap();
        }
        endpoint
            .state
            .lock()
            .unwrap()
            .peer_accepted_requests
            .insert("accepted".into());

        let mut feed = SubagentFeed::default();
        let page = feed.poll(Some(&endpoint), None).unwrap();
        assert_eq!(page.peer_accepted_request_ids, vec!["accepted".to_owned()]);
        // A reconnecting daemon that last acknowledged this page still needs
        // the fact, so an unchanged generation resends it.
        let unchanged = feed.poll(Some(&endpoint), Some(page.sequence)).unwrap();
        assert_eq!(
            unchanged.peer_accepted_request_ids,
            vec!["accepted".to_owned()]
        );

        endpoint
            .complete(SubagentToolResult {
                request_id: "accepted".into(),
                completed_at_ms: 2,
                is_error: false,
                message: "done".into(),
            })
            .unwrap();
        let completed = feed
            .poll(Some(&endpoint), Some(unchanged.sequence))
            .unwrap();
        assert!(
            completed.peer_accepted_request_ids.is_empty(),
            "a completed request needs no catch-up route"
        );
    }
}
