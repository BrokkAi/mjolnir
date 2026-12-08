//! Parent mailbox and turn facts evolve independently of the park decision.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use stateright::{Checker, Model, Property};
use std::sync::OnceLock;

pub(super) fn parent_ended(
    accepted: bool,
    latest: bool,
    undelivered: bool,
    idle: bool,
    active: bool,
    queued: bool,
) -> bool {
    static VIEWS: OnceLock<Vec<crate::state::ManagedSessionSnapshot>> = OnceLock::new();
    let views = VIEWS.get_or_init(|| (0..32).map(|bits| {
        let mut materialized = crate::state::MaterializedSession::empty("parent");
        if bits & 4 == 0 { materialized.execution = crate::state::MaterializedExecutionState::Running { started_at_ms: 0 }; }
        if bits & 8 != 0 { materialized.active_turn = Some(crate::state::MaterializedTurn { command_id: "turn".into(), accepted_ordinal: Some(1), turn_start_position: 1, started_at_ms: 0, steered_into: None }); }
        if bits & 16 != 0 { materialized.queued_prompts.push(crate::state::MaterializedQueuedPrompt { command_id: "queued".into(), kind: Default::default(), content: vec![], queued_at_ms: 0, accepted_ordinal: Some(1) }); }
        let operational = serde_json::from_value(serde_json::json!({
            "session_id":"parent", "execution":"idle", "latest_ordinal": if bits & 1 != 0 { 1 } else { 0 },
            "latest_digest":crate::relay::RELAY_EVENT_GENESIS_DIGEST, "acknowledged_through":0,
            "acknowledged_digest":crate::relay::RELAY_EVENT_GENESIS_DIGEST, "recovery_floor_ordinal":0,
            "recovery_floor_digest":crate::relay::RELAY_EVENT_GENESIS_DIGEST, "native_session_id":null,
            "agent_capabilities":null,"agent_info":null,"config_options":[],"available_commands":[],
            "config":{},"active_prompt":null,"queued_prompts":[],"checkpoint_barrier":null,"checkpoint_ready":null,
            "undelivered_mailbox_event_keys": if bits & 2 != 0 { vec!["report"] } else { vec![] }
        })).unwrap();
        crate::state::ManagedSessionSnapshot { materialized, window: Default::default(), operational, latest_credential_sync_signal: None, worker_build: None, subagent_requests: Default::default(), subagent_completions: Default::default(), subagent_peer_accepted_requests: Default::default(), subagent_queue_error: None }
    }).collect());
    let bits = usize::from(latest)
        | (usize::from(undelivered) << 1)
        | (usize::from(idle) << 2)
        | (usize::from(active) << 3)
        | (usize::from(queued) << 4);
    report_turn_ended("report", accepted.then_some(1), Some(&views[bits]))
}
#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    daemon: bool,
    worker: bool,
    accepted: bool,
    delivered: bool,
    latest: bool,
    idle: bool,
    active: bool,
    queued: bool,
    live: bool,
    reply: Option<(bool, bool, bool, bool, bool, bool, bool)>,
    observed: Option<(bool, bool, bool, bool, bool, bool, bool)>,
    parked: bool,
    unsafe_park: bool,
    held_undelivered: bool,
    refreshed: bool,
}
#[derive(Clone, Debug, PartialEq, Eq)]
enum Action {
    CrashDaemon,
    RestartDaemon,
    CrashWorker,
    RestartWorker,
    Accept,
    Deliver,
    Advance,
    Idle,
    EndActive,
    DrainQueue,
    ProcessesExit,
    Query,
    Reply,
    LoseReply,
    Refresh,
    Park,
}
impl Action {
    fn all() -> &'static [Self] {
        use Action::*;
        &[
            CrashDaemon,
            RestartDaemon,
            CrashWorker,
            RestartWorker,
            Accept,
            Deliver,
            Advance,
            Idle,
            EndActive,
            DrainQueue,
            ProcessesExit,
            Query,
            Reply,
            LoseReply,
            Refresh,
            Park,
        ]
    }
    fn faults(&self) -> &'static [Fault] {
        match self {
            Self::CrashDaemon => &[Fault::DaemonCrash],
            Self::CrashWorker => &[Fault::WorkerCrash],
            Self::Query => &[Fault::Query],
            _ => &[],
        }
    }
}
struct Gate {
    mutant: bool,
}
impl Model for Gate {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Action::all()
            .iter()
            .flat_map(Action::faults)
            .fold(0, |x, f| x | f.bit());
        [false, true]
            .map(|idle| State {
                faults: FaultBudget::new(required, required),
                daemon: true,
                worker: true,
                accepted: false,
                delivered: false,
                latest: false,
                idle,
                active: !idle,
                queued: !idle,
                live: true,
                reply: None,
                observed: None,
                parked: false,
                unsafe_park: false,
                held_undelivered: false,
                refreshed: false,
            })
            .to_vec()
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        use Action::*;
        if s.daemon && s.faults.available(Fault::DaemonCrash) {
            out.push(CrashDaemon)
        }
        if !s.daemon {
            out.push(RestartDaemon)
        }
        if s.worker && s.faults.available(Fault::WorkerCrash) {
            out.push(CrashWorker)
        }
        if !s.worker {
            out.push(RestartWorker)
        }
        if !s.accepted {
            out.push(Accept)
        }
        if !s.delivered {
            out.push(Deliver)
        }
        if !s.latest {
            out.push(Advance)
        }
        if !s.idle {
            out.push(Idle)
        }
        if s.active {
            out.push(EndActive)
        }
        if s.queued {
            out.push(DrainQueue)
        }
        if s.live {
            out.push(ProcessesExit)
        }
        if s.daemon && s.worker && s.reply.is_none() && s.observed.is_none() {
            out.push(Query)
        }
        if s.daemon && s.reply.is_some() {
            out.push(Reply);
            if s.faults.available(Fault::Query) {
                out.push(LoseReply)
            }
        }
        if s.daemon && s.observed.is_some() && !s.refreshed && !s.parked {
            out.push(Refresh);
        }
        if s.daemon && s.observed.is_some() && !s.parked {
            out.push(Park)
        }
    }
    fn next_state(&self, s: &State, a: Action) -> Option<State> {
        use Action::*;
        let mut n = s.clone();
        match a {
            CrashDaemon => {
                n.daemon = false;
                n.reply = None;
                n.observed = None;
                n.faults.fire(Fault::DaemonCrash)
            }
            RestartDaemon => n.daemon = true,
            CrashWorker => {
                n.worker = false;
                n.faults.fire(Fault::WorkerCrash)
            }
            RestartWorker => n.worker = true,
            Accept => n.accepted = true,
            Deliver => n.delivered = true,
            Advance => n.latest = true,
            Idle => n.idle = true,
            EndActive => n.active = false,
            DrainQueue => n.queued = false,
            ProcessesExit => n.live = false,
            Query => {
                n.reply = Some((
                    s.accepted,
                    s.latest,
                    !s.delivered,
                    s.idle,
                    s.active,
                    s.queued,
                    s.live,
                ))
            }
            Reply => {
                let (accepted, latest, undelivered, idle, active, queued, live) = s.reply?;
                n.held_undelivered |= accepted
                    && latest
                    && undelivered
                    && idle
                    && !active
                    && !queued
                    && live
                    && !parent_ended(accepted, latest, undelivered, idle, active, queued);
                n.observed = s.reply;
                n.reply = None
            }
            LoseReply => {
                n.reply = None;
                n.faults.fire(Fault::Query)
            }
            Refresh => {
                n.observed = None;
                n.refreshed = true;
            }
            Park => {
                let (accepted, latest, undelivered, idle, active, queued, live) = s.observed?;
                let wait = live
                    && !parent_ended(
                        accepted,
                        latest,
                        undelivered && !self.mutant,
                        idle,
                        active,
                        queued,
                    );
                let image = ChildFinishImage {
                    report_fact: Some(ReportFact::Told),
                    parent_wait: Some(wait),
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::Park) {
                    return None;
                }
                n.parked = true;
                n.unsafe_park = s.live
                    && (!s.accepted
                        || !s.delivered
                        || !s.latest
                        || !s.idle
                        || s.active
                        || s.queued);
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![Property::always("safe_park", |_, s: &State| !s.unsafe_park)];
        for action in Action::all() {
            for fault in action.faults() {
                properties.push(match fault {
                    Fault::DaemonCrash => Property::sometimes("daemon_crash", |_, s: &State| {
                        s.faults.fired(Fault::DaemonCrash)
                    }),
                    Fault::WorkerCrash => Property::sometimes("worker_crash", |_, s: &State| {
                        s.faults.fired(Fault::WorkerCrash)
                    }),
                    Fault::Query => Property::sometimes("query_reply_loss", |_, s: &State| {
                        s.faults.fired(Fault::Query)
                    }),
                    _ => unreachable!("add a witness for each action fault"),
                });
            }
        }
        properties
    }
}
#[test]
fn parent_facts_gate_parking() {
    let now = std::time::Instant::now();
    let m = Gate { mutant: false };
    crate::model_check::assert_acyclic(&m);
    let c = m.checker().spawn_bfs().join();
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        c.state_count(),
        c.unique_state_count(),
        now.elapsed()
    );
    c.assert_properties();
}
#[test]
fn undelivered_report_is_ignored_mutant() {
    let m = Gate { mutant: true };
    let c = m.checker().spawn_bfs().join();
    for p in c.model().properties() {
        if p.expectation == stateright::Expectation::Sometimes {
            c.assert_any_discovery(p.name);
        }
    }
    c.assert_any_discovery("safe_park");
}
