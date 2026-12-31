// Port of mj-core/src/relay/snapshot.rs.
//
// The deterministic relay state machine: commands, events, observations, and
// the snapshot they fold into. Domain methods own state transitions;
// `transition` classifies observations and applies stateful transitions. The
// byte-budget and digest machinery keeps wire events verifiable and within
// budget. Nothing in this module touches the filesystem.
//
// This file holds the command, event and snapshot types. The machinery that
// works on them is split by responsibility: relay_snapshot_budget.go holds the
// byte budgets and the truncation that keeps them, relay_snapshot_digest.go
// the event digest chain and its validation, and relay_snapshot_transition.go
// the stateful observation transitions (with relay_snapshot_assessment.go,
// relay_snapshot_commands.go, relay_snapshot_mailbox.go and
// relay_snapshot_session.go holding the domain methods they call).

package core

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"iter"
	"maps"
	"reflect"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
	acpunstable "github.com/BrokkAi/acp-go/schema/unstable"
)

// relayTextBlock is a text content block, Rust's ContentBlock::from(String).
func relayTextBlock(text string) acpschema.ContentBlock {
	return acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}
}

func processLines(running []string) string {
	lines := make([]string, len(running))
	for i, line := range running {
		lines[i] = "- " + line
	}
	return strings.Join(lines, "\n")
}

// holdMinutes is the hold's length for prompt text: "30 minutes", "1 minute".
func holdMinutes() string {
	minutes := HoldGiveUpMs / 60_000
	if minutes == 1 {
		return fmt.Sprintf("%d minute", minutes)
	}
	return fmt.Sprintf("%d minutes", minutes)
}

// HandbackReminderText is the reminder prompt: fixed when nothing is running,
// otherwise it names the processes and tells the child it may end its turn to
// wait for them.
func HandbackReminderText(running []string) string {
	if len(running) == 0 {
		return SubagentHandbackReminderText
	}
	return fmt.Sprintf(
		"[handback reminder] Your turn ended without delivering a report, and commands you started are still running:\n%s\nIf your assigned task is finished, call the mj-agents handback tool now with your full report, then stop. If you are waiting for these commands to finish, you may end your turn: Mjolnir will prompt you when they have all exited, or after %s. Otherwise continue working, and hand back when the task is done.",
		processLines(running),
		holdMinutes(),
	)
}

// HoldFollowUpText is the prompt Mjolnir sends a held child when its
// processes exit or the wait reaches HoldGiveUpMs.
func HoldFollowUpText(kind HoldFollowUpKind, running []string) string {
	if kind == HoldFollowUpKindProcessesExited {
		return "[background work finished] The commands you were waiting for have exited. Check their results, continue your assigned task, and call the mj-agents handback tool when it is done."
	}
	return fmt.Sprintf(
		"[background wait ended] You have waited %s and these commands are still running:\n%s\nCall the mj-agents handback tool now with what you have: what finished, what is still running, and what your parent needs to decide. Your parent can tell you to keep waiting; Mjolnir leaves these commands running until your parent's next turn ends.",
		holdMinutes(),
		processLines(running),
	)
}

// RelayCommandPromptBlocksForCommand is the effective prompt. Ordinary restart
// continuations send only the recovery note. False when the command carries no prompt.
func RelayCommandPromptBlocksForCommand(command RelayCommand, commandID string) ([]acpschema.ContentBlock, bool) {
	prompt, ok := RelayCommandPromptBlocks(command)
	if !ok {
		return nil, false
	}
	if p, ok := command.(RelayCommandPrompt); ok && p.PreparedRestart {
		return prompt, true
	}
	if IsRestartContinuation(commandID) && !PromptIsSlashCommand(prompt) {
		return []acpschema.ContentBlock{relayTextBlock(RestartRecoveryNote)}, true
	}
	return prompt, true
}

// RelayCommandPromptBlocks is the prompt a command sends, if it sends one.
func RelayCommandPromptBlocks(command RelayCommand) ([]acpschema.ContentBlock, bool) {
	switch command := command.(type) {
	case RelayCommandPrompt:
		return command.Prompt, true
	case RelayCommandHandbackReminder:
		return []acpschema.ContentBlock{relayTextBlock(HandbackReminderText(command.Running))}, true
	case RelayCommandHoldFollowUp:
		return []acpschema.ContentBlock{relayTextBlock(HoldFollowUpText(command.Kind, command.Running))}, true
	case RelayCommandParkQuestion:
		return []acpschema.ContentBlock{relayTextBlock(ParkQuestionText(command.MinIdleMs))}, true
	case RelayCommandMailboxWake:
		return []acpschema.ContentBlock{relayTextBlock(RenderMailboxEvents(command.Events))}, true
	case RelayCommandContinueAuthorizedWork, RelayCommandResumeAfterQuota:
		return PromptBlocks(), true
	default:
		return nil, false
	}
}

// RelayCommandAcceptsPromptContext reports whether a prompt may receive
// hidden mailbox and quota context.
func RelayCommandAcceptsPromptContext(command RelayCommand) bool {
	// The park question leaves everything that waits for a turn to the next
	// real one.
	if _, question := command.(RelayCommandParkQuestion); question {
		return false
	}
	prompt, ok := RelayCommandPromptBlocks(command)
	if !ok {
		return false
	}
	if _, _, isContext := ContextCommandOf(prompt); isContext {
		return false
	}
	return !PromptRequestsCompaction(prompt) && !PromptIsSlashCommand(prompt)
}

func RelayCommandMinimumProtocol(command RelayCommand) uint32 {
	switch command := command.(type) {
	case RelayCommandBeginCheckpoint:
		if command.PreservesUncertainSteering {
			return RelayCheckpointUncertainSteeringProtocol
		}
		return RelayMinProtocolVersion
	case RelayCommandSetReviewOpen, RelayCommandRecordLocalHandback, RelayCommandRecordLocalFinish:
		return RelayColocatedP2PProtocol
	case RelayCommandDismissQuestion:
		return RelayDismissQuestionProtocol
	case RelayCommandClearNotifications, RelayCommandNotificationsRead:
		return RelayNotificationStackProtocol
	case RelayCommandCancelTurnTarget:
		return RelayCancelTurnTargetProtocol
	case RelayCommandApplyQueuedFor:
		return RelayTurnControlsProtocol
	case RelayCommandSetSubagentWait:
		return RelaySubagentWaitProtocol
	case RelayCommandDeliverMailboxEvent:
		return command.Event.Body.MinimumRelayProtocol()
	case RelayCommandMailboxWake:
		if len(command.Events) == 0 {
			return RelayLegacyMailboxProtocol
		}
		minimum := uint32(0)
		for i := range command.Events {
			minimum = max(minimum, command.Events[i].Body.MinimumRelayProtocol())
		}
		return minimum
	case RelayCommandRestoreExecutionMode:
		return 28
	case RelayCommandHoldFollowUp:
		return RelayWorkLivenessProtocol
	case RelayCommandParkQuestion:
		return RelayIdleParkProtocol
	case RelayCommandHandbackReminder:
		if len(command.Running) > 0 {
			return RelayWorkLivenessProtocol
		}
		return 26
	case RelayCommandInstallPromptContext:
		return 26
	case RelayCommandSeedAssessmentContext:
		return Protocol
	case RelayCommandRecordNotice:
		if command.Words != nil {
			return RelayNoticeWordsProtocol
		}
		return RelayMinProtocolVersion
	case RelayCommandSetQuotaRecovery, RelayCommandResumeAfterQuota:
		return 20
	case RelayCommandContinueAuthorizedWork:
		return 18
	case RelayCommandSteer, RelayCommandCancelTurnFor, RelayCommandResolveSteering:
		return 17
	case RelayCommandClearContext:
		return 15
	case RelayCommandRunUserShell, RelayCommandCancelUserShell:
		return 5
	case RelayCommandGoalControl:
		return 11
	case RelayCommandCancelTurn:
		return 7
	case RelayCommandPrompt:
		unstable, converted := relayPromptAsUnstable(command.Prompt)
		if converted && HasFileReferences(unstable) {
			return RelayFileAttachmentProtocol
		}
		if kind, _, ok := ContextCommandOf(command.Prompt); ok && kind == ContextCommandClear {
			return 15
		}
		if converted && HasReferences(unstable) {
			return 8
		}
		return RelayMinProtocolVersion
	default:
		return RelayMinProtocolVersion
	}
}

// relayPromptAsUnstable reads a stable-schema prompt as the unstable ACP
// schema the attachment module reads prompts in. The two schemas share the
// wire form, so the prompt crosses by its JSON.
func relayPromptAsUnstable(prompt []acpschema.ContentBlock) ([]acpunstable.ContentBlock, bool) {
	encoded, err := relayMarshalJSON(prompt)
	if err != nil {
		return nil, false
	}
	var unstable []acpunstable.ContentBlock
	if json.Unmarshal(encoded, &unstable) != nil {
		return nil, false
	}
	return unstable, true
}

// RelayCommandIsQueueEntry reports whether this command waits its turn in the
// durable command queue.
func RelayCommandIsQueueEntry(command RelayCommand) bool {
	switch command.(type) {
	case RelayCommandPrompt, RelayCommandHandbackReminder, RelayCommandHoldFollowUp, RelayCommandParkQuestion, RelayCommandMailboxWake,
		RelayCommandContinueAuthorizedWork, RelayCommandResumeAfterQuota:
		return true
	default:
		return RelayCommandIsConfiguration(command)
	}
}

func RelayCommandIsRelayLocal(command RelayCommand) bool {
	switch command.(type) {
	case RelayCommandSetReviewOpen, RelayCommandRecordLocalHandback, RelayCommandRecordLocalFinish,
		RelayCommandResolveSteering, RelayCommandSetSubagentWait, RelayCommandRemoveQueuedPrompt,
		RelayCommandClearQueuedPrompts, RelayCommandCompleteCheckpoint, RelayCommandReleaseCheckpoint,
		RelayCommandAdvanceRecoveryFloor, RelayCommandRecordNotice, RelayCommandSetQuotaRecovery,
		RelayCommandSeedAssessmentContext, RelayCommandDismissQuestion, RelayCommandClearNotifications,
		RelayCommandNotificationsRead, RelayCommandInstallPromptContext, RelayCommandDeliverMailboxEvent:
		return true
	default:
		return false
	}
}

// RelayCommandNeedsRetryFinish reports whether a non-terminal duplicate
// submit must still reach the worker. A current worker accepts and finishes
// a relay-local command in one commit and answers the duplicate from its
// journal; an older worker still running under this daemon may have
// accepted it without finishing it, and finishes it on the duplicate.
func RelayCommandNeedsRetryFinish(command RelayCommand) bool {
	if RelayCommandIsRelayLocal(command) {
		return true
	}
	switch command.(type) {
	case RelayCommandCancelTurn, RelayCommandCancelTurnTarget:
		return true
	default:
		return false
	}
}

func RelayCommandIsEffectfulACP(command RelayCommand) bool {
	switch command.(type) {
	case RelayCommandClearContext, RelayCommandPrompt, RelayCommandHandbackReminder, RelayCommandHoldFollowUp, RelayCommandParkQuestion,
		RelayCommandMailboxWake, RelayCommandContinueAuthorizedWork, RelayCommandResumeAfterQuota,
		RelayCommandSetConfig, RelayCommandRestoreExecutionMode, RelayCommandGoalControl,
		RelayCommandSetSessionMode, RelayCommandCancelTurn, RelayCommandSteer, RelayCommandCancelTurnFor,
		RelayCommandCancelTurnTarget, RelayCommandApplyQueuedFor, RelayCommandCancel, RelayCommandClose:
		return true
	default:
		return false
	}
}

func RelayCommandIsEffectfulUserShell(command RelayCommand) bool {
	switch command.(type) {
	case RelayCommandRunUserShell, RelayCommandCancelUserShell:
		return true
	default:
		return false
	}
}

// RelayCommandKindOf is Rust's RelayCommand::kind.
func RelayCommandKindOf(command RelayCommand) RelayCommandKind {
	switch command.(type) {
	case RelayCommandClearContext:
		return RelayCommandKindClearContext
	case RelayCommandPrompt, RelayCommandHandbackReminder, RelayCommandHoldFollowUp, RelayCommandParkQuestion, RelayCommandMailboxWake,
		RelayCommandContinueAuthorizedWork, RelayCommandResumeAfterQuota:
		return RelayCommandKindPrompt
	case RelayCommandRunUserShell:
		return RelayCommandKindRunUserShell
	case RelayCommandCancelUserShell:
		return RelayCommandKindCancelUserShell
	case RelayCommandRemoveQueuedPrompt:
		return RelayCommandKindRemoveQueuedPrompt
	case RelayCommandClearQueuedPrompts:
		return RelayCommandKindClearQueuedPrompts
	case RelayCommandSetConfig:
		return RelayCommandKindSetConfig
	case RelayCommandRestoreExecutionMode:
		return RelayCommandKindRestoreExecutionMode
	case RelayCommandGoalControl:
		return RelayCommandKindGoalControl
	case RelayCommandSetSessionMode:
		return RelayCommandKindSetSessionMode
	case RelayCommandCancelTurn, RelayCommandCancelTurnFor, RelayCommandCancelTurnTarget, RelayCommandApplyQueuedFor:
		return RelayCommandKindCancelTurn
	case RelayCommandSteer:
		return RelayCommandKindSteer
	case RelayCommandResolveSteering:
		return RelayCommandKindResolveSteering
	case RelayCommandCancel:
		return RelayCommandKindCancel
	case RelayCommandClose:
		return RelayCommandKindClose
	case RelayCommandBeginCheckpoint:
		return RelayCommandKindBeginCheckpoint
	case RelayCommandCompleteCheckpoint:
		return RelayCommandKindCompleteCheckpoint
	case RelayCommandReleaseCheckpoint:
		return RelayCommandKindReleaseCheckpoint
	case RelayCommandAdvanceRecoveryFloor:
		return RelayCommandKindAdvanceRecoveryFloor
	case RelayCommandSetReviewOpen, RelayCommandRecordLocalHandback, RelayCommandRecordLocalFinish,
		RelayCommandRecordNotice, RelayCommandSetSubagentWait, RelayCommandSetQuotaRecovery,
		RelayCommandSeedAssessmentContext, RelayCommandDismissQuestion, RelayCommandClearNotifications,
		RelayCommandNotificationsRead, RelayCommandInstallPromptContext, RelayCommandDeliverMailboxEvent:
		return RelayCommandKindRecordNotice
	}
	panic(fmt.Sprintf("unknown relay command %T", command))
}

type RelayCommandKind string

const (
	RelayCommandKindSteer                RelayCommandKind = "steer"
	RelayCommandKindResolveSteering      RelayCommandKind = "resolve_steering"
	RelayCommandKindClearContext         RelayCommandKind = "clear_context"
	RelayCommandKindPrompt               RelayCommandKind = "prompt"
	RelayCommandKindRunUserShell         RelayCommandKind = "run_user_shell"
	RelayCommandKindCancelUserShell      RelayCommandKind = "cancel_user_shell"
	RelayCommandKindRemoveQueuedPrompt   RelayCommandKind = "remove_queued_prompt"
	RelayCommandKindClearQueuedPrompts   RelayCommandKind = "clear_queued_prompts"
	RelayCommandKindSetConfig            RelayCommandKind = "set_config"
	RelayCommandKindRestoreExecutionMode RelayCommandKind = "restore_execution_mode"
	RelayCommandKindGoalControl          RelayCommandKind = "goal_control"
	RelayCommandKindSetSessionMode       RelayCommandKind = "set_session_mode"
	RelayCommandKindCancelTurn           RelayCommandKind = "cancel_turn"
	RelayCommandKindCancel               RelayCommandKind = "cancel"
	RelayCommandKindClose                RelayCommandKind = "close"
	RelayCommandKindBeginCheckpoint      RelayCommandKind = "begin_checkpoint"
	RelayCommandKindCompleteCheckpoint   RelayCommandKind = "complete_checkpoint"
	RelayCommandKindReleaseCheckpoint    RelayCommandKind = "release_checkpoint"
	RelayCommandKindAdvanceRecoveryFloor RelayCommandKind = "advance_recovery_floor"
	RelayCommandKindRecordNotice         RelayCommandKind = "record_notice"
)

func (k RelayCommandKind) AsStr() string { return string(k) }

// RelayCommandKindSettlesWhenTargetLost reports whether a command of this kind
// that the projection still holds as unfinished must be settled as interrupted
// when a mirror restore replaces the target. Only the worker's own run of such
// a command can finish it, and a new worker neither has it nor replays it.
//
// The kinds that are false do not need it: a prompt is settled with its active
// turn or restored from the queue, a configuration change is restored from the
// queue, a checkpoint barrier belongs to a controller operation that already
// failed (its projection row stays open even when the barrier finishes), and a
// relay-local command finishes in the commit that accepts it. Every kind
// chooses here (the exhaustive linter checks the switch), so a new one cannot
// be left out by default.
func RelayCommandKindSettlesWhenTargetLost(kind RelayCommandKind) bool {
	switch kind {
	case RelayCommandKindClearContext, RelayCommandKindGoalControl, RelayCommandKindRunUserShell,
		RelayCommandKindCancelUserShell, RelayCommandKindSteer, RelayCommandKindCancelTurn,
		RelayCommandKindCancel, RelayCommandKindClose:
		return true
	case RelayCommandKindPrompt, RelayCommandKindSetConfig, RelayCommandKindSetSessionMode,
		RelayCommandKindRestoreExecutionMode, RelayCommandKindBeginCheckpoint,
		RelayCommandKindResolveSteering, RelayCommandKindRemoveQueuedPrompt, RelayCommandKindClearQueuedPrompts,
		RelayCommandKindCompleteCheckpoint, RelayCommandKindReleaseCheckpoint,
		RelayCommandKindAdvanceRecoveryFloor, RelayCommandKindRecordNotice:
		return false
	}
	// A kind this build does not know came from a store a newer build wrote.
	return false
}

// RelayCommandKindRunsOutsideHarness is whether a command of this kind runs
// outside the harness, so neither it nor its outcome can reach the native
// session: a user shell command and its cancellation.
func RelayCommandKindRunsOutsideHarness(kind RelayCommandKind) bool {
	switch kind {
	case RelayCommandKindRunUserShell, RelayCommandKindCancelUserShell:
		return true
	case RelayCommandKindClearContext, RelayCommandKindGoalControl, RelayCommandKindSteer,
		RelayCommandKindCancelTurn, RelayCommandKindCancel, RelayCommandKindClose,
		RelayCommandKindPrompt, RelayCommandKindSetConfig, RelayCommandKindSetSessionMode,
		RelayCommandKindRestoreExecutionMode, RelayCommandKindBeginCheckpoint,
		RelayCommandKindResolveSteering, RelayCommandKindRemoveQueuedPrompt, RelayCommandKindClearQueuedPrompts,
		RelayCommandKindCompleteCheckpoint, RelayCommandKindReleaseCheckpoint,
		RelayCommandKindAdvanceRecoveryFloor, RelayCommandKindRecordNotice:
		return false
	}
	// A kind this build does not know came from a store a newer build wrote.
	return false
}

// SteeringStatus is durable delivery state, independent of transport acceptance.
type SteeringStatus string

const (
	SteeringStatusPending     SteeringStatus = "pending"
	SteeringStatusUnconfirmed SteeringStatus = "unconfirmed"
	SteeringStatusFailed      SteeringStatus = "failed"
	SteeringStatusApplied     SteeringStatus = "applied"
	SteeringStatusResolved    SteeringStatus = "resolved"
)

// UnmarshalJSON accepts only the snake_case variants, as serde does.
func (s *SteeringStatus) UnmarshalJSON(data []byte) error {
	status, err := relayDecodeVariantName(data, SteeringStatusPending, SteeringStatusUnconfirmed,
		SteeringStatusFailed, SteeringStatusApplied, SteeringStatusResolved)
	if err == nil {
		*s = status
	}
	return err
}

type SteeringOperation struct {
	CommandID      string         `json:"command_id"`
	ActivePromptID string         `json:"active_prompt_id"`
	QueuedPromptID string         `json:"queued_prompt_id"`
	Status         SteeringStatus `json:"status"`
	Message        *string        `json:"message"`
}

// UnmarshalJSON requires the fields serde requires; message is optional.
func (o *SteeringOperation) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[SteeringOperation](), "command_id", "active_prompt_id", "queued_prompt_id", "status"); err != nil {
		return err
	}
	type plain SteeringOperation
	return json.Unmarshal(data, (*plain)(o))
}

// IsSettling reports a steer whose outcome is still being learned.
func (o SteeringOperation) IsSettling() bool {
	return o.Status == SteeringStatusPending
}

// UncertainHeldPrompt is the queued prompt an Unconfirmed steer holds.
func (o SteeringOperation) UncertainHeldPrompt() (string, bool) {
	if o.Status == SteeringStatusUnconfirmed {
		return o.QueuedPromptID, true
	}
	return "", false
}

// SteeringOperationAllowsQueuedCommand: restart continuations recover an
// interrupted turn even while steering holds the queue.
func SteeringOperationAllowsQueuedCommand(steering *SteeringOperation, commandID *string) bool {
	return steering == nil || !steering.HoldsQueue() ||
		(commandID != nil && IsRestartContinuation(*commandID))
}

// SteeringOperationQueuedWorkCount counts the queued entries that can run:
// while steering holds the queue, every ordinary entry is blocked, not only
// the held prompt.
func SteeringOperationQueuedWorkCount(steering *SteeringOperation, commandIDs iter.Seq[string]) int {
	count := 0
	for id := range commandIDs {
		if SteeringOperationAllowsQueuedCommand(steering, &id) {
			count++
		}
	}
	return count
}

// QueuedRelayPromptIDs lists the command IDs of a queue, in order.
func QueuedRelayPromptIDs(queue []QueuedRelayPrompt) iter.Seq[string] {
	return func(yield func(string) bool) {
		for i := range queue {
			if !yield(queue[i].CommandID) {
				return
			}
		}
	}
}

func (o SteeringOperation) HoldsQueue() bool {
	_, held := o.UncertainHeldPrompt()
	return o.IsSettling() || held
}

// SteeringEvent is the steering transition one relay event carries, if any.
//
// The daemon's durable projection follows the worker-owned steering state so
// a dead worker's hold is known at the projection's frontier. This is the
// minimal shape a projection page needs: the full relay event, including a
// prompt payload, is never retained for it. The worker's snapshot applies the
// same events through its stateful transition path, and a differential test
// keeps the two transitions in step.
//
//sumtype:decl
type SteeringEvent interface {
	isSteeringEvent()
}

// SteeringEventQueued is Rust's SteeringEvent::Queued(SteeringOperation).
type SteeringEventQueued struct{ Operation SteeringOperation }

type SteeringEventApplied struct{ CommandID string }

type SteeringEventReturned struct{ CommandID string }

type SteeringEventResolveCompleted struct{}

type SteeringEventFailed struct{ CommandID, Message string }

type SteeringEventInterrupted struct{ CommandID, Message string }

type SteeringEventDeliveryUnconfirmed struct{ CommandID, Message string }

func (SteeringEventQueued) isSteeringEvent()              {}
func (SteeringEventApplied) isSteeringEvent()             {}
func (SteeringEventReturned) isSteeringEvent()            {}
func (SteeringEventResolveCompleted) isSteeringEvent()    {}
func (SteeringEventFailed) isSteeringEvent()              {}
func (SteeringEventInterrupted) isSteeringEvent()         {}
func (SteeringEventDeliveryUnconfirmed) isSteeringEvent() {}

