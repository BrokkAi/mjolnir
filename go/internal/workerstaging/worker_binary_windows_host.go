// Port of mj-worker-staging/src/worker_binary/windows.rs.

// Installing a worker on a Windows SSH host.
//
// A Windows host receives the worker and profile as tar streams and private
// configuration through the verified worker's stdin.

package workerstaging

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

// WindowsHost is the SSH target of a locator that is a Windows host, or nil.

func WindowsHost(locator *core.TargetsTargetLocator) *core.SshTarget {
	if windows, ok := targets.WindowsTargetOf(locator); ok {
		return windows.SSH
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

// EnsureWindowsWorkerPublished ensures source is verified in the host store
// and returns its target path, without creating a session or a pin.
func EnsureWindowsWorkerPublished(executor core.CommandExecutor, locator *core.TargetsTargetLocator, source string) (_ string, err error) {
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	return ensureWindowsWorkerPublished(ctx, executor, locator, source)
}

func ensureWindowsWorkerPublished(ctx context.Context, executor core.CommandExecutor, locator *core.TargetsTargetLocator, source string) (string, error) {
	ssh := WindowsHost(locator)
	if ssh == nil {
		return "", fmt.Errorf("worker publication requires a Windows SSH target")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := core.VerifyWorkerBuild(source); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := installWindowsWorkerBinaryWithDigestContext(ctx, executor, ssh, locator, "", source, "", digest); err != nil {
		return "", err
	}
	return windowsJoin(windowsJoin(WindowsWorkerStoreRoot(), digest), "hel.exe"), nil
}

// Only the store's verify and ensure commands reserve status 77 for a
// digest mismatch. An arbitrary worker command may itself exit with 77.
func windowsStoreNeedsUpload(executor core.CommandExecutor, ssh *core.SshTarget, entry, expectedDigest string, check *core.CommandSpec) (bool, error) {
	output, err := runWindowsStoreOperation(false, func() (core.CommandOutput, error) {
		return executor.Execute(check)
	}, nil)
	if errors.Is(err, errWindowsWorkerMissing) {
		return true, nil
	}
	// A damaged image may never run far enough to verify itself. Only
	// publication may consult the file again, never a mutation deciding
	// whether it can retry.
	if errors.Is(err, errWindowsWorkerUnframed) && output.Status > 0 && output.Status != core.SSHTransportExitStatus {
		probe := core.SSHWindowsStoreDigestCommand(ssh, entry).WithPurpose("check shared Windows worker digest")
		if result, probeErr := executor.Execute(&probe); probeErr == nil && core.WindowsStoreDigestMismatch(result, expectedDigest) {
			return true, nil
		}
	}
	if err != nil {
		return false, err
	}
	switch output.Status {
	case 0:
		return false, nil
	case workerstore.WindowsStoreDigestMismatchExitCode:
		return true, nil
	default:
		return false, fmt.Errorf("verify shared Windows worker exited with status %d: %s", output.Status, output.Stderr)
	}
}

// EnsureWindowsRecoverySource publishes an already verified startup pin.
func EnsureWindowsRecoverySource(executor core.CommandExecutor, locator *core.TargetsTargetLocator, source RecoveryWorkerSource) error {
	ssh := WindowsHost(locator)
	if ssh == nil {
		return errors.New("worker publication requires a Windows SSH target")
	}
	return installWindowsWorkerBinaryWithDigest(executor, ssh, locator, "", source.Path, "", source.Digest)
}

// installWindowsWorkerBinary checks a published build before starting it, or
// uploads and checks an executable before using it to publish and link itself.
type windowsStagingSweep struct {
	root        string
	live        []string
	requireRoot bool
}

func installWindowsWorkerBinary(executor core.CommandExecutor, ssh *core.SshTarget, locator *core.TargetsTargetLocator, sessionID, source, destination string, sweep ...windowsStagingSweep) error {
	digest, err := core.WorkerExecutableDigest(source)
	if err != nil {
		return err
	}
	return installWindowsWorkerBinaryWithDigest(executor, ssh, locator, sessionID, source, destination, digest, sweep...)
}

func installWindowsWorkerBinaryWithDigest(executor core.CommandExecutor, ssh *core.SshTarget, locator *core.TargetsTargetLocator, sessionID, source, destination, digest string, sweep ...windowsStagingSweep) (err error) {
	ctx, cancel := workerDownloadContext(context.Background(), executor)
	defer cancel(&err)
	return installWindowsWorkerBinaryWithDigestContext(ctx, executor, ssh, locator, sessionID, source, destination, digest, sweep...)
}

func installWindowsWorkerBinaryWithDigestContext(ctx context.Context, executor core.CommandExecutor, ssh *core.SshTarget, locator *core.TargetsTargetLocator, sessionID, source, destination, digest string, sweep ...windowsStagingSweep) error {
	store := WindowsWorkerStoreRoot()
	if sessionID != "" {
		root, err := StoreRoot(locator, sessionID)
		if err != nil {
			return err
		}
		store = windowsText(root)
	}
	entry := windowsJoin(windowsJoin(store, digest), "hel.exe")
	gateOwner := sessionID
	if gateOwner == "" {
		gateOwner = "host action"
	}
	guard, err := LockGate(executor, StoreGateFor(locator, entry), gateOwner, "publish a worker build")
	if err != nil {
		return err
	}
	defer guard.Release()
	var sweepArgs []string
	var sweepInput []byte
	if len(sweep) > 0 {
		sweepArgs = []string{"--sweep-root", windowsText(sweep[0].root)}
		if sweep[0].requireRoot {
			sweepArgs = append(sweepArgs, "--require-root")
		}
		sweepInput, err = json.Marshal(sweep[0].live)
		if err != nil {
			return err
		}
	}
	addSweep := func(command core.CommandSpec) core.CommandSpec {
		if len(sweep) > 0 {
			return command.WithSensitiveStdin(sweepInput)
		}
		return command
	}
	operation := "verify"
	checkArgs := []string{"windows-store", "--operation", operation, "--expected-digest", digest}
	if destination == "" {
		checkArgs = []string{"windows-store", "--operation", "ensure", "--expected-digest", digest, "--store", store}
	}
	check := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, entry, append([]string{"--hel-run"}, checkArgs...)).WithPurpose("verify shared Mjolnir worker")
	checkStore := func() (bool, error) { return windowsStoreNeedsUpload(executor, ssh, entry, digest, &check) }
	miss, checkErr := checkStore()
	if checkErr != nil {
		return checkErr
	}
	if !miss {
		if destination == "" {
			return nil
		}
		linkArgs := append([]string{"windows-store", "--operation", "link", "--store", store, "--expected-digest", digest, "--root", destination}, sweepArgs...)
		link := addSweep(targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, entry, linkArgs).WithPurpose("link shared Mjolnir worker"))
		linkOutput, linkErr := executor.Execute(&link)
		if linkErr == nil {
			_, linkErr = targets.CheckOutput(&link, linkOutput)
		}
		if linkErr != nil {
			// Only a failed fresh verification permits a new upload; otherwise report
			// the actual link failure instead of hiding it.
			miss, checkErr = checkStore()
			if checkErr != nil || !miss {
				return linkErr
			}
		} else {
			return nil
		}
	}

	id, err := core.NewCommandID("worker-store")
	if err != nil {
		return err
	}
	upload := windowsJoin(store, ".upload-"+id)
	if err := targets.EnsureRoomFor(locator, []string{upload},
		func() (uint64, error) { return FileSize(source) },
		"stage the replacement Mjolnir worker"); err != nil {
		return err
	}
	uploadExe := windowsJoin(upload, "hel.exe")
	command := core.SSHWindowsSystemTarCommandInHome(core.SshTrafficClassBulk, ssh, []string{"-xzf", "-"}).WithPurpose("stage replacement Mjolnir worker")

	input, err := windowsFilesArchive(ctx, []windowsArchiveFile{{source, strings.ReplaceAll(uploadExe, `\`, "/")}}, true)
	if err != nil {
		return fmt.Errorf("archive worker binary %s: %w", source, err)
	}
	defer input.Close() //nolint:errcheck // unnamed scratch file, already read back
	untimed := core.NewWithoutDeadline(executor)
	output, err := untimed.ExecuteWithStdin(&command, input)
	untimed.End()
	if err != nil {
		return err
	}
	if _, err = core.CheckedCommandOutput(&command, output); err != nil {
		return err
	}
	publishArgs := []string{"windows-store", "--operation", "publish", "--store", store, "--upload", uploadExe, "--expected-digest", digest}
	if destination != "" {
		publishArgs = append(publishArgs, "--root", destination)
	}
	publishArgs = append(publishArgs, sweepArgs...)
	publish := addSweep(targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, uploadExe, publishArgs).WithPurpose("publish and link Mjolnir worker"))
	if _, err := targets.ExecuteChecked(executor, publish); err != nil {
		return fmt.Errorf("publish worker (upload retained at %s for later collection): %w", upload, err)
	}
	cleanup := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, entry, []string{"windows-store", "--operation", "cleanup", "--store", store, "--upload", upload}).WithPurpose("remove completed worker upload")
	if _, err := targets.ExecuteChecked(executor, cleanup); err != nil {
		if executor.CancellationRequested() || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, core.ErrOperationCancelled) {
			slog.Debug("completed Windows worker upload cleanup cancelled", "upload", upload, "error", err)
		} else {
			slog.Warn("could not remove completed Windows worker upload; upload folder remains", "upload", upload, "error", err)
		}
	}
	return nil
}

// ErrWindowsWorkerNeedsPreparation means preparation must run outside a permit.
var ErrWindowsWorkerNeedsPreparation = errors.New("Windows worker build needs preparation")

// WindowsPrivateWriteError explains a pre-release worker lacking the writer.
func WindowsPrivateWriteError(err error) error {
	if err != nil && (strings.Contains(strings.ToLower(err.Error()), "unrecognized subcommand 'write-private-file'") || strings.Contains(strings.ToLower(err.Error()), "unrecognized subcommand 'ensure-directory'")) {
		return fmt.Errorf("session was started by an earlier development build; destroy and recreate it: %w", err)
	}
	return err
}

func installWorkerOverWindowsSSHNamed(executor core.CommandExecutor, ssh *core.SshTarget, workerRoot, controlRoot, profileHome, profileStage string, files []workerFile) error {
	for _, directory := range []string{workerRoot, profileHome} {
		command := targets.WindowsWorkerSubcommand(core.SshTrafficClassControl, ssh, targets.WindowsWorkerBinary(controlRoot), []string{"ensure-directory", "--path", windowsText(directory)}).WithPurpose("create SSH worker directory")
		if _, err := targets.ExecuteChecked(executor, command); err != nil {
			return WindowsPrivateWriteError(err)
		}
	}

	for _, file := range files {
		input, err := os.Open(file.source)
		if err != nil {
			return err
		}
		info, err := input.Stat()
		if err != nil {
			input.Close() //nolint:errcheck // read-only handle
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
	defer archive.Close() //nolint:errcheck // unnamed scratch file, already read back
	command := core.SSHWindowsSystemTarCommandInHome(core.SshTrafficClassBulk, ssh, []string{"-xzf", "-", "-C", windowsText(profileHome)}).WithPurpose("install SSH harness profile allowlist").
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
func windowsFilesArchive(ctx context.Context, files []windowsArchiveFile, gzipped bool) (*os.File, error) {
	return windowsFilesArchiveUsing(ctx, files, gzipped, func(path string) (io.ReadCloser, error) { return os.Open(path) })
}

func windowsFilesArchiveUsing(ctx context.Context, files []windowsArchiveFile, gzipped bool, open func(string) (io.ReadCloser, error)) (*os.File, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, err := profileArchiveSpool()
	if err != nil {
		return nil, fmt.Errorf("create private archive: %w", rustIOError(err))
	}
	fail := func(err error) (*os.File, error) {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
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
		if err := windowsAppendFile(ctx, archive, entry.source, entry.name, open); err != nil {
			return fail(fmt.Errorf("archive %s: %w", entry.source, err))
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if err := archive.Close(); err != nil {
		return fail(fmt.Errorf("finish archive: %w", rustIOError(err)))
	}
	if encoder != nil {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if err := encoder.Close(); err != nil {
			return fail(fmt.Errorf("finish archive: %w", rustIOError(err)))
		}
	}
	if err := ctx.Err(); err != nil {
		return fail(err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return fail(rustIOError(err))
	}
	return file, nil
}

func windowsAppendFile(ctx context.Context, archive *tar.Writer, source, name string, open func(string) (io.ReadCloser, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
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
	input, err := open(source)
	if err != nil {
		return rustIOError(err)
	}
	defer input.Close() //nolint:errcheck // read-only handle
	if _, err := io.Copy(archive, preparationReader{ctx: ctx, reader: input}); err != nil {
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
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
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
		if err := windowsAppendFile(context.Background(), archive, path, name, func(path string) (io.ReadCloser, error) { return os.Open(path) }); err != nil {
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
		if err := windowsAppendFile(context.Background(), archive, child, childName, func(path string) (io.ReadCloser, error) { return os.Open(path) }); err != nil {
			return err
		}
	}
	return nil
}
