package brokksessionwiki

import (
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// sessionIDPrefixLength is how much of a session ID a summary keeps: the
// shortest prefix the mj-agents tools accept (`spawn_worker` and friends
// document "at least 8 characters").
const sessionIDPrefixLength = 8

// mjolnirSummaryTool is the Mjolnir MCP tool a summary names, when the
// summary path may render it through the allowlist: an `mj-agents` or
// `mj-review` tool in any harness spelling, or a bare tool name that only
// Mjolnir has. Other `mj-*` servers (mj-memory, mj-util) keep the generic
// rendering.
func mjolnirSummaryTool(name string) (core.MjolnirMCPTool, bool) {
	if tool, _, ok := core.ParseMjolnirMCPToolTitle(name); ok {
		if tool.Server == core.SubagentMCPServer || tool.Server == core.ReviewMCPServer {
			return tool, true
		}
		return core.MjolnirMCPTool{}, false
	}
	token, _, _, ok := core.ToolTitleToken(name)
	if !ok {
		return core.MjolnirMCPTool{}, false
	}
	switch token {
	case "spawn_orchestrator", "spawn_worker", "handback", "ask_oracle", "read_remote":
		return core.MjolnirMCPTool{Server: core.SubagentMCPServer, Tool: token}, true
	case "request_review", "override_review", "set_baseline":
		return core.MjolnirMCPTool{Server: core.ReviewMCPServer, Tool: token}, true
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

// mjolnirToolArg is the argument text for a call to one of Mjolnir's own MCP
// tools. It is built from an allowlist of short identifier fields per tool
// and nothing else: instructions, message bodies, override reasons, report
// text and any parameter not listed here never reach the index, whatever
// the call carried. A send_message that succeeded also names the delivery
// status and route from its result.
func mjolnirToolArg(tool core.MjolnirMCPTool, summary *ToolSummary) string {
	object, _ := jsObject(summary.Args)
	text := func(key string) (string, bool) {
		value, ok := object.Get(key)
		if !ok {
			return "", false
		}
		return valueText(value)
	}
	var parts []string
	add := func(value string, ok bool) {
		if ok {
			parts = append(parts, oneLine(value, primaryArgMax))
		}
	}
	cutSessionID := func(id string) string {
		id = strings.Join(strings.Fields(id), "")
		if runes := []rune(id); len(runes) > sessionIDPrefixLength {
			id = string(runes[:sessionIDPrefixLength])
		}
		return id
	}
	sessionID := func(key string) {
		if id, ok := text(key); ok {
			parts = append(parts, cutSessionID(id))
		}
	}
	addInt := func(key string) {
		if value, ok := object.Get(key); ok {
			if number, ok := jsI64(value); ok {
				parts = append(parts, strconv.FormatInt(number, 10))
			}
		}
	}
	switch tool.Server {
	case core.SubagentMCPServer:
		switch tool.Tool {
		case "spawn_orchestrator":
			add(text("task_name"))
			add(text("target"))
			add(text("repos"))
		case "spawn_worker":
			add(text("task_name"))
			add(text("task_type"))
			add(text("working_directory"))
		case "fetch":
			sessionID("session_id")
			add(text("path"))
			if ls, ok := object.Get("ls"); ok && ls == true {
				parts = append(parts, "ls")
			}
		case "read_remote":
			sessionID("session_id")
			add(text("path"))
			addInt("start_line")
			addInt("end_line")
		case "close":
			sessionID("child_session_id")
		case "send_message":
			sessionID("session_id")
			if items, ok := jsArray(jsIndex(summary.Args, "session_ids")); ok {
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
			if outcome, ok := sendMessageOutcome(summary); ok {
				parts = append(parts, outcome)
			}
		case "append_decision_context", "withdraw_decision":
			add(text("decision_id"))
		}
	case core.ReviewMCPServer:
		switch tool.Tool {
		case "request_review":
			add(text("paths"))
			if base, ok := text("base"); ok {
				parts = append(parts, "base="+oneLine(base, primaryArgMax))
			}
		case "set_baseline":
			add(text("path"))
			add(text("commit"))
		case "override_review":
			add(text("path"))
			if overrides, ok := jsArray(jsIndex(summary.Args, "overrides")); ok {
				unit := "overrides"
				if len(overrides) == 1 {
					unit = "override"
				}
				parts = append(parts, strconv.Itoa(len(overrides))+" "+unit)
			}
		}
	}
	return oneLine(strings.Join(parts, ", "), primaryArgMax)
}

// sendMessageOutcome is "<status> via <via>" from a successful send_message
// result, the JSON object the daemon answers with. The output is parsed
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
	output := summary.Result
	if output == "" {
		if summary.Output == nil {
			return "", false
		}
		output = *summary.Output
	}
	return SendMessageOutcomeText(output)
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
