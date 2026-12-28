// Port of mj-client/src/transcript.rs.

// Transcript conversion and presentation rules shared by terminal and web
// clients.
//
// Rust's ChatEntry, ChatRole and the other mj_transcript::transcript items
// (re-exported from mj_core::transcript) are core's; the conversion helpers
// are package transcript's.

package client

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// TranscriptRenderMode is whether a transcript renders decluttered or raw.
type TranscriptRenderMode int

const (
	TranscriptRenderModeRich TranscriptRenderMode = iota
	TranscriptRenderModeRaw
)

func (m TranscriptRenderMode) Toggled() TranscriptRenderMode {
	if m == TranscriptRenderModeRich {
		return TranscriptRenderModeRaw
	}
	return TranscriptRenderModeRich
}

// EntryCollapseKind is whether an entry renders on its own, renders nothing,
// or heads a collapsed streak of tools and thoughts.
type EntryCollapseKind int

const (
	EntryCollapseNone EntryCollapseKind = iota
	// EntryCollapseExpanded is a standalone entry the user explicitly opened.
	// It is a streak boundary and renders its provider title plus all
	// available details in Rich mode.
	EntryCollapseExpanded
	// EntryCollapseHidden is a member of a collapsed run whose summary
	// renders on the run head.
	EntryCollapseHidden
	// EntryCollapseOmitted is detail the decluttered feed leaves out.
	EntryCollapseOmitted
	// EntryCollapseSummary is the head of a collapsed streak spanning
	// index..End (End exclusive).
	EntryCollapseSummary
	// EntryCollapseGroupMember is a non-head tool call in a collapsed streak
	// headed by EntryCollapse.Head. It renders its own rows when visible and
	// renders nothing when folded behind the streak toggle.
	EntryCollapseGroupMember
)

// EntryCollapse is one entry's collapse state. The zero value is None.
type EntryCollapse struct {
	Kind  EntryCollapseKind
	Head  int // Owning summary for streak members.
	Start int // Start of a Hidden/Omitted run (EntryList.Collapse).
	End   int // Exclusive end on a summary or the first Hidden/Omitted entry.
}

const BrowserLineBytes = 4 * 1024

// TranscriptDisclosure is a collapsed summary and the text revealed when the
// reader opens it.
type TranscriptDisclosure struct {
	Summary []string `json:"summary"`
	Body    []string `json:"body"`
	// Truncated says the notice left out part of what Summary lists. In
	// ends Summary with a marker in the reader's language. Never sent.
	Truncated bool `json:"-"`
}

// In is the disclosure as a reader of l's language is shown it.
func (d TranscriptDisclosure) In(l l10n.Localizer) TranscriptDisclosure {
	if d.Truncated {
		d.Summary = append(slices.Clone(d.Summary), l.T("… [truncated]"))
		d.Truncated = false
	}
	return d
}

// MarshalJSON writes empty lists as [], as serde writes the Vecs.
func (d TranscriptDisclosure) MarshalJSON() ([]byte, error) {
	type plain TranscriptDisclosure
	v := plain(d)
	if v.Summary == nil {
		v.Summary = []string{}
	}
	if v.Body == nil {
		v.Body = []string{}
	}
	return wiretypes.FeedMarshalJSON(v)
}

func transcriptDisclosureEqual(a, b TranscriptDisclosure) bool {
	return slices.Equal(a.Summary, b.Summary) && slices.Equal(a.Body, b.Body) && a.Truncated == b.Truncated
}

// reviewOverrideNoticeHeader opens the system notice a review override
// leaves in the transcript.
const reviewOverrideNoticeHeader = "Before-push review override requested by the agent. The agent declined to fix these findings:"

// TranscriptDisclosures interprets system notices once for terminal and
// browser disclosures. lines are what the reader is shown; words are the
// entry's words, when it was recorded with them. A notice is recognized by its
// English text, which is what the agent reads, so it is recognized in every
// language. Each disclosure's Body is lines.
func TranscriptDisclosures(role core.ChatRole, lines []string, words *l10n.Message) []TranscriptDisclosure {
	if role != core.ChatRoleSystem {
		return nil
	}
	english := lines
	if words != nil && !words.IsZero() {
		english = rustLines(core.SanitizeTerminalText(words.English()))
	}
	if len(lines) == 0 || len(english) == 0 {
		return nil
	}
	switch english[0] {
	case "Mailbox events:":
		var events []TranscriptDisclosure
		for _, line := range lines[1:] {
			// Event bullets have two spaces; report bodies have four.
			if header, ok := strings.CutPrefix(line, "  - "); ok {
				events = append(events, TranscriptDisclosure{Summary: []string{header}, Body: []string{}})
			} else if len(events) > 0 {
				last := len(events) - 1
				events[last].Body = append(events[last].Body, strings.TrimPrefix(line, "    "))
			}
		}
		return events
	case reviewOverrideNoticeHeader:
		var findings []string
		inFinding := false
		truncated := false
		// The English says where each finding starts and ends; what the
		// reader is shown supplies the lines that continue one, so a line
		// Mjolnir wrote there (a cut finding's last) is in their language.
		shown := lines
		if len(shown) != len(english) {
			shown = english
		}
		for i := 1; i < len(english); i++ {
			line := english[i]
			// The final line of a cut list in review.DeclinedNotice.
			if line == "…[overrides truncated]…" {
				truncated = true
				break
			}
			if strings.HasPrefix(line, "Overridden synthesis (review ") {
				break
			}
			if finding, ok := strings.CutPrefix(line, "- Finding: "); ok {
				findings = append(findings, finding)
				inFinding = true
			} else if strings.HasPrefix(line, "  Reason: ") {
				inFinding = false
			} else if inFinding && len(findings) > 0 {
				findings[len(findings)-1] += " " + shown[i]
			}
		}
		if len(findings) == 0 {
			return nil
		}
		summary := make([]string, len(findings))
		for i, finding := range findings {
			summary[i] = "- " + strings.Join(strings.Fields(finding), " ")
		}
		return []TranscriptDisclosure{{Summary: summary, Body: slices.Clone(lines), Truncated: truncated}}
	}
	return nil
}

// HistoryEntry is one row of the historical reader, which uses the canonical
// text interpretation on both surfaces, without the live feed's presentation
// collapse or tail clipping.
type HistoryEntry struct {
	Tool     *BrowserTranscriptEntry `json:"tool,omitempty"`
	StableID string                  `json:"stable_id"`
	// Position is the stored transcript position: the browser orders history
	// by it and matches it against live rows, whose ids are these positions.
	Position          uint64  `json:"position"`
	Role              string  `json:"role"`
	ToolDetailTrimmed bool    `json:"tool_detail_trimmed,omitempty"`
	Text              string  `json:"text"`
	Label             *string `json:"label,omitempty"`
	RecordedAtMs      *int64  `json:"recorded_at_ms,omitempty"`
}

// HistoryEntries is a page of stored history for a reader of l's language: what
// Mjolnir wrote itself is worded in it.
func HistoryEntries(page *core.TranscriptHistoryPage, l l10n.Localizer) []HistoryEntry {
	entries := make([]HistoryEntry, 0, len(page.Items))
	for _, item := range page.Items {
		entry := HistoryEntry{
			StableID:          item.StableID,
			Position:          item.Position,
			Role:              core.TranscriptItemRole(item.Body),
			ToolDetailTrimmed: core.TranscriptBodyHasTrimmedDetail(item.Body),
		}
		if message, ok := item.Body.(core.TranscriptBodyMessage); ok && message.Event.IsDecisionResponse() {
			entry.Role = "user"
			entry.Text = core.SanitizeTerminalText(core.FormatDecisionResponseTranscriptText(message.Event, l))
			label := decisionResponseLabel.In(l)
			entry.Label = &label
			recordedAt := item.CreatedAtMs
			entry.RecordedAtMs = &recordedAt
		} else if message, ok := item.Body.(core.TranscriptBodyMessage); ok {
			text, found := message.Event.MessageText()
			if !found {
				panic("message entry metadata")
			}
			entry.Text = core.SanitizeTerminalText(text)
			label := message.Event.MessageLabel().In(l)
			entry.Label = &label
			recordedAt := item.CreatedAtMs
			entry.RecordedAtMs = &recordedAt
		} else {
			entry.Text = transcript.TranscriptItemDrawnTextIn(item, l)
			if _, ok := item.Body.(core.TranscriptBodyUser); ok {
				// Mjolnir sends some prompts itself: the label says who sent
				// this one, as the live conversation does.
				label := userItemLabel(item).In(l)
				if EntryRole(item) == core.ChatRoleSystem {
					label = "Mjolnir"
				}
				entry.Label = &label
			}
		}
		entries = append(entries, entry)
	}
	return entries
}

