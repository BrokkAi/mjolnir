package sessionruntime

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/schema"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestCompactToolActionMetadataRoundTripsThroughCheckpoint(t *testing.T) {
	zero := int64(0)
	exit := int64(9)
	signal := "SIGKILL"
	preview := "go test ./..."
	presentation := core.DefaultToolCallPresentation()
	presentation.DurationMs = &zero
	presentation.ExitCode = &exit
	presentation.Signal = &signal
	presentation.CommandPreview = &preview
	body := core.TranscriptBodyTool{
		Call:         core.OpaqueToolCallFromValue(json.RawMessage(`{"toolCallId":"archive","title":"go test","kind":"execute","status":"failed"}`)),
		Presentation: &presentation,
	}
	projection := core.MaterializedSessionEmpty("archive-actions")
	projection.AppliedEventOrdinal = 1
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	lastActivity := int64(10)
	projection.LastActivityAtMs = &lastActivity
	projection.Transcript = []*core.TranscriptItem{{StableID: "tool:archive", Position: 1, CreatedAtMs: 10, LastChangedAtMs: 10, Body: body}}
	path := filepath.Join(t.TempDir(), "session.hel.zip")
	if _, err := checkpoint.WriteArchiveAtomic(path, toolDetailCheckpointInput(t, &projection)); err != nil {
		t.Fatal(err)
	}
	archive, err := checkpoint.ReadArchiveVerified(path)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := archive.CanonicalSession()
	if err != nil {
		t.Fatal(err)
	}
	got := canonical.Transcript[0].Body.(core.CanonicalTranscriptBodyTool).Presentation
	if got.ExitCode == nil || *got.ExitCode != exit || got.Signal == nil || *got.Signal != signal ||
		got.DurationMs == nil || *got.DurationMs != 0 || got.CommandPreview == nil || *got.CommandPreview != preview {
		t.Fatalf("archived presentation = %#v", got)
	}
}

func TestLateToolDetailHydrationPreservesFrozenDuration(t *testing.T) {
	const child = "MJ_TEST_TOOL_ACTION_HYDRATION"
	if !smIsChild(child) {
		smRunInIsolatedChild(t, child, "TestLateToolDetailHydrationPreservesFrozenDuration")
		return
	}
	for _, frozen := range []*int64{nil, int64Pointer(0)} {
		t.Run(map[bool]string{true: "zero", false: "nil"}[frozen != nil], func(t *testing.T) {
			writer := store.InstallIsolatedTestWriter()
			defer writer.Shutdown()
			sessionID := "hydrate-actions"
			record := store.TestSession(sessionID, "project")
			if err := store.SaveSession(&record); err != nil {
				t.Fatal(err)
			}
			presentation := core.DefaultToolCallPresentation()
			projection := core.MaterializedSessionEmpty(sessionID)
			projection.AppliedEventOrdinal = 1
			projection.AppliedEventDigest = strings.Repeat("a", 64)
			projection.Transcript = []*core.TranscriptItem{{
				StableID: "tool:hydrate", Position: 1, CreatedAtMs: 100, LastChangedAtMs: 100,
				Body: core.TranscriptBodyTool{
					Call: core.OpaqueToolCallFromValue(mustJSON(t, map[string]any{
						"toolCallId": "hydrate", "title": "bash", "kind": "execute", "status": "completed",
						"rawInput": map[string]any{"command": "cargo test"},
						"content":  []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": strings.Repeat("output\n", 4096)}}},
					})),
					Presentation: &presentation,
				},
			}}
			if err := store.SaveMaterializedSession(&projection); err != nil {
				t.Fatal(err)
			}
			spilled, err := store.SpillAndTrimSettledToolsThrough(sessionID, 1)
			if err != nil || len(spilled) != 1 {
				t.Fatalf("spilled = %d, %v", len(spilled), err)
			}
			compact, err := store.LoadMaterializedSession(sessionID)
			if err != nil || compact == nil {
				t.Fatalf("load compact projection: %v", err)
			}
			compactTool := compact.Transcript[0].Body.(core.TranscriptBodyTool)
			compactTool.Presentation.DurationMs = frozen
			exit, signal := int64(17), "SIGTERM"
			compactTool.Presentation.ExitCode, compactTool.Presentation.Signal = &exit, &signal
			compact.Transcript[0].Body = compactTool
			update := schema.ToolCallUpdate{ToolCallID: "hydrate"}
			events := []core.RelayEvent{{Observation: core.RelayObservationSessionUpdate{Update: schema.SessionUpdate{
				Kind: schema.SessionUpdateKindToolCallUpdate, ToolCallUpdate: &update,
			}}}}
			hydrated, err := hydrateReferencedToolDetails(compact, events)
			if err != nil {
				t.Fatal(err)
			}
			full := compact.Transcript[0].Body.(core.TranscriptBodyTool)
			if full.Presentation.ExitCode == nil || *full.Presentation.ExitCode != 17 || full.Presentation.Signal == nil || *full.Presentation.Signal != "SIGTERM" {
				t.Fatalf("outcome = %#v", full.Presentation)
			}
			switch {
			case frozen == nil && full.Presentation.DurationMs != nil:
				t.Fatalf("duration = %v, want nil", *full.Presentation.DurationMs)
			case frozen != nil && (full.Presentation.DurationMs == nil || *full.Presentation.DurationMs != 0):
				t.Fatalf("duration = %v, want zero", full.Presentation.DurationMs)
			}
			if len(hydrated) != 1 {
				t.Fatalf("hydrated = %d items", len(hydrated))
			}
		})
	}
}

func int64Pointer(value int64) *int64 { return &value }
