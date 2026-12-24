package chat

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// longConversation is a session of about 1.4 MB of text over 3,400 items.
// Replies repeat sentence.
func longConversation(sentence string) *core.MaterializedSession {
	prose := func(size int) string {
		return strings.Repeat(sentence, size/len(sentence)+1)
	}
	output := transcriptJSONString(strings.Repeat("ok  \texample.com/module/package\t0.01s\n", 20))
	session := core.MaterializedSessionEmpty("long")
	for position := uint64(1); position <= 3_400; position++ {
		var item *core.TranscriptItem
		switch position % 10 {
		case 1:
			item = userTranscriptItem(position, prose(300))
		case 2, 5, 8:
			item = agentMessageItem(fmt.Sprintf("agent:%d", position), position, prose(500)+"\n\n"+prose(500))
		case 3:
			item = agentMessageItem(fmt.Sprintf("agent:%d", position), position,
				"```go\n"+strings.Repeat("\tif err != nil { return err }\n", 24)+"```\n")
		default:
			item = fixtureItem(position, fmt.Sprintf("tool:%d", position), core.TranscriptBodyTool{
				Call: core.OpaqueToolCallFromValue(json.RawMessage(fmt.Sprintf(
					`{"toolCallId":"%d","title":"go test ./pkg-%d","kind":"execute","status":"completed","content":[{"type":"content","content":{"type":"text","text":%s}}]}`,
					position, position, output))),
			})
		}
		session.Transcript = append(session.Transcript, item)
	}
	session.AppliedEventOrdinal = uint64(len(session.Transcript))
	return &session
}

// BenchmarkLongConversationFrame times the frames that have no row estimate
// to reuse, so they size every entry (#2292).
func BenchmarkLongConversationFrame(b *testing.B) {
	draw := func(chat *ChatState, width int) {
		renderFullFrame(NewFrame(uv.NewBuffer(width, 70)), chat, false)
	}
	for _, text := range []struct{ name, sentence string }{
		{"english", "The worker keeps its journal and replays every event after a restart. "},
		{"chinese", "工作进程保存自己的日志，并在重新启动之后重放每一个事件。"},
	} {
		session := longConversation(text.sentence)
		b.Run(text.name+"/first draw", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				chat := ChatStateFromMaterialized(session, nil, nil)
				b.StartTimer()
				draw(chat, 240)
			}
		})
		b.Run(text.name+"/history splice", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				chat := ChatStateFromMaterializedTail(session, nil, nil)
				draw(chat, 240)
				pending := pendingPrefixOf(session, chat.unconvertedPrefix)
				prefix := client.MaterializedPrefixEntries(pending.items, pending.frontier)
				b.StartTimer()
				if !chat.spliceTranscriptPrefix(prefix) {
					b.Fatal("the prefix was refused")
				}
				draw(chat, 240)
			}
		})
		b.Run(text.name+"/resize", func(b *testing.B) {
			chat := ChatStateFromMaterialized(session, nil, nil)
			b.ReportAllocs()
			for width := 240; b.Loop(); width = 420 - width {
				draw(chat, width)
			}
		})
	}
}

// BenchmarkLongConversationDrag times one motion of a held scrollbar thumb,
// before and after older history arrives (#2292).
func BenchmarkLongConversationDrag(b *testing.B) {
	session := longConversation("The worker keeps its journal and replays every event after a restart. ")
	for _, history := range []bool{false, true} {
		b.Run(fmt.Sprintf("history arrived %v", history), func(b *testing.B) {
			chat := ChatStateFromMaterialized(session, nil, nil)
			var older []core.ChatEntry
			if history {
				older = slices.Clone(chat.entries[:len(chat.entries)-client.TailSeedItems])
				chat.entries = slices.Clone(chat.entries[len(older):])
			}
			drawnTranscript(chat, 240, 70)
			geometry, ok := chat.transcriptScrollbar.pointer.Geometry()
			if !ok {
				b.Fatal("no scrollbar was drawn")
			}
			scrollbarMouse(chat, tea.MouseClickMsg{}, geometry.Thumb.Min.X, geometry.Thumb.Min.Y)
			if history {
				chat.entries = append(older, chat.entries...)
				chat.invalidateRenderCache()
			}
			middle := geometry.Track.Min.Y + geometry.Track.Dy()/2
			b.ReportAllocs()
			for step := 0; b.Loop(); step++ {
				scrollbarMouse(chat, tea.MouseMotionMsg{}, geometry.Track.Min.X, middle+step%3)
			}
		})
	}
}
