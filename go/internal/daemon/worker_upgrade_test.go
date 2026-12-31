// Port of the inline test module `tests` of mj-daemon/src/worker_upgrade.rs.

package daemon

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func upgradeTestSession(state core.SessionState) core.SessionRecord {
	return core.SessionRecord{

		WorkspaceID:      core.DefaultWorkspaceID,
		ID:               "session-1",
		Title:            "work",
		HarnessKind:      core.HarnessKindCodex,
		LastProfile:      "codex-1",
		BundleID:         "hel",
		TargetTemplateID: "podman",
		State:            state,
		CreatedAt:        "2026-08-09T12:00:00Z",
		UpdatedAt:        "2026-08-09T12:01:00Z",
	}
}

func upgradeObservation(workerBuild *string, quiet bool) WorkerUpgradeObservation {
	return WorkerUpgradeObservation{
		Session:     upgradeTestSession(core.SessionStateRunning),
		Config:      core.NewSharedSnapshot(core.DefaultConfig()),
		WorkerBuild: workerBuild,
		Quiet:       quiet,
	}
}

func buildOf(build string) *string { return &build }

func upgradeFailure(detail string) WorkerUpgradeResult {
	return WorkerUpgradeResult{
		SessionID: "session-1",
		Outcome:   async.Result[controller.WorkerUpgradeOutcome]{Err: errors.New(detail)},
	}
}

func upgradeSuccess(outcome controller.WorkerUpgradeOutcome) WorkerUpgradeResult {
	return WorkerUpgradeResult{
		SessionID: "session-1",
		Outcome:   async.Result[controller.WorkerUpgradeOutcome]{Value: outcome},
	}
}

func TestABusyTurnIsNeverUpgradedNoMatterHowLongItRuns(t *testing.T) {
	started := time.Now()
	policy := policyState{}
	twoDaysLater := started.Add(2 * 24 * time.Hour)

	busy := upgradeObservation(buildOf("old-build"), false)
	if policy.due(&busy, twoDaysLater) {
		t.Fatal("a busy turn was due")
	}
	quiet := upgradeObservation(buildOf("old-build"), true)
	if !policy.due(&quiet, twoDaysLater) {
		t.Fatal("the next quiet observation may upgrade without an age-based busy timeout")
	}
	unreported := upgradeObservation(nil, true)
	if !policy.due(&unreported, twoDaysLater) {
		t.Fatal("a worker too old to report a build is outdated")
	}
}

// A session that is closing, checkpointing or already stopped is not a
// session whose worker may be replaced underneath it. Only an unverified
// worker may also be replaced under a Disconnected record.
func TestOnlyARunningSessionIsDue(t *testing.T) {
	now := time.Now()
	policy := policyState{}
	for _, state := range []core.SessionState{
		core.SessionStateProvisioning,
		core.SessionStateDisconnected,
		core.SessionStateCheckpointing,
		core.SessionStateClosing,
		core.SessionStateDestroying,
		core.SessionStateStopped,
		core.SessionStateLost,
		core.SessionStateError,
		core.SessionStateDestroyedWithDataLoss,
	} {
		observation := upgradeObservation(buildOf("build-a"), true)
		observation.Session.State = state
		if policy.due(&observation, now) {
			t.Fatalf("%v", state)
		}
	}
	// A worker whose events failed verification keeps the session from
	// reaching Running, so its Disconnected record does not stop the swap;
	// every other state still does.
	unverified := upgradeObservation(buildOf("build-a"), true)
	unverified.Unverified = true
	unverified.Session.State = core.SessionStateDisconnected
	if !policy.due(&unverified, now) {
		t.Fatal("an unverified worker under a Disconnected record must be due")
	}
	unverified.Session.State = core.SessionStateClosing
	if policy.due(&unverified, now) {
		t.Fatal("an unverified worker of a closing session must not be due")
	}
}

// A proved build stays current until a different worker is observed.
func TestAWorkerProvedCurrentStaysTrustedForCoordinatorLifetime(t *testing.T) {
	now := time.Now()
	policy := policyState{}
	result := upgradeSuccess(controller.WorkerUpgradeOutcomeAlreadyCurrent{Build: "build-a"})
	policy.record(&result, now)

	same := upgradeObservation(buildOf("build-a"), true)
	if policy.due(&same, now) {
		t.Fatal("the proved build was due")
	}
	if policy.due(&same, now.Add(2*24*time.Hour)) {
		t.Fatal("the launched build remains trusted for the coordinator lifetime")
	}
	other := upgradeObservation(buildOf("build-b"), true)
	if !policy.due(&other, now) {
		t.Fatal("a different build is outdated however recently the last one was checked")
	}
}

