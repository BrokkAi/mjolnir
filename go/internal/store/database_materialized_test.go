// Port of the tests in mj-store/src/database/materialized.rs.

package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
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

// installLiveSessionBaselineOverHistoryTest installs a live-baseline cut
// over existing history at the path's current generation.
func installLiveSessionBaselineOverHistoryTest(path string, materialized *core.MaterializedSession, baseline *core.LiveSessionBaseline, previous core.RelayCursor) (bool, error) {
	connection, err := open(path)
	if err != nil {
		return false, err
	}
	generation, err := generationWith(connection, materialized.SessionID)
	if closeErr := connection.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	return installLiveSessionBaselineOverHistoryTo(path, materialized, baseline, generation, previous)
}

// The over-history install refuses any stored cursor other than the
// expected previous one, and installs atomically over the expected cursor,
// keeping the existing transcript items.
func TestLiveBaselineOverHistoryInstallsOnlyOverTheExpectedCursor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	record := session("over-history", "project")
	if err := saveNewSessionTo(path, &record, nil, false, false); err != nil {
		t.Fatal(err)
	}
	existing := core.MaterializedSessionEmpty("over-history")
	existing.AppliedEventOrdinal = 2
	existing.AppliedEventDigest = EventDigest(2)
	existing.ActiveTurn = &core.MaterializedTurn{CommandID: "turn-1", TurnStartPosition: 2, StartedAtMs: 20}
	existing.Transcript = []*core.TranscriptItem{
		{
			StableID:        "system:warning:before",
			Position:        1,
			CreatedAtMs:     10,
			LastChangedAtMs: 10,
			Body:            core.TranscriptBodySystem{Text: "warning: before"},
		},
		{
			StableID:                  "agent:stream",
			Position:                  2,
			LatestContentEventOrdinal: dtPtr(uint64(2)),
			CreatedAtMs:               20,
			LastChangedAtMs:           20,
			Body:                      core.TranscriptBodyAgent{Chunks: []json.RawMessage{dtAgentText(t, "partial")}, Streaming: true},
		},
		{
			StableID:        "thought:stream",
			Position:        2,
			CreatedAtMs:     20,
			LastChangedAtMs: 20,
			Body:            core.TranscriptBodyThought{Chunks: []json.RawMessage{dtAgentText(t, "reasoning")}, Streaming: true},
		},
		{
			StableID:        "tool:call-1",
			Position:        2,
			CreatedAtMs:     20,
			LastChangedAtMs: 20,
			Body:            core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"call-1","title":"Read","kind":"read","status":"in_progress"}`))},
		},
	}
	if err := SaveMaterializedSessionTo(path, &existing); err != nil {
		t.Fatal(err)
	}
	// A native-agent replay the stored projection left open: marker plus a
	// staging row the baseline does not carry. The cut skips its commit, so
	// the install must clear it rather than keep routing to staging.
	staleChild := core.NativeAgent{
		OwnerSessionID: "over-history",
		SessionID:      "stale-child",
		Name:           "stale",
		Task:           "work",
		Capabilities:   core.NativeAgentCapabilities{},
		State:          core.NativeAgentStateRunning,
	}
	{
		connection, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = connection.Close() }()
		if _, err := connection.Exec("INSERT INTO native_agent_replay(owner) VALUES (?1)", "over-history"); err != nil {
			t.Fatal(err)
		}
		staleCursor := core.RelayCursor{Ordinal: 2, Digest: EventDigest(2)}
		if err := seedAdoptedNativeAgents(connection, "over-history", []core.NativeAgent{staleChild}, &staleCursor, 1); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := core.NewRelaySnapshot("over-history")
	state := snapshot.OperationalState()
	state.LatestOrdinal = 3
	state.LatestDigest = EventDigest(3)
	state.NativeAgents = []core.NativeAgent{{
		OwnerSessionID: "over-history",
		SessionID:      "committed-child",
		Name:           "committed",
		Task:           "work",
		Capabilities:   core.NativeAgentCapabilities{},
		State:          core.NativeAgentStateCompleted,
	}}
	baseline := core.LiveSessionBaseline{
		State:                   state,
		DeliveredInitialPrompts: []core.LiveQueuedCommand{},
		Queue:                   []core.LiveQueuedCommand{},
		Questions:               []core.ElicitationRequest{},
	}
	advanced, err := transcript.AdvanceMaterializedSessionPastUnreadableHistory(&existing, &baseline, 3, 3)
	if err != nil {
		t.Fatal(err)
	}
	wrong := core.RelayCursor{Ordinal: 2, Digest: EventDigest(99)}
	if installed, err := installLiveSessionBaselineOverHistoryTest(path, &advanced, &baseline, wrong); err != nil || installed {
		t.Fatalf("wrong previous cursor: installed=%v err=%v, want refusal", installed, err)
	}
	stored, err := LoadMaterializedSessionFrom(path, "over-history")
	if err != nil || stored == nil || stored.AppliedEventOrdinal != 2 {
		t.Fatalf("refusal rewrote the projection: %+v, %v", stored, err)
	}
	previous := core.RelayCursor{Ordinal: 2, Digest: EventDigest(2)}
	if installed, err := installLiveSessionBaselineOverHistoryTest(path, &advanced, &baseline, previous); err != nil || !installed {
		t.Fatalf("expected cursor: installed=%v err=%v", installed, err)
	}
	stored, err = LoadMaterializedSessionFrom(path, "over-history")
	if err != nil || stored == nil {
		t.Fatalf("load installed projection: %v, %v", stored, err)
	}
	if stored.AppliedEventOrdinal != 3 || stored.AppliedEventDigest != EventDigest(3) {
		t.Fatalf("installed cursor = %d/%s, want 3/%s", stored.AppliedEventOrdinal, stored.AppliedEventDigest, EventDigest(3))
	}
	if len(stored.Transcript) != 5 || stored.Transcript[0].StableID != "system:warning:before" {
		t.Fatalf("existing transcript not kept: %+v", stored.Transcript)
	}
	byID := map[string]*core.TranscriptItem{}
	for _, item := range stored.Transcript {
		byID[item.StableID] = item
	}
	// Closing the skipped turn settles what its completion would have: the
	// open streams close and the foreground tool fails.
	if body, ok := byID["agent:stream"].Body.(core.TranscriptBodyAgent); !ok || body.Streaming {
		t.Fatalf("agent stream = %#v, want settled", byID["agent:stream"].Body)
	}
	if body, ok := byID["thought:stream"].Body.(core.TranscriptBodyThought); !ok || body.Streaming {
		t.Fatalf("thought stream = %#v, want settled", byID["thought:stream"].Body)
	}
	if body, ok := byID["tool:call-1"].Body.(core.TranscriptBodyTool); !ok {
		t.Fatalf("tool body = %#v", byID["tool:call-1"].Body)
	} else if status, found := body.Call.RawStatus(); !found || status != "failed" {
		t.Fatalf("tool status = %q (found=%v), want failed", status, found)
	}
	if stored.ActiveTurn != nil {
		t.Fatalf("active turn = %+v, want closed", stored.ActiveTurn)
	}
	// The stale replay is gone: no marker, no staging rows, and the
	// baseline's committed child is seeded at the committed generation.
	{
		connection, err := open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = connection.Close() }()
		staging, err := nativeAgentReplayStaging(connection, "over-history")
		if err != nil {
			t.Fatal(err)
		}
		if staging != 0 {
			t.Fatal("stale replay marker survived the over-history install")
		}
		var stagingRows int
		if err := connection.QueryRow("SELECT count(*) FROM native_agents WHERE owner=?1 AND staging=1", "over-history").Scan(&stagingRows); err != nil {
			t.Fatal(err)
		}
		if stagingRows != 0 {
			t.Fatalf("stale staging rows survived: %d", stagingRows)
		}
		var committedRows int
		if err := connection.QueryRow("SELECT count(*) FROM native_agents WHERE owner=?1 AND staging=0 AND child='committed-child'", "over-history").Scan(&committedRows); err != nil {
			t.Fatal(err)
		}
		if committedRows != 1 {
			t.Fatalf("baseline committed child rows = %d, want 1", committedRows)
		}
	}
	notice := stored.Transcript[len(stored.Transcript)-1]
	if notice.StableID != "system:unreadable-history-skipped:3-3" || notice.Position != 3 {
		t.Fatalf("notice = %+v", notice)
	}
	if body, ok := notice.Body.(core.TranscriptBodySystem); !ok || body.Text != "1 event (3) could not be verified and was skipped" {
		t.Fatalf("notice body = %#v", notice.Body)
	}
	// A second install over the same previous cursor refuses: the stored
	// cursor has moved to the cut frontier.
	if installed, err := installLiveSessionBaselineOverHistoryTest(path, &advanced, &baseline, previous); err != nil || installed {
		t.Fatalf("repeat install: installed=%v err=%v, want refusal", installed, err)
	}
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
