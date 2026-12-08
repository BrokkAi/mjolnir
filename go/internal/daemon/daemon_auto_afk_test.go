// Port of the inline test modules of mj-daemon/src/daemon/auto_afk.rs
// (dmn-t): `tests` and `store_tests`.

package daemon

import (
	"context"
	"math"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// autoAfkTestsModule is `module_path!()` of the `tests` module of auto_afk.rs.
const autoAfkTestsModule = "mj_daemon::daemon::auto_afk::tests"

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
		if strings.Contains(header, "[sync.Mutex.Lock") && strings.Contains(goroutine, frame) {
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
