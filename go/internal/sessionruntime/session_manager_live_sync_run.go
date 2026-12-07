// Port of mj-session-runtime/src/session_manager/live_sync_run.rs.

package sessionruntime

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// relaySource reads a sync's bytes through a relay client; it is a
// SyncByteSource.
type relaySource struct {
	client    *RelayClient
	prepareID string
	// cancel is the sync's context: cancellation between chunks.
	ctx context.Context
	// payloadBytes, base64Bytes and transferTime are counted in tests only.
	payloadBytes uint64
	base64Bytes  uint64
	transferTime time.Duration
}

func (s *relaySource) Read(ctx context.Context, file string, offset uint64, length uint64) ([]byte, error) {
	panic("unported: mj-session-runtime/src/session_manager/live_sync_run.rs RelaySource::read")
}

// SyncPublication is what a sync published. Run a sync while the caller owns
// the session's sync exclusion.
type SyncPublication struct {
	Generation          int64
	WorkerFieldsOrdinal uint64
	PublishedAtMs       int64
}

// RunLiveSync runs a sync while the caller holds the session's sync
// exclusion (guard). nil publication means nothing needed publishing.
func RunLiveSync(ctx context.Context, target *sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string, inputs SyncInputs) (*SyncPublication, error) {
	panic("unported: mj-session-runtime/src/session_manager/live_sync_run.rs run_live_sync")
}

// ProjectionRequest asks the actor to catch its projection up to an ordinal;
// Reply carries the result.
type ProjectionRequest struct {
	Ordinal uint64
	Reply   *OneshotSender[error]
}

func runFinalLiveSync(ctx context.Context, target *sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string, inputs SyncInputs, historyOnly bool, projection *core.Unbounded[ProjectionRequest]) (SyncPublication, error) {
	panic("unported: mj-session-runtime/src/session_manager/live_sync_run.rs run_final_live_sync")
}

// runLiveSyncInner is the shared body of the live and final syncs. A nil
// projection is a plain sync; measurement is the test-only counter.
func runLiveSyncInner(ctx context.Context, target *sessiontypes.RelaySessionTarget, guard *core.ProjectMemorySyncGuard, trigger string, inputs SyncInputs, historyOnly bool, projection *core.Unbounded[ProjectionRequest], measurement *liveSyncMeasurement) (*SyncPublication, error) {
	panic("unported: mj-session-runtime/src/session_manager/live_sync_run.rs run_live_sync_inner")
}

// liveSyncMeasurement counts the bytes a test sync moved.
type liveSyncMeasurement struct {
	PayloadBytes uint64
	Base64Bytes  uint64
	TransferTime time.Duration
}
