// Port of mj-controller/src/controller/resume/mirror_canonical.rs.

// Construct a restore seed from the durable projection and a mirror cut.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	acpschema "github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

// mirrorProjectedResults are the results the projection holds for the last
// turn and the last command, which a rebuild from the archive would lose. A
// restore puts them back on the projection it installs: a caller waiting on a
// settled /clear reads LastCommandResult, and the turn's outcome answers a
// waiter on the interrupted turn.
type mirrorProjectedResults struct {
	LastTurnOutcome   *core.MaterializedTurnOutcome
	LastCommandResult *core.CommandResult
}

func (r mirrorProjectedResults) applyTo(projection *core.MaterializedSession) {
	if r.LastTurnOutcome != nil {
		copied := *r.LastTurnOutcome
		projection.LastTurnOutcome = &copied
	}
	if r.LastCommandResult != nil {
		copied := *r.LastCommandResult
		projection.LastCommandResult = &copied
	}
}

type MirrorCanonical struct {
	ContinuationID         string
	Results                mirrorProjectedResults
	Canonical              core.CanonicalSessionSnapshot
	SettledInterruptedTurn bool
	EvidenceDowngraded     bool
	SeedMailbox            core.CanonicalMailbox
	DroppedMailboxKeys     []string
}

func restoreQueue(queuedPrompts *[]core.CanonicalQueuedPrompt, wakePrompts map[string][]json.RawMessage) map[string]struct{} {
	droppedWakes := map[string]struct{}{}
	// Rust: `queued_prompts.retain_mut`.
	kept := (*queuedPrompts)[:0]
	for _, queued := range *queuedPrompts {
		if !core.CarriesMailboxWake(queued.CommandID) || len(queued.Content) != 0 {
			kept = append(kept, queued)
			continue
		}
		if prompt, ok := wakePrompts[queued.CommandID]; ok && len(prompt) != 0 {
			queued.Content = slices.Clone(prompt)
			kept = append(kept, queued)
		} else {
			droppedWakes[core.CarriedCommand(queued.CommandID)] = struct{}{}
		}
	}
	*queuedPrompts = kept
	return droppedWakes
}

// mirrorCut is what a restore from a mirror cut starts from.
type mirrorCut struct {
	// projection is nil when the session has none.
	projection *core.MaterializedSession
	generation uint64
	// queue is nil when the mirror captured none.
	queue []core.CanonicalQueuedPrompt
	// unfinished lists the accepted commands the projection has not seen
	// finish, in acceptance order.
	unfinished []store.CutCommand
	atFrontier []store.CutCommand
	// harnessTouch is the ordinal of the last projected event that may have
	// reached the harness.
	harnessTouch uint64
	// requeue is the projection's active turn when the cut proves its prompt
	// never reached the harness; restore returns it to the queue.
	requeue *core.CanonicalQueuedPrompt
}

// unsentTurn is the captured head of the queue when it is the projection's
// active turn, started at or before the cut. Only a checkpoint-only worker
// captures a started prompt there, and only when it never sent it
// (DurableRelay.liveSyncQueue); its other captures keep the prompt active. A
// start after the cut proves nothing: a live worker reads the queue before it
// collects the native session, so it may have sent the prompt in between.
func unsentTurn(projection *core.MaterializedSession, fields *core.SyncWorkerFields, queue []core.CanonicalQueuedPrompt) *core.CanonicalQueuedPrompt {
	if projection == nil || fields.QueuedPrompts == nil || fields.ActivePromptID != nil || len(queue) == 0 {
		return nil
	}
	active, head := projection.ActiveTurn, queue[0]
	if active == nil || active.SteeredInto != nil || active.CommandID != head.CommandID ||
		active.TurnStartPosition > fields.Ordinal || !head.Kind.IsPrompt() {
		return nil
	}
	// A wake whose mail the capture lost is dropped from the restored queue
	// (restoreQueue), so it cannot go back to the queue either.
	if len(head.Content) == 0 && len(fields.Mailbox.WakePrompts[head.CommandID]) == 0 {
		return nil
	}
	return &head
}

// loadMirrorCut loads the projection, its generation and the queue a restore
// from the cut in fields starts with: the worker's queue at the cut without
// the configuration changes the projection has since seen settle. Restore
// takes the configuration from the projection, which can be newer than the
// cut, so it already holds their outcome: sending one again would undo a
// later change to the same key (#2936) or repeat a change whose result the
// user has already seen. A change the projection has not seen settle is
// still outstanding and stays. Prompts stay, because restore returns the
// workspace to the cut. When the projection is nil, nothing is dropped.
func loadMirrorCut(sessionID string, fields *core.SyncWorkerFields) (mirrorCut, error) {
	var queue []core.CanonicalQueuedPrompt
	var configIDs []string
	if fields.QueuedPrompts != nil {
		queue = cloneCanonicalQueuedPrompts(*fields.QueuedPrompts)
		for _, queued := range queue {
			if !queued.Kind.IsPrompt() {
				configIDs = append(configIDs, queued.CommandID)
			}
		}
	}
	loaded, err := store.LoadMaterializedCut(sessionID, configIDs)
	if err != nil {
		return mirrorCut{}, err
	}
	queue = slices.DeleteFunc(queue, func(queued core.CanonicalQueuedPrompt) bool {
		_, done := loaded.Settled[queued.CommandID]
		return done && !queued.Kind.IsPrompt()
	})
	return mirrorCut{
		projection: loaded.Projection, generation: loaded.Generation, queue: queue, unfinished: loaded.Unfinished,
		atFrontier: loaded.AtFrontier, harnessTouch: loaded.HarnessTouchOrdinal,
		requeue: unsentTurn(loaded.Projection, fields, queue),
	}, nil
}

