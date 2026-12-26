// Port of mj-worker/src/relay/reporting.rs.
//
// Whether a finished turn may be reported to the colocated parent directly.
//
// The decision is made inside the relay owner lock, immediately after the
// completion transition ran every promotion it was going to run. A turn that
// was followed by promoted work is not reportable: the daemon judges the
// newer turn, and reporting the older one would deliver a stale report.

package worker

import (
	"encoding/json"
	"fmt"
	"slices"
	"unicode/utf8"

	acpschema "github.com/BrokkAi/acp-go/schema"
	acpunstable "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// ReportableLocalFinish is a turn the worker may report to its colocated
// parent without the daemon.
//
// Computed and taken under the relay lock, so either Turn A is reported
// before Turn B can be dispatched, or it is not reported at all.
type ReportableLocalFinish struct {
	// Source is what the finish carries: a recorded handback or the last
	// assistant message.
	Source           core.FinishSource
	StartPosition    uint64
	CompletedOrdinal uint64
	// CommandID is the relay command whose turn this was: the outer prompt
	// when a steer moved the turn to a queued prompt.
	CommandID            string
	HandbackMessage      *string
	LastAssistantMessage *string
	WorkFacts            core.WorkFacts
}

// localTurnReport is the running turn's report span and its last assistant
// message segment.
//
// Mirrors mj-transcript's projection: a turn starts at the prompt's
// CommandStarted ordinal (or the steer event that moved it, or the
// autonomous harness turn), and an assistant message segment ends where the
// projection closes the agent stream.
type localTurnReport struct {
	// startPosition is the start ordinal of the turn the current reply
	// belongs to.
	startPosition *uint64
	// commandID is the relay command whose completion ends the turn.
	commandID *string
	// steeredCommandID is the prompt a steer moved the turn to. Its root
	// differs from the outer prompt's, and a handback may name either.
	steeredCommandID *string
	// segment is non-empty assistant text since the last stream-closing
	// event.
	segment string
	// segmentMessageID is the explicit ACP message id of the open segment,
	// when it has one. A chunk naming a different id starts a new segment,
	// exactly as the transcript projection starts a new item.
	segmentMessageID *string
	// seenMessageIDs is every explicit ACP message id this turn has seen. A
	// repeated id means the canonical transcript item spans interleaved
	// items (A -> B -> A or A -> tool -> A), so this turn's last segment is
	// only a suffix.
	seenMessageIDs map[string]struct{}
	// incompleteMessage: this turn holds only part of a message. Either an
	// explicit ACP message id resumed after it was closed or interleaved, so
	// the segment is a suffix, or a segment outgrew the mailbox budget, so
	// the part kept cannot say which message is last or what it says. The
	// daemon must report the canonical materialized message unless a
	// handback names the report explicitly. It holds until the turn resets.
	incompleteMessage bool
	// lastSegment is the last closed non-empty assistant segment in this
	// turn.
	lastSegment string
}

func (t *localTurnReport) resetAt(startPosition uint64, commandID string) {
	*t = localTurnReport{startPosition: &startPosition, commandID: &commandID}
}

func (t *localTurnReport) closeSegment() {
	if !core.VisibleTextBlank(t.segment) {
		t.lastSegment = t.segment
		t.segment = ""
	} else {
		t.segment = ""
	}
	t.segmentMessageID = nil
}

func (t *localTurnReport) lastMessage() *string {
	text := t.segment
	if core.VisibleTextBlank(t.segment) {
		text = t.lastSegment
	}
	if core.VisibleTextBlank(text) {
		return nil
	}
	return &text
}

// localTurnBelongsTo is whether commandID ends the tracked turn, directly or
// as the steer that moved it.
func localTurnBelongsTo(turn *localTurnReport, commandID string) bool {
	return (turn.commandID != nil && *turn.commandID == commandID) ||
		(turn.steeredCommandID != nil && *turn.steeredCommandID == commandID)
}

// appendCapped appends text to target, keeping at most maximum bytes from
// the start at a character boundary, and reports whether it dropped any of
// text.
func appendCapped(target *string, text string, maximum int) bool {
	if text == "" {
		return false
	}
	remaining := max(maximum-len(*target), 0)
	end := min(len(text), remaining)
	for end > 0 && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	*target += text[:end]
	return end < len(text)
}

// observeLocalTurn keeps the running turn's span and last assistant message
// segment current.
//
// This mirrors the transcript projection: the turn starts at its
// CommandStarted, the steer event that moved it, or the harness turn's
// start; assistant chunks accumulate until the projection closes the agent
// stream.
func (r *DurableRelay) observeLocalTurn(event *core.RelayEvent) {
	// The snapshot already includes this event, so active_prompt names the
	// prompt running now, if any.
	var activePrompt *string
	if prompt := r.snapshot.ActivePrompt; prompt != nil {
		commandID := prompt.CommandID
		activePrompt = &commandID
	}
	r.observeLocalTurnWithActive(event, activePrompt)
}

// observeLocalTurnWithActive is the tracker update for one event, given the
// prompt in flight at that point in the stream. Replay passes its own
// tracked value because the final snapshot cannot describe each historical
// event.
func (r *DurableRelay) observeLocalTurnWithActive(event *core.RelayEvent, activePrompt *string) {
	switch observation := event.Observation.(type) {
	case core.RelayObservationCommandStarted:
		if activePrompt != nil && *activePrompt == observation.CommandID {
			r.localTurn.resetAt(event.Ordinal, observation.CommandID)
			r.pendingLocalFinish = nil
		}
	case core.RelayObservationHarnessTurnStarted:
		// Codex announces a harness turn inside every ordinary prompt. Only
		// a start with no prompt in flight opens a turn of its own.
		if activePrompt == nil {
			r.localTurn.resetAt(event.Ordinal, core.HarnessTurnID(event.Ordinal))
			r.pendingLocalFinish = nil
		}
	case core.RelayObservationCommandCompleted:
		switch outcome := observation.Outcome.(type) {
		case core.RelayCommandOutcomeSteered:
			r.steerLocalTurn(event.Ordinal, outcome.QueuedCommandID)
			r.pendingLocalFinish = nil
		case core.RelayCommandOutcomePrompt:
			r.localTurn.closeSegment()
		case core.RelayCommandOutcomeContextCleared:
			r.localTurn = localTurnReport{}
			r.pendingLocalFinish = nil
		default:
		}
	case core.RelayObservationMailboxEventsDelivered:
		if observation.Steering != nil {
			r.steerLocalTurn(event.Ordinal, observation.Steering.QueuedPromptID)
			r.pendingLocalFinish = nil
		}
	case core.RelayObservationSessionRestarted, core.RelayObservationClosing, core.RelayObservationClosed:
		r.localTurn = localTurnReport{}
		r.pendingLocalFinish = nil
	case core.RelayObservationCommandRejected:
		if observation.Command == core.RelayCommandKindPrompt && localTurnBelongsTo(&r.localTurn, observation.CommandID) {
			// A rejected or interrupted prompt's text belongs to no
			// reportable turn; never let it leak into a later one.
			r.localTurn = localTurnReport{}
			r.pendingLocalFinish = nil
		}
	case core.RelayObservationCommandInterrupted:
		if observation.Command == core.RelayCommandKindPrompt && localTurnBelongsTo(&r.localTurn, observation.CommandID) {
			r.localTurn = localTurnReport{}
			r.pendingLocalFinish = nil
		}
	case core.RelayObservationHarnessTurnSettled:
		r.localTurn.closeSegment()
	case core.RelayObservationSessionUpdate:
		update := &observation.Update
		switch {
		case update.AgentMessageChunk != nil:
			// A chunk naming a different explicit ACP message id starts a
			// new transcript item, so the previous segment is complete. A
			// chunk without an id continues the open segment.
			if update.AgentMessageChunk.MessageID != nil {
				id := string(*update.AgentMessageChunk.MessageID)
				if r.localTurn.segmentMessageID == nil || *r.localTurn.segmentMessageID != id {
					if r.localTurn.segment != "" {
						r.localTurn.closeSegment()
					}
					if r.localTurn.seenMessageIDs == nil {
						r.localTurn.seenMessageIDs = map[string]struct{}{}
					}
					if _, seen := r.localTurn.seenMessageIDs[id]; seen {
						// The projection keeps updating the item this id
						// opened earlier, so this segment is only a suffix
						// of the message the parent will materialize.
						r.localTurn.incompleteMessage = true
					}
					r.localTurn.seenMessageIDs[id] = struct{}{}
					r.localTurn.segmentMessageID = &id
				}
			}
			if appendCapped(&r.localTurn.segment, localTurnChunkText(&update.AgentMessageChunk.Content), core.RelayMailboxByteBudget) {
				// The segment is cut, so whether it draws anything, and
				// what it says, are the daemon's to read from the whole
				// message.
				r.localTurn.incompleteMessage = true
			}
		case core.ClosesAssistantMessage(update):
			r.localTurn.closeSegment()
		}
	default:
	}
}

// localTurnChunkText is an assistant chunk's text exactly as
// core.MaterializedChunksText reads it, so a local report and the daemon's
// report hand the parent the same text. Rust's content_block_text reads the one ContentBlock type; the Go
// projection reads the unstable schema, which shares the wire form, so the
// block crosses by its JSON.
func localTurnChunkText(content *acpschema.ContentBlock) string {
	encoded, err := json.Marshal(content)
	if err != nil {
		return ""
	}
	var block acpunstable.ContentBlock
	if json.Unmarshal(encoded, &block) != nil {
		return ""
	}
	text, _ := core.ContentBlockText(&block)
	return text
}

// steerLocalTurn: a steer moved the running turn to queuedCommandID at
// ordinal. The projected turn starts at that event, and a message from
// before it belongs to no reported span.
func (r *DurableRelay) steerLocalTurn(ordinal uint64, queuedCommandID string) {
	if r.localTurn.startPosition == nil {
		return
	}
	r.localTurn.segment = ""
	r.localTurn.segmentMessageID = nil
	r.localTurn.lastSegment = ""
	r.localTurn.startPosition = &ordinal
	r.localTurn.steeredCommandID = &queuedCommandID
}

// rebuildLocalTurn rebuilds the tracker from the retained hot events after
// a restart. A turn whose start is no longer retained stays unreportable and
// defers to the daemon.
//
// The final snapshot describes only where the session ended up, so the
// prompt in flight is tracked across the replayed events: a Codex
// HarnessTurnStarted during that prompt is not an autonomous start.
func (r *DurableRelay) rebuildLocalTurn() {
	events := slices.Clone(r.hotEvents)
	r.localTurn = localTurnReport{}
	r.pendingLocalFinish = nil
	promptCommands := map[string]struct{}{}
	var replayedActivePrompt *string
	for index := range events {
		event := &events[index]
		if queued, ok := event.Observation.(core.RelayObservationCommandQueued); ok {
			if _, prompt := core.RelayCommandPromptBlocks(queued.Command); prompt {
				promptCommands[queued.CommandID] = struct{}{}
			}
		}
		// A prompt start makes its command the one in flight for this event
		// itself. Other events are tracked against what was already running.
		if started, ok := event.Observation.(core.RelayObservationCommandStarted); ok {
			if _, prompt := promptCommands[started.CommandID]; prompt {
				commandID := started.CommandID
				replayedActivePrompt = &commandID
			}
		}
		r.observeLocalTurnWithActive(event, replayedActivePrompt)
		// Apply this event's effect to the prompt that continues after it.
		switch observation := event.Observation.(type) {
		case core.RelayObservationCommandCompleted:
			switch observation.Outcome.(type) {
			case core.RelayCommandOutcomePrompt, core.RelayCommandOutcomeContextCleared:
				replayedActivePrompt = nil
			default:
			}
		case core.RelayObservationSessionRestarted, core.RelayObservationClosing, core.RelayObservationClosed:
			replayedActivePrompt = nil
		case core.RelayObservationCommandRejected:
			if observation.Command == core.RelayCommandKindPrompt && replayedActivePrompt != nil && *replayedActivePrompt == observation.CommandID {
				replayedActivePrompt = nil
			}
		case core.RelayObservationCommandInterrupted:
			if observation.Command == core.RelayCommandKindPrompt && replayedActivePrompt != nil && *replayedActivePrompt == observation.CommandID {
				replayedActivePrompt = nil
			}
		default:
		}
	}
}

func (r *DurableRelay) setHandbackTool(handbackTool bool) {
	r.handbackTool = handbackTool
}

// ReviewOpen is whether the relay's snapshot holds a review open.
func (r *DurableRelay) ReviewOpen() bool {
	return r.snapshot.ReviewOpen
}

// takeReportableLocalFinish takes the reportability decision computed by
// the latest completion transition. The caller holds the relay lock, so no
// dispatch can start a new turn between the computation and this take.
func (r *DurableRelay) takeReportableLocalFinish() *ReportableLocalFinish {
	finish := r.pendingLocalFinish
	r.pendingLocalFinish = nil
	return finish
}

// promptLocalFinish is the report a prompt completion may deliver locally,
// or nil when the daemon must judge it.
func (r *DurableRelay) promptLocalFinish(commandID, stopReason string, diagnostic *core.TurnDiagnostic, workFacts *core.WorkFacts, completedOrdinal uint64) *ReportableLocalFinish {
	turn := &r.localTurn
	start := core.TrackedLocalTurnStart(turn.startPosition, nil, localTurnBelongsTo(turn, commandID))
	if start == nil {
		return nil
	}
	startPosition := *start
	steeredCommandID := turn.steeredCommandID
	finish := r.reportableLocalFinish(startPosition, completedOrdinal, commandID, steeredCommandID, stopReason, diagnostic, workFacts)
	r.localTurn = localTurnReport{}
	return finish
}

// autonomousLocalFinish is the report an autonomous harness settle may
// deliver locally.
func (r *DurableRelay) autonomousLocalFinish(startOrdinal uint64, stopReason string, workFacts *core.WorkFacts, completedOrdinal uint64) *ReportableLocalFinish {
	commandID := core.HarnessTurnID(startOrdinal)
	// A replay after a worker restart only sees the retained hot events.
	// When this turn's start fell outside that window, the tracker never
	// observed it: the daemon owns the report, and a locally assembled one
	// would carry a span and message this process cannot prove.
	if core.TrackedLocalTurnStart(r.localTurn.startPosition, &startOrdinal, localTurnBelongsTo(&r.localTurn, commandID)) == nil {
		r.localTurn = localTurnReport{}
		return nil
	}
	finish := r.reportableLocalFinish(startOrdinal, completedOrdinal, commandID, nil, stopReason, nil, workFacts)
	r.localTurn = localTurnReport{}
	return finish
}

func (r *DurableRelay) reportableLocalFinish(startPosition, completedOrdinal uint64, commandID string, steeredCommandID *string, stopReason string, diagnostic *core.TurnDiagnostic, workFacts *core.WorkFacts) *ReportableLocalFinish {
	// Nothing may be running, queued or waiting: a promoted turn owns the
	// session now, and the daemon judges it.
	wakeWaiting := slices.ContainsFunc(r.snapshot.PendingMailboxEvents, func(event core.MailboxEvent) bool { return event.Wake })
	busy := r.snapshot.Execution != core.RelayExecutionStateIdle ||
		len(r.snapshot.QueuedPrompts) != 0 ||
		r.snapshot.ActivePrompt != nil ||
		r.snapshot.MailboxHookLease != nil ||
		r.activeMailboxSteer != nil || r.activeHookLease != nil ||
		wakeWaiting ||
		r.snapshot.Goal.Running() ||
		r.ClosePending()
	// Only a clean, normal end of turn is a completed report. A retry or
	// continuation that is already armed owns what happens next.
	unfinished := core.ClassifyPromptCompletion(stopReason) != core.PromptCompletionFinished ||
		diagnostic != nil ||
		(r.snapshot.CapacityRetry != nil && !r.snapshot.CapacityRetry.Submitted) ||
		r.snapshot.RetryAssessment != nil ||
		(r.snapshot.Continuation.QuotaRecovery != nil && !r.snapshot.Continuation.QuotaRecovery.Submitted) ||
		// Kimi is about to open a notification turn answering a settled
		// task; the session is not finished yet.
		len(r.kimiTaskSettlementsPending) != 0
	var handbackMessage *string
	for index := len(r.snapshot.RecordedHandbacks) - 1; index >= 0; index-- {
		handback := r.snapshot.RecordedHandbacks[index]
		if core.ReportAnswers(handback.CommandID, commandID) ||
			(steeredCommandID != nil && core.ReportAnswers(handback.CommandID, *steeredCommandID)) {
			message := handback.Message
			handbackMessage = &message
			break
		}
	}
	lastAssistantMessage := r.localTurn.lastMessage()
	decision := core.LocalFinishDecision(&core.LocalTurnFacts{
		Busy:              busy,
		ReviewOpen:        r.snapshot.ReviewOpen,
		Unfinished:        unfinished,
		HandbackRequired:  r.handbackTool,
		HasHandback:       handbackMessage != nil,
		IncompleteMessage: r.localTurn.incompleteMessage,
		EmptyMailboxWake:  core.CarriesMailboxWake(commandID) && lastAssistantMessage == nil,
	})
	var source core.FinishSource
	switch decision := decision.(type) {
	case core.LocalFinishReport:
		source = decision.Source
	case core.LocalFinishDeferToDaemon:
		return nil
	default:
		panic(fmt.Sprintf("unclassified local finish %T", decision))
	}
	facts := core.WorkFactsUnavailable("the worker did not observe this turn's work")
	if workFacts != nil {
		facts = *workFacts
	}
	return &ReportableLocalFinish{
		Source:               source,
		StartPosition:        startPosition,
		CompletedOrdinal:     completedOrdinal,
		CommandID:            commandID,
		HandbackMessage:      handbackMessage,
		LastAssistantMessage: lastAssistantMessage,
		WorkFacts:            facts,
	}
}

// LocalHandbackRecord is what a local handback recording attempt found
// under the relay lock.
type LocalHandbackRecord int

const (
	// LocalHandbackRecorded: the report was journaled for this carried turn.
	LocalHandbackRecorded LocalHandbackRecord = iota
	// LocalHandbackAlreadyDelivered: the carried turn already had a report;
	// nothing was written.
	LocalHandbackAlreadyDelivered
	// LocalHandbackReviewOpen: a review is open, so the daemon owns the
	// handback.
	LocalHandbackReviewOpen
)

// ReviewOpen is whether the worker's relay currently considers a review
// open.
func (c *RelayCell) ReviewOpen() bool {
	open, err := RelayTryReadValue(c, func(relay *DurableRelay) bool { return relay.ReviewOpen() })
	if err != nil {
		return true
	}
	return open
}

// recordLocalHandback records a handback this worker delivered to its
// parent, deciding under one relay lock whether the report may settle
// locally at all.
//
// pendingReviewRequests runs while the relay lock is held and must only take
// the queue lock, matching the global order (relay first, queue second) used
// by enqueueMarkedAtOriginWith. Checking review-open here, atomically with
// the journal submit, closes the window in which a review could open between
// the check and the record.
func (c *RelayCell) recordLocalHandback(commandID string, handback core.SubagentHandback, pendingReviewRequests func() bool) (LocalHandbackRecord, error) {
	return RelayWriteResult(c, func(relay *DurableRelay) (LocalHandbackRecord, error) {
		switch core.RecordLocalHandback(&relay.snapshot, &handback, relay.snapshot.ReviewOpen || pendingReviewRequests()).Admission {
		case core.HandbackAdmissionReviewOpen:
			return LocalHandbackReviewOpen, nil
		case core.HandbackAdmissionAlreadyDelivered:
			return LocalHandbackAlreadyDelivered, nil
		case core.HandbackAdmissionRecord:
		}
		_, refusal, err := relay.submitCommand(commandID, core.RelayCommandRecordLocalHandback{Handback: core.DeepClone(handback)})
		if err != nil {
			return 0, err
		}
		if refusal != nil {
			return 0, fmt.Errorf("record local handback: %s", relayProtocolErrorDebug(refusal))
		}
		return LocalHandbackRecorded, nil
	})
}

// recordLocalFinish durably records that this worker delivered a completed
// turn's report straight to its parent.
func (c *RelayCell) recordLocalFinish(commandID string, receipt core.LocalFinishReceipt) error {
	_, err := RelayWriteResult(c, func(relay *DurableRelay) (struct{}, error) {
		if slices.ContainsFunc(relay.snapshot.LocallyReportedFinishes, func(existing core.LocalFinishReceipt) bool {
			return existing.CompletedOrdinal == receipt.CompletedOrdinal
		}) {
			return struct{}{}, nil
		}
		_, refusal, err := relay.submitCommand(commandID, core.RelayCommandRecordLocalFinish{Receipt: receipt})
		if err != nil {
			return struct{}{}, err
		}
		if refusal != nil {
			return struct{}{}, fmt.Errorf("record local finish: %s", relayProtocolErrorDebug(refusal))
		}
		return struct{}{}, nil
	})
	return err
}
