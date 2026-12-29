// Port of mj-worker/src/relay/journal.rs.
//
// Durable relay event and snapshot commits.

package worker

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// retainedTerminalCommands is the number of terminal command ids kept past
// journal acknowledgement so a retried submit with a known id is answered
// from the ledger instead of re-run.
const retainedTerminalCommands = core.RelayRetryIDRetention

func readRestoredRelaySeed(root string) (*core.RestoredRelaySeed, error) {
	path := core.RestoredRelaySeedPath(root)
	if _, err := os.Stat(path); err != nil {
		return nil, nil
	}
	bytes, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var seed core.RestoredRelaySeed
	if err := json.Unmarshal(bytes, &seed); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if err := seed.Validate(); err != nil {
		return nil, fmt.Errorf("validate %s: %w", path, err)
	}
	return &seed, nil
}

func (r *DurableRelay) appendRelayEvent(commandID *string, observation core.RelayObservation) (uint64, error) {
	if err := r.prepareJournalAppend(commandID, observation); err != nil {
		return 0, err
	}
	return r.appendRelayEventAfterCheckpointHold(commandID, observation)
}

func (r *DurableRelay) prepareJournalAppend(commandID *string, observation core.RelayObservation) error {
	if err := r.flushPendingTextChunk(); err != nil {
		return err
	}
	if r.fatalSyncError != nil {
		return fmt.Errorf("relay writes disabled after sync failure: %s", *r.fatalSyncError)
	}
	// If this event ends the hold, deferred writes must be recorded first.
	if err := r.endCheckpointHoldFor(commandID, observation); err != nil {
		return err
	}
	// Releasing a hold can replay a final buffered text chunk.
	return r.flushPendingTextChunk()
}

// appendRelayEventAfterCheckpointHold journals one event. Budget failures
// here precede journal commit. A submit ends any hold separately so deferred
// writes cannot be mistaken for its own rejection.
func (r *DurableRelay) appendRelayEventAfterCheckpointHold(commandID *string, observation core.RelayObservation) (uint64, error) {
	return r.appendRelayEventInner(commandID, observation, leaseAckNone)
}

type leaseAck int

const (
	leaseAckNone leaseAck = iota
	leaseAckHook
	leaseAckSteer
)

// appendLeaseAck allows only the acknowledging owner to consume leased events.
func (r *DurableRelay) appendLeaseAck(commandID *string, observation core.RelayObservation, ack leaseAck) (uint64, error) {
	if err := r.prepareJournalAppend(commandID, observation); err != nil {
		return 0, err
	}
	return r.appendRelayEventInner(commandID, observation, ack)
}

func (r *DurableRelay) appendRelayEventInner(commandID *string, observation core.RelayObservation, ack leaseAck) (uint64, error) {
	event, err := r.prepareRelayEvent(commandID, observation, ack)
	if err != nil {
		return 0, err
	}
	// A single command outcome uses the same write/result handshake whether
	// it completed, was rejected before a claim, or was interrupted.
	switch observation.(type) {
	case core.RelayObservationCommandCompleted, core.RelayObservationCommandRejected, core.RelayObservationCommandInterrupted:
		machine := core.DispatchMachineBorrowed(&r.snapshot)
		return r.commitCommandOutcome(&machine, event, ack)
	default:
		return r.commitPreparedRelayEvent(event, ack)
	}
}

// Settlement may journal more work or fail after the receipt is durable.
// Report the outcome's own publication before either can happen.
func (r *DurableRelay) commitCommandOutcome(machine *core.DispatchMachine, event core.RelayEvent, ack leaseAck) (uint64, error) {
	persist := dispatchLastEffect(core.DispatchStep(machine, core.DispatchEventPreparedJournal{Event: event})).(core.DispatchEffectPersistJournal)
	ordinal, recordedAtMs, err := r.publishPreparedRelayEvent(persist.Event, ack)
	r.reportJournalPublication(machine, err)
	if err != nil {
		return 0, err
	}
	if err := r.settleCommittedEvents(recordedAtMs); err != nil {
		return 0, err
	}
	return ordinal, nil
}

func (r *DurableRelay) reportJournalPublication(machine *core.DispatchMachine, err error) core.DispatchEffect {
	var result core.DispatchEventJournalCommitted
	if err == nil {
		result.Durable = &r.snapshot
	}
	return dispatchLastEffect(core.DispatchStep(machine, result))
}

// prepareRelayEvent builds the next event of the journal without committing
// it.
func (r *DurableRelay) prepareRelayEvent(commandID *string, observation core.RelayObservation, ack leaseAck) (core.RelayEvent, error) {
	return r.prepareRelayEventOn(&r.snapshot, commandID, observation, ack)
}

