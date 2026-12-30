package async

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestJoinSetReportsPanicWithoutWrappingPayload(t *testing.T) {
	set := NewJoinSet[int]()
	set.Spawn(t.Context(), func(context.Context) int { panic(context.Canceled) })
	result, ok := set.JoinNext(t.Context())
	if !ok || !IsReportedTaskPanic(result.Err) {
		t.Fatalf("expected a reported panic, got %+v, ok=%v", result, ok)
	}
	if got := result.Err.Error(); got != "task panicked: context canceled" {
		t.Fatalf("unexpected panic text %q", got)
	}
	if errors.Is(result.Err, context.Canceled) || errors.Unwrap(result.Err) != nil {
		t.Fatal("reported panic exposed its payload")
	}
}

type emptyMultiError struct{}

func (emptyMultiError) Error() string   { return "empty" }
func (emptyMultiError) Unwrap() []error { return nil }

func TestIsReportedTaskPanic(t *testing.T) {
	captured := CapturePanic("failed")
	reported := PanicAsError(captured)
	wrapped := fmt.Errorf("dispatch: %w", reported)
	ordinary := errors.New("failed")
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"reported", reported, true},
		{"wrapped", wrapped, true},
		{"nested", fmt.Errorf("batch: %w", errors.Join(wrapped, reported)), true},
		{"nil", nil, false},
		{"ordinary", ordinary, false},
		{"same text", errors.New(reported.Error()), false},
		{"unreported", captured, false},
		{"empty", emptyMultiError{}, false},
		{"mixed", errors.Join(reported, ordinary), false},
		{"nested mixed", fmt.Errorf("%w and %w", errors.Join(ordinary, reported), wrapped), false},
	} {
		if got := IsReportedTaskPanic(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
