package core

import "errors"

// CleanupError preserves a diagnostic's primary cause and its cleanup failure.
// Wrapped preserves the original error chain; classification also sees both causes.
type CleanupError struct {
	Message string
	Wrapped error
	Primary error
	Cleanup error
}

func (e *CleanupError) Error() string { return e.Message }
func (e *CleanupError) Unwrap() error { return e.Wrapped }
func (e *CleanupError) ClassificationCauses() []error {
	return []error{e.Primary, e.Cleanup}
}

// ErrRetryScheduled identifies cleanup that remains durable for automatic retry.
var ErrRetryScheduled = errors.New("cleanup retry scheduled")

type retryScheduledError struct{ err error }

func (e *retryScheduledError) Error() string        { return e.err.Error() }
func (e *retryScheduledError) Unwrap() error        { return e.err }
func (e *retryScheduledError) Is(target error) bool { return target == ErrRetryScheduled }

// RetryScheduled preserves the cleanup error text while marking its durable retry.
func RetryScheduled(err error) error {
	if err == nil {
		return nil
	}
	return &retryScheduledError{err: err}
}
