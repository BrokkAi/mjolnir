package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/logfmt"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestWriteTraceInterleavesSessionHistoryAndLogs(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_TRACE_INTERLEAVES") {
		return
	}
	// This process runs this test alone. With the fixtures on, the store
	// closes a connection it read through instead of keeping it idle;
	// Windows cannot remove a store that is still open with the test's
	// directory.
	core.EnableTestFixtures()
	dir := t.TempDir()
	layout := core.DataLayoutAt(dir)
	for _, id := range []string{"session-1", "session-2"} {
		session := store.CheckpointTestSession(id)
		check(t, store.SaveSessionTo(layout.Database(), &session))
		projection := store.MaterializedSession(id)
		projection.Transcript = projection.Transcript[:2]
		for _, item := range projection.Transcript {
			item.CreatedAtMs = 1000
			item.LastChangedAtMs = 1000
		}
		if id == "session-2" {
			projection.Transcript[0].Body = core.TranscriptBodyUser{Content: []json.RawMessage{json.RawMessage(`{"type":"text","text":"private transcript"}`)}}
		}
		check(t, store.SaveMaterializedSessionTo(layout.Database(), &projection))
	}

	db, err := store.OpenConnection(layout.Database())
	check(t, err)
	_, err = db.Exec("DELETE FROM api_events")
	check(t, err)
	for i, entry := range []struct{ id, message string }{
		{"session-1", "first event"}, {"session-2", "private event"}, {"session-1", "second event"},
	} {
		body, err := core.MarshalApiEventData(core.ApiEventDataSessionFault{Reason: core.OutcomeReasonStartupFailed, Message: entry.message})
		check(t, err)
		_, err = db.Exec("INSERT INTO api_events(seq, session_id, recorded_at_ms, body) VALUES ($1, $2, $3, $4)", i+1, entry.id, 4000, string(body))
		check(t, err)
	}
	_, err = db.Exec(`INSERT INTO session_notices(command_id, session_id, text, created_at_ms) VALUES
		('notice-1', 'session-1', 'notice text', 2000),
		('notice-0', 'session-1', 'second notice', 2000),
		('notice-2', 'session-2', 'private notice', 2000)`)
	check(t, err)
	check(t, db.Close())

	check(t, os.MkdirAll(layout.LogsDir(), 0o755))
	logName := "mj-daemon-19700101T000000.000Z-42.log"
	var logs bytes.Buffer
	logs.WriteString(core.DiagnosticLogHeader)
	handler, err := logfmt.NewControllerHandler("info", &logs)
	check(t, err)
	for _, entry := range []struct {
		at               int64
		message, session string
	}{
		{2000, "private log", "session-2"},
		{3000, "selected", "session-1"},
		{3500, "private prefix", "session-1-other"},
	} {
		record := slog.NewRecord(time.UnixMilli(entry.at).UTC(), slog.LevelInfo, entry.message, 0)
		record.AddAttrs(slog.String("target", "mj_daemon"), slog.String("session_id", entry.session))
		check(t, handler.Handle(context.Background(), record))
	}
	check(t, os.WriteFile(filepath.Join(layout.LogsDir(), logName), logs.Bytes(), 0o600))

	for _, format := range []struct {
		name string
		json bool
	}{
		{"trace-text", false},
		{"trace-json", true},
	} {
		var output bytes.Buffer
		check(t, writeTrace(&output, dir, "session-1", format.json))
		core.AssertGolden(t, "testdata", format.name, output.String())
	}
}

func TestWriteTraceTranslatesNoticeWords(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_TRACE_NOTICE_WORDS") {
		return
	}
	// Alone in this process with the fixtures on, as in the test above.
	core.EnableTestFixtures()
	dir := t.TempDir()
	path := core.DataLayoutAt(dir).Database()
	session := store.CheckpointTestSession("notice-session")
	check(t, store.SaveSessionTo(path, &session))
	db, err := store.OpenConnection(path)
	check(t, err)
	words := l10n.Msg("Review failed: %s", "the reviewer stopped")
	encoded, err := json.Marshal(words)
	check(t, err)
	_, err = db.Exec(`INSERT INTO session_notices(command_id, session_id, text, created_at_ms, words) VALUES
		('translated', 'notice-session', $1, 1, $2),
		('missing', 'notice-session', 'English without words', 2, NULL),
		('invalid', 'notice-session', 'English with invalid words', 3, 'not json')`, words.English(), string(encoded))
	check(t, err)
	check(t, db.Close())
	previous := l10n.Active()
	l10n.Configure("fr")
	t.Cleanup(func() { l10n.Configure(string(previous)) })
	var text bytes.Buffer
	check(t, writeTrace(&text, dir, "notice-session", false))
	for _, want := range []string{"translated Échec de la relecture : the reviewer stopped", "missing English without words", "invalid English with invalid words"} {
		if !strings.Contains(text.String(), want) {
			t.Fatalf("text output missing %q: %s", want, text.String())
		}
	}
	var output bytes.Buffer
	check(t, writeTrace(&output, dir, "notice-session", true))
	if !strings.Contains(output.String(), `"text":"Review failed: the reviewer stopped"`) || strings.Contains(output.String(), `"words"`) || strings.Contains(output.String(), "Échec de la relecture") {
		t.Fatalf("JSON did not preserve English notice: %s", output.String())
	}
}
