//! Scheduling only: requests remain owned by the parent's durable worker queue.
use super::DelegationResult;
use mj_core::subagent::{SubagentToolAction, SubagentToolRequest};
use std::collections::{BTreeMap, BTreeSet};
use std::time::{Duration, Instant};

pub(super) type Identity = (String, String);
enum Phase {
    Pending(Instant),
    Executing,
    Recovery(Instant),
    Delivery(DelegationResult, Instant),
    Delivering(DelegationResult),
    Finished,
}
struct Entry {
    request: SubagentToolRequest,
    /// The worker reported that a colocated target already accepted this
    /// request, so execution must keep its mailbox route.
    peer_accepted: bool,
    phase: Phase,
    /// Set by the running attempt while the session gate defers it. A
    /// deferred attempt waits on its holder, so it does not occupy a slot
    /// that other sessions' work needs.
    deferred: std::sync::Arc<std::sync::atomic::AtomicBool>,
    failures: u32,
    last_failure: Option<String>,
}
impl Entry {
    fn occupies_slot(&self) -> bool {
        !self.deferred.load(std::sync::atomic::Ordering::Acquire)
    }
}
#[derive(Default)]
pub(super) struct SubagentDispatch {
    entries: BTreeMap<Identity, Entry>,
    available: BTreeSet<String>,
}
pub(super) enum Job {
    Execute(SubagentToolRequest, bool),
    Deliver(DelegationResult),
}
impl SubagentDispatch {
    #[cfg(test)]
    pub fn observe(&mut self, parent: &str, requests: &[SubagentToolRequest]) {
        self.observe_with_peer(parent, requests, &BTreeSet::new());
    }
    pub fn observe_with_peer(
        &mut self,
        parent: &str,
        requests: &[SubagentToolRequest],
        peer_accepted: &BTreeSet<String>,
    ) {
        self.available.insert(parent.to_owned());
        self.entries.retain(|(id, request), entry| {
            id != parent
                || requests.iter().any(|r| &r.request_id == request)
                || matches!(
                    entry.phase,
                    Phase::Executing
                        | Phase::Recovery(_)
                        | Phase::Delivery(..)
                        | Phase::Delivering(_)
                )
        });
        for request in requests {
            let entry = self
                .entries
                .entry((parent.to_owned(), request.request_id.clone()))
                .or_insert_with(|| {
                    tracing::debug!(parent_session_id = parent, request_id = %request.request_id,
                        age_ms = chrono::Utc::now().timestamp_millis().saturating_sub(request.created_at_ms),
                        "delegation request observed");
                    Entry { request: request.clone(), peer_accepted: false, phase: Phase::Pending(Instant::now()), deferred: Default::default(), failures: 0, last_failure: None }
                });
            // A worker publishes this until the daemon completes the request,
            // so follow the newest observation even for an existing entry.
            entry.peer_accepted = peer_accepted.contains(&request.request_id);
        }
    }
    pub fn retire(&mut self, parent: &str) {
        self.available.remove(parent);
        // Losing the observer does not mean the durable queue was emptied.
        // Keep accepted executions and undelivered results across replacement.
        self.entries.retain(|(id, _), entry| {
            id != parent
                || matches!(
                    entry.phase,
                    Phase::Executing
                        | Phase::Recovery(_)
                        | Phase::Delivery(..)
                        | Phase::Delivering(_)
                )
        });
    }
    pub fn ready(&mut self, now: Instant) -> Vec<(Identity, Job)> {
        let mut ordered = self
            .entries
            .iter()
            .filter(|(id, _)| self.available.contains(&id.0))
            .map(|(id, e)| (e.request.created_at_ms, id.clone()))
            .collect::<Vec<_>>();
        ordered.sort();
        // Child startup and teardown cannot occupy the listing lanes.
        let mut executing = [0usize; 3];
        let mut delivering = [0usize; 2];
        for entry in self.entries.values() {
            if !entry.occupies_slot() {
                continue;
            }
            match entry.phase {
                Phase::Executing => executing[execution_lane(&entry.request)] += 1,
                Phase::Delivering(_) => delivering[delivery_lane(&entry.request)] += 1,
                _ => {}
            }
        }
        let mut children = BTreeSet::new();
        let mut ready = Vec::new();
        for (_, id) in ordered {
            let entry = self.entries.get_mut(&id).expect("pending entry");
            if matches!(entry.phase, Phase::Finished) {
                continue;
            }
            let ordered_child = match &entry.request.action {
                SubagentToolAction::SendInput {
                    child_session_id, ..
                }
                | SubagentToolAction::SendMessage {
                    child_session_id, ..
                } => Some(child_session_id),
                SubagentToolAction::Handback { .. } => Some(&id.0),
                _ => None,
            };
            if let Some(child) = ordered_child
                && !children.insert((id.0.clone(), child.clone()))
            {
                continue;
            }
            match &entry.phase {
                Phase::Pending(at) | Phase::Recovery(at)
                    if *at <= now && executing[execution_lane(&entry.request)] < 32 =>
                {
                    executing[execution_lane(&entry.request)] += 1;
                    entry
                        .deferred
                        .store(false, std::sync::atomic::Ordering::Release);
                    entry.phase = Phase::Executing;
                    ready.push((id, Job::Execute(entry.request.clone(), entry.peer_accepted)));
                }
                Phase::Delivery(result, at)
                    if *at <= now && delivering[delivery_lane(&entry.request)] < 32 =>
                {
                    delivering[delivery_lane(&entry.request)] += 1;
                    entry
                        .deferred
                        .store(false, std::sync::atomic::Ordering::Release);
                    let result = result.clone();
                    entry.phase = Phase::Delivering(result.clone());
                    ready.push((id, Job::Deliver(result)));
                }
                _ => {}
            }
        }
        ready
    }
    /// The flag the running attempt of `id` raises while its session gate defers it.
    pub fn deferral(&self, id: &Identity) -> std::sync::Arc<std::sync::atomic::AtomicBool> {
        self.entries
            .get(id)
            .map(|entry| entry.deferred.clone())
            .unwrap_or_default()
    }
    pub fn executed(&mut self, id: &Identity, result: DelegationResult) {
        if let Some(entry) = self.entries.get_mut(id) {
            entry.failures = 0;
            entry.last_failure = None;
            entry.phase = Phase::Delivery(result, Instant::now());
        }
    }
    pub fn unaccepted(&mut self, id: &Identity) {
        if let Some(entry) = self.entries.get_mut(id) {
            entry.phase = Phase::Pending(Instant::now() + Duration::from_secs(1));
        }
    }
    /// Retire a request the worker no longer holds. It must never execute,
    /// and its dispatch slot is released at once.
    pub fn withdrawn(&mut self, id: &Identity) {
        if let Some(entry) = self.entries.get_mut(id) {
            entry.phase = Phase::Finished;
        }
    }
    pub fn delivered(&mut self, id: &Identity, success: bool, cause: Option<String>) -> bool {
        if let Some(entry) = self.entries.get_mut(id) {
            if success {
                entry.failures = 0;
                entry.last_failure = None;
                entry.phase = Phase::Finished;
            } else if let Phase::Delivering(result) | Phase::Delivery(result, _) = &entry.phase {
                let cause = cause.unwrap_or_else(|| "delivery failed".into());
                let report = entry.last_failure.as_ref() != Some(&cause);
                entry.failures = entry.failures.saturating_add(1);
                entry.last_failure = Some(cause);
                let delay = mj_controller::backoff::backoff_delay(
                    super::COMPLETION_RETRY_BASE,
                    super::COMPLETION_FAILURE_CAP,
                    entry.failures,
                );
                entry.phase = Phase::Delivery(result.clone(), Instant::now() + delay);
                return report;
            }
        }
        false
    }
    pub fn failed_task(&mut self, id: &Identity, cause: String) -> bool {
        if let Some(entry) = self.entries.get(id) {
            if matches!(entry.phase, Phase::Delivering(_)) {
                return self.delivered(id, false, Some(cause));
            } else {
                // A task failure is not an effect result. Recover its durable
                // phase on retry; never fabricate an answer after uncertain IO.
                let entry = self.entries.get_mut(id).expect("failed entry");
                let report = entry.last_failure.as_ref() != Some(&cause);
                entry.failures = entry.failures.saturating_add(1);
                entry.last_failure = Some(cause);
                let delay = mj_controller::backoff::backoff_delay(
                    super::COMPLETION_RETRY_BASE,
                    super::COMPLETION_FAILURE_CAP,
                    entry.failures,
                );
                entry.phase = Phase::Recovery(Instant::now() + delay);
                return report;
            }
        }
        false
    }
}