// restoredQueue is the queue a restore from the cut starts with, under the
// IDs prepareMirrorCanonicalWithFields gives it, without settling anything.
func (cut *mirrorCut) restoredQueue(fields *core.SyncWorkerFields, mailbox *core.CanonicalMailbox) []core.CanonicalQueuedPrompt {
	queued := cloneCanonicalQueuedPrompts(cut.queue)
	restoreQueue(&queued, fields.Mailbox.WakePrompts)
	if cut.projection != nil {
		requeued := ""
		if cut.requeue != nil {
			requeued = cut.requeue.CommandID
		}
		dedupeMirrorReplayQueuedPrompts(cut.projection, queued, mailbox, requeued)
	}
	return queued
}

// splitMoveHead splits a Move capture's restored queue into the started work
// the Move carries to the destination and the queue the person chose for.
// The capture lists started, unfinished work ahead of the queue: a prompt the
// source never sent to the agent, then configuration changes the agent never
// answered. The head is the longest prefix of restored that is not confirmed
// as queued and is one of:
//   - named in confirmed.CarriedCommands: an earlier attempt classified it,
//     and a restore that settled the prompt since leaves the cut unable to
//     prove it;
//   - the first entry when the cut proves its prompt was never sent;
//   - a configuration change the projection accepted and started but has not
//     seen settle. Unfinished alone is not proof, because it also lists
//     commands that are still queued.
//
// A command the person confirmed as queued stays queued: their choice for it
// applies. The cut is nil for a capture without a mirror cut, where only
// confirmed.CarriedCommands applies. confirmed may be nil.
func splitMoveHead(cut *mirrorCut, restored []core.CanonicalQueuedPrompt, confirmed *core.MovePreparation) (head, rest []core.CanonicalQueuedPrompt) {
	idsOf := func(commands []core.MaterializedQueuedPrompt) map[string]struct{} {
		ids := make(map[string]struct{}, len(commands))
		for i := range commands {
			ids[commands[i].CommandID] = struct{}{}
		}
		return ids
	}
	var queued, carried map[string]struct{}
	if confirmed != nil {
		queued, carried = idsOf(confirmed.QueuedCommands), idsOf(confirmed.CarriedCommands)
	}
	unfinished := map[string]struct{}{}
	projected := map[string]struct{}{}
	requeued := ""
	if cut != nil {
		for _, command := range cut.unfinished {
			unfinished[command.CommandID] = struct{}{}
		}
		if cut.projection != nil {
			for i := range cut.projection.QueuedPrompts {
				projected[cut.projection.QueuedPrompts[i].CommandID] = struct{}{}
			}
		}
		if cut.requeue != nil {
			requeued = cut.requeue.CommandID
		}
	}
	n := 0
	for ; n < len(restored); n++ {
		entry := &restored[n]
		id := entry.CommandID
		if _, confirmedQueued := queued[id]; confirmedQueued {
			break
		}
		_, named := carried[id]
		_, unfinishedID := unfinished[id]
		_, stillQueued := projected[id]
		started := !entry.Kind.IsPrompt() && unfinishedID && !stillQueued
		unsent := n == 0 && requeued != "" && id == requeued
		if !(named || unsent || started) {
			break
		}
	}
	return restored[:n:n], restored[n:]
}

func readMirrorWorkerFields(ctx context.Context, sessionDir string, manifest *checkpoint.Manifest) (core.SyncWorkerFields, error) {
	var file *checkpoint.ManifestFile
	for index := range manifest.Files {
		if manifest.Files[index].Path == "fields.json" {
			file = &manifest.Files[index]
			break
		}
	}
	if file == nil {
		return core.SyncWorkerFields{}, errors.New("mirror worker fields are missing")
	}
	var fields core.SyncWorkerFields
	if err := readPublishedMirrorJSON(ctx, sessionDir, file, &fields); err != nil {
		return core.SyncWorkerFields{}, fmt.Errorf("read mirror worker fields: %w", err)
	}
	if fields.Ordinal != manifest.WorkerFieldsOrdinal {
		return core.SyncWorkerFields{}, errors.New("mirror worker fields ordinal differs from manifest")
	}
	return fields, nil
}

const (
	// mirrorRestoreEventCommandID identifies synthetic settlement events written
	// by mirror restore. It sits outside ordinary command IDs and is folded into
	// the V2 event digest, so retries recognize prior synthetic settlements
	// cryptographically without colliding with real worker restarts.
	mirrorRestoreEventCommandID     = "mirror:restore"
	mirrorRestoreInterruptedMessage = "the target was lost"
)

// mirrorRestoreUnfinishedCommandMessage words the settlement of a command the
// lost target never finished.
var mirrorRestoreUnfinishedCommandMessage = l10n.Msg("The target was lost before the command finished; it was not replayed")