// A failed upgrade waits, and waits longer each time, so a broken target
// is not restarted on every sync tick.
func TestAFailedUpgradeBacksOffAndWidens(t *testing.T) {
	now := time.Now()
	policy := policyState{}
	failure := upgradeFailure("install the current Mjolnir worker binary")
	policy.record(&failure, now)

	interval := workerUpgradeRetryInterval
	observation := upgradeObservation(buildOf("build-a"), true)
	if policy.due(&observation, now) {
		t.Fatal("due at once after a failure")
	}
	if policy.due(&observation, now.Add(interval-time.Second)) {
		t.Fatal("due before the interval")
	}
	if !policy.due(&observation, now.Add(interval)) {
		t.Fatal("not due after the interval")
	}

	policy.record(&failure, now)
	if policy.due(&observation, now.Add(interval*2-time.Second)) {
		t.Fatal("due before the doubled interval")
	}
	if !policy.due(&observation, now.Add(interval*2)) {
		t.Fatal("not due after the doubled interval")
	}
}

// A successful upgrade stops the session being probed again: the worker
// that answers next is the new one, and confirming it clears the failure
// run the upgrade itself was guarded by.
func TestASuccessfulUpgradeStopsTheProbingAndConfirmingItClearsTheBackoff(t *testing.T) {
	now := time.Now()
	policy := policyState{}
	failure := upgradeFailure("install the current Mjolnir worker binary")
	policy.record(&failure, now)
	upgraded := upgradeSuccess(controller.WorkerUpgradeOutcomeUpgraded{Build: "build-b"})
	policy.record(&upgraded, now)

	confirmed := upgradeObservation(buildOf("build-b"), true)
	policy.observe(&confirmed)
	if policy.consecutiveFailures != 0 {
		t.Fatalf("consecutive failures = %d", policy.consecutiveFailures)
	}
	if policy.failedAt != nil {
		t.Fatalf("failed at = %v", policy.failedAt)
	}
	if policy.due(&confirmed, now) {
		t.Fatal("the worker now runs the installed build, so nothing is due")
	}
}

// An upgrade that does not take - the worker comes back reporting a build
// that is still not the installed one - must not restart that worker on
// every freshness window forever.
func TestAnUpgradeThatDoesNotTakeBacksOffInsteadOfLooping(t *testing.T) {
	now := time.Now()
	policy := policyState{}
	upgraded := upgradeSuccess(controller.WorkerUpgradeOutcomeUpgraded{Build: "build-b"})
	policy.record(&upgraded, now)

	// The worker came back as something else, so nothing confirms the
	// upgrade and the cooldown stands.
	unchanged := upgradeObservation(buildOf("build-a"), true)
	policy.observe(&unchanged)
	interval := workerUpgradeRetryInterval
	if policy.due(&unchanged, now) {
		t.Fatal("due at once after an upgrade")
	}
	if !policy.due(&unchanged, now.Add(interval)) {
		t.Fatal("not due after the interval")
	}

	policy.record(&upgraded, now.Add(interval))
	policy.observe(&unchanged)
	if policy.due(&unchanged, now.Add(interval*2)) {
		t.Fatal("due before the doubled interval")
	}
	if !policy.due(&unchanged, now.Add(interval*3)) {
		t.Fatal("not due after the doubled interval")
	}
}

// Deferrals retain a bounded retry deadline even if observations stay quiet.
func TestADeferredUpgradeWaitsBeforeRepeatingPreparation(t *testing.T) {
	now := time.Now()
	policy := policyState{}
	deferred := upgradeSuccess(controller.WorkerUpgradeOutcomeDeferred{})
	policy.record(&deferred, now)

	observation := upgradeObservation(buildOf("build-a"), true)
	if policy.due(&observation, now) {
		t.Fatal("due at once after a deferral")
	}
	delay := workerUpgradeDeferredInterval
	if policy.due(&observation, now.Add(delay-time.Millisecond)) {
		t.Fatal("due before the deferral interval")
	}
	if !policy.due(&observation, now.Add(delay)) {
		t.Fatal("not due after the deferral interval")
	}
}

// A preempted attempt says nothing either way: it must not count as a
// failure and must not delay the next attempt.
func TestAPreemptedAttemptIsNeitherASuccessNorAFailure(t *testing.T) {
	now := time.Now()
	policy := policyState{}
	preempted := WorkerUpgradeResult{
		SessionID: "session-1",
		Outcome:   async.Result[controller.WorkerUpgradeOutcome]{Err: errors.New("operation cancelled")},
		Cancelled: true,
	}
	policy.record(&preempted, now)

	if policy.consecutiveFailures != 0 {
		t.Fatalf("consecutive failures = %d", policy.consecutiveFailures)
	}
	observation := upgradeObservation(buildOf("build-a"), true)
	if !policy.due(&observation, now) {
		t.Fatal("a preempted attempt delayed the next one")
	}
}

// Worker replacement holds the per-session slot until it settles.
func TestTheSharedGateKeepsTwoWorkerReplacementsApart(t *testing.T) {
	gate := core.NewRecoveryGate()
	replacement, refusal := gate.TryStart("session-1", core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatal("the slot starts free")
	}

	if _, refusal := gate.TryStart("session-1", core.BackgroundWorkWorkerReplacement); refusal == nil {
		t.Fatal("a second replacement started beside the first")
	}

	replacement.Release()
	again, refusal := gate.TryStart("session-1", core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatal("the slot stayed taken after the replacement settled")
	}
	again.Release()
}

