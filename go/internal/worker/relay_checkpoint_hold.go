// Port of mj-worker/src/relay/checkpoint_hold.rs.
//
// The worker's own journal writes wait while a checkpoint barrier holds its
// cut.
//
// A ready barrier names the cut a checkpoint archives: the relay frontier at
// its CheckpointReady event. The daemon exports that cut and, for a close,
// seals the relay at exactly that frontier. The barrier already freezes
// command dispatch; this freezes the rest of what the worker writes on its
// own, so the worker is the only owner of the cut and nothing it does can
// move it between the daemon's look and its Close (campaign finding I2-3).
//
// What waits is output that changes no agent work: harness notifications,
// notices and warnings, native-agent output updates. The relay decides this at the
// one place every journal write passes, appendRelayEvent: anything it is
// about to journal other than those, and other than the barrier's own
// commands and a Close sealed at the cut, ends the hold, with the held
// writes journaled first in their order. A runtime event that journals
// nothing therefore leaves the hold alone. A turn the agent starts, a goal
// change, a question for a person or a restart spoils the cut anyway: a
// routine checkpoint sees the new harness turn and abandons its archive, and
// a close is refused and returns the session to work, exactly as before the
// hold existed.
//
// Background work that starts after the cut (an agent terminal, an adapter
// task) journals nothing, so the frontier cannot show it. The relay sees it
// where all background work changes, persistActivityTransition, and spoils
// the barrier's cut: the hold ends and a Close at the cut is refused, like a
// Close after a journaled turn. Work already running when the barrier became
// ready does not spoil it; a Move that accepted interrupting it closes over
// it on purpose. The mark is process-local, like the work: terminals and
// adapter tasks do not survive a worker restart, and work that starts after
// one is seen again.
//
// When the barrier ends, the held writes are journaled in arrival order,
// unless a Close was accepted at the cut. The sealed relay's archive ends at
// the cut, so what the harness said after it is dropped rather than written
// behind the seal.

package worker

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// HeldWrite is one write that waits for the checkpoint barrier to end.
//
// The schema `SessionUpdate` is several hundred bytes. Rust boxes both
// payloads to keep the queue node small, so a hold does not copy that payload
// on every push; a Go interface value already holds its variant by reference.
//
//sumtype:decl
type HeldWrite interface {
	isHeldWrite()
}

type HeldWriteSessionUpdate struct {
	Update acpschema.SessionUpdate
}

type HeldWriteObservation struct {
	Observation core.RelayObservation
}

func (HeldWriteSessionUpdate) isHeldWrite() {}
func (HeldWriteObservation) isHeldWrite()   {}

// observationCanWait is whether an observation can wait behind a checkpoint
// cut. Everything not listed is journaled at once and ends the hold, so a
// new kind of observation is never delayed until someone decides it can
// wait.
func observationCanWait(observation core.RelayObservation) bool {
	switch observed := observation.(type) {
	case core.RelayObservationSessionUpdate, core.RelayObservationNotice,
		core.RelayObservationWarning:
		return true
	case core.RelayObservationNativeAgent:
		_, update := observed.Event.(core.NativeAgentEventUpdate)
		return update
	default:
	}
	return false
}

// WorkerWritesHeld is whether the worker's own writes wait for the
// checkpoint barrier: a barrier is ready, and nothing has ended its hold
// early.
func (r *DurableRelay) WorkerWritesHeld() bool {
	barrier := r.snapshot.CheckpointBarrier
	return r.snapshot.CheckpointReadyThrough != nil &&
		barrier != nil &&
		(r.holdEndedFor == nil || *r.holdEndedFor != *barrier)
}

// workerReserved excludes local admissions while a checkpoint or a
// replacement holds the relay. Called only on the relay writer.
func (r *DurableRelay) workerReserved() bool {
	return r.isQuiesced() || r.checkpointOnly || r.snapshot.Execution == core.RelayExecutionStateClosed ||
		r.snapshot.CheckpointBarrier != nil || r.pendingCheckpointBarrier()
}

