// Port of mj-worker/src/relay/writer.rs.
//
// Serialized ownership of the durable relay. One goroutine owns the
// DurableRelay: every change and every read of it is a command the goroutine
// runs in the order it was submitted, and the caller waits for the reply.
// Nothing else holds a pointer to the relay, so there is no lock to take, no
// guard to forget to release and no second view of the same fact.
//
// Rust runs the owner on a dedicated OS thread so that Tokio workers never
// block on it. Go has no such split: a caller blocks its own goroutine on the
// reply, which is what Rust's `*_blocking` variants do, so Go has one form of
// each operation where Rust has an `async` and a blocking one.

package worker

import (
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
)

// RelayWriterClosed is the error of an operation submitted to a writer that
// has stopped, or that stopped before it answered.
type RelayWriterClosed struct{}

func (RelayWriterClosed) Error() string { return "relay writer closed" }

// relayWriterCommand is one request to the writer: a *relayWrite,
// *relayWriteDetached, *relayRead or *relayPauseIf.
type relayWriterCommand interface{ isRelayWriterCommand() }

// relayWrite changes the relay. op returns the reply to deliver, which the
// writer sends after it has published the drain gate and counted the release,
// so a caller that wakes on its reply sees both.
type relayWrite struct{ op func(*DurableRelay) func() }

// relayWriteDetached is a write nobody waits for.
type relayWriteDetached struct{ op func(*DurableRelay) }

// relayRead reads the relay: it publishes nothing and is not counted.
type relayRead struct{ op func(*DurableRelay) }

// relayPauseIf asks the writer to run predicate and, when it is true, to stop
// serving until resume closes. ack carries the predicate's answer.
type relayPauseIf struct {
	predicate func(*DurableRelay) bool
	ack       chan bool
	resume    chan struct{}
}

func (*relayWrite) isRelayWriterCommand()         {}
func (*relayWriteDetached) isRelayWriterCommand() {}
func (*relayRead) isRelayWriterCommand()          {}
func (*relayPauseIf) isRelayWriterCommand()       {}

// relayWriterQueue is Rust's tokio unbounded channel to the writer: sending
// never waits and never fails for want of room, and it fails only when the
// writer has stopped. Rust bounds nothing here either, so this does not.
type relayWriterQueue struct {
	mu    sync.Mutex
	items []relayWriterCommand
	// senderClosed is set when the cell drops its sender: the writer serves
	// what is queued and stops.
	senderClosed bool
	// receiverGone is set when the writer has stopped: sends fail.
	receiverGone bool
	wake         chan struct{}
}

func newRelayWriterQueue() *relayWriterQueue {
	return &relayWriterQueue{wake: make(chan struct{}, 1)}
}

func (q *relayWriterQueue) send(command relayWriterCommand) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.senderClosed || q.receiverGone {
		return RelayWriterClosed{}
	}
	q.items = append(q.items, command)
	select {
	case q.wake <- struct{}{}:
	default:
	}
	return nil
}

// closeSender is dropping the sender: the writer drains the queue, then stops.
func (q *relayWriterQueue) closeSender() {
	q.mu.Lock()
	q.senderClosed = true
	q.mu.Unlock()
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// stopReceiving is the writer going away: later sends fail.
func (q *relayWriterQueue) stopReceiving() {
	q.mu.Lock()
	q.receiverGone = true
	q.items = nil
	q.mu.Unlock()
}

// receive blocks for the next command; ok is false once the sender is closed
// and the queue is empty (Rust's `blocking_recv` returning None).
func (q *relayWriterQueue) receive() (relayWriterCommand, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			command := q.items[0]
			q.items[0] = nil
			q.items = q.items[1:]
			q.mu.Unlock()
			return command, true
		}
		closed := q.senderClosed
		q.mu.Unlock()
		if closed {
			return nil, false
		}
		<-q.wake
	}
}

// relayWriter is the owner goroutine's handle: its queue and the channel
// closed when it has stopped, however it stopped.
type relayWriter struct {
	queue  *relayWriterQueue
	exited chan struct{}
}

// spawnRelayWriter starts the goroutine that owns relay (Rust's
// `writer::spawn`). After every write it publishes the drain gate and counts
// the release before it delivers the reply.
func spawnRelayWriter(relay *DurableRelay, gate *atomic.Pointer[drainGateSnapshot], released *relayReleaseWatch) *relayWriter {
	writer := &relayWriter{queue: newRelayWriterQueue(), exited: make(chan struct{})}
	go writer.run(relay, gate, released)
	return writer
}

