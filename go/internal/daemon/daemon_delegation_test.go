// The inline tests of mj-daemon/src/daemon/delegation.rs, as of Rust
// 1087a9799.

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/accounts"
	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/reviewhost"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// delegationTestsModule is `module_path!()` of the tests below.
const delegationTestsModule = "mj_daemon::daemon::delegation::tests"

// isolatedDelegationTest runs the calling test alone in a child with its own
// store, which `child` marks, and reports whether the caller is that child
// (the parent returns). It is `IsolatedTest::new(test_name(..)).env(CHILD,
// "1").env("MJ_INSTANCE", instance).isolated_store(root).run()`.
func isolatedDelegationTest(t *testing.T, child string, instance string) bool {
	t.Helper()
	if _, isChild := os.LookupEnv(child); isChild {
		return true
	}
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(delegationTestsModule, t.Name())).
		Env(child, "1").
		Env("MJ_INSTANCE", instance).
		IsolatedStore(t.TempDir()))
	return false
}

// isolatedHeldTest is `isolated` of the held-child tests.
func isolatedHeldTest(t *testing.T, instance string) bool {
	t.Helper()
	return isolatedDelegationTest(t, "MJ_TEST_DELEGATION_HOLD", instance)
}

// recordMailboxReceipt is `record_mailbox_receipt`.
func recordMailboxReceipt(t *testing.T, key, command string, ordinal uint64) {
	t.Helper()
	begun, err := store.BeginMailboxAttempt(key, command, "test-attempt")
	if err != nil {
		t.Fatal(err)
	}
	if !begun {
		t.Fatalf("the attempt to deliver %s was not begun", key)
	}
	if err := store.MarkMailboxEventAcceptedForAttempt(key, command, ordinal, "test-attempt"); err != nil {
		t.Fatal(err)
	}
}

func TestAClaimReplyCanCommitTheMailboxRoute(t *testing.T) {
	delivered := func(evidence core.PeerEvidence) bool { return evidence.MayHaveDelivered }
	refused := false
	if !delivered(core.PeerEvidenceFor(false, &core.PeerClaimEvidence{Mailbox: true, Evidence: nil})) {
		t.Error("a claimed request may have delivered")
	}
	if core.PeerEvidenceFor(true, &core.PeerClaimEvidence{Mailbox: false, Evidence: &refused}).Mailbox {
		t.Error("a claim that refused the mailbox takes the route away")
	}
	if core.PeerEvidenceFor(true, &core.PeerClaimEvidence{Mailbox: true, Evidence: &refused}).MayHaveDelivered {
		t.Error("a claim that says it did not deliver is not delivered")
	}
}

// Hard-won: #1487: native provider source reads blocked unrelated daemon events.
func TestSlowQuotaSourceReadDoesNotBlockRuntimeRevisionHandling(t *testing.T) {
	if !isolatedDelegationTest(t, "MJ_TEST_QUOTA_SOURCE_DISPATCH", "quota-source-dispatch-1487") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		manager, err := sessionruntime.SpawnSessionManager(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(manager.Shutdown.Close)
		recovery := manager.Control.SessionGate
		upgrades := WorkerUpgradeCoordinatorSpawn(manager.Control, recovery)
		sourceHome := t.TempDir()
		initialConfig := core.DefaultConfig()
		initialConfig.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, sourceHome)
		initial := controller.Controller{Config: initialConfig, State: core.NewStateState()}
		state := runtimeStateNewWithControllerLoader(
			manager.Control, initial, recovery, upgrades.Observer(),
			func() (controller.Controller, error) {
				return controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}, nil
			})
		feed, updates := sessionruntime.DelegationChannel()
		_ = feed
		firstDone := make(chan struct{})
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int64
		var firstDoneOnce, startedOnce sync.Once
		reader := func(controller.Controller) []accounts.QuotaRefreshRequest {
			call := calls.Add(1) - 1
			if call == 1 {
				startedOnce.Do(func() { close(started) })
				select {
				case <-release:
				case <-time.After(10 * time.Second):
					panic("test releases the blocked source reader")
				}
			}
			if call == 0 {
				firstDoneOnce.Do(func() { close(firstDone) })
			}
			// This regression exercises dispatcher ownership, never providers
			// or platform credential stores.
			return nil
		}
		stop, cancelStop := context.WithCancel(t.Context())
		defer cancelStop()
		services, task := spawnWithQuotaSourceReader(state, manager.Control, *updates, stop, reader)
		select {
		case <-firstDone:
		case <-time.After(5 * time.Second):
			t.Fatal("the production dispatcher should finish its initial source scan")
		}
		read, err := services.Backend.quotaReport("claude", "old-identity")
		if err != nil {
			t.Fatalf("quota report: %v", err)
		}
		if _, pending := read.(quotaReadPending); !pending {
			t.Fatalf("quota report = %T, want a pending read", read)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("source reconciliation should dispatch another source scan")
		}

		config, catalog := func() (core.Config, *profilecatalog.ProfileCatalog) {
			return withOwner2(state, func(owner *runtimeStateOwner) (core.Config, *profilecatalog.ProfileCatalog) {
				config := core.DeepClone(owner.controller().Config)
				config.Phone.Enabled = !config.Phone.Enabled
				owner.installConfig(core.DeepClone(config))
				catalog, installed := state.profileCatalog.Get()
				if !installed {
					t.Fatal("Policy installs the profile catalog")
				}
				return config, catalog
			})
		}()
		state.publishRevision()
		synced := false
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if live, err := catalog.Live(); err == nil && configsEqual(&live, &config) {
				synced = true
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		close(release)
		if !synced {
			t.Fatal("the delegation loop should sync config while source I/O is blocked")
		}
		if calls.Load() < 1 {
			t.Fatalf("the source reader ran %d times", calls.Load())
		}

		cancelStop()
		result, err := task.Join(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if result.Err != nil {
			t.Fatal(result.Err)
		}
	})
}

// A person's refresh runs a cycle, which ends the dashboard's notice and
// answers `mj quota --refresh`, even when the scan it started fails: with the
// profiles of the last scan that worked, or with none before the first one.
// The retry of a failed scan is out of this test's reach (#2704).
func TestARequestedQuotaRefreshRunsWhenItsSourceScanFails(t *testing.T) {
	if !isolatedDelegationTest(t, "MJ_TEST_QUOTA_SOURCE_FAILURE", "quota-source-failure-2661") {
		return
	}
	installIsolatedWriter(t)
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Shutdown.Close)
	recovery := manager.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(manager.Control, recovery)
	config := core.DefaultConfig()
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	state := runtimeStateNewWithControllerLoader(
		manager.Control, controller.Controller{Config: config, State: core.NewStateState()}, recovery, upgrades.Observer(),
		func() (controller.Controller, error) {
			return controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}, nil
		})

	var scans atomic.Int64
	// The profiles the next scans find; nil makes them panic.
	var sources atomic.Pointer[[]accounts.QuotaRefreshRequest]
	reader := func(controller.Controller) []accounts.QuotaRefreshRequest {
		scans.Add(1)
		found := sources.Load()
		if found == nil {
			panic("this test's quota source scan fails")
		}
		return *found
	}
	_, updates := sessionruntime.DelegationChannel()
	stop, cancelStop := context.WithCancel(t.Context())
	defer cancelStop()
	services, task := spawnWithQuotaSourceRetry(state, manager.Control, *updates, stop, reader, time.Hour)

	within := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not happen", what)
			}
		}
	}
	// What `mj quota --refresh` and the dashboard read.
	requireCycle := func(cycles uint64, reported ...string) {
		t.Helper()
		var snapshot wiretypes.QuotaSnapshot
		within(fmt.Sprintf("quota cycle %d", cycles), func() bool {
			board := state.quota.Lock()
			defer state.quota.Unlock()
			snapshot = *board.snapshot.Get()
			return snapshot.Cycles >= cycles
		})
		if got := slices.Sorted(maps.Keys(snapshot.Reports)); snapshot.Cycles != cycles || !slices.Equal(got, reported) {
			t.Fatalf("after %d cycles the reports are %v, want %d and %v", snapshot.Cycles, got, cycles, reported)
		}
	}
	refresh := func() {
		t.Helper()
		if _, err := state.requestQuotaRefresh(""); err != nil {
			t.Fatal(err)
		}
	}

	// No scan has worked yet: the one at startup fails too.
	refresh()
	requireCycle(1)

	sources.Store(&[]accounts.QuotaRefreshRequest{probelessRequest("a")})
	refresh()
	requireCycle(2, "a")

	sources.Store(nil)
	refresh()
	requireCycle(3, "a")

	// A quota read that asks for other sources waits for the retry of the
	// failed scan, and is not woken by it either. It would ask again at
	// once, and so on without end.
	scanned := scans.Load()
	read, err := services.Backend.quotaReport("claude", "edited")
	if err != nil {
		t.Fatal(err)
	}
	pending, waits := read.(quotaReadPending)
	if !waits {
		t.Fatalf("quota report = %T, want a pending read", read)
	}
	quiet, cancelQuiet := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer cancelQuiet()
	if err := pending.value.wait(quiet); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("the failed scan published quota reports: %v", err)
	}
	if got := scans.Load() - scanned; got != 0 {
		t.Fatalf("a read during the backoff ran %d scans", got)
	}

	// A changed configuration still scans again.
	sources.Store(&[]accounts.QuotaRefreshRequest{probelessRequest("a"), probelessRequest("b")})
	withOwner(state, func(owner *runtimeStateOwner) struct{} {
		changed := core.DeepClone(owner.controller().Config)
		changed.Phone.Enabled = !changed.Phone.Enabled
		owner.installConfig(changed)
		return struct{}{}
	})
	state.publishRevision()
	requireCycle(4, "a", "b")

	cancelStop()
	result, err := task.Join(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Err != nil {
		t.Fatal(result.Err)
	}
}

