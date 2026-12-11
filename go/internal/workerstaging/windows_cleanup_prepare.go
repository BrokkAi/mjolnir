package workerstaging

import (
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

// PrepareWindowsCleanupWorker ensures the daemon's build is available for
// subsequent read-only cleanup. Call before lifecycle admission or permits.
func PrepareWindowsCleanupWorker(executor core.CommandExecutor, locator *core.TargetsTargetLocator) error {
	source, digest, err := windowsPinnedCleanupSource(executor, locator)
	if err != nil {
		return err
	}
	ssh := WindowsHost(locator)
	if ssh == nil {
		return fmt.Errorf("Windows cleanup requires a Windows SSH target")
	}
	store := WindowsWorkerStoreRoot()
	entry := windowsJoin(windowsJoin(store, digest), "hel.exe")
	command := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, entry,
		[]string{"--hel-run", "windows-store", "--operation", "ensure", "--expected-digest", digest, "--store", store}).WithPurpose("verify shared Mjolnir worker")
	missing := errors.New("worker did not start")
	output, err := runWindowsStoreOperation(func() (core.CommandOutput, error) {
		return executor.Execute(&command)
	}, func() error { return missing })
	if err != nil && !errors.Is(err, missing) {
		return err
	}
	if err == nil && output.Status == 0 {
		return nil
	}
	if err == nil && output.Status != workerstore.WindowsStoreDigestMismatchExitCode {
		return fmt.Errorf("verify shared Windows worker exited with status %d: %s", output.Status, output.Stderr)
	}
	path, err := materializeWorkerSource(source)
	if err != nil {
		return err
	}
	_, err = NewWindowsStoreRunner(executor, locator, path)
	return err
}

// WindowsCleanupPreparationFailure adds user guidance while preserving the
// no-start sentinel for the caller.
func WindowsCleanupPreparationFailure(err error) error {
	if errors.Is(err, errWindowsWorkerPinUnavailable) {
		return err
	}
	if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		return err
	}
	return core.RefusalPreconditionf("This Windows host needs the current worker build. Destroy the session from the desktop app or the command line, which prepare the host first.").Wrap(err)
}

var errWindowsWorkerPinUnavailable = fmt.Errorf("Windows worker pin unavailable: %w", ErrWindowsWorkerNeedsPreparation)

func windowsWorkerPinFailure(cause error) error {
	refusal := core.RefusalPreconditionf("This daemon has no usable pinned Windows worker for this host. Install the matching worker and restart the daemon, then retry destroy.").Wrap(errWindowsWorkerPinUnavailable)
	return fmt.Errorf("%w: %w", cause, refusal)
}
