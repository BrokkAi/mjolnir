package tui

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// previewPrompt is a submitted prompt at position.
func previewPrompt(position uint64, text string) *core.TranscriptItem {
	content, err := json.Marshal(map[string]any{"type": "text", "text": text})
	if err != nil {
		panic(err)
	}
	item := transcriptItem(position, core.TranscriptBodyUser{Content: []json.RawMessage{content}})
	item.StableID = fmt.Sprintf("user:%d", position)
	return item
}

// previewBoundary is a `/clear` marker at position.
func previewBoundary(position uint64) *core.TranscriptItem {
	item := transcriptItem(position, core.TranscriptBodySystem{Text: "Context cleared"})
	item.StableID = fmt.Sprintf("%sclear-%d", core.ContextBoundaryPrefix, position)
	return item
}

// previewReply is an agent reply with its own ID that began at position.
func previewReply(position uint64, text string) *core.TranscriptItem {
	item := agentMessage(position, text)
	item.StableID = fmt.Sprintf("agent:%d", position)
	return item
}

// previewProjections projects transcript twice, once reusing cache and once
// from nothing, and fails unless both name the same preview.
func previewProjections(t *testing.T, step string, transcript []*core.TranscriptItem, cache MaterializedProjectionCache) PreparedMaterializedSessionDetail {
	t.Helper()
	session := materializedSessionFor("session-1", transcript)
	incremental := PreparedMaterializedSessionDetailFromMaterialized(session, 0, cache)
	fresh := PreparedMaterializedSessionDetailFromMaterialized(session, 0, MaterializedProjectionCache{})
	if ingestText(incremental.lastAgentMessage) != ingestText(fresh.lastAgentMessage) ||
		(incremental.lastAgentMessage == nil) != (fresh.lastAgentMessage == nil) ||
		incremental.lastAgentMessageFollowsLastUser != fresh.lastAgentMessageFollowsLastUser {
		t.Fatalf("%s: incremental preview %q (follows %t), fresh %q (follows %t)", step,
			ingestText(incremental.lastAgentMessage), incremental.lastAgentMessageFollowsLastUser,
			ingestText(fresh.lastAgentMessage), fresh.lastAgentMessageFollowsLastUser)
	}
	return incremental
}

// The dashboard previews the reply written last, as the stored summary
// does: a reply that began early and resumed after a later one is the
// preview though it keeps its first position, a reply that draws nothing
// never hides the one before it, and a reply written after the last prompt
// follows it though it began before it.
func TestDashboardPreviewNamesTheReplyWrittenLast(t *testing.T) {
	type preview struct {
		text    string
		follows bool
	}
	reply := func(text string, follows bool) *preview { return &preview{text, follows} }
	transcript := []*core.TranscriptItem{
		previewPrompt(1, "first prompt"),
		previewReply(2, "A begins."),
		previewReply(3, " "),
		previewReply(4, "B writes."),
	}
	steps := []struct {
		name string
		edit func()
		want *preview
	}{
		{"the newest reply", func() {}, reply("B writes.", true)},
		{"an earlier reply resumes", func() { setAgentText(&transcript[1], "A begins. A ends.", 5) }, reply("A begins. A ends.", true)},
		{"a blank reply resumes with an escape sequence", func() { setAgentText(&transcript[2], "\x1b[0m\n", 6) }, reply("A begins. A ends.", true)},
		{"two replies written at one ordinal", func() { setAgentText(&transcript[3], "B writes again.", 5) }, reply("B writes again.", true)},
		{"the preview loses its text", func() { setAgentText(&transcript[3], "   ", 7) }, reply("A begins. A ends.", true)},
		{"a second prompt", func() { transcript = append(transcript, previewPrompt(8, "second prompt")) }, reply("A begins. A ends.", false)},
		{"a reply from before the prompt resumes after it", func() { setAgentText(&transcript[1], "A answers the second prompt.", 9) }, reply("A answers the second prompt.", true)},
		{"the context is cleared", func() { transcript = append(transcript, previewBoundary(10)) }, nil},
		{"a reply from before the clear resumes", func() { setAgentText(&transcript[1], "A resumes after the clear.", 11) }, nil},
		{"a reply after the clear", func() { transcript = append(transcript, previewReply(12, "C answers.")) }, reply("C answers.", true)},
		{"a reply from before the clear resumes again", func() { setAgentText(&transcript[1], "A resumes once more.", 13) }, reply("C answers.", true)},
	}
	cache := MaterializedProjectionCache{}
	for _, step := range steps {
		step.edit()
		projection := previewProjections(t, step.name, slices.Clone(transcript), cache)
		switch {
		case step.want == nil && projection.lastAgentMessage != nil:
			t.Fatalf("%s: preview %q, want none", step.name, *projection.lastAgentMessage)
		case step.want != nil && (ingestText(projection.lastAgentMessage) != step.want.text ||
			projection.lastAgentMessageFollowsLastUser != step.want.follows):
			t.Fatalf("%s: preview %q (follows %t), want %q (follows %t)", step.name,
				ingestText(projection.lastAgentMessage), projection.lastAgentMessageFollowsLastUser,
				step.want.text, step.want.follows)
		}
		cache = projection.projection
	}
}

