package workerstaging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"reflect"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// PrepareWindowsMemorySeedRunner publishes the startup-pinned helper before
// session ownership. The returned runner never publishes or waits for the store.
func PrepareWindowsMemorySeedRunner(executor core.CommandExecutor, locator *core.TargetsTargetLocator) (*WindowsStoreRunner, error) {
	source, err := WindowsRecoveryWorkerSource(locator, executor)
	if err != nil {
		return nil, err
	}
	if err := EnsureWindowsRecoverySource(executor, locator, source); err != nil {
		return nil, err
	}
	return NewWindowsStoreRunnerReadOnly(executor, locator, source.Path)
}

// InstallWindowsMemorySeed installs a creation-time Windows seed.
func InstallWindowsMemorySeed(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, source, seed, destination string, attempt core.MemorySeedAttempt) error {
	return installWindowsMemorySeed(executor, locator, sessionID, source, seed, destination, nil, attempt)
}

// preparedFor reports whether a helper published before session ownership
// can run on this placement without another store operation.
func (r *WindowsStoreRunner) preparedFor(locator *core.TargetsTargetLocator) bool {
	return r != nil && r.readOnly && reflect.DeepEqual(r.locator, locator)
}

// InstallPreparedWindowsMemorySeed installs a seed using a prepublished helper.
func InstallPreparedWindowsMemorySeed(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, seed, destination string, prepared *WindowsStoreRunner, attempt core.MemorySeedAttempt) error {
	if windows, ok := targets.WindowsTargetOf(locator); !ok || (!windows.Local() && !prepared.preparedFor(locator)) {
		return ErrWindowsWorkerNeedsPreparation
	}
	return installWindowsMemorySeed(executor, locator, sessionID, "", seed, destination, prepared, attempt)
}

func installWindowsMemorySeed(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, source, seed, destination string, prepared *WindowsStoreRunner, attempt core.MemorySeedAttempt) error {
	windows, ok := targets.WindowsTargetOf(locator)
	if !ok {
		return errors.New("Windows project memory seed requires a Windows target")
	}
	stream, err := seedArchive(seed)
	if err != nil {
		return err
	}
	if windows.Local() {
		return installLocalWindowsMemorySeed(sessionID, destination, stream, attempt)
	}
	archive, err := core.CreateOwnerOnlyTemp("", "mj-memory-seed-")
	if err != nil {
		return fmt.Errorf("create project memory seed input: %w", err)
	}
	defer func() {
		if removeErr := os.Remove(archive.Name()); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			slog.Warn("could not remove project memory seed input", "path", archive.Name(), "error", removeErr)
		}
	}()
	_, writeErr := io.Copy(archive, bytes.NewReader(stream))
	if closeErr := archive.Close(); writeErr != nil || closeErr != nil {
		return fmt.Errorf("write project memory seed input: %w", errors.Join(writeErr, closeErr))
	}
	args := func(operation string) []string {
		return []string{"windows-memory-seed", "--operation", operation, "--destination", destination, "--boot", attempt.Boot, "--sequence", strconv.FormatUint(attempt.Sequence, 10)}
	}
	var runner *WindowsStoreRunner
	stageErr := func() error {
		untimed := core.NewWithoutDeadline(executor)
		defer untimed.End()
		if prepared != nil {
			copy := *prepared
			copy.executor = untimed
			runner = &copy
		} else {
			var err error
			runner, err = NewWindowsStoreRunner(untimed, locator, source)
			if err != nil {
				return err
			}
		}
		output, err := runner.RunWithInput(args("stage"), archive.Name())
		return windowsMemorySeedResult("stage", sessionID, destination, output, err)
	}()
	if runner == nil {
		return stageErr
	}
	runner.executor = executor
	if stageErr == nil {
		output, publishErr := runner.Run(args("publish"))
		stageErr = windowsMemorySeedResult("publish", sessionID, destination, output, publishErr)
	}
	if stageErr != nil {
		// Cleanup is read-only with respect to the store: never publish a
		// helper or wait for its lock after the installation has failed.
		runner.executor = windowsMemorySeedCleanupExecutor{CommandExecutor: executor}
		output, discardErr := runner.run(args("discard"), false, false)
		if discardErr = windowsMemorySeedResult("discard", sessionID, destination, output, discardErr); discardErr != nil {
			slog.Warn("project memory seed cleanup failed", "error", discardErr)
		}
	}
	return stageErr
}

func installLocalWindowsMemorySeed(sessionID, destination string, stream []byte, attempt core.MemorySeedAttempt) error {
	logger := slog.With("session_id", sessionID)
	if err := core.WindowsMemorySeedWithLogger("stage", destination, attempt.Boot, attempt.Sequence, bytes.NewReader(stream), logger); err != nil {
		return err
	}
	if err := core.WindowsMemorySeedWithLogger("publish", destination, attempt.Boot, attempt.Sequence, nil, logger); err != nil {
		if discardErr := core.WindowsMemorySeedWithLogger("discard", destination, attempt.Boot, attempt.Sequence, nil, logger); discardErr != nil {
			slog.Warn("project memory seed cleanup failed", "error", discardErr)
		}
		return err
	}
	return nil
}

type windowsMemorySeedCleanupExecutor struct{ core.CommandExecutor }

func (e windowsMemorySeedCleanupExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.CommandExecutor.ExecuteCleanup(command)
}

func windowsMemorySeedResult(operation, sessionID, destination string, output core.CommandOutput, err error) error {
	if err != nil {
		return fmt.Errorf("%s Windows project memory seed: %w", operation, err)
	}
	if output.Status != 0 {
		return fmt.Errorf("%s Windows project memory seed exited %d: %s", operation, output.Status, output.Stderr)
	}
	if warning := strings.TrimSpace(string(output.Stderr)); warning != "" {
		slog.Warn("Windows project memory seed helper warning", "session_id", sessionID, "destination", destination, "operation", operation, "detail", warning)
	}
	return nil
}
