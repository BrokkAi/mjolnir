package brokksessionwiki

import (
	"strconv"
	"strings"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sessionIDPrefixLength is how much of a session ID a summary keeps: the
// shortest prefix the mj-agents tools accept (`spawn_worker` and friends
// document "at least 8 characters").
const sessionIDPrefixLength = 8

// mjolnirSummaryTool is the Mjolnir MCP tool a summary names, when the
// summary path may render it through the allowlist: only a name carrying
// the `mj-agents` or `mj-review` server, in any harness spelling. A bare
// tool name could be any server's (`fetch`, `request_review`), so it
// keeps the generic rendering, as do the other `mj-*` servers
// (mj-memory, mj-util).
func mjolnirSummaryTool(name string) (core.MjolnirMCPTool, bool) {
	if tool, _, ok := core.ParseMjolnirMCPToolTitle(name); ok &&
		(tool.Server == core.SubagentMCPServer || tool.Server == core.ReviewMCPServer) {
		return tool, true
	}
	return core.MjolnirMCPTool{}, false
}

// mjolnirQualifiedToolName qualifies a bare tool name with its server
// when the server is Mjolnir's mj-agents or mj-review, in any spelling
// Codex records (`mj_agents`, `mcp__mj_agents`, `mj-agents`). Codex
// records MCP calls as separate server and tool fields — a paired
// `function_call`'s namespace, an unpaired `mcp_tool_call_end`'s
// invocation server, a history item's server — and each path dropped the
// server, leaving generic names like `fetch` and `send_message` that the
// allowlist cannot tell from another server's. Other servers keep the
// bare tool name they have always indexed under.
func mjolnirQualifiedToolName(server, tool string) string {
	for _, candidate := range []string{server, strings.TrimPrefix(server, "mcp__")} {
		if parsed, ok := core.ParseMjolnirMCPTool(candidate + "." + tool); ok &&
			(parsed.Server == core.SubagentMCPServer || parsed.Server == core.ReviewMCPServer) {
			return parsed.Server + "." + parsed.Tool
		}
	}
	return tool
}

// mjolnirArgKind is how one allowlisted field is accepted by the
// extractor and rendered by mjolnirToolArg.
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

// mjolnirArgSpec is one allowlisted field of one Mjolnir MCP tool.
type mjolnirArgSpec struct {
	key    string
	kind   mjolnirArgKind
	prefix string
}

// mjolnirArgAllowlist is the one table of identifier fields each
// Mjolnir MCP tool may show, in render order. Instructions, message
// bodies, override reasons, report text and every unlisted parameter
// never reach the index. Tools absent here render empty.
var mjolnirArgAllowlist = map[core.MjolnirMCPTool][]mjolnirArgSpec{
	{Server: core.SubagentMCPServer, Tool: "spawn_orchestrator"}: {
		{"task_name", argString, ""}, {"target", argString, ""}, {"repos", argStringList, ""},
	},
	{Server: core.SubagentMCPServer, Tool: "spawn_worker"}: {
		{"task_name", argString, ""}, {"task_type", argString, ""}, {"working_directory", argString, ""},
	},
	{Server: core.SubagentMCPServer, Tool: "fetch"}: {
		{"session_id", argSessionID, ""}, {"path", argString, ""}, {"ls", argBool, ""},
	},
	{Server: core.SubagentMCPServer, Tool: "read_remote"}: {
		{"session_id", argSessionID, ""}, {"path", argString, ""},
		{"start_line", argInt, ""}, {"end_line", argInt, ""},
	},
	{Server: core.SubagentMCPServer, Tool: "close"}: {
		{"child_session_id", argSessionID, ""},
	},
	{Server: core.SubagentMCPServer, Tool: "send_message"}: {
		{"session_id", argSessionID, ""}, {"session_ids", argSessionIDs, ""},
	},
	{Server: core.SubagentMCPServer, Tool: "append_decision_context"}: {
		{"decision_id", argString, ""},
	},
	{Server: core.SubagentMCPServer, Tool: "withdraw_decision"}: {
		{"decision_id", argString, ""},
	},
	{Server: core.ReviewMCPServer, Tool: "request_review"}: {
		{"paths", argStringList, ""}, {"base", argString, "base="},
	},
	{Server: core.ReviewMCPServer, Tool: "set_baseline"}: {
		{"path", argString, ""}, {"commit", argString, ""},
	},
	{Server: core.ReviewMCPServer, Tool: "override_review"}: {
		{"path", argString, ""}, {"overrides", argOverrideCount, ""},
	},
}

// MjolnirToolHasSummaryFields is whether a tool's summary shows any
// field of its input, so a reader knows whether the full input is worth
// loading.
func MjolnirToolHasSummaryFields(tool core.MjolnirMCPTool) bool {
	return len(mjolnirArgAllowlist[tool]) > 0
}

// MjolnirSummaryArgs projects one Mjolnir MCP call's input onto the
// allowlist: only the tool's listed keys, each only when its value has
// the accepted type (string, string array, bool, integer; override
// entries reduce to their count). Anything else — instructions,
// messages, prose, file contents — is dropped here, so neither the
// renderer nor the index ever holds the full input. The Codex ACP
// envelope ({"server":…,"tool":…,"arguments":{…}}) unwraps first.
func MjolnirSummaryArgs(tool core.MjolnirMCPTool, input any) jsonvalue.Object {
	specs := mjolnirArgAllowlist[tool]
	projected := jsonvalue.Object{}
	if len(specs) == 0 {
		return projected
	}
	if object, ok := jsObject(input); ok {
		_, hasServer := object.Get("server")
		_, hasTool := object.Get("tool")
		if arguments, hasArguments := object.Get("arguments"); hasServer && hasTool && hasArguments {
			if _, isObject := arguments.(jsonvalue.Object); isObject {
				input = arguments
			}
		}
	}
	for _, spec := range specs {
		value, ok := jsGet(input, spec.key)
		if !ok {
			continue
		}
		switch spec.kind {
		case argString, argSessionID:
			if text, ok := value.(string); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: text})
			}
		case argStringList, argSessionIDs:
			if items, ok := jsArray(value); ok && allStrings(items) {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: items})
			}
		case argBool:
			if flag, ok := value.(bool); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: flag})
			}
		case argInt:
			if number, ok := jsI64(value); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: number})
			}
		case argOverrideCount:
			// An already projected input holds the count itself, so
			// projecting twice (indexer, then renderer) keeps it.
			if items, ok := jsArray(value); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: int64(len(items))})
			} else if count, ok := jsI64(value); ok {
				projected = append(projected, jsonvalue.Member{Key: spec.key, Value: count})
			}
		}
	}
	return projected
}

