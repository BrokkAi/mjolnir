package worker

import (
	"errors"
	"fmt"
	"io"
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
	path := filepath.Join(o.root, "worker-crash.txt")
	if !reexec {
		f, err := os.Open(path)
		if err == nil {
			sample, readErr := io.ReadAll(io.LimitReader(f, 4096))
			closeErr := f.Close()
			if readErr != nil {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			_, crashed := telemetry.CrashCategory(sample)
			if crashed {
				err = os.Rename(path, filepath.Join(o.root, "worker-crash.previous.txt"))
			} else {
				err = os.Remove(path)
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("retire previous worker crash file: %w", err)
		}
	}
	return telemetry.OpenCrashFile(path, telemetry.NewCrashHeader("worker", attempt), reexec)
}