// A scan the daemon starts itself, at startup, for a quota read or after a
// configuration change, runs again after a backoff when it fails, without
// anyone asking (#2704). The retries stay spaced while it keeps failing, and
// none runs after the daemon stops.
func TestAFailedBackgroundQuotaSourceScanRunsAgain(t *testing.T) {
	if !isolatedDelegationTest(t, "MJ_TEST_QUOTA_SOURCE_RETRY", "quota-source-retry-2704") {
		return
	}
	installIsolatedWriter(t)
	manager, err := sessionruntime.SpawnSessionManager(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.Shutdown.Close)
	recovery := manager.Control.SessionGate
	upgrades := WorkerUpgradeCoordinatorSpawn(manager.Control, recovery)
	config := core.DefaultConfig()
	config.Profiles["claude"] = core.NewHarnessProfile(core.HarnessKindClaude, t.TempDir())
	state := runtimeStateNewWithControllerLoader(
		manager.Control, controller.Controller{Config: config, State: core.NewStateState()}, recovery, upgrades.Observer(),
		func() (controller.Controller, error) {
			return controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()}, nil
		})

	var scans, failed atomic.Int64
	// The profiles the next scans find; nil makes them panic.
	var sources atomic.Pointer[[]accounts.QuotaRefreshRequest]
	find := func(ids ...string) {
		requests := []accounts.QuotaRefreshRequest{}
		for _, id := range ids {
			requests = append(requests, probelessRequest(id))
		}
		sources.Store(&requests)
	}
	reader := func(controller.Controller) []accounts.QuotaRefreshRequest {
		found := sources.Load()
		scans.Add(1)
		if found == nil {
			failed.Add(1)
			panic("this test's quota source scan fails")
		}
		return *found
	}
	failedSince := func(count int64) func() bool {
		return func() bool { return failed.Load() > count }
	}
	_, updates := sessionruntime.DelegationChannel()
	stop, cancelStop := context.WithCancel(t.Context())
	defer cancelStop()
	const base = 20 * time.Millisecond
	began := time.Now()
	services, task := spawnWithQuotaSourceRetry(state, manager.Control, *updates, stop, reader, base)

	within := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); !done(); time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not happen (%d scans)", what, scans.Load())
			}
		}
	}
	reported := func(ids ...string) func() bool {
		return func() bool {
			board := state.quota.Lock()
			defer state.quota.Unlock()
			got := slices.Sorted(maps.Keys(board.snapshot.Get().Reports))
			return slices.Equal(got, ids)
		}
	}
	changeConfiguration := func() {
		withOwner(state, func(owner *runtimeStateOwner) struct{} {
			changed := core.DeepClone(owner.controller().Config)
			changed.Phone.Enabled = !changed.Phone.Enabled
			owner.installConfig(changed)
			return struct{}{}
		})
		state.publishRevision()
	}

	// At startup. While the scan fails its retries stay spaced: retry k
	// waits for base·(2^k − 1) in all, so a span of d holds at most
	// 1 + log2(d/base + 1) scans.
	within("the retry of the startup scan", failedSince(1))
	time.Sleep(time.Second)
	if got, most := failed.Load(), 1+math.Log2(float64(time.Since(began))/float64(base)+1); float64(got) > most {
		t.Fatalf("%v of failing scans ran %d of them, more than %.1f", time.Since(began), got, most)
	}
	find("a")
	within("the retried startup scan", reported("a"))

	// For a quota read, which the retry wakes.
	sources.Store(nil)
	count := failed.Load()
	read, err := services.Backend.quotaReport("claude", "edited")
	if err != nil {
		t.Fatal(err)
	}
	pending, waits := read.(quotaReadPending)
	if !waits {
		t.Fatalf("quota report = %T, want a pending read", read)
	}
	within("the read's failed scan", failedSince(count))
	find("a", "b")
	woken, cancelWoken := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancelWoken()
	if err := pending.value.wait(woken); err != nil {
		t.Fatalf("the retried scan did not wake the quota read: %v", err)
	}
	within("the retried scan for the read", reported("a", "b"))

	// After a configuration change.
	sources.Store(nil)
	count = failed.Load()
	changeConfiguration()
	within("the changed configuration's failed scan", failedSince(count))
	find("c")
	within("the retried scan of the changed configuration", reported("c"))

	// No retry outlives the daemon.
	sources.Store(nil)
	count = failed.Load()
	changeConfiguration()
	within("the last failed scan", failedSince(count))
	cancelStop()
	result, err := task.Join(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	stopped := scans.Load()
	time.Sleep(500 * time.Millisecond)
	if got := scans.Load(); got != stopped {
		t.Fatalf("%d scans ran after the daemon stopped", got-stopped)
	}
}

// busyThenParkedExports is `BusyThenParked`.
type busyThenParkedExports struct {
	delegationTestExports
	parks atomic.Int64
}

func newBusyThenParkedExports(parked int64) *busyThenParkedExports {
	exports := &busyThenParkedExports{}
	exports.record = exports.SessionRecord
	exports.parks.Store(parked)
	return exports
}

// delegationTestExports is what the trait gives an `ExportRuntime` that
// overrides little: no close in flight, no park running, no check-in, no
// startup in progress, and a park snapshot that is the session's own record.
// record is the fake's own `session_record`.
type delegationTestExports struct {
	ExportRuntime
	record func(string) (core.SessionRecord, bool)
}

func (delegationTestExports) HoldSessionInput(string) func() { return func() {} }
func (delegationTestExports) InProgressCloseKind(string) (core.CloseKind, bool) {
	return "", false
}
func (delegationTestExports) CloseIsRequested(string) bool    { return false }
func (delegationTestExports) RecordSupervisorCheckin(string)  {}
func (delegationTestExports) RecordPlacement(string, string)  {}
func (delegationTestExports) PushNotice(string, l10n.Message) {}
func (delegationTestExports) SubagentConfig() core.SubagentConfig {
	return core.SubagentConfig{}
}
func (delegationTestExports) ChildReview(context.Context, string) childReview {
	return childReviewClosed
}
func (delegationTestExports) StartupStatus(context.Context, string) (sessionruntime.StartStatus, error) {
	return nil, nil
}
func (delegationTestExports) StartupContext(context.Context, string) (*string, sessionruntime.StartStatus, error) {
	return nil, nil, nil
}
func (delegationTestExports) DismissStartupStatus(context.Context, string, *string) error {
	return nil
}
func (delegationTestExports) CancelStartup(context.Context, string) error { return nil }
func (delegationTestExports) RuntimeProjection() (wiretypes.RuntimeProjection, bool, error) {
	return wiretypes.RuntimeProjection{}, false, nil
}
func (delegationTestExports) RefreshWorkspaces() {}

func (e delegationTestExports) ChildParkSnapshot(sessionID string) (core.SessionRecord, core.ChildLife, bool, bool) {
	record, found := e.record(sessionID)
	if !found {
		return core.SessionRecord{}, 0, false, false
	}
	record, life := childParkView(record, false, false)
	return record, life, false, true
}

func (b *busyThenParkedExports) SessionRecord(sessionID string) (core.SessionRecord, bool) {
	if sessionID != "parent" && sessionID != "child" {
		return core.SessionRecord{}, false
	}
	return runtimeTestSession(sessionID, "workspace", core.SessionStateRunning), true
}

func (b *busyThenParkedExports) ParkSubagent(context.Context, string, uint64) (controller.ParkOutcome, error) {
	if b.parks.Add(1)-1 == 0 {
		return controller.ParkOutcomeBusy, nil
	}
	return controller.ParkOutcomeParked, nil
}

// noSessionStates is `Arc::new(|_| None)`.
func noSessionStates(string) (core.SessionState, bool) { return "", false }

// readyStartupView is `ready_startup_view`: a view of `session-1` whose
// harness is ready for its first prompt.
func readyStartupView() client.ManagedSessionView {
	materialized := core.MaterializedSessionEmpty("session-1")
	operational := runtimeTestOperational("session-1")
	operational.AssessmentContext = nil
	nativeSession := "native-1"
	operational.NativeSessionID = &nativeSession
	ready := true
	operational.ACPReady = &ready
	protocol := core.RelayProtocolVersion
	operational.RelayProtocolVersion = &protocol
	return client.ManagedSessionView{
		Snapshot: &core.ManagedSessionSnapshot{
			Window:       core.ProjectionWindowOf(&materialized),
			Materialized: materialized,
			Operational:  core.NewSharedSnapshot(operational),
		},
		Connected:            true,
		ConnectionGeneration: 1,
	}
}

// reviewHostReady waits for the review host's startup sweep. Until it ends the
// host cannot say whether a child's review is open, so every child is held.
func reviewHostReady(t *testing.T, state *RuntimeState) {
	t.Helper()
	for {
		_, err := state.ReviewHost().HasOpenReview(t.Context(), "no-such-session")
		var unknown reviewhost.OpenReviewUnknown
		if !errors.As(err, &unknown) || unknown.Kind != reviewhost.OpenReviewUnknownKindNotReady {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// publishIdleChild is the session actor's view of the child: connected and
// idle after `turn`, which is what a delegation observation is made from.
func publishIdleChild(t *testing.T, manager *testRemoteManager, turn *core.MaterializedTurnOutcome) {
	t.Helper()
	view := readyStartupView()
	last := *turn
	view.Snapshot.Materialized.LastTurnOutcome = &last
	if err := manager.publisher.Publish(t.Context(), "child", view); err != nil {
		t.Fatal(err)
	}
}

// storeFinishedTurn is a child's stored last turn: what the readers' snapshot
// knows of it.
func storeFinishedTurn(t *testing.T, child string, commandID string, completedOrdinal uint64) core.MaterializedTurnOutcome {
	t.Helper()
	accepted := uint64(1)
	turn := core.MaterializedTurnOutcome{
		CommandID:        commandID,
		AcceptedOrdinal:  &accepted,
		CompletedOrdinal: completedOrdinal,
		CompletedAtMs:    1,
		Outcome:          core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
	}
	conversation := core.MaterializedSessionEmpty(child)
	conversation.AppliedEventOrdinal = completedOrdinal
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", completedOrdinal)
	last := turn
	conversation.LastTurnOutcome = &last
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	return turn
}

// saveParentAndChild stores a running parent and its running child under a
// new workspace; edit changes the child's relation before it is stored.
func saveParentAndChild(t *testing.T, workspaceName string, edit func(*core.SubagentRecord)) {
	t.Helper()
	workspace, err := store.CreateWorkspace(workspaceName)
	if err != nil {
		t.Fatal(err)
	}
	parent := runtimeTestSession("parent", workspace.ID, core.SessionStateRunning)
	child := runtimeTestSession("child", workspace.ID, core.SessionStateRunning)
	if err := store.SaveSession(&parent); err != nil {
		t.Fatal(err)
	}
	relation := runtimeTestSubagent("child", "parent")
	edit(&relation)
	// An orchestrator has its own environment, which it needs to ask an oracle.
	if err := store.RegisterSubagentWithStartup(&child, &relation, nil, nil, nil, relation.Orchestrator); err != nil {
		t.Fatal(err)
	}
}

func delegationNoopObservation(outcome *core.MaterializedTurnOutcome) sessionruntime.DelegationObservation {
	return sessionruntime.DelegationObservation{Outcome: outcome}
}

func storedChild(t *testing.T) *core.SubagentRecord {
	t.Helper()
	relation, err := store.LoadSubagent("child")
	if err != nil || relation == nil {
		t.Fatalf("load child: %v, %v", relation, err)
	}
	return relation
}

func completionKind(done childCompletion) string {
	switch done := done.(type) {
	case childCompletionRetryPark:
		return "RetryPark"
	case childCompletionHeld:
		return "Held"
	case childCompletionFollowUpSent:
		return "FollowUpSent"
	case childCompletionParkAfterParentTurn:
		return "ParkAfterParentTurn"
	case childCompletionAwaitingReview:
		return "AwaitingReview"
	case childCompletionAwaitingChildren:
		return "AwaitingChildren"
	case childCompletionAwaitingHandback:
		return "AwaitingHandback"
	case childCompletionDraining:
		return "Draining"
	case childCompletionSettled:
		return "Settled"
	default:
		return fmt.Sprintf("%T", done)
	}
}

func requireCompletion[T childCompletion](t *testing.T, done childCompletion, err error) T {
	t.Helper()
	if err != nil {
		t.Fatalf("completion failed: %v", err)
	}
	typed, ok := done.(T)
	if !ok {
		var want T
		t.Fatalf("completion = %s, want %T", completionKind(done), want)
	}
	return typed
}

// Hard-won: 5bb43721a: child completion wrote a redundant notice to the parent.
func TestAFinishedChildRetriesBusyParkingWithoutAParentNotice(t *testing.T) {
	if !isolatedDelegationTest(t, "MJ_TEST_DELEGATION_PARK_RETRY", "delegation-1171-park") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		saveParentAndChild(t, "park retry", func(*core.SubagentRecord) {})
		manager := newTestRemoteManager(t, "child")
		state := testRuntimeStateWithManager(t, manager)
		parks := newBusyThenParkedExports(0)
		// The parent has no actor. Durable report enqueue must not need one
		// or prevent either park attempt.
		backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, parks)
		state.installReportBackend(&backend)
		reviewHostReady(t, state)
		// The readers' snapshot holds the turn the observation reports.
		turn := storeFinishedTurn(t, "child", "turn", 10)
		publishIdleChild(t, manager, &turn)
		observation := delegationNoopObservation(&turn)
		done, err := completeChild(t.Context(), state, &backend, "child", observation)
		requireCompletion[childCompletionRetryPark](t, done, err)
		done, err = completeChild(t.Context(), state, &backend, "child", observation)
		requireCompletion[childCompletionSettled](t, done, err)
		if got := parks.parks.Load(); got != 2 {
			t.Errorf("park attempts = %d, want 2", got)
		}
		relation := storedChild(t)
		if relation.NoticedTurn == nil || *relation.NoticedTurn != 10 {
			t.Errorf("noticed turn = %v, want 10", relation.NoticedTurn)
		}
	})
}

