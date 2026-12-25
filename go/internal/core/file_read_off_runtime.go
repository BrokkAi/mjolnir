package core

import (
	"context"
	"fmt"
	"log/slog"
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
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					result = outcome{err: fmt.Errorf("%s panicked", name)}
				}
			}()
			value, err := read()
			result = outcome{value: value, err: err}
		}()
		select {
		case completed <- result:
		default:
		}
		select {
		case <-ctx.Done():
			if result.err != nil {
				slog.Warn("filesystem operation failed after its caller stopped", "error", result.err, "reader", name)
			}
		default:
		}
	}()
	select {
	case result := <-completed:
		return result.value, result.err
	case <-ctx.Done():
		return zero, fmt.Errorf("receive %s: %w", name, ctx.Err())
	}
}
