// Port of mj-worker/src/relay/commands.rs.
//
// The relay's durable command queue: acceptance, the claim scheduler,
// terminal receipts, mailbox delivery and the lifecycle barriers.

package worker

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"

	acpschema "github.com/BrokkAi/acp-go/schema"
	acpunstable "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func validateIdentifier(value, name string) error {
	valid := len(value) >= 8 && len(value) <= 128
	for _, character := range value {
		if !valid {
			break
		}
		valid = character < 0x80 && (character >= 'a' && character <= 'z' ||
			character >= 'A' && character <= 'Z' ||
			character >= '0' && character <= '9' ||
			character == '-' || character == '_')
	}
	if !valid {
		return fmt.Errorf("invalid %s", name)
	}
	return nil
}

// relayRandomHex is 16 random bytes in lowercase hex (Rust's getrandom
// followed by mj_core::hex::lower_hex).
func relayRandomHex(purpose string) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate %s: %w", purpose, err)
	}
	return core.LowerHex(random[:]), nil
}

// relayProtocolRefusal is Rust's Ok(Err(relay_protocol_error(...))): a
// command refused with an answer rather than a failure.
func relayProtocolRefusal(code core.RelayErrorCode, message string, retryable bool) *core.RelayProtocolError {
	refusal := core.NewRelayProtocolError(code, message, retryable, nil)
	return &refusal
}

// relayProtocolErrorDebug renders a refusal as Rust's {:?} does, for the
// error messages that embed one.
func relayProtocolErrorDebug(refusal *core.RelayProtocolError) string {
	detail := "None"
	if refusal.Detail != nil {
		detail = fmt.Sprintf("Some(%+v)", refusal.Detail)
	}
	return fmt.Sprintf("RelayProtocolError { code: %s, message: %s, retryable: %t, detail: %s }",
		relayCommandKindDebug(core.RelayCommandKind(refusal.Code)), core.RustDebugString(refusal.Message), refusal.Retryable, detail)
}

// relayCommandEqual is Rust's RelayCommand equality.
func relayCommandEqual(a, b core.RelayCommand) bool {
	return core.RelayCommandsEqual(a, b)
}

// relayStagedSnapshot is a copy of the snapshot whose maps, slices and
// in-place-edited records can change without touching the original (Rust's
// RelaySnapshot::clone before a staged commit).
func relayStagedSnapshot(snapshot *core.RelaySnapshot) core.RelaySnapshot {
	next := *snapshot
	next.PendingElicitations = maps.Clone(snapshot.PendingElicitations)
	next.NativeAgents = maps.Clone(snapshot.NativeAgents)
	if snapshot.NativeAgentReplay != nil {
		replay := maps.Clone(*snapshot.NativeAgentReplay)
		next.NativeAgentReplay = &replay
	}
	next.CommandRetention = maps.Clone(snapshot.CommandRetention)
	next.Config = maps.Clone(snapshot.Config)
	next.DeliveredMailboxEventKeys = maps.Clone(snapshot.DeliveredMailboxEventKeys)
	next.MailboxPromptContexts = maps.Clone(snapshot.MailboxPromptContexts)
	next.QuotaInterruptedInput = slices.Clone(snapshot.QuotaInterruptedInput)
	if snapshot.QuotaPromptContexts != nil {
		next.QuotaPromptContexts = make(map[string][]acpschema.ContentBlock, len(snapshot.QuotaPromptContexts))
		for commandID, blocks := range snapshot.QuotaPromptContexts {
			next.QuotaPromptContexts[commandID] = slices.Clone(blocks)
		}
	}
	if snapshot.SteeredPromptContexts != nil {
		next.SteeredPromptContexts = make(map[string][]acpschema.ContentBlock, len(snapshot.SteeredPromptContexts))
		for commandID, blocks := range snapshot.SteeredPromptContexts {
			next.SteeredPromptContexts[commandID] = slices.Clone(blocks)
		}
	}
	next.FrozenPromptContexts = maps.Clone(snapshot.FrozenPromptContexts)
	next.CancelSteerReceivers = maps.Clone(snapshot.CancelSteerReceivers)
	next.ActiveUserShells = maps.Clone(snapshot.ActiveUserShells)
	next.HandledCommands = maps.Clone(snapshot.HandledCommands)
	next.Dispatches = maps.Clone(snapshot.Dispatches)
	next.AssessmentQuestions = slices.Clone(snapshot.AssessmentQuestions)
	next.InitialCommandIDs = slices.Clone(snapshot.InitialCommandIDs)
	next.QueuedPrompts = slices.Clone(snapshot.QueuedPrompts)
	next.PendingUserShellContexts = slices.Clone(snapshot.PendingUserShellContexts)
	next.ScheduledWakes = slices.Clone(snapshot.ScheduledWakes)
	next.PendingMailboxEvents = slices.Clone(snapshot.PendingMailboxEvents)
	if snapshot.PendingPromptContext != nil {
		context := *snapshot.PendingPromptContext
		next.PendingPromptContext = &context
	}
	return next
}

// relayVerifyPromptAttachments reads every image and file a prompt in the
// stable ACP schema references from the worker's store. The attachment module
// reads the unstable schema; the two share the wire form, so the prompt
// crosses by its JSON.
func relayVerifyPromptAttachments(root string, prompt []acpschema.ContentBlock) error {
	encoded, err := json.Marshal(prompt)
	if err != nil {
		return err
	}
	var unstable []acpunstable.ContentBlock
	if err := json.Unmarshal(encoded, &unstable); err != nil {
		return err
	}
	store := core.AttachmentStoreWorker(root)
	references, err := core.References(unstable)
	if err != nil {
		return err
	}
	for i := range references {
		if _, err := store.Read(&references[i]); err != nil {
			return err
		}
	}
	files, err := core.FileReferences(unstable)
	if err != nil {
		return err
	}
	for i := range files {
		if _, err := store.ReadFile(&files[i]); err != nil {
			return err
		}
	}
	return nil
}

// BeginPendingParkedMove claims destination ownership before recording its
// identity or changing input.
func (r *DurableRelay) BeginPendingParkedMove() error {
	parked := r.pendingParkedMove
	if parked == nil {
		return nil
	}
	marker := core.ParkedMoveStartedMarker(parked.OperationID)
	if _, started := r.snapshot.HandledCommands[marker]; started {
		return nil
	}
	next := r.snapshot.Clone()
	if next.HandledCommands == nil {
		next.HandledCommands = map[string]core.HandledRelayCommand{}
	}
	next.HandledCommands[marker] = r.parkedMoveReceipt()
	return r.commitSnapshot(next)
}

func (r *DurableRelay) parkedMoveReceipt() core.HandledRelayCommand {
	return core.HandledRelayCommand{
		AcceptedOrdinal:  r.snapshot.LatestOrdinal,
		TerminalIdentity: nil,
		TerminalOrdinal:  nil,
		Outcome:          nil,
		Failure:          nil,
	}
}

// ApplyParkedMoveLaunch applies the durable Move prefix before runtime
// dispatch or control attachment. Each journal command tolerates a crash
// before the final snapshot marker.
func (r *DurableRelay) ApplyParkedMoveLaunch(parked *core.ParkedMoveLaunch) error {
	marker := core.ParkedMoveAppliedMarker(parked.OperationID)
	if _, handled := r.snapshot.HandledCommands[marker]; handled {
		return nil
	}
	if parked.DiscardQueuedPrompts {
		_, refusal, err := r.submitCommandInner("parked-move-discard-"+parked.OperationID, core.RelayCommandClearQueuedPrompts{}, false, nil)
		if err != nil {
			return err
		}
		if refusal != nil {
			return fmt.Errorf("apply parked Move queue discard: %s", refusal.Message)
		}
	}
	if continuation := parked.QuotaContinuation; continuation != nil {
		_, refusal, err := r.submitCommandInner(continuation.CommandID, continuation.Command, true, nil)
		if err != nil {
			return err
		}
		if refusal != nil {
			return fmt.Errorf("apply parked Move continuation: %s", refusal.Message)
		}
	}
	if handoff := parked.PromptContext; handoff != nil && strings.TrimSpace(*handoff) == "" {
		return errors.New("pending prompt context is empty")
	}
	var selectors []string
	if parked.DiscardNativeSessionID != nil {
		selectors = []string{"model", "effort"}
	}
	return r.commitWithRetirement(selectors, func(next *core.RelaySnapshot) error {
		if handoff := parked.PromptContext; handoff != nil {
			if next.ActivePrompt != nil ||
				(next.PendingPromptContext != nil && next.PendingPromptContext.AttachedCommandID != nil) {
				return errors.New("cannot replace prompt context while its prompt is active")
			}
			switch context := next.PendingPromptContext; {
			case context != nil && context.Text != *handoff:
				context.Text += "\n\n" + *handoff
			case context != nil:
			default:
				next.PendingPromptContext = &core.PendingPromptContext{Text: *handoff, AttachedCommandID: nil}
			}
		}
		if next.HandledCommands == nil {
			next.HandledCommands = map[string]core.HandledRelayCommand{}
		}
		// Context and marker share this atomic snapshot: replay cannot append
		// twice. This receipt is a durable boot marker, not a dispatchable
		// command.
		next.HandledCommands[marker] = r.parkedMoveReceipt()
		return nil
	})
}

// AdoptLaunch makes launch the launch the accepted model and effort belong
// to, retiring whatever it makes stale from the journal and from the
// runtime's shared view in one step. Another harness cannot restore this
// harness's model or effort, and a launch that names a new initial model
// supersedes the accepted model.
//
// Call with every committed launch: at worker start, after any committed
// reload has rolled forward, and when a reload commits in this process. The
// journal records the launch it last adopted, so a crash between a reload's
// commit and this call is settled by the next start (#1704).
func (r *DurableRelay) AdoptLaunch(launch *core.WorkerLaunchConfig) error {
	// Whether this child was given the handback tool decides whether a
	// finished turn owes a report. It belongs to the accepted launch, so
	// record it even when nothing else about the launch changed.
	r.setHandbackTool(launch.HandbackTool)
	previous := r.snapshot.AcceptedLaunch
	var model, effort bool
	switch {
	case previous == nil:
		// A journal from before the record: which launch accepted its pair
		// is unknown, so keep it and start recording.
	case previous.Harness != launch.Harness:
		model, effort = true, true
	default:
		model = launch.InitialModel != nil &&
			(previous.InitialModel == nil || *launch.InitialModel != *previous.InitialModel)
	}
	adopted := core.AcceptedLaunch{Harness: launch.Harness}
	if launch.InitialModel != nil {
		initial := *launch.InitialModel
		adopted.InitialModel = &initial
	} else if previous != nil && previous.Harness == launch.Harness && previous.InitialModel != nil {
		initial := *previous.InitialModel
		adopted.InitialModel = &initial
	}
	if previous != nil && previous.Harness == adopted.Harness &&
		(previous.InitialModel == nil) == (adopted.InitialModel == nil) &&
		(previous.InitialModel == nil || *previous.InitialModel == *adopted.InitialModel) {
		return nil
	}
	var selectors []string
	if model {
		selectors = append(selectors, "model")
	}
	if effort {
		selectors = append(selectors, "effort")
	}
	changedHarness := previous != nil && previous.Harness != launch.Harness
	if changedHarness {
		selectors = append(selectors, core.SessionModeKeys[:]...)
	}
	if err := r.commitWithRetirement(selectors, func(next *core.RelaySnapshot) error {
		// The old snapshot now includes any held catalogue updates. Carry
		// Plan intent in the same commit that retires the source selector.
		if changedHarness && parkedMoveDiscardNativeSessionID(launch) != nil && r.savedPlan(previous.Harness) == core.RestorePlan {
			next.Config[core.PlanRecoveryID] = string(core.RestorePlan)
		}
		next.AcceptedLaunch = &adopted
		return nil
	}); err != nil {
		return err
	}
	accepted, unlock := r.acceptedConfig.Lock()
	defer unlock()
	if model {
		accepted.Model = nil
	}
	if effort {
		accepted.Effort = nil
	}
	return nil
}

// commitWithRetirement records a retirement and any accompanying launch
// or Move changes in one journal image. An open has no accompanying change.
func (r *DurableRelay) commitWithRetirement(selectors []string, apply func(*core.RelaySnapshot) error) error {
	if len(selectors) > 0 {
		// Replay any held catalogue changes before selecting the retired IDs.
		if err := r.prepareJournalAppend(nil, core.RelayObservationConfigurationRetired{}); err != nil {
			return err
		}
		retired := r.snapshot.ConfigurationRetirement(selectors...)
		if len(retired.Keys) > 0 {
			batch := r.newRelayEventBatch()
			if _, err := r.stageRelayEvent(&batch, nil, retired); err != nil {
				return err
			}
			if apply != nil {
				if err := apply(&batch.after[len(batch.after)-1]); err != nil {
					return err
				}
			}
			return r.commitRelayEventBatch(&batch)
		}
	}
	if apply == nil {
		return nil
	}
	next := r.snapshot.Clone()
	if err := apply(&next); err != nil {
		return err
	}
	return r.commitSnapshot(next)
}

// CompletePendingParkedMove: the destination has opened; commit the Move
// before permitting any work.
func (r *DurableRelay) CompletePendingParkedMove() error {
	if r.pendingParkedMove == nil {
		return nil
	}
	parked := *r.pendingParkedMove
	if err := r.BeginPendingParkedMove(); err != nil {
		return err
	}
	// Keep the pending envelope installed until its atomic commit succeeds.
	if err := r.ApplyParkedMoveLaunch(&parked); err != nil {
		return err
	}
	r.pendingParkedMove = nil
	_, _, err := r.promoteNextQueuedCommand()
	return err
}

func (r *DurableRelay) returnBoundarySteerAfterTurnEnd(activePromptID string) error {
	if r.steeringDeliveryMode.usesAcp() {
		return nil
	}
	steering := r.snapshot.Steering
	if steering == nil || steering.ActivePromptID != activePromptID || !steering.IsSettling() {
		return nil
	}
	operation := *steering
	dispatch, ok := r.snapshot.Dispatches[operation.CommandID]
	if !ok {
		return errors.New("boundary steer command disappeared before its turn ended")
	}
	steer, isSteer := dispatch.Command.(core.RelayCommandSteer)
	if !isSteer || steer.ActivePromptID != operation.ActivePromptID || steer.QueuedPromptID != operation.QueuedPromptID {
		return errors.New("boundary steer command changed before its turn ended")
	}
	if lease := r.hookLease(); lease != nil && lease.Steering != nil &&
		lease.Steering.CommandID == operation.CommandID &&
		lease.Steering.ActivePromptID == operation.ActivePromptID &&
		lease.Steering.QueuedPromptID == operation.QueuedPromptID {
		if err := r.returnMailboxHookLease(core.MailboxHookLeaseReturnReasonTurnEnded); err != nil {
			return err
		}
	}
	commandID := operation.CommandID
	state := r.snapshot.Dispatches[commandID].State
	if state == core.RelayDispatchStateQueued {
		if _, err := r.appendRelayEvent(&commandID, core.RelayObservationCommandStarted{
			CommandID:   commandID,
			StartedAtMs: core.EpochMillis(),
		}); err != nil {
			return err
		}
	} else if state != core.RelayDispatchStatePending {
		return errors.New("boundary steer command is not pending at its turn end")
	}
	kind := core.RelayCommandKindSteer
	_, err := r.appendRelayEvent(&commandID, core.RelayObservationCommandCompleted{
		Command:   &kind,
		CommandID: commandID,
		Outcome:   core.RelayCommandOutcomeSteeringReturned{QueuedCommandID: operation.QueuedPromptID},
	})
	return err
}

// Goal controls govern continuation. Esc interrupts the running turn, even
// when Codex started it inside a prompt that has since finished.
func (r *DurableRelay) cancellableHarnessTurn() *core.StoredHarnessTurn {
	if r.snapshot.ActivePrompt != nil {
		return nil
	}
	if r.harnessTurns == HarnessTurnPolicyCodexAdapter {
		return r.snapshot.HarnessTurn
	}
	// Every other harness that starts turns on its own can be stopped too: a
	// running turn with no way to stop it would block restart for ever.
	return r.snapshot.AutonomousHarnessTurn()
}

func goalResumeInFlight(dispatch core.RelayDispatchRecord) bool {
	control, ok := dispatch.Command.(core.RelayCommandGoalControl)
	return dispatch.State == core.RelayDispatchStateInFlight && ok && control.Action == core.GoalControlActionResume
}

// OwnsUnpromptedInterrupt reports whether target still names the unprompted
// turn (an autonomous harness turn whose stop is pending, or an in-flight
// goal resume) this relay is running, with no prompt of ours active.
func (r *DurableRelay) OwnsUnpromptedInterrupt(target core.TurnInterruptTarget) bool {
	if r.snapshot.ActivePrompt != nil {
		return false
	}
	switch target := target.(type) {
	case core.TurnInterruptTargetAutonomous:
		turn := r.cancellableHarnessTurn()
		stop := r.snapshot.CancellingHarnessTurn
		return turn != nil && turn.FirstOrdinal == target.StartOrdinal &&
			stop != nil && stop.FirstOrdinal == target.StartOrdinal && !stop.Applied
	case core.TurnInterruptTargetGoalResume:
		dispatch, ok := r.snapshot.Dispatches[target.CommandID]
		return ok && goalResumeInFlight(dispatch) && r.cancellableHarnessTurn() == nil
	default:
	}
	return false
}

// resolveTurnInterruptTarget is the one turn an interrupt published now
// would stop, if any: the active prompt, a queued restart continuation, the
// autonomous harness turn, an in-flight goal resume, an armed capacity
// retry, or a waiting quota recovery, in that order.
func (r *DurableRelay) resolveTurnInterruptTarget() core.TurnInterruptTarget {
	if r.checkpointOnly ||
		r.snapshot.CheckpointBarrier != nil ||
		r.snapshot.InPlaceMoveHold != nil ||
		r.closeRequested() ||
		r.snapshot.Execution == core.RelayExecutionStateClosing ||
		r.snapshot.Execution == core.RelayExecutionStateClosed ||
		r.turnCancellationPending() ||
		r.snapshot.CancellingHarnessTurn != nil {
		return nil
	}
	if active := r.snapshot.ActivePrompt; active != nil {
		return core.TurnInterruptTargetActivePrompt{CommandID: active.CommandID}
	}
	for _, queued := range r.snapshot.QueuedPrompts {
		if core.IsRestartContinuation(queued.CommandID) {
			return core.TurnInterruptTargetQueuedRestart{CommandID: queued.CommandID}
		}
	}
	if turn := r.cancellableHarnessTurn(); turn != nil {
		return core.TurnInterruptTargetAutonomous{StartOrdinal: turn.FirstOrdinal}
	}
	for _, commandID := range slices.Sorted(maps.Keys(r.snapshot.Dispatches)) {
		if goalResumeInFlight(r.snapshot.Dispatches[commandID]) {
			return core.TurnInterruptTargetGoalResume{CommandID: commandID}
		}
	}
	if retry := r.snapshot.CapacityRetry; retry != nil && !retry.Submitted {
		return core.TurnInterruptTargetCapacityRetry{CommandID: retry.CommandID}
	}
	if recovery := r.snapshot.Continuation.QuotaRecovery; recovery != nil && !recovery.Submitted {
		return core.TurnInterruptTargetQuotaRecovery{CompletedCommandID: recovery.CompletedCommandID}
	}
	return nil
}

func (r *DurableRelay) resolveTurnInterruptCommand() core.RelayCommand {
	target := r.resolveTurnInterruptTarget()
	if target == nil {
		return nil
	}
	if _, active := target.(core.TurnInterruptTargetActivePrompt); active && r.hasHeldClaudeTurn() {
		// Claude has finished the prompt in ACP and started an autonomous turn.
		return core.RelayCommandCancelTurn{}
	}
	return core.RelayCommandCancelTurnTarget{Target: target}
}

