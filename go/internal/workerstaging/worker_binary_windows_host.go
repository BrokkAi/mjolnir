// Port of mj-worker-staging/src/worker_binary/windows.rs.

// Installing a worker on a Windows SSH host.
//
// A Windows host has no `sh`, `ln`, `sha256sum` or `chmod`, so none of the
// POSIX install scripts run there. This is the one place that knows how a
// worker binary, its three private files and its profile reach one:
//
//   - the binary is stored once per build at
//     `.local\share\hel\worker-binaries\<sha256>\hel.exe` and hard-linked to the worker root or a temporary pin;
//   - an upload streams the binary as a gzipped tar into `tar.exe`, which
//     PowerShell lets inherit its stdin, and PowerShell then verifies the
//     SHA-256 before the uploaded worker publishes and links itself;
//   - `launch.json`, `ownership.json` and `peer.json` stream directly into
//     the worker, which writes and atomically renames each private file.
//     PowerShell never reads stdin: its own stdin reader stalls over OpenSSH;
//   - the profile is a gzipped tar that `tar.exe` unpacks into the profile
//     home. Windows inherits the user's profile ACL, so nothing narrows file
//     permissions.

package workerstaging

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
)

// windowsTar is PowerShell that sets `$tar` to the Windows `tar.exe` of the
// host's system directory (`GetSystemDirectoryW`), wherever Windows is
// installed. It is by absolute path so a `PATH` entry (Git for Windows ships
// a GNU tar) cannot change what unpacks the archive.
const windowsTar = "$tar = [IO.Path]::Combine([Environment]::SystemDirectory, 'tar.exe'); "

// unpackCommand is a PowerShell statement that unpacks the tar on its stdin
// into `directory` (relative to the profile directory) with `flags` (`-xf` or
// `-xzf`). `tar.exe` inherits PowerShell's stdin.
func unpackCommand(ssh *core.SshTarget, class core.SshTrafficClass, flags, directory, purpose string) core.CommandSpec {
	literal, err := core.PowershellLiteral(directory)
	script := ""
	if err == nil {
		script = fmt.Sprintf("%s%s$d = P %s; & $tar %s - -C $d; "+
			"if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }",
			targets.PowershellHomePath, windowsTar, literal, flags)
	}
	return core.SSHWindowsPowershellCommand(class, ssh, script, err).WithPurpose(purpose)
}

// WindowsHost is the SSH target of a locator that is a Windows host, or nil.
func WindowsHost(locator *core.TargetsTargetLocator) *core.SshTarget {
	if locator.Kind == core.TargetsTargetLocatorSshBare && locator.SSH != nil && locator.SSH.Os.IsWindows() {
		return locator.SSH
	}
	return nil
}

func windowsText(path string) string { return core.TextForSSH(core.SshHostOsWindows, path) }
func windowsJoin(base, name string) string {
	return windowsText(core.JoinForSSH(core.SshHostOsWindows, base, name))
}

// InstallWindowsWorkerAt verifies, publishes and pins a worker at any target path.
func InstallWindowsWorkerAt(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID, source, destination string) error {
	ssh := WindowsHost(locator)
	if ssh == nil {
		return fmt.Errorf("worker pin requires a Windows SSH target")
	}
	if err := core.VerifyWorkerBuild(source); err != nil {
		return err
	}
	return installWindowsWorkerBinary(executor, ssh, locator, sessionID, source, windowsText(destination))
}

