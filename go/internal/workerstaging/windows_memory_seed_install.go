package workerstaging

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// InstallWindowsMemorySeed is the creation-time Windows seed path. The
// refresh and reload paths remain disabled until their Windows lifecycle
// milestones arrange the seed outside their own critical sections.
func InstallWindowsMemorySeed(executor core.CommandExecutor, locator *core.TargetsTargetLocator, source, seed, destination string) error {
	windows, ok := targets.WindowsTargetOf(locator)
	if !ok {
		return errors.New("Windows project memory seed requires a Windows target")
	}
	stream, err := seedArchive(seed)
	if err != nil {
		return err
	}
	boot, err := seedBootID()
	if err != nil {
		return err
	}
	sequence := memorySeedStagingCounter.Add(1)
	if windows.Local() {
		if err := core.WindowsMemorySeed("stage", destination, boot, sequence, bytes.NewReader(stream)); err != nil {
			return err
		}
		if err := core.WindowsMemorySeed("publish", destination, boot, sequence, nil); err != nil {
			if discardErr := core.WindowsMemorySeed("discard", destination, boot, sequence, nil); discardErr != nil {
				slog.Warn("project memory seed cleanup failed", "error", discardErr)
			}
			return err
		}
		return nil
	}
	archive, err := os.CreateTemp("", "mj-memory-seed-*.tar")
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
		return []string{"windows-memory-seed", "--operation", operation, "--destination", destination, "--boot", boot, "--sequence", strconv.FormatUint(sequence, 10)}
	}
	var runner *WindowsStoreRunner
	stageErr := func() error {
		untimed := core.NewWithoutDeadline(executor)
		defer untimed.End()
		var err error
		runner, err = NewWindowsStoreRunner(untimed, locator, source)
		if err != nil {
			return err
		}
		output, err := runner.RunWithInput(args("stage"), archive.Name())
		return windowsMemorySeedResult("stage", output, err)
	}()
	if runner == nil {
		return stageErr
	}
	runner.executor = executor
	if stageErr == nil {
		output, publishErr := runner.Run(args("publish"))
		stageErr = windowsMemorySeedResult("publish", output, publishErr)
	}
	if stageErr != nil {
		// Cleanup is read-only with respect to the store: never publish a
		// helper or wait for its lock after the installation has failed.
		runner.executor = windowsMemorySeedCleanupExecutor{CommandExecutor: executor}
		output, discardErr := runner.run(args("discard"), false, false)
		if discardErr = windowsMemorySeedResult("discard", output, discardErr); discardErr != nil {
			slog.Warn("project memory seed cleanup failed", "error", discardErr)
		}
	}
	return stageErr
}

type windowsMemorySeedCleanupExecutor struct{ core.CommandExecutor }

func (e windowsMemorySeedCleanupExecutor) Execute(command *core.CommandSpec) (core.CommandOutput, error) {
	return e.CommandExecutor.ExecuteCleanup(command)
}

func windowsMemorySeedResult(operation string, output core.CommandOutput, err error) error {
	if err != nil {
		return fmt.Errorf("%s Windows project memory seed: %w", operation, err)
	}
	if output.Status != 0 {
		return fmt.Errorf("%s Windows project memory seed exited %d: %s", operation, output.Status, output.Stderr)
	}
	return nil
}
