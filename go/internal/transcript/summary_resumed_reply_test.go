package transcript

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// Both stored summaries keep each entry where its item began. The store
// joins every fragment of a message into the item where it began, so which
// reply drew last is not known; Retained and a tight Render keep every
// visible reply written at or after the newest visible reply began.
func TestStoredSummariesKeepEveryReplyThatMayHaveDrawnLast(t *testing.T) {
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
	// written. A long reply does not fit the tight Render unless it must.
	agent := func(id string, position, written uint64, fragments ...string) *core.TranscriptItem {
		chunks := make([]json.RawMessage, 0, len(fragments))
		for _, fragment := range fragments {
			chunks = append(chunks, text(fragment))
		}
		return &core.TranscriptItem{StableID: id, Position: position, LatestContentEventOrdinal: &written, Body: core.TranscriptBodyAgent{Chunks: chunks}}
	}
	long := strings.Repeat("x", 400)
	blank := "\x1b[0m \n" + strings.Repeat(" ", 400)
	cases := []struct {
		name       string
		transcript []*core.TranscriptItem
		replies    []string
	}{
		{
			name: "a reply that resumed after a later reply in the same turn",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:a", 2, 4, "A begins.", " A "+long),
				agent("agent:b", 3, 3, "B writes."),
			},
			replies: []string{"agent:a", "agent:b"},
		},
		{
			name: "an older reply that draws nothing and wrote again after a visible reply",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:blank", 2, 4, "\x1b[0m", blank),
				agent("agent:b", 3, 3, "B writes."),
			},
			replies: []string{"agent:b"},
		},
		{
			name: "a reply that draws nothing and began after a visible reply",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:a", 2, 2, "A "+long),
				agent("agent:blank", 3, 3, blank),
			},
			replies: []string{"agent:a"},
		},
		{
			name: "only replies that draw nothing",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:blank", 2, 2, blank),
			},
			replies: nil,
		},
		{
			name: "a reply that began before the last prompt and wrote after a reply to it",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:a", 2, 6, "A begins.", " A "+long),
				user(4),
				agent("agent:c", 5, 5, "C answers."),
			},
			replies: []string{"agent:a", "agent:c"},
		},
		{
			name: "a reply that crossed the last prompt and a later reply before it",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:a", 2, 5, "A begins.", " A "+long),
				agent("agent:b", 3, 3, "B writes."),
				user(4),
			},
			replies: []string{"agent:a", "agent:b"},
		},
		{
			name: "a reply written before the newest reply began",
			transcript: []*core.TranscriptItem{
				user(1),
				agent("agent:x", 2, 3, "X "+long),
				agent("agent:a", 4, 6, "A begins.", " A ends."),
				agent("agent:b", 5, 5, "B writes."),
			},
			replies: []string{"agent:a", "agent:b"},
		},
	}
	// A materialized transcript need not hold its items in position order:
	// a resumed item can follow items that began after it. The newest reply
	// to begin is still the greatest position.
	session := core.MaterializedSessionEmpty("summary-test")
	session.Transcript = []*core.TranscriptItem{
		user(1),
		agent("agent:x", 4, 4, "X "+long),
		agent("agent:b", 5, 5, "B writes."),
		agent("agent:a", 2, 6, "A begins.", " A ends."),
	}
	session.AppliedEventOrdinal = 6
	summary := TranscriptSummaryFromMaterialized(&session)
	var retained []string
	for _, entry := range summary.Retained().Entries {
		retained = append(retained, entry.ID)
	}
	if want := []string{"user:1", "agent:b", "agent:a"}; !slices.Equal(retained, want) {
		t.Errorf("out of position order: retained %v, want %v", retained, want)
	}
	if rendered, kept := summary.RenderWithIDs(220); !slices.Equal(kept, []string{"user:1", "agent:b", "agent:a"}) {
		t.Errorf("out of position order: rendered %v:\n%s", kept, rendered)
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
				return !slices.Contains(users, id) && !slices.Contains(tc.replies, id)
			})
			if !slices.Equal(retained, want) {
				t.Errorf("%s, %s: retained %v, want %v", tc.name, name, retained, want)
			}
			rendered, kept := summary.RenderWithIDs(220)
			var replies []string
			for _, id := range kept {
				if strings.HasPrefix(id, "agent:") {
					replies = append(replies, id)
				}
			}
			if !slices.Equal(replies, tc.replies) || !slices.Contains(kept, users[len(users)-1]) {
				t.Errorf("%s, %s: rendered %v, want replies %v and the last prompt:\n%s", tc.name, name, kept, tc.replies, rendered)
			}
		}
	}
}

