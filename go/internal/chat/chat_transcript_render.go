// Port of mj-chat/src/chat/transcript/render.rs.

package chat

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/acp-go/schema"
	acp "github.com/BrokkAi/acp-go/schema/unstable"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/transcript"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

// renderTranscript draws the conversation pane.
//
// titleControls is the number of columns the host reserves at the right of
// the title row for its own chips; the title stops short of them. titleLead
// is the number of columns the host draws its own label into at the left of
// the title row; the title starts after them. paneFocused draws the border in
// the focused style, which is how a host with several panes shows which one
// has the keyboard.
func renderTranscript(frame *Frame, area uv.Rectangle, chat *ChatState, gestureActive bool, titleControls int, titleLead int, paneFocused bool) {
	renderStarted := time.Now()
	viewportHeight := max(area.Dy()-2, 0)
	chat.lastViewportHeight = viewportHeight
	block := Panel(paneFocused).
		WithStyle(Base()).
		WithPadding(Padding{Left: 1, Right: 1})
	inner := block.Inner(area)
	contentWidth := inner.Dx()
	window := chat.viewport(contentWidth, viewportHeight)
	// The window resolves and clamps the anchor: an anchor inside the last
	// screenful snaps back to following the tail.
	chat.anchor = window.anchor
	atTail := anchorIsBottom(window.anchor)
	top := window.top
	titleRoom := max(max(area.Dx()-2, 0)-titleControls, 0)
	title := transcriptTitleFitting(chat, core.EpochSeconds(), max(titleRoom-titleLead, 0))
	if titleLead > 0 {
		title.Spans = slices.Insert(title.Spans, 0, RawSpan(strings.Repeat(" ", titleLead)))
	}
	block = block.WithTitle(TruncateLineToWidth(title, titleRoom))
	frame.RenderWidget(block, area)
	visible := window.rows[:min(len(window.rows), inner.Dy())]
	visibleRows := len(visible)
	frame.RenderWidget(
		NewParagraph(TextFrom(visible...)).WithStyle(Style{}.Foreground(ThemePalette().Text)),
		inner,
	)
	for _, render := range chat.submissionRenders {
		slog.Debug("authoritative submission frame prepared",
			"target", "mj_chat::latency",
			"command_id", render.commandID,
			"render_ms", float64(time.Since(renderStarted))/float64(time.Millisecond),
			"elapsed_ms", float64(time.Since(render.at))/float64(time.Millisecond))
	}
	chat.submissionRenders = chat.submissionRenders[:0]
	if _, restoring := chat.anchor.(TranscriptAnchorRestoring); restoring {
		chat.transcriptClickTargets = chat.transcriptClickTargets[:0]
		chat.transcriptLinkFrame = nil
		chat.transcriptSelection = nil
		chat.transcriptSelectionInvalid = true
		chat.transcriptScrollbar.clearGeometry()
		return
	}
	chat.rebuildTranscriptClickTargets(inner, top, visibleRows)
	chat.recordTranscriptLinkFrame(inner, top, visibleRows)
	chat.registerTranscriptSurface(inner, top, visibleRows, atTail, gestureActive)
	trackWidth := 0
	if inner.Dx() > 0 {
		trackWidth = 1
	}
	track := uv.Rect(inner.Max.X, inner.Min.Y, trackWidth, inner.Dy())
	if geometry, ok := chat.updateTranscriptScrollbar(
		track,
		contentWidth,
		viewportHeight,
		top,
		chat.anchor,
	); ok {
		marks := make([]int, 0, len(chat.transcriptScrollbar.marks))
		for _, mark := range chat.transcriptScrollbar.marks {
			marks = append(marks, mark.trackRow)
		}
		RenderMarkedScrollbar(
			frame,
			geometry,
			marks,
			Style{}.Foreground(ThemePalette().Secondary),
		)
	}
	if chat.renderMode == client.TranscriptRenderModeRaw {
		chat.queueVisibleRawToolDetails(top, visibleRows)
	}
}

func transcriptTitle(chat *ChatState, nowEpochSeconds uint64) Line {
	return transcriptTitleFitting(chat, nowEpochSeconds, -1)
}

