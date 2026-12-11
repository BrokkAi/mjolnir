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
func installLocalWindowsWorkerFiles(workerRoot, launchConfig, ownership, peer string) error {
	if err := os.MkdirAll(workerRoot, 0o700); err != nil {
		return fmt.Errorf("create local worker directory %s: %w", workerRoot, rustIOError(err))
	}
	for _, file := range []struct{ source, name, what string }{
		{launchConfig, "launch.json", "launch configuration"},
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
func installLocalWindowsWorkerBinary(locator *core.TargetsTargetLocator, sessionID, source, destination string) error {
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		return err
	}
	store, err := StoreRoot(locator, sessionID)
	if err != nil {
		return err
	}
	id, err := core.NewCommandID("worker-store")
	if err != nil {
		return err
	}
	upload := filepath.Join(store, ".upload-"+id)
	// No upload exists yet, so this links a build the store already holds,
	// and reports the missing upload when it holds none.
	linked := publishAndLinkLocalWindowsWorker(store, upload, digest, destination)
	if linked == nil || !errors.Is(linked, os.ErrNotExist) {
		return linked
	}
	if err := os.MkdirAll(store, 0o700); err != nil {
		return fmt.Errorf("create the worker store %s: %w", store, rustIOError(err))
	}
	if err := installCopyFile(source, upload); err != nil {
		_ = os.Remove(upload)
		return fmt.Errorf("copy the worker %s into the store: %w", source, rustIOError(err))
	}
	published := publishAndLinkLocalWindowsWorker(store, upload, digest, destination)
	// Publication renames the upload into the store; one another daemon
	// published first stays behind.
	if err := os.Remove(upload); err != nil && !errors.Is(err, os.ErrNotExist) {
		published = errors.Join(published, fmt.Errorf("remove the worker upload %s: %w", upload, err))
	}
	return published
}

// localWindowsWorkerProbe observes ownership and records under one root lock.
func localWindowsWorkerProbe(_ core.CommandExecutor, workerRoot string) (*WorkerProbe, error) {
	type records struct {
		startup, exit []byte
		err           error
	}
	observed, err := worker.WorkerRootOwnerProbeUnlocked(workerRoot, func() records {
		startup, err := targets.LocalWorkerRecord(workerRoot, core.WorkerStartupFile)
		if err != nil {
			return records{err: err}
		}
		exit, err := targets.LocalWorkerRecord(workerRoot, core.WorkerExitFile)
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