// BrowserHistoryEntries adds the live tool presentation to each stored tool
// without collapsing rows or replacing the historical reader's full text.
func BrowserHistoryEntries(page *core.TranscriptHistoryPage, l l10n.Localizer, display BrowserToolDisplay) []HistoryEntry {
	history := HistoryEntries(page, l)
	diffstats := make(map[string][]string)
	for _, item := range page.Items {
		if stats, ok := transcript.MaterializedToolDiffstats(item); ok {
			diffstats[item.StableID] = stats
		}
	}
	entries := MaterializedChatEntriesWithDiffstats(&core.MaterializedSession{
		Transcript:          page.Items,
		AppliedEventOrdinal: page.Frontier,
		PendingElicitations: page.PendingElicitations,
	}, diffstats)
	if page.TailTurnInterruptedAtMs != nil {
		markToolsEndedAfterInterruptFrom(entries, page.TailTurnInterruptedAtMs)
	}
	for i := range entries {
		if entries[i].Role == core.ChatRoleTool {
			tool := browserEntryWithDisplay(&entries[i], display, nil).WordedIn(l)
			history[i].Tool = &tool
		}
	}
	return history
}

// BrowserTranscript is Rust's browser_transcript. It keeps the name by the
// package's collision rule; web.rs's BrowserTranscript type is
// WebBrowserTranscript.
func BrowserTranscript(sourceEntries []core.ChatEntry, latestSeq, lastCompactionSeq uint64, afterSeq *uint64) WebBrowserTranscript {
	return browserTranscriptWithDisplay(sourceEntries, latestSeq, lastCompactionSeq, afterSeq, DefaultBrowserToolDisplay(), nil)
}

func browserTranscriptWithDisplay(sourceEntries []core.ChatEntry, latestSeq, lastCompactionSeq uint64, afterSeq *uint64, display BrowserToolDisplay, previewFor func(*core.ChatEntry) *BrowserToolPreview) WebBrowserTranscript {
	display = display.normalized()
	collapsedRestarts := CollapsedSessionRestartStates(sourceEntries, TranscriptRenderModeRich)
	collapse := EntryCollapseStates(sourceEntries, TranscriptRenderModeRich, display.Layout, nil)
	restartCollapseWindowStart := RestartCollapseWindowStartSeq(sourceEntries, collapsedRestarts, TranscriptRenderModeRich)
	return browserTranscriptCollapsed(sourceEntries, collapse, latestSeq, lastCompactionSeq, afterSeq, restartCollapseWindowStart, display, previewFor)
}

func browserTranscriptCollapsed(sourceEntries []core.ChatEntry, collapse []EntryCollapse, latestSeq, lastCompactionSeq uint64, afterSeq *uint64, restartCollapseWindowStart *uint64, display BrowserToolDisplay, previewFor func(*core.ChatEntry) *BrowserToolPreview) WebBrowserTranscript {
	projected := BrowserProjectionEntries(sourceEntries, collapse, lastCompactionSeq)
	entries := make([]BrowserTranscriptEntry, 0, len(projected))
	for i := range projected {
		entries = append(entries, browserEntryWithDisplay(&projected[i], display, previewFor))
	}
	entries = slices.DeleteFunc(entries, func(entry BrowserTranscriptEntry) bool { return len(entry.Lines) == 0 })
	// A collapse can remove an entry a viewer already received even when
	// older, unrelated entries remain in the window. Move the reset boundary
	// to the newest replacement marker so the append-only web feed is
	// rebuilt in that case; the server applies this same boundary to cached
	// projections when serving `after_seq` deltas.
	windowStartSeq := latestSeq
	for i, entry := range entries {
		if i == 0 || entry.ID < windowStartSeq {
			windowStartSeq = entry.ID
		}
	}
	if restartCollapseWindowStart != nil {
		windowStartSeq = max(windowStartSeq, *restartCollapseWindowStart)
	}
	reset := afterSeq != nil && *afterSeq < windowStartSeq
	if afterSeq != nil && !reset {
		entries = slices.DeleteFunc(entries, func(entry BrowserTranscriptEntry) bool { return entry.UpdatedSeq <= *afterSeq })
	}
	published := make([]*BrowserTranscriptEntry, len(entries))
	for i := range entries {
		published[i] = &entries[i]
	}
	return WebBrowserTranscript{
		LatestSeq:       latestSeq,
		PresentationKey: RichPresentationKeyWithDisplay(sourceEntries, collapse, lastCompactionSeq, display),
		WindowStartSeq:  windowStartSeq,
		Reset:           reset,
		Entries:         published,
	}
}

func MaterializedChatEntries(session *core.MaterializedSession) []core.ChatEntry {
	return MaterializedChatEntriesWithDiffstats(session, nil)
}

func MaterializedChatEntriesWithDiffstats(session *core.MaterializedSession, diffstats map[string][]string) []core.ChatEntry {
	entries := make([]core.ChatEntry, 0, len(session.Transcript))
	for _, item := range session.Transcript {
		var exact *[]string
		if stats, ok := diffstats[item.StableID]; ok {
			exact = &stats
		}
		entries = append(entries, MaterializedChatEntryWithDiffstats(item, session.AppliedEventOrdinal, exact))
	}
	ApplyEntryListRules(entries, session.PendingElicitations)
	return entries
}

// TailSeedItems is how much of its stored transcript a resumed session shows
// until its first live view arrives: several screens of scrollback.
const TailSeedItems = 256

// MaterializedChatEntriesReusing rebuilds the entry list, keeping the
// entries whose transcript item did not change. An unchanged item is the
// same pointer as in the previous projection, so pointer identity settles
// reuse without reading a single field. The field comparison is the fallback
// for items that were rebuilt with equal content, which is what a restore
// from the canonical log produces.
//
// It only reads previous, and what an entry points to is never edited, so a
// goroutine may run it on a copy of a list another one owns.
func MaterializedChatEntriesReusing(session *core.MaterializedSession, previous []core.ChatEntry) []core.ChatEntry {
	items, frontier := session.Transcript, session.AppliedEventOrdinal
	next := 0
	entries := make([]core.ChatEntry, 0, len(items))
	for _, item := range items {
		// A bounded canonical tail slides forward as messages arrive. Align
		// by durable position so appending one message does not reparse
		// every unchanged tool body in the window.
		for next < len(previous) && previous[next].StartSeq < item.Position {
			next++
		}
		if next >= len(previous) || previous[next].StartSeq != item.Position {
			entries = append(entries, MaterializedChatEntryWithDiffstats(item, frontier, nil))
			continue
		}
		entry := previous[next]
		next++
		if entry.Source.Is(item) {
			entry.Seq = ItemUpdateOrdinal(item, frontier)
			entries = append(entries, entry)
			continue
		}
		if EntryMatchesTranscriptItem(&entry, item) {
			entry.Seq = ItemUpdateOrdinal(item, frontier)
			stableID := item.StableID
			entry.StableID = &stableID
			entry.ToolDetailTrimmed = core.TranscriptBodyHasTrimmedDetail(item.Body)
			entry.Source = core.TranscriptSource{Item: item}
			entries = append(entries, entry)
			continue
		}
		entries = append(entries, MaterializedChatEntryWithDiffstats(item, frontier, nil))
	}
	ApplyEntryListRules(entries, session.PendingElicitations)
	return entries
}

// ApplyEntryListRules updates list-wide presentation after a build, including reused rows. The session's pending requests own which
// permissions are open.
func ApplyEntryListRules(entries []core.ChatEntry, pending []core.ElicitationRequest) {
	open := map[string]struct{}{}
	for i := range pending {
		if permission := pending[i].ToolPermission; permission != nil && permission.ToolCallID != nil {
			open[transcript.ToolItemID(*permission.ToolCallID)] = struct{}{}
		}
	}
	for i := range entries {
		entry := &entries[i]
		awaiting := false
		if len(open) > 0 && entry.Role == core.ChatRoleTool {
			if item := entry.Source.Item; item != nil {
				_, awaiting = open[item.StableID]
			} else if entry.ToolCallID != nil {
				// Direct ACP replay keeps the raw call ID for tool updates.
				_, awaiting = open[transcript.ToolItemID(*entry.ToolCallID)]
			}
		}
		entry.AwaitingApproval = awaiting
	}
	SuppressDuplicateStandaloneTerminalOutput(entries)
	MarkToolsEndedAfterInterrupt(entries)
	hideExplainedHarnessTurnMarkers(entries)
}

// hideExplainedHarnessTurnMarkers keeps an "Agent continued on its own"
// marker out of the decluttered feed when a neighbouring row already shows
// what started the turn: the mail a wake delivered just before its own
// marker, or the context compaction that is the turn's first row. Mail a hook
// delivered during an earlier turn does not explain the next one. Raw mode
// still shows every marker. The rule runs on every build, so a
// marker hides once its compaction row arrives.
func hideExplainedHarnessTurnMarkers(entries []core.ChatEntry) {
	item := func(index int) *core.TranscriptItem {
		if index < 0 || index >= len(entries) {
			return nil
		}
		return entries[index].Source.Item
	}
	for index := range entries {
		marker := item(index)
		if marker == nil || !marker.IsHarnessTurnMarker() {
			continue
		}
		previous := item(index - 1)
		afterMail := marker.IsMailboxWakeMarker() && previous != nil && previous.IsMailboxDelivery()
		next := item(index + 1)
		beforeCompaction := next != nil && next.IsContextCompaction()
		entries[index].RawOnly = afterMail || beforeCompaction
	}
}

