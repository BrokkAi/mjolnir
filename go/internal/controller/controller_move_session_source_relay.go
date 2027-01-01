// Port of mj-controller/src/controller/move_session.rs: the Move's hold on
// its source's relay connection.

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// Observe preparation state without taking the worker's mutation permit.
// Confirmed execution leases and refreshes the source before interruption.
//
// A session without a relay actor has no worker to observe: a Move that is
// restoring it on its destination, or a worker that never came up, leaves
// the record `Disconnected` with no actor. That is the answer (`None`, an
// unavailable source), not something to wait for: preparing the retry of a
// Move that is still running must reach the Move that owns the session.
func RefreshMoveSource(ctx context.Context, manager *sessionruntime.SessionManagerControl, id string) (core.ManagedSessionSnapshot, bool, error) {
	handle, err := manager.FindSession(ctx, id)
	if err != nil {
		return core.ManagedSessionSnapshot{}, false, err
	}
	if handle == nil {
		return core.ManagedSessionSnapshot{}, false, nil
	}
	snapshot := handle.CurrentView().Snapshot
	if snapshot == nil {
		return core.ManagedSessionSnapshot{}, false, nil
	}
	return *snapshot, true, nil
}

// A Move's hold on its source's relay connection, from the confirmation
// until the checkpoint that seals the source takes it over. While it is
// held, the session actor admits nothing to the relay, so the state the Move
// was confirmed against is the state it interrupts. Dropping it hands the
// connection back to the actor.
//
// The zero value holds nothing (Rust derives: Default). A value moved to
// another owner is a copy: the new owner Drops it, and the previous owner
// zeroes its own and does not Drop it.
type MoveSourceRelay struct {
	v0 controllerRelayLease
	v1 *store.WorkerPermit
	v2 *core.SessionAdmission
}

// A new handle on the worker permit the Move holds, for the caller to
// release or hand on; nil when it holds none (Rust: the permit's `Arc` clone).
func (m *MoveSourceRelay) owner() *store.WorkerPermit {
	if m.v1 == nil {
		return nil
	}
	return m.v1.Clone()
}

// Probe either end of a Move without syncing its journal or projection.
func probeMoveWorkerStatus(ctx context.Context, spec *core.CommandSpec, id string) (*core.ManagedSessionSnapshot, error) {
	client, err := sessionruntime.ConnectRelayClient(ctx, spec, id)
	if err != nil {
		return nil, err
	}
	return relayClientStatusSnapshot(ctx, client)
}

// A startup probe can overlap actor attachment. Leave the projection and
// command retention to the actor, even when it has not attached yet.
func relayClientStatusSnapshot(ctx context.Context, client *sessionruntime.RelayClient) (*core.ManagedSessionSnapshot, error) {
	defer client.Close()
	state, err := client.Status(ctx)
	if err != nil {
		return nil, err
	}
	if err := client.Detach(ctx); err != nil {
		return nil, err
	}
	return &core.ManagedSessionSnapshot{Operational: core.NewSharedSnapshot(state), WorkerBuild: client.WorkerBuild()}, nil
}

// Take the source's connection from its session actor, which syncs it
// before handing it over. A transport failure leaves the worker permit
// in place so the Move can check the source directly. Leasing
// preserves typed transport failures, unlike the UI's string-valued sync.
// Rust: `MoveSourceRelay::lease`.
func moveSourceRelayLease(ctx context.Context, admission *core.SessionAdmission, manager *sessionruntime.SessionManagerControl, id string) (MoveSourceRelay, error) {
	owner, err := store.WorkerPermitAcquire(ctx, id, admission)
	if err != nil {
		return MoveSourceRelay{}, err
	}
	handle, err := manager.WaitForSession(ctx, id, 5*time.Second)
	if err != nil {
		owner.Release()
		return MoveSourceRelay{}, err
	}
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		if sessionruntime.RelayTransportDeadMarks(err) {
			slog.Warn("Move could not lease the source relay", "session_id", id, "error", err.Error())
			held := admission.Clone()
			return MoveSourceRelay{v1: owner, v2: &held}, nil
		}
		owner.Release()
		return MoveSourceRelay{}, err
	}
	held := admission.Clone()
	return MoveSourceRelay{
		v0: controllerRelayLeaseManaged{handle: *handle, lease: lease},
		v1: owner,
		v2: &held,
	}, nil
}

