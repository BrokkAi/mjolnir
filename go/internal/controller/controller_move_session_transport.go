// Port of mj-controller/src/controller/move_session/transport.rs.

// Direct archive + `.mj/keep/` transport for Move operations.
//
// Chooses the transfer route in strict order:
// 1. **SameHost**: single host-local pipe through `exec -i` wrappers; zero
//    bytes leave the host.
// 2. **DirectPush**: ephemeral ed25519 keypair + verified peer `known_hosts`
//    (`StrictHostKeyChecking=yes`, `HostKeyAlias`) + restricted
//    `authorized_keys` on destination + optional shared EC2 SG ingress grant.
// 3. **DirectPull**: reverse direction when source cannot reach destination.
// 4. **DaemonStream**: streams source stdout through daemon memory directly
//    into destination stdin without writing to daemon disk.

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Preview the transfer route without mutating any host, key, or AWS resource.
func PreviewTransferRoute(source *core.TargetsTargetLocator, destination *core.TargetsTargetLocator) core.RoutePreview {
	if TargetsShareHost(source, destination) {
		return core.RoutePreviewSameHost
	}
	return core.RoutePreviewDirectOrDaemonStream
}

// Normalized host identity used to decide whether two targets share a machine.
//
//sumtype:decl
type hostIdentity interface{ isHostIdentity() }

type hostIdentityLocal struct{}

type hostIdentitySsh struct {
	value core.SshTarget
}

func (hostIdentityLocal) isHostIdentity() {}
func (hostIdentitySsh) isHostIdentity()   {}

// locatorSSH is the SSH target of a locator kind that carries one.
func locatorSSH(locator *core.TargetsTargetLocator) core.SshTarget {
	if locator.SSH == nil {
		return core.SshTarget{}
	}
	return locator.SSH.Clone()
}

func transportHostIdentity(locator *core.TargetsTargetLocator) hostIdentity {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorLocalPodman,
		core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorAppleContainer:
		return hostIdentityLocal{}
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare,
		core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer, core.TargetsTargetLocatorSshNitro:
		return hostIdentitySsh{value: locatorSSH(locator)}
	}
	panic(fmt.Sprintf("unknown target locator kind %q", locator.Kind))
}

// Returns `true` when `source` and `destination` resolve to the same machine
// (both local, or equal SSH host identity).
func TargetsShareHost(source *core.TargetsTargetLocator, destination *core.TargetsTargetLocator) bool {
	switch left := transportHostIdentity(source).(type) {
	case hostIdentityLocal:
		_, local := transportHostIdentity(destination).(hostIdentityLocal)
		return local
	case hostIdentitySsh:
		right, ssh := transportHostIdentity(destination).(hostIdentitySsh)
		return ssh && left.value.Destination == right.value.Destination && slices.Equal(left.value.SSHArgs, right.value.SSHArgs)
	}
	panic("unreachable host identity")
}

// Optional `.mj/keep/` transfer parameters threaded into export/receive commands.
//
// Rust derives: Debug, Clone, Default, PartialEq, Eq
type KeepTransferOptions struct {
	// Source `.mj/keep/<session-id>/` directory to stream after the archive.
	KeepDir *string
	// Destination `.mj/keep/<session-id>/` directory to extract into.
	KeepDest *string
	// Relative paths under `keep_dir` to exclude from the keep tar stream.
	Skip []string
}

// clone is `KeepTransferOptions::clone`: a copy that shares nothing.
func (k KeepTransferOptions) clone() KeepTransferOptions {
	return KeepTransferOptions{
		KeepDir:  copyOptionalString(k.KeepDir),
		KeepDest: copyOptionalString(k.KeepDest),
		Skip:     slices.Clone(k.Skip),
	}
}

// Worker binaries and `.mj/keep/` options for framed Move streams
// (`export-move-stream | receive-move-stream`). Used on `SameHost` and
// `DaemonStream` routes even when direct host-to-host SSH is unavailable.
type WorkerStreamConfig struct {
	SourceWorkerBin      string
	DestinationWorkerBin string
	Keep                 KeepTransferOptions
}

// workerStreamConfig is the stream configuration `peer` carries.
func (d *DirectPeerConfig) workerStreamConfig() *WorkerStreamConfig {
	return &WorkerStreamConfig{
		SourceWorkerBin:      d.SourceWorkerBin,
		DestinationWorkerBin: d.DestinationWorkerBin,
		Keep:                 d.Keep.clone(),
	}
}

// Verified outcome of a Move archive (+ optional `.mj/keep/`) transfer.
type TransferReceipt struct {
	Route core.TransferRoute
	// `.mj/keep/` tar payload size in bytes reported by `receive-move-stream`
	// (0 when no keep directory was streamed or a raw transfer ran).
	KeepBytes uint64
}

func parseKeepTarBytes(stdout []byte) uint64 {
	text := core.LossyUTF8(stdout)
	lines := strings.Split(text, "\n")
	lastLine := ""
	for index := len(lines) - 1; index >= 0; index-- {
		if strings.TrimSpace(lines[index]) != "" {
			lastLine = lines[index]
			break
		}
	}
	var receipt checkpoint.MoveStreamReceipt
	if err := json.Unmarshal([]byte(strings.TrimSpace(lastLine)), &receipt); err != nil {
		return 0
	}
	return receipt.KeepTarBytes
}

// Optional parameters for direct host-to-host SSH push/pull transfers.
type DirectPeerConfig struct {
	OperationID string
	// Initiator's source address for `from="<addr>"` in `authorized_keys`.
	SourceAddress string
	// Destination's address for `from="<addr>"` on reverse pull.
	DestinationAddress string
	// SSH `user@host` (or host) used by source when pushing to destination.
	DestinationSSHDestination string
	// SSH `user@host` (or host) used by destination when pulling from source.
	SourceSSHDestination string
	// Verified SSH host key line for destination (without alias prefix).
	DestinationHostKey string
	// Verified SSH host key line for source (without alias prefix).
	SourceHostKey string
	// Stage directory on source host for temporary private key & `known_hosts`.
	SourceStageDir string
	// Stage directory on destination host for temporary private key & `known_hosts`.
	DestinationStageDir string
	// Path to `authorized_keys` on destination host (for DirectPush).
	DestinationAuthorizedKeys string
	// Path to `authorized_keys` on source host (for DirectPull).
	SourceAuthorizedKeys string
	// Worker binary that runs `export-move-stream` for the source: inside the
	// source container when container-backed, otherwise on the host.
	SourceWorkerBin string
	// Worker binary that runs `receive-move-stream` for the destination:
	// inside the destination container when container-backed, otherwise on
	// the host.
	DestinationWorkerBin string
	// Host-side worker binary running `worker authorized-keys install|remove`
	// on the source host. Differs from `source_worker_bin` for containers.
	SourceHostWorkerBin string
	// Host-side worker binary running `worker authorized-keys install|remove`
	// on the destination host. Differs from `destination_worker_bin` for
	// containers.
	DestinationHostWorkerBin string
	// Optional EC2 SG grant key to open on destination for DirectPush.
	DestinationEC2Grant *Ec2GrantTarget
	// Optional EC2 SG grant key to open on source for DirectPull.
	SourceEC2Grant *Ec2GrantTarget
	// Optional `.mj/keep/` source, destination, and `--skip` exclusions.
	Keep KeepTransferOptions
	// Reports whether every credential this transfer created was removed.
	Cleanup DirectCleanupTracker
}

// Shared record of whether the credentials a direct transfer created were all
// removed. Clones observe the same state, so the caller can read it even when
// the transfer returns an error.
//
// Clean means every removal the transfer's cleanup guards ran (the
// `authorized_keys` entry and the staged key and `known_hosts` files) exited
// zero; a transfer that created nothing is trivially clean.
//
// Rust derives: Debug, Clone, Default
//
// Rust's `Default` allocates the shared cell. A Go zero value has none, so a
// transfer allocates it before it first copies the tracker (see `ensure`);
// until then nothing was created and the tracker reads as clean.
type DirectCleanupTracker struct {
	dirty *atomic.Bool
}