// Observing must hand off and return: the daemon reports from its event
// loop, and no upgrade decision may hold that loop up.
func TestObservingHandsOffWithoutWaiting(t *testing.T) {
	observations, queued := core.NewObservationChannel[WorkerUpgradeObservation]()
	observer := WorkerUpgradeObserver{observations: observations}

	for range 64 {
		observer.Observe(upgradeObservation(buildOf("build-a"), true))
	}

	received := 0
	for {
		if _, ok := queued.TryRecv(); !ok {
			break
		}
		received++
	}
	if received != 1 {
		t.Fatalf("received = %d", received)
	}
}

// Hard-won: #2079: an attempt that panicked left no result, so the next
// observation a second later started it again without a retry delay.
func TestAPanickingAttemptBacksOffAndGivesUpItsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := core.NewRecoveryGate()
		observationsTx, observationsRx := core.NewObservationChannel[WorkerUpgradeObservation]()
		resultsTx, resultsRx := core.NewObservationChannel[WorkerUpgradeResult]()
		observer := WorkerUpgradeObserver{observations: observationsTx}
		attempts := 0
		supervised := make(chan struct{})
		go func() {
			defer close(supervised)
			superviseWorkerUpgrades(func(WorkerUpgradeObservation, *core.RecoveryAttempt) (controller.WorkerUpgradeOutcome, func(context.Context) bool, error) {
				attempts++
				panic("broken attempt")
			}, gate, observationsRx, resultsTx)
		}()
		observe := func() {
			observer.Observe(upgradeObservation(buildOf("build-a"), true))
			synctest.Wait()
		}

		started := time.Now()
		for time.Since(started) < workerUpgradeRetryInterval {
			observe()
			if attempts != 1 {
				t.Fatalf("attempts = %d after %v, want 1", attempts, time.Since(started))
			}
			if gate.IsBusy("session-1") {
				t.Fatal("the panicked attempt kept its session")
			}
			time.Sleep(time.Second)
		}
		result, ok := resultsRx.TryRecv()
		if !ok || result.Cancelled || result.Outcome.Err == nil || !strings.Contains(result.Outcome.Err.Error(), "broken attempt") {
			t.Fatalf("result = %+v (published %v), want the panic as a failure", result, ok)
		}
		observe()
		if attempts != 2 {
			t.Fatalf("attempts = %d after the retry interval, want 2", attempts)
		}
		gate.Close()
		<-supervised
	})
}