// turnControls: one serialized owner chooses the actions we publish and
// admit.
func (r *DurableRelay) turnControls() core.TurnControls {
	message := func(text string) *string { return &text }
	controls := core.TurnControls{Status: core.TurnControlStatusUnavailable}
	interrupt := r.resolveTurnInterruptCommand()
	if interrupt == nil {
		switch {
		case r.checkpointOnly || r.snapshot.CheckpointBarrier != nil:
			controls.Message = message("A checkpoint is in progress.")
		case r.turnCancellationPending() || r.snapshot.CancellingHarnessTurn != nil:
			controls.Status = core.TurnControlStatusPending
			controls.Message = message("Interrupting…")
		case r.uncertainHeldPrompt() != "":
			controls.Status = core.TurnControlStatusUnconfirmed
			controls.Message = message("Delivery unconfirmed")
		}
		return controls
	}
	controls.Interrupt = interrupt
	if steering := r.snapshot.Steering; steering != nil && steering.HoldsQueue() {
		if _, uncertain := steering.UncertainHeldPrompt(); uncertain {
			controls.Status = core.TurnControlStatusUnconfirmed
			controls.Message = message("Delivery unconfirmed")
		} else {
			controls.Status = core.TurnControlStatusPending
			controls.Message = message("Steering…")
		}
		return controls
	}
	if r.snapshot.ActivePrompt == nil {
		controls.Status = core.TurnControlStatusReady
		controls.Primary = &core.TurnControlAction{Kind: core.TurnControlKindInterrupt, Command: interrupt}
		return controls
	}
	controls.Status = core.TurnControlStatusReady
	primary := core.TurnControlAction{Kind: core.TurnControlKindInterrupt, Command: interrupt}
	if r.hasHeldClaudeTurn() || r.activeMailboxSteer != nil {
		controls.Primary = &primary
		return controls
	}
	// Input that waits for the park question to end can only wait for it.
	// A hidden mailbox wake at the queue head is never a user steering target.
	if len(r.snapshot.QueuedPrompts) > 0 &&
		!core.CarriesMailboxWake(r.snapshot.QueuedPrompts[0].CommandID) &&
		!core.IsParkQuestion(r.snapshot.ActivePrompt.CommandID) {
		head := r.snapshot.QueuedPrompts[0]
		dispatch, dispatched := r.snapshot.Dispatches[head.CommandID]
		canSteer := false
		if dispatched && dispatch.State == core.RelayDispatchStateQueued &&
			r.mailboxCommandCanSteer(head.CommandID, dispatch.Command) {
			if prompt, isPrompt := core.RelayCommandPromptBlocks(dispatch.Command); isPrompt {
				var deliverable bool
				switch r.steeringDeliveryMode {
				case SteeringDeliveryModeAcp, SteeringDeliveryModeAcpWithMailbox:
					deliverable = r.steeringSupported == nil || *r.steeringSupported
				case SteeringDeliveryModeHookPostToolBatch:
					_, deliverable = core.SteeringTextContext(prompt)
				case SteeringDeliveryModeHookTurnEnd:
					deliverable = false
				}
				canSteer = !core.PromptIsSlashCommand(prompt) && deliverable
			}
		}
		if canSteer {
			steer := core.QueuedTurnTarget(&r.snapshot, true)
			if steer == nil {
				panic("active prompt and queue head selected above")
			}
			primary = core.TurnControlAction{Kind: core.TurnControlKindSteer, Command: steer}
		} else {
			var headCommand core.RelayCommand
			if dispatched {
				headCommand = dispatch.Command
			}
			if core.RelayCommandIsConfiguration(headCommand) {
				var settings []string
				for _, queued := range r.snapshot.QueuedPrompts {
					queuedDispatch, ok := r.snapshot.Dispatches[queued.CommandID]
					if !ok {
						break
					}
					config := core.QueueKind(queuedDispatch.Command)
					if config.IsPrompt() {
						break
					}
					label := config.ConfigText()
					if config.Kind == core.CanonicalQueuedCommandKindSetConfig {
						label = config.Key + ": " + config.Value
					}
					settings = append(settings, label)
				}
				controls.Message = message(fmt.Sprintf(
					"Interrupts this turn to apply %s and queued input. Sub-agents continue.", strings.Join(settings, ", ")))
			} else {
				controls.Message = message("Interrupts this turn to run queued input. Sub-agents continue.")
			}
			applyQueued := core.QueuedTurnTarget(&r.snapshot, false)
			if applyQueued == nil {
				panic("active prompt and queue head selected above")
			}
			primary = core.TurnControlAction{Kind: core.TurnControlKindApplyQueued, Command: applyQueued}
		}
	}
	controls.Primary = &primary
	return controls
}

// dispatchLastEffect is the last effect of a dispatch step, nil when the step
// had none (Rust's `.pop()` of the effects).
func dispatchLastEffect(effects []core.DispatchEffect) core.DispatchEffect {
	if len(effects) == 0 {
		return nil
	}
	return effects[len(effects)-1]
}

// uncertainHeldPrompt is the queued prompt an Unconfirmed steer holds, or
// "" when no steer is uncertain.
func (r *DurableRelay) uncertainHeldPrompt() string {
	if r.snapshot.Steering == nil {
		return ""
	}
	prompt, _ := r.snapshot.Steering.UncertainHeldPrompt()
	return prompt
}

// validateTurnControl returns the refusal text as an error (Rust's
// Result<(), String>).
func (r *DurableRelay) validateTurnControl(command core.RelayCommand) error {
	holdsQueue := r.snapshot.Steering != nil && r.snapshot.Steering.HoldsQueue()
	switch command := command.(type) {
	case core.RelayCommandDismissQuestion:
		request := r.snapshot.OpenRequest()
		if request == nil || request.Question != command.Question ||
			r.snapshot.ActivePrompt != nil ||
			r.snapshot.HarnessTurn != nil ||
			len(r.snapshot.QueuedPrompts) > 0 ||
			len(r.snapshot.AssessmentQuestions) > 0 {
			return errors.New(core.PublicRefusalQuestionInactive)
		}
	case core.RelayCommandBeginCheckpoint:
		if !command.PreservesUncertainSteering && r.uncertainHeldPrompt() != "" {
			return errors.New(core.PublicRefusalUncertainSteering)
		}
	case core.RelayCommandCancelTurnTarget:
		current := r.resolveTurnInterruptTarget()
		active, currentActive := current.(core.TurnInterruptTargetActivePrompt)
		promoted := false
		switch target := command.Target.(type) {
		case core.TurnInterruptTargetQueuedRestart:
			promoted = currentActive && target.CommandID == active.CommandID && core.IsRestartContinuation(target.CommandID)
		case core.TurnInterruptTargetCapacityRetry:
			promoted = currentActive && target.CommandID == active.CommandID && core.IsCapacityRetryCommand(target.CommandID)
		default:
		}
		heldClaudeTurn := currentActive && r.hasHeldClaudeTurn()
		if heldClaudeTurn || (!reflect.DeepEqual(current, command.Target) && !promoted) {
			return errors.New(core.PublicRefusalTurnChanged)
		}
	case core.RelayCommandCancelTurnFor:
		active, ok := r.resolveTurnInterruptTarget().(core.TurnInterruptTargetActivePrompt)
		if r.hasHeldClaudeTurn() || !ok || active.CommandID != command.ActivePromptID {
			return errors.New(core.PublicRefusalTurnChanged)
		}
	case core.RelayCommandSteer, core.RelayCommandApplyQueuedFor:
		controls := r.turnControls()
		validation := core.SteerValidation{Command: command, Interrupt: controls.Interrupt}
		if controls.Primary != nil {
			validation.Primary = controls.Primary.Command
		}
		machine := core.DispatchMachineBorrowed(&r.snapshot)
		if valid, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventValidateSteer{Validation: validation})).(core.DispatchEffectSteerValid); ok && valid.Valid {
			return nil
		}
		return errors.New(core.PublicRefusalTurnChanged)
	case core.RelayCommandCancelTurn:
		if r.turnCancellationPending() {
			return errors.New(core.PublicRefusalCancelPending)
		}
	case core.RelayCommandResolveSteering:
		machine := core.DispatchMachineBorrowed(&r.snapshot)
		resolution, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventResolveSteer{SteeringID: command.SteeringID})).(core.DispatchEffectSteerResolution)
		if !ok {
			panic("steering resolution must be decided")
		}
		if resolution.Refusal != "" {
			return errors.New(resolution.Refusal)
		}
	case core.RelayCommandRemoveQueuedPrompt:
		if holdsQueue && r.snapshot.Steering.QueuedPromptID == command.QueuedCommandID && r.snapshot.ActivePrompt != nil {
			return errors.New(core.PublicRefusalWaitRemovePrompt)
		}
	case core.RelayCommandClearQueuedPrompts:
		if holdsQueue && r.snapshot.ActivePrompt != nil {
			return errors.New(core.PublicRefusalWaitClearQueue)
		}
	default:
	}
	return nil
}

// DeliverAgentMessage queues a message from Mjolnir for this worker's own
// agent through the same mailbox that carries peer and sub-agent messages:
// it arrives at the agent's next tool boundary or turn start and never
// starts a turn. key must be unique among this session's messages.
func (r *DurableRelay) DeliverAgentMessage(source, key, text string) error {
	return r.deliverAgentMailboxEvent(source, key, text, false, nil)
}

// DeliverAgentWake is DeliverAgentMessage for an event that wakes the agent.
func (r *DurableRelay) DeliverAgentWake(source, key, text string) error {
	return r.deliverAgentMailboxEvent(source, key, text, true, nil)
}

func (r *DurableRelay) deliverAgentMailboxEvent(source, key, text string, wake bool, stage func(*core.RelaySnapshot)) error {
	createdAtMs := uint64(0)
	if now := core.EpochMillis(); now >= 0 {
		createdAtMs = uint64(now)
	}
	event := core.MailboxEvent{
		Key:         key,
		Source:      source,
		Wake:        wake,
		CreatedAtMs: createdAtMs,
		Body:        core.MailboxEventBodyPlainText{Text: text},
	}
	_, refusal, err := r.submitCommandInner("mailbox-"+key, core.RelayCommandDeliverMailboxEvent{Event: event}, false, stage)
	if err != nil {
		return err
	}
	if refusal != nil {
		return &mailboxEventRefusal{key: key, refusal: refusal}
	}
	return nil
}

// mailboxEventRefusal is a mailbox event the relay refused, with the
// refusal, so a caller that retries can tell a refusal of the request from
// one of the relay's present state.
type mailboxEventRefusal struct {
	key     string
	refusal *core.RelayProtocolError
}

func (e *mailboxEventRefusal) Error() string {
	return fmt.Sprintf("queue agent message %s: %s", e.key, relayProtocolErrorDebug(e.refusal))
}

// submitCommand accepts a command. The protocol error is the command's
// refusal (Rust's inner Err); err is a failure to apply it (the outer Err).
func (r *DurableRelay) submitCommand(commandID string, command core.RelayCommand) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	return r.submitCommandInner(commandID, command, false, nil)
}

// quiescedRejection is the refusal of a change to a quiesced relay.
func (r *DurableRelay) quiescedRejection() *core.RelayProtocolError {
	if !r.isQuiesced() {
		return nil
	}
	return relayProtocolRefusal(core.RelayErrorCodeInvalidState, "relay session is quiescing", false)
}

// verifyExpectedStoreID refuses an in-place Move request bound to another
// relay store.
func (r *DurableRelay) verifyExpectedStoreID(expectedStoreID string) *core.RelayProtocolError {
	if strings.TrimSpace(expectedStoreID) == "" {
		return relayProtocolRefusal(core.RelayErrorCodeInvalidRequest, "expected_store_id is required", false)
	}
	if r.snapshot.StoreID == nil || *r.snapshot.StoreID != expectedStoreID {
		actual := "<none>"
		var actualStoreID *string
		if r.snapshot.StoreID != nil {
			actual = *r.snapshot.StoreID
			copied := *r.snapshot.StoreID
			actualStoreID = &copied
		}
		refusal := core.NewRelayProtocolError(
			core.RelayErrorCodeInvalidState,
			fmt.Sprintf("relay store_id mismatch: expected %s, actual %s", expectedStoreID, actual),
			false,
			core.RelayErrorDetailStoreMismatch{ExpectedStoreID: expectedStoreID, ActualStoreID: actualStoreID},
		)
		return &refusal
	}
	return nil
}

// holdInPlaceMoveDispatch atomically holds queue dispatch for a same-target
// in-place Move and returns the pending commands captured with the hold.
func (r *DurableRelay) holdInPlaceMoveDispatch(operationID, expectedStoreID string) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	if strings.TrimSpace(operationID) == "" {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidRequest, "operation_id is required", false), nil
	}
	if refusal := r.verifyExpectedStoreID(expectedStoreID); refusal != nil {
		return nil, refusal, nil
	}
	if existing := r.snapshot.InPlaceMoveHold; existing != nil {
		if existing.OperationID == operationID {
			return core.RelayResponsePayloadInPlaceMoveDispatchHeld{
				CapturedPendingCommandIDs: slices.Clone(existing.CapturedPendingCommandIDs),
			}, nil, nil
		}
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			fmt.Sprintf("dispatch is already held by in-place move operation %s", existing.OperationID), false), nil
	}
	if refusal := r.quiescedRejection(); refusal != nil {
		return nil, refusal, nil
	}
	captured := make([]string, 0, len(r.snapshot.QueuedPrompts))
	for _, queued := range r.snapshot.QueuedPrompts {
		captured = append(captured, queued.CommandID)
	}
	r.snapshot.InPlaceMoveHold = &core.InPlaceMoveHold{
		OperationID:               operationID,
		CapturedPendingCommandIDs: slices.Clone(captured),
	}
	if err := r.persistSnapshot(); err != nil {
		return nil, nil, err
	}
	return core.RelayResponsePayloadInPlaceMoveDispatchHeld{CapturedPendingCommandIDs: captured}, nil, nil
}

// discardHeldMoveCommands idempotently discards held pending commands for
// the active in-place Move hold of operationID.
func (r *DurableRelay) discardHeldMoveCommands(operationID, expectedStoreID string, commandIDs []string) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	if refusal := r.quiescedRejection(); refusal != nil {
		return nil, refusal, nil
	}
	if refusal := r.verifyExpectedStoreID(expectedStoreID); refusal != nil {
		return nil, refusal, nil
	}
	if r.inPlaceHarnessRestartInFlight != nil {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			"cannot discard held commands while an in-place harness restart is in progress", true), nil
	}
	hold := r.snapshot.InPlaceMoveHold
	if hold == nil {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState, "no active in-place move dispatch hold", false), nil
	}
	if hold.OperationID != operationID {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			fmt.Sprintf("dispatch is held by a different in-place move operation %s", hold.OperationID), false), nil
	}
	captured := slices.Clone(hold.CapturedPendingCommandIDs)
	for _, commandID := range commandIDs {
		if !slices.Contains(captured, commandID) {
			return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidRequest,
				fmt.Sprintf("command %s was not captured by in-place move hold %s", commandID, operationID), false), nil
		}
	}
	for _, commandID := range commandIDs {
		if slices.ContainsFunc(r.snapshot.QueuedPrompts, func(queued core.QueuedRelayPrompt) bool {
			return queued.CommandID == commandID
		}) {
			if _, err := r.RecordCommandRejected(commandID, core.OutcomeReasonAdmissionRejected, "Discarded by in-place move"); err != nil {
				return nil, nil, err
			}
		}
	}
	return core.RelayResponsePayloadHeldMoveCommandsDiscarded{}, nil, nil
}

// submitFrontCommand submits a continuation to the head of the pending
// queue while operationID holds dispatch.
func (r *DurableRelay) submitFrontCommand(operationID, expectedStoreID, commandID string, command core.RelayCommand) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	if refusal := r.verifyExpectedStoreID(expectedStoreID); refusal != nil {
		return nil, refusal, nil
	}
	if r.inPlaceHarnessRestartInFlight != nil {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			"cannot submit to front while an in-place harness restart is in progress", true), nil
	}
	hold := r.snapshot.InPlaceMoveHold
	if hold == nil {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			"SubmitFront requires an active in-place move dispatch hold", false), nil
	}
	if hold.OperationID != operationID {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			fmt.Sprintf("SubmitFront rejected: dispatch is held by a different in-place move operation %s", hold.OperationID), false), nil
	}
	return r.submitCommandInner(commandID, command, true, nil)
}

// releaseInPlaceMoveDispatch idempotently releases the hold of operationID
// and resumes queue promotion.
//
// expectedHarnessRestarted, when set, is whether the requester saw the
// harness restarted. It is checked under the same lock as the release, so a
// pre-commit cancellation or retry cleanup can never release a hold after the
// worker committed or started the destination harness.
func (r *DurableRelay) releaseInPlaceMoveDispatch(operationID, expectedStoreID string, expectedHarnessRestarted *bool) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	if refusal := r.quiescedRejection(); refusal != nil {
		return nil, refusal, nil
	}
	if refusal := r.verifyExpectedStoreID(expectedStoreID); refusal != nil {
		return nil, refusal, nil
	}
	if r.inPlaceHarnessRestartInFlight != nil {
		refusal := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState,
			"cannot release in-place move dispatch hold while an in-place harness restart is in progress", true,
			core.RelayErrorDetailReloadInProgress{OperationID: operationID})
		return nil, &refusal, nil
	}
	hold := r.snapshot.InPlaceMoveHold
	if hold == nil {
		return core.RelayResponsePayloadInPlaceMoveDispatchReleased{}, nil, nil
	}
	if hold.OperationID != operationID {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			fmt.Sprintf("dispatch is held by a different in-place move operation %s", hold.OperationID), false), nil
	}
	phase := hold.ReloadPhase
	if phase != nil && phase.Phase == core.InPlaceReloadPhaseCommitted {
		refusal := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState,
			"cannot release in-place move dispatch hold while a committed harness reload is starting", true,
			core.RelayErrorDetailReloadInProgress{OperationID: operationID})
		return nil, &refusal, nil
	}
	if expected := expectedHarnessRestarted; expected != nil {
		if !*expected && phase != nil && phase.Phase == core.InPlaceReloadPhaseFailedAfterCommit {
			refusal := core.NewRelayProtocolError(core.RelayErrorCodeInternal, phase.Message, false,
				core.RelayErrorDetailReloadFailedAfterCommit{OperationID: operationID})
			return nil, &refusal, nil
		}
		actualRestarted := hold.HarnessRestarted || (phase != nil && phase.Phase == core.InPlaceReloadPhaseStarted)
		if actualRestarted != *expected {
			return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
				"in-place move harness reload state changed before releasing dispatch hold", true), nil
		}
	}
	r.snapshot.InPlaceMoveHold = nil
	if err := r.persistSnapshot(); err != nil {
		return nil, nil, err
	}
	if _, _, err := r.promoteNextQueuedCommand(); err != nil {
		return nil, nil, err
	}
	return core.RelayResponsePayloadInPlaceMoveDispatchReleased{}, nil, nil
}

