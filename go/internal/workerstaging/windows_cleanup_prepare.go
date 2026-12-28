package workerstaging

import (
	"context"
	"errors"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

// PrepareWindowsCleanupWorker ensures the daemon's build is available for
// subsequent read-only cleanup. Call before lifecycle admission or permits.
func PrepareWindowsCleanupWorker(ctx context.Context, executor core.CommandExecutor, locator *core.TargetsTargetLocator) (err error) {
	ctx, cancel := workerDownloadContext(ctx, executor)
	defer cancel(&err)
	source, digest, err := windowsPinnedCleanupSource(ctx, executor, locator)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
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
	output, err := runWindowsStoreOperation(false, func() (core.CommandOutput, error) {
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
	path, err := materializeWorkerSource(ctx, source)
	if err != nil {
		return err
	}
	_, err = newWindowsStoreRunner(ctx, executor, locator, path)
	return err
}

var errWindowsWorkerPinUnavailable = fmt.Errorf("Windows worker pin unavailable: %w", ErrWindowsWorkerNeedsPreparation)
var windowsWorkerPinRefusal = core.RefusalPreconditionf("This daemon has no usable pinned Windows worker for this host. Install the matching worker, restart the Mjolnir daemon, then try again.")

func windowsWorkerPinFailure(cause error) error {
	return fmt.Errorf("%w: %w", cause, windowsWorkerPinRefusal.Wrap(errWindowsWorkerPinUnavailable))
}

// WindowsWorkerPinRefusal returns only the pin remedy, even when a joined
// diagnostic carries other refusals intended for a different caller.
func WindowsWorkerPinRefusal(err error) (core.Refusal, bool) {
	if !errors.Is(err, errWindowsWorkerPinUnavailable) {
		return core.Refusal{}, false
	}
	return windowsWorkerPinRefusal, true
}