// NewDirectCleanupTracker is `DirectCleanupTracker::default()`.
func NewDirectCleanupTracker() DirectCleanupTracker {
	return DirectCleanupTracker{dirty: new(atomic.Bool)}
}

// ensure allocates the shared cell of a tracker built without
// NewDirectCleanupTracker, before any copy of the tracker is made.
func (d *DirectCleanupTracker) ensure() {
	if d.dirty == nil {
		d.dirty = new(atomic.Bool)
	}
}

func (d *DirectCleanupTracker) markDirty() {
	d.ensure()
	d.dirty.Store(true)
}

// True when no cleanup failed so far. Read after the transfer returned.
func (d *DirectCleanupTracker) IsClean() bool {
	return d.dirty == nil || !d.dirty.Load()
}

// Transfer `source_path` on `source` to `destination_path` on `destination`
// and verify its SHA-256 at the destination.
//
// Chooses `SameHost` when both targets share a machine, otherwise falls back
// to `DaemonStream` (use [`transfer_archive_with_direct`] when direct SSH
// peer metadata and optional EC2 grant manager are available).
func TransferArchive(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, sha256Arg string, executor core.CommandExecutor) (core.TransferRoute, error) {
	if TargetsShareHost(source, destination) {
		if err := transferSameHost(source, sourcePath, destination, destinationPath, sha256Arg, executor); err != nil {
			return "", err
		}
		return core.TransferRouteSameHost, nil
	}

	if err := transferDaemonStream(source, sourcePath, destination, destinationPath, sha256Arg, executor); err != nil {
		return "", err
	}
	return core.TransferRouteDaemonStream, nil
}

// Full route-ordered transfer supporting `SameHost` -> `DirectPush` ->
// `DirectPull` -> `DaemonStream`, with automatic cleanup of temporary keys,
// `known_hosts`, `authorized_keys` entries, and EC2 security-group grants on
// every exit path.
func TransferArchiveWithDirect(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, sha256Arg string, executor core.CommandExecutor, direct *DirectPeerConfig, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]) (core.TransferRoute, error) {
	var stream *WorkerStreamConfig
	if direct != nil {
		stream = direct.workerStreamConfig()
	}
	receipt, err := TransferMoveStreamWithDirect(source, sourcePath, destination, destinationPath, sha256Arg, executor, stream, direct, ec2Grants)
	if err != nil {
		return "", err
	}
	return receipt.Route, nil
}

// Full route-ordered Move transfer carrying both archive and `.mj/keep/`
// (honoring `--skip`) across `SameHost` -> `DirectPush` -> `DirectPull` ->
// `DaemonStream`, returning both the chosen route and verified keep size.
func TransferMoveStreamWithDirect(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, sha256Arg string, executor core.CommandExecutor, stream *WorkerStreamConfig, direct *DirectPeerConfig, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]) (TransferReceipt, error) {
	var fallbackStream *WorkerStreamConfig
	if direct != nil {
		fallbackStream = direct.workerStreamConfig()
	}
	effectiveStream := stream
	if effectiveStream == nil {
		effectiveStream = fallbackStream
	}

	if TargetsShareHost(source, destination) {
		var keepBytes uint64
		if effectiveStream != nil {
			bytesKept, err := transferSameHostStreamConfig(source, sourcePath, destination, destinationPath, sha256Arg, executor, effectiveStream)
			if err != nil {
				return TransferReceipt{}, err
			}
			keepBytes = bytesKept
		} else if err := transferSameHost(source, sourcePath, destination, destinationPath, sha256Arg, executor); err != nil {
			return TransferReceipt{}, err
		}
		return TransferReceipt{Route: core.TransferRouteSameHost, KeepBytes: keepBytes}, nil
	}

	if direct != nil {
		keepBytes, transferred, err := tryDirectPush(source, sourcePath, destination, destinationPath, sha256Arg, executor, direct, ec2Grants)
		switch {
		case err != nil:
			slog.Warn("direct push failed; attempting direct pull",
				"operation_id", direct.OperationID,
				"error", err)
		case transferred:
			return TransferReceipt{Route: core.TransferRouteDirectPush, KeepBytes: keepBytes}, nil
		}

		keepBytes, transferred, err = tryDirectPull(source, sourcePath, destination, destinationPath, sha256Arg, executor, direct, ec2Grants)
		switch {
		case err != nil:
			slog.Warn("direct pull failed; falling back to daemon stream",
				"operation_id", direct.OperationID,
				"error", err)
		case transferred:
			return TransferReceipt{Route: core.TransferRouteDirectPull, KeepBytes: keepBytes}, nil
		}
	}

	var keepBytes uint64
	if effectiveStream != nil {
		pipe := NewProcessStreamPipe(executor)
		bytesKept, err := transferDaemonStreamWithConfig(source, sourcePath, destination, destinationPath, sha256Arg, effectiveStream, &pipe)
		if err != nil {
			return TransferReceipt{}, err
		}
		keepBytes = bytesKept
	} else if err := transferDaemonStream(source, sourcePath, destination, destinationPath, sha256Arg, executor); err != nil {
		return TransferReceipt{}, err
	}
	return TransferReceipt{Route: core.TransferRouteDaemonStream, KeepBytes: keepBytes}, nil
}

// transferScriptFailure is the error of a transfer script that exited
// non-zero: its status and trimmed stderr.
func transferScriptFailure(what string, output *core.CommandOutput) error {
	return fmt.Errorf("%s failed (exit %d): %s", what, output.Status, strings.TrimSpace(core.LossyUTF8(output.Stderr)))
}

// sameHostPipeline is the Bash script of `read | write`. A reader that ends with
// 125, as a container engine that failed does, ends the script with it: the
// writer then fails too, and its status would say that the container failed
// (core.CommandSpec.InContainer).
func sameHostPipeline(read, write string) string {
	return "set -uo pipefail\n" + read + " | " + write + `
status=("$?" "${PIPESTATUS[@]}")
[ "${status[1]}" -ne 125 ] || exit 125
exit "${status[0]}"
`
}

// Run one host-local pipeline piping source archive bytes directly into
// destination archive verification and atomic installation. Zero bytes leave
// the host.
func transferSameHost(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor) error {
	if containerOnWindowsController(source) || containerOnWindowsController(destination) {
		// This process pipes the two ends; no byte leaves the computer.
		return transferDaemonStream(source, sourcePath, destination, destinationPath, expectedSHA256, executor)
	}
	readCmd := hostSideReadCommand(source, sourcePath)
	writeCmd := hostSideWriteVerifyCommand(destination, destinationPath, expectedSHA256)
	script := sameHostPipeline(readCmd, writeCmd)
	hostLocator := hostShellLocator(source)
	spec := core.LocatorCommand(core.SshTrafficClassBulk, &hostLocator,
		[]string{"bash", "-c", script, "mj-same-host-transfer"}).
		WithPurpose("same-host archive pipe transfer").
		WithWriterAt(destination)
	output, err := executor.ExecuteWithoutDeadline(&spec)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return transferScriptFailure("same-host archive transfer", &output)
	}
	return nil
}

// Same-host framed `export-move-stream | receive-move-stream` pipeline so
// `.mj/keep/` (with `--skip`) travels identically on the `SameHost` route.
func transferSameHostStreamConfig(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor, cfg *WorkerStreamConfig) (uint64, error) {
	if containerOnWindowsController(source) || containerOnWindowsController(destination) {
		pipe := NewProcessStreamPipe(executor)
		return transferDaemonStreamWithConfig(source, sourcePath, destination, destinationPath, expectedSHA256, cfg, &pipe)
	}
	exportCmd, err := FormatShellExportCommand(source, cfg.SourceWorkerBin, sourcePath, cfg.Keep.KeepDir, cfg.Keep.Skip)
	if err != nil {
		return 0, err
	}
	receiveCmd, err := FormatShellReceiveCommand(destination, cfg.DestinationWorkerBin, destinationPath, expectedSHA256, cfg.Keep.KeepDest)
	if err != nil {
		return 0, err
	}
	script := sameHostPipeline(exportCmd, receiveCmd)
	hostLocator := hostShellLocator(source)
	spec := core.LocatorCommand(core.SshTrafficClassBulk, &hostLocator,
		[]string{"bash", "-c", script, "mj-same-host-stream-transfer"}).
		WithPurpose("same-host framed archive + keep pipe transfer").
		WithWriterAt(destination)
	output, err := executor.ExecuteWithoutDeadline(&spec)
	if err != nil {
		return 0, err
	}
	if output.Status != 0 {
		return 0, transferScriptFailure("same-host framed transfer", &output)
	}
	return parseKeepTarBytes(output.Stdout), nil
}

