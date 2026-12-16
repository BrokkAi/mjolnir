// Port of mj-core/src/activity.rs.

// The one answer to "is this session working, idle, or stalled".
//
// Every part of Mjolnir used to decide this for itself: the worker's idle
// clock, the dashboard's activity column, the checkpoint gate, the
// restart-readiness wait, the viewer's `chat_phase`, and the turn stall
// watchdog. They read overlapping subsets of the same facts and disagreed,
// and every bug in this area was one of them contradicting another.
//
// So there is one set of facts (ActivityFacts), one classifier (Classify),
// and one place each separate question is answered:
//
//   - What is the session doing? Classify returns an ActivityState.
//   - Does it still own work that killing the worker would destroy?
//     HasWorkInFlight.
//   - May a controller suspend or replace this worker? IdleFor.
//   - May a routine checkpoint start now? RoutineCheckpointWait.
//   - Would provider-owned work make a checkpoint cut wrong?
//     CheckpointBlocker, which is part of the answer above and is also
//     asked alone while a barrier is held.
//   - Has the turn stopped responding? StallVerdictOf.
//
// The worker produces the facts and publishes both them and the classified
// state. Nothing else re-derives an answer; a consumer that only has the
// state asks the state, and a consumer that has the facts asks the function.

package core

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ActivityFacts is every fact that bears on whether a session is working.
//
// Built by the worker from its relay, and by the daemon from the operational
// state a worker sent. Counts and timestamps rather than whole collections,
// so building it on a render path is cheap and so this module does not have
// to know the shape of anything it does not decide with.
//
// The zero value is a session with nothing happening, except that Execution
// must be set: RelayExecutionState deliberately has no default of its own —
// defaulting a wire enum to `Idle` is the mistake that made a running turn
// report itself as finished — so use DefaultActivityFacts.
type ActivityFacts struct {
	// Execution is the durable execution flag folded from the event journal.
	Execution RelayExecutionState `json:"execution"`
	// PromptStartedAtMs is when the prompt in flight started, while one is in flight.
	PromptStartedAtMs *int64 `json:"prompt_started_at_ms"`
	// HarnessTurnStartedAtMs is when the turn the harness started on its own
	// began, while it is open.
	HarnessTurnStartedAtMs *int64 `json:"harness_turn_started_at_ms"`
	// TurnStartedAtMs is the start of the latest turn, retained until its
	// background work settles.
	TurnStartedAtMs *int64 `json:"turn_started_at_ms"`
	// QueuedCommands is the commands accepted and waiting behind the one in flight.
	QueuedCommands int `json:"queued_commands"`
	// SteeringSettling is whether a steering request is still settling.
	SteeringSettling bool `json:"steering_settling"`
	// ToolsInFlight is the tool calls the agent has open, oldest first.
	ToolsInFlight []InFlightToolCall `json:"tools_in_flight"`
	// BackgroundStartedAtMs is the oldest start among background commands
	// and user shells.
	BackgroundStartedAtMs *int64 `json:"background_started_at_ms"`
	BackgroundCommands    int    `json:"background_commands"`
	// AntigravityTaskStartedAtMs is the oldest live task reported by
	// Antigravity's native task tracker.
	AntigravityTaskStartedAtMs *int64 `json:"antigravity_task_started_at_ms,omitempty"`
	ExpectedContinuation       *int64 `json:"expected_continuation"`
	// InferredIdleSinceMs is a generation-checked Jev inference; does not
	// discharge owned work.
	InferredIdleSinceMs  *int64 `json:"inferred_idle_since_ms"`
	ActiveUserShells     int    `json:"active_user_shells"`
	ActiveAgentTerminals int    `json:"active_agent_terminals"`
	GoalActive           bool   `json:"goal_active"`
	GoalRunning          bool   `json:"goal_running"`
	GoalPendingResume    bool   `json:"goal_pending_resume"`
	GoalDecision         bool   `json:"goal_decision"`
	GoalSynchronized     bool   `json:"goal_synchronized"`
	// BackgroundWorkKnown says whether the provider's task inventory is
	// synchronized. Omitted when the worker does not track native background
	// work for this harness.
	BackgroundWorkKnown *bool `json:"background_work_known"`
	// AcpReady says whether the worker has finished opening its ACP session.
	// A worker too old to report it leaves this empty and is treated as ready.
	AcpReady *bool `json:"acp_ready"`
	// CheckpointOnly: this process serves recovered state without running a harness.
	CheckpointOnly bool `json:"checkpoint_only"`
	// CheckpointBarrier: a checkpoint barrier is waiting to capture.
	CheckpointBarrier bool `json:"checkpoint_barrier"`
	// CapacityRetryArmed: the worker has armed a capacity retry: it will
	// submit a prompt of its own when the wait is up, so the session is not
	// finished with its work.
	CapacityRetryArmed bool `json:"capacity_retry_armed"`
	// LastAcpActivityAtMs is when anything at all last arrived over ACP.
	LastAcpActivityAtMs *int64 `json:"last_acp_activity_at_ms"`
	// CurrentStepStartedAtMs is when the step the agent is on began, while a
	// step is in flight.
	CurrentStepStartedAtMs *int64 `json:"current_step_started_at_ms"`
	// IdleSinceMs is the start of the current observed idle period, when the
	// relay knows it.
	IdleSinceMs *int64 `json:"idle_since_ms"`
	// TaskSettledAtMs is when a background task the harness will follow up on
	// last settled, while no turn has opened since. Claude Code answers every
	// settled background command with a task-notification turn of its own;
	// for ImminentTurnWindowMs after the settle the session is treated as
	// having a turn in flight, because the process facts lag the queue by a
	// second or so and that second is when a worker upgrade killed a turn.
	TaskSettledAtMs *int64 `json:"task_settled_at_ms,omitempty"`
	// BackgroundNeeded is Jev's confident judgment of whether anyone still
	// depends on the background commands and agent terminals the session
	// holds. false lets a `sleep infinity` stop counting as work; nil and
	// true leave today's rule in force. Process-local, never restored.
	BackgroundNeeded *bool `json:"background_needed,omitempty"`
}

// MarshalJSON writes a nil ToolsInFlight as an empty list, as serde writes a
// Vec.
func (f ActivityFacts) MarshalJSON() ([]byte, error) {
	type plain ActivityFacts
	if f.ToolsInFlight == nil {
		f.ToolsInFlight = []InFlightToolCall{}
	}
	return agentMarshalJSON(plain(f))
}

// UnmarshalJSON requires the fields serde requires: every one that is not an
// Option.
func (f *ActivityFacts) UnmarshalJSON(data []byte) error {
	if err := agentRequireFields(data, "execution", "queued_commands", "tools_in_flight",
		"background_commands", "active_user_shells", "active_agent_terminals", "goal_active",
		"goal_running", "goal_pending_resume", "goal_decision", "goal_synchronized",
		"checkpoint_only", "checkpoint_barrier", "capacity_retry_armed"); err != nil {
		return err
	}
	type plain ActivityFacts
	var decoded plain
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*f = ActivityFacts(decoded)
	return nil
}

// DefaultActivityFacts is a session with nothing happening. The only place
// the Idle execution default is chosen, for tests and for building facts
// field by field.
func DefaultActivityFacts() ActivityFacts {
	return ActivityFacts{Execution: RelayExecutionStateIdle, ToolsInFlight: []InFlightToolCall{}}
}

// ImminentTurnWindowMs is how long after a background task settles the
// session counts as having a turn about to start. The observed gap between
// the settle and the harness turn is one to three seconds; the window is
// generous because a missed turn costs a person a restart and a bounded wait
// costs nothing.
const ImminentTurnWindowMs int64 = 60_000

