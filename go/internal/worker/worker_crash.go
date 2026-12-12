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
	if !reexec {
		if _, err := TakeCrashFile(o.root); err != nil {
			return err
		}
	}
	return telemetry.OpenCrashFile(filepath.Join(o.root, "worker-crash.txt"), telemetry.NewCrashHeader("worker", attempt), reexec)
}

// TakeCrashFile returns the first 4 KiB of root's worker-crash.txt and
// retires the file: one that holds a crash replaces worker-crash.previous.txt,
// and one with only its header is deleted, so a later death without a crash
// never overwrites the evidence of an earlier one. A missing file gives an
// empty sample.
func TakeCrashFile(root string) ([]byte, error) {
	path := filepath.Join(root, "worker-crash.txt")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sample, err := io.ReadAll(io.LimitReader(f, 4096))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if _, crashed := telemetry.CrashCategory(sample); crashed {
		err = os.Rename(path, filepath.Join(root, "worker-crash.previous.txt"))
	} else {
		err = os.Remove(path)
	}
	if err != nil {
		return nil, fmt.Errorf("retire worker crash file: %w", err)
	}
	return sample, nil
}