// Bounded-memory concurrent pipe between a source export command and a
// destination import command.
//
// When `expected_sha256` is `Some`, the piped bytes are raw archive bytes and
// hashed on the fly; when `None`, the piped bytes are a framed
// `export-move-stream` -> `receive-move-stream` stream whose receiver verifies
// the archive SHA-256 and extracts `.mj/keep/`.
type StreamPipe interface {
	Pipe(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) error
	// (Rust provides a default body: see defaultPipeCaptureStdout.)
	PipeCaptureStdout(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) ([]byte, error)
}

// defaultPipeCaptureStdout is the default body of
// `StreamPipe::pipe_capture_stdout`: pipe, and capture nothing. A pipe that
// only implements `pipe` returns it from PipeCaptureStdout.
func defaultPipeCaptureStdout(pipe StreamPipe, source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) ([]byte, error) {
	if err := pipe.Pipe(source, destination, expectedSHA256); err != nil {
		return nil, err
	}
	return []byte{}, nil
}

// Real bounded-memory (64 KiB buffer) concurrent subprocess pipe.
//
// Spawns both source and destination processes, drains stderr/stdout
// concurrently to avoid >64 KiB pipe deadlocks, hashes bytes on the fly, and
// never buffers the full archive in memory or writes to daemon disk.
//
// Its SSH session leases run on the supervising `executor`'s shutdown-only
// view, so a daemon handoff interrupts a stalled lease while a person's
// cancellation, which the pipe itself does not observe, does not.
type ProcessStreamPipe struct {
	executor core.CommandExecutor
}

// Rust: `ProcessStreamPipe::new`.
func NewProcessStreamPipe(executor core.CommandExecutor) ProcessStreamPipe {
	return ProcessStreamPipe{executor: executor}
}

