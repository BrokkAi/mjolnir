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

func prepareMirrorCanonicalWithFields(sessionID string, fields core.SyncWorkerFields) (MirrorCanonical, error) {
	loaded, generation, err := store.LoadMaterializedSessionWithGeneration(sessionID)
	if err != nil {
		return MirrorCanonical{}, err
	}
	if loaded == nil {
		return MirrorCanonical{}, errors.New("mirror session projection is missing")
	}
	projection := *loaded
	evidenceDowngraded := projection.AppliedEventOrdinal > fields.Ordinal
	active := projection.ActiveTurn
	interrupted := active != nil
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
	var settledCommandID string
	var observation core.RelayObservation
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
			Message:        "the target was lost",
			Reason:         &reason,
			ContinuationID: nil,
		}
	} else if _, running := projection.Execution.(core.MaterializedExecutionStateRunning); running || orphaned {
		observation = core.RelayObservationSessionRestarted{}
	}
	if settledCommandID == "" && projection.LastTurnOutcome != nil {
		if intOut, ok := projection.LastTurnOutcome.Outcome.(core.TurnOutcomeKindInterrupted); ok &&
			intOut.Reason != nil && *intOut.Reason == core.OutcomeReasonWorkerRestarted {
			settledCommandID = projection.LastTurnOutcome.CommandID
		}
	}
	if observation != nil {
		recordedAtMs := time.Now().UnixMilli()
		if projection.LastActivityAtMs != nil {
			recordedAtMs = max(recordedAtMs, *projection.LastActivityAtMs)
		} else {
			recordedAtMs = max(recordedAtMs, 0)
		}
		event := core.RelayEvent{
			Format:         core.RelayEventFormatV1,
			Ordinal:        projection.AppliedEventOrdinal + 1,
			PreviousDigest: projection.AppliedEventDigest,
			Digest:         "",
			RecordedAtMs:   recordedAtMs,
			CommandID:      nil,
			Observation:    observation,
		}
		event.Digest, err = core.RelayEventDigest(&event)
		if err != nil {
			return MirrorCanonical{}, err
		}
		projected, err := transcript.ProjectRelayEvent(&projection, &event)
		if err != nil {
			return MirrorCanonical{}, err
		}
		outcome, err := store.ApplyProjectionEvent(sessionID, generation, event.Ordinal, event.PreviousDigest, event.Digest, &projected.Mutation)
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
	canonical.NotificationStack = clampMirrorNotificationStack(fields.NotificationStack, canonical.EventFrontier)
	if fields.NativeUseEvidence != nil {
		copied := *fields.NativeUseEvidence
		if fields.NativeUseEvidence.OpenedOrdinal != nil {
			opened := *fields.NativeUseEvidence.OpenedOrdinal
			if opened > canonical.EventFrontier {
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
	droppedWakes := restoreQueue(&canonical.QueuedPrompts, fields.Mailbox.WakePrompts)
	seedMailbox := cloneCanonicalMailbox(fields.Mailbox.Mailbox)
	reconcileMirrorMailbox(&seedMailbox, &canonical.PendingPromptContext, canonical.QueuedPrompts, settledCommandID)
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
	return MirrorCanonical{
		Canonical:              canonical,
		SettledInterruptedTurn: interrupted,
		EvidenceDowngraded:     evidenceDowngraded,
		SeedMailbox:            seedMailbox,
		DroppedMailboxKeys:     droppedMailboxKeys,
	}, nil
}

func clampMirrorNotificationStack(stack *core.NotificationStack, frontier uint64) *core.NotificationStack {
	if stack == nil {
		return nil
	}
	cloned := *stack
	cloned.Entries = slices.Clone(stack.Entries)
	if cloned.Revision > frontier {
		cloned.Revision = frontier
		cloned.Entries = slices.DeleteFunc(cloned.Entries, func(entry core.NotificationStackEntry) bool {
			return entry.CompletedOrdinal > frontier
		})
	}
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

// reconcileMirrorMailbox aligns per-command mailbox maps from an unquiesced
// live-sync snapshot with the settled canonical queue. An interrupted active
// turn retains its quota/steered/frozen input the way ApplyCommandInterrupted
// without a continuation does, while non-queued entries (active or already
// settled prompts) are pruned so canonical validation and the restored relay
// seed hold contexts only for queued prompts.
func reconcileMirrorMailbox(mailbox *core.CanonicalMailbox, pendingContext **string, queuedPrompts []core.CanonicalQueuedPrompt, interruptedCommandID string) {
	queued := make(map[string]struct{}, len(queuedPrompts))
	for i := range queuedPrompts {
		if queuedPrompts[i].Kind.Kind != core.CanonicalQueuedCommandKindSetConfig {
			queued[queuedPrompts[i].CommandID] = struct{}{}
		}
	}
	if interruptedCommandID != "" {
		if _, stillQueued := queued[interruptedCommandID]; !stillQueued {
			var retained []json.RawMessage
			retained = append(retained, mailbox.QuotaInput.Claimed[interruptedCommandID]...)
			retained = append(retained, mailbox.QuotaInput.Steered[interruptedCommandID]...)
			if len(retained) > 0 {
				mailbox.QuotaInput.Pending = append(retained, mailbox.QuotaInput.Pending...)
			}
			if frozen, ok := mailbox.QuotaInput.FrozenPromptContexts[interruptedCommandID]; ok {
				var pending *core.PendingPromptContext
				if *pendingContext != nil {
					pending = &core.PendingPromptContext{Text: **pendingContext}
				}
				core.PrependPendingPromptContext(&pending, frozen)
				if pending != nil {
					text := pending.Text
					*pendingContext = &text
				}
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
