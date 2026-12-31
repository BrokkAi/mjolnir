// Port of mj-core/src/state.rs.
//
// Durable controller-side state for Hel-managed sessions.

package core

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/bits"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// DelegationQueueConnecting: the delegation queue has not yet been read; its
// contents are unknown.
const DelegationQueueConnecting = "delegation queue is connecting"

// StateVersion is the durable state schema version.
const StateVersion uint32 = 1

// SessionState is a session's durable lifecycle state.
type SessionState string

const (
	SessionStateProvisioning SessionState = "provisioning"
	// SessionStateStartupCleanup: startup failed; teardown owns the target
	// until termination is confirmed.
	SessionStateStartupCleanup SessionState = "startup-cleanup"
	SessionStateRunning        SessionState = "running"
	SessionStateDisconnected   SessionState = "disconnected"
	SessionStateCheckpointing  SessionState = "checkpointing"
	SessionStateClosing        SessionState = "closing"
	SessionStateDestroying     SessionState = "destroying"
	// SessionStateStopped: checkpointed and torn down. Persisted as
	// "archived" before the verb was renamed, so the alias keeps those
	// records loading.
	SessionStateStopped SessionState = "stopped"
	// SessionStateParked: an idle session whose worker process tree is
	// stopped so it holds no processes, while its record, relation, target
	// locator and worker root (relay journal, native session id) stay. A
	// sub-agent is parked once its turn ended and its parent was told, and
	// only a message to it starts it again. A top-level session starts for
	// any message that calls for a turn. Nothing that connects to,
	// reconnects, recovers or upgrades live sessions acts on a parked one.
	SessionStateParked                SessionState = "parked"
	SessionStateLost                  SessionState = "lost"
	SessionStateError                 SessionState = "error"
	SessionStateDestroyedWithDataLoss SessionState = "destroyed-with-data-loss"
)

// UnmarshalJSON accepts the serde spellings, including the "archived" alias.
func (s *SessionState) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	state, ok := SessionStateFromStored(text)
	if !ok {
		return fmt.Errorf("unknown variant `%s`", text)
	}
	*s = state
	return nil
}

// SessionTransitionKind: a lifecycle transition temporarily replaces the
// conversation in control surfaces. Operation ownership takes precedence
// over intermediate durable session states.
type SessionTransitionKind string

const (
	SessionTransitionKindStarting   SessionTransitionKind = "starting"
	SessionTransitionKindResuming   SessionTransitionKind = "resuming"
	SessionTransitionKindMoving     SessionTransitionKind = "moving"
	SessionTransitionKindSuspending SessionTransitionKind = "suspending"
	SessionTransitionKindDestroying SessionTransitionKind = "destroying"
	// SessionTransitionKindStopping: a sub-agent stopped because its parent
	// is being suspended.
	SessionTransitionKindStopping SessionTransitionKind = "stopping"
)

// Label is the transition's name in the interface's language; only the
// terminal shows it.
func (k SessionTransitionKind) Label() string {
	switch k {
	case SessionTransitionKindStarting:
		return l10n.Tc("session operation", "Starting")
	case SessionTransitionKindResuming:
		return l10n.Tc("session operation", "Resuming")
	case SessionTransitionKindMoving:
		return l10n.Tc("session operation", "Moving")
	case SessionTransitionKindSuspending:
		return l10n.Tc("session operation", "Suspending")
	case SessionTransitionKindDestroying:
		return l10n.Tc("session operation", "Destroying")
	case SessionTransitionKindStopping:
		return l10n.Tc("session operation", "Stopping")
	}
	return string(k)
}

// SessionTransitionKindForSession is SessionTransitionKind::for_session.
func SessionTransitionKindForSession(state SessionState, operation *SessionTransitionKind) (SessionTransitionKind, bool) {
	if operation != nil {
		return *operation, true
	}
	return state.TransitionKind()
}

// MaterializedExecutionState is controller-owned execution state derived
// from the relay event stream. Serialized with tag "state" (snake_case).
// The Rust default is MaterializedExecutionStateIdle.
//
//sumtype:decl
type MaterializedExecutionState interface {
	isMaterializedExecutionState()
}

type MaterializedExecutionStateIdle struct{}

type MaterializedExecutionStateRunning struct {
	StartedAtMs int64 `json:"started_at_ms"`
}

type MaterializedExecutionStateClosing struct{}

type MaterializedExecutionStateClosed struct{}

func (MaterializedExecutionStateIdle) isMaterializedExecutionState()    {}
func (MaterializedExecutionStateRunning) isMaterializedExecutionState() {}
func (MaterializedExecutionStateClosing) isMaterializedExecutionState() {}
func (MaterializedExecutionStateClosed) isMaterializedExecutionState()  {}

func (MaterializedExecutionStateIdle) MarshalJSON() ([]byte, error) {
	return stateMarshalTagged("state", "idle", nil)
}

func (v MaterializedExecutionStateRunning) MarshalJSON() ([]byte, error) {
	type plain MaterializedExecutionStateRunning
	return stateMarshalTagged("state", "running", plain(v))
}

func (MaterializedExecutionStateClosing) MarshalJSON() ([]byte, error) {
	return stateMarshalTagged("state", "closing", nil)
}

func (MaterializedExecutionStateClosed) MarshalJSON() ([]byte, error) {
	return stateMarshalTagged("state", "closed", nil)
}

// UnmarshalMaterializedExecutionStateJSON decodes a MaterializedExecutionState
// from its serde JSON form.
func UnmarshalMaterializedExecutionStateJSON(data []byte) (MaterializedExecutionState, error) {
	return unmarshalMaterializedExecutionState(data)
}

