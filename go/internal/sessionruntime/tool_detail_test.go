// Tests of mj-session-runtime/src/tool_detail.rs (its `#[cfg(test)]` module).

package sessionruntime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
)

func toolDetailCheckpointInput(t *testing.T, projection *core.MaterializedSession) *checkpoint.ArchiveInput {
	t.Helper()
	canonical, err := transcript.CanonicalSessionFromMaterialized(projection)
	if err != nil {
		t.Fatal(err)
	}
	return &checkpoint.ArchiveInput{
		Session: core.SessionManifest{
			ID:              projection.SessionID,
			Title:           "Legacy session",
			HarnessKind:     core.HarnessKindCodex,
			ProfileID:       "codex",
			NativeSessionID: "native",
			CreatedAt:       "2026-08-09T10:00:00Z",
			CheckpointedAt:  "2026-08-09T10:05:00Z",
			HelVersion:      "0.1.0",
			RelayVersion:    "0.1.0",
			AdapterVersion:  "0.1.0",
		},
		Target: core.TargetManifest{
			TemplateID: "local",
			TargetKind: "local_bare",
			Details:    map[string]string{},
		},
		Bundle: core.BundleManifest{
			ID:                "project",
			PrimaryRepository: "project",
		},
		CanonicalSession: canonical,
		NativeArtifacts:  []core.NativeArtifact{},
		Repositories:     []checkpoint.RepositorySnapshot{},
	}
}