// TurnImminent reports whether a settled background task means a harness
// turn is about to open.
func TurnImminent(facts *ActivityFacts, nowMs int64) bool {
	if facts.PromptStartedAtMs != nil || facts.HarnessTurnStartedAtMs != nil || facts.TaskSettledAtMs == nil {
		return false
	}
	age := SaturatingSubInt64(nowMs, *facts.TaskSettledAtMs)
	return age >= 0 && age <= ImminentTurnWindowMs
}

// ActivityStateKind names an ActivityState variant; the values are the wire
// tags.
type ActivityStateKind string

const (
	// ActivityStateUnknown: nobody can currently see the worker, so this is
	// the last thing that was known about it. Never idle: a turn that
	// outlives a daemon restart must not be reported as finished.
	ActivityStateUnknown ActivityStateKind = "unknown"
	ActivityStateClosed  ActivityStateKind = "closed"
	ActivityStateClosing ActivityStateKind = "closing"
	// ActivityStateTurn: a turn is in flight: a prompt Mjolnir sent, or one
	// the harness started.
	ActivityStateTurn ActivityStateKind = "turn"
	// ActivityStateTool: no turn boundary is open, but a tool call is
	// running. Harnesses that mark no turn of their own are visible only
	// this way.
	ActivityStateTool ActivityStateKind = "tool"
	// ActivityStateBackground: only work the agent left running behind it.
	ActivityStateBackground ActivityStateKind = "background"
	// ActivityStateExpecting: the completed reply says unseen background
	// work will resume the agent. This inference owns no work and never
	// blocks worker replacement.
	ActivityStateExpecting ActivityStateKind = "expecting"
	// ActivityStateGoal: a native goal is active; durable intent alone is not
	// work in flight.
	ActivityStateGoal ActivityStateKind = "goal"
	// ActivityStateCheckingQuota: the daemon is checking or waiting on a
	// provider quota recovery. The wire value predates the rename and stays
	// for older readers and writers.
	ActivityStateCheckingQuota ActivityStateKind = "checking-continuation"
	// ActivityStateRetry: the worker is waiting to resubmit a prompt the
	// provider refused for capacity. Nothing is computing, but the session
	// is not finished.
	ActivityStateRetry ActivityStateKind = "retry"
	ActivityStateIdle  ActivityStateKind = "idle"
	// ActivityStateUnrecognized is a state this build does not know. See the
	// type documentation.
	ActivityStateUnrecognized ActivityStateKind = "unrecognized"
)

// ActivityState is what a session is doing, at the granularity every part of
// Mjolnir agrees on.
//
// Serialized internally tagged by "state" so it can be published inside the
// operational state a worker sends. ActivityStateUnrecognized is the
// forward-compatibility landing place: a reader too old to know a variant a
// newer worker sends deserializes it here rather than failing, which would
// drop the whole snapshot. It is deliberately the cautious answer — never
// idle, always work in flight — because the alternative is presenting a
// working session as finished, which is the failure this module exists to
// prevent.
//
// One struct with a kind: each field belongs to the variants named on it.
// The zero value is not valid; the Rust default is Idle with no since.
type ActivityState struct {
	Kind ActivityStateKind
	// LastKnown: Unknown (required).
	LastKnown *ActivityState
	// SinceMs: Unknown, Idle (optional); Expecting (required).
	SinceMs *int64
	// StartedAtMs: Turn, Background (optional); Tool (required).
	StartedAtMs *int64
	// LastActivityAtMs: Turn, Tool. When anything last arrived from the
	// harness over ACP. A reader subtracts it from the current time to get
	// the silence age, which is the only evidence there is that a running
	// turn may have stopped making progress. Silence during a tool call is
	// ordinary: a long build sends no protocol traffic at all. Older workers
	// do not report it.
	LastActivityAtMs *int64
	// ToolCallID: Tool (required).
	ToolCallID string
}

// DefaultActivityState is Idle with no known start.
func DefaultActivityState() ActivityState {
	return ActivityState{Kind: ActivityStateIdle}
}

func (s ActivityState) MarshalJSON() ([]byte, error) {
	switch s.Kind {
	case ActivityStateUnknown:
		if s.LastKnown == nil {
			return nil, fmt.Errorf("unknown activity state has no last known state")
		}
		return agentTaggedJSON("state", string(s.Kind), struct {
			LastKnown *ActivityState `json:"last_known"`
			SinceMs   *int64         `json:"since_ms,omitempty"`
		}{s.LastKnown, s.SinceMs})
	case ActivityStateTurn:
		return agentTaggedJSON("state", string(s.Kind), struct {
			StartedAtMs      *int64 `json:"started_at_ms,omitempty"`
			LastActivityAtMs *int64 `json:"last_activity_at_ms,omitempty"`
		}{s.StartedAtMs, s.LastActivityAtMs})
	case ActivityStateTool:
		if s.StartedAtMs == nil {
			return nil, fmt.Errorf("tool activity state has no start")
		}
		return agentTaggedJSON("state", string(s.Kind), struct {
			ToolCallID       string `json:"tool_call_id"`
			StartedAtMs      int64  `json:"started_at_ms"`
			LastActivityAtMs *int64 `json:"last_activity_at_ms,omitempty"`
		}{s.ToolCallID, *s.StartedAtMs, s.LastActivityAtMs})
	case ActivityStateBackground:
		return agentTaggedJSON("state", string(s.Kind), struct {
			StartedAtMs *int64 `json:"started_at_ms,omitempty"`
		}{s.StartedAtMs})
	case ActivityStateExpecting:
		if s.SinceMs == nil {
			return nil, fmt.Errorf("expecting activity state has no since")
		}
		return agentTaggedJSON("state", string(s.Kind), struct {
			SinceMs int64 `json:"since_ms"`
		}{*s.SinceMs})
	case ActivityStateIdle:
		return agentTaggedJSON("state", string(s.Kind), struct {
			SinceMs *int64 `json:"since_ms,omitempty"`
		}{s.SinceMs})
	case ActivityStateClosed, ActivityStateClosing, ActivityStateGoal,
		ActivityStateCheckingQuota, ActivityStateRetry, ActivityStateUnrecognized:
		return agentTaggedJSON("state", string(s.Kind), nil)
	}
	return nil, fmt.Errorf("unknown activity state kind %q", s.Kind)
}

