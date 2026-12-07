// Port of mj-controller/src/controller/checkpoint/workspace_lease.rs.

package controller

import (
	"context"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

const idleWorkerReservationTimeout time.Duration = 30 * time.Second

// An idle workspace operation holds the managed connection and a worker
// barrier. Dropping this value disconnects and cancels the barrier; releasing
// it resumes dispatch without claiming that an archive covers the journal.
type IdleWorkspaceLease struct {
	lease       sessionruntime.ManagedSessionLease
	commandID   string
	harness     core.HarnessKind
	replacement core.WorkerReplacement
	readyCursor core.RelayCursor
	workerOwner store.WorkerPermit
}

// Reserve an idle worker without taking a busy turn's control channel.
// Rust: `IdleWorkspaceLease::acquire_for_upgrade`.
func IdleWorkspaceLeaseAcquireForUpgrade(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind) (IdleWorkspaceLease, bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::acquire_for_upgrade")
}

// Rust: `IdleWorkspaceLease::acquire_for_replacement`.
func idleWorkspaceLeaseAcquireForReplacement(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind, replacement core.WorkerReplacement) (IdleWorkspaceLease, bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::acquire_for_replacement")
}

// The same atomic idle/barrier handshake for managed and recovery connections.
// Rust: `IdleWorkspaceLease::reserve_connection_for_upgrade`.
func idleWorkspaceLeaseReserveConnectionForUpgrade(ctx context.Context, connection *sessionruntime.StandaloneSession, harness core.HarnessKind, replacement core.WorkerReplacement) (string, core.RelayCursor, bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::reserve_connection_for_upgrade")
}

func (i *IdleWorkspaceLease) protocolVersion() uint32 {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::protocol_version")
}

func (i *IdleWorkspaceLease) verifyForUpgrade(ctx context.Context) (bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::verify_for_upgrade")
}

func (i *IdleWorkspaceLease) reservedSnapshot(ctx context.Context) (core.ManagedSessionSnapshot, bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::reserved_snapshot")
}

// Rust: `IdleWorkspaceLease::verify_reserved_connection`.
func idleWorkspaceLeaseVerifyReservedConnection(ctx context.Context, connection *sessionruntime.StandaloneSession, harness core.HarnessKind, replacement core.WorkerReplacement, commandID string, readyCursor *core.RelayCursor) (bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::verify_reserved_connection")
}

// Rust: `IdleWorkspaceLease::verify_reserved_snapshot`.
func idleWorkspaceLeaseVerifyReservedSnapshot(ctx context.Context, connection *sessionruntime.StandaloneSession, harness core.HarnessKind, replacement core.WorkerReplacement, commandID string, readyCursor *core.RelayCursor) (core.ManagedSessionSnapshot, bool, error) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::verify_reserved_snapshot")
}

func (i *IdleWorkspaceLease) finishReplacement(connection sessionruntime.StandaloneSession) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::finish_replacement")
}

// Rust: `IdleWorkspaceLease::acquire`.
func IdleWorkspaceLeaseAcquire(ctx context.Context, admission *core.SessionAdmission, handle *sessionruntime.ManagedSessionHandle, harness core.HarnessKind) (IdleWorkspaceLease, error) {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::acquire")
}

func (i *IdleWorkspaceLease) Verify(ctx context.Context) error {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::verify")
}

func (i *IdleWorkspaceLease) Release(ctx context.Context) error {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs IdleWorkspaceLease::release")
}

func checkpointBarrierIsReady(snapshot *core.ManagedSessionSnapshot, commandID string) bool {
	panic("unported: mj-controller/src/controller/checkpoint/workspace_lease.rs checkpoint_barrier_is_ready")
}