func unmarshalMaterializedExecutionState(data []byte) (MaterializedExecutionState, error) {
	tag, err := stateTag(data, "state")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "idle":
		return MaterializedExecutionStateIdle{}, nil
	case "running":
		type plain MaterializedExecutionStateRunning
		value, err := stateVariant[plain, plain](data)
		return MaterializedExecutionStateRunning(value), err
	case "closing":
		return MaterializedExecutionStateClosing{}, nil
	case "closed":
		return MaterializedExecutionStateClosed{}, nil
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// QueuedCommandKind is what a durable queue entry does when its turn comes.
//
// Serialized without a tag for prompts so entries written before
// configuration changes could be queued keep loading unchanged. Externally
// tagged like CanonicalQueuedCommandKind.
//
//sumtype:decl
type QueuedCommandKind interface {
	isQueuedCommandKind()
	IsPrompt() bool
}

type QueuedCommandKindPrompt struct{}

type QueuedCommandKindSetConfig struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type QueuedCommandKindSetSessionMode struct{ ModeID string }
type QueuedCommandKindRestoreExecutionMode struct{}

func (QueuedCommandKindSetSessionMode) isQueuedCommandKind()       {}
func (QueuedCommandKindRestoreExecutionMode) isQueuedCommandKind() {}
func (QueuedCommandKindSetSessionMode) IsPrompt() bool             { return false }
func (QueuedCommandKindRestoreExecutionMode) IsPrompt() bool       { return false }

func CanonicalQueueKind(kind QueuedCommandKind) CanonicalQueuedCommandKind {
	switch k := kind.(type) {
	case nil, QueuedCommandKindPrompt:
		return CanonicalQueuedCommandKind{}
	case QueuedCommandKindSetConfig:
		return CanonicalQueuedCommandKind{Kind: CanonicalQueuedCommandKindSetConfig, Key: k.Key, Value: k.Value}
	case QueuedCommandKindSetSessionMode:
		return CanonicalQueuedCommandKind{Kind: CanonicalQueuedCommandKindSetSessionMode, ModeID: k.ModeID}
	case QueuedCommandKindRestoreExecutionMode:
		return CanonicalQueuedCommandKind{Kind: CanonicalQueuedCommandKindRestoreExecutionMode}
	}
	panic("unknown queue kind")
}

func (k CanonicalQueuedCommandKind) Materialized() QueuedCommandKind {
	switch k.Kind {
	case CanonicalQueuedCommandKindPrompt:
		return QueuedCommandKindPrompt{}
	case CanonicalQueuedCommandKindSetConfig:
		return QueuedCommandKindSetConfig{Key: k.Key, Value: k.Value}
	case CanonicalQueuedCommandKindSetSessionMode:
		return QueuedCommandKindSetSessionMode{ModeID: k.ModeID}
	case CanonicalQueuedCommandKindRestoreExecutionMode:
		return QueuedCommandKindRestoreExecutionMode{}
	}
	panic("unknown queue kind")
}

func (v QueuedCommandKindSetSessionMode) MarshalJSON() ([]byte, error) {
	return CanonicalQueueKind(v).MarshalJSON()
}

func (v QueuedCommandKindRestoreExecutionMode) MarshalJSON() ([]byte, error) {
	return CanonicalQueueKind(v).MarshalJSON()
}

func (QueuedCommandKindPrompt) isQueuedCommandKind()    {}
func (QueuedCommandKindSetConfig) isQueuedCommandKind() {}

func (QueuedCommandKindPrompt) IsPrompt() bool    { return true }
func (QueuedCommandKindSetConfig) IsPrompt() bool { return false }

func (QueuedCommandKindPrompt) MarshalJSON() ([]byte, error) { return json.Marshal("prompt") }

func (v QueuedCommandKindSetConfig) MarshalJSON() ([]byte, error) {
	type plain QueuedCommandKindSetConfig
	return stateMarshalExternal("set_config", plain(v))
}

// UnmarshalQueuedCommandKindJSON decodes a QueuedCommandKind for other
// packages (the store keeps one in materialized_queued_prompts.kind_json).
func UnmarshalQueuedCommandKindJSON(data []byte) (QueuedCommandKind, error) {
	return unmarshalQueuedCommandKind(data)
}

func unmarshalQueuedCommandKind(data []byte) (QueuedCommandKind, error) {
	var k CanonicalQueuedCommandKind
	if err := k.UnmarshalJSON(data); err != nil {
		return nil, err
	}
	return k.Materialized(), nil
}

// ConfigCommandText is the composer form of a configuration change, used
// both as the queue entry's display text and as the text peeled back into
// the composer for editing.
func ConfigCommandText(key, value string) string {
	if key == "fast-mode" {
		return "/fast"
	}
	return "/" + key + " " + value
}

type MaterializedQueuedPrompt struct {
	CommandID string `json:"command_id"`
	// Kind is QueuedCommandKindPrompt when nil or absent.
	Kind       QueuedCommandKind `json:"kind,omitempty"`
	Content    []any             `json:"content"`
	QueuedAtMs int64             `json:"queued_at_ms"`
	// AcceptedOrdinal is the relay acceptance ordinal of the CommandQueued
	// event that created this entry. It is the turn identity the API hands
	// back to callers, so wait can tell one queued prompt's outcome from
	// another's.
	AcceptedOrdinal *uint64 `json:"accepted_ordinal,omitempty"`
}

// MarshalJSON omits a prompt kind, as skip_serializing_if = is_prompt does.
func (p MaterializedQueuedPrompt) MarshalJSON() ([]byte, error) {
	type mirror struct {
		CommandID       string            `json:"command_id"`
		Kind            QueuedCommandKind `json:"kind,omitempty"`
		Content         []any             `json:"content"`
		QueuedAtMs      int64             `json:"queued_at_ms"`
		AcceptedOrdinal *uint64           `json:"accepted_ordinal,omitempty"`
	}
	out := mirror{p.CommandID, p.Kind, p.Content, p.QueuedAtMs, p.AcceptedOrdinal}
	if out.Kind != nil && out.Kind.IsPrompt() {
		out.Kind = nil
	}
	if out.Content == nil {
		out.Content = []any{}
	}
	return json.Marshal(out)
}

func (p *MaterializedQueuedPrompt) UnmarshalJSON(data []byte) error {
	type plain MaterializedQueuedPrompt
	aux := struct {
		*plain
		Kind stateUnionJSON[QueuedCommandKind] `json:"kind"`
	}{plain: (*plain)(p)}
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	p.Kind = aux.Kind.V
	if p.Kind == nil {
		p.Kind = QueuedCommandKindPrompt{}
	}
	return nil
}

// MaterializedTurn is the prompt currently executing, recorded when its
// CommandStarted event is projected and cleared when the command completes.
type MaterializedTurn struct {
	CommandID       string  `json:"command_id"`
	AcceptedOrdinal *uint64 `json:"accepted_ordinal,omitempty"`
	// TurnStartPosition is the ordinal of the CommandStarted event, which is
	// also the transcript position of the turn's first item.
	TurnStartPosition uint64 `json:"turn_start_position"`
	StartedAtMs       int64  `json:"started_at_ms"`
	// SteeredInto is the relay prompt still executing this turn after a
	// steer moved the turn to a queued prompt. That prompt's completion ends
	// this turn.
	SteeredInto *string `json:"steered_into,omitempty"`
}

func (t *MaterializedTurn) UnmarshalJSON(data []byte) error {
	type plain MaterializedTurn
	return stateDecodeStrict(data, (*plain)(t))
}

// BelongsTo reports whether the ending of relay prompt commandID ends this turn.
func (t *MaterializedTurn) BelongsTo(commandID string) bool {
	return t.CommandID == commandID || (t.SteeredInto != nil && *t.SteeredInto == commandID)
}

// TurnOutcomeKind is how a prompt ended. Tag "kind", snake_case.
//
//sumtype:decl
type TurnOutcomeKind interface {
	isTurnOutcomeKind()
	// Result is defined in event_outcome.go.
	Result() TurnResult
	// String is how a turn ended, in words a person reads: "completed, end
	// of turn", "interrupted", or "failed: <reason>".
	String() string
}

// TurnOutcomeKindCompleted: the harness finished the turn and reported this
// stop reason.
type TurnOutcomeKindCompleted struct {
	StopReason string `json:"stop_reason"`
}

// TurnOutcomeKindRejected: the relay refused the command before it ran.
type TurnOutcomeKindRejected struct {
	Message string         `json:"message"`
	Reason  *OutcomeReason `json:"reason,omitempty"`
}

// TurnOutcomeKindInterrupted: the command was interrupted after being accepted.
type TurnOutcomeKindInterrupted struct {
	Message string         `json:"message"`
	Reason  *OutcomeReason `json:"reason,omitempty"`
}

func (TurnOutcomeKindCompleted) isTurnOutcomeKind()   {}
func (TurnOutcomeKindRejected) isTurnOutcomeKind()    {}
func (TurnOutcomeKindInterrupted) isTurnOutcomeKind() {}

func (v TurnOutcomeKindCompleted) Result() TurnResult   { return turnOutcomeKindResult(v) }
func (v TurnOutcomeKindRejected) Result() TurnResult    { return turnOutcomeKindResult(v) }
func (v TurnOutcomeKindInterrupted) Result() TurnResult { return turnOutcomeKindResult(v) }

func (v TurnOutcomeKindCompleted) String() string   { return turnOutcomeKindString(v) }
func (v TurnOutcomeKindRejected) String() string    { return turnOutcomeKindString(v) }
func (v TurnOutcomeKindInterrupted) String() string { return turnOutcomeKindString(v) }

func (v TurnOutcomeKindCompleted) MarshalJSON() ([]byte, error) {
	type plain TurnOutcomeKindCompleted
	return stateMarshalTagged("kind", "completed", plain(v))
}

func (v TurnOutcomeKindRejected) MarshalJSON() ([]byte, error) {
	type plain TurnOutcomeKindRejected
	return stateMarshalTagged("kind", "rejected", plain(v))
}

func (v TurnOutcomeKindInterrupted) MarshalJSON() ([]byte, error) {
	type plain TurnOutcomeKindInterrupted
	return stateMarshalTagged("kind", "interrupted", plain(v))
}

func unmarshalTurnOutcomeKind(data []byte) (TurnOutcomeKind, error) {
	tag, err := stateTag(data, "kind")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "completed":
		type plain TurnOutcomeKindCompleted
		value, err := stateVariant[plain, plain](data)
		return TurnOutcomeKindCompleted(value), err
	case "rejected":
		type plain TurnOutcomeKindRejected
		value, err := stateVariant[plain, plain](data)
		return TurnOutcomeKindRejected(value), err
	case "interrupted":
		type plain TurnOutcomeKindInterrupted
		value, err := stateVariant[plain, plain](data)
		return TurnOutcomeKindInterrupted(value), err
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// turnOutcomeKindString is the Display impl of TurnOutcomeKind.
func turnOutcomeKindString(kind TurnOutcomeKind) string { return TurnOutcomeWords(kind).English() }

// TurnOutcomeWords is how a turn ended, for each reader to word. A stop reason
// and a failure's text stay as they were reported.
func TurnOutcomeWords(kind TurnOutcomeKind) l10n.Message {
	result := kind.Result()
	switch result.Kind {
	case TurnResultKindCompleted:
		return l10n.MsgC("turn outcome", "completed, end of turn")
	case TurnResultKindInputRequired:
		return l10n.MsgC("turn outcome", "completed, waiting for input")
	case TurnResultKindCancelled, TurnResultKindInterrupted:
		return l10n.MsgC("turn outcome", "interrupted")
	case TurnResultKindFailed, TurnResultKindRejected:
		if result.Kind == TurnResultKindFailed && result.Reason != nil && *result.Reason == OutcomeReasonQuotaLimit {
			return l10n.MsgC("turn outcome", "failed: quota limit reached")
		}
		if result.Message == nil {
			return l10n.MsgC("turn outcome", "failed: unknown failure")
		}
		if result.StopReason != nil {
			return l10n.MsgC("turn outcome", "failed: %s", stopReasonWords(*result.Message))
		}
		first, _, _ := strings.Cut(*result.Message, "\n")
		return l10n.MsgC("turn outcome", "failed: %s", strings.TrimSpace(first))
	}
	panic(fmt.Sprintf("unclassified turn result kind %q", string(result.Kind)))
}

// stopReasonWords renders a stop reason as the harness spells it
// (MaxTokens, max_turn_requests) as lower-case words.
func stopReasonWords(stopReason string) string {
	var words strings.Builder
	previousLower := false
	for _, character := range strings.TrimSpace(stopReason) {
		if character == '_' || character == '-' || unicode.IsSpace(character) {
			if words.Len() > 0 && !strings.HasSuffix(words.String(), " ") {
				words.WriteByte(' ')
			}
			previousLower = false
			continue
		}
		if unicode.IsUpper(character) && previousLower {
			words.WriteByte(' ')
		}
		previousLower = unicode.IsLower(character) || (character >= '0' && character <= '9')
		words.WriteString(strings.ToLower(string(character)))
	}
	if trimmed := strings.TrimRightFunc(words.String(), unicode.IsSpace); trimmed != "" {
		return trimmed
	}
	return "no reason given"
}

// PromptCompletion is the shared classification of a prompt's stop reason.
type PromptCompletion int

const (
	PromptCompletionInputRequired PromptCompletion = iota
	PromptCompletionFinished
	PromptCompletionCancelled
	PromptCompletionQuotaLimit
	// PromptCompletionRefused: the harness reported ACP `Refusal`, for
	// example a provider content filter. The turn failed, but not for an
	// unknown reason.
	PromptCompletionRefused
	PromptCompletionError
)

// ClassifyPromptCompletion is the shared interpretation for wait responses
// and durable completion events.
func ClassifyPromptCompletion(stopReason string) PromptCompletion {
	var normalized strings.Builder
	for _, character := range stopReason {
		if character != '_' && character != '-' {
			normalized.WriteString(strings.ToLower(string(character)))
		}
	}
	switch normalized.String() {
	case "endturn":
		return PromptCompletionFinished
	case "awaitinginput":
		return PromptCompletionInputRequired
	// The classifier ended a turn the harness left open after a closing
	// reply; the agent is done, not asking.
	case "inferredfinished":
		return PromptCompletionFinished
	case "cancelled", "canceled":
		return PromptCompletionCancelled
	case "quotalimit":
		return PromptCompletionQuotaLimit
	case "refusal":
		return PromptCompletionRefused
	}
	return PromptCompletionError
}

// MaterializedTurnOutcome is the most recent finished prompt on a session.
type MaterializedTurnOutcome struct {
	AnsweredThrough   *uint64         `json:"answered_through,omitempty"`
	Diagnostic        *TurnDiagnostic `json:"diagnostic,omitempty"`
	Usage             *TokenUsage     `json:"usage,omitempty"`
	CommandID         string          `json:"command_id"`
	AcceptedOrdinal   *uint64         `json:"accepted_ordinal,omitempty"`
	TurnStartPosition *uint64         `json:"turn_start_position,omitempty"`
	CompletedOrdinal  uint64          `json:"completed_ordinal"`
	CompletedAtMs     int64           `json:"completed_at_ms"`
	Outcome           TurnOutcomeKind `json:"outcome"`
	// WorkFacts is what the child's worker observed when this turn ended
	// (see RelayCommandOutcome::Prompt).
	WorkFacts *WorkFacts `json:"work_facts,omitempty"`
	// Words is the message of Result in pieces, for each reader to word in
	// its own language; nil when it is not a sentence of ours. It stays out of
	// this type's JSON because older readers refuse a field they do not know;
	// the store keeps it beside the turn.
	Words *l10n.Message `json:"-"`
}

// DiagnosticIn is the turn's diagnostic with its message in the localizer's
// language; nil for a turn without one.
func (o *MaterializedTurnOutcome) DiagnosticIn(localizer l10n.Localizer) *TurnDiagnostic {
	if o.Diagnostic == nil {
		return nil
	}
	worded := *o.Diagnostic
	if o.Words != nil {
		worded.Message = o.Words.In(localizer)
	}
	return &worded
}

// In is the turn with the reason it ended in the localizer's language, whether
// that is a diagnostic or an interruption.
func (o MaterializedTurnOutcome) In(localizer l10n.Localizer) MaterializedTurnOutcome {
	if o.Words == nil {
		return o
	}
	if o.Diagnostic != nil {
		o.Diagnostic = o.DiagnosticIn(localizer)
	} else if interrupted, ok := o.Outcome.(TurnOutcomeKindInterrupted); ok {
		interrupted.Message = o.Words.In(localizer)
		o.Outcome = interrupted
	}
	return o
}

func (o *MaterializedTurnOutcome) UnmarshalJSON(data []byte) error {
	type plain MaterializedTurnOutcome
	aux := struct {
		*plain
		Outcome stateUnionJSON[TurnOutcomeKind] `json:"outcome"`
	}{plain: (*plain)(o)}
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	if !aux.Outcome.Set || aux.Outcome.V == nil {
		return fmt.Errorf("missing field `outcome`")
	}
	o.Outcome = aux.Outcome.V
	return nil
}

// IsResubmittedBy reports whether this command carries out the request
// again, including provider retries and any generation of worker restart
// continuation.
func (o *MaterializedTurnOutcome) IsResubmittedBy(commandID string, subagent bool) bool {
	carried := CarriedCommand(commandID)
	if retried, ok := RetriedTurn(carried); ok && retried == o.CompletedOrdinal {
		return true
	}
	if subagent {
		if retried, ok := GeneratedPromptQuotaRetry.RetryOrdinal(carried); ok && retried == o.CompletedOrdinal {
			return true
		}
	}
	return carried != commandID && carried == CarriedCommand(o.CommandID)
}

// AnsweredOrdinal is the highest acceptance answered by the projection, or a
// legacy row.
func (o *MaterializedTurnOutcome) AnsweredOrdinal() (uint64, bool) {
	if o.AnsweredThrough != nil {
		return *o.AnsweredThrough, true
	}
	if ordinal, ok := RemindedTurnOrdinal(o.CommandID); ok {
		return ordinal, true
	}
	if _, ordinal, ok := HoldFollowUpOf(o.CommandID); ok {
		return ordinal, true
	}
	if o.AcceptedOrdinal != nil {
		return *o.AcceptedOrdinal, true
	}
	return 0, false
}

func (o *MaterializedTurnOutcome) Answers(ordinal uint64) bool {
	if o.AcceptedOrdinal != nil && *o.AcceptedOrdinal == ordinal {
		return true
	}
	through, ok := o.AnsweredOrdinal()
	return ok && through >= ordinal
}

// InterruptionOrdinal: only work that actually started can have been interrupted.
func (o *MaterializedTurnOutcome) InterruptionOrdinal() (uint64, bool) {
	if _, interrupted := o.Outcome.(TurnOutcomeKindInterrupted); o.TurnStartPosition != nil && interrupted {
		return o.CompletedOrdinal, true
	}
	return 0, false
}

// MaterializedSession is the canonical controller projection for one
// logical ACP session.
type MaterializedSession struct {
	SessionID           string `json:"session_id"`
	AppliedEventOrdinal uint64 `json:"applied_event_ordinal"`
	AppliedEventDigest  string `json:"applied_event_digest"`
	// LastActivityAtMs is a monotonic controller projection watermark
	// derived from relay event receipt times. It is deliberately independent
	// of retained rows.
	LastActivityAtMs *int64 `json:"last_activity_at_ms"`
	// LastMessageAtMs keeps the key last_agent_text_at_ms: SessionTailReply
	// decodes MaterializedSession strictly, so renaming the key would break
	// a daemon and a client of different builds.
	LastMessageAtMs *int64                     `json:"last_agent_text_at_ms,omitempty"`
	Execution       MaterializedExecutionState `json:"execution"`
	SessionTitle    *string                    `json:"session_title,omitempty"`
	// Configuration is omitted when empty.
	Configuration SessionConfiguration `json:"configuration"`
	// Transcript items are shared by pointer so cloning a snapshot copies
	// handles rather than the whole conversation.
	Transcript    []*TranscriptItem          `json:"transcript,omitempty"`
	QueuedPrompts []MaterializedQueuedPrompt `json:"queued_prompts,omitempty"`
	// PendingElicitations: in-flight form requests are projected durably,
	// but their answers are connection-only and never enter this state.
	PendingElicitations []ElicitationRequest `json:"pending_elicitations,omitempty"`
	// ActiveTurn is the prompt running right now, if any.
	ActiveTurn *MaterializedTurn `json:"active_turn,omitempty"`
	// LastTurnOutcome is the most recently finished prompt, kept after the
	// session stops so a caller can still read how the last turn ended.
	LastTurnOutcome   *MaterializedTurnOutcome `json:"last_turn_outcome,omitempty"`
	LastCommandResult *CommandResult           `json:"last_command_result,omitempty"`
}

// QuestionsIn is the session with its pending questions in the localizer's
// language; the session itself when none was asked in pieces.
func (s *MaterializedSession) QuestionsIn(localizer l10n.Localizer) *MaterializedSession {
	if s == nil || !slices.ContainsFunc(s.PendingElicitations, func(request ElicitationRequest) bool { return request.Words != nil }) {
		return s
	}
	worded := *s
	worded.PendingElicitations = ElicitationsIn(s.PendingElicitations, localizer)
	return &worded
}

// MarshalJSON keeps serde's field order while omitting an empty configuration.
func (s MaterializedSession) MarshalJSON() ([]byte, error) {
	type mirror struct {
		SessionID           string                     `json:"session_id"`
		AppliedEventOrdinal uint64                     `json:"applied_event_ordinal"`
		AppliedEventDigest  string                     `json:"applied_event_digest"`
		LastActivityAtMs    *int64                     `json:"last_activity_at_ms"`
		LastMessageAtMs     *int64                     `json:"last_agent_text_at_ms,omitempty"`
		Execution           MaterializedExecutionState `json:"execution"`
		SessionTitle        *string                    `json:"session_title,omitempty"`
		Configuration       *SessionConfiguration      `json:"configuration,omitempty"`
		Transcript          []*TranscriptItem          `json:"transcript,omitempty"`
		QueuedPrompts       []MaterializedQueuedPrompt `json:"queued_prompts,omitempty"`
		PendingElicitations []ElicitationRequest       `json:"pending_elicitations,omitempty"`
		ActiveTurn          *MaterializedTurn          `json:"active_turn,omitempty"`
		LastTurnOutcome     *MaterializedTurnOutcome   `json:"last_turn_outcome,omitempty"`
		LastCommandResult   *CommandResult             `json:"last_command_result,omitempty"`
	}
	out := mirror{
		s.SessionID, s.AppliedEventOrdinal, s.AppliedEventDigest, s.LastActivityAtMs, s.LastMessageAtMs,
		s.Execution, s.SessionTitle, nil, s.Transcript, s.QueuedPrompts,
		s.PendingElicitations, s.ActiveTurn, s.LastTurnOutcome, s.LastCommandResult,
	}
	if !s.Configuration.IsEmpty() {
		out.Configuration = &s.Configuration
	}
	if out.Execution == nil {
		out.Execution = MaterializedExecutionStateIdle{}
	}
	return json.Marshal(out)
}

func (s *MaterializedSession) UnmarshalJSON(data []byte) error {
	type plain MaterializedSession
	aux := struct {
		*plain
		Execution stateUnionJSON[MaterializedExecutionState] `json:"execution"`
	}{plain: (*plain)(s)}
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	if !aux.Execution.Set || aux.Execution.V == nil {
		return fmt.Errorf("missing field `execution`")
	}
	s.Execution = aux.Execution.V
	return nil
}

// MaterializedSessionSummary is the small portion of a durable projection
// needed to populate dashboard rows before the live session delivers its
// full transcript snapshot.
type MaterializedSessionSummary struct {
	SessionID           string                     `json:"session_id"`
	AppliedEventOrdinal uint64                     `json:"applied_event_ordinal"`
	LastActivityAtMs    *int64                     `json:"last_activity_at_ms"`
	Execution           MaterializedExecutionState `json:"execution"`
	SessionTitle        *string                    `json:"session_title"`
	LastAgentMessage    *string                    `json:"last_agent_message"`
	LastUserMessage     *string                    `json:"last_user_message"`
	// LastAgentMessageFollowsLastUser reports whether the last nonempty agent
	// message appears after the last nonempty user message in transcript order.
	LastAgentMessageFollowsLastUser   bool     `json:"last_agent_message_follows_last_user"`
	AgentMessageLatestContentOrdinals []uint64 `json:"agent_message_latest_content_ordinals"`
	InterruptionEventOrdinals         []uint64 `json:"interruption_event_ordinals"`
}

func (s *MaterializedSessionSummary) UnmarshalJSON(data []byte) error {
	type plain MaterializedSessionSummary
	aux := struct {
		*plain
		Execution stateUnionJSON[MaterializedExecutionState] `json:"execution"`
	}{plain: (*plain)(s)}
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	s.Execution = aux.Execution.V
	return nil
}

// LatestUserPosition is the latest user item, including empty responses, in
// this projection.
func (s *MaterializedSession) LatestUserPosition() (uint64, bool) {
	var latest uint64
	found := false
	for _, item := range s.Transcript {
		if _, user := item.Body.(TranscriptBodyUser); user && (!found || item.Position > latest) {
			latest, found = item.Position, true
		}
	}
	return latest, found
}

// LatestPersonPosition is the latest prompt written by the person,
// excluding generated wake messages.
func (s *MaterializedSession) LatestPersonPosition() (uint64, bool) {
	var latest uint64
	found := false
	for _, item := range s.Transcript {
		user, ok := item.Body.(TranscriptBodyUser)
		if !ok {
			continue
		}
		stableID := item.StableID
		if !IsUserAuthoredMessage(&stableID, MaterializedContentText(user.Content)) {
			continue
		}
		if !found || item.Position > latest {
			latest, found = item.Position, true
		}
	}
	return latest, found
}

// stateContentRaw is queued prompt content in the form the transcript text
// helpers read.
func stateContentRaw(content []any) []json.RawMessage {
	raw := make([]json.RawMessage, 0, len(content))
	for _, value := range content {
		encoded, err := json.Marshal(value)
		if err != nil {
			encoded = []byte("null")
		}
		raw = append(raw, encoded)
	}
	return raw
}

// queuedPromptsTitle is the provisional title of the first queued prompt
// that yields one.
func queuedPromptsTitle(prompts []MaterializedQueuedPrompt) (string, bool) {
	for _, prompt := range prompts {
		if prompt.Kind != nil && !prompt.Kind.IsPrompt() {
			continue
		}
		if title, ok := ProvisionalSessionTitle(MaterializedContentText(stateContentRaw(prompt.Content))); ok {
			return title, true
		}
	}
	return "", false
}

// transcriptProvisionalTitle is the provisional title of the first user
// prompt that yields one.
func transcriptProvisionalTitle(transcript []*TranscriptItem) (string, bool) {
	for _, item := range transcript {
		if !item.IsUserPrompt() {
			continue
		}
		user, ok := item.Body.(TranscriptBodyUser)
		if !ok {
			continue
		}
		if title, ok := ProvisionalSessionTitle(MaterializedContentText(user.Content)); ok {
			return title, true
		}
	}
	return "", false
}

// UnansweredInputOutcome is the latest input-requiring outcome, unless work
// or a later user item has already answered it. A transcript-free header
// supplies the user position retained from its original publication; full
// sessions pass nil.
func (s *MaterializedSession) UnansweredInputOutcome(assessment *TurnAssessment, publishedLatestUserPosition *uint64) *MaterializedTurnOutcome {
	if s.ActiveTurn != nil || len(s.QueuedPrompts) > 0 || s.LastTurnOutcome == nil {
		return nil
	}
	outcome := s.LastTurnOutcome
	latest, found := s.LatestUserPosition()
	if publishedLatestUserPosition != nil && (!found || *publishedLatestUserPosition > latest) {
		latest, found = *publishedLatestUserPosition, true
	}
	if outcome.RequiresInput(assessment) && (!found || latest <= outcome.CompletedOrdinal) {
		return outcome
	}
	return nil
}

// MaterializedSessionEmpty is MaterializedSession::empty.
func MaterializedSessionEmpty(sessionID string) MaterializedSession {
	return MaterializedSession{
		SessionID:          sessionID,
		AppliedEventDigest: RelayEventGenesisDigest,
		Execution:          MaterializedExecutionStateIdle{},
	}
}

// GetLastActivityAtMs is MaterializedSession::last_activity_at_ms (the Go
// field of the same name holds the value).
func (s *MaterializedSession) GetLastActivityAtMs() *int64 {
	return s.LastActivityAtMs
}

// ResolvedTitle resolves the title exposed by a live materialized session.
//
// Sessions created before provisional titles were projected can still have
// an untitled transcript. Derive the same bounded fallback from their first
// visible user prompt when reading them.
func (s *MaterializedSession) ResolvedTitle() (string, bool) {
	if s.SessionTitle != nil {
		if title, ok := NormalizeSessionTitle(*s.SessionTitle); ok {
			return title, true
		}
	}
	if title, ok := transcriptProvisionalTitle(s.Transcript); ok {
		return title, true
	}
	return queuedPromptsTitle(s.QueuedPrompts)
}

func (s *MaterializedSession) UnreadAgentMessagesAfter(viewedThroughEventOrdinal uint64) uint64 {
	var count uint64
	for _, item := range s.Transcript {
		if item.LatestContentEventOrdinal != nil && *item.LatestContentEventOrdinal > viewedThroughEventOrdinal &&
			item.IsNonemptyAgentMessage() {
			count++
		}
	}
	return count
}

func (s *MaterializedSession) UnreadInterruptionsAfter(viewedThroughEventOrdinal uint64) uint64 {
	var count uint64
	for _, ordinal := range s.InterruptionEventOrdinals() {
		if ordinal > viewedThroughEventOrdinal {
			count++
		}
	}
	return count
}

func (s *MaterializedSession) InterruptionEventOrdinals() []uint64 {
	ordinals := []uint64{}
	for _, item := range s.Transcript {
		if item.IsWorkInterruption() {
			ordinals = append(ordinals, item.Position)
		}
	}
	if s.LastTurnOutcome != nil {
		if ordinal, ok := s.LastTurnOutcome.InterruptionOrdinal(); ok {
			ordinals = append(ordinals, ordinal)
		}
	}
	slices.Sort(ordinals)
	return slices.Compact(ordinals)
}

func (s *MaterializedSession) Validate() error {
	if err := ValidateID("session", s.SessionID); err != nil {
		return err
	}
	if err := ValidateRelayEventFrontier(s.AppliedEventOrdinal, s.AppliedEventDigest, "materialized session event frontier"); err != nil {
		return err
	}
	if s.SessionTitle != nil && strings.TrimSpace(*s.SessionTitle) == "" {
		return errors.New("materialized session has an empty title")
	}
	itemIDs := map[string]bool{}
	for _, item := range s.Transcript {
		if err := item.Validate(s.AppliedEventOrdinal); err != nil {
			return err
		}
		if itemIDs[item.StableID] {
			return fmt.Errorf("materialized transcript contains duplicate item %s", debugString(item.StableID))
		}
		itemIDs[item.StableID] = true
	}
	commandIDs := map[string]bool{}
	for _, prompt := range s.QueuedPrompts {
		if strings.TrimSpace(prompt.CommandID) == "" {
			return errors.New("materialized prompt queue has an empty command id")
		}
		if commandIDs[prompt.CommandID] {
			return fmt.Errorf("materialized prompt queue contains duplicate command %s", debugString(prompt.CommandID))
		}
		commandIDs[prompt.CommandID] = true
		if mode, ok := prompt.Kind.(QueuedCommandKindSetSessionMode); ok && strings.TrimSpace(mode.ModeID) == "" {
			return fmt.Errorf("materialized queued configuration change %s is incomplete", debugString(prompt.CommandID))
		}
		if config, ok := prompt.Kind.(QueuedCommandKindSetConfig); ok &&
			(strings.TrimSpace(config.Key) == "" || strings.TrimSpace(config.Value) == "") {
			return fmt.Errorf("materialized queued configuration change %s is incomplete", debugString(prompt.CommandID))
		}
	}
	return nil
}

// WorkerClock places the times in one answer of a worker on this host's clock.
// The worker read its clock after this host made the request and before the
// answer arrived, so each time is known only to within that exchange. Nothing
// is carried from one answer to the next. The zero value, for a worker too old
// to send its time, leaves every time as it is.
type WorkerClock struct {
	// earliest and latest are the bounds of this host's clock minus the
	// worker's.
	earliest, latest int64
}

// NewWorkerClock is the clock of a worker that read workerMs between sentMs
// and receivedMs. A sentMs that is too early or a receivedMs that is too late
// makes the bounds wider, never wrong.
func NewWorkerClock(sentMs, workerMs, receivedMs int64) WorkerClock {
	return WorkerClock{
		earliest: SaturatingSubInt64(sentMs, workerMs),
		latest:   SaturatingSubInt64(receivedMs, workerMs),
	}
}

// Earliest is the earliest this host's time can have been at workerMs.
func (c WorkerClock) Earliest(workerMs int64) int64 {
	return SaturatingAddInt64(workerMs, c.earliest)
}

// Latest is the latest this host's time can have been at workerMs.
func (c WorkerClock) Latest(workerMs int64) int64 {
	return SaturatingAddInt64(workerMs, c.latest)
}

// OnThisClock is the state with the times that are judged against this host's
// clock placed on it: when the harness was last heard from, since when the
// session is idle, when the turn, the step and the background work began, and
// when a provider retry is due. Each is the latest it can have been, so an age
// reads short, and the wait for a retry long, by at most the time the answer
// took. It is applied once, where a worker's state arrives; a state that is not
// sent again keeps its times.
func (s RelayOperationalState) OnThisClock(clock WorkerClock) RelayOperationalState {
	latest := func(at *int64) *int64 {
		if at == nil {
			return nil
		}
		local := clock.Latest(*at)
		return &local
	}
	var converted func(ActivityState) ActivityState
	converted = func(activity ActivityState) ActivityState {
		activity.StartedAtMs = latest(activity.StartedAtMs)
		activity.LastActivityAtMs = latest(activity.LastActivityAtMs)
		if activity.LastKnown != nil {
			known := converted(*activity.LastKnown)
			activity.LastKnown = &known
		}
		return activity
	}
	s.LastACPActivityAtMs = latest(s.LastACPActivityAtMs)
	s.IdleSinceMs = latest(s.IdleSinceMs)
	s.Activity = converted(s.Activity)

	// The receiver shares what its pointers and slices hold, so each is copied.
	if s.ActivePrompt != nil {
		prompt := *s.ActivePrompt
		prompt.StartedAtMs = clock.Latest(prompt.StartedAtMs)
		s.ActivePrompt = &prompt
	}
	if s.HarnessTurn != nil {
		turn := *s.HarnessTurn
		turn.StartedAtMs = clock.Latest(turn.StartedAtMs)
		s.HarnessTurn = &turn
	}
	if s.CapacityRetry != nil {
		retry := *s.CapacityRetry
		retry.RetryAtMs = clock.Latest(retry.RetryAtMs)
		s.CapacityRetry = &retry
	}
	s.ActivityTurnStartedAtMs = latest(s.ActivityTurnStartedAtMs)
	s.CurrentStepStartedAtMs = latest(s.CurrentStepStartedAtMs)
	s.ForegroundToolStartedAtMs = latest(s.ForegroundToolStartedAtMs)
	s.ToolsInFlight = slices.Clone(s.ToolsInFlight)
	for i := range s.ToolsInFlight {
		s.ToolsInFlight[i].StartedAtMs = clock.Latest(s.ToolsInFlight[i].StartedAtMs)
	}
	s.ScheduledWakes = slices.Clone(s.ScheduledWakes)
	for i := range s.ScheduledWakes {
		s.ScheduledWakes[i].NextFireAtMs = clock.Latest(s.ScheduledWakes[i].NextFireAtMs)
	}
	s.BackgroundCommands = slices.Clone(s.BackgroundCommands)
	for i := range s.BackgroundCommands {
		s.BackgroundCommands[i].StartedAtMs = clock.Latest(s.BackgroundCommands[i].StartedAtMs)
	}
	s.ActiveAgentTerminals = slices.Clone(s.ActiveAgentTerminals)
	for i := range s.ActiveAgentTerminals {
		s.ActiveAgentTerminals[i].StartedAtMs = clock.Latest(s.ActiveAgentTerminals[i].StartedAtMs)
	}
	s.ActiveUserShells = slices.Clone(s.ActiveUserShells)
	for i := range s.ActiveUserShells {
		s.ActiveUserShells[i].StartedAtMs = latest(s.ActiveUserShells[i].StartedAtMs)
	}
	return s
}

// ManagedSessionSnapshot is a materialized session paired with the live
// worker's relay state. The session manager hands this to every reader that
// needs both the durable projection and the connection's operational status.
type ManagedSessionSnapshot struct {
	Materialized MaterializedSession
	// Window is what Materialized.Transcript leaves out, and the facts that
	// live there. See ProjectionWindow.
	Window      ProjectionWindow
	Operational SharedSnapshot[RelayOperationalState]
	// OperationalArrivedAtMs is when Operational reached this host, on this
	// host's clock, as its times are. Nil when the worker is too old to send its
	// time, so that they are on its own clock. An equal state sent again keeps
	// the first arrival, so this alone does not make a new view.
	OperationalArrivedAtMs *int64
	// Clock places the times the worker recorded in Materialized on this
	// host's clock. It is the clock of the attach answer the snapshot was
	// caught up with, and it is not stored: every connection measures it
	// again. A new measurement alone does not make a new view.
	Clock WorkerClock
	// LatestCredentialSyncSignal is the newest relay event observed by this
	// live actor that asks for immediate credential reconciliation. This is
	// intentionally ephemeral: it avoids retaining raw replay pages or
	// rescanning projected history.
	LatestCredentialSyncSignal *CredentialSyncSignal
	// WorkerBuild is the worker-input compatibility identity reported in
	// hello. Nil when the connection did not come from a live worker or the
	// worker predates the field; either way the worker is not known to match
	// this controller.
	WorkerBuild *string
	// SubagentRequests is pending parent-tool work fetched from the target worker.
	SubagentRequests SharedSnapshot[[]SubagentToolRequest]
	// SubagentCompletions are compact completion receipts; full tool replies
	// remain worker-private.
	SubagentCompletions SharedSnapshot[[]SubagentCompletion]
	// SubagentPeerAcceptedRequests are requests a colocated target worker
	// already accepted while they remain queued. The daemon must keep their
	// mailbox route even before the target's relay protocol is published,
	// instead of falling back to a turn. A BTreeSet.
	SubagentPeerAcceptedRequests SharedSnapshot[map[string]struct{}]
	// SubagentQueueError: delegation transport failures do not make the
	// worker's controls unreachable.
	SubagentQueueError *string
}

// ProjectionWindow is what a projection's transcript window leaves out.
//
// A polled projection carries only the end of the transcript, because that
// is all any viewer shows and loading the rest is work proportional to
// history. Two facts a reader needs live outside that window: the
// provisional title comes from the first user message, and the newest turn
// start is outside it whenever a single turn is longer than the window. Both
// are read separately, with one indexed query each, rather than found by
// scanning.
//
// The unread event watermark is also retained here and restored from the
// stored summary ordinals when an actor reloads. A complete projection finds
// these facts in the items it already holds, via ProjectionWindowOf.
type ProjectionWindow struct {
	// LatestUnreadEventOrdinal is retained across actor trimming and restored
	// from stored projection rows. Clients consume served attention rather
	// than this daemon-local fact.
	LatestUnreadEventOrdinal *uint64 `json:"-"`
	// OmittedItems is the number of transcript items before the window. Zero
	// when the projection is whole.
	OmittedItems int `json:"omitted_items"`
	// ProvisionalTitle is the title derived from the first user message.
	ProvisionalTitle *string `json:"provisional_title"`
	// LatestTurnStartPosition is the position of the newest turn start — a
	// user message or the marker for a turn the harness began on its own —
	// whether or not it is in the window. Nil when the session has none.
	LatestTurnStartPosition *uint64 `json:"latest_turn_start_position"`
}

// Trim keeps the tail and complete turns containing unsettled content.
func (w *ProjectionWindow) Trim(session *MaterializedSession, target int) {
	observed := ProjectionWindowOf(session)
	w.LatestUnreadEventOrdinal = stateMaxOption(w.LatestUnreadEventOrdinal, observed.LatestUnreadEventOrdinal)
	if w.ProvisionalTitle == nil {
		w.ProvisionalTitle = observed.ProvisionalTitle
	}
	if observed.LatestTurnStartPosition != nil {
		w.LatestTurnStartPosition = observed.LatestTurnStartPosition
	}
	transcript := session.Transcript
	boundary := max(len(transcript)-max(target, 1), 0)
	if w.LatestTurnStartPosition != nil {
		for index, item := range transcript {
			if item.Position == *w.LatestTurnStartPosition {
				boundary = min(boundary, index)
				break
			}
		}
	}
	cut := 0
	for index := min(boundary+1, len(transcript)) - 1; index >= 0; index-- {
		if transcript[index].IsTurnStart() {
			cut = index
			break
		}
	}
	keep := make([]bool, cut)
	for start := 0; start < cut; {
		end := cut
		for i := start + 1; i < cut; i++ {
			if transcript[i].IsTurnStart() {
				end = i
				break
			}
		}
		unsettled := false
		for _, item := range transcript[start:end] {
			switch body := item.Body.(type) {
			case TranscriptBodyAgent:
				unsettled = body.Streaming
			case TranscriptBodyThought:
				unsettled = body.Streaming
			case TranscriptBodyTool:
				status, ok := body.Call.RawStatus()
				unsettled = ok && (status == "pending" || status == "in_progress")
			default:
			}
			if unsettled {
				break
			}
		}
		for i := start; i < end; i++ {
			keep[i] = unsettled
		}
		start = end
	}
	retained := transcript[:0:0]
	for index, item := range transcript {
		if index >= cut || keep[index] {
			retained = append(retained, item)
		} else {
			w.OmittedItems++
		}
	}
	session.Transcript = retained
}

// stateMaxOption is Option::max: None is less than any Some.
func stateMaxOption(a, b *uint64) *uint64 {
	if a == nil {
		return b
	}
	if b == nil || *a >= *b {
		return a
	}
	return b
}

// ProjectionWindowOf is the window of a projection that omits nothing.
func ProjectionWindowOf(session *MaterializedSession) ProjectionWindow {
	var window ProjectionWindow
	for _, item := range session.Transcript {
		if item.IsNonemptyAgentMessage() && item.LatestContentEventOrdinal != nil {
			ordinal := *item.LatestContentEventOrdinal
			window.LatestUnreadEventOrdinal = stateMaxOption(window.LatestUnreadEventOrdinal, &ordinal)
		}
	}
	for _, ordinal := range session.InterruptionEventOrdinals() {
		window.LatestUnreadEventOrdinal = stateMaxOption(window.LatestUnreadEventOrdinal, &ordinal)
	}
	if title, ok := transcriptProvisionalTitle(session.Transcript); ok {
		window.ProvisionalTitle = &title
	}
	for index := len(session.Transcript) - 1; index >= 0; index-- {
		if item := session.Transcript[index]; item.IsTurnStart() {
			position := item.Position
			window.LatestTurnStartPosition = &position
			break
		}
	}
	return window
}

// ResolvedTitle is the resolved session title when earlier messages are
// outside the tail.
func (w *ProjectionWindow) ResolvedTitle(materialized *MaterializedSession) (string, bool) {
	if materialized.SessionTitle != nil {
		if title, ok := NormalizeSessionTitle(*materialized.SessionTitle); ok {
			return title, true
		}
	}
	if w.ProvisionalTitle != nil {
		return *w.ProvisionalTitle, true
	}
	return queuedPromptsTitle(materialized.QueuedPrompts)
}

func (s *ManagedSessionSnapshot) ResolvedTitle() (string, bool) {
	return s.Window.ResolvedTitle(&s.Materialized)
}

// LatestCompletedTurnOrdinal is the position of the turn this session most
// recently finished, or false while it is still working. Same answer as the
// free LatestCompletedTurnOrdinal, from a position the window carries rather
// than a scan back through the transcript.
func (s *ManagedSessionSnapshot) LatestCompletedTurnOrdinal() (uint64, bool) {
	if _, idle := s.Materialized.Execution.(MaterializedExecutionStateIdle); !idle {
		return 0, false
	}
	if s.Window.LatestTurnStartPosition == nil {
		return 0, false
	}
	return *s.Window.LatestTurnStartPosition, true
}

// LatestCompletedTurnOrdinal is the position where the session's most
// recent finished turn began, or false while it is still working. A turn
// starts at a user message or at the marker for a turn the harness began on
// its own, so autonomous work is covered once it settles.
func LatestCompletedTurnOrdinal(session *MaterializedSession) (uint64, bool) {
	if _, idle := session.Execution.(MaterializedExecutionStateIdle); !idle {
		return 0, false
	}
	for index := len(session.Transcript) - 1; index >= 0; index-- {
		if item := session.Transcript[index]; item.IsTurnStart() {
			return item.Position, true
		}
	}
	return 0, false
}

func ValidateRelayEventDigest(digest, name string) error {
	valid := len(digest) == 64
	for i := 0; valid && i < len(digest); i++ {
		c := digest[i]
		valid = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
	}
	if !valid {
		return fmt.Errorf("%s must be a lowercase SHA-256 digest", name)
	}
	return nil
}

func ValidateRelayEventFrontier(ordinal uint64, digest, name string) error {
	if err := ValidateRelayEventDigest(digest, name); err != nil {
		return err
	}
	if (ordinal == 0) != (digest == RelayEventGenesisDigest) {
		return fmt.Errorf("%s has inconsistent ordinal %d and digest %s", name, ordinal, digest)
	}
	return nil
}

// AsStr is the persisted and wire spelling, matching the serde encoding.
func (s SessionState) AsStr() string { return string(s) }

// GoString is the derived Debug: the variant's name.
func (s SessionState) GoString() string {
	switch s {
	case SessionStateProvisioning:
		return "Provisioning"
	case SessionStateStartupCleanup:
		return "StartupCleanup"
	case SessionStateRunning:
		return "Running"
	case SessionStateDisconnected:
		return "Disconnected"
	case SessionStateCheckpointing:
		return "Checkpointing"
	case SessionStateClosing:
		return "Closing"
	case SessionStateDestroying:
		return "Destroying"
	case SessionStateStopped:
		return "Stopped"
	case SessionStateParked:
		return "Parked"
	case SessionStateLost:
		return "Lost"
	case SessionStateError:
		return "Error"
	case SessionStateDestroyedWithDataLoss:
		return "DestroyedWithDataLoss"
	}
	return string(s)
}

// DisplayLabel is the state as the dashboard names it, in the interface's
// language. Its English is GoString's, which the dashboard showed before it
// was translated; GoString stays the debug form.
func (s SessionState) DisplayLabel() string { return s.LabelMessage().In(l10n.Current()) }

// LabelMessage keeps the dashboard label in pieces for per-client notices.
func (s SessionState) LabelMessage() l10n.Message {
	switch s {
	case SessionStateProvisioning:
		return l10n.Msg("Provisioning")
	case SessionStateStartupCleanup:
		return l10n.Msg("StartupCleanup")
	case SessionStateRunning:
		return l10n.Msg("Running")
	case SessionStateDisconnected:
		return l10n.Msg("Disconnected")
	case SessionStateCheckpointing:
		return l10n.Msg("Checkpointing")
	case SessionStateClosing:
		return l10n.Msg("Closing")
	case SessionStateDestroying:
		return l10n.Msg("Destroying")
	case SessionStateStopped:
		return l10n.Msg("Stopped")
	case SessionStateParked:
		return l10n.Msg("Parked")
	case SessionStateLost:
		return l10n.Msg("Lost")
	case SessionStateError:
		return l10n.Msg("Error")
	case SessionStateDestroyedWithDataLoss:
		return l10n.Msg("DestroyedWithDataLoss")
	}
	return l10n.Msg("%s", s.AsStr())
}

// EndWords is the state a session ended in, for a sentence each reader words.
// Its English is the wire spelling.
func (s SessionState) EndWords() l10n.Message {
	switch s {
	case SessionStateStopped:
		return l10n.MsgC("session end", "stopped")
	case SessionStateParked:
		return l10n.MsgC("session end", "parked")
	case SessionStateLost:
		return l10n.MsgC("session end", "lost")
	case SessionStateError:
		return l10n.MsgC("session end", "error")
	case SessionStateDestroyedWithDataLoss:
		return l10n.MsgC("session end", "destroyed-with-data-loss")
	default:
		// A session does not end in any other state.
		return l10n.Msg("%s", s.AsStr())
	}
}

// Words is the state for a sentence each reader words, such as "session is
// %s". Its English is the wire spelling.
func (s SessionState) Words() l10n.Message {
	switch s {
	case SessionStateProvisioning:
		return l10n.MsgC("session state", "provisioning")
	case SessionStateStartupCleanup:
		return l10n.MsgC("session state", "startup-cleanup")
	case SessionStateRunning:
		return l10n.MsgC("session state", "running")
	case SessionStateDisconnected:
		return l10n.MsgC("session state", "disconnected")
	case SessionStateCheckpointing:
		return l10n.MsgC("session state", "checkpointing")
	case SessionStateClosing:
		return l10n.MsgC("session state", "closing")
	case SessionStateDestroying:
		return l10n.MsgC("session state", "destroying")
	case SessionStateStopped:
		return l10n.MsgC("session state", "stopped")
	case SessionStateParked:
		return l10n.MsgC("session state", "parked")
	case SessionStateLost:
		return l10n.MsgC("session state", "lost")
	case SessionStateError:
		return l10n.MsgC("session state", "error")
	case SessionStateDestroyedWithDataLoss:
		return l10n.MsgC("session state", "destroyed-with-data-loss")
	}
	return l10n.Msg("%s", s.AsStr())
}

// SessionStateFromStored reads a stored spelling. Rows written before the
// verb was renamed still say "archived".
func SessionStateFromStored(value string) (SessionState, bool) {
	switch value {
	case "archived":
		return SessionStateStopped, true
	case "provisioning", "startup-cleanup", "running", "disconnected", "checkpointing",
		"closing", "destroying", "stopped", "parked", "lost", "error", "destroyed-with-data-loss":
		return SessionState(value), true
	}
	return "", false
}

// TransitionKind: recovery without a live operation still hides an
// unfinished target transition. Ordinary checkpoints and reconnects
// deliberately keep their conversation visible.
func (s SessionState) TransitionKind() (SessionTransitionKind, bool) {
	switch s {
	case SessionStateProvisioning:
		return SessionTransitionKindStarting, true
	case SessionStateStartupCleanup:
		return SessionTransitionKindStopping, true
	case SessionStateClosing:
		return SessionTransitionKindSuspending, true
	case SessionStateDestroying:
		return SessionTransitionKindDestroying, true
	default:
		return "", false
	}
}

// IsActive is true while the session still belongs on the dashboard.
// Closing and Checkpointing stay active on purpose: a stop that has not
// produced a verified checkpoint must not make its row disappear. A Parked
// sub-agent is active too: it is still its parent's child, still listed,
// and its parent's suspend, destroy or workspace close must still end it.
// Code that needs a live worker must ask HasLiveWorker.
func (s SessionState) IsActive() bool {
	switch s {
	case SessionStateProvisioning, SessionStateStartupCleanup, SessionStateRunning,
		SessionStateDisconnected, SessionStateCheckpointing, SessionStateClosing,
		SessionStateDestroying, SessionStateParked, SessionStateError:
		return true
	default:
		return false
	}
}

// HasRelayActor reports whether the session manager drives the worker of a
// session in this state, provided the session has a target: see
// SessionRecord.HasPollableTarget. sessionruntime.SessionTargetIsPollable says
// why the other active states have no actor.
func (s SessionState) HasRelayActor() bool {
	switch s {
	case SessionStateRunning, SessionStateDisconnected, SessionStateCheckpointing, SessionStateClosing:
		return true
	default:
		return false
	}
}

// RemovedHostOutcome is the only rule for which sessions leave their state when
// their host is removed from configuration, and for the state they enter.
//
// Lost keeps the target and every recovery copy. A sub-agent becomes Lost from
// Error too, because an Error record with a target still asks for its worker to
// be stopped, and that host can never answer. A top-level Error session already
// shows its failure and can be resumed, so it stays as it is.
func RemovedHostOutcome(state SessionState, isSubagent, hasRecoveryCopy bool) (SessionState, bool) {
	switch state {
	case SessionStateRunning, SessionStateDisconnected, SessionStateParked, SessionStateStartupCleanup:
		if hasRecoveryCopy && !isSubagent {
			return SessionStateError, true
		}
		return SessionStateLost, true
	case SessionStateError:
		return SessionStateLost, isSubagent
	default:
		return "", false
	}
}

// AdmitsRestart reports whether a session in this state may be asked to
// restart its agent. Restart replaces the worker through the session's relay
// actor, or wakes a parked session. A stopped record can still name its target
// while cleanup is deferred, so the target does not answer this. The published
// offer and the daemon's admission both ask here.
func (s SessionState) AdmitsRestart() bool {
	return s.HasRelayActor() || s == SessionStateParked
}

// HeldContainerUpgradeRefusal is the answer to every action on a session whose
// teardown began under a kept container upgrade (store.SessionRecoveryHold):
// only Destroy can go on.
func HeldContainerUpgradeRefusal(sessionID string) Refusal {
	return RefusalPreconditionf("Cleanup of this session has begun with its container upgrade kept, so the session cannot be resumed, restarted, moved or upgraded. Finish removing it with `%s`.", MjCommand("destroy --session "+sessionID)).Final()
}

// ContainerUpgradeInProgressRefusal is the answer while a committed container
// upgrade is running: it is not stopped, so no recovery applies yet.
func ContainerUpgradeInProgressRefusal() Refusal {
	return RefusalPreconditionf("This session's container upgrade is in progress. Wait for it to finish.")
}

// CommittedContainerUpgradeRefusal is the answer to every action other than
// the upgrade's retry and Destroy on a session whose container upgrade
// committed and stopped and that no teardown holds.
func CommittedContainerUpgradeRefusal(sessionID string) Refusal {
	return RefusalPreconditionf("This session's container upgrade stopped after it committed, and its source and storage are kept. Retry the upgrade, or remove the session with `%s`.", MjCommand("destroy --session "+sessionID)).Final()
}

// RecoveryHold determines which actions remain after a container upgrade
// or Destroy. The store publishes the same decision it uses at admission.
type RecoveryHold string

const (
	RecoveryHoldNone             RecoveryHold = ""
	RecoveryHoldCommittedUpgrade RecoveryHold = "committed"
	RecoveryHoldHeldUpgrade      RecoveryHold = "held"
	RecoveryHoldFailedDestroy    RecoveryHold = "failed_destroy"
)

func (d RecoveryHold) DestroyOnly() bool {
	return d == RecoveryHoldHeldUpgrade || d == RecoveryHoldFailedDestroy
}

// Refusal explains why the session cannot resume or restart.
func (d RecoveryHold) Refusal(id string, transition *SessionTransitionKind) (Refusal, bool) {
	switch d {
	case RecoveryHoldFailedDestroy:
		return RefusalPreconditionf("Destroy has already begun. Finish removing this session with `%s`.", MjCommand("destroy --session "+id)).Final(), true
	case RecoveryHoldNone:
	case RecoveryHoldHeldUpgrade:
		return HeldContainerUpgradeRefusal(id), true
	case RecoveryHoldCommittedUpgrade:
		if transition != nil {
			return ContainerUpgradeInProgressRefusal(), true
		}
		return CommittedContainerUpgradeRefusal(id), true
	}
	return Refusal{}, false
}

// RestartRefusal is why a session whose state does not admit a Restart cannot
// take one, and what to do instead. failedLaunch is whether the session is a
// failed first launch, which Resume runs again; hasResumeSource is
// SessionRecord.HasResumeSource. Resume takes a StartupCleanup session only as
// a failed first launch, so a recovery copy counts there only once cleanup has
// turned the session into an Error.
func RestartRefusal(sessionID string, state SessionState, failedLaunch, hasResumeSource bool) Refusal {
	canResume := failedLaunch || hasResumeSource
	switch {
	case state == SessionStateProvisioning:
		return RefusalPreconditionf("This session is still starting, so it has no agent to restart yet. Wait for it to start, then retry.")
	case state == SessionStateStartupCleanup && !failedLaunch:
		return RefusalPreconditionf("This session failed to start, and Mjolnir is still cleaning up after it, so it has no agent to restart. Wait for the cleanup to finish, then try again.")
	case canResume && (state == SessionStateError || state == SessionStateStartupCleanup):
		return RefusalPreconditionf("This session failed, so it has no running agent to restart. Resume it with `%s`.", MjCommand("resume --session "+sessionID)).Final()
	case canResume && state == SessionStateStopped:
		return RefusalPreconditionf("This session is suspended, so it has no running agent to restart. Resume it with `%s`.", MjCommand("resume --session "+sessionID)).Final()
	case canResume && state == SessionStateLost:
		return RefusalPreconditionf("This session was lost, so it has no running agent to restart. Resume it with `%s`.", MjCommand("resume --session "+sessionID)).Final()
	default:
		return RefusalPreconditionf("This session is not running and cannot be resumed, so it has no agent to restart. Remove it with `%s`.", MjCommand("destroy --session "+sessionID)).Final()
	}
}

// Older session failures and notices store the recovery command inside the
// format. Keep their translations when the reader opens that history.
var (
	_ = l10n.Msg("Cleanup of this session has begun with its container upgrade kept, so the session cannot be resumed, restarted, moved or upgraded. Finish removing it with `mj destroy --session %s`.", "")
	_ = l10n.Msg("This session's container upgrade stopped after it committed, and its source and storage are kept. Retry the upgrade, or remove the session with `mj destroy --session %s`.", "")
	_ = l10n.Msg("Destroy has already begun. Finish removing this session with `mj destroy --session %s`.", "")
	_ = l10n.Msg("This session failed, so it has no running agent to restart. Resume it with `mj resume --session %s`.", "")
	_ = l10n.Msg("This session is suspended, so it has no running agent to restart. Resume it with `mj resume --session %s`.", "")
	_ = l10n.Msg("This session was lost, so it has no running agent to restart. Resume it with `mj resume --session %s`.", "")
	_ = l10n.Msg("This session is not running and cannot be resumed, so it has no agent to restart. Remove it with `mj destroy --session %s`.", "")
)

// CanReceiveChildWork reports whether a managed child in this state can
// still be given work: not failed, lost, stopped or on its way out. A
// parked child wakes for it.
func (s SessionState) CanReceiveChildWork() bool {
	switch s {
	case SessionStateProvisioning, SessionStateRunning, SessionStateDisconnected,
		SessionStateCheckpointing, SessionStateParked:
		return true
	default:
		return false
	}
}

// HasLiveWorker is true while the session may have a worker process tree on
// its target, including one still being started or torn down: the states in
// which a sub-agent counts against its parent's cap.
// AdmitsWorkerUpgrade reports whether a session in this state may have its
// worker replaced by the background upgrade. A running session may. A worker
// whose events failed verification (unverified) may also be replaced under a
// Disconnected record, because that failed attachment is what keeps the
// session from reaching Running. The upgrade's scheduling and its durable
// re-check both ask this, so they cannot disagree.
func (s SessionState) AdmitsWorkerUpgrade(unverified bool) bool {
	return s == SessionStateRunning || (unverified && s == SessionStateDisconnected)
}

func (s SessionState) HasLiveWorker() bool {
	switch s {
	case SessionStateProvisioning, SessionStateStartupCleanup, SessionStateRunning,
		SessionStateDisconnected, SessionStateCheckpointing, SessionStateClosing,
		SessionStateDestroying:
		return true
	default:
		return false
	}
}

// PodmanWorkspaceLocator records where a Podman session's workspace lives.
// Tag "kind", kebab-case; the Rust default is ContainerLayer.
//
//sumtype:decl
type PodmanWorkspaceLocator interface {
	isPodmanWorkspaceLocator()
}

type PodmanWorkspaceLocatorContainerLayer struct{}

type PodmanWorkspaceLocatorVolume struct {
	Name string `json:"name"`
}

type PodmanWorkspaceLocatorHostPath struct {
	Path     string   `json:"path"`
	Helper   []string `json:"helper"`
	Resource string   `json:"resource"`
}

func (PodmanWorkspaceLocatorContainerLayer) isPodmanWorkspaceLocator() {}
func (PodmanWorkspaceLocatorVolume) isPodmanWorkspaceLocator()         {}
func (PodmanWorkspaceLocatorHostPath) isPodmanWorkspaceLocator()       {}

func (PodmanWorkspaceLocatorContainerLayer) MarshalJSON() ([]byte, error) {
	return stateMarshalTagged("kind", "container-layer", nil)
}

func (v PodmanWorkspaceLocatorVolume) MarshalJSON() ([]byte, error) {
	type plain PodmanWorkspaceLocatorVolume
	return stateMarshalTagged("kind", "volume", plain(v))
}

func (v PodmanWorkspaceLocatorHostPath) MarshalJSON() ([]byte, error) {
	type plain PodmanWorkspaceLocatorHostPath
	if v.Helper == nil {
		v.Helper = []string{}
	}
	return stateMarshalTagged("kind", "host-path", plain(v))
}

func unmarshalPodmanWorkspaceLocator(data []byte) (PodmanWorkspaceLocator, error) {
	tag, err := stateTag(data, "kind")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "container-layer":
		return PodmanWorkspaceLocatorContainerLayer{}, nil
	case "volume":
		type plain PodmanWorkspaceLocatorVolume
		value, err := stateVariant[plain, plain](data)
		return PodmanWorkspaceLocatorVolume(value), err
	case "host-path":
		type plain PodmanWorkspaceLocatorHostPath
		value, err := stateVariant[plain, plain](data)
		return PodmanWorkspaceLocatorHostPath(value), err
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// UnmarshalPodmanWorkspaceLocatorJSON decodes a PodmanWorkspaceLocator for
// other packages (the store keeps one in session_targets.workspace_storage).
func UnmarshalPodmanWorkspaceLocatorJSON(data []byte) (PodmanWorkspaceLocator, error) {
	return unmarshalPodmanWorkspaceLocator(data)
}

// statePodmanStorage resolves a decoded workspace_storage field, which
// defaults to the container layer when absent.
func statePodmanStorage(field stateUnionJSON[PodmanWorkspaceLocator]) PodmanWorkspaceLocator {
	if field.V == nil {
		return PodmanWorkspaceLocatorContainerLayer{}
	}
	return field.V
}

// TargetLocator records the physical placement of a session's worker. Tag
// "kind", kebab-case.
//
//sumtype:decl
type TargetLocator interface {
	isTargetLocator()
	// CpuContainerScope is the physical accounting identity: engine, SSH
	// destination (nil for local), container.
	CpuContainerScope() (engine string, host *string, container string, ok bool)
	// SharesCpuContainer: same physical accounting scope, including after an
	// owner moves targets.
	SharesCpuContainer(other TargetLocator) bool
	// CpuAccounting: container placement includes borrowed workers: each can
	// survive its owner moving.
	CpuAccounting() CpuAccountingMode
	// OwnsContainer reports whether this locator owns a container rather
	// than borrowing one.
	OwnsContainer() bool
	// SkillsScope: only localhost sessions can use the daemon host's CLI and config.
	SkillsScope() SkillsScope
	// SameResource: physical identity ignores borrowing, SSH discovery and
	// storage metadata.
	SameResource(other TargetLocator) bool
	// validate checks the locator against the session id. hostOS is the
	// operating system of the SSH host the session's runtime reached: it says
	// whether `\` separates a bare SSH workspace.
	validate(sessionID string, hostOS SshHostOs) error
}

type TargetLocatorLocalBare struct {
	WorkerRoot string `json:"worker_root"`
}

type TargetLocatorLocalPodman struct {
	ContainerID      string                 `json:"container_id"`
	WorkspaceStorage PodmanWorkspaceLocator `json:"workspace_storage"`
	// BorrowedFrom is the session that owns the container when this locator
	// is a sub-agent child borrowing its parent's container; nil when the
	// session owns the container itself.
	BorrowedFrom *string `json:"borrowed_from,omitempty"`
}

type TargetLocatorLocalDocker struct {
	ContainerID string `json:"container_id"`
	// BorrowedFrom: see TargetLocatorLocalPodman.
	BorrowedFrom *string `json:"borrowed_from,omitempty"`
}

type TargetLocatorAppleContainer struct {
	ContainerID string `json:"container_id"`
	// BorrowedFrom: see TargetLocatorLocalPodman.
	BorrowedFrom *string `json:"borrowed_from,omitempty"`
}

type TargetLocatorAwsEc2 struct {
	InstanceID string  `json:"instance_id"`
	Address    *string `json:"address,omitempty"`
}

// TargetLocatorSshHostBare is a bare worker on an SSH host whose data
// layout is rooted at DataRoot.
type TargetLocatorSshHostBare struct {
	Host     string `json:"host"`
	DataRoot string `json:"data_root"`
}

type TargetLocatorSshBare struct {
	Host      string  `json:"host"`
	Workspace string  `json:"workspace"`
	WorkerID  *string `json:"worker_id,omitempty"`
}

type TargetLocatorSshPodman struct {
	Host             string                 `json:"host"`
	ContainerID      string                 `json:"container_id"`
	WorkspaceStorage PodmanWorkspaceLocator `json:"workspace_storage"`
	// BorrowedFrom: see TargetLocatorLocalPodman.
	BorrowedFrom *string `json:"borrowed_from,omitempty"`
}

type TargetLocatorSshDocker struct {
	Host        string `json:"host"`
	ContainerID string `json:"container_id"`
	// BorrowedFrom: see TargetLocatorLocalPodman.
	BorrowedFrom *string `json:"borrowed_from,omitempty"`
}

type TargetLocatorSshAppleContainer struct {
	Host        string `json:"host"`
	ContainerID string `json:"container_id"`
	// BorrowedFrom: see TargetLocatorLocalPodman.
	BorrowedFrom *string `json:"borrowed_from,omitempty"`
}

// TargetLocatorSshNitro is a Nitro Sandbox (a Firecracker microVM) on an EC2
// host reached over SSH. The workspace is always a named volume the host
// engine owns, so unlike Podman there is no workspace storage to record.
type TargetLocatorSshNitro struct {
	Host        string `json:"host"`
	ContainerID string `json:"container_id"`
	// BorrowedFrom is the session that owns the sandbox when this locator is
	// a sub-agent child borrowing its parent's sandbox; nil when the session
	// owns the sandbox itself.
	BorrowedFrom *string `json:"borrowed_from,omitempty"`
}

func (TargetLocatorLocalBare) isTargetLocator()         {}
func (TargetLocatorLocalPodman) isTargetLocator()       {}
func (TargetLocatorLocalDocker) isTargetLocator()       {}
func (TargetLocatorAppleContainer) isTargetLocator()    {}
func (TargetLocatorAwsEc2) isTargetLocator()            {}
func (TargetLocatorSshHostBare) isTargetLocator()       {}
func (TargetLocatorSshBare) isTargetLocator()           {}
func (TargetLocatorSshPodman) isTargetLocator()         {}
func (TargetLocatorSshDocker) isTargetLocator()         {}
func (TargetLocatorSshAppleContainer) isTargetLocator() {}
func (TargetLocatorSshNitro) isTargetLocator()          {}

func (v TargetLocatorLocalBare) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorLocalBare
	return stateMarshalTagged("kind", "local-bare", plain(v))
}

func (v TargetLocatorLocalPodman) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorLocalPodman
	if v.WorkspaceStorage == nil {
		v.WorkspaceStorage = PodmanWorkspaceLocatorContainerLayer{}
	}
	return stateMarshalTagged("kind", "local-podman", plain(v))
}

func (v TargetLocatorLocalDocker) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorLocalDocker
	return stateMarshalTagged("kind", "local-docker", plain(v))
}

