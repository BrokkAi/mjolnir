package async

import (
	"context"
	"sync"
	"sync/atomic"
)

// OnceLock is `std::sync::OnceLock`: set once, read by many.
type OnceLock[T any] struct{ value atomic.Pointer[T] }

// Set stores value if none is set; false when one was already set.
func (o *OnceLock[T]) Set(value T) bool { return o.value.CompareAndSwap(nil, &value) }

// Get is the value, if set.
func (o *OnceLock[T]) Get() (T, bool) {
	if p := o.value.Load(); p != nil {
		return *p, true
	}
	var zero T
	return zero, false
}

// OnceCell is tokio's `OnceCell<T>`: the first caller of GetOrInit runs the
// initializer while later callers wait for it; an initializer that is
// abandoned (its future dropped) leaves the cell empty for the next caller.
type OnceCell[T any] struct {
	mu      sync.Mutex
	value   *T
	running chan struct{}
}

// GetOrInit returns the cell's value, running init if the cell is empty and
// nobody is initializing it. init returns completed false when it was
// abandoned (ctx ended) and its value must not be stored; GetOrInit then
// returns ok false. It also returns ok false when ctx ends while waiting for
// another caller's initializer.
func (c *OnceCell[T]) GetOrInit(ctx context.Context, init func(ctx context.Context) (value T, completed bool)) (value T, ok bool) {
	for {
		c.mu.Lock()
		if c.value != nil {
			value = *c.value
			c.mu.Unlock()
			return value, true
		}
		if c.running != nil {
			running := c.running
			c.mu.Unlock()
			select {
			case <-running:
				continue
			case <-ctx.Done():
				return value, false
			}
		}
		running := make(chan struct{})
		c.running = running
		c.mu.Unlock()
		return c.initialize(ctx, running, init)
	}
}

// initialize runs init as the cell's one initializer, whose claim is running.
// The cell is released and the waiters woken on every exit, a panic in init
// included: tokio drops the abandoned initializer's permit, so the cell stays
// empty for the next caller rather than blocking everyone.
func (c *OnceCell[T]) initialize(ctx context.Context, running chan struct{}, init func(ctx context.Context) (value T, completed bool)) (T, bool) {
	var result T
	completed := false
	defer func() {
		c.mu.Lock()
		c.running = nil
		if completed {
			c.value = &result
		}
		close(running)
		c.mu.Unlock()
	}()
	result, completed = init(ctx)
	return result, completed
}
