package core

import (
	"testing"

	"github.com/BrokkAi/acp-go/schema"
)

func parkedEvents(t *testing.T, obs ...RelayObservation) ([]RelayEvent, *RelayOperationalState) {
	t.Helper()
	s := &RelayOperationalState{LatestDigest: RelayEventGenesisDigest}
	var events []RelayEvent
	for _, o := range obs {
		e := RelayEvent{Format: RelayEventFormatV1, Ordinal: s.LatestOrdinal + 1, PreviousDigest: s.LatestDigest, Observation: o}
		digest, err := RelayEventDigest(&e)
		if err != nil {
			t.Fatal(err)
		}
		e.Digest = digest
		events = append(events, e)
		s.LatestOrdinal, s.LatestDigest = e.Ordinal, digest
	}
	return events, s
}

func TestParkedMoveHistoryJournal(t *testing.T) {
	events, s := parkedEvents(t, RelayObservationCommandCompleted{CommandID: "old", Outcome: RelayCommandOutcomePrompt{StopReason: "end_turn"}},
		RelayObservationSessionRestarted{},
		RelayObservationSessionUpdate{Update: schema.SessionUpdate{Kind: schema.SessionUpdateKindCurrentModeUpdate, CurrentModeUpdate: &schema.CurrentModeUpdate{CurrentModeID: "plan"}}},
		RelayObservationCommandQueued{CommandID: "barrier", Command: RelayCommandBeginCheckpoint{}},
		RelayObservationCommandStarted{CommandID: "barrier"},
		RelayObservationCheckpointReady{CommandID: "barrier", Through: 5},
		RelayObservationCommandCompleted{CommandID: "release", Outcome: RelayCommandOutcomeCheckpointReleased{}},
		RelayObservationClosing{}, RelayObservationClosed{})
	cut := &ParkedMoveCut{Cursor: RelayCursor{Ordinal: 1, Digest: events[0].Digest}}
	for _, page := range [][]RelayEvent{events, events[1:]} {
		h := NewParkedMoveHistory(cut)
		for i := range page {
			h.Observe(page[i : i+1])
		}
		if !h.Unused(s, nil) {
			t.Fatal("idle reservation classified as work")
		}
	}
	bad := append([]RelayEvent(nil), events...)
	bad[1].PreviousDigest = RelayEventGenesisDigest
	for _, page := range [][]RelayEvent{events[2:], events[:5], bad} {
		h := NewParkedMoveHistory(cut)
		h.Observe(page)
		if h.Unused(s, nil) {
			t.Fatal("accepted incomplete or corrupt history")
		}
	}
}

func TestParkedMoveHistoryUse(t *testing.T) {
	disconnected, restarted := OutcomeReasonControllerDisconnected, OutcomeReasonWorkerRestarted
	cut := &ParkedMoveCut{Cursor: RelayCursor{Digest: RelayEventGenesisDigest}}
	if NewParkedMoveHistory(nil).Unused(nil, nil) || !NewParkedMoveHistory(cut).Unused(nil, nil) {
		t.Fatal("missing root requires known genesis")
	}
	for _, o := range []RelayObservation{
		RelayObservationCommandStarted{CommandID: "old"},
		RelayObservationCommandInterrupted{CommandID: "prompt", Command: RelayCommandKindPrompt, Reason: &disconnected},
		RelayObservationCommandInterrupted{CommandID: "barrier", Command: RelayCommandKindBeginCheckpoint, Reason: &restarted},
		RelayObservationCommandInterrupted{CommandID: "barrier", Command: RelayCommandKindBeginCheckpoint},
		RelayObservationCommandCompleted{CommandID: "old", Outcome: RelayCommandOutcomePrompt{StopReason: "end_turn"}},
		RelayObservationHarnessTurnStarted{},
		RelayObservationSessionUpdate{Update: schema.SessionUpdate{Kind: schema.SessionUpdateKindAgentMessageChunk, AgentMessageChunk: &schema.ContentChunk{Content: credentialsTextBlock("reply")}}},
	} {
		events, s := parkedEvents(t, o, RelayObservationClosed{})
		h := NewParkedMoveHistory(cut)
		h.Observe(events)
		if h.Unused(s, nil) {
			t.Errorf("ignored %T", o)
		}
	}
}

