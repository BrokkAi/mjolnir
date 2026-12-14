// Port of the tests in mj-store/src/database/materialized.rs.

package store

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestTranscriptPageAndOldUnsettledScanUseMetadataIndexes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	explain := func(query string, arguments ...any) string {
		t.Helper()
		rows, err := connection.Query("EXPLAIN QUERY PLAN "+query, arguments...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, unused any
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return strings.Join(details, "\n")
	}
	page := explain(filteredTranscriptPageSQL(), "session", 0, 10, "[]", 1, 20)
	if !strings.Contains(page, "materialized_transcript_update_ordinal") {
		t.Fatal(page)
	}
	if strings.Contains(page, "TEMP B-TREE") {
		t.Fatal(page)
	}
	unsettled := explain(actorUnsettledItemsSQL, "session", 20)
	if !strings.Contains(unsettled, "materialized_transcript_unsettled") {
		t.Fatal(unsettled)
	}
	if strings.Contains(unsettled, "SCAN") || strings.Contains(unsettled, "TEMP B-TREE") {
		t.Fatal(unsettled)
	}
	ranges := explain(actorUnsettledTurnsSQL(), "session", 20)
	if !strings.Contains(ranges, "materialized_transcript_unsettled") {
		t.Fatal(ranges)
	}
	if strings.Contains(ranges, "TEMP B-TREE") {
		t.Fatal(ranges)
	}
}

func TestLoadToolCallDetailReadsInlineSpillsAndReportsMissingOrCorruptFrames(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "hel.sqlite3")
	sessionID := "session-detail"
	stableID := "terminal:parked"
	record := TestSession(sessionID, "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	exitCode := uint32(1)
	full := core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
		TerminalID: "parked",
		Output:     core.NewPackedText(strings.Repeat("captured output\n", 8192)),
		ExitCode:   &exitCode,
	})
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 1
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID:        stableID,
		Position:        1,
		CreatedAtMs:     100,
		LastChangedAtMs: 100,
		Body:            full,
	})
	if err := SaveMaterializedSessionTo(path, &projection); err != nil {
		t.Fatal(err)
	}
	lookup := func() core.ToolCallDetailResult {
		t.Helper()
		result, err := LoadToolCallDetailFrom(path, sessionID, stableID)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if missing, err := LoadToolCallDetailFrom(path, sessionID, "missing"); err != nil || missing != nil {
		t.Fatalf("missing item = %#v, %v", missing, err)
	}
	if got, want := lookup(), core.ToolCallDetailResult(core.ToolCallDetailResultFull{Body: full}); !reflect.DeepEqual(got, want) {
		t.Fatalf("inline detail = %#v, want %#v", got, want)
	}

	spilled, err := SpillAndTrimSettledToolsThroughFrom(path, sessionID, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(spilled) != 1 {
		t.Fatalf("expected one spill, got %d", len(spilled))
	}
	if spilled[0].StableID != stableID {
		t.Fatalf("spilled %s, want %s", spilled[0].StableID, stableID)
	}
	summary := spilled[0].Body
	if !core.TranscriptBodyDetailTrimmed(summary) {
		t.Fatal("the spilled summary is not marked trimmed")
	}
	if got, want := lookup(), core.ToolCallDetailResult(core.ToolCallDetailResultFull{Body: full}); !reflect.DeepEqual(got, want) {
		t.Fatalf("spilled detail = %#v, want %#v", got, want)
	}
	framePath := filepath.Join(directory, "tool-details", "session-detail.mjtd")
	if err := os.WriteFile(framePath, []byte("corrupt spill"), 0o644); err != nil {
		t.Fatal(err)
	}
	unavailable, ok := lookup().(core.ToolCallDetailResultUnavailable)
	if !ok || !reflect.DeepEqual(unavailable.Summary, summary) {
		t.Fatalf("corrupt frame detail = %#v", unavailable)
	}
	if err := os.Remove(framePath); err != nil {
		t.Fatal(err)
	}
	unavailable, ok = lookup().(core.ToolCallDetailResultUnavailable)
	if !ok || !reflect.DeepEqual(unavailable.Summary, summary) || !strings.Contains(unavailable.Reason, ".mjtd") {
		t.Fatalf("missing frame detail = %#v", unavailable)
	}
}

// applyProjectionPageTest is Rust's apply_projection_page_test: apply a page
// at the generation the projection holds now.
func applyProjectionPageTest[T any](path string, sessionID string, fill func(*ProjectionPage) (T, error)) (T, error) {
	var zero T
	connection, err := open(path)
	if err != nil {
		return zero, err
	}
	generation, err := generationWith(connection, sessionID)
	connection.Close()
	if err != nil {
		return zero, err
	}
	return applyProjectionPageTo(path, sessionID, generation, fill)
}

// applyProjectionPageWithTest is Rust's apply_projection_page_with_test.
func applyProjectionPageWithTest[T any](connection *Connection, sessionID string, fill func(*ProjectionPage) (T, error)) (T, error) {
	var zero T
	generation, err := generationWith(connection, sessionID)
	if err != nil {
		return zero, err
	}
	return applyProjectionPageWith(connection, sessionID, generation, fill)
}

// applyProjectionEventTest is Rust's apply_projection_event_test.
func applyProjectionEventTest(path string, sessionID string, ordinal uint64, previous string, digest string, mutation *core.MaterializedSessionMutation) (core.ProjectionApplyOutcome, error) {
	connection, err := open(path)
	if err != nil {
		return 0, err
	}
	generation, err := generationWith(connection, sessionID)
	connection.Close()
	if err != nil {
		return 0, err
	}
	return applyProjectionEventTo(path, sessionID, generation, ordinal, previous, digest, mutation)
}

// installLiveSessionBaselineTest is Rust's install_live_session_baseline_test.
func installLiveSessionBaselineTest(path string, materialized *core.MaterializedSession, baseline *core.LiveSessionBaseline) (bool, error) {
	connection, err := open(path)
	if err != nil {
		return false, err
	}
	generation, err := generationWith(connection, materialized.SessionID)
	connection.Close()
	if err != nil {
		return false, err
	}
	return installLiveSessionBaselineTo(path, materialized, baseline, generation)
}

// repairMaterializedSessionIfCurrentTest is Rust's
// repair_materialized_session_if_current_test.
func repairMaterializedSessionIfCurrentTest(path string, materialized *core.MaterializedSession, ordinal uint64, digest string) (bool, error) {
	connection, err := open(path)
	if err != nil {
		return false, err
	}
	generation, err := generationWith(connection, materialized.SessionID)
	connection.Close()
	if err != nil {
		return false, err
	}
	return repairMaterializedSessionIfCurrentTo(path, materialized, generation, ordinal, digest)
}

func TestProjectionRebuildPreservesMoveOwnedQueue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	record := session("move-queue", "project")
	if err := saveNewSessionTo(path, &record, nil, false, false); err != nil {
		t.Fatal(err)
	}
	accepted := uint64(7)
	original := core.MaterializedQueuedPrompt{
		AcceptedOrdinal: &accepted,
		CommandID:       "queued",
		Kind:            core.QueuedCommandKindPrompt{},
		Content:         []any{map[string]any{"type": "text", "text": "preserved"}},
		QueuedAtMs:      12,
	}
	if err := replaceMaterializedQueuedPromptsIn(path, "move-queue", []core.MaterializedQueuedPrompt{original}); err != nil {
		t.Fatal(err)
	}
	connection, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	projection := core.MaterializedSessionEmpty("move-queue")
	if err := saveMoveMaterializedSessionWith(connection, &projection); err != nil {
		t.Fatal(err)
	}
	queued, err := readMaterializedQueuedPrompts(connection, "move-queue")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(queued, []core.MaterializedQueuedPrompt{original}) {
		t.Fatalf("queue = %+v, want %+v", queued, original)
	}
}

