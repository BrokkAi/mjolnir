// Port of mj-core/src/relay/snapshot/commands.rs.
//
// Command lifecycle helpers.

package core

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
)

// retainsPromptInput reports whether a turn's input is retained: after a
// usage limit or a recognized authentication refusal.
func retainsPromptInput(outcome RelayCommandOutcome) bool {
	prompt, ok := outcome.(RelayCommandOutcomePrompt)
	if !ok {
		return false
	}
	switch ClassifyPromptCompletion(prompt.StopReason) {
	case PromptCompletionQuotaLimit:
		return true
	case PromptCompletionError:
		return prompt.Diagnostic != nil && TurnDiagnosticReportsAuthFailure(prompt.Diagnostic)
	default:
		return false
	}
}

func (s *RelaySnapshot) applySteeringDecision(event SteeringEvent) {
	machine := DispatchMachineBorrowed(s)
	effects := DispatchStep(&machine, DispatchEventSteeringTransition{Transition: event})
	if len(effects) == 0 {
		panic("steering transition must return a state")
	}
	state, ok := effects[len(effects)-1].(DispatchEffectSteeringState)
	if !ok {
		panic("steering transition must return a state")
	}
	s.Steering = state.Steering
}

// CompactTerminalCommands drops execution payloads only after every side
// effect of a terminal event.
func (s *RelaySnapshot) CompactTerminalCommands() (bool, error) {
	changed := false
	for _, id := range slices.Sorted(maps.Keys(s.HandledCommands)) {
		handled := s.HandledCommands[id]
		dispatch, live := s.Dispatches[id]
		if handled.TerminalOrdinal == nil || !live {
			continue
		}
		if handled.TerminalIdentity == nil {
			identity, err := terminalRelayCommandIdentityFromCommand(dispatch.Command)
			if err != nil {
				return changed, err
			}
			handled.TerminalIdentity = &identity
			s.HandledCommands[id] = handled
		}
		delete(s.Dispatches, id)
		changed = true
	}
	return changed, nil
}

// terminalRelayCommandIdentityFromCommand is
// TerminalRelayCommandIdentity::from_command.
func terminalRelayCommandIdentityFromCommand(command RelayCommand) (TerminalRelayCommandIdentity, error) {
	digest, err := relayCommandDigest(command)
	if err != nil {
		return TerminalRelayCommandIdentity{}, err
	}
	var mailboxEventKey *string
	if delivery, ok := command.(RelayCommandDeliverMailboxEvent); ok {
		key := delivery.Event.Key
		mailboxEventKey = &key
	}
	return TerminalRelayCommandIdentity{
		Digest:               digest,
		MailboxEventKey:      mailboxEventKey,
		Prompt:               RelayCommandKindOf(command) == RelayCommandKindPrompt,
		CancelsCapacityRetry: cancelsCapacityRetry(command),
		ReleasesHistory:      ReleasesHistory(command),
	}, nil
}

// ReleasesHistory: legacy archive completions also retry collection of an
// acknowledged prefix. Their coverage marker no longer determines current
// journal retention.
func ReleasesHistory(command RelayCommand) bool {
	switch command.(type) {
	case RelayCommandCompleteCheckpoint, RelayCommandAdvanceRecoveryFloor:
		return true
	default:
		return false
	}
}

// cancelsCapacityRetry: explicit user work and lifecycle admission supersede
// automated recovery.
func cancelsCapacityRetry(command RelayCommand) bool {
	switch command.(type) {
	case RelayCommandPrompt, RelayCommandCancel, RelayCommandCancelTurn, RelayCommandCancelTurnTarget,
		RelayCommandSetConfig, RelayCommandRestoreExecutionMode, RelayCommandGoalControl,
		RelayCommandSetSessionMode, RelayCommandClose:
		return true
	default:
		return false
	}
}

// OperatorInterruptPrefix identifies both Interrupt and Interrupt All.
const OperatorInterruptPrefix = "interrupt-turn"

// FinalizeSteeringAndCancelling resolves a steering hold whose queued prompt
// is gone, and drops a cancellation whose target is no longer running.
func (s *RelaySnapshot) FinalizeSteeringAndCancelling() {
	snapshot := s
	if snapshot.Steering != nil {
		machine := DispatchMachineBorrowed(snapshot)
		effects := DispatchStep(&machine, DispatchEventFinalizeSteering{})
		var resolve bool
		if len(effects) == 0 {
			panic("steering finalization must return a state")
		}
		finalize, ok := effects[len(effects)-1].(DispatchEffectFinalizeSteering)
		if !ok {
			panic("steering finalization must return a state")
		}
		resolve = finalize.Resolve
		if resolve && snapshot.Steering != nil {
			resolved := *snapshot.Steering
			resolved.Status = SteeringStatusResolved
			snapshot.Steering = &resolved
		}
	}
	if id := snapshot.CancellingPromptID; id != nil {
		active := snapshot.ActivePrompt != nil && snapshot.ActivePrompt.CommandID == *id
		recoveryCancelPending := false
		if IsRestartContinuation(*id) {
			for _, dispatch := range snapshot.Dispatches {
				_, cancelTurn := dispatch.Command.(RelayCommandCancelTurn)
				if exact, ok := dispatch.Command.(RelayCommandCancelTurnTarget); ok {
					if target, ok := exact.Target.(TurnInterruptTargetQueuedRestart); ok && target.CommandID == *id {
						cancelTurn = true
					}
				}
				if cancelTurn {
					switch dispatch.State {
					case RelayDispatchStateQueued, RelayDispatchStatePending, RelayDispatchStateInFlight:
						recoveryCancelPending = true
					default:
					}
				}
			}
		}
		if !active && !recoveryCancelPending {
			snapshot.CancellingPromptID = nil
		}
	}
	// The stop follows the named turn until it ends or a prompt takes over.
	// A native turn can outlive the prompt that started it.
	if target := snapshot.CancellingHarnessTurn; target != nil {
		if turn := snapshot.HarnessTurn; snapshot.ActivePrompt != nil || turn == nil || turn.FirstOrdinal != target.FirstOrdinal {
			snapshot.CancellingHarnessTurn = nil
		}
	}
	// The cancel acknowledgement and the end of the turn can arrive in
	// either order. Only mail received while the interruption is in progress
	// should lose its wake.
	if id := snapshot.OperatorInterruptID; id != "" && snapshot.CancellingPromptID == nil && snapshot.CancellingHarnessTurn == nil {
		if receipt, ok := snapshot.HandledCommands[id]; !ok || receipt.TerminalOrdinal != nil {
			snapshot.OperatorInterruptID = ""
		}
	}
}

// RemovableQueuedPrompt reports whether commandID may be removed by a user
// queue edit: ordinary queued commands plus a legacy unconfirmed steering hold
// on a mailbox wake, while protecting normal mailbox wakes.
func (s *RelaySnapshot) RemovableQueuedPrompt(commandID string) bool {
	if !CarriesMailboxWake(commandID) {
		return true
	}
	if s.Steering == nil {
		return false
	}
	held, ok := s.Steering.UncertainHeldPrompt()
	return ok && held == commandID
}

func terminalizeRemovedPrompts(snapshot *RelaySnapshot, removedCommandIDs []string, terminalOrdinal uint64) error {
	var retained []acpschema.ContentBlock
	var frozenContexts []string
	for _, commandID := range removedCommandIDs {
		dispatch, ok := snapshot.Dispatches[commandID]
		if !ok {
			return fmt.Errorf("removed unknown queued command %s", commandID)
		}
		if !RelayCommandIsQueueEntry(dispatch.Command) || dispatch.State != RelayDispatchStateQueued {
			return fmt.Errorf("removed command %s is not a queued command", commandID)
		}
		setDispatchState(snapshot, commandID, RelayDispatchStateRejected)
		if !updateHandled(snapshot, commandID, func(handled *HandledRelayCommand) {
			handled.TerminalOrdinal = &terminalOrdinal
			failure := "queued command was removed"
			handled.Failure = &failure
		}) {
			return fmt.Errorf("removed command %s is not in the ledger", commandID)
		}
		if IsParkQuestion(commandID) {
			snapshot.parkQuestionEnded(false, terminalOrdinal)
		}
		// A removed entry never starts, so nothing else will release the
		// mailbox context it holds (a restart continuation inherits one).
		delete(snapshot.MailboxPromptContexts, commandID)
		if context, ok := snapshot.FrozenPromptContexts[commandID]; ok {
			frozenContexts = append(frozenContexts, context)
		}
		delete(snapshot.FrozenPromptContexts, commandID)
		retained = append(retained, snapshot.QuotaPromptContexts[commandID]...)
		delete(snapshot.QuotaPromptContexts, commandID)
		retained = append(retained, snapshot.SteeredPromptContexts[commandID]...)
		delete(snapshot.SteeredPromptContexts, commandID)
	}
	snapshot.QuotaInterruptedInput = append(retained, snapshot.QuotaInterruptedInput...)
	for index := len(frozenContexts) - 1; index >= 0; index-- {
		PrependPendingPromptContext(&snapshot.PendingPromptContext, frozenContexts[index])
	}
	snapshot.QueuedPrompts = slices.DeleteFunc(snapshot.QueuedPrompts, func(queued QueuedRelayPrompt) bool {
		return slices.Contains(removedCommandIDs, queued.CommandID)
	})
	return nil
}

