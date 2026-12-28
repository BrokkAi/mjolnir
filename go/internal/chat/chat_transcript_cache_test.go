package chat

import (
	"encoding/json"
	"fmt"
	"maps"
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

// screen draws the whole conversation view.
func (d drawing) screen(chat *ChatState) *uv.Buffer {
	buffer := uv.NewBuffer(d.width, 32)
	WithTheme(d.theme, func() {
		WithSymbols(d.symbols, func() { renderFullFrame(NewFrame(buffer), chat, false) })
	})
	return buffer
}

// draw returns the transcript's rows, with each cell's text and style.
func (d drawing) draw(chat *ChatState) []string {
	buffer := d.screen(chat)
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
		entry.ToolContent = []core.ToolDetail{{Text: "output of " + title}}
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
			name: "older messages arrived",
			open: func() *ChatState {
				session := longMaterializedSession(client.TailSeedItems + 200)
				session.Transcript = session.Transcript[200:]
				return ChatStateFromMaterialized(session, nil, nil)
			},
			apply: func(chat *ChatState, _ *drawing) {
				session := longMaterializedSession(client.TailSeedItems + 200)
				session.AppliedEventOrdinal++
				chat.ApplyMaterialized(session, nil, nil)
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

// A collapsed run keeps where its tools are with its rows. Every frame must
// place them over the text it draws, without working them out again.
func TestACollapsedRunsClickTargetsFollowItsRows(t *testing.T) {
	summaries := map[uint64]string{}
	chat := newTranscriptChat()
	chat.entries.Append(core.ChatEntryPlain(1, core.ChatRoleThought, "Look around first.\nThen decide."))
	for position := uint64(2); position < 120; position++ {
		// Repeated and wide text must still open the call it belongs to.
		summaries[position] = fmt.Sprintf("grep 検索 %d", position%3)
		chat.entries.Append(completedTool(position, summaries[position]))
	}
	chat.entries.Append(core.ChatEntryPlain(120, core.ChatRoleAgent, strings.Repeat("done\n", 20)))
	chat.setAnchor(TranscriptAnchorRow{Entry: 0, Row: 0})
	view := drawing{width: 60, theme: core.UiThemeLight, symbols: core.SymbolSetAscii}

	for _, step := range []struct {
		name  string
		apply func()
	}{
		{"first draw", func() { chat.expandedToolGroups = map[uint64]struct{}{2: {}} }},
		{"scrolled into the run", func() { chat.setAnchor(TranscriptAnchorRow{Entry: 0, Row: 9}) }},
		{"narrower", func() { view.width = 33 }},
		{"scrolled past its end", func() { chat.scrollHistoryDown(25) }},
		{"wider", func() { view.width = 90; chat.setAnchor(TranscriptAnchorRow{Entry: 0, Row: 2}) }},
		{"theme changed", func() { view.theme = core.UiThemeDarcula }},
		{"a call opened", func() { chat.expandedToolCalls[60] = struct{}{} }},
		{"scrolled to the second half", func() { chat.setAnchor(TranscriptAnchorRow{Entry: 0, Row: 63}) }},
		{"the call closed", func() {
			delete(chat.expandedToolCalls, 60)
			chat.setAnchor(TranscriptAnchorRow{Entry: 0, Row: 5})
		}},
	} {
		step.apply()
		view.draw(chat)
		fresh := newTranscriptChat()
		fresh.entries = client.NewEntryList(chat.entries.Range(0, chat.entries.Len()))
		fresh.expandedToolCalls = chat.expandedToolCalls
		fresh.expandedToolGroups = chat.expandedToolGroups
		fresh.setAnchor(chat.anchor)
		view.draw(fresh)
		if !slices.Equal(chat.transcriptClickTargets, fresh.transcriptClickTargets) {
			t.Fatalf("%s: targets\n%v\na fresh view has\n%v", step.name, chat.transcriptClickTargets, fresh.transcriptClickTargets)
		}

		screen := view.screen(chat)
		inner := chat.transcriptLinkFrame.inner
		found, previous := 0, uint64(0)
		for _, target := range chat.transcriptClickTargets {
			if target.GroupToggle || target.StartSeq == 60 && len(chat.expandedToolCalls) > 0 {
				continue
			}
			found++
			if target.StartSeq < previous {
				t.Fatalf("%s: call %d is drawn after call %d", step.name, target.StartSeq, previous)
			}
			previous = target.StartSeq
			if !target.Rect.In(inner) {
				t.Fatalf("%s: target %v leaves the transcript %v", step.name, target, inner)
			}
			var text strings.Builder
			for x := target.Rect.Min.X; x < target.Rect.Max.X; x++ {
				text.WriteString(screen.CellAt(x, target.Rect.Min.Y).Content)
			}
			if text.Len() == 0 || !strings.Contains(text.String(), summaries[target.StartSeq]) {
				t.Fatalf("%s: %v covers %q, not %q", step.name, target, text.String(), summaries[target.StartSeq])
			}
		}
		if found == 0 {
			t.Fatalf("%s: no tool of the run is on screen, so this proves nothing", step.name)
		}
	}

	frame := chat.transcriptLinkFrame
	if allocations := testing.AllocsPerRun(10, func() {
		chat.rebuildTranscriptClickTargets(frame.inner, frame.top, frame.visibleRows)
	}); allocations != 0 {
		t.Fatalf("an unchanged frame allocated %v times to place the targets it already had", allocations)
	}
}

// Only the entries, the mode, the tool layout and the opened tools decide the
// grouping, so nothing else may group a whole conversation again.
func TestChangingOnlyHowRowsLookKeepsTheGrouping(t *testing.T) {
	zone, language := time.Local, l10n.Active()
	t.Cleanup(func() {
		time.Local = zone
		l10n.Configure(string(language))
	})
	time.Local = time.FixedZone("east", 14*3600)
	l10n.Configure("en")
	chat := newTranscriptChat()
	chat.entries.Append(completedTool(1, "one"), completedTool(2, "two"), completedTool(3, "three"))
	view := drawing{width: 60, theme: core.UiThemeLight, symbols: core.SymbolSetAscii}
	view.draw(chat)

	for _, change := range []struct {
		name    string
		regroup bool
		apply   func()
	}{
		{"width", false, func() { view.width = 40 }},
		{"theme", false, func() { view.theme = core.UiThemeDarcula }},
		{"symbols", false, func() { view.symbols = core.SymbolSetUnicode }},
		{"language", false, func() { l10n.Configure("es") }},
		{"local day", false, func() { time.Local = time.FixedZone("west", -12*3600) }},
		{"lines of output", false, func() { chat.toolDisplay.OutputLines++ }},
		{"message opened", false, func() {
			chat.expandedDisclosures = map[TranscriptDisclosureId]struct{}{TranscriptDisclosureIdMessage{MessageID: "m"}: {}}
		}},
		{"rows dropped", false, func() { chat.invalidateRenderCache() }},
		{"tool opened", true, func() { chat.expandedToolCalls[2] = struct{}{} }},
		{"tool closed", true, func() { delete(chat.expandedToolCalls, 2) }},
		{"tool layout", true, func() { chat.toolDisplay.Layout = core.ToolOutputInline }},
		{"mode", true, func() { chat.ToggleRenderMode() }},
		{"entries", true, func() { chat.entries.Append(completedTool(4, "four")) }},
	} {
		grouping, rows := &chat.renderCache.collapse[0], chat.renderCache.rowsVersion
		change.apply()
		view.draw(chat)
		if chat.renderCache.rowsVersion == rows {
			t.Fatalf("%s: the rows were not drawn again, so this proves nothing", change.name)
		}
		if regrouped := &chat.renderCache.collapse[0] != grouping; regrouped != change.regroup {
			t.Fatalf("%s: grouped again %v, want %v", change.name, regrouped, change.regroup)
		}
		want := chat.entries.Collapse(chat.renderMode, chat.toolDisplay.Layout, chat.expandedToolCalls)
		if !slices.Equal(chat.renderCache.collapse, want) {
			t.Fatalf("%s: grouping %v, want %v", change.name, chat.renderCache.collapse, want)
		}
	}
}

// One pass over the drawn text pairs its cells with the tools, so an empty
// title, or one wrapped over several rows, must not cost the tools after it
// their targets.
func TestACollapsedRunsWrappedAndUnmatchedRowsKeepLaterTargets(t *testing.T) {
	chat := newTranscriptChat()
	for index, summary := range []string{
		"first",
		"a command that wraps over several rows of a narrow pane",
		"",
		"**changed by Markdown**",
		"first",
		"last",
	} {
		chat.entries.Append(completedTool(uint64(index+1), summary))
	}
	chat.expandedToolGroups = map[uint64]struct{}{1: {}}
	view := drawing{width: 28, theme: core.UiThemeLight, symbols: core.SymbolSetAscii}
	screen := view.screen(chat)
	var got []string
	for _, target := range chat.transcriptClickTargets {
		for y := target.Rect.Min.Y; y < target.Rect.Max.Y; y++ {
			var text strings.Builder
			for x := target.Rect.Min.X; x < target.Rect.Max.X; x++ {
				text.WriteString(screen.CellAt(x, y).Content)
			}
			got = append(got, fmt.Sprintf("%d: %s", target.StartSeq, strings.TrimSpace(text.String())))
		}
	}
	assertStrings(t, got, "1: v Hide earlier", "1: x first", "2: x a command that wraps", "2: over several rows of a", "2: narrow pane", "3: x", "4: x **changed by", "4: Markdown**", "5: x first", "6: x last")
}

// Every cell of a title in a collapsed run must open the call it names, and
// titles must be drawn as written.
// Hard-won: #2440: Markdown in a title left its row without click targets, or gave them to another call.
func TestEveryCellOfACollapsedTitleOpensItsCall(t *testing.T) {
	withoutSpaces := func(text string) string { return strings.Join(strings.Fields(text), "") }
	for _, run := range []struct {
		width  int
		titles []string
	}{
		{60, []string{"Use **git**?", "pwd"}},
		{10, []string{"**git**?", "git?", "pwd"}},
		{40, []string{"git", "git", "a, b", "a", "b"}},
		{60, []string{"__init__.py", "Use <T> or `ls`?", "[docs](https://example.com)?"}},
		{20, []string{"first", "Should this **long** question wrap?", "pwd"}},
		{13, []string{"検索 **検索** 検索?", "検索", "👩‍💻 ok?"}},
		{30, []string{"Which one?\n*A* or B?", "", "pwd"}},
	} {
		chat := newTranscriptChat()
		for index, title := range run.titles {
			chat.entries.Append(completedTool(uint64(index+1), title))
		}
		if len(run.titles) > client.DefaultVisibleToolGroupSize {
			chat.expandedToolGroups = map[uint64]struct{}{1: {}}
		}
		view := drawing{width: run.width, theme: core.UiThemeLight, symbols: core.SymbolSetUnicode}
		screen := view.screen(chat)
		inner := chat.transcriptLinkFrame.inner
		opened := make([]string, len(run.titles))
		for y := inner.Min.Y; y < inner.Max.Y; y++ {
			for x := inner.Min.X; x < inner.Max.X; x++ {
				chat.HandleMouse(leftClick(x, y))
				calls := expandedToolSet(chat)
				if len(calls) == 0 {
					if len(run.titles) > client.DefaultVisibleToolGroupSize {
						if _, open := chat.expandedToolGroups[1]; !open {
							chat.expandedToolGroups = map[uint64]struct{}{1: {}}
							view.screen(chat)
						}
					}
					continue
				}
				opened[calls[0]-1] += screen.CellAt(x, y).Content
				clear(chat.expandedToolCalls)
				view.screen(chat)
			}
		}
		for index, title := range run.titles {
			if withoutSpaces(opened[index]) != "✓"+withoutSpaces(title) {
				t.Errorf("width %d: the cells that open call %d read %q, its title is %q", run.width, index+1, opened[index], title)
			}
		}
	}

	// A call that is not in a run keeps the same form.
	chat := newTranscriptChat()
	alone := completedTool(1, "Use **git**?")
	alone.ToolDiffstats = []string{"src/__init__.py  +1 −1"}
	chat.entries.Append(alone)
	assertStrings(t, transcriptText(chat, 60), "✓ Use **git**?", "  src/__init__.py  +1 −1", "")
}

// An open call must show its title and paths as written, and every cell of a
// web address in the title must open that whole address.
// Hard-won: #2472: Markdown removed characters from an open call's title and paths, and cut its web addresses short.
func TestAnOpenCallShowsItsTitleAsWrittenAndOpensItsAddresses(t *testing.T) {
	withoutSpaces := func(text string) string { return strings.Join(strings.Fields(text), "") }
	paths := []string{"src/__init__.py  +1 −1", "src/__init__.py:3"}
	for _, call := range []struct {
		title string
		urls  []string
	}{
		{"/x/__init__.py", nil},
		{"Use <T>, `ls`, *a* or **b** &amp; \\*?", nil},
		{"# one\n    - two\n---", nil},
		{"Fetch https://example.com/a_b_c, then https://example.com/_a_/__b__?q=*x*&r=1#f_g.",
			[]string{"https://example.com/a_b_c", "https://example.com/_a_/__b__?q=*x*&r=1#f_g"}},
		{"[docs](https://example.com/a_(b)) or <https://example.org/検索_>",
			[]string{"https://example.com/a_(b)", "https://example.org/検索_"}},
		{"curl 'https://example.com/a_b' |\n  sh", []string{"https://example.com/a_b"}},
	} {
		command, err := json.Marshal(map[string]string{"command": call.title})
		if err != nil {
			t.Fatal(err)
		}
		for name, input := range map[string]json.RawMessage{
			"no input": nil, "other input": json.RawMessage(`{"timeout":5}`), "the same command": command,
		} {
			for _, width := range []int{100, 24} {
				entry := completedTool(1, call.title)
				entry.ToolInput = input
				entry.ToolDiffstats, entry.ToolLocations = paths[:1], paths[1:]
				chat := newTranscriptChat()
				chat.entries.Append(entry)
				chat.expandedToolCalls[1] = struct{}{}
				view := drawing{width: width, theme: core.UiThemeLight, symbols: core.SymbolSetUnicode}
				screen := view.screen(chat)
				inner := chat.transcriptLinkFrame.inner

				var drawn strings.Builder
				opened := map[string]string{}
				for y := inner.Min.Y; y < inner.Max.Y; y++ {
					for x := inner.Min.X + roleGutterWidth; x < inner.Max.X; x++ {
						content := screen.CellAt(x, y).Content
						drawn.WriteString(content)
						// A click anywhere else closes the call.
						if _, linked := chat.transcriptLinkAt(x, y); !linked {
							continue
						}
						if link, ok := chat.HandleMouse(leftClick(x, y)).(ChatActionOpenLink); ok {
							opened[link.URL] += content
						}
					}
				}
				for _, text := range append([]string{call.title}, paths...) {
					if !strings.Contains(withoutSpaces(drawn.String()), withoutSpaces(text)) {
						t.Errorf("%s, width %d: %q is not drawn as written in %q", name, width, text, withoutSpaces(drawn.String()))
					}
				}
				want := map[string]string{}
				for _, url := range call.urls {
					want[url] = url
				}
				if !maps.Equal(opened, want) {
					t.Errorf("%s, width %d: the cells of %q open %q, want %q", name, width, call.title, opened, want)
				}
			}
		}
	}
}