func (v TargetLocatorAppleContainer) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorAppleContainer
	return stateMarshalTagged("kind", "apple-container", plain(v))
}

func (v TargetLocatorAwsEc2) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorAwsEc2
	return stateMarshalTagged("kind", "aws-ec2", plain(v))
}

func (v TargetLocatorSshHostBare) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorSshHostBare
	return stateMarshalTagged("kind", "ssh-host-bare", plain(v))
}

func (v TargetLocatorSshBare) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorSshBare
	return stateMarshalTagged("kind", "ssh-bare", plain(v))
}

func (v TargetLocatorSshPodman) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorSshPodman
	if v.WorkspaceStorage == nil {
		v.WorkspaceStorage = PodmanWorkspaceLocatorContainerLayer{}
	}
	return stateMarshalTagged("kind", "ssh-podman", plain(v))
}

func (v TargetLocatorSshDocker) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorSshDocker
	return stateMarshalTagged("kind", "ssh-docker", plain(v))
}

func (v TargetLocatorSshAppleContainer) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorSshAppleContainer
	return stateMarshalTagged("kind", "ssh-apple-container", plain(v))
}

func (v TargetLocatorSshNitro) MarshalJSON() ([]byte, error) {
	type plain TargetLocatorSshNitro
	return stateMarshalTagged("kind", "ssh-nitro", plain(v))
}

func (v *TargetLocatorLocalPodman) UnmarshalJSON(data []byte) error {
	type plain TargetLocatorLocalPodman
	aux := struct {
		*plain
		WorkspaceStorage stateUnionJSON[PodmanWorkspaceLocator] `json:"workspace_storage"`
	}{plain: (*plain)(v)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	v.WorkspaceStorage = statePodmanStorage(aux.WorkspaceStorage)
	return nil
}

func (v *TargetLocatorSshPodman) UnmarshalJSON(data []byte) error {
	type plain TargetLocatorSshPodman
	aux := struct {
		*plain
		WorkspaceStorage stateUnionJSON[PodmanWorkspaceLocator] `json:"workspace_storage"`
	}{plain: (*plain)(v)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	v.WorkspaceStorage = statePodmanStorage(aux.WorkspaceStorage)
	return nil
}

func unmarshalTargetLocator(data []byte) (TargetLocator, error) {
	tag, err := stateTag(data, "kind")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "local-bare":
		return stateVariant[TargetLocatorLocalBare, TargetLocator](data)
	case "local-podman":
		var value TargetLocatorLocalPodman
		err := json.Unmarshal(data, &value)
		return value, err
	case "local-docker":
		return stateVariant[TargetLocatorLocalDocker, TargetLocator](data)
	case "apple-container":
		return stateVariant[TargetLocatorAppleContainer, TargetLocator](data)
	case "aws-ec2":
		return stateVariant[TargetLocatorAwsEc2, TargetLocator](data)
	case "ssh-host-bare":
		return stateVariant[TargetLocatorSshHostBare, TargetLocator](data)
	case "ssh-bare":
		return stateVariant[TargetLocatorSshBare, TargetLocator](data)
	case "ssh-podman":
		var value TargetLocatorSshPodman
		err := json.Unmarshal(data, &value)
		return value, err
	case "ssh-docker":
		return stateVariant[TargetLocatorSshDocker, TargetLocator](data)
	case "ssh-apple-container":
		return stateVariant[TargetLocatorSshAppleContainer, TargetLocator](data)
	case "ssh-nitro":
		return stateVariant[TargetLocatorSshNitro, TargetLocator](data)
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// UnmarshalTargetLocator decodes a serialized TargetLocator.
func UnmarshalTargetLocator(data []byte) (TargetLocator, error) { return unmarshalTargetLocator(data) }

func targetLocatorCpuContainerScope(l TargetLocator) (string, *string, string, bool) {
	switch v := l.(type) {
	case TargetLocatorLocalPodman:
		return "podman", nil, v.ContainerID, true
	case TargetLocatorLocalDocker:
		return "docker", nil, v.ContainerID, true
	case TargetLocatorAppleContainer:
		return "apple", nil, v.ContainerID, true
	case TargetLocatorSshPodman:
		return "podman", &v.Host, v.ContainerID, true
	case TargetLocatorSshDocker:
		return "docker", &v.Host, v.ContainerID, true
	case TargetLocatorSshAppleContainer:
		return "apple", &v.Host, v.ContainerID, true
	case TargetLocatorSshNitro:
		return "nitro", &v.Host, v.ContainerID, true
	default:
		return "", nil, "", false
	}
}

func targetLocatorSharesCpuContainer(l, other TargetLocator) bool {
	engine, host, container, ok := l.CpuContainerScope()
	if !ok || other == nil {
		return false
	}
	otherEngine, otherHost, otherContainer, otherOK := other.CpuContainerScope()
	sameHost := (host == nil && otherHost == nil) || (host != nil && otherHost != nil && *host == *otherHost)
	return otherOK && engine == otherEngine && sameHost && container == otherContainer
}

func targetLocatorCpuAccounting(l TargetLocator) CpuAccountingMode {
	if _, _, _, ok := l.CpuContainerScope(); ok {
		return CpuAccountingModeContainer
	}
	return CpuAccountingModeProcessTree
}

func targetLocatorOwnsContainer(l TargetLocator) bool {
	switch v := l.(type) {
	case TargetLocatorLocalPodman:
		return v.BorrowedFrom == nil
	case TargetLocatorLocalDocker:
		return v.BorrowedFrom == nil
	case TargetLocatorAppleContainer:
		return v.BorrowedFrom == nil
	case TargetLocatorSshPodman:
		return v.BorrowedFrom == nil
	case TargetLocatorSshDocker:
		return v.BorrowedFrom == nil
	case TargetLocatorSshAppleContainer:
		return v.BorrowedFrom == nil
	case TargetLocatorSshNitro:
		return v.BorrowedFrom == nil
	case TargetLocatorLocalBare, TargetLocatorSshBare, TargetLocatorSshHostBare, TargetLocatorAwsEc2:
		return false
	}
	panic(fmt.Sprintf("unclassified target locator %T", l))
}

// TargetLocatorIsBare is whether a session runs on a machine directly. It is
// false while no placement is recorded.
func TargetLocatorIsBare(l TargetLocator) bool {
	switch l.(type) {
	case TargetLocatorLocalBare, TargetLocatorSshBare, TargetLocatorSshHostBare:
		return true
	case nil, TargetLocatorLocalPodman, TargetLocatorLocalDocker, TargetLocatorAppleContainer,
		TargetLocatorSshPodman, TargetLocatorSshDocker, TargetLocatorSshAppleContainer,
		TargetLocatorSshNitro, TargetLocatorAwsEc2:
		return false
	}
	panic(fmt.Sprintf("unclassified target locator %T", l))
}

func targetLocatorSkillsScope(l TargetLocator) SkillsScope {
	if _, ok := l.(TargetLocatorLocalBare); ok {
		return SkillsScopeLocalhost
	}
	return SkillsScopeIsolated
}

func targetLocatorValidate(l TargetLocator, sessionID string, hostOS SshHostOs) error {
	emptyContainer := errors.New("target locator has an empty container id")
	blank := func(text string) bool { return strings.TrimSpace(text) == "" }
	switch v := l.(type) {
	case TargetLocatorLocalBare:
		// The worker root is a path on this machine: `C:\...` on Windows.
		if !filepath.IsAbs(v.WorkerRoot) || statePathHasParentDir(v.WorkerRoot) || !statePathEndsWith(v.WorkerRoot, sessionID) {
			return errors.New("local bare worker root must be an absolute safe path ending in the session id")
		}
	case TargetLocatorLocalPodman:
		if blank(v.ContainerID) {
			return emptyContainer
		}
	case TargetLocatorLocalDocker:
		if blank(v.ContainerID) {
			return emptyContainer
		}
	case TargetLocatorAppleContainer:
		if blank(v.ContainerID) {
			return emptyContainer
		}
	case TargetLocatorAwsEc2:
		if blank(v.InstanceID) {
			return errors.New("target locator has an empty AWS instance id")
		}
	case TargetLocatorSshHostBare:
		if blank(v.Host) || strings.HasPrefix(v.Host, "-") {
			return errors.New("host-bare SSH target locator has an invalid host")
		}
		if err := ValidateHostBare(v.DataRoot, sessionID); err != nil {
			return err
		}
	case TargetLocatorSshBare:
		if blank(v.Host) {
			return errors.New("bare SSH target locator has an empty host")
		}
		// A Windows host spells its workspace with `\`; on a POSIX host `\` is
		// an ordinary file name character.
		unsafePath := v.Workspace == "" || HasParentDirForSSH(hostOS, v.Workspace)
		if v.WorkerID != nil {
			// A sub-agent child works in its parent's workspace under its
			// own worker identity, as cleanup also requires.
			if *v.WorkerID != sessionID {
				return errors.New("bare SSH target locator's worker identity does not match the session id")
			}
			if unsafePath {
				return errors.New("bare SSH target locator must have a safe workspace path")
			}
		} else if last, ok := lastNonEmptyPart(v.Workspace, hostOS); unsafePath || !ok || last != sessionID {
			return errors.New("bare SSH target locator must be a safe path ending in the session id")
		}
	case TargetLocatorSshPodman:
		if blank(v.ContainerID) {
			return emptyContainer
		}
		if blank(v.Host) {
			return errors.New("SSH Podman target locator has an empty host")
		}
	case TargetLocatorSshDocker:
		if blank(v.ContainerID) {
			return emptyContainer
		}
		if blank(v.Host) {
			return errors.New("SSH Docker target locator has an empty host")
		}
	case TargetLocatorSshAppleContainer:
		if blank(v.ContainerID) {
			return emptyContainer
		}
		if blank(v.Host) {
			return errors.New("SSH Apple container target locator has an empty host")
		}
	case TargetLocatorSshNitro:
		if blank(v.ContainerID) {
			return emptyContainer
		}
		if blank(v.Host) {
			return errors.New("SSH Nitro target locator has an empty host")
		}
	}
	return nil
}

// lastNonEmptyPart is the last non-empty name of a bare SSH workspace, split
// on `/`, and on `\` too for a Windows host.
func lastNonEmptyPart(workspace string, hostOS SshHostOs) (string, bool) {
	parts := strings.FieldsFunc(workspace, func(r rune) bool { return r == '/' || (hostOS.IsWindows() && r == '\\') })
	if len(parts) == 0 {
		return "", false
	}
	return parts[len(parts)-1], true
}

// statePathComponents is a path's components as Rust's Path::components
// yields them: the root as "/", "." dropped, ".." kept.
func statePathComponents(path string) []string {
	separator := func(r rune) bool { return r == '/' || (runtime.GOOS == "windows" && r == '\\') }
	var components []string
	if path != "" && separator(rune(path[0])) {
		components = append(components, "/")
	}
	for index, part := range strings.FieldsFunc(path, separator) {
		if part == "." && !(index == 0 && components == nil && strings.HasPrefix(path, ".")) {
			continue
		}
		components = append(components, part)
	}
	return components
}

func statePathHasParentDir(path string) bool {
	return slices.Contains(statePathComponents(path), "..")
}

// statePathEndsWith is Path::ends_with: child's components end path's.
func statePathEndsWith(path, child string) bool {
	parts, tail := statePathComponents(path), statePathComponents(child)
	return len(tail) <= len(parts) && slices.Equal(parts[len(parts)-len(tail):], tail)
}

// statePathStripPrefix is Path::strip_prefix, by components.
func statePathStripPrefix(path, base string) ([]string, bool) {
	parts, prefix := statePathComponents(path), statePathComponents(base)
	if len(prefix) > len(parts) || !slices.Equal(parts[:len(prefix)], prefix) {
		return nil, false
	}
	return parts[len(prefix):], true
}

// PathComponents is the text of each of a path's components as Rust's
// Path::components yields them (pathComponents): on Windows a drive or UNC
// prefix first, then the root separator, a leading "." of a relative path,
// ".." and the normal names.
func PathComponents(path string) []string {
	components := pathComponents(path)
	texts := make([]string, 0, len(components))
	for _, component := range components {
		texts = append(texts, component.text)
	}
	return texts
}

// PathEqual is Rust's Path equality: the same components.
func PathEqual(a, b string) bool { return statePathEqual(a, b) }

// statePathEqual is PathBuf equality, by components.
func statePathEqual(a, b string) bool {
	// Identical text has identical components. Callers such as the session
	// manager's actor lookup compare a path with itself on every lookup, and
	// splitting both sides allocated gigabytes a minute on a busy daemon.
	if a == b {
		return true
	}
	return slices.Equal(statePathComponents(a), statePathComponents(b))
}

func targetLocatorSameResource(l, other TargetLocator) bool {
	switch left := l.(type) {
	case TargetLocatorLocalBare:
		right, ok := other.(TargetLocatorLocalBare)
		return ok && statePathEqual(left.WorkerRoot, right.WorkerRoot)
	case TargetLocatorLocalPodman:
		right, ok := other.(TargetLocatorLocalPodman)
		return ok && left.ContainerID == right.ContainerID
	case TargetLocatorLocalDocker:
		right, ok := other.(TargetLocatorLocalDocker)
		return ok && left.ContainerID == right.ContainerID
	case TargetLocatorAppleContainer:
		right, ok := other.(TargetLocatorAppleContainer)
		return ok && left.ContainerID == right.ContainerID
	case TargetLocatorSshAppleContainer:
		right, ok := other.(TargetLocatorSshAppleContainer)
		return ok && left.Host == right.Host && left.ContainerID == right.ContainerID
	case TargetLocatorAwsEc2:
		right, ok := other.(TargetLocatorAwsEc2)
		return ok && left.InstanceID == right.InstanceID
	case TargetLocatorSshHostBare:
		right, ok := other.(TargetLocatorSshHostBare)
		return ok && left.Host == right.Host && statePathEqual(left.DataRoot, right.DataRoot)
	case TargetLocatorSshBare:
		right, ok := other.(TargetLocatorSshBare)
		return ok && left.Host == right.Host && statePathEqual(left.Workspace, right.Workspace)
	case TargetLocatorSshPodman:
		right, ok := other.(TargetLocatorSshPodman)
		return ok && left.Host == right.Host && left.ContainerID == right.ContainerID
	case TargetLocatorSshDocker:
		right, ok := other.(TargetLocatorSshDocker)
		return ok && left.Host == right.Host && left.ContainerID == right.ContainerID
	case TargetLocatorSshNitro:
		right, ok := other.(TargetLocatorSshNitro)
		return ok && left.Host == right.Host && left.ContainerID == right.ContainerID
	}
	return false
}

func (v TargetLocatorLocalBare) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorLocalPodman) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorLocalDocker) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorAppleContainer) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorAwsEc2) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorSshHostBare) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorSshBare) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorSshPodman) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorSshDocker) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorSshAppleContainer) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}
func (v TargetLocatorSshNitro) CpuContainerScope() (string, *string, string, bool) {
	return targetLocatorCpuContainerScope(v)
}

func (v TargetLocatorLocalBare) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorLocalPodman) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorLocalDocker) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorAppleContainer) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorAwsEc2) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorSshHostBare) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorSshBare) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorSshPodman) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorSshDocker) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorSshAppleContainer) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}
func (v TargetLocatorSshNitro) SharesCpuContainer(o TargetLocator) bool {
	return targetLocatorSharesCpuContainer(v, o)
}

func (v TargetLocatorLocalBare) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorLocalPodman) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorLocalDocker) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorAppleContainer) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorAwsEc2) CpuAccounting() CpuAccountingMode { return targetLocatorCpuAccounting(v) }
func (v TargetLocatorSshHostBare) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorSshBare) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorSshPodman) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorSshDocker) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorSshAppleContainer) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}
func (v TargetLocatorSshNitro) CpuAccounting() CpuAccountingMode {
	return targetLocatorCpuAccounting(v)
}

func (v TargetLocatorLocalBare) OwnsContainer() bool         { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorLocalPodman) OwnsContainer() bool       { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorLocalDocker) OwnsContainer() bool       { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorAppleContainer) OwnsContainer() bool    { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorAwsEc2) OwnsContainer() bool            { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorSshHostBare) OwnsContainer() bool       { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorSshBare) OwnsContainer() bool           { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorSshPodman) OwnsContainer() bool         { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorSshDocker) OwnsContainer() bool         { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorSshAppleContainer) OwnsContainer() bool { return targetLocatorOwnsContainer(v) }
func (v TargetLocatorSshNitro) OwnsContainer() bool          { return targetLocatorOwnsContainer(v) }

func (v TargetLocatorLocalBare) SkillsScope() SkillsScope         { return targetLocatorSkillsScope(v) }
func (v TargetLocatorLocalPodman) SkillsScope() SkillsScope       { return targetLocatorSkillsScope(v) }
func (v TargetLocatorLocalDocker) SkillsScope() SkillsScope       { return targetLocatorSkillsScope(v) }
func (v TargetLocatorAppleContainer) SkillsScope() SkillsScope    { return targetLocatorSkillsScope(v) }
func (v TargetLocatorAwsEc2) SkillsScope() SkillsScope            { return targetLocatorSkillsScope(v) }
func (v TargetLocatorSshHostBare) SkillsScope() SkillsScope       { return targetLocatorSkillsScope(v) }
func (v TargetLocatorSshBare) SkillsScope() SkillsScope           { return targetLocatorSkillsScope(v) }
func (v TargetLocatorSshPodman) SkillsScope() SkillsScope         { return targetLocatorSkillsScope(v) }
func (v TargetLocatorSshDocker) SkillsScope() SkillsScope         { return targetLocatorSkillsScope(v) }
func (v TargetLocatorSshAppleContainer) SkillsScope() SkillsScope { return targetLocatorSkillsScope(v) }
func (v TargetLocatorSshNitro) SkillsScope() SkillsScope          { return targetLocatorSkillsScope(v) }

func (v TargetLocatorLocalBare) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorLocalPodman) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorLocalDocker) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorAppleContainer) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorAwsEc2) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorSshHostBare) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorSshBare) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorSshPodman) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorSshDocker) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorSshAppleContainer) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}
func (v TargetLocatorSshNitro) SameResource(o TargetLocator) bool {
	return targetLocatorSameResource(v, o)
}

func (v TargetLocatorLocalBare) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorLocalPodman) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorLocalDocker) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorAppleContainer) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorAwsEc2) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorSshHostBare) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorSshBare) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorSshPodman) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorSshDocker) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorSshAppleContainer) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}
func (v TargetLocatorSshNitro) validate(id string, hostOS SshHostOs) error {
	return targetLocatorValidate(v, id, hostOS)
}

// ManagedWorktreeTarget is where a managed worktree lives. Tag "kind", kebab-case.
//
//sumtype:decl
type ManagedWorktreeTarget interface {
	isManagedWorktreeTarget()
	// SameLocation reports whether other certainly reaches the same
	// checkout: the same kind and, over SSH, the same host, login user and
	// port (compareSSHPlaces).
	//
	// The other ssh options (keys, ControlPath, keepalives, host-key policy)
	// say how to connect, not where the worktree lives, so they follow the
	// machine's current configuration and never make a suspended session
	// unable to resume.
	SameLocation(other ManagedWorktreeTarget) bool
	// MayShareLocation reports whether other may reach the same checkout:
	// the same kind and, over SSH, not certainly another host, login user
	// or port. It is for a caller that must not treat a checkout as
	// another one, such as one about to remove it. SameLocation implies it.
	MayShareLocation(other ManagedWorktreeTarget) bool
}

type ManagedWorktreeTargetLocal struct{}

type ManagedWorktreeTargetSsh struct {
	Os          SshHostOs `json:"os,omitempty"`
	Destination string    `json:"destination"`
	SSHArgs     []string  `json:"ssh_args,omitempty"`
}

func (ManagedWorktreeTargetLocal) isManagedWorktreeTarget() {}
func (ManagedWorktreeTargetSsh) isManagedWorktreeTarget()   {}

func (ManagedWorktreeTargetLocal) SameLocation(other ManagedWorktreeTarget) bool {
	_, ok := other.(ManagedWorktreeTargetLocal)
	return ok
}

func (v ManagedWorktreeTargetSsh) SameLocation(other ManagedWorktreeTarget) bool {
	o, ok := other.(ManagedWorktreeTargetSsh)
	return ok && compareSSHPlaces(v.connection(), o.connection()) == sshPlaceSame
}

func (ManagedWorktreeTargetLocal) MayShareLocation(other ManagedWorktreeTarget) bool {
	_, ok := other.(ManagedWorktreeTargetLocal)
	return ok
}

func (v ManagedWorktreeTargetSsh) MayShareLocation(other ManagedWorktreeTarget) bool {
	o, ok := other.(ManagedWorktreeTargetSsh)
	return ok && compareSSHPlaces(v.connection(), o.connection()) != sshPlaceDifferent
}

// connection is the SSH connection this target's destination and arguments
// describe.
func (v ManagedWorktreeTargetSsh) connection() SshConnection {
	return sshConnectionTo(v.Destination, v.SSHArgs)
}

func (ManagedWorktreeTargetLocal) MarshalJSON() ([]byte, error) {
	return stateMarshalTagged("kind", "local", nil)
}

func (v ManagedWorktreeTargetSsh) MarshalJSON() ([]byte, error) {
	type plain ManagedWorktreeTargetSsh
	return stateMarshalTagged("kind", "ssh", plain(v))
}