func settleHandbackQuota(snapshot *RelaySnapshot, handback *SubagentHandback) {
	if recovery := snapshot.Continuation.QuotaRecovery; RecordLocalHandback(snapshot, handback, false).ClearQuota &&
		recovery != nil {
		// A copy: the previous snapshot may share the pointer.
		cleared := *recovery
		cleared.ResetAtMs = nil
		cleared.RetryAtMs = nil
		snapshot.Continuation.QuotaRecovery = &cleared
	}
}

// beginDeliveredMessageTurn: the accepted delivery owns a new turn even after
// restore or cancellation. It may recover from quota without granting new
// authorization or renewing the ordinary nudge allowance.
func beginDeliveredMessageTurn(continuation *ContinuationState, commandID string) {
	if continuation.UserCommandID == nil {
		id := commandID
		continuation.UserCommandID = &id
		continuation.Suppressed = true
	}
	continuation.CompletedCommandID = nil
	continuation.HarnessTurn = nil
	continuation.QuotaSuppressed = false
	continuation.QuotaRecovery = nil
}

func (s *RelaySnapshot) ApplyCheckpointReady(commandID string, through, ordinal uint64, digest string) error {
	snapshot := s

	dispatch, ok := snapshot.Dispatches[commandID]
	if !ok {
		return fmt.Errorf("checkpoint ready for unknown command %s", commandID)
	}
	if _, barrier := dispatch.Command.(RelayCommandBeginCheckpoint); !barrier {
		return fmt.Errorf("checkpoint ready for non-barrier command %s", commandID)
	}
	if snapshot.CheckpointBarrier == nil || *snapshot.CheckpointBarrier != commandID {
		return errors.New("checkpoint ready does not match the active barrier")
	}
	if through != ordinal {
		return errors.New("checkpoint ready frontier does not match its event ordinal")
	}
	snapshot.CheckpointReadyThrough = &through
	snapshot.CheckpointReadyDigest = &digest

	return nil
}

func (s *RelaySnapshot) ApplyHarnessTurnStarted(startedAtMs int64, ordinal uint64) {
	snapshot := s

	turn := &StoredHarnessTurn{
		Autonomous:   snapshot.ActivePrompt == nil,
		StartedAtMs:  startedAtMs,
		FirstOrdinal: ordinal,
	}
	if snapshot.QuietParkQuestion() {
		turn.ParkQuestion = snapshot.ActivePrompt.CommandID
		snapshot.HarnessTurn = turn
		s.FinalizeSteeringAndCancelling()
		return
	}
	// The agent moved on by itself, so a pending resume is moot. The new turn
	// gets its own check when it ends, which schedules again if the quota
	// still blocks it.
	if recovery := snapshot.Continuation.QuotaRecovery; recovery != nil && !recovery.Submitted {
		snapshot.Continuation.QuotaRecovery = nil
	}
	// Codex also reports native starts inside our own prompts; only a start
	// with no prompt in flight is a turn of the harness's own.
	snapshot.ActivityTurnStartedAtMs = &startedAtMs
	if snapshot.ActivePrompt == nil {
		snapshot.beginParkWait(ordinal)
		snapshot.supersedePendingInput()
		snapshot.finishMessage()
	}
	snapshot.HarnessTurn = turn
	snapshot.LastHarnessTurnStartedOrdinal = &ordinal
	if snapshot.Execution == RelayExecutionStateIdle {
		snapshot.resetLastReplyItem()
		snapshot.Execution = RelayExecutionStateRunning
	}

	s.FinalizeSteeringAndCancelling()
	s.supersedeAssessmentForLifecycle()
}

func (s *RelaySnapshot) ApplyHarnessTurnSettled(promptInFlight bool, autonomous *SettledHarnessTurn, ordinal uint64, recordedAtMs int64) {
	snapshot := s

	if turn := autonomous; turn != nil {
		// The same rule as a prompted turn's outcome: whatever started the
		// turn, its end decides what the worker watches.
		snapshot.WorkLiveness = WorkLivenessFromTurnFacts(ordinal, turn.WorkFacts)
		snapshot.HarnessTurnWork = nil
		if turn.WorkFacts != nil {
			snapshot.HarnessTurnWork = &HarnessTurnWork{CompletedOrdinal: ordinal, Facts: *turn.WorkFacts}
		}
		snapshot.TurnCompletion = &TurnCompletion{
			CommandID:        HarnessTurnID(turn.StartOrdinal),
			CompletedOrdinal: ordinal,
			Decision:         DecisionKeepCurrent,
		}
	}
	autonomousTurn := snapshot.AutonomousHarnessTurn()
	if autonomousTurn != nil && !promptInFlight {
		snapshot.CompletedReplyMessage = completedReplyMessage(snapshot)
		// Physical completion does not depend on a retained user command.
		// Missing authorization gates nudges, never provider assessment.
		assessment := TurnAssessmentPending(
			HarnessTurnID(autonomousTurn.FirstOrdinal),
			ordinal,
			recordedAtMs,
			CompletionEvidenceBounded("harness_turn_settled", nil),
		)
		snapshot.Assessment = &assessment
	}
	if autonomousTurn != nil && !promptInFlight && snapshot.Continuation.UserCommandID != nil {
		id := HarnessTurnID(autonomousTurn.FirstOrdinal)
		snapshot.Continuation.CompletedCommandID = &id
		snapshot.Continuation.HarnessTurn = &HarnessCompletion{
			ID:             id,
			StartPosition:  autonomousTurn.FirstOrdinal,
			SettledOrdinal: ordinal,
			SettledAtMs:    recordedAtMs,
		}
	}
	snapshot.HarnessTurn = nil
	if snapshot.ActivePrompt == nil && snapshot.Execution == RelayExecutionStateRunning {
		snapshot.Execution = RelayExecutionStateIdle
	}

	s.FinalizeSteeringAndCancelling()
	if !promptInFlight {
		s.closeAssistantContext()
	}
}

// ApplySessionRestarted: the control plane behind the session was replaced,
// so a turn the harness had started on its own no longer exists. Both
// callers record this with no prompt in flight.
func (s *RelaySnapshot) ApplySessionRestarted() {
	snapshot := s

	snapshot.AssessmentQuestions = []string{}
	snapshot.PendingElicitations = nil
	snapshot.Goal.Restart()
	hadTurn := snapshot.HarnessTurn != nil
	snapshot.HarnessTurn = nil
	if hadTurn && snapshot.ActivePrompt == nil && snapshot.Execution == RelayExecutionStateRunning {
		snapshot.Execution = RelayExecutionStateIdle
	}

	s.FinalizeSteeringAndCancelling()
	s.closeAssistantContext()
}

func (s *RelaySnapshot) ApplyClosing() {
	snapshot := s

	snapshot.RetryAssessment = nil
	snapshot.CapacityRetry = nil
	snapshot.HarnessTurn = nil
	snapshot.Execution = RelayExecutionStateClosing

	s.FinalizeSteeringAndCancelling()
	s.supersedeAssessmentForLifecycle()
}

func (s *RelaySnapshot) ApplyClosed() {
	snapshot := s

	snapshot.RetryAssessment = nil
	snapshot.CapacityRetry = nil
	snapshot.ActivityTurnStartedAtMs = nil
	snapshot.HarnessTurn = nil
	snapshot.Execution = RelayExecutionStateClosed
	snapshot.ActivePrompt = nil

	s.FinalizeSteeringAndCancelling()
	s.supersedeAssessmentForLifecycle()
}

// queuedIndex is the position of commandID in the queue, or -1.
func queuedIndex(snapshot *RelaySnapshot, commandID string) int {
	return slices.IndexFunc(snapshot.QueuedPrompts, func(queued QueuedRelayPrompt) bool {
		return queued.CommandID == commandID
	})
}

// setDispatchState updates one dispatch record, which a Go map holds by
// value; false when the command is unknown.
func setDispatchState(snapshot *RelaySnapshot, commandID string, state RelayDispatchState) bool {
	dispatch, ok := snapshot.Dispatches[commandID]
	if !ok {
		return false
	}
	dispatch.State = state
	snapshot.Dispatches[commandID] = dispatch
	return true
}

// updateHandled edits one ledger record in place; false when the command is
// not in the ledger.
func updateHandled(snapshot *RelaySnapshot, commandID string, edit func(*HandledRelayCommand)) bool {
	handled, ok := snapshot.HandledCommands[commandID]
	if !ok {
		return false
	}
	edit(&handled)
	snapshot.HandledCommands[commandID] = handled
	return true
}

func (s *RelaySnapshot) ApplyCommandStarted(commandID string, startedAtMs int64, ordinal uint64) error {
	return s.applyCommandStarted(commandID, startedAtMs, ordinal, currentQueueRules)
}