func TestLastCommandResultRoundTripsAndRewindClearsIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mj.sqlite3")
	id := "command-result"
	record := TestSession(id, "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	initial := core.MaterializedSessionEmpty(id)
	if err := SaveMaterializedSessionTo(path, &initial); err != nil {
		t.Fatal(err)
	}
	result := core.CommandResultWorker("clear", core.RelayCommandKindClearContext, core.CommandResultKindSucceeded, nil, nil)
	ordinal := uint64(1)
	result.AcceptedOrdinal = &ordinal
	mutation := core.MaterializedSessionMutation{LastCommandResult: &result}
	if _, err := applyProjectionPageTest(path, id, func(page *ProjectionPage) (struct{}, error) {
		if _, err := page.Apply(1, core.RelayEventGenesisDigest, strings.Repeat("1", 64), &mutation); err != nil {
			return struct{}{}, err
		}
		page.ApplySteering(nil)
		return struct{}{}, nil
	}); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadMaterializedSessionFrom(path, id)
	if err != nil {
		t.Fatal(err)
	}
	if saved == nil || !reflect.DeepEqual(saved.LastCommandResult, &result) {
		t.Fatalf("saved = %+v, want %+v", saved, result)
	}
	initial.LastCommandResult = nil
	if err := SaveMaterializedSessionTo(path, &initial); err != nil {
		t.Fatal(err)
	}
	rewound, err := LoadMaterializedSessionFrom(path, id)
	if err != nil {
		t.Fatal(err)
	}
	if rewound == nil || rewound.LastCommandResult != nil {
		t.Fatalf("rewound = %+v", rewound)
	}
}