// buildStdCommand is the `std::process::Command` of a command spec: its
// program and arguments, the environment it asks for, and its working
// directory. As in Rust, `env_remove` comes before `env`, so a variable the
// spec both removes and sets is set, and a `PATH` the spec sets is also where
// the program is looked up.
func buildStdCommand(spec *core.CommandSpec, cancelled func() bool) *exec.Cmd {
	spec = spec.OnThisHost()
	program := spec.Program
	if path, ok := core.LookupEnvironment(spec.Env, "PATH"); ok && !strings.ContainsAny(program, `/\`) {
		if resolved, found := core.LookPathIn(program, path); found {
			program = resolved
		}
	}
	cmd := exec.Command(program, spec.Args...)
	if spec.ClearEnv || len(spec.EnvRemove) > 0 || len(spec.Env) > 0 {
		child := *spec
		child.EnvRemove = slices.DeleteFunc(slices.Clone(spec.EnvRemove), func(name string) bool {
			_, set := core.LookupEnvironment(spec.Env, name)
			return set
		})
		cmd.Env = child.ChildEnvironment()
	}
	if spec.Cwd != nil {
		cmd.Dir = *spec.Cwd
	}
	core.ApplyLocalPodmanConnection(cmd, spec, cancelled)
	return cmd
}

// Rust: `StreamPipe::pipe`.
func (p *ProcessStreamPipe) Pipe(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) error {
	_, err := p.PipeCaptureStdout(source, destination, expectedSHA256)
	return err
}

// transferPipes holds the parent's ends of the pipes of one stream pipe, and
// closes whatever is still open when the pipe ends.
type transferPipes struct {
	files []*os.File
}

// pipe makes one OS pipe and returns its read and write ends.
func (t *transferPipes) pipe() (read *os.File, write *os.File, err error) {
	read, write, err = os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	t.files = append(t.files, read, write)
	return read, write, nil
}

func (t *transferPipes) closeAll() {
	for _, file := range t.files {
		// A pipe end closed on purpose earlier reports it was already closed.
		_ = file.Close()
	}
}

// waitDaemonStreamChild waits for a child, separating a process that ran and
// exited (any status) from a failure to wait.
func waitDaemonStreamChild(cmd *exec.Cmd, what string) (*os.ProcessState, error) {
	err := cmd.Wait()
	var exited *exec.ExitError
	if err != nil && !errors.As(err, &exited) {
		return nil, fmt.Errorf("wait %s: %w", what, err)
	}
	return cmd.ProcessState, nil
}

// Rust: `StreamPipe::pipe_capture_stdout`.
func (p *ProcessStreamPipe) PipeCaptureStdout(source *core.CommandSpec, destination *core.CommandSpec, expectedSHA256 *string) ([]byte, error) {
	// Lease any managed SSH sessions without stdout markers (stdout carries
	// raw archive or framed Move stream bytes) and keep both lease guards
	// alive until after both child processes have been reaped.
	leases := core.NewShutdownOnly(p.executor)
	var srcWalk core.SshWalk
	srcSession, err := source.OpenSSHSessionWithoutMarker(leases, &srcWalk)
	if err != nil {
		return nil, err
	}
	defer runtime.KeepAlive(srcSession)
	var dstWalk core.SshWalk
	dstSession, err := destination.OpenSSHSessionWithoutMarker(leases, &dstWalk)
	if err != nil {
		return nil, err
	}
	defer runtime.KeepAlive(dstSession)

	var pipes transferPipes
	defer pipes.closeAll()
	srcStdoutRead, srcStdoutWrite, err := pipes.pipe()
	if err != nil {
		return nil, fmt.Errorf("source stdout pipe missing: %w", err)
	}
	srcStderrRead, srcStderrWrite, err := pipes.pipe()
	if err != nil {
		return nil, fmt.Errorf("source stderr pipe missing: %w", err)
	}
	dstStdinRead, dstStdinWrite, err := pipes.pipe()
	if err != nil {
		return nil, fmt.Errorf("destination stdin pipe missing: %w", err)
	}
	dstStdoutRead, dstStdoutWrite, err := pipes.pipe()
	if err != nil {
		return nil, fmt.Errorf("destination stdout pipe missing: %w", err)
	}
	dstStderrRead, dstStderrWrite, err := pipes.pipe()
	if err != nil {
		return nil, fmt.Errorf("destination stderr pipe missing: %w", err)
	}

	started := time.Now()
	srcCmd := buildStdCommand(srcSession.Command(), p.executor.CancellationRequested)
	srcCmd.Stdin = nil
	srcCmd.Stdout = srcStdoutWrite
	srcCmd.Stderr = srcStderrWrite
	// A helper process enters each command's working directory, so one on a
	// file system that does not answer cannot stop this process (#2617).
	if err := core.SpawnChildInDirectory(context.Background(), srcCmd); err != nil {
		return nil, fmt.Errorf("spawn daemon-stream source %s: %w", srcSession.Command().Program, err)
	}
	// The parent keeps only its own ends, so end of file reaches each reader
	// when the child and its descendants close theirs.
	_ = srcStdoutWrite.Close()
	_ = srcStderrWrite.Close()

	dstCmd := buildStdCommand(dstSession.Command(), p.executor.CancellationRequested)
	dstCmd.Stdin = dstStdinRead
	dstCmd.Stdout = dstStdoutWrite
	dstCmd.Stderr = dstStderrWrite
	if err := core.SpawnChildInDirectory(context.Background(), dstCmd); err != nil {
		_ = srcCmd.Process.Kill()
		_ = srcCmd.Wait()
		return nil, fmt.Errorf("spawn daemon-stream destination %s: %w", dstSession.Command().Program, err)
	}
	_ = dstStdinRead.Close()
	_ = dstStdoutWrite.Close()
	_ = dstStderrWrite.Close()

	type drained struct {
		data []byte
		err  error
	}
	drain := func(reader io.Reader, what string) <-chan drained {
		done := make(chan drained, 1)
		go func() {
			data, err := drainToVec(reader)
			if err != nil {
				// Rust keeps the pipe's text only when the read completed.
				slog.Warn("daemon-stream pipe drain failed", "stream", what, "error", err)
				data = nil
			}
			done <- drained{data, err}
		}()
		return done
	}
	srcErrDone := drain(srcStderrRead, "source stderr")
	dstOutDone := drain(dstStdoutRead, "destination stdout")
	dstErrDone := drain(dstStderrRead, "destination stderr")

	hasher := sha256.New()
	buf := make([]byte, pipeCaptureStdoutBufSize)
	var copyErr error
	destinationClosed := false
	for {
		n, readErr := srcStdoutRead.Read(buf)
		if n > 0 {
			hasher.Write(buf[:n])
			if _, writeErr := dstStdinWrite.Write(buf[:n]); writeErr != nil {
				copyErr, destinationClosed = writeErr, true
				break
			}
		}
		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				copyErr = readErr
			}
			break
		}
	}
	// Close both pipe ends before waiting so neither child can block on a
	// full pipe; if copying failed (e.g. destination exited early), kill
	// the source child so a writer with >64 KiB buffered cannot hang wait().
	_ = dstStdinWrite.Close()
	_ = srcStdoutRead.Close()
	if copyErr != nil {
		_ = srcCmd.Process.Kill()
	}

	srcStatus, err := waitDaemonStreamChild(srcCmd, "daemon-stream source")
	if err != nil {
		return nil, err
	}
	dstStatus, err := waitDaemonStreamChild(dstCmd, "daemon-stream destination")
	if err != nil {
		return nil, err
	}
	srcStderrBytes := (<-srcErrDone).data
	dstStdoutBytes := (<-dstOutDone).data
	dstStderrBytes := (<-dstErrDone).data

	core.FinishedCommand(source, started, srcStatus.ExitCode(), nil, srcStderrBytes)
	core.FinishedCommand(destination, started, dstStatus.ExitCode(), dstStdoutBytes, dstStderrBytes)

	destinationFailure := func() error {
		return fmt.Errorf("daemon-stream destination write failed (%s): %s",
			client.ExitStatusDisplay(dstStatus), strings.TrimSpace(core.LossyUTF8(dstStderrBytes)))
	}
	// The source was killed because the destination stopped reading, so the
	// destination's failure is the cause.
	if destinationClosed && !dstStatus.Success() {
		return nil, destinationFailure()
	}
	if !srcStatus.Success() {
		return nil, fmt.Errorf("daemon-stream source read failed (%s): %s",
			client.ExitStatusDisplay(srcStatus), strings.TrimSpace(core.LossyUTF8(srcStderrBytes)))
	}
	if copyErr != nil {
		return nil, fmt.Errorf("daemon-stream pipe copy failed: %w", copyErr)
	}
	if expectedSHA256 != nil {
		actualSHA := core.LowerHex(hasher.Sum(nil))
		if !equalFoldASCII(actualSHA, *expectedSHA256) {
			return nil, fmt.Errorf("daemon-stream archive SHA-256 mismatch: expected %s, got %s", *expectedSHA256, actualSHA)
		}
	}
	if !dstStatus.Success() {
		return nil, destinationFailure()
	}
	return dstStdoutBytes, nil
}

// equalFoldASCII is `str::eq_ignore_ascii_case`.
func equalFoldASCII(left string, right string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := 0; index < len(left); index++ {
		a, b := left[index], right[index]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if 'A' <= b && b <= 'Z' {
			b += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}

// Nested in `pipe_capture_stdout` in Rust.
const pipeCaptureStdoutBufSize int = 64 * 1024

func drainToVec(reader io.Reader) ([]byte, error) {
	out, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Stream source archive bytes through daemon memory in bounded 64 KiB chunks
// directly into destination stdin without writing any temporary archive file
// to daemon disk.
func transferDaemonStream(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor) error {
	pipe := NewProcessStreamPipe(executor)
	return TransferDaemonStreamWithPipe(source, sourcePath, destination, destinationPath, expectedSHA256, &pipe)
}

// archiveWriteScript is the shell that receives an archive on stdin, checks
// its SHA-256 and moves it into place atomically. `separator` joins its
// statements: a newline for a script, `; ` for a one-line command. The digest
// tool reads the file on stdin, so its output names no file: given a name
// with a backslash or newline (any Windows path), `sha256sum` escapes the
// name and prefixes the digest with a backslash.
func archiveWriteScript(separator string, destinationPath string, expectedSHA256 string) string {
	parent, ok := core.HostPathParent(destinationPath)
	if !ok {
		parent = "."
	}
	quotedParent := shellQuote(parent)
	dest := shellQuote(destinationPath)
	sha := shellQuote(expectedSHA256)
	statements := []string{
		"export LC_ALL=C",
		"set -euo pipefail",
		"mkdir -p -- " + quotedParent,
		"tmp=$(mktemp " + dest + ".tmp.XXXXXX)",
		`trap 'rm -f -- "$tmp"' EXIT`,
		`cat > "$tmp"`,
		`actual=$(if command -v sha256sum >/dev/null 2>&1; then sha256sum <"$tmp"; else shasum -a 256 <"$tmp"; fi | awk '{print $1}')`,
		`if [ "$actual" != ` + sha + ` ]; then echo "sha256 mismatch: expected ` + sha + `, got $actual" >&2; exit 1; fi`,
		`mv -f -- "$tmp" ` + dest,
		"trap - EXIT",
	}
	return strings.Join(statements, separator)
}

// [`transfer_daemon_stream`] parameterized by a [`StreamPipe`] for testing.
func TransferDaemonStreamWithPipe(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, pipe StreamPipe) error {
	exportSpec := core.LocatorCommand(core.SshTrafficClassBulk, source,
		[]string{"cat", "--", sourcePath}).
		WithPurpose("daemon-stream read source archive")

	writeScript := archiveWriteScript("\n", destinationPath, expectedSHA256) + "\n"
	importSpec := core.LocatorCommand(core.SshTrafficClassBulk, destination,
		[]string{"bash", "-c", writeScript, "mj-daemon-stream-import"}).
		WithPurpose("daemon-stream write destination archive").
		WithWritesPathAt(destination, destinationPath)

	return pipe.Pipe(&exportSpec, &importSpec, &expectedSHA256)
}

// Framed `DaemonStream` transfer piping `export-move-stream` (with `--keep-dir`
// and `--skip`) into `receive-move-stream` (with `--keep-dir` from `keep_dest`)
// through bounded daemon memory.
func TransferDaemonStreamWithWorker(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, peer *DirectPeerConfig, pipe StreamPipe) error {
	_, err := transferDaemonStreamWithConfig(source, sourcePath, destination, destinationPath, expectedSHA256, peer.workerStreamConfig(), pipe)
	return err
}

func transferDaemonStreamWithConfig(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, cfg *WorkerStreamConfig, pipe StreamPipe) (uint64, error) {
	exportSpec, err := moveStreamCommand(source, "mj-daemon-stream-export", func(at *core.TargetsTargetLocator) (string, error) {
		return FormatShellExportCommand(at, cfg.SourceWorkerBin, sourcePath, cfg.Keep.KeepDir, cfg.Keep.Skip)
	})
	if err != nil {
		return 0, err
	}
	importSpec, err := moveStreamCommand(destination, "mj-daemon-stream-receive", func(at *core.TargetsTargetLocator) (string, error) {
		return FormatShellReceiveCommand(at, cfg.DestinationWorkerBin, destinationPath, expectedSHA256, cfg.Keep.KeepDest)
	})
	if err != nil {
		return 0, err
	}
	exportSpec = exportSpec.WithPurpose("daemon-stream framed export")
	importSpec = importSpec.WithPurpose("daemon-stream framed receive")
	stdout, err := pipe.PipeCaptureStdout(&exportSpec, &importSpec, nil)
	if err != nil {
		return 0, err
	}
	return parseKeepTarBytes(stdout), nil
}

type ephemeralKeypair struct {
	privateKey []byte
	publicKey  string
}

func generateEphemeralEd25519Keypair() (ephemeralKeypair, error) {
	dir, err := core.CreateSecretStaging()
	if err != nil {
		return ephemeralKeypair{}, fmt.Errorf("create temp dir for ephemeral ed25519 key: %w", err)
	}
	defer core.RemoveAllLeftover(dir, core.LeftoverSecret)
	keyPath := filepath.Join(dir, "id_ed25519")
	cmd := exec.Command("ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-f", keyPath)
	output, err := core.RunWithInput(cmd, nil)
	if err != nil {
		return ephemeralKeypair{}, fmt.Errorf("run ssh-keygen for transfer keypair: %w", err)
	}
	if !output.Status.Success() {
		return ephemeralKeypair{}, fmt.Errorf("ssh-keygen failed: %s", strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
	privateKey, err := os.ReadFile(keyPath)
	if err != nil {
		return ephemeralKeypair{}, fmt.Errorf("read generated private key: %w", err)
	}
	publicKey, err := os.ReadFile(filepath.Join(dir, "id_ed25519.pub"))
	if err != nil {
		return ephemeralKeypair{}, fmt.Errorf("read generated public key: %w", err)
	}
	return ephemeralKeypair{privateKey: privateKey, publicKey: strings.TrimSpace(string(publicKey))}, nil
}

// RAII guard that cleans up the temporary private key, `known_hosts`,
// `authorized_keys` entry, and EC2 security-group grant on every exit path.
type directTransferCleanup[E core.CommandExecutor, S Ec2GrantStore, C Ec2SecurityGroupClient] struct {
	executor               E
	initiatorHost          core.TargetsTargetLocator
	receiverHost           core.TargetsTargetLocator
	receiverWorkerBin      string
	receiverAuthorizedKeys string
	operationID            string
	stageFiles             []string
	authorizedKeyInstalled bool
	ec2Grants              *Ec2GrantManager[S, C]
	ec2Key                 *Ec2GrantKey
	tracker                DirectCleanupTracker
}

// Rust: `Drop::drop`. Callers defer it, so it runs on every exit path.
func (d *directTransferCleanup[E, S, C]) Drop() {
	if d.ec2Grants != nil && d.ec2Key != nil {
		releaseDone := make(chan error, 1)
		go func() { releaseDone <- d.ec2Grants.Release(d.ec2Key, d.operationID) }()
		defer func() {
			if err := <-releaseDone; err != nil {
				slog.Warn("failed to release EC2 grant during direct transfer cleanup",
					"operation_id", d.operationID,
					"error", err)
			}
		}()
	}
	if d.authorizedKeyInstalled {
		removeSpec := core.LocatorCommand(core.SshTrafficClassControl, &d.receiverHost, []string{
			d.receiverWorkerBin,
			"worker",
			"authorized-keys",
			"remove",
			"--path",
			d.receiverAuthorizedKeys,
			"--operation-id",
			d.operationID,
		}).WithPurpose("remove temporary Move authorized_keys entry")
		d.runCleanup(&removeSpec,
			"remove temporary authorized_keys entry exited non-zero",
			"failed to remove temporary authorized_keys entry")
	}
	if len(d.stageFiles) != 0 {
		argv := append([]string{"rm", "-f", "--"}, d.stageFiles...)
		rmSpec := core.LocatorCommand(core.SshTrafficClassControl, &d.initiatorHost, argv).
			WithPurpose("remove temporary Move SSH key and known_hosts")
		d.runCleanup(&rmSpec,
			"remove temporary SSH stage files exited non-zero",
			"failed to remove temporary SSH stage files")
	}
}

// runCleanup runs one removal and marks the transfer's cleanup dirty when it
// fails or exits non-zero.
func (d *directTransferCleanup[E, S, C]) runCleanup(spec *core.CommandSpec, nonZeroMessage string, errorMessage string) {
	output, err := d.executor.ExecuteCleanup(spec)
	switch {
	case err != nil:
		d.tracker.markDirty()
		slog.Warn("move transport cleanup failed", "detail", errorMessage,
			"operation_id", d.operationID,
			"error", err)
	case output.Status != 0:
		d.tracker.markDirty()
		slog.Warn("move transport cleanup exited non-zero", "detail", nonZeroMessage,
			"operation_id", d.operationID,
			"status", output.Status,
			"stderr", strings.TrimSpace(core.LossyUTF8(output.Stderr)))
	}
}

// directCleanupGuard is the guard type the direct transfers use.
type directCleanupGuard = directTransferCleanup[core.CommandExecutor, Ec2GrantStore, Ec2SecurityGroupClient]

// acquireDirectGrant takes the optional EC2 security-group grant of a direct
// transfer. It reports false when the grant fell back to the daemon stream.
func acquireDirectGrant(cleanup *directCleanupGuard, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient], target *Ec2GrantTarget, operationID string) (bool, error) {
	if ec2Grants == nil || target == nil {
		return true, nil
	}
	outcome, err := ec2Grants.Acquire(target, operationID)
	if err != nil {
		return false, err
	}
	if outcome == AcquireOutcomeFallbackToDaemonStream {
		return false, nil
	}
	key := target.Key
	cleanup.ec2Key = &key
	return true, nil
}

func tryDirectPush(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor, peer *DirectPeerConfig, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]) (uint64, bool, error) {
	keypair, err := generateEphemeralEd25519Keypair()
	if err != nil {
		return 0, false, err
	}
	sourceHost := hostShellLocator(source)
	destHost := hostShellLocator(destination)
	privPath := core.Join(peer.SourceStageDir, fmt.Sprintf("mj-move-%s.key", peer.OperationID))
	khPath := core.Join(peer.SourceStageDir, fmt.Sprintf("mj-move-%s.known_hosts", peer.OperationID))
	alias := fmt.Sprintf("mj-move-peer-%s", peer.OperationID)

	// Every copy of the tracker must share one cell, so it exists before the
	// guard takes its copy.
	peer.Cleanup.ensure()
	cleanup := &directCleanupGuard{
		executor:               executor,
		initiatorHost:          sourceHost,
		receiverHost:           destHost,
		receiverWorkerBin:      peer.DestinationHostWorkerBin,
		receiverAuthorizedKeys: peer.DestinationAuthorizedKeys,
		operationID:            peer.OperationID,
		stageFiles:             []string{privPath, khPath},
		authorizedKeyInstalled: false,
		ec2Grants:              ec2Grants,
		ec2Key:                 nil,
		tracker:                peer.Cleanup,
	}
	defer cleanup.Drop()

	// 1. Stage 0600 private key and verified peer known_hosts on source host.
	if err := stageMode0600File(executor, &sourceHost, privPath, keypair.privateKey); err != nil {
		return 0, false, err
	}
	khLine := fmt.Sprintf("%s %s\n", alias, strings.TrimSpace(peer.DestinationHostKey))
	if err := stageMode0600File(executor, &sourceHost, khPath, []byte(khLine)); err != nil {
		return 0, false, err
	}

	// 2. Install restricted authorized_keys entry on destination host.
	restrictedCmd, err := FormatForcedReceiveCommand(destination, peer.DestinationWorkerBin, destinationPath, expectedSHA256, peer.Keep.KeepDest)
	if err != nil {
		return 0, false, err
	}
	installSpec := core.LocatorCommand(core.SshTrafficClassControl, &destHost, []string{
		peer.DestinationHostWorkerBin,
		"worker",
		"authorized-keys",
		"install",
		"--path",
		peer.DestinationAuthorizedKeys,
		"--operation-id",
		peer.OperationID,
		"--from",
		peer.SourceAddress,
		"--command",
		restrictedCmd,
		"--public-key",
		keypair.publicKey,
	}).WithPurpose("install temporary Move authorized_keys on destination")
	// Arm cleanup BEFORE executing remote `authorized-keys install` so a lost
	// ACK after remote installation still cleans up the idempotent key entry.
	cleanup.authorizedKeyInstalled = true
	installOut, err := executor.Execute(&installSpec)
	if err != nil {
		return 0, false, err
	}
	if installOut.Status != 0 {
		return 0, false, fmt.Errorf("install destination authorized_keys failed: %s", strings.TrimSpace(core.LossyUTF8(installOut.Stderr)))
	}

	// 3. Acquire optional EC2 SG ingress grant on destination.
	granted, err := acquireDirectGrant(cleanup, ec2Grants, peer.DestinationEC2Grant, peer.OperationID)
	if err != nil {
		return 0, false, err
	}
	if !granted {
		return 0, false, nil
	}

	// 4. Stream from source host (wrapping in container exec when container-backed)
	// to destination over SSH.
	exportCmd, err := FormatForcedExportCommand(source, peer.SourceWorkerBin, sourcePath, peer.Keep.KeepDir, peer.Keep.Skip)
	if err != nil {
		return 0, false, err
	}
	sshCmd := FormatDirectSSHCommand(privPath, khPath, alias, peer.DestinationSSHDestination)
	script := "set -euo pipefail\n" + exportCmd + " | " + core.TagPeerStderr(sshCmd) + "\n"
	peerSSH := locatorSSH(destination)
	pushSpec := core.LocatorCommand(core.SshTrafficClassBulk, &sourceHost,
		[]string{"bash", "-c", script, "mj-direct-push"}).
		WithPurpose("direct push Move stream").
		WithStderrPeer(&peerSSH).
		WithPeerWriterAt(destination)
	pushOut, err := executor.ExecuteWithoutDeadline(&pushSpec)
	if err != nil {
		return 0, false, err
	}
	if pushOut.Status != 0 {
		return 0, false, transferScriptFailure("direct push", &pushOut)
	}
	return parseKeepTarBytes(pushOut.Stdout), true, nil
}

func tryDirectPull(source *core.TargetsTargetLocator, sourcePath string, destination *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string, executor core.CommandExecutor, peer *DirectPeerConfig, ec2Grants *Ec2GrantManager[Ec2GrantStore, Ec2SecurityGroupClient]) (uint64, bool, error) {
	keypair, err := generateEphemeralEd25519Keypair()
	if err != nil {
		return 0, false, err
	}
	sourceHost := hostShellLocator(source)
	destHost := hostShellLocator(destination)
	privPath := core.Join(peer.DestinationStageDir, fmt.Sprintf("mj-move-%s.pull.key", peer.OperationID))
	khPath := core.Join(peer.DestinationStageDir, fmt.Sprintf("mj-move-%s.pull.known_hosts", peer.OperationID))
	alias := fmt.Sprintf("mj-move-pull-peer-%s", peer.OperationID)

	// Every copy of the tracker must share one cell, so it exists before the
	// guard takes its copy.
	peer.Cleanup.ensure()
	cleanup := &directCleanupGuard{
		executor:               executor,
		initiatorHost:          destHost,
		receiverHost:           sourceHost,
		receiverWorkerBin:      peer.SourceHostWorkerBin,
		receiverAuthorizedKeys: peer.SourceAuthorizedKeys,
		operationID:            peer.OperationID,
		stageFiles:             []string{privPath, khPath},
		authorizedKeyInstalled: false,
		ec2Grants:              ec2Grants,
		ec2Key:                 nil,
		tracker:                peer.Cleanup,
	}
	defer cleanup.Drop()

	if err := stageMode0600File(executor, &destHost, privPath, keypair.privateKey); err != nil {
		return 0, false, err
	}
	khLine := fmt.Sprintf("%s %s\n", alias, strings.TrimSpace(peer.SourceHostKey))
	if err := stageMode0600File(executor, &destHost, khPath, []byte(khLine)); err != nil {
		return 0, false, err
	}

	restrictedCmd, err := FormatForcedExportCommand(source, peer.SourceWorkerBin, sourcePath, peer.Keep.KeepDir, peer.Keep.Skip)
	if err != nil {
		return 0, false, err
	}
	installSpec := core.LocatorCommand(core.SshTrafficClassControl, &sourceHost, []string{
		peer.SourceHostWorkerBin,
		"worker",
		"authorized-keys",
		"install",
		"--path",
		peer.SourceAuthorizedKeys,
		"--operation-id",
		peer.OperationID,
		"--from",
		peer.DestinationAddress,
		"--command",
		restrictedCmd,
		"--public-key",
		keypair.publicKey,
	}).WithPurpose("install temporary Move authorized_keys on source for pull")
	// Arm cleanup BEFORE executing remote `authorized-keys install` so a lost
	// ACK after remote installation still cleans up the idempotent key entry.
	cleanup.authorizedKeyInstalled = true
	installOut, err := executor.Execute(&installSpec)
	if err != nil {
		return 0, false, err
	}
	if installOut.Status != 0 {
		return 0, false, fmt.Errorf("install source authorized_keys failed: %s", strings.TrimSpace(core.LossyUTF8(installOut.Stderr)))
	}

	granted, err := acquireDirectGrant(cleanup, ec2Grants, peer.SourceEC2Grant, peer.OperationID)
	if err != nil {
		return 0, false, err
	}
	if !granted {
		return 0, false, nil
	}

	sshCmd := FormatDirectSSHCommand(privPath, khPath, alias, peer.SourceSSHDestination)
	receiveCmd, err := FormatForcedReceiveCommand(destination, peer.DestinationWorkerBin, destinationPath, expectedSHA256, peer.Keep.KeepDest)
	if err != nil {
		return 0, false, err
	}
	script := "set -euo pipefail\n" + core.TagPeerStderr(sshCmd) + " | " + receiveCmd + "\n"
	peerSSH := locatorSSH(source)
	pullSpec := core.LocatorCommand(core.SshTrafficClassBulk, &destHost,
		[]string{"bash", "-c", script, "mj-direct-pull"}).
		WithPurpose("direct pull Move stream").
		WithWriterAt(destination).
		WithStderrPeer(&peerSSH)
	pullOut, err := executor.ExecuteWithoutDeadline(&pullSpec)
	if err != nil {
		return 0, false, err
	}
	if pullOut.Status != 0 {
		return 0, false, transferScriptFailure("direct pull", &pullOut)
	}
	return parseKeepTarBytes(pullOut.Stdout), true, nil
}

func stageMode0600File(executor core.CommandExecutor, host *core.TargetsTargetLocator, path string, bytesArg []byte) error {
	parent, ok := core.HostPathParent(path)
	if !ok {
		parent = "."
	}
	script := "export LC_ALL=C\nset -euo pipefail\nmkdir -p -- " + shellQuote(parent) +
		"\numask 077\ncat > " + shellQuote(path) +
		"\nchmod -- 0600 " + shellQuote(path) + "\n"
	spec := core.LocatorCommand(core.SshTrafficClassControl, host,
		[]string{"bash", "-c", script, "mj-stage-0600"}).
		WithPurpose("stage mode 0600 SSH transfer file").
		WithWritesPathAt(host, path)
	out, err := executor.ExecuteWithStdin(&spec, bytes.NewReader(bytesArg))
	if err != nil {
		return err
	}
	if out.Status != 0 {
		return fmt.Errorf("stage 0600 file %s failed: %s", path, strings.TrimSpace(core.LossyUTF8(out.Stderr)))
	}
	return nil
}

// Best-effort revocation of ephemeral Move SSH credentials recorded in
// `MoveOperation::granted_keys` after an interrupted or recovered Move.
//
// For each key whose recorded `host` matches one of `candidate_targets` (an
// SSH/EC2 host), runs both `worker authorized-keys remove --operation-id` and
// `rm -f -- <private_key_path> <known_hosts_path>` on that host via the
// daemon's control connection. A known remote grant without a locator stays
// pending. Local-only keys fall back to local file removal.
//
// Returns the subset of keys whose remote cleanup failed so callers can retain
// them for retry if a host was unreachable. A caller that retries passes
// failures, so that each distinct one is a warning only once.
func cleanupInterruptedMoveCredentials(operationID string, grantedKeys []core.GrantedMoveKey, candidateTargets []*core.TargetsTargetLocator, executor core.CommandExecutor, failures *core.FailureLog) []core.GrantedMoveKey {
	report := func(key *core.GrantedMoveKey, message string, failure error, attributes ...any) {
		level := failures.Level(fmt.Errorf("%s\n%s\n%s: %w", message, key.Host, key.Comment, failure))
		attributes = append([]any{"operation_id", operationID, "host", key.Host}, attributes...)
		slog.Log(context.Background(), level, message, attributes...) //nolint:sloglint // the callers pass constants
	}
	remaining := []core.GrantedMoveKey{}
	for _, key := range grantedKeys {
		// Only the grant's own target proves that its host is gone: a candidate
		// below can be another machine with the same name.
		terminated, err := sshTargetEc2Terminated(key.SSHTarget)
		if err != nil {
			report(&key, "could not check whether the host of a Move SSH grant is terminated; treating it as running", err, "error", err)
		}
		if terminated {
			// The grant and its files ended with the instance, and another
			// machine can hold the address now.
			slog.Info("the host of a Move SSH grant is a terminated EC2 instance; nothing to revoke", "operation_id", operationID, "host", key.Host)
			continue
		}
		var host *core.TargetsTargetLocator
		if key.SSHTarget != nil {
			ssh := key.SSHTarget.Clone()
			host = &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: ""}
		} else {
			for _, locator := range candidateTargets {
				if sshHost, ok := targetSSHHost(locator); ok && sshHost == key.Host {
					hostLocator := hostShellLocator(locator)
					host = &hostLocator
					break
				}
			}
		}
		if host == nil {
			if key.AuthorizedKeysPath != nil || key.WorkerBin != nil {
				report(&key, "cannot resolve the host for a pending Move SSH grant", errors.New("cannot resolve the host"))
				remaining = append(remaining, key)
			} else {
				CleanupLocalMoveKeyFiles([]core.GrantedMoveKey{key})
			}
			continue
		}
		keyOperationID := operationID
		if id, found := strings.CutPrefix(key.Comment, "mj-move-"); found && id != "" {
			keyOperationID = id
		}
		ok := true
		if key.WorkerBin != nil && key.AuthorizedKeysPath != nil {
			removeSpec := core.LocatorCommand(core.SshTrafficClassControl, host, []string{
				*key.WorkerBin,
				"worker",
				"authorized-keys",
				"remove",
				"--path",
				*key.AuthorizedKeysPath,
				"--operation-id",
				keyOperationID,
			}).WithPurpose("remove temporary Move authorized_keys entry")
			output, err := executor.ExecuteCleanup(&removeSpec)
			switch {
			case err != nil:
				ok = false
				report(&key, "failed to revoke temporary Move authorized_keys entry during recovery", err, "error", err)
			case output.Status != 0:
				ok = false
				stderr := strings.TrimSpace(core.LossyUTF8(output.Stderr))
				report(&key, "failed to revoke temporary Move authorized_keys entry during recovery", errors.New(stderr), "status", output.Status, "stderr", stderr)
			}
		}
		stageFiles := []string{}
		if key.PrivateKeyPath != nil {
			stageFiles = append(stageFiles, *key.PrivateKeyPath)
		}
		if key.KnownHostsPath != nil {
			stageFiles = append(stageFiles, *key.KnownHostsPath)
		}
		if len(stageFiles) != 0 {
			argv := append([]string{"rm", "-f", "--"}, stageFiles...)
			rmSpec := core.LocatorCommand(core.SshTrafficClassControl, host, argv).
				WithPurpose("remove temporary Move SSH key and known_hosts")
			output, err := executor.ExecuteCleanup(&rmSpec)
			switch {
			case err != nil:
				ok = false
				report(&key, "failed to remove temporary Move SSH files during recovery", err, "error", err)
			case output.Status != 0:
				ok = false
				stderr := strings.TrimSpace(core.LossyUTF8(output.Stderr))
				report(&key, "failed to remove temporary Move SSH files during recovery", errors.New(stderr), "status", output.Status, "stderr", stderr)
			}
		}
		if !ok {
			remaining = append(remaining, key)
		}
	}
	return remaining
}

func targetSSHHost(locator *core.TargetsTargetLocator) (string, bool) {
	switch locator.Kind {
	case core.TargetsTargetLocatorSshBare, core.TargetsTargetLocatorSshHostBare, core.TargetsTargetLocatorAwsEc2,
		core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer, core.TargetsTargetLocatorSshNitro:
		destination := locatorSSH(locator).Destination
		if index := strings.LastIndex(destination, "@"); index >= 0 {
			return destination[index+1:], true
		}
		return destination, true
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorLocalPodman,
		core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorAppleContainer:
		return "", false
	}
	panic(fmt.Sprintf("unknown target locator kind %q", locator.Kind))
}

// Convert any target locator into a host-level locator for running host-local
// commands (outside containers).
func hostShellLocator(locator *core.TargetsTargetLocator) core.TargetsTargetLocator {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare:
		return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: locator.WorkerRoot}
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorAppleContainer:
		return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: ""}
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare:
		ssh := locatorSSH(locator)
		return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: locator.Workspace}
	case core.TargetsTargetLocatorSshHostBare, core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer, core.TargetsTargetLocatorSshNitro:
		ssh := locatorSSH(locator)
		return core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorSshBare, SSH: &ssh, Workspace: ""}
	}
	panic(fmt.Sprintf("unknown target locator kind %q", locator.Kind))
}

// containerOnWindowsController is whether an end of a transfer is a container
// of this Windows computer, which may have no POSIX shell to run a pipeline
// on the host.
func containerOnWindowsController(locator *core.TargetsTargetLocator) bool {
	return runtime.GOOS == "windows" &&
		(locator.Kind == core.TargetsTargetLocatorLocalPodman || locator.Kind == core.TargetsTargetLocatorLocalDocker)
}

// moveStreamCommand is the command for one end of a framed transfer. It runs on
// the end's host, through the engine's exec for a container, except for a
// container of this Windows computer, where it runs inside the container.
func moveStreamCommand(end *core.TargetsTargetLocator, name string, format func(*core.TargetsTargetLocator) (string, error)) (core.CommandSpec, error) {
	formatFor, runAt := *end, hostShellLocator(end)
	if containerOnWindowsController(end) {
		formatFor, runAt = core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}, *end
	}
	script, err := format(&formatFor)
	if err != nil {
		return core.CommandSpec{}, err
	}
	return core.LocatorCommand(core.SshTrafficClassBulk, &runAt, []string{"bash", "-c", script, name}).WithWriterAt(end), nil
}

func hostSideReadCommand(locator *core.TargetsTargetLocator, path string) string {
	quotedPath := shellQuote(path)
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorSshBare,
		core.TargetsTargetLocatorSshHostBare, core.TargetsTargetLocatorAwsEc2:
		return "cat -- " + quotedPath
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorSshPodman:
		return "podman exec " + shellQuote(locator.ContainerID) + " cat -- " + quotedPath
	case core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorSshDocker:
		return "docker exec " + shellQuote(locator.ContainerID) + " cat -- " + quotedPath
	case core.TargetsTargetLocatorAppleContainer, core.TargetsTargetLocatorSshAppleContainer:
		return "container exec " + shellQuote(locator.ContainerID) + " cat -- " + quotedPath
	case core.TargetsTargetLocatorSshNitro:
		return core.EngineShellWords(core.MicrovmEngine) + " exec " + shellQuote(locator.ContainerID) + " cat -- " + quotedPath
	}
	panic(fmt.Sprintf("unknown target locator kind %q", locator.Kind))
}

func hostSideWriteVerifyCommand(locator *core.TargetsTargetLocator, destinationPath string, expectedSHA256 string) string {
	inner := archiveWriteScript("; ", destinationPath, expectedSHA256)
	bash := core.ContainerShellWords("bash")
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorSshBare,
		core.TargetsTargetLocatorSshHostBare, core.TargetsTargetLocatorAwsEc2:
		return "bash -c " + shellQuote(inner)
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorSshPodman:
		return "podman exec -i " + shellQuote(locator.ContainerID) + " " + bash + " -c " + shellQuote(inner)
	case core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorSshDocker:
		return "docker exec -i " + shellQuote(locator.ContainerID) + " " + bash + " -c " + shellQuote(inner)
	case core.TargetsTargetLocatorAppleContainer, core.TargetsTargetLocatorSshAppleContainer:
		return "container exec -i " + shellQuote(locator.ContainerID) + " " + bash + " -c " + shellQuote(inner)
	case core.TargetsTargetLocatorSshNitro:
		return core.EngineShellWords(core.MicrovmEngine) + " exec -i " + shellQuote(locator.ContainerID) + " " + bash + " -c " + shellQuote(inner)
	}
	panic(fmt.Sprintf("unknown target locator kind %q", locator.Kind))
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// Format the direct-push / direct-pull `ssh` client invocation.
//
// Explicitly disables ControlMaster/ControlPath/ControlPersist so a host's
// `~/.ssh/config` multiplexed socket can never bypass `-i <temp-key>` and its
// forced `authorized_keys` command.
func FormatDirectSSHCommand(privPath string, knownHostsPath string, hostKeyAlias string, destination string) string {
	return "ssh -i " + shellQuote(privPath) +
		" -o IdentitiesOnly=yes -o ControlMaster=no -o ControlPath=none -o ControlPersist=no -o UserKnownHostsFile=" +
		shellQuote(knownHostsPath) +
		" -o StrictHostKeyChecking=yes -o HostKeyAlias=" + shellQuote(hostKeyAlias) +
		" -o BatchMode=yes -- " + shellQuote(destination)
}

// Reject ASCII control characters (including NUL/CR/LF) for ordinary POSIX
// single-quoted shell arguments on `SameHost` / `DaemonStream` routes, while
// safely allowing apostrophes, double quotes, and backslashes.
func validateShellArg(label string, value string) error {
	if value == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if strings.ContainsFunc(value, unicode.IsControl) {
		return fmt.Errorf("%s contains control characters", label)
	}
	return nil
}

// Format a POSIX-single-quoted `receive-move-stream` shell command for
// non-`authorized_keys` routes (`SameHost` and `DaemonStream`).
func FormatShellReceiveCommand(destination *core.TargetsTargetLocator, workerBin string, destinationPath string, expectedSHA256 string, keepDest *string) (string, error) {
	return formatReceiveCommand(validateShellArg, false, destination, workerBin, destinationPath, expectedSHA256, keepDest)
}

// Format a POSIX-single-quoted `export-move-stream` shell command for
// non-`authorized_keys` routes (`SameHost` and `DaemonStream`).
func FormatShellExportCommand(source *core.TargetsTargetLocator, workerBin string, sourcePath string, keepDir *string, skip []string) (string, error) {
	return formatExportCommand(validateShellArg, false, source, workerBin, sourcePath, keepDir, skip)
}

// Reject characters that cannot be safely embedded inside an SSH
// `authorized_keys` double-quoted `command="..."` option.
func validateAuthorizedKeysCommandArg(label string, value string) error {
	if value == "" {
		return fmt.Errorf("%s must not be empty", label)
	}
	if strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsControl(r) || r == '"' || r == '\\' || r == '\''
	}) {
		return fmt.Errorf("%s contains characters unsafe for forced SSH authorized_keys command", label)
	}
	return nil
}

func containerExecPrefix(locator *core.TargetsTargetLocator, forAuthorizedKeys bool) (string, string, bool) {
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare, core.TargetsTargetLocatorSshBare,
		core.TargetsTargetLocatorSshHostBare, core.TargetsTargetLocatorAwsEc2:
		return "", "", false
	case core.TargetsTargetLocatorLocalPodman, core.TargetsTargetLocatorSshPodman:
		return "podman", locator.ContainerID, true
	case core.TargetsTargetLocatorLocalDocker, core.TargetsTargetLocatorSshDocker:
		return "docker", locator.ContainerID, true
	case core.TargetsTargetLocatorAppleContainer, core.TargetsTargetLocatorSshAppleContainer:
		return "container", locator.ContainerID, true
	case core.TargetsTargetLocatorSshNitro:
		words := core.EngineShellWords(core.MicrovmEngine)
		if forAuthorizedKeys {
			words = strings.ReplaceAll(words, `"`, "")
		}
		return words, locator.ContainerID, true
	}
	panic(fmt.Sprintf("unknown target locator kind %q", locator.Kind))
}

