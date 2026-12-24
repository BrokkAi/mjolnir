package chat

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// drawing is what the dashboard decides for each draw. The theme and symbols
// are in force only while it draws, never while it handles input.
type drawing struct {
	width   int
	theme   core.UiTheme
	symbols core.SymbolSet
}

// draw returns the transcript's rows, with each cell's text and style.
func (d drawing) draw(chat *ChatState) []string {
	const height = 32
	buffer := uv.NewBuffer(d.width, height)
	WithTheme(d.theme, func() {
		WithSymbols(d.symbols, func() { renderFullFrame(NewFrame(buffer), chat, false) })
	})
	geometry, ok := chat.transcriptScrollbar.pointer.Geometry()
	if !ok {
		panic("no scrollbar was drawn")
	}
	var rows []string
	for y := 1; y < geometry.Track.Max.Y; y++ {
		var row strings.Builder
		for x := range d.width {
			if cell := buffer.CellAt(x, y); cell != nil {
				fmt.Fprintf(&row, "%s%v", cell.Content, cell.Style)
			}
		}
		rows = append(rows, row.String())
	}
	return rows
}

// Cached rows must follow every kind of change, whether a scroll or a draw
// comes first after it, without the change having to say what it made stale
// (#2364).
func TestScrollingAndDrawingFollowEveryKindOfChange(t *testing.T) {
	zone, language := time.Local, l10n.Active()
	t.Cleanup(func() {
		time.Local = zone
		l10n.Configure(string(language))
	})

	now := time.Now().UnixMilli()
	message := func(position uint64, id string, lines int) core.ChatEntry {
		entry := core.ChatEntryPlain(position, core.ChatRoleAgent, strings.Repeat(id+"\n", lines)).WithRecordedAt(&now)
		entry.StableID = &id
		return entry
	}
	edited := fixtureItem(27, "tool-27", core.TranscriptBodyTool{})
	tool := func(position uint64, title string) core.ChatEntry {
		entry := completedTool(position, title).WithRecordedAt(&now)
		entry.ToolCallID = &title
		entry.ToolContent = []string{"output of " + title}
		return entry
	}
	delivered := core.ChatEntryReceivedMessage(28, &core.MailboxEvent{
		Key: "review", Source: "session_message", CreatedAtMs: 50,
		Body: core.MailboxEventBodySessionMessage{
			From: core.Sender{Type: core.SenderSession, ID: "reviewer", Title: "Review agent"},
			Text: "This report has one item.\nIt goes on here.\nAnd here.",
		},
	}).WithRecordedAt(&now)
	disclosure := TranscriptDisclosureIdMessage{MessageID: *delivered.MessageID}
	conversation := func() *ChatState {
		chat := newTranscriptChat()
		for index := range uint64(25) {
			chat.entries.Append(message(index+1, fmt.Sprintf("message-%d", index), 3))
		}
		first := tool(27, "tool-27")
		first.Source = core.TranscriptSource{Item: edited}
		chat.entries.Append(first, tool(28, "tool-28"), delivered, message(29, "one", 1), message(29, "two, with more words than forty columns can hold", 3))
		return chat
	}
	const last = 29
	update := func(change func([]core.ChatEntry) []core.ChatEntry) func(*ChatState, *drawing) {
		return func(chat *ChatState, _ *drawing) { chat.entries.Update(change) }
	}
	openTool := func(chat *ChatState, _ *drawing) { chat.expandedToolCalls = map[uint64]struct{}{27: {}} }
	openMessage := func(chat *ChatState, _ *drawing) {
		chat.expandedDisclosures = map[TranscriptDisclosureId]struct{}{disclosure: {}}
	}

	for _, change := range []struct {
		name string
		// open is the view before the change; nil is conversation.
		open func() *ChatState
		// before is applied before the view first draws.
		before func(*ChatState, *drawing)
		apply  func(*ChatState, *drawing)
	}{
		{name: "entry edited", apply: update(func(entries []core.ChatEntry) []core.ChatEntry {
			entries[last].Text += strings.Repeat("more\n", 5)
			return entries
		})},
		{name: "tool updated by an event", apply: func(chat *ChatState, _ *drawing) {
			chat.applySessionUpdate(99, []byte(`{"sessionUpdate":"tool_call_update","toolCallId":"tool-28","status":"failed","content":[{"type":"content","content":{"type":"text","text":"a\nb\nc"}}]}`))
		}},
		{name: "diff summary arrived", before: openTool, apply: func(chat *ChatState, _ *drawing) {
			chat.applyDiffstats(edited, []string{"src/lib.rs  +40 −2", "src/main.rs  +1 −1"}, nil)
		}},
		{name: "help appended", apply: func(chat *ChatState, _ *drawing) { chat.showHelp() }},
		{name: "entry removed", apply: update(func(entries []core.ChatEntry) []core.ChatEntry {
			return slices.Delete(entries, last-1, last)
		})},
		{name: "entries swapped that share a position and revision", apply: update(func(entries []core.ChatEntry) []core.ChatEntry {
			entries[last-1], entries[last] = entries[last], entries[last-1]
			return entries
		})},
		{
			name: "history arrived",
			open: func() *ChatState {
				return ChatStateFromMaterializedTail(longMaterializedSession(client.TailSeedItems+200), nil, nil)
			},
			apply: func(chat *ChatState, _ *drawing) {
				applyChatIoUpdate(chat, convertedHistory(chat))
				chat.setAnchor(TranscriptAnchorRow{Entry: 100, Row: 0})
			},
		},
		{
			// Both lists are as long as each other and changed as often.
			name: "list replaced",
			open: func() *ChatState {
				chat := conversation()
				chat.entries = client.NewEntryList(chat.entries.Range(0, chat.entries.Len()))
				return chat
			},
			apply: func(chat *ChatState, _ *drawing) {
				entries := chat.entries.Range(0, chat.entries.Len())
				entries[last].Text = "other\n"
				chat.entries = client.NewEntryList(entries)
			},
		},
		{name: "raw mode", apply: func(chat *ChatState, _ *drawing) { chat.ToggleRenderMode() }},
		{name: "tool display", apply: func(chat *ChatState, _ *drawing) {
			chat.SetToolDisplay(ToolDisplay{Layout: core.ToolOutputInline, OutputLines: 5})
		}},
		{name: "tool opened", apply: openTool},
		{name: "tool closed", before: openTool, apply: func(chat *ChatState, _ *drawing) { clear(chat.expandedToolCalls) }},
		{name: "message opened", apply: openMessage},
		{name: "message closed", before: openMessage, apply: func(chat *ChatState, _ *drawing) { clear(chat.expandedDisclosures) }},
		// The two zones are 26 hours apart, so their dates always differ.
		{name: "local day", apply: func(*ChatState, *drawing) { time.Local = time.FixedZone("west", -12*3600) }},
		{name: "language", apply: func(*ChatState, *drawing) { l10n.Configure("es") }},
		{name: "width", apply: func(_ *ChatState, next *drawing) { next.width = 40 }},
		{name: "theme", apply: func(_ *ChatState, next *drawing) { next.theme = core.UiThemeDarcula }},
		{name: "symbols", apply: func(_ *ChatState, next *drawing) { next.symbols = core.SymbolSetUnicode }},
	} {
		for _, scrollFirst := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/scroll first %v", change.name, scrollFirst), func(t *testing.T) {
				time.Local = time.FixedZone("east", 14*3600)
				l10n.Configure("en")
				next := drawing{width: 60, theme: core.UiThemeLight, symbols: core.SymbolSetAscii}
				open := change.open
				if open == nil {
					open = conversation
				}
				chat := open()
				if change.before != nil {
					change.before(chat, &next)
				}
				chat.setAnchor(TranscriptAnchorBottom{})
				before := next.draw(chat)
				for index := range chat.entries.Len() {
					chat.entryRows(index)
				}
				previous := next
				change.apply(chat, &next)

				// A view that never drew has no rows to get wrong.
				freshView := func(anchor TranscriptAnchor) *ChatState {
					fresh := newTranscriptChat()
					fresh.entries = client.NewEntryList(chat.entries.Range(0, chat.entries.Len()))
					fresh.renderMode, fresh.toolDisplay = chat.renderMode, chat.toolDisplay
					fresh.expandedToolCalls, fresh.expandedDisclosures = chat.expandedToolCalls, chat.expandedDisclosures
					fresh.setAnchor(anchor)
					return fresh
				}
				if scrollFirst {
					// Until the next draw, a scroll moves over the rows as the
					// last one laid them out.
					fresh := freshView(chat.anchor)
					previous.draw(fresh)
					for range 4 {
						chat.scrollHistoryUp(3)
						fresh.scrollHistoryUp(3)
					}
					if chat.anchor != fresh.anchor {
						t.Fatalf("scrolled to %#v, a fresh view to %#v", chat.anchor, fresh.anchor)
					}
				}
				got, want := next.draw(chat), next.draw(freshView(chat.anchor))
				if !slices.Equal(got, want) {
					t.Fatalf("drew\n%s\na fresh view draws\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
				}
				if slices.Equal(got, before) {
					t.Fatal("the change is not on screen, so this proves nothing")
				}
			})
		}
	}
}