func (w *relayWriter) run(relay *DurableRelay, gate *atomic.Pointer[drainGateSnapshot], released *relayReleaseWatch) {
	defer close(w.exited)
	finished := false
	defer func() {
		// A writer that stops without having drained its queue died inside
		// an operation: a panic, or runtime.Goexit from a failed test
		// assertion. Rust's thread unwinds the same way, dropping the reply
		// senders so every waiter sees the writer closed, and reports it when
		// the cell joins the thread. Here the report is made at once.
		if recovered := recover(); recovered != nil {
			slog.Error("relay writer panicked", "panic", recovered, "stack", string(debug.Stack()))
		} else if !finished {
			slog.Error("relay writer stopped inside an operation")
		}
		w.queue.stopReceiving()
	}()
	for {
		command, ok := w.queue.receive()
		if !ok {
			finished = true
			return
		}
		switch command := command.(type) {
		case *relayWrite:
			reply := command.op(relay)
			publishRelayWrite(relay, gate, released)
			reply()
		case *relayWriteDetached:
			command.op(relay)
			publishRelayWrite(relay, gate, released)
		case *relayRead:
			command.op(relay)
		case *relayPauseIf:
			pause := command.predicate(relay)
			command.ack <- pause
			if pause {
				<-command.resume
			}
		}
	}
}

// publishWrite is what every write ends with, run by the writer: the drain
// gate is republished when its facts changed (an unchanged relay keeps the
// same pointer), and the release is counted, which wakes the connections
// waiting for a change.
func publishRelayWrite(relay *DurableRelay, gate *atomic.Pointer[drainGateSnapshot], released *relayReleaseWatch) {
	if next := relay.drainGateSnapshot(); *gate.Load() != next {
		// A new snapshot is allocated only when the facts changed.
		changed := next
		gate.Store(&changed)
	}
	released.bump()
}

// relayReply is the oneshot a caller waits on: the value, or the writer
// having stopped before it answered.
type relayReply[T any] struct {
	value  chan T
	exited <-chan struct{}
}

func newRelayReply[T any](writer *relayWriter) *relayReply[T] {
	return &relayReply[T]{value: make(chan T, 1), exited: writer.exited}
}

func (r *relayReply[T]) wait() (T, error) {
	select {
	case value := <-r.value:
		return value, nil
	case <-r.exited:
		// The answer may have been sent just before the writer stopped.
		select {
		case value := <-r.value:
			return value, nil
		default:
			var zero T
			return zero, RelayWriterClosed{}
		}
	}
}

func (c *RelayCell) submit(command relayWriterCommand) error {
	if c.writer == nil {
		return RelayWriterClosed{}
	}
	return c.writer.queue.send(command)
}

// RelayTryWriteValue runs f on the writer and returns its result, or
// RelayWriterClosed when the writer has stopped (Rust's `try_write`).
func RelayTryWriteValue[R any](c *RelayCell, f func(*DurableRelay) R) (R, error) {
	var zero R
	if c.writer == nil {
		return zero, RelayWriterClosed{}
	}
	reply := newRelayReply[R](c.writer)
	if err := c.submit(&relayWrite{op: func(relay *DurableRelay) func() {
		result := f(relay)
		return func() { reply.value <- result }
	}}); err != nil {
		return zero, err
	}
	return reply.wait()
}