// Hard-won: #1580: a reviewer's turn ended while its worker still held the unexecuted handback, and the missing row failed the whole review group.
func TestAReviewerWhoseHandbackIsStillQueuedIsNotScoredAsMissingOne(t *testing.T) {
	if !isolatedDelegationTest(t, "MJ_TEST_DELEGATION_QUEUED_HANDBACK", "delegation-queued-handback") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		saveParentAndChild(t, "queued handback", func(relation *core.SubagentRecord) {
			relation.Kind = core.SubagentKindReviewer
			relation.HandbackTool = true
		})
		manager := newTestRemoteManager(t, "child")
		state := testRuntimeStateWithManager(t, manager)
		backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, newBusyThenParkedExports(0))
		state.installReportBackend(&backend)
		outcome := storeFinishedTurn(t, "child", "turn", 10)
		stored := storedChild(t)
		// The turn ended, the worker answered its caller after its reply
		// budget, and the daemon has not executed the handback it holds. The
		// review host is never asked: nothing says the reviewer failed.
		work, err := core.UpgradeActivityUnlessDraining("test completion")
		if err != nil {
			t.Fatal(err)
		}
		done, err := settleChild(t.Context(), state, &backend, work, *stored, childSeen{handbackQueued: true}, outcome, false)
		requireCompletion[childCompletionAwaitingHandback](t, done, err)
	})
}

// A child that asked for review and ended its turn is waiting for the
// verdict. The completion loop must not treat that as a missing handback:
// no reminder, no notice, no park, until the review is gone.
func TestAChildWithAnOpenReviewIsNotRemindedNoticedOrParked(t *testing.T) {
	if !isolatedDelegationTest(t, "MJ_TEST_DELEGATION_OPEN_REVIEW", "delegation-open-review") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		saveParentAndChild(t, "open review", func(relation *core.SubagentRecord) { relation.HandbackTool = true })
		manager := newTestRemoteManager(t, "child")
		state := testRuntimeStateWithManager(t, manager)
		parks := newBusyThenParkedExports(1)
		backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, parks)
		state.installReportBackend(&backend)
		outcome := storeFinishedTurn(t, "child", "turn", 10)
		publishIdleChild(t, manager, &outcome)
		stored := storedChild(t)
		settle := func(reviewOpen, handbackQueued bool) (childCompletion, error) {
			work, err := core.UpgradeActivityUnlessDraining("test completion")
			if err != nil {
				t.Fatal(err)
			}
			return settleChild(t.Context(), state, &backend, work, *stored, childSeen{handbackQueued: handbackQueued}, outcome, reviewOpen)
		}
		done, err := settle(true, false)
		requireCompletion[childCompletionAwaitingReview](t, done, err)
		// A handback still in the queue, retried while the review host
		// restores reviews, decides the report; the ended turn does not.
		done, err = settle(false, true)
		requireCompletion[childCompletionAwaitingHandback](t, done, err)
		if got := parks.parks.Load(); got != 1 {
			t.Errorf("park attempts = %d, want 1: no park attempt", got)
		}
		if relation := storedChild(t); relation.NoticedTurn != nil {
			t.Errorf("noticed turn = %d, want none", *relation.NoticedTurn)
		}
		report, err := store.LoadSubagentReport("child")
		if err != nil {
			t.Fatal(err)
		}
		if report.Reminder != nil || report.ReminderFailedFor != nil {
			t.Errorf("a reminder was sent: %+v", report)
		}
		// With the review gone, the same turn is judged as before: the child
		// handed back, so it is reported and parked.
		recorded, err := store.RecordSubagentHandback("child", &core.SubagentHandback{CommandID: "turn", Message: "done", RecordedAtMs: 1})
		if err != nil || !recorded {
			t.Fatalf("record the handback: %v, %v", recorded, err)
		}
		done, err = settle(false, false)
		requireCompletion[childCompletionSettled](t, done, err)
		if got := parks.parks.Load(); got != 2 {
			t.Errorf("park attempts = %d, want 2", got)
		}
		if relation := storedChild(t); relation.NoticedTurn == nil || *relation.NoticedTurn != 10 {
			t.Errorf("noticed turn = %v, want 10", relation.NoticedTurn)
		}
	})
}

// A completion is decided from the readers' snapshot, which refreshes after
// the write that makes a turn durable returns, while the observation comes
// from the session actor and can run ahead of it. Behind the observation the
// snapshot says nothing yet: no report, no park, and the completion asks
// again; once it has caught up the report is enqueued and only then is the
// child parked, once.
func TestAChildIsNotParkedUntilTheParentHasItsReport(t *testing.T) {
	if !isolatedDelegationTest(t, "MJ_TEST_DELEGATION_PARK_AFTER_REPORT", "delegation-park-after-report") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		saveParentAndChild(t, "park after report", func(*core.SubagentRecord) {})
		manager := newTestRemoteManager(t, "child")
		state := testRuntimeStateWithManager(t, manager)
		// Every park attempt succeeds, so a park can only be refused by the rule.
		parks := newBusyThenParkedExports(1)
		backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, parks)
		state.installReportBackend(&backend)
		reviewHostReady(t, state)

		// The snapshot holds the child's earlier turn; the observation is the
		// turn after it.
		newer := storeFinishedTurn(t, "child", "earlier-turn", 5)
		newer.CommandID = "turn"
		newer.CompletedOrdinal = 10
		publishIdleChild(t, manager, &newer)
		observation := delegationNoopObservation(&newer)
		complete := func() (childCompletion, error) {
			return completeChild(t.Context(), state, &backend, "child", observation)
		}
		told := func() int {
			events, err := store.PendingMailboxEvents(10)
			if err != nil {
				t.Fatal(err)
			}
			return len(events)
		}
		done, err := complete()
		requireCompletion[childCompletionRetryPark](t, done, err)
		if got := parks.parks.Load(); got != 1 {
			t.Errorf("park attempts = %d, want 1: no park while behind", got)
		}
		if got := told(); got != 0 {
			t.Errorf("told = %d, want 0: nothing is reported from a snapshot behind", got)
		}

		// The snapshot catches up: the report is enqueued, and then the child is
		// parked.
		storeFinishedTurn(t, "child", "turn", 10)
		done, err = complete()
		requireCompletion[childCompletionSettled](t, done, err)
		if got := parks.parks.Load(); got != 2 {
			t.Errorf("park attempts = %d, want 2: parked once, after", got)
		}
		if got := told(); got != 1 {
			t.Errorf("told = %d, want 1: the parent has its report", got)
		}
		marker := storedChild(t).ReportedFinish
		if marker == nil {
			t.Fatal("the report's marker is written with it")
		}
		if !marker.Covers(10) {
			t.Errorf("marker %+v does not cover 10", marker)
		}
	})
}

// parkedParentsExports is `ParkedParents`.
type parkedParentsExports struct{ delegationTestExports }

func newParkedParentsExports() *parkedParentsExports {
	exports := &parkedParentsExports{}
	exports.record = exports.SessionRecord
	return exports
}

func (*parkedParentsExports) SessionRecord(sessionID string) (core.SessionRecord, bool) {
	if len(sessionID) < len("parent") || sessionID[:len("parent")] != "parent" {
		return core.SessionRecord{}, false
	}
	return runtimeTestSession(sessionID, "workspace", core.SessionStateRunning), true
}

func (*parkedParentsExports) ParkSubagent(context.Context, string, uint64) (controller.ParkOutcome, error) {
	return controller.ParkOutcomeParked, nil
}

// After a failed review-host startup recovery its open-review answer is an
// error. Delegation decides what that means: the child settles as having
// no open review, whatever its parent's review choice.
func TestChildrenSettleWhenTheReviewHostFailedItsStartupRecovery(t *testing.T) {
	if !isolatedDelegationTest(t, "MJ_TEST_DELEGATION_REVIEW_HOST_FAILED", "delegation-review-host-failed") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		workspace, err := store.CreateWorkspace("host failed")
		if err != nil {
			t.Fatal(err)
		}
		held := controller.Controller{Config: core.Config{}, State: core.NewStateState()}
		for _, entry := range []struct {
			parent string
			child  string
			review core.SessionReview
		}{
			{"parent-off", "child-off", core.SessionReviewOff{}},
			{"parent-push", "child-push", core.SessionReviewPush{Reviewers: &[]core.SubagentChoice{{Model: "review-model"}}}},
		} {
			parent := runtimeTestSession(entry.parent, workspace.ID, core.SessionStateRunning)
			review := entry.review
			parent.Review = &review
			child := runtimeTestSession(entry.child, workspace.ID, core.SessionStateRunning)
			if err := store.SaveSession(&parent); err != nil {
				t.Fatal(err)
			}
			relation := runtimeTestSubagent(entry.child, entry.parent)
			if err := store.SaveSubagentSession(&child, &relation); err != nil {
				t.Fatal(err)
			}
			held.State.Sessions.Insert(entry.parent, parent)
			held.State.Sessions.Insert(entry.child, child)
			held.State.Subagents.Insert(entry.child, core.SubagentMetadataFrom(&relation))
		}
		state := testRuntimeStateWith(t, held)
		state.ReviewHost().FailStartupRecovery("the sweep could not read the store")
		if _, err := state.ReviewHost().HasOpenReview(t.Context(), "child-push"); err == nil {
			t.Fatal("the host answers with an error once its recovery failed")
		}
		backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, newParkedParentsExports())
		state.installReportBackend(&backend)
		for _, child := range []string{"child-off", "child-push"} {
			accepted := uint64(1)
			observation := delegationNoopObservation(&core.MaterializedTurnOutcome{
				CommandID:        "turn",
				AcceptedOrdinal:  &accepted,
				CompletedOrdinal: 10,
				CompletedAtMs:    1,
				Outcome:          core.TurnOutcomeKindCompleted{StopReason: "end_turn"},
			})
			done, err := completeChild(t.Context(), state, &backend, child, observation)
			if err != nil {
				t.Fatalf("%s: %v", child, err)
			}
			if _, settled := done.(childCompletionSettled); !settled {
				t.Errorf("%s settles, got %s", child, completionKind(done))
			}
		}
	})
}