// Rust: `MoveSourceRelay::set_subagent_admission_via_manager`.
func moveSourceRelaySetSubagentAdmissionViaManager(ctx context.Context, admission *core.SessionAdmission, manager *sessionruntime.SessionManagerControl, id string, open bool) (bool, error) {
	handle, err := manager.WaitForSession(ctx, id, 5*time.Second)
	if err != nil {
		return false, err
	}
	lease, err := handle.LeaseConnection(ctx, admission)
	if err != nil {
		return false, err
	}
	if !core.RelayRequestSupportedAt(core.RelayRequestSetSubagentAdmission{Open: open}, lease.ConnectionMut().ProtocolVersion()) {
		lease.Release()
		return false, nil
	}
	err = lease.ConnectionMut().SetSubagentAdmission(ctx, open)
	lease.Release()
	if err != nil {
		return false, err
	}
	return true, nil
}

// The source's state as of its last sync, or `None` when it is unreachable.
func (m *MoveSourceRelay) snapshot() (core.ManagedSessionSnapshot, bool) {
	if m.v0 == nil {
		return core.ManagedSessionSnapshot{}, false
	}
	return controllerRelayLeaseConnectionMut(&m.v0).Snapshot(), true
}

// Sync the held connection again. A source whose transport died since it
// was leased is let go and reported unreachable.
func (m *MoveSourceRelay) sync(ctx context.Context, id string) (core.ManagedSessionSnapshot, bool, error) {
	if m.v0 == nil {
		return core.ManagedSessionSnapshot{}, false, nil
	}
	snapshot, err := controllerRelayLeaseSyncSnapshot(ctx, &m.v0)
	if err != nil {
		if sessionruntime.RelayTransportDeadMarks(err) {
			slog.Warn("Move lost the source relay during sync", "session_id", id, "error", err.Error())
			// Rust drops the lease, which closes the dead connection.
			moveFinishDropRelayLease(m.v0)
			m.v0 = nil
			return core.ManagedSessionSnapshot{}, false, nil
		}
		return core.ManagedSessionSnapshot{}, false, err
	}
	return snapshot, true, nil
}

// Close mutation admission at the worker, let its actor continue polling
// accepted requests until they finish, then take the relay back for the
// checkpoint. The worker queue lock is the admission/drain boundary.
func (m *MoveSourceRelay) drainSubagentMutations(ctx context.Context, id string, executor core.CommandExecutor) (subagentMutationDrain, error) {
	if m.v0 == nil {
		return nil, errors.New("cannot safely drain sub-agent requests because the source worker is unavailable")
	}
	protocolVersion := controllerRelayLeaseConnectionMut(&m.v0).ProtocolVersion()
	if !WorkerDrainsSubagentRequests(protocolVersion) {
		return subagentMutationDrainUnsupportedWorkerProtocol{value: protocolVersion}, nil
	}
	if err := controllerRelayLeaseConnectionMut(&m.v0).SetSubagentAdmission(ctx, false); err != nil {
		// The worker may have persisted the close before its reply was
		// lost. Drop this connection and make a best-effort idempotent
		// reopen on the actor's next relay connection.
		m.releaseManagedConnection()
		if reopen := m.reopenSubagentMutationsWithRetry(ctx, id); reopen != nil {
			return nil, fmt.Errorf("could not reopen sub-agent requests after an ambiguous admission close: %s: %w", alternateErrorText(reopen), err)
		}
		return nil, err
	}
	m.releaseManagedConnection()
	if m.v2 == nil {
		return nil, errors.New("Move source admission missing")
	}
	deliveryDrain, err := m.v2.DrainDelegation()
	if err != nil {
		return nil, err
	}

	drain := func() error {
		for {
			if executor.CancellationRequested() {
				return core.OperationCancelled("Move cancelled while waiting for sub-agent requests")
			}
			snapshot, held, err := m.sync(ctx, id)
			if err != nil {
				if sessionruntime.RelayJobDeferredMarks(err) {
					executor.NotifyNotice(l10n.Msg("Waiting for subagent requests to finish"))
					if err := sleepWithContext(ctx, 100*time.Millisecond); err != nil {
						return err
					}
					continue
				}
				return err
			}
			if !held {
				return errors.New("source worker became unavailable while draining sub-agent requests")
			}
			if snapshot.SubagentQueueError != nil {
				executor.NotifyNotice(l10n.Msg("Waiting for subagent requests to synchronize: %s", *snapshot.SubagentQueueError))
				if err := sleepWithContext(ctx, 100*time.Millisecond); err != nil {
					return err
				}
				continue
			}
			effectsPending, err := store.HasPendingMutatingDelegations(id)
			if err != nil {
				return err
			}
			if !subagentMutationsPending(*snapshot.SubagentRequests.Get(), effectsPending) {
				return nil
			}
			executor.NotifyNotice(l10n.Msg("Waiting for subagent requests to finish"))
			if err := sleepWithContext(ctx, 100*time.Millisecond); err != nil {
				return err
			}
		}
	}()

	deliveryDrain.Close()
	if drain != nil {
		if reopen := m.reopenSubagentMutationsWithRetry(ctx, id); reopen != nil {
			return nil, fmt.Errorf("could not reopen sub-agent requests after Move stopped waiting: %s: %w", alternateErrorText(reopen), drain)
		}
		return nil, drain
	}
	if err := m.reacquireManagedConnection(ctx); err != nil {
		return nil, err
	}
	if executor.CancellationRequested() {
		if err := m.reopenSubagentMutationsWithRetry(ctx, id); err != nil {
			return nil, err
		}
		return nil, core.OperationCancelled("Move cancelled before source interruption; sub-agent requests reopened")
	}
	return subagentMutationDrainDrained{}, nil
}

