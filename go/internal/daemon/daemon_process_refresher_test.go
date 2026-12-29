// Port of the test of mj-daemon/src/daemon/tests.rs that exercises the manager
// target refresher of process.rs.

package daemon

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

func TestRemovedHostObservationPanicIsNotRepeatedForTheSameSessionRevision(t *testing.T) {
	tasks := async.NewJoinSet[string]()
	inflight := removedHostRefreshes{}
	started := make(chan string, 16)
	release := make(chan struct{})
	work := func(_ context.Context, observation removedHostObservation) string {
		started <- observation.id
		switch observation.id {
		case "bad":
			panic("observation boom")
		case "slow":
			<-release
		}
		return observation.id
	}
	observations := []removedHostObservation{
		{id: "bad", updatedAt: "rev-1"},
		{id: "slow", updatedAt: "rev-1"},
	}
	inflight.enqueue(observations, tasks, work)
	for range 2 {
		<-started
	}
	result, ok := tasks.JoinNext(t.Context())
	if !ok || result.Err == nil {
		t.Fatalf("bad observation result = %#v, %v; want panic", result, ok)
	}
	if id, failed := inflight.joined(result); !failed || id != "bad" {
		t.Fatalf("joined failed observation = %q, %v; want bad, true", id, failed)
	}
	// The same failing revision is held, and the failure did not clear the
	// other observation's in-flight marker.
	inflight.enqueue(observations, tasks, work)
	select {
	case id := <-started:
		t.Fatalf("re-enqueued %s while its revision was unchanged or still in flight", id)
	default:
	}
	close(release)
	result, ok = tasks.JoinNext(t.Context())
	if !ok || result.Err != nil {
		t.Fatalf("slow observation result = %#v, %v; want success", result, ok)
	}
	if id, failed := inflight.joined(result); failed || id != "slow" {
		t.Fatalf("joined slow observation = %q, %v; want slow, false", id, failed)
	}

	// A new session revision retries once and holds that revision in turn.
	next := []removedHostObservation{{id: "bad", updatedAt: "rev-2"}}
	inflight.enqueue(next, tasks, work)
	if id := <-started; id != "bad" {
		t.Fatalf("started = %q, want bad", id)
	}
	result, ok = tasks.JoinNext(t.Context())
	if !ok || result.Err == nil {
		t.Fatalf("new-revision observation result = %#v, %v; want panic", result, ok)
	}
	if id, failed := inflight.joined(result); !failed || id != "bad" {
		t.Fatalf("joined new-revision observation = %q, %v; want bad, true", id, failed)
	}
	inflight.enqueue(next, tasks, work)
	select {
	case id := <-started:
		t.Fatalf("re-enqueued %s for the same new revision", id)
	default:
	}

	// Dropping the observation clears the held failure; if it is observed
	// again at the same revision, it is tried afresh.
	inflight.enqueue(nil, tasks, work)
	inflight.enqueue(next, tasks, work)
	if id := <-started; id != "bad" {
		t.Fatalf("started after observation returned = %q, want bad", id)
	}
	result, ok = tasks.JoinNext(t.Context())
	if !ok || result.Err == nil {
		t.Fatalf("returned observation result = %#v, %v; want panic", result, ok)
	}
	inflight.joined(result)
}

