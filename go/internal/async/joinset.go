package async

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
)

// JoinResult is what one task of a JoinSet finished with: its value, or the
// error of a panic (Err) or an abort (ErrAborted).
type JoinResult[T any] struct {
	ID    uint64
	Value T
	Err   error
}

// ErrAborted is the Err of a JoinResult whose task was aborted.
var ErrAborted = errors.New("task aborted")

// AbortHandle aborts one task of a JoinSet (tokio's AbortHandle): the task's
// context is cancelled and its result reports ErrAborted.
type AbortHandle struct {
	id     uint64
	cancel context.CancelFunc
}

// NewAbortHandle is a handle that runs cancel, for a task that does not belong
// to a JoinSet (its ID is zero).
func NewAbortHandle(cancel context.CancelFunc) AbortHandle { return AbortHandle{cancel: cancel} }

// ID is the task's id within its JoinSet (tokio's task::Id).
func (h AbortHandle) ID() uint64 { return h.id }

// Abort cancels the task's context.
func (h AbortHandle) Abort() {
	if h.cancel != nil {
		h.cancel()
	}
}

// JoinSet is tokio's JoinSet: tasks started on it finish in any order and are
// collected one at a time; dropping the set (Close) aborts what is left.
type JoinSet[T any] struct {
	mu      sync.Mutex
	next    uint64
	running map[uint64]context.CancelFunc
	results *Unbounded[JoinResult[T]]
}

// NewJoinSet is an empty set.
func NewJoinSet[T any]() *JoinSet[T] {
	return &JoinSet[T]{running: map[uint64]context.CancelFunc{}, results: NewUnbounded[JoinResult[T]]()}
}

// Spawn starts work on its own goroutine under a context derived from parent;
// the returned handle aborts it.
func (s *JoinSet[T]) Spawn(parent context.Context, work func(ctx context.Context) T) AbortHandle {
	ctx, cancel := context.WithCancel(parent)
	s.mu.Lock()
	id := s.next
	s.next++
	s.running[id] = cancel
	s.mu.Unlock()
	go func() {
		result := JoinResult[T]{ID: id}
		defer func() {
			if panicked := CapturePanic(recover()); panicked != nil {
				slog.Error("a task panicked", "panic", panicked.Error(), "stack", panicked.Stack)
				result.Err = fmt.Errorf("task panicked: %v", panicked)
			}
			if result.Err == nil && ctx.Err() != nil {
				result.Err = ErrAborted
			}
			_ = s.results.Send(result)
		}()
		result.Value = work(ctx)
	}()
	return AbortHandle{id: id, cancel: cancel}
}

// Len is the number of tasks not yet collected.
func (s *JoinSet[T]) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.running)
}

// IsEmpty reports whether no task is left to collect.
func (s *JoinSet[T]) IsEmpty() bool { return s.Len() == 0 }

// JoinNext waits for the next task to finish; false when the set is empty or
// ctx ended.
func (s *JoinSet[T]) JoinNext(ctx context.Context) (JoinResult[T], bool) {
	if s.IsEmpty() {
		return JoinResult[T]{}, false
	}
	result, ok := s.results.Recv(ctx)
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

// AbortAll cancels every task still running; their results still arrive
// through JoinNext.
func (s *JoinSet[T]) AbortAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, cancel := range s.running {
		cancel()
	}
}