// prepareRelayEventOn builds the event that follows base, which is the
// relay's snapshot or one a batch staged after it.
func (r *DurableRelay) prepareRelayEventOn(base *core.RelaySnapshot, commandID *string, observation core.RelayObservation, ack leaseAck) (core.RelayEvent, error) {
	if err := core.ValidateRelayDigest(base.LatestDigest, "relay latest digest"); err != nil {
		return core.RelayEvent{}, err
	}
	if base.LatestOrdinal == math.MaxUint64 {
		return core.RelayEvent{}, errors.New("relay event ordinal exhausted")
	}
	ordinal := base.LatestOrdinal + 1
	var pinKeys []string
	switch value := observation.(type) {
	case core.RelayObservationMailboxEventsDelivered:
		pinKeys = value.EventKeys
	case core.RelayObservationCommandQueued:
		if wake, ok := value.Command.(core.RelayCommandMailboxWake); ok {
			for _, event := range wake.Events {
				pinKeys = append(pinKeys, event.Key)
			}
		}
	default:
		// No other observation carries mailbox events to pin.
	}
	if r.activeHookLease != nil || r.activeMailboxSteer != nil {
		keys := make(map[string]struct{}, len(pinKeys))
		for _, key := range pinKeys {
			keys[key] = struct{}{}
		}
		conflicts := func(event core.MailboxEvent) bool {
			_, ok := keys[event.Key]
			return ok
		}
		if lease := r.activeMailboxSteer; ack != leaseAckSteer && lease != nil && slices.ContainsFunc(lease.events, conflicts) {
			return core.RelayEvent{}, errors.New("mailbox events are leased to ACP steering")
		}
		if lease := r.activeHookLease; ack != leaseAckHook && lease != nil {
			if slices.ContainsFunc(lease.Events, conflicts) {
				return core.RelayEvent{}, errors.New("mailbox events are leased to a tool hook")
			}
			if delivered, ok := observation.(core.RelayObservationMailboxEventsDelivered); ok && lease.Steering != nil && delivered.Steering != nil {
				return core.RelayEvent{}, errors.New("steering is leased to a tool hook")
			}
		}
	}
	var pins []core.FinishedKeyPin
	for _, key := range pinKeys {
		if core.IsSubagentFinishedKey(key) {
			id, err := core.NewCommandID("pin")
			if err != nil {
				return core.RelayEvent{}, err
			}
			pins = append(pins, core.FinishedKeyPin{EventKey: key, PinID: id})
		}
	}
	switch value := observation.(type) {
	case core.RelayObservationMailboxEventsDelivered:
		value.FinishedKeyPins = pins
		observation = value
	case core.RelayObservationCommandQueued:
		value.FinishedKeyPins = pins
		observation = value
	case core.RelayObservationCommandCompleted:
		if prompt, ok := value.Outcome.(core.RelayCommandOutcomePrompt); ok && commandID != nil &&
			core.IsParkQuestion(*commandID) && base.QuietParkQuestion() {
			prompt.Quiet = true
			value.Outcome = prompt
			observation = value
		}
	case core.RelayObservationSessionUpdate:
		if base.QuietParkQuestion() {
			value = r.annotateParkQuestion(value)
		}
		base.RecordReplyItem(&value, ordinal, r.verdictClient != nil && !r.jevDisabled && r.classifiesTurns())
		observation = value
	default:
		// No other observation needs journal metadata.
	}
	// Clamp before digesting so the recorded digest covers what was actually
	// written, and so recording an observation cannot fail on size alone.
	observation, err := core.ClampObservation(observation, core.RelayEventByteBudget-core.RelayEventEnvelopeReserve)
	if err != nil {
		return core.RelayEvent{}, err
	}
	// v2: self-describing records carry no chain link, so a corrupt record
	// can never invalidate the events after it. The frontier is still tracked
	// by latest_digest for cursor validation; it just is not folded into the
	// next record's digest.
	event := core.RelayEvent{
		Format:       core.RelayEventFormatV2,
		Ordinal:      ordinal,
		RecordedAtMs: core.EpochMillis(),
		Observation:  observation,
	}
	if commandID != nil {
		id := *commandID
		event.CommandID = &id
	} else if question := base.ParkQuestionTurn(); question != "" {
		// Whatever happens in the question's turn is the question's, so a
		// reader need not work out which turn an event belongs to. A notice
		// is a line for the person, and is keyed by its own command.
		if _, notice := observation.(core.RelayObservationNotice); !notice {
			event.CommandID = &question
		}
	}
	digest, err := core.RelayEventDigest(&event)
	if err != nil {
		return core.RelayEvent{}, err
	}
	event.Digest = digest
	encoded, err := workerRuntimeMarshalJSON(event)
	if err != nil {
		return core.RelayEvent{}, fmt.Errorf("serialize relay event: %w", err)
	}
	if err := core.EnsureByteBudget(len(encoded), core.RelayEventByteBudget, "relay event"); err != nil {
		return core.RelayEvent{}, err
	}
	return event, nil
}

func (r *DurableRelay) commitPreparedRelayEvent(event core.RelayEvent, ack leaseAck) (uint64, error) {
	ordinal, recordedAtMs, err := r.publishPreparedRelayEvent(event, ack)
	if err != nil {
		return 0, err
	}
	if err := r.settleCommittedEvents(recordedAtMs); err != nil {
		return 0, err
	}
	return ordinal, nil
}