// A negative room means the full title. When space is tight, the hints
// and finally the host columns yield to the short ID.
func transcriptTitleFitting(chat *ChatState, nowEpochSeconds uint64, room int) Line {
	separator := ThemeGlyphs().FooterSeparator
	reviewActivity, hasReviewActivity := wiretypes.CombinedActivityLabel(chat.reviewViews())
	var summary string
	switch {
	case chat.headerTarget == "" || chat.headerProfile == "":
		if hasReviewActivity {
			summary = l10n.T("Conversation") + separator + reviewActivity
		} else {
			summary = l10n.T("Conversation")
		}
	case hasReviewActivity:
		columns := []string{chat.headerTarget}
		if len(chat.queuedPrompts) > 0 {
			columns = append(columns, l10n.F("[Q %d]", len(chat.queuedPrompts)))
		}
		columns = append(columns, "["+reviewActivity+"]", chat.headerProfile)
		summary = strings.Join(columns, "  ")
	default:
		columns := []string{chat.headerTarget}
		if len(chat.queuedPrompts) > 0 {
			columns = append(columns, l10n.F("[Q %d]", len(chat.queuedPrompts)))
		}
		var activity string
		switch {
		case chat.waking || (chat.parked && slices.ContainsFunc(chat.pendingSubmissions, func(p PendingSubmission) bool { return !p.finished && p.status.kind == pendingSending })):
			activity = l10n.T("Waking…")
		case chat.parked:
			activity = l10n.T("Parked")
		case chat.activityConnection == client.RelayConnecting:
			activity = l10n.T("Connecting")
		case chat.activityConnection == client.RelayUnreachable:
			activity = l10n.T("Unreachable")
		case chat.phase == core.WorkerPhaseClosed:
			activity = l10n.T("Agent ended")
		case chat.phase == core.WorkerPhaseClosing:
			activity = l10n.T("Agent shutdown")
		case len(chat.pendingElicitations) > 0:
			activity = l10n.T("Question")
		default:
			activity = chat.sessionActivity.DisplayClock(
				nowEpochSeconds,
				chat.turnStartedAtEpochSeconds,
				chat.currentStepStartedAtMs,
				chat.detailedActivityClocks,
			)
		}
		columns = append(columns, activity, chat.headerProfile)
		summary = strings.Join(columns, "  ")
	}
	style := HintDescription()
	if chat.headerTarget == "" || chat.headerProfile == "" {
		style = Title(false)
	}
	var suffix string
	switch anchor := chat.anchor.(type) {
	case TranscriptAnchorRestoring:
		suffix = separator + l10n.T("Loading…") + " "
	case TranscriptAnchorRow:
		suffix = separator + l10n.F("message %d of %d", transcriptSaturatingAdd(anchor.Entry, 1), chat.entries.Len()) +
			separator + l10n.T("End to follow") + " "
	default:
		if chat.renderMode == client.TranscriptRenderModeRaw {
			suffix = separator + l10n.T("raw source") + " "
		} else {
			suffix = " "
		}
	}
	lead := StyledSpan(" "+summary, style)
	name := chat.headerTitle
	if name.Title == "" && name.Suffix == "" {
		return Line{Spans: []Span{lead, StyledSpan(suffix, style)}}
	}
	gap := StyledSpan("  ", style)
	tail := StyledSpan(suffix, style)
	var text string
	if idWidth := name.ShortIDWidth(); room >= 0 && idWidth > 0 {
		fixed := lead.Width() + gap.Width()
		nameRoom := room - fixed - tail.Width()
		if nameRoom < idWidth {
			tail = StyledSpan("", style)
			nameRoom = room - fixed
		}
		if nameRoom < idWidth {
			lead.Content = TruncateToCells(lead.Content, max(room-gap.Width()-idWidth, 0), TruncatePlain)
			if lead.Content == "" {
				gap = StyledSpan("", style)
			}
			nameRoom = room - lead.Width() - gap.Width()
		}
		text = name.Fit(nameRoom, TruncatePlain)
	} else {
		text = name.String()
	}
	return Line{Spans: []Span{lead, gap, StyledSpan(text, Title(false)), tail}}
}

// roleGutter is the gutter before every transcript body row, in the symbol
// set in force.
func roleGutter() string {
	return ThemeGlyphs().RoleGutter
}

const roleGutterWidth = 2

// previewRows is the body rows of an agent message for a summary viewport:
// the conversation's own rendering, minus the parts that only make sense
// inside it.
//
// No header row, blank rows dropped, and no role gutter. The gutter marks
// continuation rows underneath a role header; a summary row has no header
// and carries its own prefix, so a gutter there is a second marker for
// nothing. The wrap width is widened by the gutter it drops, so the caller
// gets the width columns of text it asked for.
//
// Only the first limit rows are produced: wrapping stops there, so a summary
// of a long message costs what its first rows cost.
func previewRows(source string, width int, limit int) []Line {
	entry := core.ChatEntryPlain(0, core.ChatRoleAgent, source)
	mode := client.TranscriptRenderModeRich
	// The same rows entryBodyRows gives for the widened width.
	visual := entryVisual(&entry)
	contentWidth := max(width, 1)
	var rows []Line
	for _, logical := range entryLogicalLines(&entry, mode, &visual, contentWidth, false) {
		if len(rows) >= limit {
			break
		}
		wrapStyledLineUntil(logical.line, contentWidth, logical.continuationIndent, func(row Line) bool {
			row = withRoleGutter(row, visual.railStyle)
			if !lineIsEmpty(row) {
				rows = append(rows, withoutRoleGutter(row))
			}
			return len(rows) < limit
		})
	}
	return rows
}

// RenderAgentMessageTail is the last rows of an agent message for a small
// preview viewport, rendered by the same pipeline as the conversation view.
func RenderAgentMessageTail(source string, width int, maximumLines int) []Line {
	if width == 0 || maximumLines == 0 {
		return nil
	}
	lines := previewRows(source, width, math.MaxInt)
	start := max(len(lines)-maximumLines, 0)
	return lines[start:]
}

// RenderAgentMessageHead is the first rows of an agent message for
// session-list summaries. Rich formatting is retained, but the final visible
// row announces omitted content.
func RenderAgentMessageHead(source string, width int, maximumLines int) []Line {
	if width == 0 || maximumLines == 0 {
		return nil
	}
	// One row past the limit says whether anything was left out.
	lines := previewRows(source, width, transcriptSaturatingAdd(maximumLines, 1))
	truncated := len(lines) > maximumLines
	lines = lines[:min(len(lines), maximumLines)]
	if truncated && len(lines) > 0 {
		appendTrimmedEllipsis(&lines[len(lines)-1], 0)
	}
	return lines
}

func emptyTranscriptRow(loading bool) Line {
	text := l10n.T("No messages yet — send a prompt to begin.")
	if loading {
		text = l10n.T("Loading…")
	}
	return Line{Spans: []Span{{
		Content: text,
		Style:   Style{}.Foreground(ThemePalette().Muted).Add(ModifierItalic),
	}}}
}

func renderTranscriptEntry(entry *core.ChatEntry, width int, mode client.TranscriptRenderMode) []Line {
	return renderTranscriptEntryWithOptions(entry, width, mode, ToolViewSummary{})
}

func renderTranscriptEntryWithOptions(entry *core.ChatEntry, width int, mode client.TranscriptRenderMode, tool ToolView) []Line {
	rows, _ := renderEntryTracking(entry, width, mode, tool, nil)
	return rows
}

// trackTranscriptEntry is what rendering one entry with the given options
// records about its rows, in the row coordinates of
// renderTranscriptEntryWithOptions.
func trackTranscriptEntry(entry *core.ChatEntry, width int, mode client.TranscriptRenderMode, tool ToolView) RowTrack {
	var track RowTrack
	renderEntryTracking(entry, width, mode, tool, &track)
	return track
}