// SteeringEventOf is SteeringEvent::of: the steering transition the event
// carries, if any.
func SteeringEventOf(event *RelayEvent) (SteeringEvent, bool) {
	switch observation := event.Observation.(type) {
	case RelayObservationCommandQueued:
		if steer, ok := observation.Command.(RelayCommandSteer); ok {
			return SteeringEventQueued{Operation: SteeringOperation{
				CommandID:      observation.CommandID,
				ActivePromptID: steer.ActivePromptID,
				QueuedPromptID: steer.QueuedPromptID,
				Status:         SteeringStatusPending,
				Message:        nil,
			}}, true
		}
	case RelayObservationCommandCompleted:
		if observation.Command == nil {
			return nil, false
		}
		switch {
		case *observation.Command == RelayCommandKindSteer && isSteered(observation.Outcome):
			return SteeringEventApplied{CommandID: observation.CommandID}, true
		case *observation.Command == RelayCommandKindSteer && isSteeringReturned(observation.Outcome):
			return SteeringEventReturned{CommandID: observation.CommandID}, true
		case *observation.Command == RelayCommandKindResolveSteering && isNoticeRecorded(observation.Outcome):
			return SteeringEventResolveCompleted{}, true
		}
	case RelayObservationCommandRejected:
		if observation.Command == RelayCommandKindSteer {
			return SteeringEventFailed{CommandID: observation.CommandID, Message: observation.Message}, true
		}
	case RelayObservationCommandInterrupted:
		if observation.Command == RelayCommandKindSteer {
			return SteeringEventInterrupted{CommandID: observation.CommandID, Message: observation.Message}, true
		}
	case RelayObservationSteeringUnconfirmed:
		return SteeringEventDeliveryUnconfirmed{CommandID: observation.CommandID, Message: observation.Message}, true
	// A hook lease can deliver the steer itself; the worker marks the
	// operation applied and removes the held prompt in the same cut.
	case RelayObservationMailboxEventsDelivered:
		if observation.Steering != nil {
			return SteeringEventApplied{CommandID: observation.Steering.CommandID}, true
		}
	default:
	}
	return nil, false
}

func isSteered(outcome RelayCommandOutcome) bool {
	_, ok := outcome.(RelayCommandOutcomeSteered)
	return ok
}

func isSteeringReturned(outcome RelayCommandOutcome) bool {
	_, ok := outcome.(RelayCommandOutcomeSteeringReturned)
	return ok
}

func isNoticeRecorded(outcome RelayCommandOutcome) bool {
	_, ok := outcome.(RelayCommandOutcomeNoticeRecorded)
	return ok
}

// SteeringEventApply folds the transition into the projected operation and
// returns the result (nil for none). The operation current points at is never
// modified: published snapshots may share it.
func SteeringEventApply(event SteeringEvent, current *SteeringOperation) *SteeringOperation {
	// matching is the operation when it is the one the event names.
	matching := func(commandID string) *SteeringOperation {
		if current == nil || current.CommandID != commandID {
			return nil
		}
		steering := *current
		return &steering
	}
	switch event := event.(type) {
	case SteeringEventQueued:
		operation := event.Operation
		return &operation
	case SteeringEventApplied:
		if steering := matching(event.CommandID); steering != nil {
			steering.Status = SteeringStatusApplied
			steering.Message = nil
			return steering
		}
	case SteeringEventReturned:
		if steering := matching(event.CommandID); steering != nil {
			steering.Status = SteeringStatusResolved
			steering.Message = nil
			return steering
		}
	case SteeringEventResolveCompleted:
		// The worker keeps the last message on an explicit resolution; it
		// only clears it when the steer was applied or returned.
		if current != nil {
			steering := *current
			steering.Status = SteeringStatusResolved
			return &steering
		}
	case SteeringEventFailed:
		if steering := matching(event.CommandID); steering != nil {
			steering.Status = SteeringStatusFailed
			message := event.Message
			steering.Message = &message
			return steering
		}
	case SteeringEventInterrupted:
		if steering := matching(event.CommandID); steering != nil {
			steering.Status = SteeringStatusUnconfirmed
			message := event.Message
			steering.Message = &message
			return steering
		}
	case SteeringEventDeliveryUnconfirmed:
		if steering := matching(event.CommandID); steering != nil && steering.HoldsQueue() {
			steering.Status = SteeringStatusUnconfirmed
			message := event.Message
			steering.Message = &message
			return steering
		}
	default:
		panic(fmt.Sprintf("unknown steering event %T", event))
	}
	return current
}

// SteeringEventFinalize resolves a hold whose queued prompt no longer exists,
// as the worker's snapshot does after commands that change the queue.
func SteeringEventFinalize(current *SteeringOperation, queuedPrompts []string) *SteeringOperation {
	return steeringEventFinalizeWith(current, slices.Values(queuedPrompts))
}

func steeringEventFinalizeWith(current *SteeringOperation, queuedPrompts iter.Seq[string]) *SteeringOperation {
	if steeringEventNeedsFinalization(current, queuedPrompts) {
		steering := *current
		steering.Status = SteeringStatusResolved
		return &steering
	}
	return current
}

func steeringEventNeedsFinalization(current *SteeringOperation, queuedPrompts iter.Seq[string]) bool {
	if current == nil || !(current.HoldsQueue() || current.Status == SteeringStatusFailed) {
		return false
	}
	for id := range queuedPrompts {
		if id == current.QueuedPromptID {
			return false
		}
	}
	return true
}

// QueuedRelayPrompt is the payload-free queue identity exposed in
// attach/status responses.
// ClearedQueuedPrompts is what the Clear accepted as clearCommandID removes:
// the removable prompts queued before it was accepted, so finishing it late
// never removes a prompt queued after it.
func (s *RelaySnapshot) ClearedQueuedPrompts(clearCommandID string) []string {
	cleared := []string{}
	accepted := s.HandledCommands[clearCommandID].AcceptedOrdinal
	for _, queued := range s.QueuedPrompts {
		if !s.RemovableQueuedPrompt(queued.CommandID) {
			continue
		}
		if handled, ok := s.HandledCommands[queued.CommandID]; ok && handled.AcceptedOrdinal > accepted {
			continue
		}
		cleared = append(cleared, queued.CommandID)
	}
	return cleared
}

type QueuedRelayPrompt struct {
	CommandID   string `json:"command_id"`
	CreatedAtMs int64  `json:"created_at_ms"`
}

