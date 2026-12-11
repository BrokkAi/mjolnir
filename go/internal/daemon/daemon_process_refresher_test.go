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
	config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, filepath.Join(data, "profile"))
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
	cancelToken(cancellation)
	if _, err := refresher.Join(t.Context()); err != nil {
		t.Fatalf("the refresher: %v", err)
	}
	release()
	if _, err := runtimeStateWaitLifecycleResult(t.Context(), result); err != nil {
		t.Fatalf("the create's result: %v", err)
	}
}