func TestSeedMaterializedParkedStateToPreservesPreUpgradeAttention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	const sessionID = "pre-upgrade-park"
	record := TestSession(sessionID, "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	lastActivity := int64(1234)
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.LastActivityAtMs = &lastActivity
	projection.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID:        "turn",
		CompletedOrdinal: 7,
		CompletedAtMs:    100,
		Outcome:          core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
	}
	if err := SaveMaterializedSessionTo(path, &projection); err != nil {
		t.Fatal(err)
	}
	protocol := core.RelayProtocolVersion
	supported := true
	important := core.AssessmentAttentionImportant
	action := core.AssessmentActionAwaitInput
	assessmentMessage := "agent:assessment"
	requestMessage := "agent:request"
	operational := &core.RelayOperationalState{
		RelayProtocolVersion: &protocol,
		AgentCapabilities:    &schema.AgentCapabilities{PromptCapabilities: &schema.PromptCapabilities{Image: &supported}},
		NotificationStack: core.NotificationStack{Revision: 8, Entries: []core.NotificationStackEntry{
			{CompletedOrdinal: 3, CompletedAtMs: 30, Kind: core.NotificationKindImportant, Message: core.EntryMessageNone{}},
			{CompletedOrdinal: 7, CompletedAtMs: 100, Kind: core.NotificationKindNeedsInput, Message: core.EntryMessageFound{Value: requestMessage}},
		}},
		Assessment: &core.TurnAssessment{
			TurnID: "turn", CompletedOrdinal: 7, CompletedAtMs: 100,
			Status: core.StatusAssessed, Attention: &important, Action: &action, QuestionMessage: &assessmentMessage,
			Completion: core.CompletionEvidence{StopReason: "EndTurn"},
		},
		OpenRequest: &core.OpenRequest{
			Question:        core.InferredQuestion{TurnID: "turn", CompletedOrdinal: 7},
			QuestionMessage: &requestMessage,
		},
	}
	if err := SeedMaterializedParkedStateTo(path, sessionID, operational); err != nil {
		t.Fatal(err)
	}
	seeded, err := LoadMaterializedSessionFrom(path, sessionID)
	if err != nil || seeded == nil {
		t.Fatalf("load seeded projection: %#v, %v", seeded, err)
	}
	if seeded.LastActivityAtMs == nil || *seeded.LastActivityAtMs != lastActivity {
		t.Fatalf("last activity = %v, want %d", seeded.LastActivityAtMs, lastActivity)
	}
	if supported := seeded.Configuration.PromptImagesSupported; supported == nil || !*supported {
		t.Fatalf("image support = %v", supported)
	}
	stack := seeded.Configuration.NotificationStack
	if stack == nil || stack.Revision != 8 || !reflect.DeepEqual(stack.Entries, operational.NotificationStack.Entries) {
		t.Fatalf("notification stack = %#v", stack)
	}
	outcome := seeded.LastTurnOutcome
	if outcome == nil || outcome.AssessmentAttention == nil || *outcome.AssessmentAttention != important ||
		outcome.AssessmentAction == nil || *outcome.AssessmentAction != action || outcome.QuestionMessage == nil || *outcome.QuestionMessage != requestMessage || outcome.QuestionDismissed {
		t.Fatalf("outcome = %+v", outcome)
	}

	operational.NotificationStack.Entries = nil
	operational.NotificationStack.Revision = 9
	operational.Assessment = nil
	operational.OpenRequest = nil
	if err := SeedMaterializedParkedStateTo(path, sessionID, operational); err != nil {
		t.Fatal(err)
	}
	cleared, err := LoadMaterializedSessionFrom(path, sessionID)
	if err != nil || cleared == nil {
		t.Fatalf("load cleared projection: %#v, %v", cleared, err)
	}
	if cleared.Configuration.NotificationStack != nil {
		t.Fatalf("cleared stack = %#v", cleared.Configuration.NotificationStack)
	}
	if cleared.LastActivityAtMs == nil || *cleared.LastActivityAtMs != lastActivity {
		t.Fatalf("last activity after clear = %v", cleared.LastActivityAtMs)
	}
}

func TestSeedMaterializedParkedStateToAppliesQuestionDismissal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	const sessionID = "dismissed-park"
	record := TestSession(sessionID, "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	important := core.AssessmentAttentionImportant
	action := core.AssessmentActionAwaitInput
	message := "agent:question"
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.LastTurnOutcome = &core.MaterializedTurnOutcome{
		CommandID: "turn", CompletedOrdinal: 7, Outcome: core.TurnOutcomeKindCompleted{StopReason: "EndTurn"},
		AssessmentAttention: &important, AssessmentAction: &action, QuestionMessage: &message,
	}
	if err := SaveMaterializedSessionTo(path, &projection); err != nil {
		t.Fatal(err)
	}
	assessment := core.TurnAssessmentPending("turn", 7, 100, core.CompletionEvidence{StopReason: "EndTurn"})
	assessment.Status = core.StatusSuperseded
	assessment.Reason = "question_dismissed"
	if err := SeedMaterializedParkedStateTo(path, sessionID, &core.RelayOperationalState{Assessment: &assessment}); err != nil {
		t.Fatal(err)
	}
	seeded, err := LoadMaterializedSessionFrom(path, sessionID)
	if err != nil || seeded == nil || seeded.LastTurnOutcome == nil {
		t.Fatalf("load dismissed projection: %#v, %v", seeded, err)
	}
	outcome := seeded.LastTurnOutcome
	if !outcome.QuestionDismissed || outcome.AssessmentAttention != nil || outcome.AssessmentAction != nil || outcome.QuestionMessage != nil {
		t.Fatalf("dismissed outcome = %+v", outcome)
	}
}
