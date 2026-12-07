// Port of mj-session-runtime/src/tool_detail.rs.

package sessionruntime

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// LoadToolCallDetailWithCheckpointFallback loads a tool call's detail from the
// store, falling back to the session's checkpoint archive; nil when neither
// has it.
func LoadToolCallDetailWithCheckpointFallback(sessionID string, stableID string) (*core.ToolCallDetailResult, error) {
	panic("unported: mj-session-runtime/src/tool_detail.rs load_tool_call_detail_with_checkpoint_fallback")
}

func LoadToolCallDetailWithCheckpointFallbackFrom(dbPath string, sessionsDir string, sessionID string, stableID string) (*core.ToolCallDetailResult, error) {
	panic("unported: mj-session-runtime/src/tool_detail.rs load_tool_call_detail_with_checkpoint_fallback_from")
}

func checkpointToolDetail(sessionsDir string, sessionID string, stableID string) (*core.TranscriptBody, error) {
	panic("unported: mj-session-runtime/src/tool_detail.rs checkpoint_tool_detail")
}