// RowTrack is what a tracking render records about the rows it draws.
type RowTrack struct {
	Links []RowLink
	// Copies has one element per rendered row.
	Copies []rowCopy
	// Disclosures is the rendered row range and durable identity for each
	// independently clickable event.
	Disclosures []DisclosureRows
}

// DisclosureRows is one element of RowTrack.Disclosures, Rust's
// (Range<usize>, TranscriptDisclosureId): rows Start..End draw disclosure
// ID.
type DisclosureRows struct {
	Start int
	End   int
	ID    TranscriptDisclosureId
}

// TranscriptDisclosureId identifies an open transcript disclosure or
// incoming message. Messages delivered in one batch share an ordinal, so use
// their durable ID. Every variant is comparable, so identities work as map
// keys.
//
//sumtype:decl
type TranscriptDisclosureId interface{ isTranscriptDisclosureId() }

// TranscriptDisclosureIdEvent is disclosure Index of the entry starting at
// StartSeq.
type TranscriptDisclosureIdEvent struct {
	StartSeq uint64
	Index    int
}

// TranscriptDisclosureIdMessage is an incoming message by its durable
// message ID.
type TranscriptDisclosureIdMessage struct{ MessageID string }

func (TranscriptDisclosureIdEvent) isTranscriptDisclosureId()   {}
func (TranscriptDisclosureIdMessage) isTranscriptDisclosureId() {}

// RowLink says cells Start..End of rendered row Row draw text of a link to
// URL.
type RowLink struct {
	Row   int
	Start int
	End   int
	URL   string
}

// ToolView is how a tool entry presents its call. Every variant is
// comparable, so views compare with ==.
//
//sumtype:decl
type ToolView interface{ isToolView() }

// ToolViewSummary is a status header over the call's short summary.
type ToolViewSummary struct{}

// ToolViewExpanded is opened by a click: the provider title and every
// detail.
type ToolViewExpanded struct{}

// ToolViewInline is the status mark and the full call on one row, over at
// most OutputLines rows of what it printed.
type ToolViewInline struct{ OutputLines int }

func (ToolViewSummary) isToolView()  {}
func (ToolViewExpanded) isToolView() {}
func (ToolViewInline) isToolView()   {}

// emptyRow is Line::from(""): a row with one empty span.
func emptyRow() Line {
	return Line{Spans: []Span{RawSpan("")}}
}

// inlineToolRows draws a tool call inline: its status mark and full command
// or title, then the head and tail of its output under an elbow. Every output
// row is cut to the width, so a call never takes more than its header and
// outputLines rows however long its output lines are. copies, when not nil,
// receives one rowCopy per row.
func inlineToolRows(entry *core.ChatEntry, width int, outputLines int, copies *[]rowCopy) []Line {
	glyph, label, statusStyle := toolRowPresentation(entry)
	presentation := entry.ToolPresentation
	var source string
	if presentation == nil {
		source = entryDisplayText(entry, client.TranscriptRenderModeRaw)
	} else {
		source = presentation.Source.Text()
	}
	source = sanitizeTerminalText(source)
	var sourceLines []string
	for _, line := range rustStrLines(source) {
		if strings.TrimSpace(line) != "" {
			sourceLines = append(sourceLines, line)
		}
	}
	command := ""
	if len(sourceLines) > 0 {
		command = strings.TrimSpace(sourceLines[0])
	}
	if len(sourceLines) > 1 {
		command += " " + ThemeGlyphs().Ellipsis
	}
	header := []Span{StyledSpan(glyph+" ", statusStyle.Add(ModifierBold))}
	// The row names its state where the call waits on a person.
	if entry.AwaitingApproval && !entry.EndedAfterInterrupt {
		header = append(header, StyledSpan(label+": ", statusStyle))
	} else if presentation != nil && presentation.ToolKind == acp.ToolKindExecute {
		status := core.ToolStatusPending
		if entry.ToolStatus != nil {
			status = *entry.ToolStatus
		}
		verb := l10n.Tc("shell command", "Running")
		if status == core.ToolStatusCompleted || status == core.ToolStatusFailed {
			verb = l10n.Tc("shell command", "Ran")
		}
		header = append(header, StyledSpan(verb+" ", Style{}.Add(ModifierBold)))
	}
	header = append(header, RawSpan(command))
	rows, _, headerCopies := wrapStyledLineForCopy(Line{Spans: header}, width, roleGutterWidth)

	elbow := ThemeGlyphs().ToolOutput
	indent := strings.Repeat(" ", roleGutterWidth)
	follow := strings.Repeat(" ", displayWidth(elbow))
	textWidth := max(width-(roleGutterWidth+displayWidth(elbow)), 1)
	bodyStyle := entryVisual(entry).bodyStyle
	for index, text := range inlineOutput(entry, outputLines) {
		lead := follow
		if index == 0 {
			lead = elbow
		}
		truncated := TruncateLineToWidth(Line{Spans: []Span{StyledSpan(text, bodyStyle)}}, textWidth)
		spans := []Span{RawSpan(indent), StyledSpan(lead, Muted())}
		spans = append(spans, truncated.Spans...)
		rows = append(rows, Line{Spans: spans})
	}
	if copies != nil {
		// Output rows are cut to the width, never wrapped.
		outputRows := len(rows) - len(headerCopies)
		*copies = append(*copies, headerCopies...)
		*copies = append(*copies, make([]rowCopy, outputRows)...)
	}
	return rows
}

