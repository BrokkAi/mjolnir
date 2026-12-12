package worker

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// PrepareCrashOutput runs only while this process owns the worker root. A
// process that inherited an attempt ID from a login re-exec appends to that
// attempt's file; any other start, even one launched with its login
// environment ready, begins a new attempt.
func (o *WorkerRootOwner) PrepareCrashOutput() {
	if err := o.prepareCrashOutput(); err != nil {
		slog.Warn("could not prepare worker crash output", "error", err)
	}
}

func (o *WorkerRootOwner) prepareCrashOutput() error {
	attempt := os.Getenv("MJ_WORKER_ATTEMPT")
	if err := os.Unsetenv("MJ_WORKER_ATTEMPT"); err != nil {
		return err
	}
	reexec := attempt != ""
	if !reexec {
		var err error
		attempt, err = core.NewSessionID()
		if err != nil {
			return err
		}
	}
	o.attempt = attempt
	return telemetry.OpenCrashFile(filepath.Join(o.root, "worker-crash-"+attempt+".txt"), telemetry.NewCrashHeader("worker", attempt), reexec)
}
