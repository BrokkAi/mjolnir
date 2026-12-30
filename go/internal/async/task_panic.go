package async

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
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
	// PC is the raw return PC of the first Mjolnir frame at the panic.
	PC uintptr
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
	location, pc := panicOrigin()
	return &TaskPanic{Value: recovered, Stack: string(debug.Stack()), Location: location, PC: pc}
}

// PanicAsError reports a recovered task panic and returns only its value
// in the error a caller can show to a person.
func PanicAsError(recovered any) error {
	panicked := CapturePanic(recovered)
	ctx := context.Background()
	h := slog.Default().Handler()
	if h.Enabled(ctx, slog.LevelError) {
		pc := panicked.PC
		if pc == 0 {
			var pcs [1]uintptr
			runtime.Callers(1, pcs[:])
			pc = pcs[0]
		}
		record := slog.NewRecord(time.Now(), slog.LevelError, "a task panicked", pc)
		record.AddAttrs(slog.String("panic", panicked.Error()), slog.String("stack", panicked.Stack))
		_ = h.Handle(ctx, record)
	}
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

// Keep the original location even for a library panic, but attribute its
// log record to the Mjolnir caller. slog needs the unadjusted return PC.
func panicOrigin() (string, uintptr) {
	var pcs [64]uintptr
	n := runtime.Callers(1, pcs[:])
	var location string
	panicking := false
	for _, pc := range pcs[:n] {
		frame, _ := runtime.CallersFrames([]uintptr{pc}).Next()
		if !panicking {
			panicking = frame.Function == "runtime.gopanic"
			continue
		}
		if location == "" && !strings.HasPrefix(frame.Function, "runtime.") {
			location = fmt.Sprintf("%s:%d", frame.File, frame.Line)
		}
		if strings.HasPrefix(frame.Function, "github.com/BrokkAi/mjolnir/go/") {
			return location, pc
		}
	}
	return location, 0
}
