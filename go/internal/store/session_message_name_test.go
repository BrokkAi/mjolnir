package store

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestResolveSessionMessageName(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_SESSION_MESSAGE_NAME", "session-message-name", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	parent := CheckpointTestSession("abcdef012345")
	parent.Title = "Creation"
	dtOK(t, SaveSession(&parent))
	acp := CheckpointTestSession("12345678aaaa")
	acp.ACPSessionTitle = dtPtr("Agent")
	dtOK(t, SaveSession(&acp))
	unnamed := CheckpointTestSession("12345678bbbb")
	unnamed.Title = unnamed.ID
	dtOK(t, SaveSession(&unnamed))
	for id, kind := range map[string]core.SubagentKind{"abcdef01cccc": core.SubagentKindReviewer, "87654321dddd": core.SubagentKindOracle} {
		child := CheckpointTestSession(id)
		relation := testSubagent(parent.ID, id)
		relation.Kind = kind
		dtOK(t, SaveSubagentSession(&child, &relation))
	}
	plain := CheckpointTestSession("nonhexid1234")
	plain.Title = "Plain"
	dtOK(t, SaveSession(&plain))
	check := func(id, want string) {
		t.Helper()
		if got := ResolveSessionMessageName(id); got != want {
			t.Errorf("ResolveSessionMessageName(%q) = %q, want %q", id, got, want)
		}
	}
	check(parent.ID, "Creation")
	check(acp.ID, "Agent")
	check(unnamed.ID, "")
	check(" ABCDEF01 ", "Creation")
	check("abcdef0", "")
	check("12345678", "")
	check("abcdef01cccc", "")
	check("87654321dddd", "")
	check("87654321", "")
	check("nonhexid1234", "Plain")
	// A prefix of a non-hexadecimal id is not a reference.
	check("nonhexid", "")
	dtOK(t, SetSessionTitleOverride(acp.ID, "Renamed", "2026-12-25T00:00:00Z"))
	check(acp.ID, "Renamed")
	check("12345678a", "Renamed")
}

// legacySendMessageItem is a settled send_message row as stored before the
// summary named its recipient: the call carries only the target id and the
// result has no session title.
func legacySendMessageItem(t *testing.T, position uint64, target string, mutate func(*core.ToolCallPresentation)) *core.TranscriptItem {
	t.Helper()
	label := "mj_send_message " + core.ShortID(target)
	lines := uint64(1)
	presentation := &core.ToolCallPresentation{
		Summary:         label,
		Source:          core.NewPackedText(label),
		SourceKind:      core.ToolSummarySourceKindRawInput,
		ToolKind:        acp.ToolKindOther,
		SummaryVersion:  18,
		OutputLineCount: &lines,
	}
	if mutate != nil {
		mutate(presentation)
	}
	return &core.TranscriptItem{
		StableID:        fmt.Sprintf("tool:call-%d", position),
		Position:        position,
		CreatedAtMs:     1_000,
		LastChangedAtMs: 1_000,
		Body: core.TranscriptBodyTool{
			Call: core.OpaqueToolCallFromValue(dtValue(t, map[string]any{
				"toolCallId": "call-" + target,
				"title":      "mj-agents.send_message",
				"status":     "completed",
				"rawInput": map[string]any{
					"server": "mj_agents", "tool": "send_message",
					"arguments": map[string]any{"session_id": target, "message": strings.Repeat("private ", 512)},
				},
				"rawOutput": map[string]any{"status": "accepted", "via": "mailbox"},
			})),
			Presentation: presentation,
		},
	}
}