// toggleParentExports is `ToggleParent`.
type toggleParentExports struct {
	delegationTestExports
	running atomic.Bool
	parks   atomic.Int64
}

func (e *toggleParentExports) SessionRecord(sessionID string) (core.SessionRecord, bool) {
	if sessionID != "parent" && sessionID != "child" {
		return core.SessionRecord{}, false
	}
	state := core.SessionStateRunning
	if sessionID == "parent" && !e.running.Load() {
		state = core.SessionStateStopped
	}
	return runtimeTestSession(sessionID, "workspace", state), true
}

func (e *toggleParentExports) ParkSubagent(context.Context, string, uint64) (controller.ParkOutcome, error) {
	e.parks.Add(1)
	return controller.ParkOutcomeParked, nil
}

// heldChild is `HeldChild`: everything a held-child test needs, a running
// parent, a child that has the handback tool, and a park that counts its
// attempts.
type heldChild struct {
	stopCondition *core.StopBackgroundTaskIfIdle
	t             *testing.T
	manager       *testRemoteManager
	state         *RuntimeState
	backend       *ApiBackend
	parks         *toggleParentExports
}

func newHeldChild(t *testing.T, name string) *heldChild {
	return newHeldChildWith(t, name, true, false)
}

func newHeldOrchestrator(t *testing.T, name string) *heldChild {
	return newHeldChildWith(t, name, true, true)
}

// newHeldChildWith builds the fixture. reportBackend says whether to install
// the test's own report backend; a test that runs the delegation loop leaves
// it to the loop.
func newHeldChildWith(t *testing.T, name string, reportBackend bool, orchestrator bool) *heldChild {
	t.Helper()
	saveParentAndChild(t, name, func(relation *core.SubagentRecord) {
		relation.HandbackTool = true
		relation.Orchestrator = orchestrator
	})
	manager := newTestRemoteManager(t, "child", "parent")
	// The live daemon keeps its worker upgrade coordinator for its lifetime.
	state := testRuntimeStateWithManager(t, manager)
	if state.sessionGate().IsClosed() {
		t.Fatal("the session gate is closed")
	}
	parks := &toggleParentExports{}
	parks.record = parks.SessionRecord
	parks.running.Store(true)
	backend := NewApiBackend(state.sessionManager.Client(), noSessionStates, parks)
	if reportBackend {
		state.installReportBackend(&backend)
	}
	return &heldChild{t: t, manager: manager, state: state, backend: &backend, parks: parks}
}

// childEnded is the child idle after `turn`, as its worker published it.
func (h *heldChild) childEnded(turn *core.MaterializedTurnOutcome) {
	h.childEndedWith(turn, nil, false)
}

// childEndedWith is the child idle after `turn` with the harness tracking
// `tasks`, and a prompt queued behind it when `queued`.
func (h *heldChild) childEndedWith(turn *core.MaterializedTurnOutcome, tasks []core.BackgroundCommand, queued bool) {
	h.childEndedWithTurn(turn, tasks, queued, false)
}

// childEndedWithTurn is childEndedWith with the worker's word on whether a
// harness turn of the child's own may be about to open.
func (h *heldChild) childEndedWithTurn(turn *core.MaterializedTurnOutcome, tasks []core.BackgroundCommand, queued bool, turnImminent bool) {
	h.t.Helper()
	view := readyStartupView()
	last := *turn
	view.Snapshot.Materialized.LastTurnOutcome = &last
	if queued {
		accepted := turn.CompletedOrdinal + 1
		view.Snapshot.Materialized.QueuedPrompts = append(view.Snapshot.Materialized.QueuedPrompts, core.MaterializedQueuedPrompt{
			CommandID:       "next",
			Content:         []any{},
			QueuedAtMs:      1,
			AcceptedOrdinal: &accepted,
		})
	}
	// The journal position marks which publication the actor serves.
	operational := *view.Snapshot.Operational.Get()
	protocol := core.RelayProtocolVersion
	operational.RelayProtocolVersion = &protocol
	operational.BackgroundCommands = tasks
	operational.TurnImminent = turnImminent
	operational.LatestOrdinal = turn.CompletedOrdinal
	view.Snapshot.Operational = core.NewSharedSnapshot(operational)
	h.publishAndWait("child", view, func(served client.ManagedSessionView) bool {
		if served.Snapshot == nil {
			return false
		}
		current := served.Snapshot.Operational.Get()
		return current.LatestOrdinal == turn.CompletedOrdinal &&
			slices.Equal(current.BackgroundCommands, tasks) &&
			(len(served.Snapshot.Materialized.QueuedPrompts) > 0) == queued
	}, "the child's view is served")
}

// publishAndWait publishes a view and waits until the actor serves a view
// matching served. The predicate must name the facts the test then acts on,
// not only the ordinal: republishing a view at the same ordinal with
// different facts (a queued prompt gone, background tasks present) is
// already "served" by ordinal alone while the actor still holds the old
// view, and a reader under load then decides on the stale facts.
func (h *heldChild) publishAndWait(session string, view client.ManagedSessionView, served func(client.ManagedSessionView) bool, what string) {
	h.t.Helper()
	if err := h.manager.publisher.Publish(h.t.Context(), session, view); err != nil {
		h.t.Fatal(err)
	}
	handle, err := h.state.sessionManager.Client().Session(h.t.Context(), session)
	if err != nil {
		h.t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if served(handle.View()) {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// settle is what the delegation loop does with the child's ended turn, and the
// commands it sent the child's worker meanwhile.
func (h *heldChild) settle(liveness *core.WorkLiveness, outcome *core.MaterializedTurnOutcome) (childCompletion, []acceptedSubmission) {
	h.t.Helper()
	return h.settleImminent(liveness, outcome, false)
}

// settleImminent is settle with the harness turn the worker may be about to
// open, as its observation reports it.
func (h *heldChild) settleImminent(liveness *core.WorkLiveness, outcome *core.MaterializedTurnOutcome, turnImminent bool) (childCompletion, []acceptedSubmission) {
	h.t.Helper()
	done, sent, err := h.settleFailing(liveness, outcome, turnImminent, nil)
	if err != nil {
		h.t.Fatalf("settle: %v", err)
	}
	return done, sent
}

// settleFailing is settle with the worker failing the first submissions.
func (h *heldChild) settleFailing(liveness *core.WorkLiveness, outcome *core.MaterializedTurnOutcome, turnImminent bool, failures []client.SubmitFailure) (childCompletion, []acceptedSubmission, error) {
	h.t.Helper()
	stored := storedChild(h.t)
	work, err := core.UpgradeActivityUnlessDraining("test completion")
	if err != nil {
		h.t.Fatal(err)
	}
	type settled struct {
		done childCompletion
		err  error
	}
	finished := make(chan settled, 1)
	go func() {
		done, err := settleChild(h.t.Context(), h.state, h.backend, work, *stored, childSeen{
			liveness:     liveness,
			turnImminent: turnImminent,
		}, *outcome, false)
		finished <- settled{done, err}
	}()
	sent := h.manager.answerSubmissions(failures)
	result := <-finished
	return result.done, sent, result.err
}

// parentView is the parent's view with the given facts, waited for until the
// actor serves it.
func (h *heldChild) parentView(execution core.MaterializedExecutionState, latestOrdinal uint64, undelivered []string) {
	h.t.Helper()
	view := readyStartupView()
	view.Snapshot.Materialized.Execution = execution
	operational := *view.Snapshot.Operational.Get()
	operational.LatestOrdinal = latestOrdinal
	operational.UndeliveredMailboxEventKeys = undelivered
	view.Snapshot.Operational = core.NewSharedSnapshot(operational)
	h.publishAndWait("parent", view, func(served client.ManagedSessionView) bool {
		if served.Snapshot == nil {
			return false
		}
		current := served.Snapshot.Operational.Get()
		return current.LatestOrdinal == latestOrdinal &&
			slices.Equal(current.UndeliveredMailboxEventKeys, undelivered)
	}, "the parent's view is served")
}

// park is the park lifecycle, with the worker answering what it is asked. Past
// the task stop it fails (the test has no worker target), so only what reached
// the worker is observed; the outcome is returned.
//
// The answering runs until the park finishes, not until requests pause:
// answerSubmissions' 300 ms idle exit left a slow park's StopBackgroundTask
// request unanswered until the park's own 120 s bound, and the test then saw
// no stop at all (CI run 48172046267, 123.6 s). A stop is recorded before its
// reply is sent and the park waits for that reply, so by the time the park
// finishes every stop it issued is in stoppedTasks.
func (h *heldChild) park() (controller.ParkOutcome, error) {
	h.t.Helper()
	return h.parkJudged(10)
}

// parkJudged is park decided on the child's completed turn `judged`.
func (h *heldChild) parkJudged(judged uint64) (controller.ParkOutcome, error) {
	h.t.Helper()
	type parked struct {
		outcome controller.ParkOutcome
		err     error
	}
	finished := make(chan parked, 1)
	go func() {
		outcome, err := h.state.ParkSubagent(h.t.Context(), "child", judged)
		finished <- parked{outcome, err}
	}()
	for {
		select {
		case result := <-finished:
			return result.outcome, result.err
		default:
		}
		ctx, cancel := context.WithTimeout(h.t.Context(), 50*time.Millisecond)
		request, ok := h.manager.requests.Recv(ctx)
		cancel()
		if !ok {
			continue
		}
		switch request := request.(type) {
		case sessionruntime.RemoteSessionRequestSubmit:
			request.Reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 99})
		case sessionruntime.RemoteSessionRequestStopBackgroundTask:
			h.stopCondition = request.IfIdle
			h.manager.stoppedTasks = append(h.manager.stoppedTasks, request.BackgroundTaskID)
			request.Reply.Send(nil)
		default:
		}
	}
}

func (h *heldChild) told() int {
	h.t.Helper()
	events, err := store.PendingMailboxEvents(10)
	if err != nil {
		h.t.Fatal(err)
	}
	return len(events)
}

// turnAt is `turn_at`.
func turnAt(t *testing.T, commandID string, completedOrdinal uint64, completedAtMs int64, workFacts *core.WorkFacts) core.MaterializedTurnOutcome {
	t.Helper()
	turn := storeFinishedTurn(t, "child", commandID, completedOrdinal)
	turn.CompletedAtMs = completedAtMs
	turn.WorkFacts = workFacts
	// The readers' snapshot holds the same turn as the observation.
	conversation := core.MaterializedSessionEmpty("child")
	conversation.AppliedEventOrdinal = completedOrdinal
	conversation.AppliedEventDigest = fmt.Sprintf("%064x", completedOrdinal)
	last := turn
	conversation.LastTurnOutcome = &last
	if err := store.SaveMaterializedSession(&conversation); err != nil {
		t.Fatal(err)
	}
	return turn
}

func livenessOfWork(completedOrdinal uint64, alive uint32) *core.WorkLiveness {
	return &core.WorkLiveness{CompletedOrdinal: completedOrdinal, Alive: alive, CheckedAtMs: 0}
}

func oneRunningProcess() *core.WorkFacts {
	return &core.WorkFacts{
		ObservedAtMs: 0,
		Processes: core.ObservedKnown(core.ProcessFacts{
			Running: 1,
			Shown: []core.RunningProcess{{
				Pid:         41,
				ElapsedSecs: 12,
				Command:     "cargo test",
				Detached:    false,
			}},
			Omitted:      0,
			Identities:   []core.ProcessIdentity{{Pid: 41, Start: "s"}},
			Unattributed: 0,
		}),
		Worktree: core.ObservedUnavailable[core.WorktreeFacts]("not under test"),
	}
}

func submissionIDs(sent []acceptedSubmission) []string {
	ids := make([]string, 0, len(sent))
	for _, submission := range sent {
		ids = append(ids, submission.commandID)
	}
	return ids
}

// A child that ended its reminder turn waiting for its own processes is
// neither reported nor parked. When they exit it is woken once; after the
// give-up time it is asked once to hand back what it has, and only if that
// turn also ends without a handback is its last message reported.
func TestAHeldChildIsWokenOnceAndGivenUpOnOnlyAfterItsDeadline(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-held-child") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "held child")
		now := core.EpochMillis()
		reminder := core.HandbackReminderCommandID(10)
		turn := turnAt(t, reminder, 20, now, oneRunningProcess())
		held.childEnded(&turn)

		// Waiting: no report, no park, no prompt, and nothing marked. Judged
		// again from the same state, as a restarted loop would.
		for range 2 {
			done, sent := held.settle(livenessOfWork(20, 2), &turn)
			requireCompletion[childCompletionHeld](t, done, nil)
			if len(sent) != 0 {
				t.Fatalf("sent %v", sent)
			}
		}
		if got := held.parks.parks.Load(); got != 0 {
			t.Errorf("parks = %d, want 0", got)
		}
		if got := held.told(); got != 0 {
			t.Errorf("told = %d, want 0", got)
		}
		if relation := storedChild(t); relation.NoticedTurn != nil {
			t.Errorf("noticed turn = %d, want none", *relation.NoticedTurn)
		}

		// The processes exited: one wake prompt, still no report or park.
		done, sent := held.settle(livenessOfWork(20, 0), &turn)
		requireCompletion[childCompletionFollowUpSent](t, done, nil)
		want := []acceptedSubmission{{
			sessionID: "child",
			commandID: "hold-wake-20",
			command: core.RelayCommandHoldFollowUp{
				CompletedCommandID: reminder,
				CompletedOrdinal:   20,
				Kind:               core.HoldFollowUpKindProcessesExited,
				Running:            []string{},
			},
		}}
		if !equalSubmissions(sent, want) {
			t.Fatalf("sent %+v, want %+v", sent, want)
		}
		if got := held.parks.parks.Load(); got != 0 {
			t.Errorf("parks = %d, want 0", got)
		}
		if got := held.told(); got != 0 {
			t.Errorf("told = %d, want 0", got)
		}

		// The woken child ended its turn without a handback: it is reminded
		// under the reminder's own id, not woken again, and held afresh.
		woken := turnAt(t, "hold-wake-20", 30, now, nil)
		held.childEnded(&woken)
		done, sent = held.settle(nil, &woken)
		requireCompletion[childCompletionSettled](t, done, nil)
		if ids := submissionIDs(sent); !slices.Equal(ids, []string{"handback-reminder-30"}) {
			t.Fatalf("sent %v, want the reminder for turn 30", ids)
		}

		// A worker whose clock is far behind says the wait is not over, so the
		// child stays held although its turn looks long past on this host.
		stale := now - core.HoldGiveUpMs - 1_000
		reminder = core.HandbackReminderCommandID(30)
		turn = turnAt(t, reminder, 40, stale, oneRunningProcess())
		held.childEnded(&turn)
		liveness := livenessOfWork(40, 1)
		waitedOut := false
		liveness.WaitedOut = &waitedOut
		done, sent = held.settle(liveness, &turn)
		requireCompletion[childCompletionHeld](t, done, nil)
		if len(sent) != 0 {
			t.Fatalf("sent %+v", sent)
		}

		// The worker says the wait is over with processes still running: one
		// give-up prompt naming them.
		waitedOut = true
		done, sent = held.settle(liveness, &turn)
		requireCompletion[childCompletionFollowUpSent](t, done, nil)
		if len(sent) != 1 {
			t.Fatalf("exactly one give-up prompt: %+v", sent)
		}
		if sent[0].commandID != "hold-give-up-40" {
			t.Errorf("command id = %q, want hold-give-up-40", sent[0].commandID)
		}
		followUp, isFollowUp := sent[0].command.(core.RelayCommandHoldFollowUp)
		if !isFollowUp || followUp.Kind != core.HoldFollowUpKindGiveUp || len(followUp.Running) != 1 ||
			!containsText(followUp.Running[0], "cargo test") {
			t.Errorf("the give-up prompt does not name the process: %+v", sent[0].command)
		}
		if got := held.parks.parks.Load(); got != 0 {
			t.Errorf("parks = %d, want 0", got)
		}

		// The give-up turn ended without a handback: its last message is the
		// report, and the child is parked.
		gaveUp := turnAt(t, "hold-give-up-40", 50, now, nil)
		held.childEnded(&gaveUp)
		done, sent = held.settle(nil, &gaveUp)
		if _, settled := done.(childCompletionSettled); !settled {
			t.Fatalf("completion = %s, want Settled", completionKind(done))
		}
		if len(sent) != 0 {
			t.Fatalf("sent %+v", sent)
		}
		if got := held.told(); got != 1 {
			t.Errorf("told = %d, want 1: the parent hears of it once", got)
		}
		if got := held.parks.parks.Load(); got != 1 {
			t.Errorf("parks = %d, want 1", got)
		}
	})
}