// UnmarshalJSON requires command_id and created_at_ms, as serde does. Other
// fields, such as the payload a revision-29 entry kept, are ignored.
func (p *QueuedRelayPrompt) UnmarshalJSON(data []byte) error {
	var wire struct {
		CommandID   *string `json:"command_id"`
		CreatedAtMs *int64  `json:"created_at_ms"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.CommandID == nil {
		return errors.New("missing field `command_id`")
	}
	if wire.CreatedAtMs == nil {
		return errors.New("missing field `created_at_ms`")
	}
	p.CommandID, p.CreatedAtMs = *wire.CommandID, *wire.CreatedAtMs
	return nil
}

// ActiveRelayPrompt is the payload-free active prompt identity exposed in
// attach/status responses.
type ActiveRelayPrompt struct {
	CommandID   string `json:"command_id"`
	CreatedAtMs int64  `json:"created_at_ms"`
	StartedAtMs int64  `json:"started_at_ms"`
}

// UnmarshalJSON requires every field, as serde does.
func (p *ActiveRelayPrompt) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[ActiveRelayPrompt](), "command_id", "created_at_ms", "started_at_ms"); err != nil {
		return err
	}
	type plain ActiveRelayPrompt
	return json.Unmarshal(data, (*plain)(p))
}

type ActiveUserShell struct {
	CommandID   string `json:"command_id"`
	Command     string `json:"command"`
	CreatedAtMs int64  `json:"created_at_ms"`
	StartedAtMs *int64 `json:"started_at_ms,omitempty"`
}

// UnmarshalJSON requires the fields serde requires; started_at_ms is optional.
func (s *ActiveUserShell) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[ActiveUserShell](), "command_id", "command", "created_at_ms"); err != nil {
		return err
	}
	type plain ActiveUserShell
	return json.Unmarshal(data, (*plain)(s))
}

// ActiveAgentTerminal is a terminal the ACP agent asked Hel to run on its
// behalf.
//
// Unlike a transcript tool call, this is live operational state: it exists
// only while the child process is alive and lets clients show truthful
// activity when an agent fails to publish the matching ACP tool update.
type ActiveAgentTerminal struct {
	TerminalID  string `json:"terminal_id"`
	Command     string `json:"command"`
	StartedAtMs int64  `json:"started_at_ms"`
}

// ScheduledWake is a future mj-util mailbox delivery. Cron is empty for
// the single replaceable schedule_wakeup timer.
type ScheduledWake struct {
	ID           string `json:"id"`
	Cron         string `json:"cron,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Prompt       string `json:"prompt"`
	Recurring    bool   `json:"recurring,omitempty"`
	NextFireAtMs int64  `json:"next_fire_at_ms"`
	ExpiresAtMs  *int64 `json:"expires_at_ms,omitempty"`
}

// DeliveryKey is the mailbox event key used when this wake fires.
func (w ScheduledWake) DeliveryKey() string {
	if w.Cron == "" {
		return w.ID
	}
	return fmt.Sprintf("%s-%d", w.ID, w.NextFireAtMs)
}

// DeliveryCommandID is the relay command ID used to enqueue this wake at fireAtMs.
func (w ScheduledWake) DeliveryCommandID(fireAtMs int64) string {
	w.NextFireAtMs = fireAtMs
	return "mailbox-" + w.DeliveryKey()
}

// ExpiredAt reports whether this wake has reached or passed its expiry at ms.
func (w ScheduledWake) ExpiredAt(ms int64) bool {
	return w.ExpiresAtMs != nil && ms >= *w.ExpiresAtMs
}

// ScheduledWakeSummary keeps full prompt bodies out of operational reports.
type ScheduledWakeSummary struct {
	ID           string `json:"id"`
	Description  string `json:"description"`
	NextFireAtMs int64  `json:"next_fire_at_ms"`
}

func (s *RelaySnapshot) scheduledWakeSummaries() []ScheduledWakeSummary {
	var summaries []ScheduledWakeSummary
	for _, job := range s.ScheduledWakes {
		description := job.Reason
		if job.Cron != "" {
			description = job.Cron + " · " + job.Prompt
		}
		summaries = append(summaries, ScheduledWakeSummary{
			ID: job.ID, Description: shortFirstLine(description, 120), NextFireAtMs: job.NextFireAtMs,
		})
	}
	slices.SortFunc(summaries, func(a, b ScheduledWakeSummary) int {
		if order := cmp.Compare(a.NextFireAtMs, b.NextFireAtMs); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	return summaries
}

// BackgroundCommand is a command the agent left running with nothing waiting
// on it.
//
// Harnesses produce these differently: Hel-hosted terminals that outlive
// their tool card, provider-owned task levels, and Codex exec cards whose
// result carries no exit code. The relay reduces them to this one shape so
// every surface renders them the same way.
type BackgroundCommand struct {
	// Process-local identity. Clients must treat this as opaque and return it
	// unchanged when requesting a stop.
	ID          string `json:"id"`
	StartedAtMs int64  `json:"started_at_ms"`
	Command     string `json:"command"`
	// Whether the current worker can stop this task without ending its turn.
	CanStop bool `json:"can_stop"`
}

const backgroundCommandAntigravityPrefix = "antigravity:"

// BackgroundCommandMonitorCount counts worker-owned monitors in the relay inventory.
func BackgroundCommandMonitorCount(commands []BackgroundCommand) int {
	n := 0
	for _, command := range commands {
		if strings.HasPrefix(command.ID, "monitor:") {
			n++
		}
	}
	return n
}

// BackgroundCommandAntigravity is an Antigravity native task, which the
// worker cannot stop.
func BackgroundCommandAntigravity(id string, startedAtMs int64, command string) BackgroundCommand {
	return BackgroundCommand{
		ID:          backgroundCommandAntigravityPrefix + id,
		StartedAtMs: startedAtMs,
		Command:     command,
		CanStop:     false,
	}
}

// BackgroundCommandOldestAntigravityTaskStart is the oldest start among
// Antigravity native tasks. The existing relay inventory distinguishes
// native tasks from hosted terminals by ID, including in snapshots from
// older tracking workers.
func BackgroundCommandOldestAntigravityTaskStart(commands []BackgroundCommand) *int64 {
	var oldest *int64
	for _, command := range commands {
		if !strings.HasPrefix(command.ID, backgroundCommandAntigravityPrefix) {
			continue
		}
		if oldest == nil || command.StartedAtMs < *oldest {
			startedAtMs := command.StartedAtMs
			oldest = &startedAtMs
		}
	}
	return oldest
}

// BackgroundTaskStopTarget is the process owner behind one stoppable
// background-command id.
//
// This never crosses the relay wire. The worker resolves the opaque public id
// against its current live state before handing the target to the ACP bridge.
//
//sumtype:decl
type BackgroundTaskStopTarget interface {
	isBackgroundTaskStopTarget()
}

type BackgroundTaskStopTargetNativeAgent struct {
	SessionID string
}

type BackgroundTaskStopTargetHostedTerminal struct {
	TerminalID string
}

type BackgroundTaskStopTargetAirAsyncTask struct {
	SessionID string
	TaskID    string
}

type BackgroundTaskStopTargetUtilMonitor struct {
	TaskID string
}

func (BackgroundTaskStopTargetNativeAgent) isBackgroundTaskStopTarget()    {}
func (BackgroundTaskStopTargetHostedTerminal) isBackgroundTaskStopTarget() {}
func (BackgroundTaskStopTargetAirAsyncTask) isBackgroundTaskStopTarget()   {}
func (BackgroundTaskStopTargetUtilMonitor) isBackgroundTaskStopTarget()    {}

// HarnessTurn is a turn the harness started on its own, with no prompt in
// flight.
//
// Claude Code re-invokes itself when a background task it started finishes.
// The adapter streams that work through ordinary session/update notifications
// and settles it with a usage_update carrying an origin marker, so the relay
// models it as a turn rather than as idle chatter.
type HarnessTurn struct {
	StartedAtMs int64 `json:"started_at_ms"`
	// ParkQuestion: the turn is the harness's side of a park question that
	// has only answered so far.
	ParkQuestion bool `json:"park_question,omitempty"`
}

type UserShellStatus string

const (
	UserShellStatusExited      UserShellStatus = "exited"
	UserShellStatusSignaled    UserShellStatus = "signaled"
	UserShellStatusTimedOut    UserShellStatus = "timed_out"
	UserShellStatusCancelled   UserShellStatus = "cancelled"
	UserShellStatusInterrupted UserShellStatus = "interrupted"
	UserShellStatusFailed      UserShellStatus = "failed"
)

// UnmarshalJSON accepts only the snake_case variants, as serde does.
func (s *UserShellStatus) UnmarshalJSON(data []byte) error {
	status, err := relayDecodeVariantName(data, UserShellStatusExited, UserShellStatusSignaled,
		UserShellStatusTimedOut, UserShellStatusCancelled, UserShellStatusInterrupted, UserShellStatusFailed)
	if err == nil {
		*s = status
	}
	return err
}

// UserShellResult refuses unknown fields.
type UserShellResult struct {
	Command         string          `json:"command"`
	Stdout          string          `json:"stdout"`
	Stderr          string          `json:"stderr"`
	StdoutTruncated bool            `json:"stdout_truncated"`
	StderrTruncated bool            `json:"stderr_truncated"`
	ExitCode        *int32          `json:"exit_code,omitempty"`
	Signal          *string         `json:"signal,omitempty"`
	DurationMs      uint64          `json:"duration_ms"`
	Status          UserShellStatus `json:"status"`
	Error           *string         `json:"error,omitempty"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does,
// and requires the fields serde requires.
func (r *UserShellResult) UnmarshalJSON(data []byte) error {
	type plain UserShellResult
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[UserShellResult](), "command", "stdout", "stderr", "duration_ms", "status"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(r))
}

func (r UserShellResult) PromptContext() string {
	escaped := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace
	var result strings.Builder
	fmt.Fprintf(&result, "status: %s\nduration_ms: %d", r.Status, r.DurationMs)
	if r.ExitCode != nil {
		fmt.Fprintf(&result, "\nexit_code: %d", *r.ExitCode)
	}
	if r.Signal != nil {
		fmt.Fprintf(&result, "\nsignal: %s", escaped(*r.Signal))
	}
	if r.Error != nil {
		fmt.Fprintf(&result, "\nerror: %s", escaped(*r.Error))
	}
	if r.Stdout != "" {
		fmt.Fprintf(&result, "\nstdout:\n%s", escaped(r.Stdout))
	}
	if r.Stderr != "" {
		fmt.Fprintf(&result, "\nstderr:\n%s", escaped(r.Stderr))
	}
	return fmt.Sprintf(
		"<user_shell_command>\n<command>%s</command>\n<result>%s</result>\n</user_shell_command>",
		escaped(r.Command), result.String(),
	)
}

type RelayExecutionState string

const (
	RelayExecutionStateIdle    RelayExecutionState = "idle"
	RelayExecutionStateRunning RelayExecutionState = "running"
	RelayExecutionStateClosing RelayExecutionState = "closing"
	RelayExecutionStateClosed  RelayExecutionState = "closed"
)

// UnmarshalJSON accepts only the snake_case variants, as serde does.
func (s *RelayExecutionState) UnmarshalJSON(data []byte) error {
	state, err := relayDecodeVariantName(data, RelayExecutionStateIdle, RelayExecutionStateRunning,
		RelayExecutionStateClosing, RelayExecutionStateClosed)
	if err == nil {
		*s = state
	}
	return err
}

// RelayCursor refuses unknown fields.
type RelayCursor struct {
	Ordinal uint64 `json:"ordinal"`
	Digest  string `json:"digest"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does,
// and requires the fields serde requires.
func (c *RelayCursor) UnmarshalJSON(data []byte) error {
	type plain RelayCursor
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[RelayCursor](), "ordinal", "digest"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(c))
}

// InPlaceMoveHold is the durable dispatch hold taken by a same-target
// in-place Move, bound to the relay's store_id. While present, queued
// prompts and config entries are not promoted or claimed.
type InPlaceMoveHold struct {
	ReloadPhase               *InPlaceReloadPhase `json:"reload_phase,omitempty"`
	OperationID               string              `json:"operation_id"`
	CapturedPendingCommandIDs []string            `json:"captured_pending_command_ids"`
	HarnessRestarted          bool                `json:"harness_restarted,omitempty"`
}

// UnmarshalJSON requires the fields serde requires; harness_restarted
// defaults to false.
func (h *InPlaceMoveHold) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[InPlaceMoveHold](), "operation_id", "captured_pending_command_ids"); err != nil {
		return err
	}
	type plain InPlaceMoveHold
	return json.Unmarshal(data, (*plain)(h))
}

// MarshalJSON writes no captured commands as [], as serde writes the Vec.
func (h InPlaceMoveHold) MarshalJSON() ([]byte, error) {
	type plain InPlaceMoveHold
	v := plain(h)
	v.CapturedPendingCommandIDs = relayNonNil(v.CapturedPendingCommandIDs)
	return relayMarshalJSON(v)
}

// RelayOperationalState is the public operational state a worker publishes.
//
// Rust held several fields behind Arc to share them between snapshots; here
// they are plain values. Slices without omitempty must be non-nil to encode
// as [] rather than null.
type RelayOperationalState struct {
	LastReplyItemID      string `json:"last_reply_item_id,omitempty"`
	LastReplyItemOrdinal uint64 `json:"last_reply_item_ordinal,omitempty"`
	LastReplyItemKnown   bool   `json:"last_reply_item_known,omitempty"`

	ReviewOpen              bool                 `json:"review_open,omitempty"`
	RecordedHandbacks       []SubagentHandback   `json:"recorded_handbacks,omitempty"`
	LocallyReportedFinishes []LocalFinishReceipt `json:"locally_reported_finishes,omitempty"`

	InPlaceMoveHold *InPlaceMoveHold `json:"in_place_move_hold,omitempty"`
	Assessment      *TurnAssessment  `json:"assessment,omitempty"`
	OpenRequest     *OpenRequest     `json:"open_request,omitempty"`
	// Always serialized (Rust Arc<NotificationStack> with serde default).
	NotificationStack        NotificationStack `json:"notification_stack"`
	NotificationsReadThrough uint64            `json:"notifications_read_through"`
	// Retained for checkpoint export; attention reads OpenRequest.
	PersonInputThrough uint64 `json:"person_input_through"`
	// Whether the agent keeps the session from being parked; nil when the
	// session never had a turn. Meaningful from RelayIdleParkProtocol on.
	ParkInquiry *ParkInquiry `json:"park_inquiry,omitempty"`
	// Whether the latest finished turn's work processes are still alive.
	WorkLiveness *WorkLiveness `json:"work_liveness,omitempty"`
	// Keys of mailbox events the worker accepted but has not yet handed to the
	// agent: pending ones and those leased to a hook. The full delivered-key
	// map stays in the snapshot; this list is short.
	UndeliveredMailboxEventKeys []string `json:"undelivered_mailbox_event_keys,omitempty"`
	// Delivered child finish report keys the worker pins until the daemon
	// settles them; see RelaySnapshot.PinnedFinishedKeys. The daemon answers
	// with RelayRequestRetireFinishedKeys.
	HasPinnedFinishedKeys bool            `json:"has_pinned_finished_keys,omitempty"`
	AssessmentContext     *ContextHistory `json:"assessment_context,omitempty"`
	// The latest prompt's completion identity; see TurnCompletion.
	TurnCompletion *TurnCompletion   `json:"turn_completion,omitempty"`
	Continuation   ContinuationState `json:"continuation"`
	// Negotiated connection protocol, supplied by the controller after hello.
	RelayProtocolVersion    *uint32            `json:"relay_protocol_version,omitempty"`
	NativeAgents            []NativeAgent      `json:"native_agents,omitempty"`
	Steering                *SteeringOperation `json:"steering,omitempty"`
	CancellingPromptID      *string            `json:"cancelling_prompt_id,omitempty"`
	ClearContext            bool               `json:"clear_context"`
	ClearContextStartedAtMs *int64             `json:"clear_context_started_at_ms,omitempty"`
	NativeAgentCount        int                `json:"native_agent_count"`
	// Process-local inference; a restarted worker must forget it.
	ExpectedContinuation *int64 `json:"expected_continuation,omitempty"`
	// Process-local Jev inference, never recovered as proof of idle.
	InferredIdleSinceMs *int64 `json:"inferred_idle_since_ms,omitempty"`
	// Whether a settled background task means a harness turn is about to
	// open, decided on the worker's clock and published only while it holds.
	// See ActivityFacts.TurnImminent.
	TurnImminent bool `json:"turn_imminent,omitempty"`
	// Retired: older workers publish the settle time, on their own clock and
	// with no end, instead of TurnImminent. Only RelayClient reads it, to
	// answer TurnImminent for them.
	TaskSettledAtMs *int64 `json:"task_settled_at_ms,omitempty"`
	// Process-local Jev judgment of the leftover background processes.
	// See ActivityFacts.BackgroundNeeded.
	BackgroundNeeded       *bool          `json:"background_needed,omitempty"`
	Goal                   GoalState      `json:"goal"`
	CapacityRetry          *CapacityRetry `json:"capacity_retry,omitempty"`
	RetryAssessmentPending bool           `json:"retry_assessment_pending"`
	// Retired at protocol 70: workers no longer set it, and no reader asks
	// it. It stays so that an older daemon still decodes the snapshot.
	AuthenticationRetryWaiting *string `json:"authentication_retry_waiting,omitempty"`
	// The Jev rate limit still in force for this worker, if any.
	JevRateLimit *RateLimitKind `json:"jev_rate_limit,omitempty"`
	// Worker-published: the access-token hash of the failed turn this
	// worker still owes a retry for. Present while the durable intent holds
	// (the turn failed authentication, nothing newer was accepted or
	// started, nobody withdrew or paused the work), even while a checkpoint
	// or other transient state delays the submit. Absent from older workers.
	AuthenticationRetryIntent *string `json:"authentication_retry_intent,omitempty"`
	// Identity observed in the session's credential store. Claude and Codex
	// ChatGPT (since protocol 138) report access-token hashes, others file hashes.
	HeldLoginFingerprint *string `json:"held_login_fingerprint,omitempty"`
	SessionID            string  `json:"session_id"`
	// Start of the latest turn, retained until its background work settles.
	ActivityTurnStartedAtMs *int64 `json:"activity_turn_started_at_ms,omitempty"`
	// Durable identity of this relay store, replaced by a fresh restore.
	StoreID *string `json:"store_id,omitempty"`
	// Start of the current observed idle period; older workers leave it unknown.
	IdleSinceMs         *int64              `json:"idle_since_ms,omitempty"`
	Execution           RelayExecutionState `json:"execution"`
	LatestOrdinal       uint64              `json:"latest_ordinal"`
	LatestDigest        string              `json:"latest_digest"`
	AcknowledgedThrough uint64              `json:"acknowledged_through"`
	AcknowledgedDigest  string              `json:"acknowledged_digest"`
	// Highest verified checkpoint frontier. Events newer than this remain in
	// the relay journal even after acknowledgement.
	RecoveryFloorOrdinal uint64  `json:"recovery_floor_ordinal"`
	RecoveryFloorDigest  string  `json:"recovery_floor_digest"`
	NativeSessionID      *string `json:"native_session_id"`
	// Whether this native session replaced one that could not be reloaded.
	// Only harnesses whose checkpoints carry no native session files fall
	// back this way, so the transcript is the only surviving context. It
	// stays set for the life of the native session and clears when a normal
	// open records a new native id.
	NativeContinuityLost bool `json:"native_continuity_lost"`
	// The native session the current one replaced because it was never used
	// (RelayObservationSessionOpened.ReplacedUnusedNativeSessionID).
	ReplacedUnusedNativeSessionID *string `json:"replaced_unused_native_session_id,omitempty"`
	// Whether the current worker process has finished opening its ACP
	// session. Older workers omit this field and are treated as ready.
	ACPReady *bool `json:"acp_ready,omitempty"`
	// Where this worker process is in preparing its harness. Older workers
	// omit it; they accept connections only after preparation finishes.
	HarnessPreparation HarnessPreparation `json:"harness_preparation,omitempty"`
	// This process serves recovered state without running a harness.
	CheckpointOnly    bool                         `json:"checkpoint_only"`
	AgentCapabilities *acpschema.AgentCapabilities `json:"agent_capabilities"`
	AgentInfo         *acpschema.Implementation    `json:"agent_info"`
	Runtime           *RuntimeReceipt              `json:"runtime,omitempty"`
	// Older workers do not report the optional ACP steering extension.
	SteeringSupported *bool `json:"steering_supported,omitempty"`
	// When a message to this working session is delivered, as the worker
	// enforces it. Absent from older workers and from harnesses whose
	// delivery the worker has not classified; absence never means tool
	// boundary.
	MailboxDelivery *MailboxDeliveryMode `json:"mailbox_delivery,omitempty"`
	// ReviewTools is whether the running harness was given the `mj-review`
	// tools, which its launch decided. The current review setting can differ.
	// Absent before the launch is prepared and from older workers.
	ReviewTools *bool `json:"review_tools,omitempty"`
	// Actions decided by the worker against its ordered command queue.
	TurnControls         *TurnControls                   `json:"turn_controls,omitempty"`
	ConfigOptions        []acpschema.SessionConfigOption `json:"config_options"`
	Modes                *acpschema.SessionModeState     `json:"modes,omitempty"`
	AvailableCommands    []acpschema.AvailableCommand    `json:"available_commands"`
	Config               map[string]string               `json:"config"`
	ActivePrompt         *ActiveRelayPrompt              `json:"active_prompt"`
	QueuedPrompts        []QueuedRelayPrompt             `json:"queued_prompts"`
	ActiveUserShells     []ActiveUserShell               `json:"active_user_shells,omitempty"`
	ActiveAgentTerminals []ActiveAgentTerminal           `json:"active_agent_terminals,omitempty"`
	CheckpointBarrier    *string                         `json:"checkpoint_barrier"`
	CheckpointReady      *RelayCursor                    `json:"checkpoint_ready"`
	// When anything at all last arrived over ACP. This is the liveness
	// signal — a bridge that has gone quiet — not the step clock: a
	// streaming message refreshes it many times a second.
	LastACPActivityAtMs *int64 `json:"last_acp_activity_at_ms,omitempty"`
	// When the step the agent is on began, in epoch milliseconds, while a
	// step is in flight. A worker too old to report it leaves this empty and
	// the step clock falls back to the turn it belongs to.
	CurrentStepStartedAtMs *int64 `json:"current_step_started_at_ms,omitempty"`
	// When the newest tool call still reporting pending or in-progress
	// started its current status. Unlike the general step clock, this is
	// positive evidence of foreground work even when the harness exposes no
	// turn boundary of its own.
	//
	// Kept for a daemon too old to read ToolsInFlight, and derived from
	// it; new code reads ToolsInFlight, which also carries the age of the
	// oldest call, which is what bounds a turn.
	ForegroundToolStartedAtMs *int64 `json:"foreground_tool_started_at_ms,omitempty"`
	// Every tool call the agent has open, oldest first. A harness that marks
	// no turn of its own is visible only this way, and a turn blocked in a
	// long tool call is proved to be working by it.
	ToolsInFlight []InFlightToolCall `json:"tools_in_flight,omitempty"`
	// The worker's own answer to what this session is doing.
	//
	// Published so no consumer re-derives one. A daemon reading an older
	// worker that does not send it classifies Facts with the same
	// function the worker used, so the answer is identical either way;
	// there is no second implementation.
	// The zero value (empty Kind) when absent.
	Activity ActivityState `json:"activity,omitzero"`
	// The turn the harness started on its own, while it is open.
	HarnessTurn *HarnessTurn `json:"harness_turn,omitempty"`
	// Ordinal of the newest harness_turn_started event, whether or not that
	// turn is still open. It only moves forward, so a checkpoint can compare
	// it against the cursor it captured.
	LastHarnessTurnStartedOrdinal *uint64 `json:"last_harness_turn_started_ordinal,omitempty"`
	// Commands the agent left running while nothing waits on them, oldest
	// first. Live operational state, like ActiveAgentTerminals: it is
	// derived from what the relay can see now, not from the journal.
	BackgroundCommands []BackgroundCommand `json:"background_commands,omitempty"`
	// Schedules are visible intent. Only their accepted mailbox events are work.
	ScheduledWakes []ScheduledWakeSummary `json:"scheduled_wakes,omitempty"`
	// Whether this worker's provider task inventory is synchronized. Kimi
	// and Antigravity workers report it when they support native task
	// tracking.
	BackgroundWorkKnown *bool `json:"background_work_known,omitempty"`
}

// UnmarshalJSON decodes HarnessPreparation through its variant table.
func (s *RelayOperationalState) UnmarshalJSON(data []byte) error {
	type plain RelayOperationalState
	aux := struct {
		*plain
		HarnessPreparation json.RawMessage `json:"harness_preparation"`
	}{plain: (*plain)(s)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	s.HarnessPreparation = nil
	if len(aux.HarnessPreparation) > 0 && string(aux.HarnessPreparation) != "null" {
		preparation, err := unmarshalHarnessPreparationJSON(aux.HarnessPreparation)
		if err != nil {
			return err
		}
		s.HarnessPreparation = preparation
	}
	return nil
}

// RetainedEventOrdinal interprets the worker-owned journal boundary using its
// negotiated policy. Older workers collected only through both ACK and
// recovery floor.
func (s *RelayOperationalState) RetainedEventOrdinal() uint64 {
	protocol := RelayProtocolVersion
	if s.RelayProtocolVersion != nil {
		protocol = *s.RelayProtocolVersion
	}
	return retainedEventOrdinal(protocol, s.AcknowledgedThrough, s.RecoveryFloorOrdinal)
}

// ReviewProtocol reports whether the worker can capture committed changes.
func (s *RelayOperationalState) ReviewProtocol() (uint32, bool) {
	if s.RelayProtocolVersion == nil {
		return 0, false
	}
	version := *s.RelayProtocolVersion
	return version, version >= RelayPushReviewProtocol
}

func (s *RelayOperationalState) SupportsLastReplyItem() bool {
	return s.RelayProtocolVersion != nil && *s.RelayProtocolVersion >= RelayLastReplyIDProtocol
}

func (s *RelaySnapshot) resetLastReplyItem() {
	s.LastReplyItemID = ""
	s.LastReplyItemOrdinal = 0
	s.LastReplyItemKnown = true
	s.closeUnnamedReplyEscape()
}

func (s *RelayOperationalState) SupportsNotificationStack() bool {
	return s.RelayProtocolVersion != nil && *s.RelayProtocolVersion >= RelayNotificationStackProtocol
}

// SupportsOpenRequest reports whether this worker owns a persistent open
// request.
func (s *RelayOperationalState) SupportsOpenRequest() bool {
	return s.RelayProtocolVersion != nil && *s.RelayProtocolVersion >= RelayOpenRequestProtocol
}

// QuestionMessage is the original question target, with compatibility for
// pre-64 workers.
func (s *RelayOperationalState) QuestionMessage() (string, bool) {
	if s.SupportsOpenRequest() {
		if s.OpenRequest != nil && s.OpenRequest.QuestionMessage != nil {
			return *s.OpenRequest.QuestionMessage, true
		}
		return "", false
	}
	if s.Assessment != nil && s.Assessment.InferredQuestion() != nil && s.Assessment.QuestionMessage != nil {
		return *s.Assessment.QuestionMessage, true
	}
	return "", false
}

// ShareUnchangedFields reuses unchanged payloads after decoding a new worker
// response.
func (s *RelayOperationalState) ShareUnchangedFields(previous *RelayOperationalState) {
	if reflect.DeepEqual(s.Assessment, previous.Assessment) {
		s.Assessment = previous.Assessment
	}
	if reflect.DeepEqual(s.AssessmentContext, previous.AssessmentContext) {
		s.AssessmentContext = previous.AssessmentContext
	}
	if reflect.DeepEqual(s.AvailableCommands, previous.AvailableCommands) {
		s.AvailableCommands = previous.AvailableCommands
	}
	if reflect.DeepEqual(s.ConfigOptions, previous.ConfigOptions) {
		s.ConfigOptions = previous.ConfigOptions
	}
}

// AcceptsPromptImages: missing initialization advertises no support for
// image prompts.
func (s *RelayOperationalState) AcceptsPromptImages() bool {
	return s.AgentCapabilities != nil && s.AgentCapabilities.PromptCapabilities != nil &&
		s.AgentCapabilities.PromptCapabilities.Image != nil && *s.AgentCapabilities.PromptCapabilities.Image
}

// PublishesInterruptTargets reports whether the worker publishes exact
// interrupt targets (RelayCancelTurnTargetProtocol). Rust's doc comment here
// repeats the protocol-17 note of SupportsTargetedTurnControl.
func (s *RelayOperationalState) PublishesInterruptTargets() bool {
	return s.RelayProtocolVersion != nil && *s.RelayProtocolVersion >= RelayCancelTurnTargetProtocol
}

// SupportsTargetedTurnControl: targeted turn control was introduced with
// relay protocol 17.
func (s *RelayOperationalState) SupportsTargetedTurnControl() bool {
	return s.RelayProtocolVersion != nil &&
		*s.RelayProtocolVersion >= RelayCommandMinimumProtocol(RelayCommandCancelTurnFor{})
}

// NativeSessionIsReady reports whether this worker has a usable native ACP
// session.
//
// Workers predating acp_ready are treated as ready for compatibility; a
// current worker that explicitly reports not ready is authoritative.
func (s *RelayOperationalState) NativeSessionIsReady() bool {
	return !s.CheckpointOnly && s.Execution != RelayExecutionStateClosed && s.NativeSessionID != nil &&
		(s.ACPReady == nil || *s.ACPReady)
}

// Facts is everything that bears on whether this session is working, in the
// shape the activity module decides with.
//
// This is the only translation from a relay snapshot into an activity
// decision. Every predicate below goes through it, so none of them can read a
// different subset of the facts than another.
func (s *RelayOperationalState) Facts() ActivityFacts {
	promptStartedAtMs := s.ClearContextStartedAtMs
	if s.ActivePrompt != nil {
		promptStartedAtMs = &s.ActivePrompt.StartedAtMs
	}
	var harnessTurnStartedAtMs *int64
	if s.HarnessTurn != nil {
		harnessTurnStartedAtMs = &s.HarnessTurn.StartedAtMs
	}
	toolsInFlight := slices.Clone(s.ToolsInFlight)
	if len(s.ToolsInFlight) == 0 {
		toolsInFlight = []InFlightToolCall{}
		startedAtMs := s.ForegroundToolStartedAtMs
		// A step in flight under a running turn is foreground work even
		// when the harness has named no tool call for it. It has always
		// counted as such; naming it here keeps that in one place.
		if startedAtMs == nil && s.Execution == RelayExecutionStateRunning &&
			s.CurrentStepStartedAtMs != nil && *s.CurrentStepStartedAtMs >= 0 {
			startedAtMs = s.CurrentStepStartedAtMs
		}
		// A worker too old to list its open tool calls still reports the
		// newest one's start, and that is enough to know a tool is running.
		// Reading only the list would quietly lose the fact and call a
		// working session idle.
		if startedAtMs != nil {
			toolsInFlight = append(toolsInFlight, InFlightToolCall{
				Status:      acpschema.ToolCallStatusInProgress,
				StartedAtMs: *startedAtMs,
			})
		}
	}
	var backgroundStartedAtMs *int64
	earliest := func(startedAtMs int64) {
		if backgroundStartedAtMs == nil || startedAtMs < *backgroundStartedAtMs {
			backgroundStartedAtMs = &startedAtMs
		}
	}
	for _, command := range s.BackgroundCommands {
		earliest(command.StartedAtMs)
	}
	for _, shell := range s.ActiveUserShells {
		if shell.StartedAtMs != nil {
			earliest(*shell.StartedAtMs)
		}
	}
	return ActivityFacts{
		Execution:              s.Execution,
		PromptStartedAtMs:      promptStartedAtMs,
		HarnessTurnStartedAtMs: harnessTurnStartedAtMs,
		TurnStartedAtMs:        s.ActivityTurnStartedAtMs,
		QueuedCommands:         SteeringOperationQueuedWorkCount(s.Steering, QueuedRelayPromptIDs(s.QueuedPrompts)),
		SteeringSettling:       s.Steering != nil && s.Steering.IsSettling(),
		ToolsInFlight:          toolsInFlight,
		BackgroundStartedAtMs:  backgroundStartedAtMs,
		BackgroundCommands:     len(s.BackgroundCommands) + s.NativeAgentCount,
		AntigravityTaskStartedAtMs: BackgroundCommandOldestAntigravityTaskStart(
			s.BackgroundCommands),
		ExpectedContinuation:   s.ExpectedContinuation,
		InferredIdleSinceMs:    s.InferredIdleSinceMs,
		ActiveUserShells:       len(s.ActiveUserShells),
		ActiveAgentTerminals:   len(s.ActiveAgentTerminals),
		GoalActive:             s.Goal.Active(),
		GoalRunning:            s.Goal.Running(),
		GoalPendingResume:      s.Goal.PendingResume != nil,
		GoalDecision:           s.Goal.Decision != nil,
		GoalSynchronized:       s.Goal.Synchronized(),
		BackgroundWorkKnown:    s.BackgroundWorkKnown,
		AcpReady:               s.ACPReady,
		CheckpointOnly:         s.CheckpointOnly,
		CheckpointBarrier:      s.CheckpointBarrier != nil,
		CapacityRetryArmed:     s.CapacityRetry.Armed(),
		LastAcpActivityAtMs:    s.LastACPActivityAtMs,
		CurrentStepStartedAtMs: s.CurrentStepStartedAtMs,
		TurnImminent:           s.TurnImminent,
		BackgroundNeeded:       s.BackgroundNeeded,
		IdleSinceMs:            s.IdleSinceMs,
	}
}

// ActivityState is what this session is doing. Older workers can publish an
// inferred idle state even while their authoritative native inventory
// reports a task, so a reported task takes the classification of the same
// facts. The daemon's quota check, published over the worker's state, still
// shows.
func (s *RelayOperationalState) ActivityState() ActivityState {
	if s.Activity.Kind != "" &&
		(s.Activity.Kind == ActivityStateCheckingQuota ||
			BackgroundCommandOldestAntigravityTaskStart(s.BackgroundCommands) == nil) {
		return s.Activity
	}
	facts := s.Facts()
	return Classify(&facts)
}

// IsComputing reports whether the worker's work can make progress while the
// foreground waits for input.
func (s *RelayOperationalState) IsComputing(waitingForInput bool) bool {
	state := s.ActivityState()
	return state.IsComputing(waitingForInput, len(s.BackgroundCommands) > 0 || len(s.ActiveUserShells) > 0)
}

// HasRunningTurnOrRetry reports whether a turn is open or a retry is armed.
func (s *RelayOperationalState) HasRunningTurnOrRetry() bool {
	_, running := s.RunningTurnOrRetry()
	return running
}

// RunningTurnOrRetry is the first fact that makes a turn or a retry of one
// count as running.
func (s *RelayOperationalState) RunningTurnOrRetry() (string, bool) {
	for _, check := range []struct {
		fired bool
		name  string
	}{
		{s.ActivePrompt != nil, "a prompt is active"},
		{s.HarnessTurn != nil, "the harness is in a turn"},
		{s.Goal.Running(), "a goal is running"},
		{s.CapacityRetry.Armed(), "a capacity retry is armed"},
		{s.Continuation.QuotaRecovery.Armed(), "a quota recovery is armed"},
	} {
		if check.fired {
			return check.name, true
		}
	}
	return "", false
}

// IsQuiet reports whether nothing the worker owns would be destroyed by
// killing it now.
//
// Stopping a worker tears down the ACP bridge with it, so any operation that
// replaces a worker in place has to wait for this. A held checkpoint barrier
// is itself a reason to wait; HasWorkInFlight is the same predicate without
// it, for a caller that holds the barrier and is asking whether anything else
// is running.
func (s *RelayOperationalState) IsQuiet() bool {
	facts := s.Facts()
	return IsQuiet(&facts)
}

// HasWorkInFlight reports whether the session still owns foreground or
// background work.
func (s *RelayOperationalState) HasWorkInFlight() bool {
	facts := s.Facts()
	return HasWorkInFlight(&facts)
}

// SafeToReplace reports whether a controller may replace this worker without
// losing work.
func (s *RelayOperationalState) SafeToReplace(harness HarnessKind) bool {
	return s.SafeToReplaceFor(harness, WorkerReplacementOther)
}

// SafeToReplaceFor reports whether IdleFor finds the session idle for this
// replacement.
func (s *RelayOperationalState) SafeToReplaceFor(harness HarnessKind, replacement WorkerReplacement) bool {
	context := NewIdleContext(harness, replacement)
	return s.IdleFor(&context).IsIdle()
}

// IdleFor is the idle verdict for this snapshot. This
// is the only place the snapshot's terminal-preparation-failure state enters
// the verdict, so context.PreparationFailed is set here, not by callers.
func (s *RelayOperationalState) IdleFor(context *IdleContext) IdleVerdict {
	adjusted := *context
	adjusted.PreparationFailed = s.HarnessPreparationFailed()
	monitors := BackgroundCommandMonitorCount(s.BackgroundCommands)
	adjusted.ActiveMonitors = max(adjusted.ActiveMonitors, monitors)
	facts := s.Facts()
	adjusted.nativeAgents = s.NativeAgentCount
	// Activity counts native agents and monitors in the total. IdleFor gives
	// each its own blocker, independent of the judgment on leftover commands.
	facts.BackgroundCommands = len(s.BackgroundCommands) - monitors
	if adjusted.Suspend {
		adjusted.reviewOpen = s.ReviewOpen
		// Suspend must still protect accepted work in a closed projection.
		if facts.Execution == RelayExecutionStateClosed {
			facts.Execution = RelayExecutionStateIdle
		}
		facts.QueuedCommands = max(facts.QueuedCommands, len(s.QueuedPrompts))
		switch {
		case s.ClearContextStartedAtMs != nil:
			adjusted.suspendTurn = "a context clear is in progress"
		case facts.SteeringSettling:
			adjusted.suspendTurn = "steering is settling"
		// A login recovery Move carries the owed authentication retry to the
		// destination login, so only it may proceed past the intent.
		case s.AuthenticationRetryIntent != nil && adjusted.movePurpose != MovePurposeLoginRecovery:
			adjusted.suspendTurn = "an authentication retry is waiting"
		case adjusted.movePurpose != MovePurposeQuotaRetry && s.Continuation.QuotaRecovery.Armed():
			adjusted.suspendTurn = "a quota recovery is armed"
		}
	}
	return IdleFor(&facts, &adjusted)
}

// DashboardIdle combines worker quiescence with the activity interpretation,
// as the person sees the session.
func (s *RelayOperationalState) DashboardIdle(harness HarnessKind) DashboardIdleResult {
	s = s.WithoutParkQuestion()
	if s == nil || s.HarnessPreparationFailed() || s.CheckpointOnly || s.Execution == RelayExecutionStateClosed || s.Execution == RelayExecutionStateClosing || (s.ACPReady != nil && !*s.ACPReady) {
		return DashboardIdleResult{State: DashboardIdleUnknown}
	}
	ctx := NewDashboardIdleContext(harness)
	verdict := s.IdleFor(&ctx)
	facts := s.Facts()
	activity := s.ActivityState()
	pending := s.Assessment != nil && s.Assessment.Status == StatusPending
	result := DashboardIdleResult{Blockers: verdict.Reasons()}
	if verdict.IsIdle() && activity.IsIdle() && !pending {
		result.State = DashboardIdleIdle
		return result
	}
	knownWork := verdict.hasKnownWork()
	if !knownWork && activity.IsIdle() && !pending {
		result.State = DashboardIdleUnknown
		return result
	}
	result.State = DashboardIdleBusy
	result.AgentBusy = true
	if pending {
		result.Blockers = append(result.Blockers, "assessment pending")
	}
	if !activity.IsIdle() && verdict.IsIdle() {
		reason := string(activity.Kind)
		if activity.Kind == ActivityStateExpecting {
			reason = "expecting continuation"
		} else if activity.Kind == ActivityStateGoal {
			reason = "goal active"
		}
		result.Blockers = append(result.Blockers, reason)
	}
	if (!knownWork && activity.IsIdle() && pending) || facts.ActiveUserShells > 0 {
		noShell := facts
		noShell.ActiveUserShells = 0
		withoutShell := *s
		withoutShell.ActiveUserShells = nil
		shellFreeActivity := Classify(&noShell)
		if noShell.ExpectedContinuation == nil && !noShell.GoalActive && (activity.IsIdle() || activity.Kind == ActivityStateBackground) && !withoutShell.IdleFor(&ctx).hasKnownWork() && shellFreeActivity.IsIdle() {
			result.AgentBusy = false
		}
	}
	return result
}

// SafeToMove is Move's purpose-specific interruption decision.
func (s *RelayOperationalState) SafeToMove(harness HarnessKind, purpose MovePurpose) bool {
	return s.SafeToMoveIn(NewMoveIdleContext(harness, purpose))
}

// SafeToMoveIn includes any additional admissions held by the worker.
func (s *RelayOperationalState) SafeToMoveIn(ctx IdleContext) bool {
	switch ctx.movePurpose {
	case MovePurposeManual:
	case MovePurposeQuotaRetry, MovePurposeLoginRecovery:
		if s.Execution == RelayExecutionStateClosed || s.CheckpointOnly || s.HarnessPreparationFailed() || (s.Steering != nil && s.Steering.HoldsQueue()) {
			return false
		}
	default:
		return false
	}
	return s.IdleFor(&ctx).IsIdle()
}

// QuotaMoveWorkInFlight decides when to retry the same quota assessment.
// Only observable work can finish. A foreign barrier or unknown provider
// inventory still fails admission, but is not a job to wait for.
func (s *RelayOperationalState) QuotaMoveWorkInFlight() bool {
	return s.MoveWorkInFlight(MovePurposeQuotaRetry)
}

// MoveWorkInFlight is QuotaMoveWorkInFlight for an automatic Move of either
// purpose: the work a login recovery Move carries (the owed authentication
// retry) is not work it waits for.
func (s *RelayOperationalState) MoveWorkInFlight(purpose MovePurpose) bool {
	if !s.NativeSessionIsReady() || s.HarnessPreparationFailed() {
		return false
	}
	// The harness only adds inventory checks, which cannot signal completion.
	ctx := NewMoveIdleContext("", purpose)
	ctx.IgnoreCheckpointBarrier = true
	return s.IdleFor(&ctx).hasKnownWork()
}

// HarnessPreparationFailed: terminal startup failure; this worker cannot
// retry preparation in place. Only an older worker, still serving after the
// failure, reports it.
func (s *RelayOperationalState) HarnessPreparationFailed() bool {
	_, failed := s.HarnessPreparation.(HarnessPreparationFailed)
	return failed
}

// Quiet is why the session is or is not quiet right now, for a log line.
func (s *RelayOperationalState) Quiet() Quiet {
	facts := s.Facts()
	return QuietOf(&facts)
}

// SafeForCheckpoint reports whether a routine checkpoint may admit a barrier
// without risking provider-owned goal or background work. Unknown native
// state fails closed.
func (s *RelayOperationalState) SafeForCheckpoint(harness HarnessKind) bool {
	_, blocked := s.CheckpointBackgroundBlocker(harness)
	return !blocked
}

// CheckpointBackgroundBlocker is the same provider-owned work prerequisite
// used by checkpoint admission.
func (s *RelayOperationalState) CheckpointBackgroundBlocker(harness HarnessKind) (string, bool) {
	facts := s.Facts()
	return CheckpointBlocker(&facts, harness)
}

// RoutineCheckpointWait is whether a routine checkpoint may start now
// (nil), or why it has to wait. See the activity module's
// RoutineCheckpointWait.
func (s *RelayOperationalState) RoutineCheckpointWait(harness HarnessKind) CheckpointWait {
	facts := s.Facts()
	return RoutineCheckpointWait(&facts, harness)
}

// On-disk record format for a relay event.
//   - 1 (chained): folds previous_digest into the digest, forming a hash
//     chain. This is the legacy format; a record with no format key on disk is
//     read as v1.
//   - 2 (self-describing): carries no previous_digest; the digest depends
//     only on the record's own content, so a corrupt record cannot invalidate
//     its neighbours.
const (
	RelayEventFormatV1 uint8 = 1
	RelayEventFormatV2 uint8 = 2
)

func defaultRelayEventFormat() uint8 { return RelayEventFormatV1 }

func isRelayEventFormatV1(format uint8) bool { return format == RelayEventFormatV1 }

type RelayEvent struct {
	// Record format. Skipped on the wire when v1 so existing v1 journals
	// round-trip byte-for-byte and old records (no format key) read as v1.
	Format  uint8  `json:"format"`
	Ordinal uint64 `json:"ordinal"`
	// Predecessor digest, forming the v1 chain. Absent (empty) for v2 records.
	PreviousDigest string           `json:"previous_digest,omitempty"`
	Digest         string           `json:"digest"`
	RecordedAtMs   int64            `json:"recorded_at_ms"`
	CommandID      *string          `json:"command_id,omitempty"`
	Observation    RelayObservation `json:"observation"`
	// observationJSON is the observation exactly as it was read, set only by
	// UnmarshalJSON. The digest covers the bytes the writer encoded, and
	// decoding then encoding again need not reproduce them: acp-go reads a
	// float as serde_json without float_roundtrip does, which can land one
	// ULP away from the value whose shortest form was written. The read
	// bytes stay the record's identity, so verification and every further
	// hop use them rather than a re-encoding.
	observationJSON json.RawMessage
}

// MarshalJSON omits format for v1 records and writes a decoded observation's
// original bytes while they still describe Observation.
func (e RelayEvent) MarshalJSON() ([]byte, error) {
	var format *uint8
	if !isRelayEventFormatV1(e.Format) {
		format = &e.Format
	}
	observation, err := e.observationEncoding()
	if err != nil {
		return nil, err
	}
	return relayMarshalJSON(struct {
		Format         *uint8          `json:"format,omitempty"`
		Ordinal        uint64          `json:"ordinal"`
		PreviousDigest string          `json:"previous_digest,omitempty"`
		Digest         string          `json:"digest"`
		RecordedAtMs   int64           `json:"recorded_at_ms"`
		CommandID      *string         `json:"command_id,omitempty"`
		Observation    json.RawMessage `json:"observation"`
	}{format, e.Ordinal, e.PreviousDigest, e.Digest, e.RecordedAtMs, e.CommandID, observation})
}

// observationEncoding is the observation's JSON: the bytes it was read from
// when they still describe Observation, and its fresh encoding otherwise.
func (e *RelayEvent) observationEncoding() (json.RawMessage, error) {
	encoded, err := relayMarshalJSON(e.Observation)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(encoded, e.observationJSON) {
		return encoded, nil
	}
	if read := e.readObservationJSON(); read != nil {
		return read, nil
	}
	return encoded, nil
}

// readObservationJSON is the bytes Observation was read from, or nil when
// there are none or Observation has been replaced since: they must decode to
// the value every reader uses, so a changed body never borrows the old
// bytes' digest.
func (e *RelayEvent) readObservationJSON() json.RawMessage {
	if e.observationJSON == nil {
		return nil
	}
	read, err := unmarshalRelayObservationJSON(e.observationJSON)
	if err != nil || !ValueEqual(read, e.Observation) {
		return nil
	}
	return e.observationJSON
}

// UnmarshalJSON reads a missing format as v1 and decodes the observation
// through its variant table.
func (e *RelayEvent) UnmarshalJSON(data []byte) error {
	type plain RelayEvent
	aux := struct {
		*plain
		Format      *uint8          `json:"format"`
		Observation json.RawMessage `json:"observation"`
	}{plain: (*plain)(e)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	e.Format = defaultRelayEventFormat()
	if aux.Format != nil {
		e.Format = *aux.Format
	}
	observation, err := unmarshalRelayObservationJSON(aux.Observation)
	if err != nil {
		return err
	}
	e.Observation = observation
	e.observationJSON = bytes.Clone(aux.Observation) // it outlives data
	return nil
}

type MailboxHookLeaseReturnReason string

const (
	MailboxHookLeaseReturnReasonTimeout       MailboxHookLeaseReturnReason = "timeout"
	MailboxHookLeaseReturnReasonWorkerRestart MailboxHookLeaseReturnReason = "worker_restart"
	MailboxHookLeaseReturnReasonTurnEnded     MailboxHookLeaseReturnReason = "turn_ended"
)

// MailboxHookLease refuses unknown fields.
type MailboxHookLease struct {
	LeaseID     string         `json:"lease_id"`
	Events      []MailboxEvent `json:"events"`
	HookEvent   string         `json:"hook_event"`
	ExpiresAtMs int64          `json:"expires_at_ms"`
	// A queued user prompt delivered as context at this tool boundary.
	// The queue remains the authoritative source for the prompt text.
	Steering *MailboxHookSteering `json:"steering,omitempty"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does,
// and requires the fields serde requires.
func (l *MailboxHookLease) UnmarshalJSON(data []byte) error {
	type plain MailboxHookLease
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[MailboxHookLease](), "lease_id", "events", "hook_event", "expires_at_ms"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(l))
}

// MailboxHookSteering refuses unknown fields.
type MailboxHookSteering struct {
	CommandID      string `json:"command_id"`
	ActivePromptID string `json:"active_prompt_id"`
	QueuedPromptID string `json:"queued_prompt_id"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does,
// and requires the fields serde requires.
func (s *MailboxHookSteering) UnmarshalJSON(data []byte) error {
	type plain MailboxHookSteering
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[MailboxHookSteering](), "command_id", "active_prompt_id", "queued_prompt_id"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(s))
}

// serializeInitializedCapabilities: protocol 71 peers hash the
// pre-systemPrompt AgentInitialized wire shape. Negotiation uses the original
// capabilities; only this journal view omits it.
func serializeInitializedCapabilities(capabilities acpschema.AgentCapabilities) ([]byte, error) {
	compatible := capabilities
	if capabilities.SessionCapabilities != nil {
		session := *capabilities.SessionCapabilities
		session.SystemPrompt = nil
		compatible.SessionCapabilities = &session
	}
	return relayMarshalJSON(compatible)
}

// MarshalJSONTo writes the capabilities without session_capabilities.system_prompt.
func (v RelayObservationAgentInitialized) MarshalJSONTo(enc *jsontext.Encoder) error {
	capabilities, err := serializeInitializedCapabilities(v.Capabilities)
	if err != nil {
		return err
	}
	return relayWriteAdjacent(enc, "type", "data", "agent_initialized", struct {
		ProtocolVersion acpschema.ProtocolVersion `json:"protocol_version"`
		Capabilities    json.RawMessage           `json:"capabilities"`
		AgentInfo       *acpschema.Implementation `json:"agent_info"`
		Runtime         *RuntimeIdentity          `json:"runtime,omitempty"`
	}{v.ProtocolVersion, capabilities, v.AgentInfo, v.Runtime})
}

type ClaimedSteeringPrompt struct {
	// Runtime-only store location; never sent or persisted.
	AttachmentRoot  *string                  `json:"-"`
	QueuedCommandID string                   `json:"queued_command_id"`
	Prompt          []acpschema.ContentBlock `json:"prompt"`
}

type ClaimedRelayCommand struct {
	CommandID             string                   `json:"command_id"`
	AcceptedOrdinal       uint64                   `json:"accepted_ordinal"`
	Command               RelayCommand             `json:"command"`
	HiddenPromptContext   *string                  `json:"hidden_prompt_context,omitempty"`
	QuotaInterruptedInput []acpschema.ContentBlock `json:"quota_interrupted_input,omitempty"`
	SteeringPrompt        *ClaimedSteeringPrompt   `json:"steering_prompt,omitempty"`
}

// UnmarshalJSON decodes Command through its variant table.
func (c *ClaimedRelayCommand) UnmarshalJSON(data []byte) error {
	type plain ClaimedRelayCommand
	aux := struct {
		*plain
		Command json.RawMessage `json:"command"`
	}{plain: (*plain)(c)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	command, err := unmarshalRelayCommandJSON(aux.Command)
	if err != nil {
		return err
	}
	c.Command = command
	return nil
}

type PendingPromptContext struct {
	Text              string  `json:"text"`
	AttachedCommandID *string `json:"attached_command_id,omitempty"`
}

// PrependPendingPromptContext returns interrupted prompt context ahead of
// context that arrived later.
func PrependPendingPromptContext(pending **PendingPromptContext, context string) {
	if *pending != nil {
		updated := **pending
		updated.Text = context + "\n\n" + updated.Text
		*pending = &updated
		return
	}
	*pending = &PendingPromptContext{Text: context}
}

// UnmarshalJSON requires text, as serde does.
func (c *PendingPromptContext) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[PendingPromptContext](), "text"); err != nil {
		return err
	}
	type plain PendingPromptContext
	return json.Unmarshal(data, (*plain)(c))
}

type PendingUserShellContext struct {
	ShellCommandID    string  `json:"shell_command_id"`
	AcceptedOrdinal   uint64  `json:"accepted_ordinal"`
	Text              string  `json:"text"`
	AttachedCommandID *string `json:"attached_command_id,omitempty"`
}

// UnmarshalJSON requires the fields serde requires.
func (c *PendingUserShellContext) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[PendingUserShellContext](), "shell_command_id", "accepted_ordinal", "text"); err != nil {
		return err
	}
	type plain PendingUserShellContext
	return json.Unmarshal(data, (*plain)(c))
}