// admitInPlaceHarnessRestart is the serialized admission of a harness-only
// restart under the in-place Move hold of operationID.
func (r *DurableRelay) admitInPlaceHarnessRestart(operationID, expectedStoreID string) (InPlaceHarnessRestartDecision, *core.RelayProtocolError) {
	if refusal := r.verifyExpectedStoreID(expectedStoreID); refusal != nil {
		return 0, refusal
	}
	hold := r.snapshot.InPlaceMoveHold
	if hold == nil {
		return 0, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			"RestartHarnessInPlace requires an active in-place move dispatch hold", false)
	}
	if hold.OperationID != operationID {
		return 0, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			fmt.Sprintf("RestartHarnessInPlace rejected: dispatch is held by a different in-place move operation %s", hold.OperationID), false)
	}
	if phase := hold.ReloadPhase; phase != nil {
		switch phase.Phase {
		case core.InPlaceReloadPhaseStarted:
			return InPlaceHarnessRestartAlreadyRestarted, nil
		case core.InPlaceReloadPhaseCommitted:
			refusal := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState,
				"in-place harness reload already committed and is starting", true,
				core.RelayErrorDetailReloadInProgress{OperationID: operationID})
			return 0, &refusal
		case core.InPlaceReloadPhaseFailedAfterCommit:
			refusal := core.NewRelayProtocolError(core.RelayErrorCodeInternal, phase.Message, false,
				core.RelayErrorDetailReloadFailedAfterCommit{OperationID: operationID})
			return 0, &refusal
		}
	}
	if r.inPlaceHarnessRestartInFlight != nil {
		refusal := core.NewRelayProtocolError(core.RelayErrorCodeInvalidState, "an in-place harness restart is already in progress", true,
			core.RelayErrorDetailReloadInProgress{OperationID: operationID})
		return 0, &refusal
	}
	if hold.HarnessRestarted {
		return InPlaceHarnessRestartAlreadyRestarted, nil
	}
	if refusal := r.quiescedRejection(); refusal != nil {
		return 0, refusal
	}
	if r.turnInProgress() || r.effectfulCommandInProgress() {
		return 0, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			"cannot restart harness in place while a turn or effectful command is in progress", true)
	}
	inFlight := operationID
	r.inPlaceHarnessRestartInFlight = &inFlight
	return InPlaceHarnessRestartProceed, nil
}

func (r *DurableRelay) cancelInPlaceHarnessRestart(operationID string) {
	if r.inPlaceHarnessRestartInFlight != nil && *r.inPlaceHarnessRestartInFlight == operationID {
		r.inPlaceHarnessRestartInFlight = nil
	}
}

func (r *DurableRelay) markInPlaceHarnessRestarted(operationID, expectedStoreID string) error {
	if r.snapshot.StoreID == nil || *r.snapshot.StoreID != expectedStoreID {
		return fmt.Errorf("relay store_id changed before completing in-place harness restart for %s", operationID)
	}
	if r.inPlaceHarnessRestartInFlight == nil || *r.inPlaceHarnessRestartInFlight != operationID {
		return fmt.Errorf("in-place harness restart for %s is no longer in flight", operationID)
	}
	hold := r.snapshot.InPlaceMoveHold
	if hold == nil {
		return fmt.Errorf("in-place move dispatch hold disappeared before completing harness restart for %s", operationID)
	}
	if hold.OperationID != operationID {
		return fmt.Errorf("in-place move dispatch hold owner changed to %s before completing harness restart for %s", hold.OperationID, operationID)
	}
	hold.HarnessRestarted = true
	hold.ReloadPhase = &core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseStarted}
	if err := r.persistSnapshot(); err != nil {
		return err
	}
	r.inPlaceHarnessRestartInFlight = nil
	return nil
}

// reconcileCommittedReload marks the hold of operationID Committed when the
// worker's launch was accepted from that operation's reload but the relay
// had not yet recorded the commit (a crash between the write-ahead record
// and the relay's Committed phase). A hold with a phase, or one whose harness
// restarted, is left as it is.
func (r *DurableRelay) reconcileCommittedReload(operationID string) error {
	hold := r.snapshot.InPlaceMoveHold
	if hold != nil && hold.OperationID == operationID && hold.ReloadPhase == nil && !hold.HarnessRestarted {
		hold.ReloadPhase = &core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseCommitted}
		return r.persistSnapshot()
	}
	return nil
}

// finishCommittedReload records that the harness a committed reload started
// has configured its session.
func (r *DurableRelay) finishCommittedReload() error {
	if operation, store, ok := r.committedReloadOperation(); ok {
		return r.setReloadPhase(operation, store, core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseStarted})
	}
	return nil
}

// committedReloadOperation is the operation and store of a reload that
// committed and has not yet started its harness (Committed or
// FailedAfterCommit); ok is false when there is none.
func (r *DurableRelay) committedReloadOperation() (operationID, storeID string, ok bool) {
	hold := r.snapshot.InPlaceMoveHold
	if hold == nil || hold.ReloadPhase == nil {
		return "", "", false
	}
	if hold.ReloadPhase.Phase != core.InPlaceReloadPhaseCommitted {
		return "", "", false
	}
	if r.snapshot.StoreID == nil {
		panic("held store")
	}
	return hold.OperationID, *r.snapshot.StoreID, true
}

// failedAfterCommitReloadMessage is the message of a hold whose in-place
// reload already settled as failed after commit (Unix only in Rust).
func (r *DurableRelay) failedAfterCommitReloadMessage() (string, bool) {
	hold := r.snapshot.InPlaceMoveHold
	if hold == nil || hold.ReloadPhase == nil || hold.ReloadPhase.Phase != core.InPlaceReloadPhaseFailedAfterCommit {
		return "", false
	}
	return hold.ReloadPhase.Message, true
}

func (r *DurableRelay) markInPlaceHarnessCommitted(operationID, expectedStoreID string) error {
	return r.setReloadPhase(operationID, expectedStoreID, core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseCommitted})
}

func (r *DurableRelay) markInPlaceHarnessFailedAfterCommit(operationID, expectedStoreID, message string) error {
	return r.setReloadPhase(operationID, expectedStoreID,
		core.InPlaceReloadPhase{Phase: core.InPlaceReloadPhaseFailedAfterCommit, Message: message})
}

func (r *DurableRelay) setReloadPhase(operationID, expectedStoreID string, phase core.InPlaceReloadPhase) error {
	if r.snapshot.StoreID == nil || *r.snapshot.StoreID != expectedStoreID {
		return errors.New("reload store identity changed")
	}
	hold := r.snapshot.InPlaceMoveHold
	if hold == nil {
		return errors.New("reload hold disappeared")
	}
	if hold.OperationID != operationID {
		return errors.New("reload hold owner changed")
	}
	if phase.Phase == core.InPlaceReloadPhaseStarted {
		hold.HarnessRestarted = true
	}
	hold.ReloadPhase = &phase
	return r.persistSnapshot()
}

// submitPeerMailbox admits a mailbox event a colocated peer worker sends
// directly. The protocol error is the refusal; err is a failure to apply it.
func (r *DurableRelay) submitPeerMailbox(commandID string, event core.MailboxEvent, afterEventKeys []string) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	leased := func(key string) bool {
		return r.snapshot.MailboxHookLease != nil && slices.ContainsFunc(r.snapshot.MailboxHookLease.Events, func(existing core.MailboxEvent) bool {
			return existing.Key == key
		})
	}
	pending := func(key string) bool {
		return slices.ContainsFunc(r.snapshot.PendingMailboxEvents, func(existing core.MailboxEvent) bool {
			return existing.Key == key
		})
	}
	// An idempotent retry (for example after a lost ACK) of an already
	// accepted command or mailbox key must return Accepted even if the
	// target subsequently entered a barrier, hold, or closing state.
	_, handled := r.snapshot.HandledCommands[commandID]
	_, delivered := r.snapshot.DeliveredMailboxEventKeys[event.Key]
	alreadyAccepted := handled || pending(event.Key) || delivered || leased(event.Key)
	if !alreadyAccepted {
		_, closing := r.pendingCloseBarrierID()
		if r.isQuiesced() ||
			r.checkpointOnly ||
			(r.snapshot.Execution != core.RelayExecutionStateIdle && r.snapshot.Execution != core.RelayExecutionStateRunning) ||
			closing ||
			r.snapshot.ClearContextInProgress() {
			return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
				"worker cannot receive peer mailbox events", false), nil
		}
		missingPredecessor := slices.ContainsFunc(afterEventKeys, func(key string) bool {
			_, delivered := r.snapshot.DeliveredMailboxEventKeys[key]
			_, handled := r.snapshot.HandledCommands[core.MailboxCommandID(key)]
			return !pending(key) && !delivered && !leased(key) && !handled
		})
		if r.snapshot.CheckpointBarrier != nil || r.snapshot.InPlaceMoveHold != nil || missingPredecessor {
			return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
				"worker is held or an earlier mailbox event has not arrived", true), nil
		}
		if event.Body.MinimumRelayProtocol() > core.RelayProtocolVersion {
			return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidRequest,
				"mailbox event requires a newer relay protocol", false), nil
		}
	}
	payload, refusal, err := r.submitCommandInner(commandID, core.RelayCommandDeliverMailboxEvent{Event: event}, false, nil)
	if err != nil || refusal != nil {
		return nil, refusal, err
	}
	accepted, ok := payload.(core.RelayResponsePayloadAccepted)
	if !ok {
		return nil, nil, fmt.Errorf("unexpected mailbox submit response: %#v", payload)
	}
	return core.RelayResponsePayloadPeerMailboxAccepted{
		CommandID:       commandID,
		Ordinal:         accepted.Ordinal,
		MailboxDelivery: r.OperationalState().MailboxDelivery,
	}, nil, nil
}

func (r *DurableRelay) submitCommandInner(commandID string, command core.RelayCommand, insertAtFront bool, stage func(*core.RelaySnapshot)) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
	invalidRequest := func(message string) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidRequest, message, false), nil
	}
	invalidState := func(message string) (core.RelayResponsePayload, *core.RelayProtocolError, error) {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState, message, false), nil
	}
	// Normalize context commands for identity without rejecting a retry: its
	// original acceptance predates today's validation rules.
	invalidContext := false
	if prompt, ok := command.(core.RelayCommandPrompt); ok {
		if maintenance, args, isContext := core.ContextCommandOf(prompt.Prompt); isContext {
			invalidContext = len(prompt.Prompt) != 1 ||
				(maintenance == core.ContextCommandClear && args != "") ||
				(maintenance == core.ContextCommandCompact && args != "" && r.verdictHarness != nil && *r.verdictHarness == core.HarnessKindCodex)
		}
	}
	submitted := command
	if !invalidContext {
		submitted = core.NormalizeRelayCommand(command)
	}

	machine := core.DispatchMachineBorrowed(&r.snapshot)
	reply, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventSubmit{CommandID: commandID, Command: submitted})).(core.DispatchEffectReply)
	if !ok {
		panic("submit decision must reply")
	}
	if reply.Err != nil {
		return nil, nil, reply.Err
	}
	switch result := reply.Result.(type) {
	case core.SubmitResultConflict:
		return invalidRequest("command ID was already used for a different command")
	case core.SubmitResultDuplicate:
		// A relay-local command was finished in the commit that accepted it.
		return core.RelayResponsePayloadAccepted{CommandID: commandID, Ordinal: result.Ordinal}, nil, nil
	case core.SubmitResultNew:
		if _, retired := command.(core.RelayCommandCancel); retired {
			return invalidRequest("cancel is retired. Use the worker's published turn controls")
		}
	}
	if delivery, ok := command.(core.RelayCommandDeliverMailboxEvent); ok {
		key := delivery.Event.Key
		_, delivered := r.snapshot.DeliveredMailboxEventKeys[key]
		known := delivered || slices.ContainsFunc(r.snapshot.PendingMailboxEvents, func(pending core.MailboxEvent) bool {
			return pending.Key == key
		})
		if lease := r.snapshot.MailboxHookLease; lease != nil {
			known = known || slices.ContainsFunc(lease.Events, func(leased core.MailboxEvent) bool {
				return leased.Key == key
			})
		}
		if known {
			// A producer may retry after losing the ACK, or independently
			// submit the same event under a fresh command ID. Pending events
			// are always deduplicated; delivered keys cover the retry window.
			return core.RelayResponsePayloadAccepted{CommandID: commandID, Ordinal: r.snapshot.LatestOrdinal}, nil, nil
		}
	}
	if refusal := r.quiescedRejection(); refusal != nil {
		return nil, refusal, nil
	}
	if err := core.EnsureSerializedBudget(command, core.RelayCommandByteBudget, "relay command"); err != nil {
		return invalidRequest(err.Error())
	}
	if !core.ValidCommandID(commandID) {
		return invalidRequest("invalid command ID")
	}
	// A wake is known by its ID wherever its type is gone: restored from a
	// checkpoint or replayed, it is a plain prompt under its wake ID. So a
	// wake needs that ID, and that ID names only a wake or such a prompt.
	wakeID := core.CarriesMailboxWake(commandID)
	var misnamed bool
	switch command.(type) {
	case core.RelayCommandMailboxWake:
		misnamed = !wakeID
	case core.RelayCommandPrompt:
		misnamed = false
	default:
		misnamed = wakeID
	}
	if misnamed {
		return invalidRequest("a mailbox-wake command ID names only a mailbox wake or the prompt it was saved as")
	}
	// The park question is known by its ID as well.
	_, parkQuestion := command.(core.RelayCommandParkQuestion)
	if parkQuestion != core.IsParkQuestion(commandID) {
		return invalidRequest("a park-question command ID names only the park question")
	}
	if parkQuestion && r.parkQuestionGranted != commandID {
		return invalidState("this worker did not look at its processes")
	}
	if invalidContext {
		return invalidRequest("This context command does not support these arguments or attachments")
	}
	command = submitted
	if r.snapshot.ClearContextInProgress() {
		return invalidState("Context is being cleared; wait for the new conversation")
	}
	if install, ok := command.(core.RelayCommandInstallPromptContext); ok &&
		(strings.TrimSpace(install.Text) == "" ||
			r.snapshot.ActivePrompt != nil ||
			(r.snapshot.PendingPromptContext != nil && r.snapshot.PendingPromptContext.AttachedCommandID != nil)) {
		return invalidRequest("cannot install empty prompt context or replace context attached to an active prompt")
	}
	if _, clear := command.(core.RelayCommandClearContext); clear {
		if !r.supportsClearContext() {
			return invalidState("This harness does not support /clear")
		}
		if r.snapshot.NativeSessionID == nil ||
			r.snapshot.Execution != core.RelayExecutionStateIdle ||
			r.unfinishedDispatch() ||
			len(r.snapshot.QueuedPrompts) > 0 ||
			r.snapshot.Goal.Running() ||
			r.snapshot.Goal.Active() ||
			r.snapshot.Goal.PendingResume != nil ||
			r.snapshot.Goal.Decision != nil ||
			r.snapshot.HarnessTurn != nil ||
			len(r.snapshot.ActiveUserShells) > 0 ||
			len(r.backgroundCommands()) > 0 ||
			r.nativeAgentCount() > 0 ||
			r.snapshot.CheckpointBarrier != nil ||
			r.snapshot.CapacityRetry != nil {
			return invalidState("/clear requires an idle session with no queued or background work; finish or cancel that work first")
		}
	}
	if prompt, ok := command.(core.RelayCommandPrompt); ok {
		if err := relayVerifyPromptAttachments(r.root, prompt.Prompt); err != nil {
			return invalidRequest(err.Error())
		}
	}
	pendingCloseBarrier, closePending := r.pendingCloseBarrierID()
	completesPendingClose := false
	if complete, ok := command.(core.RelayCommandCompleteCheckpoint); ok && closePending {
		completesPendingClose = complete.BarrierCommandID == pendingCloseBarrier
	}
	if closePending && !completesPendingClose {
		return invalidState("relay session is sealed for close")
	}
	if (r.snapshot.Execution == core.RelayExecutionStateClosing || r.snapshot.Execution == core.RelayExecutionStateClosed) &&
		!completesPendingClose {
		return invalidState("relay session is closing")
	}
	if prompt, ok := command.(core.RelayCommandPrompt); ok && len(prompt.Prompt) == 0 {
		return invalidRequest("prompt is empty")
	}
	if shell, ok := command.(core.RelayCommandRunUserShell); ok && strings.TrimSpace(shell.Command) == "" {
		return invalidRequest("shell command is empty")
	}
	if cancel, ok := command.(core.RelayCommandCancelUserShell); ok {
		if _, active := r.snapshot.ActiveUserShells[cancel.ShellCommandID]; !active {
			return invalidState("there is no active shell command with that ID")
		}
	}
	if config, ok := command.(core.RelayCommandSetConfig); ok &&
		(strings.TrimSpace(config.Key) == "" || strings.TrimSpace(config.Value) == "") {
		return invalidRequest("configuration key and value are required")
	}
	if notice, ok := command.(core.RelayCommandRecordNotice); ok && strings.TrimSpace(notice.Text) == "" {
		return invalidRequest("notice text is required")
	}
	if delivery, ok := command.(core.RelayCommandDeliverMailboxEvent); ok {
		// Journal the effective wake decision once, after deduplication and
		// before budget checks. Retrying the same mailbox key after idle
		// cannot make it wake again.
		if r.snapshot.OperatorInterruptID != "" {
			delivery.Event.Wake = false
			command = delivery
		}
		event := delivery.Event
		if strings.TrimSpace(event.Key) == "" ||
			len(event.Key) > core.RelayMailboxKeyByteBudget ||
			strings.TrimSpace(event.Source) == "" ||
			!event.HasRenderableContent() {
			return invalidRequest("mailbox event key, source, and content are required")
		}
		pending := slices.Clone(r.snapshot.PendingMailboxEvents)
		if lease := r.snapshot.MailboxHookLease; lease != nil {
			pending = append(pending, lease.Events...)
		}
		pending = append(pending, event)
		if core.EnsureSerializedBudget(pending, core.RelayMailboxByteBudget, "pending mailbox events") != nil {
			return invalidRequest("session mailbox is full; deliver pending events before adding another")
		}
	}
	if wake, ok := command.(core.RelayCommandMailboxWake); ok {
		var partition *bool
		if r.isCodex() && len(wake.Events) > 0 {
			parent := wake.Events[0].IsParentMessage()
			partition = &parent
		}
		if !slices.ContainsFunc(wake.Events, func(event core.MailboxEvent) bool { return event.Wake }) ||
			!relayMailboxEventsEqual(r.pendingMailboxPartition(partition), wake.Events) {
			return invalidState("mailbox wake must carry all pending events of its partition, including a waking event")
		}
	}
	// A late cancellation must not advance the checkpoint cursor or leave a
	// cancellation queued for a future turn after the barrier releases.
	switch command.(type) {
	case core.RelayCommandCancelTurn, core.RelayCommandGoalControl:
		if r.snapshot.CheckpointBarrier != nil {
			return invalidState("the checkpoint barrier is already admitted")
		}
	default:
	}
	// Mail changes what the agent sees, so it cannot slide into a cut that is
	// already being captured. The daemon's durable outbox owns the event and
	// retries this same command after the barrier ends, or after a close
	// resumes the session: the cut stays exactly what the barrier made, and
	// the agent still receives the message once. This is the one serialized
	// decision point for mailbox delivery and checkpoint cuts; a checkpoint's
	// own project-memory notice is enqueued while its barrier is admitted and
	// must be deferred by this refusal.
	if _, mail := command.(core.RelayCommandDeliverMailboxEvent); mail && (r.snapshot.CheckpointBarrier != nil || r.pendingCheckpointBarrier()) {
		return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState,
			"the checkpoint barrier is already admitted; deliver mailbox events after it", true), nil
	}
	refusal := r.snapshot.ValidateNotificationCommand(command)
	if refusal == nil {
		refusal = r.validateTurnControl(command)
	}
	if refusal != nil {
		return invalidState(refusal.Error())
	}
	if remove, ok := command.(core.RelayCommandRemoveQueuedPrompt); ok {
		// Protect normal wakes from user queue removal, while still allowing
		// explicit discard of a legacy unconfirmed steering hold.
		if !r.snapshot.RemovableQueuedPrompt(remove.QueuedCommandID) {
			return invalidRequest("cannot remove a mailbox wake")
		}
		if !slices.ContainsFunc(r.snapshot.QueuedPrompts, func(queued core.QueuedRelayPrompt) bool {
			return queued.CommandID == remove.QueuedCommandID
		}) {
			return invalidRequest("unknown queued prompt")
		}
	}
	var barrierCommandID *string
	switch barrier := command.(type) {
	case core.RelayCommandCompleteCheckpoint:
		barrierCommandID = &barrier.BarrierCommandID
	case core.RelayCommandReleaseCheckpoint:
		barrierCommandID = &barrier.BarrierCommandID
	default:
	}
	if barrierCommandID != nil &&
		(r.snapshot.CheckpointBarrier == nil || *r.snapshot.CheckpointBarrier != *barrierCommandID ||
			r.snapshot.CheckpointReadyThrough == nil) {
		return invalidState("checkpoint barrier is not active")
	}
	switch command.(type) {
	case core.RelayCommandAdvanceRecoveryFloor, core.RelayCommandClose, core.RelayCommandSetQuotaRecovery,
		core.RelayCommandResumeAfterQuota, core.RelayCommandSeedAssessmentContext:
		if err := r.flushPendingTextChunk(); err != nil {
			return nil, nil, err
		}
	default:
	}
	if floor, ok := command.(core.RelayCommandAdvanceRecoveryFloor); ok {
		message, refused, err := r.recoveryFloorRejection(&floor.Through)
		if err != nil {
			return nil, nil, err
		}
		if refused {
			return invalidState(message)
		}
	}
	if closeCommand, ok := command.(core.RelayCommandClose); ok {
		if message, refused := r.closeCutRefusal(closeCommand.BarrierCommandID, &closeCommand.Expected); refused {
			return invalidState(message)
		}
	}

	if r.checkpointOnly && !core.RelayCommandIsRelayLocal(command) {
		switch command.(type) {
		case core.RelayCommandBeginCheckpoint, core.RelayCommandClose:
		default:
			return invalidState("session is being preserved for Move; resume it to run commands")
		}
	}
	if _, prompt := command.(core.RelayCommandPrompt); r.snapshot.ManagedSubagent && prompt {
		producer := core.GeneratedPromptQuotaRetry
		ordinal, ordinalRetry := producer.RetryOrdinal(commandID)
		activeMoveRetry := insertAtFront && r.snapshot.InPlaceMoveHold != nil &&
			producer.CommandID(r.snapshot.InPlaceMoveHold.OperationID) == commandID
		continuation := &r.snapshot.Continuation
		assessment := r.snapshot.Assessment
		ordinalInvalid := ordinalRetry &&
			!(assessment != nil && assessment.CompletedOrdinal == ordinal &&
				!r.turnHandedBack(assessment.TurnID) &&
				continuation.UserCommandID != nil &&
				r.quotaRecoveryAdmissibleWithQueue(*continuation.UserCommandID, assessment.TurnID,
					insertAtFront && r.snapshot.InPlaceMoveHold != nil))
		moveHandedBack := activeMoveRetry &&
			((assessment != nil && r.turnHandedBack(assessment.TurnID)) ||
				(continuation.CompletedCommandID != nil && r.turnHandedBack(*continuation.CompletedCommandID)))
		if ordinalInvalid || moveHandedBack {
			return invalidRequest("the child quota continuation no longer matches its completed turn")
		}
	}
	if schedule, ok := command.(core.RelayCommandSetQuotaRecovery); ok {
		valid := schedule.Expected.Ordinal == r.snapshot.LatestOrdinal &&
			schedule.Expected.Digest == r.snapshot.LatestDigest
		if recovery := schedule.Recovery; valid && recovery != nil {
			deadlines := false
			switch {
			case recovery.ResetAtMs != nil && recovery.RetryAtMs != nil:
				reset := *recovery.ResetAtMs
				deadlines = reset <= math.MaxInt64-60_000 && reset+60_000 == *recovery.RetryAtMs
			case recovery.ResetAtMs == nil && recovery.RetryAtMs == nil:
				deadlines = true
			}
			valid = r.quotaRecoveryAdmissible(recovery.UserCommandID, recovery.CompletedCommandID) &&
				(recovery.RetryAtMs == nil || !r.turnHandedBack(recovery.CompletedCommandID)) &&
				!recovery.Submitted &&
				len(recovery.Notice) <= 4096 &&
				recovery.ProfileID != "" &&
				deadlines
		}
		if !valid {
			slog.Info("quota recovery evidence is stale",
				"command_id", commandID,
				"expected_ordinal", schedule.Expected.Ordinal,
				"expected_digest", schedule.Expected.Digest,
				"actual_ordinal", r.snapshot.LatestOrdinal,
				"actual_digest", r.snapshot.LatestDigest)
			return invalidState("quota recovery evidence is stale")
		}
	}
	// The daemon set the deadline of a quota recovery and decides on its own
	// clock when it has passed. The checks below only confirm that the recovery
	// it resumes is still the one recorded here and has a deadline at all.
	if control, ok := command.(core.RelayCommandGoalControl); ok && core.IsQuotaGoalResume(commandID) {
		facts := r.ActivityFacts()
		recovery := r.snapshot.Continuation.QuotaRecovery
		valid := control.Action == core.GoalControlActionResume &&
			r.snapshot.Goal.ResumableAfterQuota() &&
			core.CanSubmit(&facts) &&
			recovery != nil &&
			!recovery.Submitted &&
			!r.turnHandedBack(recovery.CompletedCommandID) &&
			recovery.RetryAtMs != nil &&
			r.quotaRecoveryAdmissible(recovery.UserCommandID, recovery.CompletedCommandID)
		if !valid {
			return invalidState("quota goal resume has no scheduled recovery or its goal changed")
		}
	}
	if resume, ok := command.(core.RelayCommandResumeAfterQuota); ok {
		valid := resume.Expected.Ordinal == r.snapshot.LatestOrdinal &&
			resume.Expected.Digest == r.snapshot.LatestDigest
		if recovery := r.snapshot.Continuation.QuotaRecovery; valid {
			valid = recovery != nil &&
				!recovery.Submitted &&
				!r.turnHandedBack(resume.CompletedCommandID) &&
				recovery.CompletedCommandID == resume.CompletedCommandID &&
				recovery.RetryAtMs != nil
			if valid {
				facts := r.ActivityFacts()
				valid = core.CanSubmit(&facts) &&
					r.quotaRecoveryAdmissible(recovery.UserCommandID, resume.CompletedCommandID)
			}
		}
		if !valid {
			return invalidState("quota recovery is not scheduled or its evidence changed")
		}
	}
	var completedCommandID string
	var completedOrdinal uint64
	handback := false
	switch reminder := command.(type) {
	case core.RelayCommandHandbackReminder:
		completedCommandID, completedOrdinal, handback = reminder.CompletedCommandID, reminder.CompletedOrdinal, true
	case core.RelayCommandHoldFollowUp:
		completedCommandID, completedOrdinal, handback = reminder.CompletedCommandID, reminder.CompletedOrdinal, true
	default:
	}
	if handback {
		turn := r.snapshot.TurnCompletion
		current := turn != nil && turn.CommandID == completedCommandID && turn.CompletedOrdinal == completedOrdinal
		latestPrompt := r.snapshot.LatestPromptAcceptedOrdinal
		lastHarnessTurn := r.snapshot.LastHarnessTurnStartedOrdinal
		nativeOpened := r.snapshot.NativeSessionOpenedOrdinal
		if !current ||
			(latestPrompt != nil && *latestPrompt >= completedOrdinal) ||
			(lastHarnessTurn != nil && *lastHarnessTurn > completedOrdinal) ||
			(nativeOpened != nil && *nativeOpened > completedOrdinal) ||
			r.snapshot.ActivePrompt != nil ||
			len(r.snapshot.QueuedPrompts) > 0 {
			return invalidState("handback reminder or hold follow-up completion is stale or the worker has accepted newer input")
		}
		// The completion is still current. A processes-exited wake also
		// waits while the harness may be about to start a turn of its own:
		// admitting it now would either be deferred behind that turn or, once
		// the turn exists, make this completion permanently stale. Together
		// with the ordinary availability blockers this is retryable, so the
		// daemon keeps the hold and retries the same id.
		facts := r.ActivityFacts()
		followUp, isFollowUp := command.(core.RelayCommandHoldFollowUp)
		imminentTurn := isFollowUp && followUp.Kind == core.HoldFollowUpKindProcessesExited &&
			facts.TurnImminent
		if _, closing := r.pendingCloseBarrierID(); imminentTurn || !core.CanSubmit(&facts) || closing {
			return nil, relayProtocolRefusal(core.RelayErrorCodeInvalidState, "the worker cannot take a prompt right now", true), nil
		}
	}
	// Legacy: automatic continuation was removed (#1532). Journals still
	// replay the command, but a live one is never accepted.
	if _, legacy := command.(core.RelayCommandContinueAuthorizedWork); legacy {
		return invalidState("automatic continuation is no longer supported")
	}
	if seed, ok := command.(core.RelayCommandSeedAssessmentContext); ok {
		evidence := seed.Context.Evidence()
		if seed.Expected.Ordinal != r.snapshot.LatestOrdinal ||
			seed.Expected.Digest != r.snapshot.LatestDigest ||
			evidence.Validate() != nil {
			return invalidState("assessment context frontier changed or evidence is invalid")
		}
	}
	observation := core.RelayObservationCommandQueued{
		CommandID:     commandID,
		Command:       command,
		CreatedAtMs:   core.EpochMillis(),
		InsertAtFront: insertAtFront,
	}
	if err := r.prepareJournalAppend(&commandID, observation); err != nil {
		return nil, nil, err
	}
	// A relay-local command is accepted and finished in one commit, so no
	// reader sees it accepted with its effect missing.
	batch := r.newRelayEventBatch()
	acceptedOrdinal, err := r.stageRelayEvent(&batch, &commandID, observation)
	var settle func() error
	if err == nil && (core.RelayCommandIsRelayLocal(command) || isRelayLocalInterrupt(batch.current(), commandID)) {
		settle, err = r.stageRelayLocalFinish(&batch, commandID)
	}
	if err == nil {
		// A scheduled delivery consumes its occurrence in the same transaction
		// as mailbox acceptance, including when the worker dies before dispatch.
		if stage != nil && len(batch.after) > 0 {
			stage(&batch.after[len(batch.after)-1])
		}
		err = r.commitRelayEventBatch(&batch)
	}
	if err != nil {
		var budget *core.RelayBudgetExceeded
		if errors.As(err, &budget) {
			return invalidState("The session queue is full. Wait for queued prompts to run or remove queued input, then try again.")
		}
		return nil, nil, err
	}
	if settle != nil {
		if err := settle(); err != nil {
			return nil, nil, err
		}
	}
	if _, _, err := r.promoteNextQueuedCommand(); err != nil {
		return nil, nil, err
	}
	return core.RelayResponsePayloadAccepted{CommandID: commandID, Ordinal: acceptedOrdinal}, nil, nil
}