// inlineOutput is the rows an inline call shows: its diffstats and output,
// cut to the first and last few lines around a count of what was left out.
// Reads and searches show no output, as their header already says what they
// looked at, unless they failed.
func inlineOutput(entry *core.ChatEntry, limit int) []string {
	preview := client.SelectToolPreview(client.ToolInlinePreviewLines(entry), limit)
	if preview == nil {
		return nil
	}
	render := func(line client.ToolPreviewLine) string {
		if line.Error != nil {
			return l10n.F("Error: %s", *line.Error)
		}
		return line.In(l10n.Current())
	}
	rows := make([]string, 0, len(preview.Head)+len(preview.Tail)+1)
	for _, line := range preview.Head {
		rows = append(rows, render(line))
	}
	if preview.Omitted > 0 {
		rows = append(rows, l10n.Count(preview.Omitted, "%s +%d line", "%s +%d lines", ThemeGlyphs().Ellipsis, preview.Omitted))
	}
	for _, line := range preview.Tail {
		rows = append(rows, render(line))
	}
	return rows
}

// renderEntryTracking returns the rendered rows and the row where the body
// begins. It records link cells and row copies when track is not nil.
func renderEntryTracking(entry *core.ChatEntry, width int, mode client.TranscriptRenderMode, tool ToolView, track *RowTrack) ([]Line, int) {
	if mode == client.TranscriptRenderModeRich {
		if rows, mailboxTrack, ok := renderDisclosureEntry(entry, width, nil); ok {
			if track != nil {
				*track = mailboxTrack
			}
			return rows, len(rows)
		}
	}
	if inline, ok := tool.(ToolViewInline); ok &&
		mode == client.TranscriptRenderModeRich &&
		entry.Role == core.ChatRoleTool {
		var copies *[]rowCopy
		if track != nil {
			copies = &track.Copies
		}
		out := inlineToolRows(entry, width, inline.OutputLines, copies)
		out = append(out, emptyRow())
		if track != nil {
			track.Copies = append(track.Copies, rowCopy{})
		}
		return out, len(out)
	}
	visual := entryVisual(entry)
	out, headerCopies := entryHeaderRows(entry, &visual, width, tool)
	if track != nil {
		track.Copies = append(track.Copies, headerCopies...)
	}
	headerRowCount := len(out)
	out = append(out, entryBodyRowsInner(
		entry,
		width,
		mode,
		tool == (ToolViewExpanded{}),
		track,
		headerRowCount,
	)...)
	out = append(out, emptyRow())
	if track != nil {
		track.Copies = append(track.Copies, rowCopy{})
	}
	return out, headerRowCount
}

// entryHeaderRows is the rows of an entry's mark, label and time.
func entryHeaderRows(entry *core.ChatEntry, visual *EntryVisual, width int, tool ToolView) ([]Line, []rowCopy) {
	timeText, hasTime := "", false
	switch entry.Role {
	case core.ChatRoleUser, core.ChatRoleAgent, core.ChatRoleMessage, core.ChatRoleSystem:
		timeText, hasTime = FormatEventTime(entry.RecordedAtMs)
	case core.ChatRoleTool:
		if tool == (ToolViewExpanded{}) {
			timeText, hasTime = FormatEventRange(entry.RecordedAtMs, entry.ToolEndedAtMs)
		}
	default:
	}
	header := []Span{
		StyledSpan(visual.glyph+" ", visual.headerStyle.Add(ModifierBold)),
		StyledSpan(visual.label, visual.headerStyle.Add(ModifierBold)),
	}
	if hasTime {
		header = append(header, StyledSpan(ThemeGlyphs().FooterSeparator+timeText, Muted()))
	}
	headerRows, _, headerCopies := wrapStyledLineForCopy(Line{Spans: header}, width, roleGutterWidth)
	out := make([]Line, 0, len(headerRows)+1)
	for _, line := range headerRows {
		if entry.Role == core.ChatRoleUser {
			line = line.WithStyle(Raised())
		}
		out = append(out, line)
	}
	return out, headerCopies
}

// estimatedEntryRows is the rows an entry is likely to take at width, worked
// out from its text without rendering it. The scrollbar places entries that
// have not been drawn yet with this, and the real count replaces it once one
// is drawn.
//
// It follows the layout renderEntryTracking draws: a header row, the body
// wrapped beside the role gutter, and a blank row. Markdown and word
// wrapping can make the real count differ by a few rows.
func estimatedEntryRows(entry *core.ChatEntry, width int, mode client.TranscriptRenderMode, tool ToolView) int {
	if mode == client.TranscriptRenderModeRich {
		if entry.Role == core.ChatRoleMessage {
			return 2
		}
		disclosures := entryDisclosures(entry)
		if len(disclosures) > 0 {
			rows := 1
			for _, item := range disclosures {
				rows += len(item.Summary)
			}
			return rows
		}
		if inline, ok := tool.(ToolViewInline); ok && entry.Role == core.ChatRoleTool {
			// The call on one row, its clipped output, then the blank row.
			return len(inlineOutput(entry, inline.OutputLines)) + 2
		}
	}
	// The body is counted as plain text by the rules of the wrapper that draws
	// it, so only Markdown formatting is left out of the count.
	contentWidth := max(width-roleGutterWidth, 1)
	body := 0
	if entry.Role == core.ChatRolePlan {
		for _, item := range entry.Plan {
			body += plainRowCount(ThemeGlyphs().Pending+" "+item.Text, contentWidth, 2)
		}
	} else {
		parts := entryBodyParts(entry, mode)
		if mode == client.TranscriptRenderModeRich {
			// Markdown drops the newline that ends the last paragraph.
			for len(parts) > 0 {
				last := len(parts) - 1
				parts[last] = strings.TrimRight(parts[last], "\n")
				if parts[last] != "" || last == 0 {
					break
				}
				parts = parts[:last]
			}
		}
		for _, part := range parts {
			for line := range strings.SplitSeq(part, "\n") {
				body += plainRowCount(line, contentWidth, leadingSpaceWidth(line))
			}
		}
	}
	return body + 2
}

// entryDisclosures are the entry's disclosures as this terminal's reader is
// shown them.
func entryDisclosures(entry *core.ChatEntry) []client.TranscriptDisclosure {
	if entry.Role != core.ChatRoleSystem || len(entry.TerminalOutput) > 0 {
		return nil
	}
	disclosures := client.TranscriptDisclosures(entry.Role, rustStrLines(entryDisplayText(entry, client.TranscriptRenderModeRich)), entry.Words)
	for i, disclosure := range disclosures {
		disclosures[i] = disclosure.In(l10n.Current())
	}
	return disclosures
}

