// Port of mj-worker-staging/src/worker_binary/windows.rs.

// Installing a worker on a Windows SSH host.
//
// A Windows host has no `sh`, `ln`, `sha256sum` or `chmod`, so none of the
// POSIX install scripts run there. This is the one place that knows how a
// worker binary, its three private files and its profile reach one:
//
//   - the binary is stored once per build at
//     `.local\share\hel\worker-binaries\<sha256>\hel.exe` and hard-linked (or
//     copied) to `<worker-root>\hel.exe`, so a build uploads at most once;
//   - an upload streams the binary as a gzipped tar into `tar.exe`, which
//     PowerShell lets inherit its stdin, and PowerShell then verifies the
//     SHA-256 before publishing it;
//   - `launch.json`, `ownership.json` and `peer.json` stream as one tar into
//     `tar.exe` too. No script reads its own stdin: PowerShell's
//     `[Console]::OpenStandardInput()` stalls after a few KiB over Windows
//     OpenSSH;
//   - the profile is a gzipped tar that `tar.exe` unpacks into the profile
//     home. Windows inherits the user's profile ACL, so nothing narrows file
//     permissions.
//
// Collecting unused store entries is not done on Windows.

package workerstaging

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
// `-xzf`). `tar.exe` inherits PowerShell's stdin; see ensureWindowsPublished.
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

// Link script statuses, as for the POSIX store: the entry is missing, or its
// bytes do not match the build.
const (
	windowsLinkMissing        = 75
	windowsLinkDigestMismatch = 77
)

// WindowsHost is the SSH target of a locator whose host runs Windows
// (HostOS) and is reached over SSH, or nil. It picks the SSH builders below;
// a gate that asks only whether the host is Windows asks HostOS, which also
// answers for a local Windows session (this machine), which none of these
// builders can serve.
func WindowsHost(locator *core.TargetsTargetLocator) *core.SshTarget {
	if locator.HostOS().IsWindows() && locator.Kind == core.TargetsTargetLocatorSshBare {
		return locator.SSH
	}
	return nil
}

func windowsText(path string) string {
	return core.TextForSSH(core.SshHostOsWindows, path)
}

func windowsJoin(base, name string) string {
	return windowsText(core.JoinForSSH(core.SshHostOsWindows, base, name))
}

// installWindowsWorkerBinary installs `source` as `destination` (a path
// under the session's worker root).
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
	published := windowsJoin(windowsJoin(store, digest), "hel.exe")
	publish := false
	for range 3 {
		if publish {
			if err := ensureWindowsPublished(executor, ssh, locator, sessionID, source, store, digest); err != nil {
				return err
			}
		}
		command := windowsLinkCommand(ssh, published, destination, digest)
		output, err := executor.Execute(&command)
		if err != nil {
			return err
		}
		switch output.Status {
		case 0:
			return nil
		case windowsLinkMissing, windowsLinkDigestMismatch:
			publish = true
		default:
			return fmt.Errorf("install shared Mjolnir worker: %s", strings.TrimSpace(core.LossyUTF8(output.Stderr)))
		}
	}
	return errors.New("shared Mjolnir worker repeatedly failed verification during installation")
}

// windowsLinkCommand hard-links (else copies) the published build to
// `destination`, verifying its digest first.
func windowsLinkCommand(ssh *core.SshTarget, published, destination, digest string) core.CommandSpec {
	script, err := func() (string, error) {
		published, err := core.PowershellLiteral(published)
		if err != nil {
			return "", err
		}
		destination, err := core.PowershellLiteral(destination)
		if err != nil {
			return "", err
		}
		digest, err := core.PowershellLiteral(digest)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(
			"%s$s = P %s; $d = P %s; %s "+
				"New-Item -ItemType Directory -Force -Path (Split-Path -Parent $d) | Out-Null; "+
				"$t = $d + '.next'; if (Test-Path -LiteralPath $t) { Remove-Item -LiteralPath $t -Force }; "+
				"try { New-Item -ItemType HardLink -Path $t -Target $s | Out-Null } catch { Copy-Item -LiteralPath $s -Destination $t }; "+
				"Move-Item -LiteralPath $t -Destination $d -Force",
			targets.PowershellHomePath, published, destination, windowsPublishedCheck(digest)), nil
	}()
	return core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, script, err).
		WithPurpose("link shared Mjolnir worker into session")
}