// A configuration file that cannot be read must not keep the failure from
// being recorded either.
//
// Hard-won: #1499: a harness failure was settled on the serving loop, without handoff admission or a revision check.
func TestHarnessFailureSettlementHoldsHandoffAdmissionAndRespectsTheRevision(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx := t.Context()
	if err := core.DefaultConfig().Save(); err != nil {
		t.Fatal(err)
	}
	session := upgradeTestSession(core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	if err := os.WriteFile(core.ConfigPath(), []byte("not a [configuration"), 0o600); err != nil {
		t.Fatal(err)
	}
	observe := func(updatedAt string) {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			observed := session
			observed.UpdatedAt = updatedAt
			owner.controllerField.State.Sessions.Insert(session.ID, observed)
			return struct{}{}
		})
	}
	noticed := func() bool {
		notices := state.notices.Lock()
		defer state.notices.Unlock()
		return slices.ContainsFunc(*notices, func(notice surfaceNotice) bool {
			return notice.notice.SessionID == session.ID && strings.Contains(notice.notice.Text, "broken harness")
		})
	}
	settling := func() bool {
		return slices.ContainsFunc(core.UpgradeBlockers(), func(blocker core.Blocker) bool { return blocker.Label == "harness failure record" })
	}
	failure := sessionruntime.HarnessStartupFailure{Cause: "prepare: broken harness", ObservedState: session.State, ObservedUpdatedAt: session.UpdatedAt}

	// The daemon's records can trail the store: the durable revision decides.
	observe("older revision")
	stale := failure
	stale.ObservedUpdatedAt = "older revision"
	if applied, err := state.failUnreadySession(ctx, session.ID, stale); err != nil || applied {
		t.Fatalf("a superseded revision settled: applied=%v err=%v", applied, err)
	}
	if noticed() {
		t.Fatal("a rejected settlement was announced")
	}
	observe(session.UpdatedAt)

	// Hold SQLite's real writer lock so settlement cannot finish. This
	// exercises durable write ownership rather than a fake persistence call.
	database, err := sql.Open("sqlite", store.DatabasePath()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	lock, err := database.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	type settlement struct {
		applied bool
		err     error
	}
	finished := make(chan settlement, 1)
	go func() {
		applied, err := state.failUnreadySession(ctx, session.ID, failure)
		finished <- settlement{applied, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !settling() {
		if time.Now().After(deadline) {
			t.Fatal("settlement never took its daemon admission")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-finished:
		t.Fatal("settlement finished while the writer lock was held")
	default:
	}
	if noticed() {
		t.Fatal("the failure was announced before it was durable")
	}
	if _, err := lock.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-finished:
		if result.err != nil || !result.applied {
			t.Fatalf("settlement = %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("settlement did not finish after the writer lock was released")
	}
	durable, err := store.ReadDurableSessionRecord(session.ID)
	if err != nil || durable == nil {
		t.Fatalf("durable record: %v %v", durable, err)
	}
	if durable.State != core.SessionStateError || durable.LastError == nil || !strings.Contains(*durable.LastError, "broken harness") {
		t.Fatalf("durable record = %v %v", durable.State, durable.LastError)
	}
	if !noticed() {
		t.Fatal("the applied failure was not announced")
	}
	if settling() {
		t.Fatal("settlement kept its daemon admission after it finished")
	}
}

// #2255: a failure observed under a Disconnected record settles it, unless a
// lifecycle or an unfinished create owns the record. A daemon restart can
// leave a create with nothing but its durable intent.
func TestHarnessFailureSettlesADisconnectedRecordOnlyWithoutAnotherOwner(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx := t.Context()
	state := testRuntimeState(t)
	setLifecycle := func(id string, active *activeLifecycle) {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			if active == nil {
				delete(owner.lifecycle, id)
			} else {
				owner.lifecycle[id] = active
			}
			return struct{}{}
		})
	}
	settle := func(session core.SessionRecord) (bool, core.SessionRecord) {
		t.Helper()
		applied, err := state.failUnreadySession(ctx, session.ID, sessionruntime.HarnessStartupFailure{
			Cause: "prepare: broken harness", ObservedState: session.State, ObservedUpdatedAt: session.UpdatedAt,
		})
		if err != nil {
			t.Fatal(err)
		}
		durable, err := store.ReadDurableSessionRecord(session.ID)
		if err != nil || durable == nil {
			t.Fatalf("durable record: %v %v", durable, err)
		}
		return applied, *durable
	}
	noticed := func(id string) bool {
		notices := state.notices.Lock()
		defer state.notices.Unlock()
		return slices.ContainsFunc(*notices, func(notice surfaceNotice) bool {
			return notice.notice.SessionID == id && strings.Contains(notice.notice.Text, "broken harness")
		})
	}
	add := func(session core.SessionRecord) {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			owner.controllerField.State.Sessions.Insert(session.ID, session)
			return struct{}{}
		})
	}

	creating := upgradeTestSession(core.SessionStateDisconnected)
	creating.ID = "session-creating"
	if err := store.SaveNewSession(&creating, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	add(creating)
	if applied, durable := settle(creating); applied || durable.State != core.SessionStateDisconnected || noticed(creating.ID) {
		t.Fatalf("an unfinished create was settled: applied=%v state=%v", applied, durable.State)
	}
	if pending, err := store.HasSessionCreateIntent(creating.ID); err != nil || !pending {
		t.Fatalf("the create lost its intent: pending=%v err=%v", pending, err)
	}

	resumed := upgradeTestSession(core.SessionStateDisconnected)
	if err := store.SaveSession(&resumed); err != nil {
		t.Fatal(err)
	}
	add(resumed)
	setLifecycle(resumed.ID, lifecycleControlOperation(lifecycleKindResume, NewLifecycleControl()))
	if applied, durable := settle(resumed); applied || durable.State != core.SessionStateDisconnected || noticed(resumed.ID) {
		t.Fatalf("a running resume was settled: applied=%v state=%v", applied, durable.State)
	}
	setLifecycle(resumed.ID, nil)
	applied, durable := settle(resumed)
	if !applied || durable.State != core.SessionStateError || durable.LastError == nil || !strings.Contains(*durable.LastError, "broken harness") {
		t.Fatalf("settlement = %v, record = %v %v", applied, durable.State, durable.LastError)
	}
	if !noticed(resumed.ID) {
		t.Fatal("the applied failure was not announced")
	}
}

// Settling a failure and a lifecycle never overlap: a lifecycle that holds the
// session refuses the failure, and one that arrives during the write waits for
// it, even when the actor that asked for the write has gone.
func TestHarnessFailureSettlementAndALifecycleExcludeEachOther(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx := t.Context()
	state := testRuntimeState(t)
	gate := state.sessionGate()
	session := upgradeTestSession(core.SessionStateDisconnected)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.controllerField.State.Sessions.Insert(session.ID, session)
		return struct{}{}
	})
	failure := sessionruntime.HarnessStartupFailure{Cause: "prepare: broken harness", ObservedState: session.State, ObservedUpdatedAt: session.UpdatedAt}
	durableState := func() (core.SessionState, error) {
		durable, err := store.ReadDurableSessionRecord(session.ID)
		if err != nil {
			return "", err
		}
		return durable.State, nil
	}
	resume := func() (*core.ForegroundAdmission, error) {
		return gate.EnterForeground(ctx, session.ID, "resume", core.LifecycleOriginPerson, new(atomic.Bool), &core.ProcessExecutor{})
	}

	held, err := resume()
	if err != nil {
		t.Fatal(err)
	}
	applied, err := state.failUnreadySession(ctx, session.ID, failure)
	if err != nil || applied {
		t.Fatalf("a failure settled a session a lifecycle held: applied=%v err=%v", applied, err)
	}
	if current, err := durableState(); err != nil || current != core.SessionStateDisconnected {
		t.Fatalf("record under a held session = %v %v", current, err)
	}
	held.Release()

	// Hold SQLite's writer lock so the settlement stops at its write.
	database, err := sql.Open("sqlite", store.DatabasePath()+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	lock, err := database.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	actor, retire := context.WithCancel(ctx)
	defer retire()
	settled := make(chan error, 1)
	go func() {
		_, err := state.failUnreadySession(actor, session.ID, failure)
		settled <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for gate.BackgroundRefusal(session.ID, core.BackgroundWorkRelayRecovery) == nil {
		if time.Now().After(deadline) {
			t.Fatal("the settlement never took the session")
		}
		time.Sleep(time.Millisecond)
	}
	type admission struct {
		state core.SessionState
		err   error
	}
	admitted := make(chan admission, 1)
	go func() {
		held, err := resume()
		if err != nil {
			admitted <- admission{err: err}
			return
		}
		defer held.Release()
		current, err := durableState()
		admitted <- admission{current, err}
	}()
	for len(gate.ForegroundReservationLabels(session.ID)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the lifecycle never asked for the session")
		}
		time.Sleep(time.Millisecond)
	}
	retire()
	if err := <-settled; !errors.Is(err, context.Canceled) {
		t.Fatalf("the retired actor's settlement returned %v", err)
	}
	select {
	case early := <-admitted:
		t.Fatalf("a lifecycle took the session during the failure's write: %+v", early)
	case <-time.After(200 * time.Millisecond):
	}
	if _, err := lock.ExecContext(ctx, "COMMIT"); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-admitted:
		if result.err != nil || result.state != core.SessionStateError {
			t.Fatalf("the waiting lifecycle found %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the lifecycle was not admitted after the write")
	}
}

