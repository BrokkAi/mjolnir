// Port of mj-controller/src/controller/checkpoint/lease.rs.

package controller

import (
	"context"
	"errors"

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
//
//sumtype:decl
type controllerRelayLease interface{ isControllerRelayLease() }

type controllerRelayLeaseManaged struct {
	handle sessionruntime.ManagedSessionHandle
	lease  *sessionruntime.ManagedSessionLease
}

// A standalone connection has exactly one owner, and callers mutate it through
// `controllerRelayLeaseConnectionMut`, so the lease holds it by pointer (Rust
// moves the `StandaloneSession` into the variant).
type controllerRelayLeaseStandalone struct {
	value *sessionruntime.StandaloneSession
}

func (controllerRelayLeaseManaged) isControllerRelayLease()    {}
func (controllerRelayLeaseStandalone) isControllerRelayLease() {}

// Close the old cut before trusting stop records read after it.
func closeCheckpointBarrier(ctx context.Context, connection *sessionruntime.StandaloneSession, expectedBarrier *string) (core.ManagedSessionSnapshot, bool, error) {
	snapshot, err := connection.Sync(ctx)
	if err != nil {
		return core.ManagedSessionSnapshot{}, false, err
	}
	barrier := snapshot.Operational.Get().CheckpointBarrier
	if barrier != nil && (expectedBarrier == nil || *barrier == *expectedBarrier) {
		commandID, err := core.NewCommandID("abandon-cut")
		if err != nil {
			return core.ManagedSessionSnapshot{}, false, err
		}
		if _, err := connection.Submit(ctx, commandID, core.RelayCommandReleaseCheckpoint{BarrierCommandID: *barrier}); err != nil {
			return core.ManagedSessionSnapshot{}, false, err
		}
		snapshot, err = connection.Sync(ctx)
		if err != nil {
			return core.ManagedSessionSnapshot{}, false, err
		}
		current := snapshot.Operational.Get().CheckpointBarrier
		var closed bool
		if expectedBarrier != nil {
			closed = current == nil || *current != *expectedBarrier
		} else {
			closed = current == nil
		}
		return snapshot, closed, nil
	}
	return snapshot, true, nil
}

// The exclusively held connection. Only a latch phase, or an operation
// that deliberately holds its lease to the end, may use this.
// Rust: `ControllerRelayLease::connection_mut`.
func controllerRelayLeaseConnectionMut(self *controllerRelayLease) *sessionruntime.StandaloneSession {
	switch lease := (*self).(type) {
	case controllerRelayLeaseManaged:
		if lease.lease == nil {
			panic("checkpoint latch has already returned its connection")
		}
		return lease.lease.ConnectionMut()
	case controllerRelayLeaseStandalone:
		return lease.value
	}
	panic("unknown controller relay lease")
}

// Rust: `ControllerRelayLease::submit`.
func controllerRelayLeaseSubmit(ctx context.Context, self *controllerRelayLease, commandID string, command core.RelayCommand) (uint64, error) {
	switch lease := (*self).(type) {
	case controllerRelayLeaseManaged:
		if lease.lease != nil {
			return lease.lease.ConnectionMut().Submit(ctx, commandID, command)
		}
		return lease.handle.Submit(ctx, commandID, command)
	case controllerRelayLeaseStandalone:
		return lease.value.Submit(ctx, commandID, command)
	}
	panic("unknown controller relay lease")
}

// Rust: `ControllerRelayLease::sync_snapshot`.
func controllerRelayLeaseSyncSnapshot(ctx context.Context, self *controllerRelayLease) (core.ManagedSessionSnapshot, error) {
	switch lease := (*self).(type) {
	case controllerRelayLeaseManaged:
		if lease.lease != nil {
			return lease.lease.ConnectionMut().Sync(ctx)
		}
		if err := lease.handle.SyncNow(ctx); err != nil {
			return core.ManagedSessionSnapshot{}, err
		}
		snapshot := lease.handle.CurrentView().Snapshot
		if snapshot == nil {
			return core.ManagedSessionSnapshot{}, errors.New("managed session has no snapshot")
		}
		return *snapshot, nil
	case controllerRelayLeaseStandalone:
		return lease.value.Sync(ctx)
	}
	panic("unknown controller relay lease")
}

// Swap the proxy after the worker process behind it was restarted.
// Rust: `ControllerRelayLease::replace_connection`.
func controllerRelayLeaseReplaceConnection(self *controllerRelayLease, connection sessionruntime.StandaloneSession) {
	switch lease := (*self).(type) {
	case controllerRelayLeaseManaged:
		if lease.lease != nil {
			lease.lease.ReplaceConnection(&connection)
			return
		}
		*self = controllerRelayLeaseStandalone{value: &connection}
	case controllerRelayLeaseStandalone:
		// Rust drops the connection it replaces, which retires it.
		lease.value.Close()
		*self = controllerRelayLeaseStandalone{value: &connection}
	}
}

// Return the connection to its session actor now that the projection is
// latched. Releasing keeps the connection alive, so the relay barrier it
// opened stays open. Idempotent.
// Rust: `ControllerRelayLease::end_latch`.
func controllerRelayLeaseEndLatch(self *controllerRelayLease) {
	if lease, ok := (*self).(controllerRelayLeaseManaged); ok && lease.lease != nil {
		// Rust's `lease.take()`: the lease value stops owning the connection
		// before it is handed back, so a second call finds nothing to release.
		*self = controllerRelayLeaseManaged{handle: lease.handle}
		lease.lease.Release()
	}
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
	lease, ok := (*self).(controllerRelayLeaseManaged)
	if !ok {
		// A standalone connection is dropped with this value, which the
		// worker sees as the same disconnect.
		return nil
	}
	if lease.lease != nil {
		*self = controllerRelayLeaseManaged{handle: lease.handle}
		lease.lease.Close()
		return nil
	}
	handle := lease.handle
	reclaimed, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		return err
	}
	reclaimed.Close()
	return nil
}

// Confirm that a timed-out cut can no longer admit a stop request.
// Rust: `ControllerRelayLease::confirm_barrier_closed`.
func controllerRelayLeaseConfirmBarrierClosed(ctx context.Context, self *controllerRelayLease, admission *core.SessionAdmission, barrierCommandID string) (bool, error) {
	if _, ok := (*self).(controllerRelayLeaseManaged); !ok {
		return false, nil
	}
	if err := controllerRelayLeaseCancelAbandonedBarrier(ctx, self, admission); err != nil {
		return false, err
	}
	managed := (*self).(controllerRelayLeaseManaged)
	handle := managed.handle
	fresh, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		return false, err
	}
	_, closed, err := closeCheckpointBarrier(ctx, fresh.ConnectionMut(), &barrierCommandID)
	if err != nil {
		// The lease that is not kept is dropped: its connection goes, and any
		// barrier it opened with it.
		fresh.Close()
		return false, err
	}
	*self = controllerRelayLeaseManaged{handle: managed.handle, lease: fresh}
	return closed, nil
}

// Rust: `ControllerRelayLease::release`.
func controllerRelayLeaseRelease(self controllerRelayLease) {
	switch lease := self.(type) {
	case controllerRelayLeaseManaged:
		if lease.lease != nil {
			lease.lease.Release()
		}
	case controllerRelayLeaseStandalone:
		// Rust drops a standalone connection here, which retires it.
		lease.value.Close()
	}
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
	if l == latchExclusivityQuota {
		return core.MovePurposeQuotaRetry, true
	}
	return 0, false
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
