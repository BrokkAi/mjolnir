// Port of mj-controller/src/controller/session_runtime_tests.rs: tests of the
// session runtime together with the controller above it: a workspace lease
// during reconnect, model policies from a controller's records, and harness
// failures a controller loads back.

package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/profilecatalog"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// Rust: `run_in_isolated_child`. MJ_DATA_DIR is process-global, so every test
// that reaches the controller database runs in an exact child with its own
// data directory.
func runInIsolatedSessionRuntimeChild(t *testing.T, marker string) {
	t.Helper()
	directory := t.TempDir()
	runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::session_runtime_tests", t.Name())).
		Env(marker, "1").
		Env("MJ_DATA_DIR", directory).
		Env("MJ_CONFIG_DIR", filepath.Join(directory, "config")))
}

// Hard-won: c2107d5c: admission repair hid failed startup and prevented automatic worker replacement.
func TestReconnectRetainsFailedPreparationForWorkerReplacement(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_FAILED_PREPARATION_REPLACEMENT_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName("controller::session_runtime_tests", t.Name())).
			Env(child, "1").
			Env("MJ_INSTANCE", "failed-preparation-replacement").
			IsolatedStore(t.TempDir()))
		return
	}
	installIsolatedWriter(t)
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Github.Watch.Enabled = true
		return struct{}{}, nil
	})
	requireNoError(t, err)
	sessionruntime.RegisterLeasedRelaySession()
	relayDirectory := sessionruntime.RelayRootForTest(t)
	relayRoot := filepath.Join(relayDirectory, core.LeasedRelaySession)
	requireNoError(t, os.Mkdir(relayRoot, 0o777))
	durableTarget := core.TargetLocatorLocalBare{WorkerRoot: relayRoot}
	session, err := store.LoadSessionRecord(core.LeasedRelaySession)
	requireNoError(t, err)
	if session == nil {
		t.Fatal("the leased relay session was not registered")
	}
	session.HarnessKind = core.HarnessKindClaude
	session.Subagents = &core.SubagentPolicy{Mode: core.SubagentPolicyNative}
	session.Target = durableTarget
	requireNoError(t, store.SaveSession(session))

	failure := core.HarnessPreparationFailed{
		Step:  "harness-profile",
		Error: "missing staged Claude delegation server",
		AtMs:  1,
	}
	preparationPath := filepath.Join(relayRoot, "preparation.json")
	failureBytes, err := core.SerdeJSON(failure)
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(preparationPath, failureBytes, 0o666))
	target := sessionruntime.LeasedRelayTarget(relayRoot)
	target.WorkerRecovery = &sessiontypes.WorkerRecoveryPlan{
		SourceTarget:  durableTarget,
		LivenessProbe: targets.WorkerControlPlanFromCommandSpec(core.NewCommandSpec("printf", []string{"alive\n"})),
		Restart: targets.WorkerControlPlanFromCommandPlan(core.CommandPlan{
			Description: "failed preparation is not a dead transport",
			Commands:    []core.CommandSpec{},
		}),
	}
	ctx := context.Background()
	owner, err := store.WorkerTestPermit(ctx, core.LeasedRelaySession, "test failed replacement")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("the worker test gate refused the replacement permit")
	}
	scope := owner.ScopeBlocking(ctx)
	requireNoError(t, owner.BeginRestart(scope, durableTarget, ""))
	requireNoError(t, store.AdvanceWorkerRestart(scope, core.LeasedRelaySession, owner.OperationID(), store.WorkerRestartPhaseSwapping))
	requireNoError(t, store.AdvanceWorkerRestart(scope, core.LeasedRelaySession, owner.OperationID(), store.WorkerRestartPhaseAwaitingReadiness))
	var connection *sessionruntime.StandaloneSession
	t.Cleanup(func() {
		if connection != nil {
			connection.Close()
		}
	})
	gate := store.WorkerTestGate()
	// Hard-won: 583e6ea48: an actor reported ordinary unpark startup as a vanished running worker.
	requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "worker-unreachable"), []byte("boot has not bound control yet"), 0o666))
	_, err = sessionruntime.SyncActorConnection(ctx, gate, &target, &connection)
	if err == nil || !sessionruntime.RelayJobDeferredMarks(err) {
		t.Fatalf("error = %v, want a deferred relay job", err)
	}
	if connection != nil {
		t.Fatal("a deferred sync kept a connection")
	}
	requireNoError(t, os.Remove(filepath.Join(relayRoot, "worker-unreachable")))
	snapshot, err := sessionruntime.SyncActorConnection(ctx, gate, &target, &connection)
	if err != nil {
		t.Fatalf("failed startup must remain observable for automatic replacement: %v", err)
	}
	if snapshot == nil {
		t.Fatal("the sync published no snapshot")
	}
	if got := snapshot.Operational.Get().HarnessPreparation; !reflect.DeepEqual(got, core.HarnessPreparation(failure)) {
		t.Fatalf("harness preparation = %#v, want %#v", got, failure)
	}
	if _, err := os.Stat(filepath.Join(relayRoot, "subagent-admission.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed startup opened sub-agent admission: %v", err)
	}
	if restart, err := store.LoadWorkerRestart(core.LeasedRelaySession); err != nil || restart == nil {
		t.Fatalf("an active replacement owner retains its intent: %v, %v", restart, err)
	}
	owner.Release()
	// Hard-won: 8443db6c9: a recovery copy holding the session deferred an unreachable worker's failure as if it owned the boot.
	func() {
		copyWork, refusal := gate.TryStart(core.LeasedRelaySession, core.BackgroundWorkDelegationDelivery)
		if refusal != nil {
			t.Fatalf("the gate refused the recovery copy: %v", refusal)
		}
		defer copyWork.Release()
		requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "worker-unreachable"), []byte("worker vanished during the copy"), 0o666))
		var fresh *sessionruntime.StandaloneSession
		_, err := sessionruntime.SyncActorConnection(ctx, gate, &target, &fresh)
		if err == nil || sessionruntime.RelayJobDeferredMarks(err) {
			t.Fatalf("error = %v, want a failure that is not a deferral", err)
		}
		requireNoError(t, os.Remove(filepath.Join(relayRoot, "worker-unreachable")))
	}()
	_, err = sessionruntime.SyncActorConnection(ctx, store.WorkerTestGate(), &target, &connection)
	requireNoError(t, err)
	if restart, err := store.LoadWorkerRestart(core.LeasedRelaySession); err != nil || restart != nil {
		t.Fatalf("terminal startup failure settles an abandoned replacement intent: %v, %v", restart, err)
	}
	// Old workers refuse the ordinary idle reservation after failed startup.
	reserved, err := connection.ReserveIdle(ctx, "ordinary-idle-reservation", false)
	requireNoError(t, err)
	if reserved {
		t.Fatal("an old worker reserved idle after a failed startup")
	}
	connection.StopObserving(ctx)
	requireNoError(t, connection.Detach(ctx))

	manager := sessionruntime.SpawnSessionManagerForTest(t, ctx, nil, nil)
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
	handle, err := manager.Control.WaitForSession(ctx, core.LeasedRelaySession, 10*time.Second)
	requireNoError(t, err)
	requireNoError(t, handle.SyncNow(ctx))
	if !handle.CurrentView().Connected {
		t.Fatal("the session is not connected")
	}
	pending, err := handle.EnqueueSubmit(ctx, "durable-prompt-after-failure", core.RelayCommandPrompt{
		Prompt: textPrompt("work that must survive replacement"),
	})
	requireNoError(t, err)
	_, err = pending.Wait(ctx)
	requireNoError(t, err)
	shellPath := filepath.Join(relayRoot, "active-user-shell.json")
	startedAt := int64(1)
	shellBytes, err := core.SerdeJSON(core.ActiveUserShell{
		CommandID:   "live-user-shell",
		Command:     "sleep 60",
		CreatedAtMs: 1,
		StartedAtMs: &startedAt,
	})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(shellPath, shellBytes, 0o666))
	requireNoError(t, handle.SyncNow(ctx))
	admission := store.SessionAdmission(handle.ID())
	_, acquired, err := IdleWorkspaceLeaseAcquireForUpgrade(ctx, &admission, handle, core.HarnessKindClaude)
	requireNoError(t, err)
	if acquired {
		t.Fatal("failed startup must not authorize stopping a live user shell")
	}
	requireNoError(t, os.Remove(shellPath))
	admission = store.SessionAdmission(handle.ID())
	lease, acquired, err := IdleWorkspaceLeaseAcquireForUpgrade(ctx, &admission, handle, core.HarnessKindClaude)
	requireNoError(t, err)
	if !acquired {
		t.Fatal("terminal startup failure admits replacement under a checkpoint barrier")
	}
	requireNoError(t, lease.Verify(ctx))
	requireNoError(t, lease.Release(ctx))
	requireNoError(t, handle.SyncNow(ctx))
	operational := handle.CurrentView().Snapshot.Operational.Get()
	if !reflect.DeepEqual(operational.HarnessPreparation, core.HarnessPreparation(failure)) {
		t.Fatalf("harness preparation = %#v, want %#v", operational.HarnessPreparation, failure)
	}
	var promptIDs []string
	if operational.ActivePrompt != nil {
		promptIDs = append(promptIDs, operational.ActivePrompt.CommandID)
	}
	for _, queued := range operational.QueuedPrompts {
		promptIDs = append(promptIDs, queued.CommandID)
	}
	if !slices.Contains(promptIDs, "durable-prompt-after-failure") {
		t.Fatalf("the durable prompt is neither active nor queued: %v", promptIDs)
	}

	preparingBytes, err := core.SerdeJSON(core.HarnessPreparationPreparing{Step: "harness-profile", SinceMs: 1})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(preparationPath, preparingBytes, 0o666))
	requireNoError(t, handle.SyncNow(ctx))
	admission = store.SessionAdmission(handle.ID())
	_, acquired, err = IdleWorkspaceLeaseAcquireForUpgrade(ctx, &admission, handle, core.HarnessKindClaude)
	requireNoError(t, err)
	if acquired {
		t.Fatal("preparation still in progress must not be stopped")
	}
	requireNoError(t, manager.Shutdown.Shutdown(ctx))
}

