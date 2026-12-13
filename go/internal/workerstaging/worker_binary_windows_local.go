// A local Windows session's worker root: staging, probing and reading it on
// this machine, in Go.
//
// A Windows controller runs a local session's worker as a native Windows
// worker, as a Windows SSH host does (worker_binary_windows_host.go), but the
// root is a directory of this machine: the files are copied and read here,
// the binary goes into the content-addressed store beside the workers
// directory (PublishAndLinkWindowsWorker), and only the `hel.exe worker ...`
// subcommands run as processes (targets.WindowsTarget). Nothing here runs a
// shell, so a local session does not depend on Git for Windows' `sh` being on
// PATH.

package workerstaging

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
)

// localWindows is whether locator is a local Windows session: a worker on
// this controller's own machine, which runs Windows.
func localWindows(locator *core.TargetsTargetLocator) bool {
	windows, ok := targets.WindowsTargetOf(locator)
	return ok && windows.Local()
}

// installLocalWindowsWorkerFiles creates the worker root and copies the
// launch configuration, ownership marker and peer metadata into it, as the
// POSIX local install does with `mkdir` and `cp`.
func installLocalWindowsWorkerFiles(workerRoot, launchConfig, ownership, peer, settingsName string) error {
	if err := os.MkdirAll(workerRoot, 0o700); err != nil {
		return fmt.Errorf("create local worker directory %s: %w", workerRoot, rustIOError(err))
	}
	launchBody, err := os.ReadFile(launchConfig)
	if err != nil {
		return fmt.Errorf("read local worker launch configuration: %w", err)
	}
	if err := ApplyWorkerLaunchReplacement(nil, &sessiontypes.WorkerLaunchRefreshPlan{LocalPath: filepath.Join(workerRoot, settingsName), Settings: launchBody}); err != nil {
		return fmt.Errorf("install local worker launch configuration: %w", err)
	}
	for _, file := range []struct{ source, name, what string }{
		{ownership, "ownership.json", "ownership marker"},
		{peer, "peer.json", "peer metadata"},
	} {
		if err := installCopyFile(file.source, filepath.Join(workerRoot, file.name)); err != nil {
			return fmt.Errorf("install local worker %s: %w", file.what, rustIOError(err))
		}
	}
	return nil
}

// installLocalWindowsWorkerBinary installs source as destination (under the
// session's worker root) through the store beside the workers directory: a
// build already published there is linked without copying; otherwise source
// is copied into the store as an upload, which PublishAndLinkWindowsWorker
// verifies against its digest, publishes and links.
func installLocalWindowsWorkerBinary(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, source, destination string) error {
	if executor.CancellationRequestedWithoutDeadline() {
		return core.ErrOperationCancelled
	}
	digest, err := localWindowsFileDigest(source, executor)
	if err != nil {
		return err
	}
	store, err := StoreRoot(locator, sessionID)
	if err != nil {
		return err
	}
	return installLocalWindowsWorkerAt(executor, store, "", destination, source, digest, nil, false)
}

// localWindowsWorkerProbe observes ownership and records under one root lock.
func localWindowsWorkerProbe(_ core.CommandExecutor, workerRoot string) (*WorkerProbe, error) {
	return localWindowsWorkerProbeRecords(workerRoot, core.FencedWorkerStartupFile, core.FencedWorkerExitFile)
}

func localWindowsWorkerProbeRecords(workerRoot, startupFile, exitFile string) (*WorkerProbe, error) {
	type records struct {
		startup, exit []byte
		err           error
	}
	observed, err := worker.WorkerRootOwnerProbeUnlocked(workerRoot, func() records {
		startup, err := targets.LocalWorkerRecord(workerRoot, startupFile)
		if err != nil {
			return records{err: err}
		}
		exit, err := targets.LocalWorkerRecord(workerRoot, exitFile)
		return records{startup: startup, exit: exit, err: err}
	})
	if err != nil {
		return nil, err
	}
	switch observed.Kind {
	case worker.RootLockHeld:
		return &WorkerProbe{Holder: "held"}, nil
	case worker.RootLockMissing:
		return &WorkerProbe{Holder: "missing"}, nil
	case worker.RootLockUnlocked:
		if observed.Value.err != nil {
			return nil, observed.Value.err
		}
		document := append([]byte(`{"holder":"free","pids":[],"startup":`), observed.Value.startup...)
		document = append(document, []byte(`,"exit":`)...)
		document = append(document, observed.Value.exit...)
		document = append(document, '}')
		return parseWindowsProbe(document)
	default:
		return nil, errors.New("unknown worker lock status")
	}
}
