// A session host that runs Windows, and how this controller reaches it.
//
// A native Windows worker runs either on a Windows machine reached over SSH
// or on this controller's own machine when the controller runs Windows (a
// local Windows session, .agents/plans/windows-local-sessions.md). Both run
// the same `hel.exe` with the same subcommands, so the commands differ only
// in transport: on this machine they are the same direct argv without `ssh`.
// What the SSH path does in PowerShell (reading the worker's records,
// removing a root) is done in Go for a local root, so no local step depends
// on a shell or on Git for Windows being on PATH.

package targets

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/telemetry"
)

// WindowsTarget is a session host that runs Windows, as this controller
// reaches it: the SSH machine SSH names, or, when SSH is nil, this
// controller's own machine.
type WindowsTarget struct {
	SSH *core.SshTarget
}

// WindowsTargetOf is the Windows target of a locator whose host runs Windows
// (core.TargetsTargetLocator.HostOS, the one owner of that fact); false for a
// POSIX host.
func WindowsTargetOf(locator *core.TargetsTargetLocator) (WindowsTarget, bool) {
	if !locator.HostOS().IsWindows() {
		return WindowsTarget{}, false
	}
	switch locator.Kind {
	case core.TargetsTargetLocatorSshBare:
		return WindowsTarget{SSH: locator.SSH}, true
	case core.TargetsTargetLocatorLocalBare:
		return WindowsTarget{}, true
	default:
		// Only a bare runtime runs on a Windows host
		// (TargetConversionErrorWindowsHostNeedsBareRuntime).
		return WindowsTarget{}, false
	}
}

// Local is whether the host is this controller's own machine.
func (w WindowsTarget) Local() bool { return w.SSH == nil }

// isLocalWindows is whether locator is a local Windows session.
func isLocalWindows(locator *core.TargetsTargetLocator) bool {
	windows, ok := WindowsTargetOf(locator)
	return ok && windows.Local()
}

// rootFiles is each of names in a worker root on this machine.
func rootFiles(workerRoot string, names []string) []string {
	paths := make([]string, len(names))
	for index, name := range names {
		paths[index] = filepath.Join(workerRoot, name)
	}
	return paths
}

// workerFile is a file of the worker root as the host spells it.
func (w WindowsTarget) workerFile(workerRoot, name string) string {
	if w.Local() {
		return filepath.Join(workerRoot, name)
	}
	return WindowsWorkerFile(workerRoot, name)
}

// WorkerBinary is `<worker-root>\hel.exe`.
func (w WindowsTarget) WorkerBinary(workerRoot string) string {
	return w.workerFile(workerRoot, "hel.exe")
}

// WorkerCommand is `hel.exe worker <arguments>`, run directly: over SSH from
// the user's home, or as a child of this process.
func (w WindowsTarget) WorkerCommand(class core.SshTrafficClass, workerRoot string, arguments []string) core.CommandSpec {
	if !w.Local() {
		return WindowsWorkerCommand(class, w.SSH, workerRoot, arguments)
	}
	return core.NewCommandSpec(w.WorkerBinary(workerRoot), append([]string{"worker"}, arguments...))
}

// LaunchCommand is the detached start: `hel.exe worker launch` starts
// `worker run` outside the caller's job and console and returns at once.
func (w WindowsTarget) LaunchCommand(workerRoot string) core.CommandSpec {
	if !w.Local() {
		return WindowsWorkerLaunchCommand(w.SSH, workerRoot)
	}
	command := w.WorkerCommand(core.SshTrafficClassControl, workerRoot,
		[]string{"launch", "--root", workerRoot, "--config", w.workerFile(workerRoot, "launch.json"),
			"--accept-enclosing-job"})
	// The worker outlives the launch, so the launch gets no job that would
	// end it. A job around the daemon itself is shared with the worker when it
	// does not allow breakaway: the daemon ends with that job too.
	command.Detaches = true
	return command.WithPurpose("start detached Mjolnir worker").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageStarting})
}