// relayTextBlock is a text content block, Rust's ContentBlock::from(String).
func relayTextBlock(text string) acpschema.ContentBlock {
	return acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}}
}

// relayMailboxEventsEqual is Rust's Vec<MailboxEvent> equality.
func relayMailboxEventsEqual(left, right []core.MailboxEvent) bool {
	return len(left) == len(right) && (len(left) == 0 || reflect.DeepEqual(left, right))
}

// recoveryFloorRejection is the refusal of an AdvanceRecoveryFloor to
// through, if any.
//
// Journal garbage collection retains history through this ordinal, so a
// cursor off this relay's own event chain would discard events that no
// installed archive covers. The floor therefore only moves forward, only
// within the durable frontier, and only to a matching digest.
func (r *DurableRelay) recoveryFloorRejection(through *core.RelayCursor) (string, bool, error) {
	if through.Ordinal > r.snapshot.LatestOrdinal {
		return fmt.Sprintf("recovery floor %d is ahead of the relay frontier %d", through.Ordinal, r.snapshot.LatestOrdinal), true, nil
	}
	if through.Ordinal < r.snapshot.RecoveryFloorOrdinal {
		return fmt.Sprintf("recovery floor %d is behind the current floor %d", through.Ordinal, r.snapshot.RecoveryFloorOrdinal), true, nil
	}
	if core.ValidateRelayDigest(through.Digest, "recovery floor digest") != nil {
		return "recovery floor digest is malformed", true, nil
	}
	expected, ok, err := r.digestAt(through.Ordinal)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return fmt.Sprintf("relay digest is unavailable at event %d", through.Ordinal), true, nil
	}
	if through.Digest != expected {
		return fmt.Sprintf("recovery floor digest does not match the relay event chain at event %d", through.Ordinal), true, nil
	}
	return "", false, nil
}

// isQueuedRecoveryCancel: the durable target survives until the control
// completes, including a restart after the queued prompt was already
// terminalized.
func isQueuedRecoveryCancel(snapshot *core.RelaySnapshot, commandID string) bool {
	if snapshot.ActivePrompt != nil || snapshot.CancellingPromptID == nil ||
		!core.IsRestartContinuation(*snapshot.CancellingPromptID) {
		return false
	}
	dispatch, ok := snapshot.Dispatches[commandID]
	if !ok {
		return false
	}
	switch command := dispatch.Command.(type) {
	case core.RelayCommandCancelTurn:
		return true
	case core.RelayCommandCancelTurnTarget:
		target, queuedRestart := command.Target.(core.TurnInterruptTargetQueuedRestart)
		return queuedRestart && *snapshot.CancellingPromptID == target.CommandID
	default:
	}
	return false
}

func isRelayLocalInterrupt(snapshot *core.RelaySnapshot, commandID string) bool {
	if isQueuedRecoveryCancel(snapshot, commandID) {
		return true
	}
	dispatch, ok := snapshot.Dispatches[commandID]
	if !ok {
		return false
	}
	exact, ok := dispatch.Command.(core.RelayCommandCancelTurnTarget)
	if !ok {
		return false
	}
	switch target := exact.Target.(type) {
	case core.TurnInterruptTargetCapacityRetry:
		// An armed retry has no accepted prompt receipt. If it promoted
		// before cancellation, its dispatch is owned by ACP.
		_, accepted := snapshot.HandledCommands[target.CommandID]
		return !accepted
	case core.TurnInterruptTargetQuotaRecovery:
		return true
	default:
	}
	return false
}

// finishRelayLocalCommand finishes an accepted relay-local command whose
// finish is not in the journal: a worker that predates committing both
// together could stop between them. Reopening the relay calls it before any
// reader.
func (r *DurableRelay) finishRelayLocalCommand(commandID string) error {
	// Ends a hold as appending the finish would, before the batch copies the
	// snapshot.
	if err := r.prepareJournalAppend(&commandID, core.RelayObservationCommandStarted{CommandID: commandID}); err != nil {
		return err
	}
	batch := r.newRelayEventBatch()
	settle, err := r.stageRelayLocalFinish(&batch, commandID)
	if err != nil {
		return err
	}
	if err := r.commitRelayEventBatch(&batch); err != nil {
		return err
	}
	if settle != nil {
		return settle()
	}
	return nil
}

// stageRelayLocalFinish stages the events that finish an accepted
// relay-local command, from its dispatch record in the batch. The returned
// settle, when set, runs once the batch is durable.
func (r *DurableRelay) stageRelayLocalFinish(batch *relayEventBatch, commandID string) (func() error, error) {
	if handled, ok := batch.current().HandledCommands[commandID]; ok && handled.TerminalOrdinal != nil {
		return nil, nil
	}
	var settle func() error
	if isQueuedRecoveryCancel(batch.current(), commandID) {
		target := *batch.current().CancellingPromptID
		if batch.current().HandledCommands[target].TerminalOrdinal == nil {
			var err error
			settle, err = r.stageInterruption(batch, target, core.OutcomeReasonRequestedCancellation,
				l10n.Msg("User cancelled queued restart recovery"))
			if err != nil {
				return nil, err
			}
		}
	}
	if isRelayLocalInterrupt(batch.current(), commandID) {
		kind := core.RelayCommandKindCancelTurn
		_, err := r.stageRelayEvent(batch, &commandID, core.RelayObservationCommandCompleted{
			CommandID: commandID,
			Command:   &kind,
			Outcome:   core.RelayCommandOutcomeCancelled{},
		})
		return settle, err
	}
	dispatch, ok := batch.current().Dispatches[commandID]
	if !ok {
		return nil, fmt.Errorf("unknown relay-local command %s", commandID)
	}
	if !core.RelayCommandIsRelayLocal(dispatch.Command) {
		return nil, fmt.Errorf("command %s is not relay-local", commandID)
	}
	command := dispatch.Command
	state := dispatch.State
	// Recorded before the command starts, and unguarded by dispatch state: a
	// legacy journal that already holds it repeats it harmlessly because the
	// projection keys the transcript line on this command, not on the event
	// ordinal.
	var notice *string
	var noticeWords *l10n.Message
	switch command := command.(type) {
	case core.RelayCommandRecordNotice:
		notice, noticeWords = &command.Text, command.Words
	case core.RelayCommandSetQuotaRecovery:
		if command.Recovery != nil {
			notice = &command.Recovery.Notice
		}
	default:
	}
	if notice != nil {
		if _, err := r.stageRelayEvent(batch, &commandID, core.RelayObservationNotice{Message: *notice, Words: noticeWords}); err != nil {
			return nil, err
		}
	}
	if state == core.RelayDispatchStateQueued {
		if _, err := r.stageRelayEvent(batch, &commandID, core.RelayObservationCommandStarted{
			CommandID:   commandID,
			StartedAtMs: core.EpochMillis(),
		}); err != nil {
			return nil, err
		}
	}

	removedCommandIDs := []string{}
	switch command := command.(type) {
	case core.RelayCommandRecordLocalHandback:
		removedCommandIDs = core.RecordLocalHandback(batch.current(), &command.Handback, false).Withdraw
	case core.RelayCommandRemoveQueuedPrompt:
		if slices.ContainsFunc(batch.current().QueuedPrompts, func(queued core.QueuedRelayPrompt) bool {
			return queued.CommandID == command.QueuedCommandID
		}) {
			removedCommandIDs = append(removedCommandIDs, command.QueuedCommandID)
		}
	case core.RelayCommandClearQueuedPrompts:
		removedCommandIDs = batch.current().ClearedQueuedPrompts(commandID)
	default:
	}
	var outcome core.RelayCommandOutcome
	switch command.(type) {
	case core.RelayCommandCompleteCheckpoint:
		outcome = core.RelayCommandOutcomeCheckpointCompleted{}
	case core.RelayCommandReleaseCheckpoint:
		outcome = core.RelayCommandOutcomeCheckpointReleased{}
	case core.RelayCommandAdvanceRecoveryFloor:
		outcome = core.RelayCommandOutcomeRecoveryFloorAdvanced{}
	case core.RelayCommandRecordLocalHandback:
		if len(removedCommandIDs) != 0 {
			outcome = core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: removedCommandIDs}
		} else {
			outcome = core.RelayCommandOutcomeNoticeRecorded{}
		}
	case core.RelayCommandSetReviewOpen, core.RelayCommandRecordLocalFinish,
		core.RelayCommandRecordNotice, core.RelayCommandSetSubagentWait, core.RelayCommandSetQuotaRecovery,
		core.RelayCommandSeedAssessmentContext, core.RelayCommandDismissQuestion, core.RelayCommandClearNotifications,
		core.RelayCommandNotificationsRead, core.RelayCommandInstallPromptContext, core.RelayCommandDeliverMailboxEvent,
		core.RelayCommandResolveSteering:
		outcome = core.RelayCommandOutcomeNoticeRecorded{}
	default:
		outcome = core.RelayCommandOutcomeQueueChanged{RemovedCommandIds: removedCommandIDs}
	}
	current := batch.current().Dispatches[commandID].Command
	kind := core.RelayCommandKindOf(current)
	if _, err := r.stageRelayEvent(batch, &commandID, core.RelayObservationCommandCompleted{
		BarrierCommandID: checkpointBarrierOf(current),
		Command:          &kind,
		CommandID:        commandID,
		Outcome:          outcome,
	}); err != nil {
		return nil, err
	}
	batch.releasesHistory = batch.releasesHistory || core.ReleasesHistory(command)
	return settle, nil
}

