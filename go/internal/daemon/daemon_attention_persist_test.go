package daemon

import (
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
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

func TestParkedTopLevelNotificationStackSurvivesReload(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	record := runtimeTestSession("parked-stack", "default", core.SessionStateParked)
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{1, 2} {
		session := core.MaterializedSessionEmpty(record.ID)
		session.AppliedEventOrdinal = 10
		session.AppliedEventDigest = strings.Repeat("a", 64)
		session.LastTurnOutcome = &core.MaterializedTurnOutcome{CommandID: "ordinary", CompletedOrdinal: 9, Outcome: core.TurnOutcomeKindCompleted{StopReason: "EndTurn"}}
		stack := &core.NotificationStack{Revision: 10}
		for i := 0; i < count; i++ {
			stack.Entries = append(stack.Entries, core.NotificationStackEntry{CompletedOrdinal: uint64(i + 1), CompletedAtMs: int64(i + 1), Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}})
		}
		session.Configuration.NotificationStack = stack
		if err := store.SaveMaterializedSession(&session); err != nil {
			t.Fatal(err)
		}
		restored, err := store.LoadMaterializedSession(record.ID)
		if err != nil || restored == nil {
			t.Fatalf("reload: %v", err)
		}
		runtime := attnRuntime()
		runtime.Records.Insert(record.ID, record)
		runtime.Transcripts.Insert(record.ID, attnTail(restored, 0))
		projected := attnProjectStates(&runtime, attnIDs(record.ID))
		if projected.states[record.ID] != core.SessionAttentionImportant || len(projected.cards[record.ID].Entries) != count {
			t.Fatalf("count=%d, projection=%+v", count, projected)
		}
		record.ViewedThroughEventOrdinal = 1
		runtime.Records.Insert(record.ID, record)
		projected = attnProjectStates(&runtime, attnIDs(record.ID))
		if len(projected.cards[record.ID].Entries) != count-1 {
			t.Fatalf("read receipt: %+v", projected.cards[record.ID])
		}
		record.ViewedThroughEventOrdinal = 0
	}
}

