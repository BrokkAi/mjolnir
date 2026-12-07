//! Failed messages are identified independently of the child's finish.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use stateright::{Checker, Model, Property};
use std::collections::{BTreeMap, BTreeSet};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct State {
    faults: FaultBudget,
    // These facts and rows are in the store; the coordinator's view is not.
    failed: BTreeSet<u8>,
    reported: BTreeMap<String, u8>,
    revision: u8,
    daemon_up: bool,
    worker_up: bool,
    observed_revision: Option<u8>,
    observed_failed: BTreeSet<u8>,
    handled: BTreeSet<u8>,
    query_reply: Option<(u8, BTreeSet<u8>)>,
    fail_reply: Option<u8>,
    fail_retry: Option<u8>,
    report_reply: Option<u8>,
}
macro_rules! notice_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Self] { &[$(Self::$action),*] }
            fn required_faults(&self) -> &'static [Fault] { match self { $(Self::$action => &[$(Fault::$fault),*]),* } }
        }
    };
}
notice_actions! {
    CrashDaemon => [DaemonCrash], RestartDaemon => [],
    CrashWorker => [WorkerCrash], RestartWorker => [],
    FailOne => [FailureWrite], FailTwo => [FailureWrite], FailReply => [], LoseFailReply => [],
    QueryStore => [SnapshotRead], QueryReply => [], LoseQueryReply => [],
    ReportOne => [NoticeWrite], ReportTwo => [NoticeWrite], ReportReply => [], LoseReportReply => [],
}
struct NoticeModel {
    fold_by_child: bool,
}
impl NoticeModel {
    fn required_faults() -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
    fn key(&self, id: u8) -> String {
        let request = if self.fold_by_child {
            "same".to_owned()
        } else {
            id.to_string()
        };
        crate::subagent::failed_delivery_key("parent", "child", &request).unwrap()
    }
}
impl Model for NoticeModel {
    type State = State;
    type Action = Action;
    fn init_states(&self) -> Vec<State> {
        let required = Self::required_faults();
        vec![State {
            faults: FaultBudget::new(required, required),
            failed: BTreeSet::new(),
            reported: BTreeMap::new(),
            revision: 0,
            daemon_up: true,
            worker_up: true,
            observed_revision: None,
            observed_failed: BTreeSet::new(),
            handled: BTreeSet::new(),
            query_reply: None,
            fail_reply: None,
            fail_retry: None,
            report_reply: None,
        }]
    }
    fn actions(&self, s: &State, out: &mut Vec<Action>) {
        if s.daemon_up && s.faults.available(Fault::DaemonCrash) {
            out.push(Action::CrashDaemon);
        }
        if !s.daemon_up {
            out.push(Action::RestartDaemon);
        }
        if s.worker_up && s.faults.available(Fault::WorkerCrash) {
            out.push(Action::CrashWorker);
        }
        if !s.worker_up {
            out.push(Action::RestartWorker);
        }
        if s.daemon_up && s.worker_up && s.fail_reply.is_none() {
            if s.fail_retry == Some(1) || (s.fail_retry.is_none() && !s.failed.contains(&1)) {
                out.push(Action::FailOne);
            }
            if s.fail_retry == Some(2) || (s.fail_retry.is_none() && !s.failed.contains(&2)) {
                out.push(Action::FailTwo);
            }
        }
        if s.daemon_up && s.fail_reply.is_some() {
            out.push(Action::FailReply);
            if s.faults.available(Fault::FailureWrite) {
                out.push(Action::LoseFailReply);
            }
        }
        if s.daemon_up && s.query_reply.is_none() && s.observed_revision != Some(s.revision) {
            out.push(Action::QueryStore);
        }
        if s.daemon_up && s.query_reply.is_some() {
            out.push(Action::QueryReply);
            if s.faults.available(Fault::SnapshotRead) {
                out.push(Action::LoseQueryReply);
            }
        }
        if s.daemon_up && s.report_reply.is_none() {
            if s.observed_failed.contains(&1) && !s.handled.contains(&1) {
                out.push(Action::ReportOne);
            }
            if s.observed_failed.contains(&2) && !s.handled.contains(&2) {
                out.push(Action::ReportTwo);
            }
        }
        if s.daemon_up && s.report_reply.is_some() {
            out.push(Action::ReportReply);
            if s.faults.available(Fault::NoticeWrite) {
                out.push(Action::LoseReportReply);
            }
        }
    }
    fn next_state(&self, s: &State, action: Action) -> Option<State> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.observed_revision = None;
                n.observed_failed.clear();
                n.handled.clear();
                n.query_reply = None;
                n.fail_reply = None;
                n.fail_retry = None;
                n.report_reply = None;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => n.daemon_up = true,
            Action::CrashWorker => {
                n.worker_up = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::FailOne | Action::FailTwo => {
                let id = if action == Action::FailOne { 1 } else { 2 };
                if n.failed.insert(id) {
                    n.revision += 1;
                }
                n.fail_retry = None;
                n.fail_reply = Some(id);
            }
            Action::FailReply => n.fail_reply = None,
            Action::LoseFailReply => {
                n.fail_retry = s.fail_reply;
                n.fail_reply = None;
                n.faults.fire(Fault::FailureWrite);
            }
            Action::QueryStore => n.query_reply = Some((s.revision, s.failed.clone())),
            Action::QueryReply => {
                let (revision, failed) = s.query_reply.clone()?;
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    ..Default::default()
                };
                if !recover(&image).contains(&ChildEffect::EnqueueReport) {
                    return None;
                }
                n.query_reply = None;
                n.observed_revision = Some(revision);
                n.observed_failed = failed;
                n.handled.clear();
            }
            Action::LoseQueryReply => {
                n.query_reply = None;
                n.faults.fire(Fault::SnapshotRead);
            }
            Action::ReportOne | Action::ReportTwo => {
                let id = if action == Action::ReportOne { 1 } else { 2 };
                let key = self.key(id);
                if !s.reported.contains_key(&key) {
                    n.reported.insert(key, id);
                }
                n.handled.insert(id);
                n.report_reply = Some(id);
            }
            Action::ReportReply => n.report_reply = None,
            Action::LoseReportReply => {
                n.report_reply = None;
                n.observed_revision = None;
                n.observed_failed.clear();
                n.handled.clear();
                n.faults.fire(Fault::NoticeWrite);
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut props = vec![Property::always(
            "every_failed_request_is_reported",
            |m, s: &State| {
                !crate::model_check::is_terminal(m, s)
                    || s.failed
                        .iter()
                        .all(|id| s.reported.values().any(|reported| reported == id))
            },
        )];
        let mut seen = 0;
        for action in Action::all() {
            for fault in action.required_faults() {
                if seen & fault.bit() != 0 {
                    continue;
                }
                seen |= fault.bit();
                props.push(match fault {
                    Fault::DaemonCrash => {
                        Property::sometimes("daemon_crash_reachable", |_, s: &State| {
                            s.faults.fired(Fault::DaemonCrash)
                        })
                    }
                    Fault::WorkerCrash => {
                        Property::sometimes("worker_crash_reachable", |_, s: &State| {
                            s.faults.fired(Fault::WorkerCrash)
                        })
                    }
                    Fault::SnapshotRead => {
                        Property::sometimes("query_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::SnapshotRead)
                        })
                    }
                    Fault::FailureWrite => {
                        Property::sometimes("failure_write_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::FailureWrite)
                        })
                    }
                    Fault::NoticeWrite => {
                        Property::sometimes("notice_write_reply_loss_reachable", |_, s: &State| {
                            s.faults.fired(Fault::NoticeWrite)
                        })
                    }
                    _ => unreachable!("fault is not used in failed-notice scenario"),
                });
            }
        }
        props
    }
}
#[test]
fn failed_delivery_notices_survive_out_of_order_failures() {
    let started = std::time::Instant::now();
    let model = NoticeModel {
        fold_by_child: false,
    };
    crate::model_check::assert_acyclic(&model);
    let checker = model.checker().spawn_bfs().join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={} elapsed={:?}",
        checker.state_count(),
        checker.unique_state_count(),
        started.elapsed()
    );
    checker.assert_properties();
}
#[test]
fn failed_messages_share_child_marker_mutant() {
    let checker = NoticeModel {
        fold_by_child: true,
    }
    .checker()
    .spawn_bfs()
    .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!(
        "{:?}",
        checker.assert_any_discovery("every_failed_request_is_reported")
    );
}