// publishPreparedRelayEvent returns the requested event's ordinal and the
// last published event's timestamp, including any mode restatements.
func (r *DurableRelay) publishPreparedRelayEvent(event core.RelayEvent, ack leaseAck) (uint64, int64, error) {
	ordinal := event.Ordinal
	var nextSnapshot *core.RelaySnapshot
	if _, isStateful := core.RelayObservationStateful(event.Observation); isStateful {
		started := time.Now()
		next, err := stageRelayEvent(&r.snapshot, &event)
		if err != nil {
			return 0, 0, err
		}
		r.timing.stageCloneUs += uint64(time.Since(started).Microseconds())
		if restated := core.ModeRestatements(&r.snapshot, &next, event.Observation); len(restated) != 0 {
			relayDebugAssert(ack == leaseAckNone, "a mode report is not a lease acknowledgement")
			// The restatement commits with its event, so no reader of the
			// journal holds one without the other.
			batch := relayEventBatch{base: &r.snapshot, events: []core.RelayEvent{event}, after: []core.RelaySnapshot{next}}
			if err := r.stageModeRestatements(&batch, restated); err != nil {
				return 0, 0, err
			}
			recordedAtMs, err := r.publishRelayEventBatch(&batch)
			if err != nil {
				return 0, 0, err
			}
			return ordinal, recordedAtMs, nil
		}
		started = time.Now()
		if err := core.EnsureSerializedBudget(next.OperationalState(), core.RelayStateByteBudget, "relay operational state"); err != nil {
			return 0, 0, err
		}
		r.timing.budgetSerializeUs += uint64(time.Since(started).Microseconds())
		started = time.Now()
		err = r.commitImage(&next, []core.RelayEvent{event})
		r.timing.journalSyncUs += uint64(time.Since(started).Microseconds())
		if err != nil {
			return 0, 0, err
		}
		r.countJournalAppend(&event)
		if err := core.ReachTestHook("journal_append_before_snapshot_publication"); err != nil {
			return 0, 0, err
		}
		nextSnapshot = &next
	} else {
		relayDebugAssert(ack == leaseAckNone, "a lease acknowledgement is stateful")
		previousOrdinal := r.snapshot.LatestOrdinal
		previousDigest := r.snapshot.LatestDigest
		r.snapshot.AdvanceFrontier(event.Ordinal, event.Digest)
		started := time.Now()
		err := r.commitFrontierImage(&event)
		r.timing.journalSyncUs += uint64(time.Since(started).Microseconds())
		if err != nil {
			return 0, 0, err
		}
		r.timing.journalAppends++
		if err := core.ReachTestHook("journal_append_before_snapshot_publication"); err != nil {
			r.snapshot.AdvanceFrontier(previousOrdinal, previousDigest)
			return 0, 0, err
		}
	}
	r.publishCommittedEvent(event, nextSnapshot, ack)
	return ordinal, event.RecordedAtMs, nil
}

// stageRelayEvent is the snapshot event leaves when it follows base.
func stageRelayEvent(base *core.RelaySnapshot, event *core.RelayEvent) (core.RelaySnapshot, error) {
	next := base.Clone()
	if stateful, isStateful := core.RelayObservationStateful(event.Observation); isStateful {
		if err := next.ApplyStatefulObservation(stateful, event.Ordinal, event.RecordedAtMs, event.Digest); err != nil {
			return core.RelaySnapshot{}, err
		}
	}
	next.AdvanceFrontier(event.Ordinal, event.Digest)
	return next, nil
}

func (r *DurableRelay) countJournalAppend(event *core.RelayEvent) {
	r.timing.journalAppends++
	if update, ok := event.Observation.(core.RelayObservationSessionUpdate); ok && update.Update.Kind == acpschema.SessionUpdateKindAgentMessageChunk {
		r.timing.agentMessageChunkAppends++
	}
}

// relayEventBatch stages events that commit in one transaction, so neither
// a live reader nor a reopened relay can hold some of them without the rest.
type relayEventBatch struct {
	// base is the relay's own snapshot, borrowed read-only: staging clones
	// before it applies an event, so a batch that fails leaves it as it was.
	base   *core.RelaySnapshot
	events []core.RelayEvent
	// after holds the snapshot each event leaves, for publication.
	after []core.RelaySnapshot
	// releasesHistory collects the ledger an acknowledgement released in the
	// same commit.
	releasesHistory bool
}

func (r *DurableRelay) newRelayEventBatch() relayEventBatch {
	return relayEventBatch{base: &r.snapshot}
}

// current is the snapshot after the last staged event, or the base before
// the first. Readers must not change it.
func (b *relayEventBatch) current() *core.RelaySnapshot {
	if len(b.after) == 0 {
		return b.base
	}
	return &b.after[len(b.after)-1]
}

// stageRelayEvent adds an event to the batch and returns its ordinal.
func (r *DurableRelay) stageRelayEvent(batch *relayEventBatch, commandID *string, observation core.RelayObservation) (uint64, error) {
	current := batch.current()
	event, err := r.prepareRelayEventOn(current, commandID, observation, leaseAckNone)
	if err != nil {
		return 0, err
	}
	next, err := stageRelayEvent(current, &event)
	if err != nil {
		return 0, err
	}
	restated := core.ModeRestatements(current, &next, observation)
	batch.events = append(batch.events, event)
	batch.after = append(batch.after, next)
	if err := r.stageModeRestatements(batch, restated); err != nil {
		return 0, err
	}
	return event.Ordinal, nil
}

