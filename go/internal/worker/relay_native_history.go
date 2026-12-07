// Port of mj-worker/src/relay/native_history.rs.
//
// Upgrade-time recovery of the native-session use evidence and pending
// questions older relay snapshots did not record.

package worker

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// recoverNativeHistoryEvidence: older snapshots predate the evidence that
// permits replacing an empty native session. Recover that evidence once,
// without replaying historical commands over the live snapshot or changing
// any journal frontiers.
func (r *DurableRelay) recoverNativeHistoryEvidence() bool {
	if r.snapshot.NativeUseEvidence != nil {
		return false
	}
	var evidence NativeHistoryEvidence
	var readErr error
	if opened := r.snapshot.NativeSessionOpenedOrdinal; !r.snapshot.NativeSessionUsed &&
		!(opened != nil && *opened > r.snapshot.RecoveryFloorOrdinal) {
		readErr = r.visitLegacyEvidence(func(event core.RelayEvent) {
			evidence.observe(event, r.snapshot.Dispatches)
		})
	}
	return applyRecoveredNativeHistoryEvidence(&r.snapshot, evidence, readErr)
}

func (r *DurableRelay) recoverPendingElicitations() bool {
	missing := missingLegacyElicitations(&r.snapshot)
	if len(missing) == 0 {
		return false
	}
	recovered := map[string]core.ElicitationRequest{}
	for _, event := range r.hotEvents {
		if requested, ok := event.Observation.(core.RelayObservationElicitationRequested); ok {
			if _, wanted := missing[requested.Request.ID]; wanted {
				recovered[requested.Request.ID] = requested.Request
			}
		}
	}
	if len(recovered) != len(missing) {
		if err := r.visitLegacyEvidence(func(event core.RelayEvent) {
			if requested, ok := event.Observation.(core.RelayObservationElicitationRequested); ok {
				if _, wanted := missing[requested.Request.ID]; wanted {
					recovered[requested.Request.ID] = requested.Request
				}
			}
		}); err != nil {
			slog.Warn(fmt.Sprintf("could not read legacy pending question history; preserving unavailable IDs: %v", err),
				"session_id", r.snapshot.SessionID)
		}
	}
	applyRecoveredPendingElicitations(&r.snapshot, missing, recovered)
	return true
}

// missingLegacyElicitations are the assessment questions with no stored
// pending elicitation.
func missingLegacyElicitations(snapshot *core.RelaySnapshot) map[string]struct{} {
	missing := map[string]struct{}{}
	for _, id := range snapshot.AssessmentQuestions {
		if _, ok := snapshot.PendingElicitations[id]; !ok {
			missing[id] = struct{}{}
		}
	}
	return missing
}

// applyRecoveredPendingElicitations stores each missing question's recovered
// body, or nothing for one whose body is gone, in ID order.
func applyRecoveredPendingElicitations(snapshot *core.RelaySnapshot, missing map[string]struct{}, recovered map[string]core.ElicitationRequest) {
	if snapshot.PendingElicitations == nil {
		snapshot.PendingElicitations = map[string]*core.ElicitationRequest{}
	}
	for _, id := range slices.Sorted(maps.Keys(missing)) {
		var body *core.ElicitationRequest
		if request, ok := recovered[id]; ok {
			body = &request
			delete(recovered, id)
		} else {
			slog.Warn("legacy pending question body is unavailable; the worker remains usable",
				"session_id", snapshot.SessionID, "question_id", id)
		}
		snapshot.PendingElicitations[id] = body
	}
}

// applyRecoveredNativeHistoryEvidence settles the native session's use
// evidence from what the history read found; readErr is why the read failed,
// if it did. It reports whether the snapshot changed.
func applyRecoveredNativeHistoryEvidence(snapshot *core.RelaySnapshot, evidence NativeHistoryEvidence, readErr error) bool {
	if snapshot.NativeUseEvidence != nil {
		return false
	}
	if snapshot.NativeSessionUsed {
		snapshot.RecordNativeUse(core.NativeSessionUseUsed)
		return true
	}
	// Shipped snapshots already proved this identity was opened after the
	// retained floor and never used. Startup text is not contrary evidence.
	if opened := snapshot.NativeSessionOpenedOrdinal; opened != nil && *opened > snapshot.RecoveryFloorOrdinal {
		usage := core.NativeSessionUseUnused
		for _, dispatch := range snapshot.Dispatches {
			if dispatch.PromptMayHaveReachedAgent() {
				snapshot.NativeSessionUsed = true
				usage = core.NativeSessionUseUnknown
				break
			}
		}
		snapshot.RecordNativeUse(usage)
		return true
	}
	if readErr != nil {
		// Old sealed history may be damaged even while the current native
		// conversation is usable. Keep resume possible, but do not authorize
		// an empty replacement from unproven evidence.
		slog.Warn(fmt.Sprintf("could not recover native session history evidence: %v", readErr),
			"session_id", snapshot.SessionID)
		snapshot.NativeSessionUsed = true
		snapshot.RecordNativeUse(core.NativeSessionUseUnknown)
		return true
	}
	snapshot.NativeSessionOpenedOrdinal = nil
	if opened := evidence.opened; opened != nil &&
		snapshot.NativeSessionID != nil && opened.nativeSessionID == *snapshot.NativeSessionID {
		ordinal := opened.ordinal
		snapshot.NativeSessionOpenedOrdinal = &ordinal
	}
	openedOrdinal := snapshot.NativeSessionOpenedOrdinal
	snapshot.NativeSessionUsed = evidence.used ||
		openedOrdinal == nil || *openedOrdinal <= snapshot.RecoveryFloorOrdinal
	if snapshot.NativeSessionUsed {
		snapshot.RecordNativeUse(core.NativeSessionUseUnknown)
	} else {
		snapshot.RecordNativeUse(core.NativeSessionUseUnused)
	}
	if evidence.used {
		snapshot.RecordNativeUse(core.NativeSessionUseUsed)
	}
	return true
}