// closeCutRefusal is why a Close at this cut must be refused, or false when
// the cut is still the one the barrier made. The only place Close acceptance
// reads the cut: the barrier, its ready cursor, the journal frontier, and
// whether work started after it.
func (r *DurableRelay) closeCutRefusal(barrierCommandID string, expected *core.RelayCursor) (string, bool) {
	if !r.atCheckpointCut(barrierCommandID, expected) {
		return "close does not match the current checkpoint cut", true
	}
	if r.hasInFlightWorkReservation() {
		return "in-flight session work started after the checkpoint cut", true
	}
	spoiled, barrier := r.cutSpoiledFor, r.snapshot.CheckpointBarrier
	if (spoiled == nil) == (barrier == nil) && (spoiled == nil || *spoiled == *barrier) {
		return "background work started after the checkpoint cut or checkpoint state changed", true
	}
	return "", false
}

// hasLiveCheckpointCut is whether a ready checkpoint cut is still live and
// unspoiled at the current journal frontier.
func (r *DurableRelay) hasLiveCheckpointCut() bool {
	s := &r.snapshot
	return s.CheckpointBarrier != nil &&
		s.CheckpointReadyThrough != nil && *s.CheckpointReadyThrough == s.LatestOrdinal &&
		s.CheckpointReadyDigest != nil && *s.CheckpointReadyDigest == s.LatestDigest &&
		!relayOptionalStringEqual(r.cutSpoiledFor, s.CheckpointBarrier)
}

// atCheckpointCut is whether expected is still the ready cut of the barrier
// barrierCommandID, with nothing journaled after it.
func (r *DurableRelay) atCheckpointCut(barrierCommandID string, expected *core.RelayCursor) bool {
	s := &r.snapshot
	return s.CheckpointBarrier != nil && *s.CheckpointBarrier == barrierCommandID &&
		s.CheckpointReadyThrough != nil && s.CheckpointReadyDigest != nil &&
		*s.CheckpointReadyThrough == expected.Ordinal && *s.CheckpointReadyDigest == expected.Digest &&
		s.LatestOrdinal == expected.Ordinal &&
		s.LatestDigest == expected.Digest
}

// checkpointMailbox is the mail the relay holds at the barrier's cut. A
// non-empty refusal is the reason the cut cannot be read (Rust's inner Err).
//
// The mail this relay holds at a ready barrier's cut, for the checkpoint
// that archives the cut. Events leased to a hook come back first, where
// returning the lease would put them: the hook never confirmed that the
// agent saw them. err is a frame-size failure.
func (r *DurableRelay) checkpointMailbox(barrierCommandID string, cut *core.RelayCursor) (mailbox core.CanonicalMailbox, refusal string, err error) {
	if !r.atCheckpointCut(barrierCommandID, cut) {
		return core.CanonicalMailbox{}, "the relay is no longer at this checkpoint cut", nil
	}
	mailbox = r.mailboxAtCut()
	// The answer travels in one relay frame, which the relay snapshot that
	// holds these fields may exceed. Refuse with an answer rather than a
	// frame the transport would drop.
	if err := core.EnsureSerializedBudget(mailbox, core.MaxFrameBytes-core.RelayEventEnvelopeReserve, "checkpoint mailbox"); err != nil {
		return core.CanonicalMailbox{}, "", err
	}
	return mailbox, "", nil
}

// mailboxAtCut is the mail held now, which at a cut is the mail at the cut.
// Events leased to a hook come first.
func (r *DurableRelay) mailboxAtCut() core.CanonicalMailbox {
	var pendingEvents []core.MailboxEvent
	if lease := r.snapshot.MailboxHookLease; lease != nil {
		pendingEvents = slices.Clone(lease.Events)
	}
	pendingEvents = append(pendingEvents, r.snapshot.PendingMailboxEvents...)
	return core.CanonicalMailbox{
		ScheduledWakes:       core.DeepClone(r.snapshot.ScheduledWakes),
		PendingEvents:        pendingEvents,
		DeliveredEventKeys:   maps.Clone(r.snapshot.DeliveredMailboxEventKeys),
		ReleasedFinishedKeys: slices.Clone(r.snapshot.ReleasedFinishedKeys),
		FinishedKeyPins:      maps.Clone(r.snapshot.FinishedKeyPins),
		PromptContexts:       maps.Clone(r.snapshot.MailboxPromptContexts),
		QuotaInput:           core.CanonicalQuotaInput{},
	}
}