type RelayDispatchState string

const (
	RelayDispatchStateQueued      RelayDispatchState = "queued"
	RelayDispatchStatePending     RelayDispatchState = "pending"
	RelayDispatchStateInFlight    RelayDispatchState = "in_flight"
	RelayDispatchStateCompleted   RelayDispatchState = "completed"
	RelayDispatchStateRejected    RelayDispatchState = "rejected"
	RelayDispatchStateInterrupted RelayDispatchState = "interrupted"
)

// UnmarshalJSON accepts only the snake_case variants, as serde does.
func (s *RelayDispatchState) UnmarshalJSON(data []byte) error {
	state, err := relayDecodeVariantName(data, RelayDispatchStateQueued, RelayDispatchStatePending,
		RelayDispatchStateInFlight, RelayDispatchStateCompleted, RelayDispatchStateRejected,
		RelayDispatchStateInterrupted)
	if err == nil {
		*s = state
	}
	return err
}

type RelayDispatchRecord struct {
	Command RelayCommand       `json:"command"`
	State   RelayDispatchState `json:"state"`
	// The wire target of the claim, independent of later catalogue changes.
	// Command retains the original spelling for duplicate detection.
	EnteringPlan bool `json:"entering_plan,omitempty"`
}

// PromptMayHaveReachedAgent reports whether this prompt may already have
// reached the harness, so the native session may hold its history.
func (r *RelayDispatchRecord) PromptMayHaveReachedAgent() bool {
	_, prompt := RelayCommandPromptBlocks(r.Command)
	return prompt && r.State != RelayDispatchStateQueued && r.State != RelayDispatchStatePending
}

// UnmarshalJSON requires command and state and decodes Command
// through its variant table.
func (r *RelayDispatchRecord) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[RelayDispatchRecord](), "command", "state"); err != nil {
		return err
	}
	type plain RelayDispatchRecord
	aux := struct {
		*plain
		Command json.RawMessage `json:"command"`
	}{plain: (*plain)(r)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	command, err := unmarshalRelayCommandJSON(aux.Command)
	if err != nil {
		return err
	}
	r.Command = command
	return nil
}

// StoredHarnessTurn is the durable half of an open harness-initiated turn.
// Unknown fields are refused.
type StoredHarnessTurn struct {
	// Whether no Mjolnir prompt was in flight when this turn began.
	Autonomous  bool  `json:"autonomous"`
	StartedAtMs int64 `json:"started_at_ms"`
	// Ordinal of the harness_turn_started event that opened this turn.
	FirstOrdinal uint64 `json:"first_ordinal"`
	// ParkQuestion is the park question this turn is the harness's side of,
	// while the question has only answered. Codex can settle the turn after
	// the prompt has ended.
	ParkQuestion string `json:"park_question,omitempty"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does,
// and requires the fields serde requires.
func (t *StoredHarnessTurn) UnmarshalJSON(data []byte) error {
	type plain StoredHarnessTurn
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[StoredHarnessTurn](), "started_at_ms", "first_ordinal"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(t))
}

// HarnessTurnCancel is a stop aimed at one open autonomous harness turn,
// named by the ordinal that opened it. The journal's Cancel/CancelTurn events
// own it. Unknown fields are refused.
type HarnessTurnCancel struct {
	FirstOrdinal uint64 `json:"first_ordinal"`
	// The runtime acknowledged a stop of this turn.
	Applied bool `json:"applied"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does,
// and requires the fields serde requires.
func (c *HarnessTurnCancel) UnmarshalJSON(data []byte) error {
	type plain HarnessTurnCancel
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[HarnessTurnCancel](), "first_ordinal", "applied"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(c))
}

type HandledRelayCommand struct {
	TerminalIdentity *TerminalRelayCommandIdentity `json:"terminal_identity,omitempty"`
	AcceptedOrdinal  uint64                        `json:"accepted_ordinal"`
	TerminalOrdinal  *uint64                       `json:"terminal_ordinal"`
	Outcome          RelayCommandOutcome           `json:"outcome,omitempty"`
	Failure          *string                       `json:"failure,omitempty"`
}

// UnmarshalJSON reads Rust's StoredCommandReceipt and converts it (serde
// try_from): Outcome decodes through its variant table, and a terminal
// receipt from before revision 30, which kept a copy of its command, gets
// the identity that command implies. accepted_ordinal is the one field
// StoredCommandReceipt requires.
func (h *HandledRelayCommand) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[HandledRelayCommand](), "accepted_ordinal"); err != nil {
		return err
	}
	type plain HandledRelayCommand
	aux := struct {
		*plain
		Command json.RawMessage `json:"command"`
		Outcome json.RawMessage `json:"outcome"`
	}{plain: (*plain)(h)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	h.Outcome = nil
	var command RelayCommand
	if len(aux.Command) > 0 && string(aux.Command) != "null" {
		decoded, err := unmarshalRelayCommandJSON(aux.Command)
		if err != nil {
			return err
		}
		command = decoded
	}
	if len(aux.Outcome) > 0 && string(aux.Outcome) != "null" {
		outcome, err := unmarshalRelayCommandOutcomeJSON(aux.Outcome)
		if err != nil {
			return err
		}
		h.Outcome = outcome
	}
	if h.TerminalIdentity == nil && h.TerminalOrdinal != nil && command != nil {
		identity, err := terminalRelayCommandIdentityFromCommand(command)
		if err != nil {
			return err
		}
		h.TerminalIdentity = &identity
	}
	return nil
}

// TerminalRelayCommandIdentity is the information a terminal receipt needs
// after its execution payload is gone.
type TerminalRelayCommandIdentity struct {
	Digest               string  `json:"digest"`
	MailboxEventKey      *string `json:"mailbox_event_key,omitempty"`
	Prompt               bool    `json:"prompt"`
	CancelsCapacityRetry bool    `json:"cancels_capacity_retry"`
	ReleasesHistory      bool    `json:"releases_history"`
}

// UnmarshalJSON requires the fields serde requires; mailbox_event_key is
// optional.
func (i *TerminalRelayCommandIdentity) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[TerminalRelayCommandIdentity](), "digest", "prompt", "cancels_capacity_retry", "releases_history"); err != nil {
		return err
	}
	type plain TerminalRelayCommandIdentity
	return json.Unmarshal(data, (*plain)(i))
}

// MatchesCommand: mailbox keys preserve event identity across
// plain-text/structured retries. liveCommand is the command's dispatch
// payload while it is live, nil once it has been compacted.
func (h *HandledRelayCommand) MatchesCommand(liveCommand RelayCommand, command RelayCommand) (bool, error) {
	if liveCommand != nil {
		if RelayCommandsEqual(liveCommand, command) {
			return true, nil
		}
		original, isDelivery := liveCommand.(RelayCommandDeliverMailboxEvent)
		retry, retryIsDelivery := command.(RelayCommandDeliverMailboxEvent)
		return isDelivery && retryIsDelivery && original.Event.Key == retry.Event.Key, nil
	}
	if h.TerminalIdentity == nil {
		return false, nil
	}
	if delivery, ok := command.(RelayCommandDeliverMailboxEvent); ok &&
		h.TerminalIdentity.MailboxEventKey != nil && *h.TerminalIdentity.MailboxEventKey == delivery.Event.Key {
		return true, nil
	}
	digest, err := relayCommandDigest(command)
	if err != nil {
		return false, err
	}
	return h.TerminalIdentity.Digest == digest, nil
}

// RelayCommandsEqual is Rust's derived PartialEq on RelayCommand: the same
// variant with the same values. Object members compare regardless of their
// order, as serde_json's Map (an IndexMap under preserve_order) does, ACP
// extension metadata included. Values that differ only in Go's nil versus
// empty slices are equal, as they serialize alike.
func RelayCommandsEqual(a, b RelayCommand) bool {
	if reflect.DeepEqual(a, b) {
		return true
	}
	if reflect.TypeOf(a) != reflect.TypeOf(b) {
		return false
	}
	left, err := relayCommandCanonicalJSON(a)
	if err != nil {
		return false
	}
	right, err := relayCommandCanonicalJSON(b)
	return err == nil && bytes.Equal(left, right)
}

// NormalizeRelayCommand applies the worker's context-command normalization so
// command identity comparisons match what the worker accepts.
func NormalizeRelayCommand(command RelayCommand) RelayCommand {
	if prompt, ok := command.(RelayCommandPrompt); ok && len(prompt.Prompt) == 1 {
		if maintenance, args, isContext := ContextCommandOf(prompt.Prompt); isContext {
			if maintenance == ContextCommandClear && args == "" {
				return RelayCommandClearContext{}
			}
			if maintenance == ContextCommandCompact {
				text := "/compact"
				if args != "" {
					text += " " + args
				}
				return RelayCommandPrompt{Prompt: []acpschema.ContentBlock{relayTextBlock(text)}}
			}
		}
	}
	return command
}

// RelayCommandIdentityDigest identifies a command after worker context normalization.
func RelayCommandIdentityDigest(command RelayCommand) (string, error) {
	return relayCommandDigest(NormalizeRelayCommand(command))
}

func relayCommandDigest(command RelayCommand) (string, error) {
	// Object insertion order is not part of command equality, including ACP
	// extension metadata.
	encoded, err := relayCommandCanonicalJSON(command)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(encoded)
	return LowerHex(digest[:]), nil
}

// relayCommandCanonicalJSON is the command's JSON with every object's
// members sorted, as Rust's sort_all_objects leaves the serde_json Value. Go's
// encoder sorts map keys, so a round trip through generic values sorts every
// object.
func relayCommandCanonicalJSON(command RelayCommand) ([]byte, error) {
	encoded, err := relayMarshalJSON(withoutPresentation(command))
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return relayMarshalJSON(value)
}

// withoutPresentation is command without the words a quota notice carries
// beside its English: an older worker drops them, so they are not part of the
// command's identity, live or compacted.
func withoutPresentation(command RelayCommand) RelayCommand {
	if quota, ok := command.(RelayCommandSetQuotaRecovery); ok && quota.Recovery != nil && quota.Recovery.Words != nil {
		recovery := *quota.Recovery
		recovery.Words = nil
		quota.Recovery = &recovery
		return quota
	}
	return command
}

// HandbackChecks is worker-owned assignment identity and evidence, replayed
// from delivery events.
type HandbackChecks struct {
	AssignmentID *string `json:"assignment_id"`
	// Sorted and unique (a Rust BTreeSet).
	Checked []string `json:"checked"`
	// Instructions only, allocated on the first delivered parent assignment.
	Context *ContextHistory `json:"context,omitempty"`
}

// UnmarshalJSON requires checked, as serde does; assignment_id is an Option
// and context defaults to none. (The snapshot's handback_checks itself
// defaults when absent.)
func (c *HandbackChecks) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[HandbackChecks](), "checked"); err != nil {
		return err
	}
	type plain HandbackChecks
	return json.Unmarshal(data, (*plain)(c))
}