func TestToolCallDetailRestoresLegacyTrimmedItemFromNewestVerifiedCheckpoint(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "hel.sqlite3")
	sessionsDir := filepath.Join(root, "sessions")
	if err := os.Mkdir(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionID := "session-legacy-detail"
	stableID := "terminal:legacy"
	record := store.TestSession(sessionID, "project")
	if err := store.SaveSessionTo(dbPath, &record); err != nil {
		t.Fatal(err)
	}
	exitCode := uint32(1)
	body := core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
		TerminalID: "legacy",
		Output:     core.NewPackedText(strings.Repeat("legacy output\n", 8192)),
		Truncated:  false,
		ExitCode:   &exitCode,
		Signal:     nil,
	})
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 2
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	lastActivity := int64(100)
	projection.LastActivityAtMs = &lastActivity
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID:                  stableID,
		Position:                  1,
		LatestContentEventOrdinal: nil,
		CreatedAtMs:               100,
		LastChangedAtMs:           100,
		Body:                      body,
	})
	secondID := "terminal:second"
	secondBody := core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
		TerminalID: "second", Output: core.NewPackedText(strings.Repeat("second output\n", 8192)),
	})
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID: secondID, Position: 2, CreatedAtMs: 101, LastChangedAtMs: 101, Body: secondBody,
	})
	input := toolDetailCheckpointInput(t, &projection)
	archivePath := func(frontier int) string {
		return filepath.Join(sessionsDir, fmt.Sprintf("%s-%d-archive-%s.hel.zip", sessionID, frontier, strings.Repeat("1", 32)))
	}
	if _, err := checkpoint.WriteArchiveAtomic(archivePath(2), input); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(archivePath(4), []byte("corrupt newer checkpoint"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Model a row already compacted when migration 152 added nullable
	// spill pointers. Its only full copy is in the canonical archive.
	compacted := *projection.Transcript[0]
	if !transcript.CompactTranscriptBodyForRetention(&compacted.Body) {
		t.Fatal("the terminal output was not compacted")
	}
	projection.Transcript[0] = &compacted
	summary := compacted.Body
	if err := store.SaveMaterializedSessionTo(dbPath, &projection); err != nil {
		t.Fatal(err)
	}
	lookup := func() core.ToolCallDetailResult {
		t.Helper()
		result, err := LoadToolCallDetailWithCheckpointFallbackFrom(context.Background(), dbPath, sessionsDir, sessionID, stableID)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if got, want := lookup(), core.ToolCallDetailResult(core.ToolCallDetailResultFull{Body: body}); !reflect.DeepEqual(got, want) {
		t.Fatalf("detail = %#v, want %#v", got, want)
	}
	selected := map[string]struct{}{stableID: {}, secondID: {}, "missing": {}}
	items, err := LoadCheckpointToolDetails(sessionsDir, sessionID, selected, &core.RelayCursor{Ordinal: 2, Digest: strings.Repeat("a", 64)})
	if err != nil || len(items) != 2 || !reflect.DeepEqual(items[stableID].Body, body) || !reflect.DeepEqual(items[secondID].Body, secondBody) {
		t.Fatalf("checkpoint details = %#v, %v", items, err)
	}
	// The item identity and millisecond timestamps are unchanged, but the
	// relay frontier independently guards the ordinal and digest.
	conn, err := store.OpenConnection(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	setFrontier := func(ordinal uint64, digest string) {
		t.Helper()
		if _, err := conn.Exec(`UPDATE materialized_sessions SET applied_event_ordinal=?1,applied_event_digest=?2 WHERE session_id=?3`, ordinal, digest, sessionID); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		ordinal uint64
		digest  string
	}{
		{3, strings.Repeat("a", 64)},
		{2, strings.Repeat("b", 64)},
	} {
		setFrontier(tc.ordinal, tc.digest)
		if _, ok := lookup().(core.ToolCallDetailResultUnavailable); !ok {
			t.Fatalf("frontier %d/%s returned stale detail", tc.ordinal, tc.digest)
		}
		items, err := LoadCheckpointToolDetails(sessionsDir, sessionID, selected, &core.RelayCursor{Ordinal: tc.ordinal, Digest: tc.digest})
		if err != nil || len(items) != 0 {
			t.Fatalf("frontier %d/%s returned stale trace: %#v %v", tc.ordinal, tc.digest, items, err)
		}
	}
	// A verified newer checkpoint is authoritative even when it only
	// carries the compacted row itself.
	projection.AppliedEventOrdinal = 3
	canonical, err := transcript.CanonicalSessionFromMaterialized(&projection)
	if err != nil {
		t.Fatal(err)
	}
	input.CanonicalSession = canonical
	if _, err := checkpoint.WriteArchiveAtomic(archivePath(3), input); err != nil {
		t.Fatal(err)
	}
	setFrontier(3, strings.Repeat("a", 64))
	want := core.ToolCallDetailResult(core.ToolCallDetailResultUnavailable{
		Summary: summary,
		Reason:  "full tool detail is not stored locally",
	})
	if got := lookup(); !reflect.DeepEqual(got, want) {
		t.Fatalf("detail = %#v, want %#v", got, want)
	}
	items, err = LoadCheckpointToolDetails(sessionsDir, sessionID, selected, &core.RelayCursor{Ordinal: 3, Digest: strings.Repeat("a", 64)})
	if err != nil || len(items) != 1 || !reflect.DeepEqual(items[secondID].Body, secondBody) {
		t.Fatalf("newest checkpoint details = %#v, %v", items, err)
	}
}

func TestToolCallDetailSkipsSpillingLegacyToolAndRestoresFullLegacyArchive(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "hel.sqlite3")
	sessionsDir := filepath.Join(root, "sessions")
	if err := os.Mkdir(sessionsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sessionID := "legacy-session"
	stableID := "tool:legacy"
	record := store.TestSession(sessionID, "project")
	if err := store.SaveSessionTo(dbPath, &record); err != nil {
		t.Fatal(err)
	}

	oldText := "old\n"
	diff := schema.Diff{Path: "notes.txt", NewText: "new\n", OldText: &oldText}
	if !core.CompactDiff(&diff) {
		t.Fatal("the diff was not compacted")
	}
	source := strings.Repeat("legacy edit input\n", 512)
	status := schema.ToolCallStatusCompleted
	call := schema.ToolCall{
		ToolCallID: "legacy",
		Title:      "Edit notes.txt",
		Status:     &status,
		RawInput:   mustJSON(t, map[string]any{"path": "notes.txt", "input": source}),
		Content:    []schema.ToolCallContent{{Kind: schema.ToolCallContentKindDiff, Diff: &diff}},
	}
	presentation := core.DefaultToolCallPresentation()
	presentation.Source = core.NewPackedText(source)
	presentation.SourceKind = core.ToolSummarySourceKindRawInput
	presentation.Summary = "Edit notes.txt"
	full := core.TranscriptBodyTool{
		Call: core.OpaqueToolCallFromValue(mustJSON(t, call)),
		// Rust's empty Vecs; the Go decoder reads an absent list as nil.
		TerminalOutputs: nil,
		TerminalRefs:    nil,
		Presentation:    &presentation,
	}
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 2
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	lastActivity := int64(100)
	projection.LastActivityAtMs = &lastActivity
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID:        stableID,
		Position:        1,
		CreatedAtMs:     100,
		LastChangedAtMs: 100,
		Body:            full,
	})
	legacyArchive := filepath.Join(sessionsDir, sessionID+".hel.zip")
	if _, err := checkpoint.WriteArchiveAtomic(legacyArchive, toolDetailCheckpointInput(t, &projection)); err != nil {
		t.Fatal(err)
	}

	if !core.DropPatchText(&diff) {
		t.Fatal("the patch text was not dropped")
	}
	call.Content = []schema.ToolCallContent{{Kind: schema.ToolCallContentKindDiff, Diff: &diff}}
	var compacted map[string]json.RawMessage
	if err := json.Unmarshal(mustJSON(t, call), &compacted); err != nil {
		t.Fatal(err)
	}
	if _, present := compacted["rawInput"]; !present {
		t.Fatal("the compacted call has no rawInput to remove")
	}
	delete(compacted, "rawInput")
	trimmed := *projection.Transcript[0]
	trimmedTool := full
	trimmedTool.Call = core.OpaqueToolCallFromValue(mustJSON(t, compacted))
	trimmed.Body = trimmedTool
	projection.Transcript[0] = &trimmed
	if err := store.SaveMaterializedSessionTo(dbPath, &projection); err != nil {
		t.Fatal(err)
	}

	spilled, err := store.SpillAndTrimSettledToolsThroughFrom(dbPath, sessionID, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(spilled) != 0 {
		t.Fatalf("spilled = %#v, want none", spilled)
	}
	if _, err := os.Stat(filepath.Join(root, "tool-details")); !os.IsNotExist(err) {
		t.Fatalf("tool-details exists or cannot be inspected: %v", err)
	}
	local, err := store.LoadToolCallDetailFrom(dbPath, sessionID, stableID)
	if err != nil {
		t.Fatal(err)
	}
	wantLocal := core.ToolCallDetailResult(core.ToolCallDetailResultUnavailable{
		Summary: projection.Transcript[0].Body,
		Reason:  "full tool detail is not stored locally",
	})
	if !reflect.DeepEqual(local, wantLocal) {
		t.Fatalf("local detail = %#v, want %#v", local, wantLocal)
	}
	got, err := LoadToolCallDetailWithCheckpointFallbackFrom(context.Background(), dbPath, sessionsDir, sessionID, stableID)
	if err != nil {
		t.Fatal(err)
	}
	if want := core.ToolCallDetailResult(core.ToolCallDetailResultFull{Body: full}); !reflect.DeepEqual(got, want) {
		t.Fatalf("detail = %#v, want %#v", got, want)
	}
}

func mustJSON(t *testing.T, value any) json.RawMessage {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestToolCallDetailCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := LoadToolCallDetailWithCheckpointFallbackFrom(ctx, "missing", "missing", "session", "tool"); !errors.Is(err, context.Canceled) {
		t.Fatalf("local lookup: %v", err)
	}
	if _, err := checkpointToolDetail(ctx, "missing", "missing", "session", "tool"); !errors.Is(err, context.Canceled) {
		t.Fatalf("checkpoint lookup: %v", err)
	}
}
