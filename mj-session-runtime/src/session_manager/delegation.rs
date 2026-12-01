//! Direct control observations. Dashboard backpressure cannot delay this feed.
use super::*;
use mj_core::state::MaterializedTurnOutcome;
use mj_core::subagent::SubagentToolRequest;

#[derive(Clone, Debug, PartialEq)]
pub struct DelegationObservation {
    pub requests: mj_core::snapshot_map::SharedSnapshot<Vec<SubagentToolRequest>>,
    /// Requests a colocated target worker already accepted. The daemon keeps
    /// their mailbox route even if the target protocol is not published yet.
    pub peer_accepted: std::collections::BTreeSet<String>,
    pub completed: Vec<String>,
    /// Present only once the worker has resolved this ending, including its
    /// assessment and retries. Completion cannot observe an intermediate stop.
    pub outcome: Option<MaterializedTurnOutcome>,
    pub in_flight: Vec<String>,
    pub credential_signal: Option<CredentialSyncSignal>,
    /// Whether the processes the last turn left running are still alive, as
    /// the worker published it. A change re-evaluates a held child.
    pub work_liveness: Option<mj_core::work_facts::WorkLiveness>,
    /// Mailbox events the worker accepted and has not handed to the agent. A
    /// child's park waits for its report to leave this list, so its change is
    /// an observation of the parent.
    pub undelivered_mailbox_event_keys: Vec<String>,
    /// When a background task settled and a harness turn of the session's own
    /// may be about to open (see [`mj_core::activity::turn_imminent`]). While
    /// this is in the future, a held child's "processes exited" wake waits for
    /// that turn instead of racing it with a prompt. `None` when no such turn
    /// is expected.
    pub turn_imminent_until_ms: Option<i64>,
}

/// When a harness turn of the session's own may be about to open, from the
/// worker's published facts: one millisecond past
/// [`mj_core::activity::IMMINENT_TURN_WINDOW_MS`], so a recheck at that time
/// sees the window as over. `None` when no such turn is expected.
///
/// The worker owns the fact (see [`mj_core::activity::turn_imminent`]); the
/// daemon reads the same derivation from the observation that decided a hold,
/// and from the live view when a submitted wake is refused on it.
#[must_use]
pub fn turn_imminent_until_ms(
    operational: &mj_core::relay::RelayOperationalState,
    now_ms: i64,
) -> Option<i64> {
    let imminent = mj_core::activity::turn_imminent(&operational.facts(), now_ms);
    operational
        .task_settled_at_ms
        .filter(|_| imminent)
        .map(|settled| {
            settled
                .saturating_add(mj_core::activity::IMMINENT_TURN_WINDOW_MS)
                .saturating_add(1)
        })
}

impl DelegationObservation {
    /// The handback requests this session's worker queue holds that the worker
    /// has not completed. The queue owns a request until the daemon executes it.
    pub fn queued_handbacks(&self) -> Vec<String> {
        self.requests
            .iter()
            .filter(|request| {
                matches!(
                    request.action,
                    mj_core::subagent::SubagentToolAction::Handback { .. }
                ) && !self.completed.contains(&request.request_id)
            })
            .map(|request| request.request_id.clone())
            .collect()
    }

    pub fn from_view(view: &ManagedSessionView) -> Option<Self> {
        let snapshot = view.snapshot.as_ref()?;
        let imminent_until_ms =
            turn_imminent_until_ms(&snapshot.operational, mj_core::clock::epoch_millis());
        Some(Self {
            requests: snapshot.subagent_requests.clone(),
            peer_accepted: (*snapshot.subagent_peer_accepted_requests).clone(),
            completed: snapshot
                .subagent_completions
                .iter()
                .map(|r| r.request_id.clone())
                .collect(),
            outcome: snapshot.materialized.last_turn_outcome.clone().filter(|_| {
                view.connected
                    && matches!(
                        snapshot.materialized.execution,
                        mj_core::state::MaterializedExecutionState::Idle
                    )
                    && !crate::wait_policy::WaitObservation::child_turn_pending(snapshot)
            }),
            in_flight: snapshot
                .materialized
                .active_turn
                .iter()
                .map(|t| t.command_id.clone())
                .chain(
                    snapshot
                        .materialized
                        .queued_prompts
                        .iter()
                        .map(|p| p.command_id.clone()),
                )
                .collect(),
            credential_signal: snapshot.latest_credential_sync_signal.clone(),
            work_liveness: snapshot.operational.work_liveness.clone(),
            undelivered_mailbox_event_keys: snapshot
                .operational
                .undelivered_mailbox_event_keys
                .clone(),
            turn_imminent_until_ms: imminent_until_ms,
        })
    }
}