// liveSyncQueue is the queue and active turn a capture records. A prompt
// that started but was never claimed has not reached the harness, so it is
// captured as the head of the queue and restore sends it. Only a
// checkpoint-only worker can prove that: a live worker can claim and send it
// without advancing the journal. A cancelled prompt stays active, so restore
// settles it. Checkpoint-only reopen already interrupts park questions
// (recoverNonterminalCommands), so none is pending here.
//
// A configuration change leaves the queue when it starts and never becomes
// the active prompt; it settles only when the harness answers. One that has
// started and not settled is still outstanding at the cut, so it is captured
// ahead of the queue: nothing queued starts before it settles
// (configurationDispatchInProgress). This holds on a live worker too, whose
// claim is not journaled, so Pending and InFlight look the same at the cut;
// restore may apply the value again, as it does for one still queued at the
// cut. Its queue time is not kept once it starts, so the capture time stands
// in for it.
func (r *DurableRelay) liveSyncQueue() ([]core.QueuedRelayPrompt, *core.ActiveRelayPrompt) {
	queue, active := r.snapshot.QueuedPrompts, r.snapshot.ActivePrompt
	if started := r.startedConfigurationChanges(); len(started) > 0 {
		queue = append(started, queue...)
	}
	if !r.checkpointOnly || active == nil {
		return queue, active
	}
	if r.snapshot.CancellingPromptID != nil && *r.snapshot.CancellingPromptID == active.CommandID {
		return queue, active
	}
	dispatch, ok := r.snapshot.Dispatches[active.CommandID]
	if !ok || dispatch.PromptMayHaveReachedAgent() {
		return queue, active
	}
	if _, prompt := core.RelayCommandPromptBlocks(dispatch.Command); !prompt {
		return queue, active
	}
	head := core.QueuedRelayPrompt{CommandID: active.CommandID, CreatedAtMs: active.CreatedAtMs}
	return append([]core.QueuedRelayPrompt{head}, queue...), nil
}

// startedConfigurationChanges are the queue entries for configuration changes
// that have started and not settled, in acceptance order.
func (r *DurableRelay) startedConfigurationChanges() []core.QueuedRelayPrompt {
	ids := r.acceptedCommandIDs(func(_ string, dispatch core.RelayDispatchRecord) bool {
		config := core.RelayCommandIsConfiguration(dispatch.Command)
		return config && (dispatch.State == core.RelayDispatchStatePending || dispatch.State == core.RelayDispatchStateInFlight)
	})
	now := core.EpochMillis()
	started := make([]core.QueuedRelayPrompt, 0, len(ids))
	for _, id := range ids {
		started = append(started, core.QueuedRelayPrompt{CommandID: id, CreatedAtMs: now})
	}
	return started
}

