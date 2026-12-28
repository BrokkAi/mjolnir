//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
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

type startupRecoveryOutcome struct {
	report bool
	err    error
}

// startStartupSuspendRecovery runs the startup task's recovery of the
// fixture's interrupted suspend.
func startStartupSuspendRecovery(fixture windowsRecoveryFixture, shutdown context.Context, deferred bool, hold *core.UpgradeWork) <-chan startupRecoveryOutcome {
	done := make(chan startupRecoveryOutcome, 1)
	go func() {
		report, err := fixture.state.recoverInterruptedSuspend(context.Background(), shutdown, fixture.childID, deferred, hold)
		done <- startupRecoveryOutcome{report: report, err: err}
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
	done := make(chan startupRecoveryOutcome, 1)
	go func() {
		report, err := state.recoverInterruptedSuspend(ctx, ctx, id, false, nil)
		done <- startupRecoveryOutcome{report, err}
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

// recoveredDestroyInTeardown is a destroy that startup recovery started,
// holding a clone of the startup admission as runDaemonRuntime does, and that
// now waits in its target teardown for the session's live sync turn to end: a
// wait that only its context can stop, as a destroy of a slow or unreachable
// target waits.
type recoveredDestroyInTeardown struct {
	state     *RuntimeState
	sessionID string
	recovered <-chan error
	// syncTurn holds the live sync slot; releasing it lets the teardown go on.
	syncTurn *core.ProjectMemorySyncGuard
}

func startRecoveredDestroyInTeardown(t *testing.T, ctx context.Context) recoveredDestroyInTeardown {
	t.Helper()
	state, recovery, upgrades := testRuntimeStateLoadingTheStoreWithLiveRecovery(t)
	// The coordinator stays reachable for the whole test: dropping it closes
	// the session gate.
	t.Cleanup(func() { _ = upgrades })
	workspace, err := store.CreateWorkspace("Destroy recovery")
	parkedMust(t, err)
	const sessionID = "0123456789abcdef0123456789abcdef"
	session := runtimeTestSession(sessionID, workspace.ID, core.SessionStateError)
	session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(sessionID)}
	resumeSaveSession(t, &session)
	syncTurn, turn, started := recovery.ProjectMemorySyncSlot(sessionID).StartTurn()
	if !started {
		t.Fatal("the live sync slot is busy")
	}
	t.Cleanup(syncTurn.Release)
	startup, err := core.UpgradeStartupRecovery()
	parkedMust(t, err)
	hold := startup.Clone()
	startup.Release()
	gate := core.UpgradeGate()
	// The last point before the destroy registers: the startup hold must
	// still be held there, and the destroy's own hold already taken, so the
	// gate is never left without either.
	beforeRegistration := make(chan []string, 1)
	lifecycleCommitDecided = func(id string) {
		if id == sessionID {
			beforeRegistration <- gate.ActiveLabels()
		}
	}
	t.Cleanup(func() { lifecycleCommitDecided = nil })
	recovered := make(chan error, 1)
	go func() {
		defer hold.Release()
		_, err := state.recoverDestruction(ctx, sessionID, hold)
		recovered <- err
	}()
	// The teardown asks the turn to end before it waits for the slot.
	select {
	case <-turn.Done():
	case <-ctx.Done():
		t.Fatalf("the recovered destroy never reached its teardown; blockers %v", gate.ActiveLabels())
	}
	if labels := <-beforeRegistration; !slices.Contains(labels, "daemon startup recovery") ||
		!slices.ContainsFunc(labels, func(label string) bool { return strings.HasPrefix(label, core.DestroyLabel) }) {
		t.Fatalf("blockers just before the recovered destroy registered = %v, want the startup hold and the destroy hold", labels)
	}
	// Only destroys hold the gate during the teardown, so a handoff waits for
	// them up to the destroy bound and no longer.
	onlyDestroys := func() bool {
		labels := gate.ActiveLabels()
		return len(labels) != 0 && !slices.ContainsFunc(labels, func(label string) bool { return !strings.HasPrefix(label, core.DestroyLabel) })
	}
	for deadline := time.Now().Add(daemonTestWait); !onlyDestroys(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("blockers during the recovered destroy's teardown = %v, want only %q", gate.ActiveLabels(), core.DestroyLabel)
		}
	}
	t.Cleanup(gate.ExpireDrainForTest)
	if gate.TryClose() {
		t.Fatal("the gate closed while the recovered destroy tore its target down")
	}
	if !gate.DestroysHoldTheStop() {
		t.Fatal("the recovered destroy's teardown does not hold the stop")
	}
	return recoveredDestroyInTeardown{state: state, sessionID: sessionID, recovered: recovered, syncTurn: syncTurn}
}

func TestDelayedDestroyRecoverySkipsMarkedFailure(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	id := strings.Repeat("1", 32)
	record := store.CheckpointTestSession(id)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(id)}
	record.State = core.SessionStateError
	record.SetLastFailure(core.SessionFailureDestruction, "legacy failure")
	requireNoError(t, store.SaveSession(&record))
	requireNoError(t, checkPendingDestroy(id))

	// An explicit retry failed while startup recovery was waiting for admission.
	_, err := store.BeginSessionDestroy(id)
	requireNoError(t, err)
	record.SetLastFailure(core.SessionFailureDestruction, "retry failed")
	requireNoError(t, store.SaveLifecycleSession(&record))
	if err := checkPendingDestroy(id); !errors.Is(err, errNoPendingDestroy) {
		t.Errorf("registration after failed retry = %v, want no pending destroy", err)
	}
}

