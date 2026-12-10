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
	// nativeRunning are the native child sessions (a Codex spawn_agent
	// thread, a Claude Task agent) currently running, by session ID. They
	// live here, apart from entries, only so quiet can hear them: a
	// running child can start a tool at any moment, and one the parent
	// spawned keeps running tools after the parent's calls finish, so
	// its lingering commands must not read as quiet-held. No other reader
	// sees them — Snapshot, IsEmpty, IsRetired and the owner transfers
	// below behave exactly as if they were not recorded.
	nativeRunning map[string]struct{}
	// lastFinishedMs is when the last tool call was recorded finished (or
	// retired with the calls it held), in epoch milliseconds; 0 while no
	// finish has been recorded in this generation. The work-facts scan
	// reads it to tell processes no tool call was running to start — the
	// harness's own — from the agent's commands: one owner of in-flight
	// tools serves both questions, so they cannot disagree.
	lastFinishedMs int64
}

func (t *ToolsInFlight) ObserveForOwner(update *schema.SessionUpdate, startedAtMs int64, owner ForegroundOwner) {
	t.ObserveForOwnerRecorded(update, startedAtMs, startedAtMs, owner)
}

// ObserveForOwnerRecorded is ObserveForOwner with the instant the update
// was recorded kept apart from the start it reports. A finishing update's
// recorded instant is when tool activity went quiet, even when the step
// the call belonged to began long before.
func (t *ToolsInFlight) ObserveForOwnerRecorded(update *schema.SessionUpdate, startedAtMs, recordedAtMs int64, owner ForegroundOwner) {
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
			t.lastFinishedMs = recordedAtMs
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
	retired := false
	for id, entry := range t.entries {
		if entry.owner == owner {
			if t.retiredIDs == nil {
				t.retiredIDs = map[string]struct{}{}
			}
			t.retiredIDs[id] = struct{}{}
			delete(t.entries, id)
			retired = true
		}
	}
	if retired {
		// The calls this owner held went quiet at the boundary that
		// retired them, even though none reported a finishing status.
		if now := EpochMillis(); now > t.lastFinishedMs {
			t.lastFinishedMs = now
		}
	}
}

func (t *ToolsInFlight) RetireTerminal(terminalID string) {
	t.RetireOwner(ForegroundOwnerHostedTerminal{Value: terminalID})
}

// SetNativeAgentRunning records whether one native child session (a
// Codex spawn_agent thread, a Claude Task agent, published by the bridge
// as its own ACP session) is running. Only quiet hears it, and only
// while it runs: a running child can start a tool at any moment, so its
// calls — announced or still in transit — cannot prove quiet. Ending
// stamps the quiet moment at recordedAtMs, like a call's finish.
func (t *ToolsInFlight) SetNativeAgentRunning(sessionID string, running bool, recordedAtMs int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if running {
		if t.nativeRunning == nil {
			t.nativeRunning = map[string]struct{}{}
		}
		t.nativeRunning[sessionID] = struct{}{}
		return
	}
	delete(t.nativeRunning, sessionID)
	t.lastFinishedMs = recordedAtMs
}

// ClearNativeAgents ends every running native child session at once (a
// replay begins, or the connection disconnects), stamping the quiet
// moment at recordedAtMs when any child was running.
func (t *ToolsInFlight) ClearNativeAgents(recordedAtMs int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.nativeRunning) == 0 {
		return
	}
	clear(t.nativeRunning)
	t.lastFinishedMs = recordedAtMs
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

// QuietSinceMs is when tool activity last went quiet: the recorded finish
// of the last tool call, or the end of the last native child session, in
// epoch milliseconds (0 when none was recorded in this generation), and
// whether nothing is in flight in any thread this owner tracks — no open
// call in entries and no native child running. This is the one reader
// that hears native children. While anything is in flight quiet is
// unknown and a reader must not guess it; before the first finish the
// caller may still know a floor (harness readiness) that no recorded
// finish predates.
func (t *ToolsInFlight) QuietSinceMs() (int64, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) > 0 || len(t.nativeRunning) > 0 {
		return t.lastFinishedMs, false
	}
	return t.lastFinishedMs, true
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
	t.nativeRunning = nil
	// A finish from the retired connection says nothing about the next
	// one's tools: quiet is unknown again until it records one.
	t.lastFinishedMs = 0
}
