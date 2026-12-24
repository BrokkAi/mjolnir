//go:build unix

package worker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// In these tests a FIFO stands in for a file on a file system that does not
// answer: opening it blocks until releaseFifoReader.

// awaitGoroutineIn waits until a goroutine has function (a "package.name("
// fragment) on its stack.
func awaitGoroutineIn(t *testing.T, what string, function string) {
	t.Helper()
	buffer := make([]byte, 1<<20)
	awaitAbortCondition(t, what, func() bool {
		for _, stack := range goroutineStacks(&buffer) {
			if strings.Contains(stack, function) {
				return true
			}
		}
		return false
	})
}

// returnsWhileStalled runs work and requires it to return although the read
// the test stalled has not ended. When it does not, release ends the read, so
// that work is over when the test fails.
func returnsWhileStalled(t *testing.T, what string, release func(), work func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		work()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		release()
		<-done
		t.Fatalf("%s waited for a read that cannot end", what)
	}
}

// inOwnProcess is whether this is the process the test does its work in. The
// first call starts that process, reports its result and returns false. The
// tests shut the process's runtime down, which then admits no more work.
func inOwnProcess(t *testing.T) bool {
	t.Helper()
	const child = "MJ_TEST_STALLED_HOME_CHILD"
	if os.Getenv(child) == t.Name() {
		return true
	}
	command := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.timeout=2m", "-test.v")
	command.Env = append(os.Environ(), child+"="+t.Name())
	output, err := command.CombinedOutput()
	if err != nil || !bytes.Contains(output, []byte("--- PASS: "+t.Name())) {
		t.Fatalf("%v\n%s", err, output)
	}
	return false
}

// joinBlockingWork is the worker's exit joining its blocking work, as
// workerbin's shutdownWorkerRuntime does.
func joinBlockingWork() {
	core.Shutdown(core.CurrentRuntime(), core.BlockingWorkAwait{}, 5*time.Second)
}

// Hard-won: #2399: a worker could not exit while an Antigravity scan waited for the harness home.
func TestAStalledAntigravityScanDoesNotHoldTheWorkersExit(t *testing.T) {
	if !inOwnProcess(t) {
		return
	}
	temp := antigravityDispatchTempDir(t)
	databases := createAntigravityDispatchDatabases(t, temp)
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	monitor := antigravityDispatchAttachMonitor(t, temp, relay)
	monitors := &taskMonitors{antigravity: monitor}
	databases.close()
	follower := monitor.follower
	if follower == nil || follower.tasks == nil || follower.summary == nil {
		t.Fatal("the monitor holds no open connections")
	}
	// The next scan sees another file and stalls as it opens it, with both
	// earlier connections still open.
	steps := filepath.Join(temp, "antigravity-cli", "conversations", antigravityDispatchNative+".db")
	makeAbortTestFifo(t, steps)
	if err := monitor.requestIdleReservationRefresh(relay, make(chan *uint64, 1)); err != nil {
		t.Fatal(err)
	}
	awaitGoroutineIn(t, "the scan to open the steps database", "worker.antigravityOpenReadonlyWithTimeout(")
	release := func() { releaseFifoReader(t, "the scan to open the steps database", steps) }

	returnsWhileStalled(t, "closing the monitors", release, monitors.close)
	// The coordinator and the worker's run both close the monitors.
	begun := time.Now()
	monitors.close()
	if waited := time.Since(begun); waited >= workerStopKillWait {
		t.Errorf("the second close waited %s again", waited)
	}
	returnsWhileStalled(t, "the worker's exit", release, joinBlockingWork)

	// The scan's own side closes what it held once the file system answers.
	release()
	monitor.closing.Wait()
	if follower.tasks != nil || follower.summary != nil {
		t.Error("the abandoned scan left its connections open")
	}
}

// Hard-won: #2399: a worker could not exit while a Kimi scan waited for the harness home.
func TestAStalledKimiScanDoesNotHoldTheWorkersExit(t *testing.T) {
	if !inOwnProcess(t) {
		return
	}
	fixture := kimiMonitorTestFixture(t, "")
	durable, err := openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	makeAbortTestFifo(t, fixture.wire)
	before := observedOrdinal(relay)
	ctx, abort := context.WithCancel(context.Background())
	defer abort()
	refreshed := make(chan error, 1)
	go func() { refreshed <- monitor.attach(ctx, kimiMonitorTestSession, nil, relay) }()
	awaitGoroutineIn(t, "the scan to open the journal", "worker.KimiWireFollowerOpen(")
	release := func() { releaseFifoReader(t, "the scan to open the journal", fixture.wire) }

	abort()
	returnsWhileStalled(t, "the aborted refresh", release, func() { err = <-refreshed })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("the aborted refresh returned %v", err)
	}
	// Tracking did not fail, so the conversation must not say that it did.
	if after := observedOrdinal(relay); after != before {
		t.Errorf("the aborted refresh wrote to the relay: ordinal %d became %d", before, after)
	}
	returnsWhileStalled(t, "the worker's exit", release, joinBlockingWork)
	release()
}

