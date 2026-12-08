// Port of mj-targets/src/targets/windows_worker.rs.
//
// Commands that start, control, probe and remove a worker on a Windows SSH
// host (`os = "windows"` on a bare runtime).
//
// Every command here is built by an explicit Windows builder of
// `core`, never by the POSIX ones, which refuse a Windows host.
// The worker binary is `<worker-root>\hel.exe`; the control, launch and
// proxy subcommands are run directly, and anything that must look at files
// runs in PowerShell.

package targets

import (
	"fmt"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// PowershellHomePath is PowerShell that resolves a path relative to the
// user's profile directory. .NET and native programs started from PowerShell
// use the process directory, which for an SSH session is not guaranteed to be
// the home, so every relative target path is anchored explicitly. The base is
// `%USERPROFILE%`, the one the direct commands change into
// (`SSHWindowsDirectCommandInHome`).
const PowershellHomePath = "function P($p) { if ([IO.Path]::IsPathRooted($p)) { $p } else { Join-Path $(if ($env:USERPROFILE) { $env:USERPROFILE } else { $HOME }) $p } }; "

// How often cleanup retries a path a dying process still holds, and how many
// times: 20 attempts 250 ms apart. A live `hel.exe worker proxy` of the
// closing session can hold files in the root for a moment after the worker is
// stopped; a path still held after the last attempt fails visibly.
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

// WindowsWorkerProbeCommand reads the worker's startup record, exit record
// and lock holder as the one JSON document the readiness probe parses (see
// `WorkerProbeScript`): the records are inserted as the worker wrote them, and
// `pids` holds the lock holder `hel.exe worker holder` reports, or nothing.
func WindowsWorkerProbeCommand(ssh *core.SshTarget, workerRoot string) core.CommandSpec {
	script, err := func() (string, error) {
		root, err := core.PowershellLiteral(workerRoot)
		if err != nil {
			return "", err
		}
		startup, err := core.PowershellLiteral(core.WorkerStartupFile)
		if err != nil {
			return "", err
		}
		exit, err := core.PowershellLiteral(core.WorkerExitFile)
		if err != nil {
			return "", err
		}
		// The records are UTF-8 JSON and the reader parses bytes, so they are
		// written as bytes: `ReadAllText` and `Console.Out` would round-trip
		// them through the console code page and corrupt non-ASCII paths.
		return PowershellHomePath + "$r = P " + root + "; $o = [Console]::OpenStandardOutput(); " +
			"function WriteText($t) { $b = [Text.Encoding]::UTF8.GetBytes($t); $o.Write($b, 0, $b.Length) }; " +
			"function WriteRecord($n) { $f = Join-Path $r $n; if ((Test-Path -LiteralPath $f -PathType Leaf) -and (Get-Item -LiteralPath $f).Length -gt 0) { $b = [IO.File]::ReadAllBytes($f); $o.Write($b, 0, $b.Length) } else { WriteText 'null' } }; " +
			"$h = Join-Path $r 'hel.exe'; $holder = ''; " +
			"if (Test-Path -LiteralPath $h -PathType Leaf) { $holder = (& $h worker holder --root $r | Out-String).Trim(); if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE } }; " +
			`WriteText '{"startup":'; WriteRecord ` + startup + `; WriteText ',"exit":'; WriteRecord ` + exit +
			`; WriteText (',"pids":[' + $holder + ']}'); $o.Flush()`, nil
	}()
	return core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, script, err).
		WithPurpose("probe worker state")
}

// WindowsCleanupCommand stops the worker and removes the directories a
// session owns on a Windows host: its private workspace, worker root and
// profile home. The user's attached repository is never among them.
//
// The worker is stopped first (`worker stop --kill` ends its whole job and
// waits until the root is unlocked), unless the caller holds proof that it
// already stopped. Removal retries for WindowsCleanupAttempts attempts,
// because a closing `worker proxy` or a harness child can hold a file for a
// moment, and fails non-zero naming the exact path and the .NET error when a
// path is still held after the last one. Nothing is silenced: a missing path
// is skipped by an explicit `Test-Path`, and every other failure is reported.
func WindowsCleanupCommand(ssh *core.SshTarget, workerRoot string, directories []string, stopWorker bool) core.CommandSpec {
	script, err := func() (string, error) {
		root, err := core.PowershellLiteral(workerRoot)
		if err != nil {
			return "", err
		}
		script := PowershellHomePath + "$r = P " + root + "; "
		if stopWorker {
			script += "$h = Join-Path $r 'hel.exe'; " +
				"if (Test-Path -LiteralPath $h -PathType Leaf) { & $h worker stop --kill --root $r; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE } }; "
		}
		literals := make([]string, 0, len(directories))
		for _, directory := range directories {
			literal, err := core.PowershellLiteral(directory)
			if err != nil {
				return "", err
			}
			literals = append(literals, literal)
		}
		script += fmt.Sprintf("foreach ($d in @(%s)) { $p = P $d; "+
			"for ($i = 1; $i -le %d; $i++) { "+
			"if (-not (Test-Path -LiteralPath $p)) { break }; "+
			"try { Remove-Item -LiteralPath $p -Recurse -Force; break } "+
			"catch { if ($i -eq %d) { [Console]::Error.WriteLine('cannot remove ' + $p + ': ' + $_.Exception.Message); exit 1 }; Start-Sleep -Milliseconds %d } } }",
			strings.Join(literals, ", "), WindowsCleanupAttempts, WindowsCleanupAttempts, WindowsCleanupRetryMs)
		return script, nil
	}()
	purpose := "remove exact stopped Windows session state"
	if stopWorker {
		purpose = "stop the Windows Mjolnir worker and remove exact Windows session state"
	}
	return core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, script, err).WithPurpose(purpose)
}

// WindowsWorkerExitRecordCommand reads the worker's exit record, or JSON
// `null` when it left none. Reads only.
func WindowsWorkerExitRecordCommand(ssh *core.SshTarget, workerRoot string) core.CommandSpec {
	script, err := func() (string, error) {
		root, err := core.PowershellLiteral(workerRoot)
		if err != nil {
			return "", err
		}
		exit, err := core.PowershellLiteral(core.WorkerExitFile)
		if err != nil {
			return "", err
		}
		// Bytes, as in WindowsWorkerProbeCommand.
		return PowershellHomePath + "$f = Join-Path (P " + root + ") " + exit + "; $o = [Console]::OpenStandardOutput(); " +
			"if ((Test-Path -LiteralPath $f -PathType Leaf) -and (Get-Item -LiteralPath $f).Length -gt 0) { $b = [IO.File]::ReadAllBytes($f) } else { $b = [Text.Encoding]::UTF8.GetBytes('null') }; " +
			"$o.Write($b, 0, $b.Length); $o.Flush()", nil
	}()
	return core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, script, err).
		WithPurpose("read the Mjolnir worker's exit record")
}
