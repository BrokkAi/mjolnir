package core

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