func (m *MoveSourceRelay) reopenSubagentMutations(ctx context.Context, id string) error {
	return m.reopenSubagentMutationsWithRetry(ctx, id)
}

func (m *MoveSourceRelay) openSubagentMutations(ctx context.Context) error {
	if err := m.reacquireManagedConnection(ctx); err != nil {
		return err
	}
	if m.v0 == nil {
		return errors.New("source worker is unavailable")
	}
	result := controllerRelayLeaseConnectionMut(&m.v0).SetSubagentAdmission(ctx, true)
	m.releaseManagedConnection()
	return result
}

func (m *MoveSourceRelay) reopenSubagentMutationsWithRetry(ctx context.Context, id string) error {
	firstError := m.openSubagentMutations(ctx)
	if firstError == nil {
		return nil
	}
	slog.Warn("sub-agent admission reopen failed; retrying on a fresh relay connection",
		"session_id", id, "error", firstError.Error())
	// tokio's `yield_now`: give the actor a turn before the second attempt.
	time.Sleep(0)
	retryError := m.openSubagentMutations(ctx)
	if retryError == nil {
		slog.Info("reopened sub-agent requests on a replacement relay connection", "session_id", id)
		return nil
	}
	slog.Warn("could not reopen sub-agent requests on the replacement relay connection",
		"session_id", id, "error", retryError.Error())
	return fmt.Errorf("relay reconnect retry failed: %s: %w", alternateErrorText(retryError), firstError)
}

func (m *MoveSourceRelay) reacquireManagedConnection(ctx context.Context) error {
	managed, ok := m.v0.(controllerRelayLeaseManaged)
	if !ok || managed.lease != nil {
		return nil
	}
	if m.v2 == nil {
		return errors.New("Move source admission missing")
	}
	handle := managed.handle
	lease, err := handle.LeaseConnection(ctx, m.v2)
	if err != nil {
		return err
	}
	managed.lease = lease
	m.v0 = managed
	return nil
}

func (m *MoveSourceRelay) releaseManagedConnection() {
	managed, ok := m.v0.(controllerRelayLeaseManaged)
	if !ok || managed.lease == nil {
		return
	}
	lease := managed.lease
	managed.lease = nil
	m.v0 = managed
	lease.Release()
}

func (m *MoveSourceRelay) isHeld() bool {
	return m.v0 != nil
}

// Hand the connection to the checkpoint that seals the source.
func (m *MoveSourceRelay) take() controllerRelayLease {
	taken := m.v0
	m.v0 = nil
	return taken
}

// Keep holding the source across a worker restart, on the new worker's
// connection.
func (m *MoveSourceRelay) replaceConnection(connection sessionruntime.StandaloneSession) {
	if m.v0 != nil {
		controllerRelayLeaseReplaceConnection(&m.v0, connection)
	}
}

// Rust: `Drop::drop`. Releases the connection, the worker permit and the
// admission this Move holds; a second call, or a call on the zero value,
// does nothing.
func (m *MoveSourceRelay) Drop() {
	if m.v0 != nil {
		relay := m.v0
		m.v0 = nil
		controllerRelayLeaseRelease(relay)
	}
	if m.v1 != nil {
		permit := m.v1
		m.v1 = nil
		permit.Release()
	}
	if m.v2 != nil {
		admission := m.v2
		m.v2 = nil
		admission.Release()
	}
}
