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
}
impl Fault {
    pub(super) fn bit(self) -> u16 {
        1 << self as u8
    }
}
#[derive(Clone, Copy, Debug, Hash, PartialEq, Eq)]
pub(super) struct FaultBudget {
    allowed: u16,
    fired: u16,
}
impl FaultBudget {
    pub(super) fn new(required: u16, offered: u16) -> Self {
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
    FaultBudget::new(Fault::Peer.bit(), 0);
}
