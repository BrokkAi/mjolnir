package workerstaging

import (
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PrepareWindowsCleanupWorker ensures the daemon's build is available for
// subsequent read-only cleanup. Call before lifecycle admission or permits.
func PrepareWindowsCleanupWorker(executor core.CommandExecutor, locator *core.TargetsTargetLocator) error {
	output, err := RunWindowsWorkerOperationForRecovery(executor, locator, []string{"build-id"})
	if err == nil {
		if output.Status != 0 {
			return fmt.Errorf("Windows cleanup worker probe failed (status %d): %s", output.Status, output.Stderr)
		}
		return nil
	}
	if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		return err
	}
	install, err := WorkerInstallForTarget(locator, executor)
	if err != nil {
		return err
	}
	source, ok := install.HostBinary()
	if !ok {
		return fmt.Errorf("Windows cleanup requires a host worker binary")
	}
	_, err = NewWindowsStoreRunner(executor, locator, source)
	return err
}

// WindowsCleanupNeedsPreparationCode identifies a retryable cleanup whose
// daemon build could not start on the host.
const WindowsCleanupNeedsPreparationCode = "windows_cleanup_needs_preparation"

// WindowsCleanupPreparationFailure adds user guidance while preserving the
// no-start sentinel for the daemon's background preparation.
func WindowsCleanupPreparationFailure(err error) error {
	if !errors.Is(err, ErrWindowsWorkerNeedsPreparation) {
		return err
	}
	return core.RefusalPreconditionf("The Windows host needs the current worker build. Mjolnir is preparing it; destroy this session again.").WithCode(WindowsCleanupNeedsPreparationCode).Wrap(err)
}
