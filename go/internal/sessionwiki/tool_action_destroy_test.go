package sessionwiki

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestIndexBeforeDestroyCapturesSameSecondSettlement(t *testing.T) {
	TagsTestingLock(t)
	index := TagsTestingIsolatedIndex(t)
	t.Setenv("MJ_DATA_DIR", t.TempDir())
	t.Setenv("MJ_CONFIG_DIR", t.TempDir())
	writer := store.InstallIsolatedTestWriter()
	defer writer.Shutdown()
	sessionID := "same-second-settlement"
	record := store.TestSession(sessionID, "project")
	if err := store.SaveSession(&record); err != nil {
		t.Fatal(err)
	}
	at := int64(1_900_000_000_000)
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 1
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	projection.LastActivityAtMs = &at
	projection.Transcript = []*core.TranscriptItem{{
		StableID: "tool:same", Position: 1, CreatedAtMs: at, LastChangedAtMs: at,
		Body: core.TranscriptBodyTool{Call: core.OpaqueToolCallFromValue(json.RawMessage(
			`{"toolCallId":"same","title":"cargo test","kind":"execute","status":"in_progress","rawInput":{"command":"cargo test"}}`,
		))},
	}}
	if err := store.SaveMaterializedSession(&projection); err != nil {
		t.Fatal(err)
	}
	captured, err := captureSessions([]string{sessionID})
	if err != nil || len(captured) != 1 {
		t.Fatalf("captured = %d, %v", len(captured), err)
	}
	if err := writeCaptured(captured); err != nil {
		t.Fatal(err)
	}

	// Model the old snapshot being archived by a normal sync before the
	// deferred destroy write retries in the same token second.
	if _, err := index.Exec(`INSERT OR REPLACE INTO archive
        (session_id, path, mtime, size, tool, project, title, started, ended, msg_count, kind, transcript, touched, archived_at)
        SELECT session_id, path, mtime, size, tool, project, title, started, ended, msg_count, kind, '[]', '[]', datetime('now') FROM files WHERE session_id = ?1`, captured[0].session.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := index.Exec(`UPDATE files SET archived_at = datetime('now') WHERE session_id = ?1`, captured[0].session.ID); err != nil {
		t.Fatal(err)
	}

	zero := int64(0)
	lines := uint64(1)
	isError := false
	preview := "cargo test"
	presentation := core.DefaultToolCallPresentation()
	presentation.OutputLineCount = &lines
	presentation.OutputIsError = &isError
	presentation.ExitCode = &zero
	presentation.DurationMs = &zero
	presentation.CommandPreview = &preview
	projection.Transcript[0].LastChangedAtMs = at
	projection.Transcript[0].Body = core.TranscriptBodyTool{
		Call: core.OpaqueToolCallFromValue(json.RawMessage(
			`{"toolCallId":"same","title":"cargo test","kind":"execute","status":"completed","rawInput":{"command":"cargo test"},"rawOutput":{"exit_code":0}}`,
		)),
		Presentation: &presentation,
	}
	if err := store.SaveMaterializedSession(&projection); err != nil {
		t.Fatal(err)
	}
	release := make(chan struct{})
	defer close(release)
	outcome := indexBeforeDestroyWith(context.Background(), func() error { <-release; return nil }, 0, func() ([]capturedSession, error) { return captureSessions([]string{sessionID}) }, 0)
	if _, ok := outcome.(IndexedBeforeDestroyWrittenDirectly); !ok {
		t.Fatalf("outcome = %#v", outcome)
	}
	var exitCode, duration int64
	if err := index.QueryRow(`SELECT exit_code, duration_ms FROM mj_tool_actions WHERE session_id = ?1`,
		captured[0].session.ID).Scan(&exitCode, &duration); err != nil {
		t.Fatal(err)
	}
	if exitCode != 0 || duration != 0 {
		t.Fatalf("exit=%d duration=%d", exitCode, duration)
	}
}