func prepareMirrorCanonicalWithFields(sessionID string, fields core.SyncWorkerFields, continueInterruptedTurn bool) (MirrorCanonical, error) {
	cut, err := loadMirrorCut(sessionID, &fields)
	if err != nil {
		return MirrorCanonical{}, err
	}
	if cut.projection == nil {
		return MirrorCanonical{}, errors.New("mirror session projection is missing")
	}
	projection := *cut.projection
	generation, cutQueue := cut.generation, cut.queue
	// Everything below decides on this one snapshot, and the settlement events
	// commit as one page, so a retry sees all of them or none. The sweep's
	// interruption of a /clear idles the session, which would hide the
	// running state the restart decision reads.
	prior, settledCommandID, requeued := priorMirrorSettlement(&projection, cut.atFrontier, cut.queue)
	originalFrontier := projection.AppliedEventOrdinal
	var interrupted bool
	var observation core.RelayObservation
	if prior == 0 {
		active := projection.ActiveTurn
		interrupted = active != nil && cut.requeue == nil
		orphaned := false
		for _, item := range projection.Transcript {
			switch body := item.Body.(type) {
			case core.TranscriptBodyAgent:
				orphaned = orphaned || body.Streaming
			case core.TranscriptBodyThought:
				orphaned = orphaned || body.Streaming
			case core.TranscriptBodyTool:
				status, ok := body.Call.RawStatus()
				if !ok {
					status = "pending"
				}
				orphaned = orphaned || ((status == "pending" || status == "in_progress") && len(body.Call.TerminalIDs()) == 0)
			default:
			}
			if orphaned {
				break
			}
		}
		if requeue := cut.requeue; requeue != nil {
			// The prompt still settles the lost target's turn: a host
			// replacement tells it what was lost, and it is not sent twice.
			settledCommandID, requeued = requeue.CommandID, true
			observation = core.RelayObservationPromptRequeued{CommandID: requeue.CommandID, QueuedAtMs: requeue.QueuedAtMs}
		} else if active != nil {
			commandID := active.CommandID
			if active.SteeredInto != nil {
				commandID = *active.SteeredInto
			}
			settledCommandID = commandID
			reason := core.OutcomeReasonWorkerRestarted
			observation = core.RelayObservationCommandInterrupted{
				CommandID:      commandID,
				Command:        core.RelayCommandKindPrompt,
				Message:        mirrorRestoreInterruptedMessage,
				Reason:         &reason,
				ContinuationID: nil,
			}
		} else if _, running := projection.Execution.(core.MaterializedExecutionStateRunning); running || orphaned {
			observation = core.RelayObservationSessionRestarted{}
		}
	}
	// Revision 237 could settle the turn before migration 238 identified
	// open shell and /clear commands. Sweep whatever is still open even
	// on a retry, without interrupting the turn twice.
	var settlements []core.RelayObservation
	for _, command := range cut.unfinished {
		if core.RelayCommandKindSettlesWhenTargetLost(command.Kind) {
			settlements = append(settlements, mirrorControlInterruption(command))
		}
	}
	// Keep the frontier just before the turn settlement on every retry.
	eventID := mirrorRestoreEventCommandID
	if prior != 0 {
		originalFrontier = prior - 1
		eventID = mirrorSweepAfter(settledCommandID)
	} else {
		originalFrontier += uint64(len(settlements))
	}
	// The native session counts as used past the cut when an event after it
	// may have reached the harness. The store owns that ordinal, so a retry
	// reads what the settlement page below committed. A control command
	// accepted at the cut may have reached the native session after it, so
	// its settlement counts even when the projection stood at the cut; a
	// shell command's does not. Where the store counts every event through
	// its frontier (a page committed before revision 239), the frontier this
	// restore computed bounds it, as it did before. A prompt the worker had
	// started at the cut counts too: a live worker claims it and sends it to
	// the harness without journaling the claim, so no event after the cut
	// need show it. A checkpoint-only worker, which can prove its prompt was
	// never sent, captures it as the head of the queue instead.
	harnessTouch := cut.harnessTouch
	if observation != nil {
		settlements = append(settlements, observation)
	}
	if len(settlements) != 0 {
		settled, touch, err := applyMirrorSettlements(sessionID, generation, projection, settlements, observation != nil, eventID)
		if err != nil {
			return MirrorCanonical{}, err
		}
		projection, harnessTouch = settled, touch
	}
	// A late /clear can reach the harness even beyond the prior marker.
	if harnessTouch == prior {
		harnessTouch = min(harnessTouch, originalFrontier)
	}
	evidenceDowngraded := fields.ActivePromptID != nil || harnessTouch > fields.Ordinal
	canonical, err := transcript.CanonicalSessionFromMaterializedOwned(projection)
	if err != nil {
		return MirrorCanonical{}, err
	}
	canonical.AssessmentState = fields.AssessmentState
	if requeued {
		if canonical.AssessmentState, err = withoutRequeuedUser(fields.AssessmentState, settledCommandID); err != nil {
			return MirrorCanonical{}, err
		}
	}
	canonical.NotificationStack = clampMirrorNotificationStack(fields.NotificationStack, originalFrontier)
	if fields.NativeUseEvidence != nil {
		copied := *fields.NativeUseEvidence
		if fields.NativeUseEvidence.OpenedOrdinal != nil {
			opened := *fields.NativeUseEvidence.OpenedOrdinal
			if opened > originalFrontier {
				copied.OpenedOrdinal = nil
				copied.Usage = core.NativeSessionUseUnknown
			} else {
				copied.OpenedOrdinal = &opened
			}
		}
		if evidenceDowngraded {
			copied.Usage = core.NativeSessionUseUnknown
		}
		canonical.NativeUseEvidence = &copied
	}
	if fields.PendingPromptContext != nil {
		text := *fields.PendingPromptContext
		canonical.PendingPromptContext = &text
	}
	// When the mirror carries the worker's own queue captured atomically at S,
	// start the restored worker from S's queue and settle only S's active turn
	// (if any). Mail accepted after S is re-offered from SQLite's outbox via
	// MirrorMailboxSeed{Ordinal: S}. Legacy mirrors written without
	// QueuedPrompts fall back to the projection's queue and settle only the
	// active turn interrupted at F.
	activeToSettle := settledCommandID
	if fields.QueuedPrompts != nil {
		canonical.QueuedPrompts = cutQueue
		activeToSettle = ""
		if fields.ActivePromptID != nil {
			activeToSettle = *fields.ActivePromptID
		}
	}
	droppedWakes := restoreQueue(&canonical.QueuedPrompts, fields.Mailbox.WakePrompts)
	seedMailbox := cloneCanonicalMailbox(fields.Mailbox.Mailbox)
	if fields.QueuedPrompts == nil {
		if activeToSettle != "" && core.IsRestartContinuation(activeToSettle) {
			// A legacy mirror may have captured context under an earlier
			// generation of the active turn before a restart continuation
			// started in (S, F]. Re-key any ancestor generation onto the
			// active continuation so reconciliation carries its claimed mail.
			rekeyMirrorMailboxAncestors(&seedMailbox, activeToSettle)
		} else if activeToSettle == "" && projection.LastTurnOutcome != nil {
			if ordinal, ok := projection.LastTurnOutcome.InterruptionOrdinal(); ok &&
				fields.Ordinal < ordinal && ordinal <= originalFrontier &&
				projection.LastTurnOutcome.CommandID != "" {
				interruptedID := projection.LastTurnOutcome.CommandID
				if continuationID := queuedRestartContinuationID(canonical.QueuedPrompts, interruptedID); continuationID != "" {
					rekeyMirrorMailboxAncestors(&seedMailbox, continuationID)
				} else {
					rekeyMirrorMailboxAncestors(&seedMailbox, interruptedID)
					activeToSettle = interruptedID
				}
			}
		}
	}
	reconcileMirrorMailbox(&seedMailbox, &canonical.PendingPromptContext, canonical.QueuedPrompts, activeToSettle)
	var renames map[string]string
	if fields.QueuedPrompts != nil {
		renames = dedupeMirrorReplayQueuedPrompts(&projection, canonical.QueuedPrompts, &seedMailbox, "")
	}
	// An acknowledgment after capture can retire a hold in the projection
	// even though the captured native session may already contain the steer.
	if fields.Steering != nil {
		attachSteeringHold(&canonical, fields.Steering.Uncertain, renames)
	} else if err := restoreSteeringHold(sessionID, &canonical, fields.Ordinal, nil, renames); err != nil {
		return MirrorCanonical{}, err
	}
	droppedMailboxKeys := []string{}
	if len(droppedWakes) != 0 {
		deliveries, err := store.ProjectedMailboxDeliveries(sessionID)
		if err != nil {
			return MirrorCanonical{}, err
		}
		for _, delivery := range deliveries {
			if delivery.CarrierCommandID == nil {
				continue
			}
			if _, dropped := droppedWakes[*delivery.CarrierCommandID]; !dropped {
				continue
			}
			if _, delivered := seedMailbox.DeliveredEventKeys[delivery.EventKey]; delivered {
				continue
			}
			if slices.ContainsFunc(seedMailbox.PendingEvents, func(event core.MailboxEvent) bool { return event.Key == delivery.EventKey }) {
				continue
			}
			droppedMailboxKeys = append(droppedMailboxKeys, delivery.EventKey)
		}
	}
	canonical.Mailbox = nil
	if !seedMailbox.IsEmpty() {
		cloned := cloneCanonicalMailbox(seedMailbox)
		canonical.Mailbox = &cloned
	}
	// Keep settlement durable and independent of the resume origin. Only the
	// replacement seed gets a continuation, after all mailbox claims have settled.
	var continuationID string
	if continueInterruptedTurn {
		continuationID, err = enqueueHostReplacementContinuation(&projection, &fields, &canonical, settledCommandID)
		if err != nil {
			return MirrorCanonical{}, err
		}
	}
	results := mirrorProjectedResults{LastTurnOutcome: projection.LastTurnOutcome, LastCommandResult: projection.LastCommandResult}
	return MirrorCanonical{
		ContinuationID:         continuationID,
		Results:                results,
		Canonical:              canonical,
		SettledInterruptedTurn: interrupted,
		EvidenceDowngraded:     evidenceDowngraded,
		SeedMailbox:            seedMailbox,
		DroppedMailboxKeys:     droppedMailboxKeys,
	}, nil
}

