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
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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

// localWindowsWorkerProbe is ProbeWorker and DiagnoseWorkerReadOnly for a
// local Windows root: the startup and exit records are read here, and the
// live pid is the lock holder `hel.exe worker holder` reports, asked only
// when the root has its worker, as the SSH probe asks it.
func localWindowsWorkerProbe(executor core.CommandExecutor, workerRoot string) (*WorkerProbe, error) {
	startup, err := targets.LocalWorkerRecord(workerRoot, core.WorkerStartupFile)
	if err != nil {
		return nil, fmt.Errorf("read the worker's startup record: %w", err)
	}
	exit, err := targets.LocalWorkerRecord(workerRoot, core.WorkerExitFile)
	if err != nil {
		return nil, fmt.Errorf("read the worker's exit record: %w", err)
	}
	holder := ""
	present, err := targets.LocalWorkerBinaryExists(workerRoot)
	if err != nil {
		return nil, err
	}
	if present {
		command := targets.WindowsTarget{}.ControlCommand(workerRoot, "holder", false).
			WithPurpose("probe worker state")
		output, err := executor.Execute(&command)
		if err != nil {
			return nil, err
		}
		output, err = core.CheckedCommandOutput(&command, output)
		if err != nil {
			return nil, err
		}
		holder = strings.TrimSpace(lossyText(output.Stdout))
		if holder != "" {
			if _, err := strconv.ParseUint(holder, 10, 32); err != nil {
				return nil, fmt.Errorf("the worker lock holder is not a pid: %q", holder)
			}
		}
	}
	var document bytes.Buffer
	document.WriteString(`{"startup":`)
	document.Write(startup)
	document.WriteString(`,"exit":`)
	document.Write(exit)
	document.WriteString(`,"pids":[` + holder + `]}`)
	return parseWorkerProbe(&core.CommandOutput{Stdout: document.Bytes()})
}