func TestParkedMoveHistoryNative(t *testing.T) {
	id, store := "native", "store"
	events, s := parkedEvents(t, RelayObservationSessionOpened{NativeSessionID: id})
	s.NativeSessionID, s.StoreID = &id, &store
	cut := &ParkedMoveCut{Cursor: RelayCursor{Digest: RelayEventGenesisDigest}, StoreID: &store, SourceNativeSessionID: &id}
	h := NewParkedMoveHistory(cut)
	h.Observe(events)
	evidence := NativeSessionUseEvidence{Version: 1, NativeSessionID: id, OpenedOrdinal: &events[0].Ordinal, Usage: NativeSessionUseUnused}
	if !h.Unused(s, &evidence) || h.Unused(s, nil) {
		t.Fatal("fresh thread requires evidence")
	}
	evidence.Usage = NativeSessionUseUsed
	if h.Unused(s, &evidence) {
		t.Fatal("ignored snapshot-only use")
	}
	prior := evidence
	h = NewParkedMoveHistory(&ParkedMoveCut{Cursor: RelayCursor{Ordinal: 1, Digest: events[0].Digest}, StoreID: &store, NativeSessionID: &id, NativeUseEvidence: &prior, SourceNativeSessionID: &id})
	if !h.Unused(s, &evidence) {
		t.Fatal("unchanged source before destination open")
	}
	evidence.Usage = NativeSessionUseUnknown
	if h.Unused(s, &evidence) {
		t.Fatal("source evidence changed")
	}
}

func TestParkedMoveHistorySnapshot(t *testing.T) {
	store, other := "store", "other"
	cut := &ParkedMoveCut{Cursor: RelayCursor{Digest: RelayEventGenesisDigest}, StoreID: &store}
	h := NewParkedMoveHistory(cut)
	events, s := parkedEvents(t, RelayObservationSessionRestarted{})
	h.Observe(events)
	s.StoreID = &store
	if !h.Unused(s, nil) {
		t.Fatal("clean start")
	}
	for name, change := range map[string]func(*RelayOperationalState){
		"store":     func(s *RelayOperationalState) { s.StoreID = &other },
		"digest":    func(s *RelayOperationalState) { s.LatestDigest = RelayEventGenesisDigest },
		"prompt":    func(s *RelayOperationalState) { s.ActivePrompt = &ActiveRelayPrompt{} },
		"turn":      func(s *RelayOperationalState) { s.HarnessTurn = &HarnessTurn{} },
		"reply":     func(s *RelayOperationalState) { s.LastReplyItemOrdinal = 1 },
		"completed": func(s *RelayOperationalState) { s.TurnCompletion = &TurnCompletion{CompletedOrdinal: 1} },
		"started":   func(s *RelayOperationalState) { s.LastHarnessTurnStartedOrdinal = &events[0].Ordinal },
	} {
		changed := *s
		change(&changed)
		if h.Unused(&changed, nil) {
			t.Errorf("ignored %s", name)
		}
	}
}

func TestParkedMoveHistoryResumed(t *testing.T) {
	id := "existing"
	events, s := parkedEvents(t, RelayObservationSessionOpened{NativeSessionID: id, Resumed: true})
	s.NativeSessionID = &id
	h := NewParkedMoveHistory(&ParkedMoveCut{Cursor: RelayCursor{Digest: RelayEventGenesisDigest}, SourceNativeSessionID: &id})
	h.Observe(events)
	if h.Unused(s, &NativeSessionUseEvidence{Version: 1, NativeSessionID: id, OpenedOrdinal: &events[0].Ordinal, Usage: NativeSessionUseUnused}) {
		t.Fatal("ignored resumed thread")
	}
}