func unmarshalManagedWorktreeTarget(data []byte) (ManagedWorktreeTarget, error) {
	tag, err := stateTag(data, "kind")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "local":
		return ManagedWorktreeTargetLocal{}, nil
	case "ssh":
		return stateVariant[ManagedWorktreeTargetSsh, ManagedWorktreeTarget](data)
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// ManagedWorktreeOptions reports whether a selected project can create a
// session-owned Git checkout.
type ManagedWorktreeOptions struct {
	Available     bool `json:"available"`
	DefaultCreate bool `json:"default_create"`
}

func (o *ManagedWorktreeOptions) UnmarshalJSON(data []byte) error {
	type plain ManagedWorktreeOptions
	return stateDecodeStrict(data, (*plain)(o))
}

type ManagedWorktree struct {
	// Kind: old records are linked worktrees. New isolated raw sessions own
	// a clone. Omitted when it is a worktree.
	Kind                   ManagedCheckoutKind   `json:"kind,omitempty"`
	SourceProjectDirectory string                `json:"source_project_directory"`
	SourceRepository       string                `json:"source_repository"`
	WorktreeRoot           string                `json:"worktree_root"`
	Branch                 string                `json:"branch"`
	Target                 ManagedWorktreeTarget `json:"target"`
	// BaseCommit is the commit the session branch was created at. Recorded
	// so an export can diff against it in one read; sessions created before
	// this field existed fall back to the branch reflog, which expires.
	BaseCommit *string `json:"base_commit,omitempty"`
}

// MarshalJSON omits a worktree kind, as skip_serializing_if = is_worktree does.
func (w ManagedWorktree) MarshalJSON() ([]byte, error) {
	type plain ManagedWorktree
	if w.Kind.isWorktree() {
		w.Kind = ""
	}
	return json.Marshal(plain(w))
}

func (w *ManagedWorktree) UnmarshalJSON(data []byte) error {
	type plain ManagedWorktree
	aux := struct {
		*plain
		Target stateUnionJSON[ManagedWorktreeTarget] `json:"target"`
	}{plain: (*plain)(w)}
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	if w.Kind == "" {
		w.Kind = ManagedCheckoutKindWorktree
	}
	if aux.Target.V == nil {
		return fmt.Errorf("missing field `target`")
	}
	w.Target = aux.Target.V
	return nil
}

type ManagedCheckoutKind string

const (
	ManagedCheckoutKindWorktree ManagedCheckoutKind = "worktree"
	ManagedCheckoutKindClone    ManagedCheckoutKind = "clone"
)

func (k ManagedCheckoutKind) isWorktree() bool {
	return k == ManagedCheckoutKindWorktree || k == ""
}

// Equal is the derived PartialEq: the zero value is Rust's default,
// Worktree, so it equals the explicit worktree kind a decoded record holds.
func (k ManagedCheckoutKind) Equal(other ManagedCheckoutKind) bool {
	if k.isWorktree() || other.isWorktree() {
		return k.isWorktree() && other.isWorktree()
	}
	return k == other
}

// UsesOriginDeltaSuspend reports whether this checkout suspends through an
// origin-delta snapshot.
func (w *ManagedWorktree) UsesOriginDeltaSuspend() bool {
	if w.Kind != ManagedCheckoutKindClone && !w.Kind.isWorktree() {
		return false
	}
	switch w.Target.(type) {
	case ManagedWorktreeTargetLocal:
		return runtime.GOOS == "linux" || runtime.GOOS == "darwin" || runtime.GOOS == "windows"
	case ManagedWorktreeTargetSsh:
		return true
	}
	return false
}

// CheckoutDirectory is where the session's project lives: the worktree
// root joined with the project's path inside its source repository. The
// record stores no copy, so this is the one place that path is computed.
// False only when the source project is outside its repository, which
// validation rejects.
func (w *ManagedWorktree) CheckoutDirectory() (string, bool) {
	windows := managedCheckoutTargetUsesWindows(w.Target)
	relative, inside := managedCheckoutStripPrefix(w.SourceProjectDirectory, w.SourceRepository, windows)
	if !inside {
		return "", false
	}
	separator := "/"
	if windows {
		separator = `\`
	}
	return Join(w.WorktreeRoot, strings.Join(relative, separator)), true
}

func (w *ManagedWorktree) validate(sessionID string, storedProjectDirectory *string) error {
	windows := managedCheckoutTargetUsesWindows(w.Target)
	local := false
	if _, ok := w.Target.(ManagedWorktreeTargetLocal); ok {
		local = true
	}
	for _, entry := range []struct{ label, path string }{
		{"source project directory", w.SourceProjectDirectory},
		{"source repository", w.SourceRepository},
		{"worktree root", w.WorktreeRoot},
	} {
		if local {
			if !localHostPathIsSafe(entry.path) {
				return fmt.Errorf("managed worktree %s must be an absolute safe path", entry.label)
			}
		} else if !IsAbsolute(entry.path) || HasParentDirForSSH(SshHostOsPosix, entry.path) {
			return fmt.Errorf("managed worktree %s must be an absolute safe path", entry.label)
		}
	}
	if _, inside := managedCheckoutStripPrefix(w.SourceProjectDirectory, w.SourceRepository, windows); !inside {
		return errors.New("managed worktree source directory is outside its repository")
	}
	directory := "worktrees"
	if w.Kind == ManagedCheckoutKindClone {
		directory = "clones"
	}
	expectedRoot := append(pathComponentsForOS(w.SourceRepository, windows),
		pathComponent{kind: pathComponentNormal, text: ".mj"},
		pathComponent{kind: pathComponentNormal, text: directory})
	expectedRoot = append(expectedRoot, pathComponentsForOS(sessionID, windows)...)
	if !managedCheckoutComponentsListEqual(pathComponentsForOS(w.WorktreeRoot, windows), expectedRoot, windows) {
		return errors.New("managed worktree root does not match the session-owned path")
	}
	if w.Kind.isWorktree() && w.Branch != "mj/"+sessionID {
		return errors.New("managed worktree branch does not match the session id")
	}
	// Records written before the path became derivable also store it.
	if storedProjectDirectory != nil {
		if derived, ok := w.CheckoutDirectory(); !ok || !managedCheckoutPathEqual(derived, *storedProjectDirectory, windows) {
			return errors.New("session project directory does not match its managed worktree")
		}
	}
	if ssh, ok := w.Target.(ManagedWorktreeTargetSsh); ok && strings.TrimSpace(ssh.Destination) == "" {
		return errors.New("managed SSH worktree has an empty destination")
	}
	return nil
}

// SessionResourceAllocation is a session's requested size. Tag "kind",
// kebab-case.
//
//sumtype:decl
type SessionResourceAllocation interface {
	isSessionResourceAllocation()
	Validate() error
	// ValidateMinimumUsefulContainer refuses a new container allocation that
	// is too small to be useful.
	//
	// This is deliberately separate from Validate, which also runs while
	// loading durable records. A store written by an older Mjolnir may
	// contain a smaller live allocation, and loading it must remain
	// compatible. Only a new admission applies this floor.
	ValidateMinimumUsefulContainer() error
}

type SessionResourceAllocationContainer struct {
	Cpus        uint64 `json:"cpus"`
	MemoryBytes uint64 `json:"memory_bytes"`
}

type SessionResourceAllocationAwsEc2 struct {
	InstanceType string `json:"instance_type"`
	Vcpus        uint64 `json:"vcpus"`
	MemoryBytes  uint64 `json:"memory_bytes"`
}

func (SessionResourceAllocationContainer) isSessionResourceAllocation() {}
func (SessionResourceAllocationAwsEc2) isSessionResourceAllocation()    {}

// Max returns the larger commitment for each resource.
func (v SessionResourceAllocationContainer) Max(other SessionResourceAllocationContainer) SessionResourceAllocationContainer {
	return SessionResourceAllocationContainer{Cpus: max(v.Cpus, other.Cpus), MemoryBytes: max(v.MemoryBytes, other.MemoryBytes)}
}

func (v SessionResourceAllocationContainer) Validate() error {
	if v.Cpus == 0 || v.MemoryBytes == 0 {
		return fmt.Errorf("container resource allocation must have non-zero CPU and memory")
	}
	return nil
}

func (v SessionResourceAllocationAwsEc2) Validate() error {
	if strings.TrimSpace(v.InstanceType) == "" || v.Vcpus == 0 || v.MemoryBytes == 0 {
		return fmt.Errorf("EC2 resource allocation must have an instance type, CPU, and memory")
	}
	return nil
}

func (v SessionResourceAllocationContainer) ValidateMinimumUsefulContainer() error {
	var refusal Refusal
	switch {
	case v.Cpus < MinimumContainerCpus:
		refusal = RefusalUnusablef("container sessions need at least %d CPUs", MinimumContainerCpus)
	case v.MemoryBytes < MinimumContainerMemoryBytes:
		refusal = RefusalUnusablef("container sessions need at least %d GiB of RAM", MinimumContainerMemoryBytes/gibBytes)
	default:
		return nil
	}
	return refusal.WithCode("container-size-too-small")
}

func (SessionResourceAllocationAwsEc2) ValidateMinimumUsefulContainer() error { return nil }

func (v SessionResourceAllocationContainer) MarshalJSON() ([]byte, error) {
	type plain SessionResourceAllocationContainer
	return stateMarshalTagged("kind", "container", plain(v))
}

func (v SessionResourceAllocationAwsEc2) MarshalJSON() ([]byte, error) {
	type plain SessionResourceAllocationAwsEc2
	return stateMarshalTagged("kind", "aws-ec2", plain(v))
}

// UnmarshalSessionResourceAllocationJSON decodes a SessionResourceAllocation
// for other packages (mj-client's requests carry one).
func UnmarshalSessionResourceAllocationJSON(data []byte) (SessionResourceAllocation, error) {
	return unmarshalSessionResourceAllocation(data)
}

func unmarshalSessionResourceAllocation(data []byte) (SessionResourceAllocation, error) {
	tag, err := stateTag(data, "kind")
	if err != nil {
		return nil, err
	}
	switch tag {
	case "container":
		return stateVariant[SessionResourceAllocationContainer, SessionResourceAllocation](data)
	case "aws-ec2":
		return stateVariant[SessionResourceAllocationAwsEc2, SessionResourceAllocation](data)
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// ResourceAllocationKind is the resource sizing supported by a target template.
type ResourceAllocationKind string

const (
	ResourceAllocationKindFixed     ResourceAllocationKind = "fixed"
	ResourceAllocationKindContainer ResourceAllocationKind = "container"
	ResourceAllocationKindAwsEc2    ResourceAllocationKind = "aws-ec2"
)

// AllocationCpus is the CPU count an allocation grants, regardless of target kind.
func AllocationCpus(allocation SessionResourceAllocation) uint64 {
	switch v := allocation.(type) {
	case SessionResourceAllocationContainer:
		return v.Cpus
	case SessionResourceAllocationAwsEc2:
		return v.Vcpus
	}
	return 0
}

// AllocationMemory is the memory, in bytes, an allocation grants, regardless
// of target kind.
func AllocationMemory(allocation SessionResourceAllocation) uint64 {
	switch v := allocation.(type) {
	case SessionResourceAllocationContainer:
		return v.MemoryBytes
	case SessionResourceAllocationAwsEc2:
		return v.MemoryBytes
	}
	return 0
}

type CheckpointMetadata struct {
	ArchivePath string `json:"archive_path"`
	// Sha256 is the lowercase SHA-256 digest of the verified archive.
	Sha256        string `json:"sha256"`
	CreatedAt     string `json:"created_at"`
	EventFrontier uint64 `json:"event_frontier"`
}

func (m *CheckpointMetadata) UnmarshalJSON(data []byte) error {
	type plain CheckpointMetadata
	return stateDecodeStrict(data, (*plain)(m))
}

// PublicationState reports whether every saved Git change has a verified
// durable copy outside mj.
type PublicationState string

const (
	PublicationStatePublished   PublicationState = "published"
	PublicationStateUnpublished PublicationState = "unpublished"
	PublicationStateUnknown     PublicationState = "unknown"
)

// SourceTagEvidence records the only tags a local clone relies on its
// independent source to keep. Teardown must verify them again before deletion.
type SourceTagEvidence struct {
	Repository string            `json:"repository"`
	Origin     string            `json:"origin"`
	Tags       map[string]string `json:"tags"`
}

// Matches checks that the recorded tag requirements apply to this local
// clone. The controller verifies the actual objects and the source origin.
func (tags *SourceTagEvidence) Matches(clone *ManagedWorktree) bool {
	if tags == nil || clone == nil || clone.Kind != ManagedCheckoutKindClone ||
		tags.Repository == "" || tags.Repository != clone.SourceRepository || tags.Origin == "" || len(tags.Tags) == 0 {
		return false
	}
	if _, local := clone.Target.(ManagedWorktreeTargetLocal); !local {
		return false
	}
	for name, oid := range tags.Tags {
		if !strings.HasPrefix(name, "refs/tags/") || name == "refs/tags/" || !IsObjectID(oid) {
			return false
		}
	}
	return true
}

// PublicationAssessment covers every recovery copy archival would remove.
// RecoverySHA256 stores PublicationSHA256 under the original JSON field.
type PublicationAssessment struct {
	RecoverySHA256 string             `json:"checkpoint_sha256"`
	State          PublicationState   `json:"state"`
	Dirty          bool               `json:"dirty"`
	Stashed        bool               `json:"stashed"`
	SavedCommits   []string           `json:"saved_commits"`
	Destinations   []string           `json:"destinations"`
	CheckedAt      string             `json:"checked_at"`
	Reason         *string            `json:"reason"`
	SourceTags     *SourceTagEvidence `json:"source_tags,omitempty"`
}

func (m *CheckpointMetadata) validate() error {
	if m.ArchivePath == "" {
		return fmt.Errorf("checkpoint archive path is empty")
	}
	valid := len(m.Sha256) == 64
	for i := 0; valid && i < len(m.Sha256); i++ {
		c := m.Sha256[i]
		valid = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
	}
	if !valid {
		return fmt.Errorf("checkpoint SHA-256 must be 64 lowercase hexadecimal characters")
	}
	if strings.TrimSpace(m.CreatedAt) == "" {
		return fmt.Errorf("checkpoint timestamp is empty")
	}
	return nil
}

// SessionBuildCache is the mbx build cache a container session was
// provisioned with. A shared cache mounts the host directory read-write at
// the same path inside the container. Nitro keeps its cache directory on the
// guest root disk.
type SessionBuildCache struct {
	// Host is the cache owner, a container host or a Nitro session.
	Host      string `json:"host"`
	Directory string `json:"directory"`
	// MaxSize is read compatibility for old records only. Shared caches use
	// machine policy and Nitro guests use mbx's automatic budget.
	MaxSize *string `json:"max_size,omitempty"`
	// TargetRoot is the effective `[target] root` the session's mbx was
	// provisioned with, recorded for every new shared cache: the host's
	// configured root, or `<directory>/targets`. A root outside the cache
	// directory is mounted read-write at the same path as well (see
	// MountedTargetRoot). Records from before this was recorded hold only an
	// outside root, or nil.
	TargetRoot *string `json:"target_root,omitempty"`
}

func (c *SessionBuildCache) UnmarshalJSON(data []byte) error {
	type plain SessionBuildCache
	return stateDecodeStrict(data, (*plain)(c))
}

// MountedTargetRoot is the recorded target root when it needs a mount of its
// own, because it lies outside the cache directory. The one owner of that
// decision, for provisioning, container recovery, and any other code that
// attaches the cache's mounts.
func (c *SessionBuildCache) MountedTargetRoot() (string, bool) {
	if c.TargetRoot == nil || IsWithin(*c.TargetRoot, c.Directory) {
		return "", false
	}
	return *c.TargetRoot, true
}

// NitroBuildCacheHostPrefix begins the Host of a cache a Nitro session keeps
// on its guest's root disk, which no host directory backs.
const NitroBuildCacheHostPrefix = "nitro:"

// HostPaths is where the cache lives on its container host: the directory,
// and the target root when it has a mount of its own. Empty for a Nitro
// guest's cache.
func (c *SessionBuildCache) HostPaths() []string {
	if strings.HasPrefix(c.Host, NitroBuildCacheHostPrefix) {
		return nil
	}
	paths := []string{}
	if c.Directory != "" {
		paths = append(paths, c.Directory)
	}
	if root, ok := c.MountedTargetRoot(); ok {
		paths = append(paths, root)
	}
	return paths
}

// ArchiveSpacePreview is how much disk Mjolnir's own copies of sessions use,
// and how much an archive_after_days value would free. Settings shows this
// on the SessionWiki page so the effect of a value is visible before it is
// saved.
type ArchiveSpacePreview struct {
	// Sessions is every session record Mjolnir holds, archived or not.
	Sessions int `json:"sessions"`
	// Bytes is what those sessions' checkpoints and attachments occupy.
	Bytes uint64 `json:"bytes"`
	// ReclaimableSessions and ReclaimableBytes are the sessions an
	// archive_after_days value would catch, and their share of Bytes. Both
	// are zero when no value is set.
	ReclaimableSessions int    `json:"reclaimable_sessions"`
	ReclaimableBytes    uint64 `json:"reclaimable_bytes"`
}

// BuildCachePreview is what a container target's host resolves for its
// blank build cache settings right now. Settings shows this beside each
// "automatic" field so the values a session would actually run with are
// visible before one starts.
type BuildCachePreview struct {
	// NativeMbx is the host's own mbx version, or nil when it has none on PATH.
	NativeMbx *string `json:"native_mbx"`
	// MbxProfileFile is the login profile the host would update when mbx is installed.
	MbxProfileFile *string `json:"mbx_profile_file"`
	// MbxProfileWarning is why an unrecognized login shell may not read the
	// selected profile.
	MbxProfileWarning *string `json:"mbx_profile_warning"`
	// MbxManualPathLine is a literal POSIX PATH line for users whose shell
	// does not read the selected profile.
	MbxManualPathLine *string `json:"mbx_manual_path_line"`
	// Directory is the cache directory sessions would mount, once known.
	Directory *string `json:"directory"`
	// MaxTotalSize is the budget sessions would run with, once known.
	MaxTotalSize BuildCacheLimit `json:"max_total_size"`
	// UserManaged is true when a general-purpose host installation owns the
	// configuration.
	UserManaged bool                  `json:"user_managed"`
	Application BuildCacheApplication `json:"application"`
	// BudgetNote is an explanation of the shared storage budget.
	BudgetNote *string `json:"budget_note"`
	// Stats is what the cache on that host has done so far, when it has a tally.
	Stats *BuildCacheStats `json:"stats"`
	// OffReason is why sessions on this target run without a cache, or nil
	// when they share one.
	OffReason BuildCacheOff `json:"off_reason"`
}

func (p *BuildCachePreview) UnmarshalJSON(data []byte) error {
	type plain BuildCachePreview
	aux := struct {
		*plain
		MaxTotalSize stateUnionJSON[BuildCacheLimit]       `json:"max_total_size"`
		Application  stateUnionJSON[BuildCacheApplication] `json:"application"`
		OffReason    stateUnionJSON[BuildCacheOff]         `json:"off_reason"`
	}{plain: (*plain)(p)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	p.MaxTotalSize, p.Application, p.OffReason = aux.MaxTotalSize.V, aux.Application.V, aux.OffReason.V
	return nil
}

// BuildCacheStats are mbx's own running totals for one host's cache, read
// from the tally beside the store.
//
// These are machine-wide and cumulative: every session on that host and any
// native builds the user ran themselves are counted together, since they
// share one cache. They answer whether the cache is being used at all, not
// what one session got out of it.
type BuildCacheStats struct {
	// Builds that went through mbx. Zero means nothing has used the shim.
	Builds uint64 `json:"builds"`
	// CachedCompilations answered from the cache instead of run.
	CachedCompilations uint64 `json:"cached_compilations"`
	// AvoidedCompilerNs is the compiler time those answers avoided, as mbx
	// estimates it.
	AvoidedCompilerNs uint64 `json:"avoided_compiler_ns"`
	// ReflinkedBytes are restored output bytes that were cloned rather than copied.
	ReflinkedBytes uint64 `json:"reflinked_bytes"`
}

// BuildCacheOff is why a target's sessions run without the build cache.
// Externally tagged with Rust variant names.
//
//sumtype:decl
type BuildCacheOff interface {
	isBuildCacheOff()
	String() string
}

// BuildCacheOffTurnedOff is this machine's own enabled = false.
type BuildCacheOffTurnedOff struct{}

// BuildCacheOffUnavailable: nothing on the machine's settings page can turn
// it on: the global switch, the host's mbx, or its filesystem. The text
// says which.
type BuildCacheOffUnavailable struct{ Value string }

// BuildCacheOffUnsupportedPlatform: the host's platform keeps its containers
// from sharing its mbx, so Mjolnir neither configures nor installs one
// there. On macOS the preview's NativeMbx is the one bare sessions on the
// Mac use. The text says what the host's own mbx still serves.
type BuildCacheOffUnsupportedPlatform struct{ Value string }

func (BuildCacheOffTurnedOff) isBuildCacheOff()           {}
func (BuildCacheOffUnavailable) isBuildCacheOff()         {}
func (BuildCacheOffUnsupportedPlatform) isBuildCacheOff() {}

func (BuildCacheOffTurnedOff) String() string             { return "turned off for this machine" } //l10n:ignore debug form for logs and test failures
func (v BuildCacheOffUnavailable) String() string         { return v.Value }
func (v BuildCacheOffUnsupportedPlatform) String() string { return v.Value }

func (BuildCacheOffTurnedOff) MarshalJSON() ([]byte, error) { return json.Marshal("TurnedOff") }

func (v BuildCacheOffUnavailable) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("Unavailable", v.Value)
}

func (v BuildCacheOffUnsupportedPlatform) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("UnsupportedPlatform", v.Value)
}

func unmarshalBuildCacheOff(data []byte) (BuildCacheOff, error) {
	tag, content, err := stateExternal(data)
	if err != nil {
		return nil, err
	}
	var text string
	switch {
	case tag == "TurnedOff" && content == nil:
		return BuildCacheOffTurnedOff{}, nil
	case tag == "Unavailable" && content != nil:
		err = json.Unmarshal(content, &text)
		return BuildCacheOffUnavailable{text}, err
	case tag == "UnsupportedPlatform" && content != nil:
		err = json.Unmarshal(content, &text)
		return BuildCacheOffUnsupportedPlatform{text}, err
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// BuildCacheLimit is where a machine build cache budget comes from.
// Externally tagged with Rust variant names.
//
//sumtype:decl
type BuildCacheLimit interface {
	isBuildCacheLimit()
}

// BuildCacheLimitSize is an explicit mj machine setting written to shared
// mbx configuration.
type BuildCacheLimitSize struct{ Value string }

// BuildCacheLimitHostConfiguration: the host's own ~/.config/mbx/config.toml
// carries the budget. The total it sets, when it sets one.
type BuildCacheLimitHostConfiguration struct{ Value *string }

// BuildCacheLimitMjDefault is an automatic total initialized by mj,
// independent of later disk growth.
type BuildCacheLimitMjDefault struct{ Value string }

// BuildCacheLimitMbxDefault is the host's native mbx default, or no combined limit.
type BuildCacheLimitMbxDefault struct{ Value *string }

func (BuildCacheLimitSize) isBuildCacheLimit()              {}
func (BuildCacheLimitHostConfiguration) isBuildCacheLimit() {}
func (BuildCacheLimitMjDefault) isBuildCacheLimit()         {}
func (BuildCacheLimitMbxDefault) isBuildCacheLimit()        {}

func (v BuildCacheLimitSize) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("Size", v.Value)
}

func (v BuildCacheLimitHostConfiguration) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("HostConfiguration", v.Value)
}

func (v BuildCacheLimitMjDefault) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("MjDefault", v.Value)
}

func (v BuildCacheLimitMbxDefault) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("MbxDefault", v.Value)
}

func unmarshalBuildCacheLimit(data []byte) (BuildCacheLimit, error) {
	tag, content, err := stateExternal(data)
	if err != nil {
		return nil, err
	}
	if content == nil {
		return nil, fmt.Errorf("unknown variant `%s`", tag)
	}
	var text string
	var optional *string
	switch tag {
	case "Size":
		err = json.Unmarshal(content, &text)
		return BuildCacheLimitSize{text}, err
	case "HostConfiguration":
		err = json.Unmarshal(content, &optional)
		return BuildCacheLimitHostConfiguration{optional}, err
	case "MjDefault":
		err = json.Unmarshal(content, &text)
		return BuildCacheLimitMjDefault{text}, err
	case "MbxDefault":
		err = json.Unmarshal(content, &optional)
		return BuildCacheLimitMbxDefault{optional}, err
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// BuildCacheApplication is whether the shared build cache configuration was
// applied on the host. Externally tagged with Rust variant names; the Rust
// default is Pending.
//
//sumtype:decl
type BuildCacheApplication interface {
	isBuildCacheApplication()
}

type BuildCacheApplicationPending struct{}

type BuildCacheApplicationApplied struct{}

type BuildCacheApplicationFailed struct{ Value string }

func (BuildCacheApplicationPending) isBuildCacheApplication() {}
func (BuildCacheApplicationApplied) isBuildCacheApplication() {}
func (BuildCacheApplicationFailed) isBuildCacheApplication()  {}

func (BuildCacheApplicationPending) MarshalJSON() ([]byte, error) { return json.Marshal("Pending") }
func (BuildCacheApplicationApplied) MarshalJSON() ([]byte, error) { return json.Marshal("Applied") }

func (v BuildCacheApplicationFailed) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("Failed", v.Value)
}

func unmarshalBuildCacheApplication(data []byte) (BuildCacheApplication, error) {
	tag, content, err := stateExternal(data)
	if err != nil {
		return nil, err
	}
	switch {
	case tag == "Pending" && content == nil:
		return BuildCacheApplicationPending{}, nil
	case tag == "Applied" && content == nil:
		return BuildCacheApplicationApplied{}, nil
	case tag == "Failed" && content != nil:
		var text string
		err = json.Unmarshal(content, &text)
		return BuildCacheApplicationFailed{text}, err
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// NotificationIgnoreChange updates one preference without overwriting the other.
type NotificationIgnoreChange struct {
	Ignored          bool `json:"ignored"`
	WorkCompleteOnly bool `json:"work_complete_only,omitempty"`
}

// CompletionDiscarded reports whether a completion predates the last decision discard.
func (s *SessionRecord) CompletionDiscarded(entry *NotificationStackEntry) bool {
	return s != nil && entry != nil && entry.CompletedOrdinal <= s.DecisionsDiscardedThroughOrdinal
}

type SessionRecord struct {
	ID string `json:"id"`
	// WorkspaceID is the owning workspace while active, or the most recent
	// workspace while inactive.
	//
	// Inactive histories are globally resumable, so this id may refer to a
	// workspace that has since been deleted. Defaults to DefaultWorkspaceID.
	WorkspaceID string      `json:"workspace_id"`
	Title       string      `json:"title"`
	HarnessKind HarnessKind `json:"harness_kind"`
	LastProfile string      `json:"last_profile"`
	// StagedAwsProfile is the AWS profile selected when this worker's AWS
	// configuration was staged.
	StagedAwsProfile *string `json:"staged_aws_profile,omitempty"`
	// LaunchedAwsProvider holds the accepted launch's credential selection
	// (WorkerLaunchConfig.LaunchCredentials). Legacy rows hold a Claude AWS
	// switch, an empty string for other launches, or nil before tracking.
	LaunchedAwsProvider *string `json:"launched_aws_provider,omitempty"`
	BundleID            string  `json:"bundle_id"`
	// Project is the accepted bundle for every target, including a raw
	// directory's bundle of one.
	Project *ProjectBundleSnapshot `json:"project,omitempty"`
	// ProjectDirectory is an existing project directory used directly by a
	// local or SSH bare target. Set only for an attached checkout (and,
	// transiently, while a managed checkout is planned). A managed
	// checkout's path derives from ManagedWorktree, and a sub-agent's from
	// its environment owner; both are read through State.Checkout. Records
	// written before that carry a copy, which is still honored.
	ProjectDirectory *string `json:"project_directory,omitempty"`
	// ManagedWorktree is the Git worktree created and owned by Hel for this
	// raw-project session.
	ManagedWorktree *ManagedWorktree `json:"managed_worktree,omitempty"`
	// CreateManagedWorktree: nil preserves automatic selection; false uses
	// the selected directory.
	CreateManagedWorktree *bool `json:"create_managed_worktree,omitempty"`
	// LaunchBase is the diff baseline as supplied by the caller (the API's
	// base). A raw managed worktree also starts here; a bundle checkout keeps
	// its selected remote branch tip. With checkout, it applies to the
	// checked-out repository only, and when absent that repository's base is
	// the checkout commit. The resolved baseline lands in
	// managed_worktree.base_commit or the clone's mj.baseCommit.
	LaunchBase *string `json:"launch_base,omitempty"`
	// LaunchBranch is an existing branch to check out in a new isolated
	// workspace (the API's branch without at). Never set together with
	// checkout, which carries its own branch.
	LaunchBranch *string `json:"launch_branch,omitempty"`
	// Checkout is the immutable exact starting selection for one bundle
	// repository, built from the API's at and branch. Resume preserves
	// checkpointed work rather than applying this selection again.
	Checkout *ExactCheckout `json:"checkout,omitempty"`
	// Publication is the last verdict. CurrentPublication checks that it
	// still covers every recovery copy.
	Publication *PublicationAssessment `json:"publication,omitempty"`
	// Subagents is the stored delegation policy. Historical records without
	// a choice use native delegation. Alias "mjolnir_subagents"; decoded with
	// deserializeOptionalPolicy.
	Subagents *SubagentPolicy `json:"subagents"`
	// OracleChoice is this session's own oracle model (--subagent-oracle),
	// overriding [subagents.oracle].
	OracleChoice *SubagentChoice `json:"oracle_choice,omitempty"`
	// Review is the turn review chosen for this session when it was created.
	// Nil follows the global [review] section.
	Review *SessionReview `json:"review,omitempty"`
	// NoProjectMemory is chosen when the session is created (mj new
	// --no-project-memory): the session starts with no project memory. The
	// worker gets no memory directory, no memory index in its context and no
	// history tools, the controller does not stage or synchronize a memory
	// replica, and sub-agent children inherit the choice. Kept on resume and
	// Move.
	NoProjectMemory bool `json:"no_project_memory,omitempty"`
	// NoGithubEvents excludes this session from GitHub watcher delivery
	// targets. Sub-agent children inherit this choice; kept on resume and
	// Move. Reads legacy saved session JSON under alias "no_mailbox";
	// creation requests have no old-name alias.
	NoGithubEvents bool `json:"no_github_events,omitempty"`
	// NoGithubCredentials withholds GitHub credentials; inherited by children.
	NoGithubCredentials bool                      `json:"no_github_credentials,omitempty"`
	TargetTemplateID    string                    `json:"target_template_id"`
	ResourceAllocation  SessionResourceAllocation `json:"resource_allocation,omitempty"`
	AdditionalMounts    []AdditionalMount         `json:"additional_mounts,omitempty"`
	// ContainerWorkspace is the in-container workspace root this session's
	// repositories live under. Nil is a session whose container predates
	// per-session workspaces and therefore keeps the shared legacy
	// /workspace; every session created since records /workspace/<session
	// id>, so two checkouts of one project on a host never share an absolute
	// path.
	ContainerWorkspace *string `json:"container_workspace,omitempty"`
	// BuildCache is the mbx build cache this session's container runs with,
	// decided once at provisioning. Nil means the session runs without a
	// build cache; resume, move, and sub-agent children reuse the recorded
	// value.
	BuildCache *SessionBuildCache `json:"build_cache,omitempty"`
	State      SessionState       `json:"state"`
	// Archived is a legacy visibility preference, retained for record
	// compatibility. Current surfaces do not hide sessions based on this flag.
	Archived bool `json:"archived,omitempty"`
	// NotificationsIgnored hides Activity updates, answers, work completions and
	// failures and silences terminal alerts. Decision Cards and blocking input
	// prompts remain visible in Notifications and Activity and eligible for
	// desktop alerts and Web Push.
	NotificationsIgnored bool `json:"notifications_ignored,omitempty"`
	// WorkCompleteIgnored hides answers and work completions only in Decisions.
	WorkCompleteIgnored              bool          `json:"work_complete_ignored,omitempty"`
	DecisionsDiscardedThroughOrdinal uint64        `json:"decisions_discarded_through_ordinal,omitempty"`
	Target                           TargetLocator `json:"target,omitempty"`
	// TargetRuntime holds connection and worker settings captured when this
	// target was selected.
	TargetRuntime *TargetRuntimeSettings `json:"target_runtime,omitempty"`
	// MachineID is the configured machine this placement runs on, stored
	// beside the placement (`session_targets.machine_id`) and nowhere else.
	// nil means unknown: a row written before machines were recorded whose
	// template is gone.
	//
	// Not serialized: SessionRecord is sent to clients, and clients one
	// release older reject unknown fields, so a new field would break an
	// attached terminal across a daemon upgrade. A record restored from a
	// JSON snapshot (a Move's `recovery_session`) therefore saves nil until
	// the next daemon load fills the column again where the placement proves
	// its machine.
	MachineID *MachineID `json:"-"`
	// AdoptedWorkspaceGuess is the workspace path that `mj recover adopt` had
	// to guess for this session's bare SSH worker (see
	// RecoveryCandidate.GuessedWorkspace), else empty. The store writes it once,
	// with the row an adoption installs, and session saves leave it alone, so
	// that every retry of that adoption can repeat the warning. It describes
	// the adoption, not where the session is after a later resume or Move.
	// Not serialized, for the reason MachineID gives.
	AdoptedWorkspaceGuess string `json:"-"`
	// NativeSessionID is the native conversation this session was in as of
	// its last lifecycle handoff (adoption, park, repair, Move), not a live
	// copy: while a worker runs, its relay journal owns the current native
	// session ID, which a `/clear` or an unused-thread replacement changes
	// without the daemon. A running session's current post-clear conversation
	// is therefore recognized only from its next lifecycle handoff, when the
	// row is written and the store logs the identity it replaced. Readers
	// that must recognize every conversation a session has been in take the
	// union of this and the store's conversation log
	// (`session_native_conversations`).
	NativeSessionID      *string `json:"native_session_id,omitempty"`
	ACPSessionTitle      *string `json:"acp_session_title,omitempty"`
	SessionTitleOverride *string `json:"session_title_override,omitempty"`
	CreatedAt            string  `json:"created_at"`
	UpdatedAt            string  `json:"updated_at"`
	// ViewedThroughEventOrdinal has alias "detached_after_event_ordinal".
	ViewedThroughEventOrdinal uint64 `json:"viewed_through_event_ordinal"`
	// DraftInput is unsent chat input carried across a detach, so returning
	// to a session restores what the user was typing. Empty means no draft.
	DraftInput string `json:"draft_input,omitempty"`
	// LastError is why the last operation on this session failed.
	//
	// This is usually a raw controller error chain, which names profile
	// homes, project paths and SSH hosts, so a public projection publishes it
	// only for a session that is stopped or failed. The one exception is a
	// sentence the controller composed for the person; see CloseFailurePrefix.
	LastError *string `json:"last_error,omitempty"`
	// LastFailure says what kind of failure LastError is, when the writer
	// knew. It belongs to one text: FailureKind reads it only while its Text
	// is LastError, so a writer that replaces LastError alone cannot leave a
	// kind that describes another failure. Database-owned; omitted from
	// portable session formats.
	LastFailure *KindedSessionFailure `json:"-"`
	// FailureGeneration is the database-owned failure occurrence; omitted
	// from portable session formats.
	FailureGeneration uint64 `json:"-"`
	// PlacementLoss records that the session's managed target was confirmed
	// missing (SessionFailureTargetMissing), the only loss the store keeps.
	// Database-owned and omitted from portable formats. The store clears it
	// when the session releases that target or a worker returns.
	PlacementLoss SessionFailureKind `json:"-"`
	// DestroyStarted is set by BeginSessionDestroy. Only an explicit retry
	// may finish the teardown, even if the target is subsequently lost.
	DestroyStarted bool `json:"-"`
	// DecisionsEpoch fences snapshots from before a decision discard.
	DecisionsEpoch uint64 `json:"-"`
	// DismissedFailure is the database-owned dismissal receipt.
	DismissedFailure    *FailureIdentity    `json:"-"`
	LastCheckpointError *string             `json:"last_checkpoint_error,omitempty"`
	Checkpoint          *CheckpointMetadata `json:"checkpoint,omitempty"`
	// PublishedMirrorAtMs is the committed mirror publication time, loaded
	// from the store and never persisted in session JSON.
	PublishedMirrorAtMs *int64          `json:"-"`
	PublishedMirror     *MirrorIdentity `json:"-"`
	// LifecycleGenerationPinned is lifecycle generation ownership, loaded
	// from the store for daemon decisions.
	LifecycleGenerationPinned bool `json:"-"`
	// CloseSource is the state a Closing session had when its close was
	// accepted: Parked, Error or Lost, and empty for any other source. The
	// store loads it only for a Closing row and never writes it back; use
	// StateBeforeClose.
	CloseSource SessionState `json:"-"`
}

// StateBeforeClose is the state the session had when its current close was
// accepted: the recorded source of a Closing row, and the state itself
// otherwise. A Closing row without a recorded source stays Closing, because
// its origin is unknown.
func (r *SessionRecord) StateBeforeClose() SessionState {
	if r.State == SessionStateClosing && r.CloseSource != "" {
		return r.CloseSource
	}
	return r.State
}

// MirrorIdentity names an immutable mirror generation. Sealing a generation
// changes whether it can be considered final for archival.
type MirrorIdentity struct {
	Generation int64
	BuildDir   string
	IsSealed   bool
}

// RecoverySHA256 identifies the copies that were checked. The nil receiver
// denotes an archive alone, or no recovery copy if checkpoint is also nil.
func (m *MirrorIdentity) RecoverySHA256(checkpoint *CheckpointMetadata) string {
	var archive string
	if checkpoint != nil {
		archive = checkpoint.Sha256
	}
	if m == nil {
		return archive
	}
	key := fmt.Sprintf("mj-recovery-v1:%d:%t:%q:%q", m.Generation, m.IsSealed, m.BuildDir, archive)
	digest := sha256.Sum256([]byte(key))
	return LowerHex(digest[:])
}

func (r *SessionRecord) RecoverySHA256() string {
	// A client may have the mirror timestamp without the full store identity.
	if r.PublishedMirrorAtMs != nil && r.PublishedMirror == nil {
		return ""
	}
	return r.PublishedMirror.RecoverySHA256(r.Checkpoint)
}

// PublicationSHA256 also binds a managed workspace to its accepted project.
// Repairing a source can change where the work must be published without
// touching either recovery copy. Clones keep their existing digest.
func (r *SessionRecord) PublicationSHA256() string {
	recovery := r.RecoverySHA256()
	if _, workspace := r.RecordCheckout().(CheckoutManagedWorkspace); !workspace || recovery == "" {
		return recovery
	}
	// The snapshot's JSON orders maps by key and normalizes empty collections.
	project, err := json.Marshal(r.Project)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(append([]byte("mj-workspace-publication-v1:"+recovery+":"), project...))
	return LowerHex(digest[:])
}

// IsCurrentFor applies the same source and recovery checks when saving an
// assessment and when using it after a reload.
func (p *PublicationAssessment) IsCurrentFor(r *SessionRecord) bool {
	return p != nil && p.RecoverySHA256 != "" && p.RecoverySHA256 == r.PublicationSHA256() &&
		(p.SourceTags == nil || (p.State == PublicationStateUnknown && p.SourceTags.Matches(r.ManagedWorktree)))
}

// CurrentPublication ignores evidence for superseded recovery or source data.
func (r *SessionRecord) CurrentPublication() *PublicationAssessment {
	if !r.Publication.IsCurrentFor(r) {
		return nil
	}
	return r.Publication
}

// HasRecoveryCopy reports whether the session has a legacy checkpoint or a
// published mirror to recover from.
func (r *SessionRecord) HasRecoveryCopy() bool {
	return r.Checkpoint != nil || r.PublishedMirrorAtMs != nil
}

// HasPollableTarget reports whether the session manager has an actor for the
// session, and so whether views of its worker are published. Who polls the
// worker and who waits for those views both ask here.
func (r *SessionRecord) HasPollableTarget() bool {
	return r.State.HasRelayActor() && r.Target != nil
}

// HasLiveCheckout reports whether the session's checkout can be read on its
// target under config, the configuration the caller acts under. Only an
// active session has one, and not one whose target was confirmed missing or
// whose machine config no longer names (PlacementNoLongerConfigured): such a
// session keeps its locator for Resume repair and Destroy, and the host name
// it records may now belong to another machine. The configuration is read
// here rather than stored, so adding the machine back restores the checkout.
// A stopped session can keep its locator while cleanup of its target is
// deferred, and a lost one keeps the locator of a host that was removed or a
// target that is gone; neither target holds a checkout this session may
// still read. Every reader of a session's checkout asks here: patch and
// bundle exports of a session without one read its checkpoint, unless the
// target may still hold a checkout no verified recovery copy covers
// (controller.Controller.StoppedCheckoutKept); diffs, file reads, branch
// pushes, git status, the export layout and the session terminal's shell are
// refused; the dashboard offers and probes accordingly.
func (r *SessionRecord) HasLiveCheckout(config *Config) bool {
	return r.Target != nil && r.State.IsActive() && r.PlacementLoss == "" &&
		!PlacementNoLongerConfigured(r.Target, r.MachineID, r.TargetRuntime, config)
}

// KeptCheckoutRefusal is the refusal of an export or checkout read of a
// stopped session whose target may still hold a checkout that no verified
// recovery copy covers (controller.Controller.StoppedCheckoutKept). It names
// the target, the remote host recorded for the checkout's storage and, for a
// container or instance, the resource, so the person can copy the work out
// before Destroy removes it, even when the target's configuration has
// changed since. Resume restarts that target in place
// (controller.Controller.reopenKeptTarget). It names no paths, like every
// export refusal.
func (r *SessionRecord) KeptCheckoutRefusal() Refusal {
	resource := RecoveryResource(r.Target)
	host := ""
	if LocatorNeedsConnection(r.Target) {
		host = SessionStorageHost(r.Target, r.ID)
	}
	switch {
	case resource != "" && host != "":
		return RefusalPreconditionf("Session %s's checkout in %s on host %s, retained by its stopped target %s, may hold the only complete copy of its work, because no verified recovery copy covers it. Mjolnir cannot read or export that checkout while the session is stopped. Resume the session to restart its target in place, or copy the work out of it on the target before you destroy the session, which can delete it.", r.ID, resource, host, r.TargetTemplateID)
	case resource != "":
		return RefusalPreconditionf("Session %s's checkout in %s, retained by its stopped target %s, may hold the only complete copy of its work, because no verified recovery copy covers it. Mjolnir cannot read or export that checkout while the session is stopped. Resume the session to restart its target in place, or copy the work out of it on the target before you destroy the session, which can delete it.", r.ID, resource, r.TargetTemplateID)
	case host != "":
		return RefusalPreconditionf("Session %s's checkout on host %s, retained by its stopped target %s, may hold the only complete copy of its work, because no verified recovery copy covers it. Mjolnir cannot read or export that checkout while the session is stopped. Resume the session to restart its target in place, or copy the work out of it on the target before you destroy the session, which can delete it.", r.ID, host, r.TargetTemplateID)
	default:
		return RefusalPreconditionf("Session %s's checkout, retained by its stopped target %s, may hold the only complete copy of its work, because no verified recovery copy covers it. Mjolnir cannot read or export that checkout while the session is stopped. Resume the session to restart its target in place, or copy the work out of it on the target before you destroy the session, which can delete it.", r.ID, r.TargetTemplateID)
	}
}

// BorrowedRecoveryRefusal is why a sub-agent that works in another session's
// environment is never restored from a recovery copy.
func BorrowedRecoveryRefusal() Refusal {
	return RefusalPreconditionf("This sub-agent works in its parent's checkout and cannot be restored from a recovery copy on its own. Its conversation is still readable; ask the parent session to start a new sub-agent to continue its work.").Final()
}

// RestoresFromRecoveryCopy reports whether Resume may restore sessionID from
// a recovery copy of its own. environmentOwnerID is the session's owner in the
// environment-owner ledger, nil when unbound. A sub-agent whose owner is
// another session starts its harness in the owner's checkout, so Resume
// refuses its recovery copies (ensureRecoveryCopyOwned) and nothing offers
// them. An unbound session is left to Resume, which reports the missing binding.
func RestoresFromRecoveryCopy(sessionID string, environmentOwnerID *string) bool {
	return environmentOwnerID == nil || *environmentOwnerID == sessionID
}

// RestoresFromRecoveryCopy is RestoresFromRecoveryCopy for r.
func (r *SessionRecord) RestoresFromRecoveryCopy(environmentOwnerID *string) bool {
	return RestoresFromRecoveryCopy(r.ID, environmentOwnerID)
}

// HasResumeSource reports whether Resume has something to work from: a
// recovery copy, the environment a failed session kept, which Resume
// repairs in place, or the target a stopped session still owns, which Resume
// either retires before restoring a recovery copy or restarts in place when
// it keeps a checkout no recovery copy covers. A recovery copy counts only
// when RestoresFromRecoveryCopy allows it.
func (r *SessionRecord) HasResumeSource(environmentOwnerID *string) bool {
	keptTarget := r.State == SessionStateStopped && r.Target != nil && environmentOwnerID != nil && *environmentOwnerID == r.ID
	return (r.HasRecoveryCopy() && r.RestoresFromRecoveryCopy(environmentOwnerID)) || (r.State == SessionStateError && r.Target != nil) || keptTarget
}

// LatestRecoveryCopyAtMs is the time of the newest recorded recovery copy,
// the published mirror generation or the legacy archive, whichever is
// later. Full restore can still prefer an older complete archive over a
// newer history-only or partial mirror that is kept beside it.
func (r *SessionRecord) LatestRecoveryCopyAtMs() *int64 {
	var archive *int64
	if r.Checkpoint != nil {
		if created, ok := ParseChronoRFC3339(r.Checkpoint.CreatedAt); ok {
			millis := created.UnixMilli()
			archive = &millis
		}
	}
	// Option::max: None is less than any Some.
	switch {
	case r.PublishedMirrorAtMs == nil:
		return archive
	case archive == nil || *r.PublishedMirrorAtMs >= *archive:
		published := *r.PublishedMirrorAtMs
		return &published
	default:
		return archive
	}
}

func (r *SessionRecord) UnmarshalJSON(data []byte) error {
	data, err := stateRenameAliases(data, map[string]string{
		"mjolnir_subagents":            "subagents",
		"no_mailbox":                   "no_github_events",
		"detached_after_event_ordinal": "viewed_through_event_ordinal",
	})
	if err != nil {
		return err
	}
	type plain SessionRecord
	aux := struct {
		*plain
		LegacyOracle       *bool                                     `json:"oracle"`
		Subagents          json.RawMessage                           `json:"subagents"`
		ResourceAllocation stateUnionJSON[SessionResourceAllocation] `json:"resource_allocation"`
		Target             stateUnionJSON[TargetLocator]             `json:"target"`
		Review             stateUnionJSON[SessionReview]             `json:"review"`
	}{plain: (*plain)(r)}
	r.WorkspaceID = defaultSessionWorkspaceID()
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	r.ResourceAllocation = aux.ResourceAllocation.V
	r.Target = aux.Target.V
	r.Review = nil
	if aux.Review.V != nil {
		review := aux.Review.V
		r.Review = &review
	}
	r.Subagents = nil
	if aux.Subagents != nil {
		policy, err := DeserializeOptionalPolicy(aux.Subagents)
		if err != nil {
			return err
		}
		r.Subagents = policy
	}
	return nil
}

type HostContainerSize struct {
	Cpus        uint64 `json:"cpus"`
	MemoryBytes uint64 `json:"memory_bytes"`
}

func (s *HostContainerSize) UnmarshalJSON(data []byte) error {
	type plain HostContainerSize
	return stateDecodeStrict(data, (*plain)(s))
}

// HostContainerCapacity is the capacity committed to containers on one
// physical host.
//
// Committed sums owning container limits, never borrowed sub-agent
// containers. Remaining is the admission budget left after the host reserve
// and those commitments. Complete is false when an active owner container
// has no recorded allocation; admission must not mistake that unknown usage
// for zero.
type HostContainerCapacity struct {
	Total     HostContainerSize `json:"total"`
	Reserved  HostContainerSize `json:"reserved"`
	Committed HostContainerSize `json:"committed"`
	Remaining HostContainerSize `json:"remaining"`
	Complete  bool              `json:"complete"`
}

func (c *HostContainerCapacity) UnmarshalJSON(data []byte) error {
	type plain HostContainerCapacity
	return stateDecodeStrict(data, (*plain)(c))
}

const (
	BaselineContainerCpus         uint64 = 4
	BaselineContainerMemoryBytes  uint64 = 8 * 1024 * 1024 * 1024
	MinimumContainerCpus          uint64 = 2
	MinimumContainerMemoryBytes   uint64 = 4 * 1024 * 1024 * 1024
	minimumHostMemoryReserveBytes uint64 = 2 * 1024 * 1024 * 1024
	gibBytes                      uint64 = 1024 * 1024 * 1024
)

// FloorGibTenths formats bytes as GiB rounded down to one decimal place.
//
// Capacity messages use the same string as their hard limit so a value
// shown as available is always accepted when entered back.
func FloorGibTenths(bytes uint64) string {
	// bytes * 10 can exceed u64; Rust widens to u128.
	high, low := bits.Mul64(bytes, 10)
	tenths, _ := bits.Div64(high, low, gibBytes)
	if fraction := tenths % 10; fraction != 0 {
		return fmt.Sprintf("%d.%d", tenths/10, fraction)
	}
	return strconv.FormatUint(tenths/10, 10)
}

// ReservedContainerCapacity reserves one fifth of RAM for the host operating
// system and other processes. CPU stay fully schedulable; this change sums
// CPU commitments against the logical core count rather than reserving idle
// cores.
func ReservedContainerCapacity(total HostContainerSize) HostContainerSize {
	return HostContainerSize{Cpus: 0, MemoryBytes: max(total.MemoryBytes/5, minimumHostMemoryReserveBytes)}
}

// SessionOwnsContainer reports whether an active session owns a container
// whose CPU and RAM are charged to its deployment host. A borrowed child
// runs inside its parent's limit, and a session that is being provisioned on a
// bare target or an EC2 instance of its own will have no container.
func SessionOwnsContainer(session *SessionRecord) bool {
	if !session.State.IsActive() {
		return false
	}
	if session.Target != nil {
		return session.Target.OwnsContainer()
	}
	if session.TargetRuntime != nil && !session.TargetRuntime.runsContainer() {
		return false
	}
	return session.State == SessionStateProvisioning || session.State == SessionStateStartupCleanup
}

// AppliedContainerSettings is what a session's environment runs with now: the
// creation settings from the applied snapshot, or the legacy request when no
// snapshot was recorded. A present snapshot is authoritative even when its size
// is unknown. A bare environment has neither a size nor attached directories;
// the ones on the record are saved for a later container.
type AppliedContainerSettings struct {
	ResourceAllocation SessionResourceAllocation
	AdditionalMounts   []AdditionalMount
}

// AppliedContainerSettingsOf is state.rs applied_container_settings (renamed:
// the function and its result type share a name).
func AppliedContainerSettingsOf(session *SessionRecord) AppliedContainerSettings {
	if TargetLocatorIsBare(session.Target) {
		return AppliedContainerSettings{}
	}
	if session.TargetRuntime != nil && session.TargetRuntime.ContainerSettings != nil {
		applied := session.TargetRuntime.ContainerSettings
		return AppliedContainerSettings{applied.ResourceAllocation, applied.AdditionalMounts}
	}
	return AppliedContainerSettings{session.ResourceAllocation, session.AdditionalMounts}
}

// CountedContainerAllocation is the size a session's container is charged
// at, including unknown sizes (nil).
func CountedContainerAllocation(session *SessionRecord) SessionResourceAllocation {
	counted, _ := containerCapacityAllocation(session)
	return counted
}

// SameContainerCapacityAllocation compares the inputs to both physical and pool accounting.
func SameContainerCapacityAllocation(a, b *SessionRecord) bool {
	left, leftCPUs := containerCapacityAllocation(a)
	right, rightCPUs := containerCapacityAllocation(b)
	return leftCPUs == rightCPUs && reflect.DeepEqual(left, right)
}

// When the applied size is unknown, only the pending CPU count can be
// charged to a pool that does not supply this container's RAM.
func containerCapacityAllocation(session *SessionRecord) (SessionResourceAllocation, uint64) {
	if session.Target == nil {
		// Provisioning reserves the next creation, even if a prior snapshot remains.
		return session.ResourceAllocation, 0
	}
	applied, known := AppliedContainerSettingsOf(session).ResourceAllocation.(SessionResourceAllocationContainer)
	if runtime := session.TargetRuntime; runtime != nil && runtime.ContainerSettings != nil {
		if pending := runtime.ContainerSettings.UnconfirmedResize; pending != nil {
			if !known {
				return nil, pending.Cpus
			}
			return applied.Max(*pending), 0
		}
	}
	if !known {
		return nil, 0
	}
	return applied, 0
}

// LocalCapacityHostID is the capacity host of this machine.
const LocalCapacityHostID = "local"

// SSHCapacityHostID is the capacity host of an SSH destination.
func SSHCapacityHostID(host string) string { return "ssh:" + host }

// ContainerPlacement is what a container draws its CPU and RAM from.
type ContainerPlacement struct {
	// HostID is the capacity host the container was created on.
	HostID string
	// Connection is the StorageConnectionOf digest when SSH access is recorded.
	Connection string
	// MachineFingerprint pins a container or reservation to the admitting machine.
	MachineFingerprint string
	// Nitro is whether it is a Nitro sandbox, whose RAM comes from the pool
	// its host set aside at boot. Every other container uses the rest.
	Nitro bool
}

// ContainerPlacementOf is where a locator's container was created. False for a
// locator that names no container.
func ContainerPlacementOf(target TargetLocator) (ContainerPlacement, bool) {
	if target == nil {
		return ContainerPlacement{}, false
	}
	_, host, _, container := target.CpuContainerScope()
	if !container {
		return ContainerPlacement{}, false
	}
	if host == nil {
		return ContainerPlacement{HostID: LocalCapacityHostID}, true
	}
	_, nitro := target.(TargetLocatorSshNitro)
	return ContainerPlacement{HostID: SSHCapacityHostID(*host), Nitro: nitro}, true
}

// SessionContainerPlacement is what a session's container is charged to: where
// it was created, or, while it is still being provisioned, where its recorded
// target access reaches. A target that keeps its ID can be configured on
// another host since. False when the session has recorded neither.
func SessionContainerPlacement(session *SessionRecord) (ContainerPlacement, bool) {
	placement, recorded := ContainerPlacementOf(session.Target)
	runtime := session.TargetRuntime
	if runtime == nil {
		return placement, recorded
	}
	connection, ssh := runtime.Connection.(TargetConnectionSsh)
	if session.Target == nil {
		if !runtime.runsContainer() {
			return ContainerPlacement{}, false
		}
		if !ssh {
			return ContainerPlacement{HostID: LocalCapacityHostID}, true
		}
		placement.HostID = SSHCapacityHostID(connection.SSH.Host)
		placement.Nitro = runtime.Kind == TargetTemplateSshNitro{}.KindName()
		recorded = true
	}
	if ssh && placement.HostID == SSHCapacityHostID(connection.SSH.Host) {
		target := SshTargetFromSshConnection(&connection.SSH)
		placement.Connection = StorageConnectionOf(&target)
		placement.MachineFingerprint = runtime.MachineFingerprint
	}
	return placement, recorded
}

// ContainerCharge is one live, reserved or retired container.
type ContainerCharge struct {
	ContainerPlacement
	// SessionID is the session whose own container this one replaces. Until the
	// old one is gone both can hold resources of a host, so a session is
	// charged there once, at the larger size. Empty for a container that
	// replaces none.
	SessionID string
	// Allocation is the size it is charged at, nil when unknown.
	Allocation SessionResourceAllocation
	// Pending CPUs still count against shared CPU capacity when RAM is unknown.
	pendingCPUs uint64
}

// ContainerChargeForSession counts applied limits and any unconfirmed resize.
func ContainerChargeForSession(placement ContainerPlacement, session *SessionRecord) ContainerCharge {
	allocation, pending := containerCapacityAllocation(session)
	return ContainerCharge{ContainerPlacement: placement, SessionID: session.ID, Allocation: allocation, pendingCPUs: pending}
}

// HostContainerCharges selects the owners, reservations and retired containers
// on one machine. Only owners with no recorded placement use the current
// target configuration to decide where and under which runtime they run.
func HostContainerCharges(matches func(ContainerPlacement) bool, targetIDs, nitroTargetIDs []string, sessions []*SessionRecord, charges []ContainerCharge) []ContainerCharge {
	var matched []ContainerCharge
	for _, session := range sessions {
		if !SessionOwnsContainer(session) {
			continue
		}
		placement, recorded := SessionContainerPlacement(session)
		if recorded {
			if !matches(placement) {
				continue
			}
		} else {
			if !slices.Contains(targetIDs, session.TargetTemplateID) {
				continue
			}
			placement.Nitro = slices.Contains(nitroTargetIDs, session.TargetTemplateID)
		}
		matched = append(matched, ContainerChargeForSession(placement, session))
	}
	for _, other := range charges {
		if matches(other.ContainerPlacement) {
			matched = append(matched, other)
		}
	}
	return matched
}

// ComputeHostContainerCapacity counts the selected charges against one budget.
// When the total is a Nitro pool, other containers on the host take CPU but
// none of its RAM, so an unknown size of theirs does not hide what is left.
// When it is physical memory, every container takes from it, a Nitro sandbox
// too: the pool is reserved out of the host's RAM.
func ComputeHostContainerCapacity(total HostContainerSize, memoryIsPool bool, charges []ContainerCharge) HostContainerCapacity {
	// A pool set aside at boot is already net of the host's own needs.
	reserved := HostContainerSize{}
	if !memoryIsPool {
		reserved = ReservedContainerCapacity(total)
	}
	saturatingSub := func(a, b uint64) uint64 {
		if a < b {
			return 0
		}
		return a - b
	}
	saturatingAdd := func(a, b uint64) uint64 {
		if sum := a + b; sum >= a {
			return sum
		}
		return math.MaxUint64
	}
	usable := HostContainerSize{
		Cpus:        saturatingSub(total.Cpus, reserved.Cpus),
		MemoryBytes: saturatingSub(total.MemoryBytes, reserved.MemoryBytes),
	}
	var committed HostContainerSize
	complete := true
	bySession := map[string]HostContainerSize{}
	for _, charge := range charges {
		sessionID := charge.SessionID
		container, known := charge.Allocation.(SessionResourceAllocationContainer)
		if memoryIsPool && !charge.Nitro {
			container.Cpus = max(container.Cpus, charge.pendingCPUs)
			container.MemoryBytes = 0
		} else if !known {
			complete = false
			break
		}
		held := bySession[sessionID]
		if sessionID != "" {
			bySession[sessionID] = HostContainerSize{Cpus: max(held.Cpus, container.Cpus), MemoryBytes: max(held.MemoryBytes, container.MemoryBytes)}
		}
		// Only what this container adds to the session's earlier one.
		committed.Cpus = saturatingAdd(committed.Cpus, saturatingSub(container.Cpus, held.Cpus))
		committed.MemoryBytes = saturatingAdd(committed.MemoryBytes, saturatingSub(container.MemoryBytes, held.MemoryBytes))
	}
	if !complete {
		committed = usable
	}
	return HostContainerCapacity{
		Total:     total,
		Reserved:  reserved,
		Committed: committed,
		Remaining: HostContainerSize{
			Cpus:        saturatingSub(usable.Cpus, committed.Cpus),
			MemoryBytes: saturatingSub(usable.MemoryBytes, committed.MemoryBytes),
		},
		Complete: complete,
	}
}

// NitroSandboxCapacity is what a Nitro sandbox may take on a host that also
// runs other containers. pool is the host's capacity against its Nitro pool
// and physical its capacity against physical memory less the reserve, both
// from ComputeHostContainerCapacity. A sandbox must fit both: the pool limits
// what the engine can allocate, and the pool is reserved out of the host's
// RAM, which the other containers draw on as well. The result is the pool's
// figures with no more RAM left than physical memory has, and it is complete
// only when both are.
func NitroSandboxCapacity(pool, physical HostContainerCapacity) HostContainerCapacity {
	capacity := pool
	capacity.Complete = pool.Complete && physical.Complete
	if !physical.Complete {
		capacity.Remaining.MemoryBytes = 0
	} else {
		capacity.Remaining.MemoryBytes = min(pool.Remaining.MemoryBytes, physical.Remaining.MemoryBytes)
	}
	return capacity
}

// Refuses reports whether admission must refuse this allocation. CPU is
// always allowed to overcommit. RAM refuses only where memoryIsHardLimit
// (see ContainerMemoryIsHardLimit); there an incomplete budget also
// refuses, because unknown usage must not count as zero.
func (c *HostContainerCapacity) Refuses(allocation SessionResourceAllocation, memoryIsHardLimit bool) bool {
	container, ok := allocation.(SessionResourceAllocationContainer)
	if !ok {
		return true
	}
	return memoryIsHardLimit && (!c.Complete || c.Remaining.MemoryBytes < container.MemoryBytes)
}

// RefusalMessage is why Refuses refused, for the person.
func (c *HostContainerCapacity) RefusalMessage(allocation SessionResourceAllocation, reason string) string {
	return c.RefusalWords(allocation, reason).English()
}

// RefusalWords is RefusalMessage in pieces, for each client's language to
// word; reason stays the clause the target gave.
func (c *HostContainerCapacity) RefusalWords(allocation SessionResourceAllocation, reason string) l10n.Message {
	if !c.Complete {
		return l10n.Msg("a live container on this host has no recorded RAM size, so Mjolnir cannot work out the RAM left safely")
	}
	var requested uint64
	if container, ok := allocation.(SessionResourceAllocationContainer); ok {
		requested = container.MemoryBytes
	}
	return l10n.Msg("this session asks for %s GiB of RAM, but this host has %s GiB left after its reserve and live containers. Mjolnir enforces this host's RAM budget because %s. Suspend or stop a session on this host, or choose less RAM. Mjolnir does not stop sessions automatically",
		FloorGibTenths(requested), FloorGibTenths(c.Remaining.MemoryBytes), reason)
}

// OvercommitWarning is the one-sentence warning a launch surface shows when
// this allocation asks for more RAM than is left, or false when it fits. CPU
// never warns: it is shared by design and always overcommits. An incomplete
// budget has nothing left, so it warns that the RAM left is unknown; a
// surface that already says so itself skips it. It is in English: the daemon
// logs it and returns it with an admission.
func (c *HostContainerCapacity) OvercommitWarning(allocation SessionResourceAllocation) (string, bool) {
	words, ok := c.OvercommitWords(allocation)
	return words.English(), ok
}

// DisplayOvercommitWarning is OvercommitWarning in the interface's language,
// for the terminal's launch wizard.
func (c *HostContainerCapacity) DisplayOvercommitWarning(allocation SessionResourceAllocation) (string, bool) {
	words, ok := c.OvercommitWords(allocation)
	return words.In(l10n.Current()), ok
}

// OvercommitWords is OvercommitWarning in pieces, for each client's language
// to word.
func (c *HostContainerCapacity) OvercommitWords(allocation SessionResourceAllocation) (l10n.Message, bool) {
	container, ok := allocation.(SessionResourceAllocationContainer)
	if !ok || c.Remaining.MemoryBytes >= container.MemoryBytes {
		return l10n.Message{}, false
	}
	if c.Complete {
		return l10n.Msg("Asks for more RAM than the %s GiB left on this host; it will still start.",
			FloorGibTenths(c.Remaining.MemoryBytes)), true
	}
	return l10n.Msg("A live container on this host has no recorded size, so the RAM left is unknown; it will still start."), true
}

// ClampContainerSize clamps a container size to a host reading, preserving
// the TUI's minimum of one CPU and one byte when a host reports zero totals.
func ClampContainerSize(size HostContainerSize, limits *HostContainerSize) HostContainerSize {
	if limits == nil {
		return HostContainerSize{Cpus: max(size.Cpus, 1), MemoryBytes: max(size.MemoryBytes, 1)}
	}
	return HostContainerSize{
		Cpus:        min(size.Cpus, max(limits.Cpus, 1)),
		MemoryBytes: min(size.MemoryBytes, max(limits.MemoryBytes, 1)),
	}
}

// ContainerSizeSource names the tier a default container size came from.
type ContainerSizeSource string

const (
	ContainerSizeSourceBundle     ContainerSizeSource = "bundle"
	ContainerSizeSourceTarget     ContainerSizeSource = "target"
	ContainerSizeSourceRemembered ContainerSizeSource = "remembered"
	ContainerSizeSourceBaseline   ContainerSizeSource = "baseline"
)

// ContainerSizeDefaults are the inputs to a session's default container
// size. Each is nil when that tier has nothing to say.
type ContainerSizeDefaults struct {
	// Bundle is the session's `[bundles.<id>]` cpus/memory, read from live
	// config (`Config.BundleContainerSize`).
	Bundle *HostContainerSize
	// Target is the destination `[targets.<id>]` cpus/memory.
	Target *HostContainerSize
	// Remembered is the host's saved size (`host_container_sizes`).
	Remembered *HostContainerSize
	// Limits are the host's latest totals; the winner is clamped to them.
	Limits *HostContainerSize
}

// ResolvedContainerSize is a default container size and the tier it came
// from.
type ResolvedContainerSize struct {
	Size   HostContainerSize
	Source ContainerSizeSource
}

// ResolveDefaultContainerSize is the one owner of the default container
// size's precedence. A size the user gives for this session (`--cpus`,
// `--memory-gib`, the wizard's editor) is not a default and always wins;
// below it:
//
//  1. the project bundle's configured size (`[bundles.<id>]`),
//  2. the target's configured size (`[targets.<id>]`),
//  3. the size remembered for the host (`host_container_sizes`),
//  4. the baseline of 4 CPUs / 8 GiB,
//
// clamped to the host's latest totals when available. Configuration ranks
// above the remembered row so a saved launch choice never silently
// overrides a size written in config.toml.
func ResolveDefaultContainerSize(defaults ContainerSizeDefaults) ResolvedContainerSize {
	size := HostContainerSize{Cpus: BaselineContainerCpus, MemoryBytes: BaselineContainerMemoryBytes}
	source := ContainerSizeSourceBaseline
	switch {
	case defaults.Bundle != nil:
		size, source = *defaults.Bundle, ContainerSizeSourceBundle
	case defaults.Target != nil:
		size, source = *defaults.Target, ContainerSizeSourceTarget
	case defaults.Remembered != nil:
		size, source = *defaults.Remembered, ContainerSizeSourceRemembered
	}
	return ResolvedContainerSize{Size: ClampContainerSize(size, defaults.Limits), Source: source}
}

// DefaultContainerSize resolves the default size of a container on target:
// it reads the target's configured size and the size remembered for its host,
// and applies ResolveDefaultContainerSize. False for a target that is not a
// container.
func DefaultContainerSize(target TargetTemplate, bundle *HostContainerSize, remembered SnapshotMap[string, HostContainerSize], limits *HostContainerSize) (ResolvedContainerSize, bool) {
	container := target.Container()
	if container == nil {
		return ResolvedContainerSize{}, false
	}
	defaults := ContainerSizeDefaults{Bundle: bundle, Target: container.DefaultHostContainerSize(), Limits: limits}
	if host, ok := ContainerSizeHost(target); ok {
		if size, found := remembered.Get(host); found {
			defaults.Remembered = &size
		}
	}
	return ResolveDefaultContainerSize(defaults), true
}

// ContainerSizeOverride is the part of a container size a caller named. A nil
// field takes the default size's value.
type ContainerSizeOverride struct {
	Cpus        *uint64
	MemoryBytes *uint64
}

// Apply is size with the named fields replaced.
func (o ContainerSizeOverride) Apply(size HostContainerSize) HostContainerSize {
	if o.Cpus != nil {
		size.Cpus = *o.Cpus
	}
	if o.MemoryBytes != nil {
		size.MemoryBytes = *o.MemoryBytes
	}
	return size
}

func defaultSessionWorkspaceID() string { return DefaultWorkspaceID }

// DestructionFailurePrefix and its siblings are how a failed lifecycle
// operation's reason begins in SessionRecord.LastError.
//
// A close that fails is non-destructive: the session goes back to the state
// it was running in. Its reason therefore has to be published for a live
// session, which the raw error chains in the same field never are. The
// controller composes a sentence for the person and records its kind
// (SessionFailureKind) beside it; the projection reads the kind to tell the
// two apart. The prefix is only how the sentence begins. Nothing decides by
// it, except the migration that gave a kind to rows written before kinds
// were stored.
const DestructionFailurePrefix = "the destruction did not finish"

const CloseFailurePrefix = "stopping the session did not finish"

// The migration for rows without a failure kind still recognizes this
// prefix. Older failures also store it as a translatable message.
var _ = l10n.Msg("the suspension did not finish")

const RestartFailurePrefix = "Restart failed"

const MoveFailurePrefix = "the move did not finish"

const ContainerUpgradeFailurePrefix = "the container upgrade did not finish; its environment and recovery intent were retained"

// SessionFailureKind is what kind of failure a session's LastError records,
// for the failures the controller decides by. Empty is any other failure: a
// raw error chain. Stored in session_failure_facts.kind, so the names stay.
type SessionFailureKind string

const (
	SessionFailureClose            SessionFailureKind = "close"
	SessionFailureRestart          SessionFailureKind = "restart"
	SessionFailureMove             SessionFailureKind = "move"
	SessionFailureContainerUpgrade SessionFailureKind = "container_upgrade"
	SessionFailureDestruction      SessionFailureKind = "destruction"
	// SessionFailureDeferredCleanup: a target cleanup that ran after the
	// session quiesced failed. Not public: its text is a raw error.
	SessionFailureDeferredCleanup SessionFailureKind = "deferred_cleanup"
	// SessionFailureDeferredCleanupKeptCheckout: a deferred target cleanup
	// kept the checkout because no verified recovery copy covers it. The
	// cleanup is not retried at startup while that holds. Not public: its
	// text is a raw error.
	SessionFailureDeferredCleanupKeptCheckout SessionFailureKind = "deferred_cleanup_kept_checkout"
	// Only physical loss permits automatic disposal of a retained remote target.
	SessionFailureTargetMissing SessionFailureKind = "target_missing"
	SessionFailureHostRemoved   SessionFailureKind = "host_removed"
	// SessionFailureArchiveRecovery: archive kept the session and its
	// recovery data because the recovery check refused. Cleared when that
	// check passes again. Not public: it names repository paths.
	SessionFailureArchiveRecovery SessionFailureKind = "archive_recovery"
	// SessionFailureFinalLaunch: a launch failed with a final refusal
	// (Refusal.IsFinal), so running the same launch request again cannot
	// help and Retry launch is not offered. Not public: its text is a raw
	// error chain.
	SessionFailureFinalLaunch SessionFailureKind = "final_launch"
)

// CreateRecordKeptCode is the code of a create wait's answer whose session
// record, read in the same snapshot, is a create that failed before it
// launched: the failed session is left, to retry or remove. An answer without
// it says nothing about how the create ended: the session may be gone, or may
// have launched and failed later.
const CreateRecordKeptCode = "create_record_kept"

// Public is whether the failure's text is a sentence the controller
// composed for the person, safe to publish whatever state the session is in.
func (k SessionFailureKind) Public() bool {
	switch k {
	case SessionFailureClose, SessionFailureRestart, SessionFailureMove,
		SessionFailureContainerUpgrade, SessionFailureDestruction:
		return true
	case SessionFailureDeferredCleanup, SessionFailureDeferredCleanupKeptCheckout, SessionFailureTargetMissing, SessionFailureHostRemoved,
		SessionFailureArchiveRecovery, SessionFailureFinalLaunch:
		return false
	}
	return false
}

// PrefixWords is how the published sentence of a public failure begins.
func (k SessionFailureKind) PrefixWords() l10n.Message {
	switch k {
	case SessionFailureClose:
		return l10n.Msg(CloseFailurePrefix)
	case SessionFailureRestart:
		return l10n.Msg(RestartFailurePrefix)
	case SessionFailureMove:
		return l10n.Msg(MoveFailurePrefix)
	case SessionFailureContainerUpgrade:
		return l10n.Msg(ContainerUpgradeFailurePrefix)
	case SessionFailureDestruction:
		return l10n.Msg(DestructionFailurePrefix)
	case SessionFailureDeferredCleanup, SessionFailureDeferredCleanupKeptCheckout, SessionFailureTargetMissing, SessionFailureHostRemoved,
		SessionFailureArchiveRecovery, SessionFailureFinalLaunch:
		// Not published: its text is a raw error, with no sentence to begin.
		return l10n.Message{}
	}
	return l10n.Message{}
}

// KindedSessionFailure is the kind of one recorded failure text, and the
// text in pieces when its writer made it in pieces: each reader words it in
// their own language.
type KindedSessionFailure struct {
	Kind  SessionFailureKind
	Text  string
	Words *l10n.Message
}

// SetLastFailure records text as this session's failure of kind.
func (r *SessionRecord) SetLastFailure(kind SessionFailureKind, text string) {
	r.LastError = &text
	r.LastFailure = nil
	if kind != "" {
		r.LastFailure = &KindedSessionFailure{Kind: kind, Text: text}
	}
}

// SetLastFailureWords records a sentence made in pieces as this session's
// failure of kind. The English it reads as is the recorded text.
func (r *SessionRecord) SetLastFailureWords(kind SessionFailureKind, words l10n.Message) {
	text := words.English()
	r.LastError = &text
	r.LastFailure = &KindedSessionFailure{Kind: kind, Text: text, Words: &words}
}

// CopyLastFailure makes this session's failure the one source records.
func (r *SessionRecord) CopyLastFailure(source *SessionRecord) {
	r.LastError, r.LastFailure = nil, nil
	if source.LastError == nil {
		return
	}
	text := *source.LastError
	r.LastError = &text
	if fact := source.lastFailure(); fact != nil {
		copied := *fact
		r.LastFailure = &copied
	}
}

// lastFailure is the fact that belongs to LastError, or nil.
func (r *SessionRecord) lastFailure() *KindedSessionFailure {
	if r.LastError == nil || r.LastFailure == nil || r.LastFailure.Text != *r.LastError {
		return nil
	}
	return r.LastFailure
}

// LastFailureFact is the fact recorded with LastError, for the store and for
// a writer that carries the failure to another record; nil when there is
// none.
func (r *SessionRecord) LastFailureFact() *KindedSessionFailure { return r.lastFailure() }

// LastErrorWords is LastError in pieces, when its writer made it in pieces.
func (r *SessionRecord) LastErrorWords() *l10n.Message {
	if fact := r.lastFailure(); fact != nil {
		return fact.Words
	}
	return nil
}

// FailureKind is the kind of the failure LastError records, or empty when
// there is none or its writer named no kind.
func (r *SessionRecord) FailureKind() SessionFailureKind {
	if fact := r.lastFailure(); fact != nil {
		return fact.Kind
	}
	return ""
}

// TargetLabel is how a target is named beside a session, wherever a surface
// shows one.
//
// A bare target (local-bare, ssh-bare) opens a project directory directly,
// so the target alone does not say what the session was working on and the
// project's own folder name is appended. Every other kind names a
// provisioned environment that already identifies itself, so the target id
// stands alone. A target id the configuration no longer holds is shown
// verbatim, because its kind is no longer known.
//
// Shared so the live session summary and the Resume dialog's archived rows
// cannot drift apart: SessionRecord.ProjectTarget calls this, and so does
// the archived row built from the SessionWiki index.
func TargetLabel(config *Config, targetID string, project *string) string {
	switch config.Targets[targetID].(type) {
	case TargetTemplateLocalBare, TargetTemplateSshBare:
	default:
		return targetID
	}
	if project == nil {
		return targetID
	}
	directory, ok := stateFileName(*project)
	if !ok {
		return targetID
	}
	return targetID + "/" + directory
}

// stateFileName is Path::file_name: the last component unless it is "..",
// or false when the path ends at a root or prefix.
func stateFileName(path string) (string, bool) {
	components := statePathComponents(path)
	if len(components) == 0 {
		return "", false
	}
	last := components[len(components)-1]
	if last == "/" || last == ".." || last == "." {
		return "", false
	}
	return last, true
}

// StartSelection is a session's starting selection in the terms the API and
// CLI use.
type StartSelection struct {
	// At is the commit the workspace started checked out at.
	At *string
	// Branch is the branch created at At, or the existing branch checked out
	// without it.
	Branch *string
	// Base is the diff base; At unless the caller named another.
	Base *string
	// NoLaterHistory: the workspace started with At, Base and their
	// ancestors only.
	NoLaterHistory bool
}

// IsYoloTarget reports whether this session's harness runs without
// approvals on its recorded target (a container, or permissions = "yolo").
func (r *SessionRecord) IsYoloTarget(config *Config) bool {
	settings, err := r.TargetRuntimeSettings(config)
	return err == nil && settings.IsYolo()
}

// EffectiveOracle returns the session override or global choices for Mjolnir delegation.
func (r *SessionRecord) EffectiveOracle(subagents *SubagentConfig) []SubagentChoice {
	if r.Subagents == nil {
		return nil
	}
	policy := r.Subagents.ForLaunch(r.HarnessKind, nil)
	if !policy.OracleEnabled() {
		return nil
	}
	if choice := r.OracleChoice; choice != nil && strings.TrimSpace(choice.Model) != "" {
		return []SubagentChoice{*choice}
	}
	return subagents.Choices(SubagentTaskTypeOracle)
}

// IsCleanlyStopped: a completed close has no failure left to report. A
// stopped record retaining an error is a failed resume and still needs
// reconciliation.
func (r *SessionRecord) IsCleanlyStopped() bool {
	return r.State == SessionStateStopped && r.LastError == nil
}

// ReviewUnavailable is why review cannot run for this session, when it
// cannot: it was accepted without a committed Git checkout. The record
// stores only the reason, so each reader words it in its own language.
func (r *SessionRecord) ReviewUnavailable() (l10n.Message, bool) {
	if reason, ok := r.Project.PrimaryPlainDirectory(); ok {
		return PlainDirectoryReviewOff(reason), true
	}
	return l10n.Message{}, false
}

// RecordCheckout is SessionRecord::checkout (renamed: the record has a
// Checkout field). It is the checkout shape recorded by this session,
// before State applies any sub-agent borrowing relationship. Call
// StateState.Checkout whenever State is available so a child resolves to
// its parent's owner.
func (r *SessionRecord) RecordCheckout() Checkout {
	return deriveRecordCheckout(r)
}

// StartSelection is the starting selection this record stores, as at,
// branch and base. The record keeps the older field layout, so this is the
// one place that maps it to the public names.
func (r *SessionRecord) StartSelection() StartSelection {
	var selection StartSelection
	if r.Checkout != nil {
		at := r.Checkout.Commit
		selection.At = &at
		selection.Branch = cloneStringPointer(r.Checkout.Branch)
		selection.NoLaterHistory = r.Checkout.NoLaterHistory
	}
	if selection.Branch == nil {
		selection.Branch = cloneStringPointer(r.LaunchBranch)
	}
	selection.Base = cloneStringPointer(r.LaunchBase)
	if selection.Base == nil {
		selection.Base = cloneStringPointer(selection.At)
	}
	return selection
}

// PublicationState is the cached verdict for an independent clone. Active
// checkouts are unknown until a new checkpoint binds an assessment to their
// exact contents.
func (r *SessionRecord) PublicationState() (PublicationState, bool) {
	return r.PublicationStateIn(r.RecordCheckout())
}

// RequiresPublication is evaluated on the resolved checkout. A borrowing
// child owns no checkout to publish.
func RequiresPublication(checkout Checkout) bool {
	switch checkout := checkout.(type) {
	case CheckoutManagedWorktree:
		return checkout.Worktree != nil && checkout.Worktree.Kind == ManagedCheckoutKindClone
	case CheckoutManagedWorkspace:
		return true
	case CheckoutAttached, CheckoutBorrowed:
	}
	return false
}

// PublicationStateIn is PublicationState for the checkout State resolved
// for this session.
func (r *SessionRecord) PublicationStateIn(checkout Checkout) (PublicationState, bool) {
	if !RequiresPublication(checkout) {
		return "", false
	}
	if r.State.IsActive() {
		return PublicationStateUnknown, true
	}
	return r.RecoveryPublicationState(), true
}

// RecoveryPublicationState reports whether the saved copies are published.
// Checkout ownership and lifecycle eligibility are decided by the caller.
func (r *SessionRecord) RecoveryPublicationState() PublicationState {
	evidence := r.CurrentPublication()
	if evidence == nil {
		return PublicationStateUnknown
	}
	if evidence.Dirty || evidence.Stashed {
		return PublicationStateUnpublished
	}
	return evidence.State
}

// CanArchivePublishedWork checks the saved proof shared by preview and
// teardown. A local source can preserve exact tags without publishing them.
// The caller must still check ownership and revalidate any source tags.
func (r *SessionRecord) CanArchivePublishedWork() bool {
	p := r.CurrentPublication()
	return p != nil && !p.Dirty && !p.Stashed && (p.State == PublicationStatePublished || p.SourceTags != nil)
}

// ExecutionEnforcement is how this session's harness realizes its target's
// execution policy: the policy recorded when its target was selected, so a
// later change to the target template does not move it, and the profile's
// approval choices (Muse auto-review, Claude permission mode). False when
// the policy cannot be resolved or the harness keeps its own configuration.
func (r *SessionRecord) ExecutionEnforcement(config *Config) (ExecutionEnforcement, bool) {
	settings, err := r.TargetRuntimeSettings(config)
	if err != nil {
		return ExecutionEnforcement{}, false
	}
	choices := DefaultApprovalChoices()
	choices.MjolnirGuardian = config.Guardian.Enabled
	if profile, ok := config.Profiles[r.LastProfile]; ok {
		choices = config.ProfileApprovalChoices(profile)
	}
	return r.HarnessKind.ResolveExecutionEnforcement(settings.ExecutionPolicy, choices)
}

// RuntimeWithPlacement resolves legacy borrowers that recorded a runtime
// only on their environment. A moved owner cannot identify the old target.
func (r *SessionRecord) RuntimeWithPlacement(ownerID string, target TargetLocator, runtime *TargetRuntimeSettings) *TargetRuntimeSettings {
	if r.TargetRuntime == nil && ownerID != r.ID && r.Target != nil && target != nil && target.SameResource(r.Target) {
		return runtime
	}
	return r.TargetRuntime
}

// TargetRuntimeSettings is the target access settings this session's
// commands use: the ones recorded when its target was selected, with the
// machine's current ssh options while they still reach the same host, user,
// and port, or the configured target's when nothing was recorded.
func (r *SessionRecord) TargetRuntimeSettings(config *Config) (*TargetRuntimeSettings, error) {
	return TargetRuntimeSettingsFor(r.ID, r.TargetTemplateID, r.MachineID, r.Target, r.TargetRuntime, config)
}

// HostOS is the system of this session's host, which decides how the names in
// its profile's environment are read. A session whose target settings are
// gone has no other answer than this machine's system.
func (r *SessionRecord) HostOS(config *Config) SshHostOs {
	runtime, err := r.TargetRuntimeSettings(config)
	if err != nil {
		return ThisMachineOS()
	}
	return runtime.HostOS()
}

// PublicError is the recorded failure that is safe to publish whatever
// state this session is in, because the controller wrote it for the person
// rather than copying an error chain into it.
func (r *SessionRecord) PublicError() (string, bool) {
	if r.FailureKind().Public() {
		return *r.LastError, true
	}
	return "", false
}

// ConfigurationIssue: configuration drift belongs to this session, not the
// entire controller. The diagnostic contains only public identifiers, so
// both UIs can show it.
func (r *SessionRecord) ConfigurationIssue(config *Config) (string, bool) {
	words, ok := r.ConfigurationIssueIn(r.RecordCheckout(), config)
	return words.English(), ok
}

// ConfigurationIssueIn is ConfigurationIssue for the checkout State
// resolved for this session. A sub-agent borrows its owner's checkout,
// which the record alone cannot name.
func (r *SessionRecord) ConfigurationIssueIn(checkout Checkout, config *Config) (l10n.Message, bool) {
	if !r.State.IsActive() {
		return l10n.Message{}, false
	}
	var issues []any
	if profile, ok := config.Profiles[r.LastProfile]; !ok {
		issues = append(issues, l10n.Msg("missing profile %s", debugString(r.LastProfile)))
	} else if profile.Kind != r.HarnessKind {
		issues = append(issues, l10n.Msg("expects %s, but profile %s is %s",
			HarnessKindDebug(r.HarnessKind), debugString(r.LastProfile), HarnessKindDebug(profile.Kind)))
	}
	if _, ok := checkout.ProjectDirectory(); !ok && r.ProjectBundle(config) == nil {
		issues = append(issues, l10n.Msg("missing bundle %s", debugString(r.BundleID)))
	}
	if _, ok := config.Targets[r.TargetTemplateID]; r.TargetRuntime == nil && !ok {
		issues = append(issues, l10n.Msg("missing target template %s", debugString(r.TargetTemplateID)))
	}
	if len(issues) == 0 {
		return l10n.Message{}, false
	}
	return l10n.Msg("Session %s needs configuration repair: %s. Restore these entries in config.toml, then retry. Use Detect profiles and Detect runtimes in Settings to rediscover installed agents and runtimes.",
		debugString(r.ID), listWords("%s; %s", issues)), true
}

// HarnessKindDebug is HarnessKind's Rust Debug name.
func HarnessKindDebug(kind HarnessKind) string {
	switch kind {
	case HarnessKindCodex:
		return "Codex"
	case HarnessKindClaude:
		return "Claude"
	case HarnessKindKimi:
		return "Kimi"
	case HarnessKindGrok:
		return "Grok"
	case HarnessKindMuse:
		return "Muse"
	case HarnessKindMuseNative:
		return "MuseNative"
	case HarnessKindOpenCode:
		return "OpenCode"
	case HarnessKindDsh:
		return "Dsh"
	case HarnessKindAntigravity:
		return "Antigravity"
	case HarnessKindMcode:
		return "Mcode"
	case HarnessKindVibe:
		return "Vibe"
	case HarnessKindCopilot:
		return "Copilot"
	}
	return string(kind)
}

func (r *SessionRecord) ValidateConfiguration(config *Config) error {
	return r.ValidateConfigurationIn(r.RecordCheckout(), config)
}

func (r *SessionRecord) ValidateConfigurationIn(checkout Checkout, config *Config) error {
	if issue, ok := r.ConfigurationIssueIn(checkout, config); ok {
		return RefusalPreconditionMsg(issue)
	}
	return nil
}

// ListedTitle is the name a listing shows: a name a person or the harness
// gave, else the title the session was created with, else its id. A
// session nobody named would otherwise be named by its id, which every
// listing already prints beside it; the title it was created with says more
// (launch findings F-12 and R2-8). A name a person typed beats one the
// harness generated. Every place that names a session uses this, or
// ListedSessionTitle where only the stored columns are at hand.
func (r *SessionRecord) ListedTitle() string {
	return ListedSessionTitle(r.ID, r.Title, r.SessionTitleOverride, r.ACPSessionTitle)
}

// GivenName is the manual name, harness title, or first-prompt provisional
// title, as opposed to the creation title. A manual name comes first. A
// rename prompt starts from this; everything that only needs the name uses
// ListedTitle.
func (r *SessionRecord) GivenName() (string, bool) {
	if r.SessionTitleOverride != nil {
		return *r.SessionTitleOverride, true
	}
	if r.ACPSessionTitle != nil {
		return *r.ACPSessionTitle, true
	}
	return "", false
}

// HasGivenName reports whether this session has a manual name, harness
// title, or first-prompt provisional title. Modes that number unnamed
// sessions use this.
func (r *SessionRecord) HasGivenName() bool {
	_, ok := r.GivenName()
	return ok
}

// IsNamedByID reports whether the session has no name but its id: the list
// would print the id twice, so callers fall back to a description or the
// short id.
func (r *SessionRecord) IsNamedByID() bool { return r.ListedTitle() == r.ID }

// MessageName is the listed title as one bounded line, for text that goes
// to an agent or into a message header: whitespace folds onto one line and
// a long title is cut with an ellipsis. See BoundedOneLine.
func (r *SessionRecord) MessageName() string {
	return BoundedOneLine(r.ListedTitle(), MessageNameChars)
}

// ProjectName is the project this session works in, as the session list
// and the chat header both name it: the source repository of a managed
// worktree, else the project directory, else the bundle's primary
// repository, else the bundle id.
func (r *SessionRecord) ProjectName(config *Config) string {
	if r.Project != nil {
		return r.Project.DisplayName()
	}
	switch checkout := r.RecordCheckout().Effective().(type) {
	case CheckoutManagedWorktree:
		return pathLeaf(checkout.Worktree.SourceRepository)
	case CheckoutAttached:
		return pathLeaf(checkout.Path)
	case CheckoutManagedWorkspace:
		return r.bundleSourceName(config)
	case CheckoutBorrowed:
		panic("effective checkout resolves borrowing")
	}
	panic(fmt.Sprintf("unclassified checkout %T", r.RecordCheckout().Effective()))
}

// ProjectTarget is the target label used by the live session summary. Bare
// targets identify the project directory they open directly; workspace
// targets already identify the provisioned environment on their own.
func (r *SessionRecord) ProjectTarget(config *Config, targetID string) string {
	return TargetLabel(config, targetID, SourceProjectDirectory(r.RecordCheckout()))
}

// SourceProjectDirectory returns the original directory selected on a bare
// target, which can be a subdirectory of a managed checkout's source repository.
func SourceProjectDirectory(checkout Checkout) *string {
	switch c := checkout.Effective().(type) {
	case CheckoutManagedWorktree:
		source := c.Worktree.SourceProjectDirectory
		return &source
	case CheckoutAttached:
		return &c.Path
	case CheckoutManagedWorkspace:
		return nil
	case CheckoutBorrowed:
		panic("effective checkout resolves borrowing")
	}
	panic(fmt.Sprintf("unclassified checkout %T", checkout))
}

// ProjectSource is the stable source identity used to group sessions.
// Managed worktrees point back at their source repository, raw sessions use
// their project directory until their Git origin is resolved, and bundle
// sessions use their complete canonical repository set when configured.
func (r *SessionRecord) ProjectSource(config *Config) ProjectSourceIdentity {
	if r.Project != nil {
		key, err := r.Project.SourceKey()
		if err != nil {
			panic("accepted project has complete identities")
		}
		full := make([]string, 0, len(r.Project.Identities))
		for _, name := range slices.Sorted(maps.Keys(r.Project.Identities)) {
			full = append(full, DisplayRepositoryIdentity(r.Project.Identities[name]).Key())
		}
		return ProjectSourceIdentity{Key: key, Short: r.Project.DisplayName(), Full: strings.Join(full, " + ")}
	}
	switch checkout := r.RecordCheckout().Effective().(type) {
	case CheckoutManagedWorktree:
		return ProjectSourceIdentityPath(checkout.Worktree.SourceRepository, nil)
	case CheckoutAttached:
		var remote *string
		switch target := r.Target.(type) {
		case TargetLocatorSshBare:
			host := target.Host
			remote = &host
		case TargetLocatorSshHostBare:
			host := target.Host
			remote = &host
		default:
		}
		return ProjectSourceIdentityPath(checkout.Path, remote)
	case CheckoutManagedWorkspace:
		if identity := r.bundleSourceIdentity(config); identity != nil {
			return *identity
		}
		return ProjectSourceIdentity{
			Key:   "bundle:" + r.BundleID,
			Short: pathLeaf(r.BundleID),
			Full:  r.BundleID,
		}
	case CheckoutBorrowed:
		panic("effective checkout resolves borrowing")
	}
	panic(fmt.Sprintf("unclassified checkout %T", r.RecordCheckout().Effective()))
}

// bundleSourceName resolves the display name shared by session headings,
// chat headers, and resume details for a bundle-backed session.
func (r *SessionRecord) bundleSourceName(config *Config) string {
	if identity := r.bundleSourceIdentity(config); identity != nil {
		return identity.Short
	}
	return pathLeaf(r.BundleID)
}

// bundleSourceIdentity resolves the canonical identity of every repository
// in a bundle for grouping and display naming.
func (r *SessionRecord) bundleSourceIdentity(config *Config) *ProjectSourceIdentity {
	bundle := r.ProjectBundle(config)
	if bundle == nil {
		return nil
	}
	sources := make([]ProjectSourceIdentity, 0, len(bundle.Repositories))
	for i := range bundle.Repositories {
		source := repositorySourceIdentity(&bundle.Repositories[i])
		if source == nil {
			return nil
		}
		sources = append(sources, *source)
	}
	return ProjectSourceIdentityBundle(sources)
}

// ProjectBundle: the accepted definition survives saved-project merges and
// config edits.
func (r *SessionRecord) ProjectBundle(config *Config) *ProjectBundle {
	if r.Project != nil {
		return &r.Project.Bundle
	}
	if bundle, ok := config.Bundles[r.BundleID]; ok {
		return &bundle
	}
	return nil
}

// AttachedDirectories returns the directories the session's agent opens.
// A Nitro session keeps its saved directories on the record and in its applied
// settings for a later Move, but its sandbox opens none. The environment the
// session has decides, as for SessionContainerPlacement: its target, then its
// recorded target access, and only then its configured target, which can have
// been edited or removed since.
func (r *SessionRecord) AttachedDirectories(config *Config) []AdditionalMount {
	mounts := AppliedContainerSettingsOf(r).AdditionalMounts
	if len(mounts) == 0 {
		return nil
	}
	if r.Target != nil {
		if _, nitro := r.Target.(TargetLocatorSshNitro); nitro {
			return nil
		}
		return mounts
	}
	if runtime := r.TargetRuntime; runtime != nil && runtime.Kind != "" {
		switch runtime.Kind {
		case TargetTemplateSshNitro{}.KindName(), TargetTemplateLocalBare{}.KindName(), TargetTemplateSshBare{}.KindName():
			return nil
		}
		return mounts
	}
	var target TargetTemplate
	if config != nil {
		target = config.Targets[r.TargetTemplateID]
	}
	if !AttachesDirectories(target, true) {
		return nil
	}
	return mounts
}

// WorkspaceRoots is the workspace the session's agent opens, in the terms
// WorkspaceLaunchRefusal reads: its bundle, nil when checkout works in a
// folder, and whether directories are attached. A session that borrows
// another's environment opens its owner's roots, and so does a sub-agent,
// oracle or reviewer that borrows this session's.
func (r *SessionRecord) WorkspaceRoots(checkout Checkout, config *Config) (*ProjectBundle, bool) {
	owner := r
	if borrowed, ok := checkout.(CheckoutBorrowed); ok && borrowed.OwnerRecord != nil {
		owner = borrowed.OwnerRecord
	}
	return sessionWorkspaceBundle(owner, checkout, config), len(owner.AttachedDirectories(config)) != 0
}

// CompareByCreation orders two sessions the way the session list's sequence
// view does: oldest first by creation time, with the id as a stable
// tiebreak. A session whose timestamp does not parse sorts last.
func (r *SessionRecord) CompareByCreation(other *SessionRecord) int {
	leftMissing, leftTime, leftID := r.CreationOrderKey()
	rightMissing, rightTime, rightID := other.CreationOrderKey()
	if leftMissing != rightMissing {
		if leftMissing {
			return 1
		}
		return -1
	}
	if leftTime != nil && rightTime != nil && *leftTime != *rightTime {
		if *leftTime < *rightTime {
			return -1
		}
		return 1
	}
	return strings.Compare(leftID, rightID)
}

// CreationOrderKey: parse once per session when used with a cached sort key.
// The key is (timestamp unparsable, timestamp, id).
func (r *SessionRecord) CreationOrderKey() (bool, *int64, string) {
	timestamp, ok := createdAtSeconds(r.CreatedAt)
	if !ok {
		return true, nil, r.ID
	}
	return false, &timestamp, r.ID
}

func (r *SessionRecord) validate(mapID string) error {
	if err := ValidateID("session", r.ID); err != nil {
		return err
	}
	if r.ID != mapID {
		return fmt.Errorf("session map key %s does not match record id %s", debugString(mapID), debugString(r.ID))
	}
	if r.Project != nil {
		if _, err := r.Project.Key(); err != nil {
			return err
		}
	}
	if err := ValidateID("workspace", r.WorkspaceID); err != nil {
		return err
	}
	if err := ValidateID("profile", r.LastProfile); err != nil {
		return err
	}
	if err := ValidateID("bundle", r.BundleID); err != nil {
		return err
	}
	hostOS := SshHostOsPosix
	if r.TargetRuntime != nil {
		hostOS = r.TargetRuntime.HostOS()
	}
	localBare := r.TargetRuntime != nil && r.TargetRuntime.isLocalBare()
	if r.ProjectDirectory != nil && !projectDirectoryIsSafe(*r.ProjectDirectory, localBare, hostOS) {
		return fmt.Errorf("session %s has an unsafe project directory", debugString(r.ID))
	}
	if r.ManagedWorktree != nil {
		if w := r.ManagedWorktree; w.Kind == ManagedCheckoutKindClone && strings.TrimSpace(w.Branch) == "" {
			if w.Branch != "" || r.Checkout == nil || r.Checkout.Branch != nil || r.Checkout.Validate() != nil {
				return errors.New("managed clone has no starting branch")
			}
		}
		if err := r.ManagedWorktree.validate(r.ID, r.ProjectDirectory); err != nil {
			return err
		}
	}
	if err := ValidateID("target template", r.TargetTemplateID); err != nil {
		return err
	}
	if r.ResourceAllocation != nil {
		if err := r.ResourceAllocation.Validate(); err != nil {
			return err
		}
	}
	if err := validateStoredAdditionalMounts(r.AdditionalMounts); err != nil {
		return err
	}
	if strings.TrimSpace(r.Title) == "" {
		return fmt.Errorf("session %s has an empty title", debugString(r.ID))
	}
	if (r.ACPSessionTitle != nil && strings.TrimSpace(*r.ACPSessionTitle) == "") ||
		(r.SessionTitleOverride != nil && strings.TrimSpace(*r.SessionTitleOverride) == "") {
		return fmt.Errorf("session %s has an empty display title", debugString(r.ID))
	}
	if strings.TrimSpace(r.CreatedAt) == "" || strings.TrimSpace(r.UpdatedAt) == "" {
		return fmt.Errorf("session %s has an empty timestamp", debugString(r.ID))
	}
	if r.Target != nil {
		if err := r.Target.validate(r.ID, hostOS); err != nil {
			return err
		}
	}
	if r.Checkpoint != nil {
		if err := r.Checkpoint.validate(); err != nil {
			return err
		}
	}
	return nil
}

// projectDirectoryIsSafe: a project path is absolute the way its host spells
// it, and holds no `..`. A local bare session's project is on this machine.
func projectDirectoryIsSafe(directory string, localBare bool, hostOS SshHostOs) bool {
	if localBare {
		return localHostPathIsSafe(directory)
	}
	// A POSIX host keeps the legacy allowance of any path absolute on this
	// controller; a Windows host reads a drive, network or verbatim path.
	var absolute bool
	if hostOS.IsWindows() {
		absolute = IsFilesystemPathForSSH(hostOS, directory)
	} else {
		absolute = IsAbsoluteOnHostOrTarget(directory)
	}
	return absolute && !HasParentDirForSSH(hostOS, directory) && !statePathHasParentDir(directory)
}

func repositorySourceIdentity(repository *ProjectRepository) *ProjectSourceIdentity {
	if repository.Github != nil {
		if identity := ProjectSourceIdentityGitRemote(*repository.Github, ShorthandAllowed); identity != nil {
			return identity
		}
	}
	if repository.Local != nil {
		identity := ProjectSourceIdentityPath(*repository.Local, nil)
		return &identity
	}
	return nil
}

type ProjectSourceIdentity struct {
	Key   string `json:"key"`
	Short string `json:"short"`
	Full  string `json:"full"`
}

func (p *ProjectSourceIdentity) UnmarshalJSON(data []byte) error {
	type plain ProjectSourceIdentity
	return stateDecodeStrict(data, (*plain)(p))
}

// ProjectSourceIdentityBundle combines repository identities into one
// stable bundle identity.
func ProjectSourceIdentityBundle(sources []ProjectSourceIdentity) *ProjectSourceIdentity {
	if len(sources) == 0 {
		return nil
	}
	sources = slices.Clone(sources)
	slices.SortStableFunc(sources, func(left, right ProjectSourceIdentity) int {
		if c := strings.Compare(left.Key, right.Key); c != 0 {
			return c
		}
		if c := strings.Compare(left.Full, right.Full); c != 0 {
			return c
		}
		return strings.Compare(left.Short, right.Short)
	})
	sources = slices.CompactFunc(sources, func(left, right ProjectSourceIdentity) bool { return left.Key == right.Key })
	if len(sources) == 1 {
		return &sources[0]
	}
	keys := make([]string, 0, len(sources))
	shorts := make([]string, 0, len(sources))
	fulls := make([]string, 0, len(sources))
	for _, source := range sources {
		keys = append(keys, source.Key)
		shorts = append(shorts, source.Short)
		fulls = append(fulls, source.Full)
	}
	key, err := jsonvalue.Marshal(stateStringsAsValues(keys))
	if err != nil {
		return nil
	}
	return &ProjectSourceIdentity{
		Key:   "bundle:" + string(key),
		Short: strings.Join(shorts, " + "),
		Full:  strings.Join(fulls, " + "),
	}
}

// stateStringsAsValues holds strings as a JSON array value, so they encode
// with serde_json's escapes.
func stateStringsAsValues(texts []string) []any {
	values := make([]any, len(texts))
	for i, text := range texts {
		values[i] = text
	}
	return values
}

// ProjectSourceIdentityGitRemote canonicalizes a Git remote so raw checkouts
// group as the same project even when their worktree paths differ.
// shorthand says whether a bare owner/repository is GitHub; text read from
// git config must not allow it, because there it is a relative path.
func ProjectSourceIdentityGitRemote(source string, shorthand Shorthand) *ProjectSourceIdentity {
	identity := RepositoryIdentityFromRemoteWith(source, shorthand)
	if identity == nil {
		return nil
	}
	full, ok := RepositoryIdentityRemoteLabelWith(source, shorthand)
	if !ok {
		return nil
	}
	short := full
	if at := strings.LastIndexAny(full, "/:"); at >= 0 {
		short = full[at+1:]
	}
	return &ProjectSourceIdentity{Key: identity.Key(), Short: short, Full: full}
}

// ProjectSourceIdentityPath builds a local-root identity, qualified by host
// for remote directories. The directory is the session target's, so its
// text is POSIX.
func ProjectSourceIdentityPath(path string, remote *string) ProjectSourceIdentity {
	pathText := Text(statePathCollect(path))
	full := pathText
	key := "path:" + pathText
	if remote != nil {
		full = *remote + ":" + pathText
		key = "path:" + strings.ToLower(*remote) + ":" + pathText
	}
	return ProjectSourceIdentity{Key: key, Short: pathLeaf(path), Full: full}
}

// statePathCollect is path.components().collect::<PathBuf>(): the path
// rebuilt from its components, without "." or repeated separators.
func statePathCollect(path string) string {
	separator := "/"
	if runtime.GOOS == "windows" {
		separator = `\`
	}
	components := statePathComponents(path)
	if len(components) > 0 && components[0] == "/" {
		return separator + strings.Join(components[1:], separator)
	}
	return strings.Join(components, separator)
}

// pathLeaf is the last component of a path, falling back to the whole path
// when it has none.
func pathLeaf(path string) string {
	if leaf, ok := stateFileName(path); ok {
		return leaf
	}
	return path
}

func createdAtSeconds(timestamp string) (int64, bool) {
	// chrono's parse_from_rfc3339 also takes a lower-case `t` or a space
	// between date and time, and a lower-case `z`.
	normalized := timestamp
	if len(normalized) > 10 && (normalized[10] == 't' || normalized[10] == ' ') {
		normalized = normalized[:10] + "T" + normalized[11:]
	}
	if strings.HasSuffix(normalized, "z") {
		normalized = strings.TrimSuffix(normalized, "z") + "Z"
	}
	parsed, err := time.Parse(time.RFC3339Nano, normalized)
	if err != nil {
		return 0, false
	}
	return parsed.Unix(), true
}

// OperatorPresence is durable operator availability. Revisions order
// control writes across connections.
type OperatorPresence struct {
	Away     bool   `json:"away"`
	Revision uint64 `json:"revision"`
}

func (p *OperatorPresence) UnmarshalJSON(data []byte) error {
	type plain OperatorPresence
	return stateDecodeStrict(data, (*plain)(p))
}

// LaunchPreferences is the remembered choices a new session starts from.
// The runtime feed flattens this into its metadata and StateState holds the
// same fields; every copy between them goes through
// StateState.LaunchPreferences and StateState.ApplyLaunchPreferences, which
// name every field so a new preference cannot be forgotten at one site.
//
// It has no JSON methods of its own, so that embedding it in the runtime
// metadata flattens its fields as `#[serde(flatten)]` does. The legacy
// `last_subagent_policy` alias and the policy map's own decoder are applied
// by the owner that decodes it (client.RuntimeMetadata, StateState).
type LaunchPreferences struct {
	// LastSubagentPolicies has alias "last_subagent_policy"; decoded with
	// DeserializePolicyMap.
	LastSubagentPolicies map[string]SubagentPolicy `json:"last_subagent_policies"`
}

// StateState is state.rs State (prefixed: activity/question_locator also
// declares State). It is the controller's durable state.
type StateState struct {
	OperatorPresence OperatorPresence `json:"operator_presence"`
	// LastSubagentPolicies has alias "last_subagent_policy"; decoded with
	// deserializePolicyMap.
	LastSubagentPolicies map[string]SubagentPolicy          `json:"last_subagent_policies"`
	Version              uint32                             `json:"version"`
	Sessions             SnapshotMap[string, SessionRecord] `json:"sessions"`
	CloseKinds           SnapshotMap[string, CloseKind]     `json:"close_kinds"`
	// EnvironmentOwners is the physical workspace owners, projected from
	// the environment ledger.
	EnvironmentOwners SnapshotMap[string, string] `json:"environment_owners"`
	// Subagents are child sessions keyed by their session id. The
	// relationship lives in controller state so every control surface sees
	// the same session family.
	Subagents SnapshotMap[string, SubagentMetadata] `json:"subagents"`
	// MountHistory is recently used source directories, keyed by local or
	// SSH host name.
	MountHistory SnapshotMap[string, []string] `json:"mount_history"`
	// ContainerSizes is the container size remembered for each physical
	// target host: the size of the last new session created there with the
	// "remember this size" choice. Resume and Move do not write it.
	ContainerSizes SnapshotMap[string, HostContainerSize] `json:"container_sizes"`
}

// MarshalJSON omits empty snapshot maps, as skip_serializing_if = is_empty does.
func (s StateState) MarshalJSON() ([]byte, error) {
	type mirror struct {
		OperatorPresence     OperatorPresence                        `json:"operator_presence"`
		LastSubagentPolicies map[string]SubagentPolicy               `json:"last_subagent_policies"`
		Version              uint32                                  `json:"version"`
		Sessions             *SnapshotMap[string, SessionRecord]     `json:"sessions,omitempty"`
		CloseKinds           *SnapshotMap[string, CloseKind]         `json:"close_kinds,omitempty"`
		EnvironmentOwners    *SnapshotMap[string, string]            `json:"environment_owners,omitempty"`
		Subagents            *SnapshotMap[string, SubagentMetadata]  `json:"subagents,omitempty"`
		MountHistory         *SnapshotMap[string, []string]          `json:"mount_history,omitempty"`
		ContainerSizes       *SnapshotMap[string, HostContainerSize] `json:"container_sizes,omitempty"`
	}
	out := mirror{
		OperatorPresence:     s.OperatorPresence,
		LastSubagentPolicies: s.LastSubagentPolicies,
		Version:              s.Version,
	}
	if out.LastSubagentPolicies == nil {
		out.LastSubagentPolicies = map[string]SubagentPolicy{}
	}
	if !s.Sessions.IsEmpty() {
		out.Sessions = &s.Sessions
	}
	if !s.CloseKinds.IsEmpty() {
		out.CloseKinds = &s.CloseKinds
	}
	if !s.EnvironmentOwners.IsEmpty() {
		out.EnvironmentOwners = &s.EnvironmentOwners
	}
	if !s.Subagents.IsEmpty() {
		out.Subagents = &s.Subagents
	}
	if !s.MountHistory.IsEmpty() {
		out.MountHistory = &s.MountHistory
	}
	if !s.ContainerSizes.IsEmpty() {
		out.ContainerSizes = &s.ContainerSizes
	}
	return json.Marshal(out)
}

func (s *StateState) UnmarshalJSON(data []byte) error {
	data, err := stateRenameAliases(data, map[string]string{"last_subagent_policy": "last_subagent_policies"})
	if err != nil {
		return err
	}
	type plain StateState
	aux := struct {
		*plain
		LastSubagentPolicies json.RawMessage `json:"last_subagent_policies"`
		LegacyOracleChoices  json.RawMessage `json:"last_oracle_choices"`
	}{plain: (*plain)(s)}
	*s = NewStateState()
	s.Version = 0
	if err := stateDecodeStrict(data, &aux); err != nil {
		return err
	}
	if aux.LastSubagentPolicies != nil {
		policies, err := DeserializePolicyMap(aux.LastSubagentPolicies)
		if err != nil {
			return err
		}
		s.LastSubagentPolicies = policies
	}
	return nil
}

// NewStateState is State::default.
func NewStateState() StateState {
	return StateState{
		Version:              StateVersion,
		LastSubagentPolicies: map[string]SubagentPolicy{},
		Sessions:             NewSnapshotMap[string, SessionRecord](),
		CloseKinds:           NewSnapshotMap[string, CloseKind](),
		EnvironmentOwners:    NewSnapshotMap[string, string](),
		Subagents:            NewSnapshotMap[string, SubagentMetadata](),
		MountHistory:         NewSnapshotMap[string, []string](),
		ContainerSizes:       NewSnapshotMap[string, HostContainerSize](),
	}
}

// LaunchPreferences is the remembered launch choices, as the runtime feed
// carries them.
func (s *StateState) LaunchPreferences() LaunchPreferences {
	return LaunchPreferences{
		LastSubagentPolicies: maps.Clone(s.LastSubagentPolicies),
	}
}

// ApplyLaunchPreferences replaces the remembered launch choices with the
// feed's. It reports whether anything changed.
func (s *StateState) ApplyLaunchPreferences(preferences LaunchPreferences) bool {
	changed := !maps.EqualFunc(s.LastSubagentPolicies, preferences.LastSubagentPolicies,
		func(a, b SubagentPolicy) bool { return reflect.DeepEqual(a, b) })
	if changed {
		s.LastSubagentPolicies = preferences.LastSubagentPolicies
	}
	return changed
}

// LastSubagentPolicyFor is the remembered choice for a profile, falling
// back to the legacy global choice and then the default when that profile
// has no saved choice.
func (s *StateState) LastSubagentPolicyFor(profileID string) SubagentPolicy {
	if policy, ok := s.RememberedSubagentPolicyFor(profileID, nil); ok {
		return policy
	}
	return SubagentPolicy{Mode: SubagentPolicyNative}
}

// RememberedSubagentPolicyFor is a saved provider choice (providerKey, nil
// for none), then a legacy profile or global choice.
func (s *StateState) RememberedSubagentPolicyFor(profileID string, providerKey *string) (SubagentPolicy, bool) {
	if providerKey != nil {
		if policy, ok := s.LastSubagentPolicies[*providerKey]; ok {
			return policy, true
		}
	}
	if policy, ok := s.LastSubagentPolicies[profileID]; ok {
		return policy, true
	}
	policy, ok := s.LastSubagentPolicies[""]
	return policy, ok
}

// reviewOwner: ordinary workers share the review choice of their
// environment owner. Oracles and reviewers retain the choice on their own
// record. Fails (ok false) with the session that has no environment owner
// binding, or with the owner whose record is missing.
func (s *StateState) reviewOwner(sessionID string) (owner *SessionRecord, failed string, ok bool) {
	session := s.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, "", true
	}
	if relation := s.Subagents.GetShared(sessionID); relation != nil && relation.Kind != SubagentKindWorker {
		return session, "", true
	}
	ownerID, bound := s.EnvironmentOwnerID(sessionID)
	if !bound {
		return nil, sessionID, false
	}
	if owner := s.Sessions.GetShared(ownerID); owner != nil {
		return owner, "", true
	}
	return nil, ownerID, false
}

// EffectiveReview is the stored review choice that governs sessionID,
// through reviewOwner. Reviewer selection asks this for a Legacy override;
// everything that needs the resulting configuration asks
// EffectiveReviewConfig. On failure it returns the offending session id and
// ok false.
func (s *StateState) EffectiveReview(sessionID string) (review *SessionReview, failed string, ok bool) {
	owner, failed, ok := s.reviewOwner(sessionID)
	if !ok {
		return nil, failed, false
	}
	if owner == nil {
		return nil, "", true
	}
	return owner.Review, "", true
}

// EffectiveReviewConfig is the review configuration that governs sessionID:
// the given global [review] under the stored choice, then Mjolnir's
// automatic rules (see review settings automaticReviewOff), which are
// evaluated here on every call and never stored. Missing environment
// ownership reviews as Off. Launch (which offers the review tools), the
// review host, child review requests, delegation completion and the viewer
// all read the effective review through this one rule.
func (s *StateState) EffectiveReviewConfig(review *ReviewConfig, sessionID string) ReviewConfig {
	owner, _, ok := s.reviewOwner(sessionID)
	if !ok {
		return review.ForSession(SessionReviewOff{})
	}
	plain := owner != nil && owner.Project != nil && owner.Project.PrimaryIsPlainDirectory()
	var choice SessionReview
	if owner != nil && owner.Review != nil {
		choice = *owner.Review
	}
	return EffectiveReviewConfig(review, choice, plain)
}

// Checkout is the effective code checkout for one session, including who
// owns it.
//
// These variants are derived from the durable session record and the
// environment ledger. They are not serialized. In particular, the
// creation-time create_managed_worktree choice is not evidence of current
// checkout ownership.
//
//sumtype:decl
type Checkout interface {
	isCheckout()
	// ManagedWorktree is the managed worktree owned by this session, if any.
	// A borrowed child intentionally gets nil even when its owner uses a
	// managed checkout.
	ManagedWorktree() *ManagedWorktree
	// Effective resolves a borrowed checkout to the value that describes its
	// location. The outer CheckoutBorrowed variant still controls cleanup: a
	// child must never retire the managed checkout it borrows.
	Effective() Checkout
	// Owner is the record that owns a borrowed checkout. Nil for a checkout
	// the session owns itself.
	Owner() *SessionRecord
	// ProjectDirectory is the concrete repository directory when the record
	// stores one. Bundle workspace paths are target-specific and are not in
	// the record.
	ProjectDirectory() (string, bool)
}

// CheckoutAttached is a user-selected raw directory. Mjolnir never creates
// or removes it.
type CheckoutAttached struct {
	Path string
}

// CheckoutManagedWorktree is a raw project worktree or clone created and
// retired by Mjolnir.
//
// ProjectDir is derived from the descriptor
// (ManagedWorktree.CheckoutDirectory); a record's own copy, which older
// versions stored, is used when present. It can be below WorktreeRoot when
// the project is a subdirectory of its repository, and is absent only for a
// descriptor that fails validation.
type CheckoutManagedWorktree struct {
	Worktree   *ManagedWorktree
	ProjectDir *string
}

// CheckoutManagedWorkspace is a bundle workspace cloned on the target and
// retired with its target. Its target path is platform-specific and is
// derived by provisioning.
type CheckoutManagedWorkspace struct{}

// CheckoutBorrowed: a child session uses the parent's checkout and never
// owns its lifetime.
type CheckoutBorrowed struct {
	OwnerRecord *SessionRecord
	Checkout    Checkout
}

func (CheckoutAttached) isCheckout()         {}
func (CheckoutManagedWorktree) isCheckout()  {}
func (CheckoutManagedWorkspace) isCheckout() {}
func (CheckoutBorrowed) isCheckout()         {}

func (CheckoutAttached) ManagedWorktree() *ManagedWorktree          { return nil }
func (c CheckoutManagedWorktree) ManagedWorktree() *ManagedWorktree { return c.Worktree }
func (CheckoutManagedWorkspace) ManagedWorktree() *ManagedWorktree  { return nil }
func (CheckoutBorrowed) ManagedWorktree() *ManagedWorktree          { return nil }

func (c CheckoutAttached) Effective() Checkout         { return c }
func (c CheckoutManagedWorktree) Effective() Checkout  { return c }
func (c CheckoutManagedWorkspace) Effective() Checkout { return c }
func (c CheckoutBorrowed) Effective() Checkout         { return c.Checkout.Effective() }

func (CheckoutAttached) Owner() *SessionRecord         { return nil }
func (CheckoutManagedWorktree) Owner() *SessionRecord  { return nil }
func (CheckoutManagedWorkspace) Owner() *SessionRecord { return nil }
func (c CheckoutBorrowed) Owner() *SessionRecord       { return c.OwnerRecord }

func (c CheckoutAttached) ProjectDirectory() (string, bool) { return c.Path, true }
func (c CheckoutManagedWorktree) ProjectDirectory() (string, bool) {
	if c.ProjectDir == nil {
		return "", false
	}
	return *c.ProjectDir, true
}
func (CheckoutManagedWorkspace) ProjectDirectory() (string, bool) { return "", false }
func (c CheckoutBorrowed) ProjectDirectory() (string, bool)       { return c.Checkout.ProjectDirectory() }

// RecordHasAttachedCheckout distinguishes an attached path from a managed
// checkout that also records its project directory. The store needs only
// the presence of these fields when a working directory goes missing.
func RecordHasAttachedCheckout(hasProjectDirectory, hasManagedWorktree bool) bool {
	return hasProjectDirectory && !hasManagedWorktree
}

func deriveRecordCheckout(session *SessionRecord) Checkout {
	if RecordHasAttachedCheckout(session.ProjectDirectory != nil, session.ManagedWorktree != nil) {
		return CheckoutAttached{Path: *session.ProjectDirectory}
	}
	if session.ManagedWorktree != nil {
		projectDirectory := session.ProjectDirectory
		if projectDirectory == nil {
			if derived, ok := session.ManagedWorktree.CheckoutDirectory(); ok {
				projectDirectory = &derived
			}
		}
		return CheckoutManagedWorktree{Worktree: session.ManagedWorktree, ProjectDir: projectDirectory}
	}
	return CheckoutManagedWorkspace{}
}

// EnvironmentOwnerID is the ledger owner of sessionID's environment. The
// owner ID may outlive the owner's session record.
func (s *StateState) EnvironmentOwnerID(sessionID string) (string, bool) {
	if IsViewID(sessionID) || !s.Sessions.ContainsKey(sessionID) {
		return "", false
	}
	return s.EnvironmentOwners.Get(sessionID)
}

// OwnsEnvironment reports whether sessionID owns its environment. Missing
// ownership is unknown (known false), including on older client
// projections.
func (s *StateState) OwnsEnvironment(sessionID string) (owns, known bool) {
	owner, ok := s.EnvironmentOwnerID(sessionID)
	if !ok {
		return false, false
	}
	return owner == sessionID, true
}

// MoveKeepsTarget reports whether a Move must leave sessionID on its current
// target. A sub-agent that works in another session's environment moves with
// that environment; a standalone orchestrator owns its own and can change
// target like a top-level session.
func (s *StateState) MoveKeepsTarget(sessionID string) bool {
	child, ok := s.Subagents.Get(sessionID)
	return ok && !(child.Orchestrator && s.ownsEnvironmentKnown(sessionID))
}

// MoveInheritedSettings is what a Move of session keeps where its request
// names no size or no attached directories. A session that must stay on its
// target (MoveKeepsTarget) moves only in place, so it keeps the environment it
// runs in; the settings its record saves are for a later container, and an
// in-place Move leaves them saved. Any other session takes its saved
// settings, which a Move that provisions applies.
func (s *StateState) MoveInheritedSettings(session *SessionRecord) AppliedContainerSettings {
	if s.MoveKeepsTarget(session.ID) {
		return AppliedContainerSettingsOf(session)
	}
	return AppliedContainerSettings{ResourceAllocation: session.ResourceAllocation, AdditionalMounts: session.AdditionalMounts}
}

// ownsEnvironmentKnown is `owns_environment(id) == Some(true)`.
func (s *StateState) ownsEnvironmentKnown(sessionID string) bool {
	owns, known := s.OwnsEnvironment(sessionID)
	return known && owns
}

// BorrowedMembers is the sessions that work in ownerID's environment
// without owning it.
func (s *StateState) BorrowedMembers(ownerID string) []string {
	members := []string{}
	for id, owner := range s.EnvironmentOwners.All() {
		if *owner != ownerID || id == ownerID {
			continue
		}
		if _, bound := s.EnvironmentOwnerID(id); bound {
			members = append(members, id)
		}
	}
	return members
}

// ActiveBorrowers is the BorrowedMembers whose sessions are active.
func (s *StateState) ActiveBorrowers(ownerID string) []string {
	borrowers := []string{}
	for _, id := range s.BorrowedMembers(ownerID) {
		if s.Sessions.Index(id).State.IsActive() {
			borrowers = append(borrowers, id)
		}
	}
	return borrowers
}

// directSubagents is the children whose relation names parentID.
func (s *StateState) directSubagents(parentID string) []string {
	var ids []string
	for id, relation := range s.Subagents.All() {
		if relation.ParentSessionID == parentID {
			ids = append(ids, id)
		}
	}
	return ids
}

// DirectOwnedChildIDs is parentID's direct children that own their
// environment, sorted.
func (s *StateState) DirectOwnedChildIDs(parentID string) []string {
	owned := []string{}
	for _, id := range s.directSubagents(parentID) {
		if s.ownsEnvironmentKnown(id) {
			owned = append(owned, id)
		}
	}
	slices.Sort(owned)
	return owned
}

// CanSuspendOwnedChild reports whether id is a sub-agent owning its
// environment with a parked or live worker.
func (s *StateState) CanSuspendOwnedChild(id string) bool {
	if !s.ownsEnvironmentKnown(id) || !s.Subagents.ContainsKey(id) {
		return false
	}
	record := s.Sessions.GetShared(id)
	return record != nil && (record.State == SessionStateParked || record.State.HasLiveWorker())
}

// SuspendableOwnedChildIDs is DirectOwnedChildIDs that
// CanSuspendOwnedChild.
func (s *StateState) SuspendableOwnedChildIDs(parentID string) []string {
	ids := []string{}
	for _, id := range s.DirectOwnedChildIDs(parentID) {
		if s.CanSuspendOwnedChild(id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// DescendantSubagentIDs is every sub-agent descendant of rootID in BFS
// order, guarded against cycles.
func (s *StateState) DescendantSubagentIDs(rootID string) []string {
	visited := map[string]struct{}{rootID: {}}
	queue := []string{rootID}
	descendants := []string{}
	for len(queue) > 0 {
		parentID := queue[0]
		queue = queue[1:]
		direct := s.directSubagents(parentID)
		slices.Sort(direct)
		for _, childID := range direct {
			if _, seen := visited[childID]; seen {
				continue
			}
			visited[childID] = struct{}{}
			descendants = append(descendants, childID)
			queue = append(queue, childID)
		}
	}
	return descendants
}

// ActiveChildSessionIDs is the managed descendants that a parent suspend or
// Move stop hook must end, including parked children, depth-2 workers, and
// oracles.
func (s *StateState) ActiveChildSessionIDs(parentSessionID string) []string {
	ids := []string{}
	for _, childID := range s.DescendantSubagentIDs(parentSessionID) {
		if session := s.Sessions.GetShared(childID); session != nil && session.State.IsActive() {
			ids = append(ids, childID)
		}
	}
	return ids
}

// SubagentsOccupyContainer reports whether any borrower still has a target,
// including a parked worker.
func (s *StateState) SubagentsOccupyContainer(ownerID string) bool {
	for _, id := range s.BorrowedMembers(ownerID) {
		if s.Sessions.Index(id).Target != nil {
			return true
		}
	}
	return false
}

// LocalCheckoutRoots are the local managed checkouts among records. Native
// sessions that ran in one belong to its Mjolnir session rather than Import.
func LocalCheckoutRoots(state *StateState, records SnapshotMap[string, SessionRecord]) []string {
	var roots []string
	for id := range records.Keys() {
		checkout, err := state.Checkout(id)
		if err != nil {
			continue
		}
		if worktree, ok := checkout.(CheckoutManagedWorktree); ok && worktree.Worktree != nil {
			if _, local := worktree.Worktree.Target.(ManagedWorktreeTargetLocal); local {
				roots = append(roots, worktree.Worktree.WorktreeRoot)
			}
		}
	}
	return roots
}

// Checkout derives checkout location and ownership from the session and its
// ledger binding.
func (s *StateState) Checkout(sessionID string) (Checkout, error) {
	session := s.Sessions.GetShared(sessionID)
	if session == nil {
		return nil, fmt.Errorf("unknown session %s", sessionID)
	}
	return s.CheckoutForRecord(sessionID, session)
}

// CheckoutForRecord: for an owner, use the projected record (which may
// describe a proposed placement). A borrower always takes its checkout from
// the bound owner.
func (s *StateState) CheckoutForRecord(sessionID string, session *SessionRecord) (Checkout, error) {
	owner, err := s.WorkspaceOwner(sessionID)
	if err != nil {
		return nil, err
	}
	if owner.ID == sessionID {
		return session.RecordCheckout(), nil
	}
	return CheckoutBorrowed{OwnerRecord: owner, Checkout: owner.RecordCheckout()}, nil
}

// ConfigurationIssue is SessionRecord.ConfigurationIssue judged against the
// checkout this session actually uses, which for a sub-agent is its owner's.
// A session whose owner is unknown to this projection is judged by its own
// record.
func (s *StateState) ConfigurationIssue(session *SessionRecord, config *Config) (string, bool) {
	issue, ok := s.ConfigurationIssueWords(session, config)
	return issue.English(), ok
}

// ConfigurationIssueWords keeps the repair advice in pieces for each reader.
func (s *StateState) ConfigurationIssueWords(session *SessionRecord, config *Config) (l10n.Message, bool) {
	checkout, err := s.CheckoutForRecord(session.ID, session)
	if err != nil {
		checkout = session.RecordCheckout()
	}
	return session.ConfigurationIssueIn(checkout, config)
}

// ValidateSessionConfiguration is ConfigurationIssue as a refusal.
func (s *StateState) ValidateSessionConfiguration(session *SessionRecord, config *Config) error {
	if issue, ok := s.ConfigurationIssueWords(session, config); ok {
		return RefusalPreconditionMsg(issue)
	}
	return nil
}

// CopyEnvironmentOf copies into s sessionID's environment binding from source
// and the record of the session that owns the environment, so Checkout
// resolves for sessionID in s. It copies nothing for a session source has no
// binding for.
func (s *StateState) CopyEnvironmentOf(source *StateState, sessionID string) {
	if ownerID, ok := source.EnvironmentOwnerID(sessionID); ok {
		s.EnvironmentOwners.CopyEntry(source.EnvironmentOwners, sessionID, true)
		s.Sessions.CopyEntry(source.Sessions, ownerID, true)
	}
}

// WorkspaceOwner is the record holding the physical checkout and workspace
// history.
func (s *StateState) WorkspaceOwner(sessionID string) (*SessionRecord, error) {
	ownerID, ok := s.EnvironmentOwnerID(sessionID)
	if !ok {
		return nil, fmt.Errorf("session %s has no environment owner binding", sessionID)
	}
	owner := s.Sessions.GetShared(ownerID)
	if owner == nil {
		return nil, fmt.Errorf("environment owner %s for session %s is unavailable", ownerID, sessionID)
	}
	return owner, nil
}

// SessionNoticeName is how a notice names a session: the title the session
// list shows (ListedTitle, which includes the title it was created with),
// or its short id when it has no title or its record is gone (launch
// findings B-3, R5-5 and R8-3).
func (s *StateState) SessionNoticeName(sessionID string) string {
	if session := s.Sessions.GetShared(sessionID); session != nil {
		return session.NoticeName()
	}
	return ShortID(sessionID)
}

// NoticeName is how a notice names the session: its title, or its short ID
// while it is named by its ID.
func (session *SessionRecord) NoticeName() string {
	if session.IsNamedByID() {
		return ShortID(session.ID)
	}
	return session.ListedTitle()
}

// ProjectIdentitySession uses the physical owner's project for display,
// falling back to the row when the owner is outside this projection.
func (s *StateState) ProjectIdentitySession(session *SessionRecord) *SessionRecord {
	if ownerID, ok := s.EnvironmentOwnerID(session.ID); ok && ownerID != session.ID {
		if owner := s.Sessions.GetShared(ownerID); owner != nil {
			return owner
		}
	}
	return session
}

// IsSubagentSession reports whether id names a sub-agent rather than a
// session the user started: a Mjolnir-managed child, or the record a client
// builds to show a harness-owned child (see native agent ViewID).
//
// Every list of top-level sessions filters with this, so the lists cannot
// disagree about what a sub-agent is.
func (s *StateState) IsSubagentSession(id string) bool {
	return s.Subagents.ContainsKey(id) || IsViewID(id)
}

// IsStoppedSubagent reports whether id is a Mjolnir sub-agent whose session
// has no live worker, so its stored conversation can be read but not
// attached to.
//
// The terminal and the phone viewer both ask this, so they cannot disagree
// about which children are readable. Callers that also know of a transition
// bringing the session back add that check themselves.
func (s *StateState) IsStoppedSubagent(id string) bool {
	if !s.Subagents.ContainsKey(id) {
		return false
	}
	session := s.Sessions.GetShared(id)
	return session != nil && !session.State.HasLiveWorker()
}

func (s *StateState) Validate() error {
	if s.Version != StateVersion {
		return fmt.Errorf("unsupported Mjolnir state version %d; expected %d", s.Version, StateVersion)
	}
	for id, session := range s.Sessions.All() {
		if err := session.validate(id); err != nil {
			return err
		}
	}
	for childID := range s.Subagents.Keys() {
		if err := s.ValidateSubagent(childID); err != nil {
			return err
		}
	}
	for host, sources := range s.MountHistory.All() {
		if strings.TrimSpace(host) == "" {
			return errors.New("mount history contains an empty host key")
		}
		for _, source := range *sources {
			absolute := IsAbsoluteOnHostOrTarget(source)
			if strings.HasPrefix(host, "project:") {
				absolute = projectHistoryAbsolute(source)
			}
			if !absolute {
				return fmt.Errorf("mount history for %s contains a non-absolute source path", debugString(host))
			}
		}
	}
	for host, size := range s.ContainerSizes.All() {
		if strings.TrimSpace(host) == "" {
			return errors.New("container size history contains an empty host key")
		}
		if size.Cpus == 0 || size.MemoryBytes == 0 {
			return fmt.Errorf("container size history for %s contains a zero value", debugString(host))
		}
		if size.Cpus > math.MaxInt64 || size.MemoryBytes > math.MaxInt64 {
			return fmt.Errorf("container size history for %s exceeds SQLite integer range", debugString(host))
		}
	}
	return nil
}

// projectHistoryAbsolute accepts project paths from hosts whose OS is not stored.
func projectHistoryAbsolute(path string) bool {
	if IsProjectAbsolute(path) {
		return true
	}
	separator := func(c byte) bool { return c == '/' || c == '\\' }
	if len(path) < 2 || !separator(path[0]) || !separator(path[1]) {
		return false
	}
	if len(path) >= 4 && (path[2] == '?' || path[2] == '.') && separator(path[3]) {
		return true
	}
	return len(strings.FieldsFunc(path[2:], func(r rune) bool { return r == '/' || r == '\\' })) >= 2
}

// ValidateSubagent validates one relationship after an incremental
// committed update.
func (s *StateState) ValidateSubagent(childID string) error {
	subagent := s.Subagents.GetShared(childID)
	if subagent == nil {
		return nil
	}
	child := debugString(childID)
	if childID != subagent.ChildSessionID {
		return fmt.Errorf("sub-agent key %s does not match its child session id", child)
	}
	if childID == subagent.ParentSessionID {
		return fmt.Errorf("sub-agent %s cannot be its own parent", child)
	}
	if !s.Sessions.ContainsKey(childID) {
		return fmt.Errorf("sub-agent %s has no child session", child)
	}
	if !s.Sessions.ContainsKey(subagent.ParentSessionID) {
		return fmt.Errorf("sub-agent %s has unknown parent %s", child, debugString(subagent.ParentSessionID))
	}
	var parentSubagent *SubagentRecord
	if parent := s.Subagents.GetShared(subagent.ParentSessionID); parent != nil {
		parentSubagent = &SubagentRecord{
			Kind:             parent.Kind,
			ChildSessionID:   parent.ChildSessionID,
			ParentSessionID:  parent.ParentSessionID,
			TaskName:         parent.TaskName,
			ProfileID:        parent.ProfileID,
			Model:            parent.Model,
			Effort:           parent.Effort,
			WorkingDirectory: parent.WorkingDirectory,
			RequestKey:       parent.RequestKey,
			CreatedAt:        parent.CreatedAt,
			NoticedTurn:      parent.NoticedTurn,
			ReportedFinish:   parent.ReportedFinish,
			HandbackTool:     parent.HandbackTool,
			Orchestrator:     parent.Orchestrator,
		}
	}
	if err := ValidateSubagentParent(parentSubagent, s.ownsEnvironmentKnown(subagent.ParentSessionID),
		subagent.Kind, subagent.Orchestrator); err != nil {
		return err
	}
	// Reviewer relations may nest. Validate the logical graph separately from
	// the environment ledger, whose owners can outlive their rows.
	ancestor := subagent.ParentSessionID
	visited := map[string]struct{}{childID: {}}
	for {
		parent := s.Subagents.GetShared(ancestor)
		if parent == nil {
			break
		}
		if _, seen := visited[ancestor]; seen {
			return fmt.Errorf("sub-agent relationship contains a cycle at %s", ancestor)
		}
		visited[ancestor] = struct{}{}
		ancestor = parent.ParentSessionID
	}
	if strings.TrimSpace(subagent.TaskName) == "" || strings.TrimSpace(subagent.ProfileID) == "" ||
		strings.TrimSpace(subagent.RequestKey) == "" {
		return fmt.Errorf("sub-agent %s has incomplete relationship metadata", child)
	}
	return nil
}

func (s *StateState) RememberMountSources(host string, mounts []AdditionalMount) {
	if len(mounts) == 0 {
		return
	}
	sources := s.MountHistory.Entry(host).OrInsertWith(func() []string { return []string{} })
	for i := len(mounts) - 1; i >= 0; i-- {
		source := mounts[i].Source
		*sources = slices.DeleteFunc(*sources, func(existing string) bool { return statePathEqual(existing, source) })
		*sources = slices.Insert(*sources, 0, source)
	}
	if len(*sources) > 20 {
		*sources = (*sources)[:20]
	}
}

func (s *StateState) RememberContainerSize(host string, size HostContainerSize) {
	s.ContainerSizes.Insert(host, size)
}

func (s *StateState) ProjectDirectories(host string) []string {
	if directories := s.MountHistory.GetShared(projectHistoryKey(host)); directories != nil {
		return *directories
	}
	return []string{}
}

func (s *StateState) RememberProjectDirectory(host string, directory string) {
	directories := s.MountHistory.Entry(projectHistoryKey(host)).OrInsertWith(func() []string { return []string{} })
	*directories = slices.DeleteFunc(*directories, func(existing string) bool { return statePathEqual(existing, directory) })
	*directories = slices.Insert(*directories, 0, directory)
	if len(*directories) > 20 {
		*directories = (*directories)[:20]
	}
}

func (s *StateState) DestroyStoppedSession(sessionID string) (SessionRecord, error) {
	session := s.Sessions.GetShared(sessionID)
	if session == nil {
		return SessionRecord{}, fmt.Errorf("unknown session %s", sessionID)
	}
	if session.State.IsActive() {
		return SessionRecord{}, fmt.Errorf("refusing to destroy active session %s", sessionID)
	}
	removed, _ := s.Sessions.Remove(sessionID)
	return removed, nil
}

// DestroySessionForce removes a session record from state regardless of
// its lifecycle state.
//
// Force destruction is the one caller: by the time it runs, every external
// artifact has been torn down or its loss accepted, so no state is refused
// here.
func (s *StateState) DestroySessionForce(sessionID string) (SessionRecord, error) {
	if !s.Sessions.ContainsKey(sessionID) {
		return SessionRecord{}, fmt.Errorf("unknown session %s", sessionID)
	}
	removed, _ := s.Sessions.Remove(sessionID)
	return removed, nil
}

// BundleUsers is the sessions that still read bundleID from the config. A
// suspended session counts: resume looks its project up again. Only a
// session opened on a plain directory, or one whose data is already gone,
// does not need it.
func (s *StateState) BundleUsers(bundleID string) []*SessionRecord {
	users := []*SessionRecord{}
	for session := range s.Sessions.Values() {
		if session.BundleID != bundleID || session.State == SessionStateDestroyedWithDataLoss {
			continue
		}
		checkout, err := s.Checkout(session.ID)
		if err != nil {
			continue
		}
		if _, hasDirectory := checkout.ProjectDirectory(); !hasDirectory {
			users = append(users, session)
		}
	}
	return users
}

// BundleRemovalRefusal is why bundleID cannot be removed from the config,
// or false when no session uses it.
func (s *StateState) BundleRemovalRefusal(bundleID string) (Refusal, bool) {
	users := s.BundleUsers(bundleID)
	if len(users) == 0 {
		return Refusal{}, false
	}
	var names []any
	for _, session := range users[:min(3, len(users))] {
		names = append(names, debugString(session.ListedTitle()))
	}
	if more := len(users) - 3; more > 0 {
		names = append(names, l10n.Msg("%d more", more))
	}
	listed := listWords("%s, %s", names)
	if len(users) == 1 {
		return RefusalPreconditionf("Project %s is used by a session: %s. Destroy those sessions before removing it.",
			debugString(bundleID), listed), true
	}
	return RefusalPreconditionf("Project %s is used by sessions: %s. Destroy those sessions before removing it.",
		debugString(bundleID), listed), true
}

// ValidateSetupUpdate: setup may add replacements under new names, but must
// not rewrite dependencies still owned by active sessions. The error is a
// Refusal.
func (s *StateState) ValidateSetupUpdate(before, after *Config) error {
	// Every blocking session is gathered first, so one refusal names them
	// all instead of the user meeting them one save at a time.
	var used []any
	mentioned := map[string]bool{}
	mention := func(item l10n.Message) {
		if english := item.English(); !mentioned[english] {
			mentioned[english] = true
			used = append(used, item)
		}
	}
	var blockers []*SessionRecord
	for session := range s.Sessions.Values() {
		if !session.State.IsActive() {
			continue
		}
		protected := false
		if profile, ok := before.Profiles[session.LastProfile]; ok {
			comparable := profile
			updated, hasUpdated := after.Profiles[session.LastProfile]
			if hasUpdated {
				comparable.Enabled = updated.Enabled
				comparable.LegacySubagents = updated.LegacySubagents
				// Which models are offered does not change a running session.
				comparable.Models = updated.Models
			}
			// A mismatched harness is already broken; allow repairing it.
			protected = profile.Kind == session.HarnessKind &&
				(!hasUpdated || !reflect.DeepEqual(updated, comparable))
		}
		bundleChanged := false
		if checkout, err := s.Checkout(session.ID); err == nil {
			if _, hasDirectory := checkout.ProjectDirectory(); !hasDirectory {
				if bundle, ok := before.Bundles[session.BundleID]; ok {
					updated, hasUpdated := after.Bundles[session.BundleID]
					bundleChanged = !hasUpdated || !updated.SameRepositoryDefinition(bundle)
				}
			}
		}
		// Build cache settings are resolved at provisioning time and kept on
		// the session record, so editing them does not disturb a running
		// session.
		targetChanged := false
		if target, ok := before.Targets[session.TargetTemplateID]; ok {
			updated, hasUpdated := after.Targets[session.TargetTemplateID]
			targetChanged = !hasUpdated ||
				!reflect.DeepEqual(updated.WithoutLaunchOnlySettings(), target.WithoutLaunchOnlySettings())
		}
		if !protected && !bundleChanged && !targetChanged {
			continue
		}
		// Named as the screen names them: the session by its title, the
		// project by its name rather than the internal bundle id, and only
		// the parts this change touches.
		if protected {
			mention(l10n.MsgC("setup change", "agent profile %s", debugString(session.LastProfile)))
		}
		if bundleChanged {
			mention(l10n.MsgC("setup change", "project %s", debugString(session.ProjectName(before))))
		}
		if targetChanged {
			mention(l10n.MsgC("setup change", "runtime %s", debugString(session.TargetTemplateID)))
		}
		blockers = append(blockers, session)
	}
	if len(blockers) == 0 {
		return nil
	}
	changed := used[0]
	if last := len(used) - 1; last > 0 {
		changed = l10n.Msg("%s and %s", listWords("%s, %s", used[:last]), used[last])
	}
	paths, nested := s.setupBlockerPaths(blockers, before)
	listed := l10n.Msg("Sessions using it: %s.", listWords("%s; %s", paths))
	if nested {
		listed = l10n.Msg("Sessions using it, each after the sessions you open to reach it: %s.", listWords("%s; %s", paths))
	}
	// The action comes first: the terminal notice cuts off what does not
	// fit its height, and a long list must not hide what to do.
	//
	// Live covers parked sessions too: their worker is stopped, but they
	// come back on the next message, so they still hold their settings.
	if len(blockers) == 1 {
		return RefusalPreconditionf("Setup would change the %s, which a live session still uses. Stop those sessions first, or save the new settings under a new name. %s",
			changed, listed)
	}
	return RefusalPreconditionMsg(l10n.CountMsg(len(blockers),
		"Setup would change the %s, which %d live session still uses. Stop those sessions first, or save the new settings under a new name. %s",
		"Setup would change the %s, which %d live sessions still use. Stop those sessions first, or save the new settings under a new name. %s",
		changed, len(blockers), listed))
}

// setupBlockerPaths names every blocking session by the path the user
// follows to reach it. Only top-level sessions are on the session lists,
// and a session's sub-agent view lists only its direct children, so a
// sub-agent is named after each of its parents, starting at the top-level
// one. nested reports whether any path has more than one session.
func (s *StateState) setupBlockerPaths(blockers []*SessionRecord, config *Config) (paths []any, nested bool) {
	name := func(session *SessionRecord) any {
		if session.IsNamedByID() {
			return l10n.Msg("a session in project %s", debugString(session.ProjectName(config)))
		}
		return debugString(session.ListedTitle())
	}
	for _, session := range blockers {
		path := []any{name(session)}
		for relation := s.Subagents.GetShared(session.ID); relation != nil; relation = s.Subagents.GetShared(relation.ParentSessionID) {
			parent := s.Sessions.GetShared(relation.ParentSessionID)
			if parent == nil {
				break
			}
			path = append(path, name(parent))
		}
		slices.Reverse(path)
		nested = nested || len(path) > 1
		paths = append(paths, listWords("%s › %s", path))
	}
	// In the order of their English, whatever language reads them.
	slices.SortFunc(paths, func(a, b any) int { return strings.Compare(fmt.Sprint(a), fmt.Sprint(b)) })
	return paths, nested
}

// ValidateAgainstConfig is strict validation for callers that need all
// active references intact.
func (s *StateState) ValidateAgainstConfig(config *Config) error {
	if err := s.Validate(); err != nil {
		return err
	}
	if err := config.Validate(); err != nil {
		return err
	}
	for session := range s.Sessions.Values() {
		if err := s.ValidateSessionConfiguration(session, config); err != nil {
			return err
		}
	}
	return nil
}

func projectHistoryKey(host string) string { return "project:" + host }

// NewSessionID generates an opaque, filesystem-safe stable id for a new
// logical session.
func NewSessionID() (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate Mjolnir session id: %w", err)
	}
	return LowerHex(random[:]), nil
}

// HarnessSessionTitle returns the newest clean ACP session title from
// canonical worker events.
func HarnessSessionTitle(events []SequencedEvent) (string, bool) {
	for index := len(events) - 1; index >= 0; index-- {
		adapter, ok := events[index].Event.(WorkerEventAdapter)
		if !ok {
			if pointer, isPointer := events[index].Event.(*WorkerEventAdapter); isPointer && pointer != nil {
				adapter, ok = *pointer, true
			}
		}
		if !ok {
			continue
		}
		event, err := UnmarshalRuntimeEvent(adapter.Payload)
		if err != nil {
			continue
		}
		update, ok := event.(RuntimeEventSessionUpdate)
		if !ok {
			continue
		}
		var fields struct {
			SessionUpdate *string `json:"sessionUpdate"`
			Title         any     `json:"title"`
		}
		if json.Unmarshal(update.Update, &fields) != nil || fields.SessionUpdate == nil {
			continue
		}
		if *fields.SessionUpdate != "session_info_update" && *fields.SessionUpdate != "session_title" {
			continue
		}
		title, ok := fields.Title.(string)
		if !ok {
			continue
		}
		if normalized, ok := NormalizeSessionTitle(title); ok {
			return normalized, true
		}
	}
	return "", false
}

// DefaultSessionTitle is the title a new session gets when whoever starts
// it gives none: the name of its project directory (or its bundle id) and
// the profile, such as "project via fake". The dashboard, the HTTP API, and
// mj new all use it, so a session reads the same way whichever surface
// started it.
func DefaultSessionTitle(projectDirectory *string, bundleID, profileID string) string {
	project := bundleID
	if projectDirectory != nil {
		if name, ok := stateFileName(*projectDirectory); ok {
			project = name
		}
	}
	return project + " via " + profileID
}

const MaxSessionTitleChars = 256

// NormalizeSessionTitle cleans a title and bounds it at a word boundary,
// including the ellipsis.
//
// Titles come from agents, so terminal controls are removed with the rest
// of the cleanup: an escape sequence in a stored title would otherwise run
// in every terminal that prints it (an OSC 52 clipboard write, for example).
func NormalizeSessionTitle(title string) (string, bool) {
	visible := SanitizeTerminalText(StripHiddenPromptContext(title))
	normalized := strings.Join(strings.Fields(visible), " ")
	if normalized == "" {
		return "", false
	}
	return truncateSessionTitle(normalized, MaxSessionTitleChars), true
}

func truncateSessionTitle(title string, maximumChars int) string {
	if utf8.RuneCountInString(title) <= maximumChars {
		return title
	}
	truncated := string([]rune(title)[:maximumChars-1])
	if boundary := strings.LastIndexFunc(truncated, unicode.IsSpace); boundary >= 0 {
		truncated = truncated[:boundary]
	}
	return truncated + "…"
}

// ListedSessionTitle is SessionRecord.ListedTitle from the stored columns,
// for code that reads a session's title fields without loading the record.
// The one place that decides which of the three titles names a session.
func ListedSessionTitle(id, title string, titleOverride, acpTitle *string) string {
	if titleOverride != nil {
		return *titleOverride
	}
	if acpTitle != nil {
		return *acpTitle
	}
	if strings.TrimSpace(title) == "" {
		return id
	}
	return title
}

// MessageNameChars is how many characters a session's name takes in text
// addressed to an agent.
const MessageNameChars = 80

// BoundedOneLine is a name as one line of at most maximumChars characters:
// terminal controls are removed as NormalizeSessionTitle removes them (the
// creation title is stored as typed), whitespace, including line breaks,
// folds to single spaces, and a longer name is cut at a word boundary and
// ends with an ellipsis. The one bounding rule for names that reach agents;
// the terminal fits names by display cells instead.
func BoundedOneLine(name string, maximumChars int) string {
	visible := SanitizeTerminalText(name)
	return truncateSessionTitle(strings.Join(strings.Fields(visible), " "), maximumChars)
}

// ProvisionalSessionTitle builds the short-lived title shown before the
// harness supplies its own.
//
// The first visible user prompt is immediately useful for identifying a
// session, but it can be arbitrarily large. Keep this fallback bounded; a
// later ACP session-info update remains authoritative and replaces it.
func ProvisionalSessionTitle(prompt string) (string, bool) {
	const maxTitleChars = 64
	normalized, ok := NormalizeSessionTitle(prompt)
	if !ok {
		return "", false
	}
	return truncateSessionTitle(normalized, maxTitleChars), true
}

// ShortIDLen is how many leading characters of a session id Mjolnir shows,
// and so the shortest prefix a person can be expected to paste back.
const ShortIDLen = 8

// ShortID is the leading ShortIDLen bytes of id, or id when it is shorter
// (or the cut would split a UTF-8 character, as str::get refuses).
func ShortID(id string) string {
	if len(id) < ShortIDLen {
		return id
	}
	if len(id) > ShortIDLen && id[ShortIDLen]&0xC0 == 0x80 {
		return id
	}
	return id[:ShortIDLen]
}

type RecoveryCandidate struct {
	SessionID        string `json:"session_id"`
	TargetTemplateID string `json:"target_template_id"`
	// Locator's workspace storage is always the container layer for a Podman
	// worker, because a scan does not read its mounts. Adoption does.
	Locator   TargetLocator    `json:"locator"`
	Ownership *WorkerOwnership `json:"ownership"`
	// InstanceID is the instance that created the worker, from its label or
	// tag, else from the ownership marker. Nil means an older build left no
	// stamp.
	InstanceID *string `json:"instance_id"`
	// TrackedSession is the state of the session this resource is labelled
	// for, when the controller still tracks that session. A leftover
	// resource the session record no longer names can only be destroyed,
	// never adopted, because the session id is already taken.
	TrackedSession *SessionState `json:"tracked_session,omitempty"`
	// IgnoredWorkspace is the workspace the worker's files record when it is
	// not a safe one for this session. The scan turns it into a warning.
	IgnoredWorkspace *string `json:"-"`
	// Unread is the record of the worker that the scan could not read, nil
	// when it read every record adoption needs. Such a worker is listed with
	// a warning and cannot be adopted (#3052, #3117, #3116). Ownership is nil
	// when the record is the ownership marker, and set when it is peer.json.
	Unread *RecoveryUnread `json:"unread,omitempty"`
	// GuessedWorkspace is Locator's workspace when a bare SSH worker recorded
	// no usable one and it was derived from its target's current
	// workspace_prefix, else empty. That setting can differ from the one the
	// session was created with, and closing the adopted session removes only
	// the derived path. Destroying the worker removes no files there.
	GuessedWorkspace string `json:"guessed_workspace,omitempty"`
	// OtherTargets is the other configured targets that reach the worker, when
	// a full scan could not list it under the one that created it. Its marker
	// then names none of them or could not be read, and TargetTemplateID is
	// only the first.
	OtherTargets []string `json:"other_targets,omitempty"`
	// Disks is the EBS volumes the scan's DescribeInstances reported for an
	// EC2 instance. It feeds the destroy report only, not the scan's answer.
	Disks []RecoveryDisk `json:"-"`
}

// RecoveryUnread is a worker record that a recovery scan could not read.
type RecoveryUnread struct {
	Record RecoveryRecord `json:"record"`
	// Reason is Cause in the language of the reader of the daemon's answer,
	// which OrphanScan.In words. Empty before that.
	Reason string `json:"reason"`
	// Cause is why the record could not be read or used.
	Cause error `json:"-"`
}

// RecoveryRecord names a worker record that recovery reads.
type RecoveryRecord string

const (
	// RecoveryRecordOwnership is the worker's ownership marker,
	// ownership.json. It holds settings no flag replaces. The target
	// answered neither that the worker has one nor that it has none.
	RecoveryRecordOwnership RecoveryRecord = "ownership"
	// RecoveryRecordWorkspace is a bare SSH worker's peer.json, which records
	// its workspace. It is there but could not be read or used, so recovery
	// does not replace the recorded workspace with a guess. The ownership
	// marker was read.
	RecoveryRecordWorkspace RecoveryRecord = "workspace"
)

// Resource is the name of the container, or the ID of the EC2 instance, that
// the worker runs in. It tells a session's workers on one target apart. A bare
// machine has one worker for each session, and no resource.
func (c *RecoveryCandidate) Resource() string { return RecoveryResource(c.Locator) }

// RecoveryResource is RecoveryCandidate.Resource for a locator.
func RecoveryResource(locator TargetLocator) string {
	if ec2, ok := locator.(TargetLocatorAwsEc2); ok {
		return ec2.InstanceID
	}
	_, _, container, _ := locator.CpuContainerScope()
	return container
}

func (c *RecoveryCandidate) UnmarshalJSON(data []byte) error {
	type plain RecoveryCandidate
	aux := struct {
		*plain
		Locator stateUnionJSON[TargetLocator] `json:"locator"`
	}{plain: (*plain)(c)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if aux.Locator.V == nil {
		return fmt.Errorf("missing field `locator`")
	}
	c.Locator = aux.Locator.V
	return nil
}

// RecoveryDestroyOutcome reports what the controller left in place when
// it could stop the worker but could not establish exclusive ownership.
type RecoveryDestroyOutcome struct {
	Retained *RetainedRecoveryEnvironment `json:"retained"`
}

// In is the outcome as the daemon answers it, with the reason the retained
// environment's storage could not be read worded in l's language.
func (o RecoveryDestroyOutcome) In(l l10n.Localizer) RecoveryDestroyOutcome {
	if o.Retained == nil || o.Retained.Storage == nil || o.Retained.Storage.Unread == nil {
		return o
	}
	retained, storage, unread := *o.Retained, *o.Retained.Storage, *o.Retained.Storage.Unread
	if unread.Cause != nil {
		unread.Reason = l.Reason(unread.Cause)
	}
	storage.Unread = &unread
	retained.Storage = &storage
	o.Retained = &retained
	return o
}

type RetainedRecoveryEnvironment struct {
	// Workspace is set only when the bare SSH worker recorded a usable workspace.
	Workspace   string `json:"workspace,omitempty"`
	WorkerRoot  string `json:"worker_root"`
	ContainerID string `json:"container_id,omitempty"`
	InstanceID  string `json:"instance_id,omitempty"`
	// Storage is what the container's engine, or the scan for an EC2
	// instance, reported the environment holds after its worker stopped. Nil
	// when Mjolnir does not read the storage of this kind of environment: a
	// bare machine or an Apple container. A daemon that predates the field
	// also leaves it nil.
	Storage *RetainedRecoveryStorage `json:"storage,omitempty"`
}

// RetainedRecoveryStorage is storage that destroying an unowned orphan leaves
// in place. A list that is present and empty was read and held nothing; a nil
// one was not read.
type RetainedRecoveryStorage struct {
	// Mounts is the container's mounts as its engine reports them.
	Mounts []RecoveryMount `json:"mounts,omitzero"`
	// Disks is the EBS volumes of an EC2 instance, as the scan reported them.
	Disks []RecoveryDisk `json:"disks,omitzero"`
	// Unread is set when the mounts could not be read. Stopping the worker
	// still succeeded.
	Unread *RecoveryStorageUnread `json:"unread,omitempty"`
}

// RecoveryStorageUnread is a failed read of a container's mounts.
type RecoveryStorageUnread struct {
	// Reason is Cause in the language of the reader of the daemon's answer,
	// which RecoveryDestroyOutcome.In words. Empty before that.
	Reason string `json:"reason"`
	// Cause is why the mounts could not be read.
	Cause error `json:"-"`
}

// RecoveryMount is one mount of a container.
type RecoveryMount struct {
	// Type is the engine's: volume, bind, tmpfs and so on.
	Type string `json:"type"`
	// Name is a volume's name.
	Name string `json:"name,omitempty"`
	// Source is the host path of a bind mount or a volume's data.
	Source      string `json:"source,omitempty"`
	Destination string `json:"destination"`
	// SessionStorage names what Mjolnir made for the session's container in
	// this mount: RecoveryMountWorkspace or RecoveryMountTemporary. Empty for
	// any other mount.
	SessionStorage string `json:"session_storage,omitempty"`
}

const (
	// RecoveryMountWorkspace is the volume or host directory that holds the
	// session's workspace.
	RecoveryMountWorkspace = "workspace"
	// RecoveryMountTemporary is the volume that holds the container's /tmp.
	RecoveryMountTemporary = "temporary"
)

// RecoveryDisk is an EBS volume attached to an EC2 instance.
type RecoveryDisk struct {
	VolumeID string `json:"volume_id"`
	Device   string `json:"device"`
	// DeleteOnTermination says whether AWS deletes the volume with the
	// instance. Nil when AWS did not say.
	DeleteOnTermination *bool `json:"delete_on_termination,omitempty"`
}

type RecoveryScan struct {
	Candidates []RecoveryCandidate `json:"candidates"`
	Warnings   []string            `json:"warnings"`
	// InstanceID is the identity of the instance that ran the scan.
	InstanceID string `json:"instance_id"`
	// HiddenOtherInstances counts candidates left out because another or an
	// unknown instance created them and the scan was not widened to all
	// instances.
	HiddenOtherInstances int `json:"hidden_other_instances"`
}

// OrphanScan keeps warnings in pieces until the caller's language is known.
type OrphanScan struct {
	Candidates           []RecoveryCandidate
	Warnings             []l10n.Message
	InstanceID           string
	HiddenOtherInstances int
}

// In is the scan as the daemon answers it, with its warnings and the reasons
// of its unread records worded in l's language. Both lists are empty rather
// than nil, so the reply never holds null.
func (s OrphanScan) In(l l10n.Localizer) RecoveryScan {
	candidates := make([]RecoveryCandidate, len(s.Candidates))
	for i, candidate := range s.Candidates {
		if unread := candidate.Unread; unread != nil && unread.Cause != nil {
			worded := *unread
			worded.Reason = l.Reason(unread.Cause)
			candidate.Unread = &worded
		}
		candidates[i] = candidate
	}
	warnings := make([]string, len(s.Warnings))
	for i, warning := range s.Warnings {
		warnings[i] = warning.In(l)
	}
	return RecoveryScan{
		Candidates:           candidates,
		Warnings:             warnings,
		InstanceID:           s.InstanceID,
		HiddenOtherInstances: s.HiddenOtherInstances,
	}
}

// ValidateRecoveryDestroyConfirmation checks the destructive recovery consent.
func ValidateRecoveryDestroyConfirmation(sessionID, confirmation string) error {
	if confirmation != sessionID {
		return RefusalUnusablef("refusing destructive recovery: --confirm must exactly match the session ID")
	}
	return nil
}

type ResumeRepositorySourceMismatch struct {
	SessionID        string `json:"session_id"`
	BundleID         string `json:"bundle_id"`
	RepositoryID     string `json:"repository_id"`
	MissingCommit    string `json:"missing_commit"`
	ArchivedOrigin   string `json:"archived_origin"`
	ConfiguredOrigin string `json:"configured_origin"`
}

func (m *ResumeRepositorySourceMismatch) UnmarshalJSON(data []byte) error {
	type plain ResumeRepositorySourceMismatch
	return stateDecodeStrict(data, (*plain)(m))
}

// ResumeRepositorySourcePreflight is the outcome of checking a resume's
// repository sources. Externally tagged, snake_case.
//
//sumtype:decl
type ResumeRepositorySourcePreflight interface {
	isResumeRepositorySourcePreflight()
}

type ResumeRepositorySourcePreflightReady struct {
	Value ResumeRepositorySourceReceipt
}

type ResumeRepositorySourcePreflightRepositoryMoved struct {
	Value ResumeRepositorySourceMismatch
}

// ResumeRepositorySourcePreflightConvertingRawCheckout: the resume converts
// a local checkout into an isolated workspace. The receipt is already
// valid; the preview is what a person has to confirm before the checkout is
// snapshotted and the session moves off this machine.
type ResumeRepositorySourcePreflightConvertingRawCheckout struct {
	Receipt ResumeRepositorySourceReceipt `json:"receipt"`
	Preview *RawConversionPreview         `json:"preview"`
}

// ResumeRepositorySourcePreflightMissingDirectory: an attached session's
// working directory is confirmed gone, so this resume needs another existing
// directory on the same target. The receipt is the one Ready would have
// carried; a launch that names the replacement carries it as before.
// HasSavedUncommittedEdits is advisory: the recovery copy holds tracked edits
// that Resume can apply on request, and it verifies the replacement before
// it does.
type ResumeRepositorySourcePreflightMissingDirectory struct {
	Receipt                  ResumeRepositorySourceReceipt `json:"receipt"`
	OriginalDirectory        string                        `json:"original_directory"`
	TargetID                 string                        `json:"target_id"`
	HasSavedUncommittedEdits bool                          `json:"has_saved_uncommitted_edits,omitempty"`
}

func (ResumeRepositorySourcePreflightReady) isResumeRepositorySourcePreflight()           {}
func (ResumeRepositorySourcePreflightRepositoryMoved) isResumeRepositorySourcePreflight() {}
func (ResumeRepositorySourcePreflightConvertingRawCheckout) isResumeRepositorySourcePreflight() {
}
func (ResumeRepositorySourcePreflightMissingDirectory) isResumeRepositorySourcePreflight() {}

func (v ResumeRepositorySourcePreflightReady) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("ready", v.Value)
}

func (v ResumeRepositorySourcePreflightRepositoryMoved) MarshalJSON() ([]byte, error) {
	return stateMarshalExternal("repository_moved", v.Value)
}

func (v ResumeRepositorySourcePreflightConvertingRawCheckout) MarshalJSON() ([]byte, error) {
	type plain ResumeRepositorySourcePreflightConvertingRawCheckout
	return stateMarshalExternal("converting_raw_checkout", plain(v))
}

func (v ResumeRepositorySourcePreflightMissingDirectory) MarshalJSON() ([]byte, error) {
	type plain ResumeRepositorySourcePreflightMissingDirectory
	return stateMarshalExternal("missing_directory", plain(v))
}

func unmarshalResumeRepositorySourcePreflight(data []byte) (ResumeRepositorySourcePreflight, error) {
	tag, content, err := stateExternal(data)
	if err != nil {
		return nil, err
	}
	if content == nil {
		return nil, fmt.Errorf("unknown variant `%s`", tag)
	}
	switch tag {
	case "ready":
		var value ResumeRepositorySourceReceipt
		err := json.Unmarshal(content, &value)
		return ResumeRepositorySourcePreflightReady{value}, err
	case "repository_moved":
		var value ResumeRepositorySourceMismatch
		err := json.Unmarshal(content, &value)
		return ResumeRepositorySourcePreflightRepositoryMoved{value}, err
	case "converting_raw_checkout":
		type plain ResumeRepositorySourcePreflightConvertingRawCheckout
		var value plain
		err := stateDecodeStrict(content, &value)
		return ResumeRepositorySourcePreflightConvertingRawCheckout(value), err
	case "missing_directory":
		type plain ResumeRepositorySourcePreflightMissingDirectory
		var value plain
		err := stateDecodeStrict(content, &value)
		return ResumeRepositorySourcePreflightMissingDirectory(value), err
	}
	return nil, fmt.Errorf("unknown variant `%s`", tag)
}

// UnmarshalResumeRepositorySourcePreflight decodes a serialized preflight.
func UnmarshalResumeRepositorySourcePreflight(data []byte) (ResumeRepositorySourcePreflight, error) {
	return unmarshalResumeRepositorySourcePreflight(data)
}

type ResumeRepositorySourceReceipt struct {
	SessionID        string              `json:"session_id"`
	BundleID         string              `json:"bundle_id"`
	CheckpointSha256 string              `json:"checkpoint_sha256"`
	Repositories     []ProjectRepository `json:"repositories"`
}

func (r *ResumeRepositorySourceReceipt) UnmarshalJSON(data []byte) error {
	type plain ResumeRepositorySourceReceipt
	return stateDecodeStrict(data, (*plain)(r))
}

// TargetRuntimeSettingsFor is the access settings for a recorded physical
// placement, independent of its session.
//
// machineID is the machine the placement records, when it records one.
func TargetRuntimeSettingsFor(sessionID, targetTemplateID string, machineID *MachineID, target TargetLocator, runtime *TargetRuntimeSettings, config *Config) (*TargetRuntimeSettings, error) {
	if runtime != nil {
		// How to reach the target follows the machine's current ssh options;
		// where it is stays as recorded (launch finding R3-7). A recorded
		// machine that reaches this placement answers for it, changed or
		// not, so a placement whose template was removed or repointed still
		// follows `[machines.<id>]`. Only a placement with no machine, or one
		// the machine does not reach, asks its template. Rust borrows the
		// recorded settings when the machine changes nothing; Go returns an
		// equal copy.
		if machineID != nil {
			if machine, ok := config.Machines[*machineID]; ok {
				if refreshed := runtime.FollowingMachine(machine); refreshed != nil {
					return refreshed, nil
				}
			}
		}
		if template, ok := config.Targets[targetTemplateID]; ok {
			current := TargetRuntimeSettingsFromTemplate(template)
			if refreshed := runtime.WithCurrentSSHOptions(&current); refreshed != nil {
				return refreshed, nil
			}
		}
		return runtime, nil
	}
	template, ok := config.Targets[targetTemplateID]
	if !ok {
		return nil, RefusalPreconditionf(
			"Session %s has no recorded target access settings. Restore target %s in config.toml once, then retry.",
			debugString(sessionID), debugString(targetTemplateID))
	}
	settings := TargetRuntimeSettingsFromTemplateWithGuardian(template, config.Guardian)
	if target != nil {
		if _, err := TargetsTargetLocatorFromRecordedTarget(RecordedTarget{Locator: target, Runtime: &settings, SessionID: sessionID}); err != nil {
			return nil, RefusalPreconditionf(
				"Session %s cannot recover target %s: %s. Restore its original target settings, then retry.",
				debugString(sessionID), debugString(targetTemplateID), err)
		}
	}
	return &settings, nil
}

// Serde encodings shared by this module and its sibling modules
// (workspace, goal, attention, work_facts).

// stateMarshalTagged encodes the fields of v after an internal tag, as
// serde's #[serde(tag = "...")] does: the tag first, then the fields in
// declaration order.
func stateMarshalTagged(tagKey, tag string, v any) ([]byte, error) {
	head, err := json.Marshal(map[string]string{tagKey: tag})
	if err != nil {
		return nil, err
	}
	if v == nil {
		return head, nil
	}
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	if len(body) <= 2 {
		return head, nil
	}
	out := append(head[:len(head)-1:len(head)-1], ',')
	return append(out, body[1:]...), nil
}

// stateMarshalAdjacent encodes serde's #[serde(tag = "...", content = "...")].
func stateMarshalAdjacent(tagKey, tag, contentKey string, content any) ([]byte, error) {
	head, err := json.Marshal(map[string]string{tagKey: tag})
	if err != nil {
		return nil, err
	}
	key, err := json.Marshal(contentKey)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(content)
	if err != nil {
		return nil, err
	}
	out := append(head[:len(head)-1:len(head)-1], ',')
	out = append(append(append(out, key...), ':'), body...)
	return append(out, '}'), nil
}

// stateMarshalExternal encodes an externally tagged serde variant with data:
// {"variant": content}.
func stateMarshalExternal(tag string, content any) ([]byte, error) {
	key, err := json.Marshal(tag)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(content)
	if err != nil {
		return nil, err
	}
	out := append(append([]byte{'{'}, key...), ':')
	return append(append(out, body...), '}'), nil
}

// stateTag reads the internal tag of a tagged serde enum.
func stateTag(data []byte, tagKey string) (string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", err
	}
	raw, ok := fields[tagKey]
	if !ok {
		return "", fmt.Errorf("missing field `%s`", tagKey)
	}
	var tag string
	if err := json.Unmarshal(raw, &tag); err != nil {
		return "", err
	}
	return tag, nil
}

// stateExternal splits an externally tagged serde enum into its variant name
// and content; content is nil for a unit variant written as a bare string.
func stateExternal(data []byte) (string, json.RawMessage, error) {
	var unit string
	if err := json.Unmarshal(data, &unit); err == nil {
		return unit, nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return "", nil, err
	}
	if len(fields) != 1 {
		return "", nil, errors.New("expected an enum variant object with exactly one key")
	}
	for tag, content := range fields {
		return tag, content, nil
	}
	return "", nil, nil
}

// stateDecodeStrict decodes data into v rejecting unknown fields, as
// #[serde(deny_unknown_fields)] does. Keys in allow (an internal tag) are
// accepted and ignored.
func stateDecodeStrict(data []byte, v any, allow ...string) error {
	if len(allow) > 0 {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		for _, key := range allow {
			delete(fields, key)
		}
		var err error
		if data, err = json.Marshal(fields); err != nil {
			return err
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	return decoder.Decode(v)
}

// stateRenameAliases rewrites serde field aliases (alias -> canonical) so a
// plain decode sees the canonical name. Both spellings at once is a
// duplicate field, as in serde.
func stateRenameAliases(data []byte, aliases map[string]string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	changed := false
	for alias, canonical := range aliases {
		value, ok := fields[alias]
		if !ok {
			continue
		}
		if _, dup := fields[canonical]; dup {
			return nil, fmt.Errorf("duplicate field `%s`", canonical)
		}
		delete(fields, alias)
		fields[canonical] = value
		changed = true
	}
	if !changed {
		return data, nil
	}
	return json.Marshal(fields)
}

// stateVariant decodes one variant struct V and returns it as its union U.
func stateVariant[V any, U any](data []byte) (U, error) {
	var value V
	if err := json.Unmarshal(data, &value); err != nil {
		var zero U
		return zero, err
	}
	return any(value).(U), nil
}

// stateUnionJSON decodes one of this group's sealed-interface unions where it
// appears as a struct field; null leaves the zero (nil) value. Used only on
// the decode side, as a shadowing field in an UnmarshalJSON helper struct.
type stateUnionJSON[T any] struct {
	V   T
	Set bool
}

func (w *stateUnionJSON[T]) UnmarshalJSON(data []byte) error {
	w.Set = true
	if string(bytes.TrimSpace(data)) == "null" {
		var zero T
		w.V = zero
		return nil
	}
	var (
		value any
		err   error
	)
	switch any(&w.V).(type) {
	case *TargetLocator:
		value, err = unmarshalTargetLocator(data)
	case *PodmanWorkspaceLocator:
		value, err = unmarshalPodmanWorkspaceLocator(data)
	case *SessionResourceAllocation:
		value, err = unmarshalSessionResourceAllocation(data)
	case *ManagedWorktreeTarget:
		value, err = unmarshalManagedWorktreeTarget(data)
	case *MaterializedExecutionState:
		value, err = unmarshalMaterializedExecutionState(data)
	case *QueuedCommandKind:
		value, err = unmarshalQueuedCommandKind(data)
	case *TurnOutcomeKind:
		value, err = unmarshalTurnOutcomeKind(data)
	case *BuildCacheOff:
		value, err = unmarshalBuildCacheOff(data)
	case *BuildCacheLimit:
		value, err = unmarshalBuildCacheLimit(data)
	case *BuildCacheApplication:
		value, err = unmarshalBuildCacheApplication(data)
	case *TargetConnection:
		value, err = unmarshalTargetConnection(data)
	case *PreparedDestinationState:
		value, err = unmarshalPreparedDestinationState(data)
	case *ResumeRepositorySourcePreflight:
		value, err = unmarshalResumeRepositorySourcePreflight(data)
	case *LayoutNode:
		value, err = unmarshalLayoutNode(data)
	case *EntryMessage:
		value, err = unmarshalEntryMessage(data)
	case *SessionReview:
		value, err = UnmarshalSessionReviewJSON(data)
	case *NotificationDismissal:
		value, err = unmarshalNotificationDismissal(data)
	default:
		return fmt.Errorf("stateUnionJSON: unsupported union %T", w.V)
	}
	if err != nil {
		return err
	}
	w.V = value.(T)
	return nil
}
