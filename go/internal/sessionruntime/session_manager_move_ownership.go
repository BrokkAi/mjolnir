// Port of mj-session-runtime/src/session_manager/move_ownership.rs.

// Which sessions a Move owns. The Move operations in the controller reserve
// and release ownership here; the session actors and worker recovery ask here
// before they act on a session, so one record answers both.
//
// Rust re-exports `OrphanedInPlaceMoveHoldAction` and
// `classify_orphaned_in_place_move_hold` from mj_core::state::move_machine;
// Go callers import them from core.

package sessionruntime

import (
	"errors"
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
	return moveOwnershipTable.sessions
}

func MoveOwnsSession(sessionID string) bool {
	moveOwnershipTable.mu.Lock()
	defer moveOwnershipTable.mu.Unlock()
	_, owned := moveOwnershipLocked()[sessionID]
	return owned
}

func MoveHasPendingQueue(sessionID string) bool {
	moveOwnershipTable.mu.Lock()
	defer moveOwnershipTable.mu.Unlock()
	phase, owned := moveOwnershipLocked()[sessionID]
	return owned && (phase == moveOwnershipExecutingQueue || phase == moveOwnershipPendingQueue)
}

func ReleaseMoveQueueHold(sessionID string) {
	SetMoveQueueHold(sessionID, false)
}

func SetMoveQueueHold(sessionID string, pending bool) {
	moveOwnershipTable.mu.Lock()
	defer moveOwnershipTable.mu.Unlock()
	owner := moveOwnershipLocked()
	phase, owned := owner[sessionID]
	executing := owned && (phase == moveOwnershipExecuting || phase == moveOwnershipExecutingQueue)
	switch {
	case executing && pending:
		owner[sessionID] = moveOwnershipExecutingQueue
	case executing:
		owner[sessionID] = moveOwnershipExecuting
	case pending:
		owner[sessionID] = moveOwnershipPendingQueue
	default:
		delete(owner, sessionID)
	}
}

// MoveMutationGuard holds a session's Move ownership until closed.
type MoveMutationGuard struct {
	sessionID string
}

func ReserveMoveMutation(sessionID string) (*MoveMutationGuard, error) {
	moveOwnershipTable.mu.Lock()
	defer moveOwnershipTable.mu.Unlock()
	owner := moveOwnershipLocked()
	phase, owned := owner[sessionID]
	if owned && (phase == moveOwnershipExecuting || phase == moveOwnershipExecutingQueue) {
		return nil, errors.New("session already has a move owner")
	}
	if owned {
		owner[sessionID] = moveOwnershipExecutingQueue
	} else {
		owner[sessionID] = moveOwnershipExecuting
	}
	return &MoveMutationGuard{sessionID: sessionID}, nil
}

// Close is Rust's Drop.
func (g *MoveMutationGuard) Close() {
	moveOwnershipTable.mu.Lock()
	defer moveOwnershipTable.mu.Unlock()
	owner := moveOwnershipLocked()
	phase, owned := owner[g.sessionID]
	if !owned {
		return
	}
	switch phase {
	case moveOwnershipExecutingQueue:
		owner[g.sessionID] = moveOwnershipPendingQueue
	case moveOwnershipExecuting:
		delete(owner, g.sessionID)
	default:
	}
}

func MoveRefusesCommand(sessionID string, command core.RelayCommand) bool {
	if !MoveOwnsSession(sessionID) {
		return false
	}
	switch command.(type) {
	case core.RelayCommandPrompt,
		core.RelayCommandSetConfig,
		core.RelayCommandSetSessionMode,
		core.RelayCommandRestoreExecutionMode,
		core.RelayCommandRunUserShell,
		core.RelayCommandCancelUserShell,
		core.RelayCommandCancel,
		core.RelayCommandCancelTurn,
		core.RelayCommandCancelTurnFor,
		core.RelayCommandCancelTurnTarget,
		core.RelayCommandDismissQuestion,
		core.RelayCommandRemoveQueuedPrompt,
		core.RelayCommandClearQueuedPrompts:
		return true
	default:
		return false
	}
}

// WorkerSubagentQueueEnabled is whether this launch exposes the worker's
// durable sub-agent request queue. Top-level launches stage the message-only
// marker; child launches instead depend on the recorded handback choice.
func WorkerSubagentQueueEnabled(policy *core.SubagentPolicy, harness core.HarnessKind, subagent *bool, agentMailboxesEnabled bool) bool {
	managedSubagent := subagent != nil
	launchPolicy := core.SubagentPolicy{Mode: core.SubagentPolicyNone}
	if !managedSubagent {
		launchPolicy = policy.ForLaunch(harness, nil)
	}
	handbackTool := subagent != nil && *subagent
	_, ok := core.ResolveSubagentMCPRole(&launchPolicy, managedSubagent, false, handbackTool, agentMailboxesEnabled, !managedSubagent)
	return ok
}