// applyMirrorSettlements appends the synthetic settlement events to the stored
// projection as one page and returns the projection they leave and the
// ordinal of the last event that may have reached the harness. The page
// commits whole or not at all, and the last event, which priorMirrorSettlement
// recognizes, is committed with the events before it. Each event advances the
// projected steering state, as the live projector does, so the steering row
// stays at the frontier; the page records no resolved title.
//
// settlesLostTurn says the last event settles the lost target's turn or
// control plane. That event reports only that the target is gone, so it does
// not count as reaching the harness: the restore settles or continues the
// turn from the cut, which is what the native session holds.
func applyMirrorSettlements(sessionID string, generation uint64, projection core.MaterializedSession, observations []core.RelayObservation, settlesLostTurn bool, eventID string) (core.MaterializedSession, uint64, error) {
	recordedAtMs := time.Now().UnixMilli()
	if projection.LastActivityAtMs != nil {
		recordedAtMs = max(recordedAtMs, *projection.LastActivityAtMs)
	} else {
		recordedAtMs = max(recordedAtMs, 0)
	}
	index := transcript.NewProjectionIndex(&projection)
	type preparedEvent struct {
		event    core.RelayEvent
		previous string
		mutation core.MaterializedSessionMutation
	}
	prepared := make([]preparedEvent, 0, len(observations))
	for position, observation := range observations {
		event, err := mirrorSettlementEvent(eventID, projection.AppliedEventOrdinal+1, recordedAtMs, observation)
		if err != nil {
			return core.MaterializedSession{}, 0, err
		}
		projected, err := transcript.ProjectRelayEventIndexed(&projection, index, &event)
		if err != nil {
			return core.MaterializedSession{}, 0, err
		}
		if settlesLostTurn && position == len(observations)-1 {
			projected.Mutation.OutsideHarness = true
		}
		prepared = append(prepared, preparedEvent{event, projection.AppliedEventDigest, projected.Mutation})
		if err := transcript.ApplyCommittedProjectionEventIndexed(&projection, index, &event, projected.Mutation); err != nil {
			return core.MaterializedSession{}, 0, err
		}
	}
	touch, err := store.ApplyProjectionPage(sessionID, generation, func(page *store.ProjectionPage) (uint64, error) {
		for _, next := range prepared {
			mutation := next.mutation
			outcome, err := page.Apply(next.event.Ordinal, next.previous, next.event.Digest, &mutation)
			if err != nil {
				return 0, err
			}
			if outcome != core.ProjectionApplyOutcomeApplied {
				return 0, errors.New("projection changed while settling mirror restore")
			}
		}
		return page.HarnessTouchOrdinal(), nil
	})
	return projection, touch, err
}

