// Port of the inline test modules of mj-daemon/src/daemon/auto_afk.rs
// (dmn-t): `tests` and `store_tests`.

package daemon

import (
	"context"
	"database/sql"
	"math"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// autoAfkTestsModule is `module_path!()` of the `tests` module of auto_afk.rs.
const autoAfkTestsModule = "mj_daemon::daemon::auto_afk::tests"

// autoAfkStoreTestsModule is `module_path!()` of its `store_tests` module.
const autoAfkStoreTestsModule = "mj_daemon::daemon::auto_afk::store_tests"

// goroutineBlockedOnMutex reports whether a goroutine whose stack names
// frame is waiting for a mutex. Rust's `yield_now` runs every ready task on
// the test's single-threaded runtime until it blocks, which is what these
// tests rely on to queue a task behind the coordinator; no Go goroutine can be
// asked whether it has queued, but the runtime says which goroutines wait for
// a mutex.
func goroutineBlockedOnMutex(frame string) bool {
	buffer := make([]byte, 1<<20)
	for {
		written := runtime.Stack(buffer, true)
		if written < len(buffer) {
			buffer = buffer[:written]
			break
		}
		buffer = make([]byte, 2*len(buffer))
	}
	for _, goroutine := range strings.Split(string(buffer), "\n\n") {
		header, _, _ := strings.Cut(goroutine, "\n")
		locking := strings.Contains(header, "[sync.Mutex.Lock") || strings.Contains(header, "[sync.RWMutex.RLock")
		if locking && strings.Contains(goroutine, frame) {
			return true
		}
	}
	return false
}

// awaitBlockedOnMutex waits until goroutineBlockedOnMutex(frame) holds.
func awaitBlockedOnMutex(t *testing.T, frame string) {
	t.Helper()
	// The bound counts looks, not time: inside a synctest bubble the clock
	// does not run while this goroutine does.
	for range 200_000 {
		if goroutineBlockedOnMutex(frame) {
			return
		}
		runtime.Gosched()
	}
	t.Fatalf("no goroutine of %s ever waited for the coordinator", frame)
}

func TestAutoAfkActivityOverTransportInvalidatesQueuedExpiryWithoutPublication(t *testing.T) {
	if !isolatedTestStore(t, autoAfkTestsModule) {
		return
	}
	state := testRuntimeState(t)
	clock := state.configMutation.Lock()
	state.configureInactivity(clock, 1)
	expired := time.Now().Add(-60 * time.Second)
	clock.lastActivity = &expired
	state.configMutation.Unlock()
	revision := state.revisions.current()
	api := startTestDashboardHTTPAPI(t, state)
	// Rust shares one token between the server and the expiry; here the
	// test's token is cancelled with the server at the end, and the expiry
	// never sees it cancelled before.
	cancellation, cancel := context.WithCancel(t.Context())
	defer cancel()
	awayNow := func() bool {
		return withOwner(state, func(owner *runtimeStateOwner) bool { return owner.controller().State.OperatorPresence.Away })
	}
	for range 2 {
		if err := api.HTTP.RecordOperatorActivity(t.Context()); err != nil {
			t.Fatalf("record operator activity: %v", err)
		}
		// The expired timer captured before this accepted request cannot commit.
		if err := state.expireInactivity(t.Context(), cancellation); err != nil {
			t.Fatalf("expire inactivity: %v", err)
		}
		if awayNow() {
			t.Fatal("a stale expiry set the operator away")
		}
		if got := state.revisions.current(); got != revision {
			t.Fatalf("revision = %d, want %d", got, revision)
		}
	}
	clock = state.configMutation.Lock()
	expired = time.Now().Add(-60 * time.Second)
	clock.lastActivity = &expired
	activityDone := make(chan struct{})
	go func() {
		defer close(activityDone)
		state.RecordOperatorActivity(t.Context())
	}()
	awaitBlockedOnMutex(t, "RecordOperatorActivity")
	staleResult := make(chan error, 1)
	go func() { staleResult <- state.expireInactivity(t.Context(), cancellation) }()
	awaitBlockedOnMutex(t, "lockUnlessDone")
	state.configMutation.Unlock()
	select {
	case <-activityDone:
	case <-time.After(30 * time.Second):
		t.Fatal("the activity never finished")
	}
	select {
	case err := <-staleResult:
		if err != nil {
			t.Fatalf("the stale expiry failed: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the stale expiry never finished")
	}
	if got := state.revisions.current(); got != revision {
		t.Fatalf("revision = %d, want %d", got, revision)
	}
	if awayNow() {
		t.Fatal("a stale expiry set the operator away")
	}
	cancel()
	api.Stop(t)
}

func TestAutoAfkTimerCancelsWhileConfigOwnerIsBusy(t *testing.T) {
	isolateTestStore(t)
	synctest.Test(t, func(t *testing.T) {
		state := bubbleRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
		cancellation, cancel := context.WithCancel(t.Context())
		defer cancel()
		clock := state.configMutation.Lock()
		state.configureInactivity(clock, math.MaxUint32)
		state.configMutation.Unlock()
		timer := spawn(state, cancellation)
		synctest.Wait()
		select {
		case <-timer.Done():
			t.Fatal("the maximum setting can be scheduled")
		default:
		}
		clock = state.configMutation.Lock()
		state.configureInactivity(clock, 1)
		awaitBlockedOnMutex(t, "lockUnlessDone")
		cancel()
		result, err := timer.Join(t.Context())
		if err != nil {
			t.Fatalf("join the timer: %v", err)
		}
		if result.Err != nil {
			t.Fatalf("the timer ended with an error: %v", result.Err)
		}
		state.configMutation.Unlock()
	})
}

// The test's SQLite contention is a held write lane here. Rust holds the file's
// write lock with `BEGIN IMMEDIATE` on a second connection and advances its
// paused clock while the return waits behind it. SQLite's busy handler sleeps
// on the bubble's clock, which would run out its five seconds before the
// test's twenty pass, so the writer's own lane is what the return waits for.
func TestAutoAfkExpiryReturnReconfigureAndRestartPreserveDurablePresence(t *testing.T) {
	const child = "MJ_AUTO_AFK_STORE_CHILD"
	if os.Getenv(child) == "" {
		runIsolatedChild(t, targets.NewIsolatedTest(targets.TestName(autoAfkStoreTestsModule, t.Name())).
			Env(child, "1").
			IsolatedStore(t.TempDir()))
		return
	}
	synctest.Test(t, func(t *testing.T) {
		// The writer's replies travel on channels of the bubble, so it is
		// installed in it.
		writer := store.InstallIsolatedTestWriter()
		t.Cleanup(func() {
			if err := writer.Shutdown(); err != nil {
				t.Errorf("shut the isolated writer down: %v", err)
			}
		})
		newState := func() *RuntimeState {
			state := bubbleRuntimeState(t, controller.Controller{Config: core.DefaultConfig(), State: core.NewStateState()})
			committed, err := store.SubscribeCommittedState()
			if err != nil {
				t.Fatal(err)
			}
			state.committed = committed
			return state
		}
		state := newState()
		ctx := t.Context()
		cancellation, cancel := context.WithCancel(ctx)
		defer cancel()
		configure := func(state *RuntimeState, minutes uint32) {
			clock := state.configMutation.Lock()
			state.configureInactivity(clock, minutes)
			state.configMutation.Unlock()
		}
		lastActivity := func(state *RuntimeState) *time.Time {
			clock := state.configMutation.Lock()
			defer state.configMutation.Unlock()
			if clock.lastActivity == nil {
				return nil
			}
			copied := *clock.lastActivity
			return &copied
		}
		away := func(state *RuntimeState) bool {
			return withOwner(state, func(owner *runtimeStateOwner) bool { return owner.controller().State.OperatorPresence.Away })
		}
		expire := func() {
			t.Helper()
			if err := state.expireInactivity(ctx, cancellation); err != nil {
				t.Fatalf("expire inactivity: %v", err)
			}
		}

		configure(state, 1)
		time.Sleep(59 * time.Second)
		state.RecordOperatorActivity(ctx)
		time.Sleep(59 * time.Second)
		expire()
		subscription, err := store.SubscribeCommittedState()
		if err != nil {
			t.Fatal(err)
		}
		if published := subscription.Borrow(); published.State == nil || published.State.State.OperatorPresence.Away {
			t.Fatalf("the committed state is away or missing before the window ends: %+v", published)
		}
		timerContext, timerCancel := context.WithCancel(ctx)
		revisions := state.Revisions()
		timer := spawn(state, timerContext)
		synctest.Wait()
		time.Sleep(time.Second)
		if err := revisions.Changed(ctx); err != nil {
			t.Fatalf("the timer published nothing: %v", err)
		}
		if !away(state) {
			t.Fatal("the timer did not set the operator away")
		}
		timerCancel()
		if result, err := timer.Join(ctx); err != nil || result.Err != nil {
			t.Fatalf("the timer ended with %v, %v", result.Err, err)
		}
		state.RecordOperatorActivity(ctx)
		if !away(state) {
			t.Fatal("activity never dismisses AFK")
		}

		raw, err := sql.Open("sqlite", "file:"+store.DatabasePath()+"?mode=rw&_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := raw.Close(); err != nil {
				t.Errorf("close the store database: %v", err)
			}
		}()
		if _, err := raw.Exec("CREATE TRIGGER reject_afk_return BEFORE UPDATE ON operator_away BEGIN SELECT RAISE(ABORT, 'test commit failure'); END;"); err != nil {
			t.Fatal(err)
		}
		beforeFailure := lastActivity(state)
		if err := state.SetOperatorAway(ctx, false); err == nil {
			t.Fatal("a return whose commit failed reported success")
		}
		if got := lastActivity(state); !reflect.DeepEqual(got, beforeFailure) {
			t.Fatalf("a failed return moved the clock: %v, was %v", got, beforeFailure)
		}
		if _, err := raw.Exec("DROP TRIGGER reject_afk_return"); err != nil {
			t.Fatal(err)
		}
		held := make(chan struct{})
		releaseLane := make(chan struct{})
		holding := make(chan error, 1)
		go func() {
			_, err := store.DatabaseWriterExecute(writer.Writer(), "test hold of the write lane", func(*store.Connection) (struct{}, error) {
				close(held)
				<-releaseLane
				return struct{}{}, nil
			})
			holding <- err
		}()
		<-held
		returning := make(chan error, 1)
		go func() { returning <- state.SetOperatorAway(ctx, false) }()
		// The return owns the coordinator while the write waits behind another writer.
		for {
			synctest.Wait()
			if _, locked := state.configMutation.TryLock(); !locked {
				break
			}
			state.configMutation.Unlock()
			runtime.Gosched()
		}
		time.Sleep(20 * time.Second)
		close(releaseLane)
		if err := <-holding; err != nil {
			t.Fatalf("hold the write lane: %v", err)
		}
		if err := <-returning; err != nil {
			t.Fatalf("the return failed: %v", err)
		}
		if got := lastActivity(state); got == nil || !got.Equal(time.Now()) {
			t.Fatalf("last activity = %v, want now (%v)", got, time.Now())
		}
		time.Sleep(59 * time.Second)
		expire()
		if away(state) {
			t.Fatal("the operator is away before the window ended")
		}
		configure(state, 2)
		time.Sleep(119 * time.Second)
		expire()
		if away(state) {
			t.Fatal("the operator is away before the longer window ended")
		}
		configure(state, 0)
		time.Sleep(600 * time.Second)
		expire()
		if away(state) {
			t.Fatal("a disabled timer set the operator away")
		}
		if err := state.SetOperatorAway(ctx, true); err != nil {
			t.Fatalf("set the operator away: %v", err)
		}
		restarted := newState()
		if !away(restarted) {
			t.Fatal("a restarted daemon lost the operator's presence")
		}
		configure(restarted, 1)
		if got := lastActivity(restarted); got == nil || !got.Equal(time.Now()) {
			t.Fatalf("a restarted daemon's clock = %v, want now (%v)", got, time.Now())
		}
	})
}
