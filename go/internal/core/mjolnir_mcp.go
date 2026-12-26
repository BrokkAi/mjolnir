package core

import (
	"encoding/json"
	"slices"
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

// subagentMCPAllTools is every tool any mj-agents role lists.
var subagentMCPAllTools = func() []string {
	seen := map[string]bool{}
	var tools []string
	add := func(tool string) {
		if !seen[tool] {
			seen[tool] = true
			tools = append(tools, tool)
		}
	}
	roles := []SubagentMcpRole{
		SubagentMcpRoleParent, SubagentMcpRoleOrchestrator,
		SubagentMcpRoleMessageOnly, SubagentMcpRoleFetchOnly, SubagentMcpRoleChild,
	}
	for _, role := range roles {
		for _, oracle := range []bool{false, true} {
			for _, orchestrators := range []bool{false, true} {
				for _, tool := range role.ToolNames(oracle, orchestrators) {
					add(tool)
				}
			}
		}
	}
	return tools
}()

func mjolnirMCPTools(server string) []string {
	var tools []string
	switch server {
	case SubagentMCPServer:
		tools = subagentMCPAllTools
	case ReviewMCPServer:
		tools = ReviewMCPTools
	case MemoryMcpServer:
		tools = []string{"list_sessions", "search_history", "read_session", "list_actions", "summarize_actions"}
	case UtilMCPServer:
		tools = []string{
			"web_fetch", "monitor", "monitor_stop", "monitor_list", "cron_create", "cron_list", "cron_delete",
			"schedule_wakeup", "gh_subscribe", "gh_unsubscribe", "gh_subscriptions",
			ParkToolName,
		}
	}
	return tools
}

// IsLegacyPrivateTool recognizes the unqualified names left by the old
// Codex archive writer, including the retired memory tools.
func IsLegacyPrivateTool(name string) bool {
	switch name {
	case "read_session", "search_history", "query_actions", "get_session_brief", "search_sessions", "search_session":
		return true
	}
	for _, server := range ReservedMcpServerNames {
		if server != MemoryMcpServer && slices.Contains(mjolnirMCPTools(server), name) {
			return true
		}
	}
	return false
}

func mjolnirMCPMaxToolWords(tools []string) int {
	maximum := 0
	for _, tool := range tools {
		if words := strings.Count(tool, "_") + 1; words > maximum {
			maximum = words
		}
	}
	return maximum
}

// parseDSHMjolnirTitle parses dsh-acp's spaced title form
// `mcp  <server>  <words>`: the double underscores of
// `mcp__<server>__<tool>` shown as spaces, then optionally a space and an
// argument. The argument is not separable from the tool words by
// spacing, so the tool is the longest leading word sequence that, joined
// with `_`, is a known tool of the server; the rest is the suffix. Other
// servers in this spelling do not match.
func parseDSHMjolnirTitle(title string) (MjolnirMCPTool, string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(title), "mcp  ")
	if !ok {
		return MjolnirMCPTool{}, "", false
	}
	serverPart, after, found := strings.Cut(rest, "  ")
	if !found {
		return MjolnirMCPTool{}, "", false
	}
	server := strings.ReplaceAll(serverPart, "_", "-")
	if !IsProtectedMjolnirMCPServer(server) {
		return MjolnirMCPTool{}, "", false
	}
	words := strings.Fields(after)
	tools := mjolnirMCPTools(server)
	// Retired tools remain private in recorded DSH titles.
	if server == MemoryMcpServer {
		tools = append(tools, "query_actions", "get_session_brief", "search_sessions", "search_session")
	}
	tried := min(len(words), mjolnirMCPMaxToolWords(tools))
	for count := tried; count >= 1; count-- {
		tool := strings.Join(words[:count], "_")
		if !slices.Contains(tools, tool) {
			continue
		}
		// The argument suffix comes from the original text after the
		// matched tool words, internal whitespace preserved.
		remaining := after
		for range count {
			remaining = strings.TrimLeft(remaining, " \t")
			if end := strings.IndexFunc(remaining, unicode.IsSpace); end >= 0 {
				remaining = remaining[end:]
			} else {
				remaining = ""
			}
		}
		suffix := ""
		if argument := strings.TrimLeft(remaining, " \t"); argument != "" {
			suffix = " " + argument
		}
		return MjolnirMCPTool{Server: server, Tool: tool}, suffix, true
	}
	return MjolnirMCPTool{}, "", false
}

