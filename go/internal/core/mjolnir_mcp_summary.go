package core

import (
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

const (
	mjolnirSummaryArgMax  = 120
	sessionIDPrefixLength = 8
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
		for _, prefix := range []string{"mcp__" + server + "__", "mcp_" + server + "_", "mcp:" + server + "/", "mcp." + server + ".", server + ".", server + "_"} {
			if strings.HasPrefix(rest, prefix) && len(rest) > len(prefix) {
				return true
			}
		}
	}
	return false
}

type mjolnirArgKind int

const (
	argString mjolnirArgKind = iota
	argStringList
	argSessionID
	argSessionIDs
	argBool
	argInt
	argOverrideCount
)

type mjolnirArgSpec struct {
	key    string
	kind   mjolnirArgKind
	prefix string
}

var mjolnirArgAllowlist = map[MjolnirMCPTool][]mjolnirArgSpec{
	{Server: SubagentMCPServer, Tool: "spawn_orchestrator"}: {
		{"task_name", argString, ""}, {"target", argString, ""}, {"repos", argStringList, ""},
	},
	{Server: SubagentMCPServer, Tool: "spawn_worker"}: {
		{"task_name", argString, ""}, {"task_type", argString, ""}, {"working_directory", argString, ""},
	},
	{Server: SubagentMCPServer, Tool: "fetch"}: {
		{"session_id", argSessionID, ""}, {"path", argString, ""}, {"ls", argBool, ""},
	},
	{Server: SubagentMCPServer, Tool: "read_remote"}: {
		{"session_id", argSessionID, ""}, {"path", argString, ""},
		{"start_line", argInt, ""}, {"end_line", argInt, ""},
	},
	{Server: SubagentMCPServer, Tool: "close"}: {
		{"child_session_id", argSessionID, ""},
	},
	{Server: SubagentMCPServer, Tool: "send_message"}: {
		{"session_id", argSessionID, ""}, {"session_ids", argSessionIDs, ""},
	},
	{Server: SubagentMCPServer, Tool: "append_decision_context"}: {
		{"decision_id", argString, ""},
	},
	{Server: SubagentMCPServer, Tool: "withdraw_decision"}: {
		{"decision_id", argString, ""},
	},
	{Server: ReviewMCPServer, Tool: "request_review"}: {
		{"paths", argStringList, ""}, {"base", argString, "base="},
	},
	{Server: ReviewMCPServer, Tool: "set_baseline"}: {
		{"path", argString, ""}, {"commit", argString, ""},
	},
	{Server: ReviewMCPServer, Tool: "override_review"}: {
		{"path", argString, ""}, {"overrides", argOverrideCount, ""},
	},
	{Server: MemoryMcpServer, Tool: "search_history"}: {
		{"session_id", argSessionID, ""}, {"session_ids", argSessionIDs, ""}, {"project", argString, ""},
		{"role", argString, ""}, {"order", argString, ""}, {"limit", argInt, ""},
		{"context_messages", argInt, ""}, {"max_chars", argInt, ""},
	},
	{Server: MemoryMcpServer, Tool: "read_session"}: {
		{"session_id", argSessionID, ""}, {"role", argString, ""}, {"slice_begin", argInt, ""},
		{"slice_end", argInt, ""}, {"offset", argInt, ""}, {"max_chars", argInt, ""},
		{"max_message_chars", argInt, ""}, {"aggregate", argBool, ""},
	},
	{Server: MemoryMcpServer, Tool: "query_actions"}: {
		{"action_id", argString, ""}, {"session_id", argSessionID, ""}, {"session_ids", argSessionIDs, ""},
		{"tool", argString, ""}, {"failed_only", argBool, ""}, {"exit_code", argInt, ""},
		{"min_duration_ms", argInt, ""}, {"summary_only", argBool, ""}, {"limit", argInt, ""},
	},
	{Server: UtilMCPServer, Tool: "monitor_stop"}: {{"task_id", argString, ""}},
	{Server: UtilMCPServer, Tool: "cron_delete"}:  {{"id", argString, ""}},
	{Server: UtilMCPServer, Tool: "monitor"}: {
		{"description", argString, ""}, {"persistent", argBool, ""}, {"timeout_ms", argInt, ""},
	},
	{Server: UtilMCPServer, Tool: "schedule_wakeup"}: {
		{"delay_seconds", argInt, ""}, {"noop", argBool, ""}, {"stop", argBool, ""},
	},
}

// MjolnirToolHasSummaryFields reports whether the allowlist exposes any input
// fields for tool.
func MjolnirToolHasSummaryFields(tool MjolnirMCPTool) bool {
	return len(mjolnirArgAllowlist[tool]) > 0
}

