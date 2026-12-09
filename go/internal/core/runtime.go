// Port of mj-core/src/runtime.rs.

// Runtime shutdown coordination for blocking work that awaits other work.
//
// In the Rust build, a `spawn_blocking` thread running `Handle::block_on`
// sits outside the tokio scheduler's shutdown ordering and keeps polling
// timers while the driver disappears. Go has no timer driver to outlive, but
// the shutdown contract stays: every guarded BlockOn registers here, and
// shutdown cancels those calls (through their context) and waits up to a
// grace period for them to return before the process leaves.
//
// The tokio task helpers become goroutine helpers: Spawn and SpawnBlocking
// start a goroutine and return a JoinHandle that reports a panic as an error
// instead of dropping it. The channels (async.WatchCell, async.Unbounded) live
// in package async.

package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// BlockingWork says how to treat blocking work that is not guarded by
// BlockOn.
//
//sumtype:decl
type BlockingWork interface{ isBlockingWork() }

// BlockingWorkAwait waits for the blocking work to finish (a plain runtime
// drop).
type BlockingWorkAwait struct{}

// BlockingWorkAbandon leaves the remaining blocking work behind
// (`shutdown_background`).
type BlockingWorkAbandon struct{}

// BlockingWorkAwaitFor waits up to Limit for the blocking work, then leaves
// what is still running behind (`shutdown_timeout`). The returned report says
// whether anything was left, so the caller can name it.
type BlockingWorkAwaitFor struct{ Limit time.Duration }

func (BlockingWorkAwait) isBlockingWork()    {}
func (BlockingWorkAbandon) isBlockingWork()  {}
func (BlockingWorkAwaitFor) isBlockingWork() {}

// ShutdownReport is what a runtime shutdown could not finish.
type ShutdownReport struct {
	// AwaitsLeft is the guarded BlockOn calls still running when the grace
	// ran out.
	AwaitsLeft int
	// BlockingLeft is whether BlockingWorkAwaitFor ran out of time with
	// blocking work still running.
	BlockingLeft bool
}

// ShutdownState tracks the shutdown signal and the guarded BlockOn calls in
// flight.
type ShutdownState struct {
	signalled  atomic.Bool
	notifyOnce sync.Once
	// notify is closed when shutdown is signalled.
	notify chan struct{}
	mu     sync.Mutex
	// inFlight counts guarded BlockOn calls; drained is closed and replaced
	// whenever it returns to zero.
	inFlight int
	drained  chan struct{}
}

// NewShutdownState is a state with no shutdown signalled and nothing in
// flight.
func NewShutdownState() *ShutdownState {
	return &ShutdownState{notify: make(chan struct{}), drained: make(chan struct{})}
}

// runtimeShutdown is the process's one shutdown state (Rust's SHUTDOWN).
var runtimeShutdown atomic.Pointer[ShutdownState]

func init() { runtimeShutdown.Store(NewShutdownState()) }

// UseShutdownStateForTest makes state the process's shutdown state until the
// returned function puts the previous one back. A test that runs lifecycle
// work in a `testing/synctest` bubble installs a state it created inside the
// bubble: a goroutine waiting on the process's own state, whose channel is
// created outside every bubble, is never durably blocked, so the bubble's
// clock would stop while that work runs. Rust's paused tokio clock has no
// such boundary. It is compiled unconditionally because the daemon package's
// tests need it, as `store.InstallIsolatedTestWriter` is.
func UseShutdownStateForTest(state *ShutdownState) (restore func()) {
	previous := runtimeShutdown.Swap(state)
	return func() { runtimeShutdown.Store(previous) }
}

// signalledChan is closed once shutdown has been signalled, whether before
// or after the caller starts waiting.
func (s *ShutdownState) signalledChan() <-chan struct{} { return s.notify }

// errRuntimeShuttingDown is the error of a BlockOn that shutdown cancelled
// or refused.
var errRuntimeShuttingDown = errors.New("runtime is shutting down")

