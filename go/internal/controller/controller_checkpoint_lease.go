// Port of mj-controller/src/controller/checkpoint/lease.rs.

package controller

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

type CheckpointArtifact struct {
	Metadata        core.CheckpointMetadata
	NativeSessionID string
	// Digest paired with `metadata.event_frontier` at the relay barrier.
	EventFrontierDigest string
	// True when `metadata.archive_path` lives on the source target for direct
	// Move streaming rather than installed in daemon `sessions/`.
	OnSourceTarget bool
	// Archive manifest returned by the target worker at export time.
	Manifest *core.ArchiveManifest
	// Queued prompts and pending mail captured at the barrier cut.
	CapturedQueue *struct {
		V0 []core.CanonicalQueuedPrompt
		V1 *core.CanonicalMailbox
		V2 *core.CanonicalUncertainSteering
	}
}

// The relay connection one lifecycle operation talks to.
//
// A managed operation borrows the session actor's own connection instead of
// opening a competing one. Exclusivity is only needed while a checkpoint
// latches its projection at the barrier's ready cursor; `end_latch` hands the
// connection back so the dashboard keeps syncing and submitting while the
// archive exports and transfers.
type controllerRelayLease interface{ isControllerRelayLease() }

type controllerRelayLeaseManaged struct {
	handle sessionruntime.ManagedSessionHandle
	lease  *sessionruntime.ManagedSessionLease
}

type controllerRelayLeaseStandalone struct {
	value sessionruntime.StandaloneSession
}

func (controllerRelayLeaseManaged) isControllerRelayLease()    {}
func (controllerRelayLeaseStandalone) isControllerRelayLease() {}

// Close the old cut before trusting stop records read after it.
func closeCheckpointBarrier(ctx context.Context, connection *sessionruntime.StandaloneSession, expectedBarrier *string) (core.ManagedSessionSnapshot, bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs close_checkpoint_barrier")
}

// The exclusively held connection. Only a latch phase, or an operation
// that deliberately holds its lease to the end, may use this.
// Rust: `ControllerRelayLease::connection_mut`.
func controllerRelayLeaseConnectionMut(self *controllerRelayLease) *sessionruntime.StandaloneSession {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs ControllerRelayLease::connection_mut")
}

// Rust: `ControllerRelayLease::submit`.
func controllerRelayLeaseSubmit(ctx context.Context, self *controllerRelayLease, commandID string, command core.RelayCommand) (uint64, error) {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs ControllerRelayLease::submit")
}

// Rust: `ControllerRelayLease::sync_snapshot`.
func controllerRelayLeaseSyncSnapshot(ctx context.Context, self *controllerRelayLease) (core.ManagedSessionSnapshot, error) {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs ControllerRelayLease::sync_snapshot")
}

// Swap the proxy after the worker process behind it was restarted.
// Rust: `ControllerRelayLease::replace_connection`.
func controllerRelayLeaseReplaceConnection(self *controllerRelayLease, connection sessionruntime.StandaloneSession) {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs ControllerRelayLease::replace_connection")
}

// Return the connection to its session actor now that the projection is
// latched. Releasing keeps the connection alive, so the relay barrier it
// opened stays open. Idempotent.
// Rust: `ControllerRelayLease::end_latch`.
func controllerRelayLeaseEndLatch(self *controllerRelayLease) {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs ControllerRelayLease::end_latch")
}

// Abandon a checkpoint barrier this controller can no longer complete.
//
// A relay barrier belongs to the connection that opened it and only a
// disconnect cancels it (`cancel_checkpoint_barrier_on_disconnect`).
// Completing it instead would advance the relay's recovery floor past
// history that no verified checkpoint covers, so reclaim the connection
// and drop it: the worker cancels the barrier and resumes dispatch.
// Rust: `ControllerRelayLease::cancel_abandoned_barrier`.
func controllerRelayLeaseCancelAbandonedBarrier(ctx context.Context, self *controllerRelayLease, admission *core.SessionAdmission) error {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs ControllerRelayLease::cancel_abandoned_barrier")
}

// Confirm that a timed-out cut can no longer admit a stop request.
// Rust: `ControllerRelayLease::confirm_barrier_closed`.
func controllerRelayLeaseConfirmBarrierClosed(ctx context.Context, self *controllerRelayLease, admission *core.SessionAdmission, barrierCommandID string) (bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs ControllerRelayLease::confirm_barrier_closed")
}

// Rust: `ControllerRelayLease::release`.
func controllerRelayLeaseRelease(self controllerRelayLease) {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs ControllerRelayLease::release")
}

// Whether a checkpoint keeps its exclusive connection after latching.
type latchExclusivity int

const (
	// Close seals the relay at the exact latched cursor, so nothing else may
	// reach the relay between the barrier and its Close command.
	latchExclusivityInterrupt latchExclusivity = iota
	// A quota Move preserves the active goal but defers for all new work.
	latchExclusivityQuota
)

func (l latchExclusivity) closePurpose() (core.MovePurpose, bool) {
	panic("unported: mj-controller/src/controller/checkpoint/lease.rs LatchExclusivity::close_purpose")
}

// Whether a latched checkpoint must export a fresh archive.
type checkpointExportPolicy int

const (
	// Save conversation and repository identity without workspace Git state.
	checkpointExportPolicyHistoryOnly checkpointExportPolicy = iota
	// Explicit suspend of an independent managed clone.
	checkpointExportPolicyOriginDelta
	// Explicit suspend of a raw Git checkout.
	checkpointExportPolicyOriginDeltaRaw
	// Explicit suspend of a history-cutoff session.
	checkpointExportPolicyOriginDeltaCutoff
	// Export session state and repository metadata; the lifecycle intent owns
	// this handoff separately from the full recovery checkpoint.
	checkpointExportPolicySessionHandoff
	// Keep the installed archive when the latched projection holds the same
	// session content. Relay bookkeeping (the checkpoint commands themselves)
	// always moves the event frontier, so only content can decide this.
	checkpointExportPolicyReuseUnchangedArchive
)