// Hard-won: a2afafcb3: live model selectors bypassed the profile allowlist.
// Hard-won: #1310: relay proxies could still write into the removed fixture root.
func TestModelPolicyRefiltersTheSameActorAndPreservesRawObservations(t *testing.T) {
	const child = "MJ_TEST_MODEL_POLICY_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runInIsolatedSessionRuntimeChild(t, child)
		return
	}
	installIsolatedWriter(t)
	sessionruntime.RegisterLeasedRelaySession()
	directory := sessionruntime.RelayRootForTest(t)
	target := sessionruntime.LeasedRelayTarget(directory)
	target.Spec.Env[core.RelaySessionConfigured] = "1"
	target.Spec.Env["MJ_TEST_MODEL_POLICY"] = "1"
	ctx := context.Background()
	manager := sessionruntime.SpawnSessionManagerForTest(t, ctx, nil, nil)
	policy := func(models ...string) map[string]sessionruntime.SessionModelPolicy {
		return map[string]sessionruntime.SessionModelPolicy{
			core.LeasedRelaySession: {
				Profile: "gateway",
				Offer:   core.ModelOffer{Models: models},
			},
		}
	}
	manager.Control.ModelPolicies.SendReplace(policy("allowed"))
	manager.Targets.SendReplace([]sessiontypes.RelaySessionTarget{target})
	handle, err := manager.Control.WaitForSession(ctx, core.LeasedRelaySession, 10*time.Second)
	requireNoError(t, err)
	update := nextPolicyUpdate(t, manager.Updates)
	values := func(state *core.RelayOperationalState) []string {
		var values []string
		for _, choice := range core.SessionConfigChoices(state.ConfigOptions, "model") {
			values = append(values, choice.Value)
		}
		return values
	}
	requireValues := func(got []string, want ...string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("model choices = %v, want %v", got, want)
		}
	}
	requireValues(values(update.View.Snapshot.Operational.Get()), "current", "allowed")
	// Hard-won: 193e758af: error republication replaced raw catalogue options.
	disconnected := handle.CurrentView()
	disconnected.Connected = false
	disconnected.Error = &wiretypes.ViewError{Kind: wiretypes.ViewErrorKindUnreachable, Message: "test disconnect"}
	watch := async.NewWatchCell(handle.CurrentView())
	sender, receiver := sessionruntime.CoalescedUpdateChannel()
	sessionruntime.PublishView(core.LeasedRelaySession, disconnected, watch, sender)
	republished, ok := receiver.TryRecv()
	if !ok {
		t.Fatal("the disconnected view was not published")
	}
	if republished.RawObservation != nil {
		t.Fatal("an error republication carried a raw observation")
	}
	if update.RawObservation == nil {
		t.Fatal("the first update carried no raw observation")
	}
	raw := *update.RawObservation
	requireValues(values(raw.Get()), "current", "allowed", "hidden")
	_, _, err = core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		profile := core.NewHarnessProfile(core.HarnessKindCodex, directory)
		profile.Models = []string{"allowed"}
		profile.LegacySubagents = nil
		config.Profiles["gateway"] = profile
		return struct{}{}, nil
	})
	requireNoError(t, err)
	cachedNow, err := profilecatalog.Observe(ctx, "gateway", "", raw, profilecatalog.ObservationCheckNoProbe)
	requireNoError(t, err)
	if !cachedNow {
		t.Fatal("the worker's observation was not cached")
	}
	cached, err := profilecatalog.Discover(ctx, "gateway", nil, false)
	requireNoError(t, err)
	var cachedModels []string
	for _, choice := range cached.Models {
		cachedModels = append(cachedModels, choice.Value)
	}
	requireValues(cachedModels, "current", "allowed", "hidden")
	pending, err := handle.EnqueueSubmit(ctx, "hidden-model", core.RelayCommandSetConfig{Key: "model", Value: "hidden"})
	requireNoError(t, err)
	_, err = pending.Wait(ctx)
	if err == nil || !strings.Contains(err.Error(), "gateway") || !strings.Contains(err.Error(), "models setting") {
		t.Fatalf("hidden model error = %v", err)
	}
	pending, err = handle.EnqueueSubmit(ctx, "hidden-model-alias", core.RelayCommandSetConfig{Key: "provider-model", Value: "hidden"})
	requireNoError(t, err)
	_, err = pending.Wait(ctx)
	if err == nil || !strings.Contains(err.Error(), "models setting") {
		t.Fatalf("hidden model alias error = %v", err)
	}
	config, err := core.ConfigLoad()
	requireNoError(t, err)
	state, err := store.LoadState()
	requireNoError(t, err)
	controller := &Controller{Config: config, State: state}
	record, ok := controller.State.Sessions.Get(core.LeasedRelaySession)
	if !ok {
		t.Fatal("the leased relay session is not in the state")
	}
	record.LastProfile = "gateway"
	controller.State.Sessions.Insert(core.LeasedRelaySession, record)
	profile := controller.Config.Profiles["gateway"]
	profile.Models = []string{"hidden"}
	// Disabling a profile for new sessions must not remove its live-session policy.
	profile.Enabled = false
	controller.Config.Profiles["gateway"] = profile
	manager.Control.UpdateModelPolicies(&controller.Config, &controller.State)
	// A sync already under way may still publish what it saw before the
	// edit; the edit must reach the next views, not necessarily the first.
	refiltered := false
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); {
		next := nextPolicyUpdate(t, manager.Updates)
		if slices.Equal(values(next.View.Snapshot.Operational.Get()), []string{"current", "hidden"}) {
			refiltered = true
			break
		}
	}
	if !refiltered {
		t.Fatal("the policy edit refilters the live session's models")
	}
	same, err := manager.Control.Session(ctx, core.LeasedRelaySession)
	requireNoError(t, err)
	if handle.Commands != same.Commands {
		t.Fatal("policy edits must retain the actor")
	}
	if handle.IsStopped() {
		t.Fatal("the actor stopped")
	}
	requireValues(values(handle.CurrentView().Snapshot.Operational.Get()), "current", "hidden")
}