// stageModeRestatements stages the mode restatements (core.ModeRestatements)
// of the event the batch staged last.
func (r *DurableRelay) stageModeRestatements(batch *relayEventBatch, restated []core.RelayObservation) error {
	if len(restated) == 0 {
		return nil
	}
	// The daemon finds where a restatement group ends from what
	// core.ModeRestatements promises (core.RelayRestatementBoundary, #3195).
	relayDebugAssert(len(restated) <= len(core.SessionModeKeys), "an event has more mode restatements than mode keys")
	relayDebugAssert(!core.RelayEventFollowsItsPredecessor(&batch.events[len(batch.events)-1]),
		"a mode value has mode restatements of its own")
	for _, observation := range restated {
		if _, err := r.stageRelayEvent(batch, nil, observation); err != nil {
			return err
		}
		relayDebugAssert(core.RelayEventFollowsItsPredecessor(&batch.events[len(batch.events)-1]),
			"the daemon cannot tell this mode restatement from an event of its own")
	}
	return nil
}

// commitCommandBatch publishes an acceptance or legacy finish as one write.
// Only return the interruption callback once ordinary settlement succeeds.
func (r *DurableRelay) commitCommandBatch(machine *core.DispatchMachine, batch *relayEventBatch) (func() error, error) {
	if len(batch.events) == 0 {
		return nil, nil
	}
	effects := core.DispatchStep(machine, core.DispatchEventPreparedCommandBatch{Events: batch.events})
	if _, ok := dispatchLastEffect(effects).(core.DispatchEffectPersistCommandBatch); !ok {
		panic("a staged command batch must request persistence")
	}
	recordedAtMs, err := r.publishRelayEventBatch(batch)
	effect := r.reportJournalPublication(machine, err)
	if err != nil {
		return nil, err
	}
	if err := r.settleCommittedEvents(recordedAtMs); err != nil {
		return nil, err
	}
	if effect == nil {
		return nil, nil
	}
	interrupted := effect.(core.DispatchEffectSettleInterruption)
	return func() error {
		return r.settleInterruption(interrupted.CommandID, interrupted.Command, interrupted.Reason, interrupted.Message)
	}, nil
}

func (r *DurableRelay) commitRelayEventBatch(batch *relayEventBatch) error {
	if len(batch.events) == 0 {
		return nil
	}
	recordedAtMs, err := r.publishRelayEventBatch(batch)
	if err != nil {
		return err
	}
	return r.settleCommittedEvents(recordedAtMs)
}

// publishRelayEventBatch commits a nonempty batch in one transaction and
// publishes its events in order before any follow-up writes.
func (r *DurableRelay) publishRelayEventBatch(batch *relayEventBatch) (int64, error) {
	relayDebugAssert(batch.events[0].Ordinal == r.snapshot.LatestOrdinal+1, "the relay journaled an event while a batch was staged")
	final := &batch.after[len(batch.after)-1]
	if err := core.EnsureSerializedBudget(final.OperationalState(), core.RelayStateByteBudget, "relay operational state"); err != nil {
		return 0, err
	}
	previousGC := r.acknowledgementGCPending
	if batch.releasesHistory && len(prunableCommandIDs(final, final.RetainedThrough())) != 0 {
		r.acknowledgementGCPending = true
	}
	started := time.Now()
	err := r.commitImage(final, batch.events)
	r.timing.journalSyncUs += uint64(time.Since(started).Microseconds())
	if err != nil {
		// A batch that failed leaves the relay as it was.
		r.acknowledgementGCPending = previousGC
		return 0, err
	}
	for index := range batch.events {
		r.countJournalAppend(&batch.events[index])
	}
	if err := core.ReachTestHook("journal_append_before_snapshot_publication"); err != nil {
		return 0, err
	}
	for index := range batch.events {
		r.publishCommittedEvent(batch.events[index], &batch.after[index], leaseAckNone)
	}
	return batch.events[len(batch.events)-1].RecordedAtMs, nil
}

