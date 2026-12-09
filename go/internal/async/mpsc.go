package async

import (
	"context"
	"errors"
	"sync"
)

// ErrChannelClosed is the error of a send to a channel whose receiver is gone
// (tokio's SendError) and of a receive from a oneshot whose sender was dropped
// (RecvError).
var ErrChannelClosed = errors.New("channel closed")

// ErrChannelFull is the error of TrySend on a full bounded channel.
var ErrChannelFull = errors.New("no available capacity")

// MpscSender is the sending half of tokio's bounded mpsc channel. It is
// copied freely (Rust's Clone).
type MpscSender[T any] struct{ state *mpscState[T] }

// MpscReceiver is the receiving half of a bounded mpsc channel; one goroutine
// owns it.
type MpscReceiver[T any] struct{ state *mpscState[T] }

type mpscState[T any] struct {
	mu       sync.Mutex
	capacity int
	queue    []T
	// reserved is the slots Reserve set aside and not yet used or dropped.
	reserved int
	// closed is set by the receiver's Close or Drop: no further sends.
	closed bool
	// readable is closed and replaced when a value arrives or the channel
	// closes; writable is closed and replaced when room frees or it closes.
	readable chan struct{}
	writable chan struct{}
	gone     chan struct{}
}

// NewMpsc is `mpsc::channel(capacity)`.
func NewMpsc[T any](capacity int) (MpscSender[T], *MpscReceiver[T]) {
	state := &mpscState[T]{
		capacity: capacity,
		readable: make(chan struct{}),
		writable: make(chan struct{}),
		gone:     make(chan struct{}),
	}
	return MpscSender[T]{state: state}, &MpscReceiver[T]{state: state}
}

// Send waits for room and queues value. It fails with ErrChannelClosed once
// the receiver is gone, and with ctx's error when ctx ends first.
func (s MpscSender[T]) Send(ctx context.Context, value T) error {
	st := s.state
	for {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return ErrChannelClosed
		}
		if len(st.queue)+st.reserved < st.capacity {
			st.queue = append(st.queue, value)
			close(st.readable)
			st.readable = make(chan struct{})
			st.mu.Unlock()
			return nil
		}
		writable := st.writable
		st.mu.Unlock()
		select {
		case <-writable:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// TrySend queues value without waiting: ErrChannelFull when there is no room,
// ErrChannelClosed when the receiver is gone.
func (s MpscSender[T]) TrySend(value T) error {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return ErrChannelClosed
	}
	if len(st.queue)+st.reserved >= st.capacity {
		return ErrChannelFull
	}
	st.queue = append(st.queue, value)
	close(st.readable)
	st.readable = make(chan struct{})
	return nil
}

// MpscPermit is one slot of a bounded channel set aside by Reserve (tokio's
// mpsc::Permit): its Send neither waits nor fails, and Drop gives the slot
// back unused.
type MpscPermit[T any] struct {
	state *mpscState[T]
	used  bool
}

// Reserve waits for room and sets one slot aside (`Sender::reserve`). It
// fails with ErrChannelClosed once the receiver is gone, and with ctx's
// error when ctx ends first.
func (s MpscSender[T]) Reserve(ctx context.Context) (*MpscPermit[T], error) {
	st := s.state
	for {
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			return nil, ErrChannelClosed
		}
		if len(st.queue)+st.reserved < st.capacity {
			st.reserved++
			st.mu.Unlock()
			return &MpscPermit[T]{state: st}, nil
		}
		writable := st.writable
		st.mu.Unlock()
		select {
		case <-writable:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Send queues value in the reserved slot. A receiver that went away since
// the reservation drops the value, as tokio does.
func (p *MpscPermit[T]) Send(value T) {
	st := p.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if p.used {
		return
	}
	p.used = true
	st.reserved--
	if st.closed {
		return
	}
	st.queue = append(st.queue, value)
	close(st.readable)
	st.readable = make(chan struct{})
}

// Drop gives the slot back unused. It is a no-op after Send.
func (p *MpscPermit[T]) Drop() {
	st := p.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if p.used {
		return
	}
	p.used = true
	st.reserved--
	close(st.writable)
	st.writable = make(chan struct{})
}

// IsClosed reports whether the receiver is gone.
func (s MpscSender[T]) IsClosed() bool {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.closed
}

// Closed is closed once the receiver is gone (`Sender::closed`).
func (s MpscSender[T]) Closed() <-chan struct{} { return s.state.gone }

// Recv waits for the next value; false when the channel is closed and
// drained, or ctx ended.
func (r *MpscReceiver[T]) Recv(ctx context.Context) (T, bool) {
	st := r.state
	for {
		st.mu.Lock()
		if len(st.queue) > 0 {
			value := st.queue[0]
			var zero T
			st.queue[0] = zero
			st.queue = st.queue[1:]
			close(st.writable)
			st.writable = make(chan struct{})
			st.mu.Unlock()
			return value, true
		}
		if st.closed {
			st.mu.Unlock()
			var zero T
			return zero, false
		}
		readable := st.readable
		st.mu.Unlock()
		select {
		case <-readable:
		case <-ctx.Done():
			var zero T
			return zero, false
		}
	}
}

// TryRecv takes a queued value without waiting. ok is false when none is
// queued; closed then tells a closed, drained channel from an empty one.
func (r *MpscReceiver[T]) TryRecv() (value T, ok bool, closed bool) {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.queue) > 0 {
		value = st.queue[0]
		var zero T
		st.queue[0] = zero
		st.queue = st.queue[1:]
		close(st.writable)
		st.writable = make(chan struct{})
		return value, true, false
	}
	return value, false, st.closed
}

// Len is the number of queued values (`Receiver::len`).
func (r *MpscReceiver[T]) Len() int {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	return len(r.state.queue)
}

// Close stops further sends; values already queued stay receivable
// (`Receiver::close`). Dropping the receiver is Close.
func (r *MpscReceiver[T]) Close() {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.closed {
		st.closed = true
		close(st.gone)
		close(st.readable)
		st.readable = make(chan struct{})
		close(st.writable)
		st.writable = make(chan struct{})
	}
}