// Input is handled outside the theme and symbols a draw is made with. It must
// not drop the rows the draw left, or every scroll step would draw the
// conversation again.
func TestScrollingBetweenDrawsKeepsTheDrawnRows(t *testing.T) {
	chat := numberedChat(200)
	surface := drawing{width: 60, theme: core.UiThemeLight, symbols: core.SymbolSetAscii}
	surface.draw(chat)
	chat.scrollHistoryUp(20)
	surface.draw(chat)
	drawn := chat.renderCache.rowsVersion
	for range 3 {
		chat.scrollHistoryDown(5)
		surface.draw(chat)
		chat.scrollHistoryUp(5)
		surface.draw(chat)
	}
	if chat.renderCache.rowsVersion != drawn {
		t.Fatal("scrolling over rows already drawn drew rows again")
	}
}

// The scrollbar measures its scale again only when rows were drawn or dropped,
// so a row drawn for the first time must replace its estimate on the scale.
func TestTheScrollbarScaleFollowsRowsDrawnWhileScrolling(t *testing.T) {
	chat := newTranscriptChat()
	// The estimate counts the address, which is not drawn.
	link := "[label](https://example.com/" + strings.Repeat("path/", 40) + ")"
	for index := range uint64(60) {
		chat.entries.Append(core.ChatEntryPlain(index+1, core.ChatRoleAgent, link))
	}
	drawnTranscript(chat, 60, 24)
	estimated := slices.Clone(chat.transcriptScrollbar.estimates)
	chat.scrollHistoryUp(60)
	drawnTranscript(chat, 60, 24)
	corrected := 0
	for index, cached := range chat.renderCache.entries {
		if cached == nil {
			continue
		}
		if got := chat.transcriptScrollbar.estimates[index].rows; got != len(cached.lines) {
			t.Fatalf("entry %d takes %d rows, the scrollbar's scale has %d", index, len(cached.lines), got)
		}
		if estimated[index].rows != len(cached.lines) {
			corrected++
		}
	}
	if corrected == 0 {
		t.Fatal("no estimate was wrong, so this proves nothing")
	}
}