// NativeSessionUseEvidence is durable native-history proof, independent of
// the journal's retained prefix. Unknown fields are refused.
type NativeSessionUseEvidence struct {
	Version         uint32           `json:"version"`
	NativeSessionID string           `json:"native_session_id"`
	OpenedOrdinal   *uint64          `json:"opened_ordinal"`
	Usage           NativeSessionUse `json:"usage"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does,
// and requires the fields serde requires.
func (e *NativeSessionUseEvidence) UnmarshalJSON(data []byte) error {
	type plain NativeSessionUseEvidence
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[NativeSessionUseEvidence](), "version", "native_session_id", "usage"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(e))
}

// AcceptedLaunch: see RelaySnapshot.AcceptedLaunch.
type AcceptedLaunch struct {
	Harness HarnessKind `json:"harness"`
	// InitialModel is the last initial model a launch named. A launch that
	// names none keeps this value, so a sub-agent whose spawn model was
	// applied does not lose its accepted model when later launches omit it.
	InitialModel *string `json:"initial_model,omitempty"`
}

// UnmarshalJSON is serde's deny_unknown_fields with a required harness.
func (l *AcceptedLaunch) UnmarshalJSON(data []byte) error {
	type plain AcceptedLaunch
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[AcceptedLaunch](), "harness"); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(l))
}

type NativeSessionUse string

const (
	NativeSessionUseUnknown NativeSessionUse = "unknown"
	NativeSessionUseUnused  NativeSessionUse = "unused"
	NativeSessionUseUsed    NativeSessionUse = "used"
)

// UnmarshalJSON accepts only the snake_case variants, as serde does.
func (u *NativeSessionUse) UnmarshalJSON(data []byte) error {
	use, err := relayDecodeVariantName(data, NativeSessionUseUnknown, NativeSessionUseUnused, NativeSessionUseUsed)
	if err == nil {
		*u = use
	}
	return err
}

// RelaySnapshot is the relay's durable private state. Unknown fields are
// refused. Maps and slices without omitempty must be non-nil to encode as {}
// or [] rather than null; NewRelaySnapshot makes them so.
type RelaySnapshot struct {
	LastReplyItemID      string `json:"last_reply_item_id,omitempty"`
	LastReplyItemOrdinal uint64 `json:"last_reply_item_ordinal,omitempty"`
	LastReplyItemKnown   bool   `json:"last_reply_item_known,omitempty"`
	// ReplyEscape is the escape sequence the text of reply ReplyEscapeItem
	// leaves open (trailingOpenEscape), from which its next chunk's
	// blankness is decided when the assessment history does not list the
	// reply (OpenReply.Escape): while there is no history, or after the
	// history's open replies end (an interleaved reply that did not write
	// last loses its escape there, #3148), and always for unrated text that
	// names no reply (#3147). Both are empty when no sequence is open;
	// ReplyEscapeItem is also empty for a reply without a name.
	ReplyEscapeItem string `json:"reply_escape_item,omitempty"`
	ReplyEscape     string `json:"reply_escape,omitempty"`

	ReviewOpen              bool                 `json:"review_open,omitempty"`
	RecordedHandbacks       []SubagentHandback   `json:"recorded_handbacks,omitempty"`
	LocallyReportedFinishes []LocalFinishReceipt `json:"locally_reported_finishes,omitempty"`

	// Prompted and autonomous turns may each contain several replies.
	PendingRatings        map[string]SharedSnapshot[TurnAssessment] `json:"pending_ratings,omitempty"`
	PublishedRatings      map[string]MessagePosition                `json:"published_ratings,omitempty"`
	MessageStream         *MessageStream                            `json:"message_stream,omitempty"`
	CompletedReplyMessage *string                                   `json:"completed_reply_message,omitempty"`
	ManagedSubagent       bool                                      `json:"managed_subagent"`
	// Whether the work processes the latest finished turn left running are
	// still alive. Owned by the worker (see WorkLiveness). Set when a turn
	// completes with live process identities, cleared when the next prompt is
	// accepted.
	WorkLiveness *WorkLiveness `json:"work_liveness,omitempty"`
	// Facts of the latest autonomous harness turn of a managed child.
	HarnessTurnWork *HarnessTurnWork `json:"harness_turn_work,omitempty"`
	HandbackChecks  HandbackChecks   `json:"handback_checks"`
	// Survives queue removal and receipt GC, fencing reminders for older turns.
	LatestPromptAcceptedOrdinal *uint64 `json:"latest_prompt_accepted_ordinal,omitempty"`
	// ParkInquiry is whether the agent keeps the session from being parked. Absent before
	// the first turn and from older workers; read CurrentParkInquiry.
	ParkInquiry *ParkInquiry `json:"park_inquiry,omitempty"`
	// Sorted and unique (a Rust BTreeSet).
	AssessmentQuestions []string `json:"assessment_questions"`
	// Worker-owned form bodies survive acknowledgement-based journal GC.
	// A nil body preserves an open legacy ID whose event was already pruned.
	PendingElicitations map[string]*ElicitationRequest `json:"pending_elicitations,omitempty"`
	Assessment          *TurnAssessment                `json:"assessment,omitempty"`
	// Latest input-requiring completion that the person has yet to address.
	Request           *OpenRequest      `json:"request,omitempty"`
	NotificationStack NotificationStack `json:"notification_stack"`
	// Acknowledged completions stay pruned even if their assessments arrive later.
	NotificationsReadThrough uint64 `json:"notifications_read_through"`
	// Journal ordinal of the latest person input; only snapshot apply advances it.
	PersonInputThrough                 uint64                       `json:"person_input_through"`
	AssessmentContext                  *ContextHistory              `json:"assessment_context,omitempty"`
	TrustedUserInputs                  []TrustedUserInput           `json:"trusted_user_inputs,omitempty"`
	DelegatedParentInstructions        []DelegatedParentInstruction `json:"delegated_parent_instructions,omitempty"`
	DelegatedParentInstructionsOmitted bool                         `json:"delegated_parent_instructions_omitted,omitempty"`
	PriorGuardianReviews               []PriorGuardianReview        `json:"prior_guardian_reviews,omitempty"`
	// The latest prompt's completion identity; see TurnCompletion.
	TurnCompletion *TurnCompletion    `json:"turn_completion,omitempty"`
	Continuation   ContinuationState  `json:"continuation"`
	Steering       *SteeringOperation `json:"steering,omitempty"`
	// Mail arriving during an operator interrupt waits for the next turn.
	OperatorInterruptID string `json:"operator_interrupt_id,omitempty"`
	// Receiver of each accepted legacy Cancel, retained until that command
	// settles.
	CancelSteerReceivers map[string]string      `json:"cancel_steer_receivers,omitempty"`
	CancellingPromptID   *string                `json:"cancelling_prompt_id,omitempty"`
	NativeAgents         map[string]NativeAgent `json:"native_agents,omitempty"`
	// Nil means None (serialized as null).
	NativeAgentReplay       *map[string]NativeAgent `json:"native_agent_replay"`
	Goal                    GoalState               `json:"goal"`
	CapacityRetry           *CapacityRetry          `json:"capacity_retry,omitempty"`
	RetryAssessment         *RetryAssessment        `json:"retry_assessment,omitempty"`
	ActivityTurnStartedAtMs *int64                  `json:"activity_turn_started_at_ms,omitempty"`
	StoreID                 *string                 `json:"store_id,omitempty"`
	FormatVersion           uint32                  `json:"format_version"`
	IdleSinceMs             *int64                  `json:"idle_since_ms,omitempty"`
	ActivityWasIdle         *bool                   `json:"activity_was_idle,omitempty"`
	SessionID               string                  `json:"session_id"`
	Execution               RelayExecutionState     `json:"execution"`
	LatestOrdinal           uint64                  `json:"latest_ordinal"`
	LatestDigest            string                  `json:"latest_digest"`
	AcknowledgedThrough     uint64                  `json:"acknowledged_through"`
	AcknowledgedDigest      string                  `json:"acknowledged_digest"`
	RecoveryFloorOrdinal    uint64                  `json:"recovery_floor_ordinal"`
	RecoveryFloorDigest     string                  `json:"recovery_floor_digest"`
	NativeSessionID         *string                 `json:"native_session_id"`
	// Persisted alongside the native id so a controller that reconnects
	// after the fallback still sees that continuity was lost.
	NativeContinuityLost bool `json:"native_continuity_lost"`
	// The native session NativeSessionID replaced because it was never
	// used. Cleared by the next open or clear. Written only while set, so an
	// older worker still reads every other snapshot.
	ReplacedUnusedNativeSessionID *string `json:"replaced_unused_native_session_id,omitempty"`
	// The native thread behind NativeSessionID has been used: a prompt
	// was transmitted to it, Claude Code reported a model cycle's result, it
	// was resumed rather than created here, or its identity arrived from
	// outside this journal. Codex writes a thread's rollout only at its first
	// user message, so an unused thread can be missing on disk and safely
	// replaced; a used one cannot. Older snapshots omit the field and read as
	// false. It resets on ContextCleared and on a non-resumed SessionOpened
	// that records a new native session id. It is omitted while false so an
	// older worker keeps reading the snapshots of sessions that never used
	// their thread.
	NativeSessionUsed bool                      `json:"native_session_used,omitempty"`
	NativeUseEvidence *NativeSessionUseEvidence `json:"native_use_evidence,omitempty"`
	// Accepted command receipts retained until their durable operation
	// finishes. Each set is sorted and unique.
	CommandRetention map[string][]string `json:"command_retention,omitempty"`
	// Accepted startup identities, including migrated pins without receipt
	// bodies. Seeding consults this lifetime set even after context clear.
	// Sorted and unique.
	InitialCommandIDs []string `json:"initial_command_ids,omitempty"`
	// Upgrade protection until the daemon reconciles the outstanding Move.
	LegacyCommandRetention bool `json:"legacy_command_retention,omitempty"`
	// Ordinal of the SessionOpened that recorded NativeSessionID. It
	// places the current native session relative to RecoveryFloorOrdinal:
	// a session opened above the floor has everything about it recorded in
	// the events this snapshot still describes, so a released archive below
	// the floor cannot hide history belonging to it. Older snapshots omit the
	// field and read as nil, which is treated as unknown, and it is
	// written only once a session has been opened, so an older worker keeps
	// reading the snapshots of sessions that never opened one.
	NativeSessionOpenedOrdinal *uint64 `json:"native_session_opened_ordinal,omitempty"`
	// This relay was restored from a checkpoint whose conversation shows the
	// native session it continues never received a prompt
	// (RestoredRelaySeed.NativeSessionUnused). The identity arrives with
	// the launch configuration rather than from this journal, and this is the
	// evidence that it is unused. The first SessionOpened clears it, since
	// that opening then places the session against the recovery floor.
	// Written only while true, so an older worker still reads every other
	// snapshot.
	RestoredNativeSessionUnused bool                            `json:"restored_native_session_unused,omitempty"`
	AgentCapabilities           *acpschema.AgentCapabilities    `json:"agent_capabilities"`
	AgentInfo                   *acpschema.Implementation       `json:"agent_info"`
	Runtime                     *RuntimeReceipt                 `json:"runtime,omitempty"`
	ConfigOptions               []acpschema.SessionConfigOption `json:"config_options"`
	Modes                       *acpschema.SessionModeState     `json:"modes,omitempty"`
	AvailableCommands           []acpschema.AvailableCommand    `json:"available_commands"`
	Config                      map[string]string               `json:"config"`
	// AcceptedLaunch is the launch the accepted model and effort in Config
	// belong to. A launch on another harness, or one naming another initial
	// model, retires them before they are restored (#1704). nil in a journal
	// written before the field existed.
	AcceptedLaunch           *AcceptedLaunch           `json:"accepted_launch,omitempty"`
	ActivePrompt             *ActiveRelayPrompt        `json:"active_prompt"`
	QueuedPrompts            []QueuedRelayPrompt       `json:"queued_prompts"`
	PendingPromptContext     *PendingPromptContext     `json:"pending_prompt_context,omitempty"`
	PendingUserShellContexts []PendingUserShellContext `json:"pending_user_shell_contexts,omitempty"`
	ScheduledWakes           []ScheduledWake           `json:"scheduled_wakes,omitempty"`
	// Events waiting for a hook, prompt, or idle wake to claim them.
	PendingMailboxEvents []MailboxEvent `json:"pending_mailbox_events,omitempty"`
	// Events exposed to a hook whose output has not yet been acknowledged.
	MailboxHookLease *MailboxHookLease `json:"mailbox_hook_lease,omitempty"`
	// Recently delivered event keys and their journal ordinals. Pending keys
	// remain represented by PendingMailboxEvents until delivery. Child finish
	// report keys with pin IDs are pinned outside the RelayRetryIDRetention window until
	// a FinishedKeysRetired observation releases them.
	DeliveredMailboxEventKeys map[string]uint64 `json:"delivered_mailbox_event_keys,omitempty"`
	// Delivered child finish report keys the daemon has settled, sorted. They
	// age out of the rolling window like ordinary keys. A snapshot without
	// this field leaves identified finish keys pinned.
	ReleasedFinishedKeys []string          `json:"released_finished_keys,omitempty"`
	FinishedKeyPins      map[string]string `json:"finished_key_pins,omitempty"`
	// Mailbox context already claimed for a prompt that has not yet reached
	// a terminal dispatch state. This closes the journal/snapshot crash gap.
	MailboxPromptContexts map[string]string `json:"mailbox_prompt_contexts,omitempty"`
	// Input owned by quota-stopped turns, awaiting the next eligible prompt.
	QuotaInterruptedInput []acpschema.ContentBlock `json:"quota_interrupted_input,omitempty"`
	// Retained input claimed by a started prompt, until it completes.
	QuotaPromptContexts map[string][]acpschema.ContentBlock `json:"quota_prompt_contexts,omitempty"`
	// Inputs confirmed injected into each still-owned turn, in injection
	// order.
	SteeredPromptContexts map[string][]acpschema.ContentBlock `json:"steered_prompt_contexts,omitempty"`
	// Prompt and shell context frozen at turn start.
	FrozenPromptContexts map[string]string          `json:"frozen_prompt_contexts,omitempty"`
	ActiveUserShells     map[string]ActiveUserShell `json:"active_user_shells,omitempty"`
	// Ignored. Protocol 26 workers persisted a Move seal here; the field
	// stays so their stores still open after an upgrade.
	CommandLedgerSeal             *string            `json:"command_ledger_seal,omitempty"`
	CheckpointBarrier             *string            `json:"checkpoint_barrier"`
	CheckpointReadyThrough        *uint64            `json:"checkpoint_ready_through"`
	CheckpointReadyDigest         *string            `json:"checkpoint_ready_digest"`
	HarnessTurn                   *StoredHarnessTurn `json:"harness_turn,omitempty"`
	LastHarnessTurnStartedOrdinal *uint64            `json:"last_harness_turn_started_ordinal,omitempty"`
	// The stop aimed at the open autonomous harness turn, while that turn is
	// open. Set when a Cancel or CancelTurn is accepted with no prompt of
	// ours running, so every settle the stop causes finds it however the
	// harness's result and the acknowledgement race. Never serialized once
	// the turn settles.
	CancellingHarnessTurn *HarnessTurnCancel `json:"cancelling_harness_turn,omitempty"`
	// Ignored. Protocol 26 workers persisted durable command receipts here;
	// the field stays so their stores still open after an upgrade.
	RetainedCommandReceipts []string `json:"retained_command_receipts,omitempty"`
	// Ignored, kept for the same reason as RetainedCommandReceipts.
	CancelledCommandAdmissions []string                       `json:"cancelled_command_admissions,omitempty"`
	HandledCommands            map[string]HandledRelayCommand `json:"handled_commands"`
	Dispatches                 map[string]RelayDispatchRecord `json:"dispatches"`
	// Active same-target in-place Move dispatch hold, bound to this relay's
	// store_id.
	InPlaceMoveHold *InPlaceMoveHold `json:"in_place_move_hold,omitempty"`
}

// UnmarshalJSON refuses unknown fields, as serde's deny_unknown_fields does,
// and requires the fields serde requires.
func (s *RelaySnapshot) UnmarshalJSON(data []byte) error {
	type plain RelaySnapshot
	if err := relayRejectUnknownFields(data, reflect.TypeFor[plain](), ""); err != nil {
		return err
	}
	if err := relayRequireKeys(data, reflect.TypeFor[RelaySnapshot](),
		"format_version", "session_id", "execution", "latest_ordinal", "latest_digest",
		"acknowledged_through", "acknowledged_digest", "recovery_floor_ordinal",
		"recovery_floor_digest", "config_options", "available_commands", "config",
		"queued_prompts", "handled_commands", "dispatches",
	); err != nil {
		return err
	}
	return json.Unmarshal(data, (*plain)(s))
}

// MarshalJSON writes the always-present collections as [] or {} when empty,
// as serde writes them, never null.
func (s RelaySnapshot) MarshalJSON() ([]byte, error) {
	type plain RelaySnapshot
	s.AssessmentQuestions = relayNonNil(s.AssessmentQuestions)
	s.HandbackChecks.Checked = relayNonNil(s.HandbackChecks.Checked)
	s.ConfigOptions = relayNonNil(s.ConfigOptions)
	s.AvailableCommands = relayNonNil(s.AvailableCommands)
	s.QueuedPrompts = relayNonNil(s.QueuedPrompts)
	s.Config = relayNonNilMap(s.Config)
	s.HandledCommands = relayNonNilMap(s.HandledCommands)
	s.Dispatches = relayNonNilMap(s.Dispatches)
	return relayMarshalJSON(plain(s))
}

// MarshalJSON writes the always-present collections as [] or {} when empty,
// as serde writes them, never null.
func (s RelayOperationalState) MarshalJSON() ([]byte, error) {
	type plain RelayOperationalState
	s.ConfigOptions = relayNonNil(s.ConfigOptions)
	s.AvailableCommands = relayNonNil(s.AvailableCommands)
	s.QueuedPrompts = relayNonNil(s.QueuedPrompts)
	s.Config = relayNonNilMap(s.Config)
	return relayMarshalJSON(plain(s))
}

func relayNonNilMap[K comparable, V any](entries map[K]V) map[K]V {
	if entries == nil {
		return map[K]V{}
	}
	return entries
}

type SettledHarnessTurn struct {
	StartOrdinal uint64 `json:"start_ordinal"`
	StopReason   string `json:"stop_reason"`
	// What a managed child's worker observed when this turn ended, as for a
	// prompt's outcome. Absent for other sessions and in older journals,
	// which keeps their digests.
	WorkFacts *WorkFacts `json:"work_facts,omitempty"`
}

// HarnessTurnWork is the facts a managed child's worker observed when its
// latest autonomous harness turn ended. A prompted turn's facts live in its
// handled command; this is the same record for a turn no prompt of ours
// started, so the worker's liveness watcher can recount its processes.
type HarnessTurnWork struct {
	// The settle event's ordinal: the completed_ordinal of the turn.
	CompletedOrdinal uint64    `json:"completed_ordinal"`
	Facts            WorkFacts `json:"facts"`
}

// UnmarshalJSON requires both fields, as serde does.
func (w *HarnessTurnWork) UnmarshalJSON(data []byte) error {
	if err := relayRequireKeys(data, reflect.TypeFor[HarnessTurnWork](), "completed_ordinal", "facts"); err != nil {
		return err
	}
	type plain HarnessTurnWork
	return json.Unmarshal(data, (*plain)(w))
}

// AuthorizationContext is the stored assessment history as readers must see
// it: without the user messages that today's rules attribute to Mjolnir. The
// history is stored as written so journal digests stay valid; every reader
// that hands it to Jev or the question locator goes through here.
func (s *RelaySnapshot) AuthorizationContext() *ContextHistory {
	if s.AssessmentContext == nil {
		return nil
	}
	view := s.AssessmentContext.ReaderView()
	return &view
}

// TrustedUserInputsClone is Rust's `trusted_user_inputs()`: a copy of the
// person's direct answers to permission prompts and questions.
func (s *RelaySnapshot) TrustedUserInputsClone() []TrustedUserInput {
	return DeepClone(s.TrustedUserInputs)
}

// PriorGuardianReviewsClone is Rust's `prior_guardian_reviews()`: a copy of
// the session's settled guardian reviews.
func (s *RelaySnapshot) PriorGuardianReviewsClone() []PriorGuardianReview {
	return DeepClone(s.PriorGuardianReviews)
}

// AutonomousHarnessTurn is the open turn that began without a prompt.
func (s *RelaySnapshot) AutonomousHarnessTurn() *StoredHarnessTurn {
	if s.HarnessTurn != nil && s.HarnessTurn.Autonomous {
		turn := *s.HarnessTurn
		return &turn
	}
	return nil
}

func NewRelaySnapshot(sessionID string) RelaySnapshot {
	context := DefaultContextHistory()
	return RelaySnapshot{
		HandbackChecks:      HandbackChecks{Checked: []string{}},
		AssessmentQuestions: []string{},
		AssessmentContext:   &context,
		FormatVersion:       RelayStateVersion,
		SessionID:           sessionID,
		Execution:           RelayExecutionStateIdle,
		LatestDigest:        RelayEventGenesisDigest,
		AcknowledgedDigest:  RelayEventGenesisDigest,
		RecoveryFloorDigest: RelayEventGenesisDigest,
		ConfigOptions:       []acpschema.SessionConfigOption{},
		AvailableCommands:   []acpschema.AvailableCommand{},
		Config:              map[string]string{},
		QueuedPrompts:       []QueuedRelayPrompt{},
		HandledCommands:     map[string]HandledRelayCommand{},
		Dispatches:          map[string]RelayDispatchRecord{},
	}
}

// ClearContextInProgress reports whether a /clear is still waiting or
// running. Terminal records stay in the ledger until the daemon acknowledges
// their events, so they are history, not work: a completed, rejected or
// interrupted clear must not hold later work back.
func (s *RelaySnapshot) ClearContextInProgress() bool {
	for _, dispatch := range s.Dispatches {
		if _, clear := dispatch.Command.(RelayCommandClearContext); clear {
			switch dispatch.State {
			case RelayDispatchStateQueued, RelayDispatchStatePending, RelayDispatchStateInFlight:
				return true
			default:
			}
		}
	}
	return false
}

// ClearContextStartedAtMs is when the in-progress /clear began, which
// activity treats as a turn.
func (s *RelaySnapshot) ClearContextStartedAtMs() *int64 {
	if s.ClearContextInProgress() {
		return s.ActivityTurnStartedAtMs
	}
	return nil
}

// OpenRequest: semantic input is derived from the request and the person's
// durable frontier.
func (s *RelaySnapshot) OpenRequest() *OpenRequest {
	if s.Request == nil || s.ManagedSubagent || s.Request.Question.CompletedOrdinal <= s.PersonInputThrough {
		return nil
	}
	return s.Request
}

// ValidateNotificationCommand is used at command admission and during
// journal replay. The error text is the refusal shown to the person.
func (s *RelaySnapshot) ValidateNotificationCommand(command RelayCommand) error {
	switch command := command.(type) {
	case RelayCommandClearNotifications:
		if s.CheckpointBarrier != nil {
			return errors.New("The session is checkpointing")
		}
		if s.NotificationStack.Revision != command.Revision || len(s.NotificationStack.Entries) == 0 {
			return errors.New("The notification stack changed")
		}
	case RelayCommandNotificationsRead:
		if s.CheckpointBarrier != nil {
			return errors.New("The session is checkpointing")
		}
		if command.Through > s.LatestOrdinal {
			return errors.New("The read cursor is ahead of the relay")
		}
	default:
	}
	return nil
}

// RestartContinuationID chooses recovery identity from this ledger so
// occupied generations cannot reject a restart transfer. Replay sees the same
// ledger and choice.
func (s *RelaySnapshot) RestartContinuationID(commandID string) string {
	id := RestartContinuationID(commandID)
	for {
		if _, occupied := s.HandledCommands[id]; !occupied {
			return id
		}
		id = RestartContinuationID(id)
	}
}

func (s *RelaySnapshot) OperationalState() RelayOperationalState {
	undelivered := []string{}
	for _, event := range s.PendingMailboxEvents {
		undelivered = append(undelivered, event.Key)
	}
	if s.MailboxHookLease != nil {
		for _, event := range s.MailboxHookLease.Events {
			undelivered = append(undelivered, event.Key)
		}
	}
	nativeAgents := []NativeAgent{}
	nativeAgentCount := 0
	for _, key := range slices.Sorted(maps.Keys(s.NativeAgents)) {
		agent := s.NativeAgents[key]
		nativeAgents = append(nativeAgents, agent)
		if agent.State == NativeAgentStateRunning {
			nativeAgentCount++
		}
	}
	var capacityRetry *CapacityRetry
	if s.CapacityRetry.Armed() {
		retry := *s.CapacityRetry
		capacityRetry = &retry
	}
	var activePrompt *ActiveRelayPrompt
	if s.ActivePrompt != nil {
		active := *s.ActivePrompt
		activePrompt = &active
	}
	queuedPrompts := append([]QueuedRelayPrompt{}, s.QueuedPrompts...)
	activeUserShells := []ActiveUserShell{}
	for _, key := range slices.Sorted(maps.Keys(s.ActiveUserShells)) {
		activeUserShells = append(activeUserShells, s.ActiveUserShells[key])
	}
	var checkpointReady *RelayCursor
	if s.CheckpointReadyThrough != nil && s.CheckpointReadyDigest != nil {
		checkpointReady = &RelayCursor{Ordinal: *s.CheckpointReadyThrough, Digest: *s.CheckpointReadyDigest}
	}
	var harnessTurn *HarnessTurn
	if s.HarnessTurn != nil {
		harnessTurn = &HarnessTurn{StartedAtMs: s.HarnessTurn.StartedAtMs, ParkQuestion: s.HarnessTurn.ParkQuestion != ""}
	}
	var openRequest *OpenRequest
	if request := s.OpenRequest(); request != nil {
		copied := *request
		openRequest = &copied
	}
	config := maps.Clone(s.Config)
	if config == nil {
		config = map[string]string{}
	}
	var inPlaceMoveHold *InPlaceMoveHold
	if s.InPlaceMoveHold != nil {
		hold := *s.InPlaceMoveHold
		hold.CapturedPendingCommandIDs = slices.Clone(hold.CapturedPendingCommandIDs)
		inPlaceMoveHold = &hold
	}
	return RelayOperationalState{
		LastReplyItemID:      s.LastReplyItemID,
		LastReplyItemOrdinal: s.LastReplyItemOrdinal,
		LastReplyItemKnown:   s.LastReplyItemKnown,

		ReviewOpen:                    s.ReviewOpen,
		RecordedHandbacks:             DeepClone(s.RecordedHandbacks),
		LocallyReportedFinishes:       DeepClone(s.LocallyReportedFinishes),
		InPlaceMoveHold:               inPlaceMoveHold,
		Assessment:                    s.Assessment,
		OpenRequest:                   openRequest,
		NotificationStack:             s.NotificationStack,
		NotificationsReadThrough:      s.NotificationsReadThrough,
		PersonInputThrough:            s.PersonInputThrough,
		WorkLiveness:                  s.WorkLiveness,
		ParkInquiry:                   s.CurrentParkInquiry(),
		ScheduledWakes:                s.scheduledWakeSummaries(),
		UndeliveredMailboxEventKeys:   undelivered,
		HasPinnedFinishedKeys:         s.HasPinnedFinishedKeys(),
		AssessmentContext:             s.AssessmentContext,
		TurnCompletion:                s.TurnCompletion,
		Continuation:                  s.Continuation,
		NativeAgents:                  nativeAgents,
		Steering:                      s.Steering,
		CancellingPromptID:            s.CancellingPromptID,
		ClearContextStartedAtMs:       s.ClearContextStartedAtMs(),
		NativeAgentCount:              nativeAgentCount,
		Goal:                          s.Goal,
		CapacityRetry:                 capacityRetry,
		RetryAssessmentPending:        (s.Assessment != nil && (s.Assessment.Status == StatusPending || s.Assessment.Status == StatusFailed)) || s.RetryAssessment != nil,
		ActivityTurnStartedAtMs:       s.ActivityTurnStartedAtMs,
		StoreID:                       s.StoreID,
		SessionID:                     s.SessionID,
		IdleSinceMs:                   s.IdleSinceMs,
		Execution:                     s.Execution,
		LatestOrdinal:                 s.LatestOrdinal,
		LatestDigest:                  s.LatestDigest,
		AcknowledgedThrough:           s.AcknowledgedThrough,
		AcknowledgedDigest:            s.AcknowledgedDigest,
		RecoveryFloorOrdinal:          s.RecoveryFloorOrdinal,
		RecoveryFloorDigest:           s.RecoveryFloorDigest,
		NativeSessionID:               s.NativeSessionID,
		NativeContinuityLost:          s.NativeContinuityLost,
		ReplacedUnusedNativeSessionID: s.ReplacedUnusedNativeSessionID,
		// Readiness belongs to the current worker process, so durable
		// snapshots must never carry it across a restart.
		AgentCapabilities: s.AgentCapabilities,
		AgentInfo:         s.AgentInfo,
		Runtime:           s.Runtime,
		// Steering support belongs to the connected harness, like readiness.
		ConfigOptions:     relayNonNil(s.ConfigOptions),
		Modes:             s.Modes,
		AvailableCommands: relayNonNil(s.AvailableCommands),
		Config:            config,
		ActivePrompt:      activePrompt,
		QueuedPrompts:     queuedPrompts,
		ActiveUserShells:  activeUserShells,
		CheckpointBarrier: s.CheckpointBarrier,
		CheckpointReady:   checkpointReady,
		// Live process facts (tool calls in flight, background commands,
		// provider task knowledge) are filled in by the worker's durable
		// relay, the only place that can see live processes; a tool call a
		// dead harness had open is not inherited by its replacement.
		HarnessTurn:                   harnessTurn,
		LastHarnessTurnStartedOrdinal: s.LastHarnessTurnStartedOrdinal,
	}
}

// relayNonNil is items, or an empty slice for nil, so a present empty list
// encodes as [] as serde writes a Vec.
func relayNonNil[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func (s *RelaySnapshot) RetainedThrough() uint64 {
	return retainedEventOrdinal(RelayProtocolVersion, s.AcknowledgedThrough, s.RecoveryFloorOrdinal)
}

func (s *RelaySnapshot) RetainedDigest() string {
	return s.AcknowledgedDigest
}

func (s *RelaySnapshot) RecordNativeUse(usage NativeSessionUse) {
	if s.NativeSessionID != nil {
		s.NativeUseEvidence = &NativeSessionUseEvidence{
			Version:         1,
			NativeSessionID: *s.NativeSessionID,
			OpenedOrdinal:   s.NativeSessionOpenedOrdinal,
			Usage:           usage,
		}
	}
}

func retainedEventOrdinal(protocol uint32, acknowledged, recoveryFloor uint64) uint64 {
	if protocol < RelayCommandRetentionProtocol {
		return min(acknowledged, recoveryFloor)
	}
	return acknowledged
}

// RelayCommand is a durable command submitted to the relay.
//
//sumtype:decl
type RelayCommand interface {
	jsonv2.MarshalerTo
	isRelayCommand()
}

type RelayCommandSetReviewOpen struct {
	Open bool `json:"open"`
}

func (RelayCommandSetReviewOpen) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandSetReviewOpen.
func (v RelayCommandSetReviewOpen) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandSetReviewOpen
	return relayWriteAdjacent(enc, "type", "data", "set_review_open", plain(v))
}

type RelayCommandRecordLocalHandback struct {
	Handback SubagentHandback `json:"handback"`
}

func (RelayCommandRecordLocalHandback) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandRecordLocalHandback.
func (v RelayCommandRecordLocalHandback) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandRecordLocalHandback
	return relayWriteAdjacent(enc, "type", "data", "record_local_handback", plain(v))
}

type RelayCommandRecordLocalFinish struct {
	Receipt LocalFinishReceipt `json:"receipt"`
}

func (RelayCommandRecordLocalFinish) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandRecordLocalFinish.
func (v RelayCommandRecordLocalFinish) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandRecordLocalFinish
	return relayWriteAdjacent(enc, "type", "data", "record_local_finish", plain(v))
}

// Durable installation of hidden context before the first prompt.
type RelayCommandInstallPromptContext struct {
	Text string `json:"text"`
}

func (RelayCommandInstallPromptContext) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandInstallPromptContext.
func (v RelayCommandInstallPromptContext) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandInstallPromptContext
	return relayWriteAdjacent(enc, "type", "data", "install_prompt_context", plain(v))
}

// Seed exact retained authorization history at the controller's verified frontier.
type RelayCommandSeedAssessmentContext struct {
	Expected RelayCursor    `json:"expected"`
	Context  ContextHistory `json:"context"`
}

func (RelayCommandSeedAssessmentContext) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandSeedAssessmentContext.
func (v RelayCommandSeedAssessmentContext) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandSeedAssessmentContext
	return relayWriteAdjacent(enc, "type", "data", "seed_assessment_context", plain(v))
}

// Dismiss only the inferred question belonging to this completed turn.
type RelayCommandDismissQuestion struct {
	Question InferredQuestion `json:"question"`
}

func (RelayCommandDismissQuestion) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandDismissQuestion.
func (v RelayCommandDismissQuestion) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandDismissQuestion
	return relayWriteAdjacent(enc, "type", "data", "dismiss_question", plain(v))
}

// Clear the stack observed at this exact revision.
type RelayCommandClearNotifications struct {
	Revision uint64 `json:"revision"`
}

func (RelayCommandClearNotifications) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandClearNotifications.
func (v RelayCommandClearNotifications) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandClearNotifications
	return relayWriteAdjacent(enc, "type", "data", "clear_notifications", plain(v))
}

// Reclaim Important entries covered by the daemon's durable read cursor.
type RelayCommandNotificationsRead struct {
	Through uint64 `json:"through"`
}

func (RelayCommandNotificationsRead) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandNotificationsRead.
func (v RelayCommandNotificationsRead) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandNotificationsRead
	return relayWriteAdjacent(enc, "type", "data", "notifications_read", plain(v))
}

// Start an empty native conversation, preserving the logical session.
type RelayCommandClearContext struct{}

func (RelayCommandClearContext) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandClearContext.
func (v RelayCommandClearContext) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "clear_context", nil)
}

type RelayCommandPrompt struct {
	Prompt []acpschema.ContentBlock `json:"prompt"`
	// PreparedRestart carries the complete recovery input, including the note.
	PreparedRestart bool `json:"prepared_restart,omitempty"`
}

func (RelayCommandPrompt) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandPrompt.
func (v RelayCommandPrompt) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandPrompt
	return relayWriteAdjacent(enc, "type", "data", "prompt", plain(v))
}

// Legacy protocol-39 command, decoded and replayed without changing state.
type RelayCommandSetSubagentWait struct {
	ActivePromptID string `json:"active_prompt_id"`
	Waiting        bool   `json:"waiting"`
}

func (RelayCommandSetSubagentWait) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandSetSubagentWait.
func (v RelayCommandSetSubagentWait) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandSetSubagentWait
	return relayWriteAdjacent(enc, "type", "data", "set_subagent_wait", plain(v))
}

// Deliver the fixed reminder only while this completed turn is still current.
type RelayCommandHandbackReminder struct {
	CompletedCommandID string `json:"completed_command_id"`
	CompletedOrdinal   uint64 `json:"completed_ordinal"`
	// Rendered lines for work processes the child left running. Empty
	// gives the fixed text. Only sent to workers at protocol 67 or later:
	// older workers reject unknown fields.
	Running []string `json:"running,omitempty"`
}

func (RelayCommandHandbackReminder) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandHandbackReminder.
func (v RelayCommandHandbackReminder) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandHandbackReminder
	return relayWriteAdjacent(enc, "type", "data", "handback_reminder", plain(v))
}

// Prompt a child Mjolnir is holding for its own background work, only
// while this completed turn (the reminder turn) is still current.
type RelayCommandHoldFollowUp struct {
	CompletedCommandID string           `json:"completed_command_id"`
	CompletedOrdinal   uint64           `json:"completed_ordinal"`
	Kind               HoldFollowUpKind `json:"kind"`
	Running            []string         `json:"running"`
}

func (RelayCommandHoldFollowUp) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandHoldFollowUp.
func (v RelayCommandHoldFollowUp) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandHoldFollowUp
	return relayWriteAdjacent(enc, "type", "data", "hold_follow_up", plain(v))
}

// RelayCommandParkQuestion tells the agent that its idle session is about to be
// parked, and asks what it waits for. The worker accepts it only when nothing
// but the agent's answer is missing.
type RelayCommandParkQuestion struct {
	// MinIdleMs is how long the session must have been idle, as in
	// IdleParkTerms.
	MinIdleMs uint64 `json:"min_idle_ms"`
}

func (RelayCommandParkQuestion) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandParkQuestion.
func (v RelayCommandParkQuestion) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandParkQuestion
	return relayWriteAdjacent(enc, "type", "data", "park_question", plain(v))
}

// Add one event to the durable mailbox. Pending keys and recently
// delivered keys are deduplicated by the relay.
type RelayCommandDeliverMailboxEvent struct {
	Event MailboxEvent `json:"event"`
}

func (RelayCommandDeliverMailboxEvent) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandDeliverMailboxEvent.
func (v RelayCommandDeliverMailboxEvent) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandDeliverMailboxEvent
	return relayWriteAdjacent(enc, "type", "data", "deliver_mailbox_event", plain(v))
}

// A worker-created prompt that carries mailbox events selected at an
// idle turn boundary. Queueing this command is the durable wake claim.
type RelayCommandMailboxWake struct {
	Events []MailboxEvent `json:"events"`
}

func (RelayCommandMailboxWake) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandMailboxWake.
func (v RelayCommandMailboxWake) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandMailboxWake
	return relayWriteAdjacent(enc, "type", "data", "mailbox_wake", plain(v))
}

// A fixed prompt admitted only against the exact classified state.
type RelayCommandContinueAuthorizedWork struct {
	Expected           RelayCursor `json:"expected"`
	UserCommandID      string      `json:"user_command_id"`
	CompletedCommandID string      `json:"completed_command_id"`
	Attempt            uint8       `json:"attempt"`
}

func (RelayCommandContinueAuthorizedWork) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandContinueAuthorizedWork.
func (v RelayCommandContinueAuthorizedWork) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandContinueAuthorizedWork
	return relayWriteAdjacent(enc, "type", "data", "continue_authorized_work", plain(v))
}

type RelayCommandSetQuotaRecovery struct {
	Expected RelayCursor    `json:"expected"`
	Recovery *QuotaRecovery `json:"recovery"`
}

func (RelayCommandSetQuotaRecovery) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandSetQuotaRecovery.
func (v RelayCommandSetQuotaRecovery) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandSetQuotaRecovery
	return relayWriteAdjacent(enc, "type", "data", "set_quota_recovery", plain(v))
}

type RelayCommandResumeAfterQuota struct {
	Expected           RelayCursor `json:"expected"`
	CompletedCommandID string      `json:"completed_command_id"`
}

func (RelayCommandResumeAfterQuota) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandResumeAfterQuota.
func (v RelayCommandResumeAfterQuota) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandResumeAfterQuota
	return relayWriteAdjacent(enc, "type", "data", "resume_after_quota", plain(v))
}

type RelayCommandRunUserShell struct {
	Command string `json:"command"`
}

func (RelayCommandRunUserShell) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandRunUserShell.
func (v RelayCommandRunUserShell) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandRunUserShell
	return relayWriteAdjacent(enc, "type", "data", "run_user_shell", plain(v))
}

type RelayCommandCancelUserShell struct {
	ShellCommandID string `json:"shell_command_id"`
}

func (RelayCommandCancelUserShell) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandCancelUserShell.
func (v RelayCommandCancelUserShell) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandCancelUserShell
	return relayWriteAdjacent(enc, "type", "data", "cancel_user_shell", plain(v))
}

type RelayCommandRemoveQueuedPrompt struct {
	QueuedCommandID string `json:"queued_command_id"`
}

func (RelayCommandRemoveQueuedPrompt) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandRemoveQueuedPrompt.
func (v RelayCommandRemoveQueuedPrompt) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandRemoveQueuedPrompt
	return relayWriteAdjacent(enc, "type", "data", "remove_queued_prompt", plain(v))
}

type RelayCommandClearQueuedPrompts struct{}

func (RelayCommandClearQueuedPrompts) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandClearQueuedPrompts.
func (v RelayCommandClearQueuedPrompts) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "clear_queued_prompts", nil)
}

type RelayCommandSetConfig struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (RelayCommandSetConfig) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandSetConfig.
func (v RelayCommandSetConfig) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandSetConfig
	return relayWriteAdjacent(enc, "type", "data", "set_config", plain(v))
}

// Restore the worker's saved execution policy after planning.
type RelayCommandRestoreExecutionMode struct{}

func (RelayCommandRestoreExecutionMode) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandRestoreExecutionMode.
func (v RelayCommandRestoreExecutionMode) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "restore_execution_mode", nil)
}

// Native goal control delivered independently of the prompt queue.
type RelayCommandGoalControl struct {
	Action GoalControlAction `json:"action"`
}

func (RelayCommandGoalControl) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandGoalControl.
func (v RelayCommandGoalControl) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandGoalControl
	return relayWriteAdjacent(enc, "type", "data", "goal_control", plain(v))
}

// Opaque ACP session/set_mode id. Hel uses it for harnesses whose plan
// mode is a session mode rather than an advertised slash command.
type RelayCommandSetSessionMode struct {
	ModeID string `json:"mode_id"`
}

func (RelayCommandSetSessionMode) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandSetSessionMode.
func (v RelayCommandSetSessionMode) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandSetSessionMode
	return relayWriteAdjacent(enc, "type", "data", "set_session_mode", plain(v))
}

// Cancel the current turn without consuming a queued prompt.
type RelayCommandCancelTurn struct{}

func (RelayCommandCancelTurn) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandCancelTurn.
func (v RelayCommandCancelTurn) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "cancel_turn", nil)
}

// Steer exactly this queued prompt into exactly this running turn.
type RelayCommandSteer struct {
	ActivePromptID string `json:"active_prompt_id"`
	QueuedPromptID string `json:"queued_prompt_id"`
}

func (RelayCommandSteer) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandSteer.
func (v RelayCommandSteer) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandSteer
	return relayWriteAdjacent(enc, "type", "data", "steer", plain(v))
}

// Explicit cancellation cannot drift onto a subsequent turn.
type RelayCommandCancelTurnFor struct {
	ActivePromptID string `json:"active_prompt_id"`
}

func (RelayCommandCancelTurnFor) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandCancelTurnFor.
func (v RelayCommandCancelTurnFor) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandCancelTurnFor
	return relayWriteAdjacent(enc, "type", "data", "cancel_turn_for", plain(v))
}

// Interrupt exactly the worker-published target.
type RelayCommandCancelTurnTarget struct {
	Target TurnInterruptTarget `json:"target"`
}

func (RelayCommandCancelTurnTarget) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandCancelTurnTarget.
func (v RelayCommandCancelTurnTarget) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandCancelTurnTarget
	return relayWriteAdjacent(enc, "type", "data", "cancel_turn_target", plain(v))
}

// UnmarshalJSON decodes Target through its variant table.
func (v *RelayCommandCancelTurnTarget) UnmarshalJSON(data []byte) error {
	var wire struct {
		Target json.RawMessage `json:"target"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	v.Target = nil
	if len(wire.Target) == 0 {
		return nil
	}
	if string(bytes.TrimSpace(wire.Target)) == "null" {
		return errors.New("invalid type: null for field `target`")
	}
	target, err := unmarshalTurnInterruptTargetJSON(wire.Target)
	if err != nil {
		return err
	}
	v.Target = target
	return nil
}