func (s *RelaySnapshot) applyCommandStarted(commandID string, startedAtMs int64, ordinal uint64, rules relayQueueRules) error {
	snapshot := s

	dispatch, ok := snapshot.Dispatches[commandID]
	if !ok {
		return fmt.Errorf("started unknown relay command %s", commandID)
	}
	dispatch.State = RelayDispatchStatePending
	snapshot.Dispatches[commandID] = dispatch
	if RelayCommandAcceptsPromptContext(dispatch.Command) {
		if len(snapshot.QuotaInterruptedInput) > 0 {
			if snapshot.QuotaPromptContexts == nil {
				snapshot.QuotaPromptContexts = map[string][]acpschema.ContentBlock{}
			}
			snapshot.QuotaPromptContexts[commandID] = append(snapshot.QuotaPromptContexts[commandID], snapshot.QuotaInterruptedInput...)
			snapshot.QuotaInterruptedInput = nil
		}
		var frozen []string
		if context := snapshot.PendingPromptContext; context != nil &&
			(context.AttachedCommandID == nil || *context.AttachedCommandID == commandID) {
			frozen = append(frozen, context.Text)
			snapshot.PendingPromptContext = nil
		}
		handled, ok := snapshot.HandledCommands[commandID]
		if !ok {
			return fmt.Errorf("started unaccepted relay command %s", commandID)
		}
		accepted := handled.AcceptedOrdinal
		snapshot.PendingUserShellContexts = slices.DeleteFunc(snapshot.PendingUserShellContexts, func(context PendingUserShellContext) bool {
			if context.AcceptedOrdinal < accepted &&
				(context.AttachedCommandID == nil || *context.AttachedCommandID == commandID) {
				frozen = append(frozen, context.Text)
				return true
			}
			return false
		})
		if len(frozen) > 0 {
			if snapshot.FrozenPromptContexts == nil {
				snapshot.FrozenPromptContexts = map[string]string{}
			}
			context := snapshot.FrozenPromptContexts[commandID]
			if context != "" {
				context += "\n\n"
			}
			snapshot.FrozenPromptContexts[commandID] = context + strings.Join(frozen, "\n\n")
		}
	}
	// Configuration changes leave the queue without opening a turn.
	if RelayCommandIsConfiguration(dispatch.Command) && rules.isQueueEntry(dispatch.Command) {
		index := queuedIndex(snapshot, commandID)
		if index < 0 {
			return fmt.Errorf("started configuration change %s was not queued", commandID)
		}
		snapshot.QueuedPrompts = slices.Delete(snapshot.QueuedPrompts, index, index+1)
	}
	switch dispatch.Command.(type) {
	case RelayCommandPrompt, RelayCommandHandbackReminder, RelayCommandHoldFollowUp, RelayCommandParkQuestion, RelayCommandMailboxWake,
		RelayCommandContinueAuthorizedWork, RelayCommandResumeAfterQuota:
		index := queuedIndex(snapshot, commandID)
		if index < 0 {
			return fmt.Errorf("started prompt %s was not queued", commandID)
		}
		queued := snapshot.QueuedPrompts[index]
		snapshot.QueuedPrompts = slices.Delete(snapshot.QueuedPrompts, index, index+1)
		snapshot.Execution = RelayExecutionStateRunning
		if IsParkQuestion(commandID) {
			// The session's latest turn stays what it was. Only the message
			// stream ends, so that no later text can join the last reply.
			snapshot.parkQuestionAsked()
			snapshot.finishMessage()
		} else {
			snapshot.beginParkWait(ordinal)
			snapshot.beginTurnEffects(startedAtMs)
		}
		snapshot.ActivePrompt = &ActiveRelayPrompt{
			CommandID:   queued.CommandID,
			CreatedAtMs: queued.CreatedAtMs,
			StartedAtMs: startedAtMs,
		}
	case RelayCommandClose:
		snapshot.Execution = RelayExecutionStateClosing
	case RelayCommandRunUserShell:
		shell, ok := snapshot.ActiveUserShells[commandID]
		if !ok {
			return fmt.Errorf("started unknown user shell %s", commandID)
		}
		shell.StartedAtMs = &startedAtMs
		snapshot.ActiveUserShells[commandID] = shell
	case RelayCommandBeginCheckpoint:
		if snapshot.CheckpointBarrier != nil {
			return errors.New("checkpoint barrier started while another barrier was active")
		}
		id := commandID
		snapshot.CheckpointBarrier = &id
		snapshot.CheckpointReadyThrough = nil
		snapshot.CheckpointReadyDigest = nil
	default:
	}

	s.FinalizeSteeringAndCancelling()
	s.applyCommandStartedContext(commandID, ordinal)
	if _, err := s.CompactTerminalCommands(); err != nil {
		return err
	}
	return nil
}

// beginTurnEffects puts the finished turn's facts aside for the turn that began
// at startedAtMs.
func (s *RelaySnapshot) beginTurnEffects(startedAtMs int64) {
	s.resetLastReplyItem()
	// New input supersedes the finished turn the liveness describes once it
	// runs, not while it is only queued: a queued prompt that is dropped
	// leaves the child held.
	s.WorkLiveness = nil
	s.ActivityTurnStartedAtMs = &startedAtMs
	s.supersedePendingInput()
	s.finishMessage()
}

// promptText joins a prompt's text blocks with newlines.
func promptText(prompt []acpschema.ContentBlock) string {
	var texts []string
	for _, block := range prompt {
		if block.Kind == acpschema.ContentBlockKindText && block.Text != nil {
			texts = append(texts, block.Text.Text)
		}
	}
	return strings.Join(texts, "\n")
}

func (s *RelaySnapshot) ApplyCommandQueued(commandID string, command RelayCommand, createdAtMs int64, insertAtFront bool, ordinal uint64, recordedAtMs int64, pins []FinishedKeyPin) error {
	return s.applyCommandQueued(commandID, command, createdAtMs, insertAtFront, ordinal, recordedAtMs, pins, currentQueueRules)
}

