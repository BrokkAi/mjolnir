// Port of mj-core/src/state/handback_machine/fault_budget.rs.
//
// Bounded fault budgets shared by handback scenarios.

package core

import (
	"strings"
	"testing"
)

// hbFault is Fault. Its value is the bit position in a budget.
type hbFault uint8

const (
	hbFaultDaemonCrash hbFault = iota
	hbFaultWorkerCrash
	hbFaultQuery
	hbFaultPeer
	hbFaultReminder
	hbFaultReminderStore
	hbFaultNotice
	hbFaultSettlement
	hbFaultAttempt
	hbFaultOutbox
	hbFaultReceipt
	hbFaultHandbackStore
	hbFaultHandbackReply
	hbFaultSnapshotRead
	hbFaultLocalHandback
	hbFaultFollowUp
	hbFaultMarkerOriginalCommit
	hbFaultMarkerFailedCommit
	hbFaultMarkerReconcile
	hbFaultMarkerFailedQuery
	hbFaultMarkerOriginalQuery
	hbFaultMarkerRecoveryQuery
	hbFaultCoexistA
	hbFaultCoexistB
	hbFaultNoticeOld
	hbFaultNoticeNew
	hbFaultSettlementOld
	hbFaultSettlementNew
	hbFaultFailureWrite
	hbFaultNoticeWrite
	hbFaultForwardWrite
	hbFaultStopWrite
	hbFaultPruneWrite
	hbFaultReviewOpen
	hbFaultReconcileReview
	hbFaultFirstHandback
	hbFaultSecondHandback
)

func (f hbFault) bit() uint64 { return 1 << uint8(f) }

// hbFaultMask is the fold of the bits of faults, as Rust's
// `.fold(0, |mask, fault| mask | fault.bit())`.
func hbFaultMask(faults ...hbFault) uint64 {
	var mask uint64
	for _, fault := range faults {
		mask |= fault.bit()
	}
	return mask
}

// hbFaultBudget is FaultBudget.
type hbFaultBudget struct {
	allowed uint64
	fired   uint64
}

// newHBFaultBudget is FaultBudget::new. Its assertions panic.
func newHBFaultBudget(required, offered uint64) hbFaultBudget {
	processes := hbFaultDaemonCrash.bit() | hbFaultWorkerCrash.bit()
	if required&processes != processes {
		panic("every process scenario requires daemon and worker crashes")
	}
	if required&offered != required {
		panic("an applicable fault has zero budget")
	}
	if required != offered {
		panic("this bounded scenario allows exactly one of each applicable fault")
	}
	return hbFaultBudget{allowed: offered}
}

func (b hbFaultBudget) applicable(fault hbFault) bool { return b.allowed&fault.bit() != 0 }

func (b hbFaultBudget) available(fault hbFault) bool {
	return b.allowed&fault.bit() != 0 && !b.hasFired(fault)
}

// hasFired is FaultBudget::fired.
func (b hbFaultBudget) hasFired(fault hbFault) bool { return b.fired&fault.bit() != 0 }

func (b *hbFaultBudget) fire(fault hbFault) {
	if !b.available(fault) {
		panic("assertion failed: self.available(fault)")
	}
	b.fired |= fault.bit()
}

// hbOption is Option<T> for a comparable T, comparable itself so a state that
// holds one can be its own key.
type hbOption[T comparable] struct {
	value T
	some  bool
}

func hbSomeOf[T comparable](value T) hbOption[T] { return hbOption[T]{value: value, some: true} }

func (o hbOption[T]) isNone() bool { return !o.some }

// hbExpectPanic runs work and fails unless it panics with a message that
// contains expected (Rust's #[should_panic(expected = ...)]).
func hbExpectPanic(t *testing.T, expected string, work func()) {
	t.Helper()
	defer func() {
		t.Helper()
		recovered := recover()
		if recovered == nil {
			t.Fatalf("expected a panic containing %q", expected)
		}
		message, _ := recovered.(string)
		if !strings.Contains(message, expected) {
			t.Fatalf("panic %v does not contain %q", recovered, expected)
		}
	}()
	work()
}

func TestZeroFaultBudgetIsRejected(t *testing.T) {
	processes := hbFaultDaemonCrash.bit() | hbFaultWorkerCrash.bit()
	hbExpectPanic(t, "an applicable fault has zero budget", func() {
		newHBFaultBudget(processes|hbFaultPeer.bit(), processes)
	})
}

func TestMissingProcessCrashIsRejected(t *testing.T) {
	required := hbFaultWorkerCrash.bit()
	hbExpectPanic(t, "every process scenario requires daemon and worker crashes", func() {
		newHBFaultBudget(required, required)
	})
}

// hbFinishWhen is `model.checker().finish_when(HasDiscoveries::AllOf(names))`:
// the search stops once every named property has a discovery. The same
// breadth-first search stops exactly then when the model offers only the named
// properties, as the checker stops when every property it knows has one.
type hbFinishWhen[S, A any] struct {
	Model[S, A]
	names []string
}

func (m hbFinishWhen[S, A]) Properties() []ModelProperty[S] {
	return modelKeepNamed(m.Model.Properties(), m.names...)
}

// AllProperties is the properties of the model the search ran on, before the
// filter, as Rust's checker.model().properties() lists them.
func (m hbFinishWhen[S, A]) AllProperties() []ModelProperty[S] { return m.Model.Properties() }

func (m hbFinishWhen[S, A]) ValueKey(state S) any { return modelIdentity(m.Model, state) }

func (m hbFinishWhen[S, A]) WithinBoundary(state S) bool { return withinBoundary(m.Model, state) }

// hbCheckUntil runs the search of hbFinishWhen with no depth limit.
func hbCheckUntil[S, A any](model Model[S, A], names []string) *ModelChecker[S, A] {
	return ModelCheckBFS[S, A](hbFinishWhen[S, A]{Model: model, names: names})
}

// hbAssertFaultWitnesses asserts that the checker discovered every `sometimes`
// property generated from each scenario's action list, even in mutant tests.
// Other `sometimes` properties are coverage observations (Rust:
// assert_fault_witnesses).
func hbAssertFaultWitnesses[S, A any](t *testing.T, checker *ModelChecker[S, A]) {
	t.Helper()
	properties := checker.model.Properties()
	if all, ok := checker.model.(interface{ AllProperties() []ModelProperty[S] }); ok {
		properties = all.AllProperties()
	}
	for _, property := range properties {
		if property.Expectation != ModelSometimes {
			continue
		}
		switch property.Name {
		case "worker_pending_finish_crash_reachable",
			"daemon_notice_crash_reachable",
			"worker_receipt_crash_reachable",
			"both_crashes_recover",
			"retained_open_turn_restarts",
			"evicted_open_turn_restarts",
			"reminder_handback_reachable",
			"reminder_fallback_reachable",
			"not_news_reachable",
			"both_keys_reachable":
		default:
			checker.AssertAnyDiscovery(t, property.Name)
		}
	}
}