// IsRuntimeShuttingDown reports whether err is the error of a BlockOn, a
// spawned off-worker task or blocking work that shutdown cancelled or
// refused.
func IsRuntimeShuttingDown(err error) bool {
	return errors.Is(err, errRuntimeShuttingDown)
}

// BlockOnWith runs future to completion from blocking work, treating runtime
// shutdown as a cancellation: future's context is cancelled when shutdown is
// signalled, and the call then fails with "runtime is shutting down".
// (Rust's ShutdownState::block_on_with; Go methods cannot be generic.)
func BlockOnWith[T any](s *ShutdownState, future func(ctx context.Context) T) (T, error) {
	guard, ok := s.tryRegister()
	if !ok {
		var zero T
		return zero, errRuntimeShuttingDown
	}
	return blockOnRegistered(s, guard, future)
}

// tryRegister registers an in-flight guarded BlockOn before handing work to
// another goroutine. false once shutdown has begun, so callers never launch
// work after the drain wait has passed.
func (s *ShutdownState) tryRegister() (inFlightGuard, bool) {
	if s.signalled.Load() {
		return inFlightGuard{}, false
	}
	guard := registerInFlight(s)
	// Re-check after registering: a shutdown that started in between has
	// already passed the drain wait, so it must not be given work to wait
	// for.
	if s.signalled.Load() {
		guard.release()
		return inFlightGuard{}, false
	}
	return guard, true
}

// blockOnRegistered drives future under an already-registered shutdown
// guard, releasing it when the call returns.
func blockOnRegistered[T any](s *ShutdownState, guard inFlightGuard, future func(ctx context.Context) T) (T, error) {
	var zero T
	defer guard.release()
	if s.signalled.Load() {
		return zero, errRuntimeShuttingDown
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type outcome struct {
		value     T
		recovered any
	}
	done := make(chan outcome, 1)
	go func() {
		var result outcome
		defer func() {
			result.recovered = recover()
			done <- result
		}()
		result.value = future(ctx)
	}()
	// Shutdown wins a tie, as Rust's biased select does.
	select {
	case <-s.signalledChan():
		return zero, errRuntimeShuttingDown
	default:
	}
	select {
	case <-s.signalledChan():
		return zero, errRuntimeShuttingDown
	case result := <-done:
		if result.recovered != nil {
			panic(result.recovered)
		}
		return result.value, nil
	}
}

// ShutdownWith signals shutdown, waits up to grace for guarded BlockOn calls
// to return, then shuts runtime down as work says.
func (s *ShutdownState) ShutdownWith(runtime *Runtime, work BlockingWork, grace time.Duration) ShutdownReport {
	var report ShutdownReport
	s.signalled.Store(true)
	s.notifyOnce.Do(func() { close(s.notify) })
	deadline := time.Now().Add(grace)
	for {
		s.mu.Lock()
		inFlight, drained := s.inFlight, s.drained
		s.mu.Unlock()
		if inFlight == 0 {
			break
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			slog.Warn("shutting the runtime down with blocking awaits still running", "in_flight", inFlight)
			break
		}
		timer := time.NewTimer(remaining)
		select {
		case <-drained:
			timer.Stop()
		case <-timer.C:
		}
	}
	s.mu.Lock()
	report.AwaitsLeft = s.inFlight
	s.mu.Unlock()
	// The runtime shuts down here, as Rust's runtime drop does: from now on
	// no blocking work starts, so the count waited on below can only fall.
	runtime.closeBlocking()
	switch work := work.(type) {
	case BlockingWorkAwait:
		runtime.blocking.Wait()
	case BlockingWorkAbandon:
	case BlockingWorkAwaitFor:
		finished := make(chan struct{})
		go func() {
			runtime.blocking.Wait()
			close(finished)
		}()
		timer := time.NewTimer(work.Limit)
		select {
		case <-finished:
			timer.Stop()
		case <-timer.C:
			// A wait that used the whole limit left work running.
			report.BlockingLeft = true
		}
	}
	return report
}

// inFlightGuard holds one registration of a guarded BlockOn call.
type inFlightGuard struct {
	state *ShutdownState
}

func registerInFlight(state *ShutdownState) inFlightGuard {
	state.mu.Lock()
	state.inFlight++
	state.mu.Unlock()
	return inFlightGuard{state: state}
}

// release is the guard's Drop.
func (g inFlightGuard) release() {
	g.state.mu.Lock()
	defer g.state.mu.Unlock()
	g.state.inFlight--
	if g.state.inFlight == 0 {
		close(g.state.drained)
		g.state.drained = make(chan struct{})
	}
}

// BlockOn runs future from blocking work, with runtime shutdown as a
// cancellation. Errors with "runtime is shutting down" when the process has
// begun shutting its runtime down before or while the future runs.
func BlockOn[T any](future func(ctx context.Context) T) (T, error) {
	return BlockOnWith(runtimeShutdown.Load(), future)
}

// Runtime stands in for the tokio runtime Rust shuts down: it owns the
// blocking work started through SpawnBlocking, so shutdown can wait for it,
// leave it, or wait a bounded time.
//
// The runtime alone decides, under mu, whether blocking work may start, as
// tokio's blocking pool does under its lock: once shutdown has closed it,
// new work is refused, as tokio cancels a spawn_blocking task scheduled
// after its shutdown began. Unlike a tokio task, a goroutine is not
// cancelled when the runtime shuts down, so one that outlived its owner can
// hand over blocking work at any moment. Admitting that work would add to
// blocking while shutdown waits on it, which sync.WaitGroup forbids: the
// daemon panicked on exit when a capacity probe did so (#1902).
type Runtime struct {
	mu sync.Mutex
	// closed is set when the runtime shuts down; blocking is never added to
	// after.
	closed   bool
	blocking sync.WaitGroup
}

func NewRuntime() *Runtime { return &Runtime{} }

// admitBlocking counts one more piece of blocking work, or refuses it once
// shutdown has closed the runtime.
func (r *Runtime) admitBlocking() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false
	}
	r.blocking.Add(1)
	return true
}