func containsText(text, part string) bool {
	for index := 0; index+len(part) <= len(text); index++ {
		if text[index:index+len(part)] == part {
			return true
		}
	}
	return false
}

func equalSubmissions(got, want []acceptedSubmission) bool {
	return slices.EqualFunc(got, want, func(a, b acceptedSubmission) bool {
		return a.sessionID == b.sessionID && a.commandID == b.commandID && fmt.Sprintf("%#v", a.command) == fmt.Sprintf("%#v", b.command)
	})
}

// A background task that settles while the child is idle means the harness
// is about to start a turn of its own; Kimi answers the wake prompt with an
// empty ACP EndTurn and runs its text only after that turn. The hold must
// wait for the notification turn instead of racing it, and still wake the
// child when no such turn ever opens.
func TestAHeldChildWaitsOutAnImminentHarnessTurnBeforeItsWake(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-held-imminent") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "held imminent child")
		now := core.EpochMillis()
		reminder := core.HandbackReminderCommandID(10)
		turn := turnAt(t, reminder, 20, now, oneRunningProcess())
		held.childEnded(&turn)

		// The processes exited, but the worker says a settlement it answers
		// with a turn of its own is still recent. No prompt may race that turn.
		done, sent := held.settleImminent(livenessOfWork(20, 0), &turn, true)
		requireCompletion[childCompletionHeld](t, done, nil)
		if len(sent) != 0 {
			t.Fatalf("no prompt may race the notification turn: %+v", sent)
		}
		if got := held.parks.parks.Load(); got != 0 {
			t.Errorf("parks = %d, want 0", got)
		}
		if got := held.told(); got != 0 {
			t.Errorf("told = %d, want 0", got)
		}

		// No turn opened. Once the worker says so the wake goes out as before.
		done, sent = held.settle(livenessOfWork(20, 0), &turn)
		requireCompletion[childCompletionFollowUpSent](t, done, nil)
		if ids := submissionIDs(sent); !slices.Equal(ids, []string{"hold-wake-20"}) {
			t.Fatalf("sent %v, want the wake", ids)
		}
		if got := held.parks.parks.Load(); got != 0 {
			t.Errorf("parks = %d, want 0", got)
		}
		if got := held.told(); got != 0 {
			t.Errorf("told = %d, want 0", got)
		}
	})
}

// The observation that decided a hold can predate the worker's task settle.
// The send then goes out with no window in its observation; the worker
// rechecks its own view, refuses it as "not now", and the daemon must defer
// to the worker's next word instead of ending the hold or retrying on the
// failure timer.
func TestAStaleObservationWakeWaitsForTheWorkersOwnTurnWindow(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-stale-observation") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "stale observation child")
		now := core.EpochMillis()
		reminder := core.HandbackReminderCommandID(10)
		turn := turnAt(t, reminder, 20, now, oneRunningProcess())
		// The worker has published the settle; the observation the daemon
		// decided from did not carry it.
		held.childEndedWithTurn(&turn, nil, false, true)

		done, sent, err := held.settleFailing(livenessOfWork(20, 0), &turn, false, []client.SubmitFailure{submitFailure(true, false)})
		if _, isHeld := done.(childCompletionHeld); err != nil || !isHeld {
			t.Fatalf("a stale observation must defer to the worker's turn window: %s %+v, %v", completionKind(done), done, err)
		}
		if len(sent) != 1 {
			t.Fatalf("the wake was attempted once: %+v", sent)
		}
		if sent[0].commandID != "hold-wake-20" {
			t.Errorf("command id = %q, want hold-wake-20", sent[0].commandID)
		}
		if got := held.parks.parks.Load(); got != 0 {
			t.Errorf("parks = %d, want 0", got)
		}
		if got := held.told(); got != 0 {
			t.Errorf("told = %d, want 0", got)
		}
	})
}

func submitFailure(unconfirmed bool, refused bool) client.SubmitFailure {
	return client.SubmitFailure{Message: "the worker said no", Unconfirmed: unconfirmed, Refused: refused}
}

// A follow-up that did not reach the worker decided nothing: the child stays
// held and the loop retries the same command, whether the worker could not
// take it yet, the session was not reachable or the acknowledgement was
// lost. Only the worker's own refusal of a completion that is no longer
// current ends the hold.
// Hard-won: review round 1: a failed HoldFollowUp stranded a held child as sent.
func TestAFollowUpThatDidNotArriveIsRetriedAndOnlyAStaleRefusalSettles(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-follow-up-failure") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "follow up failure")
		now := core.EpochMillis()
		reminder := core.HandbackReminderCommandID(10)
		turn := turnAt(t, reminder, 20, now, oneRunningProcess())
		held.childEnded(&turn)

		// Not sent (a plain error), and a lost acknowledgement: both retried
		// with the same id, nothing marked, no report, no park.
		for _, failing := range []client.SubmitFailure{submitFailure(false, false), submitFailure(true, false)} {
			_, sent, err := held.settleFailing(livenessOfWork(20, 0), &turn, false, []client.SubmitFailure{failing})
			if err == nil {
				t.Fatal("the loop must retry with backoff")
			}
			if len(sent) != 1 || sent[0].commandID != "hold-wake-20" {
				t.Fatalf("sent %+v, want one hold-wake-20", sent)
			}
		}
		if relation := storedChild(t); relation.NoticedTurn != nil {
			t.Errorf("noticed turn = %d, want none", *relation.NoticedTurn)
		}
		if told, parked := held.told(), held.parks.parks.Load(); told != 0 || parked != 0 {
			t.Errorf("(told, parked) = (%d, %d), want (0, 0)", told, parked)
		}

		// The retry succeeds once; the child is waiting on its follow-up and is
		// judged again at its next observation.
		done, sent, err := held.settleFailing(livenessOfWork(20, 0), &turn, false, nil)
		requireCompletion[childCompletionFollowUpSent](t, done, err)
		if len(sent) != 1 || sent[0].commandID != "hold-wake-20" {
			t.Fatalf("sent %+v, want one hold-wake-20", sent)
		}

		// The worker refuses it as stale: the child moved on, so its last
		// message is reported once and nothing is sent again.
		done, sent, err = held.settleFailing(livenessOfWork(20, 0), &turn, false, []client.SubmitFailure{submitFailure(false, true)})
		requireCompletion[childCompletionSettled](t, done, err)
		if len(sent) != 1 {
			t.Fatalf("sent %+v, want one submission", sent)
		}
		if got := held.told(); got != 1 {
			t.Errorf("told = %d, want 1", got)
		}
		if got := held.parks.parks.Load(); got != 1 {
			t.Errorf("parks = %d, want 1", got)
		}
	})
}

