// Port of mj-session-runtime/src/session_manager/move_ownership.rs.

// Which sessions a Move owns. The Move operations in the controller reserve
// and release ownership here; the session actors and worker recovery ask here
// before they act on a session, so one record answers both.

package sessionruntime

import (
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// moveOwnership is the phase of one session's Move ownership record:
// execution and retained queue admission are phases of one record.
type moveOwnership int

const (
	moveOwnershipExecuting moveOwnership = iota
	moveOwnershipExecutingQueue
	moveOwnershipPendingQueue
)

// moveOwnershipTable is the process-wide ownership record: the one owner of
// "which sessions a Move owns", guarded by its mutex.
var moveOwnershipTable = struct {
	mu       sync.Mutex
	sessions map[string]moveOwnership
}{sessions: map[string]moveOwnership{}}

// moveOwnershipLocked is the table, for callers holding its mutex.
func moveOwnershipLocked() map[string]moveOwnership {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs move_ownership")
}

func MoveOwnsSession(sessionID string) bool {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs move_owns_session")
}

func MoveHasPendingQueue(sessionID string) bool {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs move_has_pending_queue")
}

func ReleaseMoveQueueHold(sessionID string) {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs release_move_queue_hold")
}

func SetMoveQueueHold(sessionID string, pending bool) {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs set_move_queue_hold")
}

// MoveMutationGuard holds a session's Move ownership until closed.
type MoveMutationGuard struct {
	sessionID string
}

func ReserveMoveMutation(sessionID string) (*MoveMutationGuard, error) {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs MoveMutationGuard::reserve")
}

// Close is Rust's Drop.
func (g *MoveMutationGuard) Close() {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs MoveMutationGuard::drop")
}

func MoveRefusesCommand(sessionID string, command core.RelayCommand) bool {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs move_refuses_command")
}

// WorkerSubagentQueueEnabled is whether this launch exposes the worker's
// durable sub-agent request queue. Top-level launches stage the message-only
// marker; child launches instead depend on the recorded handback choice.
func WorkerSubagentQueueEnabled(policy *core.SubagentPolicy, harness core.HarnessKind, subagent *bool, agentMailboxesEnabled bool) bool {
	panic("unported: mj-session-runtime/src/session_manager/move_ownership.rs worker_subagent_queue_enabled")
}
