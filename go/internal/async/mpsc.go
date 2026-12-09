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
	// buf is a ring of exactly capacity slots; head is the oldest queued
	// value and count the number queued. A taken slot is zeroed so the
	// channel keeps no reference to a value it handed out.
	buf   []T
	head  int
	count int
	// onDrop, set once at construction, runs on every value the channel
	// discards: a value a closed channel refuses from a permit, and every
	// value Drop drains. It runs outside mu.
	onDrop func(T)
	// reserved is the slots Reserve set aside and not yet used or dropped.
	reserved int
	// closed is set by the receiver's Close or Drop: no further sends.
	closed bool
	// readable and writable are allocated only when a caller has to wait on
	// an empty or full channel, and closed and cleared on the next wake so the
	// uncontended send/receive path allocates nothing.
	readable chan struct{}
	writable chan struct{}
	gone     chan struct{}
}

// NewMpsc is `mpsc::channel(capacity)`. It panics unless capacity is
// positive, as tokio does.
func NewMpsc[T any](capacity int) (MpscSender[T], *MpscReceiver[T]) {
	return NewMpscWithDrop[T](capacity, nil)
}

// NewMpscWithDrop is NewMpsc for values that own something a drop must
// release: onDrop runs, outside the channel's lock, on every value the
// channel discards instead of delivering (Rust's Drop of a queued or refused
// value). Those are the values Drop drains and the value of a Permit.Send
// after the receiver closed. A nil onDrop discards them silently.
func NewMpscWithDrop[T any](capacity int, onDrop func(T)) (MpscSender[T], *MpscReceiver[T]) {
	if capacity <= 0 {
		panic("mpsc bounded channel requires buffer > 0")
	}
	state := &mpscState[T]{
		capacity: capacity,
		buf:      make([]T, capacity),
		onDrop:   onDrop,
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
		if st.count+st.reserved < st.capacity {
			st.pushLocked(value)
			st.mu.Unlock()
			return nil
		}
		writable := st.writableChLocked()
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
	if st.count+st.reserved >= st.capacity {
		return ErrChannelFull
	}
	st.pushLocked(value)
	return nil
}

// TryReserve sets one slot aside without waiting; false when the channel is
// full or the receiver is gone (`Sender::try_reserve`).
func (s MpscSender[T]) TryReserve() (*MpscPermit[T], bool) {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.count+st.reserved >= st.capacity {
		return nil, false
	}
	st.reserved++
	return &MpscPermit[T]{state: st}, true
}

// AvailableCapacity is how many values can be sent without waiting
// (`Sender::capacity`).
func (s MpscSender[T]) AvailableCapacity() int {
	st := s.state
	st.mu.Lock()
	defer st.mu.Unlock()
	return max(st.capacity-st.count-st.reserved, 0)
}

// MpscPermit is one slot of a bounded channel set aside by Reserve (tokio's
// mpsc::Permit). Exactly one of Send or Drop must be called, once: a second
// use panics, since it would free the slot twice and let the channel overfill.
// Send neither waits nor fails.
type MpscPermit[T any] struct {
	state *mpscState[T]
	// used is set under state.mu by Send or Drop.
	used bool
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
		if st.count+st.reserved < st.capacity {
			st.reserved++
			st.mu.Unlock()
			return &MpscPermit[T]{state: st}, nil
		}
		writable := st.writableChLocked()
		st.mu.Unlock()
		select {
		case <-writable:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// useAndLock takes the channel's lock and marks the permit used, giving its
// reservation back. A second use panics after releasing the lock, so the
// channel stays usable.
func (p *MpscPermit[T]) useAndLock() {
	st := p.state
	st.mu.Lock()
	if p.used {
		st.mu.Unlock()
		panic("mpsc permit used twice")
	}
	p.used = true
	st.reserved--
}

// Send queues value in the reserved slot. A receiver that went away since
// the reservation refuses it: the value is dropped, through the channel's
// onDrop outside the lock, as Rust's permit drops it.
func (p *MpscPermit[T]) Send(value T) {
	st := p.state
	p.useAndLock()
	if st.closed {
		st.wakeWritersLocked()
		st.mu.Unlock()
		if st.onDrop != nil {
			st.onDrop(value)
		}
		return
	}
	st.pushLocked(value)
	st.mu.Unlock()
}

// Drop gives the slot back unused.
func (p *MpscPermit[T]) Drop() {
	st := p.state
	p.useAndLock()
	defer st.mu.Unlock()
	st.wakeWritersLocked()
}

// IsClosed reports whether the receiver is gone.
func (s MpscSender[T]) IsClosed() bool {
	s.state.mu.Lock()
	defer s.state.mu.Unlock()
	return s.state.closed
}

// Closed is closed once the receiver is gone (`Sender::closed`).
func (s MpscSender[T]) Closed() <-chan struct{} { return s.state.gone }

// readableChLocked returns the channel closed by the next push or close,
// allocating it only when a waiter needs it.
func (st *mpscState[T]) readableChLocked() <-chan struct{} {
	if st.readable == nil {
		st.readable = make(chan struct{})
	}
	return st.readable
}

// writableChLocked returns the channel closed when room frees or the channel
// closes, allocating it only when a waiter needs it.
func (st *mpscState[T]) writableChLocked() <-chan struct{} {
	if st.writable == nil {
		st.writable = make(chan struct{})
	}
	return st.writable
}

// pushLocked queues value in a free slot: callers checked count+reserved
// against the capacity or hold a reservation.
func (st *mpscState[T]) pushLocked(value T) {
	st.buf[(st.head+st.count)%st.capacity] = value
	st.count++
	st.wakeReadersLocked()
}

// popLocked takes the oldest queued value; the caller checked count > 0.
func (st *mpscState[T]) popLocked() T {
	value := st.buf[st.head]
	var zero T
	st.buf[st.head] = zero
	st.head = (st.head + 1) % st.capacity
	st.count--
	st.wakeWritersLocked()
	return value
}

// wakeReadersLocked wakes every receiver waiting on an empty channel.
func (st *mpscState[T]) wakeReadersLocked() {
	if st.readable != nil {
		close(st.readable)
		st.readable = nil
	}
}

// wakeWritersLocked wakes every sender waiting for room.
func (st *mpscState[T]) wakeWritersLocked() {
	if st.writable != nil {
		close(st.writable)
		st.writable = nil
	}
}

// closeLocked stops further sends and wakes every waiter; false when it was
// already closed.
func (st *mpscState[T]) closeLocked() bool {
	if st.closed {
		return false
	}
	st.closed = true
	close(st.gone)
	st.wakeReadersLocked()
	st.wakeWritersLocked()
	return true
}

// Recv waits for the next value; false when the channel is closed and
// drained, or ctx ended.
func (r *MpscReceiver[T]) Recv(ctx context.Context) (T, bool) {
	st := r.state
	for {
		st.mu.Lock()
		if st.count > 0 {
			value := st.popLocked()
			st.mu.Unlock()
			return value, true
		}
		if st.closed {
			st.mu.Unlock()
			var zero T
			return zero, false
		}
		readable := st.readableChLocked()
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
	if st.count > 0 {
		return st.popLocked(), true, false
	}
	return value, false, st.closed
}

// Len is the number of queued values (`Receiver::len`).
func (r *MpscReceiver[T]) Len() int {
	r.state.mu.Lock()
	defer r.state.mu.Unlock()
	return r.state.count
}

// Close stops further sends; values already queued stay receivable
// (`Receiver::close`). Use Drop when the receiver is going away for good.
func (r *MpscReceiver[T]) Close() {
	st := r.state
	st.mu.Lock()
	defer st.mu.Unlock()
	st.closeLocked()
}

// Drop is dropping the receiver: it closes the channel as Close does and
// discards every value still queued, each through the channel's onDrop
// outside the lock. It is safe after Close and when repeated.
func (r *MpscReceiver[T]) Drop() {
	st := r.state
	st.mu.Lock()
	st.closeLocked()
	var dropped []T
	if st.onDrop != nil {
		dropped = make([]T, 0, st.count)
	}
	for st.count > 0 {
		value := st.popLocked()
		if st.onDrop != nil {
			dropped = append(dropped, value)
		}
	}
	st.mu.Unlock()
	for _, value := range dropped {
		st.onDrop(value)
	}
}
