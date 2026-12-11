package core

import "errors"

// ErrRetryScheduled identifies a cleanup durably scheduled for automatic retry.
var ErrRetryScheduled = errors.New("cleanup retry scheduled")

type retryScheduledError struct{ err error }

func (e *retryScheduledError) Error() string        { return e.err.Error() }
func (e *retryScheduledError) Unwrap() error        { return e.err }
func (e *retryScheduledError) Is(target error) bool { return target == ErrRetryScheduled }

// RetryScheduled preserves the error text while marking its durable retry.
func RetryScheduled(err error) error {
	if err == nil {
		return nil
	}
	return &retryScheduledError{err: err}
}