// MarkToolsEndedAfterInterrupt marks each completed tool call whose turn was
// interrupted while it still ran. Codex keeps a command going after an
// interrupt ends the turn and reports it completed when it ends on its own,
// which read as the interrupted turn's finished work (R10-1). A tool belongs
// to the turn that the next prompt ends; it ended after the interruption
// when its item last changed after that turn's "Interrupted" marker was
// recorded.
func MarkToolsEndedAfterInterrupt(entries []core.ChatEntry) {
	markToolsEndedAfterInterruptFrom(entries, nil)
}

func markToolsEndedAfterInterruptFrom(entries []core.ChatEntry, initialInterruptedAt *int64) {
	interruptedAt := initialInterruptedAt
	for i := len(entries) - 1; i >= 0; i-- {
		entry := &entries[i]
		item := entry.Source.Item
		if item == nil {
			entry.EndedAfterInterrupt = false
			continue
		}
		switch item.Body.(type) {
		case core.TranscriptBodyUser:
			interruptedAt = nil
		case core.TranscriptBodySystem:
			if strings.HasPrefix(item.StableID, core.HarnessTurnItemPrefix) {
				interruptedAt = nil
			} else if strings.HasPrefix(item.StableID, core.TurnInterruptedItemPrefix) {
				at := item.CreatedAtMs
				interruptedAt = &at
			}
		default:
		}
		entry.EndedAfterInterrupt = entry.Role == core.ChatRoleTool && entry.ToolStatus != nil &&
			*entry.ToolStatus == core.ToolStatusCompleted && interruptedAt != nil && item.LastChangedAtMs > *interruptedAt
	}
}

// SuppressDuplicateStandaloneTerminalOutput hides a legacy standalone result
// from Rich surfaces when a completed tool already carries the exact same
// raw result. New projections attach and remove this duplicate at the
// source; this pass keeps transcripts projected by an older Hel release
// equally quiet after an upgrade.
func SuppressDuplicateStandaloneTerminalOutput(entries []core.ChatEntry) {
	hasStandalone := slices.ContainsFunc(entries, func(entry core.ChatEntry) bool {
		if entry.Source.Item == nil {
			return false
		}
		_, ok := entry.Source.Item.Body.(core.TranscriptBodyTerminalOutput)
		return ok
	})
	if !hasStandalone {
		return
	}
	var tools []core.TranscriptBodyTool
	for i := range entries {
		if item := entries[i].Source.Item; item != nil {
			if tool, ok := item.Body.(core.TranscriptBodyTool); ok {
				tools = append(tools, tool)
			}
		}
	}
	for i := range entries {
		item := entries[i].Source.Item
		if item == nil {
			continue
		}
		output, ok := item.Body.(core.TranscriptBodyTerminalOutput)
		if !ok {
			continue
		}
		record := output.Record
		digest := record.RawResultDigest()
		entries[i].RawOnly = record.ExitedCleanly() || slices.ContainsFunc(tools, func(tool core.TranscriptBodyTool) bool {
			return tool.Call.MatchesRawResult(&record, &digest)
		})
	}
}

func EntryMatchesTranscriptItem(entry *core.ChatEntry, item *core.TranscriptItem) bool {
	if source := entry.Source.Item; source != nil && !wiretypes.TranscriptItemEqual(source, item) {
		return false
	}
	revision := uint64(0)
	if item.LastChangedAtMs > 0 {
		revision = uint64(item.LastChangedAtMs)
	}
	if entry.StartSeq != item.Position || entry.RecordedAtMs == nil || *entry.RecordedAtMs != item.CreatedAtMs ||
		entry.Revision != revision || entry.Role != EntryRole(item) {
		return false
	}
	switch item.Body.(type) {
	case core.TranscriptBodyAgent, core.TranscriptBodyThought:
		return entry.MessageID != nil && *entry.MessageID == item.StableID
	case core.TranscriptBodyTool:
		return entry.ToolCallID != nil && *entry.ToolCallID == item.StableID
	default:
		return true
	}
}

// EntryRole is the role one transcript item renders under.
//
// The matcher and the builder both read it, so an entry is reused only when
// it would be rebuilt the same way.
func EntryRole(item *core.TranscriptItem) core.ChatRole {
	switch body := item.Body.(type) {
	case core.TranscriptBodyUser:
		// A prompt Hel generated for a review is a control-origin record.
		// Rendering it as the user's would put words in their mouth, so it
		// reads as Hel's own line instead.
		if core.IsControlOriginPrompt(core.MaterializedContentText(body.Content)) {
			return core.ChatRoleSystem
		}
		return core.ChatRoleUser
	case core.TranscriptBodyMessage:
		// A decision response is the user's own answer, rendered expanded
		// like one of their prompts; every other mailbox message stays a
		// collapsed incoming message. The stored item and its
		// IsUserPrompt/IsTurnStart semantics do not change.
		if body.Event.IsDecisionResponse() {
			return core.ChatRoleUser
		}
		return core.ChatRoleMessage
	case core.TranscriptBodyAgent:
		return core.ChatRoleAgent
	case core.TranscriptBodyThought:
		return core.ChatRoleThought
	case core.TranscriptBodyTool:
		return core.ChatRoleTool
	case core.TranscriptBodyPlan:
		return core.ChatRolePlan
	case core.TranscriptBodyPlanProposal:
		return core.ChatRolePlanProposal
	case nil, core.TranscriptBodySystem, core.TranscriptBodyTerminalOutput:
		return core.ChatRoleSystem
	}
	panic(fmt.Sprintf("unclassified TranscriptBody %T", item.Body))
}

func MaterializedChatEntry(item *core.TranscriptItem, frontier uint64) core.ChatEntry {
	return MaterializedChatEntryWithDiffstats(item, frontier, nil)
}

// EntryTextPartsIn returns the newline-separated parts of the row. A
// scrollbar estimate can walk them without copying the captured output.
func EntryTextPartsIn(entry *core.ChatEntry, mode TranscriptRenderMode, l l10n.Localizer) []string {
	parts := make([]string, 0, 1+len(entry.TerminalOutput))
	switch {
	case entry.ToolSummary != nil:
		title := entry.Text
		if mode == TranscriptRenderModeRich {
			title = *entry.ToolSummary
		}
		parts = append(parts, title)
	case entry.Words != nil:
		return append(parts, core.SanitizeTerminalText(entry.Words.In(l)))
	case len(entry.TerminalOutput) > 0:
		// The last line of standalone output is the English status.
		if end := strings.LastIndexByte(entry.Text, '\n'); end >= 0 {
			parts = append(parts, entry.Text[:end])
		}
	default:
		return append(parts, entry.Text)
	}
	for _, part := range entry.TerminalOutput {
		text := part.Text
		if !part.Words.IsZero() {
			text = core.SanitizeTerminalText(part.Words.In(l))
		}
		parts = append(parts, text)
	}
	return parts
}

// EntryTextIn joins the prepared parts once for a reader who needs one string.
func EntryTextIn(entry *core.ChatEntry, mode TranscriptRenderMode, l l10n.Localizer) string {
	return strings.Join(EntryTextPartsIn(entry, mode, l), "\n")
}

// MaterializedChatEntryIn renders a single stored item for a particular reader.
func MaterializedChatEntryIn(item *core.TranscriptItem, frontier uint64, l l10n.Localizer) core.ChatEntry {
	entry := MaterializedChatEntry(item, frontier)
	if entry.ToolSummary != nil {
		summary := EntryTextIn(&entry, TranscriptRenderModeRich, l)
		entry.ToolSummary = &summary
	}
	entry.Text = EntryTextIn(&entry, TranscriptRenderModeRaw, l)
	return entry
}

// ItemUpdateOrdinal is the latest relay ordinal at which this item's
// rendered form can have changed. It is the entry's update cursor, so a
// remote viewer polling with `after_seq` receives an entry again only when
// the projection says the entry moved: stamping every entry with the
// frontier retransmits the whole window on every event.
//
// Overshooting is safe and undershooting is not, so an item whose changes
// the projection records no ordinal for keeps the frontier. Those are the
// bodies the projection edits in place — thoughts, tool calls, plans, and
// loose terminal output — and they stay conservative until the projection
// records a change ordinal for them the way it already does for agent
// messages.
func ItemUpdateOrdinal(item *core.TranscriptItem, frontier uint64) uint64 {
	var latest uint64
	switch item.Body.(type) {
	// Created once and never revisited, so the creating event is exact.
	case core.TranscriptBodyMessage, core.TranscriptBodyUser, core.TranscriptBodySystem, core.TranscriptBodyPlanProposal:
		latest = item.Position
	// Every appended chunk records the ordinal that appended it. Closing the
	// stream is the only other edit and nothing rendered reads it.
	case core.TranscriptBodyAgent:
		latest = frontier
		if item.LatestContentEventOrdinal != nil {
			latest = *item.LatestContentEventOrdinal
		}
	default:
		latest = frontier
	}
	return max(latest, item.Position)
}

