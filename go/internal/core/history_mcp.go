package core

import (
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// MCPServerKey normalizes the server spellings used in harness namespaces.
func MCPServerKey(server string) string {
	return strings.ReplaceAll(strings.TrimPrefix(server, "mcp__"), "_", "-")
}

// IsProtectedMjolnirMCPServer identifies Mjolnir servers whose arguments may
// contain another session's private prompts, messages, queries or file data.
func IsProtectedMjolnirMCPServer(server string) bool {
	server = MCPServerKey(server)
	switch server {
	case SubagentMCPServer, ReviewMCPServer, MemoryMcpServer, UtilMCPServer:
		return true
	}
	return false
}

// ProtectedMjolnirMCPInput identifies a protected server from parsed raw input.
// An absent or invalid tool name retains the server with an unknown tool.
func ProtectedMjolnirMCPInput(input any) (MjolnirMCPTool, bool) {
	serverValue, _ := mjolnirJSONMember(input, "server")
	server, ok := serverValue.(string)
	if !ok || !IsProtectedMjolnirMCPServer(server) {
		return MjolnirMCPTool{}, false
	}
	server = MCPServerKey(server)
	nameValue, _ := mjolnirJSONMember(input, "tool")
	name, _ := nameValue.(string)
	if tool, ok := ParseMjolnirMCPTool(server + "." + name); ok {
		return tool, true
	}
	return MjolnirMCPTool{Server: server, Tool: "unknown"}, true
}

// IsProtectedMjolnirMCPToolName recognizes protected servers independently of
// whether the tool is known to this build's allowlist.
func IsProtectedMjolnirMCPToolName(name string) bool {
	rest := strings.TrimSpace(name)
	if after, found := strings.CutPrefix(rest, "mcp  "); found {
		server, tool, ok := strings.Cut(after, "  ")
		return ok && strings.TrimSpace(tool) != "" && IsProtectedMjolnirMCPServer(server)
	}
	tool, _, ok := ParseMjolnirMCPToolTitle(rest)
	if ok && IsProtectedMjolnirMCPServer(tool.Server) {
		return true
	}
	// A future name or descriptive title may not parse as a known token.
	// Identify its server before considering any input as a preview.
	for _, server := range []string{"mj-agents", "mj-review", "mj-memory", "mj-util", "mj_agents", "mj_review", "mj_memory", "mj_util"} {
		for _, prefix := range []string{"mcp__" + server + "__", "mcp_" + server + "_", "mcp:" + server + "/", "mcp." + server + ".", server + ": ", server + ".", server + "_"} {
			if strings.HasPrefix(rest, prefix) && len(rest) > len(prefix) {
				return true
			}
		}
	}
	return false
}

func mjolnirJSONMember(value any, key string) (any, bool) {
	switch object := value.(type) {
	case jsonvalue.Object:
		return object.Get(key)
	case map[string]any:
		member, ok := object[key]
		return member, ok
	}
	return nil, false
}

// UnwrapMjolnirMCPArguments accepts both direct arguments and Codex ACP envelopes.
// A protected envelope without an object `arguments` field has no tool arguments
// (never return the envelope's own `server`/`tool` metadata as arguments).
func UnwrapMjolnirMCPArguments(input any) any {
	_, server := mjolnirJSONMember(input, "server")
	_, tool := mjolnirJSONMember(input, "tool")
	_, protected := ProtectedMjolnirMCPInput(input)
	if (server && tool) || protected {
		args, _ := mjolnirJSONMember(input, "arguments")
		switch args.(type) {
		case jsonvalue.Object, map[string]any:
			return args
		}
		if protected {
			return nil
		}
	}
	return input
}