// A crash can leave Destroying with a verified checkpoint, with or without
// a failure stamp from SaveFailedClose. Only the owner can retry Destroy.
func TestInterruptedDestroyRequiresExplicitRetry(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	settled := strings.Repeat("3", 32)
	legacy := strings.Repeat("4", 32)
	ids := []string{strings.Repeat("1", 32), strings.Repeat("2", 32), settled}
	for _, id := range append(ids, legacy) {
		meta := daemonPurgeSave(t, id)
		record := store.CheckpointTestSession(id)
		record.Checkpoint = &meta
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(id)}
		requireNoError(t, store.SaveSession(&record))
		if id != legacy {
			_, err := store.BeginSessionDestroy(id)
			requireNoError(t, err)
		}
		want := core.SessionStateDestroying
		switch id {
		case ids[1]:
			record.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
			_, err := store.SaveFailedClose(&record, false)
			requireNoError(t, err)
		case settled, legacy:
			want = core.SessionStateError
			record.State = want
			record.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
			requireNoError(t, store.SaveLifecycleSession(&record))
		}
		hold, err := store.SessionRecoveryHold(id)
		requireNoError(t, err)
		if (hold == core.RecoveryHoldFailedDestroy) != (id != legacy) {
			t.Errorf("%s: interrupted destroy hold = %v", id, hold)
		}
		if got := resumeDurableRecord(t, id).State; got != want {
			t.Fatalf("%s: before startup = %v, want %v", id, got, want)
		}
	}
	skipReplay, err := prepareFailedDestroys()
	requireNoError(t, err)
	state := testRuntimeStateLoadingTheStore(t)
	active := withOwner(state, (*runtimeStateOwner).activeRecords)
	if got := interruptedSuspendSessionIDs(active); len(got) != 0 {
		t.Errorf("automatic closes = %v", got)
	}
	if _, got := state.partitionRestarts(active, nil, skipReplay); !slices.Equal(got, []string{legacy}) {
		t.Errorf("automatic destroys = %v, want only %s", got, legacy)
	}
	for _, id := range ids {
		if _, skip := skipReplay[id]; !skip {
			t.Errorf("%s: stale operations may replay", id)
		}
		record := resumeDurableRecord(t, id)
		if id == settled && (record.FailureKind() != core.SessionFailureDestruction || *record.LastError != "destroy failed") {
			t.Errorf("settled failure changed: %+v", record.LastFailureFact())
		}
		if record.State != core.SessionStateError {
			t.Errorf("%s: after startup = %v", id, record.State)
		}
		err := state.ResumeSession(t.Context(), client.ResumeSessionRequest{SessionID: id, WorkspaceID: record.WorkspaceID, ProfileID: record.LastProfile, TargetTemplateID: record.TargetTemplateID})
		if refusal, ok := core.RefusalOf(err); !ok || !refusal.IsFinal() || !strings.Contains(refusal.Message(), "mj destroy --session "+id) {
			t.Errorf("%s: resume = %v", id, err)
		}
		requireNoError(t, state.ForceDestroySession(t.Context(), id, controller.BranchDispositionKeep))
		if resumeDurableRecord(t, id) != nil {
			t.Errorf("%s: explicit Destroy left the session behind", id)
		}
	}
}

// A recovered destroy holds its own "session destroy" admission, which a
// handoff waits for only up to DestroyWaitBound. Once that destroy has
// registered, the startup recovery that started it must stop holding the
// gate, and its teardown must hold nothing else, or the handoff waits for
// the whole destroy (#3374).
func TestStartupDestroyRecoveryLeavesTheHandoffToTheDestroyHold(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	destroy := startRecoveredDestroyInTeardown(t, ctx)
	destroy.syncTurn.Release()
	select {
	case err := <-destroy.recovered:
		parkedMust(t, err)
	case <-ctx.Done():
		t.Fatal("the recovered destroy never finished")
	}
	if record := resumeDurableRecord(t, destroy.sessionID); record != nil {
		t.Fatalf("the recovered destroy left the session: %+v", record)
	}
	gate := core.UpgradeGate()
	// The destroy's own writes can still be settling, as each holds admission.
	pollDaemonTest(t, daemonTestWait, "admission released after the destroy", func() bool { return len(gate.ActiveLabels()) == 0 })
	if !gate.TryClose() {
		t.Fatal("nothing holds admission, but the handoff is refused")
	}
}