// checkpointBarrierOf is the barrier a CompleteCheckpoint or
// ReleaseCheckpoint names, which its completion records.
func checkpointBarrierOf(command core.RelayCommand) *string {
	switch command := command.(type) {
	case core.RelayCommandCompleteCheckpoint:
		barrier := command.BarrierCommandID
		return &barrier
	case core.RelayCommandReleaseCheckpoint:
		barrier := command.BarrierCommandID
		return &barrier
	default:
	}
	return nil
}

// Resolve a mode alias before committing the claim. Only the outgoing copy
// changes. If the option is missing, an explicit Plan request still owns
// its hold and the session reports the unavailable selector.
func (r *DurableRelay) claimTarget(command core.RelayCommand) core.RelayCommand {
	set, ok := command.(core.RelayCommandSetConfig)
	launch := r.snapshot.AcceptedLaunch
	if !ok || launch == nil {
		return command
	}
	options := r.snapshot.ConfigOptions
	option := core.FindSessionConfigOption(options, set.Key)
	if option == nil || string(option.ID) != launch.Harness.PlanSelectorKey() {
		return command
	}
	set.Key = string(option.ID)
	if value, resolved, _ := resolveSelectorValue(options, launch.Harness, set.Key, set.Value); resolved {
		set.Value = value
	}
	return set
}

// ClaimPendingCommands durably claims commands before they are handed to
// the live ACP driver. A checkpoint barrier is admitted only after every
// previously-started ACP effect is terminal. Once admitted, it is the sole
// claimable command and all ACP dispatch remains frozen until that exact
// barrier completes.
func (r *DurableRelay) ClaimPendingCommands(acpSessionConfigured bool) ([]core.ClaimedRelayCommand, error) {
	return r.ClaimPendingCommandsUpTo(acpSessionConfigured, math.MaxInt)
}

// ClaimPendingCommandsUpTo claims no more work than the caller already
// holds transport permits for. The dispatcher reserves one ACP command
// permit per claimed command before calling, so every claim can be handed
// over without waiting even when other senders share that channel. Bounding
// the durable in-flight batch that way is what keeps command backpressure
// from parking the coordinator that must keep draining ACP's bounded event
// channel.
func (r *DurableRelay) ClaimPendingCommandsUpTo(acpSessionConfigured bool, maximum int) ([]core.ClaimedRelayCommand, error) {
	limit := uint64(math.MaxUint64)
	return r.ClaimPendingCommandsWithCheckpointLimit(acpSessionConfigured, maximum, &limit)
}

// ClaimPendingCommandsWithCheckpointLimit claims up to maximum ready ACP
// commands, admitting or claiming a BeginCheckpoint barrier only when its
// accepted ordinal is at or below maxCheckpointOrdinal (nil admits none).
// Callers pass a relay ordinal observed before draining or confirming
// emptiness of the runtime event queue, so a checkpoint submitted after newer
// runtime events arrived cannot seal a cut ahead of those events.
func (r *DurableRelay) ClaimPendingCommandsWithCheckpointLimit(acpSessionConfigured bool, maximum int, maxCheckpointOrdinal *uint64) ([]core.ClaimedRelayCommand, error) {
	if r.checkpointOnly || !acpSessionConfigured || maximum == 0 {
		return nil, nil
	}
	if err := r.expireMailboxHookLeaseAt(core.EpochMillis()); err != nil {
		return nil, err
	}
	// Reject controls whose targets settled between admission and dispatch.
	var stale []string
	for _, id := range slices.Sorted(maps.Keys(r.snapshot.Dispatches)) {
		dispatch := r.snapshot.Dispatches[id]
		if dispatch.State != core.RelayDispatchStateQueued && dispatch.State != core.RelayDispatchStatePending {
			continue
		}
		if exact, ok := dispatch.Command.(core.RelayCommandCancelTurnTarget); ok {
			var matches bool
			switch target := exact.Target.(type) {
			case core.TurnInterruptTargetActivePrompt:
				matches = r.snapshot.ActivePrompt != nil && r.snapshot.ActivePrompt.CommandID == target.CommandID
			case core.TurnInterruptTargetQueuedRestart:
				matches = r.snapshot.ActivePrompt != nil && r.snapshot.ActivePrompt.CommandID == target.CommandID
			case core.TurnInterruptTargetCapacityRetry:
				matches = r.snapshot.ActivePrompt != nil && r.snapshot.ActivePrompt.CommandID == target.CommandID
			default:
				matches = r.OwnsUnpromptedInterrupt(target)
			}
			if !matches {
				stale = append(stale, id)
			}
			continue
		}
		var target string
		queueChanged := false
		switch command := dispatch.Command.(type) {
		case core.RelayCommandSteer:
			target = command.ActivePromptID
		case core.RelayCommandCancelTurnFor:
			target = command.ActivePromptID
		case core.RelayCommandApplyQueuedFor:
			target = command.ActivePromptID
			queueChanged = len(r.snapshot.QueuedPrompts) == 0 || r.snapshot.QueuedPrompts[0].CommandID != command.QueuedCommandID
		default:
			continue
		}
		if queueChanged || r.snapshot.ActivePrompt == nil || r.snapshot.ActivePrompt.CommandID != target {
			stale = append(stale, id)
		}
	}
	for _, id := range stale {
		var message string
		switch r.snapshot.Dispatches[id].Command.(type) {
		case core.RelayCommandCancelTurnFor, core.RelayCommandCancelTurnTarget:
			message = core.InterruptTurnChanged
		default:
			message = core.PublicRefusalTurnChangedBeforeDelivery
		}
		if _, err := r.RecordCommandRejected(id, core.OutcomeReasonAdmissionRejected, message); err != nil {
			return nil, err
		}
	}
	if err := r.submitAutomaticSteer(); err != nil {
		return nil, err
	}
	if _, _, err := r.promoteNextQueuedCommand(); err != nil {
		return nil, err
	}
	if r.uncertainHeldPrompt() != "" {
		var incompatible []string
		for _, commandID := range slices.Sorted(maps.Keys(r.snapshot.Dispatches)) {
			dispatch := r.snapshot.Dispatches[commandID]
			if checkpoint, ok := dispatch.Command.(core.RelayCommandBeginCheckpoint); ok &&
				dispatch.State == core.RelayDispatchStateQueued && !checkpoint.PreservesUncertainSteering {
				incompatible = append(incompatible, commandID)
			}
		}
		for _, barrierID := range incompatible {
			if _, err := r.RecordCommandRejected(barrierID, core.OutcomeReasonAdmissionRejected,
				core.PublicRefusalUncertainSteering); err != nil {
				return nil, err
			}
		}
	}
	if r.snapshot.CheckpointBarrier == nil {
		if barrierID, barrierOrdinal, ok := r.nextQueuedCheckpoint(); ok {
			earlierControls := r.queuedControlsBefore(barrierOrdinal)
			if len(earlierControls) > 0 {
				if len(earlierControls) > maximum {
					earlierControls = earlierControls[:maximum]
				}
				if err := r.startQueuedControls(earlierControls); err != nil {
					return nil, err
				}
				// Checkpoint admission and command promotion use the same
				// relay-owned turn-boundary predicate.
			} else if maxCheckpointOrdinal != nil && barrierOrdinal <= *maxCheckpointOrdinal &&
				!r.effectfulCommandInProgress() &&
				!(r.snapshot.Steering != nil && r.snapshot.Steering.IsSettling()) &&
				!r.turnInProgress() {
				if _, err := r.appendRelayEvent(&barrierID, core.RelayObservationCommandStarted{
					CommandID:   barrierID,
					StartedAtMs: core.EpochMillis(),
				}); err != nil {
					return nil, err
				}
			}
		} else {
			controls := r.queuedControlsBefore(math.MaxUint64)
			if len(controls) > maximum {
				controls = controls[:maximum]
			}
			if err := r.startQueuedControls(controls); err != nil {
				return nil, err
			}
		}
	}

	machine := core.DispatchMachineBorrowed(&r.snapshot)
	selected, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventSelectClaims{
		Maximum:              maximum,
		MaxCheckpointOrdinal: maxCheckpointOrdinal,
		SteeringUsesAcp:      r.steeringDeliveryMode.usesAcp(),
	})).(core.DispatchEffectClaimable)
	if !ok {
		panic("claim selection must return candidates")
	}
	claimable := selected.Claims
	mailboxPromptIndex := slices.IndexFunc(claimable, func(candidate core.DispatchClaimable) bool {
		dispatch, ok := r.snapshot.Dispatches[candidate.CommandID]
		return ok && mailboxPromptEligible(dispatch.Command) &&
			!(r.isCodex() && core.CarriesMailboxWake(candidate.CommandID))
	})
	if mailboxPromptIndex >= 0 {
		commandID := claimable[mailboxPromptIndex].CommandID
		if _, claimed := r.snapshot.MailboxPromptContexts[commandID]; !claimed {
			var partition *bool
			if r.isCodex() {
				parent := false
				partition = &parent
			}
			if events := r.pendingMailboxPartition(partition); len(events) > 0 {
				eventKeys := make([]string, 0, len(events))
				for _, event := range events {
					eventKeys = append(eventKeys, event.Key)
				}
				promptCommandID := commandID
				if _, err := r.appendRelayEvent(nil, core.RelayObservationMailboxEventsDelivered{
					EventKeys:       eventKeys,
					Path:            core.MailboxDeliveryPathPrompt,
					PromptCommandID: &promptCommandID,
					Events:          events,
				}); err != nil {
					return nil, err
				}
			}
		}
	}
	claimed := make([]core.ClaimedRelayCommand, 0, len(claimable))
	next := &r.snapshot
	for _, candidate := range claimable {
		commandID, acceptedOrdinal := candidate.CommandID, candidate.Ordinal
		var steeringPrompt *core.ClaimedSteeringPrompt
		if _, steer := next.Dispatches[commandID].Command.(core.RelayCommandSteer); steer && r.steeringDeliveryMode.usesAcp() && len(next.QueuedPrompts) > 0 {
			queued := next.QueuedPrompts[0]
			if target, ok := next.Dispatches[queued.CommandID]; ok && r.mailboxCommandCanSteer(queued.CommandID, target.Command) {
				if prompt, isPrompt := core.RelayCommandPromptBlocks(target.Command); isPrompt {
					steeringPrompt = &core.ClaimedSteeringPrompt{
						QueuedCommandID: queued.CommandID,
						Prompt:          slices.Clone(prompt),
					}
				}
			}
		}
		dispatch, ok := next.Dispatches[commandID]
		if !ok {
			panic("claimable command disappeared")
		}
		var hiddenPromptContext *string
		if mailboxPromptEligible(dispatch.Command) {
			var contexts []string
			if context, ok := next.MailboxPromptContexts[commandID]; ok {
				contexts = append(contexts, context)
			}
			if context, ok := next.FrozenPromptContexts[commandID]; ok {
				contexts = append(contexts, context)
			}
			if len(contexts) > 0 {
				joined := strings.Join(contexts, "\n\n")
				hiddenPromptContext = &joined
			}
		}
		claimed = append(claimed, core.ClaimedRelayCommand{
			CommandID:             commandID,
			AcceptedOrdinal:       acceptedOrdinal,
			Command:               r.claimTarget(dispatch.Command),
			HiddenPromptContext:   hiddenPromptContext,
			QuotaInterruptedInput: slices.Clone(next.QuotaPromptContexts[commandID]),
			SteeringPrompt:        steeringPrompt,
		})
	}
	machine = core.DispatchMachineBorrowed(&r.snapshot)
	effects := core.DispatchStep(&machine, core.DispatchEventClaimReady{Claims: claimed})
	if len(effects) == 0 {
		return []core.ClaimedRelayCommand{}, nil
	}
	machine = machine.DetachClaim()
	for _, effect := range effects {
		persist, ok := effect.(core.DispatchEffectPersist)
		if !ok {
			continue
		}
		// An in-flight claim is not in the journal, so it is only durable
		// once the snapshot itself is.
		err := r.commitSnapshot(*persist.Snapshot)
		committed := core.DispatchStep(&machine, core.DispatchEventCommitted{Success: err == nil})
		if err != nil {
			return nil, err
		}
		for _, effect := range committed {
			if send, ok := effect.(core.DispatchEffectSendToHarness); ok {
				return send.Claims, nil
			}
		}
	}
	return []core.ClaimedRelayCommand{}, nil
}

// submitAutomaticSteer steers the head of the queue into the running prompt
// without being asked. It goes through admission like an Escape steer, so
// the journal and every client see the same steering operation.
func (r *DurableRelay) submitAutomaticSteer() error {
	if r.pendingParkedMove != nil || r.liveBaselinePending() || r.snapshot.InPlaceMoveHold != nil {
		return nil
	}
	activePromptID, queuedPromptID, ok := r.automaticSteerTarget()
	if !ok {
		return nil
	}
	suffix, err := relayRandomHex("automatic steer id")
	if err != nil {
		return err
	}
	_, refusal, err := r.submitCommand("auto-steer-"+suffix, core.RelayCommandSteer{
		ActivePromptID: activePromptID,
		QueuedPromptID: queuedPromptID,
	})
	if err != nil {
		return err
	}
	if refusal != nil {
		// Admission saw something the target check did not; the prompt simply
		// stays queued, as it would without automatic steering.
		slog.Debug("automatic steer was not admitted", "error", relayProtocolErrorDebug(refusal))
	}
	return nil
}

// automaticSteerTarget is the (active prompt, queued prompt) pair the relay
// would steer on its own: the running prompt and the queued prompt to steer
// into it, when the bridge advertises steering and nothing is waiting for
// the running turn to end. The bridge queues the steer to its next safe
// boundary.
func (r *DurableRelay) automaticSteerTarget() (activePromptID, queuedPromptID string, ok bool) {
	if !r.automaticSteerActivePrompt() {
		return "", "", false
	}
	primary := r.turnControls().Primary
	if primary == nil {
		return "", "", false
	}
	steer, isSteer := primary.Command.(core.RelayCommandSteer)
	if !isSteer {
		return "", "", false
	}
	return steer.ActivePromptID, steer.QueuedPromptID, true
}

// ClaimPendingMailboxSteer reserves waking mail for the running turn in a
// process-local lease. Like activeHookLease, only an explicit acknowledgement
// removes the events from the durable pending list.
func (r *DurableRelay) ClaimPendingMailboxSteer(acpSessionConfigured bool) (*ClaimedMailboxSteer, error) {
	if r.checkpointOnly || !acpSessionConfigured || r.snapshot.InPlaceMoveHold != nil ||
		r.snapshot.CheckpointBarrier != nil || r.pendingCheckpointBarrier() || r.closeRequested() ||
		r.snapshot.ActivePrompt == nil || r.activeMailboxSteer != nil ||
		r.mailboxSteerBlockedPromptID == r.snapshot.ActivePrompt.CommandID {
		return nil, nil
	}
	if err := r.expireMailboxHookLeaseAt(core.EpochMillis()); err != nil {
		return nil, err
	}
	var steers func(*core.MailboxEvent) bool
	switch {
	// DSH takes the entire batch.
	case r.acpCanSteerMailboxWake() && r.snapshot.MailboxHookLease == nil && r.activeHookLease == nil:
	case r.codexSteering() && r.automaticSteerActivePrompt():
		steers = r.codexSteersMailboxEvent
	default:
		return nil, nil
	}
	events := r.pendingMailboxEventsWhere(steers)
	if !slices.ContainsFunc(events, func(e core.MailboxEvent) bool { return e.Wake }) {
		return nil, nil
	}
	suffix, err := relayRandomHex("mailbox steer lease ID")
	if err != nil {
		return nil, err
	}
	leaseID, activePromptID := "mailbox-steer-"+suffix, r.snapshot.ActivePrompt.CommandID
	r.activeMailboxSteer = &activeMailboxSteer{leaseID: leaseID, activePromptID: activePromptID, events: events}
	return &ClaimedMailboxSteer{
		LeaseID:        leaseID,
		ActivePromptID: activePromptID,
		Prompt:         []acpschema.ContentBlock{relayTextBlock(core.RenderMailboxEvents(events))},
	}, nil
}

// AckMailboxSteer commits only the batch ACP injected into the current turn.
func (r *DurableRelay) AckMailboxSteer(leaseID, activePromptID string) (bool, error) {
	lease := r.activeMailboxSteer
	if lease == nil || lease.leaseID != leaseID {
		return false, nil
	}
	if r.snapshot.ActivePrompt == nil || r.snapshot.ActivePrompt.CommandID != activePromptID {
		r.activeMailboxSteer = nil
		return false, nil
	}
	events := slices.Clone(lease.events)
	keys := make([]string, len(events))
	for i, event := range events {
		keys[i] = event.Key
	}
	_, err := r.appendLeaseAck(nil, core.RelayObservationMailboxEventsDelivered{
		EventKeys: keys, Path: core.MailboxDeliveryPathSteering, PromptCommandID: &activePromptID, Events: events,
	}, leaseAckSteer)
	return err == nil, err
}

// ReleaseMailboxSteer leaves mail pending and suppresses retries on the
// lease's active prompt until that turn ends. Stale lease IDs are ignored
// without mutating state.
func (r *DurableRelay) ReleaseMailboxSteer(leaseID, _ string) error {
	lease := r.activeMailboxSteer
	if lease == nil || (leaseID != "" && lease.leaseID != leaseID) {
		return nil
	}
	r.activeMailboxSteer = nil
	if r.snapshot.ActivePrompt != nil && r.snapshot.ActivePrompt.CommandID == lease.activePromptID {
		r.mailboxSteerBlockedPromptID = lease.activePromptID
	}
	_, _, err := r.promoteNextQueuedCommand()
	return err
}

func (r *DurableRelay) acpCanSteerMailboxWake() bool {
	if r.steeringDeliveryMode != SteeringDeliveryModeAcpWithMailbox ||
		r.snapshot.InPlaceMoveHold != nil || len(r.snapshot.QueuedPrompts) != 0 {
		return false
	}
	if r.snapshot.ActivePrompt != nil && r.mailboxSteerBlockedPromptID == r.snapshot.ActivePrompt.CommandID {
		return false
	}
	return r.automaticSteerActivePrompt()
}

// automaticSteerActivePrompt is whether the relay may steer the running
// prompt on its own now. The dispatch machine decides in three steps, and the
// relay's own facts (a queued checkpoint, a pending close) join each step.
func (r *DurableRelay) automaticSteerActivePrompt() bool {
	if r.activeMailboxSteer != nil {
		return false
	}
	machine := core.DispatchMachineBorrowed(&r.snapshot)
	cheap := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventAutomaticSteer{Context: core.AutomaticSteerContext{
		Enabled:        r.automaticSteering,
		CheckpointOnly: r.checkpointOnly,
		HeldClaudeTurn: r.hasHeldClaudeTurn(),
		Antigravity: r.harnessTurns == HarnessTurnPolicyAntigravity ||
			(r.verdictHarness != nil && *r.verdictHarness == core.HarnessKindAntigravity),
		HookTurnEnd: r.steeringDeliveryMode == SteeringDeliveryModeHookTurnEnd,
	}}))
	if _, ok := cheap.(core.DispatchEffectAutomaticSteerNeedsCheckpoint); !ok {
		return false
	}
	_, _, queuedCheckpoint := r.nextQueuedCheckpoint()
	checkpoint := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventAutomaticSteerCheckpoint{Pending: queuedCheckpoint}))
	if _, ok := checkpoint.(core.DispatchEffectAutomaticSteerNeedsClose); !ok {
		return false
	}
	_, closing := r.pendingCloseBarrierID()
	allowed, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventAutomaticSteerClose{Pending: closing})).(core.DispatchEffectAutomaticSteerAllowed)
	return ok && allowed.Allowed
}

// DispatchCheckpointOnly advances only lifecycle commands after the old
// owning process was stopped. No ACP channel or harness readiness is
// involved in this mode.
func (r *DurableRelay) DispatchCheckpointOnly() error {
	if !r.checkpointOnly {
		return fmt.Errorf("worker is not in checkpoint-only mode")
	}
	return r.dispatchRelayLocalLifecycle()
}