func (s *ActivityState) UnmarshalJSON(data []byte) error {
	tag, err := agentTagOf(data, "state")
	if err != nil {
		return err
	}
	var fields struct {
		LastKnown        *ActivityState `json:"last_known"`
		SinceMs          *int64         `json:"since_ms"`
		StartedAtMs      *int64         `json:"started_at_ms"`
		LastActivityAtMs *int64         `json:"last_activity_at_ms"`
		ToolCallID       *string        `json:"tool_call_id"`
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	kind := ActivityStateKind(tag)
	missing := func(name string) error { return fmt.Errorf("missing field `%s`", name) }
	switch kind {
	case ActivityStateUnknown:
		if fields.LastKnown == nil {
			return missing("last_known")
		}
		*s = ActivityState{Kind: kind, LastKnown: fields.LastKnown, SinceMs: fields.SinceMs}
	case ActivityStateTurn:
		*s = ActivityState{Kind: kind, StartedAtMs: fields.StartedAtMs, LastActivityAtMs: fields.LastActivityAtMs}
	case ActivityStateTool:
		if fields.ToolCallID == nil {
			return missing("tool_call_id")
		}
		if fields.StartedAtMs == nil {
			return missing("started_at_ms")
		}
		*s = ActivityState{Kind: kind, ToolCallID: *fields.ToolCallID, StartedAtMs: fields.StartedAtMs, LastActivityAtMs: fields.LastActivityAtMs}
	case ActivityStateBackground:
		*s = ActivityState{Kind: kind, StartedAtMs: fields.StartedAtMs}
	case ActivityStateExpecting:
		if fields.SinceMs == nil {
			return missing("since_ms")
		}
		*s = ActivityState{Kind: kind, SinceMs: fields.SinceMs}
	case ActivityStateIdle:
		*s = ActivityState{Kind: kind, SinceMs: fields.SinceMs}
	case ActivityStateClosed, ActivityStateClosing, ActivityStateGoal,
		ActivityStateCheckingQuota, ActivityStateRetry:
		*s = ActivityState{Kind: kind}
	default:
		*s = ActivityState{Kind: ActivityStateUnrecognized}
	}
	return nil
}

// IsIdle: the agent is idle, either observed or inferred after a completed
// reply. Recorded background tasks may remain; lifecycle callers must use
// the facts.
//
// An unknown or unrecognized state is never idle. Missing knowledge must not
// be presented as confirmed idleness.
func (s *ActivityState) IsIdle() bool {
	return s.Kind == ActivityStateIdle
}

// IsWorking: the agent is computing right now, as opposed to holding work
// that is merely not finished.
func (s *ActivityState) IsWorking() bool {
	return s.IsComputing(false, false)
}

// IsComputing reports whether work can make progress while the foreground
// waits for input.
func (s *ActivityState) IsComputing(waitingForInput, hasBackground bool) bool {
	switch s.Kind {
	case ActivityStateTurn, ActivityStateTool, ActivityStateUnrecognized:
		return !waitingForInput || hasBackground
	case ActivityStateBackground, ActivityStateClosing:
		return true
	case ActivityStateUnknown:
		return s.LastKnown.IsComputing(waitingForInput, hasBackground)
	case ActivityStateExpecting, ActivityStateIdle, ActivityStateGoal,
		ActivityStateCheckingQuota, ActivityStateRetry, ActivityStateClosed:
		return false
	}
	panic(fmt.Sprintf("unclassified activity state %v", s.Kind))
}

// HasWorkInFlight reports whether this state alone means the session still
// owns work.
//
// Callers that hold the facts should ask the HasWorkInFlight function
// instead, which also covers queued commands, open terminals and
// unsynchronized provider state. This is for a caller that has only a state.
//
// Unknown always counts, whatever was last known. A session nobody can see
// may have started a turn since, so replacing its worker or taking a
// checkpoint cut against it could destroy work. This does not block
// recovering a worker that is truly gone: that session reports Closed, not
// Unknown, because WhileDisconnected keeps the two apart.
func (s *ActivityState) HasWorkInFlight() bool {
	switch s.Kind {
	case ActivityStateExpecting, ActivityStateIdle, ActivityStateGoal, ActivityStateClosed:
		return false
	default:
		return true
	}
}

// ChatPhase is the four-valued phase the viewer and the API have always
// reported.
//
// An unknown state answers with what was last known, which is the whole
// point: a turn that spans a daemon restart keeps reporting Running instead
// of falling back to the default value of an enum.
func (s *ActivityState) ChatPhase() RelayExecutionState {
	switch s.Kind {
	case ActivityStateClosed:
		return RelayExecutionStateClosed
	case ActivityStateClosing:
		return RelayExecutionStateClosing
	case ActivityStateTurn, ActivityStateTool, ActivityStateUnrecognized:
		return RelayExecutionStateRunning
	case ActivityStateUnknown:
		return s.LastKnown.ChatPhase()
	case ActivityStateExpecting, ActivityStateBackground, ActivityStateGoal,
		ActivityStateCheckingQuota, ActivityStateRetry, ActivityStateIdle:
		return RelayExecutionStateIdle
	}
	panic(fmt.Sprintf("unclassified activity state %v", s.Kind))
}

// LastKnownState is the last state actually observed, looking through
// Unknown. (Rust: `last_known`; the name is taken by the field.)
func (s *ActivityState) LastKnownState() *ActivityState {
	if s.Kind == ActivityStateUnknown {
		return s.LastKnown.LastKnownState()
	}
	return s
}

// LastActivityAt is when the harness last sent anything, while work is in
// flight. (Rust: `last_activity_at_ms`; the name is taken by the field.)
//
// Only a Turn or a Tool carries this: silence means nothing about a session
// that is not running anything. An Unknown state answers with what was last
// known, so a session the daemon cannot see still reports the last activity
// it saw rather than pretending there was none.
func (s *ActivityState) LastActivityAt() *int64 {
	switch s.Kind {
	case ActivityStateTurn, ActivityStateTool:
		return s.LastActivityAtMs
	case ActivityStateUnknown:
		return s.LastKnown.LastActivityAt()
	default:
		return nil
	}
}

// SilentForMs is how long the harness has been silent while work is in
// flight.
//
// This is a fact, not a verdict. Mjolnir does not decide from it that a turn
// is dead — silence during a long build is ordinary, and guessing wrong
// destroys real work (#1020). It is published so a person or an orchestrator
// can see "running, nothing for eleven minutes" and choose what to do, and so
// the opt-in watchdog has one place to read it from.
//
// false when nothing is running, when the worker is too old to report the
// timestamp, or when the timestamp is in the future.
func (s *ActivityState) SilentForMs(nowMs int64) (uint64, bool) {
	last := s.LastActivityAt()
	if last == nil || nowMs < *last {
		return 0, false
	}
	return uint64(nowMs - *last), true
}

// SilentForMs is how long the harness has been silent, from the facts rather
// than a state.
//
// The same answer as ActivityState.SilentForMs, for a caller that holds
// ActivityFacts. There is one rule and it lives here: silence is only
// meaningful while something is in flight.
func SilentForMs(facts *ActivityFacts, nowMs int64) (uint64, bool) {
	state := Classify(facts)
	return state.SilentForMs(nowMs)
}

// DescribeDuration says how long something took, in the coarsest unit that
// still tells the truth.
//
// A bound shortened for a test trips in seconds, and reporting that as
// "about 1 minute" makes the message read like a bug in itself.
func DescribeDuration(millis uint64) string { //l10n:ignore English for the worker's notices and the text the agent is told
	seconds := millis / 1_000
	if seconds < 90 {
		return Counted(seconds, "second", "seconds")
	}
	return "about " + Counted(seconds/60, "minute", "minutes")
}

// SilenceWorthReporting: below this, silence is ordinary and saying so is
// noise rather than news.
//
// Every surface uses the same threshold so a turn does not read as quiet in
// one place and ordinary in another.
const SilenceWorthReporting = 60 * time.Second

// SilenceNote is the one phrase every surface uses for a running turn that
// has gone quiet.
//
// false when nothing is running, when the worker is too old to report the
// ACP clock, or when the session has been quiet for less than
// SilenceWorthReporting. This is a report, not a verdict: a turn waiting on
// a long build is silent and perfectly healthy.
func SilenceNote(state *ActivityState, nowMs int64) (string, bool) {
	silentMs, ok := state.SilentForMs(nowMs)
	if !ok || silentMs < uint64(SilenceWorthReporting.Milliseconds()) {
		return "", false
	}
	return "no harness activity for " + DescribeDuration(silentMs), true
}

// Classify says what a session is doing, from everything known about it.
//
// Pure: the same facts always give the same state, with no clock and no I/O,
// so the transitions can be driven directly from a test.
func Classify(facts *ActivityFacts) ActivityState {
	switch facts.Execution {
	case RelayExecutionStateClosed:
		return ActivityState{Kind: ActivityStateClosed}
	case RelayExecutionStateClosing:
		return ActivityState{Kind: ActivityStateClosing}
	case RelayExecutionStateIdle, RelayExecutionStateRunning:
	}
	turnStartedAtMs := facts.PromptStartedAtMs
	if turnStartedAtMs == nil {
		turnStartedAtMs = facts.HarnessTurnStartedAtMs
	}
	if turnStartedAtMs == nil {
		turnStartedAtMs = facts.TurnStartedAtMs
	}
	// A bare `Running` flag is not on its own evidence of a turn: the durable
	// projection can lag behind a turn that has already ended, and presenting
	// a stale flag as live work is how a finished session came to look busy.
	// Something live has to corroborate it — a prompt, a turn the harness
	// opened, a step in flight, or a native goal actually running.
	runningIsCorroborated := facts.Execution == RelayExecutionStateRunning &&
		(facts.CurrentStepStartedAtMs != nil || facts.GoalRunning)
	if facts.PromptStartedAtMs != nil || facts.HarnessTurnStartedAtMs != nil {
		return ActivityState{Kind: ActivityStateTurn, StartedAtMs: turnStartedAtMs, LastActivityAtMs: facts.LastAcpActivityAtMs}
	}
	// A harness that marks no turn of their own is visible only through the
	// tool calls it has open, so those are a state in their own right, and a
	// named tool is a better answer than an unnamed turn.
	if len(facts.ToolsInFlight) > 0 {
		tool := facts.ToolsInFlight[0]
		startedAtMs := tool.StartedAtMs
		return ActivityState{
			Kind:             ActivityStateTool,
			ToolCallID:       tool.ToolCallID,
			StartedAtMs:      &startedAtMs,
			LastActivityAtMs: facts.LastAcpActivityAtMs,
		}
	}
	if facts.GoalRunning || runningIsCorroborated {
		return ActivityState{Kind: ActivityStateTurn, StartedAtMs: turnStartedAtMs, LastActivityAtMs: facts.LastAcpActivityAtMs}
	}
	// A verdict about leftover processes cannot settle a native task.
	if facts.AntigravityTaskStartedAtMs != nil {
		startedAtMs := *facts.AntigravityTaskStartedAtMs
		return ActivityState{Kind: ActivityStateBackground, StartedAtMs: &startedAtMs}
	}
	if facts.InferredIdleSinceMs != nil &&
		facts.ActiveUserShells == 0 &&
		facts.QueuedCommands == 0 &&
		!facts.GoalActive &&
		!facts.GoalRunning &&
		!facts.CapacityRetryArmed {
		sinceMs := *facts.InferredIdleSinceMs
		return ActivityState{Kind: ActivityStateIdle, SinceMs: &sinceMs}
	}
	backgroundUnneeded := facts.BackgroundNeeded != nil && !*facts.BackgroundNeeded
	if (facts.BackgroundCommands > 0 && !backgroundUnneeded) || facts.ActiveUserShells > 0 {
		return ActivityState{Kind: ActivityStateBackground, StartedAtMs: facts.BackgroundStartedAtMs}
	}
	if facts.ExpectedContinuation != nil {
		sinceMs := *facts.ExpectedContinuation
		return ActivityState{Kind: ActivityStateExpecting, SinceMs: &sinceMs}
	}
	if facts.GoalActive {
		return ActivityState{Kind: ActivityStateGoal}
	}
	if facts.CapacityRetryArmed {
		return ActivityState{Kind: ActivityStateRetry}
	}
	return ActivityState{Kind: ActivityStateIdle, SinceMs: facts.IdleSinceMs}
}

// HasWorkInFlight reports whether anything the worker owns would be
// destroyed by killing it now.
//
// This is the superset: on top of whatever the session is doing, it counts
// the work that is accepted but not started (queued commands), the terminals
// and shells the agent opened, a goal decision waiting to be applied, and
// provider state that is not known to be settled. The durable execution flag
// alone is not enough — a stale projection can report Idle while a turn the
// harness started, or a tool it is still running, is live — which is why
// this reads the classified state rather than that flag.
func HasWorkInFlight(facts *ActivityFacts) bool {
	return QuietAt(facts, EpochMillis()).WorkInFlight()
}

// HasWorkInFlightAt is HasWorkInFlight at a given time, for callers and
// tests that hold a clock.
func HasWorkInFlightAt(facts *ActivityFacts, nowMs int64) bool {
	return QuietAt(facts, nowMs).WorkInFlight()
}

// QuietKind names a Quiet variant.
type QuietKind int

const (
	QuietYes QuietKind = iota
	// QuietBarrier: nothing is running, but a checkpoint barrier is held;
	// stopping the worker would lose nothing, replacing it must still wait.
	QuietBarrier
	QuietNo
)

// Quiet says whether the worker may be stopped without losing anything, or
// why not.
//
// The three layers, in order: facts about turns that no judgment may
// override; Jev's judgment about leftover processes, which can only make a
// session quieter; and the process-fact rule that applies when Jev has said
// nothing. See `.agents/docs/jev.md`, "Quiet".
type Quiet struct {
	Kind QuietKind
	// NoReason is the reason for QuietNo.
	NoReason QuietReason
}

func (q Quiet) IsYes() bool {
	return q.Kind == QuietYes
}

func (q Quiet) WorkInFlight() bool {
	return q.Kind == QuietNo
}

// Reason is the reason, for a log line.
func (q Quiet) Reason() string {
	switch q.Kind {
	case QuietYes:
		return "quiet"
	case QuietBarrier:
		return "checkpoint barrier held"
	case QuietNo:
		return string(q.NoReason)
	}
	panic(fmt.Sprintf("unclassified quiet kind %v", q.Kind))
}

// QuietReason identifies the work still in flight. Keep the common quiet
// check allocation-free and build the detailed refusal only for admission.
type QuietReason string

const (
	quietTurn            QuietReason = "turn in flight"
	quietExecution       QuietReason = "execution flag is not idle"
	quietQueued          QuietReason = "queued command"
	quietProviderUnknown QuietReason = "provider background state unknown"
	quietUserShell       QuietReason = "user shell open"
	quietBackground      QuietReason = "background work"
)

func QuietAt(facts *ActivityFacts, nowMs int64) Quiet {
	no := func(reason QuietReason) Quiet { return Quiet{Kind: QuietNo, NoReason: reason} }
	if facts.Execution == RelayExecutionStateClosed {
		return Quiet{Kind: QuietYes}
	}
	// Layer 1: observed turn facts. Jev never overrides these.
	state := Classify(facts)
	if state.Kind == ActivityStateTurn {
		return no(quietTurn)
	}
	if state.Kind == ActivityStateTool {
		return no("tool call in flight")
	}
	if TurnImminent(facts, nowMs) {
		return no("background task settled; its notification turn is about to start")
	}
	if facts.Execution != RelayExecutionStateIdle {
		return no(quietExecution)
	}
	if facts.QueuedCommands > 0 {
		return no(quietQueued)
	}
	if facts.GoalRunning || facts.GoalPendingResume || facts.GoalDecision {
		return no("goal owns the session")
	}
	if facts.AcpReady != nil && !*facts.AcpReady {
		return no("harness session still opening")
	}
	if facts.CapacityRetryArmed || state.Kind == ActivityStateRetry {
		return no("provider retry armed")
	}
	if facts.ActiveUserShells > 0 {
		return no(quietUserShell)
	}
	// Only the provider can settle work it owns. For leftover processes we
	// also take Jev's judgment into account.
	if state.Kind == ActivityStateBackground ||
		((facts.BackgroundNeeded == nil || *facts.BackgroundNeeded) &&
			(facts.BackgroundCommands > 0 || facts.ActiveAgentTerminals > 0)) {
		return no(quietBackground)
	}
	if state.HasWorkInFlight() {
		return no("session state is not idle")
	}
	// A scan can settle an unknown inventory. Report any work that
	// independently prevents admission before suggesting a refresh.
	if facts.BackgroundWorkKnown != nil && !*facts.BackgroundWorkKnown {
		return no(quietProviderUnknown)
	}
	if facts.CheckpointBarrier {
		return Quiet{Kind: QuietBarrier}
	}
	return Quiet{Kind: QuietYes}
}

// CanSubmit reports whether a prompt could start now: no turn, tool, queued
// command, user shell, checkpoint barrier or goal question in the way.
//
// Background commands and agents do not block it; whether they will move the
// session on is DriverPresent's question.
func CanSubmit(facts *ActivityFacts) bool {
	return len(SubmitBlockers(facts)) == 0
}

// SubmitBlockers says what keeps CanSubmit false, one name per fact that is
// set, so a caller that declines to submit can say why. Empty exactly when a
// prompt could start.
func SubmitBlockers(facts *ActivityFacts) []string {
	checks := []struct {
		blocked bool
		name    string
	}{
		{facts.Execution != RelayExecutionStateIdle, "execution is not idle"},
		{facts.PromptStartedAtMs != nil, "a prompt is running"},
		{facts.HarnessTurnStartedAtMs != nil, "a turn the harness started is open"},
		{len(facts.ToolsInFlight) > 0, "a tool call is in flight"},
		{facts.QueuedCommands != 0, "commands are queued"},
		{facts.ActiveUserShells != 0, "a user shell is running"},
		{facts.CheckpointBarrier, "a checkpoint barrier is held"},
		{facts.CheckpointOnly, "the session is held for a checkpoint"},
		{facts.AcpReady != nil && !*facts.AcpReady, "the agent connection is not ready"},
		{facts.GoalPendingResume, "a goal resume is pending"},
		{facts.GoalDecision, "a goal decision is pending"},
	}
	blockers := []string{}
	for _, check := range checks {
		if check.blocked {
			blockers = append(blockers, check.name)
		}
	}
	return blockers
}

// DriverPresent reports whether something other than Mjolnir will move the
// session on: a turn, an active goal, an armed retry, or background work
// that Jev has not judged idle. A `sleep infinity` counts only until that
// judgment, unlike in HasWorkInFlight, which asks whether killing the worker
// loses work.
func DriverPresent(facts *ActivityFacts) bool {
	return DriverPresentAt(facts, EpochMillis())
}

// DriverPresentAt is the driver predicate at a caller-supplied instant.
func DriverPresentAt(facts *ActivityFacts, nowMs int64) bool {
	state := Classify(facts)
	return state.Kind == ActivityStateGoal ||
		state.HasWorkInFlight() ||
		TurnImminent(facts, nowMs)
}

// IsQuiet reports whether nothing at all is happening, including no
// checkpoint barrier.
//
// A held barrier is the one reason this refuses that is not itself work: a
// caller already holding a barrier asks HasWorkInFlight to learn whether
// anything *else* is running.
func IsQuiet(facts *ActivityFacts) bool {
	return QuietAt(facts, EpochMillis()).IsYes()
}

// SafeToReplace reports whether a controller may replace this worker without
// losing work.
//
// Older workers can appear quiet even when they cannot report native work.
func SafeToReplace(facts *ActivityFacts, harness HarnessKind) bool {
	return SafeToReplaceFor(facts, harness, WorkerReplacementOther)
}

// WorkerReplacement is why a worker is being replaced.
type WorkerReplacement int

const (
	WorkerReplacementAutomaticUpgrade WorkerReplacement = iota
	// WorkerReplacementOther is an explicit replacement or another operation
	// that needs idle admission.
	WorkerReplacementOther
	// WorkerReplacementIdlePark is the parking of a sub-agent that has gone
	// idle. It is decided as WorkerReplacementOther is, except that, like an
	// automatic upgrade, nobody asked for it (see Unrequested).
	WorkerReplacementIdlePark
)

// Unrequested reports whether nobody asked for the replacement: Mjolnir
// decided on it by itself. Such a replacement waits for work a person holds
// open that cannot be started again, a session terminal's shell.
func (r WorkerReplacement) Unrequested() bool {
	return r != WorkerReplacementOther
}

// IdleContext is what an idle verdict is asked for: which harness, which
// replacement, and what the caller already knows or tolerates. Every question
// of the form "may this worker be replaced, or held for a barrier?" is one
// IdleFor call with one of these.
type IdleContext struct {
	Harness     HarnessKind
	Replacement WorkerReplacement
	// QueuedPromptsTolerated: commands queued behind the caller's barrier
	// cannot start until it releases, so a caller that already holds the
	// barrier may tolerate them.
	QueuedPromptsTolerated bool
	// ToleratesHarnessBackground: an in-place managed-child Move may replace
	// harness-owned background work, which failing and parking would stop too.
	ToleratesHarnessBackground bool
	// BarrierIsOurs: the checkpoint barrier in the facts is the caller's own.
	BarrierIsOurs           bool
	IgnoreCheckpointBarrier bool
	// PreparationFailed is a terminal startup failure: this process never runs
	// a harness, so only independently running processes count. Set by the
	// relay state, which owns the fact.
	PreparationFailed bool
	// ActiveMonitors is the live monitors the worker owns. A monitor will
	// wake the session.
	ActiveMonitors int
	// ReviewerAdmissions is the private reviewer work the worker has
	// admitted.
	ReviewerAdmissions int
	MonitorDescription *string
	ReviewerWork       string
	BusyMailboxEvents  int

	// Suspend also protects queued work held by steering and operations
	// that would be abandoned when the environment is released.
	Suspend             bool
	SessionTerminalJobs int
	PendingBarrier      bool
	HarnessRestart      bool
	SessionSetup        bool
	KimiSettlements     bool

	// Observations supplied by RelayOperationalState.IdleFor.
	suspendTurn  string
	reviewOpen   bool
	nativeAgents int
}

// DashboardIdleState distinguishes unavailable observations from active work.
type DashboardIdleState int

const (
	DashboardIdleUnknown DashboardIdleState = iota
	DashboardIdleBusy
	DashboardIdleIdle
)

type DashboardIdleResult struct {
	State               DashboardIdleState
	AgentBusy           bool
	Blockers            []string
	TurnImminentUntilMs *int64
}

func NewDashboardIdleContext(harness HarnessKind) IdleContext {
	return IdleContext{Harness: harness, Replacement: WorkerReplacementOther, Suspend: true, IgnoreCheckpointBarrier: true}
}

// NewIdleContext is the strictest question: queued commands and any barrier
// count.
func NewIdleContext(harness HarnessKind, replacement WorkerReplacement) IdleContext {
	return IdleContext{Harness: harness, Replacement: replacement}
}

// HoldingBarrier is the context for a caller that holds the barrier the facts
// report.
func (c IdleContext) HoldingBarrier() IdleContext {
	c.BarrierIsOurs = true
	return c
}

// ToleratingQueuedPrompts is the context where commands queued behind the
// caller's barrier do not make the worker busy.
func (c IdleContext) ToleratingQueuedPrompts() IdleContext {
	c.QueuedPromptsTolerated = true
	return c
}

// ToleratingHarnessBackground is the context for an in-place managed-child
// Move, whose alternative is failing and stopping the same harness-owned work.
func (c IdleContext) ToleratingHarnessBackground() IdleContext {
	c.ToleratesHarnessBackground = true
	return c
}

// WithWorkerAdmissions is the context with what the worker itself knows beyond
// the facts: live monitors and admitted reviewer work.
func (c IdleContext) WithWorkerAdmissions(monitors, reviewers int) IdleContext {
	c.ActiveMonitors = monitors
	c.ReviewerAdmissions = reviewers
	return c
}

// WorkerAdmissionsBlock reports whether monitors or reviewer work alone rule
// the worker out, for a caller that confirms a barrier it already holds
// without asking again whether the session is idle.
func (c IdleContext) WorkerAdmissionsBlock() bool {
	return c.ActiveMonitors > 0 || c.ReviewerAdmissions > 0
}

// IdleVerdict holds the ordered reasons a worker cannot be stopped.
type IdleVerdict struct {
	blockers []SuspendBusyReason
}

func (v IdleVerdict) IsIdle() bool { return len(v.blockers) == 0 }

// FirstBlocker is the first reason the worker cannot be stopped.
func (v IdleVerdict) FirstBlocker() SuspendBusyReason {
	if v.IsIdle() {
		return nil
	}
	return v.blockers[0]
}

// Reasons returns diagnostic text for all blockers in decision order.
func (v IdleVerdict) Reasons() []string {
	reasons := make([]string, 0, len(v.blockers))
	for _, blocker := range v.blockers {
		reasons = append(reasons, blocker.String())
	}
	return reasons
}

// IdleFor decides whether the worker may be stopped or held for a barrier.
func IdleFor(facts *ActivityFacts, context *IdleContext, nowMs int64) IdleVerdict {
	adjusted := *facts
	if context.ToleratesHarnessBackground {
		adjusted.BackgroundCommands = 0
		adjusted.ActiveAgentTerminals = 0
		adjusted.AntigravityTaskStartedAtMs = nil
		adjusted.TaskSettledAtMs = nil
		adjusted.BackgroundWorkKnown = nil
	}
	if context.QueuedPromptsTolerated {
		adjusted.QueuedCommands = 0
	}
	if context.BarrierIsOurs || context.IgnoreCheckpointBarrier {
		adjusted.CheckpointBarrier = false
	}
	noHarness := context.Suspend && (context.PreparationFailed || facts.CheckpointOnly)
	if noHarness {
		adjusted.AcpReady = nil
		adjusted.BackgroundWorkKnown = nil
	}
	facts = &adjusted
	var verdict IdleVerdict
	add := func(reason SuspendBusyReason) { verdict.blockers = append(verdict.blockers, reason) }
	turn := func(text string) { add(SuspendBusyReasonRunningOrStartingTurn{Detail: &text}) }
	barrier := func(text string) { add(SuspendBusyReasonActiveCheckpointBarrier{Detail: &text}) }
	background := func(text string) { add(SuspendBusyReasonBackgroundTask{Detail: text}) }
	unknown := func(text string) { add(SuspendBusyReasonUnknownBackgroundWork{Detail: &text}) }
	if context.ActiveMonitors > 0 {
		add(SuspendBusyReasonLiveMonitor{Count: context.ActiveMonitors, Description: context.MonitorDescription})
	}
	if context.ReviewerAdmissions > 0 {
		detail := "reviewer work is admitted"
		if context.ReviewerWork != "" {
			detail = "reviewer work is running: " + context.ReviewerWork
		}
		add(SuspendBusyReasonReviewInProgress{Detail: &detail})
	}
	if context.Suspend {
		if context.reviewOpen {
			detail := "a review of this session's work is still open"
			add(SuspendBusyReasonReviewInProgress{Detail: &detail})
		}
		if context.PendingBarrier {
			barrier("another checkpoint of this session is waiting to start")
		}
		if context.suspendTurn != "" {
			turn(context.suspendTurn)
		}
		if context.HarnessRestart {
			turn("an in-place harness restart is in flight")
		}
		if context.SessionSetup {
			turn("session setup is running")
		}
		if context.KimiSettlements {
			turn("Kimi task settlements are pending")
		}
		if context.SessionTerminalJobs > 0 {
			background(fmt.Sprintf("%d command(s) running in the session terminal", context.SessionTerminalJobs))
		}
	}
	if context.nativeAgents > 0 && !context.ToleratesHarnessBackground && facts.Execution != RelayExecutionStateClosed {
		background(fmt.Sprintf("%d native agent(s)", context.nativeAgents))
	}
	if context.BusyMailboxEvents > 0 {
		count := context.BusyMailboxEvents
		detail := fmt.Sprintf("%d mailbox event(s) are awaiting delivery", count)
		add(SuspendBusyReasonUndeliveredMailbox{Count: count, Detail: &detail})
	}
	if context.PreparationFailed && !context.Suspend {
		if facts.CheckpointBarrier {
			barrier("a checkpoint barrier is held")
		}
		if facts.ActiveUserShells > 0 {
			background("a user shell is open")
		}
		if facts.ActiveAgentTerminals > 0 {
			background("an agent terminal is open")
		}
		if facts.BackgroundCommands > 0 {
			background("background commands are running")
		}
		if len(facts.ToolsInFlight) != 0 {
			turn("a tool call is in flight")
		}
		return verdict
	}
	quiet := QuietAt(facts, nowMs)
	// QuietAt reports work ahead of a held barrier. Admission needs both:
	// refreshing the provider inventory cannot release someone else's barrier.
	if facts.CheckpointBarrier && !quiet.IsYes() {
		barrier("a checkpoint barrier is held")
	}
	if quiet.WorkInFlight() {
		add(quiet.NoReason.blocker(facts))
	}
	if !noHarness {
		if blocker, ok := replacementProviderBlocker(facts, context); ok {
			unknown(blocker)
		}
	}
	return verdict
}

// blocker gives the shared quiet decision its wire type and display detail.
func (reason QuietReason) blocker(facts *ActivityFacts) SuspendBusyReason {
	detail := string(reason)
	switch reason {
	case quietQueued:
		count := facts.QueuedCommands
		detail = fmt.Sprintf("%d queued prompt(s) are waiting to be sent", count)
		return SuspendBusyReasonQueuedPrompts{Count: count, Detail: &detail}
	case quietProviderUnknown:
		return SuspendBusyReasonUnknownBackgroundWork{Detail: &detail}
	case quietUserShell:
		return SuspendBusyReasonBackgroundTask{Detail: fmt.Sprintf("%d open user shell(s)", facts.ActiveUserShells)}
	case quietBackground:
		var work []string
		if facts.BackgroundCommands > 0 {
			work = append(work, fmt.Sprintf("%d background command(s)", facts.BackgroundCommands))
		}
		if facts.ActiveAgentTerminals > 0 {
			work = append(work, fmt.Sprintf("%d agent terminal(s)", facts.ActiveAgentTerminals))
		}
		if len(work) == 0 {
			work = append(work, "provider task")
		}
		return SuspendBusyReasonBackgroundTask{Detail: strings.Join(work, ", ")}
	case quietTurn:
		switch {
		case facts.PromptStartedAtMs != nil:
			detail = "a prompt is active"
		case facts.HarnessTurnStartedAtMs != nil:
			detail = "the harness is in a turn"
		case facts.GoalRunning:
			detail = "a goal is running"
		}
	case quietExecution:
		detail = "execution is not idle"
	}
	return SuspendBusyReasonRunningOrStartingTurn{Detail: &detail}
}

// ReservationBarrier is the barrier an idle reservation submits under its
// command ID.
//
// A controller that bootstrapped with `BeginCheckpoint` (its legacy-goal
// path) repeats that exact command ID to confirm the reservation. The
// confirmation must keep the shape the worker already accepted: the same ID
// with a different body is a different command. A fresh reservation takes the
// shape this protocol allows: only a controller that can carry an uncertain
// steer may checkpoint over one.
func ReservationBarrier(accepted RelayCommand, protocolVersion uint32) RelayCommand {
	if command, ok := accepted.(RelayCommandBeginCheckpoint); ok {
		return command
	}
	reason := "idle worker replacement"
	return RelayCommandBeginCheckpoint{
		Reason:                     &reason,
		PreservesUncertainSteering: protocolVersion >= RelayCheckpointUncertainSteeringProtocol,
	}
}

// SafeToReplaceFor is IdleFor at the current time, for a caller that has no
// instant of its own. Prefer passing the instant of the surrounding decision.
func SafeToReplaceFor(facts *ActivityFacts, harness HarnessKind, replacement WorkerReplacement) bool {
	context := NewIdleContext(harness, replacement)
	return IdleFor(facts, &context, EpochMillis()).IsIdle()
}

// LegacyAntigravityWorker reports a worker that predates Antigravity task
// tracking and cannot synchronize its inventory.
func LegacyAntigravityWorker(harness HarnessKind, backgroundWorkKnown *bool) bool {
	return harness == HarnessKindAntigravity && backgroundWorkKnown == nil
}

func replacementProviderBlocker(facts *ActivityFacts, context *IdleContext) (string, bool) {
	known := facts.BackgroundWorkKnown
	switch {
	case context.Harness == HarnessKindCodex && !facts.GoalSynchronized:
		return "the Codex adapter has not reported goal and execution state since the worker or adapter last restarted", true
	case context.Harness == HarnessKindKimi && !context.ToleratesHarnessBackground && (known == nil || !*known):
		return "Kimi background-agent state is not synchronized", true
	case context.Replacement == WorkerReplacementAutomaticUpgrade && LegacyAntigravityWorker(context.Harness, known):
		return "this legacy Antigravity worker has no native task tracking and cannot upgrade automatically", true
	case context.Harness == HarnessKindAntigravity && !context.ToleratesHarnessBackground && known != nil && !*known:
		return "Antigravity background-task state is not synchronized", true
	}
	return "", false
}

// MovePurpose is why a Move is being admitted. Checkpoint callers use this to
// select noninterrupting quota recovery.
type MovePurpose int

const (
	MovePurposeManual MovePurpose = iota
	MovePurposeQuotaRetry
	MovePurposeChildQuotaRetry
)

// A top-level automatic Move waits for actual completion, even when Jev
// considers leftover processes unnecessary for the answer.
func (facts ActivityFacts) forQuotaMove() ActivityFacts {
	facts.BackgroundNeeded = nil
	return facts
}

// QuotaMoveWorkInFlight identifies work whose completion can unblock the
// switch. Queued prompts travel with the Move. Unknown provider state still
// fails admission but is not a job we can wait for.
func (facts ActivityFacts) QuotaMoveWorkInFlight() bool {
	check := facts.forQuotaMove()
	check.QueuedCommands = 0
	quiet := QuietAt(&check, EpochMillis())
	return quiet.WorkInFlight() && quiet.NoReason != quietProviderUnknown
}

// SafeToMove is the shared interruption decision for Move preparation and
// source-lease validation.
func SafeToMove(facts *ActivityFacts, harness HarnessKind, purpose MovePurpose) bool {
	switch purpose {
	case MovePurposeManual:
		return SafeToReplace(facts, harness)
	case MovePurposeQuotaRetry:
		check := facts.forQuotaMove()
		return check.Execution != RelayExecutionStateClosed && SafeToReplace(&check, harness)
	case MovePurposeChildQuotaRetry:
		if facts.Execution == RelayExecutionStateClosed || facts.CheckpointOnly {
			return false
		}
		context := NewIdleContext(harness, WorkerReplacementOther).ToleratingHarnessBackground()
		return IdleFor(facts, &context, EpochMillis()).IsIdle()
	default:
		return false
	}
}

// ReplacementBlockers says what keeps SafeToReplace false, one name per
// cause, so a caller that declines to replace a worker can say why. Empty
// exactly when SafeToReplaceFor is true, because both are IdleFor.
func ReplacementBlockers(facts *ActivityFacts, harness HarnessKind, replacement WorkerReplacement) []string {
	context := NewIdleContext(harness, replacement)
	return IdleFor(facts, &context, EpochMillis()).Reasons()
}

// CheckpointBlocker says why provider-owned work rules out a routine
// checkpoint cut, or false.
//
// This asks only about provider-owned work, which is a different question
// from whether a turn is running: a checkpoint that finds a turn running can
// try again in a minute, but a checkpoint taken while a native goal or a
// background agent owns the session captures a state that does not exist.
// Unknown native state fails closed.
//
// Whether a routine checkpoint may start is RoutineCheckpointWait, which
// includes this. This alone is for a checkpoint that already holds its
// barrier: the barrier accepts and queues new work, so work in flight no
// longer says anything about the cut, but provider-owned work still does.
func CheckpointBlocker(facts *ActivityFacts, harness HarnessKind) (string, bool) {
	switch {
	case facts.CheckpointOnly || facts.Execution == RelayExecutionStateClosed:
		return "", false
	case harness == HarnessKindCodex && !facts.GoalSynchronized:
		return "Codex goal and execution state is not synchronized; checkpoint deferred", true
	case facts.GoalRunning || facts.GoalPendingResume || facts.GoalDecision:
		return "goal work is pending or running; checkpoint deferred", true
	case harness != HarnessKindKimi:
		return "", false
	case facts.BackgroundWorkKnown == nil:
		return "Kimi worker has not reported background-agent synchronization support; checkpoint requires a worker reporting synchronized task state", true
	case !*facts.BackgroundWorkKnown:
		return "Kimi background-agent state is not synchronized; checkpoint requires a synchronized empty task list", true
	case facts.BackgroundCommands > 0:
		return "Kimi background agents are still active; checkpoint requires their completion and a synchronized empty task list", true
	}
	return "", false
}

// CheckpointWait is why a routine checkpoint has to wait.
//
//sumtype:decl
type CheckpointWait interface {
	isCheckpointWait()
}

// CheckpointWaitSteeringSettling: a steering request is still settling.
type CheckpointWaitSteeringSettling struct{}

// CheckpointWaitProviderWork is provider-owned work that a checkpoint cut
// would capture half done. The text is CheckpointBlocker's reason.
type CheckpointWaitProviderWork struct {
	Reason string
}

// CheckpointWaitWorkInFlight: the session is working: a turn, a tool, a
// queued command, a background command, a shell or a terminal. See
// HasWorkInFlight.
type CheckpointWaitWorkInFlight struct{}

func (CheckpointWaitSteeringSettling) isCheckpointWait() {}
func (CheckpointWaitProviderWork) isCheckpointWait()     {}
func (CheckpointWaitWorkInFlight) isCheckpointWait()     {}

// RoutineCheckpointWait reports whether a routine checkpoint may start now
// (nil), or why it has to wait.
//
// A routine checkpoint is one that can run again later: a recovery copy, or
// a checkpoint someone asked for while the session runs. Close is not one;
// it may interrupt the work instead.
//
// This is the one answer. The recovery coordinator asks it before it starts
// a copy, and the checkpoint asks it again before and while it opens its
// barrier, because the session can start working in between. When the two
// asked different questions, the coordinator started copies that the barrier
// then deferred, once a second for as long as the disagreement lasted.
func RoutineCheckpointWait(facts *ActivityFacts, harness HarnessKind) CheckpointWait {
	if facts.SteeringSettling {
		return CheckpointWaitSteeringSettling{}
	}
	if reason, blocked := CheckpointBlocker(facts, harness); blocked {
		return CheckpointWaitProviderWork{Reason: reason}
	}
	if HasWorkInFlight(facts) {
		return CheckpointWaitWorkInFlight{}
	}
	return nil
}

// ChatPhase is the four-valued phase to report for a session the daemon can
// see.
//
// The execution flag is the phase, with one correction: a live turn the flag
// has not caught up with is still running. ActivityState.ChatPhase is the
// same question for a session nobody can see, where there is no flag to
// read.
func ChatPhase(facts *ActivityFacts) RelayExecutionState {
	switch facts.Execution {
	case RelayExecutionStateClosing, RelayExecutionStateClosed:
		return facts.Execution
	default:
	}
	if kind := Classify(facts).Kind; kind == ActivityStateTurn || kind == ActivityStateTool {
		return RelayExecutionStateRunning
	}
	return facts.Execution
}

// WhileDisconnected says what to report about a session nobody can currently
// see.
//
// The daemon calls this while it has no live connection to a worker: after
// its own restart, during a reattach, or while the target is unreachable.
// The worker itself is unaffected by any of that, so the honest answer is the
// last state the durable projection recorded, marked unknown — never Idle,
// which is what a default value used to produce and what made automation
// treat a running turn as finished.
func WhileDisconnected(durable MaterializedExecutionState, sinceMs *int64) ActivityState {
	var lastKnown ActivityState
	switch durable := durable.(type) {
	case MaterializedExecutionStateRunning:
		startedAtMs := durable.StartedAtMs
		// Nobody can see the worker, so there is no ACP clock to read. The
		// silence age is genuinely unknown, and reporting the projection's
		// own timestamp here would present a disconnection as harness
		// silence.
		lastKnown = ActivityState{Kind: ActivityStateTurn, StartedAtMs: &startedAtMs}
	case MaterializedExecutionStateClosing:
		lastKnown = ActivityState{Kind: ActivityStateClosing}
	case MaterializedExecutionStateClosed:
		// A worker that is gone is gone: saying "unknown" about a closed
		// session would block the recovery that is supposed to clean it up.
		return ActivityState{Kind: ActivityStateClosed}
	default:
		lastKnown = ActivityState{Kind: ActivityStateIdle}
	}
	return ActivityState{Kind: ActivityStateUnknown, LastKnown: &lastKnown, SinceMs: sinceMs}
}

// StallPolicy is how long a turn may go without a sign of life before the
// worker fails it.
//
// Two bounds, because silence means two different things. With nothing in
// flight, silence is a bridge that stopped relaying and the turn is lost
// after Silence. With a tool call open, silence is normal — a twenty-minute
// build produces no protocol traffic at all — so only the much longer
// ToolCall bound applies, and it exists solely to catch a bridge that died
// leaving a tool card open.
type StallPolicy struct {
	// Silence with nothing in flight. nil disables the watchdog.
	Silence *time.Duration
	// ToolCall is how long one tool call may run. nil means no bound.
	ToolCall *time.Duration
}

// StallPolicyCheckFloor and StallPolicyCheckCeiling are the shortest and
// longest a watchdog waits between two checks.
const StallPolicyCheckFloor = 50 * time.Millisecond
const StallPolicyCheckCeiling = time.Second

// Enabled reports whether either bound can ever trip.
func (p StallPolicy) Enabled() bool {
	return p.Silence != nil || p.ToolCall != nil
}

// NextCheck is how long to wait before asking again, given what is in
// flight now.
//
// Never zero, because a caller sleeps on this in a loop and a zero wait
// would spin. Never longer than StallPolicyCheckCeiling either: what is in
// flight changes while the watchdog waits — a tool call opens or ends — and
// a watchdog that had slept until the bound it computed from the old facts
// would miss the change entirely. Waking once a second and asking again
// costs nothing and is the only way the answer stays true to what is
// happening.
func (p StallPolicy) NextCheck(facts *ActivityFacts, nowMs int64) time.Duration {
	var remaining *time.Duration
	if len(facts.ToolsInFlight) > 0 {
		if p.ToolCall != nil {
			left := activitySaturatingDurationSub(*p.ToolCall, elapsed(facts.ToolsInFlight[0].StartedAtMs, nowMs))
			remaining = &left
		}
	} else if p.Silence != nil {
		left := *p.Silence
		if facts.LastAcpActivityAtMs != nil {
			left = activitySaturatingDurationSub(*p.Silence, elapsed(*facts.LastAcpActivityAtMs, nowMs))
		}
		remaining = &left
	}
	wait := StallPolicyCheckCeiling
	if remaining != nil {
		wait = *remaining
	}
	return min(max(wait, StallPolicyCheckFloor), StallPolicyCheckCeiling)
}

// StallVerdict is whether a turn has stopped responding, and why.
//
//sumtype:decl
type StallVerdict interface {
	isStallVerdict()
}

// StallVerdictLive: still alive: something arrived recently, or a tool call
// is running within its bound.
type StallVerdictLive struct{}

// StallVerdictSilent: nothing arrived and nothing is in flight.
type StallVerdictSilent struct {
	SilentMs uint64
}

// StallVerdictToolCall: one tool call outlived the bound on a single tool call.
type StallVerdictToolCall struct {
	ToolCallID string
	RunningMs  uint64
	SilentMs   uint64
}

func (StallVerdictLive) isStallVerdict()     {}
func (StallVerdictSilent) isStallVerdict()   {}
func (StallVerdictToolCall) isStallVerdict() {}

// StallVerdictOf reports whether a running turn has stopped responding.
// (Rust: `stall_verdict`.)
//
// The rule that fixes the long-tool-call failure is one line of it: when a
// tool call is open, the silence bound does not apply at all. A harness
// blocked in a twenty-minute `cargo nextest` run sends no protocol traffic
// and used to be failed for it, even though Mjolnir could see the tool call
// it was blocked in the whole time.
func StallVerdictOf(facts *ActivityFacts, policy StallPolicy, nowMs int64) StallVerdict {
	var silence *time.Duration
	if facts.LastAcpActivityAtMs != nil {
		quiet := elapsed(*facts.LastAcpActivityAtMs, nowMs)
		silence = &quiet
	}
	var silentMs uint64
	if silence != nil {
		silentMs = uint64(silence.Milliseconds())
	}
	if len(facts.ToolsInFlight) > 0 {
		oldest := facts.ToolsInFlight[0]
		running := elapsed(oldest.StartedAtMs, nowMs)
		if policy.ToolCall != nil && running >= *policy.ToolCall {
			return StallVerdictToolCall{
				ToolCallID: oldest.ToolCallID,
				RunningMs:  uint64(running.Milliseconds()),
				SilentMs:   silentMs,
			}
		}
		return StallVerdictLive{}
	}
	// No evidence of activity at all is not evidence of silence: a turn is
	// marked active when its prompt is sent, so an empty clock means this
	// session has not started one.
	if policy.Silence != nil && silence != nil && *silence >= *policy.Silence {
		return StallVerdictSilent{SilentMs: silentMs}
	}
	return StallVerdictLive{}
}

func elapsed(sinceMs, nowMs int64) time.Duration {
	return time.Duration(max(SaturatingSubInt64(nowMs, sinceMs), 0)) * time.Millisecond
}

// activitySaturatingDurationSub is Rust's Duration::saturating_sub.
func activitySaturatingDurationSub(a, b time.Duration) time.Duration {
	if b >= a {
		return 0
	}
	return a - b
}