// windowsPublishedCheck is PowerShell that leaves the script when `$s` is not
// a file holding the build `digest` (a quoted literal): the link statuses
// above.
func windowsPublishedCheck(digest string) string {
	return fmt.Sprintf(
		"if (-not (Test-Path -LiteralPath $s -PathType Leaf)) { exit %d }; "+
			"if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne %s) { exit %d }; ",
		windowsLinkMissing, digest, windowsLinkDigestMismatch)
}

// windowsAlreadyPublished is whether `published` already holds the build,
// which another transfer may have put there while this one waited for the
// gate.
func windowsAlreadyPublished(executor core.CommandExecutor, ssh *core.SshTarget, published, digest string) (bool, error) {
	script, err := func() (string, error) {
		publishedLiteral, err := core.PowershellLiteral(published)
		if err != nil {
			return "", err
		}
		digestLiteral, err := core.PowershellLiteral(digest)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s$s = P %s; %s", targets.PowershellHomePath, publishedLiteral, windowsPublishedCheck(digestLiteral)), nil
	}()
	command := core.SSHWindowsPowershellCommand(core.SshTrafficClassControl, ssh, script, err).
		WithPurpose("check the shared Mjolnir worker store")
	output, err := executor.Execute(&command)
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return true, nil
	case windowsLinkMissing, windowsLinkDigestMismatch:
		return false, nil
	}
	return false, fmt.Errorf("check the shared Mjolnir worker store: %s", strings.TrimSpace(core.LossyUTF8(output.Stderr)))
}