// liveSyncMailbox is everything a checkpoint reads from the worker's mailbox
// now, which at a cut is the cut.
func (r *DurableRelay) liveSyncMailbox(queue []core.QueuedRelayPrompt) (core.CheckpointMailboxRead, error) {
	// The controller holds the cut's queued wakes as projection rows
	// without payloads, so the worker supplies the prompt of each one its
	// queue holds, from the same cut as the mailbox.
	wakePrompts := map[string][]json.RawMessage{}
	// Only the current queue: Dispatches also keeps settled commands.
	for _, queued := range queue {
		commandID := queued.CommandID
		if !core.CarriesMailboxWake(commandID) {
			continue
		}
		dispatch, ok := r.snapshot.Dispatches[commandID]
		if !ok {
			continue
		}
		prompt, ok := core.RelayCommandPromptBlocks(dispatch.Command)
		if !ok || len(prompt) == 0 {
			continue
		}
		blocks := make([]json.RawMessage, 0, len(prompt))
		for index := range prompt {
			encoded, err := core.SerdeJSON(prompt[index])
			if err != nil {
				return core.CheckpointMailboxRead{}, err
			}
			blocks = append(blocks, encoded)
		}
		wakePrompts[commandID] = blocks
	}
	mailbox := r.mailboxAtCut()
	quotaInput, err := checkpointQuotaInput(&r.snapshot)
	if err != nil {
		return core.CheckpointMailboxRead{}, err
	}
	mailbox.QuotaInput = quotaInput
	return core.CheckpointMailboxRead{Mailbox: mailbox, WakePrompts: wakePrompts}, nil
}

// liveSyncQueuedPrompts snapshots the worker's queued commands at the same
// relay ordinal as liveSyncMailbox so restore can start the worker cleanly
// from S without reconciling S-era mailbox maps against a later queue at F.
func (r *DurableRelay) liveSyncQueuedPrompts(queue []core.QueuedRelayPrompt) ([]core.CanonicalQueuedPrompt, error) {
	queued := make([]core.CanonicalQueuedPrompt, 0, len(queue))
	for _, entry := range queue {
		dispatch, ok := r.snapshot.Dispatches[entry.CommandID]
		if !ok {
			continue
		}
		kind := core.QueueKind(dispatch.Command)
		var content []json.RawMessage
		if !kind.IsPrompt() {
			var err error
			content, err = transcript.QueuedCommandContent(entry.CommandID, dispatch.Command)
			if err != nil {
				return nil, err
			}
		} else {
			prompt, ok := core.RelayCommandPromptBlocks(dispatch.Command)
			if !ok {
				return nil, fmt.Errorf("queued command %s is not a prompt", entry.CommandID)
			}
			content = make([]json.RawMessage, 0, len(prompt))
			for index := range prompt {
				encoded, err := core.SerdeJSON(prompt[index])
				if err != nil {
					return nil, err
				}
				content = append(content, encoded)
			}
		}
		command, _ := dispatch.Command.(core.RelayCommandPrompt)
		queued = append(queued, core.CanonicalQueuedPrompt{
			PreparedRestart: command.PreparedRestart,
			CommandID:       entry.CommandID,
			Kind:            kind,
			Content:         content,
			QueuedAtMs:      entry.CreatedAtMs,
		})
	}
	return queued, nil
}

