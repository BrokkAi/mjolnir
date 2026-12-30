// Port of mj-controller/src/controller/checkpoint/staging.rs.

package controller

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func waitForRelayClosed(ctx context.Context, relay *sessionruntime.StandaloneSession) error {
	deadline := time.Now().Add(30 * time.Second)
	for {
		snapshot, err := relay.Sync(ctx)
		if err != nil {
			return err
		}
		if snapshot.Operational.Get().Execution == core.RelayExecutionStateClosed {
			return nil
		}
		if !time.Now().Before(deadline) {
			return errors.New("ACP runtime did not close within 30 seconds")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// Bytes of spec JSON handed to the command at a time.
const specStreamChunkBytes int = 64 * 1024

// Chunks the serializer may run ahead of the command. A full queue blocks the
// serializer until the command reads, so the spec is never buffered whole.
const specStreamQueueChunks int = 4

// Run `command` with `spec` as its JSON stdin, serializing while the command
// reads. The spec carries the whole conversation, and a `Vec<u8>` of it would
// sit beside the snapshot it came from.
//
// Go difference: the one serde-exact encoder (`core.SerdeJSON`) builds an
// encoding whole, where serde_json::to_writer writes as it goes, so the
// serializer holds the whole encoding while the command reads it chunk by
// chunk through the same bounded queue. The bytes are serde's.
func sendSpecStreamed(executor core.CommandExecutor, command *core.CommandSpec, spec any, operation string) (core.CommandOutput, error) {
	queue := make(chan async.Result[[]byte], specStreamQueueChunks)
	// Closed once the command is done reading, so a serializer blocked on a
	// full queue stops.
	gone := make(chan struct{})
	serialized := make(chan error, 1)
	go func() {
		defer close(queue)
		writer := &chunkWriter{chunk: make([]byte, 0, specStreamChunkBytes), sender: queue, gone: gone}
		encoded, err := core.SerdeJSON(spec)
		if err != nil {
			// The command must not see a truncated spec as a whole one.
			select {
			case queue <- async.Result[[]byte]{Err: errors.New(err.Error())}:
			case <-gone:
			}
			serialized <- err
			return
		}
		if _, err := writer.Write(encoded); err != nil {
			// The command stopped reading, so its own result says why.
			if errors.Is(err, io.ErrClosedPipe) {
				serialized <- nil
				return
			}
			serialized <- err
			return
		}
		// The command stopped reading, so its own result says why.
		_ = writer.sendChunk()
		serialized <- nil
	}()
	reader := &chunkReader{current: bytes.NewReader(nil), receiver: queue}
	output, executeErr := executor.ExecuteWithStdin(command, reader)
	// The serializer blocks on a full queue until this side is gone.
	close(gone)
	if err := <-serialized; err != nil {
		return core.CommandOutput{}, fmt.Errorf("serialize %s spec: %w", operation, err)
	}
	return output, executeErr
}

type chunkWriter struct {
	chunk  []byte
	sender chan<- async.Result[[]byte]
	// gone is closed when nothing reads the chunks any more.
	gone <-chan struct{}
}

func (c *chunkWriter) sendChunk() error {
	if len(c.chunk) == 0 {
		return nil
	}
	chunk := c.chunk
	c.chunk = make([]byte, 0, specStreamChunkBytes)
	select {
	case c.sender <- async.Result[[]byte]{Value: chunk}:
		return nil
	case <-c.gone:
		return io.ErrClosedPipe
	}
}

// Rust: `Write::write`.
func (c *chunkWriter) Write(data []byte) (int, error) {
	// serde_json writes a long unescaped string in one call; accept only
	// what fits so no chunk grows past the bound (`write_all` loops).
	written := 0
	for len(data) > 0 {
		taken := min(len(data), specStreamChunkBytes-len(c.chunk))
		c.chunk = append(c.chunk, data[:taken]...)
		data = data[taken:]
		written += taken
		if len(c.chunk) >= specStreamChunkBytes {
			if err := c.sendChunk(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

// Rust: `Write::flush`.
func (c *chunkWriter) Flush() error {
	return nil
}

type chunkReader struct {
	current  *bytes.Reader
	receiver <-chan async.Result[[]byte]
}

// Rust: `Read::read`.
func (c *chunkReader) Read(buffer []byte) (int, error) {
	for {
		read, err := c.current.Read(buffer)
		if read > 0 || len(buffer) == 0 {
			return read, nil
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		chunk, open := <-c.receiver
		if !open {
			// The serializer finished and dropped its sender.
			return 0, io.EOF
		}
		if chunk.Err != nil {
			return 0, chunk.Err
		}
		c.current = bytes.NewReader(chunk.Value)
	}
}

func uploadCheckpointSpec(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, local string, remote string) error {
	err := targets.EnsureRoomFor(
		locator,
		[]string{remote},
		func() (uint64, error) {
			metadata, err := os.Stat(local)
			if err != nil {
				return 0, fmt.Errorf("measure %s: %w", local, err)
			}
			return uint64(metadata.Size()), nil
		},
		"upload the checkpoint",
	)
	if err != nil {
		return err
	}
	if windows, ok := targets.WindowsTargetOf(locator); ok && !windows.Local() {
		return targets.OperationsFor(locator, workerstaging.ControlWorker{}).UploadWindowsFile(executor, local, remote)
	}
	const purpose = "upload checkpoint specification"
	switch locator.Kind {
	case core.TargetsTargetLocatorLocalBare:
		if err := copyFileWithPermissions(local, remote); err != nil {
			return fmt.Errorf("copy checkpoint specification to %s: %w", remote, err)
		}
		return nil
	case core.TargetsTargetLocatorLocalPodman:
		return uploadWithEngine(executor, "podman", locator.ContainerID, local, remote)
	case core.TargetsTargetLocatorLocalDocker:
		return uploadWithEngine(executor, "docker", locator.ContainerID, local, remote)
	case core.TargetsTargetLocatorAppleContainer:
		return uploadWithEngine(executor, "container", locator.ContainerID, local, remote)
	case core.TargetsTargetLocatorSshHostBare:
		if strings.ContainsFunc(remote, isControlRune) {
			return errors.New("invalid host-bare checkpoint path")
		}
		return workerstaging.UploadWorkerFile(executor, locator.SSH, local, remote, purpose)
	case core.TargetsTargetLocatorAwsEc2, core.TargetsTargetLocatorSshBare:
		return workerstaging.UploadWorkerFile(executor, locator.SSH, local, remote, purpose)
	case core.TargetsTargetLocatorSshPodman, core.TargetsTargetLocatorSshDocker,
		core.TargetsTargetLocatorSshAppleContainer, core.TargetsTargetLocatorSshNitro:
		engine, ok := locator.ContainerEngine()
		if !ok {
			panic("matched a remote container target")
		}
		staging := fmt.Sprintf("%s/%s-checkpoint.json", core.RemoteUploadStaging, sessionID)
		ssh := locator.SSH
		if _, err := targets.ExecuteChecked(executor,
			core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"mkdir", "-p", core.RemoteUploadStaging}).
				WithPurpose("create remote checkpoint staging")); err != nil {
			return err
		}
		if err := workerstaging.UploadWorkerFile(executor, ssh, local, staging,
			"upload remote container checkpoint specification"); err != nil {
			return err
		}
		if _, err := targets.ExecuteChecked(executor,
			core.CommandOverSSH(core.SshTrafficClassBulk, core.ContainerUpload(engine, staging, locator.ContainerID, remote), ssh).
				WithPurpose("install remote container checkpoint specification")); err != nil {
			return err
		}
		if _, err := targets.ExecuteChecked(executor,
			core.SSHCommand(core.SshTrafficClassControl, ssh, []string{"rm", "-f", "--", staging}).
				WithPurpose("remove remote checkpoint staging")); err != nil {
			return err
		}
		return nil
	}
	panic(fmt.Sprintf("unknown target locator kind %q", locator.Kind))
}

// Replace the receipt atomically so a short transfer cannot damage the
// committed handoff. Windows SSH already uses write-private-file.
func uploadParentDirectoryReceipt(executor core.CommandExecutor, backend *core.TargetsTargetLocator, sessionID, root, name string, body []byte) error {
	if !isBareBackendLocator(backend) {
		return fmt.Errorf("parent directory receipts are not written on %s targets", backend.Kind)
	}
	if backend.Kind == core.TargetsTargetLocatorLocalBare {
		return core.AtomicWriteExisting(filepath.Join(root, name), body)
	}
	// Like --spec, --path is a quoted command argument. Keep the
	// home-relative root as-is because a leading ~/ would be literal.
	command, err := core.CommandOnLocator(core.SshTrafficClassBulk, backend, sessionID, []string{
		root + "/hel", "worker", "write-private-file",
		"--path", root + "/" + name, "--size", strconv.Itoa(len(body)),
	}, "upload parent directory receipt")
	if err != nil {
		return err
	}
	command = command.WithSensitiveStdin(body)
	output, err := executor.ExecuteWithStdin(&command, bytes.NewReader(body))
	if err != nil {
		return err
	}
	_, err = core.CheckedCommandOutput(&command, output)
	return err
}

// uploadWithEngine copies the specification into a local container with the
// engine's `cp`.
func uploadWithEngine(executor core.CommandExecutor, engine string, containerID string, local string, remote string) error {
	_, err := targets.ExecuteChecked(executor,
		core.ContainerUpload(engine, local, containerID, remote).
			WithPurpose("upload checkpoint specification"))
	return err
}

// isControlRune is Rust's `char::is_control`.
func isControlRune(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r < 0xa0)
}

func verifyInstalledCheckpointGate(sessionID string, checkpointArg *core.CheckpointMetadata) error {
	sha256, err := checkpoint.CheckpointSha256(checkpointArg.ArchivePath)
	if err != nil {
		return fmt.Errorf("hash installed checkpoint %s before target cleanup: %w", checkpointArg.ArchivePath, err)
	}
	if sha256 != checkpointArg.Sha256 {
		return fmt.Errorf("refusing target cleanup for session %s: installed checkpoint SHA changed", sessionID)
	}
	return nil
}

// Release the durable rows of finished moves whose checkpoint has gone.
//
// Called where an archive stops being retained: after a superseded archive is
// pruned, and in the startup archive reconciliation. Like the prune itself this
// is housekeeping, so a failure is logged rather than returned.
func reapFinishedMoveIntents() {
	reaped, err := store.ReapFinishedMoveIntents()
	switch {
	case err != nil:
		slog.Warn("could not reap the durable rows of finished moves", "error", err)
	case reaped != 0:
		slog.Debug("reaped durable rows of finished moves", "reaped", reaped)
	}
}