// Interrupt this turn only while the intended queued change is still first.
type RelayCommandApplyQueuedFor struct {
	ActivePromptID  string `json:"active_prompt_id"`
	QueuedCommandID string `json:"queued_command_id"`
}

func (RelayCommandApplyQueuedFor) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandApplyQueuedFor.
func (v RelayCommandApplyQueuedFor) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandApplyQueuedFor
	return relayWriteAdjacent(enc, "type", "data", "apply_queued_for", plain(v))
}

// Release held input only after the user reviews uncertain delivery.
type RelayCommandResolveSteering struct {
	SteeringID string `json:"steering_id"`
}

func (RelayCommandResolveSteering) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandResolveSteering.
func (v RelayCommandResolveSteering) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandResolveSteering
	return relayWriteAdjacent(enc, "type", "data", "resolve_steering", plain(v))
}

// RelayCommandCancel is retained for decoding old journals and matching retries.
// Historical cancels could also steer a queued prompt.
type RelayCommandCancel struct{}

func (RelayCommandCancel) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandCancel.
func (v RelayCommandCancel) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "cancel", nil)
}

type RelayCommandClose struct {
	BarrierCommandID string      `json:"barrier_command_id"`
	Expected         RelayCursor `json:"expected"`
}

func (RelayCommandClose) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandClose.
func (v RelayCommandClose) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandClose
	return relayWriteAdjacent(enc, "type", "data", "close", plain(v))
}

type RelayCommandBeginCheckpoint struct {
	Reason                     *string `json:"reason"`
	PreservesUncertainSteering bool    `json:"preserves_uncertain_steering,omitempty"`
}

func (RelayCommandBeginCheckpoint) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandBeginCheckpoint.
func (v RelayCommandBeginCheckpoint) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandBeginCheckpoint
	return relayWriteAdjacent(enc, "type", "data", "begin_checkpoint", plain(v))
}

type RelayCommandCompleteCheckpoint struct {
	BarrierCommandID string `json:"barrier_command_id"`
}

func (RelayCommandCompleteCheckpoint) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandCompleteCheckpoint.
func (v RelayCommandCompleteCheckpoint) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandCompleteCheckpoint
	return relayWriteAdjacent(enc, "type", "data", "complete_checkpoint", plain(v))
}

// Resume ACP dispatch for a barrier whose archive is exported but not yet
// installed on the controller. The archive-coverage marker stays put;
// current workers retain journal history through daemon acknowledgement.
type RelayCommandReleaseCheckpoint struct {
	BarrierCommandID string `json:"barrier_command_id"`
}

func (RelayCommandReleaseCheckpoint) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandReleaseCheckpoint.
func (v RelayCommandReleaseCheckpoint) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandReleaseCheckpoint
	return relayWriteAdjacent(enc, "type", "data", "release_checkpoint", plain(v))
}

// Move the recovery floor to a cursor that an installed archive covers.
// Valid with or without an active barrier.
type RelayCommandAdvanceRecoveryFloor struct {
	Through RelayCursor `json:"through"`
}

func (RelayCommandAdvanceRecoveryFloor) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandAdvanceRecoveryFloor.
func (v RelayCommandAdvanceRecoveryFloor) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandAdvanceRecoveryFloor
	return relayWriteAdjacent(enc, "type", "data", "advance_recovery_floor", plain(v))
}

// Put a controller-authored line into the conversation. The agent never
// sees it: it explains something Hel did to the session, such as moving
// its checkout, to the person reading the transcript.
type RelayCommandRecordNotice struct {
	Text string `json:"text"`
	// Words is Text in pieces, for a reader to word in its own language. Only
	// a worker of RelayNoticeWordsProtocol or later is sent it.
	Words *l10n.Message `json:"words,omitempty"`
}

// RecordNoticeOf is the command that records words in a conversation: the
// English text for an older worker and the log, and the words, which a worker
// of RelayNoticeWordsProtocol or later keeps beside it so each reader words the
// line in its own language. The relay client sends an older worker the text
// alone.
func RecordNoticeOf(words l10n.Message) RelayCommandRecordNotice {
	return RelayCommandRecordNotice{Text: words.English(), Words: &words}
}

func (RelayCommandRecordNotice) isRelayCommand() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandRecordNotice.
func (v RelayCommandRecordNotice) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandRecordNotice
	return relayWriteAdjacent(enc, "type", "data", "record_notice", plain(v))
}

