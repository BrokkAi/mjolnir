package transcript

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A reply that began early and resumed after a later reply wrote last. Both
// stored summaries keep each entry where its item began, and the reply
// written last is the one Retained and a tight Render keep as the
// assistant's latest.
func TestStoredSummariesKeepTheReplyWrittenLastAsTheLatestAssistant(t *testing.T) {
	latest := func(ordinal uint64) *uint64 { return &ordinal }
	text := func(fragment string) json.RawMessage {
		encoded, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": fragment}})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	session := core.MaterializedSessionEmpty("summary-test")
	session.AppliedEventOrdinal = 5
	session.Transcript = []*core.TranscriptItem{
		{StableID: "user:1", Position: 1, Body: core.TranscriptBodyUser{Content: []json.RawMessage{
			json.RawMessage(`{"type":"text","text":"prompt"}`),
		}}},
		{StableID: "agent:a", Position: 2, LatestContentEventOrdinal: latest(4), Body: core.TranscriptBodyAgent{
			Chunks: []json.RawMessage{text("REPLY_A begins."), text(" REPLY_A ends.")},
		}},
		{StableID: "agent:b", Position: 3, LatestContentEventOrdinal: latest(3), Body: core.TranscriptBodyAgent{
			Chunks: []json.RawMessage{text("REPLY_B " + strings.Repeat("b", 400))},
		}},
	}
	snapshot, err := CanonicalSessionFromMaterialized(&session)
	if err != nil {
		t.Fatal(err)
	}
	for name, summary := range map[string]TranscriptSummary{
		"snapshot":     TranscriptSummaryFromSnapshot(&snapshot),
		"materialized": TranscriptSummaryFromMaterialized(&session),
	} {
		var ids []string
		for _, entry := range summary.Entries {
			ids = append(ids, entry.ID)
		}
		if got := strings.Join(ids, ","); got != "user:1,agent:a,agent:b" {
			t.Errorf("%s: entries %s, want each where its item began", name, got)
		}
		retained := summary.Retained()
		ids = ids[:0]
		for _, entry := range retained.Entries {
			ids = append(ids, entry.ID)
		}
		if got := strings.Join(ids, ","); got != "user:1,agent:a" {
			t.Errorf("%s: retained %s, want the prompt and the reply written last", name, got)
		}
		rendered, kept := summary.RenderWithIDs(220)
		if got := strings.Join(kept, ","); got != "user:1,agent:a" {
			t.Errorf("%s: rendered %s, want the prompt and the reply written last:\n%s", name, got, rendered)
		}
	}
}