// However many replies resumed after the newest reply began, a tight
// Render keeps the text of the latest prompt and the newest reply to begin,
// then the replies written last while each kept entry still shows text,
// instead of clipping the whole transcript or emptying every body.
func TestTightRenderKeepsTheLatestPromptAmongManyResumedReplies(t *testing.T) {
	const resumed = 50
	reply := func(id string, position, written uint64, text string) *core.TranscriptItem {
		encoded, err := json.Marshal(map[string]any{"content": map[string]any{"type": "text", "text": text}})
		if err != nil {
			t.Fatal(err)
		}
		return &core.TranscriptItem{StableID: id, Position: position, LatestContentEventOrdinal: &written, Body: core.TranscriptBodyAgent{Chunks: []json.RawMessage{encoded}}}
	}
	session := core.MaterializedSessionEmpty("summary-test")
	session.Transcript = []*core.TranscriptItem{{StableID: "user:1", Position: 1, Body: core.TranscriptBodyUser{Content: []json.RawMessage{
		json.RawMessage(`{"type":"text","text":"prompt"}`),
	}}}}
	// Reply i begins at 2+i and resumes after the newest reply begins, the
	// later i the later it resumes.
	newest := uint64(2 + resumed)
	var byWritten []string
	for i := range resumed {
		id := fmt.Sprintf("agent:r%02d", i)
		session.Transcript = append(session.Transcript, reply(id, uint64(2+i), newest+1+uint64(i), id+" "+strings.Repeat("x", 100)))
		byWritten = append([]string{id}, byWritten...)
	}
	session.Transcript = append(session.Transcript, reply("agent:newest", newest, newest, "N writes."))
	session.AppliedEventOrdinal = newest + resumed
	snapshot, err := CanonicalSessionFromMaterialized(&session)
	if err != nil {
		t.Fatal(err)
	}
	const limit = 600
	for name, summary := range map[string]TranscriptSummary{
		"snapshot":     TranscriptSummaryFromSnapshot(&snapshot),
		"materialized": TranscriptSummaryFromMaterialized(&session),
	} {
		rendered, kept := summary.RenderWithIDs(limit)
		if len(rendered) > limit {
			t.Errorf("%s: rendered %d bytes, limit %d", name, len(rendered), limit)
		}
		if !slices.Contains(kept, "user:1") || !slices.Contains(kept, "agent:newest") {
			t.Errorf("%s: rendered %v, want the prompt and the newest reply:\n%s", name, kept, rendered)
			continue
		}
		if !strings.Contains(rendered, "\nprompt\n") || !strings.Contains(rendered, "\nN writes.\n") || strings.Contains(rendered, "[omitted]") {
			t.Errorf("%s: rendered without the text of the prompt and the newest reply:\n%s", name, rendered)
		}
		var replies []string
		for _, id := range byWritten {
			if slices.Contains(kept, id) {
				replies = append(replies, id)
			}
		}
		if len(replies) == 0 || len(replies) == resumed || !slices.Equal(replies, byWritten[:len(replies)]) {
			t.Errorf("%s: kept resumed replies %v, want some of those written last", name, replies)
		}
	}
}