func (s *RelaySnapshot) applyCommandQueued(commandID string, command RelayCommand, createdAtMs int64, insertAtFront bool, ordinal uint64, recordedAtMs int64, pins []FinishedKeyPin, rules relayQueueRules) error {
	snapshot := s

	if err := snapshot.ValidateNotificationCommand(command); err != nil {
		return err
	}
	_, isPrompt := RelayCommandPromptBlocks(command)
	_, parkQuestion := command.(RelayCommandParkQuestion)
	if parkQuestion {
		snapshot.parkQuestionAsked()
	} else if isPrompt {
		snapshot.LatestPromptAcceptedOrdinal = &ordinal
	}
	switch command := command.(type) {
	case RelayCommandSetReviewOpen:
		snapshot.ReviewOpen = command.Open
	case RelayCommandRecordLocalHandback:
		if RecordLocalHandback(snapshot, &command.Handback, false).Admission == HandbackAdmissionRecord {
			snapshot.RecordedHandbacks = append(snapshot.RecordedHandbacks, DeepClone(command.Handback))
			if len(snapshot.RecordedHandbacks) > 32 {
				snapshot.RecordedHandbacks = slices.Delete(snapshot.RecordedHandbacks, 0, 1)
			}
		}
	case RelayCommandRecordLocalFinish:
		recorded := slices.ContainsFunc(snapshot.LocallyReportedFinishes, func(old LocalFinishReceipt) bool {
			return old.CompletedOrdinal == command.Receipt.CompletedOrdinal
		})
		if !recorded {
			snapshot.LocallyReportedFinishes = append(snapshot.LocallyReportedFinishes, DeepClone(command.Receipt))
			if len(snapshot.LocallyReportedFinishes) > 32 {
				snapshot.LocallyReportedFinishes = slices.Delete(snapshot.LocallyReportedFinishes, 0, 1)
			}
		}
	case RelayCommandDeliverMailboxEvent:
		mailboxEvent := command.Event
		if strings.TrimSpace(mailboxEvent.Key) == "" || strings.TrimSpace(mailboxEvent.Source) == "" ||
			!mailboxEvent.HasRenderableContent() {
			return errors.New("mailbox event key, source, and content are required")
		}
		_, delivered := snapshot.DeliveredMailboxEventKeys[mailboxEvent.Key]
		if delivered || slices.ContainsFunc(snapshot.PendingMailboxEvents, func(pending MailboxEvent) bool {
			return pending.Key == mailboxEvent.Key
		}) {
			return errors.New("mailbox event key was queued more than once")
		}
		snapshot.PendingMailboxEvents = append(snapshot.PendingMailboxEvents, mailboxEvent)
	case RelayCommandMailboxWake:
		if err := claimWakeMailboxEvents(snapshot, command.Events, ordinal, pins); err != nil {
			return err
		}
	case RelayCommandSteer:
		snapshot.applySteeringDecision(SteeringEventQueued{Operation: SteeringOperation{
			CommandID:      commandID,
			ActivePromptID: command.ActivePromptID,
			QueuedPromptID: command.QueuedPromptID,
			Status:         SteeringStatusPending,
		}})
	case RelayCommandCancelTurnFor:
		id := command.ActivePromptID
		snapshot.CancellingPromptID = &id
	case RelayCommandApplyQueuedFor:
		id := command.ActivePromptID
		snapshot.CancellingPromptID = &id
	case RelayCommandCancelTurnTarget:
		switch target := command.Target.(type) {
		case TurnInterruptTargetActivePrompt:
			id := target.CommandID
			snapshot.CancellingPromptID = &id
		case TurnInterruptTargetQueuedRestart:
			id := target.CommandID
			snapshot.CancellingPromptID = &id
		case TurnInterruptTargetCapacityRetry:
			if snapshot.ActivePrompt != nil && snapshot.ActivePrompt.CommandID == target.CommandID {
				id := target.CommandID
				snapshot.CancellingPromptID = &id
			}
		case TurnInterruptTargetGoalResume, TurnInterruptTargetQuotaRecovery:
		case TurnInterruptTargetAutonomous:
			if snapshot.CancellingHarnessTurn == nil || snapshot.CancellingHarnessTurn.FirstOrdinal != target.StartOrdinal {
				snapshot.CancellingHarnessTurn = &HarnessTurnCancel{FirstOrdinal: target.StartOrdinal}
			}
		}
	case RelayCommandCancel, RelayCommandCancelTurn:
		snapshot.CancellingPromptID = nil
		if snapshot.ActivePrompt != nil {
			id := snapshot.ActivePrompt.CommandID
			snapshot.CancellingPromptID = &id
		} else if _, cancelTurn := command.(RelayCommandCancelTurn); cancelTurn {
			for _, queued := range snapshot.QueuedPrompts {
				if IsRestartContinuation(queued.CommandID) {
					id := queued.CommandID
					snapshot.CancellingPromptID = &id
					break
				}
			}
		}
		if _, cancel := command.(RelayCommandCancel); cancel && snapshot.CancellingPromptID != nil {
			if snapshot.CancelSteerReceivers == nil {
				snapshot.CancelSteerReceivers = map[string]string{}
			}
			snapshot.CancelSteerReceivers[commandID] = *snapshot.CancellingPromptID
		}
		// Without a prompt or queued recovery target, the stop is aimed at
		// the harness's own turn. A second stop of the same turn never
		// downgrades an acknowledged first one.
		if snapshot.CancellingPromptID == nil {
			if turn := snapshot.AutonomousHarnessTurn(); turn != nil &&
				(snapshot.CancellingHarnessTurn == nil || snapshot.CancellingHarnessTurn.FirstOrdinal != turn.FirstOrdinal) {
				snapshot.CancellingHarnessTurn = &HarnessTurnCancel{FirstOrdinal: turn.FirstOrdinal}
			}
		}
	default:
	}
	withdraw := func() {
		snapshot.Continuation.Suppressed = true
		snapshot.Continuation.QuotaSuppressed = true
		snapshot.Continuation.WithdrawnOrdinal = &ordinal
	}
	// Another session's message delivered as a turn, by a mailbox wake or,
	// for workers without mailbox delivery, as a prompt. A wake is known by
	// its ID, as the projection knows it: restored from a checkpoint it is a
	// plain prompt under that ID.
	deliveredMessageTurn := func() bool {
		if CarriesMailboxWake(commandID) {
			return true
		}
		producer, ok := GeneratedPromptOf(commandID)
		return ok && producer == GeneratedPromptSessionMessageTurn
	}
	switch command := command.(type) {
	// Legacy protocol-39 journals still replay this command.
	case RelayCommandSetSubagentWait:
	case RelayCommandPrompt:
		id := commandID
		if IsUserAuthoredMessage(&id, promptText(command.Prompt)) {
			clearNotifications(snapshot, ordinal)
			_, _, context := ContextCommandOf(command.Prompt)
			withdrawn := snapshot.Continuation.WithdrawnOrdinal
			if context {
				withdrawn = &ordinal
			}
			snapshot.Continuation = ContinuationState{
				UserCommandID:    &id,
				Suppressed:       context,
				QuotaSuppressed:  context,
				WithdrawnOrdinal: withdrawn,
			}
		} else if deliveredMessageTurn() {
			beginDeliveredMessageTurn(&snapshot.Continuation, commandID)
		}
	case RelayCommandContinueAuthorizedWork:
		snapshot.Continuation.Attempts = command.Attempt
		snapshot.Continuation.CompletedCommandID = nil
		snapshot.Continuation.HarnessTurn = nil
	case RelayCommandMailboxWake:
		if deliveredMessageTurn() {
			beginDeliveredMessageTurn(&snapshot.Continuation, commandID)
		}
	case RelayCommandInstallPromptContext:
		switch context := snapshot.PendingPromptContext; {
		case context == nil:
			snapshot.PendingPromptContext = &PendingPromptContext{Text: command.Text}
		case context.Text != command.Text:
			updated := *context
			updated.Text += "\n\n" + command.Text
			snapshot.PendingPromptContext = &updated
		}
	case RelayCommandDismissQuestion:
		if open := snapshot.OpenRequest(); open == nil || open.Question != command.Question {
			return errors.New("dismissed question no longer matches the open request")
		}
		clearNotifications(snapshot, ordinal)
		editAssessmentContext(snapshot, func(context *ContextHistory) { context.SetAsideReplies(false) })
	case RelayCommandClearNotifications:
		if snapshot.OpenRequest() != nil {
			editAssessmentContext(snapshot, func(context *ContextHistory) { context.SetAsideReplies(false) })
		}
		clearNotifications(snapshot, ordinal)
	case RelayCommandNotificationsRead:
		through := command.Through
		if through > snapshot.NotificationsReadThrough {
			snapshot.NotificationsReadThrough = through
			important := func(entry NotificationStackEntry) bool {
				return entry.Kind == NotificationKindImportant && entry.ReadOrdinal() <= through
			}
			if slices.ContainsFunc(snapshot.NotificationStack.Entries, important) {
				snapshot.NotificationStack.Entries = slices.DeleteFunc(slices.Clone(snapshot.NotificationStack.Entries), important)
				snapshot.NotificationStack.Revision = ordinal
			}
		}
	case RelayCommandSeedAssessmentContext:
		context := command.Context
		snapshot.AssessmentContext = &context
		if a := snapshot.Assessment; a != nil && a.Current() &&
			!(a.Action != nil && (*a.Action == AssessmentActionRetryProvider || *a.Action == AssessmentActionRecoverQuota)) {
			updated := *a
			updated.ClassifyAgain(ordinal)
			updated.Failures = 0
			updated.RetryAtMs = nil
			updated.Reason = "authorization_evidence_changed"
			snapshot.Assessment = &updated
		}
	case RelayCommandSetQuotaRecovery:
		snapshot.Continuation.QuotaRecovery = nil
		if command.Recovery != nil {
			recovery := *command.Recovery
			snapshot.Continuation.QuotaRecovery = &recovery
		}
	case RelayCommandResumeAfterQuota:
		resumeAfterQuota(&snapshot.Continuation)
	case RelayCommandGoalControl:
		if command.Action == GoalControlActionResume && IsQuotaGoalResume(commandID) {
			resumeAfterQuota(&snapshot.Continuation)
		} else {
			withdraw()
		}
	case RelayCommandCancel, RelayCommandCancelTurn, RelayCommandCancelTurnFor, RelayCommandCancelTurnTarget,
		RelayCommandApplyQueuedFor, RelayCommandClearContext, RelayCommandRestoreExecutionMode,
		RelayCommandSetSessionMode:
		withdraw()
	default:
	}
	// A quota goal resume is automatic work, not the user taking over.
	userControl := !IsQuotaGoalResume(commandID)
	var lifecycle bool
	switch command.(type) {
	case RelayCommandCancelTurnFor, RelayCommandApplyQueuedFor, RelayCommandClearContext:
		lifecycle = true
	default:
	}
	_, promptCommand := command.(RelayCommandPrompt)
	// A checkpoint barrier is Mjolnir's own housekeeping (a routine copy, a
	// worker replacement, a file write), not the user taking over, so it
	// leaves a scheduled recovery alone (F18).
	if (cancelsCapacityRetry(command) && userControl) || lifecycle {
		snapshot.Continuation.QuotaRecovery = nil
		if !promptCommand {
			snapshot.Continuation.QuotaSuppressed = true
			snapshot.Continuation.WithdrawnOrdinal = &ordinal
		}
	}
	if cancelsCapacityRetry(command) || lifecycle {
		// A checkpoint barrier is housekeeping, so it leaves a pending retry
		// assessment alone, as it leaves a quota recovery (F24).
		snapshot.RetryAssessment = nil
	}
	if cancelsCapacityRetry(command) {
		if retry := snapshot.CapacityRetry; retry != nil && retry.CommandID == commandID && promptCommand {
			submitted := *retry
			submitted.Submitted = true
			snapshot.CapacityRetry = &submitted
		} else {
			snapshot.CapacityRetry = nil
		}
	}
	snapshot.HandledCommands[commandID] = HandledRelayCommand{AcceptedOrdinal: ordinal}
	snapshot.Dispatches[commandID] = RelayDispatchRecord{Command: command, State: RelayDispatchStateQueued}
	if strings.HasPrefix(commandID, OperatorInterruptPrefix+"-") {
		switch command.(type) {
		case RelayCommandCancelTurn, RelayCommandCancelTurnFor, RelayCommandCancelTurnTarget:
			snapshot.OperatorInterruptID = commandID
		default:
		}
	}
	// Prompts and configuration changes share one FIFO queue so they reach
	// the agent in the order the user submitted them.
	if rules.isQueueEntry(command) {
		entry := QueuedRelayPrompt{
			CommandID:   commandID,
			CreatedAtMs: createdAtMs,
		}
		if insertAtFront {
			snapshot.QueuedPrompts = slices.Insert(snapshot.QueuedPrompts, 0, entry)
		} else {
			snapshot.QueuedPrompts = append(snapshot.QueuedPrompts, entry)
		}
	}
	switch command := command.(type) {
	case RelayCommandRunUserShell:
		if snapshot.ActiveUserShells == nil {
			snapshot.ActiveUserShells = map[string]ActiveUserShell{}
		}
		snapshot.ActiveUserShells[commandID] = ActiveUserShell{
			CommandID:   commandID,
			Command:     command.Command,
			CreatedAtMs: createdAtMs,
		}
	case RelayCommandClearContext:
		snapshot.ActivityTurnStartedAtMs = &createdAtMs
		snapshot.Execution = RelayExecutionStateRunning
	case RelayCommandClose:
		snapshot.Execution = RelayExecutionStateClosing
	default:
	}

	s.FinalizeSteeringAndCancelling()
	if !parkQuestion {
		s.applyCommandQueuedAssessment(commandID, command)
	}
	if _, err := s.CompactTerminalCommands(); err != nil {
		return err
	}
	return nil
}

