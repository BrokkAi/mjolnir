//! Two store writers race while the daemon and worker can restart.
use super::fault_budget::{Fault, FaultBudget};
use super::*;
use crate::subagent::SubagentFinishIdentity;
use stateright::{Checker, Model, Property};

#[derive(Clone, Debug, Hash, PartialEq, Eq)]
struct Image {
    faults: FaultBudget,
    daemon_up: bool,
    daemon_ready: bool,
    worker_up: bool,
    marker: bool,
    row: bool,
    noticed: bool,
    read_reply: Option<bool>,
    captured_marker: Option<bool>,
    notice_reply: bool,
    settlement_reply: bool,
}
macro_rules! stale_actions {
    ($($action:ident => [$($fault:ident),*]),* $(,)?) => {
        #[derive(Clone, Debug, PartialEq, Eq)]
        enum Action { $($action),* }
        impl Action {
            fn all() -> &'static [Action] { &[$(Action::$action),*] }
            fn required_faults(&self) -> &'static [Fault] {
                match self { $(Self::$action => &[$(Fault::$fault),*]),* }
            }
        }
    };
}
stale_actions! {
    CrashDaemon => [DaemonCrash],
    RestartDaemon => [],
    CrashWorker => [WorkerCrash],
    RestartWorker => [],
    ReadStore => [SnapshotRead],
    ReadReply => [],
    LoseReadReply => [],
    CommitNotice => [Notice],
    NoticeReply => [],
    LoseNoticeReply => [],
    CommitSettlement => [Settlement],
    SettlementReply => [],
    LoseSettlementReply => [],
}
struct StaleNotice {
    stale_write: bool,
}
impl StaleNotice {
    fn required_faults() -> u64 {
        Action::all()
            .iter()
            .flat_map(Action::required_faults)
            .fold(0, |mask, fault| mask | fault.bit())
    }
    fn identity() -> SubagentFinishIdentity {
        SubagentFinishIdentity::Turn {
            start_position: 1,
            completed_ordinal: 1,
            state: "completed".into(),
        }
    }
}
impl Model for StaleNotice {
    type State = Image;
    type Action = Action;
    fn init_states(&self) -> Vec<Image> {
        let required = Self::required_faults();
        vec![Image {
            faults: FaultBudget::new(required, required),
            daemon_up: true,
            daemon_ready: true,
            worker_up: true,
            marker: false,
            row: false,
            noticed: false,
            read_reply: None,
            captured_marker: None,
            notice_reply: false,
            settlement_reply: false,
        }]
    }
    fn actions(&self, s: &Image, out: &mut Vec<Action>) {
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
        if s.daemon_up
            && s.daemon_ready
            && !s.noticed
            && s.read_reply.is_none()
            && s.captured_marker.is_none()
        {
            out.push(Action::ReadStore);
        }
        if s.daemon_up && s.read_reply.is_some() {
            out.push(Action::ReadReply);
            if s.faults.available(Fault::SnapshotRead) {
                out.push(Action::LoseReadReply);
            }
        }
        if s.daemon_up && s.daemon_ready && !s.noticed && s.captured_marker.is_some() {
            out.push(Action::CommitNotice);
        }
        if s.daemon_up && s.notice_reply {
            out.push(Action::NoticeReply);
            if s.faults.available(Fault::Notice) {
                out.push(Action::LoseNoticeReply);
            }
        }
        if s.daemon_up && s.daemon_ready && !s.row {
            out.push(Action::CommitSettlement);
        }
        if s.daemon_up && s.settlement_reply {
            out.push(Action::SettlementReply);
            if s.faults.available(Fault::Settlement) {
                out.push(Action::LoseSettlementReply);
            }
        }
    }
    fn next_state(&self, s: &Image, action: Action) -> Option<Image> {
        let mut n = s.clone();
        match action {
            Action::CrashDaemon => {
                n.daemon_up = false;
                n.daemon_ready = false;
                n.read_reply = None;
                n.captured_marker = None;
                n.notice_reply = false;
                n.settlement_reply = false;
                n.faults.fire(Fault::DaemonCrash);
            }
            Action::RestartDaemon => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    noticed_turn: s.noticed.then_some(1),
                    ..Default::default()
                };
                n.daemon_up = true;
                n.daemon_ready = recover(&image).contains(&ChildEffect::EnqueueReport);
            }
            Action::CrashWorker => {
                n.worker_up = false;
                n.faults.fire(Fault::WorkerCrash);
            }
            Action::RestartWorker => n.worker_up = true,
            Action::ReadStore => n.read_reply = Some(s.marker),
            Action::ReadReply => {
                n.captured_marker = s.read_reply;
                n.read_reply = None;
            }
            Action::LoseReadReply => {
                n.read_reply = None;
                n.faults.fire(Fault::SnapshotRead);
            }
            Action::CommitNotice => {
                let image = ChildFinishImage {
                    completed_ordinal: 1,
                    ..Default::default()
                };
                if !settle_child_step(&image).contains(&ChildEffect::MarkNoticed) {
                    return None;
                }
                if self.stale_write {
                    n.marker = s.captured_marker?;
                }
                n.noticed = true;
                n.captured_marker = None;
                n.notice_reply = true;
            }
            Action::NoticeReply => n.notice_reply = false,
            Action::LoseNoticeReply => {
                n.notice_reply = false;
                n.faults.fire(Fault::Notice);
            }
            Action::CommitSettlement => {
                let image = ChildFinishImage {
                    plain_key: "plain".into(),
                    correction_key: "correction".into(),
                    ..Default::default()
                };
                if !matches!(
                    settlement_plan(&image, &Self::identity()),
                    SettlementPlan::InsertPending { .. }
                ) {
                    return None;
                }
                n.marker = true;
                n.row = true;
                n.settlement_reply = true;
            }
            Action::SettlementReply => n.settlement_reply = false,
            Action::LoseSettlementReply => {
                n.settlement_reply = false;
                n.faults.fire(Fault::Settlement);
            }
        }
        Some(n)
    }
    fn properties(&self) -> Vec<Property<Self>> {
        let mut properties = vec![
            Property::always("marker_and_row", |_, s: &Image| s.marker == s.row),
            Property::always("writers_settle", |m, s: &Image| {
                s.noticed && s.row && s.daemon_up && s.worker_up
                    || !crate::model_check::is_terminal(m, s)
            }),
        ];
        for action in Action::all() {
            for fault in action.required_faults() {
                let property = match fault {
                    Fault::DaemonCrash => {
                        Property::sometimes("daemon_crash_reachable", |_, s: &Image| {
                            s.faults.fired(Fault::DaemonCrash)
                        })
                    }
                    Fault::WorkerCrash => {
                        Property::sometimes("worker_crash_reachable", |_, s: &Image| {
                            s.faults.fired(Fault::WorkerCrash)
                        })
                    }
                    Fault::SnapshotRead => {
                        Property::sometimes("snapshot_read_loss_reachable", |_, s: &Image| {
                            s.faults.fired(Fault::SnapshotRead)
                        })
                    }
                    Fault::Notice => {
                        Property::sometimes("notice_reply_loss_reachable", |_, s: &Image| {
                            s.faults.fired(Fault::Notice)
                        })
                    }
                    Fault::Settlement => {
                        Property::sometimes("settlement_reply_loss_reachable", |_, s: &Image| {
                            s.faults.fired(Fault::Settlement)
                        })
                    }
                    _ => unreachable!("fault is not used by the stale writer scenario"),
                };
                properties.push(property);
            }
        }
        properties
    }
}
#[test]
fn noticed_and_settlement_writers_preserve_the_marker_across_crashes() {
    let started = std::time::Instant::now();
    let model = StaleNotice { stale_write: false };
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
fn noticed_writer_uses_a_stale_snapshot_mutant() {
    let checker = StaleNotice { stale_write: true }
        .checker()
        .spawn_bfs()
        .join();
    crate::state::handback_machine::fault_budget::assert_fault_witnesses(&checker);
    println!(
        "model_metrics states={} unique={}",
        checker.state_count(),
        checker.unique_state_count()
    );
    println!("{:?}", checker.assert_any_discovery("marker_and_row"));
}