// Rust: `next_policy_update`.
func nextPolicyUpdate(t *testing.T, updates *sessionruntime.SessionManagerUpdates) sessionruntime.SessionManagerUpdate {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		update, ok := updates.Recv(ctx)
		if !ok {
			t.Fatal("no session update with a ready native session arrived in 20 seconds")
		}
		if update.View.Snapshot != nil && update.View.Snapshot.Operational.Get().NativeSessionIsReady() {
			return update
		}
	}
}

// Hard-won: 0353d626b review: a daemon handoff lost worker-reported startup failures.
func TestHarnessFailuresPersistLegacyExpiryAndWorkerReports(t *testing.T) {
	const child = "MJ_TEST_REPORTED_HARNESS_FAILURE_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runInIsolatedSessionRuntimeChild(t, child)
		return
	}
	// Rust: `fail_if_the_actor_stalls`, on the real clock.
	stalled := time.AfterFunc(60*time.Second, func() {
		fmt.Fprintln(os.Stderr, "serialized readiness failure stalled")
		os.Exit(101)
	})
	defer stalled.Stop()
	installIsolatedWriter(t)
	home := t.TempDir()
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Profiles["codex"] = core.NewHarnessProfile(core.HarnessKindCodex, home)
		return struct{}{}, nil
	})
	requireNoError(t, err)
	for _, workerDeadline := range []bool{false, true} {
		harnessFailureReachesTheStore(t, core.SessionStateRunning, workerDeadline)
	}
	// #2255: an interrupted resume or an unfinished adoption leaves a live
	// worker under a Disconnected record. Its report settles the record; the
	// actor's clock for old workers does not.
	for _, workerDeadline := range []bool{true, false} {
		harnessFailureReachesTheStore(t, core.SessionStateDisconnected, workerDeadline)
	}
}