// liveSyncFields are the worker-owned restore fields, read with the relay
// ordinal in one look at the relay.
func (r *DurableRelay) liveSyncFields() (core.SyncWorkerFields, error) {
	state := r.snapshot.OperationalState()
	assessment := core.Checkpoint{
		LastReplyItemID:      state.LastReplyItemID,
		LastReplyItemOrdinal: state.LastReplyItemOrdinal,
		LastReplyItemKnown:   state.LastReplyItemKnown,
		ReplyEscapeItem:      r.snapshot.ReplyEscapeItem,
		ReplyEscape:          r.snapshot.ReplyEscape,

		PendingRatings:   r.snapshot.PendingRatings,
		PublishedRatings: r.snapshot.PublishedRatings,
		MessageStream:    r.snapshot.MessageStream,
		OpenRequest: &core.CheckpointOpenRequest{
			Request:            state.OpenRequest,
			PersonInputThrough: state.PersonInputThrough,
		},
		Version:        1,
		Context:        state.AssessmentContext,
		Assessment:     state.Assessment,
		Continuation:   state.Continuation,
		CapacityRetry:  state.CapacityRetry,
		TurnCompletion: state.TurnCompletion,
	}
	encodedAssessment, err := core.SerdeJSON(assessment)
	if err != nil {
		return core.SyncWorkerFields{}, err
	}
	queue, active := r.liveSyncQueue()
	mailbox, err := r.liveSyncMailbox(queue)
	if err != nil {
		return core.SyncWorkerFields{}, err
	}
	queuedPrompts, err := r.liveSyncQueuedPrompts(queue)
	if err != nil {
		return core.SyncWorkerFields{}, err
	}
	notificationStack := state.NotificationStack
	fields := core.SyncWorkerFields{
		Ordinal:           r.snapshot.LatestOrdinal,
		AssessmentState:   encodedAssessment,
		NotificationStack: &notificationStack,
		Mailbox:           mailbox,
		QueuedPrompts:     &queuedPrompts,
		Steering:          &core.SyncSteeringState{},
	}
	if steering := r.snapshot.Steering; steering != nil && steering.HoldsQueue() {
		uncertain := core.CanonicalUncertainSteeringFrom(steering)
		fields.Steering.Uncertain = &uncertain
	}
	if active != nil {
		activeID := active.CommandID
		fields.ActivePromptID = &activeID
		// When the active turn at capture is a mailbox wake, its mail lives in
		// the wake dispatch rather than MailboxPromptContexts and its event keys
		// are already in DeliveredEventKeys. Carry the rendered wake mail under
		// PromptContexts[activeID] so restore prepends it to PendingPromptContext
		// alongside any other claimed mail for the interrupted active turn.
		if core.CarriesMailboxWake(activeID) {
			if dispatch, ok := r.snapshot.Dispatches[activeID]; ok {
				if wakeText := activeMailboxWakeText(dispatch.Command); wakeText != "" {
					if fields.Mailbox.Mailbox.PromptContexts == nil {
						fields.Mailbox.Mailbox.PromptContexts = map[string]string{}
					}
					if existing, ok := fields.Mailbox.Mailbox.PromptContexts[activeID]; ok && strings.TrimSpace(existing) != "" {
						fields.Mailbox.Mailbox.PromptContexts[activeID] = wakeText + "\n\n" + existing
					} else {
						fields.Mailbox.Mailbox.PromptContexts[activeID] = wakeText
					}
				}
			}
		}
	}
	if evidence := r.snapshot.NativeUseEvidence; evidence != nil {
		copied := *evidence
		fields.NativeUseEvidence = &copied
	}
	if pending := r.snapshot.PendingPromptContext; pending != nil {
		text := pending.Text
		fields.PendingPromptContext = &text
	}
	return fields, nil
}

