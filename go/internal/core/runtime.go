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

	"github.com/BrokkAi/mjolnir/go/internal/async"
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
	// inFlight counts guarded BlockOn calls.
	inFlight workCount
}

// NewShutdownState is a state with no shutdown signalled and nothing in
// flight.
func NewShutdownState() *ShutdownState {
	return &ShutdownState{notify: make(chan struct{})}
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
		value    T
		panicked *async.TaskPanic
	}
	done := make(chan outcome, 1)
	go func() {
		var result outcome
		defer func() {
			result.panicked = async.CapturePanic(recover())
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
		if result.panicked != nil {
			panic(result.panicked)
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
	drained, stopDrainWait := s.inFlight.whenIdle()
	timer := time.NewTimer(grace)
	select {
	case <-drained:
	case <-timer.C:
	}
	timer.Stop()
	stopDrainWait()
	report.AwaitsLeft = s.inFlight.running()
	if report.AwaitsLeft > 0 {
		slog.Warn("shutting the runtime down with blocking awaits still running", "in_flight", report.AwaitsLeft)
	}
	// The runtime shuts down here, as Rust's runtime drop does: from now on
	// no blocking work starts, so the count waited on below can only fall.
	runtime.blocking.closeAdmission()
	switch work := work.(type) {
	case BlockingWorkAwait:
		finished, _ := runtime.blocking.whenIdle()
		<-finished
	case BlockingWorkAbandon:
	case BlockingWorkAwaitFor:
		finished, stop := runtime.blocking.whenIdle()
		timer := time.NewTimer(work.Limit)
		select {
		case <-finished:
			timer.Stop()
		case <-timer.C:
			// A wait that used the whole limit left work running.
			report.BlockingLeft = true
		}
		stop()
	}
	return report
}

// inFlightGuard holds one registration of a guarded BlockOn call.
type inFlightGuard struct {
	state *ShutdownState
}

func registerInFlight(state *ShutdownState) inFlightGuard {
	state.inFlight.add()
	return inFlightGuard{state: state}
}

// release is the guard's Drop.
func (g inFlightGuard) release() { g.state.inFlight.done() }

// workCount counts running work and tells waiters when none is left.
//
// It replaces sync.WaitGroup and a shared "drained" channel, because the
// counts it backs are process-wide and are touched from inside and outside
// testing/synctest bubbles in one test binary. A WaitGroup whose Add first ran
// in a bubble stays tied to that bubble, so the next Add from anywhere else is
// a fatal error; a channel made in a bubble cannot be closed or received from
// outside it. A mutex has no bubble, and each waiter makes the channel it
// waits on, so a wait inside a bubble is durably blocked on a channel of its
// own bubble (the rule async.WatchCell follows). A waiter is woken by
// whichever goroutine finishes the last piece of work, so a wait inside a
// bubble must only cover work started in that same bubble.
type workCount struct {
	mu    sync.Mutex
	count int
	// closed refuses tryAdd from closeAdmission on, so the count can only
	// fall.
	closed bool
	// idle holds the channels of waiters, each made by its waiter and closed
	// when the count next returns to zero.
	idle map[chan struct{}]struct{}
}

func (c *workCount) add() {
	c.mu.Lock()
	c.count++
	c.mu.Unlock()
}

// tryAdd counts one more piece of work, or refuses it once closeAdmission
// has run.
func (c *workCount) tryAdd() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	c.count++
	return true
}

// closeAdmission makes every later tryAdd refuse.
func (c *workCount) closeAdmission() {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
}

func (c *workCount) done() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count--
	if c.count < 0 {
		panic("core: workCount went below zero")
	}
	if c.count > 0 {
		return
	}
	for waiter := range c.idle {
		close(waiter)
	}
	c.idle = nil
}

func (c *workCount) running() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}

// whenIdle is a channel, made by the caller, closed once nothing is running
// (at once if nothing is now); stop withdraws it from a wait that gives up.
func (c *workCount) whenIdle() (idle <-chan struct{}, stop func()) {
	waiter := make(chan struct{})
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.count == 0 {
		close(waiter)
		return waiter, func() {}
	}
	if c.idle == nil {
		c.idle = map[chan struct{}]struct{}{}
	}
	c.idle[waiter] = struct{}{}
	return waiter, func() {
		c.mu.Lock()
		delete(c.idle, waiter)
		c.mu.Unlock()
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
// The runtime alone decides whether blocking work may start, under the lock
// that counts it, as tokio's blocking pool does under its lock: once
// shutdown has closed admission, new work is refused, as tokio cancels a
// spawn_blocking task scheduled after its shutdown began. Unlike a tokio
// task, a goroutine is not cancelled when the runtime shuts down, so one that
// outlived its owner can hand over blocking work at any moment. Admitted,
// that work would start while the process exits and could keep the count
// shutdown waits on from falling. A daemon capacity probe handed work over
// this way on exit and, while the count was a sync.WaitGroup, panicked the
// daemon (#1902).
type Runtime struct {
	blocking workCount
}

func NewRuntime() *Runtime { return &Runtime{} }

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
	if !runtime.blocking.tryAdd() {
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
		defer runtime.blocking.done()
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
// panic as its error, so a failure is never silently dropped. Its stack goes to
// the log only.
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
				panicked := async.CapturePanic(recovered)
				slog.Error("a task panicked", "panic", panicked.Error(), "stack", panicked.Stack)
				h.err = fmt.Errorf("task panicked: %v", panicked)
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
