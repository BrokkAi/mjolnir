// Port of mj-controller/src/controller/resume/mirror_canonical.rs.

// Construct a restore seed from the durable projection and a mirror cut.

package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

type MirrorCanonical struct {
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

// Legacy mirrors kept wake payloads separately at the mirror cut. A wake
// may already have left the queue by the projection frontier. Use the same
// evidence when deciding whether a later wake lost its payload.
func appendLegacyQueuedWakes(sessionID string, projection *core.MaterializedSession, activeToSettle, settledCommandID string,
	queued *[]core.CanonicalQueuedPrompt, wakePrompts map[string][]json.RawMessage,
) (func(string) bool, error) {
	consumed, err := store.TerminalOrDiscardedCommandIDs(sessionID)
	if err != nil {
		return nil, err
	}
	completedTurns, err := store.CompletedTurnCommandIDs(sessionID)
	if err != nil {
		return nil, err
	}
	maps.Copy(consumed, completedTurns)
	if projection != nil {
		for _, item := range projection.Transcript {
			if id, ok := strings.CutPrefix(item.StableID, core.HarnessTurnItemPrefix); ok {
				consumed[id] = struct{}{}
			}
		}
		if outcome := projection.LastTurnOutcome; outcome != nil {
			consumed[outcome.CommandID] = struct{}{}
		}
	}
	wakeStillQueued := func(id string) bool {
		if id == activeToSettle || id == settledCommandID {
			return false
		}
		if projection != nil && projection.ActiveTurn != nil && projection.ActiveTurn.BelongsTo(id) {
			return false
		}
		_, used := consumed[id]
		return !used
	}
	for _, id := range slices.Sorted(maps.Keys(wakePrompts)) {
		blocks := wakePrompts[id]
		if len(blocks) == 0 || !wakeStillQueued(id) || slices.ContainsFunc(*queued, func(p core.CanonicalQueuedPrompt) bool {
			return p.CommandID == id
		}) {
			continue
		}
		*queued = append(*queued, core.CanonicalQueuedPrompt{CommandID: id, Content: slices.Clone(blocks)})
	}
	return wakeStillQueued, nil
}

func readMirrorWorkerFields(sessionDir string, manifest *checkpoint.Manifest) (core.SyncWorkerFields, error) {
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
	reader, err := checkpoint.OpenPublishedFile(sessionDir, file)
	if err != nil {
		return core.SyncWorkerFields{}, err
	}
	defer reader.Close()
	var fields core.SyncWorkerFields
	data, err := io.ReadAll(reader)
	if err == nil {
		err = json.Unmarshal(data, &fields)
	}
	if err != nil {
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

func prepareMirrorCanonicalWithFields(sessionID string, fields core.SyncWorkerFields) (MirrorCanonical, error) {
	loaded, generation, err := store.LoadMaterializedSessionWithGeneration(sessionID)
	if err != nil {
		return MirrorCanonical{}, err
	}
	if loaded == nil {
		return MirrorCanonical{}, errors.New("mirror session projection is missing")
	}
	projection := *loaded
	priorSettled, settledCommandID := priorMirrorSettlement(&projection)
	originalFrontier := projection.AppliedEventOrdinal
	var interrupted bool
	var observation core.RelayObservation
	if priorSettled {
		if originalFrontier > 0 {
			originalFrontier--
		}
	} else {
		active := projection.ActiveTurn
		interrupted = active != nil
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
		if active != nil {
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
	evidenceDowngraded := originalFrontier > fields.Ordinal
	if observation != nil {
		recordedAtMs := time.Now().UnixMilli()
		if projection.LastActivityAtMs != nil {
			recordedAtMs = max(recordedAtMs, *projection.LastActivityAtMs)
		} else {
			recordedAtMs = max(recordedAtMs, 0)
		}
		event, err := mirrorSettlementEvent(projection.AppliedEventOrdinal+1, recordedAtMs, observation)
		if err != nil {
			return MirrorCanonical{}, err
		}
		projected, err := transcript.ProjectRelayEvent(&projection, &event)
		if err != nil {
			return MirrorCanonical{}, err
		}
		outcome, err := store.ApplyProjectionEvent(sessionID, generation, event.Ordinal, projection.AppliedEventDigest, event.Digest, &projected.Mutation)
		if err != nil {
			return MirrorCanonical{}, err
		}
		if outcome != core.ProjectionApplyOutcomeApplied {
			return MirrorCanonical{}, errors.New("projection changed while settling mirror restore")
		}
		if err := transcript.ApplyCommittedProjectionEvent(&projection, &event, projected.Mutation); err != nil {
			return MirrorCanonical{}, err
		}
	}
	canonical, err := transcript.CanonicalSessionFromMaterializedOwned(projection)
	if err != nil {
		return MirrorCanonical{}, err
	}
	canonical.AssessmentState = fields.AssessmentState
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
		canonical.QueuedPrompts = cloneCanonicalQueuedPrompts(*fields.QueuedPrompts)
		activeToSettle = ""
		if fields.ActivePromptID != nil {
			activeToSettle = *fields.ActivePromptID
		}
	}
	droppedWakes := restoreQueue(&canonical.QueuedPrompts, fields.Mailbox.WakePrompts)
	seedMailbox := cloneCanonicalMailbox(fields.Mailbox.Mailbox)
	var wakeStillQueued func(string) bool
	if fields.QueuedPrompts == nil {
		wakeStillQueued, err = appendLegacyQueuedWakes(sessionID, &projection, activeToSettle, settledCommandID,
			&canonical.QueuedPrompts, fields.Mailbox.WakePrompts)
		if err != nil {
			return MirrorCanonical{}, err
		}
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
	if fields.QueuedPrompts != nil {
		dedupeMirrorReplayQueuedPrompts(&projection, canonical.QueuedPrompts, &seedMailbox)
	}
	droppedMailboxKeys := []string{}
	if fields.QueuedPrompts == nil || len(droppedWakes) != 0 {
		deliveries, err := store.ProjectedMailboxDeliveries(sessionID)
		if err != nil {
			return MirrorCanonical{}, err
		}
		queued := make(map[string]bool, len(canonical.QueuedPrompts))
		for _, prompt := range canonical.QueuedPrompts {
			queued[core.CarriedCommand(prompt.CommandID)] = true
		}
		seen := make(map[string]bool, len(seedMailbox.PendingEvents))
		for _, event := range seedMailbox.PendingEvents {
			seen[event.Key] = true
		}
		for _, delivery := range deliveries {
			if delivery.DeliveryPath == nil || *delivery.DeliveryPath != core.ProjectedMailboxPathWake || delivery.CarrierCommandID == nil {
				continue
			}
			carrier := *delivery.CarrierCommandID
			// A wake accepted after a legacy mirror's cut has no payload
			// in that mirror and no queue entry in the projection.
			_, dropped := droppedWakes[carrier]
			late := fields.QueuedPrompts == nil && delivery.AcceptedOrdinal != nil && *delivery.AcceptedOrdinal > fields.Ordinal && wakeStillQueued(carrier)
			if queued[carrier] || (!dropped && !late) {
				continue
			}
			if _, delivered := seedMailbox.DeliveredEventKeys[delivery.EventKey]; delivered || seen[delivery.EventKey] {
				continue
			}
			seen[delivery.EventKey] = true
			droppedMailboxKeys = append(droppedMailboxKeys, delivery.EventKey)
		}
	}
	canonical.Mailbox = nil
	if !seedMailbox.IsEmpty() {
		cloned := cloneCanonicalMailbox(seedMailbox)
		canonical.Mailbox = &cloned
	}
	return MirrorCanonical{
		Canonical:              canonical,
		SettledInterruptedTurn: interrupted,
		EvidenceDowngraded:     evidenceDowngraded,
		SeedMailbox:            seedMailbox,
		DroppedMailboxKeys:     droppedMailboxKeys,
	}, nil
}

func mirrorSettlementEvent(ordinal uint64, recordedAtMs int64, observation core.RelayObservation) (core.RelayEvent, error) {
	commandID := mirrorRestoreEventCommandID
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

func priorMirrorSettlement(projection *core.MaterializedSession) (bool, string) {
	if projection.AppliedEventOrdinal == 0 || projection.LastActivityAtMs == nil {
		return false, ""
	}
	recordedAtMs := *projection.LastActivityAtMs
	if projection.LastTurnOutcome != nil && projection.LastTurnOutcome.CompletedOrdinal == projection.AppliedEventOrdinal {
		reason := core.OutcomeReasonWorkerRestarted
		candidate, err := mirrorSettlementEvent(
			projection.AppliedEventOrdinal,
			recordedAtMs,
			core.RelayObservationCommandInterrupted{
				CommandID:      projection.LastTurnOutcome.CommandID,
				Command:        core.RelayCommandKindPrompt,
				Message:        mirrorRestoreInterruptedMessage,
				Reason:         &reason,
				ContinuationID: nil,
			},
		)
		if err == nil && candidate.Digest == projection.AppliedEventDigest {
			return true, projection.LastTurnOutcome.CommandID
		}
	}
	candidate, err := mirrorSettlementEvent(
		projection.AppliedEventOrdinal,
		recordedAtMs,
		core.RelayObservationSessionRestarted{},
	)
	return err == nil && candidate.Digest == projection.AppliedEventDigest, ""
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
		if queuedPrompts[i].Kind.Kind != core.CanonicalQueuedCommandKindSetConfig {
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
			prependContext := func(text string) {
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
			if frozen, ok := mailbox.QuotaInput.FrozenPromptContexts[activeCommandID]; ok {
				prependContext(frozen)
			}
			if mailContext, ok := mailbox.PromptContexts[activeCommandID]; ok {
				prependContext(mailContext)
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
func dedupeMirrorReplayQueuedPrompts(projection *core.MaterializedSession, queuedPrompts []core.CanonicalQueuedPrompt, mailbox *core.CanonicalMailbox) {
	if len(queuedPrompts) == 0 || projection == nil {
		return
	}
	used := projectionUsedCommandIDs(projection)
	if len(used) == 0 {
		return
	}
	reserved := maps.Clone(used)
	for i := range queuedPrompts {
		reserved[queuedPrompts[i].CommandID] = struct{}{}
	}
	renames := map[string]string{}
	for i := range queuedPrompts {
		if queuedPrompts[i].Kind.Kind == core.CanonicalQueuedCommandKindSetConfig {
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

func adoptConfirmedMirrorReplayIDs(accepted *core.MovePreparation, queued []core.CanonicalQueuedPrompt, mailbox *core.CanonicalMailbox) bool {
	if accepted == nil || len(accepted.QueuedCommands) != len(queued) {
		return false
	}
	seen := make(map[string]struct{}, len(queued))
	for i := range queued {
		acceptedID := accepted.QueuedCommands[i].CommandID
		if acceptedID == "" {
			return false
		}
		if queued[i].Kind.Kind == core.CanonicalQueuedCommandKindSetConfig {
			if acceptedID != queued[i].CommandID {
				return false
			}
		} else if !core.ValidCommandID(acceptedID) || !isMirrorReplayAlias(acceptedID, queued[i].CommandID) {
			return false
		}
		if _, duplicate := seen[acceptedID]; duplicate {
			return false
		}
		seen[acceptedID] = struct{}{}
	}
	renames := map[string]string{}
	for i := range queued {
		oldID := queued[i].CommandID
		acceptedID := accepted.QueuedCommands[i].CommandID
		if oldID != acceptedID {
			queued[i].CommandID = acceptedID
			renames[oldID] = acceptedID
		}
	}
	rekeyMirrorMailboxCommands(mailbox, renames)
	return true
}

func queuedRestartContinuationID(queued []core.CanonicalQueuedPrompt, commandID string) string {
	root := core.CarriedCommand(commandID)
	for i := range queued {
		if queued[i].Kind.Kind == core.CanonicalQueuedCommandKindSetConfig {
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