// MaterializedChatEntryWithDiffstats converts one item. exactDiffstats nil
// is Rust's None: the diffstats come from the call's own content.
func MaterializedChatEntryWithDiffstats(item *core.TranscriptItem, frontier uint64, exactDiffstats *[]string) core.ChatEntry {
	return MaterializedChatEntryWithOutputs(item, core.TerminalOutputsOf([]core.TranscriptItem{*item}), frontier, exactDiffstats)
}

// decodeToolCall is the stored call decoded, or nil, with a warning logged,
// when it does not decode.
func decodeToolCall(item *core.TranscriptItem, call *core.OpaqueToolCall) *acp.ToolCall {
	decoded, err := call.Decode()
	if err != nil {
		slog.Warn("could not decode a stored tool call; rendering it as invalid",
			"stable_id", item.StableID, "error", err)
		return nil
	}
	return &decoded
}

// stableToolCall is call in the stable schema's types, which the core's
// terminal fallback rule reads.
func stableToolCall(call *acp.ToolCall) (schema.ToolCall, bool) {
	var stable schema.ToolCall
	encoded, err := json.Marshal(call)
	if err != nil {
		return stable, false
	}
	return stable, json.Unmarshal(encoded, &stable) == nil
}

func isFallbackTerminalToolCall(call *acp.ToolCall) bool {
	stable, ok := stableToolCall(call)
	return ok && core.IsFallbackTerminalToolCall(&stable)
}

func toolRawOnly(call *acp.ToolCall, outputs []core.TerminalOutputRecord) bool {
	if !isFallbackTerminalToolCall(call) || len(outputs) == 0 {
		return false
	}
	for i := range outputs {
		if !outputs[i].ExitedCleanly() {
			return false
		}
	}
	return true
}

// MaterializedChatEntryWithOutputs renders a stored item with its associated terminal records.
func MaterializedChatEntryWithOutputs(item *core.TranscriptItem, outputs *core.TerminalOutputs[core.TerminalOutputRecord], frontier uint64, exactDiffstats *[]string) core.ChatEntry {
	var entry core.ChatEntry
	words := core.TranscriptBodyWords(item.Body)
	switch body := item.Body.(type) {
	case core.TranscriptBodyUser:
		entry = core.ChatEntryPlain(item.Position, EntryRole(item), core.MaterializedContentText(body.Content))
		entry.Words = words
	case core.TranscriptBodyMessage:
		if body.Event.IsDecisionResponse() {
			entry = core.ChatEntryDecisionResponse(item.Position, body.Event)
		} else {
			entry = core.ChatEntryReceivedMessage(item.Position, body.Event)
		}
	case core.TranscriptBodyAgent:
		entry = core.ChatEntryPlain(item.Position, core.ChatRoleAgent, core.MaterializedChunksText(body.Chunks))
	case core.TranscriptBodyThought:
		entry = core.ChatEntryPlain(item.Position, core.ChatRoleThought, core.MaterializedChunksText(body.Chunks))
	case core.TranscriptBodyTool:
		terminalOutputs := outputs.ForTool(item.StableID)
		call := decodeToolCall(item, &body.Call)
		var title string
		status := core.ToolStatusPending
		if call != nil {
			title = call.Title
			callStatus := acp.ToolCallStatusPending
			if call.Status != nil {
				callStatus = *call.Status
			}
			status = core.ToolStatusOf(callStatus)
		} else {
			words = &transcript.InvalidToolCallWords
			title = words.English()
		}
		stableID := item.StableID
		entry = core.ChatEntryTool(item.Position, title, &stableID, status)
		entry.Words = words
		if call != nil {
			presentation := transcript.MaterializedToolCallPresentationWithTerminals(body.Presentation, call, terminalOutputs)
			// Inline chat still shows the full command while the raw call is
			// available. The materialized row stores only its label.
			if presentation.Source.IsEmpty() {
				presentation.Source = transcript.ToolCallPresentation(call).Source
			}
			summary := presentation.Summary
			entry.ToolSummary = &summary
			entry.ToolPresentation = &presentation
			entry.ToolInput = call.RawInput
			entry.ToolError = transcript.ToolErrorDetail(call.RawOutput)
			fallbackTerminal := isFallbackTerminalToolCall(call)
			callStatus := acp.ToolCallStatusPending
			if call.Status != nil {
				callStatus = *call.Status
			}
			entry.ToolContent = transcript.ToolContentDetails(call.Content, terminalOutputs, call.RawOutput, core.ToolStatusOf(callStatus))
			if exactDiffstats != nil {
				entry.ToolDiffstats = slices.Clone(*exactDiffstats)
			} else {
				entry.ToolDiffstats = transcript.ToolDiffPaths(call.Content)
			}
			entry.ToolLocations = transcript.ToolLocationDetails(call.Locations)
			// Successful fallback calls replace the successful standalone
			// terminal blocks Rich already omitted. Raw mode still keeps
			// every command, while failures remain visible everywhere.
			entry.RawOnly = toolRawOnly(call, terminalOutputs)
			if fallbackTerminal && callStatus == acp.ToolCallStatusFailed {
				details := entry.ToolContent
				entry.ToolContent = nil
				if len(details) > 0 {
					summary = sanitizeBeforeNewline(summary)
					entry.TerminalOutput = preparedTerminalOutput(details)
					shown := browserLineWords(summary, entry.TerminalOutput)
					entry.Words = &shown
				}
			}
		}
	case core.TranscriptBodyTerminalOutput:
		detail := transcript.TerminalOutputDetail(&body.Record)
		message := detail.Message()
		if body.FirstErrorLine != nil {
			message = l10n.Msg("%s\n%s", *body.FirstErrorLine, message)
		}
		entry = core.ChatEntryPlain(item.Position, core.ChatRoleSystem, message.English())
		// How the terminal ended is one line, and sanitizing never lets the
		// output above it run into it, so it is the last line. A copy, so
		// the row does not keep the output alive.
		entry.TerminalOutput = []core.ToolDetail{{Words: detail.Words}}
		// Output no tool call refers to is a whole block per command. A
		// command that ended cleanly says nothing the decluttered feed
		// needs, so only the raw transcript carries it; anything abnormal
		// stays visible everywhere.
		entry.RawOnly = body.Record.ExitedCleanly()
	case core.TranscriptBodyPlan:
		var plan acp.Plan
		var lines []core.PlanLine
		if err := json.Unmarshal(body.Plan, &plan); err != nil {
			slog.Warn("could not decode a stored plan; rendering it empty", "stable_id", item.StableID, "error", err)
		} else {
			for _, line := range plan.Entries {
				lines = append(lines, core.PlanLine{
					Text:   core.SanitizeTerminalText(line.Content),
					Status: core.PlanStatusOf(line.Status),
				})
			}
		}
		entry = core.ChatEntryPlan(item.Position, lines)
	case core.TranscriptBodyPlanProposal:
		entry = core.ChatEntryPlain(item.Position, core.ChatRolePlanProposal, body.Plan)
	case core.TranscriptBodySystem:
		entry = core.ChatEntryPlain(item.Position, core.ChatRoleSystem, body.Text)
		entry.Words = words
	}
	entry.Seq = ItemUpdateOrdinal(item, frontier)
	recordedAt := item.CreatedAtMs
	entry.RecordedAtMs = &recordedAt
	entry.Revision = 0
	if item.LastChangedAtMs > 0 {
		entry.Revision = uint64(item.LastChangedAtMs)
	}
	// A finished call is not updated again, so its last change is its end.
	if entry.Role == core.ChatRoleTool && entry.ToolStatus != nil &&
		(*entry.ToolStatus == core.ToolStatusCompleted || *entry.ToolStatus == core.ToolStatusFailed) {
		ended := item.LastChangedAtMs
		entry.ToolEndedAtMs = &ended
	}
	switch item.Body.(type) {
	case core.TranscriptBodyAgent, core.TranscriptBodyThought:
		messageID := item.StableID
		entry.MessageID = &messageID
	default:
	}
	stableID := item.StableID
	entry.StableID = &stableID
	entry.ToolDetailTrimmed = core.TranscriptBodyHasTrimmedDetail(item.Body)
	entry.Source = core.TranscriptSource{Item: item}
	return entry
}

// ToolDetailChatEntry renders a reloaded body with the same identity and
// timestamps as its row.
func ToolDetailChatEntry(original *core.TranscriptItem, frontier uint64, body core.TranscriptBody) core.ChatEntry {
	item := *original
	item.Body = body
	var exact *[]string
	if diffstats, ok := transcript.MaterializedToolDiffstats(&item); ok {
		exact = &diffstats
	}
	return MaterializedChatEntryWithDiffstats(&item, frontier, exact)
}

