package async

import (
	"context"
	"sync"
)

// Unbounded is tokio's unbounded mpsc channel: Send never blocks, and fails
// only once the receiver has closed it.
type Unbounded[T any] struct {
	mu     sync.Mutex
	queue  []T
	closed bool
	// ready is closed and replaced whenever a value arrives or the channel
	// closes.
	ready chan struct{}
}

// NewUnbounded is an open, empty channel.
func NewUnbounded[T any]() *Unbounded[T] {
	return &Unbounded[T]{ready: make(chan struct{})}
}

// Send queues value, or fails when the receiver has closed the channel.
func (u *Unbounded[T]) Send(value T) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.closed {
		return ErrChannelClosed
	}
	u.queue = append(u.queue, value)
	close(u.ready)
	u.ready = make(chan struct{})
	return nil
}

// IsEmpty is the receiver's is_empty: whether no value is queued.
func (u *Unbounded[T]) IsEmpty() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.queue) == 0
}

// Ready is a channel that is closed once Recv would return at once: a value
// is queued, or the channel is closed. A reader that selects over several
// sources waits on it, then takes the value with TryRecv, which keeps the
// choice cancel-safe (Go has no select over Recv).
func (u *Unbounded[T]) Ready() <-chan struct{} {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.queue) > 0 || u.closed {
		return signalClosed
	}
	return u.ready
}

// Recv waits for the next value; false when the channel is closed and empty,
// or ctx ended.
func (u *Unbounded[T]) Recv(ctx context.Context) (T, bool) {
	for {
		u.mu.Lock()
		if len(u.queue) > 0 {
			value := u.queue[0]
			var zero T
			u.queue[0] = zero
			u.queue = u.queue[1:]
			u.mu.Unlock()
			return value, true
		}
		if u.closed {
			u.mu.Unlock()
			var zero T
			return zero, false
		}
		ready := u.ready
		u.mu.Unlock()
		select {
		case <-ready:
		case <-ctx.Done():
			var zero T
			return zero, false
		}
	}
}

// TryRecv is try_recv: the next queued value without waiting. ok is false
// when nothing is queued; closed then tells a channel that is closed and
// drained (Disconnected) from one that is merely empty.
func (u *Unbounded[T]) TryRecv() (value T, ok bool, closed bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if len(u.queue) > 0 {
		value = u.queue[0]
		var zero T
		u.queue[0] = zero
		u.queue = u.queue[1:]
		return value, true, false
	}
	return value, false, u.closed
}

// Close stops further sends, as dropping the receiver does.
func (u *Unbounded[T]) Close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.closed {
		u.closed = true
		close(u.ready)
		u.ready = make(chan struct{})
	}
}