// Past the destroy bound the handoff closes the gate and shutdown joins the
// destroy's lifecycle. A teardown waiting on something only its context can
// stop must stop then, leaving the session for the next daemon, instead of
// holding the shutdown until the watchdog ends the process (#3374).
func TestShutdownStopsARecoveredDestroyWaitingInItsTeardown(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), daemonTestWait)
	defer cancel()
	destroy := startRecoveredDestroyInTeardown(t, ctx)
	// Well inside the watchdog's shutdownForceExitTimeout; the sync turn is
	// never given up.
	joined, stopJoining := context.WithTimeout(ctx, shutdownForceExitTimeout/2)
	defer stopJoining()
	if err := destroy.state.cancelAndWaitLifecycles(joined); err != nil {
		t.Fatalf("shutdown could not join the destroy waiting in its teardown: %v", err)
	}
	select {
	case err := <-destroy.recovered:
		if err == nil {
			t.Fatal("the interrupted destroy reported success")
		}
	case <-ctx.Done():
		t.Fatal("the interrupted destroy never answered its recovery")
	}
	// The next daemon finishes the destroy from what it left: a record that
	// still names its target, failed as a destroy or stopped mid-close.
	if record := resumeDurableRecord(t, destroy.sessionID); record == nil || !(isInterruptedDestroy(record) || controller.IsInterruptedClose(record)) {
		t.Fatalf("the interrupted destroy left no record the next daemon recovers: %+v", record)
	}
	gate := core.UpgradeGate()
	pollDaemonTest(t, daemonTestWait, "destroy admission released after shutdown", func() bool {
		return !slices.ContainsFunc(gate.ActiveLabels(), func(label string) bool { return strings.HasPrefix(label, core.DestroyLabel) })
	})
}

