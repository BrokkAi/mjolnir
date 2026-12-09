package async

import (
	"context"
	"sync"
)

// OneshotSender is the sending half of tokio's oneshot channel. It sends at
// most one value; Drop (or garbage) without a send closes the receiver.
type OneshotSender[T any] struct{ state *oneshotState[T] }

// OneshotReceiver is the receiving half of a oneshot channel.
type OneshotReceiver[T any] struct{ state *oneshotState[T] }

type oneshotState[T any] struct {
	mu    sync.Mutex
	value T
	sent  bool
	// ready is closed once the sender sent or was dropped.
	ready chan struct{}
	// gone is closed once the receiver was dropped.
	gone chan struct{}
	// finished is set when ready has been closed.
	finished bool
	// goneSet is set when gone has been closed.
	goneSet bool
}

// NewOneshot is `oneshot::channel()`.
func NewOneshot[T any]() (*OneshotSender[T], *OneshotReceiver[T]) {
	state := &oneshotState[T]{ready: make(chan struct{}), gone: make(chan struct{})}
	return &OneshotSender[T]{state: state}, &OneshotReceiver[T]{state: state}
}

// Send delivers value; it reports false when the receiver is gone or a value
// was already sent or the sender dropped, and value is then not delivered.
func (s *OneshotSender[T]) Send(value T) bool {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.finished || st.goneSet {
		return false
	}
	st.value = value
	st.sent = true
	st.finished = true
	close(st.ready)
	return true
}

// Drop is Rust dropping the sender unsent: the receiver sees the channel
// closed. It is a no-op after Send.
func (s *OneshotSender[T]) Drop() {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.finished {
		st.finished = true
		close(st.ready)
	}
}

// Closed is closed once the receiver is gone (`Sender::closed`).
func (s *OneshotSender[T]) Closed() <-chan struct{} { return s.state.gone }

// IsClosed reports whether the receiver is gone.
func (s *OneshotSender[T]) IsClosed() bool {
	select {
	case <-s.state.gone:
		return true
	default:
		return false
	}
}

// Recv waits for the value. It fails with ErrChannelClosed when the sender
// was dropped unsent, and with ctx's error when ctx ends first.
func (r *OneshotReceiver[T]) Recv(ctx context.Context) (T, error) {
	st := r.state
	select {
	case <-st.ready:
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.sent {
		var zero T
		return zero, ErrChannelClosed
	}
	return st.value, nil
}

// TryRecv takes the value if it has arrived. pending is true while the sender
// is still alive and has not sent.
func (r *OneshotReceiver[T]) TryRecv() (value T, pending bool, err error) {
	st := r.state
	select {
	case <-st.ready:
	default:
		return value, true, nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.sent {
		return value, false, ErrChannelClosed
	}
	return st.value, false, nil
}

// Drop is Rust dropping the receiver: the sender's Closed channel closes.
func (r *OneshotReceiver[T]) Drop() {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.goneSet {
		st.goneSet = true
		close(st.gone)
	}
}