// ToolDetailPatches is the stored patches of a call's diff content.
func ToolDetailPatches(call *core.OpaqueToolCall) []core.DiffPatch {
	var decoded schema.ToolCall
	if err := json.Unmarshal(call.Value(), &decoded); err != nil {
		return []core.DiffPatch{}
	}
	patches := []core.DiffPatch{}
	for i := range decoded.Content {
		content := &decoded.Content[i]
		if content.Kind == schema.ToolCallContentKindDiff && content.Diff != nil {
			patches = append(patches, core.PatchOf(content.Diff))
		}
	}
	return patches
}

// decisionResponseLabel is the label of the user's answer to a Decision Card.
var decisionResponseLabel = l10n.MsgC("transcript role", "You · Decision")

// UserLabel is the label of a user's row, for each surface to word for its
// reader.
func UserLabel(entry *core.ChatEntry) l10n.Message {
	if entry.IncomingMessage != nil && entry.IncomingMessage.IsDecisionResponse() {
		return decisionResponseLabel
	}
	return userItemLabel(entry.Source.Item)
}

// userItemLabel is the label of a stored user row, which can be a retry
// Mjolnir sent. An entry not stored yet has no item: the person just sent it.
func userItemLabel(item *core.TranscriptItem) l10n.Message {
	if item != nil && strings.HasPrefix(item.StableID, "user:quota-retry-") {
		return l10n.MsgC("transcript role", "Automatic · quota recovery")
	}
	if item != nil {
		if commandID, ok := strings.CutPrefix(item.StableID, "user:"); ok && core.IsCapacityRetryCommand(commandID) {
			return l10n.MsgC("transcript role", "Automatic · server retry")
		}
	}
	return l10n.MsgC("transcript role", "You")
}

func BrowserEntry(entry *core.ChatEntry) BrowserTranscriptEntry {
	return browserEntryWithDisplay(entry, DefaultBrowserToolDisplay(), nil)
}

func toolDisplaySource(entry *core.ChatEntry) string {
	if entry.ToolPresentation == nil {
		return transcript.ToolDisplayTitle(entry.Text)
	}
	return entry.ToolPresentation.Source.Text()
}

// A trailing CR pairs with the newline between parts. Escape sequences
// cannot cross the newline, so each part can otherwise be sanitized alone.
func sanitizeBeforeNewline(text string) string {
	return core.SanitizeTerminalText(strings.TrimSuffix(text, "\r"))
}

// preparedTerminalOutput splits each detail at the same boundaries as
// ToolDetail.Message, before sanitization can turn nonempty output into
// an empty line. Raw, Rich and the browser share the sanitized text.
func preparedTerminalOutput(details []core.ToolDetail) []core.ToolDetail {
	parts := make([]core.ToolDetail, 0, 2*len(details))
	for i, d := range details {
		if d.Text != "" || d.Words.IsZero() {
			var text string
			if !d.Words.IsZero() || i+1 < len(details) {
				text = sanitizeBeforeNewline(d.Text)
			} else {
				text = core.SanitizeTerminalText(d.Text)
			}
			parts = append(parts, core.ToolDetail{Text: text})
		}
		if !d.Words.IsZero() {
			parts = append(parts, core.ToolDetail{Words: d.Words})
		}
	}
	return parts
}

// browserLineWords keeps just the part of a failed command that can fit
// on a browser line. Count only literal bytes and newlines since translated
// statuses can only add to them. Keep the first character beyond the cut so
// TruncateBrowserLine still knows to append the reader's truncation marker.
func browserLineWords(summary string, parts []core.ToolDetail) l10n.Message {
	// A short string can still point into a large sanitizer buffer.
	clip := func(text string, room int) string {
		if len(text) <= room {
			return strings.Clone(text)
		}
		return keepToClip(text, room)
	}
	words := l10n.Msg("%s", clip(summary, BrowserLineBytes))
	shown := len(summary)
	for _, part := range parts {
		if shown > BrowserLineBytes {
			break
		}
		shown++ // newline
		if part.Words.IsZero() {
			words = l10n.Msg("%s\n%s", words, clip(part.Text, BrowserLineBytes-shown))
			shown += len(part.Text)
		} else {
			words = l10n.Msg("%s\n%s", words, part.Words)
		}
	}
	return words
}

func browserEntryWithDisplay(entry *core.ChatEntry, display BrowserToolDisplay, previewFor func(*core.ChatEntry) *BrowserToolPreview) BrowserTranscriptEntry {
	display = display.normalized()
	var role, label string
	var labelWords l10n.Message
	switch entry.Role {
	case core.ChatRoleUser:
		role, labelWords = "user", UserLabel(entry)
	case core.ChatRoleMessage:
		if entry.IncomingMessage == nil {
			panic("message entry metadata")
		}
		role, labelWords = "message", entry.IncomingMessage.MessageLabel()
	case core.ChatRoleAgent:
		role, labelWords = "agent", l10n.MsgC("transcript role", "Agent")
	case core.ChatRoleThought:
		role, labelWords = "thought", l10n.MsgC("transcript role", "Thinking")
	case core.ChatRoleTool:
		role, label = "tool", "Tool · "+ToolStateName(entry)
	case core.ChatRolePlan:
		role, labelWords = "plan", l10n.MsgC("transcript role", "Plan")
	case core.ChatRolePlanProposal:
		role, labelWords = "plan-proposal", l10n.MsgC("transcript role", "Proposed plan")
	default:
		role, label = "system", "Mjolnir"
	}
	if !labelWords.IsZero() {
		label = labelWords.English()
	}
	var source []string
	switch entry.Role {
	case core.ChatRolePlan:
		for _, line := range entry.Plan {
			marker := "○"
			switch line.Status {
			case core.PlanStatusPending:
			case core.PlanStatusRunning:
				marker = "●"
			case core.PlanStatusCompleted:
				marker = "✓"
			}
			source = append(source, marker+" "+line.Text)
		}
	case core.ChatRoleTool:
		// The remote viewer mirrors the TUI's Rich feed: the parser-derived
		// summary plus any diffstat, not the full Raw detail. Summaries are
		// present while a call is pending too, so the title never changes
		// shape merely because the call completed.
		summary := entry.Text
		if entry.ToolSummary != nil {
			summary = *entry.ToolSummary
			if entry.Words != nil {
				summary = entry.Words.English()
			}
		}
		source = append([]string{summary}, entry.ToolDiffstats...)
	default:
		source = rustLines(entry.Text)
	}
	// Expanded notices retain the stored text, including long review
	// paragraphs.
	disclosures := TranscriptDisclosures(entry.Role, source, entry.Words)
	var commandID *string
	if item := entry.Source.Item; item != nil {
		if id, ok := strings.CutPrefix(item.StableID, "user:"); ok {
			commandID = &id
		} else if id, ok := strings.CutPrefix(item.StableID, "shell:"); ok {
			commandID = &id
		}
	}
	decisionReceipt := entry.Role == core.ChatRoleUser &&
		entry.IncomingMessage != nil && entry.IncomingMessage.IsDecisionResponse() &&
		entry.MessageID != nil
	var stableID *string
	switch {
	case entry.Role == core.ChatRoleMessage:
		stableID = cloneString(entry.MessageID)
	case decisionReceipt:
		// A decision response keeps the message identity it carried as a
		// received message, so its published row identity does not change
		// shape with its new role.
		stableID = cloneString(entry.MessageID)
	case entry.Role == core.ChatRoleTool:
		stableID = cloneString(entry.StableID)
	case entry.Source.Item != nil:
		if _, ok := entry.Source.Item.Body.(core.TranscriptBodyTerminalOutput); ok {
			stableID = cloneString(entry.StableID)
		}
	}
	wholeLines := entry.Role == core.ChatRoleMessage || decisionReceipt
	var toolStatus *string
	if entry.Role == core.ChatRoleTool {
		state := ToolStateName(entry)
		toolStatus = &state
	}
	var diffstats []BrowserDiffStat
	for _, line := range entry.ToolDiffstats {
		if stat, ok := ParseDiffstat(line); ok {
			diffstats = append(diffstats, stat)
		}
	}
	words := entry.Words
	var lastLineWords *l10n.Message
	if entry.Role == core.ChatRoleSystem && len(entry.TerminalOutput) > 0 {
		lastLineWords = &entry.TerminalOutput[0].Words
	}
	var titleWords *l10n.Message
	var toolTitle string
	var toolPreview *BrowserToolPreview
	if entry.Role == core.ChatRoleTool && display.Layout == core.ToolOutputInline {
		if entry.ToolSummary == nil {
			titleWords = words
		}
		toolTitle = core.SanitizeTerminalText(strings.TrimSpace(toolDisplaySource(entry)))
		sourceLines := ToolInlinePreviewLines(entry)
		if previewFor != nil {
			toolPreview = previewFor(entry)
		} else {
			toolPreview = SelectToolPreview(sourceLines, display.OutputLines)
		}
	}
	return BrowserTranscriptEntry{
		Words:             words,
		WholeLines:        wholeLines,
		LabelWords:        labelWords,
		Disclosures:       disclosures,
		CommandID:         commandID,
		StableID:          stableID,
		ToolDetailTrimmed: entry.ToolDetailTrimmed,
		ID:                entry.StartSeq,
		UpdatedSeq:        entry.Seq,
		Role:              role,
		Label:             label,
		RecordedAtMs:      cloneInt64(entry.RecordedAtMs),
		ToolEndedAtMs:     cloneInt64(entry.ToolEndedAtMs),
		Generated:         entry.Role == core.ChatRoleUser && !entry.IsUserAuthored(),
		Lines:             browserLines(source, wholeLines),
		Glyph:             EntryGlyph(entry),
		Tone:              EntryTone(entry),
		ToolStatus:        toolStatus,
		ToolTitle:         toolTitle,
		ToolTitleWords:    titleWords,
		LastLineWords:     lastLineWords,
		ToolPreview:       toolPreview,
		Diffstats:         diffstats,
	}
}

