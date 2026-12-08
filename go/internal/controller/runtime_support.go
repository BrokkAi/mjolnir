// Go support for the Rust lock and notification idioms mj-controller uses
// (std and tokio `Mutex`/`RwLock` that own their data, tokio `Notify` and
// `Semaphore`). It has no Rust counterpart: the declared files use these types
// where the Rust source names the std or tokio ones, so every body agent reads
// the same semantics. Channels, one-shots, watches, join sets and join
// handles come from `sessionruntime` and `core` (see its runtime_support.go).
//
// Ownership rules the bodies follow (AGENTS.md "Concurrency"): one goroutine
// owns each piece of state and everything else asks it; no state is shared
// through locks except the explicit `Arc<Mutex<..>>` fields of the Rust source,
// which become a Mutex[T] holding the data they guard.

package controller

import (
	"context"
	"sync"
)

// Mutex is Rust's `Mutex<T>` (std and tokio): a lock that owns the data it
// guards. Lock returns the guarded value; the caller must Unlock.
type Mutex[T any] struct {
	mu    sync.Mutex
	value T
}

// NewMutex is `Mutex::new(value)`.
func NewMutex[T any](value T) *Mutex[T] { return &Mutex[T]{value: value} }

// Lock takes the lock and returns the guarded value.
func (m *Mutex[T]) Lock() *T {
	m.mu.Lock()
	return &m.value
}

// TryLock is `try_lock`: nil, false when the lock is held.
func (m *Mutex[T]) TryLock() (*T, bool) {
	if !m.mu.TryLock() {
		return nil, false
	}
	return &m.value, true
}

// Unlock releases the lock taken by Lock.
func (m *Mutex[T]) Unlock() { m.mu.Unlock() }

// With runs fn with the lock held.
func (m *Mutex[T]) With(fn func(*T)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn(&m.value)
}

// RwLock is Rust's `RwLock<T>`: a reader/writer lock that owns its data.
type RwLock[T any] struct {
	mu    sync.RWMutex
	value T
}

// NewRwLock is `RwLock::new(value)`.
func NewRwLock[T any](value T) *RwLock[T] { return &RwLock[T]{value: value} }

// RLock takes a shared lock and returns the guarded value; the caller must
// not modify it and must RUnlock.
func (l *RwLock[T]) RLock() *T {
	l.mu.RLock()
	return &l.value
}

// RUnlock releases a shared lock.
func (l *RwLock[T]) RUnlock() { l.mu.RUnlock() }

// TryRLock is `try_read`: nil, false when the exclusive lock is held. The
// caller must RUnlock after a success.
func (l *RwLock[T]) TryRLock() (*T, bool) {
	if !l.mu.TryRLock() {
		return nil, false
	}
	return &l.value, true
}

// Lock takes the exclusive lock and returns the guarded value.
func (l *RwLock[T]) Lock() *T {
	l.mu.Lock()
	return &l.value
}

// Unlock releases the exclusive lock.
func (l *RwLock[T]) Unlock() { l.mu.Unlock() }

// TryLock is `try_write`: nil, false when any lock is held.
func (l *RwLock[T]) TryLock() (*T, bool) {
	if !l.mu.TryLock() {
		return nil, false
	}
	return &l.value, true
}

// Notify is tokio's `Notify`: NotifyOne stores at most one permit for the next
// waiter; NotifyWaiters wakes the waiters that exist now and stores nothing.
type Notify struct {
	mu      sync.Mutex
	permit  bool
	waiters []chan struct{}
}

// NewNotify is `Notify::new()`.
func NewNotify() *Notify { return &Notify{} }

// NotifyOne wakes one waiter, or stores a permit for the next one.
func (n *Notify) NotifyOne() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.waiters) > 0 {
		w := n.waiters[0]
		n.waiters = n.waiters[1:]
		close(w)
		return
	}
	n.permit = true
}

// NotifyWaiters wakes every current waiter.
func (n *Notify) NotifyWaiters() {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, w := range n.waiters {
		close(w)
	}
	n.waiters = nil
}

// Notified waits for a notification; it fails with ctx's error when ctx ends
// first.
func (n *Notify) Notified(ctx context.Context) error {
	n.mu.Lock()
	if n.permit {
		n.permit = false
		n.mu.Unlock()
		return nil
	}
	w := make(chan struct{})
	n.waiters = append(n.waiters, w)
	n.mu.Unlock()
	select {
	case <-w:
		return nil
	case <-ctx.Done():
		n.mu.Lock()
		defer n.mu.Unlock()
		for i, x := range n.waiters {
			if x == w {
				n.waiters = append(n.waiters[:i], n.waiters[i+1:]...)
				return ctx.Err()
			}
		}
		// A notification raced the cancellation: it was delivered.
		return nil
	}
}

// Semaphore is tokio's `Semaphore`.
type Semaphore struct {
	mu      sync.Mutex
	permits int
	waiters []chan struct{}
}

// SemaphorePermit is one acquired permit; Release returns it.
type SemaphorePermit struct {
	sem  *Semaphore
	once sync.Once
}

// NewSemaphore is `Semaphore::new(permits)`.
func NewSemaphore(permits int) *Semaphore { return &Semaphore{permits: permits} }

// Acquire waits for a permit; it fails with ctx's error when ctx ends first.
func (s *Semaphore) Acquire(ctx context.Context) (*SemaphorePermit, error) {
	s.mu.Lock()
	if s.permits > 0 {
		s.permits--
		s.mu.Unlock()
		return &SemaphorePermit{sem: s}, nil
	}
	w := make(chan struct{})
	s.waiters = append(s.waiters, w)
	s.mu.Unlock()
	select {
	case <-w:
		return &SemaphorePermit{sem: s}, nil
	case <-ctx.Done():
		s.mu.Lock()
		for i, x := range s.waiters {
			if x == w {
				s.waiters = append(s.waiters[:i], s.waiters[i+1:]...)
				s.mu.Unlock()
				return nil, ctx.Err()
			}
		}
		s.mu.Unlock()
		// The permit was handed over as the context ended: give it back.
		s.release()
		return nil, ctx.Err()
	}
}

// TryAcquire is `try_acquire`: nil, false when no permit is free.
func (s *Semaphore) TryAcquire() (*SemaphorePermit, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.permits == 0 {
		return nil, false
	}
	s.permits--
	return &SemaphorePermit{sem: s}, true
}

// AddPermits is `add_permits`.
func (s *Semaphore) AddPermits(n int) {
	for i := 0; i < n; i++ {
		s.release()
	}
}

// AvailablePermits is `available_permits`.
func (s *Semaphore) AvailablePermits() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.permits
}

func (s *Semaphore) release() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.waiters) > 0 {
		w := s.waiters[0]
		s.waiters = s.waiters[1:]
		close(w)
		return
	}
	s.permits++
}

// Release returns the permit; it is a no-op after the first call (Rust drops
// the permit once).
func (p *SemaphorePermit) Release() { p.once.Do(p.sem.release) }
