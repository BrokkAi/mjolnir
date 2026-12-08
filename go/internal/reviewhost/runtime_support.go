// Go support for the Rust idioms mj-review-host uses beyond what
// sessionruntime/runtime_support.go provides (tokio oneshot and mpsc
// channels, JoinSet and OnceLock come from there and from core): a
// cancellation token, tokio's OnceCell, and the drop rules.
//
// Ownership rules the bodies follow (AGENTS.md "Concurrency"): the host
// loop goroutine owns every field of HostState; other goroutines reach it
// only through HostEvents. HostShared is the one state shared with readers,
// and its mutex sits next to the data it guards.
//
// Drop rules. Rust releases a resource when its owner is dropped; Go does not.
// Wherever the Rust code drops one of these without sending or finishing it,
// the Go body calls the matching release, so a waiter is never left blocked
// and a hold never leaks:
//
//   - a oneshot sender dropped unsent: OneshotSender.Drop, so the receiver
//     sees the channel closed ("the review host stopped"). Events and state
//     that hold senders drop them through dropHostEvent and HostState.drop.
//   - a BackgroundHold (Prepared, PendingOpen, ReviewSlot): Release, when the
//     value holding it is dropped (ReviewSlot.release, Prepared.release,
//     PendingOpen.release).
//   - an admission (DeliveryCommit.Admission): Release when the commit ends.

package reviewhost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// spawnTask is `tokio::spawn` for a task nothing joins: it runs work on its
// own goroutine. Rust's panic hook reports a panic inside a task and the
// process goes on; here the panic is logged with the task's name (a panic is
// never dropped silently) and the goroutine ends.
func spawnTask(name string, work func()) {
	go func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				slog.Error("review host task panicked", "task", name, "panic", fmt.Sprint(recovered))
			}
		}()
		work()
	}()
}

// blockingResult is `spawn_blocking(work).await.map_err(|e| format!("{what}:
// {e}"))` for work that itself returns a result: the work's own error comes
// back as it is, and a panic or a cancellation is that error prefixed with
// what stopped.
func blockingResult[T any](ctx context.Context, what string, work func() (T, error)) (T, error) {
	type outcome struct {
		value T
		err   error
	}
	joined, err := core.SpawnBlocking(func() outcome {
		value, err := work()
		return outcome{value, err}
	}).Join(ctx)
	if err != nil {
		var zero T
		return zero, fmt.Errorf("%s: %w", what, err)
	}
	return joined.value, joined.err
}

// markSeen is the gate receiver's `borrow_and_update`: whatever was published
// so far no longer counts as a change.
func markSeen(changes *core.RecoveryBusyReceiver) {
	if changes.HasChanged() {
		// A change is pending, so this returns at once.
		_ = changes.Changed(context.Background())
	}
}

// errPersistenceStopped is the error of a request to a persistence lane that
// no longer takes any.
var errPersistenceStopped = errors.New("the review persistence lane stopped")

// Result is Rust's `Result<T, E>` where it travels through an event or a
// channel: the value, or the error that stands for the failure. The error is
// a StartRefusal where Rust's is one, and a plain message error where Rust's
// is a String.
type Result[T any] = sessionruntime.Result[T]

// PushReply is Rust's `oneshot::Sender<Result<serde_json::Value,
// StartRefusal>>`: the reply of a push-review request. The value is a JSON
// value in acp-go's jsonvalue representation (an Object keeps `json!`'s
// member order).
type PushReply = *sessionruntime.OneshotSender[Result[any]]

// CancellationToken is tokio-util's CancellationToken: cancelled once, seen by
// every holder. Holders share the pointer (Rust's Clone).
type CancellationToken struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// NewCancellationToken is a token that is not cancelled.
func NewCancellationToken() *CancellationToken {
	ctx, cancel := context.WithCancel(context.Background())
	return &CancellationToken{ctx: ctx, cancel: cancel}
}

// Cancel cancels the token; cancelling twice does nothing.
func (t *CancellationToken) Cancel() { t.cancel() }

// IsCancelled reports whether the token was cancelled.
func (t *CancellationToken) IsCancelled() bool { return t.ctx.Err() != nil }

// Done is closed once the token is cancelled (`cancelled().await`).
func (t *CancellationToken) Done() <-chan struct{} { return t.ctx.Done() }

// Context is a context cancelled with the token: the futures a select on the
// token drops are the calls that take it.
func (t *CancellationToken) Context() context.Context { return t.ctx }

// OnceCell is tokio's `OnceCell<T>`: the first caller of GetOrInit runs the
// initializer while later callers wait for it; an initializer that is
// abandoned (its future dropped) leaves the cell empty for the next caller.
type OnceCell[T any] struct {
	mu      sync.Mutex
	value   *T
	running chan struct{}
}

// GetOrInit returns the cell's value, running init if the cell is empty and
// nobody is initializing it. init returns completed false when it was
// abandoned (ctx ended) and its value must not be stored; GetOrInit then
// returns ok false. It also returns ok false when ctx ends while waiting for
// another caller's initializer.
func (c *OnceCell[T]) GetOrInit(ctx context.Context, init func(ctx context.Context) (value T, completed bool)) (value T, ok bool) {
	for {
		c.mu.Lock()
		if c.value != nil {
			value = *c.value
			c.mu.Unlock()
			return value, true
		}
		if c.running != nil {
			running := c.running
			c.mu.Unlock()
			select {
			case <-running:
				continue
			case <-ctx.Done():
				return value, false
			}
		}
		running := make(chan struct{})
		c.running = running
		c.mu.Unlock()
		return c.initialize(ctx, running, init)
	}
}

// initialize runs init as the cell's one initializer, whose claim is running.
// The cell is released and the waiters woken on every exit, a panic in init
// included: tokio drops the abandoned initializer's permit, so the cell stays
// empty for the next caller rather than blocking everyone.
func (c *OnceCell[T]) initialize(ctx context.Context, running chan struct{}, init func(ctx context.Context) (value T, completed bool)) (T, bool) {
	var result T
	completed := false
	defer func() {
		c.mu.Lock()
		c.running = nil
		if completed {
			c.value = &result
		}
		close(running)
		c.mu.Unlock()
	}()
	result, completed = init(ctx)
	return result, completed
}