func mirrorSettlementEvent(commandID string, ordinal uint64, recordedAtMs int64, observation core.RelayObservation) (core.RelayEvent, error) {
	event := core.RelayEvent{
		Format:       core.RelayEventFormatV2,
		Ordinal:      ordinal,
		RecordedAtMs: recordedAtMs,
		CommandID:    &commandID,
		Observation:  observation,
	}
	digest, err := core.RelayEventDigest(&event)
	if err != nil {
		return core.RelayEvent{}, err
	}
	event.Digest = digest
	return event, nil
}

func mirrorControlInterruption(command store.CutCommand) core.RelayObservationCommandInterrupted {
	reason := core.OutcomeReasonWorkerRestarted
	words := mirrorRestoreUnfinishedCommandMessage
	return core.RelayObservationCommandInterrupted{
		CommandID: command.CommandID, Command: command.Kind, Message: words.English(), Reason: &reason, Words: &words,
	}
}

// The envelope of a late sweep binds its digest to the earlier settlement.
// The observation still names the actual control command.
func mirrorSweepAfter(settledID string) string {
	return mirrorRestoreEventCommandID + ":after:" + settledID
}

// priorMirrorSettlement finds the settlement an earlier attempt at this
// restore committed: its ordinal, the command it settled, and whether it
// returned that prompt to the queue.
func priorMirrorSettlement(projection *core.MaterializedSession, atFrontier []store.CutCommand, cutQueue []core.CanonicalQueuedPrompt) (uint64, string, bool) {
	tip := projection.AppliedEventOrdinal
	if tip == 0 || projection.LastActivityAtMs == nil {
		return 0, "", false
	}
	matches := func(id string, observation core.RelayObservation) bool {
		candidate, err := mirrorSettlementEvent(id, tip, *projection.LastActivityAtMs, observation)
		return err == nil && candidate.Digest == projection.AppliedEventDigest
	}
	turn := projection.LastTurnOutcome
	if turn != nil && turn.CompletedOrdinal == tip {
		reason := core.OutcomeReasonWorkerRestarted
		if matches(mirrorRestoreEventCommandID, core.RelayObservationCommandInterrupted{
			CommandID: turn.CommandID, Command: core.RelayCommandKindPrompt, Message: mirrorRestoreInterruptedMessage, Reason: &reason,
		}) {
			return tip, turn.CommandID, false
		}
	}
	if matches(mirrorRestoreEventCommandID, core.RelayObservationSessionRestarted{}) {
		return tip, "", false
	}
	if len(cutQueue) != 0 && matches(mirrorRestoreEventCommandID, core.RelayObservationPromptRequeued{
		CommandID: cutQueue[0].CommandID, QueuedAtMs: cutQueue[0].QueuedAtMs,
	}) {
		return tip, cutQueue[0].CommandID, true
	}
	for _, command := range atFrontier {
		if !core.RelayCommandKindSettlesWhenTargetLost(command.Kind) {
			continue
		}
		control := mirrorControlInterruption(command)
		if turn != nil && matches(mirrorSweepAfter(turn.CommandID), control) {
			return turn.CompletedOrdinal, turn.CommandID, false
		}
		if matches(mirrorSweepAfter(""), control) {
			for _, item := range slices.Backward(projection.Transcript) {
				if strings.HasPrefix(item.StableID, core.SessionRestartItemPrefix) {
					return item.Position, "", false
				}
			}
		}
	}
	return 0, "", false
}

// withoutRequeuedUser is the captured assessment state without the user entry
// that a requeued prompt's first start recorded, so its start after restore
// records it once. Every capture taken while the prompt was started holds it.
func withoutRequeuedUser(state json.RawMessage, commandID string) (json.RawMessage, error) {
	if len(state) == 0 || string(state) == "null" {
		return state, nil
	}
	decoded, err := core.CheckpointDecode(state)
	if err != nil {
		return nil, err
	}
	if decoded.Context == nil {
		return state, nil
	}
	context := decoded.Context.WithoutUser(commandID)
	if len(context.Messages) == len(decoded.Context.Messages) {
		return state, nil
	}
	decoded.Context = context
	return core.SerdeJSON(decoded)
}

func cloneCanonicalQueuedPrompts(prompts []core.CanonicalQueuedPrompt) []core.CanonicalQueuedPrompt {
	cloned := make([]core.CanonicalQueuedPrompt, len(prompts))
	for i := range prompts {
		cloned[i] = prompts[i]
		cloned[i].Content = slices.Clone(prompts[i].Content)
	}
	return cloned
}

