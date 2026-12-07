//! Bounded fault budgets shared by handback scenarios.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
#[repr(u8)]
pub(super) enum Fault {
    DaemonCrash,
    WorkerCrash,
    Query,
    Peer,
    Reminder,
    ReminderStore,
    Notice,
    Settlement,
    Attempt,
    Outbox,
    Receipt,
    HandbackStore,
    HandbackReply,
    SnapshotRead,
    LocalHandback,
    FollowUp,
    MarkerOriginalCommit,
    MarkerFailedCommit,
    MarkerReconcile,
    MarkerFailedQuery,
    MarkerOriginalQuery,
    MarkerRecoveryQuery,
    CoexistA,
    CoexistB,
    NoticeOld,
    NoticeNew,
    SettlementOld,
    SettlementNew,
    FailureWrite,
    NoticeWrite,
    ForwardWrite,
    StopWrite,
    PruneWrite,
    ReviewOpen,
    ReconcileReview,
    FirstHandback,
    SecondHandback,
}
impl Fault {
    pub(super) fn bit(self) -> u64 {
        1 << self as u8
    }
}
#[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
pub(super) struct FaultBudget {
    allowed: u64,
    fired: u64,
}
impl FaultBudget {
    pub(super) fn new(required: u64, offered: u64) -> Self {
        let processes = Fault::DaemonCrash.bit() | Fault::WorkerCrash.bit();
        assert_eq!(
            required & processes,
            processes,
            "every process scenario requires daemon and worker crashes"
        );
        assert_eq!(
            required & offered,
            required,
            "an applicable fault has zero budget"
        );
        assert_eq!(
            required, offered,
            "this bounded scenario allows exactly one of each applicable fault"
        );
        Self {
            allowed: offered,
            fired: 0,
        }
    }
    pub(super) fn applicable(self, fault: Fault) -> bool {
        self.allowed & fault.bit() != 0
    }
    pub(super) fn available(self, fault: Fault) -> bool {
        self.allowed & fault.bit() != 0 && !self.fired(fault)
    }
    pub(super) fn fired(self, fault: Fault) -> bool {
        self.fired & fault.bit() != 0
    }
    pub(super) fn fire(&mut self, fault: Fault) {
        assert!(self.available(fault));
        self.fired |= fault.bit();
    }
}
#[test]
#[should_panic(expected = "an applicable fault has zero budget")]
fn zero_fault_budget_is_rejected() {
    let processes = Fault::DaemonCrash.bit() | Fault::WorkerCrash.bit();
    FaultBudget::new(processes | Fault::Peer.bit(), processes);
}

#[test]
#[should_panic(expected = "every process scenario requires daemon and worker crashes")]
fn missing_process_crash_is_rejected() {
    let required = Fault::WorkerCrash.bit();
    FaultBudget::new(required, required);
}