func harnessFailureReachesTheStore(t *testing.T, state core.SessionState, workerDeadline bool) {
	t.Helper()
	ctx := context.Background()
	sessionruntime.RegisterLeasedRelaySession()
	seeded, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
	requireNoError(t, err)
	seeded.State = state
	requireNoError(t, store.SaveSession(seeded))
	relayRoot := sessionruntime.RelayRootForTest(t)
	if workerDeadline {
		failureBytes, err := core.SerdeJSON(core.HarnessPreparationFailed{
			Step:  "session-open",
			Error: "create ACP session: Your access token could not be refreshed",
			AtMs:  1,
		})
		requireNoError(t, err)
		requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "preparation.json"), failureBytes, 0o666))
	} else {
		requireNoError(t, os.WriteFile(
			filepath.Join(relayRoot, "memory-sync-protocol"),
			[]byte(fmt.Sprint(core.RelayWorkerStartupDeadlineProtocol-1)),
			0o666,
		))
	}
	commands, commandsRx := async.NewMpsc[sessionruntime.ActorCommand](4)
	releases := async.NewUnbounded[sessionruntime.ReturnedConnection]()
	retirement, retirementRx := async.NewWatch(false)
	viewTx := async.NewWatchCell(client.ManagedSessionView{})
	views := viewTx.Reader()
	updates, _ := sessionruntime.CoalescedUpdateChannel()
	type attemptRecord struct{ attempt, syncs int }
	attempts := make(chan attemptRecord, 16)
	var attemptNumber atomic.Int64
	release := make(chan struct{}, 1)
	requestLog := filepath.Join(relayRoot, core.RelayRequestLog)
	countSyncs := func() (int, error) {
		log, err := os.ReadFile(requestLog)
		return strings.Count("\n"+string(log), "\nattach\n"), err
	}
	if !updates.HarnessFailure.Set(func(ctx context.Context, id string, failure sessionruntime.HarnessStartupFailure) (bool, error) {
		attempt := int(attemptNumber.Add(1) - 1)
		syncs, err := countSyncs()
		if err != nil {
			// Rust unwraps; t.Fatal is not allowed off the test goroutine.
			t.Errorf("read the relay request log: %v", err)
			return false, err
		}
		attempts <- attemptRecord{attempt, syncs}
		switch attempt {
		case 0:
			return false, nil // A lifecycle/revision guard rejected the write.
		case 1:
			return false, errors.New("injected store write failure")
		case 2:
			select {
			case <-release:
			case <-ctx.Done():
				return false, ctx.Err()
			}
		default:
			return false, errors.New("an accepted write must not be applied again")
		}
		controller, err := ControllerLoad()
		if err != nil {
			return false, err
		}
		applied, err := controller.FailUnreadySession(id, failure.CauseText(), failure.ObservedState, failure.ObservedUpdatedAt)
		if err != nil {
			return false, fmt.Errorf("apply test readiness failure: %w", err)
		}
		return applied, nil
	}) {
		t.Fatal("the harness failure handler was already set")
	}
	actorTarget := sessionruntime.LeasedRelayTarget(relayRoot)
	_, recoveryRx := async.NewWatch(actorTarget.WorkerRecovery)
	actorContext, stop := context.WithCancel(ctx)
	actorDone := make(chan struct{})
	t.Cleanup(func() {
		stop()
		<-actorDone
	})
	go func() {
		defer close(actorDone)
		sessionruntime.RunSessionActor(actorContext, actorTarget, commandsRx, releases, retirementRx, viewTx, updates, recoveryRx)
	}()
	_, err = views.WaitFor(ctx, func(view client.ManagedSessionView) bool { return view.Connected && view.Snapshot != nil })
	requireNoError(t, err)
	if !workerDeadline {
		// Rust advances tokio's paused clock past the legacy startup allowance.
		restore := sessionruntime.AdvanceActorClockForTest(sessionruntime.HarnessReadinessTimeout + time.Second)
		defer restore()
	}
	if state == core.SessionStateDisconnected && !workerDeadline {
		// The clock has run out, so each of these later syncs finds the
		// startup deadline passed.
		before, err := countSyncs()
		requireNoError(t, err)
		for syncs := before; syncs < before+4; {
			select {
			case attempt := <-attempts:
				t.Fatalf("the actor clock tried to settle a Disconnected record: %+v", attempt)
			case <-time.After(10 * time.Millisecond):
			}
			syncs, err = countSyncs()
			requireNoError(t, err)
		}
		record, err := store.LoadSessionRecord(core.LeasedRelaySession)
		requireNoError(t, err)
		if record == nil || record.State != core.SessionStateDisconnected {
			t.Fatalf("session = %#v, want disconnected", record)
		}
		return
	}
	previousSyncs := 0
	for expected := range 3 {
		got := <-attempts
		if got.attempt != expected {
			t.Fatalf("attempt = %d, want %d", got.attempt, expected)
		}
		if got.syncs <= previousSyncs {
			t.Fatalf("a retry requires a later successful worker sync: %d syncs after %d", got.syncs, previousSyncs)
		}
		previousSyncs = got.syncs
	}
	// The third handler is waiting just before its store write. A new view
	// cannot be observed or overtake that decision inside the actor loop.
	reply, response := async.NewOneshot[error]()
	requireNoError(t, commands.Send(ctx, sessionruntime.ActorCommandSync{Reply: reply}))
	runtime.Gosched()
	if _, pending, _ := response.TryRecv(); !pending {
		t.Fatal("a sync completed while the readiness failure write was undecided")
	}
	record, err := store.LoadSessionRecord(core.LeasedRelaySession)
	requireNoError(t, err)
	if record == nil || record.State != state {
		t.Fatalf("session = %#v, want %s", record, state)
	}
	release <- struct{}{}
	syncErr, err := response.Recv(ctx)
	requireNoError(t, err)
	requireNoError(t, syncErr)
	record, err = store.LoadSessionRecord(core.LeasedRelaySession)
	requireNoError(t, err)
	if record == nil || record.State != core.SessionStateError {
		t.Fatalf("session = %#v, want error", record)
	}
	if record.LastError == nil {
		t.Fatal("the failed session has no error text")
	}
	text := *record.LastError
	if !workerDeadline && !strings.Contains(text, "did not observe a usable harness") {
		t.Fatalf("error = %q", text)
	}
	if workerDeadline {
		if !strings.Contains(text, "resume the session") {
			t.Fatalf("error = %q", text)
		}
		if !strings.Contains(text, "mj login --profile codex") {
			t.Fatalf("error = %q", text)
		}
		if !strings.Contains(text, "OPENAI_API_KEY") {
			t.Fatalf("error = %q", text)
		}
		if !strings.HasSuffix(text, "Your access token could not be refreshed") {
			t.Fatalf("error = %q", text)
		}
	}
	retirement.SendReplace(true)
	<-actorDone
	select {
	case extra := <-attempts:
		t.Fatalf("only the accepted write completes this wait, got attempt %d", extra.attempt)
	default:
	}
}