func clampMirrorNotificationStack(stack *core.NotificationStack, frontier uint64) *core.NotificationStack {
	if stack == nil {
		return nil
	}
	cloned := *stack
	cloned.Entries = slices.Clone(stack.Entries)
	if cloned.Revision > frontier {
		cloned.Revision = frontier
	}
	cloned.Entries = slices.DeleteFunc(cloned.Entries, func(entry core.NotificationStackEntry) bool {
		return entry.CompletedOrdinal > frontier
	})
	return &cloned
}

func cloneCanonicalMailbox(mailbox core.CanonicalMailbox) core.CanonicalMailbox {
	cloned := core.CanonicalMailbox{
		ScheduledWakes:       core.DeepClone(mailbox.ScheduledWakes),
		PendingEvents:        slices.Clone(mailbox.PendingEvents),
		DeliveredEventKeys:   maps.Clone(mailbox.DeliveredEventKeys),
		ReleasedFinishedKeys: slices.Clone(mailbox.ReleasedFinishedKeys),
		FinishedKeyPins:      maps.Clone(mailbox.FinishedKeyPins),
		PromptContexts:       maps.Clone(mailbox.PromptContexts),
		QuotaInput: core.CanonicalQuotaInput{
			Pending:              slices.Clone(mailbox.QuotaInput.Pending),
			FrozenPromptContexts: maps.Clone(mailbox.QuotaInput.FrozenPromptContexts),
		},
	}
	if len(mailbox.QuotaInput.Claimed) > 0 {
		cloned.QuotaInput.Claimed = make(map[string][]json.RawMessage, len(mailbox.QuotaInput.Claimed))
		for id, blocks := range mailbox.QuotaInput.Claimed {
			cloned.QuotaInput.Claimed[id] = slices.Clone(blocks)
		}
	}
	if len(mailbox.QuotaInput.Steered) > 0 {
		cloned.QuotaInput.Steered = make(map[string][]json.RawMessage, len(mailbox.QuotaInput.Steered))
		for id, blocks := range mailbox.QuotaInput.Steered {
			cloned.QuotaInput.Steered[id] = slices.Clone(blocks)
		}
	}
	return cloned
}

// reconcileMirrorMailbox aligns per-command mailbox maps with the restored
// prompt queue. For the active turn interrupted by restore (activeCommandID,
// if any and not queued), Claimed and Steered blocks move to the front of
// QuotaInput.Pending, and PromptContexts followed by FrozenPromptContexts
// (matching worker hidden-context order) prepend to PendingPromptContext so
// claimed mailbox events whose keys are already in DeliveredEventKeys are not
// silently lost. Every remaining non-queued key is then pruned so canonical
// validation and the restored relay seed hold per-command entries only for
// queued prompts and never replay completed turns.
func reconcileMirrorMailbox(mailbox *core.CanonicalMailbox, pendingContext **string, queuedPrompts []core.CanonicalQueuedPrompt, activeCommandID string) {
	queued := make(map[string]struct{}, len(queuedPrompts))
	for i := range queuedPrompts {
		if queuedPrompts[i].Kind.IsPrompt() {
			queued[queuedPrompts[i].CommandID] = struct{}{}
		}
	}
	if activeCommandID != "" {
		if _, stillQueued := queued[activeCommandID]; !stillQueued {
			var retained []json.RawMessage
			retained = append(retained, mailbox.QuotaInput.Claimed[activeCommandID]...)
			retained = append(retained, mailbox.QuotaInput.Steered[activeCommandID]...)
			if len(retained) > 0 {
				mailbox.QuotaInput.Pending = append(retained, mailbox.QuotaInput.Pending...)
			}
			// Prepend FrozenPromptContexts first, then PromptContexts, so the
			// resulting order is [PromptContexts, FrozenPromptContexts, existing].
			if frozen, ok := mailbox.QuotaInput.FrozenPromptContexts[activeCommandID]; ok {
				prependRestoreContext(pendingContext, frozen)
			}
			if mailContext, ok := mailbox.PromptContexts[activeCommandID]; ok {
				prependRestoreContext(pendingContext, mailContext)
			}
		}
	}
	pruneStringMap := func(values *map[string]string) {
		for commandID := range *values {
			if _, ok := queued[commandID]; !ok {
				delete(*values, commandID)
			}
		}
		if len(*values) == 0 {
			*values = nil
		}
	}
	pruneBlockMap := func(values *map[string][]json.RawMessage) {
		for commandID := range *values {
			if _, ok := queued[commandID]; !ok {
				delete(*values, commandID)
			}
		}
		if len(*values) == 0 {
			*values = nil
		}
	}
	pruneStringMap(&mailbox.PromptContexts)
	pruneStringMap(&mailbox.QuotaInput.FrozenPromptContexts)
	pruneBlockMap(&mailbox.QuotaInput.Claimed)
	pruneBlockMap(&mailbox.QuotaInput.Steered)
}