// An unverified observation follows the ordinary due rules: quiet, Running,
// and a worker build that differs from the installed one. The unverified
// flag selects the no-sync reservation in the controller; it never relaxes
// idleness or build checks.
func TestAnUnverifiedObservationFollowsTheSameDueRules(t *testing.T) {
	now := time.Now()
	policy := policyState{}
	unverified := upgradeObservation(buildOf("old-build"), true)
	unverified.Unverified = true
	if !policy.due(&unverified, now) {
		t.Fatal("a quiet unverified observation with an old build must be due")
	}
	busy := upgradeObservation(buildOf("old-build"), false)
	busy.Unverified = true
	if policy.due(&busy, now) {
		t.Fatal("a busy unverified observation must never be due")
	}
	policy.record(&WorkerUpgradeResult{
		SessionID: "session-1",
		Outcome:   async.Result[controller.WorkerUpgradeOutcome]{Value: controller.WorkerUpgradeOutcomeAlreadyCurrent{Build: "old-build"}},
	}, now)
	if policy.due(&unverified, now) {
		t.Fatal("an unverified observation for the proved-current build must not be due")
	}
}

// A disconnected unverified-events view retains the session's upgrade
// policy (carrying the hello build from its snapshot) where an unreachable
// view deletes it, so the supervisor can replace the worker once idle.
func TestPublishSessionRetainsUnverifiedPolicy(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	ctx := t.Context()
	session := runtimeTestSession("session-1", core.DefaultWorkspaceID, core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeState(t)
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		owner.controllerField.State.Sessions.Insert(session.ID, session)
		owner.installRelaySessions(map[string]struct{}{session.ID: {}})
		return struct{}{}
	})

	view := readyStartupView()
	oldBuild := "old-build"
	view.Snapshot.WorkerBuild = &oldBuild
	view.Connected = false
	view.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnverifiedEvents, Message: "worker events failed verification: relay event 5236 digest is invalid"}
	if err := state.publishSession(ctx, session.ID, cloneStartupView(view)); err != nil {
		t.Fatal(err)
	}
	retained := withOwner(state, func(owner *runtimeStateOwner) struct {
		policy backgroundPolicyState
		kept   bool
	} {
		policy, kept := owner.backgroundPolicies[session.ID]
		return struct {
			policy backgroundPolicyState
			kept   bool
		}{policy, kept}
	})
	policy, kept := retained.policy, retained.kept
	if !kept || !policy.unverified {
		t.Fatalf("unverified view policy = %+v (kept %v), want a retained unverified policy", policy, kept)
	}
	if policy.workerBuild == nil || *policy.workerBuild != oldBuild {
		t.Fatalf("policy build = %+v, want the hello build %q", policy.workerBuild, oldBuild)
	}

	view.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "connection refused"}
	if err := state.publishSession(ctx, session.ID, cloneStartupView(view)); err != nil {
		t.Fatal(err)
	}
	if withOwner(state, func(owner *runtimeStateOwner) bool {
		_, kept := owner.backgroundPolicies[session.ID]
		return kept
	}) {
		t.Fatal("an unreachable view must still delete the upgrade policy")
	}
}