// closeBlocking refuses all blocking work from now on.
func (r *Runtime) closeBlocking() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}

// currentRuntime is the runtime Spawn and SpawnBlocking hand work to (Rust's
// Handle::current()).
var currentRuntime = NewRuntime()

// CurrentRuntime is the process's runtime, which the process's main shuts
// down with Shutdown.
func CurrentRuntime() *Runtime { return currentRuntime }

// OffAsyncWorker runs blocking work, such as waiting for a child process,
// without holding an async worker. Goroutines never hold a scheduler thread
// while they block in a system call, so in Go the work simply runs.
func OffAsyncWorker[R any](work func() R) R { return work() }

// SpawnOffAsyncWorkers runs future, whose synchronous waits must not hold an
// async worker, on its own goroutine through BlockOn, outside the blocking
// work the runtime owns (Rust: a dedicated `mj-off-worker` thread outside
// Tokio's bounded blocking pool, #1640). The shutdown guard is registered
// before the goroutine starts. The result is an error when the runtime
// begins shutting down before the future finishes.
func SpawnOffAsyncWorkers[T any](future func(ctx context.Context) T) *JoinHandle[T] {
	return spawnOffAsyncWorkersWith(runtimeShutdown.Load(), future)
}

func spawnOffAsyncWorkersWith[T any](s *ShutdownState, future func(ctx context.Context) T) *JoinHandle[T] {
	guard, ok := s.tryRegister()
	if !ok {
		return Spawn(func() T { panic(joinError{err: errRuntimeShuttingDown}) })
	}
	return Spawn(func() T {
		value, err := blockOnRegistered(s, guard, future)
		if err != nil {
			panic(joinError{err: err})
		}
		return value
	})
}

// Spawn starts a task, as `tokio::spawn` does.
func Spawn[T any](future func() T) *JoinHandle[T] {
	handle := newJoinHandle[T]()
	go handle.run(future)
	return handle
}

// SpawnBlocking runs blocking work on the current runtime, as
// `tokio::task::spawn_blocking` does, refusing it as SpawnBlockingOn does.
func SpawnBlocking[T any](work func() T) *JoinHandle[T] {
	return SpawnBlockingOn(currentRuntime, work)
}

