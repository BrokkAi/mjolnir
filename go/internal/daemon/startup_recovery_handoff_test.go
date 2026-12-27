//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// A startup recovery of an interrupted suspend holds the startup admission,
// and the suspend it starts waits for a drain to end before it takes
// admission back after resumable work; the recovery must not hold the gate
// open while it waits for that suspend (#2759).
func TestStartupSuspendRecoveryLetsAHandoffClose(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := runningPhoneSession(t, ctx)
	parkedMust(t, state.recordSuspensionIntent(ctx, core.LatchRelaySession))
	reached, resume, remove := hookPair(&suspendAfterAcceptanceTestHook)
	defer remove()
	defer close(resume)
	// As runDaemonRuntime does: each recovery task holds a clone of the
	// startup admission, and the daemon gives up its own once it serves.
	startup, err := core.UpgradeStartupRecovery()
	parkedMust(t, err)
	hold := startup.Clone()
	startup.Release()
	recovered := make(chan error, 1)
	go func() {
		defer hold.Release()
		_, err := state.recoverSuspension(ctx, core.LatchRelaySession, hold)
		recovered <- err
	}()
	waitHook(t, reached, "recovered Suspend acceptance")
	g := core.UpgradeGate()
	defer g.ExpireDrainForTest()
	if g.TryClose() {
		t.Fatal("gate closed while the recovered Suspend held admission")
	}
	resume <- struct{}{}
	wait, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	if err := g.WaitForResumableWaiterForTest(wait); err != nil {
		t.Fatalf("the recovered Suspend never waited for the drain: %v, blockers %+v", err, g.Blockers())
	}
	// The Suspend now waits for the drain to end, so nothing that waits for
	// the Suspend may hold the gate open. The upgrading client renews the
	// drain every 250 ms, and so does each refusal here, so on a cycle the
	// Suspend keeps waiting for the whole loop.
	closed := g.TryClose()
	for range 12 {
		if closed {
			break
		}
		time.Sleep(250 * time.Millisecond)
		closed = g.TryClose()
	}
	if !closed {
		asked, ask := context.WithCancel(ctx)
		ask() // Answer at once whether the Suspend is still waiting.
		waiting := g.WaitForResumableWaiterForTest(asked) == nil
		t.Fatalf("handoff blocked after 3s of renewals, Suspend still waiting for the drain: %v, blockers %+v", waiting, g.Blockers())
	}
	select {
	case err := <-recovered:
		if !isUpgradeHandoffRefusal(err) {
			t.Fatalf("recovery after the handoff closed = %v, want the handoff refusal", err)
		}
	case <-ctx.Done():
		t.Fatal("recovery never finished after the handoff closed")
	}
}

type startupSuspendRecovery struct {
	report bool
	err    error
}

// startStartupSuspendRecovery runs the startup task's recovery of the
// fixture's interrupted suspend.
func startStartupSuspendRecovery(fixture windowsRecoveryFixture, shutdown context.Context, deferred bool, hold *core.UpgradeWork) <-chan startupSuspendRecovery {
	done := make(chan startupSuspendRecovery, 1)
	go func() {
		report, err := fixture.state.recoverInterruptedSuspend(context.Background(), shutdown, fixture.childID, deferred, hold)
		done <- startupSuspendRecovery{report: report, err: err}
	}()
	return done
}