fn execution_lane(request: &SubagentToolRequest) -> usize {
    match request.action {
        SubagentToolAction::CloseAgent { .. } => 1,
        SubagentToolAction::ListAgents => 2,
        _ => 0,
    }
}

fn delivery_lane(request: &SubagentToolRequest) -> usize {
    usize::from(matches!(request.action, SubagentToolAction::ListAgents))
}

#[cfg(test)]
mod tests {
    use super::*;
    fn input(id: &str, child: &str, created_at_ms: i64) -> SubagentToolRequest {
        SubagentToolRequest {
            originating_command_id: None,
            request_id: id.into(),
            created_at_ms,
            action: SubagentToolAction::SendInput {
                child_session_id: child.into(),
                message: id.into(),
            },
        }
    }
    fn result(id: &str) -> DelegationResult {
        DelegationResult {
            result: mj_core::subagent::SubagentToolResult {
                request_id: id.into(),
                completed_at_ms: 2,
                is_error: false,
                message: "done".into(),
            },
            persisted: true,
        }
    }
    #[test]
    fn orders_child_messages_without_blocking_other_children() {
        let mut queue = SubagentDispatch::default();
        let mut message = input("message", "a", 3);
        message.action = SubagentToolAction::SendMessage {
            child_session_id: "a".into(),
            message: "note".into(),
        };
        queue.observe(
            "p",
            &[
                input("second", "a", 2),
                input("first", "a", 1),
                input("other", "b", 2),
                message,
            ],
        );
        let now = Instant::now() + Duration::from_secs(1);
        let ids =
            |ready: Vec<(Identity, Job)>| ready.into_iter().map(|(id, _)| id.1).collect::<Vec<_>>();
        assert_eq!(ids(queue.ready(now)), ["first", "other"]);
        assert!(queue.ready(now).is_empty());
        let first = ("p".into(), "first".into());
        queue.unaccepted(&first);
        assert!(queue.ready(Instant::now()).is_empty());
        assert_eq!(ids(queue.ready(now + Duration::from_secs(2))), ["first"]);
        queue.executed(&first, result("first"));
        assert_eq!(ids(queue.ready(now)), ["first"]);
        queue.delivered(&first, true, None);
        assert_eq!(ids(queue.ready(now)), ["second"]);
        let second = ("p".into(), "second".into());
        queue.executed(&second, result("second"));
        assert_eq!(ids(queue.ready(now)), ["second"]);
        queue.delivered(&second, true, None);
        assert_eq!(ids(queue.ready(now)), ["message"]);
    }
    // Hard-won: #1287: removing a worker request is not a delivery acknowledgement.
    #[test]
    fn a_lost_delivery_acknowledgement_retries_the_result_without_reexecuting() {
        let mut queue = SubagentDispatch::default();
        let request = input("first", "a", 1);
        queue.observe("p", std::slice::from_ref(&request));
        let id = ("p".into(), "first".into());
        assert!(matches!(
            queue.ready(Instant::now()).pop().unwrap().1,
            Job::Execute(..)
        ));
        queue.executed(&id, result("first"));
        assert!(matches!(
            queue.ready(Instant::now()).pop().unwrap().1,
            Job::Deliver(_)
        ));
        queue.delivered(&id, false, Some("unreachable".into()));
        queue.observe("p", &[]);
        assert!(queue.ready(Instant::now()).is_empty());
        assert!(matches!(
            queue
                .ready(Instant::now() + Duration::from_secs(2))
                .pop()
                .unwrap()
                .1,
            Job::Deliver(_)
        ));
        queue.delivered(&id, true, None);
        // A snapshot captured before delivery must not resurrect executed work.
        queue.observe("p", &[request]);
        assert!(queue.ready(Instant::now()).is_empty());
        queue.observe("p", &[]);
        assert!(queue.entries.is_empty());
    }

