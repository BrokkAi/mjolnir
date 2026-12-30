// Port of mj-core/src/event_outcome.rs.
//
// Shared semantic outcomes. Diagnostic prose and command IDs never classify
// a result.

package core

import (
	"encoding/json"
	"fmt"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// OutcomeReason is why a turn or command ended as it did. The Rust default
// is LegacyUnclassified.
type OutcomeReason string

const (
	OutcomeReasonControllerDisconnected OutcomeReason = "controller_disconnected"
	OutcomeReasonOwnerLostOnRestart     OutcomeReason = "owner_lost_on_restart"
	OutcomeReasonWorkerRestarted        OutcomeReason = "worker_restarted"
	OutcomeReasonRuntimeStopped         OutcomeReason = "runtime_stopped"
	OutcomeReasonRuntimeFailure         OutcomeReason = "runtime_failure"
	OutcomeReasonRequestedCancellation  OutcomeReason = "requested_cancellation"
	OutcomeReasonAdmissionRejected      OutcomeReason = "admission_rejected"
	OutcomeReasonCommandFailed          OutcomeReason = "command_failed"
	OutcomeReasonProviderFailure        OutcomeReason = "provider_failure"
	OutcomeReasonQuotaLimit             OutcomeReason = "quota_limit"
	OutcomeReasonUnrecognizedStopReason OutcomeReason = "unrecognized_stop_reason"
	OutcomeReasonNonzeroExit            OutcomeReason = "nonzero_exit"
	OutcomeReasonSignaled               OutcomeReason = "signaled"
	OutcomeReasonTimedOut               OutcomeReason = "timed_out"
	OutcomeReasonStartupFailed          OutcomeReason = "startup_failed"
	OutcomeReasonLifecycleFailed        OutcomeReason = "lifecycle_failed"
	OutcomeReasonRuntimeUnavailable     OutcomeReason = "runtime_unavailable"
	OutcomeReasonCheckpointFailed       OutcomeReason = "checkpoint_failed"
	OutcomeReasonCheckpointDeferred     OutcomeReason = "checkpoint_deferred"
	OutcomeReasonControllerRestarted    OutcomeReason = "controller_restarted"
	OutcomeReasonLegacyUnclassified     OutcomeReason = "legacy_unclassified"
)

func (r OutcomeReason) ExpectedCancellation() bool {
	switch r {
	case OutcomeReasonControllerDisconnected, OutcomeReasonOwnerLostOnRestart, OutcomeReasonRequestedCancellation:
		return true
	default:
		return false
	}
}

type TurnResultKind string

const (
	TurnResultKindCompleted     TurnResultKind = "completed"
	TurnResultKindInputRequired TurnResultKind = "input_required"
	TurnResultKindCancelled     TurnResultKind = "cancelled"
	TurnResultKindRejected      TurnResultKind = "rejected"
	TurnResultKindInterrupted   TurnResultKind = "interrupted"
	TurnResultKindFailed        TurnResultKind = "failed"
)

type TurnResult struct {
	Kind       TurnResultKind `json:"kind"`
	Reason     *OutcomeReason `json:"reason,omitempty"`
	Message    *string        `json:"message,omitempty"`
	StopReason *string        `json:"stop_reason,omitempty"`
}

// UnmarshalJSON requires a known kind, as serde does.
func (r *TurnResult) UnmarshalJSON(data []byte) error {
	if err := goalRequireFields(data, "kind"); err != nil {
		return err
	}
	type plain TurnResult
	if err := json.Unmarshal(data, (*plain)(r)); err != nil {
		return err
	}
	switch r.Kind {
	case TurnResultKindCompleted, TurnResultKindInputRequired, TurnResultKindCancelled,
		TurnResultKindRejected, TurnResultKindInterrupted, TurnResultKindFailed:
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `completed`, `input_required`, `cancelled`, `rejected`, `interrupted`, `failed`", r.Kind)
}

// turnOutcomeKindResult is TurnOutcomeKind::result.
func turnOutcomeKindResult(kind TurnOutcomeKind) TurnResult {
	reasonOf := func(reason OutcomeReason) *OutcomeReason { return &reason }
	switch v := kind.(type) {
	case TurnOutcomeKindCompleted:
		var result TurnResult
		switch ClassifyPromptCompletion(v.StopReason) {
		case PromptCompletionFinished:
			result.Kind = TurnResultKindCompleted
		case PromptCompletionInputRequired:
			result.Kind = TurnResultKindInputRequired
		case PromptCompletionCancelled:
			result.Kind, result.Reason = TurnResultKindCancelled, reasonOf(OutcomeReasonRequestedCancellation)
		case PromptCompletionQuotaLimit:
			result.Kind, result.Reason = TurnResultKindFailed, reasonOf(OutcomeReasonQuotaLimit)
		case PromptCompletionRefused:
			result.Kind, result.Reason = TurnResultKindFailed, reasonOf(OutcomeReasonProviderFailure)
		default:
			result.Kind, result.Reason = TurnResultKindFailed, reasonOf(OutcomeReasonUnrecognizedStopReason)
		}
		stopReason := v.StopReason
		if result.Kind == TurnResultKindFailed {
			message := stopReason
			result.Message = &message
		}
		result.StopReason = &stopReason
		return result
	case TurnOutcomeKindRejected:
		result := TurnResult{Kind: TurnResultKindFailed, Reason: reasonOf(OutcomeReasonLegacyUnclassified)}
		if v.Reason == nil || *v.Reason == OutcomeReasonAdmissionRejected {
			result.Kind = TurnResultKindRejected
		}
		if v.Reason != nil {
			result.Reason = reasonOf(*v.Reason)
		}
		message := v.Message
		result.Message = &message
		return result
	case TurnOutcomeKindInterrupted:
		result := TurnResult{Kind: TurnResultKindInterrupted, Reason: reasonOf(OutcomeReasonLegacyUnclassified)}
		if v.Reason != nil {
			if v.Reason.ExpectedCancellation() {
				result.Kind = TurnResultKindCancelled
			}
			result.Reason = reasonOf(*v.Reason)
		}
		message := v.Message
		result.Message = &message
		return result
	}
	panic("turnOutcomeKindResult: unknown TurnOutcomeKind")
}

// RequiresInput interprets a completed reply using the worker's assessment
// of that turn. Harness questions remain authoritative when no usable
// assessment exists.
func (o *MaterializedTurnOutcome) RequiresInput(assessment *TurnAssessment) bool {
	if assessment != nil && assessment.MatchesCompletion(o) {
		if assessment.QuestionDismissed() {
			return false
		}
		if assessment.DecisionCardOpen() {
			return true
		}
	}
	// A failed or interrupted turn can also need a person's intervention.
	if assessment != nil && assessment.AppliesTo(o) && assessment.Action != nil && *assessment.Action == AssessmentActionAwaitInput {
		return true
	}
	return o.Result().Kind == TurnResultKindInputRequired
}

func (o *MaterializedTurnOutcome) Result() TurnResult {
	result := o.Outcome.Result()
	if o.Diagnostic != nil {
		message := o.Diagnostic.Message
		result.Message = &message
		if result.Kind == TurnResultKindFailed && (result.Reason == nil || *result.Reason != OutcomeReasonQuotaLimit) {
			reason := OutcomeReasonProviderFailure
			result.Reason = &reason
		}
	}
	return result
}

type CommandOwner string

const (
	CommandOwnerWorker CommandOwner = "worker"
	CommandOwnerDaemon CommandOwner = "daemon"
)

type CommandResultKind string

const (
	CommandResultKindSucceeded CommandResultKind = "succeeded"
	CommandResultKindCancelled CommandResultKind = "cancelled"
	CommandResultKindRejected  CommandResultKind = "rejected"
	CommandResultKindFailed    CommandResultKind = "failed"
)

type CommandResult struct {
	Owner             CommandOwner      `json:"owner"`
	CommandID         string            `json:"command_id"`
	CommandKind       string            `json:"command_kind"`
	Outcome           CommandResultKind `json:"outcome"`
	Reason            *OutcomeReason    `json:"reason,omitempty"`
	Message           *string           `json:"message,omitempty"`
	RelatedCommandIDs []string          `json:"related_command_ids,omitempty"`
	// AcceptedOrdinal is the relay acceptance ordinal of the command this
	// result answers, when the command was accepted into the relay queue. A
	// caller that submitted the command and was handed that ordinal (`mj
	// prompt /clear`, which waits on the ordinal the relay accepted) can then
	// find this result by it instead of by command id. Absent for commands
	// that were never accepted, and for results written before this field
	// existed.
	AcceptedOrdinal *uint64 `json:"accepted_ordinal,omitempty"`
	// Words is Message in pieces, when it is a sentence of ours. It stays out
	// of this type's JSON because older readers of a session's header refuse a
	// field they do not know; the store keeps it beside the result.
	Words *l10n.Message `json:"-"`
}

// CommandResultWorker is CommandResult::worker.
func CommandResultWorker(commandID string, command RelayCommandKind, outcome CommandResultKind, reason *OutcomeReason, message *string) CommandResult {
	return CommandResult{
		Owner:       CommandOwnerWorker,
		CommandID:   commandID,
		CommandKind: command.AsStr(),
		Outcome:     outcome,
		Reason:      reason,
		Message:     message,
	}
}

// CommandResultCompleted is CommandResult::completed.
func CommandResultCompleted(commandID string, command RelayCommandKind, outcome RelayCommandOutcome) CommandResult {
	result := CommandResultWorker(commandID, command, CommandResultKindSucceeded, nil, nil)
	var shell *UserShellResult
	switch v := outcome.(type) {
	case RelayCommandOutcomeUserShell:
		shell = &v.Result
	case *RelayCommandOutcomeUserShell:
		shell = &v.Result
	default:
	}
	if shell == nil {
		return result
	}
	var reason OutcomeReason
	switch shell.Status {
	case UserShellStatusExited:
		if shell.ExitCode != nil && *shell.ExitCode == 0 {
			return result
		}
		reason = OutcomeReasonNonzeroExit
	case UserShellStatusSignaled:
		reason = OutcomeReasonSignaled
	case UserShellStatusTimedOut:
		reason = OutcomeReasonTimedOut
	case UserShellStatusCancelled:
		reason = OutcomeReasonRequestedCancellation
	case UserShellStatusInterrupted:
		reason = OutcomeReasonWorkerRestarted
	case UserShellStatusFailed:
		reason = OutcomeReasonCommandFailed
	default:
		panic(fmt.Sprintf("unclassified user shell status %q", string(shell.Status)))
	}
	if reason.ExpectedCancellation() {
		result.Outcome = CommandResultKindCancelled
	} else {
		result.Outcome = CommandResultKindFailed
	}
	result.Reason = &reason
	var message string
	if shell.Error != nil {
		message = *shell.Error
	} else {
		exitCode := "None"
		if shell.ExitCode != nil {
			exitCode = fmt.Sprintf("Some(%d)", *shell.ExitCode)
		}
		signal := "None"
		if shell.Signal != nil {
			signal = "Some(" + debugString(*shell.Signal) + ")"
		}
		message = fmt.Sprintf("Shell ended with status %s, exit code %s, signal %s",
			userShellStatusDebug(shell.Status), exitCode, signal)
	}
	result.Message = &message
	return result
}

// userShellStatusDebug is UserShellStatus's Rust Debug name.
func userShellStatusDebug(status UserShellStatus) string {
	switch status {
	case UserShellStatusExited:
		return "Exited"
	case UserShellStatusSignaled:
		return "Signaled"
	case UserShellStatusTimedOut:
		return "TimedOut"
	case UserShellStatusCancelled:
		return "Cancelled"
	case UserShellStatusInterrupted:
		return "Interrupted"
	case UserShellStatusFailed:
		return "Failed"
	}
	panic(fmt.Sprintf("unclassified user shell status %q", string(status)))
}

// ApiTurnOutcome: the public turn result keeps raw provider evidence but
// gives outcome semantic meaning.
type ApiTurnOutcome struct {
	CommandID         string          `json:"command_id"`
	AcceptedOrdinal   *uint64         `json:"accepted_ordinal,omitempty"`
	TurnStartPosition *uint64         `json:"turn_start_position,omitempty"`
	CompletedOrdinal  uint64          `json:"completed_ordinal"`
	CompletedAtMs     int64           `json:"completed_at_ms"`
	Outcome           TurnResult      `json:"outcome"`
	Diagnostic        *TurnDiagnostic `json:"diagnostic,omitempty"`
	Usage             *TokenUsage     `json:"usage,omitempty"`
}

// UnmarshalJSON requires the fields serde requires.
func (o *ApiTurnOutcome) UnmarshalJSON(data []byte) error {
	if err := goalRequireFields(data, "command_id", "completed_ordinal", "completed_at_ms", "outcome"); err != nil {
		return err
	}
	type plain ApiTurnOutcome
	return json.Unmarshal(data, (*plain)(o))
}

// ApiTurnOutcomeFrom is From<&MaterializedTurnOutcome> for ApiTurnOutcome.
func ApiTurnOutcomeFrom(turn *MaterializedTurnOutcome) ApiTurnOutcome {
	return ApiTurnOutcome{
		CommandID:         turn.CommandID,
		AcceptedOrdinal:   turn.AcceptedOrdinal,
		TurnStartPosition: turn.TurnStartPosition,
		CompletedOrdinal:  turn.CompletedOrdinal,
		CompletedAtMs:     turn.CompletedAtMs,
		Outcome:           turn.Result(),
		Diagnostic:        turn.Diagnostic,
		Usage:             turn.Usage,
	}
}