// renderDisclosureEntry renders disclosure summaries and bodies together so
// clicks and selection use the exact row positions that were drawn. False
// when the entry has no disclosures.
func renderDisclosureEntry(entry *core.ChatEntry, width int, expanded map[TranscriptDisclosureId]struct{}) ([]Line, RowTrack, bool) {
	message := entry.Role == core.ChatRoleMessage
	var disclosures []client.TranscriptDisclosure
	if message {
		disclosures = []client.TranscriptDisclosure{{Summary: []string{entryVisual(entry).label}}}
	} else {
		disclosures = entryDisclosures(entry)
	}
	if len(disclosures) == 0 {
		return nil, RowTrack{}, false
	}
	var rows []Line
	var track RowTrack
	for index, disclosure := range disclosures {
		var id TranscriptDisclosureId
		if message {
			if entry.MessageID == nil {
				panic("message entry identity")
			}
			id = TranscriptDisclosureIdMessage{MessageID: *entry.MessageID}
		} else {
			id = TranscriptDisclosureIdEvent{StartSeq: entry.StartSeq, Index: index}
		}
		_, open := expanded[id]
		arrow := "▸"
		if open {
			arrow = ThemeGlyphs().Dropdown
		}
		style := Muted()
		if message {
			style = entryVisual(entry).headerStyle.Add(ModifierBold)
		}
		eventStart := len(rows)
		for lineIndex, summary := range disclosure.Summary {
			marker := " "
			if lineIndex == 0 {
				marker = arrow
			}
			header := Line{Spans: []Span{StyledSpan(marker+" "+summary, style)}}
			var continuation *Line
			if lineIndex == 0 {
				if eventTime, ok := FormatEventTime(entry.RecordedAtMs); ok {
					suffix := StyledSpan(ThemeGlyphs().FooterSeparator+eventTime, Muted())
					if !open && header.Width()+suffix.Width() > width {
						continuation = &Line{Spans: []Span{StyledSpan("  "+eventTime, Muted())}}
					} else {
						header.Spans = append(header.Spans, suffix)
					}
				}
			}
			if open {
				headerRows, _, copies := wrapStyledLineForCopy(header, width, roleGutterWidth)
				rows = append(rows, headerRows...)
				track.Copies = append(track.Copies, copies...)
			} else {
				rows = append(rows, TruncateLineToWidth(header, width))
				track.Copies = append(track.Copies, rowCopy{})
				if continuation != nil {
					wrapped := WrapStyledLine(*continuation, width, roleGutterWidth)
					track.Copies = append(track.Copies, make([]rowCopy, len(wrapped))...)
					rows = append(rows, wrapped...)
				}
			}
		}
		if open {
			firstRow := len(rows)
			if message {
				rows = append(rows, entryBodyRowsInner(
					entry,
					width,
					client.TranscriptRenderModeRich,
					false,
					&track,
					firstRow,
				)...)
			} else if len(disclosure.Body) > 0 {
				detail := core.ChatEntryPlain(entry.StartSeq, core.ChatRoleSystem, strings.Join(disclosure.Body, "\n"))
				rows = append(rows, entryBodyRowsInner(
					&detail,
					width,
					client.TranscriptRenderModeRaw,
					false,
					&track,
					firstRow,
				)...)
			}
		}
		track.Disclosures = append(track.Disclosures, DisclosureRows{Start: eventStart, End: len(rows), ID: id})
	}
	rows = append(rows, emptyRow())
	track.Copies = append(track.Copies, rowCopy{})
	return rows, track, true
}

// entryBodyRowsInner is the gutter-prefixed body rows, and with track what each row records,
// numbered from firstRow (Rust's Option<(&mut RowTrack, usize)>; firstRow is
// unused when track is nil).
func entryBodyRowsInner(entry *core.ChatEntry, width int, mode client.TranscriptRenderMode, expandedTool bool, track *RowTrack, firstRow int) []Line {
	visual := entryVisual(entry)
	contentWidth := max(width-roleGutterWidth, 1)
	var rows []Line
	for _, logical := range entryLogicalLines(entry, mode, &visual, contentWidth, expandedTool) {
		if track == nil {
			rows = append(rows, WrapStyledLine(logical.line, contentWidth, logical.continuationIndent)...)
			continue
		}
		wrapped, sources, copies := wrapStyledLineForCopy(logical.line, contentWidth, logical.continuationIndent)
		for offset, cells := range sources {
			collectRowLinks(&track.Links, firstRow+len(rows)+offset, cells, logical.links)
		}
		// Each body row is drawn after the role gutter.
		for _, copy := range copies {
			copy.lead += roleGutterWidth
			track.Copies = append(track.Copies, copy)
		}
		rows = append(rows, wrapped...)
	}
	for index := range rows {
		rows[index] = withRoleGutter(rows[index], visual.railStyle)
	}
	return rows
}

// collectRowLinks turns one wrapped row's cell sources into runs of link
// cells, shifted past the role gutter. Adjacent links stay separate runs.
// cells holds the source span index of each cell, negative for a cell no
// span drew (Rust's None).
func collectRowLinks(links *[]RowLink, row int, cells []int, spans []linkSpan) {
	var run *RowLink
	for cell, source := range cells {
		url, hasURL := "", false
		if source >= 0 {
			for _, link := range spans {
				if link.span == source {
					url, hasURL = link.url, true
					break
				}
			}
		}
		column := roleGutterWidth + cell
		if run != nil && hasURL && run.URL == url && run.End == column {
			run.End = column + 1
			continue
		}
		if run != nil {
			*links = append(*links, *run)
			run = nil
		}
		if hasURL {
			run = &RowLink{Row: row, Start: column, End: column + 1, URL: url}
		}
	}
	if run != nil {
		*links = append(*links, *run)
	}
}

