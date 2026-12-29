// Port of the tests in mj-store/src/database/materialized.rs.

package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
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
	interrupt := explain(nextInterruptSQL, "session", core.TurnInterruptedItemPrefix, prefixUpperBound(core.TurnInterruptedItemPrefix), 1, "tool")
	t.Log(interrupt)
	if !strings.Contains(interrupt, "sqlite_autoindex_materialized_transcript_items_1 (session_id=? AND stable_id>? AND stable_id<?)") || strings.Contains(interrupt, "materialized_transcript_position") {
		t.Fatal(interrupt)
	}
	boundary := explain(interruptBoundarySQL, "session", 1, "tool", 10, "marker", core.HarnessTurnItemPrefix, prefixUpperBound(core.HarnessTurnItemPrefix))
	t.Log(boundary)
	if !strings.Contains(boundary, "materialized_transcript_position (session_id=? AND (position,stable_id)>(?,?) AND (position,stable_id)<(?,?))") {
		t.Fatal(boundary)
	}
	pending := explain(pendingToolDetailsSQL, "session", 100, false, 0, "", 33)
	if !strings.Contains(pending, "tool_detail_pending_position") || strings.Contains(pending, "TEMP B-TREE") {
		t.Fatal(pending)
	}
	backfill := explain(toolDetailPageSQL, "session", "last", 33)
	if !strings.Contains(backfill, "SEARCH i USING INDEX") || strings.Contains(backfill, "TEMP B-TREE") {
		t.Fatal(backfill)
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

// A mirror restore drops a captured configuration change only when the
// projection it seeds from already holds the change's outcome. A settlement
// past the projection's frontier, as a projector committing between two
// reads would leave, is not part of that projection.
func TestSettledCommandsAreReadAtTheProjectionFrontier(t *testing.T) {
	const child = "MJ_TEST_SETTLED_COMMANDS_AT_FRONTIER"
	if _, ok := os.LookupEnv(child); !ok {
		targets.NewIsolatedTest(targets.TestName("store", "TestSettledCommandsAreReadAtTheProjectionFrontier")).Env(child, "1").IsolatedStore(t.TempDir()).Run(t)
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	record := session("session", "project")
	if err := SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	db, err := open(DatabasePath())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mailboxTestExec(t, db, `UPDATE materialized_sessions SET applied_event_ordinal=10, applied_event_digest=?1 WHERE session_id='session'`, EventDigest(10))
	mailboxTestExec(t, db, `INSERT INTO materialized_accepted_commands(session_id,command_id,accepted_ordinal,command_digest,terminal_ordinal,discarded,command_kind) VALUES
 ('session','settled',3,'',8,0,'clear_context'),
 ('session','at-frontier',3,'',10,0,'clear_context'),
 ('session','after-frontier',3,'',11,0,'steer'),
 ('session','unsettled',3,'',NULL,0,'steer'),
 ('session','unsettled-b',3,'',NULL,0,'clear_context'),
 ('session','unsettled-unknown-kind',3,'',NULL,0,NULL),
 ('session','unsettled-after-frontier',11,'',NULL,0,'steer'),
 ('session','discarded',3,'',NULL,1,'steer')`)
	ids := []string{"settled", "at-frontier", "after-frontier", "unsettled", "discarded", "unknown"}
	cut, err := LoadMaterializedCut("session", ids)
	if err != nil {
		t.Fatal(err)
	}
	projection, settled := cut.Projection, cut.Settled
	if projection == nil || projection.AppliedEventOrdinal != 10 {
		t.Fatalf("projection = %+v, want frontier 10", projection)
	}
	want := map[string]struct{}{"settled": {}, "at-frontier": {}}
	if !reflect.DeepEqual(settled, want) {
		t.Fatalf("settled = %v, want %v", settled, want)
	}
	// Acceptance order, then ID; a terminal after the frontier is not yet
	// one, and no row without a kind, accepted after the frontier or discarded.
	wantUnfinished := []CutCommand{
		{CommandID: "after-frontier", Kind: core.RelayCommandKindSteer},
		{CommandID: "unsettled", Kind: core.RelayCommandKindSteer},
		{CommandID: "unsettled-b", Kind: core.RelayCommandKindClearContext},
	}
	if !reflect.DeepEqual(cut.Unfinished, wantUnfinished) {
		t.Fatalf("unfinished = %v, want %v", cut.Unfinished, wantUnfinished)
	}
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
	words := l10n.Msg("worker restarted while the ACP command was in flight; it was not replayed")
	message := words.English()
	result := core.CommandResultWorker("clear", core.RelayCommandKindClearContext, core.CommandResultKindFailed, nil, &message)
	ordinal := uint64(1)
	result.AcceptedOrdinal, result.Words = &ordinal, &words
	mutation := core.MaterializedSessionMutation{LastCommandResult: &result}
	if _, err := applyProjectionPageTest(path, id, func(page *ProjectionPage) (struct{}, error) {
		if _, err := page.Apply(1, core.RelayEventGenesisDigest, strings.Repeat("1", 64), &mutation); err != nil {
			return struct{}{}, err
		}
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
	// Saved whole, the result reads the same. The words are beside it in the
	// column and not in the session's JSON, which older terminals read strictly.
	if err := SaveMaterializedSessionTo(path, saved); err != nil {
		t.Fatal(err)
	}
	if saved, err = LoadMaterializedSessionFrom(path, id); err != nil || !reflect.DeepEqual(saved.LastCommandResult, &result) {
		t.Fatalf("saved whole = %+v (%v), want %+v", saved, err, result)
	}
	if header, err := json.Marshal(saved); err != nil || strings.Contains(string(header), `"words"`) {
		t.Fatalf("the session's JSON is %s (%v), want it without words", header, err)
	}
	// An older build that replaces the message leaves none of these words, and
	// one that kept them beside another message does not make them count.
	column, err := commandResultColumn(&result)
	if err != nil {
		t.Fatal(err)
	}
	stale := strings.Replace(column.(string), message, "another reason", 1)
	unreadable := `{"owner":"worker","command_id":"clear","command_kind":"clear_context","outcome":"failed","message":"m","words":7}`
	for _, body := range []string{stale, unreadable} {
		if read, err := parseCommandResult(&body); err != nil || read.Words != nil || read.Message == nil {
			t.Fatalf("%s reads %+v (%v), want its message and no words", body, read, err)
		}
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

func TestTurnSelectionIdentitySurvivesProjectionPageReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "identity.sqlite3")
	id := "identity-pages"
	record := TestSession(id, "project")
	if err := SaveSessionTo(path, &record); err != nil {
		t.Fatal(err)
	}
	initial := core.MaterializedSessionEmpty(id)
	if err := SaveMaterializedSessionTo(path, &initial); err != nil {
		t.Fatal(err)
	}
	configuration := core.SessionConfiguration{Values: map[string]any{"model": "opus"}, ModelIdentity: &core.SessionModelIdentity{Value: "opus", Identity: "claude-opus-5-5"}}
	first := core.MaterializedSessionMutation{Configuration: &configuration}
	digest := strings.Repeat("1", 64)
	if _, err := applyProjectionPageTest(path, id, func(page *ProjectionPage) (struct{}, error) {
		_, err := page.Apply(1, core.RelayEventGenesisDigest, digest, &first)
		return struct{}{}, err
	}); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadMaterializedSessionFrom(path, id)
	if err != nil {
		t.Fatal(err)
	}
	if loaded == nil || loaded.Configuration.ModelIdentity == nil || *loaded.Configuration.ModelIdentity != *configuration.ModelIdentity {
		t.Fatalf("loaded = %+v", loaded)
	}
	turn := &core.MaterializedTurn{CommandID: "turn", StartedAtMs: 1}
	second := core.MaterializedSessionMutation{ActiveTurn: &turn}
	if _, err := applyProjectionPageTest(path, id, func(page *ProjectionPage) (struct{}, error) {
		_, err := page.Apply(2, digest, strings.Repeat("2", 64), &second)
		return struct{}{}, err
	}); err != nil {
		t.Fatal(err)
	}
	db, err := open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var model, identity string
	if err := db.QueryRow(`SELECT model, model_identity FROM session_turn_selections WHERE session_id=?1 AND command_id='turn'`, id).Scan(&model, &identity); err != nil {
		t.Fatal(err)
	}
	if model != "opus" || identity != "claude-opus-5-5" {
		t.Fatalf("selection = %q %q", model, identity)
	}
}

func TestToolDetailClaimOnlyAppendsTheCurrentSavedVersion(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	dir := dataDirFrom(path)
	const id = "claims"
	record := TestSession(id, "project")
	dtOK(t, SaveSessionTo(path, &record))
	m := core.MaterializedSessionEmpty(id)
	m.AppliedEventOrdinal = 10
	m.AppliedEventDigest = EventDigest(10)
	m.Transcript = []*core.TranscriptItem{toolItem(t, 1, "first", "old", "new")}
	dtOK(t, SaveMaterializedSessionTo(path, &m))
	c := dtOpen(t, path)
	generation := dtMust(generationWith(c, id))
	prep := func() toolDetailBatch { return dtMust(prepareToolDetailBatch(path, id, &generation, 10, nil, 1)) }
	file := dtMust(detailPath(dir, id))
	assertNoAppend := func(batch toolDetailBatch) {
		t.Helper()
		dtEqual(t, len(dtMust(batch.commit(c, dir)).items), 0)
		_, err := os.Stat(file)
		dtTrue(t, os.IsNotExist(err))
	}
	// Keep a preparation snapshot open across an unrelated committed write.
	func() {
		tx, done, err := openReadSnapshot(path)
		dtOK(t, err)
		defer done()
		snapshot := toolDetailBatch{sessionID: id}
		dtOK(t, snapshot.read(tx, 10, nil, 1))
		dtEqual(t, len(snapshot.entries), 1)
		dtEqual(t, dtMust(persistReadReceiptWith(c, "client", record.WorkspaceID, id, 8)), uint64(8))
	}()
	update := func(path string) *core.TranscriptItem {
		it := toolItem(t, 1, path, "old", "new")
		x := dtMust(c.Begin())
		dtOK(t, upsertTranscriptItem(x, id, it))
		dtOK(t, x.Commit())
		return it
	}
	first := prep()
	update("second") // same ID, timestamp and content ordinal
	assertNoAppend(first)
	second := prep()
	dtExec(t, c, "DELETE FROM materialized_transcript_items WHERE session_id=?1", id)
	winner := update("reinserted")
	assertNoAppend(second)
	a, b := prep(), prep()
	dtEqual(t, len(dtMust(a.commit(c, dir)).items), 1)
	size := dtMust(os.Stat(file)).Size()
	dtEqual(t, len(dtMust(b.commit(c, dir)).items), 0)
	dtEqual(t, dtMust(os.Stat(file)).Size(), size)
	dtEqual(t, dtMust(ReadStoredToolDetailFrom(path, id, winner)), winner.Body)
	dtEqual(t, len(prep().entries), 0)
}

func TestToolDetailRechecksTerminalClaimsAndGenerationBeforeAppend(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	const id = "terminal-claims"
	record := TestSession(id, "project")
	dtOK(t, SaveSessionTo(path, &record))
	m := core.MaterializedSessionEmpty(id)
	m.AppliedEventOrdinal = 10
	m.AppliedEventDigest = EventDigest(10)
	m.Transcript = []*core.TranscriptItem{toolItem(t, 1, "file", "old", "new"), {
		StableID: "terminal:x", Position: 2, Body: core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "x", Output: core.NewPackedText(strings.Repeat("line\n", 16384))}),
	}}
	dtOK(t, SaveMaterializedSessionTo(path, &m))
	c := dtOpen(t, path)
	dir := dataDirFrom(path)
	prepare := func() toolDetailBatch { return dtMust(prepareToolDetailBatch(path, id, nil, 10, nil, 2)) }
	pending := func() int { return dtQuery[int](t, c, "SELECT count(*) FROM tool_detail_pending") }
	batch := prepare()
	dtEqual(t, len(batch.entries), 2)
	dtExec(t, c, `INSERT INTO materialized_transcript_items(session_id,stable_id,position,created_at_ms,last_changed_at_ms,body_json,item_kind,settled,update_ordinal)
 VALUES(?1,'tool:hel-terminal:x',3,0,0,'{}','tool',0,3)`, id)
	dtEqual(t, len(dtMust(batch.commit(c, dir)).items), 0)
	dtEqual(t, pending(), 2)
	dtExec(t, c, `UPDATE materialized_transcript_items SET stable_id='tool:other' WHERE stable_id='tool:hel-terminal:x'`)
	dtEqual(t, len(dtMust(batch.commit(c, dir)).items), 1)
	dtEqual(t, pending(), 1)
	dtEqual(t, len(prepare().entries), 0)
	dtExec(t, c, "DELETE FROM materialized_transcript_items WHERE stable_id='tool:other'")
	maintenance := prepare()
	versioned := dtMust(prepareToolDetailBatch(path, id, &maintenance.generation, 10, nil, 2))
	dtExec(t, c, "UPDATE materialized_sessions SET projection_generation=projection_generation+1 WHERE session_id=?1", id)
	dtEqual(t, len(dtMust(maintenance.commit(c, dir)).items), 0)
	_, err := versioned.commit(c, dir)
	var superseded *ProjectionSupersededError
	dtTrue(t, errors.As(err, &superseded))
	dtEqual(t, pending(), 1)
	dtEqual(t, len(dtMust(SpillAndTrimSettledToolsThroughFrom(path, id, 10))), 1)
	dtEqual(t, pending(), 0)
}