func (r *DurableRelay) visitLegacyEvidence(visit func(core.RelayEvent)) error {
	ordinal := min(r.snapshot.AcknowledgedThrough, r.snapshot.RecoveryFloorOrdinal)
	digest := r.snapshot.RecoveryFloorDigest
	if ordinal == r.snapshot.AcknowledgedThrough {
		digest = r.snapshot.AcknowledgedDigest
	}
	plan := r.legacyNativeReplayPlan(ordinal, digest)
	// Reuse bounded, digest-validated replay, including sealed segments.
	// This runs during worker startup, before it serves any requests.
	for ordinal < r.snapshot.LatestOrdinal {
		page, err := plan.readEventsAfter(ordinal, digest, core.RelayReplayByteBudget)
		if err != nil {
			return err
		}
		for _, event := range page.events {
			visit(event)
		}
		ordinal = page.throughOrdinal
		digest = page.throughDigest
	}
	return nil
}

// nativeHistoryOpened is the native session a SessionOpened event named and
// that event's ordinal (Rust's (String, u64)).
type nativeHistoryOpened struct {
	nativeSessionID string
	ordinal         uint64
}

type NativeHistoryEvidence struct {
	opened *nativeHistoryOpened
	used   bool
	// commands keeps identities and kinds only; queued prompt bodies can be
	// large.
	commands map[string]core.RelayCommandKind
}

func (e *NativeHistoryEvidence) observe(event core.RelayEvent, dispatches map[string]core.RelayDispatchRecord) {
	if e.commands == nil {
		e.commands = map[string]core.RelayCommandKind{}
	}
	switch observation := event.Observation.(type) {
	case core.RelayObservationSessionOpened:
		e.opened = &nativeHistoryOpened{nativeSessionID: observation.NativeSessionID, ordinal: event.Ordinal}
		e.used = e.used || observation.Resumed
	case core.RelayObservationCommandQueued:
		e.commands[observation.CommandID] = core.RelayCommandKindOf(observation.Command)
	case core.RelayObservationCommandStarted:
		// An unknown command may have been queued below the retained
		// frontier; its absence cannot prove that nothing was sent.
		kind, known := e.commands[observation.CommandID]
		couldBePrompt := !known || kind == core.RelayCommandKindPrompt
		// CommandStarted promotes a prompt to Pending before ACP receives it.
		// The saved dispatch state can still prove that this accepted work
		// has never left the worker's queue.
		dispatch, dispatched := dispatches[observation.CommandID]
		e.used = e.used || (couldBePrompt && (!dispatched || dispatch.PromptMayHaveReachedAgent()))
	case core.RelayObservationCommandCompleted:
		delete(e.commands, observation.CommandID)
		switch outcome := observation.Outcome.(type) {
		case core.RelayCommandOutcomeContextCleared:
			e.opened = &nativeHistoryOpened{nativeSessionID: outcome.NativeSessionID, ordinal: event.Ordinal}
			e.used = false
		case core.RelayCommandOutcomePrompt, core.RelayCommandOutcomeSteered:
			e.used = true
		}
	case core.RelayObservationCommandInterrupted:
		delete(e.commands, observation.CommandID)
		e.used = e.used || observation.Command == core.RelayCommandKindPrompt
	case core.RelayObservationCommandRejected:
		delete(e.commands, observation.CommandID)
	case core.RelayObservationSessionUpdate:
		e.used = e.used || !core.SessionUpdateIsSessionState(&observation.Update)
	case core.RelayObservationNativeAgent:
		switch observation.Event.(type) {
		case core.NativeAgentEventSpawned, core.NativeAgentEventState, core.NativeAgentEventUpdate:
			e.used = true
		}
	case core.RelayObservationHarnessTurnStarted, core.RelayObservationPermissionAutoApproved,
		core.RelayObservationGuardianReviewed, core.RelayObservationElicitationRequested:
		e.used = true
	}
}