// browserLines is a row's lines as the projection keeps them: whole for a
// message a person or a session wrote, and otherwise only as much as each
// request needs to clip them in its reader's language (WordedIn).
func browserLines(source []string, whole bool) []string {
	lines := make([]string, len(source))
	for i, line := range source {
		if !whole {
			line = keepToClip(line, BrowserLineBytes)
		}
		lines[i] = line
	}
	return lines
}

func cloneString(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// rustLines is Rust's str::lines: lines split on `\n`, each without a
// trailing `\r`, and no final empty line for a trailing newline.
func rustLines(text string) []string {
	lines := []string{}
	for text != "" {
		line, rest, found := strings.Cut(text, "\n")
		if found {
			// Only a carriage return before a line feed ends the line.
			line = strings.TrimSuffix(line, "\r")
		}
		lines = append(lines, line)
		text = rest
	}
	return lines
}

// BrowserProjectionEntries builds the rows the browser receives from the
// same collapse decisions the Rich terminal renderer uses. Each tool
// retains its own identity and update cursor for incremental delivery.
func BrowserProjectionEntries(entries []core.ChatEntry, collapse []EntryCollapse, lastCompactionSeq uint64) []core.ChatEntry {
	var projected []core.ChatEntry
	index := 0
	for index < len(entries) {
		switch collapse[index].Kind {
		case EntryCollapseNone, EntryCollapseExpanded:
			entry := &entries[index]
			if entry.StartSeq > lastCompactionSeq && !entry.RawOnly {
				projected = append(projected, *entry)
			}
			index++
		case EntryCollapseOmitted, EntryCollapseHidden, EntryCollapseGroupMember:
			index++
		case EntryCollapseSummary:
			end := collapse[index].End
			group := streakGroup(entries, index, end)
			if group.Thought >= 0 && entries[group.Thought].StartSeq > lastCompactionSeq {
				projected = append(projected, entries[group.Thought])
			}
			for _, i := range group.Tools {
				if entries[i].StartSeq > lastCompactionSeq {
					projected = append(projected, entries[i])
				}
			}
			index = end
		}
	}
	return projected
}

// RichPresentationKey changes when Rich folds or reorders entries. Ordinary
// tool appends and content updates use the incremental cursor.
func RichPresentationKey(entries []core.ChatEntry, collapse []EntryCollapse, lastCompactionSeq uint64) string {
	return RichPresentationKeyWithDisplay(entries, collapse, lastCompactionSeq, DefaultBrowserToolDisplay())
}

// RichPresentationKeyWithDisplay includes the tool display settings so a
// browser holding the previous layout replaces its rows when Settings change.
func RichPresentationKeyWithDisplay(entries []core.ChatEntry, collapse []EntryCollapse, lastCompactionSeq uint64, display BrowserToolDisplay) string {
	display = display.normalized()
	digest := sha256.New()
	if display == DefaultBrowserToolDisplay() {
		digest.Write([]byte("rich-presentation-v3"))
	} else {
		digest.Write([]byte("rich-presentation-v3:" + string(display.Layout) + ":" + strconv.Itoa(display.OutputLines)))
	}
	writeSeq := func(seq uint64) {
		var encoded [8]byte
		binary.LittleEndian.PutUint64(encoded[:], seq)
		digest.Write(encoded[:])
	}
	index := 0
	for index < len(entries) {
		if entries[index].AwaitingApproval && entries[index].StartSeq > lastCompactionSeq && display.Layout == core.ToolOutputGrouped {
			digest.Write([]byte("A"))
			writeSeq(entries[index].StartSeq)
		}
		switch collapse[index].Kind {
		case EntryCollapseSummary:
			end := collapse[index].End
			// Only thoughts that move or fold change the order of existing rows.
			for i := index; i < end; i++ {
				e := &entries[i]
				if e.StartSeq <= lastCompactionSeq {
					continue
				}
				if e.RawOnly {
					digest.Write([]byte("O"))
					digest.Write(RoleTag(e.Role))
					writeSeq(e.StartSeq)
				} else if e.Role == core.ChatRoleThought && i > index {
					digest.Write([]byte("T"))
					writeSeq(entries[index].StartSeq)
					writeSeq(e.StartSeq)
				}
			}
			index = end
		case EntryCollapseHidden, EntryCollapseOmitted:
			if entries[index].StartSeq <= lastCompactionSeq {
				index++
				continue
			}
			if collapse[index].Kind == EntryCollapseHidden {
				digest.Write([]byte("H"))
			} else {
				digest.Write([]byte("O"))
			}
			digest.Write(RoleTag(entries[index].Role))
			writeSeq(entries[index].StartSeq)
			index++
		default:
			index++
		}
	}
	return core.LowerHex(digest.Sum(nil))
}

func RoleTag(role core.ChatRole) []byte {
	switch role {
	case core.ChatRoleUser:
		return []byte("user")
	case core.ChatRoleMessage:
		return []byte("message")
	case core.ChatRoleAgent:
		return []byte("agent")
	case core.ChatRoleThought:
		return []byte("thought")
	case core.ChatRoleTool:
		return []byte("tool")
	case core.ChatRolePlan:
		return []byte("plan")
	case core.ChatRolePlanProposal:
		return []byte("plan-proposal")
	case core.ChatRoleSystem:
		return []byte("system")
	}
	panic(fmt.Sprintf("unclassified ChatRole %q", role))
}

// EntryTone is the semantic colour name for one entry.
//
// A tool takes its tone from its state, because a failed tool call is the
// one thing in a transcript a person most needs to find.
func EntryTone(entry *core.ChatEntry) string {
	switch entry.Role {
	case core.ChatRoleUser:
		return "user"
	case core.ChatRoleMessage:
		return "message"
	case core.ChatRoleAgent:
		return "agent"
	case core.ChatRoleThought:
		return "thinking"
	case core.ChatRoleTool:
		switch {
		case entry.EndedAfterInterrupt:
			return "system"
		case entry.AwaitingApproval:
			return "approval"
		}
		status := core.ToolStatusPending
		if entry.ToolStatus != nil {
			status = *entry.ToolStatus
		}
		switch status {
		case core.ToolStatusPending, core.ToolStatusRunning:
			return "running"
		case core.ToolStatusCompleted:
			return "done"
		case core.ToolStatusFailed:
			return "failed"
		}
		panic(fmt.Sprintf("unclassified ToolStatus %q", status))
	case core.ChatRolePlan:
		return "plan"
	case core.ChatRolePlanProposal:
		return "plan-proposal"
	case core.ChatRoleSystem:
		return "system"
	}
	panic(fmt.Sprintf("unclassified ChatRole %q", entry.Role))
}

// ParseDiffstat reads back what `format_diffstat` wrote.
//
// It emits the path, two spaces, `+{insertions}`, a space, and
// `-{deletions}` using a Unicode MINUS SIGN. Parsing it here rather than in
// the browser keeps one definition of the format beside the code that
// produces it, and means a line that does not match is dropped rather than
// mangled.
func ParseDiffstat(line string) (BrowserDiffStat, bool) {
	split := strings.LastIndex(line, "  ")
	if split < 0 {
		return BrowserDiffStat{}, false
	}
	path, counts := line[:split], line[split+2:]
	added, removed, ok := strings.Cut(counts, " ")
	if !ok {
		return BrowserDiffStat{}, false
	}
	addedDigits, ok := strings.CutPrefix(added, "+")
	if !ok {
		return BrowserDiffStat{}, false
	}
	insertions, err := parseRustUint32(addedDigits)
	if err != nil {
		return BrowserDiffStat{}, false
	}
	removedDigits, ok := strings.CutPrefix(removed, "−")
	if !ok {
		if removedDigits, ok = strings.CutPrefix(removed, "-"); !ok {
			return BrowserDiffStat{}, false
		}
	}
	deletions, err := parseRustUint32(removedDigits)
	if err != nil {
		return BrowserDiffStat{}, false
	}
	return BrowserDiffStat{Path: strings.TrimSpace(path), Insertions: insertions, Deletions: deletions}, true
}

// parseRustUint32 is Rust's str::parse::<u32>.
func parseRustUint32(text string) (uint32, error) {
	value, err := parseRustUint64(text)
	if err != nil || value > math.MaxUint32 {
		return 0, strconv.ErrRange
	}
	return uint32(value), nil
}

// TruncateBrowserLine is line as a reader of l's language is shown it: whole
// when it fits BrowserLineBytes, otherwise as much of its start as fits whole
// characters beside the marker in l, which says the rest is left out. The
// marker's length depends on the language, so a line is clipped only once its
// reader is known.
func TruncateBrowserLine(l l10n.Localizer, line string) string {
	if len(line) <= BrowserLineBytes {
		return line
	}
	marker := l.T("… [truncated]")
	end := BrowserLineBytes - len(marker)
	for !utf8.RuneStart(line[end]) {
		end--
	}
	return line[:end] + marker
}

// keepToClip is text, or when it is longer than room bytes a copy of its
// start through the character that does not fit: everything
// TruncateBrowserLine shows of it in any language, and still too long, so it
// is still clipped. A copy, so a row does not keep a large output alive.
func keepToClip(text string, room int) string {
	if len(text) <= room {
		return text
	}
	end := room + 1
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end++
	}
	return strings.Clone(text[:end])
}