// ensureWindowsPublished uploads a build into the store unless another transfer
// already did.
func ensureWindowsPublished(executor core.CommandExecutor, ssh *core.SshTarget, locator *core.TargetsTargetLocator, sessionID, source, store, digest string) error {
	directory := windowsJoin(store, digest)
	gate := StoreGateFor(locator, directory)
	guard, err := LockGate(executor, gate, sessionID, "publish a worker build")
	if err != nil {
		return err
	}
	defer guard.Release()
	// Whoever held the gate before this may have published the build.
	already, err := windowsAlreadyPublished(executor, ssh, windowsJoin(directory, "hel.exe"), digest)
	if err != nil {
		return err
	}
	if already {
		return nil
	}
	id, err := core.NewCommandID("worker-store")
	if err != nil {
		return err
	}
	upload := windowsJoin(store, ".upload-"+id)
	script, scriptErr := func() (string, error) {
		store, err := core.PowershellLiteral(store)
		if err != nil {
			return "", err
		}
		upload, err := core.PowershellLiteral(upload)
		if err != nil {
			return "", err
		}
		digest, err := core.PowershellLiteral(digest)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf(
			"%s%s$store = P %s; $up = P %s; $dg = %s; "+
				"function Sha256Of($f) { (Get-FileHash -LiteralPath $f -Algorithm SHA256).Hash.ToLowerInvariant() }; "+
				"New-Item -ItemType Directory -Force -Path $up | Out-Null; "+
				"try { "+
				"$f = Join-Path $up 'hel.exe'; "+
				"& $tar -xzf - -C $up; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }; "+
				"if ((Sha256Of $f) -ne $dg) { [Console]::Error.WriteLine('uploaded Mjolnir worker digest mismatch'); exit 77 }; "+
				"$pub = Join-Path $store $dg; $pf = Join-Path $pub 'hel.exe'; "+
				"$lf = Join-Path $store ('.' + $dg + '.lock'); $lk = $null; $backoff = 50; "+
				"while (-not $lk) { try { $lk = [IO.File]::Open($lf, [IO.FileMode]::OpenOrCreate, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None) } "+
				"catch { $e = if ($_.Exception.InnerException) { $_.Exception.InnerException } else { $_.Exception }; "+
				"if (-not ($e -is [IO.IOException]) -or (($e.HResult -band 0xFFFF) -notin 32, 33)) { throw }; "+
				"Start-Sleep -Milliseconds $backoff; if ($backoff -lt 250) { $backoff += 50 } } }; "+
				"try { "+
				"if (-not ((Test-Path -LiteralPath $pf -PathType Leaf) -and ((Sha256Of $pf) -eq $dg))) { "+
				"if (Test-Path -LiteralPath $pub) { Remove-Item -LiteralPath $pub -Recurse -Force }; "+
				"[IO.Directory]::Move($up, $pub) } "+
				"} finally { $lk.Dispose() } "+
				"} finally { if (Test-Path -LiteralPath $up) { Remove-Item -LiteralPath $up -Recurse -Force } }",
			targets.PowershellHomePath, windowsTar, store, upload, digest), nil
	}()
	command := core.SSHWindowsPowershellCommand(core.SshTrafficClassBulk, ssh, script, scriptErr).
		WithPurpose("stage replacement Mjolnir worker")
	// The bytes go to `tar.exe`, which inherits PowerShell's stdin. A
	// PowerShell read of its own stdin (`[Console]::OpenStandardInput()`)
	// stalls after a few KiB over Windows OpenSSH, so no script reads the
	// stream itself. The remote end has no `gzip`, so the archive is gzipped
	// here.
	input, err := windowsFilesArchive([]windowsArchiveFile{{source, "hel.exe"}}, true)
	if err != nil {
		return fmt.Errorf("archive worker binary %s: %w", source, err)
	}
	defer input.Close()
	untimed := core.NewWithoutDeadline(executor)
	output, err := untimed.ExecuteWithStdin(&command, input)
	untimed.End()
	if err != nil {
		return err
	}
	_, err = core.CheckedCommandOutput(&command, output)
	return err
}

// installWorkerOverWindowsSSH creates the worker root and profile home, then
// streams the worker's private files and the profile into them.
func installWorkerOverWindowsSSH(executor core.CommandExecutor, ssh *core.SshTarget, workerRoot, profileHome, launchConfig, ownership, profileStage string) error {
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
	// One archive for the three files, unpacked straight into the new worker
	// root: no worker runs there yet, so nothing reads them half-written.
	private, err := windowsFilesArchive([]windowsArchiveFile{
		{launchConfig, "launch.json"},
		{ownership, "ownership.json"},
		{filepath.Join(filepath.Dir(ownership), core.WorkerPeerFile), "peer.json"},
	}, false)
	if err != nil {
		return err
	}
	defer private.Close()
	command := unpackCommand(ssh, core.SshTrafficClassControl, "-xf", workerRoot, "upload SSH worker files")
	output, err := executor.ExecuteWithStdin(&command, private)
	if err != nil {
		return fmt.Errorf("stream private worker files: %w", err)
	}
	if _, err := core.CheckedCommandOutput(&command, output); err != nil {
		return err
	}
	// `profileHome` is the directory the tar unpacks into, created above.
	archive, err := windowsProfileArchive(profileStage)
	if err != nil {
		return err
	}
	defer archive.Close()
	command = unpackCommand(ssh, core.SshTrafficClassBulk, "-xzf", profileHome, "install SSH harness profile allowlist").
		WithStage(core.ProvisionStage{Kind: core.ProvisionStageSyncing})
	// The byte stream takes as long as the link needs; an operation deadline
	// would cut a progressing transfer off (#1571). A cancellation still stops
	// it.
	output, err = executor.ExecuteWithStdinWithoutDeadline(&command, archive)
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