// ControlCommand is one control subcommand of a worker: `liveness`,
// `holder`, `stop` or `stop --kill`.
func (w WindowsTarget) ControlCommand(workerRoot, subcommand string, kill bool) core.CommandSpec {
	if !w.Local() {
		return WindowsWorkerControlCommand(w.SSH, workerRoot, subcommand, kill)
	}
	arguments := []string{subcommand}
	if kill {
		arguments = append(arguments, "--kill")
	}
	arguments = append(arguments, "--root", workerRoot)
	return w.WorkerCommand(core.SshTrafficClassControl, workerRoot, arguments)
}

// ProxyCommand is the relay's stdio proxy: over SSH on one of the two
// lanes, or a local child.
func (w WindowsTarget) ProxyCommand(class core.SshTrafficClass, workerRoot string) core.CommandSpec {
	if !w.Local() {
		return WindowsWorkerProxyCommand(class, w.SSH, workerRoot)
	}
	return w.WorkerCommand(class, workerRoot, []string{"proxy", "--root", workerRoot})
}

// LocalWorkerRecord is a JSON record the worker keeps in a root on this
// machine (its startup or exit record), as the worker wrote it, or JSON
// `null` when it left none: no file, or an empty one, as the SSH probe reads
// them. Any other failure to read it is an error, never mistaken for no
// record.
func LocalWorkerRecord(workerRoot, name string) ([]byte, error) {
	record, err := os.ReadFile(filepath.Join(workerRoot, name))
	if errors.Is(err, fs.ErrNotExist) || (err == nil && len(bytes.TrimSpace(record)) == 0) {
		return []byte("null"), nil
	}
	if err != nil {
		return nil, err
	}
	return record, nil
}

// WorkerExitRecordRead reads a worker's exit record (core.WorkerExitFile):
// on a target, the output of Command, which prints the record or JSON `null`
// when the worker left none; in a root on this machine that no command can
// print (a local Windows session has no shell), the file itself, read here.
type WorkerExitRecordRead struct {
	// Command prints the record; nil for LocalRoot.
	Command *core.CommandSpec
	// LocalRoot is the worker root on this machine whose record is read
	// here, when Command is nil.
	LocalRoot string
}

// Read is the exit record as the worker wrote it, or JSON `null`.
func (r *WorkerExitRecordRead) Read(executor core.CommandExecutor) ([]byte, error) {
	if r.Command == nil {
		if r.LocalRoot == "" {
			return nil, errors.New("worker exit record reader is unavailable")
		}
		return LocalWorkerRecord(r.LocalRoot, core.WorkerExitFile)
	}
	output, err := executor.Execute(r.Command)
	if err != nil {
		return nil, err
	}
	output, err = core.CheckedCommandOutput(r.Command, output)
	if err != nil {
		return nil, err
	}
	return output.Stdout, nil
}

// WorkerCrashTake retires a worker crash file and returns its sample.
type WorkerCrashTake struct {
	Command   *core.CommandSpec
	LocalRoot string
}

func (r *WorkerCrashTake) Take(executor core.CommandExecutor) ([]byte, error) {
	if r.Command == nil {
		if r.LocalRoot == "" {
			return nil, errors.New("worker crash file reader is unavailable")
		}
		return telemetry.TakeCrashFile(r.LocalRoot)
	}
	output, err := executor.Execute(r.Command)
	if err != nil {
		return nil, err
	}
	output, err = core.CheckedCommandOutput(r.Command, output)
	if err != nil {
		return nil, err
	}
	return output.Stdout, nil
}

var errLocalWorkerNotRegular = errors.New("worker executable is not a regular file")

// LocalWorkerBinaryExists is whether a root on this machine has its worker
// binary: a root whose create failed before staging has none, and no
// control command can run there.
func LocalWorkerBinaryExists(workerRoot string) (bool, error) {
	info, err := os.Stat(WindowsTarget{}.WorkerBinary(workerRoot))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() {
		return false, errLocalWorkerNotRegular
	}
	return true, nil
}