// drainDuringWindowsPreparation starts a handoff drain while the recovery
// prepares the Windows host, and returns once the drain has stopped that
// preparation's SSH process.
func drainDuringWindowsPreparation(t *testing.T, fixture windowsRecoveryFixture) {
	t.Helper()
	pollDaemonTest(t, daemonTestWait, "recovery preparation", func() bool { _, err := os.Stat(fixture.entered); return err == nil })
	contents, err := os.ReadFile(fixture.pidPath)
	parkedMust(t, err)
	pid, err := strconv.Atoi(strings.TrimSpace(string(contents)))
	parkedMust(t, err)
	core.UpgradeGate().BeginDraining()
	pollDaemonTest(t, daemonTestWait, "preparation stopped by the drain", func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
	parkedMust(t, os.Remove(fixture.entered))
}

func windowsRecoveryDeferred(t *testing.T, fixture windowsRecoveryFixture) bool {
	t.Helper()
	hosts, err := windowsCleanupHosts(t.Context(), fixture.childID)
	parkedMust(t, err)
	if len(hosts) == 0 {
		t.Fatal("the fixture's recovery is not deferred for its Windows host")
	}
	return true
}

// A drain that stops startup recovery of an interrupted suspend and then
// lapses without a handoff leaves this daemon in charge: it must try the
// recovery again and report only that attempt's outcome (#3376).
func TestStartupSuspendRecoveryRetriesAfterAHandoffDrainLapses(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	fixture := newWindowsRecoveryFixture(t)
	done := startStartupSuspendRecovery(fixture, t.Context(), windowsRecoveryDeferred(t, fixture), nil)
	drainDuringWindowsPreparation(t, fixture)
	_, renameErr := fixture.state.SetSessionTitle(t.Context(), fixture.childID, "renamed during recovery")
	parkedMust(t, renameErr)
	core.UpgradeGate().ExpireDrainForTest()
	deadline := time.After(daemonTestWait)
	for retried := false; !retried; {
		select {
		case outcome := <-done:
			t.Fatalf("recovery ended after the drain lapsed instead of trying again: report %v, error %v", outcome.report, outcome.err)
		case <-deadline:
			t.Fatal("recovery never prepared the Windows host again after the drain lapsed")
		case <-time.After(10 * time.Millisecond):
			_, err := os.Stat(fixture.entered)
			retried = err == nil
		}
	}
	release, ok := os.LookupEnv("MJ_TEST_CLOSE_RELEASE")
	if !ok {
		t.Fatal("no fake SSH release path")
	}
	parkedMust(t, os.WriteFile(release, nil, 0600))
	select {
	case outcome := <-done:
		if !outcome.report || isUpgradeHandoffRefusal(outcome.err) {
			t.Fatalf("retried recovery = report %v, error %v; want its own outcome reported", outcome.report, outcome.err)
		}
	case <-time.After(daemonTestWait):
		t.Fatal("retried recovery never finished")
	}
}

// A recovery stopped by a drain must hold no startup admission while it
// waits, so the handoff can close the gate; then the next daemon recovers
// the durable Closing record and nothing is reported here (#3376).
func TestStartupSuspendRecoveryLeavesAClosedHandoffToTheNextDaemon(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	fixture := newWindowsRecoveryFixture(t)
	// As runDaemonRuntime does for a recovery that is not deferred: the task
	// holds a clone of the startup admission until its suspend registers.
	startup, err := core.UpgradeStartupRecovery()
	parkedMust(t, err)
	hold := startup.Clone()
	startup.Release()
	done := startStartupSuspendRecovery(fixture, t.Context(), false, hold)
	drainDuringWindowsPreparation(t, fixture)
	g := core.UpgradeGate()
	pollDaemonTest(t, daemonTestWait, "the handoff to close the gate", g.TryClose)
	select {
	case outcome := <-done:
		if outcome.report {
			t.Fatalf("recovery reported %v after the gate closed; want it left to the next daemon", outcome.err)
		}
	case <-time.After(daemonTestWait):
		t.Fatal("recovery kept waiting after the gate closed")
	}
	if _, err := os.Stat(fixture.entered); err == nil {
		t.Fatal("recovery prepared the Windows host again after the gate closed")
	}
}

// A session settled while its recovery waits for a drain to lapse is not
// suspended again.
func TestStartupSuspendRecoveryStopsWhenTheCloseSettledDuringTheDrain(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	fixture := newWindowsRecoveryFixture(t)
	done := startStartupSuspendRecovery(fixture, t.Context(), windowsRecoveryDeferred(t, fixture), nil)
	drainDuringWindowsPreparation(t, fixture)
	record, err := store.ReadDurableSessionRecord(fixture.childID)
	parkedMust(t, err)
	record.State = core.SessionStateParked
	parkedMust(t, store.RollbackAutoSuspendedClosing(record))
	core.UpgradeGate().ExpireDrainForTest()
	select {
	case outcome := <-done:
		if outcome.report {
			t.Fatalf("recovery of a settled close reported %v", outcome.err)
		}
	case <-time.After(daemonTestWait):
		t.Fatal("recovery of a settled close never ended")
	}
	if _, err := os.Stat(fixture.entered); err == nil {
		t.Fatal("recovery prepared the Windows host again for a settled close")
	}
}

// Shutdown ends a recovery that waits for a drain to lapse, without a report.
func TestStartupSuspendRecoveryWaitingForADrainEndsOnShutdown(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	fixture := newWindowsRecoveryFixture(t)
	defer core.UpgradeGate().ExpireDrainForTest()
	shutdown, shut := context.WithCancel(t.Context())
	defer shut()
	done := startStartupSuspendRecovery(fixture, shutdown, windowsRecoveryDeferred(t, fixture), nil)
	drainDuringWindowsPreparation(t, fixture)
	shut()
	select {
	case outcome := <-done:
		if outcome.report {
			t.Fatalf("recovery reported %v at shutdown", outcome.err)
		}
	case <-time.After(daemonTestWait):
		t.Fatal("recovery kept waiting for the drain after shutdown")
	}
}

func TestStartupSuspendRecoverySkipsSessionResumedBeforeAdmission(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	state := runningPhoneSession(t, ctx)
	const id = core.LatchRelaySession
	original, err := store.ReadDurableSessionRecord(id)
	parkedMust(t, err)
	parkedMust(t, state.recordSuspensionIntent(ctx, id))
	reached, resume, remove := hookPair(&suspendPreparedTestHook)
	defer remove()
	defer close(resume)
	done := make(chan startupSuspendRecovery, 1)
	go func() {
		report, err := state.recoverInterruptedSuspend(ctx, ctx, id, false, nil)
		done <- startupSuspendRecovery{report, err}
	}()
	waitHook(t, reached, "startup preparation")
	stopped := *original
	stopped.State = core.SessionStateStopped
	parkedMust(t, store.SaveSuspendedSession(&stopped))
	parkedMust(t, store.SaveResumedSession(original, nil))
	resume <- struct{}{}
	select {
	case outcome := <-done:
		if outcome.report || outcome.err != nil {
			t.Fatalf("recovery = %+v", outcome)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	snapshot, err := store.ActorSubmissionCheck(id, nil)
	parkedMust(t, err)
	consent, err := store.LoadClosingConsent(id)
	parkedMust(t, err)
	if snapshot.State == nil || *snapshot.State != core.SessionStateRunning || snapshot.CloseKind != nil || consent != nil {
		t.Fatalf("resumed session = %+v, consent = %+v", snapshot, consent)
	}
}
