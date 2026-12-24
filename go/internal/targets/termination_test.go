// Port of the tests in mj-targets/src/termination.rs.

package targets

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
)

var interruptSuppressionTestLock sync.Mutex

func terminationTestCoordinator() *Coordinator {
	token, cancel := context.WithCancel(context.Background())
	return &Coordinator{token: token, cancel: cancel, signalsSeen: &atomic.Uint32{}}
}

func TestFirstThenRepeatedSignalTransitionsToForce(t *testing.T) {
	var signalsSeen atomic.Uint32
	if action := nextSignalAction(&signalsSeen); action != signalActionGraceful {
		t.Fatalf("first action = %v, want Graceful", action)
	}
	if action := nextSignalAction(&signalsSeen); action != signalActionForce {
		t.Fatalf("second action = %v, want Force", action)
	}
}

func TestSuppressedInterruptDoesNotAdvanceShutdown(t *testing.T) {
	interruptSuppressionTestLock.Lock()
	defer interruptSuppressionTestLock.Unlock()
	coordinator := terminationTestCoordinator()

	guard := SuppressInterrupts()
	coordinator.receivedSignal(signalInterrupt)
	if coordinator.Token().Err() != nil {
		t.Fatal("a suppressed interrupt cancelled the coordinator")
	}
	if seen := coordinator.signalsSeen.Load(); seen != 0 {
		t.Fatalf("signals seen = %d, want 0", seen)
	}

	guard.End()
	coordinator.receivedSignal(signalInterrupt)
	if coordinator.Token().Err() == nil {
		t.Fatal("an unsuppressed interrupt did not cancel the coordinator")
	}
	if seen := coordinator.signalsSeen.Load(); seen != 1 {
		t.Fatalf("signals seen = %d, want 1", seen)
	}
}

// A typed Ctrl-C counts as the first request and never as a repeated one,
// however many are read and whatever signal came first. A force would end the
// test process.
func TestATypedInterruptNeverCountsAsARepeatedSignal(t *testing.T) {
	interruptSuppressionTestLock.Lock()
	defer interruptSuppressionTestLock.Unlock()
	interruptTogether := func(coordinator *Coordinator) {
		start := make(chan struct{})
		var running sync.WaitGroup
		for range 8 {
			running.Go(func() {
				<-start
				coordinator.Interrupt()
			})
		}
		close(start)
		running.Wait()
		if coordinator.Token().Err() == nil {
			t.Fatal("the interrupts did not cancel the coordinator")
		}
	}
	for range 200 {
		typed := terminationTestCoordinator()
		interruptTogether(typed)
		if seen := typed.signalsSeen.Load(); seen != 1 {
			t.Fatalf("typed interrupts counted as %d signals, want 1", seen)
		}
		if action := nextSignalAction(typed.signalsSeen); action != signalActionForce {
			t.Fatalf("a signal after a typed interrupt = %v, want Force", action)
		}

		first := terminationTestCoordinator()
		first.receivedSignal(signalTerminate)
		interruptTogether(first)
		if seen := first.signalsSeen.Load(); seen != 1 {
			t.Fatalf("typed interrupts after a signal counted as %d signals, want 1", seen)
		}
	}
}

func TestCoordinatorCancellationFansOutToLateSubscribers(t *testing.T) {
	interruptSuppressionTestLock.Lock()
	coordinator := terminationTestCoordinator()
	early, cancelEarly := context.WithCancel(coordinator.Token())
	defer cancelEarly()
	coordinator.receivedSignal(signalTerminate)
	interruptSuppressionTestLock.Unlock()
	late, cancelLate := context.WithCancel(coordinator.Token())
	defer cancelLate()
	<-early.Done()
	<-late.Done()
}