// formatReceiveCommand builds the `receive-move-stream` command line that the
// shell and the forced `authorized_keys` formats share; only the argument
// validation and the engine's spelling differ.
func formatReceiveCommand(validate func(string, string) error, forAuthorizedKeys bool, destination *core.TargetsTargetLocator, workerBin string, destinationPath string, expectedSHA256 string, keepDest *string) (string, error) {
	if err := validate("worker_bin", workerBin); err != nil {
		return "", err
	}
	if err := validate("destination_path", destinationPath); err != nil {
		return "", err
	}
	if err := validate("expected_sha256", expectedSHA256); err != nil {
		return "", err
	}

	var cmd strings.Builder
	if engine, containerID, ok := containerExecPrefix(destination, forAuthorizedKeys); ok {
		if err := validate("container_id", containerID); err != nil {
			return "", err
		}
		cmd.WriteString(engine)
		cmd.WriteString(" exec -i ")
		cmd.WriteString(shellQuote(containerID))
		cmd.WriteByte(' ')
	}
	cmd.WriteString(fmt.Sprintf("%s worker receive-move-stream --archive %s --expected-sha256 %s",
		shellQuote(workerBin), shellQuote(destinationPath), shellQuote(expectedSHA256)))
	if keepDest != nil {
		if err := validate("keep_dest", *keepDest); err != nil {
			return "", err
		}
		cmd.WriteString(" --keep-dir ")
		cmd.WriteString(shellQuote(*keepDest))
	}
	return cmd.String(), nil
}