// publishCommittedEvent applies a durable event to the relay's memory:
// nextSnapshot, when the event staged one, becomes the relay's snapshot.
// It writes nothing.
func (r *DurableRelay) publishCommittedEvent(event core.RelayEvent, nextSnapshot *core.RelaySnapshot, ack leaseAck) {
	// A delivered steer terminalizes its queued prompt. Capture the summary
	// before publishing the snapshot that drops terminal execution bodies.
	var summaryPrompt *string
	if deliveredID, delivered := transcript.DeliveredPromptCommandID(event.Observation); delivered {
		if dispatch, found := r.snapshot.Dispatches[deliveredID]; found {
			if blocks, isPrompt := core.RelayCommandPromptBlocks(dispatch.Command); isPrompt {
				texts := []string{}
				for _, block := range blocks {
					if block.Kind == acpschema.ContentBlockKindText && block.Text != nil {
						texts = append(texts, block.Text.Text)
					}
				}
				promptText := strings.Join(texts, "\n")
				summaryPrompt = &promptText
			}
		}
	}
	previousNativeSessionID := r.snapshot.NativeSessionID
	previousAssessment := r.snapshot.Assessment
	if nextSnapshot != nil {
		r.retireToolsAtBoundary(nextSnapshot, event.Observation)
		r.snapshot = *nextSnapshot
	}
	active := r.snapshot.ActivePrompt
	if steer := r.activeMailboxSteer; steer != nil && (ack == leaseAckSteer || active == nil || active.CommandID != steer.activePromptID) {
		r.activeMailboxSteer = nil
	}
	if active == nil || active.CommandID != r.mailboxSteerBlockedPromptID {
		r.mailboxSteerBlockedPromptID = ""
	}
	if ack == leaseAckHook {
		r.activeHookLease = nil
	}
	// The running turn's report span and last message follow the applied
	// event, so a completion transition can decide reportability in this
	// same lock.
	r.observeLocalTurn(&event)
	// A journaled event moves the frontier, which ends every cut.
	r.checkpointMailboxText = nil
	if update, ok := event.Observation.(core.RelayObservationSessionUpdate); ok {
		r.observeCommittedTools(&update.Update, event.RecordedAtMs)
	}
	if !relayOptionalStringEqual(r.snapshot.NativeSessionID, previousNativeSessionID) {
		r.forgetAntigravityState()
	}
	if started, ok := event.Observation.(core.RelayObservationCommandStarted); ok &&
		r.snapshot.ActivePrompt != nil && r.snapshot.ActivePrompt.CommandID == started.CommandID {
		r.antigravityPromptStarted()
	}
	// The snapshot was replaced with a deep copy, so the old pointer still
	// holds the previous value.
	if r.classifiesTurns() && !reflect.DeepEqual(r.snapshot.Assessment, previousAssessment) {
		r.publishAssessmentDiagnostic()
	}
	if _, started := event.Observation.(core.RelayObservationHarnessTurnStarted); started &&
		r.snapshot.AutonomousHarnessTurn() != nil {
		r.turnContext.ObserveAutonomousTurnStart()
	}
	r.turnContext.ObserveRelay(event.Observation, summaryPrompt)
	authorizationChanged := false
	switch observed := event.Observation.(type) {
	case core.RelayObservationCommandStarted:
		authorizationChanged = true
	case core.RelayObservationElicitationResolved:
		authorizationChanged = observed.Reply != nil || observed.Answers != nil
	case core.RelayObservationCommandQueued:
		_, authorizationChanged = observed.Command.(core.RelayCommandSeedAssessmentContext)
	case core.RelayObservationCommandCompleted:
		switch observed.Outcome.(type) {
		case core.RelayCommandOutcomeSteered, core.RelayCommandOutcomePrompt, core.RelayCommandOutcomeContextCleared:
			authorizationChanged = true
		default:
		}
	case core.RelayObservationSessionUpdate:
		authorizationChanged = observed.Update.Kind == acpschema.SessionUpdateKindAgentMessageChunk
	case core.RelayObservationHarnessTurnSettled:
		authorizationChanged = !observed.PromptInFlight
	default:
	}
	delegatedChanged := false
	switch observed := event.Observation.(type) {
	case core.RelayObservationCommandStarted, core.RelayObservationMailboxEventsDelivered:
		delegatedChanged = true
	case core.RelayObservationCommandCompleted:
		switch observed.Outcome.(type) {
		case core.RelayCommandOutcomeSteered, core.RelayCommandOutcomeContextCleared:
			delegatedChanged = true
		default:
		}
	default:
	}
	if delegatedChanged {
		r.turnContext.SetDelegatedParentInstructions(&r.snapshot)
	}
	if authorizationChanged {
		r.turnContext.SetAuthorizationContext(r.snapshot.AuthorizationContext())
	}
	switch observed := event.Observation.(type) {
	case core.RelayObservationElicitationResolved:
		r.turnContext.SyncTrustedUserInputs(r.snapshot.TrustedUserInputsClone())
	case core.RelayObservationGuardianReviewed:
		r.turnContext.SyncPriorGuardianReviews(r.snapshot.PriorGuardianReviewsClone())
	case core.RelayObservationCommandCompleted:
		if _, cleared := observed.Outcome.(core.RelayCommandOutcomeContextCleared); cleared {
			r.activeHookLease = nil
			r.activeMailboxSteer = nil
			r.mailboxSteerBlockedPromptID = ""
			r.turnContext.ClearPriorGuardianReviews()
			r.turnContext.SetTrustedUserInputs(nil)
		}
	default:
	}
	invalidates := r.snapshot.Execution == core.RelayExecutionStateClosing ||
		r.snapshot.Execution == core.RelayExecutionStateClosed
	switch event.Observation.(type) {
	case core.RelayObservationHarnessTurnStarted, core.RelayObservationSessionRestarted, core.RelayObservationAgentInitialized:
		invalidates = true
	default:
	}
	if invalidates {
		r.turnContext.Invalidate()
	}
	r.pushHotEvent(event)
}

// settleCommittedEvents runs the writes that follow committed events, once
// after the last of them.
func (r *DurableRelay) settleCommittedEvents(recordedAtMs int64) error {
	if r.refreshIdleClock(recordedAtMs) {
		if err := r.persistSnapshot(); err != nil {
			return err
		}
	}
	if err := r.settleLocalQuota(); err != nil {
		return err
	}
	if err := r.suppressChildAssessment(); err != nil {
		return err
	}
	r.serviceLiveBaselines()
	return nil
}