// DispatchPreparationLifecycle advances checkpoint and close commands while
// harness preparation owns no ACP process. Pending prompts and other ACP
// commands stay queued.
func (r *DurableRelay) DispatchPreparationLifecycle() error {
	if r.checkpointOnly {
		return fmt.Errorf("checkpoint-only workers use dispatch_checkpoint_only")
	}
	return r.dispatchRelayLocalLifecycle()
}

func (r *DurableRelay) dispatchRelayLocalLifecycle() error {
	type lifecycleCommand struct {
		accepted uint64
		id       string
	}
	var commands []lifecycleCommand
	for id, dispatch := range r.snapshot.Dispatches {
		switch dispatch.Command.(type) {
		case core.RelayCommandBeginCheckpoint, core.RelayCommandClose:
		default:
			continue
		}
		if dispatch.State != core.RelayDispatchStateQueued && dispatch.State != core.RelayDispatchStatePending {
			continue
		}
		commands = append(commands, lifecycleCommand{accepted: r.snapshot.HandledCommands[id].AcceptedOrdinal, id: id})
	}
	slices.SortFunc(commands, func(a, b lifecycleCommand) int {
		if order := cmp.Compare(a.accepted, b.accepted); order != 0 {
			return order
		}
		return strings.Compare(a.id, b.id)
	})
	for _, entry := range commands {
		id := entry.id
		command := r.snapshot.Dispatches[id].Command
		if _, checkpoint := command.(core.RelayCommandBeginCheckpoint); checkpoint &&
			r.snapshot.Steering != nil && r.snapshot.Steering.IsSettling() {
			continue
		}
		if checkpoint, ok := command.(core.RelayCommandBeginCheckpoint); ok && !checkpoint.PreservesUncertainSteering &&
			r.uncertainHeldPrompt() != "" {
			if _, err := r.RecordCommandRejected(id, core.OutcomeReasonAdmissionRejected,
				core.PublicRefusalUncertainSteering); err != nil {
				return err
			}
			continue
		}
		// Close is sealed by acceptance but executes only after the controller
		// releases its verified barrier, just like the ordinary coordinator.
		if r.snapshot.CheckpointBarrier != nil {
			continue
		}
		if r.snapshot.Dispatches[id].State == core.RelayDispatchStateQueued {
			if _, err := r.appendRelayEvent(&id, core.RelayObservationCommandStarted{
				CommandID:   id,
				StartedAtMs: core.EpochMillis(),
			}); err != nil {
				return err
			}
		}
		next := relayStagedSnapshot(&r.snapshot)
		dispatch, ok := next.Dispatches[id]
		if !ok {
			panic("lifecycle command")
		}
		dispatch.State = core.RelayDispatchStateInFlight
		next.Dispatches[id] = dispatch
		if err := r.commitSnapshot(next); err != nil {
			return err
		}
		switch command.(type) {
		case core.RelayCommandBeginCheckpoint:
			if _, err := r.RecordCheckpointReady(id); err != nil {
				return err
			}
		case core.RelayCommandClose:
			if _, err := r.RecordCommandCompleted(id, core.RelayCommandOutcomeClosed{}); err != nil {
				return err
			}
		case core.RelayCommandAdvanceRecoveryFloor, core.RelayCommandApplyQueuedFor, core.RelayCommandCancel, core.RelayCommandCancelTurn, core.RelayCommandCancelTurnFor, core.RelayCommandCancelTurnTarget, core.RelayCommandCancelUserShell, core.RelayCommandClearContext, core.RelayCommandClearNotifications, core.RelayCommandClearQueuedPrompts, core.RelayCommandCompleteCheckpoint, core.RelayCommandContinueAuthorizedWork, core.RelayCommandDeliverMailboxEvent, core.RelayCommandDismissQuestion, core.RelayCommandGoalControl, core.RelayCommandHandbackReminder, core.RelayCommandHoldFollowUp, core.RelayCommandInstallPromptContext, core.RelayCommandMailboxWake, core.RelayCommandNotificationsRead, core.RelayCommandParkQuestion, core.RelayCommandPrompt, core.RelayCommandRecordLocalFinish, core.RelayCommandRecordLocalHandback, core.RelayCommandRecordNotice, core.RelayCommandReleaseCheckpoint, core.RelayCommandRemoveQueuedPrompt, core.RelayCommandResolveSteering, core.RelayCommandRestoreExecutionMode, core.RelayCommandResumeAfterQuota, core.RelayCommandRunUserShell, core.RelayCommandSeedAssessmentContext, core.RelayCommandSetConfig, core.RelayCommandSetQuotaRecovery, core.RelayCommandSetReviewOpen, core.RelayCommandSetSessionMode, core.RelayCommandSetSubagentWait, core.RelayCommandSteer:
			panic("unreachable")
		}
	}
	return nil
}

// ClaimPendingUserShellCommandsUpTo claims user shell work independently of
// ACP turns. Run commands honor the caller's concurrency limit; cancellation
// controls bypass it so a full shell pool can always be stopped.
func (r *DurableRelay) ClaimPendingUserShellCommandsUpTo(maximumRuns int) ([]core.ClaimedRelayCommand, error) {
	if r.liveBaselinePending() || r.snapshot.InPlaceMoveHold != nil {
		maximumRuns = 0
	}
	if r.checkpointOnly || r.snapshot.CheckpointBarrier != nil {
		return nil, nil
	}
	barrierOrdinal := uint64(math.MaxUint64)
	if _, ordinal, ok := r.nextQueuedCheckpoint(); ok {
		barrierOrdinal = ordinal
	}
	cancelledShells := map[string]struct{}{}
	for _, dispatch := range r.snapshot.Dispatches {
		if cancel, ok := dispatch.Command.(core.RelayCommandCancelUserShell); ok && dispatch.State == core.RelayDispatchStateQueued {
			cancelledShells[cancel.ShellCommandID] = struct{}{}
		}
	}
	type shellCommand struct {
		accepted  uint64
		commandID string
	}
	compare := func(a, b shellCommand) int {
		if order := cmp.Compare(a.accepted, b.accepted); order != 0 {
			return order
		}
		return strings.Compare(a.commandID, b.commandID)
	}
	var cancels, runs []shellCommand
	for commandID, dispatch := range r.snapshot.Dispatches {
		if dispatch.State != core.RelayDispatchStateQueued {
			continue
		}
		handled, ok := r.snapshot.HandledCommands[commandID]
		if !ok {
			continue
		}
		switch dispatch.Command.(type) {
		case core.RelayCommandCancelUserShell:
			cancels = append(cancels, shellCommand{accepted: handled.AcceptedOrdinal, commandID: commandID})
		case core.RelayCommandRunUserShell:
			if _, cancelled := cancelledShells[commandID]; handled.AcceptedOrdinal < barrierOrdinal && !cancelled {
				runs = append(runs, shellCommand{accepted: handled.AcceptedOrdinal, commandID: commandID})
			}
		default:
		}
	}
	slices.SortFunc(cancels, compare)
	slices.SortFunc(runs, compare)
	if len(runs) > maximumRuns {
		runs = runs[:maximumRuns]
	}
	selected := append(cancels, runs...)
	slices.SortFunc(selected, compare)
	for _, entry := range selected {
		commandID := entry.commandID
		if _, err := r.appendRelayEvent(&commandID, core.RelayObservationCommandStarted{
			CommandID:   commandID,
			StartedAtMs: core.EpochMillis(),
		}); err != nil {
			return nil, err
		}
	}
	next := relayStagedSnapshot(&r.snapshot)
	claimed := make([]core.ClaimedRelayCommand, 0, len(selected))
	for _, entry := range selected {
		dispatch, ok := next.Dispatches[entry.commandID]
		if !ok {
			panic("claimed shell command disappeared")
		}
		dispatch.State = core.RelayDispatchStateInFlight
		next.Dispatches[entry.commandID] = dispatch
		claimed = append(claimed, core.ClaimedRelayCommand{
			CommandID:       entry.commandID,
			AcceptedOrdinal: entry.accepted,
			Command:         dispatch.Command,
		})
	}
	if len(claimed) > 0 {
		if err := r.commitSnapshot(next); err != nil {
			return nil, err
		}
	}
	return claimed, nil
}

func (r *DurableRelay) startQueuedControls(commandIDs []string) error {
	for _, commandID := range commandIDs {
		id := commandID
		if _, err := r.appendRelayEvent(&id, core.RelayObservationCommandStarted{
			CommandID:   commandID,
			StartedAtMs: core.EpochMillis(),
		}); err != nil {
			return err
		}
	}
	return nil
}

func (r *DurableRelay) queuedControlsBefore(beforeOrdinal uint64) []string {
	var activePromptOrdinal *uint64
	if active := r.snapshot.ActivePrompt; active != nil {
		if handled, ok := r.snapshot.HandledCommands[active.CommandID]; ok {
			ordinal := handled.AcceptedOrdinal
			activePromptOrdinal = &ordinal
		}
	}
	type control struct {
		accepted  uint64
		commandID string
	}
	var controls []control
	for _, commandID := range slices.Sorted(maps.Keys(r.snapshot.Dispatches)) {
		dispatch := r.snapshot.Dispatches[commandID]
		if dispatch.State != core.RelayDispatchStateQueued ||
			!core.RelayCommandIsEffectfulACP(dispatch.Command) ||
			core.RelayCommandIsQueueEntry(dispatch.Command) {
			continue
		}
		handled, ok := r.snapshot.HandledCommands[commandID]
		if !ok {
			continue
		}
		accepted := handled.AcceptedOrdinal
		// Preserve controls accepted before the active prompt (they must
		// reach ACP first), but keep later controls queued until that prompt
		// finishes, apart from controls that operate on the running turn.
		if activePromptOrdinal != nil && accepted > *activePromptOrdinal {
			switch dispatch.Command.(type) {
			case core.RelayCommandSteer, core.RelayCommandCancelTurnFor,
				core.RelayCommandCancelTurnTarget, core.RelayCommandApplyQueuedFor, core.RelayCommandCancelTurn,
				core.RelayCommandGoalControl:
			default:
				continue
			}
		}
		runningTurn := r.turnInProgress()
		// Context clearing must also wait for the running turn.
		if _, clear := dispatch.Command.(core.RelayCommandClearContext); runningTurn && clear {
			continue
		}
		cancelTurn := false
		switch dispatch.Command.(type) {
		case core.RelayCommandCancelTurn, core.RelayCommandCancelTurnTarget:
			cancelTurn = true
		default:
		}
		_, goalControl := dispatch.Command.(core.RelayCommandGoalControl)
		if accepted < beforeOrdinal || (runningTurn && cancelTurn) || goalControl {
			controls = append(controls, control{accepted: accepted, commandID: commandID})
		}
	}
	slices.SortStableFunc(controls, func(a, b control) int { return cmp.Compare(a.accepted, b.accepted) })
	ids := make([]string, 0, len(controls))
	for _, control := range controls {
		ids = append(ids, control.commandID)
	}
	return ids
}

func (r *DurableRelay) effectfulCommandInProgress() bool {
	for _, dispatch := range r.snapshot.Dispatches {
		if (core.RelayCommandIsEffectfulACP(dispatch.Command) || core.RelayCommandIsEffectfulUserShell(dispatch.Command)) &&
			(dispatch.State == core.RelayDispatchStatePending || dispatch.State == core.RelayDispatchStateInFlight) {
			return true
		}
	}
	return false
}

// nextQueuedCheckpoint is the earliest accepted queued checkpoint barrier
// and its accepted ordinal.
func (r *DurableRelay) nextQueuedCheckpoint() (string, uint64, bool) {
	var (
		best     string
		ordinal  uint64
		hasFound bool
	)
	for _, commandID := range slices.Sorted(maps.Keys(r.snapshot.Dispatches)) {
		dispatch := r.snapshot.Dispatches[commandID]
		if _, checkpoint := dispatch.Command.(core.RelayCommandBeginCheckpoint); !checkpoint ||
			dispatch.State != core.RelayDispatchStateQueued {
			continue
		}
		handled, ok := r.snapshot.HandledCommands[commandID]
		if !ok {
			continue
		}
		if !hasFound || handled.AcceptedOrdinal < ordinal {
			best, ordinal, hasFound = commandID, handled.AcceptedOrdinal, true
		}
	}
	return best, ordinal, hasFound
}

func (r *DurableRelay) turnHandedBack(completed string) bool {
	return slices.ContainsFunc(r.snapshot.RecordedHandbacks, func(handback core.SubagentHandback) bool {
		return handback.Answers(completed)
	})
}

// quotaRecoveryAdmissible is whether a quota recovery for this completion
// may be recorded. A turn, background work, a goal or plan mode does not
// prevent that, since none gets past the limit; resuming also needs
// CanSubmit.
func (r *DurableRelay) quotaRecoveryAdmissible(user, completed string) bool {
	return r.quotaRecoveryAdmissibleWithQueue(user, completed, false)
}

func (r *DurableRelay) quotaRecoveryAdmissibleWithQueue(user, completed string, allowQueued bool) bool {
	c := &r.snapshot.Continuation
	assessment := r.snapshot.Assessment
	_, closing := r.pendingCloseBarrierID()
	return !c.QuotaSuppressed &&
		(assessment == nil ||
			(assessment.Current() && assessment.Action != nil && *assessment.Action == core.AssessmentActionRecoverQuota)) &&
		len(r.snapshot.AssessmentQuestions) == 0 &&
		!r.snapshot.Goal.BudgetLimited() &&
		c.UserCommandID != nil && *c.UserCommandID == user &&
		c.CompletedCommandID != nil && *c.CompletedCommandID == completed &&
		(allowQueued || len(r.snapshot.QueuedPrompts) == 0) &&
		!closing
}

// authenticationRetryIntent is the accepted ordinal and the rejected login
// of a retry the worker still owes.
//
// One owner decides whether the interrupted turn still belongs to us. The
// completion and its login evidence are durable; a newer prompt,
// cancellation or another driver always wins over credential recovery.
//
// This is the durable intent: what the session still owes, whether or not it
// can submit this instant. Every term here either waits on a person or on a
// later decision about the work (so a child holding it must not look busy),
// or means the session is ending. Terms that clear by themselves belong to
// mayRetryDispatchNow.
func (r *DurableRelay) authenticationRetryIntent() (uint64, string, bool) {
	intent := r.authenticationRetryIntentRecord()
	if intent == nil {
		return 0, "", false
	}
	return intent.Ordinal, intent.Rejected, true
}

// authenticationRetryIntentRecord gathers the journal's facts and asks the
// credentials machine for the durable intent.
func (r *DurableRelay) authenticationRetryIntentRecord() *core.RetryIntentRecord {
	var completion *core.CompletionFacts
	if r.snapshot.TurnCompletion != nil {
		completion = r.completionFacts(r.snapshot.TurnCompletion.CommandID)
	}
	_, closing := r.pendingCloseBarrierID()
	return core.RetryIntentOf(&core.IntentFacts{
		Claude: r.verdictHarness != nil && *r.verdictHarness == core.HarnessKindClaude,
		// Waits on a person (assessment questions, a paused or
		// budget-limited goal) or ends the session (close barrier):
		// withdrawn, not delayed.
		WithdrawnByState: len(r.snapshot.AssessmentQuestions) > 0 ||
			r.snapshot.Goal.BudgetLimited() ||
			(r.snapshot.Goal.Snapshot != nil && r.snapshot.Goal.Snapshot.Status == "paused") ||
			closing,
		Completion: completion,
	})
}

// completionFacts is what the journal holds about the completed turn of
// command: nil without a receipt or an outcome.
func (r *DurableRelay) completionFacts(commandID string) *core.CompletionFacts {
	receipt, ok := r.snapshot.HandledCommands[commandID]
	if !ok || receipt.Outcome == nil {
		return nil
	}
	facts := &core.CompletionFacts{
		TerminalOrdinal:               receipt.TerminalOrdinal,
		AcceptedOrdinal:               receipt.AcceptedOrdinal,
		WithdrawnOrdinal:              r.snapshot.Continuation.WithdrawnOrdinal,
		LatestPromptAcceptedOrdinal:   r.snapshot.LatestPromptAcceptedOrdinal,
		LastHarnessTurnStartedOrdinal: r.snapshot.LastHarnessTurnStartedOrdinal,
	}
	if outcome, ok := receipt.Outcome.(core.RelayCommandOutcomePrompt); ok &&
		outcome.Diagnostic != nil && core.TurnDiagnosticReportsAuthFailure(outcome.Diagnostic) {
		facts.AuthFailureToken = outcome.Diagnostic.LoginFingerprint
	}
	return facts
}

// mayRetryDispatchNow is whether an automatic retry may enter the queue at
// this instant, decided by the dispatch machine at one serialized cut. For an
// authentication retry every term clears by itself (a checkpoint barrier
// ends, a tool or command finishes, a driver such as an active goal or
// running background work stops), so none of them withdraws the intent; they
// only delay the submit.
func (r *DurableRelay) mayRetryDispatchNow(kind core.RetryKind) bool {
	machine := core.DispatchMachineBorrowed(&r.snapshot)
	allowed, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventRetryDue{
		Facts: r.ActivityFacts(),
		Kind:  kind,
	})).(core.DispatchEffectRetryAllowed)
	return ok && allowed.Allowed
}

