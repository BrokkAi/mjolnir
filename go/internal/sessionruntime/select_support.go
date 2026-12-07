// Go support for the Rust `tokio::select!` loops of the session manager and
// the session actors. It has no Rust counterpart.
//
// tokio's select polls several cancel-safe futures and consumes a value from
// only the branch that wins. Go has no select over a blocking receive, so the
// channel types of runtime_support.go offer a Ready channel (closed once the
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

// Ready is closed once Recv would return at once: a value is queued, or the
// receiver is closed.
func (r *MpscReceiver[T]) Ready() <-chan struct{} {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.queue) > 0 || st.closed {
		return signalClosed
	}
	return st.readable
}

// Ready is closed once the sender sent or was dropped.
func (r *OneshotReceiver[T]) Ready() <-chan struct{} {
	return r.state.ready
}

// ChangedReady is closed once Changed would return at once: a value this
// receiver has not seen arrived, or the sender is gone.
func (r *WatchReceiver[T]) ChangedReady() <-chan struct{} {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if r.seen != st.version || st.senderClosed {
		return signalClosed
	}
	return st.changed
}

// WaitFor waits until the current value satisfies keep and returns it. The
// current value counts at once, and the receiver marks what it saw as seen
// (`watch::Receiver::wait_for`). It fails with ErrChannelClosed when the
// sender is gone first, and with ctx's error when ctx ends first.
func (r *WatchReceiver[T]) WaitFor(ctx context.Context, keep func(T) bool) (T, error) {
	for {
		st := r.state
		st.mu.Lock()
		value := st.value
		r.seen = st.version
		changed := st.changed
		senderClosed := st.senderClosed
		st.mu.Unlock()
		if keep(value) {
			return value, nil
		}
		if senderClosed {
			var zero T
			return zero, ErrChannelClosed
		}
		select {
		case <-changed:
		case <-ctx.Done():
			var zero T
			return zero, ctx.Err()
		}
	}
}

// Ready is closed once a finished task waits to be collected.
func (s *JoinSet[T]) Ready() <-chan struct{} {
	return s.results.Ready()
}

// TryJoinNext collects a finished task without waiting.
func (s *JoinSet[T]) TryJoinNext() (JoinResult[T], bool) {
	result, ok, _ := s.results.TryRecv()
	if !ok {
		return JoinResult[T]{}, false
	}
	s.mu.Lock()
	if cancel, found := s.running[result.ID]; found {
		cancel()
		delete(s.running, result.ID)
	}
	s.mu.Unlock()
	return result, true
}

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
