// Go support for the Rust idioms mj-review-host uses beyond what package async
// provides (tokio oneshot and mpsc channels, JoinSet, OnceLock, OnceCell and
// the cancellation token): the drop rules and the task helpers.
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

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// spawnTask is `tokio::spawn` for a task nothing joins: it runs work on its
// own goroutine. Rust's panic hook reports a panic inside a task and the
// process goes on; here the panic is logged with the task's name (a panic is
// never dropped silently) and the goroutine ends.
func spawnTask(name string, work func()) {
	go func() {
		defer func() {
			if p := async.CapturePanic(recover()); p != nil {
				slog.Error("review host task panicked", "task", name, "panic", p.Error(), "stack", p.Stack)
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