func resumeAfterQuota(continuation *ContinuationState) {
	if continuation.QuotaRecovery != nil {
		recovery := *continuation.QuotaRecovery
		recovery.Submitted = true
		continuation.QuotaRecovery = &recovery
	}
	continuation.CompletedCommandID = nil
	continuation.HarnessTurn = nil
	continuation.Suppressed = false
}

// detachPromptContexts drops the contexts attached to a prompt that has
// ended.
func detachPromptContexts(snapshot *RelaySnapshot, commandID string) {
	if context := snapshot.PendingPromptContext; context != nil && context.AttachedCommandID != nil &&
		*context.AttachedCommandID == commandID {
		snapshot.PendingPromptContext = nil
	}
	snapshot.PendingUserShellContexts = slices.DeleteFunc(snapshot.PendingUserShellContexts, func(context PendingUserShellContext) bool {
		return context.AttachedCommandID != nil && *context.AttachedCommandID == commandID
	})
}

func (s *RelaySnapshot) ApplyCommandCompleted(commandID string, observedKind *RelayCommandKind, observedBarrier *string, outcome RelayCommandOutcome, ordinal uint64, recordedAtMs int64) error {
	snapshot := s

	dispatch, ok := snapshot.Dispatches[commandID]
	if !ok {
		return fmt.Errorf("completed unknown relay command %s", commandID)
	}
	command := dispatch.Command
	if observedKind != nil && *observedKind != RelayCommandKindOf(command) {
		return fmt.Errorf("completed command %s has the wrong command identity", commandID)
	}
	if observedBarrier != nil {
		matches := false
		switch command := command.(type) {
		case RelayCommandCompleteCheckpoint:
			matches = command.BarrierCommandID == *observedBarrier
		case RelayCommandReleaseCheckpoint:
			matches = command.BarrierCommandID == *observedBarrier
		default:
		}
		if !matches {
			return fmt.Errorf("completed command %s has the wrong checkpoint identity", commandID)
		}
	}
	setDispatchState(snapshot, commandID, RelayDispatchStateCompleted)
	if !updateHandled(snapshot, commandID, func(handled *HandledRelayCommand) {
		handled.TerminalOrdinal = &ordinal
		handled.Outcome = outcome
	}) {
		return fmt.Errorf("completed command %s is not in the ledger", commandID)
	}
	quiet := false
	if prompt, ok := outcome.(RelayCommandOutcomePrompt); ok && prompt.Quiet {
		quiet = true
	} else if ok {
		snapshot.WorkLiveness = WorkLivenessFromTurnFacts(ordinal, prompt.WorkFacts)
		// Always KeepCurrent; see TurnCompletion for why the field is still
		// written.
		snapshot.TurnCompletion = &TurnCompletion{CommandID: commandID, CompletedOrdinal: ordinal, Decision: DecisionKeepCurrent}
		snapshot.Continuation.CompletedCommandID = nil
		if snapshot.Continuation.UserCommandID != nil {
			id := commandID
			snapshot.Continuation.CompletedCommandID = &id
		}
		snapshot.Continuation.HarnessTurn = nil
		if ClassifyPromptCompletion(prompt.StopReason) != PromptCompletionFinished {
			snapshot.Continuation.Suppressed = true
		}
		if (snapshot.RetryAssessment == nil || snapshot.RetryAssessment.CommandID != commandID) &&
			(snapshot.CapacityRetry == nil || snapshot.CapacityRetry.CommandID != commandID) {
			snapshot.CapacityRetry = nil
		}
	}
	// The park question speaks of the moment it is asked, so its text is not
	// kept for a turn after the quota returns.
	_, parkQuestion := command.(RelayCommandParkQuestion)
	if prompt, ok := outcome.(RelayCommandOutcomePrompt); ok && parkQuestion {
		snapshot.parkQuestionEnded(parkQuestionAnswered(prompt), ordinal)
	}
	if _, carriesPrompt := RelayCommandPromptBlocks(command); retainsPromptInput(outcome) && carriesPrompt && !parkQuestion {
		input := snapshot.QuotaPromptContexts[commandID]
		delete(snapshot.QuotaPromptContexts, commandID)
		var hidden []string
		if context, ok := snapshot.MailboxPromptContexts[commandID]; ok {
			hidden = append(hidden, context)
		}
		if context, ok := snapshot.FrozenPromptContexts[commandID]; ok {
			hidden = append(hidden, context)
		}
		if context := snapshot.PendingPromptContext; context != nil &&
			context.AttachedCommandID != nil && *context.AttachedCommandID == commandID {
			hidden = append(hidden, context.Text)
		}
		for _, context := range snapshot.PendingUserShellContexts {
			if context.AttachedCommandID != nil && *context.AttachedCommandID == commandID {
				hidden = append(hidden, context.Text)
			}
		}
		if len(hidden) > 0 {
			input = append(input, acpschema.ContentBlock{
				Kind: acpschema.ContentBlockKindResource,
				Resource: &acpschema.EmbeddedResource{
					Resource: acpschema.EmbeddedResourceResource{
						TextResourceContents: &acpschema.TextResourceContents{
							Text: strings.Join(hidden, "\n\n"),
							URI:  HiddenPromptContextURI,
						},
					},
				},
			})
		}
		generatedRetry := false
		switch command.(type) {
		case RelayCommandResumeAfterQuota, RelayCommandContinueAuthorizedWork:
			generatedRetry = true
		default:
			producer, ok := GeneratedPromptOf(CarriedCommand(commandID))
			generatedRetry = ok && (producer == GeneratedPromptQuotaRetry || producer == GeneratedPromptAuthenticationRetry)
		}
		// Restart continuations dispatch only a note; retain the carried
		// payload.
		if !generatedRetry {
			if blocks, ok := RelayCommandPromptBlocks(command); ok {
				input = append(input, blocks...)
			}
		}
		if steered, ok := snapshot.SteeredPromptContexts[commandID]; ok {
			delete(snapshot.SteeredPromptContexts, commandID)
			input = append(input, steered...)
		}
		snapshot.QuotaInterruptedInput = append(snapshot.QuotaInterruptedInput, input...)
	} else {
		delete(snapshot.QuotaPromptContexts, commandID)
		delete(snapshot.SteeredPromptContexts, commandID)
	}
	delete(snapshot.FrozenPromptContexts, commandID)
	cancelReceiver, hasCancelReceiver := snapshot.CancelSteerReceivers[commandID]
	delete(snapshot.CancelSteerReceivers, commandID)
	var cancelReceiverID *string
	if hasCancelReceiver {
		cancelReceiverID = &cancelReceiver
	}
	incompatible := func() error {
		return fmt.Errorf("relay command %s has incompatible completion outcome %s",
			relayKindDebug(RelayCommandKindOf(command)), relayOutcomeDebug(outcome))
	}
	switch command := command.(type) {
	case RelayCommandPrompt, RelayCommandHandbackReminder, RelayCommandHoldFollowUp, RelayCommandParkQuestion, RelayCommandMailboxWake,
		RelayCommandContinueAuthorizedWork, RelayCommandResumeAfterQuota:
		if _, ok := outcome.(RelayCommandOutcomePrompt); !ok {
			return incompatible()
		}
		if snapshot.ActivePrompt != nil && snapshot.ActivePrompt.CommandID == commandID {
			snapshot.ActivePrompt = nil
			if snapshot.CancellingPromptID != nil && *snapshot.CancellingPromptID == commandID {
				snapshot.CancellingPromptID = nil
			}
		}
		// ACP completion must not settle a later native goal turn.
		if !snapshot.Goal.Running() {
			snapshot.HarnessTurn = nil
		}
		if snapshot.Execution == RelayExecutionStateRunning && !snapshot.Goal.Running() {
			snapshot.Execution = RelayExecutionStateIdle
		}
		detachPromptContexts(snapshot, commandID)
		delete(snapshot.MailboxPromptContexts, commandID)
	case RelayCommandRunUserShell:
		shell, ok := outcome.(RelayCommandOutcomeUserShell)
		if !ok {
			return incompatible()
		}
		delete(snapshot.ActiveUserShells, commandID)
		handled, ok := snapshot.HandledCommands[commandID]
		if !ok {
			return errors.New("completed user shell is not in the ledger")
		}
		snapshot.PendingUserShellContexts = append(snapshot.PendingUserShellContexts, PendingUserShellContext{
			ShellCommandID:  commandID,
			AcceptedOrdinal: handled.AcceptedOrdinal,
			Text:            shell.Result.PromptContext(),
		})
	case RelayCommandCancelUserShell:
		if _, ok := outcome.(RelayCommandOutcomeUserShellCancelled); !ok {
			return incompatible()
		}
	case RelayCommandRemoveQueuedPrompt:
		changed, ok := outcome.(RelayCommandOutcomeQueueChanged)
		if !ok {
			return incompatible()
		}
		queued := queuedIndex(snapshot, command.QueuedCommandID) >= 0
		if !queued || !slices.Equal(changed.RemovedCommandIds, []string{command.QueuedCommandID}) {
			return errors.New("removed queue outcome does not match the durable queue")
		}
		if err := terminalizeRemovedPrompts(snapshot, changed.RemovedCommandIds, ordinal); err != nil {
			return err
		}
	case RelayCommandClearQueuedPrompts:
		changed, ok := outcome.(RelayCommandOutcomeQueueChanged)
		if !ok {
			return incompatible()
		}
		all := make([]string, 0, len(snapshot.QueuedPrompts))
		removable := make([]string, 0, len(snapshot.QueuedPrompts))
		for _, queued := range snapshot.QueuedPrompts {
			all = append(all, queued.CommandID)
			if snapshot.RemovableQueuedPrompt(queued.CommandID) {
				removable = append(removable, queued.CommandID)
			}
		}
		// Journals from older workers hold the whole removable queue at
		// finish, or the whole queue.
		if !slices.Equal(snapshot.ClearedQueuedPrompts(commandID), changed.RemovedCommandIds) &&
			!slices.Equal(removable, changed.RemovedCommandIds) && !slices.Equal(all, changed.RemovedCommandIds) {
			return errors.New("cleared queue outcome does not match the durable queue")
		}
		if err := terminalizeRemovedPrompts(snapshot, changed.RemovedCommandIds, ordinal); err != nil {
			return err
		}
	case RelayCommandSetConfig:
		if _, ok := outcome.(RelayCommandOutcomeConfigured); !ok {
			return incompatible()
		}
		value := command.Value
		// A mode request is sent as the listed value it matches, and the
		// catalogue journaled before this completion reports that value.
		// Readers match the Plan id exactly, so keep the value the session
		// uses rather than the request's spelling.
		if command.Key == "mode" || command.Key == "collaboration_mode" {
			if applied := ConfigCurrentValue(snapshot.ConfigOptions, command.Key); applied != nil {
				value = *applied
			}
		}
		snapshot.Config[command.Key] = value
		AcceptedSessionConfigRecordCompleted(snapshot.Config, command.Key, command.Value, snapshot.ConfigOptions)
	case RelayCommandSetSessionMode:
		if _, ok := outcome.(RelayCommandOutcomeSessionModeSet); !ok {
			return incompatible()
		}
		snapshot.Config["mode"] = command.ModeID
	case RelayCommandRestoreExecutionMode:
		if _, ok := outcome.(RelayCommandOutcomeConfigured); !ok {
			return incompatible()
		}
	case RelayCommandRecordLocalHandback:
		switch outcome := outcome.(type) {
		case RelayCommandOutcomeNoticeRecorded:
			settleHandbackQuota(snapshot, &command.Handback)
		case RelayCommandOutcomeQueueChanged:
			if err := terminalizeRemovedPrompts(snapshot, outcome.RemovedCommandIds, ordinal); err != nil {
				return err
			}
			settleHandbackQuota(snapshot, &command.Handback)
		default:
			return incompatible()
		}
	case RelayCommandSeedAssessmentContext, RelayCommandDismissQuestion, RelayCommandClearNotifications,
		RelayCommandNotificationsRead, RelayCommandInstallPromptContext, RelayCommandSetReviewOpen,
		RelayCommandRecordLocalFinish, RelayCommandRecordNotice,
		RelayCommandSetQuotaRecovery, RelayCommandSetSubagentWait, RelayCommandDeliverMailboxEvent:
		if _, ok := outcome.(RelayCommandOutcomeNoticeRecorded); !ok {
			return incompatible()
		}
	case RelayCommandGoalControl:
		if _, ok := outcome.(RelayCommandOutcomeGoalControlled); !ok {
			return incompatible()
		}
	case RelayCommandCancelTurnTarget:
		if _, ok := outcome.(RelayCommandOutcomeCancelled); !ok {
			return incompatible()
		}
		if target, ok := command.Target.(TurnInterruptTargetAutonomous); ok &&
			snapshot.CancellingHarnessTurn != nil && snapshot.CancellingHarnessTurn.FirstOrdinal == target.StartOrdinal {
			applied := *snapshot.CancellingHarnessTurn
			applied.Applied = true
			snapshot.CancellingHarnessTurn = &applied
		}
	case RelayCommandCancelTurnFor, RelayCommandApplyQueuedFor:
		// A cancel acknowledgement does not end its originating prompt, and
		// must never retarget cancellation to a later one.
		if _, ok := outcome.(RelayCommandOutcomeCancelled); !ok {
			return incompatible()
		}
	case RelayCommandResolveSteering:
		if _, ok := outcome.(RelayCommandOutcomeNoticeRecorded); !ok {
			return incompatible()
		}
		if snapshot.Steering != nil {
			if snapshot.Steering.CommandID != command.SteeringID {
				return errors.New("steering identity changed")
			}
			snapshot.applySteeringDecision(SteeringEventResolveCompleted{})
		}
	case RelayCommandCancel, RelayCommandCancelTurn, RelayCommandSteer:
		_, isCancel := command.(RelayCommandCancel)
		_, isCancelTurn := command.(RelayCommandCancelTurn)
		switch outcome := outcome.(type) {
		case RelayCommandOutcomeCancelled:
			if !isCancel && !isCancelTurn {
				return incompatible()
			}
			if target := snapshot.CancellingHarnessTurn; target != nil {
				applied := *target
				applied.Applied = true
				snapshot.CancellingHarnessTurn = &applied
			}
		case RelayCommandOutcomeSteered:
			if isCancelTurn {
				return incompatible()
			}
			if err := applySteered(snapshot, commandID, command, cancelReceiverID, outcome.QueuedCommandID, isCancel, ordinal); err != nil {
				return err
			}
		case RelayCommandOutcomeSteeringReturned:
			if isCancelTurn {
				return incompatible()
			}
			if isCancel {
				snapshot.CancellingPromptID = nil
			}
			// The turn it targeted had already ended, so nothing was
			// delivered and there is nothing for the user to decide: the
			// prompt runs next from the queue.
			if snapshot.Steering != nil {
				snapshot.applySteeringDecision(SteeringEventReturned{CommandID: commandID})
			}
		default:
			return incompatible()
		}
	case RelayCommandClose:
		if _, ok := outcome.(RelayCommandOutcomeClosed); !ok {
			return incompatible()
		}
		snapshot.Execution = RelayExecutionStateClosed
		snapshot.ActivePrompt = nil
	case RelayCommandCompleteCheckpoint:
		if _, ok := outcome.(RelayCommandOutcomeCheckpointCompleted); !ok {
			return incompatible()
		}
		if snapshot.CheckpointBarrier == nil || *snapshot.CheckpointBarrier != command.BarrierCommandID {
			return errors.New("checkpoint completion does not match the active barrier")
		}
		if snapshot.CheckpointReadyThrough == nil {
			return errors.New("checkpoint barrier was not ready")
		}
		if snapshot.CheckpointReadyDigest == nil {
			return errors.New("checkpoint barrier ready digest is missing")
		}
		snapshot.RecoveryFloorOrdinal = *snapshot.CheckpointReadyThrough
		snapshot.RecoveryFloorDigest = *snapshot.CheckpointReadyDigest
		releaseCheckpointBarrier(snapshot, command.BarrierCommandID, ordinal)
	case RelayCommandReleaseCheckpoint:
		if _, ok := outcome.(RelayCommandOutcomeCheckpointReleased); !ok {
			return incompatible()
		}
		if snapshot.CheckpointBarrier == nil || *snapshot.CheckpointBarrier != command.BarrierCommandID {
			return errors.New("checkpoint release does not match the active barrier")
		}
		if snapshot.CheckpointReadyThrough == nil {
			return errors.New("checkpoint barrier was not ready")
		}
		// Dispatch resumes, but the recovery floor stays where the last
		// installed archive left it: nothing yet proves this archive reached
		// the controller's disk.
		releaseCheckpointBarrier(snapshot, command.BarrierCommandID, ordinal)
	case RelayCommandAdvanceRecoveryFloor:
		if _, ok := outcome.(RelayCommandOutcomeRecoveryFloorAdvanced); !ok {
			return incompatible()
		}
		if command.Through.Ordinal < snapshot.RecoveryFloorOrdinal {
			return errors.New("recovery floor cannot move back")
		}
		snapshot.RecoveryFloorOrdinal = command.Through.Ordinal
		snapshot.RecoveryFloorDigest = command.Through.Digest
	case RelayCommandClearContext:
		cleared, ok := outcome.(RelayCommandOutcomeContextCleared)
		if !ok {
			return incompatible()
		}
		applyContextCleared(snapshot, &cleared, ordinal)
	case RelayCommandBeginCheckpoint:
		return errors.New("checkpoint barriers complete through checkpoint-ready")
	default:
		return incompatible()
	}

	s.FinalizeSteeringAndCancelling()
	switch outcome := outcome.(type) {
	case RelayCommandOutcomeSteered:
		s.applyDeliveredCommandContext(outcome.QueuedCommandID, false, ordinal)
	case RelayCommandOutcomePrompt:
		if quiet {
			break
		}
		s.endTurnMessage(outcome.StopReason)
		s.applyPromptCompletionAssessment(commandID, outcome.StopReason, outcome.Diagnostic, ordinal, recordedAtMs)
	case RelayCommandOutcomeContextCleared:
		s.applyContextClearedAssessment(ordinal)
	default:
	}
	if _, err := s.CompactTerminalCommands(); err != nil {
		return err
	}
	switch outcome.(type) {
	case RelayCommandOutcomePrompt, RelayCommandOutcomeSteered:
		s.NativeSessionUsed = true
		s.RecordNativeUse(NativeSessionUseUsed)
	default:
	}
	return nil
}

