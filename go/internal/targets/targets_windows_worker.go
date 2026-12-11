// Port of mj-targets/src/targets/windows_worker.rs.
//
// Commands that start, control, probe and remove a worker on a Windows SSH
// host (`os = "windows"` on a bare runtime).
//
// Every command here is built by an explicit Windows builder of
// `core`, never by the POSIX ones, which refuse a Windows host.
// The worker binary is `<worker-root>\hel.exe`; the control, launch and
// proxy subcommands run directly. Session root cleanup remains temporarily
// owned by the suspend/resume track.

package targets

import "github.com/BrokkAi/mjolnir/go/internal/core"

// Cleanup retries while a Windows process still holds a path.
const (
	WindowsCleanupAttempts = 20
	WindowsCleanupRetryMs  = 250
)

// WindowsWorkerBinary is `<worker-root>\hel.exe`, the worker binary of a
// Windows host.
func WindowsWorkerBinary(workerRoot string) string {
	return WindowsWorkerFile(workerRoot, "hel.exe")
}

// WindowsWorkerFile is a file of the worker root, spelled for a Windows host.
func WindowsWorkerFile(workerRoot, name string) string {
	return core.TextForSSH(core.SshHostOsWindows, core.JoinForSSH(core.SshHostOsWindows, workerRoot, name))
}

// WindowsWorkerCommand is `hel.exe worker <arguments>` run directly on the
// host.
func WindowsWorkerCommand(class core.SshTrafficClass, ssh *core.SshTarget, workerRoot string, arguments []string) core.CommandSpec {
	argv := append([]string{WindowsWorkerBinary(workerRoot), "worker"}, arguments...)
	return core.SSHWindowsDirectCommandInHome(class, ssh, argv)
}

// WindowsWorkerLaunchCommand is the detached start: `hel.exe worker launch`
// starts the worker outside the SSH session's job and returns at once.
func WindowsWorkerLaunchCommand(ssh *core.SshTarget, workerRoot string) core.CommandSpec {
	return WindowsWorkerCommand(
		core.SshTrafficClassControl,
		ssh,
		workerRoot,
		[]string{"launch", "--root", workerRoot, "--config", WindowsWorkerFile(workerRoot, "launch.json")},
	).WithPurpose("start detached Mjolnir worker").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageStarting})
}

// WindowsWorkerControlCommand is one control subcommand of a worker:
// `liveness`, `holder`, `stop` or `stop --kill`.
func WindowsWorkerControlCommand(ssh *core.SshTarget, workerRoot, subcommand string, kill bool) core.CommandSpec {
	arguments := []string{subcommand}
	if kill {
		arguments = append(arguments, "--kill")
	}
	arguments = append(arguments, "--root", workerRoot)
	return WindowsWorkerCommand(core.SshTrafficClassControl, ssh, workerRoot, arguments)
}

// WindowsWorkerProxyCommand is the relay stdio proxy on one of the two SSH
// lanes.
func WindowsWorkerProxyCommand(class core.SshTrafficClass, ssh *core.SshTarget, workerRoot string) core.CommandSpec {
	return WindowsWorkerCommand(class, ssh, workerRoot, []string{"proxy", "--root", workerRoot})
}