// storePreview is the preview store.LoadMaterializedSessionSummary reads
// from the same transcript: the visible reply that began after the last
// `/clear` with the greatest content ordinal, then position, then ID; and
// whether it was written after the last prompt in that conversation began.
func storePreview(transcript []*core.TranscriptItem) (*string, bool) {
	var conversationStart *uint64
	for _, item := range transcript {
		if core.IsContextBoundary(item.StableID) && (conversationStart == nil || item.Position > *conversationStart) {
			position := item.Position
			conversationStart = &position
		}
	}
	after := func(item *core.TranscriptItem) bool {
		return conversationStart == nil || item.Position > *conversationStart
	}
	var agent, user *core.TranscriptItem
	var agentText string
	for _, item := range transcript {
		switch body := item.Body.(type) {
		case core.TranscriptBodyAgent:
			text := core.MaterializedChunksText(body.Chunks)
			if !after(item) || core.VisibleTextBlank(text) {
				continue
			}
			if agent == nil || cmp.Or(cmp.Compare(item.Seq(), agent.Seq()), cmp.Compare(item.Position, agent.Position),
				cmp.Compare(item.StableID, agent.StableID)) > 0 {
				agent, agentText = item, text
			}
		case core.TranscriptBodyUser:
			if !core.VisibleTextBlank(core.MaterializedContentText(body.Content)) &&
				(user == nil || item.Position > user.Position) {
				user = item
			}
		default:
			// No other item names a preview.
		}
	}
	if user != nil && !after(user) {
		user = nil
	}
	if agent == nil {
		return nil, false
	}
	return &agentText, user == nil || agent.Seq() > user.Position
}

// The projection reuses what the previous one found, so every edit the
// projection makes to a transcript must leave the preview where a fresh scan
// puts it, and where the stored summary puts it.
func TestIncrementalPreviewMatchesTheStoredSummaryThroughRandomEdits(t *testing.T) {
	random := rand.New(rand.NewPCG(3224, 1))
	texts := []string{"visible", "another answer", "", " \n", "\x1b[0m", "\u200f"}
	for sequence := range 100 {
		var transcript []*core.TranscriptItem
		ordinal := uint64(0)
		cache := MaterializedProjectionCache{}
		for step := range 40 {
			ordinal++
			agents := []int{}
			for index, item := range transcript {
				if _, ok := item.Body.(core.TranscriptBodyAgent); ok {
					agents = append(agents, index)
				}
			}
			action := random.IntN(10)
			switch {
			case action < 3 || len(transcript) == 0:
				transcript = append(transcript, previewReply(ordinal, texts[random.IntN(len(texts))]))
			case action == 3:
				transcript = append(transcript, previewPrompt(ordinal, texts[random.IntN(2)]))
			case action == 4 && random.IntN(3) == 0:
				transcript = append(transcript, previewBoundary(ordinal))
			case action <= 6 && len(agents) > 0:
				// A reply resumes, perhaps at the ordinal another reply was
				// last written at.
				index := agents[random.IntN(len(agents))]
				written := ordinal
				if other := transcript[agents[random.IntN(len(agents))]].Seq(); random.IntN(4) == 0 && other >= transcript[index].Position {
					written = other
				}
				setAgentText(&transcript[index], texts[random.IntN(len(texts))], written)
			case action == 7:
				start := random.IntN(len(transcript))
				transcript = slices.Clip(slices.Delete(transcript, start, start+1+random.IntN(len(transcript)-start)))
			case action == 8:
				transcript = slices.Clip(transcript[:random.IntN(len(transcript)+1)])
			default:
				// A restore rebuilds every item, sharing no handles.
				for index := range transcript {
					copied := *transcript[index]
					transcript[index] = &copied
				}
			}
			name := fmt.Sprintf("sequence %d step %d", sequence, step)
			projection := previewProjections(t, name, slices.Clone(transcript), cache)
			text, follows := storePreview(transcript)
			if (text == nil) != (projection.lastAgentMessage == nil) || ingestText(text) != ingestText(projection.lastAgentMessage) ||
				follows != projection.lastAgentMessageFollowsLastUser {
				t.Fatalf("%s: preview %q (follows %t), the stored summary's %q (follows %t)", name,
					ingestText(projection.lastAgentMessage), projection.lastAgentMessageFollowsLastUser, ingestText(text), follows)
			}
			cache = projection.projection
		}
	}
}