// The date range chrono's DateTime::from_timestamp_millis accepts (chrono
// 0.4.44: years -262143 through 262142); outside it Rust has no time to show.
var (
	eventTimeMinMillis = time.Date(-262143, time.January, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
	eventTimeEndMillis = time.Date(262143, time.January, 1, 0, 0, 0, 0, time.UTC).UnixMilli()
)

// FormatEventTime formats a transcript timestamp in local time, including
// the date on other days.
func FormatEventTime(recordedAtMs *int64) (string, bool) {
	t, ok := localEventTime(recordedAtMs)
	if !ok {
		return "", false
	}
	return formatLocalEventTime(t, chatLocalToday()), true
}

// localEventTime is the recorded time in the local zone; it has none outside
// the range chrono accepts.
func localEventTime(recordedAtMs *int64) (time.Time, bool) {
	if recordedAtMs == nil || *recordedAtMs < eventTimeMinMillis || *recordedAtMs >= eventTimeEndMillis {
		return time.Time{}, false
	}
	return time.UnixMilli(*recordedAtMs).Local(), true
}

// formatLocalEventTime is the time of day alone on sameDay, and with the
// date (`%Y-%m-%d %H:%M`) on any other day.
func formatLocalEventTime(t time.Time, sameDay chatLocalDay) string {
	if dayOf(t) == sameDay {
		return t.Format("15:04")
	}
	return core.FormatChronoYear(t.Year()) + t.Format("-01-02 15:04")
}

// FormatEventRange formats when a tool call ran in local time. A call that
// took less than a minute, or has not ended, shows only when it started.
func FormatEventRange(startedAtMs *int64, endedAtMs *int64) (string, bool) {
	start, ok := localEventTime(startedAtMs)
	if !ok {
		return "", false
	}
	started := formatLocalEventTime(start, chatLocalToday())
	if endedAtMs != nil && *endedAtMs-*startedAtMs >= 60_000 {
		end, ok := localEventTime(endedAtMs)
		if !ok {
			return "", false
		}
		return started + "–" + formatLocalEventTime(end, dayOf(start)), true
	}
	return started, true
}

func entryLogicalLines(entry *core.ChatEntry, mode client.TranscriptRenderMode, visual *EntryVisual, width int, expandedTool bool) []logicalLine {
	if entry.Role == core.ChatRolePlan {
		lines := make([]logicalLine, 0, len(entry.Plan))
		for _, item := range entry.Plan {
			var glyph string
			var style Style
			switch item.Status {
			case core.PlanStatusRunning:
				glyph, style = ThemeGlyphs().Running, Style{}.Foreground(ThemePalette().Warning)
			case core.PlanStatusCompleted:
				glyph, style = ThemeGlyphs().Check, Style{}.Foreground(ThemePalette().Success)
			default:
				glyph, style = ThemeGlyphs().Pending, Style{}.Foreground(ThemePalette().Muted)
			}
			lines = append(lines, logicalLine{
				line: Line{Spans: []Span{
					StyledSpan(glyph+" ", style),
					StyledSpan(item.Text, visual.bodyStyle),
				}},
				continuationIndent: 2,
			})
		}
		return lines
	}

	if expandedTool && mode == client.TranscriptRenderModeRich && entry.Role == core.ChatRoleTool {
		title := entryDisplayText(entry, client.TranscriptRenderModeRaw)
		// A shell command the title already shows, once the terminal sanitizer
		// has treated both alike (CRLF and LF compare equal), is not repeated
		// as an input argument.
		var repeatedFields jsonvalue.Object
		repeatedKey := ""
		if entry.ToolInput != nil {
			if parsed, err := jsonvalue.Parse(entry.ToolInput); err == nil {
				if fields, ok := parsed.(jsonvalue.Object); ok {
					for _, key := range []string{"command", "CommandLine"} {
						if value, found := fields.Get(key); found {
							if command, isText := value.(string); isText && core.SanitizeTerminalText(command) == title {
								repeatedFields, repeatedKey = fields, key
								break
							}
						}
					}
				}
			}
		}
		if entry.LeadingOmitted {
			title = l10n.T("[… earlier content omitted …]") + "\n" + title
		}
		// A title is not Markdown: it can hold shell syntax, or name a file
		// such as __init__.py.
		var lines []logicalLine
		if title = strings.TrimRight(title, "\n"); title != "" {
			lines = linkedLines(title, visual.bodyStyle)
		}
		var input *string
		switch {
		case repeatedKey != "" && len(repeatedFields) == 1:
		case repeatedKey != "":
			remaining := make(jsonvalue.Object, 0, len(repeatedFields)-1)
			for _, member := range repeatedFields {
				if member.Key != repeatedKey {
					remaining = append(remaining, member)
				}
			}
			encoded, err := jsonvalue.Marshal(remaining)
			if err != nil {
				panic(fmt.Sprintf("JSON values are serializable: %v", err))
			}
			text := transcript.ToolInputText(encoded)
			input = &text
		case entry.ToolInput != nil:
			text := transcript.ToolInputText(entry.ToolInput)
			input = &text
		}
		if input != nil {
			lines = append(lines, rawLines(l10n.T("Input arguments")+"\n"+*input, visual.bodyStyle)...)
		}
		if content := strings.Join(toolContentWithoutError(entry), "\n"); content != "" {
			lines = append(lines, markdownLines(content, visual.bodyStyle, visual.headerStyle, width)...)
		}
		if paths := slices.Concat(entry.ToolDiffstats, entry.ToolLocations); len(paths) > 0 {
			lines = append(lines, rawLines(strings.Join(paths, "\n"), visual.bodyStyle)...)
		}
		if entry.ToolError != nil {
			toolError := l10n.T("Error") + "\n" + core.SanitizeTerminalText(*entry.ToolError)
			lines = append(lines, rawLines(toolError, visual.bodyStyle)...)
		}
		lines = append(lines, toolPatchLines(entry, visual.bodyStyle)...)
		return lines
	}
	source := entryBodySource(entry, mode)
	var lines []logicalLine
	switch {
	// A compact tool row names a call, and what it names is not Markdown: a
	// file may be called __init__.py.
	case mode == client.TranscriptRenderModeRaw, entry.Role == core.ChatRoleTool:
		lines = rawLines(source, visual.bodyStyle)
	default:
		lines = markdownLines(source, visual.bodyStyle, visual.headerStyle, width)
	}
	if mode == client.TranscriptRenderModeRaw {
		lines = append(lines, toolPatchLines(entry, visual.bodyStyle)...)
	}
	return lines
}

func toolPatchLines(entry *core.ChatEntry, style Style) []logicalLine {
	if entry.ToolDetailTrimmed || len(entry.ToolDiffstats) == 0 {
		return nil
	}
	item := entry.Source.Item
	if item == nil {
		return nil
	}
	body, ok := item.Body.(core.TranscriptBodyTool)
	if !ok {
		return nil
	}
	call, err := body.Call.Decode()
	if err != nil {
		return nil
	}
	var lines []logicalLine
	for _, part := range call.Content {
		// Live projection already stored the patch. Legacy copies can supply
		// their counts through the existing background diff job.
		if part.Kind != acp.ToolCallContentKindDiff || part.Diff == nil {
			continue
		}
		diff := part.Diff
		patch := core.StoredPatch(&schema.Diff{Path: diff.Path, OldText: diff.OldText, NewText: diff.NewText, Meta: diff.Meta})
		if patch == nil {
			continue
		}
		lines = append(lines, rawLines(sanitizeTerminalText(patch.Text), style)...)
	}
	return lines
}

// toolDetails is the tool output, diff stats, and locations an entry's
// details show.
func toolDetails(entry *core.ChatEntry) []string {
	details := toolContentWithoutError(entry)
	details = append(details, entry.ToolDiffstats...)
	return append(details, entry.ToolLocations...)
}

// toolContentWithoutError: ordinary content must not duplicate the
// separately rendered raw-output diagnostic, whose literal rendering is
// authoritative for the error.
func toolContentWithoutError(entry *core.ChatEntry) []string {
	var content []string
	for _, detail := range entry.ToolContent {
		if entry.ToolError == nil || *entry.ToolError != detail.English() {
			content = append(content, detail.In(l10n.Current()))
		}
	}
	return content
}

// toolInputPretty is serde_json::to_string_pretty of the tool's arguments:
// members in their stored order, two-space indentation.
func toolInputPretty(input json.RawMessage) string {
	value, err := jsonvalue.Parse(input)
	if err != nil {
		panic("tool arguments are serializable JSON values")
	}
	compact, err := jsonvalue.Marshal(value)
	if err != nil {
		panic("tool arguments are serializable JSON values")
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		panic("tool arguments are serializable JSON values")
	}
	return pretty.String()
}

func entryDisplayParts(entry *core.ChatEntry, mode client.TranscriptRenderMode) []string {
	parts := client.EntryTextPartsIn(entry, mode, l10n.Current())
	if entry.Role == core.ChatRoleTool && (mode == client.TranscriptRenderModeRaw || entry.ToolSummary == nil) {
		parts[0] = transcript.ToolDisplayTitle(parts[0])
	}
	return parts
}

func entryDisplayText(entry *core.ChatEntry, mode client.TranscriptRenderMode) string {
	return strings.Join(entryDisplayParts(entry, mode), "\n")
}

// entryBodyParts keeps output separate from the title and status until a
// visible row needs one string. Estimates walk the same parts in place.
func entryBodyParts(entry *core.ChatEntry, mode client.TranscriptRenderMode) []string {
	parts := entryDisplayParts(entry, mode)
	if entry.LeadingOmitted {
		parts = slices.Insert(parts, 0, l10n.T("[… earlier content omitted …]"))
	}
	if mode == client.TranscriptRenderModeRich {
		return append(parts, entry.ToolDiffstats...)
	}
	if entry.ToolInput != nil {
		parts = append(parts, l10n.T("Input arguments"), core.SanitizeTerminalText(toolInputPretty(entry.ToolInput)))
	}
	parts = append(parts, toolDetails(entry)...)
	if entry.ToolError != nil {
		parts = append(parts, l10n.T("Error"), core.SanitizeTerminalText(*entry.ToolError))
	}
	return parts
}

func entryBodySource(entry *core.ChatEntry, mode client.TranscriptRenderMode) string {
	return strings.Join(entryBodyParts(entry, mode), "\n")
}

// roleGlyph is the mark a transcript header draws for one entry, in the
// symbol set in force. client.EntryGlyph keeps the Unicode marks the browser
// projection sends; a terminal has to be able to fall back to ASCII.
func roleGlyph(entry *core.ChatEntry) string {
	glyphs := ThemeGlyphs()
	switch entry.Role {
	case core.ChatRoleUser:
		return glyphs.RoleUser
	case core.ChatRoleMessage:
		return glyphs.RoleMessage
	case core.ChatRoleAgent:
		return glyphs.RoleAgent
	case core.ChatRoleThought:
		return glyphs.RoleThought
	case core.ChatRolePlan:
		return glyphs.RolePlan
	case core.ChatRolePlanProposal:
		return glyphs.RolePlanProposal
	case core.ChatRoleSystem:
		return glyphs.Rule
	default:
		glyph, _, _ := toolRowPresentation(entry)
		return glyph
	}
}

// toolRowPresentation is a tool row's status mark, label and header style. A
// call that ended after its turn was interrupted says so instead of "done"
// (R10-1).
func toolRowPresentation(entry *core.ChatEntry) (string, string, Style) {
	if entry.EndedAfterInterrupt {
		return ThemeGlyphs().Stopped,
			client.ToolEndedAfterInterrupt,
			Style{}.Foreground(ThemePalette().Muted)
	}
	if entry.AwaitingApproval {
		return ThemeGlyphs().Waiting,
			client.ToolAwaitingApproval,
			Style{}.Foreground(ThemePalette().SessionAttention).Add(ModifierBold)
	}
	status := core.ToolStatusPending
	if entry.ToolStatus != nil {
		status = *entry.ToolStatus
	}
	return toolPresentation(status)
}

// roleHeading names who or what a row is from, in the interface's language:
// the heading of the row in the conversation, where a tool adds its status, and
// in the reader of earlier messages.
func roleHeading(entry *core.ChatEntry) string {
	switch entry.Role {
	case core.ChatRoleUser:
		return client.UserLabel(entry).In(l10n.Current())
	case core.ChatRoleAgent:
		return l10n.Tc("transcript role", "Agent")
	case core.ChatRoleMessage:
		if entry.IncomingMessage == nil {
			panic("message entry metadata")
		}
		return entry.IncomingMessage.MessageLabel().In(l10n.Current())
	case core.ChatRoleThought:
		return l10n.Tc("transcript role", "Thinking")
	case core.ChatRoleTool:
		return l10n.Tc("transcript role", "Tool")
	case core.ChatRolePlan:
		return l10n.Tc("transcript role", "Plan")
	case core.ChatRolePlanProposal:
		return l10n.Tc("transcript role", "Proposed plan")
	default:
		return "Mjolnir" // the product's name, in every language
	}
}

// storedRowHeading is roleHeading for a stored row, from who sent it alone: the
// row's tool calls and terminal output are not decoded for it.
func storedRowHeading(item *core.TranscriptItem) string {
	entry := core.ChatEntry{Role: client.EntryRole(item), Source: core.TranscriptSource{Item: item}}
	if message, ok := item.Body.(core.TranscriptBodyMessage); ok {
		entry.IncomingMessage = message.Event
	}
	return roleHeading(&entry)
}

func entryVisual(entry *core.ChatEntry) EntryVisual {
	palette := ThemePalette()
	switch entry.Role {
	case core.ChatRoleUser:
		style := Style{}.Foreground(palette.Secondary)
		return EntryVisual{
			glyph:       roleGlyph(entry),
			label:       roleHeading(entry),
			headerStyle: style,
			bodyStyle:   Style{},
			railStyle:   style,
		}
	case core.ChatRoleAgent:
		style := Style{}.Foreground(palette.Accent)
		return EntryVisual{
			glyph:       roleGlyph(entry),
			label:       roleHeading(entry),
			headerStyle: style,
			bodyStyle:   Style{},
			railStyle:   Style{}.Foreground(palette.Border),
		}
	case core.ChatRoleMessage:
		style := Style{}.Foreground(palette.Secondary)
		return EntryVisual{
			glyph:       roleGlyph(entry),
			label:       roleHeading(entry),
			headerStyle: style,
			bodyStyle:   Style{},
			railStyle:   style,
		}
	case core.ChatRoleThought:
		style := Style{}.Foreground(palette.Muted).Add(ModifierItalic)
		return EntryVisual{
			glyph:       roleGlyph(entry),
			label:       roleHeading(entry),
			headerStyle: style,
			bodyStyle:   style,
			railStyle:   Style{}.Foreground(palette.Border),
		}
	case core.ChatRoleTool:
		status := core.ToolStatusPending
		if entry.ToolStatus != nil {
			status = *entry.ToolStatus
		}
		_, label, style := toolRowPresentation(entry)
		bodyStyle := Style{}
		if status == core.ToolStatusCompleted {
			bodyStyle = Style{}.Foreground(palette.Muted)
		}
		return EntryVisual{
			glyph:       roleGlyph(entry),
			label:       roleHeading(entry) + ThemeGlyphs().FooterSeparator + label,
			headerStyle: style,
			bodyStyle:   bodyStyle,
			railStyle:   Style{}.Foreground(palette.Border),
		}
	case core.ChatRolePlan:
		style := Style{}.Foreground(palette.Secondary)
		return EntryVisual{
			glyph:       roleGlyph(entry),
			label:       roleHeading(entry),
			headerStyle: style,
			bodyStyle:   Style{},
			railStyle:   style,
		}
	case core.ChatRolePlanProposal:
		style := Style{}.Foreground(palette.Secondary)
		return EntryVisual{
			glyph:       roleGlyph(entry),
			label:       roleHeading(entry),
			headerStyle: style,
			bodyStyle:   Style{},
			railStyle:   style,
		}
	default:
		style := Style{}.Foreground(palette.Muted)
		return EntryVisual{
			glyph:       roleGlyph(entry),
			label:       roleHeading(entry),
			headerStyle: style,
			bodyStyle:   style,
			railStyle:   style,
		}
	}
}

func toolPresentation(status core.ToolStatus) (string, string, Style) {
	switch status {
	case core.ToolStatusCompleted:
		return ThemeGlyphs().Check, l10n.Tc("tool status", "done"), Style{}.Foreground(ThemePalette().Muted)
	case core.ToolStatusFailed:
		return strings.TrimSpace(ThemeGlyphs().Failed), l10n.Tc("tool status", "failed"), Style{}.Foreground(ThemePalette().Error)
	default:
		return ThemeGlyphs().Running, l10n.Tc("tool status", "running"), Style{}.Foreground(ThemePalette().Warning)
	}
}

func withRoleGutter(line Line, style Style) Line {
	spans := make([]Span, 0, len(line.Spans)+1)
	spans = append(spans, Span{Content: roleGutter(), Style: style})
	spans = append(spans, line.Spans...)
	return Line{Spans: spans}
}

// withoutRoleGutter drops the leading role gutter from a rendered row, for
// viewports that do not draw the rail it belongs to.
func withoutRoleGutter(line Line) Line {
	if len(line.Spans) > 0 && line.Spans[0].Content == roleGutter() {
		line.Spans = line.Spans[1:]
	}
	return line
}

func lineIsEmpty(line Line) bool {
	gutter := roleGutter()
	for _, span := range line.Spans {
		if strings.TrimSpace(span.Content) != "" && span.Content != gutter {
			return false
		}
	}
	return true
}
