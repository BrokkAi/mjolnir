// Ready channels for the Rust `tokio::select!` loops of the session manager and
// the session actors. Go has no select over a blocking receive, so the channel
// types offer a Ready channel (closed once the receive would return at once)
// and a non-blocking take; the loop selects on the Ready channels and takes
// from the winner only.

package async

import "context"

// signalClosed is a channel that is already closed.
var signalClosed = func() chan struct{} {
	signal := make(chan struct{})
	close(signal)
	return signal
}()

// Ready is closed once Recv would return at once: a value is queued, or the
// receiver is closed. A closed, drained channel stays ready for good, so a
// loop that selects on it must stop (or stop selecting on it) when TryRecv
// reports closed, or it spins.
func (r *MpscReceiver[T]) Ready() <-chan struct{} {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.count > 0 || st.closed {
		return signalClosed
	}
	return st.readableChLocked()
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
