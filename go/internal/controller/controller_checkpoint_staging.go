// Port of mj-controller/src/controller/checkpoint/staging.rs.

package controller

import (
	"bytes"
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

func waitForRelayClosed(ctx context.Context, relay *sessionruntime.StandaloneSession) error {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs wait_for_relay_closed")
}

// Bytes of spec JSON handed to the command at a time.
const specStreamChunkBytes int = 64 * 1024

// Chunks the serializer may run ahead of the command. A full queue blocks the
// serializer until the command reads, so the spec is never buffered whole.
const specStreamQueueChunks int = 4

// Run `command` with `spec` as its JSON stdin, serializing while the command
// reads. The spec carries the whole conversation, and a `Vec<u8>` of it would
// sit beside the snapshot it came from.
func sendSpecStreamed(executor core.CommandExecutor, command *core.CommandSpec, spec any, operation string) (core.CommandOutput, error) {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs send_spec_streamed")
}

type chunkWriter struct {
	chunk  []byte
	sender chan<- sessionruntime.Result[[]byte]
}

func (c *chunkWriter) sendChunk() error {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs ChunkWriter::send_chunk")
}

// Rust: `Write::write`.
func (c *chunkWriter) Write(data []byte) (int, error) {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs ChunkWriter::write")
}

// Rust: `Write::flush`.
func (c *chunkWriter) Flush() error {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs ChunkWriter::flush")
}

type chunkReader struct {
	current  *bytes.Reader
	receiver <-chan sessionruntime.Result[[]byte]
}

// Rust: `Read::read`.
func (c *chunkReader) Read(buffer []byte) (int, error) {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs ChunkReader::read")
}

func uploadCheckpointSpec(executor core.CommandExecutor, locator *core.TargetsTargetLocator, sessionID string, local string, remote string) error {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs upload_checkpoint_spec")
}

func verifyInstalledCheckpointGate(sessionID string, checkpointArg *core.CheckpointMetadata) error {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs verify_installed_checkpoint_gate")
}

// Release the durable rows of finished moves whose checkpoint has gone.
//
// Called where an archive stops being retained: after a superseded archive is
// pruned, and in the startup archive reconciliation. Like the prune itself this
// is housekeeping, so a failure is logged rather than returned.
func reapFinishedMoveIntents() {
	panic("unported: mj-controller/src/controller/checkpoint/staging.rs reap_finished_move_intents")
}
