package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func TestParkedAttentionPersistsThroughStoreReload(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("parked-assessment", "default", core.SessionStateParked)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	materialized := core.MaterializedSessionEmpty(record.ID)
	materialized.AppliedEventOrdinal = 1
	materialized.AppliedEventDigest = strings.Repeat("a", 64)
	materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "turn", CompletedOrdinal: 1, CompletedAtMs: 100, Outcome: core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}}
	before := int64(100)
	materialized.LastActivityAtMs = &before
	if err := store.SaveMaterializedSession(&materialized); err != nil {
		t.Fatal(err)
	}
	assessment := core.TurnAssessmentPending("turn", 1, 100, core.CompletionEvidence{StopReason: "EndTurn"})
	assessment.Status = core.StatusAssessed
	important := core.AssessmentAttentionImportant
	assessment.Attention = &important
	event := core.RelayEvent{Format: core.RelayEventFormatV1, Ordinal: 2, PreviousDigest: materialized.AppliedEventDigest, RecordedAtMs: 200, Observation: core.RelayObservationTurnAssessmentUpdated{Assessment: assessment}}
	digest, err := core.RelayEventDigest(&event)
	if err != nil {
		t.Fatal(err)
	}
	event.Digest = digest
	projected, err := transcript.ProjectRelayEvent(&materialized, &event)
	if err != nil {
		t.Fatal(err)
	}
	generation, err := store.ReadProjectionGeneration(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApplyProjectionEvent(record.ID, generation, event.Ordinal, event.PreviousDigest, event.Digest, &projected.Mutation); err != nil {
		t.Fatal(err)
	}
	restored, err := store.LoadMaterializedSession(record.ID)
	if err != nil || restored == nil {
		t.Fatalf("load: %#v %v", restored, err)
	}
	if restored.LastTurnOutcome == nil || restored.LastTurnOutcome.AssessmentAttention == nil || *restored.LastTurnOutcome.AssessmentAttention != important {
		t.Fatalf("outcome = %+v", restored.LastTurnOutcome)
	}
	if restored.LastActivityAtMs == nil || *restored.LastActivityAtMs != before {
		t.Fatalf("idle clock = %v", restored.LastActivityAtMs)
	}
	runtime := attnRuntime()
	runtime.Records.Insert(record.ID, record)
	runtime.Transcripts.Insert(record.ID, attnTail(restored, 0))
	if got := attnProject(&runtime)[record.ID]; got != core.SessionAttentionImportant {
		t.Fatalf("restored attention = %v", got)
	}
}
