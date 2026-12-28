package core

// ParkedMoveCut records the relay frontier and native history before wake.
type ParkedMoveCut struct {
	Cursor            RelayCursor               `json:"cursor"`
	StoreID           *string                   `json:"store_id,omitempty"`
	NativeSessionID   *string                   `json:"native_session_id,omitempty"`
	NativeUseEvidence *NativeSessionUseEvidence `json:"native_use_evidence,omitempty"`
	// Loaded from the saved source settings, independently of what the
	// worker journal recorded before wake. Never persist a second copy.
	SourceNativeSessionID *string `json:"-"`
}

// ParkedMoveHistory checks the journal suffix without retaining its pages.
type ParkedMoveHistory struct {
	cut      *ParkedMoveCut
	cursor   RelayCursor
	queued   map[string]bool
	openedID string
	openedAt uint64
}

func NewParkedMoveHistory(parkedAt *ParkedMoveCut) *ParkedMoveHistory {
	h := &ParkedMoveHistory{}
	if parkedAt != nil {
		c := parkedAt.Cursor
		if ValidateRelayEventFrontier(c.Ordinal, c.Digest, "parked cursor") == nil {
			h.cut, h.cursor = parkedAt, c
			h.queued = make(map[string]bool)
		}
	}
	return h
}

// Observe accepts successive pages after the cut or a frozen export including its prefix.
func (h *ParkedMoveHistory) Observe(events []RelayEvent) {
	for i := range events {
		if h.cut == nil {
			return
		}
		e := &events[i]
		if e.Ordinal <= h.cut.Cursor.Ordinal && h.cursor == h.cut.Cursor {
			if e.Ordinal == h.cursor.Ordinal && e.Digest != h.cursor.Digest {
				h.cut = nil
				return
			}
			continue
		}
		if ValidateRelayEvent(h.cursor.Ordinal, h.cursor.Digest, e) != nil || !h.benign(e) {
			h.cut = nil
			return
		}
		h.cursor = RelayCursor{Ordinal: e.Ordinal, Digest: e.Digest}
	}
}

func (h *ParkedMoveHistory) benign(e *RelayEvent) bool {
	switch o := e.Observation.(type) {
	case RelayObservationAgentInitialized, RelayObservationSessionConfigured, RelayObservationSessionModesConfigured,
		RelayObservationConfigurationUpdated, RelayObservationConfigurationRetired, RelayObservationManagedSubagentConfigured,
		RelayObservationSessionRestarted, RelayObservationClosing, RelayObservationClosed, RelayObservationCheckpointReady:
		return true
	case RelayObservationSessionOpened:
		if o.Resumed || h.openedAt != 0 || o.NativeSessionID == "" {
			return false
		}
		h.openedAt, h.openedID = e.Ordinal, o.NativeSessionID
		return true
	case RelayObservationSessionUpdate:
		return SessionUpdateIsSessionState(&o.Update)
	case RelayObservationCommandQueued:
		switch o.Command.(type) {
		case RelayCommandBeginCheckpoint, RelayCommandCompleteCheckpoint, RelayCommandReleaseCheckpoint, RelayCommandClose, RelayCommandSetConfig, RelayCommandSetSessionMode:
			h.queued[o.CommandID] = true
			return o.CommandID != ""
		default:
			return false
		}
	case RelayObservationCommandStarted:
		// An unmatched start could be a prompt queued before the cut.
		ok := h.queued[o.CommandID]
		delete(h.queued, o.CommandID)
		return ok
	case RelayObservationCommandInterrupted:
		delete(h.queued, o.CommandID)
		return o.Command == RelayCommandKindBeginCheckpoint && o.Reason != nil &&
			*o.Reason == OutcomeReasonControllerDisconnected && o.ContinuationID == nil
	case RelayObservationCommandCompleted:
		delete(h.queued, o.CommandID)
		switch o.Outcome.(type) {
		case RelayCommandOutcomeCheckpointCompleted, RelayCommandOutcomeCheckpointReleased, RelayCommandOutcomeClosed, RelayCommandOutcomeConfigured, RelayCommandOutcomeSessionModeSet:
			return true
		default:
			return false
		}
	default:
		return false
	}
}

// MayBeUnused rules out rollback as soon as the operational snapshot
// contradicts it. A busy destination need not become idle to keep its work.
// Only Unused can authorize rollback.
func (cut *ParkedMoveCut) MayBeUnused(state *RelayOperationalState) bool {
	if cut == nil {
		return false
	}
	if state == nil {
		return cut.Cursor.Ordinal == 0 && cut.StoreID == nil && cut.NativeSessionID == nil && cut.NativeUseEvidence == nil
	}
	// On the next wake the worker prefers its journal over the launch ID.
	// Even an unused new thread would defeat a return to the source.
	if state.NativeSessionID != nil && (cut.SourceNativeSessionID == nil || *state.NativeSessionID != *cut.SourceNativeSessionID) {
		return false
	}
	at := cut.Cursor.Ordinal
	return (cut.StoreID == nil || state.StoreID != nil && *state.StoreID == *cut.StoreID) &&
		state.LatestOrdinal >= at && (state.LatestOrdinal != at || state.LatestDigest == cut.Cursor.Digest) &&
		state.AcknowledgedThrough <= at &&
		(state.AcknowledgedThrough != at || state.AcknowledgedDigest == "" || state.AcknowledgedDigest == cut.Cursor.Digest) &&
		state.ActivePrompt == nil && state.HarnessTurn == nil && state.LastReplyItemOrdinal <= at &&
		(state.TurnCompletion == nil || state.TurnCompletion.CompletedOrdinal <= at) &&
		(state.LastHarnessTurnStartedOrdinal == nil || *state.LastHarnessTurnStartedOrdinal <= at)
}

// Unused requires both a clean journal through the reported head and native
// evidence. Native use can change without advancing the journal.
func (h *ParkedMoveHistory) Unused(state *RelayOperationalState, evidence *NativeSessionUseEvidence) bool {
	cut := h.cut
	if !cut.MayBeUnused(state) {
		return false
	}
	if state == nil {
		return h.cursor.Ordinal == 0 && evidence == nil
	}
	if state.LatestOrdinal != h.cursor.Ordinal || state.LatestDigest != h.cursor.Digest {
		return false
	}
	if state.NativeSessionID == nil {
		return h.openedAt == 0 && cut.NativeSessionID == nil && cut.NativeUseEvidence == nil && evidence == nil
	}
	if evidence == nil || ValidateNativeUseEvidence(evidence, h.cursor.Ordinal) != nil ||
		evidence.NativeSessionID != *state.NativeSessionID || evidence.OpenedOrdinal == nil {
		return false
	}
	if h.openedAt == 0 {
		// Death before opening the destination can leave the source's used thread intact.
		prior := cut.NativeUseEvidence
		return cut.NativeSessionID != nil && *cut.NativeSessionID == *state.NativeSessionID &&
			prior != nil && prior.Version == evidence.Version && prior.NativeSessionID == evidence.NativeSessionID &&
			prior.Usage == evidence.Usage && (prior.Usage == NativeSessionUseUsed || prior.Usage == NativeSessionUseUnused) &&
			prior.OpenedOrdinal != nil && *prior.OpenedOrdinal == *evidence.OpenedOrdinal && *prior.OpenedOrdinal <= cut.Cursor.Ordinal
	}
	return evidence.Usage == NativeSessionUseUnused && evidence.NativeSessionID == h.openedID && *evidence.OpenedOrdinal == h.openedAt
}
