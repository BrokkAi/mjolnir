package core

import (
	"strings"
	"unicode"
)

// MjolnirMCPTool is one of Mjolnir's own MCP tools, split into its server
// and tool. Server is normalized to hyphen form: Codex registers
// `mj_agents`, `mj_review` and so on, but the canonical names are
// `mj-agents` and `mj-review` (SubagentMCPServer, ReviewMCPServer).
type MjolnirMCPTool struct {
	Server string
	Tool   string
}

// ParseMjolnirMCPTool parses one bare tool-name token naming a tool on a
// Mjolnir MCP server. Harnesses spell such a call `mcp__<server>__<tool>`,
// `mcp:<server>/<tool>`, `mcp.<server>.<tool>`, `mcp_<server>_<tool>`,
// `<server>_<tool>` (only with the hyphen server form, as OpenCode titles
// `mj-agents_spawn_worker`), or `<server>.<tool>`. The server must start
// with `mj-` or `mj_`; the tool is alphanumeric and underscore. The first
// spelling that structurally matches decides, as ToolDisplayTitle has
// always done.
func ParseMjolnirMCPTool(token string) (MjolnirMCPTool, bool) {
	if after, ok := strings.CutPrefix(token, "mcp__"); ok {
		server, tool, found := strings.Cut(after, "__")
		if !found {
			return MjolnirMCPTool{}, false
		}
		return mjolnirMCPToolParts(server, tool)
	}
	if after, ok := strings.CutPrefix(token, "mcp:"); ok {
		server, tool, found := strings.Cut(after, "/")
		if !found {
			return MjolnirMCPTool{}, false
		}
		return mjolnirMCPToolParts(server, tool)
	}
	if after, ok := strings.CutPrefix(token, "mcp."); ok {
		server, tool, found := strings.Cut(after, ".")
		if !found {
			return MjolnirMCPTool{}, false
		}
		return mjolnirMCPToolParts(server, tool)
	}
	if after, ok := strings.CutPrefix(token, "mcp_"); ok && strings.HasPrefix(after, "mj-") {
		server, tool, found := strings.Cut(after, "_")
		if !found {
			return MjolnirMCPTool{}, false
		}
		return mjolnirMCPToolParts(server, tool)
	}
	if server, tool, found := strings.Cut(token, "."); found {
		return mjolnirMCPToolParts(server, tool)
	}
	if strings.HasPrefix(token, "mj-") {
		if server, tool, found := strings.Cut(token, "_"); found {
			return mjolnirMCPToolParts(server, tool)
		}
	}
	return MjolnirMCPTool{}, false
}

func mjolnirMCPToolParts(server, tool string) (MjolnirMCPTool, bool) {
	if len(server) <= len("mj-") || (!strings.HasPrefix(server, "mj-") && !strings.HasPrefix(server, "mj_")) {
		return MjolnirMCPTool{}, false
	}
	if strings.IndexFunc(server, func(c rune) bool { return !isMjolnirServerChar(c) }) >= 0 {
		return MjolnirMCPTool{}, false
	}
	if tool == "" || strings.IndexFunc(tool, func(c rune) bool { return !isMjolnirToolChar(c) }) >= 0 {
		return MjolnirMCPTool{}, false
	}
	return MjolnirMCPTool{Server: strings.ReplaceAll(server, "_", "-"), Tool: tool}, true
}

func isMjolnirServerChar(c rune) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return c == '-' || c == '_'
}

func isMjolnirToolChar(c rune) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return c == '_'
}

// ToolTitleToken splits a tool-call title into its single leading
// tool-name token and an optional bracketed status suffix (` [status]`,
// kept with its leading space). An Antigravity `Run ` prefix is reported
// separately and stripped from the token. ok is false for multi-word
// titles that are not a token plus a bracketed status.
func ToolTitleToken(title string) (token, suffix string, strippedRun, ok bool) {
	rest := strings.TrimSpace(title)
	if after, found := strings.CutPrefix(rest, "Run "); found {
		strippedRun, rest = true, strings.TrimLeftFunc(after, unicode.IsSpace)
	}
	token = rest
	if head, tail, found := strings.Cut(rest, " "); found {
		if !isBracketedStatusSuffix(tail) {
			return "", "", false, false
		}
		token, suffix = head, rest[len(head):]
	}
	return token, suffix, strippedRun, true
}

// ParseMjolnirMCPToolTitle is ParseMjolnirMCPTool over ToolTitleToken: the
// Mjolnir MCP tool a title names, with its bracketed status suffix.
func ParseMjolnirMCPToolTitle(title string) (MjolnirMCPTool, string, bool) {
	token, suffix, strippedRun, ok := ToolTitleToken(title)
	if !ok || token == "" {
		return MjolnirMCPTool{}, "", false
	}
	if strippedRun && !IsToolNameToken(token) {
		return MjolnirMCPTool{}, "", false
	}
	tool, found := ParseMjolnirMCPTool(token)
	return tool, suffix, found
}

func isBracketedStatusSuffix(tail string) bool {
	inner, ok := strings.CutPrefix(tail, "[")
	if !ok {
		return false
	}
	inner, ok = strings.CutSuffix(inner, "]")
	return ok && inner != "" && !strings.ContainsAny(inner, "[]")
}

// IsToolNameToken is whether token is one tool-name token: letters,
// digits and `_ - . : /`, nothing else.
func IsToolNameToken(token string) bool {
	if token == "" {
		return false
	}
	for _, c := range token {
		if !isToolNameChar(c) {
			return false
		}
	}
	return true
}

func isToolNameChar(c rune) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	switch c {
	case '_', '-', '.', ':', '/':
		return true
	}
	return false
}
