// Port of the inline test module of mj-daemon/src/daemon/diagnostics.rs.

package daemon

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

const (
	diagnosticsTestTick  = 5 * time.Millisecond
	diagnosticsTestStall = 100 * time.Millisecond
	// Bounds waits that loaded test machines can stretch; passing runs
	// finish in milliseconds.
	diagnosticsRecoveryDeadline = 10 * time.Second
)

// diagnosticsObserved is a report with the blocking operations the reporter
// saw when it made it.
type diagnosticsObserved struct {
	report     report
	operations []core.BlockingOperationSnapshot
	known      bool
}

// Rust blocks its single-threaded runtime with a synchronous wait, so the
// runtime's heartbeat stops while the reporter thread keeps observing. Go's
// scheduler preempts a blocked goroutine's peers, so no wait can stop the
// heartbeat task; this test runs the reporter's loop on a progress record
// whose runtime clock the test alone advances, which is the same fault: the
// runtime clock and the serving clock both stop, and the report arrives
// while nothing else runs.
//
// Hard-won: #1263: one serving tick left a 100 ms recovery window that loaded runs missed.
func TestDiagnosticsReportAStalledRuntimeBeforeItCanRunAgain(t *testing.T) {
	observed := &progress{started: time.Now()}
	observed.serving.Store(notServing)
	reports := async.NewUnbounded[diagnosticsObserved]()
	reportedStall := false
	stopping := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		progressObserve(observed, stopping, diagnosticsTestTick, diagnosticsTestStall, diagnosticsTestTick, func(arg report) {
			operations, known := core.ActiveBlockingOperations()
			switch arg := arg.(type) {
			case reportStalled:
				if reportedStall {
					return
				}
				// Other tests execute target commands concurrently.
				// A contended registry deliberately returns None; wait
				// for a later nonblocking snapshot that sees our guard.
				// Either clock can cross the threshold first, because
				// their last ticks are a few milliseconds apart, so
				// also wait for a sample in which both are stale.
				threshold := uint64(diagnosticsTestStall.Milliseconds())
				if arg.runtimeMs >= threshold && arg.servingMs != nil && *arg.servingMs >= threshold && known &&
					slices.ContainsFunc(operations, func(operation core.BlockingOperationSnapshot) bool {
						return operation.Purpose == "diagnostics-runtime-blocked"
					}) {
					if err := reports.Send(diagnosticsObserved{report: arg, operations: operations, known: known}); err != nil {
						t.Errorf("the test stopped listening: %v", err)
					}
					reportedStall = true
				}
			case reportRecovered:
				if reportedStall {
					if err := reports.Send(diagnosticsObserved{report: arg, operations: operations, known: known}); err != nil {
						t.Errorf("the test stopped listening: %v", err)
					}
				}
			}
		})
	}()
	observed.runtimeTick()
	observed.servingTick()
	observed.phaseField.Store(uint32(servingPhaseWaiting))
	blocked := core.BlockingOperationStart("diagnostics-runtime-blocked", "ssh")
	receive, cancelReceive := context.WithTimeout(context.Background(), diagnosticsRecoveryDeadline)
	defer cancelReceive()
	first, ok := reports.Recv(receive)
	if !ok {
		t.Fatal("no stall report")
	}
	stalled, isStalled := first.report.(reportStalled)
	if !isStalled || stalled.runtimeMs < 100 || stalled.servingMs == nil || *stalled.servingMs < 100 {
		t.Fatalf("expected a stall of both clocks, got %#v", first.report)
	}
	if !first.known || !slices.ContainsFunc(first.operations, func(operation core.BlockingOperationSnapshot) bool {
		return operation.Purpose == "diagnostics-runtime-blocked"
	}) {
		t.Fatalf("the report did not name the blocked operation: %#v", first.operations)
	}
	blocked.End()
	// The daemon's serving loop ticks on every pass, so recovery needs the
	// runtime and the serving loop to be fresh in the same sample. Keep
	// ticking like the real loop until the observer sees it; one tick
	// leaves only a 100 ms window, which a loaded machine can miss.
	deadline := time.Now().Add(diagnosticsRecoveryDeadline)
	for recovered := false; !recovered; {
		observed.runtimeTick()
		observed.servingTick()
		observed.phaseField.Store(uint32(servingPhaseWaiting))
		next, available, closed := reports.TryRecv()
		switch {
		case available:
			if _, isRecovered := next.report.(reportRecovered); !isRecovered {
				t.Fatalf("expected a recovery report, got %#v", next.report)
			}
			recovered = true
		case closed:
			t.Fatal("reporter stopped")
		default:
			if !time.Now().Before(deadline) {
				t.Fatal("no recovery report")
			}
			time.Sleep(diagnosticsTestTick)
		}
	}
	close(stopping)
	// A starved test process can stall and recover again before the stop;
	// such reports are valid. Only a reporter that never stops fails.
	select {
	case <-finished:
	case <-time.After(diagnosticsRecoveryDeadline):
		t.Fatal("reporter did not stop")
	}
	for {
		next, available, _ := reports.TryRecv()
		if !available {
			break
		}
		if _, isRecovered := next.report.(reportRecovered); !isRecovered {
			t.Fatalf("expected only recovery reports after the first, got %#v", next.report)
		}
	}
}