    #[test]
    fn replacement_daemon_rebuilds_pending_work_from_the_worker_queue() {
        let request = input("first", "a", 1);
        let mut old = SubagentDispatch::default();
        old.observe("p", std::slice::from_ref(&request));
        assert_eq!(old.ready(Instant::now()).len(), 1);
        drop(old);
        let mut replacement = SubagentDispatch::default();
        replacement.observe("p", &[request]);
        assert_eq!(
            replacement.ready(Instant::now()).pop().unwrap().0,
            ("p".into(), "first".into())
        );
    }
    #[test]
    fn actor_replacement_preserves_an_executed_result_until_delivery() {
        let mut queue = SubagentDispatch::default();
        let request = input("first", "a", 1);
        let id = ("p".into(), "first".into());
        queue.observe("p", std::slice::from_ref(&request));
        assert!(matches!(
            queue.ready(Instant::now()).pop().unwrap().1,
            Job::Execute(..)
        ));
        queue.executed(&id, result("first"));
        queue.retire("p");
        assert!(queue.ready(Instant::now()).is_empty());
        queue.observe("p", &[request]);
        assert!(matches!(
            queue.ready(Instant::now()).pop().unwrap().1,
            Job::Deliver(_)
        ));
        queue.delivered(&id, true, None);
        assert!(queue.ready(Instant::now()).is_empty());
        queue.observe("p", &[]);
        assert!(queue.entries.is_empty());
    }
    #[test]
    fn saturated_execution_keeps_control_and_result_delivery_available() {
        let mut queue = SubagentDispatch::default();
        let requests = (0..100)
            .map(|n| input(&format!("input-{n}"), &format!("child-{n}"), n))
            .collect::<Vec<_>>();
        queue.observe("parent", &requests);
        let first = queue.ready(Instant::now());
        assert_eq!(first.len(), 32);
        assert!(queue.ready(Instant::now()).is_empty());
        let mut requests = requests;
        let mut message = input("message", "child-100", 101);
        message.action = SubagentToolAction::SendMessage {
            child_session_id: "child-100".into(),
            message: "note".into(),
        };
        let mut close = input("close", "child-close", 102);
        close.action = SubagentToolAction::CloseAgent {
            child_session_id: "child-close".into(),
        };
        requests.push(message);
        requests.push(close);
        queue.observe("parent", &requests);
        let control = queue.ready(Instant::now());
        assert_eq!(control.len(), 1);
        assert_eq!(control[0].0.1, "close");
        queue.executed(&first[0].0, result(&first[0].0.1));
        let next = queue.ready(Instant::now());
        assert_eq!(next.len(), 2);
        assert!(next.iter().any(|(_, job)| matches!(job, Job::Deliver(_))));
    }