// A reader with no worker to ask cannot say a child is not waiting; it must
// not count a held child as handed back.
// Hard-won: review round 1: a detached held child read as handed back.
func TestAHeldChildWhoseWorkerIsNotAttachedHasNotHandedBack(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-detached-held-child") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		newHeldChild(t, "detached held")
		reminder := core.HandbackReminderCommandID(10)
		turnAt(t, reminder, 20, core.EpochMillis(), nil)
		handedBack, err := store.SubagentHasHandedBack("child", &core.Liveness{Known: false})
		if err != nil {
			t.Fatal(err)
		}
		if handedBack {
			t.Error("a held child with an unknown worker counts as handed back")
		}
		handedBack, err = store.SubagentHasHandedBack("child", &core.Liveness{Known: true})
		if err != nil {
			t.Fatal(err)
		}
		if !handedBack {
			t.Error("a connected worker that publishes nothing keeps today's last-message report")
		}
	})
}

// A park stops the processes the child started, so a told child with live
// processes waits for the end of the parent turn that received its report,
// and the parent's answer to it ends the park for good.
func TestAToldChildWithLiveProcessesIsParkedAfterItsParentsTurn(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-park-after-parent-turn") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "park gate")
		turn := turnAt(t, "turn", 10, 1, nil)
		held.childEnded(&turn)
		recorded, err := store.RecordSubagentHandback("child", &core.SubagentHandback{CommandID: "turn", Message: "done", RecordedAtMs: 1})
		if err != nil || !recorded {
			t.Fatalf("record the handback: %v, %v", recorded, err)
		}
		parked := func() int64 { return held.parks.parks.Load() }

		// The parent is still in the turn that will receive the report.
		held.parentView(core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 1, nil)
		done, _ := held.settle(livenessOfWork(10, 1), &turn)
		waiting, isWaiting := done.(childCompletionParkAfterParentTurn)
		if !isWaiting || waiting.parent != "parent" {
			t.Fatalf("completion = %s %+v, want ParkAfterParentTurn on parent", completionKind(done), done)
		}
		if told, count := held.told(), parked(); told != 1 || count != 0 {
			t.Errorf("(told, parked) = (%d, %d), want (1, 0)", told, count)
		}

		// The parent's worker accepted the report but has not handed it to
		// the agent: the idle parent is about to run the turn that gets it.
		mail, err := store.LoadReportMail("parent", "child")
		if err != nil || mail == nil {
			t.Fatalf("the report is in the outbox: %v, %v", mail, err)
		}
		key := mail.Key
		recordMailboxReceipt(t, key, "mailbox-command", 12)
		held.parentView(core.MaterializedExecutionStateIdle{}, 12, []string{key})
		done, _ = held.settle(livenessOfWork(10, 1), &turn)
		if _, isWaiting := done.(childCompletionParkAfterParentTurn); !isWaiting {
			t.Fatalf("completion = %s, want ParkAfterParentTurn", completionKind(done))
		}
		if got := parked(); got != 0 {
			t.Errorf("parked = %d, want 0", got)
		}

		// Delivered, and the parent idle again: its turn has ended.
		held.parentView(core.MaterializedExecutionStateIdle{}, 13, nil)
		done, _ = held.settle(livenessOfWork(10, 1), &turn)
		requireCompletion[childCompletionSettled](t, done, nil)
		if got := parked(); got != 1 {
			t.Errorf("parked = %d, want 1", got)
		}
	})
}

// The park refuses while the harness tracks a background command, so the
// park's own serialized decision asks the child's worker to stop its tasks
// first. It does so only for an idle child with no message of the parent
// waiting in its outbox: a "continue" sent during the grace turn would
// otherwise find its work killed.
// Hard-won: review round 2 and 4: a told child with a harness background
// command was never parked, and the stop must not race the parent's message.
func TestTheParkStopsAToldChildsBackgroundTasksUnlessWorkIsWaiting(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-stop-background-tasks") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "stop tasks")
		turn := turnAt(t, "turn", 10, 1, nil)
		task := func(id string, canStop bool) core.BackgroundCommand {
			return core.BackgroundCommand{ID: id, StartedAtMs: 1, Command: "sleep 1000", CanStop: canStop}
		}
		tasks := []core.BackgroundCommand{task("task-1", true), task("task-2", false)}
		// A prompt is queued: the child has work, nothing is stopped.
		held.childEndedWith(&turn, tasks, true)
		_, _ = held.park()
		if len(held.manager.stoppedTasks) != 0 {
			t.Fatalf("stopped %v", held.manager.stoppedTasks)
		}

		// The parent's message is in the outbox: nothing is stopped and the
		// park is refused.
		held.childEndedWith(&turn, tasks, false)
		event := core.MailboxEvent{
			Key:         "subagent-message-r1",
			Source:      "mjolnir",
			Wake:        true,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyParentMessage{Text: "continue"},
		}
		encoded, err := core.SerdeJSON(&event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(event.Key, "child", string(encoded), true, false); err != nil {
			t.Fatal(err)
		}
		outcome, err := held.park()
		if err != nil || outcome != controller.ParkOutcomeBusy {
			t.Fatalf("park = %v, %v, want Busy", outcome, err)
		}
		if len(held.manager.stoppedTasks) != 0 {
			t.Fatalf("stopped %v", held.manager.stoppedTasks)
		}
		recordMailboxReceipt(t, event.Key, "command", 3)

		// Routing input holds the precheck until delivery has finished.
		release := held.state.HoldSessionInput("child")
		outcome, err = held.park()
		if err != nil || outcome != controller.ParkOutcomeBusy || len(held.manager.stoppedTasks) != 0 {
			t.Fatalf("held park = %v, %v; stopped %v", outcome, err, held.manager.stoppedTasks)
		}
		release()
		release()
		// The child has completed a newer turn that left its own task: a park
		// judged on the older turn stops nothing.
		newer := turnAt(t, "turn-11", 11, 2, nil)
		held.childEndedWith(&newer, append(slices.Clone(tasks), task("task-11", true)), false)
		_, _ = held.parkJudged(10)
		if len(held.manager.stoppedTasks) != 0 {
			t.Fatalf("stale park stopped %v", held.manager.stoppedTasks)
		}
		// Idle at the judged turn and nothing waiting: every task the worker
		// can stop is stopped.
		held.childEndedWith(&turn, tasks, false)
		_, _ = held.park()
		if c := held.stopCondition; c == nil || c.RequireUnneeded || c.ExpectedCompletedOrdinal != 10 {
			t.Fatalf("park condition %+v", c)
		}
		if !slices.Equal(held.manager.stoppedTasks, []string{"task-1"}) {
			t.Fatalf("stopped %v, want [task-1]", held.manager.stoppedTasks)
		}
	})
}

// A completion judges the observation it was started with. A change that
// arrives while it runs, such as a queue dropping the follow-up it is
// sending, has already been consumed by the time the child is put to wait,
// so the child is judged again at once instead of waiting for another one.
// Hard-won: review round 4: a change during a completion was lost behind its wait.
func TestAChangeWhileAFollowUpIsBeingSentIsJudgedWithoutWaitingForAnother(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-lost-wakeup") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChildWith(t, "lost wakeup", false, false)
		now := core.EpochMillis()
		reminder := core.HandbackReminderCommandID(10)
		turn := turnAt(t, reminder, 20, now, oneRunningProcess())
		feed, updates := sessionruntime.DelegationChannel()
		stop, cancelStop := context.WithCancel(t.Context())
		defer cancelStop()
		_, task := spawnWithQuotaSourceReader(held.state, held.manager.control, *updates, stop,
			func(controller.Controller) []accounts.QuotaRefreshRequest { return nil })
		publisher := feed.Register("child")
		observe := func(checkedAtMs int64) client.ManagedSessionView {
			view := readyStartupView()
			last := turn
			view.Snapshot.Materialized.LastTurnOutcome = &last
			operational := *view.Snapshot.Operational.Get()
			operational.LatestOrdinal = turn.CompletedOrdinal
			operational.WorkLiveness = &core.WorkLiveness{CompletedOrdinal: 20, Alive: 0, CheckedAtMs: uint64(checkedAtMs)}
			view.Snapshot.Operational = core.NewSharedSnapshot(operational)
			return view
		}
		view := observe(1)
		publisher.Publish(&view)
		first := held.manager.nextSubmit()
		if first.commandID != "hold-wake-20" {
			t.Fatalf("first submission = %q, want hold-wake-20", first.commandID)
		}

		// While the first send is outstanding, the child is observed again.
		view = observe(2)
		publisher.Publish(&view)
		time.Sleep(500 * time.Millisecond)
		first.reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 99})

		second := held.manager.nextSubmit()
		if second.commandID != "hold-wake-20" {
			t.Fatalf("second submission = %q, want hold-wake-20", second.commandID)
		}
		second.reply.Send(sessionruntime.ClientSubmitReply{Ordinal: 99})
		cancelStop()
		result, err := task.Join(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if result.Err != nil {
			t.Fatal(result.Err)
		}
	})
}

// Rust's loop bails when the manager's sender drops and `updates.recv()`
// returns None; the coordinator must stop with that error, not run on.
func TestTheCoordinatorStopsWithAnErrorWhenTheObservationFeedCloses(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-feed-closed") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChildWith(t, "feed closed", false, false)
		feed, updates := sessionruntime.DelegationChannel()
		stop, cancelStop := context.WithCancel(t.Context())
		defer cancelStop()
		_, task := spawnWithQuotaSourceReader(held.state, held.manager.control, *updates, stop,
			func(controller.Controller) []accounts.QuotaRefreshRequest { return nil })
		publisher := feed.Register("child")
		publisher.Close()
		feed.Close()
		joined, err := task.Join(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if joined.Err == nil || joined.Err.Error() != "delegation observation feed stopped" {
			t.Fatalf("coordinator result = %v, want the observation feed stopped error", joined.Err)
		}
	})
}

// nextSubmit is `TestRemoteManager::next_submit`: the next command the daemon
// submits, left unanswered so a test decides when it is acknowledged.
func (m *testRemoteManager) nextSubmit() pendingSubmission {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(m.t.Context(), 10*time.Second)
	defer cancel()
	for {
		request, ok := m.requests.Recv(ctx)
		if !ok {
			m.t.Fatal("the daemon submits a command")
		}
		if submit, isSubmit := request.(sessionruntime.RemoteSessionRequestSubmit); isSubmit {
			return pendingSubmission{sessionID: submit.SessionID, commandID: submit.CommandID, reply: submit.Reply}
		}
	}
}

// pendingSubmission is a submit the daemon made, not yet answered.
type pendingSubmission struct {
	sessionID string
	commandID string
	reply     *async.OneshotSender[sessionruntime.ClientSubmitReply]
}