// Hard-won: #1263: a starved process made the first stall sample show the runtime stalled too.
// Hard-won: #1478: startup recovery can precede the serving-only stall.
func TestDiagnosticsDistinguishAStuckServingLoopFromARunningRuntime(t *testing.T) {
	reports := async.NewUnbounded[report]()
	// Report every stalled sample, so a sample taken while the whole test
	// process was starved (both clocks stale, which is a correct report)
	// is followed by later ones.
	monitor, err := daemonProgressMonitorStartReporting(diagnosticsTestTick, diagnosticsTestStall, diagnosticsTestTick, func(arg report) {
		// The receiver can be gone after the test ends.
		_ = reports.Send(arg)
	})
	if err != nil {
		t.Fatal(err)
	}
	monitor.servingTick()
	monitor.phase(servingPhaseRecovery)
	wait, cancelWait := context.WithTimeout(context.Background(), diagnosticsRecoveryDeadline)
	defer cancelWait()
	for stuck := false; !stuck; {
		arg, ok := reports.Recv(wait)
		if !ok {
			t.Fatal("no report of a stuck serving loop with a running runtime")
		}
		switch arg := arg.(type) {
		case reportStalled:
			if arg.runtimeMs < 100 && arg.servingMs != nil && *arg.servingMs >= 100 {
				if arg.servingPhase != "publish recovery and upgrade results" {
					t.Fatalf("phase %q", arg.servingPhase)
				}
				stuck = true
			}
		case reportRecovered:
			// The observer starts before the first serving tick. A
			// startup runtime stall can recover after that tick, so
			// consume startup reports until the serving-only stall.
		}
	}
	// Tick like the daemon's serving loop until the observer sees both
	// clocks fresh in one sample.
	recovery, cancelRecovery := context.WithTimeout(context.Background(), diagnosticsRecoveryDeadline)
	defer cancelRecovery()
	for recovered := false; !recovered; {
		monitor.servingTick()
		tickWait, cancelTick := context.WithTimeout(recovery, diagnosticsTestTick)
		arg, ok := reports.Recv(tickWait)
		cancelTick()
		if ok {
			_, recovered = arg.(reportRecovered)
		} else if recovery.Err() != nil {
			t.Fatal("no recovery report")
		}
	}
	monitor.phase(servingPhaseShutdown)
	time.Sleep(diagnosticsTestStall * 2)
	// Shutdown stops observing the serving loop: only the runtime can
	// still count as stalled.
	if _, servingMs, stalled := monitor.progress.stalled(diagnosticsTestStall); stalled && servingMs != nil {
		t.Fatalf("shutdown still observes the serving loop: %d ms", *servingMs)
	}
	monitor.Drop()
	select {
	case <-monitor.stopped:
	case <-time.After(diagnosticsRecoveryDeadline):
		t.Fatal("reporter did not stop")
	}
}