// relayCommandVariants decodes each RelayCommand variant by its wire name.
var relayCommandVariants = map[string]func(json.RawMessage) (RelayCommand, error){
	"set_review_open":          relayVariant[RelayCommandSetReviewOpen, RelayCommand](true),
	"record_local_handback":    relayVariant[RelayCommandRecordLocalHandback, RelayCommand](true),
	"record_local_finish":      relayVariant[RelayCommandRecordLocalFinish, RelayCommand](true),
	"install_prompt_context":   relayVariant[RelayCommandInstallPromptContext, RelayCommand](true),
	"seed_assessment_context":  relayVariant[RelayCommandSeedAssessmentContext, RelayCommand](true),
	"dismiss_question":         relayVariant[RelayCommandDismissQuestion, RelayCommand](true),
	"clear_notifications":      relayVariant[RelayCommandClearNotifications, RelayCommand](true),
	"notifications_read":       relayVariant[RelayCommandNotificationsRead, RelayCommand](true),
	"clear_context":            relayVariant[RelayCommandClearContext, RelayCommand](true),
	"prompt":                   relayVariant[RelayCommandPrompt, RelayCommand](true),
	"set_subagent_wait":        relayVariant[RelayCommandSetSubagentWait, RelayCommand](true),
	"handback_reminder":        relayVariant[RelayCommandHandbackReminder, RelayCommand](true),
	"hold_follow_up":           relayVariant[RelayCommandHoldFollowUp, RelayCommand](true),
	"park_question":            relayVariant[RelayCommandParkQuestion, RelayCommand](true),
	"deliver_mailbox_event":    relayVariant[RelayCommandDeliverMailboxEvent, RelayCommand](true),
	"mailbox_wake":             relayVariant[RelayCommandMailboxWake, RelayCommand](true),
	"continue_authorized_work": relayVariant[RelayCommandContinueAuthorizedWork, RelayCommand](true),
	"set_quota_recovery":       relayVariant[RelayCommandSetQuotaRecovery, RelayCommand](true),
	"resume_after_quota":       relayVariant[RelayCommandResumeAfterQuota, RelayCommand](true),
	"run_user_shell":           relayVariant[RelayCommandRunUserShell, RelayCommand](true),
	"cancel_user_shell":        relayVariant[RelayCommandCancelUserShell, RelayCommand](true),
	"remove_queued_prompt":     relayVariant[RelayCommandRemoveQueuedPrompt, RelayCommand](true),
	"clear_queued_prompts":     relayVariant[RelayCommandClearQueuedPrompts, RelayCommand](true),
	"set_config":               relayVariant[RelayCommandSetConfig, RelayCommand](true),
	"restore_execution_mode":   relayVariant[RelayCommandRestoreExecutionMode, RelayCommand](true),
	"goal_control":             relayVariant[RelayCommandGoalControl, RelayCommand](true),
	"set_session_mode":         relayVariant[RelayCommandSetSessionMode, RelayCommand](true),
	"cancel_turn":              relayVariant[RelayCommandCancelTurn, RelayCommand](true),
	"steer":                    relayVariant[RelayCommandSteer, RelayCommand](true),
	"cancel_turn_for":          relayVariant[RelayCommandCancelTurnFor, RelayCommand](true),
	"cancel_turn_target":       relayVariant[RelayCommandCancelTurnTarget, RelayCommand](true),
	"apply_queued_for":         relayVariant[RelayCommandApplyQueuedFor, RelayCommand](true),
	"resolve_steering":         relayVariant[RelayCommandResolveSteering, RelayCommand](true),
	"cancel":                   relayVariant[RelayCommandCancel, RelayCommand](true),
	"close":                    relayVariant[RelayCommandClose, RelayCommand](true),
	"begin_checkpoint":         relayVariant[RelayCommandBeginCheckpoint, RelayCommand](true),
	"complete_checkpoint":      relayVariant[RelayCommandCompleteCheckpoint, RelayCommand](true),
	"release_checkpoint":       relayVariant[RelayCommandReleaseCheckpoint, RelayCommand](true),
	"advance_recovery_floor":   relayVariant[RelayCommandAdvanceRecoveryFloor, RelayCommand](true),
	"record_notice":            relayVariant[RelayCommandRecordNotice, RelayCommand](true),
}

// UnmarshalRelayCommandJSON decodes the serde-tagged form of RelayCommand.
func UnmarshalRelayCommandJSON(data []byte) (RelayCommand, error) {
	return relayChecked(data, unmarshalRelayCommandJSON)
}

// unmarshalRelayCommandJSON is UnmarshalRelayCommandJSON for data known to be valid JSON.
func unmarshalRelayCommandJSON(data []byte) (RelayCommand, error) {
	name, body, err := relaySplitAdjacent(data, "type", "data", true)
	if err != nil {
		return nil, fmt.Errorf("decode RelayCommand: %w", err)
	}
	decode, ok := relayCommandVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode RelayCommand: unknown variant %q", name)
	}
	value, err := decode(body)
	if err != nil {
		return nil, err
	}
	if err := relayRequireVariantContent(body, reflect.TypeOf(value), "data"); err != nil {
		return nil, err
	}
	return value, nil
}

// HarnessPreparation is how far the current worker process has got in
// preparing its harness.
//
// The worker serves its relay before this work starts, so a client can tell
// a worker that is still preparing from one that is not answering. The
// worker is the only owner of this fact; it belongs to one worker process
// and is never carried across a restart.
//
//sumtype:decl
type HarnessPreparation interface {
	json.Marshaler
	isHarnessPreparation()
}

// Preparation is running Step (a worker-startup.json step name),
// which began at SinceMs.
type HarnessPreparationPreparing struct {
	Step    string `json:"step"`
	SinceMs int64  `json:"since_ms"`
}

func (HarnessPreparationPreparing) isHarnessPreparation() {}

// MarshalJSON writes the serde-tagged form of HarnessPreparationPreparing.
func (v HarnessPreparationPreparing) MarshalJSON() ([]byte, error) {
	type plain HarnessPreparationPreparing
	return relayInternalJSON("state", "preparing", plain(v))
}

// The harness bridge was started. ACPReady then reports whether its
// session is open.
type HarnessPreparationStarted struct{}

func (HarnessPreparationStarted) isHarnessPreparation() {}

// MarshalJSON writes the serde-tagged form of HarnessPreparationStarted.
func (v HarnessPreparationStarted) MarshalJSON() ([]byte, error) {
	return relayInternalJSON("state", "started", nil)
}

// Preparation stopped at Step, and that worker kept serving its relay.
// Only older workers report this. A current worker whose harness cannot
// start exits, and its exit record carries a WorkerHarnessStartupFailure
// instead. Daemons still read it from older workers.
type HarnessPreparationFailed struct {
	Step  string `json:"step"`
	Error string `json:"error"`
	AtMs  int64  `json:"at_ms"`
}

func (HarnessPreparationFailed) isHarnessPreparation() {}

// MarshalJSON writes the serde-tagged form of HarnessPreparationFailed.
func (v HarnessPreparationFailed) MarshalJSON() ([]byte, error) {
	type plain HarnessPreparationFailed
	return relayInternalJSON("state", "failed", plain(v))
}

// harnessPreparationVariants decodes each HarnessPreparation variant by its wire name.
var harnessPreparationVariants = map[string]func(json.RawMessage) (HarnessPreparation, error){
	"preparing": relayInternalVariant[HarnessPreparationPreparing, HarnessPreparation]("state", false),
	"started":   relayInternalVariant[HarnessPreparationStarted, HarnessPreparation]("state", false),
	"failed":    relayInternalVariant[HarnessPreparationFailed, HarnessPreparation]("state", false),
}

// UnmarshalHarnessPreparationJSON decodes the serde-tagged form of HarnessPreparation.
func UnmarshalHarnessPreparationJSON(data []byte) (HarnessPreparation, error) {
	return relayChecked(data, unmarshalHarnessPreparationJSON)
}

// unmarshalHarnessPreparationJSON is UnmarshalHarnessPreparationJSON for data known to be valid JSON.
func unmarshalHarnessPreparationJSON(data []byte) (HarnessPreparation, error) {
	name, err := relaySplitInternal(data, "state")
	body := json.RawMessage(data)
	if err != nil {
		return nil, fmt.Errorf("decode HarnessPreparation: %w", err)
	}
	decode, ok := harnessPreparationVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode HarnessPreparation: unknown variant %q", name)
	}
	return decode(body)
}

// RelayObservation is what one relay event records.
//
//sumtype:decl
type RelayObservation interface {
	jsonv2.MarshalerTo
	isRelayObservation()
}

type RelayObservationQuestionTargetUpdated struct {
	Question        InferredQuestion `json:"question"`
	QuestionMessage string           `json:"question_message"`
}

func (RelayObservationQuestionTargetUpdated) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationQuestionTargetUpdated.
func (v RelayObservationQuestionTargetUpdated) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationQuestionTargetUpdated
	return relayWriteAdjacent(enc, "type", "data", "question_target_updated", plain(v))
}

type RelayObservationQuestionLocatorFinished struct {
	CompletedOrdinal uint64  `json:"completed_ordinal"`
	QuestionMessage  *string `json:"question_message"`
}

func (RelayObservationQuestionLocatorFinished) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationQuestionLocatorFinished.
func (v RelayObservationQuestionLocatorFinished) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationQuestionLocatorFinished
	return relayWriteAdjacent(enc, "type", "data", "question_locator_finished", plain(v))
}

type RelayObservationManagedSubagentConfigured struct {
	Managed bool `json:"managed"`
}

func (RelayObservationManagedSubagentConfigured) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationManagedSubagentConfigured.
func (v RelayObservationManagedSubagentConfigured) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationManagedSubagentConfigured
	return relayWriteAdjacent(enc, "type", "data", "managed_subagent_configured", plain(v))
}

// The worker's recount of how many of a finished turn's work processes
// are alive. Dropped when it names a turn other than the current one.
type RelayObservationWorkLivenessChanged struct {
	Liveness WorkLiveness `json:"liveness"`
}

func (RelayObservationWorkLivenessChanged) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationWorkLivenessChanged.
func (v RelayObservationWorkLivenessChanged) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationWorkLivenessChanged
	return relayWriteAdjacent(enc, "type", "data", "work_liveness_changed", plain(v))
}

type RelayObservationHandbackCheckStarted struct {
	AssignmentID string `json:"assignment_id"`
}

func (RelayObservationHandbackCheckStarted) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationHandbackCheckStarted.
func (v RelayObservationHandbackCheckStarted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationHandbackCheckStarted
	return relayWriteAdjacent(enc, "type", "data", "handback_check_started", plain(v))
}

type RelayObservationTurnAssessmentUpdated struct {
	Assessment TurnAssessment `json:"assessment"`
}

func (RelayObservationTurnAssessmentUpdated) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationTurnAssessmentUpdated.
func (v RelayObservationTurnAssessmentUpdated) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationTurnAssessmentUpdated
	return relayWriteAdjacent(enc, "type", "data", "turn_assessment_updated", plain(v))
}

type RelayObservationSteeringUnconfirmed struct {
	CommandID string `json:"command_id"`
	Message   string `json:"message"`
}

func (RelayObservationSteeringUnconfirmed) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationSteeringUnconfirmed.
func (v RelayObservationSteeringUnconfirmed) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationSteeringUnconfirmed
	return relayWriteAdjacent(enc, "type", "data", "steering_unconfirmed", plain(v))
}

type RelayObservationNativeAgent struct {
	Event NativeAgentEvent `json:"event"`
}

func (RelayObservationNativeAgent) isRelayObservation() {}

// UnmarshalJSON reads the variant's fields; Event is a sealed interface
// decoded by UnmarshalNativeAgentEvent.
func (v *RelayObservationNativeAgent) UnmarshalJSON(data []byte) error {
	var wire struct {
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.Event == nil {
		return fmt.Errorf("missing field `event`")
	}
	event, err := UnmarshalNativeAgentEvent(wire.Event)
	if err != nil {
		return err
	}
	v.Event = event
	return nil
}

// MarshalJSONTo writes the serde-tagged form of RelayObservationNativeAgent.
func (v RelayObservationNativeAgent) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationNativeAgent
	return relayWriteAdjacent(enc, "type", "data", "native_agent", plain(v))
}

type RelayObservationAgentInitialized struct {
	ProtocolVersion acpschema.ProtocolVersion `json:"protocol_version"`
	// Serialized without session_capabilities.system_prompt: protocol 71 peers
	// hash the pre-systemPrompt AgentInitialized wire shape.
	Capabilities acpschema.AgentCapabilities `json:"capabilities"`
	AgentInfo    *acpschema.Implementation   `json:"agent_info"`
	Runtime      *RuntimeIdentity            `json:"runtime,omitempty"`
}

func (RelayObservationAgentInitialized) isRelayObservation() {}

type RelayObservationSessionOpened struct {
	NativeSessionID string `json:"native_session_id"`
	Resumed         bool   `json:"resumed"`
	// This session was opened fresh because the recorded native session
	// could not be reloaded. Older journals omit it, and false is never
	// written: the event digest covers this encoding, so emitting the
	// field for existing events would invalidate every journal on disk.
	NativeContinuityLost bool `json:"native_continuity_lost,omitempty"`
	// The native session this one replaced because the harness had no
	// record of it and this session never used it, so nothing was lost.
	// A resume that expected the replaced session accepts the new one on
	// this evidence alone. Absent on every other open, which keeps the
	// digests of existing records valid.
	ReplacedUnusedNativeSessionID *string `json:"replaced_unused_native_session_id,omitempty"`
}

func (RelayObservationSessionOpened) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationSessionOpened.
func (v RelayObservationSessionOpened) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationSessionOpened
	return relayWriteAdjacent(enc, "type", "data", "session_opened", plain(v))
}

type RelayObservationSessionConfigured struct {
	ConfigOptions []acpschema.SessionConfigOption `json:"config_options"`
}

func (RelayObservationSessionConfigured) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationSessionConfigured.
func (v RelayObservationSessionConfigured) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationSessionConfigured
	return relayWriteAdjacent(enc, "type", "data", "session_configured", plain(v))
}

type RelayObservationSessionModesConfigured struct {
	Modes *acpschema.SessionModeState `json:"modes"`
}

func (RelayObservationSessionModesConfigured) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationSessionModesConfigured.
func (v RelayObservationSessionModesConfigured) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationSessionModesConfigured
	return relayWriteAdjacent(enc, "type", "data", "session_modes_configured", plain(v))
}

type RelayObservationSessionUpdate struct {
	// ReplyItem is the transcript item this update extends or closes, chosen
	// once when the worker journals it (RecordReplyItem). Empty for quiet
	// text, for unrelated events, and in journals written before #3147 by a
	// worker without a classifier, whose items only the transcript chose.
	// The JSON name is from when only rated sessions recorded it.
	ReplyItem string `json:"rating_item,omitempty"`
	// Unrated marks an item that is not rated: the worker has no classifier
	// for its replies. An item recorded without it is rated, as every item
	// was before #3147.
	Unrated bool `json:"unrated,omitempty"`
	// Quiet marks an update from a park question's turn that has only answered
	// so far. Agent text in it is not a reply: it changes no reply, rating or
	// unread state.
	Quiet bool `json:"quiet,omitempty"`
	// ParkWork is set on the tool call with which the park question's turn
	// became an ordinary turn.
	ParkWork *ParkWork               `json:"park_work,omitempty"`
	Update   acpschema.SessionUpdate `json:"update"`
}

func (RelayObservationSessionUpdate) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationSessionUpdate.
func (v RelayObservationSessionUpdate) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationSessionUpdate
	return relayWriteAdjacent(enc, "type", "data", "session_update", plain(v))
}

type RelayObservationPermissionAutoApproved struct {
	OptionID   string `json:"option_id"`
	OptionName string `json:"option_name"`
}

func (RelayObservationPermissionAutoApproved) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationPermissionAutoApproved.
func (v RelayObservationPermissionAutoApproved) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationPermissionAutoApproved
	return relayWriteAdjacent(enc, "type", "data", "permission_auto_approved", plain(v))
}

type RelayObservationElicitationRequested struct {
	Request ElicitationRequest `json:"request"`
	// Words is the request's texts in pieces. The projection puts them on the
	// request; the worker never does, because it compares its live questions
	// with the ones in its journal, which have none.
	Words *ElicitationWords `json:"words,omitempty"`
}

func (RelayObservationElicitationRequested) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationElicitationRequested.
func (v RelayObservationElicitationRequested) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationElicitationRequested
	return relayWriteAdjacent(enc, "type", "data", "elicitation_requested", plain(v))
}

type RelayObservationGuardianReviewed struct {
	Review PriorGuardianReview `json:"review"`
}

func (RelayObservationGuardianReviewed) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationGuardianReviewed.
func (v RelayObservationGuardianReviewed) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationGuardianReviewed
	return relayWriteAdjacent(enc, "type", "data", "guardian_reviewed", plain(v))
}

type RelayObservationElicitationResolved struct {
	ElicitationID string `json:"elicitation_id"`
	Action        string `json:"action"`
	// Rendered user reply, with secret fields masked before recording.
	Reply *string `json:"reply,omitempty"`
	// Words is Reply in pieces, for each reader to word, when it says
	// something of ours. Reply and Answers stay English: agents and the
	// guardian read those.
	Words *l10n.Message `json:"words,omitempty"`
	// Answers is the person's submitted values; nil is none, as Rust's
	// Option.
	Answers *[]TrustedUserAnswerField `json:"answers,omitempty"`
	// PermissionDecision is what the chosen option of a permission form did;
	// nil for other forms and in journals before relay protocol 88.
	PermissionDecision *ManualPermissionDecision `json:"permission_decision,omitempty"`
}

func (RelayObservationElicitationResolved) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationElicitationResolved.
func (v RelayObservationElicitationResolved) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationElicitationResolved
	return relayWriteAdjacent(enc, "type", "data", "elicitation_resolved", plain(v))
}

type RelayObservationElicitationsCleared struct{}

func (RelayObservationElicitationsCleared) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationElicitationsCleared.
func (v RelayObservationElicitationsCleared) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "elicitations_cleared", nil)
}

type FinishedKeyPin struct {
	EventKey string `json:"event_key"`
	PinID    string `json:"pin_id"`
}

type RelayObservationCommandQueued struct {
	FinishedKeyPins []FinishedKeyPin `json:"finished_key_pins,omitempty"`
	CommandID       string           `json:"command_id"`
	Command         RelayCommand     `json:"command"`
	CreatedAtMs     int64            `json:"created_at_ms"`
	// InsertAtFront queues the command at the head of the pending queue
	// (SubmitFront during an in-place Move).
	InsertAtFront bool `json:"insert_at_front,omitempty"`
}

func (RelayObservationCommandQueued) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationCommandQueued.
func (v RelayObservationCommandQueued) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationCommandQueued
	return relayWriteAdjacent(enc, "type", "data", "command_queued", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayObservationCommandQueued) UnmarshalJSON(data []byte) error {
	type plain RelayObservationCommandQueued
	aux := struct {
		*plain
		Command json.RawMessage `json:"command"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Command) > 0 && string(aux.Command) != "null" {
		decoded, err := unmarshalRelayCommandJSON(aux.Command)
		if err != nil {
			return err
		}
		v.Command = decoded
	}
	return nil
}

type RelayObservationCommandStarted struct {
	CommandID   string `json:"command_id"`
	StartedAtMs int64  `json:"started_at_ms"`
}

func (RelayObservationCommandStarted) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationCommandStarted.
func (v RelayObservationCommandStarted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationCommandStarted
	return relayWriteAdjacent(enc, "type", "data", "command_started", plain(v))
}

type RelayObservationCommandCompleted struct {
	BarrierCommandID *string             `json:"barrier_command_id,omitempty"`
	Command          *RelayCommandKind   `json:"command,omitempty"`
	CommandID        string              `json:"command_id"`
	Outcome          RelayCommandOutcome `json:"outcome"`
}

func (RelayObservationCommandCompleted) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationCommandCompleted.
func (v RelayObservationCommandCompleted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationCommandCompleted
	return relayWriteAdjacent(enc, "type", "data", "command_completed", plain(v))
}

// UnmarshalJSON decodes the interface-typed fields through their variant tables.
func (v *RelayObservationCommandCompleted) UnmarshalJSON(data []byte) error {
	type plain RelayObservationCommandCompleted
	aux := struct {
		*plain
		Outcome json.RawMessage `json:"outcome"`
	}{plain: (*plain)(v)}
	if err := relayUnmarshalRaw(data, &aux); err != nil {
		return err
	}
	if len(aux.Outcome) > 0 && string(aux.Outcome) != "null" {
		decoded, err := unmarshalRelayCommandOutcomeJSON(aux.Outcome)
		if err != nil {
			return err
		}
		v.Outcome = decoded
	}
	return nil
}

type RelayObservationRetryAssessmentStarted struct {
	CommandID string       `json:"command_id"`
	Evidence  TurnEvidence `json:"evidence"`
}

func (RelayObservationRetryAssessmentStarted) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationRetryAssessmentStarted.
func (v RelayObservationRetryAssessmentStarted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationRetryAssessmentStarted
	return relayWriteAdjacent(enc, "type", "data", "retry_assessment_started", plain(v))
}

type RelayObservationRetryAssessmentResolved struct {
	CommandID         string `json:"command_id"`
	AssessmentOrdinal uint64 `json:"assessment_ordinal"`
	Retryable         bool   `json:"retryable"`
}

func (RelayObservationRetryAssessmentResolved) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationRetryAssessmentResolved.
func (v RelayObservationRetryAssessmentResolved) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationRetryAssessmentResolved
	return relayWriteAdjacent(enc, "type", "data", "retry_assessment_resolved", plain(v))
}

type RelayObservationCommandRejected struct {
	Reason    *OutcomeReason   `json:"reason,omitempty"`
	CommandID string           `json:"command_id"`
	Command   RelayCommandKind `json:"command"`
	Message   string           `json:"message"`
	Words     *l10n.Message    `json:"words,omitempty"`
}

func (RelayObservationCommandRejected) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationCommandRejected.
func (v RelayObservationCommandRejected) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationCommandRejected
	return relayWriteAdjacent(enc, "type", "data", "command_rejected", plain(v))
}

type RelayObservationCommandInterrupted struct {
	// Atomically transfer the interrupted prompt's payload to recovery.
	ContinuationID *string          `json:"continuation_id,omitempty"`
	Reason         *OutcomeReason   `json:"reason,omitempty"`
	CommandID      string           `json:"command_id"`
	Command        RelayCommandKind `json:"command"`
	Message        string           `json:"message"`
	// Words is Message in pieces, as RelayObservationWarning keeps them; nil
	// for a message that is only an error's text.
	Words *l10n.Message `json:"words,omitempty"`
}

func (RelayObservationCommandInterrupted) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationCommandInterrupted.
func (v RelayObservationCommandInterrupted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationCommandInterrupted
	return relayWriteAdjacent(enc, "type", "data", "command_interrupted", plain(v))
}

// RelayObservationPromptRequeued returns a started prompt to the head of the
// queue, as if it had never started. Only a mirror restore writes it, for a
// prompt the captured worker proved it never sent: the restored worker sends
// it under its own ID. Workers never journal it.
type RelayObservationPromptRequeued struct {
	CommandID  string `json:"command_id"`
	QueuedAtMs int64  `json:"queued_at_ms"`
}

func (RelayObservationPromptRequeued) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationPromptRequeued.
func (v RelayObservationPromptRequeued) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationPromptRequeued
	return relayWriteAdjacent(enc, "type", "data", "prompt_requeued", plain(v))
}

type RelayObservationUserShellOutput struct {
	CommandID       string `json:"command_id"`
	Command         string `json:"command"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
}

func (RelayObservationUserShellOutput) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationUserShellOutput.
func (v RelayObservationUserShellOutput) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationUserShellOutput
	return relayWriteAdjacent(enc, "type", "data", "user_shell_output", plain(v))
}

// RelayObservationConfigurationRetired names both canonical keys and catalogue IDs.
type RelayObservationConfigurationRetired struct {
	Keys []string `json:"keys"`
}

func (RelayObservationConfigurationRetired) isRelayObservation() {}

func (v RelayObservationConfigurationRetired) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationConfigurationRetired
	return relayWriteAdjacent(enc, "type", "data", "configuration_retired", plain(v))
}

type RelayObservationConfigurationUpdated struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func (RelayObservationConfigurationUpdated) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationConfigurationUpdated.
func (v RelayObservationConfigurationUpdated) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationConfigurationUpdated
	return relayWriteAdjacent(enc, "type", "data", "configuration_updated", plain(v))
}

type RelayObservationCheckpointReady struct {
	CommandID string `json:"command_id"`
	Through   uint64 `json:"through"`
}

func (RelayObservationCheckpointReady) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationCheckpointReady.
func (v RelayObservationCheckpointReady) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationCheckpointReady
	return relayWriteAdjacent(enc, "type", "data", "checkpoint_ready", plain(v))
}