// formatExportCommand is formatReceiveCommand for `export-move-stream`.
func formatExportCommand(validate func(string, string) error, forAuthorizedKeys bool, source *core.TargetsTargetLocator, workerBin string, sourcePath string, keepDir *string, skip []string) (string, error) {
	if err := validate("worker_bin", workerBin); err != nil {
		return "", err
	}
	if err := validate("source_path", sourcePath); err != nil {
		return "", err
	}

	var cmd strings.Builder
	if engine, containerID, ok := containerExecPrefix(source, forAuthorizedKeys); ok {
		if err := validate("container_id", containerID); err != nil {
			return "", err
		}
		cmd.WriteString(engine)
		cmd.WriteString(" exec -i ")
		cmd.WriteString(shellQuote(containerID))
		cmd.WriteByte(' ')
	}
	cmd.WriteString(fmt.Sprintf("%s worker export-move-stream --archive %s",
		shellQuote(workerBin), shellQuote(sourcePath)))
	if keepDir != nil {
		if err := validate("keep_dir", *keepDir); err != nil {
			return "", err
		}
		cmd.WriteString(" --keep-dir ")
		cmd.WriteString(shellQuote(*keepDir))
	}
	for _, skipped := range skip {
		if err := validate("skip", skipped); err != nil {
			return "", err
		}
		cmd.WriteString(" --skip ")
		cmd.WriteString(shellQuote(skipped))
	}
	return cmd.String(), nil
}

// Format the POSIX-quoted forced `receive-move-stream` command for
// `authorized_keys` `command="..."` (wrapping in `<engine> exec -i <container>`
// when `destination` is container-backed, and threading `--keep-dir` when set).
func FormatForcedReceiveCommand(destination *core.TargetsTargetLocator, workerBin string, destinationPath string, expectedSHA256 string, keepDest *string) (string, error) {
	return formatReceiveCommand(validateAuthorizedKeysCommandArg, true, destination, workerBin, destinationPath, expectedSHA256, keepDest)
}

// Format the POSIX-quoted forced `export-move-stream` command for
// `authorized_keys` `command="..."` on reverse-pull transfers (and source push
// export), wrapping in `<engine> exec -i <container>` when `source` is
// container-backed and threading `--keep-dir` and repeated `--skip` flags.
func FormatForcedExportCommand(source *core.TargetsTargetLocator, workerBin string, sourcePath string, keepDir *string, skip []string) (string, error) {
	return formatExportCommand(validateAuthorizedKeysCommandArg, true, source, workerBin, sourcePath, keepDir, skip)
}
