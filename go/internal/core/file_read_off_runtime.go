package core

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/BrokkAi/mjolnir/go/internal/async"
)

// FileReadOffRuntime runs a filesystem read on its own goroutine, so a
// canceled caller is not held by a stalled filesystem. Results and panics are
// reported even if the caller has stopped waiting. A caller already canceled
// starts no read.
func FileReadOffRuntime[T any](ctx context.Context, name string, read func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, fmt.Errorf("receive %s: %w", name, err)
	}
	type outcome struct {
		value T
		err   error
	}
	completed := make(chan outcome, 1)
	// The caller may stop waiting; this goroutine is deliberately not
	// joined, so a stalled filesystem holds only itself.
	go func() {
		var result outcome
		defer func() {
			p := async.CapturePanic(recover())
			if p != nil {
				slog.Error("filesystem read panicked", "reader", name, "panic", p.Error(), "stack", p.Stack)
				result.err = fmt.Errorf("%s panicked", name)
			}
			completed <- result
			if p == nil && result.err != nil && ctx.Err() != nil {
				slog.Warn("filesystem operation failed after its caller stopped", "error", result.err, "reader", name)
			}
		}()
		result.value, result.err = read()
	}()
	select {
	case result := <-completed:
		return result.value, result.err
	case <-ctx.Done():
		return zero, fmt.Errorf("receive %s: %w", name, ctx.Err())
	}
}