#[derive(Default)]
struct Mailbox {
    next_generation: u64,
    current: BTreeMap<String, (u64, Option<DelegationObservation>)>,
    pending: BTreeMap<String, Option<DelegationObservation>>,
    ready: VecDeque<String>,
}
impl Mailbox {
    fn enqueue(&mut self, id: &str, value: Option<DelegationObservation>) {
        if self.pending.insert(id.to_owned(), value).is_none() {
            self.ready.push_back(id.to_owned());
        }
    }
}

#[derive(Clone)]
pub struct DelegationSender {
    mailbox: Arc<Mutex<Mailbox>>,
    wake: mpsc::Sender<()>,
}
pub struct DelegationUpdates {
    mailbox: Arc<Mutex<Mailbox>>,
    wake: mpsc::Receiver<()>,
}
pub struct DelegationPublisher {
    sender: DelegationSender,
    session: String,
    generation: u64,
}
impl DelegationSender {
    pub fn register(&self, session: &str) -> Arc<DelegationPublisher> {
        let mut mailbox = self.mailbox.lock().expect("delegation mailbox poisoned");
        mailbox.next_generation += 1;
        let generation = mailbox.next_generation;
        mailbox
            .current
            .insert(session.to_owned(), (generation, None));
        // A replacement revokes both queued and already-consumed observations
        // until its own durable queue is available.
        mailbox.enqueue(session, None);
        let _ = self.wake.try_send(());
        Arc::new(DelegationPublisher {
            sender: self.clone(),
            session: session.to_owned(),
            generation,
        })
    }
}
impl DelegationPublisher {
    pub fn publish(&self, view: &ManagedSessionView) {
        // A disconnected view is not evidence that durable requests disappeared.
        let Some(value) = DelegationObservation::from_view(view) else {
            return;
        };
        let mut mailbox = self
            .sender
            .mailbox
            .lock()
            .expect("delegation mailbox poisoned");
        let Some((generation, previous)) = mailbox.current.get_mut(&self.session) else {
            return;
        };
        if *generation != self.generation || previous.as_ref() == Some(&value) {
            return;
        }
        *previous = Some(value.clone());
        mailbox.enqueue(&self.session, Some(value));
        let _ = self.sender.wake.try_send(());
    }
}
impl Drop for DelegationPublisher {
    fn drop(&mut self) {
        let mut mailbox = self
            .sender
            .mailbox
            .lock()
            .expect("delegation mailbox poisoned");
        if mailbox
            .current
            .get(&self.session)
            .is_some_and(|(g, _)| *g == self.generation)
        {
            mailbox.current.remove(&self.session);
            mailbox.enqueue(&self.session, None);
            let _ = self.sender.wake.try_send(());
        }
    }
}
impl DelegationUpdates {
    pub async fn recv(&mut self) -> Option<(String, Option<DelegationObservation>)> {
        loop {
            {
                let mut mailbox = self.mailbox.lock().expect("delegation mailbox poisoned");
                if let Some(id) = mailbox.ready.pop_front() {
                    let value = mailbox
                        .pending
                        .remove(&id)
                        .expect("queued delegation observation");
                    return Some((id, value));
                }
            }
            self.wake.recv().await?;
        }
    }
}
pub fn delegation_channel() -> (DelegationSender, DelegationUpdates) {
    let mailbox = Arc::new(Mutex::new(Mailbox::default()));
    let (tx, rx) = mpsc::channel(1);
    (
        DelegationSender {
            mailbox: mailbox.clone(),
            wake: tx,
        },
        DelegationUpdates { mailbox, wake: rx },
    )
}
