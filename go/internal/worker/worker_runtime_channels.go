// Part of the port of mj-worker/src/worker_runtime/unix.rs: the bounded
// tokio mpsc channels it creates between the relay and the ACP runtime, the
// ACP command channel and the runtime event channel. They live outside the
// Unix build because the ACP runtime sends runtime events on every platform.

package worker

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// boundedChannel is Rust's bounded tokio::sync::mpsc channel: every send goes
// through it, and a sender can reserve a slot before it commits to the
// value, as Rust's Sender::reserve does. A value counts against the capacity
// until the receiver takes it.
//
// out is a Go channel buffered to the capacity, so the receiver frees a slot
// in the same step that takes a value. Every sender decides under mu,
// keeping len(out)+reserved within the capacity, so a reserved slot is
// always free when its permit sends: a permit's send never waits for the
// receiver, and may run under a lock the receiver takes. No code sends on
// out except through these methods.
type boundedChannel[T any] struct {
	mu       sync.Mutex
	capacity int
	// reserved counts outstanding permits.
	reserved int
	// changed is closed and replaced whenever a permit is released or the
	// receiver closes.
	changed chan struct{}
	// out holds the accepted values not yet taken by the receiver.
	out chan T
	// closed is closed when the receiver is gone.
	closed    chan struct{}
	closeOnce sync.Once
	// dropValue, when set, is Rust's drop of a queued value that the closed
	// receiver discards, for values that own something a drop must release.
	dropValue func(T)
}

// boundedPermit is one reserved slot of a boundedChannel (Rust:
// mpsc::Permit, which send consumes). Exactly one of send or release must be
// called; a second use panics, since it would free a slot twice and let the
// channel overfill.
type boundedPermit[T any] struct {
	channel *boundedChannel[T]
	// used is set under channel.mu by send or release.
	used bool
}

var (
	// errChannelFull is Rust's TrySendError::Full.
	errChannelFull = errors.New("no available capacity")
	// errChannelClosed is Rust's TrySendError::Closed and SendError.
	errChannelClosed = errors.New("channel closed")
)

// boundedChannelRecheck is how often a sender waiting for room looks again.
// The receiver takes values straight from the Go channel and tells no one,
// so a full channel is looked at again on this interval as well as on every
// permit release.
//
// Waking senders on receive would need receivers that are not raw channels,
// and the receivers must stay raw: they sit in select statements (the ACP
// loops, the relay coordinator), and callers poll them with a non-blocking
// receive or len (runtimeEventReceiver.tryRecv and len,
// dispatchPendingAsync), which see a value the moment its send returns.
// A forwarding goroutine in front of an unbuffered channel would notify on
// each take, but a value sent and then polled for right away would not be
// there yet. A closed receiver is not polled: closeReceiver closes closed
// and wakes every waiter at once.
const boundedChannelRecheck = 10 * time.Millisecond

func newBoundedChannel[T any](capacity int) *boundedChannel[T] {
	if capacity <= 0 {
		panic("mpsc bounded channel requires buffer > 0")
	}
	return &boundedChannel[T]{
		capacity: capacity,
		changed:  make(chan struct{}),
		out:      make(chan T, capacity),
		closed:   make(chan struct{}),
	}
}

// receiver is the receiving side.
func (c *boundedChannel[T]) receiver() <-chan T { return c.out }

// isClosedLocked is whether the receiver is gone.
func (c *boundedChannel[T]) isClosedLocked() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// notifyLocked wakes everyone waiting for a change.
func (c *boundedChannel[T]) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// availableLocked is the capacity neither queued nor reserved.
func (c *boundedChannel[T]) availableLocked() int {
	return c.capacity - len(c.out) - c.reserved
}

// closeReceiver is Rust's drop of the receiver: queued values are dropped
// (through dropValue, outside the lock) and later sends fail.
func (c *boundedChannel[T]) closeReceiver() {
	c.closeOnce.Do(func() {
		var dropped []T
		c.mu.Lock()
		close(c.closed)
		for {
			select {
			case value := <-c.out:
				dropped = append(dropped, value)
				continue
			default:
			}
			break
		}
		c.notifyLocked()
		c.mu.Unlock()
		if c.dropValue != nil {
			for _, value := range dropped {
				c.dropValue(value)
			}
		}
	})
}

