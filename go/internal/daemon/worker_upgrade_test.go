// Port of the inline test module `tests` of mj-daemon/src/worker_upgrade.rs.

package daemon

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// workerUpgradeTestModule is `module_path!()` of the Rust test module.
const workerUpgradeTestModule = "mj_daemon::worker_upgrade::tests"

func upgradeTestSession(state core.SessionState) core.SessionRecord {
	return core.SessionRecord{
		Oracle:           true,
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

// needsFailUnreadySession skips the test while Controller.FailUnreadySession,
// which a failure settlement ends in, is a stub of the controller unit.
func needsFailUnreadySession(t *testing.T) {
	t.Helper()
	skipWhenUnported(t, func() {
		failing := controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}
		_, _ = failing.FailUnreadySession("session-1", "probe", "probe")
	})
}

// Hard-won: #1499: failure settlement escaped the coordinator's session admission.
func TestPreparationFailureSettlementPreservesAdmissionAndLifecycle(t *testing.T) {
	const child = "MJ_UPGRADE_SETTLEMENT_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(workerUpgradeTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "upgrade-settlement-test").
			IsolatedStore(t.TempDir()))
		return
	}
	needsFailUnreadySession(t)
	if err := core.DefaultConfig().Save(); err != nil {
		t.Fatal(err)
	}
	store.InstallIsolatedTestWriter()
	session := upgradeTestSession(core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	failure := sessiontypes.HarnessPreparationFailure{Step: "prepare", ErrorText: "broken harness"}
	gate := core.NewRecoveryGate()

	// A superseding lifecycle revision and a cancelled attempt must each
	// suppress both the write and the applied-failure notice.
	if _, applied, err := settlePreparationFailure(session.ID, &failure, "older revision", new(atomic.Bool)); err != nil || applied {
		t.Fatalf("a superseded revision settled: applied=%v err=%v", applied, err)
	}
	cancelled := new(atomic.Bool)
	cancelled.Store(true)
	if _, applied, err := settlePreparationFailure(session.ID, &failure, session.UpdatedAt, cancelled); err != nil || applied {
		t.Fatalf("a cancelled attempt settled: applied=%v err=%v", applied, err)
	}
	state, err := store.LoadState()
	if err != nil {
		t.Fatal(err)
	}
	if got := state.Sessions.GetShared(session.ID).State; got != core.SessionStateRunning {
		t.Fatalf("state = %v", got)
	}

	// Hold SQLite's real writer lock so settlement cannot finish. This
	// exercises durable write ownership rather than a fake persistence call.
	database, err := sql.Open("sqlite", store.DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	lock, err := database.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err := lock.ExecContext(context.Background(), "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}
	admission, refusal := gate.TryStart(session.ID, core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatal("the slot starts free")
	}
	type settled struct {
		notice  string
		applied bool
		err     error
	}
	type outcome struct {
		value     settled
		err       error
		admission *core.RecoveryAttempt
	}
	finished := make(chan outcome, 1)
	go func() {
		value, attempt, err := core.RecoveryRunBlocking(admission, context.Background(), func(attempt *core.RecoveryAttempt) settled {
			notice, applied, err := settlePreparationFailure(session.ID, &failure, session.UpdatedAt, attempt.Cancellation())
			return settled{notice: notice, applied: applied, err: err}
		})
		finished <- outcome{value: value, err: err, admission: attempt}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !slices.ContainsFunc(core.UpgradeBlockers(), func(blocker core.Blocker) bool { return blocker.Label == "worker harness failure settlement" }) {
		if time.Now().After(deadline) {
			t.Fatal("settlement never took its daemon admission")
		}
		time.Sleep(time.Millisecond)
	}
	if !gate.IsBusy(session.ID) {
		t.Fatal("the session is not busy while settling")
	}
	select {
	case <-finished:
		t.Fatal("settlement finished while the writer lock was held")
	default:
	}
	if _, refusal := gate.TryStart(session.ID, core.BackgroundWorkWorkerReplacement); refusal == nil {
		t.Fatal("a second replacement started while settling")
	}
	independent, refusal := gate.TryStart("other-session", core.BackgroundWorkWorkerReplacement)
	if refusal != nil {
		t.Fatal("an unrelated session was refused")
	}
	completed, independent, err := core.RecoveryRunBlocking(independent, context.Background(), func(*core.RecoveryAttempt) int { return 42 })
	if err != nil || completed != 42 {
		t.Fatalf("unrelated attempts remain concurrent: %v %v", completed, err)
	}
	independent.Release()
	if _, err := lock.ExecContext(context.Background(), "COMMIT"); err != nil {
		t.Fatal(err)
	}
	var result outcome
	select {
	case result = <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("settlement did not finish after the writer lock was released")
	}
	if result.err != nil || result.value.err != nil || !result.value.applied {
		t.Fatalf("settlement = %#v", result)
	}
	durable, err := store.ReadDurableSessionRecord(session.ID)
	if err != nil || durable == nil {
		t.Fatalf("durable record: %v %v", durable, err)
	}
	if durable.State != core.SessionStateError {
		t.Fatalf("state = %v", durable.State)
	}
	if durable.LastError == nil || !strings.Contains(*durable.LastError, "broken harness") {
		t.Fatalf("last error = %v", durable.LastError)
	}
	if !gate.IsBusy(session.ID) {
		t.Fatal("publication retains the attempt until supervised completion")
	}
	if slices.ContainsFunc(core.UpgradeBlockers(), func(blocker core.Blocker) bool { return blocker.Label == "worker harness failure settlement" }) {
		t.Fatal("settlement kept its daemon admission after it finished")
	}
	result.admission.Release()
	if gate.IsBusy(session.ID) {
		t.Fatal("the slot stayed taken after the admission was released")
	}
}

// Failing the session is a lifecycle write: settlement after a failed
// preparation waits for work admitted beside it, then holds the session
// alone, and never cancels that work.
func TestHarnessFailureSettlementWaitsForWorkBesidePreparation(t *testing.T) {
	const child = "MJ_UPGRADE_WIDENED_SETTLEMENT_CHILD"
	if _, isChild := os.LookupEnv(child); !isChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(workerUpgradeTestModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "upgrade-widened-settlement-test").
			IsolatedStore(t.TempDir()))
		return
	}
	needsFailUnreadySession(t)
	if err := core.DefaultConfig().Save(); err != nil {
		t.Fatal(err)
	}
	store.InstallIsolatedTestWriter()
	session := upgradeTestSession(core.SessionStateRunning)
	if err := store.SaveSession(&session); err != nil {
		t.Fatal(err)
	}
	gate := core.NewRecoveryGate()
	upgrade, refusal := gate.TryStart(session.ID, core.BackgroundWorkWorkerPreparation)
	if refusal != nil {
		t.Fatal("preparation was refused")
	}
	delivery, refusal := gate.TryStart(session.ID, core.BackgroundWorkDelegationDelivery)
	if refusal != nil {
		t.Fatal("delivery was refused beside preparation")
	}
	type settlement struct {
		notice    *string
		admission *core.RecoveryAttempt
	}
	finished := make(chan settlement, 1)
	go func() {
		notice, admission := settlePreparationFailureExclusively(context.Background(), upgrade, session.ID,
			sessiontypes.HarnessPreparationFailure{Step: "prepare", ErrorText: "broken harness"}, session.UpdatedAt)
		finished <- settlement{notice: notice, admission: admission}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if refusal := tryQuotaScheduling(gate, session.ID); refusal != nil && slices.Contains(refusal.Holders, "worker upgrade") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("settlement claims the session alone")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case <-finished:
		t.Fatal("settlement finished while work beside preparation was running")
	default:
	}
	if delivery.Cancellation().Load() {
		t.Fatal("settlement cancelled the work admitted beside preparation")
	}
	durable, err := store.ReadDurableSessionRecord(session.ID)
	if err != nil || durable == nil || durable.State != core.SessionStateRunning {
		t.Fatalf("durable record = %v %v", durable, err)
	}
	delivery.Release()
	// Nothing overtakes the pending settlement once the delivery ends.
	if refusal := tryQuotaScheduling(gate, session.ID); refusal == nil {
		t.Fatal("work overtook the pending settlement")
	}
	var result settlement
	select {
	case result = <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("settlement did not finish after the delivery ended")
	}
	if result.notice == nil || !strings.Contains(*result.notice, "broken harness") {
		t.Fatalf("notice = %v", result.notice)
	}
	if work := result.admission.Work(); work != core.BackgroundWorkWorkerReplacement {
		t.Fatalf("work = %v", work)
	}
	durable, err = store.ReadDurableSessionRecord(session.ID)
	if err != nil || durable == nil || durable.State != core.SessionStateError {
		t.Fatalf("durable record = %v %v", durable, err)
	}
	result.admission.Release()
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

// tryQuotaScheduling asks for the quota scheduling slot, releasing it when it
// is granted; it returns the refusal otherwise.
func tryQuotaScheduling(gate *core.RecoveryGate, sessionID string) *core.RecoveryRefusal {
	attempt, refusal := gate.TryStart(sessionID, core.BackgroundWorkQuotaScheduling)
	if refusal == nil {
		attempt.Release()
	}
	return refusal
}