// Control: nothing alive, nothing to wait for; and a parent that is no
// longer running cannot answer, so it holds nothing back.
func TestAChildWithoutLiveProcessesOrWithAStoppedParentIsParkedAtOnce(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-park-gate-open") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "park gate open")
		turn := turnAt(t, "turn", 10, 1, nil)
		held.childEnded(&turn)
		recorded, err := store.RecordSubagentHandback("child", &core.SubagentHandback{CommandID: "turn", Message: "done", RecordedAtMs: 1})
		if err != nil || !recorded {
			t.Fatalf("record the handback: %v, %v", recorded, err)
		}
		held.parentView(core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 1, nil)
		done, _ := held.settle(livenessOfWork(10, 0), &turn)
		requireCompletion[childCompletionSettled](t, done, nil)
		if got := held.parks.parks.Load(); got != 1 {
			t.Errorf("parks = %d, want 1", got)
		}

		held.parks.running.Store(false)
		done, _ = held.settle(livenessOfWork(10, 3), &turn)
		requireCompletion[childCompletionSettled](t, done, nil)
		if got := held.parks.parks.Load(); got != 2 {
			t.Errorf("parks = %d, want 2", got)
		}
	})
}

// The parent's answer to a report reaches the child's outbox before the
// parent's turn ends. The park decision, serialized with the lifecycle,
// sees it and leaves the worker running.
func TestAParentMessageInTheOutboxPreventsThePark(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-park-outbox-message") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "outbox message")
		event := core.MailboxEvent{
			Key:         "subagent-message-r1",
			Source:      "mjolnir",
			Wake:        true,
			CreatedAtMs: 1,
			Body:        core.MailboxEventBodyParentMessage{Text: "continue"},
		}
		encoded, err := core.SerdeJSON(&event)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(event.Key, "child", string(encoded), true, false); err != nil {
			t.Fatal(err)
		}
		outcome, err := held.state.ParkSubagent(t.Context(), "child", 10)
		if err != nil || outcome != controller.ParkOutcomeBusy {
			t.Fatalf("park = %v, %v, want Busy", outcome, err)
		}
	})
}

// Hard-won: #1574: a delivery refused by a holder re-polled every second and
// warned each time instead of waiting for the holder's release.
func TestADeliveryRefusedByAHeldSessionWaitsForItsRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := core.NewRecoveryGate()
		copied, refusal := gate.TryStart("parent", core.BackgroundWorkWorkerReplacement)
		if refusal != nil {
			t.Fatalf("start parent: %v", refusal.Holders)
		}
		other, refusal := gate.TryStart("other", core.BackgroundWorkWorkerReplacement)
		if refusal != nil {
			t.Fatalf("start other: %v", refusal.Holders)
		}
		var deferral atomic.Bool
		admitted := make(chan *core.RecoveryAttempt, 1)
		go func() { admitted <- admitDelivery(t.Context(), gate, "parent", &deferral) }()
		pending := func() bool {
			synctest.Wait()
			select {
			case <-admitted:
				return false
			default:
				return true
			}
		}
		if !pending() {
			t.Fatal("the delivery was admitted while the session is held")
		}
		if !deferral.Load() {
			t.Error("a deferred wait frees its dispatch slot")
		}
		// Paused time: a retry timer would fire, a publication-driven wait does not.
		time.Sleep(time.Hour)
		if !pending() {
			t.Fatal("a retry timer admitted the delivery")
		}
		// Another session's release is not this session's.
		other.Release()
		if !pending() {
			t.Fatal("another session's release admitted the delivery")
		}
		copied.Release()
		synctest.Wait()
		select {
		case attempt := <-admitted:
			if attempt == nil {
				t.Fatal("the delivery was not admitted after the holder released")
			}
			attempt.Release()
		default:
			t.Fatal("the release did not admit the delivery")
		}
		if deferral.Load() {
			t.Error("an admitted delivery still holds a deferral")
		}
	})
}

func TestOrchestratorAwaitsLiveDepthTwoChildrenAndUndeliveredMail(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-orchestrator-awaiting-children") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldOrchestrator(t, "orchestrator")
		loaded, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		supervisor, found := loaded.Sessions.Get("child")
		if !found {
			t.Fatal("the orchestrator is stored")
		}
		// Add a live depth-2 worker under the orchestrator.
		depthTwo := supervisor
		depthTwo.ID = "depth2-worker"
		depthTwo.State = core.SessionStateRunning
		depthTwoRecord := core.SubagentRecord{
			Kind:             core.SubagentKindWorker,
			ChildSessionID:   "depth2-worker",
			ParentSessionID:  "child",
			TaskName:         "leaf-task",
			ProfileID:        "codex",
			WorkingDirectory: "",
			InitialPrompt:    "leaf",
			RequestKey:       "req-leaf",
			CreatedAt:        "2026-11-21T00:00:00Z",
			HandbackTool:     true,
		}
		if err := store.SaveSubagentSession(&depthTwo, &depthTwoRecord); err != nil {
			t.Fatal(err)
		}
		withOwner(held.state, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
				sessions.Insert(depthTwo.ID, depthTwo)
				return nil
			})
			return struct{}{}
		})

		now := core.EpochMillis()
		turn := turnAt(t, "sup-turn-1", 10, now, nil)
		held.childEnded(&turn)

		// While depth-2 worker has_live_worker(), orchestrator yields AwaitingChildren:
		// no handback reminder, no parent notice, no park.
		done, sent := held.settle(nil, &turn)
		requireCompletion[childCompletionAwaitingChildren](t, done, nil)
		if len(sent) != 0 {
			t.Fatalf("sent %+v", sent)
		}
		if got := held.told(); got != 0 {
			t.Errorf("told = %d, want 0", got)
		}
		if got := held.parks.parks.Load(); got != 0 {
			t.Errorf("parks = %d, want 0", got)
		}

		// Simulated daemon restart: re-evaluating from fresh SQLite still yields AwaitingChildren.
		reloaded, err := store.LoadState()
		if err != nil {
			t.Fatal(err)
		}
		worker, found := reloaded.Sessions.Get("depth2-worker")
		if !found || !worker.State.HasLiveWorker() {
			t.Fatalf("the depth-2 worker has a live worker after a reload: %v, %v", found, worker.State)
		}
		doneAgain, sentAgain := held.settle(nil, &turn)
		requireCompletion[childCompletionAwaitingChildren](t, doneAgain, nil)
		if len(sentAgain) != 0 {
			t.Fatalf("sent %+v", sentAgain)
		}

		// Park depth-2 worker, but leave an undelivered SubagentFinished mailbox row:
		// orchestrator still yields AwaitingChildren.
		depthTwo.State = core.SessionStateParked
		if err := store.SaveSession(&depthTwo); err != nil {
			t.Fatal(err)
		}
		withOwner(held.state, func(owner *runtimeStateOwner) struct{} {
			owner.editSessions(func(sessions *core.SnapshotMap[string, core.SessionRecord]) any {
				parked, _ := sessions.Get("depth2-worker")
				parked.State = core.SessionStateParked
				sessions.Insert("depth2-worker", parked)
				return nil
			})
			return struct{}{}
		})
		var report core.SubagentFinishedReport
		if err := json.Unmarshal([]byte(`{"child_session_id":"depth2-worker","task_name":"leaf-task","state":"completed","finished":true,"output":"leaf done"}`), &report); err != nil {
			t.Fatal(err)
		}
		finished := core.MailboxEvent{
			Key:         "subagent-finished:depth2-worker:1",
			Source:      "mjolnir",
			Wake:        true,
			CreatedAtMs: uint64(now),
			Body:        core.MailboxEventBodySubagentFinished{Report: &report},
		}
		encoded, err := core.SerdeJSON(&finished)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueMailboxEvent(finished.Key, "child", string(encoded), true, false); err != nil {
			t.Fatal(err)
		}
		doneMail, sentMail := held.settle(nil, &turn)
		requireCompletion[childCompletionAwaitingChildren](t, doneMail, nil)
		if len(sentMail) != 0 {
			t.Fatalf("sent %+v", sentMail)
		}
	})
}

// Hard-won: #2229: an orchestrator that ended its turn to wait for its oracle
// was reminded to hand back, reported as finished and parked.
func TestOrchestratorWaitsForItsOraclesAnswer(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-orchestrator-awaiting-oracle") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldOrchestrator(t, "orchestrator")
		child, err := store.LoadSessionRecord("child")
		if err != nil {
			t.Fatal(err)
		}
		oracle := runtimeTestSession("oracle", child.WorkspaceID, core.SessionStateRunning)
		relation := runtimeTestSubagent(oracle.ID, child.ID)
		relation.Kind, relation.HandbackTool = core.SubagentKindOracle, true
		if err := store.SaveSubagentSession(&oracle, &relation); err != nil {
			t.Fatal(err)
		}
		held.parentView(core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 1, nil)
		turn := turnAt(t, "asked", 10, core.EpochMillis(), nil)
		held.childEnded(&turn)
		waits := func(why string) {
			t.Helper()
			done, sent := held.settle(nil, &turn)
			requireCompletion[childCompletionAwaitingChildren](t, done, nil)
			reports, err := store.PendingMailboxEvents(10)
			if err != nil {
				t.Fatal(err)
			}
			told := slices.ContainsFunc(reports, func(row store.MailboxOutboxEntry) bool { return row.TargetSessionID == "parent" })
			if len(sent) != 0 || told || held.parks.parks.Load() != 0 {
				t.Fatalf("%s: sent %+v, told the parent %v, parks %d", why, sent, told, held.parks.parks.Load())
			}
		}
		waits("the oracle has not completed a turn")
		answered := storeFinishedTurn(t, oracle.ID, "answer", 5)
		waits("the answer is not reported")

		// The report and the event that carries it commit together. The oracle
		// keeps running, as it does until the turn that reads the answer ends.
		output := "the answer"
		if err := store.EnqueueSubagentReports(child.ID, []store.SubagentFinishReport{{
			Identity: core.SubagentFinishIdentity{Kind: core.SubagentFinishIdentityTurn, State: "completed", CompletedOrdinal: answered.CompletedOrdinal},
			Report:   core.SubagentFinishedReport{Oracle: true, ChildSessionID: oracle.ID, State: "completed", Finished: true, Output: &output},
		}}, nil); err != nil {
			t.Fatal(err)
		}
		waits("the answer is not delivered")
		mail, err := store.PendingMailboxEvents(10)
		if err != nil || len(mail) != 1 || mail[0].TargetSessionID != child.ID {
			t.Fatalf("answer = %+v, %v", mail, err)
		}
		recordMailboxReceipt(t, mail[0].EventKey, "answer-command", 11)

		waits("the turn that reads the answer has not started")

		// The answered oracle no longer holds the orchestrator: the turn that
		// read the answer without handing back is reminded.
		turn = storeFinishedTurn(t, child.ID, "read", 12)
		held.childEnded(&turn)
		done, sent := held.settle(nil, &turn)
		if _, waiting := done.(childCompletionAwaitingChildren); waiting || len(sent) != 1 {
			t.Fatalf("after the answer: %T, sent %+v", done, sent)
		}

		// A second question holds it from the moment it is asked, also while
		// the oracle's worker has it and no turn runs yet.
		question := core.MailboxEvent{Key: core.ParentMessageEventKey("again"), Source: "mjolnir", Wake: true, CreatedAtMs: 1,
			Body: core.MailboxEventBodyParentMessage{Text: "and this?"}}
		encoded, err := core.SerdeJSON(&question)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnqueueTurnMailboxEvent(question.Key, oracle.ID, string(encoded), true); err != nil {
			t.Fatal(err)
		}
		turn = storeFinishedTurn(t, child.ID, "handed-back", 14)
		held.childEnded(&turn)
		waits("the second question is not delivered")
		recordMailboxReceipt(t, question.Key, "question-command", 6)
		waits("the second question has not started a turn")

		// A handback ends the wait even while an oracle is still answering: no
		// agent can close an oracle that hangs.
		if recorded, err := store.RecordSubagentHandback("child", &core.SubagentHandback{CommandID: turn.CommandID, Message: "done", RecordedAtMs: 1}); err != nil || !recorded {
			t.Fatalf("handback = %v, %v", recorded, err)
		}
		if done, _ := held.settle(nil, &turn); held.told() != 1 {
			t.Fatalf("handed back: %T, told %d", done, held.told())
		}
	})
}