// availableCapacity is how many values can be sent without waiting (Rust:
// Sender::capacity).
func (c *boundedChannel[T]) availableCapacity() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return max(c.availableLocked(), 0)
}

// tryReserve reserves one slot; false when the channel is full or closed.
func (c *boundedChannel[T]) tryReserve() (*boundedPermit[T], bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isClosedLocked() || c.availableLocked() <= 0 {
		return nil, false
	}
	c.reserved++
	return &boundedPermit[T]{channel: c}, true
}

// trySend sends without waiting: errChannelFull or errChannelClosed when it
// cannot.
func (c *boundedChannel[T]) trySend(value T) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.isClosedLocked() {
		return errChannelClosed
	}
	if c.availableLocked() <= 0 {
		return errChannelFull
	}
	c.out <- value
	return nil
}

// waitFor waits for a slot and takes it under mu with take; errChannelClosed
// once the receiver is gone, ctx.Err() once ctx ends.
func (c *boundedChannel[T]) waitFor(ctx context.Context, take func()) error {
	for {
		c.mu.Lock()
		if c.isClosedLocked() {
			c.mu.Unlock()
			return errChannelClosed
		}
		if c.availableLocked() > 0 {
			take()
			c.mu.Unlock()
			return nil
		}
		changed := c.changed
		c.mu.Unlock()
		recheck := time.NewTimer(boundedChannelRecheck)
		select {
		case <-changed:
		case <-c.closed:
		case <-recheck.C:
		case <-ctx.Done():
			recheck.Stop()
			return ctx.Err()
		}
		recheck.Stop()
	}
}

// send waits for a slot; errChannelClosed once the receiver is gone.
func (c *boundedChannel[T]) send(ctx context.Context, value T) error {
	return c.waitFor(ctx, func() { c.out <- value })
}

// reserve waits for a slot and holds it for the returned permit (Rust:
// Sender::reserve); errChannelClosed once the receiver is gone, ctx.Err()
// once ctx ends. A caller reserves before it records anything the value
// reports, so a failed reservation leaves nothing recorded.
func (c *boundedChannel[T]) reserve(ctx context.Context) (*boundedPermit[T], error) {
	if err := c.waitFor(ctx, func() { c.reserved++ }); err != nil {
		return nil, err
	}
	return &boundedPermit[T]{channel: c}, nil
}

// useLocked marks the permit used, panicking on a second use.
func (p *boundedPermit[T]) useLocked() {
	if p.used {
		panic("bounded channel permit used twice")
	}
	p.used = true
	p.channel.reserved--
}

// send queues value in the reserved slot without waiting.
func (p *boundedPermit[T]) send(value T) {
	c := p.channel
	c.mu.Lock()
	p.useLocked()
	if c.isClosedLocked() {
		// Rust's Permit::send to a dropped receiver drops the value, which
		// runs its Drop, here dropValue, outside the lock.
		c.notifyLocked()
		c.mu.Unlock()
		if c.dropValue != nil {
			c.dropValue(value)
		}
		return
	}
	defer c.mu.Unlock()
	// The reservation kept this slot free, so the send cannot wait.
	c.out <- value
}

// release gives the reserved slot back unused.
func (p *boundedPermit[T]) release() {
	c := p.channel
	c.mu.Lock()
	defer c.mu.Unlock()
	p.useLocked()
	c.notifyLocked()
}

// runtimeEventQueue is the runtime event channel (Rust: mpsc::channel of
// RuntimeEvent with capacity acpEventChannelCapacity). The ACP runtime, its
// terminals and the user shells send on it; the relay coordinator receives
// from receiver().
type runtimeEventQueue = boundedChannel[core.RuntimeEvent]

// runtimeEventPermit is one reserved slot of the runtime event channel.
type runtimeEventPermit = *boundedPermit[core.RuntimeEvent]

func newRuntimeEventQueue(capacity int) *runtimeEventQueue {
	return newBoundedChannel[core.RuntimeEvent](capacity)
}