const ToolAwaitingApproval = "waiting for approval"

func ToolStatusName(status core.ToolStatus) string {
	switch status {
	case core.ToolStatusCompleted:
		return "done"
	case core.ToolStatusFailed:
		return "failed"
	default:
		return "running"
	}
}

// ToolEndedAfterInterrupt is the state a tool row names for a call that
// ended after its turn was interrupted.
const ToolEndedAfterInterrupt = "ended after interrupt"

// ToolStateName is the state a tool row names: its call's status, except
// for a call that ended after its turn was interrupted.
func ToolStateName(entry *core.ChatEntry) string {
	switch {
	case entry.EndedAfterInterrupt:
		return ToolEndedAfterInterrupt
	case entry.AwaitingApproval:
		return ToolAwaitingApproval
	case entry.ToolStatus == nil:
		return ToolStatusName(core.ToolStatusPending)
	default:
		return ToolStatusName(*entry.ToolStatus)
	}
}

// EntryRenderFingerprint is the cache identity of the entry and its
// list-derived presentation. It never leaves the process, so it hashes the
// same fields as Rust does, with FNV-1a in place of Rust's DefaultHasher.
func EntryRenderFingerprint(entry *core.ChatEntry) uint64 {
	hasher := fnv.New64a()
	var encoded [8]byte
	for _, value := range []uint64{entry.StartSeq, entry.Revision} {
		binary.LittleEndian.PutUint64(encoded[:], value)
		hasher.Write(encoded[:])
	}
	for _, flag := range []bool{entry.RawOnly, entry.LeadingOmitted, entry.ToolDetailTrimmed, entry.EndedAfterInterrupt, entry.AwaitingApproval} {
		if flag {
			hasher.Write([]byte{1})
		} else {
			hasher.Write([]byte{0})
		}
	}
	return hasher.Sum64()
}

// CollapsedSessionRestartStates marks all but the newest restart in each run
// of restart markers. Entries omitted from the selected feed do not
// interrupt a run, because they cannot be visible between the markers. Raw
// mode has no omitted entries, while Rich omits clean terminal output. The
// returned positions let browser and TUI presentation use the same
// adjacency rule without mutating the durable transcript or its cursors.
func CollapsedSessionRestartStates(entries []core.ChatEntry, mode TranscriptRenderMode) []bool {
	hidden := make([]bool, len(entries))
	latestRestart := -1
	for index := range entries {
		entry := &entries[index]
		if mode == TranscriptRenderModeRich && entry.RawOnly {
			continue
		}
		if entry.IsSessionRestart() {
			if latestRestart >= 0 {
				hidden[latestRestart] = true
			}
			latestRestart = index
		} else {
			latestRestart = -1
		}
	}
	return hidden
}

// RestartCollapseWindowStartSeq is the conservative reset boundary for a
// browser feed whose previous restart marker may have been removed by a
// later projection. The wire shape only carries one `window_start_seq`, so
// use the newest replacement marker across all collapsed runs. This can
// resend a little history, but it guarantees a client never retains a
// hidden entry in its append-only DOM.
func RestartCollapseWindowStartSeq(entries []core.ChatEntry, collapsedRestarts []bool, mode TranscriptRenderMode) *uint64 {
	latestRestart := -1
	var boundary *uint64
	for index := range entries {
		entry := &entries[index]
		if mode == TranscriptRenderModeRich && entry.RawOnly {
			continue
		}
		if entry.IsSessionRestart() {
			if latestRestart >= 0 && collapsedRestarts[latestRestart] {
				seq := entry.Seq
				if boundary != nil {
					seq = max(seq, *boundary)
				}
				boundary = &seq
			}
			latestRestart = index
		} else {
			latestRestart = -1
		}
	}
	return boundary
}

// EntryCollapseStates groups ordinary tools and thoughts in Rich grouped mode.
// Raw-only entries are transparent. Approval requests always stand alone.
func EntryCollapseStates(entries []core.ChatEntry, mode TranscriptRenderMode, tools core.ToolOutput, expandedToolCalls map[uint64]struct{}) []EntryCollapse {
	states := make([]EntryCollapse, len(entries))
	expanded := func(index int) bool {
		_, ok := expandedToolCalls[entries[index].StartSeq]
		return ok
	}
	if mode == TranscriptRenderModeRich {
		for index := range entries {
			entry := &entries[index]
			if entry.RawOnly {
				states[index] = EntryCollapse{Kind: EntryCollapseOmitted}
			} else if (entry.Role == core.ChatRoleTool || entry.ToolDetailTrimmed) && expanded(index) {
				states[index] = EntryCollapse{Kind: EntryCollapseExpanded}
			}
		}
	}
	if mode != TranscriptRenderModeRich {
		for index, hidden := range CollapsedSessionRestartStates(entries, mode) {
			if hidden {
				states[index] = EntryCollapse{Kind: EntryCollapseHidden}
			}
		}
		return states
	}
	streakMember := func(index int) bool {
		entry := &entries[index]
		return tools == core.ToolOutputGrouped && !entry.RawOnly && (entry.Role == core.ChatRoleThought || entry.Role == core.ChatRoleTool && !entry.AwaitingApproval)
	}
	start := 0
	for start < len(entries) {
		if !streakMember(start) {
			start++
			continue
		}
		// end stops at the last visible member, so an omitted entry the
		// streak reached across is only inside it when another member
		// follows.
		end := start + 1
		cursor := start + 1
		for cursor < len(entries) {
			if streakMember(cursor) {
				cursor++
				end = cursor
			} else if entries[cursor].RawOnly {
				cursor++
			} else {
				break
			}
		}
		if end > start+1 || entries[start].Role == core.ChatRoleTool {
			states[start] = EntryCollapse{Kind: EntryCollapseSummary, End: end}
			// Non-head tools render under their own entry index so scroll
			// anchors, detail hydration, and click targets follow each call.
			// Omitted entries and superseded thoughts remain hidden.
			for i := start + 1; i < end; i++ {
				if !entries[i].RawOnly && entries[i].Role == core.ChatRoleTool {
					states[i] = EntryCollapse{Kind: EntryCollapseGroupMember, Head: start}
				} else {
					states[i] = EntryCollapse{Kind: EntryCollapseHidden, Head: start}
				}
			}
		}
		start = end
	}
	// Apply restart coalescing last: unlike tool streaks, restart markers
	// are never streak members, but keeping this pass last makes that
	// invariant explicit if more Rich collapse rules are added later.
	for index, hidden := range CollapsedSessionRestartStates(entries, mode) {
		if hidden {
			states[index] = EntryCollapse{Kind: EntryCollapseHidden}
		}
	}
	return states
}

const DefaultVisibleToolGroupSize = 4

// StreakGroupInfo identifies the newest thought and chronological tools by
// source index. The first tool owns the fold even when a thought moves.
type StreakGroupInfo struct {
	Thought int // -1 if absent
	Tools   []int
	Key     uint64
}

func streakGroup(entries []core.ChatEntry, start, end int) StreakGroupInfo {
	group := StreakGroupInfo{Thought: -1}
	for i := start; i < end; i++ {
		e := &entries[i]
		if e.RawOnly {
			continue
		}
		if e.Role == core.ChatRoleThought {
			group.Thought = i
		} else if e.Role == core.ChatRoleTool {
			if len(group.Tools) == 0 {
				group.Key = e.StartSeq
			}
			group.Tools = append(group.Tools, i)
		}
	}
	return group
}