// Hard-won: #2399: a worker could not exit while an Antigravity Stop hook's read waited for the harness home.
func TestAStalledAntigravityStopSampleDoesNotHoldTheWorkersExit(t *testing.T) {
	if !inOwnProcess(t) {
		return
	}
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	relay := antigravityDispatchRelay(t, filepath.Join(temp, "relay"))
	configuration := sessionConfigurationOpening
	if _, err := recordRuntimeEventWithStartup(relay, map[string]core.RelayCommand{}, antigravityDispatchOpenedEvent(), &configuration, nil, nil); err != nil {
		t.Fatal(err)
	}
	summary := antigravitySummaryDBPath(home)
	if err := os.MkdirAll(filepath.Dir(summary), 0o700); err != nil {
		t.Fatal(err)
	}
	makeAbortTestFifo(t, summary)
	credentials := newSharedCredentials(antigravityDispatchCredentialEndpoint(core.HarnessKindAntigravity, home))
	ctx, abort := context.WithCancel(context.Background())
	defer abort()
	stopped := make(chan error, 1)
	go func() {
		_, err := handleAntigravityStop(ctx, relay, core.RelayRequestEnvelope{
			RequestID:       "stop",
			ProtocolVersion: core.RelayProtocolVersion,
			Request: core.RelayRequestAntigravityStop{
				ConversationID:    new(antigravityDispatchNative),
				FullyIdle:         new(false),
				TerminationReason: new("NO_TOOL_CALL"),
			},
		}, credentials)
		stopped <- err
	}()
	awaitGoroutineIn(t, "the sample to open the summary database", "worker.ReadSummaryRowDigest(")
	release := func() { releaseFifoReader(t, "the sample to open the summary database", summary) }
	abort()
	if err := <-stopped; !errors.Is(err, context.Canceled) {
		t.Errorf("the aborted Stop returned %v", err)
	}
	returnsWhileStalled(t, "the worker's exit", release, joinBlockingWork)
	release()
}

// Hard-won: #2399: after the harness had exited by itself, a worker whose scan was stalled ignored TERM.
func TestStoppingEndsTheWaitForACoordinatorInAStalledScan(t *testing.T) {
	fixture := kimiMonitorTestFixture(t, "")
	durable, err := openRelay(t, filepath.Join(fixture.temp, "relay"), kimiMonitorTestSession, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	relay := NewRelayCell(durable)
	makeAbortTestFifo(t, fixture.wire)
	monitor := newKimiTaskMonitor(kimiHome{path: fixture.home})
	monitor.nativeSessionID = new(kimiMonitorTestSession)
	shells := NewUserShellRegistry(fixture.temp, map[string]string{}, RuntimeEventSenderFrom(newRuntimeEventQueue(1)))
	acpExited := newCancellationToken()
	ctx, abort := context.WithCancel(context.Background())
	defer abort()
	coordinator := core.Spawn(func() coordinatorResult {
		accepted, err := runRelayCoordinatorWithQuiesce(ctx, relay, runtimeEventReceiverFrom(newRuntimeEventQueue(1)), newDispatchWakeChannel(), newCommandChannel(1), shells,
			&taskMonitors{kimi: monitor}, nil, nil, nil, nil, nil, nil, acpExited)
		return coordinatorResult{accepted: accepted, err: err}
	})
	// The coordinator's own poll starts the scan.
	awaitGoroutineIn(t, "the scan to open the journal", "worker.KimiWireFollowerOpen(")
	release := func() { releaseFifoReader(t, "the scan to open the journal", fixture.wire) }

	stopping := make(chan struct{})
	ended := make(chan coordinatorResult, 1)
	go func() {
		accepted, err := awaitCoordinatorAfterACP(relay, abort, coordinator, acpExited, stopping)
		ended <- coordinatorResult{accepted: accepted, err: err}
	}()
	awaitGoroutineParkedIn(t, "the worker to wait for the coordinator", "worker.awaitCoordinatorAfterACP(")
	close(stopping)
	returnsWhileStalled(t, "the stopping worker", release, func() {
		if result := <-ended; result.err != nil || result.accepted != nil {
			t.Errorf("the aborted coordinator ended with %v, %v", result.accepted, result.err)
		}
	})
	release()
	awaitNoGoroutineIn(t, "the abandoned scan to end", "worker.KimiWireFollowerOpen(")
}
