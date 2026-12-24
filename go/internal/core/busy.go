package core

import (
	"context"
	"fmt"
	"time"
)

// busyRetryLimit is how long an operation refused because another process
// holds the file is repeated: the time Go's own toolchain allows
// (arbitraryTimeout in cmd/internal/robustio).
const busyRetryLimit = 2 * time.Second

// RetryWhileBusy is RetryWhileBusyContext for work that cannot be cancelled.
func RetryWhileBusy(operation func() error) error {
	return RetryWhileBusyContext(context.Background(), operation)
}

// RetryWhileBusyContext repeats an operation Windows refuses while another
// process, often a virus scanner reading a file just written, holds a handle on
// it, for up to busyRetryLimit. No other system refuses one for that, so there
// the operation runs once. No attempt starts once ctx is done, and a wait that
// ctx ends reports both ctx's error and the refusal.
func RetryWhileBusyContext(ctx context.Context, operation func() error) error {
	return retryWhile(ctx, heldByAnotherProcess, operation)
}

func retryWhile(ctx context.Context, busy func(error) bool, operation func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline := time.Now().Add(busyRetryLimit)
	wait := time.Millisecond
	for {
		err := operation()
		if err == nil || !busy(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
		// Asked after either, because select may take the timer when both are
		// ready.
		if cancelled := ctx.Err(); cancelled != nil {
			return fmt.Errorf("%w while another process held the file: %w", cancelled, err)
		}
		wait = min(2*wait, 100*time.Millisecond)
	}
}