// Settled observations wait for a new publication, while busy retries retain their backoff.
func TestDelegationCompletionObservationAndRetry(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-observation-retry-1807") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "observation retry")
		ctx := t.Context()
		pol := newPolicy(held.state, &held.manager.control, ctx, nil)
		loop := newDelegationLoop(ctx, held.state, &pol)
		calls := 0
		result := childCompletion(childCompletionSettled{})
		var block chan struct{}
		loop.complete = func(_ context.Context, id string, _ sessionruntime.DelegationObservation) (childCompletion, error) {
			if id != "child" {
				return nil, fmt.Errorf("unexpected child %s", id)
			}
			if block != nil {
				<-block
			}
			return result, nil
		}
		run := func(want bool) {
			t.Helper()
			loop.startCompletions()
			if got := !loop.completions.IsEmpty(); got != want {
				t.Fatalf("dispatched = %v, want %v", got, want)
			}
			if want {
				joined, ok := loop.completions.JoinNext(ctx)
				if !ok {
					t.Fatal("missing completion")
				}
				calls++
				loop.completionFinished(joined)
			}
		}
		turn10 := turnAt(t, "turn10", 10, 1, nil)
		obs10 := delegationNoopObservation(&turn10)
		loop.observed("child", &obs10)
		run(true)
		run(false)
		loop.observed("child", nil)
		loop.observed("child", &obs10)
		result = childCompletionRetryPark{}
		run(true)
		run(false)
		loop.observed("child", &obs10)
		run(false)
		retry := loop.retry["child"]
		past := time.Now().Add(-time.Second)
		retry.at = &past
		loop.retry["child"] = retry
		run(true)
		run(false)
		turn11 := turnAt(t, "turn11", 11, 2, nil)
		obs11 := delegationNoopObservation(&turn11)
		loop.observed("child", &obs11)
		result = childCompletionSettled{}
		run(true)
		run(false)
		// A publication concurrent with a judgement must not be lost.
		loop.observed("child", &obs11)
		block = make(chan struct{})
		loop.startCompletions()
		if loop.completions.IsEmpty() {
			t.Fatal("expected blocked completion")
		}
		loop.observed("child", &obs11)
		close(block)
		joined, ok := loop.completions.JoinNext(ctx)
		if !ok {
			t.Fatal("missing blocked completion")
		}
		calls++
		loop.completionFinished(joined)
		block = nil
		run(true)
		run(false)
		fresh := newDelegationLoop(ctx, held.state, &pol)
		fresh.complete = loop.complete
		loop = fresh
		loop.observed("child", &obs10)
		run(true)
		if calls != 7 {
			t.Fatalf("completions = %d, want 7", calls)
		}
	})
}

// Re-judging a reported turn parks again without creating another parent report.
func TestRejudgingSettledChildDoesNotDuplicateReport(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-rejudge-report-1807") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "rejudge report")
		turn := turnAt(t, "turn", 10, 1, nil)
		held.childEnded(&turn)
		recorded, err := store.RecordSubagentHandback("child", &core.SubagentHandback{CommandID: "turn", Message: "done", RecordedAtMs: 1})
		if err != nil || !recorded {
			t.Fatalf("record handback: %v, %v", recorded, err)
		}
		held.parentView(core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 1, nil)
		done, sent := held.settle(livenessOfWork(10, 0), &turn)
		requireCompletion[childCompletionSettled](t, done, nil)
		if len(sent) != 0 || held.parks.parks.Load() != 1 {
			t.Fatalf("first: submissions %v, parks %d", sent, held.parks.parks.Load())
		}
		mail, err := store.LoadReportMail("parent", "child")
		if err != nil || mail == nil {
			t.Fatalf("report: %v, %v", mail, err)
		}
		recordMailboxReceipt(t, mail.Key, "report-command", 12)
		done, sent = held.settle(livenessOfWork(10, 0), &turn)
		requireCompletion[childCompletionSettled](t, done, nil)
		if len(sent) != 0 || held.parks.parks.Load() != 2 {
			t.Fatalf("second: submissions %v, parks %d", sent, held.parks.parks.Load())
		}
		if relation := storedChild(t); relation.NoticedTurn == nil || *relation.NoticedTurn != 10 {
			t.Fatalf("noticed turn = %v", relation.NoticedTurn)
		}
		conn, err := store.OpenConnection(store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var count int
		if err := conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE target_session_id = ?", "parent").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("parent outbox rows = %d, want 1", count)
		}
	})
}

// A pending peer wake prevents parking until it is accepted or refused.
func TestPeerWakeOutboxPreventsPark(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-peer-wake-1807") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChild(t, "peer wake")
		enqueue := func(key string, unpark bool) {
			t.Helper()
			event := core.MailboxEvent{Key: key, Source: "mjolnir", Wake: true, CreatedAtMs: 1, Body: core.MailboxEventBodySessionMessage{From: core.Sender{Type: core.SenderSession}, Text: "hello"}}
			encoded, err := core.SerdeJSON(&event)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.EnqueueMailboxEvent(key, "child", string(encoded), true, unpark); err != nil {
				t.Fatal(err)
			}
		}
		check := func(want bool) {
			t.Helper()
			got, err := store.SessionHasUndeliveredWakingMail("child")
			if err != nil || got != want {
				t.Fatalf("undelivered = %v, %v, want %v", got, err, want)
			}
		}
		enqueue("session-message-accepted", true)
		check(true)
		outcome, err := held.state.ParkSubagent(t.Context(), "child", 10)
		if err != nil || outcome != controller.ParkOutcomeBusy {
			t.Fatalf("park = %v, %v, want Busy", outcome, err)
		}
		recordMailboxReceipt(t, "session-message-accepted", "peer-command", 3)
		check(false)
		enqueue("session-message-failed", true)
		check(true)
		if err := store.MarkMailboxEventFailed("session-message-failed", "refused"); err != nil {
			t.Fatal(err)
		}
		check(false)
		// Older daemons queued waking messages without the unpark flag.
		enqueue("session-message-no-unpark", false)
		check(true)
	})
}

// Reopened observations re-park a settled child without repeating its report.
func TestCoordinatorReparksReobservedChild(t *testing.T) {
	if !isolatedHeldTest(t, "delegation-loop-repark-1807") {
		return
	}
	skipWhenUnported(t, func() {
		installIsolatedWriter(t)
		held := newHeldChildWith(t, "loop repark", false, false)
		held.parentView(core.MaterializedExecutionStateRunning{StartedAtMs: 1}, 1, nil)
		turn := turnAt(t, "turn10", 10, 1, nil)
		held.childEnded(&turn)
		if ok, err := store.RecordSubagentHandback("child", &core.SubagentHandback{CommandID: "turn10", Message: "done", RecordedAtMs: 1}); err != nil || !ok {
			t.Fatalf("handback: %v %v", ok, err)
		}
		feed, updates := sessionruntime.DelegationChannel()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pol := newPolicy(held.state, &held.manager.control, ctx, func(controller.Controller) []accounts.QuotaRefreshRequest { return nil })
		pol.Services.Backend = held.backend
		reviewHostReady(t, held.state)
		done := make(chan error, 1)
		go func() { done <- delegationRun(context.Background(), held.state, *updates, pol, ctx) }()
		defer func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("loop: %v", err)
			}
		}()
		conn, err := store.OpenConnection(store.DatabasePath())
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		count := func() int {
			var n int
			if err := conn.QueryRow("SELECT count(*) FROM mailbox_outbox WHERE target_session_id = ?", "parent").Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		wait := func(parks int64, rows int) {
			t.Helper()
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				if held.parks.parks.Load() == parks && count() == rows {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("parks = %d, rows = %d; want %d, %d", held.parks.parks.Load(), count(), parks, rows)
		}
		observe := func(turn core.MaterializedTurnOutcome) client.ManagedSessionView {
			v := readyStartupView()
			v.Snapshot.Materialized.LastTurnOutcome = &turn
			op := *v.Snapshot.Operational.Get()
			op.LatestOrdinal = turn.CompletedOrdinal
			op.WorkLiveness = livenessOfWork(turn.CompletedOrdinal, 0)
			v.Snapshot.Operational = core.NewSharedSnapshot(op)
			return v
		}
		pub := feed.Register("child")
		view := observe(turn)
		pub.Publish(&view)
		wait(1, 1)
		pub.Close()
		pub = feed.Register("child")
		pub.Publish(&view)
		wait(2, 1)
		if r := storedChild(t); r.NoticedTurn == nil || *r.NoticedTurn != 10 {
			t.Fatalf("noticed = %v", r.NoticedTurn)
		}
		time.Sleep(1500 * time.Millisecond)
		if held.parks.parks.Load() != 2 {
			t.Fatalf("unexpected parks: %d", held.parks.parks.Load())
		}
		pub.Close()
		pub = feed.Register("child")
		active := readyStartupView()
		active.Snapshot.Materialized.Execution = core.MaterializedExecutionStateRunning{StartedAtMs: 2}
		pub.Publish(&active)
		// An active observation must not start another park.
		time.Sleep(1500 * time.Millisecond)
		if held.parks.parks.Load() != 2 {
			t.Fatalf("parked active child: %d", held.parks.parks.Load())
		}
		turn = turnAt(t, "turn11", 11, 2, nil)
		held.childEnded(&turn)
		if ok, err := store.RecordSubagentHandback("child", &core.SubagentHandback{CommandID: "turn11", Message: "done again", RecordedAtMs: 2}); err != nil || !ok {
			t.Fatalf("handback: %v %v", ok, err)
		}
		view = observe(turn)
		pub.Publish(&view)
		wait(3, 2)
		pub.Close()
		requestCtx, requestCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer requestCancel()
		for {
			request, ok := held.manager.requests.Recv(requestCtx)
			if !ok {
				break
			}
			if _, submitted := request.(sessionruntime.RemoteSessionRequestSubmit); submitted {
				t.Fatalf("unexpected submission: %v", request)
			}
		}
	})
}

func (e delegationTestExports) CancelOrWaitIdleAutoSuspend(context.Context, string) {}

func (e delegationTestExports) HoldChildSettlement(ctx context.Context, id string) (childReview, func()) {
	return e.ChildReview(ctx, id), func() {}
}
