package core

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/async"
)

//go:noinline
func panicInATask() int {
	var missing *int
	return *missing
}

// Hard-won: #2417: a wake panicked and the log did not say where, because the panic had changed goroutines before its stack was read.
func TestAPanickedTaskLogsTheStackItBeganOn(t *testing.T) {
	const value = "runtime error: invalid memory address or nil pointer dereference"
	previous := slog.Default()
	t.Cleanup(func() { slog.SetDefault(previous) })
	joined := func(handle *JoinHandle[int]) error {
		_, err := handle.Join(context.Background())
		return err
	}
	for name, run := range map[string]func() error{
		"on its own goroutine": func() error { return joined(Spawn(panicInATask)) },
		"carried once": func() error {
			return joined(SpawnOffAsyncWorkers(func(context.Context) int { return panicInATask() }))
		},
		"carried twice": func() error {
			return joined(SpawnOffAsyncWorkers(func(context.Context) int {
				value, _ := BlockOn(func(context.Context) int { return panicInATask() })
				return value
			}))
		},
		"in a join set": func() error {
			set := async.NewJoinSet[int]()
			set.Spawn(context.Background(), func(context.Context) int { return panicInATask() })
			result, _ := set.JoinNext(context.Background())
			return result.Err
		},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			// The error can reach a person, so it carries no stack.
			if err := run(); err == nil || err.Error() != "task panicked: "+value {
				t.Fatalf("the task ended with %v", err)
			}
			text := logs.String()
			if strings.Count(text, "level=ERROR") != 1 || !strings.Contains(text, "core.panicInATask(") {
				t.Fatalf("want one ERROR line that names the function that panicked:\n%s", text)
			}
		})
	}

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