// relayKindDebug renders a command kind as Rust's {:?} does: the variant name.
func relayKindDebug(kind RelayCommandKind) string {
	var b strings.Builder
	for _, part := range strings.Split(string(kind), "_") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}

// relayOutcomeDebug names an outcome for an error message.
func relayOutcomeDebug(outcome RelayCommandOutcome) string {
	encoded, err := relayMarshalJSON(outcome)
	if err != nil {
		return fmt.Sprintf("%T", outcome)
	}
	return string(encoded)
}

func releaseCheckpointBarrier(snapshot *RelaySnapshot, barrierCommandID string, ordinal uint64) {
	snapshot.CheckpointBarrier = nil
	snapshot.CheckpointReadyThrough = nil
	snapshot.CheckpointReadyDigest = nil
	setDispatchState(snapshot, barrierCommandID, RelayDispatchStateCompleted)
	updateHandled(snapshot, barrierCommandID, func(handled *HandledRelayCommand) {
		handled.TerminalOrdinal = &ordinal
	})
}

func applySteered(snapshot *RelaySnapshot, commandID string, control RelayCommand, cancelReceiver *string, queuedCommandID string, isCancel bool, ordinal uint64) error {
	if snapshot.Steering != nil {
		snapshot.applySteeringDecision(SteeringEventApplied{CommandID: commandID})
	}
	if len(snapshot.QueuedPrompts) == 0 {
		return errors.New("steered prompt is no longer queued")
	}
	queued := snapshot.QueuedPrompts[0]
	if queued.CommandID != queuedCommandID {
		return errors.New("steered prompt is not the queued prompt head")
	}
	target, ok := snapshot.Dispatches[queuedCommandID]
	if !ok {
		return errors.New("steered unknown queued prompt")
	}
	steered, prompt := RelayCommandPromptBlocks(target.Command)
	if target.State != RelayDispatchStateQueued || !prompt {
		return errors.New("steered target is not a queued prompt")
	}
	steered = slices.Clone(steered)
	var receiver *string
	switch control := control.(type) {
	case RelayCommandSteer:
		activePromptID := control.ActivePromptID
		receiver = &activePromptID
	case RelayCommandCancel:
		receiver = cancelReceiver
	case RelayCommandSetReviewOpen, RelayCommandRecordLocalHandback, RelayCommandRecordLocalFinish,
		RelayCommandInstallPromptContext, RelayCommandSeedAssessmentContext, RelayCommandDismissQuestion,
		RelayCommandClearNotifications, RelayCommandNotificationsRead, RelayCommandClearContext,
		RelayCommandPrompt, RelayCommandSetSubagentWait, RelayCommandHandbackReminder,
		RelayCommandHoldFollowUp, RelayCommandParkQuestion, RelayCommandDeliverMailboxEvent, RelayCommandMailboxWake,
		RelayCommandContinueAuthorizedWork, RelayCommandSetQuotaRecovery, RelayCommandResumeAfterQuota,
		RelayCommandRunUserShell, RelayCommandCancelUserShell, RelayCommandRemoveQueuedPrompt,
		RelayCommandClearQueuedPrompts, RelayCommandSetConfig, RelayCommandRestoreExecutionMode,
		RelayCommandGoalControl, RelayCommandSetSessionMode, RelayCommandCancelTurn,
		RelayCommandCancelTurnFor, RelayCommandCancelTurnTarget, RelayCommandApplyQueuedFor,
		RelayCommandResolveSteering, RelayCommandClose, RelayCommandBeginCheckpoint,
		RelayCommandCompleteCheckpoint, RelayCommandReleaseCheckpoint, RelayCommandAdvanceRecoveryFloor,
		RelayCommandRecordNotice:
		panic("unreachable: a steer is a Cancel or a Steer")
	}
	setDispatchState(snapshot, queuedCommandID, RelayDispatchStateCompleted)
	if receiver != nil {
		if _, ok := snapshot.Dispatches[*receiver]; ok {
			if snapshot.SteeredPromptContexts == nil {
				snapshot.SteeredPromptContexts = map[string][]acpschema.ContentBlock{}
			}
			snapshot.SteeredPromptContexts[*receiver] = append(snapshot.SteeredPromptContexts[*receiver], steered...)
		} else if handled, ok := snapshot.HandledCommands[*receiver]; ok && handled.Outcome != nil &&
			retainsPromptInput(handled.Outcome) {
			// The acknowledgement can follow the refused turn.
			snapshot.QuotaInterruptedInput = append(snapshot.QuotaInterruptedInput, steered...)
		}
	}
	if !updateHandled(snapshot, queuedCommandID, func(handled *HandledRelayCommand) {
		handled.TerminalOrdinal = &ordinal
	}) {
		return errors.New("steered prompt is not in the ledger")
	}
	snapshot.QueuedPrompts = slices.Delete(snapshot.QueuedPrompts, 0, 1)
	detachPromptContexts(snapshot, queuedCommandID)
	if isCancel {
		snapshot.CancellingPromptID = nil
	}
	return nil
}

