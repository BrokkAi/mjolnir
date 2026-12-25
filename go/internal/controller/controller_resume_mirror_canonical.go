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

	acpschema "github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

type MirrorCanonical struct {
	ContinuationID         string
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

func prepareMirrorCanonicalWithFields(sessionID string, fields core.SyncWorkerFields, continueInterruptedTurn bool) (MirrorCanonical, error) {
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
	if fields.QueuedPrompts != nil {
		dedupeMirrorReplayQueuedPrompts(&projection, canonical.QueuedPrompts, &seedMailbox)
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
	return MirrorCanonical{
		ContinuationID:         continuationID,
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
			if frozen, ok := mailbox.QuotaInput.FrozenPromptContexts[activeCommandID]; ok {
				prependMirrorContext(pendingContext, frozen)
			}
			if mailContext, ok := mailbox.PromptContexts[activeCommandID]; ok {
				prependMirrorContext(pendingContext, mailContext)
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

func prependMirrorContext(pendingContext **string, text string) {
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

const (
	hostReplacementRecoveryContext          = "Your previous EC2 Spot host was terminated. This session was restored from its live checkpoint on a replacement host. State outside the checkpoint, including /tmp, running processes and uncheckpointed edits, was lost. Verify the workspace and command results before repeating commands with external side effects."
	missingPostCheckpointAttachmentsContext = "Attachments from the interrupted prompt were not captured in the live checkpoint and are unavailable; ask the user to re-attach them if needed."
)

func enqueueHostReplacementContinuation(projection *core.MaterializedSession, fields *core.SyncWorkerFields, canonical *core.CanonicalSessionSnapshot, settledID string) (string, error) {
	if settledID == "" || core.IsParkQuestion(settledID) {
		return "", nil
	}
	attachRecoveryContext := func() {
		if canonical.PendingPromptContext == nil || !strings.Contains(*canonical.PendingPromptContext, hostReplacementRecoveryContext) {
			prependMirrorContext(&canonical.PendingPromptContext, hostReplacementRecoveryContext)
		}
	}
	root := core.CarriedCommand(settledID)
	for _, q := range canonical.QueuedPrompts {
		if q.Kind.Kind != core.CanonicalQueuedCommandKindSetConfig && core.CarriedCommand(q.CommandID) == root {
			// The prompt captured in the mirror queue will replay; still warn
			// the agent that the host was replaced after that capture.
			attachRecoveryContext()
			return "", nil
		}
	}
	useRestart := fields.QueuedPrompts == nil || (fields.ActivePromptID != nil && core.CarriedCommand(*fields.ActivePromptID) == root)
	if !useRestart && core.CarriesMailboxWake(settledID) {
		// Post-checkpoint wakes are already re-offered via pending mail or
		// outbox replay; carry the host-replacement warning into that wake.
		attachRecoveryContext()
		return "", nil
	}

	reserved := projectionUsedCommandIDs(projection)
	for _, q := range canonical.QueuedPrompts {
		reserved[q.CommandID] = struct{}{}
	}
	var id string
	if useRestart {
		id = core.RestartContinuationID(settledID)
		for {
			if _, taken := reserved[id]; !taken {
				break
			}
			id = core.RestartContinuationID(id)
		}
	} else {
		id = mintMirrorReplayCommandID(settledID, reserved)
	}
	if !core.ValidCommandID(id) {
		return "", nil
	}

	var content []json.RawMessage
	if useRestart {
		// Emit RestartRecoveryNote directly (even for slash commands and
		// attachment-bearing prompts) so PendingPromptContext always attaches,
		// slash commands do not re-execute blindly without checking prior
		// effects, and mailbox wakes without a user row stay valid.
		note, err := json.Marshal(acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: core.RestartRecoveryNote}})
		if err != nil {
			return "", err
		}
		content = []json.RawMessage{note}
	} else {
		var userBlocks []json.RawMessage
		for _, item := range projection.Transcript {
			if item.StableID == "user:"+settledID {
				if body, ok := item.Body.(core.TranscriptBodyUser); ok {
					userBlocks = slices.Clone(body.Content)
				}
				break
			}
		}
		if len(userBlocks) == 0 {
			return "", nil
		}
		kept := make([]json.RawMessage, 0, len(userBlocks))
		decoded := make([]acpschema.ContentBlock, 0, len(userBlocks))
		droppedAttachments := false
		for _, raw := range userBlocks {
			var unstableBlock acp.ContentBlock
			if err := json.Unmarshal(raw, &unstableBlock); err != nil {
				return "", nil
			}
			refs, refErr := core.References([]acp.ContentBlock{unstableBlock})
			files, fileErr := core.FileReferences([]acp.ContentBlock{unstableBlock})
			if refErr != nil || len(refs) > 0 || fileErr != nil || len(files) > 0 {
				droppedAttachments = true
				continue
			}
			var stableBlock acpschema.ContentBlock
			if err := json.Unmarshal(raw, &stableBlock); err != nil {
				return "", nil
			}
			kept = append(kept, raw)
			decoded = append(decoded, stableBlock)
		}
		if len(kept) == 0 {
			if !droppedAttachments {
				return "", nil
			}
			note, err := json.Marshal(acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: missingPostCheckpointAttachmentsContext}})
			if err != nil {
				return "", err
			}
			content = []json.RawMessage{note}
		} else {
			if core.PromptIsSlashCommand(decoded) {
				// Slash commands skip PendingPromptContext in the relay; wrap as an
				// ordinary recovery prompt so the agent sees the host-replacement
				// warning before deciding whether to re-run the command.
				text := core.RestartRecoveryNote + "\n\nInterrupted command: " + strings.TrimSpace(decoded[0].Text.Text)
				note, err := json.Marshal(acpschema.ContentBlock{Kind: acpschema.ContentBlockKindText, Text: &acpschema.TextContent{Text: text}})
				if err != nil {
					return "", err
				}
				content = []json.RawMessage{note}
			} else {
				content = kept
			}
			if droppedAttachments && (canonical.PendingPromptContext == nil || !strings.Contains(*canonical.PendingPromptContext, missingPostCheckpointAttachmentsContext)) {
				prependMirrorContext(&canonical.PendingPromptContext, missingPostCheckpointAttachmentsContext)
			}
		}
	}
	queued := core.CanonicalQueuedPrompt{CommandID: id, Kind: core.CanonicalQueuedCommandKind{Kind: core.CanonicalQueuedCommandKindPrompt}, Content: content}
	if projection.LastActivityAtMs != nil {
		queued.QueuedAtMs = *projection.LastActivityAtMs
	}
	canonical.QueuedPrompts = slices.Insert(canonical.QueuedPrompts, 0, queued)
	attachRecoveryContext()
	return id, nil
}
