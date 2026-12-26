package transcript

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Both stored summaries keep each entry where its item began, and choose
// the assistant entry Retained and a tight Render keep as the latest: the
// visible reply written last, unless its later write crossed a prompt.
func TestStoredSummariesKeepTheReplyWrittenLastAsTheLatestAssistant(t *testing.T) {
	text := func(fragment string) json.RawMessage {
		encoded, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": fragment}})
		if err != nil {
			t.Fatal(err)
		}
		return encoded
	}
	user := func(position uint64) *core.TranscriptItem {
		return &core.TranscriptItem{StableID: "user:" + string(rune('0'+position)), Position: position, Body: core.TranscriptBodyUser{Content: []json.RawMessage{
			json.RawMessage(`{"type":"text","text":"prompt"}`),
		}}}
	}
	// agent is a reply that began at position and was last written at
	// written. A long reply does not fit the tight Render beside the prompt.
	agent := func(id string, position, written uint64, fragments ...string) *core.TranscriptItem {
		chunks := make([]json.RawMessage, 0, len(fragments))
		for _, fragment := range fragments {
			chunks = append(chunks, text(fragment))
		}
		return &core.TranscriptItem{StableID: id, Position: position, LatestContentEventOrdinal: &written, Body: core.TranscriptBodyAgent{Chunks: chunks}}
	}
	long := strings.Repeat("x", 400)
	cases := []struct {
		name       string
		transcript []*core.TranscriptItem
		latest     string
	}{
		{
			name: "a reply that resumed after a later reply in the same turn",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:a", 2, 4, "A begins.", " A ends."),
				agent("agent:b", 3, 3, "B "+long),
			},
			latest: "agent:a",
		},
		{
			name: "an older reply that draws nothing and wrote again after a visible reply",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:blank", 2, 4, "\x1b[0m", " \n"+strings.Repeat(" ", 400)),
				agent("agent:b", 3, 3, "B writes."),
			},
			latest: "agent:b",
		},
		{
			name: "a reply that began before the last prompt and wrote after a reply to it",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:a", 2, 6, "A begins.", " A "+long),
				user(4),
				agent("agent:c", 5, 5, "C answers."),
			},
			latest: "agent:c",
		},
		{
			name: "a reply that crossed the last prompt and a later reply before it",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:a", 2, 5, "A begins.", " A "+long),
				agent("agent:b", 3, 3, "B writes."),
				user(4),
			},
			latest: "agent:b",
		},
	}
	for _, tc := range cases {
		session := core.MaterializedSessionEmpty("summary-test")
		session.Transcript = tc.transcript
		for _, item := range tc.transcript {
			session.AppliedEventOrdinal = max(session.AppliedEventOrdinal, item.Seq())
		}
		snapshot, err := CanonicalSessionFromMaterialized(&session)
		if err != nil {
			t.Fatal(err)
		}
		var began []string
		for _, item := range tc.transcript {
			began = append(began, item.StableID)
		}
		for name, summary := range map[string]TranscriptSummary{
			"snapshot":     TranscriptSummaryFromSnapshot(&snapshot),
			"materialized": TranscriptSummaryFromMaterialized(&session),
		} {
			var ids, retained, users []string
			for _, entry := range summary.Entries {
				ids = append(ids, entry.ID)
				if entry.Role == SummaryRoleUser {
					users = append(users, entry.ID)
				}
			}
			if !slices.Equal(ids, began) {
				t.Errorf("%s, %s: entries %v, want each where its item began", tc.name, name, ids)
			}
			for _, entry := range summary.Retained().Entries {
				retained = append(retained, entry.ID)
			}
			want := slices.DeleteFunc(slices.Clone(began), func(id string) bool {
				return !slices.Contains(users, id) && id != tc.latest
			})
			if !slices.Equal(retained, want) {
				t.Errorf("%s, %s: retained %v, want %v", tc.name, name, retained, want)
			}
			rendered, kept := summary.RenderWithIDs(220)
			var assistants []string
			for _, id := range kept {
				if strings.HasPrefix(id, "agent:") {
					assistants = append(assistants, id)
				}
			}
			if !slices.Equal(assistants, []string{tc.latest}) {
				t.Errorf("%s, %s: rendered replies %v, want %s:\n%s", tc.name, name, assistants, tc.latest, rendered)
			}
		}
	}
}