func TestLoadAndCompactUpgradesLegacySendMessageNames(t *testing.T) {
	if !delegationIsolated(t, "MJ_TEST_LEGACY_SEND_MESSAGE_NAMES", "legacy-send-message-names", t.Name()) {
		return
	}
	writer := InstallIsolatedTestWriter()
	defer writer.Shutdown()
	const owner = "legacy-owner"
	ownerRecord := CheckpointTestSession(owner)
	dtOK(t, SaveSession(&ownerRecord))
	named := CheckpointTestSession("abcdef0123456789")
	named.Title = "Worker Alpha"
	dtOK(t, SaveSession(&named))
	for _, id := range []string{"12345678aaaa", "12345678bbbb"} {
		record := CheckpointTestSession(id)
		record.Title = "Twin " + id
		dtOK(t, SaveSession(&record))
	}
	hidden := CheckpointTestSession("87654321dddd")
	hidden.Title = "Reviewer"
	relation := testSubagent(owner, hidden.ID)
	relation.Kind = core.SubagentKindReviewer
	dtOK(t, SaveSubagentSession(&hidden, &relation))

	trimmed := legacySendMessageItem(t, 5, "abcdef0123456789", func(p *core.ToolCallPresentation) {
		p.DetailTrimmed = true
		p.Summary = "mj_send_message recorded label"
	})
	unsummarized := legacySendMessageItem(t, 2, "abcdef01", nil)
	unsummarizedTool := unsummarized.Body.(core.TranscriptBodyTool)
	unsummarizedTool.Presentation = nil
	unsummarized.Body = unsummarizedTool
	items := []*core.TranscriptItem{
		legacySendMessageItem(t, 1, "abcdef0123456789", nil),
		unsummarized,
		legacySendMessageItem(t, 3, "12345678", nil),
		legacySendMessageItem(t, 4, "87654321dddd", nil),
		trimmed,
	}
	stored := core.MaterializedSessionEmpty(owner)
	stored.AppliedEventOrdinal = 10
	stored.AppliedEventDigest = EventDigest(10)
	stored.Transcript = items
	dtOK(t, SaveMaterializedSession(&stored))

	want := []string{
		"mj_send_message Worker Alpha",
		"mj_send_message Worker Alpha",
		"mj_send_message 12345678",
		"mj_send_message 87654321",
		"mj_send_message recorded label",
	}
	check := func(source string, index int, item *core.TranscriptItem) {
		t.Helper()
		presentation := item.Body.(core.TranscriptBodyTool).Presentation
		if presentation == nil || presentation.Summary != want[index] {
			t.Errorf("%s: item %d presentation = %+v, want summary %q", source, index, presentation, want[index])
			return
		}
		if index == 0 && (presentation.OutputLineCount == nil || *presentation.OutputLineCount != 1 ||
			presentation.CommandPreview != nil || presentation.ErrorSnippet != nil) {
			t.Errorf("%s: refreshed presentation = %+v", source, presentation)
		}
	}
	loaded, err := LoadMaterializedSession(owner)
	dtOK(t, err)
	offline, err := LoadMaterializedSessionFrom(DatabasePath(), owner)
	dtOK(t, err)
	dtEqual(t, len(loaded.Transcript), len(want))
	dtEqual(t, len(offline.Transcript), len(want))
	for index, item := range items {
		check("LoadMaterializedSession", index, loaded.Transcript[index])
		check("LoadMaterializedSessionFrom", index, offline.Transcript[index])
		single, err := LoadMaterializedTranscriptItem(owner, item.StableID)
		dtOK(t, err)
		check("LoadMaterializedTranscriptItem", index, single)
	}
}

func TestCompactionNamesSendMessageRecipientBeforeFreezingTheRow(t *testing.T) {
	path := dtDatabase(t, "mj.sqlite3")
	const id = "compact-owner"
	owner := TestSession(id, "project")
	dtOK(t, SaveSessionTo(path, &owner))
	named := TestSession("abcdef0123456789", "project")
	named.Title = "Worker Alpha"
	named.ACPSessionTitle = nil
	dtOK(t, SaveSessionTo(path, &named))
	m := core.MaterializedSessionEmpty(id)
	m.AppliedEventOrdinal = 10
	m.AppliedEventDigest = EventDigest(10)
	item := legacySendMessageItem(t, 1, "abcdef0123456789", nil)
	m.Transcript = []*core.TranscriptItem{item}
	dtOK(t, SaveMaterializedSessionTo(path, &m))
	raw := dtQuery[string](t, dtOpen(t, path), "SELECT body_json FROM materialized_transcript_items WHERE session_id=?1", id)

	batch := dtMust(prepareToolDetailBatch(path, id, nil, 10, nil, 1))
	dtEqual(t, len(batch.entries), 1)
	entry := batch.entries[0]
	presentation := entry.item.Body.(core.TranscriptBodyTool).Presentation
	if presentation == nil || !presentation.DetailTrimmed || presentation.Summary != "mj_send_message Worker Alpha" {
		t.Fatalf("compacted presentation = %+v", presentation)
	}
	// The archived frame still holds the call exactly as it was stored.
	original := dtMust(encodeToolDetail(item.StableID, raw))
	if !bytes.Equal(entry.frame.data, original.data) {
		t.Error("detail frame differs from the stored body")
	}
}