func (r *DurableRelay) submitAuthenticationRetry(expected uint64, login string) (bool, error) {
	intent := r.authenticationRetryIntentRecord()
	if intent == nil {
		return false, nil
	}
	ordinal := intent.Ordinal
	// The worker alone owns the retry; RetryOwner is its one decision.
	decision := core.RetryOwner(&core.RetryFacts{
		Intent:   intent,
		Expected: expected,
		Held:     login,
		GateOpen: r.mayRetryDispatchNow(core.RetryKindAuthentication{PendingCheckpoint: r.pendingCheckpointBarrier()}),
	})
	if decision != core.RetryDecisionSubmit {
		return false, nil
	}
	id := core.GeneratedPromptAuthenticationRetry.CommandID(ordinal)
	_, refusal, err := r.submitCommand(id, core.RelayCommandPrompt{Prompt: core.PromptBlocks()})
	if err != nil {
		return false, err
	}
	if refusal != nil {
		return false, fmt.Errorf("submit authentication recovery: %s", relayProtocolErrorDebug(refusal))
	}
	if _, err := r.appendRelayEvent(&id, core.RelayObservationNotice{
		Message: "Claude's login changed after an authentication failure. Automatically continuing the interrupted work.",
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (r *DurableRelay) CapacityRetryDeadline() (int64, bool) {
	retry := r.snapshot.CapacityRetry
	if retry == nil || retry.Submitted {
		return 0, false
	}
	return retry.RetryAtMs, true
}

// SubmitDueCapacityRetry admits a due retry through the same durable queue as
// an external prompt. The fired monotonic timer names the persisted deadline.
func (r *DurableRelay) SubmitDueCapacityRetry(dueDeadlineMs int64) (bool, error) {
	_, closing := r.pendingCloseBarrierID()
	if !r.mayRetryDispatchNow(core.RetryKindCapacity{PendingClose: closing, DueDeadlineMs: dueDeadlineMs}) {
		return false, nil
	}
	id := r.snapshot.CapacityRetry.CommandID
	prompt := []acpschema.ContentBlock{relayTextBlock("Continue")}
	_, refusal, err := r.submitCommand(id, core.RelayCommandPrompt{Prompt: prompt})
	if err != nil {
		return false, err
	}
	if refusal != nil {
		return false, fmt.Errorf("submit capacity retry: %s", relayProtocolErrorDebug(refusal))
	}
	return true, nil
}

func (r *DurableRelay) RecordCommandCompleted(commandID string, outcome core.RelayCommandOutcome) (uint64, error) {
	machine := core.DispatchMachineBorrowed(&r.snapshot)
	validation, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventValidateCompletion{CommandID: commandID})).(core.DispatchEffectCompletionValidation)
	if !ok {
		panic("completion must be validated")
	}
	if validation.Err != nil {
		return 0, validation.Err
	}
	dispatch := r.snapshot.Dispatches[commandID]
	prompt, finishesTurn := outcome.(core.RelayCommandOutcomePrompt)
	// Reportability is decided with the completion's own facts, after the
	// promotion below. Keep them before the outcome moves into the journal.
	var finishFacts *core.WorkFacts
	if finishesTurn {
		finishFacts = core.DeepClone(prompt.WorkFacts)
	}
	classifierHandoff := finishesTurn &&
		(prompt.StopReason == core.AwaitingInputStopReason || prompt.StopReason == core.InferredFinishedStopReason)
	// Report confirmed changes in the conversation on every surface. The
	// command identity makes retries of this append project only once.
	var notice *l10n.Message
	switch command := dispatch.Command.(type) {
	case core.RelayCommandSetConfig:
		if _, configured := outcome.(core.RelayCommandOutcomeConfigured); configured {
			// The reply's catalogue is folded by now. The request's spelling
			// can differ from the value the session uses, or name a selector
			// the reply no longer offers.
			message := l10n.Msg("The harness accepted the %s change but no longer offers this setting", command.Key)
			if value, offered := r.snapshot.ConfigInUse(command.Key); offered {
				message = l10n.Msg("%s set to %s", command.Key, value)
			}
			notice = &message
		}
	case core.RelayCommandRestoreExecutionMode:
		if _, configured := outcome.(core.RelayCommandOutcomeConfigured); configured {
			message := l10n.Msg("Execution policy restored")
			notice = &message
		}
	case core.RelayCommandSetSessionMode:
		if _, set := outcome.(core.RelayCommandOutcomeSessionModeSet); set {
			message := l10n.Msg("Session mode: %s", command.ModeID)
			notice = &message
		}
	case core.RelayCommandGoalControl:
		if _, controlled := outcome.(core.RelayCommandOutcomeGoalControlled); controlled {
			message := l10n.Msg("Goal: %s", command.Action.AsStr())
			notice = &message
		}
	default:
	}
	if notice != nil {
		// The line carries its words, so each reader sees it in their language.
		if _, err := r.appendRelayEvent(&commandID, core.RelayObservationNotice{Message: notice.English(), Words: notice}); err != nil {
			return 0, err
		}
	}
	machine = core.DispatchMachineBorrowed(&r.snapshot)
	completed, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventComplete{CommandID: commandID, Outcome: outcome})).(core.DispatchEffectOutcome)
	if !ok {
		panic("completion must produce an observation")
	}
	if completed.Err != nil {
		return 0, completed.Err
	}
	ordinal, err := r.appendRelayEvent(&commandID, completed.Observation)
	if err != nil {
		return 0, err
	}
	if finishesTurn && core.IsParkQuestion(commandID) {
		r.logParkQuestionEnd(commandID, prompt.StopReason)
	}
	if finishesTurn && !r.snapshot.Goal.Running() {
		if err := r.persistActivityTransition(); err != nil {
			return 0, err
		}
	}
	if classifierHandoff {
		// The running classifier ended the tracked turn. Keep independently
		// tracked children and their controls while making the session ready.
		if _, err := r.applyRepliedDecision(r.turnContext.Generation(), core.DecisionInferIdle, core.EpochMillis()); err != nil {
			return 0, err
		}
	}
	if finishesTurn {
		if err := r.returnBoundarySteerAfterTurnEnd(commandID); err != nil {
			return 0, err
		}
		if err := r.promoteHeldHarnessTurn(); err != nil {
			return 0, err
		}
	}
	if err := r.applyHeldKimiTurns(); err != nil {
		return 0, err
	}
	if _, _, err := r.promoteNextQueuedCommand(); err != nil {
		return 0, err
	}
	// Strictly after promotion: a turn promoted into the queue means this one
	// is not reportable, because the daemon judges the newer one.
	r.pendingLocalFinish = nil
	if finishesTurn {
		r.pendingLocalFinish = r.promptLocalFinish(commandID, prompt.StopReason, core.DeepClone(prompt.Diagnostic), finishFacts, ordinal)
	}
	return ordinal, nil
}

// Persist the hold before a failed attempt can release the FIFO. The
// configuration observation also carries the decision into a later archive.
func (r *DurableRelay) holdFailedPlan(commandID string, pending core.PlanRequirement) error {
	d := r.snapshot.Dispatches[commandID]
	if d.State != core.RelayDispatchStateInFlight || !d.EnteringPlan {
		return nil
	}
	// A restart can interrupt the command after its refusal was recorded
	// but before the terminal event. Preserve that decision.
	if r.snapshot.PlanDecisionPending() {
		return nil
	}
	if !pending.DecisionPending() {
		pending = core.AskPlan
	}
	return r.holdForPlanDecision(pending)
}

func (r *DurableRelay) holdForPlanDecision(pending core.PlanRequirement) error {
	if r.snapshot.Config[core.PlanRecoveryID] == string(pending) {
		return nil
	}
	_, err := r.appendRelayEvent(nil, core.RelayObservationConfigurationUpdated{Key: core.PlanRecoveryID, Value: string(pending)})
	return err
}

func (r *DurableRelay) RecordCommandRejected(commandID string, reason core.OutcomeReason, message string) (uint64, error) {
	return r.recordCommandRejected(commandID, reason, message, "")
}

func (r *DurableRelay) recordCommandRejected(commandID string, reason core.OutcomeReason, message string, plan core.PlanRequirement) (uint64, error) {
	machine := core.DispatchMachineBorrowed(&r.snapshot)
	rejected, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventReject{CommandID: commandID, Reason: reason, Message: message})).(core.DispatchEffectOutcome)
	if !ok {
		panic("rejection must produce an observation")
	}
	if rejected.Err != nil {
		return 0, rejected.Err
	}
	command := core.RelayCommandKindOf(r.snapshot.Dispatches[commandID].Command)
	if err := r.holdFailedPlan(commandID, plan); err != nil {
		return 0, err
	}
	ordinal, err := r.appendRelayEvent(&commandID, rejected.Observation)
	if err != nil {
		return 0, err
	}
	if core.IsParkQuestion(commandID) {
		r.logParkQuestionEnd(commandID, message)
	}
	if err := r.ensureInitialCommandsSucceeded(); err != nil {
		return 0, err
	}
	if command == core.RelayCommandKindPrompt {
		if err := r.persistActivityTransition(); err != nil {
			return 0, err
		}
		if err := r.returnBoundarySteerAfterTurnEnd(commandID); err != nil {
			return 0, err
		}
		if err := r.promoteHeldHarnessTurn(); err != nil {
			return 0, err
		}
	}
	if err := r.settleHeldWrites(); err != nil {
		return 0, err
	}
	if err := r.applyHeldKimiTurns(); err != nil {
		return 0, err
	}
	if _, _, err := r.promoteNextQueuedCommand(); err != nil {
		return 0, err
	}
	return ordinal, nil
}

// RecordCommandInterrupted records an interruption whose message stays as it
// is for every reader, such as an error's text.
func (r *DurableRelay) RecordCommandInterrupted(commandID string, reason core.OutcomeReason, message string) (uint64, error) {
	return r.recordInterruption(commandID, reason, message, nil)
}

// recordWordedInterruption records an interruption that words says, which each
// reader words in its own language.
func (r *DurableRelay) recordWordedInterruption(commandID string, reason core.OutcomeReason, words l10n.Message) (uint64, error) {
	return r.recordInterruption(commandID, reason, words.English(), &words)
}

// interruptionDecision is what interrupting a command records against
// snapshot; terminal holds the ordinal when it already ended.
func interruptionDecision(snapshot *core.RelaySnapshot, commandID string, reason core.OutcomeReason, message string, words *l10n.Message) (recorded core.RelayObservationCommandInterrupted, terminal *uint64, err error) {
	machine := core.DispatchMachineBorrowed(snapshot)
	interrupted, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventInterrupt{CommandID: commandID, Reason: reason, Message: message, Words: words})).(core.DispatchEffectInterrupted)
	if !ok {
		panic("interruption must return a decision")
	}
	if interrupted.Err != nil {
		return recorded, nil, interrupted.Err
	}
	switch decision := interrupted.Decision.(type) {
	case core.InterruptDecisionAlreadyTerminal:
		return recorded, &decision.Ordinal, nil
	case core.InterruptDecisionRecord:
		observation, ok := decision.Observation.(core.RelayObservationCommandInterrupted)
		if !ok {
			panic("an interruption records a command interruption")
		}
		recorded = observation
	}
	return recorded, nil, nil
}

// stageInterruption stages a command's interruption in a batch. The
// returned settle runs what follows the interruption once the batch is
// durable.
func (r *DurableRelay) stageInterruption(batch *relayEventBatch, commandID string, reason core.OutcomeReason, words l10n.Message) (func() error, error) {
	message := words.English()
	recorded, terminal, err := interruptionDecision(batch.current(), commandID, reason, message, &words)
	if err != nil || terminal != nil {
		return nil, err
	}
	command := core.RelayCommandKindOf(batch.current().Dispatches[commandID].Command)
	if _, err := r.stageRelayEvent(batch, &commandID, recorded); err != nil {
		return nil, err
	}
	return func() error { return r.settleInterruption(commandID, command, reason, message) }, nil
}

func (r *DurableRelay) recordInterruption(commandID string, reason core.OutcomeReason, message string, words *l10n.Message) (uint64, error) {
	recorded, terminal, err := interruptionDecision(&r.snapshot, commandID, reason, message, words)
	if err != nil {
		return 0, err
	}
	if terminal != nil {
		return *terminal, nil
	}
	if err := r.holdFailedPlan(commandID, ""); err != nil {
		return 0, err
	}
	command := core.RelayCommandKindOf(r.snapshot.Dispatches[commandID].Command)
	ordinal, err := func() (uint64, error) {
		if err := r.prepareJournalAppend(&commandID, recorded); err != nil {
			return 0, err
		}
		event, err := r.prepareRelayEvent(&commandID, recorded, leaseAckNone)
		if err != nil {
			return 0, err
		}
		machine := core.NewDispatchMachine(r.snapshot.Clone())
		persist, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventPreparedInterrupt{Event: event})).(core.DispatchEffectPersistJournal)
		if !ok {
			panic("prepared interruption must be persisted")
		}
		ordinal, err := r.commitPreparedRelayEvent(persist.Event, leaseAckNone)
		var durable *core.RelaySnapshot
		if err == nil {
			snapshot := r.snapshot.Clone()
			durable = &snapshot
		}
		core.DispatchStep(&machine, core.DispatchEventJournalCommitted{Durable: durable})
		return ordinal, err
	}()
	if err != nil {
		var budget *core.RelayBudgetExceeded
		_, dispatched := r.snapshot.Dispatches[commandID]
		if !errors.As(err, &budget) || !dispatched || recorded.ContinuationID == nil {
			return 0, err
		}
		// Staging rejected the larger receipt before any journal write.
		// Terminalizing the original releases its payload.
		recorded.ContinuationID = nil
		ordinal, err = r.appendRelayEvent(&commandID, recorded)
		if err != nil {
			return 0, err
		}
		if _, err := r.RecordObservation(core.RelayWarningOf(
			l10n.Msg("The turn could not be resumed automatically because the session's queue is full. Remove queued input or continue the task manually."),
		)); err != nil {
			return 0, err
		}
	}
	if err := r.settleInterruption(commandID, command, reason, message); err != nil {
		return 0, err
	}
	return ordinal, nil
}

// settleInterruption runs what follows a durable interruption.
func (r *DurableRelay) settleInterruption(commandID string, command core.RelayCommandKind, reason core.OutcomeReason, message string) error {
	if err := r.ensureInitialCommandsSucceeded(); err != nil {
		return err
	}
	if core.IsParkQuestion(commandID) {
		r.logParkQuestionEnd(commandID, message)
	}
	if command == core.RelayCommandKindPrompt {
		if err := r.persistActivityTransition(); err != nil {
			return err
		}
		if err := r.returnBoundarySteerAfterTurnEnd(commandID); err != nil {
			return err
		}
		if err := r.promoteHeldHarnessTurn(); err != nil {
			return err
		}
	}
	if err := r.settleHeldWrites(); err != nil {
		return err
	}
	if err := r.applyHeldKimiTurns(); err != nil {
		return err
	}
	if reason != core.OutcomeReasonWorkerRestarted || r.isAcpReady() {
		if _, _, err := r.promoteNextQueuedCommand(); err != nil {
			return err
		}
	}
	return nil
}

func (r *DurableRelay) RecordCheckpointReady(commandID string) (uint64, error) {
	if err := r.requireInFlight(commandID); err != nil {
		return 0, err
	}
	if r.snapshot.CheckpointBarrier == nil || *r.snapshot.CheckpointBarrier != commandID {
		return 0, fmt.Errorf("checkpoint barrier %s is not active", commandID)
	}
	if r.snapshot.CheckpointReadyThrough != nil {
		return 0, fmt.Errorf("checkpoint barrier %s is already ready", commandID)
	}
	if _, checkpoint := r.snapshot.Dispatches[commandID].Command.(core.RelayCommandBeginCheckpoint); !checkpoint {
		return 0, fmt.Errorf("command %s is not a checkpoint barrier", commandID)
	}
	if r.snapshot.LatestOrdinal == math.MaxUint64 {
		return 0, errors.New("relay event ordinal exhausted")
	}
	through := r.snapshot.LatestOrdinal + 1
	r.baselineBackgroundWorkAtCut()
	return r.appendRelayEvent(&commandID, core.RelayObservationCheckpointReady{
		CommandID: commandID,
		Through:   through,
	})
}

// CancelCheckpointBarrierOnDisconnect releases checkpoint barriers owned by
// a controller connection that disappeared. The runtime calls this when that
// connection drops so an offline prompt queue can never remain paused
// indefinitely. It returns the ordinal of the event that cancelled the
// barrier, if one was recorded.
func (r *DurableRelay) CancelCheckpointBarrierOnDisconnect(commandID string) (uint64, bool, error) {
	if r.isQuiesced() {
		return 0, false, nil
	}
	dispatch, ok := r.snapshot.Dispatches[commandID]
	if !ok {
		return 0, false, nil
	}
	if _, checkpoint := dispatch.Command.(core.RelayCommandBeginCheckpoint); !checkpoint {
		return 0, false, nil
	}
	switch dispatch.State {
	case core.RelayDispatchStateQueued, core.RelayDispatchStatePending, core.RelayDispatchStateInFlight:
	default:
		return 0, false, nil
	}
	reason := core.OutcomeReasonControllerDisconnected
	ordinal, err := r.appendRelayEvent(&commandID, core.RelayObservationCommandInterrupted{
		Reason:    &reason,
		CommandID: commandID,
		Command:   core.RelayCommandKindBeginCheckpoint,
		Message:   "checkpoint barrier cancelled because its controller disconnected",
	})
	if err != nil {
		return 0, false, err
	}
	if err := r.settleHeldWrites(); err != nil {
		return 0, false, err
	}
	if _, _, err := r.promoteNextQueuedCommand(); err != nil {
		return 0, false, err
	}
	return ordinal, true, nil
}

func (r *DurableRelay) requireInFlight(commandID string) error {
	dispatch, ok := r.snapshot.Dispatches[commandID]
	if !ok {
		return fmt.Errorf("unknown relay command %s", commandID)
	}
	if dispatch.State != core.RelayDispatchStateInFlight {
		return fmt.Errorf("relay command %s is not in flight", commandID)
	}
	return nil
}

func (r *DurableRelay) closeRequested() bool {
	_, ok := r.pendingCloseBarrierID()
	return ok
}

// ClosePending is whether an accepted Close is waiting to run. The relay is
// sealed at its checkpoint cut from the moment it accepts one.
func (r *DurableRelay) ClosePending() bool {
	return r.closeRequested()
}

// SealedByClose is whether an accepted Close has sealed the relay, so no
// harness may start for it. The one predicate both sides of the preparation
// handoff read under the relay lock: the request handler, to cancel
// preparation, and the bridge start, to refuse publishing Started.
func (r *DurableRelay) SealedByClose() bool {
	return r.snapshot.Execution == core.RelayExecutionStateClosing ||
		r.snapshot.Execution == core.RelayExecutionStateClosed
}

// UndeliveredCancellationOrClosePending is whether a cancellation is
// accepted but not yet delivered to the harness, or a Close is accepted and
// not finished. Work the worker does for its own purposes, such as observing
// a finished turn, ends when this is true, so that the command is not held
// behind it. A cancellation already delivered is not held by anything, and
// is how a cancelled turn ends.
func (r *DurableRelay) UndeliveredCancellationOrClosePending() bool {
	if r.closeRequested() {
		return true
	}
	for _, dispatch := range r.snapshot.Dispatches {
		if isCancellationCommand(dispatch.Command) &&
			(dispatch.State == core.RelayDispatchStateQueued || dispatch.State == core.RelayDispatchStatePending) {
			return true
		}
	}
	return false
}

// Old journal entries still hold the queue until their recorded outcome.
func isCancellationCommand(command core.RelayCommand) bool {
	switch command.(type) {
	case core.RelayCommandCancel, core.RelayCommandCancelTurn, core.RelayCommandCancelTurnFor,
		core.RelayCommandCancelTurnTarget, core.RelayCommandApplyQueuedFor:
		return true
	default:
	}
	return false
}

func (r *DurableRelay) pendingCloseBarrierID() (string, bool) {
	for _, commandID := range slices.Sorted(maps.Keys(r.snapshot.Dispatches)) {
		dispatch := r.snapshot.Dispatches[commandID]
		switch dispatch.State {
		case core.RelayDispatchStateCompleted, core.RelayDispatchStateRejected, core.RelayDispatchStateInterrupted:
			continue
		default:
		}
		if closeCommand, ok := dispatch.Command.(core.RelayCommandClose); ok {
			return closeCommand.BarrierCommandID, true
		}
	}
	return "", false
}

// recoveryCommandID is the command ID of the restart recovery entry, if any.
func recoveryCommandID(recovery *core.QueuedRelayPrompt) *string {
	if recovery == nil {
		return nil
	}
	return &recovery.CommandID
}