// installWindowsWorkerBinary checks a published build before starting it, or
// uploads and checks an executable before using it to publish and link itself.
func installWindowsWorkerBinary(executor core.CommandExecutor, ssh *core.SshTarget, locator *core.TargetsTargetLocator, sessionID, source, destination string) error {
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		return err
	}
	root, err := StoreRoot(locator, sessionID)
	if err != nil {
		return err
	}
	store := windowsText(root)
	entry := windowsJoin(windowsJoin(store, digest), "hel.exe")
	guard, err := LockGate(executor, StoreGateFor(locator, entry), sessionID, "publish a worker build")
	if err != nil {
		return err
	}
	defer guard.Release()
	literal, err := core.PowershellLiteral(entry)
	if err != nil {
		return err
	}
	dg, err := core.PowershellLiteral(digest)
	if err != nil {
		return err
	}
	script := targets.PowershellHomePath + "$ErrorActionPreference = 'Stop'; $s = P " + literal + "; try { if (-not (Test-Path -LiteralPath $s -PathType Leaf)) { exit 75 }; if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne " + dg + ") { exit 77 } } catch { $e = $_.Exception; while ($e.InnerException) { $e = $e.InnerException }; if ($e -is [IO.FileNotFoundException] -or $e -is [IO.DirectoryNotFoundException] -or (($e.HResult -band 0xFFFF) -in 2, 3)) { exit 75 }; throw }"
	check := core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, script, nil).WithPurpose("check shared Mjolnir worker")
	output, err := executor.Execute(&check)
	if err != nil {
		return err
	}
	if output.Status == 0 {
		cmd := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, entry, []string{"windows-store", "--operation", "link", "--store", store, "--digest", digest, "--root", destination}).WithPurpose("link shared Mjolnir worker")
		if _, linkErr := targets.ExecuteChecked(executor, cmd); linkErr != nil {
			// Collection can remove the last store link between the check and exec.
			// If it is still present, report the original failure instead of retrying.
			output, err = executor.Execute(&check)
			if err != nil {
				return err
			}
			if output.Status != 75 && output.Status != 77 {
				return linkErr
			}
		} else {
			collect := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, entry, []string{"windows-store", "--operation", "collect", "--store", store}).WithPurpose("collect unused worker builds")
			_, err := targets.ExecuteChecked(executor, collect)
			return err
		}
	}

	if output.Status != 75 && output.Status != 77 {
		_, err := core.CheckedCommandOutput(&check, output)
		return err
	}
	id, err := core.NewCommandID("worker-store")
	if err != nil {
		return err
	}
	upload := windowsJoin(store, ".upload-"+id)
	uploadExe := windowsJoin(upload, "hel.exe")
	up, err := core.PowershellLiteral(upload)
	if err != nil {
		return err
	}
	script = targets.PowershellHomePath + windowsTar + "$ErrorActionPreference = 'Stop'; $up = P " + up + "; New-Item -ItemType Directory -Force -Path $up | Out-Null; try { & $tar -xzf - -C $up; if ($LASTEXITCODE -ne 0) { throw 'worker upload extraction failed' }; $f = Join-Path $up 'hel.exe'; if ((Get-FileHash -LiteralPath $f -Algorithm SHA256).Hash.ToLowerInvariant() -ne " + dg + ") { throw 'uploaded Mjolnir worker digest mismatch' } } catch { Remove-Item -LiteralPath $up -Recurse -Force; throw }"
	command := core.SSHWindowsPowershellCommand(core.SshTrafficClassBulk, ssh, script, nil).WithPurpose("stage replacement Mjolnir worker")
	input, err := windowsFilesArchive([]windowsArchiveFile{{source, "hel.exe"}}, true)
	if err != nil {
		return fmt.Errorf("archive worker binary %s: %w", source, err)
	}
	defer input.Close()
	untimed := core.NewWithoutDeadline(executor)
	output, err = untimed.ExecuteWithStdin(&command, input)
	untimed.End()
	if err != nil {
		return err
	}
	if _, err = core.CheckedCommandOutput(&command, output); err != nil {
		return err
	}
	publish := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, uploadExe, []string{"windows-store", "--operation", "publish-link", "--store", store, "--upload", uploadExe, "--digest", digest, "--root", destination}).WithPurpose("publish and link Mjolnir worker")
	if _, err := targets.ExecuteChecked(executor, publish); err != nil {
		return fmt.Errorf("publish worker (upload retained at %s for later collection): %w", upload, err)
	}
	cleanup := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, entry, []string{"windows-store", "--operation", "cleanup", "--store", store, "--upload", upload}).WithPurpose("remove completed worker upload")
	if _, err := targets.ExecuteChecked(executor, cleanup); err != nil {
		return err
	}
	collect := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, entry, []string{"windows-store", "--operation", "collect", "--store", store}).WithPurpose("collect unused worker builds")
	_, err = targets.ExecuteChecked(executor, collect)
	return err
}

// WindowsPrivateWriteError explains a pre-release worker lacking the writer.
func WindowsPrivateWriteError(err error) error {
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "unrecognized subcommand 'write-private-file'") {
		return fmt.Errorf("session was started by an earlier development build; destroy and recreate it: %w", err)
	}
	return err
}

// installWorkerOverWindowsSSH creates the worker root and profile home, then
// streams the worker's private files and the profile into them.
func installWorkerOverWindowsSSH(executor core.CommandExecutor, ssh *core.SshTarget, workerRoot, controlRoot, profileHome, launchConfig, ownership, profileStage string) error {
	directories, err := func() (string, error) {
		root, err := core.PowershellLiteral(workerRoot)
		if err != nil {
			return "", err
		}
		home, err := core.PowershellLiteral(profileHome)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%sforeach ($d in @(%s, %s)) { New-Item -ItemType Directory -Force -Path (P $d) | Out-Null }",
			targets.PowershellHomePath, root, home), nil
	}()
	if _, err := targets.ExecuteChecked(executor,
		core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, directories, err).
			WithPurpose("create SSH worker directories")); err != nil {
		return err
	}
	for _, file := range []windowsArchiveFile{
		{launchConfig, "launch.json"}, {ownership, "ownership.json"},
		{filepath.Join(filepath.Dir(ownership), core.WorkerPeerFile), "peer.json"},
	} {
		input, err := os.Open(file.source)
		if err != nil {
			return err
		}
		info, err := input.Stat()
		if err != nil {
			input.Close()
			return err
		}
		command := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, targets.WindowsWorkerBinary(controlRoot), []string{"write-private-file", "--path", windowsJoin(workerRoot, file.name), "--size", strconv.FormatInt(info.Size(), 10)}).WithPurpose("upload private worker file")
		output, runErr := executor.ExecuteWithStdin(&command, input)
		closeErr := input.Close()
		if runErr != nil {
			return fmt.Errorf("stream private worker file %s: %w", file.name, runErr)
		}
		if closeErr != nil {
			return closeErr
		}
		if _, err := core.CheckedCommandOutput(&command, output); err != nil {
			return WindowsPrivateWriteError(err)
		}
	}

	// `profileHome` is the directory the tar unpacks into, created above.
	archive, err := windowsProfileArchive(profileStage)
	if err != nil {
		return err
	}
	defer archive.Close()
	command := unpackCommand(ssh, core.SshTrafficClassBulk, "-xzf", profileHome, "install SSH harness profile allowlist").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	// The byte stream takes as long as the link needs; an operation deadline
	// would cut a progressing transfer off (#1571). A cancellation still stops
	// it.
	output, err := executor.ExecuteWithStdinWithoutDeadline(&command, archive)
	if err != nil {
		return fmt.Errorf("stream staged harness profile archive: %w", err)
	}
	_, err = core.CheckedCommandOutput(&command, output)
	return err
}