// The unverified relay reports a journal frontier it cannot supply. It can
// still reserve an idle worker and answer Status on a fresh connection.
func serveUnverifiedCacheRelay(revalidated string) error {
	state := runtimeTestOperational(core.LatchRelaySession)
	state.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Version: 1, Status: "idle"}}
	state.LatestOrdinal = 1
	state.LatestDigest = strings.Repeat("a", 64)
	reader := bufio.NewReader(os.Stdin)
	holding := false
	for {
		frame, err := core.ReadRelayFrame(reader)
		if err != nil || frame == nil {
			return err
		}
		var payload core.RelayResponsePayload
		switch request := frame.Request.(type) {
		case core.RelayRequestHello:
			payload = core.RelayResponsePayloadHello{
				Negotiated: core.RelayProtocolVersion, RelayVersion: "fixture",
				SessionID: state.SessionID, WorkerBuild: buildOf("old-build"),
			}
		case core.RelayRequestStatus, core.RelayRequestSetOperatorAway:
			if state.CheckpointReady != nil {
				// The actor observes readiness first. The controller must
				// then revalidate the same barrier before accepting the swap.
				if holding {
					if err := os.WriteFile(revalidated, []byte(*state.CheckpointBarrier), 0o600); err != nil {
						return err
					}
				}
				holding = true
			}
			payload = core.RelayResponsePayloadStatus{State: state}
		case core.RelayRequestHistoryRequests:
			payload = core.RelayResponsePayloadHistoryRequests{}
		case core.RelayRequestAttach:
			payload = core.RelayResponsePayloadAttached{State: state, ThroughOrdinal: state.LatestOrdinal, ThroughDigest: state.LatestDigest}
		case core.RelayRequestReserveIdle:
			if _, err := os.Stat(filepath.Join(os.Getenv(core.LatchRelayRoot), "upgrade-held-reviewer")); err == nil {
				payload = core.RelayResponsePayloadIdleReservation{}
				break
			}
			state.CheckpointBarrier = &request.CommandID
			state.CheckpointReady = &core.RelayCursor{Ordinal: state.LatestOrdinal, Digest: state.LatestDigest}
			payload = core.RelayResponsePayloadIdleReservation{Ordinal: &state.LatestOrdinal}
		case core.RelayRequestWaitForChange:
			payload = core.RelayResponsePayloadChangeObserved{LatestOrdinal: state.LatestOrdinal, StateDigest: "reserved"}
		default:
			return fmt.Errorf("unexpected unverified relay request %T", request)
		}
		if err := core.WriteRelayFrame(os.Stdout, core.RelayResponseEnvelope{
			RequestID: frame.RequestID, ProtocolVersion: core.RelayProtocolVersion,
			Body: core.RelayResponseBodyOk{Payload: payload},
		}); err != nil {
			return err
		}
	}
}