func allStrings(items []any) bool {
	for _, item := range items {
		if _, ok := item.(string); !ok {
			return false
		}
	}
	return true
}

// cutSessionID keeps the shortest prefix the mj-agents tools accept.
func cutSessionID(id string) string {
	id = strings.Join(strings.Fields(id), "")
	if runes := []rune(id); len(runes) > sessionIDPrefixLength {
		id = string(runes[:sessionIDPrefixLength])
	}
	return id
}

// mjolnirToolArg is the argument text for a call to one of Mjolnir's own
// MCP tools, rendered from the projected allowlist object. A
// send_message that succeeded also names the delivery status and route
// from its result.
func mjolnirToolArg(tool core.MjolnirMCPTool, summary *ToolSummary) string {
	projected := MjolnirSummaryArgs(tool, summary.Args)
	var parts []string
	for _, spec := range mjolnirArgAllowlist[tool] {
		value, ok := jsGet(projected, spec.key)
		if !ok {
			continue
		}
		switch spec.kind {
		case argString:
			if text, ok := value.(string); ok {
				parts = append(parts, spec.prefix+oneLine(text, primaryArgMax))
			}
		case argStringList:
			if text, ok := valueText(value); ok {
				parts = append(parts, oneLine(text, primaryArgMax))
			}
		case argSessionID:
			if text, ok := value.(string); ok {
				parts = append(parts, cutSessionID(text))
			}
		case argSessionIDs:
			if items, ok := jsArray(value); ok {
				var ids []string
				for _, item := range items {
					if id, ok := item.(string); ok {
						if id = cutSessionID(id); id != "" {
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
				parts = append(parts, "ls")
			}
		case argInt:
			if number, ok := jsI64(value); ok {
				parts = append(parts, strconv.FormatInt(number, 10))
			}
		case argOverrideCount:
			if count, ok := jsI64(value); ok {
				unit := "overrides"
				if count == 1 {
					unit = "override"
				}
				parts = append(parts, strconv.FormatInt(count, 10)+" "+unit)
			}
		}
	}
	if tool.Server == core.SubagentMCPServer && tool.Tool == "send_message" {
		if outcome, ok := sendMessageOutcome(summary); ok {
			parts = append(parts, outcome)
		}
	}
	return oneLine(strings.Join(parts, ", "), primaryArgMax)
}

// sendMessageOutcome is "<status> via <via>" from a successful send_message
// result: the Outcome already extracted by the indexer when set, else
// parsed from Output (the native adapters' path). The output is parsed
// as JSON once; the candidates, in order, are the value itself, its
// `structuredContent`, and the first text item's text parsed as JSON
// (the items are the value itself when it is an array, else its `content`
// array), then the same for its `result` object — the shapes the daemon
// answer actually arrives in. The first
// candidate with a single-token top-level status wins; a per-recipient
// result list (`session_ids`) has none and yields nothing.
func sendMessageOutcome(summary *ToolSummary) (string, bool) {
	if summary.IsError == nil || *summary.IsError {
		return "", false
	}
	if summary.Outcome != "" {
		return summary.Outcome, true
	}
	if summary.Output == nil {
		return "", false
	}
	return SendMessageOutcomeText(*summary.Output)
}

// SendMessageOutcomeText is sendMessageOutcome over one result text: the
// outcome a send_message result text carries, when it carries one.
func SendMessageOutcomeText(output string) (string, bool) {
	result, ok := jsParse(strings.TrimSpace(output))
	if !ok {
		return "", false
	}
	// The value itself and its `result` object (the Codex ACP rawOutput
	// envelope) are examined the same way: each is a candidate with its
	// own structuredContent and first content text item.
	containers := []any{result}
	if inner := jsIndex(result, "result"); inner != nil {
		containers = append(containers, inner)
	}
	var candidates []any
	for _, container := range containers {
		candidates = append(candidates, container, jsIndex(container, "structuredContent"))
		var items []any
		if array, isArray := jsArray(container); isArray {
			items = array
		} else {
			items, _ = jsArray(jsIndex(container, "content"))
		}
		for _, item := range items {
			text, hasText := jsStr(jsIndex(item, "text"))
			if !hasText {
				continue
			}
			if parsed, ok := jsParse(strings.TrimSpace(text)); ok {
				candidates = append(candidates, parsed)
			}
			break
		}
	}
	for _, candidate := range candidates {
		status, ok := identifierText(jsIndex(candidate, "status"))
		if !ok {
			continue
		}
		if via, ok := identifierText(jsIndex(candidate, "via")); ok {
			return status + " via " + via, true
		}
		return status, true
	}
	return "", false
}

// identifierText is a JSON string that is one token, such as "accepted".
func identifierText(value any) (string, bool) {
	text, ok := value.(string)
	if !ok || text == "" || strings.ContainsFunc(text, func(r rune) bool { return r <= ' ' }) {
		return "", false
	}
	return text, true
}