    #[test]
    fn listing_executes_and_delivers_with_every_other_lane_saturated() {
        let mut queue = SubagentDispatch::default();
        let mut requests = (0..65)
            .flat_map(|n| {
                let mut spawn = input(&format!("spawn-{n}"), "", n);
                spawn.action = SubagentToolAction::SpawnOrchestrator {
                    task_name: format!("task-{n}"),
                    instructions: "work".into(),
                    target: None,
                    repos: None,
                    no_github_credentials: false,
                };
                let mut close = input(&format!("close-{n}"), "", n);
                close.action = SubagentToolAction::CloseAgent {
                    child_session_id: format!("child-{n}"),
                };
                [spawn, close]
            })
            .collect::<Vec<_>>();
        queue.observe("parent", &requests);
        let first = queue.ready(Instant::now());
        assert_eq!(first.len(), 64);
        for (id, _) in first.iter().filter(|(id, _)| id.1.starts_with("spawn")) {
            queue.executed(id, result(&id.1));
        }
        let next = queue.ready(Instant::now());
        assert_eq!(
            next.iter()
                .filter(|(_, job)| matches!(job, Job::Deliver(_)))
                .count(),
            32
        );
        let mut listing = input("list", "", 100);
        listing.action = SubagentToolAction::ListAgents;
        requests.push(listing);
        queue.observe("parent", &requests);
        let listing = queue.ready(Instant::now());
        let [(id, Job::Execute(..))] = listing.as_slice() else {
            panic!("only listing should execute");
        };
        assert_eq!(id.1, "list");
        queue.executed(id, result(&id.1));
        assert!(
            matches!(queue.ready(Instant::now()).as_slice(), [(id, Job::Deliver(_))] if id.1 == "list")
        );
    }

    #[test]
    fn a_withdrawn_request_is_retired_without_executing() {
        // Both a durable tool and ListAgents pass through the same single
        // pending-to-executing transition, so the daemon claims both there.
        for mut request in [input("withdrawn", "child", 1), input("listing", "", 1)] {
            request.request_id = if request.request_id == "listing" {
                "listing".into()
            } else {
                request.request_id
            };
            if request.request_id == "listing" {
                request.action = SubagentToolAction::ListAgents;
            }
            let mut queue = SubagentDispatch::default();
            queue.observe("parent", std::slice::from_ref(&request));
            let id = queue.ready(Instant::now()).pop().unwrap().0;
            queue.withdrawn(&id);
            assert!(
                queue.ready(Instant::now()).is_empty(),
                "a withdrawn request never executes: {:?}",
                request.action
            );
            // A stale queue page that still lists it must not resurrect it.
            queue.observe("parent", std::slice::from_ref(&request));
            assert!(queue.ready(Instant::now()).is_empty());
            // Once the worker retires it from its page, the entry is gone.
            queue.observe("parent", &[]);
            assert!(queue.entries.is_empty());
        }
    }