func activeMailboxWakeText(command core.RelayCommand) string {
	blocks, ok := core.RelayCommandPromptBlocks(command)
	if !ok {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		if block.Text != nil && strings.TrimSpace(block.Text.Text) != "" {
			parts = append(parts, block.Text.Text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// checkpointMailboxText is the serialized CheckpointMailboxRead for one
// barrier and cut.
type checkpointMailboxText struct {
	barrierCommandID string
	cut              core.RelayCursor
	json             string
}

// checkpointMailboxReadText is everything a checkpoint reads from the
// worker's mailbox at the cut, serialized once per barrier and cut. The
// pages of a read are slices of this text, so reading a large mailbox costs
// one serialization, not one per page. A request for another barrier or cut
// replaces it; the relay drops it as soon as it journals anything, which
// ends the cut and with it every barrier, and refuses a request for a cut it
// has moved past. err is a serialization failure; a non-empty refusal is
// that refusal.
func (r *DurableRelay) checkpointMailboxReadText(barrierCommandID string, cut *core.RelayCursor) (text string, refusal string, err error) {
	if !r.atCheckpointCut(barrierCommandID, cut) {
		r.checkpointMailboxText = nil
		return "", "the relay is no longer at this checkpoint cut", nil
	}
	if cached := r.checkpointMailboxText; cached == nil || cached.barrierCommandID != barrierCommandID || cached.cut != *cut {
		r.checkpointMailboxText = nil
		read, err := r.liveSyncMailbox(r.snapshot.QueuedPrompts)
		if err != nil {
			return "", "", err
		}
		encoded, err := core.SerdeJSON(read)
		if err != nil {
			return "", "", err
		}
		r.checkpointMailboxText = &checkpointMailboxText{
			barrierCommandID: barrierCommandID,
			cut:              *cut,
			json:             string(encoded),
		}
	}
	return r.checkpointMailboxText.json, "", nil
}

// checkpointQuotaInput is the snapshot's retained quota, claimed, steered
// and frozen input as the archive holds it.
func checkpointQuotaInput(snapshot *core.RelaySnapshot) (core.CanonicalQuotaInput, error) {
	values := func(blocks []acpschema.ContentBlock) ([]json.RawMessage, error) {
		var encoded []json.RawMessage
		for index := range blocks {
			value, err := core.SerdeJSON(blocks[index])
			if err != nil {
				return nil, err
			}
			encoded = append(encoded, value)
		}
		return encoded, nil
	}
	byCommand := func(contexts map[string][]acpschema.ContentBlock) (map[string][]json.RawMessage, error) {
		if len(contexts) == 0 {
			return nil, nil
		}
		encoded := make(map[string][]json.RawMessage, len(contexts))
		for commandID, blocks := range contexts {
			value, err := values(blocks)
			if err != nil {
				return nil, err
			}
			if value == nil {
				value = []json.RawMessage{}
			}
			encoded[commandID] = value
		}
		return encoded, nil
	}
	var input core.CanonicalQuotaInput
	var err error
	if input.Pending, err = values(snapshot.QuotaInterruptedInput); err != nil {
		return input, err
	}
	if input.Claimed, err = byCommand(snapshot.QuotaPromptContexts); err != nil {
		return input, err
	}
	if input.Steered, err = byCommand(snapshot.SteeredPromptContexts); err != nil {
		return input, err
	}
	if len(snapshot.FrozenPromptContexts) > 0 {
		input.FrozenPromptContexts = maps.Clone(snapshot.FrozenPromptContexts)
	}
	return input, nil
}

// checkpointMailboxPage is one frame's worth of text from offset, which
// must be a character boundary at or before the end. Sized by the escaped
// length each character takes in the response and checked against the real
// frame, so a page never fits only by an estimate. A non-empty refusal is
// for the caller.
func checkpointMailboxPage(text string, offset int, requestID string, protocolVersion uint32) (core.RelayResponsePayloadCheckpointMailboxPage, string, error) {
	response := func(page string, nextOffset *uint64) core.RelayResponseEnvelope {
		return core.RelayResponseEnvelope{
			RequestID:       requestID,
			ProtocolVersion: protocolVersion,
			Body: core.RelayResponseBodyOk{Payload: core.RelayResponsePayloadCheckpointMailboxPage{
				Page:       page,
				NextOffset: nextOffset,
			}},
		}
	}
	const refusal = "checkpoint mailbox page cannot fit in a relay response frame"
	// The widest next offset, and the newline that ends the frame.
	widest := uint64(math.MaxUint64)
	fixedFrame, err := core.SerdeJSON(response("", &widest))
	if err != nil {
		return core.RelayResponsePayloadCheckpointMailboxPage{}, "", err
	}
	budget := max(core.MaxFrameBytes-(len(fixedFrame)+1), 0)
	used, end := 0, offset
	for index, character := range text[offset:] {
		width := utf8.RuneLen(character)
		if character == utf8.RuneError && width != 1 {
			// An invalid byte Go decodes as U+FFFD is one byte of text.
			if _, size := utf8.DecodeRuneInString(text[offset+index:]); size == 1 {
				width = 1
			}
		}
		var escaped int
		switch {
		case character == '"' || character == '\\' || character == '\n' || character == '\r' || character == '\t' || character == '\b' || character == '\f':
			escaped = 2
		case character < ' ':
			escaped = 6
		default:
			escaped = width
		}
		if used+escaped > budget {
			break
		}
		used += escaped
		end = offset + index + width
	}
	if end == offset && offset != len(text) {
		return core.RelayResponsePayloadCheckpointMailboxPage{}, refusal, nil
	}
	var nextOffset *uint64
	if end < len(text) {
		next := uint64(end)
		nextOffset = &next
	}
	page := text[offset:end]
	frame, err := core.SerdeJSON(response(page, nextOffset))
	if err != nil {
		return core.RelayResponsePayloadCheckpointMailboxPage{}, "", err
	}
	if len(frame)+1 > core.MaxFrameBytes {
		return core.RelayResponsePayloadCheckpointMailboxPage{}, refusal, nil
	}
	return core.RelayResponsePayloadCheckpointMailboxPage{Page: page, NextOffset: nextOffset}, "", nil
}

// checkpointNativeUse is the worker-owned native-session-use evidence at a
// ready barrier's cut, or the reason it cannot be read there.
func (r *DurableRelay) checkpointNativeUse(barrierCommandID string, cut *core.RelayCursor) (*core.NativeSessionUseEvidence, *string, string) {
	if !r.atCheckpointCut(barrierCommandID, cut) ||
		(r.cutSpoiledFor != nil && *r.cutSpoiledFor == barrierCommandID) {
		return nil, nil, "the relay is no longer at this checkpoint cut"
	}
	var evidence *core.NativeSessionUseEvidence
	if r.snapshot.NativeUseEvidence != nil {
		copied := *r.snapshot.NativeUseEvidence
		evidence = &copied
	}
	var context *string
	if r.snapshot.PendingPromptContext != nil {
		text := r.snapshot.PendingPromptContext.Text
		context = &text
	}
	return evidence, context, ""
}

// spoilCheckpointCut spoils the ready barrier's cut for changes the frontier
// cannot show (background work started after it, or checkpoint state
// changed without a journal event), and ends its hold.
func (r *DurableRelay) spoilCheckpointCut() error {
	if r.snapshot.CheckpointReadyThrough == nil || r.snapshot.CheckpointBarrier == nil {
		return nil
	}
	barrier := *r.snapshot.CheckpointBarrier
	r.cutSpoiledFor = &barrier
	return r.EndCheckpointHold()
}

// currentBackgroundWork is the background work running now, by identity.
func (r *DurableRelay) currentBackgroundWork() map[string]struct{} {
	current := map[string]struct{}{}
	for _, command := range r.backgroundCommands() {
		current[command.ID] = struct{}{}
	}
	for id := range r.activeAgentTerminals {
		current["terminal:"+id] = struct{}{}
	}
	// Monitors need no entry of their own: backgroundCommands lists every
	// registered monitor, so the loop above already carries monitor:<id>.
	return current
}

// baselineBackgroundWorkAtCut records the work running when a barrier
// becomes ready, which does not spoil its cut.
func (r *DurableRelay) baselineBackgroundWorkAtCut() {
	r.knownBackgroundWork = r.currentBackgroundWork()
}

// noteBackgroundWork spoils the ready cut when background work started after
// it.
func (r *DurableRelay) noteBackgroundWork() error {
	current := r.currentBackgroundWork()
	started := false
	for id := range current {
		if _, known := r.knownBackgroundWork[id]; !known {
			started = true
			break
		}
	}
	r.knownBackgroundWork = current
	if started {
		return r.spoilCheckpointCut()
	}
	return nil
}

// EndCheckpointHold ends the hold early and journals the held writes in
// their order.
func (r *DurableRelay) EndCheckpointHold() error {
	if !r.WorkerWritesHeld() {
		return nil
	}
	barrier := *r.snapshot.CheckpointBarrier
	r.holdEndedFor = &barrier
	return r.replayHeldWrites()
}

// endCheckpointHoldFor ends the hold before journaling an observation that
// cannot wait, unless it is the barrier's own control or a Close sealed at
// the cut is pending.
func (r *DurableRelay) endCheckpointHoldFor(commandID *string, observation core.RelayObservation) error {
	if !r.WorkerWritesHeld() || r.ClosePending() || r.isCheckpointControl(commandID, observation) {
		return nil
	}
	return r.EndCheckpointHold()
}

// isCheckpointControl is whether the event belongs to a checkpoint barrier
// or Close command. These are how the cut is made, completed and sealed, not
// work that spoils it.
func (r *DurableRelay) isCheckpointControl(commandID *string, observation core.RelayObservation) bool {
	var command core.RelayCommand
	if queued, ok := observation.(core.RelayObservationCommandQueued); ok {
		command = queued.Command
	} else if commandID != nil {
		if dispatch, ok := r.snapshot.Dispatches[*commandID]; ok {
			command = dispatch.Command
		}
	}
	switch command.(type) {
	case core.RelayCommandBeginCheckpoint, core.RelayCommandCompleteCheckpoint,
		core.RelayCommandReleaseCheckpoint, core.RelayCommandClose:
		return true
	default:
	}
	return false
}

// settleHeldWrites journals the held writes once the barrier ended, or drops
// them behind the cut a close sealed.
func (r *DurableRelay) settleHeldWrites() error {
	if len(r.heldWrites) == 0 || r.WorkerWritesHeld() {
		return nil
	}
	if r.ClosePending() {
		slog.Info("dropped worker writes held behind the cut a close sealed",
			"session_id", r.snapshot.SessionID, "dropped", len(r.heldWrites))
		r.heldWrites = nil
		return nil
	}
	return r.replayHeldWrites()
}

// holdObservation returns the observation to journal now, or nil when it
// waits behind the cut.
func (r *DurableRelay) holdObservation(observation core.RelayObservation) (core.RelayObservation, error) {
	if !r.WorkerWritesHeld() {
		return observation, nil
	}
	if !observationCanWait(observation) {
		if err := r.EndCheckpointHold(); err != nil {
			return nil, err
		}
		return observation, nil
	}
	r.heldWrites = append(r.heldWrites, HeldWriteObservation{Observation: observation})
	return nil, nil
}

// holdSessionUpdate returns the update to journal now, or nil when it waits
// behind the cut.
func (r *DurableRelay) holdSessionUpdate(update acpschema.SessionUpdate) (*acpschema.SessionUpdate, error) {
	if !r.WorkerWritesHeld() {
		return &update, nil
	}
	needed, err := r.sessionUpdateNeedsTheJournalNow(&update)
	if err != nil {
		return nil, err
	}
	if needed {
		if err := r.EndCheckpointHold(); err != nil {
			return nil, err
		}
		return &update, nil
	}
	r.heldWrites = append(r.heldWrites, HeldWriteSessionUpdate{Update: update})
	return nil, nil
}

// sessionUpdateNeedsTheJournalNow is whether an update changes agent work: a
// goal change, or output that opens a harness turn.
//
// The same decisions RecordSessionUpdate makes, asked before it makes them:
// a goal change, a Codex goal that starts running, or Claude output that
// opens a turn of the harness's own.
func (r *DurableRelay) sessionUpdateNeedsTheJournalNow(update *acpschema.SessionUpdate) (bool, error) {
	goal := r.snapshot.Goal
	if _, err := goal.Apply(update); err != nil {
		return false, err
	}
	if !reflect.DeepEqual(goal, r.snapshot.Goal) {
		return true, nil
	}
	claude := r.harnessTurns == HarnessTurnPolicyClaudeAdapter
	if !claude || r.isClaudeStopAcknowledgement(update) {
		return false, nil
	}
	if _, notice := r.noticeOutsideAnyTurn(update); notice {
		return false, nil
	}
	return r.opensHarnessTurn(update), nil
}

func (r *DurableRelay) replayHeldWrites() error {
	// These writes entered before the cut and were held for ordered replay.
	writes := r.heldWrites
	r.heldWrites = nil
	for _, write := range writes {
		var err error
		switch write := write.(type) {
		case HeldWriteSessionUpdate:
			_, err = r.recordAdmittedSessionUpdate(write.Update)
		case HeldWriteObservation:
			_, err = r.recordAdmittedObservation(write.Observation)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