func (r *DurableRelay) retireToolsAtBoundary(next *core.RelaySnapshot, observation core.RelayObservation) {
	switch observed := observation.(type) {
	case core.RelayObservationSessionRestarted, core.RelayObservationClosing, core.RelayObservationClosed:
		r.forgetHarnessProcesses()
		return
	case core.RelayObservationCommandCompleted:
		if _, closed := observed.Outcome.(core.RelayCommandOutcomeClosed); closed {
			r.forgetHarnessProcesses()
			return
		}
	default:
	}
	if prompt := r.snapshot.ActivePrompt; prompt != nil &&
		(next.ActivePrompt == nil || next.ActivePrompt.CommandID != prompt.CommandID) {
		owner := core.ForegroundOwnerPrompt{Value: prompt.CommandID}
		if next.Goal.Running() && next.Execution == core.RelayExecutionStateRunning {
			var continuingOwner core.ForegroundOwner = core.ForegroundOwnerUnowned{}
			if next.HarnessTurn != nil {
				continuingOwner = core.ForegroundOwnerHarnessTurn{Value: next.HarnessTurn.FirstOrdinal}
			}
			r.foregroundTools.TransferOwner(owner, continuingOwner)
		} else {
			r.foregroundTools.RetireOwner(owner)
		}
	}
	previousTurn := r.snapshot.HarnessTurn
	nextTurn := next.HarnessTurn
	if (previousTurn == nil) != (nextTurn == nil) || (previousTurn != nil && *previousTurn != *nextTurn) {
		if previousTurn != nil {
			r.foregroundTools.RetireOwner(core.ForegroundOwnerHarnessTurn{Value: previousTurn.FirstOrdinal})
		}
		if nextTurn != nil && next.ActivePrompt == nil {
			r.foregroundTools.TransferOwner(core.ForegroundOwnerUnowned{}, core.ForegroundOwnerHarnessTurn{Value: nextTurn.FirstOrdinal})
		}
	}
	markerlessGoalEnded := r.snapshot.Goal.Running() &&
		!next.Goal.Running() &&
		next.ActivePrompt == nil &&
		nextTurn == nil
	contextCleared := false
	if completed, ok := observation.(core.RelayObservationCommandCompleted); ok {
		_, contextCleared = completed.Outcome.(core.RelayCommandOutcomeContextCleared)
	}
	if markerlessGoalEnded || contextCleared {
		// No remaining turn can retire markerless calls after this boundary.
		r.foregroundTools.RetireOwner(core.ForegroundOwnerUnowned{})
	}
}

func (r *DurableRelay) observeCommittedTools(update *acpschema.SessionUpdate, recordedAtMs int64) {
	if (update.Kind == acpschema.SessionUpdateKindToolCall || update.Kind == acpschema.SessionUpdateKindToolCallUpdate) &&
		r.snapshot.Execution != core.RelayExecutionStateClosing &&
		r.snapshot.Execution != core.RelayExecutionStateClosed {
		var owner core.ForegroundOwner = core.ForegroundOwnerUnowned{}
		terminal, hosted := "", false
		if update.Kind == acpschema.SessionUpdateKindToolCall && core.IsFallbackTerminalToolCall(update.ToolCall) {
			for _, content := range update.ToolCall.Content {
				if content.Terminal != nil {
					terminal, hosted = string(content.Terminal.TerminalID), true
					break
				}
			}
		}
		if hosted {
			owner = core.ForegroundOwnerHostedTerminal{Value: terminal}
		} else if prompt := r.snapshot.ActivePrompt; prompt != nil {
			owner = core.ForegroundOwnerPrompt{Value: prompt.CommandID}
		} else if turn := r.snapshot.HarnessTurn; turn != nil {
			owner = core.ForegroundOwnerHarnessTurn{Value: turn.FirstOrdinal}
		}
		started := recordedAtMs
		if step := r.stepClock.StartedAtMs(); step != nil {
			started = *step
		}
		r.foregroundTools.ObserveForOwner(update, started, owner)
	}
	if r.backgroundWork == BackgroundWorkPolicyKimiTasks {
		r.trackKimiToolCall(update)
	}
}

// relayOptionalStringEqual is Option<String> equality.
func relayOptionalStringEqual(left, right *string) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return *left == *right
}

// relayDebugAssert is Rust's debug_assert!: a programming error, checked
// where Rust's debug builds check it (tests).
func relayDebugAssert(ok bool, message string) {
	if !ok && testing.Testing() {
		panic(message)
	}
}

// pruneForCommit drops the ledger entries an acknowledgement released.
func pruneForCommit(working *core.RelaySnapshot, through *uint64) {
	if through == nil {
		return
	}
	for _, commandID := range prunableCommandIDs(working, *through) {
		delete(working.HandledCommands, commandID)
		delete(working.Dispatches, commandID)
	}
}