// dedupeMirrorReplayQueuedPrompts gives any queued prompt restored from S whose
// command ID already appears in SQLite's monotonic transcript through F a
// deterministic, collision-free command ID so replaying it on the restored
// worker never collides with immutable transcript item identity fields in
// upsertTranscriptItem. Per-command mailbox entries move with the renamed ID.
// requeued is a prompt the restore returns to the queue, removing its start,
// so it keeps its ID.
func dedupeMirrorReplayQueuedPrompts(projection *core.MaterializedSession, queuedPrompts []core.CanonicalQueuedPrompt, mailbox *core.CanonicalMailbox, requeued string) map[string]string {
	if len(queuedPrompts) == 0 || projection == nil {
		return nil
	}
	used := projectionUsedCommandIDs(projection)
	delete(used, requeued)
	if len(used) == 0 {
		return nil
	}
	reserved := maps.Clone(used)
	for i := range queuedPrompts {
		reserved[queuedPrompts[i].CommandID] = struct{}{}
	}
	renames := map[string]string{}
	for i := range queuedPrompts {
		if !queuedPrompts[i].Kind.IsPrompt() {
			continue
		}
		oldID := queuedPrompts[i].CommandID
		if _, collides := used[oldID]; !collides {
			continue
		}
		newID := mintMirrorReplayCommandID(oldID, reserved)
		queuedPrompts[i].CommandID = newID
		renames[oldID] = newID
	}
	rekeyMirrorMailboxCommands(mailbox, renames)
	return renames
}

func projectionUsedCommandIDs(projection *core.MaterializedSession) map[string]struct{} {
	used := map[string]struct{}{}
	prefixes := []string{
		"user:",
		core.HarnessTurnItemPrefix,
		core.ContextBoundaryPrefix,
		core.ClearContextQueuedItemPrefix,
		core.UserShellItemPrefix,
		core.TurnInterruptedItemPrefix,
		core.WorkInterruptedItemPrefix,
	}
	for _, item := range projection.Transcript {
		for _, prefix := range prefixes {
			if id, ok := strings.CutPrefix(item.StableID, prefix); ok && id != "" {
				used[id] = struct{}{}
				break
			}
		}
	}
	if projection.ActiveTurn != nil {
		if projection.ActiveTurn.CommandID != "" {
			used[projection.ActiveTurn.CommandID] = struct{}{}
		}
		if projection.ActiveTurn.SteeredInto != nil && *projection.ActiveTurn.SteeredInto != "" {
			used[*projection.ActiveTurn.SteeredInto] = struct{}{}
		}
	}
	if projection.LastTurnOutcome != nil && projection.LastTurnOutcome.CommandID != "" {
		used[projection.LastTurnOutcome.CommandID] = struct{}{}
	}
	return used
}

func mintMirrorReplayCommandID(oldID string, reserved map[string]struct{}) string {
	candidate := oldID
	for {
		if core.IsRestartContinuation(oldID) {
			candidate = core.RestartContinuationID(candidate)
		} else {
			candidate = core.MirrorReplayCommandID(candidate)
		}
		_, taken := reserved[candidate]
		_, restartTaken := reserved[core.RestartContinuationID(candidate)]
		if !taken && !restartTaken {
			reserved[candidate] = struct{}{}
			return candidate
		}
	}
}

func isMirrorReplayAlias(candidate, original string) bool {
	if candidate == original {
		return true
	}
	if core.IsRestartContinuation(original) {
		return core.IsRestartContinuation(candidate) && core.CarriedCommand(candidate) == core.CarriedCommand(original)
	}
	return core.IsMirrorReplayCommand(candidate) && core.CarriedCommand(candidate) == core.CarriedCommand(original)
}

// selectConfirmedMirrorQueue is the queue a Move admits once the destination
// owns the session: the commands the person confirmed, in order and under
// their confirmed IDs, with their content from the cut's queue. It reads no
// projection, because the destination's commands change it. Move checked
// before taking ownership that the restored queue equals the confirmation,
// so a captured configuration change the confirmation omits had settled and
// is skipped; any other difference is an error, never a new command ID.
func selectConfirmedMirrorQueue(confirmed []core.MaterializedQueuedPrompt, queued []core.CanonicalQueuedPrompt, mailbox *core.CanonicalMailbox) ([]core.CanonicalQueuedPrompt, error) {
	selected := make([]core.CanonicalQueuedPrompt, 0, len(confirmed))
	renames := map[string]string{}
	seen := make(map[string]struct{}, len(confirmed))
	next := 0
	for _, captured := range queued {
		isConfig := !captured.Kind.IsPrompt()
		matches := false
		if next < len(confirmed) {
			confirmedID := confirmed[next].CommandID
			confirmedConfig := !core.CanonicalQueueKind(confirmed[next].Kind).IsPrompt()
			if isConfig {
				matches = confirmedConfig && confirmedID == captured.CommandID
			} else {
				matches = !confirmedConfig && core.ValidCommandID(confirmedID) && isMirrorReplayAlias(confirmedID, captured.CommandID)
			}
		}
		if !matches {
			if isConfig {
				continue
			}
			return nil, fmt.Errorf("queued command %s is missing from the confirmed Move queue", captured.CommandID)
		}
		confirmedID := confirmed[next].CommandID
		if _, duplicate := seen[confirmedID]; duplicate {
			return nil, fmt.Errorf("confirmed Move queue lists command %s twice", confirmedID)
		}
		seen[confirmedID] = struct{}{}
		if confirmedID != captured.CommandID {
			renames[captured.CommandID] = confirmedID
			captured.CommandID = confirmedID
		}
		selected = append(selected, captured)
		next++
	}
	if next < len(confirmed) {
		return nil, fmt.Errorf("confirmed command %s is missing from the captured Move queue", confirmed[next].CommandID)
	}
	rekeyMirrorMailboxCommands(mailbox, renames)
	return selected, nil
}

func queuedRestartContinuationID(queued []core.CanonicalQueuedPrompt, commandID string) string {
	root := core.CarriedCommand(commandID)
	for i := range queued {
		if !queued[i].Kind.IsPrompt() {
			continue
		}
		if queued[i].CommandID != commandID && core.CarriedCommand(queued[i].CommandID) == root {
			return queued[i].CommandID
		}
	}
	return ""
}