// A resume repair replaces a worker whose harness failed, so observing that
// failure must not fail the session: that would also settle its mail.
func TestObservingAFailedHarnessLeavesTheRecordToTheCaller(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_OBSERVED_HARNESS_FAILURE_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runInIsolatedSessionRuntimeChild(t, child)
		return
	}
	installIsolatedWriter(t)
	sessionruntime.RegisterLeasedRelaySession()
	for _, observed := range []core.SessionState{core.SessionStateDisconnected, core.SessionStateRunning} {
		t.Run(string(observed), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			relayRoot := filepath.Join(sessionruntime.RelayRootForTest(t), core.LeasedRelaySession)
			requireNoError(t, os.Mkdir(relayRoot, 0o777))
			failed, err := core.SerdeJSON(core.HarnessPreparationFailed{Step: "prepare", Error: "broken harness", AtMs: 1})
			requireNoError(t, err)
			requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "preparation.json"), failed, 0o666))
			before, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
			requireNoError(t, err)
			before.State = observed
			before.Target = core.TargetLocatorLocalBare{WorkerRoot: relayRoot}
			requireNoError(t, store.SaveSession(before))
			before, err = store.ReadDurableSessionRecord(core.LeasedRelaySession)
			requireNoError(t, err)
			controller, err := ControllerLoad()
			requireNoError(t, err)
			target := sessionruntime.LeasedRelayTarget(relayRoot)
			backend := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: relayRoot}
			owner, err := store.WorkerTestPermit(ctx, core.LeasedRelaySession, "test failed harness observation")
			requireNoError(t, err)
			if owner == nil {
				t.Fatal("the test gate refused a worker permit")
			}
			defer owner.Release()
			connection, err := controller.observeStartedWorker(owner.Scope(ctx), core.LeasedRelaySession, core.ProcessExecutor{}, installedWorkerRestart{
				Backend:    &backend,
				WorkerRoot: relayRoot,
				Reconnect:  &target.Spec,
				Prepared:   true,
				Messages:   &restartForCheckpoint,
			})
			if err == nil {
				connection.Close()
			}
			var failure sessiontypes.HarnessPreparationFailure
			if !errors.As(err, &failure) {
				t.Fatalf("observing a failed harness returned %v", err)
			}
			after, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
			requireNoError(t, err)
			if after.State != observed || after.LastError != nil || after.UpdatedAt != before.UpdatedAt {
				t.Fatalf("the observation changed the record: %v %v", after.State, after.LastError)
			}
		})
	}
}