func applyContextCleared(snapshot *RelaySnapshot, cleared *RelayCommandOutcomeContextCleared, ordinal uint64) {
	snapshot.Continuation.Suppressed = true
	nativeSessionID := cleared.NativeSessionID
	snapshot.NativeSessionID = &nativeSessionID
	snapshot.NativeSessionOpenedOrdinal = &ordinal
	snapshot.NativeSessionUsed = false
	snapshot.RecordNativeUse(NativeSessionUseUnused)
	snapshot.NativeContinuityLost = false
	snapshot.ReplacedUnusedNativeSessionID = nil
	snapshot.PendingPromptContext = nil
	if cleared.Memory != nil && strings.TrimSpace(*cleared.Memory) != "" {
		snapshot.PendingPromptContext = &PendingPromptContext{Text: *cleared.Memory}
	}
	snapshot.PendingUserShellContexts = nil
	var discardedKeys []string
	for _, pending := range snapshot.PendingMailboxEvents {
		discardedKeys = append(discardedKeys, pending.Key)
	}
	snapshot.PendingMailboxEvents = nil
	if lease := snapshot.MailboxHookLease; lease != nil {
		for _, leased := range lease.Events {
			discardedKeys = append(discardedKeys, leased.Key)
		}
		snapshot.MailboxHookLease = nil
	}
	// Cleared, unobserved mail has no delivery pin and uses the rolling window.
	retainDeliveredMailboxEventKeys(snapshot, discardedKeys, ordinal, nil)
	snapshot.MailboxPromptContexts = nil
	snapshot.FrozenPromptContexts = nil
	snapshot.QuotaInterruptedInput = nil
	snapshot.QuotaPromptContexts = nil
	snapshot.SteeredPromptContexts = nil
	snapshot.CancelSteerReceivers = nil
	snapshot.ActivityTurnStartedAtMs = nil
	snapshot.HarnessTurn = nil
	snapshot.CapacityRetry = nil
	snapshot.NativeAgents = nil
	snapshot.Goal = GoalState{Capability: snapshot.Goal.Capability, Known: true}
	snapshot.Execution = RelayExecutionStateIdle
}

func (s *RelaySnapshot) ApplyCommandRejected(commandID string, command RelayCommandKind, message string, ordinal uint64) error {
	return s.applyCommandTerminated(commandID, command, message, RelayDispatchStateRejected, nil, nil, ordinal, 0)
}

func (s *RelaySnapshot) ApplyCommandInterrupted(commandID string, command RelayCommandKind, message string, reason *OutcomeReason, continuationID *string, ordinal uint64, recordedAtMs int64) error {
	return s.applyCommandTerminated(commandID, command, message, RelayDispatchStateInterrupted, reason, continuationID, ordinal, recordedAtMs)
}

