// Port of mj-session-runtime/src/live_sync.rs.

// Materialization of an unpublished mirror generation.

package sessionruntime

import (
	"context"
	"io"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// SyncByteSource reads the bytes of a worker's sync file range; the relay
// client is one, tests supply others.
type SyncByteSource interface {
	Read(ctx context.Context, file string, offset uint64, length uint64) ([]byte, error)
}

// PrepareSyncAnswer is a worker's answer to a prepared sync.
type PrepareSyncAnswer struct {
	Files               []core.SyncFile
	WorkerFieldsOrdinal uint64
	Git                 []core.RepositoryGitCapture
	PrimaryID           string
	CaptureTime         time.Time
	CheckpointTime      *time.Time
}

// BuiltGeneration is an unpublished mirror generation: its build directory (a
// temporary directory the owner removes), manifest and the files nothing
// references.
type BuiltGeneration struct {
	BuildDir     string
	Manifest     checkpoint.Manifest
	Unreferenced []string
}

func openPublishedFile(ctx context.Context, sessionDir string, file *checkpoint.ManifestFile) (io.ReadCloser, error) {
	panic("unported: mj-session-runtime/src/live_sync.rs open_published_file")
}

const chunk uint64 = 1024 * 1024

func transfer(ctx context.Context, source SyncByteSource, path string, syncType core.SyncType, start uint64, length uint64, output io.Writer) (string, error) {
	panic("unported: mj-session-runtime/src/live_sync.rs transfer")
}

func logIntegrity(ctx context.Context, path string, length uint64, previousLen uint64, oldHashes []string) ([]string, string, error) {
	panic("unported: mj-session-runtime/src/live_sync.rs log_integrity")
}

func copyChunks(ctx context.Context, input io.Reader, output io.Writer, syncType core.SyncType) error {
	panic("unported: mj-session-runtime/src/live_sync.rs copy_chunks")
}

func retainSqliteFiles(ctx context.Context, sessionDir string, buildName string, index int, old *checkpoint.ManifestFile) (string, []checkpoint.SqlitePatch, error) {
	panic("unported: mj-session-runtime/src/live_sync.rs retain_sqlite_files")
}

func syncDir(ctx context.Context, path string) error {
	panic("unported: mj-session-runtime/src/live_sync.rs sync_dir")
}

func createPrivateDir(ctx context.Context, path string) error {
	panic("unported: mj-session-runtime/src/live_sync.rs create_private_dir")
}

func createPrivateFile(ctx context.Context, path string) (io.WriteCloser, error) {
	panic("unported: mj-session-runtime/src/live_sync.rs create_private_file")
}

func materializeGenerationWithIntent(ctx context.Context, sessionDir string, published *checkpoint.Manifest, answer *PrepareSyncAnswer, trigger string, source SyncByteSource, historyOnly bool) (BuiltGeneration, error) {
	panic("unported: mj-session-runtime/src/live_sync.rs materialize_generation_with_intent")
}