// Re-execute the test binary for both fixtures so they also work on Windows.
func init() {
	if proof := os.Getenv("MJ_TEST_CACHE_UNVERIFIED"); proof != "" && os.Getenv(core.LatchRelayRoot) != "" {
		if err := serveUnverifiedCacheRelay(proof); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	fail := os.Getenv("MJ_TEST_CACHE_UPGRADE")
	if fail == "" || strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe") != "podman" {
		return
	}
	command := strings.Join(os.Args[1:], " ")
	switch {
	case command == strings.Join(core.PodmanConnectionListArgs, " "):
		// Podman uses a machine on macOS and Windows; this one has none.
		fmt.Println("[]")
	case strings.Contains(command, "worker build-id"):
		fmt.Println(core.WorkerBuildID())
	case strings.Contains(command, "mj-mbx-sweep"):
		fmt.Fprintln(os.Stderr, "cache fixture unavailable")
		os.Exit(1)
	case strings.Contains(command, fail):
		fmt.Fprintln(os.Stderr, "fixture failed at "+fail)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestAutomaticWorkerUpgradeReportsPrivateCacheWarning(t *testing.T) {
	for _, name := range []string{"verified", "unverified"} {
		t.Run("worker-"+name, func(t *testing.T) {
			testAutomaticWorkerUpgradeCacheWarning(t, name == "unverified")
		})
	}
}

type automaticUpgradeFixture struct {
	ctl            controller.Controller
	handle         *sessionruntime.ManagedSessionHandle
	observation    *WorkerUpgradeObservation
	revalidated    string
	upgrade        func(string) (controller.WorkerUpgradeOutcome, func(context.Context) bool, error)
	requireFailure func(string)
}

func newAutomaticUpgradeFixture(t *testing.T, unverified bool) automaticUpgradeFixture {
	t.Helper()
	dir := t.TempDir()
	name := "podman"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := copyTestBinary(filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	revalidated := filepath.Join(dir, "revalidated")
	if unverified {
		t.Setenv("MJ_TEST_CACHE_UNVERIFIED", revalidated)
	}
	t.Setenv(core.LatchRelayMaxProtocol, fmt.Sprint(core.RelayProtocolVersion))
	ctl, channels, handle := controller.CloseCutControllerPlaced(t, t.Context(), core.SessionStateRunning, false, func(session *core.SessionRecord, _ *core.Config) {
		session.Target = core.TargetLocatorLocalPodman{ContainerID: strings.Repeat("a", 64), WorkspaceStorage: core.PodmanWorkspaceLocatorContainerLayer{}}
		session.TargetTemplateID = "podman"
		settings := core.TargetRuntimeSettingsFromTemplate(core.TargetTemplateLocalPodman{})
		session.TargetRuntime = &settings
		session.BuildCache = &core.SessionBuildCache{Host: "local", Directory: dir}
	})
	if unverified {
		err := handle.SyncNow(t.Context())
		if _, ok := sessionruntime.RelayEventVerificationFailure(err); !ok {
			t.Fatalf("expected journal verification failure, got %v", err)
		}
	} else {
		controller.WaitUntilTheActorServesAgain(t.Context(), handle)
	}
	if err := ctl.Config.Save(); err != nil {
		t.Fatal(err)
	}
	// No daemon update reader runs in this fixture.
	channels.Updates.Wake.Close()
	for {
		if _, ok := channels.Updates.TryRecv(); !ok {
			break
		}
	}
	state := moveTestRuntime(t, ctl, channels.Control)
	session, _ := ctl.State.Sessions.Get(core.LatchRelaySession)
	observation := WorkerUpgradeObservation{
		runtime: state, Session: session, Config: core.NewSharedSnapshot(ctl.Config),
		WorkerBuild: buildOf("old-build"), Quiet: true, Unverified: unverified,
	}
	upgrade := func(fail string) (controller.WorkerUpgradeOutcome, func(context.Context) bool, error) {
		t.Helper()
		t.Setenv("MJ_TEST_CACHE_UPGRADE", fail)
		attempt, refusal := channels.Control.SessionGate.TryStart(session.ID, core.BackgroundWorkWorkerPreparation)
		if refusal != nil {
			t.Fatal(refusal)
		}
		defer attempt.Release()
		return attemptWorkerUpgrade(channels.Control)(observation, attempt)
	}
	requireFailure := func(fail string) {
		t.Helper()
		outcome, _, err := upgrade(fail)
		if err == nil || !strings.Contains(err.Error(), "fixture failed at "+fail) {
			t.Fatalf("expected failure at %s, got %v, %v", fail, outcome, err)
		}
	}
	return automaticUpgradeFixture{ctl, handle, &observation, revalidated, upgrade, requireFailure}
}

func testAutomaticWorkerUpgradeCacheWarning(t *testing.T, unverified bool) {
	if !startupPromptTestStore(t) {
		return
	}
	f := newAutomaticUpgradeFixture(t, unverified)
	state, session := f.observation.runtime, f.observation.Session
	handle, revalidated := f.handle, f.revalidated
	upgrade, requireFailure := f.upgrade, f.requireFailure
	requireFailure("prepare-harness")
	if notices := noticeTexts(state); len(notices) != 0 {
		t.Fatalf("failed preparation published notices: %v", notices)
	}

	// A reviewer can refuse the reservation even after preparation succeeds.
	reviewer := filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay", "upgrade-held-reviewer")
	if err := os.WriteFile(reviewer, []byte("review capture still running"), 0o600); err != nil {
		t.Fatal(err)
	}
	outcome, park, err := upgrade("container ls")
	if _, deferred := outcome.(controller.WorkerUpgradeOutcomeDeferred); !deferred || park != nil || err != nil {
		t.Fatalf("expected reservation refusal, got %T, park=%t, error=%v", outcome, park != nil, err)
	}
	if notices := noticeTexts(state); len(notices) != 0 {
		t.Fatalf("refused reservation published notices: %v", notices)
	}
	if phase, err := store.WorkerRestartPhaseOf(session.ID); err != nil || phase != nil {
		t.Fatalf("expected no restart after refusal, got phase %v, error %v", phase, err)
	}
	if unverified {
		if _, err := os.Stat(revalidated); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected no barrier revalidation after refusal, got %v", err)
		}
	}
	if err := os.Remove(reviewer); err != nil {
		t.Fatal(err)
	}
	if !unverified {
		controller.WaitUntilTheActorServesAgain(t.Context(), handle)
	}

	// The stop path checks the container after installing the reserved replacement.
	requireFailure("container ls")
	if unverified {
		if _, err := os.Stat(revalidated); err != nil {
			t.Fatalf("bare relay reservation was not revalidated: %v", err)
		}
	}
	phase, err := store.WorkerRestartPhaseOf(session.ID)
	if err != nil {
		t.Fatal(err)
	}
	if phase == nil || *phase != store.WorkerRestartPhaseSwapping {
		t.Fatal("worker replacement did not reach the swapping phase")
	}
	requirePrivateCacheWarning(t, state, session.ID, "Rust build cache is unavailable")
}

func TestAnAutomaticUpgradeStopsOnlyBackgroundJevReleasedAndWaitsForOtherProcesses(t *testing.T) {
	if !startupPromptTestStore(t) {
		return
	}
	f := newAutomaticUpgradeFixture(t, false)
	observation := f.observation
	session := observation.Session
	// The daemon reads the published command inventory from the manager.
	// The stand-in relay independently scans processes at reservation.
	manager := newTestRemoteManager(t, session.ID)
	state := moveTestRuntime(t, f.ctl, manager.control)
	observation.runtime = state
	fixture := heldChild{t: t, manager: manager, state: state}
	processes := filepath.Join(os.Getenv("MJ_DATA_DIR"), "relay", "park-processes")
	liveMust(t, os.WriteFile(processes, []byte("1"), 0600))
	// Only the stop RPC can make the process disappear. An early
	// stop lets a busy upgrade through, a late stop defers the swap.
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		for {
			request, ok := manager.requests.Recv(ctx)
			if !ok {
				return
			}
			if stop, ok := request.(sessionruntime.RemoteSessionRequestStopBackgroundTask); ok {
				if stop.IfIdle == nil || !stop.IfIdle.RequireUnneeded || stop.IfIdle.ExpectedCompletedOrdinal != 10 {
					t.Errorf("upgrade condition %+v", stop.IfIdle)
				}
				manager.stoppedTasks = append(manager.stoppedTasks, stop.BackgroundTaskID)
				stop.Reply.Send(os.Remove(processes))
			}
		}
	}()
	defer func() {
		cancel()
		<-finished
		if !slices.Equal(manager.stoppedTasks, []string{"task"}) {
			t.Errorf("stopped %v", manager.stoppedTasks)
		}
	}()
	requireDeferred := func() {
		t.Helper()
		outcome, park, err := f.upgrade("container ls")
		if _, deferred := outcome.(controller.WorkerUpgradeOutcomeDeferred); !deferred || park != nil || err != nil {
			t.Fatalf("expected busy worker, got %T, park=%t, error=%v", outcome, park != nil, err)
		}
		controller.WaitUntilTheActorServesAgain(t.Context(), f.handle)
	}
	requireDeferred() // A detached process with no tracked commands.
	turn := core.MaterializedTurnOutcome{CompletedOrdinal: 10}
	needed, unneeded, known := true, false, true
	for _, row := range []struct {
		protocol uint32
		judgment *bool
		// A shell command a person runs holds the upgrade even when Jev
		// released the background commands, so they must not be stopped.
		shells []core.ActiveUserShell
	}{
		{136, nil, nil}, {136, &needed, nil}, {136, &unneeded, []core.ActiveUserShell{{CommandID: "shell", Command: "make", CreatedAtMs: 1}}},
		{135, &unneeded, nil}, {136, &unneeded, nil},
	} {
		view := readyStartupView()
		view.Snapshot.Materialized.LastTurnOutcome = &turn
		op := view.Snapshot.Operational.Mut()
		op.BackgroundCommands = []core.BackgroundCommand{{ID: "task", StartedAtMs: 1, Command: "sleep 1000", CanStop: true}}
		op.RelayProtocolVersion = &row.protocol
		op.BackgroundNeeded = row.judgment
		op.ActiveUserShells = row.shells
		// The idle Codex worker the swap reserves: its inventory and goal
		// state are known, so only the judgment and the shell decide.
		op.BackgroundWorkKnown = &known
		op.Goal = core.GoalState{Known: true, Execution: &core.GoalExecution{Status: "idle"}}
		fixture.publishAndWait(session.ID, view, func(current client.ManagedSessionView) bool {
			if current.Snapshot == nil {
				return false
			}
			got := current.Snapshot.Operational.Get()
			return equalOptions(got.RelayProtocolVersion, &row.protocol) && len(got.BackgroundCommands) == 1 && equalOptions(got.BackgroundNeeded, row.judgment) && len(got.ActiveUserShells) == len(row.shells)
		}, "background judgment")
		observation.stopAt = &turn.CompletedOrdinal
		if row.protocol < 136 {
			requireDeferred()
			continue
		}
		if row.judgment == &unneeded && len(row.shells) == 0 {
			break
		}
		idle := core.NewIdleContext(session.HarnessKind, core.WorkerReplacementAutomaticUpgrade)
		if op.IdleFor(&idle).IsIdle() {
			t.Fatal("background commands or a shell did not hold the upgrade")
		}
		requireDeferred() // A stale quiet observation cannot stop the command.
	}
	// This failure is reached only after the worker granted the reservation.
	f.requireFailure("container ls")
	if phase, err := store.WorkerRestartPhaseOf(session.ID); err != nil || phase == nil || *phase != store.WorkerRestartPhaseSwapping {
		t.Fatalf("expected worker swap, got phase %v, error %v", phase, err)
	}
}

func TestRefusedParkKeepsTheUpgradeNoticeOwner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := core.NewRecoveryGate()
		defer gate.Close()
		tx, rx := core.NewObservationChannel[WorkerUpgradeObservation]()
		results, _ := core.NewObservationChannel[WorkerUpgradeResult]()
		observer := WorkerUpgradeObserver{observations: tx}
		observation := upgradeObservation(buildOf("old"), true)
		observation.runtime = &RuntimeState{}
		var attempts []WorkerUpgradeObservation
		go superviseWorkerUpgrades(func(got WorkerUpgradeObservation, _ *core.RecoveryAttempt) (controller.WorkerUpgradeOutcome, func(context.Context) bool, error) {
			attempts = append(attempts, got)
			return controller.WorkerUpgradeOutcomeDeferred{}, func(context.Context) bool { return true }, nil
		}, gate, rx, results)
		observer.Observe(observation)
		synctest.Wait()
		time.Sleep(workerUpgradeDeferredInterval)
		observer.Observe(observation)
		synctest.Wait()
		if len(attempts) != 2 || attempts[0].skipPark || !attempts[1].skipPark || attempts[1].runtime != observation.runtime {
			t.Fatal("after a refused park, retry must keep the session notice owner and skip another park")
		}
	})
}