    #[test]
    fn failed_effect_task_retries_durable_execution_instead_of_inventing_result() {
        let mut queue = SubagentDispatch::default();
        queue.observe("parent", &[input("request", "child", 1)]);
        let id = queue.ready(Instant::now()).pop().unwrap().0;
        queue.failed_task(&id, "failed".into());
        assert!(queue.ready(Instant::now()).is_empty());
        assert!(matches!(
            queue
                .ready(Instant::now() + Duration::from_secs(2))
                .pop()
                .unwrap()
                .1,
            Job::Execute(..)
        ));
    }

    // Hard-won: #1574: real delivery failures retried every second without backoff.
    #[test]
    fn delivery_failures_back_off_and_success_resets_the_count() {
        let mut queue = SubagentDispatch::default();
        queue.observe("parent", &[input("retry", "child", 1)]);
        let id = ("parent".into(), "retry".into());
        queue.ready(Instant::now());
        queue.executed(&id, result("retry"));
        let mut previous = Duration::ZERO;
        for failure in 1..=12 {
            let before = Instant::now();
            // Only a new cause is reported; repeats are not.
            assert_eq!(
                queue.delivered(&id, false, Some("unreachable".into())),
                failure == 1
            );
            let Phase::Delivery(_, at) = queue.entries[&id].phase else {
                panic!("a failed delivery keeps its result for retry");
            };
            let expected = mj_controller::backoff::backoff_delay(
                super::super::COMPLETION_RETRY_BASE,
                super::super::COMPLETION_FAILURE_CAP,
                failure,
            );
            let delay = at.duration_since(before);
            assert!(
                delay >= expected && delay < expected + Duration::from_secs(1),
                "failure {failure}: {delay:?} is not about {expected:?}"
            );
            assert!(expected >= previous);
            previous = expected;
        }
        assert_eq!(previous, super::super::COMPLETION_FAILURE_CAP);
        assert!(queue.delivered(&id, false, Some("refused".into())));
        queue.delivered(&id, true, None);
        assert_eq!(queue.entries[&id].failures, 0);
    }

    /// The claim reply's peer-accepted IDs travel with the execution job, so
    /// execution keeps the mailbox route even if the queue page was stale.
    #[test]
    fn a_claimed_peer_route_marks_the_execution_job() {
        let mut queue = SubagentDispatch::default();
        let request = input("first", "a", 1);
        queue.observe_with_peer(
            "p",
            std::slice::from_ref(&request),
            &BTreeSet::from(["first".to_owned()]),
        );
        let ready = queue.ready(Instant::now());
        let [(_, Job::Execute(_, peer_accepted))] = ready.as_slice() else {
            panic!("the request should execute once")
        };
        assert!(*peer_accepted);

        // A still-pending request follows the newest observation.
        let (_, entry) = queue
            .entries
            .iter_mut()
            .find(|((_, id), _)| id == "first")
            .unwrap();
        entry.phase = Phase::Pending(Instant::now() + Duration::from_secs(30));
        queue.observe("p", std::slice::from_ref(&request));
        let Phase::Pending(_) = queue.entries[&("p".into(), "first".into())].phase else {
            panic!("the delayed entry stays pending")
        };
        assert!(!queue.entries[&("p".into(), "first".into())].peer_accepted);
    }

    // Hard-won: #1574: attempts waiting on a held session kept dispatch slots from other sessions.
    #[test]
    fn a_deferred_attempt_does_not_occupy_a_dispatch_slot() {
        let mut queue = SubagentDispatch::default();
        let requests = (0..33)
            .map(|n| input(&format!("request-{n}"), &format!("child-{n}"), n))
            .collect::<Vec<_>>();
        queue.observe("parent", &requests);
        let started = queue.ready(Instant::now());
        assert_eq!(started.len(), 32);
        assert!(queue.ready(Instant::now()).is_empty());
        queue
            .deferral(&started[0].0)
            .store(true, std::sync::atomic::Ordering::Release);
        assert_eq!(queue.ready(Instant::now()).len(), 1);
    }
}
