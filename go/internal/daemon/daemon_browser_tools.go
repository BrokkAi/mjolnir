package daemon

import (
	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/sessionruntime"
)

// browserToolDetailLoader loads a tool call's full stored entry for the
// browser projector's inline output preview.
func browserToolDetailLoader(sessionID string) client.BrowserToolDetailLoader {
	return func(entry *core.ChatEntry) *core.ChatEntry {
		if entry == nil || entry.StableID == nil || entry.Source.Item == nil {
			return nil
		}
		detail, err := sessionruntime.LoadToolCallDetailWithCheckpointFallback(sessionID, *entry.StableID)
		if err != nil {
			return nil
		}
		full, ok := detail.(core.ToolCallDetailResultFull)
		if !ok {
			return nil
		}
		hydrated := client.ToolDetailChatEntry(entry.Source.Item, entry.Seq, full.Body)
		return &hydrated
	}
}