// windowsArchiveFile is a file to archive: its source path and its name
// inside the tar.
type windowsArchiveFile struct {
	source string
	name   string
}

// windowsFilesArchive is a tar of files, gzipped when gzipped. It is a
// temporary file, so it is complete before the first byte is sent.
func windowsFilesArchive(files []windowsArchiveFile, gzipped bool) (*os.File, error) {
	file, err := profileArchiveSpool()
	if err != nil {
		return nil, fmt.Errorf("create private archive: %w", rustIOError(err))
	}
	fail := func(err error) (*os.File, error) {
		file.Close()
		return nil, err
	}
	var sink io.Writer = file
	var encoder *gzip.Writer
	if gzipped {
		encoder, _ = gzip.NewWriterLevel(file, gzip.BestSpeed)
		sink = encoder
	}
	archive := tar.NewWriter(sink)
	for _, entry := range files {
		if err := windowsAppendFile(archive, entry.source, entry.name); err != nil {
			return fail(fmt.Errorf("archive %s: %w", entry.source, err))
		}
	}
	if err := archive.Close(); err != nil {
		return fail(fmt.Errorf("finish archive: %w", rustIOError(err)))
	}
	if encoder != nil {
		if err := encoder.Close(); err != nil {
			return fail(fmt.Errorf("finish archive: %w", rustIOError(err)))
		}
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fail(rustIOError(err))
	}
	return file, nil
}

func windowsAppendFile(archive *tar.Writer, source, name string) error {
	info, err := os.Stat(source)
	if err != nil {
		return rustIOError(err)
	}
	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = name
	if info.IsDir() {
		header.Name += "/"
	}
	if err := archive.WriteHeader(header); err != nil {
		return rustIOError(err)
	}
	if !info.Mode().IsRegular() {
		return nil
	}
	input, err := os.Open(source)
	if err != nil {
		return rustIOError(err)
	}
	defer input.Close()
	if _, err := io.Copy(archive, input); err != nil {
		return rustIOError(err)
	}
	return nil
}

// windowsProfileArchive is the staged profile as a gzipped tar of its files.
// Links are followed, so a shared login or skill arrives as the file it
// names.
func windowsProfileArchive(stage string) (*os.File, error) {
	file, err := profileArchiveSpool()
	if err != nil {
		return nil, fmt.Errorf("create private profile archive: %w", rustIOError(err))
	}
	fail := func(err error) (*os.File, error) {
		file.Close()
		return nil, err
	}
	encoder, _ := gzip.NewWriterLevel(file, gzip.BestSpeed)
	archive := tar.NewWriter(encoder)
	if err := windowsAppendTree(archive, stage, ""); err != nil {
		return fail(err)
	}
	if err := archive.Close(); err != nil {
		return fail(fmt.Errorf("finish profile archive: %w", rustIOError(err)))
	}
	if err := encoder.Close(); err != nil {
		return fail(fmt.Errorf("finish profile archive: %w", rustIOError(err)))
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fail(rustIOError(err))
	}
	return file, nil
}

// windowsAppendTree adds the directory at path, named name inside the tar
// ("" for the root, which is not an entry), and everything under it,
// following links.
func windowsAppendTree(archive *tar.Writer, path, name string) error {
	if name != "" {
		if err := windowsAppendFile(archive, path, name); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return rustIOError(err)
	}
	for _, entry := range entries {
		child := filepath.Join(path, entry.Name())
		childName := entry.Name()
		if name != "" {
			childName = name + "/" + childName
		}
		info, err := os.Stat(child)
		if err != nil {
			return rustIOError(err)
		}
		if info.IsDir() {
			if err := windowsAppendTree(archive, child, childName); err != nil {
				return err
			}
			continue
		}
		if err := windowsAppendFile(archive, child, childName); err != nil {
			return err
		}
	}
	return nil
}