// A Resume repairs a live worker whose harness preparation failed by
// restarting it, so a held account is refused before the repair says it
// restarts the worker.
func TestRepairRefusesToRestartAFailedHarnessOnAHeldAccount(t *testing.T) {
	skipLocalBareOnWindows(t)
	const child = "MJ_TEST_HELD_FAILED_HARNESS_CHILD"
	if _, inChild := os.LookupEnv(child); !inChild {
		runInIsolatedSessionRuntimeChild(t, child)
		return
	}
	installIsolatedWriter(t)
	sessionruntime.RegisterLeasedRelaySession()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	relayRoot := filepath.Join(sessionruntime.RelayRootForTest(t), core.LeasedRelaySession)
	requireNoError(t, os.Mkdir(relayRoot, 0o777))
	failed, err := core.SerdeJSON(core.HarnessPreparationFailed{Step: "prepare", Error: "broken harness", AtMs: 1})
	requireNoError(t, err)
	requireNoError(t, os.WriteFile(filepath.Join(relayRoot, "preparation.json"), failed, 0o666))
	// The retained worker is alive and serves the leased relay.
	spec := sessionruntime.LeasedRelayTarget(relayRoot).Spec
	proxy := ""
	for name, value := range spec.Env {
		proxy += name + "=" + ShellLiteral(value) + " "
	}
	proxy += ShellLiteral(spec.Program)
	for _, argument := range spec.Args {
		proxy += " " + ShellLiteral(argument)
	}
	core.InstallScriptOnlyFake(relayRoot, "hel", "#!/bin/sh\nif [ \"$2\" = liveness ]; then if [ \"$3\" != --help ]; then printf 'alive\\n'; fi; exit 0; fi\n"+proxy+"\n")
	session, err := store.ReadDurableSessionRecord(core.LeasedRelaySession)
	requireNoError(t, err)
	session.State = core.SessionStateError
	session.Target = core.TargetLocatorLocalBare{WorkerRoot: relayRoot}
	requireNoError(t, store.SaveSession(session))
	controller, err := ControllerLoad()
	requireNoError(t, err)
	owner, err := store.WorkerTestPermit(ctx, core.LeasedRelaySession, "test held failed harness repair")
	requireNoError(t, err)
	if owner == nil {
		t.Fatal("the test gate refused a worker permit")
	}
	defer owner.Release()
	var notices []string
	executor := &ctlTestExecutor{
		execute: core.ProcessExecutor{}.Execute,
		notice:  func(notice string) { notices = append(notices, notice) },
	}
	holds := AccountHolds(func(profileID string) (l10n.Message, bool) {
		return l10n.Msg("run `mj quota --profile %s`", profileID), profileID == session.LastProfile
	})
	_, err = controller.repairExistingEnvironment(owner.Scope(ctx), core.LeasedRelaySession, retainedWorkerLive{}, resumeRepair{}, executor, LifecycleWorker{}, holds)
	if !isAccountHold(err) || slices.ContainsFunc(notices, func(notice string) bool { return strings.Contains(notice, "Restarting that worker") }) {
		t.Fatalf("repair of a failed harness on a held account: %v, notices %q", err, notices)
	}
}