func (s *RelaySnapshot) applyCommandTerminated(commandID string, observedCommand RelayCommandKind, message string, state RelayDispatchState,
	reason *OutcomeReason, continuationID *string, ordinal uint64, recordedAtMs int64) error {
	snapshot := s

	if pending := snapshot.RetryAssessment; pending != nil && pending.CommandID == commandID {
		snapshot.RetryAssessment = nil
	}
	dispatch, ok := snapshot.Dispatches[commandID]
	if !ok {
		return fmt.Errorf("terminated unknown relay command %s", commandID)
	}
	command := dispatch.Command
	if IsParkQuestion(commandID) {
		snapshot.parkQuestionEnded(false, ordinal)
	}
	// A prompt in flight when the worker restarted may have reached the
	// harness before its use was recorded. The interruption itself records
	// that evidence, so no separate snapshot write can be lost to a crash or
	// grow a full snapshot before this event shrinks it.
	workerRestarted := reason != nil && *reason == OutcomeReasonWorkerRestarted
	mayHaveReachedAgent := state == RelayDispatchStateInterrupted && workerRestarted && dispatch.PromptMayHaveReachedAgent()
	if RelayCommandKindOf(command) != observedCommand {
		return fmt.Errorf("terminated command %s has the wrong command identity", commandID)
	}
	if snapshot.Steering != nil {
		if state == RelayDispatchStateRejected {
			snapshot.applySteeringDecision(SteeringEventFailed{CommandID: commandID, Message: message})
		} else {
			snapshot.applySteeringDecision(SteeringEventInterrupted{CommandID: commandID, Message: message})
		}
	}
	switch command := command.(type) {
	case RelayCommandCancelTurnFor:
		if snapshot.CancellingPromptID != nil && *snapshot.CancellingPromptID == command.ActivePromptID {
			snapshot.CancellingPromptID = nil
		}
	case RelayCommandApplyQueuedFor:
		if snapshot.CancellingPromptID != nil && *snapshot.CancellingPromptID == command.ActivePromptID {
			snapshot.CancellingPromptID = nil
		}
	case RelayCommandCancelTurnTarget:
		clearPrompt := func(promptID string) {
			if snapshot.CancellingPromptID != nil && *snapshot.CancellingPromptID == promptID {
				snapshot.CancellingPromptID = nil
			}
		}
		switch target := command.Target.(type) {
		case TurnInterruptTargetActivePrompt:
			clearPrompt(target.CommandID)
		case TurnInterruptTargetQueuedRestart:
			clearPrompt(target.CommandID)
		case TurnInterruptTargetCapacityRetry:
			clearPrompt(target.CommandID)
		case TurnInterruptTargetGoalResume, TurnInterruptTargetQuotaRecovery:
		case TurnInterruptTargetAutonomous:
			if stop := snapshot.CancellingHarnessTurn; stop != nil && stop.FirstOrdinal == target.StartOrdinal && !stop.Applied {
				snapshot.CancellingHarnessTurn = nil
			}
		}
	case RelayCommandCancel, RelayCommandCancelTurn:
		snapshot.CancellingPromptID = nil
		// A refused stop leaves the turn running. Admission refuses a second
		// stop while one is pending, so an acknowledged stop is the only one
		// this can meet.
		if snapshot.CancellingHarnessTurn != nil && !snapshot.CancellingHarnessTurn.Applied {
			snapshot.CancellingHarnessTurn = nil
		}
	default:
	}
	setDispatchState(snapshot, commandID, state)
	if mayHaveReachedAgent {
		snapshot.NativeSessionUsed = true
		snapshot.RecordNativeUse(NativeSessionUseUsed)
	}
	if !updateHandled(snapshot, commandID, func(handled *HandledRelayCommand) {
		handled.TerminalOrdinal = &ordinal
		failure := message
		handled.Failure = &failure
	}) {
		return fmt.Errorf("terminated command %s is not in the ledger", commandID)
	}
	snapshot.QueuedPrompts = slices.DeleteFunc(snapshot.QueuedPrompts, func(queued QueuedRelayPrompt) bool {
		return queued.CommandID == commandID
	})
	delete(snapshot.CancelSteerReceivers, commandID)
	mailboxContext, hasMailboxContext := snapshot.MailboxPromptContexts[commandID]
	delete(snapshot.MailboxPromptContexts, commandID)
	quotaContext, hasQuotaContext := snapshot.QuotaPromptContexts[commandID]
	delete(snapshot.QuotaPromptContexts, commandID)
	steeredContext, hasSteeredContext := snapshot.SteeredPromptContexts[commandID]
	delete(snapshot.SteeredPromptContexts, commandID)
	frozenContext, hasFrozenContext := snapshot.FrozenPromptContexts[commandID]
	delete(snapshot.FrozenPromptContexts, commandID)
	delete(snapshot.ActiveUserShells, commandID)
	if shell, ok := command.(RelayCommandRunUserShell); ok {
		status := UserShellStatusInterrupted
		if state == RelayDispatchStateRejected {
			status = UserShellStatusFailed
		}
		failure := message
		result := UserShellResult{Command: shell.Command, Status: status, Error: &failure}
		snapshot.PendingUserShellContexts = append(snapshot.PendingUserShellContexts, PendingUserShellContext{
			ShellCommandID:  commandID,
			AcceptedOrdinal: snapshot.HandledCommands[commandID].AcceptedOrdinal,
			Text:            result.PromptContext(),
		})
	}
	if snapshot.ActivePrompt != nil && snapshot.ActivePrompt.CommandID == commandID {
		snapshot.ActivePrompt = nil
		if !snapshot.Goal.Running() {
			snapshot.HarnessTurn = nil
			snapshot.Execution = RelayExecutionStateIdle
		}
	}
	if context := snapshot.PendingPromptContext; context != nil && context.AttachedCommandID != nil &&
		*context.AttachedCommandID == commandID {
		detached := *context
		detached.AttachedCommandID = nil
		snapshot.PendingPromptContext = &detached
	}
	for i := range snapshot.PendingUserShellContexts {
		if attached := snapshot.PendingUserShellContexts[i].AttachedCommandID; attached != nil && *attached == commandID {
			snapshot.PendingUserShellContexts[i].AttachedCommandID = nil
		}
	}
	if _, barrier := command.(RelayCommandBeginCheckpoint); barrier &&
		snapshot.CheckpointBarrier != nil && *snapshot.CheckpointBarrier == commandID {
		snapshot.CheckpointBarrier = nil
		snapshot.CheckpointReadyThrough = nil
		snapshot.CheckpointReadyDigest = nil
	}
	if _, clear := command.(RelayCommandClearContext); clear {
		snapshot.ActivityTurnStartedAtMs = nil
		snapshot.Execution = RelayExecutionStateIdle
	}
	if _, closing := command.(RelayCommandClose); closing && snapshot.Execution == RelayExecutionStateClosing {
		snapshot.Execution = RelayExecutionStateIdle
	}
	if continuationID != nil {
		recoveryID := *continuationID
		if _, occupied := snapshot.HandledCommands[recoveryID]; !workerRestarted || observedCommand != RelayCommandKindPrompt ||
			recoveryID != snapshot.RestartContinuationID(commandID) || occupied {
			return fmt.Errorf("invalid interrupted prompt recovery %s", recoveryID)
		}
		acceptedOrdinal := snapshot.HandledCommands[commandID].AcceptedOrdinal
		// Release the old dispatch before installing its replacement. No
		// journal prefix or snapshot can contain two accepted turns.
		if _, err := snapshot.CompactTerminalCommands(); err != nil {
			return err
		}
		if _, ok := RelayCommandPromptBlocks(command); !ok {
			return errors.New("recovery command is not a prompt")
		}
		snapshot.HandledCommands[recoveryID] = HandledRelayCommand{AcceptedOrdinal: acceptedOrdinal}
		snapshot.Dispatches[recoveryID] = RelayDispatchRecord{Command: command, State: RelayDispatchStateQueued}
		snapshot.QueuedPrompts = slices.Insert(snapshot.QueuedPrompts, 0, QueuedRelayPrompt{
			CommandID:   recoveryID,
			CreatedAtMs: recordedAtMs,
		})
		if hasMailboxContext {
			if snapshot.MailboxPromptContexts == nil {
				snapshot.MailboxPromptContexts = map[string]string{}
			}
			snapshot.MailboxPromptContexts[recoveryID] = mailboxContext
		}
		if hasFrozenContext {
			if snapshot.FrozenPromptContexts == nil {
				snapshot.FrozenPromptContexts = map[string]string{}
			}
			snapshot.FrozenPromptContexts[recoveryID] = frozenContext
		}
		if hasQuotaContext {
			if snapshot.QuotaPromptContexts == nil {
				snapshot.QuotaPromptContexts = map[string][]acpschema.ContentBlock{}
			}
			snapshot.QuotaPromptContexts[recoveryID] = quotaContext
		}
		if hasSteeredContext {
			if snapshot.SteeredPromptContexts == nil {
				snapshot.SteeredPromptContexts = map[string][]acpschema.ContentBlock{}
			}
			snapshot.SteeredPromptContexts[recoveryID] = steeredContext
		}
		// This is the same accepted turn, not a fresh mailbox claim. Keep its
		// acceptance and the actual latest input unchanged: input already
		// queued after this turn still supersedes it. A stale retry intent
		// must not also resume it.
		snapshot.CapacityRetry = nil
		snapshot.RetryAssessment = nil
		snapshot.Continuation.QuotaRecovery = nil
	} else {
		retained := slices.Clone(quotaContext)
		retained = append(retained, steeredContext...)
		snapshot.QuotaInterruptedInput = append(retained, snapshot.QuotaInterruptedInput...)
		if hasFrozenContext {
			PrependPendingPromptContext(&snapshot.PendingPromptContext, frozenContext)
		}
	}

	s.FinalizeSteeringAndCancelling()
	if _, err := s.CompactTerminalCommands(); err != nil {
		return err
	}
	return nil
}