// finishImageCommit settles a commit: a success records the acknowledgement
// the database now holds and trims the hot events the outbox pruned. A failed
// write restores the committed snapshot, keeping the acknowledgement the
// relay already accepted; restoreOnFatal does the same for a failed sync,
// and a failed sync fences every later write.
func (r *DurableRelay) finishImageCommit(commitErr *relayCommitError, through *uint64, acknowledgedThrough uint64, acknowledgedDigest string, restoreOnFatal bool) error {
	if commitErr == nil {
		r.durableAcknowledgedThrough = acknowledgedThrough
		r.acknowledgementGCPending = false
		if through != nil {
			// A fresh slice: a reader may still hold the old one.
			retained := make([]core.RelayEvent, 0, len(r.hotEvents))
			for _, event := range r.hotEvents {
				if event.Ordinal > *through {
					retained = append(retained, event)
				}
			}
			r.hotEvents = retained
		}
		return nil
	}
	if commitErr.kind == relayCommitWriteRolledBack || restoreOnFatal {
		r.snapshot = r.db.committedSnapshot().Clone()
		if acknowledgedThrough > r.snapshot.AcknowledgedThrough {
			r.snapshot.AcknowledgedThrough = acknowledgedThrough
			r.snapshot.AcknowledgedDigest = acknowledgedDigest
		}
	}
	if commitErr.kind == relayCommitFsyncFatal {
		failure := fmt.Sprintf("%v", commitErr.err)
		r.fatalSyncError = &failure
	}
	return commitErr.err
}

// commitImage makes the working snapshot and the events it follows durable
// in one transaction. An acknowledgement that moved the retained frontier
// prunes the outbox and the ledger entries below it in the same commit.
func (r *DurableRelay) commitImage(working *core.RelaySnapshot, events []core.RelayEvent) error {
	if r.fatalSyncError != nil {
		return fmt.Errorf("relay writes disabled after sync failure: %s", *r.fatalSyncError)
	}
	var through *uint64
	if r.acknowledgementGCPending || working.AcknowledgedThrough > r.durableAcknowledgedThrough {
		retained := working.RetainedThrough()
		through = &retained
	}
	pruneForCommit(working, through)
	_, commitErr := r.db.commitBatch(working, events, through)
	// A failure restores the acknowledgement of the relay's own snapshot.
	if err := r.finishImageCommit(commitErr, through, r.snapshot.AcknowledgedThrough, r.snapshot.AcknowledgedDigest, false); err != nil {
		return err
	}
	r.durableAcknowledgedThrough = working.AcknowledgedThrough
	return nil
}

// commitFrontierImage commits an event that moves nothing but the frontier,
// from the relay's own snapshot, which already holds it.
func (r *DurableRelay) commitFrontierImage(event *core.RelayEvent) error {
	if r.fatalSyncError != nil {
		return fmt.Errorf("relay writes disabled after sync failure: %s", *r.fatalSyncError)
	}
	var through *uint64
	if r.acknowledgementGCPending || r.snapshot.AcknowledgedThrough > r.durableAcknowledgedThrough {
		retained := r.snapshot.RetainedThrough()
		through = &retained
	}
	pruneForCommit(&r.snapshot, through)
	acknowledgedThrough := r.snapshot.AcknowledgedThrough
	acknowledgedDigest := r.snapshot.AcknowledgedDigest
	_, commitErr := r.db.commitFrontierEvent(&r.snapshot, event, through)
	return r.finishImageCommit(commitErr, through, acknowledgedThrough, acknowledgedDigest, true)
}

func (r *DurableRelay) persistSnapshot() error {
	return r.commitSnapshot(r.snapshot.Clone())
}

// commitSnapshot adopts a staged snapshot only once it is durable.
func (r *DurableRelay) commitSnapshot(nextSnapshot core.RelaySnapshot) error {
	// These checkpoint fields can change without a journal event. A
	// partially read cut must not combine their old and new values.
	contextText := func(context *core.PendingPromptContext) *string {
		if context == nil {
			return nil
		}
		return &context.Text
	}
	cutChanged := r.snapshot.CheckpointReadyThrough != nil &&
		(!reflect.DeepEqual(contextText(r.snapshot.PendingPromptContext), contextText(nextSnapshot.PendingPromptContext)) ||
			!reflect.DeepEqual(r.snapshot.NativeUseEvidence, nextSnapshot.NativeUseEvidence))
	started := time.Now()
	err := r.commitImage(&nextSnapshot, nil)
	r.timing.snapshotPersistUs += uint64(time.Since(started).Microseconds())
	if err != nil {
		return err
	}
	r.timing.snapshotPersists++
	r.snapshot = nextSnapshot
	r.checkpointMailboxText = nil
	if cutChanged {
		if err := r.spoilCheckpointCut(); err != nil {
			return err
		}
	}
	return nil
}
func (r *DurableRelay) pushHotEvent(event core.RelayEvent) {
	if len(r.hotEvents) == core.RelayHotEventCapacity {
		r.hotEvents = r.hotEvents[1:]
	}
	r.hotEvents = append(r.hotEvents, event)
}

// finishAcknowledgementGC collects the journal below an acknowledgement that
// became durable. A failure keeps the collection pending for the next write.
func (r *DurableRelay) finishAcknowledgementGC() error {
	if r.acknowledgementGCPending {
		r.acknowledgementGCPending = false
		if err := r.garbageCollectRelayHistory(); err != nil {
			r.acknowledgementGCPending = true
			return err
		}
	}
	return nil
}

