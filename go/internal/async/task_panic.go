package async

import (
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"strings"
)

// TaskPanic is a recovered panic together with where it began. A goroutine
// that hands its panic to another one, which panics again with it, carries it
// as a *TaskPanic: the second goroutine's own stack does not name the failure
// (#2417).
type TaskPanic struct {
	// Value is what the task panicked with.
	Value any
	// Stack is the stack of the goroutine the panic began on.
	Stack string
	// Location is the file:line that panicked, empty when unknown.
	Location string
}

// CapturePanic is what recover returned with the stack it began on; nil when
// nothing was recovered. A panic that was carried here keeps its first stack.
// Call it in the deferred function that recovered, while that stack still
// exists.
func CapturePanic(recovered any) *TaskPanic {
	if recovered == nil {
		return nil
	}
	if carried, ok := recovered.(*TaskPanic); ok {
		return carried
	}
	return &TaskPanic{Value: recovered, Stack: string(debug.Stack()), Location: panicLocation()}
}

// PanicAsError reports a recovered task panic and returns only its value
// in the error a caller can show to a person.
func PanicAsError(recovered any) error {
	panicked := CapturePanic(recovered)
	slog.Error("a task panicked", "panic", panicked.Error(), "stack", panicked.Stack)
	return reportedTaskPanic{text: fmt.Sprintf("task panicked: %v", panicked)}
}

type reportedTaskPanic struct{ text string }

func (p reportedTaskPanic) Error() string { return p.text }

// IsReportedTaskPanic reports whether err consists entirely of task panics
// already logged by PanicAsError.
func IsReportedTaskPanic(err error) bool {
	switch e := err.(type) {
	case reportedTaskPanic:
		return true
	case interface{ Unwrap() error }:
		return IsReportedTaskPanic(e.Unwrap())
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		for _, cause := range causes {
			if !IsReportedTaskPanic(cause) {
				return false
			}
		}
		return len(causes) > 0
	default:
		return false
	}
}

// Error is the panic's value alone. The stack belongs in the log, not in text
// a person reads.
func (p *TaskPanic) Error() string { return fmt.Sprint(p.Value) }

// panicLocation is where the panic being recovered was raised: the first
// frame below the runtime's panic machinery.
func panicLocation() string {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	panicking := false
	for {
		frame, more := frames.Next()
		if panicking && !strings.HasPrefix(frame.Function, "runtime.") {
			return fmt.Sprintf("%s:%d", frame.File, frame.Line)
		}
		if frame.Function == "runtime.gopanic" {
			panicking = true
		}
		if !more {
			return ""
		}
	}
}
