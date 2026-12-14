package core

import (
	"testing"
)

func TestProtectedToolNamesIncludeUnknownFutureTools(t *testing.T) {
	for _, name := range []string{
		"mcp__mj-util__future_tool", "mcp__mj_agents__future_tool", "mj-memory.future_tool", "mj_util_future_tool", "mcp__mj-util__future_tool descriptive title", "mcp  mj_util  future_tool arguments",
	} {
		if !IsProtectedMjolnirMCPToolName(name) {
			t.Errorf("%q was not recognized as protected", name)
		}
	}
	if IsProtectedMjolnirMCPToolName("mcp__other__web_fetch") {
		t.Fatal("unrelated server was recognized as protected")
	}
}

func TestMjolnirSummaryArgsAcceptsEncodingJSONNumbers(t *testing.T) {
	tool := MjolnirMCPTool{Server: MemoryMcpServer, Tool: "read_session"}
	args := MjolnirSummaryArgs(tool, map[string]any{"offset": float64(2), "max_chars": 3, "max_message_chars": 2.5})
	if len(args) != 2 || args[0].Value != int64(2) || args[1].Value != int64(3) {
		t.Fatalf("args = %#v", args)
	}
}