// MjolnirSummaryArgs projects input onto tool's identifier-only allowlist.
// Unlisted values, including prose, commands, URLs and file contents, never
// reach the result.
func MjolnirSummaryArgs(tool MjolnirMCPTool, input any) jsonvalue.Object {
	specs := mjolnirArgAllowlist[tool]
	projected := jsonvalue.Object{}
	if len(specs) == 0 {
		return projected
	}
	_, hasServer := mjolnirJSONMember(input, "server")
	_, hasTool := mjolnirJSONMember(input, "tool")
	if arguments, hasArguments := mjolnirJSONMember(input, "arguments"); hasServer && hasTool && hasArguments {
		switch arguments.(type) {
		case jsonvalue.Object, map[string]any:
			input = arguments
		}
	}
	for _, spec := range specs {
		value, ok := mjolnirJSONMember(input, spec.key)
		if !ok {
			continue
		}
		switch spec.kind {
		case argString, argSessionID:
			if text, ok := value.(string); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: text})
			}
		case argStringList, argSessionIDs:
			if items, ok := value.([]any); ok && mjolnirAllStrings(items) {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: items})
			}
		case argBool:
			if flag, ok := value.(bool); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: flag})
			}
		case argInt:
			if number, ok := mjolnirJSONInt(value); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: number})
			}
		case argOverrideCount:
			if items, ok := value.([]any); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: int64(len(items))})
			} else if count, ok := mjolnirJSONInt(value); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: count})
			}
		}
	}
	return projected
}

// MjolnirSummaryArg renders only the allowlisted fields of input. outcome is
// an already parsed send_message delivery status, never raw result content.
func MjolnirSummaryArg(tool MjolnirMCPTool, input any, outcome string) string {
	projected := MjolnirSummaryArgs(tool, input)
	var parts []string
	for _, spec := range mjolnirArgAllowlist[tool] {
		value, ok := mjolnirJSONMember(projected, spec.key)
		if !ok {
			continue
		}
		switch spec.kind {
		case argString:
			if text, ok := value.(string); ok {
				parts = append(parts, spec.prefix+mjolnirOneLine(text, mjolnirSummaryArgMax))
			}
		case argStringList:
			if text, ok := mjolnirJSONText(value); ok {
				parts = append(parts, mjolnirOneLine(text, mjolnirSummaryArgMax))
			}
		case argSessionID:
			if text, ok := value.(string); ok {
				parts = append(parts, cutMjolnirSessionID(text))
			}
		case argSessionIDs:
			if items, ok := value.([]any); ok {
				var ids []string
				for _, item := range items {
					if id, ok := item.(string); ok {
						if id = cutMjolnirSessionID(id); id != "" {
							ids = append(ids, id)
						}
					}
				}
				if len(ids) > 0 {
					parts = append(parts, strings.Join(ids, ", "))
				}
			}
		case argBool:
			if flag, ok := value.(bool); ok && flag {
				parts = append(parts, spec.key)
			}
		case argInt:
			if number, ok := mjolnirJSONInt(value); ok {
				parts = append(parts, strconv.FormatInt(number, 10))
			}
		case argOverrideCount:
			if count, ok := mjolnirJSONInt(value); ok {
				unit := "overrides"
				if count == 1 {
					unit = "override"
				}
				parts = append(parts, strconv.FormatInt(count, 10)+" "+unit)
			}
		}
	}
	if tool.Server == SubagentMCPServer && tool.Tool == "send_message" && outcome != "" {
		parts = append(parts, outcome)
	}
	return mjolnirOneLine(strings.Join(parts, ", "), mjolnirSummaryArgMax)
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

func mjolnirJSONInt(value any) (int64, bool) {
	switch number := value.(type) {
	case int:
		return int64(number), true
	case int64:
		return number, true
	case uint64:
		if number <= math.MaxInt64 {
			return int64(number), true
		}
	case float64:
		if !math.IsNaN(number) && !math.IsInf(number, 0) && math.Trunc(number) == number &&
			number >= math.MinInt64 && number < float64(math.MaxInt64) {
			return int64(number), true
		}
	}
	return 0, false
}

func mjolnirAllStrings(items []any) bool {
	for _, item := range items {
		if _, ok := item.(string); !ok {
			return false
		}
	}
	return true
}

func cutMjolnirSessionID(id string) string {
	id = strings.Join(strings.Fields(id), "")
	if runes := []rune(id); len(runes) > sessionIDPrefixLength {
		id = string(runes[:sessionIDPrefixLength])
	}
	return id
}

func mjolnirJSONText(value any) (string, bool) {
	switch value := value.(type) {
	case string:
		return value, strings.TrimSpace(value) != ""
	case []any:
		var parts []string
		for _, item := range value {
			text, ok := mjolnirJSONText(item)
			if !ok {
				return "", false
			}
			parts = append(parts, text)
		}
		return strings.Join(parts, ", "), true
	}
	return "", false
}

func mjolnirOneLine(text string, limit int) string {
	flat := strings.Join(strings.Fields(text), " ")
	if utf8.RuneCountInString(flat) <= limit {
		return flat
	}
	keep := max(limit-1, 0)
	return string([]rune(flat)[:keep]) + "…"
}
