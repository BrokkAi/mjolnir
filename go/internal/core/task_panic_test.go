package core

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
)

// panicInATask panics in Go code, not on a memory fault: Windows writes the
// record of a fault on the goroutine's own stack, where it does not fit a new
// one on some processors, and the Go runtime then dies (golang/go#81238).
//
//go:noinline
func panicInATask() int {
	var missing []int
	return missing[0]
}

// Hard-won: #2417: a wake panicked and the log did not say where, because the panic had changed goroutines before its stack was read.
func TestAPanickedTaskLogsTheStackItBeganOn(t *testing.T) {
	const value = "runtime error: index out of range [0] with length 0"
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	joined := func(handle *JoinHandle[int]) error {
		_, err := handle.Join(context.Background())
		return err
	}
	check := func(name, want string, run func() error) {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			// The error can reach a person, so it carries no stack.
			if err := run(); err == nil || err.Error() != want {
				t.Fatalf("the task ended with %v, want %q", err, want)
			}
			text := logs.String()
			if strings.Count(text, "level=ERROR") != 1 ||
				!strings.Contains(text, `panic="`+value+`"`) ||
				!strings.Contains(text, "stack=") ||
				!strings.Contains(text, "core.panicInATask(") {
				t.Fatalf("want one ERROR line that names the function that panicked:\n%s", text)
			}
		})
	}
	const taskError = "task panicked: " + value
	check("on its own goroutine", taskError, func() error { return joined(Spawn(panicInATask)) })
	check("carried once", taskError, func() error {
		return joined(SpawnOffAsyncWorkers(func(context.Context) int { return panicInATask() }))
	})
	check("carried twice", taskError, func() error {
		return joined(SpawnOffAsyncWorkers(func(context.Context) int {
			value, _ := BlockOn(func(context.Context) int { return panicInATask() })
			return value
		}))
	})
	check("in a join set", taskError, func() error {
		set := async.NewJoinSet[int]()
		set.Spawn(context.Background(), func(context.Context) int { return panicInATask() })
		result, _ := set.JoinNext(context.Background())
		return result.Err
	})
	check("file read", "read config panicked", func() error {
		_, err := FileReadOffRuntime(context.Background(), "read config", func() (int, error) {
			return BlockOn(func(context.Context) int { return panicInATask() })
		})
		return err
	})
	check("concurrent command", "concurrent command thread panicked: "+value, func() error {
		group := new(uint32)
		plan := CommandPlan{Commands: []CommandSpec{
			{Program: "panic", ParallelGroup: group},
			{Program: "ok", ParallelGroup: group},
		}}
		_, err := plan.ExecuteConcurrent(panickingExecutor{})
		return err
	})

	// A process that ends with a carried panic reports the first stack too.
	t.Setenv("RUST_LIB_BACKTRACE", "0")
	defer func() {
		report := PanicReport(recover())
		if !strings.Contains(report, "task_panic_test.go:") || !strings.Contains(report, value) || !strings.Contains(report, "core.panicInATask(") {
			t.Errorf("the last words do not say where the panic began:\n%s", report)
		}
	}()
	_, _ = BlockOn(func(context.Context) int { return panicInATask() })
}

type panickingExecutor struct{ CommandExecutor }

func (panickingExecutor) Execute(command *CommandSpec) (CommandOutput, error) {
	if command.Program == "panic" {
		panicInATask()
	}
	return CommandOutput{}, nil
}
