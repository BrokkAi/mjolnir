// Port of mj-core/src/activity/tools.rs.

// The tool calls the agent has open right now.
//
// One tracker, shared by everything that needs the answer. The worker's
// durable relay reports it in the operational state so the daemon, the CLI
// and the browser can see that a session blocked in a long build is working;
// the turn stall watchdog reads the same handle so it does not fail that
// turn. Before this existed the relay kept a private map and the watchdog
// could not reach it, which is exactly how a healthy twenty-minute `cargo
// nextest` run came to be failed as a stalled turn.
//
// Like AcpActivityClock and StepClock this is process-local and deliberately
// outside the durable journal: the tool calls a harness had open die with the
// harness, and a restarted worker must not inherit them.

package core

import (
	"cmp"
	"slices"
	"strings"
	"sync"

	"github.com/BrokkAi/acp-go/schema"
)

// InFlightToolCall is one tool call the agent has open.
type InFlightToolCall struct {
	ToolCallID string  `json:"tool_call_id"`
	Title      *string `json:"title,omitempty"`
	// Status is Pending or InProgress; a call in any other status is not in
	// flight.
	Status      schema.ToolCallStatus `json:"status"`
	StartedAtMs int64                 `json:"started_at_ms"`
}

// ForegroundOwner is process-local ownership. This never forms part of a
// relay snapshot.
//
//sumtype:decl
type ForegroundOwner interface{ isForegroundOwner() }

type ForegroundOwnerPrompt struct{ Value string }
type ForegroundOwnerHarnessTurn struct{ Value uint64 }
type ForegroundOwnerHostedTerminal struct{ Value string }
type ForegroundOwnerUnowned struct{}

func (ForegroundOwnerPrompt) isForegroundOwner()         {}
func (ForegroundOwnerHarnessTurn) isForegroundOwner()    {}
func (ForegroundOwnerHostedTerminal) isForegroundOwner() {}
func (ForegroundOwnerUnowned) isForegroundOwner()        {}

type toolsInFlightEntry struct {
	owner       ForegroundOwner
	title       *string
	status      schema.ToolCallStatus
	startedAtMs int64
}

// ToolsInFlight is a shared handle on the open tool calls. Share it by
// pointer; the zero value is ready to use.
type ToolsInFlight struct {
	mu sync.Mutex
	// entries and retiredIDs are Rust's CallGeneration.
	entries    map[string]toolsInFlightEntry
	retiredIDs map[string]struct{}
}

func (t *ToolsInFlight) ObserveForOwner(update *schema.SessionUpdate, startedAtMs int64, owner ForegroundOwner) {
	var id string
	var status *schema.ToolCallStatus
	var title *string
	var announced bool
	switch {
	case update.ToolCall != nil:
		id = string(update.ToolCall.ToolCallID)
		// An absent status is `pending`, ACP's default.
		pending := schema.ToolCallStatusPending
		status = &pending
		if update.ToolCall.Status != nil {
			status = update.ToolCall.Status
		}
		copied := update.ToolCall.Title
		title = &copied
		announced = true
	case update.ToolCallUpdate != nil:
		id = string(update.ToolCallUpdate.ToolCallID)
		status = update.ToolCallUpdate.Status
		if update.ToolCallUpdate.Title != nil {
			copied := *update.ToolCallUpdate.Title
			title = &copied
		}
	default:
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if status != nil && *status != schema.ToolCallStatusPending && *status != schema.ToolCallStatusInProgress {
		_, live := t.entries[id]
		delete(t.entries, id)
		if live || announced {
			if t.retiredIDs == nil {
				t.retiredIDs = map[string]struct{}{}
			}
			t.retiredIDs[id] = struct{}{}
		}
		return
	}
	if entry, ok := t.entries[id]; ok {
		if title != nil {
			entry.title = title
		}
		// The transition from pending to running is a new step.
		if status != nil && *status != entry.status {
			entry.status = *status
			entry.startedAtMs = startedAtMs
		}
		t.entries[id] = entry
		return
	}
	if _, retired := t.retiredIDs[id]; announced && !retired {
		if t.entries == nil {
			t.entries = map[string]toolsInFlightEntry{}
		}
		t.entries[id] = toolsInFlightEntry{owner: owner, title: title, status: *status, startedAtMs: startedAtMs}
	}
}

func (t *ToolsInFlight) TransferOwner(from ForegroundOwner, to ForegroundOwner) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, entry := range t.entries {
		if entry.owner == from {
			entry.owner = to
			t.entries[id] = entry
		}
	}
}

func (t *ToolsInFlight) RetireOwner(owner ForegroundOwner) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for id, entry := range t.entries {
		if entry.owner == owner {
			if t.retiredIDs == nil {
				t.retiredIDs = map[string]struct{}{}
			}
			t.retiredIDs[id] = struct{}{}
			delete(t.entries, id)
		}
	}
}

func (t *ToolsInFlight) RetireTerminal(terminalID string) {
	t.RetireOwner(ForegroundOwnerHostedTerminal{Value: terminalID})
}

// Snapshot returns every open call, oldest first, so the first is the one
// whose age bounds the turn.
func (t *ToolsInFlight) Snapshot() []InFlightToolCall {
	t.mu.Lock()
	defer t.mu.Unlock()
	calls := make([]InFlightToolCall, 0, len(t.entries))
	for toolCallID, entry := range t.entries {
		var title *string
		if entry.title != nil {
			copied := *entry.title
			title = &copied
		}
		calls = append(calls, InFlightToolCall{
			ToolCallID:  toolCallID,
			Title:       title,
			Status:      entry.status,
			StartedAtMs: entry.startedAtMs,
		})
	}
	slices.SortFunc(calls, func(left, right InFlightToolCall) int {
		if order := cmp.Compare(left.StartedAtMs, right.StartedAtMs); order != 0 {
			return order
		}
		return strings.Compare(left.ToolCallID, right.ToolCallID)
	})
	return calls
}

func (t *ToolsInFlight) IsEmpty() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries) == 0
}

func (t *ToolsInFlight) IsRetired(toolCallID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, retired := t.retiredIDs[toolCallID]
	return retired
}

// Clear starts an empty generation when the harness connection is retired.
func (t *ToolsInFlight) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.entries = nil
	t.retiredIDs = nil
}
