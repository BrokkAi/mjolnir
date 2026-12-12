package worker

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// PrepareCrashOutput runs only while this process owns the worker root.
func (o *WorkerRootOwner) PrepareCrashOutput(reexec bool) {
	if err := o.prepareCrashOutput(reexec); err != nil {
		slog.Warn("could not prepare worker crash output", "error", err)
	}
}

func (o *WorkerRootOwner) prepareCrashOutput(reexec bool) error {
	attempt := os.Getenv("MJ_WORKER_ATTEMPT")
	if err := os.Unsetenv("MJ_WORKER_ATTEMPT"); err != nil {
		return err
	}
	if !reexec {
		var err error
		attempt, err = core.NewSessionID()
		if err != nil {
			return err
		}
	}
	o.attempt = attempt
	if !reexec {
		if _, err := telemetry.TakeCrashFile(o.root); err != nil {
			return err
		}
	}
	return telemetry.OpenCrashFile(filepath.Join(o.root, "worker-crash.txt"), telemetry.NewCrashHeader("worker", attempt), reexec)
}