// blockingOwnerKey carries the tracker TrackBlockingWork installs (Rust's
// task-local BLOCKING_OWNER; Go has no task-locals, so the owner travels in
// the context).
type blockingOwnerKey struct{}

// BlockingWorkTracker counts running blocking work (Rust: a TaskTracker,
// whose tokens Add and Done stand for). *sync.WaitGroup is one.
type BlockingWorkTracker interface {
	Add(delta int)
	Done()
}

// TrackBlockingWork runs future so that every closure it hands to
// SpawnBlockingIn with the context it was given is counted by tracker until
// the closure returns.
//
// A goroutine blocked in a system call cannot be stopped from outside, and
// abandoning the future that awaited it detaches it. An owner that cancels
// future waits on tracker, so nothing the future started is still running
// when the owner reports it stopped. Tasks the future spawns are their own
// owners and are not counted.
func TrackBlockingWork[T any](ctx context.Context, tracker BlockingWorkTracker, future func(ctx context.Context) T) T {
	return future(context.WithValue(ctx, blockingOwnerKey{}, tracker))
}

// SpawnBlockingIn is SpawnBlocking for work started under ctx: inside
// TrackBlockingWork the work is counted by that tracker until it returns.
func SpawnBlockingIn[T any](ctx context.Context, work func() T) *JoinHandle[T] {
	owner, _ := ctx.Value(blockingOwnerKey{}).(BlockingWorkTracker)
	return spawnBlockingOn(currentRuntime, owner, work)
}

// SpawnBlockingOn runs blocking work owned by runtime (Rust's
// `runtime.spawn_blocking`). Once runtime has begun shutting down the work
// does not start, and the handle reports "runtime is shutting down".
func SpawnBlockingOn[T any](runtime *Runtime, work func() T) *JoinHandle[T] {
	return spawnBlockingOn(runtime, nil, work)
}

// spawnBlockingOn is SpawnBlockingOn with the work also counted by owner,
// when there is one, from before it starts until it returns. Work the
// runtime refuses never runs, so owner never counts it.
func spawnBlockingOn[T any](runtime *Runtime, owner BlockingWorkTracker, work func() T) *JoinHandle[T] {
	handle := newJoinHandle[T]()
	if !runtime.admitBlocking() {
		handle.err = errRuntimeShuttingDown
		close(handle.done)
		return handle
	}
	if owner != nil {
		owner.Add(1)
		counted := work
		work = func() T {
			defer owner.Done()
			return counted()
		}
	}
	go func() {
		defer runtime.blocking.Done()
		handle.run(work)
	}()
	return handle
}

// Shutdown shuts the process's runtime down in the order that keeps BlockOn
// callers safe: raise the shutdown signal, wait up to grace for every
// in-flight BlockOn to return, then shut the runtime down.
func Shutdown(runtime *Runtime, work BlockingWork, grace time.Duration) ShutdownReport {
	return runtimeShutdown.Load().ShutdownWith(runtime, work, grace)
}

// JoinHandle is the result of a spawned task. A task that panics reports the
// panic as its error, so a failure is never silently dropped.
type JoinHandle[T any] struct {
	done  chan struct{}
	value T
	err   error
}

// joinError carries an error out of a task through a panic, so it is
// reported as that error rather than as a panic.
type joinError struct{ err error }

func newJoinHandle[T any]() *JoinHandle[T] {
	return &JoinHandle[T]{done: make(chan struct{})}
}

func (h *JoinHandle[T]) run(work func() T) {
	defer close(h.done)
	defer func() {
		if recovered := recover(); recovered != nil {
			if failure, ok := recovered.(joinError); ok {
				h.err = failure.err
			} else {
				h.err = fmt.Errorf("task panicked: %v", recovered)
			}
		}
	}()
	h.value = work()
}

// Done is closed once the task has finished.
func (h *JoinHandle[T]) Done() <-chan struct{} { return h.done }

// Join waits for the task's result, or for ctx to end.
func (h *JoinHandle[T]) Join(ctx context.Context) (T, error) {
	select {
	case <-h.done:
		return h.value, h.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}