// promoteNextQueuedCommand starts the head of the durable command queue once
// the relay is idle. Entries run one at a time; restart recovery precedes
// previously queued input. It returns the ordinal of the promotion it
// journaled, if any.
func (r *DurableRelay) promoteNextQueuedCommand() (uint64, bool, error) {
	machine := core.DispatchMachineBorrowed(&r.snapshot)
	hold, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventQueuedDispatchHold{})).(core.DispatchEffectQueuedDispatchHeld)
	if !ok {
		panic("queue hold decision must return a result")
	}
	if r.pendingParkedMove != nil || r.liveBaselinePending() || hold.Held {
		return 0, false, nil
	}
	var recovery *core.QueuedRelayPrompt
	if index := slices.IndexFunc(r.snapshot.QueuedPrompts, func(queued core.QueuedRelayPrompt) bool {
		return core.IsRestartContinuation(queued.CommandID)
	}); index >= 0 {
		queued := r.snapshot.QueuedPrompts[index]
		recovery = &queued
	}
	machine = core.DispatchMachineBorrowed(&r.snapshot)
	steeringAllows, ok := dispatchLastEffect(core.DispatchStep(&machine, core.DispatchEventSteeringQueueAllowed{CommandID: recoveryCommandID(recovery)})).(core.DispatchEffectSteeringQueueAllowed)
	steeringAllowsQueue := ok && steeringAllows.Allowed
	// Keep turn-starting entries and configuration queue entries in this
	// durable FIFO during a live turn. Claude's adapter queues mid-cycle
	// prompts internally and cancel may discard them; ACP rejects
	// configuration changes while its prompt loop is running.
	if r.checkpointOnly ||
		(recovery != nil && !r.isAcpReady()) ||
		r.turnInProgress() ||
		// A cancel can outlive its prompt result. Drain it before a
		// replacement turn starts, so it cannot reach the newer turn.
		r.turnCancellationPending() ||
		// Uncertain steering still holds its input, but must not block
		// recovery of the interrupted turn. We never redeliver that input.
		!steeringAllowsQueue ||
		r.configurationDispatchInProgress() ||
		r.snapshot.CheckpointBarrier != nil ||
		r.snapshot.Execution == core.RelayExecutionStateClosing ||
		r.snapshot.Execution == core.RelayExecutionStateClosed ||
		(recovery == nil && r.pendingCheckpointBarrier()) ||
		r.closeRequested() {
		return 0, false, nil
	}
	if err := r.expireMailboxHookLeaseAt(core.EpochMillis()); err != nil {
		return 0, false, err
	}
	// Interruption atomically transfers the payload to the recovery queue
	// entry, preserving priority across process restarts.
	queued := recovery
	if queued == nil && len(r.snapshot.QueuedPrompts) > 0 {
		head := r.snapshot.QueuedPrompts[0]
		queued = &head
	}
	if queued == nil {
		if r.mailboxWakeIsAllowed() {
			var parentOnly *bool
			if r.isCodex() {
				if event, found := r.firstUnleasedWakeEvent(); found {
					parent := event.IsParentMessage()
					parentOnly = &parent
				}
			}
			if err := r.enqueueMailboxWake(parentOnly); err != nil {
				return 0, false, err
			}
			return r.promoteNextQueuedCommand()
		}
		return 0, false, nil
	}
	queuedOrdinal := uint64(math.MaxUint64)
	if handled, ok := r.snapshot.HandledCommands[queued.CommandID]; ok {
		queuedOrdinal = handled.AcceptedOrdinal
	}
	for commandID := range r.snapshot.ActiveUserShells {
		if handled, ok := r.snapshot.HandledCommands[commandID]; ok && handled.AcceptedOrdinal < queuedOrdinal {
			return 0, false, nil
		}
	}
	commandID := queued.CommandID
	ordinal, err := r.appendRelayEvent(&commandID, core.RelayObservationCommandStarted{
		CommandID:   commandID,
		StartedAtMs: core.EpochMillis(),
	})
	if err != nil {
		return 0, false, err
	}
	return ordinal, true, nil
}

func (r *DurableRelay) mailboxWakeIsAllowed() bool {
	if r.activeMailboxSteer != nil || r.activeHookLease != nil || r.snapshot.MailboxHookLease != nil {
		return false
	}
	if _, wake := r.firstUnleasedWakeEvent(); !wake {
		return false
	}
	facts := r.ActivityFacts()
	return core.CanSubmit(&facts) && !r.turnCancellationPending()
}

func (r *DurableRelay) turnCancellationPending() bool {
	if r.snapshot.CancellingPromptID != nil {
		return true
	}
	for _, dispatch := range r.snapshot.Dispatches {
		if isCancellationCommand(dispatch.Command) &&
			(dispatch.State == core.RelayDispatchStateQueued ||
				dispatch.State == core.RelayDispatchStatePending ||
				dispatch.State == core.RelayDispatchStateInFlight) {
			return true
		}
	}
	return false
}

func (r *DurableRelay) isCodex() bool {
	return r.verdictHarness != nil && *r.verdictHarness == core.HarnessKindCodex
}

// codexSteering is whether Codex's bridge accepts steers, the way a typed
// follow-up reaches a running turn.
func (r *DurableRelay) codexSteering() bool {
	return r.isCodex() && r.steeringSupported != nil && *r.steeringSupported
}

// codexParentSteering is whether parent messages steer a running Codex turn.
// They then wait for a steer or their own wake turn, and the PostToolUse hook
// never takes them. Where the session publishes turn-boundary delivery,
// parent messages wait for the turn to end, as their senders were told.
func (r *DurableRelay) codexParentSteering() bool {
	return r.codexSteering() &&
		r.mailboxDeliveryMode != nil && *r.mailboxDeliveryMode == core.MailboxDeliveryModeToolBoundary
}

// codexSteersMailboxEvent is whether a Codex mailbox steer carries event. A
// steer reaches the agent as user input, so it carries the user's own mail
// in either delivery mode, even past queued input that cannot steer, and
// parent messages where codexParentSteering allows and nothing is queued.
// Peer mail never steers. Only parent messages are reserved for the steer:
// the hook, the next prompt and a wake still take the user's mail when no
// steer does, and whichever lease claims an event first owns it.
func (r *DurableRelay) codexSteersMailboxEvent(event *core.MailboxEvent) bool {
	return event.IsFromUser() ||
		(event.IsParentMessage() && r.codexParentSteering() && len(r.snapshot.QueuedPrompts) == 0)
}

func (r *DurableRelay) mailboxCommandCanSteer(id string, _ core.RelayCommand) bool {
	return !core.CarriesMailboxWake(id)
}

// pendingMailboxPartition is a copy of the pending mailbox events, only the
// parent messages (parentPartition true) or only the others (false); nil
// selects them all.
func (r *DurableRelay) pendingMailboxPartition(parentPartition *bool) []core.MailboxEvent {
	if parentPartition == nil {
		return r.pendingMailboxEventsWhere(nil)
	}
	return r.pendingMailboxEventsWhere(func(event *core.MailboxEvent) bool {
		return event.IsParentMessage() == *parentPartition
	})
}

// pendingMailboxEventsWhere is a copy of the unleased pending mailbox events
// that keep selects; nil selects them all.
func (r *DurableRelay) pendingMailboxEventsWhere(keep func(*core.MailboxEvent) bool) []core.MailboxEvent {
	var events []core.MailboxEvent
	for _, event := range r.unleasedPendingMailboxEvents() {
		if keep == nil || keep(&event) {
			events = append(events, core.DeepClone(event))
		}
	}
	return events
}

// hookLease is the lease a tool hook holds: the process-local one, or a
// legacy one a revision-35 snapshot carries.
func (r *DurableRelay) hookLease() *core.MailboxHookLease {
	if r.activeHookLease != nil {
		return r.activeHookLease
	}
	return r.snapshot.MailboxHookLease
}

// unleasedPendingMailboxEvents are the pending events no lease holds.
// The result is read-only: with no lease it is the snapshot's own slice.
func (r *DurableRelay) unleasedPendingMailboxEvents() []core.MailboxEvent {
	if r.activeMailboxSteer == nil && r.activeHookLease == nil && r.snapshot.MailboxHookLease == nil {
		return r.snapshot.PendingMailboxEvents
	}
	leasedKeys := map[string]struct{}{}
	if steer := r.activeMailboxSteer; steer != nil {
		for _, e := range steer.events {
			leasedKeys[e.Key] = struct{}{}
		}
	}
	for _, lease := range []*core.MailboxHookLease{r.activeHookLease, r.snapshot.MailboxHookLease} {
		if lease == nil {
			continue
		}
		for _, leased := range lease.Events {
			leasedKeys[leased.Key] = struct{}{}
		}
	}
	var events []core.MailboxEvent
	for _, event := range r.snapshot.PendingMailboxEvents {
		if _, leased := leasedKeys[event.Key]; !leased {
			events = append(events, event)
		}
	}
	return events
}

// firstUnleasedWakeEvent is the first unleased pending event that wakes the
// session.
func (r *DurableRelay) firstUnleasedWakeEvent() (core.MailboxEvent, bool) {
	for _, event := range r.unleasedPendingMailboxEvents() {
		if event.Wake {
			return event, true
		}
	}
	return core.MailboxEvent{}, false
}

func (r *DurableRelay) enqueueMailboxWake(parentPartition *bool) error {
	events := r.pendingMailboxPartition(parentPartition)
	if !slices.ContainsFunc(events, func(event core.MailboxEvent) bool { return event.Wake }) {
		return nil
	}
	suffix, err := relayRandomHex("mailbox wake ID")
	if err != nil {
		return err
	}
	commandID := core.GeneratedPromptMailboxWake.CommandID(suffix)
	_, err = r.appendRelayEvent(&commandID, core.RelayObservationCommandQueued{
		CommandID:   commandID,
		Command:     core.RelayCommandMailboxWake{Events: events},
		CreatedAtMs: core.EpochMillis(),
	})
	return err
}

// pendingHookSteering is the steering a mailbox hook for hookEvent would
// deliver, with the queued prompt's hidden context.
func (r *DurableRelay) pendingHookSteering(hookEvent string) (core.MailboxHookSteering, string, bool) {
	if hookEvent != "PostToolBatch" || r.steeringDeliveryMode != SteeringDeliveryModeHookPostToolBatch {
		return core.MailboxHookSteering{}, "", false
	}
	operation := r.snapshot.Steering
	if operation == nil || !operation.IsSettling() {
		return core.MailboxHookSteering{}, "", false
	}
	// A turn being interrupted discards its input; the prompt runs next.
	if r.turnCancellationPending() {
		return core.MailboxHookSteering{}, "", false
	}
	if r.snapshot.ActivePrompt == nil || r.snapshot.ActivePrompt.CommandID != operation.ActivePromptID {
		return core.MailboxHookSteering{}, "", false
	}
	dispatch, ok := r.snapshot.Dispatches[operation.CommandID]
	if !ok || dispatch.State != core.RelayDispatchStatePending {
		return core.MailboxHookSteering{}, "", false
	}
	steer, isSteer := dispatch.Command.(core.RelayCommandSteer)
	if !isSteer || steer.ActivePromptID != operation.ActivePromptID || steer.QueuedPromptID != operation.QueuedPromptID {
		return core.MailboxHookSteering{}, "", false
	}
	if len(r.snapshot.QueuedPrompts) == 0 {
		return core.MailboxHookSteering{}, "", false
	}
	queued := r.snapshot.QueuedPrompts[0]
	if queued.CommandID != operation.QueuedPromptID {
		return core.MailboxHookSteering{}, "", false
	}
	target, ok := r.snapshot.Dispatches[queued.CommandID]
	if !ok {
		return core.MailboxHookSteering{}, "", false
	}
	prompt, isPrompt := core.RelayCommandPromptBlocks(target.Command)
	if !isPrompt {
		return core.MailboxHookSteering{}, "", false
	}
	text, ok := core.SteeringTextContext(prompt)
	if !ok {
		return core.MailboxHookSteering{}, "", false
	}
	return core.MailboxHookSteering{
		CommandID:      operation.CommandID,
		ActivePromptID: operation.ActivePromptID,
		QueuedPromptID: operation.QueuedPromptID,
	}, text, true
}

// DrainMailbox atomically leases pending mailbox events and eligible Claude
// steers to one harness hook.
//
// A PostToolUse drain (Codex) carries a payload only when the worker
// resolved the session's provider as accepting tool-boundary delivery; see
// core.MailboxDeliveryModeForCodexProvider. Otherwise it answers empty and
// leaves events for turn-boundary delivery (wake turns and prompt context),
// so an unresolved or unsafe provider never receives a developer message
// between a tool call and its output (#1277); the user's own mail can still
// reach the turn as a steer (codexSteersMailboxEvent). PostToolBatch drains
// are unaffected.
func (r *DurableRelay) DrainMailbox(hookEvent string, conversationID *string) (core.RelayResponsePayload, error) {
	return r.drainMailboxWithInitialSteps(hookEvent, conversationID, nil)
}

func (r *DurableRelay) drainMailboxWithInitialSteps(hookEvent string, conversationID *string, initialNumSteps *int64) (core.RelayResponsePayload, error) {
	if r.isQuiesced() {
		return nil, errors.New("relay session is quiescing")
	}
	if hookEvent != "PostToolUse" && hookEvent != "PostToolBatch" {
		return nil, errors.New("unsupported mailbox hook event")
	}
	empty := core.RelayResponsePayloadMailboxDrained{}
	// The park question takes no mail with it.
	if r.snapshot.ActivePrompt != nil && core.IsParkQuestion(r.snapshot.ActivePrompt.CommandID) {
		return empty, nil
	}
	if gate := r.drainGateSnapshot(); !drainNeedsLock(&gate, hookEvent, conversationID) {
		return empty, nil
	}
	if conversationID != nil && *conversationID != "" &&
		r.snapshot.NativeSessionID != nil && *conversationID != *r.snapshot.NativeSessionID {
		return empty, nil
	}
	if r.harnessTurns == HarnessTurnPolicyAntigravity && hookEvent == "PostToolBatch" {
		if err := r.antigravityPreInvocation(conversationID, initialNumSteps); err != nil {
			return nil, err
		}
	}
	if _, wake := r.firstUnleasedWakeEvent(); r.acpCanSteerMailboxWake() && wake {
		return empty, nil
	}
	if hookEvent == "PostToolUse" &&
		(r.mailboxDeliveryMode == nil || *r.mailboxDeliveryMode != core.MailboxDeliveryModeToolBoundary) {
		return empty, nil
	}
	if r.hasLiveCheckpointCut() || r.SealedByClose() {
		return empty, nil
	}
	if err := r.expireMailboxHookLeaseAt(core.EpochMillis()); err != nil {
		return nil, err
	}
	if r.activeHookLease != nil || r.snapshot.MailboxHookLease != nil {
		return empty, nil
	}
	reserveParent := hookEvent == "PostToolUse" && r.codexParentSteering()
	if r.activeMailboxSteer != nil && !reserveParent {
		return empty, nil
	}
	var partition *bool
	if reserveParent {
		parent := false
		partition = &parent
	}
	events := r.pendingMailboxPartition(partition)
	hookSteering, steeringText, steering := r.pendingHookSteering(hookEvent)
	if len(events) == 0 && !steering {
		return empty, nil
	}
	suffix, err := relayRandomHex("mailbox hook lease ID")
	if err != nil {
		return nil, err
	}
	expiresAtMs := core.EpochMillis()
	if expiresAtMs > math.MaxInt64-core.MailboxHookLeaseTimeoutMs {
		expiresAtMs = math.MaxInt64
	} else {
		expiresAtMs += core.MailboxHookLeaseTimeoutMs
	}
	lease := core.MailboxHookLease{
		LeaseID:     "mailbox-hook-" + suffix,
		Events:      slices.Clone(events),
		HookEvent:   hookEvent,
		ExpiresAtMs: expiresAtMs,
	}
	if steering {
		leased := hookSteering
		lease.Steering = &leased
	}
	contexts := make([]string, 0, 2)
	if len(events) > 0 {
		contexts = append(contexts, core.RenderMailboxEvents(events))
	}
	if steering {
		contexts = append(contexts, fmt.Sprintf(
			"<user_message_sent_while_working>\n%s\n</user_message_sent_while_working>", steeringText))
	}
	text := strings.Join(contexts, "\n\n")
	count := len(events)
	if steering {
		count++
	}
	r.activeHookLease = &lease
	hookContexts := make([]core.MailboxHookContext, 0, len(events))
	for _, event := range events {
		hookContexts = append(hookContexts, core.MailboxHookContext{
			Key:  event.Key,
			Text: core.RenderMailboxEvents([]core.MailboxEvent{event}),
		})
	}
	leaseID := lease.LeaseID
	return core.RelayResponsePayloadMailboxDrained{
		LeaseID:  &leaseID,
		Text:     &text,
		Count:    count,
		Contexts: hookContexts,
	}, nil
}

func (r *DurableRelay) ackMailbox(leaseID string) (core.RelayResponsePayload, error) {
	if r.isQuiesced() {
		return nil, errors.New("relay session is quiescing")
	}
	lease := r.activeHookLease
	if lease == nil || lease.LeaseID != leaseID {
		return core.RelayResponsePayloadMailboxAcknowledged{Acknowledged: false}, nil
	}
	events := slices.Clone(lease.Events)
	eventKeys := make([]string, 0, len(events))
	for _, event := range events {
		eventKeys = append(eventKeys, event.Key)
	}
	hookEvent := lease.HookEvent
	var steering *core.MailboxHookSteering
	var commandID *string
	if lease.Steering != nil {
		copied := *lease.Steering
		steering = &copied
		id := copied.CommandID
		commandID = &id
	}
	if _, err := r.appendLeaseAck(commandID, core.RelayObservationMailboxEventsDelivered{
		EventKeys: eventKeys,
		Path:      core.MailboxDeliveryPathToolHook,
		HookEvent: &hookEvent,
		Events:    events,
		LeaseID:   nil,
		Steering:  steering,
	}, leaseAckHook); err != nil {
		return nil, err
	}
	return core.RelayResponsePayloadMailboxAcknowledged{Acknowledged: true}, nil
}

func (r *DurableRelay) expireMailboxHookLeaseAt(nowMs int64) error {
	if lease := r.hookLease(); lease != nil && lease.ExpiresAtMs <= nowMs {
		return r.returnMailboxHookLease(core.MailboxHookLeaseReturnReasonTimeout)
	}
	return nil
}

func (r *DurableRelay) MailboxHookLeaseDeadline() (int64, bool) {
	if lease := r.hookLease(); lease != nil {
		return lease.ExpiresAtMs, true
	}
	return 0, false
}

// ExpireMailboxHookLeaseAndPromote returns an expired hook lease and
// immediately reconsiders the idle wake.
func (r *DurableRelay) ExpireMailboxHookLeaseAndPromote(nowMs int64) (bool, error) {
	if deadline, ok := r.MailboxHookLeaseDeadline(); !ok || deadline > nowMs {
		return false, nil
	}
	if err := r.expireMailboxHookLeaseAt(nowMs); err != nil {
		return false, err
	}
	if _, _, err := r.promoteNextQueuedCommand(); err != nil {
		return false, err
	}
	return true, nil
}

func (r *DurableRelay) returnMailboxHookLease(reason core.MailboxHookLeaseReturnReason) error {
	r.activeHookLease = nil
	lease := r.snapshot.MailboxHookLease
	if lease == nil {
		return nil
	}
	_, err := r.appendRelayEvent(nil, core.RelayObservationMailboxHookLeaseReturned{LeaseID: lease.LeaseID, Reason: reason})
	return err
}

// unfinishedDispatch is whether any dispatch is still waiting or running.
// Terminal records stay in the ledger until the daemon acknowledges their
// events, so they are history, not work.
func (r *DurableRelay) unfinishedDispatch() bool {
	for _, dispatch := range r.snapshot.Dispatches {
		switch dispatch.State {
		case core.RelayDispatchStateQueued, core.RelayDispatchStatePending, core.RelayDispatchStateInFlight:
			return true
		default:
		}
	}
	return false
}

// configurationDispatchInProgress: a promoted configuration change leaves
// execution idle while it reaches ACP, so the queue needs its own guard to
// stay sequential. Completion, rejection, and interruption all promote the
// next entry.
func (r *DurableRelay) configurationDispatchInProgress() bool {
	for _, dispatch := range r.snapshot.Dispatches {
		if dispatch.State != core.RelayDispatchStatePending && dispatch.State != core.RelayDispatchStateInFlight {
			continue
		}
		if core.RelayCommandIsConfiguration(dispatch.Command) {
			return true
		}
	}
	return false
}

func (r *DurableRelay) pendingCheckpointBarrier() bool {
	return r.pendingCheckpointBarrierOtherThan(nil)
}

// pendingCheckpointBarrierOtherThan is whether a checkpoint barrier other than
// commandID is queued, pending or in flight.
func (r *DurableRelay) pendingCheckpointBarrierOtherThan(commandID *string) bool {
	for id, dispatch := range r.snapshot.Dispatches {
		if commandID != nil && *commandID == id {
			continue
		}
		if _, checkpoint := dispatch.Command.(core.RelayCommandBeginCheckpoint); !checkpoint {
			continue
		}
		switch dispatch.State {
		case core.RelayDispatchStateQueued, core.RelayDispatchStatePending, core.RelayDispatchStateInFlight:
			return true
		default:
		}
	}
	return false
}

func mailboxPromptEligible(command core.RelayCommand) bool {
	return core.RelayCommandAcceptsPromptContext(command)
}
