// Go support for the Rust `tokio::select!` loops of the session manager and
// the session actors. It has no Rust counterpart.
//
// tokio's select polls several cancel-safe futures and consumes a value from
// only the branch that wins. Go has no select over a blocking receive, so the
// channel types of package async offer a Ready channel (closed once the
// receive would return at once) and a non-blocking take; the loop selects on
// the Ready channels and takes from the winner only. A source that can only
// be waited on by a blocking call (a gate wait, a connection's activity wait)
// runs on a goroutine that exists for exactly one pass through the loop and is
// joined before the event is handled, which is what the borrow of `&mut` state
// by the future gives in Rust: no wait still touches the loop's state while a
// handler runs.

package sessionruntime

import (
	"context"
	"sync"
)

// signalClosed is a channel that is already closed.
var signalClosed = func() chan struct{} {
	signal := make(chan struct{})
	close(signal)
	return signal
}()

// blockingWaits are the blocking waits of one pass through an event loop.
// Each runs on its own goroutine under a context the pass cancels; finish
// joins them all, so none runs while the loop handles its event.
type blockingWaits struct {
	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup
}

func newBlockingWaits(parent context.Context) *blockingWaits {
	ctx, cancel := context.WithCancel(parent)
	return &blockingWaits{ctx: ctx, cancel: cancel}
}

// startBlockingWait runs wait and delivers its value on the returned channel
// unless wait reports ok false (it was cancelled, or has nothing).
func startBlockingWait[T any](waits *blockingWaits, wait func(ctx context.Context) (T, bool)) <-chan T {
	delivered := make(chan T, 1)
	waits.group.Add(1)
	go func() {
		defer waits.group.Done()
		if value, ok := wait(waits.ctx); ok {
			delivered <- value
		}
	}()
	return delivered
}

// finish cancels the waits and joins them.
func (w *blockingWaits) finish() {
	w.cancel()
	w.group.Wait()
}

// takeLate takes the value a wait delivered while the pass was ending, if
// any: it was consumed from its source, so the loop must still handle it.
func takeLate[T any](delivered <-chan T) (T, bool) {
	select {
	case value := <-delivered:
		return value, true
	default:
		var zero T
		return zero, false
	}
}
