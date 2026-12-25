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
		_, err = db.Exec("INSERT INTO api_events(seq, session_id, recorded_at_ms, body) VALUES (?, ?, ?, ?)", i+1, entry.id, 4000, string(body))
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
		('translated', 'notice-session', ?1, 1, ?2),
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

// A preview of a transcript row is worded for the person who runs `mj trace`, as
// the notices beside it are; --json is the same in every language.
func TestWriteTraceWordsTranscriptPreviewsAndKeepsJSONEnglish(t *testing.T) {
	if rerunInIsolatedChild(t, "MJ_TEST_TRACE_TRANSCRIPT_WORDS") {
		return
	}
	// Alone in this process with the fixtures on, as in the tests above.
	core.EnableTestFixtures()
	dir := t.TempDir()
	path := core.DataLayoutAt(dir).Database()
	session := store.CheckpointTestSession("trace-session")
	check(t, store.SaveSessionTo(path, &session))
	words := l10n.Msg("Review failed: %s", "the reviewer stopped")
	peer := core.MailboxEvent{Key: "peer-1", Source: "session_message", Body: core.MailboxEventBodySessionMessage{
		From: core.Sender{Type: core.SenderSession, ID: "peer-id", Title: "Peer"}, Text: "peer text",
	}}
	card := core.DecisionCard{DecisionID: "dec_ship", Headline: "Ship it?", Options: []core.DecisionOption{{ID: "ship", Label: "Ship now"}}}
	decision := core.DecisionResponseMailboxEvent(card, core.DecisionResponseKindOption, "ship", "note text", 900)
	projection := store.MaterializedSession("trace-session")
	projection.AppliedEventOrdinal = 8
	projection.Transcript = []*core.TranscriptItem{
		{StableID: "system:1", Position: 1, CreatedAtMs: 1, LastChangedAtMs: 1, Body: core.TranscriptBodySystem{Text: words.English(), Words: &words}},
		{StableID: core.MessageItemID(peer.Key), Position: 2, CreatedAtMs: 2, LastChangedAtMs: 2, Body: core.TranscriptBodyMessage{Event: &peer}},
		{StableID: "system:3", Position: 3, CreatedAtMs: 3, LastChangedAtMs: 3, Body: core.TranscriptBodySystem{Text: "Settings"}},
		{StableID: core.MessageItemID(decision.Key), Position: 4, CreatedAtMs: 4, LastChangedAtMs: 4, Body: core.TranscriptBodyMessage{Event: &decision}},
		{StableID: "plan:5", Position: 5, CreatedAtMs: 5, LastChangedAtMs: 5, Body: core.TranscriptBodyPlan{Plan: json.RawMessage(`{"entries":[{"content":"one","priority":"medium","status":"completed"},{"content":"two","priority":"medium","status":"in_progress"},{"content":"three","priority":"medium","status":"pending"}]}`)}},
		{StableID: "tool:6", Position: 6, CreatedAtMs: 6, LastChangedAtMs: 6, Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"run","title":"run","status":"completed"}`)), TerminalOutputs: []core.TerminalOutputRecord{{TerminalID: "a", ExitCode: new(uint32), Truncated: true}}}},
		{StableID: "terminal_output:7", Position: 7, CreatedAtMs: 7, LastChangedAtMs: 7, Body: core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{TerminalID: "b", Signal: new("TERM")})},
		{StableID: "tool:8", Position: 8, CreatedAtMs: 8, LastChangedAtMs: 8, Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(`{"title":123}`))}},
	}
	check(t, store.SaveMaterializedSessionTo(path, &projection))
	previous := l10n.Active()
	t.Cleanup(func() { l10n.Configure(string(previous)) })
	trace := func(language string, asJSON bool) string {
		l10n.Configure(language)
		var output bytes.Buffer
		check(t, writeTrace(&output, dir, "trace-session", asJSON))
		return output.String()
	}
	english := trace("en", true)
	if !strings.Contains(english, `"text":"Review failed: the reviewer stopped"`) {
		t.Fatalf("JSON lacks the stored line: %s", english)
	}
	for language, want := range map[string][]string{
		"en":    {"#1 system Review failed: the reviewer stopped", "#2 message Message from Peer peer text", "#3 system Settings", "#4 message Message from the user Decision ", "#5 plan [completed] one [running] two [pending] three", "exited 0 · output truncated", "killed by TERM", "[invalid tool call]"},
		"fr":    {"#1 system Échec de la relecture : the reviewer stopped", "#2 message Message de Peer peer text", "#3 system Settings", "#4 message Message de l'utilisateur Decision ", "#5 plan [terminée] one [en cours] two [en attente] three", "code de sortie 0 · sortie tronquée", "arrêté par TERM", "[appel d'outil invalide]"},
		"es":    {"#1 system Revisión fallida: the reviewer stopped", "#2 message Mensaje de Peer peer text", "#3 system Settings", "#4 message Mensaje del usuario Decision ", "#5 plan [completado] one [en curso] two [pendiente] three", "código de salida 0 · salida truncada", "terminado por TERM", "[llamada a herramienta no válida]"},
		"pt-BR": {"#1 system Falha na revisão: the reviewer stopped", "#2 message Mensagem de Peer peer text", "#3 system Settings", "#4 message Mensagem do usuário Decision ", "#5 plan [concluída] one [em andamento] two [pendente] three", "código de saída 0 · saída truncada", "encerrado por TERM", "[chamada de ferramenta inválida]"},
	} {
		text := trace(language, false)
		for _, preview := range want {
			if !strings.Contains(text, preview) {
				t.Errorf("%s: the text output lacks %q: %s", language, preview, text)
			}
		}
		if got := trace(language, true); got != english {
			t.Errorf("%s: JSON is %s, want the English output %s", language, got, english)
		}
	}
}