// A person's Suspend that joins a startup recovery which then finds the close
// already settled must not be told the session was suspended.
func TestStartupSuspendRecoveryRefusesJoinedSuspendAfterSettledClose(t *testing.T) {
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
	recovered := make(chan startupRecoveryOutcome, 1)
	go func() {
		skipped, err := state.recoverSuspension(ctx, id, nil)
		recovered <- startupRecoveryOutcome{report: !skipped, err: err}
	}()
	waitHook(t, reached, "startup preparation")
	stopped := *original
	stopped.State = core.SessionStateStopped
	parkedMust(t, store.SaveSuspendedSession(&stopped))
	parkedMust(t, store.SaveResumedSession(original, nil))
	// Hold the recovery after its work, while its lifecycle is still
	// running and joinable.
	hooks := t.TempDir()
	core.EnableTestHooks()
	t.Setenv("MJ_CHAOS_ISOLATED", "1")
	t.Setenv("MJ_TEST_HOOK", "lifecycle_reservation_before_result_publication")
	t.Setenv("MJ_TEST_HOOK_DIR", hooks)
	remove()
	resume <- struct{}{}
	pollDaemonTest(t, daemonTestWait, "the recovery's finished work", func() bool {
		_, err := os.Stat(filepath.Join(hooks, "lifecycle_reservation_before_result_publication.reached"))
		return err == nil
	})
	joined, err := state.startSuspendSession(ctx, id, core.SuspendConsent{})
	parkedMust(t, err)
	parkedMust(t, os.WriteFile(filepath.Join(hooks, "lifecycle_reservation_before_result_publication.continue"), nil, 0600))
	_, err = waitStartedLifecycle(ctx, joined)
	snapshot, snapshotErr := store.ActorSubmissionCheck(id, nil)
	parkedMust(t, snapshotErr)
	if snapshot.State == nil || *snapshot.State != core.SessionStateRunning {
		t.Fatalf("session after the settled recovery = %+v", snapshot)
	}
	if _, refused := core.RefusalOf(err); !refused {
		t.Fatalf("joined Suspend of a session that kept running = %v, want a refusal", err)
	}
	if record, readErr := store.ReadDurableSessionRecord(id); readErr != nil || record.LastError != nil {
		t.Fatalf("the refused join recorded a failure on the running session: %+v, %v", record, readErr)
	}
	select {
	case outcome := <-recovered:
		if outcome.report || outcome.err != nil {
			t.Fatalf("recovery of a settled close = %+v, want a skip", outcome)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestStartupWindowsDestroyRecoveryAfterDrainLapses(t *testing.T) {
	testStartupWindowsDestroyDrain(t, "lapse")
}

func TestStartupWindowsDestroyRecoveryOnGateClose(t *testing.T) {
	testStartupWindowsDestroyDrain(t, "close")
}

func TestStartupWindowsDestroyRecoverySkipsSettledDestroy(t *testing.T) {
	testStartupWindowsDestroyDrain(t, "settled")
}

func TestStartupWindowsDestroyRecoveryOnShutdown(t *testing.T) {
	testStartupWindowsDestroyDrain(t, "shutdown")
}

func testStartupWindowsDestroyDrain(t *testing.T, outcome string) {
	t.Helper()
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	fixture := installWindowsRecoverySSH(t)
	workspace, err := store.CreateWorkspace("Windows destroy handoff")
	parkedMust(t, err)
	const id = "11111111111111111111111111111111"
	session := runtimeTestSession(id, workspace.ID, core.SessionStateError)
	session.SetLastFailure(core.SessionFailureDestruction, "destroy failed")
	session.Target = core.TargetLocatorSshBare{Host: "win.test", Workspace: `.local\share\hel\workspaces\` + id}
	settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateSshBare{SSH: core.SshConnection{Host: "win.test", Os: core.SshHostOsWindows}, WorkspacePrefix: `.local\share\hel\workspaces`})
	session.TargetRuntime = &settings
	resumeSaveSession(t, &session)
	state := testRuntimeStateLoadingTheStore(t)
	shutdown, stop := context.WithCancel(t.Context())
	defer stop()
	done := make(chan startupRecoveryOutcome, 1)
	go func() {
		report, err := state.recoverInterruptedDestroy(t.Context(), shutdown, id, true, nil)
		done <- startupRecoveryOutcome{report, err}
	}()
	gate := core.UpgradeGate()
	defer gate.ExpireDrainForTest()
	// Admit a user's Resume before the drain, but finish it while startup waits.
	var resume startedLifecycle
	finish := make(chan struct{})
	if outcome == "settled" {
		pollDaemonTest(t, daemonTestWait, "destroy preparation", func() bool {
			_, err := os.Stat(fixture.entered)
			return err == nil
		})
		resume, err = state.admitPreparedLifecycle(t.Context(), id, lifecycleKindResume,
			lifecycleStartRequest("user-resume", nil, nil), nil,
			func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
				select {
				case <-finish:
					running := session
					running.State = core.SessionStateRunning
					running.LastError, running.LastFailure = nil, nil
					return daemonLifecycleResultDone{}, store.SaveSession(&running)
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
		parkedMust(t, err)
	}
	checkReceipt := func() {
		completion, err := state.waitSessionLifecycle(t.Context(), resume.receipt)
		parkedMust(t, err)
		if _, ok := completion.(client.LifecycleCompletionDone); !ok {
			t.Errorf("Resume receipt = %#v, want Done", completion)
		}
	}
	drainDuringWindowsPreparation(t, fixture)
	switch outcome {
	case "lapse":
		gate.ExpireDrainForTest()
		pollDaemonTest(t, daemonTestWait, "destroy to prepare Windows again after the lapse", func() bool {
			select {
			case result := <-done:
				t.Fatalf("destroy recovery ended without retrying: %+v", result)
			default:
			}
			_, err := os.Stat(fixture.entered)
			return err == nil
		})
		stop()
	case "settled":
		close(finish)
		_, err = waitStartedLifecycle(t.Context(), resume)
		parkedMust(t, err)
		session.State = core.SessionStateRunning
		checkReceipt()
		// Let the retry finish preparation and recheck the session under admission.
		parkedMust(t, os.WriteFile(os.Getenv("MJ_TEST_CLOSE_RELEASE"), nil, 0600))
		gate.ExpireDrainForTest()
	case "close":
		if !gate.TryClose() {
			t.Fatalf("destroy held admission while waiting: %v", gate.ActiveLabels())
		}
	case "shutdown":
		stop()
	}
	select {
	case result := <-done:
		if outcome == "settled" {
			checkReceipt()
		}
		if result.err != nil || result.report {
			t.Errorf("recovery result = %+v for %s", result, outcome)
		}
	case <-time.After(daemonTestWait):
		t.Fatal("destroy recovery kept waiting")
	}
	record, err := store.ReadDurableSessionRecord(id)
	parkedMust(t, err)
	if record == nil || record.State != session.State || record.Target != session.Target || (outcome != "settled" && !isInterruptedDestroy(record)) {
		t.Fatalf("interrupted destroy changed: %+v", record)
	}
}
