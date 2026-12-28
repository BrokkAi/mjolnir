package chat

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sizedConversation is a session of items messages.
func sizedConversation(items uint64) *core.MaterializedSession {
	session := core.MaterializedSessionEmpty("sized")
	text := strings.Repeat("The worker keeps its journal and replays every event. ", 6)
	for position := uint64(1); position <= items; position++ {
		if position%4 == 1 {
			session.Transcript = append(session.Transcript, userTranscriptItem(position, text))
		} else {
			session.Transcript = append(session.Transcript, agentMessageItem(fmt.Sprintf("agent:%d", position), position, text))
		}
	}
	session.AppliedEventOrdinal = items
	return &session
}

// BenchmarkUnchangedConversation times input and drawing that change nothing
// in the transcript, at two lengths that differ by ten times (#2364).
func BenchmarkUnchangedConversation(b *testing.B) {
	for _, items := range []uint64{3_400, 34_000} {
		session := sizedConversation(items)
		opened := func() *ChatState {
			chat := ChatStateFromMaterialized(session, nil, nil)
			// A theme other than the default is in force only during a draw.
			WithTheme(core.UiThemeLight, func() { drawnTranscript(chat, 240, 70) })
			return chat
		}
		b.Run(fmt.Sprintf("%d/check", items), func(b *testing.B) {
			chat := opened()
			b.ReportAllocs()
			for b.Loop() {
				chat.prepareEntryRows()
			}
		})
		b.Run(fmt.Sprintf("%d/frame", items), func(b *testing.B) {
			chat := opened()
			frame := uv.NewBuffer(240, 70)
			b.ReportAllocs()
			for b.Loop() {
				WithTheme(core.UiThemeLight, func() { renderFullFrame(NewFrame(frame), chat, false) })
			}
		})
		b.Run(fmt.Sprintf("%d/scroll", items), func(b *testing.B) {
			chat := opened()
			b.ReportAllocs()
			for step := 0; b.Loop(); step++ {
				if step%20 < 10 {
					chat.scrollHistoryUp(3)
				} else {
					chat.scrollHistoryDown(3)
				}
			}
		})
		b.Run(fmt.Sprintf("%d/drag", items), func(b *testing.B) {
			chat := opened()
			geometry, ok := chat.transcriptScrollbar.pointer.Geometry()
			if !ok {
				b.Fatal("no scrollbar was drawn")
			}
			scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
			middle := geometry.Track.Min.Y + geometry.Track.Dy()/2
			b.ReportAllocs()
			for step := 0; b.Loop(); step++ {
				scrollbarMouse(chat, tea.MouseMotionMsg{}, geometry.Track.Min.X, middle+step%3)
			}
		})
	}
}

// BenchmarkCollapsedToolRun keeps the visible work fixed as the run grows.
func BenchmarkCollapsedToolRun(b *testing.B) {
	const width, height = 80, 24
	for _, calls := range []int{2_000, 20_000} {
		chat := newTranscriptChat()
		for i := range calls {
			chat.entries.Append(completedTool(uint64(i+1), "cat notes.md"))
		}
		chat.setAnchor(TranscriptAnchorBottom{})
		chat.viewport(width, height)
		checkRun := func() {
			last := chat.renderCache.collapse[calls-1]
			if last.Kind != client.EntryCollapseGroupMember || last.Head != 0 {
				b.Fatalf("expected one collapsed run, last member = %#v", last)
			}
		}
		checkRun()
		b.Run(fmt.Sprintf("%d/tail", calls), func(b *testing.B) {
			for b.Loop() {
				chat.viewport(width, height)
			}
		})

		// Cross the hidden members on the way to the following reply.
		chat.entries.Append(core.ChatEntryPlain(uint64(calls+1), core.ChatRoleAgent, strings.Repeat("reply\n", 40)))
		chat.viewport(width, height)
		checkRun()
		start := TranscriptAnchorRow{Entry: 0, Row: chat.entryRows(0) - 1}
		chat.setAnchor(start)
		view := chat.viewport(width, height)
		b.Run(fmt.Sprintf("%d/forward", calls), func(b *testing.B) {
			for b.Loop() {
				chat.viewport(width, height)
			}
		})
		b.Run(fmt.Sprintf("%d/click", calls), func(b *testing.B) {
			inner := uv.Rect(0, 0, width, height)
			for b.Loop() {
				chat.rebuildTranscriptClickTargets(inner, view.top, height)
			}
		})
		b.Run(fmt.Sprintf("%d/scroll", calls), func(b *testing.B) {
			for b.Loop() {
				chat.setAnchor(start)
				chat.scrollHistoryDown(3)
			}
		})
	}
}
