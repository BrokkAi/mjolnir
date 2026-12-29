// Port of mj-core/src/state/handback_machine/fault_budget.rs.
//
// Bounded fault budgets shared by handback scenarios.

package core

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/modelcheck"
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
	hbFaultParkConfirm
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

// hbInvariant registers a boolean state predicate as an invariant.
func hbInvariant[S modelcheck.State[S]](sys *modelcheck.System[S], name string, predicate func(S) bool) {
	sys.Invariant(name, func(s S) error {
		if !predicate(s) {
			return fmt.Errorf("%s failed", name)
		}
		return nil
	})
}

func hbRequireFaults[S any](t *testing.T, res modelcheck.Result[S], names []string) {
	t.Helper()
	if res.Truncated {
		t.Fatal("exploration truncated")
	}
	for _, name := range names {
		if _, ok := res.Witness(name); !ok {
			t.Errorf("missing fault witness %s", name)
		}
	}
}

func hbRequireViolation[S modelcheck.State[S]](t *testing.T, res modelcheck.Result[S], name string) {
	t.Helper()
	if v, ok := res.Violation(name); !ok {
		t.Fatalf("no violation for %s", name)
	} else {
		t.Log(modelcheck.FormatViolation(v))
	}
}

func hbRequireNamed[S modelcheck.State[S]](t *testing.T, sys *modelcheck.System[S], name string) {
	t.Helper()
	res := sys.Explore(modelcheck.Options{StopOnProperty: name, MaxStates: 10000000})
	if _, ok := res.Witness(name); ok {
		return
	}
	if v, ok := res.Violation(name); ok {
		t.Log(modelcheck.FormatViolation(v))
		return
	}
	t.Fatalf("no discovery for %s (truncated=%v)", name, res.Truncated)
}

// The large models encode each fact on its own line for readable traces.
func hbKeyBool(b []byte, name string, v bool) []byte {
	b = append(b, name...)
	b = append(b, '=')
	b = strconv.AppendBool(b, v)
	return append(b, '\n')
}
func hbKeyUint(b []byte, name string, v uint64) []byte {
	b = append(b, name...)
	b = append(b, '=')
	b = strconv.AppendUint(b, v, 10)
	return append(b, '\n')
}
func hbKeyOpt(b []byte, name string, v hbOptU8) []byte {
	b = append(b, name...)
	b = append(b, '=')
	b = strconv.AppendBool(b, v.some)
	b = append(b, '/')
	b = strconv.AppendUint(b, uint64(v.value), 10)
	return append(b, '\n')
}
func hbKeyJournal(b []byte, name string, j hbJournal) []byte {
	b = append(b, name...)
	b = append(b, '=')
	for _, v := range j {
		b = strconv.AppendBool(b, v.some)
		b = append(b, '/')
		b = strconv.AppendUint(b, uint64(v.value), 10)
		b = append(b, ',')
	}
	return append(b, '\n')
}