func (r *DurableRelay) garbageCollectRelayHistory() error {
	if len(prunableCommandIDs(&r.snapshot, r.snapshot.RetainedThrough())) != 0 {
		r.acknowledgementGCPending = true
	}
	if r.acknowledgementGCPending || !core.ValueEqual(*r.db.committedSnapshot(), r.snapshot) {
		return r.persistSnapshot()
	}
	return nil
}

// prunableCommandIDs lists ledger entries whose command is terminal at or
// below through, except for the newest retainedTerminalCommands and
// owner-pinned receipts.
//
// Their events are no longer retained, but a controller that lost the reply
// to a submit may still retry it with the same command id after
// acknowledging past its completion. Keeping a bounded tail of terminal ids
// lets that retry be answered with the original acceptance instead of
// running the command twice. Rust: DurableRelay::prunable_command_ids.
func prunableCommandIDs(snapshot *core.RelaySnapshot, through uint64) []string {
	// Protect legacy receipts in place until the daemon attributes them;
	// copying their IDs could overflow an already full persisted snapshot.
	if snapshot.LegacyCommandRetention {
		return nil
	}
	pinned := map[string]struct{}{}
	for _, commandIDs := range snapshot.CommandRetention {
		for _, commandID := range commandIDs {
			pinned[commandID] = struct{}{}
		}
	}
	type terminalCommand struct {
		ordinal   uint64
		commandID string
	}
	var terminal []terminalCommand
	for commandID, handled := range snapshot.HandledCommands {
		if _, held := pinned[commandID]; held {
			continue
		}
		if handled.TerminalOrdinal != nil && *handled.TerminalOrdinal <= through {
			terminal = append(terminal, terminalCommand{ordinal: *handled.TerminalOrdinal, commandID: commandID})
		}
	}
	slices.SortFunc(terminal, func(a, b terminalCommand) int {
		return cmp.Or(cmp.Compare(b.ordinal, a.ordinal), cmp.Compare(b.commandID, a.commandID))
	})
	if len(terminal) <= retainedTerminalCommands {
		return nil
	}
	var prunable []string
	for _, entry := range terminal[retainedTerminalCommands:] {
		// Work tracking and login recovery still own the latest turn's
		// receipt even when controls have pushed it beyond the retry tail.
		if snapshot.TurnCompletion != nil && snapshot.TurnCompletion.CommandID == entry.commandID {
			continue
		}
		// Startup still consumes these receipts after /clear resets
		// native-use evidence; selector failures are consumed too.
		if slices.Contains(snapshot.InitialCommandIDs, entry.commandID) {
			continue
		}
		prunable = append(prunable, entry.commandID)
	}
	return prunable
}

func (r *DurableRelay) recoverNonterminalCommands() error {
	// Freeze each batch only after the preceding writes. A relay-local
	// completion can retire a checkpoint before we look for ownerless ones.
	for _, commandID := range r.snapshot.RecoverRelayLocalIDs() {
		if err := r.finishRelayLocalCommand(commandID); err != nil {
			return err
		}
	}

	for _, commandID := range r.snapshot.OwnerlessCheckpointIDs() {
		// The transcript does not show this; the log and the journal do.
		slog.Info("relay restarted without the controller that owned the checkpoint barrier", "command_id", commandID)
		if _, err := r.RecordCommandInterrupted(
			commandID,
			core.OutcomeReasonOwnerLostOnRestart,
			"relay restarted without the controller that owned the checkpoint barrier",
		); err != nil {
			return err
		}
	}

	machine, effects := core.DispatchRecover(core.DispatchSnapshotBorrowed(&r.snapshot))
	interrupted := dispatchLastEffect(effects).(core.DispatchEffectRecoveryCommands)
	restoredClose := false
	for _, commandID := range interrupted.CommandIDs {
		step := core.DispatchStep(&machine, core.DispatchEventRecoverCommand{CommandID: commandID})
		effect := dispatchLastEffect(step).(core.DispatchEffectRecoveryCommand)
		switch effect.Command {
		case core.RecoveryCommandRetiredCancel:
			if _, err := r.recordWordedInterruption(commandID, core.OutcomeReasonWorkerRestarted, l10n.Msg("worker restarted with a retired cancel command")); err != nil {
				return err
			}
		case core.RecoveryCommandRetryClose:
			dispatch := r.snapshot.Dispatches[commandID]
			// Closing an already-closed session is idempotent. Preserve the
			// durable close intent across a relay process restart.
			dispatch.State = core.RelayDispatchStatePending
			r.snapshot.Dispatches[commandID] = dispatch
			restoredClose = true
		case core.RecoveryCommandInterruptedShell:
			if _, err := r.RecordCommandCompleted(commandID, effect.Shell); err != nil {
				return err
			}
		case core.RecoveryCommandOther:
			// Applying this interruption records that an in-flight prompt may
			// have reached ACP before the runtime's use notification was persisted
			// (see the CommandInterrupted arm of ApplyRelayEvent).
			if _, err := r.recordWordedInterruption(
				commandID,
				core.OutcomeReasonWorkerRestarted,
				l10n.Msg("worker restarted while the ACP command was in flight; it was not replayed"),
			); err != nil {
				return err
			}
		}
	}
	if restoredClose {
		return r.persistSnapshot()
	}
	return nil
}