type RelayObservationSessionFault struct {
	Reason  OutcomeReason `json:"reason"`
	Message string        `json:"message"`
}

func (RelayObservationSessionFault) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationSessionFault.
func (v RelayObservationSessionFault) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationSessionFault
	return relayWriteAdjacent(enc, "type", "data", "session_fault", plain(v))
}

type RelayObservationWarning struct {
	Message string `json:"message"`
	// Words is Message in pieces, for a reader to word in its own language;
	// nil for a diagnostic that stays English. It needs no relay protocol
	// gate: a reader decodes observations leniently and checks the digest
	// over the bytes it read, so one that does not know the field shows
	// Message.
	Words *l10n.Message `json:"words,omitempty"`
}

// RelayWarningOf is the warning words says: its English text, and the words
// each reader words it from.
func RelayWarningOf(words l10n.Message) RelayObservationWarning {
	return RelayObservationWarning{Message: words.English(), Words: &words}
}

func (RelayObservationWarning) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationWarning.
func (v RelayObservationWarning) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationWarning
	return relayWriteAdjacent(enc, "type", "data", "warning", plain(v))
}

// The target-side session control plane was replaced. This is a typed
// transcript event so clients can surface it as unread attention without
// interpreting arbitrary system text.
type RelayObservationSessionRestarted struct{}

func (RelayObservationSessionRestarted) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationSessionRestarted.
func (v RelayObservationSessionRestarted) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "session_restarted", nil)
}

// What a client-run terminal produced, journaled once when its child was
// reaped. The agent already read the full output over terminal/output;
// this copy is tail-capped for the person reading the transcript.
type RelayObservationTerminalOutput struct {
	TerminalID string  `json:"terminal_id"`
	Output     string  `json:"output"`
	Truncated  bool    `json:"truncated"`
	ExitCode   *uint32 `json:"exit_code"`
	Signal     *string `json:"signal"`
}

func (RelayObservationTerminalOutput) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationTerminalOutput.
func (v RelayObservationTerminalOutput) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationTerminalOutput
	return relayWriteAdjacent(enc, "type", "data", "terminal_output", plain(v))
}

// A controller-authored conversation line. Unlike a warning it reports
// something Hel did on purpose, so it reaches the transcript unadorned.
type RelayObservationNotice struct {
	Message string `json:"message"`
	// Words is Message in pieces, when the command that recorded it carried
	// them: a reader words the line in its own language. A reader that does
	// not know the field shows Message.
	Words *l10n.Message `json:"words,omitempty"`
}

func (RelayObservationNotice) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationNotice.
func (v RelayObservationNotice) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationNotice
	return relayWriteAdjacent(enc, "type", "data", "notice", plain(v))
}

// A hook has temporarily claimed these events. They become delivered
// only when the hook acknowledges its flushed stdout response.
type RelayObservationMailboxHookLeaseCreated struct {
	Lease MailboxHookLease `json:"lease"`
}

func (RelayObservationMailboxHookLeaseCreated) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationMailboxHookLeaseCreated.
func (v RelayObservationMailboxHookLeaseCreated) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationMailboxHookLeaseCreated
	return relayWriteAdjacent(enc, "type", "data", "mailbox_hook_lease_created", plain(v))
}

// Return an unacknowledged hook lease to the head of the pending queue.
type RelayObservationMailboxHookLeaseReturned struct {
	LeaseID string                       `json:"lease_id"`
	Reason  MailboxHookLeaseReturnReason `json:"reason"`
}

func (RelayObservationMailboxHookLeaseReturned) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationMailboxHookLeaseReturned.
func (v RelayObservationMailboxHookLeaseReturned) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationMailboxHookLeaseReturned
	return relayWriteAdjacent(enc, "type", "data", "mailbox_hook_lease_returned", plain(v))
}

// Events were acknowledged by a tool hook or attached to one queued
// prompt. MailboxWake's CommandQueued event records the wake path itself.
type RelayObservationMailboxEventsDelivered struct {
	FinishedKeyPins []FinishedKeyPin    `json:"finished_key_pins,omitempty"`
	EventKeys       []string            `json:"event_keys"`
	Path            MailboxDeliveryPath `json:"path"`
	PromptCommandID *string             `json:"prompt_command_id,omitempty"`
	HookEvent       *string             `json:"hook_event,omitempty"`
	// Event content for a useful user-facing delivery notice. Empty on
	// older journal records, whose summaries remain count-only.
	Events []MailboxEvent `json:"events,omitempty"`
	// Present for hook delivery acknowledged against a durable lease.
	LeaseID *string `json:"lease_id,omitempty"`
	// A steer prompt delivered by the same acknowledged hook lease.
	Steering *MailboxHookSteering `json:"steering,omitempty"`
}

func (RelayObservationMailboxEventsDelivered) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationMailboxEventsDelivered.
func (v RelayObservationMailboxEventsDelivered) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationMailboxEventsDelivered
	return relayWriteAdjacent(enc, "type", "data", "mailbox_events_delivered", plain(v))
}

// The daemon settled these child finish reports, so it will never enqueue
// them again and the worker no longer needs their delivered keys to
// deduplicate a retry.
type RelayObservationFinishedKeysRetired struct {
	EventKeys []string `json:"event_keys"`
}

func (RelayObservationFinishedKeysRetired) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationFinishedKeysRetired.
func (v RelayObservationFinishedKeysRetired) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationFinishedKeysRetired
	return relayWriteAdjacent(enc, "type", "data", "finished_keys_retired", plain(v))
}

// The harness began working. Claude records this on an autonomous turn
// announcement or output without a prompt; Codex records native execution starts,
// including ordinary replies. Only starts outside a user turn add an
// autonomous-turn transcript marker.
type RelayObservationHarnessTurnStarted struct {
	StartedAtMs int64 `json:"started_at_ms"`
}

func (RelayObservationHarnessTurnStarted) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationHarnessTurnStarted.
func (v RelayObservationHarnessTurnStarted) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationHarnessTurnStarted
	return relayWriteAdjacent(enc, "type", "data", "harness_turn_started", plain(v))
}

// The harness reached a turn boundary on its own. Origin is the
// adapter's reported origin kind, kept for diagnostics.
type RelayObservationHarnessTurnSettled struct {
	// Present only for an autonomous turn; absent in older journals to preserve digests.
	Autonomous *SettledHarnessTurn `json:"autonomous,omitempty"`
	Origin     *string             `json:"origin"`
	// Whether a prompt of ours was still running when the turn settled.
	// The relay keeps Running for it; the projection cannot see
	// active_prompt, so the event carries the answer.
	PromptInFlight bool `json:"prompt_in_flight"`
}

func (RelayObservationHarnessTurnSettled) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationHarnessTurnSettled.
func (v RelayObservationHarnessTurnSettled) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayObservationHarnessTurnSettled
	return relayWriteAdjacent(enc, "type", "data", "harness_turn_settled", plain(v))
}

type RelayObservationClosing struct{}

func (RelayObservationClosing) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationClosing.
func (v RelayObservationClosing) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "closing", nil)
}

type RelayObservationClosed struct{}

func (RelayObservationClosed) isRelayObservation() {}

// MarshalJSONTo writes the serde-tagged form of RelayObservationClosed.
func (v RelayObservationClosed) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "closed", nil)
}

// relayObservationVariants decodes each RelayObservation variant by its wire name.
var relayObservationVariants = map[string]func(json.RawMessage) (RelayObservation, error){
	"question_target_updated":     relayVariant[RelayObservationQuestionTargetUpdated, RelayObservation](false),
	"question_locator_finished":   relayVariant[RelayObservationQuestionLocatorFinished, RelayObservation](false),
	"managed_subagent_configured": relayVariant[RelayObservationManagedSubagentConfigured, RelayObservation](false),
	"work_liveness_changed":       relayVariant[RelayObservationWorkLivenessChanged, RelayObservation](false),
	"handback_check_started":      relayVariant[RelayObservationHandbackCheckStarted, RelayObservation](false),
	"turn_assessment_updated":     relayVariant[RelayObservationTurnAssessmentUpdated, RelayObservation](false),
	"steering_unconfirmed":        relayVariant[RelayObservationSteeringUnconfirmed, RelayObservation](false),
	"native_agent":                relayVariant[RelayObservationNativeAgent, RelayObservation](false),
	"agent_initialized":           relayVariant[RelayObservationAgentInitialized, RelayObservation](false),
	"session_opened":              relayVariant[RelayObservationSessionOpened, RelayObservation](false),
	"session_configured":          relayVariant[RelayObservationSessionConfigured, RelayObservation](false),
	"session_modes_configured":    relayVariant[RelayObservationSessionModesConfigured, RelayObservation](false),
	"session_update":              relayVariant[RelayObservationSessionUpdate, RelayObservation](false),
	"permission_auto_approved":    relayVariant[RelayObservationPermissionAutoApproved, RelayObservation](false),
	"elicitation_requested":       relayVariant[RelayObservationElicitationRequested, RelayObservation](false),
	"guardian_reviewed":           relayVariant[RelayObservationGuardianReviewed, RelayObservation](false),
	"elicitation_resolved":        relayVariant[RelayObservationElicitationResolved, RelayObservation](false),
	"elicitations_cleared":        relayVariant[RelayObservationElicitationsCleared, RelayObservation](false),
	"command_queued":              relayVariant[RelayObservationCommandQueued, RelayObservation](false),
	"command_started":             relayVariant[RelayObservationCommandStarted, RelayObservation](false),
	"command_completed":           relayVariant[RelayObservationCommandCompleted, RelayObservation](false),
	"retry_assessment_started":    relayVariant[RelayObservationRetryAssessmentStarted, RelayObservation](false),
	"retry_assessment_resolved":   relayVariant[RelayObservationRetryAssessmentResolved, RelayObservation](false),
	"command_rejected":            relayVariant[RelayObservationCommandRejected, RelayObservation](false),
	"command_interrupted":         relayVariant[RelayObservationCommandInterrupted, RelayObservation](false),
	"prompt_requeued":             relayVariant[RelayObservationPromptRequeued, RelayObservation](false),
	"user_shell_output":           relayVariant[RelayObservationUserShellOutput, RelayObservation](false),
	"configuration_retired":       relayVariant[RelayObservationConfigurationRetired, RelayObservation](true),
	"configuration_updated":       relayVariant[RelayObservationConfigurationUpdated, RelayObservation](false),
	"checkpoint_ready":            relayVariant[RelayObservationCheckpointReady, RelayObservation](false),
	"session_fault":               relayVariant[RelayObservationSessionFault, RelayObservation](false),
	"warning":                     relayVariant[RelayObservationWarning, RelayObservation](false),
	"session_restarted":           relayVariant[RelayObservationSessionRestarted, RelayObservation](false),
	"terminal_output":             relayVariant[RelayObservationTerminalOutput, RelayObservation](false),
	"notice":                      relayVariant[RelayObservationNotice, RelayObservation](false),
	"mailbox_hook_lease_created":  relayVariant[RelayObservationMailboxHookLeaseCreated, RelayObservation](false),
	"mailbox_hook_lease_returned": relayVariant[RelayObservationMailboxHookLeaseReturned, RelayObservation](false),
	"mailbox_events_delivered":    relayVariant[RelayObservationMailboxEventsDelivered, RelayObservation](false),
	"finished_keys_retired":       relayVariant[RelayObservationFinishedKeysRetired, RelayObservation](false),
	"harness_turn_started":        relayVariant[RelayObservationHarnessTurnStarted, RelayObservation](false),
	"harness_turn_settled":        relayVariant[RelayObservationHarnessTurnSettled, RelayObservation](false),
	"closing":                     relayVariant[RelayObservationClosing, RelayObservation](false),
	"closed":                      relayVariant[RelayObservationClosed, RelayObservation](false),
}

// UnmarshalRelayObservationJSON decodes the serde-tagged form of RelayObservation.
func UnmarshalRelayObservationJSON(data []byte) (RelayObservation, error) {
	return relayChecked(data, unmarshalRelayObservationJSON)
}

// unmarshalRelayObservationJSON is UnmarshalRelayObservationJSON for data known to be valid JSON.
func unmarshalRelayObservationJSON(data []byte) (RelayObservation, error) {
	name, body, err := relaySplitAdjacent(data, "type", "data", false)
	if err != nil {
		return nil, fmt.Errorf("decode RelayObservation: %w", err)
	}
	decode, ok := relayObservationVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode RelayObservation: unknown variant %q", name)
	}
	return decode(body)
}

// RelayCommandOutcome is how a command reached its terminal state.
//
//sumtype:decl
type RelayCommandOutcome interface {
	jsonv2.MarshalerTo
	isRelayCommandOutcome()
}

type RelayCommandOutcomeContextCleared struct {
	NativeSessionID string  `json:"native_session_id"`
	Memory          *string `json:"memory,omitempty"`
}

func (RelayCommandOutcomeContextCleared) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeContextCleared.
func (v RelayCommandOutcomeContextCleared) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandOutcomeContextCleared
	return relayWriteAdjacent(enc, "type", "data", "context_cleared", plain(v))
}

type RelayCommandOutcomePrompt struct {
	StopReason string          `json:"stop_reason"`
	Diagnostic *TurnDiagnostic `json:"diagnostic,omitempty"`
	// DiagnosticWords is the diagnostic's message in pieces, for each reader
	// to word in its own language; nil for a provider's message. It is
	// beside the diagnostic because older readers refuse a field they do not
	// know inside it.
	DiagnosticWords *l10n.Message `json:"diagnostic_words,omitempty"`
	Usage           *TokenUsage   `json:"usage,omitempty"`
	// What the worker observed of a sub-agent's processes and working tree
	// when the turn ended, captured before this outcome is published, so
	// the facts and the outcome are one record and replay carries them.
	// Absent for a session that is not a sub-agent and from older workers.
	WorkFacts *WorkFacts `json:"work_facts,omitempty"`
	// Quiet marks the end of a park question whose turn did nothing but
	// answer. Nothing about the session's latest turn changes.
	Quiet bool `json:"quiet,omitempty"`
}

func (RelayCommandOutcomePrompt) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomePrompt.
func (v RelayCommandOutcomePrompt) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandOutcomePrompt
	return relayWriteAdjacent(enc, "type", "data", "prompt", plain(v))
}

type RelayCommandOutcomeUserShell struct {
	Result UserShellResult `json:"result"`
}

func (RelayCommandOutcomeUserShell) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeUserShell.
func (v RelayCommandOutcomeUserShell) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandOutcomeUserShell
	return relayWriteAdjacent(enc, "type", "data", "user_shell", plain(v))
}

type RelayCommandOutcomeUserShellCancelled struct{}

func (RelayCommandOutcomeUserShellCancelled) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeUserShellCancelled.
func (v RelayCommandOutcomeUserShellCancelled) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "user_shell_cancelled", nil)
}

type RelayCommandOutcomeConfigured struct{}

func (RelayCommandOutcomeConfigured) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeConfigured.
func (v RelayCommandOutcomeConfigured) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "configured", nil)
}

type RelayCommandOutcomeGoalControlled struct{}

func (RelayCommandOutcomeGoalControlled) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeGoalControlled.
func (v RelayCommandOutcomeGoalControlled) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "goal_controlled", nil)
}

type RelayCommandOutcomeSessionModeSet struct{}

func (RelayCommandOutcomeSessionModeSet) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeSessionModeSet.
func (v RelayCommandOutcomeSessionModeSet) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "session_mode_set", nil)
}

type RelayCommandOutcomeCancelled struct{}

func (RelayCommandOutcomeCancelled) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeCancelled.
func (v RelayCommandOutcomeCancelled) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "cancelled", nil)
}

type RelayCommandOutcomeSteered struct {
	QueuedCommandID string `json:"queued_command_id"`
}

func (RelayCommandOutcomeSteered) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeSteered.
func (v RelayCommandOutcomeSteered) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandOutcomeSteered
	return relayWriteAdjacent(enc, "type", "data", "steered", plain(v))
}

// The harness had no running turn to take the steered prompt and handed
// it back. The prompt keeps its place at the head of the queue.
type RelayCommandOutcomeSteeringReturned struct {
	QueuedCommandID string `json:"queued_command_id"`
}

func (RelayCommandOutcomeSteeringReturned) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeSteeringReturned.
func (v RelayCommandOutcomeSteeringReturned) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandOutcomeSteeringReturned
	return relayWriteAdjacent(enc, "type", "data", "steering_returned", plain(v))
}

type RelayCommandOutcomeClosed struct{}

func (RelayCommandOutcomeClosed) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeClosed.
func (v RelayCommandOutcomeClosed) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "closed", nil)
}

type RelayCommandOutcomeQueueChanged struct {
	RemovedCommandIds []string `json:"removed_command_ids"`
}

func (RelayCommandOutcomeQueueChanged) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeQueueChanged.
func (v RelayCommandOutcomeQueueChanged) MarshalJSONTo(enc *jsontext.Encoder) error {
	type plain RelayCommandOutcomeQueueChanged
	return relayWriteAdjacent(enc, "type", "data", "queue_changed", plain(v))
}

type RelayCommandOutcomeCheckpointCompleted struct{}

func (RelayCommandOutcomeCheckpointCompleted) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeCheckpointCompleted.
func (v RelayCommandOutcomeCheckpointCompleted) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "checkpoint_completed", nil)
}

type RelayCommandOutcomeCheckpointReleased struct{}

func (RelayCommandOutcomeCheckpointReleased) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeCheckpointReleased.
func (v RelayCommandOutcomeCheckpointReleased) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "checkpoint_released", nil)
}

type RelayCommandOutcomeRecoveryFloorAdvanced struct{}

func (RelayCommandOutcomeRecoveryFloorAdvanced) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeRecoveryFloorAdvanced.
func (v RelayCommandOutcomeRecoveryFloorAdvanced) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "recovery_floor_advanced", nil)
}

type RelayCommandOutcomeNoticeRecorded struct{}

func (RelayCommandOutcomeNoticeRecorded) isRelayCommandOutcome() {}

// MarshalJSONTo writes the serde-tagged form of RelayCommandOutcomeNoticeRecorded.
func (v RelayCommandOutcomeNoticeRecorded) MarshalJSONTo(enc *jsontext.Encoder) error {
	return relayWriteAdjacent(enc, "type", "data", "notice_recorded", nil)
}

// relayCommandOutcomeVariants decodes each RelayCommandOutcome variant by its wire name.
var relayCommandOutcomeVariants = map[string]func(json.RawMessage) (RelayCommandOutcome, error){
	"context_cleared":         relayVariant[RelayCommandOutcomeContextCleared, RelayCommandOutcome](false),
	"prompt":                  relayVariant[RelayCommandOutcomePrompt, RelayCommandOutcome](false),
	"user_shell":              relayVariant[RelayCommandOutcomeUserShell, RelayCommandOutcome](false),
	"user_shell_cancelled":    relayVariant[RelayCommandOutcomeUserShellCancelled, RelayCommandOutcome](false),
	"configured":              relayVariant[RelayCommandOutcomeConfigured, RelayCommandOutcome](false),
	"goal_controlled":         relayVariant[RelayCommandOutcomeGoalControlled, RelayCommandOutcome](false),
	"session_mode_set":        relayVariant[RelayCommandOutcomeSessionModeSet, RelayCommandOutcome](false),
	"cancelled":               relayVariant[RelayCommandOutcomeCancelled, RelayCommandOutcome](false),
	"steered":                 relayVariant[RelayCommandOutcomeSteered, RelayCommandOutcome](false),
	"steering_returned":       relayVariant[RelayCommandOutcomeSteeringReturned, RelayCommandOutcome](false),
	"closed":                  relayVariant[RelayCommandOutcomeClosed, RelayCommandOutcome](false),
	"queue_changed":           relayVariant[RelayCommandOutcomeQueueChanged, RelayCommandOutcome](false),
	"checkpoint_completed":    relayVariant[RelayCommandOutcomeCheckpointCompleted, RelayCommandOutcome](false),
	"checkpoint_released":     relayVariant[RelayCommandOutcomeCheckpointReleased, RelayCommandOutcome](false),
	"recovery_floor_advanced": relayVariant[RelayCommandOutcomeRecoveryFloorAdvanced, RelayCommandOutcome](false),
	"notice_recorded":         relayVariant[RelayCommandOutcomeNoticeRecorded, RelayCommandOutcome](false),
}

// UnmarshalRelayCommandOutcomeJSON decodes the serde-tagged form of RelayCommandOutcome.
func UnmarshalRelayCommandOutcomeJSON(data []byte) (RelayCommandOutcome, error) {
	return relayChecked(data, unmarshalRelayCommandOutcomeJSON)
}

// unmarshalRelayCommandOutcomeJSON is UnmarshalRelayCommandOutcomeJSON for data known to be valid JSON.
func unmarshalRelayCommandOutcomeJSON(data []byte) (RelayCommandOutcome, error) {
	name, body, err := relaySplitAdjacent(data, "type", "data", false)
	if err != nil {
		return nil, fmt.Errorf("decode RelayCommandOutcome: %w", err)
	}
	decode, ok := relayCommandOutcomeVariants[name]
	if !ok {
		return nil, fmt.Errorf("decode RelayCommandOutcome: unknown variant %q", name)
	}
	value, err := decode(body)
	if err != nil {
		return nil, err
	}
	if err := relayRequireVariantContent(body, reflect.TypeOf(value), "data"); err != nil {
		return nil, err
	}
	return value, nil
}

// InPlaceReloadPhaseKind names an InPlaceReloadPhase variant (serde tag
// "phase", snake_case).
type InPlaceReloadPhaseKind string

const (
	InPlaceReloadPhaseCommitted         InPlaceReloadPhaseKind = "committed"
	InPlaceReloadPhaseStarted           InPlaceReloadPhaseKind = "started"
	InPlaceReloadPhaseFailedAfterCommit InPlaceReloadPhaseKind = "failed_after_commit"
)

// InPlaceReloadPhase is how far a staged in-place reload has got (Rust enum
// InPlaceReloadPhase, internally tagged by "phase"). Message is set only for
// InPlaceReloadPhaseFailedAfterCommit.
type InPlaceReloadPhase struct {
	Phase   InPlaceReloadPhaseKind
	Message string
}

// inPlaceReloadFailure is the content of the failed_after_commit phase.
type inPlaceReloadFailure struct {
	Message string `json:"message"`
}

// MarshalJSON writes serde's internally tagged form.
func (p InPlaceReloadPhase) MarshalJSON() ([]byte, error) {
	switch p.Phase {
	case InPlaceReloadPhaseCommitted, InPlaceReloadPhaseStarted:
		return relayInternalJSON("phase", string(p.Phase), nil)
	case InPlaceReloadPhaseFailedAfterCommit:
		return relayInternalJSON("phase", string(p.Phase), inPlaceReloadFailure{p.Message})
	}
	return nil, fmt.Errorf("unknown in-place reload phase %q", p.Phase)
}

// UnmarshalJSON reads serde's internally tagged form; failed_after_commit
// requires its message.
func (p *InPlaceReloadPhase) UnmarshalJSON(data []byte) error {
	name, err := relaySplitInternal(data, "phase")
	if err != nil {
		return fmt.Errorf("decode InPlaceReloadPhase: %w", err)
	}
	switch kind := InPlaceReloadPhaseKind(name); kind {
	case InPlaceReloadPhaseCommitted, InPlaceReloadPhaseStarted:
		*p = InPlaceReloadPhase{Phase: kind}
		return nil
	case InPlaceReloadPhaseFailedAfterCommit:
		var wire inPlaceReloadFailure
		if err := relayRequireKeys(data, reflect.TypeFor[inPlaceReloadFailure](), "message"); err != nil {
			return err
		}
		if err := json.Unmarshal(data, &wire); err != nil {
			return err
		}
		*p = InPlaceReloadPhase{Phase: kind, Message: wire.Message}
		return nil
	}
	return fmt.Errorf("decode InPlaceReloadPhase: unknown variant %q", name)
}