// ParseMjolnirMCPToolTitle identifies the Mjolnir MCP tool a title names,
// with its bracketed status suffix or the argument suffix used by dsh-acp.
// It also recognizes the Codex ACP title `<server>: <tool>`.
func ParseMjolnirMCPToolTitle(title string) (MjolnirMCPTool, string, bool) {
	if server, name, found := strings.Cut(strings.TrimSpace(title), ": "); found {
		if tool, ok := mjolnirMCPToolParts(server, name); ok {
			return tool, "", true
		}
	}
	if tool, suffix, ok := parseDSHMjolnirTitle(title); ok {
		return tool, suffix, true
	}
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

func (t MjolnirMCPTool) DisplayName() string    { return "mj_" + t.Tool } //l10n:ignore MCP tool identifier prefix, identical in every language
func (t MjolnirMCPTool) CanonicalTitle() string { return t.Server + "." + t.Tool }

// MCPResultMaxBytes bounds every JSON payload or text block
// UnwrapMCPResultObjects parses, matching the transcript summary source cap.
const MCPResultMaxBytes = 64 * 1024

// UnwrapMCPResultText is UnwrapMCPResultObjects over one result text.
func UnwrapMCPResultText(text string) []map[string]any {
	return UnwrapMCPResultObjects(nil, []string{text})
}

// UnwrapMCPResultObjects lists the JSON objects an MCP tool result can carry,
// in priority order. Every parsed value (raw, then each of texts) is examined
// as itself and as its `result` child (the Codex ACP rawOutput envelope).
// Each of those containers yields, in order: itself when an object, its
// `structuredContent` object, and the first content text item parsed as JSON
// when that is an object. The content items are the container itself when it
// is an array, else its `content` array. A payload or text over
// MCPResultMaxBytes, or one that is not JSON, contributes nothing.
func UnwrapMCPResultObjects(raw json.RawMessage, texts []string) []map[string]any {
	var objects []map[string]any
	objects = appendMCPResultRoot(objects, raw)
	for _, text := range texts {
		objects = appendMCPResultRoot(objects, []byte(strings.TrimSpace(text)))
	}
	return objects
}

func appendMCPResultRoot(objects []map[string]any, data []byte) []map[string]any {
	if len(data) == 0 || len(data) > MCPResultMaxBytes {
		return objects
	}
	var root any
	if json.Unmarshal(data, &root) != nil {
		return objects
	}
	containers := []any{root}
	if object, ok := root.(map[string]any); ok && object["result"] != nil {
		containers = append(containers, object["result"])
	}
	for _, container := range containers {
		var items []any
		if object, ok := container.(map[string]any); ok {
			objects = append(objects, object)
			if structured, ok := object["structuredContent"].(map[string]any); ok {
				objects = append(objects, structured)
			}
			items, _ = object["content"].([]any)
		} else {
			items, _ = container.([]any)
		}
		for _, item := range items {
			entry, _ := item.(map[string]any)
			text, ok := entry["text"].(string)
			if !ok {
				continue
			}
			if len(text) <= MCPResultMaxBytes {
				var parsed any
				if json.Unmarshal([]byte(strings.TrimSpace(text)), &parsed) == nil {
					if object, ok := parsed.(map[string]any); ok {
						objects = append(objects, object)
					}
				}
			}
			break
		}
	}
	return objects
}