func TestParkedTopLevelQuestionAndImportantNotifications(t *testing.T) {
	runtime := attnRuntime()
	record := runtimeTestSession("parked-question", "default", core.SessionStateParked)
	runtime.Records.Insert(record.ID, record)
	session := core.MaterializedSessionEmpty(record.ID)
	session.Configuration.NotificationStack = &core.NotificationStack{Revision: 7, Entries: []core.NotificationStackEntry{
		{CompletedOrdinal: 1, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
		{CompletedOrdinal: 2, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageFound{Value: "agent:question"}},
	}}
	runtime.Transcripts.Insert(record.ID, attnTail(&session, 0))
	projected := attnProjectStates(&runtime, attnIDs(record.ID))
	card := projected.cards[record.ID]
	if projected.states[record.ID] != core.SessionAttentionNeedsInput || len(card.Entries) != 2 {
		t.Fatalf("projection = %+v", projected)
	}
	if target, ok := projected.targets[record.ID].(core.NotificationDismissalStack); !ok || target.Revision != 7 {
		t.Fatalf("dismissal = %#v", projected.targets[record.ID])
	}
}

func TestSeededParkedStateRefreshesLiveProjectionAndSurvivesReload(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	config := runtimeTestConfig()
	bundle := config.Bundles["project"]
	bundle.Repositories[0].Destination = "checkout"
	config.Bundles["project"] = bundle
	if err := config.Save(); err != nil {
		t.Fatal(err)
	}
	record := runtimeTestSession("pre-upgrade-parked-state", "default", core.SessionStateParked)
	record.Target = core.TargetLocatorLocalBare{WorkerRoot: unstartedLocalBareRoot(record.ID)}
	projectDirectory := t.TempDir()
	record.ProjectDirectory = &projectDirectory
	if err := store.SaveNewSession(&record, nil, nil, false); err != nil {
		t.Fatal(err)
	}
	materialized := core.MaterializedSessionEmpty(record.ID)
	materialized.AppliedEventOrdinal = 7
	materialized.AppliedEventDigest = strings.Repeat("a", 64)
	materialized.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID: "turn", CompletedOrdinal: 7, CompletedAtMs: 100,
		Outcome: core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
	}
	if err := store.SaveMaterializedSession(&materialized); err != nil {
		t.Fatal(err)
	}
	state := testRuntimeStateLoadingTheStore(t)
	protocol := core.RelayProtocolVersion
	supported := true
	important := core.AssessmentAttentionImportant
	action := core.AssessmentActionAwaitInput
	message := "agent:pre-upgrade-question"
	assessment := core.TurnAssessmentPending("turn", 7, 100, core.CompletionEvidence{StopReason: "EndTurn"})
	assessment.Status = core.StatusAssessed
	assessment.Attention = &important
	assessment.Action = &action
	operational := &core.RelayOperationalState{
		RelayProtocolVersion: &protocol,
		AgentCapabilities:    &schema.AgentCapabilities{PromptCapabilities: &schema.PromptCapabilities{Image: &supported}},
		NotificationStack: core.NotificationStack{Revision: 8, Entries: []core.NotificationStackEntry{
			{CompletedOrdinal: 6, CompletedAtMs: 90, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
			{CompletedOrdinal: 7, CompletedAtMs: 100, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageFound{Value: message}},
		}},
		Assessment: &assessment,
		OpenRequest: &core.OpenRequest{
			Question:        core.InferredQuestion{TurnID: "turn", CompletedOrdinal: 7},
			QuestionMessage: &message,
		},
	}
	if err := store.SeedMaterializedParkedState(record.ID, operational); err != nil {
		t.Fatal(err)
	}
	if err := state.refreshParkedTopLevelProjection(t.Context(), record.ID); err != nil {
		t.Fatal(err)
	}
	verify := func(runtime *wiretypes.RuntimeProjection) {
		t.Helper()
		if view := runtime.Sessions.GetShared(record.ID); view != nil && view.Operational != nil {
			t.Fatal("parked session still has live operational state")
		}
		projected := attnProjectStates(runtime, attnIDs(record.ID))
		card := projected.cards[record.ID]
		if projected.states[record.ID] != core.SessionAttentionNeedsInput || len(card.Entries) != 2 {
			issue, _ := record.ConfigurationIssue(runtime.Metadata.Config.Get())
			t.Fatalf("projection = %+v, configuration issue = %s, view = %+v", projected, issue, runtime.Sessions.GetShared(record.ID))
		}
		if card.Entries[0].Kind != core.NotificationKindImportant || card.Entries[1].Message != (core.EntryMessageFound{Value: message}) {
			t.Fatalf("card = %+v", card)
		}
		snapshot := turnStatusCorpusViewer(runtime, &store.CommittedState{State: core.StateState{Sessions: runtime.Records, Subagents: runtime.Subagents, EnvironmentOwners: runtime.EnvironmentOwners}})
		if got := firstViewerRow(t, snapshot).PromptImagesSupported; !got {
			t.Fatal("parked viewer lost image-prompt support")
		}
	}
	current, err := state.runtimePublication()
	if err != nil {
		t.Fatal(err)
	}
	verify(&current)

	restored, err := store.LoadMaterializedSession(record.ID)
	if err != nil || restored == nil {
		t.Fatalf("reload: %#v, %v", restored, err)
	}
	reloaded := wiretypes.RuntimeProjection{}
	reloaded.Metadata.Config = current.Metadata.Config
	reloaded.EnvironmentOwners = current.EnvironmentOwners
	reloaded.Records.Insert(record.ID, record)
	reloaded.Transcripts.Insert(record.ID, attnTail(restored, 0))
	verify(&reloaded)
}
