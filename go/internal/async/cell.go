package async

import (
	"context"
	"sync"
)

// WatchCell is tokio's watch channel: one current value whose readers are told
// when it changes.
//
// Wake-up channels are made by the readers that wait on them, never by
// SendReplace: a process-wide watch is shared by goroutines inside and
// outside synctest bubbles, and a goroutine waits durably in a bubble only on
// channels made inside it.
type WatchCell[T any] struct {
	mu    sync.Mutex
	value T
	// version counts the values sent, so a receiver that keeps the version
	// it last read knows whether it has seen the current value
	// (watch::Receiver::has_changed).
	version uint64
	// closed is set by Close: the sending side is gone.
	closed bool
	// changed is the channel Changed hands out until the next SendReplace;
	// nil until a reader asks for it.
	changed chan struct{}
	// subscribers are the reader-owned channels handed out by Subscribe.
	subscribers map[chan struct{}]struct{}
}

// NewWatchCell is a cell holding initial.
func NewWatchCell[T any](initial T) *WatchCell[T] {
	return &WatchCell[T]{value: initial}
}

// Borrow is the current value.
func (w *WatchCell[T]) Borrow() T {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.value
}

// SendReplace stores value, wakes every waiter, and returns the old value.
func (w *WatchCell[T]) SendReplace(value T) T {
	w.mu.Lock()
	defer w.mu.Unlock()
	old := w.value
	w.value = value
	w.version++
	if w.changed != nil {
		close(w.changed)
		w.changed = nil
	}
	for subscriber := range w.subscribers {
		close(subscriber)
	}
	w.subscribers = nil
	return old
}

// SendModify changes the value in place and wakes every waiter, whether or
// not modify changed anything (tokio's send_modify).
func (w *WatchCell[T]) SendModify(modify func(*T)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	modify(&w.value)
	w.version++
	if w.changed != nil {
		close(w.changed)
		w.changed = nil
	}
	for subscriber := range w.subscribers {
		close(subscriber)
	}
	w.subscribers = nil
}

// SendIfModified changes the value in place and wakes every waiter only when
// modify reports true (tokio's send_if_modified); it returns that report.
func (w *WatchCell[T]) SendIfModified(modify func(*T) bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !modify(&w.value) {
		return false
	}
	w.version++
	if w.changed != nil {
		close(w.changed)
		w.changed = nil
	}
	for subscriber := range w.subscribers {
		close(subscriber)
	}
	w.subscribers = nil
	return true
}

// Changed is closed at the next SendReplace after this call. Readers share
// it until then.
func (w *WatchCell[T]) Changed() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		gone := make(chan struct{})
		close(gone)
		return gone
	}
	if w.changed == nil {
		w.changed = make(chan struct{})
	}
	return w.changed
}

// Subscribe is Changed with a channel of the caller's own, closed at the next
// SendReplace after this call; stop withdraws it. A reader of a process-wide
// watch subscribes, so the channel it waits on was made by its own goroutine
// and not by whichever goroutine asked first.
func (w *WatchCell[T]) Subscribe() (changed <-chan struct{}, stop func()) {
	subscriber := make(chan struct{})
	w.mu.Lock()
	if w.closed {
		// Nothing is ever sent again: the wait ends at once.
		close(subscriber)
	} else {
		if w.subscribers == nil {
			w.subscribers = map[chan struct{}]struct{}{}
		}
		w.subscribers[subscriber] = struct{}{}
	}
	w.mu.Unlock()
	return subscriber, func() {
		w.mu.Lock()
		delete(w.subscribers, subscriber)
		w.mu.Unlock()
	}
}

// Read is the current value with its version: the number of values sent so
// far, which a receiver compares with the one it last read to know whether
// the value is new to it, and whether the sending side is gone (Close).
func (w *WatchCell[T]) Read() (value T, version uint64, closed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.value, w.version, w.closed
}