// EntryGlyph is the mark the browser projection sends for one entry. The
// browser always has UTF-8, so these stay Unicode; a terminal reads its
// marks from the symbol set in force instead (mj-chat's `role_glyph`),
// because a Linux console or a locale without UTF-8 draws mojibake for them.
func EntryGlyph(entry *core.ChatEntry) string {
	switch entry.Role {
	case core.ChatRoleUser:
		return "❯"
	case core.ChatRoleMessage:
		return "←"
	case core.ChatRoleAgent:
		return "●"
	case core.ChatRoleThought:
		return "○"
	case core.ChatRolePlan:
		return "◇"
	case core.ChatRolePlanProposal:
		return "◈"
	case core.ChatRoleTool:
		switch {
		case entry.EndedAfterInterrupt:
			return "■"
		case entry.AwaitingApproval:
			return "?"
		}
		status := core.ToolStatusPending
		if entry.ToolStatus != nil {
			status = *entry.ToolStatus
		}
		switch status {
		case core.ToolStatusPending, core.ToolStatusRunning:
			return "●"
		case core.ToolStatusCompleted:
			return "✓"
		case core.ToolStatusFailed:
			return "×"
		}
		panic(fmt.Sprintf("unclassified ToolStatus %q", status))
	case core.ChatRoleSystem:
		return "─"
	}
	panic(fmt.Sprintf("unclassified ChatRole %q", entry.Role))
}

func MaterializedBrowserTranscript(session *core.MaterializedSession) WebBrowserTranscript {
	return BrowserTranscript(MaterializedChatEntries(session), session.AppliedEventOrdinal, 0, nil)
}

// BrowserToolDetailLoader loads the full entry of a tool call whose stored row
// was compacted for retention. It returns nil when the detail is unavailable.
type BrowserToolDetailLoader func(*core.ChatEntry) *core.ChatEntry

type browserToolPreviewKey struct {
	startSeq uint64
	stableID string
}

type browserToolPreviewCache struct {
	revision uint64
	source   compactToolPreviewSource
}

func browserToolPreviewKeyOf(entry *core.ChatEntry) browserToolPreviewKey {
	stableID := ""
	if entry.StableID != nil {
		stableID = *entry.StableID
	}
	return browserToolPreviewKey{startSeq: entry.StartSeq, stableID: stableID}
}

// BrowserTranscriptProjector reuses unchanged typed entries while
// recomputing collapse topology and cursors. Owned by one session's
// supervised background projection task.
type BrowserTranscriptProjector struct {
	entries []core.ChatEntry
	// published is the entries this projector last published, by id.
	published map[string]*BrowserTranscriptEntry
	// previews keeps the compact inline tool output source for the current
	// window after releaseRawViewDetail drops the full detail.
	previews map[browserToolPreviewKey]browserToolPreviewCache
}

// releaseRawViewDetail: a browser tool row renders its summary and
// diffstats only. The Raw-view detail below is read by the terminal
// renderer, which converts its own entries, so the browser projector does
// not keep it.
func releaseRawViewDetail(entries []core.ChatEntry) {
	for i := range entries {
		if entries[i].Role != core.ChatRoleTool {
			continue
		}
		entries[i].TerminalOutput = nil
		entries[i].ToolContent = nil
		entries[i].ToolInput = nil
		entries[i].ToolError = nil
		entries[i].ToolLocations = nil
	}
}

// Project projects session for the browser, with an exact update cursor on
// every entry.
//
// An entry that looks exactly as it did in the previous projection keeps
// the cursor it was published with, so a browser polling with `after_seq` is
// not sent it again. A changed entry gets the new frontier. This holds for
// every item kind and for changes the item itself does not record: a tool
// call marked ended by a later interrupt, or changes to collapse groups as
// the window slides.
func (p *BrowserTranscriptProjector) Project(session *core.MaterializedSession) WebBrowserTranscript {
	return p.ProjectWithDisplay(session, DefaultBrowserToolDisplay(), nil)
}

// ProjectWithDisplay projects session with the configured tool-call layout.
// loader supplies full tool details for compacted rows that need an inline
// output preview.
func (p *BrowserTranscriptProjector) ProjectWithDisplay(session *core.MaterializedSession, display BrowserToolDisplay, loader BrowserToolDetailLoader) WebBrowserTranscript {
	display = display.normalized()
	p.entries = MaterializedChatEntriesReusing(session, p.entries)
	previews := make(map[browserToolPreviewKey]browserToolPreviewCache)
	for i := range p.entries {
		entry := &p.entries[i]
		if entry.Role != core.ChatRoleTool {
			continue
		}
		key := browserToolPreviewKeyOf(entry)
		cached, hasCached := p.previews[key]
		if display.Layout != core.ToolOutputInline {
			if hasCached && cached.revision == entry.Revision {
				previews[key] = cached
			}
			continue
		}
		fresh := !entry.ToolDetailTrimmed && entry.ToolContent != nil
		switch {
		case fresh:
			cached = browserToolPreviewCache{revision: entry.Revision, source: compactToolPreviewLines(ToolInlinePreviewLines(entry))}
		case hasCached && cached.revision == entry.Revision:
		case loader != nil && entry.StableID != nil:
			if full := loader(entry); full != nil {
				cached = browserToolPreviewCache{revision: entry.Revision, source: compactToolPreviewLines(ToolInlinePreviewLines(full))}
			} else {
				cached = browserToolPreviewCache{revision: entry.Revision}
			}
		default:
			cached = browserToolPreviewCache{revision: entry.Revision, source: compactToolPreviewLines(ToolInlinePreviewLines(entry))}
		}
		previews[key] = cached
	}
	p.previews = previews
	var previewFor func(*core.ChatEntry) *BrowserToolPreview
	if display.Layout == core.ToolOutputInline {
		previewFor = func(entry *core.ChatEntry) *BrowserToolPreview {
			cached, ok := previews[browserToolPreviewKeyOf(entry)]
			if !ok {
				return nil
			}
			return cached.source.preview(display.OutputLines)
		}
	}
	releaseRawViewDetail(p.entries)
	transcript := browserTranscriptWithDisplay(p.entries, session.AppliedEventOrdinal, 0, nil, display, previewFor)
	first := len(p.published) == 0
	for _, entry := range transcript.Entries {
		// Freshly rendered rows have one owner until publication below.
		previous, found := p.published[entry.Identity()]
		switch {
		case found && sameRendering(previous, entry):
			entry.UpdatedSeq = previous.UpdatedSeq
		case found:
			entry.UpdatedSeq = transcript.LatestSeq
		case !first:
			entry.UpdatedSeq = max(entry.UpdatedSeq, transcript.LatestSeq)
		}
	}
	p.published = make(map[string]*BrowserTranscriptEntry, len(transcript.Entries))
	for _, entry := range transcript.Entries {
		p.published[entry.Identity()] = entry
	}
	return transcript
}

// SameRendering is whether two entries render the same for every reader,
// whatever cursor they carry. Either may be nil.
func (e *BrowserTranscriptEntry) SameRendering(other *BrowserTranscriptEntry) bool {
	if e == nil || other == nil {
		return e == other
	}
	return sameRendering(e, other)
}

// sameRendering is whether two published entries render the same, whatever
// cursor they carry: every field the wire sends, and every field WordedIn
// words them from for a reader.
func sameRendering(previous, next *BrowserTranscriptEntry) bool {
	return optionalStringEqual(previous.StableID, next.StableID) &&
		optionalStringEqual(previous.CommandID, next.CommandID) &&
		previous.ID == next.ID &&
		previous.Role == next.Role &&
		previous.Label == next.Label &&
		wiretypes.QuotaOptionalEqual(previous.RecordedAtMs, next.RecordedAtMs) &&
		wiretypes.QuotaOptionalEqual(previous.ToolEndedAtMs, next.ToolEndedAtMs) &&
		previous.Generated == next.Generated &&
		slices.Equal(previous.Lines, next.Lines) &&
		slices.EqualFunc(previous.Disclosures, next.Disclosures, transcriptDisclosureEqual) &&
		previous.Glyph == next.Glyph &&
		previous.Tone == next.Tone &&
		optionalStringEqual(previous.ToolStatus, next.ToolStatus) &&
		previous.ToolDetailTrimmed == next.ToolDetailTrimmed &&
		previous.ToolTitle == next.ToolTitle &&
		reflect.DeepEqual(previous.Words, next.Words) &&
		previous.WholeLines == next.WholeLines &&
		reflect.DeepEqual(previous.LabelWords, next.LabelWords) &&
		reflect.DeepEqual(previous.ToolTitleWords, next.ToolTitleWords) &&
		reflect.DeepEqual(previous.LastLineWords, next.LastLineWords) &&
		browserToolPreviewEqual(previous.ToolPreview, next.ToolPreview) &&
		slices.Equal(previous.Diffstats, next.Diffstats)
}

func optionalStringEqual(a, b *string) bool { return wiretypes.QuotaOptionalEqual(a, b) }
