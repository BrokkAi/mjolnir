// Port of mj-session-runtime/src/session_manager.rs.

package sessionruntime

import (
	"fmt"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Multiplexed controller-side ownership of durable ACP relay sessions.
//
// The Rust module re-exports `ManagedSessionView`, `ReviewerAction`,
// `ReviewerOutcome`, `ViewError` and `new_command_id` from mj-client and the
// recovery plan types from mj-session-types; Go imports those packages
// directly. The `test_internals` module is for tests only.

// sessionSyncInterval is the sync cadence while the worker owns work, so
// streamed events show promptly.
const sessionSyncInterval = 150 * time.Millisecond

// quietSessionSyncInterval is the sync cadence while the worker is quiet. See
// `syncDelay`.
const quietSessionSyncInterval = 2 * time.Second

// changeWaitSyncInterval: a quiet session whose worker reports changes as
// they happen is synced as often as its worker CPU is read, which the change
// wait's bound matches.
const changeWaitSyncInterval = core.RelayChangeWaitBound

// projectionTransactionEventBudget releases SQLite's single writer between
// bounded pieces of a large relay catch-up. One transport page can contain
// thousands of terminal events and must not prevent every other session actor
// from publishing its view.
const projectionTransactionEventBudget = 128

const reconnectInterval = time.Second

// reconnectBackoffCeiling is the ceiling for reconnect backoff. A worker that
// exited stays gone until the user acts, so retrying it every second only
// burns process spawns.
const reconnectBackoffCeiling = 30 * time.Second

const unreachableFailureThreshold uint32 = 2
const workerRestartTimeout = 60 * time.Second
const workerRestartCooldown = 60 * time.Second

// workerRestartBackoffCeiling is the longest wait between automatic restarts
// of a worker that never stays up. It bounds how long a cause that cleared by
// itself (memory freed, or a disk freed on a connection no storage probe
// measures, #3232) goes unnoticed, at a cost of at most two automatic
// launches an hour. The user's Restart does not wait for it.
const workerRestartBackoffCeiling = 30 * time.Minute
const sessionManagerShutdownGrace = 750 * time.Millisecond

// NotificationsRead builds the same idempotent read consequence on receipt
// and relay attachment. ok is false when nothing needs reading.
func NotificationsRead(live *core.RelayOperationalState, through uint64) (commandID string, command core.RelayCommand, readThrough uint64, ok bool) {
	through = min(through, live.LatestOrdinal)
	if !(live.SupportsNotificationStack() && live.CheckpointBarrier == nil && through > live.NotificationsReadThrough) {
		return "", nil, 0, false
	}
	return fmt.Sprintf("notifications-read-%d", through), core.RelayCommandNotificationsRead{Through: through}, through, true
}