// RelayWriteValue is RelayTryWriteValue for a caller that cannot go on
// without the relay: a closed writer panics (Rust's `write`).
func RelayWriteValue[R any](c *RelayCell, f func(*DurableRelay) R) R {
	result, err := RelayTryWriteValue(c, f)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// RelayTryReadValue runs f on the writer without counting a change and
// returns its result (Rust's `try_read`).
func RelayTryReadValue[R any](c *RelayCell, f func(*DurableRelay) R) (R, error) {
	var zero R
	if c.writer == nil {
		return zero, RelayWriterClosed{}
	}
	reply := newRelayReply[R](c.writer)
	if err := c.submit(&relayRead{op: func(relay *DurableRelay) { reply.value <- f(relay) }}); err != nil {
		return zero, err
	}
	return reply.wait()
}

// RelayReadValue is RelayTryReadValue that panics on a closed writer (Rust's
// `read`).
func RelayReadValue[R any](c *RelayCell, f func(*DurableRelay) R) R {
	result, err := RelayTryReadValue(c, f)
	if err != nil {
		panic(err.Error())
	}
	return result
}

// relayResult is the value and the error a fallible operation on the writer
// returns together, for the one result the writer's reply carries.
type relayResult[T any] struct {
	value T
	err   error
}

// RelayWriteResult runs a fallible change on the writer (Rust's
// `write(...)` of a closure returning a Result): the error is the closure's;
// a closed writer panics.
func RelayWriteResult[T any](c *RelayCell, f func(*DurableRelay) (T, error)) (T, error) {
	result := RelayWriteValue(c, func(relay *DurableRelay) relayResult[T] {
		value, err := f(relay)
		return relayResult[T]{value, err}
	})
	return result.value, result.err
}

// RelayReadResult runs a fallible read on the writer; a closed writer panics.
func RelayReadResult[T any](c *RelayCell, f func(*DurableRelay) (T, error)) (T, error) {
	result := RelayReadValue(c, func(relay *DurableRelay) relayResult[T] {
		value, err := f(relay)
		return relayResult[T]{value, err}
	})
	return result.value, result.err
}

// TryWrite is RelayTryWriteValue for a change with no result.
func (c *RelayCell) TryWrite(f func(*DurableRelay)) error {
	_, err := RelayTryWriteValue(c, func(relay *DurableRelay) struct{} {
		f(relay)
		return struct{}{}
	})
	return err
}

// Write is RelayWriteValue for a change with no result.
func (c *RelayCell) Write(f func(*DurableRelay)) {
	RelayWriteValue(c, func(relay *DurableRelay) struct{} {
		f(relay)
		return struct{}{}
	})
}

// TryRead is RelayTryReadValue for a read with no result.
func (c *RelayCell) TryRead(f func(*DurableRelay)) error {
	_, err := RelayTryReadValue(c, func(relay *DurableRelay) struct{} {
		f(relay)
		return struct{}{}
	})
	return err
}

// Read is RelayReadValue for a read with no result.
func (c *RelayCell) Read(f func(*DurableRelay)) {
	RelayReadValue(c, func(relay *DurableRelay) struct{} {
		f(relay)
		return struct{}{}
	})
}

// RelayWriterPause is the writer held still by PauseIf. The writer serves
// nothing until it is released.
type RelayWriterPause struct {
	resume chan struct{}
	once   sync.Once
}

// Release lets the writer go on (Rust drops the pause).
func (p *RelayWriterPause) Release() {
	p.once.Do(func() { close(p.resume) })
}

// PauseIf runs predicate on the writer, in order with the writes, and when it
// is true holds the writer until the returned pause is released: nothing can
// change the relay in between. It is nil when predicate was false. A closed
// writer panics.
func (c *RelayCell) PauseIf(predicate func(*DurableRelay) bool) *RelayWriterPause {
	if c.writer == nil {
		panic(RelayWriterClosed{}.Error())
	}
	ack := make(chan bool, 1)
	resume := make(chan struct{})
	if err := c.submit(&relayPauseIf{predicate: predicate, ack: ack, resume: resume}); err != nil {
		panic(err.Error())
	}
	select {
	case pause := <-ack:
		if !pause {
			return nil
		}
		return &RelayWriterPause{resume: resume}
	case <-c.writer.exited:
		select {
		case pause := <-ack:
			if !pause {
				return nil
			}
			return &RelayWriterPause{resume: resume}
		default:
			panic(RelayWriterClosed{}.Error())
		}
	}
}

// WriteDetached queues a change nobody waits for. A closed writer is logged.
func (c *RelayCell) WriteDetached(f func(*DurableRelay)) {
	if err := c.submit(&relayWriteDetached{op: f}); err != nil {
		slog.Error("relay writer closed during detached write")
	}
}

// Close drops the cell's sender, as dropping the Rust cell does: the writer
// serves what is queued, stops, and Close waits for it. It must not be called
// from an operation running on the writer.
func (c *RelayCell) Close() {
	if c.writer == nil {
		return
	}
	c.writer.queue.closeSender()
	<-c.writer.exited
}