// Hard-won: #1675: bootstrap attached ordinary relay actors before admitting Create recovery
func TestFirstWorkerTargetPublicationExcludesAnOwnedInterruptedCreate(t *testing.T) {
	const child = "MJ_TEST_CREATE_BOOTSTRAP_FENCE"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(daemonTestsModule, t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "create-bootstrap-fence").
			IsolatedStore(t.TempDir()))
		return
	}

	installFencedWriter(t)
	workspace, err := store.CreateWorkspace("Bootstrap")
	if err != nil {
		t.Fatal(err)
	}
	data := core.CurrentDataLayout().Root()
	config := core.DefaultConfig()
	profile := core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(data, "profile"))
	profile.Models = []string{"allowed-model"}
	config.Profiles["codex"] = profile
	config.Targets["local"] = core.TargetTemplateLocalBare{}
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	for _, entry := range []struct {
		id    string
		state core.SessionState
	}{
		{"interrupted", core.SessionStateDisconnected},
		{"running-peer", core.SessionStateRunning},
		{"stopped-history", core.SessionStateStopped},
	} {
		record := runtimeTestSession(entry.id, workspace.ID, entry.state)
		record.ProjectDirectory = &data
		// This only publishes target records; no worker is started or read.
		record.Target = core.TargetLocatorLocalBare{WorkerRoot: core.LocalPathFixture("/mj-test/workers/" + entry.id)}
		if err := store.SaveNewSession(&record, nil, nil, false); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := controller.ControllerLoad()
	if err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateWith(t, loaded)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	pollable := withOwner(state, func(owner *runtimeStateOwner) []string { return owner.pollableWorkerIDs() })
	if want := []string{"interrupted", "running-peer"}; !slices.Equal(pollable, want) {
		t.Fatalf("pollable worker ids = %v, want %v", pollable, want)
	}
	intents, err := store.LoadSessionCreateIntents()
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 1 {
		t.Fatalf("create intents = %d, want 1", len(intents))
	}
	intent := intents[0]
	released := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(released) }) }
	// A test that fails before it releases must not leave the work holding.
	t.Cleanup(release)
	result, err := state.admitLifecycle(t.Context(), intent.SessionID, lifecycleKindCreate,
		lifecycleStartRequest(intent.OperationID, nil, nil).automatic(),
		func(ctx context.Context, _ *RuntimeState, _ string, _ LifecycleControl, _ core.SessionAdmission) (daemonLifecycleResult, error) {
			select {
			case <-released:
				return daemonLifecycleResultDone{}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	if err != nil {
		t.Fatalf("admit the create: %v", err)
	}

	published, receiver := async.NewWatch([]sessiontypes.RelaySessionTarget{})
	defer receiver.Close()
	cancellation := newCancellationToken(context.Background())
	refresher := spawnManagerTargetRefresher(published, cancellation, state)
	waitCtx, stopWaiting := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopWaiting()
	if err := receiver.Changed(waitCtx); err != nil {
		t.Fatalf("no worker targets were published: %v", err)
	}
	var sessionIDs []string
	for _, target := range receiver.Borrow() {
		sessionIDs = append(sessionIDs, target.SessionID)
	}
	if want := []string{"running-peer"}; !slices.Equal(sessionIDs, want) {
		t.Fatalf("published targets = %v, want %v", sessionIDs, want)
	}
	policies := state.sessionManager.ModelPolicies.Borrow()
	policy, found := policies["running-peer"]
	if !found || policy.Profile != "codex" || !slices.Equal(policy.Offer.Models, []string{"allowed-model"}) {
		t.Fatalf("policy when target is published = %+v, found %v", policy, found)
	}
	if _, found := policies["stopped-history"]; found {
		t.Fatal("a historical session without an actor received a policy")
	}
	cancelToken(cancellation)
	if _, err := refresher.Join(t.Context()); err != nil {
		t.Fatalf("the refresher: %v", err)
	}
	release()
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err != nil {
		t.Fatalf("the create's result: %v", err)
	}
}

// A target prepared while the store fails lacks its recovery plan, and its
// actor then cannot finish a pending boot. The refresher prepares it again once
// the store answers, though no record or setting changed.
func TestTargetRefresherRetriesRecoveryAfterStoreFailureWithoutSessionChanges(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	configureTopLevel(t, core.HarnessKindCodex)
	record := saveTopLevel(t, "session-1", core.SessionStateRunning)
	project := t.TempDir()
	record.ProjectDirectory = &project
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: filepath.Join(t.TempDir(), record.ID)}
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	committed, err := store.SubscribeCommittedState()
	if err != nil {
		t.Fatal(err)
	}
	state.committed = committed
	repair := startupUnreadable(t, "session_memory_keys")
	published, receiver := async.NewWatch([]sessiontypes.RelaySessionTarget{})
	defer receiver.Close()
	cancellation := newCancellationToken(context.Background())
	refresher := spawnManagerTargetRefresher(published, cancellation, state)
	defer func() {
		cancelToken(cancellation)
		if _, err := refresher.Join(t.Context()); err != nil {
			t.Fatal(err)
		}
	}()
	waitCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := receiver.Changed(waitCtx); err != nil {
		t.Fatal(err)
	}
	if first := receiver.Borrow(); len(first) != 1 || first[0].SessionID != record.ID || first[0].WorkerRecovery != nil {
		t.Fatalf("expected one worker without a recovery plan, got %+v", first)
	}
	repair()
	for {
		if err := receiver.Changed(waitCtx); err != nil {
			t.Fatalf("the target still lacks a recovery plan after store repair: %v", err)
		}
		if next := receiver.Borrow(); len(next) == 1 && next[0].SessionID == record.ID && next[0].WorkerRecovery != nil {
			return
		}
	}
}