// Close is the sending side going away (tokio: dropping the watch::Sender):
// the value stays readable, every waiter wakes, and no value is sent again.
func (w *WatchCell[T]) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	if w.changed != nil {
		close(w.changed)
		w.changed = nil
	}
	for subscriber := range w.subscribers {
		close(subscriber)
	}
	w.subscribers = nil
}

// WatchCellReader is one reader's place in a WatchCell: which value it last
// saw. The cell does not know its readers, so a reader has nothing to release
// and can be dropped anywhere.
type WatchCellReader[T any] struct {
	cell *WatchCell[T]
	// seen is guarded by the cell's lock.
	seen uint64
}

// Reader is a new reader that has seen the current value.
func (w *WatchCell[T]) Reader() *WatchCellReader[T] {
	w.mu.Lock()
	defer w.mu.Unlock()
	return &WatchCellReader[T]{cell: w, seen: w.version}
}

// Clone is another reader at the same place.
func (r *WatchCellReader[T]) Clone() *WatchCellReader[T] {
	r.cell.mu.Lock()
	defer r.cell.mu.Unlock()
	return &WatchCellReader[T]{cell: r.cell, seen: r.seen}
}

// Borrow is the current value, without marking it seen.
func (r *WatchCellReader[T]) Borrow() T { return r.cell.Borrow() }

// BorrowAndUpdate is the current value, marked as seen.
func (r *WatchCellReader[T]) BorrowAndUpdate() T {
	r.cell.mu.Lock()
	defer r.cell.mu.Unlock()
	r.seen = r.cell.version
	return r.cell.value
}

// MarkChanged makes the current value count as unseen.
func (r *WatchCellReader[T]) MarkChanged() {
	r.cell.mu.Lock()
	defer r.cell.mu.Unlock()
	if r.seen == r.cell.version {
		r.seen = r.cell.version - 1
	}
}

// HasChanged reports whether a value arrived since this reader last saw one;
// it fails with ErrChannelClosed when the sending side is gone and nothing is
// unseen.
func (r *WatchCellReader[T]) HasChanged() (bool, error) {
	r.cell.mu.Lock()
	defer r.cell.mu.Unlock()
	return r.hasChangedLocked()
}

func (r *WatchCellReader[T]) hasChangedLocked() (bool, error) {
	if r.seen != r.cell.version {
		return true, nil
	}
	if r.cell.closed {
		return false, ErrChannelClosed
	}
	return false, nil
}

// Changed waits for a value this reader has not seen and marks it seen. It
// fails with ErrChannelClosed when the sending side is gone, and with ctx's
// error when ctx ends first; a value that is already unseen wins over both.
func (r *WatchCellReader[T]) Changed(ctx context.Context) error {
	w := r.cell
	for {
		w.mu.Lock()
		if changed, err := r.hasChangedLocked(); changed || err != nil {
			r.seen = w.version
			w.mu.Unlock()
			return err
		}
		// The look and the subscription are one step, so no send falls
		// between them.
		sent := make(chan struct{})
		if w.subscribers == nil {
			w.subscribers = map[chan struct{}]struct{}{}
		}
		w.subscribers[sent] = struct{}{}
		w.mu.Unlock()
		select {
		case <-sent:
			// Whoever closed sent also dropped it from the subscribers.
		case <-ctx.Done():
			w.mu.Lock()
			delete(w.subscribers, sent)
			w.mu.Unlock()
			return ctx.Err()
		}
	}
}

// WaitFor waits until the current value satisfies keep and returns it. The
// current value counts at once, and every value looked at is marked seen. It
// fails as Changed does.
func (r *WatchCellReader[T]) WaitFor(ctx context.Context, keep func(T) bool) (T, error) {
	for {
		if value := r.BorrowAndUpdate(); keep(value) {
			return value, nil
		}
		if err := r.Changed(ctx); err != nil {
			var zero T
			return zero, err
		}
	}
}