func rekeyMirrorMailboxAncestors(mailbox *core.CanonicalMailbox, targetID string) {
	if mailbox == nil || targetID == "" {
		return
	}
	root := core.CarriedCommand(targetID)
	rekeyStrings := func(values *map[string]string) {
		if len(*values) == 0 {
			return
		}
		if _, exists := (*values)[targetID]; exists {
			return
		}
		for id, value := range *values {
			if id != targetID && core.CarriedCommand(id) == root {
				(*values)[targetID] = value
				delete(*values, id)
				return
			}
		}
	}
	rekeyBlocks := func(values *map[string][]json.RawMessage) {
		if len(*values) == 0 {
			return
		}
		if _, exists := (*values)[targetID]; exists {
			return
		}
		for id, value := range *values {
			if id != targetID && core.CarriedCommand(id) == root {
				(*values)[targetID] = value
				delete(*values, id)
				return
			}
		}
	}
	rekeyStrings(&mailbox.PromptContexts)
	rekeyStrings(&mailbox.QuotaInput.FrozenPromptContexts)
	rekeyBlocks(&mailbox.QuotaInput.Claimed)
	rekeyBlocks(&mailbox.QuotaInput.Steered)
}

func rekeyMirrorMailboxCommands(mailbox *core.CanonicalMailbox, renames map[string]string) {
	if mailbox == nil || len(renames) == 0 {
		return
	}
	rekeyStrings := func(values *map[string]string) {
		if len(*values) == 0 {
			return
		}
		updated := make(map[string]string, len(*values))
		for id, value := range *values {
			if next, ok := renames[id]; ok {
				updated[next] = value
			} else {
				updated[id] = value
			}
		}
		*values = updated
	}
	rekeyBlocks := func(values *map[string][]json.RawMessage) {
		if len(*values) == 0 {
			return
		}
		updated := make(map[string][]json.RawMessage, len(*values))
		for id, value := range *values {
			if next, ok := renames[id]; ok {
				updated[next] = value
			} else {
				updated[id] = value
			}
		}
		*values = updated
	}
	rekeyStrings(&mailbox.PromptContexts)
	rekeyStrings(&mailbox.QuotaInput.FrozenPromptContexts)
	rekeyBlocks(&mailbox.QuotaInput.Claimed)
	rekeyBlocks(&mailbox.QuotaInput.Steered)
}

func restartNoteBlock() (json.RawMessage, error) {
	return json.Marshal(acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: core.RestartRecoveryNote}})
}

func prependRestoreContext(pendingContext **string, text string) {
	var pending *core.PendingPromptContext
	if *pendingContext != nil {
		pending = &core.PendingPromptContext{Text: **pendingContext}
	}
	core.PrependPendingPromptContext(&pending, text)
	if pending != nil {
		combined := pending.Text
		*pendingContext = &combined
	}
}

const hostReplacementRecoveryContext = "Your previous EC2 Spot host was terminated. This session was restored from its live checkpoint on a replacement host. State outside the checkpoint, including /tmp, running processes and uncheckpointed edits, was lost. Verify the workspace and command results before repeating commands with external side effects."

// enqueueHostReplacementContinuation attaches the Spot host-replacement notice
// once and prepends a restart-continuation prompt when the interrupted turn was
// already in flight at the mirror cut (or on a legacy mirror without a cut
// queue). It never rewrites existing queued prompts or reconstructs prompts
// accepted after the cut.
func enqueueHostReplacementContinuation(projection *core.MaterializedSession, fields *core.SyncWorkerFields, canonical *core.CanonicalSessionSnapshot, settledID string) (string, error) {
	if settledID == "" || core.IsParkQuestion(settledID) {
		return "", nil
	}
	if canonical.PendingPromptContext == nil || !strings.Contains(*canonical.PendingPromptContext, hostReplacementRecoveryContext) {
		prependRestoreContext(&canonical.PendingPromptContext, hostReplacementRecoveryContext)
	}
	root := core.CarriedCommand(settledID)
	for _, q := range canonical.QueuedPrompts {
		if q.Kind.IsPrompt() && core.CarriedCommand(q.CommandID) == root {
			return "", nil
		}
	}
	inFlightAtCut := fields.QueuedPrompts == nil || (fields.ActivePromptID != nil && core.CarriedCommand(*fields.ActivePromptID) == root)
	if !inFlightAtCut {
		return "", nil
	}

	reserved := projectionUsedCommandIDs(projection)
	for _, q := range canonical.QueuedPrompts {
		reserved[q.CommandID] = struct{}{}
	}
	id := core.RestartContinuationID(settledID)
	for {
		if _, taken := reserved[id]; !taken {
			break
		}
		id = core.RestartContinuationID(id)
	}
	if !core.ValidCommandID(id) {
		return "", nil
	}
	// Emit RestartRecoveryNote directly so PendingPromptContext always attaches,
	// interrupted slash commands do not re-execute blindly without checking
	// prior effects, and mailbox wakes without a user row stay valid.
	note, err := restartNoteBlock()
	if err != nil {
		return "", err
	}
	queued := core.CanonicalQueuedPrompt{
		CommandID: id,
		Kind:      core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt},
		Content:   []json.RawMessage{note},
	}
	if projection.LastActivityAtMs != nil {
		queued.QueuedAtMs = *projection.LastActivityAtMs
	}
	canonical.QueuedPrompts = slices.Insert(canonical.QueuedPrompts, 0, queued)
	return id, nil
}
