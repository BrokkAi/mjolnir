// Port of mj-session-runtime/src/session_manager/subagent_queue.rs.

// Delegation replication owns its transport, so reports cannot take control
// down.

package sessionruntime

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessiontypes"
)

// subagentQueueObservation is what the observer's task last read off the
// worker's queue. It is comparable: the task publishes only on a change.
type subagentQueueObservation struct {
	Requests     core.SharedSnapshot[[]core.SubagentToolRequest]
	Completions  core.SharedSnapshot[[]core.SubagentCompletion]
	PeerAccepted core.SharedSnapshot[map[string]struct{}]
	Error        *string
}

// ObservationSnapshot is the observer's latest requests, completions, peer
// accepted ids and error.
type ObservationSnapshot struct {
	Requests     core.SharedSnapshot[[]core.SubagentToolRequest]
	Completions  core.SharedSnapshot[[]core.SubagentCompletion]
	PeerAccepted core.SharedSnapshot[map[string]struct{}]
	Error        *string
}

// SubagentQueueObserver replicates a worker's sub-agent queue and relay
// changes on a connection of its own. The actor owns it; its task owns the
// connection.
type SubagentQueueObserver struct {
	view *WatchReceiver[subagentQueueObservation]
	task *core.JoinHandle[struct{}]
	// cancel stops the task.
	cancel context.CancelFunc
	active *WatchSender[bool]
	// relayChanges counts relay and delegation updates, with a separate
	// counter for guardian requests that should interrupt even the busy sync
	// cadence: (relay, guardian, refs).
	relayChanges *WatchReceiver[[3]uint64]
	guardianSeen uint64
	refsSeen     uint64
	// waiting is whether this connection is waiting for changes on a worker
	// that supports it, so the actor need not poll.
	waiting *WatchReceiver[bool]
	// synced is the worker ordinal and state digest the actor last synced,
	// where a new connection's first wait starts.
	synced *WatchSender[*syncedPosition]
}

// syncedPosition is a worker ordinal and its state digest.
type syncedPosition struct {
	Ordinal uint64
	Digest  string
}

// Close is Rust's Drop: it aborts the task.
func (o *SubagentQueueObserver) Close() {
	panic("unported: mj-session-runtime/src/session_manager/subagent_queue.rs SubagentQueueObserver::drop")
}

// Stop ends the task and waits for it.
func (o *SubagentQueueObserver) Stop(ctx context.Context) {
	panic("unported: mj-session-runtime/src/session_manager/subagent_queue.rs SubagentQueueObserver::stop")
}

func SpawnSubagentQueueObserver(ctx context.Context, target *sessiontypes.RelaySessionTarget) *SubagentQueueObserver {
	panic("unported: mj-session-runtime/src/session_manager/subagent_queue.rs SubagentQueueObserver::spawn")
}

// NoteSynced records what the actor's sync saw, for a new connection's first
// wait.
func (o *SubagentQueueObserver) NoteSynced(latestOrdinal uint64, stateDigest string) {
	panic("unported: mj-session-runtime/src/session_manager/subagent_queue.rs SubagentQueueObserver::note_synced")
}

// WaitsForChanges is whether the actor can rely on this connection's waits
// instead of polling its worker.
func (o *SubagentQueueObserver) WaitsForChanges() bool {
	panic("unported: mj-session-runtime/src/session_manager/subagent_queue.rs SubagentQueueObserver::waits_for_changes")
}

// RelayChanged resolves when a wait observed a relay change, the queue
// changed, or the waits failed. guardian and refs say which kind it was.
func (o *SubagentQueueObserver) RelayChanged(ctx context.Context) (guardian bool, refs bool) {
	panic("unported: mj-session-runtime/src/session_manager/subagent_queue.rs SubagentQueueObserver::relay_changed")
}

func (o *SubagentQueueObserver) Observe(active bool) ObservationSnapshot {
	panic("unported: mj-session-runtime/src/session_manager/subagent_queue.rs SubagentQueueObserver::observe")
}
