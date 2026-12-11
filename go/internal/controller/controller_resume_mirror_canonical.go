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
	var observation core.RelayObservation
	if active != nil {
		commandID := active.CommandID
		if active.SteeredInto != nil {
			commandID = *active.SteeredInto
		}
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
	canonical.NotificationStack = fields.NotificationStack
	canonical.NativeUseEvidence = fields.NativeUseEvidence
	if evidenceDowngraded && canonical.NativeUseEvidence != nil {
		canonical.NativeUseEvidence.Usage = core.NativeSessionUseUnknown
	}
	canonical.PendingPromptContext = fields.PendingPromptContext
	droppedWakes := restoreQueue(&canonical.QueuedPrompts, fields.Mailbox.WakePrompts)
	seedMailbox := fields.Mailbox.Mailbox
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
		cloned := seedMailbox
		cloned.PendingEvents = slices.Clone(seedMailbox.PendingEvents)
		cloned.DeliveredEventKeys = maps.Clone(seedMailbox.DeliveredEventKeys)
		cloned.ReleasedFinishedKeys = slices.Clone(seedMailbox.ReleasedFinishedKeys)
		cloned.FinishedKeyPins = maps.Clone(seedMailbox.FinishedKeyPins)
		cloned.PromptContexts = maps.Clone(seedMailbox.PromptContexts)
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
