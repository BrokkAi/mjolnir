package store

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestLoadSessionTraceCapturesSpilledDetail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mj.sqlite3")
	const sessionID = "trace-session"
	const stableID = "terminal:trace"
	session := TestSession(sessionID, "project")
	if err := SaveSessionTo(path, &session); err != nil {
		t.Fatal(err)
	}
	full := core.TranscriptBodyTerminalOutputOf(core.TerminalOutputRecord{
		TerminalID: "trace",
		Output:     core.NewPackedText(strings.Repeat("captured output\n", 8192)),
	})
	projection := core.MaterializedSessionEmpty(sessionID)
	projection.AppliedEventOrdinal = 1
	projection.AppliedEventDigest = strings.Repeat("a", 64)
	projection.Transcript = append(projection.Transcript, &core.TranscriptItem{
		StableID: stableID, Position: 1, CreatedAtMs: 100, LastChangedAtMs: 100, Body: full,
	})
	if err := SaveMaterializedSessionTo(path, &projection); err != nil {
		t.Fatal(err)
	}
	if spilled, err := SpillAndTrimSettledToolsThroughFrom(path, sessionID, 1); err != nil || len(spilled) != 1 {
		t.Fatalf("spill: %d items, %v", len(spilled), err)
	}
	trace, err := LoadSessionTrace(path, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if trace.Frontier == nil || trace.Frontier.Ordinal != projection.AppliedEventOrdinal || trace.Frontier.Digest != projection.AppliedEventDigest {
		t.Fatalf("trace frontier: %#v", trace.Frontier)
	}
	if trace.CreatedAt == nil || len(trace.Transcript) != 1 || trace.Transcript[0].Detail == nil {
		t.Fatalf("trace missing creation time or spill: %#v", trace)
	}
	item := trace.Transcript[0]
	body, err := ReadToolDetail(dir, sessionID, stableID, item.Detail.Offset, item.Detail.Len)
	if err != nil || !reflect.DeepEqual(body, full) {
		t.Fatalf("spilled detail = %#v, %v; want %#v", body, err, full)
	}
	missing, err := LoadSessionTrace(path, "missing")
	if err != nil || missing.CreatedAt != nil || missing.Frontier != nil || len(missing.Events)+len(missing.Transcript)+len(missing.Notices) != 0 {
		t.Fatalf("missing session = %#v, %v", missing, err)
	}
}
